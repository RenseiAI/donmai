package agent

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestSpecCarriesProcessOnlyCapabilityMaterializations(t *testing.T) {
	field, ok := reflect.TypeOf(Spec{}).FieldByName("CapabilityRuntimeMaterializations")
	if !ok {
		t.Fatal("Spec omits process-only capability materializations")
	}
	if got := field.Tag.Get("json"); got != "-" {
		t.Fatalf("CapabilityRuntimeMaterializations json tag = %q, want -", got)
	}
	bindingField, ok := reflect.TypeOf(CapabilityParameterBindingV1{}).FieldByName("RuntimeConfigDigest")
	if !ok || bindingField.Tag.Get("json") != "runtimeConfigDigest" {
		t.Fatalf("parameter binding runtime config digest field = %+v, present=%v", bindingField, ok)
	}
	spec := Spec{CapabilityRuntimeMaterializations: []CapabilityRuntimeMaterializationV1{{ContractVersion: CapabilityRuntimeMaterializationContractVersionV1, CapabilityID: "example/v1", Config: json.RawMessage(`{}`)}}}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "CapabilityRuntime") || strings.Contains(string(raw), "capabilityRuntime") || strings.Contains(string(raw), "example/v1") {
		t.Fatalf("process-only materialization reached Spec JSON: %s", raw)
	}
	var decoded Spec
	if err := json.Unmarshal([]byte(`{"capabilityRuntimeMaterializations":[{"capabilityId":"forged"}]}`), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.CapabilityRuntimeMaterializations) != 0 {
		t.Fatal("JSON populated process-only materialization")
	}
}

// TestSpec_RoundTrip verifies a Spec round-trips through JSON without
// data loss and that camelCase JSON tags are preserved on the wire.
func TestSpec_RoundTrip(t *testing.T) {
	t.Parallel()
	maxTurns := 25
	in := Spec{
		Prompt:         "do work",
		Cwd:            "/tmp/wt",
		Env:            map[string]string{"FOO": "bar"},
		Autonomous:     true,
		SandboxEnabled: true,
		SandboxLevel:   SandboxWorkspaceWrite,
		AllowedTools:   []string{"Bash(pnpm:*)"},
		DisallowedTools: []string{
			"AskUserQuestion",
		},
		MCPServers: []MCPServerConfig{{
			Name:    "af_linear",
			Command: "pnpm",
			Args:    []string{"af-linear"},
			Env:     map[string]string{"LINEAR_API_KEY": "x"},
		}},
		MCPToolNames:       []string{"mcp__af_linear__af_linear_get_issue"},
		MaxTurns:           &maxTurns,
		Model:              "claude-sonnet-4-5",
		Effort:             EffortHigh,
		BaseInstructions:   "be careful",
		SystemPromptAppend: "extra rules",
		PermissionConfig: &PermissionConfig{
			AllowPatterns:    []string{"Bash(git:*)"},
			DisallowPatterns: []string{"Bash(rm:*)"},
			DefaultDecision:  "prompt",
		},
		CodeIntelEnforcement: &CodeIntelEnforcement{
			EnforceUsage:         true,
			FallbackAfterAttempt: true,
		},
		ProviderConfig:   map[string]any{"speed": "fast"},
		SubAgentProvider: ProviderClaude,
	}
	bytes, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	wire := string(bytes)
	for _, want := range []string{
		`"prompt":"do work"`,
		`"sandboxLevel":"workspace-write"`,
		`"mcpStdioServers"`,
		`"mcpToolNames"`,
		`"maxTurns":25`,
		`"baseInstructions":"be careful"`,
		`"systemPromptAppend":"extra rules"`,
		`"permissionConfig"`,
		`"codeIntelligenceEnforcement"`,
		`"providerConfig"`,
		`"subAgentProvider":"claude"`,
	} {
		if !strings.Contains(wire, want) {
			t.Errorf("wire missing %s\nwire=%s", want, wire)
		}
	}

	var out Spec
	if err := json.Unmarshal(bytes, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round-trip mismatch:\nin =%+v\nout=%+v", in, out)
	}
}

