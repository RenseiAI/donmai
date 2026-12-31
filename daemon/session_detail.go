package daemon

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/kit"
	"github.com/RenseiAI/donmai/runner/access"
	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/runtime/workarea"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/stagewire"
)

// CredentialEnvRequirement describes one non-secret credential requirement
// group. AnyOf contains environment-variable NAMES only: satisfying any one
// name satisfies the group. Values must never be placed on this wire surface.
// Group order and name order are preserved opaquely by the daemon.
type CredentialEnvRequirement struct {
	AnyOf []string `json:"anyOf,omitempty"`
}

// SessionDetail is the per-session payload `donmai agent run` reads from
// the daemon's local control HTTP API on spawn. It carries the full
// runner-side QueuedWork shape (issue context, resolved profile,
// branch) plus the platform-side credentials the runner needs to talk
// back (auth token, platform URL, worker id, lock id).
//
// The daemon stores one SessionDetail per accepted session in an
// in-memory map. A spawned `donmai agent run` process fetches its detail
// via GET /api/daemon/sessions/<id> at start-up.
//
// Wire shape: JSON, camelCase tags. Forward-compat — new fields can be
// added freely; clients ignore unknown fields.
type SessionDetail struct {
	RunPublishedAt time.Time `json:"runPublishedAt,omitzero"` // daemon-owned run boundary for conversation capture
	// SessionID is the platform session UUID. Always populated.
	SessionID string `json:"sessionId"`

	// AgentCardID and AgentCardName identify the explicitly dispatched agent
	// composition. Display annotations only; never inferred from work type,
	// model profile, harness, or provider. Empty means not reported.
	AgentCardID   string `json:"agentCardId,omitempty"`
	AgentCardName string `json:"agentCardName,omitempty"`

	// SessionName is the canonical user-facing name projected onto the native
	// harness session. It remains unchanged across daemon and runner hops.
	SessionName string                 `json:"sessionName,omitempty"`
	ResumeKey   *sessionshim.ResumeKey `json:"resumeKey,omitempty"`
	// NativeResume is set on a successor the daemon admitted through
	// POST /api/daemon/sessions/<predecessor>/resume in native mode: the
	// predecessor's conversation id and the staged copy of its retained
	// state. Nil on every other session.
	NativeResume *agent.NativeResume `json:"nativeResume,omitempty"`
	// ResumeBriefing is the resume directive's briefing for a successor this
	// host runs lossy whose claim carries no prompt of its own. The runner
	// delivers it as the first user turn of an interactive session (from a
	// file when it is too large for the harness's launch arguments) or the
	// user prompt of a headless one.
	ResumeBriefing string `json:"resumeBriefing,omitempty"`

	// ResumeHasPrompt records whether the first turn carries the new resume message.
	ResumeHasPrompt bool `json:"resumeHasPrompt,omitempty"`
	// Resume is the outcome of the session's resume directive: the mode
	// asked for, the mode used, and why they differ. Nil for a session
	// that carried no directive.
	Resume *conversation.ResumeOutcome `json:"resume,omitempty"`

	// AdmissionReceipt is the opaque, immutable execution-cell admission
	// evidence produced before enqueue. The runner owns strict decoding.
	AdmissionReceipt json.RawMessage `json:"admissionReceipt,omitempty"`

	// ClaimReceipt and EffectiveCell carry claim-time narrowing and the exact
	// secret-free runtime identity opaquely. The runner owns strict decoding.
	ClaimReceipt            json.RawMessage `json:"claimReceipt,omitempty"`
	EffectiveCell           json.RawMessage `json:"effectiveCell,omitempty"`
	ExecutionRuntimeBinding json.RawMessage `json:"executionRuntimeBinding,omitempty"`
	// OperationalPayload is forwarded without typed reconstruction. Its nested
	// omitted versus present-empty states are part of admission identity.
	OperationalPayload json.RawMessage `json:"operationalPayload,omitempty"`
	// HostAdaptationReceipt is the immutable ready receipt persisted by the
	// daemon before credentials are resolved or the child is started.
	HostAdaptationReceipt json.RawMessage `json:"hostAdaptationReceipt,omitempty"`

	// IssueID is the Linear issue UUID this session was triggered for.
	IssueID string `json:"issueId,omitempty"`

	// IssueIdentifier is the human-readable Linear identifier
	// (e.g. "ENG-1457").
	IssueIdentifier string `json:"issueIdentifier,omitempty"`

	// LinearSessionID is the Linear-side agent-session id.
	LinearSessionID string `json:"linearSessionId,omitempty"`

	// ProviderSessionID is the provider-native session id when this
	// is a resume (e.g. Claude session UUID).
	ProviderSessionID string `json:"providerSessionId,omitempty"`

	// ProjectName is the canonical Linear project identifier.
	ProjectName string `json:"projectName,omitempty"`

	// ProjectID is the stable project-admission identity from the dispatch.
	ProjectID string `json:"projectId,omitempty"`

	// RepositoryID is the stable selected repository-resource identity.
	RepositoryID string `json:"repositoryId,omitempty"`

	// OrganizationID is the platform's tenant UUID.
	OrganizationID string `json:"organizationId,omitempty"`

	// Repository is the git URL (or owner/name slug) the agent should
	// operate on.
	Repository string `json:"repository,omitempty"`

	// RepositoryDeclaration is forwarded after producer negotiation; the exact
	// runner/executor validates it again before provisioning.
	RepositoryDeclaration *workarea.RepositoryDeclarationV1 `json:"repositoryDeclaration,omitempty"`
	WorkareaMode          string                            `json:"workareaMode,omitempty"`
	ParentWorkareaID      string                            `json:"parentWorkareaId,omitempty"`
	RepositoryFilter      *workarea.RepositoryFilter        `json:"repositoryFilter,omitempty"`
	CacheSeedID           string                            `json:"cacheSeedId,omitempty"`

	// PullRequest is the optional dispatched-pull-request record. Present only
	// when the work source dispatched this session against an existing pull
	// request; absent for ordinary branch work, and forwarded opaquely by the
	// daemon. The runner's workarea provisioning fetches the named head into
	// the clone and refuses the session if it is not the commit recorded here
	// — see workarea.PullRequestV1 for the contract, including why no token
	// and no forge API access accompanies it.
	PullRequest *workarea.PullRequestV1 `json:"pullRequest,omitempty"`

	// Ref names an existing ref being amended.
	Ref string `json:"ref,omitempty"`
	// BaseRef mirrors the immutable source/base branch for new-branch work.
	BaseRef string `json:"baseRef,omitempty"`

	// WorkType is the workflow discriminant ("development", "qa",
	// "research", ...).
	WorkType string `json:"workType,omitempty"`

	// WorkTypeRole is the coarse behavioural bucket the work-type name
	// belongs to ("inflight", "review", "intake", "terminal").
	// Forwarded opaquely from the poll item onto the runner work item.
	WorkTypeRole string `json:"workTypeRole,omitempty"`

	// Fields carries the optional 1.0 wire fields (stage, card,
	// transitions, retry, stageContext, dispatchReason), forwarded from
	// the poll item onto the runner work item.
	stagewire.Fields

	// PromptContext is the rendered Linear issue context block produced
	// by the platform-side dispatcher.
	PromptContext string `json:"promptContext,omitempty"`

	// Body is the raw Linear issue description text.
	Body string `json:"body,omitempty"`

	// Title is the Linear issue title.
	Title string `json:"title,omitempty"`

	// MentionContext is the optional user-mention text from the Linear
	// agent-session create event.
	MentionContext string `json:"mentionContext,omitempty"`

	// ParentContext is the optional parent-issue context block built
	// by the coordinator when this session is a sub-agent.
	ParentContext string `json:"parentContext,omitempty"`

	// Branch is the working branch the agent should create/use.
	Branch string `json:"branch,omitempty"`

	// ResolvedProfile carries the model-profile knobs the platform
	// resolved before queueing this work. Daemon stores opaquely.
	ResolvedProfile *SessionResolvedProfile `json:"resolvedProfile,omitempty"`

	// ModelProfile is the richer, fully-rendered model-profile the
	// platform passes with each dispatch when workType+model-profile
	// routing is active (ADR-2026-05-12-worktype-and-model-profile-
	// routing). When present it supersedes ResolvedProfile.Provider /
	// Model / Effort in the runner. Forwarded opaquely by the daemon.
	ModelProfile *SessionModelProfile `json:"modelProfile,omitempty"`

	// CredentialRequirements is the ordered, non-secret set of environment-
	// variable name groups required by the resolved execution cell. Each group
	// is satisfied by any one of its AnyOf names. The daemon never resolves or
	// logs values; it only carries the metadata to spawn-time consumers.
	CredentialRequirements []CredentialEnvRequirement `json:"credentialRequirements,omitempty"`

	// Harness is the resolved loop-driver identity projected from the poll item
	// (for example, a CLI wrapper or native driver). It is duplicated from the
	// resolved profile intentionally so spawn-time consumers need not traverse
	// the opaque profile payload.
	Harness string `json:"harness,omitempty"`

	// ServingHost is the resolved model-serving location (for example direct,
	// bedrock, vertex, azure, local, or oauth-cli). It is non-secret metadata.
	ServingHost string `json:"servingHost,omitempty"`

	// WorkerID is the daemon worker id that claimed this session.
	WorkerID string `json:"workerId,omitempty"`

	// AuthToken is the runtime JWT the runner uses for platform API
	// calls (heartbeat, result post). Scoped to this worker.
	AuthToken string `json:"authToken,omitempty"`

	// PlatformURL is the base URL of the platform.
	PlatformURL string `json:"platformUrl,omitempty"`

	// CoAuthorName and CoAuthorEmail carry optional commit credit supplied by
	// the work source. They travel together; absent values preserve bot-only credit.
	CoAuthorName  string `json:"coAuthorName,omitempty"`
	CoAuthorEmail string `json:"coAuthorEmail,omitempty"`

	// McpAuthToken is an opaque platform-supplied bearer for the platform's
	// per-session MCP gateway, and for nothing else. The daemon never parses,
	// validates, or logs its value — it forwards the string from PollWorkItem
	// exactly as received.
	//
	// It is deliberately NOT refreshed by UpdateRuntimeCredentials: that path
	// exists because the worker bearer can be swapped under a running child,
	// whereas this one is written once into an MCP config file the harness
	// reads at spawn and nothing rewrites. Absent (a platform that mints none)
	// is normal and safe — the runner falls back to AuthToken.
	McpAuthToken string `json:"mcpAuthToken,omitempty"`

	// McpAuthTokenExpiresAt is the RFC3339 UTC instant McpAuthToken stops being
	// accepted. ADVISORY ONLY — log fodder so an operator can see the cliff
	// coming. No consumer may gate behaviour on it. Absent whenever
	// McpAuthToken is absent.
	McpAuthTokenExpiresAt string `json:"mcpAuthTokenExpiresAt,omitempty"`

	// CredentialPoolID is the non-secret pool accounting sentinel for
	// metered and shared auth modes: "metered_pool_<provider>" or
	// "shared_pool_<provider>". Absent for byok/host-session/local.
	// Forwarded from PollWorkItem.InjectedPoolID (safe at rest — not a
	// credential, just a billing tag). The runner should echo it in the
	// session cost-event metadata at completion so the platform can
	// attribute usage to the correct metered/shared pool.
	CredentialPoolID string `json:"credentialPoolId,omitempty"`

	// ControlTokenPath is the daemon-resolved control-token file path
	// (Options.ControlTokenPath), stamped at accept time so the spawned
	// worker's seat confinement can deny the live token file explicitly
	// instead of resolving the path-override variable the spawner
	// strips from its environment. Empty when the daemon states none —
	// the worker then resolves the path from its own environment as
	// before. Cleared from redacted reads: only a credentialed holder
	// (the operator, or the session's own read credential) receives it.
	ControlTokenPath string `json:"controlTokenPath,omitempty"`

	// ── Phase 2 stage-driven SDLC fields ───────
	//
	// Forwarded opaquely from PollWorkItem; the daemon does not parse
	// them. The runner consumes them via the prompt.QueuedWork stage
	// fields (cardinal package-architecture rule: daemon does not
	// import runner).

	// StagePrompt is the pre-rendered user-prompt body the platform
	// dispatcher built from the stage prompt template. When present
	// the runner uses it verbatim and skips the embedded user template.
	StagePrompt string `json:"stagePrompt,omitempty"`

	// StageID is the canonical stage id (e.g. "research",
	// "development", "qa"). Used for log correlation + env injection.
	StageID string `json:"stageId,omitempty"`

	// StageBudget is the per-stage runtime budget the runner enforces.
	StageBudget *PollStageBudget `json:"stageBudget,omitempty"`

	// StageLifecycle is the lifecycle config for the workflow this
	// stage instance belongs to. Forwarded opaquely on WORK_RESULT.
	StageLifecycle map[string]any `json:"stageLifecycle,omitempty"`

	// StageSourceEventID is the source CloudEvent id the stage trigger
	// normaliser emitted. Carried for end-to-end audit correlation.
	StageSourceEventID string `json:"stageSourceEventId,omitempty"`

	// SystemPromptOverride forwards the per-session platform-supplied
	// system prompt from PollWorkItem onto the runner's QueuedWork.
	// Read by `prompt/builder.go` (already wired) — this field closes
	// the daemon→runner wire-shape gap (a missing field is silently dropped).
	SystemPromptOverride string `json:"systemPromptOverride,omitempty"`

	// Kits forwards the platform-resolved kit toolchain demand from
	// PollWorkItem onto the runner's QueuedWork (KITS PIVOT #3). The
	// daemon does not interpret it; the runner runs the demand's
	// toolchain_install + post_acquire AFTER repo clone (loop.go step 2b).
	// Mirror of the SystemPromptOverride / DisallowedTools wire-shape
	// forwarders — closes the daemon→runner gap so the platform's emit is
	// not dropped by the strict JSON decoder.
	Kits *kit.ToolchainDemand `json:"kits,omitempty"`

	// DisallowedTools forwards the platform-stamped credential-surface
	// tool restrictions from PollWorkItem onto the runner's QueuedWork.
	// Consumed by runner/spec_translation.go (already wired via 70bf4c0)
	// — this field closes the daemon→runner wire-shape gap.
	// Mirror of the v0.9.3 SystemPromptOverride fix.
	DisallowedTools []string `json:"disallowedTools,omitempty"`

	// ── WS5 agent-card → runner fidelity fields ─────────────────────────
	//
	// AllowedTools, McpServers, and Skills forward the resolved agent card's
	// tool-allowlist, MCP servers, and inline skills from PollWorkItem onto
	// the runner's QueuedWork. The daemon does not interpret them — opaque
	// forwarders, same pattern as DisallowedTools / SystemPromptOverride.
	// McpServers/Skills use the daemon-local PollMCPServer / PollSkill mirrors
	// so the daemon stays free of the runner/prompt/agent packages.

	// AllowedTools forwards the agent-card tool allowlist. When non-empty the
	// runner uses it verbatim (card is authoritative); when empty the runner
	// imposes no allow list of its own. Consumed by runner/spec_translation.go.
	AllowedTools []string `json:"allowedTools,omitempty"`

	// McpServers forwards the agent-card MCP server set. The runner appends
	// these to its per-session default MCP set (the platform HTTP gate is
	// always retained; dedup by name, default wins). Consumed by runner/loop.go.
	McpServers []PollMCPServer `json:"mcpServers,omitempty"`

	// Skills forwards the agent-card inline skill set. The runner folds each
	// skill body into SkillAppend after kit skills and unions their
	// disallowedTools into the disallowed set. Consumed by runner/loop.go.
	Skills []PollSkill `json:"skills,omitempty"`

	// MemoryBlock forwards the dispatch-time agent-memory context from
	// PollWorkItem onto the runner's QueuedWork (Wave 3 memory-inject v1).
	// Consumed by prompt/builder.go, which appends it to the system prompt.
	// Mirror of the SystemPromptOverride / DisallowedTools wire-shape
	// forwarders — closes the daemon→runner gap so the platform's emit is
	// not dropped by the strict JSON decoder.
	MemoryBlock string `json:"memoryBlock,omitempty"`

	// CoordinationGuidance forwards the optional control-plane guidance block
	// from PollWorkItem onto the runner's QueuedWork. Consumed by
	// prompt/builder.go, which renders it after the operating rules.
	CoordinationGuidance string `json:"coordinationGuidance,omitempty"`

	// ── Interactive run-mode fields (Wave 2 donmai wire-plumbing) ─
	//
	// Mode forwards the run-mode discriminant from PollWorkItem onto the
	// runner's QueuedWork. "" / absent = headless (unchanged behaviour),
	// "interview" = non-terminating inject-driven loop, and "interactive" =
	// live PTY session. The daemon does not interpret this value — opaque
	// forwarder only (same pattern as
	// SystemPromptOverride / Kits / DisallowedTools).
	Mode string `json:"mode,omitempty"`

	// InitialPrompt forwards the optional first terminal input for a
	// mode:"interactive" session. It stays opaque through the daemon and is
	// never incorporated into headless or interview prompt builders.
	InitialPrompt string `json:"initialPrompt,omitempty"`

	// RecordingEnabled forwards the platform's host-side recording policy
	// decision from PollWorkItem onto the runner's QueuedWork. nil/absent
	// defaults to allowed (mixed-version-safe); explicit false/true is the
	// platform's decision to disable/allow the on-disk asciinema-v2 cast for
	// this interactive session. Opaque forwarder only — same pattern as
	// Mode / InitialPrompt.
	RecordingEnabled *bool `json:"recordingEnabled,omitempty"`

	// Attendance forwards PollWorkItem.Attendance onto the runner's
	// QueuedWork. Opaque forwarder only.
	Attendance agent.Attendance `json:"attendance,omitempty"`

	// ContinuePullRequest forwards the named pull request to continue from
	// PollWorkItem onto the runner's QueuedWork. nil/absent preserves
	// today's new-PR behaviour. Opaque forwarder only.
	ContinuePullRequest *PollContinuePullRequest `json:"continuePullRequest,omitempty"`

	// Delivery forwards the dispatch-declared delivery policy from
	// PollWorkItem onto the runner's QueuedWork. nil/absent preserves
	// today's behaviour (a draft is undelivered, merges alone do not
	// deliver). Opaque forwarder only — same pattern as
	// ContinuePullRequest above.
	Delivery *PollDeliveryPolicy `json:"delivery,omitempty"`

	// InterviewBudget forwards the per-interview wall-clock + idle-grace
	// budget from PollWorkItem onto the runner's QueuedWork. nil/absent
	// is safe and backward-compatible. Opaque forwarder only.
	InterviewBudget *PollInterviewBudget `json:"interviewBudget,omitempty"`

	// InterviewDefinition forwards the compiled interview definition JSON
	// from PollWorkItem onto the runner's QueuedWork. The daemon does not
	// parse it — opaque forwarder only.
	InterviewDefinition json.RawMessage `json:"interviewDefinition,omitempty"`

	// TerminalWorkareaLease forwards the optional provider-neutral retention
	// request. The daemon does not interpret it; the runner validates the finite
	// policy before using it. Nil preserves immediate teardown.
	TerminalWorkareaLease *workarea.TerminalLeaseRequest `json:"terminalWorkareaLease,omitempty"`

	// Capabilities carries the daemon-advertised worker capability flags for
	// this session (deterministic-landing, FD-3). The daemon stamps a flag
	// true only when it actually provides the corresponding adapter; the runner
	// reads them via runner.QueuedWork.Capabilities to gate adapter-dependent
	// behaviour (e.g. the merge-queue acceptance deferral). Absent/nil → every
	// capability is false, the mixed-version-safe default: an older daemon that
	// does not advertise capabilities, or one with no adapters, keeps the prior
	// behaviour. Forwarded opaquely; the daemon does not interpret the keys.
	Capabilities map[string]bool `json:"capabilities,omitempty"`

	// ProviderPolicy is the optional provider policy block, forwarded
	// verbatim. The runner parses it at launch; a malformed block fails the
	// launch. On receipted work the block also rides inside OperationalPayload
	// and the two must agree.
	ProviderPolicy json.RawMessage `json:"providerPolicy,omitempty"`

	// SeatBudget carries the per-seat resource budget the worker applies to
	// this session: the resolved share plus the mode. Stamped by the daemon
	// at dispatch from its live config (see PollItemToSessionDetail); the
	// runner reports what the seat actually got on the session result.
	// Nil means budgeting is off — the seat spawns exactly as before.
	SeatBudget *SessionSeatBudget `json:"seatBudget,omitempty"`

	// ── W3C trace-context correlation ────────────────────────────────────
	//
	// Platform dispatch stamps these opaquely per
	// src/lib/observability/trace-context.ts. Trace correlation only; never
	// authorization. Opaque forwarders.
	Traceparent      string `json:"traceparent,omitempty"`
	Tracestate       string `json:"tracestate,omitempty"`
	SessionStorageID string `json:"sessionStorageId,omitempty"`
	SessionPublicID  string `json:"sessionPublicId,omitempty"`
	TrackerSessionID string `json:"trackerSessionId,omitempty"`

	// DeferFailureTransition forwards the per-work opt-in from PollWorkItem
	// onto the runner's queued work. The runner skips the failure-side
	// tracker transition only for a provider-error failure with zero tool
	// calls, and records the deferral on the terminal result. Opaque
	// forwarder only — same pattern as the trace-context fields above.
	DeferFailureTransition bool `json:"deferFailureTransition,omitempty"`

	// State is the live daemon-projected lifecycle state for an in-flight
	// launching session (for example "preparing_workspace" while cloning or
	// running setup). Projected on read; omitted when not active.
	State SessionState `json:"state,omitempty"`

	// StatusReason qualifies State with an operator-facing reason (for example
	// "preparing workspace"). Projected on read; omitted when empty.
	StatusReason string `json:"statusReason,omitempty"`

	// WorkspacePrep carries bounded live workspace-preparation progress while
	// the session is preparing its workspace. Projected on read; nil otherwise.
	WorkspacePrep *SessionWorkspacePrepStatus `json:"workspacePrep,omitempty"`
}

