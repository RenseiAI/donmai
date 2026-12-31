//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/sessionshim"
)

// stopHangGuard only stops a test that hangs.
const stopHangGuard = 30 * time.Second

// stopTestDaemon is a daemon that runs one direct session with script, once the
// script has written the ready file named by its first argument.
func stopTestDaemon(t *testing.T, script string, w stopWindow) (d *Daemon, pid int) {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready")
	d = New(Options{HTTPHost: "127.0.0.1:0", SkipRegistration: true})
	d.stopWindowOverride = &w
	d.spawner = NewWorkerSpawner(SpawnerOptions{
		Projects:              []ProjectConfig{{ID: "x", Repository: "github.com/a/b"}},
		MaxConcurrentSessions: 1,
		WorkerCommand:         []string{"/bin/sh", "-c", script, "sh", ready},
	})
	d.setState(StateRunning)
	handle, err := d.spawner.AcceptWork(SessionSpec{SessionID: "direct", Repository: "github.com/a/b"})
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-handle.PID, syscall.SIGKILL) })
	waitStop(t, "the session to start", func() bool { _, err := os.Stat(ready); return err == nil })
	return d, handle.PID
}

func waitStop(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(stopHangGuard); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func groupGone(pid int) bool { return errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) }

// TestStopLetsSessionsRecordTheirFinalState pins that a stop, through the
// service manager's signal and through the stop endpoint, returns only after a
// session has written its final state, although that takes longer than the grace
// of a single-session stop.
func TestStopLetsSessionsRecordTheirFinalState(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(t *testing.T, d *Daemon)
	}{
		{"service stop", func(t *testing.T, d *Daemon) {
			if err := NewServer(d).StopDaemon(time.Time{}); err != nil {
				t.Fatalf("StopDaemon: %v", err)
			}
		}},
		{"stop endpoint", func(t *testing.T, d *Daemon) {
			s := NewServer(d)
			results := make(chan error, 1)
			s.stopAttemptResults = results
			go s.completeStop(s.stopTimeouts())
			select {
			case err := <-results:
				if err != nil {
					t.Fatalf("first stop attempt: %v", err)
				}
			case <-time.After(stopHangGuard):
				t.Fatal("the stop did not finish")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			final := filepath.Join(t.TempDir(), "final")
			script := fmt.Sprintf(`trap 'sleep 1; printf done > %q; exit 0' TERM; : > "$1"; while :; do sleep 0.05; done`, final)
			d, pid := stopTestDaemon(t, script, stopWindow{wait: 50 * time.Millisecond, grace: stopHangGuard, reap: time.Second})
			tc.stop(t, d)
			if raw, err := os.ReadFile(final); err != nil || string(raw) != "done" { //nolint:gosec // G304: a path in t.TempDir().
				t.Errorf("final state = %q, %v; want it written before the stop ended", raw, err)
			}
			if d.State() != StateStopped || !groupGone(pid) {
				t.Errorf("state = %q, session gone = %v; want a stopped daemon and no session", d.State(), groupGone(pid))
			}
		})
	}
}

// TestStopKillsASessionThatIgnoresSIGTERM pins that the daemon force-ends such a
// session itself, before it exits.
func TestStopKillsASessionThatIgnoresSIGTERM(t *testing.T) {
	d, pid := stopTestDaemon(t, `trap '' TERM; : > "$1"; while :; do sleep 0.05; done`,
		stopWindow{wait: 50 * time.Millisecond, grace: 500 * time.Millisecond, reap: stopHangGuard})
	start := time.Now()
	if err := NewServer(d).StopDaemon(time.Time{}); err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 550*time.Millisecond {
		t.Errorf("stop took %s, want the wait and the whole grace before SIGKILL", elapsed)
	}
	if !groupGone(pid) {
		t.Error("the session outlived the stop")
	}
}

