package runner

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/executioncell"
	"github.com/RenseiAI/donmai/internal/interview"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/runtime/workarea"
)

// QueuedWork is the runner's input contract — the per-session payload
// the daemon hands to [Runner.Run]. It embeds the prompt package's
// [prompt.QueuedWork] (which carries the issue/identifier/context the
// prompt builder consumes) and adds the runner-specific knobs the
// orchestrator needs (resolved profile, branch, worker id).
//
// Wire shape: matches the platform Redis session payload at
// "agent:session:<id>" verbatim. F.1.1 §1 + the live payload observed
// during F.2.7 drive the field set.
type QueuedWork struct {
	prompt.QueuedWork

	RunPublishedAt time.Time `json:"runPublishedAt,omitzero"`

	// NativeResume, when set, continues a prior session's harness
	// conversation natively from the staged copy the host prepared
	// (ADR-2026-11-23, 2026-12-17 amendment). Nil is an ordinary spawn.
	NativeResume *agent.NativeResume `json:"nativeResume,omitempty"`

	// ResumeBriefing is the resume directive's briefing for a successor the
	// host runs lossy, when the claim carries no prompt of its own. The
	// runner makes it the user prompt of a headless session, and the first
	// user turn of an interactive one: a pointer to it on disk when it
	// exceeds the harness's launch-argument limit (briefingSeed), so a large
	// briefing never fails the spawn.
	ResumeBriefing string `json:"resumeBriefing,omitempty"`

	// ResumeHasPrompt records whether the first turn carries the new resume message.
	ResumeHasPrompt bool `json:"resumeHasPrompt,omitempty"`

	// Resume carries the daemon's resume admission outcome (including the
	// resolved workspace policy/outcome) for both native and lossy successors.
	// Nil on ordinary non-resumed sessions.
	Resume *conversation.ResumeOutcome `json:"resume,omitempty"`

	// toolLifecycleProfileID is trusted process selection. It is absent from
	// every session and operational-payload wire representation.
	toolLifecycleProfileID string

	// answerOnly is resolved locally after the turn, never from the wire.
	answerOnly bool

	// turnEnded, when set, sees every turn of a run once, however it ended
	// (consumeEventsWithin).
	turnEnded func(streamObservation)

	// runtimeTransport is derived solely from trusted registry configuration.
	runtimeTransport RuntimeTransportMode

	// ProviderPolicy is the optional provider policy block (version
	// "provider-policy/v1"). Raw until the runner parses it at launch; a
	// malformed block fails the launch. Absent means no policy.
	ProviderPolicy json.RawMessage `json:"providerPolicy,omitempty"`

	// providerPolicy is the parsed ProviderPolicy, set once at launch. Never
	// on the wire.
	providerPolicy *agent.ProviderPolicy

	// policyGate is the session's refusal reporter; nil without a block. It
	// is shared by pointer across copies of the QueuedWork.
	policyGate *policyGate

	// RepositoryDeclaration is emitted only after exact session-root-v1
	// negotiation. Nil preserves the legacy singular flat worktree path.
	RepositoryDeclaration *workarea.RepositoryDeclarationV1 `json:"repositoryDeclaration,omitempty"`
	WorkareaMode          string                            `json:"workareaMode,omitempty"`
	ParentWorkareaID      string                            `json:"parentWorkareaId,omitempty"`
	RepositoryFilter      *workarea.RepositoryFilter        `json:"repositoryFilter,omitempty"`
	CacheSeedID           string                            `json:"cacheSeedId,omitempty"`
	// PullRequest is the optional dispatched-pull-request record. Nil is
	// ordinary branch work; non-nil makes workarea provisioning fetch and
	// verify that pull request's head before the agent starts.
	PullRequest *workarea.PullRequestV1 `json:"pullRequest,omitempty"`
	// ContextPack is the optional versioned negotiated-document carrier.
	// Raw until the runner's closed decoder proves the version and shape.
	// Nil preserves legacy sessions without the carrier byte-for-byte.
	ContextPack json.RawMessage `json:"contextPack,omitempty"`
	// Env is the session-scoped operational environment carried by the trusted
	// work source. It is part of admission digest authority and is distinct from
	// daemon-local runtime bearers, which remain json:"-" below.
	Env map[string]string `json:"env,omitempty"`

	// AdmissionReceipt is the platform-produced, immutable execution-cell
	// admission evidence. The daemon forwards it opaquely; the runner's closed
	// decoder validates it before selecting a harness. Keeping the raw bytes at
	// the wire boundary prevents an intermediate mirror from silently accepting
	// or dropping fields from a newer contract version.
	AdmissionReceipt json.RawMessage `json:"admissionReceipt,omitempty"`

	// ClaimReceipt is required when AdmissionReceipt pins a claim-bound pool.
	// It remains raw until the runner's closed decoder proves that the claim is
	// a narrow-only transition to the effective host cell.
	ClaimReceipt json.RawMessage `json:"claimReceipt,omitempty"`

	// EffectiveCell is the secret-free runtime projection that the worker says
	// it will actually execute. Receipt-bearing work must supply it even for an
	// exact admission; inference from ambient provider, endpoint, auth, or host
	// state is forbidden.
	EffectiveCell json.RawMessage `json:"effectiveCell,omitempty"`

	ExecutionRuntimeBinding json.RawMessage `json:"executionRuntimeBinding,omitempty"`
	OperationalPayload      json.RawMessage `json:"operationalPayload,omitempty"`
	HostAdaptationReceipt   json.RawMessage `json:"hostAdaptationReceipt,omitempty"`

	// ResolvedProfile carries the model-profile knobs the platform
	// resolved before queueing this work. An explicit Harness is authoritative;
	// only the named legacy adapter may infer from Provider/Runner/defaults.
	ResolvedProfile ResolvedProfile `json:"resolvedProfile,omitempty"`

	// PermissionProfile is the platform-requested sandbox/approval posture for
	// this session (translateSpec's resolveSandboxLevel is the sole consumer).
	// Absent, empty, or PermissionProfileWorkspaceWrite all preserve the
	// runner's pre-field hardcoded behavior byte-for-byte: every spawned
	// agent.Spec carries agent.SandboxWorkspaceWrite regardless of this field.
	// PermissionProfileAutonomous requests agent.SandboxFullAccess instead — a
	// fully autonomous headless run has no approver present to answer the
	// sandbox-escalation review agent.SandboxWorkspaceWrite raises for git
	// operations that need repo network/metadata access (fetch,
	// cherry-pick), so those operations auto-reject under the default
	// posture. An unrecognized value is fail-safe, never fail-closed:
	// translateSpec logs a warning and falls back to workspace-write rather
	// than failing the spawn.
	//
	// Wire shape: "permissionProfile" (camelCase, omitempty). Mixed-version
	// safe — an older platform that never emits this field gets the
	// identical workspace-write behavior every prior release shipped.
	PermissionProfile PermissionProfile `json:"permissionProfile,omitempty"`

	// ExecutionSecurity is the session's stamped execution-security levels
	// (ADR-2026-09-27-execution-security-levels.md), read with the closed
	// decoder agent.ExecutionSecurity.UnmarshalJSON: an unknown version,
	// dimension or level fails the decode with execution_security_unresolvable
	// rather than being guessed. Nil is a work item without the section, which
	// reads as index 0 on every dimension. It is part of the operational
	// payload (and so of the admission digest) and of the prepared-harness
	// authority digest.
	//
	// Wire shape: "executionSecurity" (camelCase, omitempty).
	ExecutionSecurity *agent.ExecutionSecurity `json:"executionSecurity,omitempty"`

	// StartPermissionMode asks a human-controlled session to START in a
	// wider permission mode than the harness CLI's default. The only value
	// is [StartPermissionModeBypass]. Any other present value is refused
	// exactly as a malformed executionSecurity section is: the daemon's
	// pre-spawn check (agent.ExecutionSecurityFromOperationalPayload) and
	// this field's closed decoder both return the typed
	// execution_security_unresolvable refusal, which the daemon reports as a
	// terminal session failure instead of requeueing the work item. JSON
	// null reads as absent. It is a request, never a grant:
	// translateSpec honours it only for a human-controlled session whose
	// stamped toolApproval level is already "bypass", so it can never widen
	// what the execution-security levels allow. It is part of the
	// operational payload (and so of the admission digest).
	//
	// Wire shape: "startPermissionMode" (camelCase, omitempty). Absent is
	// the pre-field behaviour byte-for-byte: a human-controlled session
	// starts in the CLI default mode.
	StartPermissionMode StartPermissionMode `json:"startPermissionMode,omitempty"`

	// Branch is the working branch name the runner should use when
	// provisioning the worktree. Empty falls back to "agent/<sessionID>".
	Branch string `json:"branch,omitempty"`

	// WorkerID is the daemon worker that claimed this session. Used
	// for ownership probes inside the worktree retry loop and as the
	// {workerId} in the heartbeat refresh body. Required.
	WorkerID string `json:"workerId,omitempty"`

	// AuthToken is the worker's bearer token used for platform API
	// calls (heartbeat, result post). The daemon resolves this from
	// the registration store; the runner just forwards it.
	AuthToken string `json:"-"`

	// CoAuthorName and CoAuthorEmail carry optional commit credit supplied by
	// the work source. They travel together; absent values preserve bot-only credit.
	CoAuthorName  string `json:"coAuthorName,omitempty"`
	CoAuthorEmail string `json:"coAuthorEmail,omitempty"`

	// McpAuthToken is the platform-supplied bearer for the platform's
	// per-session MCP gateway, and for NOTHING else. AuthToken remains the
	// bearer for heartbeat, result-post, activity-post, and the session
	// preflight fetch; the two are not interchangeable in either direction.
	//
	// Empty means the platform minted none, which is a degraded mint: the
	// gateway is omitted and the condition is surfaced (see mcpGatewayBearer
	// and isMCPGatewayDegradedMint). The worker bearer is never substituted
	// for MCP calls.
	//
	// `json:"-"` mirrors AuthToken deliberately: QueuedWork is re-unmarshalled
	// from OperationalPayload and serialized onto other payloads, and a bearer
	// must not round-trip through those paths.
	McpAuthToken string `json:"-"`

	// McpAuthTokenExpiresAt is the RFC3339 UTC instant McpAuthToken stops being
	// accepted. ADVISORY ONLY — the runner logs it once at spawn so the cliff
	// is visible in advance, and never branches on it: it must not refuse a
	// spawn, shorten a session, or suppress the gateway. Excluded from JSON for
	// the same round-trip reason as the bearer it describes.
	McpAuthTokenExpiresAt string `json:"-"`

	// PlatformURL is the base URL of the platform (e.g.
	// "https://platform.example.com" or "http://127.0.0.1:3010"). The runner
	// forwards this to result.Poster + heartbeat.Pulser. Required.
	PlatformURL string `json:"-"`

	// TerminalWorkareaLease requests bounded retention of a successful workarea.
	// Nil keeps ordinary teardown except when a completed interactive session's
	// exact source publication cannot be proved; that path acquires the same
	// fixed lease locally before teardown can erase unpublished work.
	TerminalWorkareaLease *workarea.TerminalLeaseRequest `json:"terminalWorkareaLease,omitempty"`

	// Capabilities carries the daemon-advertised worker capability flags for
	// the session, threaded from the daemon's SessionDetail. A capability is
	// PRESENT-and-true only when the daemon explicitly advertises it; a missing
	// key reads false. The runner uses this to gate behaviour that depends on a
	// daemon-side adapter being available — e.g. CapabilityMergeQueue gates the
	// acceptance merge-queue deferral in post_session.go. Nil/absent → every
	// capability is false, which is the mixed-version-safe default (an older
	// daemon that does not advertise capabilities keeps the prior behaviour).
	Capabilities map[string]bool `json:"capabilities,omitempty"`

	// DeferFailureTransition opts this work item into deferring the
	// failure-side tracker transition when a failed attempt may be
	// retried on another endpoint. When true, a session that fails on a
	// provider error before any tool call leaves the tracker issue
	// untouched so a re-dispatch starts from the same state; the
	// skipped transition is recorded on the terminal result so the
	// control plane can complete or apply it later. False (including
	// every dispatch that predates this field) keeps the prior
	// behaviour: the failure-side transition fires as decided.
	//
	// Wire shape: "deferFailureTransition" (camelCase, omitempty).
	DeferFailureTransition bool `json:"deferFailureTransition,omitempty"`

	// SeatBudget carries the daemon's resolved per-seat resource budget for
	// this session: the share plus the mode. Threaded from the daemon's
	// SessionDetail. Nil means budgeting is off — the seat spawns exactly
	// as before. The runner applies the cooperative worker caps to the
	// harness environment and reports what the seat actually got on the
	// session result.
	SeatBudget *SeatBudget `json:"seatBudget,omitempty"`

	// RetainRecording suppresses the runner's end-of-session best-effort
	// deletion of an interactive session's on-disk asciinema-v2 cast. This is
	// a LOCAL OPERATOR decision only — it never rides the wire (json:"-") and
	// has no platform-side counterpart: QueuedWork.RecordingEnabled decides
	// whether the cast is written at all, while this field decides only
	// whether a standalone `donmai agent run --keep-recording` invocation
	// keeps the file the session already wrote. A platform-dispatched session
	// always gets cleanup regardless of this field — see
	// interactive_loop.go's dispatchInteractive.
	RetainRecording bool `json:"-"`
}

