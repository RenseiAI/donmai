package prompt

import (
	"encoding/json"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/kit"
	"github.com/RenseiAI/donmai/stagewire"
)

// InteractiveRunMode is the QueuedWork.Mode value for a live PTY-hosted
// interactive session (spawn-under-PTY + relay attach). It is the single
// canonical spelling of the wire literal: upstream dispatchers emit it on
// the "mode" field, the daemon forwards it opaquely, and both the runner
// (dispatch branching) and this package (prompt selection — interactive
// sessions never receive a work-type-templated user prompt) consume it.
const InteractiveRunMode = "interactive"

// QueuedWork is the input contract for prompt rendering. It mirrors the
// session payload the platform stores in Redis under
// "agent:session:<sessionId>" and serves to the daemon via
// GET /api/workers/<id>/poll. Field names follow the platform wire
// shape (camelCase JSON tags) and are kept compatible with any future
// afclient.QueuedWork mirror.
//
// Field set is the verbatim subset the prompt renderer consumes today;
// callers may pass values they have available and leave the rest empty.
//
// Source: legacy TS QueuedWork
// (../donmai-libraries/packages/server/src/work-queue.ts) and the live
// Redis session payload observed during F.2.7 verification.
type QueuedWork struct {
	// SessionID is the control-plane session UUID (e.g.
	// "0b5e88d9-32d0-4aca-9f8c-caf82f2b399c"). It uniquely identifies
	// this session record on the platform side.
	SessionID string `json:"sessionId,omitempty"`

	// SessionName is the canonical user-facing name for this session. When
	// A2A is enabled it is also the normalized peer handle. The runner forwards
	// it unchanged to the exact harness adapter; it is never derived from the
	// provider-native session id.
	SessionName string `json:"sessionName,omitempty"`

	// AgentCardID and AgentCardName identify the explicitly dispatched agent
	// composition. Display annotations only; never inferred from work type,
	// model profile, harness, or provider. Empty means not reported.
	AgentCardID   string `json:"agentCardId,omitempty"`
	AgentCardName string `json:"agentCardName,omitempty"`

	// IssueID is the Linear issue UUID this session was triggered for.
	// May be empty for governor-generated sessions.
	IssueID string `json:"issueId,omitempty"`

	// IssueIdentifier is the human-readable Linear identifier
	// (e.g. "ENG-1457"). Used in the user prompt header so the agent
	// knows which issue it is working on.
	IssueIdentifier string `json:"issueIdentifier,omitempty"`

	// LinearSessionID is the Linear-side agent-session id the platform
	// posts activities to. Distinct from SessionID — same value today,
	// but reserved as a separate field per the platform's wire shape.
	LinearSessionID string `json:"linearSessionId,omitempty"`

	// ProviderSessionID is the provider-native session id (Claude UUID,
	// Codex thread id) when this is a resume. Empty for a fresh spawn.
	ProviderSessionID string `json:"providerSessionId,omitempty"`

	// ProjectName is the canonical project identifier (Linear project
	// name). Used both for routing and as a context hint in the system
	// prompt so the agent knows which project it is operating in.
	ProjectName string `json:"projectName,omitempty"`

	// OrganizationID is the tenant UUID (e.g.
	// "org_ejkmv9ojdyifipydw5l1"). Surfaced in the system prompt so
	// templated org-aware instructions can render.
	OrganizationID string `json:"organizationId,omitempty"`

	// Repository is the git remote URL or owner/name slug the agent
	// should operate on. Empty for governor work types that do not
	// touch a repo (e.g. research-only on issue description).
	Repository string `json:"repository,omitempty"`

	// Ref names an existing ref being amended; it retains its legacy behavior.
	Ref string `json:"ref,omitempty"`
	// BaseRef is the explicit source/base branch for a new work branch and PR.
	// It is admission-bound, mutually exclusive with Ref, and supported only
	// by the negotiated local transport contract.
	BaseRef string `json:"baseRef,omitempty"`

	// ContinuePullRequest names an existing pull request the session
	// continues instead of opening a new one. Nil is ordinary branch
	// work; non-nil makes the runner check out the pull request's head
	// branch at HeadSha, push the session's commits to that branch
	// (fast-forward only), and treat that pull request as the run's own.
	//
	// Wire shape: "continuePullRequest" (camelCase, omitempty) carrying
	// {"number": <int>, "headRef": "<branch>", "headSha": "<40-hex>"}.
	// Absent means today's behaviour, byte for byte.
	ContinuePullRequest *ContinuePullRequest `json:"continuePullRequest,omitempty"`

	// Delivery is the dispatch-declared delivery policy for the run's
	// pull request. Nil is today's behaviour, byte for byte. When set,
	// it records what the dispatcher declared the run's pull request
	// must carry for the run to count as delivered:
	//
	//   - AllowDraft, when true, lets a draft pull request count as
	//     delivered: the draft check is skipped and every other delivery
	//     check still applies. The run's own new commit must still be on
	//     the pull request, and the no-new-commit and code-change rules
	//     apply unchanged.
	//   - AllowMergeCommits, when true, lets a merge commit count toward
	//     delivery: the range inspection treats merges that carry the
	//     run's own resolution as delivered work instead of requiring a
	//     non-merge code change. The scratch-path rule still applies, so
	//     a merge that only carries runner scratch stays undelivered.
	//   - AllowCleanMerge, when true, declares that merging IS the task:
	//     a pushed merge-only range counts as delivered even when the
	//     merge is clean. The no-new-commit and scratch-path rules still
	//     apply unchanged.
	//
	// The flag only ever widens what counts as delivered; it never
	//   narrows it, and a run without the flag behaves exactly as before.
	//
	// Wire shape: "delivery" (camelCase, omitempty). Threaded opaquely
	// through every wire hop so Go's strict JSON decoder never drops the
	// platform's emit — the v0.9.3 SystemPromptOverride wire-gap
	// precedent (silent-drop hazard). Old runners ignore the unknown
	// field; old dispatchers simply never emit it (nil = unchanged).
	Delivery *DeliveryPolicy `json:"delivery,omitempty"`

	// WorkType is the work-type discriminant (e.g. "development",
	// "qa", "research"). Drives template selection in [Builder.Build].
	// Unknown values fall through to the development template unless
	// WorkTypeRole names a role whose representative built-in renders
	// a different template.
	WorkType string `json:"workType,omitempty"`

	// WorkTypeRole is the coarse behavioural bucket the work-type name
	// belongs to ("inflight", "review", "intake", "terminal").
	// Stamped by the dispatcher next to WorkType so organisation-defined
	// names render the template of their role's representative built-in.
	// Empty or unrecognised values are treated as absent (the legacy
	// name-keyed behaviour applies unchanged).
	//
	// Wire shape: "workTypeRole" (camelCase, omitempty). Threaded through
	// every wire hop so Go's strict JSON decoder never drops the platform's
	// emit — the v0.9.3 SystemPromptOverride wire-gap precedent.
	WorkTypeRole string `json:"workTypeRole,omitempty"`

	// Fields carries the optional 1.0 wire fields (stage, card,
	// transitions, retry, stageContext, dispatchReason) at the top level
	// of the JSON object. When a stage or a card is present the renderer
	// and the runner branch on roles and the card contract, never on
	// WorkType; absent, every legacy path applies unchanged.
	stagewire.Fields

	// PromptContext is the rendered Linear issue context block produced
	// by the platform-side dispatcher. Includes the <issue>, <user>,
	// <team>, <project>, <title>, <description> XML envelope. The
	// renderer embeds it verbatim into the user prompt — it already
	// carries the issue body, identifier, title, and project metadata.
	PromptContext string `json:"promptContext,omitempty"`

	// Body is the raw Linear issue description text. Optional; when
	// non-empty and PromptContext is empty, the renderer falls back to
	// composing a minimal context block from Body + IssueIdentifier.
	Body string `json:"body,omitempty"`

	// Title is the Linear issue title. Optional; used when Body is
	// present but PromptContext is empty.
	Title string `json:"title,omitempty"`

	// MentionContext is the optional user-mention text from the Linear
	// agent-session create event (e.g. "please take this on"). Surfaced
	// in the user prompt when present.
	MentionContext string `json:"mentionContext,omitempty"`

	// ParentContext is the optional parent-issue context block built by
	// the coordinator when this session is a sub-agent. Surfaced in the
	// user prompt when present.
	ParentContext string `json:"parentContext,omitempty"`

	// ── Phase 2 stage-driven SDLC fields ────────
	//
	// These fields are populated when the platform's
	// `agent.dispatch_stage` action queues the work (the new
	// thinking-agent dispatcher). When `StagePrompt` is non-empty the
	// runner SHORT-CIRCUITS the embedded user-template renderer and
	// uses StagePrompt verbatim as the agent's directive. Stage prompts
	// are pre-rendered platform-side so the runner does not duplicate
	// per-stage Markdown.
	//
	// Cardinal rule 1: legacy `prompt`/`workType` paths stay working —
	// when StagePrompt is empty the runner falls back to the
	// PromptContext / Body / IssueIdentifier path it has always used.
	//
	// Wire shape: matches the platform's `QueuedStageWork` extension on
	// `QueuedWork` (see platform's
	// src/lib/nodes/action/agent.dispatch_stage/backend.ts). All five
	// fields round-trip opaquely through Redis JSON.

	// StagePrompt is the pre-rendered user-prompt body the
	// platform-side dispatcher built from the stage prompt template +
	// the issue context. When non-empty it replaces the template-driven
	// user prompt the legacy renderer produces.
	StagePrompt string `json:"stagePrompt,omitempty"`

	// StageID is the canonical stage id (e.g. "research",
	// "development", "qa", "acceptance"). Used for log correlation and
	// surfaced into the agent's env via DONMAI_STAGE_ID.
	StageID string `json:"stageId,omitempty"`

	// StageBudget is the per-stage runtime budget the runner enforces
	// when non-nil. See runner.BudgetEnforcer for cap-breach semantics.
	// All caps default to 0 (= unlimited / not enforced) when absent
	// per-field; a fully-zero budget on a non-nil pointer means
	// "no caps set, proceed unbounded" — same as legacy work.
	StageBudget *StageBudget `json:"stageBudget,omitempty"`

	// StageLifecycle is the lifecycle config for the workflow this
	// stage instance belongs to. The runner forwards it opaquely on the
	// WORK_RESULT envelope so the platform can resolve which native
	// state to drive the issue to on success / failure. The runner does
	// not parse it.
	StageLifecycle map[string]any `json:"stageLifecycle,omitempty"`

	// StageSourceEventID is the source CloudEvent id the stage trigger
	// normaliser emitted. Carried through for end-to-end audit
	// correlation.
	StageSourceEventID string `json:"stageSourceEventId,omitempty"`

	// SystemPromptOverride is the upstream-supplied role prompt. Despite its
	// historical wire name it does not override anything: when non-empty it
	// is APPENDED after the runner's content-safety preamble, the
	// system_base.tmpl operating rules, repository instructions and Kit
	// skills, and before any memory block. It arrives opaquely from the
	// dispatch layer and is not interpreted by the runner. When empty or
	// absent only the baseline rendering is used.
	//
	// Wire shape: "systemPromptOverride" (camelCase, omitempty). Populated
	// by the platform's agent.dispatch_stage action when the resolved
	// agent card carries a non-empty systemPrompt in its card jsonb.
	SystemPromptOverride string `json:"systemPromptOverride,omitempty"`

	// Kits is the platform-resolved kit toolchain demand for this session
	// (KITS PIVOT #3). The platform composes the agent composition's
	// KitRef[] into a kit.ToolchainDemand and threads it here so the runner
	// runs toolchain_install + post_acquire AFTER the repo is cloned
	// (runner/loop.go step 2b). When non-nil and non-empty it is the
	// authoritative lifecycle demand for this session and OVERRIDES the
	// repo-detection fallback (OD-1: explicit-overrides-detection). Its exact
	// kit selections still undergo local command-ownership preflight. When
	// nil/empty the runner falls back to detecting kits from the cloned
	// worktree via its KitDetector — backward-compatible.
	//
	// Wire shape: "kits" (camelCase, omitempty). Opaque to the prompt
	// renderer — consumed only by the runner loop. Mirrors the
	// SystemPromptOverride threading: every wire hop (PollWorkItem,
	// SessionDetail, detailToQueuedWork) carries it so Go's strict JSON
	// decoder never drops the platform's emit (the v0.9.3
	// SystemPromptOverride wire-gap precedent).
	Kits *kit.ToolchainDemand `json:"kits,omitempty"`

	// DisallowedTools is the platform-supplied set of additional tool
	// patterns to block for this session. The runner APPENDS these to
	// its own defaultDisallowedTools() baseline — it never replaces the
	// baseline — so the runner's static policy remains the floor.
	//
	// This is the Option B wire field for Layer 3 (cred-surface
	// restriction). The platform stamps it via stampDisallowedTools() in
	// credential-injection.ts. Round-trips opaquely through Redis JSON;
	// absent/null/empty is safe and backward-compatible (omitempty).
	//
	// Wire shape: "disallowedTools" (camelCase, omitempty). Pairs with
	// platform PR #196.
	DisallowedTools []string `json:"disallowedTools,omitempty"`

	// ── WS5 agent-card → runner fidelity fields ─────────────────────────
	//
	// AllowedTools, McpServers, and Skills carry the resolved agent card's
	// tool-allowlist, MCP servers, and inline skills to the runtime. The
	// platform's emit side stamps them onto QueuedWork from the resolved
	// agent composition. Each is additive + omitempty so a pre-WS5,
	// field-less payload decodes unchanged (the v0.9.3 SystemPromptOverride
	// wire-gap precedent: a field absent on the wire is silently dropped, so
	// every wire hop — PollWorkItem, SessionDetail, detailToQueuedWork —
	// carries them).

	// AllowedTools is the platform-supplied set of tool-call patterns the
	// agent card authorises for this session. When non-empty it is
	// AUTHORITATIVE — the runner uses it verbatim (the card is the source of
	// truth for what the agent may call). When empty/absent the runner
	// imposes no allow list of its own: at toolApproval bypass there is then
	// no allow gate. The runner's defaultDisallowedTools() floor still
	// applies regardless.
	//
	// Wire shape: "allowedTools" (camelCase, omitempty). Mirrors the
	// claude/gemini AllowedTools permission-pattern grammar
	// ("Bash(prefix:glob)", "Edit", "Read", …).
	AllowedTools []string `json:"allowedTools,omitempty"`

	// McpServers is the platform-supplied set of MCP servers the agent card
	// declares. The runner APPENDS these to its own per-session default MCP
	// set (the platform per-session HTTP gate is always retained; dedup by
	// name with the default winning on collision). Reuses agent.MCPServerConfig
	// (stdio + http transports) so the wire shape is shared with the Spec.
	//
	// Wire shape: "mcpServers" (camelCase, omitempty). Opaque to the prompt
	// renderer — consumed only by the runner loop.
	McpServers []agent.MCPServerConfig `json:"mcpServers,omitempty"`

	// Skills is the platform-supplied set of INLINE skills the agent card
	// declares (distinct from kit file-sourced skills). Each skill's body is
	// folded into the prompt builder's SkillAppend AFTER any kit skills, and
	// its disallowedTools are unioned into the kit-derived disallowed set
	// (subtractive: skills may only narrow the tool surface).
	//
	// Wire shape: "skills" (camelCase, omitempty). Opaque to the prompt
	// renderer — consumed only by the runner loop.
	Skills []SkillSpec `json:"skills,omitempty"`

	// MemoryBlock is the dispatch-time agent-memory context the platform
	// folds into the system prompt for this session (Wave 3 memory-inject
	// v1). When non-empty the prompt builder APPENDS it to the resolved
	// system prompt under a "# Agent Memory" heading — it never replaces
	// the base/override system prompt (additive). Blocks known only mid-
	// session arrive via the runtime lock-refresh inject path instead.
	//
	// Wire shape: "memoryBlock" (camelCase, omitempty). Threaded through
	// every wire hop (PollWorkItem, SessionDetail, detailToQueuedWork) so
	// Go's strict JSON decoder never drops the platform's emit — the v0.9.3
	// SystemPromptOverride wire-gap precedent (silent-drop hazard).
	MemoryBlock string `json:"memoryBlock,omitempty"`

	// CoordinationGuidance is an optional block of guidance text supplied by
	// the control plane. The system templates render it verbatim (surrounding
	// whitespace trimmed, content never evaluated as a template, no size
	// bound) immediately after the operating rules, which is the end of the
	// text that is identical for every session of the same kind, and before
	// the repository-specific and kit sections. Empty or whitespace-only
	// renders nothing: the system prompt is byte-identical to one built
	// without the field. Threaded through every wire hop like MemoryBlock.
	// A launch that carries a receipted operational payload takes the block
	// only from inside that payload; a top-level-only copy is dropped.
	//
	// Wire shape: "coordinationGuidance" (camelCase, omitempty).
	CoordinationGuidance string `json:"coordinationGuidance,omitempty"`

	// ── Interactive run-mode fields (Wave 2 donmai wire-plumbing) ─
	//
	// Mode is the run-mode discriminant. "" or absent = normal headless
	// run. "interview" = inject-driven interview loop (non-terminating;
	// parks on injectCh between user turns). "interactive" = live PTY
	// session. The runner branches on this value; the prompt renderer does
	// not interpret it.
	//
	// Wire shape: "mode" (camelCase, omitempty). Canonical value:
	// internal/interview/wiretypes.go InterviewRunMode.
	Mode string `json:"mode,omitempty"`

	// InitialPrompt is opaque first-input data for [InteractiveRunMode]. The
	// prompt renderer keeps it out of batch scaffolding; the runner promotes it
	// to the typed user-task authority before spawn, and the selected harness
	// delivers it exactly once through its declared native first-turn surface.
	// It MUST NOT appear in headless or interview system/user prompts.
	//
	// Wire shape: "initialPrompt" (camelCase, omitempty). Empty/absent is a
	// no-op and preserves the pre-field wire shape.
	InitialPrompt string `json:"initialPrompt,omitempty"`

	// RecordingEnabled is the platform's host-side recording policy decision
	// for an interactive (Mode == InteractiveRunMode) session. nil/absent =
	// no platform decision (standalone run, or a platform older than this
	// field) — the runner defaults to allowed, matching every other opaque
	// forwarder's mixed-version-safe default. Explicit false disables the
	// on-disk asciinema-v2 cast for the session (the PTY surface itself is
	// unaffected — only the recorder's RecordPath is gated); explicit true
	// allows it. Platform-dispatched sessions always get end-of-session
	// cleanup of the cast regardless of this value; the separate, local-
	// operator-only decision to keep the file is runner.QueuedWork's
	// RetainRecording field, which never rides the wire.
	//
	// Wire shape: "recordingEnabled" (camelCase, omitempty).
	RecordingEnabled *bool `json:"recordingEnabled,omitempty"`

	// Attendance says whether a person can answer the terminal of an
	// interactive (Mode == InteractiveRunMode) session: "attended" or
	// "unattended". Absent, and any value this version does not know, mean
	// attended. It does not change the mode, the prompt or the permissions.
	//
	// Wire shape: "attendance" (camelCase, omitempty).
	Attendance agent.Attendance `json:"attendance,omitempty"`

	// InterviewBudget is the per-interview runtime budget the runner
	// enforces when Mode="interview". nil = no caps. Carried through
	// every wire hop so the strict JSON decoder never drops it.
	//
	// Wire shape: "interviewBudget" (camelCase, omitempty).
	InterviewBudget *InterviewBudget `json:"interviewBudget,omitempty"`

	// InterviewDefinition is the compiled interview definition JSON the
	// platform emits from the interview.config node's publish-time
	// compiler. The runner reads it to assemble the agent's system prompt
	// for interview mode. Carried opaquely — the prompt package does not
	// parse it; only the interview loop consumer does.
	//
	// Wire shape: "interviewDefinition" (camelCase, omitempty).
	InterviewDefinition json.RawMessage `json:"interviewDefinition,omitempty"`

	// CodeIntel is the platform-resolved code-intelligence capability block
	// for this session (Wave 2 code-intel activation). When non-nil the runner
	// turns on the in-box `af-code-intelligence` stdio MCP plugin: it appends a
	// self-referential stdio server entry (os.Executable() + `mcp code-intel
	// --root <worktree>`) to the session's MCP set and allow-lists the six
	// mcp__af-code-intelligence__af_code_* tool names for MCP-capable
	// providers. When nil the capability is OFF and behaviour is byte-identical
	// to a pre-code-intel session (additive — nil = zero change).
	//
	// Wire shape: "codeIntel" (camelCase, omitempty). Threaded opaquely through
	// every wire hop (PollWorkItem, SessionDetail, detailToQueuedWork) so Go's
	// strict JSON decoder never drops the platform's emit — the v0.9.3
	// SystemPromptOverride wire-gap precedent (silent-drop hazard). Old runners
	// ignore the unknown field; old platforms simply never emit it (the runner
	// tolerates its absence — nil = capability off).
	CodeIntel *CodeIntelWork `json:"codeIntel,omitempty"`

	// ── W3C trace-context correlation ────────────────────────────────────
	//
	// Platform dispatch stamps these opaquely per
	// src/lib/observability/trace-context.ts (DispatchTraceContextFields).
	// They are correlation only: (org_id, session_id) remains the lifecycle
	// authority; a trace id never authorizes a tenant/session transition.
	// Older platforms omit them; older runners ignore them.
	Traceparent      string `json:"traceparent,omitempty"`
	Tracestate       string `json:"tracestate,omitempty"`
	SessionStorageID string `json:"sessionStorageId,omitempty"`
	SessionPublicID  string `json:"sessionPublicId,omitempty"`
	TrackerSessionID string `json:"trackerSessionId,omitempty"`
}

