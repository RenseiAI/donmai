// Package afclient daemon_client.go — thin HTTP client for the local daemon's
// status/control API. The daemon listens on HTTP at 127.0.0.1:<port> from
// ~/.donmai/daemon.yaml. All paths are relative to that base URL.
package afclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/stagewire"
)

// DaemonConfig holds the minimal daemon connection config read from
// ~/.donmai/daemon.yaml (or overridden by env/flag).
type DaemonConfig struct {
	// Port is the HTTP port the daemon is listening on (default 7734).
	Port int `json:"port" yaml:"port"`
	// Host is the bind address (default "127.0.0.1").
	Host string `json:"host" yaml:"host"`
	// ControlToken is the per-install bearer credential for mutating
	// control-API requests. It is attached as
	// `Authorization: Bearer <token>` on non-GET requests only; GET
	// routes stay credential-free. Empty preserves the legacy
	// unauthenticated mode (tests, daemons that predate the token).
	ControlToken string `json:"-" yaml:"-"`
}

// DefaultDaemonConfig returns a DaemonConfig with sane defaults.
func DefaultDaemonConfig() DaemonConfig {
	return DaemonConfig{
		Host: "127.0.0.1",
		Port: 7734,
	}
}

// ExitCodeNeedsSetup is the process exit status the service entry point
// uses for the fresh-host setup refusal (no harness or repository
// profile yet). The systemd unit names it in RestartPreventExitStatus so
// the unit waits for `host setup` instead of restarting every RestartSec.
const ExitCodeNeedsSetup = 4

