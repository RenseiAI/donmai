package sessionshim

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/shimwire"
)

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestShim_PreparedMoveAutoAbortsOnDisconnectAndTimeout(t *testing.T) {
	t.Parallel()

	t.Run("PTY shim auto-unfreezes input when controller disconnects after prepare", func(t *testing.T) {
		t.Parallel()
		dir := shortTempDir(t)
		registry, err := NewRegistry(dir)
		if err != nil {
			t.Fatalf("NewRegistry: %v", err)
		}
		id := Identity{OrgID: "org-mv", SessionID: "sess-pty-disc"}
		shim, err := Start(Options{
			Identity:     id,
			Registry:     registry,
			ProcessEpoch: 1,
			WorkareaPath: dir + "/wa",
			Spec:         ptyhost.Spec{Command: []string{"/bin/sh", "-c", "cat"}},
			Orphan:       settledOrphanPolicy(),
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = shim.Terminate(ctx)
			_ = shim.Close()
		})

		rec, err := registry.Get(id)
		if err != nil {
			t.Fatalf("registry.Get: %v", err)
		}
		ctrl, err := Dial(t.Context(), rec, ControllerOptions{ControllerID: "ctrl-disc"})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}

		prep, err := ctrl.MoveControl(t.Context(), shimwire.MoveControl{
			Action:             shimwire.MoveControlPrepare,
			QuietIntervalNanos: int64(20 * time.Millisecond),
			StopBoundNanos:     int64(2 * time.Second),
		})
		if err != nil || prep.Status != "prepared" {
			t.Fatalf("MoveControl(prepare) = %+v, %v", prep, err)
		}
		if !shim.Session().InputFrozen() {
			t.Fatal("expected PTY input frozen after prepare")
		}

		// Drop controller connection without sending Commit or Abort.
		_ = ctrl.Close()

		waitForCondition(t, 2*time.Second, "PTY input unfrozen on controller disconnect", func() bool {
			return !shim.Session().InputFrozen()
		})
		if _, err := shim.Session().WriteInput([]byte("still-alive\n")); err != nil {
			t.Fatalf("WriteInput after disconnect auto-abort: %v", err)
		}
		select {
		case <-shim.Session().Done():
			t.Fatal("PTY exited after controller disconnect auto-abort")
		default:
		}
	})

	t.Run("PTY shim auto-unfreezes input when prepare timeout expires without commit", func(t *testing.T) {
		t.Parallel()
		dir := shortTempDir(t)
		registry, err := NewRegistry(dir)
		if err != nil {
			t.Fatalf("NewRegistry: %v", err)
		}
		id := Identity{OrgID: "org-mv", SessionID: "sess-pty-timeout"}
		shim, err := Start(Options{
			Identity:     id,
			Registry:     registry,
			ProcessEpoch: 1,
			WorkareaPath: dir + "/wa",
			Spec:         ptyhost.Spec{Command: []string{"/bin/sh", "-c", "cat"}},
			Orphan:       settledOrphanPolicy(),
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = shim.Terminate(ctx)
			_ = shim.Close()
		})
		shim.SetMovePrepareTimeout(80 * time.Millisecond)

		rec, err := registry.Get(id)
		if err != nil {
			t.Fatalf("registry.Get: %v", err)
		}
		ctrl, err := Dial(t.Context(), rec, ControllerOptions{ControllerID: "ctrl-timeout"})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = ctrl.Close() })

		prep, err := ctrl.MoveControl(t.Context(), shimwire.MoveControl{
			Action:             shimwire.MoveControlPrepare,
			QuietIntervalNanos: int64(20 * time.Millisecond),
			StopBoundNanos:     int64(2 * time.Second),
		})
		if err != nil || prep.Status != "prepared" {
			t.Fatalf("MoveControl(prepare) = %+v, %v", prep, err)
		}
		if !shim.Session().InputFrozen() {
			t.Fatal("expected PTY input frozen after prepare")
		}

		waitForCondition(t, 2*time.Second, "PTY input unfrozen on prepare timeout", func() bool {
			return !shim.Session().InputFrozen()
		})
		if _, err := shim.Session().WriteInput([]byte("resumed\n")); err != nil {
			t.Fatalf("WriteInput after timeout auto-abort: %v", err)
		}
	})

	t.Run("headless shim auto-aborts quiesce on disconnect and prepare timeout", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"disconnect", "timeout"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				dir := shortTempDir(t)
				registry, err := NewRegistry(dir)
				if err != nil {
					t.Fatalf("NewRegistry: %v", err)
				}
				id := Identity{OrgID: "org-mv", SessionID: "sess-hl-" + mode}
				runCtx, runCancel := context.WithCancel(context.Background())
				t.Cleanup(runCancel)
				inProc := NewInProcessRunner(runCancel)

				var aborted atomic.Bool
				inProc.SetMoveHooks(InProcessMoveHooks{
					Prepare: func(context.Context, time.Duration) (HeadlessMovePrepareResult, error) {
						return HeadlessMovePrepareResult{}, nil
					},
					Abort: func() {
						aborted.Store(true)
					},
					Commit: func(context.Context) error { return nil },
				})
				go func() {
					<-runCtx.Done()
					inProc.Finish(RunnerExit{ExitCode: 0})
				}()

				shim, err := StartHeadless(HeadlessOptions{
					Identity:     id,
					Registry:     registry,
					Runner:       inProc,
					WorkareaPath: dir + "/wa",
					Orphan:       settledOrphanPolicy(),
					ProcessEpoch: 1,
				})
				if err != nil {
					t.Fatalf("StartHeadless: %v", err)
				}
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					_ = shim.Terminate(ctx)
					_ = shim.Close()
				})
				if mode == "timeout" {
					shim.SetMovePrepareTimeout(80 * time.Millisecond)
				}

				rec, err := registry.Get(id)
				if err != nil {
					t.Fatalf("registry.Get: %v", err)
				}
				ctrl, err := Dial(t.Context(), rec, ControllerOptions{
					Workload:     WorkloadHeadless,
					ControllerID: "ctrl-hl-" + mode,
				})
				if err != nil {
					t.Fatalf("Dial: %v", err)
				}
				t.Cleanup(func() { _ = ctrl.Close() })

				prep, err := ctrl.MoveControl(t.Context(), shimwire.MoveControl{
					Action:         shimwire.MoveControlPrepare,
					StopBoundNanos: int64(2 * time.Second),
				})
				if err != nil || prep.Status != "prepared" {
					t.Fatalf("MoveControl(prepare) = %+v, %v", prep, err)
				}
				if aborted.Load() {
					t.Fatal("Abort called prematurely after prepare")
				}

				if mode == "disconnect" {
					_ = ctrl.Close()
				}
				waitForCondition(t, 2*time.Second, "headless AbortMoveStop on "+mode, aborted.Load)
			})
		}
	})
}
