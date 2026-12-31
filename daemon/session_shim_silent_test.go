package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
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
	// Until every thread stands still, a shim can still answer.
	for _, pid := range pids {
		waitFor(h.t, readoptionGuard, fmt.Sprintf("process %d to stop", pid), func() bool { return stopped(pid) })
	}
	return answer
}

// stopped reports whether a signal has stopped every thread of a process.
func stopped(pid int) bool {
	threads, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/stat", pid))
	if len(threads) == 0 { // Not Linux.
		state, err := exec.Command("ps", "-o", "state=", "-p", strconv.Itoa(pid)).Output() //nolint:gosec // G204: a pid of this test.
		return err == nil && strings.HasPrefix(strings.TrimSpace(string(state)), "T")
	}
	return !slices.ContainsFunc(threads, func(path string) bool {
		stat, err := os.ReadFile(path) //nolint:gosec // G304: a fixed path under /proc.
		// The state follows the name, which stands in brackets and can hold anything.
		return err != nil || !strings.HasPrefix(string(stat[bytes.LastIndexByte(stat, ')')+1:]), " T")
	})
}

// questions is a clock for the questions a daemon asks its shims. No question ends
// before its answer, unless expire ends it, so a step that waits for a silent shim
// never returns.
type questions struct {
	mu     sync.Mutex
	limits []func()
}

// controlQuestions puts the questions of d under the control of the test. pause
// stands in for the pause after an answer; nil is the real one.
func controlQuestions(d *Daemon, pause func() <-chan time.Time) *questions {
	var q questions
	d.shims.askClock.Store(&sessionShimAskClock{
		pause: func(wait time.Duration) <-chan time.Time {
			if pause == nil {
				return time.After(wait)
			}
			return pause()
		},
		limit: func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			ctx, pass := testlimit.Deadline(ctx)
			q.mu.Lock()
			defer q.mu.Unlock()
			q.limits = append(q.limits, pass)
			return ctx, cancel
		},
	})
	return &q
}

// expire ends the questions asked so far, as the limit of an exchange does.
func (q *questions) expire() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, pass := range q.limits {
		pass()
	}
	q.limits = nil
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

// batchLog is what a control plane sees of a daemon.
type batchLog struct {
	mu      sync.Mutex
	batches []SessionShimAdoptionBatch
}

func (l *batchLog) record(b SessionShimAdoptionBatch) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.batches = append(l.batches, b)
}

func (l *batchLog) all() []SessionShimAdoptionBatch {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.batches)
}

// watch makes cfg record its batches, unless refuse answers one with an error.
func (l *batchLog) watch(refuse func(SessionShimAdoptionBatch) error) func(*SessionShimConfig) {
	return func(cfg *SessionShimConfig) {
		commit := cfg.OnAdoptionBatch
		cfg.OnAdoptionBatch = func(ctx context.Context, b SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
			if refuse != nil {
				if err := refuse(b); err != nil {
					return SessionShimAdoptionBatchReceipt{}, err
				}
			}
			l.record(b)
			return commit(ctx, b)
		}
	}
}

func quarantinedIn(b SessionShimAdoptionBatch, id sessionshim.Identity) (sessionshim.QuarantinedSession, bool) {
	i := slices.IndexFunc(b.Quarantined, func(q sessionshim.QuarantinedSession) bool { return q.Identity() == id })
	if i < 0 {
		return sessionshim.QuarantinedSession{}, false
	}
	return b.Quarantined[i], true
}

func adoptedIn(b SessionShimAdoptionBatch, id sessionshim.Identity) bool {
	return slices.ContainsFunc(b.Adopted, func(o SessionShimAdoptionOutcome) bool { return o.Evidence.Identity == id })
}

// record reads the discovery record of one shim.
func (h *setupHost) record(id sessionshim.Identity) (*sessionshim.Registry, sessionshim.Record) {
	h.t.Helper()
	registry, err := sessionshim.NewRegistry(h.launcher.registry)
	if err != nil {
		h.t.Fatal(err)
	}
	rec, err := registry.Get(id)
	if err != nil {
		h.t.Fatal(err)
	}
	return registry, rec
}

// requireTouched changes the record of a shim that is still running and requires that
// rec's session then counts as touched. The shim answers a hold first and writes its
// record a moment later. Until then the deadline it answered counts, whatever the
// record says, and the write undoes an earlier change. So the change is made again
// until hold sees it. A hold that ignores the change never does.
func requireTouched(t *testing.T, hold *sessionShimSuccessorHold, rec sessionshim.Record, what string, change func() error) {
	t.Helper()
	waitFor(t, readoptionGuard, what+" to count as touched", func() bool {
		if err := change(); err != nil {
			t.Fatal(err)
		}
		return !hold.untouched(rec)
	})
}

