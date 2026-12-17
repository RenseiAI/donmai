package runner

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/RenseiAI/donmai/agent"
)

// TestReconcileResolvedProfile_SpeedReachesSpec pins resolvedProfile.speed
// and resolvedProfile.speedParam end to end: reconcile (both the
// resolvedProfile and the modelProfile branch — the model profile carries no
// speed, so the resolved profile's value is the configured one) and then
// translateSpec into agent.Spec, with SpeedParam copied so a harness cannot
// mutate the queued work.
func TestReconcileResolvedProfile_SpeedReachesSpec(t *testing.T) {
	t.Parallel()
	resolved := map[string]any{"provider": "codex", "model": "m", "speed": "fast", "speedParam": map[string]any{"service_tier": "priority"}}
	cases := []struct {
		name         string
		modelProfile map[string]any
	}{
		{name: "resolved profile only"},
		{name: "model profile supersedes provider and model", modelProfile: map[string]any{"providerId": "codex", "model": "m2", "mode": "high"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mp json.RawMessage
			if tc.modelProfile != nil {
				mp = marshalFixture(t, tc.modelProfile)
			}
			qw, err := ReconcileResolvedProfile(QueuedWork{}, mp, marshalFixture(t, resolved))
			if err != nil {
				t.Fatalf("ReconcileResolvedProfile: %v", err)
			}
			if qw.ResolvedProfile.Speed != agent.SpeedFast {
				t.Fatalf("ResolvedProfile.Speed = %q, want fast", qw.ResolvedProfile.Speed)
			}
			spec := translateSpec(qw, agent.Capabilities{}, SpecInputs{})
			if spec.Speed != agent.SpeedFast {
				t.Errorf("Spec.Speed = %q, want fast", spec.Speed)
			}
			want := map[string]any{"service_tier": "priority"}
			if !reflect.DeepEqual(spec.SpeedParam, want) {
				t.Fatalf("Spec.SpeedParam = %#v, want %#v", spec.SpeedParam, want)
			}
			spec.SpeedParam["service_tier"] = "mutated"
			if qw.ResolvedProfile.SpeedParam["service_tier"] != "priority" {
				t.Error("Spec.SpeedParam aliases the queued work's map")
			}
		})
	}
}

// TestResolvedProfile_SpeedWireNames pins the JSON names of the speed fields
// on the runner's resolved profile (the operational payload shape).
func TestResolvedProfile_SpeedWireNames(t *testing.T) {
	t.Parallel()
	var rp ResolvedProfile
	if err := json.Unmarshal([]byte(`{"speed":"ultrafast","speedParam":{"speed":"fast"}}`), &rp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if rp.Speed != agent.SpeedUltrafast || rp.SpeedParam["speed"] != "fast" {
		t.Fatalf("decoded %+v", rp)
	}
}
