package agent

// This file ports the type-only declarations from
// ../donmai-libraries/packages/core/src/providers/types.ts.
//
// Per the F.1.1 design doc §2 (Type signatures (Go)), these types are
// the verbatim Go translation. JSON tags use camelCase to match the TS
// wire format consumed by QueuedWork.resolvedProfile readers.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// ProviderName is the stable identifier for an agent provider family.
//
// It mirrors AgentProviderName from the legacy TS port. v0.5.0 ships
// claude, codex, and stub. Additional families (gemini,
// ollama, opencode, jules) extend this enum without breaking the
// contract.
//
// Source: ../donmai-libraries/packages/core/src/providers/types.ts (AgentProviderName).
type ProviderName string

// ProviderName constants. v0.5.0 ships ProviderClaude, ProviderCodex,
// and ProviderStub. The remaining identifiers cover the implemented providers;
// declaring them keeps the wire enum stable so dispatch routing does not regress.
const (
	ProviderClaude   ProviderName = "claude"
	ProviderCodex    ProviderName = "codex"
	ProviderStub     ProviderName = "stub" // test-only; deterministic
	ProviderGemini   ProviderName = "gemini"
	ProviderOllama   ProviderName = "ollama"
	ProviderOpenCode ProviderName = "opencode"
	// ProviderPi is the legacy wire enum for the pi harness (HarnessPi).
	// Required because the runner registry (runner/model_profile.go
	// SelectProvider) and matrix.LegacyProviderID key on ProviderName, so the
	// pi × anthropic × direct anchor cell needs a real ProviderName to alias.
	ProviderPi ProviderName = "pi"
	// ProviderMuse is the legacy wire enum for the muse harness
	// (HarnessMuse). Required because the runner registry and matrix
	// key on ProviderName.
	ProviderMuse ProviderName = "muse"
	// ProviderAntigravity is the wire enum for the antigravity harness
	// (HarnessAntigravity); it anchors the harness's host sign-in cell.
	ProviderAntigravity ProviderName = "antigravity"
	ProviderJules       ProviderName = "jules"
	// ProviderShell is the bare interactive-only PTY harness
	// (provider/harness/shell, W4). It drives no model endpoint and so is
	// intentionally absent from the matrix's legacy-alias cell coverage
	// (matrix/cells.go realProviderNames) — it is a spawn mode, not a
	// (harness × model-endpoint) binding.
	ProviderShell ProviderName = "shell"
)

// Capability names a single optional behavior a provider may support.
//
// The 9 named capabilities mirror the AgentProviderCapabilities fields
// from the legacy TS interface verbatim. Use IsSupported(caps, cap) to
// gate runner behavior rather than try-catching unsupported provider
// operations.
//
// Source: ../donmai-libraries/packages/core/src/providers/types.ts
// (AgentProviderCapabilities).
type Capability string

// Named capability constants. Each maps 1:1 to a field on Capabilities.
const (
	CapMessageInjection           Capability = "message_injection"
	CapSessionResume              Capability = "session_resume"
	CapToolPlugins                Capability = "tool_plugins"
	CapBaseInstructions           Capability = "base_instructions"
	CapPermissionConfig           Capability = "permission_config"
	CapCodeIntelEnforcement       Capability = "code_intel_enforcement"
	CapSubagentEvents             Capability = "subagent_events"
	CapReasoningEffort            Capability = "reasoning_effort"
	CapToolPermissionFormatClaude Capability = "tool_perm_format_claude"
	// CapServiceSpeed reports whether the provider honors a requested
	// Spec.Speed / Spec.SpeedParam (a non-standard serving tier).
	CapServiceSpeed Capability = "service_speed"
	// CapAcceptsAllowedToolsList reports whether the provider honors
	// Spec.AllowedTools end-to-end (translation into upstream API).
	// Tracks the v2 contract's `acceptsAllowedToolsList` flag from
	// 002-provider-base-contract.md §"Tool-use surface — forward declaration".
	CapAcceptsAllowedToolsList Capability = "accepts_allowed_tools_list"
	// CapAcceptsMcpServerSpec reports whether the provider honors
	// Spec.MCPServers end-to-end (translation into upstream API or a
	// session-local MCP bridge). Tracks the v2 contract's
	// `acceptsMcpServerSpec` flag.
	CapAcceptsMcpServerSpec Capability = "accepts_mcp_server_spec"
	// CapTurnInputContext reports whether the provider can deliver
	// session context (Spec.InitialContext) once via the first turn's
	// user input rather than folding it into the persistent system
	// prompt. Providers with a turn-input/system-prompt split (codex's
	// thread/start baseInstructions vs. turn/start input) declare true so
	// the runner can keep large, volatile context (e.g. recalled agent
	// memory) out of the re-sent system-prompt prefix.
	CapTurnInputContext Capability = "turn_input_context"
	// CapInterrupt gates cooperative mid-turn interrupt during a session move
	// (Handle implementing Interruptible).
	CapInterrupt Capability = "interrupt"
	// CapTranscriptRead gates post-stop transcript reading and normalization
	// on PTY harness adapters (Handle implementing TranscriptReader).
	CapTranscriptRead Capability = "transcript_read"
)

// Capabilities is the typed capability matrix every provider declares.
//
// Verbatim port of AgentProviderCapabilities. Flat struct (no nested
// objects) per the donmai-architecture base-contract validator
// constraint (002-provider-base-contract.md §Capabilities).
//
// Per F.1.1 §3.1 and the locked coordinator decision, the v0.5.0
// claude provider ships SupportsMessageInjection=false (no mid-session
// injection in CLI JSON-stream mode); flip when a wrapper sidecar
// lands in F.5.
//
// Source: ../donmai-libraries/packages/core/src/providers/types.ts
// (AgentProviderCapabilities).
type Capabilities struct {
	// SupportsMessageInjection reports whether Handle.Inject works
	// (stateful providers: legacy TS Claude SDK, A2A). v0.5.0 Claude
	// CLI provider returns false here; steering reduces to stop+resume.
	SupportsMessageInjection bool `json:"supportsMessageInjection"`

	// SupportsSessionResume reports whether Provider.Resume can
	// continue a prior session.
	SupportsSessionResume bool `json:"supportsSessionResume"`

	// SupportsToolPlugins reports whether the provider can use MCP
	// tool plugins delivered via stdio servers (af_linear_*, af_code_*).
	SupportsToolPlugins bool `json:"supportsToolPlugins,omitempty"`

	// NeedsBaseInstructions reports whether the provider requires
	// persistent base instructions via Spec.BaseInstructions
	// (Codex app-server thread/start ‘instructions' field).
	NeedsBaseInstructions bool `json:"needsBaseInstructions,omitempty"`

	// NeedsPermissionConfig reports whether the provider requires
	// structured permission config via Spec.PermissionConfig (Codex
	// approval bridge).
	NeedsPermissionConfig bool `json:"needsPermissionConfig,omitempty"`

	// SupportsCodeIntelligenceEnforcement reports whether the provider
	// supports canUseTool-style code intelligence enforcement
	// (redirect Grep/Glob to af_code_* tools). v0.5.0 Claude provider
	// ships false; flip when a CLI wrapper exposes the callback.
	SupportsCodeIntelligenceEnforcement bool `json:"supportsCodeIntelligenceEnforcement,omitempty"`

	// EmitsSubagentEvents reports whether the provider emits
	// Anthropic-style subagent events (Claude Task tool progress).
	// Drives the Topology view's subagent stream rendering.
	EmitsSubagentEvents bool `json:"emitsSubagentEvents"`

	// SupportsReasoningEffort reports whether the provider honors the
	// per-step Spec.Effort (low | medium | high | xhigh | max). When false,
	// the dispatch path drops the value and emits a capability-mismatch
	// hook event so observers can flag silently-ignored cost-control
	// hints. Optional for backwards compatibility — a zero value is
	// treated as not supporting reasoning effort.
	SupportsReasoningEffort bool `json:"supportsReasoningEffort,omitempty"`

	// SupportsServiceSpeed reports whether the provider honors a requested
	// Spec.Speed (fast | ultrafast) by selecting the provider's serving
	// tier. Standard or empty speed needs no support. Optional for
	// backwards compatibility — a zero value is treated as not supporting
	// service speed, and admission refuses a requested speed.
	SupportsServiceSpeed bool `json:"supportsServiceSpeed,omitempty"`

	// ToolPermissionFormat names the tool-permission grammar this
	// provider uses ("claude" | "codex"). When empty callers should
	// default to "claude".
	ToolPermissionFormat string `json:"toolPermissionFormat,omitempty"`

	// AcceptsAllowedToolsList reports whether the provider honors
	// Spec.AllowedTools end-to-end at Spawn time — translating it into
	// the upstream API's allow/permission grammar. Providers that ship
	// SupportsToolPlugins=true but cannot pass through AllowedTools
	// (e.g. codex routes permissions through the approval bridge) MUST
	// declare false here so the runner knows the field is silently
	// dropped. Tracks the v2 contract's acceptsAllowedToolsList flag
	// from 002-provider-base-contract.md §"Tool-use surface — forward
	// declaration".
	AcceptsAllowedToolsList bool `json:"acceptsAllowedToolsList,omitempty"`

	// AcceptsMcpServerSpec reports whether the provider honors
	// Spec.MCPServers end-to-end at Spawn time — either passing the
	// stdio configs through to the upstream API or spawning a local
	// MCP bridge that the upstream session can call. Distinct from
	// SupportsToolPlugins which only states whether tools are usable
	// at all; this flag specifies whether the Spec field shape is
	// honored.
	AcceptsMcpServerSpec bool `json:"acceptsMcpServerSpec,omitempty"`

	// HumanLabel is a human-readable provider-family display name
	// (e.g. "Claude", "Codex"). Used in TUI/dashboard surfaces and
	// log messages where the raw name is not user-friendly.
	HumanLabel string `json:"humanLabel,omitempty"`

	// SupportsTurnInputContext reports whether the provider can deliver
	// Spec.InitialContext once via the first turn's user input rather
	// than folding it into the persistent system prompt. Providers whose
	// wire protocol re-includes the system prompt on every model turn
	// (codex's baseInstructions) declare true so the runner can keep
	// large, volatile context (recalled agent memory, session history)
	// out of the per-turn re-sent prefix. Providers that have no such
	// split (or that already fold everything into one prompt) leave this
	// false; the runner then folds InitialContext into the system prompt
	// as before.
	SupportsTurnInputContext bool `json:"supportsTurnInputContext,omitempty"`

	// SupportsInterrupt reports whether a running handle can be interrupted
	// cooperatively at a safe point without waiting for the current turn to
	// finish (Handle implementing Interruptible).
	SupportsInterrupt bool `json:"supportsInterrupt,omitempty"`

	// SupportsTranscriptRead reports whether a PTY harness adapter can read
	// the harness's own transcript at stop and normalize it into agent.Event
	// records with explicit completeness (Handle implementing TranscriptReader).
	SupportsTranscriptRead bool `json:"supportsTranscriptRead,omitempty"`
}

