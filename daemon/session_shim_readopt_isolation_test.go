package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// readoptIsolationFixture is a daemon holding two launched, activated, and
// acknowledged sessions, with an embedder whose preparations and activations a
// test can fail one session at a time.
type readoptIsolationFixture struct {
	*shimSpawnFixture
	probe *dynamicPublicationProbe
	ids   []sessionshim.Identity

	mu       sync.Mutex
	releases []SessionShimPublishedBatchReceipt
}

// readoptionGuard ends a test that has hung. Nothing measures it: every step it
// covers is a real handshake with a real shim process, which on a busy machine
// can outlast any limit chosen to look prompt.
const readoptionGuard = time.Minute

// readoptionNever is a product limit no guarded wait can reach, for a limit
// that would otherwise run out inside the guard and pass for the behavior the
// test waits for.
const readoptionNever = 5 * time.Minute

func newReadoptIsolationFixture(
	t *testing.T, policy SessionShimReadoptionPolicy, mutators ...func(*SessionShimConfig),
) *readoptIsolationFixture {
	t.Helper()
	held := func(context.Context, sessionshim.Identity) bool { return true }
	f := &readoptIsolationFixture{probe: &dynamicPublicationProbe{}}
	f.shimSpawnFixture = newShimSpawnFixture(t, func(cfg *SessionShimConfig) {
		cfg.Orphan = sessionshim.OrphanPolicy{Deadline: time.Minute, TerminationGrace: time.Second}
		cfg.Readoption = policy
		cfg.LineageLive = held
		cfg.ReadoptionHeldPastWindow = held
		for _, mutate := range mutators {
			mutate(cfg)
		}
	})
	d := f.daemon
	d.setState(StateRunning)
	d.shims.adoptionComplete = true
	d.shims.carrierActivationComplete = true
	d.opts.SessionShim.HostID = "host-readopt-isolation"
	d.opts.SessionShim.RequireAuthoritativeSnapshot = true
	d.opts.SessionShim.OnCarrierActivationAcknowledged = func(receipt SessionShimPublishedBatchReceipt) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.releases = append(f.releases, receipt)
	}
	enableHostedFullHostFramesForTest(t, d, f.orgID)
	f.probe.carrierEpoch.Store(200)
	configureDynamicPublicationProbe(t, d, f.probe)
	f.launch(t, "isolation-one")
	f.launch(t, "isolation-two")
	if d.State() != StateRunning || !d.spawner.IsAccepting() {
		t.Fatalf("fixture is not serving: state=%s accepting=%v", d.State(), d.spawner.IsAccepting())
	}
	return f
}

// launch adds one activated and acknowledged session.
func (f *readoptIsolationFixture) launch(t *testing.T, name string) {
	t.Helper()
	if _, err := f.daemon.spawner.AcceptWork(f.interactiveSpec(name)); err != nil {
		t.Fatalf("launch %s: %v", name, err)
	}
	f.acknowledge(t)
	f.ids = append(f.ids, f.identity(name))
}

// acknowledge echoes the exact current heartbeat and returns its revision.
func (f *readoptIsolationFixture) acknowledge(t *testing.T) string {
	t.Helper()
	projection, err := f.daemon.SessionShimHeartbeatProjection(f.orgID)
	if err != nil {
		t.Fatalf("heartbeat projection: %v", err)
	}
	f.daemon.AcknowledgeSessionShimRecoveryHeartbeat(f.orgID, projection)
	return projection.AdoptionRevision
}

func (f *readoptIsolationFixture) released(revision string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.releases, func(r SessionShimPublishedBatchReceipt) bool {
		return r.Scope == f.orgID && r.AdoptionRevision == revision
	})
}

func (f *readoptIsolationFixture) entry(t *testing.T, id sessionshim.Identity) adoptedShim {
	t.Helper()
	entry, err := f.daemon.adoptedShimEntry(id.OrgID, id.SessionID)
	if err != nil {
		t.Fatalf("adopted entry %s: %v", id, err)
	}
	return entry
}

// loseCarrier reports id's carrier transport lost, as an embedder's watcher does.
func (f *readoptIsolationFixture) loseCarrier(t *testing.T, id sessionshim.Identity) {
	t.Helper()
	entry := f.entry(t, id)
	hello := entry.controller.Hello()
	if _, err := f.daemon.ReportAdoptedSessionShimCarrierTransportLostFor(SessionShimControlRef{
		Identity: id, ShimID: hello.ShimID, ProcessEpoch: hello.ProcessEpoch,
		ControllerGeneration: uint64(entry.controller.Generation()),
	}, os.ErrDeadlineExceeded); err != nil {
		t.Fatalf("report carrier loss: %v", err)
	}
}

