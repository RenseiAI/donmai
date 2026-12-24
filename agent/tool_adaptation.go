package agent

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// ToolLifecycleContractVersion is the closed tool, MCP, policy, lifecycle,
// replay, and cleanup adaptation contract. Child topology is deliberately not
// part of this contract; it belongs to the session graph.
const ToolLifecycleContractVersion = "donmai.tool-lifecycle/v1alpha1"

// ToolLifecycleChannel identifies independently enforced operational inputs.
type ToolLifecycleChannel string

// Tool lifecycle channels are the independently enforced input and evidence axes.
const (
	// ToolChannelToolPlugin carries a requested harness tool-plugin surface.
	ToolChannelToolPlugin       ToolLifecycleChannel = "tool_plugin"
	ToolChannelMCPServer        ToolLifecycleChannel = "mcp_server"
	ToolChannelAllowedTools     ToolLifecycleChannel = "allowed_tools"
	ToolChannelDisallowedTools  ToolLifecycleChannel = "disallowed_tools"
	ToolChannelPermissionConfig ToolLifecycleChannel = "permission_config"
	ToolChannelMCPToolNames     ToolLifecycleChannel = "mcp_tool_names"
	ToolChannelToolHook         ToolLifecycleChannel = "tool_hook"
	ToolChannelLifecycle        ToolLifecycleChannel = "lifecycle_event"
	ToolChannelReplay           ToolLifecycleChannel = "replay"
	ToolChannelCleanup          ToolLifecycleChannel = "cleanup"
)

// ToolDeliveryKind names the exact native or injected boundary evidenced by a
// harness profile. Unsupported is a capability value, never permission to
// strip a requested field.
type ToolDeliveryKind string

// Tool delivery kinds identify exact native, injected, or unsupported boundaries.
const (
	// ToolDeliveryUnsupported denies requirements on an unavailable boundary.
	ToolDeliveryUnsupported           ToolDeliveryKind = "unsupported"
	ToolDeliveryStubOracle            ToolDeliveryKind = "stub_oracle"
	ToolDeliveryClaudeCLIAllowDeny    ToolDeliveryKind = "claude_cli_allow_deny"
	ToolDeliveryClaudeMCPConfig       ToolDeliveryKind = "claude_cli_mcp_config"
	ToolDeliveryCodexApprovalBridge   ToolDeliveryKind = "codex_approval_bridge"
	ToolDeliveryCodexAppServerMCP     ToolDeliveryKind = "codex_app_server_mcp"
	ToolDeliveryCodexCLIMCPConfig     ToolDeliveryKind = "codex_cli_mcp_config"
	ToolDeliveryGeminiNativeBoundary  ToolDeliveryKind = "gemini_in_box_native_boundary"
	ToolDeliveryGeminiMCPBridge       ToolDeliveryKind = "gemini_in_box_mcp_bridge"
	ToolDeliveryOpenCodePermissionMap ToolDeliveryKind = "opencode_permission_map"
	ToolDeliveryOpenCodeProjectMCP    ToolDeliveryKind = "opencode_project_mcp_config"
	// ToolDeliveryMuseApprovalBridge is the muse MSP approval bridge:
	// approval/request server-requests evaluated against
	// Spec.PermissionConfig, answered via approval/decide.
	ToolDeliveryMuseApprovalBridge ToolDeliveryKind = "muse_approval_bridge"
	// ToolDeliveryMuseSessionMCP is the muse inline session MCP surface:
	// config.mcpServers on session/start and session/resume.
	ToolDeliveryMuseSessionMCP ToolDeliveryKind = "muse_session_mcp"
	// ToolDeliveryACPPermissionAnswers answers the Agent Client Protocol's
	// session/request_permission from the session's tool policy
	// (AllowedTools, DisallowedTools, PermissionConfig). It covers only the
	// calls the agent asks about.
	ToolDeliveryACPPermissionAnswers ToolDeliveryKind = "acp_permission_answers"
	// ToolDeliveryACPSessionMCP passes the session's MCP servers in the
	// mcpServers field of the Agent Client Protocol's session/new.
	ToolDeliveryACPSessionMCP      ToolDeliveryKind = "acp_session_new_mcp"
	ToolDeliveryPiInjectedBoundary ToolDeliveryKind = "pi_handshake_policy_extension"
	// ToolDeliveryPiAdditionalExtension is pi's tool_plugin channel: one or
	// more Spec.AdditionalExtensions (ADR-2026-08-12 D1) materialized into
	// the per-session state directory, digest-verified after materialization,
	// and loaded by explicit `-e` path alongside — never displacing or
	// reordering — the trust-boundary policy extension that
	// ToolDeliveryPiInjectedBoundary names. The two are deliberately distinct
	// values: PiInjectedBoundary names the ONE handshake-verified policy
	// extension every pi session loads; PiAdditionalExtension names the
	// caller-supplied, digest-verified extensions riding alongside it that
	// register new tools (ADR-2026-08-06 D1.1: an injected pack's tools are
	// native_tool_definition entries delivered as a materialized artifact
	// selected by an explicit load path — no new channel name, just this
	// harness's own answer on the existing tool_plugin channel).
	ToolDeliveryPiAdditionalExtension ToolDeliveryKind = "pi_additional_extension_registration"
	// ToolDeliveryPiInteractiveLocalToolPolicy is pi's INTERACTIVE-lane answer
	// on the allowed/disallowed-tools channel. The same embedded policy
	// extension headless loads is also loaded via `-e` in PTY mode
	// (extension.go materializes it for both spawn modes; interactive.go
	// never displaces it) — but the RPC-mode handshake and Go-adjudication
	// round trip ToolDeliveryPiInjectedBoundary names is unconditionally
	// skipped there (extensions/donmai-policy.ts: no DONMAI_PI_HANDSHAKE in
	// the child env, so rpcMode is false and no ctx.ui round trip is ever
	// attempted). This delivery names a DIFFERENT mechanism the same loaded
	// extension provides instead: a stamped Spec.AllowedTools/DisallowedTools
	// list is carried onto the child env and matched LOCALLY, in-process,
	// against every guarded tool_call — no RPC, no handshake, no Go-side
	// round trip. It is deliberately a distinct value from
	// ToolDeliveryPiInjectedBoundary (which still names only the RPC-backed
	// boundary) and narrower than the full policy.go engine that boundary
	// answers with: PermissionConfigDelivery stays Unsupported on the
	// interactive profile, because the richer regex/containment/default-
	// decision behavior still needs the Go round trip this lane does not run.
	ToolDeliveryPiInteractiveLocalToolPolicy ToolDeliveryKind = "pi_interactive_local_tool_policy"
	// ToolDeliveryNoToolSurface is the answer of a harness whose child
	// REGISTERS NO TOOLS AT ALL on a channel that only ever RESTRICTS tool
	// use. It is not a synonym for Unsupported and it is not a downgrade: the
	// restriction is honoured, in full, by construction — an agent that can
	// invoke nothing has already satisfied every deny-list, and the empty set
	// of invocable tools is a subset of every allow-list.
	//
	// It is deliberately narrow, and the narrowing is what keeps it honest:
	//
	//   - It is only ever a truthful answer on the RESTRICTION channels
	//     (allowed_tools, disallowed_tools, permission_config). On a GRANT
	//     channel — mcp_server, tool_plugin, tool_hook — the caller is asking
	//     for a capability to be MOUNTED, and "the child has no tools" is a
	//     reason those requests are undeliverable, not a reason they are
	//     satisfied. A profile declaring this kind on a grant channel would be
	//     claiming a mount it never performed.
	//   - It is a claim about the CHILD, not about the adapter. A harness may
	//     only declare it when its child process has no tool-invocation
	//     surface whatsoever, so there is nothing a policy could fail to be
	//     applied to. A harness that runs tools and merely cannot configure
	//     them still declares Unsupported and still denies — that is the
	//     spawn-killing denial this contract exists to produce.
	//
	// The one declaring profile today is the stub harness's interactive
	// (human_controlled) mode: its child is a scripted fake agent that prints
	// a transcript and exits, with no tool registry, no MCP client and no
	// shell. See provider/harness/stub/manifest.go, which also records the
	// received policy in the child's own scenario transcript so the claim is
	// observable rather than merely asserted.
	ToolDeliveryNoToolSurface            ToolDeliveryKind = "no_tool_surface"
	ToolDeliveryStructuredProviderEvents ToolDeliveryKind = "structured_provider_events"
	ToolDeliveryCoarsePTYEvents          ToolDeliveryKind = "coarse_pty_events"
	ToolDeliveryStructuredEventReplay    ToolDeliveryKind = "structured_event_replay"
	ToolDeliveryTerminalCastReplay       ToolDeliveryKind = "terminal_cast_replay"
	ToolDeliveryHandleCleanup            ToolDeliveryKind = "handle_stop_and_resource_cleanup"
)

