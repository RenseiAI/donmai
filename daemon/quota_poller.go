package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/agent"
	providerclaude "github.com/RenseiAI/donmai/provider/harness/claude"
	providercodex "github.com/RenseiAI/donmai/provider/harness/codex"
	providermuse "github.com/RenseiAI/donmai/provider/harness/muse"
)

// quotaProbes builds the live probes for the harnesses the operator
// configured. Binaries come from Options.QuotaProbeBinaries — empty
// by default, so tests and embedders never shell out to a real
// harness login; only the production entry point resolves them from
// PATH. The codex probe projects the host's existing CLI login
// (host-session): without one no provider process starts, and a host that
// never had one, such as an API-key-only host, publishes no codex entry.
func (d *Daemon) quotaProbes() map[string]quotaProbeFunc {
	probes := map[string]quotaProbeFunc{}
	if d == nil {
		return probes
	}
	if bin := d.opts.QuotaProbeBinaries[agent.UsageHarnessCodex]; bin != "" {
		var extras []string
		if cfg := d.Config(); cfg != nil {
			extras = cfg.QuotaProbeHomes[agent.UsageHarnessCodex]
		}
		probes[agent.UsageHarnessCodex] = codexQuotaProbe(codexLoginReader(bin), extras)
	}
	if bin := d.opts.QuotaProbeBinaries[agent.UsageHarnessClaude]; bin != "" {
		var extras []string
		if cfg := d.Config(); cfg != nil {
			extras = cfg.QuotaProbeHomes[agent.UsageHarnessClaude]
		}
		probes[agent.UsageHarnessClaude] = claudeQuotaProbe(claudeLoginReader(bin), extras, periodicLoginCheck)
	}
	if bin := d.opts.QuotaProbeBinaries[agent.UsageHarnessMuse]; bin != "" {
		probes[agent.UsageHarnessMuse] = museQuotaProbe(museLoginReader(bin), periodicLoginCheck)
	}
	// Antigravity's periodic read is never due while no interval is in
	// force; the poller asks for the interval at every tick, so a push
	// takes effect without a restart. Scans and session starts read it
	// regardless (antigravity_observation.go).
	if d.antigravityProgram() != "" {
		probes[agent.UsageHarnessAntigravity] = d.antigravityQuotaProbe()
	}
	return probes
}

// defaultQuotaProbes builds the on-demand observation probes of the
// harnesses a scan checks at their default home only. The scan checks each
// Codex home itself (scanObservationsProduction). Claude stays
// default-only: extras are never published for it, so the on-demand
// scan never waits for them; a slow extra would otherwise downgrade an
// already-verified default to unknown on timeout.
func (d *Daemon) defaultQuotaProbes() map[string]quotaProbeFunc {
	probes := map[string]quotaProbeFunc{}
	if d == nil {
		return probes
	}
	if bin := d.opts.QuotaProbeBinaries[agent.UsageHarnessClaude]; bin != "" {
		probes[agent.UsageHarnessClaude] = claudeQuotaProbe(claudeLoginReader(bin), nil, scanLoginCheck)
	}
	if bin := d.opts.QuotaProbeBinaries[agent.UsageHarnessMuse]; bin != "" {
		probes[agent.UsageHarnessMuse] = museQuotaProbe(museLoginReader(bin), scanLoginCheck)
	}
	return probes
}

// quotaProbeStartTimeout is how long a check's short-lived provider process
// may take to start and answer its first request. Starting takes a second
// or two on an idle machine and far longer on a busy one, where a shorter
// limit reads as a login that does not answer.
const quotaProbeStartTimeout = 30 * time.Second

// quotaProbeTimeout bounds one periodic login check. It leaves room for the
// reads and the shutdown that follow a start as slow as
// quotaProbeStartTimeout, and stays below loginRetryInterval, so a check
// that got no answer has ended before its retry is due.
const quotaProbeTimeout = 40 * time.Second

// quotaConsumerFreshnessTTL is the freshness bound the quota consumer
// relies on: a login verdict older than this no longer verifies the
// host. The probe interval stays below it, so a fresh ok:true always
// lands before the previous verdict ages out.
const quotaConsumerFreshnessTTL = 10 * time.Minute

// quotaProbeFunc performs one live quota read for a harness and feeds
// it into the quota cache. Production constructors live beside the
// poller; tests substitute recorded fixtures. A periodic invocation
// must feed a result for every login it finds due — even when the
// harness is unreachable — because the feed is what advances the
// login's clock; a func that returns without feeding leaves its
// harness due and the loop re-fires it on the minimum wait.
type quotaProbeFunc func(ctx context.Context, q *quotaState)

