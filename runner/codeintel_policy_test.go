package runner

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/codeintelcontract"
	"github.com/RenseiAI/donmai/internal/interview"
	"github.com/RenseiAI/donmai/prompt"
	claudeprovider "github.com/RenseiAI/donmai/provider/harness/claude"
	codexprovider "github.com/RenseiAI/donmai/provider/harness/codex"
	museprovider "github.com/RenseiAI/donmai/provider/harness/muse"
	ollamaprovider "github.com/RenseiAI/donmai/provider/harness/ollama"
	piprovider "github.com/RenseiAI/donmai/provider/harness/pi"
)

func nativePolicySelection() codeIntelDeliverySelection {
	return codeIntelDeliverySelection{Route: codeIntelDeliveryNative, Tools: []string{codeintelcontract.ToolGetRepoMap, codeintelcontract.ToolSearchSymbols}}
}

func TestTranslateSpecForCodeIntelDeliveryProjectsDefaultOrExplicitAuthority(t *testing.T) {
	t.Parallel()
	caps := agent.Capabilities{AcceptsAllowedToolsList: true, NeedsPermissionConfig: true}
	selection := nativePolicySelection()
	projected, err := translateSpecForCodeIntelDelivery(QueuedWork{}, caps, SpecInputs{Autonomous: true}, selection, nil)
	if err != nil {
		t.Fatal(err)
	}
	if projected.AllowedTools != nil {
		t.Fatalf("native route without a configured list conjured an allow list: %v", projected.AllowedTools)
	}
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{AllowedTools: []string{"Read", "Bash(git:*)"}}}
	explicit, err := translateSpecForCodeIntelDelivery(qw, caps, SpecInputs{Autonomous: true}, selection, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(explicit.AllowedTools, qw.AllowedTools) {
		t.Fatalf("explicit allowlist widened: got=%v want=%v", explicit.AllowedTools, qw.AllowedTools)
	}
}

func TestTranslateSpecForCodeIntelDeliveryRejectsNoncanonicalSelectionOrder(t *testing.T) {
	t.Parallel()
	selection := codeIntelDeliverySelection{Route: codeIntelDeliveryNative, Tools: []string{codeintelcontract.ToolSearchSymbols, codeintelcontract.ToolGetRepoMap}}
	if _, err := translateSpecForCodeIntelDelivery(QueuedWork{}, agent.Capabilities{AcceptsAllowedToolsList: true}, SpecInputs{Autonomous: true}, selection, nil); err == nil {
		t.Fatal("reversed selected surface was silently reordered")
	}
}

func TestTranslateSpecForCodeIntelDeliveryKeepsCanonicalInputAndConjuresNoAllowList(t *testing.T) {
	t.Parallel()
	selection := codeIntelDeliverySelection{Route: codeIntelDeliveryNative, Tools: []string{codeintelcontract.ToolSearchCode, codeintelcontract.ToolSearchSymbols}}
	wantInput := append([]string(nil), selection.Tools...)
	spec, err := translateSpecForCodeIntelDelivery(QueuedWork{}, agent.Capabilities{AcceptsAllowedToolsList: true}, SpecInputs{Autonomous: true}, selection, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(selection.Tools, wantInput) {
		t.Fatalf("canonical authority input mutated: got=%v want=%v", selection.Tools, wantInput)
	}
	if spec.AllowedTools != nil {
		t.Fatalf("native selection widened into an allow list: %v", spec.AllowedTools)
	}
}

func TestTranslateSpecForCodeIntelDeliveryNormalizesAliasesAndRejectsTypos(t *testing.T) {
	t.Parallel()
	caps := agent.Capabilities{AcceptsAllowedToolsList: true}
	selection := nativePolicySelection()
	fq := "mcp__" + codeintelcontract.ServerName + "__" + codeintelcontract.ToolSearchSymbols
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{AllowedTools: []string{fq, "Read"}, DisallowedTools: []string{"Bash(env)", fq}}}
	spec, err := translateSpecForCodeIntelDelivery(qw, caps, SpecInputs{Autonomous: true}, selection, []string{"Read(/tmp/private)", fq})
	if err != nil {
		t.Fatal(err)
	}
	if spec.AllowedTools[0] != codeintelcontract.ToolSearchSymbols {
		t.Fatalf("allowed alias not normalized: %v", spec.AllowedTools)
	}
	wantTail := []string{"Bash(env)", codeintelcontract.ToolSearchSymbols, "Read(/tmp/private)", codeintelcontract.ToolSearchSymbols}
	if !reflect.DeepEqual(spec.DisallowedTools[len(spec.DisallowedTools)-len(wantTail):], wantTail) {
		t.Fatalf("disallow normalization/order=%v want tail=%v", spec.DisallowedTools, wantTail)
	}
	for _, raw := range []string{"mcp__other__" + codeintelcontract.ToolSearchSymbols, "af_code_unknown", "AF_CODE_SEARCH_SYMBOLS", " " + codeintelcontract.ToolSearchSymbols, codeintelcontract.ToolSearchSymbols + "(*)"} {
		bad := QueuedWork{QueuedWork: prompt.QueuedWork{AllowedTools: []string{raw}}}
		if _, err := translateSpecForCodeIntelDelivery(bad, caps, SpecInputs{Autonomous: true}, selection, nil); err == nil {
			t.Errorf("native policy pattern %q was accepted", raw)
		}
	}
}

