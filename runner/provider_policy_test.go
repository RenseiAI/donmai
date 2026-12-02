package runner

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/provider/harness/stub"
)

func policyForTest(t *testing.T, switches map[string]string) *agent.ProviderPolicy {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"contractVersion": agent.ProviderPolicyVersion, "digest": "dg", "switches": switches})
	if err != nil {
		t.Fatal(err)
	}
	p, err := agent.ParseProviderPolicy(raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRefuseBySwitchReportsNamedNotice(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		policy  *agent.ProviderPolicy
		want    bool
		wantEvt bool
	}{
		{"no block", nil, true, false},
		{"switch on", policyForTest(t, map[string]string{"wake_inject": "on"}), true, false},
		{"switch off", policyForTest(t, map[string]string{"wake_inject": "off"}), false, true},
		{"switch not named", policyForTest(t, map[string]string{"append": "on"}), false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := minimalRunner(t)
			sink := &recordingSink{}
			qw := QueuedWork{providerPolicy: tt.policy}
			if got := r.refuseBySwitch(context.Background(), sink, qw, agent.SwitchWakeInject); got != tt.want {
				t.Fatalf("allowed = %v; want %v", got, tt.want)
			}
			if tt.wantEvt != (len(sink.events) == 1) {
				t.Fatalf("events = %v; want event=%v", sink.events, tt.wantEvt)
			}
			if tt.wantEvt {
				notice, ok := sink.events[0].(agent.NoticeEvent)
				raw, _ := notice.Raw.(map[string]string)
				if !ok || notice.Code != agent.PolicyRefusedNoticeCode || raw["switch"] != "wake_inject" {
					t.Fatalf("event = %+v", sink.events[0])
				}
			}
		})
	}
}

func TestPlanSessionSkillsHookContextSwitch(t *testing.T) {
	t.Parallel()
	p, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	base := QueuedWork{QueuedWork: prompt.QueuedWork{Skills: []prompt.SkillSpec{{ID: "s1", Body: "body"}}}}
	mode := agent.PromptModeAutonomous

	got, err := planSessionSkills(base, p, mode)
	if err != nil || got.refusal != nil {
		t.Fatalf("no block: refusal=%v err=%v", got.refusal, err)
	}
	baseline := len(got.residue) + len(got.delivery.Plan.Entries)
	if baseline == 0 {
		t.Fatal("test premise: skills should plan to something without a block")
	}

	off := base
	off.providerPolicy = policyForTest(t, map[string]string{"hook_context": "off"})
	got, err = planSessionSkills(off, p, mode)
	if err != nil {
		t.Fatal(err)
	}
	var refusal *agent.PolicyRefusal
	if !errors.As(got.refusal, &refusal) || refusal.Switch != agent.SwitchHookContext {
		t.Fatalf("refusal = %v", got.refusal)
	}
	if len(got.residue) != 0 || got.delivery != nil {
		t.Fatalf("skills delivered despite refusal: %+v", got)
	}

	on := base
	on.providerPolicy = policyForTest(t, map[string]string{"hook_context": "on"})
	got, err = planSessionSkills(on, p, mode)
	if err != nil || got.refusal != nil {
		t.Fatalf("on: refusal=%v err=%v", got.refusal, err)
	}
}

func TestRunMalformedProviderPolicyFailsLaunch(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	qw := QueuedWork{QueuedWork: queuedWorkBase("POLICY-BAD"), ProviderPolicy: json.RawMessage(`{"contractVersion":"nope"}`), PlatformURL: "http://127.0.0.1:1", AuthToken: "t", WorkerID: "w"}
	res, err := r.Run(context.Background(), qw)
	if !errors.Is(err, agent.ErrProviderPolicyMalformed) {
		t.Fatalf("err = %v; want malformed provider policy", err)
	}
	if res == nil || res.Status != "failed" || res.FailureMode != FailureProviderPolicy {
		t.Fatalf("result = %+v", res)
	}
}

func TestTranslateSpecCarriesProviderPolicy(t *testing.T) {
	t.Parallel()
	qw := QueuedWork{QueuedWork: queuedWorkBase("POLICY-SPEC")}
	if got := translateSpec(qw, agent.Capabilities{}, SpecInputs{}); got.ProviderPolicy != nil {
		t.Fatalf("no block produced policy %+v", got.ProviderPolicy)
	}
	qw.providerPolicy = policyForTest(t, map[string]string{"append": "off"})
	got := translateSpec(qw, agent.Capabilities{}, SpecInputs{})
	if got.ProviderPolicy == nil || got.ProviderPolicy.Allows(agent.SwitchAppend) {
		t.Fatalf("spec policy = %+v", got.ProviderPolicy)
	}
}