// TestStopLeavesShimSessionsRunning pins that a stop ends only the sessions the
// daemon runs directly. A session in its own shim process keeps its processes
// and its terminal, is not waited for, and the next daemon adopts it.
func TestStopLeavesShimSessionsRunning(t *testing.T) {
	f := newShimSpawnFixture(t)
	d := f.daemon
	if _, err := d.spawner.AcceptWork(f.interactiveSpec("shimmed")); err != nil {
		t.Fatalf("accept the shim session: %v", err)
	}
	id := f.identity("shimmed")
	f.exchange(t, id, "before")
	entry, err := d.adoptedShimEntry(id.OrgID, id.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	harness := entry.controller.HarnessIdentity().PID
	registry, err := sessionshim.NewRegistry(f.registry)
	if err != nil {
		t.Fatal(err)
	}
	before, err := registry.Get(id)
	if err != nil {
		t.Fatal(err)
	}

	d.setState(StateRunning)
	ready := filepath.Join(t.TempDir(), "ready")
	d.spawner.opts.WorkerCommand = []string{"/bin/sh", "-c", `trap '' TERM; : > "$1"; while :; do sleep 0.05; done`, "sh", ready}
	direct, err := d.spawner.AcceptWork(SessionSpec{SessionID: "direct", ProjectID: "p1", Repository: "https://example.invalid/x/y"})
	if err != nil {
		t.Fatalf("accept the direct session: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-direct.PID, syscall.SIGKILL) })
	waitStop(t, "the direct session to start", func() bool { _, err := os.Stat(ready); return err == nil })

	d.stopWindowOverride = &stopWindow{wait: 50 * time.Millisecond, grace: 200 * time.Millisecond, reap: stopHangGuard}
	if err := NewServer(d).StopDaemon(time.Time{}); err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
	if !groupGone(direct.PID) {
		t.Error("the direct session outlived the stop")
	}
	for name, pid := range map[string]int{"shim": before.PID, "harness": harness} {
		if err := syscall.Kill(pid, 0); err != nil {
			t.Errorf("the stop ended the %s process: %v", name, err)
		}
	}

	events := newShimEventRecorder()
	next := New(Options{SkipRegistration: true, SessionShim: SessionShimConfig{
		EnableAdoption: true, OrgID: f.orgID, RegistryDir: f.registry,
		OnSessionEvent:        events.record,
		OnSessionEventDurable: func(sessionshim.Identity, sessionshim.ControllerEvent) error { return nil },
	}})
	t.Cleanup(next.ReleaseAdoptedSessionShims)
	if err := next.adoptSessionShims(context.Background()); err != nil {
		t.Fatalf("the next daemon's adoption: %v", err)
	}
	after, err := next.adoptedShimEntry(id.OrgID, id.SessionID)
	if err != nil {
		t.Fatalf("the next daemon did not adopt the session: %v", err)
	}
	if got := after.controller.HarnessIdentity().PID; got != harness {
		t.Errorf("harness pid after the stop = %d, want the same process %d", got, harness)
	}
	(&shimSpawnFixture{daemon: next, events: events}).exchange(t, id, "after")
}

// TestStopWithOnlyShimSessionsDoesNotWait pins that a shim session does not use
// up the time to stop.
func TestStopWithOnlyShimSessionsDoesNotWait(t *testing.T) {
	f := newShimSpawnFixture(t)
	if _, err := f.daemon.spawner.AcceptWork(f.interactiveSpec("alone")); err != nil {
		t.Fatalf("accept: %v", err)
	}
	f.daemon.setState(StateRunning)
	f.daemon.stopWindowOverride = &stopWindow{wait: 25 * time.Second, grace: time.Second, reap: time.Second}
	start := time.Now()
	if err := NewServer(f.daemon).StopDaemon(time.Time{}); err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Errorf("stop took %s; it waited for a session it does not run", elapsed)
	}
}

// TestStopKeepsTheHTTPServerForItsSessions pins that sessions can still reach
// the daemon while the stop waits for them, also when a drain request is open,
// and that a session which finishes in time gets no signal.
func TestStopKeepsTheHTTPServerForItsSessions(t *testing.T) {
	dir := t.TempDir()
	finish, signalled := filepath.Join(dir, "finish"), filepath.Join(dir, "signalled")
	script := fmt.Sprintf(`trap ': > %q' TERM; : > "$1"; until [ -e %q ]; do sleep 0.05; done`, signalled, finish)
	d, _ := stopTestDaemon(t, script, stopWindow{wait: stopHangGuard, grace: time.Second, reap: time.Second})
	srv := NewServer(d)
	if _, err := srv.Start(); err != nil {
		t.Fatalf("start the HTTP server: %v", err)
	}
	base := "http://" + srv.Addr()

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		if res, err := http.Post(base+"/api/daemon/drain", "application/json", strings.NewReader("{}")); err == nil { //nolint:gosec // G107: the test's own loopback server.
			_ = res.Body.Close()
		}
	}()
	waitStop(t, "the drain to begin", func() bool { return d.State() == StateDraining })

	stopped := make(chan error, 1)
	go func() { stopped <- srv.StopDaemon(time.Time{}) }()
	waitStop(t, "the stop to begin", func() bool {
		d.lifecycleMu.Lock()
		defer d.lifecycleMu.Unlock()
		return d.stopGen != nil
	})
	for range 10 {
		res, err := http.Get(base + "/api/daemon/status") //nolint:gosec // G107: the test's own loopback server.
		if err != nil {
			t.Fatalf("the daemon does not answer while a session still runs: %v", err)
		}
		_ = res.Body.Close()
		time.Sleep(20 * time.Millisecond)
	}
	if err := os.WriteFile(finish, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("StopDaemon: %v", err)
		}
	case <-time.After(stopHangGuard):
		t.Fatal("the stop did not end after its last session")
	}
	<-drained
	if _, err := os.Stat(signalled); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a session that finished in time was signalled (%v)", err)
	}
	if res, err := http.Get(base + "/api/daemon/status"); err == nil { //nolint:gosec // G107: the test's own loopback server.
		_ = res.Body.Close()
		t.Error("the HTTP server still answers after the stop")
	}
}

