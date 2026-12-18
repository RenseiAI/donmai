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
	"github.com/RenseiAI/donmai/sessionshim"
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
				case <-time.After(10 * time.Second):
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
			h := newSessionShimSuccessorHold(d, nil)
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
		case <-time.After(10 * time.Second):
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
			h := newSessionShimSuccessorHold(d, nil)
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
					case <-time.After(10 * time.Second):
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
		h := newSessionShimSuccessorHold(d, reg)
		d.shims.mu.Lock()
		d.shims.successorHold = h
		d.shims.mu.Unlock()
		// Drive this successor's plain keepalives (the path a shim that
		// predates holds takes) until it stops extending.
		for renewals := 0; ; renewals++ {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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
	case <-time.After(5 * time.Second):
		t.Fatalf("legacy harness still running %s after the chain began, past the %s threshold",
			f.clock.Now().Sub(start), successorReleaseThreshold)
	}
}