// IsSupported reports whether a Capabilities matrix has the named
// Capability flag set. This is the runner's preferred gate over reading
// individual fields, because it keeps gating expressions consistent
// across providers.
func IsSupported(caps Capabilities, c Capability) bool {
	switch c {
	case CapMessageInjection:
		return caps.SupportsMessageInjection
	case CapSessionResume:
		return caps.SupportsSessionResume
	case CapToolPlugins:
		return caps.SupportsToolPlugins
	case CapBaseInstructions:
		return caps.NeedsBaseInstructions
	case CapPermissionConfig:
		return caps.NeedsPermissionConfig
	case CapCodeIntelEnforcement:
		return caps.SupportsCodeIntelligenceEnforcement
	case CapSubagentEvents:
		return caps.EmitsSubagentEvents
	case CapReasoningEffort:
		return caps.SupportsReasoningEffort
	case CapServiceSpeed:
		return caps.SupportsServiceSpeed
	case CapToolPermissionFormatClaude:
		return caps.ToolPermissionFormat == "" || caps.ToolPermissionFormat == "claude"
	case CapAcceptsAllowedToolsList:
		return caps.AcceptsAllowedToolsList
	case CapAcceptsMcpServerSpec:
		return caps.AcceptsMcpServerSpec
	case CapTurnInputContext:
		return caps.SupportsTurnInputContext
	case CapInterrupt:
		return caps.SupportsInterrupt
	case CapTranscriptRead:
		return caps.SupportsTranscriptRead
	default:
		return false
	}
}

// SandboxLevel mirrors AgentSpawnConfig.sandboxLevel from the legacy TS.
//
// Source: ../donmai-libraries/packages/core/src/providers/types.ts.
type SandboxLevel string

// SandboxLevel constants align with Codex sandbox policies (readOnly /
// workspaceWrite / dangerFullAccess) and the cross-provider sandbox
// taxonomy in F.1.1 §3.2.
const (
	SandboxReadOnly       SandboxLevel = "read-only"
	SandboxWorkspaceWrite SandboxLevel = "workspace-write"
	SandboxFullAccess     SandboxLevel = "full-access"
)

// RepositoryAuthorityPolicy is the runner-authored, secret-free executor
// binding for one session-root-v1 workarea. It is not caller-authorable by a
// harness and never contains repository URLs or credentials.
type RepositoryAuthorityPolicy struct {
	Protocol      string   `json:"protocol"`
	WorkareaRoot  string   `json:"workareaRoot"`
	SelectedPath  string   `json:"selectedPath"`
	MutablePaths  []string `json:"mutablePaths,omitempty"`
	ReadOnlyPaths []string `json:"readOnlyPaths,omitempty"`
	Enforcement   string   `json:"enforcement"`
}

// EffortLevel is the normalized reasoning-effort tier a session is
// configured to run at. Providers map it to their native reasoning-effort
// knob:
//   - Claude  : --effort flag
//   - Codex   : reasoningEffort / model_reasoning_effort
//   - Gemini  : thinkingLevel / thinkingBudget
//   - pi      : the --model <id>:<level> thinking level
//
// The empty value means "not configured": no harness may substitute a level
// of its own choosing on the session's behalf.
type EffortLevel string

// EffortLevel constants. The ladder matches the reasoning-effort scale the
// upstream model APIs expose (Anthropic effort, OpenAI reasoning_effort):
// xhigh sits above high, and max is the highest tier a model offers.
const (
	EffortLow    EffortLevel = "low"
	EffortMedium EffortLevel = "medium"
	EffortHigh   EffortLevel = "high"
	EffortXHigh  EffortLevel = "xhigh"
	EffortMax    EffortLevel = "max"
)

// EffortLevels lists every known EffortLevel from lowest to highest.
func EffortLevels() []EffortLevel {
	return []EffortLevel{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax}
}

// Known reports whether e is one of the EffortLevels constants. The empty
// value (not configured) is not a known level.
func (e EffortLevel) Known() bool {
	for _, level := range EffortLevels() {
		if e == level {
			return true
		}
	}
	return false
}