// takeTurn gives the turn to another session until the returned func is called.
func (s *setupDaemon) takeTurn() (leave func()) {
	s.t.Helper()
	other := s.daemon.shims.turns.join(false)
	s.t.Cleanup(other.leave)
	select {
	case <-other.came:
	case <-time.After(readoptionGuard):
		s.t.Fatal("the other session does not get its turn")
	}
	return other.leave
}

// awaitQueue waits until n sessions wait for their turn.
func (s *setupDaemon) awaitQueue(n int) {
	s.t.Helper()
	turns := &s.daemon.shims.turns
	waitFor(s.t, readoptionGuard, fmt.Sprintf("%d sessions to wait for their turn", n), func() bool {
		turns.mu.Lock()
		defer turns.mu.Unlock()
		return len(turns.reconnects) == n
	})
}

// TestHealthySessionsDoNotWaitForASilentShim: the daemon starts while shims do not
// answer. The other sessions are served meanwhile, and each silent one as soon as
// its shim answers.
func TestHealthySessionsDoNotWaitForASilentShim(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		sessions int
		silent   int
		// early silences the shims before the daemon first asks them.
		early bool
	}{
		{name: "one before the first question", sessions: 6, silent: 1, early: true},
		{name: "two after the first answer", sessions: 4, silent: 2},
		{name: "every shim", sessions: 2, silent: 2, early: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newSetupHost(t, test.sessions, readoptionGuard)
			s := h.successor("successor")
			h.release()
			silent := h.ids[:test.silent]
			var answer func()
			if test.early {
				answer = h.silence(silent...)
			}
			s.run()
			if !test.early {
				answer = h.silence(silent...)
				// An answer from before the silence may still be on its way.
				waitFor(t, readoptionGuard, "the questions in flight to end", func() bool {
					return s.daemon.shims.holdExchanges.Load() == 0
				})
			}
			var log batchLog
			s.install(s.setup(log.watch(nil)))
			s.requireServing(h.ids[test.silent:]...)
			first := log.all()[0]
			for _, id := range silent {
				q, ok := quarantinedIn(first, id)
				if !ok || q.Reason != sessionshim.QuarantineSocketUnreachable || q.ControllerGeneration != 0 || q.AgeSeconds != 0 || !q.ConsumesCapacity {
					t.Errorf("the first batch has %s as %+v, want it unreachable since now, with an unknown generation", id, q)
				}
				// The dials of a silent shim are what the others would wait for. Only a
				// shim that was left out has this detail.
				if want := "the shim does not answer"; q.Detail != want {
					t.Errorf("the pass has dialed %s: %q, want %q", id, q.Detail, want)
				}
				if !s.quarantined(id) {
					t.Errorf("%s is not quarantined while its shim is silent", id)
				}
			}
			answer()
			s.requireServing(silent...)
			batches := log.all()
			for _, id := range silent {
				if s.quarantined(id) {
					t.Errorf("%s is adopted and quarantined", id)
				}
				for i, b := range batches {
					if _, quarantined := quarantinedIn(b, id); quarantined == adoptedIn(b, id) {
						t.Errorf("batch %d has %s quarantined = %t, adopted = %t", i, id, quarantined, !quarantined)
					}
				}
			}
			waitFor(t, readoptionGuard, "the hold of the late sessions to end", func() bool {
				return s.daemon.currentSessionShimHold() == nil
			})
		})
	}
}

// TestNoQuestionWaitsForASilentShim: a question to a silent shim takes the whole
// timeout of an exchange, and none of the steps before the adoption pass may wait
// for it.
func TestNoQuestionWaitsForASilentShim(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 2, readoptionGuard)
	s := h.successor("successor")
	h.release()
	registry, err := sessionshim.NewRegistry(h.launcher.registry)
	if err != nil {
		t.Fatal(err)
	}
	silent, healthy := h.ids[0], h.ids[1]
	answer := h.silence(silent)
	within := func(what string, step func()) {
		t.Helper()
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			step()
		}()
		select {
		case <-returned:
		case <-time.After(readoptionGuard):
			t.Fatalf("%s waits for the silent shim", what)
		}
	}
	d := s.daemon
	asked := controlQuestions(d, nil)
	var hold *sessionShimSuccessorHold
	within("the first hold", func() {
		hold = d.placeSessionShimHold(resolveSessionShimConfig(s.setup()), registry, nil, nil, false)
	})
	t.Cleanup(hold.release)
	asked.expire()
	waitFor(t, readoptionGuard, "the first question to end", func() bool {
		d.shims.mu.RLock()
		defer d.shims.mu.RUnlock()
		return hold.quiet[silent]
	})
	rec, err := registry.Get(silent)
	if err != nil {
		t.Fatal(err)
	}
	within("a renewal", func() { hold.renewAnswering([]sessionshim.Record{rec}, true) })
	within("the check before the pass", hold.recheckBeforeAdoption)
	if !hold.silent(silent) || hold.silent(healthy) {
		t.Errorf("silent = %t, healthy = %t; the pass has to leave out the first alone", hold.silent(silent), hold.silent(healthy))
	}
	within("the next hold", func() {
		next := d.holdLateSessionShims(registry, hold, nil)
		t.Cleanup(next.release)
	})
	answer()
}

