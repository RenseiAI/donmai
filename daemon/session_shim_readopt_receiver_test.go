package daemon

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

var errStrictReceiver = errors.New("strict receiver")

// strictReceiver is a receiver of adoptions that refuses a batch while any
// session is between its preparation and its adoption, and a batch that names an
// adoption which is not the session's latest.
type strictReceiver struct {
	mu     sync.Mutex
	open   map[sessionshim.Identity]bool
	latest map[sessionshim.Identity]uint64
	stale  []string
	// refuse counts the batches still to be refused for no reason of their own.
	refuse    int
	committed SessionShimAdoptionBatch
	// prepared runs before each preparation is answered.
	prepared func(sessionshim.Identity)
	// adoption may fail one adoption, before or after it is committed.
	adoption func(id sessionshim.Identity, commit func()) error
}

// install puts r in front of f's embedder. Every session f holds is committed.
func (r *strictReceiver) install(t *testing.T, f *readoptIsolationFixture) {
	t.Helper()
	r.open, r.latest = make(map[sessionshim.Identity]bool), make(map[sessionshim.Identity]uint64)
	for _, id := range f.ids {
		r.latest[id] = f.entry(t, id).adoption.ControllerGeneration
	}
	cfg := &f.daemon.opts.SessionShim
	prepare, adopt, batch := cfg.PrepareAdoption, cfg.OnAdoption, cfg.OnAdoptionBatch
	cfg.PrepareAdoption = func(ctx context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
		if r.prepared != nil {
			r.prepared(p.Identity)
		}
		r.mu.Lock()
		r.open[p.Identity] = true
		r.mu.Unlock()
		return prepare(ctx, p)
	}
	cfg.OnAdoption = func(ctx context.Context, evidence SessionShimAdoptionEvidence) (SessionShimAdoptionReceipt, error) {
		receipt, err := adopt(ctx, evidence)
		if err != nil {
			return receipt, err
		}
		commit := func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.open[evidence.Identity] = false
			r.latest[evidence.Identity] = evidence.ControllerGeneration
		}
		if r.adoption != nil {
			if err := r.adoption(evidence.Identity, commit); err != nil {
				return SessionShimAdoptionReceipt{}, err
			}
			return receipt, nil
		}
		commit()
		return receipt, nil
	}
	cfg.OnAdoptionBatch = func(ctx context.Context, b SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		if err := r.check(b); err != nil {
			return SessionShimAdoptionBatchReceipt{}, err
		}
		return batch(ctx, b)
	}
	f.daemon.refreshSessionShimIdentity()
}

func (r *strictReceiver) check(b SessionShimAdoptionBatch) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	named := make(map[sessionshim.Identity]uint64, len(r.latest))
	for _, outcome := range b.Adopted {
		named[outcome.Evidence.Identity] = outcome.Evidence.ControllerGeneration
	}
	for _, q := range b.Quarantined {
		named[sessionshim.Identity{OrgID: q.OrgID, SessionID: q.SessionID}] = q.ControllerGeneration
	}
	if !maps.Equal(named, r.latest) {
		r.stale = append(r.stale, fmt.Sprintf("named %v, committed %v", named, r.latest))
		return fmt.Errorf("%w: the batch names an adoption that is not the latest", errStrictReceiver)
	}
	for id, open := range r.open {
		if open {
			return fmt.Errorf("%w: %s is between preparation and adoption", errStrictReceiver, id)
		}
	}
	if r.refuse > 0 {
		r.refuse--
		return fmt.Errorf("%w: refused by the test", errStrictReceiver)
	}
	r.committed = cloneSessionShimAdoptionBatch(b)
	return nil
}

func (r *strictReceiver) staleBatches() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.stale...)
}

var fastReadoption = SessionShimReadoptionPolicy{
	Mode: ReadoptionLineageLive, Backoff: 20 * time.Millisecond,
	BackoffCap: 100 * time.Millisecond, Window: readoptionNever, AttemptTimeout: readoptionNever,
}