// MCPServerConfig is one MCP server the provider should configure on
// session start. Providers that support MCP tool plugins inject these on
// session init (Claude: via --mcp-config; Codex: via config/batchWrite
// mcpStdioServers).
//
// Two transports are supported:
//   - stdio  — Command + Args + Env (the original / legacy shape)
//   - http   — URL + Headers (Streamable HTTP, used by the platform's
//     per-session MCP endpoint at /api/mcp/<sessionId> — see the A2A
//     per-session MCP ADR)
//
// Type is the discriminator. When empty it defaults to "stdio" so existing
// callers that only set Command/Args/Env keep working unchanged.
type MCPServerConfig struct {
	Name string `json:"name"`
	// Type is the transport shape. Either "stdio" (default) or "http".
	Type    string            `json:"type,omitempty"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	// URL is the HTTP MCP endpoint when Type == "http".
	URL string `json:"url,omitempty"`
	// Headers are HTTP headers to send on every MCP request. Typically
	// holds the Authorization bearer for the platform's MCP route.
	Headers map[string]string `json:"headers,omitempty"`
	// RequestTimeoutSeconds bounds Streamable HTTP calls that arrive
	// without a caller deadline (dial handshake, tools/list, and
	// tools/call without one). Zero uses the transport default (30s);
	// negative disables the fallback so a caller-owned context (cancel-only
	// or an explicit deadline) is the only bound. A slow-but-healthy tool
	// that outlives the default sets this higher instead of failing at the
	// shared ceiling.
	RequestTimeoutSeconds int `json:"requestTimeoutSeconds,omitempty"`
	// CloseTimeoutSeconds bounds the best-effort session DELETE on Close.
	// Zero uses the transport default (10s); negative disables the bound
	// (the DELETE rides the caller's cancellation only).
	CloseTimeoutSeconds int `json:"closeTimeoutSeconds,omitempty"`

	// protectedRuntimeMCPHeadersHelper is process-owned spawn authority. It is
	// deliberately absent from every serialized representation.
	protectedRuntimeMCPHeadersHelper string
}

// WithProtectedRuntimeMCPHeadersHelper returns a copied HTTP server carrying
// one process-owned native header-helper command.
func WithProtectedRuntimeMCPHeadersHelper(server MCPServerConfig, command string) (MCPServerConfig, error) {
	if server.Type != "http" || strings.TrimSpace(server.URL) == "" {
		return MCPServerConfig{}, errors.New("protected runtime MCP header helper requires an HTTP server")
	}
	if strings.TrimSpace(command) == "" {
		return MCPServerConfig{}, errors.New("protected runtime MCP header helper command is empty")
	}
	for name := range server.Headers {
		if strings.EqualFold(name, "Authorization") {
			return MCPServerConfig{}, errors.New("protected runtime MCP header helper conflicts with Authorization")
		}
	}
	server.protectedRuntimeMCPHeadersHelper = command
	return server, nil
}

// ProtectedRuntimeMCPHeadersHelper reports process-owned helper authority.
func ProtectedRuntimeMCPHeadersHelper(server MCPServerConfig) (string, bool) {
	command := server.protectedRuntimeMCPHeadersHelper
	return command, command != ""
}

// PermissionConfig is the runtime permission policy for the codex
// approval bridge. Verbatim port of CodexPermissionConfig from
// ../donmai-libraries/packages/core/src/templates/adapters.ts.
//
// Providers without NeedsPermissionConfig=true ignore this field.
type PermissionConfig struct {
	// AllowPatterns is the list of tool-call patterns auto-approved
	// without prompting (e.g. "Bash(pnpm:*)").
	AllowPatterns []string `json:"allowPatterns,omitempty"`

	// DisallowPatterns is the list of tool-call patterns auto-denied.
	DisallowPatterns []string `json:"disallowPatterns,omitempty"`

	// DefaultDecision is the fallback when no pattern matches.
	// Valid values: "allow" | "deny" | "prompt". Empty defaults to
	// "prompt" (provider-specific).
	DefaultDecision string `json:"defaultDecision,omitempty"`
}

// CodeIntelEnforcement is the Grep/Glob redirect-to-af_code_* config.
// When set, the provider's tool callback redirects native Grep/Glob
// calls to af_code_* tools until the agent has attempted code
// intelligence at least once.
type CodeIntelEnforcement struct {
	// EnforceUsage requires the agent to call at least one af_code_*
	// tool before native Grep/Glob is allowed.
	EnforceUsage bool `json:"enforceUsage"`

	// FallbackAfterAttempt allows native Grep/Glob after a single
	// af_code_* attempt, regardless of result.
	FallbackAfterAttempt bool `json:"fallbackAfterAttempt"`
}

// Spec is the input contract for Provider.Spawn.
//
// Verbatim port of the AgentSpawnConfig from the legacy TS providers/types.ts.
// Capability-gated: providers consume the fields they support;
// unsupported fields are silently ignored. The runner is responsible
// for not setting incompatible fields (gate on Capabilities before
// invoking Spawn).
//
// Source: ../donmai-libraries/packages/core/src/providers/types.ts
// (AgentSpawnConfig).
type Spec struct {
	// toolLifecycleProfileID is process-owned adapter selection. It never
	// travels on the session wire; prepared receipts retain the selected public
	// profile identity as ordinary digest-only authority.
	toolLifecycleProfileID string

	// PromptMode is the admitted session mode. Empty retains the legacy
	// Interactive-derived mode for non-receipted callers.
	PromptMode PromptSessionMode `json:"promptMode,omitempty"`

	// PreparedHarness is the host-persisted sole adaptation authority. Provider
	// PrepareHarness calls become idempotent application/equality checks.
	PreparedHarness *PreparedHarness `json:"-"`

	// SessionID is the platform lifecycle UUID for this session
	// (prompt.QueuedWork.SessionID): the same namespace the daemon adopts
	// shims under (sessionshim.Identity.SessionID) and the trust ledger
	// keys its owning-session rows on (provider/harness/claude
	// trustLedgerOwner). It is NOT the display name (SessionName) and NOT
	// the provider-native id (ProviderSessionID). Empty on legacy
	// dispatches; additive and omitempty so the wire round-trip is
	// unchanged for existing producers.
	SessionID string `json:"sessionId,omitempty"`
	// SessionName is the canonical user-facing name for the session. Harnesses
	// with a native naming surface project it at fresh startup; empty preserves
	// the harness's generated-name behavior.
	SessionName string `json:"sessionName,omitempty"`
	// NativeResume, when set, asks Provider.Resume to continue a prior
	// session's harness conversation from a staged copy of its retained
	// state. Nil on every ordinary spawn.
	NativeResume *NativeResume `json:"nativeResume,omitempty"`

	// ResumeFallbackPrompt is the first user turn of the fresh conversation
	// a session starts from when its automatic native resume does not start.
	// It is known before launch, so a prepared plan covers its exact text
	// (harnessAuthorityProjection): the fallback runs under the plan the
	// host approved, never under a prompt chosen after it. Empty when there
	// is no fallback or it keeps the session's prompt. Never serialized.
	ResumeFallbackPrompt string `json:"-"`

	// ResumeFallback starts the fallback conversation instead of resuming:
	// ApplyPreparedHarness delivers ResumeFallbackPrompt as the user prompt
	// once spec has passed the check of its plan. Whether a resume starts is
	// known only at launch, so the switch itself is not covered by the plan;
	// the only text it can select is. Never serialized.
	ResumeFallback bool `json:"-"`

	// UserTurn, when set, is what a resumed turn says instead of Prompt. It is
	// written after the plan was approved, so the plan does not cover it:
	// ApplyPreparedHarness checks spec as approved and only then puts the text in
	// the prompt's place. Never serialized.
	UserTurn *UserTurn `json:"-"`

	// Prompt is the task-specific directive.
	Prompt string `json:"prompt"`

	// Cwd is the working directory the agent session runs in.
	// Typically the runner's worktree path.
	Cwd string `json:"cwd"`

	// Env is the environment variable map merged onto the process
	// environment (after AGENT_ENV_BLOCKLIST filtering).
	Env map[string]string `json:"env"`

	// Autonomous indicates the session has no interactive user;
	// providers should disable user-input tools when true.
	Autonomous bool `json:"autonomous"`

	// SandboxEnabled enables the provider's default filesystem/network
	// sandbox.
	SandboxEnabled bool `json:"sandboxEnabled"`

	// SandboxLevel overrides the sandbox tier when SandboxEnabled is
	// true. Maps to provider-native policies.
	SandboxLevel SandboxLevel `json:"sandboxLevel,omitempty"`

	// ExecutionSecurity is the session's stamped execution-security levels
	// (ADR-2026-09-27-execution-security-levels.md). Nil is a work item
	// without the section, which reads as index 0 on every dimension.
	// PrepareHarness refuses a stamped level the exact harness cannot render
	// (RenderExecutionSecurity); the field is part of the prepared-harness
	// authority digest.
	ExecutionSecurity *ExecutionSecurity `json:"executionSecurity,omitempty"`

	// StartInBypass asks a human-controlled (non-Autonomous) interactive
	// session to start in the harness's bypass permission mode instead of
	// the CLI default. The runner sets it only when the work item requested
	// it AND the stamped toolApproval level is already "bypass"; harnesses
	// honour it only when Autonomous is false and re-check that stamp, so it
	// never widens what ExecutionSecurity allows. Autonomous sessions
	// already start in bypass and ignore it. False (the zero value) is the
	// pre-field behaviour.
	StartInBypass bool `json:"startInBypass,omitempty"`

	// RepositoryAuthority is the executor-owned per-repository filesystem
	// policy. Nil is the legacy singular-worktree path. Providers that do not
	// positively attest the named protocol/enforcement are denied before spawn.
	RepositoryAuthority *RepositoryAuthorityPolicy `json:"repositoryAuthority,omitempty"`

	// AllowedTools is the list of tool-call patterns auto-allowed
	// without prompting (Claude permission-pattern format
	// "Bash(prefix:glob)").
	AllowedTools []string `json:"allowedTools,omitempty"`

	// DisallowedTools is the list of tool-call patterns the provider
	// must reject.
	DisallowedTools []string `json:"disallowedTools,omitempty"`

	// ToolSurfaceRequired governs what happens when AllowedTools/
	// DisallowedTools cannot be delivered on the exact harness/mode profile
	// selected (agent/tool_adaptation.go legacyToolRequirements' "allowed-
	// tools"/"disallowed-tools" entries, keyed on
	// ToolLifecycleProfile.NativeToolPolicyDelivery). nil and true are the
	// SAME, unchanged behavior: an undeliverable tool surface is a required
	// entry, and AdaptToolLifecycle denies the whole spawn closed
	// (ToolDenialDeliveryUnsupported) naming the channel. Explicit false
	// marks the tool surface OPTIONAL: an undeliverable entry is still
	// receipted (Outcome: denied, Required: false — the existing "recorded,
	// not fatal" shape agent/tool_adaptation_test.go's
	// TestToolLifecycleMCPToolNamesUndeliverableIsRecordedNotFatal already
	// establishes for other legacy channels) but never fails admission — a
	// drop-with-receipt, never a deny. A caller that stamped
	// AllowedTools/DisallowedTools as a nice-to-have rather than a load-
	// bearing boundary sets this false so a harness/mode with no delivery for
	// it still spawns, honestly missing the surface rather than denied
	// outright.
	ToolSurfaceRequired *bool `json:"toolSurfaceRequired,omitempty"`

	// MCPServers is the list of stdio MCP servers the provider should
	// configure on session start.
	MCPServers []MCPServerConfig `json:"mcpStdioServers,omitempty"`

	// MCPToolNames is the list of fully-qualified MCP tool names
	// (e.g. "mcp__af-code-intelligence__af_code_get_repo_map") that
	// should be added to AllowedTools so autonomous agents can call
	// them.
	MCPToolNames []string `json:"mcpToolNames,omitempty"`

	// MaxTurns caps agentic turns (API round-trips) before the
	// provider stops. nil falls back to the provider default.
	MaxTurns *int `json:"maxTurns,omitempty"`

	// Model is the model identifier (e.g. "claude-sonnet-4-5"). Empty
	// falls back to provider/env default.
	Model string `json:"model,omitempty"`

	// Endpoint is the RESOLVED model-endpoint binding. nil == default
	// behavior: providers read Spec.Model / Spec.Env as before. nil is the
	// canonical "unset" sentinel; Spawn read sites gate on Endpoint == nil
	// (a non-nil pointer is treated as set — IsZero on the pointee is a
	// convenience, not the unset check). Read sites: the claude harness
	// projects the binding onto the CLI's serving-host env knobs
	// (direct/bedrock/vertex — provider/harness/claude/endpoint.go) and
	// the gemini harness routes the per-session generateContent URL
	// (direct/vertex — spawnURL in provider/harness/gemini/gemini.go), and
	// OpenCode injects a session-scoped generic openai-chat config. All three
	// honor Endpoint.Model over Spec.Model when set. Harnesses without a read
	// site (codex) still intentionally ignore the field.
	//
	// Declared as a POINTER (not a value) so the json:"endpoint,omitempty"
	// tag actually omits the field for pre-P1 producers — Go's encoding/json
	// never treats a non-pointer struct as "empty", so a value field would
	// always serialize "endpoint":{...} and break the wire round-trip
	// guarantee (P1-SPEC §6). nil is the canonical "unset" sentinel.
	Endpoint *EndpointBinding `json:"endpoint,omitempty"`

	// AuthMode is the auth mode the control plane resolved for this session
	// (byok, metered, shared, host-session or local). Empty when the dispatch
	// stamped none; harnesses then keep their historical behavior.
	//
	// A harness whose native CLI can authenticate either with a host login or
	// with a model-provider key reads it to decide which credential surface
	// its child may see. Under host-session or local the child authenticates
	// with the host's own CLI login, so no model-provider key and no
	// billing-redirecting base URL may reach it from ANY layer, a
	// supervisor-declared injection included: a key that rides along would
	// silently move the session onto API billing. Under byok, metered or
	// shared the declared credential is the session's auth and rides the
	// usual trusted layers. Read site: provider/harness/claude (auth_mode.go).
	AuthMode AuthMode `json:"authMode,omitempty"`

	// Effort is the normalized reasoning-effort tier. Honored only
	// when Capabilities.SupportsReasoningEffort is true.
	Effort EffortLevel `json:"effort,omitempty"`

	// Speed is the normalized service-speed tier (standard | fast |
	// ultrafast). Empty or standard sends nothing. A requested speed is
	// admitted only when the harness manifest declares service speed
	// support, and the harness refuses a value it cannot apply rather than
	// running at the standard tier.
	Speed SpeedLevel `json:"speed,omitempty"`

	// SpeedParam is the control plane's provider wire mapping for Speed
	// (e.g. {"service_tier":"priority"}). When present it overrides the
	// harness's default mapping for the neutral value; when absent the
	// harness applies its own default mapping. Ignored when Speed is empty
	// or standard.
	SpeedParam map[string]any `json:"speedParam,omitempty"`

	// ResponseSchema is the native structured-output JSON Schema for the
	// one-shot/structured lane (P4b). Honored ONLY by harnesses that
	// declare HarnessCaps.NativeJSONMode (the direct Gemini/Ollama harnesses over
	// responseSchema and ollama's format, plus codex's turn/start
	// outputSchema) — they set the protocol's structured primitive so
	// output is constrained server-side (STRICT).
	// Harnesses without NativeJSONMode ignore it and rely on the soft prompt
	// instruction SpawnComplete appends. nil/empty == today's free-text
	// behavior; additive and omitempty so the wire round-trip is unchanged
	// for every existing producer, and interactive (non-one-shot) Spawns
	// never set it.
	ResponseSchema json.RawMessage `json:"responseSchema,omitempty"`

	// Instructions carries the harness-neutral intents of the interaction
	// contract (plan mode, approvals, tool policy). Nil means none; each
	// adapter's TranslateInstructions reports how it honours each one.
	Instructions *Instructions `json:"instructions,omitempty"`

	// Interactive requests spawn-under-PTY with a live interactive
	// session surface (interactive-attach-v1; see agent/interactive.go).
	// Honored only by harnesses whose manifest declares PTY transport
	// capability — others ignore it (capability-gated, the same rule as
	// every other Spec field). nil == today's pipe-spawn behavior;
	// additive and omitempty so the wire round-trip is unchanged for
	// every existing producer.
	Interactive *InteractiveSpec `json:"interactive,omitempty"`

	// Attendance says whether a person can answer the session's terminal.
	// Only AttendanceUnattended changes anything: a provider then fails a
	// spawn that would stop at a question instead of starting it. It does
	// not select a prompt mode, a permission or a tool.
	Attendance Attendance `json:"attendance,omitempty"`

	// RequiresLiveNotice declares that this session must be REACHABLE while
	// it runs: something upstream holds a handle to it and may need to
	// deliver a message into the live session (peer coordination, an operator
	// steer, a recalled memory block).
	//
	// It is validated, not honored: ValidateSpecCapabilities denies the Spec
	// when the selected harness declares no notice-delivery mechanism (or has
	// not declared one at all), so an unreachable agent is refused at
	// admission instead of launched and quietly written off. Harnesses do not
	// read this field; the composing layer sets it from whether a coordination
	// handle exists, and the harness's own
	// HarnessCaps.NoticeDelivery answers whether that is satisfiable.
	//
	// false == today's behavior for every existing producer (additive,
	// omitempty, wire round-trip unchanged).
	RequiresLiveNotice bool `json:"requiresLiveNotice,omitempty"`

	// BaseInstructions are persistent system instructions
	// (Codex thread/start ‘instructions'). Honored only when
	// Capabilities.NeedsBaseInstructions is true.
	BaseInstructions string `json:"baseInstructions,omitempty"`

	// SystemPromptAppend is appended to the system prompt after
	// standard instruction sections (sourced from
	// RepositoryConfig.systemPrompt).
	SystemPromptAppend string `json:"systemPromptAppend,omitempty"`

	// InitialContext is session context delivered ONCE with the first
	// turn's user input rather than via the persistent system prompt.
	// Use it for large, volatile, reference-style context (e.g. recalled
	// agent memory) that the model needs available but that must NOT be
	// re-sent on every model turn.
	//
	// Honored only by providers that declare
	// Capabilities.SupportsTurnInputContext — i.e. those whose wire
	// protocol re-includes the system prompt on every turn (codex's
	// baseInstructions). For providers without that split the runner
	// folds the same content into the system prompt instead, so callers
	// never have to branch on provider identity. Keeping this content out
	// of the system-prompt prefix avoids O(turns × prefix) token
	// amplification on long codex sessions.
	InitialContext string `json:"initialContext,omitempty"`

	// PermissionConfig is the structured permission policy for
	// providers that consume one (Codex approval bridge).
	PermissionConfig *PermissionConfig `json:"permissionConfig,omitempty"`

	// CodeIntelEnforcement enables the af_code_* redirect for
	// providers that support it.
	CodeIntelEnforcement *CodeIntelEnforcement `json:"codeIntelligenceEnforcement,omitempty"`

	// ProviderConfig is provider-specific settings from the matched
	// model profile, read only by the harness that names a key (e.g.
	// codex's cyberAccessProgram). It is not a speed control: a serving
	// tier rides Speed / SpeedParam, and no harness reads a speed or
	// service-tier key from here.
	ProviderConfig map[string]any `json:"providerConfig,omitempty"`

	// SubAgentProvider names the provider for spawned sub-agents when
	// different from the parent. Used by coordination templates.
	SubAgentProvider ProviderName `json:"subAgentProvider,omitempty"`

	// OnProcessSpawned is an optional callback that fires once the
	// provider has spawned its underlying process; used by the runner
	// to capture PIDs for metrics. Not serialized.
	OnProcessSpawned func(pid int) `json:"-"`

	// ProviderPolicy is the optional parsed policy block for this session.
	// Nil means no block was sent and every query allows (legacy behaviour).
	ProviderPolicy *ProviderPolicy `json:"providerPolicy,omitempty"`

	// PromptPlan keeps harness protocol, base-instruction authority, role
	// intent, initial context, user task, and ordered harness amendments
	// distinct until the exact harness/mode adapter compiles them. A nil plan
	// uses the lossless legacy projection of Prompt, BaseInstructions,
	// SystemPromptAppend, and InitialContext.
	PromptPlan *PromptPlan `json:"promptPlan,omitempty"`

	// PromptReceipt is the immutable, digest-only result of pre-spawn prompt
	// adaptation. It is populated by the provider adapter and intentionally
	// omitted from the spawn wire.
	PromptReceipt *PromptDeliveryReceipt `json:"-"`

	// OnPromptAdapted observes both ready and denied receipts before the
	// provider starts a process or delivers prompt bytes. Returning an error
	// fails closed, allowing the runner to require durable receipt storage.
	OnPromptAdapted func(PromptDeliveryReceipt) error `json:"-"`

	// ToolLifecyclePlan carries explicit tool-plugin, hook, lifecycle, replay,
	// and cleanup requirements that are not expressible through the legacy
	// Spec fields above. Non-empty AllowedTools, DisallowedTools,
	// PermissionConfig, MCPServers, and MCPToolNames are always required inputs
	// even when this plan is nil; the exact harness adapter must apply or deny
	// them before spawn.
	ToolLifecyclePlan *ToolLifecyclePlan `json:"toolLifecyclePlan,omitempty"`

	// CapabilityRuntimeMaterializations are process-only configurations
	// reconstructed from verified operational bytes. They never enter Spec JSON.
	CapabilityRuntimeMaterializations []CapabilityRuntimeMaterializationV1 `json:"-"`

	// ToolLifecycleReceipt is the immutable, digest-only result of pre-spawn
	// tool/MCP/lifecycle admission. Runtime and cleanup requirements are denied
	// until a durable runtime-evidence promotion path can prove them; it is
	// never sent over the legacy spawn wire.
	ToolLifecycleReceipt *ToolLifecycleReceipt `json:"-"`

	// OnToolLifecycleAdapted observes both ready and denied receipts before
	// credential delivery or process spawn. Returning an error fails closed.
	OnToolLifecycleAdapted func(ToolLifecycleReceipt) error `json:"-"`

	// DependencyPreparation is the bounded post-acquire dependency-install
	// outcome the runner carries into spawn. It is a runtime-only channel
	// on the prepared-harness lane: deliberately ABSENT from
	// harnessAuthorityProjection (agent/prepared_harness.go), because the
	// install runs after admission compiles the host authority and no
	// post-admission prompt mutation may disturb the authority digest
	// ApplyPreparedHarness verifies. ApplyPreparedHarness projects the
	// failed/timed_out recovery handoff from this field AFTER the
	// equality check passes; ready, skipped, and nil outcomes are
	// no-ops. The legacy (non-receipted) lane never sets it — it injects
	// the same handoff at composition time, where no digest exists to
	// disturb. Never serialized: process-only, like the receipts.
	DependencyPreparation *DependencyPreparation `json:"-"`

	// AdditionalExtensions is an ORDERED list of additional extensions
	// delivered to a harness whose spawn surface loads host-side extensions
	// (currently pi; provider/harness/pi). Per
	// ADR-2026-08-12-pi-extension-delivery-seam-and-capability-pack-boundary.md
	// D1, this generalizes the mechanism pi's own embedded trust-boundary
	// extension already used for its one consumer: absolute-path or
	// inline-source delivery, both digest-verified AFTER materialization
	// (see ExtensionDelivery), with the harness's own trust-boundary
	// extension always loading first. nil/empty is inert for every producer
	// (additive, omitempty, wire round-trip unchanged) — a harness without a
	// host-side extension API is untouched by an absent list, exactly like
	// every other capability-gated Spec field. A NON-empty list is no longer
	// silently ignored by a harness that lacks the surface: it is routed
	// through the same generic tool-lifecycle plan every other tool/MCP/
	// policy channel uses (legacyToolRequirements, ToolChannelToolPlugin) —
	// admitted and receipted when the exact profile declares
	// ToolPluginDelivery, denied closed before spawn when it does not. Per
	// D5.5 there is still no cross-harness "supports extensions" boolean;
	// only the exact profile's ToolPluginDelivery answers the question.
	AdditionalExtensions []ExtensionDelivery `json:"additionalExtensions,omitempty"`

	// Skills is the session's skill delivery (skill_delivery.go): the pure
	// per-skill plan PlanSkillDelivery computed for this exact harness, and
	// the content of every skill it delivers natively. Skills the plan left
	// on the prompt are already folded into SystemPromptAppend; the exact
	// adapter's SkillMaterializer writes and verifies the native ones before
	// the child starts. The plan is part of the harness authority digest
	// ("skills"). Nil — no skills and no repository policy on the work item —
	// is inert for every harness.
	Skills *SkillDelivery `json:"skills,omitempty"`
}

// WithToolLifecycleProfile returns a copy selecting one manifest-declared
// tool lifecycle profile. Selection is process-only and fails later if the
// exact profile is unavailable for the Spec's mode.
func WithToolLifecycleProfile(spec Spec, profileID string) Spec {
	spec.toolLifecycleProfileID = profileID
	return spec
}

// ToolLifecycleProfileID reports the process-selected profile identity.
func ToolLifecycleProfileID(spec Spec) string { return spec.toolLifecycleProfileID }

// CacheWriteSplit validates a provider-reported split of cache writes by
// lifetime against the reported total. The provider's rule is that the total
// equals the sum of the per-lifetime values, so a split is returned only when
// no count is negative and the two parts sum to the total. Otherwise (absent,
// short, over, or negative) it returns zeros: the caller keeps the total and
// leaves the split unset rather than inferring one.
func CacheWriteSplit(total, fiveMin, oneHour int64) (int64, int64) {
	if total < 0 || fiveMin < 0 || oneHour < 0 || fiveMin+oneHour != total {
		return 0, 0
	}
	return fiveMin, oneHour
}

// CacheWriteSplitMissing reports whether a line or call that counted cache
// writes has no valid per-lifetime split to contribute (see CacheWriteSplit).
// A meter that sums lines uses it to report its summed split as unset: once
// any counted line has cache writes without a valid split, the summed split
// can no longer add up to the summed total.
func CacheWriteSplitMissing(total, fiveMin, oneHour int64) bool {
	f, h := CacheWriteSplit(total, fiveMin, oneHour)
	return total > 0 && f+h == 0
}

// CostData mirrors AgentCostData from the legacy TS providers/types.ts.
//
// All fields are optional; providers populate what they have available.
//
// Token accounting rule: InputTokens excludes cache read and cache write
// tokens (those ride CachedInputTokens and CacheWriteTokens); ReasoningTokens
// is a count inside OutputTokens, never an additive extra — totals must never
// add it twice.
type CostData struct {
	InputTokens       int64 `json:"inputTokens,omitempty"`
	OutputTokens      int64 `json:"outputTokens,omitempty"`
	CachedInputTokens int64 `json:"cachedInputTokens,omitempty"`
	CacheWriteTokens  int64 `json:"cacheWriteTokens,omitempty"`
	// CacheWrite5mTokens and CacheWrite1hTokens split CacheWriteTokens by
	// cache lifetime (five-minute and one-hour writes). They are additive:
	// CacheWriteTokens stays the total, so a consumer that ignores them sees
	// the same figures as before. Invariant: when either split field is set,
	// the two sum to CacheWriteTokens; when both are zero and the total is
	// not, the split was not reported and must not be inferred. A summing
	// meter reports a final result's valid split as authoritative; otherwise
	// a counted call with cache writes and no valid split leaves it unset.
	CacheWrite5mTokens int64   `json:"cacheWrite5mTokens,omitempty"`
	CacheWrite1hTokens int64   `json:"cacheWrite1hTokens,omitempty"`
	ReasoningTokens    int64   `json:"reasoningTokens,omitempty"`
	TotalCostUsd       float64 `json:"totalCostUsd,omitempty"`
	NumTurns           int     `json:"numTurns,omitempty"`
}

// DependencyPreparation is the bounded outcome of post-acquire
// dependency preparation. It is a closed per-ecosystem object: each key
// names a detected ecosystem ("pnpm", "go", in install order) and each
// value is one of the closed outcome vocabulary below. Only detected
// ecosystems appear as keys; undetected ecosystems are omitted, never
// empty or null. It carries no command output and no error text by
// construction.
type DependencyPreparation struct {
	Pnpm string `json:"pnpm,omitempty"`
	Go   string `json:"go,omitempty"`
}

// Closed dependency-preparation outcome vocabulary. ready means the
// ecosystem's install exited zero; failed means a non-zero exit or start
// error; timed_out means the install context expired (including parent
// cancellation mid-install); the skipped pair means no install was
// attempted for a detected ecosystem. A nil *DependencyPreparation
// (omitted on the wire) means no ecosystem was detected.
const (
	DependencyPreparationReady           = "ready"
	DependencyPreparationFailed          = "failed"
	DependencyPreparationTimedOut        = "timed_out"
	DependencyPreparationSkippedReadOnly = "skipped_read_only"
	DependencyPreparationSkippedSecurity = "skipped_security"
)

// Result is the runner's final session-result shape, distinct from the
// per-provider terminal ResultEvent.
//
// The runner builds this from the terminal Event plus side-channel data
// (worktree path, backstop report, quality report, WORK_RESULT marker)
// and posts it to the platform via POST /api/sessions/<id>/completion
// (see F.1.1 §6).
type Result struct {
	// Status is the terminal session status. Drives platform-side
	// agent_session.status mutations downstream of /completion.
	// Valid values: "completed" | "failed" | "stopped".
	Status string `json:"status"`

	// ProviderName identifies which provider produced this result.
	ProviderName ProviderName `json:"providerName"`

	// ProviderSessionID is the provider-native session id (Claude UUID,
	// Codex thread id) captured from InitEvent.
	ProviderSessionID string `json:"providerSessionId,omitempty"`

	// WorktreePath is the absolute path of the worktree the session
	// ran in. Useful for debugging and for the
	// PreserveWorktreeOnFailure path.
	WorktreePath string `json:"worktreePath,omitempty"`

	// WorkareaRoot is the additive session-owned lifecycle root. It equals
	// WorktreePath only for a retained legacy flat workarea; WorktreePath keeps
	// carrying the selected repository CWD for old readers.
	WorkareaRoot string `json:"workareaRoot,omitempty"`

	// PullRequestURL is the URL of the PR opened (by the agent or the
	// backstop). Empty when no PR exists.
	PullRequestURL string `json:"pullRequestUrl,omitempty"`

	// CommitSHA is the head commit sha of the work branch when known.
	CommitSHA string `json:"commitSha,omitempty"`

	// BaseSHA is the provision-time commit the session workarea was created
	// from: the exact tip selected by the explicit BaseRef at launch. It is
	// the branch point, not the terminal head — the agent may have committed
	// by the time CommitSHA is captured. Empty when no explicit-base receipt
	// was produced (repository-free work or a launch without BaseRef); omitted
	// for mixed-version compatibility. Old platforms ignore it.
	BaseSHA string `json:"baseSha,omitempty"`

	// Summary is a short human-readable summary of the work done.
	Summary string `json:"summary,omitempty"`

	// ExecutionSecurity is the per-dimension execution-security report the
	// runner computed before spawn (ADR-2026-09-27-execution-security-levels.md
	// D4): the stamped level, the level achieved and the layers enforcing it.
	// Present only for stamped work that reached rendering.
	ExecutionSecurity *ExecutionSecurityReport `json:"executionSecurity,omitempty"`

	// ExecutionSecurityRefusal is the typed refusal of a session refused
	// before spawn for its stamped execution-security levels: the closed code
	// and the dimensions it names. The status post carries it so the refusal
	// is terminal and typed, never parsed out of Error.
	ExecutionSecurityRefusal *ExecutionSecurityRefusal `json:"executionSecurityRefusal,omitempty"`

	// WorkResult is the QA/acceptance verdict. Valid values:
	// "passed" | "failed" | "unknown". Drives the acceptance gate on
	// the platform side.
	WorkResult string `json:"workResult,omitempty"`

	// ReviewVerdict is the review outcome for review work (qa/acceptance):
	// one of "APPROVE" | "APPROVE_WITH_FOLLOWUPS" | "REQUEST_CHANGES".
	// It rides next to the pass/fail WorkResult so graders, the scorecard
	// and reviewer calibration can read it without scraping prose.
	// Empty for non-review work or when the agent gave no review verdict.
	// Additive — old platforms ignore it.
	ReviewVerdict string `json:"reviewVerdict,omitempty"`

	// ContinuationOutcome classifies a completed continue-mode run that
	// delivered no new pull request work: "no_op" when a passed turn
	// left the continued pull request unchanged (or merged only), and
	// "fixed_in_place" when a passed turn left a pull request that was
	// already a draft with the run's own delivered code on it. Empty on
	// every other run. Additive — old platforms ignore it.
	ContinuationOutcome string `json:"continuationOutcome,omitempty"`

	// DeliveryOutcome classifies the delivery step when a session finishes
	// without opening a pull request (for example DeliveryOutcomeNoChanges
	// when the session branch has zero commits beyond its base). Empty on
	// every other run. Additive — old platforms ignore it.
	DeliveryOutcome DeliveryOutcome `json:"deliveryOutcome,omitempty"`

	// ToolCalls counts the tool calls the session made across every
	// stream: the initial turn, injected turns, continuations and
	// in-session retries. Always serialized (no omitempty) so a zero
	// reads as "did nothing" rather than unknown.
	ToolCalls int `json:"toolCalls"`

	// GenerationIDs are the bounded, distinct native response ids observed
	// during an endpoint-bound session, in first-observed order.
	GenerationIDs []string `json:"generationIds,omitempty"`

	// Cost rolls up token usage and dollars across the session.
	Cost *CostData `json:"cost,omitempty"`

	// Model is the last model observed in native response metadata, independent
	// of the requested model. Empty when the harness did not report one.
	Model string `json:"model,omitempty"`

	// FailureMode classifies why a non-completed session failed.
	// Enum values are owned by runner/failure.go.
	FailureMode string `json:"failureMode,omitempty"`

	// BackstopReport captures what the post-session backstop did,
	// if it ran.
	BackstopReport *BackstopReport `json:"backstopReport,omitempty"`

	// QualityReport captures the test/typecheck/lint deltas vs the
	// session-start baseline.
	QualityReport *QualityReport `json:"qualityReport,omitempty"`

	// Error is the human-readable error message when Status is
	// "failed".
	Error string `json:"error,omitempty"`

	// Upstream is the structured endpoint error (HTTP status, provider
	// code, truncated provider message, reset time) of a session that
	// failed because the model endpoint refused or throttled it. Nil on
	// every other run. Additive — old platforms ignore it.
	Upstream *UpstreamError `json:"upstream,omitempty"`

	// FinalProvider names the provider the session's model calls last
	// identified from native response evidence
	// (LlmCallEvent.ResponseModelProvider): the provider the wire response
	// itself named. It is the answer to "which upstream provider served"
	// when the harness exposes it — never the admitted binding's company
	// and never the harness-reported System, which names the configured
	// selection (or a harness constant) even on a gateway-routed session.
	// Empty when no call carried response-provider evidence — the common
	// case today, since most harnesses report only the configured
	// selection. Additive — old platforms ignore it.
	FinalProvider string `json:"finalProvider,omitempty"`

	// FinalModel is the served model id paired with FinalProvider: the
	// native served id (LlmCallEvent.ResponseModel) when the wire served
	// a different id than requested, else the requested id. Empty when
	// no call reported one. Additive — old platforms ignore it.
	FinalModel string `json:"finalModel,omitempty"`

	// ProviderAttempts totals the serving attempts behind the session's
	// model calls (LlmCallEvent.Attempts: 1 per model request; a failed
	// auto-retry surfaces as its own error call, so the sum still counts
	// every attempt). Only calls that reported a positive count
	// contribute; zero means no call reported (unknown) — never "zero
	// attempts". Additive — old platforms ignore it.
	ProviderAttempts int `json:"providerAttempts,omitempty"`

	// Manifest is the structured turn-result manifest the agent wrote to
	// `.agent/turn-result.json`, when one was present + valid (W3 —
	// deterministic turn outcome). The runner parses + validates it
	// (runner/manifest.go) and folds its verdict/summary/PR onto the scalar
	// fields above; this field carries the manifest VERBATIM so the platform's
	// `applyTurnManifest` route receives the structured object (idempotent by
	// content hash) instead of re-deriving it from the scalars. nil when no
	// manifest was written. Additive — old platforms ignore it.
	Manifest *TurnManifest `json:"manifest,omitempty"`

	// TurnContinuations counts the follow-up prompts the runner sent because
	// a turn ended before the work was finished. nil when none was needed.
	// Additive — old platforms ignore it.
	TurnContinuations *TurnContinuations `json:"turnContinuations,omitempty"`

	// MessageTurns counts the turns that messages for the session started in
	// this run, apart from the turns the runner asked for (TurnContinuations).
	// Messages that share a turn count once, and a turn that only recalled
	// memory started does not count. Interactive and interview sessions are
	// not counted. The runner sets no limit on it. Additive — old platforms
	// ignore it.
	MessageTurns int `json:"messageTurns,omitempty"`

	// BudgetBreach names the session budget cap the runner stopped the
	// session at. With Status "failed" (FailureMode "budget-exceeded") it is
	// the reason the session failed. With Status "completed" the work was
	// delivered — a verified pull request and a passed turn result — before
	// the cap was reached: the session ended completed, over its budget. nil
	// when the session stayed within its budget. Additive — old platforms
	// ignore it.
	BudgetBreach *BudgetBreach `json:"budgetBreach,omitempty"`

	// Resumable reports whether a retry of this failed session loses no work:
	// either the runner preserved the session's work on a dedicated resume
	// target (ResumeCheckpoint), or the session left nothing of its own to
	// preserve (no change, or verdict-only work that owes no commit). Today it
	// is set on provider-error failures. False when the session's work could
	// not be preserved. Additive — old platforms ignore it.
	Resumable bool `json:"resumable,omitempty"`

	// ResumeCheckpoint identifies the checkpoint a retryable failure preserved:
	// the branch name and head commit the platform can resume from. Nil when no
	// retry checkpoint was created, including when there was nothing to
	// preserve. Additive — old platforms ignore it.
	ResumeCheckpoint *ResumeCheckpoint `json:"resumeCheckpoint,omitempty"`

	// WIPRef identifies unpublished work preserved before teardown. Additive; old platforms ignore it.
	WIPRef *WIPRef `json:"wipRef,omitempty"`

	// PostSessionWarnings records non-fatal preservation and post-session errors.
	// Additive; old platforms ignore it.
	PostSessionWarnings []string `json:"postSessionWarnings,omitempty"`

	// SeatBudget is the per-seat resource budget this session ran under:
	// the posture (enforced | best-effort | none) with the values. The
	// worker reports what the seat actually got, so the platform can see
	// it. Nil when the seat carried no budget. Additive — old platforms
	// ignore it.
	SeatBudget *SeatBudgetReport `json:"seatBudget,omitempty"`

	// PreparationSeconds is how long the session spent preparing before
	// the agent started: workarea provisioning, dependency installs and
	// prompt assembly, in whole seconds. Zero is omitted so a result that
	// never recorded the phase stays byte-identical. Additive — old
	// platforms ignore it.
	PreparationSeconds int64 `json:"preparationSeconds,omitempty"`

	// DependencyPreparation is the bounded outcome of post-acquire
	// dependency preparation (runner dependency install step). It names
	// the per-ecosystem install outcome for every detected ecosystem:
	// ready when the install exited zero, failed on a non-zero exit or
	// start error, timed_out when the install context expired,
	// skipped_read_only when the selected repository forbids writes,
	// skipped_security when the execution-security gate forbids host
	// installs. Nil when no ecosystem was detected (nothing to prepare)
	// so old results stay byte-identical. Bounded by construction:
	// per-ecosystem outcomes only, never raw tool output or error text.
	// Additive — old platforms ignore it.
	DependencyPreparation *DependencyPreparation `json:"dependencyPreparation,omitempty"`

	// ExitCode is the headless process exit when one existed. Nil when no
	// process existed (a spawn failure) or the harness reported none:
	// never zero for a spawn failure and never an invented agent verdict.
	// Additive — old platforms ignore it.
	ExitCode *int `json:"exitCode,omitempty"`

	// OutputTail is the redacted, bounded diagnostic tail of a failed
	// headless run. Empty on every other run. Bounded by the
	// operator-facing byte/line limits and redacted before transport.
	// Additive — old platforms ignore it.
	OutputTail string `json:"outputTail,omitempty"`

	// FailurePhase names where a failure was decided (for example
	// "spawn", "provision" or "stream"). Empty on success.
	// Additive — old platforms ignore it.
	FailurePhase string `json:"failurePhase,omitempty"`

	// FailureDecidedBy names who decided a failure (for example
	// "runner"). Empty on success. Additive — old platforms ignore it.
	FailureDecidedBy string `json:"failureDecidedBy,omitempty"`

	// FailureCode is a short stable code for the cause within FailureMode, for a
	// platform that treats this cause in its own way. Empty when there is none.
	// Additive — old platforms ignore it.
	FailureCode string `json:"failureCode,omitempty"`
}

// WIPRef identifies a reserved remote ref preserving a failed session.
// Additive; old platforms ignore it.
type WIPRef struct {
	Ref       string `json:"ref"`
	CommitSHA string `json:"commitSha"`
}

// ResumeCheckpoint identifies the branch + head commit a retryable session
// failure was preserved on for a later resume.
type ResumeCheckpoint struct {
	// Branch is the public branch name carrying the checkpoint, e.g.
	// "wip/<session-id>".
	Branch string `json:"branch"`
	// CommitSHA is the head commit on Branch.
	CommitSHA string `json:"commitSha"`
}

// BudgetBreach is the budget cap a session ran into.
type BudgetBreach struct {
	// Cap names the cap: "max-tokens", "max-duration-seconds" or
	// "max-sub-agents".
	Cap string `json:"cap"`
	// Detail is the human-readable breach, e.g.
	// "max-tokens exceeded: observed=5010000 limit=5000000".
	Detail string `json:"detail,omitempty"`
}

// SeatBudgetReport is the per-seat resource budget one session ran under.
// The worker reports what the seat actually got: the posture plus the
// values. Secret-free; safe for the session result.
type SeatBudgetReport struct {
	// Mode is enforced | best-effort | none.
	Mode string `json:"mode"`
	// CPUs is the whole-core seat share.
	CPUs int `json:"cpus,omitempty"`
	// MemoryMB is the seat memory ceiling in mebibytes. Zero means no cap.
	MemoryMB int `json:"memoryMb,omitempty"`
	// Detail is a short human line: which placement enforces the budget
	// on Linux, which knobs carry it on macOS.
	Detail string `json:"detail,omitempty"`
}

// TurnContinuations records the runner-driven follow-up turns of a session
// whose turns ended unfinished: "continue the task" prompts after a turn that
// stopped early (no turn-result manifest, no pull request, no verdict) and
// retries after a turn that ended on a model provider error.
type TurnContinuations struct {
	// Continued counts the continuation prompts sent in total.
	Continued int `json:"continued"`
	// Unproductive is the streak, at the end of the session, of consecutive
	// continuation prompts whose turn made no tool call and ended
	// unfinished. A turn with a tool call resets it.
	Unproductive int `json:"unproductive"`
	// Retried counts the retries sent after a provider error.
	Retried int `json:"retried"`
	// Limit is the bound the runner applied to Unproductive and,
	// separately, to Retried.
	Limit int `json:"limit"`
	// Ceiling is the bound the runner applied to Continued; zero when the
	// session had no ceiling.
	Ceiling int `json:"ceiling"`
	// Exhausted is set when a turn still ended unfinished once one of those
	// bounds was reached; the session then ended as failed, its failure mode
	// naming the bound.
	Exhausted bool `json:"exhausted,omitempty"`
	// NarrationNudges counts the narration-only nudges sent in total: one
	// automatic continuation after a development turn that ended on a
	// narration-only assistant message with no new commit or pull request.
	// Additive — old platforms ignore it.
	NarrationNudges int `json:"narrationNudges,omitempty"`
	// NotDelivered says why the last follow-up prompt did not reach the agent,
	// or is empty. No turn followed it, so the turn before it stayed as it
	// ended. Additive — old platforms ignore it.
	NotDelivered string `json:"notDelivered,omitempty"`
}

// TurnManifest is the deterministic turn-outcome the agent writes to
// `.agent/turn-result.json` (W3). It is the wire-canonical shape carried on
// [Result.Manifest] and posted to the platform; the runner's parse + validate
// surface (runner/manifest.go `ParseManifest`) is a type alias of this struct,
// so there is a single source of truth for the contract across the agent (wire)
// and runner (parse) layers.
//
// Field discipline: keep this MINIMAL. Only the agent-owned half of the session
// completion contract belongs here (verdict, summary, the artifacts the agent
// produced). Runner-owned signals (cost, provider session id, failure-mode
// classification) stay on [Result] proper, not in the manifest. A breaking
// change bumps SchemaVersion.
//
// Canonical: donmai-architecture/ADR-2026-06-15-turn-result-manifest.md
// (boundary: shared) + 013-orchestrator-and-governor.md § "completion
// contracts".
type TurnManifest struct {
	// SchemaVersion is the manifest schema version. REQUIRED — a missing or
	// unrecognised version is a validation failure so an older runner never
	// mis-reads a newer breaking schema.
	SchemaVersion int `json:"schemaVersion"`

	// Verdict is the agent's self-reported turn verdict. REQUIRED. One of
	// "passed" | "failed" | "blocked" — the same vocabulary as the legacy
	// WORK_RESULT marker, so the platform consumes either channel uniformly.
	Verdict string `json:"verdict"`

	// Summary is a short human-readable summary of what the turn did. Optional.
	Summary string `json:"summary,omitempty"`

	// BlockedReason is the reason the agent declined, present only when
	// Verdict == "blocked". Surfaced to the operator on the needs-clarification
	// path. Optional.
	BlockedReason string `json:"blockedReason,omitempty"`

	// PullRequestURL is the URL of the PR the agent opened, when any. Optional.
	PullRequestURL string `json:"pullRequestUrl,omitempty"`

	// CommitSHA is the head commit sha of the work branch when the agent knows
	// it. Optional — advisory; the runner's post-backstop capture wins.
	CommitSHA string `json:"commitSha,omitempty"`

	// ReviewVerdict is the structured review outcome for review work
	// (qa/acceptance): one of "APPROVE" | "APPROVE_WITH_FOLLOWUPS" |
	// "REQUEST_CHANGES". Optional — empty when the agent gave no review
	// verdict. It rides next to Verdict so graders, the scorecard and
	// reviewer calibration can read it without scraping prose.
	ReviewVerdict string `json:"reviewVerdict,omitempty"`

	// Repositories optionally carries the agent-owned outcome per declared
	// repository. Absent retains schemaVersion 1 semantics: scalar artifacts
	// apply to the selected repository.
	Repositories *[]TurnManifestRepository `json:"repositories,omitempty"`

	// Findings is the structured per-finding breakdown of a review (the
	// control plane's review-findings contract). Optional. Each element is
	// decoded tolerantly — a malformed finding never fails the manifest —
	// and the runner normalizes, orders (blocking first) and bounds the list
	// before posting (runner.NormalizeManifestFindings).
	//
	// The field is tri-state on the wire, so the control plane can tell "the
	// review found nothing" from "the agent said nothing about findings":
	//   - nil (absent, null, or not an array): the key is omitted — unknown;
	//   - non-nil and empty (the agent wrote `[]`): posted as `"findings":[]`
	//     — known empty;
	//   - non-empty: posted as the list.
	//
	// `omitzero` (not `omitempty`) carries that distinction: it omits only a
	// nil slice, where `omitempty` would also drop the explicit empty list.
	//
	// It is decoded only from the exact-case "findings" member; see
	// [TurnManifest.UnmarshalJSON].
	Findings TurnManifestFindings `json:"findings,omitzero"`
}

// UnmarshalJSON decodes a manifest with the standard rules for every field
// except Findings, which it reads ONLY from the exact-case "findings" member.
//
// encoding/json matches object keys case-insensitively, so without this an
// agent-written `"findings":null,"Findings":[]` would let the non-canonical
// member overwrite the canonical one and post "known empty" for a manifest
// whose findings were unknown (and a trailing `"Findings":[]` would erase a
// canonical list of real findings). Case variants of the key are ignored.
// Duplicate exact-case "findings" members follow standard JSON decoding:
// the last one wins. A malformed findings value never fails the manifest
// ([TurnManifestFindings.UnmarshalJSON] never errors).
func (m *TurnManifest) UnmarshalJSON(data []byte) error {
	if string(bytes.TrimSpace(data)) == "null" {
		return nil
	}
	// plain has TurnManifest's fields but not this method, so decoding into
	// it cannot recurse.
	type plain TurnManifest
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return fmt.Errorf("decode turn manifest: %w", err)
	}
	p.Findings = nil
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return fmt.Errorf("decode turn manifest members: %w", err)
	}
	if raw, ok := members["findings"]; ok {
		if err := p.Findings.UnmarshalJSON(raw); err != nil {
			return fmt.Errorf("decode turn manifest findings: %w", err)
		}
	}
	*m = TurnManifest(p)
	return nil
}

// TurnManifestFindings is the manifest's findings list. It decodes
// tolerantly: a value that is not a JSON array (null, an object, a string)
// decodes to nil rather than failing the manifest, so an agent that writes
// `"findings": "none"` keeps its summary and verdicts. Such a value is
// treated as ABSENT, not as an empty list: only a real JSON array `[]` means
// "reviewed, nothing found", so a prose placeholder can never be posted as a
// clean review.
type TurnManifestFindings []TurnManifestFinding

// UnmarshalJSON decodes a JSON array of findings and discards any other
// value. A JSON `[]` decodes to a non-nil empty list (known empty); null and
// every non-array value decode to nil (absent). It never returns an error.
func (fs *TurnManifestFindings) UnmarshalJSON(data []byte) error {
	// encoding/json decodes `[]` into a non-nil empty slice and `null` into
	// nil; both are what the tri-state needs. Element decoding is tolerant,
	// so the only error left is a non-array value, which becomes nil.
	var list []TurnManifestFinding
	if json.Unmarshal(data, &list) != nil {
		list = nil
	}
	*fs = list
	return nil
}

// TurnManifestFinding is one review finding. JSON names match the control
// plane's finding contract: category and severity are what it keys on; id
// (B1, B2, …), title and fix are the gate row; path and line locate it.
type TurnManifestFinding struct {
	ID       string `json:"id,omitempty"`
	Category string `json:"category,omitempty"`
	Severity string `json:"severity,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
	Blocking *bool  `json:"blocking,omitempty"`
	Title    string `json:"title,omitempty"`
	Fix      string `json:"fix,omitempty"`
}