func TestSessionStopWindow(t *testing.T) {
	for _, tc := range []struct {
		drainSeconds int
		want         time.Duration
	}{{600, 45 * time.Second}, {45, 45 * time.Second}, {10, 10 * time.Second}} {
		d := New(Options{})
		d.config = &Config{AutoUpdate: AutoUpdateConfig{DrainTimeoutSeconds: tc.drainSeconds}}
		if got := d.sessionStopWindow(); got.wait != tc.want || got.grace != 10*time.Second {
			t.Errorf("drainTimeoutSeconds %d: window = %+v, want a wait of %s and a grace of 10s", tc.drainSeconds, got, tc.want)
		}
	}
	if attempt, _ := NewServer(New(Options{})).stopTimeouts(); attempt != StopTimeout {
		t.Errorf("a stop through the endpoint has %s, want %s", attempt, StopTimeout)
	}
}

// TestStopFitsTheCallersDeadline pins that a deadline shortens the wait for
// sessions and leaves them their time to record their final state.
func TestStopFitsTheCallersDeadline(t *testing.T) {
	final := filepath.Join(t.TempDir(), "final")
	script := fmt.Sprintf(`trap 'sleep 2; printf done > %q; exit 0' TERM; : > "$1"; while :; do sleep 0.05; done`, final)
	d, pid := stopTestDaemon(t, script, stopWindow{wait: stopHangGuard, grace: 6 * time.Second, reap: time.Second, rest: time.Second})
	start := time.Now()
	deadline := start.Add(12 * time.Second)
	if err := NewServer(d).StopDaemon(deadline); err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
	// 12 s minus the server's half second and the 8 s from SIGTERM on leave 3.5 s
	// of waiting; the session then needs 2 s.
	if elapsed := time.Since(start); elapsed < 5*time.Second || time.Now().After(deadline) {
		t.Errorf("stop took %s, want the shortened wait, the session's 2s, and an end before the 12s deadline", elapsed)
	}
	if raw, err := os.ReadFile(final); err != nil || string(raw) != "done" { //nolint:gosec // G304: a path in t.TempDir().
		t.Errorf("final state = %q, %v; want it written before the stop ended", raw, err)
	}
	if !groupGone(pid) {
		t.Error("the session outlived the stop")
	}
}