// BaseURL returns the base URL for the daemon API derived from cfg.
func (c DaemonConfig) BaseURL() string {
	host := c.Host
	if host == "" {
		host = "127.0.0.1"
	}
	port := c.Port
	if port == 0 {
		port = 7734
	}
	// JoinHostPort brackets an IPv6 literal; trimming first keeps an
	// already-bracketed host ("[::1]") working, so `--host ::1` and
	// `--host '[::1]'` both reach http://[::1]:<port>.
	return "http://" + net.JoinHostPort(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"), strconv.Itoa(port))
}

// ── Daemon API request/response types ────────────────────────────────────────

// DaemonStatusResponse is the response from GET /api/daemon/status.
type DaemonStatusResponse struct {
	MaxConcurrentScans int  `json:"maxConcurrentScans,omitempty"`
	RunningScans       *int `json:"runningScans,omitempty"`
	WaitingScans       *int `json:"waitingScans,omitempty"`
	// ProjectAdmissionVersion is 2 when project IDs are explicit and an empty
	// set means serve no projects.
	ProjectAdmissionVersion int `json:"projectAdmissionVersion,omitempty"`
	// Status is the lifecycle state of the daemon.
	Status DaemonStatus `json:"status"`
	// Version is the rensei-daemon binary version.
	Version string `json:"version"`
	// MachineID is the configured machine identifier.
	MachineID string `json:"machineId"`
	// PID is the daemon process ID.
	PID int `json:"pid"`
	// UptimeSeconds is how long the daemon has been running.
	UptimeSeconds int64 `json:"uptimeSeconds"`
	// ActiveSessions is the count of sessions currently running.
	ActiveSessions int `json:"activeSessions"`
	// MaxSessions is the declared capacity ceiling.
	MaxSessions int `json:"maxSessions"`
	// ProjectsAllowed is the number of projects in the allowlist.
	ProjectsAllowed int `json:"projectsAllowed"`
	// EnabledProjectIDs is the desired project-admission set from config.
	EnabledProjectIDs []string `json:"enabledProjectIds,omitempty"`
	// AppliedProjectIDs is the project set currently applied by the runtime.
	AppliedProjectIDs []string `json:"appliedProjectIds,omitempty"`
	// ProjectAdmissionMode is the machine owner's standing consent mode:
	// "enumerated" (only EnabledProjectIDs run here) or "all-routed" (any
	// project the orchestrator routes here runs). Empty reads as "enumerated".
	ProjectAdmissionMode string `json:"projectAdmissionMode,omitempty"`

	// Projects carries desired/applied/connection/repository state per project.
	Projects []DaemonProjectStatus `json:"projects,omitempty"`
	// SessionShim is the secret-free local ownership/adoption diagnostic. It is
	// always present, including mode=disabled, so status and doctor never require
	// callers to infer whether omission means unsupported or empty.
	SessionShim DaemonSessionShimStatus `json:"sessionShim"`
	// ProcessPriority is the daemon's self-observed process-priority mode. It
	// is nil when the daemon does not report it: a daemon older than this
	// field, or an OS where the mode cannot be observed.
	ProcessPriority *DaemonProcessPriorityStatus `json:"processPriority,omitempty"`
	// SeatBudget is the per-seat resource budget this host applies: the
	// posture each seat runs under (enforced | best-effort | none) with
	// the values. Nil against a daemon older than this field.
	SeatBudget *SeatBudgetStatus `json:"seatBudget,omitempty"`
	// Confinement is the host's OS-confinement posture: which backend the
	// seat boundary uses, whether its self-test proves the full boundary,
	// and why not when it proves a partial one. Nil against a daemon
	// older than this field.
	Confinement *ConfinementStatus `json:"confinement,omitempty"`
	// DrainMode is the active drain sub-mode when Status is draining
	// ("all" or "direct_owned"). Omitted when not draining or against an
	// older daemon.
	DrainMode DrainMode `json:"drainMode,omitempty"`
	// AutoUpdateDeferral reports a scheduled update deferred by active direct-owned sessions.
	AutoUpdateDeferral *DaemonAutoUpdateDeferral `json:"autoUpdateDeferral,omitempty"`
	// Timestamp is the RFC3339 time of this snapshot.
	Timestamp string `json:"timestamp"`
}

// Session ownership values reported on SessionHandle / DaemonSessionHandle.
const (
	// SessionOwnershipShim means the session is supervised by a per-session shim
	// and survives planned daemon restarts.
	SessionOwnershipShim = "shim"
	// SessionOwnershipDirect means the session is a direct child of the daemon
	// process and blocks planned daemon restarts while running.
	SessionOwnershipDirect = "direct"

	// SessionStatePreparingWorkspace is the daemon session state projected
	// while a launching worker is cloning, fetching, adding a worktree, or
	// running workspace setup commands before starting its harness.
	SessionStatePreparingWorkspace = "preparing_workspace"

	// SessionStatusReasonPreparingWorkspace is the operator-facing status
	// reason paired with SessionStatePreparingWorkspace.
	SessionStatusReasonPreparingWorkspace = "preparing workspace"
)

// Closed set of directOwnershipReason values recorded at launch selection time.
const (
	// DirectOwnershipReasonOwnershipDisabled means session-shim ownership was
	// disabled in daemon configuration when the session launched.
	DirectOwnershipReasonOwnershipDisabled = "ownership_disabled"
	// DirectOwnershipReasonCompositionPending means the session-shim composition
	// was not yet live when the session launched.
	DirectOwnershipReasonCompositionPending = "composition_pending"
	// DirectOwnershipReasonModeNotEligible means the session run mode was not
	// eligible for session-shim ownership on this host at launch.
	DirectOwnershipReasonModeNotEligible = "mode_not_eligible"
	// DirectOwnershipReasonKillScopeUnavailable means headless session-shim
	// ownership was enabled in daemon configuration, but this host had no
	// usable kill scope (e.g. no systemd transient-scope backend or an
	// unsupported OS) so the seat fell back to the direct path.
	DirectOwnershipReasonKillScopeUnavailable = "kill_scope_unavailable"
	// DirectOwnershipReasonLegacyLauncherDeclined means a legacy combined-decision
	// shim launcher returned (nil, nil) and fell back to the direct path.
	DirectOwnershipReasonLegacyLauncherDeclined = "legacy_launcher_declined"
)

// MaxBlockingSessions is the maximum number of blocking sessions included in a
// direct_owned_sessions preflight refusal or auto-update deferral.
const MaxBlockingSessions = 50

// DaemonBlockingSession identifies one direct-owned session blocking a planned
// restart or scheduled update. Secret-free: carries only session identity, run
// mode, and the direct-ownership reason recorded at launch.
type DaemonBlockingSession struct {
	SessionID             string `json:"sessionId"`
	Mode                  string `json:"mode"`
	DirectOwnershipReason string `json:"directOwnershipReason,omitempty"`
}

// DrainMode selects which launches a drain request blocks.
type DrainMode string

const (
	// DrainModeAll closes all new session admission (default when omitted).
	DrainModeAll DrainMode = "all"
	// DrainModeDirectOwned blocks only launches that would take the direct-owned
	// path while continuing to admit shim-selected launches. Never terminates.
	DrainModeDirectOwned DrainMode = "direct_owned"
)

// DaemonAutoUpdateDeferral describes why the latest scheduled update was deferred.
type DaemonAutoUpdateDeferral struct {
	Cause               string                  `json:"cause"`
	DirectOwnedSessions int                     `json:"directOwnedSessions"`
	Since               string                  `json:"since,omitempty"`
	BlockingSessions    []DaemonBlockingSession `json:"blockingSessions,omitempty"`
}

// ConfinementStatus is the additive OS-confinement posture for status and
// doctor readers. Secret-free: it names the backend and the missing layer,
// never paths, digests or probe values.
type ConfinementStatus struct {
	// Backend names the seat boundary backend (for example the Linux
	// mount-namespace backend). Empty where no backend exists for this
	// host.
	Backend string `json:"backend,omitempty"`
	// Attested reports whether the last self-test proves the full
	// boundary on this host.
	Attested bool `json:"attested"`
	// Degraded names the unenforced layer when the self-test proves a
	// partial boundary only (the scope layer on a kernel below the
	// floor). Empty when the boundary is whole.
	Degraded string `json:"degraded,omitempty"`
	// Detail is the operator line: the kernel floor for a full boundary
	// and what stays reachable below it.
	Detail string `json:"detail,omitempty"`
}

// SeatBudgetStatus is the additive per-seat resource budget report: the
// posture seats run under plus the values. Secret-free; safe for status
// and doctor readers.
type SeatBudgetStatus struct {
	// Mode is enforced | best-effort | none.
	Mode string `json:"mode"`
	// CPUs is the whole-core seat share.
	CPUs int `json:"cpus,omitempty"`
	// MemoryMB is the seat memory ceiling in mebibytes. Zero means no cap.
	MemoryMB int `json:"memoryMb,omitempty"`
	// Detail is a short human line: which placement enforces the budget
	// on Linux, which knobs carry it on macOS.
	Detail string `json:"detail,omitempty"`
	// QoS is the opt-in per-seat scheduling class seats spawn under:
	// default, utility or background. Empty against a daemon older than
	// this field.
	QoS string `json:"qos,omitempty"`
}

// DaemonProcessPriorityStatus is the daemon's self-observed process-priority
// state. It is additive and secret-free so status/doctor readers can show
// which priority the running daemon has, and whether that matches what was
// installed.
type DaemonProcessPriorityStatus struct {
	// Mode is the effective mode, derived from what the running process
	// observably has rather than from what was configured: "default",
	// "interactive", "background", or "unknown" when the observation failed (see
	// Warning). On Linux default and interactive are the same priority; the
	// daemon reports the configured one of the two, or "default".
	Mode string `json:"mode"`
	// ConfiguredMode is the mode saved by the last explicit install. Empty when
	// none was saved.
	ConfiguredMode string `json:"configuredMode,omitempty"`
	// Evidence is the raw observation behind Mode, for example "ps PRI=4 (12 of
	// 12 threads)" on macOS or "SCHED_IDLE, nice 19" on Linux.
	Evidence string `json:"evidence,omitempty"`
	// Warning is a bounded note: the observation failed, or ConfiguredMode and
	// Mode disagree (for example the service was reinstalled but not restarted).
	Warning string `json:"warning,omitempty"`
}

// DaemonSessionShimOwnershipMode is the configured controller/ownership mode.
type DaemonSessionShimOwnershipMode string

const (
	// DaemonSessionShimDisabled means neither adoption nor new shim ownership is enabled.
	DaemonSessionShimDisabled DaemonSessionShimOwnershipMode = "disabled"
	// DaemonSessionShimAdoptionOnly means startup adoption is enabled but new sessions stay direct-owned.
	DaemonSessionShimAdoptionOnly DaemonSessionShimOwnershipMode = "adoption_only"
	// DaemonSessionShimOwnershipOnly means new shim ownership is enabled without startup adoption.
	DaemonSessionShimOwnershipOnly DaemonSessionShimOwnershipMode = "ownership_only"
	// DaemonSessionShimAdoptionAndOwnership means both migration stages are enabled.
	DaemonSessionShimAdoptionAndOwnership DaemonSessionShimOwnershipMode = "adoption_and_ownership"
)

// DaemonSessionShimAdoptedCorrelation is one live controller correlation. It
// carries only bounded process/fencing diagnostics sourced from authenticated
// shim Hello and daemon durability state; no path, credential, output, host id,
// token, or opaque composing receipt belongs here. The non-secret process-scoped
// controller id is included as immutable correlation evidence.
type DaemonSessionShimAdoptedCorrelation struct {
	OrgID                  string `json:"orgId"`
	SessionID              string `json:"sessionId"`
	ShimID                 string `json:"shimId"`
	ProcessEpoch           uint64 `json:"processEpoch,omitempty"`
	ControllerGeneration   uint64 `json:"controllerGeneration,omitempty"`
	LastForwardedSeq       uint64 `json:"lastForwardedSeq"`
	HarnessPID             int    `json:"harnessPid,omitempty"`
	HarnessStartedAt       int64  `json:"harnessStartedAt,omitempty"`
	ProtocolMin            uint32 `json:"protocolMin,omitempty"`
	ProtocolMax            uint32 `json:"protocolMax,omitempty"`
	Phase                  string `json:"phase,omitempty"`
	Source                 string `json:"source"`
	ConsumesCapacity       bool   `json:"consumesCapacity"`
	ControllerID           string `json:"controllerId,omitempty"`
	ProtocolVersion        uint32 `json:"protocolVersion,omitempty"`
	AuthoritativeSnapshot  bool   `json:"authoritativeSnapshot"`
	CarrierIncompatibility string `json:"carrierIncompatibility,omitempty"`
	// CarrierBound reports whether the daemon currently believes this
	// lineage's carrier binding holds. It is true from adoption and false
	// between a carrier-fault controller loss and the re-adoption or rebind
	// that restores it.
	CarrierBound bool `json:"carrierBound"`
	// LastCarrierLossAt is the Unix-nanosecond instant the binding was last
	// LOST, or zero if it never has been. It is stamped on that transition
	// alone: a field written by both transitions answers "how long has this
	// lineage been unbound" with the moment it was last bound.
	LastCarrierLossAt int64 `json:"lastCarrierLossAt,omitempty"`
	// KeepaliveExtensions is how many orphan-clock extensions the current
	// re-adoption window has had honoured, and LastOrphanDeadline is the
	// Unix-nanosecond instant the last honoured one re-armed to. Zero
	// extensions while a lineage-live window is running is what a shim binary
	// that predates the keepalive contract looks like from outside the daemon.
	KeepaliveExtensions int   `json:"keepaliveExtensions,omitempty"`
	LastOrphanDeadline  int64 `json:"lastOrphanDeadline,omitempty"`
	// StreamBackPressure is "degraded" while this carrier's consumer has been
	// at the in-flight budget without progress for at least one whole stall
	// deadline, and empty otherwise. It is the operator-visible form of "this
	// session is alive but nothing is draining it" — a state that used to be
	// invisible right up to the moment the carrier was dropped over it.
	StreamBackPressure string `json:"streamBackPressure,omitempty"`
	// StreamStalledSince is the Unix-nanosecond instant the current degradation
	// began, and StreamQueuedBytes/StreamBudgetBytes are how much undelivered
	// stream is held against how much may be.
	StreamStalledSince int64 `json:"streamStalledSince,omitempty"`
	StreamQueuedBytes  int   `json:"streamQueuedBytes,omitempty"`
	StreamBudgetBytes  int   `json:"streamBudgetBytes,omitempty"`
}

// DaemonSessionShimStatus is shared byte-for-byte by status and doctor.
type DaemonSessionShimStatus struct {
	OwnershipMode    DaemonSessionShimOwnershipMode `json:"ownershipMode"`
	AdoptionComplete bool                           `json:"adoptionComplete"`
	// CarrierActivationComplete reports remote exact-set receipt/cursor
	// resolution. Hosted local control authority is released later, per scope,
	// after the exact adoption-revision heartbeat acknowledgement.
	CarrierActivationComplete bool                                  `json:"carrierActivationComplete,omitempty"`
	AdoptionCompletedAt       string                                `json:"adoptionCompletedAt,omitempty"`
	OccupiedSlots             int                                   `json:"occupiedSlots"`
	Adopted                   []DaemonSessionShimAdoptedCorrelation `json:"adopted,omitempty"`
	Quarantined               []sessionshim.QuarantinedSession      `json:"quarantined,omitempty"`
	ControllerID              string                                `json:"controllerId,omitempty"`
	// Reconverging lists the scopes whose durable projection has not converged
	// with the control plane's committed revision yet. Empty is the normal
	// state. A host that is serving correctly but not converging looks healthy
	// in every other field here, which is exactly how one stayed unnoticed.
	Reconverging []DaemonSessionShimReconvergence `json:"reconverging,omitempty"`
	// DurabilityRefusal is why this host's durable sessions are off, when they
	// are off because a boot adoption batch was refused. Nil in every other
	// case, including a host that simply does not compose durable sessions.
	//
	// It exists because `ownershipMode: disabled` is a boolean and an operator
	// looking at a host that lost the feature needs the reason without going
	// to the process log — which is on the host whose durable sessions are
	// already gone.
	DurabilityRefusal *DaemonSessionShimDurabilityRefusal `json:"durabilityRefusal,omitempty"`
	// SetupFailure is the last error of a session setup that failed for every
	// session. It stays while the setup is tried again and is empty once one
	// succeeded.
	SetupFailure string `json:"setupFailure,omitempty"`
	// Ended lists the sessions this host ended while they waited to be
	// reconnected, newest first, each with the reason.
	Ended []DaemonSessionShimEnded `json:"ended,omitempty"`
}

// DaemonSessionShimEnded is one session a host ended while it waited to be
// reconnected.
type DaemonSessionShimEnded struct {
	OrgID     string `json:"orgId"`
	SessionID string `json:"sessionId"`
	// Reason is a sentence for the person whose session it was.
	Reason  string `json:"reason"`
	EndedAt string `json:"endedAt"`
}

// DaemonSessionShimDurabilityRefusal is the retained, non-secret reason a boot
// adoption batch was refused and durable sessions were stood down.
type DaemonSessionShimDurabilityRefusal struct {
	// Scope is the organization whose batch was refused.
	Scope string `json:"scope"`
	// Lineages are the lifecycle identities the refusal named, rendered
	// org/session. Empty when the refusal named none.
	Lineages []string `json:"lineages,omitempty"`
	// Reason is the refusal's own bounded text.
	Reason string `json:"reason,omitempty"`
	// RefusedAt is when this daemon recorded it, RFC 3339.
	RefusedAt string `json:"refusedAt,omitempty"`
}

// DaemonSessionShimReconvergence is one scope's live re-convergence condition.
type DaemonSessionShimReconvergence struct {
	Scope string `json:"scope"`
	// Cause is the classified trigger that armed the current attempt.
	Cause string `json:"cause,omitempty"`
	// Rearms counts complete bounded passes spent without converging. A value
	// that keeps growing is the operator-visible form of "this host cannot
	// agree with the control plane on its own".
	Rearms int `json:"rearms"`
	// AdvancedTo is the revision the control plane last reported holding, when
	// it reported one.
	AdvancedTo string `json:"advancedTo,omitempty"`
}

// DaemonProjectStatus is one truthful host-project status row.
type DaemonProjectStatus struct {
	ProjectID           string   `json:"projectId"`
	Desired             string   `json:"desired"`
	Applied             string   `json:"applied"`
	Connection          string   `json:"connection"`
	RepositoryCount     int      `json:"repositoryCount"`
	PrimaryRepositoryID string   `json:"primaryRepositoryId,omitempty"`
	Warnings            []string `json:"warnings,omitempty"`
}

// DaemonStatsResponse is the response from GET /api/daemon/stats.
type DaemonStatsResponse struct {
	ProjectAdmissionVersion int `json:"projectAdmissionVersion,omitempty"`
	// Capacity is the machine capacity envelope.
	Capacity MachineCapacity `json:"capacity"`
	// ActiveSessions is the count of currently running sessions.
	ActiveSessions int `json:"activeSessions"`
	// QueueDepth is the number of tasks waiting for a session slot.
	QueueDepth int `json:"queueDepth"`
	// Pool is the workarea pool snapshot (populated with --pool).
	Pool *WorkareaPoolStats `json:"pool,omitempty"`
	// ByMachine is the per-machine breakdown (populated with --by-machine).
	ByMachine []MachineStats `json:"byMachine,omitempty"`
	// RepoKeeper is the secret-free repository-keeper snapshot (mirror count,
	// last fetch, revoked count, bytes). Nil when the keeper is disabled.
	RepoKeeper *RepoKeeperStats `json:"repoKeeper,omitempty"`
	// Timestamp is the RFC3339 time of this snapshot.
	Timestamp string `json:"timestamp"`

	// WorkerID is the platform-assigned worker id (or stub fallback). Empty
	// if registration has not yet completed.
	WorkerID string `json:"workerId,omitempty"`
	// Registration carries the human-readable registration status and the
	// timestamp of the most recent successful heartbeat.
	Registration *DaemonRegistrationStats `json:"registration,omitempty"`
	// AllowedProjects is the list of repositories in the daemon's allowlist
	// (from daemon.yaml). May be empty when no projects have been
	// configured.
	AllowedProjects []string `json:"allowedProjects,omitempty"`
	// EnabledProjectIDs is the desired project-admission set from config.
	EnabledProjectIDs []string `json:"enabledProjectIds,omitempty"`
	// AppliedProjectIDs is the project set currently applied by the runtime.
	AppliedProjectIDs []string `json:"appliedProjectIds,omitempty"`
	// ProjectAdmissionMode is the machine owner's standing consent mode:
	// "enumerated" (only EnabledProjectIDs run here) or "all-routed" (any
	// project the orchestrator routes here runs). Empty reads as "enumerated".
	ProjectAdmissionMode string `json:"projectAdmissionMode,omitempty"`
}

// DaemonRegistrationStats summarises the daemon's connection to the platform
// for `daemon stats` consumers.
type DaemonRegistrationStats struct {
	// Status is the registration status reported in the most recent
	// heartbeat: idle / busy / draining / stub / unregistered.
	Status string `json:"status,omitempty"`
	// LastHeartbeatAt is the RFC3339 timestamp of the last heartbeat
	// payload composed by the daemon. Empty when no heartbeat has run.
	LastHeartbeatAt string `json:"lastHeartbeatAt,omitempty"`
	// HeartbeatRunning reports whether the heartbeat goroutine is active.
	HeartbeatRunning bool `json:"heartbeatRunning,omitempty"`
	// PollRunning reports whether the poll goroutine is active.
	PollRunning bool `json:"pollRunning,omitempty"`
}

// DaemonActionResponse is the response from action endpoints (pause, resume,
// drain, stop, update).
type DaemonActionResponse struct {
	// OK is true when the action was accepted.
	OK bool `json:"ok"`
	// Message is a human-readable description of the outcome.
	Message string `json:"message"`
}

// DaemonRestartPreflightProtocol is the closed localhost permission wire for a
// planned service-manager restart.
const DaemonRestartPreflightProtocol = "session-shim-restart-preflight-v1"

// DaemonRestartPreflightState is the closed permission result registry.
type DaemonRestartPreflightState string

const (
	// DaemonRestartPrepared means every non-empty authority scope durably
	// acknowledged the daemon's one immutable restart snapshot.
	DaemonRestartPrepared DaemonRestartPreflightState = "prepared"
	// DaemonRestartNotRequired means the atomically drained daemon proved the
	// frozen snapshot has no session-shim correlations to fence.
	DaemonRestartNotRequired DaemonRestartPreflightState = "not_required"
)

// DaemonRestartPreflightResponse is the only 2xx permission shape accepted by
// planned-restart callers. PreparationID is server-owned and opaque; callers
// never provide a fence id or inspect per-scope receipts.
type DaemonRestartPreflightResponse struct {
	Protocol      string                      `json:"protocol"`
	State         DaemonRestartPreflightState `json:"state"`
	PreparationID string                      `json:"preparationId"`
	ScopeCount    int                         `json:"scopeCount"`
}

// DaemonRestartPreflightRefusalCode is the closed typed 409 refusal code.
const DaemonRestartPreflightRefusalCode = "restart_preflight_refused"

// DaemonRestartPreflightRefusal is the daemon's typed non-permission body.
type DaemonRestartPreflightRefusal struct {
	Error string `json:"error"`
	Code  string `json:"code"`
	// Cause is the closed refusal-cause token (see the DaemonRestartCause*
	// registry). It discriminates WHICH preflight stage refused while Code stays
	// the single closed top-level discriminator. Older daemons omit it.
	Cause string `json:"cause,omitempty"`
	// DirectOwnedSessions is the total number of direct-owned sessions blocking
	// the restart when Cause is direct_owned_sessions.
	DirectOwnedSessions int `json:"directOwnedSessions,omitempty"`
	// BlockingSessions lists up to MaxBlockingSessions direct-owned sessions
	// blocking the restart, sorted by sessionId.
	BlockingSessions []DaemonBlockingSession `json:"blockingSessions,omitempty"`
}

// The closed refusal-cause token registry for
// DaemonRestartPreflightRefusal.Cause. Every token names the exact preflight
// stage that refused; the daemon never sends an open string — a stage without
// an assigned token reports DaemonRestartPreflightRefusalCode itself as the
// cause.
const (
	// DaemonRestartCauseFenceRefused: the restart fence acknowledgement was
	// refused — the per-scope durable-fence acknowledgement or the acceptance
	// fence-acknowledgement seam.
	DaemonRestartCauseFenceRefused                                     = "restart_fence_refused"
	DaemonRestartCauseAcquireLifecycle                                 = "acquire_lifecycle"
	DaemonRestartCauseSettleSessionAdmissions                          = "settle_session_admissions"
	DaemonRestartCauseDirectOwnedSessions                              = "direct_owned_sessions"
	DaemonRestartCauseRevalidateCachedPreparedAuthorization            = "revalidate_cached_prepared_authorization"
	DaemonRestartCauseRevalidateCachedNotRequiredAuthorization         = "revalidate_cached_not_required_authorization"
	DaemonRestartCausePersistLocalPreparation                          = "persist_local_preparation"
	DaemonRestartCausePersistNotRequiredPreparation                    = "persist_not_required_preparation"
	DaemonRestartCauseValidateNotRequiredAuthorizationAfterPersistence = "validate_not_required_authorization_after_persistence"
	DaemonRestartCausePersistPreparedAuthorization                     = "persist_prepared_authorization"
	DaemonRestartCauseValidatePreparedAuthorizationAfterPersistence    = "validate_prepared_authorization_after_persistence"
	DaemonRestartCauseRegistryCoverage                                 = "registry_coverage"
	DaemonRestartCauseMintPreparationIdentity                          = "mint_preparation_identity"
	// DaemonRestartCauseDaemonStopping: a stop has begun, which is final. The
	// refusal comes at once, not when the stop has ended.
	DaemonRestartCauseDaemonStopping = "daemon_stopping"
)

// DaemonRestartPreflightRefusalError preserves the typed refusal for callers
// while remaining compatible with errors.Is checks for ErrConflict.
type DaemonRestartPreflightRefusalError struct {
	Code                string
	Cause               string
	Message             string
	DirectOwnedSessions int
	BlockingSessions    []DaemonBlockingSession
}

func (e *DaemonRestartPreflightRefusalError) Error() string {
	base := ErrRestartPreflightRefused.Error()
	if e == nil {
		return base
	}
	// The cause is printed exactly once, and the server's fixed message — which
	// is the same string as the prefix — is never appended to itself: the
	// doubled "refused: ... refused" form is what made the CLI output
	// undiagnosable.
	if e.Cause != "" {
		return base + " (" + e.Cause + ")"
	}
	if e.Message != "" && e.Message != base {
		return base + ": " + e.Message
	}
	return base
}

func (e *DaemonRestartPreflightRefusalError) Unwrap() []error {
	return []error{ErrRestartPreflightRefused, ErrConflict}
}

// DaemonDrainRequest is the optional body for POST /api/daemon/drain.
type DaemonDrainRequest struct {
	// TimeoutSeconds is an explicit terminate-after deadline: when > 0, the
	// sessions still running once it elapses are stopped. 0 (or omitted)
	// means no deadline: the daemon waits for sessions to finish on their own
	// and never terminates them. Rejected with 400 when Mode is "direct_owned".
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
	// Mode selects which launches are blocked while draining: "" or "all"
	// closes all admission; "direct_owned" blocks only direct-path launches
	// while keeping shim-selected launches open and never terminates sessions.
	Mode DrainMode `json:"mode,omitempty"`
}

// DaemonSessionHandle is the client-side mirror of the daemon's
// SessionHandle wire shape returned by GET /api/daemon/sessions. It is
// duplicated here (rather than importing the daemon package, which would
// create a dependency cycle) so client consumers — e.g. the host-watch
// fleet dashboard — can decode the list endpoint with no platform call.
//
// The WorktreePath / ProjectName / Repository enrichment fields let a
// local reader locate each session's on-disk worktree (and thus its
// `.agent/events.jsonl` + `.agent/state.json`) without a per-session
// GET /api/daemon/sessions/<id> round-trip. They are omitempty and may be
// absent against a pre-enrichment daemon — the reader then falls back to a
// per-session detail call. See
// ADR-2026-06-13-daemon-sessionhandle-enrichment.
type DaemonSessionHandle struct {
	// AgentCardID and AgentCardName identify the explicitly dispatched agent
	// composition. Display annotations only; never inferred from work type,
	// model profile, harness, or provider. Empty means not reported.
	AgentCardID   string `json:"agentCardId,omitempty"`
	AgentCardName string `json:"agentCardName,omitempty"`

	// SessionID is the platform session UUID.
	SessionID string `json:"sessionId"`
	// PID is the spawned worker process id.
	PID int `json:"pid"`
	// AcceptedAt is the RFC3339 time the session was admitted.
	AcceptedAt string `json:"acceptedAt"`
	// State is the session lifecycle state (starting/running/...).
	State string `json:"state"`
	// WorktreePath is the absolute on-disk worktree path for the session
	// (<parent>/<sessionID>). Empty when the daemon cannot resolve it.
	WorktreePath string `json:"worktreePath,omitempty"`
	// WorkareaRoot is the additive session-owned lifecycle root. It may be
	// absent against an older daemon and equals WorktreePath for retained flat
	// workareas.
	WorkareaRoot string `json:"workareaRoot,omitempty"`
	// ProjectName is the allowlist-resolved project identifier.
	ProjectName string `json:"projectName,omitempty"`
	// Repository is the git URL (or owner/name slug) the session runs on.
	Repository string `json:"repository,omitempty"`

	// Harness is the resolved loop-driver identity (e.g. "claude-code").
	// Display-only; absent against an older daemon (renders as unknown).
	Harness string `json:"harness,omitempty"`

	// Model is the resolved model id (e.g. "claude-sonnet-4-5").
	// Display-only; absent against an older daemon (renders as unknown).
	Model string `json:"model,omitempty"`

	// ModelProvider is the model-serving vendor identity, a separate axis
	// from Harness (the loop driver). Display-only; absent against an
	// older daemon (renders as unknown).
	ModelProvider    string `json:"modelProvider,omitempty"`
	ModelAuthor      string `json:"modelAuthor,omitempty"`
	EndpointOperator string `json:"endpointOperator,omitempty"`
	Protocol         string `json:"protocol,omitempty"`

	// WorkType is the workflow discriminant ("development", "qa", ...).
	// Display-only; absent against an older daemon (renders as unknown).
	WorkType string `json:"workType,omitempty"`

	// Stage and Card are the 1.0 wire's stage (key, name, roles) and
	// dispatched card (id, handle, contract). Display-only; absent for
	// legacy work items and against an older daemon.
	Stage *stagewire.Stage `json:"stage,omitempty"`
	Card  *stagewire.Card  `json:"card,omitempty"`

	// IssueIdentifier is the work item's human-readable identifier, known
	// from admission. Display-only; absent against an older daemon.
	IssueIdentifier string `json:"issueIdentifier,omitempty"`

	// SeatBudget is the per-seat budget this session runs under: the
	// posture (enforced | best-effort | none) with the values. Nil when
	// budgeting is off on this host, or against an older daemon.
	SeatBudget *SeatBudgetStatus `json:"seatBudget,omitempty"`

	// Ownership reports how this session is supervised on this host ("shim" or
	// "direct"). Omitted only by older daemons or legacy embedders that cannot
	// report ownership.
	Ownership string `json:"ownership,omitempty"`

	// DirectOwnershipReason is the closed reason a direct-owned session took
	// the direct path at launch. Empty for shim-owned sessions.
	DirectOwnershipReason string `json:"directOwnershipReason,omitempty"`

	// StatusReason is an optional human-readable reason qualifying State
	// (for example "preparing workspace" while cloning or running setup).
	// Absent against older daemons.
	StatusReason string `json:"statusReason,omitempty"`

	// WorkspacePrep carries bounded live workspace-preparation progress while
	// State is SessionStatePreparingWorkspace. Nil otherwise or against older
	// daemons.
	WorkspacePrep *DaemonSessionWorkspacePrepStatus `json:"workspacePrep,omitempty"`
}

// DaemonSessionWorkspacePrepStatus carries bounded live workspace-preparation
// progress projected on a launching session handle.
type DaemonSessionWorkspacePrepStatus struct {
	Phase          string `json:"phase,omitempty"`
	Detail         string `json:"detail,omitempty"`
	ProgressSeq    uint64 `json:"progressSeq,omitempty"`
	BytesObserved  uint64 `json:"bytesObserved,omitempty"`
	StartedAt      string `json:"startedAt,omitempty"`
	LastProgressAt string `json:"lastProgressAt,omitempty"`
}

// ── DaemonClient ─────────────────────────────────────────────────────────────

// DaemonClient is an HTTP client for the local daemon's control API.
// Construct with NewDaemonClient. All methods are safe for concurrent use.
type DaemonClient struct {
	baseURL      string
	httpClient   *http.Client
	controlToken string
}

// NewDaemonClient constructs a DaemonClient pointing at the daemon derived
// from cfg. The HTTP timeout is set to 10 seconds.
func NewDaemonClient(cfg DaemonConfig) *DaemonClient {
	return &DaemonClient{
		baseURL:      cfg.BaseURL(),
		httpClient:   &http.Client{Timeout: 10 * time.Second},
		controlToken: strings.TrimSpace(cfg.ControlToken),
	}
}

// NewDaemonClientWithHTTPClient additively accepts caller-owned local control
// authentication/transport policy. Nil preserves the ordinary constructor.
func NewDaemonClientWithHTTPClient(cfg DaemonConfig, client *http.Client) *DaemonClient {
	if client == nil {
		return NewDaemonClient(cfg)
	}
	return &DaemonClient{baseURL: cfg.BaseURL(), httpClient: client, controlToken: strings.TrimSpace(cfg.ControlToken)}
}

// NewDaemonClientFromURL constructs a DaemonClient pointing at an arbitrary
// base URL. Primarily used in tests with httptest.Server.
func NewDaemonClientFromURL(baseURL string) *DaemonClient {
	return &DaemonClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}
}

