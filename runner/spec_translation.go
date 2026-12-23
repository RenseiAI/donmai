package runner

import (
	"log/slog"
	"strings"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/mcp"
)

// SpecInputs are the per-session inputs the [translateSpec] helper
// merges with the QueuedWork to produce an [agent.Spec]. Splitting
// these out keeps spec_translation pure (no I/O, no platform calls)
// and makes the loop easy to test in isolation.
type SpecInputs struct {
	CodeIntelDeliveryRoute codeIntelDeliveryRoute
	// Cwd is the worktree path the worktree manager just provisioned.
	Cwd string

	// Prompt is the rendered user prompt (from prompt.Builder.Build).
	Prompt string

	// SystemPromptAppend is the rendered system-append block from the
	// prompt builder; threaded into Spec.SystemPromptAppend for
	// providers that consume it.
	SystemPromptAppend string

	// PromptPlan preserves prompt authority/provenance until the exact
	// harness/mode adapter compiles it onto native wire/config surfaces.
	PromptPlan *agent.PromptPlan

	// InitialContext is large/volatile session context (e.g. recalled
	// agent memory) the runner routes through Spec.InitialContext so it
	// rides the first turn's input rather than the re-sent system-prompt
	// prefix. Empty unless the resolved provider declares
	// Capabilities.SupportsTurnInputContext.
	InitialContext string

	// MCPServers is the list of MCP stdio configs the runtime/mcp
	// builder produced. Empty when no plugins are enabled.
	MCPServers []agent.MCPServerConfig

	// Env is the merged session env (output of runtime/env.Compose,
	// already rebuilt as a map for Spec.Env).
	Env map[string]string

	// Autonomous mirrors the daemon's session-mode flag — true for
	// agent sessions invoked from the work queue.
	Autonomous bool

	// Logger is reserved for structured translation diagnostics. Tool and MCP
	// requirements are never logger-only drops: exact adapters apply or deny
	// them before provider side effects. Nil is safe.
	Logger *slog.Logger

	// ProviderName names the resolved provider for structured translation
	// diagnostics. Empty is safe.
	ProviderName string
}

// translateSpec converts a QueuedWork plus per-session SpecInputs into
// an agent.Spec ready for Provider.Spawn. Pure function; no I/O.
//
// Capability translation is applied here only when the provider has an exact
// alternate grammar (for example Codex PermissionConfig). Requested tool/MCP
// fields are never zeroed: the exact harness adaptation profile either applies
// them or returns a typed pre-spawn denial.
func translateSpec(qw QueuedWork, caps agent.Capabilities, in SpecInputs) agent.Spec {
	return translateSpecWithToolPolicy(qw, caps, in, legacySpecToolPolicy(qw, caps))
}

type specToolPolicy struct {
	AllowedTools    []string
	DisallowedTools []string
}

func legacySpecToolPolicy(qw QueuedWork, caps agent.Capabilities) specToolPolicy {
	// AllowedTools resolution: only an explicitly configured allow list — the
	// agent card's or the queued work's — ever reaches the Spec, verbatim.
	// The runner imposes no allow list of its own: an earlier hardcoded
	// headless default was a hidden policy the session's stamped
	// execution-security levels never named
	// (ADR-2026-09-27-execution-security-levels.md, no compiled-in default).
	// At toolApproval bypass, no configured list means no allow gate at all.
	// The DisallowedTools floor below is the always-on deny baseline and
	// applies regardless of level.
	var allowedTools []string
	if len(qw.AllowedTools) > 0 {
		allowedTools = append([]string(nil), qw.AllowedTools...)
	}
	var disallowedTools []string
	if !qw.isInteractive() {
		disallowedTools = defaultDisallowedTools()
	}
	if len(qw.DisallowedTools) > 0 {
		disallowedTools = append(disallowedTools, qw.DisallowedTools...)
	}
	if subAgentCapAllowsNone(qw) && caps.AcceptsAllowedToolsList {
		disallowedTools = append(disallowedTools, subAgentDelegationTools...)
	}
	return specToolPolicy{AllowedTools: allowedTools, DisallowedTools: disallowedTools}
}

