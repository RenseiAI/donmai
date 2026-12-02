package agent_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/claude"
	"github.com/RenseiAI/donmai/provider/harness/codex"
	"github.com/RenseiAI/donmai/provider/harness/gemini"
	"github.com/RenseiAI/donmai/provider/harness/muse"
	"github.com/RenseiAI/donmai/provider/harness/ollama"
	"github.com/RenseiAI/donmai/provider/harness/opencode"
	"github.com/RenseiAI/donmai/provider/harness/pi"
	"github.com/RenseiAI/donmai/provider/harness/shell"
	"github.com/RenseiAI/donmai/provider/harness/stub"
)

var allPolicySwitches = []agent.PolicySwitch{
	agent.SwitchHeadlessSessions, agent.SwitchCompletionLane, agent.SwitchBackgroundUse,
	agent.SwitchCacheKeepalive, agent.SwitchCrossAccountMove, agent.SwitchTranscriptSynthesis,
	agent.SwitchWakeInject, agent.SwitchHookContext, agent.SwitchAppend, agent.SwitchLeanTrim,
	agent.SwitchLeanProfile, agent.SwitchCapture, agent.SwitchIdleExploration,
	agent.SwitchReplayOnLogin, agent.SwitchProgramRouting, agent.SwitchHostedLogin,
	agent.SwitchManagedSubscription, agent.SwitchGatewayPassthrough,
}

func policyBlock(t *testing.T, switches map[string]string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"contractVersion": agent.ProviderPolicyVersion,
		"digest":          "d1",
		"provider":        "anthropic",
		"harness":         "claude",
		"loginType":       "subscription",
		"switches":        switches,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestParseProviderPolicyAbsentBlockIsNoPolicy(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"", "  ", "null"} {
		p, err := agent.ParseProviderPolicy(json.RawMessage(raw), nil)
		if p != nil || err != nil {
			t.Fatalf("raw %q: got (%v, %v); want (nil, nil)", raw, p, err)
		}
	}
	var none *agent.ProviderPolicy
	for _, sw := range allPolicySwitches {
		if !none.Allows(sw) || none.Check(sw) != nil {
			t.Fatalf("nil policy refused %s", sw)
		}
	}
}