// readopted reports whether id is adopted past generation with its carrier active.
func (f *readoptIsolationFixture) readopted(id sessionshim.Identity, past shimwire.Generation) bool {
	f.daemon.shims.mu.RLock()
	defer f.daemon.shims.mu.RUnlock()
	entry, ok := f.daemon.shims.adopted[id]
	return ok && entry.carrierActivationResolved && entry.carrierBound && entry.controller.Generation() > past
}

func (f *readoptIsolationFixture) forwarded(id sessionshim.Identity) uint64 {
	f.daemon.shims.mu.RLock()
	defer f.daemon.shims.mu.RUnlock()
	return f.daemon.shims.forwarded[id]
}

// TestFailedActivationDoesNotStrandSiblingReadoption drives the failure end to end:
// two adopted sessions lose their carriers at once, and one activation times
// out after its batch committed. Both must come back without a restart, and new
// launches must stay refused until the exact final heartbeat is acknowledged.
func TestFailedActivationDoesNotStrandSiblingReadoption(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		policy SessionShimReadoptionPolicy
	}{
		{"fixed attempts", SessionShimReadoptionPolicy{
			Attempts: 3, Backoff: 20 * time.Millisecond, AttemptTimeout: readoptionNever,
		}},
		{"lineage live", SessionShimReadoptionPolicy{
			Mode: ReadoptionLineageLive, Backoff: 20 * time.Millisecond,
			BackoffCap: 50 * time.Millisecond, Window: readoptionNever, AttemptTimeout: readoptionNever,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newReadoptIsolationFixture(t, tc.policy)
			d := f.daemon
			// After the fixture, which sets its own. Only repair may end the hold
			// below: a sibling that waited for the held attempt to run out of time
			// would otherwise pass as one that did not wait.
			d.opts.SessionShim.CallbackTimeout = readoptionNever

			var (
				mu       sync.Mutex
				prepares int
				failed   sessionshim.Identity
				bothIn   = make(chan struct{})
				repair   = make(chan struct{})
			)
			repairOnce := sync.OnceFunc(func() { close(repair) })
			t.Cleanup(repairOnce)
			failedID := func() sessionshim.Identity {
				mu.Lock()
				defer mu.Unlock()
				return failed
			}
			prepare := d.opts.SessionShim.PrepareAdoption
			d.opts.SessionShim.PrepareAdoption = func(ctx context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
				mu.Lock()
				prepares++
				if prepares == 2 {
					close(bothIn)
				}
				held := p.Identity == failed
				mu.Unlock()
				// Both sessions are prepared before either publishes.
				letNextSessionGoAhead(d)
				select {
				case <-bothIn:
				case <-ctx.Done():
					return sessionshim.PreparedAdoption{}, ctx.Err()
				}
				if held {
					select {
					case <-repair:
					case <-ctx.Done():
						return sessionshim.PreparedAdoption{}, ctx.Err()
					}
				}
				return prepare(ctx, p)
			}
			publish := d.opts.SessionShim.OnAdoptionPublished
			d.opts.SessionShim.OnAdoptionPublished = func(ctx context.Context, p SessionShimAdoptionPublication) ([]SessionShimCarrierActivationReceipt, error) {
				mu.Lock()
				first := failed == (sessionshim.Identity{})
				if first {
					failed = sessionshim.Identity{OrgID: p.Carriers[0].OrgID, SessionID: p.Carriers[0].SessionID}
				}
				mu.Unlock()
				if first {
					return nil, fmt.Errorf("read carrier activation: %w", os.ErrDeadlineExceeded)
				}
				return publish(ctx, p)
			}
			d.refreshSessionShimIdentity()

			generations := map[sessionshim.Identity]shimwire.Generation{}
			cursors := map[sessionshim.Identity]uint64{}
			for _, id := range f.ids {
				generations[id] = f.entry(t, id).controller.Generation()
				cursors[id] = f.forwarded(id)
			}
			for _, id := range f.ids {
				f.loseCarrier(t, id)
			}

			waitFor(t, readoptionGuard, "one activation to fail", func() bool {
				return failedID() != (sessionshim.Identity{})
			})
			stuck := failedID()
			sibling := f.ids[0]
			if sibling == stuck {
				sibling = f.ids[1]
			}
			waitFor(t, readoptionGuard, "the sibling to re-adopt while the other activation is unresolved", func() bool {
				return f.readopted(sibling, generations[sibling])
			})
			assertDynamicPublicationBlocked(t, d)

			// The sibling's carrier is released by its own acknowledgement; the
			// failed activation still keeps new launches out.
			waitFor(t, readoptionGuard, "the sibling publication to settle", func() bool {
				_, err := d.SessionShimHeartbeatProjection(f.orgID)
				return err == nil
			})
			if revision := f.acknowledge(t); !f.released(revision) {
				t.Fatalf("acknowledged heartbeat %s did not release the sibling's pending carrier", revision)
			}
			assertDynamicPublicationBlocked(t, d)
			if _, err := d.prepareSessionShimAdoption(context.Background(), "host-readopt-isolation",
				sessionshim.AdoptionPreparation{Identity: f.identity("new-launch")}); err == nil {
				t.Fatal("a new launch was prepared while an activation failure is unresolved")
			}

			before, err := d.SessionShimHeartbeatProjection(f.orgID)
			if err != nil {
				t.Fatalf("heartbeat before repair: %v", err)
			}
			repairOnce()
			waitFor(t, readoptionGuard, "the failed session to re-adopt", func() bool {
				if !f.readopted(stuck, generations[stuck]+1) {
					return false
				}
				_, err := d.SessionShimHeartbeatProjection(f.orgID)
				return err == nil
			})
			assertDynamicPublicationBlocked(t, d)
			d.AcknowledgeSessionShimRecoveryHeartbeat(f.orgID, before)
			assertDynamicPublicationBlocked(t, d)
			f.acknowledge(t)
			if d.State() != StateRunning || !d.spawner.IsAccepting() || d.sessionShimReadinessWithdrawn.Load() {
				t.Fatalf("exact heartbeat did not reopen: state=%s accepting=%v", d.State(), d.spawner.IsAccepting())
			}

			if q := d.QuarantinedSessions(); len(q) != 0 {
				t.Fatalf("quarantined = %+v, want none", q)
			}
			for _, id := range f.ids {
				if got := f.forwarded(id); got < cursors[id] {
					t.Fatalf("%s cursor lowered from %d to %d", id, cursors[id], got)
				}
				f.exchange(t, id, "after-"+id.SessionID)
			}
			if _, err := d.spawner.AcceptWork(f.interactiveSpec("isolation-new")); err != nil {
				t.Fatalf("launch after recovery: %v", err)
			}
		})
	}
}