func TestTranslateSpecForCodeIntelDeliveryPreservesLegacyMCPAndInteractive(t *testing.T) {
	t.Parallel()
	caps := agent.Capabilities{AcceptsAllowedToolsList: true}
	ci := &prompt.CodeIntelWork{Tools: []string{codeintelcontract.ToolGetRepoMap}}
	for _, test := range []struct {
		name      string
		qw        QueuedWork
		in        SpecInputs
		selection codeIntelDeliverySelection
	}{
		{name: "legacy", qw: QueuedWork{}, in: SpecInputs{Autonomous: true}, selection: codeIntelDeliverySelection{Route: codeIntelDeliveryLegacy}},
		{name: "mcp", qw: QueuedWork{QueuedWork: prompt.QueuedWork{CodeIntel: ci}}, in: SpecInputs{Autonomous: true}, selection: codeIntelDeliverySelection{Route: codeIntelDeliveryMCP}},
		{name: "interactive native remains fieldless", qw: QueuedWork{QueuedWork: prompt.QueuedWork{Mode: prompt.InteractiveRunMode, CodeIntel: ci}}, in: SpecInputs{}, selection: nativePolicySelection()},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			legacyInput := test.in
			legacyInput.CodeIntelDeliveryRoute = test.selection.Route
			want := translateSpec(test.qw, caps, legacyInput)
			got, err := translateSpecForCodeIntelDelivery(test.qw, caps, test.in, test.selection, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("checked wrapper changed legacy Spec:\nwant=%+v\ngot=%+v", want, got)
			}
		})
	}
}

func TestTranslateSpecForCodeIntelDeliveryDetachesInputs(t *testing.T) {
	t.Parallel()
	fq := "mcp__" + codeintelcontract.ServerName + "__" + codeintelcontract.ToolSearchSymbols
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{AllowedTools: []string{fq}}}
	selection := nativePolicySelection()
	spec, err := translateSpecForCodeIntelDelivery(qw, agent.Capabilities{AcceptsAllowedToolsList: true}, SpecInputs{Autonomous: true}, selection, nil)
	if err != nil {
		t.Fatal(err)
	}
	qw.AllowedTools[0] = "mutated"
	selection.Tools[0] = "mutated"
	if spec.AllowedTools[0] != codeintelcontract.ToolSearchSymbols {
		t.Fatalf("Spec aliases queued work or selection: %v", spec.AllowedTools)
	}
	spec.AllowedTools[0] = "spec-mutated"
	if qw.AllowedTools[0] != "mutated" {
		t.Fatal("Spec mutation reached queued work")
	}
}

