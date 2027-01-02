package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/kit"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runtime/env"
	"github.com/RenseiAI/donmai/runtime/heartbeat"
	"github.com/RenseiAI/donmai/runtime/mcp"
	spanruntime "github.com/RenseiAI/donmai/runtime/span"
	"github.com/RenseiAI/donmai/runtime/state"
	"github.com/RenseiAI/donmai/runtime/workarea"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// activitySink is the per-session seam that pushes runner-observed
// events to the platform's /api/sessions/<id>/activity buffer. The
// runner builds one [activitySink] per [Runner.Run] (today via
// [activitySinkFromConfig], which constructs a
// [github.com/RenseiAI/donmai/runtime/activity.Poster]).
//
// Defined as an interface so the runner test suite can substitute a
// recording fake without spinning up an HTTP server. Send is
// non-blocking and best-effort; implementations must drop events
// rather than block the runner on platform I/O.
type activitySink interface {
	Send(ctx context.Context, ev agent.Event)
}

// spanEventProcessor is the per-session correlation seam. Process may prepend
// a synthetic aggregate LlmCallEvent before a terminal ResultEvent; callers
// persist and observe every returned event in order. Finish emits the session
// root after the runner has finalized its result.
type spanEventProcessor interface {
	Process(agent.Event) []agent.Event
	Finish(status, message string)
}

type noopSpanProcessor struct{}

func (noopSpanProcessor) Process(ev agent.Event) []agent.Event { return []agent.Event{ev} }
func (noopSpanProcessor) Finish(string, string)                {}

// noopSink is the default sink used when no real poster has been
// constructed (e.g. unit tests, or a runner running offline). All
// methods are no-ops.
type noopSink struct{}

func (noopSink) Send(context.Context, agent.Event) {}

// Default values for [Options]. Exposed for tests and operator
// debugging; production daemons override via [Options].
const (
	// DefaultMaxSessionDuration is the upper-bound timeout the runner
	// applies to ctx when [Options.MaxSessionDuration] is zero. Two
	// hours matches the legacy TS MAX_SESSION_DURATION constant.
	//
	// It is the fallback for work that arrives with NO dispatched
	// duration: a session whose stage budget carries a positive
	// maxDurationSeconds is run with that budget as its
	// [Options.MaxSessionDuration] instead (the derivation lives in the
	// `agent run` worker, which is the process that reads the dispatched
	// session detail). The budget cannot be honoured by the enforcer
	// alone — [BudgetEnforcer.WithDurationCap] derives its deadline from
	// this ctx via context.WithDeadline, which only ever moves a deadline
	// EARLIER, so any budget longer than the cap set here would be
	// silently truncated to it.
	DefaultMaxSessionDuration = 2 * time.Hour

	// MaxSessionDurationCeiling is the absolute upper bound on a session
	// duration derived from dispatched (i.e. remote) input. A stage
	// budget's maxDurationSeconds arrives over the wire, so the worker
	// clamps it to this value before it reaches
	// [Options.MaxSessionDuration]: a malformed, mis-scaled, or hostile
	// budget can make a session longer than DefaultMaxSessionDuration but
	// never unbounded, and a wedged session still frees its host slot
	// within a day.
	//
	// It deliberately does NOT bound a duration an embedder sets on
	// [Options] directly — in-process configuration is trusted, the wire
	// is not — and it is not a default: work with no dispatched budget
	// still gets DefaultMaxSessionDuration.
	MaxSessionDurationCeiling = 24 * time.Hour

	// maxSessionDurationCeilingSeconds is the ceiling above expressed in
	// whole seconds, the unit dispatched budgets arrive in. Comparing in
	// seconds before multiplying keeps a malformed seconds value from
	// overflowing time.Duration into a negative (unbounded) duration.
	maxSessionDurationCeilingSeconds = int64(MaxSessionDurationCeiling / time.Second)

	// DefaultEventBufferSize is the buffered-channel size used to
	// decouple event mirroring from the provider goroutine. A small
	// number keeps memory bounded; spikes block the provider for at
	// most one event before backpressure kicks in.
	DefaultEventBufferSize = 64

	// DefaultIdleTimeout is the no-progress watchdog window applied to
	// the event stream when [Options.IdleTimeout] is zero. The timer
	// resets on every agent.Event; when it expires with no event the
	// runner cancels the stream and classifies the session as
	// FailureNoProgress. Twelve minutes is comfortably longer than a
	// normal think/tool-call gap but short enough to free a wedged slot
	// well before the session's MaxSessionDuration (which is the
	// dispatched stage budget when there is one, and
	// DefaultMaxSessionDuration otherwise). A NEGATIVE
	// Options.IdleTimeout disables the watchdog.
	DefaultIdleTimeout = 12 * time.Minute

	// DefaultProviderStallTimeout is the suggested stalled-model-request
	// window for a caller that opts in through
	// [Options.ProviderStallTimeout]; the runner never applies it on its
	// own. The window measures the silence after a tool result
	// while NO tool call is in flight: a tool result the agent has not
	// answered within the window means the model request that should
	// follow may be stalled, not that a tool is slow. On expiry the
	// runner stops the provider and surfaces the provider-stall signal
	// so the caller can retry the turn through the provider-error path
	// instead of ending the seat at the outer idle timeout. Three minutes
	// sits between a slow model round trip and the twelve-minute outer
	// backstop with margin for the bounded retries to complete before it.
	//
	// Zero (the default) DISABLES the detector: no harness emits an event
	// while a response streams, so an event-silence window cannot tell a
	// hung request from a healthy long generation or reasoning pass —
	// arming it by default would abort healthy turns and regenerate them
	// up to the retry bound. Callers opt in only where the reported
	// stalled shape dominates. A NEGATIVE Options.ProviderStallTimeout
	// also disables the detector entirely.
	DefaultProviderStallTimeout = 3 * time.Minute

	// DefaultProviderStallRetries bounds the stop-and-retry attempts a
	// stalled model request gets before the seat fails, applied when
	// [Options.ProviderStallRetries] is zero. It is deliberately small:
	// a provider that stalls repeatedly is not recovering between
	// attempts, and the outer idle timeout still owns the seat.
	DefaultProviderStallRetries = 2

	// DefaultMaxToolOutputBytes bounds one tool result's content kept by
	// the runner, applied when [Options.MaxToolOutputBytes] is zero or
	// negative. A tool result larger than this is truncated around a
	// marker that names the truncation (see truncateToolOutput) before
	// the runner retains or forwards it, so an oversized result — a
	// multi-megabyte CI log, escape-laden output that balloons
	// downstream buffers — cannot balloon the runner's audit log,
	// activity stream or pull request scan, and a turn that still dies
	// after one names it in its terminal reason. It bounds the runner's
	// copy only: the harness has already handed the full result to the
	// model. 256 KiB keeps legitimate outputs (test logs, diffs) intact
	// while bounding the pathological ones; the runner never fails a
	// turn for oversize output alone. The daemon's maxToolOutputBytes
	// setting and `agent run --max-tool-output-bytes` override it. It
	// shares its value with agent.DefaultMaxToolOutputBytes, the helper's
	// own default.
	DefaultMaxToolOutputBytes = agent.DefaultMaxToolOutputBytes

	// DefaultStatusBeaconInterval bounds the runner's current-step beacon
	// posts to the session progress endpoint: at most one POST per
	// interval, no matter how often the step changes (the latest step
	// wins the next slot). Thirty seconds keeps a step-change burst —
	// spawn, streaming, steering, backstop in one fast session — from
	// becoming one POST per transition while still refreshing the
	// descriptor's recency well inside the platform's staleness window.
	DefaultStatusBeaconInterval = 30 * time.Second

	// terminalResultPostTimeout bounds the detached cleanup context used for
	// terminal result delivery after the run context has expired or been
	// cancelled. Posting remains ahead of worktree teardown.
	terminalResultPostTimeout = 30 * time.Second
)

