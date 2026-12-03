package antigravity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// steerPoll is how often Inject asks again while the turn is marked
// started but the protocol client has not yet registered its prompt.
const steerPoll = 5 * time.Millisecond

// Inject steers the running turn: the message goes to the program as a
// second session/prompt while the turn runs, which the program documents as
// steering that turn rather than starting a new one. A message sent before
// the turn has started waits for it. Inject has three outcomes:
//
//   - nil: the program answered the steering prompt without an error before
//     the turn's own answer was read. It took the message into the turn.
//   - an error wrapping agent.ErrNoTurnRunning (and agent.ErrUnsupported):
//     the message was never sent, because no turn could take it (the
//     session is idle, stopping or ended, or the turn's answer had already
//     been read) or the write failed. Nothing was delivered. A handle runs
//     one turn; waking an idle session is Provider.Resume, which the caller
//     does only where the session's policy allows a wake.
//   - an error wrapping agent.ErrDeliveryUnknown: the message was sent and
//     the program did not confirm it before the turn's answer was read, or
//     ctx or the program ended while Inject waited. The program may have
//     run it, inside the turn or as a turn of its own; the outcome is final
//     and the message must not be delivered again automatically. When the
//     turn ended first, the session sends session/cancel before it shuts
//     the program down, which stops a turn the program started for the
//     message only if the program reads it in time.
//
// A program that refuses the steering prompt with an error is reported with
// that error; the message was not taken. ctx ending before the message was
// sent is reported with ctx's error.
func (h *Handle) Inject(ctx context.Context, text string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("antigravity: Inject: the message is empty")
	}
	select {
	case <-h.turnStarted:
	case <-h.done:
		return noTurnRunning("the session has ended")
	case <-ctx.Done():
		return fmt.Errorf("antigravity: Inject: %w", ctx.Err())
	}
	sid := h.SessionID()
	req := acp.PromptRequest{SessionID: sid, Prompt: []acp.ContentBlock{acp.TextBlock(text)}}
	for {
		if why, over := h.turnOver(); over {
			return noTurnRunning(why)
		}
		err := h.proc.Steer(ctx, req)
		switch {
		case err == nil:
			h.logger.Info("antigravity: message steered into the running turn", "bytes", len(text))
			return nil
		case errors.Is(err, acp.ErrNoTurn):
			// run marks the turn started just before the protocol client
			// registers its prompt; ask again until one of the two says
			// otherwise.
			select {
			case <-time.After(steerPoll):
			case <-h.done:
				return noTurnRunning("the session has ended")
			case <-ctx.Done():
				return fmt.Errorf("antigravity: Inject: %w", ctx.Err())
			}
		case errors.Is(err, acp.ErrTurnAnswered):
			return noTurnRunning("the turn had already been answered")
		case errors.Is(err, acp.ErrUnanswered):
			h.logger.Info("antigravity: message sent, delivery unknown", "bytes", len(text), "reason", safeReason(err))
			return fmt.Errorf("antigravity: Inject: the message was sent and not confirmed in the turn: %w: %w",
				agent.ErrDeliveryUnknown, safeError(err))
		case errors.Is(err, acp.ErrNotSent) && ctx.Err() != nil:
			return fmt.Errorf("antigravity: Inject: %w", ctx.Err())
		case errors.Is(err, acp.ErrNotSent):
			return noTurnRunning("the message could not be sent: " + safeReason(err))
		default:
			h.logger.Info("antigravity: message not taken", "bytes", len(text), "reason", safeReason(err))
			return fmt.Errorf("antigravity: Inject: the program did not take the message: %w", safeError(err))
		}
	}
}

// cancelUnansweredSteers sends session/cancel when a steering prompt was
// sent and its turn ended before the program answered it, so a turn the
// program may have started for that message stops if the program reads the
// cancel before the session shuts it down. run calls it once the turn has
// ended.
func (h *Handle) cancelUnansweredSteers(sid string) {
	if n := h.proc.TakeUnansweredSteers(sid); n > 0 {
		_ = h.proc.Cancel(sid)
		h.logger.Info("antigravity: cancel sent for unconfirmed messages", "count", n)
	}
}

// turnOver reports whether the session's one turn can no longer take a
// message, and why.
func (h *Handle) turnOver() (string, bool) {
	h.turnMu.Lock()
	defer h.turnMu.Unlock()
	switch {
	case h.stopRequested:
		return "the session is stopping", true
	case !h.prompting:
		return "the turn has ended", true
	default:
		return "", false
	}
}

func noTurnRunning(why string) error {
	return fmt.Errorf("antigravity: Inject: %s; nothing was delivered: %w: %w", why, agent.ErrNoTurnRunning, agent.ErrUnsupported)
}
