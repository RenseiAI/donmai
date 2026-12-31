// Package movebudget divides the remaining time of a cooperative session move.
package movebudget

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// DefaultTimeout bounds a move when the caller supplies no limit.
const DefaultTimeout = 180 * time.Second

type signalKey struct{}

// SignalPhase reserves a quarter of the remaining time for exit proof and
// transcript capture. Only move stops opt into proportional signal grace.
func SignalPhase(ctx context.Context) (context.Context, context.CancelFunc) {
	return Phase(context.WithValue(ctx, signalKey{}, true), 4)
}

// IsSignalPhase reports whether Stop should use the move signal budget.
func IsSignalPhase(ctx context.Context) bool {
	return ctx.Value(signalKey{}) == true
}

// Remaining defaults only for direct callers without a move deadline.
func Remaining(ctx context.Context) time.Duration {
	if ctx.Err() != nil {
		return 0
	}
	if deadline, ok := ctx.Deadline(); ok {
		return max(0, time.Until(deadline))
	}
	return DefaultTimeout
}

// Phase reserves 1/divisor of the remaining time for subsequent work.
func Phase(ctx context.Context, divisor int) (context.Context, context.CancelFunc) {
	left := Remaining(ctx)
	return context.WithTimeout(ctx, left-left/time.Duration(divisor))
}

// TranscriptError makes a timed-out read visible even when the adapter
// returns incomplete data without an error.
func TranscriptError(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("move timeout during transcript read: %w", context.DeadlineExceeded)
	}
	return err
}
