// Package daemon implements the long-running rensei-daemon runtime in Go.
//
// The daemon is a single-machine, multi-project supervisor that:
//   - Registers itself with the orchestrator (dial-out) and exchanges a one-time
//     rsp_live_* token for a scoped JWT.
//   - Sends a periodic heartbeat to the orchestrator.
//   - Accepts inbound work specs (sessions) and spawns worker child processes.
//   - Exposes an HTTP control API on 127.0.0.1:7734 for the af / rensei CLI.
//   - Optionally self-updates by drain → fetch → verify → swap → restart.
//
// Architecture reference:
//
//	donmai-architecture/004-sandbox-capability-matrix.md §Local daemon mode
//	donmai-architecture/011-local-daemon-fleet.md
//
// This is the public package surface — downstream binaries can import it
// directly to embed the daemon runtime under their own command tree. The
// afcli package re-exports the runtime as the `daemon run` subcommand.
//
// This package is the Go port of donmai-libraries/packages/daemon/src.
// The TS package @renseiai/daemon is deprecated; final removal is scheduled
// for cycle 6 after the smoke harness has soaked for 7 nights.
package daemon

import (
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/daemon/seatstate"
	"github.com/RenseiAI/donmai/observation"
	"github.com/RenseiAI/donmai/runner/access"
	"github.com/RenseiAI/donmai/runtime/workarea"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/stagewire"
)

// Version is the daemon binary version reported in DaemonStatus and in
// the registration payload.
//
// Now a `var` (was `const`) so the binary's main can override it via
// `-ldflags "-X github.com/RenseiAI/donmai/daemon.Version=$VERSION"`
// at build time, OR a downstream embedder's daemon run command can pass its
// own version via `Options.Version` at
// daemon construction. The const form pinned the value to whatever
// donmai's source had at vendor time, which left the
// `rensei-daemon-run` HTTP /api/daemon/status endpoint reporting an
// outdated string forever — confusing operators who saw e.g. `0.7.1`
// even after upgrading both binaries past it.
//
// Default is `"dev"` so an unreleased build (or a vendored copy that
// forgot to inject) is obvious in status output.
var Version = "dev"

// DefaultHTTPPort is the port the daemon's control HTTP server binds to.
// Keep in sync with afclient.DefaultDaemonConfig (port 7734).
const DefaultHTTPPort = 7734

// DefaultHTTPHost is the bind address for the control HTTP server.
const DefaultHTTPHost = "127.0.0.1"

// CapacityRefreshInterval is how often the daemon re-emits its capacity
// snapshot. Mirrors the TS CAPACITY_REFRESH_INTERVAL_MS = 60_000.
const CapacityRefreshInterval = 60 * time.Second

// HeartbeatDefaultInterval is the fallback heartbeat cadence when the
// orchestrator does not return one in RegisterResponse. The TS path uses 30s
// as the fallback; we keep that here, but `15s` is the canonical SLO target.
const HeartbeatDefaultInterval = 30 * time.Second

// ExitCodeRestart is the exit code the daemon uses to signal the supervisor
// "restart requested" after a successful binary swap. The launchd plist /
// systemd unit treats code 3 as a clean restart, not a crash.
const ExitCodeRestart = 3

// ── Lifecycle state ────────────────────────────────────────────────────────

// State is the lifecycle state of a Daemon instance.
type State string

// Lifecycle state constants.
const (
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	// StateRecovering is the auth-only/adoption/activation phase. No heartbeat,
	// spawner admission, capacity publication, poll, or claim runs in this state.
	StateRecovering State = "recovering"
	StateRunning    State = "running"
	StatePaused     State = "paused"
	StateDraining   State = "draining"
	StateUpdating   State = "updating"
)

// RegistrationStatus is the worker-status string sent to the orchestrator in
// the heartbeat payload. Mirrors the TS DaemonRegistrationStatus.
type RegistrationStatus string

