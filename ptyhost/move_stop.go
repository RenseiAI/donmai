package ptyhost

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/agent"
)

// CanRefuseCleanExit reports whether a failed exit write is reversible.
// The PTY closes before Wait finishes and Done closes. Keep the checkpoint
// if the terminal is already gone or the stop bound expires during the wait.
func CanRefuseCleanExit(ctx context.Context, done <-chan struct{}, err error) bool {
	if terminalClosed(err) {
		return false
	}
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-done:
		return false
	case <-timer.C:
		select {
		case <-done:
			return false
		default:
			return ctx.Err() == nil
		}
	}
}

// terminalClosed reports whether a write failed because the program has left.
func terminalClosed(err error) bool {
	return errors.Is(err, errExited) || errors.Is(err, os.ErrClosed) || errors.Is(err, os.ErrProcessDone) ||
		errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EPIPE)
}

func (s *Session) notifyOutput() {
	s.lastOutputNano.Store(time.Now().UnixNano())
	s.outputNotifyMu.Lock()
	if s.outputNotifyCh != nil {
		close(s.outputNotifyCh)
		s.outputNotifyCh = make(chan struct{})
	}
	s.outputNotifyMu.Unlock()
}

// LastOutputAt returns the timestamp of the most recent PTY output bytes,
// or the session spawn timestamp if no output has been produced yet.
func (s *Session) LastOutputAt() time.Time {
	return time.Unix(0, s.lastOutputNano.Load())
}

// PrepareMoveHold reserves the folder independently of terminal liveness.
func (s *Session) PrepareMoveHold() bool {
	if !s.moveHold.PrepareMoveHold() {
		return false
	}
	s.moveExitWritten.Store(false)
	return true
}

// ResolveMoveHold records the outcome before releasing the move owner.
func (s *Session) ResolveMoveHold(keep bool) { s.moveHold.ResolveMoveHold(keep) }

// AwaitMoveDecision fences runner teardown against an outstanding move.
func (s *Session) AwaitMoveDecision(bound time.Duration) bool {
	return s.moveHold.AwaitMoveDecision(bound)
}

// MoveExitWritten reports whether any exit byte reached this terminal.
func (s *Session) MoveExitWritten() bool { return s.moveExitWritten.Load() }

// InputFrozen reports whether viewer input is currently frozen for a pending
// session move.
func (s *Session) InputFrozen() bool {
	return s.inputFrozen.Load()
}

// Wait without queuing a writer that could acquire the lock after refusal.
func (s *Session) lockMoveInput(ctx context.Context) error {
	for !s.writeMu.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.done:
			return errExited
		case <-time.After(time.Millisecond):
		}
	}
	if err := ctx.Err(); err != nil {
		s.writeMu.Unlock()
		return err
	}
	return nil
}

// FreezeInput freezes viewer input writes and emits a pre-move marker to
// attached viewers stating that the session is about to move and unsent typed
// text will be lost.
func (s *Session) FreezeInput(ctx context.Context) error {
	_, err := s.AcquireInputFreeze(ctx)
	return err
}

// AcquireInputFreeze reports whether this caller changed the input state.
// Only that caller may undo the freeze on refusal.
func (s *Session) AcquireInputFreeze(ctx context.Context) (bool, error) {
	if s.closedFlag.Load() {
		return false, errExited
	}
	if err := s.lockMoveInput(ctx); err != nil {
		return false, err
	}
	prior := s.inputFrozen.Swap(true)
	s.writeMu.Unlock()
	if prior {
		return false, nil
	}
	if err := s.EmitMarker(agent.MarkerMoveStarting); err != nil && !errors.Is(err, errExited) {
		s.unfreezeInput()
		return false, err
	}
	return true, nil
}

// UnfreezeInput restores viewer input writes after a refused session move and
// emits a marker notifying attached viewers.
func (s *Session) UnfreezeInput() error {
	if s.unfreezeInput() {
		if err := s.EmitMarker(agent.MarkerMoveRefused); err != nil && !errors.Is(err, errExited) {
			return err
		}
	}
	return nil
}