// Capability keys advertised by the daemon on QueuedWork.Capabilities. Kept as
// typed constants so the producer (daemon SessionDetail) and the consumer
// (runner post-session) agree on the wire string and a typo can't silently
// disable a capability gate.
const (
	// CapabilityMergeQueue is true when the daemon provides a merge-queue
	// adapter, so a passing acceptance session should DEFER its
	// Delivered → Accepted promotion to the merge worker rather than
	// transitioning the issue directly. Default false (no adapter today) —
	// the platform owns the merge gate via the gate.merge workflow node.
	CapabilityMergeQueue = "merge-queue"
	// CapabilitySpanIngest is true when the dispatch target accepts the
	// additive span batch contract. Missing/false keeps mixed-version workers
	// from posting to a server that has not shipped the ingest route yet.
	CapabilitySpanIngest = "llm-span-ingest"
	// CapabilityExecutionEventIngest is true when the dispatch target accepts
	// the strict journal-first normalized execution-event source contract.
	// Missing/false preserves mixed-version safety: no unknown ingest request
	// is emitted to a server that has not shipped the route.
	CapabilityExecutionEventIngest = "execution-event-ingest"
	// CapabilityExecutionSecurityReportIngest is true when the dispatch target
	// accepts the pre-spawn execution-security report on the preflight
	// registration route. Missing/false keeps the runner on the prior
	// behavior — it spawns stamped work without submitting the report — so a
	// controller that has not shipped the report contract never sees it.
	CapabilityExecutionSecurityReportIngest = "execution-security-report-ingest"
)

