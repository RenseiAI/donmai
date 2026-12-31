package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/runtime/activity"
)

// Drive the production notification handler and consume its public Events
// channel. No mapper replacement: removing the dispatch must fail these tests.
func notificationHandle() *Handle {
	return newHandle(nil, nil, agent.Spec{}, HandleOptions{EventBuffer: 512})
}

func dispatch(t *testing.T, h *Handle, method, params string) []agent.Event {
	t.Helper()
	h.handleNotification(notification{Method: method, Params: json.RawMessage(params)})
	var events []agent.Event
	for {
		select {
		case event := <-h.Events():
			events = append(events, event)
		default:
			return events
		}
	}
}

func usagePayload(totalIn, totalOut, cached int64) string {
	raw, _ := json.Marshal(map[string]any{"threadId": "thread", "turnId": "turn", "tokenUsage": map[string]any{
		"total": map[string]any{"inputTokens": totalIn, "outputTokens": totalOut, "cachedInputTokens": cached, "reasoningOutputTokens": 2, "totalTokens": totalIn + totalOut},
		"last":  map[string]any{"inputTokens": 100, "outputTokens": 20, "cachedInputTokens": 30, "totalTokens": 120}, "modelContextWindow": 200,
	}})
	return string(raw)
}

func TestNotificationStreamUsage(t *testing.T) {
	t.Parallel()
	h := notificationHandle()
	dispatch(t, h, "turn/started", `{"turn":{"id":"turn"}}`)
	got := dispatch(t, h, "thread/tokenUsage/updated", usagePayload(1100, 220, 330))
	if len(got) != 2 {
		t.Fatalf("usage notification events = %d, want spend and context", len(got))
	}
	spend, ok := got[0].(agent.LlmCallEvent)
	if !ok || spend.InputTokens != 70 || spend.OutputTokens != 20 || spend.CachedInputTokens != 30 || spend.TurnCompleted {
		t.Fatalf("resumed-thread spend = %+v", got[0])
	}
	notice, ok := got[1].(agent.ContextUsageEvent)
	if !ok || notice.ContextWindowSize == nil || *notice.ContextWindowSize != 200 || notice.UsedPercent == nil || *notice.UsedPercent != 60 || *notice.InputTokens != 1100 || *notice.OutputTokens != 220 {
		t.Fatalf("context = %+v", got[1])
	}
	got = dispatch(t, h, "thread/tokenUsage/updated", usagePayload(1100, 220, 330))
	if len(got) != 1 {
		t.Fatalf("duplicate billed again: %+v", got)
	}
	got = dispatch(t, h, "thread/tokenUsage/updated", usagePayload(1200, 250, 350))
	spend, ok = got[0].(agent.LlmCallEvent)
	if !ok || spend.InputTokens != 80 || spend.OutputTokens != 30 || spend.CachedInputTokens != 20 {
		t.Fatalf("incremental spend = %+v", got)
	}
	got = dispatch(t, h, "turn/completed", `{"turn":{"id":"turn","status":"completed","usage":{"inputTokens":200,"outputTokens":50,"cachedInputTokens":50}}}`)
	if len(got) != 2 {
		t.Fatalf("completion = %+v", got)
	}
	final := got[0].(agent.LlmCallEvent)
	result := got[1].(agent.ResultEvent)
	if final.InputTokens != 0 || final.OutputTokens != 0 || !final.TurnCompleted || result.Cost.InputTokens != 150 || result.Cost.OutputTokens != 50 || result.Cost.CachedInputTokens != 50 || result.Cost.TotalCostUsd <= 0 {
		t.Fatalf("usage double-counted or missing: %+v %+v", final, result.Cost)
	}
}

func TestNotificationStreamWarningsAndProgress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ method, params, subtype, content string }{
		{"model/rerouted", `{"fromModel":"first","toModel":"second","reason":"safety"}`, "codex_model_rerouted", "second"},
		{"turn/moderationMetadata", `{"metadata":{"prompt":{"cyber_security":{"outputs":[{"is_blocked":true}]}}}}`, "codex_moderation", "Codex moderation blocked: prompt/cyber_security"},
		{"model/safetyBuffering/updated", `{"model":"first","reasons":["review"]}`, "codex_safety_buffering_started", "review"},
	} {
		t.Run(tc.method, func(t *testing.T) {
			t.Parallel()
			h := notificationHandle()
			got := dispatch(t, h, tc.method, tc.params)
			if len(got) != 1 {
				t.Fatalf("events = %+v", got)
			}
			event, ok := got[0].(agent.SystemEvent)
			if !ok || event.Subtype != tc.subtype || !strings.Contains(event.Message, tc.content) || event.Raw == nil {
				t.Fatalf("event = %+v", got[0])
			}
			if tc.method == "model/rerouted" && h.state.model != "second" {
				t.Fatalf("reroute model = %s", h.state.model)
			}
		})
	}
}

