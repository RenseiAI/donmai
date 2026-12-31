package runner

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// proxyCall captures a single POST to /api/issue-tracker-proxy so
// tests can assert the wire shape (method, args).
type proxyCall struct {
	Method string
	Args   []any
}

// stubProxyServer stands up an httptest.Server that records every
// /api/issue-tracker-proxy POST and responds 200 OK with the standard
// success envelope. Other endpoints respond with the no-op completion/
// status/lock-refresh envelope so the runner's result.Poster.Post call
// continues to work alongside the new UpdateIssueStatus flow.
//
// Returns the server, a mutex-guarded slice of captured proxy calls,
// and a teardown func.
func stubProxyServer(t *testing.T) (*httptest.Server, *[]proxyCall, *sync.Mutex) {
	t.Helper()
	var (
		mu    sync.Mutex
		calls []proxyCall
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Capture proxy calls for assertions.
		if strings.Contains(r.URL.Path, "/api/issue-tracker-proxy") {
			body, _ := io.ReadAll(r.Body)
			_ = r.Body.Close()
			var req struct {
				Method string `json:"method"`
				Args   []any  `json:"args"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				t.Errorf("decode proxy request: %v (body=%q)", err, body)
			}
			mu.Lock()
			calls = append(calls, proxyCall{Method: req.Method, Args: req.Args})
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
			return
		}
		// All other endpoints — completion, status, lock-refresh —
		// return the no-op envelope.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"refreshed":true,"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &mu
}

// makePostSessionRunner returns a minimal Runner wired to the stub
// proxy server. Used by post-session tests; does NOT include a
// real worktree manager (the post-session block doesn't touch the
// worktree).
func makePostSessionRunner(t *testing.T, srv *httptest.Server) *Runner {
	t.Helper()
	wtParent := t.TempDir()
	wtm, err := worktree.NewManager(worktree.Options{ParentDir: wtParent})
	if err != nil {
		t.Fatalf("worktree.NewManager: %v", err)
	}
	poster, err := result.NewPoster(result.Options{
		PlatformURL: srv.URL,
		WorkerID:    "wkr-post",
		AuthToken:   "tok-post",
		HTTPClient:  srv.Client(),
		BaseDelay:   1, // 1ns — effectively no sleep between retries
	})
	if err != nil {
		t.Fatalf("result.NewPoster: %v", err)
	}
	r, err := New(Options{
		Registry:        NewRegistry(),
		WorktreeManager: wtm,
		Poster:          poster,
		HTTPClient:      srv.Client(),
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return r
}

// TestRunPostSession_PassedTransitionsToFinished is the integration
// test for the post-session-transition happy path: a development session emits
// WORK_RESULT:passed and the runner POSTs updateIssueStatus("Finished")
// to the platform's issue-tracker proxy.
func TestRunPostSession_PassedTransitionsToFinished(t *testing.T) {
	srv, calls, mu := stubProxyServer(t)
	r := makePostSessionRunner(t, srv)

	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("REN-PS-PASS"),
		WorkerID:    "wkr-post",
		AuthToken:   "tok-post",
		PlatformURL: srv.URL,
	}
	qw.WorkType = WorkTypeDevelopmentStr
	qw.IssueID = "issue-uuid-abc"

	res := &Result{}
	res.Status = "completed"
	res.WorkResult = "passed"

	r.runPostSession(context.Background(), qw, res)

	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 1 {
		t.Fatalf("expected 1 proxy call; got %d (%v)", len(*calls), *calls)
	}
	c := (*calls)[0]
	if c.Method != "updateIssueStatus" {
		t.Errorf("Method = %q; want updateIssueStatus", c.Method)
	}
	if len(c.Args) != 2 || c.Args[0] != "issue-uuid-abc" || c.Args[1] != "Finished" {
		t.Errorf("Args = %v; want [issue-uuid-abc Finished]", c.Args)
	}
	if res.LinearStatusTransition == nil {
		t.Fatal("LinearStatusTransition not set on result")
	}
	if !res.LinearStatusTransition.Succeeded {
		t.Errorf("Succeeded = false; want true (err=%q)", res.LinearStatusTransition.Error)
	}
	if res.LinearStatusTransition.TargetStatus != "Finished" {
		t.Errorf("TargetStatus = %q; want Finished", res.LinearStatusTransition.TargetStatus)
	}
	if len(res.PostSessionWarnings) != 0 {
		t.Errorf("PostSessionWarnings = %v; want none", res.PostSessionWarnings)
	}
}

// TestRunPostSession_FailedQATransitionsToRejected covers the QA fail
// branch — emits updateIssueStatus("Rejected").
func TestRunPostSession_FailedQATransitionsToRejected(t *testing.T) {
	srv, calls, mu := stubProxyServer(t)
	r := makePostSessionRunner(t, srv)

	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("REN-PS-FAIL"),
		WorkerID:    "wkr-post",
		AuthToken:   "tok-post",
		PlatformURL: srv.URL,
	}
	qw.WorkType = WorkTypeQAStr
	qw.IssueID = "issue-uuid-qa"

	res := &Result{}
	res.Status = "completed"
	res.WorkResult = "failed"

	r.runPostSession(context.Background(), qw, res)

	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 1 {
		t.Fatalf("expected 1 proxy call; got %d", len(*calls))
	}
	c := (*calls)[0]
	if c.Method != "updateIssueStatus" || c.Args[1] != "Rejected" {
		t.Errorf("got Method=%s Args=%v; want updateIssueStatus [issue Rejected]", c.Method, c.Args)
	}
}

// TestRunPostSession_UnknownPostsDiagnosticComment covers the
// regression-test acceptance criterion: a result-sensitive type that
// completes without a WORK_RESULT marker triggers the createComment
// proxy call (NOT updateIssueStatus).
func TestRunPostSession_UnknownPostsDiagnosticComment(t *testing.T) {
	srv, calls, mu := stubProxyServer(t)
	r := makePostSessionRunner(t, srv)

	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("REN-PS-UNKNOWN"),
		WorkerID:    "wkr-post",
		AuthToken:   "tok-post",
		PlatformURL: srv.URL,
	}
	qw.WorkType = WorkTypeDevelopmentStr
	qw.IssueID = "issue-uuid-unk"

	res := &Result{}
	res.Status = "completed"
	res.WorkResult = "" // no marker — unknown branch

	r.runPostSession(context.Background(), qw, res)

	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 1 {
		t.Fatalf("expected 1 proxy call; got %d (%v)", len(*calls), *calls)
	}
	c := (*calls)[0]
	if c.Method != "createComment" {
		t.Errorf("Method = %q; want createComment", c.Method)
	}
	if len(c.Args) != 2 || c.Args[0] != "issue-uuid-unk" {
		t.Errorf("Args = %v; want [issue-uuid-unk <body>]", c.Args)
	}
	body, _ := c.Args[1].(string)
	if !strings.Contains(body, "WORK_RESULT:passed") {
		t.Errorf("body missing WORK_RESULT:passed mention; got %q", body)
	}
	if !strings.Contains(body, "WORK_RESULT:failed") {
		t.Errorf("body missing WORK_RESULT:failed mention; got %q", body)
	}
	if res.LinearStatusTransition == nil {
		t.Fatal("LinearStatusTransition not set")
	}
	if !res.LinearStatusTransition.DiagnosticPosted {
		t.Errorf("DiagnosticPosted = false; want true")
	}
	if res.LinearStatusTransition.Reason != "unknown" {
		t.Errorf("Reason = %q; want unknown", res.LinearStatusTransition.Reason)
	}
}

// TestRunPostSession_AcceptancePassedNoMQTransitions covers the
// non-deferred acceptance path: with no merge-queue adapter, a passing
// acceptance immediately transitions Delivered → Accepted.
func TestRunPostSession_AcceptancePassedNoMQTransitions(t *testing.T) {
	srv, calls, mu := stubProxyServer(t)
	r := makePostSessionRunner(t, srv)

	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("REN-PS-AC"),
		WorkerID:    "wkr-post",
		AuthToken:   "tok-post",
		PlatformURL: srv.URL,
	}
	qw.WorkType = WorkTypeAcceptance
	qw.IssueID = "issue-uuid-acc"

	res := &Result{}
	res.Status = "completed"
	res.WorkResult = "passed"

	r.runPostSession(context.Background(), qw, res)

	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 1 {
		t.Fatalf("expected 1 proxy call; got %d", len(*calls))
	}
	c := (*calls)[0]
	if c.Args[1] != "Accepted" {
		t.Errorf("targetStatus = %v; want Accepted", c.Args[1])
	}
}

// TestRunPostSession_AcceptancePassedMergeQueueDefers covers the
// deterministic-landing (FD-3) capability gate: when the daemon advertises the
// merge-queue capability, a passing acceptance session DEFERS its
// Delivered→Accepted promotion to the merge worker — so NO direct issue
// transition fires (the platform/merge-queue owns the landing).
func TestRunPostSession_AcceptancePassedMergeQueueDefers(t *testing.T) {
	srv, calls, mu := stubProxyServer(t)
	r := makePostSessionRunner(t, srv)

	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("REN-PS-MQ"),
		WorkerID:    "wkr-post",
		AuthToken:   "tok-post",
		PlatformURL: srv.URL,
		// Daemon advertises a merge-queue adapter for this session.
		Capabilities: map[string]bool{CapabilityMergeQueue: true},
	}
	qw.WorkType = WorkTypeAcceptance
	qw.IssueID = "issue-uuid-mq"

	res := &Result{}
	res.Status = "completed"
	res.WorkResult = "passed"

	r.runPostSession(context.Background(), qw, res)

	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 0 {
		t.Fatalf("expected 0 proxy calls (deferred to merge queue); got %d", len(*calls))
	}
	tr := res.LinearStatusTransition
	if tr == nil {
		t.Fatal("expected a LinearStatusTransition; got nil")
	}
	if tr.Attempted {
		t.Errorf("expected Attempted=false (deferred); got true")
	}
	if tr.Reason != "deferred-merge-queue" {
		t.Errorf("Reason = %q; want deferred-merge-queue", tr.Reason)
	}
}

// TestRunPostSession_AcceptancePassedMergeQueueFalseTransitions covers the
// mixed-version-safe default: a merge-queue capability explicitly false (or
// absent) means acceptance transitions directly, identical to a daemon that
// predates capability advertising.
func TestRunPostSession_AcceptancePassedMergeQueueFalseTransitions(t *testing.T) {
	srv, calls, mu := stubProxyServer(t)
	r := makePostSessionRunner(t, srv)

	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("REN-PS-MQF"),
		WorkerID:    "wkr-post",
		AuthToken:   "tok-post",
		PlatformURL: srv.URL,
		// Capability present but false — must behave exactly like absent.
		Capabilities: map[string]bool{CapabilityMergeQueue: false},
	}
	qw.WorkType = WorkTypeAcceptance
	qw.IssueID = "issue-uuid-mqf"

	res := &Result{}
	res.Status = "completed"
	res.WorkResult = "passed"

	r.runPostSession(context.Background(), qw, res)

	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 1 {
		t.Fatalf("expected 1 proxy call (direct transition); got %d", len(*calls))
	}
	if (*calls)[0].Args[1] != "Accepted" {
		t.Errorf("targetStatus = %v; want Accepted", (*calls)[0].Args[1])
	}
}

// TestQueuedWork_hasCapability pins the mixed-version-safe default: a nil map
// and a missing key both read false; only a present-and-true key reads true.
func TestQueuedWork_hasCapability(t *testing.T) {
	tests := []struct {
		name string
		caps map[string]bool
		key  string
		want bool
	}{
		{"nil map", nil, CapabilityMergeQueue, false},
		{"missing key", map[string]bool{"other": true}, CapabilityMergeQueue, false},
		{"present false", map[string]bool{CapabilityMergeQueue: false}, CapabilityMergeQueue, false},
		{"present true", map[string]bool{CapabilityMergeQueue: true}, CapabilityMergeQueue, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			qw := QueuedWork{Capabilities: tc.caps}
			if got := qw.hasCapability(tc.key); got != tc.want {
				t.Errorf("hasCapability(%q) = %v; want %v", tc.key, got, tc.want)
			}
		})
	}
}

func TestQueuedWork_executionEventIngestCapabilityIsExplicit(t *testing.T) {
	withCapability := QueuedWork{Capabilities: map[string]bool{CapabilityExecutionEventIngest: true}}
	if !withCapability.hasCapability(CapabilityExecutionEventIngest) {
		t.Fatal("execution-event-ingest capability should be enabled only when explicitly true")
	}
	withoutCapability := QueuedWork{}
	if withoutCapability.hasCapability(CapabilityExecutionEventIngest) {
		t.Fatal("execution-event-ingest capability must default to disabled")
	}
}

// TestRunPostSession_NonResultSensitive_PromotesOnComplete covers the
// research/refinement fast-path: completion alone triggers the
// configured status transition (when one exists).
func TestRunPostSession_NonResultSensitive_PromotesOnComplete(t *testing.T) {
	srv, calls, mu := stubProxyServer(t)
	r := makePostSessionRunner(t, srv)

	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("REN-PS-REF"),
		WorkerID:    "wkr-post",
		AuthToken:   "tok-post",
		PlatformURL: srv.URL,
	}
	qw.WorkType = WorkTypeRefinement // → Backlog on complete
	qw.IssueID = "issue-uuid-ref"

	res := &Result{}
	res.Status = "completed"
	// No WORK_RESULT — non-sensitive, should still transition.
	res.WorkResult = ""

	r.runPostSession(context.Background(), qw, res)

	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 1 {
		t.Fatalf("expected 1 proxy call; got %d", len(*calls))
	}
	c := (*calls)[0]
	if c.Args[1] != "Backlog" {
		t.Errorf("targetStatus = %v; want Backlog", c.Args[1])
	}
}

// TestRunPostSession_NoMappingNoCall covers the silent path — research
// completion has no mapping, so no proxy call should fire.
func TestRunPostSession_NoMappingNoCall(t *testing.T) {
	srv, calls, mu := stubProxyServer(t)
	r := makePostSessionRunner(t, srv)

	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("REN-PS-RES"),
		WorkerID:    "wkr-post",
		AuthToken:   "tok-post",
		PlatformURL: srv.URL,
	}
	qw.WorkType = WorkTypeResearch
	qw.IssueID = "issue-uuid-res"

	res := &Result{}
	res.Status = "completed"

	r.runPostSession(context.Background(), qw, res)

	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 0 {
		t.Errorf("expected 0 proxy calls; got %d (%v)", len(*calls), *calls)
	}
	if res.LinearStatusTransition == nil {
		t.Fatal("LinearStatusTransition not set")
	}
	if res.LinearStatusTransition.Reason != "no-mapping" {
		t.Errorf("Reason = %q; want no-mapping", res.LinearStatusTransition.Reason)
	}
}

// TestRunPostSession_TransitionFailureSurfaceWarning covers the
// "transition failed" path: the proxy returns 500, the runner records
// a PostSessionWarnings entry, and the session's terminal Status
// remains unchanged (the failure is observability-only).
func TestRunPostSession_TransitionFailureSurfaceWarning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/api/issue-tracker-proxy") {
			http.Error(w, `{"success":false,"error":{"code":"INTERNAL","message":"boom","retryable":false}}`, 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"refreshed":true,"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	r := makePostSessionRunner(t, srv)

	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("REN-PS-ERR"),
		WorkerID:    "wkr-post",
		AuthToken:   "tok-post",
		PlatformURL: srv.URL,
	}
	qw.WorkType = WorkTypeDevelopmentStr
	qw.IssueID = "issue-uuid-err"

	res := &Result{}
	res.Status = "completed"
	res.WorkResult = "passed"

	r.runPostSession(context.Background(), qw, res)

	if res.LinearStatusTransition == nil {
		t.Fatal("LinearStatusTransition not set")
	}
	if res.LinearStatusTransition.Succeeded {
		t.Errorf("Succeeded = true; want false")
	}
	if !res.LinearStatusTransition.Attempted {
		t.Errorf("Attempted = false; want true")
	}
	if len(res.PostSessionWarnings) == 0 {
		t.Errorf("expected at least 1 PostSessionWarnings entry; got 0")
	}
	// Critical invariant: the session's terminal Status is NOT changed
	// by a failed transition — the post-session block is best-effort.
	if res.Status != "completed" {
		t.Errorf("Status = %q; want completed (transition failure must NOT change session status)", res.Status)
	}
}

// TestRunPostSession_NoIssueIDSkips guards the early-exit at the
// runner.runLoop call site: when QueuedWork carries no IssueID (e.g.
// governor work types without a Linear-side row), the post-session
// block is not invoked. We assert by calling the function with
// IssueID empty and confirming no proxy traffic.
func TestRunPostSession_NoIssueIDSkips(t *testing.T) {
	srv, calls, mu := stubProxyServer(t)
	r := makePostSessionRunner(t, srv)

	// Note: the early-exit check lives in runLoop — runPostSession
	// itself doesn't gate on IssueID. We therefore exercise the gate
	// by setting up the conditions and calling runPostSession with an
	// empty IssueID; the proxy call should fail with the "issueID is
	// required" error rather than silently sending a bad request to
	// the platform. PostSessionWarnings captures the failure.
	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("REN-PS-NOID"),
		WorkerID:    "wkr-post",
		AuthToken:   "tok-post",
		PlatformURL: srv.URL,
	}
	qw.WorkType = WorkTypeDevelopmentStr
	qw.IssueID = ""

	res := &Result{}
	res.Status = "completed"
	res.WorkResult = "passed"

	r.runPostSession(context.Background(), qw, res)

	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 0 {
		t.Errorf("expected 0 proxy calls (empty IssueID); got %d", len(*calls))
	}
	if len(res.PostSessionWarnings) == 0 {
		t.Errorf("expected validation warning; got 0")
	}
}

// TestRunPostSession_ProviderErrorDefersFailureTransition covers the
// retry-eligible path end to end through the production entry point:
// opted-in work that fails on a provider error with zero tool calls makes
// no tracker call and records the deferral on the terminal result.
func TestRunPostSession_ProviderErrorDefersFailureTransition(t *testing.T) {
	srv, calls, mu := stubProxyServer(t)
	r := makePostSessionRunner(t, srv)

	qw := QueuedWork{
		QueuedWork:             queuedWorkBase("REN-PS-DEFER"),
		WorkerID:               "wkr-post",
		AuthToken:              "tok-post",
		PlatformURL:            srv.URL,
		DeferFailureTransition: true,
	}
	qw.WorkType = WorkTypeQAStr
	qw.IssueID = "issue-uuid-defer"

	res := &Result{}
	res.Status = "failed"
	res.FailureMode = FailureProviderError

	r.runPostSession(context.Background(), qw, res)

	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 0 {
		t.Fatalf("expected 0 proxy calls (deferred failure transition); got %d (%v)", len(*calls), *calls)
	}
	tr := res.LinearStatusTransition
	if tr == nil {
		t.Fatal("expected a LinearStatusTransition; got nil")
	}
	if tr.Attempted {
		t.Errorf("Attempted = true; want false (deferred)")
	}
	if tr.Succeeded {
		t.Errorf("Succeeded = true; want false (deferred)")
	}
	if tr.Reason != "deferred-provider-error" {
		t.Errorf("Reason = %q; want deferred-provider-error", tr.Reason)
	}
	if tr.TargetStatus != "Rejected" {
		t.Errorf("TargetStatus = %q; want Rejected (recorded for a later re-dispatch)", tr.TargetStatus)
	}
}

// TestRunPostSession_ProviderErrorWithoutFlagTransitions covers the
// unchanged path: without the opt-in, the same provider-error failure
// still transitions the issue to its failure status.
func TestRunPostSession_ProviderErrorWithoutFlagTransitions(t *testing.T) {
	srv, calls, mu := stubProxyServer(t)
	r := makePostSessionRunner(t, srv)

	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("REN-PS-NODEFER"),
		WorkerID:    "wkr-post",
		AuthToken:   "tok-post",
		PlatformURL: srv.URL,
	}
	qw.WorkType = WorkTypeQAStr
	qw.IssueID = "issue-uuid-nodefer"

	res := &Result{}
	res.Status = "failed"
	res.FailureMode = FailureProviderError

	r.runPostSession(context.Background(), qw, res)

	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 1 {
		t.Fatalf("expected 1 proxy call; got %d", len(*calls))
	}
	c := (*calls)[0]
	if c.Method != "updateIssueStatus" || c.Args[1] != "Rejected" {
		t.Errorf("got Method=%s Args=%v; want updateIssueStatus [issue Rejected]", c.Method, c.Args)
	}
}

// TestRunPostSession_ProviderErrorWithToolCallsTransitions covers the
// side-effect guard: opted-in work that made a tool call keeps the prior
// behaviour even on a provider-error failure.
func TestRunPostSession_ProviderErrorWithToolCallsTransitions(t *testing.T) {
	srv, calls, mu := stubProxyServer(t)
	r := makePostSessionRunner(t, srv)

	qw := QueuedWork{
		QueuedWork:             queuedWorkBase("REN-PS-CALLS"),
		WorkerID:               "wkr-post",
		AuthToken:              "tok-post",
		PlatformURL:            srv.URL,
		DeferFailureTransition: true,
	}
	qw.WorkType = WorkTypeQAStr
	qw.IssueID = "issue-uuid-calls"

	res := &Result{}
	res.Status = "failed"
	res.FailureMode = FailureProviderError
	res.ToolCalls = 1

	r.runPostSession(context.Background(), qw, res)

	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 1 {
		t.Fatalf("expected 1 proxy call (tool call ran, no deferral); got %d", len(*calls))
	}
	if res.LinearStatusTransition == nil || res.LinearStatusTransition.Reason != "agent-failed" {
		t.Errorf("Reason = %v; want agent-failed", res.LinearStatusTransition)
	}
}

// TestRunPostSession_ProviderErrorOptedInWithoutTransitionKeepsReason pins
// the ShouldTransition guard on the deferral branch: an opted-in
// provider-error failure on a work type whose decision carries no transition
// (development has no failure-side target) keeps its original reason instead
// of being relabelled as a deferral.
func TestRunPostSession_ProviderErrorOptedInWithoutTransitionKeepsReason(t *testing.T) {
	srv, calls, mu := stubProxyServer(t)
	r := makePostSessionRunner(t, srv)

	qw := QueuedWork{
		QueuedWork:             queuedWorkBase("REN-PS-NOTRANS"),
		WorkerID:               "wkr-post",
		AuthToken:              "tok-post",
		PlatformURL:            srv.URL,
		DeferFailureTransition: true,
	}
	qw.WorkType = WorkTypeDevelopmentStr
	qw.IssueID = "issue-uuid-notrans"

	res := &Result{}
	res.Status = "failed"
	res.FailureMode = FailureProviderError

	r.runPostSession(context.Background(), qw, res)

	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 0 {
		t.Fatalf("expected 0 proxy calls (no mapping, no deferral); got %d (%v)", len(*calls), *calls)
	}
	tr := res.LinearStatusTransition
	if tr == nil {
		t.Fatal("expected a LinearStatusTransition; got nil")
	}
	if tr.Attempted {
		t.Errorf("Attempted = true; want false (no mapping)")
	}
	if tr.Reason != "no-mapping" {
		t.Errorf("Reason = %q; want no-mapping (the deferral must not relabel a no-transition decision)", tr.Reason)
	}
}

// deferStallProvider replays the stall-then-provider-error shape the session
// counter must survive: the first turn makes a tool call and then stalls
// (silence after its tool result), and the resumed turn fails on a provider
// error with no tool call. It drives the PRODUCTION entry point (Runner.Run),
// not a helper.
type deferStallProvider struct {
	agent.HarnessProvider
	resumes atomic.Int32
}

func (p *deferStallProvider) Spawn(_ context.Context, _ agent.Spec) (agent.Handle, error) {
	h := &deferStallHandle{events: make(chan agent.Event, 64)}
	h.events <- agent.InitEvent{SessionID: "defer-stall-session"}
	h.events <- agent.ToolUseEvent{ToolName: "bash", ToolUseID: "call-1", Input: map[string]any{"command": "go test ./..."}}
	h.events <- agent.ToolResultEvent{ToolName: "bash", ToolUseID: "call-1", Content: "ok"}
	// Then silence: the post-tool model request never answers, so the stall
	// detector fires and the runner resumes the turn.
	return h, nil
}

func (p *deferStallProvider) Resume(_ context.Context, sessionID string, _ agent.Spec) (agent.Handle, error) {
	if sessionID == "" {
		return nil, agent.ErrSessionNotFound
	}
	p.resumes.Add(1)
	h := &deferStallHandle{events: make(chan agent.Event, 64)}
	h.events <- agent.InitEvent{SessionID: "defer-stall-session"}
	// No tool call on the resumed turn: the provider fails at once.
	h.events <- agent.ErrorEvent{Message: "overloaded_error: upstream 529"}
	close(h.events)
	return h, nil
}

type deferStallHandle struct {
	events chan agent.Event
}

func (h *deferStallHandle) SessionID() string          { return "defer-stall-session" }
func (h *deferStallHandle) Events() <-chan agent.Event { return h.events }
func (h *deferStallHandle) Inject(_ context.Context, _ string) error {
	return agent.ErrUnsupported
}
func (h *deferStallHandle) Stop(_ context.Context) error { return nil }

// TestRun_DeferFailureTransitionStallToolCallPreventsDeferral pins the
// session counter the deferral reads: a tool call that ran in a stalled
// attempt still counts (res.ToolCalls covers every stream, stall-retry
// attempts included), so an opted-in provider-error failure after that tool
// call keeps the failure-side transition. A parallel counter fed only from
// the returned observation would read zero here and wrongly defer.
func TestRun_DeferFailureTransitionStallToolCallPreventsDeferral(t *testing.T) {
	srv, calls, mu := stubProxyServer(t)

	base, err := stub.New()
	if err != nil {
		t.Fatalf("stub.New: %v", err)
	}
	harness, ok := base.(agent.HarnessProvider)
	if !ok {
		t.Fatal("stub provider is not a HarnessProvider")
	}
	provider := &deferStallProvider{HarnessProvider: harness}

	wtm, err := worktree.NewManager(worktree.Options{ParentDir: t.TempDir()})
	if err != nil {
		t.Fatalf("worktree.NewManager: %v", err)
	}
	poster, err := result.NewPoster(result.Options{
		PlatformURL: srv.URL,
		WorkerID:    "wkr-defer",
		AuthToken:   "tok-defer",
		HTTPClient:  srv.Client(),
		BaseDelay:   1,
	})
	if err != nil {
		t.Fatalf("result.NewPoster: %v", err)
	}
	reg := NewRegistry()
	if err := reg.Register(provider); err != nil {
		t.Fatalf("Register: %v", err)
	}
	r, err := New(Options{
		Registry:               reg,
		WorktreeManager:        wtm,
		Poster:                 poster,
		HTTPClient:             srv.Client(),
		Logger:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
		SkipBackstop:           true,
		SkipSteering:           true,
		PreserveWorktreeAlways: true,
		ProviderStallTimeout:   50 * time.Millisecond,
		ProviderStallRetries:   2,
		IdleTimeout:            30 * time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.providerRetryBackoff = func(int) time.Duration { return 0 }
	r.pullRequestDraftLookup = func(context.Context, string, string) (bool, error) { return false, nil }

	qw := QueuedWork{
		QueuedWork:             queuedWorkBase("REN-PS-STALL"),
		WorkerID:               "wkr-defer",
		AuthToken:              "tok-defer",
		PlatformURL:            srv.URL,
		DeferFailureTransition: true,
		ResolvedProfile:        ResolvedProfile{Provider: agent.ProviderStub},
	}
	qw.WorkType = WorkTypeQAStr
	qw.IssueID = "issue-uuid-stall"
	qw.Repository = makeBareRepo(t)

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	res, err := r.Run(ctx, qw)
	if err != nil && res == nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "failed" || res.FailureMode != FailureProviderError {
		t.Fatalf("Status = %q, FailureMode = %q; want failed/%s", res.Status, res.FailureMode, FailureProviderError)
	}
	if res.ToolCalls == 0 {
		t.Fatalf("ToolCalls = 0; want >=1 (the stalled attempt ran a tool call)")
	}
	if provider.resumes.Load() == 0 {
		t.Fatalf("resumes = 0; want >=1 (the stall must retry before failing)")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 1 {
		t.Fatalf("expected 1 proxy call (tool call ran, no deferral); got %d (%v)", len(*calls), *calls)
	}
	tr := res.LinearStatusTransition
	if tr == nil {
		t.Fatal("expected a LinearStatusTransition; got nil")
	}
	if !tr.Attempted {
		t.Errorf("Attempted = false; want true (the tool call blocks the deferral)")
	}
	if tr.Reason == "deferred-provider-error" {
		t.Errorf("Reason = deferred-provider-error; want the failure-side transition (a stalled attempt still ran a tool call)")
	}
	if tr.TargetStatus != "Rejected" {
		t.Errorf("TargetStatus = %q; want Rejected", tr.TargetStatus)
	}
}
