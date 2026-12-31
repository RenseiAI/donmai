package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
)

// TestNew_HTTPPortZero_IsEphemeral asserts the Wave 12 / C3 contract:
// constructing a Daemon with Options{HTTPPort: 0} preserves the zero
// value. The library no longer auto-fills DefaultHTTPPort — callers
// that need 7734 (afcli/daemon_run.go) substitute it themselves before
// constructing Options. Tests pass HTTPPort: 0 to mean "ephemeral
// port: kernel picks a free port at listener bind time".
func TestNew_HTTPPortZero_IsEphemeral(t *testing.T) {
	t.Parallel()
	d := New(Options{
		ConfigPath: "/dev/null",
		HTTPHost:   "127.0.0.1",
		HTTPPort:   0,
	})
	if got := d.opts.HTTPPort; got != 0 {
		t.Fatalf("opts.HTTPPort after New = %d, want 0 (ephemeral); the library must NOT auto-fill DefaultHTTPPort", got)
	}
}

// TestNew_HTTPPortExplicit_Preserved double-checks the cobra-layer
// substitution path: when the caller supplies an explicit port (e.g.
// afcli/daemon_run.go after `if port == 0 { port = DefaultHTTPPort }`),
// New preserves the value verbatim.
func TestNew_HTTPPortExplicit_Preserved(t *testing.T) {
	t.Parallel()
	d := New(Options{
		ConfigPath: "/dev/null",
		HTTPHost:   "127.0.0.1",
		HTTPPort:   DefaultHTTPPort,
	})
	if got := d.opts.HTTPPort; got != DefaultHTTPPort {
		t.Fatalf("opts.HTTPPort = %d, want %d (cobra layer substitutes the well-known port)", got, DefaultHTTPPort)
	}
}

