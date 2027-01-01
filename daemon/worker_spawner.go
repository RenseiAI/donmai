package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/daemon/seatbudget"
	"github.com/RenseiAI/donmai/daemon/seatqos"
	"github.com/RenseiAI/donmai/internal/interview"
	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
	"github.com/RenseiAI/donmai/runtime/workarea"
)

// Compile-time assertion that WorkerSpawner satisfies the
// ActiveWorkareaProvider contract consumed by WorkareaArchiveRegistry.
// The runtime wires the spawner in via NewWorkareaArchiveRegistry's
// ActiveProvider option (see Daemon.workareaArchiveRegistry()), so the
// /api/daemon/workareas list and inspect endpoints return live-pool
// members rather than archives only.
var _ ActiveWorkareaProvider = (*WorkerSpawner)(nil)

// preSpawnHookError marks a spawn refused by the pre-spawn hook (credential
// resolution, environment assembly, or any host-side prerequisite the hook
// enforces). The message keeps the historical "pre-spawn hook: ..." shape;
// the type lets the NACK path classify the refusal as a host defect that is
// safe to redeliver, as opposed to a defect in the session itself.
type preSpawnHookError struct {
	err error
}

func (e *preSpawnHookError) Error() string {
	if e == nil || e.err == nil {
		return "pre-spawn hook refused the spawn"
	}
	return "pre-spawn hook: " + e.err.Error()
}

func (e *preSpawnHookError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// SpawnerOptions configure a WorkerSpawner.
type SpawnerOptions struct {
	// SessionReadToken reports the live per-session read credential for
	// a session id, minted at accept time and deleted with the detail it
	// names. The spawner states the token in the spawned worker's
	// environment so the worker can read its own session detail without
	// holding the operator control token. Nil (tests, embedders that
	// never mint one) states nothing — the worker's read then follows
	// the daemon's operator-credential path.
	SessionReadToken func(sessionID string) (string, bool)
	Projects         []ProjectConfig
	// EnabledProjectIDs is the authoritative project-admission set. When nil,
	// IDs are derived from Projects for legacy callers.
	EnabledProjectIDs []string
	// ProjectAdmissionMode is the machine owner's standing consent decision:
	// ProjectAdmissionModeEnumerated (default) admits only EnabledProjectIDs;
	// ProjectAdmissionModeAllRouted admits any project the orchestrator routes
	// here. Empty reads as enumerated, so an embedder that never sets it keeps
	// today's behaviour exactly.
	ProjectAdmissionMode  string
	MaxConcurrentSessions int
	// WorkerCommand is the command to run for each accepted session. The
	// caller may pass arbitrary args; the session-specific environment is
	// added on top of os.Environ() at spawn time.
	//
	// When empty, a short-lived /bin/sh stub is used that prints
	// "session-started:<id>" and exits 0 — sufficient for testing the
	// daemon's accept/lifecycle path without launching real worker binaries.
	WorkerCommand []string
	// BaseEnv is the environment injected into every worker process.
	BaseEnv map[string]string

	// DaemonControlURL returns the base URL of the control API the spawning
	// daemon is serving. Its result is exported to every worker as
	// EnvDaemonControlURL, overriding anything BaseEnv or the operator's own
	// environment carries.
	//
	// It is a function, not a string, because the answer is not knowable when
	// the spawner is constructed: the listener may still be binding, and an
	// ephemeral port is only decided by the kernel. It is consulted once per
	// spawn.
	//
	// Nil, or a func returning "", leaves the variable unset — the worker then
	// falls back to its own default, which is right only for a daemon on the
	// well-known port.
	DaemonControlURL func() string

	// OnPreSpawn is an optional hook invoked once per spawn, immediately
	// before the child process is exec'd. It receives the final SessionSpec
	// and the env slice that would otherwise be exec'd, and returns the env
	// slice that will actually be exec'd plus an optional error.
	//
	// Callers may use this to layer per-session env entries (e.g.,
	// credentials resolved at spawn time) over the spawner's BaseEnv.
	// BaseEnv is set once at spawner construction and cannot express
	// per-session values; this hook is the extension point for callers
	// that need to compute env entries from the inbound SessionSpec.
	//
	// The hook runs AFTER the BaseEnv + SessionSpec.Env composition, so
	// returned entries can both add new keys and override BaseEnv keys.
	//
	// The hook MUST NOT block on I/O paths that can hang indefinitely.
	// Spawn latency budget is on the order of 250ms; if the hook needs
	// to do I/O, it should have its own timeout.
	//
	// Returning a non-nil error aborts the spawn: AcceptWork returns the
	// error to the caller without starting the child process. This is the
	// fail-closed path for callers that must deny a spawn when a required
	// credential is unavailable (e.g. byok/metered/shared sessions where
	// the credential snapshot gate returns 403). For transient failures
	// that should not block the spawn, callers should return (env, nil)
	// with a sentinel env var (e.g. DONMAI_CREDENTIAL_SNAPSHOT_FAILED=1)
	// so the agent can retry via its own fallback.
	//
	// A nil env slice return with a nil error is equivalent to returning
	// the input env unchanged (no-op, same as the nil hook case).
	OnPreSpawn func(spec SessionSpec, env []string) ([]string, error)

	// OnSpawnAborted is the optional rollback partner for OnPreSpawn. It is
	// invoked synchronously exactly once when OnPreSpawn returned nil (and
	// therefore transferred ownership of any resources it acquired) but the
	// launch then failed before a worker ran: the session's scratch
	// directory could not be prepared from the env the hook returned, the
	// shim launcher failed, or cmd.Start failed. The error is the same
	// error AcceptWork returns.
	//
	// It is deliberately NOT invoked when OnPreSpawn itself fails: the hook
	// never transferred ownership, so it remains responsible for releasing
	// anything acquired before returning its error. It is also never invoked
	// after a successful start; SessionEventEnded owns cleanup from that point.
	// A nil hook is a no-op.
	OnSpawnAborted func(spec SessionSpec, err error)

	// ExternalOccupancy reports capacity slots held on this host by sessions the
	// spawner does not parent — per-session shims it launched, adopted, or
	// quarantined (ADR-2026-08-17 §D7).
	//
	// Admission has to see them, not just the heartbeat. A shim-owned session
	// never enters this spawner's own registry by design, so a host that advertised
	// its occupancy honestly and then admitted against its direct-child count
	// alone would still double-book itself — accepting work it has no core to run.
	// Nil reads as zero, which is correct for an embedder with no shims.
	ExternalOccupancy func() int

	// ExternalSessionIDs reports unresolved external session identities. It runs
	// under the spawner mutex and must not reenter any spawner API. The supplier
	// must never hold its own lock while calling back into this spawner.
	// Returned IDs are deduplicated against owned sessions and reservations.
	ExternalSessionIDs func() []string

	// ExternalOwnedSessionIDs reports session identities held outside this
	// spawner whose slots ExternalOccupancy ALREADY charges — per-session
	// shims it launched, adopted or quarantined. The duplicate-accept guard
	// refuses them; capacity admission does not count them a second time.
	// Same locking contract as ExternalSessionIDs.
	ExternalOwnedSessionIDs func() []string

	// ShimOwns, when non-nil, is the stable ownership selector consulted before
	// ShimSpawn or OnPreSpawn. False goes directly to the ordinary child path;
	// true requires ShimSpawn to return a handle or error and may never silently
	// fall through. The selector must depend only on immutable daemon config and
	// the supplied spec so ownership cannot change between selection and launch.
	//
	// Nil preserves the original ShimSpawn contract for external embedders whose
	// callback makes the combined decision. The built-in daemon always supplies
	// this selector. Keeping selection ahead of OnPreSpawn is load-bearing:
	// otherwise a direct fallback invokes credential/resource acquisition twice.
	ShimOwns func(spec SessionSpec) bool

	// ShimOwnershipDecision, when non-nil, is the stable ownership selector
	// that also returns the closed directOwnershipReason when declining shim
	// ownership. When set, it takes precedence over ShimOwns.
	ShimOwnershipDecision func(spec SessionSpec) (shimOwned bool, directReason string)

	// ShimSpawn, when non-nil, is consulted for selected sessions BEFORE the
	// ordinary direct-child spawn (ADR-2026-08-17 §D1/§D11).
	//
	// With ShimOwns nil it returns a handle when the session was launched under
	// per-session shim ownership, and (nil, nil) when it was not. With ShimOwns
	// non-nil, a selected launch returning (nil, nil) is an invariant violation
	// and fails closed instead of downgrading to direct ownership.
	//
	// A non-nil error fails the accept, fail-closed. A session the daemon
	// intended to launch under a shim must not silently become a
	// daemon-parented child that dies with the next upgrade.
	ShimSpawn func(spec SessionSpec, project ProjectConfig, env []string) (*SessionHandle, error)

	// SessionTmpRecordDir holds the executor-side record of created
	// per-session scratch directories (see session_tmpdir.go). When set,
	// creations are persisted there and SweepSessionTmpDirs reclaims
	// recorded directories of sessions that are no longer running. Empty
	// disables persistence: claims are tracked in memory only, and the
	// startup sweep is a no-op.
	SessionTmpRecordDir string

	// SessionTmpDerivedPrefix, when non-empty, gives every session whose
	// final spawn env declares no DONMAI_SESSION_TMPDIR a scratch directory
	// of the spawner's own: /tmp/<prefix><12 random hex digits>, created,
	// bound and removed exactly like a declared one, and stated to the
	// worker as DONMAI_SESSION_TMPDIR. A declared value always wins. Empty
	// disables derivation: an undeclared session inherits the daemon's own
	// TMPDIR, TMP and TEMP. The daemon sets it from its sessionScratch.derive
	// setting (SessionScratchConfig): off clears it whatever an embedder
	// pinned; on keeps an embedder-pinned prefix and otherwise sets
	// DefaultSessionTmpDerivedPrefix. The prefix must keep the name inside
	// [A-Za-z0-9._-] and the path within the socket-path budget (see
	// session_tmpdir.go); a prefix that does not refuses every undeclared
	// launch with an error naming the rule it broke.
	SessionTmpDerivedPrefix string

	// WorktreeParentDir is the directory under which the spawned worker
	// creates each per-session worktree (<WorktreeParentDir>/<sessionID>).
	// It MUST match the parent the worker resolves (the worker uses
	// statepath.Resolve("worktrees", …) when no --worktree-dir override is
	// passed), so the daemon can publish the worktree path on the
	// SessionHandle without spawning anything. When empty, the spawner
	// leaves SessionHandle.WorktreePath empty (a local reader then falls
	// back to a per-session detail call). The daemon sets this to the same
	// statepath-resolved default the worker uses.
	WorktreeParentDir string

	// Now lets tests deterministically clock acceptedAt timestamps.
	Now func() time.Time
	// SeatBudget is the resolved per-seat resource budget applied to
	// every session this spawner starts. Zero value disables budgeting:
	// seats spawn exactly as before and report mode "none". The daemon
	// wires its resolved config budget here; embedders that compose
	// their own spawner may resolve one with seatbudget.Resolve.
	SeatBudget SeatBudget `yaml:"-" json:"-"`
	// SeatQoS is the opt-in per-seat scheduling class applied to every
	// session this spawner starts. Empty (or default) spawns seats
	// exactly as before; utility or background wraps the seat worker on
	// macOS so the seat prefers efficiency cores (utility) or runs at
	// the lowest band (background) while the daemon itself stays at
	// default. The daemon wires its configured class here; embedders
	// compose the value with seatqos.Parse. Guarded by seatQoSMu beside
	// the budget lock because SetSeatQoS swaps it while spawns read it.
	SeatQoS string `yaml:"-" json:"-"`
	// Stdout is where worker stdout is forwarded with a "[worker:<id>]"
	// prefix. Defaults to os.Stdout. Set to io.Discard in tests.
	StdoutPrefixWriter PrefixedWriter
	StderrPrefixWriter PrefixedWriter
}

// PrefixedWriter is the minimal sink interface used by the spawner to emit
// child stdout/stderr. Implementations are responsible for prefixing each
// line with the worker tag and must return promptly. After a terminal pipe-close
// deadline, a blocked writer is detached from session ownership so it cannot
// retain the worker slot indefinitely.
type PrefixedWriter interface {
	WriteWorkerLine(workerID, line string)
}

// SessionEvent is emitted on the spawner's events channel.
type SessionEvent struct {
	Kind    SessionEventKind
	Handle  SessionHandle
	Spec    SessionSpec
	ExitErr error
}

// SessionEventKind identifies the kind of SessionEvent.
type SessionEventKind string

// Session event kind constants.
const (
	SessionEventStarted SessionEventKind = "started"
	SessionEventEnded   SessionEventKind = "ended"
)

// pumpDrainGrace bounds the post-exit interval during which the session reaper
// lets stdout/stderr pumps drain naturally. It is armed only after cmd.Wait has
// observed the direct child exit and a descendant may still hold an inherited
// write end; an ordinary running worker never owns this deadline.
const pumpDrainGrace = 10 * time.Second

// pumpCloseJoinGrace bounds the final join after the terminal reaper closes its
// pipe readers. A PrefixedWriter is external code and can block after a reader
// has been closed; such a writer must not retain the terminal session or its
// capacity forever. This interval is reachable only after direct-child exit and
// the output-drain deadline, never while an ordinary worker is running.
const pumpCloseJoinGrace = 250 * time.Millisecond

// pumpDrainTimer is the minimal stoppable timer the terminal pump-drain path
// needs. Keeping it narrow lets lifecycle tests advance the deadline without
// waiting for wall-clock time.
type pumpDrainTimer interface {
	C() <-chan time.Time
	Stop() bool
}

type realPumpDrainTimer struct {
	timer *time.Timer
}

func (t *realPumpDrainTimer) C() <-chan time.Time { return t.timer.C }
func (t *realPumpDrainTimer) Stop() bool          { return t.timer.Stop() }

// WorkerSpawner manages the lifecycle of worker child processes.
type WorkerSpawner struct {
	direct *directSessions
	opts   SpawnerOptions

	mu sync.Mutex
	// seatBudgetMu guards seatBudget separately from mu: SetSeatBudget
	// swaps the share from the config watcher while AcceptWork/spawn
	// read it unlocked, so sharing mu would either race or serialize
	// every spawn on admission. A struct value races under -race even
	// when both sides hold no common lock — hence the dedicated RWMutex.
	seatBudgetMu sync.RWMutex
	seatBudget   SeatBudget
	// seatQoSMu guards seatQoS separately from mu for the same reason
	// the budget has its own lock: SetSeatQoS swaps it from the config
	// watcher while AcceptWork/spawn run unlocked.
	seatQoSMu      sync.RWMutex
	seatQoS        string
	sessions       map[string]*spawnedSession
	sessionTmpDirs map[string]sessionTmpClaim
	// sessionTmpRecordMu serializes every crash-recovery record
	// read-modify-save (prepare, forget, sweep) so concurrent launches
	// or a reaper cleanup overlapping a launch cannot overwrite each
	// other's entries and leak a directory past a restart.
	sessionTmpRecordMu     sync.Mutex
	pendingScratch         func(string, string) bool
	removeScratch          func(string) error
	sessionHistory         map[string]struct{}
	sessionHistoryOrder    []string
	admission              spawnerAdmissionMode
	spawnReservations      map[string]struct{}
	shimSpawnReservations  map[string]struct{}
	outputCut              chan struct{} // closed near the end of a stop; see cutOutput
	outputCutOnce          sync.Once
	extraProjects          []ProjectConfig // satellite/additional org projects; never clobbered by SetProjects
	extraEnabledProjectIDs map[string]struct{}
	terminateProcessGroup  func(*exec.Cmd) error
	killProcessGroup       func(*exec.Cmd) error
	waitProcessGroup       func(*exec.Cmd, time.Duration) processGroupWaitResult
	startCommand           func(*exec.Cmd) error

	// These per-spawner lifecycle seams are nil in production. Tests inject a
	// controllable drain timer and synchronize at the running and fully-joined
	// pump boundaries without waiting for a wall-clock deadline.
	pumpDrainTimerFactory func(time.Duration) pumpDrainTimer
	reaperRunning         func()
	// runningPhaseContextDone may replace the cancellation arm immediately
	// before the direct-child running select. It is nil in production.
	runningPhaseContextDone func(context.Context, <-chan error, <-chan struct{}) <-chan struct{}
	afterPumpsJoined        func()
	// afterPumpDrainDeadlineSelected blocks the narrow terminal-drain edge after
	// its timer wins but before the reaper claims process-group termination. It
	// is nil in production.
	afterPumpDrainDeadlineSelected func()

	// drainBeforeContextSnapshot is a deterministic test seam for the narrow
	// deadline edge where the final owner clears the last entry while DrainContext
	// is selecting ctx.Done. It is nil in production.
	drainBeforeContextSnapshot func()

	beforeSessionCleanup func(SessionEvent) // set before publishing the spawner

	listenersMu sync.Mutex
	listeners   []func(SessionEvent)
}

const sessionHistoryLimit = 4096

// spawnerAdmissionMode represents the spawner's admission posture.
type spawnerAdmissionMode uint8

const (
	// spawnerAdmissionAll admits both shim-selected and direct-owned launches.
	spawnerAdmissionAll spawnerAdmissionMode = iota
	// spawnerAdmissionDirectOwnedDrain admits shim-selected launches and refuses
	// direct-path launches with *DirectOwnedDrainAdmissionError.
	spawnerAdmissionDirectOwnedDrain
	// spawnerAdmissionClosed refuses all new launches (paused or full drain).
	spawnerAdmissionClosed
)

// groupTerminationOwner atomically resolves whether operator cancellation or
// natural reaping owns process-group termination for one live generation.
type groupTerminationOwner uint8

const (
	groupTerminationOpen groupTerminationOwner = iota
	groupTerminationOperator
	groupTerminationNatural
)

type spawnedSession struct {
	handle                SessionHandle
	cmd                   *exec.Cmd
	cancel                context.CancelFunc
	released              chan struct{}
	spec                  SessionSpec
	sessionTmp            sessionTmpClaim       // zero when the session carries no scratch directory
	stopRequested         bool                  // guarded by WorkerSpawner.mu
	forceKillRequested    bool                  // guarded by WorkerSpawner.mu
	groupTerminationOwner groupTerminationOwner // guarded by WorkerSpawner.mu
	terminationGrace      time.Duration         // guarded by WorkerSpawner.mu; SIGTERM to SIGKILL, zero = sessionTerminationGrace
	terminal              bool                  // guarded by WorkerSpawner.mu; Ended delivery owns this generation
}

// NewWorkerSpawner constructs a spawner. Workers will not be spawned until
// AcceptWork is called.
func NewWorkerSpawner(opts SpawnerOptions) *WorkerSpawner {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.MaxConcurrentSessions <= 0 {
		opts.MaxConcurrentSessions = 8
	}
	opts.EnabledProjectIDs = normalizeSpawnerEnabledIDs(opts.EnabledProjectIDs, opts.Projects)
	opts.ProjectAdmissionMode = normalizeProjectAdmissionMode(opts.ProjectAdmissionMode)
	return &WorkerSpawner{
		opts:                   opts,
		seatBudget:             opts.SeatBudget,
		seatQoS:                opts.SeatQoS,
		sessions:               make(map[string]*spawnedSession),
		spawnReservations:      make(map[string]struct{}),
		shimSpawnReservations:  make(map[string]struct{}),
		sessionHistory:         make(map[string]struct{}),
		admission:              spawnerAdmissionAll,
		extraEnabledProjectIDs: make(map[string]struct{}),
		outputCut:              make(chan struct{}),
		terminateProcessGroup:  terminateSessionProcessGroup,
		killProcessGroup:       killSessionProcessGroup,
		waitProcessGroup:       waitSessionProcessGroup,
		startCommand:           func(cmd *exec.Cmd) error { return cmd.Start() },
		pumpDrainTimerFactory: func(d time.Duration) pumpDrainTimer {
			return &realPumpDrainTimer{timer: time.NewTimer(d)}
		},
	}
}

func normalizeSpawnerEnabledIDs(explicit []string, projects []ProjectConfig) []string {
	if explicit != nil {
		return normalizeProjectIDs(explicit)
	}
	return projectIDsFromRepositories(projects)
}

// On registers a session-event listener. Listeners are invoked synchronously
// from the spawner goroutine; do not block them.
func (s *WorkerSpawner) On(fn func(SessionEvent)) {
	s.listenersMu.Lock()
	defer s.listenersMu.Unlock()
	s.listeners = append(s.listeners, fn)
}

func (s *WorkerSpawner) emit(ev SessionEvent) {
	s.listenersMu.Lock()
	listeners := append([]func(SessionEvent){}, s.listeners...)
	s.listenersMu.Unlock()
	for _, fn := range listeners {
		fn(ev)
	}
}

// ActiveCount returns the number of in-flight sessions across all run modes.
func (s *WorkerSpawner) ActiveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// ActiveInteractiveCount returns the number of in-flight interactive-occupancy
// sessions. Both the PTY "interactive" mode and legacy "interview" mode count;
// headless and unknown modes do not.
func (s *WorkerSpawner) ActiveInteractiveCount() int {
	_, interactive := s.ActiveSessionCounts()
	return interactive
}

// ActiveSessionCounts returns one coherent occupancy snapshot: active is the
// unclassed count across every run mode, while activeInteractive is the union of
// PTY "interactive" and legacy "interview" sessions. Both values are derived
// while holding the same lock, so concurrent session starts/stops cannot produce
// activeInteractive > active.
func (s *WorkerSpawner) ActiveSessionCounts() (active, activeInteractive int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	active = len(s.sessions)
	for _, ss := range s.sessions {
		switch ss.spec.Mode {
		case interactiveRunMode, interview.InterviewRunMode:
			activeInteractive++
		}
	}
	return active, activeInteractive
}

// IsAccepting reports whether the spawner is currently accepting all work
// (neither paused/closed nor draining direct-owned sessions).
func (s *WorkerSpawner) IsAccepting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.admission == spawnerAdmissionAll
}

