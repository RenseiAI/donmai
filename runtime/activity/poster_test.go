package activity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/activity"
)

// captureLogger returns an slog.Logger writing JSON lines to buf for
// later assertion. Concurrent-safe; the JSONHandler serializes writes.
func captureLogger(buf *threadSafeBuffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// threadSafeBuffer wraps bytes.Buffer with a mutex so multiple goroutines
// can write without racing. slog's JSONHandler serializes records but
// nothing prevents tests from reading buf concurrently with handler writes.
type threadSafeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *threadSafeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *threadSafeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newServer is a tiny helper that mirrors heartbeat's test pattern.
func newServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s
}

// TestNewValidatesRequiredFields asserts the constructor rejects
// missing SessionID / BaseURL.
func TestNewValidatesRequiredFields(t *testing.T) {
	t.Parallel()
	if _, err := activity.New(activity.Config{BaseURL: "x"}); err == nil {
		t.Fatal("expected error for missing SessionID")
	}
	if _, err := activity.New(activity.Config{SessionID: "s"}); err == nil {
		t.Fatal("expected error for missing BaseURL")
	}
	if _, err := activity.New(activity.Config{SessionID: "s", BaseURL: "x"}); err != nil {
		t.Fatalf("unexpected error for valid Config: %v", err)
	}
}

