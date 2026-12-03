package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/observation"
	"github.com/RenseiAI/donmai/provider/acp"
	providerantigravity "github.com/RenseiAI/donmai/provider/harness/antigravity"
	"github.com/RenseiAI/donmai/tempown"
)

// The Antigravity slot. The daemon observes the host's Antigravity login
// only through the adapter's documented usage read (ReadUsage, which runs
// the program's `-p "/usage" --output-format json` and nothing else). It
// opens none of the program's files, makes no network call of its own and
// never runs the program any other way.
//
// What may start a read:
//   - an observations scan (the local rescan or a control plane's);
//   - an Antigravity session starting;
//   - the periodic read, only while an interval is in force (a pushed
//     policy's usageReadIntervalSeconds and the host's
//     harness.antigravity.usageReadIntervalSeconds, combined in
//     antigravity_read_interval.go), first one interval after the poller
//     starts. A change of the interval in force never starts a read: the
//     wait restarts from the moment the poller sees the change.
//
// Nothing reads at daemon start or on a heartbeat. Whatever the trigger:
//   - one read runs at a time; a trigger that finds one running joins it;
//   - at most one read starts per antigravityReadGap; a trigger inside the
//     gap reports the last reading;
//   - no read runs while daemon.yaml (observations.items) disables the item,
//     nor while the daemon holds at least one registration, every one of
//     them has a pushed policy, and none of those policies enables the item
//     (antigravityReadsDisabled). A registration never governed does not
//     stop reads, nor does another tenant's policy alone;
//   - after the program refuses the account (suspended, verification
//     required, subscription required) no read runs, even across a
//     restart, until a person asks for a retry (below);
//   - no read starts after the daemon's stop.
//
// The local rescan (POST /api/daemon/observations/scan) may read inside
// the gap when no refusal is in force. Past a refusal only a local rescan
// whose body sets "retryRefused": true reads (`host observations --rescan
// --retry-refused`), at most once per gap while the refusal holds, and it
// clears the refusal only when its read returns a verdict (signed in, or
// sign-in required); with none the refusal stays. A control plane's
// observations.scan can never ask for a retry. The last start and the
// refusal are recorded under Options.AntigravityStateDir, so the gap and
// the refusal hold across restarts. Every read runs under the daemon's
// lifetime: the daemon's stop kills the program's process group and
// removes its usage directory.
//
// The slot exists only when the program's path is known: the configured
// harness.antigravity.binaryPath, else the path the embedder resolved into
// Options.QuotaProbeBinaries["antigravity"]. Resolving the path never runs
// the program. A daemon built for a test has neither and runs nothing.
//
// What the item reports is the latest completed read: signed in is ready
// with that read's windows; not signed in is unavailable (login_refused)
// with no windows; a read with no verdict is unknown with no windows. A
// refused account reports unavailable (login_refused) with no windows
// until a local rescan clears it. A host where the program is not found
// has no Antigravity item, as for every other harness that is not
// installed, and a full scan then marks an earlier one gone.

// antigravityReadGap is the least time between two starts of the program,
// whatever triggered them. The host observation contract (G4.1) lets
// subscription usage refresh "at most every five minutes". Only a local
// rescan may start a read sooner.
const antigravityReadGap = 5 * time.Minute

// antigravityStopWait bounds how long the daemon's stop waits for a read
// it cancelled to end. A cancelled read kills the program's process group
// at once; this only bounds the cleanup after it.
const antigravityStopWait = 10 * time.Second

// The Antigravity state under Options.AntigravityStateDir: the refusal in
// force and the last program start.
const (
	antigravityRefusalFile = "login-refused.json"
	antigravityStartFile   = "last-start.json"
)

// antigravityStart is the persisted last program start:
//
//	{"version":1,"startedAt":"2026-12-03T10:00:00.123456789Z"}
type antigravityStart struct {
	Version   int    `json:"version"`
	StartedAt string `json:"startedAt"`
}

// antigravityTrigger names what asked for a read.
type antigravityTrigger int

const (
	antigravityScanTrigger antigravityTrigger = iota
	antigravityLocalRescanTrigger
	// antigravityRetryRefusedTrigger is a local rescan that asked to run
	// the program past a refusal (retryRefused).
	antigravityRetryRefusedTrigger
	antigravitySessionStartTrigger
	antigravityPollTrigger
)

