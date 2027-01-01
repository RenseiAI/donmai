package daemon

// Provenance: shim-commit-reconciliation-2026-08-27 — grep a build for this
// marker to prove it carries commit-outcome reconciliation.
//
// The measured strand these tests pin: an adoption-batch commit whose answer
// was lost to a transport flake AFTER the control plane stamped it. Treating
// that ambiguous outcome like a refusal kept the daemon beating the superseded
// revision forever — every beat answered with the closed revision-stale
// conflict, every clear republish refused on the stale expected revision.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/sessionshim"
)

// transportLostCommitAnswer is the deterministic ambiguity injection: a
// *url.Error (what an HTTP round trip actually returns, and a net.Error) whose
// request the fake control plane has ALREADY applied by the time the fixture
// returns it.
func transportLostCommitAnswer() error {
	return &url.Error{
		Op: "Post", URL: "https://durable-store.invalid/adoption-batch",
		Err: errors.New("read tcp: connection reset by peer"),
	}
}

// reconciliationFixture owns the swappable batch-commit behavior behind one
// installed composition, recording every batch the daemon publishes.
type reconciliationFixture struct {
	mu      sync.Mutex
	batches []SessionShimAdoptionBatch
	commit  func(SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error)
}

func (f *reconciliationFixture) setCommit(commit func(SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commit = commit
}

func (f *reconciliationFixture) committedBatches() []SessionShimAdoptionBatch {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]SessionShimAdoptionBatch(nil), f.batches...)
}

func (f *reconciliationFixture) lastBatch(t *testing.T) SessionShimAdoptionBatch {
	t.Helper()
	batches := f.committedBatches()
	if len(batches) == 0 {
		t.Fatal("no batch was ever committed")
	}
	return batches[len(batches)-1]
}

// confirmedReceipt is the fixture's honest commit: durable and revisioned.
func confirmedReceipt(_ SessionShimAdoptionBatch, revision string) SessionShimAdoptionBatchReceipt {
	return SessionShimAdoptionBatchReceipt{
		DurableCorrelation: []byte(revision), AdoptionRevision: revision,
	}
}

// pauseReconciliationBriefly keeps the reconciliation loop test-sized. Its bounds
// are DERIVED from the callback bound (backoff = callbackTimeout, budget =
// adoptionPublicationTimeout = stages × it), and a callback must have all the
// time a busy machine needs. So only the pause between two attempts is short.
func pauseReconciliationBriefly(d *Daemon, cfg *SessionShimConfig) {
	cfg.CallbackTimeout = testlimit.Hang
	d.shims.reconcileAfter = func(time.Duration) <-chan time.Time { return time.After(reconciliationPause) }
}

const reconciliationPause = 10 * time.Millisecond

// newReconciliationFixture installs a composition over the fake control plane
// and leaves the daemon serving at retained revision "revision-1".
func newReconciliationFixture(ctx context.Context, t *testing.T) (*compositionHarness, *reconciliationFixture) {
	t.Helper()
	h := newCompositionHarness(t)
	h.start(ctx)
	f := &reconciliationFixture{}
	f.commit = func(batch SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		return confirmedReceipt(batch, "revision-1"), nil
	}
	cfg := h.composedConfig(func(_ context.Context, batch SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		f.mu.Lock()
		commit := f.commit
		f.batches = append(f.batches, cloneSessionShimAdoptionBatch(batch))
		f.mu.Unlock()
		return commit(batch)
	})
	pauseReconciliationBriefly(h.daemon, &cfg)
	if err := h.daemon.InstallSessionShimComposition(ctx, cfg); err != nil {
		t.Fatalf("composition install: %v", err)
	}
	h.setRefreshReceiptState(SessionShimCredentialStateReady)
	if receipt, ok := h.daemon.SessionShimScopeAuthority(h.orgID); !ok || receipt.AdoptionRevision != "revision-1" {
		t.Fatalf("retained authority after install = %+v (%v), want revision-1", receipt, ok)
	}
	return h, f
}