// Registration status constants.
const (
	RegistrationIdle     RegistrationStatus = "idle"
	RegistrationBusy     RegistrationStatus = "busy"
	RegistrationDraining RegistrationStatus = "draining"
)

// ── Session types ──────────────────────────────────────────────────────────

// SessionState is the lifecycle of a single worker child process spawned for
// an accepted session.
type SessionState string

// Session state constants.
const (
	SessionStarting           SessionState = "starting"
	SessionPreparingWorkspace SessionState = "preparing_workspace"
	SessionRunning            SessionState = "running"
	SessionCompleted          SessionState = "completed"
	SessionFailed             SessionState = "failed"
	SessionTerminated         SessionState = "terminated"
)

// SessionStatusReasonPreparingWorkspace is the operator-facing status reason
// projected while a launching worker is preparing its workspace (cloning,
// fetching, adding a worktree, or running setup commands).
const SessionStatusReasonPreparingWorkspace = "preparing workspace"

// SessionWorkspacePrepStatus is the additive live progress view projected on a
// session handle and session detail while workspace preparation is running.
type SessionWorkspacePrepStatus struct {
	Phase          string `json:"phase,omitempty"`
	Detail         string `json:"detail,omitempty"`
	ProgressSeq    uint64 `json:"progressSeq,omitempty"`
	BytesObserved  uint64 `json:"bytesObserved,omitempty"`
	StartedAt      string `json:"startedAt,omitempty"`
	LastProgressAt string `json:"lastProgressAt,omitempty"`
}

// interactiveRunMode is the SessionSpec.Mode value for a PTY-hosted interactive
// session. It is distinct from the "interview" turn-taking mode.
const interactiveRunMode = "interactive"

const worktreeModeShared = "shared"

