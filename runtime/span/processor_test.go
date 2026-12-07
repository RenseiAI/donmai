package span

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
)

type spanRecorder struct {
	mu    sync.Mutex
	spans []agent.Span
}

func (r *spanRecorder) Send(s agent.Span) bool {
	r.mu.Lock()
	r.spans = append(r.spans, s)
	r.mu.Unlock()
	return true
}

func (r *spanRecorder) snapshot() []agent.Span {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]agent.Span(nil), r.spans...)
}

type sequentialIDs struct {
	mu   sync.Mutex
	next uint64
}

func (g *sequentialIDs) generate(byteLen int) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.next++
	return fmt.Sprintf("%0*x", byteLen*2, g.next), nil
}

func newTestProcessor(t *testing.T, recorder *spanRecorder, now func() time.Time) *Processor {
	t.Helper()
	ids := &sequentialIDs{}
	p, err := NewProcessor(ProcessorConfig{
		SessionID:   "session-1",
		OrgID:       "org-1",
		WorkspaceID: "workspace-1",
		WorkType:    "development",
		System:      "anthropic",
		Model:       "claude-opus-4",
		Sender:      recorder,
		Now:         now,
		IDGenerator: ids.generate,
	})
	if err != nil {
		t.Fatalf("NewProcessor: %v", err)
	}
	return p
}

func TestProcessor_AggregateFallbackIsExplicitAndUnapportioned(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		cost      *agent.CostData
		in        int64
		out       int64
		cache     int64
		written   int64
		reasoning int64
	}{
		{name: "reported aggregate", cost: &agent.CostData{InputTokens: 900, OutputTokens: 120, CachedInputTokens: 400, CacheWriteTokens: 50, ReasoningTokens: 30, NumTurns: 7}, in: 900, out: 120, cache: 400, written: 50, reasoning: 30},
		{name: "usage unavailable", cost: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			recorder := &spanRecorder{}
			now := time.Unix(1_700_000_000, 0)
			p := newTestProcessor(t, recorder, func() time.Time { return now })
			out := p.Process(agent.ResultEvent{Success: true, Cost: tc.cost})
			if len(out) != 2 {
				t.Fatalf("Process(ResultEvent) returned %d events, want synthetic LLM + result", len(out))
			}
			llm, ok := out[0].(agent.LlmCallEvent)
			if !ok {
				t.Fatalf("event[0] = %T, want LlmCallEvent", out[0])
			}
			if !llm.Synthetic || llm.UsageSource != agent.LlmUsageAggregate {
				t.Fatalf("fallback provenance = synthetic:%v source:%q", llm.Synthetic, llm.UsageSource)
			}
			if llm.InputTokens != tc.in || llm.OutputTokens != tc.out || llm.CachedInputTokens != tc.cache || llm.CacheWriteTokens != tc.written || llm.ReasoningTokens != tc.reasoning {
				t.Fatalf("fallback changed aggregate counts: got %d/%d/%d/%d/%d want %d/%d/%d/%d/%d", llm.InputTokens, llm.OutputTokens, llm.CachedInputTokens, llm.CacheWriteTokens, llm.ReasoningTokens, tc.in, tc.out, tc.cache, tc.written, tc.reasoning)
			}
			if llm.PromptHash != "" || llm.ContextHash != "" {
				t.Fatalf("fallback fabricated content correlation: %+v", llm)
			}
			spans := recorder.snapshot()
			if len(spans) != 1 {
				t.Fatalf("emitted %d spans, want one LLM span", len(spans))
			}
			span, ok := spans[0].(agent.LlmCallSpan)
			if !ok {
				t.Fatalf("span = %T, want LlmCallSpan", spans[0])
			}
			if span.GenAI.UsageInputTokens != tc.in || span.GenAI.UsageOutputTokens != tc.out || span.GenAI.UsageCacheReadInputTokens != tc.cache || span.GenAI.UsageCacheWriteInputTokens != tc.written || span.GenAI.UsageReasoningTokens != tc.reasoning {
				t.Fatalf("span changed aggregate counts: %+v", span.GenAI)
			}
		})
	}
}

