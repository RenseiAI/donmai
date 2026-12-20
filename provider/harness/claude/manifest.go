package claude

import "github.com/RenseiAI/donmai/agent"

// Compile-time assertion: the claude provider satisfies the additive
// HarnessProvider interface (Provider + Manifest()). Manifest() is a
// state-free method on (*Provider) so the matrix generator can harvest it
// from a zero-value instance with no probe.
var _ agent.HarnessProvider = (*Provider)(nil)

// Manifest returns the harness-family declaration for the Claude Code
// loop-driver. It is PURELY ADDITIVE alongside Capabilities(): the agent-loop
// bools below are a faithful projection of Capabilities() (asserted by the
// matrix parity test), and the method adds the DRIVE surface (which wire
// protocols / serving hosts this harness can drive) + transport.
//
// claude spawns the `claude` CLI with --output-format stream-json (JSONL
// framing = ndjson), driving the anthropic-messages protocol over
// cli-injection. It can ride host login (oauth-cli) or keyed direct/bedrock/
// vertex hosts.
//
// SupportsInteractivePTY (W4) declares an ADDITIONAL spawn mode: bare
// `claude` under a PTY (interactive.go), NOT a change to the declared
// Transport above. Transport names how the DEFAULT headless loop runs
// (cli-injection, unchanged); TransportPTY is used only where PTY is a
// harness's ONLY transport (see provider/harness/shell/manifest.go) — claude
// keeps cli-injection here and gets PTY strictly as a per-Spawn-call mode,
// selected by Spec.Interactive != nil, not by a Transport value. See
// agent/harness.go's HarnessCaps.SupportsInteractivePTY doc comment for the
// general rule this and codex/manifest.go both follow.
func (*Provider) Manifest() agent.HarnessManifest {
	headlessEvents := []agent.EventKind{agent.EventInit, agent.EventSystem, agent.EventAssistantText, agent.EventLlmCall, agent.EventToolUse, agent.EventToolResult, agent.EventToolProgress, agent.EventResult, agent.EventError}
	ptyEvents := []agent.EventKind{agent.EventInit, agent.EventResult}
	return agent.HarnessManifest{
		Name:              agent.HarnessClaudeCode,
		HumanLabel:        "Claude Code",
		Family:            agent.FamilyHarness,
		ContractABI:       "harness/v2",
		ExecutionSecurity: claudeExecutionSecurity,
		Skills:            claudeSkillProfile,
		Caps: agent.HarnessCaps{
			SupportsMessageInjection: true,
			// Owned at launch: a fresh spawn mints the session id and
			// passes it as --session-id, so the resume token is known
			// before the first turn; Resume continues it via --resume.
			SupportsSessionResume:   true,
			SupportsToolPlugins:     true,
			AcceptsMcpServerSpec:    true,
			AcceptsAllowedToolsList: true,
			EmitsSubagentEvents:     true,
			SetsParentToolUseID:     true, // stream-json parent_tool_use_id is mapped onto ParentToolUseID
			SupportsReasoningEffort: true,
			SupportsServiceSpeed:    true, // fast via "fastMode": true on --settings, both lanes (speed.go)
			SupportsTranscriptRead:  true, // interactiveHandle.ReadTranscript normalizes session JSONL at stop
			SupportsOneShot:         true,
			NativeJSONMode:          false,
			ToolPermissionFormat:    "claude",
			StreamingTransport:      "ndjson", // claude CLI JSONL = ndjson framing
			SupportsInteractivePTY:  true,
			// session-root-v1 is attested for declarations whose
			// repositories are all mutable: granting each mutable
			// repository path as an additional writable directory
			// (buildArgs/interactiveArgsWith) is the whole write scope,
			// and no read-only leaf needs executor isolation. A
			// declaration carrying any read-only repository is still
			// refused: this harness has no proven executor boundary
			// for one (enforcement stays unset below).
			MultiRepositoryWorkareaProtocols: []string{"session-root-v1"},
			// The claude CLI invokes its own lifecycle hooks (`--bare`'s help
			// text enumerates hooks among the things it skips), and the Stop
			// hook is the point at which a message can be handed to a session
			// that is already running. That is the declared channel.
			//
			// It is NOT the same thing as the shipped `claude --resume <id>`
			// path (provider/harness/clijsonl/handle.go Inject), which starts
			// a SECOND invocation continuing a finished conversation — real
			// delivery, but not delivery into the live process, which is why
			// the axis distinguishes them.
			//
			// This declaration is DRIVEN: an interactive spawn establishes the
			// channel (stophook.go) and exposes it as agent.NoticeChannel on
			// the handle, which the runner's interactive supervisor collects
			// through. The declaration and the channel are separate facts on
			// purpose — a session whose channel could not be established still
			// runs, and every message aimed at it is dead-lettered rather than
			// accepted into a door that does not exist.
			NoticeDelivery: agent.NoticeDeliveryHook,
			// The statusline sidecar JSON is the harness-native context
			// signal: used_percentage, total_input_tokens,
			// total_output_tokens and context_window_size. The session's
			// own statusLine command maintains it (stophook.go): the CLI
			// invokes the generated writer with the live context_window
			// numbers on every render, and the runner's context watcher
			// (runner/context_usage.go) polls the session handle's own
			// sidecar path — never a process-wide variable — delivering
			// crossings as a typed ContextUsageEvent.
			ContextUsageSource: agent.ContextUsageSourceStatuslineSidecar,
			Drives:             []agent.WireProtocol{agent.ProtoAnthropicMessages},
			DrivesHosts: []agent.ServingHost{
				agent.HostOAuthCLI, agent.HostDirect, agent.HostBedrock, agent.HostVertex,
			},
			Transport: agent.TransportCLIInjection,
		},
		PromptDelivery: []agent.PromptDeliveryProfile{
			{
				ID: "claude-code/headless/cli-v1", Mode: agent.PromptModeAutonomous,
				SystemDelivery: agent.PromptDeliveryClaudeSystemAppend, BaseAppendDelivery: agent.PromptDeliveryClaudeSystemAppend,
				BaseReplaceDelivery: agent.PromptDeliveryUnsupported, ContextDelivery: agent.PromptDeliveryClaudeSystemAppend,
				UserDelivery: agent.PromptDeliveryClaudeUserStdin, AmendmentDelivery: agent.PromptDeliveryClaudeUserStdin,
			},
			{
				ID: "claude-code/interactive/pty-v1", Mode: agent.PromptModeHumanControlled,
				SystemDelivery: agent.PromptDeliveryClaudeSystemAppend, BaseAppendDelivery: agent.PromptDeliveryClaudeSystemAppend,
				BaseReplaceDelivery: agent.PromptDeliveryUnsupported, ContextDelivery: agent.PromptDeliveryClaudeSystemAppend,
				UserDelivery: agent.PromptDeliveryClaudePTYSeed, AmendmentDelivery: agent.PromptDeliveryClaudePTYSeed,
			},
		},
		ToolLifecycle: []agent.ToolLifecycleProfile{
			{
				ID: "claude-code/headless/tool-lifecycle-v1", Mode: agent.PromptModeAutonomous,
				ToolPluginDelivery: agent.ToolDeliveryUnsupported, MCPDelivery: agent.ToolDeliveryClaudeMCPConfig,
				NativeToolPolicyDelivery: agent.ToolDeliveryClaudeCLIAllowDeny, PermissionConfigDelivery: agent.ToolDeliveryUnsupported,
				MCPToolPolicyDelivery: agent.ToolDeliveryClaudeCLIAllowDeny, ToolHookDelivery: agent.ToolDeliveryUnsupported,
				LifecycleDelivery: agent.ToolDeliveryStructuredProviderEvents, LifecycleFidelity: agent.EvidenceStructured, LifecycleEvents: headlessEvents,
				ReplayDelivery: agent.ToolDeliveryStructuredEventReplay, ReplayFidelity: agent.EvidenceStructured, ReplayEvents: headlessEvents,
				CleanupDelivery: agent.ToolDeliveryHandleCleanup, EvidenceTier: "unit_verified",
			},
			{
				// The interactive lane delivers the stamped allow/deny lists
				// through the CLI's own flags (interactiveArgsWith), proven on
				// the live binary: the REPL's permission panel renders a
				// stamped allow entry under Allow and a stamped deny entry
				// under Deny. The same claude_cli_allow_deny value the
				// headless profile declares names that identical mechanism —
				// no second delivery kind, because there is no second
				// mechanism. Bumped tool-lifecycle-v1 -> v2 per the
				// adapter-version rule: the declared surface moved, so a
				// receipt pinned to v1 denies rather than silently acquiring
				// the new claim. The MCP name filter rides the same merge
				// the headless lane uses (MCPToolNames into --allowedTools),
				// so MCPToolPolicyDelivery matches headless too; only
				// PermissionConfigDelivery stays Unsupported: the CLI exposes
				// no permission-config grammar on either lane.
				ID: "claude-code/interactive/tool-lifecycle-v2", Mode: agent.PromptModeHumanControlled,
				ToolPluginDelivery: agent.ToolDeliveryUnsupported, MCPDelivery: agent.ToolDeliveryClaudeMCPConfig,
				NativeToolPolicyDelivery: agent.ToolDeliveryClaudeCLIAllowDeny, PermissionConfigDelivery: agent.ToolDeliveryUnsupported,
				MCPToolPolicyDelivery: agent.ToolDeliveryClaudeCLIAllowDeny, ToolHookDelivery: agent.ToolDeliveryUnsupported,
				LifecycleDelivery: agent.ToolDeliveryCoarsePTYEvents, LifecycleFidelity: agent.EvidenceCoarse, LifecycleEvents: ptyEvents,
				ReplayDelivery: agent.ToolDeliveryTerminalCastReplay, ReplayFidelity: agent.EvidenceCoarse, ReplayEvents: ptyEvents,
				CleanupDelivery:    agent.ToolDeliveryHandleCleanup,
				FallbackDeliveries: []agent.ToolDeliveryKind{agent.ToolDeliveryCoarsePTYEvents, agent.ToolDeliveryTerminalCastReplay},
				EvidenceTier:       "unit_verified",
			},
		},
	}
}