// SessionSpec is an inbound work specification dispatched by the orchestrator.
// Subset of SandboxSpec from 004 relevant to the daemon's session-dispatch
// path.
type SessionSpec struct {
	SessionID string `json:"sessionId"`

	// AgentCardID and AgentCardName identify the explicitly dispatched agent
	// composition. Display annotations only; never inferred from work type,
	// model profile, harness, or provider. Empty means not reported.
	AgentCardID   string `json:"agentCardId,omitempty"`
	AgentCardName string `json:"agentCardName,omitempty"`

	// OrganizationID is the organization half of the canonical session
	// lifecycle identity. It is additive because standalone and legacy dispatch
	// paths have no organization boundary; those paths continue to use the
	// SessionShimConfig fallback. A multi-organization spawner MUST populate it
	// so two sessions are never relabelled under one ambient daemon identity.
	OrganizationID string `json:"organizationId,omitempty"`
	// ProjectID is the authoritative project-admission identity. New
	// dispatchers must set it explicitly; repository-only dispatch remains
	// supported for legacy OSS coordinators.
	ProjectID string `json:"projectId,omitempty"`
	// RepositoryID is the stable selected repository-resource identity.
	RepositoryID string `json:"repositoryId,omitempty"`
	Repository   string `json:"repository"`
	// RepositoryDeclaration is the additive exact-protocol carrier. Nil is the
	// legacy default-primary singular path.
	RepositoryDeclaration *workarea.RepositoryDeclarationV1 `json:"repositoryDeclaration,omitempty"`
	WorkareaMode          string                            `json:"workareaMode,omitempty"`
	ParentWorkareaID      string                            `json:"parentWorkareaId,omitempty"`
	RepositoryFilter      *workarea.RepositoryFilter        `json:"repositoryFilter,omitempty"`
	CacheSeedID           string                            `json:"cacheSeedId,omitempty"`
	// RequiresRepository distinguishes repository-free work from work that
	// must select a repository resource or configured primary.
	RequiresRepository bool              `json:"requiresRepository,omitempty"`
	Ref                string            `json:"ref"`
	Resources          *SessionResources `json:"resources,omitempty"`
	Env                map[string]string `json:"env,omitempty"`
	// NOTE: the poll wire's top-level maxDurationSeconds is intentionally NOT
	// mirrored here. It was decoded and never read — a field that looks
	// authoritative while taking effect nowhere. The enforced duration cap
	// is the nested stageBudget.maxDurationSeconds, which PollWorkItem
	// carries as StageBudget and PollItemToSessionDetail backfills from the
	// top-level value when no explicit nested duration is stamped. A
	// duration on this spec would have no consumer: the spawner admits
	// sessions, the runner owns timeouts.
	// ProjectName is the allowlist-resolved ProjectConfig.ID for this session,
	// populated by PollItemToSessionSpec when the work item matches a daemon
	// allowlist entry. Empty when no allowlist entry matched (spec accepted on
	// the fallback path). Embedders can read this in OnPreSpawn to scope
	// per-session credential snapshots without a redundant allowlist lookup.
	ProjectName string `json:"projectName,omitempty"`

	// CredentialRequirements is the ordered, non-secret set of environment-
	// variable name groups required by the resolved execution cell. OnPreSpawn
	// consumers may validate the injected snapshot against these names without
	// receiving credential values over the poll/session wire.
	CredentialRequirements []CredentialEnvRequirement `json:"credentialRequirements,omitempty"`

	// Harness is the resolved loop-driver identity copied from the poll item or
	// resolved profile for spawn-time routing and validation.
	Harness string `json:"harness,omitempty"`
	// Resume, when set, starts this session as the successor of an ended
	// one (see ResumeDirective). Applied at admission.
	Resume *ResumeDirective `json:"resume,omitempty"`
	// HarnessStateRetentionDays is how long the session's harness
	// conversation state is retained after it ends (see PollWorkItem).
	HarnessStateRetentionDays *int `json:"harnessStateRetentionDays,omitempty"`

	// ServingHost is the resolved model-serving location copied opaquely for
	// spawn-time routing and credential validation.
	ServingHost string `json:"servingHost,omitempty"`

	// ── P3 narrow-only gate inputs (ADR-2026-06-06 §5.3) ─────────────────
	//
	// Copied through by PollItemToSessionSpec from the platform-stamped
	// PollWorkItem / ResolvedProfile so the embedder's existing OnPreSpawn
	// closure can read everything access.ResolveMachineCell needs (plus
	// d.Config().ModelAccess) WITHOUT changing the OnPreSpawn signature.
	// The daemon does NOT enforce — enforcement belongs to the downstream
	// composition's pre-spawn gate.
	// All additive + omitempty; every field is absent on a pre-P3 work item
	// (=> the gate sees a nil ceiling / identity and the SessionSpec is
	// byte-identical for the existing fields).

	// PlatformAllowed is the CLOSED set the platform already narrowed
	// (org∩project) — the immutable CEILING the machine gate may only
	// subtract from. Same set the platform stamps; carried faithfully.
	PlatformAllowed []access.AuthMode `json:"platformAllowed,omitempty"`

	// AuthMode is the platform's resolved auth-mode pick (selectAuthMode);
	// the gate honors it iff it survives the machine ∩ ceiling intersection.
	AuthMode string `json:"authMode,omitempty"`

	// WorkType is the workflow discriminant ("development", "qa", "research",
	// "kg-extraction", ...). One input to the embedder's workload derivation.
	WorkType string `json:"workType,omitempty"`

	// WorkTypeRole is the coarse behavioural bucket the work-type name
	// belongs to ("inflight", "review", "intake", "terminal").
	// Forwarded opaquely from the poll item; the embedder may consult it
	// when deriving behaviour for an organisation-defined name.
	WorkTypeRole string `json:"workTypeRole,omitempty"`

	// Mode is the run-mode discriminant ("" = headless, "interactive" =
	// PTY-hosted interactive session, "interview" = turn-taking interview).
	// The other input to workload derivation.
	Mode string `json:"mode,omitempty"`

	// Company is the endpoint company key (e.g. "anthropic") — the matrix
	// company-row key the gate resolves the machine cell against.
	Company string `json:"company,omitempty"`
	// Display-safe admitted axes. Company remains the endpoint wire surface;
	// none of these values is inferred from it or from a model-name prefix.
	// EndpointSurface is a display-only wire-surface annotation. Company
	// remains the existing authorization/narrowing input and is never rewritten
	// from this value. Unknown does not alter admission or spawn behavior.
	EndpointSurface  string `json:"endpointSurface,omitempty"`
	ModelAuthor      string `json:"modelAuthor,omitempty"`
	EndpointOperator string `json:"endpointOperator,omitempty"`
	Protocol         string `json:"protocol,omitempty"`

	// Model is the platform-resolved model id (e.g. "claude-sonnet-4-5") —
	// the most-specific matrix key in the model > company > '*' resolution.
	Model string `json:"model,omitempty"`

	// Workload is the explicit workload key for the per-workload narrowing
	// block (e.g. "kg-extraction"); "" => the Default block. Carried when
	// the platform stamps it explicitly; otherwise the embedder derives it
	// from WorkType/Mode.
	Workload string `json:"workload,omitempty"`

	// CoAuthorName and CoAuthorEmail carry optional commit credit supplied by
	// the work source. They travel together; absent values preserve bot-only credit.
	CoAuthorName  string `json:"coAuthorName,omitempty"`
	CoAuthorEmail string `json:"coAuthorEmail,omitempty"`

	// McpAuthToken is the platform-minted per-session MCP gateway bearer.
	// Carried opaquely so the embedder's pre-spawn rail can atomically seed
	// the token file before env injection. Absent on pre-fix dispatches.
	McpAuthToken string `json:"mcpAuthToken,omitempty"`

	// McpAuthTokenExpiresAt is the RFC3339 expiry of McpAuthToken.
	// Advisory; empty when McpAuthToken is absent.
	McpAuthTokenExpiresAt string `json:"mcpAuthTokenExpiresAt,omitempty"`
}