// TestUnclassifiedReadoptionPublicationFailureStaysLatched pins the other side:
// a post-commit failure that is not an activation refusal keeps refusing every
// publication, re-adoptions included, and an activation recovery observed
// beside it cannot carry it away.
func TestUnclassifiedReadoptionPublicationFailureStaysLatched(t *testing.T) {
	t.Parallel()
	f := newReadoptIsolationFixture(t, SessionShimReadoptionPolicy{Disabled: true})
	d := f.daemon
	var retained SessionShimScopeCredentialReceipt
	commit := d.opts.SessionShim.OnAdoptionBatch
	var once sync.Once
	d.opts.SessionShim.OnAdoptionBatch = func(ctx context.Context, batch SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		receipt, err := commit(ctx, batch)
		once.Do(func() {
			// The batch commits, and the revision then has nowhere to be retained.
			d.shims.mu.Lock()
			defer d.shims.mu.Unlock()
			retained = d.shims.credentialReceipts[f.orgID]
			delete(d.shims.credentialReceipts, f.orgID)
		})
		return receipt, err
	}
	d.refreshSessionShimIdentity()
	rebind := func(id sessionshim.Identity) error {
		entry := f.entry(t, id)
		d.noteSessionShimCarrierBindLost(id, entry.controller)
		claim, state := d.claimSessionShimRebind(id, entry)
		if claim == nil {
			t.Fatalf("rebind claim refused: %v", state)
		}
		_, err := d.rebindAdoptedSessionShim(context.Background(), id, entry, claim)
		return err
	}

	// The launched session never became an adopted entry, so nothing this
	// daemon holds can be re-adopted to repair its committed revision.
	if _, err := d.spawner.AcceptWork(f.interactiveSpec("isolation-unretained")); err == nil || !strings.Contains(err.Error(), "retain adoption revision") {
		t.Fatalf("launch error = %v, want the revision retention failure", err)
	}
	d.shims.mu.Lock()
	d.shims.credentialReceipts[f.orgID] = retained
	d.shims.mu.Unlock()

	if err := rebind(f.ids[1]); err == nil || !strings.Contains(err.Error(), "prior dynamic adoption publication failed") {
		t.Fatalf("sibling re-adoption error = %v, want the latched refusal", err)
	}

	d.shims.mu.Lock()
	clear(d.shims.failedActivations)
	d.shims.activationFailureRecoveryArmed = true
	d.shims.mu.Unlock()
	d.sessionShimReadinessWithdrawn.Store(true)
	f.acknowledge(t)
	d.shims.publicationMu.Lock()
	latched := d.shims.dynamicPublicationFailed
	d.shims.publicationMu.Unlock()
	if !latched || d.State() != StateRecovering || d.spawner.IsAccepting() {
		t.Fatalf("unclassified failure was cleared: latched=%v state=%s accepting=%v",
			latched, d.State(), d.spawner.IsAccepting())
	}
}