// ContinuePullRequest is the session-spec record naming an existing pull
// request the run continues instead of opening a new one. Number selects
// the pull request, HeadRef is the branch the session checks out and
// pushes to, and HeadSha is the commit the checkout must start at.
type ContinuePullRequest struct {
	// Number is the pull request number. Required; it selects the pull
	// request the runner continues.
	Number int `json:"number,omitempty"`
	// HeadRef is the pull request's head branch name. Required; the
	// runner checks out and pushes to this branch.
	HeadRef string `json:"headRef,omitempty"`
	// HeadSha is the head commit the dispatch was decided against.
	// Required; the runner checks out the branch at exactly this commit.
	HeadSha string `json:"headSha,omitempty"`
}

// DeliveryPolicy is the dispatch-declared delivery policy for the run's
// pull request. Both flags default false; a zero policy behaves exactly
// like no policy. The policy only ever widens what counts as delivered;
// it never narrows it. See QueuedWork.Delivery for the wire contract.
type DeliveryPolicy struct {
	// AllowDraft, when true, lets a draft pull request count as
	// delivered: the draft check is skipped and every other delivery
	// check still applies.
	AllowDraft bool `json:"allowDraft,omitempty"`
	// AllowMergeCommits, when true, lets a merge commit count toward
	// delivery: the range inspection treats merges carrying the run's
	// own resolution as delivered work. The scratch-path rule still
	// applies.
	AllowMergeCommits bool `json:"allowMergeCommits,omitempty"`
	// AllowCleanMerge, when true, declares that merging IS the task: a
	// pushed merge-only range counts as delivered even when the merge
	// is clean (no conflict resolution, so the merge changed nothing
	// against every parent). The no-new-commit rule still applies — the
	// merge commit itself must be on the pull request — and the
	// scratch-path rule still applies, so a merge that only carries
	// scratch stays undelivered. Without it a clean merge fails as
	// "no code change since dispatch".
	AllowCleanMerge bool `json:"allowCleanMerge,omitempty"`
}

