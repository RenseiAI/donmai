package acp_test

import (
	"testing"
)

// TestUsageCostNeedsAnAmount: a cost without a number amount or a
// currency is dropped and counted as malformed, its update still
// delivered; a cost of 0 is a real 0.
func TestUsageCostNeedsAnAmount(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	for _, cost := range []string{
		`{"currency":"USD"}`,
		`{"amount":null,"currency":"USD"}`,
		`{"amount":"1","currency":"USD"}`,
		`{"amount":1}`,
		`{"amount":0,"currency":"USD"}`,
	} {
		pa.send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":1,"size":2,"cost":` + cost + `}}}`)
	}
	pa.send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"next"}}}}`)
	pa.rec.waitText(t, "next")
	got := pa.rec.snapshot()
	if len(got) != 6 {
		t.Fatalf("delivered %d updates, want 6", len(got))
	}
	for i, n := range got[:4] {
		if u := n.Update.Usage; u == nil || u.Cost != nil || !u.CostMalformed || u.Used != 1 {
			t.Errorf("update %d: usage = %+v, want the cost dropped as malformed", i, u)
		}
	}
	if u := got[4].Update.Usage; u.CostMalformed || u.Cost == nil || u.Cost.Amount != 0 || u.Cost.Currency != "USD" {
		t.Errorf("a cost of 0 = %+v, want a reported 0", u)
	}
	if st := pa.client.Stats(); st.MalformedFrames != 4 {
		t.Errorf("malformed count = %d, want 4", st.MalformedFrames)
	}
}
