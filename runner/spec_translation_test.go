package runner

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/codeintelcontract"
	"github.com/RenseiAI/donmai/internal/interview"
	"github.com/RenseiAI/donmai/prompt"
	codexbridge "github.com/RenseiAI/donmai/provider/harness/codex"
	piprovider "github.com/RenseiAI/donmai/provider/harness/pi"
)

func TestTranslateSpec_ProjectsSessionName(t *testing.T) {
	t.Parallel()
	got := translateSpec(
		QueuedWork{QueuedWork: prompt.QueuedWork{SessionID: "uuid-1", SessionName: "chief-of-staff"}},
		agent.Capabilities{},
		SpecInputs{},
	)
	if got.SessionName != "chief-of-staff" {
		t.Fatalf("Spec.SessionName = %q; want %q", got.SessionName, "chief-of-staff")
	}
	if got.SessionID != "uuid-1" {
		t.Fatalf("Spec.SessionID = %q; want %q (the lifecycle UUID the trust ledger keys on)", got.SessionID, "uuid-1")
	}
}

// TestTranslateSpec_PlatformDisallowedTools_Appended verifies that
// platform-supplied DisallowedTools patterns (Option B) are
// appended to the runner's defaultDisallowedTools() baseline rather
// than replacing it. The merge is purely additive — the static floor
// remains intact.
func TestTranslateSpec_PlatformDisallowedTools_Appended(t *testing.T) {
	t.Parallel()
	caps := agent.Capabilities{
		AcceptsAllowedToolsList: true,
	}
	in := SpecInputs{
		Cwd:    "/tmp/wt",
		Prompt: "do something",
	}

	platformPatterns := []string{
		"Read(/home/**/.env*)",
		"Bash(gh secret*)",
		"WebFetch(http://169.254.169.254/*)",
	}

	qw := QueuedWork{
		QueuedWork: prompt.QueuedWork{
			DisallowedTools: platformPatterns,
		},
	}
	spec := translateSpec(qw, caps, in)

	// The runner's own baseline must still be present.
	baseline := defaultDisallowedTools()
	for _, want := range baseline {
		if !slices.Contains(spec.DisallowedTools, want) {
			t.Errorf("baseline pattern %q missing from spec.DisallowedTools: %v", want, spec.DisallowedTools)
		}
	}

	// Every platform-supplied pattern must appear in the merged list.
	for _, want := range platformPatterns {
		if !slices.Contains(spec.DisallowedTools, want) {
			t.Errorf("platform pattern %q missing from spec.DisallowedTools: %v", want, spec.DisallowedTools)
		}
	}

	// Sanity: combined list must be larger than the baseline alone.
	if len(spec.DisallowedTools) < len(baseline)+len(platformPatterns) {
		t.Errorf("DisallowedTools: want at least %d entries, got %d (%v)",
			len(baseline)+len(platformPatterns), len(spec.DisallowedTools), spec.DisallowedTools)
	}
}

// TestTranslateSpec_EmptyPlatformDisallowedTools_IsNoop verifies that an
// absent or empty platform DisallowedTools field does not affect the
// runner's baseline — the baseline is unchanged.
func TestTranslateSpec_EmptyPlatformDisallowedTools_IsNoop(t *testing.T) {
	t.Parallel()
	caps := agent.Capabilities{
		AcceptsAllowedToolsList: true,
	}
	in := SpecInputs{
		Cwd:    "/tmp/wt",
		Prompt: "do something",
	}

	// Empty slice — simulates a dispatch from a platform version that
	// does not yet stamp DisallowedTools (backward-compatible path).
	qw := QueuedWork{
		QueuedWork: prompt.QueuedWork{
			DisallowedTools: nil,
		},
	}
	spec := translateSpec(qw, caps, in)

	baseline := defaultDisallowedTools()
	if len(spec.DisallowedTools) != len(baseline) {
		t.Errorf("DisallowedTools: want exactly %d baseline entries, got %d (%v)",
			len(baseline), len(spec.DisallowedTools), spec.DisallowedTools)
	}
	for _, want := range baseline {
		if !slices.Contains(spec.DisallowedTools, want) {
			t.Errorf("baseline pattern %q missing from spec.DisallowedTools: %v", want, spec.DisallowedTools)
		}
	}
}

// TestTranslateSpec_InitialContext_GatedByCapability verifies that
// Spec.InitialContext only flows through when the resolved provider
// declares Capabilities.SupportsTurnInputContext. Providers without that
// split receive the same context folded into the system prompt by the
// loop, so the field must be zeroed here to avoid duplication.
func TestTranslateSpec_InitialContext_GatedByCapability(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		supports  bool
		wantValue string
	}{
		{name: "supported-flows-through", supports: true, wantValue: "MEMORY BLOCK"},
		{name: "unsupported-zeroed", supports: false, wantValue: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			caps := agent.Capabilities{SupportsTurnInputContext: tt.supports}
			in := SpecInputs{
				Cwd:            "/tmp/wt",
				Prompt:         "do",
				InitialContext: "MEMORY BLOCK",
			}
			qw := QueuedWork{QueuedWork: prompt.QueuedWork{}}
			spec := translateSpec(qw, caps, in)
			if spec.InitialContext != tt.wantValue {
				t.Fatalf("InitialContext: want %q, got %q", tt.wantValue, spec.InitialContext)
			}
		})
	}
}

func TestTranslateSpec_ReasoningEffortReachesExactHarnessAdmission(t *testing.T) {
	t.Parallel()
	qw := QueuedWork{ResolvedProfile: ResolvedProfile{Effort: agent.EffortHigh}}

	// The runner must not erase the request based on a broad capability bit.
	// The exact selected harness manifest either accepts it or returns the typed
	// pre-spawn denial exercised by agent.TestPrepareHarnessRejectsUnsupportedFlatSpecCapabilities.
	for _, caps := range []agent.Capabilities{
		{},
		{SupportsReasoningEffort: true},
	} {
		spec := translateSpec(qw, caps, SpecInputs{})
		if spec.Effort != agent.EffortHigh {
			t.Fatalf("translated effort = %q, want %q", spec.Effort, agent.EffortHigh)
		}
	}
}

