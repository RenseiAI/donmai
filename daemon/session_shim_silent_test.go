package daemon

import (
	"context"
	"os"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

// silence stops the processes of these shims, so that they accept a connection and
// never answer it, until the returned func is called.
func (h *setupHost) silence(ids ...sessionshim.Identity) (answer func()) {
	h.t.Helper()
	registry, err := sessionshim.NewRegistry(h.launcher.registry)
	if err != nil {
		h.t.Fatal(err)
	}
	var pids []int
	answer = sync.OnceFunc(func() {
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGCONT)
		}
	})
	h.t.Cleanup(answer)
	for _, id := range ids {
		rec, err := registry.Get(id)
		if err != nil {
			h.t.Fatal(err)
		}
		if err := syscall.Kill(rec.PID, syscall.SIGSTOP); err != nil {
			h.t.Fatal(err)
		}
		pids = append(pids, rec.PID)
	}
	return answer
}

// hide makes one shim unreachable until the returned func is called. No connection
// at all is as silent as an unanswered one, and costs the adoption pass no waiting.
func (h *setupHost) hide(id sessionshim.Identity) (restore func()) {
	h.t.Helper()
	registry, err := sessionshim.NewRegistry(h.launcher.registry)
	if err != nil {
		h.t.Fatal(err)
	}
	rec, err := registry.Get(id)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := os.Rename(rec.SocketPath, rec.SocketPath+".hidden"); err != nil {
		h.t.Fatal(err)
	}
	return func() {
		if err := os.Rename(rec.SocketPath+".hidden", rec.SocketPath); err != nil {
			h.t.Error(err)
		}
	}
}

// heldUntil returns the deadline of every held session.
func (s *setupDaemon) heldUntil() map[sessionshim.Identity]time.Time {
	shims := s.daemon.shims
	shims.mu.RLock()
	defer shims.mu.RUnlock()
	held := map[sessionshim.Identity]time.Time{}
	for id, p := range shims.pendingHolds {
		held[id] = p.deadline
	}
	return held
}

// heldWhenWaiting is heldUntil at the moment the daemon waits for a silent shim.
func (s *setupDaemon) heldWhenWaiting() map[sessionshim.Identity]time.Time {
	s.t.Helper()
	shims := s.daemon.shims
	waitFor(s.t, readoptionGuard, "the daemon to wait for the silent shim", func() bool {
		shims.mu.RLock()
		defer shims.mu.RUnlock()
		return !shims.silentWaitEnds.IsZero()
	})
	return s.heldUntil()
}