func TestRequirePreparedNativeCodeIntelPolicyUsesExactValueFreeComparison(t *testing.T) {
	t.Parallel()
	base := agent.Spec{AllowedTools: []string{"Read", codeintelcontract.ToolSearchSymbols}, DisallowedTools: []string{"Bash(env)"}, PermissionConfig: &agent.PermissionConfig{AllowPatterns: []string{"^af_code_"}, DisallowPatterns: []string{"unknown$"}, DefaultDecision: "deny"}}
	if err := requirePreparedNativeCodeIntelPolicy(base, base); err != nil {
		t.Fatalf("equal policy refused: %v", err)
	}
	mutations := []agent.Spec{
		{AllowedTools: []string{codeintelcontract.ToolSearchSymbols, "Read"}, DisallowedTools: base.DisallowedTools, PermissionConfig: base.PermissionConfig},
		{AllowedTools: base.AllowedTools, DisallowedTools: []string{"Bash(env)", "Bash(env)"}, PermissionConfig: base.PermissionConfig},
		{AllowedTools: base.AllowedTools, DisallowedTools: base.DisallowedTools, PermissionConfig: &agent.PermissionConfig{AllowPatterns: []string{"^af_code_"}, DisallowPatterns: []string{"unknown$"}, DefaultDecision: "allow"}},
	}
	for _, actual := range mutations {
		err := requirePreparedNativeCodeIntelPolicy(actual, base)
		var mismatch *nativeCodeIntelPolicyAuthorityMismatchError
		if !errors.As(err, &mismatch) {
			t.Fatalf("mismatch error=%T %v", err, err)
		}
		if strings.Contains(err.Error(), "Read") || strings.Contains(err.Error(), "Bash") || strings.Contains(err.Error(), "af_code") {
			t.Fatalf("mismatch error leaked policy value: %q", err)
		}
	}
	empty := base
	empty.AllowedTools = []string{}
	nilAllowed := base
	nilAllowed.AllowedTools = nil
	if err := requirePreparedNativeCodeIntelPolicy(empty, nilAllowed); err == nil {
		t.Fatal("nil and nonnil-empty policies compared equal")
	}
	snapshot := snapshotNativeCodeIntelPolicy(base)
	base.AllowedTools[0] = "mutated"
	base.PermissionConfig.AllowPatterns[0] = "mutated"
	if snapshot.AllowedTools[0] == "mutated" || snapshot.PermissionConfig.AllowPatterns[0] == "mutated" {
		t.Fatal("policy snapshot aliases source")
	}
}

// interviewPolicyHarnesses are the real capabilities of the two harnesses that
// enforce through PermissionConfig instead of the flat deny list, and of three
// that keep the flat list: Claude (takes the flat list), Pi (takes the flat
// list and also declares PermissionConfig) and Ollama (declares neither). Only
// the first two satisfy both halves of the capability condition.
func interviewPolicyHarnesses() []struct {
	name             string
	caps             agent.Capabilities
	permissionConfig bool
} {
	return []struct {
		name             string
		caps             agent.Capabilities
		permissionConfig bool
	}{
		{"codex", (&codexprovider.Provider{}).Capabilities(), true},
		{"muse", (&museprovider.Provider{}).Capabilities(), true},
		{"claude", (&claudeprovider.Provider{}).Capabilities(), false},
		{"pi", (&piprovider.Provider{}).Capabilities(), false},
		{"ollama", (&ollamaprovider.Provider{}).Capabilities(), false},
	}
}