// TestTranslateSpec_ToolUse_Honored verifies that AllowedTools and
// MCPServers flow through to the produced agent.Spec when the resolved
// provider declares the matching v2 tool-use accept flags.
func TestTranslateSpec_ToolUse_Honored(t *testing.T) {
	t.Parallel()
	caps := agent.Capabilities{
		SupportsToolPlugins:     true,
		AcceptsAllowedToolsList: true,
		AcceptsMcpServerSpec:    true,
	}
	in := SpecInputs{
		Cwd:    "/tmp/wt",
		Prompt: "do",
		MCPServers: []agent.MCPServerConfig{{
			Name: "af_linear", Command: "pnpm", Args: []string{"af-linear"},
		}},
	}
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{AllowedTools: []string{"Read", "Bash(git:*)"}}}
	spec := translateSpec(qw, caps, in)
	if !slices.Equal(spec.AllowedTools, qw.AllowedTools) {
		t.Fatalf("AllowedTools: expected the configured list to flow through, got %v", spec.AllowedTools)
	}
	if len(spec.MCPServers) != 1 || spec.MCPServers[0].Name != "af_linear" {
		t.Fatalf("MCPServers: want [af_linear], got %+v", spec.MCPServers)
	}
}

// TestTranslateSpec_ToolUse_RetainedForExactAdapter verifies unsupported
// requirements survive translation so the exact harness adapter can reject
// them before spawn. Capability booleans never authorize stripping.
func TestTranslateSpec_ToolUse_RetainedForExactAdapter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		caps           agent.Capabilities
		wantAllowed    bool // expect spec.AllowedTools non-nil
		wantMCPServers bool // expect spec.MCPServers non-nil
	}{
		{
			name: "tools-off",
			caps: agent.Capabilities{
				SupportsToolPlugins:     false,
				AcceptsAllowedToolsList: false,
				AcceptsMcpServerSpec:    false,
			},
			wantAllowed:    true,
			wantMCPServers: true,
		},
		{
			name: "tools-supported-but-mcp-shape-not-accepted",
			caps: agent.Capabilities{
				SupportsToolPlugins:     true,
				AcceptsAllowedToolsList: true,
				AcceptsMcpServerSpec:    false,
			},
			wantAllowed:    true,
			wantMCPServers: true,
		},
		{
			name: "mcp-shape-accepted-but-allowed-not",
			caps: agent.Capabilities{
				SupportsToolPlugins:     true,
				AcceptsAllowedToolsList: false,
				AcceptsMcpServerSpec:    true,
			},
			wantAllowed:    true,
			wantMCPServers: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := SpecInputs{
				Cwd:    "/tmp/wt",
				Prompt: "do",
				MCPServers: []agent.MCPServerConfig{{
					Name: "af_linear", Command: "pnpm", Args: []string{"af-linear"},
				}},
			}
			qw := QueuedWork{QueuedWork: prompt.QueuedWork{AllowedTools: []string{"Read"}}}
			spec := translateSpec(qw, tt.caps, in)
			if got := len(spec.AllowedTools) > 0; got != tt.wantAllowed {
				t.Errorf("AllowedTools non-empty: want %v, got %v (%v)", tt.wantAllowed, got, spec.AllowedTools)
			}
			if got := len(spec.MCPServers) > 0; got != tt.wantMCPServers {
				t.Errorf("MCPServers non-empty: want %v, got %v (%v)", tt.wantMCPServers, got, spec.MCPServers)
			}
		})
	}
}

// TestTranslateSpec_CardAllowedTools_Verbatim verifies the WS5 rule: when the
// agent card supplies an explicit AllowedTools list it is AUTHORITATIVE and
// used verbatim. An empty/absent card list yields no allow list at all — the
// runner has no default of its own.
func TestTranslateSpec_CardAllowedTools_Verbatim(t *testing.T) {
	t.Parallel()
	caps := agent.Capabilities{AcceptsAllowedToolsList: true}
	in := SpecInputs{Cwd: "/tmp/wt", Prompt: "do"}

	t.Run("card list replaces default verbatim", func(t *testing.T) {
		t.Parallel()
		card := []string{"Bash(cargo:*)", "Read"}
		qw := QueuedWork{QueuedWork: prompt.QueuedWork{AllowedTools: card}}
		spec := translateSpec(qw, caps, in)
		if !slices.Equal(spec.AllowedTools, card) {
			t.Errorf("AllowedTools = %v, want exactly the card list %v", spec.AllowedTools, card)
		}
		// A default-only entry must NOT be present (verbatim replacement).
		if slices.Contains(spec.AllowedTools, "Bash(pnpm:*)") {
			t.Errorf("default entry leaked into card-authoritative list: %v", spec.AllowedTools)
		}
	})

	t.Run("absent card imposes no hidden allow list", func(t *testing.T) {
		t.Parallel()
		qw := QueuedWork{QueuedWork: prompt.QueuedWork{}}
		spec := translateSpec(qw, caps, in)
		if spec.AllowedTools != nil {
			t.Errorf("AllowedTools = %v, want none: the runner imposes no allow list of its own", spec.AllowedTools)
		}
		if !slices.Contains(spec.DisallowedTools, "AskUserQuestion") {
			t.Errorf("DisallowedTools = %v, want the always-on deny baseline kept", spec.DisallowedTools)
		}
	})
}

