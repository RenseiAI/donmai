package daemon

// Bounds on successor holds: the hold ceiling, renewals that survive an
// unreachable shim, refused credentials, and the operator surface (list and
// stop) a starting successor serves while it holds sessions.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/fakeclock"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

const successorReleaseThreshold = 13 * time.Minute

// reapTimes records the simulated instant each harness is reaped.
func (f *successorFixture) reapTimes() func() []time.Time {
	var mu sync.Mutex
	times := make([]time.Time, len(f.shims))
	for i, s := range f.shims {
		go func() {
			<-s.TerminalDone()
			mu.Lock()
			times[i] = f.clock.Now()
			mu.Unlock()
		}()
	}
	return func() []time.Time {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Time(nil), times...)
	}
}

// awaitSimulated waits until the driven clock passes at. The real-time bound
// is a deadlock guard only.
func awaitSimulated(t *testing.T, clock interface{ Now() time.Time }, at time.Time) {
	t.Helper()
	deadline := time.Now().Add(successorDeadlockGuard)
	for clock.Now().Before(at) {
		if time.Now().After(deadline) {
			t.Fatalf("simulated clock did not reach %s", at)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSuccessorHoldStopsAtTheHoldCeiling(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		adjust func(*SessionShimConfig)
		// bounded: every harness must be reaped before the threshold and
		// Start must fail; otherwise they stay held past it until recovery.
		bounded bool
	}{
		{
			name:    "declared release threshold bounds every hold",
			adjust:  func(c *SessionShimConfig) { c.Orphan.ExternalReleaseThreshold = successorReleaseThreshold },
			bounded: true,
		},
		{
			name: "an interactive lineage the composing layer still holds stays held",
			adjust: func(c *SessionShimConfig) {
				c.Orphan.ExternalReleaseThreshold = successorReleaseThreshold
				c.LineageLive = func(context.Context, sessionshim.Identity) bool { return true }
			},
		},
		{
			name: "no declared threshold keeps interactive sessions held",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSuccessorFixture(t, 3)
			var recovered atomic.Bool
			f.plane.setReady(func(string, time.Time, int) (int, string) {
				if recovered.Load() {
					return http.StatusOK, ""
				}
				return http.StatusGatewayTimeout, ""
			})
			d := f.newDaemonWith("controller-successor", tc.adjust)
			reapedAt := f.reapTimes()
			start := f.clock.Now()
			err := f.startDriven(d, func() {
				waitForSuccessor(t, "every session held", func() bool { return pendingCount(d) == 3 })
				if tc.bounded {
					return
				}
				awaitSimulated(t, f.clock, start.Add(successorReleaseThreshold+time.Minute))
				if got := pendingCount(d); got != 3 {
					t.Errorf("held sessions a minute past the threshold = %d, want 3", got)
				}
				recovered.Store(true)
			})
			if !tc.bounded {
				if err != nil {
					t.Fatalf("Start = %v", err)
				}
				f.assertNoKills(nil)
				f.assertServingAdopted(d, []int{0, 1, 2})
				return
			}
			if !errors.Is(err, ErrSessionShimReadinessUnavailable) {
				t.Fatalf("Start = %v, want the readiness outage once no held session remains", err)
			}
			if elapsed := f.clock.Now().Sub(start); elapsed >= successorReleaseThreshold {
				t.Fatalf("Start returned %s after controller loss, want before the %s threshold", elapsed, successorReleaseThreshold)
			}
			for i, s := range f.shims {
				select {
				case <-s.TerminalDone():
				case <-time.After(testlimit.Hang):
					t.Fatalf("harness %d still running after its hold ceiling", i)
				}
			}
			waitForSuccessor(t, "every reap recorded", func() bool {
				for _, at := range reapedAt() {
					if at.IsZero() {
						return false
					}
				}
				return true
			})
			for i, at := range reapedAt() {
				if at.IsZero() || at.Sub(start) >= successorReleaseThreshold {
					t.Fatalf("harness %d reaped %s after controller loss, want before the %s threshold", i, at.Sub(start), successorReleaseThreshold)
				}
			}
			if got := adoptedCount(d); got != 0 {
				t.Fatalf("adopted %d sessions after the ceiling, want 0", got)
			}
		})
	}
}

func TestHoldCeilingByWorkload(t *testing.T) {
	t.Parallel()
	threshold := successorReleaseThreshold
	cases := []struct {
		name      string
		workload  sessionshim.Workload
		threshold time.Duration
		lineage   func(context.Context, sessionshim.Identity) bool
		want      func(o sessionshim.OrphanPolicy) time.Duration
	}{
		{
			"headless without a threshold stops at the default", sessionshim.WorkloadHeadless, 0, nil,
			func(sessionshim.OrphanPolicy) time.Duration { return SessionShimDefaultHoldCeiling },
		},
		{
			"headless with a threshold stops inside the inequality", sessionshim.WorkloadHeadless, threshold, nil,
			func(o sessionshim.OrphanPolicy) time.Duration {
				return o.ExternalReleaseThreshold - o.Deadline - o.TerminationGrace - o.PropagationMargin
			},
		},
		{
			"headless ignores a live lineage", sessionshim.WorkloadHeadless, threshold,
			func(context.Context, sessionshim.Identity) bool { return true },
			func(o sessionshim.OrphanPolicy) time.Duration {
				return o.ExternalReleaseThreshold - o.Deadline - o.TerminationGrace - o.PropagationMargin
			},
		},
		{
			"interactive without a threshold has no ceiling", "", 0, nil,
			func(sessionshim.OrphanPolicy) time.Duration { return 0 },
		},
		{
			"interactive with a threshold and no lineage predicate stops", "", threshold, nil,
			func(o sessionshim.OrphanPolicy) time.Duration {
				return o.ExternalReleaseThreshold - o.Deadline - o.TerminationGrace - o.PropagationMargin
			},
		},
		{
			"interactive with a held lineage has no ceiling", "", threshold,
			func(context.Context, sessionshim.Identity) bool { return true },
			func(sessionshim.OrphanPolicy) time.Duration { return 0 },
		},
		{
			"interactive with one unconfirmed negative answer stays held", "", threshold,
			func(context.Context, sessionshim.Identity) bool { return false },
			func(sessionshim.OrphanPolicy) time.Duration { return 0 },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := New(Options{SkipRegistration: true, SessionShim: SessionShimConfig{
				EnableAdoption: true, ControllerID: "controller-ceiling", OrgID: successorOrg,
				RegistryDir: t.TempDir(), LineageLive: tc.lineage,
				Orphan: sessionshim.OrphanPolicy{
					Deadline: successorOrphanDeadline, TerminationGrace: time.Second,
					ExternalReleaseThreshold: tc.threshold,
				},
			}})
			h := newSessionShimSuccessorHold(d, nil, d.sessionShimConfig())
			rec := sessionshim.Record{OrgID: successorOrg, SessionID: "s", Workload: tc.workload}
			want := tc.want(d.sessionShimConfig().Orphan)
			if got := h.holdCeiling(rec); got != want {
				t.Fatalf("holdCeiling = %s, want %s", got, want)
			}
		})
	}
}