// TestSendBeforeStartIsNoOp confirms Send drops events when the worker
// hasn't been started — never blocks, never sends.
func TestSendBeforeStartIsNoOp(t *testing.T) {
	t.Parallel()
	var hits atomic.Int64
	srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	p, err := activity.New(activity.Config{
		SessionID:  "s1",
		WorkerID:   "w1",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p.Send(context.Background(), agent.AssistantTextEvent{Text: "hi"})
	// No goroutine has been started — give the runtime a beat to be sure.
	time.Sleep(10 * time.Millisecond)
	if hits.Load() != 0 {
		t.Fatalf("expected zero requests before Start; got %d", hits.Load())
	}
}

// TestSuccessfulSendPostsActivityThenStatus confirms:
//   - the first successful activity POST triggers a follow-up status=running POST
//   - subsequent activities do NOT re-fire the status nudge
func TestSuccessfulSendPostsActivityThenStatus(t *testing.T) {
	t.Parallel()
	var actHits, statusHits atomic.Int64
	var lastBody atomic.Pointer[string]
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s := string(body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/activity"):
			actHits.Add(1)
			lastBody.Store(&s)
		case strings.HasSuffix(r.URL.Path, "/status"):
			statusHits.Add(1)
			if !strings.Contains(s, `"status":"running"`) {
				t.Errorf("status body missing running: %s", s)
			}
			if !strings.Contains(s, `"workerId":"w1"`) {
				t.Errorf("status body missing workerId: %s", s)
			}
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	})

	p, err := activity.New(activity.Config{
		SessionID:  "s1",
		WorkerID:   "w1",
		AuthToken:  "tok",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })

	p.Send(context.Background(), agent.AssistantTextEvent{Text: "thinking"})
	p.Send(context.Background(), agent.AssistantTextEvent{Text: "more thinking"})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if actHits.Load() >= 2 && statusHits.Load() == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if actHits.Load() < 2 {
		t.Errorf("expected >=2 activity posts; got %d", actHits.Load())
	}
	if statusHits.Load() != 1 {
		t.Errorf("expected exactly 1 status post (running nudge); got %d", statusHits.Load())
	}
	got := lastBody.Load()
	if got == nil || !strings.Contains(*got, `"type":"thought"`) {
		t.Errorf("body missing type=thought: %v", got)
	}
}

// TestInitialPromptDeliveredPostsGenericContextActivity exercises the real
// asynchronous Poster request path. The marker is observable, but its supplied
// message is never treated as prompt/transcript content.
func TestInitialPromptDeliveredPostsGenericContextActivity(t *testing.T) {
	t.Parallel()

	const privatePrompt = "private initial prompt: do not forward"
	requestBody := make(chan []byte, 1)
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/activity") {
			body, _ := io.ReadAll(r.Body)
			requestBody <- body
		}
		w.WriteHeader(http.StatusOK)
	})

	p, err := activity.New(activity.Config{
		SessionID:  "s-delivery",
		WorkerID:   "w-delivery",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })

	p.Send(context.Background(), agent.SystemEvent{
		Subtype: "interactive-initial-prompt-delivered",
		Message: privatePrompt,
	})

	var body []byte
	select {
	case body = <-requestBody:
	case <-time.After(2 * time.Second):
		t.Fatal("activity request was not received")
	}
	if bytes.Contains(body, []byte(privatePrompt)) {
		t.Fatalf("activity request leaked prompt content: %s", body)
	}
	var wire struct {
		Activity struct {
			Type    string `json:"type"`
			Content string `json:"content"`
		} `json:"activity"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("decode activity request: %v", err)
	}
	if wire.Activity.Type != "context" {
		t.Errorf("activity type = %q, want context", wire.Activity.Type)
	}
	if wire.Activity.Content != "interactive initial prompt delivered" {
		t.Errorf("activity content = %q, want generic delivery marker", wire.Activity.Content)
	}
}

// TestUnauthorizedTriggersCredentialRefresh confirms that a 401 response
// triggers the next attempt to re-resolve credentials.
func TestUnauthorizedTriggersCredentialRefresh(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int64
	var capturedAuth atomic.Pointer[string]
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasSuffix(r.URL.Path, "/activity") {
			// Status nudge — accept after the activity succeeds.
			w.WriteHeader(http.StatusOK)
			return
		}
		capturedAuth.Store(&auth)
		n := attempts.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	var providerCalls atomic.Int64
	p, err := activity.New(activity.Config{
		SessionID: "s1",
		WorkerID:  "w_old",
		AuthToken: "tok-old",
		BaseURL:   srv.URL,
		CredentialProvider: func(context.Context) (activity.RuntimeCredentials, error) {
			providerCalls.Add(1)
			return activity.RuntimeCredentials{
				WorkerID:  "w_new",
				AuthToken: "tok-new",
			}, nil
		},
		HTTPClient:     srv.Client(),
		InitialBackoff: 1 * time.Millisecond,
		MaxBackoff:     1 * time.Millisecond,
		Sleep:          func(time.Duration) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })

	p.Send(context.Background(), agent.AssistantTextEvent{Text: "hi"})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if attempts.Load() >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if attempts.Load() < 2 {
		t.Fatalf("expected retry after 401; got %d attempts", attempts.Load())
	}
	if got := capturedAuth.Load(); got == nil || *got != "Bearer tok-new" {
		t.Fatalf("expected Bearer tok-new on retry; got %v", got)
	}
}

// TestServerErrorsRetryThenDrop confirms 5xx triggers retries up to
// MaxRetries+1 attempts before dropping.
func TestServerErrorsRetryThenDrop(t *testing.T) {
	t.Parallel()
	var hits atomic.Int64
	srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})

	logBuf := &threadSafeBuffer{}
	p, err := activity.New(activity.Config{
		SessionID:      "s1",
		WorkerID:       "w1",
		BaseURL:        srv.URL,
		HTTPClient:     srv.Client(),
		MaxRetries:     2, // 3 attempts total
		InitialBackoff: 1 * time.Millisecond,
		MaxBackoff:     1 * time.Millisecond,
		Sleep:          func(time.Duration) {},
		Logger:         captureLogger(logBuf),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })

	p.Send(context.Background(), agent.AssistantTextEvent{Text: "test"})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if hits.Load() >= 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Allow a beat for the warn log to flush after the final attempt.
	time.Sleep(50 * time.Millisecond)
	if got := hits.Load(); got != 3 {
		t.Fatalf("expected exactly 3 attempts (2 retries); got %d", got)
	}
	if !strings.Contains(logBuf.String(), "failed after retries") {
		t.Fatalf("expected drop log; got %s", logBuf.String())
	}
}

// TestNonRetryable4xxDropsImmediately confirms a 400/403/404 short-
// circuits the retry loop on the first attempt.
func TestNonRetryable4xxDropsImmediately(t *testing.T) {
	t.Parallel()
	var hits atomic.Int64
	srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	})
	logBuf := &threadSafeBuffer{}
	p, err := activity.New(activity.Config{
		SessionID:      "s1",
		WorkerID:       "w1",
		BaseURL:        srv.URL,
		HTTPClient:     srv.Client(),
		MaxRetries:     5,
		InitialBackoff: 1 * time.Millisecond,
		Sleep:          func(time.Duration) {},
		Logger:         captureLogger(logBuf),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })

	p.Send(context.Background(), agent.AssistantTextEvent{Text: "test"})

	time.Sleep(150 * time.Millisecond)
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 attempt on 400; got %d", got)
	}
	if !strings.Contains(logBuf.String(), "non-retryable") {
		t.Fatalf("expected non-retryable log; got %s", logBuf.String())
	}
}

// TestQueueFullDropsWithWarn confirms Send is non-blocking under load.
func TestQueueFullDropsWithWarn(t *testing.T) {
	t.Parallel()
	// Hold every request open until release closes; this lets us pin
	// the worker on one in-flight job and then overflow the queue.
	release := make(chan struct{})
	defer close(release)
	srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.WriteHeader(http.StatusOK)
	})
	logBuf := &threadSafeBuffer{}
	p, err := activity.New(activity.Config{
		SessionID:  "s1",
		WorkerID:   "w1",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
		QueueSize:  2,
		Logger:     captureLogger(logBuf),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })

	// First Send is picked up by the worker (blocks on <-release in the
	// handler). Next two fill the queue. The fourth must be dropped.
	for i := 0; i < 10; i++ {
		p.Send(context.Background(), agent.AssistantTextEvent{Text: "x"})
	}
	time.Sleep(50 * time.Millisecond)
	if !strings.Contains(logBuf.String(), "queue full") {
		t.Fatalf("expected queue-full warn log; got %s", logBuf.String())
	}
}

// TestStopDrainsQueue confirms Stop waits for in-flight jobs.
func TestStopDrainsQueue(t *testing.T) {
	t.Parallel()
	var hits atomic.Int64
	srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	p, err := activity.New(activity.Config{
		SessionID:        "s1",
		WorkerID:         "w1",
		BaseURL:          srv.URL,
		HTTPClient:       srv.Client(),
		StopDrainTimeout: 1 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		p.Send(context.Background(), agent.AssistantTextEvent{Text: "x"})
	}
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	// 5 activity posts + 1 status nudge after the first success.
	if got := hits.Load(); got < 5 {
		t.Fatalf("expected >=5 hits after drain; got %d", got)
	}
	// Second Stop is a no-op.
	if err := p.Stop(); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
}

// TestSendAfterStopIsNoOp confirms Send drops events post-Stop.
func TestSendAfterStopIsNoOp(t *testing.T) {
	t.Parallel()
	srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	p, err := activity.New(activity.Config{
		SessionID:  "s1",
		WorkerID:   "w1",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	// Should not panic; should not deadlock.
	p.Send(context.Background(), agent.AssistantTextEvent{Text: "post-stop"})
}

// TestEventMappingTable covers each agent.Event variant. Uses the
// public API only — Send → captured-server JSON.
func TestEventMappingTable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		event         agent.Event
		wantSent      bool
		wantType      string
		wantContent   string // substring assertion
		rejectContent string
		// wantContext is "<contextKey>=<contextValue>"; empty means the
		// activity must carry no contextKey at all.
		wantContext string
		wantTool    string
		hasInput    bool
		hasOutput   bool
	}{
		{
			name:        "Reasoning v2 -> thought from summary",
			event:       agent.ReasoningEvent{ItemID: "r1", Summary: "checking the schema", Text: "long"},
			wantSent:    true,
			wantType:    "thought",
			wantContent: "checking the schema",
		},
		{
			name:        "Plan v2 -> context marker with summary",
			event:       agent.PlanEvent{Steps: []agent.PlanStep{{Text: "read", Status: agent.PlanStepCompleted}, {Text: "edit", Status: agent.PlanStepInProgress}}},
			wantSent:    true,
			wantType:    "context",
			wantContent: "Plan 1/2 · edit",
			wantContext: "plan=Plan 1/2 · edit",
		},
		{
			name:        "Notice v2 blocked -> warning",
			event:       agent.NoticeEvent{Severity: agent.NoticeBlocked, Text: "moderation blocked: prompt/x"},
			wantSent:    true,
			wantType:    "warning",
			wantContent: "moderation blocked",
		},
		{
			name:        "Interactive request v2 -> context marker",
			event:       agent.InteractiveRequestEvent{RequestID: "q1", RequestKind: agent.RequestApproval, Prompt: "Run rm?"},
			wantSent:    true,
			wantType:    "context",
			wantContent: "Waiting for approval: Run rm?",
			wantContext: "interactiveRequest=q1",
		},
		{
			name:     "FileChange v2 -> no row (its tool result carries it)",
			event:    agent.FileChangeEvent{Files: []agent.FileChange{{Path: "a.go", Change: agent.FileUpdated}}},
			wantSent: false,
		},
		{
			name:     "Turn v2 -> no row",
			event:    agent.TurnEvent{Phase: agent.TurnStarted},
			wantSent: false,
		},
		{
			name:        "AssistantText -> thought",
			event:       agent.AssistantTextEvent{Text: "thinking out loud"},
			wantSent:    true,
			wantType:    "thought",
			wantContent: "thinking out loud",
		},
		{
			name: "ToolUse Bash -> action with summary",
			event: agent.ToolUseEvent{
				ToolName: "Bash",
				Input:    map[string]any{"command": "git status"},
			},
			wantSent:    true,
			wantType:    "action",
			wantContent: "Bash: git status",
			wantTool:    "Bash",
			hasInput:    true,
		},
		{
			name: "ToolUse Codex shell -> wrapper removed from summary",
			event: agent.ToolUseEvent{
				ToolName: "shell",
				Input:    map[string]any{"command": "/bin/zsh -lc \"rg -n TODO src\""},
			},
			wantSent:    true,
			wantType:    "action",
			wantContent: "shell: rg -n TODO src",
			wantTool:    "shell",
			hasInput:    true,
		},
		{
			name: "ToolUse Read -> action with file path",
			event: agent.ToolUseEvent{
				ToolName: "Read",
				Input:    map[string]any{"file_path": "/tmp/foo.go"},
			},
			wantSent:    true,
			wantType:    "action",
			wantContent: "Read: /tmp/foo.go",
			wantTool:    "Read",
			hasInput:    true,
		},
		{
			name: "ToolUse Agent -> action with description",
			event: agent.ToolUseEvent{
				ToolName: "Agent",
				Input:    map[string]any{"description": "research caching"},
			},
			wantSent:    true,
			wantType:    "action",
			wantContent: "Agent: research caching",
			wantTool:    "Agent",
			hasInput:    true,
		},
		{
			name: "ToolUse unknown -> action with bare name",
			event: agent.ToolUseEvent{
				ToolName: "WeirdTool",
				Input:    map[string]any{"foo": "bar"},
			},
			wantSent:    true,
			wantType:    "action",
			wantContent: "WeirdTool",
			wantTool:    "WeirdTool",
			hasInput:    true,
		},
		{
			name: "ToolResult -> action with output",
			event: agent.ToolResultEvent{
				ToolName: "Bash",
				Content:  "branch is clean",
			},
			wantSent:    true,
			wantType:    "action",
			wantContent: "Bash result",
			wantTool:    "Bash",
			hasOutput:   true,
		},
		{
			name: "Result success -> response",
			event: agent.ResultEvent{
				Success: true,
				Message: "all done",
			},
			wantSent:    true,
			wantType:    "response",
			wantContent: "all done",
		},
		{
			name: "Result success no message -> response default",
			event: agent.ResultEvent{
				Success: true,
			},
			wantSent:    true,
			wantType:    "response",
			wantContent: "Session completed",
		},
		{
			name: "Error -> error",
			event: agent.ErrorEvent{
				Message: "boom",
			},
			wantSent:    true,
			wantType:    "error",
			wantContent: "boom",
		},
		{
			name:     "Init -> skipped",
			event:    agent.InitEvent{SessionID: "x"},
			wantSent: false,
		},
		{
			name:     "System -> skipped",
			event:    agent.SystemEvent{Subtype: "compaction"},
			wantSent: false,
		},
		{
			name:          "System initial prompt delivered -> generic context",
			event:         agent.SystemEvent{Subtype: "interactive-initial-prompt-delivered", Message: "private prompt text must not cross the wire"},
			wantSent:      true,
			wantType:      "context",
			wantContent:   "interactive initial prompt delivered",
			rejectContent: "private prompt text",
		},
		{
			name:          "System output-limit refusal -> generic context",
			event:         agent.SystemEvent{Subtype: agent.SystemSubtypeToolCallRefusedOutputLimit, Message: "free-form message must not cross the wire"},
			wantSent:      true,
			wantType:      "context",
			wantContent:   "tool call refused before execution: the model's response hit its output-token limit",
			rejectContent: "free-form message",
		},
		{
			name:        "System reasoning effort configured -> context naming the level",
			event:       agent.ReasoningEffortEvent(agent.EffortMax),
			wantSent:    true,
			wantType:    "context",
			wantContent: "reasoning effort: max (as configured)",
			wantContext: "reasoningEffort=max",
		},
		{
			name:        "System reasoning effort xhigh -> context naming the level",
			event:       agent.ReasoningEffortEvent(agent.EffortXHigh),
			wantSent:    true,
			wantType:    "context",
			wantContent: "reasoning effort: xhigh (as configured)",
			wantContext: "reasoningEffort=xhigh",
		},
		{
			name:        "System reasoning effort not configured -> context saying so",
			event:       agent.ReasoningEffortEvent(""),
			wantSent:    true,
			wantType:    "context",
			wantContent: "reasoning effort: not configured; none was requested, so the harness or model default applies",
			wantContext: "reasoningEffort=not-configured",
		},
		{
			name:          "System reasoning effort unknown value -> fixed context, never the value",
			event:         agent.SystemEvent{Subtype: agent.SystemSubtypeReasoningEffort, Message: "free-form message must not cross the wire"},
			wantSent:      true,
			wantType:      "context",
			wantContent:   "reasoning effort: the configured value is not a recognized level (low, medium, high, xhigh, max)",
			rejectContent: "free-form message",
			wantContext:   "reasoningEffort=unrecognized",
		},
		{
			name:        "System applied reasoning effort low -> context naming the level",
			event:       agent.AppliedReasoningEffortEvent(agent.EffortLow),
			wantSent:    true,
			wantType:    "context",
			wantContent: "applied reasoning effort: low (as applied)",
			wantContext: "appliedReasoningEffort=low",
		},
		{
			name:        "System applied reasoning effort medium -> context naming the level",
			event:       agent.AppliedReasoningEffortEvent(agent.EffortMedium),
			wantSent:    true,
			wantType:    "context",
			wantContent: "applied reasoning effort: medium (as applied)",
			wantContext: "appliedReasoningEffort=medium",
		},
		{
			name:        "System applied reasoning effort high -> context naming the level",
			event:       agent.AppliedReasoningEffortEvent(agent.EffortHigh),
			wantSent:    true,
			wantType:    "context",
			wantContent: "applied reasoning effort: high (as applied)",
			wantContext: "appliedReasoningEffort=high",
		},
		{
			name:        "System applied reasoning effort xhigh -> context naming the level",
			event:       agent.AppliedReasoningEffortEvent(agent.EffortXHigh),
			wantSent:    true,
			wantType:    "context",
			wantContent: "applied reasoning effort: xhigh (as applied)",
			wantContext: "appliedReasoningEffort=xhigh",
		},
		{
			name:        "System applied reasoning effort configured -> context naming the level",
			event:       agent.AppliedReasoningEffortEvent(agent.EffortMax),
			wantSent:    true,
			wantType:    "context",
			wantContent: "applied reasoning effort: max (as applied)",
			wantContext: "appliedReasoningEffort=max",
		},
		{
			name:        "System applied reasoning effort minimal -> context naming the level",
			event:       agent.SystemEvent{Subtype: agent.SystemSubtypeAppliedReasoningEffort, Message: "minimal"},
			wantSent:    true,
			wantType:    "context",
			wantContent: "applied reasoning effort: minimal (as applied)",
			wantContext: "appliedReasoningEffort=minimal",
		},
		{
			name:        "System applied reasoning effort none -> context naming the level",
			event:       agent.SystemEvent{Subtype: agent.SystemSubtypeAppliedReasoningEffort, Message: "none"},
			wantSent:    true,
			wantType:    "context",
			wantContent: "applied reasoning effort: none (as applied)",
			wantContext: "appliedReasoningEffort=none",
		},
		{
			name:        "System applied reasoning effort ultra -> context naming the level",
			event:       agent.SystemEvent{Subtype: agent.SystemSubtypeAppliedReasoningEffort, Message: "ultra"},
			wantSent:    true,
			wantType:    "context",
			wantContent: "applied reasoning effort: ultra (as applied)",
			wantContext: "appliedReasoningEffort=ultra",
		},
		{
			name:        "System applied reasoning effort not configured -> context saying so",
			event:       agent.AppliedReasoningEffortEvent(""),
			wantSent:    true,
			wantType:    "context",
			wantContent: "applied reasoning effort: not configured; no applied effort was reported, so the harness or model default applies",
			wantContext: "appliedReasoningEffort=not-configured",
		},
		{
			name:          "System applied reasoning effort unknown value -> fixed context, never the value",
			event:         agent.SystemEvent{Subtype: agent.SystemSubtypeAppliedReasoningEffort, Message: "free-form message must not cross the wire"},
			wantSent:      true,
			wantType:      "context",
			wantContent:   "applied reasoning effort: the reported value is not a recognized level (minimal, low, medium, high, xhigh, max, none, ultra)",
			rejectContent: "free-form message",
			wantContext:   "appliedReasoningEffort=unrecognized",
		},
		{
			name:        "System tool call bounds configured -> context naming the bound",
			event:       agent.ToolCallBoundsEvent(300),
			wantSent:    true,
			wantType:    "context",
			wantContent: "tool call timeout: 300s",
			wantContext: "toolCallTimeoutSeconds=300",
		},
		{
			name:        "System tool call bounds not configured -> context saying so",
			event:       agent.ToolCallBoundsEvent(0),
			wantSent:    true,
			wantType:    "context",
			wantContent: "tool call timeout: not configured",
			wantContext: "toolCallTimeoutSeconds=not-configured",
		},
		{
			name:          "System tool call bounds free-form message -> fixed context, never the value",
			event:         agent.SystemEvent{Subtype: agent.SystemSubtypeToolCallBounds, Message: "free-form message must not cross the wire"},
			wantSent:      true,
			wantType:      "context",
			wantContent:   "tool call timeout: the configured value is not a positive number of seconds",
			rejectContent: "free-form message",
			wantContext:   "toolCallTimeoutSeconds=unrecognized",
		},
		{
			name:        "System harness lifecycle session start -> context naming the moment",
			event:       agent.HarnessLifecycleEvent(agent.HarnessLifecycleSessionStart),
			wantSent:    true,
			wantType:    "context",
			wantContent: "harness lifecycle: session_start",
			wantContext: "harnessLifecycle=session_start",
		},
		{
			name:        "System harness lifecycle permission request -> context naming the moment",
			event:       agent.HarnessLifecycleEvent(agent.HarnessLifecyclePermissionRequest),
			wantSent:    true,
			wantType:    "context",
			wantContent: "harness lifecycle: permission_request",
			wantContext: "harnessLifecycle=permission_request",
		},
		{
			name:          "System harness lifecycle unknown moment -> fixed context, never the value",
			event:         agent.SystemEvent{Subtype: agent.SystemSubtypeHarnessLifecycle, Message: "free-form message must not cross the wire"},
			wantSent:      true,
			wantType:      "context",
			wantContent:   "harness lifecycle: unrecognized moment",
			rejectContent: "free-form message",
			wantContext:   "harnessLifecycle=unrecognized",
		},
		{
			name:        "System signal guard refused -> context with the refusal line",
			event:       agent.SystemEvent{Subtype: "signal_guard_refused", Message: "refused pkill -f 'x': pid(s) 11 outside session scope (worktree /w)"},
			wantSent:    true,
			wantType:    "context",
			wantContent: "pattern kill refused: refused pkill -f 'x': pid(s) 11 outside session scope (worktree /w)",
			wantContext: "signalGuardRefused=refused",
		},
		{
			name:        "System signal guard degraded -> context with fixed content",
			event:       agent.SystemEvent{Subtype: "signal_guard_degraded", Message: "signal guard unavailable; pattern kills are unscoped for this run. Kill by PID."},
			wantSent:    true,
			wantType:    "context",
			wantContent: "signal guard unavailable; pattern kills are unscoped",
			wantContext: "signalGuardDegraded=degraded",
		},
		{
			name:        "System narration nudge -> context with fixed content",
			event:       agent.SystemEvent{Subtype: "narration_nudge", Message: "runner sent a narration-only continuation nudge"},
			wantSent:    true,
			wantType:    "context",
			wantContent: "runner sent a narration-only continuation nudge",
			wantContext: "narrationNudge=sent",
		},
		{
			name:     "System signal guard refused empty message -> skipped",
			event:    agent.SystemEvent{Subtype: "signal_guard_refused", Message: "  \n\t"},
			wantSent: false,
		},
		{
			name:     "System interactive start -> skipped",
			event:    agent.SystemEvent{Subtype: "interactive-session-started", Message: "started"},
			wantSent: false,
		},
		{
			name:     "System interactive end -> skipped",
			event:    agent.SystemEvent{Subtype: "interactive-session-ended", Message: "ended"},
			wantSent: false,
		},
		{
			name:        "System reasoning -> thought",
			event:       agent.SystemEvent{Subtype: "reasoning", Message: "planning the refactor"},
			wantSent:    true,
			wantType:    "thought",
			wantContent: "planning the refactor",
		},
		{
			name:        "System reasoning trims whitespace",
			event:       agent.SystemEvent{Subtype: "reasoning", Message: "  weighing options \n"},
			wantSent:    true,
			wantType:    "thought",
			wantContent: "weighing options",
		},
		{
			name:     "System reasoning empty message -> skipped",
			event:    agent.SystemEvent{Subtype: "reasoning", Message: "  \n\t"},
			wantSent: false,
		},
		{
			name:     "System turn_started -> skipped",
			event:    agent.SystemEvent{Subtype: "turn_started", Message: "turn 1"},
			wantSent: false,
		},
		{
			name:     "System command_progress -> skipped",
			event:    agent.SystemEvent{Subtype: "command_progress", Message: "running tests"},
			wantSent: false,
		},
		{
			name:     "System diff_updated -> skipped",
			event:    agent.SystemEvent{Subtype: "diff_updated", Message: "3 files changed"},
			wantSent: false,
		},
		{
			name:     "System unknown subtype with message -> skipped",
			event:    agent.SystemEvent{Subtype: "mystery", Message: "should never surface"},
			wantSent: false,
		},
		{
			name:     "ToolProgress -> skipped",
			event:    agent.ToolProgressEvent{ToolName: "Bash", ElapsedSeconds: 5},
			wantSent: false,
		},
		{
			name:     "AssistantText empty -> skipped",
			event:    agent.AssistantTextEvent{Text: "  \n"},
			wantSent: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var captured atomic.Pointer[string]
			var hits atomic.Int64
			srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/activity") {
					w.WriteHeader(http.StatusOK)
					return
				}
				body, _ := io.ReadAll(r.Body)
				s := string(body)
				captured.Store(&s)
				hits.Add(1)
				w.WriteHeader(http.StatusOK)
			})

			p, err := activity.New(activity.Config{
				SessionID:  "s1",
				WorkerID:   "w1",
				BaseURL:    srv.URL,
				HTTPClient: srv.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.Stop() })

			p.Send(context.Background(), tc.event)

			deadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(deadline) && hits.Load() == 0 {
				time.Sleep(5 * time.Millisecond)
			}
			if !tc.wantSent {
				if hits.Load() != 0 {
					t.Fatalf("expected event %q to be filtered; got %d hits", tc.name, hits.Load())
				}
				return
			}
			if hits.Load() == 0 {
				t.Fatalf("expected event %q to be sent", tc.name)
			}
			body := captured.Load()
			if body == nil {
				t.Fatal("no body captured")
			}
			// Decode and verify the activity inner shape.
			var wire struct {
				WorkerID string `json:"workerId"`
				Activity struct {
					Type       string         `json:"type"`
					Content    string         `json:"content"`
					ToolName   string         `json:"toolName"`
					ToolInput  map[string]any `json:"toolInput"`
					ToolOutput string         `json:"toolOutput"`
					Timestamp  string         `json:"timestamp"`
					ContextKey string         `json:"contextKey"`
					ContextVal string         `json:"contextValue"`
				} `json:"activity"`
			}
			if err := json.Unmarshal([]byte(*body), &wire); err != nil {
				t.Fatalf("decode body: %v\n%s", err, *body)
			}
			if wire.WorkerID != "w1" {
				t.Errorf("workerId = %q; want w1", wire.WorkerID)
			}
			if wire.Activity.Type != tc.wantType {
				t.Errorf("type = %q; want %q", wire.Activity.Type, tc.wantType)
			}
			if !strings.Contains(wire.Activity.Content, tc.wantContent) {
				t.Errorf("content = %q; want substring %q", wire.Activity.Content, tc.wantContent)
			}
			if tc.rejectContent != "" && strings.Contains(wire.Activity.Content, tc.rejectContent) {
				t.Errorf("content = %q; must not contain %q", wire.Activity.Content, tc.rejectContent)
			}
			gotContext := ""
			if wire.Activity.ContextKey != "" {
				gotContext = wire.Activity.ContextKey + "=" + wire.Activity.ContextVal
			}
			if gotContext != tc.wantContext {
				t.Errorf("context = %q; want %q", gotContext, tc.wantContext)
			}
			if tc.wantTool != "" && wire.Activity.ToolName != tc.wantTool {
				t.Errorf("toolName = %q; want %q", wire.Activity.ToolName, tc.wantTool)
			}
			if tc.hasInput && wire.Activity.ToolInput == nil {
				t.Error("expected toolInput populated")
			}
			if tc.hasOutput && wire.Activity.ToolOutput == "" {
				t.Error("expected toolOutput populated")
			}
			if wire.Activity.Timestamp == "" {
				t.Error("expected timestamp populated")
			}
		})
	}
}

// TestToolOutputTruncation pins the toolOutput cap contract: the default
// (DefaultMaxToolOutputChars) and Config-overridden caps bound the wire
// payload, negative Config disables truncation, and the middle-elision
// strategy preserves the TAIL of the output — where `gh pr create` prints
// the PR URL the platform-side parser scans for.
func TestToolOutputTruncation(t *testing.T) {
	t.Parallel()

	const prURL = "https://github.com/owner/repo/pull/42"
	head := "$ gh pr create --fill"
	noise := strings.Repeat("x", activity.DefaultMaxToolOutputChars+500)
	content := head + "\n" + noise + "\n" + prURL

	tests := []struct {
		name       string
		capConfig  int  // Config.MaxToolOutputChars
		wantMaxLen int  // 0 → no length assertion
		wantHead   bool // leading content must survive
		wantTail   bool // trailing PR URL must survive
	}{
		{
			name:       "default cap preserves head and tail",
			capConfig:  0,
			wantMaxLen: activity.DefaultMaxToolOutputChars,
			wantHead:   true,
			wantTail:   true,
		},
		{
			name:       "config override is honoured",
			capConfig:  120,
			wantMaxLen: 120,
			wantTail:   true,
		},
		{
			name:      "negative config disables truncation",
			capConfig: -1,
			wantHead:  true,
			wantTail:  true,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var captured atomic.Pointer[string]
			srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/activity") {
					w.WriteHeader(http.StatusOK)
					return
				}
				body, _ := io.ReadAll(r.Body)
				s := string(body)
				captured.Store(&s)
				w.WriteHeader(http.StatusOK)
			})
			p, err := activity.New(activity.Config{
				SessionID:          "s1",
				WorkerID:           "w1",
				BaseURL:            srv.URL,
				HTTPClient:         srv.Client(),
				MaxToolOutputChars: tc.capConfig,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.Stop() })

			p.Send(context.Background(), agent.ToolResultEvent{
				ToolName: "Bash",
				Content:  content,
			})

			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) && captured.Load() == nil {
				time.Sleep(5 * time.Millisecond)
			}
			body := captured.Load()
			if body == nil {
				t.Fatal("no body captured")
			}
			var wire struct {
				Activity struct {
					ToolOutput string `json:"toolOutput"`
				} `json:"activity"`
			}
			if err := json.Unmarshal([]byte(*body), &wire); err != nil {
				t.Fatal(err)
			}
			out := wire.Activity.ToolOutput

			if tc.wantMaxLen > 0 && len(out) > tc.wantMaxLen {
				t.Errorf("toolOutput length %d exceeds cap %d", len(out), tc.wantMaxLen)
			}
			if tc.capConfig < 0 && out != content {
				t.Errorf("negative cap must disable truncation; got %d bytes, want %d", len(out), len(content))
			}
			if tc.wantHead && !strings.HasPrefix(out, head) {
				t.Errorf("toolOutput lost its head %q:\n%s", head, out)
			}
			if tc.wantTail && !strings.HasSuffix(out, prURL) {
				t.Errorf("toolOutput lost its trailing PR URL %q:\n%s", prURL, out)
			}
		})
	}
}

// TestProviderNameAndToolUseFieldsRoundTrip pins the wire-format extension
// from ADR-2026-05-12-cross-process-hook-bus-bridge: a paired ToolUseEvent
// + ToolResultEvent must carry providerName, toolUseId, isError, and a
// non-zero durationMs through the wire payload. The platform-side hook
// bridge depends on this contract; a regression here breaks Layer 6 for
// every daemon-driven session.
func TestProviderNameAndToolUseFieldsRoundTrip(t *testing.T) {
	t.Parallel()

	type wirePayload struct {
		Activity struct {
			Type         string `json:"type"`
			ToolName     string `json:"toolName"`
			ToolUseID    string `json:"toolUseId"`
			IsError      bool   `json:"isError"`
			DurationMs   int64  `json:"durationMs"`
			ProviderName string `json:"providerName"`
			ToolOutput   string `json:"toolOutput"`
		} `json:"activity"`
	}

	var mu sync.Mutex
	var bodies []wirePayload
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/activity") {
			w.WriteHeader(http.StatusOK)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var wire wirePayload
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Errorf("unmarshal: %v", err)
		}
		mu.Lock()
		bodies = append(bodies, wire)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})

	// Make time deterministic so we can assert exact durationMs.
	var clock atomic.Int64
	clock.Store(time.Date(2026, 5, 12, 0, 0, 0, 0, time.UTC).UnixMilli())
	nowFn := func() time.Time {
		return time.UnixMilli(clock.Load()).UTC()
	}

	p, err := activity.New(activity.Config{
		SessionID:    "s1",
		WorkerID:     "w1",
		BaseURL:      srv.URL,
		HTTPClient:   srv.Client(),
		ProviderName: "claude",
		Now:          nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })

	// Send a ToolUseEvent at t0, then advance 75ms and send the matching
	// ToolResultEvent.
	p.Send(context.Background(), agent.ToolUseEvent{
		ToolName:  "Bash",
		ToolUseID: "tu_abc",
		Input:     map[string]any{"command": "ls -la"},
	})
	clock.Add(75)
	p.Send(context.Background(), agent.ToolResultEvent{
		ToolName:  "Bash",
		ToolUseID: "tu_abc",
		Content:   "total 0\n",
		IsError:   false,
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(bodies)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("expected 2 activity posts; got %d", len(bodies))
	}

	use := bodies[0].Activity
	if use.ProviderName != "claude" {
		t.Errorf("ToolUse providerName: want claude, got %q", use.ProviderName)
	}
	if use.ToolUseID != "tu_abc" {
		t.Errorf("ToolUse toolUseId: want tu_abc, got %q", use.ToolUseID)
	}
	if use.IsError {
		t.Errorf("ToolUse isError: want false, got true")
	}
	if use.DurationMs != 0 {
		t.Errorf("ToolUse durationMs: want 0 (only ToolResult carries it), got %d", use.DurationMs)
	}

	res := bodies[1].Activity
	if res.ProviderName != "claude" {
		t.Errorf("ToolResult providerName: want claude, got %q", res.ProviderName)
	}
	if res.ToolUseID != "tu_abc" {
		t.Errorf("ToolResult toolUseId: want tu_abc, got %q", res.ToolUseID)
	}
	if res.IsError {
		t.Errorf("ToolResult isError: want false, got true")
	}
	if res.DurationMs != 75 {
		t.Errorf("ToolResult durationMs: want 75, got %d", res.DurationMs)
	}
	if res.ToolOutput != "total 0\n" {
		t.Errorf("ToolResult toolOutput: want %q, got %q", "total 0\n", res.ToolOutput)
	}
}

// TestToolResultWithoutPairedUseHasZeroDuration confirms an orphan
// ToolResultEvent (no preceding ToolUseEvent in this Poster's lifetime)
// emits with durationMs=0 rather than crashing or fabricating a duration.
func TestToolResultWithoutPairedUseHasZeroDuration(t *testing.T) {
	t.Parallel()

	var captured atomic.Pointer[int64]
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/activity") {
			w.WriteHeader(http.StatusOK)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var wire struct {
			Activity struct {
				DurationMs int64 `json:"durationMs"`
			} `json:"activity"`
		}
		_ = json.Unmarshal(body, &wire)
		captured.Store(&wire.Activity.DurationMs)
		w.WriteHeader(http.StatusOK)
	})

	p, err := activity.New(activity.Config{
		SessionID:    "s1",
		WorkerID:     "w1",
		BaseURL:      srv.URL,
		HTTPClient:   srv.Client(),
		ProviderName: "claude",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })

	p.Send(context.Background(), agent.ToolResultEvent{
		ToolName:  "Bash",
		ToolUseID: "tu_orphan",
		Content:   "oops",
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && captured.Load() == nil {
		time.Sleep(5 * time.Millisecond)
	}
	got := captured.Load()
	if got == nil {
		t.Fatal("no body captured")
	}
	if *got != 0 {
		t.Fatalf("orphan ToolResult durationMs: want 0, got %d", *got)
	}
}

func TestContextUsageNoticePostsContextWithoutZeroFill(t *testing.T) {
	t.Parallel()
	used, in := 62.5, int64(125000)
	requestBody := make(chan []byte, 1)
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/activity") {
			body, _ := io.ReadAll(r.Body)
			requestBody <- body
		}
		w.WriteHeader(http.StatusOK)
	})
	p, err := activity.New(activity.Config{
		SessionID: "s-usage", WorkerID: "w1",
		BaseURL: srv.URL, HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })

	p.Send(context.Background(), agent.ContextUsageEvent{
		Harness: "claude-code", Source: agent.ContextUsageSourceStatuslineSidecar,
		NoticeKind:  agent.ContextUsageThreshold,
		UsedPercent: &used, InputTokens: &in,
		// OutputTokens + ContextWindowSize unknown: absent, never zero.
	})

	var body []byte
	select {
	case body = <-requestBody:
	case <-time.After(2 * time.Second):
		t.Fatal("activity request was not received")
	}
	var wire struct {
		Activity struct {
			Type         string `json:"type"`
			Content      string `json:"content"`
			ContextKey   string `json:"contextKey"`
			ContextValue string `json:"contextValue"`
		} `json:"activity"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("decode: %v\n%s", err, body)
	}
	if wire.Activity.Type != "context" {
		t.Errorf("type = %q, want context", wire.Activity.Type)
	}
	if wire.Activity.ContextKey != "contextUsage" {
		t.Errorf("contextKey = %q, want contextUsage", wire.Activity.ContextKey)
	}
	for _, want := range []string{"usedPercent=62.5", "inputTokens=125000"} {
		if !strings.Contains(wire.Activity.ContextValue, want) {
			t.Errorf("contextValue = %q, want substring %q", wire.Activity.ContextValue, want)
		}
	}
	for _, absent := range []string{"outputTokens", "contextWindowSize"} {
		if strings.Contains(wire.Activity.ContextValue, absent) {
			t.Errorf("contextValue = %q, must not contain %q (unknown, never zero)", wire.Activity.ContextValue, absent)
		}
	}
	if strings.Contains(string(body), `"outputTokens":0`) || strings.Contains(string(body), `"contextWindowSize":0`) {
		t.Fatalf("wire stores unknown as zero: %s", body)
	}
}