// TestTranslateSpec_BypassWithoutCardLeavesPiUngated pins the removal of the
// runner's hidden headless allow list: at toolApproval bypass with no
// configured list, the translated Spec reaches pi's policy engine with no
// allow gate, so ordinary and network-reaching shell commands run while the
// built-in destructive-command denies still hold. An explicit card list
// still gates exactly as configured.
func TestTranslateSpec_BypassWithoutCardLeavesPiUngated(t *testing.T) {
	t.Parallel()
	provider := &piprovider.Provider{}
	caps := provider.Capabilities()
	in := SpecInputs{Cwd: "/work", Autonomous: true}

	ungated := piprovider.NewPolicyEngine(translateSpec(QueuedWork{}, caps, in))
	for _, call := range []piprovider.ToolCall{
		{Kind: piprovider.ToolRead, Path: "/work/README.md", Cwd: "/work"},
		{Kind: piprovider.ToolWrite, Path: "/work/result.txt", Cwd: "/work"},
		{Kind: piprovider.ToolBash, Command: "git status", Cwd: "/work"},
		{Kind: piprovider.ToolBash, Command: "printf outside-any-list", Cwd: "/work"},
		{Kind: piprovider.ToolBash, Command: "git push origin HEAD", Cwd: "/work"},
	} {
		if decision := ungated.Evaluate(call); !decision.Allow {
			t.Errorf("bypass without a configured list denied pi %s %q: %q", call.Kind, call.Command, decision.Reason)
		}
	}
	if decision := ungated.Evaluate(piprovider.ToolCall{Kind: piprovider.ToolBash, Command: "sudo true", Cwd: "/work"}); decision.Allow {
		t.Error("bypass dropped the built-in destructive-command deny")
	}

	card := QueuedWork{QueuedWork: prompt.QueuedWork{AllowedTools: []string{"Bash(git:*)"}}}
	gated := piprovider.NewPolicyEngine(translateSpec(card, caps, in))
	if decision := gated.Evaluate(piprovider.ToolCall{Kind: piprovider.ToolBash, Command: "git status", Cwd: "/work"}); !decision.Allow {
		t.Errorf("explicit card list denied a listed command: %q", decision.Reason)
	}
	if decision := gated.Evaluate(piprovider.ToolCall{Kind: piprovider.ToolBash, Command: "printf outside-list", Cwd: "/work"}); decision.Allow {
		t.Error("explicit card list stopped gating an unlisted command")
	}
}

// TestTranslateSpec_Codex_RoutesAllowedToolsToPermissionConfig verifies the
// WS5 codex bridge: codex does not accept a flat allowlist but DOES consume a
// structured PermissionConfig, so the card's AllowedTools route into
// PermissionConfig.AllowPatterns and the disallowed set into
// DisallowPatterns instead of being dropped.
func TestTranslateSpec_Codex_RoutesAllowedToolsToPermissionConfig(t *testing.T) {
	t.Parallel()
	// codex-shaped caps: needs permission config, does not accept a flat list.
	caps := agent.Capabilities{
		NeedsPermissionConfig:   true,
		AcceptsAllowedToolsList: false,
	}
	card := []string{"Bash(cargo:*)", "Edit"}
	platformDisallow := []string{"WebFetch(http://169.254.169.254/*)"}
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{
		AllowedTools:    card,
		DisallowedTools: platformDisallow,
	}}
	spec := translateSpec(qw, caps, SpecInputs{Cwd: "/tmp/wt", Prompt: "do"})

	if spec.AllowedTools != nil {
		t.Errorf("AllowedTools must be zeroed for codex (routed to PermissionConfig); got %v", spec.AllowedTools)
	}
	if spec.PermissionConfig == nil {
		t.Fatal("PermissionConfig must be set for codex when the card supplies an allowlist")
	}
	if spec.DisallowedTools != nil {
		t.Errorf("DisallowedTools must be zeroed for codex (routed to PermissionConfig); got %v", spec.DisallowedTools)
	}
	for _, want := range card {
		if !slices.Contains(spec.PermissionConfig.AllowPatterns, want) {
			t.Errorf("AllowPatterns missing %q; got %v", want, spec.PermissionConfig.AllowPatterns)
		}
	}
	// The runner's disallowed floor + the platform disallow must reach DisallowPatterns.
	for _, want := range append(defaultDisallowedTools(), platformDisallow...) {
		if !slices.Contains(spec.PermissionConfig.DisallowPatterns, want) {
			t.Errorf("DisallowPatterns missing %q; got %v", want, spec.PermissionConfig.DisallowPatterns)
		}
	}
}

// TestTranslateSpec_Ollama_RetainsUnsupportedPolicy verifies a requested
// policy is preserved for the exact adapter's typed pre-spawn denial.
func TestTranslateSpec_Ollama_RetainsUnsupportedPolicy(t *testing.T) {
	t.Parallel()
	provider := "ollama"
	caps := agent.Capabilities{
		NeedsPermissionConfig:   false,
		AcceptsAllowedToolsList: false,
	}
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{AllowedTools: []string{"Bash(cargo:*)"}}}
	spec := translateSpec(qw, caps, SpecInputs{Cwd: "/tmp/wt", Prompt: "do", ProviderName: provider})
	if !slices.Equal(spec.AllowedTools, []string{"Bash(cargo:*)"}) {
		t.Errorf("AllowedTools must remain for %s adapter denial; got %v", provider, spec.AllowedTools)
	}
	if spec.PermissionConfig != nil {
		t.Errorf("%s must NOT get a PermissionConfig; got %+v", provider, spec.PermissionConfig)
	}
}

func TestTranslateSpec_UnsupportedAllowedToolsRemainWithoutLogger(t *testing.T) {
	t.Parallel()
	caps := agent.Capabilities{NeedsPermissionConfig: false, AcceptsAllowedToolsList: false}
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{AllowedTools: []string{"Edit"}}}
	spec := translateSpec(qw, caps, SpecInputs{Cwd: "/tmp/wt", Prompt: "do"})
	if !slices.Equal(spec.AllowedTools, []string{"Edit"}) {
		t.Errorf("AllowedTools must remain for adapter denial; got %v", spec.AllowedTools)
	}
}

// mcpCapableCaps returns capabilities that advertise MCP tool-plugin support
// end-to-end (claude/codex/gemini shape): SupportsToolPlugins &&
// AcceptsMcpServerSpec. This is the exact gate the code-intel MCPToolNames
// allow-list and the Spec.MCPServers forwarding both key off.
func mcpCapableCaps() agent.Capabilities {
	return agent.Capabilities{
		SupportsToolPlugins:     true,
		AcceptsMcpServerSpec:    true,
		AcceptsAllowedToolsList: true,
	}
}

