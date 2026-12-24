// Package matrix is the single source of truth for the two-axis capability
// matrix: which (harness × model-endpoint × serving-host) cells are valid,
// which legacy ProviderName each maps to, and the generated artifacts that
// downstream embedders consume. The matrix is grounded in the live
// provider/endpoint Manifest() declarations (harvested by the generator), not
// a re-typed copy. Subagent-event bits are derived from adapter fixtures,
// never copied from manifest claims.
//
// This file holds the ONLY hand-authored capability data (per 03 §1):
//   - the harvest lists (which providers/endpoints to call Manifest() on),
//   - the valid-cell list (validCells),
//   - the denylist of known-bad (harness, endpoint, host) triples.
//
// The generator (matrix/gen) validates every hand-authored cell against the
// harvested manifests (protocol intersection, authMode subset, caps
// narrowing) and fails loudly on an invalid cell, then marshals the
// deterministic JSON artifacts + registry_gen.go.
package matrix

import (
	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/muse"
	"github.com/RenseiAI/donmai/provider/harness/opencode"
	"github.com/RenseiAI/donmai/provider/harness/pi"
)

// SchemaVersion is the committed schema version of the generated artifacts.
//
// p1.0 -> p1.1 (07-design-opencode-spawn.md §8): additive — a new
// top-level `binaryPins` section. Existing consumers (platform's
// resolve-model.ts/providers.ts) ignore unknown keys, so this bump ships
// with no consumer break; it exists purely so a future schema reader can
// tell "binaryPins may be absent" (p1.0) from "binaryPins is present when
// non-empty" (p1.1) apart.
//
// p1.1 -> p1.2: additive fixture-derived `realizations` and `capabilities`
// arrays. The OSS catalog emits stable empty arrays; downstream generators
// supply executed fixture sources without hand-authoring capability bits.
//
// p1.2 -> p1.3: additive generated harness support page (SUPPORT.md) plus the
// per-harness execution-security deny-baseline records in harnesses.json.
// Both publish what the live manifests already declare; no consumer break.
//
// p1.3 -> p1.4: additive harness-support/v2 contract per harness (supportV2
// on every HarnessRow, rendered in harnesses.json, capability-matrix.json,
// and the SUPPORT.md v2 section from the same in-memory rows). Values are
// evidence-derived with missing proof as `unverified`; no runtime, route,
// auth, or provider behavior changes.
//
// p1.4 -> p1.5: additive `subscriptionProviders` array in capability-matrix.json,
// matrix.json and SUPPORT.md; descriptive data and defaults that grant nothing.
//
// p1.5 -> p1.6: additive `serviceSpeed` harness capability (and the matching
// narrowing-only cell override): whether the harness applies a requested
// Spec.Speed to the provider's serving tier. Consumers that ignore unknown
// keys are unaffected.
const SchemaVersion = "p1.6"

// ContractABI pins the matrix-document contract version (distinct from the
// per-manifest harness/v2 and model-endpoint/v1 ABIs).
const ContractABI = "capability-matrix/v1"

// GeneratedFrom names the SoT the artifacts are generated from. Stable string
// (NOT a timestamp — a timestamp would break the byte-identical parity gate).
const GeneratedFrom = "donmai/matrix (go generate ./matrix/...)"

// CellKey is the (harness, endpoint, host) triple that uniquely names a cell.
type CellKey struct {
	Harness  agent.HarnessName `json:"harness"`
	Endpoint agent.Company     `json:"endpoint"`
	Host     agent.ServingHost `json:"host"`
}

// CapsOverride is an optional per-cell NARROWING of the harness caps. Only the
// agent-loop bools may be narrowed (set false where the harness sets true); a
// cell may remove, never add, a capability. nil pointer == no override (the
// cell inherits the harness caps verbatim). The parity test asserts every
// override is narrowing-only.
type CapsOverride struct {
	SupportsMessageInjection *bool `json:"inject,omitempty"`
	SupportsSessionResume    *bool `json:"resume,omitempty"`
	SupportsToolPlugins      *bool `json:"tools,omitempty"`
	AcceptsMcpServerSpec     *bool `json:"mcp,omitempty"`
	AcceptsAllowedToolsList  *bool `json:"allowedToolsList,omitempty"`
	// EmitsSubagentEvents is retained for decoding older artifacts. Authored
	// overrides are rejected: subagent evidence is computed by the generator.
	EmitsSubagentEvents     *bool `json:"subagents,omitempty"`
	SupportsReasoningEffort *bool `json:"reasoningEffort,omitempty"`
	SupportsServiceSpeed    *bool `json:"serviceSpeed,omitempty"`
	SupportsInterrupt       *bool `json:"interrupt,omitempty"`
	SupportsTranscriptRead  *bool `json:"transcriptRead,omitempty"`
}