// SessionResolvedProfile mirrors runner.ResolvedProfile but lives in
// the daemon package to avoid an import cycle (the daemon package must
// stay independent of the runner package — `donmai agent run` constructs
// its own runner from this opaque payload).
type SessionResolvedProfile struct {
	// Harness is the platform catalog's loop-driver attribute (e.g. "codex").
	// Forwarded opaquely; the daemon does not interpret it. The runner
	// reads it first and maps it onto the concrete provider impl.
	// Additive + omitempty: absent on every legacy dispatch (=> the runner
	// falls back to Provider/Runner). Round-tripped through the daemon's
	// SessionDetail wire shape.
	Harness string `json:"harness,omitempty"`

	// ServingHost is the resolved model-serving location. It stays a string in
	// the daemon mirror so this wire package does not import the agent package.
	ServingHost string `json:"servingHost,omitempty"`

	// CredentialRequirements carries ordered groups of environment-variable
	// names. It is metadata only; credential values never enter the poll/detail
	// JSON path.
	CredentialRequirements []CredentialEnvRequirement `json:"credentialRequirements,omitempty"`

	Provider       string         `json:"provider,omitempty"`
	Runner         string         `json:"runner,omitempty"`
	Model          string         `json:"model,omitempty"`
	Effort         string         `json:"effort,omitempty"`
	CredentialID   string         `json:"credentialId,omitempty"`
	ProviderConfig map[string]any `json:"providerConfig,omitempty"`

	// Speed is the service-speed tier the control plane resolved
	// (standard | fast | ultrafast) and SpeedParam its provider wire
	// mapping (e.g. {"service_tier":"priority"}). Forwarded opaquely; the
	// runner reconciles them into agent.Spec.Speed / SpeedParam. Additive
	// + omitempty: absent on every dispatch without a configured speed.
	Speed      string         `json:"speed,omitempty"`
	SpeedParam map[string]any `json:"speedParam,omitempty"`

	// ContextWindow is the context-window size in tokens the control plane
	// resolved for this dispatch (e.g. 1_000_000 for a 1M-context model),
	// stamped as a top-level resolvedProfile field. The json name matches
	// agent.ModelDesc.ContextWindow; the field is deliberately NOT named
	// Context — that token means prompt/mention/parent context on the
	// adjacent wire types. Forwarded opaquely; the daemon does not interpret
	// it. detailToQueuedWork bridges it into the runner profile's
	// ProviderConfig under the same "contextWindow" key
	// runner.ResolvedModelProfile.ToResolvedProfile produces, so providers
	// read one key regardless of which wire field carried the value.
	// Additive + omitempty: absent (zero) on every legacy dispatch, which
	// preserves the model-default behaviour.
	ContextWindow int `json:"contextWindow,omitempty"`

	// MaxOutputTokens is the per-response output-token limit the control
	// plane resolved for this dispatch (the model catalog's max output),
	// stamped as a top-level resolvedProfile field beside ContextWindow.
	// Forwarded opaquely; detailToQueuedWork bridges it into the runner
	// profile's ProviderConfig under the "maxOutputTokens" key
	// runner.ResolvedModelProfile.ToResolvedProfile already produces, so a
	// harness reads one key whichever wire field carried the value. When
	// positive it wins over modelProfile.maxOutputTokens and over any
	// providerConfig.maxOutputTokens (runner.ReconcileResolvedProfile). It is
	// configuration, never a default: absent (zero) on every dispatch that
	// does not carry it, and a harness then applies no output limit of its
	// own — or, where the serving protocol cannot omit one, refuses the
	// session with a configuration error.
	MaxOutputTokens int `json:"maxOutputTokens,omitempty"`

	// Endpoint is the complete secret-free serving/auth projection selected at
	// admission. Receipt-bearing work must carry it explicitly; the runner does
	// not reconstruct an endpoint identity from ambient CLI or host defaults.
	Endpoint *SessionEndpointBinding `json:"endpoint,omitempty"`

	// AuthMode is the credential auth mode the platform resolved for this
	// session: "byok" | "metered" | "shared" | "host-session" | "local".
	// Used by the daemon's credential injection hook to decide whether a
	// missing snapshot is a fail-closed condition (byok/metered/shared) or
	// a safe fail-open (host-session/local). Absent on legacy dispatches
	// that predate the Phase-1 snapshot enrichment; the hook treats absence
	// as fail-open for backward compatibility.
	AuthMode string `json:"authMode,omitempty"`

	// ── P3 narrow-only gate inputs (ADR-2026-06-06 §5.3) ─────────────────
	//
	// These are the values a closed-source embedder's fail-closed gate (S3) hands to
	// access.ResolveMachineCell, one step before the credential hop. The
	// daemon does NOT enforce here — it only carries them through onto the
	// SessionSpec so the embedder's OnPreSpawn closure can read them. All
	// additive + omitempty; absent on every pre-P3 dispatch (=> identity).

	// Company is the endpoint company key (the SPEAK-axis cell identity,
	// e.g. "anthropic"). Stamped by the platform at dispatch alongside the
	// resolved model. The gate uses it as the matrix company-row key.
	Company string `json:"company,omitempty"`

	// PlatformAllowed is the CLOSED set of auth modes the platform already
	// narrowed against org∩project at dispatch — the immutable CEILING the
	// machine gate may only SUBTRACT from. Carried faithfully (same set the
	// platform stamps); the daemon never edits it. Absent/empty on pre-P3
	// dispatches; the gate (S3) treats it as the ceiling.
	PlatformAllowed []access.AuthMode `json:"platformAllowed,omitempty"`
}

