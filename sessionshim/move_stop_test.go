//go:build darwin || linux

package sessionshim

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/shimwire"
)

// A stop request never ends the session beside a move. During the commit it
// waits for the end of the move, before the commit it ends the move.
func TestStopBesideMove(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		headless bool
		commit   bool // the stop arrives during the commit
	}{
		{name: "terminal during the commit", commit: true},
		{name: "terminal before the commit"},
		{name: "headless during the commit", headless: true, commit: true},
		{name: "headless before the commit", headless: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := shortTempDir(t)
			exists := func(name string) bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
			registry, err := NewRegistry(dir)
			if err != nil {
				t.Fatal(err)
			}
			id := Identity{OrgID: "org-mv", SessionID: "sess-stop"}
			var shim *Shim
			if tc.headless {
				run, end := context.WithCancel(context.Background())
				t.Cleanup(end)
				runner := NewInProcessRunner(end)
				runner.SetMoveHooks(InProcessMoveHooks{
					Prepare: func(context.Context, time.Duration) (HeadlessMovePrepareResult, error) {
						return HeadlessMovePrepareResult{}, nil
					},
					Commit: func(context.Context) error {
						_ = os.WriteFile(filepath.Join(dir, "saving"), nil, 0o600)
						select {
						case <-run.Done():
						case <-time.After(2 * time.Second):
							_ = os.WriteFile(filepath.Join(dir, "saved"), nil, 0o600)
						}
						return nil
					},
				})
				go func() {
					<-run.Done()
					runner.Finish(RunnerExit{})
				}()
				shim, err = StartHeadless(HeadlessOptions{Identity: id, Registry: registry, Runner: runner, WorkareaPath: dir, Orphan: settledOrphanPolicy(), ProcessEpoch: 1})
			} else {
				script := `trap '' INT; trap 'touch saving; sleep 2; touch saved; exit 0' TERM; cd "$1" && touch ready; while :; do sleep 0.05; done`
				shim, err = Start(Options{Identity: id, Registry: registry, WorkareaPath: dir, Spec: ptyhost.Spec{Command: []string{"sh", "-c", script, "sh", dir}}, Orphan: settledOrphanPolicy(), ProcessEpoch: 1})
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = shim.Terminate(ctx)
				_ = shim.Close()
			})
			if !tc.headless {
				waitForCondition(t, testlimit.Hang, "the process to start", func() bool { return exists("ready") })
			}
			rec, err := registry.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
			defer cancel()
			options := ControllerOptions{ControllerID: "controller", DialTimeout: testlimit.Hang}
			if tc.headless {
				options.Workload = WorkloadHeadless
			}
			ctrl, err := Dial(ctx, rec, options)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ctrl.Close() })
			prepare := shimwire.MoveControl{Action: shimwire.MoveControlPrepare, QuietIntervalNanos: int64(time.Millisecond), TimeoutNanos: int64(testlimit.Hang)}
			prepared, err := ctrl.MoveControl(ctx, prepare)
			if err != nil || prepared.Status != "prepared" {
				t.Fatalf("prepare = %+v, %v", prepared, err)
			}
			commit := shimwire.MoveControl{Action: shimwire.MoveControlCommit, PrepareID: prepared.RequestID, ExitGraceMs: new(int64(30_000)), TimeoutNanos: int64(testlimit.Hang)}
			if !tc.commit {
				if err := ctrl.Stop(shimwire.StopOperator); err != nil {
					t.Fatal(err)
				}
				for _, late := range []shimwire.MoveControl{commit, prepare} {
					if reply, err := ctrl.MoveControl(ctx, late); err == nil && (reply.Status != "refused" || reply.RefusalCode != "session_not_running") {
						t.Fatalf("%s after the stop = %+v", late.Action, reply)
					}
				}
			} else {
				type result struct {
					reply shimwire.MoveControl
					err   error
				}
				done := make(chan result, 1)
				go func() { reply, err := ctrl.MoveControl(ctx, commit); done <- result{reply, err} }()
				waitForCondition(t, testlimit.Hang, "the process to save", func() bool { return exists("saving") })
				if err := ctrl.Stop(shimwire.StopOperator); err != nil {
					t.Fatal(err)
				}
				// A terminal session reports its TERM as an escalation.
				if got := <-done; got.err != nil || got.reply.Status != "committed" || got.reply.EscalatedToSignal == tc.headless || !exists("saved") {
					t.Fatalf("saved %v, commit = %+v, %v", exists("saved"), got.reply, got.err)
				}
			}
			select {
			case <-shim.TerminalDone():
			case <-ctx.Done():
				t.Fatal("the stop did not end the session")
			}
		})
	}
}

