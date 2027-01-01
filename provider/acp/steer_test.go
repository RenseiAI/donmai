package acp_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/provider/acp"
)

func steerAsync(ctx context.Context, c *acp.Client, sid, msg string) <-chan error {
	out := make(chan error, 1)
	go func() { out <- c.Steer(ctx, acp.PromptRequest{SessionID: sid, Prompt: text(msg)}) }()
	return out
}

func answerTurnFrame(m map[string]json.RawMessage) string {
	return `{"jsonrpc":"2.0","id":` + string(m["id"]) + `,"result":{"stopReason":"end_turn"}}`
}

func answerTurn(pa *pipeAgent, m map[string]json.RawMessage) {
	pa.send(answerTurnFrame(m))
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
	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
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
	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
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

// TestSteer_WhileAPermissionRequestIsPending: a permission request the
// handler has not answered yet blocks neither the steering prompt nor its
// outcome, which is still decided by wire order; the permission request is
// answered afterwards. Handlers run off the read loop, so the steering
// prompt's answer is read while the handler waits.
func TestSteer_WhileAPermissionRequestIsPending(t *testing.T) {
	t.Parallel()
	for _, steerFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "steer answered first", false: "turn answered first"}[steerFirst], func(t *testing.T) {
			t.Parallel()
			asked := make(chan struct{})
			release := make(chan struct{})
			var writerDone chan struct{}
			// Registered before newPipeAgent so LIFO cleanup closes the pipe first
			// (unblocking a stalled write on failure) before joining the writer.
			t.Cleanup(func() {
				if writerDone != nil {
					<-writerDone
				}
			})
			pa := newPipeAgent(t, func(o *acp.Options) {
				o.RequestPermission = func(_ context.Context, req acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
					close(asked)
					<-release
					return acp.Selected(req.Options[0].OptionID), nil
				}
			})
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			pa.initialize(`{}`)
			ctx := context.Background()
			turn := promptAsync(ctx, pa.client, "s1", "turn")
			tm := pa.recv()
			pa.send(`{"jsonrpc":"2.0","id":"p1","method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"t"},"options":[{"optionId":"ok","name":"OK","kind":"allow_once"}]}}`)
			<-asked
			steered := steerAsync(ctx, pa.client, "s1", "steer")
			sm := pa.recvWhere(isPrompt)
			first, second := sm, tm
			if !steerFirst {
				first, second = tm, sm
			}
			// The answers are written from another goroutine: were the read
			// loop held by the handler, the writes would block and the test
			// would hang instead of failing on waitErr's deadline.
			wrote := make(chan error, 1)
			writerDone = make(chan struct{})
			go func() {
				defer close(writerDone)
				err := pa.trySend(answerTurnFrame(first))
				if err == nil {
					err = pa.trySend(answerTurnFrame(second))
				}
				wrote <- err
			}()
			err := waitErr(t, steered)
			if steerFirst && err != nil {
				t.Fatalf("Steer = %v with a permission request pending, want delivered", err)
			}
			if !steerFirst && !errors.Is(err, acp.ErrTurnEnded) {
				t.Fatalf("Steer = %v with a permission request pending, want ErrTurnEnded", err)
			}
			close(release)
			if ans := pa.recvWhere(hasID(`"p1"`)); !strings.Contains(string(ans["result"]), `"ok"`) {
				t.Fatalf("permission answer = %s", ans["result"])
			}
			if err := waitErr(t, turn); err != nil {
				t.Fatalf("Prompt: %v", err)
			}
			if err := testlimit.Receive(t, "agent answer write", wrote); err != nil {
				t.Fatalf("agent write: %v", err)
			}
		})
	}
}

// promptText is the first text block of a session/prompt frame.
func promptText(t *testing.T, m map[string]json.RawMessage) string {
	t.Helper()
	var p struct {
		Prompt []struct {
			Text string `json:"text"`
		} `json:"prompt"`
	}
	if err := json.Unmarshal(m["params"], &p); err != nil || len(p.Prompt) == 0 {
		t.Fatalf("prompt frame params = %s (%v)", m["params"], err)
	}
	return p.Prompt[0].Text
}

// TestSteer_WaitsForTheTurnsOwnWrite: while the turn is registered but its
// own session/prompt is not written yet, a steering prompt is not admitted,
// so it can never reach the agent before the turn it steers (an idle agent
// would run it as a turn of its own). Once the turn's prompt is written,
// the steering prompt follows it.
func TestSteer_WaitsForTheTurnsOwnWrite(t *testing.T) {
	t.Parallel()
	held := make(chan struct{})
	release := make(chan struct{})
	admitted := make(chan struct{}, 1)
	pa := newPipeAgent(t, nil)
	var once sync.Once
	acp.SetBeforeTurnWriteHook(pa.client, func() {
		once.Do(func() {
			close(held)
			<-release
		})
	})
	acp.SetAfterSteerAdmittedHook(pa.client, func() { admitted <- struct{}{} })
	pa.initialize(`{}`)
	ctx := context.Background()
	turn := promptAsync(ctx, pa.client, "s1", "turn")
	<-held
	steered := steerAsync(ctx, pa.client, "s1", "steer")
	select {
	case <-admitted:
		close(release)
		t.Fatal("the steering prompt was admitted before the turn's own prompt was written")
	case err := <-steered:
		close(release)
		t.Fatalf("Steer = %v before the turn's prompt was written", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	tm := pa.recvWhere(isPrompt)
	sm := pa.recvWhere(isPrompt)
	if got := promptText(t, tm) + "," + promptText(t, sm); got != "turn,steer" {
		t.Fatalf("prompt order on the wire = %s, want turn,steer", got)
	}
	answerTurn(pa, sm)
	if err := waitErr(t, steered); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	answerTurn(pa, tm)
	if err := waitErr(t, turn); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
}

// TestSteer_PermissionRequestWhileTheSteerIsUnanswered: a permission request
// the agent sends while a steering prompt is written and unanswered is
// answered by the handler at once, not refused and not held behind the
// steering prompt, which is then still delivered.
func TestSteer_PermissionRequestWhileTheSteerIsUnanswered(t *testing.T) {
	t.Parallel()
	var calls atomicCounter
	pa := newPipeAgent(t, func(o *acp.Options) {
		o.RequestPermission = func(_ context.Context, req acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
			calls.add()
			return acp.Selected(req.Options[0].OptionID), nil
		}
	})
	pa.initialize(`{}`)
	ctx := context.Background()
	turn := promptAsync(ctx, pa.client, "s1", "turn")
	tm := pa.recvWhere(isPrompt)
	steered := steerAsync(ctx, pa.client, "s1", "steer")
	sm := pa.recvWhere(isPrompt)
	pa.send(`{"jsonrpc":"2.0","id":"p1","method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"t"},"options":[{"optionId":"ok","name":"OK","kind":"allow_once"}]}}`)
	if ans := pa.recvWhere(hasID(`"p1"`)); !strings.Contains(string(ans["result"]), `"ok"`) || calls.get() != 1 {
		t.Fatalf("permission answer = %s, handler calls %d; want the handler's choice", ans["result"], calls.get())
	}
	select {
	case err := <-steered:
		t.Fatalf("Steer = %v before its answer", err)
	default:
	}
	answerTurn(pa, sm)
	if err := waitErr(t, steered); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	answerTurn(pa, tm)
	if err := waitErr(t, turn); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
}