// admissionMode returns the spawner's current admission posture.
func (s *WorkerSpawner) admissionMode() spawnerAdmissionMode {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.admission
}

// setAdmissionMode sets the spawner's admission posture directly.
func (s *WorkerSpawner) setAdmissionMode(mode spawnerAdmissionMode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.admission = mode
}

// ActiveSessions returns a snapshot of the current session handles.
func (s *WorkerSpawner) ActiveSessions() []SessionHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]SessionHandle, 0, len(s.sessions))
	for _, ss := range s.sessions {
		h := ss.handle
		if h.Ownership == "" {
			h.Ownership = afclient.SessionOwnershipDirect
		}
		out = append(out, h)
	}
	return out
}

// normalizeBlockingSessionMode renders SessionSpec.Mode for operator-facing
// blocking-session reports; an empty mode is headless.
func normalizeBlockingSessionMode(mode string) string {
	if mode == "" {
		return "headless"
	}
	return mode
}

// DirectOwnedBlockingSessions returns the total count of direct-owned sessions
// and a secret-free list sorted by sessionId and capped at
// afclient.MaxBlockingSessions (50).
func (s *WorkerSpawner) DirectOwnedBlockingSessions() (int, []afclient.DaemonBlockingSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := len(s.sessions)
	if total == 0 {
		return 0, nil
	}
	list := make([]afclient.DaemonBlockingSession, 0, total)
	for id, ss := range s.sessions {
		sessionID := ss.handle.SessionID
		if sessionID == "" {
			sessionID = id
		}
		list = append(list, afclient.DaemonBlockingSession{
			SessionID:             sessionID,
			Mode:                  normalizeBlockingSessionMode(ss.spec.Mode),
			DirectOwnershipReason: ss.handle.DirectOwnershipReason,
		})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].SessionID < list[j].SessionID })
	if len(list) > afclient.MaxBlockingSessions {
		list = list[:afclient.MaxBlockingSessions]
	}
	return total, list
}

// ActiveSeat is one in-flight spawner seat with the admitted run mode the
// handle alone does not carry. The mode is the fact the seat-state activity
// ladder votes from — never inferred from the handle.
type ActiveSeat struct {
	Handle SessionHandle
	// Mode is the admitted SessionSpec.Mode ("", "interactive",
	// "interview", ...).
	Mode string
}

// ActiveSeats returns a snapshot of the in-flight seats with their admitted
// run modes, sampled under one lock so the mode always belongs to the
// handle it rides with.
func (s *WorkerSpawner) ActiveSeats() []ActiveSeat {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ActiveSeat, 0, len(s.sessions))
	for _, ss := range s.sessions {
		out = append(out, ActiveSeat{Handle: ss.handle, Mode: ss.spec.Mode})
	}
	return out
}

// ActiveWorkareas projects the spawner's in-flight sessions onto the
// canonical afclient.WorkareaSummary wire shape so the WorkareaArchiveRegistry
// can union live-pool members with on-disk archives in the GET
// /api/daemon/workareas response (Wave 11 / S5; ADR-2026-05-07-daemon-
// http-control-api.md §D4a).
//
// The projection is pull-based — the spawner holds no separate workarea
// map; each call materialises summaries from the live `sessions` map under
// the same `mu` lock that ActiveSessions uses. ProjectID is resolved via
// the project allowlist using the same matcher AcceptWork applies. The
// summary's ID is the spawner's session id so /api/daemon/workareas/<id>
// reaches the live entry.
//
// Output is sorted by SessionID for deterministic test assertions.
func (s *WorkerSpawner) ActiveWorkareas() []afclient.WorkareaSummary {
	versioned := s.ActiveWorkareasV1()
	out := make([]afclient.WorkareaSummary, len(versioned))
	for index := range versioned {
		out[index] = versioned[index].Legacy()
	}
	return out
}

