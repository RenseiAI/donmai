package runner

import (
	"context"
	"time"
)

// withLimit is context.WithTimeout for the session's time limit and the limits
// of the final push. A test that puts a limitClock into ctx decides itself when
// a limit has passed, instead of waiting for it.
func withLimit(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if clock, ok := ctx.Value(limitClockKey{}).(limitClock); ok {
		return clock.withTimeout(ctx, limit)
	}
	return context.WithTimeout(ctx, limit)
}

type limitClockKey struct{}

type limitClock interface {
	withTimeout(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc)
}