// SetControlToken overrides the bearer credential attached to mutating
// (non-GET) requests. Empty clears it.
func (c *DaemonClient) SetControlToken(token string) {
	c.controlToken = strings.TrimSpace(token)
}

func (c *DaemonClient) get(path string, target any) error {
	resp, err := c.httpClient.Get(c.baseURL + path)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := daemonStatusToError(resp, path); err != nil {
		return err
	}
	return json.NewDecoder(resp.Body).Decode(target)
}

func (c *DaemonClient) post(path string, body any, target any) error {
	return c.postContext(context.Background(), c.httpClient, path, body, target)
}

func (c *DaemonClient) postContext(ctx context.Context, httpClient *http.Client, path string, body any, target any) error {
	var reqBody bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&reqBody).Encode(body); err != nil {
			return fmt.Errorf("encode body: %w", err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, &reqBody)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.controlToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.controlToken)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := daemonStatusToError(resp, path); err != nil {
		return err
	}
	if target != nil {
		return json.NewDecoder(resp.Body).Decode(target)
	}
	return nil
}

// daemonStatusToError maps a non-2xx daemon response to the shared
// sentinel errors (statusToError) and, when the daemon supplied a JSON
// `{"error": "..."}` body, appends that detail so callers can show the
// daemon's actual reason (e.g. the kit trust gate's remediation steps)
// instead of a bare "unauthorized". errors.Is against the sentinels
// keeps working — the detail is appended via %w-wrapping the sentinel
// error.
func daemonStatusToError(resp *http.Response, path string) error {
	err := statusToError(resp.StatusCode, path)
	if err == nil {
		return nil
	}
	var body struct {
		Error string `json:"error"`
	}
	if decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body); decodeErr == nil && body.Error != "" {
		return fmt.Errorf("%w: %s", err, body.Error)
	}
	return err
}

