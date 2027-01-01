package sessionshim

import (
	"context"
	"errors"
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

		other, err := ctrl.MoveControl(t.Context(), shimwire.MoveControl{Action: shimwire.MoveControlPrepare, QuietIntervalNanos: int64(time.Millisecond)})
		if err != nil || other.Status != "refused" {
			t.Errorf("duplicate prepare = %q, %v", other.Status, err)
		}
		requireExpiredCommitRefused(t, ctrl, other.RequestID)
		abort, err := ctrl.MoveControl(t.Context(), shimwire.MoveControl{Action: shimwire.MoveControlAbort, PrepareID: other.RequestID})
		if err != nil || abort.Status != "refused" || !shim.Session().InputFrozen() {
			t.Errorf("foreign abort = %q, %v", abort.Status, err)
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
		requireExpiredCommitRefused(t, ctrl, prep.RequestID)
		if _, err := shim.Session().WriteInput([]byte("resumed\n")); err != nil {
			t.Fatalf("WriteInput after timeout auto-abort: %v", err)
		}
	})

	t.Run("headless shim auto-aborts quiesce on disconnect and prepare timeout", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"disconnect", "timeout", "refusal"} {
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

				var aborted, retained atomic.Bool
				inProc.SetMoveHooks(InProcessMoveHooks{
					Retain: func() { retained.Store(true) },
					Prepare: func(context.Context, time.Duration) (HeadlessMovePrepareResult, error) {
						if mode == "refusal" {
							return HeadlessMovePrepareResult{}, context.DeadlineExceeded
						}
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
				if mode == "refusal" {
					if err != nil || prep.Status != "refused" || prep.RefusalCode != "safe_point_timeout" || !aborted.Load() || runCtx.Err() != nil {
						t.Fatalf("prepare must abort before refusing and leave runner alive: status=%q aborted=%v err=%v", prep.Status, aborted.Load(), err)
					}
					requireExpiredCommitRefused(t, ctrl, prep.RequestID)
					return
				}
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
				if retained.Load() != (mode == "disconnect") {
					t.Fatalf("retention on %s = %t", mode, retained.Load())
				}
				if mode == "timeout" {
					requireExpiredCommitRefused(t, ctrl, prep.RequestID)
				}
			})
		}
	})
}

func requireExpiredCommitRefused(t *testing.T, ctrl *Controller, prepareID uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	reply, err := ctrl.MoveControl(ctx, shimwire.MoveControl{Action: shimwire.MoveControlCommit, PrepareID: prepareID})
	if err != nil || reply.Status != "refused" {
		t.Fatalf("expired prepare accepted commit: status=%q err=%v", reply.Status, err)
	}
}

func TestHeadlessMoveStopRefusal(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	runCtx, stop := context.WithCancel(t.Context())
	defer stop()
	r := NewInProcessRunner(stop)
	go func() {
		<-runCtx.Done()
		r.Finish(RunnerExit{})
	}()
	refusal := errors.New("tool still running")
	var aborted bool
	r.SetMoveHooks(InProcessMoveHooks{
		Prepare: func(context.Context, time.Duration) (HeadlessMovePrepareResult, error) {
			return HeadlessMovePrepareResult{}, refusal
		},
		Abort:  func() { aborted = true },
		Commit: func(context.Context) error { t.Error("committed refused move"); return nil },
	})
	s := &Shim{runner: r}
	err := s.terminateRunnerWithReason(ctx, shimwire.StopReasonSessionMove)
	if !errors.Is(err, refusal) || !aborted || runCtx.Err() != nil {
		t.Fatalf("direct stop must propagate prepare refusal and preserve runner: aborted=%v err=%v", aborted, err)
	}

	aborted = false
	r.SetMoveHooks(InProcessMoveHooks{
		Prepare: func(context.Context, time.Duration) (HeadlessMovePrepareResult, error) {
			return HeadlessMovePrepareResult{}, nil
		},
		Commit: func(context.Context) error { return context.DeadlineExceeded },
		Abort:  func() { aborted = true },
	})
	err = s.terminateRunnerWithReason(ctx, shimwire.StopReasonSessionMove)
	if !errors.Is(err, context.DeadlineExceeded) || aborted || runCtx.Err() != nil {
		t.Fatalf("commit failure aborted=%v canceled=%v err=%v", aborted, runCtx.Err() != nil, err)
	}
}

func TestMoveBlockedReply(t *testing.T) {
	conn, _ := cleanupTestUnixPair(t)
	if err := conn.SetWriteDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := conn.Write(make([]byte, 65536)); err != nil {
			break
		}
	}
	if err := conn.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	ctrl := &controllerConn{conn: conn, w: shimwire.NewWriter(conn), selected: shimwire.V6}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &Shim{gen: 1, ctrl: ctrl, movePrepared: true, moveOwner: &moveAttempt{id: 1, ctrl: ctrl, ctx: ctx, cancel: cancel, released: make(chan struct{})}}
	done := make(chan error, 1)
	go func() {
		done <- s.dispatchMoveControl(ctrl, shimwire.HeartbeatMsg{Generation: 1, MoveControl: &shimwire.MoveControl{Action: shimwire.MoveControlAbort, RequestID: 2, PrepareID: 1, TimeoutNanos: int64(200 * time.Millisecond)}}, nil)
	}()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("abort did not release preparation")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("abort reply blocked")
	}
	if err := conn.SetWriteDeadline(time.Now()); err == nil {
		t.Fatal("connection still open")
	}
}