// TestTranslateSpecForCodeIntelDeliveryInterviewDeniesReachPermissionConfig:
// the translation path a human-controlled session (native route) or any
// session on another route takes adds the interview denies after the
// additional denies. On a harness that enforces through PermissionConfig they
// reach PermissionConfig.DisallowPatterns in order (runner defaults, the
// work's own denies, the additional denies, the interview denies); on a
// flat-list harness they stay in the flat list and PermissionConfig stays
// unset. A session that is not an interview gets no interview deny.
func TestTranslateSpecForCodeIntelDeliveryInterviewDeniesReachPermissionConfig(t *testing.T) {
	t.Parallel()
	workDeny := []string{"Bash(git push:*)"}
	additional := []string{"Read(/tmp/private)"}
	interviewDeny := []string{"AskUserQuestion", "Write", "Edit", "Task", "Bash"}
	for _, harness := range interviewPolicyHarnesses() {
		for _, reach := range []struct {
			name       string
			selection  codeIntelDeliverySelection
			autonomous bool
		}{
			{"native route, human-controlled", nativePolicySelection(), false},
			{"legacy route, autonomous", codeIntelDeliverySelection{Route: codeIntelDeliveryLegacy}, true},
			{"legacy route, human-controlled", codeIntelDeliverySelection{Route: codeIntelDeliveryLegacy}, false},
		} {
			for _, session := range []struct {
				mode      string
				interview bool
			}{{interview.InterviewRunMode, true}, {"", false}} {
				name := harness.name + ", " + reach.name + ", interview"
				if !session.interview {
					name = harness.name + ", " + reach.name + ", not an interview"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					qw := QueuedWork{QueuedWork: prompt.QueuedWork{Mode: session.mode, DisallowedTools: workDeny}}
					spec, err := translateSpecForCodeIntelDelivery(qw, harness.caps, SpecInputs{Autonomous: reach.autonomous}, reach.selection, additional)
					if err != nil {
						t.Fatal(err)
					}
					want := slices.Concat(defaultDisallowedTools(), workDeny, additional)
					if session.interview {
						want = append(want, interviewDeny...)
					}
					if !harness.permissionConfig {
						if spec.PermissionConfig != nil {
							t.Fatalf("flat-list harness got PermissionConfig %+v", spec.PermissionConfig)
						}
						if !slices.Equal(spec.DisallowedTools, want) {
							t.Fatalf("DisallowedTools = %v, want %v", spec.DisallowedTools, want)
						}
						return
					}
					if spec.PermissionConfig == nil {
						t.Fatal("PermissionConfig is nil")
					}
					if got := spec.PermissionConfig.DisallowPatterns; !slices.Equal(got, want) {
						t.Fatalf("DisallowPatterns = %v, want %v", got, want)
					}
				})
			}
		}
	}
}

// TestTranslateSpecForCodeIntelDeliveryInterviewDeniesMatchAcrossPaths: the
// same interview work gets the same deny list from both translation paths,
// the native-policy path (native route, autonomous) and the other one
// (human-controlled, or another route).
func TestTranslateSpecForCodeIntelDeliveryInterviewDeniesMatchAcrossPaths(t *testing.T) {
	t.Parallel()
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{Mode: interview.InterviewRunMode, DisallowedTools: []string{"Bash(rm:*)"}}}
	additional := []string{"WebFetch", "Read(/tmp/private)"}
	denies := func(spec agent.Spec, permissionConfig bool) []string {
		if !permissionConfig {
			return spec.DisallowedTools
		}
		if spec.PermissionConfig == nil {
			return nil
		}
		return spec.PermissionConfig.DisallowPatterns
	}
	for _, harness := range interviewPolicyHarnesses() {
		t.Run(harness.name, func(t *testing.T) {
			t.Parallel()
			native, err := translateSpecForCodeIntelDelivery(qw, harness.caps, SpecInputs{Autonomous: true}, nativePolicySelection(), additional)
			if err != nil {
				t.Fatal(err)
			}
			want := denies(native, harness.permissionConfig)
			if !slices.Contains(want, "Bash") {
				t.Fatalf("native-policy path deny list %v lacks the interview denies", want)
			}
			for _, other := range []struct {
				name       string
				selection  codeIntelDeliverySelection
				autonomous bool
			}{
				{"native route, human-controlled", nativePolicySelection(), false},
				{"legacy route", codeIntelDeliverySelection{Route: codeIntelDeliveryLegacy}, true},
			} {
				spec, err := translateSpecForCodeIntelDelivery(qw, harness.caps, SpecInputs{Autonomous: other.autonomous}, other.selection, additional)
				if err != nil {
					t.Fatal(err)
				}
				if got := denies(spec, harness.permissionConfig); !slices.Equal(got, want) {
					t.Errorf("%s deny list = %v, native-policy path = %v", other.name, got, want)
				}
			}
		})
	}
}