func TestReconciliationWithdrawsReadinessWhenResolveNowRefuses(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, _ := newReconciliationFixture(ctx, t)
	h.daemon.shimIdentity().config.GetCarrierProofV2Readiness = func() (SessionShimCarrierProofV2Readiness, error) {
		return SessionShimCarrierProofV2Readiness{}, nil
	}
	h.daemon.sessionShimReadinessWithdrawn.Store(false)
	h.daemon.shims.wg.Add(1)
	h.daemon.runSessionShimReconciliation(h.orgID, sessionShimReconcileCausePollRefused)
	if !h.daemon.sessionShimReadinessWithdrawn.Load() {
		t.Fatal("reconciliation left proof-v2 readiness open after ResolveNow refused it")
	}
}

func TestRefusalReconciliationArmsPacingBound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, _ := newReconciliationFixture(ctx, t)
	h.daemon.scheduleSessionShimReconciliation(h.orgID, sessionShimReconcileCausePollRefused)
	h.daemon.shims.mu.RLock()
	next := h.daemon.shims.reconcileRefusalNext[h.orgID]
	h.daemon.shims.mu.RUnlock()
	if !next.After(h.daemon.shimNow()) {
		t.Fatalf("refusal pacing deadline = %v, want future bound", next)
	}
}

// stageReconciliationQuarantine plants one quarantined lineage plus the
// acceptance bookkeeping a later clear needs (a recorded process identity
// provably not running, and no registry record).
//
// No tombstone yet: the acceptance helper publishes its terminal proof on the
// way out, so the lineage is live-and-quarantined until
// publishReconciliationTombstone runs.
func stageReconciliationQuarantine(t *testing.T, d *Daemon, orgID string) shimIncarnation {
	t.Helper()
	id := sessionshim.Identity{OrgID: orgID, SessionID: "session-reconcile"}
	q := sessionshim.NewQuarantinedSession(sessionshim.Record{
		SchemaVersion: sessionshim.RecordSchemaVersion,
		OrgID:         id.OrgID, SessionID: id.SessionID,
		ShimID: "shim-reconcile", ProcessEpoch: 7,
		CreatedAtUnixNano: time.Now().UnixNano(),
	}, sessionshim.QuarantineProtocolMismatch, "reconciliation fixture protocol range has no overlap", time.Now())
	q.ControllerGeneration = 2
	incarnation := shimIncarnation{identity: id, shimID: "shim-reconcile", processEpoch: 7}
	d.shims.mu.Lock()
	d.upsertShimQuarantineLocked(q)
	d.shims.acceptanceQuarantine[incarnation] = sessionshim.ProcessIdentity{PID: os.Getpid(), StartedAt: 1}
	d.shims.mu.Unlock()
	return incarnation
}