// subAgentDelegationTools are the runner-counted delegation tool names
// withheld from the harness when the stage budget allows no sub-agents.
// They mirror the delegation core names every adapter's event mapper
// counts as a sub-agent start ("Task" and "Agent", case-insensitive):
// withholding both leaves no shaped hole for the agent to delegate
// through while the cap refuses every delegation.
var subAgentDelegationTools = []string{"Task", "Agent"}

// subAgentCapAllowsNone reports whether the session's stage budget refuses
// every sub-agent delegation: an explicit MaxSubAgents cap below 1. This
// mirrors BudgetEnforcer.ObserveEvent, which breaches on the first counted
// start whenever the cap is < 1 — withholding the delegation tools is the
// gentler form of the same refusal: the harness never offers Task/Agent,
// so the agent plans without delegation instead of the session stopping
// on its first delegation call. A nil budget or a nil cap (not enforced)
// withholds nothing, and the enforcer stays the backstop wherever a
// harness does not honor the disallow channel.
//
// The withholding applies only where the harness honors the flat tool-name
// list (caps.AcceptsAllowedToolsList). On channels that compile the
// DisallowedTools entries as substring patterns (for example the codex
// approval bridge's DisallowPatterns, matched against the shell command
// line), the bare delegation names would decline ordinary commands that
// merely mention them ("go test -run TestAgentLoop", "grep -rn Agent"),
// while adding no protection on a channel that carries no Task/Agent
// delegation tool — so nothing is withheld there and the budget enforcer
// remains the backstop.
func subAgentCapAllowsNone(qw QueuedWork) bool {
	if qw.StageBudget == nil || qw.StageBudget.MaxSubAgents == nil {
		return false
	}
	return *qw.StageBudget.MaxSubAgents <= 0
}

func translateSpecWithToolPolicy(qw QueuedWork, caps agent.Capabilities, in SpecInputs, policy specToolPolicy) agent.Spec {
	spec := agent.Spec{
		SessionID:          strings.TrimSpace(qw.SessionID),
		SessionName:        strings.TrimSpace(qw.SessionName),
		Prompt:             in.Prompt,
		Cwd:                in.Cwd,
		Env:                in.Env,
		Autonomous:         in.Autonomous,
		SandboxEnabled:     true,
		SandboxLevel:       resolveSandboxLevel(qw, in.Logger),
		ExecutionSecurity:  qw.ExecutionSecurity.Clone(),
		AllowedTools:       cloneStringSliceShape(policy.AllowedTools),
		DisallowedTools:    cloneStringSliceShape(policy.DisallowedTools),
		MCPServers:         in.MCPServers,
		Model:              strings.TrimSpace(qw.ResolvedProfile.Model),
		Effort:             qw.ResolvedProfile.Effort,
		Speed:              qw.ResolvedProfile.Speed,
		SpeedParam:         copyProviderConfig(qw.ResolvedProfile.SpeedParam),
		SystemPromptAppend: in.SystemPromptAppend,
		PromptPlan:         in.PromptPlan,
		InitialContext:     in.InitialContext,
		ProviderConfig:     copyProviderConfig(qw.ResolvedProfile.ProviderConfig),
		Endpoint:           copyEndpointBinding(qw.ResolvedProfile.Endpoint),
		AuthMode:           qw.ResolvedProfile.AuthMode,
		StartInBypass:      resolveStartInBypass(qw, in),
		ProviderPolicy:     qw.providerPolicy.Clone(),
		Attendance:         qw.Attendance,
	}

	// InitialContext is a legacy compatibility field. The typed PromptPlan
	// remains authoritative and is deliberately not capability-gated here;
	// its exact harness profile either delivers, explicitly downgrades, or
	// rejects each context item before spawn.
	if !caps.SupportsTurnInputContext {
		spec.InitialContext = ""
	}

	// AllowedTools: only forward as a flat allowlist when the provider
	// honours the Spec field shape (AcceptsAllowedToolsList). When it does
	// not, the field would otherwise be silently zeroed. Two sub-cases:
	//
	//   1. Codex — does NOT accept a flat allowlist but DOES consume a
	//      structured PermissionConfig (NeedsPermissionConfig). Rather than
	//      drop the card's allow/deny intent, we TRANSLATE it into the
	//      approval bridge: AllowedTools → PermissionConfig.AllowPatterns and
	//      the full DisallowedTools set → PermissionConfig.DisallowPatterns.
	//      The codex approval bridge (provider/harness/codex/approval.go)
	//      already consumes PermissionConfig, so the card's intent reaches
	//      the agent instead of being dropped.
	//
	// Providers without either exact surface retain the non-empty field. Their
	// tool/lifecycle adaptation profile rejects it before spawn; there is no
	// logger-only drop path.
	if !caps.AcceptsAllowedToolsList {
		if caps.NeedsPermissionConfig {
			pc := spec.PermissionConfig
			if pc == nil {
				pc = &agent.PermissionConfig{}
			}
			if len(spec.AllowedTools) > 0 {
				pc.AllowPatterns = append(pc.AllowPatterns, spec.AllowedTools...)
			}
			if len(spec.DisallowedTools) > 0 {
				pc.DisallowPatterns = append(pc.DisallowPatterns, spec.DisallowedTools...)
			}
			if len(pc.AllowPatterns) > 0 || len(pc.DisallowPatterns) > 0 {
				spec.PermissionConfig = pc
			}
			// The exact alternate grammar now owns the policy intent; retaining
			// either flat list would incorrectly ask the harness to apply it twice.
			spec.AllowedTools = nil
			spec.DisallowedTools = nil
		}
	}

	// MCPToolNames: allow-list the fully-qualified code-intel tool names so
	// autonomous agents may call them without a permission prompt. Gated on the
	// The exact harness adapter, not a coupled boolean pair, now decides whether
	// these names can be enforced. Unsupported names remain present and deny.
	if qw.CodeIntel != nil && in.CodeIntelDeliveryRoute != codeIntelDeliveryNative {
		spec.MCPToolNames = codeIntelFQToolNames(qw.CodeIntel)
	}

	return spec
}