var wantCodeIntelFQ = []string{
	"mcp__af-code-intelligence__af_code_get_repo_map",
	"mcp__af-code-intelligence__af_code_search_symbols",
	"mcp__af-code-intelligence__af_code_search_code",
	"mcp__af-code-intelligence__af_code_check_duplicate",
	"mcp__af-code-intelligence__af_code_find_type_usages",
	"mcp__af-code-intelligence__af_code_validate_cross_deps",
}

// TestTranslateSpec_CodeIntelMCPToolNames_MCPCapable verifies that on an
// MCP-capable provider a present CodeIntel block allow-lists all six FQ
// code-intel tool names, in canonical order, on Spec.MCPToolNames.
func TestTranslateSpec_CodeIntelMCPToolNames_MCPCapable(t *testing.T) {
	t.Parallel()
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{
		CodeIntel: &prompt.CodeIntelWork{Repo: "owner/repo"},
	}}
	spec := translateSpec(qw, mcpCapableCaps(), SpecInputs{Cwd: "/tmp/wt"})
	if !slices.Equal(spec.MCPToolNames, wantCodeIntelFQ) {
		t.Errorf("MCPToolNames = %v\nwant %v", spec.MCPToolNames, wantCodeIntelFQ)
	}
}

// TestTranslateSpec_CodeIntelMCPToolNames_FilteredSubset verifies the block's
// Tools subset narrows the allow-list to just the requested tools (canonical
// order), so a restricted capability does not over-allow.
func TestTranslateSpec_CodeIntelMCPToolNames_FilteredSubset(t *testing.T) {
	t.Parallel()
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{
		CodeIntel: &prompt.CodeIntelWork{
			Repo:  "owner/repo",
			Tools: []string{"af_code_search_code", "af_code_search_symbols"},
		},
	}}
	spec := translateSpec(qw, mcpCapableCaps(), SpecInputs{Cwd: "/tmp/wt"})
	want := []string{
		"mcp__af-code-intelligence__af_code_search_symbols",
		"mcp__af-code-intelligence__af_code_search_code",
	}
	if !slices.Equal(spec.MCPToolNames, want) {
		t.Errorf("MCPToolNames = %v\nwant %v (canonical order, filtered)", spec.MCPToolNames, want)
	}
}

// TestTranslateSpec_CodeIntelMCPToolNames_NilBlockEmpty verifies MCPToolNames
// stays empty when there is no CodeIntel block — byte-identical to today.
func TestTranslateSpec_CodeIntelMCPToolNames_NilBlockEmpty(t *testing.T) {
	t.Parallel()
	spec := translateSpec(QueuedWork{}, mcpCapableCaps(), SpecInputs{Cwd: "/tmp/wt"})
	if len(spec.MCPToolNames) != 0 {
		t.Errorf("no-block MCPToolNames must be empty, got %v", spec.MCPToolNames)
	}
}

// TestTranslateSpec_CodeIntelMCPToolNames_NonMCPProviderRetained verifies the
// required names survive to the exact adapter, which denies unsupported MCP.
func TestTranslateSpec_CodeIntelMCPToolNames_NonMCPProviderRetained(t *testing.T) {
	t.Parallel()
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{
		CodeIntel: &prompt.CodeIntelWork{Repo: "owner/repo"},
	}}
	caps := agent.Capabilities{SupportsToolPlugins: false, AcceptsMcpServerSpec: false}
	spec := translateSpec(qw, caps, SpecInputs{Cwd: "/tmp/wt"})
	if !slices.Equal(spec.MCPToolNames, wantCodeIntelFQ) {
		t.Errorf("non-MCP provider must retain MCPToolNames for denial, got %v", spec.MCPToolNames)
	}
}

// TestCodeIntelFQToolNames_AllAndFiltered pins the pure helper: nil/empty subset
// yields all six FQ names in canonical order; a subset filters and canonicalises
// order; unknown names are ignored (never allow-listed).
func TestCodeIntelFQToolNames_AllAndFiltered(t *testing.T) {
	t.Parallel()
	if got := codeIntelFQToolNames(nil); !slices.Equal(got, wantCodeIntelFQ) {
		t.Errorf("nil block: got %v\nwant %v", got, wantCodeIntelFQ)
	}
	if got := codeIntelFQToolNames(&prompt.CodeIntelWork{}); !slices.Equal(got, wantCodeIntelFQ) {
		t.Errorf("empty subset: got %v\nwant %v", got, wantCodeIntelFQ)
	}
	got := codeIntelFQToolNames(&prompt.CodeIntelWork{
		Tools: []string{"af_code_validate_cross_deps", "bogus_tool", "af_code_get_repo_map"},
	})
	want := []string{
		"mcp__af-code-intelligence__af_code_get_repo_map",
		"mcp__af-code-intelligence__af_code_validate_cross_deps",
	}
	if !slices.Equal(got, want) {
		t.Errorf("filtered subset (unknown ignored, canonical order): got %v\nwant %v", got, want)
	}
}