// SessionUnitPrices mirrors agent.UnitPrices without importing the agent
// package (this wire package stays agent-free). Per-token prices in USD
// per million tokens; nil means no prices are bound.
type SessionUnitPrices struct {
	Input      float64 `json:"input,omitempty"`
	Output     float64 `json:"output,omitempty"`
	CacheRead  float64 `json:"cacheRead,omitempty"`
	CacheWrite float64 `json:"cacheWrite,omitempty"`
}

// SessionEndpointBinding mirrors agent.EndpointBinding without credential
// values. String fields keep the daemon independent of the agent package while
// preserving every execution-cell axis across the poll/detail boundary.
type SessionEndpointBinding struct {
	Company string `json:"company"`
	Model   string `json:"model"`
	// BaseURL is the endpoint-driven harness's aggregator/base URL (the "same
	// protocol, different base URL" seam — e.g. a Host: direct binding onto an
	// OpenAI-compat aggregator reached over openai-chat). Additive; absent on
	// every dispatch that predates it, which is byte-identical to today's
	// behavior (mixed-version-safe both directions). When present it MUST pass
	// the fail-closed shape check the runner-path boundary applies
	// (agent.ValidateEndpointBindingBaseURL): an absolute http(s) URL with no
	// userinfo, https for any non-loopback host. Never carries credentials —
	// those stay off the wire on agent.EndpointBinding.Env (json:"-").
	BaseURL            string `json:"baseUrl,omitempty"`
	Protocol           string `json:"protocol"`
	Host               string `json:"host"`
	EndpointID         string `json:"endpointId"`
	EndpointOperator   string `json:"endpointOperator"`
	EndpointRevision   string `json:"endpointRevision"`
	ModelAuthor        string `json:"modelAuthor"`
	AuthBindingID      string `json:"authBindingId"`
	AuthAuthority      string `json:"authAuthority"`
	AuthCommercialMode string `json:"authCommercialMode"`
	AuthBindingScope   string `json:"authBindingScope"`
	AuthPortability    string `json:"authPortability"`
	AuthDelivery       string `json:"authDelivery"`
	Mechanism          string `json:"mechanism"`
	// UnitPrices carries optional per-token prices in USD per million
	// tokens, mirroring agent.UnitPrices. Nil means no prices are bound:
	// the runner reports cost as absent rather than zero. Additive +
	// omitempty; absent on every dispatch that predates it.
	UnitPrices *SessionUnitPrices `json:"unitPrices,omitempty"`
	// RoutingPreference carries an optional provider routing preference
	// (ordered candidate providers and an exclusive allow-list),
	// mirroring agent.RoutingPreference. Nil means no preference is
	// bound. Additive + omitempty; absent on every dispatch that
	// predates it.
	RoutingPreference *SessionRoutingPreference `json:"routingPreference,omitempty"`
}