// GetStatus fetches the daemon's current status snapshot.
func (c *DaemonClient) GetStatus() (*DaemonStatusResponse, error) {
	var resp DaemonStatusResponse
	if err := c.get("/api/daemon/status", &resp); err != nil {
		return nil, fmt.Errorf("daemon status: %w", err)
	}
	return &resp, nil
}

// GetStats fetches the daemon's capacity and pool statistics.
func (c *DaemonClient) GetStats(withPool, byMachine bool) (*DaemonStatsResponse, error) {
	path := "/api/daemon/stats"
	params := []string{}
	if withPool {
		params = append(params, "pool=true")
	}
	if byMachine {
		params = append(params, "byMachine=true")
	}
	if len(params) > 0 {
		path += "?" + strings.Join(params, "&")
	}
	var resp DaemonStatsResponse
	if err := c.get(path, &resp); err != nil {
		return nil, fmt.Errorf("daemon stats: %w", err)
	}
	return &resp, nil
}

// GetSessions fetches the daemon's active session handles from
// GET /api/daemon/sessions. The returned handles carry the worktree
// path / project / repository enrichment when the daemon supports it,
// letting a local reader locate each session's `.agent/` log files with
// no further round-trip. A nil slice with a nil error means the daemon
// reported no active sessions.
func (c *DaemonClient) GetSessions() ([]DaemonSessionHandle, error) {
	var resp []DaemonSessionHandle
	if err := c.get("/api/daemon/sessions", &resp); err != nil {
		return nil, fmt.Errorf("daemon sessions: %w", err)
	}
	return resp, nil
}

