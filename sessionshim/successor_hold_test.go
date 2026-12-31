package sessionshim

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/fakeclock"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/shimwire"
)

// incidentOrphanDeadline is the orphan deadline the composing deployment ran
// with when a slow control plane cost live sessions their harnesses.
const incidentOrphanDeadline = 90 * time.Second

// startHeldShim starts one real, controllerless shim — the state a released
// shim is in while its successor launches — whose orphan deadline runs on clock.
func startHeldShim(t *testing.T, clock *fakeclock.Clock) (*Registry, *Shim, Identity) {
	t.Helper()
	return startHeldShimWith(t, clock, false)
}

func startHeldShimWith(t *testing.T, clock *fakeclock.Clock, refuseHolds bool) (*Registry, *Shim, Identity) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "shd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	reg, err := NewRegistry(dir + "/registry")
	if err != nil {
		t.Fatal(err)
	}
	id := Identity{OrgID: "org-hold", SessionID: "session-hold"}
	shim, err := Start(Options{
		Identity: id, Registry: reg, ProcessEpoch: 7,
		Spec:         ptyhost.Spec{Command: []string{"/bin/sh", "-c", `while IFS= read -r line; do printf 'ack:%s\n' "$line"; done`}},
		WorkareaPath: dir + "/workarea",
		Orphan:       OrphanPolicy{Deadline: incidentOrphanDeadline, TerminationGrace: 200 * time.Millisecond},
		Now:          clock.Now,
		AfterFunc:    func(d time.Duration, f func()) OrphanTimer { return clock.AfterFunc(d, f) },
		refuseHolds:  refuseHolds,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		_ = shim.Terminate(ctx)
	})
	return reg, shim, id
}

func holdOnce(t *testing.T, reg *Registry, id Identity, holder string, generation uint64, cancel bool) (HoldResult, error) {
	t.Helper()
	rec, err := reg.Get(id)
	if err != nil {
		t.Fatalf("registry get: %v", err)
	}
	opts := HoldOptions{HolderID: holder, HolderGeneration: generation, KeepAliveOptions: KeepAliveOptions{Timeout: healthyTimeout}}
	if cancel {
		return CancelHeldOrphan(context.Background(), rec, opts)
	}
	return HoldOrphan(context.Background(), rec, opts)
}

// settle gives timer callbacks fired by an Advance a moment to take s.mu.
func settle() { time.Sleep(20 * time.Millisecond) }

func shimPhase(s *Shim) shimwire.Phase {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.phase
}

func harnessReaped(s *Shim) bool {
	select {
	case <-s.TerminalDone():
		return true
	default:
		return false
	}
}

// awaitReap waits until the shim has recorded the end of its harness. The record is
// synced to disk, which can take most of a minute on a busy machine, so the limit is
// only a guard against a hang.
func awaitReap(t *testing.T, shim *Shim, failure string) {
	t.Helper()
	select {
	case <-shim.TerminalDone():
	case <-time.After(healthyTimeout):
		t.Fatal(failure)
	}
}