// hasCapability reports whether the daemon advertised the named capability as
// true. A nil map or a missing key returns false (mixed-version-safe default).
func (q *QueuedWork) hasCapability(name string) bool {
	if q.Capabilities == nil {
		return false
	}
	return q.Capabilities[name]
}

// PermissionProfile is the platform-requested sandbox/approval posture for a
// queued session. Two values are defined on the wire today; see
// [PermissionProfileWorkspaceWrite] and [PermissionProfileAutonomous]. Any
// other value (including one emitted by a platform newer than this runner)
// resolves through translateSpec's fail-safe fallback in
// resolveSandboxLevel (spec_translation.go): log a warning, use
// PermissionProfileWorkspaceWrite.
type PermissionProfile string

const (
	// PermissionProfileWorkspaceWrite is the runner's pre-field, hardcoded
	// default posture — see QueuedWork.PermissionProfile for exactly which
	// wire values resolve here.
	PermissionProfileWorkspaceWrite PermissionProfile = "workspace-write"

	// PermissionProfileAutonomous requests the full-access posture for a
	// fully autonomous headless run — see QueuedWork.PermissionProfile.
	PermissionProfileAutonomous PermissionProfile = "autonomous"
)

// StartPermissionMode is the permission mode a human-controlled session
// asks to start in — see QueuedWork.StartPermissionMode. The zero value is
// "no request".
type StartPermissionMode string