// Options carries the long-lived configuration a Runner needs.
//
// Required fields: Registry, WorktreeManager, Poster. The remaining
// fields have sensible defaults so simple consumers can call
// New(Options{Registry: r, WorktreeManager: m, Poster: p}) without
// having to plumb every collaborator.
type Options struct {
	// Registry is the provider registry the runner consults on each
	// Run to admit one harness/provider pair from QueuedWork.ResolvedProfile.
	// Required.
	Registry *Registry

	// WorktreeManager owns clone/teardown of per-session worktrees.
	// Required.
	WorktreeManager *worktree.Manager

	// Poster posts the terminal Result back to the platform.
	// Required.
	Poster *result.Poster

	// CredentialProvider supplies the freshest platform worker credentials
	// for long-running child sessions. Heartbeats call it before every tick so
	// they can pick up daemon-side runtime-token refreshes.
	CredentialProvider CredentialProvider

	// ExecutionSecurityReporter submits the pre-spawn execution-security
	// report through the preflight registration call and waits for
	// acceptance before the provider spawns. Nil uses the HTTP reporter
	// posting to the session's own controller origin with the run's worker
	// credential. Tests substitute a fake to accept or refuse without a
	// controller. The gate applies to stamped controller-transport work
	// only when the dispatch target advertises
	// CapabilityExecutionSecurityReportIngest: unstamped work has no report
	// to send, local-transport work has no controller registration endpoint,
	// and work dispatched without the capability spawns as before.
	ExecutionSecurityReporter ExecutionSecurityReporter

	// EnvComposer builds the agent subprocess env. Defaults to
	// env.NewComposer().
	EnvComposer *env.Composer

	// MCPBuilder builds the per-session MCP stdio config tmpfile.
	// Defaults to mcp.NewBuilder().
	MCPBuilder *mcp.Builder

	// StateStore writes .agent/state.json snapshots. Defaults to
	// state.NewStore().
	StateStore *state.Store

	// PromptBuilder renders the (system, user) prompt pair.
	// Defaults to &prompt.Builder{}.
	PromptBuilder *prompt.Builder

	// HTTPClient is forwarded to the heartbeat pulser for
	// /api/sessions/<id>/lock-refresh calls. Defaults to a 30s-timeout
	// http.Client.
	HTTPClient *http.Client

	// Logger receives Debug/Info/Warn lines describing each step.
	// Defaults to slog.Default().
	Logger *slog.Logger

	// Now is injected for deterministic tests. Defaults to time.Now.
	Now func() time.Time

	// MaxSessionDuration is the per-Run upper-bound on ctx. Zero
	// falls back to DefaultMaxSessionDuration. Negative disables the
	// runner-side timeout (caller is responsible for ctx expiry).
	//
	// This is the OUTER bound on a session: every other duration the run
	// observes — the stage budget's duration cap included — is derived
	// from the ctx this value produces, and context.WithDeadline cannot
	// push a derived deadline past its parent. A caller holding a
	// dispatched stage budget must therefore set this FROM that budget;
	// leaving it at zero caps the session at DefaultMaxSessionDuration no
	// matter how long the budget is.
	MaxSessionDuration time.Duration

	// IdleTimeout is the no-progress watchdog window applied to the
	// event stream. A resettable timer is armed in consumeEvents and
	// reset on every agent.Event; when it expires with no event in the
	// window the runner cancels the stream and surfaces
	// FailureNoProgress — catching the wedged-but-channel-alive class
	// the MaxSessionDuration ctx misses (a session whose events channel
	// is still open but which has stopped making forward progress).
	//
	// Zero falls back to DefaultIdleTimeout (watchdog ON by default).
	// NEGATIVE disables the watchdog entirely (caller relies solely on
	// MaxSessionDuration / external ctx for liveness).
	IdleTimeout time.Duration

	// ProviderStallTimeout is the stalled-model-request window applied
	// to the event stream. A resettable timer arms in consumeEvents
	// after a tool result while no tool call is in flight and resets on
	// every agent.Event; when it expires with no event in the window AND
	// no tool call in flight the runner stops the provider and surfaces
	// the provider-stall signal so the caller retries the turn through
	// the provider-error path instead of ending the seat at the outer
	// idle timeout — a hung model request after a tool result must not
	// reach the twelve-minute backstop. A tool call in flight suppresses
	// it (the tool's own bounded timeout owns that call), and so does
	// any stretch with no tool result yet: the timer only starts once a
	// tool result has been observed, so a healthy long generation or
	// reasoning pass before the first tool call never trips it.
	//
	// Zero (the default) disables the detector entirely: no harness
	// emits an event while a response streams, so an event-silence
	// window cannot tell a hung post-tool request from a healthy long
	// generation. A POSITIVE value opts in explicitly with the window
	// to apply. NEGATIVE also disables the detector (caller relies
	// solely on the idle watchdog for liveness).
	//
	// Known limits when opted in, measured against the pi, codex and
	// claude event mappings: a healthy response after a tool result that
	// emits no event until it completes (a large file written in one
	// tool call, or an answer with no thinking block first) is aborted
	// and regenerated; pi reports the previous model call's usage after
	// its tool results, which disarms the window before the next request
	// is sent, so the detector never fires on pi; and a resumed turn
	// opens with the retry prompt rather than a tool result, so a retried
	// request that hangs before any tool result ends at the idle watchdog.
	ProviderStallTimeout time.Duration

	// ProviderStallRetries bounds the stop-and-retry attempts a stalled
	// model request gets before the seat fails as FailureProviderError.
	// Zero uses DefaultProviderStallRetries; negative disables the
	// retries (a stall then behaves exactly like the idle watchdog
	// cut-off it replaces).
	ProviderStallRetries int

	// InteractiveNoticeIdlePolls bounds how long one pull-channel notice
	// may sit with no session life before it is reported as needs-operator
	// (see interactiveNoticeIdlePolls). Zero uses the default; a NEGATIVE
	// value disables the idle shortcut entirely so the offer waits for the
	// next turn end under the long pull cap — the opt-out for an operator
	// who returns just after the idle threshold and starts the turn that
	// would still collect the offer.
	InteractiveNoticeIdlePolls int

	// InteractiveNoticeClaimGracePolls bounds the wait after the harness
	// claims an offer for the acceptance record to appear (see
	// interactiveNoticeClaimGracePolls). Zero uses the default; a NEGATIVE
	// value waits without expiring the grace, but the long pull cap still
	// bounds the slot even while claimed so a record that never arrives
	// cannot hold the single notice slot indefinitely and starve later
	// notices.
	InteractiveNoticeClaimGracePolls int

	// MaxToolOutputBytes bounds one tool result's content (in bytes) the
	// runner retains per ToolResultEvent. A larger result is truncated
	// around a marker naming the truncation (see truncateToolOutput)
	// before the runner stores or forwards it (audit log, activity
	// stream, pull request scan), and the seat keeps going. The harness
	// emitted the event after its own tool loop handed the full result
	// to the model, so this bounds the runner's copy, not the model's
	// context. Zero or negative uses DefaultMaxToolOutputBytes; there is
	// no unbounded setting — the cap is protective, never advisory. The
	// daemon states it per worker from its maxToolOutputBytes setting
	// (DONMAI_MAX_TOOL_OUTPUT_BYTES, read by `agent run
	// --max-tool-output-bytes`).
	MaxToolOutputBytes int

	// PreserveWorktreeOnFailure keeps the worktree on disk after a
	// failed Run for debugging. The operator surface is opt-in: `agent run
	// --preserve-worktree` defaults to false and the daemon's
	// keepFailedWorktrees setting answers it per worker. Either way, a
	// failed teardown first archives unpublished work to the rescue
	// directory (see preserveUnpublishedWork).
	PreserveWorktreeOnFailure bool

	// PreserveWorktreeAlways keeps the worktree on disk after every
	// Run regardless of outcome. Used by tests that need to inspect
	// .agent/events.jsonl or state.json post-Run, and by debug
	// builds that want zero auto-cleanup. Defaults to false.
	PreserveWorktreeAlways bool

	// SkipBackstop disables the deterministic backstop entirely.
	// Used by tests that don't have a real git worktree.
	SkipBackstop bool

	// SkipSteering disables the steering stage of tail recovery.
	// Used by tests that need a deterministic recovery flow.
	SkipSteering bool

	// SkipPostSession disables the legacy post-session tracker mutation block
	// (loop.go step 11b). The production agent-run command sets this true so
	// visible, authored workflow nodes own optional status and comment writes.
	// Direct Runner embedders may leave it false while migrating legacy flows.
	// Tests without /api/issue-tracker-proxy support also set it true.
	//
	// It does not govern a work item that carries stage transitions: those
	// are the work item's one status mover and always apply (see
	// stage_outcome.go).
	SkipPostSession bool

	// HeartbeatInterval overrides the per-session heartbeat cadence.
	// Zero falls back to runtime/heartbeat.DefaultInterval.
	HeartbeatInterval time.Duration
	// ContactTimeout bounds both headless heartbeat gaps and terminal delivery.
	ContactTimeout time.Duration

	// StatusBeaconInterval bounds the runner's current-step beacon posts
	// to the session progress endpoint: at most one beacon POST per
	// interval, no matter how often the step changes underneath (the
	// latest step wins the next slot). Zero falls back to
	// DefaultStatusBeaconInterval. NEGATIVE disables beacon posts
	// entirely — the run proceeds exactly as before this feature
	// (mixed-version safe while the endpoint is unavailable).
	StatusBeaconInterval time.Duration

	// StepHeartbeatInterval overrides the per-session step-heartbeat
	// cadence. Zero falls back to runtime/stepheartbeat.DefaultInterval.
	// Tests use it to compress liveness timing without touching the
	// ownership pulse.
	StepHeartbeatInterval time.Duration

	// SpanEmissionEnabled explicitly enables the additive per-call span
	// pipeline. Platform dispatchers may instead advertise
	// CapabilitySpanIngest per session; either signal enables it. Default false
	// is mixed-version safe while the ingest route is unavailable.
	SpanEmissionEnabled bool

	// SpanEndpointPath overrides runtime/span.DefaultEndpointPath. Empty uses
	// the accepted /api/daemon/traces path. This exists for OSS embedders and
	// contract tests; no hosted address is baked into the library.
	SpanEndpointPath string

	// KitSkillSources is the optional slice of Kit skill contributions to
	// inject into each dispatched agent's system prompt and tool surface.
	// Populated by the daemon at runner construction time from the active
	// Kits in the KitRegistry (via internal/kit.LoadSkills). When nil or
	// empty no Kit skill injection occurs — the runner behaves as before
	// this feature was added (additive/cardinal rule 1 compliant).
	//
	// DEPRECATED path: this field pre-computes skill sources at daemon CWD,
	// which races against kit detect on the real worktree. Prefer wiring
	// KitSkillDetector instead (see below) which resolves against the cloned
	// worktree AFTER clone (step 2b). Both fields are supported: if
	// KitSkillDetector is set it takes precedence over KitSkillSources.
	//
	// Each element describes one active Kit's skill file list (paths
	// relative to the Kit's manifest directory) and priority for
	// ordering the merged system-prompt append block.
	KitSkillSources []kit.KitSkillSource

	// KitSkillDetector resolves kit skill sources against the cloned worktree
	// path (post-clone, step 2b) so detection runs against the REAL repo
	// contents rather than the daemon's CWD. Implemented by
	// KitRegistry.SkillSourcesForRepo. When non-nil it replaces KitSkillSources
	// for the lifetime of a single Run (the daemon-CWD pre-compute is stale
	// once the repo is cloned to wpath).
	//
	// Additive/cardinal rule 1: nil keeps KitSkillSources behaviour intact.
	KitSkillDetector KitSkillDetector

	// KitPromptFragmentDetector resolves kit prompt-fragment sources against
	// the cloned worktree path (post-clone, step 2b). Implemented by
	// KitRegistry.PromptFragmentSourcesForRepo. When non-nil the runner injects
	// workType-filtered fragment bodies into the system prompt at step 5a
	// alongside skill bodies. nil = no fragment injection (additive).
	KitPromptFragmentDetector KitPromptFragmentDetector

	// KitDetector resolves the kit manifests that apply to a provisioned
	// worktree, ordered foundation → framework → project. The daemon
	// wires this to KitRegistry.DetectForRepo over its active kits; nil
	// disables kit toolchain provisioning entirely (the runner behaves
	// exactly as before K1). Computed inside the runner because the runner
	// owns the worktree path (K1.4); mirrors how KitSkillSources is
	// daemon-populated.
	KitDetector KitDetector

	// KitComposer performs target-aware detection plus owner-qualified command
	// composition. When set it takes precedence over KitDetector so the exact
	// work type/path scope and operator lock participate in preflight.
	KitComposer KitComposer

	// KitTargetOS overrides the OS the kit toolchain demand is composed
	// for. Empty falls back to the host OS (kit.MustResolveOS). The daemon
	// sets this to the SANDBOX OS ("linux") for cloud-targeted sessions so
	// install scripts match the sandbox, not the dispatching host (OD-2).
	KitTargetOS string

	// AdditionalExtensionDecorator is the SAME agent.ExtensionDecorator
	// (afcli.Config.AgentSpecExtensionDecorator) the `agent run` subcommand
	// applies to every provider it registers (afcli/agent_run.go's
	// decorateRegistryProviders). Runner's own prepared-source authority
	// self-check (runLoop, via buildPreparedSourceSpec) must apply the
	// identical decorator, or that self-check's recomputed
	// ToolLifecycleReceipt can drift from the daemon-persisted plan the
	// moment PreflightExecution's own compile also starts accounting for it
	// — see runner.ReconcileAdditionalExtensions's doc comment. nil
	// preserves the historical undecorated behavior.
	AdditionalExtensionDecorator agent.ExtensionDecorator
	CapabilityRealizations       *agent.CapabilityRealizationRegistry
	CapabilityParameterBinders   *CapabilityParameterBinderRegistry
	// ProtectedRuntimeMCPSelector is the exact optional realization whose
	// selected runtime requires protected MCP acknowledgement.
	ProtectedRuntimeMCPSelector ProtectedRuntimeMCPSelector
	// ProtectedRuntimeMCPV2Selector selects the exact refreshable variant.
	ProtectedRuntimeMCPV2Selector ProtectedRuntimeMCPV2Selector
	// ProtectedRuntimeMCPDualSelectionPolicy selects exact V1/V2 rows from
	// retained operational payload bytes. It is mutually exclusive with the
	// legacy single selectors.
	ProtectedRuntimeMCPDualSelectionPolicy ProtectedRuntimeMCPDualSelectionPolicy

	// PlatformMCPBridge optionally substitutes an embedder-owned stdio MCP
	// bridge for the runner's default platform HTTP MCP gateway on harnesses
	// whose protocol or transport capabilities require stdio delivery (for
	// example, an ACP harness that does not advertise HTTP MCP servers).
	// When set, the embedder must pass the same factory to daemon preflight
	// ProviderViewOptions so compiled authority plans agree with spawn.
	// Nil preserves the default HTTP MCP gateway unchanged.
	PlatformMCPBridge PlatformMCPBridgeFactory

	// TurnContinuationLimit bounds the runner-driven follow-up turns of work
	// that owes a pull request (turn_continuation.go) by progress: how many
	// CONSECUTIVE "continue the task" prompts may produce a turn that made
	// no tool call (any turn with a tool call resets the streak) and,
	// separately, how many retries in total a turn that ended on a model
	// provider error gets. A turn still unfinished after that fails the
	// session. Zero uses DefaultTurnContinuationLimit; negative disables
	// both, leaving only the single pull request nudge.
	TurnContinuationLimit int

	// TurnContinuationCeiling bounds the "continue the task" prompts of one
	// session in total, productive or not — the runaway guard behind the
	// progress bound above; the session's own duration and token budgets
	// still apply to every follow-up turn. Zero uses
	// DefaultTurnContinuationCeiling; negative removes the ceiling.
	TurnContinuationCeiling int

	// TurnContinuationUndeliveredLimit bounds the "continue the task"
	// prompts sent in a row while the session's pull request does not
	// deliver the work (still a draft or, on a rework run, without a commit
	// of the session's own since the run started) and gains no commit of
	// the session's own; a turn that pushes to the pull request starts the
	// count again. It is smaller than the overall ceiling, so a session
	// that keeps working but neither pushes nor marks its draft ready ends
	// not delivered before the runaway guard. Zero uses
	// DefaultTurnContinuationUndeliveredLimit; negative removes the
	// separate bound, leaving undelivered continuations bounded only by
	// the progress bound and the ceiling above.
	TurnContinuationUndeliveredLimit int

	// NarrationNudgeLimit bounds the narration-only nudges of one session
	// in total (narration_nudge.go): a development turn that ends on a
	// narration-only assistant message, with no tool call in that message
	// and no new commit or pull request, gets one automatic continuation
	// over the existing steer channel before the runner fails the session.
	// Zero uses DefaultNarrationNudgeLimit; negative disables the nudge,
	// leaving tail recovery on the continuation bounds alone.
	NarrationNudgeLimit int

	// RescueDir is where teardown archives a session's unpublished work —
	// uncommitted changes and commits no remote holds — as a patch before it
	// deletes the workarea (<RescueDir>/<session>/<time>-<id>/<repository>.patch).
	// Empty uses a "rescue" directory beside the worktree parent. When the
	// archive cannot be written the workarea is kept instead.
	RescueDir string

	// CommitInspectionTimeout bounds the final check for new commits across
	// all checkouts after a provider error. Zero uses 10s. Maximum 2m.
	CommitInspectionTimeout time.Duration

	// DepsExecer runs the post-acquire repository dependency install
	// step (loop.go step 2b-bis). Nil uses direct execution with a minimal
	// environment and bounded process-group cleanup. Tests substitute a fake
	// to assert the install command, working directory and order without
	// running real installs.
	DepsExecer DepsExecer

	// DepsInstallTimeout bounds the whole dependency install step.
	// Zero uses DefaultDepsInstallTimeout; negative disables the
	// step-side timeout (the caller owns ctx expiry).
	DepsInstallTimeout time.Duration

	// QuotaReporterForSession builds the per-session quota reporter
	// that forwards the sparse quota updates the session's harness
	// stream carries to the admitting daemon. The runner calls it
	// once per Run with the session id and the resolved harness
	// name ("codex" or "claude"); nil disables quota reporting
	// and leaves every event stream untouched.
	QuotaReporterForSession func(sessionID, harness string) *QuotaReporter

	// ConversationReporter receives each session's harness conversation
	// capture (id, state location, credential identity) right after the
	// harness starts, so the host can retain the conversation for a later
	// native resume. Nil disables reporting.
	ConversationReporter ConversationReporter

	// ShimSeat marks this Runner as the worker of a seat launched under
	// per-session shim ownership. When non-nil the runner persists every
	// terminal status body in the lease-independent terminal-status
	// outbox BEFORE the first send — completed, failed, or cancelled,
	// whether or not a terminal workarea lease was acquired — so a runner
	// killed after persist but before send has its exact bytes replayed
	// once by the daemon. Nil (the default) preserves the historical
	// behaviour: only the lease-bound completed path persists a replayable
	// body. The production `agent run` command sets this from the shim
	// launch contract in its own environment; the library itself stays
	// env-free.
	ShimSeat *ShimSeatConfig

	// OnHarnessProcessGroup, when non-nil, is invoked with each spawned
	// harness subprocess's resolved process group id (pgid) once the harness
	// starts. Headless shim ownership uses this to track every harness group
	// the runner started for bounded Stop teardown and reap verification.
	OnHarnessProcessGroup func(pgid int)

	// OnMoveControllerReady, when non-nil, is invoked once a headless session
	// spawns its live harness handle and attaches a HeadlessMoveController to
	// it. Headless shim ownership wires this into InProcessRunner.SetMoveHooks
	// so cooperative session_move stops reach the active runner loop.
	OnMoveControllerReady func(ctrl *HeadlessMoveController)

	// WorkspacePrepObserver receives real workspace-preparation progress
	// updates (clone, fetch, worktree add, kit toolchain, dependency install)
	// and a completion transition immediately before harness spawn. Nil
	// disables reporting.
	WorkspacePrepObserver WorkspacePrepObserver
}