// TestSuccessorHoldKeepsHarnessPastOrphanDeadline drives the shim through an
// outage far longer than its 90 s deadline while a successor renews its hold.
// Without the hold the deadline reaps the harness at 90 s.
func TestSuccessorHoldKeepsHarnessPastOrphanDeadline(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		outage  time.Duration
		renewal time.Duration
	}{
		{name: "outage of 300s renewed every 30s", outage: 300 * time.Second, renewal: 30 * time.Second},
		{name: "outage of 200s renewed every 80s", outage: 200 * time.Second, renewal: 80 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := fakeclock.New(time.Unix(1_800_000_000, 0))
			reg, shim, id := startHeldShim(t, clock)
			first, err := holdOnce(t, reg, id, "successor-a", 0, false)
			if err != nil {
				t.Fatalf("first hold: %v", err)
			}
			if first.Hello.SessionID != id.SessionID || first.Hello.ProcessEpoch != 7 {
				t.Fatalf("hold hello = %+v, want the held incarnation", first.Hello)
			}
			for elapsed := time.Duration(0); elapsed < tc.outage; elapsed += tc.renewal {
				clock.Advance(tc.renewal)
				settle()
				if harnessReaped(shim) {
					t.Fatalf("harness reaped %s into a held outage", elapsed+tc.renewal)
				}
				if _, err := holdOnce(t, reg, id, "successor-a", first.Generation, false); err != nil {
					t.Fatalf("renew at %s: %v", elapsed+tc.renewal, err)
				}
			}
			if got := shimPhase(shim); got != shimwire.PhaseOrphaned {
				t.Fatalf("phase after held outage = %q, want orphaned (visibly pending)", got)
			}
			// The successor stops renewing: the hold lapses one deadline
			// after its last renewal and the ordinary reap runs.
			clock.Advance(incidentOrphanDeadline)
			awaitReap(t, shim, "an unrenewed hold did not lapse into the ordinary reap")
		})
	}
}