// SessionRoutingPreference mirrors agent.RoutingPreference without
// importing the agent package (this wire package stays agent-free).
// Order lists candidate provider slugs in try order; Only lists the
// slugs exclusively allowed for the request.
type SessionRoutingPreference struct {
	Order []string `json:"order,omitempty"`
	Only  []string `json:"only,omitempty"`
}

// SessionModelProfile mirrors runner.ResolvedModelProfile but lives in
// the daemon package to avoid an import cycle. It carries the richer
// fully-rendered model-profile the platform resolves via the three-axis
// workType + model-profile routing algorithm
// (ADR-2026-05-12-worktype-and-model-profile-routing). The daemon
// forwards it opaquely; `donmai agent run` bridges it into
// runner.ResolvedModelProfile via detailToQueuedWork.
type SessionModelProfile struct {
	// ID is the model_profile row UUID (e.g. "mp_01jt5...").
	ID string `json:"id"`

	// ProviderID is the canonical provider family (e.g. "claude", "codex",
	// "gemini", "ollama").
	ProviderID string `json:"providerId"`

	// Harness is the loop-driver attribute the platform catalog models on
	// the model identity (e.g. "codex" for the Codex app-server loop).
	// When present it is AUTHORITATIVE for binary/provider selection in the
	// runner (it maps the harness token onto its concrete provider impl
	// regardless of ProviderID), mirroring SessionResolvedProfile.Harness.
	// Carried opaquely by the daemon and bridged into
	// runner.ResolvedModelProfile.Harness via detailToQueuedWork so the
	// modelProfile dispatch path produces the same harness-aware
	// ResolvedProfile the resolvedProfile path does. Absent today — the
	// platform writes only resolvedProfile — so this is defense-in-depth
	// for the day the platform populates modelProfile.
	Harness string `json:"harness,omitempty"`

	// Model is the model variant within the provider family.
	Model string `json:"model"`

	// Mode is the reasoning-effort/speed tier (e.g. "xhigh").
	Mode string `json:"mode,omitempty"`

	// Context is the context-window size in tokens required for this
	// dispatch. Zero means "use the model default".
	Context int `json:"context,omitempty"`

	// MaxOutputTokens is the per-response output-token budget. Zero
	// means "use the model default".
	MaxOutputTokens int `json:"maxOutputTokens,omitempty"`
}

