package result_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runner"
)

// goodResult returns a populated agent.Result mirroring a typical
// completed Claude session.
func goodResult() agent.Result {
	return agent.Result{
		Status:            "completed",
		ProviderName:      agent.ProviderClaude,
		ProviderSessionID: "claude-sess-123",
		WorktreePath:      "/tmp/wt/ENG-1",
		PullRequestURL:    "https://github.com/x/y/pull/42",
		CommitSHA:         "0123456789abcdef0123456789abcdef01234567",
		Summary:           "Implemented X, opened PR.",
		WorkResult:        "passed",
		Resumable:         true,
		ResumeCheckpoint:  &agent.ResumeCheckpoint{Branch: "wip/sess-1", CommitSHA: "89abcdef0123456789abcdef0123456789abcdef"},
		Cost: &agent.CostData{
			InputTokens:  1234,
			OutputTokens: 567,
			TotalCostUsd: 0.0123,
			NumTurns:     8,
		},
	}
}

// roundTripFunc adapts a function for use as an http.RoundTripper. It matches
// the injected-transport pattern used by gateway/gateway_test.go.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// captureServer returns an httptest server that records every request
// hit to /completion + /status and replies per the per-path scripts.
func captureServer(t *testing.T,
	completionScript, statusScript func(attempt int) (status int, body string),
) (*httptest.Server, *struct {
	completion atomic.Int32
	status     atomic.Int32
	mu         sync.Mutex
	bodies     []string
},
) {
	t.Helper()
	state := &struct {
		completion atomic.Int32
		status     atomic.Int32
		mu         sync.Mutex
		bodies     []string
	}{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// The test server is hit concurrently by the completion + status
		// posts, so guard the shared slice — mirrors the syncBuffer fix
		// applied to daemon/child_log_test.go under go test -race.
		state.mu.Lock()
		state.bodies = append(state.bodies, string(body))
		state.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/completion"):
			n := state.completion.Add(1)
			s, b := completionScript(int(n))
			w.WriteHeader(s)
			_, _ = w.Write([]byte(b))
		case strings.HasSuffix(r.URL.Path, "/status"):
			n := state.status.Add(1)
			s, b := statusScript(int(n))
			w.WriteHeader(s)
			_, _ = w.Write([]byte(b))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, state
}

func newPoster(t *testing.T, baseURL string, baseDelay time.Duration) *result.Poster {
	t.Helper()
	p, err := result.NewPoster(result.Options{
		PlatformURL: baseURL,
		AuthToken:   "test-token",
		WorkerID:    "wkr_test",
		BaseDelay:   baseDelay, // 0 = no sleep, fast tests
	})
	if err != nil {
		t.Fatalf("NewPoster: %v", err)
	}
	return p
}

func TestPosterPost_Happy(t *testing.T) {
	t.Parallel()
	ok := func(int) (int, string) { return http.StatusOK, `{"ok":true}` }
	srv, state := captureServer(t, ok, ok)
	p := newPoster(t, srv.URL, 0)

	if err := p.Post(context.Background(), "sess-1", goodResult()); err != nil {
		t.Fatalf("Post error: %v", err)
	}
	if state.completion.Load() != 1 {
		t.Errorf("completion attempts = %d, want 1", state.completion.Load())
	}
	if state.status.Load() != 1 {
		t.Errorf("status attempts = %d, want 1", state.status.Load())
	}

	// Sanity-check the wire shapes the platform handlers expect.
	for _, body := range state.bodies {
		var generic map[string]any
		if err := json.Unmarshal([]byte(body), &generic); err != nil {
			t.Fatalf("body not JSON: %v", err)
		}
		if generic["workerId"] != "wkr_test" {
			t.Errorf("workerId missing or wrong: %v", generic)
		}
	}
}

func TestPosterPost_ObservedModel(t *testing.T) {
	t.Parallel()
	for _, model := range []string{"", "claude-opus-4-1"} {
		t.Run("model="+model, func(t *testing.T) {
			t.Parallel()
			ok := func(int) (int, string) { return http.StatusOK, `{"ok":true}` }
			srv, state := captureServer(t, ok, ok)
			r := goodResult()
			r.Model = model
			if err := newPoster(t, srv.URL, 0).Post(context.Background(), "sess-model", r); err != nil {
				t.Fatal(err)
			}
			if got := state.status.Load(); got != 1 {
				t.Fatalf("status requests = %d; want 1", got)
			}
			for _, raw := range state.bodies {
				var body map[string]json.RawMessage
				if err := json.Unmarshal([]byte(raw), &body); err != nil {
					t.Fatal(err)
				}
				if _, status := body["status"]; !status {
					continue
				}
				got, present := body["model"]
				if model == "" && present {
					t.Errorf("unobserved model should be omitted: %s", got)
				} else if model != "" && string(got) != `"`+model+`"` {
					t.Errorf("posted model = %s; want %q", got, model)
				}
			}
		})
	}
}

// TestPosterPost_CompletionOutcomePrecedesStatus proves the ordinary no-retry
// exchange through an injected transport, so its exact one completion then one
// status assertion cannot be affected by TCP acknowledgement ambiguity.
func TestPosterPost_CompletionOutcomePrecedesStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		status            string
		wantCompletion    string
		wantStatus        string
		wantSummaryPrefix string
	}{
		{
			name:              "failed",
			status:            "failed",
			wantCompletion:    "failure",
			wantStatus:        "failed",
			wantSummaryPrefix: "Session failed:",
		},
		{
			name:              "completed",
			status:            "completed",
			wantCompletion:    "success",
			wantStatus:        "completed",
			wantSummaryPrefix: "Implemented X",
		},
		{
			name:              "stopped",
			status:            "stopped",
			wantCompletion:    "failure",
			wantStatus:        "stopped",
			wantSummaryPrefix: "Session stopped.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu               sync.Mutex
				paths            []string
				completionBodies []map[string]any
				statusBody       map[string]any
			)
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				var decoded map[string]any
				if err := json.Unmarshal(body, &decoded); err != nil {
					return nil, err
				}
				mu.Lock()
				defer mu.Unlock()
				paths = append(paths, r.URL.Path)
				switch {
				case strings.HasSuffix(r.URL.Path, "/completion"):
					completionBodies = append(completionBodies, decoded)
				case strings.HasSuffix(r.URL.Path, "/status"):
					statusBody = decoded
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
					Request:    r,
				}, nil
			})}

			r := goodResult()
			r.Status = tc.status
			if tc.status != "completed" {
				r.Summary = ""
			}
			if tc.status == "failed" {
				r.Error = "policy bypass"
			}
			p, err := result.NewPoster(result.Options{
				PlatformURL: "https://receiver.invalid",
				AuthToken:   "test-token",
				WorkerID:    "wkr_test",
				HTTPClient:  client,
				BaseDelay:   0,
			})
			if err != nil {
				t.Fatalf("NewPoster: %v", err)
			}
			if err := p.Post(context.Background(), "sess-outcome", r); err != nil {
				t.Fatalf("Post: %v", err)
			}

			mu.Lock()
			gotPaths := append([]string(nil), paths...)
			gotCompletions := append([]map[string]any(nil), completionBodies...)
			gotStatus := statusBody
			mu.Unlock()
			if got, want := len(gotPaths), 2; got != want {
				t.Fatalf("requests = %d, want %d (paths %v)", got, want, gotPaths)
			}
			if len(gotCompletions) != 1 || !strings.HasSuffix(gotPaths[0], "/completion") || !strings.HasSuffix(gotPaths[1], "/status") {
				t.Fatalf("request order = %v, want completion then status", gotPaths)
			}
			if gotCompletions[0]["result"] != tc.wantCompletion {
				t.Errorf("completion result = %v, want %q", gotCompletions[0]["result"], tc.wantCompletion)
			}
			if summary, _ := gotCompletions[0]["summary"].(string); !strings.HasPrefix(summary, tc.wantSummaryPrefix) {
				t.Errorf("completion summary = %q, want prefix %q", summary, tc.wantSummaryPrefix)
			}
			if gotStatus["status"] != tc.wantStatus {
				t.Errorf("status = %v, want %q", gotStatus["status"], tc.wantStatus)
			}
		})
	}
}

