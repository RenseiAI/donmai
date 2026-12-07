package span

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
)

func sampleLlmSpan(n int) agent.LlmCallSpan {
	return agent.LlmCallSpan{
		SpanCore: agent.SpanCore{
			TraceID:           "00112233445566778899aabbccddeeff",
			SpanID:            fmt.Sprintf("%016x", n),
			ParentSpanID:      "8899aabbccddeeff",
			Kind:              agent.SpanKindLLM,
			Name:              "chat openai/gpt-5-codex",
			StartTimeUnixNano: "1700000000000000000",
			EndTimeUnixNano:   "1700000000100000000",
			Status:            agent.SpanStatus{Code: agent.StatusOK},
			Donmai: agent.DonmaiSpanExtensions{
				OrgID:       "org-1",
				WorkspaceID: "workspace-1",
				SessionID:   "session-1",
			},
		},
		GenAI: agent.GenAIAttributes{
			System:            "openai",
			RequestModel:      "gpt-5-codex",
			UsageInputTokens:  10,
			UsageOutputTokens: 5,
		},
	}
}

func TestPoster_FlushesAtBatchThreshold(t *testing.T) {
	t.Parallel()
	bodies := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != DefaultEndpointPath {
			t.Errorf("path = %q, want %q", r.URL.Path, DefaultEndpointPath)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer token-1" {
			t.Errorf("Authorization = %q", got)
		}
		body, _ := io.ReadAll(r.Body)
		bodies <- body
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)
	p, err := NewPoster(PosterConfig{
		BaseURL:       srv.URL,
		AuthToken:     "token-1",
		HTTPClient:    srv.Client(),
		FlushSpans:    2,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !p.Send(sampleLlmSpan(1)) || !p.Send(sampleLlmSpan(2)) {
		t.Fatal("Send rejected threshold batch")
	}
	select {
	case body := <-bodies:
		var got []json.RawMessage
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("decode batch: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("batch spans = %d, want 2", len(got))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("batch threshold did not flush")
	}
	_ = p.Stop()
	if p.Posted() != 2 || p.Batches() != 1 || p.Dropped() != 0 {
		t.Fatalf("stats = posted:%d batches:%d dropped:%d", p.Posted(), p.Batches(), p.Dropped())
	}
}

func TestPoster_TimerAndStopFlush(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		interval time.Duration
		stopNow  bool
	}{
		{name: "timer", interval: 5 * time.Millisecond},
		{name: "stop drain", interval: time.Hour, stopNow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			posted := make(chan struct{}, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				posted <- struct{}{}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p, err := NewPoster(PosterConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), FlushInterval: tc.interval})
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !p.Send(sampleLlmSpan(1)) {
				t.Fatal("Send rejected")
			}
			if tc.stopNow {
				_ = p.Stop()
			}
			select {
			case <-posted:
			case <-time.After(2 * time.Second):
				t.Fatal("partial batch did not flush")
			}
			_ = p.Stop()
		})
	}
}

func TestPoster_BackpressureDropsWithoutBlocking(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	p, err := NewPoster(PosterConfig{
		BaseURL:       srv.URL,
		HTTPClient:    srv.Client(),
		FlushSpans:    1,
		QueueSize:     1,
		FlushInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !p.Send(sampleLlmSpan(1)) {
		t.Fatal("first Send rejected")
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not enter blocked request")
	}
	if !p.Send(sampleLlmSpan(2)) {
		t.Fatal("second Send should fill queue")
	}
	start := time.Now()
	if p.Send(sampleLlmSpan(3)) {
		t.Fatal("third Send should be dropped on full queue")
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("backpressure path blocked the caller")
	}
	close(release)
	_ = p.Stop()
	if p.Dropped() != 1 {
		t.Fatalf("Dropped = %d, want 1", p.Dropped())
	}
}

func TestPoster_SendRacingStopIsSafe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	p, err := NewPoster(PosterConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), FlushSpans: 4})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				p.Send(sampleLlmSpan(i*100 + j + 1))
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = p.Stop()
	}()
	wg.Wait()
}

func TestPoster_GoldenFixtureElementCompatibility(t *testing.T) {
	t.Parallel()
	golden, err := os.ReadFile(filepath.Join("..", "..", "agent", "testdata", "llm_call_span.golden.json"))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	decoded, err := agent.UnmarshalSpan(golden)
	if err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	bodies := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- body
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	p, err := NewPoster(PosterConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), FlushInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !p.Send(decoded) {
		t.Fatal("Send rejected golden span")
	}
	_ = p.Stop()
	body := <-bodies
	var batch []json.RawMessage
	if err := json.Unmarshal(body, &batch); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if len(batch) != 1 {
		t.Fatalf("batch size = %d, want 1", len(batch))
	}
	var compactGolden bytes.Buffer
	if err := json.Compact(&compactGolden, golden); err != nil {
		t.Fatalf("compact golden: %v", err)
	}
	if !bytes.Equal(batch[0], compactGolden.Bytes()) {
		t.Fatalf("poster changed golden element\nwant=%s\ngot =%s", compactGolden.Bytes(), batch[0])
	}
}

func TestPoster_PermanentFailureCountsDroppedBatch(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not installed", http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	p, err := NewPoster(PosterConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), FlushInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.Send(sampleLlmSpan(1))
	_ = p.Stop()
	if p.Dropped() != 1 || p.Posted() != 0 {
		t.Fatalf("stats = dropped:%d posted:%d, want 1/0", p.Dropped(), p.Posted())
	}
}