// AllowsDraft reports whether the policy lets a draft pull request count
// as delivered. Nil is today's behaviour: a draft is undelivered.
func (p *DeliveryPolicy) AllowsDraft() bool {
	return p != nil && p.AllowDraft
}

// AllowsMerges reports whether the policy lets a merge commit count
// toward delivery. Nil is today's behaviour: merges alone do not deliver.
func (p *DeliveryPolicy) AllowsMerges() bool {
	return p != nil && p.AllowMergeCommits
}

// AllowsCleanMerge reports whether the policy declares merging as the
// task: a pushed clean merge counts as delivered. Nil is today's
// behaviour: a clean merge fails as no code change.
func (p *DeliveryPolicy) AllowsCleanMerge() bool {
	return p != nil && p.AllowCleanMerge
}

// CodeIntelWork is the typed code-intelligence capability block on QueuedWork.
// It is the platform→runner signal that the session should run with the in-box
// code-intelligence engine exposed as an MCP tool surface. The runner — never
// the platform — constructs the concrete stdio MCP entry from this block (it
// owns os.Executable() and the provisioned worktree path), per the frozen wire
// contract (runs/2026-07-04-code-intel-capability).
//
// All inner fields except Repo are optional; a minimal block is `{"repo":…}`.
type CodeIntelWork struct {
	// Repo is the repository the capability is scoped to (owner/name slug or
	// remote URL). Present for audit/correlation and to support a future
	// cross-repo capability ref; the runner indexes the provisioned worktree
	// regardless, so an empty Repo does not disable the capability.
	Repo string `json:"repo,omitempty"`

	// Ref is the optional git ref (branch/tag/sha) the capability was pinned
	// to. Carried for correlation; the runner indexes whatever the worktree
	// was provisioned at.
	Ref string `json:"ref,omitempty"`

	// RepoPath is an optional path RELATIVE to the session worktree root that
	// scopes indexing to a subtree (e.g. a single package in a monorepo). Same
	// validation semantics as the `donmai code --repo-path` flag (must stay
	// inside the root). Forwarded to the stdio server as `--repo-path`. Empty
	// = index the whole worktree.
	RepoPath string `json:"repoPath,omitempty"`

	// Tools is an optional subset of the six code-intel tool names to expose
	// (e.g. ["af_code_search_symbols","af_code_get_repo_map"]). Empty = expose
	// all six. Forwarded to the stdio server as `--tools` and used to filter
	// the FQ tool names the runner allow-lists.
	Tools []string `json:"tools,omitempty"`
}

