package acp_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/provider/acp"
)

func steerAsync(ctx context.Context, c *acp.Client, sid, msg string) <-chan error {
	out := make(chan error, 1)
	go func() { out <- c.Steer(ctx, acp.PromptRequest{SessionID: sid, Prompt: text(msg)}) }()
	return out
}

func answerTurn(pa *pipeAgent, m map[string]json.RawMessage) {
	pa.send(`{"jsonrpc":"2.0","id":` + string(m["id"]) + `,"result":{"stopReason":"end_turn"}}`)
}

// TestSteer_WireOrderDecidesTheOutcome: a steering prompt answered before
// its turn is delivered; one whose turn is answered first is unanswered
// (the agent may have run it), never delivered and never "not sent", and it
// is counted for a best-effort cancel.
func TestSteer_WireOrderDecidesTheOutcome(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		steerFirst bool
	}{
		{name: "steer answered first", steerFirst: true},
		{name: "turn answered first", steerFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pa := newPipeAgent(t, nil)
			pa.initialize(`{}`)
			ctx := context.Background()
			turn := promptAsync(ctx, pa.client, "s1", "turn")
			tm := pa.recv()
			steered := steerAsync(ctx, pa.client, "s1", "steer")
			sm := pa.recv()
			if !isPrompt(sm) {
				t.Fatalf("steer frame = %v", sm)
			}
			if tc.steerFirst {
				answerTurn(pa, sm)
				answerTurn(pa, tm)
			} else {
				answerTurn(pa, tm)
				answerTurn(pa, sm)
			}
			if err := waitErr(t, turn); err != nil {
				t.Fatalf("Prompt: %v", err)
			}
			err := waitErr(t, steered)
			unanswered := pa.client.TakeUnansweredSteers("s1")
			if tc.steerFirst {
				if err != nil || unanswered != 0 {
					t.Fatalf("Steer = %v, unanswered %d; want delivered", err, unanswered)
				}
				return
			}
			if !errors.Is(err, acp.ErrTurnEnded) || !errors.Is(err, acp.ErrUnanswered) || errors.Is(err, acp.ErrNotSent) {
				t.Fatalf("Steer = %v, want ErrTurnEnded (unanswered, sent)", err)
			}
			if unanswered != 1 {
				t.Fatalf("unanswered steers = %d, want 1", unanswered)
			}
		})
	}
}

// TestSteer_RefusedOnceTheTurnIsAnswered: in the window after the turn's
// own answer has been read and before the turn is released, a steering
// prompt is refused before anything is written. Written, the agent (idle
// by then) would run it as a turn of its own.
func TestSteer_RefusedOnceTheTurnIsAnswered(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	reached, release := make(chan struct{}), make(chan struct{})
	acp.SetAfterTurnAnswerHook(pa.client, func() {
		close(reached)
		<-release
	})
	pa.initialize(`{}`)
	turn := promptAsync(context.Background(), pa.client, "s1", "turn")
	answerTurn(pa, pa.recv())
	<-reached
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err := pa.client.Steer(ctx, acp.PromptRequest{SessionID: "s1", Prompt: text("late")})
	cancel()
	close(release)
	if err := waitErr(t, turn); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if !errors.Is(err, acp.ErrTurnAnswered) || !errors.Is(err, acp.ErrNotSent) {
		t.Fatalf("Steer after the turn's answer = %v, want ErrTurnAnswered before sending", err)
	}
	pa.expectSilence(100 * time.Millisecond)
}

// TestSteer_ContextEndsAfterSending: a caller that stops waiting after the
// steering prompt was written is told it was sent and not answered.
func TestSteer_ContextEndsAfterSending(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	pa.initialize(`{}`)
	turn := promptAsync(context.Background(), pa.client, "s1", "turn")
	tm := pa.recv()
	ctx, cancel := context.WithCancel(context.Background())
	steered := steerAsync(ctx, pa.client, "s1", "steer")
	_ = pa.recv()
	cancel()
	err := waitErr(t, steered)
	if !errors.Is(err, acp.ErrUnanswered) || !errors.Is(err, context.Canceled) || errors.Is(err, acp.ErrNotSent) {
		t.Fatalf("Steer = %v, want ErrUnanswered wrapping the context's error", err)
	}
	answerTurn(pa, tm)
	if err := waitErr(t, turn); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
}

// TestSteer_RecheckedWhenTheTurnIsAnsweredWhileAdmitting: a turn answered
// after Steer's first admission check and before it registers the steering
// prompt is caught by the recheck under the lock: nothing is written.
func TestSteer_RecheckedWhenTheTurnIsAnsweredWhileAdmitting(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	admitted, proceed := make(chan struct{}), make(chan struct{})
	acp.SetAfterSteerAdmittedHook(pa.client, func() {
		close(admitted)
		<-proceed
	})
	answered, release := make(chan struct{}), make(chan struct{})
	acp.SetAfterTurnAnswerHook(pa.client, func() {
		close(answered)
		<-release
	})
	pa.initialize(`{}`)
	turn := promptAsync(context.Background(), pa.client, "s1", "turn")
	tm := pa.recv()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	steered := steerAsync(ctx, pa.client, "s1", "steer")
	<-admitted
	// The turn's answer is read while Steer sits between its two checks;
	// the turn stays registered until release.
	answerTurn(pa, tm)
	<-answered
	close(proceed)
	err := waitErr(t, steered)
	close(release)
	if err := waitErr(t, turn); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if !errors.Is(err, acp.ErrTurnAnswered) || !errors.Is(err, acp.ErrNotSent) {
		t.Fatalf("Steer answered during admission = %v, want ErrTurnAnswered before sending", err)
	}
	pa.expectSilence(100 * time.Millisecond)
}
