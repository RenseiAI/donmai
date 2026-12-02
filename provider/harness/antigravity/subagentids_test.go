package antigravity

import (
	"sync"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/agent/conformance"
	"github.com/RenseiAI/donmai/runtime/span"
)

// TestSubagents_RepeatedIDsPairInSpans: a child and a grandchild repeat
// their parent's tool-call ids. Every id in the event stream is unique, a
// child's call names its delegating call by the emitted id, and the
// runner's span processor pairs each call with its own result.
func TestSubagents_RepeatedIDsPairInSpans(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	evs := drain(t, f.spawn(f.spec("", "subagent-repeat-id")))
	if err := conformance.CheckEventContract(evs); err != nil {
		t.Fatalf("event contract: %v; kinds %v", err, kinds(evs))
	}

	type call struct{ name, parent string }
	uses := map[string]call{}
	for _, ev := range evs {
		if e, ok := ev.(agent.ToolUseEvent); ok {
			if _, dup := uses[e.ToolUseID]; dup {
				t.Errorf("tool call id %q used twice", e.ToolUseID)
			}
			uses[e.ToolUseID] = call{e.ToolName, e.ParentToolUseID}
		}
	}
	want := map[string]call{
		"1":                   {"Delegate", ""},
		"stub-child-1/1":      {"Read file", "1"},
		"stub-child-1/2":      {"Delegate deeper", "1"},
		"stub-grandchild-1/1": {"Run tests", "stub-child-1/2"},
	}
	if len(uses) != len(want) {
		t.Errorf("tool calls = %+v, want %+v", uses, want)
	}
	for id, c := range want {
		if uses[id] != c {
			t.Errorf("tool call %q = %+v, want %+v", id, uses[id], c)
		}
	}

	var mu sync.Mutex
	var spans []agent.ToolSpan
	p, err := span.NewProcessor(span.ProcessorConfig{
		SessionID: "s", OrgID: "o", WorkspaceID: "w",
		Sender: span.SendFunc(func(s agent.Span) bool {
			if ts, ok := s.(agent.ToolSpan); ok {
				mu.Lock()
				spans = append(spans, ts)
				mu.Unlock()
			}
			return true
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	useSpan := map[string]string{}
	for _, ev := range evs {
		for _, out := range p.Process(ev) {
			switch e := out.(type) {
			case agent.ToolUseEvent:
				useSpan[e.ToolUseID] = e.SpanID
			case agent.ToolResultEvent:
				if e.SpanID != useSpan[e.ToolUseID] || e.ToolName != want[e.ToolUseID].name {
					t.Errorf("result of %q (%s) paired with span %s, its call's span is %s", e.ToolUseID, e.ToolName, e.SpanID, useSpan[e.ToolUseID])
				}
			}
		}
	}
	p.Finish("completed", "")
	mu.Lock()
	defer mu.Unlock()
	got := map[string]string{}
	for _, s := range spans {
		got[s.ToolUseID] = s.ToolName
		if s.SpanID != useSpan[s.ToolUseID] {
			t.Errorf("tool span %q has span id %s, its call's is %s", s.ToolUseID, s.SpanID, useSpan[s.ToolUseID])
		}
	}
	if len(spans) != len(want) {
		t.Errorf("%d tool spans, want %d: %+v", len(spans), len(want), got)
	}
	for id, c := range want {
		if got[id] != c.name {
			t.Errorf("tool span for %q is named %q, want %q", id, got[id], c.name)
		}
	}
}