// publishReconciliationTombstone writes the group-reaped tombstone the
// acceptance helper leaves behind when it reaps its own harness process group.
func publishReconciliationTombstone(t *testing.T, d *Daemon, incarnation shimIncarnation) {
	t.Helper()
	registry, err := d.sessionShimRegistry()
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	if err := registry.PutTombstone(sessionshim.Tombstone{
		SchemaVersion: sessionshim.RecordSchemaVersion,
		OrgID:         incarnation.identity.OrgID, SessionID: incarnation.identity.SessionID,
		ShimID: incarnation.shimID, ProcessEpoch: incarnation.processEpoch,
		HarnessPID: os.Getpid(), HarnessStartedAt: 1,
		ExitCode: 143, Signal: "SIGTERM",
		GroupReaped: true, ObservedAtUnixNano: time.Now().UnixNano(),
	}); err != nil {
		t.Fatalf("PutTombstone: %v", err)
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (d *Daemon) reconcilingScopes() int {
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return len(d.shims.reconciling)
}

// TestAmbiguousArmCommitReconcilesToTheCommittedRevision is the measured
// strand end to end. A quarantine-arm batch commits on the control plane while
// the daemon's copy of the answer is lost to the same transport flake.
// Pre-fix, the daemon latched the superseded revision and every beat 409ed
// forever. Post-fix, reconciliation refreshes through the credential
// refresher, republishes the COMPLETE batch at the refreshed revision, the
// beat re-attests, and a subsequent clear proceeds.
func TestAmbiguousArmCommitReconcilesToTheCommittedRevision(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, f := newReconciliationFixture(ctx, t)
	d := h.daemon
	incarnation := stageReconciliationQuarantine(t, d, h.orgID)
	h.setHeartbeatRequireRevision("revision-1")

	f.setCommit(func(SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		// SERVER COMMITTED: the control plane stamps the batch and moves to
		// revision-2 — refreshes answer it, beats must present it…
		h.setRefreshReceiptRevision("revision-2")
		h.setHeartbeatRequireRevision("revision-2")
		f.setCommit(func(batch SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
			// …and the reconciliation republish commits at revision-3.
			h.setRefreshReceiptRevision("revision-3")
			h.setHeartbeatRequireRevision("revision-3")
			return confirmedReceipt(batch, "revision-3"), nil
		})
		// …while the daemon's copy of the answer is lost.
		return SessionShimAdoptionBatchReceipt{}, transportLostCommitAnswer()
	})

	// The quarantine-arm tail: publish the changed projection.
	d.publishSessionShimProjection(ctx, h.orgID)

	// The strand, undone: the daemon learns the committed revision through the
	// refresher and republishes; presenting revision-1 forever is the pre-fix
	// failure this wait times out on.
	waitForCondition(t, testlimit.Hang, "the retained authority to reach the reconciled revision", func() bool {
		receipt, ok := d.SessionShimScopeAuthority(h.orgID)
		return ok && receipt.AdoptionRevision == "revision-3"
	})
	reconcileBatch := f.lastBatch(t)
	if len(reconcileBatch.Quarantined) != 1 || len(reconcileBatch.Adopted) != 0 || len(reconcileBatch.Cleared) != 0 {
		t.Fatalf("reconciliation republished %d quarantined / %d adopted / %d cleared, want the COMPLETE "+
			"current batch with exactly the armed quarantine", len(reconcileBatch.Quarantined),
			len(reconcileBatch.Adopted), len(reconcileBatch.Cleared))
	}
	if state := d.State(); state != StateRunning {
		t.Fatalf("daemon state after reconciliation = %q, want %q", state, StateRunning)
	}

	// The beat re-attests at the committed revision instead of 409ing forever.
	if err := d.heartbeat.SendNow(ctx); err != nil {
		t.Fatalf("beat after reconciliation: %v", err)
	}
	beat, ok := h.lastHeartbeat()
	if !ok || beat.SessionShim == nil || beat.SessionShim.AdoptionRevision != "revision-3" {
		t.Fatalf("beat after reconciliation = %+v, want the reconciled revision-3 projection", beat.SessionShim)
	}

	// And a subsequent clear proceeds against the reconciled revision.
	f.setCommit(func(batch SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		h.setRefreshReceiptRevision("revision-4")
		h.setHeartbeatRequireRevision("revision-4")
		return confirmedReceipt(batch, "revision-4"), nil
	})
	publishReconciliationTombstone(t, d, incarnation)
	if err := d.clearSessionShimAcceptanceQuarantine(incarnation); err != nil {
		t.Fatalf("clear after reconciliation: %v", err)
	}
	clearBatch := f.lastBatch(t)
	if len(clearBatch.Tombstoned) != 1 || len(clearBatch.Quarantined) != 0 || len(clearBatch.Cleared) != 0 {
		t.Fatalf("post-reconciliation clear published %d tombstoned / %d quarantined / %d cleared, want the "+
			"lineage leaving through its terminal tombstone",
			len(clearBatch.Tombstoned), len(clearBatch.Quarantined), len(clearBatch.Cleared))
	}
	if remaining := d.QuarantinedSessions(); len(remaining) != 0 {
		t.Fatalf("confirmed clear left %d lineages projected", len(remaining))
	}
}

// TestReconciledScopeRevisionSurvivesAnotherScopePublication pins the complete
// batch-receipt set used by the later carrier-activation callback. A successful
// reconciliation advances both the retained scope authority and this published
// receipt: keeping only the first lets a later launch in another scope present
// the reconciled scope's stale revision and fail the exact activation fence.
func TestReconciledScopeRevisionSurvivesAnotherScopePublication(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, f := newReconciliationFixture(ctx, t)
	d := h.daemon
	const otherScope = "org-other"
	d.shims.mu.Lock()
	d.shims.batchReceipts[otherScope] = SessionShimAdoptionBatchReceipt{
		DurableCorrelation: []byte("other-revision-1"), AdoptionRevision: "other-revision-1",
	}
	d.shims.mu.Unlock()

	h.setRefreshReceiptRevision("revision-2")
	f.setCommit(func(batch SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		return confirmedReceipt(batch, "revision-3"), nil
	})
	if err := d.reconcileSessionShimScope(h.orgID, time.Second); err != nil {
		t.Fatalf("reconcile first scope: %v", err)
	}

	// A different scope publishes afterwards. The next carrier activation reads
	// the full map, so both independently committed revisions must survive.
	d.shims.mu.Lock()
	d.shims.batchReceipts[otherScope] = SessionShimAdoptionBatchReceipt{
		DurableCorrelation: []byte("other-revision-2"), AdoptionRevision: "other-revision-2",
	}
	d.shims.mu.Unlock()
	receipts := d.sessionShimPublishedBatchReceipts()
	if len(receipts) != 2 {
		t.Fatalf("published batch receipts = %+v, want both served scopes", receipts)
	}
	want := map[string]string{h.orgID: "revision-3", otherScope: "other-revision-2"}
	for _, receipt := range receipts {
		if receipt.AdoptionRevision != want[receipt.Scope] {
			t.Fatalf("published batch receipt for %q = %q, want %q; another scope would activate against stale authority",
				receipt.Scope, receipt.AdoptionRevision, want[receipt.Scope])
		}
		delete(want, receipt.Scope)
	}
	if len(want) != 0 {
		t.Fatalf("published batch receipts omitted scopes: %v", want)
	}
}

// TestOlderRepublishCannotResolveNewerTerminalActivationFailure holds a
// republish after it captured an empty terminal set, then records a newer exact
// terminal disposition before the old commit returns. Only the tombstones in
// the batch that actually committed may resolve activation failures; consulting
// newer live state would attribute proof to a receipt that never carried it.
func TestOlderRepublishCannotResolveNewerTerminalActivationFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, f := newReconciliationFixture(ctx, t)
	d := h.daemon
	key := shimIncarnation{
		identity: sessionshim.Identity{OrgID: h.orgID, SessionID: "session-newer-terminal"},
		shimID:   "shim-newer-terminal", processEpoch: 8,
	}
	d.shims.mu.Lock()
	d.shims.failedActivations[key] = struct{}{}
	d.shims.activationFailureRecoveryArmed = true
	d.shims.mu.Unlock()

	commitEntered := make(chan struct{})
	releaseCommit := make(chan struct{})
	f.setCommit(func(batch SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		if len(batch.Tombstoned) != 0 {
			t.Fatalf("older republish unexpectedly captured terminal state: %+v", batch.Tombstoned)
		}
		close(commitEntered)
		<-releaseCommit
		return confirmedReceipt(batch, "revision-2"), nil
	})
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.republishSessionShimProjection(context.Background(), h.orgID)
	}()
	<-commitEntered
	d.shims.mu.Lock()
	d.shims.tombstoned = append(d.shims.tombstoned, sessionshim.Tombstone{
		SchemaVersion: sessionshim.RecordSchemaVersion,
		OrgID:         key.identity.OrgID, SessionID: key.identity.SessionID,
		ShimID: key.shimID, ProcessEpoch: key.processEpoch,
		HarnessPID: os.Getpid(), HarnessStartedAt: 1,
		ExitCode: 0, GroupReaped: true, ObservedAtUnixNano: time.Now().UnixNano(),
	})
	d.shims.mu.Unlock()
	close(releaseCommit)
	if err := <-errCh; err != nil {
		t.Fatalf("older republish: %v", err)
	}
	d.shims.mu.RLock()
	_, retained := d.shims.failedActivations[key]
	d.shims.mu.RUnlock()
	if !retained {
		t.Fatal("an older committed batch resolved an activation failure using newer terminal state it did not carry")
	}
}