// TestSecondStopShortensTheFirst pins that a stop which waits for sessions keeps
// the earlier deadline of a second caller, and that both get its result.
func TestSecondStopShortensTheFirst(t *testing.T) {
	final := filepath.Join(t.TempDir(), "final")
	script := fmt.Sprintf(`trap 'sleep 1; printf done > %q; exit 0' TERM; : > "$1"; while :; do sleep 0.05; done`, final)
	d, pid := stopTestDaemon(t, script, stopWindow{wait: stopHangGuard, grace: 6 * time.Second, reap: time.Second, rest: time.Second})
	server := NewServer(d)
	first := make(chan error, 1)
	go func() { first <- server.StopDaemon(time.Time{}) }()
	waitStop(t, "the first stop to wait for sessions", func() bool {
		d.stopCallers.mu.Lock()
		defer d.stopCallers.mu.Unlock()
		return d.stopCallers.joined != nil
	})
	deadline := time.Now().Add(12 * time.Second)
	if err := server.StopDaemon(deadline); err != nil {
		t.Errorf("second StopDaemon: %v", err)
	}
	if time.Now().After(deadline) {
		t.Error("the stop missed the deadline of its second caller")
	}
	if err := <-first; err != nil {
		t.Errorf("first StopDaemon: %v", err)
	}
	if raw, err := os.ReadFile(final); err != nil || string(raw) != "done" { //nolint:gosec // G304: a path in t.TempDir().
		t.Errorf("final state = %q, %v; want it written before the stop ended", raw, err)
	}
	if !groupGone(pid) {
		t.Error("the session outlived the stop")
	}
}

// TestStopCallersKeepTheEarliestDeadline covers who counts.
func TestStopCallersKeepTheEarliestDeadline(t *testing.T) {
	t.Parallel()
	var c stopCallers
	start := time.Now()
	in := func(d time.Duration) context.Context {
		ctx, cancel := context.WithDeadline(context.Background(), start.Add(d))
		t.Cleanup(cancel)
		return ctx
	}
	check := func(what string, want time.Duration) {
		t.Helper()
		ctx, cancel, _ := c.within(context.Background())
		defer cancel()
		end, ok := ctx.Deadline()
		if ok != (want != 0) || (ok && !end.Equal(start.Add(want))) {
			t.Errorf("%s: deadline %s after the start (set: %v), want %s", what, end.Sub(start), ok, want)
		}
	}
	c.join(context.Background())
	check("no deadline", 0)
	c.join(in(3 * time.Hour))
	leave := c.join(in(time.Hour))
	c.join(in(2 * time.Hour))
	check("three callers", time.Hour)
	c.join(in(-time.Hour))
	check("a caller whose time is over", time.Hour)
	leave()
	check("the earliest has left", 2*time.Hour)

	_, _, joined := c.within(context.Background())
	c.join(in(time.Hour))
	select {
	case <-joined:
	default:
		t.Error("a stop that waits is not told about a new caller")
	}
}

// TestStopFitsADeadlineShorterThanTheGrace pins that such a stop skips the wait
// and still force-ends a session before the deadline.
func TestStopFitsADeadlineShorterThanTheGrace(t *testing.T) {
	d, pid := stopTestDaemon(t, `trap '' TERM; : > "$1"; while :; do sleep 0.05; done`,
		stopWindow{wait: stopHangGuard, grace: stopHangGuard, reap: 2 * time.Second, rest: time.Second})
	start := time.Now()
	deadline := start.Add(6 * time.Second)
	if err := NewServer(d).StopDaemon(deadline); err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
	// 5.5 s are left for the stop, and a quarter of them for the cleanup.
	if elapsed := time.Since(start); elapsed < 4*time.Second || time.Now().After(deadline) {
		t.Errorf("stop took %s, want SIGKILL after about 4s and an end before the 6s deadline", elapsed)
	}
	if !groupGone(pid) {
		t.Error("the session outlived the stop")
	}
}