// EvidenceFidelity makes headless structured events and PTY byte/coarse
// evidence distinct. A coarse profile never inherits a structured claim.
type EvidenceFidelity string

// Evidence fidelity values distinguish unavailable, coarse PTY, and structured evidence.
const (
	// EvidenceUnsupported declares that the mode supplies no such evidence.
	EvidenceUnsupported EvidenceFidelity = "unsupported"
	EvidenceCoarse      EvidenceFidelity = "coarse"
	EvidenceStructured  EvidenceFidelity = "structured"
)

// ToolLifecycleProfile is the exact harness/version/mode declaration. Each
// independent field prevents MCP support from being inferred from a plugin
// boolean, or an approval bridge from being inferred from an autonomous flag.
type ToolLifecycleProfile struct {
	ID                       string             `json:"id"`
	Mode                     PromptSessionMode  `json:"mode"`
	ToolPluginDelivery       ToolDeliveryKind   `json:"toolPluginDelivery"`
	MCPDelivery              ToolDeliveryKind   `json:"mcpDelivery"`
	NativeToolPolicyDelivery ToolDeliveryKind   `json:"nativeToolPolicyDelivery"`
	PermissionConfigDelivery ToolDeliveryKind   `json:"permissionConfigDelivery"`
	MCPToolPolicyDelivery    ToolDeliveryKind   `json:"mcpToolPolicyDelivery"`
	ToolHookDelivery         ToolDeliveryKind   `json:"toolHookDelivery"`
	LifecycleDelivery        ToolDeliveryKind   `json:"lifecycleDelivery"`
	LifecycleFidelity        EvidenceFidelity   `json:"lifecycleFidelity"`
	LifecycleEvents          []EventKind        `json:"lifecycleEvents"`
	ReplayDelivery           ToolDeliveryKind   `json:"replayDelivery"`
	ReplayFidelity           EvidenceFidelity   `json:"replayFidelity"`
	ReplayEvents             []EventKind        `json:"replayEvents"`
	CleanupDelivery          ToolDeliveryKind   `json:"cleanupDelivery"`
	FallbackDeliveries       []ToolDeliveryKind `json:"fallbackDeliveries,omitempty"`
	EvidenceTier             string             `json:"evidenceTier"`
	ProductionEligible       bool               `json:"productionEligible"`
	NamedExtensionEntries    bool               `json:"namedExtensionEntries,omitempty"`
}

// ToolHookRequirement names a hook whose delivery must be proved before
// spawn. Kind remains open to the composing layer while the enclosing schema
// is closed; empty identities/kinds are malformed.
type ToolHookRequirement struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Required bool   `json:"required"`
}

// LifecycleRequirement names one normalized event and its minimum fidelity.
type LifecycleRequirement struct {
	ID               string           `json:"id"`
	Event            EventKind        `json:"event"`
	Required         bool             `json:"required"`
	MinimumFidelity  EvidenceFidelity `json:"minimumFidelity"`
	ParametersDigest string           `json:"parametersDigest,omitempty"`
}

// ToolLifecycleFallback is a caller-authorized alternate. The selected
// delivery must also be declared by the exact profile.
type ToolLifecycleFallback struct {
	ID      string               `json:"id"`
	Channel ToolLifecycleChannel `json:"channel"`
	To      ToolDeliveryKind     `json:"to"`
}

// ToolLifecyclePlan carries requirements not already present as legacy Spec
// fields. Legacy non-empty fields are projected as required entries and cannot
// be made optional through this plan.
type ToolLifecyclePlan struct {
	ContractVersion          string                         `json:"contractVersion"`
	AdmissionReceiptID       string                         `json:"admissionReceiptId,omitempty"`
	ClaimReceiptID           string                         `json:"claimReceiptId,omitempty"`
	OperationalPayloadDigest string                         `json:"operationalPayloadDigest,omitempty"`
	RequireToolPlugins       bool                           `json:"requireToolPlugins,omitempty"`
	ToolHooks                []ToolHookRequirement          `json:"toolHooks,omitempty"`
	Lifecycle                []LifecycleRequirement         `json:"lifecycle,omitempty"`
	Replay                   *LifecycleRequirement          `json:"replay,omitempty"`
	RequireCleanup           bool                           `json:"requireCleanup,omitempty"`
	CleanupParametersDigest  string                         `json:"cleanupParametersDigest,omitempty"`
	AuthorizedFallbacks      []ToolLifecycleFallback        `json:"authorizedFallbacks,omitempty"`
	CapabilityRealizations   []CapabilityRealizationBinding `json:"capabilityRealizations,omitempty"`
}

// ToolAdaptationOutcome is the immutable pre-spawn result for one entry.
type ToolAdaptationOutcome string

// Tool adaptation outcomes distinguish admission, runtime proof, downgrade,
// and denial. Pending values remain readable for pre-promotion receipts but
// the v1alpha1 compiler does not emit them without durable promotion support.
const (
	// ToolOutcomeAdmitted records that an exact delivery boundary was selected.
	ToolOutcomeAdmitted       ToolAdaptationOutcome = "admitted"
	ToolOutcomePendingRuntime ToolAdaptationOutcome = "pending_runtime"
	ToolOutcomePendingCleanup ToolAdaptationOutcome = "pending_cleanup"
	ToolOutcomeDenied         ToolAdaptationOutcome = "denied"
	ToolOutcomeDowngraded     ToolAdaptationOutcome = "downgraded"
)

// ToolAdaptationDenialCode is the typed failure taxonomy.
type ToolAdaptationDenialCode string

// Tool adaptation denial codes form the closed pre-spawn failure taxonomy.
const (
	// ToolDenialUnsupportedContract rejects an unknown contract version.
	ToolDenialUnsupportedContract   ToolAdaptationDenialCode = "unsupported_contract_version"
	ToolDenialMalformedPlan         ToolAdaptationDenialCode = "malformed_tool_lifecycle_plan"
	ToolDenialDeliveryUnsupported   ToolAdaptationDenialCode = "delivery_unsupported"
	ToolDenialDowngradeUnauthorized ToolAdaptationDenialCode = "downgrade_not_authorized"
	ToolDenialApplicationFailed     ToolAdaptationDenialCode = "application_failed"
)

// ToolLifecycleEntry records provenance without copying policies, commands,
// server environment, or any other potentially secret-bearing input.
type ToolLifecycleEntry struct {
	ID             string                   `json:"id"`
	Channel        ToolLifecycleChannel     `json:"channel"`
	Required       bool                     `json:"required"`
	Outcome        ToolAdaptationOutcome    `json:"outcome"`
	Delivery       ToolDeliveryKind         `json:"delivery,omitempty"`
	InputDigest    string                   `json:"inputDigest,omitempty"`
	FallbackAuthID string                   `json:"fallbackAuthorizationId,omitempty"`
	DenialCode     ToolAdaptationDenialCode `json:"denialCode,omitempty"`
}