// KitDetector resolves the ordered kit manifests that apply to a worktree
// at repoRoot for targetOS (foundation → framework → project). Returns an
// empty slice when no kit applies. Implemented by KitRegistry.DetectForRepo.
type KitDetector func(repoRoot, targetOS string) ([]kit.ManifestView, error)

// KitComposer resolves target-aware kit lifecycle and command demand.
type KitComposer func(repoRoot string, target kit.CompositionTarget, selected []kit.Selection) (*kit.ToolchainDemand, error)

// KitSkillDetector resolves kit skill sources against the cloned worktree
// path so skill injection uses the actual repo's detected kits. Implemented
// by KitRegistry.SkillSourcesForRepo.
type KitSkillDetector func(repoRoot, targetOS string) ([]kit.KitSkillSource, error)

// KitPromptFragmentDetector resolves kit prompt-fragment sources against
// the cloned worktree path for workType-filtered injection. Implemented
// by KitRegistry.PromptFragmentSourcesForRepo.
type KitPromptFragmentDetector func(repoRoot, targetOS string) ([]kit.KitPromptFragmentSource, error)

// ShimSeatConfig identifies one shim-owned seat to the runner: the attempt
// is the session-scoped terminal sequence the runner assigns to its terminal
// body — 1 for the runner's own terminal status — so the key stays fixed
// across shim resumes. Zero is never a valid attempt; the zero value of the
// POINTER (nil) is what disables the behaviour.
type ShimSeatConfig struct {
	// Attempt is the session-scoped terminal sequence for the outbox key.
	Attempt uint64
}