// UnmarshalJSON decodes a finding tolerantly: each field keeps its value
// only when it has the expected JSON type, so one malformed field (a string
// line number, a numeric title) drops that field rather than failing the
// whole agent-written manifest. It never returns an error.
func (f *TurnManifestFinding) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	*f = TurnManifestFinding{}
	if json.Unmarshal(data, &raw) != nil {
		return nil
	}
	str := func(key string) string {
		var s string
		_ = json.Unmarshal(raw[key], &s)
		return s
	}
	f.ID, f.Category, f.Severity, f.Kind = str("id"), str("category"), str("severity"), str("kind")
	f.Path, f.Title, f.Fix = str("path"), str("title"), str("fix")
	var line float64
	if json.Unmarshal(raw["line"], &line) == nil && line >= 1 && line == float64(int(line)) {
		f.Line = int(line)
	}
	var blocking bool
	if v, ok := raw["blocking"]; ok && json.Unmarshal(v, &blocking) == nil {
		f.Blocking = &blocking
	}
	return nil
}

// TurnManifestRepository is one per-repository additive manifest member.
type TurnManifestRepository struct {
	Name           string `json:"name"`
	Verdict        string `json:"verdict,omitempty"`
	Summary        string `json:"summary,omitempty"`
	PullRequestURL string `json:"pullRequestUrl,omitempty"`
	CommitSHA      string `json:"commitSha,omitempty"`
}