// TestSpec_StartInBypassWire pins the Spec wire shape of StartInBypass:
// "startInBypass":true round-trips when set, and false leaves the wire
// byte-identical to a Spec that predates the field.
func TestSpec_StartInBypassWire(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		in       Spec
		wantWire bool
	}{
		{name: "set", in: Spec{Prompt: "p", StartInBypass: true}, wantWire: true},
		{name: "unset", in: Spec{Prompt: "p"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw, err := json.Marshal(tc.in)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if got := strings.Contains(string(raw), `"startInBypass":true`); got != tc.wantWire {
				t.Fatalf("startInBypass on wire = %v, want %v: %s", got, tc.wantWire, raw)
			}
			if !tc.wantWire && strings.Contains(string(raw), "startInBypass") {
				t.Fatalf("unset field reached the wire: %s", raw)
			}
			var out Spec
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if out.StartInBypass != tc.in.StartInBypass {
				t.Fatalf("round-trip StartInBypass = %v, want %v", out.StartInBypass, tc.in.StartInBypass)
			}
		})
	}
}

// TestCapabilities_RoundTrip verifies camelCase JSON tags on
// Capabilities (the values readers see on QueuedWork.resolvedProfile).
func TestCapabilities_RoundTrip(t *testing.T) {
	t.Parallel()
	in := Capabilities{
		SupportsMessageInjection:            false, // v0.5.0 Claude
		SupportsSessionResume:               true,
		SupportsToolPlugins:                 true,
		NeedsBaseInstructions:               true,
		NeedsPermissionConfig:               true,
		SupportsCodeIntelligenceEnforcement: false,
		EmitsSubagentEvents:                 true,
		SupportsReasoningEffort:             true,
		ToolPermissionFormat:                "claude",
		HumanLabel:                          "Claude",
	}
	bytes, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	wire := string(bytes)
	for _, want := range []string{
		`"supportsMessageInjection":false`,
		`"supportsSessionResume":true`,
		`"supportsToolPlugins":true`,
		`"needsBaseInstructions":true`,
		`"needsPermissionConfig":true`,
		`"emitsSubagentEvents":true`,
		`"supportsReasoningEffort":true`,
		`"toolPermissionFormat":"claude"`,
		`"humanLabel":"Claude"`,
	} {
		if !strings.Contains(wire, want) {
			t.Errorf("wire missing %s\nwire=%s", want, wire)
		}
	}

	var out Capabilities
	if err := json.Unmarshal(bytes, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round-trip mismatch:\nin =%+v\nout=%+v", in, out)
	}
}

