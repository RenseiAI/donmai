package pi

import "github.com/RenseiAI/donmai/agent"

// Compile-time assertion: the pi provider satisfies HarnessProvider.
var _ agent.HarnessProvider = (*Provider)(nil)

// Manifest returns the harness-family declaration for the pi loop-driver.
// Additive alongside Capabilities(); the agent-loop bools project
// Capabilities() (parity-tested in matrix/parity_test.go). pi runs
// `pi --mode rpc` as a subprocess and drives it over LF-delimited JSONL, so
// Transport is subprocess-jsonrpc and StreamingTransport is "ndjson".
// On a host requiring confinement, ExecutionSecurity derives its write and
// isolation claims from the current per-harness self-test. The zero-value
// provider remains probe-free and declares only index-zero security levels.
//
// pi's pi-ai layer natively speaks anthropic-messages, openai-chat,
// openai-responses, and gemini-generate (research/pi.md §3), making pi the
// broadest Drive surface in the fleet. The DrivesHosts set is intentionally
// broader than the authored matrix cells (DEC-2: declared capability is not
// claimed capability) — only pi × anthropic × direct and pi × openai ×
// direct are authored as cells today (both experimental/untested); every
// other host is a later one-row add gated on smoke coverage.
//
// DRIFT vs design §3 (code reality wins): the design listed HostGateway in
// DrivesHosts, but agent.HostGateway does not exist yet (the gateway is W3 /
// ADR-A, not merged). It is omitted here and re-added when the gateway ships.
// A `pi × local × local` cell is also NOT authored: the CompanyLocal endpoint
// only speaks ProtoOllama (provider/endpoint/local), which pi does not drive
// — a local openai-compat pi cell needs either a local-openai host on the
// local endpoint or routing via google × local, deferred as a follow-up.
func (p *Provider) Manifest() agent.HarnessManifest {
	// One Manifest() evaluation shares one validated attestation between
	// its execution-security rendering and its workarea caps: a second
	// self-test would re-probe the backend and could diverge, so both
	// derive from this single result. Only a both-mode, nonempty-digest
	// proof attests the read-only workarea protocol and enforcement;
	// every other proof leaves both workarea fields empty while a
	// single-mode proof still renders its one execution-security mode.
	attestation, ok := p.manifestAttestation()
	workareaProtocols, workareaEnforcement := workareaCapsFromAttestation(attestation, ok)
	events := []agent.EventKind{agent.EventInit, agent.EventSystem, agent.EventAssistantText, agent.EventLlmCall, agent.EventToolUse, agent.EventToolResult, agent.EventToolProgress, agent.EventResult, agent.EventError}
	// The interactive PTY spawn mode observes only the coarse Init/terminal
	// boundary the shared ptycli driver emits (byte-accurate terminal stream is
	// the product; program decision D4) — never the structured per-tool events
	// the headless RPC lane carries.
	ptyEvents := []agent.EventKind{agent.EventInit, agent.EventResult}
	return agent.HarnessManifest{
		Name:              agent.HarnessPi,
		HumanLabel:        "pi",
		Family:            agent.FamilyHarness,
		ContractABI:       "harness/v2",
		ExecutionSecurity: executionSecurityFromAttestation(attestation, ok),
		Skills:            piSkillProfile,
		Caps: agent.HarnessCaps{
			SupportsMessageInjection: true, // steer / follow_up
			SupportsSessionResume:    true, // session file + cursor replay (get_entries since=<id>)
			// SupportsToolPlugins is true: Spec.AdditionalExtensions
			// (ADR-2026-08-12 D1) now routes through the generic
			// tool-lifecycle plan (agent/tool_adaptation.go
			// legacyToolRequirements, ToolChannelToolPlugin), and the
			// headless ToolLifecycle profile below declares a real
			// ToolPluginDelivery for it — a populated delivery list is
			// admitted and receipted, never silently dropped, and the real
			// pi.registerTool call is proven against the real binary in both
			// exact modes: extension_delivery_real_binary_test.go owns the
			// headless evidence, while extension_delivery_test.go owns the
			// independent bare-PTY registration + invocation fixture. Both
			// exact profiles therefore declare the same delivery mechanism;
			// interactive evidence does not inherit the headless claim
			// (ADR-2026-08-06 D6).
			SupportsToolPlugins:     true,
			AcceptsMcpServerSpec:    false, // pi has no MCP by design; Spec.MCPServers is capability-gated-ignored
			AcceptsAllowedToolsList: true,  // enforced by OUR policy extension, not by pi
			EmitsSubagentEvents:     false,
			SetsParentToolUseID:     false, // the rpc protocol exposes no parent delegation id; the field stays empty by contract
			SupportsReasoningEffort: true,  // set_thinking_level off…max
			SupportsServiceSpeed:    true,  // provider speed field via the extension, direct Anthropic/OpenAI cells only (speed.go)
			SupportsOneShot:         true,  // pi --mode json single-shot lane
			NativeJSONMode:          false, // no server-constrained structured output ⇒ spawn-collect
			ToolPermissionFormat:    "claude",
			StreamingTransport:      "ndjson",
			// SupportsInteractivePTY declares an ADDITIONAL spawn mode (the bare
			// `pi` TUI under the shared ptycli driver — see interactive.go), NOT
			// a change to the declared Transport: Transport (subprocess-jsonrpc,
			// below) still names how the DEFAULT headless loop runs. The two are
			// orthogonal, exactly as claude/manifest.go and codex/manifest.go
			// document; PTY is selected per Spawn call by Spec.Interactive != nil,
			// never by a Transport value.
			SupportsInteractivePTY: true,
			// session-root-v1 with isolated-read-only-v1 is attested only
			// when the executable-bound confinement proof covers both
			// exact modes with a nonempty digest (workareaCapsFromAttestation
			// shares the single manifestAttestation above): a read-only
			// leaf then needs the executor OS boundary, which the
			// self-test proved with negative write/rename/remove/chmod
			// evidence. Every other proof leaves both fields empty, so
			// admission refuses an authority-bearing spec before any
			// child or state exists.
			MultiRepositoryWorkareaProtocols: workareaProtocols,
			RepositoryAuthorityEnforcement:   workareaEnforcement,
			// `pi --mode rpc` carries an explicit steering verb on the same
			// JSONL channel that drives the session: Handle.Inject maps to
			// steer while a turn is in flight and follow_up while idle
			// (handle.go). Shipped and driven.
			NoticeDelivery: agent.NoticeDeliveryRPCSteer,
			// Native compaction events on the RPC stream are the
			// harness-native context signal: the headless handle maps
			// each compaction_end to a typed ContextUsageEvent
			// (event_mapping.go) on its own Events channel, which the
			// runner's headless loop already forwards to the usage
			// series. Compaction-only: per-turn stream usage carries
			// input/output/cache/cost keys with no window share, so no
			// threshold leg is wired.
			ContextUsageSource: agent.ContextUsageSourceRPCUsage,
			Drives: []agent.WireProtocol{
				agent.ProtoAnthropicMessages,
				agent.ProtoOpenAIChat,
				agent.ProtoOpenAIResponses,
				agent.ProtoGeminiGenerate,
			},
			DrivesHosts: []agent.ServingHost{
				agent.HostDirect,
				agent.HostLocal,
				agent.HostBedrock,
				agent.HostVertex,
			},
			Transport: agent.TransportSubprocessRPC,
		},
		PromptDelivery: []agent.PromptDeliveryProfile{
			{
				ID: "pi/headless/rpc-v1", Mode: agent.PromptModeAutonomous,
				SystemDelivery: agent.PromptDeliveryPiSystemAppend, BaseAppendDelivery: agent.PromptDeliveryPiSystemAppend,
				BaseReplaceDelivery: agent.PromptDeliveryUnsupported, ContextDelivery: agent.PromptDeliveryPiSystemAppend,
				UserDelivery: agent.PromptDeliveryPiRPCPrompt, AmendmentDelivery: agent.PromptDeliveryPiRPCPrompt,
			},
			{
				// Interactive PTY: system instructions still ride pi's
				// `--append-system-prompt` CLI flag (a global flag the bare TUI
				// honors exactly as the headless lane does), but the user prompt
				// and initial context are seeded as pi's positional prompt
				// argument — the coarse PTY-seed channel, not an RPC prompt frame
				// (there is no RPC channel in this spawn mode). Mirrors the
				// codex/interactive PromptDelivery shape.
				ID: "pi/interactive/pty-v1", Mode: agent.PromptModeHumanControlled,
				SystemDelivery: agent.PromptDeliveryPiSystemAppend, BaseAppendDelivery: agent.PromptDeliveryPiSystemAppend,
				BaseReplaceDelivery: agent.PromptDeliveryUnsupported, ContextDelivery: agent.PromptDeliveryPiPTYSeed,
				UserDelivery: agent.PromptDeliveryPiPTYSeed, AmendmentDelivery: agent.PromptDeliveryPiPTYSeed,
			},
		},
		ToolLifecycle: []agent.ToolLifecycleProfile{
			{
				// Bumped v1 → v2 (ADR-2026-08-12 D6 / D1.3a): loading a pack
				// through Spec.AdditionalExtensions moves the declared
				// surface this exact profile grants, which is precisely what
				// the adapter version names — the family ABI (ContractABI
				// above) and the binary pin do not move. A receipt pinned to
				// "pi/headless/tool-lifecycle-v1" now denies at spawn rather
				// than silently reusing a stale profile identity.
				ID: "pi/headless/tool-lifecycle-v2", Mode: agent.PromptModeAutonomous,
				// ToolPluginDelivery is real, not Unsupported: a populated
				// Spec.AdditionalExtensions is materialized, digest-verified,
				// and loaded via pi's `-e` extension API
				// (materializeAdditionalExtensions in extension.go),
				// registering real tools against the pinned binary
				// (extension_delivery_real_binary_test.go
				// TestRealBinary_AdditionalExtension_ToolRegistersAndHeadlessUIRefusesPromptly).
				// Distinct delivery value from NativeToolPolicyDelivery/
				// PermissionConfigDelivery below: those name the ONE
				// handshake-verified policy extension every session loads;
				// this names the caller-supplied extensions riding alongside
				// it.
				ToolPluginDelivery: agent.ToolDeliveryPiAdditionalExtension, MCPDelivery: agent.ToolDeliveryUnsupported,
				NativeToolPolicyDelivery: agent.ToolDeliveryPiInjectedBoundary, PermissionConfigDelivery: agent.ToolDeliveryPiInjectedBoundary,
				MCPToolPolicyDelivery: agent.ToolDeliveryUnsupported, ToolHookDelivery: agent.ToolDeliveryUnsupported,
				LifecycleDelivery: agent.ToolDeliveryStructuredProviderEvents, LifecycleFidelity: agent.EvidenceStructured, LifecycleEvents: events,
				ReplayDelivery: agent.ToolDeliveryStructuredEventReplay, ReplayFidelity: agent.EvidenceStructured, ReplayEvents: events,
				CleanupDelivery: agent.ToolDeliveryHandleCleanup, EvidenceTier: "unit_verified",
			},
			{
				// Interactive PTY tells the D6 truth (ADR-2026-08-06): the coarse
				// terminal boundary the shared ptycli driver emits, replayed as a
				// terminal cast — NOT the headless lane's structured per-tool
				// events. It deliberately does NOT claim
				// pi_handshake_policy_extension: in PTY mode the Go adjudication
				// round-trip has no RPC channel, so the HUMAN at the attached
				// terminal plus pi's own native approval UI is the tool authority.
				// Declaring the injected-boundary GAP (Unsupported) rather than
				// inheriting the headless profile's evidence is D6's exact
				// requirement — interactive evidence never inherits headless.
				// ToolPluginDelivery is now independently real in this mode:
				// materializeAdditionalExtensions (interactive.go) digest-verifies
				// each delivery, bare pi receives it as an explicit -e path, and
				// TestSpawn_Interactive_AdditionalExtensionRealBarePTYRegistersAndExecutesTool
				// observes the registered name in pi's actual model request plus
				// one safe tool-result round trip. The mechanism matches headless;
				// the evidence does not inherit from it.
				//
				// NativeToolPolicyDelivery is REAL, though, and for a different
				// reason than the injected-boundary claim above stays a gap. The
				// SAME embedded extension this lane loads (never a second file)
				// also matches a stamped AllowedTools/DisallowedTools list LOCALLY
				// against every guarded tool_call, entirely in-process, with no RPC
				// and no handshake (extensions/donmai-policy.ts's !rpcMode branch;
				// interactive.go's interactiveChildEnv carries the stamped list onto
				// DONMAI_PI_ALLOWED_TOOLS/DONMAI_PI_DISALLOWED_TOOLS). That is a
				// genuinely different mechanism from ToolDeliveryPiInjectedBoundary
				// (which still names only the RPC-backed handshake+adjudication
				// round trip headless uses), so it gets its own delivery value —
				// ToolDeliveryPiInteractiveLocalToolPolicy — instead of reusing or
				// inheriting the headless claim. Scoped deliberately narrow:
				// PermissionConfigDelivery stays Unsupported, because the richer
				// regex/containment/default-decision engine (policy.go) still needs
				// the Go round trip this lane does not run.
				//
				// Bumped v2 -> v3 per the seam ADR's adapter-version rule: the
				// tool-plugin surface moved after v2 added the local allowed/
				// disallowed-tools channel. The family ABI and binary pin do not
				// move, and a receipt pinned to v2 denies rather than silently
				// acquiring this new delivery claim.
				// Conformance: agent/tool_adaptation_test.go
				// TestToolLifecyclePiInteractiveAllowedDisallowedToolsAdmitLocally
				// (generic-plan admission) and this package's scripted
				// interactive-local-tool-policy fixtures (the extension's actual
				// enforcement, against the real production source, no pi binary
				// needed).
				// Bumped v3 -> v4: the registered capability-realization set now
				// includes downstream native workflow-authoring tools. Old v3 receipts
				// must refuse rather than silently acquiring the wider surface.
				// Bumped v4 -> v5: the downstream realization now binds its complete
				// server/transport identity alongside the native tool surface. Old v4
				// receipts must refuse rather than silently acquiring that identity.
				// Bumped v5 -> v6: applied common-config evidence is now part of the
				// pre-registration runtime realization. Old v5 receipts remain historical
				// evidence and cannot silently acquire that stronger claim.
				ID: "pi/interactive/tool-lifecycle-v6", Mode: agent.PromptModeHumanControlled,
				ToolPluginDelivery: agent.ToolDeliveryPiAdditionalExtension, MCPDelivery: agent.ToolDeliveryUnsupported,
				NativeToolPolicyDelivery: agent.ToolDeliveryPiInteractiveLocalToolPolicy, PermissionConfigDelivery: agent.ToolDeliveryUnsupported,
				MCPToolPolicyDelivery: agent.ToolDeliveryUnsupported, ToolHookDelivery: agent.ToolDeliveryUnsupported,
				LifecycleDelivery: agent.ToolDeliveryCoarsePTYEvents, LifecycleFidelity: agent.EvidenceCoarse, LifecycleEvents: ptyEvents,
				ReplayDelivery: agent.ToolDeliveryTerminalCastReplay, ReplayFidelity: agent.EvidenceCoarse, ReplayEvents: ptyEvents,
				CleanupDelivery:    agent.ToolDeliveryHandleCleanup,
				FallbackDeliveries: []agent.ToolDeliveryKind{agent.ToolDeliveryCoarsePTYEvents, agent.ToolDeliveryTerminalCastReplay},
				EvidenceTier:       "unit_verified",
			},
		},
	}
}

// Capabilities returns the flat agent-loop capability projection. The matrix
// parity gate asserts these agree field-for-field with Manifest().Caps.
func (p *Provider) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		SupportsMessageInjection: true,
		SupportsSessionResume:    true,
		// SupportsToolPlugins is true — see the matching comment on
		// Manifest().Caps; TestParity_ManifestAgreesWithCapabilities pins
		// the two together.
		SupportsToolPlugins: true,
		// pi has NO permission system of its own — the donmai policy
		// extension IS the permission config consumer, so the provider
		// requires a structured policy to adjudicate against.
		NeedsPermissionConfig:   true,
		EmitsSubagentEvents:     false,
		SupportsReasoningEffort: true,
		SupportsServiceSpeed:    true,
		ToolPermissionFormat:    "claude",
		AcceptsAllowedToolsList: true,
		AcceptsMcpServerSpec:    false,
		HumanLabel:              "pi",
	}
}