// TestPosterPost_CompletionRetryPrecedesStatus proves that lost completion and
// status acknowledgements may cause either request to be delivered again, but
// status still cannot overtake any completion attempt.
func TestPosterPost_CompletionRetryPrecedesStatus(t *testing.T) {
	t.Parallel()

	const minCompletionDeliveries = 2
	var (
		mu                     sync.Mutex
		paths                  []string
		completionBodies       []map[string]any
		statusBodies           []map[string]any
		statusBeforeDeliveries bool
		completionAfterStatus  bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var decoded map[string]any
		if err := json.Unmarshal(body, &decoded); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		mu.Lock()
		paths = append(paths, r.URL.Path)
		completionAttempt := 0
		statusAttempt := 0
		statusArrivedEarly := false
		switch {
		case strings.HasSuffix(r.URL.Path, "/completion"):
			completionBodies = append(completionBodies, decoded)
			completionAttempt = len(completionBodies)
			completionAfterStatus = completionAfterStatus || len(statusBodies) > 0
		case strings.HasSuffix(r.URL.Path, "/status"):
			statusBodies = append(statusBodies, decoded)
			statusAttempt = len(statusBodies)
			statusArrivedEarly = len(completionBodies) < minCompletionDeliveries
			// Keep an ordering violation sticky: a later valid status retry
			// must not erase an earlier status that overtook completion.
			statusBeforeDeliveries = statusBeforeDeliveries || statusArrivedEarly
		}
		mu.Unlock()

		if strings.HasSuffix(r.URL.Path, "/completion") && completionAttempt == 1 {
			// The receiver accepted this completion, but its acknowledgement
			// is lost before it can reach the caller. Closing the connection
			// exercises the real transient retry path.
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("ResponseWriter does not support hijacking")
				return
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				t.Errorf("Hijack: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		if strings.HasSuffix(r.URL.Path, "/status") && statusArrivedEarly {
			http.Error(w, "status arrived before all required completion deliveries", http.StatusConflict)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/status") && statusAttempt == 1 {
			// Completion was acknowledged before this point. Lose only this
			// status acknowledgement to prove its valid retry does not alter
			// the completion-before-status ordering contract.
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("ResponseWriter does not support hijacking")
				return
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				t.Errorf("Hijack: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	r := goodResult()
	r.Status = "stopped"
	r.Summary = ""
	if err := newPoster(t, srv.URL, 0).Post(context.Background(), "sess-retry-order", r); err != nil {
		t.Fatalf("Post: %v", err)
	}

	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	gotCompletions := append([]map[string]any(nil), completionBodies...)
	gotStatuses := append([]map[string]any(nil), statusBodies...)
	gotStatusBeforeDeliveries := statusBeforeDeliveries
	gotCompletionAfterStatus := completionAfterStatus
	mu.Unlock()
	if gotStatusBeforeDeliveries {
		t.Fatalf("status arrived before required completion deliveries: paths = %v", gotPaths)
	}
	if gotCompletionAfterStatus {
		t.Fatalf("completion arrived after status: paths = %v", gotPaths)
	}
	if got := len(gotCompletions); got < minCompletionDeliveries || got > result.DefaultMaxAttempts {
		t.Fatalf("completion deliveries = %d, want %d through %d", got, minCompletionDeliveries, result.DefaultMaxAttempts)
	}
	if got := len(gotStatuses); got < 1 || got > result.DefaultMaxAttempts {
		t.Fatalf("status deliveries = %d, want 1 through %d", got, result.DefaultMaxAttempts)
	}
	if got := len(gotStatuses); got < 2 {
		t.Fatalf("status deliveries = %d, want at least 2 after lost acknowledgement", got)
	}
	if got, want := len(gotPaths), len(gotCompletions)+len(gotStatuses); got != want {
		t.Fatalf("requests = %d, want completion and status deliveries (paths %v)", got, gotPaths)
	}
	for i, body := range gotCompletions {
		if !strings.HasSuffix(gotPaths[i], "/completion") {
			t.Fatalf("request %d = %q, want completion before status (paths %v)", i, gotPaths[i], gotPaths)
		}
		if body["result"] != "failure" {
			t.Errorf("completion attempt %d result = %v, want failure", i+1, body["result"])
		}
		if summary, _ := body["summary"].(string); !strings.HasPrefix(summary, "Session stopped.") {
			t.Errorf("completion attempt %d summary = %q, want Session stopped prefix", i+1, summary)
		}
	}
	for i := range gotStatuses {
		pathIndex := len(gotCompletions) + i
		if !strings.HasSuffix(gotPaths[pathIndex], "/status") {
			t.Fatalf("request %d = %q, want status after completions (paths %v)", pathIndex, gotPaths[pathIndex], gotPaths)
		}
		if gotStatuses[i]["status"] != "stopped" {
			t.Errorf("status attempt %d = %v, want stopped", i+1, gotStatuses[i]["status"])
		}
		if gotStatuses[i]["workerId"] != "wkr_test" {
			t.Errorf("status attempt %d workerId = %v, want wkr_test", i+1, gotStatuses[i]["workerId"])
		}
	}
}

func TestPosterPost_RetryThenSucceed(t *testing.T) {
	t.Parallel()
	flaky := func(attempt int) (int, string) {
		if attempt < 3 {
			return http.StatusBadGateway, `{"err":"upstream"}`
		}
		return http.StatusOK, `{"ok":true}`
	}
	ok := func(int) (int, string) { return http.StatusOK, `{"ok":true}` }
	srv, state := captureServer(t, flaky, ok)
	p := newPoster(t, srv.URL, 0)

	if err := p.Post(context.Background(), "sess-2", goodResult()); err != nil {
		t.Fatalf("Post error: %v", err)
	}
	if state.completion.Load() != 3 {
		t.Errorf("completion attempts = %d, want 3", state.completion.Load())
	}
}

func TestPosterPost_ExhaustRetries(t *testing.T) {
	t.Parallel()
	bad := func(int) (int, string) { return http.StatusInternalServerError, `boom` }
	ok := func(int) (int, string) { return http.StatusOK, `{"ok":true}` }
	srv, state := captureServer(t, bad, ok)
	p := newPoster(t, srv.URL, 0)

	err := p.Post(context.Background(), "sess-3", goodResult())
	if err == nil {
		t.Fatalf("expected transient error, got nil")
	}
	var transient *result.TransientError
	if !errors.As(err, &transient) {
		t.Fatalf("expected TransientError, got %T: %v", err, err)
	}
	if transient.Attempts != 3 {
		t.Errorf("Attempts = %d, want 3", transient.Attempts)
	}
	if state.completion.Load() != 3 {
		t.Errorf("completion attempts = %d, want 3", state.completion.Load())
	}
}

func TestPosterPost_PermanentNoRetry(t *testing.T) {
	t.Parallel()
	bad := func(int) (int, string) { return http.StatusBadRequest, `{"error":"missing summary"}` }
	ok := func(int) (int, string) { return http.StatusOK, `{"ok":true}` }
	srv, state := captureServer(t, bad, ok)
	p := newPoster(t, srv.URL, 0)

	err := p.Post(context.Background(), "sess-4", goodResult())
	if err == nil {
		t.Fatalf("expected permanent error, got nil")
	}
	var perm *result.PermanentError
	if !errors.As(err, &perm) {
		t.Fatalf("expected PermanentError, got %T: %v", err, err)
	}
	if perm.StatusCode != http.StatusBadRequest {
		t.Errorf("StatusCode = %d, want 400", perm.StatusCode)
	}
	if state.completion.Load() != 1 {
		t.Errorf("completion attempts = %d, want 1 (no retry on 4xx)", state.completion.Load())
	}
}

func TestPosterPost_BothCallsFailJoined(t *testing.T) {
	t.Parallel()
	bad := func(int) (int, string) { return http.StatusInternalServerError, `boom` }
	srv, _ := captureServer(t, bad, bad)
	p := newPoster(t, srv.URL, 0)

	err := p.Post(context.Background(), "sess-5", goodResult())
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "completion") || !strings.Contains(err.Error(), "status") {
		t.Errorf("expected joined error mentioning both calls, got %q", err.Error())
	}
}

func TestPosterPost_ContextCancel(t *testing.T) {
	t.Parallel()
	// Server hangs forever — ctx cancellation must surface promptly.
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	p := newPoster(t, srv.URL, 0)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := p.Post(ctx, "sess-6", goodResult())
	if err == nil {
		t.Fatalf("expected context-cancel error, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled chain, got %v", err)
	}
}

func TestPosterPost_NetworkTimeout(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		// Stall longer than the client timeout.
		time.Sleep(200 * time.Millisecond)
	}))
	t.Cleanup(srv.Close)
	p, err := result.NewPoster(result.Options{
		PlatformURL: srv.URL,
		AuthToken:   "test",
		WorkerID:    "wkr_test",
		HTTPClient:  &http.Client{Timeout: 10 * time.Millisecond},
		BaseDelay:   0,
	})
	if err != nil {
		t.Fatalf("NewPoster: %v", err)
	}

	out := p.Post(context.Background(), "sess-7", goodResult())
	if out == nil {
		t.Fatalf("expected timeout, got nil")
	}
	var transient *result.TransientError
	if !errors.As(out, &transient) {
		t.Fatalf("expected TransientError, got %T: %v", out, out)
	}
}