// HarnessEndpointCell is one hand-authored valid cell — a (harness × endpoint
// × host) combination that the runtime may legally bind. The generator
// validates each against the harvested manifests before emitting it.
//
// The smoke/stability evidence is NOT hand-authored here: ProvingLanes,
// Stability, and Smoked are left unset on every literal and DERIVED by the
// generator from the smoke-lane registry (smoke_lanes.go) plus the last
// gate outcomes (smoke_gate.go). A cell that names no proving lane reads
// as experimental/not smoked; a named lane that did not pass un-smokes its
// cell. The hand-authored literals naming routing-relevant data only is
// what keeps a typed claim from ever certifying itself.
type HarnessEndpointCell struct {
	Harness        agent.HarnessName   `json:"harness"`
	Endpoint       agent.Company       `json:"endpoint"`
	Host           agent.ServingHost   `json:"host"`
	Protocol       agent.WireProtocol  `json:"protocol"`
	Transport      agent.TransportKind `json:"transport"`
	AuthModes      []agent.AuthMode    `json:"authModes"`
	BringsOwnAuth  bool                `json:"bringsOwnAuth"`
	NeedsAPIKey    bool                `json:"needsApiKey"`
	CostModel      agent.CostModel     `json:"costModel"`
	OneShot        bool                `json:"oneShot"`
	NativeJSONMode bool                `json:"nativeJsonMode"`
	StructuredVia  string              `json:"structuredVia"`
	Caps           *CapsOverride       `json:"caps,omitempty"`
	// LegacyProviderID is the back-compat ProviderName this cell anchors, or
	// nil when no single legacy id owns the cell (the north-star opencode×google
	// cell). Pointer so the JSON emits null, not "".
	LegacyProviderID *agent.ProviderName `json:"legacyProviderId"`
	// ProvingLanes names the smoke tests that prove this cell, drawn from
	// the smoke-lane registry. DERIVED by the generator — never set on the
	// hand-authored literal. Omitted (not null) when no lane proves the cell,
	// so the generated JSON stays byte-identical to the un-proven shape.
	ProvingLanes []SmokeLaneName `json:"provingLanes,omitempty"`
	// Stability is the cell's derived tier (experimental/beta/stable).
	// DERIVED by the generator from the proving lanes' gate outcomes.
	Stability string `json:"stability"`
	// Smoked is true only when every proving lane passed in the last gate.
	// DERIVED by the generator; a cell with no proving lane reads false.
	Smoked bool `json:"smoked"`
	// EmitsSubagentEvents is computed from executed fixtures, never authored.
	// SubagentQualification identifies the adapter version and loaded delivery
	// behind a true value; missing evidence leaves the cell false.
	EmitsSubagentEvents bool `json:"emitsSubagentEvents"`
}

// Key returns the cell's (harness, endpoint, host) identity.
func (c HarnessEndpointCell) Key() CellKey {
	return CellKey{Harness: c.Harness, Endpoint: c.Endpoint, Host: c.Host}
}

// pn is a tiny helper to take the address of a ProviderName literal for the
// nullable LegacyProviderID field.
func pn(p agent.ProviderName) *agent.ProviderName { return &p }

// boolp is a tiny helper to take the address of a bool literal for narrowing
// overrides (kept for hand-authoring per-cell caps narrowing; unused today).
func boolp(b bool) *bool { return &b }

// silence unused-helper lint while no cell currently narrows caps; boolp is
// part of the hand-authoring surface and exercised by the parity test.
var _ = boolp

// The harvest types (HarnessHarvest / EndpointHarvest) name the providers and
// endpoints the generator calls Manifest() on. The concrete harvest lists live
// in harvest.go (which imports every provider package). Held as slices (not
// maps) so iteration — and thus the generated output — is deterministic.

// HarnessHarvest names one harness provider to harvest.
type HarnessHarvest struct {
	// Name is the expected HarnessName (for diagnostics).
	Name agent.HarnessName
	// Manifest returns the harness manifest from a zero/new instance, never
	// touching probe state.
	Manifest func() agent.HarnessManifest
}