// closed reports whether ctrl's connection is over.
func closed(ctrl *sessionshim.Controller) bool {
	select {
	case <-ctrl.Done():
		return true
	default:
		return false
	}
}

// reportedBound returns the bind state both operator projections report for id.
func reportedBound(t *testing.T, d *Daemon, id sessionshim.Identity) bool {
	t.Helper()
	bound := bindingFor(t, d, id).CarrierBound
	for _, row := range d.SessionShimDiagnostics().Adopted {
		if row.OrgID == id.OrgID && row.SessionID == id.SessionID && row.CarrierBound != bound {
			t.Fatalf("diagnostics report bound=%v and bindings bound=%v", row.CarrierBound, bound)
		}
	}
	return bound
}

// TestUnretainedRevisionUnbindsAndRepairsTheSession covers a re-adoption whose
// batch commits but whose revision cannot be retained. The controller it closed
// must not be reported as a live carrier, and the session must come back through
// the ordinary paced re-adoption with its process and its sibling untouched.
func TestUnretainedRevisionUnbindsAndRepairsTheSession(t *testing.T) {
	t.Parallel()
	const backoff = 2 * time.Second
	f := newReadoptIsolationFixture(t, SessionShimReadoptionPolicy{Attempts: 1, Backoff: backoff})
	d := f.daemon
	id, sibling := f.ids[0], f.ids[1]
	pid := f.entry(t, id).controller.Hello().HarnessPID
	generation := f.entry(t, id).controller.Generation()
	siblingController := f.entry(t, sibling).controller

	var (
		mu       sync.Mutex
		commits  []time.Time
		retained SessionShimScopeCredentialReceipt
	)
	commit := d.opts.SessionShim.OnAdoptionBatch
	d.opts.SessionShim.OnAdoptionBatch = func(ctx context.Context, batch SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		receipt, err := commit(ctx, batch)
		mu.Lock()
		defer mu.Unlock()
		commits = append(commits, time.Now())
		if len(commits) == 1 {
			d.shims.mu.Lock()
			retained = d.shims.credentialReceipts[f.orgID]
			delete(d.shims.credentialReceipts, f.orgID)
			d.shims.mu.Unlock()
		}
		return receipt, err
	}
	d.refreshSessionShimIdentity()
	f.loseCarrier(t, id)
	waitFor(t, readoptionGuard, "the unretained re-adoption to close its controller", func() bool {
		entry := f.entry(t, id)
		return entry.controller.Generation() > generation && closed(entry.controller)
	})
	unretained := f.entry(t, id).controller.Generation()
	if reportedBound(t, d, id) {
		t.Fatal("a closed controller is still reported as a bound carrier")
	}
	if !reportedBound(t, d, sibling) {
		t.Fatal("the sibling was unbound by another session's failure")
	}
	d.shims.mu.Lock()
	d.shims.credentialReceipts[f.orgID] = retained
	d.shims.mu.Unlock()

	waitFor(t, readoptionGuard, "the session to be repaired", func() bool {
		if !f.readopted(id, unretained) {
			return false
		}
		_, err := d.SessionShimHeartbeatProjection(f.orgID)
		return err == nil
	})
	if !reportedBound(t, d, id) {
		t.Fatal("the repaired session is reported unbound")
	}
	mu.Lock()
	if len(commits) != 2 || commits[1].Sub(commits[0]) < backoff {
		t.Fatalf("batches committed at %v, want two at least %s apart", commits, backoff)
	}
	mu.Unlock()
	f.acknowledge(t)
	if d.State() != StateRunning || !d.spawner.IsAccepting() {
		t.Fatalf("the repair did not reopen admission: state=%s accepting=%v", d.State(), d.spawner.IsAccepting())
	}
	if got := f.entry(t, id).controller.Hello().HarnessPID; got != pid {
		t.Fatalf("harness pid = %d, want the original %d", got, pid)
	}
	if f.entry(t, sibling).controller != siblingController {
		t.Fatal("the sibling was re-adopted for another session's failure")
	}
	if q := d.QuarantinedSessions(); len(q) != 0 {
		t.Fatalf("quarantined = %+v, want none", q)
	}
	f.exchange(t, id, "after-the-repair")
	f.exchange(t, sibling, "sibling-untouched")
}