// codexLoginRead performs one codex quota read for the login in homeDir,
// or the default login when homeDir is empty.
type codexLoginRead func(ctx context.Context, homeDir string) providercodex.QuotaAndPrograms

// codexLoginReader reads through the installed codex CLI, projecting the
// host's existing CLI login.
func codexLoginReader(codexBin string) codexLoginRead {
	return func(ctx context.Context, homeDir string) providercodex.QuotaAndPrograms {
		return probeCodexSlot(ctx, codexBin, true, homeDir)
	}
}

// codexQuotaProbe returns the periodic probe that reads the host's codex
// logins that are due, each through a short-lived probe-owned app-server:
// one owned operation constructs, starts, reads and shuts down under the
// attempt deadline. The read runs under the shared probe mapper, so its
// rows carry the same window ids the streamed updates merge onto.
func codexQuotaProbe(read codexLoginRead, extraHomes []string) quotaProbeFunc {
	homes := append([]string(nil), extraHomes...)
	return func(ctx context.Context, q *quotaState) {
		plan := buildCodexScanPlan(homes)
		planned := make(map[string]bool, len(plan))
		for _, slot := range plan {
			planned[slot.key] = true
		}
		q.retainLogins(agent.UsageHarnessCodex, planned)
		for _, slot := range plan {
			q.checkCodexSlot(ctx, read, slot, periodicLoginCheck)
			if ctx.Err() != nil {
				return
			}
		}
	}
}

// checkCodexSlot runs one login check for a codex slot.
func (q *quotaState) checkCodexSlot(ctx context.Context, read codexLoginRead, slot codexScanSlot, run loginCheckRun) {
	key := loginKey{harness: agent.UsageHarnessCodex}
	if !slot.isDefault {
		key.home = slot.key
	}
	q.runLoginCheck(ctx, key, run, func(ctx context.Context) loginCheckResult {
		res := read(ctx, slot.dir)
		return loginCheckResult{limits: res.Limits, missing: res.LoginMissing, record: func(at time.Time) {
			q.recordCodexSlotAttempt(slot.key, res.AccountID, res.Plan, res.Limits, res.Programs, at, slot.isDefault)
		}}
	})
}

// probeCodexSlot runs one codex quota read plus its public access-program
// catalog through the probe-owned app-server, bound by ctx from
// construction through shutdown. An empty homeDir omits the login selector
// and reads the default login; a non-empty value is an explicit absolute
// config directory whose auth.json is projected into the probe's isolated
// home. A login file that does not exist reads as not logged in; a missing
// or unreadable home yields an unanswered failure, never a verdict. A failed
// catalog walk preserves successful quota with zero groups; cancellation
// clears identity, quota and groups together.
func probeCodexSlot(ctx context.Context, codexBin string, hostAuth bool, homeDir string) providercodex.QuotaAndPrograms {
	return providercodex.ProbeQuotaAndProgramsForLogin(ctx, codexProbeOptions(codexBin, hostAuth), homeDir)
}

func codexProbeOptions(codexBin string, hostAuth bool) providercodex.Options {
	return providercodex.Options{
		CodexBin:         codexBin,
		HostSessionAuth:  hostAuth,
		HandshakeTimeout: quotaProbeStartTimeout,
		RPCTimeout:       providercodex.RateLimitsProbeTimeout,
	}
}

type codexScanSlot struct {
	key       string
	dir       string
	isDefault bool
}

// probeParentDir returns the parent of an absolute path without cleaning
// it first: filepath.Dir cleans, which collapses a ".." through a symlink
// and resolves to an undeclared sibling. Trimming only trailing slashes
// preserves the symlink component for EvalSymlinks to resolve as the OS
// would open it.
func probeParentDir(p string) string {
	q := strings.TrimRight(p, "/")
	if q == "" {
		return "/"
	}
	if idx := strings.LastIndex(q, "/"); idx >= 0 {
		if idx == 0 {
			return "/"
		}
		return q[:idx]
	}
	return "."
}

// probeBase returns the final element without cleaning the path first,
// so a name ending in a space keeps it.
func probeBase(p string) string {
	q := strings.TrimRight(p, "/")
	if idx := strings.LastIndex(q, "/"); idx >= 0 {
		return q[idx+1:]
	}
	return q
}

func sameProbeFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return false
	}
	return os.SameFile(a, b)
}