func TestPoster_CancelledRunContextStillDrainsOnStop(t *testing.T) {
	t.Parallel()
	posted := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posted <- struct{}{}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	p, err := NewPoster(PosterConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), FlushInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := p.Start(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	if !p.Send(sampleLlmSpan(1)) {
		t.Fatal("Send rejected after caller cancellation but before Stop")
	}
	_ = p.Stop()
	select {
	case <-posted:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not drain after caller context cancellation")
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
			bodies := make(chan []byte, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Path; got != DefaultEndpointPath {
					t.Errorf("path = %q, want %q", got, DefaultEndpointPath)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer token-1" {
					t.Errorf("Authorization = %q, want %q", got, "Bearer token-1")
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
				body, _ := io.ReadAll(r.Body)
				bodies <- body
				attempts.Add(1)
				w.WriteHeader(http.StatusAccepted)
			}))
			t.Cleanup(srv.Close)
			p, err := NewPoster(PosterConfig{
				BaseURL: srv.URL, HTTPClient: srv.Client(), AuthToken: "token-1",
				Traceparent: tc.inParent, Tracestate: tc.inState,
				FlushSpans: 2, FlushInterval: time.Hour,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !p.Send(sampleLlmSpan(7)) {
				t.Fatal("Send rejected")
			}
			_ = p.Stop()
			if got := attempts.Load(); got != 1 {
				t.Fatalf("post attempts = %d; want 1", got)
			}
			if got := p.Posted(); got != 1 {
				t.Fatalf("posted = %d; want 1", got)
			}
			if got := p.Batches(); got != 1 {
				t.Fatalf("batches = %d; want 1", got)
			}
			select {
			case body := <-bodies:
				var batch []json.RawMessage
				if err := json.Unmarshal(body, &batch); err != nil {
					t.Fatalf("decode batch: %v", err)
				}
				if len(batch) != 1 {
					t.Fatalf("batch size = %d; want 1", len(batch))
				}
				want, err := agent.MarshalSpan(sampleLlmSpan(7))
				if err != nil {
					t.Fatalf("encode want span: %v", err)
				}
				if !bytes.Equal(batch[0], want) {
					t.Fatalf("span body mismatch\nwant=%s\ngot =%s", want, batch[0])
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for span POST body")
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
			StatusCode: http.StatusAccepted,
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
		p, err := NewPoster(PosterConfig{
			BaseURL: "http://span.test", HTTPClient: client,
			FlushSpans: 1, FlushInterval: time.Hour,
			Sleep: func(time.Duration) {},
		})
		if err != nil {
			t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := p.Start(runCtx); err != nil {
			t.Fatal(err)
		}
		if !p.Send(sampleLlmSpan(1)) {
			cancel()
			_ = p.Stop()
			t.Fatal("Send rejected")
		}
		select {
		case <-rec.entered:
		case <-time.After(2 * time.Second):
			cancel()
			_ = p.Stop()
			t.Fatal("threshold flush did not enter blocking transport")
		}
		rec.mu.Lock()
		dl, ok := rec.deadline, rec.hasDeadline
		rec.mu.Unlock()
		if !ok {
			cancel()
			_ = p.Stop()
			t.Fatal("request has no deadline; want bound at most DefaultHTTPTimeout")
		}
		if remaining := time.Until(dl); remaining <= 0 || remaining > DefaultHTTPTimeout {
			cancel()
			_ = p.Stop()
			t.Fatalf("remaining request deadline = %v; want (0, %v]", remaining, DefaultHTTPTimeout)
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
		p, err := NewPoster(PosterConfig{
			BaseURL: "http://span.test", HTTPClient: client,
			FlushSpans: 1, FlushInterval: time.Hour,
			Sleep: func(time.Duration) {},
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
		if !p.Send(sampleLlmSpan(2)) {
			_ = p.Stop()
			t.Fatal("Send rejected")
		}
		select {
		case <-rec.entered:
		case <-time.After(2 * time.Second):
			_ = p.Stop()
			t.Fatal("threshold flush did not enter blocking transport")
		}
		stopDone := make(chan struct{})
		go func() { _ = p.Stop(); close(stopDone) }()
		select {
		case <-stopDone:
		case <-time.After(3 * time.Second):
			t.Fatal("Stop did not return within 3s; parent 500ms deadline did not bound the attempt")
		}
		if elapsed := time.Since(start); elapsed >= DefaultHTTPTimeout {
			t.Fatalf("stop took %v; want < %v (parent deadline must survive)", elapsed, DefaultHTTPTimeout)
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

// TestPosterHangingTransportCancelled pins the cancellation bound on the
// trace ingest path: a request against an endpoint that never settles must
// return once the caller cancels, rather than holding the delivery
// goroutine (and Stop's drain) for the full client timeout.
func TestPosterHangingTransportCancelled(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
			w.WriteHeader(http.StatusAccepted)
		case <-r.Context().Done():
		}
	}))
	// LIFO cleanups: release first so the hanging handler can return,
	// then the server close. A never-settling handler does not observe
	// client cancellation promptly, so closing the server first would
	// wait on the handler while the handler waited on release.
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	p, err := NewPoster(PosterConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := agent.MarshalSpan(sampleLlmSpan(1))
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal([]json.RawMessage{encoded})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.post(ctx, body) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("hanging post returned %v; want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hanging post did not return within 5s of cancellation")
	}
}
