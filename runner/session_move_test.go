package runner

import (
	"context"
	"errors"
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

	t.Run("records interrupted active tool call in lostWork when stop bound expires", func(t *testing.T) {
		t.Parallel()
		h := newFakeInterruptibleHandle()
		ctrl := NewHeadlessMoveController(h, agent.Capabilities{SupportsInterrupt: false})

		// Active tool call never completes before the 50ms stop bound.
		ctrl.ObserveEvent(agent.ToolUseEvent{ToolUseID: "tool-slow", ToolName: "Bash"})

		res, err := ctrl.StopForMove(context.Background(), HeadlessMoveStopOptions{
			StopBound: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("StopForMove: %v", err)
		}
		if h.interrupted.Load() {
			t.Error("Interrupt should not be called when SupportsInterrupt=false")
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

	t.Run("checkpoint push failure refuses without stopping predecessor", func(t *testing.T) {
		t.Parallel()
		h := newFakeInterruptibleHandle()
		ctrl := NewHeadlessMoveController(h, agent.Capabilities{SupportsInterrupt: true})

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
	_, err := f.sess.WriteCleanExit([]byte{0x04})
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