// DepsExecer runs repository dependency install commands against
// the acquired worktree. It mirrors kit.Execer so the dependency
// install step can use the existing test seam. Production code leaves
// Options.DepsExecer nil and gets the direct dependency installer.
type DepsExecer = kit.Execer

// Runner is the long-lived per-daemon orchestrator. Build one via
// [New] at daemon startup and call [Runner.Run] for every claimed
// QueuedWork.
//
// Runner is safe for concurrent use across sessions: every method
// holds only per-Run state via locals; collaborators (Registry,
// WorktreeManager, etc.) are documented as concurrency-safe by their
// own packages.
type Runner struct {
	registry                          *Registry
	wt                                *worktree.Manager
	poster                            *result.Poster
	credentialProvider                CredentialProvider
	executionSecurityReporterOverride ExecutionSecurityReporter
	envc                              *env.Composer
	mcpb                              *mcp.Builder
	store                             *state.Store
	promptBuilder                     *prompt.Builder
	httpClient                        *http.Client
	logger                            *slog.Logger
	now                               func() time.Time
	maxDuration                       time.Duration
	idleTimeout                       time.Duration
	providerStallTimeout              time.Duration
	commitInspectionTimeout           time.Duration
	providerStallRetries              int
	preserveOnFail                    bool
	preserveAlways                    bool
	skipBackstop                      bool
	skipSteering                      bool
	skipPostSession                   bool
	hbInterval                        time.Duration
	contactTimeout                    time.Duration
	messageWait                       time.Duration // Zero: defaultMessageWait.
	messageLedgerDir                  string        // Empty: the state directory.
	stepHeartbeatInterval             time.Duration
	statusBeaconInterval              time.Duration
	spanEmissionEnabled               bool
	spanEndpointPath                  string
	kitSkillSources                   []kit.KitSkillSource
	kitSkillDetector                  KitSkillDetector
	kitPromptFragDetector             KitPromptFragmentDetector
	kitDetector                       KitDetector
	kitComposer                       KitComposer
	kitTargetOS                       string
	additionalExtensionDecorator      agent.ExtensionDecorator
	capabilityRealizations            *agent.CapabilityRealizationRegistry
	capabilityParameterBinders        *CapabilityParameterBinderRegistry
	preparedCapabilities              capabilityRealizationResolver
	protectedRuntimeMCPSelector       ProtectedRuntimeMCPSelector
	protectedRuntimeMCPV2Selector     ProtectedRuntimeMCPV2Selector
	selectionPolicy                   protectedRuntimeMCPSelectionPolicy

	// heartbeatNow is the clock that contactTimeout is measured with. Nil, as
	// always outside tests, is the real one.
	heartbeatNow func() time.Time

	// rescueDir is Options.RescueDir (see rescueRoot for the default).
	rescueDir string
	// depsExecer is Options.DepsExecer.
	depsExecer DepsExecer
	// depsInstallTimeout is Options.DepsInstallTimeout.
	depsInstallTimeout time.Duration
	// turnContinuationLimit is Options.TurnContinuationLimit.
	turnContinuationLimit int
	// turnContinuationCeiling is Options.TurnContinuationCeiling.
	turnContinuationCeiling int
	// turnContinuationUndeliveredLimit is
	// Options.TurnContinuationUndeliveredLimit.
	turnContinuationUndeliveredLimit int
	// narrationNudgeLimit is Options.NarrationNudgeLimit.
	narrationNudgeLimit int
	// maxToolOutputBytes is Options.MaxToolOutputBytes, resolved to
	// DefaultMaxToolOutputBytes when unset. It bounds one tool result's
	// retained content (see truncateToolOutput).
	maxToolOutputBytes int
	// providerRetryBackoff spaces provider-error retries; nil uses
	// defaultProviderRetryBackoff. Tests substitute a zero wait.
	providerRetryBackoff func(attempt int) time.Duration
	// observeStream lets tests synchronize a takeover with the stage deadline.
	observeStream func(context.Context, *heartbeat.Pulser)
	// pullRequestLookup reads refs from the session checkout's origin for
	// the session pull request verifier. Nil uses `git ls-remote origin`;
	// tests wrap it to observe lookups.
	pullRequestLookup pullRequestRefLookup
	// pullRequestDraftLookup reads whether the session's pull request is a
	// draft. Nil uses the runner's `gh pr view` query; tests replace it.
	pullRequestDraftLookup pullRequestDraftLookup
	// pullRequestHeadLookup reads the session checkout's local HEAD for
	// the session pull request verifier. Nil uses captureHeadSHA; tests
	// replace it.
	pullRequestHeadLookup pullRequestHeadLookup

	// interactiveNoticeIdlePolls is Options.InteractiveNoticeIdlePolls,
	// resolved to interactiveNoticeIdlePolls when unset. Negative disables
	// the idle shortcut (the offer waits under the long pull cap).
	interactiveNoticeIdlePolls int
	// interactiveNoticeClaimGracePolls is
	// Options.InteractiveNoticeClaimGracePolls, resolved to
	// interactiveNoticeClaimGracePolls when unset. Negative waits without
	// expiring the claim grace.
	interactiveNoticeClaimGracePolls int

	// interactiveNoticeClock overrides the interactive supervisor's
	// notice-retry clock. Nil in production (real time); tests substitute a
	// fake so a refused notice's retry is driven deterministically instead of
	// by sleeping. See Runner.noticeRetryClock.
	interactiveNoticeClock interviewClock

	// idleClock overrides the idle/no-progress watchdog timer source in
	// consumeEvents. Nil in production (real time); tests substitute a
	// manual clock so watchdog expiry is tripped explicitly instead of by
	// sleeping past a wall-clock window. See Runner.idleTimer.
	idleClock interviewClock

	// quotaReporterForSession builds the per-session quota reporter
	// (see Options.QuotaReporterForSession). Nil disables reporting.
	quotaReporterForSession func(sessionID, harness string) *QuotaReporter
	// conversationReporter is Options.ConversationReporter.
	conversationReporter ConversationReporter
	// loginLookup returns the process environment reader and home
	// directory the host-login account is read under; nil uses the real
	// process (os.Getenv, os.UserHomeDir). Tests point it at fixtures.
	loginLookup func() (getenv func(string) string, home string)
	// conversationWatches holds the sessions whose conversation is not yet
	// resolved (watchConversation), guarded by conversationWatchMu.
	conversationWatchMu sync.Mutex
	conversationWatches map[string]*conversationWatch
	// quotaReporters holds the live per-session reporters, keyed by
	// session id. A reporter is registered once per Run and released
	// when the run ends, so the consecutive-update dedup sees every
	// loop of the session (main stream, tails, interactive drain).
	quotaReportersMu sync.Mutex
	quotaReporters   map[string]*QuotaReporter

	// interactiveUsage holds the live per-session transcript-tail usage
	// totals, keyed by session id. An interactive dispatch registers its
	// totals before supervising the PTY so the step-heartbeat emitter
	// (wired in runLoop before the dispatch) reads the same running
	// total the terminal report carries; the entry is released when the
	// dispatch returns. Guarded by interactiveUsageMu; the totals value
	// itself is concurrency-safe.
	interactiveUsageMu sync.Mutex
	interactiveUsage   map[string]*interactiveUsageTotals

	// shimSeat is Options.ShimSeat (see its doc comment). Nil disables
	// the standalone outbox persist; non-nil persists every terminal
	// status body before the first send.
	shimSeat *ShimSeatConfig

	// onHarnessProcessGroup is Options.OnHarnessProcessGroup.
	onHarnessProcessGroup func(pgid int)

	// onMoveControllerReady is Options.OnMoveControllerReady.
	onMoveControllerReady func(ctrl *HeadlessMoveController)
	moveCtrlMu            sync.Mutex
	moveCtrls             map[string]*HeadlessMoveController

	// prepObserver is Options.WorkspacePrepObserver.
	prepObserver WorkspacePrepObserver

	// platformMCPBridge is Options.PlatformMCPBridge (see its doc comment).
	platformMCPBridge PlatformMCPBridgeFactory
}