// TestPublicationNeverWaitsForAReport pins the lock order. An accept publishes
// while it holds the spawner's lock, and a report needs the daemon's lock, whose
// holder can wait for the spawner's. So a publication must return at once and
// follow after the report.
func TestPublicationNeverWaitsForAReport(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, f := newReconciliationFixture(ctx, t)
	d := h.daemon
	before := len(f.committedBatches())
	d.identityUse.Lock()
	returned := make(chan error, 1)
	go func() { returned <- d.republishSessionShimProjection(ctx, h.orgID) }()
	select {
	case err := <-returned:
		if err == nil {
			t.Error("a publication that did not happen was reported as done")
		}
	case <-time.After(testlimit.Hang):
		t.Error("publication waits for the report")
	}
	if n := len(f.committedBatches()); n != before {
		t.Errorf("%d batches during the report, want none", n-before)
	}
	d.identityUse.Unlock()
	waitForCondition(t, testlimit.Hang, "the publication after the report", func() bool {
		return len(f.committedBatches()) > before
	})
}

// TestBeatRevisionStaleTriggersReconciliation covers the trigger's other side:
// a daemon that lands revision-behind with NO ambiguity flag (the divergence
// observed only from the heartbeat refusal) reconciles off the 409 instead of
// skipping forever.
func TestBeatRevisionStaleTriggersReconciliation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, f := newReconciliationFixture(ctx, t)
	d := h.daemon

	// The control plane advanced out-of-band; this daemon still holds
	// revision-1 and has no local reason to doubt it.
	h.setRefreshReceiptRevision("revision-5")
	h.setHeartbeatRequireRevision("revision-5")
	f.setCommit(func(batch SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		h.setRefreshReceiptRevision("revision-6")
		h.setHeartbeatRequireRevision("revision-6")
		return confirmedReceipt(batch, "revision-6"), nil
	})

	err := d.heartbeat.SendNow(ctx)
	if err == nil {
		t.Fatal("a beat presenting a superseded revision was acknowledged — the fixture proves nothing")
	}

	waitForCondition(t, testlimit.Hang, "the heartbeat refusal to drive reconciliation", func() bool {
		receipt, ok := d.SessionShimScopeAuthority(h.orgID)
		return ok && receipt.AdoptionRevision == "revision-6"
	})
	if err := d.heartbeat.SendNow(ctx); err != nil {
		t.Fatalf("beat after heartbeat-triggered reconciliation: %v", err)
	}
	beat, ok := h.lastHeartbeat()
	if !ok || beat.SessionShim == nil || beat.SessionShim.AdoptionRevision != "revision-6" {
		t.Fatalf("beat after reconciliation = %+v, want revision-6", beat.SessionShim)
	}
}