func TestPosterDispatchTraceHeaders(t *testing.T) {
	t.Parallel()
	const parent = "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"
	overlongState := "vendor=" + strings.Repeat("x", 600)
	controlState := "vendor=bad\x00state"
	for _, tc := range []struct {
		name                  string
		inParent, inState     string
		wantParent, wantState string
	}{
		{name: "both", inParent: parent, inState: "vendor=value", wantParent: parent, wantState: "vendor=value"},
		{name: "parent only", inParent: parent, wantParent: parent},
		{name: "state only", inState: "vendor=value", wantState: "vendor=value"},
		{name: "absent"},
		{name: "malformed parent with valid state", inParent: "not-a-traceparent", inState: "vendor=value", wantState: "vendor=value"},
		{name: "valid parent with overlong state", inParent: parent, inState: overlongState, wantParent: parent},
		{name: "valid parent with control-byte state", inParent: parent, inState: controlState, wantParent: parent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var attempts atomic.Int64
			var statuses atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/status") {
					statuses.Add(1)
					for name, want := range map[string]string{"traceparent": tc.wantParent, "tracestate": tc.wantState} {
						values, present := r.Header[http.CanonicalHeaderKey(name)]
						if want == "" {
							if present {
								t.Errorf("status %s unexpectedly present: %q", name, values)
							}
						} else if len(values) != 1 || values[0] != want {
							t.Errorf("status %s = %q; want [%q]", name, values, want)
						}
					}
					w.WriteHeader(http.StatusOK)
					return
				}
				if !strings.HasSuffix(r.URL.Path, "/activity") {
					w.WriteHeader(http.StatusOK)
					return
				}
				for name, want := range map[string]string{"traceparent": tc.wantParent, "tracestate": tc.wantState} {
					values, present := r.Header[http.CanonicalHeaderKey(name)]
					if want == "" {
						if present {
							t.Errorf("%s unexpectedly present: %q", name, values)
						}
					} else if len(values) != 1 || values[0] != want {
						t.Errorf("%s = %q; want [%q]", name, values, want)
					}
				}
				if attempts.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p, err := activity.New(activity.Config{
				SessionID: "session", BaseURL: srv.URL, HTTPClient: srv.Client(),
				Traceparent: tc.inParent, Tracestate: tc.inState,
				MaxRetries: 1, Sleep: func(time.Duration) {},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.Stop() })
			p.Send(context.Background(), agent.AssistantTextEvent{Text: "hello"})
			if err := p.Stop(); err != nil {
				t.Fatal(err)
			}
			if got := attempts.Load(); got != 2 {
				t.Fatalf("post attempts = %d; want 2", got)
			}
			if got := statuses.Load(); got != 1 {
				t.Fatalf("running-status posts = %d; want 1 (same context as the activity post)", got)
			}
		})
	}
}