// SessionResources is the optional resource request on a SessionSpec.
type SessionResources struct {
	VCpu     int `json:"vCpu,omitempty"`
	MemoryMB int `json:"memoryMb,omitempty"`
}

// SessionSeatBudget is the per-seat budget evidence one session ran under:
// the posture (enforced | best-effort | none) with the values. Additive on
// every handle that carries it; absent against an older daemon.
type SessionSeatBudget struct {
	Mode     string `json:"mode"`
	CPUs     int    `json:"cpus,omitempty"`
	MemoryMB int    `json:"memoryMb,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// SessionHandle is the daemon-side handle for an in-flight session.
//
// Wire shape (camelCase JSON) returned by GET /api/daemon/sessions. The
// list endpoint is the live index of what is running on this host; the
// enrichment fields below (WorktreePath / ProjectName / Repository) make
// it self-sufficient for a local reader (e.g. the host-watch fleet
// dashboard) that wants to locate each session's on-disk worktree
// (and thus its `.agent/events.jsonl` + `.agent/state.json`) WITHOUT a
// per-session GET /api/daemon/sessions/<id> round-trip.
//
// All three enrichment fields are additive + omitempty — a pre-enrichment
// client sees a byte-identical handle for the original four fields, and a
// new client tolerates their absence (empty string). See
// ADR-2026-06-13-daemon-sessionhandle-enrichment (amends
// ADR-2026-05-07-daemon-http-control-api).
type SessionHandle struct {
	// AgentCardID and AgentCardName identify the explicitly dispatched agent
	// composition. Display annotations only; never inferred from work type,
	// model profile, harness, or provider. Empty means not reported.
	AgentCardID   string `json:"agentCardId,omitempty"`
	AgentCardName string `json:"agentCardName,omitempty"`

	SessionID  string       `json:"sessionId"`
	PID        int          `json:"pid"`
	AcceptedAt string       `json:"acceptedAt"`
	State      SessionState `json:"state"`

	// Held marks a released session a starting successor daemon is keeping
	// alive while it waits for authority to adopt it. A held session has no
	// controller yet: it is listed and counted toward capacity, and a local
	// stop cancels it, but nothing writes to it until adoption.
	Held bool `json:"held,omitempty"`

	// WorktreePath is the absolute on-disk path of the per-session
	// worktree the spawned worker operates in
	// (<WorktreeParentDir>/<sessionID>). A local reader joins this with
	// state.AgentDirName to reach <path>/.agent/events.jsonl and
	// <path>/.agent/state.json. Empty when the daemon cannot resolve the
	// worktree parent (no state dir).
	WorktreePath string `json:"worktreePath,omitempty"`

	// WorkareaRoot is the additive session-owned lifecycle root. WorktreePath
	// remains the selected repository CWD for mixed-version readers.
	WorkareaRoot string `json:"workareaRoot,omitempty"`

	// ProjectName is the allowlist-resolved project identifier
	// (ProjectConfig.ID) this session was dispatched under. Mirrors
	// SessionSpec.ProjectName. Empty when no allowlist entry matched.
	ProjectName string `json:"projectName,omitempty"`

	// Repository is the git URL (or owner/name slug) the session operates
	// on, as carried on the inbound SessionSpec. Lets a local reader scope
	// the fleet view to the sessions for one repo (the CWD's repo) without
	// a per-session detail call.
	Repository string `json:"repository,omitempty"`

	// Session display metadata is an additive, display-safe projection of
	// the admitted session identity for local readers (e.g. the host-watch
	// dashboard). Every field is omitempty; an older daemon omits them all
	// and a new reader renders each absence as unknown. No secrets,
	// endpoint credentials, or URLs ride these fields — identifiers only.

	// Harness is the resolved loop-driver identity (e.g. "claude-code",
	// "codex"). Mirrors SessionSpec.Harness.
	Harness string `json:"harness,omitempty"`

	// Model is the resolved model id (e.g. "claude-sonnet-4-5").
	// Mirrors SessionSpec.Model.
	Model string `json:"model,omitempty"`

	// ModelProvider is the configured endpoint company/surface, a separate
	// axis from Harness and from the model author or observed provider.
	// Mirrors SessionSpec.Company; the old wire key remains compatible.
	ModelProvider    string `json:"modelProvider,omitempty"`
	ModelAuthor      string `json:"modelAuthor,omitempty"`
	EndpointOperator string `json:"endpointOperator,omitempty"`
	Protocol         string `json:"protocol,omitempty"`

	// WorkType is the workflow discriminant ("development", "qa", ...).
	// Mirrors SessionSpec.WorkType.
	WorkType     string `json:"workType,omitempty"`
	WorkTypeRole string `json:"workTypeRole,omitempty"`

	// Stage and Card are the 1.0 wire's stage (key, name, roles) and
	// dispatched card (id, handle, contract), projected from the session's
	// stored detail when the list is served. Nil for legacy work items.
	Stage *stagewire.Stage `json:"stage,omitempty"`
	Card  *stagewire.Card  `json:"card,omitempty"`

	// IssueIdentifier is the work item's human-readable identifier,
	// projected from the session's stored detail when the list is served,
	// so a local reader can label a session before its runner writes any
	// state. An identifier only: the title and body never ride the list.
	IssueIdentifier string `json:"issueIdentifier,omitempty"`

	// SeatBudget is the per-seat budget this session runs under: the
	// posture (enforced | best-effort | none) with the values. Nil when
	// budgeting is off on this host.
	SeatBudget *SessionSeatBudget `json:"seatBudget,omitempty"`

	// Ownership reports how this session is supervised on this host ("shim" or
	// "direct"). Omitted only by legacy embedders that cannot tell.
	Ownership string `json:"ownership,omitempty"`

	// DirectOwnershipReason is the closed reason a direct-owned session took
	// the direct path at launch (ownership_disabled, composition_pending,
	// mode_not_eligible, kill_scope_unavailable, legacy_launcher_declined).
	// Recorded once at launch selection time and never recomputed; empty for
	// shim-owned sessions.
	DirectOwnershipReason string `json:"directOwnershipReason,omitempty"`

	// StatusReason is an optional human-readable reason qualifying State
	// (for example "preparing workspace" while cloning or running setup).
	// Additive and omitted when empty.
	StatusReason string `json:"statusReason,omitempty"`

	// WorkspacePrep carries bounded live workspace-preparation progress while
	// State is SessionPreparingWorkspace. Nil once preparation completes.
	WorkspacePrep *SessionWorkspacePrepStatus `json:"workspacePrep,omitempty"`
}

// ── Heartbeat payload ──────────────────────────────────────────────────────

// HeartbeatPayload is the body sent on POST /v1/daemon/heartbeat.
type HeartbeatPayload struct {
	WorkerID       string             `json:"workerId"`
	Hostname       string             `json:"hostname"`
	Status         RegistrationStatus `json:"status"`
	ActiveSessions int                `json:"activeSessions"`
	// ActiveInteractiveSessions is the union of PTY "interactive" and legacy
	// "interview" run-mode sessions within the unclassed ActiveSessions count
	// from the same occupancy snapshot. Headless and unknown modes are excluded.
	// A *int keeps nil ("not classified by this embedder") distinct from a genuine
	// 0. The corresponding request-body key is `activeInteractiveCount`
	// (heartbeat.go).
	ActiveInteractiveSessions *int   `json:"activeInteractiveSessions,omitempty"`
	MaxSessions               int    `json:"maxSessions"`
	Region                    string `json:"region,omitempty"`
	SentAt                    string `json:"sentAt"`

	// QuarantinedSessions is the bounded per-session-shim quarantine projection
	// (ADR-2026-08-17 §D7): live shims this daemon could not adopt, each marked
	// consumesCapacity:true. Absent when nothing is quarantined.
	QuarantinedSessions []sessionshim.QuarantinedSession `json:"quarantinedSessions,omitempty"`

	// SessionShim is the coherent non-secret adoption/activation projection for
	// externally composed recovery. Nil preserves the legacy heartbeat bytes.
	SessionShim *SessionShimHeartbeatProjection `json:"sessionShim,omitempty"`

	// AllowlistHash is the SHA-256 of the daemon's current project
	// allowlist (see allowlist_report.go). Sent on every beat so the
	// platform can detect drift cheaply. Empty string when the daemon
	// has no projects configured.
	//
	// Phase 1d of 2026-05-18-daemon-config-sync-DESIGN.md.
	AllowlistHash string `json:"allowlistHash,omitempty"`

	// Allowlist is the full structured allowlist payload. Included only
	// when AllowlistHash changes from the platform's last-known value
	// (the daemon caches its previously-reported hash and includes the
	// list only on first beat or on change). Steady-state overhead per
	// beat is the 64-byte hash + ~8 bytes of JSON framing.
	Allowlist []ProjectAllowlistEntry `json:"allowlist,omitempty"`

	// EnabledProjectIDs is the authoritative project-admission set, sent
	// alongside Allowlist whenever AllowlistHash changes. Without it a project
	// admitted with no repository resource is invisible to the orchestrator
	// until the daemon re-registers, which only happens at process start — the
	// "enable the project, then restart the daemon" dance.
	EnabledProjectIDs []string `json:"enabledProjectIds,omitempty"`

	// ProjectAdmissionMode is the machine owner's standing consent mode
	// ("enumerated" or "all-routed"), sent on the same change trigger. It lets
	// the orchestrator distinguish "this host has not enabled your project"
	// from "this host admits anything routed to it", and so report an
	// actionable reason instead of dispatching work nothing will claim.
	ProjectAdmissionMode string `json:"projectAdmissionMode,omitempty"`

	// Load carries the per-beat CPU/memory utilisation sample (0–100).
	// Populated from HeartbeatOptions.GetLoad when it returns ok; nil (and
	// thus omitted from the wire body) otherwise. The platform's heartbeat
	// route parses load.{cpu,memory} into worker_hosts.last_cpu_pct /
	// last_mem_pct (item 8). Pointer + omitempty so an absent sample is
	// distinguishable from a genuine {cpu:0,memory:0}.
	Load *heartbeatLoadFields `json:"load,omitempty"`

	// LoadAverage carries Unix load averages (1/5/15 min) sampled once
	// per beat. Best-effort: when unavailable the key is omitted entirely
	// (GetLoadAverage returns ok=false), matching Load's contract.
	LoadAverage *heartbeatLoadAverageFields `json:"loadAverage,omitempty"`

	// PowerState carries the host's current power posture (AC/battery,
	// laptop/desktop classification, battery level, lid state). Best-effort:
	// nil omits the key entirely so older or unconfigured callers remain
	// byte-identical.
	PowerState *HostPowerState `json:"powerState,omitempty"`

	// Quota carries the subscription quota snapshot for this host's
	// signed-in accounts: one entry per account with its quota windows,
	// plan, allowance bucket, reset credits and the harness's latest
	// login-check outcome (authCheck). Populated from
	// HeartbeatOptions.GetQuota when configured; nil (and thus omitted
	// from the wire body) otherwise. Account IDs ride as opaque values
	// the platform hashes — the payload never carries an address.
	Quota []agent.UsageAccount `json:"quota,omitempty"`

	// Observations is the subscription-login observation report built
	// from the same quota state. Populated from
	// HeartbeatOptions.GetObservations; nil omits it.
	Observations *observation.Report `json:"observations,omitempty"`

	// Seats is the per-seat three-axis report for this beat: session
	// presence, activity with its decided-by rung, resumability, plus
	// the orthogonal needs-input signal. Populated from
	// HeartbeatOptions.GetSeatStates when configured; nil (and thus
	// omitted from the wire body) otherwise, so a host that does not
	// track seat state stays byte-identical.
	Seats []seatstate.SeatReport `json:"seats,omitempty"`

	// SeatSummary folds Seats into heartbeat-sized axis counts plus the
	// total needs-input count. Present exactly when Seats is.
	SeatSummary *seatstate.Summary `json:"seatSummary,omitempty"`
}

// ── Auto-update channel/schedule ───────────────────────────────────────────

// UpdateChannel is the release channel for the auto-updater.
type UpdateChannel string

// Update channel constants.
const (
	ChannelStable UpdateChannel = "stable"
	ChannelBeta   UpdateChannel = "beta"
	ChannelMain   UpdateChannel = "main"
)

// UpdateSchedule is the cadence the supervisor wakes the daemon to check.
type UpdateSchedule string

// Update schedule constants.
const (
	ScheduleNightly   UpdateSchedule = "nightly"
	ScheduleOnRelease UpdateSchedule = "on-release"
	ScheduleManual    UpdateSchedule = "manual"
)

// CloneStrategy is the retired per-repository clone override. The key is
// still tolerated on read (see the deprecation notice in config.go) but is
// never written and never influences behaviour.
type CloneStrategy string

// Clone strategy constants. Retained only so previously written values keep
// decoding to the same strings; nothing reads them.
const (
	CloneShallow   CloneStrategy = "shallow"
	CloneFull      CloneStrategy = "full"
	CloneReference CloneStrategy = "reference-clone"
)
