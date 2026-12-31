package runner

import (
	"context"
	"errors"
	"strings"
	"sync"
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

type fakePTYMoveHandle struct {
	sess            *ptyhost.Session
	events          chan agent.Event
	cleanExitCalled atomic.Bool
	cleanExitFn     func(ctx context.Context) error
	stopCalled      atomic.Bool
	turnWaiting     bool
	turnCh          chan struct{}
	hasTurnSignal   bool
	transcriptRes   agent.TranscriptReadResult
	transcriptErr   error
	transcriptRead  atomic.Bool
	mu              sync.Mutex
}

func (f *fakePTYMoveHandle) SessionID() string                            { return "fake-pty" }
func (f *fakePTYMoveHandle) Events() <-chan agent.Event                   { return f.events }
func (f *fakePTYMoveHandle) Inject(context.Context, string) error         { return nil }
func (f *fakePTYMoveHandle) InteractiveSession() agent.InteractiveSession { return f.sess }

func (f *fakePTYMoveHandle) Stop(ctx context.Context) error {
	f.stopCalled.Store(true)
	return f.sess.Stop(ctx)
}

func (f *fakePTYMoveHandle) CleanExit(ctx context.Context) error {
	f.cleanExitCalled.Store(true)
	if f.cleanExitFn != nil {
		return f.cleanExitFn(ctx)
	}
	_, err := f.sess.WriteCleanExit(ctx, []byte{0x04})
	return err
}

func (f *fakePTYMoveHandle) ReadTranscript(context.Context) (agent.TranscriptReadResult, error) {
	f.transcriptRead.Store(true)
	return f.transcriptRes, f.transcriptErr
}

type fakePTYTurnSignalHandle struct {
	*fakePTYMoveHandle
}

func (f *fakePTYTurnSignalHandle) TurnCompleted() (bool, <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.turnWaiting, f.turnCh
}

func TestStopPTYForMove_SafePointRefusalLeavesPredecessorAliveAndUnfrozen(t *testing.T) {
	t.Parallel()

	sess, err := ptyhost.Spawn(ptyhost.Spec{
		Command: []string{"/bin/sh", "-c", "while true; do printf 'busy\\n'; sleep 0.01; done"},
	})
	if err != nil {
		t.Fatalf("ptyhost.Spawn: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = sess.Stop(ctx)
	})

	h := &fakePTYMoveHandle{
		sess:   sess,
		events: make(chan agent.Event),
	}

	_, err = StopPTYForMove(context.Background(), h, agent.Capabilities{}, PTYMoveStopOptions{
		QuietInterval: 100 * time.Millisecond,
		StopBound:     120 * time.Millisecond,
	})
	var refusal *MoveStopRefusalError
	if !errors.As(err, &refusal) || refusal.Code != MoveRefusalSafePointTimeout {
		t.Fatalf("StopPTYForMove err = %v, want *MoveStopRefusalError{Code: %q}", err, MoveRefusalSafePointTimeout)
	}
	if sess.InputFrozen() {
		t.Error("PTY input must remain unfrozen on safe-point refusal")
	}
	if h.cleanExitCalled.Load() || h.stopCalled.Load() {
		t.Error("predecessor must not be exited or signalled on safe-point refusal")
	}
	select {
	case <-sess.Done():
		t.Fatal("predecessor exited on safe-point refusal; must stay running")
	default:
	}
}

func TestStopPTYForMove_QuietSafePointCleanExitAndTranscriptCompleteness(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		supportsRead     bool
		hadTailEvents    bool
		transcriptRes    agent.TranscriptReadResult
		transcriptErr    error
		wantCompleteness agent.TranscriptCompleteness
	}{
		{
			name:         "complete via SupportsTranscriptRead",
			supportsRead: true,
			transcriptRes: agent.TranscriptReadResult{
				Events:       []agent.Event{agent.AssistantTextEvent{Text: "done"}},
				Completeness: agent.TranscriptCompletenessComplete,
			},
			wantCompleteness: agent.TranscriptCompletenessComplete,
		},
		{
			name:         "partial via SupportsTranscriptRead with gaps",
			supportsRead: true,
			transcriptRes: agent.TranscriptReadResult{
				Events:       []agent.Event{agent.AssistantTextEvent{Text: "part"}},
				Completeness: agent.TranscriptCompletenessPartial,
				Gaps:         []string{"missing trailing line"},
			},
			wantCompleteness: agent.TranscriptCompletenessPartial,
		},
		{
			name:             "none with live tail",
			supportsRead:     true,
			hadTailEvents:    true,
			transcriptRes:    agent.TranscriptReadResult{Completeness: agent.TranscriptCompletenessNone},
			wantCompleteness: agent.TranscriptCompletenessPartial,
		},
		{
			name:             "partial without SupportsTranscriptRead when tail existed",
			supportsRead:     false,
			hadTailEvents:    true,
			wantCompleteness: agent.TranscriptCompletenessPartial,
		},
		{
			name:             "none without SupportsTranscriptRead and no tail",
			supportsRead:     false,
			hadTailEvents:    false,
			wantCompleteness: agent.TranscriptCompletenessNone,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, err := ptyhost.Spawn(ptyhost.Spec{
				Command: []string{"/bin/sh", "-c", "cat"},
			})
			if err != nil {
				t.Fatalf("ptyhost.Spawn: %v", err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = sess.Stop(ctx)
			})

			h := &fakePTYMoveHandle{
				sess:          sess,
				events:        make(chan agent.Event),
				transcriptRes: tc.transcriptRes,
				transcriptErr: tc.transcriptErr,
			}

			var sawFrozenDuringCheckpoint bool
			res, err := StopPTYForMove(context.Background(), h, agent.Capabilities{
				SupportsTranscriptRead: tc.supportsRead,
			}, PTYMoveStopOptions{
				QuietInterval: 30 * time.Millisecond,
				StopBound:     2 * time.Second,
				HadTailEvents: tc.hadTailEvents,
				CheckpointFn: func(context.Context) error {
					sawFrozenDuringCheckpoint = sess.InputFrozen()
					return nil
				},
			})
			if err != nil {
				t.Fatalf("StopPTYForMove: %v", err)
			}
			if !sawFrozenDuringCheckpoint {
				t.Error("expected PTY input to be frozen before checkpoint push and clean exit")
			}
			if res.SafePointSource != "terminal_quiet" {
				t.Errorf("SafePointSource = %q, want terminal_quiet", res.SafePointSource)
			}
			if !res.CleanExitUsed || !h.cleanExitCalled.Load() {
				t.Error("expected harness clean exit path to be invoked")
			}
			if res.EscalatedToSignal || h.stopCalled.Load() {
				t.Error("should not escalate to signal when clean exit succeeds within bound")
			}
			if res.TranscriptCompleteness != tc.wantCompleteness {
				t.Errorf("TranscriptCompleteness = %q, want %q", res.TranscriptCompleteness, tc.wantCompleteness)
			}
			if tc.supportsRead && !h.transcriptRead.Load() {
				t.Error("expected ReadTranscript to be invoked when SupportsTranscriptRead=true")
			}
			if !tc.supportsRead && h.transcriptRead.Load() {
				t.Error("ReadTranscript must not be invoked when SupportsTranscriptRead=false")
			}
		})
	}
}