// TestTranslateSpec_EndpointBindingCopied verifies that all resolved endpoint
// fields flow to Spec.Endpoint while provider-side mutation cannot alter queued
// work or its credential map.
func TestTranslateSpec_EndpointBindingCopied(t *testing.T) {
	t.Parallel()
	endpoint := &agent.EndpointBinding{
		Company:       agent.CompanyOpenAI,
		Model:         "model-a",
		BaseURL:       "https://gateway.example.test/v1",
		Protocol:      agent.ProtoOpenAIResponses,
		Host:          agent.HostGateway,
		Mechanism:     agent.AuthAPIKey,
		Auth:          agent.AuthBYOK,
		Region:        "us-east-1",
		CostModel:     agent.CostMeteredPerToken,
		BringsOwnAuth: true,
		Env:           map[string]string{"API_KEY": "queued-key", "REGION": "us-east-1"},
	}
	qw := QueuedWork{ResolvedProfile: ResolvedProfile{Endpoint: endpoint}}

	spec := translateSpec(qw, agent.Capabilities{}, SpecInputs{})
	if spec.Endpoint == nil {
		t.Fatal("Endpoint: expected resolved binding to propagate")
	}
	if spec.Endpoint == endpoint {
		t.Fatal("Endpoint: binding aliases queued work")
	}

	type endpointFields struct {
		company       agent.Company
		model         string
		baseURL       string
		protocol      agent.WireProtocol
		host          agent.ServingHost
		mechanism     agent.AuthMechanism
		auth          agent.AuthMode
		region        string
		costModel     agent.CostModel
		bringsOwnAuth bool
	}
	got := endpointFields{
		company:       spec.Endpoint.Company,
		model:         spec.Endpoint.Model,
		baseURL:       spec.Endpoint.BaseURL,
		protocol:      spec.Endpoint.Protocol,
		host:          spec.Endpoint.Host,
		mechanism:     spec.Endpoint.Mechanism,
		auth:          spec.Endpoint.Auth,
		region:        spec.Endpoint.Region,
		costModel:     spec.Endpoint.CostModel,
		bringsOwnAuth: spec.Endpoint.BringsOwnAuth,
	}
	want := endpointFields{
		company:       endpoint.Company,
		model:         endpoint.Model,
		baseURL:       endpoint.BaseURL,
		protocol:      endpoint.Protocol,
		host:          endpoint.Host,
		mechanism:     endpoint.Mechanism,
		auth:          endpoint.Auth,
		region:        endpoint.Region,
		costModel:     endpoint.CostModel,
		bringsOwnAuth: endpoint.BringsOwnAuth,
	}
	if got != want {
		t.Errorf("Endpoint structural fields = %+v, want %+v", got, want)
	}
	if !maps.Equal(spec.Endpoint.Env, endpoint.Env) {
		t.Errorf("Endpoint.Env = %v, want %v", spec.Endpoint.Env, endpoint.Env)
	}

	spec.Endpoint.Model = "provider-mutated"
	spec.Endpoint.Env["API_KEY"] = "provider-mutated"
	if endpoint.Model != "model-a" {
		t.Errorf("queued endpoint model mutated through Spec: %q", endpoint.Model)
	}
	if endpoint.Env["API_KEY"] != "queued-key" {
		t.Errorf("queued endpoint env mutated through Spec: %q", endpoint.Env["API_KEY"])
	}
	endpoint.Env["REGION"] = "queued-mutated"
	if spec.Endpoint.Env["REGION"] != "us-east-1" {
		t.Errorf("Spec endpoint env mutated through queued work: %q", spec.Endpoint.Env["REGION"])
	}
}

// TestTranslateSpec_NilEndpointRemainsNil keeps pre-endpoint queued work on
// the legacy path without serializing or materializing a binding.
func TestTranslateSpec_NilEndpointRemainsNil(t *testing.T) {
	t.Parallel()
	spec := translateSpec(QueuedWork{}, agent.Capabilities{}, SpecInputs{})
	if spec.Endpoint != nil {
		t.Errorf("Endpoint = %+v, want nil", spec.Endpoint)
	}
}

// TestTranslateSpec_SubAgentCapZeroWithholdsDelegationTools pins the
// gentler cap-0 behaviour: when the stage budget's sub-agent cap is an
// explicit 0 (no delegations allowed), the Task/Agent delegation tools
// are withheld on the DisallowedTools channel so the harness never offers
// them, instead of the session stopping on the first delegation call.
// A nil budget, a nil (absent) cap, or a positive cap withholds nothing.
func TestTranslateSpec_SubAgentCapZeroWithholdsDelegationTools(t *testing.T) {
	t.Parallel()
	zero := 0
	negative := -1
	two := 2
	tests := []struct {
		name       string
		budget     *prompt.StageBudget
		wantDenied []string // delegation entries that must appear in DisallowedTools; nil = none
	}{
		{name: "nil budget withholds nothing"},
		{name: "absent cap withholds nothing", budget: &prompt.StageBudget{MaxTokens: 8_000}},
		{name: "positive cap withholds nothing", budget: &prompt.StageBudget{MaxSubAgents: &two}},
		{name: "explicit zero withholds delegation", budget: &prompt.StageBudget{MaxSubAgents: &zero}, wantDenied: []string{"Task", "Agent"}},
		{name: "negative cap withholds delegation", budget: &prompt.StageBudget{MaxSubAgents: &negative}, wantDenied: []string{"Task", "Agent"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			caps := agent.Capabilities{AcceptsAllowedToolsList: true}
			in := SpecInputs{Cwd: "/tmp/wt", Prompt: "do"}
			qw := QueuedWork{}
			qw.StageBudget = tt.budget
			spec := translateSpec(qw, caps, in)
			for _, want := range tt.wantDenied {
				if !slices.Contains(spec.DisallowedTools, want) {
					t.Errorf("DisallowedTools = %v, want withheld delegation tool %q", spec.DisallowedTools, want)
				}
			}
			if len(tt.wantDenied) == 0 {
				for _, withheld := range []string{"Task", "Agent"} {
					if slices.Contains(spec.DisallowedTools, withheld) {
						t.Errorf("DisallowedTools = %v, must not withhold %q without a zero cap", spec.DisallowedTools, withheld)
					}
				}
			}
		})
	}
}

// TestTranslateSpec_SubAgentCapZeroAddsToPlatformDisallows verifies the
// withholding is additive: platform-supplied DisallowedTools entries and
// the baseline survive alongside the withheld delegation tools.
func TestTranslateSpec_SubAgentCapZeroAddsToPlatformDisallows(t *testing.T) {
	t.Parallel()
	caps := agent.Capabilities{AcceptsAllowedToolsList: true}
	in := SpecInputs{Cwd: "/tmp/wt", Prompt: "do"}
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{
		DisallowedTools: []string{"WebFetch(http://169.254.169.254/*)"},
	}}
	zero := 0
	qw.StageBudget = &prompt.StageBudget{MaxSubAgents: &zero}
	spec := translateSpec(qw, caps, in)
	for _, want := range append(defaultDisallowedTools(), "WebFetch(http://169.254.169.254/*)", "Task", "Agent") {
		if !slices.Contains(spec.DisallowedTools, want) {
			t.Errorf("DisallowedTools = %v, want %q", spec.DisallowedTools, want)
		}
	}
}