func TestPosterPost_UsesCredentialProvider(t *testing.T) {
	t.Parallel()

	var auths []string
	var bodies []string
	var requestsMu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestsMu.Lock()
		defer requestsMu.Unlock()
		auths = append(auths, r.Header.Get("Authorization"))
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	p, err := result.NewPoster(result.Options{
		PlatformURL: srv.URL,
		AuthToken:   "old-token",
		WorkerID:    "wkr_old",
		CredentialProvider: func(context.Context) (result.RuntimeCredentials, error) {
			return result.RuntimeCredentials{
				WorkerID:  "wkr_fresh",
				AuthToken: "fresh-token",
			}, nil
		},
		BaseDelay: 0,
	})
	if err != nil {
		t.Fatalf("NewPoster: %v", err)
	}

	if err := p.Post(context.Background(), "sess-cred", goodResult()); err != nil {
		t.Fatalf("Post: %v", err)
	}

	if len(auths) != 2 {
		t.Fatalf("requests = %d, want 2", len(auths))
	}
	for _, auth := range auths {
		if auth != "Bearer fresh-token" {
			t.Fatalf("Authorization = %q, want Bearer fresh-token", auth)
		}
	}
	for _, body := range bodies {
		if !strings.Contains(body, `"workerId":"wkr_fresh"`) {
			t.Fatalf("body %q missing fresh worker id", body)
		}
	}
}