// TestTheFirstQuestionIsNotWaitedForTwice: a setup that is finished at once reaches
// the check before the pass while a silent shim still owes its first answer.
func TestTheFirstQuestionIsNotWaitedForTwice(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 2, readoptionGuard)
	s := h.successor("successor")
	h.release()
	registry, err := sessionshim.NewRegistry(h.launcher.registry)
	if err != nil {
		t.Fatal(err)
	}
	silent, healthy := h.ids[0], h.ids[1]
	h.silence(silent)
	d := s.daemon
	controlQuestions(d, nil)
	hold := d.placeSessionShimHold(resolveSessionShimConfig(s.setup()), registry, nil, nil, false)
	t.Cleanup(hold.release)
	hold.recheckBeforeAdoption()
	d.shims.mu.RLock()
	owed := hold.asking[silent] != nil
	d.shims.mu.RUnlock()
	if !owed {
		t.Error("the check before the pass waited for the first question to end")
	}
	if !hold.silent(silent) || hold.silent(healthy) {
		t.Errorf("silent = %t, healthy = %t; the pass has to leave out the first alone", hold.silent(silent), hold.silent(healthy))
	}
}

// TestARetriedSetupLeavesASilentShimOut: a setup has failed and is tried again. A
// shim that answered the first one owes the second its answer, which would also say
// that a newer daemon has taken the session.
func TestARetriedSetupLeavesASilentShimOut(t *testing.T) {
	t.Parallel()
	for _, newerDaemon := range []bool{false, true} {
		t.Run(fmt.Sprintf("newer daemon %t", newerDaemon), func(t *testing.T) {
			t.Parallel()
			h := newSetupHost(t, 2, readoptionGuard)
			s := h.successor("successor")
			h.release()
			registry, err := sessionshim.NewRegistry(h.launcher.registry)
			if err != nil {
				t.Fatal(err)
			}
			silent, healthy := h.ids[0], h.ids[1]
			rec, err := registry.Get(silent)
			if err != nil {
				t.Fatal(err)
			}
			d := s.daemon
			cfg := resolveSessionShimConfig(s.setup())
			first := d.placeSessionShimHold(cfg, registry, nil, nil, false)
			waitFor(t, readoptionGuard, "both holds", func() bool { return len(first.pendingRecords()) == 2 })
			first.quiesce()
			if newerDaemon {
				placeHold(t, rec, sessionshim.HoldOptions{HolderID: "controller-newer"})
			}
			answer := h.silence(silent)
			controlQuestions(d, nil)
			next := d.placeSessionShimHold(cfg, registry, first, nil, true)
			t.Cleanup(next.release)
			next.recheckBeforeAdoption()
			d.shims.mu.RLock()
			owed := next.asking[silent] != nil
			d.shims.mu.RUnlock()
			if !owed {
				t.Error("the check before the pass waited for the silent shim")
			}
			if !next.silent(silent) || next.silent(healthy) {
				t.Errorf("silent = %t, healthy = %t; the pass has to leave out the first alone", next.silent(silent), next.silent(healthy))
			}
			answer()
			waitFor(t, readoptionGuard, "the answer", func() bool {
				if newerDaemon {
					return next.lostSession(silent)
				}
				return !next.silent(silent)
			})
		})
	}
}

// TestSlowShimsAreNotSilent: no shim of a slow machine answers soon. All of them
// are still asked before the daemon goes on.
func TestSlowShimsAreNotSilent(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 2, readoptionGuard)
	s := h.successor("successor")
	h.release()
	registry, err := sessionshim.NewRegistry(h.launcher.registry)
	if err != nil {
		t.Fatal(err)
	}
	answer := h.silence(h.ids...)
	shims := s.daemon.shims
	controlQuestions(s.daemon, func() <-chan time.Time {
		shims.mu.RLock()
		defer shims.mu.RUnlock()
		if len(shims.pendingHolds) > 0 {
			return nil // The other answer comes before the pause ends.
		}
		over := make(chan time.Time)
		close(over)
		return over // Nobody has answered yet, so this pause must not have begun.
	})
	placed := make(chan *sessionShimSuccessorHold, 1)
	go func() {
		placed <- s.daemon.placeSessionShimHold(resolveSessionShimConfig(s.setup()), registry, nil, nil, false)
	}()
	waitFor(t, readoptionGuard, "both shims to be asked", func() bool { return shims.holdExchanges.Load() == 2 })
	answer()
	hold := testlimit.Receive(t, "the hold", placed)
	t.Cleanup(hold.release)
	for _, id := range h.ids {
		if hold.silent(id) {
			t.Errorf("%s counts as silent", id)
		}
	}
}