// TestASilentShimIsWaitedForBeforeAnythingIsPrepared covers a start with shims
// that do not answer, several sessions and slow commits. A preparation can
// expire, so the wait must be over before the first one is made.
func TestASilentShimIsWaitedForBeforeAnythingIsPrepared(t *testing.T) {
	t.Parallel()
	const (
		sessions = 3
		commit   = 300 * time.Millisecond
		// The silent shim starts its orphan deadline at its last answer, before the
		// wait begins, and has to outlive the wait and the commits after it, also on
		// a machine that stands still for a few seconds. The other sessions are asked
		// again after a third of the deadline and get three seconds to answer, which
		// has to fit into the wait.
		neverAnswers     = 20 * time.Second
		neverAnswersWait = 12 * time.Second
	)
	for _, test := range []struct {
		name string
		// silent is how many shims do not answer.
		silent int
		// answers makes them answer after they were asked more than once.
		answers bool
		limit   time.Duration
		// deadline is the orphan deadline of the shims.
		deadline time.Duration
	}{
		{name: "one that answers late", silent: 1, answers: true, limit: readoptionGuard, deadline: readoptionGuard},
		{name: "several that answer late", silent: 2, answers: true, limit: readoptionGuard, deadline: readoptionGuard},
		{name: "one that never answers", silent: 1, limit: neverAnswersWait, deadline: neverAnswers},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newSetupHost(t, sessions, test.deadline)
			s := h.successor("successor")
			s.daemon.shims.silentLimit = test.limit
			h.release()
			s.run()
			var answer func()
			if test.answers {
				answer = h.silence(h.ids[:test.silent]...)
			} else {
				h.hide(h.ids[0])
			}

			var (
				mu          sync.Mutex
				prepared    = map[sessionshim.Identity]time.Time{}
				first       time.Time
				quarantined []sessionshim.QuarantinedSession
			)
			cfg := s.setup(func(cfg *SessionShimConfig) {
				prepare, adopt, batch := cfg.PrepareAdoption, cfg.OnAdoption, cfg.OnAdoptionBatch
				cfg.CallbackTimeout = readoptionGuard
				cfg.PrepareAdoption = func(ctx context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
					mu.Lock()
					prepared[p.Identity] = time.Now()
					if first.IsZero() {
						first = time.Now()
					}
					mu.Unlock()
					return prepare(ctx, p)
				}
				cfg.OnAdoption = func(ctx context.Context, evidence SessionShimAdoptionEvidence) (SessionShimAdoptionReceipt, error) {
					time.Sleep(commit)
					return adopt(ctx, evidence)
				}
				cfg.OnAdoptionBatch = func(ctx context.Context, b SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
					mu.Lock()
					quarantined = append(quarantined, b.Quarantined...)
					mu.Unlock()
					return batch(ctx, b)
				}
			})
			began := time.Now()
			installed := make(chan error, 1)
			go func() { installed <- s.daemon.InstallSessionShimComposition(context.Background(), cfg) }()
			if test.answers {
				waitFor(t, readoptionGuard, "every silent shim to be asked twice", func() bool {
					s.daemon.shims.mu.RLock()
					defer s.daemon.shims.mu.RUnlock()
					return !slices.ContainsFunc(h.ids[:test.silent], func(id sessionshim.Identity) bool {
						return s.daemon.shims.pendingHolds[id].failures < 2
					})
				})
				mu.Lock()
				if len(prepared) != 0 {
					t.Errorf("%d session(s) prepared while a shim was silent", len(prepared))
				}
				mu.Unlock()
				answer()
			}
			if !test.answers {
				atStart := s.heldWhenWaiting()
				// A shim on a busy machine can take longer to answer than the daemon
				// listens. It has started its deadline anew all the same, so a failed
				// renewal counts as well.
				renewed := func() bool {
					s.daemon.shims.mu.RLock()
					defer s.daemon.shims.mu.RUnlock()
					return time.Now().Before(s.daemon.shims.silentWaitEnds) && !slices.ContainsFunc(h.ids[test.silent:], func(id sessionshim.Identity) bool {
						hold := s.daemon.shims.pendingHolds[id]
						return hold.failures == 0 && !hold.deadline.After(atStart[id])
					})
				}
				seen := false
				waitFor(t, readoptionGuard, "the end of the wait", func() bool {
					seen = seen || renewed()
					mu.Lock()
					defer mu.Unlock()
					return seen || !first.IsZero()
				})
				if !seen {
					t.Error("the other sessions were not renewed while the daemon waited")
				}
			}
			if err := <-installed; err != nil {
				t.Fatalf("install: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if test.answers {
				if len(quarantined) != 0 {
					t.Fatalf("published as quarantined = %+v, want none", quarantined)
				}
				s.requireServing(h.ids...)
				return
			}
			if waited := first.Sub(began); waited < test.limit {
				t.Fatalf("the first session was prepared after %v, want the silent shim to get %v", waited, test.limit)
			}
			if len(quarantined) != test.silent || quarantined[0].SessionID != h.ids[0].SessionID {
				t.Fatalf("published as quarantined = %+v, want the silent session", quarantined)
			}
			s.requireServing(h.ids[test.silent:]...)
		})
	}
}

// TestTheWaitForASilentShimEndsEarly covers what ends the wait before its limit.
func TestTheWaitForASilentShimEndsEarly(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		holdLimit time.Duration
		cancel    bool
		stop      bool
	}{
		{name: "a cancelled install", cancel: true},
		{name: "a stop of the daemon", stop: true},
		{name: "the announced limit", holdLimit: 5 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			const long = 10 * time.Minute
			h := newSetupHost(t, 2, long)
			s := h.successor("successor", func(o *Options) { o.SessionShimPendingSetup.HoldLimit = test.holdLimit })
			s.daemon.shims.silentLimit = long
			h.release()
			s.run()
			h.hide(h.ids[0])
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = s.daemon.InstallSessionShimComposition(ctx, s.setup())
			}()
			s.heldWhenWaiting()
			if test.cancel {
				cancel()
			}
			if test.stop {
				go s.stop()
			}
			select {
			case <-done:
			case <-time.After(readoptionGuard):
				t.Fatal("the install still waits for the silent shim")
			}
			if test.holdLimit != 0 {
				s.requireServing(h.ids[1])
			}
		})
	}
}

// TestASessionTakenDuringTheWaitIsLeftAlone: while the daemon waits for a silent
// shim, a newer daemon adopts a session that did answer.
func TestASessionTakenDuringTheWaitIsLeftAlone(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 2, readoptionGuard)
	s := h.successor("successor")
	s.daemon.shims.silentLimit = readoptionGuard
	h.release()
	s.run()
	answer := h.hide(h.ids[0])
	installed := make(chan error, 1)
	go func() { installed <- s.daemon.InstallSessionShimComposition(context.Background(), s.setup()) }()
	s.heldWhenWaiting()
	registry, err := sessionshim.NewRegistry(h.launcher.registry)
	if err != nil {
		t.Fatal(err)
	}
	newer, err := sessionshim.Adopt(context.Background(), sessionshim.AdoptOptions{
		Registry: registry, ControllerID: "controller-newer",
		Filter: func(id sessionshim.Identity) bool { return id == h.ids[1] },
	})
	t.Cleanup(newer.Close)
	answer()
	if err != nil || len(newer.Adopted) != 1 {
		t.Fatalf("adopt = %+v, %v", newer, err)
	}
	if err := <-installed; err != nil {
		t.Fatalf("install: %v", err)
	}
	if newer.Adopted[0].Closed() {
		t.Error("the newer daemon lost its session")
	}
	h.requireServingWithout(s, h.ids[1])
}