// EndpointHarvest names one model-endpoint provider to harvest.
type EndpointHarvest struct {
	Company  agent.Company
	Manifest func() agent.ModelEndpointManifest
}

// validCells is the authoritative hand-authored valid-cell list (§2.9 + the
// north-star cell). Order here is the emit order (the generator sorts
// deterministically before marshalling, so hand order does not affect output).
var validCells = []HarnessEndpointCell{
	// claude-code × Anthropic ------------------------------------------------
	{
		Harness: agent.HarnessClaudeCode, Endpoint: agent.CompanyAnthropic, Host: agent.HostOAuthCLI,
		Protocol: agent.ProtoAnthropicMessages, Transport: agent.TransportCLIInjection,
		AuthModes: []agent.AuthMode{agent.AuthHostSession}, BringsOwnAuth: true, NeedsAPIKey: false,
		CostModel: agent.CostHostSubscription, OneShot: true, NativeJSONMode: false,
		StructuredVia: "spawn-collect", LegacyProviderID: pn(agent.ProviderClaude),
	},
	{
		Harness: agent.HarnessClaudeCode, Endpoint: agent.CompanyAnthropic, Host: agent.HostDirect,
		Protocol: agent.ProtoAnthropicMessages, Transport: agent.TransportCLIInjection,
		AuthModes: []agent.AuthMode{agent.AuthBYOK, agent.AuthMetered}, BringsOwnAuth: false, NeedsAPIKey: true,
		CostModel: agent.CostMeteredPerToken, OneShot: true, NativeJSONMode: false,
		StructuredVia: "forced-tool", LegacyProviderID: nil,
	},
	{
		Harness: agent.HarnessClaudeCode, Endpoint: agent.CompanyAnthropic, Host: agent.HostBedrock,
		Protocol: agent.ProtoAnthropicMessages, Transport: agent.TransportCLIInjection,
		AuthModes: []agent.AuthMode{agent.AuthBYOK, agent.AuthMetered}, BringsOwnAuth: false, NeedsAPIKey: true,
		CostModel: agent.CostMeteredPerToken, OneShot: true, NativeJSONMode: false,
		StructuredVia: "forced-tool", LegacyProviderID: nil,
	},
	{
		Harness: agent.HarnessClaudeCode, Endpoint: agent.CompanyAnthropic, Host: agent.HostVertex,
		Protocol: agent.ProtoAnthropicMessages, Transport: agent.TransportCLIInjection,
		AuthModes: []agent.AuthMode{agent.AuthBYOK, agent.AuthMetered}, BringsOwnAuth: false, NeedsAPIKey: true,
		CostModel: agent.CostMeteredPerToken, OneShot: true, NativeJSONMode: false,
		StructuredVia: "forced-tool", LegacyProviderID: nil,
	},

	// codex × OpenAI ---------------------------------------------------------
	// All three cells ride the app-server harness (TransportSubprocessRPC),
	// which threads Spec.ResponseSchema as turn/start outputSchema — native
	// strict structured output ("output-schema").
	{
		Harness: agent.HarnessCodex, Endpoint: agent.CompanyOpenAI, Host: agent.HostOAuthCLI,
		Protocol: agent.ProtoOpenAIResponses, Transport: agent.TransportSubprocessRPC,
		AuthModes: []agent.AuthMode{agent.AuthHostSession}, BringsOwnAuth: true, NeedsAPIKey: false,
		CostModel: agent.CostHostSubscription, OneShot: true, NativeJSONMode: true,
		StructuredVia: "output-schema", LegacyProviderID: pn(agent.ProviderCodex),
	},
	{
		Harness: agent.HarnessCodex, Endpoint: agent.CompanyOpenAI, Host: agent.HostDirect,
		Protocol: agent.ProtoOpenAIChat, Transport: agent.TransportSubprocessRPC,
		AuthModes: []agent.AuthMode{agent.AuthBYOK, agent.AuthMetered}, BringsOwnAuth: false, NeedsAPIKey: true,
		CostModel: agent.CostMeteredPerToken, OneShot: true, NativeJSONMode: true,
		StructuredVia: "output-schema", LegacyProviderID: nil,
	},
	{
		Harness: agent.HarnessCodex, Endpoint: agent.CompanyOpenAI, Host: agent.HostAzure,
		Protocol: agent.ProtoOpenAIChat, Transport: agent.TransportSubprocessRPC,
		AuthModes: []agent.AuthMode{agent.AuthBYOK, agent.AuthMetered}, BringsOwnAuth: false, NeedsAPIKey: true,
		CostModel: agent.CostMeteredPerToken, OneShot: true, NativeJSONMode: true,
		StructuredVia: "output-schema", LegacyProviderID: nil,
	},

	// gemini-direct × Google -----------------------------------------------
	{
		Harness: agent.HarnessGeminiDirect, Endpoint: agent.CompanyGoogle, Host: agent.HostDirect,
		Protocol: agent.ProtoGeminiGenerate, Transport: agent.TransportDirectAPI,
		AuthModes: []agent.AuthMode{agent.AuthBYOK, agent.AuthMetered}, BringsOwnAuth: false, NeedsAPIKey: true,
		CostModel: agent.CostMeteredPerToken, OneShot: true, NativeJSONMode: true,
		StructuredVia: "response-schema", LegacyProviderID: pn(agent.ProviderGemini),
	},
	{
		Harness: agent.HarnessGeminiDirect, Endpoint: agent.CompanyGoogle, Host: agent.HostVertex,
		Protocol: agent.ProtoGeminiGenerate, Transport: agent.TransportDirectAPI,
		AuthModes: []agent.AuthMode{agent.AuthBYOK, agent.AuthMetered}, BringsOwnAuth: false, NeedsAPIKey: true,
		CostModel: agent.CostMeteredPerToken, OneShot: true, NativeJSONMode: true,
		StructuredVia: "response-schema", LegacyProviderID: nil,
	},

	// ollama × Local --------------------------------------------------------
	{
		Harness: agent.HarnessOllama, Endpoint: agent.CompanyLocal, Host: agent.HostLocal,
		Protocol: agent.ProtoOllama, Transport: agent.TransportDirectAPI,
		AuthModes: []agent.AuthMode{agent.AuthLocal}, BringsOwnAuth: true, NeedsAPIKey: false,
		CostModel: agent.CostLocalFree, OneShot: true, NativeJSONMode: true,
		StructuredVia: "format-json", LegacyProviderID: pn(agent.ProviderOllama),
	},

	// opencode × OpenAI (direct) — legacy default for ProviderName "opencode"
	{
		Harness: agent.HarnessOpenCode, Endpoint: agent.CompanyOpenAI, Host: agent.HostDirect,
		Protocol: agent.ProtoOpenAIChat, Transport: agent.TransportCLIInjection,
		AuthModes: []agent.AuthMode{agent.AuthBYOK, agent.AuthMetered}, BringsOwnAuth: false, NeedsAPIKey: true,
		CostModel: agent.CostMeteredPerToken, OneShot: true, NativeJSONMode: true,
		StructuredVia: "json-schema", LegacyProviderID: pn(agent.ProviderOpenCode),
	},

	// opencode × OpenAI on the gateway (openai-chat surface) — the first
	// gateway cell (M1; ADR-2026-07-24 / 08 §9). opencode drives openai-chat and
	// the OpenAI gateway HostDesc PRESENTS openai-chat, so the D2 intersection
	// rule passes unchanged. Same-protocol in M1 (the gateway's cross-protocol
	// value proves out in M2). Unsmoked: the gateway completed-turn lane drives
	// the pi harness, not opencode, so it proves no opencode cell (see the
	// smoke-lane registry) — the earlier claim that it smoked this cell was
	// the misattribution this derivation exists to end.
	// Not a legacy anchor — the opencode default stays the direct cell above.
	{
		Harness: agent.HarnessOpenCode, Endpoint: agent.CompanyOpenAI, Host: agent.HostGateway,
		Protocol: agent.ProtoOpenAIChat, Transport: agent.TransportCLIInjection,
		AuthModes: []agent.AuthMode{agent.AuthBYOK, agent.AuthMetered}, BringsOwnAuth: false, NeedsAPIKey: true,
		CostModel: agent.CostMeteredPerToken, OneShot: true, NativeJSONMode: true,
		StructuredVia: "json-schema", LegacyProviderID: nil,
	},

	// opencode × Google on local (/v1 openai-chat) — THE NORTH-STAR CELL ----
	{
		Harness: agent.HarnessOpenCode, Endpoint: agent.CompanyGoogle, Host: agent.HostLocal,
		Protocol: agent.ProtoOpenAIChat, Transport: agent.TransportCLIInjection,
		AuthModes: []agent.AuthMode{agent.AuthLocal}, BringsOwnAuth: true, NeedsAPIKey: false,
		CostModel: agent.CostLocalFree, OneShot: true, NativeJSONMode: true,
		StructuredVia: "json-schema", LegacyProviderID: nil,
	},

	// pi × Anthropic (direct) — deliberately narrow (09 §3): pi's Drive
	// surface is the broadest in the fleet, but only two direct cells are
	// authored, both experimental/untested, until the donmai-smokes step20
	// gate accrues green history (DEC-2/DEC-3). Anchors ProviderName "pi".
	{
		Harness: agent.HarnessPi, Endpoint: agent.CompanyAnthropic, Host: agent.HostDirect,
		Protocol: agent.ProtoAnthropicMessages, Transport: agent.TransportSubprocessRPC,
		AuthModes: []agent.AuthMode{agent.AuthBYOK, agent.AuthMetered}, BringsOwnAuth: false, NeedsAPIKey: true,
		CostModel: agent.CostMeteredPerToken, OneShot: true, NativeJSONMode: false,
		StructuredVia: "spawn-collect", LegacyProviderID: pn(agent.ProviderPi),
	},

	// pi × OpenAI (direct) --------------------------------------------------
	{
		Harness: agent.HarnessPi, Endpoint: agent.CompanyOpenAI, Host: agent.HostDirect,
		Protocol: agent.ProtoOpenAIChat, Transport: agent.TransportSubprocessRPC,
		AuthModes: []agent.AuthMode{agent.AuthBYOK, agent.AuthMetered}, BringsOwnAuth: false, NeedsAPIKey: true,
		CostModel: agent.CostMeteredPerToken, OneShot: true, NativeJSONMode: false,
		StructuredVia: "spawn-collect", LegacyProviderID: nil,
	},

	// muse × Meta -----------------------------------------------------------
	// The MSP serve host drives muse-msp on both the subscriber login
	// (oauth-cli, host-session — the serve child inherits the login) and
	// the keyed API route (direct, BYOK/metered via META_API_KEY). The
	// oauth-cli cell anchors ProviderName "muse" (the host-session
	// default, mirroring codex × openai × oauth-cli); the direct cell is
	// the keyed sibling. Both are experimental/untested until the smoke
	// lane proves a live turn: the adapter reports no native structured
	// output (spawn-collect) and no plan/fork/rollback surface (the MSP
	// host exposes none — see provider/harness/muse README "Out of
	// scope").
	{
		Harness: agent.HarnessMuse, Endpoint: agent.CompanyMeta, Host: agent.HostOAuthCLI,
		Protocol: agent.ProtoMuseMSP, Transport: agent.TransportSubprocessRPC,
		AuthModes: []agent.AuthMode{agent.AuthHostSession}, BringsOwnAuth: true, NeedsAPIKey: false,
		CostModel: agent.CostHostSubscription, OneShot: true, NativeJSONMode: false,
		StructuredVia: "spawn-collect", LegacyProviderID: pn(agent.ProviderMuse),
	},
	{
		Harness: agent.HarnessMuse, Endpoint: agent.CompanyMeta, Host: agent.HostDirect,
		Protocol: agent.ProtoMuseMSP, Transport: agent.TransportSubprocessRPC,
		AuthModes: []agent.AuthMode{agent.AuthBYOK, agent.AuthMetered}, BringsOwnAuth: false, NeedsAPIKey: true,
		CostModel: agent.CostMeteredPerToken, OneShot: true, NativeJSONMode: false,
		StructuredVia: "spawn-collect", LegacyProviderID: nil,
	},

	// antigravity × Google on the host sign-in -------------------------------
	// The user's own installed agy program, signed in by the user, driven
	// over the Agent Client Protocol (one `agy acp` child per session). It
	// is never a single-completion backend (OneShot false), and the program
	// has no structured-output channel the adapter uses. No own-key cell:
	// the direct host speaks gemini-generate, which this adapter never
	// drives. Anchors ProviderName "antigravity".
	{
		Harness: agent.HarnessAntigravity, Endpoint: agent.CompanyGoogle, Host: agent.HostOAuthCLI,
		Protocol: agent.ProtoACP, Transport: agent.TransportSubprocessRPC,
		AuthModes: []agent.AuthMode{agent.AuthHostSession}, BringsOwnAuth: true, NeedsAPIKey: false,
		CostModel: agent.CostHostSubscription, OneShot: false, NativeJSONMode: false,
		StructuredVia: "none", LegacyProviderID: pn(agent.ProviderAntigravity),
	},

	// stub × stub -----------------------------------------------------------
	{
		Harness: agent.HarnessStub, Endpoint: agent.CompanyStub, Host: agent.HostLocal,
		Protocol: agent.ProtoStub, Transport: agent.TransportDirectAPI,
		AuthModes: []agent.AuthMode{agent.AuthLocal}, BringsOwnAuth: true, NeedsAPIKey: false,
		CostModel: agent.CostLocalFree, OneShot: true, NativeJSONMode: true,
		StructuredVia: "stub", LegacyProviderID: pn(agent.ProviderStub),
	},
}

