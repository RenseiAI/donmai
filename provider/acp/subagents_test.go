package acp_test

import (
	"context"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/provider/acp"
)

// TestSubagentsCapabilityAndUpdates: the subagents capability is sent only
// when Options.Subagents is set, and a subagent_update and a tool call's
// session content are typed. A subagent_update without a child id is a
// malformed known update.
func TestSubagentsCapabilityAndUpdates(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{false, true} {
		pa := newPipeAgent(t, func(o *acp.Options) { o.Subagents = on })
		go func() { _, _ = pa.client.Initialize(context.Background()) }()
		m := pa.recv()
		if got := strings.Contains(string(m["params"]), `"subagents":{}`); got != on {
			t.Fatalf("Subagents=%v: initialize params %s", on, m["params"])
		}
		pa.send(`{"jsonrpc":"2.0","id":` + string(m["id"]) + `,"result":{"protocolVersion":1}}`)
	}

	pa := newPipeAgent(t, func(o *acp.Options) { o.Subagents = true })
	pa.send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"subagent_update","sessionId":"c1","title":"Investigator"}}}`)
	pa.send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"t1","title":"Delegate","content":[{"type":"session","sessionId":"c1"}]}}}`)
	pa.send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"subagent_update","title":"no child"}}}`)
	pa.send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"next"}}}}`)
	pa.rec.waitText(t, "next")

	got := pa.rec.snapshot()
	if len(got) != 3 {
		t.Fatalf("delivered %d updates, want 3 (the malformed one dropped)", len(got))
	}
	sub := got[0].Update
	if !sub.Known() || sub.Kind != acp.UpdateSubagent || sub.Subagent == nil || sub.Subagent.SessionID != "c1" ||
		sub.Subagent.Title == nil || *sub.Subagent.Title != "Investigator" || sub.Subagent.Description != nil {
		t.Fatalf("subagent_update = %+v", sub)
	}
	tc := got[1].Update.ToolCall
	if tc == nil || len(tc.Content) != 1 || tc.Content[0].Type != acp.ToolContentSession || tc.Content[0].SessionID != "c1" {
		t.Fatalf("session content = %+v", tc)
	}
	pa.rec.mu.Lock()
	defer pa.rec.mu.Unlock()
	if len(pa.rec.protoErrs) != 1 || !strings.Contains(pa.rec.protoErrs[0].Error(), "no child sessionId") {
		t.Fatalf("protocol errors = %v", pa.rec.protoErrs)
	}
}