// TestTranslateSpec_SubAgentCapZeroReachesCodexDisallowPatterns verifies
// the codex bridge does NOT carry the withheld delegation tools: codex
// routes DisallowedTools into PermissionConfig.DisallowPatterns, which the
// approval bridge compiles as regexes matched against the shell command
// line — so bare "Task"/"Agent" entries would decline ordinary commands
// that merely mention them ("go test -run TestAgentLoop", "grep -rn
// Agent") while adding no protection on a channel that carries no
// Task/Agent delegation tool. The budget enforcer remains the backstop
// there instead.
func TestTranslateSpec_SubAgentCapZeroReachesCodexDisallowPatterns(t *testing.T) {
	t.Parallel()
	caps := agent.Capabilities{NeedsPermissionConfig: true, AcceptsAllowedToolsList: false}
	zero := 0
	qw := QueuedWork{}
	qw.StageBudget = &prompt.StageBudget{MaxSubAgents: &zero}
	spec := translateSpec(qw, caps, SpecInputs{Cwd: "/tmp/wt", Prompt: "do"})
	if spec.PermissionConfig != nil {
		for _, withheld := range []string{"Task", "Agent"} {
			if slices.Contains(spec.PermissionConfig.DisallowPatterns, withheld) {
				t.Errorf("DisallowPatterns = %v, must not contain delegation tool %q: the patterns match shell command lines, not tool names", spec.PermissionConfig.DisallowPatterns, withheld)
			}
		}
	}
	if spec.DisallowedTools != nil {
		t.Errorf("DisallowedTools must stay empty for codex (no flat channel to withhold on); got %v", spec.DisallowedTools)
	}
}

// TestTranslateSpec_SubAgentCapZeroStillApprovesAgentMentioningCommands
// is the translate-plus-bridge pin for the codex zero-cap regression:
// the translated spec for a zero-cap session, fed through the codex
// approval bridge exactly as the harness consumes it, must still approve
// ordinary shell commands that merely mention the delegation tool names.
func TestTranslateSpec_SubAgentCapZeroStillApprovesAgentMentioningCommands(t *testing.T) {
	t.Parallel()
	caps := agent.Capabilities{NeedsPermissionConfig: true, AcceptsAllowedToolsList: false}
	zero := 0
	qw := QueuedWork{}
	qw.StageBudget = &prompt.StageBudget{MaxSubAgents: &zero}
	spec := translateSpec(qw, caps, SpecInputs{Cwd: "/tmp/wt", Prompt: "do"})
	br := codexbridge.NewApprovalBridge(spec.PermissionConfig)
	for _, cmd := range []string{
		"go test -run TestAgentLoop ./...",
		"grep -rn Agent .",
		"cat src/TaskList.tsx",
		"git commit -m \"ship Task list\"",
	} {
		if d := br.Evaluate(codexbridge.ApprovalRequest{Kind: codexbridge.ApprovalKindCommand, Command: cmd}); d.Action != codexbridge.ActionAcceptForSession {
			t.Errorf("zero-cap codex session declined %q: action %s (%s)", cmd, d.Action, d.Reason)
		}
	}
}

// toolApprovalStamp returns a stamped executionSecurity section whose only
// meaningful level here is toolApproval.
func toolApprovalStamp(level agent.ExecutionSecurityLevel) *agent.ExecutionSecurity {
	return &agent.ExecutionSecurity{Version: agent.ExecutionSecurityWireVersion, Levels: agent.ExecutionSecurityLevels{ToolApproval: level}}
}

// TestTranslateSpec_StartInBypass pins when a work item's startPermissionMode
// request reaches agent.Spec.StartInBypass: only for a human-controlled
// session whose stamped toolApproval level is already bypass. Every refused
// request logs exactly one info record naming the reason; a work item that
// never asked logs nothing.
func TestTranslateSpec_StartInBypass(t *testing.T) {
	t.Parallel()
	const interactive = "interactive"
	cases := []struct {
		name       string
		mode       string
		request    StartPermissionMode
		stamp      *agent.ExecutionSecurity
		autonomous bool
		want       bool
		wantReason string
	}{
		{name: "interactive bypass stamp requested", mode: interactive, request: StartPermissionModeBypass, stamp: toolApprovalStamp(agent.ToolApprovalBypass), want: true},
		{name: "interactive on the legacy autonomous-flag lane", mode: interactive, request: StartPermissionModeBypass, stamp: toolApprovalStamp(agent.ToolApprovalBypass), autonomous: true, want: true},
		{name: "human-controlled cell (non-autonomous spec)", request: StartPermissionModeBypass, stamp: toolApprovalStamp(agent.ToolApprovalBypass), want: true},
		{name: "autonomous session", request: StartPermissionModeBypass, stamp: toolApprovalStamp(agent.ToolApprovalBypass), autonomous: true, wantReason: "session is autonomous"},
		{name: "deny-list stamp", mode: interactive, request: StartPermissionModeBypass, stamp: toolApprovalStamp(agent.ToolApprovalDenyList), wantReason: "toolApproval is not bypass"},
		{name: "allow-list stamp", mode: interactive, request: StartPermissionModeBypass, stamp: toolApprovalStamp(agent.ToolApprovalAllowList), wantReason: "toolApproval is not bypass"},
		{name: "human-approval stamp", mode: interactive, request: StartPermissionModeBypass, stamp: toolApprovalStamp(agent.ToolApprovalHumanApprovalForWrites), wantReason: "toolApproval is not bypass"},
		{name: "no executionSecurity section", mode: interactive, request: StartPermissionModeBypass, wantReason: "work item carries no executionSecurity section"},
		{name: "unknown value built in code", mode: interactive, request: StartPermissionMode("acceptEdits"), stamp: toolApprovalStamp(agent.ToolApprovalBypass), wantReason: "unknown startPermissionMode"},
		{name: "field absent", mode: interactive, stamp: toolApprovalStamp(agent.ToolApprovalBypass)},
		{name: "field absent autonomous", stamp: toolApprovalStamp(agent.ToolApprovalBypass), autonomous: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			qw := QueuedWork{QueuedWork: prompt.QueuedWork{SessionID: "session-start-bypass", Mode: tc.mode}, StartPermissionMode: tc.request, ExecutionSecurity: tc.stamp}
			got := translateSpec(qw, agent.Capabilities{AcceptsAllowedToolsList: true}, SpecInputs{
				Autonomous: tc.autonomous,
				Logger:     slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
			})
			if got.StartInBypass != tc.want {
				t.Fatalf("Spec.StartInBypass = %v, want %v", got.StartInBypass, tc.want)
			}
			lines := strings.Count(logs.String(), "startPermissionMode not applied")
			switch {
			case tc.wantReason == "" && lines != 0:
				t.Fatalf("unexpected refusal log: %s", logs.String())
			case tc.wantReason != "" && lines != 1:
				t.Fatalf("refusal logs = %d, want exactly 1: %s", lines, logs.String())
			case tc.wantReason != "" && !strings.Contains(logs.String(), `"reason":"`+tc.wantReason+`"`):
				t.Fatalf("refusal log does not name reason %q: %s", tc.wantReason, logs.String())
			case tc.wantReason != "" && !strings.Contains(logs.String(), `"level":"INFO"`):
				t.Fatalf("refusal log is not info level: %s", logs.String())
			}
		})
	}
}

