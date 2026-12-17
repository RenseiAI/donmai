package result_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/runtime/conversation"
)

// TestStatusPostsCarryTheResumeOutcome pins resumeOutcome on every status
// post of a successor session — the running post and the terminal one alike
// — so a receiver that dropped an earlier report still learns it. A session
// that was not resumed carries none.
func TestStatusPostsCarryTheResumeOutcome(t *testing.T) {
	t.Parallel()
	ok := func(int) (int, string) { return http.StatusOK, `{"ok":true}` }
	srv, state := captureServer(t, ok, ok)
	p := newPoster(t, srv.URL, 0)
	conversation.SetStatusOutcome("sess-resumed", &conversation.StatusOutcome{
		Mode:    conversation.ModeLossy,
		Reasons: []conversation.Reason{{Code: conversation.ReasonCredentialMismatch, Message: "another key"}},
	})
	t.Cleanup(func() { conversation.SetStatusOutcome("sess-resumed", nil) })

	if err := p.PostRunningChatReadiness(context.Background(), "sess-resumed", nil); err != nil {
		t.Fatal(err)
	}
	if err := p.Post(context.Background(), "sess-resumed", goodResult()); err != nil {
		t.Fatal(err)
	}
	if err := p.Post(context.Background(), "sess-plain", goodResult()); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	carried, plain := 0, 0
	for _, body := range state.bodies {
		if !strings.Contains(body, `"status"`) {
			continue
		}
		var got struct {
			ResumeOutcome *conversation.StatusOutcome `json:"resumeOutcome"`
		}
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			continue
		}
		switch {
		case got.ResumeOutcome != nil && got.ResumeOutcome.Mode == conversation.ModeLossy &&
			len(got.ResumeOutcome.Reasons) == 1 && got.ResumeOutcome.Reasons[0].Code == conversation.ReasonCredentialMismatch:
			carried++
		case got.ResumeOutcome == nil:
			plain++
		}
	}
	if carried != 2 {
		t.Errorf("status posts carrying the outcome = %d, want 2 (running and terminal)", carried)
	}
	if plain < 1 {
		t.Error("a session that was not resumed carried an outcome")
	}
}