// sessionDetailStore holds the per-session payloads the daemon hands
// to spawned `donmai agent run` processes. Concurrent-safe; the spawner
// writes on AcceptWork and the HTTP server reads on
// /api/daemon/sessions/<id>.
//
// Reservation and publication are split so an accept never publishes a
// struct it is still mutating: Reserve installs an invisible ownership
// marker (no detail is visible yet), the accept builds its private detail
// copy, then Publish atomically installs the completed copy. A contender
// that loses the reservation never touches the durable receipt, and
// readers never observe a half-built struct. All stored and returned
// details are copies — the store never aliases a caller-owned pointer and
// never hands out its live pointer — so the runtime-token refresher and
// the HTTP/detail readers cannot race the accept path.
type sessionDetailStore struct {
	mu             sync.RWMutex
	details        map[string]*SessionDetail
	generations    map[string]uint64
	nextGeneration uint64
	// readTokens holds the per-session read credential minted at accept
	// time. It authorizes exactly one route — the session-detail GET for
	// the session named beside it — and is never served on any response.
	readTokens map[string]string
	// reserved holds invisible session reservations installed by Reserve
	// and consumed by Publish or DeleteIfOwner. A reserved id has no
	// visible detail yet: Get reports it absent until Publish installs
	// the completed copy. The reservation carries the latest known
	// worker credentials so a runtime-token refresh that lands during
	// the accept window is not lost when the completed detail publishes.
	reserved map[string]*pendingSessionReservation
	// readTokenDigests holds the SHA-256 of the read credential for a
	// session this daemon generation did NOT accept but re-adopted after a
	// restart (see restoreAdopted). The raw token lives only in the
	// runner's memory; the launching generation persisted its digest beside
	// the session record, which is enough to authenticate the runner's
	// reads and useless for minting one.
	readTokenDigests map[string][sha256.Size]byte
	// restored marks the details reinstalled by restoreAdopted, keyed by
	// session id. The value reports whether the entry still awaits this
	// daemon's worker identity (adopted before the daemon registered).
	restored map[string]bool
	// credentialRotations records the latest runtime-credential rotation
	// applied for each superseded worker id (prevWorkerID -> latest
	// {workerID, authToken}). UpdateRuntimeCredentials writes here even when
	// no entry matched so an adopted session restored concurrently with a
	// refresh picks up the rotated credentials under s.mu.
	credentialRotations map[string]credentialRotation
	rotationSeq         uint64
	// primaryIdentity records the latest worker identity stamped by
	// stampAwaitingIdentity (and kept current when UpdateRuntimeCredentials
	// rotates that identity), so an adopted session that started restoring
	// before registration completed still receives the daemon's identity
	// under s.mu instead of remaining awaiting.
	primaryIdentity credentialRotation
}