func TestNotificationStreamDeltasAreItemProgress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ method, params, tool string }{
		{"item/commandExecution/outputDelta", `{"itemId":"exec-1","delta":"line"}`, "shell"},
		{"item/fileChange/outputDelta", `{"itemId":"exec-1","delta":"patch output"}`, "file_change"},
		{"item/fileChange/patchUpdated", `{"itemId":"exec-1","changes":[{"path":"file.go","diff":"+added"}]}`, "file_change"},
		{"item/plan/delta", `{"itemId":"exec-1","delta":"next step"}`, "plan"},
	} {
		got := dispatch(t, notificationHandle(), tc.method, tc.params)
		if len(got) != 1 {
			t.Fatalf("%s: events = %+v", tc.method, got)
		}
		p, ok := got[0].(agent.ToolProgressEvent)
		if !ok || p.ItemID != "exec-1" || p.ToolName != tc.tool || p.Raw == nil {
			t.Fatalf("%s: event = %#v; want %s progress on exec-1", tc.method, got[0], tc.tool)
		}
	}
}

func TestNotificationStreamPlanUpdatedIsWholePlan(t *testing.T) {
	t.Parallel()
	got := dispatch(t, notificationHandle(), "turn/plan/updated", `{"turnId":"t","explanation":"why","plan":[{"step":"read","status":"completed"},{"step":"edit","status":"inProgress"},{"step":"test","status":"pending"}]}`)
	if len(got) != 1 {
		t.Fatalf("plan = %+v", got)
	}
	plan, ok := got[0].(agent.PlanEvent)
	if !ok || plan.Summary() != "Plan 1/3 · edit" || plan.Explanation != "why" {
		t.Fatalf("plan = %#v", got[0])
	}
	wantSteps := []agent.PlanStep{
		{Text: "read", Status: agent.PlanStepCompleted},
		{Text: "edit", Status: agent.PlanStepInProgress},
		{Text: "test", Status: agent.PlanStepPending},
	}
	if len(plan.Steps) != len(wantSteps) {
		t.Fatalf("steps = %+v", plan.Steps)
	}
	for i, want := range wantSteps {
		if plan.Steps[i] != want {
			t.Fatalf("step %d = %+v, want %+v", i, plan.Steps[i], want)
		}
	}
	if got := dispatch(t, notificationHandle(), "turn/plan/updated", `{"plan":[]}`); len(got) != 0 {
		t.Fatalf("empty plan mapped to %+v", got)
	}
}

func TestPlanAndWebSearchItemsEmitOnceOnCompletion(t *testing.T) {
	t.Parallel()
	for _, typ := range []string{"plan", "webSearch"} {
		params := `{"item":{"id":"i","type":"` + typ + `","text":"x"}}`
		if got := dispatch(t, notificationHandle(), "item/started", params); len(got) != 0 {
			t.Errorf("%s started emitted %+v", typ, got)
		}
		if got := dispatch(t, notificationHandle(), "item/completed", params); len(got) != 1 {
			t.Errorf("%s completed emitted %d events, want 1", typ, len(got))
		}
	}
}

func reasoningOf(t *testing.T, ev agent.Event) string {
	t.Helper()
	r, ok := ev.(agent.ReasoningEvent)
	if !ok {
		t.Fatalf("event %T, want ReasoningEvent", ev)
	}
	if r.Summary != "" {
		return r.Summary
	}
	return r.Text
}

func TestNotificationStreamCompaction(t *testing.T) {
	t.Parallel()
	got := dispatch(t, notificationHandle(), "thread/compacted", `{"threadId":"thread"}`)
	if len(got) != 1 {
		t.Fatalf("compaction = %+v", got)
	}
	event, ok := got[0].(agent.ContextUsageEvent)
	if !ok || event.NoticeKind != agent.ContextUsageCompaction || event.HasMeasurements() {
		t.Fatalf("compaction = %+v", got[0])
	}
}