// Pause sends a pause command to the daemon (stops accepting new sessions).
func (c *DaemonClient) Pause() (*DaemonActionResponse, error) {
	return c.PauseContext(context.Background())
}

// PauseContext sends a pause command to the daemon using ctx to bound
// transport waiting. The client's existing 10-second HTTP bound applies;
// the daemon owns admission truth and the caller refreshes state from the
// next snapshot, never from this response.
func (c *DaemonClient) PauseContext(ctx context.Context) (*DaemonActionResponse, error) {
	var resp DaemonActionResponse
	if err := c.postContext(ctx, c.httpClient, "/api/daemon/pause", nil, &resp); err != nil {
		return nil, fmt.Errorf("daemon pause: %w", err)
	}
	return &resp, nil
}

// Resume sends a resume command to the daemon (re-enables accepting sessions).
func (c *DaemonClient) Resume() (*DaemonActionResponse, error) {
	return c.ResumeContext(context.Background())
}

// ResumeContext sends a resume command to the daemon using ctx to bound
// transport waiting. The client's existing 10-second HTTP bound applies;
// the daemon owns admission truth and the caller refreshes state from the
// next snapshot, never from this response.
func (c *DaemonClient) ResumeContext(ctx context.Context) (*DaemonActionResponse, error) {
	var resp DaemonActionResponse
	if err := c.postContext(ctx, c.httpClient, "/api/daemon/resume", nil, &resp); err != nil {
		return nil, fmt.Errorf("daemon resume: %w", err)
	}
	return &resp, nil
}