// TestPosterPost_RefreshCredentialsOn401 confirms the stale-JWT fix:
// when the platform returns 401 (cached runtime JWT expired mid-session),
// the next retry attempt re-invokes the CredentialProvider and posts
// with the fresh bearer token. Mirrors
// runtime/activity.TestUnauthorizedTriggersCredentialRefresh.
func TestPosterPost_RefreshCredentialsOn401(t *testing.T) {
	t.Parallel()

	var (
		completionAuths atomic.Value // []string
		statusAuths     atomic.Value // []string
		completionBody  atomic.Value // []string
		completionN     atomic.Int32
		statusN         atomic.Int32
	)
	completionAuths.Store([]string{})
	statusAuths.Store([]string{})
	completionBody.Store([]string{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/completion"):
			n := completionN.Add(1)
			completionAuths.Store(append(completionAuths.Load().([]string), auth))
			completionBody.Store(append(completionBody.Load().([]string), string(body)))
			if n == 1 {
				// First attempt — simulate expired JWT.
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"Authentication required (user session or worker token)"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/status"):
			n := statusN.Add(1)
			statusAuths.Store(append(statusAuths.Load().([]string), auth))
			if n == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	var providerCalls atomic.Int32
	p, err := result.NewPoster(result.Options{
		PlatformURL: srv.URL,
		AuthToken:   "stale-token",
		WorkerID:    "wkr_stale",
		CredentialProvider: func(context.Context) (result.RuntimeCredentials, error) {
			n := providerCalls.Add(1)
			// First call returns the same stale token (so the first
			// attempt 401s); subsequent calls return a refreshed token
			// — modelling the daemon-side rotation that lands between
			// the failed attempt and the retry.
			if n == 1 {
				return result.RuntimeCredentials{
					WorkerID:  "wkr_stale",
					AuthToken: "stale-token",
				}, nil
			}
			return result.RuntimeCredentials{
				WorkerID:  "wkr_fresh",
				AuthToken: "fresh-token",
			}, nil
		},
		BaseDelay: 0,
	})
	if err != nil {
		t.Fatalf("NewPoster: %v", err)
	}

	if err := p.Post(context.Background(), "sess-401", goodResult()); err != nil {
		t.Fatalf("Post: %v", err)
	}

	// Each endpoint should see exactly 2 attempts: 1st 401, 2nd OK.
	if got := completionN.Load(); got != 2 {
		t.Errorf("completion attempts = %d, want 2", got)
	}
	if got := statusN.Load(); got != 2 {
		t.Errorf("status attempts = %d, want 2", got)
	}

	// Provider must be invoked at least once per attempt (4 total).
	if got := providerCalls.Load(); got < 4 {
		t.Errorf("CredentialProvider calls = %d, want >= 4", got)
	}

	// Verify the second attempt of each endpoint used the fresh token.
	cAuths := completionAuths.Load().([]string)
	if len(cAuths) != 2 {
		t.Fatalf("completion auth captures = %d, want 2", len(cAuths))
	}
	if cAuths[0] != "Bearer stale-token" {
		t.Errorf("completion attempt 1 auth = %q, want Bearer stale-token", cAuths[0])
	}
	if cAuths[1] != "Bearer fresh-token" {
		t.Errorf("completion attempt 2 auth = %q, want Bearer fresh-token", cAuths[1])
	}
	sAuths := statusAuths.Load().([]string)
	if len(sAuths) != 2 {
		t.Fatalf("status auth captures = %d, want 2", len(sAuths))
	}
	if sAuths[1] != "Bearer fresh-token" {
		t.Errorf("status attempt 2 auth = %q, want Bearer fresh-token", sAuths[1])
	}

	// The body's workerId must also reflect the refreshed credentials —
	// proves the per-attempt body builder is being called per retry,
	// not just the Authorization header.
	cBodies := completionBody.Load().([]string)
	if len(cBodies) != 2 {
		t.Fatalf("completion body captures = %d, want 2", len(cBodies))
	}
	if !strings.Contains(cBodies[0], `"workerId":"wkr_stale"`) {
		t.Errorf("completion attempt 1 body missing stale workerId: %q", cBodies[0])
	}
	if !strings.Contains(cBodies[1], `"workerId":"wkr_fresh"`) {
		t.Errorf("completion attempt 2 body missing fresh workerId: %q", cBodies[1])
	}
}

func TestPosterPost_MissingFieldsValidation(t *testing.T) {
	t.Parallel()
	p := newPoster(t, "http://example.invalid", 0)
	if err := p.Post(context.Background(), "", goodResult()); err == nil {
		t.Errorf("expected error for empty sessionID")
	}
	if err := p.Post(context.Background(), "x", agent.Result{}); err == nil {
		t.Errorf("expected error for empty Result.Status")
	}
}

func TestPosterPost_SynthSummary(t *testing.T) {
	t.Parallel()
	var captured []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/completion") {
			captured = body
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	p := newPoster(t, srv.URL, 0)

	r := agent.Result{Status: "completed", PullRequestURL: "https://gh/example/pr/1"}
	if err := p.Post(context.Background(), "sess-8", r); err != nil {
		t.Fatalf("Post: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(captured, &body); err != nil {
		t.Fatalf("captured not JSON: %v (raw %q)", err, captured)
	}
	summary, _ := body["summary"].(string)
	if !strings.Contains(summary, "https://gh/example/pr/1") {
		t.Errorf("synthesised summary missing PR URL: %q", summary)
	}
}

func TestNewPoster_Validation(t *testing.T) {
	t.Parallel()
	if _, err := result.NewPoster(result.Options{PlatformURL: ""}); err == nil {
		t.Errorf("expected error for empty PlatformURL")
	}
	if _, err := result.NewPoster(result.Options{PlatformURL: "not a url"}); err == nil {
		t.Errorf("expected error for invalid PlatformURL")
	}
	if _, err := result.NewPoster(result.Options{PlatformURL: "https://ok.example"}); err != nil {
		t.Errorf("unexpected error for valid PlatformURL: %v", err)
	}
}

func TestPosterPost_StatusBodyShape(t *testing.T) {
	t.Parallel()
	var statusBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/status") {
			statusBody = body
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	p := newPoster(t, srv.URL, 0)

	r := goodResult()
	r.Error = "something blew up"
	r.Status = "failed"
	r.FailureMode = "agent-blocked"
	if err := p.Post(context.Background(), "sess-9", r); err != nil {
		t.Fatalf("Post: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(statusBody, &body); err != nil {
		t.Fatalf("status body not JSON: %v", err)
	}
	if body["status"] != "failed" {
		t.Errorf("status field = %v, want failed", body["status"])
	}
	errBlock, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("error block missing or wrong shape: %v", body["error"])
	}
	if errBlock["message"] != "something blew up" {
		t.Errorf("error.message = %v", errBlock["message"])
	}
	// Cost fields should be populated.
	if body["totalCostUsd"] == nil {
		t.Errorf("totalCostUsd missing")
	}
	// failureMode must reach the platform as the authoritative routing
	// signal (e.g. needs-clarification on "agent-blocked").
	if body["failureMode"] != "agent-blocked" {
		t.Errorf("failureMode = %v, want agent-blocked", body["failureMode"])
	}
	// summary rides the status path too — lifecycle hooks read it.
	if body["summary"] != "Implemented X, opened PR." {
		t.Errorf("summary = %v, want %q", body["summary"], "Implemented X, opened PR.")
	}
	// The child's parsed verdict must reach the platform directly — the
	// exit CloudEvent prefers it over re-deriving from a summary marker
	// scan (codex's terminal event carries no message, so its summary
	// posted empty and the 2026-06-10 qa/acceptance rehearsal CEs shipped
	// result=unknown without these fields).
	if body["result"] != "passed" {
		t.Errorf("result = %v, want passed", body["result"])
	}
	if body["resultMarker"] != "<!-- WORK_RESULT:passed -->" {
		t.Errorf("resultMarker = %v, want %q", body["resultMarker"], "<!-- WORK_RESULT:passed -->")
	}
	// Correlation keys for the orchestration-owned durable CI wait
	// (ADR-2026-06-10-durable-ci-wait.md): the platform stamps these onto
	// the session-exit event (headSha / pullRequestUrl) so a CI gate can
	// bind workflow_run.completed events to this session's pushed head.
	if body["commitSha"] != "0123456789abcdef0123456789abcdef01234567" {
		t.Errorf("commitSha = %v, want goodResult's CommitSHA", body["commitSha"])
	}
	if body["pullRequestUrl"] != "https://github.com/x/y/pull/42" {
		t.Errorf("pullRequestUrl = %v, want goodResult's PullRequestURL", body["pullRequestUrl"])
	}
	if body["resumable"] != true {
		t.Errorf("resumable = %v, want true", body["resumable"])
	}
	checkpoint, ok := body["resumeCheckpoint"].(map[string]any)
	if !ok {
		t.Fatalf("resumeCheckpoint missing or wrong shape: %v", body["resumeCheckpoint"])
	}
	if checkpoint["branch"] != "wip/sess-1" || checkpoint["commitSha"] != "89abcdef0123456789abcdef0123456789abcdef" {
		t.Errorf("resumeCheckpoint = %v, want branch/head from goodResult", checkpoint)
	}
}

// TestPosterPost_StatusCorrelationFieldsSerialized asserts the durable
// CI-wait correlation keys (ADR-2026-06-10-durable-ci-wait.md) on the
// /status body: commitSha and pullRequestUrl ride the wire when the
// runner captured them and are omitted entirely when empty
// (backward-compatible additive fields — old platforms ignore them).
func TestPosterPost_StatusCorrelationFieldsSerialized(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		commitSHA string
		prURL     string
		wantSHA   any // nil = field absent
		wantPR    any // nil = field absent
	}{
		{
			name:      "both populated",
			commitSHA: "feedfacefeedfacefeedfacefeedfacefeedface",
			prURL:     "https://github.com/x/y/pull/7",
			wantSHA:   "feedfacefeedfacefeedfacefeedfacefeedface",
			wantPR:    "https://github.com/x/y/pull/7",
		},
		{
			name:      "sha only (push without PR)",
			commitSHA: "feedfacefeedfacefeedfacefeedfacefeedface",
			wantSHA:   "feedfacefeedfacefeedfacefeedfacefeedface",
		},
		{
			name:   "pr only (sha capture failed)",
			prURL:  "https://github.com/x/y/pull/7",
			wantPR: "https://github.com/x/y/pull/7",
		},
		{name: "both empty omitted"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					mu.Lock()
					statusBody = body
					mu.Unlock()
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)

			r := goodResult()
			r.CommitSHA = tc.commitSHA
			r.PullRequestURL = tc.prURL
			if err := p.Post(context.Background(), "sess-ci", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			mu.Lock()
			raw := statusBody
			mu.Unlock()
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("status body not JSON: %v", err)
			}
			if got := body["commitSha"]; got != tc.wantSHA {
				t.Errorf("commitSha = %v, want %v", got, tc.wantSHA)
			}
			if got := body["pullRequestUrl"]; got != tc.wantPR {
				t.Errorf("pullRequestUrl = %v, want %v", got, tc.wantPR)
			}
		})
	}
}

// TestPosterPost_StatusResumeCheckpointSerialized asserts the resumable retry
// checkpoint fields on the /status body: resumable is omitted when false, and
// the nested checkpoint rides only when present.
func TestPosterPost_StatusResumeCheckpointSerialized(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		resumable       bool
		checkpoint      *agent.ResumeCheckpoint
		wantResume      bool
		wantResumeField bool
		wantCkpt        string
	}{
		{name: "omitted when absent"},
		{name: "resumable without checkpoint", resumable: true, wantResume: true, wantResumeField: true},
		{name: "resumable with checkpoint", resumable: true, checkpoint: &agent.ResumeCheckpoint{Branch: "wip/sess-2", CommitSHA: "feedfacefeedfacefeedfacefeedfacefeedface"}, wantResume: true, wantResumeField: true, wantCkpt: `{"branch":"wip/sess-2","commitSha":"feedfacefeedfacefeedfacefeedfacefeedface"}`},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					mu.Lock()
					statusBody = body
					mu.Unlock()
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)

			r := goodResult()
			r.Resumable = tc.resumable
			r.ResumeCheckpoint = tc.checkpoint
			if err := p.Post(context.Background(), "sess-resume", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			mu.Lock()
			raw := statusBody
			mu.Unlock()
			var body map[string]json.RawMessage
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("status body not JSON: %v", err)
			}
			if !tc.wantResumeField {
				if _, ok := body["resumable"]; ok {
					t.Fatalf("resumable present in %s", raw)
				}
			} else {
				var got bool
				if err := json.Unmarshal(body["resumable"], &got); err != nil || got != tc.wantResume {
					t.Fatalf("resumable = %s, want %v (err=%v)", body["resumable"], tc.wantResume, err)
				}
			}
			if tc.wantCkpt == "" {
				if _, ok := body["resumeCheckpoint"]; ok {
					t.Fatalf("resumeCheckpoint present in %s", raw)
				}
			} else if got := string(body["resumeCheckpoint"]); got != tc.wantCkpt {
				t.Fatalf("resumeCheckpoint = %s, want %s", got, tc.wantCkpt)
			}
		})
	}
}

