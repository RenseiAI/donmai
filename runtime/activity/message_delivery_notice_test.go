package activity_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/activity"
)

// TestMessageDeliveryNotice_PhraseLeadsTheActivityRow: the activity wire
// carries a notice's text only, so a message-delivery notice of each
// outcome must reach it as a row whose content begins with the outcome's
// fixed phrase, untrimmed and unrewritten.
func TestMessageDeliveryNotice_PhraseLeadsTheActivityRow(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		outcome agent.MessageDeliveryOutcome
		phrase  string
	}{
		{agent.MessageNotDelivered, agent.MessageNotDeliveredPhrase},
		{agent.MessageDeliveryUnknown, agent.MessageDeliveryUnknownPhrase},
	} {
		t.Run(string(tc.outcome), func(t *testing.T) {
			t.Parallel()
			var captured atomic.Pointer[string]
			srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/activity") {
					body, _ := io.ReadAll(r.Body)
					s := string(body)
					captured.Store(&s)
				}
				w.WriteHeader(http.StatusOK)
			})
			p, err := activity.New(activity.Config{SessionID: "s1", WorkerID: "w1", BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.Stop() })

			p.Send(context.Background(), agent.MessageDeliveryNotice(tc.outcome, "some_reason", "d1"))

			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) && captured.Load() == nil {
				time.Sleep(5 * time.Millisecond)
			}
			body := captured.Load()
			if body == nil {
				t.Fatal("the notice produced no activity row")
			}
			var wire struct {
				Activity struct {
					Content string `json:"content"`
				} `json:"activity"`
			}
			if err := json.Unmarshal([]byte(*body), &wire); err != nil {
				t.Fatalf("decode body: %v\n%s", err, *body)
			}
			if !strings.HasPrefix(wire.Activity.Content, tc.phrase+": ") {
				t.Fatalf("activity content %q does not begin with %q", wire.Activity.Content, tc.phrase+": ")
			}
		})
	}
}