// ToolLifecycleReceipt is persisted before provider side effects. Evidence
// tier and production eligibility are separate from declared capability.
type ToolLifecycleReceipt struct {
	ContractVersion          string                        `json:"contractVersion"`
	AdmissionReceiptID       string                        `json:"admissionReceiptId,omitempty"`
	ClaimReceiptID           string                        `json:"claimReceiptId,omitempty"`
	OperationalPayloadDigest string                        `json:"operationalPayloadDigest,omitempty"`
	ProfileID                string                        `json:"profileId"`
	Decision                 string                        `json:"decision"`
	EvidenceTier             string                        `json:"evidenceTier"`
	ProductionEligible       bool                          `json:"productionEligible"`
	Entries                  []ToolLifecycleEntry          `json:"entries"`
	CapabilityRealizations   []CapabilityRealizationResult `json:"capabilityRealizations,omitempty"`
}

// ToolAdaptationError is returned before any provider process starts.
type ToolAdaptationError struct {
	Code    ToolAdaptationDenialCode
	Channel ToolLifecycleChannel
	Detail  string
}

func (e *ToolAdaptationError) Error() string {
	return fmt.Sprintf("tool/lifecycle adaptation denied (%s, channel=%s): %s", e.Code, e.Channel, e.Detail)
}

// ToolLifecycleProfile returns the exact mode profile or false.
func (m HarnessManifest) ToolLifecycleProfile(mode PromptSessionMode) (ToolLifecycleProfile, bool) {
	for _, profile := range m.ToolLifecycle {
		if profile.Mode == mode {
			return profile, true
		}
	}
	return ToolLifecycleProfile{}, false
}

// ToolLifecycleProfileByID returns one exact profile variant for a mode.
func (m HarnessManifest) ToolLifecycleProfileByID(profileID string, mode PromptSessionMode) (ToolLifecycleProfile, bool) {
	for _, profile := range m.ToolLifecycle {
		if profile.ID == profileID && profile.Mode == mode {
			return profile, true
		}
	}
	return ToolLifecycleProfile{}, false
}

// SelectedToolLifecycleProfile resolves process selection or the historical
// first profile for the Spec's mode when no variant was selected.
func SelectedToolLifecycleProfile(spec Spec, manifest HarnessManifest) (ToolLifecycleProfile, bool) {
	mode := PromptModeForSpec(spec)
	if profileID := ToolLifecycleProfileID(spec); profileID != "" {
		return manifest.ToolLifecycleProfileByID(profileID, mode)
	}
	return manifest.ToolLifecycleProfile(mode)
}

// EnsureToolLifecyclePlan projects an absent plan to the current contract.
func EnsureToolLifecyclePlan(spec Spec) ToolLifecyclePlan {
	if spec.ToolLifecyclePlan != nil {
		return *spec.ToolLifecyclePlan
	}
	return ToolLifecyclePlan{ContractVersion: ToolLifecycleContractVersion}
}

// PrepareHarness applies prompt adaptation first, then the independent
// tool/MCP/lifecycle contract. Both complete before provider side effects.
func PrepareHarness(spec Spec, manifest HarnessManifest) (Spec, error) {
	if spec.PreparedHarness != nil {
		return ApplyPreparedHarness(spec, manifest)
	}
	if err := ValidateSpecCapabilities(spec, manifest); err != nil {
		return spec, err
	}
	// Refuse a stamped execution-security level this exact harness and mode
	// cannot render before any prompt, tool or provider side effect.
	if _, err := RenderExecutionSecurity(spec, manifest); err != nil {
		return spec, err
	}
	source := spec
	if spec.UserTurn != nil {
		var err error
		if source, err = withUserTurn(spec); err != nil {
			return spec, err
		}
	}
	adapted, err := PreparePrompt(source, manifest)
	if err != nil {
		return spec, err
	}
	return PrepareToolLifecycle(adapted, manifest)
}

// PrepareToolLifecycle compiles and persists the exact mode receipt.
func PrepareToolLifecycle(spec Spec, manifest HarnessManifest) (Spec, error) {
	profile, ok := SelectedToolLifecycleProfile(spec, manifest)
	if !ok {
		plan := EnsureToolLifecyclePlan(spec)
		receipt := ToolLifecycleReceipt{
			ContractVersion:          ToolLifecycleContractVersion,
			AdmissionReceiptID:       plan.AdmissionReceiptID,
			ClaimReceiptID:           plan.ClaimReceiptID,
			OperationalPayloadDigest: plan.OperationalPayloadDigest,
			Decision:                 "denied",
		}
		err := &ToolAdaptationError{Code: ToolDenialDeliveryUnsupported, Detail: "manifest has no tool/lifecycle profile for requested session mode"}
		if receiptErr := emitToolLifecycleReceipt(spec, receipt); receiptErr != nil {
			return spec, receiptPersistenceError(receiptErr)
		}
		return spec, err
	}
	adapted, receipt, err := AdaptToolLifecycle(spec, profile)
	if err != nil {
		if receiptErr := emitToolLifecycleReceipt(spec, receipt); receiptErr != nil {
			return spec, receiptPersistenceError(receiptErr)
		}
		return spec, err
	}
	if receiptErr := emitToolLifecycleReceipt(spec, receipt); receiptErr != nil {
		return spec, receiptPersistenceError(receiptErr)
	}
	adapted.ToolLifecycleReceipt = &receipt
	return adapted, nil
}

func receiptPersistenceError(err error) *ToolAdaptationError {
	return &ToolAdaptationError{Code: ToolDenialApplicationFailed, Detail: "persist tool/lifecycle receipt: " + err.Error()}
}

func emitToolLifecycleReceipt(spec Spec, receipt ToolLifecycleReceipt) error {
	if spec.OnToolLifecycleAdapted != nil {
		return spec.OnToolLifecycleAdapted(receipt)
	}
	return nil
}

type toolRequirement struct {
	id       string
	channel  ToolLifecycleChannel
	required bool
	delivery ToolDeliveryKind
	digest   string
	// fallbackDenied blocks the downgrade lane for a requirement no alternate
	// delivery could satisfy — an authorized downgrade selects a different
	// boundary, it never invents evidence the exact profile does not declare.
	fallbackDenied bool
	// pendingOutcome is the admitted outcome for a requirement whose delivery
	// boundary is proved pre-spawn but whose evidence only exists at runtime or
	// cleanup. Pre-spawn channels leave it empty and record `admitted`.
	pendingOutcome ToolAdaptationOutcome
}

// admittedOutcome names the receipt outcome for a requirement whose delivery
// boundary the exact profile declares. Per
// ADR-2026-08-06-harness-adaptation-plan-and-receipt.md D4, pre-spawn entries
// must already be terminal, while runtime and cleanup entries are explicitly
// pending and transition through append-only outcome records.
func (r toolRequirement) admittedOutcome() ToolAdaptationOutcome {
	if r.pendingOutcome != "" {
		return r.pendingOutcome
	}
	return ToolOutcomeAdmitted
}