// TestDaemonSideEndingUnbindsBeforeReadoption covers an embedder that will not
// replace a carrier still reported as bound: every ending this daemon re-adopts
// must be reported unbound first, whatever closed the controller.
func TestDaemonSideEndingUnbindsBeforeReadoption(t *testing.T) {
	t.Parallel()
	for name, cause := range map[string]shimStreamEndCause{
		"consumer stalled": shimStreamConsumerStalled, "durable ack ambiguous": shimStreamDurableAckAmbiguous,
		"platform carrier loss": shimStreamCarrierLostPlatform, "carrier loss": shimStreamCarrierLost,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var f *readoptFixture
			f = newReadoptFixtureWithOptions(t, readoptFixtureOptions{
				policy: SessionShimReadoptionPolicy{Attempts: 1},
				adoption: func(context.Context, int) error {
					if reportedBound(t, f.daemon, f.id) {
						return errors.New("the current carrier is still bound")
					}
					return nil
				},
			})
			previous := f.controller
			f.daemon.releaseShimIfLive(f.id, previous, cause)
			if q := f.daemon.QuarantinedSessions(); len(q) != 0 {
				t.Fatalf("quarantined = %+v, want a replacement", q)
			}
			if binding := bindingFor(t, f.daemon, f.id); !binding.CarrierBound || binding.LastCarrierLossAt.IsZero() {
				t.Fatalf("binding = %+v, want a bound replacement that remembers the loss", binding)
			}
			// The superseded controller reporting in late changes nothing.
			_ = previous.Close()
			f.daemon.noteSessionShimCarrierBindLost(f.id, previous)
			f.daemon.releaseShimIfLive(f.id, previous, cause)
			if !reportedBound(t, f.daemon, f.id) {
				t.Fatal("a late close of the previous controller unbound its replacement")
			}
		})
	}
}

// TestClosedControllerIsReportedUnboundAtOnce pins that the report does not wait
// for the consumer, which may be the very thing that stalled.
func TestClosedControllerIsReportedUnboundAtOnce(t *testing.T) {
	t.Parallel()
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{})
	if !reportedBound(t, f.daemon, f.id) {
		t.Fatal("an adopted session is reported unbound")
	}
	_ = f.controller.Close()
	if reportedBound(t, f.daemon, f.id) {
		t.Fatal("a closed controller is still reported as a bound carrier")
	}
	if result, err := f.daemon.RebindAdoptedSessionShim(context.Background(), f.id.OrgID, f.id.SessionID); err != nil || result != SessionShimRebound {
		t.Fatalf("rebind = %s, %v, want a replacement", result, err)
	}
	if !reportedBound(t, f.daemon, f.id) {
		t.Fatal("the rebound session is reported unbound")
	}
}

// publicationSpan is when one activation callback began and returned.
type publicationSpan struct{ began, ended time.Time }

// requireSpacedPublications reads n spans and fails when one begins less than
// backoff after the one before it returned.
func requireSpacedPublications(t *testing.T, spans <-chan publicationSpan, n int, backoff time.Duration) {
	t.Helper()
	var last time.Time
	for i := range n {
		select {
		case span := <-spans:
			if gap := span.began.Sub(last); i > 0 && gap < backoff {
				t.Fatalf("publication %d followed the end of the last by %s, want at least %s", i, gap, backoff)
			}
			last = span.ended
		case <-time.After(readoptionGuard):
			t.Fatalf("publication %d never happened; the session stopped repairing", i)
		}
	}
}

// TestRepeatedActivationFailurePacesReadoption pins the cost of letting a failed
// activation repair itself: every pass commits an adoption revision, so a
// session whose activation keeps failing spends at most one per backoff. That
// holds however the activation fails, including when it uses the whole attempt
// and so ends with the re-adoption window already over.
func TestRepeatedActivationFailurePacesReadoption(t *testing.T) {
	t.Parallel()
	timesOut := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	slow := SessionShimReadoptionPolicy{Attempts: 1, AttemptTimeout: time.Second, Backoff: 2 * time.Second}
	for _, tc := range []struct {
		name     string
		policy   SessionShimReadoptionPolicy
		callback time.Duration
		fail     func(context.Context) error
	}{
		{
			name:   "callback error",
			policy: SessionShimReadoptionPolicy{Attempts: 1, Backoff: 300 * time.Millisecond},
			fail:   func(context.Context) error { return os.ErrDeadlineExceeded },
		},
		{name: "callback timeout", policy: slow, callback: 500 * time.Millisecond, fail: timesOut},
		{name: "attempt timeout outlasts the window", policy: slow, fail: timesOut},
		{
			name: "attempt timeout outlasts a lineage-live window",
			policy: SessionShimReadoptionPolicy{
				Mode: ReadoptionLineageLive, AttemptTimeout: time.Second, Backoff: 2 * time.Second, Window: 500 * time.Millisecond,
			},
			fail: timesOut,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newReadoptIsolationFixture(t, tc.policy)
			d := f.daemon
			if tc.callback > 0 {
				d.opts.SessionShim.CallbackTimeout = tc.callback
			}
			spans := make(chan publicationSpan, 64)
			d.opts.SessionShim.OnAdoptionPublished = func(ctx context.Context, _ SessionShimAdoptionPublication) ([]SessionShimCarrierActivationReceipt, error) {
				began := time.Now()
				err := tc.fail(ctx)
				spans <- publicationSpan{began, time.Now()}
				return nil, err
			}
			d.refreshSessionShimIdentity()
			f.loseCarrier(t, f.ids[0])
			requireSpacedPublications(t, spans, 3, tc.policy.Backoff)
			if q := d.QuarantinedSessions(); len(q) != 0 {
				t.Fatalf("quarantined = %+v, want none", q)
			}
		})
	}
}

