package runner

import (
	"context"
	"errors"
	"fmt"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/clijsonl"
)

// A harness whose handle runs one turn (the protocol harnesses that end a
// handle with its turn) answers Handle.Inject in one of three ways: nil
// (delivered); agent.ErrNoTurnRunning (never sent: nothing was delivered);
// agent.ErrDeliveryUnknown (sent, not confirmed: the agent may have run
// it). Only a message that was never sent is delivered another way: by a
// wake, which resumes the session with the message as the resumed turn's
// prompt through resumeWithDirective, the one stop-and-resume rail every
// wake passes through and the one that checks wake_inject. A message whose
// delivery is unknown is final: no wake, no retry. Either outcome, when not
// followed by a delivered turn, is reported to the sender as a notice.

// idleWaker resumes an idle session with text as its next turn. It returns
// the handle to keep draining; an error wraps errNotWoken when no turn
// started.
type idleWaker func(ctx context.Context, text string) (agent.Handle, error)

// errNotWoken reports a message an idle session could not take and could
// not be woken for. Nothing was delivered.
var errNotWoken = errors.New("runner: the session is idle and could not be woken; the message was not delivered")

// Why an idle session was not woken, as reported in the notice.
const (
	wakeNoPath           = "no_wake_path"
	wakeNoSessionID      = "no_session_id"
	wakeResumeNotStarted = "resume_not_supported"
	wakeResumeFailed     = "resume_failed"
	sessionNotReady      = "session_not_ready"
	injectInFlight       = "inject_in_flight"
	deliveryUnconfirmed  = "sent_not_confirmed"
)

// notWokenError is errNotWoken with its reason.
type notWokenError struct {
	reason string
	err    error
}

func (e *notWokenError) Error() string {
	if e.err == nil {
		return fmt.Sprintf("%s (%s)", errNotWoken, e.reason)
	}
	return fmt.Sprintf("%s (%s): %v", errNotWoken, e.reason, e.err)
}

func (e *notWokenError) Unwrap() []error {
	if e.err == nil {
		return []error{errNotWoken}
	}
	return []error{errNotWoken, e.err}
}

// newIdleWaker returns the waker for the session whose live handle is
// *handle. A successful wake stores the resumed handle in *handle, so
// whatever closes over that variable (the session's teardown) targets the
// live one.
func (r *Runner) newIdleWaker(provider agent.Provider, handle *agent.Handle, spec agent.Spec, qw QueuedWork) idleWaker {
	return func(ctx context.Context, text string) (agent.Handle, error) {
		if (*handle).SessionID() == "" {
			return *handle, &notWokenError{reason: wakeNoSessionID}
		}
		if !provider.Capabilities().SupportsSessionResume {
			return *handle, &notWokenError{reason: wakeResumeNotStarted}
		}
		next, resumed, err := r.resumeWithDirective(ctx, provider, *handle, spec, qw, text, nil)
		*handle = next
		switch {
		case err != nil:
			return next, &notWokenError{reason: wakeResumeFailed, err: err}
		case !resumed:
			return next, &notWokenError{reason: wakeResumeNotStarted}
		default:
			return next, nil
		}
	}
}

// injectOrWake delivers one platform-originated message: into the session, and,
// only when the handle reports that it never sent it (agent.ErrNoTurnRunning, or
// agent.ErrUnsupported from a handle that takes none now), by waking the session
// with wake. It returns the handle to keep draining. Whatever keeps the message
// from being delivered is an error, because the sender holds an acknowledgement:
// one that wraps errNotWoken when nothing was delivered, or, untouched,
// agent.ErrDeliveryUnknown when the message reached the agent unconfirmed.
func (r *Runner) injectOrWake(ctx context.Context, qw QueuedWork, handle agent.Handle, text string, wake idleWaker) (agent.Handle, error) {
	err := r.sendDirective(ctx, qw, handle, text, injectFromPlatform)
	switch {
	case err == nil, errors.Is(err, agent.ErrDeliveryUnknown):
		return handle, err
	case errors.Is(err, clijsonl.ErrSessionNotReady):
		return handle, &notWokenError{reason: sessionNotReady, err: err}
	case errors.Is(err, clijsonl.ErrInjectInFlight):
		return handle, &notWokenError{reason: injectInFlight, err: err}
	case !errors.Is(err, agent.ErrNoTurnRunning) && !errors.Is(err, agent.ErrUnsupported):
		return handle, err
	case wake == nil:
		return handle, &notWokenError{reason: wakeNoPath, err: err}
	default:
		return wake(ctx, text)
	}
}

// undeliveredNotice is the sender's notice for an injectOrWake error that
// leaves a message undelivered or unconfirmed, or false for any other. A
// wake refused by a typed capability denial (deliveryDenial) also names
// the denial and its channel.
func undeliveredNotice(err error, deliveryID string) (agent.NoticeEvent, bool) {
	var nw *notWokenError
	switch {
	case errors.Is(err, agent.ErrDeliveryUnknown):
		return agent.MessageDeliveryNotice(agent.MessageDeliveryUnknown, deliveryUnconfirmed, deliveryID), true
	case errors.As(err, &nw):
		if denial, channel, ok := deliveryDenial(nw.err); ok {
			return agent.MessageDeliveryDeniedNotice(nw.reason, deliveryID, denial, channel), true
		}
		return agent.MessageDeliveryNotice(agent.MessageNotDelivered, nw.reason, deliveryID), true
	default:
		return agent.NoticeEvent{}, false
	}
}