// PullRequestFact is the closed, secret-free projection emitted as a
// pr.opened execution event. The fact is present only when every field is
// known from a GitHub source; callers omit it rather than guessing a branch
// name or repository identity from a URL alone.
type PullRequestFact struct {
	Provider   string `json:"provider"`
	Number     int    `json:"number"`
	Repository string `json:"repository"`
	URL        string `json:"url"`
	BaseBranch string `json:"baseBranch"`
	HeadBranch string `json:"headBranch"`
	Author     string `json:"author,omitempty"`
}

// ValidatePullRequestFact rejects incomplete or internally inconsistent PR
// facts before they reach the terminal result or execution-event journal.
func ValidatePullRequestFact(fact PullRequestFact) error {
	if fact.Provider != "github" {
		return fmt.Errorf("agent: pull request provider must be github")
	}
	if fact.Number <= 0 {
		return fmt.Errorf("agent: pull request number must be positive")
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"repository", fact.Repository},
		{"baseBranch", fact.BaseBranch},
		{"headBranch", fact.HeadBranch},
	} {
		if strings.TrimSpace(field.value) == "" || len(field.value) > 256 || field.value != strings.TrimSpace(field.value) {
			return fmt.Errorf("agent: pull request %s must be 1..256 trimmed bytes", field.name)
		}
	}
	if fact.Author != "" && (len(fact.Author) > 256 || fact.Author != strings.TrimSpace(fact.Author)) {
		return fmt.Errorf("agent: pull request author must be 1..256 trimmed bytes when present")
	}
	if len(fact.URL) == 0 || len(fact.URL) > 2048 || fact.URL != strings.TrimSpace(fact.URL) {
		return fmt.Errorf("agent: pull request URL must be 1..2048 trimmed bytes")
	}
	parsed, err := url.Parse(fact.URL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("agent: pull request URL must be an absolute http(s) URL without query or fragment")
	}
	expectedPath := "/" + fact.Repository + "/pull/" + strconv.Itoa(fact.Number)
	if parsed.EscapedPath() != expectedPath {
		return fmt.Errorf("agent: pull request URL does not match repository and number")
	}
	return nil
}

