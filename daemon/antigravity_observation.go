package daemon

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/RenseiAI/donmai/agent"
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
// A read runs:
//   - on demand, in every observations scan, under the scan's time limit;
//   - when an Antigravity session starts;
//   - every harness.antigravity.usageReadIntervalSeconds, only when that
//     setting is positive. The other harnesses' probes run on the fixed
//     quota cadence by default; this one has no periodic read unless the
//     operator configures one.
//
// The slot exists only when the program's path is known: the configured
// harness.antigravity.binaryPath, else the path the embedder resolved into
// Options.QuotaProbeBinaries["antigravity"]. A daemon built for a test has
// neither and never runs anything.
//
// What a reading reports: a recognized usage report is signed in (ready,
// with the usage windows); the program's sign-in-required answer is not
// signed in (unavailable, login_refused); anything else leaves the earlier
// verdict, and with none the item reads unknown. A host where the program
// is not found has no Antigravity item at all, as for every other harness
// that is not installed, and a full scan then marks an earlier one gone.

// antigravityLogin is the Antigravity login's latest reading on the quota
// cache. The caller holds quotaState.mu.
type antigravityLogin struct {
	// attemptAt is when the latest read started, whatever triggered it;
	// the configured interval counts from it.
	attemptAt time.Time
	// inFlight counts reads running now.
	inFlight int
	// present is true once a read found the program, until a later read
	// does not.
	present bool
	// readAt is the start of the read recorded below; an older read that
	// finishes later never replaces it.
	readAt time.Time
	// limits holds the usage windows of the latest verdict: the report's
	// windows when signed in, none when not signed in, nil before any
	// verdict.
	limits *agent.UsageLimits
	// auth is the latest verdict. A read without one keeps it.
	auth *agent.UsageAuthCheck
}

// account is the login as a quota account; false when no read found the
// program. The account carries no id: the program reports no stable
// account identity, so the item is host-scoped.
func (l *antigravityLogin) account() (agent.UsageAccount, bool) {
	if !l.present {
		return agent.UsageAccount{}, false
	}
	return agent.UsageAccount{
		Provider:  agent.UsageHarnessAntigravity,
		Limits:    copyUsageLimits(l.limits),
		AuthCheck: copyAuthCheck(l.auth),
	}, true
}

// beginAntigravityRead records a read starting at at. With exclusive set it
// declines while another read runs: that read answers the same question.
func (q *quotaState) beginAntigravityRead(at time.Time, exclusive bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if exclusive && q.antigravity.inFlight > 0 {
		return false
	}
	q.antigravity.inFlight++
	if at.After(q.antigravity.attemptAt) {
		q.antigravity.attemptAt = at
	}
	return true
}

func (q *quotaState) endAntigravityRead() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.antigravity.inFlight--
}

// noteAntigravityAbsent records that the read started at at found no
// program: the login is no longer observed.
func (q *quotaState) noteAntigravityAbsent(at time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if at.Before(q.antigravity.readAt) {
		return
	}
	q.antigravity = antigravityLogin{attemptAt: q.antigravity.attemptAt, inFlight: q.antigravity.inFlight, readAt: at}
}

// noteAntigravityPresent records that the read started at at found the
// program, before the read itself runs, so a scan that times out still
// reports the login as unknown instead of omitting it.
func (q *quotaState) noteAntigravityPresent(at time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if at.Before(q.antigravity.readAt) {
		return
	}
	q.antigravity.present = true
}

// noteAntigravityReading records the outcome of the read started at at.
func (q *quotaState) noteAntigravityReading(at time.Time, reading providerantigravity.UsageReading) {
	q.mu.Lock()
	defer q.mu.Unlock()
	l := &q.antigravity
	if at.Before(l.readAt) {
		return
	}
	l.present, l.readAt = true, at
	check := reading.Check.AuthCheck()
	if check == nil {
		return
	}
	l.auth = check
	if check.OK {
		limits := copyUsageLimits(&reading.Limits)
		l.limits = &limits
		return
	}
	l.limits = &agent.UsageLimits{CheckedAt: check.CheckedAt, Windows: []agent.UsageWindow{}}
}

// antigravityDueAt is when the periodic read may next run: zero when it is
// due now, and never (ok false) without a positive interval.
func (q *quotaState) antigravityDueAt(now time.Time, interval time.Duration) (time.Time, bool) {
	if q == nil || interval <= 0 {
		return time.Time{}, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	last := q.antigravity.attemptAt
	if last.IsZero() || !now.Before(last.Add(interval)) {
		return time.Time{}, true
	}
	return last.Add(interval), true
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

// antigravityReadInterval is the configured periodic read interval; zero
// means no periodic read.
func (d *Daemon) antigravityReadInterval() time.Duration {
	if d == nil {
		return 0
	}
	if cfg := d.Config(); cfg != nil && cfg.Harness.Antigravity.UsageReadIntervalSeconds > 0 {
		return time.Duration(cfg.Harness.Antigravity.UsageReadIntervalSeconds) * time.Second
	}
	return 0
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

// readAntigravity runs one login and usage read and records it. ctx bounds
// the read; the adapter's own usage time limit bounds it as well.
func (d *Daemon) readAntigravity(ctx context.Context, exclusive bool) {
	program := d.antigravityProgram()
	if program == "" || d.quota == nil {
		return
	}
	at := time.Now()
	if !d.quota.beginAntigravityRead(at, exclusive) {
		return
	}
	defer d.quota.endAntigravityRead()
	p, err := providerantigravity.New(providerantigravity.Options{ClientInfo: d.antigravityClient(), BinaryPath: program})
	if err != nil {
		slog.Info("daemon: antigravity program not found; its login is not observed", "err", err)
		d.quota.noteAntigravityAbsent(at)
		return
	}
	d.quota.noteAntigravityPresent(at)
	dir, err := tempown.MkdirTemp("", tempown.PrefixAntigravityUsage)
	if err != nil {
		slog.Warn("daemon: antigravity usage read has no working directory", "err", err)
		return
	}
	defer func() { _ = os.RemoveAll(dir) }()
	d.quota.noteAntigravityReading(at, p.ReadUsage(ctx, dir))
}

// antigravityQuotaProbe is the periodic read for the quota poller.
func (d *Daemon) antigravityQuotaProbe() quotaProbeFunc {
	return func(ctx context.Context, _ *quotaState) { d.readAntigravity(ctx, true) }
}

// readAntigravityAtSessionStart reads the login when an Antigravity session
// starts. It runs in the background; a read already running answers it.
func (d *Daemon) readAntigravityAtSessionStart(ev SessionEvent) {
	if ev.Kind != SessionEventStarted || ev.Spec.Harness != string(agent.HarnessAntigravity) || d.antigravityProgram() == "" {
		return
	}
	go d.readAntigravity(context.Background(), true)
}