// InterviewBudget is the per-interview wall-clock and idle-grace cap the
// runner enforces when QueuedWork.Mode == "interview". A field with
// value 0 means "no cap" for that dimension (same convention as
// StageBudget). The struct is a flat value type; a nil pointer on
// InterviewBudget in QueuedWork means "no budget, proceed unbounded".
//
// Source of truth: CONTRACT-FREEZE §4 (runs/2026-06-02-interactive-interviews/01-CONTRACT-FREEZE.md).
type InterviewBudget struct {
	// MaxWallClockSeconds is the absolute wall-clock cap for the
	// entire interview session. 0 = no cap.
	MaxWallClockSeconds int `json:"maxWallClockSeconds,omitempty"`

	// IdleGraceSeconds is how long the runner waits for the next
	// user inject before tearing down the session. 0 = no cap.
	IdleGraceSeconds int `json:"idleGraceSeconds,omitempty"`
}

// UnlimitedStageDurationSeconds is the sole explicit unlimited value for
// StageBudget.MaxDurationSeconds on the wire. A stage budget carrying exactly
// this value lifts the stage-duration cap without weakening any other
// enforcement (token, sub-agent, cost, idle,
// cancellation, operator-stop, or parent-context controls stay armed); the
// dispatched worker still bounds the outer session timer at
// runner.MaxSessionDurationCeiling, and only interactive sessions run without
// an outer timer.
//
// The wire contract the runner owns is closed:
//   - absent or 0 selects the existing outer default
//     (runner.DefaultMaxSessionDuration);
//   - a positive value selects that bounded finite cap (clamped to
//     runner.MaxSessionDurationCeiling);
//   - exactly -1 selects no stage-duration cap; the dispatched worker still
//     bounds the outer session timer at runner.MaxSessionDurationCeiling
//     (only interactive sessions run without an outer timer);
//   - values below -1 are invalid and refused before spawn.
//
// An old runner reads -1 as absent and imposes its default, so the
// consumer must be released before any producer emits this value.
const UnlimitedStageDurationSeconds = -1