// StartPermissionModeBypass asks a human-controlled session to start in the
// harness's bypass (never-ask) permission mode. The wire literal is spelled
// once, in agent.StartPermissionModeBypass.
const StartPermissionModeBypass StartPermissionMode = agent.StartPermissionModeBypass

// UnmarshalJSON is the closed decoder for QueuedWork.startPermissionMode. It
// delegates to agent.ParseStartPermissionMode, the same decoder the daemon's
// pre-spawn check runs: JSON null reads as absent, and any other value that
// is not exactly "bypass" fails the decode with the typed
// execution_security_unresolvable refusal.
func (m *StartPermissionMode) UnmarshalJSON(raw []byte) error {
	value, err := agent.ParseStartPermissionMode(raw)
	if err != nil {
		return fmt.Errorf("startPermissionMode: %w", err)
	}
	*m = StartPermissionMode(value)
	return nil
}

// ResolvedProfile names the profile knobs the platform resolved for
// this session. Mirrors F.1.1 §4 ResolvedProfile shape.
//
// JSON tags follow the platform-side camelCase wire shape (consumed
// by the daemon poll handler).
type ResolvedProfile struct {
	// Harness is the loop-driver attribute the platform catalog models on
	// the model identity (e.g. "gemini-direct" or "ollama";
	// legacy wire aliases such as "native" and "raw" remain accepted).
	// When present it is AUTHORITATIVE for binary/provider selection: the
	// runner maps the harness token onto its concrete provider impl
	// regardless of the Provider value. Empty is handled only by the named legacy harness
	// adapter. A non-empty value never falls through to Provider, Runner, a
	// default, or posterior routing.
	Harness string `json:"harness,omitempty"`

	// Provider names the provider family that should run the session
	// (claude/codex/stub for v0.5.0). When empty, only the named legacy
	// harness adapter falls back to `Runner`, then to agent.ProviderClaude.
	// Superseded by Harness when Harness is non-empty.
	Provider agent.ProviderName `json:"provider,omitempty"`

	// Runner is the legacy field name some platform deployments use
	// for the same value. The runner reads Provider first and falls
	// back to Runner so an in-flight wire-shape transition does not
	// break dispatch.
	Runner string `json:"runner,omitempty"`

	// Model identifies the model variant within the provider family
	// (e.g. "claude-sonnet-4-5"). Empty falls back to the provider
	// default.
	Model string `json:"model,omitempty"`

	// Effort is the normalized reasoning-effort tier the provider
	// should pass through to its native knob. Honored by providers
	// with SupportsReasoningEffort=true.
	Effort agent.EffortLevel `json:"effort,omitempty"`

	// Speed is the normalized service-speed tier (standard | fast |
	// ultrafast) the control plane resolved. Forwarded into
	// agent.Spec.Speed; empty or standard sends nothing.
	Speed agent.SpeedLevel `json:"speed,omitempty"`

	// SpeedParam is the control plane's provider wire mapping for Speed
	// (e.g. {"service_tier":"priority"}). Forwarded into
	// agent.Spec.SpeedParam, where it overrides the harness's default
	// mapping.
	SpeedParam map[string]any `json:"speedParam,omitempty"`

	// CredentialID identifies the credential entry the daemon should
	// resolve into provider-native auth (e.g. ANTHROPIC_API_KEY) and
	// inject via Spec.Env.
	CredentialID string `json:"credentialId,omitempty"`

	// ProviderConfig carries provider-specific knobs from the matched
	// model profile. Forwarded into agent.Spec.ProviderConfig.
	ProviderConfig map[string]any `json:"providerConfig,omitempty"`

	// Endpoint is the resolved serving binding forwarded to agent.Spec.
	Endpoint *agent.EndpointBinding `json:"endpoint,omitempty"`

	// AuthMode is the auth mode the control plane resolved for this session,
	// taken from the session detail's resolved profile and forwarded to
	// agent.Spec.AuthMode. It is deliberately excluded from JSON ("-"): it is
	// never read from the operational payload, so the canonical payload
	// projection (and every admission digest over it) stays byte-identical.
	AuthMode agent.AuthMode `json:"-"`
}