// ActiveWorkareasV1 returns additive session-root-v1 layout metadata.
func (s *WorkerSpawner) ActiveWorkareasV1() []afclient.WorkareaSummaryV1 {
	out, err := s.ActiveWorkareasStrictV1()
	if err == nil {
		return out
	}
	// Source compatibility for legacy embedders that consumed this errorless
	// projection before physical accounting existed. The daemon registry uses
	// ActiveWorkareasStrictV1 and never takes this fallback.
	s.mu.Lock()
	defer s.mu.Unlock()
	out = make([]afclient.WorkareaSummaryV1, 0, len(s.sessions))
	for _, session := range s.sessions {
		project := s.findProjectForSpecLocked(session.spec)
		if session.spec.ProjectID == "" {
			project = s.findProjectLocked(session.spec.Repository)
		}
		projectID := session.spec.ProjectID
		if project != nil {
			projectID = project.ID
		}
		summary := afclient.WorkareaSummaryV1{
			ID: session.spec.SessionID, Kind: afclient.WorkareaKindActive, Status: afclient.WorkareaStatusReady,
			Repository: session.spec.Repository, Ref: session.spec.Ref, SessionID: session.spec.SessionID, ProjectID: projectID,
			WorkareaRoot: session.handle.WorkareaRoot, RepositoryWorktreePath: session.handle.WorktreePath,
		}
		if timestamp, parseErr := time.Parse(time.RFC3339, session.handle.AcceptedAt); parseErr == nil {
			summary.AcquiredAt = &timestamp
		}
		out = append(out, summary)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out
}

// ActiveWorkareasStrict preserves the original source-compatible projection.
func (s *WorkerSpawner) ActiveWorkareasStrict() ([]afclient.WorkareaSummary, error) {
	versioned, err := s.ActiveWorkareasStrictV1()
	if err != nil {
		return nil, err
	}
	legacy := make([]afclient.WorkareaSummary, len(versioned))
	for index := range versioned {
		legacy[index] = versioned[index].Legacy()
	}
	return legacy, nil
}

// ActiveWorkareasStrictV1 projects complete root ownership and fails closed
// when any live root cannot be declared or physically accounted. Shared
// participants collapse onto their one declaration WorkareaID so one allocation
// is charged once.
func (s *WorkerSpawner) ActiveWorkareasStrictV1() ([]afclient.WorkareaSummaryV1, error) {
	s.mu.Lock()
	type snapshot struct {
		handle    SessionHandle
		spec      SessionSpec
		projectID string
	}
	snapshots := make([]snapshot, 0, len(s.sessions))
	for _, ss := range s.sessions {
		project := s.findProjectForSpecLocked(ss.spec)
		if ss.spec.ProjectID == "" {
			project = s.findProjectLocked(ss.spec.Repository)
		}
		projectID := ss.spec.ProjectID
		if project != nil {
			projectID = project.ID
		}
		snapshots = append(snapshots, snapshot{handle: ss.handle, spec: ss.spec, projectID: projectID})
	}
	s.mu.Unlock()

	out := make([]afclient.WorkareaSummaryV1, 0, len(snapshots))
	seenRoots := make(map[string]struct{})
	for _, item := range snapshots {
		root := item.handle.WorkareaRoot
		if root == "" {
			root = item.handle.WorktreePath
		}
		if root == "" || item.handle.WorktreePath == "" {
			return nil, fmt.Errorf("daemon: active session %q has no accountable workarea path", item.spec.SessionID)
		}
		rootHandle, err := workarea.OpenRootExact(workarea.RootPath(root), workarea.FileIdentity{})
		if err != nil {
			return nil, fmt.Errorf("daemon: pin active workarea %q: %w", item.spec.SessionID, err)
		}
		summary := afclient.WorkareaSummaryV1{
			ID:                     item.spec.SessionID,
			Kind:                   afclient.WorkareaKindActive,
			Status:                 afclient.WorkareaStatusReady,
			Repository:             item.spec.Repository,
			Ref:                    item.spec.Ref,
			SessionID:              item.spec.SessionID,
			ProjectID:              item.projectID,
			WorkareaRoot:           root,
			RepositoryWorktreePath: item.handle.WorktreePath,
		}
		groupKey := "legacy:" + filepath.Clean(root)
		if filepath.Clean(root) != filepath.Clean(item.handle.WorktreePath) {
			record, err := workarea.ReadDeclarationRoot(rootHandle)
			if err != nil {
				_ = rootHandle.Close()
				return nil, fmt.Errorf("daemon: read active workarea declaration for %q: %w", item.spec.SessionID, err)
			}
			if err := workarea.ValidateDeclaredRootHandle(rootHandle, record); err != nil {
				_ = rootHandle.Close()
				return nil, fmt.Errorf("daemon: validate active workarea declaration for %q: %w", item.spec.SessionID, err)
			}
			groupKey = "nested:" + record.WorkareaID
			summary.ID = record.WorkareaID
			summary.SessionID = record.SessionID
			selectedMatched := false
			for _, repository := range record.Repositories {
				path := filepath.Join(root, repository.Leaf)
				selectedMatched = selectedMatched || filepath.Clean(path) == filepath.Clean(item.handle.WorktreePath)
				summary.Repositories = append(summary.Repositories, afclient.WorkareaRepository{
					Name: repository.Name, Leaf: repository.Leaf, Path: path,
					Role: string(repository.Role), Authority: string(repository.Authority),
					RequestedRef: repository.RequestedRef, ResolvedRef: repository.ResolvedRef,
					SourceDigest: repository.SourceDigest, SparsePaths: append([]string(nil), repository.SparsePaths...),
				})
			}
			if !selectedMatched {
				_ = rootHandle.Close()
				return nil, fmt.Errorf("daemon: selected repository path for %q is not the declared selection", item.spec.SessionID)
			}
		}
		if _, duplicate := seenRoots[groupKey]; duplicate {
			_ = rootHandle.Close()
			continue
		}
		seenRoots[groupKey] = struct{}{}
		usage, err := workarea.PhysicalUsageRoot(rootHandle)
		_ = rootHandle.Close()
		if err != nil {
			return nil, fmt.Errorf("daemon: account active workarea %q: %w", item.spec.SessionID, err)
		}
		summary.SizeBytes = usage
		// handle.AcceptedAt is RFC3339 today; surface it on the wire as
		// AcquiredAt (the active-only "session admitted to pool" stamp).
		// Parse failures yield nil — better than a zero-time pointer
		// that JSON-encodes as "0001-01-01T00:00:00Z".
		if ts, err := time.Parse(time.RFC3339, item.handle.AcceptedAt); err == nil {
			t := ts
			summary.AcquiredAt = &t
		}
		out = append(out, summary)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out, nil
}

// Pause stops accepting new work but leaves running sessions alive.
func (s *WorkerSpawner) Pause() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.admission = spawnerAdmissionClosed
}

// pauseAndWaitSpawnReservations closes admission and waits until every claim
// that crossed the old admission edge has either published its live owner or
// aborted. A restart snapshot taken before this settles can omit a shim whose
// launch is already in flight.
func (s *WorkerSpawner) pauseAndWaitSpawnReservations(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.Pause()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		s.mu.Lock()
		pending := len(s.spawnReservations)
		s.mu.Unlock()
		if pending == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Resume restores accepting state.
func (s *WorkerSpawner) Resume() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.admission = spawnerAdmissionAll
}

// SetMaxConcurrentSessions updates the local session capacity used for future
// AcceptWork decisions. Existing sessions are never interrupted.
func (s *WorkerSpawner) SetMaxConcurrentSessions(n int) error {
	if n < 0 {
		return errors.New("max concurrent sessions must be >= 0")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts.MaxConcurrentSessions = n
	return nil
}

// MaxConcurrentSessions returns the live session capacity future AcceptWork
// decisions are admitted against. It mirrors the ceiling SetMaxConcurrentSessions
// last installed — the constructor default until the first set — so a claim
// gate consulting it agrees with the spawner about what "full" means.
func (s *WorkerSpawner) MaxConcurrentSessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opts.MaxConcurrentSessions
}

// SetSeatBudget swaps the per-seat budget future spawns apply. Seats
// already running keep the budget they started with — like capacity, the
// new share governs only future AcceptWork calls. The share lives behind
// its own lock (see seatBudgetForSpawn): the config watcher calls this
// while spawns read concurrently.
func (s *WorkerSpawner) SetSeatBudget(b SeatBudget) {
	s.seatBudgetMu.Lock()
	defer s.seatBudgetMu.Unlock()
	s.seatBudget = b
	s.mu.Lock()
	s.opts.SeatBudget = b
	s.mu.Unlock()
}

// SetSeatQoS swaps the per-seat scheduling class future spawns apply.
// Seats already running keep the class they started with — like the
// budget, the new class governs only future AcceptWork calls. Invalid
// values are rejected so a bad config can never silently downgrade to
// default: the caller keeps the previous class and logs the refusal.
func (s *WorkerSpawner) SetSeatQoS(raw string) error {
	class, err := seatqos.Parse(raw)
	if err != nil {
		return err
	}
	s.seatQoSMu.Lock()
	defer s.seatQoSMu.Unlock()
	s.seatQoS = string(class)
	s.mu.Lock()
	s.opts.SeatQoS = string(class)
	s.mu.Unlock()
	return nil
}

// seatQoSForSpawn resolves the scheduling class one spawn applies: the
// spawner's configured class. Empty reads as default (no wrapper) — the
// same opt-in default the config layer promises. The fast path reads the
// dedicated field SetSeatQoS maintains; the constructor seeds it from
// SpawnerOptions, so the fallback below only fires for a zero-value
// spawner no constructor built (never in production). The mu read nests
// inside the QoS read lock: no other path takes the two locks in the
// opposite order, so nesting here cannot deadlock.
func (s *WorkerSpawner) seatQoSForSpawn() seatqos.Class {
	s.seatQoSMu.RLock()
	defer s.seatQoSMu.RUnlock()
	if s.seatQoS != "" {
		return seatqos.Class(s.seatQoS)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return seatqos.Class(s.opts.SeatQoS)
}

// SetProjects atomically swaps the spawner's base project allowlist used by
// AcceptWork's findProjectLocked check. Existing in-flight sessions
// continue against whichever project they were dispatched under — the
// new list governs only future AcceptWork calls.
//
// Phase 2c of 2026-05-18-daemon-config-sync-DESIGN.md — wired by the
// mutation-applier so platform-driven project.add / project.remove
// proposals take effect on the very next claim without a daemon restart.
//
// SetProjects replaces ONLY the base project set (opts.Projects). Any
// satellite/additional org projects registered via AddProjects are
// preserved so a yaml-watcher reload of the primary org's config does
// NOT evict satellite entries.
//
// A defensive copy is taken so subsequent mutations to the caller's
// slice (e.g. daemon.go reusing a single buffer) don't race the spawner.
func (s *WorkerSpawner) SetProjects(projects []ProjectConfig) {
	s.SetProjectConfiguration(projects, projectIDsFromRepositories(projects))
}

// SetProjectConfiguration atomically replaces the base repository resources
// and project-admission set. Additional identities registered through
// AddProjects/AddEnabledProjectIDs remain intact.
func (s *WorkerSpawner) SetProjectConfiguration(projects []ProjectConfig, enabledProjectIDs []string) {
	projectCopy := append([]ProjectConfig(nil), projects...)
	enabledCopy := normalizeProjectIDs(enabledProjectIDs)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts.Projects = projectCopy
	s.opts.EnabledProjectIDs = enabledCopy
}

// SetProjectAdmissionMode replaces the standing consent mode. Called by the
// yaml watcher so an operator who flips projectAdmissionMode gets the new
// semantics on the next reload — no daemon restart.
func (s *WorkerSpawner) SetProjectAdmissionMode(mode string) {
	normalized := normalizeProjectAdmissionMode(mode)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts.ProjectAdmissionMode = normalized
}

// ProjectAdmissionMode returns the spawner's current normalized consent mode.
// Reported to the orchestrator so it can tell "this host has not enabled your
// project" apart from "this host admits anything routed to it".
func (s *WorkerSpawner) ProjectAdmissionMode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return normalizeProjectAdmissionMode(s.opts.ProjectAdmissionMode)
}

// AddProjects appends additional project configurations (e.g. satellite-org
// projects in a shared-spawner topology) to the spawner's allowlist. The new
// entries are held in a separate slice from the base set managed by
// SetProjects, so a subsequent yaml-watcher reload that calls SetProjects does
// NOT evict them.
//
// Deduplication is by ProjectConfig.ID and ProjectConfig.Repository: a
// candidate is skipped when it matches an existing entry's ID and Repository
// exactly, or when the two share a non-empty Repository AND at least one of
// them carries no ID (an unattributed repository-only entry always collapses
// into whatever else already claims that repository). This still prevents
// double-entries when AddProjects is called repeatedly for the same org's
// project list.
//
// Two entries that share a non-empty Repository but carry DIFFERENT non-empty
// IDs are NOT deduplicated — both are admitted. A monorepo can host more than
// one project, and each must load independently so AcceptWork can resolve it
// by (projectID, repository).
//
// The call is safe for concurrent use: it acquires the same mutex that
// AcceptWork and SetProjects use.
func (s *WorkerSpawner) AddProjects(extra []ProjectConfig) {
	if len(extra) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, candidate := range extra {
		if s.isDuplicateLocked(candidate) {
			continue
		}
		s.extraProjects = append(s.extraProjects, candidate)
		if candidate.ID != "" {
			s.extraEnabledProjectIDs[candidate.ID] = struct{}{}
		}
	}
}

// AddEnabledProjectIDs admits additional projects without requiring a
// repository resource. It is used by shared-spawner embedders for identities
// whose repository bindings are managed independently.
func (s *WorkerSpawner) AddEnabledProjectIDs(ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range normalizeProjectIDs(ids) {
		s.extraEnabledProjectIDs[id] = struct{}{}
	}
}

// isDuplicateLocked reports whether candidate is already represented in either
// the base or extra project sets. Must be called with s.mu held.
//
// A repository-only match (same non-empty Repository, different ID pair) is a
// duplicate ONLY when the candidate carries no ID, the existing entry carries
// no ID, or the two IDs are equal. Two entries with distinct non-empty IDs
// that happen to share a repository — a monorepo hosting more than one
// project — are NOT duplicates of each other; both must load.
func (s *WorkerSpawner) isDuplicateLocked(candidate ProjectConfig) bool {
	matches := func(existing ProjectConfig) bool {
		if candidate.ID == existing.ID && candidate.Repository == existing.Repository {
			return true
		}
		if candidate.Repository == "" || candidate.Repository != existing.Repository {
			return false
		}
		return candidate.ID == "" || existing.ID == "" || candidate.ID == existing.ID
	}
	for _, existing := range s.opts.Projects {
		if matches(existing) {
			return true
		}
	}
	for _, existing := range s.extraProjects {
		if matches(existing) {
			return true
		}
	}
	return false
}

// AllProjects returns a snapshot of the union of the base project set and any
// additional projects registered via AddProjects. The returned slice is a
// defensive copy; callers may safely hold it across subsequent SetProjects or
// AddProjects calls.
//
// This is the correct view to pass to PollItemToSessionSpec /
// PollItemToSessionDetail in poll-loop closures so that satellite-org projects
// registered after daemon start are visible to slug→URL resolution.
func (s *WorkerSpawner) AllProjects() []ProjectConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := len(s.opts.Projects) + len(s.extraProjects)
	if total == 0 {
		return nil
	}
	out := make([]ProjectConfig, 0, total)
	out = append(out, s.opts.Projects...)
	out = append(out, s.extraProjects...)
	return out
}

