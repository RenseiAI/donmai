package acp_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/provider/acp"
)

func promptAsync(ctx context.Context, c *acp.Client, sid, msg string) <-chan error {
	out := make(chan error, 1)
	go func() {
		_, err := c.Prompt(ctx, acp.PromptRequest{SessionID: sid, Prompt: text(msg)})
		out <- err
	}()
	return out
}

func waitErr(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(testTimeout):
		t.Fatal("prompt still waiting")
	}
	return nil
}

func isPrompt(m map[string]json.RawMessage) bool { return str(m["method"]) == acp.MethodSessionPrompt }

// TestBusySessionRefusesSecondPrompt: with a turn in flight a second Prompt
// is refused at once and sends nothing. After the turn is abandoned, a
// Prompt without a deadline waits for the agent's answer and then runs.
func TestBusySessionRefusesSecondPrompt(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	pa.initialize(`{}`)
	ctx, cancel := context.WithCancel(context.Background())
	first := promptAsync(ctx, pa.client, "s1", "one")
	r1 := pa.recv()

	if _, err := pa.client.Prompt(context.Background(), acp.PromptRequest{SessionID: "s1", Prompt: text("two")}); !errors.Is(err, acp.ErrPromptInProgress) {
		t.Fatalf("second prompt error %v, want ErrPromptInProgress", err)
	}
	pa.expectSilence(50 * time.Millisecond)

	cancel()
	if err := waitErr(t, first); !errors.Is(err, context.Canceled) {
		t.Fatalf("abandoned prompt error %v", err)
	}
	pa.recv() // session/cancel
	waiter := promptAsync(context.Background(), pa.client, "s1", "three")
	pa.expectSilence(50 * time.Millisecond)
	pa.send(`{"jsonrpc":"2.0","id":` + string(r1["id"]) + `,"result":{"stopReason":"cancelled"}}`)
	r3 := pa.recvWhere(isPrompt)
	pa.send(`{"jsonrpc":"2.0","id":` + string(r3["id"]) + `,"result":{"stopReason":"end_turn"}}`)
	if err := waitErr(t, waiter); err != nil {
		t.Fatal(err)
	}
}

// TestErrorAnswerEndsAbandonedTurn: an error answer to an abandoned prompt
// ends the turn just as a result does.
func TestErrorAnswerEndsAbandonedTurn(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	pa.initialize(`{}`)
	ctx, cancel := context.WithCancel(context.Background())
	first := promptAsync(ctx, pa.client, "s1", "one")
	r1 := pa.recv()
	cancel()
	_ = waitErr(t, first)
	pa.recv() // session/cancel
	waiter := promptAsync(context.Background(), pa.client, "s1", "two")
	pa.send(`{"jsonrpc":"2.0","id":` + string(r1["id"]) + `,"error":{"code":-32800,"message":"cancelled"}}`)
	r2 := pa.recvWhere(isPrompt)
	pa.send(`{"jsonrpc":"2.0","id":` + string(r2["id"]) + `,"result":{"stopReason":"end_turn"}}`)
	if err := waitErr(t, waiter); err != nil {
		t.Fatal(err)
	}
}