// StopSessionContext posts the deterministic per-session cancel for id:
// POST /api/daemon/sessions/<escaped-id>/stop. A 200 only acknowledges the
// owned generation (cleanup may still be in flight); capacity is released
// asynchronously after process-group reaping. The caller keeps the card
// until a later snapshot omits the session. A 404 means no owned
// generation exists for id.
func (c *DaemonClient) StopSessionContext(ctx context.Context, sessionID string) (*DaemonActionResponse, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return nil, fmt.Errorf("daemon stop session: %w: empty session id", ErrBadRequest)
	}
	var resp DaemonActionResponse
	path := "/api/daemon/sessions/" + url.PathEscape(id) + "/stop"
	if err := c.postContext(ctx, c.httpClient, path, nil, &resp); err != nil {
		return nil, fmt.Errorf("daemon stop session: %w", err)
	}
	return &resp, nil
}

// Stop sends a stop command to the daemon. In-flight sessions are interrupted.
func (c *DaemonClient) Stop() (*DaemonActionResponse, error) {
	var resp DaemonActionResponse
	if err := c.post("/api/daemon/stop", nil, &resp); err != nil {
		return nil, fmt.Errorf("daemon stop: %w", err)
	}
	return &resp, nil
}

// Drain initiates a graceful drain. timeoutSeconds > 0 terminates the sessions
// still running once it elapses; timeoutSeconds=0 waits without terminating.
func (c *DaemonClient) Drain(timeoutSeconds int) (*DaemonActionResponse, error) {
	return c.DrainContext(context.Background(), timeoutSeconds)
}