func TestNotificationStreamReasoning(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"item/reasoning/summaryTextDelta", "item/reasoning/textDelta"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			h := notificationHandle()
			dispatch(t, h, method, `{"itemId":"r","delta":"Think "}`)
			dispatch(t, h, "item/reasoning/summaryPartAdded", `{"itemId":"r","summaryIndex":1}`)
			dispatch(t, h, method, `{"itemId":"r","delta":"carefully"}`)
			got := dispatch(t, h, "item/completed", `{"item":{"id":"r","type":"reasoning","summary":[],"content":[]}}`)
			if len(got) != 1 {
				t.Fatalf("thought = %+v", got)
			}
			if text := reasoningOf(t, got[0]); !strings.Contains(text, "Think ") || !strings.Contains(text, "carefully") {
				t.Fatalf("thought = %+v", got[0])
			}
			if len(h.state.reasoning) != 0 {
				t.Fatal("completed reasoning buffer retained")
			}
		})
	}
	h := notificationHandle()
	got := dispatch(t, h, "item/completed", `{"item":{"id":"r","type":"reasoning","summary":["first","second"],"content":[]}}`)
	if len(got) != 1 || reasoningOf(t, got[0]) != "first\nsecond" {
		t.Fatalf("native summary = %+v", got)
	}
	dispatch(t, h, "item/reasoning/textDelta", `{"itemId":"r","delta":"final thought"}`)
	got = dispatch(t, h, "turn/completed", `{"turn":{"id":"t","status":"completed"}}`)
	if len(got) != 3 || reasoningOf(t, got[0]) != "final thought" {
		t.Fatalf("turn reasoning flush = %+v", got)
	}
	if flushed, ok := got[0].(agent.ReasoningEvent); !ok || flushed.ItemID != "r" {
		t.Fatalf("flushed reasoning item id = %q, want r", flushed.ItemID)
	}
}

// A completed reasoning item that carries both a native summary and the
// full reasoning content keeps both on the typed event.
func TestNotificationStreamReasoningCompletedKeepsSummaryAndText(t *testing.T) {
	t.Parallel()
	got := dispatch(t, notificationHandle(), "item/completed", `{"item":{"id":"r","type":"reasoning","summary":["short"],"content":["full","reasoning"]}}`)
	if len(got) != 1 {
		t.Fatalf("reasoning = %+v", got)
	}
	r, ok := got[0].(agent.ReasoningEvent)
	if !ok || r.ItemID != "r" || r.Summary != "short" || r.Text != "full\nreasoning" {
		t.Fatalf("reasoning = %#v", got[0])
	}
}

func TestNotificationStreamExplicitIgnores(t *testing.T) {
	t.Parallel()
	h := notificationHandle()
	for method := range ignoredNotifications {
		for range 2 {
			if got := dispatch(t, h, method, `{}`); len(got) != 0 {
				t.Fatalf("%s emitted %+v", method, got)
			}
		}
		if h.state.ignoredCounts[method] != 2 {
			t.Fatalf("%s debug count = %d", method, h.state.ignoredCounts[method])
		}
	}
	for kind := range ignoredItems {
		got := dispatch(t, h, "item/completed", `{"item":{"type":"`+kind+`"}}`)
		if len(got) != 0 || h.state.ignoredCounts["item/"+kind] != 1 {
			t.Fatalf("%s not silently counted: %+v", kind, got)
		}
	}
	if got := dispatch(t, h, "future/notification", `{}`); len(got) != 0 || h.state.ignoredCounts["future/notification"] != 1 {
		t.Fatalf("unknown notification = %+v", got)
	}
}

func TestNotificationStreamUsageRejectsStaleAndInvalid(t *testing.T) {
	t.Parallel()
	h := notificationHandle()
	dispatch(t, h, "thread/tokenUsage/updated", usagePayload(100, 20, 30))
	for _, params := range []string{
		usagePayload(90, 10, 20),
		`{"tokenUsage":{"total":{},"last":{}}}`,
		`{"tokenUsage":{"total":{"inputTokens":-1},"last":{}}}`,
		`{"tokenUsage":{"total":{"inputTokens":5,"cachedInputTokens":6},"last":{}}}`,
		`{"tokenUsage":null}`,
		`{`,
	} {
		if got := dispatch(t, h, "thread/tokenUsage/updated", params); len(got) != 0 {
			t.Fatalf("invalid/stale usage emitted %+v", got)
		}
	}
	got := dispatch(t, h, "thread/tokenUsage/updated", usagePayload(110, 30, 30))
	if len(got) != 2 || got[0].(agent.LlmCallEvent).InputTokens != 10 {
		t.Fatalf("stale snapshot rewound baseline: %+v", got)
	}
}

