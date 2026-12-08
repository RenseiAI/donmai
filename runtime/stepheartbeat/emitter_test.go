package stepheartbeat_test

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

	"github.com/RenseiAI/donmai/runtime/stepheartbeat"
)

// threadSafeBuffer wraps bytes.Buffer with a mutex so a test goroutine can
// read while the emitter's logger goroutine writes. Mirrors
// runtime/activity/poster_test.go's helper.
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

// captureLogger returns an slog.Logger writing JSON lines to buf for later
// assertion. Mirrors runtime/activity/poster_test.go's helper.
func captureLogger(buf *threadSafeBuffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// newServer returns an httptest.Server whose handler is provided by the
// caller. Mirrors runtime/heartbeat/pulser_test.go's helper.
func newServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s
}

func TestNewValidatesRequiredFields(t *testing.T) {
	t.Parallel()
	if _, err := stepheartbeat.New(stepheartbeat.Config{BaseURL: "x"}); err == nil {
		t.Fatal("expected error for missing SessionID")
	}
	if _, err := stepheartbeat.New(stepheartbeat.Config{SessionID: "s"}); err == nil {
		t.Fatal("expected error for missing BaseURL")
	}
}

func TestStartFiresFirstBeatSynchronously(t *testing.T) {
	t.Parallel()

	var hits atomic.Int64
	srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	e, err := stepheartbeat.New(stepheartbeat.Config{
		SessionID:  "s1",
		WorkerID:   "w1",
		BaseURL:    srv.URL,
		Interval:   24 * time.Hour, // suppress further beats
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	if hits.Load() != 1 {
		t.Fatalf("expected synchronous first beat, got %d hits", hits.Load())
	}
}

// TestRequestShape asserts the POST path, auth header, and JSON body — the
// exact wire contract the platform companion route must accept.
func TestRequestShape(t *testing.T) {
	t.Parallel()

	var (
		capturedPath   atomic.Pointer[string]
		capturedAuth   atomic.Pointer[string]
		capturedMethod atomic.Pointer[string]
		capturedBody   atomic.Pointer[string]
	)
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		capturedPath.Store(&path)
		auth := r.Header.Get("Authorization")
		capturedAuth.Store(&auth)
		method := r.Method
		capturedMethod.Store(&method)
		body, _ := io.ReadAll(r.Body)
		s := string(body)
		capturedBody.Store(&s)
		w.WriteHeader(http.StatusOK)
	})

	e, err := stepheartbeat.New(stepheartbeat.Config{
		SessionID:  "s1",
		WorkerID:   "w1",
		AuthToken:  "tok",
		BaseURL:    srv.URL,
		Interval:   24 * time.Hour,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	if got := capturedMethod.Load(); got == nil || *got != http.MethodPost {
		t.Fatalf("method = %v, want POST", got)
	}
	if got := capturedPath.Load(); got == nil || *got != "/api/sessions/s1/step-heartbeat" {
		t.Fatalf("path = %v, want /api/sessions/s1/step-heartbeat", got)
	}
	if got := capturedAuth.Load(); got == nil || *got != "Bearer tok" {
		t.Fatalf("Authorization = %v, want Bearer tok", got)
	}
	got := capturedBody.Load()
	if got == nil {
		t.Fatal("no body captured")
	}
	var body struct {
		WorkerID  string `json:"workerId"`
		EmittedAt string `json:"emittedAt"`
	}
	if err := json.Unmarshal([]byte(*got), &body); err != nil {
		t.Fatalf("body not JSON: %q (%v)", *got, err)
	}
	if body.WorkerID != "w1" {
		t.Errorf("workerId = %q, want w1", body.WorkerID)
	}
	if body.EmittedAt != "2026-07-01T09:00:00Z" {
		t.Errorf("emittedAt = %q, want RFC3339 2026-07-01T09:00:00Z", body.EmittedAt)
	}
	// EmittedAt must be a valid RFC3339 timestamp the platform can parse.
	if _, err := time.Parse(time.RFC3339, body.EmittedAt); err != nil {
		t.Errorf("emittedAt %q not RFC3339: %v", body.EmittedAt, err)
	}
}

// TestBestEffortDoesNotCrashOnError covers the core contract: a non-2xx
// (e.g. 404 from a platform build without the companion route) or a network
// failure must be swallowed — the emitter keeps beating and Stop still
// returns cleanly.
func TestBestEffortDoesNotCrashOnError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status int
	}{
		{"not found", http.StatusNotFound},
		{"server error", http.StatusInternalServerError},
		{"bad request", http.StatusBadRequest},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var hits atomic.Int64
			srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				http.Error(w, "no", tc.status)
			})

			e, err := stepheartbeat.New(stepheartbeat.Config{
				SessionID:  "s1",
				WorkerID:   "w1",
				BaseURL:    srv.URL,
				Interval:   5 * time.Millisecond,
				HTTPClient: srv.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := e.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}

			// Loop must keep beating past the first failure.
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) && hits.Load() < 2 {
				time.Sleep(2 * time.Millisecond)
			}
			if hits.Load() < 2 {
				t.Fatalf("expected the loop to keep beating past a %d, got %d hits", tc.status, hits.Load())
			}
			if err := e.Stop(); err != nil {
				t.Fatalf("Stop after error responses: %v", err)
			}
		})
	}
}