// DrainContext initiates a graceful drain using ctx to bound transport waiting.
// timeoutSeconds has the same meaning as for Drain. Ending ctx (a disconnect)
// never terminates sessions; the daemon stays draining.
func (c *DaemonClient) DrainContext(ctx context.Context, timeoutSeconds int) (*DaemonActionResponse, error) {
	return c.DrainWithRequest(ctx, DaemonDrainRequest{TimeoutSeconds: timeoutSeconds})
}

// DrainWithRequest initiates a drain with explicit request options (mode and
// optional terminate-after deadline). Ending ctx never terminates sessions.
func (c *DaemonClient) DrainWithRequest(ctx context.Context, req DaemonDrainRequest) (*DaemonActionResponse, error) {
	httpClient := *c.httpClient
	httpClient.Timeout = 0

	var resp DaemonActionResponse
	if err := c.postContext(ctx, &httpClient, "/api/daemon/drain", req, &resp); err != nil {
		return nil, fmt.Errorf("daemon drain: %w", err)
	}
	return &resp, nil
}

// DaemonUpdateRequest configures an explicit manual daemon update or rollback.
type DaemonUpdateRequest struct {
	TargetVersion          string   `json:"targetVersion,omitempty"`
	AllowRollback          bool     `json:"allowRollback,omitempty"`
	AllowStrandHeadless    bool     `json:"allowStrandHeadless,omitempty"`
	StrandHeadlessSessions []string `json:"strandHeadlessSessions,omitempty"`
}

// Update triggers a manual daemon update check.
func (c *DaemonClient) Update() (*DaemonActionResponse, error) {
	return c.UpdateWithOptions(DaemonUpdateRequest{})
}

// UpdateWithOptions triggers a manual daemon update or rollback with optional
// target version, rollback flag, and headless-adoption rollback guard override.
func (c *DaemonClient) UpdateWithOptions(updateReq DaemonUpdateRequest) (*DaemonActionResponse, error) {
	var body io.Reader = http.NoBody
	if updateReq.TargetVersion != "" || updateReq.AllowRollback || updateReq.AllowStrandHeadless || len(updateReq.StrandHeadlessSessions) > 0 {
		encoded, err := json.Marshal(updateReq)
		if err != nil {
			return nil, fmt.Errorf("daemon update: encode request: %w", err)
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, c.baseURL+"/api/daemon/update", body)
	if err != nil {
		return nil, fmt.Errorf("daemon update: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.controlToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.controlToken)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("daemon update: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusConflict {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 65536))
		if refusalErr, ok := decodeRestartPreflightRefusal(bytes.NewReader(raw)); ok {
			return nil, fmt.Errorf("daemon update: %w", refusalErr)
		}
		resp.Body = io.NopCloser(bytes.NewReader(raw))
	}
	if err := daemonStatusToError(resp, "/api/daemon/update"); err != nil {
		return nil, fmt.Errorf("daemon update: %w", err)
	}
	var result DaemonActionResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("daemon update: %w", err)
	}
	return &result, nil
}

// PrepareRestart asks the daemon to enter draining and durably prepare its one
// immutable session-shim restart snapshot. Only a returned closed response is
// permission to invoke the service manager.
func (c *DaemonClient) PrepareRestart() (*DaemonRestartPreflightResponse, error) {
	return c.prepareRestart(context.Background(), c.httpClient)
}