// PlatformMCPBridgeFactory optionally substitutes an embedder-owned stdio
// MCP bridge for the runner's default platform HTTP MCP gateway when a
// harness requires stdio MCP delivery.
//
// Invoked only when the session would otherwise receive the default platform
// HTTP MCP server (non-local runtime transport, harness delivers MCP,
// PlatformURL, session bearer, and SessionID all present). Returning
// (cfg, true) replaces that leading HTTP entry with cfg. The returned server
// MUST use stdio transport (Type == "" or "stdio"), declare a non-empty Name
// and Command, carry no URL, HTTP Headers, or header helper, and never embed
// the session bearer token in Args or Env. Invalid returns fail the spawn
// closed instead of falling back to HTTP or dropping the platform gate.
// Returning (_, false) keeps the default HTTP gateway unchanged.
type PlatformMCPBridgeFactory func(qw QueuedWork, provider agent.Provider, mode agent.PromptSessionMode) (agent.MCPServerConfig, bool)

// RuntimeCredentials are the bearer-token credentials needed for session
// heartbeats and status posts.
type RuntimeCredentials struct {
	WorkerID  string
	AuthToken string
}

// CredentialProvider returns the freshest worker runtime credentials available
// to the caller. Implementations should be cheap and concurrency-safe.
type CredentialProvider func(context.Context) (RuntimeCredentials, error)

// New constructs a Runner from opts. Returns an error when any
// required collaborator is missing.
func New(opts Options) (*Runner, error) {
	if opts.CommitInspectionTimeout < 0 || opts.CommitInspectionTimeout > rescueGitTimeout {
		return nil, fmt.Errorf("runner: CommitInspectionTimeout must be between 0 and %s", rescueGitTimeout)
	}
	if opts.CommitInspectionTimeout == 0 {
		opts.CommitInspectionTimeout = 10 * time.Second
	}
	if opts.Registry == nil {
		return nil, errors.New("runner: Registry is required")
	}
	if opts.WorktreeManager == nil {
		return nil, errors.New("runner: WorktreeManager is required")
	}
	if opts.Poster == nil {
		return nil, errors.New("runner: Poster is required")
	}
	selectionPolicy, err := newProtectedRuntimeMCPSelectionPolicy(opts.ProtectedRuntimeMCPSelector, opts.ProtectedRuntimeMCPV2Selector, opts.ProtectedRuntimeMCPDualSelectionPolicy, opts.CapabilityRealizations)
	if err != nil {
		return nil, err
	}
	preparedCapabilities, err := newPreparedCapabilityResolver(opts.CapabilityRealizations, opts.CapabilityParameterBinders)
	if err != nil {
		return nil, err
	}
	r := &Runner{
		registry:                          opts.Registry,
		wt:                                opts.WorktreeManager,
		poster:                            opts.Poster,
		credentialProvider:                opts.CredentialProvider,
		executionSecurityReporterOverride: opts.ExecutionSecurityReporter,
		envc:                              opts.EnvComposer,
		mcpb:                              opts.MCPBuilder,
		store:                             opts.StateStore,
		promptBuilder:                     opts.PromptBuilder,
		httpClient:                        opts.HTTPClient,
		logger:                            opts.Logger,
		now:                               opts.Now,
		maxDuration:                       opts.MaxSessionDuration,
		idleTimeout:                       opts.IdleTimeout,
		providerStallTimeout:              opts.ProviderStallTimeout,
		providerStallRetries:              opts.ProviderStallRetries,
		preserveOnFail:                    opts.PreserveWorktreeOnFailure,
		preserveAlways:                    opts.PreserveWorktreeAlways,
		skipBackstop:                      opts.SkipBackstop,
		skipSteering:                      opts.SkipSteering,
		skipPostSession:                   opts.SkipPostSession,
		hbInterval:                        opts.HeartbeatInterval,
		contactTimeout:                    opts.ContactTimeout,
		statusBeaconInterval:              opts.StatusBeaconInterval,
		stepHeartbeatInterval:             opts.StepHeartbeatInterval,
		spanEmissionEnabled:               opts.SpanEmissionEnabled,
		spanEndpointPath:                  opts.SpanEndpointPath,
		kitSkillSources:                   opts.KitSkillSources,
		kitSkillDetector:                  opts.KitSkillDetector,
		kitPromptFragDetector:             opts.KitPromptFragmentDetector,
		kitDetector:                       opts.KitDetector,
		kitComposer:                       opts.KitComposer,
		kitTargetOS:                       opts.KitTargetOS,
		additionalExtensionDecorator:      opts.AdditionalExtensionDecorator,
		capabilityRealizations:            opts.CapabilityRealizations,
		capabilityParameterBinders:        opts.CapabilityParameterBinders,
		preparedCapabilities:              preparedCapabilities,
		protectedRuntimeMCPSelector:       selectionPolicy.v1,
		protectedRuntimeMCPV2Selector:     selectionPolicy.v2,
		selectionPolicy:                   selectionPolicy,
		rescueDir:                         opts.RescueDir,
		depsExecer:                        opts.DepsExecer,
		commitInspectionTimeout:           opts.CommitInspectionTimeout,
		depsInstallTimeout:                opts.DepsInstallTimeout,
		turnContinuationLimit:             opts.TurnContinuationLimit,
		turnContinuationCeiling:           opts.TurnContinuationCeiling,
		turnContinuationUndeliveredLimit:  opts.TurnContinuationUndeliveredLimit,
		narrationNudgeLimit:               opts.NarrationNudgeLimit,
		maxToolOutputBytes:                opts.MaxToolOutputBytes,
		quotaReporterForSession:           opts.QuotaReporterForSession,
		conversationReporter:              opts.ConversationReporter,
		quotaReporters:                    map[string]*QuotaReporter{},
		interactiveUsage:                  map[string]*interactiveUsageTotals{},
		shimSeat:                          opts.ShimSeat,
		onHarnessProcessGroup:             opts.OnHarnessProcessGroup,
		onMoveControllerReady:             opts.OnMoveControllerReady,
		moveCtrls:                         map[string]*HeadlessMoveController{},
		prepObserver:                      opts.WorkspacePrepObserver,
		platformMCPBridge:                 opts.PlatformMCPBridge,
	}
	if r.envc == nil {
		r.envc = env.NewComposer()
	}
	if r.mcpb == nil {
		r.mcpb = mcp.NewBuilder()
	}
	if r.store == nil {
		r.store = state.NewStore()
	}
	if r.promptBuilder == nil {
		r.promptBuilder = &prompt.Builder{}
	}
	if r.httpClient == nil {
		r.httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	if r.logger == nil {
		r.logger = slog.Default()
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.maxDuration == 0 {
		r.maxDuration = DefaultMaxSessionDuration
	}
	if r.idleTimeout == 0 {
		r.idleTimeout = DefaultIdleTimeout
	}
	if r.providerStallTimeout < 0 {
		// Negative opts out explicitly; zero (unset) keeps the
		// detector disabled until a caller opts in with a positive
		// window. Normalize both to the same disarmed value so
		// consumeEvents reads one condition.
		r.providerStallTimeout = 0
	}
	if r.providerStallRetries == 0 {
		r.providerStallRetries = DefaultProviderStallRetries
	}
	if r.maxToolOutputBytes <= 0 {
		r.maxToolOutputBytes = DefaultMaxToolOutputBytes
	}
	if opts.InteractiveNoticeIdlePolls == 0 {
		r.interactiveNoticeIdlePolls = interactiveNoticeIdlePolls
	} else {
		r.interactiveNoticeIdlePolls = opts.InteractiveNoticeIdlePolls
	}
	if opts.InteractiveNoticeClaimGracePolls == 0 {
		r.interactiveNoticeClaimGracePolls = interactiveNoticeClaimGracePolls
	} else {
		r.interactiveNoticeClaimGracePolls = opts.InteractiveNoticeClaimGracePolls
	}
	return r, nil
}

// terminalResultPostContext preserves parent values while detaching terminal
// result delivery from the run's cancellation/deadline. The replacement
// deadline keeps cleanup bounded even when the platform is unavailable.
func terminalResultPostContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), terminalResultPostTimeout)
}