// TestSuccessorHoldSurvivesAnUnreachableRenewal: a renewal that cannot reach
// one shim keeps that session held and retries it; it is not reaped while the
// successor is alive and holding.
func TestSuccessorHoldSurvivesAnUnreachableRenewal(t *testing.T) {
	t.Parallel()
	f := newSuccessorFixture(t, 3)
	var recovered atomic.Bool
	f.plane.setReady(func(string, time.Time, int) (int, string) {
		if recovered.Load() {
			return http.StatusOK, ""
		}
		return http.StatusGatewayTimeout, ""
	})
	d := f.newDaemon("controller-successor")
	reg, err := sessionshim.NewRegistry(f.registryDir)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := reg.Get(f.ids[1])
	if err != nil {
		t.Fatal(err)
	}
	sock := rec.SocketPath
	moved := filepath.Join(filepath.Dir(sock), "moved.sock")
	failures := func() int {
		d.shims.mu.RLock()
		defer d.shims.mu.RUnlock()
		return d.shims.pendingHolds[f.ids[1]].failures
	}
	err = f.startDriven(d, func() {
		waitForSuccessor(t, "every session held", func() bool { return pendingCount(d) == 3 })
		if err := os.Rename(sock, moved); err != nil {
			t.Fatal(err)
		}
		waitForSuccessor(t, "a renewal that cannot reach shim 1", func() bool { return failures() >= 1 })
		if got := pendingCount(d); got != 3 {
			t.Errorf("held sessions after one unreachable renewal = %d, want 3", got)
		}
		if err := os.Rename(moved, sock); err != nil {
			t.Fatal(err)
		}
		waitForSuccessor(t, "shim 1 renewed again", func() bool { return failures() == 0 })
		start := f.clock.Now()
		awaitSimulated(t, f.clock, start.Add(3*successorOrphanDeadline))
		recovered.Store(true)
	})
	if err != nil {
		t.Fatalf("Start = %v", err)
	}
	f.assertNoKills(nil)
	f.assertServingAdopted(d, []int{0, 1, 2})
}

// holdAnswered asks for a hold until the shim answers, which on a busy machine can
// take longer than one exchange may.
func holdAnswered(t *testing.T, h *sessionShimSuccessorHold, rec sessionshim.Record, initial bool) {
	t.Helper()
	waitForSuccessor(t, "an answer to the hold", func() bool {
		h.holdOne(rec, initial)
		h.d.shims.mu.RLock()
		defer h.d.shims.mu.RUnlock()
		return !h.d.shims.pendingHolds[rec.Identity()].unanswered
	})
}

// placeHold asks a shim for a hold until it answers. A request whose answer was
// lost may have placed one, and the next then replaces it.
func placeHold(t *testing.T, rec sessionshim.Record, opts sessionshim.HoldOptions) sessionshim.HoldResult {
	t.Helper()
	var result sessionshim.HoldResult
	waitForSuccessor(t, "an answer to the hold of "+opts.HolderID, func() bool {
		var err error
		result, err = sessionshim.HoldOrphan(context.Background(), rec, opts)
		if err != nil && !errors.Is(err, sessionshim.ErrKeepAliveUnobservable) {
			t.Fatalf("hold of %s: %v", opts.HolderID, err)
		}
		return err == nil
	})
	return result
}