// AllEnabledProjectIDs returns the sorted union of base and additional
// project-admission identities.
func (s *WorkerSpawner) AllEnabledProjectIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := append([]string(nil), s.opts.EnabledProjectIDs...)
	for id := range s.extraEnabledProjectIDs {
		ids = append(ids, id)
	}
	return normalizeProjectIDs(ids)
}

// AcceptWork validates the spec, spawns a worker, and returns its handle.
func (s *WorkerSpawner) AcceptWork(spec SessionSpec) (*SessionHandle, error) {
	s.mu.Lock()
	if s.admission == spawnerAdmissionClosed {
		s.mu.Unlock()
		return nil, errors.New("not accepting new work (paused or draining)")
	}
	if err := s.refuseOwnedLocked(spec.SessionID); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if active, capacity := len(s.sessions)+len(s.spawnReservations)+s.externalOccupancy()+s.externalSessionOccupancyLocked(), s.opts.MaxConcurrentSessions; active >= capacity {
		s.mu.Unlock()
		// Snapshot the counts BEFORE unlocking — formatting them after
		// release races with spawn.func1's delete on s.sessions when an
		// in-flight session exits. (Caught under -race during Wave 11
		// S5 work; pre-existing.)
		return nil, fmt.Errorf("at capacity (%d/%d sessions)", active, capacity)
	}
	project, admissionErr := s.resolveProjectForSpecLocked(spec)
	if admissionErr != nil {
		s.mu.Unlock()
		return nil, admissionErr
	}
	if project == nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("project admission could not be resolved")
	}
	if spec.Repository == "" && project.Repository != "" {
		spec.Repository = project.Repository
	}
	if spec.RepositoryID == "" && project.RepositoryID != "" {
		spec.RepositoryID = project.RepositoryID
	}
	s.spawnReservations[spec.SessionID] = struct{}{}
	s.mu.Unlock()

	return s.spawn(spec, project)
}

// refuseOwned returns the refusal a second start of sessionID gets, or nil when
// nothing runs or starts it.
func (s *WorkerSpawner) refuseOwned(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refuseOwnedLocked(sessionID)
}

func (s *WorkerSpawner) refuseOwnedLocked(sessionID string) error {
	if _, active := s.sessions[sessionID]; active {
		return fmt.Errorf("session %q is already active", sessionID)
	}
	if _, reserved := s.spawnReservations[sessionID]; reserved {
		return fmt.Errorf("session %q is already being started", sessionID)
	}
	if s.externallyOwnedLocked(sessionID) {
		return fmt.Errorf("session %q is already active", sessionID)
	}
	return nil
}

// externalOccupancy is the slot count held by sessions this spawner does not
// parent. Zero when no reporter is wired.
func (s *WorkerSpawner) externalOccupancy() int {
	if s.opts.ExternalOccupancy == nil {
		return 0
	}
	if n := s.opts.ExternalOccupancy(); n > 0 {
		return n
	}
	return 0
}

// externallyOwnedLocked reports whether sessionID is already held outside this
// spawner (a shim-owned session). Caller holds s.mu.
func (s *WorkerSpawner) externallyOwnedLocked(sessionID string) bool {
	if s.opts.ExternalOwnedSessionIDs == nil || sessionID == "" {
		return false
	}
	for _, id := range s.opts.ExternalOwnedSessionIDs() {
		if id == sessionID {
			return true
		}
	}
	return false
}

func (s *WorkerSpawner) externalSessionOccupancyLocked() int {
	if s.opts.ExternalSessionIDs == nil {
		return 0
	}
	seen := make(map[string]struct{})
	for _, id := range s.opts.ExternalSessionIDs() {
		if id == "" {
			continue
		}
		if _, exists := s.sessions[id]; exists {
			continue
		}
		if _, exists := s.spawnReservations[id]; exists {
			continue
		}
		seen[id] = struct{}{}
	}
	return len(seen)
}

// spawnThroughShim offers the session to the shim launch path.
//
// handled=false means this session is not shim-owned and the caller continues
// with the direct spawn. handled=true means ownership moved to a shim and the
// spawner keeps NO process bookkeeping for it — no exec.Cmd, no pipes, no
// reaper entry — because every one of those would be a second owner of a session
// whose whole point is having exactly one (§D1).
//
// The returned claim is the session's scratch directory, prepared from the
// env the hook made final; the caller owns its cleanup until the launch
// commits, and must release it on a legacy (nil, nil) decline.
func (s *WorkerSpawner) spawnThroughShim(spec SessionSpec, project *ProjectConfig) (*SessionHandle, sessionTmpClaim, bool, error) {
	if s.opts.ShimSpawn == nil {
		return nil, sessionTmpClaim{}, false, nil
	}
	env := s.sessionEnv(spec, project)
	if seatBudget, seatBudgetOK := s.seatBudgetForSpawn(); seatBudgetOK {
		env = applySeatBudgetToEnv(env, seatBudget, seatBudgetOK)
	}
	// OnPreSpawn is the credential rail, and a shim-backed session needs it for
	// exactly the same reason a direct one does: the harness cannot start without
	// the credentials the hook resolves. Skipping it for shim sessions would make
	// shim ownership silently downgrade the security posture of the spawn.
	if s.opts.OnPreSpawn != nil {
		next, hookErr := s.opts.OnPreSpawn(spec, env)
		if hookErr != nil {
			return nil, sessionTmpClaim{}, true, &preSpawnHookError{err: hookErr}
		}
		if next != nil {
			env = next
		}
	}
	// The scratch directory is resolved from the env the hook made final,
	// exactly as on the direct path, and its binding wins over the hook:
	// isolation of the session's temp files is not the hook's to relax.
	sessionTmp, env, err := s.bindSessionTmpDir(spec, env)
	if err != nil {
		if s.opts.OnSpawnAborted != nil && s.opts.OnPreSpawn != nil {
			s.opts.OnSpawnAborted(spec, err)
		}
		return nil, sessionTmpClaim{}, true, err
	}
	handle, err := s.opts.ShimSpawn(spec, *project, env)
	if err != nil {
		if s.opts.OnSpawnAborted != nil && s.opts.OnPreSpawn != nil {
			s.opts.OnSpawnAborted(spec, err)
		}
		return nil, sessionTmp, true, err
	}
	if handle == nil {
		return nil, sessionTmp, false, nil
	}
	return handle, sessionTmp, true, nil
}

// resolveProjectForSpecLocked admits a spec against the machine's project
// allowlist: the session's project (resolveSessionProjectLocked), then every
// entry of its repository declaration (checkDeclarationRepositoriesLocked).
func (s *WorkerSpawner) resolveProjectForSpecLocked(spec SessionSpec) (*ProjectConfig, error) {
	project, err := s.resolveSessionProjectLocked(spec)
	if err != nil {
		return nil, err
	}
	if err := s.checkDeclarationRepositoriesLocked(spec, project.ID); err != nil {
		return nil, err
	}
	return project, nil
}

// resolveSessionProjectLocked resolves the project a spec runs under from its
// project id and singular repository fields. Every success returns a project
// whose ID is the session's project.
func (s *WorkerSpawner) resolveSessionProjectLocked(spec SessionSpec) (*ProjectConfig, error) {
	if spec.ProjectID != "" {
		if !s.isProjectAllowedLocked(spec.ProjectID) {
			return nil, fmt.Errorf("project %q is not allowed", spec.ProjectID)
		}
		if spec.Repository == "" && spec.RepositoryID == "" {
			if spec.RequiresRepository {
				if primary := s.findPrimaryProjectRepositoryLocked(spec.ProjectID); primary != nil {
					return primary, nil
				}
				return nil, fmt.Errorf("project %q requires an explicit repository or configured primary", spec.ProjectID)
			}
			return &ProjectConfig{ID: spec.ProjectID}, nil
		}
		project := s.findProjectForSpecLocked(spec)
		if project == nil {
			// Distinguish "this project was never loaded by this spawner" from
			// "it was loaded, but not for this repository" — conflating the two
			// under one repository-flavored message sends whoever is debugging
			// straight at the wrong layer (the repository config) when the real
			// gap is the project's admission/config entry itself.
			if !s.hasProjectEntryLocked(spec.ProjectID) {
				return nil, fmt.Errorf("project %q is not admitted or loaded by this spawner", spec.ProjectID)
			}
			if spec.RepositoryID != "" {
				return nil, fmt.Errorf("repository %q is not configured for project %q", spec.RepositoryID, spec.ProjectID)
			}
			return nil, fmt.Errorf("repository %q is not configured for project %q", spec.Repository, spec.ProjectID)
		}
		return project, nil
	}

	project := s.findProjectLocked(spec.Repository)
	if project == nil {
		return nil, fmt.Errorf("repository %q is not configured", spec.Repository)
	}
	if !s.isProjectAllowedLocked(project.ID) {
		return nil, fmt.Errorf("project %q is not allowed", project.ID)
	}
	return project, nil
}

// checkDeclarationRepositoriesLocked extends admission to every entry of an
// additive repository declaration, so a declaration cannot carry a
// repository past the checks the singular repository passes. Each declared
// source must be the location of a repository configured for the session's
// own project (projectID), and that project must be enabled on this machine.
// An entry configured only under another project is refused even when that
// project is enabled: the session was admitted for one project, and the
// owner's consent is per project. Every entry is checked, the one that
// repeats the singular repository included, and only by location
// (sameRepositoryLocation): the runner clones the declared source exactly
// as written, so a project id or a bare name never stands in for one.
func (s *WorkerSpawner) checkDeclarationRepositoriesLocked(spec SessionSpec, projectID string) error {
	if spec.RepositoryDeclaration == nil {
		return nil
	}
	for i, declared := range spec.RepositoryDeclaration.Repositories {
		source := declared.Source.Repository
		if strings.TrimSpace(source) == "" {
			return fmt.Errorf("declared repository %d has no source", i)
		}
		owner := s.findDeclaredRepositoryLocked(source, projectID)
		if owner == nil {
			return fmt.Errorf("repository %q is not configured for project %q", source, projectID)
		}
		if !s.isProjectAllowedLocked(owner.ID) {
			return fmt.Errorf("project %q is not allowed", owner.ID)
		}
		if owner.ID != projectID {
			return fmt.Errorf("repository %q is configured for project %q, not for the session's project %q", source, owner.ID, projectID)
		}
	}
	return nil
}