// TestPosterPost_StatusResultSerialized asserts the WORK_RESULT verdict
// wire fields on the /status body: `result` carries the runner's parsed
// verdict verbatim, `resultMarker` renders the durable HTML-comment form
// for definitive verdicts only, and both are omitted when the runner
// parsed no marker (backward-compatible additive fields).
func TestPosterPost_StatusResultSerialized(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		workResult string
		wantResult any // nil = field absent
		wantMarker any // nil = field absent
	}{
		{"passed", "passed", "passed", "<!-- WORK_RESULT:passed -->"},
		{"failed", "failed", "failed", "<!-- WORK_RESULT:failed -->"},
		{"blocked", "blocked", "blocked", "<!-- WORK_RESULT:blocked -->"},
		// "unknown" rides the result field (the platform defaults to it
		// anyway) but must NOT render a marker — downstream marker scans
		// only ever see definitive verdicts.
		{"unknown", "unknown", "unknown", nil},
		{"empty omitted", "", nil, nil},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					mu.Lock()
					statusBody = body
					mu.Unlock()
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)

			r := goodResult()
			r.WorkResult = tc.workResult
			if err := p.Post(context.Background(), "sess-wr", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			mu.Lock()
			raw := statusBody
			mu.Unlock()
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("status body not JSON: %v", err)
			}
			if got := body["result"]; got != tc.wantResult {
				t.Errorf("result = %v, want %v", got, tc.wantResult)
			}
			if got := body["resultMarker"]; got != tc.wantMarker {
				t.Errorf("resultMarker = %v, want %v", got, tc.wantMarker)
			}
		})
	}
}

// TestPosterPost_StatusFailureModeSerialized asserts the failureMode field
// is serialised on the /status body across the runner's failure-mode enum,
// and is omitted entirely when empty (backward-compatible additive field).
//
// The table enumerates every constant defined in runner/failure.go so a new
// failure mode added there without a corresponding test entry is caught by
// the round-trip count assertion below — the serialisation path is generic
// (it passes r.FailureMode verbatim), and the final "unknown free-form"
// case proves any non-enum string round-trips identically.
func TestPosterPost_StatusFailureModeSerialized(t *testing.T) {
	t.Parallel()

	// allFailureModes mirrors the wire strings in runner/failure.go. Keep
	// in sync when a new constant is added there (the count check below
	// guards against silent drift).
	allFailureModes := []string{
		runner.FailureWorktreeProvision, // "worktree-provision"
		runner.FailurePromptRender,      // "prompt-render"
		runner.FailureProviderResolve,   // "provider-resolve"
		runner.FailureSpawn,             // "spawn-failed"
		runner.FailureProviderError,     // "provider-error"
		runner.FailureSilentExit,        // "silent-exit"
		runner.FailureLostOwnership,     // "lost-ownership"
		runner.FailureTimeout,           // "timeout"
		runner.FailureBackstop,          // "backstop-failed"
		runner.FailureKitProvision,      // "kit-provision"
		runner.FailureAgentBlocked,      // "agent-blocked"
		// "continue-pr-diverged"
		runner.FailureContinuePullRequestDiverged,
		runner.FailureNoChanges, // "no_changes"
	}
	if got, want := len(allFailureModes), 13; got != want {
		t.Fatalf("failure-mode count = %d, want %d — a constant was added to "+
			"runner/failure.go without updating this table", got, want)
	}

	tests := []struct {
		name        string
		failureMode string
		wantPresent bool
	}{
		{name: "empty omitted", failureMode: "", wantPresent: false},
		// Generic non-enum string must round-trip verbatim — proves the
		// serializer never gates on the known-enum set.
		{name: "unknown free-form", failureMode: "some-future-mode", wantPresent: true},
	}
	for _, mode := range allFailureModes {
		tests = append(tests, struct {
			name        string
			failureMode string
			wantPresent bool
		}{name: mode, failureMode: mode, wantPresent: true})
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					statusBody = body
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)

			r := goodResult()
			r.Status = "failed"
			r.FailureMode = tc.failureMode
			if err := p.Post(context.Background(), "sess-fm", r); err != nil {
				t.Fatalf("Post: %v", err)
			}

			var body map[string]any
			if err := json.Unmarshal(statusBody, &body); err != nil {
				t.Fatalf("status body not JSON: %v (raw %q)", err, statusBody)
			}
			got, present := body["failureMode"]
			if present != tc.wantPresent {
				t.Fatalf("failureMode present = %v, want %v (body %q)", present, tc.wantPresent, statusBody)
			}
			if tc.wantPresent && got != tc.failureMode {
				t.Errorf("failureMode = %v, want %q", got, tc.failureMode)
			}
		})
	}
}