// TestThePassLeavesOutWhatMayBeForeign: a shim that still has a controller is left
// to the pass of the first setup. After that, it can be a newer daemon's.
func TestThePassLeavesOutWhatMayBeForeign(t *testing.T) {
	t.Parallel()
	id := sessionshim.Identity{OrgID: "org", SessionID: "session"}
	for _, replaces := range []bool{false, true} {
		h := &sessionShimSuccessorHold{
			d: &Daemon{shims: &sessionShimState{}}, replaces: replaces,
			unplaced: map[sessionshim.Identity]sessionShimUnplacedHold{id: {refused: true}},
		}
		if got := h.silent(id); got != replaces {
			t.Errorf("a later setup = %t: left out = %t", replaces, got)
		}
	}
}

// TestALateAdoptionIsTriedAgain: the control plane refuses the batch of a session
// whose shim answered late.
func TestALateAdoptionIsTriedAgain(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 2, readoptionGuard)
	s := h.successor("successor")
	h.release()
	s.run()
	late := h.ids[0]
	answer := h.hide(late)
	var log batchLog
	var refused atomic.Bool
	looked := make(chan struct{}) // The next attempt waits for the look below.
	s.install(s.setup(log.watch(func(b SessionShimAdoptionBatch) error {
		if adoptedIn(b, late) && refused.CompareAndSwap(false, true) {
			return errSetupInjected
		}
		return nil
	}), func(cfg *SessionShimConfig) {
		adopt := cfg.OnAdoption
		cfg.OnAdoption = func(ctx context.Context, evidence SessionShimAdoptionEvidence) (SessionShimAdoptionReceipt, error) {
			if evidence.Identity == late {
				turns := &s.daemon.shims.turns
				turns.mu.Lock()
				if !turns.taken {
					t.Error("the late session is adopted without a turn")
				}
				turns.mu.Unlock()
				if refused.Load() {
					<-looked
				}
			}
			return adopt(ctx, evidence)
		}
	}))
	answer()
	waitFor(t, readoptionGuard, "the refused session to be quarantined again", func() bool {
		return refused.Load() && s.quarantined(late)
	})
	// A number would be out of date once the next dial moves the shim past it.
	if q := s.daemon.QuarantinedSessions()[0]; q.ControllerGeneration != 0 || q.Reason != sessionshim.QuarantineAdoptionFailed {
		t.Errorf("quarantined again as %+v, want adoption_failed with an unknown generation", q)
	}
	waitFor(t, readoptionGuard, "the quarantine to be published", func() bool {
		return slices.ContainsFunc(log.all(), func(b SessionShimAdoptionBatch) bool {
			q, ok := quarantinedIn(b, late)
			return ok && q.Reason == sessionshim.QuarantineAdoptionFailed && q.ControllerGeneration == 0
		})
	})
	close(looked)
	s.requireServing(h.ids...)
	if s.quarantined(late) {
		t.Error("the session is adopted and quarantined")
	}
	if batches := log.all(); !adoptedIn(batches[len(batches)-1], late) {
		t.Error("the last batch does not have the session as adopted")
	}
}

// TestALateAdoptionEnds covers a control plane that never accepts the session, and
// one whose refusal is final.
func TestALateAdoptionEnds(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		err  error
		most int64
	}{
		{name: "at the end of the re-adoption window", err: errSetupInjected, most: 20},
		{name: "at a final refusal", err: &SessionShimAdoptionEvidenceRecorded{}, most: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newSetupHost(t, 2, readoptionGuard)
			s := h.successor("successor")
			h.release()
			s.run()
			late := h.ids[0]
			answer := h.hide(late)
			var attempts atomic.Int64
			s.install(s.setup(func(cfg *SessionShimConfig) {
				cfg.Readoption = SessionShimReadoptionPolicy{
					Mode: ReadoptionFixedAttempts, Attempts: 2, Backoff: 100 * time.Millisecond, AttemptTimeout: time.Second,
				}
				adopt := cfg.OnAdoption
				cfg.OnAdoption = func(ctx context.Context, evidence SessionShimAdoptionEvidence) (SessionShimAdoptionReceipt, error) {
					if evidence.Identity == late {
						attempts.Add(1)
						return SessionShimAdoptionReceipt{}, test.err
					}
					return adopt(ctx, evidence)
				}
			}))
			answer()
			waitFor(t, readoptionGuard, "the daemon to give the session up", func() bool {
				return attempts.Load() > 0 && s.daemon.currentSessionShimHold() == nil
			})
			if got := attempts.Load(); got > test.most {
				t.Errorf("attempts = %d, want at most %d", got, test.most)
			}
			if !s.quarantined(late) {
				t.Error("the session is not quarantined")
			}
			s.requireServing(h.ids[1])
		})
	}
}