func TestStopPTYForMove_TurnCompletedSignalAndCheckpointRefusalUnfreezes(t *testing.T) {
	t.Parallel()

	t.Run("turn-completed signal triggers safe point ahead of quiet interval", func(t *testing.T) {
		t.Parallel()
		sess, err := ptyhost.Spawn(ptyhost.Spec{
			Command: []string{"/bin/sh", "-c", "cat"},
		})
		if err != nil {
			t.Fatalf("ptyhost.Spawn: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = sess.Stop(ctx)
		})

		turnCh := make(chan struct{})
		base := &fakePTYMoveHandle{
			sess:          sess,
			events:        make(chan agent.Event),
			hasTurnSignal: true,
			turnCh:        turnCh,
		}
		h := &fakePTYTurnSignalHandle{fakePTYMoveHandle: base}

		go func() {
			time.Sleep(25 * time.Millisecond)
			close(turnCh)
		}()

		res, err := StopPTYForMove(context.Background(), h, agent.Capabilities{}, PTYMoveStopOptions{
			QuietInterval: 10 * time.Second, // would time out if quiet heuristic were used
			StopBound:     2 * time.Second,
		})
		if err != nil {
			t.Fatalf("StopPTYForMove: %v", err)
		}
		if res.SafePointSource != "turn_completed" {
			t.Errorf("SafePointSource = %q, want turn_completed", res.SafePointSource)
		}
	})

	t.Run("checkpoint failure unfreezes input and leaves PTY alive", func(t *testing.T) {
		t.Parallel()
		sess, err := ptyhost.Spawn(ptyhost.Spec{
			Command: []string{"/bin/sh", "-c", "cat"},
		})
		if err != nil {
			t.Fatalf("ptyhost.Spawn: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = sess.Stop(ctx)
		})

		h := &fakePTYMoveHandle{
			sess:   sess,
			events: make(chan agent.Event),
		}

		_, err = StopPTYForMove(context.Background(), h, agent.Capabilities{}, PTYMoveStopOptions{
			QuietInterval: 20 * time.Millisecond,
			StopBound:     1 * time.Second,
			CheckpointFn: func(context.Context) error {
				return errors.New("pre-receive hook rejected")
			},
		})
		var refusal *MoveStopRefusalError
		if !errors.As(err, &refusal) || refusal.Code != MoveRefusalCheckpointPushFailed {
			t.Fatalf("err = %v, want *MoveStopRefusalError{Code: %q}", err, MoveRefusalCheckpointPushFailed)
		}
		if sess.InputFrozen() {
			t.Fatal("PTY input must be unfrozen after checkpoint push refusal")
		}
		if _, writeErr := sess.WriteInput([]byte("still alive\n")); writeErr != nil {
			t.Fatalf("WriteInput after refusal unfreeze failed: %v", writeErr)
		}
		if h.cleanExitCalled.Load() || h.stopCalled.Load() {
			t.Error("predecessor must not be stopped after checkpoint refusal")
		}
	})

	t.Run("escalates to signal only when clean exit exceeds stop bound", func(t *testing.T) {
		t.Parallel()
		sess, err := ptyhost.Spawn(ptyhost.Spec{
			// Ignores stdin EOF so clean exit cannot finish it; requires signal escalation.
			Command: []string{"/bin/sh", "-c", "sleep 30"},
		})
		if err != nil {
			t.Fatalf("ptyhost.Spawn: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = sess.Stop(ctx)
		})

		h := &fakePTYMoveHandle{
			sess:   sess,
			events: make(chan agent.Event),
		}

		res, err := StopPTYForMove(context.Background(), h, agent.Capabilities{}, PTYMoveStopOptions{
			QuietInterval: 20 * time.Millisecond,
			StopBound:     80 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("StopPTYForMove: %v", err)
		}
		if !res.CleanExitUsed || !res.EscalatedToSignal || !h.stopCalled.Load() {
			t.Fatalf("expected clean exit + signal escalation on timeout, got %+v (stopCalled=%v)", res, h.stopCalled.Load())
		}
	})
}

func TestFailedMoveHeadless(t *testing.T) {
	h := newFakeInterruptibleHandle()
	h.stopFn = func(context.Context) error { return context.DeadlineExceeded }
	c := NewHeadlessMoveController(h, agent.Capabilities{})
	_, err := c.StopForMove(t.Context(), HeadlessMoveStopOptions{})
	if !errors.Is(err, context.DeadlineExceeded) || c.CanStartNewTurn() {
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

type stalledPTYMoveHandle struct {
	*fakePTYMoveHandle
	stopErr error
}

func (h *stalledPTYMoveHandle) Stop(context.Context) error {
	h.stopCalled.Store(true)
	return h.stopErr
}

func TestMovePTYUncertainSignal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		stopErr error
	}{
		{"error", errors.New("signal failed")},
		{"missing exit", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, err := ptyhost.Spawn(ptyhost.Spec{Command: []string{"/bin/cat"}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = sess.Stop(ctx)
			})
			h := &stalledPTYMoveHandle{&fakePTYMoveHandle{sess: sess, cleanExitFn: func(context.Context) error { return nil }}, tc.stopErr}
			result := make(chan error, 1)
			go func() {
				_, err := StopPTYForMove(t.Context(), h, agent.Capabilities{}, PTYMoveStopOptions{QuietInterval: 10 * time.Millisecond, StopBound: 200 * time.Millisecond})
				result <- err
			}()
			select {
			case err := <-result:
				var refusal *MoveStopRefusalError
				want := tc.stopErr
				if want == nil {
					want = context.DeadlineExceeded
				}
				if !errors.Is(err, want) || errors.As(err, &refusal) || !h.stopCalled.Load() || sess.InputFrozen() {
					t.Fatalf("signalled=%v frozen=%v err=%v", h.stopCalled.Load(), sess.InputFrozen(), err)
				}
			case <-time.After(7 * time.Second):
				t.Fatal("still waiting for exit after signal grace")
			}
		})
	}
}

