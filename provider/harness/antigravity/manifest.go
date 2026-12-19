package antigravity

import "github.com/RenseiAI/donmai/agent"

var _ agent.HarnessProvider = (*Provider)(nil)

// antigravityExecutionSecurity renders index 0 only, and every level above
// it is refused before spawn (execution_security_unrenderable):
//
//   - toolApproval: the deny and allow entries are answered on the
//     program's permission requests (permissions.go), but only for calls the
//     program asks about, and no fixture of the exact program version proves
//     it asks about every call. The deny baseline is therefore best effort,
//     the launch record reports the tool policy approximated, and deny-list
//     and stronger need an enforced one.
//   - fileRead, fileWrite, network, credentials and isolation: the
//     program's --sandbox is passed when the session asks for a sandbox, but
//     what it confines is not proven, so it is reported approximated and
//     meets no level.
var antigravityExecutionSecurity = agent.ExecutionSecurityRendering{}

// Manifest declares only what this adapter implements and has tested
// against a stub agent: Headless and interactive sessions over the Agent
// Client Protocol, with model and effort selection, the program's own
// sub-agents projected as events, the tool policy answered on permission
// requests (with attended prompts in interactive mode), MCP servers and
// appended instructions through session/new (and again through
// session/resume or session/load), steering of the running turn by a second
// session/prompt, and resume by session/resume or session/load. Interactive
// sessions host donmai's own console process under the PTY and drive the
// installed program exclusively as `agy acp` over pipes. The usage read and
// login check (usage.go) are methods of the Provider, not manifest
// capabilities. The program's answer order for a steering prompt is unproven
// against the real program and the first live session will capture it, so
// the harness is marked unstable and its notice channel approximated.
func (*Provider) Manifest() agent.HarnessManifest {
	events := []agent.EventKind{
		agent.EventInit, agent.EventSystem, agent.EventAssistantText, agent.EventReasoning,
		agent.EventToolUse, agent.EventToolResult, agent.EventPlan, agent.EventSubagent, agent.EventResult,
	}
	return agent.HarnessManifest{
		Name:              agent.HarnessAntigravity,
		HumanLabel:        "Antigravity",
		Family:            agent.FamilyHarness,
		ContractABI:       "harness/v2",
		ExecutionSecurity: antigravityExecutionSecurity,
		Caps: agent.HarnessCaps{
			SupportsMessageInjection: true,
			SupportsSessionResume:    true,
			SupportsToolPlugins:      false,
			AcceptsMcpServerSpec:     true,
			AcceptsAllowedToolsList:  true,
			EmitsSubagentEvents:      true,
			// A sub-agent's tool calls carry the delegating call's id once
			// the program has referenced the child from that call.
			SetsParentToolUseID:     true,
			SupportsReasoningEffort: true,
			// Never a single-completion backend: every use of the program
			// is an agent session with its tools and prompt intact.
			SupportsOneShot:      false,
			NativeJSONMode:       false,
			ToolPermissionFormat: "claude",
			StreamingTransport:   "ndjson",
			// Interactive sessions run donmai's own console process under the
			// PTY; the installed program is driven only over ACP pipes and
			// never under a terminal.
			SupportsInteractivePTY: true,
			NoticeDelivery:         agent.NoticeDeliveryACP,
			// Proven only against the stub agent: the program's answer
			// order for a steering prompt is unproven (see doc.go).
			NoticeDeliveryEvidence: agent.NoticeDeliveryApproximated,
			// The adapter speaks only ACP to the program, on the user's own
			// sign-in; which model protocol the program uses is its own.
			Drives:      []agent.WireProtocol{agent.ProtoACP},
			DrivesHosts: []agent.ServingHost{agent.HostOAuthCLI},
			Transport:   agent.TransportSubprocessRPC,
		},
		// No smoke lane has driven a completed turn on a host sign-in, and
		// the program's answer order for a steering prompt is unproven.
		Stability: agent.StabilityUnstable,
		// The program finds its sign-in through the home and configuration
		// locations of the process it inherits; the session never sets one.
		InheritsProcessEnv: true,
		// Reached only by name until the real program is proven: a host
		// that has it installed is not offered it for default routing.
		ExplicitSelectionOnly: true,
		PromptDelivery: []agent.PromptDeliveryProfile{
			{
				ID: "antigravity/acp/prompt-v1", Mode: agent.PromptModeAutonomous,
				SystemDelivery: agent.PromptDeliveryACPSystemPromptAppend, BaseAppendDelivery: agent.PromptDeliveryACPSystemPromptAppend,
				BaseReplaceDelivery: agent.PromptDeliveryUnsupported, ContextDelivery: agent.PromptDeliveryUnsupported,
				UserDelivery: agent.PromptDeliveryACPSessionPrompt, AmendmentDelivery: agent.PromptDeliveryACPSessionPrompt,
			},
			{
				ID: "antigravity/acp/interactive-prompt-v1", Mode: agent.PromptModeHumanControlled,
				SystemDelivery: agent.PromptDeliveryACPSystemPromptAppend, BaseAppendDelivery: agent.PromptDeliveryACPSystemPromptAppend,
				BaseReplaceDelivery: agent.PromptDeliveryUnsupported, ContextDelivery: agent.PromptDeliveryUnsupported,
				UserDelivery: agent.PromptDeliveryACPSessionPrompt, AmendmentDelivery: agent.PromptDeliveryACPSessionPrompt,
			},
		},
		ToolLifecycle: []agent.ToolLifecycleProfile{
			{
				ID: "antigravity/acp/tool-lifecycle-v1", Mode: agent.PromptModeAutonomous,
				ToolPluginDelivery: agent.ToolDeliveryUnsupported, MCPDelivery: agent.ToolDeliveryACPSessionMCP,
				NativeToolPolicyDelivery: agent.ToolDeliveryACPPermissionAnswers, PermissionConfigDelivery: agent.ToolDeliveryACPPermissionAnswers,
				MCPToolPolicyDelivery: agent.ToolDeliveryUnsupported, ToolHookDelivery: agent.ToolDeliveryUnsupported,
				LifecycleDelivery: agent.ToolDeliveryStructuredProviderEvents, LifecycleFidelity: agent.EvidenceStructured, LifecycleEvents: events,
				ReplayDelivery: agent.ToolDeliveryStructuredEventReplay, ReplayFidelity: agent.EvidenceStructured, ReplayEvents: events,
				CleanupDelivery: agent.ToolDeliveryHandleCleanup, EvidenceTier: "unit_verified",
			},
			{
				// Interactive sessions use the same ACP permission-answer path
				// (deny entries first) and present policy-ask requests to the
				// attending person in donmai's console instead of auto-refusing.
				ID: "antigravity/acp/interactive-tool-lifecycle-v1", Mode: agent.PromptModeHumanControlled,
				ToolPluginDelivery: agent.ToolDeliveryUnsupported, MCPDelivery: agent.ToolDeliveryACPSessionMCP,
				NativeToolPolicyDelivery: agent.ToolDeliveryACPPermissionAnswers, PermissionConfigDelivery: agent.ToolDeliveryACPPermissionAnswers,
				MCPToolPolicyDelivery: agent.ToolDeliveryUnsupported, ToolHookDelivery: agent.ToolDeliveryUnsupported,
				LifecycleDelivery: agent.ToolDeliveryStructuredProviderEvents, LifecycleFidelity: agent.EvidenceStructured, LifecycleEvents: events,
				ReplayDelivery: agent.ToolDeliveryStructuredEventReplay, ReplayFidelity: agent.EvidenceStructured, ReplayEvents: events,
				CleanupDelivery: agent.ToolDeliveryHandleCleanup, EvidenceTier: "unit_verified",
			},
		},
	}
}