func TestNotificationStreamUsageWithoutWindowAndAfterReroute(t *testing.T) {
	t.Parallel()
	h := notificationHandle()
	dispatch(t, h, "model/rerouted", `{"fromModel":"old","toModel":"gpt-5.2","reason":"safety"}`)
	var payload map[string]any
	if err := json.Unmarshal([]byte(usagePayload(100, 20, 30)), &payload); err != nil {
		t.Fatal(err)
	}
	payload["tokenUsage"].(map[string]any)["modelContextWindow"] = nil
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	got := dispatch(t, h, "thread/tokenUsage/updated", string(raw))
	if len(got) != 2 || got[0].(agent.LlmCallEvent).Model != "gpt-5.2" {
		t.Fatalf("rerouted usage = %+v", got)
	}
	notice := got[1].(agent.ContextUsageEvent)
	if notice.ContextWindowSize != nil || notice.UsedPercent != nil {
		t.Fatalf("fabricated window: %+v", notice)
	}
}

func TestNotificationStreamReasoningPrefersNativeSummary(t *testing.T) {
	t.Parallel()
	h := notificationHandle()
	dispatch(t, h, "item/reasoning/textDelta", `{"itemId":"r","delta":"raw reasoning"}`)
	dispatch(t, h, "item/reasoning/summaryTextDelta", `{"itemId":"r","delta":"partial summary"}`)
	got := dispatch(t, h, "item/completed", `{"item":{"id":"r","type":"reasoning","summary":["native summary"],"content":[]}}`)
	if len(got) != 1 || reasoningOf(t, got[0]) != "native summary" {
		t.Fatalf("summary duplicated or discarded: %+v", got)
	}
	if len(h.state.reasoning) != 0 {
		t.Fatal("buffer retained after authoritative summary")
	}
	got = dispatch(t, h, "item/completed", `{"item":{"id":"unknown","type":"futureItem"}}`)
	if len(got) != 0 || h.state.ignoredCounts["item/futureItem"] != 1 {
		t.Fatalf("unknown item not silently counted: %+v", got)
	}
}

func TestNotificationStreamGlobalIgnores(t *testing.T) {
	// Nonparallel: the default debug logger is replaced only for this test.
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	client := NewClient(io.Discard, strings.NewReader(""))
	provider := &Provider{client: client}
	provider.forwardRateLimitUpdates()
	for range 2 {
		client.dispatchNotification(rpcInbound{Method: "account/updated", Params: json.RawMessage(`{}`)}, false)
	}
	if !strings.Contains(logs.String(), `"method":"account/updated","count":2`) {
		t.Fatalf("global notification missing debug count: %s", logs.String())
	}
}

func TestNotificationStreamUsageKeepsReroutePrices(t *testing.T) {
	t.Parallel()
	h := notificationHandle()
	h.state.model = "gpt-5-codex"
	dispatch(t, h, "thread/tokenUsage/updated", usagePayload(100, 20, 30))
	dispatch(t, h, "model/rerouted", `{"fromModel":"gpt-5-codex","toModel":"gpt-5.3-codex","reason":"safety"}`)
	dispatch(t, h, "thread/tokenUsage/updated", usagePayload(200, 40, 60))
	got := dispatch(t, h, "turn/completed", `{"turn":{"id":"t","status":"completed"}}`)
	result := got[len(got)-1].(agent.ResultEvent)
	want := calculateCostUSD(70, 30, 20, "gpt-5-codex") + calculateCostUSD(70, 30, 20, "gpt-5.3-codex")
	if result.Cost.TotalCostUsd != want {
		t.Fatalf("reroute repriced earlier usage: cost=%v want=%v", result.Cost.TotalCostUsd, want)
	}
}