// The runner can stop a terminal session itself, for example at the run limit.
// The move takes over that stop, whether it is over, waits or comes later.
func TestMoveJoinsTerminalStop(t *testing.T) {
	t.Parallel()
	const ready, loop = `cd "$1"; touch ready; `, `while :; do sleep 0.05; done`
	// A second signal would end the sleep and lose the file.
	const save = `trap 'touch asked' INT; trap 'touch saving; sleep 3 && touch saved; exit 0' TERM; ` + ready + loop
	for _, tc := range []struct {
		name, script string
		run          func(stop, commit func(), await func(file string))
		saved        bool
	}{
		{"killed before the commit", `trap '' INT TERM; ` + ready + loop, func(stop, commit func(), _ func(string)) {
			stop()
			commit()
		}, false},
		{"waits at the commit", save, func(stop, commit func(), await func(string)) {
			go stop()
			await("saving")
			commit()
		}, true},
		{"starts during the commit", save, func(stop, commit func(), await func(string)) {
			go commit()
			await("asked")
			stop()
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := shortTempDir(t)
			await := func(name string) {
				t.Helper()
				waitForCondition(t, testlimit.Hang, name, func() bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil })
			}
			registry, err := NewRegistry(dir)
			if err != nil {
				t.Fatal(err)
			}
			id := Identity{OrgID: "org-mv", SessionID: "sess-join"}
			shim, err := Start(Options{Identity: id, Registry: registry, WorkareaPath: dir, Spec: ptyhost.Spec{Command: []string{"sh", "-c", tc.script, "sh", dir}}, Orphan: settledOrphanPolicy(), ProcessEpoch: 1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = shim.Close() })
			await("ready")
			rec, err := registry.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
			defer cancel()
			ctrl, err := Dial(ctx, rec, ControllerOptions{ControllerID: "controller", DialTimeout: testlimit.Hang})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ctrl.Close() })
			prepared, err := ctrl.MoveControl(ctx, shimwire.MoveControl{Action: shimwire.MoveControlPrepare, QuietIntervalNanos: int64(time.Millisecond), TimeoutNanos: int64(testlimit.Hang)})
			if err != nil || prepared.Status != "prepared" {
				t.Fatalf("prepare = %+v, %v", prepared, err)
			}
			type result struct {
				shimwire.MoveControl
				err   error
				saved bool
			}
			done := make(chan result, 1)
			tc.run(func() {
				own, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_ = shim.Session().Stop(own)
			}, func() {
				reply, err := ctrl.MoveControl(ctx, shimwire.MoveControl{Action: shimwire.MoveControlCommit, PrepareID: prepared.RequestID, ExitGraceMs: new(int64(20_000)), TimeoutNanos: int64(testlimit.Hang)})
				_, statErr := os.Stat(filepath.Join(dir, "saved"))
				done <- result{reply, err, statErr == nil}
			}, await)
			if got := <-done; got.err != nil || got.Status != "committed" || !got.EscalatedToSignal || got.saved != tc.saved {
				t.Fatalf("commit = %+v", got)
			}
		})
	}
}