// TestLateLimitsLeaveOutSilence: a shim that is silent again does not use up the
// time for failed attempts, and one that held in between has not refused all along.
func TestLateLimitsLeaveOutSilence(t *testing.T) {
	t.Parallel()
	start := time.Now()
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	var l sessionShimLateLimits
	l.enter(lateHeld, at(0))
	if got := l.failed(at(1)); got != 0 {
		t.Errorf("after the first failure: failing for %v", got)
	}
	l.enter(lateRefused, at(2))
	l.enter(lateRefused, at(4))
	if got := l.refusedSince; !got.Equal(at(2)) {
		t.Errorf("refused since %v, want the first refusal", got.Sub(start))
	}
	for _, s := range []int{5, 60, 300} {
		l.enter(lateSilent, at(s))
	}
	l.enter(lateHeld, at(600))
	if got := l.failed(at(601)); got != 5*time.Second {
		t.Errorf("after the silence: failing for %v, want 5s", got)
	}
	l.enter(lateRefused, at(610))
	if got := l.refusedSince; !got.Equal(at(610)) {
		t.Errorf("refused since %v, want the refusal after the hold", got.Sub(start))
	}
}

// TestALateSessionOfANewerDaemonIsLeftAlone: a newer daemon has taken a session
// while its shim did not answer this one.
func TestALateSessionOfANewerDaemonIsLeftAlone(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 2, readoptionGuard)
	s := h.successor("successor")
	h.release()
	s.run()
	late := h.ids[0]
	registry, err := sessionshim.NewRegistry(h.launcher.registry)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := registry.Get(late)
	if err != nil {
		t.Fatal(err)
	}
	newer := sessionshim.HoldOptions{HolderID: "controller-newer"}
	newer.HolderGeneration = placeHold(t, rec, newer).Generation
	answer := h.hide(late)
	s.install(s.setup())
	answer()
	waitFor(t, readoptionGuard, "the daemon to leave the session alone", func() bool {
		return s.daemon.currentSessionShimHold() == nil
	})
	if _, err := s.daemon.adoptedShimEntry(late.OrgID, late.SessionID); err == nil {
		t.Error("this daemon has adopted the newer daemon's session")
	}
	if _, err := sessionshim.HoldOrphan(context.Background(), rec, newer); err != nil {
		t.Errorf("the newer daemon lost its hold: %v", err)
	}
	h.requireServingWithout(s, late)
}

