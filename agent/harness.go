package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// This file declares Family A — the harness (loop-driver) family — for the
// two-axis provider model (Phase 1). It is purely additive: HarnessProvider
// is a SUPERSET interface that embeds the existing Provider and adds one
// method, Manifest(). Every existing provider keeps satisfying Provider; it
// becomes a HarnessProvider only once a Manifest() method is added (an
// additive method, not a replacement — Capabilities() stays).
//
// See 02-two-axis-architecture.md §2.2.

// HarnessName — the loop-driver identity (distinct from the within-family
// ProviderName wire enum, which P1 keeps for back-compat aliasing).
type HarnessName string

// HarnessName constants name each loop-driver identity.
const (
	HarnessClaudeCode   HarnessName = "claude-code"
	HarnessCodex        HarnessName = "codex"
	HarnessOpenCode     HarnessName = "opencode"
	HarnessGeminiDirect HarnessName = "gemini-direct" // in-box Gemini generateContent loop
	HarnessOllama       HarnessName = "ollama"        // in-box Ollama /api/chat loop
	// HarnessRaw is the deprecated pre-split wire token for the two in-box
	// net/http loops. It is accepted only by the runner's explicit compatibility
	// adapter when Provider disambiguates gemini versus ollama; no manifest or
	// execution cell may use it as a canonical identity.
	//
	// Deprecated: use HarnessGeminiDirect or HarnessOllama.
	HarnessRaw  HarnessName = "raw"
	HarnessStub HarnessName = "stub"
	// HarnessPi is the pi harness (provider/harness/pi): a `pi --mode rpc`
	// JSONL-over-stdio subprocess, one child per session. pi ships no
	// permission system, so the trust boundary (built-in-tool overrides +
	// Go-side adjudication + handshake-verified policy extension) is entirely
	// donmai-owned — see provider/harness/pi/doc.go §5. R2/DEC-3; cells start
	// experimental/untested until the donmai-smokes gate passes.
	HarnessPi HarnessName = "pi"
	// HarnessMuse is the muse harness (provider/harness/muse): a
	// `muse serve` MSP session host over stdio JSONL, one child per
	// session.
	HarnessMuse HarnessName = "muse"
	// HarnessShell is the bare interactive-only PTY spawn mode
	// (provider/harness/shell): it drives no model endpoint at all, so it
	// anchors no matrix cell (matrix/cells.go) — it exists purely as an
	// interactive spawn-mode row alongside claude/codex. W4.
	HarnessShell HarnessName = "shell"
	// HarnessAntigravity drives the user's installed `agy` program over the
	// Agent Client Protocol (provider/harness/antigravity), one `agy acp`
	// child per session. It launches the program only as installed and never
	// handles its sign-in.
	HarnessAntigravity HarnessName = "antigravity"
)