// TestTranslateSpec_StartInBypassAbsentKeepsSpecWire pins that a work item
// without the field produces a Spec whose wire shape carries no trace of it,
// so the field-absent Spec is byte-identical to the pre-field one.
func TestTranslateSpec_StartInBypassAbsentKeepsSpecWire(t *testing.T) {
	t.Parallel()
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{SessionID: "session-absent", Mode: "interactive"}, ExecutionSecurity: toolApprovalStamp(agent.ToolApprovalBypass)}
	spec := translateSpec(qw, agent.Capabilities{}, SpecInputs{})
	wire, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}
	if strings.Contains(string(wire), "startInBypass") {
		t.Fatalf("field-absent work item changed the Spec wire shape: %s", wire)
	}
	requested := qw
	requested.StartPermissionMode = StartPermissionModeBypass
	withField, err := json.Marshal(translateSpec(requested, agent.Capabilities{}, SpecInputs{}))
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}
	if !strings.Contains(string(withField), `"startInBypass":true`) {
		t.Fatalf("requested bypass start missing from the Spec wire shape: %s", withField)
	}
}

// TestApplyPreparedSourceAuthorityCopiesStartInBypass pins that the prepared
// source decides StartInBypass, like every other authority field, so the
// spawned spec cannot drift from the compiled plan in either direction.
func TestApplyPreparedSourceAuthorityCopiesStartInBypass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		source, target bool
	}{
		{name: "source requests, target does not", source: true},
		{name: "target requests, source does not", target: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := applyPreparedSourceAuthority(agent.Spec{StartInBypass: tc.target}, agent.Spec{StartInBypass: tc.source}, nil)
			if got.StartInBypass != tc.source {
				t.Fatalf("StartInBypass = %v, want the source's %v", got.StartInBypass, tc.source)
			}
		})
	}
}

