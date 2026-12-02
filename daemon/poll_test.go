package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/executioncell"
	"github.com/RenseiAI/donmai/runner"
)

// pollTestSlogMu serializes the process-global slog default while tests in
// this file replace it to inspect warning output. Daemon integration tests
// also use it while a heartbeat may emit through the default logger.
var pollTestSlogMu sync.Mutex

func lockPollTestSlog(t *testing.T) {
	t.Helper()
	pollTestSlogMu.Lock()
	t.Cleanup(pollTestSlogMu.Unlock)
}

// TestPollService_DispatchesWork covers the happy path: poll endpoint returns
// a single work item and the OnWork handler is invoked once with the matching
// session id.
func TestPollService_DispatchesWork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/api/workers/wkr_test/poll") {
			http.Error(w, "wrong path", http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer rt-jwt" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		// Only return work on the first call so the test is deterministic.
		if hits.Add(1) > 1 {
			_ = json.NewEncoder(w).Encode(PollResponse{Work: []PollWorkItem{}})
			return
		}
		_ = json.NewEncoder(w).Encode(PollResponse{Work: []PollWorkItem{{
			SessionID:  "sess-1",
			Repository: "github.com/foo/bar",
			Ref:        "main",
		}}})
	}))
	t.Cleanup(srv.Close)

	var dispatched []PollWorkItem
	var mu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(1)

	p := NewPollService(PollOptions{
		WorkerID:        "wkr_test",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "rt-jwt",
		IntervalSeconds: 1,
		OnWork: func(item PollWorkItem) error {
			mu.Lock()
			defer mu.Unlock()
			if len(dispatched) == 0 {
				wg.Done()
			}
			dispatched = append(dispatched, item)
			return nil
		},
	})
	p.Start()
	defer p.Stop()

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("OnWork never invoked within 3s")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dispatched) == 0 {
		t.Fatal("expected at least one dispatch")
	}
	if dispatched[0].SessionID != "sess-1" {
		t.Errorf("SessionID = %q, want sess-1", dispatched[0].SessionID)
	}
	if dispatched[0].Repository != "github.com/foo/bar" {
		t.Errorf("Repository = %q", dispatched[0].Repository)
	}
}

// TestPollService_EmptyWorkNoDispatch confirms that when work[] is empty,
// OnWork is not invoked at all.
func TestPollServiceStopContextBoundsBlockedCallbackAndLaterCallJoins(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(PollResponse{Work: []PollWorkItem{{SessionID: "blocked"}}})
	}))
	t.Cleanup(srv.Close)

	p := NewPollService(PollOptions{
		WorkerID:        "wkr-blocked",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "rt",
		IntervalSeconds: 1,
		OnWork: func(PollWorkItem) error {
			close(entered)
			<-release // deliberately ignores poll cancellation
			return nil
		},
	})
	p.Start()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("poll callback did not enter")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := p.StopContext(ctx); err != context.DeadlineExceeded {
		t.Fatalf("first StopContext = %v, want deadline exceeded", err)
	}
	close(release)
	if err := p.StopContext(context.Background()); err != nil {
		t.Fatalf("second StopContext did not join poll loop: %v", err)
	}
}

func TestPollService_EmptyWorkNoDispatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(PollResponse{Work: []PollWorkItem{}})
	}))
	t.Cleanup(srv.Close)

	var calls atomic.Int32
	p := NewPollService(PollOptions{
		WorkerID:        "wkr_empty",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "rt",
		IntervalSeconds: 1,
		OnWork: func(_ PollWorkItem) error {
			calls.Add(1)
			return nil
		},
	})
	p.Start()
	time.Sleep(1500 * time.Millisecond) // let two ticks happen
	p.Stop()

	if got := calls.Load(); got != 0 {
		t.Errorf("OnWork called %d times for empty work[]; want 0", got)
	}
}

// TestPollService_401TriggersReregister confirms that an HTTP 401 from the
// poll endpoint triggers OnReregister and the loop continues with the fresh
// credentials returned.
func TestPollService_401TriggersReregister(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := hits.Add(1)
		if count == 1 {
			http.Error(w, `{"error":"runtime jwt expired"}`, http.StatusUnauthorized)
			return
		}
		// Subsequent calls should carry the fresh JWT.
		if r.Header.Get("Authorization") != "Bearer fresh-jwt" {
			http.Error(w, "wrong auth", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(PollResponse{Work: []PollWorkItem{}})
	}))
	t.Cleanup(srv.Close)

	var reregistered atomic.Int32
	done := make(chan struct{})
	var doneOnce sync.Once
	p := NewPollService(PollOptions{
		WorkerID:        "wkr_test",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "stale-jwt",
		IntervalSeconds: 1,
		OnWork:          func(_ PollWorkItem) error { return nil },
		OnReregister: func(_ context.Context, _ string) (string, string, error) {
			reregistered.Add(1)
			doneOnce.Do(func() { close(done) })
			return "wkr_test", "fresh-jwt", nil
		},
	})
	p.Start()
	defer p.Stop()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("OnReregister never fired within 3s")
	}

	if got := reregistered.Load(); got < 1 {
		t.Errorf("OnReregister called %d times; want >= 1", got)
	}
}

// TestPollService_404TriggersReregisterWithWorkerNotFoundReason confirms
// that an HTTP 404 "Worker not found" from the poll endpoint triggers
// OnReregister and passes the distinct reason "worker-not-found" rather
// than the generic "auth-failure", so the recovery path can tell a
// missing-worker rejection from an expired-token one and log it as such.
//
// The reason is a CLASSIFICATION, not an instruction: RefreshRuntimeToken
// still probes the refresh endpoint to find out whether the registration
// actually exists. See RefreshRuntimeToken for why acting on this reason
// alone put the daemon into a re-registration loop.
func TestPollService_404TriggersReregisterWithWorkerNotFoundReason(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count := hits.Add(1)
		if count == 1 {
			http.Error(w, `{"error":"Worker not found"}`, http.StatusNotFound)
			return
		}
		// Subsequent calls succeed (new worker registered).
		_ = json.NewEncoder(w).Encode(PollResponse{Work: []PollWorkItem{}})
	}))
	t.Cleanup(srv.Close)

	var gotReason string
	var reasonMu sync.Mutex
	done := make(chan struct{})
	var doneOnce sync.Once
	p := NewPollService(PollOptions{
		WorkerID:        "wkr_gone",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "valid-jwt",
		IntervalSeconds: 1,
		OnWork:          func(_ PollWorkItem) error { return nil },
		OnReregister: func(_ context.Context, reason string) (string, string, error) {
			reasonMu.Lock()
			gotReason = reason
			reasonMu.Unlock()
			doneOnce.Do(func() { close(done) })
			return "wkr_new", "new-jwt", nil
		},
	})
	p.Start()
	defer p.Stop()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("OnReregister never fired within 3s")
	}

	reasonMu.Lock()
	defer reasonMu.Unlock()
	if gotReason != "worker-not-found" {
		t.Errorf("OnReregister reason = %q, want %q (a 404 must be classified distinctly from a 401 so the recovery path and the logs can tell them apart)", gotReason, "worker-not-found")
	}
}

// TestPollService_401PassesCorrectReason confirms that an HTTP 401 from the
// poll endpoint passes reason="runtime-token-expired" (or "unauthorized")
// so RefreshRuntimeToken can try the JWT-refresh probe before falling back
// to full re-registration.
func TestPollService_401PassesCorrectReason(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count := hits.Add(1)
		if count == 1 {
			http.Error(w, `{"error":"Runtime token expired; re-present registration token to refresh"}`, http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(PollResponse{Work: []PollWorkItem{}})
	}))
	t.Cleanup(srv.Close)

	var gotReason string
	var reasonMu sync.Mutex
	done := make(chan struct{})
	var doneOnce sync.Once
	p := NewPollService(PollOptions{
		WorkerID:        "wkr_expired",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "expired-jwt",
		IntervalSeconds: 1,
		OnWork:          func(_ PollWorkItem) error { return nil },
		OnReregister: func(_ context.Context, reason string) (string, string, error) {
			reasonMu.Lock()
			gotReason = reason
			reasonMu.Unlock()
			doneOnce.Do(func() { close(done) })
			return "wkr_expired", "fresh-jwt", nil
		},
	})
	p.Start()
	defer p.Stop()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("OnReregister never fired within 3s")
	}

	reasonMu.Lock()
	defer reasonMu.Unlock()
	if gotReason != "runtime-token-expired" {
		t.Errorf("OnReregister reason = %q, want %q", gotReason, "runtime-token-expired")
	}
}

// TestPollResponse_DecodesLiveWireShape is the regression for the v0.4.1
// poll-decode bug: the platform's QueuedWork serialises `queuedAt` as a
// Unix-millisecond NUMBER, not a string. Before the fix this exact body
// failed with:
//
//	json: cannot unmarshal number into Go struct field
//	PollWorkItem.work.queuedAt of type string
//
// The body below mirrors the live payload pulled from the prod Redis key
// `agent:session:0b5e88d9-32d0-4aca-9f8c-caf82f2b399c` (smoke-alpha,
// workflow wf_cd531d2bc7b3, daemon wkr_4db299d9483948cf), trimmed to the
// platform's QueuedWork wire shape (work-queue.ts -> QueuedWork interface).
// Unknown fields (issueId, issueIdentifier, organizationId, etc.) must be
// silently ignored by the decoder.
func TestPollResponse_DecodesLiveWireShape(t *testing.T) {
	body := []byte(`{
		"work": [{
			"sessionId": "0b5e88d9-32d0-4aca-9f8c-caf82f2b399c",
			"issueId": "08f26531-f5d2-49dc-b412-b42cef0cbffa",
			"issueIdentifier": "DEV-1",
			"priority": 4,
			"queuedAt": 1777658441780,
			"workType": "research",
			"projectName": "smoke-alpha",
			"providerSessionId": "0b5e88d9-32d0-4aca-9f8c-caf82f2b399c"
		}],
		"hasInboxMessages": false,
		"preClaimed": true,
		"claimedSessionIds": ["0b5e88d9-32d0-4aca-9f8c-caf82f2b399c"]
	}`)

	var resp PollResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode live wire shape: %v", err)
	}
	if len(resp.Work) != 1 {
		t.Fatalf("Work len = %d, want 1", len(resp.Work))
	}
	got := resp.Work[0]
	if got.SessionID != "0b5e88d9-32d0-4aca-9f8c-caf82f2b399c" {
		t.Errorf("SessionID = %q", got.SessionID)
	}
	if got.QueuedAt != 1777658441780 {
		t.Errorf("QueuedAt = %d, want 1777658441780", got.QueuedAt)
	}
	if got.Priority != 4 {
		t.Errorf("Priority = %d, want 4", got.Priority)
	}
	if got.ProjectName != "smoke-alpha" {
		t.Errorf("ProjectName = %q", got.ProjectName)
	}
	if !resp.PreClaimed {
		t.Error("PreClaimed = false, want true")
	}
	if len(resp.ClaimedSessionIDs) != 1 {
		t.Fatalf("ClaimedSessionIDs len = %d, want 1", len(resp.ClaimedSessionIDs))
	}
}