// HarnessCaps = today's flat agent-loop capabilities + the DRIVE surface.
// The agent-loop bools are a SUBSET projection of the existing Capabilities
// struct; the generator/manifest authors map Capabilities → HarnessCaps so
// the matrix is grounded in the live declaration (no second source of truth).
type HarnessCaps struct {
	// agent-loop (carried forward from Capabilities)
	SupportsMessageInjection bool `json:"inject"`
	SupportsSessionResume    bool `json:"resume"`
	SupportsToolPlugins      bool `json:"tools"`
	AcceptsMcpServerSpec     bool `json:"mcp"`
	AcceptsAllowedToolsList  bool `json:"allowedToolsList"`
	EmitsSubagentEvents      bool `json:"subagents"`
	// SetsParentToolUseID reports whether the adapter populates the
	// normalized ParentToolUseID field (agent.ToolUseEvent,
	// ToolResultEvent, AssistantTextEvent) from the provider-native
	// parent delegation id. Adapters that cannot know it leave the field
	// empty and declare false here — never guess. Manifest-only: it names
	// an event-mapping property, not an agent-loop capability, so it has
	// no Capabilities() projection.
	SetsParentToolUseID     bool   `json:"parentToolUseId"`
	SupportsReasoningEffort bool   `json:"reasoningEffort"`
	SupportsOneShot         bool   `json:"oneShot"`        // can satisfy a future SpawnComplete projection
	NativeJSONMode          bool   `json:"nativeJsonMode"` // strict structured-out vs spawn-collect-validate
	ToolPermissionFormat    string `json:"toolPermissionFormat"`
	StreamingTransport      string `json:"streamingTransport"` // "sse"|"ndjson"|"websocket"|"none"

	// SupportsServiceSpeed declares that the harness applies a requested
	// Spec.Speed (fast | ultrafast) to the provider's serving tier, through
	// Spec.SpeedParam or its own default mapping. Standard or empty speed
	// needs no support.
	SupportsServiceSpeed bool `json:"serviceSpeed"`

	// SupportsInterrupt declares that the harness can cooperatively interrupt
	// an active turn at a safe point (Handle implementing Interruptible).
	SupportsInterrupt bool `json:"interrupt,omitempty"`

	// SupportsTranscriptRead declares that the harness's PTY adapter can read
	// and normalize the harness's own transcript at stop to complete the
	// session record and compute completeness (Handle implementing
	// TranscriptReader).
	SupportsTranscriptRead bool `json:"transcriptRead,omitempty"`

	// SupportsInteractivePTY declares an ADDITIONAL spawn mode (W4,
	// interactive-attach-v1): this harness can be spawned under a PTY
	// (agent.Spec.Interactive != nil; see agent/interactive.go) running its
	// own interactive UI instead of its headless loop. It is orthogonal to
	// the agent-loop bools above and to Transport below — Transport still
	// names how the harness's DEFAULT headless loop runs (e.g. claude stays
	// cli-injection, codex stays subprocess-jsonrpc); TransportPTY is used
	// only by a harness whose ONLY transport is PTY (e.g. the shell
	// harness). The set of interactive-capable harnesses is always read
	// from this field on the live manifest registry — never hardcoded as a
	// closed {claude, codex, shell} list, so P8's Vertex/Bedrock/Azure/
	// OpenRouter/Fireworks/Groq harnesses join by flipping this flag alone.
	// See HarnessManifest.SupportsInteractivePTY for the registry-check
	// helper.
	SupportsInteractivePTY bool `json:"interactivePty"`

	// MultiRepositoryWorkareaProtocols is the exact workarea protocol set this
	// harness/executor binding has proved. Missing means [] and cannot activate a
	// versioned repository declaration.
	MultiRepositoryWorkareaProtocols []string `json:"multiRepositoryWorkareaProtocols,omitempty"`
	// RepositoryAuthorityEnforcement is the executor-owned filesystem boundary.
	// Missing is exactly none. A harness may declare isolated-read-only-v1 only
	// after real write/rename/remove/chmod/remount negative proof.
	RepositoryAuthorityEnforcement string `json:"repositoryAuthorityEnforcement,omitempty"`
	// SupportsReadOnlySelectedCWD means the executor can run from a
	// selected read-only repository without implicitly granting its CWD write.
	SupportsReadOnlySelectedCWD bool `json:"supportsReadOnlySelectedCwd,omitempty"`
	// ContextPackProtocols is the exact negotiated-document protocol set this
	// harness/executor binding has proved. Missing means [] and a pack carrier
	// is refused before any document is visible: advertisement matches only
	// the executor path that actually materializes the contract.
	ContextPackProtocols []string `json:"contextPackProtocols,omitempty"`

	// NoticeDelivery declares the mechanism — if any — by which a message
	// can be delivered INTO an already-running session on this harness.
	// It is a DECLARATION, never an assumption: see the NoticeDelivery type
	// for the whole contract and for why the zero value is not "none".
	NoticeDelivery NoticeDelivery `json:"noticeDelivery"`
	// NoticeDeliveryEvidence records how far the declared NoticeDelivery
	// channel is proven: NoticeDeliveryApproximated when only a stand-in
	// for the harness's program has exercised it, and
	// NoticeDeliveryAdaptationVerified once the real program has. Empty
	// claims neither.
	NoticeDeliveryEvidence NoticeDeliveryEvidence `json:"noticeDeliveryEvidence,omitempty"`

	// ContextUsageSource names the harness-native source a context notice
	// was read from (statusline sidecar, rollout token_count, RPC usage).
	// Empty means the harness reports no native context signal. It is a
	// DOCUMENTATION axis for the generated capability matrix: the runner
	// reads each harness's native files directly, so this declares where
	// the signal lives, not a behavior the runner switches on.
	ContextUsageSource string `json:"contextUsageSource,omitempty"`

	// the DRIVE surface (the axis link)
	Drives      []WireProtocol `json:"drives"`
	DrivesHosts []ServingHost  `json:"drivesHosts"`
	Transport   TransportKind  `json:"transport"`
}