// StageBudget mirrors the platform's StageBudget type from
// src/lib/workflow/stages/index.ts. The runner enforces these caps via
// runner.BudgetEnforcer; see runner/budget.go for the cap-breach
// semantics. MaxDurationSeconds and MaxTokens treat a field value of 0
// as "no cap" so partial budgets degrade gracefully. MaxSubAgents is
// the exception: it is a pointer so an absent cap (nil, the field
// omitted on the wire) stays "not enforced" while an explicit 0
// means "no sub-agents allowed".
type StageBudget struct {
	// CheckoutInspectionTimeoutSeconds bounds all mutable checkouts together
	// when deciding whether a follow-up only answered. Zero uses ten seconds.
	CheckoutInspectionTimeoutSeconds uint32 `json:"checkoutInspectionTimeoutSeconds,omitempty"`

	// MaxDurationSeconds is the wall-clock cap on the stage instance.
	// 0 (or absent) keeps the existing outer default; a positive value
	// selects that bounded finite cap; exactly
	// UnlimitedStageDurationSeconds (-1) is the sole explicit unlimited
	// value and lifts the stage-duration cap without lifting the dispatched
	// outer ceiling (only interactive sessions run without an outer timer).
	// Values below -1 are
	// invalid: the runner refuses them before spawn.
	MaxDurationSeconds int `json:"maxDurationSeconds,omitempty"`

	// MaxSubAgents is the cap on sub-agent tool invocations the agent
	// may spawn over the life of the stage. nil (absent) = no cap;
	// an explicit 0 means no sub-agents are allowed — the first
	// counted call breaches. Sub-agents counted: every ToolUseEvent
	// whose ToolName is a sub-agent delegation tool ("Task" or
	// "Agent", case-insensitive, MCP-suffixed forms included).
	MaxSubAgents *int `json:"maxSubAgents,omitempty"`

	// MaxTokens is the cap on total token consumption (input + output
	// across all turns, plus cache-read and cache-write tokens at their
	// weights, summed from per-turn ResultEvent.Cost or the roll-up
	// CostData on terminal). 0 = no cap.
	MaxTokens int64 `json:"maxTokens,omitempty"`

	// CacheReadWeight is the weight a cache-read token carries on the
	// MaxTokens meter. nil (absent) = the runner default, 0.1. A pointer
	// because an explicit 0 (cache reads do not count) is meaningful.
	// A value that is negative, not a number, or above 100 is rejected and
	// the default stands; the budget report names the rejection.
	CacheReadWeight *float64 `json:"cacheReadWeight,omitempty"`

	// CacheWriteWeight is the weight a cache-write token carries on the
	// MaxTokens meter. nil (absent) = the runner default, 1.0. Same rules
	// as CacheReadWeight.
	CacheWriteWeight *float64 `json:"cacheWriteWeight,omitempty"`
}

// SkillSpec is one skill carried by the work item. It is the shared 1.0
// wire type (stagewire.Skill), aliased so every hop (poll item, session
// detail, runner work item) decodes and forwards the same fields: the
// package content for native delivery (files, digest, version, invocation,
// delivery) and Body, the prompt fallback a pre-1.0 control plane sends
// alone. It is distinct from a kit file-sourced skill. The runner plans each
// skill's delivery per harness (agent.PlanSkillDelivery), folds the bodies
// of prompt-delivered skills into the system-prompt SkillAppend block (after
// kit skills), and unions every skill's DisallowedTools into the session's
// disallowed set (subtractive: skills may only narrow the tool surface).
type SkillSpec = stagewire.Skill