func TestProcessor_ProviderUsageSuppressesAggregateFallback(t *testing.T) {
	t.Parallel()
	recorder := &spanRecorder{}
	now := time.Unix(1_700_000_000, 0)
	p := newTestProcessor(t, recorder, func() time.Time { return now })
	provider := p.Process(agent.LlmCallEvent{
		InputTokens:  10,
		OutputTokens: 5,
		UsageSource:  agent.LlmUsageProvider,
	})
	if len(provider) != 1 || provider[0].(agent.LlmCallEvent).Synthetic {
		t.Fatalf("provider event was rewritten as synthetic: %#v", provider)
	}
	terminal := p.Process(agent.ResultEvent{
		Success: true,
		Cost:    &agent.CostData{InputTokens: 999, OutputTokens: 999, NumTurns: 9},
	})
	if len(terminal) != 1 {
		t.Fatalf("provider usage should suppress aggregate fallback; got %#v", terminal)
	}
	spans := recorder.snapshot()
	if len(spans) != 1 {
		t.Fatalf("emitted %d spans, want one measured LLM span", len(spans))
	}
	llm := spans[0].(agent.LlmCallSpan)
	if llm.GenAI.UsageInputTokens != 10 || llm.GenAI.UsageOutputTokens != 5 {
		t.Fatalf("provider span replaced by aggregate totals: %+v", llm.GenAI)
	}
}

func TestProcessor_CorrelatesToolUnderLlmAndSessionRoot(t *testing.T) {
	t.Parallel()
	recorder := &spanRecorder{}
	clock := time.Unix(1_700_000_000, 0)
	now := func() time.Time {
		clock = clock.Add(time.Millisecond)
		return clock
	}
	p := newTestProcessor(t, recorder, now)

	llmOut := p.Process(agent.LlmCallEvent{
		System:       "openai",
		Model:        "gpt-5-codex",
		InputTokens:  100,
		OutputTokens: 20,
		FinishReason: "tool_calls",
		UsageSource:  agent.LlmUsageProvider,
	})[0].(agent.LlmCallEvent)
	useOut := p.Process(agent.ToolUseEvent{ToolName: "Read", ToolUseID: "call-1", Input: map[string]any{"path": "README.md"}})[0].(agent.ToolUseEvent)
	resultOut := p.Process(agent.ToolResultEvent{ToolUseID: "call-1", Content: "contents"})[0].(agent.ToolResultEvent)

	if useOut.TraceID != llmOut.TraceID || useOut.ParentSpanID != llmOut.SpanID {
		t.Fatalf("tool parentage = trace:%q parent:%q, want trace:%q parent:%q", useOut.TraceID, useOut.ParentSpanID, llmOut.TraceID, llmOut.SpanID)
	}
	if resultOut.TraceID != useOut.TraceID || resultOut.SpanID != useOut.SpanID || resultOut.ParentSpanID != useOut.ParentSpanID {
		t.Fatalf("tool result lost correlation: use=%+v result=%+v", useOut, resultOut)
	}

	_ = p.Process(agent.ResultEvent{Success: true})
	p.Finish("completed", "")
	spans := recorder.snapshot()
	if len(spans) != 3 {
		t.Fatalf("emitted %d spans, want LLM + tool + session root", len(spans))
	}
	llmSpan := spans[0].(agent.LlmCallSpan)
	toolSpan := spans[1].(agent.ToolSpan)
	rootSpan := spans[2].(agent.SessionSpan)
	if llmSpan.ParentSpanID != rootSpan.SpanID {
		t.Fatalf("LLM parent = %q, want root %q", llmSpan.ParentSpanID, rootSpan.SpanID)
	}
	if toolSpan.ParentSpanID != llmSpan.SpanID || toolSpan.ToolUseID != "call-1" {
		t.Fatalf("tool span correlation wrong: %+v", toolSpan)
	}
	if toolSpan.TraceID != rootSpan.TraceID || llmSpan.TraceID != rootSpan.TraceID {
		t.Fatalf("trace id spine diverged: root=%s llm=%s tool=%s", rootSpan.TraceID, llmSpan.TraceID, toolSpan.TraceID)
	}
}

func TestProcessor_ConcurrentToolEventsAreRaceSafe(t *testing.T) {
	recorder := &spanRecorder{}
	var clockMu sync.Mutex
	clock := time.Unix(1_700_000_000, 0)
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		clock = clock.Add(time.Microsecond)
		return clock
	}
	p := newTestProcessor(t, recorder, now)
	p.Process(agent.LlmCallEvent{UsageSource: agent.LlmUsageProvider})

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("call-%d", i)
			p.Process(agent.ToolUseEvent{ToolName: "Read", ToolUseID: id, Input: map[string]any{}})
			p.Process(agent.ToolResultEvent{ToolUseID: id, Content: "ok"})
		}()
	}
	wg.Wait()
	p.Process(agent.ResultEvent{Success: true})
	p.Finish("completed", "")
	if got := len(recorder.snapshot()); got != 102 {
		t.Fatalf("emitted %d spans, want 1 LLM + 100 tools + 1 root", got)
	}
}