// TestALostHoldAnswerIsNotANewerDaemon: a controller ends a hold, and the answer
// to the next one is lost. The daemon must recognize its own hold, and a newer
// daemon's, although the shim numbers both the same.
func TestALostHoldAnswerIsNotANewerDaemon(t *testing.T) {
	t.Parallel()
	for name, holder := range map[string]string{"own hold": "", "newer daemon": "controller-newer"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSuccessorFixture(t, 1)
			d := f.newDaemon("controller-successor")
			registry, err := sessionshim.NewRegistry(f.registryDir)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := registry.Get(f.ids[0])
			if err != nil {
				t.Fatal(err)
			}
			h := newSessionShimSuccessorHold(d, registry, d.sessionShimConfig())
			holdAnswered(t, h, rec, true)
			first := h.options(rec)
			if first.HolderGeneration == 0 {
				t.Fatal("the session is not held")
			}
			result, err := sessionshim.Adopt(context.Background(), sessionshim.AdoptOptions{Registry: registry, ControllerID: "controller-between", DialTimeout: readoptionGuard})
			if err != nil || len(result.Adopted) != 1 {
				t.Fatalf("adopt = %+v, %v", result, err)
			}
			result.Close()
			unlearned := first
			if holder != "" {
				unlearned.HolderID, unlearned.HolderGeneration = holder, 0
			}
			var next sessionshim.HoldResult
			waitForSuccessor(t, "the shim to be held again", func() bool {
				next, err = sessionshim.HoldOrphan(context.Background(), rec, unlearned)
				if err != nil && !errors.Is(err, sessionshim.ErrKeepAliveRefused) {
					// The shim may have placed it and the answer been late.
					unlearned.HolderGeneration = first.HolderGeneration + 1
				}
				return err == nil
			})
			if next.Generation != first.HolderGeneration+1 {
				t.Fatalf("hold generation = %d after %d", next.Generation, first.HolderGeneration)
			}
			h.renewalFailed(rec, false, context.DeadlineExceeded)
			holdAnswered(t, h, rec, false)
			if holder == "" {
				if got := h.options(rec).HolderGeneration; got != next.Generation || h.lostSession(f.ids[0]) {
					t.Fatalf("generation = %d, lost = %v; want the own hold %d", got, h.lostSession(f.ids[0]), next.Generation)
				}
				return
			}
			if pendingCount(d) != 0 || !h.lostSession(f.ids[0]) {
				t.Fatal("the newer daemon's session was not left to it")
			}
		})
	}
}

// TestALostFirstHoldIsFoundAgain: a shim refuses a hold, then places one whose
// answer is lost. That hold is this daemon's own.
func TestALostFirstHoldIsFoundAgain(t *testing.T) {
	t.Parallel()
	f := newSuccessorFixture(t, 1)
	d := f.newDaemon("controller-successor")
	registry, err := sessionshim.NewRegistry(f.registryDir)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := registry.Get(f.ids[0])
	if err != nil {
		t.Fatal(err)
	}
	// An earlier hold, so that the shim numbers the lost one 2.
	newSessionShimSuccessorHold(d, registry, d.sessionShimConfig()).holdOne(rec, true)
	d.shims.mu.Lock()
	clear(d.shims.pendingHolds)
	d.shims.mu.Unlock()
	attached, err := sessionshim.Adopt(context.Background(), sessionshim.AdoptOptions{Registry: registry, ControllerID: "controller", DialTimeout: readoptionGuard})
	if err != nil || len(attached.Adopted) != 1 {
		t.Fatalf("adopt = %+v, %v", attached, err)
	}
	rec.OrphanDeadlineUnixNano = 0
	h := newSessionShimSuccessorHold(d, registry, d.sessionShimConfig())
	h.holdOne(rec, true)
	unanswered := h.options(rec)
	unanswered.HolderGeneration = 0
	attached.Close()
	waitForSuccessor(t, "the shim to place the hold", func() bool {
		_, err := sessionshim.HoldOrphan(context.Background(), rec, unanswered)
		return err == nil
	})
	h.renewalFailed(rec, true, context.DeadlineExceeded)
	h.holdAll(h.takeUnplaced(false), true)
	if pendingCount(d) != 1 || h.lostSession(f.ids[0]) {
		t.Fatalf("held = %d, lost = %v; want the own hold", pendingCount(d), h.lostSession(f.ids[0]))
	}
}