// HarnessManifest — pre-load, readable WITHOUT constructing the provider
// (closes 002 §manifest-separation). ContractABI = "harness/v2".
type HarnessManifest struct {
	Name           HarnessName             `json:"name"`
	HumanLabel     string                  `json:"humanLabel"`
	Family         Family                  `json:"family"`      // FamilyHarness
	ContractABI    string                  `json:"contractAbi"` // "harness/v2"
	Caps           HarnessCaps             `json:"capabilities"`
	PromptDelivery []PromptDeliveryProfile `json:"promptDelivery"`
	ToolLifecycle  []ToolLifecycleProfile  `json:"toolLifecycle"`
	// ExecutionSecurity declares, per dimension and session mode, the
	// execution-security levels above index 0 this exact harness/version
	// renders natively and the layer that enforces each. How the tool deny
	// entries travel is derived from the ToolLifecycle profiles, not declared
	// here. The zero value renders index 0 only.
	ExecutionSecurity ExecutionSecurityRendering `json:"executionSecurity,omitzero"`
	// Skills declares how this harness receives skills natively and how far
	// it can govern repository skills (skill_delivery.go). The zero value is
	// a prompt-only harness that cannot suppress repository skills.
	Skills SkillDeliveryProfile `json:"skills,omitzero"`
	// Stability is the provider stability tier this harness declares
	// (StabilityStable, StabilityBeta, StabilityUnstable). Empty reads as
	// stable. A harness whose support cells are not yet proven by a smoke
	// lane declares the tier the evidence supports, not the default.
	Stability string `json:"stability,omitempty"`
	// InheritsProcessEnv declares that the adapter starts its program with
	// the environment of the process it runs in and layers Spec.Env over it
	// itself. The runner then fills Spec.Env with its own session variables
	// only, never with a copy of its process environment, so no home,
	// profile or configuration-location variable reaches the program through
	// Spec.Env. A harness whose program keeps its sign-in under such a
	// location declares it, because setting one would point the program at
	// another sign-in. False keeps the historical contract: Spec.Env carries
	// the runner's whole composed environment.
	InheritsProcessEnv bool `json:"inheritsProcessEnv,omitempty"`
	// ExplicitSelectionOnly declares that the harness is never offered as a
	// default routing candidate: a session reaches it only by naming it (an
	// explicit harness, or a legacy provider or runner that names it). It
	// exists for a harness whose behaviour against the real program has not
	// been proven, so a host that merely has the program installed never
	// sends it sessions nobody asked it to take. Removing the declaration is
	// a deliberate, reviewed change, made once the evidence supports it.
	ExplicitSelectionOnly bool `json:"explicitSelectionOnly,omitempty"`
}

// IsExplicitSelectionOnly reports whether provider declares, through its
// harness manifest, that only a session naming it may select it.
func IsExplicitSelectionOnly(provider Provider) bool {
	harness, ok := provider.(HarnessProvider)
	return ok && harness.Manifest().ExplicitSelectionOnly
}

// SpecAdmissionDenialCode classifies a typed denial of a requested Spec
// capability before the harness creates any provider-side resource.
type SpecAdmissionDenialCode string

// Stable denial codes, shared across harness implementations.
const (
	// SpecDenialCapabilityUnsupported identifies a flat Spec field the exact
	// selected harness cannot honor.
	SpecDenialCapabilityUnsupported SpecAdmissionDenialCode = "capability_unsupported"

	// SpecDenialNoticeDeliveryUnavailable identifies the one denial that is
	// about REACHABILITY rather than about a feature: the Spec says something
	// may need to deliver a message into this session while it runs, and the
	// harness declares no mechanism for that (or has not declared one at all).
	// Refusing here is the point — launching anyway produces an agent nobody
	// can reach, whose messages are dropped by a layer that reports success.
	SpecDenialNoticeDeliveryUnavailable SpecAdmissionDenialCode = "notice_delivery_unavailable"
)

// SpecAdmissionError identifies the exact unsupported field. It deliberately
// carries no field value: model names, endpoint data, and prompt content must
// not leak through an admission error.
type SpecAdmissionError struct {
	Code   SpecAdmissionDenialCode
	Field  string
	Detail string
}

func (e *SpecAdmissionError) Error() string {
	return fmt.Sprintf("spec admission denied (%s, field=%s): %s", e.Code, e.Field, e.Detail)
}

