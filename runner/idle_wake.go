package runner

import (
	"context"
	"errors"
	"fmt"

	"github.com/RenseiAI/donmai/agent"
)

// A harness whose handle runs one turn (the protocol harnesses that end a
// handle with its turn) answers Handle.Inject on an idle session with
// agent.ErrNoTurnRunning: the message reached nothing. Such a message is
// never dropped. Delivering it starts a turn in an idle session, which is a
// wake: the session is resumed with the message as the resumed turn's
// prompt, through resumeWithDirective, the one stop-and-resume rail every
// wake passes through and the one that checks wake_inject. A message that
// still cannot be delivered is reported.

// idleWaker resumes an idle session with text as its next turn. It returns
// the handle to keep draining and whether a turn started.
type idleWaker func(ctx context.Context, text string) (agent.Handle, bool, error)

// errNotWoken reports a message an idle session could not take and could
// not be woken for. Nothing was delivered.
var errNotWoken = errors.New("runner: the session is idle and could not be woken; the message was not delivered")

// newIdleWaker returns the waker for the session whose live handle is
// *handle. A successful wake stores the resumed handle in *handle, so
// whatever closes over that variable (the session's teardown) targets the
// live one.
func (r *Runner) newIdleWaker(provider agent.Provider, handle *agent.Handle, spec agent.Spec, qw QueuedWork) idleWaker {
	return func(ctx context.Context, text string) (agent.Handle, bool, error) {
		next, resumed, err := r.resumeWithDirective(ctx, provider, *handle, spec, qw, text, nil)
		*handle = next
		return next, resumed, err
	}
}

// injectOrWake delivers one platform-originated message: into the session
// through injectDirective, and, when the handle reports no running turn,
// by waking the session with wake. It returns the handle to keep draining.
// The error wraps errNotWoken when the session could not be woken (no wake
// rail, or the resume did not start a turn).
func (r *Runner) injectOrWake(ctx context.Context, qw QueuedWork, handle agent.Handle, text string, wake idleWaker) (agent.Handle, error) {
	err := r.injectDirective(ctx, qw, handle, text, injectFromPlatform)
	if !errors.Is(err, agent.ErrNoTurnRunning) {
		return handle, err
	}
	if wake == nil {
		return handle, fmt.Errorf("%w: %w", errNotWoken, err)
	}
	next, resumed, werr := wake(ctx, text)
	if werr != nil {
		return next, fmt.Errorf("%w: %w", errNotWoken, werr)
	}
	if !resumed {
		return next, fmt.Errorf("%w: %w", errNotWoken, err)
	}
	return next, nil
}