// normalizeProbeHome keys a declared home as the OS opens it: symlinks
// are resolved first and only the resolved result is cleaned, because
// cleaning first would collapse a ".." through a symlink and probe an
// undeclared home. A path whose parent cannot be resolved either keeps
// its declared spelling verbatim: a lexical clean could turn an
// unopenable path such as selected/missing/../home into an existing
// sibling, while the verbatim path makes the probe's own resolution fail
// unanswered.
func normalizeProbeHome(dir string) string {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}
	parent, base := probeParentDir(dir), probeBase(dir)
	if parent != "" && base != "" && base != "." && base != ".." {
		if resolvedParent, err := filepath.EvalSymlinks(parent); err == nil && resolvedParent != "" {
			return filepath.Join(filepath.Clean(resolvedParent), base)
		}
	}
	return dir
}

func normalizeCodexProbeHome(dir string) string { return normalizeProbeHome(dir) }

func buildCodexScanPlan(extraHomes []string) []codexScanSlot {
	defDir := providercodex.DefaultCodexHome()
	defKey := ""
	var defInfo os.FileInfo
	if defDir != "" {
		defKey = normalizeCodexProbeHome(defDir)
		defInfo, _ = os.Stat(defDir)
	}
	seen := map[string]struct{}{defKey: {}}
	var seenInfos []os.FileInfo
	if defInfo != nil {
		seenInfos = append(seenInfos, defInfo)
	}
	var extras []string
	for _, raw := range extraHomes {
		if strings.TrimSpace(raw) == "" || !filepath.IsAbs(raw) {
			continue
		}
		key := normalizeCodexProbeHome(raw)
		if _, dup := seen[key]; dup {
			continue
		}
		if info, err := os.Stat(raw); err == nil {
			dup := false
			for _, s := range seenInfos {
				if sameProbeFile(s, info) {
					dup = true
					break
				}
			}
			// A different spelling that opens the same directory
			// (case alias, symlink) probes once under the first key.
			if dup {
				continue
			}
			seen[key] = struct{}{}
			seenInfos = append(seenInfos, info)
			extras = append(extras, key)
			continue
		}
		// Unstatable paths dedup by string only; the probe records an
		// unanswered attempt for the missing home.
		seen[key] = struct{}{}
		extras = append(extras, key)
	}
	sort.Strings(extras)
	plan := make([]codexScanSlot, 0, 1+len(extras))
	plan = append(plan, codexScanSlot{key: defKey, dir: "", isDefault: true})
	for _, key := range extras {
		plan = append(plan, codexScanSlot{key: key, dir: key})
	}
	return plan
}

type claudeScanSlot struct {
	key       string
	dir       string
	isDefault bool
}

func normalizeClaudeProbeHome(dir string) string { return normalizeProbeHome(dir) }