// TestALostAnswerDoesNotTakeASessionBack: the answer to this daemon's first hold is
// lost, so it does not know whether the shim placed one. Asking as if for the first
// time would take the session from a daemon that holds it meanwhile.
func TestALostAnswerDoesNotTakeASessionBack(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		before, after string // The holders before and after the lost request.
		lost          bool
	}{
		"newer daemon":                {after: "controller-newer", lost: true},
		"newer daemon after own hold": {before: "controller-successor", after: "controller-newer", lost: true},
		"own hold":                    {after: "controller-successor"},
		"older daemon":                {before: "controller-older"},
		"no hold":                     {},
	} {
		for _, deadlineKnown := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/deadline known %v", name, deadlineKnown), func(t *testing.T) {
				t.Parallel()
				f := newSuccessorFixture(t, 1)
				d := f.newDaemon("controller-successor")
				registry, err := sessionshim.NewRegistry(f.registryDir)
				if err != nil {
					t.Fatal(err)
				}
				rec, err := registry.Get(f.ids[0])
				if err != nil {
					t.Fatal(err)
				}
				hold := func(holder string) (generation uint64) {
					if holder == "" {
						return 0
					}
					return placeHold(t, rec, sessionshim.HoldOptions{HolderID: holder}).Generation
				}
				hold(test.before)
				f.clock.Advance(time.Second)
				h := newSessionShimSuccessorHold(d, registry, d.sessionShimConfig())
				if !deadlineKnown {
					rec.OrphanDeadlineUnixNano = 0
				}
				h.renewalFailed(rec, true, context.DeadlineExceeded)
				generation := hold(test.after)
				waitForSuccessor(t, "an answer to the lost request", func() bool {
					h.holdAll(h.pendingRecords(), false)
					h.holdAll(h.takeUnplaced(false), true)
					d.shims.mu.RLock()
					defer d.shims.mu.RUnlock()
					// A session without an entry is lost, or is asked for again.
					p, held := d.shims.pendingHolds[f.ids[0]]
					return held && !p.unanswered || !held && len(h.unplaced) == 0
				})
				if lost := h.lostSession(f.ids[0]); lost != test.lost || (pendingCount(d) == 0) != test.lost {
					t.Fatalf("lost = %v, held = %d", lost, pendingCount(d))
				}
				if !test.lost {
					holdAnswered(t, h, rec, false)
					if got := h.options(rec).HolderGeneration; got == 0 || h.lostSession(f.ids[0]) {
						t.Fatalf("generation = %d after a renewal", got)
					}
					return
				}
				placeHold(t, rec, sessionshim.HoldOptions{HolderID: test.after, HolderGeneration: generation})
			})
		}
	}
}

// TestAStalledShimIsAskedWhoHasIt covers the question before the extra dial of an
// adoption pass. The last renewal may be old, so only the shim knows.
func TestAStalledShimIsAskedWhoHasIt(t *testing.T) {
	t.Parallel()
	adopt := func(t *testing.T, registry *sessionshim.Registry, controller string) sessionshim.AdoptionResult {
		result, err := sessionshim.Adopt(context.Background(), sessionshim.AdoptOptions{Registry: registry, ControllerID: controller, DialTimeout: readoptionGuard})
		if err != nil || len(result.Adopted) != 1 {
			t.Fatalf("adopt = %+v, %v", result, err)
		}
		t.Cleanup(result.Close)
		return result
	}
	unreachable := func(t *testing.T, _ *sessionshim.Registry, rec sessionshim.Record) {
		if err := os.Rename(rec.SocketPath, rec.SocketPath+".hidden"); err != nil {
			t.Fatal(err)
		}
	}
	for name, test := range map[string]struct {
		meanwhile  func(*testing.T, *sessionshim.Registry, sessionshim.Record)
		ours, lost bool
		neverHeld  bool
		wait       time.Duration
		// known changes what this daemon knows before it asks.
		known func(*sessionShimSuccessorHold, *sessionshim.Record)
	}{
		"still held": {ours: true},
		"newer hold": {lost: true, meanwhile: func(t *testing.T, _ *sessionshim.Registry, rec sessionshim.Record) {
			placeHold(t, rec, sessionshim.HoldOptions{HolderID: "controller-newer"})
		}},
		"newer controller": {lost: true, wait: 500 * time.Millisecond, meanwhile: func(t *testing.T, registry *sessionshim.Registry, _ sessionshim.Record) {
			adopt(t, registry, "controller-newer")
		}},
		"newer controller, never held": {neverHeld: true, lost: true, wait: 500 * time.Millisecond, meanwhile: func(t *testing.T, registry *sessionshim.Registry, _ sessionshim.Record) {
			adopt(t, registry, "controller-newer")
		}},
		"own dial without its answer": {ours: true, meanwhile: func(t *testing.T, registry *sessionshim.Registry, _ sessionshim.Record) {
			result := adopt(t, registry, "controller-successor")
			result.Close()
		}},
		"no answer": {meanwhile: unreachable},
		"no answer from a shim that predates holds": {ours: true, meanwhile: unreachable, known: func(h *sessionShimSuccessorHold, rec *sessionshim.Record) {
			h.store(rec.Identity(), false, func(p *sessionShimPendingHold) { p.legacy = true }, *rec)
		}},
		"held to its limit": {ours: true, known: func(h *sessionShimSuccessorHold, _ *sessionshim.Record) {
			h.setupEnds, h.setupLimit = h.d.shimNow(), time.Second
		}},
		// This daemon cannot tell since when the shim has its controller.
		"controller on record, never held": {neverHeld: true, ours: true, wait: 500 * time.Millisecond, meanwhile: func(t *testing.T, registry *sessionshim.Registry, _ sessionshim.Record) {
			adopt(t, registry, "controller-other")
		}, known: func(_ *sessionShimSuccessorHold, rec *sessionshim.Record) { rec.Phase = shimwire.PhaseRunning }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSuccessorFixture(t, 1)
			d := f.newDaemon("controller-successor")
			registry, err := sessionshim.NewRegistry(f.registryDir)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := registry.Get(f.ids[0])
			if err != nil {
				t.Fatal(err)
			}
			h := newSessionShimSuccessorHold(d, registry, d.sessionShimConfig())
			if !test.neverHeld {
				holdAnswered(t, h, rec, true)
			}
			if test.meanwhile != nil {
				test.meanwhile(t, registry, rec)
			}
			if test.known != nil {
				f.clock.Advance(time.Second)
				test.known(h, &rec)
			}
			if test.wait == 0 {
				test.wait = readoptionGuard
			}
			var ours, lost bool
			waitForSuccessor(t, "an answer", func() bool {
				ctx, cancel := context.WithTimeout(context.Background(), test.wait)
				defer cancel()
				ours, lost = h.stillOurs(ctx, rec), h.lostSession(f.ids[0])
				d.shims.mu.RLock()
				defer d.shims.mu.RUnlock()
				p, held := d.shims.pendingHolds[f.ids[0]]
				// Only a question that got no answer is asked again.
				return ours || lost || name == "no answer" || held && !p.unanswered
			})
			if ours != test.ours || lost != test.lost {
				t.Fatalf("ours = %v, lost = %v; want %v, %v", ours, lost, test.ours, test.lost)
			}
			d.shims.mu.RLock()
			defer d.shims.mu.RUnlock()
			if p, held := d.shims.pendingHolds[f.ids[0]]; held && p.unanswered != (name == "no answer") {
				t.Fatalf("unanswered = %v", p.unanswered)
			}
		})
	}
}