func TestProcessor_ToolCorrelationHandlesMissingAndOutOfOrderIDs(t *testing.T) {
	t.Parallel()
	recorder := &spanRecorder{}
	now := time.Unix(1_700_000_000, 0)
	p := newTestProcessor(t, recorder, func() time.Time {
		now = now.Add(time.Millisecond)
		return now
	})
	p.Process(agent.LlmCallEvent{UsageSource: agent.LlmUsageProvider})

	// Result-before-use is possible on a replayed/out-of-order event bridge.
	lateResult := p.Process(agent.ToolResultEvent{ToolName: "Bash", ToolUseID: "late-1", Content: "ok"})[0].(agent.ToolResultEvent)
	lateUse := p.Process(agent.ToolUseEvent{ToolName: "Bash", ToolUseID: "late-1", Input: map[string]any{}})[0].(agent.ToolUseEvent)
	if lateUse.SpanID != lateResult.SpanID || lateUse.ParentSpanID != lateResult.ParentSpanID {
		t.Fatalf("out-of-order correlation diverged: result=%+v use=%+v", lateResult, lateUse)
	}

	// Providers that omit toolUseId fall back to deterministic FIFO matching
	// within the active LLM call; the result must reuse the use's span id.
	noIDUse := p.Process(agent.ToolUseEvent{ToolName: "Read", Input: map[string]any{}})[0].(agent.ToolUseEvent)
	noIDResult := p.Process(agent.ToolResultEvent{ToolName: "Read", Content: "contents"})[0].(agent.ToolResultEvent)
	if noIDUse.SpanID != noIDResult.SpanID || noIDUse.ParentSpanID != noIDResult.ParentSpanID {
		t.Fatalf("missing-id correlation diverged: use=%+v result=%+v", noIDUse, noIDResult)
	}

	// A terminal event may overtake the final tool result. The processor
	// closes the orphan once, remembers its correlation, and enriches the late
	// result without emitting a duplicate span.
	terminalUse := p.Process(agent.ToolUseEvent{ToolName: "Write", ToolUseID: "terminal-late", Input: map[string]any{}})[0].(agent.ToolUseEvent)
	p.Process(agent.ResultEvent{Success: true})
	toolCountBeforeLate := 0
	for _, s := range recorder.snapshot() {
		if _, ok := s.(agent.ToolSpan); ok {
			toolCountBeforeLate++
		}
	}
	terminalResult := p.Process(agent.ToolResultEvent{ToolUseID: "terminal-late", Content: "ok"})[0].(agent.ToolResultEvent)
	if terminalResult.SpanID != terminalUse.SpanID || terminalResult.ParentSpanID != terminalUse.ParentSpanID {
		t.Fatalf("late terminal result lost correlation: use=%+v result=%+v", terminalUse, terminalResult)
	}

	spans := recorder.snapshot()
	toolCount := 0
	for _, s := range spans {
		if _, ok := s.(agent.ToolSpan); ok {
			toolCount++
		}
	}
	if toolCount != 3 || toolCount != toolCountBeforeLate {
		t.Fatalf("emitted %d tool spans after late result, want unchanged %d", toolCount, toolCountBeforeLate)
	}
}

func TestNewProcessor_RequiredFields(t *testing.T) {
	t.Parallel()
	recorder := &spanRecorder{}
	cases := []struct {
		name string
		cfg  ProcessorConfig
	}{
		{"session", ProcessorConfig{OrgID: "o", WorkspaceID: "w", Sender: recorder}},
		{"org", ProcessorConfig{SessionID: "s", WorkspaceID: "w", Sender: recorder}},
		{"workspace", ProcessorConfig{SessionID: "s", OrgID: "o", Sender: recorder}},
		{"sender", ProcessorConfig{SessionID: "s", OrgID: "o", WorkspaceID: "w"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := NewProcessor(tc.cfg); err == nil {
				t.Fatal("NewProcessor returned nil error")
			}
		})
	}
}

