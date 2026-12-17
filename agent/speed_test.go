package agent_test

import (
	"errors"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/codex"
	"github.com/RenseiAI/donmai/provider/harness/ollama"
)

func TestSpeedLevelKnownAndRequested(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in        agent.SpeedLevel
		known     bool
		requested bool
	}{
		{"", false, false},
		{agent.SpeedStandard, true, false},
		{agent.SpeedFast, true, true},
		{agent.SpeedUltrafast, true, true},
		{"priority", false, true},
		{"FAST", false, true},
	}
	for _, tc := range cases {
		if got := tc.in.Known(); got != tc.known {
			t.Errorf("SpeedLevel(%q).Known() = %v, want %v", tc.in, got, tc.known)
		}
		if got := tc.in.Requested(); got != tc.requested {
			t.Errorf("SpeedLevel(%q).Requested() = %v, want %v", tc.in, got, tc.requested)
		}
	}
}

// TestPrepareHarnessSpeedAdmission pins speed admission: an unknown value is
// refused on every harness (never treated as standard), a requested speed is
// refused on a harness that does not declare service speed, and standard
// needs no support.
func TestPrepareHarnessSpeedAdmission(t *testing.T) {
	t.Parallel()
	unsupported := (&ollama.Provider{}).Manifest()
	supported := (&codex.Provider{}).Manifest()
	if unsupported.Caps.SupportsServiceSpeed || !supported.Caps.SupportsServiceSpeed {
		t.Fatalf("fixture manifests: ollama serviceSpeed=%v codex serviceSpeed=%v", unsupported.Caps.SupportsServiceSpeed, supported.Caps.SupportsServiceSpeed)
	}
	cases := []struct {
		name     string
		manifest agent.HarnessManifest
		speed    agent.SpeedLevel
		deny     bool
	}{
		{"standard on unsupported harness", unsupported, agent.SpeedStandard, false},
		{"empty on unsupported harness", unsupported, "", false},
		{"fast on unsupported harness", unsupported, agent.SpeedFast, true},
		{"ultrafast on unsupported harness", unsupported, agent.SpeedUltrafast, true},
		{"unknown on supported harness", supported, "turbo", true},
		{"unknown on unsupported harness", unsupported, "turbo", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := agent.ValidateSpecCapabilities(agent.Spec{Speed: tc.speed}, tc.manifest)
			if !tc.deny {
				if err != nil {
					t.Fatalf("ValidateSpecCapabilities = %v, want admitted", err)
				}
				return
			}
			var denial *agent.SpecAdmissionError
			if !errors.As(err, &denial) || denial.Code != agent.SpecDenialCapabilityUnsupported || denial.Field != "speed" {
				t.Fatalf("ValidateSpecCapabilities = %v, want capability_unsupported for speed", err)
			}
		})
	}
}