// TestASetupTriedAgainAsksWhoHoldsASession: a newer daemon holds a released session
// when this one places its hold anew after a failed setup. This daemon has no number
// for the session, and must not ask as if for the first time.
func TestASetupTriedAgainAsksWhoHoldsASession(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		refused bool          // The shim still had its controller when it was asked first.
		setBack time.Duration // How far the clock was set back after that.
	}{
		"never held":                             {},
		"refused before, and the clock set back": {refused: true, setBack: time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSuccessorFixture(t, 1)
			d := f.newDaemon("controller-successor")
			registry, err := sessionshim.NewRegistry(f.registryDir)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := registry.Get(f.ids[0])
			if err != nil {
				t.Fatal(err)
			}
			previous := newSessionShimSuccessorHold(d, registry, d.sessionShimConfig())
			if test.refused {
				previous.refuse(rec, true, 0, sessionshim.ErrKeepAliveRefused)
				d.shims.mu.Lock()
				d.shims.firstHoldScan = d.shims.firstHoldScan.Add(test.setBack)
				d.shims.mu.Unlock()
			} else {
				previous = nil
			}
			newer := sessionshim.HoldOptions{HolderID: "controller-newer"}
			newer.HolderGeneration = placeHold(t, rec, newer).Generation
			h := d.placeSessionShimHold(d.sessionShimConfig(), registry, previous, nil, true)
			if h != nil {
				t.Cleanup(h.stopRenewing)
				waitForSuccessor(t, "an answer", func() bool {
					h.holdAll(h.takeUnplaced(false), true)
					d.shims.mu.RLock()
					defer d.shims.mu.RUnlock()
					p, held := d.shims.pendingHolds[f.ids[0]]
					return held && !p.unanswered || !held && len(h.unplaced) == 0
				})
			}
			if !h.lostSession(f.ids[0]) {
				t.Error("the newer daemon's session is not given up")
			}
			placeHold(t, rec, newer) // Fails when the newer daemon has lost its hold.
		})
	}
}

// TestTwoQuestionsAtOnceDoNotLoseTheSession: a dial of the pass got through and
// ended the hold. A renewal and the question before the extra dial then ask at the
// same time, and only one of them gets the new hold.
func TestTwoQuestionsAtOnceDoNotLoseTheSession(t *testing.T) {
	t.Parallel()
	f := newSuccessorFixture(t, 1)
	d := f.newDaemon("controller-successor")
	registry, err := sessionshim.NewRegistry(f.registryDir)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := registry.Get(f.ids[0])
	if err != nil {
		t.Fatal(err)
	}
	h := newSessionShimSuccessorHold(d, registry, d.sessionShimConfig())
	holdAnswered(t, h, rec, true)
	for round := range 20 {
		dial, err := sessionshim.Adopt(context.Background(), sessionshim.AdoptOptions{Registry: registry, ControllerID: "controller-successor", DialTimeout: readoptionGuard})
		if err != nil || len(dial.Adopted) != 1 {
			t.Fatalf("adopt = %+v, %v", dial, err)
		}
		dial.Close()
		waitForSuccessor(t, "the shim to notice that the dial is gone", func() bool {
			hello, err := sessionshim.Observe(context.Background(), rec, sessionshim.KeepAliveOptions{})
			return err == nil && hello.Phase == shimwire.PhaseOrphaned
		})
		var asks sync.WaitGroup
		asks.Go(func() { h.renewDuringAdoption(context.Background(), rec) })
		asks.Go(func() { h.stillOurs(context.Background(), rec) })
		asks.Wait()
		if h.lostSession(f.ids[0]) {
			t.Fatalf("the session was given up in round %d", round)
		}
	}
}