func (s *Session) unfreezeInput() bool {
	wasFrozen := s.inputFrozen.Swap(false)
	return wasFrozen && !s.closedFlag.Load()
}

// AbortPreparedMove reopens input immediately. An adoption barrier owns
// delivery of the refusal after any mandatory snapshot. Keep the move
// reserved until the marker is published or the terminal has closed.
func (s *Session) AbortPreparedMove(done func()) {
	if s.unfreezeInput() {
		s.mu.Lock()
		if s.closedFlag.Load() {
			s.mu.Unlock()
			done()
			return
		}
		if s.barrierActive {
			s.afterRefusal = done
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		_ = s.EmitMarker(agent.MarkerMoveRefused)
	}
	done()
}

// Stopping closes when the first stop of the session starts. The program got
// TERM then and may be saving, so nothing else should interrupt it.
func (s *Session) Stopping() <-chan struct{} { return s.stopping }

// JoinMove puts the stop of the session on the clock of the move in ctx and
// tells the move about an earlier TERM or KILL. Call it once a stop has started
// or the session is over, because a refused move must not leave its clock here.
func (s *Session) JoinMove(ctx context.Context) { s.stopClock.Join(ctx) }

// RecordKill notes that the program had to kill a process of its own. A move
// reports it, also if it joins later.
func (s *Session) RecordKill() { s.stopClock.RecordKill() }

// ErrMoveSignal requests signal shutdown after the interrupt grace period.
var ErrMoveSignal = errors.New("terminal still running after move interrupts")

// InterruptForMove asks a terminal program to exit without submitting input.
func (s *Session) InterruptForMove(ctx context.Context) error {
	return RequestMoveExit(ctx, s, s.Done(), nil)
}

// RequestMoveExit never types a command. Only a harness that knows EOF
// cannot submit buffered input may opt into a single Ctrl-D.
func RequestMoveExit(ctx context.Context, ctrl agent.InteractiveMoveController, done <-chan struct{}, configured []byte) error {
	if len(configured) == 1 && configured[0] == 4 {
		_, err := ctrl.WriteCleanExit(ctx, []byte{4})
		return err
	}
	for range 4 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return nil
		default:
		}
		if _, err := ctrl.WriteCleanExit(ctx, []byte{3}); terminalClosed(err) {
			// The program is leaving. The caller waits for Done.
			return nil
		} else if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return nil
		case <-time.After(300 * time.Millisecond):
		}
	}
	return ErrMoveSignal
}

// WriteCleanExit writes clean-exit bytes directly to the PTY master even while
// viewer input is frozen during a cooperative session-move stop.
func (s *Session) WriteCleanExit(ctx context.Context, p []byte) (int, error) {
	if s.closedFlag.Load() {
		return 0, errExited
	}
	if err := s.lockMoveInput(ctx); err != nil {
		return 0, err
	}
	defer s.writeMu.Unlock()
	// Join cancellation before clearing the deadline for the next writer.
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = s.ptmx.SetWriteDeadline(time.Now())
		close(interrupted)
	})
	n, err := s.writeInputLocked(p)
	if n > 0 {
		s.moveExitWritten.Store(true)
	}
	if !stop() {
		<-interrupted
		_ = s.ptmx.SetWriteDeadline(time.Time{})
		return n, ctx.Err()
	}
	return n, err
}

// WaitQuiet waits until no PTY output bytes have been observed for at least
// quietInterval (the default PTY safe point when no adapter turn-completed
// signal exists), or until the session exits or ctx expires.
func (s *Session) WaitQuiet(ctx context.Context, quietInterval time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if quietInterval <= 0 {
		return ctx.Err()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-s.done:
			return nil
		default:
		}

		s.outputNotifyMu.Lock()
		ch := s.outputNotifyCh
		s.outputNotifyMu.Unlock()

		elapsed := time.Since(s.LastOutputAt())
		if elapsed >= quietInterval {
			return nil
		}
		remaining := quietInterval - elapsed
		timer := time.NewTimer(remaining)
		select {
		case <-timer.C:
			if time.Since(s.LastOutputAt()) >= quietInterval {
				return nil
			}
		case <-ch:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-s.done:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return nil
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return ctx.Err()
		}
	}
}
