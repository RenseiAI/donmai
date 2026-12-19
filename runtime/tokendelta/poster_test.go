package tokendelta

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// captureServer records every token-delta POST body it receives.
type captureServer struct {
	mu     sync.Mutex
	bodies []requestBody
	auths  []string
}

func (c *captureServer) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body requestBody
		_ = json.Unmarshal(raw, &body)
		c.mu.Lock()
		c.bodies = append(c.bodies, body)
		c.auths = append(c.auths, r.Header.Get("Authorization"))
		c.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
}

func (c *captureServer) snapshot() ([]requestBody, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := make([]requestBody, len(c.bodies))
	copy(b, c.bodies)
	a := make([]string, len(c.auths))
	copy(a, c.auths)
	return b, a
}

func (c *captureServer) totalFrames() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, b := range c.bodies {
		n += len(b.Frames)
	}
	return n
}

func newTestPoster(t *testing.T, url string, cfg Config) *Poster {
	t.Helper()
	cfg.SessionID = "sess-1"
	cfg.WorkerID = "worker-1"
	cfg.BaseURL = url
	cfg.AuthToken = "rsk_test"
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

// TestPoster_FlushOn20Frames verifies the 20-frame batching threshold: 20
// frames sent in a tight burst force exactly one flush without waiting for
// the interval timer.
func TestPoster_FlushOn20Frames(t *testing.T) {
	srvCap := &captureServer{}
	srv := httptest.NewServer(srvCap.handler())
	defer srv.Close()

	// Long interval so only the frame-count threshold can trigger the flush.
	p := newTestPoster(t, srv.URL, Config{
		FlushInterval: time.Hour,
		FlushFrames:   20,
		HTTPClient:    srv.Client(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = p.Start(ctx)
	p.SetTurn("turn-1")

	for i := 0; i < 20; i++ {
		p.Send(Frame{Index: i, Text: "tok"})
	}

	// The 20th frame triggers a flush; poll for it.
	waitForFrames(t, srvCap, 20, 2*time.Second)

	bodies, auths := srvCap.snapshot()
	if len(bodies) != 1 {
		t.Fatalf("expected exactly 1 batched POST, got %d", len(bodies))
	}
	if len(bodies[0].Frames) != 20 {
		t.Fatalf("expected 20 frames in the batch, got %d", len(bodies[0].Frames))
	}
	if bodies[0].TurnID != "turn-1" {
		t.Fatalf("turnId = %q; want turn-1", bodies[0].TurnID)
	}
	if auths[0] != "Bearer rsk_test" {
		t.Fatalf("auth header = %q; want Bearer rsk_test", auths[0])
	}
	_ = p.Stop()
}

// TestPoster_FlushOnInterval verifies the 100ms time-based flush: a single
// frame (below the 20-frame threshold) is flushed when the interval timer
// fires.
func TestPoster_FlushOnInterval(t *testing.T) {
	srvCap := &captureServer{}
	srv := httptest.NewServer(srvCap.handler())
	defer srv.Close()

	p := newTestPoster(t, srv.URL, Config{
		FlushInterval: 20 * time.Millisecond,
		FlushFrames:   1000, // unreachable — force the interval path
		HTTPClient:    srv.Client(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = p.Start(ctx)
	p.SetTurn("turn-int")

	p.Send(Frame{Index: 0, Text: "single"})

	waitForFrames(t, srvCap, 1, 2*time.Second)
	bodies, _ := srvCap.snapshot()
	if len(bodies) == 0 || len(bodies[0].Frames) != 1 {
		t.Fatalf("expected one frame flushed on the interval, got %v", bodies)
	}
	_ = p.Stop()
}

// TestPoster_DoneFrameForcesFlush verifies a terminal (done) frame flushes
// immediately so the turn's final token reaches the browser promptly.
func TestPoster_DoneFrameForcesFlush(t *testing.T) {
	srvCap := &captureServer{}
	srv := httptest.NewServer(srvCap.handler())
	defer srv.Close()

	p := newTestPoster(t, srv.URL, Config{
		FlushInterval: time.Hour, // only the done-frame path can flush
		FlushFrames:   1000,
		HTTPClient:    srv.Client(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = p.Start(ctx)
	p.SetTurn("turn-done")

	p.Send(Frame{Index: 0, Text: "hi"})
	p.Send(Frame{Index: 1, Text: "", Done: true})

	waitForFrames(t, srvCap, 2, 2*time.Second)
	bodies, _ := srvCap.snapshot()
	total := 0
	for _, b := range bodies {
		total += len(b.Frames)
	}
	if total != 2 {
		t.Fatalf("expected 2 frames flushed by the done frame, got %d", total)
	}
	_ = p.Stop()
}

// TestPoster_StopFlushesTail verifies Stop flushes any buffered frames that
// never reached a threshold.
func TestPoster_StopFlushesTail(t *testing.T) {
	srvCap := &captureServer{}
	srv := httptest.NewServer(srvCap.handler())
	defer srv.Close()

	p := newTestPoster(t, srv.URL, Config{
		FlushInterval: time.Hour, // never fires during the test
		FlushFrames:   1000,
		HTTPClient:    srv.Client(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = p.Start(ctx)
	p.SetTurn("turn-tail")

	p.Send(Frame{Index: 0, Text: "leftover"})
	_ = p.Stop() // must flush the single buffered frame

	if got := srvCap.totalFrames(); got != 1 {
		t.Fatalf("expected Stop to flush 1 tail frame, got %d", got)
	}
}

// TestPoster_New_RequiresFields asserts the constructor validation.
func TestPoster_New_RequiresFields(t *testing.T) {
	if _, err := New(Config{BaseURL: "http://x"}); err == nil {
		t.Fatal("expected error when SessionID is missing")
	}
	if _, err := New(Config{SessionID: "s"}); err == nil {
		t.Fatal("expected error when BaseURL is missing")
	}
}

// TestPoster_SendBeforeStartDropped verifies Send is a no-op before Start
// (the worker isn't draining yet, so a frame would otherwise leak into the
// buffered channel and surprise the first flush).
func TestPoster_SendBeforeStartDropped(t *testing.T) {
	srvCap := &captureServer{}
	srv := httptest.NewServer(srvCap.handler())
	defer srv.Close()

	p := newTestPoster(t, srv.URL, Config{HTTPClient: srv.Client()})
	// Send before Start — dropped.
	p.Send(Frame{Index: 0, Text: "early"})

	if got := len(p.queue); got != 0 {
		t.Fatalf("expected pre-Start Send to be dropped, queue len = %d", got)
	}
}

// waitForFrames polls srvCap until it has received at least n frames or the
// deadline elapses.
func waitForFrames(t *testing.T, srvCap *captureServer, n int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if srvCap.totalFrames() >= n {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d frames; got %d", n, srvCap.totalFrames())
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
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/token-delta") {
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
			p, err := New(Config{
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
			p.Send(Frame{Index: 0, Text: "hello", Done: true})
			if err := p.Stop(); err != nil {
				t.Fatal(err)
			}
			if got := attempts.Load(); got != 2 {
				t.Fatalf("post attempts = %d; want 2", got)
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
// promptly with a bounded Stop, and an earlier parent deadline is honored
// instead of extended. Removing the attempt bound leaves the first subtest
// without a deadline; deriving the bound from Background leaves the second
// subtest hanging for the full timeout instead of the parent deadline.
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
		p, err := New(Config{
			SessionID: "session", BaseURL: "http://tokendelta.test", HTTPClient: client,
			FlushInterval: time.Hour, MaxRetries: 1, Sleep: func(time.Duration) {},
		})
		if err != nil {
			t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := p.Start(runCtx); err != nil {
			t.Fatal(err)
		}
		p.Send(Frame{Index: 0, Text: "hello", Done: true})
		select {
		case <-rec.entered:
		case <-time.After(2 * time.Second):
			cancel()
			_ = p.Stop()
			t.Fatal("token-delta flush did not enter blocking transport")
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
		p, err := New(Config{
			SessionID: "session", BaseURL: "http://tokendelta.test", HTTPClient: client,
			FlushInterval: time.Hour, MaxRetries: 1, Sleep: func(time.Duration) {},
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
		p.Send(Frame{Index: 0, Text: "hello", Done: true})
		select {
		case <-rec.entered:
		case <-time.After(2 * time.Second):
			_ = p.Stop()
			t.Fatal("token-delta flush did not enter blocking transport")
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