// TestRenewalsAfterTheLimitAreSpaced: what is still asked for after the announced
// limit is asked for at the ordinary pace.
func TestRenewalsAfterTheLimitAreSpaced(t *testing.T) {
	t.Parallel()
	f := newSuccessorFixture(t, 1)
	d := f.newDaemon("controller-successor")
	h := newSessionShimSuccessorHold(d, nil, d.sessionShimConfig())
	h.setupLimit, h.setupEnds = time.Minute, d.shimNow().Add(-time.Second)
	h.unplaced[f.ids[0]] = sessionShimUnplacedHold{}
	if got := h.renewInterval(); got < h.renewMin() {
		t.Fatalf("interval after the limit = %v, want at least %v", got, h.renewMin())
	}
	if h.limitOver() {
		t.Fatal("gave up a session within one orphan deadline of the limit")
	}
	f.clock.Advance(h.cfg.Orphan.Deadline)
	if !h.limitOver() {
		t.Fatal("still asking one orphan deadline after the limit")
	}
}

// TestASilentShimMayBelongToANewerDaemon: a shim does not answer the first hold
// after a failed setup, and has a newer daemon's controller when it does. Whoever
// asks it next must leave the session to that daemon.
func TestASilentShimMayBelongToANewerDaemon(t *testing.T) {
	t.Parallel()
	for name, ask := range map[string]func(*testing.T, *sessionShimSuccessorHold, sessionshim.Identity){
		"renewal": func(t *testing.T, h *sessionShimSuccessorHold, _ sessionshim.Identity) {
			go h.renewLoop()
			t.Cleanup(h.stopRenewing)
		},
		"before the adoption pass": func(t *testing.T, h *sessionShimSuccessorHold, id sessionshim.Identity) {
			close(h.done) // No renewals run.
			h.recheckBeforeAdoption()
			t.Cleanup(h.stopRenewing)
			if !h.lostSession(id) && !h.silent(id) {
				t.Fatal("the pass would take the session back")
			}
			rec, err := h.registry.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			h.adoptWhenAnswered(rec)
			if !h.lostSession(id) {
				t.Fatal("the late adoption would take the session back")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSuccessorFixture(t, 1)
			d := f.newDaemon("controller-successor")
			d.shims.setSessionShimClock(time.Now, time.After)
			registry, err := sessionshim.NewRegistry(f.registryDir)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := registry.Get(f.ids[0])
			if err != nil {
				t.Fatal(err)
			}
			rec.OrphanDeadlineUnixNano = 0
			cfg := d.sessionShimConfig()
			cfg.Orphan.Deadline = 300 * time.Millisecond
			h := newSessionShimSuccessorHold(d, registry, cfg)
			h.replaces, h.setupLimit, h.setupEnds = true, time.Hour, time.Now().Add(time.Hour)
			h.renewalFailed(rec, true, context.DeadlineExceeded)
			newer, err := sessionshim.Adopt(context.Background(), sessionshim.AdoptOptions{Registry: registry, ControllerID: "controller-newer"})
			if err != nil || len(newer.Adopted) != 1 {
				t.Fatalf("adopt = %+v, %v", newer, err)
			}
			t.Cleanup(newer.Close)
			ask(t, h, f.ids[0])
			waitForSuccessor(t, "the session to be left to the newer daemon", func() bool { return h.lostSession(f.ids[0]) })
		})
	}
}

// TestASlowReleaseIsNotANewerDaemon: after a failed setup a shim still reports a
// controller. If that is this daemon's own, the session is asked for again;
// another one's is left alone.
func TestASlowReleaseIsNotANewerDaemon(t *testing.T) {
	t.Parallel()
	for name, own := range map[string]bool{"own controller": true, "newer daemon": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSuccessorFixture(t, 1)
			d := f.newDaemon("controller-successor")
			registry, err := sessionshim.NewRegistry(f.registryDir)
			if err != nil {
				t.Fatal(err)
			}
			adopt := func() sessionshim.AdoptionResult {
				result, err := sessionshim.Adopt(context.Background(), sessionshim.AdoptOptions{Registry: registry, ControllerID: "controller", DialTimeout: readoptionGuard})
				if err != nil || len(result.Adopted) != 1 {
					t.Fatalf("adopt = %+v, %v", result, err)
				}
				return result
			}
			attached := adopt()
			d.rememberPassControllers(attached.Adopted)
			if !own {
				attached.Close()
				attached = adopt()
			}
			t.Cleanup(attached.Close)
			rec, err := registry.Get(f.ids[0])
			if err != nil {
				t.Fatal(err)
			}
			cfg := d.sessionShimConfig()
			cfg.Orphan.Deadline = 300 * time.Millisecond
			h := newSessionShimSuccessorHold(d, registry, cfg)
			h.replaces = true
			h.holdAll([]sessionshim.Record{rec}, true)
			h.awaitReleased()
			if lost := h.lostSession(f.ids[0]); lost == own {
				t.Fatalf("lost = %v after the wait", lost)
			}
			if !own {
				return
			}
			attached.Close()
			waitForSuccessor(t, "the session to be held after its controller is gone", func() bool {
				h.holdAll(h.takeUnplaced(false), true)
				return pendingCount(d) == 1
			})
		})
	}
}