// interactiveRunMode is the QueuedWork.Mode value that activates the
// PTY-hosted interactive-session dispatch path (spawn-under-PTY + outbound
// relay attach, interactive-attach-v1). It is a DISTINCT mode from
// interview.InterviewRunMode: the interview loop is a park-and-inject
// model turn-taking loop with no PTY, whereas interactive mode runs a real
// terminal under a pseudo-terminal and attaches a live byte stream. The
// two must never be conflated — interactive must not trip the interview
// branch or inherit its thinking-only tool lockdown. The platform emits
// this literal on the wire (opaquely forwarded by the daemon SessionDetail
// as QueuedWork.Mode); the runner and the prompt renderer (which suppresses
// the work-type user template for interactive sessions) are the consumers.
// Aliased to the canonical prompt.InteractiveRunMode so the wire literal is
// spelled exactly once.
const interactiveRunMode = prompt.InteractiveRunMode

// isInterview reports whether this QueuedWork runs the interactive
// interview loop rather than the one-shot headless path. The
// discriminant is the platform-frozen Mode value (CONTRACT-FREEZE §4 /
// internal/interview.InterviewRunMode). Anything else (including the empty
// string) is a normal headless run.
func (q *QueuedWork) isInterview() bool {
	return q.Mode == interview.InterviewRunMode
}