// ValidateSpecCapabilities rejects flat Spec fields whose exact selected
// harness manifest does not support them. Structured prompt and tool fields
// are validated separately by their receipted adapters, where explicit caller
// downgrade policies can be applied and recorded.
func ValidateSpecCapabilities(spec Spec, manifest HarnessManifest) error {
	if policy := spec.RepositoryAuthority; policy != nil {
		protocolSupported := false
		for _, protocol := range manifest.Caps.MultiRepositoryWorkareaProtocols {
			if protocol == policy.Protocol {
				protocolSupported = true
				break
			}
		}
		if !protocolSupported || manifest.Caps.RepositoryAuthorityEnforcement != policy.Enforcement {
			return &SpecAdmissionError{
				Code:   SpecDenialCapabilityUnsupported,
				Field:  "repositoryAuthority",
				Detail: "the exact selected harness does not attest the requested workarea protocol and repository authority enforcement",
			}
		}
		if policy.SelectedPath == "" || policy.SelectedPath != spec.Cwd || policy.WorkareaRoot == "" || len(policy.MutablePaths)+len(policy.ReadOnlyPaths) == 0 {
			return &SpecAdmissionError{
				Code:   SpecDenialCapabilityUnsupported,
				Field:  "repositoryAuthority",
				Detail: "the repository authority policy is incomplete or does not bind the harness CWD",
			}
		}
		rootPath := filepath.Clean(policy.WorkareaRoot)
		if !filepath.IsAbs(rootPath) || !filepath.IsAbs(policy.SelectedPath) {
			return &SpecAdmissionError{Code: SpecDenialCapabilityUnsupported, Field: "repositoryAuthority", Detail: "repository authority paths must be absolute"}
		}
		seenPaths := make(map[string]struct{}, len(policy.MutablePaths)+len(policy.ReadOnlyPaths))
		selectedDeclared := false
		for _, repositoryPath := range append(append([]string(nil), policy.MutablePaths...), policy.ReadOnlyPaths...) {
			clean := filepath.Clean(repositoryPath)
			relative, err := filepath.Rel(rootPath, clean)
			if repositoryPath == "" || !filepath.IsAbs(clean) || err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.Dir(clean) != rootPath {
				return &SpecAdmissionError{Code: SpecDenialCapabilityUnsupported, Field: "repositoryAuthority", Detail: "a declared repository path is not a direct child of the workarea root"}
			}
			pathKey := strings.ToLower(clean)
			if _, duplicate := seenPaths[pathKey]; duplicate {
				return &SpecAdmissionError{Code: SpecDenialCapabilityUnsupported, Field: "repositoryAuthority", Detail: "repository authority paths overlap"}
			}
			seenPaths[pathKey] = struct{}{}
			selectedDeclared = selectedDeclared || clean == filepath.Clean(policy.SelectedPath)
		}
		if !selectedDeclared {
			return &SpecAdmissionError{Code: SpecDenialCapabilityUnsupported, Field: "repositoryAuthority", Detail: "selected CWD is absent from the authority partition"}
		}
		if spec.SandboxLevel != SandboxWorkspaceWrite {
			return &SpecAdmissionError{
				Code:   SpecDenialCapabilityUnsupported,
				Field:  "sandboxLevel",
				Detail: "repository authority requires workspace-write with only declared mutable roots writable",
			}
		}
	}
	if spec.Effort != "" && !manifest.Caps.SupportsReasoningEffort {
		return &SpecAdmissionError{
			Code:   SpecDenialCapabilityUnsupported,
			Field:  "effort",
			Detail: "the exact selected harness does not support reasoning effort",
		}
	}
	if spec.Speed != "" && !spec.Speed.Known() {
		return &SpecAdmissionError{
			Code:   SpecDenialCapabilityUnsupported,
			Field:  "speed",
			Detail: "speed " + strconv.Quote(string(spec.Speed)) + " is not one of standard, fast, ultrafast",
		}
	}
	if spec.Speed.Requested() && !manifest.Caps.SupportsServiceSpeed {
		return &SpecAdmissionError{
			Code:   SpecDenialCapabilityUnsupported,
			Field:  "speed",
			Detail: "the exact selected harness does not support service speed",
		}
	}
	if spec.Interactive != nil && !manifest.Caps.SupportsInteractivePTY {
		return &SpecAdmissionError{
			Code:   SpecDenialCapabilityUnsupported,
			Field:  "interactive",
			Detail: "the exact selected harness does not support interactive PTY sessions",
		}
	}
	if spec.RequiresLiveNotice {
		switch nd := manifest.Caps.NoticeDelivery; {
		case !nd.Declared():
			// Undeclared is denied, not defaulted. A harness that has never
			// answered the question must not inherit a yes OR a no by
			// omission — the whole axis exists because the answer differs
			// per harness and only the manifest author knows it.
			return &SpecAdmissionError{
				Code:   SpecDenialNoticeDeliveryUnavailable,
				Field:  "requiresLiveNotice",
				Detail: "the exact selected harness declares no notice-delivery mechanism",
			}
		case nd == NoticeDeliveryNone:
			return &SpecAdmissionError{
				Code:   SpecDenialNoticeDeliveryUnavailable,
				Field:  "requiresLiveNotice",
				Detail: "the exact selected harness declares notice delivery: none",
			}
		}
	}
	return nil
}

