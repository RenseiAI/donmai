package attachclient

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/attachclient/attachtest"
	"github.com/RenseiAI/donmai/attachwire"
)

// This file pins ring recovery (recovery.go) against a relay that restarts and
// loses its ring/replay state while hosted sessions are live. Before it, the
// host answered a ring miss by re-sending its whole local ring from fromSeq 0
// with no gap declared; a restarted relay that cannot place that stream answers
// ring-miss again, and the host looped on a 30–60 s cadence forever while its
// harness kept running unviewable. The stub relay's SimulateRingLoss models that
// relay: it keeps answering ring-miss (WSS) or 409 (degraded) until the host
// declares the gap.

// statusLog records OnStatus reports.
type statusLog struct {
	mu  sync.Mutex
	all []AttachStatus
}

func (l *statusLog) record(st AttachStatus) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, st)
}

func (l *statusLog) snapshot() []AttachStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]AttachStatus(nil), l.all...)
}

func (l *statusLog) last() (AttachStatus, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.all) == 0 {
		return AttachStatus{}, false
	}
	return l.all[len(l.all)-1], true
}

func (l *statusLog) saw(state AttachState) bool {
	for _, st := range l.snapshot() {
		if st.State == state {
			return true
		}
	}
	return false
}

// hostedSession is one live RunHost bound to one room of a shared stub relay.
type hostedSession struct {
	room   *attachtest.Room
	sess   *fakeSession
	done   chan error
	kills  *atomic.Int64
	status *statusLog
}