// antigravityRefusal is a refusal the program reported for the account.
// It is the persisted form as well:
//
//	{"version":1,"condition":"suspended","refusedAt":"2026-12-03T10:00:00Z"}
type antigravityRefusal struct {
	Version   int    `json:"version"`
	Condition string `json:"condition"`
	RefusedAt string `json:"refusedAt"`
}

// antigravityAccountRefusal reports whether a reading's condition refuses
// the account itself, which no read may retry.
func antigravityAccountRefusal(c *providerantigravity.ConditionError) bool {
	if c == nil {
		return false
	}
	switch c.Kind {
	case providerantigravity.ConditionAccessSuspended,
		providerantigravity.ConditionVerificationRequired,
		providerantigravity.ConditionSubscriptionRequired:
		return true
	}
	return false
}

// antigravityLogin is the Antigravity login on the quota cache. The caller
// holds quotaState.mu.
type antigravityLogin struct {
	// startedAt is when the latest read started, whatever triggered it.
	startedAt time.Time
	// askedAt is when the periodic poller last asked for a read, whether
	// or not one started.
	askedAt time.Time
	// present is true once the program was found, until it is not.
	present bool
	// readAt is the start of the read recorded below; an older read that
	// finishes later never replaces it.
	readAt time.Time
	// limits and auth are the latest completed read's windows and verdict:
	// nil when it had none.
	limits *agent.UsageLimits
	auth   *agent.UsageAuthCheck
	// refused is the account refusal in force, nil when none.
	refused *antigravityRefusal
}

// account is the login as a quota account; false when the program was not
// found. The account carries no id: the program reports no stable account
// identity, so the item is host-scoped.
func (l *antigravityLogin) account() (agent.UsageAccount, bool) {
	if !l.present {
		return agent.UsageAccount{}, false
	}
	if l.refused != nil {
		return agent.UsageAccount{
			Provider:  agent.UsageHarnessAntigravity,
			Limits:    agent.UsageLimits{CheckedAt: l.refused.RefusedAt, Windows: []agent.UsageWindow{}},
			AuthCheck: &agent.UsageAuthCheck{OK: false, CheckedAt: l.refused.RefusedAt},
		}, true
	}
	return agent.UsageAccount{
		Provider:  agent.UsageHarnessAntigravity,
		Limits:    copyUsageLimits(l.limits),
		AuthCheck: copyAuthCheck(l.auth),
	}, true
}

// quotaAccount is the login for the quota snapshot: only with a reading.
func (l *antigravityLogin) quotaAccount() (agent.UsageAccount, bool) {
	account, ok := l.account()
	if !ok || (l.limits == nil && l.refused == nil) {
		return agent.UsageAccount{}, false
	}
	return account, true
}

// noteAntigravityFound records whether the program was found at at.
func (q *quotaState) noteAntigravityFound(at time.Time, found bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	l := &q.antigravity
	if at.Before(l.readAt) {
		return
	}
	if found {
		l.present = true
		return
	}
	l.present, l.readAt, l.limits, l.auth = false, at, nil, nil
}

// noteAntigravityReading records the read started at at. The latest read
// wins: its verdict and windows replace the earlier ones, and a read with
// no verdict leaves none.
func (q *quotaState) noteAntigravityReading(at time.Time, reading providerantigravity.UsageReading) {
	q.mu.Lock()
	defer q.mu.Unlock()
	l := &q.antigravity
	if at.Before(l.readAt) {
		return
	}
	l.present, l.readAt = true, at
	l.auth = reading.Check.AuthCheck()
	switch {
	case l.auth == nil:
		l.limits = nil
	case l.auth.OK:
		limits := copyUsageLimits(&reading.Limits)
		l.limits = &limits
	default:
		l.limits = &agent.UsageLimits{CheckedAt: l.auth.CheckedAt, Windows: []agent.UsageWindow{}}
	}
}

func (q *quotaState) setAntigravityRefusal(r *antigravityRefusal) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.antigravity.refused = r
}

func (q *quotaState) antigravityRefused() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.antigravity.refused != nil
}

// claimAntigravityStart records a read starting at now when trigger may
// start one. A refusal in force stops every trigger but a retry, and a
// retry too inside the gap. With no refusal the gap stops every trigger
// but a local rescan.
func (q *quotaState) claimAntigravityStart(now time.Time, trigger antigravityTrigger) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	l := &q.antigravity
	// A start later than now (the clock stepped back) counts as now.
	l.startedAt = minTime(l.startedAt, now)
	recent := !l.startedAt.IsZero() && now.Sub(l.startedAt) < antigravityReadGap
	local := trigger == antigravityLocalRescanTrigger || trigger == antigravityRetryRefusedTrigger
	switch {
	case l.refused != nil && (trigger != antigravityRetryRefusedTrigger || recent):
		return false
	case l.refused == nil && recent && !local:
		return false
	}
	l.startedAt = now
	return true
}

