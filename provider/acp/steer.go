package acp

import (
	"context"
	"errors"
	"fmt"
)

// Steering outcomes. Steer reports exactly one of three: the agent took the
// steering prompt into its turn (nil); the prompt was never written, so the
// agent cannot have seen it (an error wrapping ErrNotSent); or the prompt was
// written and the agent did not answer it before the turn's own answer was
// read (an error wrapping ErrUnanswered). Only the second may be delivered
// again: after the third the agent may have run the prompt, inside the turn
// or as a turn of its own.
var (
	// ErrNotSent reports that the steering prompt was never written.
	ErrNotSent = errors.New("acp: the steering prompt was not sent")

	// ErrNoTurn reports that the session has no turn in flight to steer
	// (none started yet, already ended, or abandoned). It wraps ErrNotSent.
	ErrNoTurn = fmt.Errorf("acp: the session has no turn in flight to steer: %w", ErrNotSent)

	// ErrTurnAnswered reports that the turn's own answer had already been
	// read when the steering prompt was about to be written. It wraps
	// ErrNotSent.
	ErrTurnAnswered = fmt.Errorf("acp: the turn has already been answered: %w", ErrNotSent)

	// ErrUnanswered reports that the steering prompt was written and its
	// answer was not read before the outcome had to be given: the turn's own
	// answer came first, ctx ended, or the connection closed. The agent may
	// have run the prompt; do not send it again automatically.
	ErrUnanswered = errors.New("acp: the steering prompt was sent but not answered in its turn; the agent may have run it")

	// ErrTurnEnded reports that the turn's own answer was read before the
	// steering prompt's answer. It wraps ErrUnanswered.
	ErrTurnEnded = fmt.Errorf("acp: the turn ended before the agent answered the steering prompt: %w", ErrUnanswered)
)

// Steer sends a second session/prompt into the session's running turn and
// waits for the agent's answer to it. The protocol specification defines
// nothing for a prompt sent during a turn; Steer exists for an agent that
// documents that such a prompt steers the running turn.
//
// The steering prompt is written only after the turn's own session/prompt
// request, so the agent never reads it as the turn's opening prompt, and
// never once the turn's own answer has been read. A prompt admitted just
// before that answer is read can still reach the agent after its turn has
// ended; the agent may then run it as a turn of its own, and Steer reports
// it as unanswered (ErrTurnEnded), never as not sent. Steer returns:
//
//   - nil when the agent answered the steering prompt without an error
//     before the turn's own answer was read, in wire order;
//   - an error wrapping ErrNotSent when nothing was written: ErrNoTurn when
//     no turn is in flight, ErrTurnAnswered when the turn's answer has been
//     read, or ctx, the connection or the write ending first;
//   - an error wrapping ErrUnanswered when the prompt was written and not
//     answered first: ErrTurnEnded when the turn's answer came first, or
//     ctx or the connection ending while it waited;
//   - an *RPCError when the agent refused it before answering the turn.
//
// A steering prompt is never tracked as a turn: Prompt and Cancel behave as
// if it were not there.
func (c *Client) Steer(ctx context.Context, req PromptRequest) error {
	if _, err := c.agent(); err != nil {
		return fmt.Errorf("acp: steer: %w: %w", ErrNotSent, err)
	}
	if len(req.Prompt) == 0 {
		return fmt.Errorf("acp: a steering session/prompt needs at least one content block: %w", ErrNotSent)
	}
	sid := req.SessionID
	c.mu.Lock()
	t := c.turns[sid]
	refusal := c.steerRefusalLocked(t)
	c.mu.Unlock()
	if refusal != nil {
		return fmt.Errorf("acp: steer session %q: %w", sid, refusal)
	}
	select {
	case <-t.sent:
	case <-t.done:
		return fmt.Errorf("acp: steer session %q: %w", sid, ErrNoTurn)
	case <-ctx.Done():
		return fmt.Errorf("acp: steer: %w: %w", ErrNotSent, ctx.Err())
	case <-c.done:
		return fmt.Errorf("acp: steer: %w: %w", ErrNotSent, c.closeErr)
	}

	if c.testAfterSteerAdmitted != nil {
		c.testAfterSteerAdmitted()
	}
	id := c.nextID.Add(1)
	ch := make(chan inbound, 1)
	c.mu.Lock()
	if c.turns[sid] != t {
		c.mu.Unlock()
		return fmt.Errorf("acp: steer session %q: %w", sid, ErrNoTurn)
	}
	if refusal := c.steerRefusalLocked(t); refusal != nil {
		c.mu.Unlock()
		return fmt.Errorf("acp: steer session %q: %w", sid, refusal)
	}
	c.pending[id] = ch
	t.steers = append(t.steers, id)
	c.mu.Unlock()

	if err := c.write(outRequest{JSONRPC: "2.0", ID: id, Method: MethodSessionPrompt, Params: req}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("acp: steer: %w: %w", ErrNotSent, err)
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
		return fmt.Errorf("acp: steer: %w: %w", ErrUnanswered, ctx.Err())
	case <-c.done:
		select {
		case m := <-ch:
			return steerAnswer(m)
		default:
		}
		return fmt.Errorf("acp: steer: %w: %w", ErrUnanswered, c.closeErr)
	}
}

// steerRefusalLocked reports why t cannot take a steering prompt now, or
// nil. c.mu must be held.
func (c *Client) steerRefusalLocked(t *turn) error {
	switch {
	case t == nil || t.abandoned:
		return ErrNoTurn
	case t.answered:
		return ErrTurnAnswered
	default:
		return nil
	}
}

func steerAnswer(m inbound) error {
	if m.turnEnded {
		return ErrTurnEnded
	}
	return decodeAnswer(MethodSessionPrompt, m, nil)
}

// TakeUnansweredSteers reports how many steering prompts on the session
// were written and then settled as unanswered because their turn ended
// first, and resets the count. The agent may run such a prompt after the
// turn; a caller that sends session/cancel for them does so on a best-effort
// basis, since the agent may already have run it or may never read the
// cancel.
func (c *Client) TakeUnansweredSteers(sessionID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.unansweredSteers[sessionID]
	delete(c.unansweredSteers, sessionID)
	return n
}

// turnSent records that t's session/prompt request (id) has been written,
// which lets steering prompts follow it. An answer already read for id
// marks the turn answered.
func (c *Client) turnSent(sessionID string, t *turn, id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.turns[sessionID] == t {
		t.promptID = id
		if _, waiting := c.pending[id]; !waiting {
			t.answered = true
		}
	}
	close(t.sent)
}

// settleTurnAnswerLocked marks answered the turn whose own answer (id) is
// being read and settles its steering requests. c.mu must be held.
func (c *Client) settleTurnAnswerLocked(id int64) {
	for _, t := range c.turns {
		if t.promptID == id && !t.abandoned {
			t.answered = true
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
		if c.unansweredSteers == nil {
			c.unansweredSteers = map[string]int{}
		}
		c.unansweredSteers[t.session]++
		ch <- inbound{turnEnded: true} // buffered; never blocks
	}
	t.steers = nil
}