// startHostedSessions runs one RunHost per room of a single stub relay.
func startHostedSessions(t *testing.T, relayCfg attachtest.Config, n int, degraded bool, mut func(*HostConfig)) (*attachtest.StubRelay, []*hostedSession) {
	t.Helper()
	relayCfg.RoomID = "room-0"
	for i := 1; i < n; i++ {
		relayCfg.ExtraRoomIDs = append(relayCfg.ExtraRoomIDs, fmt.Sprintf("room-%d", i))
	}
	relayCfg.RefuseWSS = degraded
	relay := attachtest.New(relayCfg)
	if err := relay.Start(); err != nil {
		t.Fatalf("relay start: %v", err)
	}
	t.Cleanup(func() { _ = relay.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	out := make([]*hostedSession, n)
	for i := range out {
		hs := &hostedSession{
			room:   relay.Room(fmt.Sprintf("room-%d", i)),
			sess:   newFakeSession(1),
			done:   make(chan error, 1),
			kills:  &atomic.Int64{},
			status: &statusLog{},
		}
		cfg := HostConfig{
			AttachURL:            hs.room.URL(),
			TokenSource:          staticToken(mkHostToken(testSessionID, 1, fmt.Sprintf("host-jti-%d", i), true), nil),
			Session:              hs.sess,
			BackoffMin:           5 * time.Millisecond,
			BackoffMax:           50 * time.Millisecond,
			RingMissRetryCeiling: 100 * time.Millisecond,
			RingRecoveryWindow:   2 * time.Second,
			FinalScreenWindow:    300 * time.Millisecond,
			UpgradeProbeInterval: time.Hour,
			StatusInterval:       time.Hour,
			OnStatus:             hs.status.record,
			Kill: func(context.Context, string, string) error {
				hs.kills.Add(1)
				return nil
			},
		}
		if degraded {
			cfg.FallbackAfterN = 1
		}
		if mut != nil {
			mut(&cfg)
		}
		go func() { hs.done <- RunHost(ctx, cfg) }()
		out[i] = hs
	}
	for i, hs := range out {
		hs.sess.PushOutput([]byte("boot"))
		hs.sess.PushOutput([]byte("more"))
		if !waitFor(func() bool { return hs.room.HostBound() && hs.room.Head() >= 2 }, 5*time.Second) {
			t.Fatalf("session %d never streamed its first frames (head=%d)", i, hs.room.Head())
		}
	}
	return relay, out
}

// assertHarnessAlive checks the RunHost loop is still running and never asked
// the runner to stop the harness.
func assertHarnessAlive(t *testing.T, i int, hs *hostedSession) {
	t.Helper()
	select {
	case err := <-hs.done:
		t.Errorf("session %d: RunHost returned %v during ring recovery; it must keep running", i, err)
	default:
	}
	if k := hs.kills.Load(); k != 0 {
		t.Errorf("session %d: the Kill hook ran %d time(s); recovery must never stop the harness", i, k)
	}
	if _, exited := hs.sess.Exit(); exited {
		t.Errorf("session %d: the PTY session exited during recovery", i)
	}
}

func TestRingLossRecoveryRebindsEveryHostedSession(t *testing.T) {
	t.Parallel()
	const sessions = 4
	// The recovery bound: one ring-miss backoff ceiling plus one recovery
	// window (both set by startHostedSessions), with slack for -race.
	const window = 100*time.Millisecond + 2*time.Second + 2*time.Second

	cases := []struct {
		name     string
		degraded bool
		lane     string
	}{
		{name: "wss", lane: "wss"},
		{name: "degraded", degraded: true, lane: "degraded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			relay, hosted := startHostedSessions(t, attachtest.Config{}, sessions, tc.degraded, nil)
			heads := make([]uint64, len(hosted))
			for i, hs := range hosted {
				_, head, _ := hs.sess.Snapshot()
				heads[i] = uint64(head)
			}

			lostAt := time.Now()
			relay.SimulateRingLoss()
			// New output while the relay is wiped: it must reach viewers after
			// recovery, after the snapshot, never across the gap.
			for _, hs := range hosted {
				hs.sess.PushOutput([]byte("during-loss"))
			}

			// The degraded lane learns of the loss from the relay's answer to
			// its next batch, so keep the sessions producing output, as a live
			// harness does.
			stop := make(chan struct{})
			var producers sync.WaitGroup
			for _, hs := range hosted {
				producers.Go(func() {
					tick := time.NewTicker(50 * time.Millisecond)
					defer tick.Stop()
					for {
						select {
						case <-stop:
							return
						case <-tick.C:
							hs.sess.PushOutput([]byte("tick"))
						}
					}
				})
			}
			stopProducers := sync.OnceFunc(func() { close(stop); producers.Wait() })
			t.Cleanup(stopProducers)

			for i, hs := range hosted {
				if !waitFor(func() bool { return !hs.room.RingLost() && hs.status.saw(AttachLive) }, window) {
					t.Fatalf("session %d did not rebind within %s of the ring loss (ringLost=%v, statuses=%+v, gaps=%+v)",
						i, window, hs.room.RingLost(), hs.status.snapshot(), hs.room.DeclaredGaps())
				}
			}
			t.Logf("%d sessions rebound %s after the ring loss", sessions, time.Since(lostAt))
			stopProducers()

			for i, hs := range hosted {
				gaps := hs.room.DeclaredGaps()
				if len(gaps) == 0 {
					t.Fatalf("session %d: no gap was declared to the relay", i)
				}
				g := gaps[len(gaps)-1]
				if g.Lane != tc.lane || g.To < heads[i] || g.From > g.To {
					t.Errorf("session %d: declared gap %+v, want a %s gap ending at or past the pre-loss head %d", i, g, tc.lane, heads[i])
				}
				if snap := hs.room.LastSnapshotSeq(); snap <= g.To {
					t.Errorf("session %d: no fresh Snapshot after the declared gap (last snapshot seq %d, gap ends %d)", i, snap, g.To)
				}
				st, _ := hs.status.last()
				if st.State != AttachLive || st.GapTo != g.To {
					t.Errorf("session %d: final status %+v, want live with the declared gap", i, st)
				}
				assertHarnessAlive(t, i, hs)
			}

			// The rebound rooms are viewable: a fresh viewer gets the current
			// screen and the live tail. (Viewers use WSS; the degraded case
			// refused it only to push the hosts onto the degraded lane, and
			// its upgrade probe is parked for the test.)
			relay.SetRefuseWSS(false)
			for i, hs := range hosted {
				v, err := attachtest.AttachViewer(context.Background(), hs.room.URL(),
					mkViewerToken(testSessionID, fmt.Sprintf("viewer-%d", i), fmt.Sprintf("vjti-%d", i), "viewer"),
					attachwire.RoleViewer, nil)
				if err != nil {
					t.Fatalf("session %d: attach viewer: %v", i, err)
				}
				t.Cleanup(func() { _ = v.Close() })
				if !awaitSnapshot(v, 3*time.Second) {
					t.Errorf("session %d: a viewer joining after recovery got no Snapshot", i)
				}
			}
		})
	}
}

func TestRingRecoveryPersistentFailureReportsDegradedWithoutBusyLoop(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		degraded bool
		// fail makes the relay persistently fail recovery; heal undoes it.
		fail, heal func(*attachtest.StubRelay)
		reason     string
	}{
		{
			name:   "wss relay refuses the gap",
			fail:   func(r *attachtest.StubRelay) { r.SetIgnoreGaps(true) },
			heal:   func(r *attachtest.StubRelay) { r.SetIgnoreGaps(false) },
			reason: "ring",
		},
		{
			name:   "wss relay never acknowledges",
			fail:   func(r *attachtest.StubRelay) { r.SetWithholdGapAck(true) },
			heal:   func(r *attachtest.StubRelay) { r.SetWithholdGapAck(false) },
			reason: "did not acknowledge",
		},
		{
			name:     "degraded relay refuses the gap",
			degraded: true,
			fail:     func(r *attachtest.StubRelay) { r.SetIgnoreGaps(true) },
			heal:     func(r *attachtest.StubRelay) { r.SetIgnoreGaps(false) },
			reason:   "ring",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			relay, hosted := startHostedSessions(t, attachtest.Config{}, 1, tc.degraded, func(c *HostConfig) {
				c.RingMissRetryCeiling = 200 * time.Millisecond
				c.RingRecoveryWindow = 150 * time.Millisecond
			})
			hs := hosted[0]
			tc.fail(relay)
			relay.SimulateRingLoss()
			// Keep the harness producing output, as a live one does; the
			// degraded lane learns of the loss from its next batch.
			stop := make(chan struct{})
			var producer sync.WaitGroup
			producer.Go(func() {
				tick := time.NewTicker(50 * time.Millisecond)
				defer tick.Stop()
				for {
					select {
					case <-stop:
						return
					case <-tick.C:
						hs.sess.PushOutput([]byte("tick"))
					}
				}
			})
			t.Cleanup(func() { close(stop); producer.Wait() })

			if !waitFor(func() bool { return hs.status.saw(AttachDegraded) }, 5*time.Second) {
				t.Fatalf("persistent recovery failure never reported degraded (statuses=%+v)", hs.status.snapshot())
			}
			// Watch the failing relay for a while: the host keeps retrying, on
			// a backoff, never in a tight loop.
			binds := hs.room.HostBinds()
			const watch = 1500 * time.Millisecond
			time.Sleep(watch)
			attempts := hs.room.HostBinds() - binds
			// The ceiling paces attempts at no less than 100 ms apart (equal
			// jitter of a 200 ms ceiling); allow generous slack, but a busy
			// loop makes hundreds.
			if attempts > 25 {
				t.Errorf("%d recovery attempts in %s against a persistently failing relay — a busy loop", attempts, watch)
			}
			if attempts == 0 {
				t.Errorf("no recovery attempt in %s — the host stopped retrying", watch)
			}

			// Rate-limited status: one report per state change, not one per
			// failed attempt (StatusInterval is an hour in this test).
			statuses := hs.status.snapshot()
			if len(statuses) != 2 || statuses[0].State != AttachRecovering || statuses[1].State != AttachDegraded {
				t.Errorf("statuses = %+v, want exactly [recovering degraded]", statuses)
			}
			if st := statuses[len(statuses)-1]; st.FailedAttempts < 1 || !strings.Contains(st.Reason, tc.reason) {
				t.Errorf("degraded status %+v, want FailedAttempts >= 1 and a reason mentioning %q", st, tc.reason)
			}
			assertHarnessAlive(t, 0, hs)

			// Once the relay is healthy again the session converges within one
			// backoff ceiling plus one recovery window.
			tc.heal(relay)
			if !waitFor(func() bool {
				st, _ := hs.status.last()
				return st.State == AttachLive
			}, 200*time.Millisecond+150*time.Millisecond+3*time.Second) {
				t.Fatalf("session did not converge after the relay healed (statuses=%+v)", hs.status.snapshot())
			}
			assertHarnessAlive(t, 0, hs)
		})
	}
}

// awaitSnapshot reports whether the viewer receives a Snapshot within timeout.
func awaitSnapshot(v *attachtest.Viewer, timeout time.Duration) bool {
	deadline := time.After(timeout)
	for {
		select {
		case f, ok := <-v.Frames():
			if !ok {
				return false
			}
			if f.Type == attachwire.TypeSnapshot {
				return true
			}
		case <-deadline:
			return false
		}
	}
}