// TestPeriodicBeats confirms the loop fires more than one beat over time.
func TestPeriodicBeats(t *testing.T) {
	t.Parallel()

	var hits atomic.Int64
	srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	e, err := stepheartbeat.New(stepheartbeat.Config{
		SessionID:  "s1",
		BaseURL:    srv.URL,
		Interval:   5 * time.Millisecond,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && hits.Load() < 3 {
		time.Sleep(2 * time.Millisecond)
	}
	if hits.Load() < 3 {
		t.Fatalf("expected >= 3 beats, got %d", hits.Load())
	}
}

func TestStopIsIdempotent(t *testing.T) {
	t.Parallel()

	srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	e, err := stepheartbeat.New(stepheartbeat.Config{
		SessionID:  "s1",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
		Interval:   24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.Stop(); err != nil {
		t.Fatalf("first Stop: %v", err)
	}
	if err := e.Stop(); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
}

func TestContextCancelStops(t *testing.T) {
	t.Parallel()

	srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	e, err := stepheartbeat.New(stepheartbeat.Config{
		SessionID:  "s1",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
		Interval:   5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := e.Start(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()

	done := make(chan struct{})
	go func() {
		_ = e.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop after ctx-cancel did not return")
	}
}

func TestStartTwiceRejected(t *testing.T) {
	t.Parallel()

	srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	e, err := stepheartbeat.New(stepheartbeat.Config{
		SessionID:  "s1",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
		Interval:   24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Stop() })
	if err := e.Start(context.Background()); err == nil {
		t.Fatal("expected second Start to return error")
	}
}

func TestCredentialProviderOverridesCachedCredentials(t *testing.T) {
	t.Parallel()

	var capturedAuth atomic.Pointer[string]
	var capturedBody atomic.Pointer[string]
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		capturedAuth.Store(&auth)
		body, _ := io.ReadAll(r.Body)
		s := string(body)
		capturedBody.Store(&s)
		w.WriteHeader(http.StatusOK)
	})

	e, err := stepheartbeat.New(stepheartbeat.Config{
		SessionID: "s1",
		WorkerID:  "wkr_old",
		AuthToken: "old-token",
		BaseURL:   srv.URL,
		CredentialProvider: func(context.Context) (stepheartbeat.RuntimeCredentials, error) {
			return stepheartbeat.RuntimeCredentials{
				WorkerID:  "wkr_fresh",
				AuthToken: "fresh-token",
			}, nil
		},
		HTTPClient: srv.Client(),
		Interval:   24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	if got := capturedAuth.Load(); got == nil || *got != "Bearer fresh-token" {
		t.Fatalf("Authorization = %v, want Bearer fresh-token", got)
	}
	if got := capturedBody.Load(); got == nil || !strings.Contains(*got, `"workerId":"wkr_fresh"`) {
		t.Fatalf("body = %v, want fresh worker id", got)
	}
}

// TestCredentialProviderReflectsRotationAcrossTicks proves the emitter calls
// CredentialProvider fresh on EVERY beat rather than caching the value from
// construction: the first beat must carry the pre-rotation token and a LATER
// beat — after the daemon's proactive/reactive refresh has rotated the
// worker's runtime JWT mid-session — must carry the rotated one. This is the
// exact seam that keeps a step-heartbeat from silently 401ing across an
// hourly token-rotation boundary.
func TestCredentialProviderReflectsRotationAcrossTicks(t *testing.T) {
	t.Parallel()

	var auths []string
	var mu sync.Mutex
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})

	var rotated atomic.Bool
	e, err := stepheartbeat.New(stepheartbeat.Config{
		SessionID: "s1",
		WorkerID:  "wkr_1",
		BaseURL:   srv.URL,
		CredentialProvider: func(context.Context) (stepheartbeat.RuntimeCredentials, error) {
			if rotated.Load() {
				return stepheartbeat.RuntimeCredentials{WorkerID: "wkr_1", AuthToken: "post-rotation-token"}, nil
			}
			return stepheartbeat.RuntimeCredentials{WorkerID: "wkr_1", AuthToken: "pre-rotation-token"}, nil
		},
		HTTPClient: srv.Client(),
		Interval:   5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	// First beat (the synchronous one Start fires) must have carried the
	// PRE-rotation token — proving the assertion below is a genuine
	// before/after, not an artifact of the provider always returning the
	// same value.
	mu.Lock()
	firstAuth := auths[0]
	mu.Unlock()
	if firstAuth != "Bearer pre-rotation-token" {
		t.Fatalf("first beat Authorization = %q, want Bearer pre-rotation-token", firstAuth)
	}

	// Simulate the daemon-side rotation landing mid-session.
	rotated.Store(true)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		latest := auths[len(auths)-1]
		mu.Unlock()
		if latest == "Bearer post-rotation-token" {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("no beat after rotation carried the post-rotation token — a session crossing the rotation boundary would keep 401ing on the stale snapshot")
}

// TestBeatLogsAuthRejectionDistinctlyOnStatus401Or403 asserts that a 401/403
// on the step-heartbeat POST — the wire-shape of a rotated-out worker
// token — is logged at WARN with an auth-shaped, distinct message, not
// folded into the routine best-effort "non-2xx" Debug line every other
// failure (404, 500, network error) gets. The step-heartbeat outage stays
// swallowed either way (the session must never fail because of it) but an
// operator grepping daemon logs must be able to tell "credentials expired"
// from "platform build lacks the route" / "transient 500" at a glance.
func TestBeatLogsAuthRejectionDistinctlyOnStatus401Or403(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status int
	}{
		{"unauthorized", http.StatusUnauthorized},
		{"forbidden", http.StatusForbidden},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			})

			buf := &threadSafeBuffer{}
			e, err := stepheartbeat.New(stepheartbeat.Config{
				SessionID:  "s1",
				WorkerID:   "w1",
				BaseURL:    srv.URL,
				Interval:   24 * time.Hour, // one beat only
				HTTPClient: srv.Client(),
				Logger:     captureLogger(buf),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := e.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			t.Cleanup(func() { _ = e.Stop() })

			logs := buf.String()
			if !strings.Contains(logs, "auth rejected") {
				t.Fatalf("expected a distinct auth-rejected log line for status %d, got: %s", tc.status, logs)
			}
			if !strings.Contains(logs, `"level":"WARN"`) {
				t.Fatalf("expected the auth-rejected line at WARN level, got: %s", logs)
			}
			if strings.Contains(logs, "non-2xx") {
				t.Fatalf("auth-shaped failure must not also log the generic non-2xx line: %s", logs)
			}
		})
	}
}

// TestBeatLogsGenericNon2xxAtDebugForNonAuthFailures is the control: a
// non-auth failure (404, 500, ...) keeps logging at the routine Debug level
// with the generic message, unchanged by the 401/403 special-case above.
func TestBeatLogsGenericNon2xxAtDebugForNonAuthFailures(t *testing.T) {
	t.Parallel()

	srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	buf := &threadSafeBuffer{}
	e, err := stepheartbeat.New(stepheartbeat.Config{
		SessionID:  "s1",
		WorkerID:   "w1",
		BaseURL:    srv.URL,
		Interval:   24 * time.Hour,
		HTTPClient: srv.Client(),
		Logger:     captureLogger(buf),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	logs := buf.String()
	if !strings.Contains(logs, "non-2xx") {
		t.Fatalf("expected the generic non-2xx line for a 404, got: %s", logs)
	}
	if strings.Contains(logs, "auth rejected") {
		t.Fatalf("a 404 must not be classified as an auth rejection: %s", logs)
	}
}

// TestBeatsCarryUsageFromProvider pins the wire contract: a configured
// UsageProvider adds the `usage` object (inputTokens, outputTokens,
// cachedInputTokens, totalCostUsd) to every beat, so a viewer can show cost
// so far while the session runs.
func TestBeatsCarryUsageFromProvider(t *testing.T) {
	t.Parallel()

	var bodies []string
	var mu sync.Mutex
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})

	e, err := stepheartbeat.New(stepheartbeat.Config{
		SessionID: "s1",
		WorkerID:  "w1",
		BaseURL:   srv.URL,
		UsageProvider: func(context.Context) stepheartbeat.UsageSnapshot {
			return stepheartbeat.UsageSnapshot{InputTokens: 300, OutputTokens: 100, CachedInputTokens: 50, TotalCostUsd: 0.01}
		},
		HTTPClient: srv.Client(),
		Interval:   24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("got %d beats; want the synchronous first beat", len(bodies))
	}
	var body struct {
		WorkerID string `json:"workerId"`
		Usage    *struct {
			Input  int64   `json:"inputTokens"`
			Output int64   `json:"outputTokens"`
			Cached int64   `json:"cachedInputTokens"`
			Cost   float64 `json:"totalCostUsd"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(bodies[0]), &body); err != nil {
		t.Fatalf("beat body is not JSON: %v", err)
	}
	if body.Usage == nil {
		t.Fatalf("beat body has no usage object: %s", bodies[0])
	}
	if body.Usage.Input != 300 || body.Usage.Output != 100 || body.Usage.Cached != 50 || body.Usage.Cost != 0.01 {
		t.Errorf("usage = %+v; want {300 100 50 0.01}", *body.Usage)
	}
}

// TestBeatsOmitUsageWhileNothingMetered pins backward compatibility: with no
// provider, or while the snapshot is fully zero, the beat keeps today's
// body shape — no `usage` key at all — so older readers see no change.
func TestBeatsOmitUsageWhileNothingMetered(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		provider stepheartbeat.UsageProvider
	}{
		{"no provider", nil},
		{"zero snapshot", func(context.Context) stepheartbeat.UsageSnapshot { return stepheartbeat.UsageSnapshot{} }},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var captured atomic.Pointer[string]
			srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				s := string(body)
				captured.Store(&s)
				w.WriteHeader(http.StatusOK)
			})

			e, err := stepheartbeat.New(stepheartbeat.Config{
				SessionID:     "s1",
				BaseURL:       srv.URL,
				UsageProvider: tc.provider,
				HTTPClient:    srv.Client(),
				Interval:      24 * time.Hour,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := e.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = e.Stop() })

			got := captured.Load()
			if got == nil {
				t.Fatal("no beat captured")
			}
			if strings.Contains(*got, `"usage"`) {
				t.Fatalf("beat body carries a usage key while nothing is metered: %s", *got)
			}
		})
	}
}

// TestBeatsNeverDecreaseUsage pins the monotonic clamp: a regressed snapshot
// is reported as the previous beat's values, so viewers never see cost so
// far go down.
func TestBeatsNeverDecreaseUsage(t *testing.T) {
	t.Parallel()

	var bodies []string
	var mu sync.Mutex
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})

	var second atomic.Bool
	e, err := stepheartbeat.New(stepheartbeat.Config{
		SessionID: "s1",
		BaseURL:   srv.URL,
		UsageProvider: func(context.Context) stepheartbeat.UsageSnapshot {
			if second.Load() {
				return stepheartbeat.UsageSnapshot{InputTokens: 100, TotalCostUsd: 0.005}
			}
			return stepheartbeat.UsageSnapshot{InputTokens: 300, OutputTokens: 50, TotalCostUsd: 0.02}
		},
		HTTPClient: srv.Client(),
		Interval:   5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Stop() })
	second.Store(true)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(bodies)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) < 2 {
		t.Fatalf("got %d beats; want at least 2", len(bodies))
	}
	var last struct {
		Usage *struct {
			Input  int64   `json:"inputTokens"`
			Output int64   `json:"outputTokens"`
			Cost   float64 `json:"totalCostUsd"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(bodies[len(bodies)-1]), &last); err != nil {
		t.Fatalf("beat body is not JSON: %v", err)
	}
	if last.Usage == nil || last.Usage.Input != 300 || last.Usage.Output != 50 || last.Usage.Cost != 0.02 {
		t.Fatalf("regressed snapshot reported as %+v; want the clamped {300 50 0.02}", last.Usage)
	}
}

// TestBeatsCarryCacheUsage pins the cache fields on the beat. Each case feeds
// a sequence of cumulative snapshots (one per beat, as the other counters
// are) and compares the exact bytes posted. The no-cache case is the
// pre-existing body shape, so a session with no cache use is unchanged.
func TestBeatsCarryCacheUsage(t *testing.T) {
	t.Parallel()

	const head = `{"workerId":"w1","emittedAt":"2026-01-02T03:04:05Z","usage":{`
	snap := func(read, write, w5, w1 int64) stepheartbeat.UsageSnapshot {
		return stepheartbeat.UsageSnapshot{
			InputTokens: 300, OutputTokens: 100, CachedInputTokens: read,
			CacheWriteTokens: write, CacheWrite5mTokens: w5, CacheWrite1hTokens: w1,
			TotalCostUsd: 0.01,
		}
	}
	for _, tc := range []struct {
		name string
		seq  []stepheartbeat.UsageSnapshot
		want []string
	}{
		{
			name: "no cache use keeps the old body",
			seq:  []stepheartbeat.UsageSnapshot{snap(0, 0, 0, 0)},
			want: []string{head + `"inputTokens":300,"outputTokens":100,"totalCostUsd":0.01}}`},
		},
		{
			name: "reads only",
			seq:  []stepheartbeat.UsageSnapshot{snap(50, 0, 0, 0)},
			want: []string{head + `"inputTokens":300,"outputTokens":100,"cachedInputTokens":50,"totalCostUsd":0.01}}`},
		},
		{
			name: "writes with a valid split",
			seq:  []stepheartbeat.UsageSnapshot{snap(50, 70, 20, 50)},
			want: []string{head + `"inputTokens":300,"outputTokens":100,"cachedInputTokens":50,` +
				`"cacheWriteTokens":70,"cacheWrite5mTokens":20,"cacheWrite1hTokens":50,"totalCostUsd":0.01}}`},
		},
		{
			name: "writes with a gap leave the split unset",
			seq:  []stepheartbeat.UsageSnapshot{snap(0, 70, 0, 0)},
			want: []string{head + `"inputTokens":300,"outputTokens":100,"cacheWriteTokens":70,"totalCostUsd":0.01}}`},
		},
		{
			name: "values accumulate across beats",
			seq:  []stepheartbeat.UsageSnapshot{snap(10, 30, 30, 0), snap(25, 100, 40, 60)},
			want: []string{
				head + `"inputTokens":300,"outputTokens":100,"cachedInputTokens":10,"cacheWriteTokens":30,"cacheWrite5mTokens":30,"totalCostUsd":0.01}}`,
				head + `"inputTokens":300,"outputTokens":100,"cachedInputTokens":25,"cacheWriteTokens":100,"cacheWrite5mTokens":40,"cacheWrite1hTokens":60,"totalCostUsd":0.01}}`,
			},
		},
		{
			name: "a regressed snapshot keeps the previous write fields together",
			seq:  []stepheartbeat.UsageSnapshot{snap(25, 100, 40, 60), snap(10, 30, 30, 0)},
			want: []string{
				head + `"inputTokens":300,"outputTokens":100,"cachedInputTokens":25,"cacheWriteTokens":100,"cacheWrite5mTokens":40,"cacheWrite1hTokens":60,"totalCostUsd":0.01}}`,
				head + `"inputTokens":300,"outputTokens":100,"cachedInputTokens":25,"cacheWriteTokens":100,"cacheWrite5mTokens":40,"cacheWrite1hTokens":60,"totalCostUsd":0.01}}`,
			},
		},
		{
			name: "a gap after a valid split withdraws the split",
			seq:  []stepheartbeat.UsageSnapshot{snap(0, 30, 30, 0), snap(0, 100, 0, 0), snap(0, 130, 0, 0)},
			want: []string{
				head + `"inputTokens":300,"outputTokens":100,"cacheWriteTokens":30,"cacheWrite5mTokens":30,"totalCostUsd":0.01}}`,
				head + `"inputTokens":300,"outputTokens":100,"cacheWriteTokens":100,"totalCostUsd":0.01}}`,
				head + `"inputTokens":300,"outputTokens":100,"cacheWriteTokens":130,"totalCostUsd":0.01}}`,
			},
		},
		{
			name: "a gap then a valid final result restores the split",
			seq:  []stepheartbeat.UsageSnapshot{snap(0, 148, 48, 100), snap(0, 278, 0, 0), snap(0, 278, 168, 110)},
			want: []string{
				head + `"inputTokens":300,"outputTokens":100,"cacheWriteTokens":148,"cacheWrite5mTokens":48,"cacheWrite1hTokens":100,"totalCostUsd":0.01}}`,
				head + `"inputTokens":300,"outputTokens":100,"cacheWriteTokens":278,"totalCostUsd":0.01}}`,
				head + `"inputTokens":300,"outputTokens":100,"cacheWriteTokens":278,"cacheWrite5mTokens":168,"cacheWrite1hTokens":110,"totalCostUsd":0.01}}`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var bodies []string
			var mu sync.Mutex
			srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				bodies = append(bodies, string(body))
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			})
			var calls atomic.Int64
			e, err := stepheartbeat.New(stepheartbeat.Config{
				SessionID: "s1",
				WorkerID:  "w1",
				BaseURL:   srv.URL,
				UsageProvider: func(context.Context) stepheartbeat.UsageSnapshot {
					i := min(int(calls.Add(1))-1, len(tc.seq)-1)
					return tc.seq[i]
				},
				HTTPClient: srv.Client(),
				Interval:   5 * time.Millisecond,
				Now:        func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) },
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := e.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = e.Stop() })

			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				mu.Lock()
				n := len(bodies)
				mu.Unlock()
				if n >= len(tc.want) {
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(bodies) < len(tc.want) {
				t.Fatalf("got %d beats; want at least %d", len(bodies), len(tc.want))
			}
			for i, want := range tc.want {
				if bodies[i] != want {
					t.Errorf("beat %d body:\n got %s\nwant %s", i, bodies[i], want)
				}
			}
		})
	}
}

func TestDispatchTraceHeaders(t *testing.T) {
	t.Parallel()
	const parent = "00-11111111111111111111111111111111-2222222222222222-01"
	overlongState := "vendor=" + strings.Repeat("x", 600)
	controlState := "vendor=bad\x00state"
	for _, tc := range []struct {
		name                  string
		inParent, inState     string
		wantParent, wantState string
	}{
		{name: "both", inParent: parent, inState: "vendor=value", wantParent: parent, wantState: "vendor=value"},
		{name: "parent-only", inParent: parent, wantParent: parent},
		{name: "state-only", inState: "vendor=value", wantState: "vendor=value"},
		{name: "absent"},
		{name: "malformed parent with valid state", inParent: "not-a-traceparent", inState: "vendor=value", wantState: "vendor=value"},
		{name: "valid parent with overlong state", inParent: parent, inState: overlongState, wantParent: parent},
		{name: "valid parent with control-byte state", inParent: parent, inState: controlState, wantParent: parent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int64
			srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				for name, want := range map[string]string{"traceparent": tc.wantParent, "tracestate": tc.wantState} {
					if got := r.Header.Values(name); (want == "" && len(got) != 0) || (want != "" && (len(got) != 1 || got[0] != want)) {
						t.Errorf("%s = %q, want %q (absent when empty)", name, got, want)
					}
				}
				_, _ = w.Write([]byte(`{"refreshed":true}`))
			})
			e, err := stepheartbeat.New(stepheartbeat.Config{
				SessionID: "session", WorkerID: "worker", BaseURL: srv.URL,
				Traceparent: tc.inParent, Tracestate: tc.inState,
				Interval: time.Hour, HTTPClient: srv.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = e.Stop() })
			if err := e.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("requests = %d, want 1", got)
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

// TestEmitterInjectedClientAttemptBound pins that an emitter built with an
// unbounded (zero-timeout) client still bounds every beat with
// DefaultHTTPTimeout derived from the incoming run context: the request
// carries a positive remaining deadline, caller cancellation returns the
// synchronous first beat promptly, and an earlier parent deadline is
// honored instead of extended. Removing the attempt bound leaves the first
// subtest without a deadline; deriving the bound from Background leaves the
// second subtest hanging for the full timeout instead of the parent
// deadline.
func TestEmitterInjectedClientAttemptBound(t *testing.T) {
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
		e, err := stepheartbeat.New(stepheartbeat.Config{
			SessionID: "session", BaseURL: "http://stepheartbeat.test", HTTPClient: client,
			Interval: time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		started := make(chan error, 1)
		go func() { started <- e.Start(runCtx) }()
		t.Cleanup(func() { _ = e.Stop() })
		select {
		case <-rec.entered:
		case err := <-started:
			t.Fatalf("Start returned %v before entering blocking transport", err)
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("first beat did not enter blocking transport")
		}
		rec.mu.Lock()
		dl, ok := rec.deadline, rec.hasDeadline
		rec.mu.Unlock()
		if !ok {
			cancel()
			t.Fatal("request has no deadline; want bound at most DefaultHTTPTimeout")
		}
		if remaining := time.Until(dl); remaining <= 0 || remaining > stepheartbeat.DefaultHTTPTimeout {
			cancel()
			t.Fatalf("remaining request deadline = %v; want (0, %v]", remaining, stepheartbeat.DefaultHTTPTimeout)
		}
		cancel()
		select {
		case err := <-started:
			if err != nil {
				t.Fatalf("Start = %v, want nil", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Start did not return within 3s of caller cancellation")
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
		e, err := stepheartbeat.New(stepheartbeat.Config{
			SessionID: "session", BaseURL: "http://stepheartbeat.test", HTTPClient: client,
			Interval: time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = e.Stop() })
		parentCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		start := time.Now()
		if err := e.Start(parentCtx); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed >= stepheartbeat.DefaultHTTPTimeout {
			t.Fatalf("first beat took %v; want < %v (parent deadline must survive)", elapsed, stepheartbeat.DefaultHTTPTimeout)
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

// TestAuthRejectionCount drives the production beat path through Start: two
// 401 beats raise the consecutive auth-rejection count to 2, a 2xx resets it
// to 0, and a 404 between two 401s leaves the count accumulated at 2. The
// handler blocks until the test arms the next scripted status, so no beat
// ever fires on an unscripted default and each phase observes exactly the
// beats it armed.
func TestAuthRejectionCount(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var script []int
	// Forward-declared so the waitCount closure below can read it; assigned
	// after Start arms the synchronous first beat.
	var e *stepheartbeat.Emitter
	served := make(chan int, 64)
	// done unblocks beats waiting for a scripted status during teardown:
	// Stop blocks until the run loop exits, and the loop can be parked
	// inside a beat whose handler has nothing scripted.
	done := make(chan struct{})
	srv := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		for {
			mu.Lock()
			if len(script) > 0 {
				status := script[0]
				script = script[1:]
				mu.Unlock()
				w.WriteHeader(status)
				served <- status
				return
			}
			mu.Unlock()
			select {
			case <-done:
				w.WriteHeader(http.StatusOK)
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	})
	arm := func(statuses ...int) {
		mu.Lock()
		script = append(script, statuses...)
		mu.Unlock()
	}
	nextServed := func(t *testing.T) int {
		t.Helper()
		select {
		case status := <-served:
			return status
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the next beat")
			return 0
		}
	}
	waitCount := func(t *testing.T, want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if e.AuthRejections() == want {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("AuthRejections() = %d; want %d", e.AuthRejections(), want)
	}

	// Arm the synchronous first beat before Start so it never blocks
	// without a script.
	arm(http.StatusUnauthorized)
	var err error
	e, err = stepheartbeat.New(stepheartbeat.Config{
		SessionID:  "s1",
		BaseURL:    srv.URL,
		Interval:   5 * time.Millisecond,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Stop() })
	// Registered after Stop so it runs first (LIFO): release any beat
	// parked in the handler, then Stop drains the loop.
	t.Cleanup(func() { close(done) })

	// Phase 1: two 401 beats → count 2.
	if got := nextServed(t); got != http.StatusUnauthorized {
		t.Fatalf("first beat status = %d; want 401", got)
	}
	arm(http.StatusUnauthorized)
	if got := nextServed(t); got != http.StatusUnauthorized {
		t.Fatalf("second beat status = %d; want 401", got)
	}
	waitCount(t, 2)

	// Phase 2: a 2xx resets to 0.
	arm(http.StatusOK)
	if got := nextServed(t); got != http.StatusOK {
		t.Fatalf("third beat status = %d; want 200", got)
	}
	waitCount(t, 0)

	// Phase 3: 401, then 404, then 401 → a non-auth failure leaves the
	// count alone, so the two 401s accumulate to 2. The final 401 is armed
	// only after the 404 check, so no later beat can move the count while
	// the 404's no-op is asserted (unscripted beats park in the handler).
	arm(http.StatusUnauthorized, http.StatusNotFound)
	if got := nextServed(t); got != http.StatusUnauthorized {
		t.Fatalf("fourth beat status = %d; want 401", got)
	}
	waitCount(t, 1)
	if got := nextServed(t); got != http.StatusNotFound {
		t.Fatalf("fifth beat status = %d; want 404", got)
	}
	// The 404 beat must not move the count: poll across several tick
	// intervals while the next beat stays parked for lack of script.
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		if got := e.AuthRejections(); got != 1 {
			t.Fatalf("AuthRejections() = %d after a 404; want 1 (unchanged)", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
	arm(http.StatusUnauthorized)
	if got := nextServed(t); got != http.StatusUnauthorized {
		t.Fatalf("sixth beat status = %d; want 401", got)
	}
	waitCount(t, 2)
}
