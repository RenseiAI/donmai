package runner

import (
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/prompt"
)

// TestLaunchPromptsFor pins which text a session starts with, and which one
// a fresh conversation starts with when an automatic resume does not start.
func TestLaunchPromptsFor(t *testing.T) {
	t.Parallel()
	provider := &resumeFakeProvider{}
	native := func(message, briefing string, strict bool) *agent.NativeResume {
		return &agent.NativeResume{Prompt: message, Briefing: briefing, Strict: strict}
	}
	for _, tc := range []struct {
		name        string
		interactive bool
		initial     string
		briefing    string
		native      *agent.NativeResume
		want        launchPrompts
	}{
		{name: "headless", want: launchPrompts{first: "rendered"}},
		{name: "interactive", interactive: true, initial: "hello", want: launchPrompts{first: "hello"}},
		{name: "idle interactive", interactive: true},
		{name: "own message before the briefing", interactive: true, initial: "hello", briefing: "carry-over", want: launchPrompts{first: "hello"}},
		{name: "briefing", interactive: true, briefing: "carry-over", want: launchPrompts{first: "carry-over"}},
		{name: "strict resume", native: native("go on", "carry-over", true), want: launchPrompts{first: "go on"}},
		{name: "strict resume without a message", native: native(" ", "carry-over", true), want: launchPrompts{first: "rendered"}},
		{name: "automatic resume", native: native("go on", "carry-over", false), want: launchPrompts{first: "go on", fallback: "carry-over"}},
		{name: "automatic resume without a message", native: native("", "carry-over", false), want: launchPrompts{first: "rendered", fallback: "carry-over"}},
		{name: "automatic resume without a briefing", native: native("go on", "", false), want: launchPrompts{first: "go on", fallback: "rendered"}},
		{name: "idle automatic resume without a briefing keeps the message", interactive: true, native: native("go on", "", false), want: launchPrompts{first: "go on"}},
		{name: "same text twice", native: native("", "", false), want: launchPrompts{first: "rendered"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			qw := QueuedWork{NativeResume: tc.native, ResumeBriefing: tc.briefing}
			qw.InitialPrompt = tc.initial
			if tc.interactive {
				qw.Mode = prompt.InteractiveRunMode
			}
			if got := launchPromptsFor(qw, "rendered", provider); got != tc.want {
				t.Fatalf("launch prompts = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestWithBriefedStagePrompt pins the briefing of a headless session: it
// becomes the stage prompt unless the work has its own, and an interactive
// session's work is untouched.
func TestWithBriefedStagePrompt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, mode, stage, want string }{
		{name: "headless", want: "carry-over"},
		{name: "own stage prompt", stage: "stage", want: "stage"},
		{name: "interactive", mode: prompt.InteractiveRunMode},
	} {
		qw := QueuedWork{ResumeBriefing: "carry-over"}
		qw.Mode, qw.StagePrompt = tc.mode, tc.stage
		if got := withBriefedStagePrompt(qw).StagePrompt; got != tc.want {
			t.Errorf("%s: stage prompt = %q, want %q", tc.name, got, tc.want)
		}
	}
}
