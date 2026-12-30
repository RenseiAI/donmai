package agent_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
)

// outcomePhrases pairs each outcome with its phrase and the other outcome's.
var outcomePhrases = []struct {
	outcome       agent.MessageDeliveryOutcome
	phrase, other string
}{
	{agent.MessageNotDelivered, agent.MessageNotDeliveredPhrase, agent.MessageDeliveryUnknownPhrase},
	{agent.MessageDeliveryUnknown, agent.MessageDeliveryUnknownPhrase, agent.MessageNotDeliveredPhrase},
}

// TestMessageDeliveryNotice_TextBeginsWithItsPhrase: a client that sees only
// the notice's text tells the outcomes apart by the fixed phrase it begins
// with; the other outcome's phrase never appears, and neither does the
// message's own text.
func TestMessageDeliveryNotice_TextBeginsWithItsPhrase(t *testing.T) {
	t.Parallel()
	for _, tc := range outcomePhrases {
		n := agent.MessageDeliveryNotice(tc.outcome, "some_reason", "d1")
		if !strings.HasPrefix(n.Text, tc.phrase+": ") {
			t.Errorf("%s notice text %q does not begin with %q", tc.outcome, n.Text, tc.phrase+": ")
		}
		if strings.Contains(n.Text, tc.other) {
			t.Errorf("%s notice text %q contains the other outcome's phrase %q", tc.outcome, n.Text, tc.other)
		}
		raw, _ := n.Raw.(map[string]string)
		if n.Code != agent.MessageDeliveryNoticeCode || raw["outcome"] != string(tc.outcome) || raw["deliveryId"] != "d1" {
			t.Errorf("%s notice code %q raw %v", tc.outcome, n.Code, raw)
		}
	}
}

// TestMessageDeliveryNotice_PhrasesAreDistinct: neither phrase contains the
// other, and both are plain lowercase ASCII, so a prefix match is
// unambiguous.
func TestMessageDeliveryNotice_PhrasesAreDistinct(t *testing.T) {
	t.Parallel()
	a, b := agent.MessageNotDeliveredPhrase, agent.MessageDeliveryUnknownPhrase
	if a == "" || b == "" || strings.Contains(a, b) || strings.Contains(b, a) {
		t.Fatalf("phrases %q and %q are not distinct", a, b)
	}
	for _, p := range []string{a, b} {
		for _, r := range p {
			if (r < 'a' || r > 'z') && r != ' ' {
				t.Fatalf("phrase %q is not plain lowercase ASCII", p)
			}
		}
	}
}

// TestWireNoticeKeys_ClosedList pins the closed list of notice codes and
// keys the activity wire may carry, and holds it equal to the keys a
// message-delivery notice actually carries: a key added to the notice, or
// to the list, without the other fails here.
func TestWireNoticeKeys_ClosedList(t *testing.T) {
	t.Parallel()
	want := map[string][]string{
		agent.MessageDeliveryNoticeCode: {"outcome", "reason", "deliveryId", "denial", "channel"},
		agent.UserTurnNoticeCode:        {"kind", "deliveryId", "textSha256", "outcome", "mayRepeat", "messageTurn"},
	}
	got := agent.WireNoticeKeys()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("closed list = %v, want %v", got, want)
	}
	carried := map[string]bool{}
	for _, n := range []agent.NoticeEvent{
		agent.MessageDeliveryNotice(agent.MessageNotDelivered, "r", "d"),
		agent.MessageDeliveryNotice(agent.MessageDeliveryUnknown, "r", "d"),
		agent.MessageDeliveryDeniedNotice("r", "d", "delivery_unsupported", "user_prompt"),
	} {
		raw, _ := n.Raw.(map[string]string)
		for k := range raw {
			carried[k] = true
		}
	}
	listed := map[string]bool{}
	for _, k := range want[agent.MessageDeliveryNoticeCode] {
		listed[k] = true
	}
	if !reflect.DeepEqual(carried, listed) {
		t.Fatalf("message-delivery notice raw keys %v, closed list %v", carried, listed)
	}
}

// TestWireNotice_OnlyListedCodesAndKeys: a notice whose code is not listed
// yields neither code nor data, a raw key not listed for its code is
// dropped (in process or decoded from JSON), and the text is never data.
func TestWireNotice_OnlyListedCodesAndKeys(t *testing.T) {
	t.Parallel()
	if code, data := agent.WireNotice(agent.NoticeEvent{Text: "rerouted", Code: "model_reroute", Raw: map[string]string{"reason": "x"}}); code != "" || data != nil {
		t.Fatalf("unlisted code = %q %v, want neither", code, data)
	}
	for _, raw := range []any{
		map[string]string{"outcome": "not_delivered", "reason": "r", "deliveryId": "d", "providerDetail": "secret", "text": "the message"},
		map[string]any{"outcome": "not_delivered", "reason": "r", "deliveryId": "d", "providerDetail": "secret", "text": "the message"},
	} {
		code, data := agent.WireNotice(agent.NoticeEvent{Text: "the message", Code: agent.MessageDeliveryNoticeCode, Raw: raw})
		want := map[string]string{"outcome": "not_delivered", "reason": "r", "deliveryId": "d"}
		if code != agent.MessageDeliveryNoticeCode || !reflect.DeepEqual(data, want) {
			t.Fatalf("WireNotice(%T) = %q %v, want %q %v", raw, code, data, agent.MessageDeliveryNoticeCode, want)
		}
	}
}

// TestWireNotice_DecodedRawKeepsOnlyStrings: a notice decoded from JSON
// carries its raw data as map[string]any; only a string value under a
// listed key is data. A number or an object under a listed key, and any
// value under an unlisted key, are dropped.
func TestWireNotice_DecodedRawKeepsOnlyStrings(t *testing.T) {
	t.Parallel()
	code, data := agent.WireNotice(agent.NoticeEvent{Code: agent.MessageDeliveryNoticeCode, Raw: map[string]any{
		"deliveryId": "d5",
		"outcome":    42,
		"reason":     map[string]any{"nested": "x"},
		"extra":      "unlisted",
	}})
	want := map[string]string{"deliveryId": "d5"}
	if code != agent.MessageDeliveryNoticeCode || !reflect.DeepEqual(data, want) {
		t.Fatalf("WireNotice = %q %v, want %q %v", code, data, agent.MessageDeliveryNoticeCode, want)
	}
}