// TestStopWindowWithinADeadline checks the production times. left is the time
// Daemon.Stop has; zero stands for no deadline.
func TestStopWindowWithinADeadline(t *testing.T) {
	w := New(Options{}).sessionStopWindow()
	w.wait = stopSessionWait
	for _, tc := range []struct{ left, wait, grace time.Duration }{
		{0, 45 * time.Second, 10 * time.Second},
		{StopTimeout, 45 * time.Second, 10 * time.Second},
		{2 * time.Minute, 45 * time.Second, 10 * time.Second},
		{40 * time.Second, 27 * time.Second, 10 * time.Second},
		{13 * time.Second, 0, 10 * time.Second},
		{8 * time.Second, 0, 6 * time.Second},
		{2 * time.Second, 0, 1500 * time.Millisecond},
		{-time.Second, 0, sessionTerminationGrace},
	} {
		now, ctx := time.Now(), context.Background()
		if tc.left != 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, now.Add(tc.left))
			defer cancel()
		}
		wait := max(w.waitUntil(ctx, now).Sub(now), 0)
		if grace := w.graceWithin(ctx, now.Add(wait)); wait != tc.wait || grace != tc.grace {
			t.Errorf("with %s left: wait %s and grace %s, want %s and %s", tc.left, wait, grace, tc.wait, tc.grace)
		}
	}
}

// TestStopRefusesOtherLifecycleWorkAtOnce pins that a drain, an update and a
// restart preparation get a clear answer while a stop still waits for its
// sessions, and that a drain which was open before is answered too.
func TestStopRefusesOtherLifecycleWorkAtOnce(t *testing.T) {
	finish := filepath.Join(t.TempDir(), "finish")
	script := fmt.Sprintf(`trap '' TERM; : > "$1"; until [ -e %q ]; do sleep 0.05; done`, finish)
	d, _ := stopTestDaemon(t, script, stopWindow{wait: 50 * time.Second, grace: time.Second, reap: time.Second})
	srv := NewServer(d)
	if _, err := srv.Start(); err != nil {
		t.Fatalf("start the HTTP server: %v", err)
	}
	type answer struct {
		status int
		body   []byte
		err    error
	}
	post := func(path string) <-chan answer {
		done := make(chan answer, 1)
		go func() {
			res, err := http.Post("http://"+srv.Addr()+path, "application/json", nil) //nolint:gosec // G107: the test's own loopback server.
			if err != nil {
				done <- answer{err: err}
				return
			}
			defer func() { _ = res.Body.Close() }()
			body, err := io.ReadAll(res.Body)
			done <- answer{res.StatusCode, body, err}
		}()
		return done
	}
	openDrain := post("/api/daemon/drain")
	waitStop(t, "the drain to begin", func() bool { return d.State() == StateDraining })
	stopped := make(chan error, 1)
	go func() { stopped <- srv.StopDaemon(time.Time{}) }()
	waitStop(t, "the stop to begin", func() bool {
		d.lifecycleMu.Lock()
		defer d.lifecycleMu.Unlock()
		return d.stopGen != nil
	})

	for _, tc := range []struct {
		name, want string
		answer     <-chan answer
	}{
		{"the open drain", errDrainSuperseded.Error(), openDrain},
		{"drain", "cannot drain: the daemon is stopping", post("/api/daemon/drain")},
		{"update", afclient.DaemonRestartCauseDaemonStopping, post("/api/daemon/update")},
		{"restart prepare", afclient.DaemonRestartCauseDaemonStopping, post("/api/daemon/restart/prepare")},
	} {
		select {
		case got := <-tc.answer:
			var body struct{ Message, Cause string }
			err := errors.Join(got.err, json.Unmarshal(got.body, &body))
			if err != nil || got.status != http.StatusConflict || !strings.Contains(body.Message+body.Cause, tc.want) {
				t.Errorf("%s: status %d, body %s, error %v; want a conflict that says %q", tc.name, got.status, got.body, err, tc.want)
			}
		case <-time.After(testlimit.Hang):
			t.Errorf("%s: no answer while the stop waits", tc.name)
		}
	}
	select {
	case err := <-stopped:
		t.Errorf("the stop ended early: %v", err)
	default:
	}
	if err := os.WriteFile(finish, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Errorf("StopDaemon: %v", err)
	}
}