// TestALateSessionWaitsForItsTurn: another session reconnects while a shim answers
// late. When the turn comes, the late session is adopted without another question,
// unless the shim's record says that somebody else may have taken it.
func TestALateSessionWaitsForItsTurn(t *testing.T) {
	t.Parallel()
	const (
		undisturbed = "nobody touches it"
		noDeadline  = "its shim records no deadline"
		held        = "a newer daemon holds it"
		adopted     = "a newer daemon adopts it"
	)
	for _, test := range []string{undisturbed, noDeadline, held, adopted} {
		t.Run(test, func(t *testing.T) {
			t.Parallel()
			h := newSetupHost(t, 2, readoptionGuard)
			s := h.successor("successor")
			h.release()
			s.run()
			late := h.ids[0]
			answer := h.hide(late)
			// began is called at the first attempt to adopt the late session.
			began := func() {}
			s.install(s.setup(func(cfg *SessionShimConfig) {
				prepare := cfg.PrepareAdoption
				cfg.PrepareAdoption = func(ctx context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
					if p.Identity == late {
						began()
					}
					return prepare(ctx, p)
				}
			}))
			leave := s.takeTurn()
			answer()
			s.awaitQueue(1)
			if !s.quarantined(late) {
				t.Error("the session did not wait for its turn")
			}
			registry, rec := h.record(late)
			hold := s.daemon.currentSessionShimHold()
			if !hold.untouched(rec) {
				t.Error("the record does not say that the session is untouched")
			}
			newer := sessionshim.HoldOptions{HolderID: "controller-newer"}
			switch test {
			case undisturbed:
				// Nobody else can ask the shim until its adoption begins.
				done, ok := hold.turn(context.Background(), late)
				if !ok {
					t.Fatal("no turn to ask the shim")
				}
				began = sync.OnceFunc(done)
				defer began()
			case noDeadline:
				rec.OrphanDeadlineUnixNano = 0
				requireTouched(t, hold, rec, "a record without a deadline", func() error { return registry.Put(rec) })
			case held:
				newer.HolderGeneration = placeHold(t, rec, newer).Generation
			case adopted:
				var ctrl *sessionshim.Controller
				waitFor(t, readoptionGuard, "a newer daemon to adopt the session", func() bool {
					result, err := sessionshim.Adopt(context.Background(), sessionshim.AdoptOptions{
						Registry: registry, ControllerID: newer.HolderID,
						Filter: func(id sessionshim.Identity) bool { return id == late },
					})
					if err != nil || len(result.Adopted) != 1 {
						return false
					}
					ctrl = result.Adopted[0]
					return true
				})
				t.Cleanup(func() { _ = ctrl.Close() })
				defer func() {
					if ctrl.Closed() {
						t.Error("the newer daemon lost the session")
					}
				}()
			}
			if (test == held || test == adopted) && hold.untouched(rec) {
				t.Error("the session still counts as untouched")
			}
			leave()
			if test == undisturbed || test == noDeadline {
				s.requireServing(h.ids...)
				return
			}
			waitFor(t, readoptionGuard, "the daemon to leave the session alone", func() bool {
				return s.daemon.currentSessionShimHold() == nil
			})
			if _, err := s.daemon.adoptedShimEntry(late.OrgID, late.SessionID); err == nil {
				t.Error("this daemon took the session from the newer one")
			}
			if test == held {
				if _, err := sessionshim.HoldOrphan(context.Background(), rec, newer); err != nil {
					t.Errorf("the newer daemon lost its hold: %v", err)
				}
			}
		})
	}
}

// TestUntouchedNeedsTheRecord: without a record of the same shim that has the
// deadline of this daemon's hold, the shim has to be asked.
func TestUntouchedNeedsTheRecord(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 1, readoptionGuard)
	s := h.successor("successor")
	h.release()
	id := h.ids[0]
	registry, _ := h.record(id)
	hold := s.daemon.placeSessionShimHold(resolveSessionShimConfig(s.setup()), registry, nil, nil, false)
	t.Cleanup(hold.release)
	hold.stopRenewing()
	_, rec := h.record(id)
	if !hold.untouched(rec) {
		t.Fatal("a session that this daemon has just held counts as touched")
	}
	other := rec
	other.ShimID, other.ProcessEpoch = "fedcba9876543210fedcba9876543210", rec.ProcessEpoch+1
	if hold.untouched(other) {
		t.Error("the record of another shim counts")
	}
	path := filepath.Join(registry.Dir(), id.RecordName())
	whole, err := os.ReadFile(path) //nolint:gosec // G304: the test's own registry.
	if err != nil {
		t.Fatal(err)
	}
	requireTouched(t, hold, rec, "half a record", func() error {
		return os.WriteFile(path, whole[:len(whole)/2], sessionshim.RecordFileMode) //nolint:gosec // G703: the test's own registry.
	})
	requireTouched(t, hold, rec, "a missing record", func() error { return registry.Remove(id) })
	if err := registry.Put(rec); err != nil {
		t.Fatal(err)
	}
	if !hold.untouched(rec) {
		t.Error("the restored record does not count")
	}
	hold.drop(id, errSetupInjected)
	if hold.untouched(rec) {
		t.Error("a session without a hold counts")
	}
}

// TestAWaitingLateSessionKeepsItsHold: with many slow shims, the last session waits
// for its turn longer than its shim would live without a renewal. One that a newer
// daemon takes meanwhile stops waiting.
func TestAWaitingLateSessionKeepsItsHold(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 3, setupDeadline)
	s := h.successor("successor")
	h.release()
	s.run()
	late, taken := h.ids[0], h.ids[1]
	answerLate, answerTaken := h.hide(late), h.hide(taken)
	s.install(s.setup())
	leave := s.takeTurn()
	answerLate()
	answerTaken()
	for _, id := range h.ids[:2] {
		if !h.alive(id) {
			t.Fatalf("%s ended before its shim could answer, %v after the release", id, time.Since(h.released))
		}
	}
	s.awaitQueue(2)
	time.Sleep(setupDeadline * 3 / 2)
	if !h.alive(late) || !s.quarantined(late) {
		t.Errorf("alive = %t, quarantined = %t; the session has to wait on", h.alive(late), s.quarantined(late))
	}
	_, rec := h.record(taken)
	placeHold(t, rec, sessionshim.HoldOptions{HolderID: "controller-newer"})
	s.awaitQueue(1)
	leave()
	h.requireServingWithout(s, taken)
	if _, err := s.daemon.adoptedShimEntry(taken.OrgID, taken.SessionID); err == nil {
		t.Error("this daemon took a session from the newer one")
	}
}

