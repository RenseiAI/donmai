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
// the turn has started waits for it.
//
// Inject returns nil only when the program answered the steering prompt
// without an error before it answered the turn. Every other outcome is an
// error, so a message is never dropped silently:
//
//   - no running turn took the message (the session is idle or ended, or
//     the turn's own answer arrived first): an error wrapping
//     agent.ErrNoTurnRunning and agent.ErrUnsupported. A handle runs one
//     turn; waking an idle session is Provider.Resume, which the caller
//     does only where the session's policy allows a wake. When the turn
//     ended first, session/cancel is sent as well, so a program that read
//     the message after its turn ended does not run it as a turn of its
//     own;
//   - the program refused it, ctx ended, or the program exited: an error
//     naming that.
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
		case errors.Is(err, acp.ErrTurnEnded):
			_ = h.proc.Cancel(sid)
			h.logger.Info("antigravity: message not taken: the turn ended first", "bytes", len(text))
			return noTurnRunning("the turn ended before the program took the message")
		default:
			h.logger.Info("antigravity: message not taken", "bytes", len(text), "reason", safeReason(err))
			return fmt.Errorf("antigravity: Inject: the program did not take the message: %w", safeError(err))
		}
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