func TestProviderSystem_AllRuntimeHarnesses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		provider agent.ProviderName
		want     string
	}{
		{agent.ProviderClaude, "anthropic"},
		{agent.ProviderCodex, "openai"},
		{agent.ProviderGemini, "gcp.gemini"},
		{agent.ProviderOllama, "ollama"},
		{agent.ProviderOpenCode, "opencode"},
		{agent.ProviderStub, "stub"},
	}
	for _, tt := range tests {
		t.Run(string(tt.provider), func(t *testing.T) {
			t.Parallel()
			if got := ProviderSystem(tt.provider); got != tt.want {
				t.Fatalf("ProviderSystem(%q) = %q, want %q", tt.provider, got, tt.want)
			}
		})
	}
}

func TestProcessor_SubagentLifecycleEmitsSubagentSpan(t *testing.T) {
	t.Parallel()
	recorder := &spanRecorder{}
	now := time.Unix(1_700_000_000, 0)
	p := newTestProcessor(t, recorder, func() time.Time { return now })

	started := p.Process(agent.SubagentEvent{ToolName: "Agent", ToolUseID: "toolu_agent_1", Phase: agent.SubagentStarted})[0].(agent.SubagentEvent)
	if started.TraceID == "" || started.SpanID == "" || started.ParentSpanID == "" {
		t.Fatalf("started event lost correlation: %+v", started)
	}
	completed := p.Process(agent.SubagentEvent{ToolUseID: "toolu_agent_1", Phase: agent.SubagentCompleted})[0].(agent.SubagentEvent)
	if completed.SpanID != started.SpanID || completed.TraceID != started.TraceID {
		t.Fatalf("completed lost correlation: started=%+v completed=%+v", started, completed)
	}
	if completed.ToolName != "Agent" {
		t.Fatalf("completed ToolName = %q, want Agent (carried from pending)", completed.ToolName)
	}

	failed := p.Process(agent.SubagentEvent{ToolName: "Agent", ToolUseID: "toolu_agent_2", Phase: agent.SubagentStarted})[0].(agent.SubagentEvent)
	failedOut := p.Process(agent.SubagentEvent{ToolUseID: "toolu_agent_2", Phase: agent.SubagentFailed})[0].(agent.SubagentEvent)
	if failedOut.SpanID != failed.SpanID {
		t.Fatalf("failed lost correlation: started=%+v failed=%+v", failed, failedOut)
	}

	_ = p.Process(agent.ResultEvent{Success: true})
	p.Finish("completed", "")
	var subagents []agent.SubagentSpan
	for _, s := range recorder.snapshot() {
		if sub, ok := s.(agent.SubagentSpan); ok {
			subagents = append(subagents, sub)
		}
	}
	if len(subagents) != 2 {
		t.Fatalf("emitted %d subagent spans, want 2", len(subagents))
	}
	if subagents[0].Status.Code != agent.StatusOK || subagents[1].Status.Code != agent.StatusError {
		t.Fatalf("subagent span statuses wrong: %+v", subagents)
	}
	if subagents[0].Kind != agent.SpanKindSubagent || subagents[0].SpanID != started.SpanID {
		t.Fatalf("completed span correlation wrong: %+v started=%+v", subagents[0], started)
	}
	if subagents[0].TraceID == "" || subagents[0].ParentSpanID == "" {
		t.Fatalf("completed span missing trace spine: %+v", subagents[0])
	}
}

// TestValidTraceparentAcceptsAnyFlags pins that the consumer-wide
// validator keeps every well-formed 1-byte flags value: dropping a valid
// sampled context (for example flags 03) must fail here. Removing the
// flags acceptance (restricting to 00/01) turns this test red.
func TestValidTraceparentAcceptsAnyFlags(t *testing.T) {
	t.Parallel()
	const traceID = "0123456789abcdef0123456789abcdef"
	const parentID = "0123456789abcdef"
	for _, flags := range []string{"00", "01", "02", "03", "09", "ff", "FF"} {
		tp := "00-" + traceID + "-" + parentID + "-" + flags
		if !ValidTraceparent(tp) {
			t.Errorf("ValidTraceparent(%q) = false, want true", tp)
		}
	}
	for _, tp := range []string{
		"",
		"00-" + traceID + "-" + parentID + "-",
		"00-" + traceID + "-" + parentID + "-0",
		"00-" + traceID + "-" + parentID + "-000",
		"00-" + traceID + "-" + parentID + "-0g",
		"00-" + traceID + "-" + parentID + "-gg",
		"00-00000000000000000000000000000000-" + parentID + "-01",
		"00-" + traceID + "-0000000000000000-01",
		"01-" + traceID + "-" + parentID + "-01",
		"not-a-traceparent",
	} {
		if ValidTraceparent(tp) {
			t.Errorf("ValidTraceparent(%q) = true, want false", tp)
		}
	}
}

