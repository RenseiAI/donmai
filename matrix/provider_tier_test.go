package matrix

import (
	"testing"

	"github.com/RenseiAI/donmai/agent"
)

// tierRank orders the provider stability vocabulary and the derived cell
// vocabulary on one scale so a harness's declared tier can be compared with
// what its cells prove: experimental cells sit with the unstable tier.
func tierRank(tier string) int {
	switch tier {
	case "experimental", agent.StabilityUnstable, agent.StabilityRegistrationOnly:
		return 0
	case agent.StabilityBeta:
		return 1
	case agent.StabilityStable:
		return 2
	}
	return -1
}

// TestHarnessTierDoesNotExceedItsCells pins that a harness declaring an
// explicit provider tier never claims more than its derived cells prove.
// A harness that leaves the tier empty reads as stable and is outside this
// check; declaring a tier opts into it.
func TestHarnessTierDoesNotExceedItsCells(t *testing.T) {
	built, err := Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	declared := map[agent.HarnessName]string{}
	for _, h := range HarnessHarvestList() {
		if tier := h.Manifest().Stability; tier != "" {
			declared[h.Name] = tier
		}
	}
	if declared[agent.HarnessGeminiDirect] != agent.StabilityUnstable {
		t.Fatalf("gemini-direct tier = %q, want %q while none of its cells is smoked", declared[agent.HarnessGeminiDirect], agent.StabilityUnstable)
	}
	// A host sign-in cell is supported only once a lane drives a completed
	// turn on it; until then the harness declares the tier its cells prove
	// instead of reading stable by default.
	if declared[agent.HarnessAntigravity] == "" {
		t.Fatalf("antigravity declares no tier; an empty tier reads stable while none of its cells is proven")
	}
	for name, tier := range declared {
		if tierRank(tier) < 0 {
			t.Errorf("%s declares unknown tier %q", name, tier)
			continue
		}
		for _, c := range built.Matrix.Cells {
			if c.Harness != name {
				continue
			}
			if tierRank(tier) > tierRank(c.Stability) {
				t.Errorf("%s declares tier %q but cell %+v reads %q", name, tier, c.Key(), c.Stability)
			}
		}
	}
}
