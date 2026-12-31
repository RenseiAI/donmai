package runner

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/interview"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/runtime/heartbeat"
)

func wakePolicy(value string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"contractVersion":"provider-policy/v1","digest":"dg","provider":"openai","harness":"codex","loginType":"own_key","switches":{"wake_inject":%q}}`, value))
}

// TestARefusedMessageIsNotAcknowledged covers a harness that takes messages
// while it runs. One
// that the policy refuses must be reported instead, like for any other harness.
func TestARefusedMessageIsNotAcknowledged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		policy   json.RawMessage
		outcomes []string
		turns    int // Of the two messages. A memory block does not count.
	}{
		{name: "refused", policy: wakePolicy("off"), outcomes: []string{"m1:provider-policy-refused", "m2:provider-policy-refused", "memory:provider-policy-refused"}},
		{name: "allowed", policy: wakePolicy("on"), outcomes: []string{"m1:delivered", "m2:delivered", "memory:delivered"}, turns: 2},
		{name: "no policy", outcomes: []string{"m1:delivered", "m2:delivered", "memory:delivered"}, turns: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			memory := heartbeat.InjectPayload{DeliveryID: "memory", Text: "a recalled block"}
			server := newMessageServer(t, message("m1"), memory, message("m2"))
			l, p := newMessageLaunch(t, server)
			p.caps.SupportsMessageInjection = true
			l.h.runner.hbInterval = 5 * time.Millisecond
			l.work.ResolvedProfile.AuthMode = agent.AuthBYOK
			l.work.ProviderPolicy = tc.policy
			p.beforeEnd = func() {
				if tc.turns > 0 {
					assertOutcomes(t, server)
					return
				}
				waitFor(t, testlimit.Hang, "the server to settle every message", func() bool { return len(server.outcomes()) == len(tc.outcomes) })
			}
			res, err := l.run(t)
			if err != nil {
				t.Fatal(err)
			}
			assertOutcomes(t, server, tc.outcomes...)
			if res.MessageTurns != tc.turns {
				t.Fatalf("message turns = %d, want %d", res.MessageTurns, tc.turns)
			}
			if tc.turns > 0 {
				return
			}
			if len(p.resumed) != 0 {
				t.Fatalf("%d refused messages started a turn", len(p.resumed))
			}
			// The session shows each refusal once.
			server.mu.Lock()
			defer server.mu.Unlock()
			var got []string
			for _, notice := range server.notices {
				got = append(got, strings.Join([]string{notice["code"], notice["deliveryId"], notice["outcome"], notice["reason"]}, " "))
			}
			slices.Sort(got)
			want := []string{
				"message_delivery m1 not_delivered provider-policy-refused",
				"message_delivery m2 not_delivered provider-policy-refused",
				"message_delivery memory not_delivered provider-policy-refused",
			}
			if !slices.Equal(got, want) {
				t.Fatalf("notices = %q, want %q", got, want)
			}
		})
	}
}

// TestWhichMessagesThePolicyHoldsBack: a person's own turn in an interview is no
// wake. A repeated offer is reported again, but shown only once.
func TestWhichMessagesThePolicyHoldsBack(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mode, kind string
		refused          bool
	}{
		{name: "message in a headless session", kind: injectKindUser, refused: true},
		{name: "memory block in a headless session", refused: true},
		{name: "a person's turn in an interview", mode: interview.InterviewRunMode, kind: injectKindUser},
		{name: "memory block in an interview", mode: interview.InterviewRunMode, refused: true},
		{name: "unknown kind in an interview", mode: interview.InterviewRunMode, kind: "other", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sink := &recordingSink{}
			qw := qwWithPolicy(t, minimalRunner(t), policyForTest(t, map[string]string{"wake_inject": "off"}), sink)
			qw.Mode = tc.mode
			var report reportedMessages
			accepted := 0
			p := policedInjects{qw: qw, report: &report, accept: func(heartbeat.InjectPayload) bool { accepted++; return true }}
			msg := heartbeat.InjectPayload{DeliveryID: "m1", Text: "text", Kind: tc.kind}
			first, second := p.offer(msg), p.offer(msg)
			if !tc.refused {
				if !first || !second || accepted != 2 || len(report.got) != 0 || len(sink.events) != 0 {
					t.Fatalf("acknowledged = %v %v, taken = %d, reported = %q, shown = %v", first, second, accepted, report.got, sink.events)
				}
				return
			}
			if first || second || accepted != 0 {
				t.Fatalf("a refused message: acknowledged = %v %v, taken = %d", first, second, accepted)
			}
			if want := []string{"m1:provider-policy-refused", "m1:provider-policy-refused"}; !slices.Equal(report.got, want) {
				t.Fatalf("reported = %q, want %q", report.got, want)
			}
			if len(sink.events) != 2 {
				t.Fatalf("shown = %v, want the refusal and the outcome once", sink.events)
			}
		})
	}
}
