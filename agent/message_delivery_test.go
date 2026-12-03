package agent_test

import (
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