// TestValidTracestateBoundaries pins the size and character guards: a
// 512-byte value is accepted, 513 bytes are dropped, and control or
// non-ASCII bytes are rejected. Deleting the length check or either
// character bound leaves this test red.
func TestValidTracestateBoundaries(t *testing.T) {
	t.Parallel()
	if !ValidTracestate("vendor=value") {
		t.Error("ValidTracestate(vendor=value) = false, want true")
	}
	if ValidTracestate("") {
		t.Error("ValidTracestate(empty) = true, want false")
	}
	atLimit := make([]byte, maxTracestateBytes)
	for i := range atLimit {
		atLimit[i] = 'a'
	}
	if !ValidTracestate(string(atLimit)) {
		t.Errorf("ValidTracestate(%d bytes) = false, want true", maxTracestateBytes)
	}
	overLimit := string(atLimit) + "a"
	if ValidTracestate(overLimit) {
		t.Errorf("ValidTracestate(%d bytes) = true, want false", maxTracestateBytes+1)
	}
	for _, tc := range []struct {
		name  string
		state string
	}{
		{"newline", "bad\nstate"},
		{"control", "a\x01b"},
		{"del", "a\x7fb"},
		{"high-byte", "vendor=\xff"},
		{"multibyte", "vendor=\u00e9"},
	} {
		if ValidTracestate(tc.state) {
			t.Errorf("ValidTracestate(%s) = true, want false", tc.name)
		}
	}
}

// TestProcessor_JoinIdentitiesFallbackAndOmission drives the production
// processor: the session root carries the configured join identities
// verbatim, an absent storage id falls back to the session id (the
// legacy storage alias), and absent public/tracker ids stay omitted.
// Deleting the fallback or emitting an empty placeholder turns this red.
func TestProcessor_JoinIdentitiesFallbackAndOmission(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	newRoot := func(cfg ProcessorConfig) agent.SessionSpan {
		t.Helper()
		recorder := &spanRecorder{}
		if cfg.Sender == nil {
			cfg.Sender = recorder
		}
		if cfg.Now == nil {
			cfg.Now = func() time.Time { return now }
		}
		if cfg.IDGenerator == nil {
			ids := &sequentialIDs{}
			cfg.IDGenerator = ids.generate
		}
		p, err := NewProcessor(cfg)
		if err != nil {
			t.Fatalf("NewProcessor: %v", err)
		}
		p.Finish("completed", "")
		for _, s := range recorder.snapshot() {
			if root, ok := s.(agent.SessionSpan); ok {
				return root
			}
		}
		t.Fatal("no session root emitted")
		return agent.SessionSpan{}
	}
	base := ProcessorConfig{
		SessionID: "sess-1", OrgID: "org-1", WorkspaceID: "org-1",
	}
	absent := newRoot(base)
	if absent.Donmai.SessionStorageID != "sess-1" {
		t.Errorf("absent storage = %q, want session id fallback %q", absent.Donmai.SessionStorageID, "sess-1")
	}
	if absent.Donmai.SessionPublicID != "" {
		t.Errorf("absent public = %q, want omitted", absent.Donmai.SessionPublicID)
	}
	if absent.Donmai.TrackerSessionID != "" {
		t.Errorf("absent tracker = %q, want omitted", absent.Donmai.TrackerSessionID)
	}
	present := newRoot(ProcessorConfig{
		SessionID: "sess-1", OrgID: "org-1", WorkspaceID: "org-1",
		SessionStorageID: "sto-1", SessionPublicID: "pub-1", TrackerSessionID: "trk-1",
	})
	if present.Donmai.SessionStorageID != "sto-1" || present.Donmai.SessionPublicID != "pub-1" || present.Donmai.TrackerSessionID != "trk-1" {
		t.Errorf("present join identities not preserved verbatim: %+v", present.Donmai)
	}
}