// TestSuccessorHoldStopsAtOnceOnRefusedCredentials: a 401 from the control
// plane ends the readiness wait at once.
func TestSuccessorHoldStopsAtOnceOnRefusedCredentials(t *testing.T) {
	t.Parallel()
	f := newSuccessorFixture(t, 3)
	f.plane.setReady(func(string, time.Time, int) (int, string) { return http.StatusUnauthorized, "" })
	d := f.newDaemon("controller-successor")
	start := f.clock.Now()
	err := f.startDriven(d, nil)
	if !errors.Is(err, ErrSessionShimReadinessUnauthorized) {
		t.Fatalf("Start = %v, want ErrSessionShimReadinessUnauthorized", err)
	}
	if got := f.plane.readinessCalls("controller-successor"); got != 1 {
		t.Fatalf("readiness calls after refused credentials = %d, want 1", got)
	}
	if elapsed := f.clock.Now().Sub(start); elapsed >= successorOrphanDeadline {
		t.Fatalf("Start failed after %s, want well inside the orphan deadline", elapsed)
	}
}

// TestHeldSessionsListAndStopOverHTTPDuringStartup drives the control API a
// starting successor serves while it holds sessions.
func TestHeldSessionsListAndStopOverHTTPDuringStartup(t *testing.T) {
	t.Parallel()
	f := newSuccessorFixture(t, 3)
	var recovered atomic.Bool
	f.plane.setReady(func(string, time.Time, int) (int, string) {
		if recovered.Load() {
			return http.StatusOK, ""
		}
		return http.StatusGatewayTimeout, ""
	})
	d := f.newDaemon("controller-successor")
	srv := NewServer(d)
	if _, err := srv.StartBeforeDaemon(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	call := func(method, path string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+srv.Addr()+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		var body json.RawMessage
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return resp.StatusCode, body
	}
	list := func() []SessionHandle {
		t.Helper()
		status, body := call(http.MethodGet, "/api/daemon/sessions")
		if status != http.StatusOK {
			t.Fatalf("GET sessions while held = %d %s, want 200", status, body)
		}
		var handles []SessionHandle
		if err := json.Unmarshal(body, &handles); err != nil {
			t.Fatal(err)
		}
		for _, h := range handles {
			if !h.Held {
				t.Errorf("listed session %s while held is not marked held", h.SessionID)
			}
		}
		return handles
	}
	err := f.startDriven(d, func() {
		waitForSuccessor(t, "every session held", func() bool { return pendingCount(d) == 3 })
		if got := len(list()); got != 3 {
			t.Errorf("listed held sessions = %d, want 3", got)
		}
		if status, _ := call(http.MethodGet, "/api/daemon/status"); status != http.StatusServiceUnavailable {
			t.Errorf("status while starting = %d, want 503", status)
		}
		if status, _ := call(http.MethodPost, "/api/daemon/sessions/session-unknown/stop"); status != http.StatusServiceUnavailable {
			t.Errorf("stop of a session that is not held = %d, want 503", status)
		}
		if status, body := call(http.MethodPost, "/api/daemon/sessions/"+f.ids[2].SessionID+"/stop"); status != http.StatusOK {
			t.Errorf("stop of a held session = %d %s, want 200", status, body)
		}
		select {
		case <-f.shims[2].TerminalDone():
		case <-time.After(testlimit.Hang):
			t.Error("stop over HTTP did not reap the held harness")
		}
		if got := len(list()); got != 2 {
			t.Errorf("listed held sessions after stop = %d, want 2", got)
		}
		recovered.Store(true)
	})
	if err != nil {
		t.Fatalf("Start = %v", err)
	}
	f.assertNoKills(map[int]bool{2: true})
	f.assertServingAdopted(d, []int{0, 1})
}

// TestInteractiveLineageEndRequiresConfirmation: an interactive lineage counts
// as ended only after two negative answers at least the confirmation spacing
// apart, with no positive answer between them.
func TestInteractiveLineageEndRequiresConfirmation(t *testing.T) {
	t.Parallel()
	type answer struct {
		after time.Duration // simulated time before this answer
		held  bool
		panic bool
	}
	cases := []struct {
		name    string
		answers []answer
		ended   bool
	}{
		{"one negative answer", []answer{{0, false, false}}, false},
		{"two negatives too close together", []answer{{0, false, false}, {time.Second, false, false}}, false},
		{"two negatives spaced apart", []answer{{0, false, false}, {sessionShimLineageEndedConfirmSpacing, false, false}}, true},
		{"a positive answer in between resets", []answer{
			{0, false, false}, {sessionShimLineageEndedConfirmSpacing, true, false}, {sessionShimLineageEndedConfirmSpacing, false, false},
		}, false},
		{"a panicking predicate keeps holding", []answer{
			{0, false, true}, {sessionShimLineageEndedConfirmSpacing, false, true}, {sessionShimLineageEndedConfirmSpacing, false, true},
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := fakeclock.New(time.Unix(1_800_000_000, 0))
			var next atomic.Int32
			d := New(Options{SkipRegistration: true, SessionShim: SessionShimConfig{
				EnableAdoption: true, ControllerID: "controller-lineage", OrgID: successorOrg,
				RegistryDir: t.TempDir(),
				LineageLive: func(context.Context, sessionshim.Identity) bool {
					a := tc.answers[next.Load()]
					if a.panic {
						panic("lineage registry unreadable")
					}
					return a.held
				},
				Orphan: sessionshim.OrphanPolicy{
					Deadline: successorOrphanDeadline, TerminationGrace: time.Second,
					ExternalReleaseThreshold: successorReleaseThreshold,
				},
			}})
			d.shims.setSessionShimClock(clock.Now, clock.After)
			h := newSessionShimSuccessorHold(d, nil, d.sessionShimConfig())
			rec := sessionshim.Record{OrgID: successorOrg, SessionID: "s"}
			var got time.Duration
			for i, a := range tc.answers {
				clock.Advance(a.after)
				next.Store(int32(i))
				got = h.holdCeiling(rec)
			}
			if ended := got != 0; ended != tc.ended {
				t.Fatalf("lineage ended = %v (ceiling %s), want %v", ended, got, tc.ended)
			}
		})
	}
}

// TestSuccessorHoldSurvivesAFalseLineageAnswer: past the ceiling, an
// interactive session whose lineage predicate answers no once — a transient
// failure — stays held and is adopted; one whose lineage really ended is
// reaped.
func TestSuccessorHoldSurvivesAFalseLineageAnswer(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		persistent bool
	}{
		{name: "one false answer, then true again"},
		{name: "the lineage really ended", persistent: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSuccessorFixture(t, 3)
			var recovered, flipped atomic.Bool
			var falses atomic.Int32
			f.plane.setReady(func(string, time.Time, int) (int, string) {
				if recovered.Load() {
					return http.StatusOK, ""
				}
				return http.StatusGatewayTimeout, ""
			})
			d := f.newDaemonWith("controller-successor", func(c *SessionShimConfig) {
				c.Orphan.ExternalReleaseThreshold = 3 * time.Minute // ceiling 1m29s
				c.LineageLive = func(_ context.Context, id sessionshim.Identity) bool {
					if id != f.ids[0] || !flipped.Load() {
						return true
					}
					if !tc.persistent && falses.Load() > 0 {
						return true
					}
					falses.Add(1)
					return false
				}
			})
			err := f.startDriven(d, func() {
				waitForSuccessor(t, "every session held", func() bool { return pendingCount(d) == 3 })
				start := f.clock.Now()
				awaitSimulated(t, f.clock, start.Add(150*time.Second))
				flipped.Store(true)
				waitForSuccessor(t, "a false lineage answer", func() bool { return falses.Load() >= 1 })
				awaitSimulated(t, f.clock, f.clock.Now().Add(90*time.Second))
				if tc.persistent {
					select {
					case <-f.shims[0].TerminalDone():
					case <-time.After(testlimit.Hang):
						t.Error("a lineage that really ended was still held")
					}
				}
				recovered.Store(true)
			})
			if err != nil {
				t.Fatalf("Start = %v", err)
			}
			if tc.persistent {
				f.assertNoKills(map[int]bool{0: true})
				f.assertServingAdopted(d, []int{1, 2})
				return
			}
			f.assertNoKills(nil)
			f.assertServingAdopted(d, []int{0, 1, 2})
		})
	}
}