// TestPosterPost_StatusTurnContinuationsSerialized pins that the runner's
// continuation counts reach the status body, and are omitted when none was
// needed.
func TestPosterPost_StatusTurnContinuationsSerialized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   *agent.TurnContinuations
		want string
	}{
		{name: "omitted when none was needed"},
		{name: "counts", in: &agent.TurnContinuations{Continued: 7, Unproductive: 3, Retried: 1, Limit: 3, Ceiling: 50, Exhausted: true}, want: `{"continued":7,"unproductive":3,"retried":1,"limit":3,"ceiling":50,"exhausted":true}`},
		{name: "not exhausted", in: &agent.TurnContinuations{Continued: 1, Limit: 3, Ceiling: 50}, want: `{"continued":1,"unproductive":0,"retried":0,"limit":3,"ceiling":50}`},
		{name: "no ceiling", in: &agent.TurnContinuations{Continued: 60, Limit: 3}, want: `{"continued":60,"unproductive":0,"retried":0,"limit":3,"ceiling":0}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					statusBody = body
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)
			r := goodResult()
			r.TurnContinuations = tc.in
			if tc.in != nil {
				r.MessageTurns = tc.in.Continued + 1
			}
			if err := p.Post(context.Background(), "sess-tc", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(statusBody, &body); err != nil {
				t.Fatalf("status body not JSON: %v (raw %q)", err, statusBody)
			}
			// Turns that messages started are a count of their own.
			if turns, sent := body["messageTurns"]; sent != (tc.in != nil) || sent && string(turns) != strconv.Itoa(tc.in.Continued+1) {
				t.Errorf("messageTurns = %s (present: %v)", turns, sent)
			}
			got, present := body["turnContinuations"]
			if present != (tc.want != "") {
				t.Fatalf("turnContinuations present = %v; want %v (body %s)", present, tc.want != "", statusBody)
			}
			if present && string(got) != tc.want {
				t.Errorf("turnContinuations = %s; want %s", got, tc.want)
			}
		})
	}
}

// TestPosterPost_StatusBudgetBreachSerialized pins that the budget cap the
// runner stopped a session at reaches the status body — beside a completed
// status it is the flag that delivered work ran over its budget — and is
// omitted for a session that stayed within its budget.
func TestPosterPost_StatusBudgetBreachSerialized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status string
		in     *agent.BudgetBreach
		want   string
	}{
		{name: "omitted within budget", status: "completed"},
		{
			name:   "completed over budget",
			status: "completed",
			in:     &agent.BudgetBreach{Cap: "max-tokens", Detail: "max-tokens exceeded: observed=5010000 limit=5000000"},
			want:   `{"cap":"max-tokens","detail":"max-tokens exceeded: observed=5010000 limit=5000000"}`,
		},
		{name: "failed at the cap", status: "failed", in: &agent.BudgetBreach{Cap: "max-duration-seconds"}, want: `{"cap":"max-duration-seconds"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					statusBody = body
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)
			r := goodResult()
			r.Status = tc.status
			r.BudgetBreach = tc.in
			if err := p.Post(context.Background(), "sess-budget", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(statusBody, &body); err != nil {
				t.Fatalf("status body not JSON: %v (raw %q)", err, statusBody)
			}
			if got := string(body["status"]); got != `"`+tc.status+`"` {
				t.Errorf("status = %s; want %q", got, tc.status)
			}
			got, present := body["budgetBreach"]
			if present != (tc.want != "") {
				t.Fatalf("budgetBreach present = %v; want %v (body %s)", present, tc.want != "", statusBody)
			}
			if present && string(got) != tc.want {
				t.Errorf("budgetBreach = %s; want %s", got, tc.want)
			}
		})
	}
}

// TestPosterPost_StatusTokenClassesSerialized pins that every token class
// reaches the status body: input, output, cache-read (from
// CostData.CachedInputTokens), cache-write and reasoning. Zero classes are
// omitted (backward-compatible additive fields an old receiver ignores); a
// nonzero cost posts all four usage keys.
func TestPosterPost_StatusTokenClassesSerialized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		cost      *agent.CostData
		wantKeys  map[string]float64
		omitToken bool
	}{
		{
			name: "all four usage classes",
			cost: &agent.CostData{
				InputTokens: 5, CachedInputTokens: 16526,
				CacheWriteTokens: 1200, OutputTokens: 200, ReasoningTokens: 40,
			},
			wantKeys: map[string]float64{
				"inputTokens": 5, "outputTokens": 200,
				"cacheReadTokens": 16526, "cacheWriteTokens": 1200,
				"reasoningTokens": 40,
			},
		},
		{
			name: "cache writes split by lifetime",
			cost: &agent.CostData{
				CacheWriteTokens: 1200, CacheWrite5mTokens: 200, CacheWrite1hTokens: 1000,
			},
			wantKeys: map[string]float64{
				"cacheWriteTokens": 1200, "cacheWrite5mTokens": 200, "cacheWrite1hTokens": 1000,
			},
		},
		{name: "nil cost omits every token key", omitToken: true},
		{
			name:      "zero cost omits every token key",
			cost:      &agent.CostData{},
			wantKeys:  map[string]float64{},
			omitToken: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					statusBody = body
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)
			r := goodResult()
			r.Cost = tc.cost
			if err := p.Post(context.Background(), "sess-tokens", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			var body map[string]any
			if err := json.Unmarshal(statusBody, &body); err != nil {
				t.Fatalf("status body not JSON: %v (raw %q)", err, statusBody)
			}
			for _, key := range []string{"inputTokens", "outputTokens", "cacheReadTokens", "cacheWriteTokens", "cacheWrite5mTokens", "cacheWrite1hTokens", "reasoningTokens"} {
				got, present := body[key]
				want, wanted := tc.wantKeys[key]
				if tc.omitToken || !wanted {
					if present {
						t.Errorf("%s = %v, want the key omitted (body %s)", key, got, statusBody)
					}
					continue
				}
				if !present || got.(float64) != want {
					t.Errorf("%s = %v, want %v (body %s)", key, got, want, statusBody)
				}
			}
		})
	}
}

// TestPosterPost_StatusReviewVerdictSerialized pins that the structured
// review outcome reaches the status body, and is omitted when empty.
func TestPosterPost_StatusReviewVerdictSerialized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "omitted when empty"},
		{name: "approve", in: "APPROVE", want: `"APPROVE"`},
		{name: "request changes", in: "REQUEST_CHANGES", want: `"REQUEST_CHANGES"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					statusBody = body
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)
			r := goodResult()
			r.ReviewVerdict = tc.in
			if err := p.Post(context.Background(), "sess-rv", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(statusBody, &body); err != nil {
				t.Fatalf("status body not JSON: %v (raw %q)", err, statusBody)
			}
			got, present := body["reviewVerdict"]
			if present != (tc.want != "") {
				t.Fatalf("reviewVerdict present = %v; want %v (body %s)", present, tc.want != "", statusBody)
			}
			if present && string(got) != tc.want {
				t.Errorf("reviewVerdict = %s; want %s", got, tc.want)
			}
		})
	}
}

// TestPosterPost_StatusContinuationOutcomeSerialized pins that the typed
// continue-mode outcome reaches the status body, and is omitted when empty.
func TestPosterPost_StatusContinuationOutcomeSerialized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "omitted when empty"},
		{name: "no-op", in: "no_op", want: `"no_op"`},
		{name: "fixed in place", in: "fixed_in_place", want: `"fixed_in_place"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					statusBody = body
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)
			r := goodResult()
			r.ContinuationOutcome = tc.in
			if err := p.Post(context.Background(), "sess-co", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(statusBody, &body); err != nil {
				t.Fatalf("status body not JSON: %v (raw %q)", err, statusBody)
			}
			got, present := body["continuationOutcome"]
			if present != (tc.want != "") {
				t.Fatalf("continuationOutcome present = %v; want %v (body %s)", present, tc.want != "", statusBody)
			}
			if present && string(got) != tc.want {
				t.Errorf("continuationOutcome = %s; want %s", got, tc.want)
			}
		})
	}
}

