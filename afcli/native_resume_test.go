package afcli

import (
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/daemon"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

// TestDetailToQueuedWorkCarriesNativeResume pins the worker half of the
// handoff: a successor's detail block reaches the runner's work item as a
// copy, and an ordinary detail carries none.
func TestDetailToQueuedWorkCarriesNativeResume(t *testing.T) {
	t.Parallel()
	block := &agent.NativeResume{
		PredecessorSessionID: "pred",
		Harness:              "codex",
		ConversationID:       "thread-1",
		StagedPath:           "/staged",
		Strict:               true,
		PredecessorBranch:    "agent/pred",
		WorkspacePolicy:      "clean-base",
		ExpectedBranchTip:    "0123456789abcdef0123456789abcdef01234567",
	}
	outcome := &conversation.ResumeOutcome{
		PredecessorSessionID: "pred",
		RequestedMode:        conversation.ModeNative,
		Mode:                 conversation.ModeNative,
		Workspace: &conversation.WorkspaceOutcome{
			Policy: conversation.WorkspacePolicyCleanBase,
			Status: conversation.WorkspaceStatusCleanBase,
			Branch: "agent/pred",
			Remote: "origin",
			Note:   conversation.CleanBaseWorkspaceNote("agent/pred", "origin", "main"),
		},
	}
	tests := []struct {
		name    string
		in      *agent.NativeResume
		outcome *conversation.ResumeOutcome
	}{
		{"successor", block, outcome},
		{"ordinary session", nil, nil},
	}
	for _, tc := range tests {
		queued, err := detailToQueuedWork(&daemon.SessionDetail{SessionID: "succ", NativeResume: tc.in, Resume: tc.outcome})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if tc.in == nil {
			if queued.NativeResume != nil || queued.Resume != nil {
				t.Errorf("%s: work item carries native=%+v resume=%+v", tc.name, queued.NativeResume, queued.Resume)
			}
			continue
		}
		if queued.NativeResume == nil || *queued.NativeResume != *tc.in || queued.NativeResume == tc.in {
			t.Errorf("%s: work item = %+v, want a copy of %+v", tc.name, queued.NativeResume, tc.in)
		}
		if queued.Resume == nil || queued.Resume == tc.outcome || queued.Resume.Workspace == nil || queued.Resume.Workspace == tc.outcome.Workspace || *queued.Resume.Workspace != *tc.outcome.Workspace {
			t.Errorf("%s: resume outcome = %+v, want deep copy of %+v", tc.name, queued.Resume, tc.outcome)
		}
	}
}

// TestDetailToQueuedWorkCarriesTheResumeBriefing pins the worker half of a
// lossy successor's briefing: the detail's resumeBriefing reaches the
// runner's QueuedWork.
func TestDetailToQueuedWorkCarriesTheResumeBriefing(t *testing.T) {
	t.Parallel()
	queued, err := detailToQueuedWork(&daemon.SessionDetail{SessionID: "succ", Mode: "interactive", ResumeHasPrompt: true, ResumeBriefing: "carry-over"})
	if err != nil {
		t.Fatal(err)
	}
	if !queued.ResumeHasPrompt || queued.ResumeBriefing != "carry-over" {
		t.Fatalf("resume briefing = %q, want carry-over", queued.ResumeBriefing)
	}
}

// TestDetailToQueuedWorkResumesAdmittedWork pins the same two fields for a
// session with an admitted payload, which replaces the detail's own fields:
// both come from the host's detail, and never from the payload.
func TestDetailToQueuedWorkResumesAdmittedWork(t *testing.T) {
	t.Parallel()
	payload := []byte(`{"sessionId":"succ","mode":"interactive","resumeHasPrompt":true,"resumeBriefing":"from the payload","nativeResume":{"prompt":"from the payload"}}`)
	for _, tc := range []struct {
		name     string
		briefing string
		native   *agent.NativeResume
	}{
		{name: "fresh conversation with a briefing", briefing: "carry-over"},
		{name: "native resume with a message", native: &agent.NativeResume{ConversationID: "thread-1", Prompt: "go on"}},
		{name: "ordinary session"},
	} {
		queued, err := detailToQueuedWork(&daemon.SessionDetail{
			SessionID: "succ", Mode: "interactive", OperationalPayload: payload, ResumeHasPrompt: tc.native != nil || tc.briefing != "", ResumeBriefing: tc.briefing, NativeResume: tc.native,
		})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if queued.ResumeHasPrompt != (tc.native != nil || tc.briefing != "") {
			t.Errorf("%s: wrong resume prompt flag", tc.name)
		}
		if queued.ResumeBriefing != tc.briefing {
			t.Errorf("%s: resume briefing = %q, want %q", tc.name, queued.ResumeBriefing, tc.briefing)
		}
		if (queued.NativeResume == nil) != (tc.native == nil) || (tc.native != nil && *queued.NativeResume != *tc.native) {
			t.Errorf("%s: native resume = %+v, want %+v", tc.name, queued.NativeResume, tc.native)
		}
	}
}