// findDeclaredRepositoryLocked returns the configured entry whose repository
// is the location source names, preferring an entry of projectID, or nil when
// no configured repository is that location.
func (s *WorkerSpawner) findDeclaredRepositoryLocked(source, projectID string) *ProjectConfig {
	var other *ProjectConfig
	for _, projects := range [][]ProjectConfig{s.opts.Projects, s.extraProjects} {
		for i := range projects {
			project := &projects[i]
			if !sameRepositoryLocation(project.Repository, source) {
				continue
			}
			if project.ID == projectID {
				return project
			}
			if other == nil {
				other = project
			}
		}
	}
	return other
}

func (s *WorkerSpawner) findPrimaryProjectRepositoryLocked(projectID string) *ProjectConfig {
	for i := range s.opts.Projects {
		if s.opts.Projects[i].ID == projectID && s.opts.Projects[i].Primary {
			return &s.opts.Projects[i]
		}
	}
	for i := range s.extraProjects {
		if s.extraProjects[i].ID == projectID && s.extraProjects[i].Primary {
			return &s.extraProjects[i]
		}
	}
	return nil
}

func (s *WorkerSpawner) isProjectAllowedLocked(id string) bool {
	// all-routed: the machine owner consented once to "whatever my org routes
	// here", so there is no per-project list to consult. A blank id is still
	// refused — it is a malformed spec, not a routing decision.
	if id != "" && normalizeProjectAdmissionMode(s.opts.ProjectAdmissionMode) == ProjectAdmissionModeAllRouted {
		return true
	}
	for _, allowed := range s.opts.EnabledProjectIDs {
		if allowed == id {
			return true
		}
	}
	_, ok := s.extraEnabledProjectIDs[id]
	return ok
}

func (s *WorkerSpawner) findProjectForSpecLocked(spec SessionSpec) *ProjectConfig {
	find := func(projects []ProjectConfig) *ProjectConfig {
		for i := range projects {
			project := &projects[i]
			if project.ID != spec.ProjectID {
				continue
			}
			if spec.RepositoryID != "" && project.RepositoryID == spec.RepositoryID {
				return project
			}
			if spec.RepositoryID == "" && matchProject(project, spec.Repository) != nil {
				return project
			}
		}
		return nil
	}
	if project := find(s.opts.Projects); project != nil {
		return project
	}
	return find(s.extraProjects)
}

// hasProjectEntryLocked reports whether any entry with the given project ID
// exists in either the base or extra project sets, independent of whether its
// repository matches any particular spec. Must be called with s.mu held.
func (s *WorkerSpawner) hasProjectEntryLocked(id string) bool {
	for i := range s.opts.Projects {
		if s.opts.Projects[i].ID == id {
			return true
		}
	}
	for i := range s.extraProjects {
		if s.extraProjects[i].ID == id {
			return true
		}
	}
	return false
}

// findProjectLocked searches the union of the base project set (opts.Projects)
// and the extra project set (extraProjects) for an entry matching repository.
// Must be called with s.mu held.
func (s *WorkerSpawner) findProjectLocked(repository string) *ProjectConfig {
	for i := range s.opts.Projects {
		if p := matchProject(&s.opts.Projects[i], repository); p != nil {
			return p
		}
	}
	for i := range s.extraProjects {
		if p := matchProject(&s.extraProjects[i], repository); p != nil {
			return p
		}
	}
	return nil
}