// TestPosterPost_StatusDeliveryOutcomeSerialized pins that the typed
// delivery outcome reaches the status body, and is omitted when empty.
func TestPosterPost_StatusDeliveryOutcomeSerialized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   agent.DeliveryOutcome
		want string
	}{
		{name: "omitted when empty"},
		{name: "no changes", in: agent.DeliveryOutcomeNoChanges, want: `"no_changes"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					statusBody = body
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)
			r := goodResult()
			r.DeliveryOutcome = tc.in
			if err := p.Post(context.Background(), "sess-do", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(statusBody, &body); err != nil {
				t.Fatalf("status body not JSON: %v (raw %q)", err, statusBody)
			}
			got, present := body["deliveryOutcome"]
			if present != (tc.want != "") {
				t.Fatalf("deliveryOutcome present = %v; want %v (body %s)", present, tc.want != "", statusBody)
			}
			if present && string(got) != tc.want {
				t.Errorf("deliveryOutcome = %s; want %s", got, tc.want)
			}
		})
	}
}

// TestPosterPost_StatusPreparationSecondsSerialized pins that the
// preparation duration reaches the terminal status body, and is omitted
// when the result recorded none (backward-compatible additive field an
// old receiver ignores). Removing the buildStatusRequest line drops the
// key and fails the populated row.
func TestPosterPost_StatusPreparationSecondsSerialized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   int64
		want string
	}{
		{name: "omitted when none was recorded"},
		{name: "seconds", in: 90, want: `90`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					statusBody = body
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)
			r := goodResult()
			r.PreparationSeconds = tc.in
			if err := p.Post(context.Background(), "sess-prep", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(statusBody, &body); err != nil {
				t.Fatalf("status body not JSON: %v (raw %q)", err, statusBody)
			}
			got, present := body["preparationSeconds"]
			if present != (tc.want != "") {
				t.Fatalf("preparationSeconds present = %v; want %v (body %s)", present, tc.want != "", statusBody)
			}
			if present && string(got) != tc.want {
				t.Errorf("preparationSeconds = %s; want %s", got, tc.want)
			}
		})
	}
}

// TestPosterPost_StatusToolCallsSerialized pins that the session's tool-call
// count reaches the status body as a plain number, with zero emitted
// explicitly: the field has no omitempty, so "did nothing" (0) is
// distinguishable from absent (unknown).
func TestPosterPost_StatusToolCallsSerialized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   int
		want string
	}{
		{name: "zero emitted", in: 0, want: `0`},
		{name: "sum", in: 5, want: `5`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					statusBody = body
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)
			r := goodResult()
			r.ToolCalls = tc.in
			if err := p.Post(context.Background(), "sess-tc", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(statusBody, &body); err != nil {
				t.Fatalf("status body not JSON: %v (raw %q)", err, statusBody)
			}
			got, present := body["toolCalls"]
			if !present {
				t.Fatalf("toolCalls absent from status body %s; want %s", statusBody, tc.want)
			}
			if string(got) != tc.want {
				t.Errorf("toolCalls = %s; want %s", got, tc.want)
			}
		})
	}
}

// TestPosterPost_StatusUpstreamErrorSerialized pins the optional endpoint
// cause on the /status body: a failed session that ended on a 429 with a
// provider code and reset time posts upstreamError with those values, and
// runs without one post nothing new (backward-compatible additive field).
func TestPosterPost_StatusUpstreamErrorSerialized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   *agent.UpstreamError
		want string
	}{
		{name: "omitted without an endpoint error"},
		{
			name: "429 with code and reset",
			in:   &agent.UpstreamError{HTTPStatus: 429, ProviderCode: "usage_limit", ProviderMessage: "Rate limited: quota exhausted", ResetAt: "1777673400"},
			want: `{"httpStatus":429,"providerCode":"usage_limit","providerMessage":"Rate limited: quota exhausted","resetAt":"2026-05-01T22:10:00Z"}`,
		},
		{
			name: "status only",
			in:   &agent.UpstreamError{HTTPStatus: 503},
			want: `{"httpStatus":503}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					statusBody = body
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)
			r := goodResult()
			r.Status = "failed"
			r.FailureMode = runner.FailureProviderError
			r.Error = "the turn still ended on a model provider error after 3 retries: Rate limited"
			r.Upstream = tc.in
			if err := p.Post(context.Background(), "sess-upstream", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(statusBody, &body); err != nil {
				t.Fatalf("status body not JSON: %v (raw %q)", err, statusBody)
			}
			got, present := body["upstreamError"]
			if present != (tc.want != "") {
				t.Fatalf("upstreamError present = %v; want %v (body %s)", present, tc.want != "", statusBody)
			}
			if present && string(got) != tc.want {
				t.Errorf("upstreamError = %s; want %s", got, tc.want)
			}
		})
	}
}

