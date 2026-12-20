package ptyhost

import (
	"context"
	"errors"
	"time"

	"github.com/RenseiAI/donmai/agent"
)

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

// InputFrozen reports whether viewer input is currently frozen for a pending
// session move.
func (s *Session) InputFrozen() bool {
	return s.inputFrozen.Load()
}

// FreezeInput freezes viewer input writes and emits a pre-move marker to
// attached viewers stating that the session is about to move and unsent typed
// text will be lost.
func (s *Session) FreezeInput() error {
	if s.closedFlag.Load() {
		return errExited
	}
	s.writeMu.Lock()
	s.inputFrozen.Store(true)
	s.writeMu.Unlock()
	if err := s.EmitMarker(agent.MarkerMoveStarting); err != nil && !errors.Is(err, errExited) {
		return err
	}
	return nil
}

// UnfreezeInput restores viewer input writes after a refused session move and
// emits a marker notifying attached viewers.
func (s *Session) UnfreezeInput() error {
	s.writeMu.Lock()
	wasFrozen := s.inputFrozen.Swap(false)
	s.writeMu.Unlock()
	if wasFrozen && !s.closedFlag.Load() {
		if err := s.EmitMarker(agent.MarkerMoveRefused); err != nil && !errors.Is(err, errExited) {
			return err
		}
	}
	return nil
}

// WriteCleanExit writes clean-exit bytes directly to the PTY master even while
// viewer input is frozen during a cooperative session-move stop.
func (s *Session) WriteCleanExit(p []byte) (int, error) {
	if s.closedFlag.Load() {
		return 0, errExited
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.writeInputLocked(p)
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