// TestSessionsDroppedTogetherReconnect loses the carriers of all sessions at
// once, as after a relay restart. All are prepared before the first one is
// adopted, so the receiver must refuse the first batches.
func TestSessionsDroppedTogetherReconnect(t *testing.T) {
	t.Parallel()
	for _, sessions := range []int{2, 6} {
		t.Run(fmt.Sprintf("%d sessions", sessions), func(t *testing.T) {
			t.Parallel()
			f := newReadoptIsolationFixture(t, fastReadoption)
			for i := len(f.ids); i < sessions; i++ {
				f.launch(t, fmt.Sprintf("dropped-%d", i))
			}
			var (
				mu    sync.Mutex
				first = make(map[sessionshim.Identity]bool)
				allIn = make(chan struct{})
			)
			receiver := &strictReceiver{adoption: func(_ sessionshim.Identity, commit func()) error {
				<-allIn
				commit()
				return nil
			}}
			receiver.install(t, f)
			prepare := f.daemon.opts.SessionShim.PrepareAdoption
			f.daemon.opts.SessionShim.PrepareAdoption = func(ctx context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
				prepared, err := prepare(ctx, p)
				mu.Lock()
				defer mu.Unlock()
				if !first[p.Identity] {
					first[p.Identity] = true
					if len(first) == sessions {
						close(allIn)
					}
				}
				return prepared, err
			}
			f.daemon.refreshSessionShimIdentity()

			pids := make(map[sessionshim.Identity]int)
			generations := make(map[sessionshim.Identity]shimwire.Generation)
			for _, id := range f.ids {
				entry := f.entry(t, id)
				pids[id], generations[id] = entry.controller.Hello().HarnessPID, entry.controller.Generation()
			}
			for _, id := range f.ids {
				f.loseCarrier(t, id)
			}
			waitFor(t, readoptionGuard, "every session to reconnect", func() bool {
				// The next session is prepared once a heartbeat has confirmed the
				// one before it.
				if projection, err := f.daemon.SessionShimHeartbeatProjection(f.orgID); err == nil {
					f.daemon.AcknowledgeSessionShimRecoveryHeartbeat(f.orgID, projection)
				}
				for id, generation := range generations {
					if !f.readopted(id, generation) {
						return false
					}
				}
				return true
			})
			if stale := receiver.staleBatches(); len(stale) != 0 {
				t.Fatalf("%d batches named an adoption that is not the latest, the first: %s", len(stale), stale[0])
			}
			for _, id := range f.ids {
				if got := f.entry(t, id).controller.Hello().HarnessPID; got != pids[id] {
					t.Fatalf("%s: harness pid = %d, want the original %d", id, got, pids[id])
				}
				f.exchange(t, id, "after-the-drop")
			}
			if q := f.daemon.QuarantinedSessions(); len(q) != 0 {
				t.Fatalf("quarantined = %+v, want none", q)
			}
		})
	}
}

// TestAnUncommittedReadoptionIsNotClaimed fails one adoption before the receiver
// commits it, or after it with an answer that does not say so. The daemon must go
// on naming the adoption it knows to be committed until a later one succeeds.
func TestAnUncommittedReadoptionIsNotClaimed(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		committed bool
	}{{"refused", false}, {"outcome unknown", true}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newReadoptIsolationFixture(t, fastReadoption)
			id := f.ids[0]
			before := f.entry(t, id).adoption.ControllerGeneration
			var (
				mu     sync.Mutex
				failed bool
				named  []uint64
			)
			receiver := &strictReceiver{
				adoption: func(_ sessionshim.Identity, commit func()) error {
					mu.Lock()
					defer mu.Unlock()
					if !failed {
						failed = true
						if test.committed {
							commit()
						}
						return errStrictReceiver
					}
					commit()
					return nil
				},
				prepared: func(id sessionshim.Identity) {
					entry, err := f.daemon.adoptedShimEntry(id.OrgID, id.SessionID)
					mu.Lock()
					defer mu.Unlock()
					if err == nil && failed {
						named = append(named, entry.adoption.ControllerGeneration)
					}
				},
			}
			receiver.install(t, f)
			generation := f.entry(t, id).controller.Generation()
			f.loseCarrier(t, id)
			waitFor(t, readoptionGuard, "the session to reconnect", func() bool { return f.readopted(id, generation) })
			mu.Lock()
			defer mu.Unlock()
			if len(named) == 0 || named[0] != before {
				t.Fatalf("adoption named after the failure = %v, want generation %d", named, before)
			}
			if stale := receiver.staleBatches(); len(stale) != 0 {
				t.Fatalf("batches named an adoption that is not the latest: %v", stale)
			}
		})
	}
}

// TestAQuarantineNamesTheCommittedAdoption gives a session up after its adoption
// was committed and its batch refused. The row must name that adoption, or the
// receiver refuses every later batch of the organization.
func TestAQuarantineNamesTheCommittedAdoption(t *testing.T) {
	t.Parallel()
	const attempts = 2
	f := newReadoptIsolationFixture(t, SessionShimReadoptionPolicy{
		Attempts: attempts, Backoff: 20 * time.Millisecond, AttemptTimeout: readoptionNever,
	}, func(cfg *SessionShimConfig) { cfg.ReadoptionHeldPastWindow = nil })
	receiver := &strictReceiver{refuse: attempts}
	receiver.install(t, f)
	f.loseCarrier(t, f.ids[0])
	waitFor(t, readoptionGuard, "the quarantine to be published", func() bool {
		receiver.mu.Lock()
		defer receiver.mu.Unlock()
		return len(receiver.committed.Quarantined) == 1
	})
	if stale := receiver.staleBatches(); len(stale) != 0 {
		t.Fatalf("batches named an adoption that is not the latest: %v", stale)
	}
}
