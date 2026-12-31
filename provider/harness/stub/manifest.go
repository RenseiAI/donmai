package stub

import "github.com/RenseiAI/donmai/agent"

// Compile-time assertion: the stub provider satisfies HarnessProvider.
var _ agent.HarnessProvider = (*provider)(nil)

// Manifest returns the harness-family declaration for the test stub. Additive
// alongside Capabilities(). Unlike the real providers (whose Capabilities()
// is hardcoded and state-free), the stub's Capabilities() returns the
// CONFIGURABLE p.caps; to keep the manifest a faithful projection of the live
// declaration for ANY instance (including the zero-value the matrix parity
// test constructs), the agent-loop bools are derived from p.caps here rather
// than hardcoded. The DRIVE surface (the axis link) is fixed: the stub drives
// the sentinel "stub" protocol over HostLocal via direct-api.
//
// New() seeds p.caps with defaultCapabilities() (all-on), so the matrix
// generator — which harvests via New() — sees the all-on projection per
// P1-SPEC §2.8.
func (p *provider) Manifest() agent.HarnessManifest {
	c := p.caps
	events := []agent.EventKind{agent.EventInit, agent.EventSystem, agent.EventAssistantText, agent.EventLlmCall, agent.EventToolUse, agent.EventToolResult, agent.EventToolProgress, agent.EventResult, agent.EventError}
	ptyEvents := []agent.EventKind{agent.EventInit, agent.EventResult}
	return agent.HarnessManifest{
		Name:              agent.HarnessStub,
		HumanLabel:        "Test Stub",
		Family:            agent.FamilyHarness,
		ContractABI:       "harness/v2",
		ExecutionSecurity: stubExecutionSecurity,
		Caps: agent.HarnessCaps{
			SupportsMessageInjection: c.SupportsMessageInjection,
			SupportsSessionResume:    c.SupportsSessionResume,
			SupportsToolPlugins:      c.SupportsToolPlugins,
			AcceptsMcpServerSpec:     c.AcceptsMcpServerSpec,
			AcceptsAllowedToolsList:  c.AcceptsAllowedToolsList,
			EmitsSubagentEvents:      c.EmitsSubagentEvents,
			// Manifest-only: the stub emits no parent delegation id, so the
			// normalized ParentToolUseID field stays empty by contract.
			SetsParentToolUseID:     false,
			SupportsReasoningEffort: c.SupportsReasoningEffort,
			SupportsInterrupt:       c.SupportsInterrupt,
			SupportsTranscriptRead:  c.SupportsTranscriptRead,
			SupportsOneShot:         true,
			NativeJSONMode:          true,
			ToolPermissionFormat:    c.ToolPermissionFormat,
			StreamingTransport:      "none",
			// The stub's scripted loop lives in this process and its
			// Handle.Inject appends to it directly (handle.go), so the honest
			// declaration is the in-box one — the same answer the real in-box
			// harness (gemini-direct) gives.
			NoticeDelivery: agent.NoticeDeliveryInBoxLoop,
			// SupportsInteractivePTY declares the ADDITIONAL spawn mode added
			// alongside the scripted in-process loop: the deterministic fake
			// agent under a PTY (interactive.go), driven through the same
			// shared ptycli driver claude/codex/pi/shell use. It does NOT move
			// Transport — direct-api still names how the DEFAULT headless loop
			// runs; PTY is selected per Spawn call by Spec.Interactive, exactly
			// as it is for codex. See agent/harness.go's
			// HarnessCaps.SupportsInteractivePTY doc comment.
			SupportsInteractivePTY: true,
			Drives:                 []agent.WireProtocol{agent.ProtoStub},
			DrivesHosts:            []agent.ServingHost{agent.HostLocal},
			Transport:              agent.TransportDirectAPI,
		},
		PromptDelivery: []agent.PromptDeliveryProfile{{
			// The interactive child has exactly one input channel — the
			// terminal — so every channel it can honour resolves to the PTY
			// seed, and the ones it cannot are declared unsupported rather
			// than mapped onto a sink that would drop them while the receipt
			// said "delivered". A caller that needs the system channel through
			// anyway authorizes the documented downgrade to the user turn.
			ID: "stub/interactive/pty-seed-v1", Mode: agent.PromptModeHumanControlled,
			SystemDelivery: agent.PromptDeliveryUnsupported, BaseAppendDelivery: agent.PromptDeliveryUnsupported,
			BaseReplaceDelivery: agent.PromptDeliveryUnsupported, ContextDelivery: agent.PromptDeliveryStubPTYSeed,
			UserDelivery: agent.PromptDeliveryStubPTYSeed, AmendmentDelivery: agent.PromptDeliveryStubPTYSeed,
		}},
		ToolLifecycle: []agent.ToolLifecycleProfile{{
			ID: "stub/tool-lifecycle-v1", Mode: agent.PromptModeAutonomous,
			ToolPluginDelivery: agent.ToolDeliveryStubOracle, MCPDelivery: agent.ToolDeliveryStubOracle,
			NativeToolPolicyDelivery: agent.ToolDeliveryStubOracle, PermissionConfigDelivery: agent.ToolDeliveryStubOracle,
			MCPToolPolicyDelivery: agent.ToolDeliveryStubOracle, ToolHookDelivery: agent.ToolDeliveryStubOracle,
			LifecycleDelivery: agent.ToolDeliveryStubOracle, LifecycleFidelity: agent.EvidenceStructured, LifecycleEvents: events,
			ReplayDelivery: agent.ToolDeliveryStubOracle, ReplayFidelity: agent.EvidenceStructured, ReplayEvents: events,
			CleanupDelivery: agent.ToolDeliveryStubOracle, EvidenceTier: "unit_verified",
		}, {
			// The interactive child emits no structured events at all — the
			// PTY byte stream is the product — so this profile declares the
			// same coarse Init/Result surface the other interactive-capable
			// harnesses declare, not the structured oracle above.
			ID: "stub/interactive/tool-lifecycle-v1", Mode: agent.PromptModeHumanControlled,
			ToolPluginDelivery: agent.ToolDeliveryUnsupported, MCPDelivery: agent.ToolDeliveryUnsupported,
			// The two RESTRICTION channels are satisfied by construction, and
			// the two lines below are the whole reason ToolDeliveryNoToolSurface
			// exists. The interactive child is the deterministic fake agent
			// (stubagent): it prints a scripted transcript and exits. It has no
			// tool registry, no MCP client and no shell, so there is no call
			// site a deny-list could fail to reach and no capability an
			// allow-list could fail to withhold. Declaring Unsupported here
			// instead was not conservative, it was WRONG in the direction that
			// costs a session: any caller carrying a platform-composed
			// disallowedTools baseline — which is every interactive launch —
			// was denied at the pre-spawn compiler with "cannot apply required
			// entry", for a policy this child could not have violated.
			//
			// The claim is made auditable rather than merely asserted: the
			// received lists are carried to the child on
			// stubagent.EnvToolPolicy and printed as the first line of its own
			// transcript (interactive.go's withToolPolicyEnv).
			//
			// The GRANT channels above and below stay Unsupported and keep
			// denying. "The child has no tools" is a reason a MOUNT request
			// (tool plugins, MCP servers, tool hooks) cannot be honoured — not
			// a reason to claim it was.
			NativeToolPolicyDelivery: agent.ToolDeliveryNoToolSurface, PermissionConfigDelivery: agent.ToolDeliveryNoToolSurface,
			MCPToolPolicyDelivery: agent.ToolDeliveryUnsupported, ToolHookDelivery: agent.ToolDeliveryUnsupported,
			LifecycleDelivery: agent.ToolDeliveryCoarsePTYEvents, LifecycleFidelity: agent.EvidenceCoarse, LifecycleEvents: ptyEvents,
			ReplayDelivery: agent.ToolDeliveryTerminalCastReplay, ReplayFidelity: agent.EvidenceCoarse, ReplayEvents: ptyEvents,
			CleanupDelivery:    agent.ToolDeliveryHandleCleanup,
			FallbackDeliveries: []agent.ToolDeliveryKind{agent.ToolDeliveryCoarsePTYEvents, agent.ToolDeliveryTerminalCastReplay},
			EvidenceTier:       "unit_verified",
		}},
	}
}