// TestFlappingCarrierPacesReadoption pins the same bound for re-adoptions that
// succeed and then lose the carrier again, on both sides of a window shorter
// than the backoff.
func TestFlappingCarrierPacesReadoption(t *testing.T) {
	t.Parallel()
	const window, backoff = time.Second, 1500 * time.Millisecond
	for _, tc := range []struct {
		name  string
		after time.Duration
	}{{"inside the window", 0}, {"past the window", window + 50*time.Millisecond}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newReadoptIsolationFixture(t, SessionShimReadoptionPolicy{Attempts: 1, AttemptTimeout: window, Backoff: backoff})
			d := f.daemon
			id := f.ids[0]
			spans := make(chan publicationSpan, 64)
			publish := d.opts.SessionShim.OnAdoptionPublished
			d.opts.SessionShim.OnAdoptionPublished = func(ctx context.Context, p SessionShimAdoptionPublication) ([]SessionShimCarrierActivationReceipt, error) {
				began := time.Now()
				receipts, err := publish(ctx, p)
				spans <- publicationSpan{began, time.Now()}
				return receipts, err
			}
			d.refreshSessionShimIdentity()
			for range 2 {
				generation := f.entry(t, id).controller.Generation()
				f.loseCarrier(t, id)
				waitFor(t, readoptionGuard, "the session to re-adopt", func() bool {
					if !f.readopted(id, generation) {
						return false
					}
					_, err := d.SessionShimHeartbeatProjection(f.orgID)
					return err == nil
				})
				f.acknowledge(t)
				time.Sleep(tc.after)
			}
			requireSpacedPublications(t, spans, 2, backoff)
		})
	}
}

// TestSpentAttemptBudgetPacesTheHold pins the boundary between the bounded
// attempts and the hold past them: refused attempts stay one backoff apart
// across it.
func TestSpentAttemptBudgetPacesTheHold(t *testing.T) {
	t.Parallel()
	const backoff = 300 * time.Millisecond
	var (
		mu    sync.Mutex
		calls []time.Time
	)
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
		policy:      SessionShimReadoptionPolicy{Attempts: 2, Backoff: backoff},
		lineageLive: alwaysLive, heldPastWindow: alwaysLive,
		adoption: func(_ context.Context, attempt int) error {
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, time.Now())
			if attempt < 4 {
				return errors.New("injected refusal")
			}
			return nil
		},
	})
	if got := f.daemon.readoptSessionShimAfterControllerLoss(f.id, f.lostEntry(t), 0); got != readoptionSucceeded {
		t.Fatalf("disposition = %d, want readoptionSucceeded", got)
	}
	mu.Lock()
	defer mu.Unlock()
	for i := 1; i < len(calls); i++ {
		if gap := calls[i].Sub(calls[i-1]); gap < backoff {
			t.Fatalf("attempt %d followed the last by %s, want at least %s", i+1, gap, backoff)
		}
	}
}