// DeliveryOutcome classifies the runner's delivery step when a session
// finishes without opening a pull request. Additive — old receivers ignore
// it when serialized on terminal status.
type DeliveryOutcome string

const (
	// DeliveryOutcomeNoChanges indicates a PR-requiring session finished
	// with zero commits beyond its base branch after any backstop
	// auto-commit, so neither git push nor forge PR creation was attempted.
	DeliveryOutcomeNoChanges DeliveryOutcome = "no_changes"
)

// BackstopReport captures what the post-session backstop did, if
// anything. Populated by runner/backstop.go (F.1.1 §5.6).
type BackstopReport struct {
	// Triggered is true when the backstop ran (i.e. the contract had
	// unfilled fields).
	Triggered bool `json:"triggered"`

	// Pushed is true when the backstop published the work (HEAD) to the
	// session's own branch on origin.
	Pushed bool `json:"pushed,omitempty"`

	// PRCreated is true when the backstop ran gh pr create.
	PRCreated bool `json:"prCreated,omitempty"`

	// PRURL is the URL of a PR the backstop created or detected.
	PRURL string `json:"prUrl,omitempty"`

	// PullRequest is the complete GitHub fact when the backstop could read it
	// back after creating or detecting the PR. Nil is deliberate when metadata
	// is unavailable; URL-only recovery must not fabricate branch facts.
	PullRequest *PullRequestFact `json:"pullRequest,omitempty"`

	// UnfilledFields lists the contract fields the backstop could not
	// auto-recover (e.g. work_result, comment_posted). The platform
	// posts a diagnostic Linear comment for these.
	UnfilledFields []string `json:"unfilledFields,omitempty"`

	// Diagnostics is human-readable text describing what happened.
	Diagnostics string `json:"diagnostics,omitempty"`

	// ContinueDiverged is true when a continue-mode backstop push was
	// refused because the continued pull request's head moved after
	// dispatch. It is set from a git ancestry check (the fetched remote
	// head is not an ancestor of the session's HEAD), never by matching
	// push-output or diagnostics text, so a policy rejection of an
	// otherwise fast-forward push leaves it false. The runner maps it to
	// the continue-pr-diverged failure mode.
	ContinueDiverged bool `json:"continueDiverged,omitempty"`

	// NoChanges is true when the backstop found zero commits beyond the
	// session branch's base after staging and committing any eligible
	// uncommitted changes, so neither git push nor pull request creation
	// was attempted.
	NoChanges bool `json:"noChanges,omitempty"`

	// DeliveryOutcome carries the typed delivery outcome when the backstop
	// concluded without creating a pull request (for example
	// DeliveryOutcomeNoChanges).
	DeliveryOutcome DeliveryOutcome `json:"deliveryOutcome,omitempty"`

	// Repositories is the additive per-mutable-repository backstop projection.
	// Empty retains the legacy singular report semantics.
	Repositories []RepositoryBackstopReport `json:"repositories,omitempty"`
}

// RepositoryBackstopReport binds one backstop result to its declared
// repository without changing the legacy top-level report fields.
type RepositoryBackstopReport struct {
	Name   string         `json:"name"`
	Report BackstopReport `json:"report"`
}

// QualityReport captures the test/typecheck/lint deltas vs the
// session-start baseline. Populated by runner/quality.go (F.1.1 §5.5).
type QualityReport struct {
	// BaselineCaptured is true when the session-start baseline was
	// successfully recorded; false when the gate was unavailable
	// (e.g. testCommand missing).
	BaselineCaptured bool `json:"baselineCaptured"`

	// TestDelta is the change in failing test count vs baseline.
	// Negative means improvement, positive means regression.
	TestDelta int `json:"testDelta"`

	// TypeDelta is the change in typecheck error count vs baseline.
	TypeDelta int `json:"typeDelta"`

	// LintDelta is the change in lint error count vs baseline.
	LintDelta int `json:"lintDelta"`

	// BlockedPromotion is true when a regression triggered a
	// status-promotion block on the platform side.
	BlockedPromotion bool `json:"blockedPromotion"`
}