// resolveSandboxLevel maps QueuedWork.PermissionProfile onto the sandbox tier
// forwarded to agent.Spec.SandboxLevel. Absent, empty, or the explicit
// PermissionProfileWorkspaceWrite value all resolve to
// agent.SandboxWorkspaceWrite — the byte-for-byte pre-field hardcoded default
// every prior release shipped.
//
// PermissionProfileAutonomous resolves to agent.SandboxFullAccess. A fully
// autonomous headless run has no approver present, and
// agent.SandboxWorkspaceWrite raises a sandbox-escalation review for git
// operations that need repo network/metadata access (fetch, cherry-pick) —
// with nobody present to answer it, the harness auto-rejects the escalation
// and the git operation fails. Full access removes the sandbox boundary the
// escalation would otherwise come from.
//
// An unrecognized value is fail-safe, never fail-closed: it logs a warning
// naming the bad value and falls back to workspace-write rather than failing
// the spawn. logger nil-safe (mirrors logMCPGatewayBearerExpiry).
//
// When the work item carries an executionSecurity section, that section
// decides instead and permissionProfile is ignored
// (ADR-2026-09-27-execution-security-levels.md D4): fileWrite "workarea"
// pins the workspace-write sandbox whatever permissionProfile asks for, and
// only fileWrite "host" — which with every other dimension the full grant
// opens at index 0 is the only case a full-access sandbox may be rendered —
// yields agent.SandboxFullAccess. permissionProfile keeps its exact legacy
// meaning for work without the section.
func resolveSandboxLevel(qw QueuedWork, logger *slog.Logger) agent.SandboxLevel {
	if qw.ExecutionSecurity != nil {
		levels := qw.ExecutionSecurity.Levels
		if levels.FileWrite == agent.FileWriteHost && levels.FileRead == agent.FileReadHost && levels.Network == agent.NetworkOpen {
			return agent.SandboxFullAccess
		}
		return agent.SandboxWorkspaceWrite
	}
	switch qw.PermissionProfile {
	case "", PermissionProfileWorkspaceWrite:
		return agent.SandboxWorkspaceWrite
	case PermissionProfileAutonomous:
		return agent.SandboxFullAccess
	default:
		if logger != nil {
			logger.Warn("[runner] unrecognized permissionProfile; falling back to workspace-write",
				"sessionId", qw.SessionID,
				"permissionProfile", string(qw.PermissionProfile),
			)
		}
		return agent.SandboxWorkspaceWrite
	}
}