// maxTrackedCredentialRotations bounds sessionDetailStore.credentialRotations.
// Credential refreshes are infrequent, so a small fixed cap prevents unbounded
// growth across long-lived daemons while retaining any rotation chain that can
// overlap an in-flight adoption.
const maxTrackedCredentialRotations = 256

type credentialRotation struct {
	workerID  string
	authToken string
	seq       uint64
}

// pendingSessionReservation is the invisible ownership marker Reserve
// installs. It names the accepting generation and the latest worker
// credentials observed for it, whether stamped at reserve time or applied
// later by UpdateRuntimeCredentials while the accept is still building
// its private detail copy.

type sessionDetailLease struct {
	sessionID  string
	generation uint64
}

type pendingSessionReservation struct {
	generation uint64
	workerID   string
	authToken  string
}

// newSessionDetailStore returns an empty store.
func newSessionDetailStore() *sessionDetailStore {
	return &sessionDetailStore{
		details:     make(map[string]*SessionDetail),
		generations: make(map[string]uint64),
		readTokens:  make(map[string]string),
		reserved:    make(map[string]*pendingSessionReservation),
	}
}

// Set stores a copy of the detail under d.SessionID. Overwrites any prior entry.
// Runtime admission uses Reserve/Publish instead so a retry cannot replace an
// already-running session's detail and readers never observe a half-built
// struct. Like StoreIfAbsent, Set mints the
// per-session read credential when the session names none yet, so a
// detail installed through this path never serves its credentials to the
// operator token while leaving the spawned worker with no credential of
// its own.
func (s *sessionDetailStore) Set(d *SessionDetail) {
	if d == nil || d.SessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *d
	s.details[d.SessionID] = &cp
	s.generations[d.SessionID] = s.nextGenerationLocked()
	if s.reserved != nil {
		delete(s.reserved, d.SessionID)
	}
	if s.readTokens == nil {
		s.readTokens = make(map[string]string)
	}
	// Mint the read credential for this installation, keeping an
	// existing one: an overwrite must not invalidate a credential a
	// live worker already holds, and a session that never named one
	// must not stay credential-free (see Set's doc comment).
	if _, ok := s.readTokens[d.SessionID]; !ok {
		if tok := mintSessionReadToken(); tok != "" {
			s.readTokens[d.SessionID] = tok
		}
	}
}