// Base projects the harness manifest onto the family-agnostic ProviderBase
// header so HarnessManifest satisfies BaseManifest — the additive realization
// of "every family manifest extends ProviderManifest<F>" (002 §"The base
// interface"). It does NOT change HarnessManifest's wire layout (the projection
// is computed, not stored): ID is the within-family HarnessName, Family is the
// declared discriminant, Name comes from HumanLabel, Version from the
// ContractABI, APIVersion from the base-contract constant, and Scope defaults
// to global (a bundled OSS harness applies everywhere). Signature is nil today
// — signing is deferred for the two-axis manifests per ADR-2026-06-06.
func (m HarnessManifest) Base() ProviderBase {
	stability := m.Stability
	if stability == "" {
		stability = StabilityStable
	}
	return ProviderBase{
		APIVersion: ProviderAPIVersion,
		Family:     m.Family,
		ID:         string(m.Name),
		Name:       m.HumanLabel,
		Version:    m.ContractABI,
		Scope:      GlobalScope(),
		Stability:  stability,
	}
}

// Compile-time assertion: HarnessManifest satisfies the base contract.
var _ BaseManifest = HarnessManifest{}

// SupportsInteractivePTY reports whether this harness declares the
// interactive PTY spawn-mode capability (W4; HarnessCaps.SupportsInteractivePTY).
// This is the helper a composing layer (e.g. the runner) calls BEFORE
// setting Spec.Interactive, so the set of interactive-capable harnesses is
// always derived from the live manifest — never a hardcoded
// {claude, codex, shell} literal. A harness without the capability that
// nonetheless receives Spec.Interactive != nil ignores it, per the same
// capability-gated-Spec contract every other Spec field follows.
func (m HarnessManifest) SupportsInteractivePTY() bool {
	return m.Caps.SupportsInteractivePTY
}

// Session is the live session interface. P1 ALIASES it to the existing Handle
// so every existing implementor of Handle is already a Session — no rename,
// no churn. (Renaming Handle → Session is a later cosmetic phase, if ever.)
type Session = Handle

// HarnessProvider — Family A. SUPERSET of the existing Provider interface
// (embeds it) + Manifest(). Every existing provider still satisfies Provider;
// it becomes a HarnessProvider only once a Manifest() method is added.
//
// Because Session = Handle (alias) and Spec.Endpoint is additive, the existing
// Provider.Spawn(ctx, Spec) (Handle, error) signature is already the §2.2
// signature — embedding Provider is the zero-churn realization of §2.2.
//
// HOW THE HARNESS FAMILY EXTENDS THE BASE CONTRACT (002 §"The base interface").
// The harness family extends the SDK base contract at the MANIFEST level:
// HarnessManifest.Base() projects the manifest onto ProviderBase, so a harness
// is administrable, scopable, and verifiable through the family-agnostic header
// like any other family. The base LIFECYCLE maps onto the existing surface:
// Provider construction (provider.New, fail-fast probing) ≡ the base
// activate(); Provider.Shutdown ≡ the base deactivate(); the base health() is
// the additive Health verb 002 §v2-enrichment-2 accepts (stub-by-default for
// harnesses with no liveness signal beyond Spawn). Adding the base methods to
// THIS interface would break every existing harness implementor, so the
// extension is realized additively via the manifest projection + the
// BaseProviderFromHarness bridge below, NOT by widening this interface.
type HarnessProvider interface {
	Provider
	Manifest() HarnessManifest
}

// BaseProviderFromHarness adapts a HarnessProvider into a BaseProvider so the
// host can administer a harness through the family-agnostic lifecycle without
// the harness implementing the base methods directly. It maps Provider.Shutdown
// onto the base Deactivate (the documented harness↔base lifecycle mapping
// above), no-ops Activate (construction already probed fail-fast), and reports
// always-ready Health. This is the bridge that proves the harness family
// formally extends BaseProvider while keeping every existing harness unchanged.
func BaseProviderFromHarness(h HarnessProvider) BaseProvider {
	return harnessBase{h: h}
}

type harnessBase struct {
	NoopLifecycle
	h HarnessProvider
}

func (b harnessBase) Base() ProviderBase { return b.h.Manifest().Base() }

func (b harnessBase) Deactivate(ctx context.Context) error { return b.h.Shutdown(ctx) }