// resolveStartInBypass decides agent.Spec.StartInBypass. It is true only
// when all three hold:
//
//   - the work item asked for it (QueuedWork.StartPermissionMode "bypass");
//   - the session is human-controlled — the same rule sessionPromptMode
//     applies: a non-autonomous spec (the prepared lane derives Autonomous
//     from the admitted cell's mode) or an interactive work item;
//   - the work item carries a stamped executionSecurity section whose
//     toolApproval level is "bypass". A work item without the section
//     never qualifies: the request can only select a mode the stamp already
//     grants, never stand in for the grant.
//
// Anything else is false. When the work item asked and is refused, one info
// log names the reason; a work item that did not ask logs nothing, so the
// field-absent path is unchanged. logger nil-safe.
func resolveStartInBypass(qw QueuedWork, in SpecInputs) bool {
	if qw.StartPermissionMode == "" {
		return false
	}
	reason := ""
	switch {
	case qw.StartPermissionMode != StartPermissionModeBypass:
		reason = "unknown startPermissionMode"
	case in.Autonomous && !qw.isInteractive():
		reason = "session is autonomous"
	case qw.ExecutionSecurity == nil:
		reason = "work item carries no executionSecurity section"
	case qw.ExecutionSecurity.Levels.ToolApproval != agent.ToolApprovalBypass:
		reason = "toolApproval is not bypass"
	default:
		return true
	}
	if in.Logger != nil {
		in.Logger.Info("[runner] startPermissionMode not applied; session starts in the harness default mode",
			"sessionId", qw.SessionID,
			"startPermissionMode", string(qw.StartPermissionMode),
			"reason", reason,
		)
	}
	return false
}

// defaultDisallowedTools is the verbatim port of the legacy TS
// disallowedTools list. AskUserQuestion is forbidden in autonomous
// mode; the mcp__claude_ai_Linear__* prefix blocks the Linear MCP
// tools so agents go through `pnpm af-linear` instead (per AGENTS.md).
func defaultDisallowedTools() []string {
	return []string{
		"AskUserQuestion",
		"mcp__claude_ai_Linear__*",
	}
}

// copyProviderConfig returns a defensive copy of the resolved profile's
// provider-config map so mutation on the Spec side does not affect the
// QueuedWork (which a caller may inspect post-Run).
func copyProviderConfig(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// copyEndpointBinding returns an independent binding so provider-side mutation
// cannot affect the queued work.
func copyEndpointBinding(in *agent.EndpointBinding) *agent.EndpointBinding {
	if in == nil {
		return nil
	}
	out := *in
	if in.Env != nil {
		out.Env = make(map[string]string, len(in.Env))
		for k, v := range in.Env {
			out.Env[k] = v
		}
	}
	if in.UnitPrices != nil {
		prices := *in.UnitPrices
		out.UnitPrices = &prices
	}
	if in.RoutingPreference != nil {
		pref := *in.RoutingPreference
		pref.Order = append([]string(nil), in.RoutingPreference.Order...)
		pref.Only = append([]string(nil), in.RoutingPreference.Only...)
		out.RoutingPreference = &pref
	}
	return &out
}

// MCPConfigPath wraps the runtime/mcp.Builder output so the loop has a
// single path-and-cleanup pair to thread through Spec construction +
// teardown. The cleanup closure is no-op when no MCP servers were
// requested, matching mcp.Builder.Build semantics.
type MCPConfigPath struct {
	Path    string
	Cleanup func()
}

// buildMCPConfigPath calls the runtime/mcp builder for the given
// servers and returns a MCPConfigPath. Empty servers returns a
// no-op cleanup and an empty path so the caller can defer
// unconditionally. Errors propagate as-is — they almost always
// indicate a programmer error (empty server name) the caller should
// surface.
func buildMCPConfigPath(b *mcp.Builder, servers []agent.MCPServerConfig) (MCPConfigPath, error) {
	if b == nil {
		b = mcp.NewBuilder()
	}
	path, cleanup, err := b.Build(servers)
	if err != nil {
		return MCPConfigPath{}, err
	}
	if cleanup == nil {
		cleanup = func() {}
	}
	return MCPConfigPath{Path: path, Cleanup: cleanup}, nil
}