// runtimeEvidenceRequirement answers one lifecycle or replay requirement
// against the exact profile's declared surface, per harness rather than per
// channel. The profile is the executor-attested inventory
// (ADR-2026-08-08-harness-authority-admission-plane-parked.md D3.2: the
// attestation derives from the same generated artifact the executor reads), so
// a harness that declares the event at the demanded fidelity delivers it and
// one that does not degrades through the contract's named lanes:
//
//   - an event the profile never emits cannot be rescued by an alternate
//     delivery, so the downgrade lane is closed and a required entry denies;
//   - a fidelity shortfall is exactly what an authorized downgrade names, so the
//     downgrade lane stays open — a coarse profile never inherits a structured
//     claim (ADR-2026-08-06 D6) but may still be accepted as coarse when the
//     caller authorized that alternate before admission.
func runtimeEvidenceRequirement(requirement LifecycleRequirement, channel ToolLifecycleChannel, delivery ToolDeliveryKind, fidelity EvidenceFidelity, events []EventKind) toolRequirement {
	out := toolRequirement{
		id:             requirement.ID,
		channel:        channel,
		required:       requirement.Required,
		delivery:       delivery,
		digest:         requirementInputDigest(requirement.ParametersDigest, requirement),
		pendingOutcome: ToolOutcomePendingRuntime,
	}
	if !declaresEvent(events, requirement.Event) {
		out.delivery = ToolDeliveryUnsupported
		out.fallbackDenied = true
		return out
	}
	if fidelityRank(fidelity) < fidelityRank(requirement.MinimumFidelity) {
		out.delivery = ToolDeliveryUnsupported
	}
	return out
}

func declaresEvent(events []EventKind, event EventKind) bool {
	for _, declared := range events {
		if declared == event {
			return true
		}
	}
	return false
}

// AdaptToolLifecycle is the pure pre-spawn compiler.
func AdaptToolLifecycle(spec Spec, profile ToolLifecycleProfile) (Spec, ToolLifecycleReceipt, error) {
	plan := EnsureToolLifecyclePlan(spec)
	receipt := ToolLifecycleReceipt{
		ContractVersion:          ToolLifecycleContractVersion,
		AdmissionReceiptID:       plan.AdmissionReceiptID,
		ClaimReceiptID:           plan.ClaimReceiptID,
		OperationalPayloadDigest: plan.OperationalPayloadDigest,
		ProfileID:                profile.ID,
		Decision:                 "denied",
		EvidenceTier:             profile.EvidenceTier,
		ProductionEligible:       profile.ProductionEligible,
	}
	deny := func(code ToolAdaptationDenialCode, channel ToolLifecycleChannel, id, digest, detail string) (Spec, ToolLifecycleReceipt, error) {
		receipt.Entries = append(receipt.Entries, ToolLifecycleEntry{ID: id, Channel: channel, Required: true, Outcome: ToolOutcomeDenied, InputDigest: digest, DenialCode: code})
		return spec, receipt, &ToolAdaptationError{Code: code, Channel: channel, Detail: detail}
	}

	if plan.ContractVersion != ToolLifecycleContractVersion {
		return deny(ToolDenialUnsupportedContract, "", "tool-lifecycle-plan", "", fmt.Sprintf("got %q", plan.ContractVersion))
	}
	if detail := validateToolLifecycleProfile(profile); detail != "" {
		return deny(ToolDenialMalformedPlan, "", "tool-lifecycle-profile", "", detail)
	}
	if detail := validateToolLifecyclePlan(plan); detail != "" {
		return deny(ToolDenialMalformedPlan, "", "tool-lifecycle-plan", "", detail)
	}
	if channel, detail := validateLegacyToolInputs(spec); detail != "" {
		return deny(ToolDenialMalformedPlan, channel, "legacy-tool-input", "", detail)
	}

	requirements := legacyToolRequirements(spec, profile)
	namedMCPRequirements, namedMCPDetail := namedMCPServerRequirements(spec, profile, plan.CapabilityRealizations)
	if namedMCPDetail != "" {
		return deny(ToolDenialMalformedPlan, ToolChannelMCPServer, "named-mcp-server", "", namedMCPDetail)
	}
	requirements = append(requirements, namedMCPRequirements...)
	namedExtensionRequirements, namedExtensionDetail := namedAdditionalExtensionRequirements(spec, profile, plan.CapabilityRealizations)
	if namedExtensionDetail != "" {
		return deny(ToolDenialMalformedPlan, ToolChannelToolPlugin, "named-additional-extension", "", namedExtensionDetail)
	}
	requirements = append(requirements, namedExtensionRequirements...)
	if plan.RequireToolPlugins {
		requirements = append(requirements, toolRequirement{id: "tool-plugins", channel: ToolChannelToolPlugin, required: true, delivery: profile.ToolPluginDelivery, digest: digestToolInput(true)})
	}
	for _, hook := range plan.ToolHooks {
		requirements = append(requirements, toolRequirement{id: hook.ID, channel: ToolChannelToolHook, required: hook.Required, delivery: profile.ToolHookDelivery, digest: digestToolInput(hook)})
	}
	// Lifecycle, replay, and cleanup are runtime and cleanup phase channels:
	// the pre-spawn compiler proves the exact profile declares the delivery
	// boundary, and the evidence itself arrives later. Answering them per
	// harness from the profile — rather than denying every harness alike — is
	// what keeps the receipt truthful in both directions: a profile that
	// declares the boundary admits it as pending, and one that does not records
	// a denied entry naming the channel.
	for _, lifecycle := range plan.Lifecycle {
		requirements = append(requirements, runtimeEvidenceRequirement(lifecycle, ToolChannelLifecycle, profile.LifecycleDelivery, profile.LifecycleFidelity, profile.LifecycleEvents))
	}
	if plan.Replay != nil {
		requirements = append(requirements, runtimeEvidenceRequirement(*plan.Replay, ToolChannelReplay, profile.ReplayDelivery, profile.ReplayFidelity, profile.ReplayEvents))
	}
	if plan.RequireCleanup {
		// Cleanup carries no event or fidelity axis: the profile either declares
		// a teardown boundary for its handles and resources or it does not.
		requirements = append(requirements, toolRequirement{id: "cleanup", channel: ToolChannelCleanup, required: true, delivery: profile.CleanupDelivery, digest: requirementInputDigest(plan.CleanupParametersDigest, true), pendingOutcome: ToolOutcomePendingCleanup})
	}
	if len(namedMCPRequirements) > 0 || len(namedExtensionRequirements) > 0 {
		if detail := validateNamedMCPRequirementCollisions(requirements); detail != "" {
			return deny(ToolDenialMalformedPlan, ToolChannelMCPServer, "named-mcp-server", "", detail)
		}
	}

	for _, requirement := range requirements {
		entry := ToolLifecycleEntry{ID: requirement.id, Channel: requirement.channel, Required: requirement.required, InputDigest: requirement.digest}
		if requirement.delivery != ToolDeliveryUnsupported {
			entry.Outcome = requirement.admittedOutcome()
			entry.Delivery = requirement.delivery
			receipt.Entries = append(receipt.Entries, entry)
			continue
		}
		if fallback, ok := authorizedToolFallback(plan, profile, requirement.channel); ok && !requirement.fallbackDenied {
			entry.Outcome = ToolOutcomeDowngraded
			entry.Delivery = fallback.To
			entry.FallbackAuthID = fallback.ID
			receipt.Entries = append(receipt.Entries, entry)
			continue
		}
		entry.Outcome = ToolOutcomeDenied
		entry.DenialCode = ToolDenialDeliveryUnsupported
		receipt.Entries = append(receipt.Entries, entry)
		if requirement.required {
			return spec, receipt, &ToolAdaptationError{Code: ToolDenialDeliveryUnsupported, Channel: requirement.channel, Detail: fmt.Sprintf("exact harness profile %q cannot apply required entry %q", profile.ID, requirement.id)}
		}
	}

	receipt.Decision = "ready"
	results, realizationErr := ResolveCapabilityRealizationResults(plan.CapabilityRealizations, receipt.Entries)
	receipt.CapabilityRealizations = results
	if realizationErr != nil {
		receipt.Decision = "denied"
		return spec, receipt, &ToolAdaptationError{Code: ToolDenialApplicationFailed, Detail: realizationErr.Error()}
	}
	return dropDeniedAdvisoryExtensions(spec, receipt.Entries), receipt, nil
}