// TestCapabilities_OmitEmpty verifies that a zero-value Capabilities
// only emits the two non-omitempty flags. Important for keeping the
// wire compact.
func TestCapabilities_OmitEmpty(t *testing.T) {
	t.Parallel()
	bytes, err := json.Marshal(Capabilities{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(bytes)
	want := `{"supportsMessageInjection":false,"supportsSessionResume":false,"emitsSubagentEvents":false}`
	if got != want {
		t.Fatalf("zero-value wire mismatch:\nwant=%s\ngot =%s", want, got)
	}
}

// TestResult_RoundTrip verifies the full agent.Result wire shape
// (camelCase, embedded reports).
func TestResult_RoundTrip(t *testing.T) {
	t.Parallel()
	in := Result{
		Status:            "completed",
		ProviderName:      ProviderClaude,
		ProviderSessionID: "sess-123",
		WorktreePath:      "/tmp/wt/ENG-1",
		PullRequestURL:    "https://github.com/x/y/pull/1",
		CommitSHA:         "abc123",
		Summary:           "did the thing",
		WorkResult:        "passed",
		Resumable:         true,
		ResumeCheckpoint:  &ResumeCheckpoint{Branch: "wip/sess-123", CommitSHA: "def456"},
		Cost: &CostData{
			InputTokens:  100,
			OutputTokens: 50,
			TotalCostUsd: 0.125,
			NumTurns:     3,
		},
		FailureMode: "",
		BackstopReport: &BackstopReport{
			Triggered:      true,
			Pushed:         true,
			PRCreated:      true,
			PRURL:          "https://github.com/x/y/pull/2",
			UnfilledFields: []string{"work_result"},
			Diagnostics:    "branch had unpushed commits",
		},
		QualityReport: &QualityReport{
			BaselineCaptured: true,
			TestDelta:        -1,
			TypeDelta:        0,
			LintDelta:        0,
			BlockedPromotion: false,
		},
	}
	bytes, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	wire := string(bytes)
	for _, want := range []string{
		`"status":"completed"`,
		`"providerName":"claude"`,
		`"providerSessionId":"sess-123"`,
		`"worktreePath":"/tmp/wt/ENG-1"`,
		`"pullRequestUrl":"https://github.com/x/y/pull/1"`,
		`"commitSha":"abc123"`,
		`"workResult":"passed"`,
		`"resumable":true`,
		`"resumeCheckpoint":{"branch":"wip/sess-123","commitSha":"def456"}`,
		`"backstopReport"`,
		`"qualityReport"`,
		`"unfilledFields":["work_result"]`,
		`"prCreated":true`,
		`"prUrl":"https://github.com/x/y/pull/2"`,
		`"baselineCaptured":true`,
		`"testDelta":-1`,
		`"blockedPromotion":false`,
	} {
		if !strings.Contains(wire, want) {
			t.Errorf("wire missing %s\nwire=%s", want, wire)
		}
	}

	var out Result
	if err := json.Unmarshal(bytes, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round-trip mismatch:\nin =%+v\nout=%+v", in, out)
	}
}

func TestValidatePullRequestFact(t *testing.T) {
	t.Parallel()
	valid := PullRequestFact{
		Provider: "github", Number: 42, Repository: "RenseiAI/donmai",
		URL: "https://github.com/RenseiAI/donmai/pull/42", BaseBranch: "main", HeadBranch: "agent/test-fact",
	}
	for name, mutate := range map[string]func(*PullRequestFact){
		"valid":                        func(*PullRequestFact) {},
		"unknown provider":             func(f *PullRequestFact) { f.Provider = "gitlab" },
		"zero number":                  func(f *PullRequestFact) { f.Number = 0 },
		"missing repository":           func(f *PullRequestFact) { f.Repository = "" },
		"missing base branch":          func(f *PullRequestFact) { f.BaseBranch = "" },
		"missing head branch":          func(f *PullRequestFact) { f.HeadBranch = "" },
		"URL mismatches number":        func(f *PullRequestFact) { f.URL = "https://github.com/RenseiAI/donmai/pull/43" },
		"URL carries query":            func(f *PullRequestFact) { f.URL += "?tab=files" },
		"URL has untrusted whitespace": func(f *PullRequestFact) { f.URL = " " + f.URL },
	} {
		t.Run(name, func(t *testing.T) {
			fact := valid
			mutate(&fact)
			err := ValidatePullRequestFact(fact)
			if name == "valid" && err != nil {
				t.Fatalf("ValidatePullRequestFact(valid): %v", err)
			}
			if name != "valid" && err == nil {
				t.Fatalf("ValidatePullRequestFact(%+v) = nil, want error", fact)
			}
		})
	}
}

// TestIsSupported is a table-driven check on the named-capability gate.
func TestIsSupported(t *testing.T) {
	t.Parallel()
	caps := Capabilities{
		SupportsMessageInjection:            true,
		SupportsSessionResume:               true,
		SupportsToolPlugins:                 true,
		NeedsBaseInstructions:               true,
		NeedsPermissionConfig:               true,
		SupportsCodeIntelligenceEnforcement: true,
		EmitsSubagentEvents:                 true,
		SupportsReasoningEffort:             true,
		ToolPermissionFormat:                "claude",
	}
	tests := []struct {
		name string
		cap  Capability
		caps Capabilities
		want bool
	}{
		{"injection-true", CapMessageInjection, caps, true},
		{"injection-false", CapMessageInjection, Capabilities{}, false},
		{"resume-true", CapSessionResume, caps, true},
		{"toolplugins", CapToolPlugins, caps, true},
		{"baseinstructions", CapBaseInstructions, caps, true},
		{"permissionconfig", CapPermissionConfig, caps, true},
		{"codeintel", CapCodeIntelEnforcement, caps, true},
		{"subagent", CapSubagentEvents, caps, true},
		{"effort", CapReasoningEffort, caps, true},
		{"tool-perm-claude-explicit", CapToolPermissionFormatClaude, caps, true},
		{"tool-perm-claude-empty-default", CapToolPermissionFormatClaude, Capabilities{}, true},
		{"tool-perm-claude-codex", CapToolPermissionFormatClaude, Capabilities{ToolPermissionFormat: "codex"}, false},
		{"turn-input-context-true", CapTurnInputContext, Capabilities{SupportsTurnInputContext: true}, true},
		{"turn-input-context-false", CapTurnInputContext, Capabilities{}, false},
		{"service-speed-true", CapServiceSpeed, Capabilities{SupportsServiceSpeed: true}, true},
		{"service-speed-false", CapServiceSpeed, caps, false},
		{"unknown-capability", Capability("nonexistent"), caps, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := IsSupported(tt.caps, tt.cap); got != tt.want {
				t.Errorf("IsSupported(%v, %q) = %v, want %v", tt.caps, tt.cap, got, tt.want)
			}
		})
	}
}

// TestEffortLevelKnown pins the effort ladder: every tier a model API
// exposes — max included — is a known level, and the empty value (not
// configured) or a foreign string is not.
func TestEffortLevelKnown(t *testing.T) {
	t.Parallel()
	cases := []struct {
		level EffortLevel
		want  bool
	}{
		{EffortLow, true},
		{EffortMedium, true},
		{EffortHigh, true},
		{EffortXHigh, true},
		{EffortMax, true},
		{"", false},
		{"minimal", false},
		{"MAX", false},
	}
	for _, tc := range cases {
		if got := tc.level.Known(); got != tc.want {
			t.Errorf("EffortLevel(%q).Known() = %v, want %v", tc.level, got, tc.want)
		}
	}
	levels := EffortLevels()
	if len(levels) != 5 || levels[len(levels)-1] != EffortMax {
		t.Errorf("EffortLevels() = %v, want low..max with max last", levels)
	}
}

// TestEnumValues guards the wire shape of the public enums against
// accidental rename.
func TestEnumValues(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		string(ProviderClaude):        "claude",
		string(ProviderCodex):         "codex",
		string(ProviderStub):          "stub",
		string(SandboxReadOnly):       "read-only",
		string(SandboxWorkspaceWrite): "workspace-write",
		string(SandboxFullAccess):     "full-access",
		string(EffortLow):             "low",
		string(EffortXHigh):           "xhigh",
		string(EffortMax):             "max",
		string(EventInit):             "init",
		string(EventAssistantText):    "assistant_text",
		string(EventToolUse):          "tool_use",
		string(EventResult):           "result",
		string(EventError):            "error",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("enum value %q != %q", got, want)
		}
	}
}