func TestNotificationStreamDiagnostics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, method, params, want string }{
		{"error_retry", "error", `{"threadId":"thread","turnId":"turn","willRetry":true,"error":{"message":"\u001b[31mRetrying\u001b[0m password=fixture-value\u0000"}}`, "Retrying password=[REDACTED]"},
		{"error_no_retry", "error", `{"threadId":"thread","turnId":"turn","willRetry":false,"error":{"message":"\u001b[31mFailed\u001b[0m token=fixture-value"}}`, "Failed token=[REDACTED]"},
		{"warning", "warning", `{"threadId":"thread","message":"\u001b[33mCaution\u001b[0m api_key=fixture-value\u0007"}`, "Caution api_key=[REDACTED]"},
		{"empty_error", "error", `{"error":{"message":" "}}`, "Codex error"},
		{"empty_warning", "warning", `{"message":" "}`, "Codex warning"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			received := make(chan struct{ Type, Content string }, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Activity struct{ Type, Content string }
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				received <- struct{ Type, Content string }{body.Activity.Type, body.Activity.Content}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			poster, err := activity.New(activity.Config{SessionID: "session", WorkerID: "worker", BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			if err := poster.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = poster.Stop() })
			h := notificationHandle()
			if h.handleNotification(notification{Method: tc.method, Params: json.RawMessage(tc.params)}) {
				t.Fatal("diagnostic terminated the handle")
			}
			var event agent.Event
			select {
			case event = <-h.Events():
			default:
				t.Fatal("diagnostic missing from event stream")
			}
			system, ok := event.(agent.SystemEvent)
			if !ok || system.Subtype != "codex_"+tc.method || system.Message != tc.want || system.Raw != nil {
				t.Fatalf("diagnostic = %+v", event)
			}
			select {
			case <-h.Events():
				t.Fatal("diagnostic emitted extra events")
			default:
			}
			poster.Send(context.Background(), event)
			select {
			case got := <-received:
				if got.Type != tc.method || got.Content != tc.want {
					t.Fatalf("activity = %+v", got)
				}
			case <-time.After(testlimit.Hang):
				t.Fatal("diagnostic missing from activity POST")
			}
			// Both successful and failed turns must still be decided by completion.
			for _, status := range []string{"completed", "failed", "interrupted"} {
				completion := `{"turn":{"id":"turn","status":"` + status + `","error":{"message":"completion failure"}}}`
				observed := notificationHandle()
				if observed.handleNotification(notification{Method: tc.method, Params: json.RawMessage(tc.params)}) {
					t.Fatal("diagnostic terminated turn")
				}
				<-observed.Events()
				got := dispatch(t, observed, "turn/completed", completion)
				want := dispatch(t, notificationHandle(), "turn/completed", completion)
				if len(got) != 2 || len(want) != 2 || !reflect.DeepEqual(got[1], want[1]) {
					t.Fatalf("%s outcome changed: got %+v, want %+v", status, got, want)
				}
			}
		})
	}
	for _, method := range []string{"error", "warning"} {
		for _, params := range []string{`{`, `{"message":123}`, `{"error":{"message":123}}`} {
			if got := dispatch(t, notificationHandle(), method, params); len(got) != 0 {
				t.Fatalf("malformed diagnostic emitted %+v", got)
			}
		}
	}
}

func TestNotificationStreamGlobalWarnings(t *testing.T) {
	t.Parallel()
	client := NewClient(io.Discard, strings.NewReader(""))
	first, second := notificationHandle(), notificationHandle()
	provider := &Provider{client: client, handles: map[*Handle]struct{}{first: {}, second: {}}}
	provider.forwardRateLimitUpdates()
	client.Subscribe("first", func(n notification) { first.notifyCh <- n })
	for _, params := range []string{`{"message":"global warning"}`, `{"threadId":null,"message":"global warning"}`} {
		client.dispatchNotification(rpcInbound{Method: "warning", Params: json.RawMessage(params)}, false)
		for _, h := range []*Handle{first, second} {
			select {
			case n := <-h.notifyCh:
				got := dispatch(t, h, n.Method, string(n.Params))
				if len(got) != 1 || got[0].(agent.SystemEvent).Message != "global warning" {
					t.Fatalf("global warning = %+v", got)
				}
			default:
				t.Fatal("global warning not delivered")
			}
		}
	}
	client.dispatchNotification(rpcInbound{Method: "warning", Params: json.RawMessage(`{"threadId":"first","message":"targeted warning"}`)}, false)
	select {
	case <-first.notifyCh:
	default:
		t.Fatal("targeted warning missing")
	}
	for _, method := range []string{"error", "warning"} {
		client.dispatchNotification(rpcInbound{Method: method, Params: json.RawMessage(`{"threadId":"unknown","message":"other thread"}`)}, false)
	}
	for _, h := range []*Handle{first, second} {
		select {
		case n := <-h.notifyCh:
			t.Fatalf("cross-thread diagnostic: %+v", n)
		default:
		}
	}
}

