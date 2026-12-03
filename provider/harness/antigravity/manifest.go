package antigravity

import "github.com/RenseiAI/donmai/agent"

var _ agent.HarnessProvider = (*Provider)(nil)

// antigravityExecutionSecurity renders index 0 only. Every level above it
// is refused before spawn until policy rendering is implemented; the bypass
// level (index 0) is the only one that passes the program's own bypass flag.
var antigravityExecutionSecurity = agent.ExecutionSecurityRendering{}

// Manifest declares only what this adapter implements and has tested
// against a stub agent: a Headless session of one turn over the Agent
// Client Protocol, with model and effort selection, the program's own
// sub-agents projected as events, steering of the running turn by a second
// session/prompt, and resume by session/resume or session/load. MCP servers,
// tool policy and the interactive mode are declared absent. The usage read
// and login check (usage.go) are methods of the Provider, not manifest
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
		Stability:         agent.StabilityUnstable,
		Caps: agent.HarnessCaps{
			SupportsMessageInjection: true,
			SupportsSessionResume:    true,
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
			NoticeDelivery:         agent.NoticeDeliveryACP,
			// Proven only against the stub agent: the program's answer
			// order for a steering prompt is unproven (see doc.go).
			NoticeDeliveryEvidence: agent.NoticeDeliveryApproximated,
			// The adapter speaks only ACP to the program; which model
			// protocol and host the program uses is the program's own, so
			// the adapter claims none.
			Drives:      nil,
			DrivesHosts: nil,
			Transport:   agent.TransportSubprocessRPC,
		},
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