// denylist is the small set of known-bad (harness, endpoint, host) triples
// (per 02 OQ #3: protocol-intersection + a small denylist, not a full
// allowlist). Empty in P1 — the intersection rule + the hand-authored valid
// list already cover the legal surface; the denylist is reserved for future
// explicit exclusions and is emitted (as an array) into the matrix for
// completeness.
var denylist = []CellKey{}

// HarnessBinaryPin declares the version-pin metadata for a harness whose
// external binary drifts independently of donmai releases (opencode ships
// ~2 releases/day — 07-design-opencode-spawn.md §8). Net-new, additive
// field (SchemaVersion p1.0 -> p1.1): no version metadata existed anywhere
// in the generated matrix before this.
type HarnessBinaryPin struct {
	// MinVersion is the lowest version the harness's adapter is known to
	// work against; the adapter's probe.go fails construction below it.
	MinVersion string `json:"minVersion"`
	// PinnedVersion is the exact version CI installs and smoke-tests
	// against (donmai-smokes harness/<name>_install.go).
	PinnedVersion string `json:"pinnedVersion"`
	// VerifiedAgainst is the highest version anyone has actually run the
	// adapter against; above it the adapter proceeds but labels the
	// session unverified (DEC-2: label, don't block).
	VerifiedAgainst string `json:"verifiedAgainst"`
}

