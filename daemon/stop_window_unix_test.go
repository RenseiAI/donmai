//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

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
			if err := NewServer(d).StopDaemon(); err != nil {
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
	if err := NewServer(d).StopDaemon(); err != nil {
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
	if err := NewServer(d).StopDaemon(); err != nil {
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
	if err := NewServer(f.daemon).StopDaemon(); err != nil {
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
	go func() { stopped <- srv.StopDaemon() }()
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