func (s *WorkerSpawner) spawn(spec SessionSpec, project *ProjectConfig) (*SessionHandle, error) {
	reservationTransferred := false
	defer func() {
		if reservationTransferred {
			return
		}
		s.mu.Lock()
		delete(s.spawnReservations, spec.SessionID)
		delete(s.shimSpawnReservations, spec.SessionID)
		s.mu.Unlock()
	}()
	layout, err := sessionWorkareaLayout(s.opts.WorktreeParentDir, spec)
	if err != nil {
		return nil, err
	}

	// The executor-owned per-session scratch directory is resolved from the
	// env the worker will exec with, so it is prepared after OnPreSpawn on
	// both spawn paths (bindSessionTmpDir): that hook is where an embedder
	// delivers a declared value. A value the work item itself declares is
	// checked here first, so a malformed one refuses the launch before the
	// hook acquires anything for it. Any failure fails the launch closed:
	// the session never runs against the shared host temp.
	if raw := workItemSessionTmpDir(spec); raw != "" {
		if _, err := validateSessionTmpLaunchValue(raw); err != nil {
			return nil, fmt.Errorf("declared scratch directory for session %q: %w", spec.SessionID, err)
		}
	}
	// Until ownership transfers to the reaper (direct path) or to the
	// launched shim (shim path), an aborted spawn removes what it
	// created.
	var sessionTmp sessionTmpClaim
	sessionTmpCommitted := false
	defer func() {
		if !sessionTmpCommitted {
			s.cleanupSessionTmpClaim(spec.SessionID, sessionTmp)
		}
	}()

	// §D1: shim ownership is decided before any daemon-owned process exists. Once
	// the direct path has created a pipe or an exec.Cmd, the daemon is already
	// the owner this design exists to stop it from being.
	var (
		shimSelected   bool
		explicitSelect bool
		directReason   string
	)
	switch {
	case s.opts.ShimOwnershipDecision != nil:
		explicitSelect = true
		shimSelected, directReason = s.opts.ShimOwnershipDecision(spec)
		if shimSelected && s.opts.ShimSpawn == nil {
			return nil, errors.New("session shim selector chose ownership but no launcher is configured")
		}
		if !shimSelected && directReason == "" {
			directReason = afclient.DirectOwnershipReasonOwnershipDisabled
		}
	case s.opts.ShimOwns != nil:
		explicitSelect = true
		shimSelected = s.opts.ShimOwns(spec)
		if shimSelected && s.opts.ShimSpawn == nil {
			return nil, errors.New("session shim selector chose ownership but no launcher is configured")
		}
		if !shimSelected {
			if s.opts.ShimSpawn == nil {
				directReason = afclient.DirectOwnershipReasonOwnershipDisabled
			} else {
				directReason = afclient.DirectOwnershipReasonModeNotEligible
			}
		}
	case s.opts.ShimSpawn != nil:
		// Legacy embedders keep the combined-decision contract: a configured
		// launcher is offered every session and may decline with (nil, nil).
		shimSelected = true
	default:
		directReason = afclient.DirectOwnershipReasonOwnershipDisabled
	}
	legacyDeclinedAfterPreSpawn := false
	if shimSelected {
		if explicitSelect {
			s.mu.Lock()
			if s.shimSpawnReservations == nil {
				s.shimSpawnReservations = make(map[string]struct{})
			}
			s.shimSpawnReservations[spec.SessionID] = struct{}{}
			s.mu.Unlock()
		}
		// An earlier host may have run this session directly. Its entry must
		// not report the run that starts now.
		s.direct.ended(spec.SessionID)
		handle, claim, handled, err := s.spawnThroughShim(spec, project)
		sessionTmp = claim
		if explicitSelect && !handled && err == nil {
			err = errors.New("session shim selector chose ownership but launcher returned no handle")
			if s.opts.OnSpawnAborted != nil && s.opts.OnPreSpawn != nil {
				s.opts.OnSpawnAborted(spec, err)
			}
		}
		if err != nil {
			return nil, err
		}
		if handled {
			// finishAdoptedShim owns the scratch claim until the shim exits.
			if handle.Ownership == "" {
				handle.Ownership = afclient.SessionOwnershipShim
			}
			handle.DirectOwnershipReason = ""
			sessionTmpCommitted = true
			return handle, nil
		}
		// Legacy combined-decision callback declined ownership. Release the
		// scratch directory the offer prepared — the direct path runs the
		// hook again and binds its own — and record the closed reason.
		s.cleanupSessionTmpClaim(spec.SessionID, sessionTmp)
		sessionTmp = sessionTmpClaim{}
		directReason = afclient.DirectOwnershipReasonLegacyLauncherDeclined
		legacyDeclinedAfterPreSpawn = s.opts.OnPreSpawn != nil
	}

	// Residual-only drain admission check: block any launch that would take the
	// direct-owned path before pipes, OnPreSpawn, or exec.Cmd are created, and
	// return a typed retryable error so the claim can be placed elsewhere.
	s.mu.Lock()
	directDrainActive := s.admission == spawnerAdmissionDirectOwnedDrain
	s.mu.Unlock()
	if directDrainActive {
		refusalErr := &DirectOwnedDrainAdmissionError{
			SessionID:             spec.SessionID,
			DirectOwnershipReason: directReason,
		}
		if legacyDeclinedAfterPreSpawn && s.opts.OnSpawnAborted != nil {
			s.opts.OnSpawnAborted(spec, refusalErr)
		}
		return nil, refusalErr
	}

	command := s.opts.WorkerCommand
	if len(command) == 0 {
		// Stub worker — exits 0 immediately. Production code paths
		// should always have WorkerCommand set (see daemon.go's
		// defaultWorkerCommand). Surfacing this at warn level so
		// operators notice when the daemon has fallen back to the
		// test stub.
		slog.Warn(
			"worker spawner: WorkerCommand not set; using /bin/sh test stub (sessions exit immediately — set WorkerCommand or deploy a binary that resolves via os.Executable)",
			"sessionId", spec.SessionID,
		)
		command = []string{"/bin/sh", "-c", `printf 'session-started:%s\n' "$DONMAI_SESSION_ID"; exit 0`}
	}

	// Keep cancellation as a lifecycle signal only. CommandContext's default
	// cancellation hard-kills the direct child before the process group receives
	// its cooperative SIGTERM window, so use Command and let the reaper own the
	// TERM -> bounded grace -> KILL escalation explicitly.
	ctx, cancel := context.WithCancel(context.Background())
	// Per-seat resource budget: resolve once per spawn. The env caps ride
	// every spawn path (Linux and macOS); the Linux cgroup wrap applies
	// only under an enforced mode with a systemd placement. A disabled
	// budget leaves command and env exactly as before.
	seatBudget, seatBudgetOK := s.seatBudgetForSpawn()
	command = applySeatBudgetToCmdForBus(command, spec.SessionID, seatBudget, seatBudgetOK, seatBudgetLaunchPlacement(), seatBudgetLaunchUserScope())
	// Per-seat scheduling class: opt-in only, macOS only. The wrapper
	// applies to the seat worker (which inherits it into the whole
	// seat tree); the daemon itself never runs under it. Default
	// leaves the command exactly as the budget path left it.
	command = wrapSeatCommandWithQoS(command, seatQoSCommandPrefix(s.seatQoSForSpawn()))
	cmd := exec.Command(command[0], command[1:]...) //nolint:gosec
	configureSessionProcessGroup(cmd)
	cmd.Env = applySeatBudgetToEnv(s.sessionEnv(spec, project), seatBudget, seatBudgetOK)

	// The daemon, rather than os/exec, owns these read ends. That lets a waiter
	// observe direct-child exit without closing a pump mid-buffer, while still
	// allowing the terminal reaper to close inherited-pipe readers on deadline.
	// Create them before OnPreSpawn so a setup failure occurs before the hook can
	// acquire resources whose rollback ownership it would transfer.
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("create worker stdout pipe: %w", err)
	}
	stderr, stderrWriter, err := os.Pipe()
	if err != nil {
		_ = stdout.Close()
		_ = stdoutWriter.Close()
		cancel()
		return nil, fmt.Errorf("create worker stderr pipe: %w", err)
	}
	closeWorkerPipes := func() {
		_ = stdout.Close()
		_ = stdoutWriter.Close()
		_ = stderr.Close()
		_ = stderrWriter.Close()
	}
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter

	// OnPreSpawn is the extension point for callers that need to compute
	// per-session env entries (e.g., credentials resolved at spawn time)
	// the static BaseEnv map cannot express. It runs after composeEnv so
	// the returned slice can add or override anything BaseEnv + spec.Env
	// produced. A nil env return with nil error is a no-op.
	//
	// A non-nil error aborts the spawn (fail-closed). The child process is
	// never started and AcceptWork surfaces the error to the caller so the
	// daemon's poll loop can NACK the session.
	preSpawnOwnsCleanup := false
	if s.opts.OnPreSpawn != nil {
		next, hookErr := s.opts.OnPreSpawn(spec, cmd.Env)
		if hookErr != nil {
			closeWorkerPipes()
			cancel()
			return nil, &preSpawnHookError{err: hookErr}
		}
		preSpawnOwnsCleanup = true
		if next != nil {
			cmd.Env = next
		}
	}
	// The scratch directory is resolved from the env the hook made final,
	// and its binding wins over the hook: isolation of the session's temp
	// files is not the hook's to relax. The hook already transferred
	// ownership of what it acquired, so a refusal here rolls it back.
	var bindErr error
	sessionTmp, cmd.Env, bindErr = s.bindSessionTmpDir(spec, cmd.Env)
	if bindErr != nil {
		closeWorkerPipes()
		cancel()
		if preSpawnOwnsCleanup && s.opts.OnSpawnAborted != nil {
			s.opts.OnSpawnAborted(spec, bindErr)
		}
		return nil, bindErr
	}

	s.direct.begin(spec.SessionID)
	if err := s.startCommand(cmd); err != nil {
		s.direct.ended(spec.SessionID)
		closeWorkerPipes()
		cancel()
		startErr := fmt.Errorf("start worker: %w", err)
		if preSpawnOwnsCleanup && s.opts.OnSpawnAborted != nil {
			s.opts.OnSpawnAborted(spec, startErr)
		}
		return nil, startErr
	}
	// Child-side duplicates are now installed. Keeping either daemon write end
	// open would prevent EOF after the worker exits, so release both immediately.
	_ = stdoutWriter.Close()
	_ = stderrWriter.Close()

	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
		s.direct.started(spec.SessionID, pid)
	}

	handle := SessionHandle{
		SessionID:             spec.SessionID,
		PID:                   pid,
		AcceptedAt:            s.opts.Now().UTC().Format(time.RFC3339),
		State:                 SessionRunning,
		Ownership:             afclient.SessionOwnershipDirect,
		DirectOwnershipReason: directReason,
		ProjectName:           project.ID,
		Repository:            spec.Repository,
		Harness:               spec.Harness,
		AgentCardID:           spec.AgentCardID,
		AgentCardName:         spec.AgentCardName,
		Model:                 spec.Model,
		ModelProvider:         sessionDisplaySurface(spec),
		ModelAuthor:           sessionDisplayAxis(spec.ModelAuthor),
		EndpointOperator:      sessionDisplayAxis(spec.EndpointOperator),
		Protocol:              sessionDisplayAxis(spec.Protocol),
		WorkType:              spec.WorkType,
		WorkTypeRole:          spec.WorkTypeRole,
		SeatBudget:            sessionSeatBudgetReport(seatBudget, seatBudgetOK, seatbudget.HostPlacement()),
	}
	// Publish the worktree path so GET /api/daemon/sessions is
	// self-sufficient for a local reader (host-watch). The worker resolves
	// the same <parent>/<sessionID> leaf; we mirror that here without
	// spawning anything. Empty parent leaves WorktreePath empty (the reader
	// falls back to a per-session detail call).
	if s.opts.WorktreeParentDir != "" {
		handle.WorktreePath = layout.Repository.String()
		handle.WorkareaRoot = layout.Root.String()
	}

	ss := &spawnedSession{
		handle:     handle,
		cmd:        cmd,
		cancel:     cancel,
		released:   make(chan struct{}),
		spec:       spec,
		sessionTmp: sessionTmp,
	}

	s.mu.Lock()
	// Transfer this exact admission from its pre-spawn reservation to the live
	// registry under one lock. AcceptWork reserves ids before leaving the lock,
	// so a duplicate cannot overwrite this session while cmd.Start is in flight.
	delete(s.spawnReservations, spec.SessionID)
	delete(s.shimSpawnReservations, spec.SessionID)
	s.sessions[spec.SessionID] = ss
	s.rememberSessionLocked(spec.SessionID)
	reservationTransferred = true
	s.mu.Unlock()
	// The reaper owns terminal cleanup of the scratch directory from here.
	sessionTmpCommitted = true

	// Stream stdout / stderr with worker-tagged prefix. The daemon owns the read
	// ends, so cmd.Wait can observe direct-child exit without closing a pump and
	// discarding buffered output. Each completion fits in this buffered channel
	// while the direct child is still running; no bridge goroutine is needed.
	pumpDone := make(chan struct{}, 2)
	pump := func(reader *os.File, writer PrefixedWriter) {
		go func() {
			defer func() {
				_ = reader.Close()
				pumpDone <- struct{}{}
			}()
			if writer != nil {
				pumpLines(reader, spec.SessionID, writer)
				return
			}
			drain(reader)
		}()
	}
	pump(stdout, s.opts.StdoutPrefixWriter)
	pump(stderr, s.opts.StderrPrefixWriter)

	// Wait observes only direct-process termination. Terminal classification,
	// process-group cleanup, event delivery, and SessionID release remain owned
	// by the reaper below.
	waitResult := make(chan error, 1)
	go func() { waitResult <- cmd.Wait() }()

	s.emit(SessionEvent{Kind: SessionEventStarted, Handle: handle, Spec: spec})

	go func() {
		// This seam marks the running phase only after both pumps and the direct
		// waiter are installed. Production leaves it nil.
		if s.reaperRunning != nil {
			s.reaperRunning()
		}

		pumpsRemaining := 2
		cancelled := false
		ctxDone := ctx.Done()
		handleCancellation := func() {
			// Cancellation has already sent SIGTERM under the exact session lock.
			// Give the complete group its cooperative window before a TERM-ignoring
			// tree is escalated to SIGKILL, whether the leader is still running or
			// is in its terminal output-drain phase.
			cancelled = true
			ctxDone = nil
			if outcome := s.waitProcessGroup(cmd, s.terminationGraceOf(ss)); outcome != processGroupGone {
				s.forceKillGeneration(ss)
			}
		}
		reconcileCancellation := func() {
			// A select gives no priority to a ready cancellation arm. Reconcile the
			// exact session context after every running-phase result so child exit
			// or pump EOF cannot bypass the TERM grace already requested by Stop or
			// Drain.
			if !cancelled && ctx.Err() != nil {
				handleCancellation()
			}
		}
		if s.runningPhaseContextDone != nil {
			ctxDone = s.runningPhaseContextDone(ctx, waitResult, pumpDone)
		}

		// A running worker has no output-drain deadline. Pump completion merely
		// records that a stream reached EOF; direct-child termination is the only
		// transition that can begin terminal cleanup.
		var err error
		for directChildRunning := true; directChildRunning; {
			select {
			case err = <-waitResult:
				directChildRunning = false
			case <-ctxDone:
				handleCancellation()
			case <-pumpDone:
				pumpsRemaining--
			}
			reconcileCancellation()
		}

		// Account for EOF notifications that arrived concurrently with cmd.Wait
		// before deciding whether a terminal drain timer is needed.
	drainCompletedPumps:
		for pumpsRemaining > 0 {
			select {
			case <-pumpDone:
				pumpsRemaining--
			default:
				break drainCompletedPumps
			}
		}

		pumpsJoined := true
		if pumpsRemaining > 0 {
			timerFactory := s.pumpDrainTimerFactory
			if timerFactory == nil {
				timerFactory = func(d time.Duration) pumpDrainTimer {
					return &realPumpDrainTimer{timer: time.NewTimer(d)}
				}
			}
			timer := timerFactory(pumpDrainGrace)
			for pumpsRemaining > 0 {
				expired := false
				select {
				case <-pumpDone:
					pumpsRemaining--
				case <-ctxDone:
					handleCancellation()
				case <-timer.C():
					expired = true
				case <-s.outputCut:
					expired = true
				}
				if !expired {
					continue
				}
				if s.afterPumpDrainDeadlineSelected != nil {
					s.afterPumpDrainDeadlineSelected()
				}
				switch s.claimReaperGroupTermination(ss) {
				case reaperGroupTerminationOperatorGrace:
					if !cancelled {
						handleCancellation()
					}
				case reaperGroupTerminationNatural:
					// The leader has already exited, so reclaim a surviving group
					// without rewriting an exit-0 session as an operator termination.
					if killErr := s.reapRemainingProcessGroup(ss); killErr != nil && !errors.Is(killErr, errSessionProcessExited) {
						slog.Warn("worker process group cleanup signal failed", "sessionId", spec.SessionID, "err", killErr)
					}
				}
				// Descendants can retain inherited write ends after the group
				// signal races with their exit. Closing daemon-owned reads makes
				// pipe-read pumps finish. A PrefixedWriter can itself be blocked,
				// though, so only retain terminal ownership for a bounded final join.
				_ = stdout.Close()
				_ = stderr.Close()
				closeTimer := timerFactory(pumpCloseJoinGrace)
				for pumpsRemaining > 0 {
					select {
					case <-pumpDone:
						pumpsRemaining--
					case <-ctxDone:
						handleCancellation()
					case <-closeTimer.C():
						// Consume notifications already ready at the deadline before
						// allowing a non-cooperative external writer to outlive this
						// terminal generation. pumpDone is sized for both later sends.
						for pumpsRemaining > 0 {
							select {
							case <-pumpDone:
								pumpsRemaining--
							default:
								pumpsJoined = false
								slog.Warn("worker output pump did not stop after pipe close", "sessionId", spec.SessionID, "remainingPumps", pumpsRemaining)
								pumpsRemaining = 0
							}
						}
					}
				}
				_ = closeTimer.Stop()
			}
			_ = timer.Stop()
		}

		// Responsive pumps are joined before terminal ownership moves to
		// process-group cleanup and synchronous Ended delivery. A blocked external
		// writer may outlive the bounded post-close join, but it cannot retain the
		// session registry entry or capacity.
		if pumpsJoined && s.afterPumpsJoined != nil {
			s.afterPumpsJoined()
		}

		// cmd.Wait proves only that the direct child exited. Claim process-group
		// termination before the zero-duration probe so a late StopSession cannot
		// race natural cleanup into an immediate KILL.
		groupTermination := s.claimReaperGroupTermination(ss)
		if groupTermination == reaperGroupTerminationOperatorGrace && !cancelled {
			handleCancellation()
		}
		// A normal leader exit must not turn a surviving, pipe-silent child into a
		// capacity leak. The zero-duration probe performs one classification without
		// adding a grace period; operator-owned generations have already received
		// their cooperative window and stale generations issue no group signal.
		if groupTermination != reaperGroupTerminationStale && s.waitProcessGroup(cmd, 0) != processGroupGone && groupTermination == reaperGroupTerminationNatural {
			if killErr := s.reapRemainingProcessGroup(ss); killErr != nil && !errors.Is(killErr, errSessionProcessExited) {
				slog.Warn("worker process group cleanup signal failed", "sessionId", spec.SessionID, "err", killErr)
			}
		}
		// A killed group can still be reported as EPERM or zombie-only. Bound that
		// observation and release the terminal generation after logging the precise
		// outcome; an unobservable group must not retain a SessionID forever.
		if outcome := s.waitProcessGroup(cmd, processGroupPostWaitGrace); outcome != processGroupGone {
			slog.Warn("worker process group did not disappear after direct-child reap", "sessionId", spec.SessionID, "outcome", outcome)
		}

		event, reaped := s.reapSession(spec.SessionID, ss, err, cancelled)
		if !reaped {
			cancel()
			return
		}
		ss.cancel()
		s.emitAndReleaseSession(spec.SessionID, ss, event)
	}()

	return &handle, nil
}

func sessionWorkareaLayout(parentDir string, spec SessionSpec) (workarea.Layout, error) {
	if parentDir == "" {
		return workarea.Layout{}, nil
	}
	if spec.WorkareaMode == worktreeModeShared {
		if spec.ParentWorkareaID == "" || spec.RepositoryDeclaration == nil {
			return workarea.Layout{}, errors.New("daemon: shared workarea requires parentWorkareaId and repositoryDeclaration")
		}
		store, err := workarea.NewAcquisitionStore(parentDir, nil)
		if err != nil {
			return workarea.Layout{}, err
		}
		record, err := store.RecordForWorkareaID(spec.ParentWorkareaID)
		if err != nil {
			return workarea.Layout{}, err
		}
		declaration, err := workarea.ReadDeclaration(workarea.RootPath(record.FinalRoot))
		if err != nil {
			return workarea.Layout{}, err
		}
		selected, err := declaration.ResolveOne(spec.RepositoryFilter)
		if err != nil {
			return workarea.Layout{}, err
		}
		return workarea.Layout{
			Root:       workarea.RootPath(record.FinalRoot),
			Repository: workarea.RepositoryPath(filepath.Join(record.FinalRoot, selected.Leaf)),
		}, nil
	}
	selectedLeaf := ""
	if spec.RepositoryDeclaration != nil {
		normalized, err := spec.RepositoryDeclaration.Normalize()
		if err != nil {
			return workarea.Layout{}, err
		}
		if err := normalized.ValidatePrimarySource(workarea.RepositorySource{Repository: spec.Repository, Ref: spec.Ref}); err != nil {
			return workarea.Layout{}, err
		}
		selectedLeaf = normalized.Selected.Leaf
	}
	layout, _, err := workarea.DiscoverLayout(parentDir, spec.SessionID, selectedLeaf)
	return layout, err
}

