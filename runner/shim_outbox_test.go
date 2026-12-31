package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runtime/workarea"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// shimSeatRunner builds a Runner with the standalone outbox enabled for
// attempt 1, posting to srv. The caller owns the worktree manager so the
// test can reopen the authority the way a restarted daemon does. The
// optional spawnGate, when non-nil, is closed exactly once on the first
// Spawn call so cancellation tests can gate on provisioning having
// finished (the ownership pulse starts before provisioning, so the first
// lock-refresh no longer serves as that gate).
func shimSeatRunner(t *testing.T, manager *worktree.Manager, poster *result.Poster, spawnGate ...*spawnGate) *Runner {
	t.Helper()
	registry := NewRegistry()
	base, _ := stub.New()
	var provider agent.Provider = base
	if len(spawnGate) > 0 && spawnGate[0] != nil {
		provider = &spawnGatedStubProvider{HarnessProvider: base.(agent.HarnessProvider), spawned: spawnGate[0].ch, once: &spawnGate[0].once}
	}
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	r, err := New(Options{
		Registry: registry, WorktreeManager: manager, Poster: poster,
		SkipBackstop: true, SkipSteering: true, SkipPostSession: true,
		ShimSeat: &ShimSeatConfig{Attempt: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// spawnGate is the shared first-Spawn signal for shim-seat cancellation
// tests. The gate lives in shim_outbox_test.go so runner_test.go's
// spawnGatedStubProvider can be reused without an import cycle within the
// package's test files.
type spawnGate struct {
	ch   chan struct{}
	once sync.Once
}

func newSpawnGate() *spawnGate {
	return &spawnGate{ch: make(chan struct{})}
}

// TestShimSeatPersistsTerminalBodyBeforeFirstSend drives the production Run
// entry point with the standalone outbox enabled and the status endpoint
// refusing every send. The receiver inspects the outbox at the moment the
// FIRST status request arrives: the record must already be durable and hold
// exactly the bytes on the wire. Checking only after Run returns cannot tell
// persist-then-send from send-then-persist, and only the first ordering
// survives a runner killed mid-send.
func TestShimSeatPersistsTerminalBodyBeforeFirstSend(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	bareRepo := makeBareRepo(t)
	wtParent := t.TempDir()
	manager, err := worktree.NewManager(worktree.Options{ParentDir: wtParent})
	if err != nil {
		t.Fatal(err)
	}
	var statusAttempts atomic.Int64
	var firstSend struct {
		sync.Mutex
		seen      bool
		loadErr   error
		sameBytes bool
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/lock-refresh") {
			_, _ = w.Write([]byte(`{"refreshed":true}`))
			return
		}
		if strings.HasSuffix(req.URL.Path, "/status") {
			wire, readErr := ioReadAll(req)
			var posted struct {
				Status string `json:"status"`
			}
			if readErr == nil && json.Unmarshal(wire, &posted) == nil && posted.Status == "running" {
				// The start-of-session running transition is not the
				// terminal send this test is about.
				w.WriteHeader(http.StatusOK)
				return
			}
			firstSend.Lock()
			if !firstSend.seen {
				firstSend.seen = true
				loaded, loadErr := manager.LoadStandaloneTerminalOutbox(req.Context(), runnerLeaseSessionID, 1)
				switch {
				case readErr != nil:
					firstSend.loadErr = readErr
				case loadErr != nil:
					firstSend.loadErr = loadErr
				default:
					retained, bodyErr := loaded.Record.Body()
					firstSend.loadErr = bodyErr
					firstSend.sameBytes = bodyErr == nil && bytes.Equal(retained, wire)
				}
			}
			firstSend.Unlock()
			statusAttempts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	poster, err := result.NewPoster(result.Options{PlatformURL: srv.URL, WorkerID: "worker", HTTPClient: srv.Client(), MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	r := shimSeatRunner(t, manager, poster)
	queued := QueuedWork{QueuedWork: queuedWorkBase("SHIM-OUTBOX-PERSIST"), WorkerID: "worker", PlatformURL: srv.URL, ResolvedProfile: ResolvedProfile{Provider: agent.ProviderStub}}
	queued.SessionID = runnerLeaseSessionID
	queued.Repository = bareRepo
	res, _ := r.Run(context.Background(), queued)
	if res == nil || res.Status == "" {
		t.Fatalf("result=%+v", res)
	}
	if statusAttempts.Load() == 0 {
		t.Fatal("status endpoint was never attempted")
	}
	firstSend.Lock()
	seen, loadErr, sameBytes := firstSend.seen, firstSend.loadErr, firstSend.sameBytes
	firstSend.Unlock()
	if !seen || loadErr != nil {
		t.Fatalf("standalone outbox not durable when the first status send arrived: seen=%v err=%v", seen, loadErr)
	}
	if !sameBytes {
		t.Fatal("first status send carried bytes other than the persisted outbox body")
	}
	// The send failed, so the run reports the post failure — but the exact
	// bytes must already be durable in the standalone outbox.
	loaded, err := manager.LoadStandaloneTerminalOutbox(context.Background(), queued.SessionID, 1)
	if err != nil {
		t.Fatalf("standalone outbox missing after refused send: %v", err)
	}
	retained, err := loaded.Record.Body()
	if err != nil {
		t.Fatal(err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(retained, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope["status"] != res.Status {
		t.Fatalf("persisted status=%v, want %q", envelope["status"], res.Status)
	}
	if loaded.Record.DeliveryState != workarea.TerminalStatusPending {
		t.Fatalf("delivery=%q, want pending", loaded.Record.DeliveryState)
	}
	// The record carries its own delivery bound, not a borrowed lease
	// duration: a daemon back after the lease window must still replay an
	// unsent terminal instead of dead-lettering it on arrival. now is the
	// frozen clock the save read, so the bound must clear it by the
	// standalone deadline's own margin, not just the lease maximum.
	now := r.now()
	if horizon := loaded.Record.DeadlineAt.Sub(now); horizon <= workarea.MaximumLeaseDuration {
		t.Fatalf("deadline horizon=%v, want more than the lease maximum %v", horizon, workarea.MaximumLeaseDuration)
	}
}

// TestShimSeatKilledAfterPersistReplaysExactBytesOnce is the Done-when
// replay: the first send never happens (the runner is "killed" after
// persist by refusing the status endpoint), then a reopened manager — the
// restarted daemon — replays the exact persisted bytes through a live
// receiver exactly once, and the runner's own record wins over a fallback.
func TestShimSeatKilledAfterPersistReplaysExactBytesOnce(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	bareRepo := makeBareRepo(t)
	wtParent := t.TempDir()
	manager, err := worktree.NewManager(worktree.Options{ParentDir: wtParent})
	if err != nil {
		t.Fatal(err)
	}
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/lock-refresh") {
			_, _ = w.Write([]byte(`{"refreshed":true}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(dead.Close)
	poster, err := result.NewPoster(result.Options{PlatformURL: dead.URL, WorkerID: "worker", HTTPClient: dead.Client(), MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	r := shimSeatRunner(t, manager, poster)
	queued := QueuedWork{QueuedWork: queuedWorkBase("SHIM-OUTBOX-REPLAY"), WorkerID: "worker", PlatformURL: dead.URL, ResolvedProfile: ResolvedProfile{Provider: agent.ProviderStub}}
	queued.SessionID = runnerLeaseSessionID
	queued.Repository = bareRepo
	if _, err := r.Run(context.Background(), queued); err != nil {
		t.Logf("run error (post refused, persist must still hold): %v", err)
	}
	persisted, err := manager.LoadStandaloneTerminalOutbox(context.Background(), queued.SessionID, 1)
	if err != nil {
		t.Fatalf("no persisted body to replay: %v", err)
	}
	persistedBytes, _ := persisted.Record.Body()

	// The restarted daemon reopens the same authority and drains the
	// leaseless record through a live receiver.
	recovered, err := worktree.NewManager(worktree.Options{ParentDir: wtParent})
	if err != nil {
		t.Fatal(err)
	}
	var accepted [][]byte
	var acceptedCount atomic.Int64
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/lock-refresh") {
			_, _ = w.Write([]byte(`{"refreshed":true}`))
			return
		}
		body, _ := ioReadAll(req)
		accepted = append(accepted, body)
		acceptedCount.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(live.Close)
	livePoster, err := result.NewPoster(result.Options{PlatformURL: live.URL, WorkerID: "worker", HTTPClient: live.Client(), BaseDelay: 0, ReceiverKey: poster.ReceiverKey()})
	if err != nil {
		t.Fatal(err)
	}
	considered, err := recovered.ReplayStandaloneTerminalOutbox(context.Background(), 8, testlimit.Hang, livePoster.TerminalStatusSender(queued.SessionID))
	if err != nil || considered != 1 {
		t.Fatalf("considered=%d err=%v", considered, err)
	}
	if acceptedCount.Load() != 1 || len(accepted) != 1 || !bytes.Equal(accepted[0], persistedBytes) {
		t.Fatalf("replayed bytes differ: got %d sends", acceptedCount.Load())
	}
	// A forced second replay sends nothing: the record is delivered.
	considered, err = recovered.ReplayStandaloneTerminalOutbox(context.Background(), 8, testlimit.Hang, livePoster.TerminalStatusSender(queued.SessionID))
	if err != nil || considered != 0 {
		t.Fatalf("second replay considered=%d err=%v", considered, err)
	}
	if acceptedCount.Load() != 1 {
		t.Fatalf("second replay resent: sends=%d", acceptedCount.Load())
	}
	// The fallback can never coexist with the runner record on this key.
	fallbackBody, err := poster.PrepareWorkerExitedWithoutResultBody(queued.SessionID, "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := stableTerminalResultID(queued.SessionID, agent.Result{Status: "failed", FailureMode: result.WorkerExitedWithoutResultFailureMode})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recovered.SaveStandaloneTerminalOutbox(context.Background(), workarea.StandaloneOutboxSaveSpec{
		SessionID: queued.SessionID, Attempt: 1, TerminalResultID: digest,
		ReceiverKey: poster.ReceiverKey(), Body: fallbackBody,
		DeadlineAt: persisted.Record.DeadlineAt, Kind: workarea.StandaloneOutboxWorkerExited, GroupReaped: true,
	}); err == nil {
		t.Fatal("fallback coexists with the runner record")
	}
}

// TestShimSeatPersistFailureKeepsSeatOutcome pins the best-effort policy: a
// shim-owned seat whose outbox persist is refused (here a non-UUID fixture
// session the store cannot key) still reports what the work did. The send
// stays authoritative; a successful send needs no replay.
func TestShimSeatPersistFailureKeepsSeatOutcome(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	bareRepo := makeBareRepo(t)
	wtParent := t.TempDir()
	manager, err := worktree.NewManager(worktree.Options{ParentDir: wtParent})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/lock-refresh") {
			_, _ = w.Write([]byte(`{"refreshed":true}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	poster, err := result.NewPoster(result.Options{PlatformURL: srv.URL, WorkerID: "worker", HTTPClient: srv.Client(), BaseDelay: 0})
	if err != nil {
		t.Fatal(err)
	}
	r := shimSeatRunner(t, manager, poster)
	queued := QueuedWork{QueuedWork: queuedWorkBase("SHIM-OUTBOX-NONUUID"), WorkerID: "worker", PlatformURL: srv.URL, ResolvedProfile: ResolvedProfile{Provider: agent.ProviderStub}}
	queued.SessionID = "owner-session"
	queued.Repository = bareRepo
	res, err := r.Run(context.Background(), queued)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status=%q failureMode=%q err=%q, want the seat's real completed outcome", res.Status, res.FailureMode, res.Error)
	}
	if res.FailureMode == FailureTerminalWorkareaLease {
		t.Fatal("refused outbox persist flipped the seat to a lease failure")
	}
}

// TestShimSeatPersistsFailedTerminalStatus covers the non-completed half of
// the slice: a failed seat persists its exact failed body too, lease or not.
func TestShimSeatPersistsFailedTerminalStatus(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	bareRepo := makeBareRepo(t)
	wtParent := t.TempDir()
	manager, err := worktree.NewManager(worktree.Options{ParentDir: wtParent})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/lock-refresh") {
			_, _ = w.Write([]byte(`{"refreshed":true}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	poster, err := result.NewPoster(result.Options{PlatformURL: srv.URL, WorkerID: "worker", HTTPClient: srv.Client(), MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	r := shimSeatRunner(t, manager, poster)
	queued := QueuedWork{QueuedWork: queuedWorkBase("SHIM-OUTBOX-FAILED"), WorkerID: "worker", PlatformURL: srv.URL, ResolvedProfile: ResolvedProfile{
		Provider:       agent.ProviderStub,
		ProviderConfig: map[string]any{"stub.behavior": string(stub.BehaviorSilentFail)},
	}}
	queued.SessionID = runnerLeaseSessionID
	queued.Repository = bareRepo
	res, _ := r.Run(context.Background(), queued)
	if res == nil || res.Status != "failed" {
		t.Fatalf("result=%+v, want failed", res)
	}
	loaded, err := manager.LoadStandaloneTerminalOutbox(context.Background(), queued.SessionID, 1)
	if err != nil {
		t.Fatalf("failed body not persisted: %v", err)
	}
	retained, _ := loaded.Record.Body()
	var envelope map[string]any
	if err := json.Unmarshal(retained, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope["status"] != "failed" {
		t.Fatalf("persisted status=%v, want failed", envelope["status"])
	}
}

// TestShimSeatPersistsStoppedTerminalStatus covers the third terminal status
// through the production Run entry point with the standalone outbox enabled:
// an interview-mode seat whose run context is cancelled ends "stopped", and
// that terminal body must be persisted before the (refused) first send like
// every other non-empty terminal status. No runner path produces a
// "cancelled" result today — the receiver vocabulary accepts it, and the
// persist guard is status-agnostic (`res.Status != ""`) — so the stopped
// path is the reachable third status proving the block is not gated to
// completed/failed.
func TestShimSeatPersistsStoppedTerminalStatus(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	bareRepo := makeBareRepo(t)
	wtParent := t.TempDir()
	manager, err := worktree.NewManager(worktree.Options{ParentDir: wtParent})
	if err != nil {
		t.Fatal(err)
	}
	gate := newSpawnGate()
	// Gate cancellation on Spawn, not on the first lock-refresh: the
	// ownership pulse starts before provisioning, so the first refresh
	// lands while the session is still cloning — cancelling on it aborts
	// the clone instead of the hanging interview turn. Spawn proves
	// provisioning finished. The refresh handler stays (answering 200)
	// so the pre-provision pulse never trips the loss fuse mid-test.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/lock-refresh") {
			_, _ = w.Write([]byte(`{"refreshed":true}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	poster, err := result.NewPoster(result.Options{PlatformURL: srv.URL, WorkerID: "worker", HTTPClient: srv.Client(), BaseDelay: 0})
	if err != nil {
		t.Fatal(err)
	}
	r := shimSeatRunner(t, manager, poster, gate)
	queued := QueuedWork{QueuedWork: queuedWorkBase("SHIM-OUTBOX-STOPPED"), WorkerID: "worker", PlatformURL: srv.URL, ResolvedProfile: ResolvedProfile{
		Provider:       agent.ProviderStub,
		ProviderConfig: map[string]any{"stub.behavior": string(stub.BehaviorHangThenTimeout)},
	}}
	queued.SessionID = runnerLeaseSessionID
	queued.Repository = bareRepo
	queued.Mode = "interview"

	runCtx, cancel := context.WithCancel(context.Background())
	type runResult struct {
		res *Result
		err error
	}
	done := make(chan runResult, 1)
	go func() {
		res, runErr := r.Run(runCtx, queued)
		done <- runResult{res: res, err: runErr}
	}()
	select {
	case <-gate.ch:
		cancel()
	case <-time.After(testlimit.Hang):
		cancel()
		t.Fatal("Run did not reach provider spawn before cancellation")
	}
	var got runResult
	select {
	case got = <-done:
	case <-time.After(testlimit.Hang):
		t.Fatal("Run did not return after cancellation")
	}
	if got.res == nil || got.res.Status != "stopped" {
		t.Fatalf("result=%+v err=%v, want stopped", got.res, got.err)
	}
	loaded, err := manager.LoadStandaloneTerminalOutbox(context.Background(), queued.SessionID, 1)
	if err != nil {
		t.Fatalf("stopped body not persisted: %v", err)
	}
	retained, _ := loaded.Record.Body()
	var envelope map[string]any
	if err := json.Unmarshal(retained, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope["status"] != "stopped" {
		t.Fatalf("persisted status=%v, want stopped", envelope["status"])
	}
	if loaded.Record.DeliveryState != workarea.TerminalStatusPending {
		t.Fatalf("delivery=%q, want pending", loaded.Record.DeliveryState)
	}
}

// TestShimSeatWithLeasePersistsExactlyOneRecord is the duplicate-send guard:
// a shim-owned seat whose lease path prepared the body must not also persist
// a standalone record. Two records for one session would be drained by two
// loops (lease-bound and standalone) and send the same terminal twice if the
// runner died before the first send. The run below completes with a lease
// and a shim seat; afterwards exactly one of the two authorities may hold
// the session's terminal body.
func TestShimSeatWithLeasePersistsExactlyOneRecord(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	bareRepo := makeBareRepo(t)
	wtParent := t.TempDir()
	manager, err := worktree.NewManager(worktree.Options{ParentDir: wtParent})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	poster, err := result.NewPoster(result.Options{PlatformURL: srv.URL, WorkerID: "worker", HTTPClient: srv.Client(), BaseDelay: 0})
	if err != nil {
		t.Fatal(err)
	}
	registry := NewRegistry()
	provider, _ := stub.New()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	r, err := New(Options{
		Registry: registry, WorktreeManager: manager, Poster: poster,
		SkipBackstop: true, SkipSteering: true, SkipPostSession: true,
		ShimSeat: &ShimSeatConfig{Attempt: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	queued := QueuedWork{QueuedWork: queuedWorkBase("SHIM-OUTBOX-ONE-RECORD"), WorkerID: "worker", PlatformURL: srv.URL, TerminalWorkareaLease: terminalLeaseRequest(), ResolvedProfile: ResolvedProfile{Provider: agent.ProviderStub}}
	queued.SessionID = runnerLeaseSessionID
	queued.Repository = bareRepo
	res, err := r.Run(context.Background(), queued)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "completed" || res.TerminalWorkareaLease == nil {
		t.Fatalf("result=%+v, want a completed lease hold", res)
	}
	lease, err := manager.TerminalLease(res.TerminalWorkareaLease.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	if lease.TerminalStatus == nil || lease.TerminalStatus.DeliveryState != workarea.TerminalStatusDelivered {
		t.Fatalf("lease outbox=%+v, want delivered", lease.TerminalStatus)
	}
	if _, err := manager.LoadStandaloneTerminalOutbox(context.Background(), queued.SessionID, 1); err == nil {
		t.Fatal("standalone record exists beside the lease record: one terminal would send twice")
	}
}
