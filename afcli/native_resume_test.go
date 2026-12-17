package afcli

import (
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/daemon"
)

// TestDetailToQueuedWorkCarriesNativeResume pins the worker half of the
// handoff: a successor's detail block reaches the runner's work item as a
// copy, and an ordinary detail carries none.
func TestDetailToQueuedWorkCarriesNativeResume(t *testing.T) {
	t.Parallel()
	block := &agent.NativeResume{PredecessorSessionID: "pred", Harness: "codex", ConversationID: "thread-1", StagedPath: "/staged", Strict: true}
	tests := []struct {
		name string
		in   *agent.NativeResume
	}{
		{"successor", block},
		{"ordinary session", nil},
	}
	for _, tc := range tests {
		queued, err := detailToQueuedWork(&daemon.SessionDetail{SessionID: "succ", NativeResume: tc.in})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if tc.in == nil {
			if queued.NativeResume != nil {
				t.Errorf("%s: work item carries %+v", tc.name, queued.NativeResume)
			}
			continue
		}
		if queued.NativeResume == nil || *queued.NativeResume != *tc.in || queued.NativeResume == tc.in {
			t.Errorf("%s: work item = %+v, want a copy of %+v", tc.name, queued.NativeResume, tc.in)
		}
	}
}
