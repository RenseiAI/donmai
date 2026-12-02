package runner

import (
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/prompt"
)

// TestHeartbeatUsageMatchesReportedCost drives the real meter through the
// call sequences that matter for the cache-write split and checks that the
// usage the step heartbeat would carry equals the cost the meter reports for
// the result body, both before and after a final result.
func TestHeartbeatUsageMatchesReportedCost(t *testing.T) {
	t.Parallel()
	split := func(total, w5, w1 int64) agent.LlmCallEvent {
		return agent.LlmCallEvent{CacheWriteTokens: total, CacheWrite5mTokens: w5, CacheWrite1hTokens: w1}
	}
	tests := []struct {
		name       string
		calls      []agent.LlmCallEvent
		final      *agent.CostData
		wantBefore [3]int64 // total, 5m, 1h while the calls are pending
		wantAfter  [3]int64 // after the final result, if any
	}{
		{"no cache", []agent.LlmCallEvent{{InputTokens: 5}}, nil, [3]int64{}, [3]int64{}},
		{"reads only", []agent.LlmCallEvent{{CachedInputTokens: 50}}, nil, [3]int64{}, [3]int64{}},
		{"all calls split", []agent.LlmCallEvent{split(248, 148, 100), split(30, 10, 20)}, nil, [3]int64{278, 158, 120}, [3]int64{278, 158, 120}},
		{"split then gap", []agent.LlmCallEvent{split(248, 148, 100), {CacheWriteTokens: 30}}, nil, [3]int64{278, 0, 0}, [3]int64{278, 0, 0}},
		{"gap then split", []agent.LlmCallEvent{{CacheWriteTokens: 30}, split(248, 148, 100)}, nil, [3]int64{278, 0, 0}, [3]int64{278, 0, 0}},
		{
			"gap then a valid final",
			[]agent.LlmCallEvent{split(248, 148, 100), {CacheWriteTokens: 30}},
			&agent.CostData{CacheWriteTokens: 278, CacheWrite5mTokens: 168, CacheWrite1hTokens: 110},
			[3]int64{278, 0, 0},
			[3]int64{278, 168, 110},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			enf := NewBudgetEnforcer(&prompt.StageBudget{MaxTokens: 1_000_000}, time.Now())
			check := func(stage string, want [3]int64) {
				t.Helper()
				cost := enf.cost()
				if cost == nil {
					cost = &agent.CostData{}
				}
				hb := heartbeatUsage(*cost)
				got := [3]int64{hb.CacheWriteTokens, hb.CacheWrite5mTokens, hb.CacheWrite1hTokens}
				if got != want {
					t.Errorf("%s: heartbeat writes %v; want %v", stage, got, want)
				}
				if got != [3]int64{cost.CacheWriteTokens, cost.CacheWrite5mTokens, cost.CacheWrite1hTokens} {
					t.Errorf("%s: heartbeat %v differs from reported cost %+v", stage, got, cost)
				}
			}
			for _, call := range tt.calls {
				call.UsageSource = agent.LlmUsageProvider
				if err := enf.ObserveEvent(call); err != nil {
					t.Fatalf("ObserveEvent(call): %v", err)
				}
			}
			check("before final", tt.wantBefore)
			if tt.final != nil {
				final := *tt.final
				final.NumTurns = len(tt.calls)
				if err := enf.ObserveEvent(agent.ResultEvent{Success: true, Cost: &final}); err != nil {
					t.Fatalf("ObserveEvent(result): %v", err)
				}
				check("after final", tt.wantAfter)
			}
		})
	}
}