// minTime is the earlier of a and b.
func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// setAntigravityStarted restores a persisted last start.
func (q *quotaState) setAntigravityStarted(at time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.antigravity.startedAt = at
}

// noteAntigravityAsked records that the periodic poller asked at at.
func (q *quotaState) noteAntigravityAsked(at time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.antigravity.askedAt = at
}

// antigravityDueAt is when the periodic read is next due: one interval
// after the latest of the poller's start (from), the poller's last ask and
// the last read. Zero when due now; ok false without a positive interval.
func (q *quotaState) antigravityDueAt(now, from time.Time, interval time.Duration) (time.Time, bool) {
	if q == nil || interval <= 0 {
		return time.Time{}, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	last := from
	for _, t := range []time.Time{q.antigravity.askedAt, q.antigravity.startedAt} {
		if t.After(last) {
			last = t
		}
	}
	if !now.Before(last.Add(interval)) {
		return time.Time{}, true
	}
	return last.Add(interval), true
}

// antigravityRunner holds the one read in flight and the daemon lifetime
// every read runs under.
type antigravityRunner struct {
	mu      sync.Mutex
	stop    chan struct{} // closed when the daemon stops
	stopped bool          // set by the daemon's stop; no read starts after it
	running chan struct{} // closed when the read in flight ends
	wg      sync.WaitGroup
}

// antigravityProgram is the program path the slot reads, or "" when the
// slot is off.
func (d *Daemon) antigravityProgram() string {
	if d == nil {
		return ""
	}
	if cfg := d.Config(); cfg != nil && cfg.Harness.Antigravity.BinaryPath != "" {
		return cfg.Harness.Antigravity.BinaryPath
	}
	return d.opts.QuotaProbeBinaries[agent.UsageHarnessAntigravity]
}

// antigravityReadInterval is the periodic read interval in force, from the
// applied policies and the host value (antigravity_read_interval.go); zero
// means no periodic read. The poller asks for it at every tick.
func (d *Daemon) antigravityReadInterval() time.Duration {
	seconds, _ := d.antigravityReadIntervalInForce()
	return time.Duration(seconds) * time.Second
}

// antigravityClient is the embedding binary's own identity, which the
// adapter requires. The usage read sends it nowhere.
func (d *Daemon) antigravityClient() acp.Implementation {
	name, version := d.opts.BinaryName, d.opts.Version
	if name == "" {
		name = "donmai"
	}
	if version == "" {
		version = Version
	}
	return acp.Implementation{Name: name, Version: version}
}

// antigravityReadsDisabled reports whether no read of the Antigravity login
// may run. daemon.yaml (observations.items) disabling the item stops every
// read. Otherwise policy is per tenant (contract G7): reads stop only when
// the daemon holds at least one registration, every one of them has a
// pushed policy, and none of those policies enables the item. A
// registration never governed passes through (G6), and a standalone daemon
// with no registration reads.
func (d *Daemon) antigravityReadsDisabled() bool {
	key := observationSlotKey{observation.KindSubscriptionLogin, observation.DefaultSlot, agent.UsageHarnessAntigravity}
	if local, ok := d.localObservationItem(key); ok && local.Disabled {
		return true
	}
	registrations := d.observationRegistrations()
	if len(registrations) == 0 {
		return false
	}
	d.observationPolicies.mu.RLock()
	defer d.observationPolicies.mu.RUnlock()
	for _, registration := range registrations {
		items, governed := d.observationPolicies.byRegistration[registration]
		if !governed || items[key].Enabled {
			return false
		}
	}
	return true
}

// requestAntigravityRead asks for a read and returns a channel closed when
// the read it started or joined ends; nil when no read runs. The read runs
// under ctx and the daemon's lifetime, whichever ends first.
func (d *Daemon) requestAntigravityRead(ctx context.Context, trigger antigravityTrigger) <-chan struct{} {
	program := d.antigravityProgram()
	if program == "" || d.quota == nil {
		return nil
	}
	now := time.Now()
	p, err := providerantigravity.New(providerantigravity.Options{ClientInfo: d.antigravityClient(), BinaryPath: program})
	if err != nil {
		slog.Info("daemon: antigravity program not found; its login is not observed", "err", err)
		d.quota.noteAntigravityFound(now, false)
		return nil
	}
	d.quota.noteAntigravityFound(now, true)
	if d.antigravityReadsDisabled() {
		return nil
	}
	r := &d.antigravityRuns
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return nil
	}
	if r.running != nil {
		return r.running
	}
	if !d.quota.claimAntigravityStart(now, trigger) {
		return nil
	}
	if dir := d.opts.AntigravityStateDir; dir != "" {
		start := antigravityStart{Version: 1, StartedAt: now.UTC().Format(time.RFC3339Nano)}
		if err := writeAntigravityState(dir, antigravityStartFile, start); err != nil {
			slog.Warn("daemon: antigravity program start not recorded; the read gap holds until the daemon stops", "err", err)
		}
	}
	if r.stop == nil {
		r.stop = make(chan struct{})
	}
	stop := r.stop
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	r.running = done
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		// The read ends with the daemon.
		go func() {
			select {
			case <-stop:
				cancel()
			case <-done:
			}
		}()
		defer func() {
			cancel()
			r.mu.Lock()
			r.running = nil
			r.mu.Unlock()
			close(done)
		}()
		d.runAntigravityRead(runCtx, p, now, trigger)
	}()
	return done
}

