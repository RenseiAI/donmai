package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

const (
	runnerLeaseSessionID    = "11111111-1111-4111-8111-111111111111"
	runnerLeaseInvocationID = "22222222-2222-4222-8222-222222222222"
	runnerLeaseClaimID      = "33333333-3333-4333-8333-333333333333"
)

func terminalLeaseRequest() *workarea.TerminalLeaseRequest {
	request := workarea.DefaultTerminalLeaseRequest()
	return &request
}

func TestStableTerminalResultIDIsDeterministicAndContentBound(t *testing.T) {
	t.Parallel()
	terminal := agent.Result{Status: "completed", Summary: "done", CommitSHA: "abc"}
	first, err := stableTerminalResultID(runnerLeaseSessionID, terminal)
	if err != nil {
		t.Fatal(err)
	}
	second, _ := stableTerminalResultID(runnerLeaseSessionID, terminal)
	if first != second || !strings.HasPrefix(first, "tr_") {
		t.Fatalf("ids=%q/%q", first, second)
	}
	terminal.Summary = "different"
	changed, _ := stableTerminalResultID(runnerLeaseSessionID, terminal)
	if changed == first {
		t.Fatal("content change retained terminal result identity")
	}
}

func TestRunPersistsExactProjectionAndReleasesAfterAcknowledgement(t *testing.T) {
	if _, err := os.Stat("/usr/bin/git"); err != nil {
		t.Skip("git unavailable")
	}
	bareRepo := makeBareRepo(t)
	wtParent := t.TempDir()
	manager, err := worktree.NewManager(worktree.Options{ParentDir: wtParent})
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	var terminalBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/status") {
			body, readErr := ioReadAll(req)
			if readErr != nil {
				t.Error(readErr)
			}
			var envelope map[string]any
			if err := json.Unmarshal(body, &envelope); err != nil {
				t.Error(err)
			}
			if envelope["status"] == "completed" {
				if attempts.Add(1) <= 3 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				terminalBody = append([]byte(nil), body...)
				projection, ok := envelope["terminalWorkareaLease"].(map[string]any)
				if !ok || len(projection) != 4 || projection["leaseId"] == nil || projection["workareaId"] == nil || projection["terminalResultId"] == nil || projection["expiresAt"] == nil {
					t.Errorf("projection=%#v", envelope["terminalWorkareaLease"])
				}
			}
		}
		if strings.HasSuffix(req.URL.Path, "/lock-refresh") {
			w.Header().Set("Content-Type", "application/json")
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
	r := newLeaseRunner(t, manager, poster, false)
	queued := QueuedWork{QueuedWork: queuedWorkBase("LEASE-LIFECYCLE"), WorkerID: "worker", PlatformURL: srv.URL, TerminalWorkareaLease: terminalLeaseRequest(), ResolvedProfile: ResolvedProfile{Provider: agent.ProviderStub}}
	queued.SessionID = runnerLeaseSessionID
	queued.Repository = bareRepo
	res, runErr := r.Run(context.Background(), queued)
	if runErr != nil {
		t.Fatal(runErr)
	}
	if res.TerminalWorkareaLease == nil || len(terminalBody) == 0 {
		t.Fatalf("result=%+v body=%q", res.TerminalWorkareaLease, terminalBody)
	}
	lease, err := manager.TerminalLease(res.TerminalWorkareaLease.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	if lease.TerminalStatus == nil || lease.TerminalStatus.DeliveryState != workarea.TerminalStatusDelivered {
		t.Fatalf("outbox=%+v", lease.TerminalStatus)
	}
	retainedBody, err := lease.TerminalStatus.Body()
	if err != nil || !bytes.Equal(retainedBody, terminalBody) {
		t.Fatalf("retained body differs err=%v", err)
	}
	claim, err := manager.ClaimTerminalLeaseExecution(context.Background(), workarea.ExecutionClaimSpec{
		LeaseID: lease.LeaseID, SessionID: lease.SessionID, TerminalResultID: lease.TerminalResultID,
		WorkareaID: lease.WorkareaID, InvocationID: runnerLeaseInvocationID, ClaimID: runnerLeaseClaimID,
	})
	if err != nil || claim.ClaimNowMS != claim.Claim.ClaimedAt.UnixMilli() {
		t.Fatalf("claim=%+v err=%v", claim, err)
	}
	outcome, err := manager.AcknowledgeTerminalResult(context.Background(), workarea.TerminalResultAcknowledgement{
		SchemaVersion: workarea.TerminalLeaseAcknowledgementSchemaV1, Acknowledged: true,
		InvocationID: runnerLeaseInvocationID, ClaimID: runnerLeaseClaimID, LeaseID: lease.LeaseID,
		SessionID: lease.SessionID, TerminalResultID: lease.TerminalResultID, WorkareaID: lease.WorkareaID,
	})
	if err != nil || outcome.Outcome != workarea.AcknowledgementApplied {
		t.Fatalf("outcome=%+v err=%v", outcome, err)
	}
	if _, err := manager.ReapExpiredTerminalLeases(context.Background(), 1, testlimit.Hang); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(lease.WorkareaPath); !os.IsNotExist(err) {
		t.Fatalf("released leaf still exists: %v", err)
	}
}

func TestRunOutboxReplaysByteIdenticallyAfterManagerRestart(t *testing.T) {
	bareRepo := makeBareRepo(t)
	wtParent := t.TempDir()
	manager, err := worktree.NewManager(worktree.Options{ParentDir: wtParent})
	if err != nil {
		t.Fatal(err)
	}
	var fail atomic.Bool
	fail.Store(true)
	var accepted []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/lock-refresh") {
			_, _ = w.Write([]byte(`{"refreshed":true}`))
			return
		}
		if strings.HasSuffix(req.URL.Path, "/status") {
			body, _ := ioReadAll(req)
			var envelope map[string]any
			_ = json.Unmarshal(body, &envelope)
			if envelope["status"] == "completed" && fail.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if envelope["status"] == "completed" {
				accepted = append([]byte(nil), body...)
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	poster, err := result.NewPoster(result.Options{PlatformURL: srv.URL, WorkerID: "worker", HTTPClient: srv.Client(), MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	r := newLeaseRunner(t, manager, poster, false)
	queued := QueuedWork{QueuedWork: queuedWorkBase("LEASE-REPLAY"), WorkerID: "worker", PlatformURL: srv.URL, TerminalWorkareaLease: terminalLeaseRequest(), ResolvedProfile: ResolvedProfile{Provider: agent.ProviderStub}}
	queued.SessionID = runnerLeaseSessionID
	queued.Repository = bareRepo
	res, _ := r.Run(context.Background(), queued)
	if res.TerminalWorkareaLease == nil {
		t.Fatal("lease projection missing")
	}
	pending, err := manager.TerminalLease(res.TerminalWorkareaLease.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	if pending.TerminalStatus.DeliveryState != workarea.TerminalStatusPending {
		t.Fatalf("delivery state=%s", pending.TerminalStatus.DeliveryState)
	}
	retained, _ := pending.TerminalStatus.Body()
	fail.Store(false)
	recovered, err := worktree.NewManager(worktree.Options{ParentDir: wtParent})
	if err != nil {
		t.Fatal(err)
	}
	considered, err := recovered.ReplayTerminalResults(context.Background(), 1, testlimit.Hang, poster.TerminalStatusSender(runnerLeaseSessionID))
	if err != nil || considered != 1 {
		t.Fatalf("considered=%d err=%v", considered, err)
	}
	if !bytes.Equal(retained, accepted) {
		t.Fatalf("replayed body changed\nretained=%s\naccepted=%s", retained, accepted)
	}
}

func TestRequestedLeaseSurvivesPreserveAlwaysAndArchivesOnRelease(t *testing.T) {
	bareRepo := makeBareRepo(t)
	wtParent := t.TempDir()
	var archived atomic.Bool
	manager, err := worktree.NewManager(worktree.Options{
		ParentDir: wtParent,
		ArchiveRoot: func(_ context.Context, spec worktree.ArchiveRootSpec) (*workarea.TerminalArchiveReference, error) {
			if _, err := os.Stat(spec.WorkareaRoot); err != nil {
				return nil, err
			}
			archived.Store(true)
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/lock-refresh") {
			_, _ = w.Write([]byte(`{"refreshed":true}`))
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	poster, _ := result.NewPoster(result.Options{PlatformURL: srv.URL, WorkerID: "worker", HTTPClient: srv.Client(), BaseDelay: 0})
	r := newLeaseRunner(t, manager, poster, true)
	queued := QueuedWork{QueuedWork: queuedWorkBase("LEASE-PRESERVE"), WorkerID: "worker", PlatformURL: srv.URL, TerminalWorkareaLease: terminalLeaseRequest(), ResolvedProfile: ResolvedProfile{Provider: agent.ProviderStub}}
	queued.SessionID = runnerLeaseSessionID
	queued.Repository = bareRepo
	res, err := r.Run(context.Background(), queued)
	if err != nil || res.TerminalWorkareaLease == nil {
		t.Fatalf("result=%+v err=%v", res, err)
	}
	lease, _ := manager.TerminalLease(res.TerminalWorkareaLease.LeaseID)
	if lease.ReleaseDisposition != "archive" {
		t.Fatalf("disposition=%q", lease.ReleaseDisposition)
	}
	claim, err := manager.ClaimTerminalLeaseExecution(context.Background(), workarea.ExecutionClaimSpec{
		LeaseID: lease.LeaseID, SessionID: lease.SessionID, TerminalResultID: lease.TerminalResultID,
		WorkareaID: lease.WorkareaID, InvocationID: runnerLeaseInvocationID, ClaimID: runnerLeaseClaimID,
	})
	if err != nil || claim == nil {
		t.Fatal(err)
	}
	_, _ = manager.AcknowledgeTerminalResult(context.Background(), workarea.TerminalResultAcknowledgement{
		SchemaVersion: workarea.TerminalLeaseAcknowledgementSchemaV1, Acknowledged: true,
		InvocationID: runnerLeaseInvocationID, ClaimID: runnerLeaseClaimID, LeaseID: lease.LeaseID,
		SessionID: lease.SessionID, TerminalResultID: lease.TerminalResultID, WorkareaID: lease.WorkareaID,
	})
	if _, err := manager.ReapExpiredTerminalLeases(context.Background(), 1, testlimit.Hang); err != nil {
		t.Fatal(err)
	}
	if !archived.Load() {
		t.Fatal("archive provider was not called")
	}
	if _, err := os.Stat(lease.WorkareaPath); !os.IsNotExist(err) {
		t.Fatalf("archived source generation still exists: %v", err)
	}
}

func TestRunPostsCommittedArchiveReferenceBesideLease(t *testing.T) {
	bareRepo := makeBareRepo(t)
	wtParent := t.TempDir()
	committedAt := time.Date(2026, 7, 18, 12, 30, 0, 123_000_000, time.UTC)
	manager, err := worktree.NewManager(worktree.Options{
		ParentDir: wtParent,
		ArchiveRoot: func(_ context.Context, spec worktree.ArchiveRootSpec) (*workarea.TerminalArchiveReference, error) {
			return &workarea.TerminalArchiveReference{
				SchemaVersion: workarea.TerminalArchiveReferenceSchemaV1, ArchiveID: spec.WorkareaID,
				ArchiveDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				SessionID:     spec.SessionID, WorkareaID: spec.WorkareaID,
				TerminalResultID: spec.TerminalResultID, CommittedAt: committedAt,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var statusBody map[string]any
	var statusRaw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/lock-refresh") {
			_, _ = w.Write([]byte(`{"refreshed":true}`))
			return
		}
		if strings.HasSuffix(req.URL.Path, "/status") {
			body, readErr := ioReadAll(req)
			if readErr != nil {
				t.Error(readErr)
			}
			var envelope map[string]any
			if err := json.Unmarshal(body, &envelope); err != nil {
				t.Error(err)
			}
			if envelope["status"] == "completed" {
				statusRaw = append([]byte(nil), body...)
				statusBody = envelope
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	poster, err := result.NewPoster(result.Options{PlatformURL: srv.URL, WorkerID: "worker", HTTPClient: srv.Client(), BaseDelay: 0})
	if err != nil {
		t.Fatal(err)
	}
	r := newLeaseRunner(t, manager, poster, true)
	queued := QueuedWork{QueuedWork: queuedWorkBase("LEASE-ARCHIVE-REF"), WorkerID: "worker", PlatformURL: srv.URL, TerminalWorkareaLease: terminalLeaseRequest(), ResolvedProfile: ResolvedProfile{Provider: agent.ProviderStub}}
	queued.SessionID = runnerLeaseSessionID
	queued.Repository = bareRepo
	res, runErr := r.Run(context.Background(), queued)
	if runErr != nil {
		t.Fatal(runErr)
	}
	if res.TerminalWorkareaLease == nil {
		t.Fatal("lease projection missing")
	}
	if len(statusRaw) == 0 {
		t.Fatal("no terminal status posted")
	}
	// The runner prepares the terminal body before the archive release
	// commits, so the first status post carries the lease alone: the
	// reference is never predicted.
	if _, present := statusBody["terminalArchiveReference"]; present {
		t.Fatalf("fresh-lease status predicted the archive reference: %s", statusRaw)
	}
	leaseBody, ok := statusBody["terminalWorkareaLease"].(map[string]any)
	if !ok || len(leaseBody) != 4 {
		t.Fatalf("lease projection changed: %#v", statusBody["terminalWorkareaLease"])
	}
	// The release commits the archive and records the durable binding on
	// the lease: the lifecycle-state replay surface carries it even though
	// the first status post could not.
	lease, err := manager.TerminalLease(res.TerminalWorkareaLease.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	if lease.ReleaseDisposition != "archive" {
		t.Fatalf("disposition=%q, want archive", lease.ReleaseDisposition)
	}
	claim, err := manager.ClaimTerminalLeaseExecution(context.Background(), workarea.ExecutionClaimSpec{
		LeaseID: lease.LeaseID, SessionID: lease.SessionID, TerminalResultID: lease.TerminalResultID,
		WorkareaID: lease.WorkareaID, InvocationID: runnerLeaseInvocationID, ClaimID: runnerLeaseClaimID,
	})
	if err != nil || claim == nil {
		t.Fatal(err)
	}
	if _, err := manager.AcknowledgeTerminalResult(context.Background(), workarea.TerminalResultAcknowledgement{
		SchemaVersion: workarea.TerminalLeaseAcknowledgementSchemaV1, Acknowledged: true,
		InvocationID: runnerLeaseInvocationID, ClaimID: runnerLeaseClaimID, LeaseID: lease.LeaseID,
		SessionID: lease.SessionID, TerminalResultID: lease.TerminalResultID, WorkareaID: lease.WorkareaID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ReapExpiredTerminalLeases(context.Background(), 1, testlimit.Hang); err != nil {
		t.Fatal(err)
	}
	released, err := manager.TerminalLease(lease.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	ref := released.ArchiveReference
	if ref == nil {
		t.Fatal("released lease carries no committed archive reference")
	}
	if ref.TerminalResultID != lease.TerminalResultID || ref.WorkareaID != lease.WorkareaID || ref.SessionID != runnerLeaseSessionID {
		t.Fatalf("released reference = %+v", ref)
	}
	// A resumed run replays the recorded reference beside the lease: the
	// producing caller is the durable lease record, not a prediction.
	committed, err := manager.CommittedArchiveReference(context.Background(), *released)
	if err != nil {
		t.Fatal(err)
	}
	if committed == nil || !committed.IdentityEqual(*ref) {
		t.Fatalf("committed replay = %+v, want %+v", committed, ref)
	}
	// The runner carries a recorded reference onto the terminal status body
	// beside the closed four-field lease. The second Run mints a fresh
	// terminal result identity (content-bound), so it cannot replay the
	// first run's lease record; instead, emulate the resumed-run producer
	// directly: the durable lease record replays through
	// CommittedArchiveReference, and the poster carries a recorded
	// reference beside the closed lease on the production status path.
	// The runner's own carry (lease.ArchiveReference at acquire time) is
	// pinned by TestAcquireReplayPreservesRecordedReference at the store
	// level: idempotent re-acquire replays the recorded binding the carry
	// observes.
	statusBody = nil
	statusRaw = nil
	replayProjection := released.Descriptor().Projection()
	replayedPosterBody, replayErr := poster.PrepareTerminalStatusBodyWithOptions(context.Background(), runnerLeaseSessionID, agent.Result{Status: "completed", Summary: "done"}, result.PostOptions{
		TerminalWorkareaLease: &replayProjection, TerminalArchiveReference: ref,
	})
	if replayErr != nil {
		t.Fatal(replayErr)
	}
	var replayed map[string]any
	if err := json.Unmarshal(replayedPosterBody, &replayed); err != nil {
		t.Fatal(err)
	}
	if _, present := replayed["terminalArchiveReference"]; !present {
		t.Fatalf("replayed status omits the committed reference: %s", replayedPosterBody)
	}
	if leaseBody, ok := replayed["terminalWorkareaLease"].(map[string]any); !ok || len(leaseBody) != 4 {
		t.Fatalf("replayed lease projection changed: %#v", replayed["terminalWorkareaLease"])
	}
}

func newLeaseRunner(t *testing.T, manager *worktree.Manager, poster *result.Poster, preserveAlways bool) *Runner {
	t.Helper()
	registry := NewRegistry()
	provider, _ := stub.New()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	r, err := New(Options{
		Registry: registry, WorktreeManager: manager, Poster: poster, PreserveWorktreeAlways: preserveAlways,
		SkipBackstop: true, SkipSteering: true, SkipPostSession: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func ioReadAll(req *http.Request) ([]byte, error) {
	var buffer bytes.Buffer
	if _, err := buffer.ReadFrom(req.Body); err != nil {
		_ = req.Body.Close()
		return nil, fmt.Errorf("read request body: %w", err)
	}
	if err := req.Body.Close(); err != nil {
		return nil, fmt.Errorf("close request body: %w", err)
	}
	return buffer.Bytes(), nil
}

// sessionRootStubProvider attests the session-root workarea protocol (plus
// the read-only enforcement the fixture declaration needs) while delegating
// every other behaviour to the scripted stub. The stub alone never attests
// multi-repository protocols, so without this wrapper a declared session
// cannot provision and the resumed-run path below cannot be exercised.
type sessionRootStubProvider struct {
	agent.Provider
}

func (s sessionRootStubProvider) Manifest() agent.HarnessManifest {
	manifest := s.Provider.(agent.HarnessProvider).Manifest()
	manifest.Caps.MultiRepositoryWorkareaProtocols = []string{string(workarea.ProtocolSessionRootV1)}
	manifest.Caps.RepositoryAuthorityEnforcement = string(workarea.RepositoryAuthorityIsolatedReadOnlyV1)
	manifest.Caps.SupportsReadOnlySelectedCWD = true
	return manifest
}

func TestResumedRunCarriesRecordedArchiveReference(t *testing.T) {
	bareRepo := makeBareRepo(t)
	wtParent := t.TempDir()
	leaseDir := t.TempDir()
	store, err := workarea.NewLeaseStore(workarea.StoreOptions{Dir: leaseDir})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := worktree.NewManager(worktree.Options{
		ParentDir: wtParent, LeaseStore: store,
		ArchiveRoot: func(_ context.Context, _ worktree.ArchiveRootSpec) (*workarea.TerminalArchiveReference, error) {
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/lock-refresh") {
			_, _ = w.Write([]byte(`{"refreshed":true}`))
			return
		}
		if strings.HasSuffix(req.URL.Path, "/status") {
			body, readErr := ioReadAll(req)
			if readErr != nil {
				t.Error(readErr)
			}
			var envelope map[string]any
			if err := json.Unmarshal(body, &envelope); err != nil {
				t.Error(err)
			}
			if envelope["status"] == "completed" {
				bodies = append(bodies, envelope)
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	// A single read-only repository keeps the completion contract satisfied
	// (no mutable repository owes a pull request) while still exercising
	// the session-root provision, acquire and re-entry path.
	declaration := &workarea.RepositoryDeclarationV1{
		Protocol: workarea.ProtocolSessionRootV1,
		Repositories: []workarea.DeclaredRepositoryV1{{
			Source: workarea.RepositorySource{Repository: bareRepo},
			Name:   "primary", Role: workarea.RepositoryRolePrimary, Authority: workarea.RepositoryReadOnly,
		}},
	}
	// Preparation time is part of the lease identity. Keep it independent
	// of how long either checkout takes on this host.
	now := time.Now()
	newResumedRunner := func() *Runner {
		poster, err := result.NewPoster(result.Options{PlatformURL: srv.URL, WorkerID: "worker", HTTPClient: srv.Client(), BaseDelay: 0})
		if err != nil {
			t.Fatal(err)
		}
		registry := NewRegistry()
		stubProvider, _ := stub.New(stub.WithSessionIDFunc(func() string { return "stub-session-fixed" }))
		if err := registry.Register(sessionRootStubProvider{Provider: stubProvider}); err != nil {
			t.Fatal(err)
		}
		runner, err := New(Options{
			Now:      func() time.Time { return now },
			Registry: registry, WorktreeManager: manager, Poster: poster, PreserveWorktreeAlways: true,
			SkipBackstop: true, SkipSteering: true, SkipPostSession: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return runner
	}
	queuedWork := func(withLease bool) QueuedWork {
		queued := QueuedWork{QueuedWork: queuedWorkBase("LEASE-RESUMED-REF"), WorkerID: "worker", PlatformURL: srv.URL, ResolvedProfile: ResolvedProfile{Provider: agent.ProviderStub}}
		if withLease {
			queued.TerminalWorkareaLease = terminalLeaseRequest()
		}
		queued.SessionID = runnerLeaseSessionID
		queued.Repository = bareRepo
		queued.RepositoryDeclaration = declaration
		return queued
	}
	// Observe the exact terminal result with a first run that requests no
	// lease: it tears down cleanly and keeps no lease state, but fixes the
	// content-bound terminal result identity the resumed acquire must replay.
	// The stub provider session is fixed so both runs produce byte-identical
	// results; the assertion below fails loudly if that ever changes.
	observed, err := newResumedRunner().Run(context.Background(), queuedWork(false))
	if err != nil || observed.Status != "completed" {
		t.Fatalf("observed run status=%s err=%v", observed.Status, err)
	}
	observedRaw, _ := json.Marshal(observed.Result)
	terminalResultID, err := stableTerminalResultID(runnerLeaseSessionID, observed.Result)
	if err != nil {
		t.Fatal(err)
	}
	bodies = nil
	// Record the committed reference against the observed identity before
	// the resumed run: the lease carries the reference but no terminal
	// status yet, exactly the state a resumed attempt must carry forward.
	policy, err := terminalLeaseRequest().Policy()
	if err != nil {
		t.Fatal(err)
	}
	lease, err := manager.AcquireTerminalLease(context.Background(), workarea.AcquireSpec{
		SessionID: runnerLeaseSessionID, TerminalResultID: terminalResultID, Policy: policy,
		ReleaseRequested: true, ReleaseDisposition: "archive",
	})
	if err != nil {
		t.Fatalf("acquire recorded lease: %v", err)
	}
	reference := workarea.TerminalArchiveReference{
		SchemaVersion: workarea.TerminalArchiveReferenceSchemaV1, ArchiveID: lease.WorkareaID,
		ArchiveDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SessionID:     lease.SessionID, WorkareaID: lease.WorkareaID,
		TerminalResultID: lease.TerminalResultID, CommittedAt: time.Date(2026, 7, 18, 12, 30, 0, 123_000_000, time.UTC),
	}
	if _, err := manager.RecordArchiveReference(context.Background(), lease.LeaseID, reference); err != nil {
		t.Fatalf("record archive reference: %v", err)
	}
	// The durable lease record (with the reference) outlives the derived
	// actionable index — the pre-reconcile crash window — so the resumed
	// provision re-enters the retained generation while acquire replays the
	// recorded reference instead of refusing the workarea as leased.
	if err := os.Remove(filepath.Join(leaseDir, "actionable", lease.LeaseID+".json")); err != nil {
		t.Fatalf("remove actionable marker: %v", err)
	}
	// The resumed run through Runner.Run must carry the recorded reference
	// onto both the terminal result and the prepared status body beside the
	// closed four-field lease projection.
	resumed, err := newResumedRunner().Run(context.Background(), queuedWork(true))
	if err != nil || resumed.Status != "completed" {
		t.Fatalf("resumed run status=%s err=%v", resumed.Status, err)
	}
	resumedRaw, _ := json.Marshal(resumed.Result)
	if string(resumedRaw) != string(observedRaw) {
		t.Fatalf("resumed result changed: was %s, now %s", observedRaw, resumedRaw)
	}
	if resumed.TerminalWorkareaLease == nil || resumed.TerminalWorkareaLease.LeaseID != lease.LeaseID {
		t.Fatalf("resumed run did not replay the recorded lease: %+v", resumed.TerminalWorkareaLease)
	}
	if resumed.TerminalArchiveReference == nil || !resumed.TerminalArchiveReference.IdentityEqual(reference) {
		t.Fatalf("resumed run dropped the recorded reference: %+v", resumed.TerminalArchiveReference)
	}
	if len(bodies) != 1 {
		t.Fatalf("resumed run posted %d completed status bodies, want 1", len(bodies))
	}
	posted, ok := bodies[0]["terminalArchiveReference"].(map[string]any)
	if !ok {
		t.Fatalf("resumed status omits the committed reference: %#v", bodies[0]["terminalArchiveReference"])
	}
	for field, want := range map[string]string{
		"archiveId": reference.ArchiveID, "archiveDigest": reference.ArchiveDigest,
		"sessionId": reference.SessionID, "workareaId": reference.WorkareaID,
		"terminalResultId": reference.TerminalResultID,
	} {
		if posted[field] != want {
			t.Fatalf("posted reference %s = %#v, want %q", field, posted[field], want)
		}
	}
	if leaseBody, ok := bodies[0]["terminalWorkareaLease"].(map[string]any); !ok || len(leaseBody) != 4 {
		t.Fatalf("resumed lease projection changed: %#v", bodies[0]["terminalWorkareaLease"])
	}
}
