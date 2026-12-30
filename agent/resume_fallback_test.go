package agent_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/codex"
)

// TestPreparedHarnessApprovesTheResumeFallback pins the plan of an automatic
// resume: it covers both messages the session can start with. The switch to
// the fallback delivers the approved text and nothing else, only for a fresh
// conversation, and only once the approved spec has passed every check.
func TestPreparedHarnessApprovesTheResumeFallback(t *testing.T) {
	t.Parallel()
	manifest := (&codex.Provider{}).Manifest()
	digest := strings.Repeat("a", 64)
	var materializations []agent.HarnessMaterialization
	for _, channel := range []string{"worktree", "environment", "credentials", "config", "endpoint_delivery", "services", "child_process", "runtime", "cleanup"} {
		materializations = append(materializations, agent.HarnessMaterialization{Channel: channel, SourceDigest: digest, Required: true})
	}
	source := agent.Spec{
		PromptMode: agent.PromptModeHumanControlled, Interactive: &agent.InteractiveSpec{}, Model: "gpt-test", Prompt: "go on",
		PromptPlan: &agent.PromptPlan{
			ContractVersion:  agent.PromptContractVersion,
			BaseInstructions: agent.BaseInstructionPlan{Strategy: agent.BaseInstructionsPreserve},
			UserPrompt:       agent.PromptContent{ID: "task", Text: "go on", Required: true},
		},
	}
	compile := func(spec agent.Spec) *agent.PreparedHarness {
		plan, err := agent.CompilePreparedHarness(spec, manifest, digest, nil, materializations)
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	withFallback := source
	withFallback.ResumeFallbackPrompt = "carry-over"
	withFallback.PreparedHarness = compile(withFallback)
	withoutFallback := source
	withoutFallback.PreparedHarness = compile(withoutFallback)
	if _, named := withoutFallback.PreparedHarness.AuthorityFieldDigests["resumeFallbackPrompt"]; named {
		t.Error("a plan without a fallback names the field")
	}

	for _, tc := range []struct {
		name       string
		base       agent.Spec
		change     func(*agent.Spec)
		wantPrompt string
		wantDrift  string
	}{
		{name: "the approved message", base: withFallback, change: func(*agent.Spec) {}, wantPrompt: "go on"},
		{name: "the approved fallback", base: withFallback, change: func(s *agent.Spec) { s.ResumeFallback = true }, wantPrompt: "carry-over"},
		{name: "another fallback", base: withFallback, change: func(s *agent.Spec) { s.ResumeFallback, s.ResumeFallbackPrompt = true, "other" }, wantDrift: "resumeFallbackPrompt"},
		{name: "a fallback that was not approved", base: withoutFallback, change: func(s *agent.Spec) { s.ResumeFallback, s.ResumeFallbackPrompt = true, "other" }, wantDrift: "resumeFallbackPrompt"},
		{name: "the switch without a fallback", base: withoutFallback, change: func(s *agent.Spec) { s.ResumeFallback = true }},
		{name: "a fallback into the resumed conversation", base: withFallback, change: func(s *agent.Spec) { s.ResumeFallback, s.NativeResume = true, &agent.NativeResume{} }},
		{name: "the fallback put in the prompt's place", base: withFallback, change: func(s *agent.Spec) { *s = agent.WithUserPrompt(*s, "carry-over") }, wantDrift: "prompt"},
		{name: "the fallback and another change", base: withFallback, change: func(s *agent.Spec) { s.ResumeFallback, s.Model = true, "other" }, wantDrift: "model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := tc.base
			tc.change(&spec)
			got, err := agent.PrepareHarness(spec, manifest)
			if tc.wantPrompt == "" {
				if err == nil {
					t.Fatalf("approved with prompt %q, want a refusal", got.Prompt)
				}
				var drift *agent.AuthorityDriftError
				if tc.wantDrift != "" && (!errors.As(err, &drift) || !slices.Contains(drift.Fields, tc.wantDrift)) {
					t.Fatalf("err = %v, want drift in %s", err, tc.wantDrift)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Prompt != tc.wantPrompt || got.PromptPlan.UserPrompt.Text != tc.wantPrompt || got.Model != "gpt-test" {
				t.Fatalf("prompt %q, plan %q, model %q; want %q", got.Prompt, got.PromptPlan.UserPrompt.Text, got.Model, tc.wantPrompt)
			}
			// The receipt describes the message that is delivered.
			want, err := agent.PrepareHarness(agent.WithUserPrompt(source, tc.wantPrompt), manifest)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.PromptReceipt.Entries, want.PromptReceipt.Entries) {
				t.Fatalf("receipt entries = %+v, want %+v", got.PromptReceipt.Entries, want.PromptReceipt.Entries)
			}
		})
	}
}
