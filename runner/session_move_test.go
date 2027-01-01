package runner

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/ptyhost"
)

type fakeInterruptibleHandle struct {
	events      chan agent.Event
	interrupted atomic.Bool
	stopped     atomic.Bool
	interruptFn func(ctx context.Context) error
	stopFn      func(ctx context.Context) error
}

func newFakeInterruptibleHandle() *fakeInterruptibleHandle {
	return &fakeInterruptibleHandle{
		events: make(chan agent.Event, 8),
	}
}

func (f *fakeInterruptibleHandle) SessionID() string                    { return "fake-headless" }
func (f *fakeInterruptibleHandle) Events() <-chan agent.Event           { return f.events }
func (f *fakeInterruptibleHandle) Inject(context.Context, string) error { return nil }
func (f *fakeInterruptibleHandle) Interrupt(ctx context.Context) error {
	f.interrupted.Store(true)
	if f.interruptFn != nil {
		return f.interruptFn(ctx)
	}
	return nil
}

func (f *fakeInterruptibleHandle) Stop(ctx context.Context) error {
	f.stopped.Store(true)
	if f.stopFn != nil {
		return f.stopFn(ctx)
	}
	return nil
}

func TestHeadlessMoveController_StopForMove(t *testing.T) {
	t.Parallel()

	t.Run("stops new turns, interrupts at safe point when SupportsInterrupt, waits for active tool call", func(t *testing.T) {
		t.Parallel()
		h := newFakeInterruptibleHandle()
		ctrl := NewHeadlessMoveController(h, agent.Capabilities{SupportsInterrupt: true})

		// Active tool call starts and finishes well inside StopBound.
		ctrl.ObserveEvent(agent.ToolUseEvent{ToolUseID: "tool-1", ToolName: "Read"})
		go func() {
			time.Sleep(30 * time.Millisecond)
			ctrl.ObserveEvent(agent.ToolResultEvent{ToolUseID: "tool-1", Content: "ok"})
		}()

		res, err := ctrl.StopForMove(context.Background(), HeadlessMoveStopOptions{
			StopBound: 300 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("StopForMove: %v", err)
		}
		if ctrl.CanStartNewTurn() {
			t.Error("CanStartNewTurn = true after StopForMove, want false")
		}
		if res.StopReason != StopReasonSessionMove {
			t.Errorf("StopReason = %q, want %q", res.StopReason, StopReasonSessionMove)
		}
		if !res.Interrupted || !h.interrupted.Load() {
			t.Error("expected Interrupt to be called when SupportsInterrupt=true")
		}
		if !h.stopped.Load() {
			t.Error("expected handle.Stop to be called")
		}
		if len(res.LostWork) != 0 {
			t.Errorf("LostWork = %+v, want empty when tool call completed before bound", res.LostWork)
		}
	})

	for _, tc := range []struct {
		name              string
		supportsInterrupt bool
	}{
		{"unsupported interrupt", false},
		{"failed interrupt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newFakeInterruptibleHandle()
			h.interruptFn = func(context.Context) error { return errors.New("interrupt failed") }
			ctrl := NewHeadlessMoveController(h, agent.Capabilities{SupportsInterrupt: tc.supportsInterrupt})
			ctrl.ObserveEvent(agent.ToolUseEvent{ToolUseID: "busy", ToolName: "Edit"})
			_, err := ctrl.StopForMove(t.Context(), HeadlessMoveStopOptions{
				StopBound: 10 * time.Millisecond,
				CheckpointFn: func(context.Context) error {
					t.Error("checkpoint attempted while tool still running")
					return errors.New("push rejected")
				},
			})
			var refusal *MoveStopRefusalError
			if !errors.As(err, &refusal) || refusal.Code != MoveRefusalSafePointTimeout {
				t.Errorf("want safe point timeout, got %v", err)
			}
			if h.stopped.Load() || !ctrl.CanStartNewTurn() {
				t.Error("prepare refusal must leave the handle running and allow new turns")
			}
			if h.interrupted.Load() != tc.supportsInterrupt {
				t.Error("interrupt attempt did not match capability")
			}
		})
	}

	t.Run("records interrupted active tool call in lostWork when stop bound expires", func(t *testing.T) {
		t.Parallel()
		h := newFakeInterruptibleHandle()
		ctrl := NewHeadlessMoveController(h, agent.Capabilities{SupportsInterrupt: true})

		// Active tool call never completes before the 50ms stop bound.
		ctrl.ObserveEvent(agent.ToolUseEvent{ToolUseID: "tool-slow", ToolName: "Bash"})

		res, err := ctrl.StopForMove(context.Background(), HeadlessMoveStopOptions{
			StopBound: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("StopForMove: %v", err)
		}
		if !h.interrupted.Load() || !res.Interrupted {
			t.Error("expected timed-out tool to be interrupted")
		}
		if len(res.LostWork) != 1 {
			t.Fatalf("len(LostWork) = %d, want 1 (%+v)", len(res.LostWork), res.LostWork)
		}
		got := res.LostWork[0]
		if got.Kind != "tool_call" || got.ToolUseID != "tool-slow" || got.ToolName != "Bash" || got.Reason != "interrupted_at_stop_bound" {
			t.Errorf("LostWork[0] = %+v, unexpected fields", got)
		}
	})

	t.Run("interrupts timed-out tool call before capturing checkpoint", func(t *testing.T) {
		t.Parallel()
		h := newFakeInterruptibleHandle()
		ctrl := NewHeadlessMoveController(h, agent.Capabilities{SupportsInterrupt: true})
		ctrl.ObserveEvent(agent.ToolUseEvent{ToolUseID: "tool-race", ToolName: "Edit"})

		var interruptedBeforeCheckpoint bool
		_, err := ctrl.StopForMove(context.Background(), HeadlessMoveStopOptions{
			StopBound: 30 * time.Millisecond,
			CheckpointFn: func(context.Context) error {
				interruptedBeforeCheckpoint = h.interrupted.Load()
				return nil
			},
		})
		if err != nil {
			t.Fatalf("StopForMove: %v", err)
		}
		if !interruptedBeforeCheckpoint {
			t.Fatal("expected active timed-out tool call to be interrupted BEFORE checkpoint capture")
		}
	})

	t.Run("missing handle clears earlier preparation", func(t *testing.T) {
		t.Parallel()
		ctrl := NewHeadlessMoveController(newFakeInterruptibleHandle(), agent.Capabilities{})
		if _, err := ctrl.Prepare(t.Context(), time.Second); err != nil {
			t.Fatal(err)
		}
		ctrl.SetHandle(nil)
		_, err := ctrl.StopForMove(t.Context(), HeadlessMoveStopOptions{})
		var refusal *MoveStopRefusalError
		if !errors.As(err, &refusal) || refusal.Code != MoveRefusalSessionNotRunning || !ctrl.CanStartNewTurn() {
			t.Fatalf("missing handle did not abort preparation: %v", err)
		}
	})

	for _, state := range []string{"idle", "busy"} {
		t.Run("checkpoint push failure refuses without stopping predecessor/"+state, func(t *testing.T) {
			t.Parallel()
			h := newFakeInterruptibleHandle()
			ctrl := NewHeadlessMoveController(h, agent.Capabilities{SupportsInterrupt: true})

			if state == "busy" {
				ctrl.ObserveEvent(agent.ToolUseEvent{ToolUseID: "busy", ToolName: "Edit"})
			}
			_, err := ctrl.StopForMove(context.Background(), HeadlessMoveStopOptions{
				StopBound: 100 * time.Millisecond,
				CheckpointFn: func(context.Context) error {
					return errors.New("remote rejected ref")
				},
			})
			var refusal *MoveStopRefusalError
			if !errors.As(err, &refusal) || refusal.Code != MoveRefusalCheckpointPushFailed {
				t.Fatalf("err = %v, want *MoveStopRefusalError{Code: %q}", err, MoveRefusalCheckpointPushFailed)
			}
			if h.stopped.Load() {
				t.Error("handle.Stop must not be called when checkpoint push fails")
			}
			if !ctrl.CanStartNewTurn() {
				t.Error("CanStartNewTurn should be restored after checkpoint push refusal")
			}
		})
	}
}

func TestFailedMoveHeadless(t *testing.T) {
	h := newFakeInterruptibleHandle()
	h.stopFn = func(context.Context) error { return context.DeadlineExceeded }
	c := NewHeadlessMoveController(h, agent.Capabilities{})
	_, err := c.StopForMove(t.Context(), HeadlessMoveStopOptions{})
	if !errors.Is(err, context.DeadlineExceeded) || c.CanStartNewTurn() || !c.moveHold.AwaitMoveDecision(time.Second) {
		t.Fatalf("turns allowed=%v err=%v", c.CanStartNewTurn(), err)
	}
}

func TestCanceledMovePrepare(t *testing.T) {
	t.Parallel()
	h := newFakeInterruptibleHandle()
	c := NewHeadlessMoveController(h, agent.Capabilities{SupportsInterrupt: true})
	c.ObserveEvent(agent.ToolUseEvent{ToolUseID: "busy", ToolName: "Edit"})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err := c.Prepare(ctx, time.Second)
	if !errors.Is(err, context.DeadlineExceeded) || h.interrupted.Load() || !c.CanStartNewTurn() {
		t.Fatalf("interrupted=%v turns allowed=%v err=%v", h.interrupted.Load(), c.CanStartNewTurn(), err)
	}
}

func TestCanceledMovePrepareDuringTurnStart(t *testing.T) {
	t.Parallel()
	h := newFakeInterruptibleHandle()
	c := NewHeadlessMoveController(h, agent.Capabilities{SupportsInterrupt: true})
	if err := c.beginTurn(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer c.finishTurnStart(h)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := c.Prepare(ctx, time.Second)
	var refusal *MoveStopRefusalError
	if !errors.Is(err, context.Canceled) || errors.As(err, &refusal) || h.interrupted.Load() || !c.CanStartNewTurn() {
		t.Fatalf("interrupted=%v turns allowed=%v err=%v", h.interrupted.Load(), c.CanStartNewTurn(), err)
	}
}

func TestUncertainMoveWakesTurn(t *testing.T) {
	t.Parallel()
	h := newFakeInterruptibleHandle()
	c := NewHeadlessMoveController(h, agent.Capabilities{})
	if _, err := c.Prepare(t.Context(), time.Second); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	waiter := make(chan error, 1)
	go func() { waiter <- c.beginTurn(ctx) }()
	h.stopFn = func(context.Context) error {
		// A late abort must not reopen the gate after Stop begins.
		c.Abort()
		if err := <-waiter; !errors.Is(err, context.Canceled) {
			t.Errorf("waiting turn returned %v", err)
		}
		return context.DeadlineExceeded
	}
	if _, err := c.Commit(ctx, time.Second); !errors.Is(err, context.DeadlineExceeded) || c.CanStartNewTurn() {
		t.Fatalf("turns allowed=%v err=%v", c.CanStartNewTurn(), err)
	}
}

func TestHeadlessMoveDeadline(t *testing.T) {
	for _, limit := range []time.Duration{time.Second, 6 * time.Minute} {
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		t.Cleanup(cancel)
		h := newFakeInterruptibleHandle()
		check := func(phase context.Context) error {
			got, _ := phase.Deadline()
			want, _ := ctx.Deadline()
			if got.After(want) || got.Before(want.Add(-limit/2)) {
				t.Errorf("phase deadline outside move budget for %s", limit)
			}
			return nil
		}
		h.interruptFn, h.stopFn = check, check
		c := NewHeadlessMoveController(h, agent.Capabilities{SupportsInterrupt: true})
		if _, err := c.StopForMove(ctx, HeadlessMoveStopOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestExpiredMoveAfterCheckpoint(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := newFakeInterruptibleHandle()
	c := NewHeadlessMoveController(h, agent.Capabilities{})
	_, err := c.StopForMove(ctx, HeadlessMoveStopOptions{CheckpointFn: func(context.Context) error { cancel(); return nil }})
	var refusal *MoveStopRefusalError
	if !errors.As(err, &refusal) || h.stopped.Load() || !c.CanStartNewTurn() {
		t.Fatalf("stop=%v err=%v", h.stopped.Load(), err)
	}
}

func TestMoveRefusesExpiredPrepare(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	h := newFakeInterruptibleHandle()
	h.interruptFn = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	c := NewHeadlessMoveController(h, agent.Capabilities{SupportsInterrupt: true})
	_, err := c.StopForMove(ctx, HeadlessMoveStopOptions{})
	var refusal *MoveStopRefusalError
	if !errors.As(err, &refusal) || !errors.Is(err, context.DeadlineExceeded) || h.stopped.Load() || !c.CanStartNewTurn() {
		t.Fatalf("not a reversible refusal: %v", err)
	}
}

func TestMoveRejectsLateTool(t *testing.T) {
	for _, name := range []string{"running", "finished"} {
		t.Run(name, func(t *testing.T) {
			h := newFakeInterruptibleHandle()
			c := NewHeadlessMoveController(h, agent.Capabilities{})
			_, err := c.StopForMove(t.Context(), HeadlessMoveStopOptions{CheckpointFn: func(context.Context) error {
				c.ObserveEvent(agent.ToolUseEvent{ToolUseID: "late"})
				if name == "finished" {
					c.ObserveEvent(agent.ToolResultEvent{ToolUseID: "late"})
				}
				return nil
			}})
			var refusal *MoveStopRefusalError
			if !errors.As(err, &refusal) || refusal.Code != MoveRefusalSafePointTimeout || h.stopped.Load() || !c.CanStartNewTurn() {
				t.Fatalf("late tool: stopped=%t err=%v", h.stopped.Load(), err)
			}
		})
	}
}

func TestMoveLostHeadlessController(t *testing.T) {
	c := NewHeadlessMoveController(newFakeInterruptibleHandle(), agent.Capabilities{})
	if _, err := c.Prepare(t.Context(), time.Second); err != nil {
		t.Fatal(err)
	}
	c.RetainMoveFolder()
	c.Abort()
	if !c.CanStartNewTurn() || !c.moveHold.AwaitMoveDecision(time.Second) {
		t.Fatal("lost controller must release turns and retain work")
	}
}

func TestMoveSingleFolderHold(t *testing.T) {
	sess := &ptyhost.Session{}
	c := NewHeadlessMoveController(newInteractivePTYHandle(sess), agent.Capabilities{})
	if !sess.PrepareMoveHold() {
		t.Fatal("prepare failed")
	}
	sess.ResolveMoveHold(true)
	if !c.moveHold.AwaitMoveDecision(time.Second) {
		t.Fatal("runner did not share the terminal hold")
	}
	if sess.PrepareMoveHold() {
		t.Fatal("terminal prepared during teardown")
	}
}