// TestPollResponse_IgnoresLegacyInbox checks that retired inbox keys remain
// unknown fields and cannot prevent ordinary work from being dispatched.
func TestPollResponse_IgnoresLegacyInbox(t *testing.T) {
	t.Run("response fields", func(t *testing.T) {
		for _, name := range []string{"InboxMessages", "HasInboxMessages"} {
			if _, ok := reflect.TypeFor[PollResponse]().FieldByName(name); ok {
				t.Errorf("PollResponse still declares %s", name)
			}
		}
	})

	t.Run("poll dispatch", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{
				"work": [{"sessionId": "legacy-inbox-work", "queuedAt": 1777658441780}],
				"inboxMessages": {"running-session": [{"text": "legacy message", "kind": "user"}]},
				"hasInboxMessages": true
			}`)
		}))
		t.Cleanup(srv.Close)

		var dispatched []PollWorkItem
		var warnings []string
		p := NewPollService(PollOptions{
			WorkerID:        "wkr_test",
			OrchestratorURL: srv.URL,
			OnWork: func(item PollWorkItem) error {
				dispatched = append(dispatched, item)
				return nil
			},
			LogWarn: func(format string, args ...any) {
				warnings = append(warnings, fmt.Sprintf(format, args...))
			},
		})
		p.pollOnce(context.Background())
		if len(warnings) != 0 {
			t.Fatalf("poll warnings: %v", warnings)
		}
		if len(dispatched) != 1 {
			t.Fatalf("dispatched %d work items, want 1", len(dispatched))
		}
		if got := dispatched[0]; got.SessionID != "legacy-inbox-work" || got.QueuedAt != 1777658441780 {
			t.Fatalf("dispatched work = %+v", got)
		}
	})
}

// TestPollService_DaemonIntegration covers the end-to-end wiring through
// daemon.Start: a poll-loop tick that returns a work item lands in the
// spawner's AcceptWork path. Uses a stub spawner command so the spawned
// "session" exits immediately.
func TestPollService_DaemonIntegration(t *testing.T) {
	lockPollTestSlog(t)
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")

	var (
		hits        atomic.Int32
		registerHit atomic.Int32
	)
	heartbeatComplete := make(chan struct{})
	mux := http.NewServeMux()
	//nolint:gosec // synthetic test response
	mux.HandleFunc("/api/workers/register", func(w http.ResponseWriter, _ *http.Request) {
		registerHit.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"workerId":          "wkr_int",
			"runtimeToken":      "rt.fake.jwt", // non-stub prefix → poll loop starts
			"heartbeatInterval": 30000,
			"pollInterval":      1000,
		})
	})
	mux.HandleFunc("/api/workers/wkr_int/poll", func(w http.ResponseWriter, _ *http.Request) {
		count := hits.Add(1)
		if count == 1 {
			_ = json.NewEncoder(w).Encode(PollResponse{Work: []PollWorkItem{{
				SessionID:  "int-sess-1",
				Repository: "github.com/foo/bar",
				Ref:        "main",
			}}})
			return
		}
		_ = json.NewEncoder(w).Encode(PollResponse{Work: []PollWorkItem{}})
	})
	mux.HandleFunc("/api/workers/wkr_int/heartbeat", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		close(heartbeatComplete)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	configPath := filepath.Join(dir, "daemon.yaml")
	jwtPath := filepath.Join(dir, "daemon.jwt")
	cfg := DefaultConfig()
	cfg.Machine.ID = "test-int"
	cfg.Orchestrator.URL = srv.URL
	cfg.Orchestrator.AuthToken = "rsk_live_xxx"
	cfg.Projects = []ProjectConfig{{
		ID:         "p1",
		Repository: "github.com/foo/bar",
	}}
	if err := WriteConfig(configPath, cfg); err != nil {
		t.Fatalf("write config: %v", err)
	}

	d := New(Options{
		ConfigPath: configPath,
		JWTPath:    jwtPath,
		HTTPHost:   "127.0.0.1",
		HTTPPort:   0, // unused — we don't start the server
		SkipWizard: true,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := d.Start(ctx); err != nil {
		t.Fatalf("daemon Start: %v", err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })

	// Wait for the poll loop to dispatch the work item and the spawner to
	// transition through started → ended (the stub /bin/sh worker exits
	// immediately).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if hits.Load() >= 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if hits.Load() < 1 {
		t.Fatal("poll endpoint never hit")
	}
	if registerHit.Load() < 1 {
		t.Errorf("register endpoint never hit; got %d", registerHit.Load())
	}
	select {
	case <-heartbeatComplete:
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat endpoint never completed")
	}
}

// withCapturedSlog redirects slog's default logger to an in-memory buffer
// for the duration of the test, returning the buffer and a restore func.
func withCapturedSlog(t *testing.T) (*bytes.Buffer, func()) {
	t.Helper()
	lockPollTestSlog(t)
	buf := &bytes.Buffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	return buf, func() { slog.SetDefault(prev) }
}

// TestPollItemToSessionDetail_ResolvesProjectNameToRepoURL is the v0.5.2
// regression test: when the platform sends projectName="smoke-alpha"
// (the Linear project slug, with no repository field on the wire — see
// the live Redis payload in TestPollResponse_DecodesLiveWireShape) and
// the daemon's allowlist has a matching entry, SessionDetail.repository
// MUST be the entry's GitHub URL so `git clone` succeeds. Before this
// fix the runner received "smoke-alpha" and failed with
// "fatal: repository 'smoke-alpha' does not exist".
func TestPollItemToSessionDetail_ResolvesProjectNameToRepoURL(t *testing.T) {
	projects := []ProjectConfig{{
		ID:         "smoke-alpha",
		Repository: "https://github.com/RenseiAI/rensei-smokes-alpha",
	}}
	item := PollWorkItem{
		SessionID:   "sess-1",
		ProjectName: "smoke-alpha",
	}

	detail := PollItemToSessionDetail(item, projects, "https://platform.example", "tok", "wkr-1")

	if got, want := detail.Repository, "https://github.com/RenseiAI/rensei-smokes-alpha"; got != want {
		t.Errorf("Repository = %q, want %q", got, want)
	}
	if got, want := detail.ProjectName, "smoke-alpha"; got != want {
		t.Errorf("ProjectName = %q, want %q", got, want)
	}
	if detail.SessionID != "sess-1" {
		t.Errorf("SessionID = %q", detail.SessionID)
	}
	if detail.PlatformURL != "https://platform.example" {
		t.Errorf("PlatformURL = %q", detail.PlatformURL)
	}
	if detail.AuthToken != "tok" {
		t.Errorf("AuthToken = %q", detail.AuthToken)
	}
	if detail.WorkerID != "wkr-1" {
		t.Errorf("WorkerID = %q", detail.WorkerID)
	}
}

// TestPollItemToSessionDetail_WorkerCapabilities covers the deterministic-
// landing (FD-3) capability wire: with no option the SessionDetail carries no
// capabilities (mixed-version-safe default); WithWorkerCapabilities advertises
// the daemon's worker capability flags through to the runner.
func TestPollItemToSessionDetail_WorkerCapabilities(t *testing.T) {
	item := PollWorkItem{SessionID: "sess-cap"}

	// Default: no option → Capabilities stays nil (every capability false).
	bare := PollItemToSessionDetail(item, nil, "", "", "")
	if bare.Capabilities != nil {
		t.Errorf("Capabilities = %v; want nil (default)", bare.Capabilities)
	}

	// An empty/nil map is a no-op (still nil — not an empty map).
	empty := PollItemToSessionDetail(item, nil, "", "", "", WithWorkerCapabilities(nil))
	if empty.Capabilities != nil {
		t.Errorf("Capabilities = %v; want nil for empty option", empty.Capabilities)
	}

	// A populated map is advertised through, defensively copied.
	src := map[string]bool{"merge-queue": true}
	withCaps := PollItemToSessionDetail(item, nil, "", "", "", WithWorkerCapabilities(src))
	if got := withCaps.Capabilities["merge-queue"]; !got {
		t.Errorf("Capabilities[merge-queue] = %v; want true", got)
	}
	// Mutating the source after the call must not affect the stored detail.
	src["merge-queue"] = false
	if !withCaps.Capabilities["merge-queue"] {
		t.Error("WithWorkerCapabilities did not defensively copy the map")
	}
}

// boolPtr is a test helper for building *bool option args.
func boolPtr(b bool) *bool { return &b }

// TestWithMergeQueueLanding covers the per-org merge-queue landing option that
// stamps Capabilities["merge-queue"] from the coordinator's per-item flag,
// replacing the org-agnostic worker capability when present:
//
//   - nil ⇒ no-op (an older coordinator that omits the field): the legacy
//     WorkerCapabilities value stands, so absent stays distinguishable from an
//     explicit false.
//   - &true ⇒ merge-queue=true (defer Delivered→Accepted to the finalizer).
//   - &false ⇒ merge-queue=false, OVERRIDING a legacy true (direct transition).
func TestWithMergeQueueLanding(t *testing.T) {
	item := PollWorkItem{SessionID: "sess-mql"}

	// nil flag is a no-op: a SessionDetail built with a legacy merge-queue=true
	// keeps that value (option must not clobber the legacy capability).
	legacy := PollItemToSessionDetail(item, nil, "", "", "",
		WithWorkerCapabilities(map[string]bool{capabilityMergeQueue: true}),
		WithMergeQueueLanding(nil))
	if got := legacy.Capabilities[capabilityMergeQueue]; !got {
		t.Errorf("nil flag clobbered legacy capability: merge-queue = %v, want true (no-op)", got)
	}

	// nil flag with NO legacy capability leaves Capabilities nil entirely.
	bare := PollItemToSessionDetail(item, nil, "", "", "", WithMergeQueueLanding(nil))
	if bare.Capabilities != nil {
		t.Errorf("nil flag created a Capabilities map: %v, want nil", bare.Capabilities)
	}

	// &true sets merge-queue=true even with no prior capability map.
	on := PollItemToSessionDetail(item, nil, "", "", "", WithMergeQueueLanding(boolPtr(true)))
	if got := on.Capabilities[capabilityMergeQueue]; !got {
		t.Errorf("&true: merge-queue = %v, want true", got)
	}

	// &false sets merge-queue=false, OVERRIDING a legacy true (per-org flag wins
	// because the option is appended after WithWorkerCapabilities).
	off := PollItemToSessionDetail(item, nil, "", "", "",
		WithWorkerCapabilities(map[string]bool{capabilityMergeQueue: true}),
		WithMergeQueueLanding(boolPtr(false)))
	if got := off.Capabilities[capabilityMergeQueue]; got {
		t.Errorf("&false: merge-queue = %v, want false (per-org flag overrides legacy true)", got)
	}
}

// TestPollItemToSessionDetail_FallsBackOnNoAllowlistMatch verifies the
// non-match path: the SessionDetail.repository is whatever was on the
// wire, and a Warn log is emitted so operators see the fallback.
func TestPollItemToSessionDetail_FallsBackOnNoAllowlistMatch(t *testing.T) {
	buf, restore := withCapturedSlog(t)
	defer restore()

	projects := []ProjectConfig{{
		ID:         "smoke-alpha",
		Repository: "https://github.com/RenseiAI/rensei-smokes-alpha",
	}}
	item := PollWorkItem{
		SessionID:   "sess-2",
		ProjectName: "smoke-charlie", // not in allowlist
	}

	detail := PollItemToSessionDetail(item, projects, "https://platform.example", "tok", "wkr-1")

	if got, want := detail.Repository, "smoke-charlie"; got != want {
		t.Errorf("Repository = %q, want %q (fallback to projectName)", got, want)
	}
	if got, want := detail.ProjectName, "smoke-charlie"; got != want {
		t.Errorf("ProjectName = %q, want %q", got, want)
	}
	logs := buf.String()
	if !strings.Contains(logs, "no allowlist match") {
		t.Errorf("expected Warn log containing 'no allowlist match'; got: %s", logs)
	}
	if !strings.Contains(logs, "smoke-charlie") {
		t.Errorf("expected log to mention the unmatched projectName; got: %s", logs)
	}
}

// TestPollItemToSessionDetail_EmptyProjectName confirms that when no
// project context is on the wire the helper returns an empty
// repository field (no resolve attempted, no log emitted).
func TestPollItemToSessionDetail_EmptyProjectName(t *testing.T) {
	buf, restore := withCapturedSlog(t)
	defer restore()

	projects := []ProjectConfig{{
		ID:         "smoke-alpha",
		Repository: "https://github.com/RenseiAI/rensei-smokes-alpha",
	}}
	item := PollWorkItem{SessionID: "sess-3"}

	detail := PollItemToSessionDetail(item, projects, "", "", "")

	if detail.Repository != "" {
		t.Errorf("Repository = %q, want empty", detail.Repository)
	}
	if detail.ProjectName != "" {
		t.Errorf("ProjectName = %q, want empty", detail.ProjectName)
	}
	if got := buf.String(); strings.Contains(got, "no allowlist match") {
		t.Errorf("Warn log should not fire on empty projectName; got: %s", got)
	}
}

// TestPollItemToSessionDetail_RepositoryURLOnWireMatchesAllowlist
// covers the rare case where the platform already sent the canonical
// URL on the wire (forward-compat). The allowlist match still
// succeeds and the canonical URL is preserved.
func TestPollItemToSessionDetail_RepositoryURLOnWireMatchesAllowlist(t *testing.T) {
	projects := []ProjectConfig{{
		ID:         "smoke-alpha",
		Repository: "https://github.com/RenseiAI/rensei-smokes-alpha",
	}}
	item := PollWorkItem{
		SessionID:   "sess-4",
		ProjectName: "smoke-alpha",
		Repository:  "https://github.com/RenseiAI/rensei-smokes-alpha",
	}

	detail := PollItemToSessionDetail(item, projects, "", "", "")

	if got, want := detail.Repository, "https://github.com/RenseiAI/rensei-smokes-alpha"; got != want {
		t.Errorf("Repository = %q, want %q", got, want)
	}
	if got, want := detail.ProjectName, "smoke-alpha"; got != want {
		t.Errorf("ProjectName = %q, want %q", got, want)
	}
}

// TestPollItemToSessionSpec_ResolvesProjectName mirrors the
// SessionDetail test for the SessionSpec path so the spawner sees the
// resolved URL too. (Spec is what the WorkerSpawner.findProjectLocked
// matcher consumes.)
func TestPollItemToSessionSpec_ResolvesProjectName(t *testing.T) {
	projects := []ProjectConfig{{
		ID:         "smoke-alpha",
		Repository: "https://github.com/RenseiAI/rensei-smokes-alpha",
	}}
	item := PollWorkItem{
		SessionID:   "sess-5",
		ProjectName: "smoke-alpha",
		Ref:         "main",
	}

	spec := PollItemToSessionSpec(item, projects)

	if got, want := spec.Repository, "https://github.com/RenseiAI/rensei-smokes-alpha"; got != want {
		t.Errorf("Repository = %q, want %q", got, want)
	}
	if spec.SessionID != "sess-5" {
		t.Errorf("SessionID = %q", spec.SessionID)
	}
	if spec.Ref != "main" {
		t.Errorf("Ref = %q", spec.Ref)
	}
}

// TestPollItemToSessionSpec_ProjectNameFromAllowlist asserts that
// PollItemToSessionSpec populates spec.ProjectName with the matched
// ProjectConfig.ID when an allowlist entry is found, and leaves it
// empty when no entry matches. This is a table-driven extension of the
// existing TestPollItemToSessionSpec_ResolvesProjectName to cover the
// new A1/A2 field semantics.
func TestPollItemToSessionSpec_ProjectNameFromAllowlist(t *testing.T) {
	projects := []ProjectConfig{
		{ID: "smoke-alpha", Repository: "https://github.com/acme/alpha"},
		{ID: "smoke-beta", Repository: "https://github.com/acme/beta"},
	}

	cases := []struct {
		name            string
		item            PollWorkItem
		wantProjectName string
		wantRepository  string
	}{
		{
			name: "matched by project name slug",
			item: PollWorkItem{
				SessionID:   "sess-a",
				ProjectName: "smoke-alpha",
				Ref:         "main",
			},
			wantProjectName: "smoke-alpha",
			wantRepository:  "https://github.com/acme/alpha",
		},
		{
			name: "matched by repository URL",
			item: PollWorkItem{
				SessionID:  "sess-b",
				Repository: "https://github.com/acme/beta",
				Ref:        "main",
			},
			wantProjectName: "smoke-beta",
			wantRepository:  "https://github.com/acme/beta",
		},
		{
			name: "no allowlist match leaves ProjectName empty",
			item: PollWorkItem{
				SessionID:   "sess-c",
				ProjectName: "unknown-project",
				Ref:         "main",
			},
			wantProjectName: "",
			wantRepository:  "unknown-project", // falls through to item.ProjectName
		},
		{
			name: "empty item leaves ProjectName and Repository empty",
			item: PollWorkItem{
				SessionID: "sess-d",
				Ref:       "main",
			},
			wantProjectName: "",
			wantRepository:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := PollItemToSessionSpec(tc.item, projects)
			if spec.ProjectName != tc.wantProjectName {
				t.Errorf("ProjectName = %q, want %q", spec.ProjectName, tc.wantProjectName)
			}
			if spec.Repository != tc.wantRepository {
				t.Errorf("Repository = %q, want %q", spec.Repository, tc.wantRepository)
			}
			if spec.SessionID != tc.item.SessionID {
				t.Errorf("SessionID = %q, want %q", spec.SessionID, tc.item.SessionID)
			}
		})
	}
}

// TestResolveProjectFromAllowlist exercises the matcher's four match
// modes (slug, URL, URL-suffix-of-id, URL-suffix-of-repo) directly so
// future regressions in the lookup logic are caught with a small,
// readable failure rather than via the larger pollItemToSession*
// integration tests.
func TestResolveProjectFromAllowlist(t *testing.T) {
	projects := []ProjectConfig{
		{ID: "smoke-alpha", Repository: "https://github.com/RenseiAI/rensei-smokes-alpha"},
		{ID: "smoke-beta", Repository: "git@github.com:RenseiAI/rensei-smokes-beta.git"},
	}

	cases := []struct {
		name   string
		value  string
		wantID string
	}{
		{"match by slug", "smoke-alpha", "smoke-alpha"},
		{"match by URL", "https://github.com/RenseiAI/rensei-smokes-alpha", "smoke-alpha"},
		{"second entry by slug", "smoke-beta", "smoke-beta"},
		{"empty value", "", ""},
		{"unknown slug", "smoke-zeta", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, ok := resolveProjectFromAllowlist(tc.value, projects)
			if tc.wantID == "" {
				if ok {
					t.Errorf("expected no match; got %+v", p)
				}
				return
			}
			if !ok {
				t.Fatalf("expected match for %q", tc.value)
			}
			if p.ID != tc.wantID {
				t.Errorf("matched id = %q, want %q", p.ID, tc.wantID)
			}
		})
	}
}

// TestPollItemToSessionDetail_URLMatchSilencesProjectNameMiss covers
// the case the orchestrator's enriched dispatch produces in
// production: item.Repository carries the canonical clone URL (which
// matches an allowlist entry), but item.ProjectName carries the
// human-display name ("Yuisei") rather than the slug ("yuisei").
// The pre-fix implementation warned because it tried projectName
// first, missed (case mismatch), and emitted "no allowlist match"
// even though the URL match was about to succeed. Resolution-by-URL
// must silence the warn.
func TestPollItemToSessionDetail_URLMatchSilencesProjectNameMiss(t *testing.T) {
	buf, restore := withCapturedSlog(t)
	defer restore()

	projects := []ProjectConfig{{
		ID:         "yuisei",
		Repository: "https://github.com/supaku/supaku.git",
	}}
	item := PollWorkItem{
		SessionID:   "sess-display-name",
		ProjectName: "Yuisei", // display name — does NOT match slug "yuisei"
		Repository:  "https://github.com/supaku/supaku.git",
	}

	detail := PollItemToSessionDetail(item, projects, "https://platform.example", "tok", "wkr-1")

	if detail.Repository != "https://github.com/supaku/supaku.git" {
		t.Errorf("Repository = %q, want canonical URL", detail.Repository)
	}
	// projectName resolves to the canonical id from the allowlist.
	if detail.ProjectName != "yuisei" {
		t.Errorf("ProjectName = %q, want canonical id 'yuisei'", detail.ProjectName)
	}
	if logs := buf.String(); strings.Contains(logs, "no allowlist match") {
		t.Errorf("URL-match path must NOT emit 'no allowlist match' warn; got logs:\n%s", logs)
	}
}

// TestPollItemToSessionDetail_DisallowedToolsForwarded verifies that
// DisallowedTools stamped by the platform's credential-injection layer
// survives the PollWorkItem → SessionDetail forwarding step.
// Mirrors the v0.9.3 SystemPromptOverride precedent.
func TestPollItemToSessionDetail_DisallowedToolsForwarded(t *testing.T) {
	cases := []struct {
		name            string
		disallowedTools []string
		wantLen         int
	}{
		{"nil — omitted", nil, 0},
		{"empty slice", []string{}, 0},
		{"single pattern", []string{"WebSearch"}, 1},
		{"multiple patterns", []string{"WebSearch", "WebFetch", "Bash(curl:*)"}, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := PollWorkItem{
				SessionID:       "sess-dt",
				DisallowedTools: tc.disallowedTools,
			}
			detail := PollItemToSessionDetail(item, nil, "", "", "")
			if got := len(detail.DisallowedTools); got != tc.wantLen {
				t.Errorf("DisallowedTools len = %d, want %d; got %v", got, tc.wantLen, detail.DisallowedTools)
			}
			for i, pattern := range tc.disallowedTools {
				if i < len(detail.DisallowedTools) && detail.DisallowedTools[i] != pattern {
					t.Errorf("DisallowedTools[%d] = %q, want %q", i, detail.DisallowedTools[i], pattern)
				}
			}
		})
	}
}

// TestPollResponse_DecodesMemoryBlock proves the Wave 3 dispatch-time
// agent-memory field survives the strict JSON decode of the poll wire
// shape — the silent-drop regression guard (a field on only one
// struct is dropped by Go's decoder). Mirrors TestPollResponse_DecodesLiveWireShape.
func TestPollResponse_DecodesMemoryBlock(t *testing.T) {
	body := []byte(`{
		"work": [{
			"sessionId": "mem-sess-1",
			"workType": "development",
			"memoryBlock": "prefer the existing retry helper in afclient/retry.go"
		}]
	}`)

	var resp PollResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode wire shape: %v", err)
	}
	if len(resp.Work) != 1 {
		t.Fatalf("Work len = %d, want 1", len(resp.Work))
	}
	if got := resp.Work[0].MemoryBlock; got != "prefer the existing retry helper in afclient/retry.go" {
		t.Errorf("MemoryBlock = %q; want the platform-supplied block", got)
	}
}

// TestPollItemToSessionDetail_MemoryBlockForwarded verifies the Wave 3
// dispatch-time agent-memory context survives the PollWorkItem →
// SessionDetail forwarding step. Mirrors the DisallowedTools / v0.9.3
// SystemPromptOverride precedent.
func TestPollItemToSessionDetail_MemoryBlockForwarded(t *testing.T) {
	cases := []struct {
		name        string
		memoryBlock string
	}{
		{"empty — omitted", ""},
		{"non-empty block", "recall: this repo uses gofumpt; never reformat with gofmt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := PollWorkItem{
				SessionID:   "sess-mem",
				MemoryBlock: tc.memoryBlock,
			}
			detail := PollItemToSessionDetail(item, nil, "", "", "")
			if detail.MemoryBlock != tc.memoryBlock {
				t.Errorf("MemoryBlock = %q, want %q", detail.MemoryBlock, tc.memoryBlock)
			}
		})
	}
}

// TestPollResponse_DecodesInitialPrompt proves the optional interactive seed
// survives strict poll-wire decoding without normalization. Explicit empty and
// absent both decode to the zero value; non-empty Unicode/multiline content is
// preserved byte-for-byte.
func TestPollResponse_DecodesInitialPrompt(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "absent", body: `{"work":[{"sessionId":"seed-a"}]}`, want: ""},
		{name: "explicit empty", body: `{"work":[{"sessionId":"seed-e","initialPrompt":""}]}`, want: ""},
		{name: "unicode multiline", body: `{"work":[{"sessionId":"seed-u","initialPrompt":"こんにちは世界 🌱\nsecond line"}]}`, want: "こんにちは世界 🌱\nsecond line"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resp PollResponse
			if err := json.Unmarshal([]byte(tt.body), &resp); err != nil {
				t.Fatalf("decode initialPrompt wire shape: %v", err)
			}
			if len(resp.Work) != 1 {
				t.Fatalf("Work len = %d, want 1", len(resp.Work))
			}
			if got := resp.Work[0].InitialPrompt; got != tt.want {
				t.Errorf("InitialPrompt = %q, want %q", got, tt.want)
			}
		})
	}

	absentBody, err := json.Marshal(PollWorkItem{SessionID: "seed-absent"})
	if err != nil {
		t.Fatalf("marshal empty PollWorkItem: %v", err)
	}
	if bytes.Contains(absentBody, []byte(`"initialPrompt"`)) {
		t.Fatalf("empty InitialPrompt must stay omitted, got %s", absentBody)
	}
}

// TestPollItemToSessionDetail_InitialPromptForwarded verifies the first opaque
// forwarding hop preserves the exact value and does not trim whitespace.
func TestPollItemToSessionDetail_InitialPromptForwarded(t *testing.T) {
	for _, initialPrompt := range []string{"", "  ", "line one\nline two\n雪"} {
		t.Run(fmt.Sprintf("bytes-%d", len(initialPrompt)), func(t *testing.T) {
			item := PollWorkItem{SessionID: "seed-fwd", InitialPrompt: initialPrompt}
			detail := PollItemToSessionDetail(item, nil, "", "", "")
			if detail.InitialPrompt != initialPrompt {
				t.Errorf("InitialPrompt = %q, want %q", detail.InitialPrompt, initialPrompt)
			}
		})
	}
}

// TestPollResponse_DecodesRecordingEnabled proves the host-side recording
// policy decision survives strict poll-wire decoding: nil/absent stays a nil
// pointer (mixed-version-safe default), and explicit true/false decode to the
// exact value with no normalization. Mirrors the mergeQueueLanding *bool
// precedent.
func TestPollResponse_DecodesRecordingEnabled(t *testing.T) {
	tests := []struct {
		name string
		body string
		want *bool // nil ⇒ absent
	}{
		{
			name: "true",
			body: `{"work":[{"sessionId":"rec-t","recordingEnabled":true}]}`,
			want: boolPtr(true),
		},
		{
			name: "false",
			body: `{"work":[{"sessionId":"rec-f","recordingEnabled":false}]}`,
			want: boolPtr(false),
		},
		{
			name: "absent",
			body: `{"work":[{"sessionId":"rec-a"}]}`,
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resp PollResponse
			if err := json.Unmarshal([]byte(tt.body), &resp); err != nil {
				t.Fatalf("decode recordingEnabled wire shape: %v", err)
			}
			if len(resp.Work) != 1 {
				t.Fatalf("Work len = %d, want 1", len(resp.Work))
			}
			got := resp.Work[0].RecordingEnabled
			switch {
			case tt.want == nil:
				if got != nil {
					t.Errorf("RecordingEnabled = %v, want nil (absent must stay nil)", *got)
				}
			case got == nil:
				t.Errorf("RecordingEnabled = nil, want %v", *tt.want)
			case *got != *tt.want:
				t.Errorf("RecordingEnabled = %v, want %v", *got, *tt.want)
			}
		})
	}

	absentBody, err := json.Marshal(PollWorkItem{SessionID: "rec-absent"})
	if err != nil {
		t.Fatalf("marshal empty PollWorkItem: %v", err)
	}
	if bytes.Contains(absentBody, []byte(`"recordingEnabled"`)) {
		t.Fatalf("nil RecordingEnabled must stay omitted, got %s", absentBody)
	}
}

// TestPollItemToSessionDetail_RecordingEnabledForwarded verifies the
// PollWorkItem → SessionDetail forwarding hop preserves the exact pointer
// value (nil/true/false) without reinterpretation — the daemon does not
// decide policy, it only forwards the platform's decision opaquely.
func TestPollItemToSessionDetail_RecordingEnabledForwarded(t *testing.T) {
	cases := []struct {
		name             string
		recordingEnabled *bool
	}{
		{"nil — no platform decision", nil},
		{"explicit true", boolPtr(true)},
		{"explicit false", boolPtr(false)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := PollWorkItem{SessionID: "sess-rec", RecordingEnabled: tc.recordingEnabled}
			detail := PollItemToSessionDetail(item, nil, "", "", "")
			switch {
			case tc.recordingEnabled == nil:
				if detail.RecordingEnabled != nil {
					t.Errorf("RecordingEnabled = %v, want nil", *detail.RecordingEnabled)
				}
			case detail.RecordingEnabled == nil:
				t.Errorf("RecordingEnabled = nil, want %v", *tc.recordingEnabled)
			case *detail.RecordingEnabled != *tc.recordingEnabled:
				t.Errorf("RecordingEnabled = %v, want %v", *detail.RecordingEnabled, *tc.recordingEnabled)
			}
		})
	}
}

func TestPollItemToSessionDetailForwardsExecutionEvidenceOpaquely(t *testing.T) {
	t.Parallel()
	admission := json.RawMessage(`{"contractVersion":"future-version","opaque":{"admission":true}}`)
	claim := json.RawMessage(`{"contractVersion":"future-version","opaque":{"claim":true}}`)
	effective := json.RawMessage(`{"contractVersion":"future-version","opaque":{"cell":true}}`)
	detail := PollItemToSessionDetail(PollWorkItem{
		SessionID: "receipted", AdmissionReceipt: admission, ClaimReceipt: claim, EffectiveCell: effective,
	}, nil, "", "", "")
	if !bytes.Equal(detail.AdmissionReceipt, admission) || !bytes.Equal(detail.ClaimReceipt, claim) || !bytes.Equal(detail.EffectiveCell, effective) {
		t.Fatalf("execution evidence was not forwarded byte-identically: %+v", detail)
	}
	detail.AdmissionReceipt[0] = '['
	detail.ClaimReceipt[0] = '['
	detail.EffectiveCell[0] = '['
	if admission[0] != '{' || claim[0] != '{' || effective[0] != '{' {
		t.Fatal("SessionDetail aliases PollWorkItem execution evidence bytes")
	}
}

// TestPollItemToSessionSpec_DoesNotWarn confirms that the spec
// builder runs silently — the warn surfaces from the SessionDetail
// builder so the same poll item can't produce two identical warns
// per dispatch.
func TestPollItemToSessionSpec_DoesNotWarn(t *testing.T) {
	buf, restore := withCapturedSlog(t)
	defer restore()

	projects := []ProjectConfig{{ID: "alpha", Repository: "https://github.com/x/alpha"}}
	item := PollWorkItem{SessionID: "s", ProjectName: "unmatched"} // misses

	_ = PollItemToSessionSpec(item, projects)

	if logs := buf.String(); strings.Contains(logs, "no allowlist match") {
		t.Errorf("PollItemToSessionSpec must not warn (warn fires from PollItemToSessionDetail); got:\n%s", logs)
	}
}

func TestPollItemToSessionSpecCarriesOrganizationLifecycleIdentity(t *testing.T) {
	t.Parallel()

	item := PollWorkItem{
		SessionID:      "session-org",
		OrganizationID: "org-satellite",
		ProjectID:      "project-satellite",
		Repository:     "https://example.invalid/org/repo",
	}
	spec := PollItemToSessionSpec(item, nil)
	if spec.OrganizationID != item.OrganizationID {
		t.Fatalf("SessionSpec.OrganizationID = %q, want %q", spec.OrganizationID, item.OrganizationID)
	}
}

// TestCallNackEndpoint_PostsExpectedShape pins the daemon's NACK
// wire contract against the orchestrator's nack route validation:
// POST /api/sessions/<id>/nack with `{ workerId, reason, work }`
// where work carries sessionId/issueId/issueIdentifier/priority/
// queuedAt. Catches a future regression that drops the NACK or
// reshapes the body.
func TestCallNackEndpoint_PostsExpectedShape(t *testing.T) {
	var (
		seenURL    string
		seenAuth   string
		seenMethod string
		seenBody   map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenURL = r.URL.Path
		seenAuth = r.Header.Get("Authorization")
		seenMethod = r.Method
		_ = json.NewDecoder(r.Body).Decode(&seenBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"nacked":true,"sessionId":"s1","requeued":true}`))
	}))
	defer srv.Close()

	item := &PollWorkItem{
		SessionID:       "s1",
		IssueID:         "iss-1",
		IssueIdentifier: "OPS-1",
		Priority:        3,
		QueuedAt:        1700000000000,
	}
	err := callNackEndpoint(
		context.Background(),
		nil, // default client
		srv.URL,
		"s1",
		"wkr-1",
		"jwt-token",
		"accept work failed: allowlist mismatch",
		nil,
		nil,
		nil,
		nil,
		item,
	)
	if err != nil {
		t.Fatalf("nack: %v", err)
	}
	if seenMethod != http.MethodPost {
		t.Errorf("method = %s, want POST", seenMethod)
	}
	if seenURL != "/api/sessions/s1/nack" {
		t.Errorf("URL path = %q, want /api/sessions/s1/nack", seenURL)
	}
	if seenAuth != "Bearer jwt-token" {
		t.Errorf("Authorization = %q, want Bearer jwt-token", seenAuth)
	}
	// Validate body shape against the orchestrator's NackRequestBody contract.
	if seenBody["workerId"] != "wkr-1" {
		t.Errorf("workerId = %v, want wkr-1", seenBody["workerId"])
	}
	if seenBody["reason"] == "" {
		t.Errorf("reason missing from body")
	}
	work, ok := seenBody["work"].(map[string]any)
	if !ok {
		t.Fatalf("work field missing or wrong type: %v", seenBody["work"])
	}
	for _, want := range []string{"sessionId", "issueId", "issueIdentifier", "priority", "queuedAt"} {
		if _, ok := work[want]; !ok {
			t.Errorf("work missing required field %q (orchestrator validation will reject)", want)
		}
	}
	if work["sessionId"] != "s1" {
		t.Errorf("work.sessionId = %v, want s1", work["sessionId"])
	}
}