// TestAnswerInAbandonWindow lands the agent's answer between the moment a
// prompt stops being pending and the moment the client acts on the
// abandonment. The turn must still end: permission requests reach the
// handler again and the next prompt is sent.
func TestAnswerInAbandonWindow(t *testing.T) {
	t.Parallel()
	inWindow := make(chan struct{})
	release := make(chan struct{})
	var calls atomicCounter
	pa := newPipeAgent(t, func(o *acp.Options) {
		o.RequestPermission = func(_ context.Context, req acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
			calls.add()
			return acp.Selected(req.Options[0].OptionID), nil
		}
	})
	acp.SetAfterAbandonHook(pa.client, func() {
		close(inWindow)
		<-release
	})
	pa.initialize(`{}`)
	ctx, cancel := context.WithCancel(context.Background())
	first := promptAsync(ctx, pa.client, "s1", "one")
	r1 := pa.recv()
	cancel()
	<-inWindow
	pa.send(`{"jsonrpc":"2.0","id":` + string(r1["id"]) + `,"result":{"stopReason":"end_turn"}}`)
	deadline := time.Now().Add(testTimeout)
	for pa.client.Stats().LateResponses != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("answer not processed: %+v", pa.client.Stats())
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	if err := waitErr(t, first); !errors.Is(err, context.Canceled) {
		t.Fatalf("abandoned prompt error %v", err)
	}
	pa.recvWhere(func(m map[string]json.RawMessage) bool { return str(m["method"]) == acp.MethodSessionCancel })

	pa.send(`{"jsonrpc":"2.0","id":"p1","method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"t"},"options":[{"optionId":"ok","name":"OK","kind":"allow_once"}]}}`)
	if ans := pa.recvWhere(hasID(`"p1"`)); !strings.Contains(string(ans["result"]), `"selected"`) || calls.get() != 1 {
		t.Fatalf("permission after the answered turn: %s, handler calls %d", ans["result"], calls.get())
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel2()
	next := promptAsync(ctx2, pa.client, "s1", "two")
	r2 := pa.recvWhere(isPrompt)
	pa.send(`{"jsonrpc":"2.0","id":` + string(r2["id"]) + `,"result":{"stopReason":"end_turn"}}`)
	if err := waitErr(t, next); err != nil {
		t.Fatalf("next prompt after the answered turn: %v", err)
	}
}

// TestAbandonAndRepromptStress abandons and re-prompts one session in a
// loop while the agent answers at random delays, sometimes exactly as the
// context ends. Once the agent has answered, no prompt may stay stuck, and
// no client goroutine may remain. Not parallel: it counts goroutines.
func TestAbandonAndRepromptStress(t *testing.T) {
	type plan struct {
		cancel     context.CancelFunc
		together   bool          // cancel and answer at the same instant
		answerWait time.Duration // otherwise answer after this delay
	}
	plans := make(chan plan, 1)
	pa := newPipeAgent(t, nil)
	pa.initialize(`{}`)

	answerer := make(chan struct{})
	go func() {
		defer close(answerer)
		for m := range pa.frames {
			if !isPrompt(m) {
				continue
			}
			p := <-plans
			answer := `{"jsonrpc":"2.0","id":` + string(m["id"]) + `,"result":{"stopReason":"cancelled"}}`
			if p.together {
				start := make(chan struct{})
				go func() { <-start; p.cancel() }()
				close(start)
				_, _ = pa.toCl.Write([]byte(answer + "\n"))
				continue
			}
			go func() {
				time.Sleep(p.answerWait)
				_, _ = pa.toCl.Write([]byte(answer + "\n"))
			}()
		}
	}()

	const rounds = 150
	for i := range rounds {
		// A generous deadline only to fail instead of hanging: every
		// prompt's predecessor is always answered.
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		p := plan{cancel: cancel, together: i%3 == 0, answerWait: jitter(i, 1)}
		plans <- p
		if !p.together && i%3 == 1 {
			cancelAfter := jitter(i, 2)
			go func() { time.Sleep(cancelAfter); cancel() }()
		}
		_, err := pa.client.Prompt(ctx, acp.PromptRequest{SessionID: "s1", Prompt: text(fmt.Sprint(i))})
		cancel()
		switch {
		case err == nil:
		case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, acp.ErrPromptInProgress):
			// Only the generous deadline ends a wait this way: stuck.
			t.Fatalf("round %d: prompt stuck behind an answered turn: %v", i, err)
		case errors.Is(err, acp.ErrAbandonedTurnPending) && errors.Is(err, context.Canceled):
			// Cancelled while still waiting for the previous turn's answer:
			// nothing was sent, so this round's plan was not used.
			<-plans
		case errors.Is(err, context.Canceled):
		default:
			t.Fatalf("round %d: %v", i, err)
		}
	}
	// The last turn may still be abandoned; it is answered, so a final
	// prompt must get through.
	plans <- plan{cancel: func() {}}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if _, err := pa.client.Prompt(ctx, acp.PromptRequest{SessionID: "s1", Prompt: text("final")}); err != nil {
		t.Fatalf("final prompt: %v", err)
	}
	_ = pa.client.Close()
	<-answerer
	waitNoClientGoroutines(t)
}

type atomicCounter struct{ n atomic.Int32 }

func (a *atomicCounter) add()       { a.n.Add(1) }
func (a *atomicCounter) get() int32 { return a.n.Load() }

// jitter spreads delays over 0 to 400 microseconds, varying by round and
// purpose, without a random source.
func jitter(round, salt int) time.Duration {
	return time.Duration((round*7919+salt*104729)%400) * time.Microsecond
}