// A live headless caller can interrupt delivery even after the run budget
// expired. Already stopped sessions still get their bounded final report.
func (r *Runner) deliveryContext(ctx context.Context, qw QueuedWork) (context.Context, context.CancelFunc) {
	if qw.isInteractive() {
		return terminalResultPostContext(ctx)
	}
	if ctx.Err() != nil {
		return context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	}
	window := r.contactTimeout
	if window <= 0 {
		window = heartbeat.DefaultContactTimeout
	}
	return result.WithDeliveryTimeout(ctx, window)
}

// Run orchestrates one session end-to-end. It does not return until
// the session has reached a terminal state (success, failure, or
// cancellation) and the result has been posted.
//
// The returned Result is always non-nil — on a fatal error the
// Result.Status is "failed" and Result.FailureMode classifies the
// reason. Callers should log err and inspect Result for the
// platform-relevant fields (PR URL, cost, etc).
//
// Cancellation: ctx is honored at every step. A cancelled ctx
// short-circuits the loop with FailureMode "timeout"; the runner
// still attempts result.Post + teardown so platform state stays
// consistent.
func (r *Runner) Run(ctx context.Context, qw QueuedWork) (*Result, error) {
	return r.run(ctx, qw, nil)
}

// RunAdmitted consumes a prior explicit-harness PreflightHarness result. The
// opaque admission is checked against this Runner's registry and selector
// intent, then its exact provider/harness pair is carried through the run
// without a second registry resolution. Pass nil only for absent-harness legacy
// work; that path retains posterior selection inside the named legacy adapter.
func (r *Runner) RunAdmitted(ctx context.Context, qw QueuedWork, admission *HarnessAdmission) (*Result, error) {
	return r.run(ctx, qw, admission)
}

// recordWriterQuiescence records the ordinary-writer half of the
// writer-quiescence boundary: the caller proves the terminal generation
// stopped and reaped through the handle it supervised, then records the
// outcome here — before lease settlement — so an archive-disposition
// release carries quiescence evidence into the archive manifest (durable
// via the lease record, surviving daemon reapers and restarts). Only a
// clean Stop proves the owned writers gone, so callers pass quiesced=true
// solely when Stop returned nil; a timed-out or failed Stop records false
// and the release stays unquiesced evidence, never refused. A nil manager
// or empty session records nothing; those releases stay unquiesced
// evidence, never refused.
func (r *Runner) recordWriterQuiescence(sessionID string, quiesced bool) {
	if r.wt == nil || sessionID == "" {
		return
	}
	r.wt.RequireWriterQuiescence(sessionID, quiesced)
}