// TestProcessor_DispatchCorrelation drives NewProcessor->Process->Finish:
// a valid parent is adopted on the root with nesting and joins intact,
// while malformed parents mint a local trace with no dispatch parent.
func TestProcessor_DispatchCorrelation(t *testing.T) {
	t.Parallel()
	const traceID = "0123456789abcdef0123456789abcdef"
	const parentID = "0123456789abcdef"
	t.Run("adopt", func(t *testing.T) {
		t.Parallel()
		recorder := &spanRecorder{}
		now := time.Unix(1_700_000_000, 0)
		ids := &sequentialIDs{}
		p, err := NewProcessor(ProcessorConfig{
			SessionID: "sess-1", OrgID: "org-1", WorkspaceID: "org-1",
			Traceparent: "00-" + traceID + "-" + parentID + "-01", SessionStorageID: "sto-1", SessionPublicID: "pub-1", TrackerSessionID: "trk-1",
			Sender: recorder, Now: func() time.Time { return now }, IDGenerator: ids.generate,
		})
		if err != nil {
			t.Fatalf("NewProcessor: %v", err)
		}
		llmOut := p.Process(agent.LlmCallEvent{System: "anthropic", UsageSource: agent.LlmUsageProvider})[0].(agent.LlmCallEvent)
		useOut := p.Process(agent.ToolUseEvent{ToolName: "Read", ToolUseID: "call-1"})[0].(agent.ToolUseEvent)
		p.Process(agent.ToolResultEvent{ToolUseID: "call-1", Content: "ok"})
		p.Process(agent.ResultEvent{Success: true})
		p.Finish("completed", "")
		spans := recorder.snapshot()
		if len(spans) != 3 {
			t.Fatalf("emitted %d spans, want 3", len(spans))
		}
		llm, tool, root := spans[0].(agent.LlmCallSpan), spans[1].(agent.ToolSpan), spans[2].(agent.SessionSpan)
		if root.TraceID != traceID || root.ParentSpanID != parentID {
			t.Errorf("root %q/%q want %q/%q", root.TraceID, root.ParentSpanID, traceID, parentID)
		}
		if llm.TraceID != traceID || llm.ParentSpanID != root.SpanID || tool.TraceID != traceID || tool.ParentSpanID != llm.SpanID {
			t.Errorf("nesting broken: llm %q/%q tool %q/%q root %q", llm.TraceID, llm.ParentSpanID, tool.TraceID, tool.ParentSpanID, root.SpanID)
		}
		if llmOut.TraceID != traceID || useOut.TraceID != traceID {
			t.Errorf("events not adopted: %q %q", llmOut.TraceID, useOut.TraceID)
		}
		if root.Donmai.SessionStorageID != "sto-1" || root.Donmai.SessionPublicID != "pub-1" || root.Donmai.TrackerSessionID != "trk-1" {
			t.Errorf("joins not preserved: %+v", root.Donmai)
		}
	})
	for _, parent := range []string{
		"", "00-00000000000000000000000000000000-" + parentID + "-01", "00-" + traceID + "-0000000000000000-01",
		"00-" + traceID + "-0123456789ABCDEF-01", "01-" + traceID + "-" + parentID + "-01", "00-" + traceID + "-" + parentID + "-0g", "not-a-traceparent",
	} {
		parent := parent
		t.Run("mint/"+parent, func(t *testing.T) {
			t.Parallel()
			recorder := &spanRecorder{}
			now := time.Unix(1_700_000_000, 0)
			ids := &sequentialIDs{}
			p, err := NewProcessor(ProcessorConfig{
				SessionID: "sess-1", OrgID: "org-1", WorkspaceID: "org-1",
				Traceparent: parent, Sender: recorder, Now: func() time.Time { return now }, IDGenerator: ids.generate,
			})
			if err != nil {
				t.Fatalf("NewProcessor: %v", err)
			}
			p.Process(agent.LlmCallEvent{UsageSource: agent.LlmUsageProvider})
			p.Process(agent.ResultEvent{Success: true})
			p.Finish("completed", "")
			var root agent.SessionSpan
			found := false
			for _, s := range recorder.snapshot() {
				if r, ok := s.(agent.SessionSpan); ok {
					root, found = r, true
				}
			}
			if !found {
				t.Fatal("no root")
			}
			if root.ParentSpanID != "" {
				t.Errorf("parent %q adopted as %q", parent, root.ParentSpanID)
			}
			if !ValidTraceparent("00-"+root.TraceID+"-"+root.SpanID+"-01") || (parent != "" && root.TraceID == traceID) {
				t.Errorf("bad mint: trace=%q span=%q", root.TraceID, root.SpanID)
			}
		})
	}
}