// BinaryPinRow is one row of the generated binaryPins section — a
// HarnessBinaryPin keyed by the harness it describes. A sorted slice (not
// a map) so the generated JSON is deterministic independent of map
// iteration order, matching every other generated section's convention.
type BinaryPinRow struct {
	Harness agent.HarnessName `json:"harness"`
	HarnessBinaryPin
}

// harnessBinaryPins is the hand-authored version-pin map (07 §8). Values
// are NOT re-typed literals: they read directly from the owning provider
// package's exported constants (e.g. opencode.MinVersion) so probe-time
// enforcement (provider/harness/opencode/probe.go) and this generated
// documentation can never drift apart from each other.
var harnessBinaryPins = map[agent.HarnessName]HarnessBinaryPin{
	agent.HarnessOpenCode: {
		MinVersion:      opencode.MinVersion,
		PinnedVersion:   opencode.PinnedVersion,
		VerifiedAgainst: opencode.VerifiedAgainst,
	},
	// pi ships multiple releases/day; the pin is enforced probe-time in
	// provider/harness/pi/probe.go. VerifiedAgainst == MinVersion encodes that
	// no pi version has been verified locally yet (pi was not installed on the
	// authoring host) — every probed binary is labeled unverified until the
	// donmai-smokes step20 lane exercises the pinned binary (09 §8).
	agent.HarnessPi: {
		MinVersion:      pi.MinVersion,
		PinnedVersion:   pi.PinnedVersion,
		VerifiedAgainst: pi.VerifiedAgainst,
	},
	// The serve host drifts independently of donmai releases; the pin is
	// enforced probe-time in provider/harness/muse (checkMuseVersion).
	agent.HarnessMuse: {
		MinVersion:      muse.MinVersion,
		PinnedVersion:   muse.PinnedVersion,
		VerifiedAgainst: muse.VerifiedAgainst,
	},
}

// ValidCells returns the hand-authored valid-cell list. Exported so the
// parity test (same package) and the generator can both read it.
func ValidCells() []HarnessEndpointCell { return validCells }

// Denylist returns the hand-authored denylist.
func Denylist() []CellKey { return denylist }