// TestAShimSilentAtItsFirstHoldIsWaitedFor: a shim has not answered at all yet, so
// the daemon does not hold its session and knows no deadline of it.
func TestAShimSilentAtItsFirstHoldIsWaitedFor(t *testing.T) {
	t.Parallel()
	d, rec, registry := newSilentShim(t, readoptionGuard)
	rec.OrphanDeadlineUnixNano = 0
	h := newSessionShimSuccessorHold(d, registry, d.sessionShimConfig())
	h.renewalFailed(rec, true, context.DeadlineExceeded)
	if pendingCount(d) != 0 || !h.hasUnplaced() {
		t.Fatalf("held = %d, to be asked = %v before the wait", pendingCount(d), h.hasUnplaced())
	}
	h.awaitSilent(context.Background())
	if pendingCount(d) != 1 || h.hasUnplaced() {
		t.Fatalf("held = %d, to be asked = %v after the wait", pendingCount(d), h.hasUnplaced())
	}
}

// TestASilentShimIsWaitedForOnlyOnce: an install that is tried again has a new hold,
// but the wait is over for this daemon.
func TestASilentShimIsWaitedForOnlyOnce(t *testing.T) {
	t.Parallel()
	d, rec, registry := newSilentShim(t, time.Millisecond)
	if err := os.Rename(rec.SocketPath, rec.SocketPath+".hidden"); err != nil {
		t.Fatal(err)
	}
	var ends time.Time
	for attempt := range 2 {
		h := newSessionShimSuccessorHold(d, registry, d.sessionShimConfig())
		h.renewalFailed(rec, true, context.DeadlineExceeded)
		h.awaitSilent(context.Background())
		if len(h.silentRecords()) != 1 {
			t.Fatal("the shim is not silent")
		}
		d.shims.mu.RLock()
		got := d.shims.silentWaitEnds
		d.shims.mu.RUnlock()
		if attempt == 0 {
			ends = got
		}
		if got.IsZero() || !got.Equal(ends) {
			t.Fatalf("the wait of attempt %d ends at %v, want %v", attempt+1, got, ends)
		}
	}
}

// newSilentShim returns a daemon that waits for silent shims for limit, and the
// record of a released session it has not asked yet.
func newSilentShim(t *testing.T, limit time.Duration) (*Daemon, sessionshim.Record, *sessionshim.Registry) {
	t.Helper()
	f := newSuccessorFixture(t, 1)
	d := f.newDaemon("controller-successor")
	d.shims.silentLimit = limit
	registry, err := sessionshim.NewRegistry(f.registryDir)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := registry.Get(f.ids[0])
	if err != nil {
		t.Fatal(err)
	}
	return d, rec, registry
}

// TestASessionTakenBeforeItsExtraDialIsLeftAlone: a shim does not answer the first
// dials of an adoption pass, and a newer daemon holds it before the extra one.
func TestASessionTakenBeforeItsExtraDialIsLeftAlone(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 3, readoptionGuard)
	s := h.successor("successor")
	h.release()
	s.run()
	registry, err := sessionshim.NewRegistry(h.launcher.registry)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := registry.Scan()
	if err != nil || len(entries) != 3 {
		t.Fatalf("scan = %+v, %v", entries, err)
	}
	// The pass goes through the records in this order.
	first, stalled, last := entries[0].Record.Identity(), entries[1].Record, entries[2].Record.Identity()
	newer := sessionshim.HoldOptions{HolderID: "controller-newer"}
	var answer func()
	s.install(s.setup(func(cfg *SessionShimConfig) {
		prepare := cfg.PrepareAdoption
		cfg.PrepareAdoption = func(ctx context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
			switch {
			case p.Identity == first && answer == nil:
				answer = h.silence(stalled.Identity())
			case p.Identity == last && newer.HolderGeneration == 0:
				answer()
				held, err := sessionshim.HoldOrphan(ctx, stalled, newer)
				if err != nil {
					t.Errorf("the newer daemon's hold: %v", err)
				}
				newer.HolderGeneration = held.Generation
			}
			return prepare(ctx, p)
		}
	}))
	h.requireServingWithout(s, stalled.Identity())
	if s.quarantined(stalled.Identity()) {
		t.Error("the newer daemon's session is quarantined")
	}
	if _, err := sessionshim.HoldOrphan(context.Background(), stalled, newer); err != nil {
		t.Errorf("the newer daemon lost its hold: %v", err)
	}
}
