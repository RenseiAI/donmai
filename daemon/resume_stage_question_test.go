package daemon

import "testing"

// A claim can carry the same opening as its stage prompt and as the briefing.
// What counts is whether the message the agent starts with holds the question.
func TestResumeQuestionInStagePrompt(t *testing.T) {
	for _, tc := range []struct {
		name, stage string
		want        bool
	}{
		{"stage prompt with the question", testBriefing, true},
		{"stage prompt without it", "Finish the task", false},
	} {
		for _, store := range []bool{true, false} {
			d, _, _ := claimResumeDaemon(t, hostCodexCredential())
			if !store {
				d = &Daemon{}
				d.conversationsOnce.Do(func() {})
			}
			spec, detail := resumeClaim("succ", "auto")
			spec.Resume.Briefing, detail.StagePrompt = testBriefing, tc.stage
			if _, err := d.admitResume(spec, detail); err != nil {
				t.Fatal(err)
			}
			if detail.NativeResume != nil || detail.ResumeHasPrompt != tc.want {
				t.Errorf("%s, store %v: native=%v marked=%v, want %v", tc.name, store, detail.NativeResume != nil, detail.ResumeHasPrompt, tc.want)
			}
		}
	}
}