// TestStopDoesNotWaitForASlowEventStore pins that a shim event which is still
// being recorded cannot hold a stop, nor a release outside a stop.
func TestStopDoesNotWaitForASlowEventStore(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		limit time.Duration
		run   func(d *Daemon) error
	}{
		{"stop with a deadline", 3 * time.Second, func(d *Daemon) error {
			return NewServer(d).StopDaemon(time.Now().Add(3 * time.Second))
		}},
		{"stop", 20 * time.Second, func(d *Daemon) error { return NewServer(d).StopDaemon(time.Time{}) }},
		{"release", 20 * time.Second, func(d *Daemon) error { d.ReleaseAdoptedSessionShims(); return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := New(Options{SkipRegistration: true, SessionShim: SessionShimConfig{EnableAdoption: true, RegistryDir: t.TempDir()}})
			d.setState(StateRunning)
			d.shims.wg.Add(1) // a consumer whose event store does not answer
			t.Cleanup(d.shims.wg.Done)
			done := make(chan error, 1)
			start := time.Now()
			go func() { done <- tc.run(d) }()
			select {
			case err := <-done:
				if err != nil || time.Since(start) > tc.limit {
					t.Errorf("ended after %s with %v, want success within %s", time.Since(start), err, tc.limit)
				}
			case <-time.After(stopHangGuard):
				t.Fatal("still waiting for the event store")
			}
		})
	}
}

// TestStopDoesNotReadOnAfterASession pins that a helper which outlived its
// session, in a process group of its own, and keeps the session's output open,
// neither delays a stop past its time nor makes it fail.
func TestStopDoesNotReadOnAfterASession(t *testing.T) {
	for name, trap := range map[string]string{"the session exits": "exit 0", "the session is killed": ""} {
		t.Run(name, func(t *testing.T) {
			helper := filepath.Join(t.TempDir(), "helper.pid")
			script := fmt.Sprintf(`trap '%s' TERM
perl -e 'setpgrp(0,0); open(F, ">", $ARGV[0]); close(F); sleep 600' "$1" & echo $! > %q
while :; do sleep 0.05; done`, trap, helper)
			d, pid := stopTestDaemon(t, script, stopWindow{wait: 50 * time.Millisecond, grace: 500 * time.Millisecond, reap: 5 * time.Second})
			helperPID := waitPIDFile(t, helper)
			t.Cleanup(func() { _ = syscall.Kill(helperPID, syscall.SIGKILL) })

			if err := NewServer(d).StopDaemon(time.Time{}); err != nil {
				t.Errorf("StopDaemon: %v", err)
			}
			if !groupGone(pid) {
				t.Error("the session outlived the stop")
			}
			if err := syscall.Kill(helperPID, 0); err != nil {
				t.Fatalf("the helper (pid %d) did not keep the output open: %v", helperPID, err)
			}
		})
	}
}

// TestReleaseWithNoTimeLeftStillJoinsConsumers pins that a stop whose time is
// used up still joins the event consumers that end at once.
func TestReleaseWithNoTimeLeftStillJoinsConsumers(t *testing.T) {
	d := New(Options{SkipRegistration: true, SessionShim: SessionShimConfig{EnableAdoption: true, RegistryDir: t.TempDir()}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var ended atomic.Bool
	d.shims.wg.Add(1)
	time.AfterFunc(20*time.Millisecond, func() {
		ended.Store(true)
		d.shims.wg.Done()
	})
	d.releaseAdoptedSessionShims(ctx)
	if !ended.Load() {
		t.Error("the release did not wait for a consumer that was about to end")
	}
}