// runAntigravityRead runs the program's usage read once and records it.
func (d *Daemon) runAntigravityRead(ctx context.Context, p *providerantigravity.Provider, at time.Time, trigger antigravityTrigger) {
	dir, err := tempown.MkdirTemp("", tempown.PrefixAntigravityUsage)
	if err != nil {
		slog.Warn("daemon: antigravity usage read has no working directory", "err", err)
		d.quota.noteAntigravityReading(at, providerantigravity.UsageReading{})
		return
	}
	defer func() { _ = os.RemoveAll(dir) }()
	reading := p.ReadUsage(ctx, dir)
	d.quota.noteAntigravityReading(at, reading)
	switch {
	case antigravityAccountRefusal(reading.Condition):
		d.refuseAntigravity(&antigravityRefusal{
			Version: 1, Condition: string(reading.Condition.Kind), RefusedAt: at.UTC().Format(time.RFC3339),
		})
	case trigger == antigravityRetryRefusedTrigger && reading.Check.AuthCheck() != nil:
		// Only a verdict (signed in, or sign-in required) clears a
		// refusal; a read that hung, crashed or answered nothing
		// readable leaves it in force.
		d.clearAntigravityRefusal()
	}
}

// refuseAntigravity puts r in force and persists it. A refusal that cannot
// be persisted still holds for this daemon's life.
func (d *Daemon) refuseAntigravity(r *antigravityRefusal) {
	d.quota.setAntigravityRefusal(r)
	slog.Warn("daemon: the Antigravity program refused the account; no read runs until a local rescan", "condition", r.Condition)
	dir := d.opts.AntigravityStateDir
	if dir == "" {
		return
	}
	if err := writeAntigravityState(dir, antigravityRefusalFile, r); err != nil {
		slog.Warn("daemon: antigravity refusal not persisted; it holds until the daemon stops", "err", err)
	}
}