func buildClaudeScanPlan(extraHomes []string) []claudeScanSlot {
	defDir := providerclaude.DefaultProbeConfigDir()
	defKey := ""
	var defInfo os.FileInfo
	if defDir != "" {
		defKey = normalizeClaudeProbeHome(defDir)
		defInfo, _ = os.Stat(defDir)
	}
	seen := map[string]struct{}{defKey: {}}
	var seenInfos []os.FileInfo
	if defInfo != nil {
		seenInfos = append(seenInfos, defInfo)
	}
	var extras []string
	for _, raw := range extraHomes {
		if strings.TrimSpace(raw) == "" || !filepath.IsAbs(raw) {
			continue
		}
		key := normalizeClaudeProbeHome(raw)
		if _, dup := seen[key]; dup {
			continue
		}
		if info, err := os.Stat(raw); err == nil {
			dup := false
			for _, s := range seenInfos {
				if sameProbeFile(s, info) {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			seen[key] = struct{}{}
			seenInfos = append(seenInfos, info)
			extras = append(extras, key)
			continue
		}
		seen[key] = struct{}{}
		extras = append(extras, key)
	}
	sort.Strings(extras)
	plan := make([]claudeScanSlot, 0, 1+len(extras))
	plan = append(plan, claudeScanSlot{key: defKey, dir: "", isDefault: true})
	for _, key := range extras {
		plan = append(plan, claudeScanSlot{key: key, dir: key})
	}
	return plan
}

// claudeLoginRead performs one claude usage read for the login in dir, or
// the default login when dir is empty.
type claudeLoginRead func(ctx context.Context, dir string) providerclaude.UsageRead

// claudeLoginReader reads through the installed claude CLI.
func claudeLoginReader(binary string) claudeLoginRead {
	return func(ctx context.Context, dir string) providerclaude.UsageRead {
		return probeClaudeSlot(ctx, binary, dir)
	}
}

// claudeQuotaProbe returns the probe that reads the host's claude logins
// run asks for: the default one and each of extraHomes.
func claudeQuotaProbe(read claudeLoginRead, extraHomes []string, run loginCheckRun) quotaProbeFunc {
	homes := append([]string(nil), extraHomes...)
	return func(ctx context.Context, q *quotaState) {
		plan := buildClaudeScanPlan(homes)
		if run.dueOnly {
			planned := make(map[string]bool, len(plan))
			for _, slot := range plan {
				planned[slot.key] = true
			}
			q.retainLogins(agent.UsageHarnessClaude, planned)
		}
		for _, slot := range plan {
			key := loginKey{harness: agent.UsageHarnessClaude}
			if !slot.isDefault {
				key.home = slot.key
			}
			q.runLoginCheck(ctx, key, run, func(ctx context.Context) loginCheckResult {
				got := read(ctx, slot.dir)
				limits := got.Limits
				// A declared home whose account name could not be read got
				// no answer. A login check that refused is an answer.
				if !slot.isDefault && !got.LoginRefused {
					limits = claudeSlotLimits(got.AccountID, limits, time.Now())
				}
				_, err := os.Stat(slot.dir)
				missing := !slot.isDefault && errors.Is(err, os.ErrNotExist)
				return loginCheckResult{limits: limits, missing: missing, cause: got.Cause, record: func(at time.Time) {
					q.recordClaudeSlotAttempt(slot.key, got.AccountID, got.Limits, at, slot.isDefault)
				}}
			})
			if ctx.Err() != nil {
				return
			}
		}
	}
}

// probeClaudeSlot runs one claude usage read. An empty dir reads the
// default login; a non-empty dir is an explicit absolute config home whose
// usage and status children carry exactly that CLAUDE_CONFIG_DIR.
func probeClaudeSlot(ctx context.Context, binary, dir string) providerclaude.UsageRead {
	if dir == "" {
		return providerclaude.ReadUsage(ctx, binary)
	}
	return providerclaude.ReadUsageForConfigDir(ctx, binary, dir)
}

// museHostSessionAccountID is the opaque account identity the muse
// login check publishes. The check proves a supported CLI is
// installed, never who signed in, so the id names the host session
// slot rather than an account.
const museHostSessionAccountID = "muse-host-session"

// museLoginRead checks the host muse CLI once.
type museLoginRead func(ctx context.Context) error

// museLoginReader checks the installed muse CLI.
func museLoginReader(binary string) museLoginRead {
	return func(ctx context.Context) error {
		return providermuse.CheckHostSessionLoginWithin(ctx, binary, quotaProbeStartTimeout)
	}
}

// museQuotaProbe checks the host muse CLI. A check that did not finish is
// unanswered: it never publishes a login refusal.
func museQuotaProbe(read museLoginRead, run loginCheckRun) quotaProbeFunc {
	return func(ctx context.Context, q *quotaState) {
		q.runLoginCheck(ctx, loginKey{harness: agent.UsageHarnessMuse}, run, func(ctx context.Context) loginCheckResult {
			checkedAt := agent.ISOTime(time.Now())
			probed := agent.MakeUsageLimits(checkedAt, nil)
			if err := read(ctx); err != nil {
				probed = agent.MakeUnavailableUsageLimits(checkedAt, agent.UsageUnavailableProbeFailed, "Muse did not answer the usage request.")
				probed.Unavailable.Answered = !errors.Is(err, agent.ErrProbeUnfinished)
			}
			return loginCheckResult{limits: probed, record: func(at time.Time) {
				q.noteMuseProbe(museHostSessionAccountID, probed, at)
			}}
		})
	}
}

// quotaPoller runs the daemon's live quota reads: one codex
// `account/rateLimits/read`, one claude usage read and one muse login
// check per probe interval, sooner after one that got no answer
// (loginClock), each fed into the quota cache behind the heartbeat quota
// field. Every harness has its own goroutine, so a slow provider delays
// neither another harness's checks nor a heartbeat, which only reads the
// cache. Lifecycle mirrors the other daemon services: Start is
// idempotent, Stop cancels the goroutines.
type quotaPoller struct {
	quota  *quotaState
	probes map[string]quotaProbeFunc
	// antigravityInterval returns the Antigravity read interval in force;
	// the loop asks for it at every tick. The Antigravity probe is never
	// due while it is nil or returns zero; its first read is one interval
	// after Start (antigravityFrom).
	antigravityInterval func() time.Duration
	// antigravityFrom is when the current wait began: Start, or the tick
	// that saw the interval in force change. antigravityScheduled is the
	// interval that wait runs on. Only Start and the Antigravity loop touch
	// them.
	antigravityFrom      time.Time
	antigravityScheduled time.Duration

	mu      sync.Mutex
	cancel  context.CancelFunc
	running bool
}

// newQuotaPoller builds a poller over q. probes maps harness name to
// its live read; a missing entry means that harness is not probed
// (its cache entry, if any, only moves on streamed updates).
func newQuotaPoller(q *quotaState, probes map[string]quotaProbeFunc) *quotaPoller {
	return &quotaPoller{quota: q, probes: probes}
}

// Start launches one probe goroutine per harness. Probes that are due
// fire within about a second of Start (the loop floors its first wait),
// so a freshly started daemon reports quota on its first beats; each
// goroutine then sleeps until its harness comes due. Subsequent calls
// are no-ops.
func (p *quotaPoller) Start() {
	if p == nil {
		return
	}
	// Asked before taking p.mu: the interval reads the daemon's config and
	// policies under their own locks.
	scheduled := p.currentAntigravityInterval()
	p.mu.Lock()
	if p.running || p.quota == nil || len(p.probes) == 0 {
		p.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.running = true
	p.antigravityFrom = time.Now()
	p.antigravityScheduled = scheduled
	p.mu.Unlock()

	for harness, probe := range p.probes {
		if probe != nil {
			go p.loop(ctx, harness)
		}
	}
}

// Stop terminates the probe goroutines. Safe to call multiple times.
func (p *quotaPoller) Stop() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.running {
		return
	}
	p.cancel()
	p.running = false
}

// loop probes the harness when it is due, then sleeps until its next due
// time. Waits floor at one second so a probe that somehow leaves its harness
// due cannot spin the loop.
func (p *quotaPoller) loop(ctx context.Context, harness string) {
	for {
		wait := p.untilNextDue(harness, time.Now())
		if wait < time.Second {
			wait = time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		p.probeDue(ctx, harness)
		if ctx.Err() != nil {
			return
		}
	}
}

// dueAt is when the harness's probe is next due, zero when it is due now;
// scheduled is false while the harness has no periodic probe at all.
func (p *quotaPoller) dueAt(harness string, now time.Time) (due time.Time, scheduled bool) {
	if harness != agent.UsageHarnessAntigravity {
		return p.quota.quotaProbeDueAt(harness, now), true
	}
	// Asked first: a changed interval restarts the wait (antigravityFrom).
	interval := p.antigravitySchedule(now)
	return p.quota.antigravityDueAt(now, p.antigravityFrom, interval)
}

// untilNextDue is the wait until the harness is due; zero when it is due
// now. For Antigravity it is at most antigravityIntervalRecheck, so a change
// of the interval in force is seen soon after it happens.
func (p *quotaPoller) untilNextDue(harness string, now time.Time) time.Duration {
	due, scheduled := p.dueAt(harness, now)
	wait := antigravityIntervalRecheck
	if scheduled {
		wait = 0
		if !due.IsZero() {
			wait = due.Sub(now)
		}
	}
	if harness == agent.UsageHarnessAntigravity {
		return min(wait, antigravityIntervalRecheck)
	}
	return wait
}

// antigravityIntervalRecheck is the longest the poller sleeps without
// asking for the Antigravity interval in force again. Asking runs nothing.
const antigravityIntervalRecheck = time.Minute

// currentAntigravityInterval asks for the interval in force; zero without
// a source.
func (p *quotaPoller) currentAntigravityInterval() time.Duration {
	if p.antigravityInterval == nil {
		return 0
	}
	return p.antigravityInterval()
}

// antigravitySchedule returns the Antigravity interval in force at now.
// When it differs from the interval the current wait runs on, the wait
// restarts at now, so the next periodic read is one new interval away: a
// new push or a changed interval never makes a read due by itself, and
// since every interval is at least the read gap and the last program start
// is never later than now, the wait never ends inside the gap that start
// opened.
func (p *quotaPoller) antigravitySchedule(now time.Time) time.Duration {
	interval := p.currentAntigravityInterval()
	if interval != p.antigravityScheduled {
		p.antigravityScheduled = interval
		p.antigravityFrom = now
	}
	return interval
}

// probeDue runs the harness's probe when it is due. Each login check inside
// it is bounded by its own limit (runLoginCheck); Antigravity's probe only
// starts its read, which the adapter's own usage time limit bounds.
func (p *quotaPoller) probeDue(ctx context.Context, harness string) {
	due, scheduled := p.dueAt(harness, time.Now())
	if !scheduled || !due.IsZero() || ctx.Err() != nil {
		return
	}
	p.probes[harness](ctx, p.quota)
	if ctx.Err() == nil {
		slog.Debug("daemon: quota probe attempted", "harness", harness)
	}
}