// Reserve installs an invisible ownership marker for sessionID without
// publishing any detail. The accept path reserves before compiling or
// publishing its receipt and holds the lease through spawn, so a contender
// that loses the reservation returns before touching the durable receipt.
// The returned lease identifies this exact reservation so a failed attempt
// can roll itself back without deleting a later generation. A reserved id
// stays invisible to Get until Publish installs the completed copy.
func (s *sessionDetailStore) Reserve(sessionID, workerID, authToken string) (sessionDetailLease, bool) {
	if sessionID == "" {
		return sessionDetailLease{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.details[sessionID]; exists {
		return sessionDetailLease{}, false
	}
	if s.reserved != nil {
		if _, exists := s.reserved[sessionID]; exists {
			return sessionDetailLease{}, false
		}
	} else {
		s.reserved = make(map[string]*pendingSessionReservation)
	}
	generation := s.nextGenerationLocked()
	s.reserved[sessionID] = &pendingSessionReservation{generation: generation, workerID: workerID, authToken: authToken}
	if s.readTokens == nil {
		s.readTokens = make(map[string]string)
	}
	// Mint the per-session read credential at reservation time so the
	// spawner can state it in the worker environment once the completed
	// detail publishes. A retry that finds the id already owned keeps
	// the first token, so at most one live credential ever names this
	// session generation.
	if _, ok := s.readTokens[sessionID]; !ok {
		if tok := mintSessionReadToken(); tok != "" {
			s.readTokens[sessionID] = tok
		}
	}
	return sessionDetailLease{sessionID: sessionID, generation: generation}, true
}

// Publish atomically installs the completed detail for a reservation
// previously installed by Reserve. The store keeps a copy so the caller
// cannot mutate the published value after publication, and readers
// observe either the absent id or the fully built detail — never a
// half-mutated struct. Any credential refresh that landed on the
// reservation while the accept was building its private copy is folded
// into the published value so it is not lost. Reports false when the
// lease does not own the reservation (stale rollback or a later
// generation already published).
func (s *sessionDetailStore) Publish(lease sessionDetailLease, d *SessionDetail) bool {
	if d == nil || lease.sessionID == "" || lease.generation == 0 {
		return false
	}
	if d.SessionID != lease.sessionID {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, ok := s.reserved[lease.sessionID]
	if !ok || pending == nil || pending.generation != lease.generation {
		return false
	}
	if _, exists := s.details[lease.sessionID]; exists {
		return false
	}
	cp := *d
	cp.RunPublishedAt = time.Now()
	// Fold in the latest credentials observed on the reservation. The
	// private copy may predate a refresh that arrived mid-accept; the
	// reservation holds the newest values under the same lock.
	cp.WorkerID = pending.workerID
	cp.AuthToken = pending.authToken
	s.details[lease.sessionID] = &cp
	s.generations[lease.sessionID] = lease.generation
	delete(s.reserved, lease.sessionID)
	return true
}

// StoreIfAbsent installs a copy of d only when its session id is not already owned. The
// returned lease identifies this exact installation so a failed attempt can
// roll itself back without deleting a later generation. A reserved id counts
// as owned so a direct install cannot slip in beside an in-flight accept.
func (s *sessionDetailStore) StoreIfAbsent(d *SessionDetail) (sessionDetailLease, bool) {
	if d == nil || d.SessionID == "" {
		return sessionDetailLease{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.details[d.SessionID]; exists {
		return sessionDetailLease{}, false
	}
	if s.reserved != nil {
		if _, exists := s.reserved[d.SessionID]; exists {
			return sessionDetailLease{}, false
		}
	}
	generation := s.nextGenerationLocked()
	cp := *d
	s.details[d.SessionID] = &cp
	s.generations[d.SessionID] = generation
	if s.readTokens == nil {
		s.readTokens = make(map[string]string)
	}
	// Mint the per-session read credential exactly once per installation.
	// A retry that finds the id already owned keeps the first token, so at
	// most one live credential ever names this session generation.
	if _, ok := s.readTokens[d.SessionID]; !ok {
		if tok := mintSessionReadToken(); tok != "" {
			s.readTokens[d.SessionID] = tok
		}
	}
	return sessionDetailLease{sessionID: d.SessionID, generation: generation}, true
}

func (s *sessionDetailStore) nextGenerationLocked() uint64 {
	s.nextGeneration++
	if s.nextGeneration == 0 {
		s.nextGeneration++
	}
	return s.nextGeneration
}

// Get returns a copy of the detail for the given session id, or (nil, false)
// when absent. The copy is made under the store lock so a concurrent
// UpdateRuntimeCredentials cannot race a reader dereferencing the returned
// value: callers own the copy and must not expect mutations to reach the
// store. A reserved-but-unpublished id reports absent — readers observe
// either nothing or the fully built detail, never a half-mutated struct.
func (s *sessionDetailStore) Get(id string) (*SessionDetail, bool) {
	if id == "" {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	detail, ok := s.details[id]
	if !ok || detail == nil {
		return nil, false
	}
	cp := *detail
	return &cp, true
}

// UpdateRuntimeCredentials refreshes the worker credentials exposed to the
// active child processes of ONE worker identity via /api/daemon/sessions/<id>.
// The daemon calls this after a runtime-token refresh so long-running children
// do not keep presenting an expired bearer token.
//
// The update is SCOPED to prevWorkerID: only details whose WorkerID matches it
// are touched, and that scope is the whole point of this signature. A single
// daemon process can serve SEVERAL worker identities at once — a host admitted
// to more than one organisation registers once per organisation, and an
// embedding binary drives a credential refresher per identity while every
// identity's sessions land in this one store. An unscoped sweep lets identity
// A's hourly refresh stamp A's bearer onto identity B's sessions; B's children
// then present the wrong identity's token on every subsequent platform call
// and are correctly rejected for the rest of their lives.
//
// prevWorkerID is the identity the sessions were claimed under, which is not
// necessarily the identity they end up on: a refresh that had to fall back to
// a full re-registration returns a NEW workerID, and re-stamping those rows
// onto it is exactly how a re-registered identity keeps its own children
// alive. When the refresh preserved the identity, prevWorkerID == workerID and
// only the token moves.
//
// An empty prevWorkerID updates nothing, and a detail stored without a
// WorkerID is never adopted by any refresh: nothing attributes it to the
// refreshing identity, and guessing is the defect this scope exists to
// prevent. Reports how many details were updated.
func (s *sessionDetailStore) UpdateRuntimeCredentials(prevWorkerID, workerID, authToken string) int {
	if prevWorkerID == "" || (workerID == "" && authToken == "") {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCredentialRotationLocked(prevWorkerID, workerID, authToken)
	updated := 0
	// Reservations carry the latest credentials so a refresh that lands
	// mid-accept is folded into the published detail instead of lost.
	// The reservation update is sequenced under the same lock as the
	// publish that consumes it, so the accept's private copy never races
	// the refresher.
	for _, pending := range s.reserved {
		if pending == nil || pending.workerID != prevWorkerID {
			continue
		}
		if workerID != "" {
			pending.workerID = workerID
		}
		if authToken != "" {
			pending.authToken = authToken
		}
		updated++
	}
	for _, d := range s.details {
		if d == nil || d.WorkerID != prevWorkerID {
			continue
		}
		if workerID != "" {
			d.WorkerID = workerID
		}
		if authToken != "" {
			d.AuthToken = authToken
		}
		updated++
	}
	return updated
}

// recordCredentialRotationLocked records the latest runtime-credential
// rotation for prevWorkerID so an adopted session whose detail is inserted
// after this refresh still receives the rotated credentials. Caller holds s.mu.
func (s *sessionDetailStore) recordCredentialRotationLocked(prevWorkerID, workerID, authToken string) {
	if s.credentialRotations == nil {
		s.credentialRotations = make(map[string]credentialRotation)
	}
	s.rotationSeq++
	next := credentialRotation{
		workerID:  workerID,
		authToken: authToken,
		seq:       s.rotationSeq,
	}
	if prev, ok := s.credentialRotations[prevWorkerID]; ok {
		if next.workerID == "" {
			next.workerID = prev.workerID
		}
		if next.authToken == "" && (prev.workerID == "" || prev.workerID == prevWorkerID) {
			next.authToken = prev.authToken
		}
	}
	s.credentialRotations[prevWorkerID] = next

	// If the refresh moved onto an identity that was previously superseded,
	// replace or clear that old outgoing edge so replaying rotations never
	// cycles back to a retired identity.
	if workerID != "" && workerID != prevWorkerID {
		if _, hadOutgoing := s.credentialRotations[workerID]; hadOutgoing {
			if authToken != "" {
				s.rotationSeq++
				s.credentialRotations[workerID] = credentialRotation{
					workerID:  workerID,
					authToken: authToken,
					seq:       s.rotationSeq,
				}
			} else {
				delete(s.credentialRotations, workerID)
			}
		}
	}

	// Keep the recorded primary identity current when a refresh rotates it so
	// an awaiting adoption that finishes after registration plus subsequent
	// refreshes still receives the latest identity.
	if s.primaryIdentity.workerID != "" && s.primaryIdentity.workerID == prevWorkerID {
		if workerID != "" {
			s.primaryIdentity.workerID = workerID
		}
		if authToken != "" {
			s.primaryIdentity.authToken = authToken
		}
	}

	for len(s.credentialRotations) > maxTrackedCredentialRotations {
		var (
			oldestKey string
			oldestSeq uint64
			first     = true
		)
		for k, v := range s.credentialRotations {
			if first || v.seq < oldestSeq {
				oldestKey = k
				oldestSeq = v.seq
				first = false
			}
		}
		delete(s.credentialRotations, oldestKey)
	}
}

// applyCredentialRotationLocked advances d along any recorded runtime-credential
// rotations starting from d.WorkerID. Caller holds s.mu.
func (s *sessionDetailStore) applyCredentialRotationLocked(d *SessionDetail) {
	if d == nil || d.WorkerID == "" || len(s.credentialRotations) == 0 {
		return
	}
	limit := len(s.credentialRotations)
	for range limit {
		rot, ok := s.credentialRotations[d.WorkerID]
		if !ok {
			return
		}
		prev := d.WorkerID
		if rot.workerID != "" {
			d.WorkerID = rot.workerID
		}
		if rot.authToken != "" {
			d.AuthToken = rot.authToken
		}
		if d.WorkerID == prev {
			return
		}
	}
}

// Delete removes the detail for the given session id (idempotent).
// Called by the daemon when a session terminates so stale auth tokens
// don't linger in memory. It also clears any lingering reservation for
// the id so a terminated session never blocks a later generation.
func (s *sessionDetailStore) Delete(id string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.details, id)
	delete(s.generations, id)
	if s.reserved != nil {
		delete(s.reserved, id)
	}
	// The read credential dies with the detail it names: a terminated
	// session's credential must not outlive the session.
	delete(s.readTokens, id)
	delete(s.readTokenDigests, id)
	delete(s.restored, id)
}

// DeleteIfOwner removes only the generation installed by lease. It is the
// rollback path for a rejected spawn attempt; a stale rollback must never
// remove a detail installed by a later attempt for the same session id. It
// removes either the invisible reservation (accept failed before Publish)
// or the published detail (accept failed after Publish) that carries the
// lease's generation.
func (s *sessionDetailStore) DeleteIfOwner(lease sessionDetailLease) bool {
	if lease.sessionID == "" || lease.generation == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reserved != nil {
		if pending, ok := s.reserved[lease.sessionID]; ok && pending != nil && pending.generation == lease.generation {
			delete(s.reserved, lease.sessionID)
			// Roll back the credential minted for this exact reservation
			// with it: a failed attempt must not leave a live credential
			// behind, and a later generation mints its own on reserve.
			// Only delete the token when no published detail still names
			// the id; a published detail keeps its own credential.
			if _, exists := s.details[lease.sessionID]; !exists {
				delete(s.readTokens, lease.sessionID)
			}
			return true
		}
	}
	if _, ok := s.details[lease.sessionID]; !ok || s.generations[lease.sessionID] != lease.generation {
		return false
	}
	delete(s.details, lease.sessionID)
	delete(s.generations, lease.sessionID)
	if s.reserved != nil {
		delete(s.reserved, lease.sessionID)
	}
	// Roll back the credential minted for this exact installation with it:
	// a failed attempt must not leave a live credential behind, and a
	// later generation mints its own on install.
	delete(s.readTokens, lease.sessionID)
	return true
}

// leaseOf returns the lease of id's published detail.
func (s *sessionDetailStore) leaseOf(id string) (sessionDetailLease, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, ok := s.details[id]; !ok {
		return sessionDetailLease{}, false
	}
	return sessionDetailLease{sessionID: id, generation: s.generations[id]}, true
}

// Len reports the number of currently-tracked sessions. Useful for
// dashboards + tests.
func (s *sessionDetailStore) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.details)
}

// readTokenFor returns the per-session read credential minted for id, or
// ("", false) when the session is unknown. The token authorizes exactly
// one route — the session-detail GET for id — and is minted at accept
// time, rotated never, and deleted with the detail it names.
func (s *sessionDetailStore) readTokenFor(id string) (string, bool) {
	if id == "" {
		return "", false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	tok, ok := s.readTokens[id]
	if !ok || tok == "" {
		return "", false
	}
	return tok, true
}

// verifySessionReadToken reports whether bearer is the live read
// credential for id. Comparison is constant-time; an empty bearer never
// matches, even against an empty stored value.
func (s *sessionDetailStore) verifySessionReadToken(id, bearer string) bool {
	if id == "" || bearer == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	want, ok := s.readTokens[id]
	if !ok || want == "" {
		// A re-adopted session's credential is known only by digest.
		digest, restored := s.readTokenDigests[id]
		if !restored {
			return false
		}
		got := sha256.Sum256([]byte(bearer))
		return subtle.ConstantTimeCompare(got[:], digest[:]) == 1
	}
	return subtle.ConstantTimeCompare([]byte(bearer), []byte(want)) == 1
}

// redactSessionDetail returns a copy of d with every credential field
// cleared. The redacted copy answers unauthenticated operator reads
// (dashboard, CLI status, diagnostics) while the stored original keeps
// serving credentialed holders. Every field that can carry a bearer or
// equivalent authenticator belongs here; adding a credential field to
// SessionDetail without adding it here re-opens the route this exists
// to close.
func redactSessionDetail(d *SessionDetail) *SessionDetail {
	if d == nil {
		return nil
	}
	out := *d
	out.AuthToken = ""
	out.McpAuthToken = ""
	out.McpAuthTokenExpiresAt = ""
	// The stated token path answers the same credentialed read as the
	// runtime credentials: it names the host file the seat confinement
	// denies, so a credential-free local read must not carry it.
	out.ControlTokenPath = ""
	// The redacted copy answers credential-free local reads, so the
	// operator-configured repository URL is served userinfo-redacted: a
	// user:token@ authority would otherwise be readable by anything on
	// the box. The stored original keeps the functional URL the worker
	// clones from; credentialed reads serve it untouched.
	out.Repository = redactRepositoryURL(out.Repository)
	// The operational payload is the canonical projection of the raw poll
	// item (executioncell.ProjectOperationalPayload), so it repeats every
	// credential the item carried, mcpAuthToken included. Only the worker's
	// admission-digest check reads it, and that read is credentialed.
	out.OperationalPayload = nil
	out.McpServers = redactMCPServers(d.McpServers)
	out.RepositoryDeclaration = redactRepositoryDeclaration(d.RepositoryDeclaration)
	// WorkspacePrep carries live preparation progress metadata; drop it from
	// credential-free redacted detail reads while keeping State and StatusReason.
	out.WorkspacePrep = nil
	return &out
}

// redactRepositoryDeclaration returns a copy of d with embedded
// credentials dropped from every declared repository source URL. The
// declaration type's own contract says sources are ephemeral provision
// input that must not be copied into stored records; the credential-free
// detail projection honors that here, at the serving boundary, so a
// user:token@ authority never reaches an unauthenticated local read.
// The stored original is never rewritten: credentialed reads keep the
// functional URLs the provisioner clones from.
func redactRepositoryDeclaration(d *workarea.RepositoryDeclarationV1) *workarea.RepositoryDeclarationV1 {
	if d == nil {
		return nil
	}
	out := *d
	if d.Repositories != nil {
		out.Repositories = make([]workarea.DeclaredRepositoryV1, len(d.Repositories))
		copy(out.Repositories, d.Repositories)
		for i := range out.Repositories {
			out.Repositories[i].Source.Repository = redactRepositoryURL(out.Repositories[i].Source.Repository)
		}
	}
	return &out
}

// redactMCPServers keeps only each agent-card MCP server's name and
// transport. The card forwards its servers verbatim, so headers, env,
// args, command, and URL are where a server's own credential lives.
func redactMCPServers(servers []PollMCPServer) []PollMCPServer {
	if servers == nil {
		return nil
	}
	out := make([]PollMCPServer, len(servers))
	for i, server := range servers {
		out[i] = PollMCPServer{Name: server.Name, Type: server.Type}
	}
	return out
}