// TestSuccessorHoldSerializesExpiryRenewalAndAdoption pins the races a stale
// or concurrent deadline firing can lose but never win.
func TestSuccessorHoldSerializesExpiryRenewalAndAdoption(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		run  func(t *testing.T, clock *fakeclock.Clock, reg *Registry, shim *Shim, id Identity)
	}{
		{
			name: "firing from before a renewal is fenced",
			run: func(t *testing.T, _ *fakeclock.Clock, reg *Registry, shim *Shim, id Identity) {
				shim.mu.Lock()
				stale := shim.orphanEpisode
				shim.mu.Unlock()
				if _, err := holdOnce(t, reg, id, "successor-a", 0, false); err != nil {
					t.Fatal(err)
				}
				shim.onOrphanDeadline(stale)
			},
		},
		{
			name: "current firing while the hold is live defers",
			run: func(t *testing.T, clock *fakeclock.Clock, reg *Registry, shim *Shim, id Identity) {
				if _, err := holdOnce(t, reg, id, "successor-a", 0, false); err != nil {
					t.Fatal(err)
				}
				clock.Advance(30 * time.Second)
				shim.mu.Lock()
				current := shim.orphanEpisode
				shim.mu.Unlock()
				shim.onOrphanDeadline(current)
			},
		},
		{
			name: "stale firing after adoption cannot kill the adopted harness",
			run: func(t *testing.T, clock *fakeclock.Clock, reg *Registry, shim *Shim, id Identity) {
				if _, err := holdOnce(t, reg, id, "successor-a", 0, false); err != nil {
					t.Fatal(err)
				}
				shim.mu.Lock()
				stale := shim.orphanEpisode
				shim.mu.Unlock()
				result, err := Adopt(context.Background(), AdoptOptions{Registry: reg, ControllerID: "successor-a", DialTimeout: healthyTimeout})
				if err != nil || len(result.Adopted) != 1 {
					t.Fatalf("Adopt = %+v, %v", result, err)
				}
				t.Cleanup(func() { result.Close() })
				clock.Advance(10 * incidentOrphanDeadline)
				shim.onOrphanDeadline(stale)
				if _, err := holdOnce(t, reg, id, "successor-b", 0, false); !errors.Is(err, ErrKeepAliveRefused) {
					t.Fatalf("hold on an adopted shim = %v, want refused", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := fakeclock.New(time.Unix(1_800_000_000, 0))
			reg, shim, id := startHeldShim(t, clock)
			tc.run(t, clock, reg, shim, id)
			settle()
			if harnessReaped(shim) {
				t.Fatal("a stale or held deadline firing reaped the harness")
			}
		})
	}
}

// TestSuccessorHoldCompetingSuccessorsAndCancel covers supersession and the
// local cancel path while nobody can adopt.
func TestSuccessorHoldCompetingSuccessorsAndCancel(t *testing.T) {
	t.Parallel()
	clock := fakeclock.New(time.Unix(1_800_000_000, 0))
	reg, shim, id := startHeldShim(t, clock)
	older, err := holdOnce(t, reg, id, "successor-old", 0, false)
	if err != nil {
		t.Fatalf("old successor hold: %v", err)
	}
	newer, err := holdOnce(t, reg, id, "successor-new", 0, false)
	if err != nil {
		t.Fatalf("newer successor hold: %v", err)
	}
	if newer.Generation <= older.Generation {
		t.Fatalf("holder generations %d then %d, want strictly increasing", older.Generation, newer.Generation)
	}
	if _, err := holdOnce(t, reg, id, "successor-old", older.Generation, false); !errors.Is(err, ErrHoldSuperseded) {
		t.Fatalf("older successor renewal = %v, want ErrHoldSuperseded", err)
	}
	if _, err := holdOnce(t, reg, id, "successor-old", older.Generation, true); !errors.Is(err, ErrHoldSuperseded) {
		t.Fatalf("older successor cancel = %v, want ErrHoldSuperseded", err)
	}
	for i := 0; i < 4; i++ {
		clock.Advance(60 * time.Second)
		settle()
		if harnessReaped(shim) {
			t.Fatal("harness reaped while the newer successor's hold was renewed")
		}
		if _, err := holdOnce(t, reg, id, "successor-new", newer.Generation, false); err != nil {
			t.Fatalf("newer successor renewal: %v", err)
		}
	}
	result, err := holdOnce(t, reg, id, "successor-new", newer.Generation, true)
	if err != nil || !result.Cancelled {
		t.Fatalf("local cancel during hold = %+v, %v", result, err)
	}
	awaitReap(t, shim, "cancel during hold did not reap the harness")
	if _, err := reg.GetTombstone(id); err != nil {
		t.Fatalf("cancel left no terminal tombstone: %v", err)
	}
}

// TestSuccessorHoldOrdersHoldersWithoutAWallClock covers holder ordering: a
// live successor arriving after a crashed one wins whatever either clock
// read, and two holders are never both honoured.
func TestSuccessorHoldOrdersHoldersWithoutAWallClock(t *testing.T) {
	t.Parallel()
	clock := fakeclock.New(time.Unix(1_800_000_000, 0))
	reg, shim, id := startHeldShim(t, clock)
	crashed, err := holdOnce(t, reg, id, "successor-crashed", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(30 * time.Second)
	live, err := holdOnce(t, reg, id, "successor-live", 0, false)
	if err != nil {
		t.Fatalf("the only live successor was refused: %v", err)
	}
	for i := 0; i < 4; i++ {
		clock.Advance(30 * time.Second)
		settle()
		if _, err := holdOnce(t, reg, id, "successor-live", live.Generation, false); err != nil {
			t.Fatalf("live successor renewal %d: %v", i, err)
		}
	}
	if harnessReaped(shim) {
		t.Fatal("harness reaped although the live successor kept renewing")
	}
	if _, err := holdOnce(t, reg, id, "successor-crashed", crashed.Generation, false); !errors.Is(err, ErrHoldSuperseded) {
		t.Fatalf("stale holder renewal = %v, want ErrHoldSuperseded", err)
	}
	if !live.OrphanedSince.Equal(time.Unix(1_800_000_000, 0)) {
		t.Fatalf("orphanedSince = %v, want the controller-loss instant", live.OrphanedSince)
	}
}

// TestSuccessorHoldAgainstAShimThatPredatesHolds pins compatibility with an
// older shim: the hold is refused as malformed (ErrHoldUnsupported) and the
// plain keepalive still extends the deadline.
func TestSuccessorHoldAgainstAShimThatPredatesHolds(t *testing.T) {
	t.Parallel()
	clock := fakeclock.New(time.Unix(1_800_000_000, 0))
	reg, shim, id := startHeldShimWith(t, clock, true)
	if _, err := holdOnce(t, reg, id, "successor", 0, false); !errors.Is(err, ErrHoldUnsupported) {
		t.Fatalf("hold against an old shim = %v, want ErrHoldUnsupported", err)
	}
	rec, err := reg.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		clock.Advance(60 * time.Second)
		settle()
		if _, err := KeepAlive(context.Background(), rec, KeepAliveOptions{}); err != nil {
			t.Fatalf("plain keepalive fallback %d: %v", i, err)
		}
	}
	if harnessReaped(shim) {
		t.Fatal("old shim reaped although the fallback keepalive renewed it")
	}
}

// TestSuccessorHoldCeilingBoundsTheHarness pins the hold ceiling: no holder,
// renewing or new, extends the harness once the ceiling has passed since the
// shim lost its controller, and the last honoured hold then lapses as usual.
func TestSuccessorHoldCeilingBoundsTheHarness(t *testing.T) {
	t.Parallel()
	clock := fakeclock.New(time.Unix(1_800_000_000, 0))
	reg, shim, id := startHeldShim(t, clock)
	rec, err := reg.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	const ceiling = 200 * time.Second
	hold := func(holder string, generation uint64) (HoldResult, error) {
		return HoldOrphan(context.Background(), rec, HoldOptions{
			HolderID: holder, HolderGeneration: generation, Ceiling: ceiling, KeepAliveOptions: KeepAliveOptions{Timeout: healthyTimeout},
		})
	}
	first, err := hold("successor", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Duration{60 * time.Second, 120 * time.Second, 180 * time.Second} {
		clock.Advance(at - clock.Now().Sub(time.Unix(1_800_000_000, 0)))
		settle()
		if _, err := hold("successor", first.Generation); err != nil {
			t.Fatalf("renewal at %s: %v", at, err)
		}
	}
	clock.Advance(60 * time.Second) // 240 s after controller loss
	settle()
	if _, err := hold("successor", first.Generation); !errors.Is(err, ErrHoldCeilingReached) {
		t.Fatalf("renewal past the ceiling = %v, want ErrHoldCeilingReached", err)
	}
	if _, err := hold("late-successor", 0); !errors.Is(err, ErrHoldCeilingReached) {
		t.Fatalf("new hold past the ceiling = %v, want ErrHoldCeilingReached", err)
	}
	if harnessReaped(shim) {
		t.Fatal("harness reaped before the last honoured hold lapsed")
	}
	clock.Advance(31 * time.Second) // 271 s: one deadline after the 180 s renewal
	awaitReap(t, shim, "harness still running after the last hold before the ceiling lapsed")
}

// TestAHoldEndsWithItsContext: a daemon that stops does not wait for the answer of
// a silent shim.
func TestAHoldEndsWithItsContext(t *testing.T) {
	t.Parallel()
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	dir, err := os.MkdirTemp("/tmp", "hold")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := dir + "/silent.sock"
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	device, inode, err := statSocket(socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan struct{})
	defer close(ended)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		cancel()
		<-ended
	}()
	const timeout = time.Minute
	began := time.Now()
	_, err = HoldOrphan(ctx, Record{SocketPath: socket, SocketDevice: device, SocketInode: inode}, HoldOptions{
		HolderID: "controller", KeepAliveOptions: KeepAliveOptions{Timeout: timeout},
	})
	if !errors.Is(err, ErrKeepAliveUnobservable) || time.Since(began) >= timeout {
		t.Errorf("the hold ended after %v with %v", time.Since(began), err)
	}
}

func TestHoldDuringRecordSync(t *testing.T) {
	clock := fakeclock.New(time.Unix(1_800_000_000, 0))
	reg, shim, id := startHeldShim(t, clock)
	rec, err := reg.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	shim.recordMu.Lock()
	defer shim.recordMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
	defer cancel()
	for range 2 {
		clock.Advance(time.Second)
		result, err := HoldOrphan(ctx, rec, HoldOptions{HolderID: "successor"})
		if err != nil {
			t.Fatal("hold did not complete while the record writer was blocked")
		}
		fresh, err := NewRegistry(reg.Dir())
		if err != nil {
			t.Fatal(err)
		}
		got, err := fresh.Get(id)
		if err != nil || !got.OrphanDeadline().Equal(result.Deadline) {
			t.Fatalf("get deadline %v, want %v: %v", got.OrphanDeadline(), result.Deadline, err)
		}
		entries, err := fresh.Scan()
		if err != nil || len(entries) != 1 || entries[0].Err != nil || !entries[0].Record.OrphanDeadline().Equal(result.Deadline) {
			t.Fatalf("scan missed confirmed deadline: %v", err)
		}
	}

	clock.Advance(time.Second)
	deadline, err := KeepAlive(ctx, rec, KeepAliveOptions{})
	if err != nil {
		t.Fatal("keepalive blocked behind a pending hold")
	}
	shim.recordMu.Unlock()
	defer shim.recordMu.Lock()
	for limit := time.Now().Add(testlimit.Hang); time.Now().Before(limit); time.Sleep(time.Millisecond) {
		_, err := reg.readEntry(holdName(id, rec.ShimID, rec.ProcessEpoch))
		if errors.Is(err, os.ErrNotExist) {
			got, err := reg.Get(id)
			if err != nil || !got.OrphanDeadline().Equal(deadline) {
				t.Fatal("flush lost the latest deadline")
			}
			return
		}
	}
	t.Fatal("pending deadline never flushed")
}

func TestHoldWriteFailure(t *testing.T) {
	clock := fakeclock.New(time.Unix(1_800_000_000, 0))
	reg, shim, id := startHeldShim(t, clock)
	rec, err := reg.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	path := reg.Dir() + "/" + holdName(id, rec.ShimID, rec.ProcessEpoch)
	clock.Advance(time.Second)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := HoldOrphan(t.Context(), rec, HoldOptions{HolderID: "a", KeepAliveOptions: KeepAliveOptions{Timeout: healthyTimeout}}); !errors.Is(err, ErrKeepAliveRefused) {
		t.Fatal("unpublished hold was not refused")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	clock.Advance(incidentOrphanDeadline - time.Second)
	awaitReap(t, shim, "failed hold extended timer")
}

func TestHoldSurvivesFailedFlush(t *testing.T) {
	clock := fakeclock.New(time.Unix(1_800_000_000, 0))
	reg, shim, id := startHeldShim(t, clock)
	clock.Advance(time.Second)
	shim.recordMu.Lock()
	shim.resumeKey = &ResumeKey{} // fail full record validation
	shim.recordMu.Unlock()
	result, err := holdOnce(t, reg, id, "a", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	for limit := time.Now().Add(testlimit.Hang); ; time.Sleep(time.Millisecond) {
		shim.recordMu.Lock()
		shim.mu.Lock()
		queued := shim.holdFlushQueued
		shim.mu.Unlock()
		if !queued {
			shim.resumeKey = nil
		}
		shim.recordMu.Unlock()
		if !queued {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("flush never ran")
		}
	}
	got, err := reg.Get(id)
	if err != nil || !got.OrphanDeadline().Equal(result.Deadline) {
		t.Fatal("failed flush lost confirmed deadline")
	}
	path := reg.Dir() + "/" + holdName(id, got.ShimID, got.ProcessEpoch)
	adopted, err := Adopt(t.Context(), AdoptOptions{Registry: reg, ControllerID: "a"})
	if err != nil || len(adopted.Adopted) != 1 {
		t.Fatal("adoption failed")
	}
	defer adopted.Close()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("adoption retained pending hold")
	}
	if err := os.WriteFile(path, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Get(id); !errors.Is(err, ErrRecordInvalid) {
		t.Fatal("accepted torn deadline")
	}
	if err := shim.Terminate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("terminal hold left behind")
	}
}