// writeAntigravityState atomically replaces name under dir with v: write a
// temp file, sync, rename, then sync the directory.
func writeAntigravityState(dir, name string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("state directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+name+"-*.tmp")
	if err != nil {
		return fmt.Errorf("temp file: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	committed = true
	parent, err := os.Open(dir) //nolint:gosec // G304: the daemon's own state directory.
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	defer func() { _ = parent.Close() }()
	if err := parent.Sync(); err != nil {
		return fmt.Errorf("sync directory: %w", err)
	}
	return nil
}

// clearAntigravityRefusal lifts a refusal after a local rescan's read did
// not repeat it. A file that cannot be removed keeps the refusal.
func (d *Daemon) clearAntigravityRefusal() {
	if !d.quota.antigravityRefused() {
		return
	}
	if dir := d.opts.AntigravityStateDir; dir != "" {
		err := os.Remove(filepath.Join(dir, antigravityRefusalFile))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("daemon: antigravity refusal not cleared", "err", err)
			return
		}
	}
	d.quota.setAntigravityRefusal(nil)
}

// loadAntigravityState restores the persisted last start and refusal at
// boot. A start file that cannot be read or decoded counts as a start now;
// a refusal file that cannot be read or decoded holds a refusal of unknown
// condition.
func (d *Daemon) loadAntigravityState() {
	dir := d.opts.AntigravityStateDir
	if dir == "" || d.quota == nil {
		return
	}
	d.loadAntigravityStart(dir)
	d.loadAntigravityRefusal(dir)
}

func (d *Daemon) loadAntigravityStart(dir string) {
	raw, err := os.ReadFile(filepath.Join(dir, antigravityStartFile)) //nolint:gosec // G304: the daemon's own state file.
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var start antigravityStart
	var at time.Time
	if err == nil {
		err = json.Unmarshal(raw, &start)
	}
	if err == nil {
		at, err = time.Parse(time.RFC3339Nano, start.StartedAt)
		if err == nil && start.Version != 1 {
			err = errors.New("unrecognized start record")
		}
	}
	if err != nil {
		slog.Warn("daemon: persisted antigravity start unreadable; counting a start now", "err", err)
		at = time.Now()
	}
	// A start recorded later than now (the clock was ahead) counts as now.
	d.quota.setAntigravityStarted(minTime(at, time.Now()))
}

func (d *Daemon) loadAntigravityRefusal(dir string) {
	raw, err := os.ReadFile(filepath.Join(dir, antigravityRefusalFile)) //nolint:gosec // G304: the daemon's own state file.
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var r antigravityRefusal
	if err == nil {
		err = json.Unmarshal(raw, &r)
	}
	if err == nil {
		if _, perr := time.Parse(time.RFC3339, r.RefusedAt); r.Version != 1 || perr != nil {
			err = errors.New("unrecognized refusal record")
		}
	}
	if err != nil {
		slog.Warn("daemon: persisted antigravity refusal unreadable; it holds until a local rescan", "err", err)
		r = antigravityRefusal{Version: 1, RefusedAt: time.Now().UTC().Format(time.RFC3339)}
	}
	d.quota.setAntigravityRefusal(&r)
}

// stopAntigravityReads ends the daemon lifetime of every read: the read in
// flight is cancelled, which kills the program's process group, and the
// wait lets it remove its usage directory. No read starts afterwards; a
// stopped daemon is never started again (Start refuses once a stop began).
func (d *Daemon) stopAntigravityReads() {
	r := &d.antigravityRuns
	r.mu.Lock()
	r.stopped = true
	if r.stop != nil {
		close(r.stop)
	}
	r.stop = nil
	r.mu.Unlock()
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(antigravityStopWait):
		slog.Warn("daemon: antigravity read did not end within the stop wait")
	}
}

// scanAntigravity is a scan's read. It reports whether the slot completed
// before ctx ended; a scan with no read to run completes at once.
func (d *Daemon) scanAntigravity(ctx context.Context) bool {
	trigger := antigravityScanTrigger
	switch local, retry := localRescanOf(ctx); {
	case retry:
		trigger = antigravityRetryRefusedTrigger
	case local:
		trigger = antigravityLocalRescanTrigger
	}
	done := d.requestAntigravityRead(ctx, trigger)
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// antigravityQuotaProbe is the periodic read for the quota poller. It
// starts the read and returns, so a slow program never delays another
// harness's probe.
func (d *Daemon) antigravityQuotaProbe() quotaProbeFunc {
	return func(ctx context.Context, q *quotaState) {
		q.noteAntigravityAsked(time.Now())
		d.requestAntigravityRead(ctx, antigravityPollTrigger)
	}
}

// readAntigravityAtSessionStart reads the login when an Antigravity session
// starts. The read runs in the background under the daemon's lifetime.
func (d *Daemon) readAntigravityAtSessionStart(ev SessionEvent) {
	if ev.Kind != SessionEventStarted || ev.Spec.Harness != string(agent.HarnessAntigravity) {
		return
	}
	d.requestAntigravityRead(context.Background(), antigravitySessionStartTrigger)
}

// localRescanKey marks a scan the local control API requested; its value
// is whether the request asked to retry a refused account.
type localRescanKey struct{}

// withLocalRescan marks ctx as the local control API's rescan, the one
// scan a person asks for on the host itself; retryRefused is its request's
// explicit ask to run the program past a refusal.
func withLocalRescan(ctx context.Context, retryRefused bool) context.Context {
	return context.WithValue(ctx, localRescanKey{}, retryRefused)
}

func localRescanOf(ctx context.Context) (local, retryRefused bool) {
	retryRefused, local = ctx.Value(localRescanKey{}).(bool)
	return local, retryRefused
}