// isInteractive reports whether this QueuedWork runs the PTY-hosted
// interactive-session dispatch path (interactiveRunMode). It mirrors
// isInterview and is mutually exclusive with it: a Mode value matches at
// most one branch, so an interactive dispatch never enters the interview
// loop (nor vice versa). Anything unrecognised (including the empty
// string) falls through both to the normal headless path.
func (q *QueuedWork) isInteractive() bool {
	return q.Mode == interactiveRunMode
}

// Result is the terminal output of a [Runner.Run] call.
//
// Today it is a thin alias around [agent.Result] with the addition of
// runner-internal fields (StartedAt, FinishedAt) and a direct field
// echo of the platform-relevant identifiers so callers do not have to
// thread the QueuedWork through their result handler. Forward-compat:
// new runner-wave hooks can extend Result without touching the
// agent/types.go contract.
type Result struct {
	agent.Result

	retainForMove bool

	// HarnessRef is the independently admitted loop-driver identity. It is
	// distinct from Result.ProviderName, the legacy concrete registry key.
	HarnessRef *executioncell.HarnessRef `json:"harnessRef,omitempty"`

	// ResolverDecisions carries canonical explicit/default/legacy provenance
	// from the harness selector. The full admitted receipt remains upstream.
	ResolverDecisions []executioncell.ResolverDecision `json:"resolverDecisions,omitempty"`

	// AdmissionReceipt is populated on a local pre-spawn denial. It is the
	// canonical v1alpha1 denied receipt, never a runner-specific lookalike.
	AdmissionReceipt *executioncell.AdmissionReceipt `json:"admissionReceipt,omitempty"`

	// SessionID is the platform-side session UUID this result
	// belongs to. Echoed for caller convenience.
	SessionID string `json:"sessionId,omitempty"`

	// IssueIdentifier is the human-readable issue identifier (e.g.
	// "ENG-1459"). Echoed for log correlation.
	IssueIdentifier string `json:"issueIdentifier,omitempty"`

	// StartedAt is the unix-ms timestamp when [Runner.Run] entered
	// step 1 of the loop.
	StartedAt int64 `json:"startedAt,omitempty"`

	// FinishedAt is the unix-ms timestamp when [Runner.Run] returned
	// the Result (after teardown).
	FinishedAt int64 `json:"finishedAt,omitempty"`

	// SteeringTriggered reports whether tail-recovery stage 1 fired.
	SteeringTriggered bool `json:"steeringTriggered,omitempty"`

	// SteeringResumeFallback reports whether stage 1 delivered its
	// directive via the stop-and-resume fallback (Provider.Resume) rather
	// than Handle.Inject — true only when the live handle rejected the
	// inject as unsupported and the harness declared
	// Capabilities.SupportsSessionResume. See runner/steering.go.
	SteeringResumeFallback bool `json:"steeringResumeFallback,omitempty"`

	// PostSessionWarnings collects non-fatal warnings raised by the
	// post-session block — e.g. "Linear updateIssueStatus
	// failed: …" or "diagnostic comment post failed: …". These are
	// strictly observability — they do NOT change the session's
	// terminal Status. Surface them in operator dashboards so a
	// silently-failed transition is visible.
	PostSessionWarnings []string `json:"postSessionWarnings,omitempty"`

	// LinearStatusTransition records the result of the post-session
	// Linear status-update attempt. Empty when no
	// transition was attempted (non-result-sensitive type with no
	// mapping, or marker was unknown). Non-nil even on failure so the
	// caller can correlate dashboard signals to runner logs.
	LinearStatusTransition *LinearStatusTransition `json:"linearStatusTransition,omitempty"`

	// WorkClose is the run's `WORK_RESULT: close` request, when the agent
	// asked to close its work item. The session itself classifies as
	// FailureAgentBlocked (a deliberate decline) on every legacy path.
	WorkClose *WorkClose `json:"workClose,omitempty"`

	// StageStart and StageTransition record the stage transitions applied
	// for a work item that carries transitions (see stage_outcome.go): the
	// start transition, and the end-of-run outcome's. Nil otherwise.
	StageStart      *StageTransitionRecord `json:"stageStart,omitempty"`
	StageTransition *StageTransitionRecord `json:"stageTransition,omitempty"`

	// BudgetReport captures the per-stage budget enforcement record.
	// Non-nil
	// for every Run; the .Enforced flag distinguishes
	// stage-dispatched work (caps configured) from legacy work
	// (caps absent). When a cap was breached .CapBreached + .BreachDetail
	// surface the reason and Result.BudgetBreach carries it on the status
	// post; the session's Status is "failed" with
	// FailureMode=FailureBudgetExceeded, or "completed" when the work was
	// already delivered when the cap stopped the session.
	BudgetReport *BudgetReport `json:"budgetReport,omitempty"`

	// TerminalWorkareaLease is the exact four-field external projection attached
	// after the full descriptor and host-local path are durable.
	TerminalWorkareaLease *workarea.TerminalLeaseProjection `json:"terminalWorkareaLease,omitempty"`

	// TerminalArchiveReference is the separately versioned committed-archive
	// recovery reference, emitted only after the archive bytes and manifest
	// are committed and independently re-read. Nil when no archive committed
	// for this result; old receivers ignore the key.
	TerminalArchiveReference *workarea.TerminalArchiveReference `json:"terminalArchiveReference,omitempty"`

	// ContextPack is the sanitized negotiated-document diagnostic for the
	// pack materialized before the first executor turn. Nil when the work
	// item carried no carrier. It names only included paths, byte counts
	// and digests plus excluded paths with sanitized reasons; document
	// bytes never appear here.
	ContextPack *workarea.ContextPackReport `json:"contextPack,omitempty"`

	// manifestPrinted records that the envelope's Manifest was recovered
	// from a printed `Intended manifest:` block rather than read from the
	// manifest file on disk. A printed block is the tool-restricted
	// stage's backstop, not the agent's authoritative structured word, so
	// a later turn's anchored marker may raise it (reapplyTurnManifest)
	// while a file-backed manifest may only be lowered. Unexported:
	// runner-internal resolution state, never on the wire (encoding/json
	// ignores it, and the poster carries only the embedded agent.Result).
	manifestPrinted bool

	// Carry the resolved contract back to Run for stage transitions.
	answerOnly bool

	// messageDropped: the launch did not repeat the new message, so the run did
	// the stage's own work (launch_prompt.go, stage_retry.go).
	messageDropped bool

	// rejected: a turn of this answer printed a rejection, and no later turn
	// took it back (answerState.noteRejection).
	rejected bool

	// untouchedMissing: the only pull requests missing are for repositories
	// the session never changed.
	untouchedMissing bool

	// rescueTargets are the session's git checkouts, each with the commit it
	// was provisioned at. Run reads them before teardown to preserve any work
	// that exists nowhere else (see preserveUnpublishedWork).
	rescueTargets []rescueTarget

	// Output evidence survives summary replacement across follow-up turns.
	answered bool
	// An inconclusive commit check must retain the checkout even if a
	// subsequent Git read during teardown would succeed.
	commitUnknown bool

	// terminalTranscripts retains immutable, session-owned transcript
	// descriptors captured from the final live handle after its writers
	// stopped (see runLoop's deferred teardown). Defensive copy; never
	// read, opened, validated, or serialized. Unexported: runner-internal
	// state, never on the wire (encoding/json ignores it, and the poster
	// carries only the embedded agent.Result).
	terminalTranscripts []agent.TerminalTranscriptDescriptor
}