// PrepareRestartContext is PrepareRestart with caller-bounded transport wait.
// The client's ordinary 10-second timeout is disabled in favor of ctx because
// a multi-scope durable acknowledgement may legitimately take longer.
func (c *DaemonClient) PrepareRestartContext(ctx context.Context) (*DaemonRestartPreflightResponse, error) {
	httpClient := *c.httpClient
	httpClient.Timeout = 0
	return c.prepareRestart(ctx, &httpClient)
}

func (c *DaemonClient) prepareRestart(ctx context.Context, httpClient *http.Client) (*DaemonRestartPreflightResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/daemon/restart/prepare", http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("daemon restart prepare: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.controlToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.controlToken)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("daemon restart prepare: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusConflict {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 65536))
		if refusalErr, ok := decodeRestartPreflightRefusal(bytes.NewReader(raw)); ok {
			return nil, refusalErr
		}
		resp.Body = io.NopCloser(bytes.NewReader(raw))
	}
	if err := daemonStatusToError(resp, "/api/daemon/restart/prepare"); err != nil {
		return nil, fmt.Errorf("daemon restart prepare: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8193))
	if err != nil {
		return nil, fmt.Errorf("%w: read body: %v", ErrInvalidRestartPreflightResponse, err)
	}
	if len(raw) > 8192 {
		return nil, fmt.Errorf("%w: body exceeds 8192 bytes", ErrInvalidRestartPreflightResponse)
	}
	var result DaemonRestartPreflightResponse
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&result); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRestartPreflightResponse, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("%w: trailing JSON value", ErrInvalidRestartPreflightResponse)
		}
		return nil, fmt.Errorf("%w: trailing data: %v", ErrInvalidRestartPreflightResponse, err)
	}
	if err := validateDaemonRestartPreflightResponse(result); err != nil {
		return nil, err
	}
	return &result, nil
}

func decodeRestartPreflightRefusal(body io.Reader) (*DaemonRestartPreflightRefusalError, bool) {
	var refusal DaemonRestartPreflightRefusal
	dec := json.NewDecoder(io.LimitReader(body, 65536))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&refusal); err != nil || refusal.Code != DaemonRestartPreflightRefusalCode {
		return nil, false
	}
	return &DaemonRestartPreflightRefusalError{
		Code:                refusal.Code,
		Cause:               refusal.Cause,
		Message:             refusal.Error,
		DirectOwnedSessions: refusal.DirectOwnedSessions,
		BlockingSessions:    refusal.BlockingSessions,
	}, true
}

func validateDaemonRestartPreflightResponse(result DaemonRestartPreflightResponse) error {
	if result.Protocol != DaemonRestartPreflightProtocol {
		return fmt.Errorf("%w: protocol %q", ErrInvalidRestartPreflightResponse, result.Protocol)
	}
	if strings.TrimSpace(result.PreparationID) == "" {
		return fmt.Errorf("%w: preparationId is empty", ErrInvalidRestartPreflightResponse)
	}
	switch result.State {
	case DaemonRestartPrepared:
		if result.ScopeCount <= 0 {
			return fmt.Errorf("%w: prepared scopeCount is %d", ErrInvalidRestartPreflightResponse, result.ScopeCount)
		}
	case DaemonRestartNotRequired:
		if result.ScopeCount != 0 {
			return fmt.Errorf("%w: not_required scopeCount is %d", ErrInvalidRestartPreflightResponse, result.ScopeCount)
		}
	default:
		return fmt.Errorf("%w: state %q", ErrInvalidRestartPreflightResponse, result.State)
	}
	return nil
}

// GetPoolStats fetches the full workarea pool state, including per-member
// detail and aggregate counts.  The daemon response includes Layer 6
// correlation IDs so observability subscribers can correlate events.
func (c *DaemonClient) GetPoolStats() (*WorkareaPoolStats, error) {
	var resp WorkareaPoolStats
	if err := c.get("/api/daemon/pool/stats", &resp); err != nil {
		return nil, fmt.Errorf("daemon pool stats: %w", err)
	}
	return &resp, nil
}

// EvictPool posts an eviction request to the daemon.  Pool members matching
// repoURL and older than the threshold in req are scheduled for destruction.
// The daemon emits a Layer 6 hook event whose correlation ID is echoed back.
func (c *DaemonClient) EvictPool(req EvictPoolRequest) (*EvictPoolResponse, error) {
	var resp EvictPoolResponse
	if err := c.post("/api/daemon/pool/evict", req, &resp); err != nil {
		return nil, fmt.Errorf("daemon pool evict: %w", err)
	}
	return &resp, nil
}

// SetCapacityConfig posts a capacity key-value update to the daemon.  The
// daemon writes the change to ~/.donmai/daemon.yaml atomically and reloads the
// affected subsystem (e.g. the LRU eviction trigger for poolMaxDiskGb).
func (c *DaemonClient) SetCapacityConfig(key, value string) (*SetCapacityResponse, error) {
	body := map[string]string{"key": key, "value": value}
	var resp SetCapacityResponse
	if err := c.post("/api/daemon/capacity", body, &resp); err != nil {
		return nil, fmt.Errorf("daemon set capacity: %w", err)
	}
	return &resp, nil
}

// HostObservations reads the daemon's current host observations without
// scanning (GET /api/daemon/observations).
func (c *DaemonClient) HostObservations() (*HostObservations, error) {
	var resp HostObservations
	if err := c.get("/api/daemon/observations", &resp); err != nil {
		return nil, fmt.Errorf("daemon observations: %w", err)
	}
	return &resp, nil
}

// ScanHostObservations runs a full rescan of kinds, all kinds when empty
// (POST /api/daemon/observations/scan). The daemon allows one a minute
// and answers a refused scan with 429, which wraps ErrRateLimited.
func (c *DaemonClient) ScanHostObservations(ctx context.Context, kinds []string) (*HostObservations, error) {
	return c.ScanHostObservationsWith(ctx, HostObservationsScan{Kinds: kinds})
}

// ScanHostObservationsWith runs the local rescan req describes; see
// ScanHostObservations.
func (c *DaemonClient) ScanHostObservationsWith(ctx context.Context, req HostObservationsScan) (*HostObservations, error) {
	scanClient := *c.httpClient
	scanClient.Timeout = 45 * time.Second
	var resp HostObservations
	if err := c.postContext(ctx, &scanClient, "/api/daemon/observations/scan", req, &resp); err != nil {
		return nil, fmt.Errorf("daemon observations scan: %w", err)
	}
	return &resp, nil
}