// TestCallNackEndpoint_PropagatesServerError confirms a non-2xx
// response surfaces as an error so the daemon can log the NACK
// failure (without aborting the local rejection that already
// happened).
func TestCallNackEndpoint_PropagatesServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"workerId mismatch"}`))
	}))
	defer srv.Close()

	err := callNackEndpoint(
		context.Background(),
		nil,
		srv.URL,
		"s1",
		"wkr-1",
		"jwt",
		"reason",
		nil,
		nil,
		nil,
		nil,
		&PollWorkItem{SessionID: "s1", IssueID: "i", IssueIdentifier: "OPS-1", Priority: 1, QueuedAt: 1},
	)
	if err == nil {
		t.Fatalf("expected error on HTTP 400")
	}
	if !strings.Contains(err.Error(), "HTTP 400") {
		t.Errorf("error should mention HTTP 400; got: %v", err)
	}
}

// TestCallNackEndpoint_RejectsMissingArgs guards against caller
// mistakes that would silently no-op (and leave a session in stale
// claimed state) instead of surfacing the bug.
func TestCallNackEndpoint_RejectsMissingArgs(t *testing.T) {
	cases := []struct {
		name       string
		sessionID  string
		workerID   string
		work       *PollWorkItem
		wantSubstr string
	}{
		{name: "missing-session", sessionID: "", workerID: "w", work: &PollWorkItem{}, wantSubstr: "session id"},
		{name: "missing-worker", sessionID: "s", workerID: "", work: &PollWorkItem{}, wantSubstr: "worker id"},
		{name: "missing-work", sessionID: "s", workerID: "w", work: nil, wantSubstr: "work item"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := callNackEndpoint(
				context.Background(), nil, "http://x", tc.sessionID, tc.workerID, "j", "r", nil, nil, nil, nil, tc.work,
			)
			if err == nil {
				t.Fatalf("expected error")
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("error %q should mention %q", err.Error(), tc.wantSubstr)
			}
		})
	}
}

func TestNackRejectedWork_ForwardsCallerIdentityOriginalWorkAndTypedReason(t *testing.T) {
	typed := &runner.HarnessAdmissionError{
		Code:    executioncell.DenialFallbackNotAllowed,
		Harness: "codex",
		Detail:  "the receipt forbids fallback",
	}
	tests := []struct {
		name       string
		acceptErr  error
		wantReason map[string]any
	}{
		{
			name:      "wrapped typed denial",
			acceptErr: fmt.Errorf("pre-spawn hook: %w", typed),
			wantReason: map[string]any{
				"contractVersion": receiptPreflightNackReasonContractVersion,
				"code":            string(executioncell.DenialFallbackNotAllowed),
			},
		},
		{
			name:      "identical generic prose",
			acceptErr: errors.New(fmt.Errorf("pre-spawn hook: %w", typed).Error()),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			item := &PollWorkItem{
				SessionID:       "session-1",
				ProjectID:       "project-1",
				RepositoryID:    "repository-1",
				Repository:      "example.invalid/org/repo",
				IssueID:         "issue-1",
				IssueIdentifier: "ISSUE-1",
				Priority:        3,
				QueuedAt:        1700000000000,
				WorkType:        "agent",
			}
			wantWork, err := json.Marshal(item)
			if err != nil {
				t.Fatalf("marshal expected work: %v", err)
			}

			var calls atomic.Int32
			var body struct {
				WorkerID               string          `json:"workerId"`
				Reason                 string          `json:"reason"`
				ReceiptPreflightReason map[string]any  `json:"receiptPreflightReason"`
				Work                   json.RawMessage `json:"work"`
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodPost {
					t.Errorf("method = %q, want POST", r.Method)
				}
				if r.URL.Path != "/api/sessions/session-1/nack" {
					t.Errorf("path = %q, want /api/sessions/session-1/nack", r.URL.Path)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer caller-runtime-jwt" {
					t.Errorf("Authorization = %q, want caller runtime JWT", got)
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatalf("decode NACK body: %v", err)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(srv.Close)

			if err := NackRejectedWork(
				context.Background(), srv.Client(), srv.URL, "caller-worker", "caller-runtime-jwt", item, tt.acceptErr,
			); err != nil {
				t.Fatalf("NackRejectedWork: %v", err)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("NACK requests = %d, want exactly 1", got)
			}
			if body.WorkerID != "caller-worker" {
				t.Fatalf("workerId = %q, want caller-worker", body.WorkerID)
			}
			if body.Reason != "accept work failed: "+tt.acceptErr.Error() {
				t.Fatalf("reason = %q, want compatibility prose", body.Reason)
			}
			if !bytes.Equal(body.Work, wantWork) {
				t.Fatalf("work = %s, want exact original fields %s", body.Work, wantWork)
			}
			if tt.wantReason == nil {
				if body.ReceiptPreflightReason != nil {
					t.Fatalf("receiptPreflightReason = %#v, want omitted", body.ReceiptPreflightReason)
				}
			} else if !mapsEqual(body.ReceiptPreflightReason, tt.wantReason) {
				t.Fatalf("receiptPreflightReason = %#v, want %#v", body.ReceiptPreflightReason, tt.wantReason)
			}
		})
	}
}

func TestNackRejectedWork_RejectsNilItem(t *testing.T) {
	err := NackRejectedWork(context.Background(), nil, "http://example.invalid", "worker", "jwt", nil, errors.New("rejected"))
	if err == nil || !strings.Contains(err.Error(), "original work item") {
		t.Fatalf("NackRejectedWork nil item error = %v, want original work item error", err)
	}
}

// TestCallNackEndpoint_ReceiptPreflightReasonWire pins the additive typed NACK
// reason contract. It is deliberately derived from the wrapped typed admission
// error rather than matching its prose: an identical generic message must not
// gain authority on the wire.
func TestCallNackEndpoint_ReceiptPreflightReasonWire(t *testing.T) {
	typed := &runner.HarnessAdmissionError{
		Code:    executioncell.DenialFallbackNotAllowed,
		Harness: "codex",
		Detail:  "the receipt forbids fallback",
	}
	typedProse := typed.Error()
	cases := []struct {
		name       string
		err        error
		wantReason map[string]any
	}{
		{
			name: "typed fallback_not_allowed has exact closed reason",
			err:  fmt.Errorf("accept work: %w", typed),
			wantReason: map[string]any{
				"contractVersion": receiptPreflightNackReasonContractVersion,
				"code":            string(executioncell.DenialFallbackNotAllowed),
			},
		},
		{
			name: "identical generic prose is omitted",
			err:  errors.New(typedProse),
		},
		{
			name: "unrelated typed unknown_endpoint is omitted",
			err:  &runner.HarnessAdmissionError{Code: executioncell.DenialUnknownEndpoint, Detail: "same fallback prose is irrelevant"},
		},
		{
			name: "unrelated typed unknown_harness is omitted",
			err:  &runner.HarnessAdmissionError{Code: executioncell.DenialUnknownHarness, Detail: "same fallback prose is irrelevant"},
		},
		{
			name: "unrelated typed unsupported_session_mode is omitted",
			err:  &runner.HarnessAdmissionError{Code: executioncell.DenialUnsupportedSessionMode, Detail: "same fallback prose is irrelevant"},
		},
		// #485 makes these two typed mismatches more observable at the
		// preflight/spawn authority boundary. They remain diagnostic errors, not
		// receipt admission denials, so the closed NACK reason must stay absent:
		// advertising fallback_not_allowed for either would give an orchestrator
		// authority to branch on a cause the admission receipt never supplied.
		{
			name: "repository sandbox authority drift from #485 is omitted",
			err:  &agent.AuthorityDriftError{Fields: []string{"sandboxLevel"}},
		},
		{
			name: "tool lifecycle drift from #485 is omitted",
			err:  &agent.ToolLifecycleDriftError{Fields: []string{"decision"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatalf("decode NACK body: %v", err)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(srv.Close)

			err := callNackEndpoint(
				context.Background(), nil, srv.URL, "s1", "wkr-1", "jwt-token",
				"accept work failed: "+tc.err.Error(), receiptPreflightNackReasonForError(tc.err),
				nil,
				nil,
				nil,
				&PollWorkItem{SessionID: "s1", IssueID: "iss-1", IssueIdentifier: "OPS-1", Priority: 1, QueuedAt: 1},
			)
			if err != nil {
				t.Fatalf("callNackEndpoint: %v", err)
			}
			if got, ok := body["receiptPreflightReason"]; tc.wantReason == nil {
				if ok {
					t.Fatalf("receiptPreflightReason = %#v, want omitted", got)
				}
			} else if !mapsEqual(got, tc.wantReason) {
				t.Fatalf("receiptPreflightReason = %#v, want %#v", got, tc.wantReason)
			}
		})
	}
}

// TestCallNackEndpoint_SubscriptionWindowExhaustedWire pins the additive typed
// quota-exhaustion NACK contract: the typed refusal serializes one closed
// member, while identical generic prose or a provider 429 projects nothing.
func TestCallNackEndpoint_SubscriptionWindowExhaustedWire(t *testing.T) {
	const resetAt = "2031-02-03T04:05:06Z"
	typed := &subscriptionWindowExhaustedError{resetAt: resetAt, usable: true}
	cases := []struct {
		name       string
		err        error
		wantMember map[string]any
	}{
		{
			name: "typed refusal has exact closed member", err: fmt.Errorf("accept work: %w", typed),
			wantMember: map[string]any{
				"contractVersion": subscriptionWindowExhaustedContractVersion,
				"code":            subscriptionWindowExhaustedCode, "resetAt": resetAt,
			},
		},
		{name: "identical prose is omitted", err: errors.New(typed.Error())},
		{name: "provider 429 is omitted", err: errors.New("provider request failed: status 429")},
	}

	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode NACK body: %v", err)
		}
		bodies = append(bodies, body)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	item := &PollWorkItem{
		SessionID: "s1", IssueID: "iss-1", IssueIdentifier: "OPS-1", Priority: 1, QueuedAt: 1,
		claimAttempt: &workClaimAttemptProof{
			ContractVersion: workClaimAttemptContractVersion,
			SessionID:       "s1", AttemptToken: claimAttemptTokenOne,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := callNackEndpoint(context.Background(), nil, srv.URL, "s1", "wkr-1", "jwt-token",
				"accept work failed: "+tc.err.Error(), nil,
				subscriptionWindowExhaustedReportForError(tc.err), nil, nil, item); err != nil {
				t.Fatalf("callNackEndpoint: %v", err)
			}
			if got, ok := bodies[len(bodies)-1]["subscriptionWindowExhausted"]; tc.wantMember == nil {
				if ok {
					t.Fatalf("subscriptionWindowExhausted = %#v, want omitted", got)
				}
			} else if !mapsEqual(got, tc.wantMember) {
				t.Fatalf("subscriptionWindowExhausted = %#v, want %#v", got, tc.wantMember)
			}
		})
	}
}

// TestCallNackEndpoint_ReceiptPreflightReasonLegacyWireCompatibility proves
// that a generic rejection keeps the legacy byte shape, so an older consumer
// receives exactly workerId/reason/work and no additive typed member.
func TestCallNackEndpoint_ReceiptPreflightReasonLegacyWireCompatibility(t *testing.T) {
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		raw, err = io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read NACK body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	err := callNackEndpoint(
		context.Background(), nil, srv.URL, "s1", "wkr-1", "jwt-token",
		"accept work failed: fallback_not_allowed", receiptPreflightNackReasonForError(errors.New("accept work failed: fallback_not_allowed")),
		nil,
		nil,
		nil,
		&PollWorkItem{SessionID: "s1", IssueID: "iss-1", IssueIdentifier: "OPS-1", Priority: 1, QueuedAt: 1},
	)
	if err != nil {
		t.Fatalf("callNackEndpoint: %v", err)
	}
	var legacy struct {
		WorkerID string        `json:"workerId"`
		Reason   string        `json:"reason"`
		Work     *PollWorkItem `json:"work"`
	}
	if err := json.Unmarshal(raw, &legacy); err != nil {
		t.Fatalf("old consumer decode: %v", err)
	}
	if legacy.WorkerID != "wkr-1" || legacy.Reason != "accept work failed: fallback_not_allowed" || legacy.Work == nil || legacy.Work.SessionID != "s1" {
		t.Fatalf("old consumer body = %+v, want preserved legacy values", legacy)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("decode object: %v", err)
	}
	if len(object) != 3 || object["receiptPreflightReason"] != nil {
		t.Fatalf("generic NACK JSON = %s, want legacy three-field body", raw)
	}
}

// TestDaemonHandlePollWorkItem_ThreadsTypedReceiptPreflightReason proves the
// daemon preserves the typed cause across AcceptWorkWithDetail's wrapping and
// carries it to the actual NACK sender. The legacy reason remains prose.
func TestDaemonHandlePollWorkItem_ThreadsTypedReceiptPreflightReason(t *testing.T) {
	denial := &runner.HarnessAdmissionError{
		Code:    executioncell.DenialFallbackNotAllowed,
		Harness: "codex",
		Detail:  "the receipt forbids fallback",
	}
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode NACK body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	d := newRunningTestDaemon(t, Options{}, []ProjectConfig{{ID: "project", Repository: "github.com/acme/repo"}},
		func(SessionSpec, []string) ([]string, error) { return nil, fmt.Errorf("spawn denied: %w", denial) })
	d.mu.Lock()
	d.jwt = "jwt-token"
	d.mu.Unlock()

	err := d.handlePollWorkItem(PollWorkItem{
		SessionID: "s1", ProjectID: "project", Repository: "github.com/acme/repo",
		IssueID: "iss-1", IssueIdentifier: "OPS-1", Priority: 1, QueuedAt: 1,
	}, srv.URL)
	var gotDenial *runner.HarnessAdmissionError
	if !errors.As(err, &gotDenial) || gotDenial.Code != executioncell.DenialFallbackNotAllowed {
		t.Fatalf("handlePollWorkItem error = %v, want wrapped fallback_not_allowed HarnessAdmissionError", err)
	}
	if got := body["receiptPreflightReason"]; !mapsEqual(got, map[string]any{
		"contractVersion": receiptPreflightNackReasonContractVersion,
		"code":            string(executioncell.DenialFallbackNotAllowed),
	}) {
		t.Fatalf("receiptPreflightReason = %#v, want exact closed reason", got)
	}
	if body["reason"] != "accept work failed: pre-spawn hook: spawn denied: "+denial.Error() {
		t.Fatalf("reason = %#v, want compatibility prose", body["reason"])
	}
}

type failingExecutionPreflightStore struct {
	calls atomic.Int32
	err   error
}

func (s *failingExecutionPreflightStore) Persist(string, json.RawMessage) error {
	s.calls.Add(1)
	return s.err
}

// TestDaemonHandlePollWorkItem_PreservesTypedDenialWhenDeniedReceiptPersistenceFails
// proves that the denied host receipt's durable-write failure does not erase the
// canonical admission denial. The outer poll path must still project its closed
// typed reason onto the actual NACK body; matching the denial's prose would not
// be authority-safe.
func TestDaemonHandlePollWorkItem_PreservesTypedDenialWhenDeniedReceiptPersistenceFails(t *testing.T) {
	denial := &runner.HarnessAdmissionError{
		Code:    executioncell.DenialFallbackNotAllowed,
		Harness: "codex",
		Detail:  "the receipt forbids fallback",
	}
	persistErr := errors.New("persist denied execution adaptation receipt")
	store := &failingExecutionPreflightStore{err: persistErr}
	cell := daemonExecutionCell()
	provider := &countingExecutionPreflight{
		receipt: rawJSON(t, executioncell.HostAdaptationReceipt{
			ContractVersion: executioncell.HostAdaptationContractVersion,
			RequestID:       "s1",
			WorkerID:        "wkr-test",
			PlacementID:     cell.Placement.ID,
			Decision:        "denied",
			Denial:          "fallback is not allowed",
		}),
		err: denial,
	}

	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode NACK body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	d := newRunningTestDaemon(t, Options{
		ProviderRegistry:        provider,
		ExecutionPreflightStore: store,
	}, []ProjectConfig{{ID: "project", Repository: "github.com/acme/repo"}}, nil)
	d.mu.Lock()
	d.jwt = "jwt-token"
	d.mu.Unlock()

	err := d.handlePollWorkItem(PollWorkItem{
		SessionID: "s1", ProjectID: "project", Repository: "github.com/acme/repo",
		IssueID: "iss-1", IssueIdentifier: "OPS-1", Priority: 1, QueuedAt: 1,
		AdmissionReceipt: json.RawMessage(`{"valid":"admission"}`),
		EffectiveCell:    rawJSON(t, cell),
		ExecutionRuntimeBinding: rawJSON(t, executioncell.RuntimeBinding{
			ContractVersion: executioncell.RuntimeBindingContractVersion,
			RequestID:       "s1",
			WorkerID:        "wkr-test",
			PlacementID:     cell.Placement.ID,
		}),
	}, srv.URL)

	var gotDenial *runner.HarnessAdmissionError
	if !errors.As(err, &gotDenial) || gotDenial.Code != executioncell.DenialFallbackNotAllowed {
		t.Fatalf("handlePollWorkItem error = %v, want fallback_not_allowed HarnessAdmissionError", err)
	}
	if !errors.Is(err, persistErr) {
		t.Fatalf("handlePollWorkItem error = %v, want observable persistence error", err)
	}
	if store.calls.Load() != 1 || provider.calls.Load() != 1 {
		t.Fatalf("persist calls = %d, preflight calls = %d, want one each", store.calls.Load(), provider.calls.Load())
	}
	if got := body["receiptPreflightReason"]; !mapsEqual(got, map[string]any{
		"contractVersion": receiptPreflightNackReasonContractVersion,
		"code":            string(executioncell.DenialFallbackNotAllowed),
	}) {
		t.Fatalf("receiptPreflightReason = %#v, want exact closed reason", got)
	}

	truthful := false
	for _, capability := range effectiveRegistrationCapabilities(nil) {
		if capability == receiptPreflightNackReasonCapability {
			truthful = true
			break
		}
	}
	if !truthful {
		t.Fatalf("registration capabilities = %v, missing implemented NACK producer %q", effectiveRegistrationCapabilities(nil), receiptPreflightNackReasonCapability)
	}
}

func deniedToolDeliveryFixture(
	t *testing.T,
	sessionID, workerID string,
) (PollWorkItem, json.RawMessage, *agent.ToolAdaptationError) {
	t.Helper()
	cell := daemonExecutionCell()
	item := PollWorkItem{
		SessionID: sessionID, ProjectID: "project", Repository: "github.com/acme/repo",
		IssueID: "iss-1", IssueIdentifier: "OPS-1", Priority: 1, QueuedAt: 1,
	}
	baseRaw := rawJSON(t, item)
	operationalPayload, err := executioncell.ProjectOperationalPayload(baseRaw)
	if err != nil {
		t.Fatal(err)
	}
	operationalDigest, err := executioncell.DigestOperationalPayload(operationalPayload)
	if err != nil {
		t.Fatal(err)
	}
	admission := executioncell.AdmissionReceipt{
		ContractVersion:          executioncell.ContractVersion,
		ReceiptID:                "admission-permanent-denial",
		RequestID:                sessionID,
		Decision:                 executioncell.AdmissionAdmitted,
		IntentDigest:             strings.Repeat("a", 64),
		OperationalPayloadDigest: operationalDigest,
		Cell:                     &cell,
		ResolverDecisions:        []executioncell.ResolverDecision{},
		RecordedAt:               "2026-09-16T12:00:00Z",
	}
	binding := executioncell.RuntimeBinding{
		ContractVersion: executioncell.RuntimeBindingContractVersion,
		RequestID:       sessionID, WorkerID: workerID, PlacementID: cell.Placement.ID,
	}
	item.AdmissionReceipt = rawJSON(t, admission)
	item.EffectiveCell = rawJSON(t, cell)
	item.ExecutionRuntimeBinding = rawJSON(t, binding)

	promptReceipt := agent.PromptDeliveryReceipt{
		ContractVersion: agent.PromptContractVersion,
		ProfileID:       "prompt-profile", Decision: "ready", Entries: []agent.PromptDeliveryEntry{},
	}
	toolReceipt := agent.ToolLifecycleReceipt{
		ContractVersion:          agent.ToolLifecycleContractVersion,
		AdmissionReceiptID:       admission.ReceiptID,
		OperationalPayloadDigest: operationalDigest,
		ProfileID:                "tool-profile", Decision: "denied",
		EvidenceTier: string(agent.EvidenceStructured), ProductionEligible: true,
		Entries: []agent.ToolLifecycleEntry{{
			ID: "mcp-servers", Channel: agent.ToolChannelMCPServer, Required: true,
			Outcome: agent.ToolOutcomeDenied, InputDigest: strings.Repeat("b", 64),
			DenialCode: agent.ToolDenialDeliveryUnsupported,
		}},
	}
	plan := agent.PreparedHarness{
		ContractVersion: agent.HarnessAdaptationContractVersion,
		Harness:         cell.Harness.ID, Mode: agent.PromptModeAutonomous,
		OperationalPayloadDigest: operationalDigest,
		AuthorityDigest:          strings.Repeat("c", 64), RuntimeMCPNames: []string{},
		Materializations: []agent.HarnessMaterialization{},
		PromptReceipt:    promptReceipt, ToolLifecycleReceipt: toolReceipt,
	}
	planRaw := rawJSON(t, plan)
	planDigest := sha256.Sum256(planRaw)
	hostReceipt := rawJSON(t, executioncell.HostAdaptationReceipt{
		ContractVersion: executioncell.HostAdaptationContractVersion,
		RequestID:       sessionID, WorkerID: workerID, PlacementID: cell.Placement.ID,
		Decision: "denied", Plan: planRaw, PlanDigest: hex.EncodeToString(planDigest[:]),
		PromptReceipt: rawJSON(t, promptReceipt), ToolLifecycleReceipt: rawJSON(t, toolReceipt),
		Denial: "PROFILE_SECRET_DO_NOT_LEAK cannot apply MCP_SECRET_DO_NOT_LEAK",
	})
	denial := &agent.ToolAdaptationError{
		Code: agent.ToolDenialDeliveryUnsupported, Channel: agent.ToolChannelMCPServer,
		Detail: "PROFILE_SECRET_DO_NOT_LEAK cannot apply MCP_SECRET_DO_NOT_LEAK",
	}
	return item, hostReceipt, denial
}

func TestDaemonPollPermanentDenial_ActualHTTPReportIsClosedAndAcknowledged(t *testing.T) {
	item, hostReceipt, denial := deniedToolDeliveryFixture(t, "session-permanent", "wkr-test")
	itemRaw := rawJSON(t, item)
	hostDigest := sha256.Sum256(hostReceipt)
	hostSHA := hex.EncodeToString(hostDigest[:])
	pollBody := fmt.Sprintf(
		`{"work":[%s],"claimAttempts":{"session-permanent":{"contractVersion":"work-claim-attempt/v1","sessionId":"session-permanent","attemptToken":%q}},"nackContracts":["pre-spawn-permanent-denial/v1"]}`,
		itemRaw, claimAttemptTokenOne,
	)

	var requestBody map[string]json.RawMessage
	var requestCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/poll"):
			_, _ = io.WriteString(w, pollBody)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/nack"):
			requestCount.Add(1)
			if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
				t.Fatalf("decode NACK body: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"contractVersion": "pre-spawn-permanent-denial/v1",
				"outcome":         "terminal", "sessionId": item.SessionID,
				"attemptToken": claimAttemptTokenOne, "hostReceiptSha256": hostSHA,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	provider := &countingExecutionPreflight{receipt: hostReceipt, err: denial}
	d := newRunningTestDaemon(t, Options{
		ProviderRegistry:        provider,
		ExecutionPreflightStore: NewFileExecutionPreflightStore(t.TempDir()),
	}, []ProjectConfig{{ID: "project", Repository: "github.com/acme/repo"}}, nil)
	d.mu.Lock()
	d.jwt = "runtime-token"
	d.mu.Unlock()

	slogBuffer, restoreSlog := withCapturedSlog(t)
	defer restoreSlog()
	var pollLogs strings.Builder
	poller := NewPollService(PollOptions{
		WorkerID: "wkr-test", RuntimeJWT: "runtime-token",
		OrchestratorURL: srv.URL, HTTPClient: srv.Client(),
		LogWarn: func(format string, args ...any) { _, _ = fmt.Fprintf(&pollLogs, format, args...) },
		OnWork:  func(got PollWorkItem) error { return d.handlePollWorkItem(got, srv.URL) },
	})
	poller.pollOnce(context.Background())

	if requestCount.Load() != 1 {
		t.Fatalf("NACK requests = %d, want 1", requestCount.Load())
	}
	var reason string
	if err := json.Unmarshal(requestBody["reason"], &reason); err != nil {
		t.Fatalf("decode reason: %v", err)
	}
	if reason != "Required pre-spawn tool delivery is unsupported." {
		t.Fatalf("reason = %q, want fixed value-free reason", reason)
	}
	var report map[string]any
	if err := json.Unmarshal(requestBody["preSpawnPermanentDenial"], &report); err != nil {
		t.Fatalf("decode permanent report: %v; body=%s", err, rawJSON(t, requestBody))
	}
	if report["contractVersion"] != "pre-spawn-permanent-denial/v1" ||
		report["code"] != "delivery_unsupported" || report["channel"] != "mcp_server" ||
		report["admissionReceiptId"] != "admission-permanent-denial" ||
		report["operationalPayloadDigest"] == "" ||
		report["runtimeBindingCanonicalSha256"] == "" ||
		report["hostReceiptSha256"] != hostSHA {
		t.Fatalf("permanent report = %#v", report)
	}
	if _, present := report["claimReceiptId"]; present {
		t.Fatalf("claimless report included claimReceiptId: %#v", report)
	}
	var proof map[string]any
	if err := json.Unmarshal(requestBody["claimAttempt"], &proof); err != nil || proof["attemptToken"] != claimAttemptTokenOne {
		t.Fatalf("claimAttempt = %#v err=%v", proof, err)
	}
	serialized := string(rawJSON(t, requestBody)) + pollLogs.String() + slogBuffer.String()
	for _, marker := range []string{"PROFILE_SECRET_DO_NOT_LEAK", "MCP_SECRET_DO_NOT_LEAK", "mcp-servers", "tool-profile"} {
		if strings.Contains(serialized, marker) {
			t.Fatalf("permanent report/logs leaked %q: %s", marker, serialized)
		}
	}
}

func TestDaemonPollPermanentDenial_BoundaryFailuresDoNotLeakCauseDetails(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		configure  func(*testing.T, PollWorkItem, json.RawMessage, *agent.ToolAdaptationError) (PollWorkItem, Options)
		wantReport bool
		marker     string
	}{
		{
			name:   "persistence",
			marker: "STORE_SECRET_DO_NOT_LEAK",
			configure: func(_ *testing.T, item PollWorkItem, receipt json.RawMessage, typed *agent.ToolAdaptationError) (PollWorkItem, Options) {
				return item, Options{
					ProviderRegistry: &countingExecutionPreflight{receipt: receipt, err: typed},
					ExecutionPreflightStore: &failingExecutionPreflightStore{
						err: errors.New("STORE_SECRET_DO_NOT_LEAK"),
					},
				}
			},
		},
		{
			name:       "registration",
			marker:     "REGISTRAR_SECRET_DO_NOT_LEAK",
			wantReport: true,
			configure: func(t *testing.T, item PollWorkItem, receipt json.RawMessage, typed *agent.ToolAdaptationError) (PollWorkItem, Options) {
				binding, err := executioncell.DecodeRuntimeBinding(item.ExecutionRuntimeBinding)
				if err != nil {
					t.Fatal(err)
				}
				binding.ContractVersion = executioncell.RuntimeBindingV2ContractVersion
				binding.PreflightRegistration = &executioncell.PreflightRegistrationRef{
					ContractVersion: executioncell.PreflightRegistrationContractVersion,
					Required:        true, ChallengeID: "challenge-poll-secret",
				}
				item.ExecutionRuntimeBinding = rawJSON(t, binding)
				mu := &sync.Mutex{}
				order := []string{}
				return item, Options{
					ProviderRegistry:        &countingExecutionPreflight{receipt: receipt, err: typed},
					ExecutionPreflightStore: NewFileExecutionPreflightStore(t.TempDir()),
					ExecutionPreflightRegistrar: &orderedRegistrar{
						mu: mu, order: &order,
						response: func(executioncell.PreflightRegistrationRequest) (executioncell.PreflightRegistrationResponse, error) {
							return executioncell.PreflightRegistrationResponse{}, errors.New("REGISTRAR_SECRET_DO_NOT_LEAK")
						},
					},
				}
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			item, hostReceipt, typed := deniedToolDeliveryFixture(t, "session-boundary-"+testCase.name, "wkr-test")
			item, options := testCase.configure(t, item, hostReceipt, typed)
			itemRaw := rawJSON(t, item)
			hostSum := sha256.Sum256(hostReceipt)
			hostSHA := hex.EncodeToString(hostSum[:])
			pollBody := fmt.Sprintf(
				`{"work":[%s],"claimAttempts":{%q:{"contractVersion":"work-claim-attempt/v1","sessionId":%q,"attemptToken":%q}},"nackContracts":["pre-spawn-permanent-denial/v1"]}`,
				itemRaw, item.SessionID, item.SessionID, claimAttemptTokenOne,
			)
			var requestBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					_, _ = io.WriteString(w, pollBody)
				case http.MethodPost:
					var err error
					requestBody, err = io.ReadAll(r.Body)
					if err != nil {
						t.Fatal(err)
					}
					if testCase.wantReport {
						_ = json.NewEncoder(w).Encode(map[string]any{
							"contractVersion": preSpawnPermanentDenialContractVersion,
							"outcome":         "terminal", "sessionId": item.SessionID,
							"attemptToken":      claimAttemptTokenOne,
							"hostReceiptSha256": hostSHA,
						})
						return
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			d := newRunningTestDaemon(t, options,
				[]ProjectConfig{{ID: "project", Repository: "github.com/acme/repo"}}, nil)
			d.mu.Lock()
			d.jwt = "runtime-token"
			d.mu.Unlock()
			slogBuffer, restoreSlog := withCapturedSlog(t)
			defer restoreSlog()
			var pollLogs strings.Builder
			poller := NewPollService(PollOptions{
				WorkerID: "wkr-test", RuntimeJWT: "runtime-token",
				OrchestratorURL: srv.URL, HTTPClient: srv.Client(),
				LogWarn: func(format string, args ...any) { _, _ = fmt.Fprintf(&pollLogs, format, args...) },
				OnWork:  func(got PollWorkItem) error { return d.handlePollWorkItem(got, srv.URL) },
			})
			poller.pollOnce(context.Background())
			combined := pollLogs.String() + slogBuffer.String() + string(requestBody)
			for _, marker := range []string{testCase.marker, typed.Detail} {
				if strings.Contains(combined, marker) {
					t.Fatalf("actual poll path leaked %q: %s", marker, combined)
				}
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(requestBody, &body); err != nil {
				t.Fatal(err)
			}
			_, gotReport := body["preSpawnPermanentDenial"]
			if gotReport != testCase.wantReport {
				t.Fatalf("report present=%v want=%v body=%s", gotReport, testCase.wantReport, requestBody)
			}
		})
	}
}

func mapsEqual(got any, want map[string]any) bool {
	gotMap, ok := got.(map[string]any)
	if !ok || len(gotMap) != len(want) {
		return false
	}
	for key, wantValue := range want {
		if gotMap[key] != wantValue {
			return false
		}
	}
	return true
}

// TestPollService_RoutesLandingWork verifies that the per-(orgId,repoId)
// landing-trigger lane (`landingWork[]`) is decoded and routed through OnWork
// as a synthesized LandingWorkType item — the gap this change closes (the
// orchestrator emitted landingWork[] but the daemon decoded only work[], so
// triggers were dropped and the per-tenant serializer never started).
//
// Cases:
//   - a body with landingWork[] → OnWork called once per item with
//     WorkType==LandingWorkType and the right OrganizationID/Repository;
//   - absent/empty landingWork → zero extra OnWork calls (inert);
//   - malformed items (missing orgId or repoId) → skipped, no OnWork call.
func TestPollService_RoutesLandingWork(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		want    []PollWorkItem // expected OnWork items, in order
		wantLen int
	}{
		{
			name: "single landing trigger routed",
			body: `{
				"work": [],
				"landingWork": [{
					"batchJobId": "batch:landing:org_1:foo/bar",
					"workType": "landing-run",
					"contractVersion": 1,
					"orgId": "org_1",
					"repoId": "foo/bar"
				}]
			}`,
			want: []PollWorkItem{
				{WorkType: LandingWorkType, OrganizationID: "org_1", Repository: "foo/bar"},
			},
			wantLen: 1,
		},
		{
			name: "multiple landing triggers routed",
			body: `{
				"landingWork": [
					{"batchJobId": "b1", "workType": "landing-run", "contractVersion": "1", "orgId": "org_a", "repoId": "a/one"},
					{"batchJobId": "b2", "workType": "landing-run", "contractVersion": 1, "orgId": "org_b", "repoId": "b/two"}
				]
			}`,
			want: []PollWorkItem{
				{WorkType: LandingWorkType, OrganizationID: "org_a", Repository: "a/one"},
				{WorkType: LandingWorkType, OrganizationID: "org_b", Repository: "b/two"},
			},
			wantLen: 2,
		},
		{
			name:    "absent landingWork is inert",
			body:    `{"work": []}`,
			want:    nil,
			wantLen: 0,
		},
		{
			name:    "empty landingWork is inert",
			body:    `{"work": [], "landingWork": []}`,
			want:    nil,
			wantLen: 0,
		},
		{
			name: "missing orgId is skipped",
			body: `{
				"landingWork": [{"batchJobId": "b", "workType": "landing-run", "repoId": "foo/bar"}]
			}`,
			want:    nil,
			wantLen: 0,
		},
		{
			name: "missing repoId is skipped",
			body: `{
				"landingWork": [{"batchJobId": "b", "workType": "landing-run", "orgId": "org_1"}]
			}`,
			want:    nil,
			wantLen: 0,
		},
		{
			name: "valid trigger routed even when one sibling is malformed",
			body: `{
				"landingWork": [
					{"batchJobId": "b1", "workType": "landing-run", "orgId": "", "repoId": "x/y"},
					{"batchJobId": "b2", "workType": "landing-run", "orgId": "org_ok", "repoId": "ok/repo"}
				]
			}`,
			want: []PollWorkItem{
				{WorkType: LandingWorkType, OrganizationID: "org_ok", Repository: "ok/repo"},
			},
			wantLen: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)

			var got []PollWorkItem
			p := NewPollService(PollOptions{
				WorkerID:        "wkr_landing",
				OrchestratorURL: srv.URL,
				RuntimeJWT:      "rt",
				IntervalSeconds: 1,
				OnWork: func(item PollWorkItem) error {
					got = append(got, item)
					return nil
				},
			})
			// Drive a single synchronous poll so the assertion is deterministic
			// (no ticker timing). pollOnce decodes the body and routes both
			// work[] and landingWork[].
			p.pollOnce(context.Background())

			if len(got) != tc.wantLen {
				t.Fatalf("OnWork called %d times; want %d (items=%+v)", len(got), tc.wantLen, got)
			}
			for i, w := range tc.want {
				if got[i].WorkType != w.WorkType {
					t.Errorf("item[%d].WorkType = %q, want %q", i, got[i].WorkType, w.WorkType)
				}
				if got[i].OrganizationID != w.OrganizationID {
					t.Errorf("item[%d].OrganizationID = %q, want %q", i, got[i].OrganizationID, w.OrganizationID)
				}
				if got[i].Repository != w.Repository {
					t.Errorf("item[%d].Repository = %q, want %q", i, got[i].Repository, w.Repository)
				}
				if got[i].SessionID != "" {
					t.Errorf("item[%d].SessionID = %q, want empty (trigger is not a session)", i, got[i].SessionID)
				}
			}
		})
	}
}

// TestPollResponse_DecodesLandingWork confirms the wire shape decodes the
// fields the daemon uses (orgId, repoId, workType, batchJobId) and that an
// unknown/extra field (contractVersion, as either number or string) is
// harmlessly ignored — PollResponse does not use DisallowUnknownFields.
func TestPollResponse_DecodesLandingWork(t *testing.T) {
	body := []byte(`{
		"work": [],
		"landingWork": [{
			"batchJobId": "batch:landing:org_1:foo/bar",
			"workType": "landing-run",
			"contractVersion": 1,
			"orgId": "org_1",
			"repoId": "foo/bar"
		}]
	}`)

	var resp PollResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode landingWork wire shape: %v", err)
	}
	if len(resp.LandingWork) != 1 {
		t.Fatalf("LandingWork len = %d, want 1", len(resp.LandingWork))
	}
	lw := resp.LandingWork[0]
	if lw.OrgID != "org_1" {
		t.Errorf("OrgID = %q, want org_1", lw.OrgID)
	}
	if lw.RepoID != "foo/bar" {
		t.Errorf("RepoID = %q, want foo/bar", lw.RepoID)
	}
	if lw.WorkType != "landing-run" {
		t.Errorf("WorkType = %q, want landing-run", lw.WorkType)
	}
	if lw.BatchJobID != "batch:landing:org_1:foo/bar" {
		t.Errorf("BatchJobID = %q", lw.BatchJobID)
	}
}

// TestPollResponse_DecodesMergeQueueLanding proves the per-org merge-queue
// landing flag survives the strict poll wire decode into a *bool, so that
// absent (older coordinator, nil) is distinguishable from explicit false. This
// is the silent-drop regression guard — the v0.9.3 SystemPromptOverride
// precedent — for the per-session merge-queue capability.
func TestPollResponse_DecodesMergeQueueLanding(t *testing.T) {
	tests := []struct {
		name string
		body string
		want *bool // nil ⇒ absent
	}{
		{
			name: "true",
			body: `{"work":[{"sessionId":"mql-t","mergeQueueLanding":true}]}`,
			want: boolPtr(true),
		},
		{
			name: "false",
			body: `{"work":[{"sessionId":"mql-f","mergeQueueLanding":false}]}`,
			want: boolPtr(false),
		},
		{
			name: "absent",
			body: `{"work":[{"sessionId":"mql-a"}]}`,
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resp PollResponse
			if err := json.Unmarshal([]byte(tt.body), &resp); err != nil {
				t.Fatalf("decode mergeQueueLanding wire shape: %v", err)
			}
			if len(resp.Work) != 1 {
				t.Fatalf("Work len = %d, want 1", len(resp.Work))
			}
			got := resp.Work[0].MergeQueueLanding
			switch {
			case tt.want == nil:
				if got != nil {
					t.Errorf("MergeQueueLanding = %v, want nil (absent must stay nil)", *got)
				}
			case got == nil:
				t.Errorf("MergeQueueLanding = nil, want %v", *tt.want)
			case *got != *tt.want:
				t.Errorf("MergeQueueLanding = %v, want %v", *got, *tt.want)
			}
		})
	}
}

// TestPollResponse_DecodesWS5Fidelity proves the WS5 agent-card → runner
// fidelity fields (allowedTools, mcpServers, skills) survive the strict
// JSON decode of the poll wire shape — the silent-drop regression guard.
// Mirrors the v0.9.3 SystemPromptOverride precedent. Note the MCP transport
// discriminator on the wire is "type" (NOT "transport") — it reuses the
// agent.MCPServerConfig shape.
func TestPollResponse_DecodesWS5Fidelity(t *testing.T) {
	body := []byte(`{
		"work": [{
			"sessionId": "ws5-sess-1",
			"workType": "development",
			"allowedTools": ["Bash(pnpm:*)", "Edit", "Read"],
			"mcpServers": [
				{"name": "linear", "type": "stdio", "command": "pnpm", "args": ["af-linear"], "env": {"FOO": "bar"}},
				{"name": "remote", "type": "http", "url": "https://example.test/mcp", "headers": {"Authorization": "Bearer x"}}
			],
			"skills": [
				{"id": "spring", "body": "Check @SpringBootTest first.", "disallowedTools": ["Bash(npm publish *)"]}
			]
		}]
	}`)

	var resp PollResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode wire shape: %v", err)
	}
	if len(resp.Work) != 1 {
		t.Fatalf("Work len = %d, want 1", len(resp.Work))
	}
	w := resp.Work[0]
	if len(w.AllowedTools) != 3 || w.AllowedTools[0] != "Bash(pnpm:*)" {
		t.Errorf("AllowedTools = %v, want 3 entries leading with Bash(pnpm:*)", w.AllowedTools)
	}
	if len(w.McpServers) != 2 {
		t.Fatalf("McpServers len = %d, want 2", len(w.McpServers))
	}
	if w.McpServers[0].Name != "linear" || w.McpServers[0].Type != "stdio" ||
		w.McpServers[0].Command != "pnpm" || len(w.McpServers[0].Args) != 1 ||
		w.McpServers[0].Env["FOO"] != "bar" {
		t.Errorf("McpServers[0] stdio shape wrong: %+v", w.McpServers[0])
	}
	if w.McpServers[1].Name != "remote" || w.McpServers[1].Type != "http" ||
		w.McpServers[1].URL != "https://example.test/mcp" ||
		w.McpServers[1].Headers["Authorization"] != "Bearer x" {
		t.Errorf("McpServers[1] http shape wrong: %+v", w.McpServers[1])
	}
	if len(w.Skills) != 1 {
		t.Fatalf("Skills len = %d, want 1", len(w.Skills))
	}
	if w.Skills[0].ID != "spring" || w.Skills[0].Body != "Check @SpringBootTest first." ||
		len(w.Skills[0].DisallowedTools) != 1 || w.Skills[0].DisallowedTools[0] != "Bash(npm publish *)" {
		t.Errorf("Skills[0] shape wrong: %+v", w.Skills[0])
	}
}

// TestPollItemToSessionDetail_WS5FidelityForwarded verifies the WS5
// agent-card fields survive the PollWorkItem → SessionDetail forwarding step.
// Mirrors the DisallowedTools / v0.9.3 SystemPromptOverride precedent.
func TestPollItemToSessionDetail_WS5FidelityForwarded(t *testing.T) {
	t.Run("populated", func(t *testing.T) {
		item := PollWorkItem{
			SessionID:    "ws5-fwd",
			AllowedTools: []string{"Edit", "Read"},
			McpServers: []PollMCPServer{
				{Name: "linear", Type: "stdio", Command: "pnpm", Args: []string{"af-linear"}},
			},
			Skills: []PollSkill{
				{ID: "s1", Body: "body", DisallowedTools: []string{"Bash(rm:*)"}},
			},
		}
		detail := PollItemToSessionDetail(item, nil, "", "", "")
		if len(detail.AllowedTools) != 2 {
			t.Errorf("AllowedTools len = %d, want 2", len(detail.AllowedTools))
		}
		if len(detail.McpServers) != 1 || detail.McpServers[0].Name != "linear" {
			t.Errorf("McpServers = %+v, want 1 named linear", detail.McpServers)
		}
		if len(detail.Skills) != 1 || detail.Skills[0].ID != "s1" ||
			len(detail.Skills[0].DisallowedTools) != 1 {
			t.Errorf("Skills = %+v, want 1 with disallow", detail.Skills)
		}
	})
	t.Run("absent — omitted", func(t *testing.T) {
		detail := PollItemToSessionDetail(PollWorkItem{SessionID: "bare"}, nil, "", "", "")
		if detail.AllowedTools != nil || detail.McpServers != nil || detail.Skills != nil {
			t.Errorf("WS5 fields must be nil when absent: allowed=%v mcp=%v skills=%v",
				detail.AllowedTools, detail.McpServers, detail.Skills)
		}
	})
}

// TestPollResponse_DecodesDeliveryPolicy proves the dispatch-declared
// delivery policy survives strict poll-wire decoding: absent stays nil
// (today's behaviour), and both flags decode when present. Without this
// field the strict JSON decoder silently drops the platform's emit — the
// v0.9.3 SystemPromptOverride wire-gap precedent.
func TestPollResponse_DecodesDeliveryPolicy(t *testing.T) {
	body := []byte(`{
		"work": [{
			"sessionId": "delivery-sess-1",
			"workType": "development",
			"delivery": {"allowDraft": true, "allowMergeCommits": true, "allowCleanMerge": true}
		}, {
			"sessionId": "delivery-sess-2",
			"workType": "development"
		}]
	}`)

	var resp PollResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode wire shape: %v", err)
	}
	if len(resp.Work) != 2 {
		t.Fatalf("Work len = %d, want 2", len(resp.Work))
	}
	got := resp.Work[0].Delivery
	if got == nil || !got.AllowDraft || !got.AllowMergeCommits || !got.AllowCleanMerge {
		t.Errorf("Delivery = %+v; want all flags set", got)
	}
	if resp.Work[1].Delivery != nil {
		t.Errorf("Delivery = %+v; want nil when absent", resp.Work[1].Delivery)
	}
}

// TestPollItemToSessionDetail_DeliveryPolicyForwarded verifies the
// dispatch-declared delivery policy survives the PollWorkItem →
// SessionDetail forwarding step. Mirrors the DisallowedTools / v0.9.3
// SystemPromptOverride precedent.
func TestPollItemToSessionDetail_DeliveryPolicyForwarded(t *testing.T) {
	t.Run("populated", func(t *testing.T) {
		item := PollWorkItem{
			SessionID: "sess-delivery",
			Delivery:  &PollDeliveryPolicy{AllowDraft: true, AllowMergeCommits: true, AllowCleanMerge: true},
		}
		detail := PollItemToSessionDetail(item, nil, "", "", "")
		if detail.Delivery == nil || !detail.Delivery.AllowDraft || !detail.Delivery.AllowMergeCommits || !detail.Delivery.AllowCleanMerge {
			t.Errorf("Delivery = %+v; want all flags set", detail.Delivery)
		}
	})
	t.Run("absent — omitted", func(t *testing.T) {
		detail := PollItemToSessionDetail(PollWorkItem{SessionID: "bare"}, nil, "", "", "")
		if detail.Delivery != nil {
			t.Errorf("Delivery = %+v; want nil when absent", detail.Delivery)
		}
	})
}

// TestPollItemToSessionDetail_DeferFailureTransitionForwarded pins the
// per-work deferral forwarder: the poll opt-in reaches SessionDetail and an
// absent flag defaults to false (prior behaviour).
func TestPollItemToSessionDetail_DeferFailureTransitionForwarded(t *testing.T) {
	on := PollItemToSessionDetail(PollWorkItem{SessionID: "defer-t", DeferFailureTransition: true}, nil, "", "", "")
	if !on.DeferFailureTransition {
		t.Errorf("DeferFailureTransition = false; want true")
	}
	off := PollItemToSessionDetail(PollWorkItem{SessionID: "defer-f"}, nil, "", "", "")
	if off.DeferFailureTransition {
		t.Errorf("DeferFailureTransition = true; want false (absent defaults to prior behaviour)")
	}
}

// TestPollResponse_DecodesDeferFailureTransition proves the per-work deferral
// flag survives the strict poll wire decode — the silent-drop regression
// guard for the new field.
func TestPollResponse_DecodesDeferFailureTransition(t *testing.T) {
	var resp PollResponse
	if err := json.Unmarshal([]byte(`{"work":[{"sessionId":"dft","deferFailureTransition":true}]}`), &resp); err != nil {
		t.Fatalf("decode deferFailureTransition wire shape: %v", err)
	}
	if len(resp.Work) != 1 || !resp.Work[0].DeferFailureTransition {
		t.Fatalf("DeferFailureTransition not decoded: %+v", resp.Work)
	}
}

// acceptDefectNackReasonForError projects only canonical typed causes: a host
// defect that is safe to redeliver, or a session defect that fails the same
// way everywhere. Identical prose without the type must not project.
func TestAcceptDefectNackReasonForError(t *testing.T) {
	hookCause := errors.New("keyed session requires a credential snapshot and none is available")
	conflictCause := &executionPreflightReceiptConflictError{cause: fmt.Errorf("linkat .abc.pending deadbeef.json: %w", os.ErrExist)}
	durableDenial := &preSpawnPermanentDenialError{
		cause:   errors.New("retained permanent pre-spawn denial"),
		report:  &preSpawnPermanentDenialReport{ContractVersion: preSpawnPermanentDenialContractVersion},
		durable: true,
	}
	securityErr := &agent.ExecutionSecurityError{Code: agent.ExecutionSecurityUnresolvable, Detail: "malformed stamp"}
	transientDenial := &preSpawnPermanentDenialError{cause: errors.New("transient")}
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "nil projects nothing", err: nil, want: ""},
		{name: "unrelated error projects nothing", err: errors.New("boom"), want: ""},
		{name: "pre-spawn hook failure is a host defect", err: &preSpawnHookError{err: hookCause}, want: acceptDefectHost},
		{name: "wrapped pre-spawn hook failure is a host defect", err: fmt.Errorf("accept work: %w", &preSpawnHookError{err: hookCause}), want: acceptDefectHost},
		{name: "identical hook prose without the type projects nothing", err: errors.New("pre-spawn hook: " + hookCause.Error()), want: ""},
		{name: "inner hook cause alone projects nothing", err: hookCause, want: ""},
		{name: "spawned receipt conflict is a session defect", err: conflictCause, want: acceptDefectSession},
		{name: "daemon-wrapped receipt conflict is a session defect", err: fmt.Errorf("persist execution adaptation receipt: %w", conflictCause), want: acceptDefectSession},
		{name: "bare existence error without the conflict type projects nothing", err: fmt.Errorf("persist execution adaptation receipt: %w", os.ErrExist), want: ""},
		{name: "durable permanent denial is a session defect", err: durableDenial, want: acceptDefectSession},
		{name: "transient denial wrapper without a report projects nothing", err: transientDenial, want: ""},
		{name: "execution-security refusal is a session defect", err: securityErr, want: acceptDefectSession},
		{name: "wrapped execution-security refusal is a session defect", err: fmt.Errorf("accept work: %w", securityErr), want: acceptDefectSession},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := acceptDefectNackReasonForError(tc.err)
			if tc.want == "" {
				if got != nil {
					t.Fatalf("defect = %+v, want omitted", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("defect = nil, want %q", tc.want)
			}
			if got.ContractVersion != acceptDefectNackReasonContractVersion {
				t.Fatalf("contractVersion = %q, want %q", got.ContractVersion, acceptDefectNackReasonContractVersion)
			}
			if got.Defect != tc.want {
				t.Fatalf("defect = %q, want %q", got.Defect, tc.want)
			}
		})
	}
}

// NackRejectedWork carries the host/session defect projection on the wire so
// the orchestrator can tell a redeliverable host refusal from a terminal
// session defect, while the human-readable reason prose stays unchanged.
func TestNackRejectedWork_ProjectsAcceptDefect(t *testing.T) {
	hookCause := errors.New("keyed session requires a credential snapshot and none is available")
	conflictCause := &executionPreflightReceiptConflictError{cause: fmt.Errorf("linkat .abc.pending deadbeef.json: %w", os.ErrExist)}
	tests := []struct {
		name       string
		acceptErr  error
		wantDefect map[string]any
	}{
		{
			name:      "host defect for pre-spawn hook refusal",
			acceptErr: fmt.Errorf("accept work: %w", &preSpawnHookError{err: hookCause}),
			wantDefect: map[string]any{
				"contractVersion": acceptDefectNackReasonContractVersion,
				"defect":          acceptDefectHost,
			},
		},
		{
			name:      "session defect for spawned receipt conflict",
			acceptErr: fmt.Errorf("persist execution adaptation receipt: %w", conflictCause),
			wantDefect: map[string]any{
				"contractVersion": acceptDefectNackReasonContractVersion,
				"defect":          acceptDefectSession,
			},
		},
		{
			name:       "untyped failure omits the member",
			acceptErr:  errors.New("accept work failed at an unknown stage"),
			wantDefect: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			item := &PollWorkItem{
				SessionID: "session-1", ProjectID: "project-1", RepositoryID: "repository-1",
				Repository: "example.invalid/org/repo", IssueID: "issue-1", IssueIdentifier: "ISSUE-1",
				Priority: 3, QueuedAt: 1700000000000, WorkType: "agent",
			}
			var body struct {
				Reason       string         `json:"reason"`
				AcceptDefect map[string]any `json:"acceptDefect"`
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode NACK body: %v", err)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(srv.Close)
			if err := NackRejectedWork(
				context.Background(), srv.Client(), srv.URL, "caller-worker", "caller-runtime-jwt", item, tc.acceptErr,
			); err != nil {
				t.Fatalf("NackRejectedWork: %v", err)
			}
			if want := "accept work failed: " + tc.acceptErr.Error(); body.Reason != want {
				t.Fatalf("reason = %q, want compatibility prose %q", body.Reason, want)
			}
			if tc.wantDefect == nil {
				if body.AcceptDefect != nil {
					t.Fatalf("acceptDefect = %#v, want omitted", body.AcceptDefect)
				}
			} else if !mapsEqual(body.AcceptDefect, tc.wantDefect) {
				t.Fatalf("acceptDefect = %#v, want %#v", body.AcceptDefect, tc.wantDefect)
			}
		})
	}
}

func TestPollItem_LoginSlotForwarded(t *testing.T) {
	raw := []byte(`{"sessionId":"slot-1","repository":"github.com/foo/bar","ref":"main","loginSlot":"0123456789abcdef"}`)
	var item PollWorkItem
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatalf("decode poll item: %v", err)
	}
	if item.LoginSlot != "0123456789abcdef" {
		t.Fatalf("LoginSlot = %q, want slot", item.LoginSlot)
	}
	if !strings.Contains(string(item.OperationalPayload), "0123456789abcdef") {
		t.Fatalf("operational payload lost loginSlot: %s", item.OperationalPayload)
	}
	detail := PollItemToSessionDetail(item, nil, "", "", "")
	if detail.LoginSlot != "0123456789abcdef" {
		t.Fatalf("detail LoginSlot = %q, want slot", detail.LoginSlot)
	}
	legacy := PollItemToSessionDetail(PollWorkItem{SessionID: "s"}, nil, "", "", "")
	if legacy.LoginSlot != "" {
		t.Fatalf("legacy LoginSlot = %q, want empty", legacy.LoginSlot)
	}
}

// TestPollWorkItem_CoordinationGuidanceDecodedAndForwarded proves the guidance
// block survives the poll JSON decode and the PollWorkItem to SessionDetail
// forwarding step.
func TestPollWorkItem_CoordinationGuidanceDecodedAndForwarded(t *testing.T) {
	var resp PollResponse
	body := []byte(`{"work":[{"sessionId":"g-1","workType":"development","coordinationGuidance":"guidance fixture"}]}`)
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode wire shape: %v", err)
	}
	if got := resp.Work[0].CoordinationGuidance; got != "guidance fixture" {
		t.Fatalf("PollWorkItem.CoordinationGuidance = %q", got)
	}
	detail := PollItemToSessionDetail(resp.Work[0], nil, "", "", "")
	if detail.CoordinationGuidance != "guidance fixture" {
		t.Errorf("SessionDetail.CoordinationGuidance = %q", detail.CoordinationGuidance)
	}
}
