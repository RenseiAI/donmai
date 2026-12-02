package antigravity

import "github.com/RenseiAI/donmai/agent"

var _ agent.HarnessProvider = (*Provider)(nil)

// antigravityExecutionSecurity renders index 0 only. Every level above it
// is refused before spawn until policy rendering is implemented; the bypass
// level (index 0) is the only one that passes the program's own bypass flag.
var antigravityExecutionSecurity = agent.ExecutionSecurityRendering{}

// Manifest declares only what this adapter implements and has tested
// against a stub agent: a Headless session of one turn over the Agent
// Client Protocol, with model and effort selection and the program's own
// sub-agents projected as events. Message injection, resume, MCP servers,
// tool policy and the interactive mode are declared absent. The usage read
// and login check (usage.go) are methods of the Provider, not manifest
// capabilities.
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
			SupportsMessageInjection: false,
			SupportsSessionResume:    false,
			SupportsToolPlugins:      false,
			AcceptsMcpServerSpec:     false,
			AcceptsAllowedToolsList:  false,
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
			// Running the program's own full-screen interface under a
			// terminal is not one of its permitted interfaces.
			SupportsInteractivePTY: false,
			NoticeDelivery:         agent.NoticeDeliveryNone,
			// The adapter speaks only ACP to the program, on the user's own
			// sign-in; which model protocol the program uses is its own.
			Drives:      []agent.WireProtocol{agent.ProtoACP},
			DrivesHosts: []agent.ServingHost{agent.HostOAuthCLI},
			Transport:   agent.TransportSubprocessRPC,
		},
		// No smoke lane has driven a completed turn on a host sign-in.
		Stability: agent.StabilityUnstable,
		// The program finds its sign-in through the home and configuration
		// locations of the process it inherits; the session never sets one.
		InheritsProcessEnv: true,
		PromptDelivery: []agent.PromptDeliveryProfile{{
			ID: "antigravity/acp/prompt-v1", Mode: agent.PromptModeAutonomous,
			SystemDelivery: agent.PromptDeliveryUnsupported, BaseAppendDelivery: agent.PromptDeliveryUnsupported,
			BaseReplaceDelivery: agent.PromptDeliveryUnsupported, ContextDelivery: agent.PromptDeliveryUnsupported,
			UserDelivery: agent.PromptDeliveryACPSessionPrompt, AmendmentDelivery: agent.PromptDeliveryACPSessionPrompt,
		}},
		ToolLifecycle: []agent.ToolLifecycleProfile{{
			ID: "antigravity/acp/tool-lifecycle-v1", Mode: agent.PromptModeAutonomous,
			ToolPluginDelivery: agent.ToolDeliveryUnsupported, MCPDelivery: agent.ToolDeliveryUnsupported,
			NativeToolPolicyDelivery: agent.ToolDeliveryUnsupported, PermissionConfigDelivery: agent.ToolDeliveryUnsupported,
			MCPToolPolicyDelivery: agent.ToolDeliveryUnsupported, ToolHookDelivery: agent.ToolDeliveryUnsupported,
			LifecycleDelivery: agent.ToolDeliveryStructuredProviderEvents, LifecycleFidelity: agent.EvidenceStructured, LifecycleEvents: events,
			ReplayDelivery: agent.ToolDeliveryStructuredEventReplay, ReplayFidelity: agent.EvidenceStructured, ReplayEvents: events,
			CleanupDelivery: agent.ToolDeliveryHandleCleanup, EvidenceTier: "unit_verified",
		}},
	}
}