// TestEphemeralPortNoCollision soaks the C3 fix: N concurrent servers with
// HTTPPort: 0 must all bind successfully (no shared 7734 collision) and each
// Server.Addr() must report a non-zero ephemeral port string. The workers keep
// their listeners live until after the parent compares every address: otherwise
// an earlier worker can release a port and make a later, valid kernel reuse
// look like a collision.
//
// Run under -race with -count=5 to catch lingering flakiness; this
// test exists specifically because Wave 11's parallel daemon tests
// hit the port-7734 bind race when daemon.New auto-filled the
// default port.
func TestEphemeralPortNoCollision(t *testing.T) {
	t.Parallel()

	const N = 8

	type startResult struct {
		index int
		addr  string
		err   error
	}
	results := make(chan startResult, N)
	release := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(N)
	t.Cleanup(func() {
		close(release)
		workers.Wait()
	})

	for i := 0; i < N; i++ {
		go func(i int) {
			defer workers.Done()
			// Build a Server directly — avoids Daemon.Start's registration RPC +
			// config-load path. The C3 fix is about Server.Start binding; a
			// Daemon shell is enough to thread Options{HTTPPort: 0} through
			// NewServer.
			d := New(Options{
				ConfigPath: "/dev/null",
				HTTPHost:   "127.0.0.1",
				HTTPPort:   0,
			})

			srv := NewServer(d)
			errCh, err := srv.Start()
			if err != nil {
				results <- startResult{index: i, err: err}
				return
			}
			results <- startResult{index: i, addr: srv.Addr()}
			<-release
			ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
			defer cancel()
			_ = srv.Shutdown(ctx)
			// Drain errCh so the serve goroutine exits cleanly.
			select {
			case <-errCh:
			case <-time.After(2 * time.Second):
			}
		}(i)
	}

	seenPorts := make(map[int]int, N)
	for range N {
		result := <-results
		if result.err != nil {
			t.Fatalf("server %d Start: %v", result.index, result.err)
		}
		if result.addr == "" {
			t.Fatalf("server %d Addr() = empty after Start; expected ephemeral host:port", result.index)
		}
		// Server.Addr() must NOT report the literal "127.0.0.1:0" after
		// Start — the listener captures the kernel-picked port via
		// listener.Addr() and rewrites s.addr.
		if strings.HasSuffix(result.addr, ":0") {
			t.Fatalf("server %d Addr() = %q after Start; ephemeral port was not captured", result.index, result.addr)
		}

		_, portStr, err := net.SplitHostPort(result.addr)
		if err != nil {
			t.Fatalf("net.SplitHostPort(%q): %v", result.addr, err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			t.Fatalf("port not numeric in %q: %v", result.addr, err)
		}
		if port == 0 {
			t.Fatalf("ephemeral port resolved to 0 in %q", result.addr)
		}

		if prev, ok := seenPorts[port]; ok {
			t.Fatalf("port %d is simultaneously bound by servers %d and %d", port, prev, result.index)
		}
		seenPorts[port] = result.index
	}
}

func TestRuntimeCredentialsReturnsConsistentSnapshot(t *testing.T) {
	t.Parallel()

	d := New(Options{ConfigPath: "/dev/null"})
	d.mu.Lock()
	d.workerID = "wkr_test"
	d.jwt = "runtime-token"
	d.mu.Unlock()

	workerID, token := d.RuntimeCredentials()
	if workerID != "wkr_test" || token != "runtime-token" {
		t.Fatalf("RuntimeCredentials() = (%q, %q), want (%q, %q)", workerID, token, "wkr_test", "runtime-token")
	}
}

func TestDaemonStopDoesNotCacheIncompleteErrorAfterFinalDeadlineRelease(t *testing.T) {
	spawner := NewWorkerSpawner(SpawnerOptions{})
	spawner.mu.Lock()
	spawner.sessions["last"] = &spawnedSession{handle: SessionHandle{SessionID: "last"}, spec: SessionSpec{SessionID: "last"}}
	spawner.mu.Unlock()
	spawner.drainBeforeContextSnapshot = func() {
		spawner.mu.Lock()
		delete(spawner.sessions, "last")
		spawner.mu.Unlock()
	}

	d := New(Options{})
	d.spawner = spawner
	d.setState(StateRunning)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := d.Stop(ctx); err != nil {
		t.Fatalf("Stop after final release = %v, want nil", err)
	}
	if err := d.Stop(context.Background()); err != nil {
		t.Fatalf("repeated Stop cached error = %v, want nil", err)
	}
}

func TestDaemonStopPropagatesReservationAwareDrainError(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	spawner := NewWorkerSpawner(SpawnerOptions{
		Projects:              []ProjectConfig{{ID: "x", Repository: "github.com/a/b"}},
		MaxConcurrentSessions: 1,
		OnPreSpawn: func(SessionSpec, []string) ([]string, error) {
			close(entered)
			<-release
			return nil, fmt.Errorf("pre-spawn stopped")
		},
	})
	d := New(Options{})
	d.spawner = spawner
	d.setState(StateRunning)
	d.mu.Lock()
	d.config = &Config{AutoUpdate: AutoUpdateConfig{DrainTimeoutSeconds: 1}}
	d.mu.Unlock()

	acceptDone := make(chan error, 1)
	go func() {
		_, err := spawner.AcceptWork(SessionSpec{SessionID: "reserved", Repository: "github.com/a/b"})
		acceptDone <- err
	}()
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := d.Stop(ctx)
	var incomplete *DrainIncompleteError
	if !errors.As(err, &incomplete) {
		t.Fatalf("Stop error = %v, want DrainIncompleteError", err)
	}
	if incomplete.SpawnReservations != 1 {
		t.Fatalf("DrainIncompleteError reservations = %d, want 1", incomplete.SpawnReservations)
	}

	select {
	case <-d.Done():
		t.Fatal("Done closed after incomplete drain")
	default:
	}
	if got := d.State(); got != StateDraining {
		t.Fatalf("State after incomplete Stop = %q, want %q", got, StateDraining)
	}
	// Lifecycle methods racing or following stop initiation must not reopen the
	// admission barrier, even while a later Stop retry is still possible.
	d.Resume()
	if spawner.IsAccepting() {
		t.Fatal("Resume reopened admission after Stop initiation")
	}
	if err := d.Start(context.Background()); err == nil {
		t.Fatal("Start succeeded after Stop initiation")
	}

	close(release)
	if err := <-acceptDone; err == nil {
		t.Fatal("AcceptWork unexpectedly succeeded")
	}
	if err := d.Stop(context.Background()); err != nil {
		t.Fatalf("retry Stop after reservation release: %v", err)
	}
	select {
	case <-d.Done():
	default:
		t.Fatal("Done remained open after successful retry")
	}
	if got := d.State(); got != StateStopped {
		t.Fatalf("State after successful retry = %q, want %q", got, StateStopped)
	}
}

func TestDaemon_StopSessionAcknowledgesNaturalCleanupOwnership(t *testing.T) {
	probe := newNaturalOwnershipProbe(t, "natural-daemon")
	probe.wrapCancel(t)

	d := New(Options{})
	d.spawner = probe.spawner
	d.setState(StateRunning)

	probe.assertPublished(t, d.ActiveSessions())
	if got := d.ActiveSessionCount(); got != 1 {
		t.Fatalf("Daemon.ActiveSessionCount during natural cleanup = %d, want 1", got)
	}
	if !d.StopSession(probe.sessionID) {
		t.Fatal("first Daemon.StopSession did not acknowledge naturally owned cleanup")
	}
	if !d.StopSession(probe.sessionID) {
		t.Fatal("repeated Daemon.StopSession did not acknowledge naturally owned cleanup")
	}
	probe.assertPublished(t, d.ActiveSessions())
	probe.assertNoTerminationOrCancellation(t)

	probe.release()
	ev := waitSpawnerEvent(t, probe.ended, "daemon natural ownership Ended event")
	if ev.Handle.State != SessionCompleted {
		t.Fatalf("Ended state = %q, want %q", ev.Handle.State, SessionCompleted)
	}
	if got := probe.cancelCount(); got != 1 {
		t.Fatalf("natural reaper cancellation count = %d, want 1", got)
	}
	waitForActiveCount(t, probe.spawner, 0)
	if got := d.ActiveSessions(); len(got) != 0 {
		t.Fatalf("Daemon.ActiveSessions after registry release = %+v, want empty", got)
	}
	if d.StopSession(probe.sessionID) {
		t.Fatal("Daemon.StopSession acknowledged a released generation")
	}
}