// TestRefusedBatchCommitKeepsTodaysBehavior is the control: a decoded refusal
// (a closed-code answer, not a lost one) keeps exactly the pre-existing shape —
// the failure surfaces, the lineage stays projected, the retained revision is
// untouched, and NO reconciliation (no refresh, no republish) is armed.
func TestRefusedBatchCommitKeepsTodaysBehavior(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, f := newReconciliationFixture(ctx, t)
	d := h.daemon
	stageReconciliationQuarantine(t, d, h.orgID)
	refreshesBefore := len(h.refreshes())
	commitsBefore := len(f.committedBatches())

	f.setCommit(func(SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		return SessionShimAdoptionBatchReceipt{},
			errors.New("adoption revision compare-and-swap refused (closed code, decoded 4xx)")
	})

	err := d.republishSessionShimProjection(ctx, h.orgID)
	if err == nil {
		t.Fatal("a refused batch commit reported success")
	}
	if errors.Is(err, errSessionShimAmbiguousBatchCommit) {
		t.Fatalf("a decoded refusal was classified outcome-unknown: %v", err)
	}
	if got := d.reconcilingScopes(); got != 0 {
		t.Fatalf("a decoded refusal armed %d reconciliation passes, want none", got)
	}

	// A negative that has to outlast the loop it forbids.
	time.Sleep(20 * reconciliationPause)
	if got := len(h.refreshes()); got != refreshesBefore {
		t.Fatalf("a decoded refusal drove %d credential refreshes, want none", got-refreshesBefore)
	}
	if got := len(f.committedBatches()); got != commitsBefore+1 {
		t.Fatalf("a decoded refusal was retried: %d commits, want exactly the refused one", got-commitsBefore)
	}
	if receipt, ok := d.SessionShimScopeAuthority(h.orgID); !ok || receipt.AdoptionRevision != "revision-1" {
		t.Fatalf("retained authority after a refusal = %+v (%v), want revision-1 untouched", receipt, ok)
	}
	if projected := d.QuarantinedSessions(); len(projected) != 1 {
		t.Fatalf("refusal left %d lineages projected, want the quarantine retained", len(projected))
	}
}

