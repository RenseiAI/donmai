package activity_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/runtime/activity"
)

// timestampField matches the activity's observation time, the one field of
// a posted body that differs between sends.
var timestampField = regexp.MustCompile(`"timestamp":"[^"]*"`)

// postOne sends ev through a started poster and returns the activity POST
// body it produced, with the timestamp's value replaced by "T".
func postOne(t *testing.T, ev agent.Event) string {
	t.Helper()
	var captured atomic.Pointer[string]
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/activity") {
			body, _ := io.ReadAll(r.Body)
			s := string(body)
			captured.CompareAndSwap(nil, &s)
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

	p.Send(context.Background(), ev)

	deadline := time.Now().Add(testlimit.Hang)
	for time.Now().Before(deadline) && captured.Load() == nil {
		time.Sleep(5 * time.Millisecond)
	}
	body := captured.Load()
	if body == nil {
		t.Fatal("the event produced no activity row")
	}
	return timestampField.ReplaceAllString(*body, `"timestamp":"T"`)
}

// TestMessageDeliveryNotice_PhraseLeadsTheActivityRow: a message-delivery
// notice of each outcome reaches the activity wire as a row whose content
// begins with the outcome's fixed phrase, untrimmed and unrewritten.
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
			body := postOne(t, agent.MessageDeliveryNotice(tc.outcome, "some_reason", "d1"))
			var wire struct {
				Activity struct {
					Content string `json:"content"`
				} `json:"activity"`
			}
			if err := json.Unmarshal([]byte(body), &wire); err != nil {
				t.Fatalf("decode body: %v\n%s", err, body)
			}
			if !strings.HasPrefix(wire.Activity.Content, tc.phrase+": ") {
				t.Fatalf("activity content %q does not begin with %q", wire.Activity.Content, tc.phrase+": ")
			}
		})
	}
}

// TestActivityWire_NoticeCodeAndData pins the exact activity body of a
// notice on the closed list (agent.WireNoticeKeys): its code as noticeCode
// and its listed raw keys as noticeData, next to the unchanged type and
// content. A notice off the list, or any other event, carries neither
// field and marshals exactly as it did before they existed; an unlisted
// raw key is dropped; the message's own text never appears.
func TestActivityWire_NoticeCodeAndData(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ev   agent.Event
		want string
	}{
		{
			name: "not delivered",
			ev:   agent.MessageDeliveryNotice(agent.MessageNotDelivered, "resume_failed", "d1"),
			want: `{"workerId":"w1","activity":{"type":"warning","content":"message not delivered: resume_failed; the message never reached the agent","timestamp":"T","noticeCode":"message_delivery","noticeData":{"deliveryId":"d1","outcome":"not_delivered","reason":"resume_failed"}}}`,
		},
		{
			name: "delivery unknown",
			ev:   agent.MessageDeliveryNotice(agent.MessageDeliveryUnknown, "sent_not_confirmed", "d2"),
			want: `{"workerId":"w1","activity":{"type":"warning","content":"message delivery unknown: sent_not_confirmed; the message reached the agent but was not confirmed, the agent may have run it, and it is not sent again","timestamp":"T","noticeCode":"message_delivery","noticeData":{"deliveryId":"d2","outcome":"delivery_unknown","reason":"sent_not_confirmed"}}}`,
		},
		{
			name: "wake refused by a capability denial",
			ev:   agent.MessageDeliveryDeniedNotice("resume_failed", "d3", "delivery_unsupported", "user_prompt"),
			want: `{"workerId":"w1","activity":{"type":"warning","content":"message not delivered: resume_failed; the message never reached the agent","timestamp":"T","noticeCode":"message_delivery","noticeData":{"channel":"user_prompt","deliveryId":"d3","denial":"delivery_unsupported","outcome":"not_delivered","reason":"resume_failed"}}}`,
		},
		{
			name: "unlisted raw key is dropped",
			ev: agent.NoticeEvent{
				Severity: agent.NoticeWarning, Code: agent.MessageDeliveryNoticeCode, Text: "message not delivered: r",
				Raw: map[string]string{"outcome": "not_delivered", "reason": "r", "deliveryId": "d4", "message": "secret words"},
			},
			want: `{"workerId":"w1","activity":{"type":"warning","content":"message not delivered: r","timestamp":"T","noticeCode":"message_delivery","noticeData":{"deliveryId":"d4","outcome":"not_delivered","reason":"r"}}}`,
		},
		{
			name: "decoded raw keeps only listed string values",
			ev: agent.NoticeEvent{
				Severity: agent.NoticeWarning, Code: agent.MessageDeliveryNoticeCode, Text: "message not delivered: r",
				Raw: map[string]any{"deliveryId": "d5", "outcome": 42, "reason": map[string]any{"nested": "x"}, "extra": "secret words"},
			},
			want: `{"workerId":"w1","activity":{"type":"warning","content":"message not delivered: r","timestamp":"T","noticeCode":"message_delivery","noticeData":{"deliveryId":"d5"}}}`,
		},
		{
			name: "unlisted code sends neither field",
			ev:   agent.NoticeEvent{Severity: agent.NoticeWarning, Code: "model_reroute", Text: "rerouted", Raw: map[string]string{"from": "a", "to": "b"}},
			want: `{"workerId":"w1","activity":{"type":"warning","content":"rerouted","timestamp":"T"}}`,
		},
		{
			name: "notice without a code is unchanged",
			ev:   agent.NoticeEvent{Severity: agent.NoticeInfo, Text: "compacted"},
			want: `{"workerId":"w1","activity":{"type":"context","content":"compacted","timestamp":"T"}}`,
		},
		{
			name: "assistant text is unchanged",
			ev:   agent.AssistantTextEvent{Text: "hello"},
			want: `{"workerId":"w1","activity":{"type":"thought","content":"hello","timestamp":"T"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := postOne(t, tc.ev)
			if got != tc.want {
				t.Fatalf("activity body\n got %s\nwant %s", got, tc.want)
			}
			if strings.Contains(got, "secret words") {
				t.Fatalf("an unlisted raw value reached the wire: %s", got)
			}
		})
	}
}
