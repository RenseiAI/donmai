package acp

import (
	"context"
	"errors"
	"fmt"
)

// ErrNoTurn reports that the session has no turn in flight to steer. Nothing
// was sent.
var ErrNoTurn = errors.New("acp: the session has no turn in flight to steer")

// ErrTurnEnded reports that the steered turn's own answer arrived before the
// agent answered the steering prompt. The agent may have read the prompt
// after its turn ended, so the caller cannot count it as part of that turn.
var ErrTurnEnded = errors.New("acp: the turn ended before the agent answered the steering prompt")

// Steer sends a second session/prompt into the session's running turn and
// waits for the agent's answer to it. The protocol specification defines
// nothing for a prompt sent during a turn; Steer exists for an agent that
// documents that such a prompt steers the running turn.
//
// The steering prompt is written only after the turn's own session/prompt
// request, so the agent never reads it as the turn's opening prompt. Steer
// returns:
//
//   - nil when the agent answered the steering prompt without an error
//     before it answered the turn: the agent took it into the turn;
//   - an error wrapping ErrNoTurn, sending nothing, when no turn is in
//     flight (none started, already ended, or abandoned);
//   - an error wrapping ErrTurnEnded when the turn's own answer arrived
//     first. The order is the order the answers were read off the wire;
//   - an *RPCError when the agent refused it, ctx's error when ctx ended
//     first, and the connection's error when it closed.
//
// A steering prompt is never tracked as a turn: Prompt and Cancel behave as
// if it were not there.
func (c *Client) Steer(ctx context.Context, req PromptRequest) error {
	if _, err := c.agent(); err != nil {
		return err
	}
	if len(req.Prompt) == 0 {
		return errors.New("acp: a steering session/prompt needs at least one content block")
	}
	sid := req.SessionID
	c.mu.Lock()
	t := c.turns[sid]
	abandoned := t != nil && t.abandoned
	c.mu.Unlock()
	if t == nil || abandoned {
		return fmt.Errorf("acp: steer session %q: %w", sid, ErrNoTurn)
	}
	select {
	case <-t.sent:
	case <-t.done:
		return fmt.Errorf("acp: steer session %q: %w", sid, ErrNoTurn)
	case <-ctx.Done():
		return fmt.Errorf("acp: steer: %w", ctx.Err())
	case <-c.done:
		return c.closeErr
	}

	id := c.nextID.Add(1)
	ch := make(chan inbound, 1)
	c.mu.Lock()
	if c.turns[sid] != t || t.abandoned {
		c.mu.Unlock()
		return fmt.Errorf("acp: steer session %q: %w", sid, ErrNoTurn)
	}
	c.pending[id] = ch
	t.steers = append(t.steers, id)
	c.mu.Unlock()

	if err := c.write(outRequest{JSONRPC: "2.0", ID: id, Method: MethodSessionPrompt, Params: req}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	select {
	case m := <-ch:
		return steerAnswer(m)
	case <-ctx.Done():
		c.mu.Lock()
		_, stillPending := c.pending[id]
		delete(c.pending, id)
		if stillPending && c.Err() == nil {
			c.abandoned[id] = struct{}{}
			c.abandonOrder = append(c.abandonOrder, id)
		}
		c.mu.Unlock()
		if !stillPending {
			return steerAnswer(<-ch)
		}
		return fmt.Errorf("acp: steer: %w", ctx.Err())
	case <-c.done:
		select {
		case m := <-ch:
			return steerAnswer(m)
		default:
		}
		return c.closeErr
	}
}

func steerAnswer(m inbound) error {
	if m.turnEnded {
		return ErrTurnEnded
	}
	return decodeAnswer(MethodSessionPrompt, m, nil)
}

// turnSent records that t's session/prompt request (id) has been written,
// which lets steering prompts follow it.
func (c *Client) turnSent(sessionID string, t *turn, id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.turns[sessionID] == t {
		t.promptID = id
	}
	close(t.sent)
}

// settleTurnAnswerLocked settles the steering requests of the turn whose
// own answer (id) is being read. c.mu must be held.
func (c *Client) settleTurnAnswerLocked(id int64) {
	for _, t := range c.turns {
		if t.promptID == id && !t.abandoned {
			c.settleSteersLocked(t)
			return
		}
	}
}

// settleSteersLocked answers every steering request still open on t with
// ErrTurnEnded; an answer the agent sends for one later is counted as late.
// c.mu must be held.
func (c *Client) settleSteersLocked(t *turn) {
	if t == nil {
		return
	}
	for _, id := range t.steers {
		ch, ok := c.pending[id]
		if !ok {
			continue
		}
		delete(c.pending, id)
		if c.Err() == nil {
			c.abandoned[id] = struct{}{}
			c.abandonOrder = append(c.abandonOrder, id)
		}
		ch <- inbound{turnEnded: true} // buffered; never blocks
	}
	t.steers = nil
}