// toolDesignatorRe matches the tool-designator permission grammar:
// a tool name (`Read`, `mcp__linear__list_issues`) optionally followed by a
// single parenthesized argument glob (`Bash(git *)`, `Bash(*)`). This is the
// grammar agent cards express AllowedTools/DisallowedTools in and the grammar
// the codex approval bridge's compilePatterns consumes ahead of its raw-regex
// fallback. Kept deliberately narrow: one leading identifier, one optional
// trailing "(...)" group spanning the rest of the string.
var toolDesignatorRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\(.*\))?$`)

func isToolDesignatorPattern(pattern string) bool {
	return toolDesignatorRe.MatchString(strings.TrimSpace(pattern))
}

func validateLegacyToolInputs(spec Spec) (ToolLifecycleChannel, string) {
	for _, named := range []struct {
		channel ToolLifecycleChannel
		values  []string
	}{
		{ToolChannelAllowedTools, spec.AllowedTools},
		{ToolChannelDisallowedTools, spec.DisallowedTools},
		{ToolChannelMCPToolNames, spec.MCPToolNames},
	} {
		for _, value := range named.values {
			if strings.TrimSpace(value) == "" {
				return named.channel, "tool policy entries must not be blank"
			}
		}
	}
	if spec.PermissionConfig != nil {
		patterns := append(append([]string(nil), spec.PermissionConfig.AllowPatterns...), spec.PermissionConfig.DisallowPatterns...)
		for _, pattern := range patterns {
			if strings.TrimSpace(pattern) == "" {
				return ToolChannelPermissionConfig, "permission patterns must not be blank"
			}
			// Tool designators ("Read", "Bash(git *)") are a first-class
			// pattern grammar here, not just regexes: the codex approval
			// bridge's compilePatterns consumes designators natively
			// (file-change designators flip its file gate, Bash(...)
			// designators become command regexes), and the runner's
			// AllowedTools→PermissionConfig bridge forwards card
			// designators verbatim. Requiring regexp validity for them
			// fail-closed every headless codex spawn whose card allowed
			// e.g. "Bash(*)" ("*" after "(" is not a valid regex).
			if isToolDesignatorPattern(pattern) {
				continue
			}
			if _, err := regexp.Compile(pattern); err != nil {
				return ToolChannelPermissionConfig, "permission patterns must be valid regular expressions or tool designators"
			}
		}
		switch strings.ToLower(strings.TrimSpace(spec.PermissionConfig.DefaultDecision)) {
		case "", "allow", "deny", "prompt", "ask":
		default:
			return ToolChannelPermissionConfig, "permission default decision must be allow, deny, or prompt"
		}
	}

	seenServers := map[string]bool{}
	for _, server := range spec.MCPServers {
		name := strings.TrimSpace(server.Name)
		if name == "" {
			return ToolChannelMCPServer, "MCP server names must not be blank"
		}
		if seenServers[name] {
			return ToolChannelMCPServer, "MCP server names must be unique"
		}
		seenServers[name] = true
		switch strings.ToLower(strings.TrimSpace(server.Type)) {
		case "", "stdio":
			if strings.TrimSpace(server.Command) == "" {
				return ToolChannelMCPServer, "stdio MCP servers require a command"
			}
		case "http":
			u, err := url.Parse(server.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return ToolChannelMCPServer, "HTTP MCP servers require an absolute http or https URL"
			}
			for header := range server.Headers {
				if strings.TrimSpace(header) == "" {
					return ToolChannelMCPServer, "HTTP MCP header names must not be blank"
				}
			}
		default:
			return ToolChannelMCPServer, "MCP server type must be stdio or http"
		}
	}

	// AdditionalExtensions carries its own structural validator
	// (ValidateExtensionDeliveries: id/digest/kind shape plus unique ids)
	// because ExtensionDelivery is the exact harness adapter's materialization
	// input, not a bag of strings — reuse it here rather than re-deriving the
	// same rules, so a malformed batch denies at THIS shared gate, before any
	// exact adapter's own materialization ever runs.
	if err := ValidateExtensionDeliveries(spec.AdditionalExtensions); err != nil {
		return ToolChannelToolPlugin, err.Error()
	}
	return "", ""
}

// toolSurfaceRequired reads Spec.ToolSurfaceRequired with the documented
// default: nil (the wire flag absent — an older or non-platform caller) and
// explicit true both mean "required, unchanged behavior"; only explicit false
// marks the allowed/disallowed-tools entries optional. This is the ONLY read
// site for the flag — legacyToolRequirements is the sole producer of the
// "allowed-tools"/"disallowed-tools" toolRequirement entries the flag governs.
func toolSurfaceRequired(spec Spec) bool {
	if spec.ToolSurfaceRequired == nil {
		return true
	}
	return *spec.ToolSurfaceRequired
}

func legacyToolRequirements(spec Spec, profile ToolLifecycleProfile) []toolRequirement {
	var out []toolRequirement
	surfaceRequired := toolSurfaceRequired(spec)
	if len(spec.AllowedTools) > 0 {
		out = append(out, toolRequirement{id: "allowed-tools", channel: ToolChannelAllowedTools, required: surfaceRequired, delivery: profile.NativeToolPolicyDelivery, digest: digestToolInput(spec.AllowedTools)})
	}
	if len(spec.DisallowedTools) > 0 {
		out = append(out, toolRequirement{id: "disallowed-tools", channel: ToolChannelDisallowedTools, required: surfaceRequired, delivery: profile.NativeToolPolicyDelivery, digest: digestToolInput(spec.DisallowedTools)})
	}
	if spec.PermissionConfig != nil {
		out = append(out, toolRequirement{id: "permission-config", channel: ToolChannelPermissionConfig, required: true, delivery: profile.PermissionConfigDelivery, digest: digestToolInput(spec.PermissionConfig)})
	}
	if len(spec.MCPServers) > 0 {
		out = append(out, toolRequirement{id: "mcp-servers", channel: ToolChannelMCPServer, required: true, delivery: profile.MCPDelivery, digest: digestToolInput(spec.MCPServers)})
	}
	if len(spec.MCPToolNames) > 0 {
		// MCP tool names are a NARROWING hint over the tools of the mounted
		// servers — load-bearing only when the harness cannot deliver the
		// mount boundary itself. When the profile delivers mcp-servers (the
		// codex shape: it mounts exactly the configured servers but
		// auto-discovers their tools, so a name filter is undeliverable),
		// an unapplicable name policy is bounded by the mounts we control:
		// record a truthful denied entry on the receipt and proceed. When
		// the profile cannot deliver mounts either (external-attach
		// harnesses like opencode, where the platform controls nothing on
		// the attached server), an unapplicable name policy means zero MCP
		// control and MUST stay a fatal denial.
		out = append(out, toolRequirement{id: "mcp-tool-names", channel: ToolChannelMCPToolNames, required: profile.MCPDelivery == ToolDeliveryUnsupported, delivery: profile.MCPToolPolicyDelivery, digest: digestToolInput(spec.MCPToolNames)})
	}
	if len(spec.AdditionalExtensions) > 0 {
		// AdditionalExtensions (ADR-2026-08-12 D1) is the seam a caller uses to
		// deliver extra tool-registering extensions to a harness with a
		// host-side extension API. It predates this compiler and was
		// historically applied by the exact harness adapter with no plan/
		// receipt entry at all — silently inert everywhere the seam is not
		// implemented, silently effective on pi with no truthful record either
		// way. Projecting it as a tool_plugin entry closes both gaps the same
		// way every other legacy field above does: a harness whose profile
		// declares ToolPluginDelivery admits and receipts it; one whose
		// profile does not answers per the batch's declared posture. The
		// entry's required flag derives from the deliveries themselves
		// (ExtensionDelivery.Required): a batch carrying ANY load-bearing
		// delivery is required and denies closed where the channel is
		// undeliverable — D1.2's fail-closed rule ("a delivery whose
		// capability was granted is required, and fails closed") applied at
		// the plan layer, not just inside pi's own materializer — while an
		// all-advisory batch (every Required false) projects a non-required
		// entry that takes the standard optional-undeliverable lane in the
		// requirement loop: recorded on the receipt (Outcome: denied,
		// Required: false), dropped from the adapted Spec
		// (dropDeniedAdvisoryExtensions), and the spawn proceeds
		// degraded-but-honest without it.
		out = append(out, toolRequirement{id: additionalExtensionsEntryID, channel: ToolChannelToolPlugin, required: anyExtensionDeliveryRequired(spec.AdditionalExtensions), delivery: profile.ToolPluginDelivery, digest: digestToolInput(additionalExtensionDigestInput(spec.AdditionalExtensions))})
	}
	return out
}

// MCPServerCapabilityEntryPrefix identifies an opt-in, per-server MCP
// capability receipt entry. Aggregate mcp-servers evidence remains the
// compatibility surface for callers that do not request this prefix.
const MCPServerCapabilityEntryPrefix = "mcp-server:"

// MCPServerCapabilityEntryID returns the canonical receipt id for one exact
// MCP server name. It deliberately does not trim or otherwise normalize name:
// capability surface ids and configured server names must agree byte-for-byte.
func MCPServerCapabilityEntryID(name string) (string, error) {
	id := MCPServerCapabilityEntryPrefix + name
	if name == "" || !realizationRef.MatchString(id) {
		return "", fmt.Errorf("MCP server capability entry name is malformed")
	}
	return id, nil
}

// MCPServerCapabilityInputDigest returns the canonical lifecycle input digest
// for one normalized MCP server config. Recipes use this helper rather than a
// second digest domain so receipt matching is defined by the compiler.
func MCPServerCapabilityInputDigest(server MCPServerConfig) string {
	return digestToolInput(server)
}

// namedMCPServerRequirements derives supplemental receipt entries from
// validated capability realizations. It never selects authority from callers:
// the exact server name is anchored by the bound recipe and looked up in the
// already-validated, normalized Spec.
func namedMCPServerRequirements(spec Spec, profile ToolLifecycleProfile, bindings []CapabilityRealizationBinding) ([]toolRequirement, string) {
	byID := map[string]toolRequirement{}
	for _, binding := range bindings {
		for _, entry := range binding.Entries {
			if entry.Channel != ToolChannelMCPServer || !strings.HasPrefix(entry.EntryID, MCPServerCapabilityEntryPrefix) {
				continue
			}
			name := strings.TrimPrefix(entry.EntryID, MCPServerCapabilityEntryPrefix)
			canonicalID, err := MCPServerCapabilityEntryID(name)
			if err != nil || canonicalID != entry.EntryID {
				return nil, "named MCP capability entry id is malformed"
			}
			anchors := 0
			for _, ref := range entry.SurfaceRefs {
				if ref.Kind == CapabilitySurfaceMCPServer {
					anchors++
					if ref.ID != name {
						return nil, "named MCP capability server anchor does not match its entry id"
					}
				}
			}
			if anchors != 1 {
				return nil, "named MCP capability entry requires exactly one matching server anchor"
			}
			var selected MCPServerConfig
			matches := 0
			for _, server := range spec.MCPServers {
				if server.Name == name {
					selected = server
					matches++
				}
			}
			if matches != 1 {
				return nil, "named MCP capability server must match exactly one configured server"
			}
			requirement := toolRequirement{id: entry.EntryID, channel: ToolChannelMCPServer, required: true, delivery: profile.MCPDelivery, digest: MCPServerCapabilityInputDigest(selected), fallbackDenied: true}
			if existing, ok := byID[requirement.id]; ok {
				if existing.channel != requirement.channel || existing.required != requirement.required || existing.delivery != requirement.delivery || existing.digest != requirement.digest {
					return nil, "named MCP capability entries conflict"
				}
				continue
			}
			byID[requirement.id] = requirement
		}
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]toolRequirement, 0, len(ids))
	for _, id := range ids {
		out = append(out, byID[id])
	}
	return out, ""
}

// validateNamedMCPRequirementCollisions closes the opt-in named entry space
// against every receipt id the compiler will emit. It is intentionally called
// only for named recipes so legacy aggregate-only receipts retain their exact
// historical behavior.
func validateNamedMCPRequirementCollisions(requirements []toolRequirement) string {
	seen := map[string]bool{}
	for _, requirement := range requirements {
		if seen[requirement.id] {
			return "named MCP capability entry collides with another produced receipt entry"
		}
		seen[requirement.id] = true
	}
	return ""
}

// AdditionalExtensionCapabilityEntryPrefix identifies an opt-in, per-delivery
// receipt entry on the existing tool_plugin channel.
const AdditionalExtensionCapabilityEntryPrefix = "additional-extension:"

// AdditionalExtensionCapabilityEntryID encodes exact UTF-8 delivery identity
// without trimming or aliasing. The 176-byte ceiling keeps the full entry under
// the existing 256-character realization reference bound.
func AdditionalExtensionCapabilityEntryID(deliveryID string) (string, error) {
	raw := []byte(deliveryID)
	if len(raw) == 0 || len(raw) > 176 || !utf8.Valid(raw) {
		return "", fmt.Errorf("additional extension delivery id is malformed")
	}
	id := AdditionalExtensionCapabilityEntryPrefix + base64.RawURLEncoding.EncodeToString(raw)
	if !realizationRef.MatchString(id) {
		return "", fmt.Errorf("additional extension capability entry id is malformed")
	}
	return id, nil
}

func additionalExtensionDeliveryID(entryID string) (string, error) {
	if !strings.HasPrefix(entryID, AdditionalExtensionCapabilityEntryPrefix) {
		return "", fmt.Errorf("additional extension capability entry id is malformed")
	}
	encoded := strings.TrimPrefix(entryID, AdditionalExtensionCapabilityEntryPrefix)
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(raw) == 0 || len(raw) > 176 || !utf8.Valid(raw) {
		return "", fmt.Errorf("additional extension capability entry id is malformed")
	}
	deliveryID := string(raw)
	canonical, err := AdditionalExtensionCapabilityEntryID(deliveryID)
	if err != nil || canonical != entryID {
		return "", fmt.Errorf("additional extension capability entry id is not canonical")
	}
	return deliveryID, nil
}

func requestsNamedAdditionalExtensionEvidence(binding CapabilityRealizationBinding) bool {
	for _, entry := range binding.Entries {
		if entry.Channel == ToolChannelToolPlugin && strings.HasPrefix(entry.EntryID, AdditionalExtensionCapabilityEntryPrefix) {
			return true
		}
	}
	return false
}

// namedAdditionalExtensionRequirements derives supplemental entries only when
// both the exact selected profile opts in and a canonical bound recipe requests
// them. A realization binding alone cannot activate old profiles.
func namedAdditionalExtensionRequirements(spec Spec, profile ToolLifecycleProfile, bindings []CapabilityRealizationBinding) ([]toolRequirement, string) {
	requested := false
	for _, binding := range bindings {
		if requestsNamedAdditionalExtensionEvidence(binding) {
			requested = true
			break
		}
	}
	if !requested {
		return nil, ""
	}
	if !profile.NamedExtensionEntries {
		return nil, "selected tool lifecycle profile does not opt in to named additional-extension entries"
	}
	byDeliveryID := make(map[string]ExtensionDelivery, len(spec.AdditionalExtensions))
	for _, delivery := range spec.AdditionalExtensions {
		if _, duplicate := byDeliveryID[delivery.ID]; duplicate {
			return nil, "named additional-extension delivery ids must be unique"
		}
		byDeliveryID[delivery.ID] = delivery
	}
	byID := map[string]toolRequirement{}
	for _, binding := range bindings {
		if !requestsNamedAdditionalExtensionEvidence(binding) {
			continue
		}
		if binding.AdapterVersion != profile.ID || binding.Mode != profile.Mode {
			return nil, "named additional-extension binding does not match selected profile and mode"
		}
		if err := validateCapabilityRealizationBinding(binding); err != nil {
			return nil, "named additional-extension capability realizations require canonical bindings"
		}
		for _, entry := range binding.Entries {
			if entry.Channel != ToolChannelToolPlugin || !strings.HasPrefix(entry.EntryID, AdditionalExtensionCapabilityEntryPrefix) {
				continue
			}
			deliveryID, err := additionalExtensionDeliveryID(entry.EntryID)
			if err != nil {
				return nil, err.Error()
			}
			delivery, ok := byDeliveryID[deliveryID]
			if !ok {
				return nil, "named additional-extension entry has no exact delivery"
			}
			digest := CapabilityExtensionInputDigest([]ExtensionDelivery{delivery})
			if entry.Required != delivery.Required || entry.InputDigest != digest {
				return nil, "named additional-extension entry does not match its exact delivery"
			}
			requirement := toolRequirement{id: entry.EntryID, channel: ToolChannelToolPlugin, required: delivery.Required, delivery: profile.ToolPluginDelivery, digest: digest, fallbackDenied: true}
			if binding.ContractVersion == CapabilityRealizationContractVersionV2 && binding.ParameterContract != nil && binding.ParameterContract.RuntimeObservation == "before_first_turn" {
				requirement.pendingOutcome = ToolOutcomePendingRuntime
			}
			if existing, found := byID[requirement.id]; found {
				if existing.channel != requirement.channel || existing.required != requirement.required || existing.delivery != requirement.delivery || existing.digest != requirement.digest || existing.pendingOutcome != requirement.pendingOutcome {
					return nil, "named additional-extension entries conflict"
				}
				continue
			}
			byID[requirement.id] = requirement
		}
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]toolRequirement, 0, len(ids))
	for _, id := range ids {
		out = append(out, byID[id])
	}
	return out, ""
}

// additionalExtensionsEntryID is the plan/receipt entry id under which a
// populated Spec.AdditionalExtensions batch is projected onto the tool_plugin
// channel. Shared between the compiler (legacyToolRequirements) and the
// receipt-keyed drop (dropDeniedAdvisoryExtensions) so the two can never
// disagree about which entry they describe.
const additionalExtensionsEntryID = "additional-extensions"

// anyExtensionDeliveryRequired reports whether any delivery in the batch is
// load-bearing (ExtensionDelivery.Required). One required delivery makes the
// whole additional-extensions entry required: the plan projects the batch as
// a single tool_plugin entry, and a profile that cannot deliver the channel
// cannot deliver any subset of the batch either.
func anyExtensionDeliveryRequired(deliveries []ExtensionDelivery) bool {
	for _, delivery := range deliveries {
		if delivery.Required {
			return true
		}
	}
	return false
}

// dropDeniedAdvisoryExtensions clears Spec.AdditionalExtensions when the
// compiled entries record the batch's entry as denied-but-optional — the
// optional-undeliverable outcome the requirement loop emits for an
// all-advisory batch on a profile whose tool_plugin channel is Unsupported.
// The receipt stays the truthful record of what was requested and refused
// (its entry and InputDigest are untouched); the SPEC drop is what keeps that
// record consistent downstream: the exact harness adapter materializes
// spec.AdditionalExtensions without re-consulting the plan (pi's interactive
// lane does so unconditionally), so a delivery the plan refused must never
// still be riding the Spec the compiler returns. Keyed on the receipt entries
// rather than re-derived from the profile so ApplyPreparedHarness reproduces
// the exact same drop from the host-persisted receipt.
func dropDeniedAdvisoryExtensions(spec Spec, entries []ToolLifecycleEntry) Spec {
	for _, entry := range entries {
		if entry.ID == additionalExtensionsEntryID && entry.Channel == ToolChannelToolPlugin && !entry.Required && entry.Outcome == ToolOutcomeDenied {
			spec.AdditionalExtensions = nil
			return spec
		}
	}
	return spec
}

// additionalExtensionDigestInput reduces spec.AdditionalExtensions to
// source digests and delegation declarations before hashing for the receipt's input digest.
// Each delivery's own Digest already commits to its exact on-disk bytes
// (ExtensionDelivery.Digest, verified after materialization by the exact
// harness adapter), so the plan/receipt layer never needs — and must not
// carry — Source itself; per D8 item 6 secret-bearing or bulk content stays
// out of plan/receipt evidence.
func additionalExtensionDigestInput(deliveries []ExtensionDelivery) any {
	type extensionDigestEntry struct {
		ID              string                `json:"id"`
		Kind            ExtensionDeliveryKind `json:"kind"`
		Digest          string                `json:"digest"`
		DelegationTools []string              `json:"delegationTools,omitempty"`
	}
	out := make([]extensionDigestEntry, len(deliveries))
	for i, d := range deliveries {
		out[i] = extensionDigestEntry{ID: d.ID, Kind: d.Kind, Digest: d.Digest, DelegationTools: d.DelegationTools}
	}
	return out
}

// CapabilityExtensionInputDigest returns the canonical lifecycle input digest
// for an exact extension batch so a downstream fixture can bind the artifact.
func CapabilityExtensionInputDigest(deliveries []ExtensionDelivery) string {
	return digestToolInput(additionalExtensionDigestInput(deliveries))
}

func validateToolLifecycleProfile(profile ToolLifecycleProfile) string {
	if profile.ID == "" || profile.Mode == "" || profile.EvidenceTier == "" {
		return "profile requires id, mode, and evidence tier"
	}
	values := []ToolDeliveryKind{profile.ToolPluginDelivery, profile.MCPDelivery, profile.NativeToolPolicyDelivery, profile.PermissionConfigDelivery, profile.MCPToolPolicyDelivery, profile.ToolHookDelivery, profile.LifecycleDelivery, profile.ReplayDelivery, profile.CleanupDelivery}
	for _, value := range values {
		if !isKnownToolDelivery(value) {
			return "profile contains an unknown delivery declaration"
		}
	}
	seenFallbackDeliveries := map[ToolDeliveryKind]bool{}
	for _, value := range profile.FallbackDeliveries {
		if !isKnownToolDelivery(value) || value == ToolDeliveryUnsupported || seenFallbackDeliveries[value] {
			return "profile contains an unknown, unsupported, or duplicate fallback delivery"
		}
		seenFallbackDeliveries[value] = true
	}
	if fidelityRank(profile.LifecycleFidelity) < 0 || fidelityRank(profile.ReplayFidelity) < 0 {
		return "profile contains an unknown evidence fidelity"
	}
	if profile.LifecycleDelivery != ToolDeliveryUnsupported && len(profile.LifecycleEvents) == 0 {
		return "supported lifecycle delivery requires exact event declarations"
	}
	if profile.ReplayDelivery != ToolDeliveryUnsupported && len(profile.ReplayEvents) == 0 {
		return "supported replay delivery requires exact event declarations"
	}
	if !validEventSet(profile.LifecycleEvents) || !validEventSet(profile.ReplayEvents) {
		return "profile contains an unknown or duplicate lifecycle event"
	}
	return ""
}

func validEventSet(events []EventKind) bool {
	seen := map[EventKind]bool{}
	for _, event := range events {
		if seen[event] || !isKnownEvent(event) {
			return false
		}
		seen[event] = true
	}
	return true
}

func isKnownEvent(event EventKind) bool {
	switch event {
	case EventInit, EventSystem, EventAssistantText, EventLlmCall, EventToolUse, EventToolResult, EventToolProgress, EventUsage, EventSubagent, EventResult, EventError:
		return true
	default:
		return isV2Kind(event)
	}
}

func validateToolLifecyclePlan(plan ToolLifecyclePlan) string {
	if (plan.AdmissionReceiptID == "") != (plan.OperationalPayloadDigest == "") {
		return "admission receipt id and operational payload digest must be present together"
	}
	if plan.AdmissionReceiptID != "" && !contractReferencePattern.MatchString(plan.AdmissionReceiptID) {
		return "admission receipt id is malformed"
	}
	if plan.ClaimReceiptID != "" && plan.AdmissionReceiptID == "" {
		return "claim receipt id requires an admission receipt id"
	}
	if plan.ClaimReceiptID != "" && !contractReferencePattern.MatchString(plan.ClaimReceiptID) {
		return "claim receipt id is malformed"
	}
	if plan.OperationalPayloadDigest != "" && !sha256DigestPattern.MatchString(plan.OperationalPayloadDigest) {
		return "operational payload digest must be a lowercase SHA-256 digest"
	}
	if plan.CleanupParametersDigest != "" && !sha256DigestPattern.MatchString(plan.CleanupParametersDigest) {
		return "cleanup parameters digest must be a lowercase SHA-256 digest"
	}
	seen := map[string]bool{}
	for _, hook := range plan.ToolHooks {
		if hook.ID == "" || hook.Kind == "" || seen[hook.ID] {
			return "tool hooks require unique non-empty ids and kinds"
		}
		seen[hook.ID] = true
	}
	for _, lifecycle := range plan.Lifecycle {
		if lifecycle.ID == "" || !isKnownEvent(lifecycle.Event) || seen[lifecycle.ID] || fidelityRank(lifecycle.MinimumFidelity) < 0 || !validParametersDigest(lifecycle.ParametersDigest) {
			return "lifecycle requirements require unique ids, events, and known fidelity"
		}
		seen[lifecycle.ID] = true
	}
	if replay := plan.Replay; replay != nil {
		if replay.ID == "" || !isKnownEvent(replay.Event) || seen[replay.ID] || fidelityRank(replay.MinimumFidelity) < 0 || !validParametersDigest(replay.ParametersDigest) {
			return "replay requires a unique id and known fidelity"
		}
	}
	for _, fallback := range plan.AuthorizedFallbacks {
		if fallback.ID == "" || !isKnownToolLifecycleChannel(fallback.Channel) || !isKnownToolDelivery(fallback.To) || fallback.To == ToolDeliveryUnsupported {
			return "fallbacks require id, a known channel, and a known non-unsupported delivery"
		}
	}
	seenCapabilities := map[string]bool{}
	for _, binding := range plan.CapabilityRealizations {
		if (binding.ContractVersion != CapabilityRealizationContractVersionV1 && binding.ContractVersion != CapabilityRealizationContractVersionV2) || !realizationRef.MatchString(binding.CapabilityID) || seenCapabilities[binding.CapabilityID] {
			return "capability realizations require unique canonical bindings"
		}
		// Named MCP evidence derives an entry from the binding before ordinary
		// realization resolution, so it needs the full immutable binding now.
		// Aggregate-only bindings retain their established late validation and
		// application-failed receipt semantics for compatibility.
		if (requestsNamedMCPServerEvidence(binding) || requestsNamedAdditionalExtensionEvidence(binding)) && validateCapabilityRealizationBinding(binding) != nil {
			return "named capability realizations require canonical bindings"
		}
		if binding.ContractVersion == CapabilityRealizationContractVersionV2 && (binding.ParameterBinding == nil || plan.OperationalPayloadDigest == "" || binding.ParameterBinding.OperationalPayloadDigest != plan.OperationalPayloadDigest) {
			return "parameterized capability realization must match the plan operational payload"
		}
		seenCapabilities[binding.CapabilityID] = true
	}
	return ""
}

func requestsNamedMCPServerEvidence(binding CapabilityRealizationBinding) bool {
	for _, entry := range binding.Entries {
		if entry.Channel == ToolChannelMCPServer && strings.HasPrefix(entry.EntryID, MCPServerCapabilityEntryPrefix) {
			return true
		}
	}
	return false
}

func isKnownToolLifecycleChannel(channel ToolLifecycleChannel) bool {
	switch channel {
	case ToolChannelToolPlugin, ToolChannelMCPServer, ToolChannelAllowedTools,
		ToolChannelDisallowedTools, ToolChannelPermissionConfig, ToolChannelMCPToolNames,
		ToolChannelToolHook, ToolChannelLifecycle, ToolChannelReplay, ToolChannelCleanup:
		return true
	default:
		return false
	}
}

func isKnownToolDelivery(delivery ToolDeliveryKind) bool {
	switch delivery {
	case ToolDeliveryUnsupported, ToolDeliveryStubOracle, ToolDeliveryClaudeCLIAllowDeny,
		ToolDeliveryClaudeMCPConfig, ToolDeliveryCodexApprovalBridge, ToolDeliveryCodexAppServerMCP,
		ToolDeliveryCodexCLIMCPConfig,
		ToolDeliveryGeminiNativeBoundary, ToolDeliveryGeminiMCPBridge,
		ToolDeliveryOpenCodePermissionMap, ToolDeliveryOpenCodeProjectMCP, ToolDeliveryMuseApprovalBridge,
		ToolDeliveryMuseSessionMCP, ToolDeliveryACPPermissionAnswers, ToolDeliveryACPSessionMCP,
		ToolDeliveryPiInjectedBoundary,
		ToolDeliveryPiAdditionalExtension, ToolDeliveryPiInteractiveLocalToolPolicy,
		ToolDeliveryNoToolSurface,
		ToolDeliveryStructuredProviderEvents, ToolDeliveryCoarsePTYEvents, ToolDeliveryStructuredEventReplay,
		ToolDeliveryTerminalCastReplay, ToolDeliveryHandleCleanup:
		return true
	default:
		return false
	}
}

func authorizedToolFallback(plan ToolLifecyclePlan, profile ToolLifecycleProfile, channel ToolLifecycleChannel) (ToolLifecycleFallback, bool) {
	declared := append([]ToolDeliveryKind(nil), profile.FallbackDeliveries...)
	sort.Slice(declared, func(i, j int) bool { return declared[i] < declared[j] })
	for _, fallback := range plan.AuthorizedFallbacks {
		if fallback.Channel != channel {
			continue
		}
		i := sort.Search(len(declared), func(i int) bool { return declared[i] >= fallback.To })
		if i < len(declared) && declared[i] == fallback.To {
			return fallback, true
		}
	}
	return ToolLifecycleFallback{}, false
}

func fidelityRank(fidelity EvidenceFidelity) int {
	switch fidelity {
	case EvidenceUnsupported:
		return 0
	case EvidenceCoarse:
		return 1
	case EvidenceStructured:
		return 2
	default:
		return -1
	}
}

func digestToolInput(value any) string {
	body, err := json.Marshal(value)
	if err != nil {
		body = []byte(fmt.Sprintf("%T", value))
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

var (
	contractReferencePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@+-]*(?:[:/][A-Za-z0-9._@+-]+)*$`)
	sha256DigestPattern      = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func validParametersDigest(digest string) bool {
	return digest == "" || sha256DigestPattern.MatchString(digest)
}

func requirementInputDigest(parametersDigest string, value any) string {
	if parametersDigest != "" {
		return parametersDigest
	}
	return digestToolInput(value)
}