type blockingAttemptTransport struct {
	entered     chan struct{}
	release     chan struct{}
	attempts    atomic.Int64
	mu          sync.Mutex
	deadline    time.Time
	hasDeadline bool
	errValue    error
}

func (b *blockingAttemptTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	b.attempts.Add(1)
	b.mu.Lock()
	if b.deadline.IsZero() {
		b.deadline, b.hasDeadline = req.Context().Deadline()
	}
	b.mu.Unlock()
	select {
	case b.entered <- struct{}{}:
	default:
	}
	select {
	case <-req.Context().Done():
		b.mu.Lock()
		b.errValue = req.Context().Err()
		b.mu.Unlock()
		return nil, req.Context().Err()
	case <-b.release:
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("")),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	}
}

// TestPosterInjectedClientAttemptBound pins that a poster built with an
// unbounded (zero-timeout) client still bounds every HTTP attempt with
// DefaultHTTPTimeout derived from the incoming run context: the request
// carries a positive remaining deadline, caller cancellation returns
// promptly, and an earlier parent deadline is honored instead of
// extended. Removing the attempt bound leaves the first subtest without a
// deadline; deriving the bound from Background leaves the second subtest
// hanging for the full timeout instead of the parent deadline.
func TestPosterInjectedClientAttemptBound(t *testing.T) {
	t.Parallel()
	t.Run("unbounded parent gets default bound", func(t *testing.T) {
		t.Parallel()
		rec := &blockingAttemptTransport{entered: make(chan struct{}, 1), release: make(chan struct{})}
		t.Cleanup(func() {
			select {
			case <-rec.release:
			default:
				close(rec.release)
			}
		})
		client := &http.Client{Transport: rec}
		p, err := activity.New(activity.Config{
			SessionID: "session", BaseURL: "http://activity.test", HTTPClient: client,
			MaxRetries: 1, Sleep: func(time.Duration) {},
		})
		if err != nil {
			t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := p.Start(runCtx); err != nil {
			t.Fatal(err)
		}
		p.Send(runCtx, agent.AssistantTextEvent{Text: "hello"})
		select {
		case <-rec.entered:
		case <-time.After(2 * time.Second):
			cancel()
			_ = p.Stop()
			t.Fatal("activity post did not enter blocking transport")
		}
		rec.mu.Lock()
		dl, ok := rec.deadline, rec.hasDeadline
		rec.mu.Unlock()
		if !ok {
			cancel()
			_ = p.Stop()
			t.Fatal("request has no deadline; want bound at most DefaultHTTPTimeout")
		}
		if remaining := time.Until(dl); remaining <= 0 || remaining > activity.DefaultHTTPTimeout {
			cancel()
			_ = p.Stop()
			t.Fatalf("remaining request deadline = %v; want (0, %v]", remaining, activity.DefaultHTTPTimeout)
		}
		cancel()
		stopDone := make(chan struct{})
		go func() { _ = p.Stop(); close(stopDone) }()
		select {
		case <-stopDone:
		case <-time.After(3 * time.Second):
			t.Fatal("Stop did not return within 3s of caller cancellation")
		}
		if got := rec.attempts.Load(); got < 1 {
			t.Fatalf("transport attempts = %d; want >= 1", got)
		}
	})
	t.Run("earlier parent deadline survives", func(t *testing.T) {
		t.Parallel()
		rec := &blockingAttemptTransport{entered: make(chan struct{}, 1), release: make(chan struct{})}
		t.Cleanup(func() {
			select {
			case <-rec.release:
			default:
				close(rec.release)
			}
		})
		client := &http.Client{Transport: rec}
		p, err := activity.New(activity.Config{
			SessionID: "session", BaseURL: "http://activity.test", HTTPClient: client,
			MaxRetries: 1, Sleep: func(time.Duration) {},
		})
		if err != nil {
			t.Fatal(err)
		}
		parentCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if err := p.Start(parentCtx); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		p.Send(parentCtx, agent.AssistantTextEvent{Text: "hello"})
		select {
		case <-rec.entered:
		case <-time.After(2 * time.Second):
			_ = p.Stop()
			t.Fatal("activity post did not enter blocking transport")
		}
		stopDone := make(chan struct{})
		go func() { _ = p.Stop(); close(stopDone) }()
		select {
		case <-stopDone:
		case <-time.After(3 * time.Second):
			t.Fatal("Stop did not return within 3s; parent 500ms deadline did not bound the attempt")
		}
		if elapsed := time.Since(start); elapsed >= activity.DefaultHTTPTimeout {
			t.Fatalf("stop took %v; want < %v (parent deadline must survive)", elapsed, activity.DefaultHTTPTimeout)
		}
		rec.mu.Lock()
		errValue := rec.errValue
		rec.mu.Unlock()
		if !errors.Is(errValue, context.DeadlineExceeded) {
			t.Fatalf("transport error = %v; want context.DeadlineExceeded", errValue)
		}
		if got := rec.attempts.Load(); got < 1 {
			t.Fatalf("transport attempts = %d; want >= 1", got)
		}
	})
}

// TestHarnessLifecycleUnrecognizedIsOwnConstant pins m2: the harness-lifecycle
// family has its own unrecognized sentinel, not an alias of the
// reasoning-effort family's. Deleting the constant (reverting to
// ReasoningEffortUnrecognized) fails this file to compile (RED).
func TestHarnessLifecycleUnrecognizedIsOwnConstant(t *testing.T) {
	t.Parallel()
	if activity.HarnessLifecycleUnrecognized != "unrecognized" {
		t.Fatalf("HarnessLifecycleUnrecognized = %q, want unrecognized", activity.HarnessLifecycleUnrecognized)
	}
	if got := activity.HarnessLifecycleContextValue("bogus-moment"); got != activity.HarnessLifecycleUnrecognized {
		t.Fatalf("unknown moment contextValue = %q, want the harness-lifecycle sentinel", got)
	}
	if got := activity.HarnessLifecycleContent("bogus-moment"); !strings.Contains(got, "unrecognized moment") {
		t.Fatalf("unknown moment content = %q, want the fixed unrecognized sentence", got)
	}
}

// TestAppliedReasoningEffortSentinelsAreOwnConstants pins the applied-effort
// family's key and sentinels: the applied key differs from the requested key,
// and the applied sentinels are their own constants (not aliases of the
// requested family's). Deleting them (reverting to ReasoningEffort*) fails
// this file to compile (RED).
func TestAppliedReasoningEffortSentinelsAreOwnConstants(t *testing.T) {
	t.Parallel()
	if activity.AppliedReasoningEffortContextKey != "appliedReasoningEffort" {
		t.Fatalf("AppliedReasoningEffortContextKey = %q, want appliedReasoningEffort", activity.AppliedReasoningEffortContextKey)
	}
	if activity.AppliedReasoningEffortContextKey == activity.ReasoningEffortContextKey {
		t.Fatalf("applied key must differ from the requested key %q", activity.ReasoningEffortContextKey)
	}
	if activity.AppliedReasoningEffortNotConfigured != "not-configured" {
		t.Fatalf("AppliedReasoningEffortNotConfigured = %q, want not-configured", activity.AppliedReasoningEffortNotConfigured)
	}
	if activity.AppliedReasoningEffortUnrecognized != "unrecognized" {
		t.Fatalf("AppliedReasoningEffortUnrecognized = %q, want unrecognized", activity.AppliedReasoningEffortUnrecognized)
	}
	if got := activity.AppliedReasoningEffortContextValue(""); got != activity.AppliedReasoningEffortNotConfigured {
		t.Fatalf("empty applied contextValue = %q, want the applied not-configured sentinel", got)
	}
	if got := activity.AppliedReasoningEffortContextValue("bogus-level"); got != activity.AppliedReasoningEffortUnrecognized {
		t.Fatalf("bogus applied contextValue = %q, want the applied unrecognized sentinel", got)
	}
}

// TestAppliedReasoningEffortStopDrains pins AC-3's drain half: an applied
// event enqueued before Stop still reaches the server with its own key after
// shutdown. Dropping the new subtype in the drain path fails this test (RED).
func TestAppliedReasoningEffortStopDrains(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var contexts []string
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/activity") {
			w.WriteHeader(http.StatusOK)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Activity struct {
				Type         string `json:"type"`
				Content      string `json:"content"`
				ContextKey   string `json:"contextKey"`
				ContextValue string `json:"contextValue"`
			} `json:"activity"`
		}
		if err := json.Unmarshal(raw, &body); err == nil && body.Activity.ContextKey != "" {
			mu.Lock()
			contexts = append(contexts, body.Activity.ContextKey+"="+body.Activity.ContextValue)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	})
	p, err := activity.New(activity.Config{
		SessionID: "s1", WorkerID: "w1", BaseURL: srv.URL, HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.Send(context.Background(), agent.AppliedReasoningEffortEvent(agent.EffortHigh))
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	mu.Lock()
	got := append([]string(nil), contexts...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "appliedReasoningEffort=high" {
		t.Fatalf("drained applied contexts = %q, want exactly [appliedReasoningEffort=high]", got)
	}
}

// toolResultWire is the slice of an activity post the tool-result tests read.
type toolResultWire struct {
	Content    string `json:"content"`
	ToolName   string `json:"toolName"`
	ToolOutput string `json:"toolOutput"`
}

// postToolCall sends one call and its result through a started poster and
// returns the posted result activity.
func postToolCall(t *testing.T, use agent.ToolUseEvent, result agent.ToolResultEvent) toolResultWire {
	t.Helper()
	var mu sync.Mutex
	var bodies []toolResultWire
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/activity") {
			raw, _ := io.ReadAll(r.Body)
			var b struct {
				Activity toolResultWire `json:"activity"`
			}
			_ = json.Unmarshal(raw, &b)
			mu.Lock()
			bodies = append(bodies, b.Activity)
			mu.Unlock()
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
	p.Send(context.Background(), use)
	p.Send(context.Background(), result)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(bodies)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("expected 2 activity posts; got %d", len(bodies))
	}
	return bodies[1]
}

// TestToolResultNamingAndOutput pins the result naming (a harness that
// reports a result by id alone, as Claude stream-json does, posts it under
// its call's tool name; an explicit result name wins) and that the poster
// forwards tool output verbatim. Plain stdout that happens to look like a
// content-part array must not be rewritten: decoding structured content is
// the harness parser's job, where the wire shape is known.
func TestToolResultNamingAndOutput(t *testing.T) {
	t.Parallel()
	const partsShapedStdout = `[{"type":"modified","path":"main.go"}]`
	for _, tc := range []struct {
		name              string
		use               agent.ToolUseEvent
		result            agent.ToolResultEvent
		wantName, wantOut string
	}{
		{
			name:     "claude bash stdout shaped like content parts",
			use:      agent.ToolUseEvent{ToolName: "Bash", ToolUseID: "tu_1", Input: map[string]any{"command": "cat changes.json"}},
			result:   agent.ToolResultEvent{ToolUseID: "tu_1", Content: partsShapedStdout},
			wantName: "Bash", wantOut: partsShapedStdout,
		},
		{
			name:     "codex shell stdout shaped like content parts",
			use:      agent.ToolUseEvent{ToolName: "shell", ToolUseID: "exec-1", Input: map[string]any{"command": "cat changes.json"}},
			result:   agent.ToolResultEvent{ToolName: "shell", ToolUseID: "exec-1", Content: partsShapedStdout + "\n"},
			wantName: "shell", wantOut: partsShapedStdout + "\n",
		},
		{
			name:     "explicit result name wins over the call name",
			use:      agent.ToolUseEvent{ToolName: "mcp__docs__search", ToolUseID: "tu_2"},
			result:   agent.ToolResultEvent{ToolName: "docs_search", ToolUseID: "tu_2", Content: "hit one"},
			wantName: "docs_search", wantOut: "hit one",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := postToolCall(t, tc.use, tc.result)
			if res.ToolName != tc.wantName || res.Content != tc.wantName+" result" || res.ToolOutput != tc.wantOut {
				t.Fatalf("result activity = %+v; want name %q and output %q", res, tc.wantName, tc.wantOut)
			}
		})
	}
}

// TestRunningNudgeCarriesTheResumeOutcome pins the activity-gated running
// post of a successor: it carries the session's resumeOutcome.
func TestRunningNudgeCarriesTheResumeOutcome(t *testing.T) {
	t.Parallel()
	var carried atomic.Bool
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/status") && strings.Contains(string(body), `"resumeOutcome":{"mode":"lossy"`) {
			carried.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	})
	conversation.SetStatusOutcome("s-resumed", &conversation.StatusOutcome{Mode: conversation.ModeLossy, Reasons: []conversation.Reason{}})
	t.Cleanup(func() { conversation.SetStatusOutcome("s-resumed", nil) })
	p, err := activity.New(activity.Config{SessionID: "s-resumed", WorkerID: "w1", AuthToken: "tok", BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })
	p.Send(context.Background(), agent.AssistantTextEvent{Text: "thinking"})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !carried.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	if !carried.Load() {
		t.Fatal("the running nudge did not carry the resume outcome")
	}
}