// TestALateSessionGetsWhatTheStartGivesTheOthers covers what an adoption does
// besides connecting the session.
func TestALateSessionGetsWhatTheStartGivesTheOthers(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 1, readoptionGuard)
	late := h.ids[0]
	h.launcher.exchange(t, late, "before-the-restart")
	s := h.successor("successor")
	h.release()
	s.run()
	registry, rec := h.record(late)
	answer := h.hide(late)
	s.install(s.setup())
	reason := sessionShimEndReasonPath(registry.Dir(), rec)
	if err := os.MkdirAll(filepath.Dir(reason), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reason, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	answer()
	s.requireServing(late)
	waitFor(t, readoptionGuard, "the session detail, which its runner needs for new credentials", func() bool {
		_, ok := s.daemon.sessionDetails.Get(late.SessionID)
		return ok
	})
	if _, err := os.Stat(reason); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the reason for an end that did not happen is still there: %v", err)
	}

	// The same session in a daemon without any other state.
	entry, err := s.daemon.adoptedShimEntry(late.OrgID, late.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	resumeFrom := entry.controller.ResumeFrom()
	if resumeFrom < 2 {
		t.Fatalf("the session resumes from %d, which leaves nothing to carry over", resumeFrom)
	}
	log := shimChildLogPath(registry.Dir(), late)
	if _, err := os.Stat(log); err != nil {
		t.Fatal(err)
	}
	quarantined := []sessionshim.QuarantinedSession{{
		OrgID: late.OrgID, SessionID: late.SessionID, ShimID: rec.ShimID, ProcessEpoch: rec.ProcessEpoch,
	}}
	d := &Daemon{shims: newSessionShimState()}
	t.Cleanup(d.shims.stopRecovery)
	d.shims.reconcileStopped, d.shims.quarantined = true, slices.Clone(quarantined)
	if d.installLateSessionShim(registry, late, entry) {
		t.Error("a daemon that has released its sessions takes another one")
	}
	d.shims.reconcileStopped = false
	if !d.installLateSessionShim(registry, late, entry) {
		t.Fatal("the session is not installed")
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	if got := d.shims.forwarded[late]; got != resumeFrom-1 {
		t.Errorf("forwarded = %d, want %d", got, resumeFrom-1)
	}
	if _, guarded := d.shims.guardedLogs[log]; !guarded {
		t.Error("nothing limits and redacts the log of the shim")
	}
}

// TestTheLatePhaseKeepsWhatTheStartKnows: which sessions are lost, and which must
// not be asked as if for the first time.
func TestTheLatePhaseKeepsWhatTheStartKnows(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 2, readoptionGuard)
	s := h.successor("successor")
	h.release()
	d := s.daemon
	registry, lost := h.record(h.ids[0])
	_, asked := h.record(h.ids[1])
	hold := d.placeSessionShimHold(resolveSessionShimConfig(s.setup()), registry, nil, nil, false)
	hold.lose(lost.Identity(), errSetupInjected)
	d.shims.mu.Lock()
	d.shims.unanswered = []sessionshim.Record{lost}
	d.shims.mu.Unlock()
	d.adoptUnansweredSessionShims()
	if d.currentSessionShimHold() != hold {
		t.Error("a session of a newer daemon is asked again")
	}
	since := time.Unix(1, 0)
	d.shims.mu.Lock()
	hold.asked[asked.Identity()] = since
	d.shims.mu.Unlock()
	next := d.holdLateSessionShims(registry, hold, []sessionshim.Record{asked})
	t.Cleanup(next.release)
	if !next.lostSession(lost.Identity()) || !next.asked[asked.Identity()].Equal(since) {
		t.Errorf("lost = %t, asked = %v, want the session lost and the other asked since %v",
			next.lostSession(lost.Identity()), next.asked[asked.Identity()], since)
	}
}

// TestTheHoldWaitsForItsOnlySession: the only shim has not answered yet and its
// record has no deadline, so there is something left to ask for.
func TestTheHoldWaitsForItsOnlySession(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 1, readoptionGuard)
	s := h.successor("successor")
	h.release()
	registry, rec := h.record(h.ids[0])
	h.hide(h.ids[0])
	rec.OrphanDeadlineUnixNano = 0
	if err := registry.Put(rec); err != nil {
		t.Fatal(err)
	}
	hold := s.daemon.placeSessionShimHold(resolveSessionShimConfig(s.setup()), registry, nil, nil, false)
	t.Cleanup(hold.release)
	if hold == nil || s.daemon.currentSessionShimHold() != hold {
		t.Error("the hold ended before the only shim could answer")
	}
}