// TestTurnManifestFindingsWireTriState pins the findings key's three wire
// states through a decode/encode round trip: an explicit `[]` re-encodes as
// `"findings":[]` (known empty), an absent key and every non-array value
// (null, a string, an object) re-encode with the key omitted (unknown), and a
// list re-encodes as the list.
func TestTurnManifestFindingsWireTriState(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		findings string // "" omits the key
		members  string // raw object members replacing the findings member
		wantNil  bool
		want     string // expected encoded findings member; "" = key absent
	}{
		{name: "explicit empty", findings: `[]`, want: `"findings":[]`},
		{name: "explicit empty with whitespace", findings: "[\n ]", want: `"findings":[]`},
		{name: "absent", findings: "", wantNil: true},
		{name: "null", findings: `null`, wantNil: true},
		{name: "string", findings: `"none"`, wantNil: true},
		{name: "object", findings: `{"id":"B1"}`, wantNil: true},
		{name: "number", findings: `0`, wantNil: true},
		{name: "list", findings: `[{"id":"B1","title":"t"}]`, want: `"findings":[{"id":"B1","title":"t"}]`},
		// Only the exact-case key is read; encoding/json would otherwise
		// fold "Findings" onto the field and overwrite the canonical value.
		{name: "case variant cannot replace canonical null", members: `"findings":null,"Findings":[]`, wantNil: true},
		{name: "case variant cannot erase canonical list", members: `"findings":[{"id":"B1","title":"t"}],"Findings":[]`, want: `"findings":[{"id":"B1","title":"t"}]`},
		{name: "case variant alone is absent", members: `"Findings":[]`, wantNil: true},
		{name: "case variant before canonical is ignored", members: `"FINDINGS":[{"id":"B9"}],"findings":[]`, want: `"findings":[]`},
		{name: "duplicate exact-case key: last wins", members: `"findings":[{"id":"B1"}],"findings":[]`, want: `"findings":[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := `{"schemaVersion":1,"verdict":"passed"}`
			switch {
			case tc.members != "":
				raw = `{"schemaVersion":1,"verdict":"passed",` + tc.members + `}`
			case tc.findings != "":
				raw = `{"schemaVersion":1,"verdict":"passed","findings":` + tc.findings + `}`
			}
			var m TurnManifest
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				t.Fatalf("decode %s: %v", raw, err)
			}
			if (m.Findings == nil) != tc.wantNil {
				t.Fatalf("decoded findings %#v: nil=%v, want nil=%v", m.Findings, m.Findings == nil, tc.wantNil)
			}
			out, err := json.Marshal(m)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			if tc.want == "" {
				if strings.Contains(string(out), `"findings"`) {
					t.Fatalf("encoded manifest %s carries a findings key; want it absent", out)
				}
				return
			}
			if !strings.Contains(string(out), tc.want) {
				t.Fatalf("encoded manifest %s; want it to contain %s", out, tc.want)
			}
		})
	}
}

// TestTurnManifestUnmarshalKeepsOtherFields pins that the exact-key findings
// decode leaves every other field on the standard decoding rules, a JSON null
// is a no-op, and a malformed object still errors.
func TestTurnManifestUnmarshalKeepsOtherFields(t *testing.T) {
	t.Parallel()
	var m TurnManifest
	raw := `{"schemaVersion":1,"verdict":"failed","Summary":"s","reviewVerdict":"REQUEST_CHANGES","repositories":[{"name":"r"}],"findings":[{"id":"B1"}]}`
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if m.SchemaVersion != 1 || m.Verdict != "failed" || m.Summary != "s" || m.ReviewVerdict != "REQUEST_CHANGES" ||
		m.Repositories == nil || len(*m.Repositories) != 1 || len(m.Findings) != 1 || m.Findings[0].ID != "B1" {
		t.Fatalf("decoded manifest %+v lost a field", m)
	}
	if err := json.Unmarshal([]byte(`null`), &m); err != nil || m.Verdict != "failed" {
		t.Fatalf("null decode: err=%v manifest=%+v; want a no-op", err, m)
	}
	if err := json.Unmarshal([]byte(`{"schemaVersion":"one"}`), &m); err == nil {
		t.Fatal("a wrongly typed schemaVersion decoded without error")
	}
}

func TestCacheWriteSplit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                 string
		total, fiveMin, hour int64
		want5m, want1h       int64
	}{
		{"sums correctly", 248, 148, 100, 148, 100},
		{"sums short", 248, 100, 100, 0, 0},
		{"sums over", 248, 200, 100, 0, 0},
		{"negative part", 248, 348, -100, 0, 0},
		{"negative total", -1, 0, 0, 0, 0},
		{"absent split", 248, 0, 0, 0, 0},
		{"nothing reported", 0, 0, 0, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got5m, got1h := CacheWriteSplit(tt.total, tt.fiveMin, tt.hour)
			if got5m != tt.want5m || got1h != tt.want1h {
				t.Fatalf("CacheWriteSplit(%d, %d, %d) = %d, %d; want %d, %d", tt.total, tt.fiveMin, tt.hour, got5m, got1h, tt.want5m, tt.want1h)
			}
		})
	}
}