func (r *Runner) run(ctx context.Context, qw QueuedWork, admission *HarnessAdmission) (*Result, error) {
	bound, bindErr := bindCapabilityRealizationSelection(qw, r.capabilityRealizations, r.selectionPolicy, true)
	if bindErr != nil {
		r.reportUnusedResume(ctx, qw)
		return nil, fmt.Errorf("runner: bind capability realization selection: %w", bindErr)
	}
	qw = bound
	// Validate the dispatch trace context at the consumer boundary,
	// before validation, posters, spans or attach wiring read it. See
	// sanitizeDispatchTrace: malformed context is omitted telemetry,
	// never fatal, and never authorizes a tenant/session transition.
	qw.Traceparent, qw.Tracestate = sanitizeDispatchTrace(qw.Traceparent, qw.Tracestate)
	startedAt := r.now().UnixMilli()

	// Apply the runner-side upper-bound timeout if requested.
	runCtx := ctx
	var runCancel context.CancelFunc
	if r.maxDuration > 0 {
		runCtx, runCancel = withLimit(withCallerContext(ctx), r.maxDuration)
		defer runCancel()
	}

	// Validate the QueuedWork early so callers get a clear error.
	if err := validateQueuedWork(qw); err != nil {
		r.reportUnusedResume(ctx, qw)
		res := &Result{
			SessionID:       qw.SessionID,
			IssueIdentifier: qw.IssueIdentifier,
			StartedAt:       startedAt,
			FinishedAt:      r.now().UnixMilli(),
		}
		res.Status = "failed"
		res.FailureMode = FailurePromptRender
		res.Error = err.Error()
		// Best-effort post; ignore errors on the failure path. Validation may
		// observe an already-cancelled caller, so terminal delivery gets the same
		// detached, bounded cleanup context as the normal post-run path.
		postCtx, postCancel := r.deliveryContext(ctx, qw)
		_ = r.poster.Post(postCtx, qw.SessionID, res.Result)
		postCancel()
		return res, fmt.Errorf("runner: invalid QueuedWork: %w", err)
	}

	// Drive the loop. loop.go owns the step sequence; the helpers
	// here own the result envelope + post-Run teardown.
	// Writer quiescence is recorded inside runLoop's terminal Stop
	// (see loop.go): only a clean Stop proves the owned writers
	// stopped and reaped, so a timed-out Stop must not become durable
	// quiesced evidence.
	//
	// A work item carrying stage transitions moves its tracker status here,
	// not in the legacy post-session block: start before the loop, the
	// outcome's target after it (stage_outcome.go). A follow-up may leave the
	// issue where it is, so its start waits for the outcome.
	qw.ResumeHasPrompt = withBriefedStagePrompt(qw).ResumeHasPrompt // false if another stage prompt wins
	var stageStart *StageTransitionRecord
	if !qw.followUp() {
		stageStart = r.applyStageStart(runCtx, qw)
	}
	res, runErr := r.runLoop(runCtx, qw, startedAt, admission)
	if res != nil {
		qw.ResumeHasPrompt = qw.ResumeHasPrompt && !res.messageDropped
		if qw.ResumeHasPrompt {
			qw.settleAnswer(res)
		}
		// A stopped follow-up may have left work before its turn was classified.
		res.answerOnly = res.answerOnly && (res.Status == "completed" || res.FailureMode == FailureAgentBlocked)
		qw.answerOnly = res.answerOnly
	}
	r.checkpointProviderError(qw, res)
	r.checkpointFailedSession(qw, res)
	r.finishStageTransition(runCtx, qw, res, stageStart)
	// Retain the runner warning field while copying it to the terminal wire.
	if res != nil {
		res.Result.PostSessionWarnings = res.PostSessionWarnings
	}
	retainForMove := res != nil && res.retainForMove
	teardownRequired := !retainForMove && shouldTeardown(res, r.preserveOnFail, r.preserveAlways)
	// Never delete work that exists nowhere else: a teardown first archives
	// every checkout's unpublished work under the rescue directory, and keeps
	// the workarea when the archive cannot be written. Interactive sessions
	// take the same path except on the completed path, where the publication
	// hold below already retains an unpublished workarea.
	//
	// Preservation runs in two phases sharing one teardown directory. Patches
	// archive before the terminal lease decision (the disposition needs to
	// know whether unpublished work survived), while terminal evidence waits
	// until the final status is known: the lease decision below can flip a
	// completed session to failed, and sampling evidence before that flip
	// would drop the failed session's manifest.
	retainUnpreserved := res != nil && res.commitUnknown
	if retainUnpreserved {
		teardownRequired = false
	}
	initialTeardown := teardownRequired
	var pres *teardownPreservation
	patchesAttempted := false
	if initialTeardown && (!qw.isInteractive() || res == nil || res.Status != "completed") {
		pres = r.newTeardownPreservation(qw.SessionID)
		patchesAttempted = true
		if !r.preservePatches(qw, res, pres) {
			teardownRequired = false
			retainUnpreserved = true
		}
	}
	leaseAcquired := false
	leasePrepared := false
	interactiveDisposition := qw.isInteractive() && res.Status == "completed" && teardownRequired
	leaseRequested := qw.TerminalWorkareaLease != nil
	var terminalResultID string
	var leaseProjection *workarea.TerminalLeaseProjection
	var archiveReference *workarea.TerminalArchiveReference
	var preparedStatusBody []byte

	// A requested successful hold, or the local loss-prevention hold for an
	// unpublished interactive result, is established before every terminal HTTP
	// exchange. Preservation selects the final disposition; it cannot suppress
	// the descriptor or durable state machine.
	if (leaseRequested || interactiveDisposition) && res.Status == "completed" {
		leaseRequest := qw.TerminalWorkareaLease
		if leaseRequest == nil {
			request := workarea.DefaultTerminalLeaseRequest()
			leaseRequest = &request
		}
		policy, policyErr := leaseRequest.Policy()
		if policyErr != nil {
			leaseErr := fmt.Errorf("runner: terminal workarea lease policy: %w", policyErr)
			markTerminalLeaseFailure(res, leaseErr)
			runErr = errors.Join(runErr, leaseErr)
		} else {
			computedTerminalResultID, identityErr := stableTerminalResultID(qw.SessionID, res.Result)
			if identityErr != nil {
				leaseErr := fmt.Errorf("runner: terminal result identity: %w", identityErr)
				markTerminalLeaseFailure(res, leaseErr)
				runErr = errors.Join(runErr, leaseErr)
			} else {
				terminalResultID = computedTerminalResultID
				disposition := "destroy"
				if retainForMove {
					// Even a requested lease released before the move reply
					// must leave the source in place for final capture.
					disposition = "pause"
				} else if r.preserveAlways || retainUnpreserved {
					disposition = "archive"
				}
				acquireSpec := workarea.AcquireSpec{
					SessionID: qw.SessionID, TerminalResultID: terminalResultID, Policy: policy,
					ReleaseRequested: true, ReleaseDisposition: disposition,
				}
				var lease *workarea.TerminalLease
				var acquireErr error
				if interactiveDisposition {
					inspectionCtx, inspectionCancel := context.WithTimeout(context.Background(), 30*time.Second)
					var assessment worktree.PublicationAssessment
					lease, assessment, acquireErr = r.wt.AcquireInteractiveTerminalLease(
						inspectionCtx, interactivePublicationSpec(qw, sessionDocumentPrefix(res, res.WorktreePath)), acquireSpec, leaseRequested,
					)
					inspectionCancel()
					r.logger.Info("interactive workarea publication disposition",
						"sessionId", qw.SessionID, "retain", assessment.Retain,
						"reason", assessment.Reason, "repository", assessment.RepositoryName)
				} else {
					lease, acquireErr = r.wt.AcquireTerminalLease(context.Background(), acquireSpec)
				}
				if acquireErr != nil {
					leaseErr := fmt.Errorf("runner: acquire terminal workarea lease and defer teardown: %w", acquireErr)
					markTerminalLeaseFailure(res, leaseErr)
					runErr = errors.Join(runErr, leaseErr)
				} else if lease != nil {
					leaseAcquired = true
					projection := lease.Descriptor().Projection()
					leaseProjection = &projection
					// The archive provider's release commits after this status
					// body is persisted (teardown runs below), so the
					// reference cannot be predicted here. When the release
					// already recorded one — a resumed run whose earlier
					// attempt committed the archive — carry it beside the
					// closed four-field lease projection. A fresh lease
					// with no committed archive posts the lease alone.
					if lease.ArchiveReference != nil {
						archiveReference = lease.ArchiveReference
						res.TerminalArchiveReference = archiveReference
					}
					body, bodyErr := r.poster.PrepareTerminalStatusBodyWithOptions(context.Background(), qw.SessionID, res.Result, result.PostOptions{TerminalWorkareaLease: leaseProjection, TerminalArchiveReference: archiveReference, ContextPack: res.ContextPack})
					if bodyErr != nil {
						leaseErr := fmt.Errorf("runner: encode immutable terminal status body: %w", bodyErr)
						markTerminalLeaseFailure(res, leaseErr)
						runErr = errors.Join(runErr, leaseErr)
					} else if registerErr := r.wt.RegisterTerminalReceiver(r.poster.ReceiverKey(), r.poster.TerminalStatusEndpoint(qw.SessionID)); registerErr != nil {
						leaseErr := fmt.Errorf("runner: register terminal status receiver: %w", registerErr)
						markTerminalLeaseFailure(res, leaseErr)
						runErr = errors.Join(runErr, leaseErr)
					} else if _, saveErr := r.wt.SaveTerminalStatus(context.Background(), workarea.TerminalStatusSaveSpec{
						LeaseID: lease.LeaseID, SessionID: lease.SessionID, TerminalResultID: lease.TerminalResultID,
						WorkareaID: lease.WorkareaID, ReceiverKey: r.poster.ReceiverKey(), Body: body,
						ExpectedExpiresAt: lease.ExpiresAt, DeadlineAt: lease.ExpiresAt,
					}); saveErr != nil {
						leaseErr := fmt.Errorf("runner: persist immutable terminal status body: %w", saveErr)
						markTerminalLeaseFailure(res, leaseErr)
						runErr = errors.Join(runErr, leaseErr)
					} else {
						preparedStatusBody = body
						res.TerminalWorkareaLease = leaseProjection
						leasePrepared = true
					}
				}
			}
		}
	}

	// Terminal evidence is archived against the FINAL status: the lease
	// decision above can flip a completed session to failed, and evidence
	// sampled before that flip would lose the failed session's manifest.
	// The teardown shares one directory between the patch phase above and
	// this phase, so one teardown still counts as a single attempt under
	// the per-session retention boundary.
	if initialTeardown {
		finalGate := !qw.isInteractive() || res == nil || res.Status != "completed"
		if pres == nil && finalGate {
			pres = r.newTeardownPreservation(qw.SessionID)
		}
		if pres != nil && finalGate && res != nil && res.Status == "failed" && len(res.terminalTranscripts) > 0 {
			// Failed-session transcript tails share this teardown's directory
			// with patches and descriptors. When the runner owns the
			// teardown, tails are fail-closed: a tail failure keeps the
			// workarea, and only this goroutine performs that teardown
			// (below), so nothing can race the keep decision. A session
			// that reached a terminal lease before failing (lease
			// preparation flipped completed to failed) hands its workarea
			// to the lease, whose disposition was durably fixed at
			// acquisition and is executed by the lease reaper. The runner
			// does not rewrite that disposition after the fact: a late
			// rewrite races the reaper and cannot be made durable when the
			// lease store itself is what failed. Tails there are
			// best-effort and a failure is reported, never claimed retained.
			if failed, ok := r.archiveFailedSessionEvidence(qw, res, pres.dirFor); !ok {
				if leaseAcquired {
					appendTranscriptEvidenceWarning(res, failed, "workarea follows its terminal lease")
				} else {
					teardownRequired = false
					appendTranscriptEvidenceWarning(res, failed, "workarea retained")
				}
			}
		}
		if pres != nil && finalGate {
			r.preserveTerminalEvidenceFinal(qw, res, pres)
		}
		if pres != nil && (patchesAttempted || finalGate || pres.archiveDir != "") {
			r.finalizeTeardownPreservation(qw, pres)
		}
	}

	// A shim-owned seat persists every terminal status body in the
	// lease-independent outbox BEFORE the first send — completed, failed, or
	// cancelled, whether or not a terminal workarea lease was acquired. The
	// daemon replayer drains exactly these leaseless records, so a runner
	// killed after this persist but before the send below has its exact
	// bytes replayed once. A persist failure never changes the seat's
	// outcome: the send below remains authoritative, and a successful send
	// needs no replay. The failure is logged so a seat that persistently
	// cannot persist is visible, but the seat reports what the work did —
	// unlike the lease path, where a missing hold means the successful
	// workarea cannot be proved retained and the seat must fail.
	standalonePrepared := false
	// A terminal body lives in exactly one record. When the lease path
	// already prepared the body, the standalone outbox stays empty: the
	// lease-bound record owns the replay. Persisting both would leave two
	// records for one session, and the lease loop plus the standalone
	// loop would send the same terminal twice if the runner died before
	// the first send.
	if r.shimSeat != nil && res.Status != "" && !leasePrepared {
		standaloneBody, bodyErr := r.poster.PrepareTerminalStatusBodyWithOptions(context.Background(), qw.SessionID, res.Result, result.PostOptions{TerminalWorkareaLease: leaseProjection, ContextPack: res.ContextPack})
		if bodyErr != nil {
			r.logger.Warn("standalone terminal status body not persisted; sending without replay",
				"sessionId", qw.SessionID, "err", bodyErr)
			standaloneBody = nil
		}
		if standaloneBody != nil {
			standaloneDigest, identityErr := stableTerminalResultID(qw.SessionID, res.Result)
			if identityErr != nil {
				r.logger.Warn("standalone terminal status body not persisted; sending without replay",
					"sessionId", qw.SessionID, "err", identityErr)
			} else if registerErr := r.wt.RegisterTerminalReceiver(r.poster.ReceiverKey(), r.poster.TerminalStatusEndpoint(qw.SessionID)); registerErr != nil {
				r.logger.Warn("standalone terminal status body not persisted; sending without replay",
					"sessionId", qw.SessionID, "err", registerErr)
			} else if _, saveErr := r.wt.SaveStandaloneTerminalOutbox(context.Background(), workarea.StandaloneOutboxSaveSpec{
				SessionID: qw.SessionID, Attempt: r.shimSeat.Attempt, TerminalResultID: standaloneDigest,
				ReceiverKey: r.poster.ReceiverKey(), Body: standaloneBody,
				// The record's own delivery bound, not a borrowed lease
				// duration: a daemon back after the lease window must
				// still replay an unsent terminal rather than
				// dead-letter it on arrival.
				DeadlineAt: r.now().Add(workarea.StandaloneOutboxDeadline).UTC().Truncate(time.Millisecond),
				Kind:       workarea.StandaloneOutboxTerminal,
			}); saveErr != nil {
				r.logger.Warn("standalone terminal status body not persisted; sending without replay",
					"sessionId", qw.SessionID, "err", saveErr)
			} else {
				standalonePrepared = true
				// The standalone body is the exact bytes the send below
				// transmits: when a lease already prepared the same body,
				// reuse it; otherwise send the bytes just persisted so
				// persist and first send can never disagree.
				preparedStatusBody = standaloneBody
			}
		}
	}

	// Terminal delivery may outlive the run budget but remains bounded, including
	// prepared leased statuses whose immutable outbox body may need replay.
	postCtx, postCancel := r.deliveryContext(ctx, qw)
	var postOutcome result.PostOutcome
	if leasePrepared || standalonePrepared {
		postOutcome = r.poster.PostPreparedOutcome(postCtx, qw.SessionID, res.Result, preparedStatusBody)
	} else {
		postOutcome = r.poster.PostWithOptionsOutcome(postCtx, qw.SessionID, res.Result, result.PostOptions{ContextPack: res.ContextPack})
	}
	postCancel()
	if standalonePrepared && postOutcome.StatusObserved() {
		if observeErr := r.wt.MarkStandaloneTerminalOutboxDelivered(context.Background(), qw.SessionID, r.shimSeat.Attempt); observeErr != nil {
			r.logger.Warn("terminal status delivery persistence failed; restart replay remains armed",
				"sessionId", qw.SessionID, "err", observeErr)
		}
	}
	if leasePrepared && postOutcome.StatusObserved() {
		if _, observeErr := r.wt.MarkTerminalStatusDelivered(context.Background(), leaseProjection.LeaseID, qw.SessionID, terminalResultID, leaseProjection.WorkareaID); observeErr != nil {
			r.logger.Warn("terminal status delivery persistence failed; restart replay remains armed",
				"sessionId", qw.SessionID, "terminalResultId", terminalResultID, "err", observeErr)
		}
	}
	if postErr := postOutcome.Err(); postErr != nil {
		// Log + record the post failure on the result. A prepared lease remains
		// exclusive until semantic acknowledgement or bounded expiry/reaping.
		r.logger.Warn(
			"result post failed",
			"sessionId", qw.SessionID,
			"err", postErr,
		)
		if res.Error == "" {
			res.Error = fmt.Sprintf("result post failed: %v", postErr)
		}
	}

	// The leased path already received its ordinary teardown request before the
	// status post. Every other path retains the legacy post-then-teardown order.
	if teardownRequired && !leaseAcquired {
		if err := r.wt.Teardown(context.Background(), qw.SessionID); err != nil {
			r.logger.Warn(
				"worktree teardown failed",
				"sessionId", qw.SessionID,
				"err", err,
			)
		}
	}

	res.FinishedAt = r.now().UnixMilli()
	return res, runErr
}