// TestReadoptionWaitsForTheRunItFollows covers a stream lost while the
// re-adoption that installed it is still publishing: the next one is paced from
// that run's end, not from the loss, and a shutdown ends the wait.
func TestReadoptionWaitsForTheRunItFollows(t *testing.T) {
	t.Parallel()
	const backoff = 300 * time.Millisecond
	for _, tc := range []struct {
		name     string
		policy   SessionShimReadoptionPolicy
		budget   int
		shutdown bool
		platform bool
	}{
		{name: "fixed attempts", policy: SessionShimReadoptionPolicy{Attempts: 1, Backoff: backoff}},
		{name: "reduced budget", policy: SessionShimReadoptionPolicy{Attempts: 1, Backoff: backoff}, budget: 1},
		{name: "platform carrier loss", policy: SessionShimReadoptionPolicy{Attempts: 1, Backoff: backoff}, platform: true},
		{name: "lineage live", policy: SessionShimReadoptionPolicy{Mode: ReadoptionLineageLive, Backoff: backoff}},
		{name: "shutdown", policy: SessionShimReadoptionPolicy{Attempts: 1, Backoff: backoff}, shutdown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adopted := make(chan time.Time, 1)
			f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
				policy: tc.policy, lineageLive: alwaysLive, heldPastWindow: alwaysLive,
				adoption: func(context.Context, int) error {
					adopted <- time.Now()
					return nil
				},
			})
			lost := f.lostEntry(t)
			lost.readoptedAtUnixNano = time.Now().UnixNano()
			lost.readoption = &sessionShimReadoptionRun{automatic: true, done: make(chan struct{})}
			readopt := f.daemon.readoptSessionShimAfterControllerLoss
			if tc.platform {
				readopt = f.daemon.readoptSessionShimAfterPlatformCarrierLoss
			}
			got := make(chan sessionShimReadoptionDisposition, 1)
			go func() { got <- readopt(f.id, lost, tc.budget) }()
			select {
			case <-adopted:
				t.Fatal("re-adopted while the run that installed the lost entry was still publishing")
			case <-time.After(3 * backoff):
			}
			want := readoptionSucceeded
			if tc.shutdown {
				want = readoptionShutdown
				f.daemon.shims.recoveryCancel()
			} else {
				lost.readoption.finish()
			}
			select {
			case disposition := <-got:
				if disposition != want {
					t.Fatalf("disposition = %d, want %d", disposition, want)
				}
			case <-time.After(readoptionGuard):
				t.Fatal("the re-adoption never ended")
			}
			if tc.shutdown {
				return
			}
			if gap := (<-adopted).Sub(lost.readoption.endedAt); gap < backoff {
				t.Fatalf("re-adopted %s after the previous run ended, want at least %s", gap, backoff)
			}
		})
	}
}

// TestUnheldSessionIsNotReadoptedAgainAfterAnActivationThatNeverResolved pins
// the bound for a session nothing holds past its window: a failed activation
// counts as lost again even when it outlasted the window. An operator rebind
// that failed the same way does not spend that budget.
func TestUnheldSessionIsNotReadoptedAgainAfterAnActivationThatNeverResolved(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		automatic bool
		want      sessionShimReadoptionDisposition
	}{{"automatic", true, readoptionRefused}, {"operator rebind", false, readoptionSucceeded}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
				policy: SessionShimReadoptionPolicy{Attempts: 1, AttemptTimeout: 15 * time.Second, Backoff: 10 * time.Millisecond},
			})
			d := f.daemon
			lost := f.lostEntry(t)
			lost.readoptedAtUnixNano = time.Now().Add(-time.Minute).UnixNano()
			lost.readoption = &sessionShimReadoptionRun{automatic: tc.automatic, done: make(chan struct{})}
			lost.readoption.finish()
			if !d.noteFailedSessionShimActivation(f.id, lost.controller) {
				t.Fatal("the fixture's activation failure was not recorded")
			}
			if got := d.readoptSessionShimAfterControllerLoss(f.id, lost, 0); got != tc.want {
				t.Fatalf("disposition = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestUnheldReadoptionIsPacedOnlyInsideTheOrphanDeadline covers a session
// nothing holds past its window, whose orphan deadline the daemon may not
// extend: it waits out the backoff when that still leaves its attempts room, and
// otherwise goes at once rather than wait its harness to death.
func TestUnheldReadoptionIsPacedOnlyInsideTheOrphanDeadline(t *testing.T) {
	t.Parallel()
	// Only the backoffs are measured. The other limits outlast any handshake on
	// a busy machine, and the unpaced case only has to finish before its
	// backoff, so that one is long.
	orphan := sessionshim.OrphanPolicy{Deadline: 10 * time.Minute, TerminationGrace: time.Second}
	for _, tc := range []struct {
		name             string
		attempt, backoff time.Duration
		paced            bool
	}{{"fits", readoptionGuard, 5 * time.Second, true}, {"does not fit", time.Hour, 2 * time.Minute, false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
				policy: SessionShimReadoptionPolicy{Attempts: 1, AttemptTimeout: tc.attempt, Backoff: tc.backoff},
				orphan: orphan, callbackTimeout: readoptionGuard,
			})
			lost := f.lostEntry(t)
			lost.readoptedAtUnixNano = time.Now().UnixNano()
			lost.readoption = &sessionShimReadoptionRun{automatic: true, done: make(chan struct{})}
			lost.readoption.finish()
			if got := f.daemon.readoptSessionShimAfterPlatformCarrierLoss(f.id, lost, 0); got != readoptionSucceeded {
				t.Fatalf("disposition = %d, want readoptionSucceeded", got)
			}
			if waited := time.Since(lost.readoption.endedAt); (waited >= tc.backoff) != tc.paced {
				t.Fatalf("re-adopted %s after the previous run ended with a %s backoff, want paced=%v", waited, tc.backoff, tc.paced)
			}
		})
	}
}