// LinearStatusTransition records the runner's post-session attempt to
// transition the Linear issue's workflow state. Built from
// resolveTargetStatus and the UpdateIssueStatus call result.
type LinearStatusTransition struct {
	// WorkType is the agent work type the decision was made for.
	WorkType string `json:"workType,omitempty"`

	// WorkResult is the parsed marker driving the transition
	// ("passed" | "failed" | "unknown" | "").
	WorkResult string `json:"workResult,omitempty"`

	// TargetStatus is the Linear workflow-state name the runner
	// attempted to transition to. Empty when no transition was
	// attempted.
	TargetStatus string `json:"targetStatus,omitempty"`

	// Attempted is true when the runner called UpdateIssueStatus.
	Attempted bool `json:"attempted,omitempty"`

	// Succeeded is true when UpdateIssueStatus returned nil.
	Succeeded bool `json:"succeeded,omitempty"`

	// Reason is a short identifier from PostSessionDecision.Reason
	// ("passed", "failed", "unknown", "completed-non-sensitive",
	// "deferred-merge-queue", "deferred-provider-error", "no-mapping", ...).
	Reason string `json:"reason,omitempty"`

	// Error is the human-readable error message when the transition
	// failed. Empty on success.
	Error string `json:"error,omitempty"`

	// DiagnosticPosted is true when the runner posted the
	// "missing WORK_RESULT" diagnostic comment to Linear (i.e. the
	// Reason was "unknown" and the comment post succeeded).
	DiagnosticPosted bool `json:"diagnosticPosted,omitempty"`
}