// TestReconciliationExhaustsItsDerivedBoundAndKeepsServing: a control plane
// that refuses every republish exhausts the derived attempt bound
// (sessionShimAdoptionPublicationStages) and leaves the daemon serving and
// beating the last-committed projection — no crash, no silence, no unbounded
// retry.
func TestReconciliationExhaustsItsDerivedBoundAndKeepsServing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, f := newReconciliationFixture(ctx, t)
	d := h.daemon
	stageReconciliationQuarantine(t, d, h.orgID)
	refreshesBefore := len(h.refreshes())
	commitsBefore := len(f.committedBatches())

	// The trigger is ambiguous; every republish after it is REFUSED (the
	// composer's compare-and-swap keeps saying no). The server never actually
	// committed, so refreshes keep answering the retained revision.
	h.setRefreshReceiptRevision("revision-1")
	var ambiguousOnce sync.Once
	f.setCommit(func(SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		err := errors.New("adoption revision compare-and-swap refused (closed code, decoded 4xx)")
		ambiguousOnce.Do(func() { err = transportLostCommitAnswer() })
		return SessionShimAdoptionBatchReceipt{}, err
	})

	if err := d.republishSessionShimProjection(ctx, h.orgID); err == nil {
		t.Fatal("the ambiguous trigger reported success")
	}

	wantCommits := commitsBefore + 1 + sessionShimAdoptionPublicationStages
	waitForCondition(t, testlimit.Hang, "the reconciliation loop to spend its derived attempt bound", func() bool {
		return len(f.committedBatches()) >= wantCommits && d.reconcilingScopes() == 0
	})
	// Outlast one more would-be backoff+attempt: the bound must hold, not lag.
	time.Sleep(20 * reconciliationPause)
	if got := len(f.committedBatches()); got != wantCommits {
		t.Fatalf("republish commits = %d, want exactly %d — the initial ambiguous trigger plus the "+
			"derived attempt bound (sessionShimAdoptionPublicationStages)", got-commitsBefore, wantCommits-commitsBefore)
	}
	if got := len(h.refreshes()) - refreshesBefore; got != sessionShimAdoptionPublicationStages {
		t.Fatalf("reconciliation drove %d refreshes, want one per bounded attempt (%d)",
			got, sessionShimAdoptionPublicationStages)
	}
	if got := d.reconcilingScopes(); got != 0 {
		t.Fatalf("%d reconciliation passes still armed after exhaustion", got)
	}

	// Serving and beating the last-committed projection: no crash, no silence.
	if state := d.State(); state != StateRunning {
		t.Fatalf("daemon state after exhaustion = %q, want %q", state, StateRunning)
	}
	if err := d.heartbeat.SendNow(ctx); err != nil {
		t.Fatalf("beat after exhaustion: %v", err)
	}
	beat, ok := h.lastHeartbeat()
	if !ok || beat.SessionShim == nil || beat.SessionShim.AdoptionRevision != "revision-1" {
		t.Fatalf("beat after exhaustion = %+v, want the last-committed revision-1 projection", beat.SessionShim)
	}
}