// TestPacedReadoptionOutlivesAShorterOrphanDeadline pins that pacing a held
// session never costs it its harness: the wait after a failed activation is
// longer than the shim's orphan deadline, so the shim survives it only if the
// daemon keeps extending that deadline while it waits.
//
// The deadline is the shim process's own real clock, so no fake one reaches it.
// It is long enough that a busy machine may hold up an extension for ten
// seconds, and the wait is longer still.
func TestPacedReadoptionOutlivesAShorterOrphanDeadline(t *testing.T) {
	t.Parallel()
	const orphanDeadline = 15 * time.Second
	policy := SessionShimReadoptionPolicy{Attempts: 1, AttemptTimeout: 10 * time.Second, Backoff: 20 * time.Second}
	f := newReadoptIsolationFixture(t, policy, func(cfg *SessionShimConfig) {
		cfg.Orphan = sessionshim.OrphanPolicy{Deadline: orphanDeadline, TerminationGrace: 200 * time.Millisecond}
	})
	d := f.daemon
	cfg := d.sessionShimConfig()
	if err := cfg.validateReadoptionAgainstOrphanPolicy(); err != nil {
		t.Fatalf("the configuration under test is refused at startup: %v", err)
	}
	if window, backoff := cfg.readoption().WorstCaseWindow(), cfg.readoption().Backoff; window >= orphanDeadline || backoff <= orphanDeadline {
		t.Fatalf("window=%s backoff=%s deadline=%s no longer exercise a wait past the deadline", window, backoff, orphanDeadline)
	}
	publish := d.opts.SessionShim.OnAdoptionPublished
	var failed sync.Once
	d.opts.SessionShim.OnAdoptionPublished = func(ctx context.Context, p SessionShimAdoptionPublication) ([]SessionShimCarrierActivationReceipt, error) {
		var err error
		failed.Do(func() { err = fmt.Errorf("read carrier activation: %w", os.ErrDeadlineExceeded) })
		if err != nil {
			return nil, err
		}
		return publish(ctx, p)
	}
	d.refreshSessionShimIdentity()
	id := f.ids[0]
	generation := f.entry(t, id).controller.Generation()
	f.loseCarrier(t, id)
	waitFor(t, policy.Backoff+readoptionGuard, "the held session to be repaired after the paced wait", func() bool {
		return f.readopted(id, generation+1)
	})
	if q := d.QuarantinedSessions(); len(q) != 0 {
		t.Fatalf("quarantined = %+v, want none", q)
	}
	f.exchange(t, id, "after-the-paced-wait")
}

// TestPacedReadoptionStopsExtendingAReleasedSession pins the other side of that
// wait: once the composing layer lets the session go, the daemon neither extends
// the shim's deadline again nor starts another attempt.
func TestPacedReadoptionStopsExtendingAReleasedSession(t *testing.T) {
	t.Parallel()
	var released atomic.Bool
	held := func(context.Context, sessionshim.Identity) bool { return !released.Load() }
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
		policy: SessionShimReadoptionPolicy{
			Attempts: 1, Backoff: 2 * time.Second, KeepaliveInterval: 50 * time.Millisecond,
		},
		lineageLive: held, heldPastWindow: held,
	})
	d := f.daemon
	hello := f.lostEntry(t).controller.Hello()
	f.waitForOrphanArmed(t, readoptionGuard)
	cfg := d.sessionShimConfig()
	extensions := func() int { return d.sessionShimKeepaliveObservations(f.id).extensions }
	// The wait starts when the attempt before it has ended, which here is after
	// the release, however long the extensions take on a busy machine.
	ctx, cancel := context.WithTimeout(d.shims.recoveryCtx, readoptionGuard)
	defer cancel()
	prior := &sessionShimReadoptionRun{done: make(chan struct{})}
	atRelease := make(chan int, 1)
	go func() {
		for extensions() < 2 && ctx.Err() == nil {
			time.Sleep(5 * time.Millisecond)
		}
		released.Store(true)
		atRelease <- extensions()
		prior.endedAt = time.Now()
		close(prior.done)
	}()
	disposition, proceed := d.paceHeldSessionShimReadoption(ctx, f.registry, cfg, cfg.readoption(), f.id, hello, prior)
	if proceed || disposition != readoptionRefused {
		t.Fatalf("disposition=%d proceed=%v, want a refusal for a released session", disposition, proceed)
	}
	// One exchange may have been in flight at the release.
	if before, after := <-atRelease, extensions(); after > before+1 {
		t.Fatalf("extensions went from %d to %d after the release", before, after)
	}
}
