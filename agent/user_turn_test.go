package agent_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/codex"
)

// TestAUserTurnReplacesOnlyTheText: a prepared plan stays the authority for
// everything else a resumed turn runs with.
func TestAUserTurnReplacesOnlyTheText(t *testing.T) {
	t.Parallel()
	manifest := (&codex.Provider{}).Manifest()
	approved := agent.WithUserPrompt(agent.Spec{
		Autonomous: true, Model: "model",
		PromptPlan: &agent.PromptPlan{ContractVersion: agent.PromptContractVersion, BaseInstructions: agent.BaseInstructionPlan{Strategy: agent.BaseInstructionsPreserve}},
	}, "the task")
	digest := strings.Repeat("a", 64)
	var materializations []agent.HarnessMaterialization
	for _, channel := range []string{"worktree", "environment", "credentials", "config", "endpoint_delivery", "services", "child_process", "runtime", "cleanup"} {
		materializations = append(materializations, agent.HarnessMaterialization{Channel: channel, SourceDigest: digest, Required: true})
	}
	plan, err := agent.CompilePreparedHarness(approved, manifest, digest, nil, materializations)
	if err != nil {
		t.Fatal(err)
	}
	message := &agent.UserTurn{Kind: agent.UserTurnSessionMessage, Text: "a message"}
	for _, prepared := range []bool{true, false} {
		for _, tc := range []struct {
			name   string
			turn   *agent.UserTurn
			change func(*agent.Spec)
			want   string // The delivered prompt. Empty: refused.
			drift  string // The field a prepared plan refuses. An unprepared session has no plan.
		}{
			{name: "no turn", want: "the task"},
			{name: "a message", turn: message, want: "a message"},
			{name: "an unknown kind", turn: &agent.UserTurn{Kind: "operator", Text: "a message"}},
			{name: "no kind", turn: &agent.UserTurn{Text: "a message"}},
			{name: "no text", turn: &agent.UserTurn{Kind: agent.UserTurnSessionMessage, Text: " "}},
			{name: "into an earlier conversation", turn: message, change: func(s *agent.Spec) { s.NativeResume = &agent.NativeResume{} }},
			{name: "another model", turn: message, change: func(s *agent.Spec) { s.Model = "other" }, want: "a message", drift: "model"},
			{name: "another task", turn: message, change: func(s *agent.Spec) { *s = agent.WithUserPrompt(*s, "other") }, want: "a message", drift: "prompt"},
			{name: "another role", turn: message, change: func(s *agent.Spec) { s.SystemPromptAppend = "other" }, want: "a message", drift: "systemPromptAppend"},
			{name: "another sandbox", turn: message, change: func(s *agent.Spec) { s.SandboxLevel = agent.SandboxFullAccess }, want: "a message", drift: "sandboxLevel"},
		} {
			spec := approved
			spec.UserTurn = tc.turn
			if prepared {
				spec.PreparedHarness = plan
			}
			if tc.change != nil {
				tc.change(&spec)
			}
			got, err := agent.PrepareHarness(spec, manifest)
			if prepared && tc.drift != "" {
				var drift *agent.AuthorityDriftError
				if !errors.As(err, &drift) || !strings.Contains(strings.Join(drift.Fields, " "), tc.drift) {
					t.Errorf("%s: err = %v, want drift in %s", tc.name, err, tc.drift)
				}
				continue
			}
			if (err != nil) != (tc.want == "") {
				t.Errorf("%s (prepared=%v): err = %v", tc.name, prepared, err)
				continue
			}
			if err == nil && (got.Prompt != tc.want || got.PromptPlan.UserPrompt.Text != tc.want) {
				t.Errorf("%s (prepared=%v): the harness says %q", tc.name, prepared, got.Prompt)
			}
		}
	}
}