// TestASecondRestartKeepsALateSession: the daemon restarts again while a session is
// published as quarantined. The control plane then hears that it is adopted, or that
// it is still quarantined and later adopted, and no deadline is left at the shim.
func TestASecondRestartKeepsALateSession(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"its shim is silent", "it waits for its turn", "its adoption is not reported yet"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			h := newSetupHost(t, 2, readoptionGuard)
			first := h.successor("first")
			h.release()
			first.run()
			late := h.ids[0]
			answer := h.hide(late)
			reporting := make(chan struct{})
			reported := sync.OnceFunc(func() { close(reporting) })
			var log batchLog
			first.install(first.setup(log.watch(func(b SessionShimAdoptionBatch) error {
				if !adoptedIn(b, late) {
					return nil
				}
				reported()
				return errSetupInjected
			})))
			if q, ok := quarantinedIn(log.all()[0], late); !ok || q.ControllerGeneration != 0 {
				t.Fatalf("the first daemon published %+v, want the late session quarantined", q)
			}
			switch when {
			case "its shim is silent":
			case "it waits for its turn":
				first.takeTurn()
				answer()
				first.awaitQueue(1)
			default:
				answer()
				select {
				case <-reporting:
				case <-time.After(readoptionGuard):
					t.Fatal("the late session is not adopted")
				}
			}
			first.stop()

			second := h.successor("second")
			second.run()
			log = batchLog{}
			second.install(second.setup(log.watch(nil)))
			if when == "its shim is silent" {
				if !second.quarantined(late) {
					t.Error("the second daemon does not report the silent session")
				}
				answer()
			}
			second.requireServing(h.ids...)
			if second.quarantined(late) {
				t.Error("the heartbeat still names the adopted session as quarantined")
			}
			cleared := false
			for i, b := range log.all() {
				_, quarantined := quarantinedIn(b, late)
				if quarantined == adoptedIn(b, late) || (cleared && quarantined) {
					t.Errorf("batch %d: quarantined = %t, adopted = %t, adopted before = %t", i, quarantined, adoptedIn(b, late), cleared)
				}
				cleared = cleared || !quarantined
			}
			if !cleared {
				t.Error("no batch has the session as adopted")
			}
			registry, err := sessionshim.NewRegistry(h.launcher.registry)
			if err != nil {
				t.Fatal(err)
			}
			waitFor(t, readoptionGuard, "the shim to drop its deadline", func() bool {
				rec, err := registry.Get(late)
				return err == nil && rec.Phase != shimwire.PhaseOrphaned && rec.OrphanDeadlineUnixNano == 0
			})
		})
	}
}

// TestALateSessionCanEnd covers what ends the wait for a shim that stays silent.
func TestALateSessionCanEnd(t *testing.T) {
	t.Parallel()
	// The deadline of the shims is so long that no session ends by it before its
	// case does, or before a wait for the case gives up.
	const deadline = 2 * readoptionGuard
	for _, test := range []struct {
		name string
		end  func(h *setupHost, s *setupDaemon, late sessionshim.Identity)
	}{
		{name: "the daemon stops", end: func(_ *setupHost, s *setupDaemon, _ sessionshim.Identity) { s.stop() }},
		{name: "its shim is gone", end: func(h *setupHost, s *setupDaemon, late sessionshim.Identity) {
			registry, rec := h.record(late)
			// The shim still runs, and may write its record once more after a hold.
			waitFor(h.t, readoptionGuard, "the daemon to see that the record is gone", func() bool {
				if err := registry.RemoveIncarnation(late, rec.ShimID, rec.ProcessEpoch); err != nil {
					h.t.Error(err)
				}
				return s.daemon.currentSessionShimHold() == nil
			})
		}},
		{name: "its deadline passes", end: func(_ *setupHost, s *setupDaemon, _ sessionshim.Identity) { s.ahead.Store(int64(deadline)) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newSetupHost(t, 2, deadline)
			s := h.successor("successor")
			s.daemon.shims.setSessionShimClock(s.now, time.After)
			h.release()
			s.run()
			h.hide(h.ids[0])
			s.install(s.setup())
			s.requireServing(h.ids[1])
			if s.daemon.currentSessionShimHold() == nil {
				t.Fatal("the hold has ended before its session")
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				test.end(h, s, h.ids[0])
				waitFor(t, readoptionGuard, "the hold to end", func() bool {
					s.daemon.shims.mu.RLock()
					defer s.daemon.shims.mu.RUnlock()
					return s.daemon.shims.successorHold == nil
				})
			}()
			<-done
		})
	}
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
			case p.Identity == last && answer == nil:
				t.Error("the pass reached the last shim before the first one")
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