func TestFailedMovePTY(t *testing.T) {
	sess, err := ptyhost.Spawn(ptyhost.Spec{Command: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Stop(context.Background()) }()
	failure := errors.New("clean exit failed")
	h := &fakePTYMoveHandle{sess: sess, cleanExitFn: func(context.Context) error { return failure }}
	_, err = StopPTYForMove(t.Context(), h, agent.Capabilities{}, PTYMoveStopOptions{QuietInterval: 20 * time.Millisecond, StopBound: 300 * time.Millisecond})
	if !errors.Is(err, failure) || h.stopCalled.Load() || sess.InputFrozen() {
		t.Fatalf("signalled=%v frozen=%v err=%v", h.stopCalled.Load(), sess.InputFrozen(), err)
	}
	if _, err := sess.WriteInput([]byte("alive\n")); err != nil {
		t.Fatal(err)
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

type moveTimeoutReader struct{ *fakePTYMoveHandle }

func (h moveTimeoutReader) ReadTranscript(ctx context.Context) (agent.TranscriptReadResult, error) {
	<-ctx.Done()
	return agent.TranscriptReadResult{}, ctx.Err()
}

func TestPTYMoveDeadline(t *testing.T) {
	sess, err := ptyhost.Spawn(ptyhost.Spec{Command: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Stop(context.Background()) }()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	h := moveTimeoutReader{&fakePTYMoveHandle{sess: sess, cleanExitFn: func(exit context.Context) error {
		d, _ := exit.Deadline()
		end, _ := ctx.Deadline()
		if !d.Before(end) {
			t.Error("no signal budget after clean exit")
		}
		return sess.Stop(exit)
	}}}
	res, err := StopPTYForMove(ctx, h, agent.Capabilities{SupportsTranscriptRead: true}, PTYMoveStopOptions{QuietInterval: 10 * time.Millisecond, HadTailEvents: true})
	if err != nil || ctx.Err() != nil || res.TranscriptCompleteness != agent.TranscriptCompletenessPartial || len(res.TranscriptGaps) == 0 || !strings.Contains(res.TranscriptGaps[0], "timeout") {
		t.Fatalf("read outlived move or gap missing: %+v err=%v", res, err)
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

type failedMoveFreeze struct{ *ptyhost.Session }

func (s failedMoveFreeze) FreezeInput(ctx context.Context) error {
	if err := s.Session.FreezeInput(ctx); err != nil {
		return err
	}
	return errors.New("marker failed")
}

type freezeHandle struct{ *fakePTYMoveHandle }

func (h freezeHandle) InteractiveSession() agent.InteractiveSession { return failedMoveFreeze{h.sess} }

func TestMoveFreezeOwnership(t *testing.T) {
	for _, prior := range []bool{true, false} {
		sess, err := ptyhost.Spawn(ptyhost.Spec{Command: []string{"cat"}})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sess.Stop(t.Context()) }()
		quiet := time.Millisecond
		if prior {
			if err := sess.FreezeInput(t.Context()); err != nil {
				t.Fatal(err)
			}
			quiet = time.Hour
		}
		_, err = StopPTYForMove(t.Context(), freezeHandle{&fakePTYMoveHandle{sess: sess}}, agent.Capabilities{}, PTYMoveStopOptions{QuietInterval: quiet, StopBound: 300 * time.Millisecond})
		if err == nil || sess.InputFrozen() != prior {
			t.Errorf("prior freeze=%v, now frozen=%v", prior, sess.InputFrozen())
		}
	}
}
