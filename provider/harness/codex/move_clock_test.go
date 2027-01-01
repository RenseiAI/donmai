//go:build unix

package codex

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/internal/movetest"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// Stop does not end the app-server. Ending the session context does, and that
// alone leaves its process group no time at all.
func TestMoveClock(t *testing.T) {
	t.Parallel()
	movetest.Adapter{Start: func(t *testing.T, s movetest.Session) func(context.Context) error {
		cmd := movetest.Command(s.Dir, s.Program)
		configureOwnedProcessGroup(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		s.Spawned(cmd.Process.Pid)
		p := &Provider{cmd: cmd, ownedProcess: newOwnedProcess(cmd)}
		exited := make(chan struct{})
		go func() { _ = p.ownedProcess.wait(); close(exited) }()
		h := newHandle(p, nil, agent.Spec{}, HandleOptions{})
		ended, end := context.WithCancel(context.Background())
		end()
		t.Cleanup(func() { _ = p.stopProcess(ended); <-exited })
		return func(ctx context.Context) error {
			if err := h.Stop(ctx); err != nil {
				return err
			}
			return p.stopProcess(ended)
		}
	}}.Check(t)
}

// startSavingServer starts the app-server of a named terminal session. It saves
// a file in dir for longer than own after TERM.
func startSavingServer(ctx context.Context, t *testing.T, dir string, own time.Duration) *namedInteractiveAppServer {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	server, err := startNamedInteractiveAppServer(ctx, self, codexFakeNamedAppServerOpts,
		agent.Spec{SessionName: "saves", Cwd: dir}, interactiveLaunch{},
		map[string]string{codexFakeNamedAppServerEnv: "1", codexFakeNamedAppServerCrashModeEnv: "save_on_term"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server.killGrace = own
	t.Cleanup(func() { _ = server.close() })
	return server
}

// This app-server runs beside the terminal, in the process group of the runner.
func TestMoveClockNamedAppServer(t *testing.T) {
	t.Parallel()
	const own = 500 * time.Millisecond
	movetest.Adapter{Own: own, NoGroup: true, Start: func(t *testing.T, s movetest.Session) func(context.Context) error {
		server := startSavingServer(s.Run, t, s.Dir, own)
		if err := os.WriteFile(filepath.Join(s.Dir, "ready"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return server.stopForMove
	}}.Check(t)
}

// A move of the terminal session also waits for that app-server.
func TestMoveTerminalStopsNamedAppServer(t *testing.T) {
	dir := t.TempDir()
	registryDir, err := os.MkdirTemp("", "mv") // a short path for the socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(registryDir) })
	id := sessionshim.Identity{OrgID: "org-mv", SessionID: "sess-named"}
	for k, v := range (sessionshim.Launch{Identity: id, RegistryDir: registryDir, Orphan: sessionshim.DefaultOrphanPolicy(), ProcessEpoch: 1}).Env() {
		t.Setenv(k, v)
	}
	if err := os.WriteFile(filepath.Join(dir, "partial"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(dir, "program")
	if err := os.WriteFile(program, []byte("#!/bin/sh\ntrap 'exit 0' INT\nwhile :; do sleep 0.05; done\n"), 0o700); err != nil { //nolint:gosec // a test program
		t.Fatal(err)
	}
	server := startSavingServer(t.Context(), t, dir, 200*time.Millisecond)
	handle, err := spawnNamedInteractivePTY(t.Context(), program, Options{}, agent.Spec{
		SessionName: "saves", Cwd: dir, Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24, ResumeExisting: true},
	}, interactiveLaunch{}, server, server.close)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = handle.Stop(context.Background()) })
	registry, err := sessionshim.NewRegistry(registryDir)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := registry.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
	defer cancel()
	ctrl, err := sessionshim.Dial(ctx, rec, sessionshim.ControllerOptions{ControllerID: "controller", DialTimeout: testlimit.Hang})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })
	prepared, err := ctrl.MoveControl(ctx, shimwire.MoveControl{Action: shimwire.MoveControlPrepare, QuietIntervalNanos: int64(time.Millisecond), TimeoutNanos: int64(testlimit.Hang)})
	if err != nil || prepared.Status != "prepared" {
		t.Fatalf("prepare = %+v, %v", prepared, err)
	}
	reply, err := ctrl.MoveControl(ctx, shimwire.MoveControl{Action: shimwire.MoveControlCommit, PrepareID: prepared.RequestID, ExitGraceMs: new(int64(20_000)), TimeoutNanos: int64(testlimit.Hang)})
	_, statErr := os.Stat(filepath.Join(dir, "saved"))
	if err != nil || reply.Status != "committed" || (statErr != nil && !reply.EscalatedToSignal) {
		t.Fatalf("commit = %+v, %v, saved: %v", reply, err, statErr)
	}
}

// The shim sends TERM and the app-server exits while its helper still saves.
// The waiter of the app-server then ends the rest of the group. It must neither
// repeat the TERM nor kill before the grace ends.
func TestMoveHelperOutlivesAppServer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
	cmd := movetest.Command(dir, `(trap 'sleep 7 && touch saved; exit 0' TERM; touch ready; while :; do sleep 0.05; done) & trap 'exit 0' TERM; while :; do sleep 0.05; done`)
	configureOwnedProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &Provider{cmd: cmd, ownedProcess: newOwnedProcess(cmd)}
	exited := make(chan struct{})
	go func() { _ = p.ownedProcess.wait(); close(exited) }()
	for deadline := time.Now().Add(testlimit.Hang); !exists("ready"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the helper did not start")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ctx, exit := movebudget.WithExit(ctx, new(int64(60_000)), 0)
	if err := newHandle(p, nil, agent.Spec{}, HandleOptions{}).Stop(ctx); err != nil || !movebudget.Term(ctx, cmd.Process.Pid) {
		t.Fatalf("Stop: %v", err)
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	<-exited
	if _, killed := exit.Result(); !exists("saved") || killed {
		t.Fatalf("saved %v, kill reported %v", exists("saved"), killed)
	}
}