// TestCodexReadOnlyResearchSession_RunnerListsKeepAReadOnlyShell builds the
// lists a read-only research session (and an interview session) reaches the
// runner with, through the runner's own translation on both code-intelligence
// routes and both translation paths (an interview is also translated
// human-controlled), into the Codex spawn plan. Every list carries a realistic
// credential-surface baseline of path-scoped Read denies, as every session
// does. The shell tool stays on, so cat, rg, git log and git diff are
// possible; thread/start, thread/resume and every turn/start select a
// permission profile that extends the read-only sandbox, turns the network off
// and makes every credential path unreadable, whatever sandbox level the work
// asked for, and none carries sandbox or sandboxPolicy; and the approval
// bridge declines any command or file change the session asks about.
func TestCodexReadOnlyResearchSession_RunnerListsKeepAReadOnlyShell(t *testing.T) {
	t.Parallel()
	caps := (&codexbridge.Provider{}).Capabilities()
	allow := append([]string{"Bash(*)", "Edit", "Write", "Read", "Grep", "Glob", "Task"}, codeintelcontract.Names()...)
	credentialBaseline := []string{
		"Read(/home/**/.env*)", "Read(~/.aws/**)", "Read(~/.ssh/**)", "Read(~/.config/gh/**)", "Read(~/.netrc)",
		"Read(~/.npmrc)", "Read(~/.docker/config.json)", "Read(~/.kube/**)", "Read(~/.gnupg/**)", "Read(.env*)",
		"Bash(env)", "Bash(printenv*)", "Bash(gh secret*)", "WebFetch(domain:example.com)",
	}
	deniedPaths := []string{
		"/home/**/.env*", "/home/**/.env*/**", "/tmp/wt/**/.env*", "/tmp/wt/**/.env*/**",
		"~/.aws", "~/.ssh", "~/.config/gh", "~/.netrc", "~/.npmrc", "~/.docker/config.json", "~/.kube", "~/.gnupg",
	}
	researchSet := []string{"Bash", "Write", "Edit", "MultiEdit", "NotebookEdit", "Task", "Agent"}
	researchDeny := append(slices.Clone(researchSet), credentialBaseline...)
	native := codeIntelDeliverySelection{Route: codeIntelDeliveryNative, Tools: []string{codeintelcontract.ToolGetRepoMap, codeintelcontract.ToolSearchSymbols}}
	legacy := codeIntelDeliverySelection{Route: codeIntelDeliveryLegacy}
	interviewDeny := append(append(defaultDisallowedTools(), credentialBaseline...), "AskUserQuestion", "Write", "Edit", "Task", "Bash")
	// The research card's lists as they arrive: fully qualified MCP names in
	// the allow list and the deny set twice (unioned from a role baseline).
	fqAllow := []string{"Bash(*)", "Edit", "Write", "Read", "Grep", "Glob", "Task"}
	for _, name := range codeintelcontract.Names() {
		fqAllow = append(fqAllow, "mcp__"+codeintelcontract.ServerName+"__"+name)
	}
	doubledDeny := append(append(slices.Clone(researchSet), researchSet...), credentialBaseline...)
	for _, tc := range []struct {
		name       string
		qw         prompt.QueuedWork
		selection  codeIntelDeliverySelection
		autonomous bool
		wantDeny   []string
	}{
		{"research, legacy route", prompt.QueuedWork{WorkType: "research", AllowedTools: allow, DisallowedTools: researchDeny}, legacy, true, append(defaultDisallowedTools(), researchDeny...)},
		{"research, native route", prompt.QueuedWork{WorkType: "research", AllowedTools: allow, DisallowedTools: researchDeny}, native, true, append(defaultDisallowedTools(), researchDeny...)},
		{"research, deny set twice, legacy route", prompt.QueuedWork{WorkType: "research", AllowedTools: fqAllow, DisallowedTools: doubledDeny}, legacy, true, append(defaultDisallowedTools(), doubledDeny...)},
		{"research, deny set twice, native route", prompt.QueuedWork{WorkType: "research", AllowedTools: fqAllow, DisallowedTools: doubledDeny}, native, true, append(defaultDisallowedTools(), doubledDeny...)},
		{"interview, native route", prompt.QueuedWork{Mode: interview.InterviewRunMode, DisallowedTools: credentialBaseline}, native, true, interviewDeny},
		{"interview, native route, human-controlled", prompt.QueuedWork{Mode: interview.InterviewRunMode, DisallowedTools: credentialBaseline}, native, false, interviewDeny},
		{"interview, legacy route", prompt.QueuedWork{Mode: interview.InterviewRunMode, DisallowedTools: credentialBaseline}, legacy, true, interviewDeny},
		{"interview, legacy route, human-controlled", prompt.QueuedWork{Mode: interview.InterviewRunMode, DisallowedTools: credentialBaseline}, legacy, false, interviewDeny},
	} {
		for _, profile := range []struct {
			profile PermissionProfile
			level   agent.SandboxLevel
		}{{PermissionProfileWorkspaceWrite, agent.SandboxWorkspaceWrite}, {PermissionProfileAutonomous, agent.SandboxFullAccess}} {
			t.Run(tc.name+", "+string(profile.level), func(t *testing.T) {
				t.Parallel()
				qw := QueuedWork{QueuedWork: tc.qw, PermissionProfile: profile.profile}
				spec, err := translateSpecForCodeIntelDelivery(qw, caps, SpecInputs{Cwd: "/tmp/wt", Prompt: "do", Autonomous: tc.autonomous}, tc.selection, nil)
				if err != nil {
					t.Fatal(err)
				}
				if spec.SandboxLevel != profile.level || spec.PermissionConfig == nil {
					t.Fatalf("spec sandbox %q, permissions %+v", spec.SandboxLevel, spec.PermissionConfig)
				}
				if got := spec.PermissionConfig.DisallowPatterns; !slices.Equal(got, tc.wantDeny) {
					t.Fatalf("deny list = %v, want %v", got, tc.wantDeny)
				}
				plan := codexbridge.NewSpawnPlan(spec)
				if plan.DenyErr != nil {
					t.Fatal(plan.DenyErr)
				}
				if !codexbridge.ReadDenyProfileEnforced(runtime.GOOS) {
					// Fail closed where the profile is unverified: no shell.
					shellOff := map[string]any{"features": map[string]any{"shell_tool": false}}
					if got := plan.ThreadStart["config"]; !reflect.DeepEqual(got, shellOff) {
						t.Errorf("thread/start config = %#v; want the shell tool off on %s", got, runtime.GOOS)
					}
					return
				}
				// The profile id is the wire value the Codex harness selects.
				const profileID = "donmai-read-shell"
				filesystem := map[string]any{}
				for _, path := range deniedPaths {
					filesystem[path] = "none"
				}
				wantConfig := map[string]any{
					"default_permissions": profileID,
					"permissions": map[string]any{profileID: map[string]any{
						"extends": ":read-only", "network": map[string]any{"enabled": false}, "filesystem": filesystem,
					}},
				}
				for method, params := range map[string]map[string]any{"thread/start": plan.ThreadStart, "thread/resume": plan.ThreadResume} {
					if got := params["config"]; !reflect.DeepEqual(got, wantConfig) {
						t.Errorf("%s config = %#v\nwant %#v (the shell tool stays on)", method, got, wantConfig)
					}
					if got := params["permissions"]; got != profileID {
						t.Errorf("%s permissions = %v, want %s", method, got, profileID)
					}
					if got, ok := params["sandbox"]; ok {
						t.Errorf("%s sandbox = %v; Codex refuses it beside permissions", method, got)
					}
				}
				if got := plan.TurnStart["permissions"]; got != profileID {
					t.Errorf("turn/start permissions = %v, want %s", got, profileID)
				}
				if got, ok := plan.TurnStart["sandboxPolicy"]; ok {
					t.Errorf("turn/start sandboxPolicy = %#v; it would replace the profile", got)
				}
				if i := slices.IndexFunc(plan.DenyReport, func(l codexbridge.DenyTranslation) bool { return l.Pattern == "Bash" }); i < 0 || plan.DenyReport[i].Status != codexbridge.DenyApproximated {
					t.Errorf("deny report = %+v; want Bash approximated", plan.DenyReport)
				}
				bridge := codexbridge.NewApprovalBridge(spec.PermissionConfig)
				for _, req := range []codexbridge.ApprovalRequest{
					{Kind: codexbridge.ApprovalKindCommand, Command: "cat README.md", Cwd: "/tmp/wt"},
					{Kind: codexbridge.ApprovalKindCommand, Command: "git push origin main", Cwd: "/tmp/wt"},
					{Kind: codexbridge.ApprovalKindFileChange, Path: "/tmp/wt/notes.md", Cwd: "/tmp/wt"},
					{Kind: codexbridge.ApprovalKindUnknown, Cwd: "/tmp/wt"},
				} {
					if got := bridge.Evaluate(req); got.Action != codexbridge.ActionDecline {
						t.Errorf("bridge %+v = %s, want decline", req, got.Action)
					}
				}
			})
		}
	}
}