// StopSession requests cooperative termination for one session without releasing
// its admission key. It returns true when this spawner still owns the exact
// generation, including terminal listener delivery and naturally owned cleanup.
// Those acknowledged states do not send a signal, cancel the session, change its
// terminal classification, or transfer termination ownership. It returns false
// only when the ID was never registered or has already been released. The reaper
// remains the sole terminal owner: it waits for the complete dedicated process
// group, synchronously notifies listeners, then releases the exact registry
// entry. Keeping that order prevents same-ID replacement and stale Ended cleanup
// from crossing generations.
func (s *WorkerSpawner) StopSession(id string) bool {
	return s.stopSessionWithin(id, sessionTerminationGrace)
}

// stopSessionWithin is StopSession with the time from SIGTERM to SIGKILL. The
// first stop of a generation sets it.
func (s *WorkerSpawner) stopSessionWithin(id string, grace time.Duration) bool {
	s.mu.Lock()
	ss := s.sessions[id]
	if ss == nil {
		s.mu.Unlock()
		return false
	}
	if ss.terminal || ss.groupTerminationOwner == groupTerminationNatural {
		// These owners still retain the registry entry and capacity, but a late
		// Stop must acknowledge them without stealing ownership or mutating state.
		s.mu.Unlock()
		return true
	}
	if ss.groupTerminationOwner == groupTerminationOperator {
		s.mu.Unlock()
		return true
	}
	// Signal initiation is intentionally serialized under the exact generation:
	// the reaper cannot claim natural process-group cleanup between ownership
	// validation and SIGTERM. A repeated Stop remains a successful request
	// without a second signal.
	ss.groupTerminationOwner = groupTerminationOperator
	ss.terminationGrace = grace
	ss.stopRequested = true
	_ = s.terminateProcessGroup(ss.cmd)
	s.mu.Unlock()
	ss.cancel()
	return true
}

func (s *WorkerSpawner) terminationGraceOf(ss *spawnedSession) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss.terminationGrace > 0 {
		return ss.terminationGrace
	}
	return sessionTerminationGrace
}

type reaperGroupTermination uint8

const (
	reaperGroupTerminationStale reaperGroupTermination = iota
	reaperGroupTerminationOperatorGrace
	reaperGroupTerminationOperatorForced
	reaperGroupTerminationNatural
)

// claimReaperGroupTermination resolves process-group cleanup for the exact
// live generation. Natural cleanup becomes visible under the same lock that
// accepts operator cancellation, so only one path can own the first KILL.
func (s *WorkerSpawner) claimReaperGroupTermination(expected *spawnedSession) reaperGroupTermination {
	s.mu.Lock()
	defer s.mu.Unlock()
	if expected == nil || expected.terminal || s.sessions[expected.spec.SessionID] != expected {
		return reaperGroupTerminationStale
	}
	switch expected.groupTerminationOwner {
	case groupTerminationOperator:
		if expected.forceKillRequested {
			return reaperGroupTerminationOperatorForced
		}
		return reaperGroupTerminationOperatorGrace
	case groupTerminationNatural:
		return reaperGroupTerminationNatural
	case groupTerminationOpen:
		expected.groupTerminationOwner = groupTerminationNatural
		return reaperGroupTerminationNatural
	default:
		return reaperGroupTerminationStale
	}
}

// forceKillGeneration escalates an operator-owned exact live generation while
// holding the same lock that serializes terminal classification and registry
// release.
func (s *WorkerSpawner) forceKillGeneration(expected *spawnedSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if expected == nil || expected.terminal || s.sessions[expected.spec.SessionID] != expected || expected.groupTerminationOwner != groupTerminationOperator || expected.forceKillRequested {
		return
	}
	expected.stopRequested = true
	if err := s.killProcessGroup(expected.cmd); err == nil || errors.Is(err, errSessionProcessExited) {
		expected.forceKillRequested = true
	}
}

// reapRemainingProcessGroup reclaims descendants left after cmd.Wait without
// rewriting the direct child's completed outcome as an operator stop. It holds
// the exact-generation lock across the signal so a released ID cannot receive a
// stale signal from its predecessor.
func (s *WorkerSpawner) reapRemainingProcessGroup(expected *spawnedSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if expected == nil || expected.terminal || s.sessions[expected.spec.SessionID] != expected || expected.groupTerminationOwner != groupTerminationNatural || expected.forceKillRequested {
		return nil
	}
	if err := s.killProcessGroup(expected.cmd); err != nil {
		return err
	}
	expected.forceKillRequested = true
	return nil
}

// ForceKillSession handles a replayable SIGKILL mutation for one daemon-owned
// session. For a live open or operator-owned generation it attempts SIGKILL and
// returns an error only for an actual signal failure. Naturally owned, terminal,
// and already force-killed generations return nil without another signal or
// cancellation. Released IDs retained in bounded session history likewise return
// nil to acknowledge a mutation replay; a never-owned or history-evicted ID
// returns "not owned". Thus nil means this daemon recognizes the mutation as
// successfully handled, not that this invocation sent SIGKILL. Terminal
// ownership remains with the reaper throughout.
func (s *WorkerSpawner) ForceKillSession(id string) error {
	s.mu.Lock()
	ss := s.sessions[id]
	_, owned := s.sessionHistory[id]
	if ss == nil || ss.terminal {
		s.mu.Unlock()
		if owned {
			return nil
		}
		return fmt.Errorf("session %q is not owned by this daemon", id)
	}
	if ss.groupTerminationOwner == groupTerminationNatural || ss.forceKillRequested {
		s.mu.Unlock()
		return nil
	}

	// Serialize a successful kill acknowledgement with the session generation.
	// A duplicate mutation racing the reaper must be idempotent rather than
	// observing a transient leader/process-group state as a failed command.
	claimedOpen := ss.groupTerminationOwner == groupTerminationOpen
	if claimedOpen {
		ss.groupTerminationOwner = groupTerminationOperator
	}
	ss.stopRequested = true
	if err := s.killProcessGroup(ss.cmd); err != nil && !errors.Is(err, errSessionProcessExited) {
		if claimedOpen {
			ss.groupTerminationOwner = groupTerminationOpen
			ss.stopRequested = false
		}
		s.mu.Unlock()
		return fmt.Errorf("SIGKILL session %q process group: %w", id, err)
	}
	ss.forceKillRequested = true
	s.mu.Unlock()
	ss.cancel()
	return nil
}

// finishSession retains the conversation while the private harness home
// still exists. Remove only this generation's scratch before any Ended
// listener runs, even when retention failed.
func (s *WorkerSpawner) finishSession(event SessionEvent, claim sessionTmpClaim) {
	if s.beforeSessionCleanup != nil {
		s.beforeSessionCleanup(event)
	}
	s.cleanupSessionTmpClaim(event.Spec.SessionID, claim)
	s.emit(event)
}

// emitAndReleaseSession retains exact ownership through synchronous listener
// delivery. Listener cleanup is therefore generation-safe: it cannot observe a
// replacement under the same SessionID until the terminal event is complete.
func (s *WorkerSpawner) emitAndReleaseSession(id string, expected *spawnedSession, event SessionEvent) {
	s.finishSession(event, expected.sessionTmp)
	s.mu.Lock()
	release := s.sessions[id] == expected
	if release {
		// The entry goes before the ID is free, so it cannot be the one of a
		// next start. The file is written after the lock: a slow disk must not
		// hold up everyone who counts sessions.
		s.direct.forget(id)
		delete(s.sessions, id)
		close(expected.released)
	}
	s.mu.Unlock()
	if release {
		s.direct.save()
	}
}

// sessionRelease returns a signal for the exact currently owned generation.
// It closes only after terminal listeners return and the generation is removed
// from the active registry, so lifecycle tests can synchronize with release
// without inferring it from the earlier Ended event.
func (s *WorkerSpawner) sessionRelease(id string) (<-chan struct{}, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.sessions[id]
	if ss == nil {
		return nil, false
	}
	return ss.released, true
}

// reapSession removes expected from the live registry and builds its terminal
// event. A reaper must own the exact session it removes: even though admission
// rejects duplicate IDs, a stale waiter must never be able to delete a newer
// entry if a caller or future maintenance path replaces an ID.
func (s *WorkerSpawner) reapSession(id string, expected *spawnedSession, err error, cancelled bool) (SessionEvent, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[id] != expected {
		return SessionEvent{}, false
	}
	switch {
	case err == nil && !expected.stopRequested:
		expected.handle.State = SessionCompleted
	case expected.stopRequested || cancelled:
		expected.handle.State = SessionTerminated
	default:
		expected.handle.State = SessionFailed
	}
	// Retain the exact map entry through synchronous Ended delivery, but make
	// this generation terminal before listeners run. Stop/ForceKill can therefore
	// never signal a process after classification while release is pending.
	expected.terminal = true
	return SessionEvent{Kind: SessionEventEnded, Handle: expected.handle, Spec: expected.spec, ExitErr: err}, true
}

func (s *WorkerSpawner) rememberSessionLocked(id string) {
	if _, exists := s.sessionHistory[id]; exists {
		return
	}
	s.sessionHistory[id] = struct{}{}
	s.sessionHistoryOrder = append(s.sessionHistoryOrder, id)
	if len(s.sessionHistoryOrder) <= sessionHistoryLimit {
		return
	}
	oldest := s.sessionHistoryOrder[0]
	s.sessionHistoryOrder = s.sessionHistoryOrder[1:]
	delete(s.sessionHistory, oldest)
}

// ErrDirectOwnedDrainAdmissionRefused is wrapped by
// DirectOwnedDrainAdmissionError when a direct-path launch is refused while
// direct_owned drain mode is active.
var ErrDirectOwnedDrainAdmissionRefused = errors.New("daemon is draining direct-owned sessions; direct-path launch refused (retryable)")

// DirectOwnedDrainAdmissionError reports a retryable admission refusal for a
// launch that would take the direct-owned path while direct_owned drain mode
// is active.
type DirectOwnedDrainAdmissionError struct {
	SessionID             string
	DirectOwnershipReason string
}

func (e *DirectOwnedDrainAdmissionError) Error() string {
	if e == nil {
		return ErrDirectOwnedDrainAdmissionRefused.Error()
	}
	if e.DirectOwnershipReason != "" {
		return fmt.Sprintf("direct-owned drain active: refusing direct-path launch for session %q (%s); retryable", e.SessionID, e.DirectOwnershipReason)
	}
	return fmt.Sprintf("direct-owned drain active: refusing direct-path launch for session %q; retryable", e.SessionID)
}

func (e *DirectOwnedDrainAdmissionError) Unwrap() error {
	return ErrDirectOwnedDrainAdmissionRefused
}

// Retryable reports that the refused work was not lost and can be placed on
// another host.
func (e *DirectOwnedDrainAdmissionError) Retryable() bool {
	return true
}

// DrainDirectOwned restricts admission to shim-selected launches only, refusing
// direct-path launches with *DirectOwnedDrainAdmissionError. It never signals
// or terminates any session.
func (s *WorkerSpawner) DrainDirectOwned() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.admission = spawnerAdmissionDirectOwnedDrain
}

// IsDrainingDirectOwned reports whether the spawner is currently in
// direct_owned drain mode.
func (s *WorkerSpawner) IsDrainingDirectOwned() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.admission == spawnerAdmissionDirectOwnedDrain
}

// directSpawnReservationsLocked counts spawn reservations that are not known
// shim-selected launches. Caller holds s.mu.
func (s *WorkerSpawner) directSpawnReservationsLocked() int {
	n := 0
	for id := range s.spawnReservations {
		if _, isShim := s.shimSpawnReservations[id]; !isShim {
			n++
		}
	}
	return n
}