func TestParseProviderPolicyMalformedFailsClosed(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, raw string }{
		{"not json", `{`},
		{"array", `[]`},
		{"wrong version", `{"contractVersion":"provider-policy/v9","digest":"d","provider":"p","harness":"h","loginType":"l","switches":{}}`},
		{"missing version", `{"digest":"d","provider":"p","harness":"h","loginType":"l","switches":{}}`},
		{"missing digest", `{"contractVersion":"provider-policy/v1","provider":"p","harness":"h","loginType":"l","switches":{}}`},
		{"missing switches", `{"contractVersion":"provider-policy/v1","digest":"d","provider":"p","harness":"h","loginType":"l"}`},
		{"bad value", `{"contractVersion":"provider-policy/v1","digest":"d","provider":"p","harness":"h","loginType":"l","switches":{"append":"maybe"}}`},
		{"bad value on unknown switch", `{"contractVersion":"provider-policy/v1","digest":"d","provider":"p","harness":"h","loginType":"l","switches":{"nope":"yes"}}`},
		{"missing provider", `{"contractVersion":"provider-policy/v1","digest":"d","harness":"h","loginType":"l","switches":{}}`},
		{"missing harness", `{"contractVersion":"provider-policy/v1","digest":"d","provider":"p","loginType":"l","switches":{}}`},
		{"empty loginType", `{"contractVersion":"provider-policy/v1","digest":"d","provider":"p","harness":"h","loginType":"","switches":{}}`},
		{"duplicate top-level key", `{"contractVersion":"provider-policy/v1","digest":"d","digest":"e","provider":"p","harness":"h","loginType":"l","switches":{}}`},
		{"duplicate switch", `{"contractVersion":"provider-policy/v1","digest":"d","provider":"p","harness":"h","loginType":"l","switches":{"append":"off","append":"on"}}`},
		{"case-different field name", `{"contractVersion":"provider-policy/v1","Digest":"d","provider":"p","harness":"h","loginType":"l","switches":{}}`},
		{"trailing data", `{"contractVersion":"provider-policy/v1","digest":"d","provider":"p","harness":"h","loginType":"l","switches":{}} {}`},
		{"over the size cap", `{"contractVersion":"provider-policy/v1","digest":"` + strings.Repeat("x", agent.MaxProviderPolicyBytes) + `","provider":"p","harness":"h","loginType":"l","switches":{}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p, err := agent.ParseProviderPolicy(json.RawMessage(tt.raw), nil)
			var typed *agent.ProviderPolicyError
			if p != nil || !errors.As(err, &typed) || !errors.Is(err, agent.ErrProviderPolicyMalformed) {
				t.Fatalf("got (%v, %v); want typed malformed error", p, err)
			}
		})
	}
}

func TestParseProviderPolicyUnknownSwitchIgnoredAndLoggedOnce(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	raw := json.RawMessage(`{"contractVersion":"provider-policy/v1","digest":"d","provider":"p","harness":"h","loginType":"l","futureField":1,"switches":{"wake_inject":"on","brand_new":"on"}}`)
	p, err := agent.ParseProviderPolicy(raw, logger)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(buf.String(), "brand_new"); got != 1 {
		t.Fatalf("unknown switch logged %d times; want 1: %q", got, buf.String())
	}
	if !reflect.DeepEqual(p.Switches, map[agent.PolicySwitch]agent.PolicyValue{agent.SwitchWakeInject: agent.PolicyOn}) {
		t.Fatalf("switches = %v", p.Switches)
	}
}

func TestProviderPolicyEachSwitchDeniedByDefault(t *testing.T) {
	t.Parallel()
	for _, sw := range allPolicySwitches {
		t.Run(string(sw), func(t *testing.T) {
			t.Parallel()
			on, err := agent.ParseProviderPolicy(policyBlock(t, map[string]string{string(sw): "on"}), nil)
			if err != nil || !on.Allows(sw) || on.Check(sw) != nil {
				t.Fatalf("on: allows=%v err=%v", on.Allows(sw), err)
			}
			off, err := agent.ParseProviderPolicy(policyBlock(t, map[string]string{string(sw): "off"}), nil)
			if err != nil {
				t.Fatal(err)
			}
			var refusal *agent.PolicyRefusal
			if off.Allows(sw) || !errors.As(off.Check(sw), &refusal) || refusal.Switch != sw || refusal.Digest != "d1" {
				t.Fatalf("off: refusal = %+v", refusal)
			}
			// A switch the block does not name is not allowed: the runner
			// never widens a block.
			empty, err := agent.ParseProviderPolicy(policyBlock(t, map[string]string{}), nil)
			if err != nil || empty.Allows(sw) {
				t.Fatalf("unnamed switch allowed=%v err=%v", empty.Allows(sw), err)
			}
		})
	}
}

func claudeHeadlessProfile(t *testing.T) agent.PromptDeliveryProfile {
	t.Helper()
	profile, ok := (&claude.Provider{}).Manifest().PromptProfile(agent.PromptModeAutonomous)
	if !ok {
		t.Fatal("claude has no headless prompt profile")
	}
	return profile
}

func TestAdaptPromptPolicyWiring(t *testing.T) {
	t.Parallel()
	profile := claudeHeadlessProfile(t)
	protocol := &agent.PromptContent{ID: "proto", Text: "protocol", Required: true}
	downgrade := []agent.PromptDowngradeAuthorization{{ID: "dg", Channel: agent.PromptChannelHarnessProtocol, To: agent.PromptChannelUserPrompt}}
	plan := func(strategy agent.BaseInstructionStrategy, auth string, downgrades []agent.PromptDowngradeAuthorization) agent.PromptPlan {
		bi := agent.BaseInstructionPlan{Strategy: strategy}
		if strategy != agent.BaseInstructionsPreserve {
			bi.Content = &agent.PromptContent{ID: "base", Text: "base", Required: true}
			bi.ReplacementAuthorizationID = auth
		}
		return agent.PromptPlan{
			ContractVersion: agent.PromptContractVersion, HarnessProtocol: protocol, BaseInstructions: bi,
			UserPrompt: agent.PromptContent{ID: "user", Text: "task", Required: true}, AuthorizedDowngrades: downgrades,
		}
	}
	pol := func(switches map[string]string) *agent.ProviderPolicy {
		p, err := agent.ParseProviderPolicy(policyBlock(t, switches), nil)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("no block matches legacy output", func(t *testing.T) {
		t.Parallel()
		p := plan(agent.BaseInstructionsAppend, "", nil)
		withoutBlock, rcptA, errA := agent.AdaptPrompt(agent.Spec{PromptPlan: &p}, profile)
		allOn := map[string]string{}
		for _, sw := range allPolicySwitches {
			allOn[string(sw)] = "on"
		}
		withAllOn, rcptB, errB := agent.AdaptPrompt(agent.Spec{PromptPlan: &p, ProviderPolicy: pol(allOn)}, profile)
		if errA != nil || errB != nil {
			t.Fatalf("errors: %v / %v", errA, errB)
		}
		if withoutBlock.SystemPromptAppend != withAllOn.SystemPromptAppend || !reflect.DeepEqual(rcptA, rcptB) {
			t.Fatal("an all-on block changed the adapted prompt")
		}
	})

	t.Run("append off with required protocol and no downgrade refuses naming the switch", func(t *testing.T) {
		t.Parallel()
		p := plan(agent.BaseInstructionsPreserve, "", nil)
		_, receipt, err := agent.AdaptPrompt(agent.Spec{PromptPlan: &p, ProviderPolicy: pol(map[string]string{"append": "off"})}, profile)
		var denial *agent.PromptAdaptationError
		if !errors.As(err, &denial) || denial.Switch != agent.SwitchAppend || receipt.Decision != "denied" {
			t.Fatalf("err = %v, receipt = %q", err, receipt.Decision)
		}
		if !strings.Contains(err.Error(), "append") {
			t.Fatalf("error does not name the switch: %v", err)
		}
	})

	t.Run("append off with authorized downgrade moves protocol to the user turn", func(t *testing.T) {
		t.Parallel()
		p := plan(agent.BaseInstructionsPreserve, "", downgrade)
		spec, receipt, err := agent.AdaptPrompt(agent.Spec{PromptPlan: &p, ProviderPolicy: pol(map[string]string{"append": "off"})}, profile)
		if err != nil {
			t.Fatal(err)
		}
		if spec.SystemPromptAppend != "" || !strings.Contains(spec.Prompt, "protocol") || receipt.Entries[0].Outcome != agent.PromptOutcomeDowngraded {
			t.Fatalf("system=%q prompt=%q entry=%+v", spec.SystemPromptAppend, spec.Prompt, receipt.Entries[0])
		}
	})

	t.Run("lean_profile off refuses a replace naming the switch", func(t *testing.T) {
		t.Parallel()
		p := plan(agent.BaseInstructionsReplace, "auth-1", nil)
		profile, ok := (&gemini.Provider{}).Manifest().PromptProfile(agent.PromptModeAutonomous)
		if !ok {
			t.Fatal("gemini has no headless prompt profile")
		}
		on := map[string]string{"append": "on", "lean_profile": "on"}
		if _, _, err := agent.AdaptPrompt(agent.Spec{PromptPlan: &p, ProviderPolicy: pol(on)}, profile); err != nil {
			t.Fatalf("replace with lean_profile on: %v", err)
		}
		off := map[string]string{"append": "on", "lean_profile": "off"}
		_, _, err := agent.AdaptPrompt(agent.Spec{PromptPlan: &p, ProviderPolicy: pol(off)}, profile)
		var denial *agent.PromptAdaptationError
		if !errors.As(err, &denial) || denial.Switch != agent.SwitchLeanProfile {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestReconcileProviderPolicy(t *testing.T) {
	t.Parallel()
	block := func(login string, switches map[string]string) *agent.ProviderPolicy {
		raw, _ := json.Marshal(map[string]any{
			"contractVersion": agent.ProviderPolicyVersion, "digest": "d-" + login, "provider": "anthropic",
			"harness": "claude", "loginType": login, "switches": switches,
		})
		p, err := agent.ParseProviderPolicy(raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	prior := block("subscription", map[string]string{"append": "off", "wake_inject": "on"})
	loosened := block("subscription", map[string]string{"append": "on", "wake_inject": "on"})
	tightened := block("subscription", map[string]string{"append": "on", "wake_inject": "off"})

	if got, err := agent.ReconcileProviderPolicy(nil, nil); got != nil || err != nil {
		t.Fatalf("nil+nil = %v, %v", got, err)
	}
	if got, err := agent.ReconcileProviderPolicy(prior, nil); got != prior || err != nil {
		t.Fatalf("relaunch without a block must keep the prior one: %v, %v", got, err)
	}
	if got, err := agent.ReconcileProviderPolicy(nil, loosened); got != loosened || err != nil {
		t.Fatalf("first block stands: %v, %v", got, err)
	}
	got, err := agent.ReconcileProviderPolicy(prior, loosened)
	if err != nil || got.Allows(agent.SwitchAppend) || !got.Allows(agent.SwitchWakeInject) {
		t.Fatalf("a later block must not widen: append allowed=%v err=%v", got.Allows(agent.SwitchAppend), err)
	}
	got, err = agent.ReconcileProviderPolicy(prior, tightened)
	if err != nil || got.Allows(agent.SwitchAppend) || got.Allows(agent.SwitchWakeInject) {
		t.Fatalf("a later block may narrow: %+v err=%v", got, err)
	}
	if _, err := agent.ReconcileProviderPolicy(prior, block("metered", map[string]string{})); !errors.Is(err, agent.ErrProviderPolicyMalformed) {
		t.Fatalf("different cell must be refused, got %v", err)
	}
}

// Every registered harness manifest, every prompt mode: with append off no
// adapted plan carries text in the system prompt append or base instructions.
func TestAppendOffNeverReachesTheSystemPromptForAnyHarness(t *testing.T) {
	t.Parallel()
	manifests := map[string]agent.HarnessManifest{
		"claude": (&claude.Provider{}).Manifest(), "codex": (&codex.Provider{}).Manifest(),
		"gemini": (&gemini.Provider{}).Manifest(), "muse": (&muse.Provider{}).Manifest(),
		"ollama": (&ollama.Provider{}).Manifest(), "opencode": (&opencode.Provider{}).Manifest(),
		"pi": (&pi.Provider{}).Manifest(), "shell": (&shell.Provider{}).Manifest(),
	}
	if stubProvider, err := stub.New(); err == nil {
		if harness, ok := stubProvider.(agent.HarnessProvider); ok {
			manifests["stub"] = harness.Manifest()
		}
	}
	off, err := agent.ParseProviderPolicy(policyBlock(t, map[string]string{"append": "off"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	downgrades := []agent.PromptDowngradeAuthorization{
		{ID: "a", Channel: agent.PromptChannelHarnessProtocol, To: agent.PromptChannelUserPrompt},
		{ID: "b", Channel: agent.PromptChannelRoleIntent, To: agent.PromptChannelUserPrompt},
		{ID: "c", Channel: agent.PromptChannelInitialContext, To: agent.PromptChannelUserPrompt},
	}
	for name, manifest := range manifests {
		for _, mode := range []agent.PromptSessionMode{agent.PromptModeAutonomous, agent.PromptModeHumanControlled} {
			profile, ok := manifest.PromptProfile(mode)
			if !ok {
				continue
			}
			for _, strategy := range []agent.BaseInstructionStrategy{agent.BaseInstructionsPreserve, agent.BaseInstructionsAppend} {
				for _, withDowngrades := range []bool{true, false} {
					plan := agent.PromptPlan{
						ContractVersion:  agent.PromptContractVersion,
						HarnessProtocol:  &agent.PromptContent{ID: "proto", Text: "SYS-PROTOCOL", Required: true},
						BaseInstructions: agent.BaseInstructionPlan{Strategy: strategy},
						RoleIntent:       &agent.PromptContent{ID: "role", Text: "SYS-ROLE", Required: true},
						InitialContext:   []agent.PromptContent{{ID: "ctx", Text: "CTX-INTO-SYSTEM", Required: true}},
						UserPrompt:       agent.PromptContent{ID: "user", Text: "task", Required: true},
					}
					if strategy == agent.BaseInstructionsAppend {
						plan.BaseInstructions.Content = &agent.PromptContent{ID: "base", Text: "SYS-BASE", Required: true}
					}
					if withDowngrades {
						plan.AuthorizedDowngrades = downgrades
					}
					spec := agent.Spec{PromptPlan: &plan, ProviderPolicy: off}
					if mode == agent.PromptModeHumanControlled {
						spec.Interactive = &agent.InteractiveSpec{}
					}
					adapted, _, err := agent.AdaptPrompt(spec, profile)
					if err != nil {
						continue // a denial puts nothing in the system prompt
					}
					if adapted.SystemPromptAppend != "" || adapted.BaseInstructions != "" {
						t.Errorf("%s/%s/%s/downgrades=%v: append off but system=%q base=%q",
							name, mode, strategy, withDowngrades, adapted.SystemPromptAppend, adapted.BaseInstructions)
					}
				}
			}
		}
	}
}
