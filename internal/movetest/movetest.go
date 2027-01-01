// Package movetest checks that a harness adapter keeps to the one clock of a
// session move. Only tests use it.
package movetest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

const (
	idle = `while :; do sleep 0.05; done`
	// long answers TERM by saving a file for longer than any adapter waits on
	// its own. It still writes output then, and a closed pipe would end it.
	long = `trap 'sleep 8 && echo saved && mv partial saved; exit 0' TERM; touch ready; ` + idle
	// short is done before an adapter that waits would kill it.
	short = `trap 'sleep 2 && echo saved && mv partial saved; exit 0' TERM; touch ready; ` + idle
	// In helper another process of the group saves. The main process exits on
	// TERM. In orphan it exits before that.
	helper = `(trap 'sleep 2 && mv partial saved; exit 0' TERM; touch armed; ` + idle + `) </dev/null >/dev/null 2>&1 & ` +
		`trap 'exit 0' TERM; while [ ! -e armed ]; do sleep 0.01; done; touch ready; `
	orphan = helper + `exit 0`
)

// Command is a shell that runs program in dir.
func Command(dir, program string) *exec.Cmd {
	cmd := exec.Command("sh", "-c", program) //nolint:gosec // fixed test programs
	cmd.Dir = dir
	return cmd
}

// Session is what an adapter starts its process with.
type Session struct {
	Run context.Context
	Dir string
	// Program is the shell program to run. It creates "ready" in Dir, and
	// "saved" some time after TERM. An adapter that sends no TERM brings its
	// own program.
	Program string
	// Helper is set if not the main process saves, but a helper that outlives it.
	Helper bool
	// Spawned takes a process group that the adapter reports to the runner.
	Spawned func(pgid int)
}

// Adapter is the stop path of one harness adapter.
type Adapter struct {
	// Own is how long an ordinary stop waits before it kills.
	Own time.Duration
	// NoGroup is set for a process without a process group of its own. Nothing
	// waits for the helpers of such a process.
	NoGroup bool
	// Sweeps is set if the adapter kills the helpers of a process that exits.
	Sweeps bool
	// Start runs a process and returns the Stop of the adapter.
	Start func(t *testing.T, s Session) (stop func(context.Context) error)
}

// Check stops the adapter with and without a move, the way the runner and the
// shim do. Once a move returns, its processes are gone. So the file is saved by
// then, or the move reports a kill. The subtests are parallel.
func (a Adapter) Check(t *testing.T) {
	const soon = 300 * time.Millisecond
	for _, tc := range []struct {
		name    string
		program string // long by default
		grace   *int64 // nil without a negotiated grace
		move    bool
		lost    bool          // the controller goes away while the process saves
		ends    bool          // the run ends while the process saves
		stopped time.Duration // an ordinary stop starts this long before the move
		ended   bool          // that stop is the end of the run
		saved   bool
		killed  bool
		either  bool // the ordinary stop may kill, but then the move must say so
		atMin   time.Duration
	}{
		{name: "save", grace: new(int64(60_000)), move: true, saved: true},
		{name: "controller lost", grace: new(int64(60_000)), move: true, lost: true, saved: true},
		{name: "run ends", grace: new(int64(60_000)), move: true, ends: true, saved: true},
		{name: "run ended", grace: new(int64(60_000)), move: true, stopped: soon, ended: true, either: true},
		{name: "run ended long ago", grace: new(int64(60_000)), move: true, stopped: a.Own + time.Second, ended: true, either: true},
		{name: "stopped", program: short, grace: new(int64(60_000)), move: true, stopped: soon, either: true},
		{name: "helper", program: helper + idle, grace: new(int64(20_000)), move: true, saved: true},
		{name: "helper of an exited process", program: orphan, grace: new(int64(20_000)), move: true, saved: !a.Sweeps, killed: a.Sweeps},
		{name: "helper after the run", program: orphan, grace: new(int64(20_000)), move: true, stopped: soon, ended: true, either: true},
		{name: "kill", grace: new(int64(200)), move: true, killed: true, atMin: 200 * time.Millisecond},
		{name: "zero", grace: new(int64(0)), move: true, killed: true},
		{name: "older controller", move: true, killed: true, atMin: a.Own},
		{name: "ordinary stop", atMin: a.Own},
	} {
		isHelper := tc.program == orphan || tc.program == helper+idle
		if isHelper && a.NoGroup {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "partial"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			exists := func(name string) bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
			if tc.program == "" {
				tc.program = long
			}
			run, end := context.WithCancel(context.WithoutCancel(t.Context()))
			defer end()
			proc := sessionshim.NewInProcessRunner(end)
			stop := a.Start(t, Session{Run: run, Dir: dir, Program: tc.program, Helper: isHelper, Spawned: proc.RegisterHarnessPGID})
			for deadline := time.Now().Add(testlimit.Hang); !exists("ready"); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the process did not start")
				}
			}
			ordinary := func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_ = stop(ctx)
			}
			go func() {
				<-run.Done() // the runner answers this with a stop of its own
				ordinary()
				proc.Finish(sessionshim.RunnerExit{})
			}()
			switch {
			case tc.ended:
				end()
			case tc.stopped > 0:
				go ordinary()
			case tc.program == orphan:
				time.Sleep(soon) // let the adapter notice the exit
			}
			time.Sleep(tc.stopped)
			ctx, exit := context.Background(), &movebudget.Exit{}
			if tc.move {
				bounded, cancel := context.WithTimeout(ctx, 2*time.Minute)
				defer cancel()
				ctx, exit = movebudget.WithExit(bounded, tc.grace, 0)
				if tc.lost {
					time.AfterFunc(soon, cancel)
				}
				proc.SetMoveHooks(sessionshim.InProcessMoveHooks{Commit: stop})
			}
			if tc.ends {
				time.AfterFunc(soon, end)
			}
			start := time.Now()
			var err error
			if tc.move {
				err = proc.StopWithReason(ctx, shimwire.StopReasonSessionMove)
			} else {
				err = stop(ctx)
			}
			elapsed := time.Since(start)
			if err != nil && !tc.lost {
				t.Fatal(err)
			}
			_, killed := exit.Result()
			saved := exists("saved")
			ok := saved == tc.saved && killed == tc.killed
			if tc.either {
				ok = saved || killed
			}
			if !ok || elapsed < tc.atMin {
				t.Fatalf("saved %v, kill reported %v after %v", saved, killed, elapsed)
			}
		})
	}
}