// awaitDirectOwnedDrained enters direct_owned drain mode and waits until no
// direct-owned sessions or direct-path spawn reservations remain. Shim-owned
// sessions and shim-selected reservations are ignored. Never terminates any
// session.
func (s *WorkerSpawner) awaitDirectOwnedDrained(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	s.admission = spawnerAdmissionDirectOwnedDrain
	if len(s.sessions) == 0 && s.directSpawnReservationsLocked() == 0 {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	return s.waitForDirectOwnedEmpty(ctx)
}

// waitForDirectOwnedEmpty waits without modifying admission until all
// direct-owned sessions and non-shim spawn reservations are empty, or ctx ends.
func (s *WorkerSpawner) waitForDirectOwnedEmpty(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if len(s.sessions) == 0 && s.directSpawnReservationsLocked() == 0 {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		s.mu.Lock()
		pending := len(s.sessions) + s.directSpawnReservationsLocked()
		s.mu.Unlock()
		if pending == 0 {
			return nil
		}

		select {
		case <-ctx.Done():
			if s.drainBeforeContextSnapshot != nil {
				s.drainBeforeContextSnapshot()
			}
			s.mu.Lock()
			sessions, reservations := len(s.sessions), s.directSpawnReservationsLocked()
			s.mu.Unlock()
			if sessions == 0 && reservations == 0 {
				return nil
			}
			return &DrainIncompleteError{
				Cause:             context.Cause(ctx),
				ActiveSessions:    sessions,
				SpawnReservations: reservations,
			}
		case <-ticker.C:
		}
	}
}

// DrainIncompleteError reports a drain that could not prove every admitted
// spawn has either registered or completed its synchronous abort cleanup.
// Callers should use errors.As and inspect the counts rather than parsing Error.
type DrainIncompleteError struct {
	Cause             error
	ActiveSessions    int
	SpawnReservations int
}

func (e *DrainIncompleteError) Error() string {
	return fmt.Sprintf("drain incomplete: %v; %d active session(s) observed; %d spawn reservation(s) still pending", e.Cause, e.ActiveSessions, e.SpawnReservations)
}

// Unwrap exposes the cancellation reason that ended this drain attempt.
func (e *DrainIncompleteError) Unwrap() error { return e.Cause }

// Drain waits for every admitted spawn to either register or abort and for all
// in-flight sessions to exit. It is retained for compatibility; callers that
// need an independently bounded retry should use DrainContext.
func (s *WorkerSpawner) Drain(timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return s.DrainContext(ctx)
}

// DrainContext waits for every admitted spawn to either register or abort and
// for all in-flight sessions to exit. When ctx ends, registered sessions are
// cancelled outside the spawner lock, while pre-start reservations remain owned
// by their spawn path until hooks and synchronous abort cleanup finish.
//
// This is the terminal-stop form: ending ctx terminates work. A resumable
// operator drain uses awaitDrained, which never signals a session.
func (s *WorkerSpawner) DrainContext(ctx context.Context) error {
	err := s.awaitDrained(ctx)
	var incomplete *DrainIncompleteError
	if errors.As(err, &incomplete) {
		s.stopAllSessions(sessionTerminationGrace)
	}
	return err
}

// awaitDrained closes admission and waits for every admitted spawn to either
// register or abort and for all in-flight sessions to exit. When ctx ends
// first it returns a *DrainIncompleteError carrying context.Cause(ctx) and
// leaves every session running: waiting is never a reason to terminate work.
func (s *WorkerSpawner) awaitDrained(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	s.admission = spawnerAdmissionClosed
	if len(s.sessions) == 0 && len(s.spawnReservations) == 0 {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	// A ticker avoids holding the mutex while waiting, and context cancellation
	// makes an explicit cancellation deterministic instead of polling a clock.
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		s.mu.Lock()
		pending := len(s.sessions) + len(s.spawnReservations)
		s.mu.Unlock()
		if pending == 0 {
			return nil
		}

		select {
		case <-ctx.Done():
			// A final locked snapshot is required here: the last owner may have
			// completed after the optimistic pending check but before this select
			// chose ctx.Done. Returning an incomplete error in that case would
			// poison Daemon.Stop's cached result despite a fully drained pool.
			if s.drainBeforeContextSnapshot != nil {
				s.drainBeforeContextSnapshot()
			}
			s.mu.Lock()
			sessions, reservations := len(s.sessions), len(s.spawnReservations)
			s.mu.Unlock()
			if sessions == 0 && reservations == 0 {
				return nil
			}
			return &DrainIncompleteError{
				Cause:             context.Cause(ctx),
				ActiveSessions:    sessions,
				SpawnReservations: reservations,
			}
		case <-ticker.C:
		}
	}
}

// stopAllSessions requests termination of every registered session. The
// snapshot is taken under the spawner lock and TERM is requested outside it:
// StopSession serializes each signal with the exact live generation, then the
// reaper waits grace before SIGKILL escalation.
// Pre-start reservations remain owned by their spawn path.
func (s *WorkerSpawner) stopAllSessions(grace time.Duration) {
	s.mu.Lock()
	ids := make([]string, 0, len(s.sessions))
	for id := range s.sessions {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.stopSessionWithin(id, grace)
	}
}

// daemonOwnedEnv is the set of variables the DAEMON states about a spawn, as
// opposed to the ones it merely passes along. It is composed last, so it wins
// over both SpawnerOptions.BaseEnv and SessionSpec.Env.
//
// The control URL belongs in exactly this set. A worker's fallback is the
// well-known port, which is a correct guess for precisely one daemon on a host
// and a silent, mute failure for every other: the child dials a port nothing is
// listening on, fails preflight, and exits before it has anywhere to report
// that. Inheriting the operator's own DONMAI_DAEMON_URL is not a fix either —
// it makes the child's target depend on how the daemon happened to be launched.
// The spawning daemon knows the answer; it states it.
//
// Embedders that genuinely need a different target (a cloud sandbox pointing
// the worker at an authenticated remote endpoint) still override it in
// OnPreSpawn, which runs after this composition.
func (s *WorkerSpawner) daemonOwnedEnv(spec SessionSpec, project *ProjectConfig) map[string]string {
	projectID := ""
	if project != nil {
		projectID = project.ID
	}
	env := map[string]string{
		"DONMAI_SESSION_ID":    spec.SessionID,
		"DONMAI_REPOSITORY":    spec.Repository,
		"DONMAI_REPOSITORY_ID": spec.RepositoryID,
		"DONMAI_REF":           spec.Ref,
		"DONMAI_PROJECT_ID":    projectID,
	}
	if s.opts.DaemonControlURL != nil {
		if url := strings.TrimSpace(s.opts.DaemonControlURL()); url != "" {
			env[EnvDaemonControlURL] = url
		}
	}
	// The per-session read credential travels beside the session id it
	// names. It authorizes exactly one route — the detail GET for this
	// session — and carries no operator privilege, so stating it here
	// does not widen what the session can reach beyond its own detail.
	if s.opts.SessionReadToken != nil && spec.SessionID != "" {
		if tok, ok := s.opts.SessionReadToken(spec.SessionID); ok && tok != "" {
			env[sessionReadTokenEnv] = tok
		}
	}
	return env
}

// sessionEnv is the environment both spawn paths (direct and shim) hand a
// worker, before OnPreSpawn: the daemon's filtered inherited environment,
// then SpawnerOptions.BaseEnv, then the work item's SessionSpec.Env, then
// daemonOwnedEnv.
//
// The work item's map loses the host-owned settings first
// (runtimeenv.IsHostOwned). SessionSpec.Env is copied verbatim from the
// orchestrator's work item and is applied after the daemon's own
// environment, so without the filter a work item could override a host
// setting for its own session — for example turn a host's
// DONMAI_PI_CONFINEMENT=required into an unconfined pi seat. The host's
// value comes from the daemon's inherited environment or BaseEnv, both of
// which the host controls.
//
// BaseEnv also loses DONMAI_SESSION_TMPDIR. BaseEnv is one map for every
// session, so it can never declare a per-session scratch directory — and a
// standalone embedder seeds it from a snapshot of its own process env,
// which inside another seat carries that seat's directory. Counted as a
// declaration, that copy would bind (and so refuse) every session to the
// outer seat's directory.
func (s *WorkerSpawner) sessionEnv(spec SessionSpec, project *ProjectConfig) []string {
	return composeEnv(withoutSessionTmpDirKey(s.opts.BaseEnv), runtimeenv.FilterHostOwnedMap(spec.Env), s.daemonOwnedEnv(spec, project))
}

// withoutSessionTmpDirKey returns base without DONMAI_SESSION_TMPDIR. base
// is returned as is when it does not carry the key, and never mutated.
func withoutSessionTmpDirKey(base map[string]string) map[string]string {
	if _, ok := base[SessionTmpDirEnv]; !ok {
		return base
	}
	out := make(map[string]string, len(base)-1)
	for k, v := range base {
		if k != SessionTmpDirEnv {
			out[k] = v
		}
	}
	return out
}

// composeEnv flattens the merged env into the os.Environ() form expected by
// exec.Cmd.Env.
//
// Every caller-supplied map is filtered through runtimeenv.FilterRunnerOnlyMap
// first, because SessionSpec.Env is copied VERBATIM from the orchestrator's
// poll work item (poll.go, `Env: item.Env`) and runner-owned controls are not
// the orchestrator's to set. The one that matters is
// runtimeenv.InjectedEnvKeysVar: it re-admits blocklisted names from the
// INHERITED environment, so a work item that could set it would re-admit the
// DAEMON's own operator-exported provider key into a harness child — the exact
// leak runtime/env's blocklist exists to prevent, and one no value of item.Env
// could reach before that variable existed.
//
// The same filter drops an entry whose key is not a valid variable name
// (runtimeenv.ValidEnvKey): an entry is serialized as key+"="+value and the
// process environment splits it at the first '=', so a key like
// "DONMAI_CONTROL_TOKEN=x" or "DONMAI_PI_CONFINEMENT=" would set a variable
// every by-name check had already refused.
//
// Filtering here rather than at the poll boundary keeps the rule where the
// composition happens, and leaves exactly one author: OnPreSpawn, which runs
// AFTER this function and is by definition the embedding daemon.
//
// The daemon's own inherited environment goes through the same runner-only
// filter. The daemon process is the supervisor, so its environment can hold
// supervisor controls: the host control-API token and its file override
// (runtimeenv.IsRunnerOnly), attach controls, the session-shim and acceptance
// settings. None of them may reach a session. Both spawn paths (direct and
// shim) build their env here, so the parent filter covers both; the shim's
// own launch contract is appended by the shim launcher afterwards.
//
// The parent layer additionally drops the per-session read credential
// (runtimeenv.SessionReadTokenEnv): the daemon states each session's own
// credential explicitly in daemonOwnedEnv, so whatever the daemon process
// inherited names no other session and must not ride along. The explicit
// maps above are untouched — stripping there would remove the credential
// the worker needs for its own detail read.
//
// Both the explicit maps and the inherited parent layer additionally
// refuse engine re-exec controls (runtimeenv.IsEngineControlEnv): an
// inherited or work-item copy of the confinement probe, the Landlock
// stage, a decoy/remount helper, an embedder-registered control, or any
// *_PROBE marker would otherwise make the spawned worker re-execute as a
// probe or stage instead of running the session. Only producer-owned
// copies appended after this composition (the worker's own stage policy)
// may reach the child. OnPreSpawn runs after this composition, so an
// embedder's trusted post-filter injection is unaffected.
func composeEnv(parts ...map[string]string) []string {
	merged := map[string]string{}
	for _, p := range parts {
		for k, v := range runtimeenv.FilterEngineControlEnvMap(runtimeenv.FilterRunnerOnlyMap(p)) {
			merged[k] = v
		}
	}
	parent := filterSpawnerParentEnv(os.Environ())
	out := make([]string, 0, len(parent))
	out = append(out, parent...)
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	return out
}

// filterSpawnerParentEnv is the daemon spawn path's inherited-environment
// filter: the runner-only controls, the engine re-exec controls, plus the
// two per-session values a daemon may itself have inherited from a session
// it runs inside.
// A stale read credential in the daemon's own environment names some other
// session's detail read; it must not ride into a worker beside that
// worker's own explicitly stated credential. A stale DONMAI_SESSION_TMPDIR
// names some other session's scratch directory; carried along, it would
// read as this session's declaration and bind every session the daemon
// launches to that one directory. Kept beside composeEnv (not in
// runtime/env) because the explicit-map half of that composition must keep
// stating both.
func filterSpawnerParentEnv(entries []string) []string {
	out := runtimeenv.FilterEngineControlEnv(runtimeenv.FilterRunnerOnly(entries))
	kept := out[:0]
	for _, entry := range out {
		if isEnvEntryFor(entry, runtimeenv.SessionReadTokenEnv) || isEnvEntryFor(entry, SessionTmpDirEnv) {
			continue
		}
		kept = append(kept, entry)
	}
	return kept
}

// isEnvEntryFor reports whether a KEY=VALUE entry (or a bare KEY) names key.
func isEnvEntryFor(entry, key string) bool {
	return entry == key || strings.HasPrefix(entry, key+"=")
}

// PrefixWriterFunc adapts a function to PrefixedWriter.
type PrefixWriterFunc func(workerID, line string)

// WriteWorkerLine implements PrefixedWriter.
func (f PrefixWriterFunc) WriteWorkerLine(workerID, line string) { f(workerID, line) }