func stableTerminalResultID(sessionID string, terminal agent.Result) (string, error) {
	encoded, err := json.Marshal(struct {
		SessionID string       `json:"sessionId"`
		Result    agent.Result `json:"result"`
	}{SessionID: sessionID, Result: terminal})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return "tr_" + hex.EncodeToString(sum[:16]), nil
}

func markTerminalLeaseFailure(res *Result, err error) {
	res.Status = "failed"
	res.FailureMode = FailureTerminalWorkareaLease
	res.Error = err.Error()
	res.TerminalWorkareaLease = nil
}

// sanitizeDispatchTrace validates the dispatch W3C trace context at the
// consumer boundary, before any poster, span or attach wiring reads it.
// The trace context is correlation-only telemetry: (organization, session)
// remains the lifecycle authority, so a trace id never authorizes a
// tenant or session transition. A malformed traceparent or tracestate is
// omitted (the run keeps its locally-minted root), never fatal — invalid
// context must not weaken execution. Each field is judged independently:
// a valid tracestate still flows when the traceparent is absent, matching
// the poster emission contract. The optional join identities
// (storage/public/tracker) pass through verbatim and are never
// derived from — or gated on — the trace fields.
func sanitizeDispatchTrace(traceparent, tracestate string) (string, string) {
	if !spanruntime.ValidTraceparent(traceparent) {
		traceparent = ""
	}
	if !spanruntime.ValidTracestate(tracestate) {
		tracestate = ""
	}
	return traceparent, tracestate
}

// validateQueuedWork checks the minimum field set required for Run.
// Returns nil when the work is dispatchable.
func validateQueuedWork(qw QueuedWork) error {
	switch {
	case qw.SessionID == "":
		return errors.New("SessionID is required")
	case qw.IssueIdentifier == "" && qw.PromptContext == "" && qw.Body == "":
		return errors.New("issue context required (PromptContext, Body, or IssueIdentifier)")
	case qw.PlatformURL == "":
		return errors.New("PlatformURL is required (for heartbeat refresh)")
	case qw.WorkerID == "":
		return errors.New("WorkerID is required")
	}
	if qw.TerminalWorkareaLease != nil {
		if _, err := qw.TerminalWorkareaLease.Policy(); err != nil {
			return fmt.Errorf("terminalWorkareaLease: %w", err)
		}
	}
	return nil
}

// shouldTeardown decides whether the worktree should be removed after
// Run returns. PreserveAlways short-circuits to keep the worktree;
// otherwise successful runs are torn down and failed runs respect
// preserveOnFail.
func shouldTeardown(res *Result, preserveOnFail, preserveAlways bool) bool {
	if preserveAlways {
		return false
	}
	if res == nil || res.Status == "completed" {
		return true
	}
	if preserveOnFail {
		return false
	}
	return true
}

// sessionSpecEnv composes Spec.Env for the selected harness. A harness whose
// manifest declares InheritsProcessEnv starts its program with this process's
// environment itself, so it receives only the runner's own session layer
// (filtered exactly as the composed form filters it) and no copy of the host
// environment: a home or configuration location would otherwise ride
// Spec.Env and point its program at another sign-in. Every other harness
// receives the historical composition of host and session layers.
func sessionSpecEnv(c *env.Composer, provider agent.Provider, session map[string]string) map[string]string {
	base := hostEnv()
	if hp, ok := provider.(agent.HarnessProvider); ok && hp.Manifest().InheritsProcessEnv {
		base = nil
	}
	return envToMap(c.Compose(base, agent.Spec{Env: session}))
}

// hostEnv returns os.Environ() parsed into a key→value map. Used by
// runLoop to seed the env composer with the daemon's host env.
func hostEnv() map[string]string {
	out := make(map[string]string, 64)
	for _, kv := range os.Environ() {
		for i := 0; i < len(kv); i++ {
			if kv[i] == '=' {
				out[kv[:i]] = kv[i+1:]
				break
			}
		}
	}
	return out
}