// TestTranslateSpecForCodeIntelDeliveryEmptyTailLeavesPermissionConfig: on
// the first translation path, a session that is not an interview and carries
// no additional denies has an empty deny tail, and the Spec keeps exactly the
// PermissionConfig translateSpec produced. An interactive session gets no
// runner default denies, so on Codex that PermissionConfig is nil, and an empty
// one must not appear from nowhere.
func TestTranslateSpecForCodeIntelDeliveryEmptyTailLeavesPermissionConfig(t *testing.T) {
	t.Parallel()
	caps := (&codexprovider.Provider{}).Capabilities()
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{Mode: prompt.InteractiveRunMode}}
	for _, selection := range []codeIntelDeliverySelection{nativePolicySelection(), {Route: codeIntelDeliveryLegacy}} {
		in := SpecInputs{Autonomous: false}
		legacyInput := in
		legacyInput.CodeIntelDeliveryRoute = selection.Route
		want := translateSpec(qw, caps, legacyInput)
		if want.PermissionConfig != nil {
			t.Fatalf("translateSpec PermissionConfig = %+v; this row needs a session it leaves nil", want.PermissionConfig)
		}
		got, err := translateSpecForCodeIntelDelivery(qw, caps, in, selection, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.PermissionConfig, want.PermissionConfig) || !reflect.DeepEqual(got.DisallowedTools, want.DisallowedTools) {
			t.Fatalf("route %v: PermissionConfig = %+v, DisallowedTools = %v; want %+v, %v", selection.Route, got.PermissionConfig, got.DisallowedTools, want.PermissionConfig, want.DisallowedTools)
		}
	}
}

// TestMuseInterviewSessionBridgeDeclinesCommandsAndFileAccess carries a Muse
// interview Spec from the path a human-controlled session takes into the Muse
// approval bridge: the bare Bash deny declines every command, the bare Write
// and Edit denies decline every file access the bridge is asked about, and
// the other names match only a target spelled exactly like them.
func TestMuseInterviewSessionBridgeDeclinesCommandsAndFileAccess(t *testing.T) {
	t.Parallel()
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{Mode: interview.InterviewRunMode}}
	spec, err := translateSpecForCodeIntelDelivery(qw, (&museprovider.Provider{}).Capabilities(), SpecInputs{Autonomous: false}, nativePolicySelection(), nil)
	if err != nil {
		t.Fatal(err)
	}
	bridge := museprovider.NewApprovalBridge(spec.PermissionConfig)
	for _, tc := range []struct {
		req  museprovider.ApprovalRequest
		want museprovider.ApprovalAction
	}{
		{museprovider.ApprovalRequest{Kind: museprovider.ApprovalKindCommand, Command: "cat README.md"}, museprovider.ActionDecline},
		{museprovider.ApprovalRequest{Kind: museprovider.ApprovalKindFileAccess, Path: "/w/README.md"}, museprovider.ActionDecline},
		{museprovider.ApprovalRequest{Kind: museprovider.ApprovalKindTool, Target: "Task"}, museprovider.ActionDecline},
		{museprovider.ApprovalRequest{Kind: museprovider.ApprovalKindTool, Target: "AskUserQuestion"}, museprovider.ActionDecline},
		{museprovider.ApprovalRequest{Kind: museprovider.ApprovalKindTool, Target: "TaskList"}, museprovider.ActionAllow},
	} {
		if got := bridge.Evaluate(tc.req); got.Action != tc.want {
			t.Errorf("bridge %+v = %s (%s), want %s", tc.req, got.Action, got.Reason, tc.want)
		}
	}
}