func TestPoster_GenerationIDs(t *testing.T) {
	t.Parallel()
	for _, ids := range [][]string{nil, {}, {"response-one", "response-two"}} {
		t.Run(strings.Join(ids, ","), func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var body map[string]json.RawMessage
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				got, present := body["generationIds"]
				if strings.HasSuffix(req.URL.Path, "/status") && len(ids) > 0 {
					want, _ := json.Marshal(ids)
					if string(got) != string(want) {
						t.Errorf("generationIds = %s; want %s", got, want)
					}
				} else if present {
					t.Errorf("unexpected generationIds = %s", got)
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			r := goodResult()
			r.GenerationIDs = ids
			if err := newPoster(t, srv.URL, 0).Post(t.Context(), "session", r); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestPosterPost_StatusServingReportSerialized asserts the observed serving
// report on the /status body: finalProvider/finalModel/providerAttempts ride
// the wire when the runner observed them and are omitted entirely when
// empty/zero (backward-compatible additive fields — old platforms ignore
// them). A zero attempt total reads as "no call reported" (unknown), never
// as a count, so it is omitted like any other absent observation.
func TestPosterPost_StatusServingReportSerialized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		provider string
		model    string
		attempts int
		want     map[string]any // nil value = field absent
	}{
		{
			name:     "observed response provider with retries",
			provider: "served-provider", model: "served-model-id", attempts: 4,
			want: map[string]any{"finalProvider": "served-provider", "finalModel": "served-model-id", "providerAttempts": float64(4)},
		},
		{
			name:     "observed response provider, single attempt",
			provider: "other-provider", model: "requested-alias", attempts: 1,
			want: map[string]any{"finalProvider": "other-provider", "finalModel": "requested-alias", "providerAttempts": float64(1)},
		},
		{
			name: "nothing observed omitted",
			want: map[string]any{"finalProvider": nil, "finalModel": nil, "providerAttempts": nil},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					statusBody = body
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)
			r := goodResult()
			r.FinalProvider = tc.provider
			r.FinalModel = tc.model
			r.ProviderAttempts = tc.attempts
			if err := p.Post(context.Background(), "sess-serving", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			var body map[string]any
			if err := json.Unmarshal(statusBody, &body); err != nil {
				t.Fatalf("status body not JSON: %v", err)
			}
			for key, want := range tc.want {
				if got := body[key]; got != want {
					t.Errorf("%s = %v, want %v", key, got, want)
				}
			}
		})
	}
}

// TestPosterPost_StatusBaseSHASerialized pins the additive launch-base SHA on
// the /status body: baseSha carries the provision-time branch point
// (agent.Result.BaseSHA) and is omitted when empty for mixed-version
// compatibility. Removing the buildStatusRequest mapping drops the key and
// fails the populated row.
func TestPosterPost_StatusBaseSHASerialized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "omitted when no explicit base", in: "", want: ""},
		{name: "launch base", in: "abc123abc123abc123abc123abc123abc123abcd", want: `"abc123abc123abc123abc123abc123abc123abcd"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusBody []byte
			var completionBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					statusBody = body
				}
				if strings.HasSuffix(r.URL.Path, "/completion") {
					completionBody = body
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)
			r := goodResult()
			r.BaseSHA = tc.in
			if err := p.Post(context.Background(), "sess-base", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(statusBody, &body); err != nil {
				t.Fatalf("status body not JSON: %v (raw %q)", err, statusBody)
			}
			got, present := body["baseSha"]
			if present != (tc.want != "") {
				t.Fatalf("baseSha present = %v; want %v (body %s)", present, tc.want != "", statusBody)
			}
			if present && string(got) != tc.want {
				t.Errorf("baseSha = %s; want %s", got, tc.want)
			}
			// The completion comment wire shape is unchanged: no base key.
			var completion map[string]json.RawMessage
			if err := json.Unmarshal(completionBody, &completion); err != nil {
				t.Fatalf("completion body not JSON: %v", err)
			}
			if _, present := completion["baseSha"]; present {
				t.Fatalf("completion body carries baseSha: %s", completionBody)
			}
		})
	}
}

// TestPosterPost_StatusHeadlessFailureEvidenceSerialized pins the five
// headless failure keys on the terminal status body: a failed run with an
// exit code, a bounded tail and a phase/decider/code posts all five keys, and a
// run without them omits every one. Dropping any buildStatusRequest
// forwarding line fails the populated row.
func TestPosterPost_StatusHeadlessFailureEvidenceSerialized(t *testing.T) {
	t.Parallel()
	exitCode := 3
	populated := goodResult()
	populated.Status = "failed"
	populated.FailureMode = runner.FailureProviderError
	populated.Error = "endpoint refused"
	populated.ExitCode = &exitCode
	populated.OutputTail = "redacted tail"
	populated.FailurePhase = "stream"
	populated.FailureDecidedBy = "runner"
	populated.FailureCode = "a-code"
	cases := []struct {
		name   string
		result agent.Result
		want   map[string]string
	}{
		{
			name:   "failed run posts all five keys",
			result: populated,
			want: map[string]string{
				"exitCode":         `3`,
				"outputTail":       `"redacted tail"`,
				"failurePhase":     `"stream"`,
				"failureDecidedBy": `"runner"`,
				"failureCode":      `"a-code"`,
			},
		},
		{
			name:   "run without evidence omits all five keys",
			result: goodResult(),
			want:   map[string]string{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					statusBody = body
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)
			if err := p.Post(context.Background(), "sess-headless-evidence", tc.result); err != nil {
				t.Fatalf("Post: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(statusBody, &body); err != nil {
				t.Fatalf("status body not JSON: %v (raw %q)", err, statusBody)
			}
			for _, key := range []string{"exitCode", "outputTail", "failurePhase", "failureDecidedBy", "failureCode"} {
				got, present := body[key]
				want, wantPresent := tc.want[key]
				if present != wantPresent {
					t.Fatalf("%s present = %v; want %v (body %s)", key, present, wantPresent, statusBody)
				}
				if wantPresent && string(got) != want {
					t.Errorf("%s = %s; want %s", key, got, want)
				}
			}
		})
	}
}

// TestPosterPost_StatusDependencyPreparationSerialized pins that the
// production poster carries the exact bounded preparation report, omits
// it for old/no-report results, and never interpolates raw installer
// output. Dropping the poster assignment or interpolating installer
// errors fails it (AC-4 RED).
func TestPosterPost_StatusDependencyPreparationSerialized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   *agent.DependencyPreparation
		want string
	}{
		{name: "omitted when no report", in: nil, want: ""},
		{name: "ready", in: &agent.DependencyPreparation{Pnpm: agent.DependencyPreparationReady, Go: agent.DependencyPreparationReady}, want: `{"pnpm":"ready","go":"ready"}`},
		{name: "failed pnpm only", in: &agent.DependencyPreparation{Pnpm: agent.DependencyPreparationFailed}, want: `{"pnpm":"failed"}`},
		{name: "timed out go only", in: &agent.DependencyPreparation{Go: agent.DependencyPreparationTimedOut}, want: `{"go":"timed_out"}`},
		{name: "skipped read-only", in: &agent.DependencyPreparation{Pnpm: agent.DependencyPreparationSkippedReadOnly}, want: `{"pnpm":"skipped_read_only"}`},
		{name: "skipped security", in: &agent.DependencyPreparation{Go: agent.DependencyPreparationSkippedSecurity}, want: `{"go":"skipped_security"}`},
		{name: "mixed", in: &agent.DependencyPreparation{Pnpm: agent.DependencyPreparationFailed, Go: agent.DependencyPreparationReady}, want: `{"pnpm":"failed","go":"ready"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/status") {
					statusBody = body
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)
			p := newPoster(t, srv.URL, 0)
			r := goodResult()
			r.DependencyPreparation = tc.in
			if err := p.Post(context.Background(), "sess-depprep", r); err != nil {
				t.Fatalf("Post: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(statusBody, &body); err != nil {
				t.Fatalf("status body not JSON: %v (raw %q)", err, statusBody)
			}
			got, present := body["dependencyPreparation"]
			if present != (tc.want != "") {
				t.Fatalf("dependencyPreparation present = %v; want %v (body %s)", present, tc.want != "", statusBody)
			}
			if present && string(got) != tc.want {
				t.Errorf("dependencyPreparation = %s; want %s", got, tc.want)
			}
		})
	}
}

// TestPosterPost_StatusDependencyPreparationOmitsRawErrors proves the
// bounded report never carries raw installer output even when the
// terminal error does: error-output sentinels appear in error.message
// but never in dependencyPreparation.
func TestPosterPost_StatusDependencyPreparationOmitsRawErrors(t *testing.T) {
	t.Parallel()
	var statusBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/status") {
			statusBody = body
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	p := newPoster(t, srv.URL, 0)
	r := goodResult()
	r.Error = "install failed: SENTINEL-install-stdout with output SENTINEL-raw-bytes"
	r.DependencyPreparation = &agent.DependencyPreparation{Pnpm: agent.DependencyPreparationFailed}
	if err := p.Post(context.Background(), "sess-depprep-sentinel", r); err != nil {
		t.Fatalf("Post: %v", err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(statusBody, &body); err != nil {
		t.Fatalf("status body not JSON: %v (raw %q)", err, statusBody)
	}
	got, present := body["dependencyPreparation"]
	if !present {
		t.Fatalf("dependencyPreparation missing (body %s)", statusBody)
	}
	for _, sentinel := range []string{"SENTINEL-install-stdout", "SENTINEL-raw-bytes"} {
		if strings.Contains(string(got), sentinel) {
			t.Errorf("dependencyPreparation leaks raw installer text %q: %s", sentinel, got)
		}
	}
}

// TestPosterPreparedBodyPreservesDependencyPreparation pins the
// prepared/replayed contract: the immutable prepared status bytes carry
// the exact bounded report and replay preserves it.
func TestPosterPreparedBodyPreservesDependencyPreparation(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	p := newPoster(t, srv.URL, 0)
	r := goodResult()
	r.DependencyPreparation = &agent.DependencyPreparation{Pnpm: agent.DependencyPreparationTimedOut, Go: agent.DependencyPreparationTimedOut}
	prepared, err := p.PrepareTerminalStatusBody(context.Background(), "sess-depprep-prepared", r, nil)
	if err != nil {
		t.Fatalf("PrepareTerminalStatusBody: %v", err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(prepared, &body); err != nil {
		t.Fatalf("prepared body not JSON: %v (raw %q)", err, prepared)
	}
	got, present := body["dependencyPreparation"]
	if !present {
		t.Fatalf("prepared body omits dependencyPreparation: %s", prepared)
	}
	want := `{"pnpm":"timed_out","go":"timed_out"}`
	if string(got) != want {
		t.Fatalf("prepared dependencyPreparation = %s; want %s", got, want)
	}
	// An old/no-report result prepares without the key (byte-compatible).
	plain, err := p.PrepareTerminalStatusBody(context.Background(), "sess-depprep-plain", goodResult(), nil)
	if err != nil {
		t.Fatalf("PrepareTerminalStatusBody: %v", err)
	}
	var plainBody map[string]json.RawMessage
	if err := json.Unmarshal(plain, &plainBody); err != nil {
		t.Fatalf("prepared body not JSON: %v (raw %q)", err, plain)
	}
	if _, present := plainBody["dependencyPreparation"]; present {
		t.Fatalf("prepared body carries dependencyPreparation for old result: %s", plain)
	}
}