// TestLegacyShimCeilingSurvivesSuccessorRestarts: a chain of restarting
// successors shares one ceiling for a shim that predates holds, so the chain
// cannot keep it past the release threshold.
func TestLegacyShimCeilingSurvivesSuccessorRestarts(t *testing.T) {
	t.Parallel()
	f := newSuccessorFixture(t, 1)
	reg, err := sessionshim.NewRegistry(f.registryDir)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := reg.Get(f.ids[0])
	if err != nil {
		t.Fatal(err)
	}
	adjust := func(c *SessionShimConfig) { c.Orphan.ExternalReleaseThreshold = successorReleaseThreshold }
	start := f.clock.Now()
	for n := 0; n < 4 && !reaped(f.shims[0]); n++ {
		d := f.newDaemonWith(fmt.Sprintf("controller-%d", n), adjust)
		h := newSessionShimSuccessorHold(d, reg, d.sessionShimConfig())
		d.shims.mu.Lock()
		d.shims.successorHold = h
		d.shims.mu.Unlock()
		// Drive this successor's plain keepalives (the path a shim that
		// predates holds takes) until it stops extending.
		for renewals := 0; ; renewals++ {
			ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
			h.keepAliveLegacy(ctx, rec, renewals == 0, h.holdCeiling(rec))
			cancel()
			if pendingCount(d) == 0 || reaped(f.shims[0]) {
				break
			}
			f.clock.Advance(30 * time.Second)
			time.Sleep(15 * time.Millisecond)
		}
		// The supervisor restarts the daemon 30 s later.
		f.clock.Advance(30 * time.Second)
		time.Sleep(15 * time.Millisecond)
	}
	for !reaped(f.shims[0]) && f.clock.Now().Sub(start) < successorReleaseThreshold {
		f.clock.Advance(10 * time.Second)
		time.Sleep(15 * time.Millisecond)
	}
	select {
	case <-f.shims[0].TerminalDone():
	case <-time.After(testlimit.Hang):
		t.Fatalf("legacy harness still running %s after the chain began, past the %s threshold",
			f.clock.Now().Sub(start), successorReleaseThreshold)
	}
}