// TestScheduleSessionShimReconciliationArmsOnePassPerScope pins the exported
// entry point an embedder's own heartbeat lane uses to reach the same
// reconcile-and-republish pass the daemon's lane arms on a revision-stale
// refusal. A composition serving several scopes beats each on its own lane, and
// a satellite lane's stale refusal had no route to this pass at all — the host
// then beat the same superseded revision every interval until a restart.
//
// Armed exactly once per scope while a pass is in flight, no-op for a scope
// this daemon holds no authority receipt for, and nil-safe.
func TestScheduleSessionShimReconciliationArmsOnePassPerScope(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, f := newReconciliationFixture(ctx, t)
	d := h.daemon

	// Hold the commit open so the first armed pass is provably still in flight
	// when the second call lands.
	release := make(chan struct{})
	var commits sync.WaitGroup
	commits.Add(1)
	var commitCount int
	f.setCommit(func(batch SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		f.mu.Lock()
		commitCount++
		first := commitCount == 1
		f.mu.Unlock()
		if first {
			commits.Done()
		}
		<-release
		h.setRefreshReceiptRevision("revision-2")
		h.setHeartbeatRequireRevision("revision-2")
		return confirmedReceipt(batch, "revision-2"), nil
	})

	// The pass asks with the identity and then publishes with it.
	r := d.credentials
	r.mu.Lock()
	r.opts.Registration.HTTPClient = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		needsIdentity(t, d)
		return http.DefaultTransport.RoundTrip(req)
	})}
	r.mu.Unlock()

	d.ScheduleSessionShimReconciliation(h.orgID, "")
	d.ScheduleSessionShimReconciliation(h.orgID, "satellite-heartbeat-revision-stale")
	if got := d.reconcilingScopes(); got != 1 {
		t.Fatalf("armed %d reconciliation passes for one scope, want exactly one", got)
	}
	commits.Wait()
	d.ScheduleSessionShimReconciliation(h.orgID, "satellite-heartbeat-revision-stale")
	if got := d.reconcilingScopes(); got != 1 {
		t.Fatalf("a call landing mid-pass armed a second pass (%d armed), want it served by the one in flight", got)
	}
	close(release)

	waitForCondition(t, testlimit.Hang, "the armed pass to republish at the committed revision", func() bool {
		receipt, ok := d.SessionShimScopeAuthority(h.orgID)
		return ok && receipt.AdoptionRevision == "revision-2"
	})
	waitForCondition(t, testlimit.Hang, "the pass to disarm once it converged", func() bool {
		return d.reconcilingScopes() == 0
	})
	f.mu.Lock()
	got := commitCount
	f.mu.Unlock()
	if got != 1 {
		t.Fatalf("three calls produced %d commits, want exactly the one pass's republish", got)
	}

	d.ScheduleSessionShimReconciliation("org-nobody-served", "satellite-heartbeat-revision-stale")
	if got := d.reconcilingScopes(); got != 0 {
		t.Fatalf("a scope with no authority receipt armed %d passes, want none", got)
	}
	var nilDaemon *Daemon
	nilDaemon.ScheduleSessionShimReconciliation(h.orgID, "satellite-heartbeat-revision-stale")
}