func TestNotificationStreamSafetyBufferingCollapse(t *testing.T) {
	t.Parallel()
	const buffering = `{"model":"sol","reasons":["modapi"]}`
	burst := func(n int, step time.Duration) []time.Duration {
		offsets := make([]time.Duration, n)
		for i := range offsets {
			offsets[i] = time.Duration(i) * step
		}
		return offsets
	}
	for _, tc := range []struct {
		name string
		// chunkOffsets are fake-clock offsets of each buffering chunk.
		chunkOffsets []time.Duration
		// endOffset is the fake-clock offset of the closing turn/completed.
		endOffset time.Duration
		// wantSummaries counts the periodic in-progress summaries.
		wantSummaries int
		// wantLastSummary is the substring the final summary must carry;
		// empty skips the check.
		wantLastSummary string
	}{
		{
			name:         "single chunk",
			chunkOffsets: []time.Duration{0},
			endOffset:    1500 * time.Millisecond,
		},
		{
			name:         "rapid burst of 184 chunks collapses",
			chunkOffsets: burst(184, 5*time.Millisecond),
			endOffset:    915 * time.Millisecond,
		},
		{
			name:            "long buffering emits a periodic summary at most every 10s",
			chunkOffsets:    []time.Duration{0, 5 * time.Second, 11 * time.Second, 12 * time.Second, 23 * time.Second},
			endOffset:       23 * time.Second,
			wantSummaries:   2,
			wantLastSummary: "(5 chunks so far)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := time.Now()
			now := base
			h := notificationHandle()
			h.state.now = func() time.Time { return now }
			// The first chunk emits exactly one started event.
			got := dispatch(t, h, "model/safetyBuffering/updated", buffering)
			if len(got) != 1 {
				t.Fatalf("started events = %+v", got)
			}
			started, ok := got[0].(agent.SystemEvent)
			if !ok || started.Subtype != "codex_safety_buffering_started" || !strings.Contains(started.Message, "sol") || !strings.Contains(started.Message, "modapi") {
				t.Fatalf("started = %+v", got[0])
			}
			// Later chunks stay silent unless the 10s summary interval elapses.
			summaries := 0
			for i, off := range tc.chunkOffsets[1:] {
				now = base.Add(off)
				got = dispatch(t, h, "model/safetyBuffering/updated", buffering)
				if len(got) == 0 {
					continue
				}
				if len(got) != 1 {
					t.Fatalf("chunk %d emitted %+v", i+1, got)
				}
				summary, ok := got[0].(agent.SystemEvent)
				if !ok || summary.Subtype != "codex_safety_buffering" || !strings.Contains(summary.Message, "chunks so far") {
					t.Fatalf("chunk %d summary = %+v", i+1, got[0])
				}
				summaries++
				if i == len(tc.chunkOffsets)-2 && tc.wantLastSummary != "" && !strings.Contains(summary.Message, tc.wantLastSummary) {
					t.Fatalf("last summary = %q, want %q", summary.Message, tc.wantLastSummary)
				}
			}
			if summaries != tc.wantSummaries {
				t.Fatalf("summaries = %d, want %d", summaries, tc.wantSummaries)
			}
			// The turn boundary ends the episode with the chunk count and duration.
			now = base.Add(tc.endOffset)
			got = dispatch(t, h, "turn/completed", `{"turn":{"id":"t","status":"completed"}}`)
			if len(got) != 3 {
				t.Fatalf("turn end = %+v", got)
			}
			ended, ok := got[0].(agent.SystemEvent)
			wantEnded := fmt.Sprintf("chunks=%d duration_ms=%d", len(tc.chunkOffsets), tc.endOffset.Milliseconds())
			if !ok || ended.Subtype != "codex_safety_buffering_ended" || !strings.Contains(ended.Message, wantEnded) {
				t.Fatalf("ended = %+v, want %q", got[0], wantEnded)
			}
			if _, ok := got[1].(agent.LlmCallEvent); !ok {
				t.Fatalf("turn spend missing: %+v", got[1])
			}
			if result, ok := got[2].(agent.ResultEvent); !ok || !result.Success {
				t.Fatalf("turn result changed: %+v", got[2])
			}
		})
	}
}

func TestNotificationStreamSafetyBufferingLeavesModerationAlone(t *testing.T) {
	t.Parallel()
	h := notificationHandle()
	if got := dispatch(t, h, "model/safetyBuffering/updated", `{"model":"sol","reasons":["modapi"]}`); len(got) != 1 {
		t.Fatalf("started = %+v", got)
	}
	// Malformed buffering params emit nothing and poison no episode.
	if got := dispatch(t, h, "model/safetyBuffering/updated", `{`); len(got) != 0 {
		t.Fatalf("malformed buffering emitted %+v", got)
	}
	// Moderation blocks still emit per notification, untouched by the collapse.
	for range 2 {
		got := dispatch(t, h, "turn/moderationMetadata", `{"metadata":{"prompt":{"cyber_security":{"is_blocked":true}}}}`)
		if len(got) != 1 {
			t.Fatalf("moderation = %+v", got)
		}
		event, ok := got[0].(agent.SystemEvent)
		if !ok || event.Subtype != "codex_moderation" || !strings.Contains(event.Message, "prompt/cyber_security") {
			t.Fatalf("moderation = %+v", got[0])
		}
	}
	// The chunk after the malformed payload still collapses into the open episode.
	if got := dispatch(t, h, "model/safetyBuffering/updated", `{"model":"sol","reasons":["modapi"]}`); len(got) != 0 {
		t.Fatalf("collapsed chunk emitted %+v", got)
	}
	got := dispatch(t, h, "turn/completed", `{"turn":{"id":"t","status":"completed"}}`)
	if len(got) != 3 {
		t.Fatalf("turn end = %+v", got)
	}
	ended, ok := got[0].(agent.SystemEvent)
	if !ok || ended.Subtype != "codex_safety_buffering_ended" || !strings.Contains(ended.Message, "chunks=2") {
		t.Fatalf("ended = %+v", got[0])
	}
}

func TestNotificationStreamSafetyBufferingEndsOnNextTurn(t *testing.T) {
	t.Parallel()
	base := time.Now()
	now := base
	h := notificationHandle()
	h.state.now = func() time.Time { return now }
	dispatch(t, h, "turn/started", `{"turn":{"id":"first"}}`)
	dispatch(t, h, "model/safetyBuffering/updated", `{"model":"sol","reasons":["modapi"]}`)
	now = base.Add(400 * time.Millisecond)
	if got := dispatch(t, h, "model/safetyBuffering/updated", `{"model":"sol","reasons":["modapi"]}`); len(got) != 0 {
		t.Fatalf("collapsed chunk emitted %+v", got)
	}
	// A new turn closes the previous episode before announcing itself.
	now = base.Add(800 * time.Millisecond)
	got := dispatch(t, h, "turn/started", `{"turn":{"id":"second"}}`)
	if len(got) != 2 {
		t.Fatalf("turn reset = %+v", got)
	}
	ended, ok := got[0].(agent.SystemEvent)
	if !ok || ended.Subtype != "codex_safety_buffering_ended" || !strings.Contains(ended.Message, "chunks=2 duration_ms=800") {
		t.Fatalf("previous episode = %+v", got[0])
	}
	if turn, ok := got[1].(agent.SystemEvent); !ok || turn.Subtype != "turn_started" {
		t.Fatalf("next turn missing: %+v", got[1])
	}
	// Buffering in the new turn starts a fresh episode.
	now = base.Add(900 * time.Millisecond)
	if got := dispatch(t, h, "model/safetyBuffering/updated", `{"model":"sol","reasons":["modapi"]}`); len(got) != 1 || got[0].(agent.SystemEvent).Subtype != "codex_safety_buffering_started" {
		t.Fatalf("fresh started = %+v", got)
	}
	now = base.Add(1000 * time.Millisecond)
	got = dispatch(t, h, "turn/completed", `{"turn":{"id":"second","status":"completed"}}`)
	if len(got) != 3 {
		t.Fatalf("turn end = %+v", got)
	}
	ended, ok = got[0].(agent.SystemEvent)
	if !ok || ended.Subtype != "codex_safety_buffering_ended" || !strings.Contains(ended.Message, "chunks=1 duration_ms=100") {
		t.Fatalf("fresh ended = %+v", got[0])
	}
}
