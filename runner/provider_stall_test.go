package runner

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

// stallWindow is the window of the stall detector in the scripted sessions. It
// passes on their manual clock only, so a busy machine cannot make it pass.
const stallWindow = 50 * time.Millisecond

// stallClock is the manual clock of a scripted session.
type stallClock struct{ *idleManualClock }

func newStallClock() stallClock { return stallClock{newIdleManualClock()} }

// hang makes the window pass that runs after a tool result.
func (c stallClock) hang(t *testing.T) {
	if c.await(t, "the stall window to run", func() bool { return len(c.running(stallWindow)) > 0 }) {
		c.pass(t.Context(), stallWindow)
	}
}

// answer sends a sign of life inside the window that runs after a tool result,
// and then lets the time of that window pass.
func (c stallClock) answer(t *testing.T, events chan<- agent.Event, sign agent.Event) {
	if c.await(t, "the stall window to run", func() bool { return len(c.running(stallWindow)) > 0 }) {
		c.stream(t, events, sign)
	}
}

// stream sends a sign of life, after which no window may run.
func (c stallClock) stream(t *testing.T, events chan<- agent.Event, sign agent.Event) {
	seen := c.resets()
	events <- sign
	if c.await(t, "the sign of life to be read", func() bool { return c.resets() > seen }) && c.pass(t.Context(), stallWindow) {
		t.Error("the stall window still ran after a sign of life")
	}
}

// await polls until cond holds or the test is over. It runs on a provider's
// goroutine, so it cannot end the test.
func (c stallClock) await(t *testing.T, what string, cond func() bool) bool {
	for end := time.Now().Add(testlimit.Hang); !cond(); time.Sleep(time.Millisecond) {
		if t.Context().Err() != nil {
			return false
		}
		if time.Now().After(end) {
			t.Errorf("waited %v for %s", testlimit.Hang, what)
			return false
		}
	}
	return true
}

// stallScriptProvider plays one scripted session where the FIRST turn's
// provider never responds: after the tool result its events channel stays
// open and silent, as a hung model request does. A Resume starts the next
// scripted turn on a fresh handle. It drives the PRODUCTION entry point
// (Runner.Run), not a helper: the test asserts the seat completes through
// the stall detector and the stop-and-resume rail.
//
// Every resumed turn replays a tool call and its result before the turn's
// own script, so a nil script stalls the resumed turn after a tool result
// exactly like the first, while a scripted turn answers after its own
// tool result. That replay is a fixture choice, not harness behaviour: a
// real resumed turn opens with the retry prompt, and a retried request
// that hangs before any tool result is never armed and ends at the idle
// watchdog. These fixtures pin the retry bound and the classification of
// the rail, not real resume shapes.
type stallScriptProvider struct {
	// resumeTurns scripts the ANSWER each resumed turn gives after its
	// replayed tool result: nil stalls again (silence), anything else is
	// emitted after that result.
	agent.HarnessProvider
	t           *testing.T
	clock       stallClock
	resumeTurns [][]agent.Event
	says        string // printed by the first turn before its tool call
	stops       atomic.Int32
	resumes     atomic.Int32
}

func (p *stallScriptProvider) Spawn(_ context.Context, _ agent.Spec) (agent.Handle, error) {
	h := &stallScriptHandle{
		provider: p,
		events:   make(chan agent.Event, 64),
	}
	h.events <- agent.InitEvent{SessionID: "stall-session"}
	if p.says != "" {
		h.events <- agent.AssistantTextEvent{Text: p.says}
	}
	h.events <- agent.ToolUseEvent{ToolName: "bash", ToolUseID: "call-1", Input: map[string]any{"command": "go test ./..."}}
	h.events <- agent.ToolResultEvent{ToolName: "bash", ToolUseID: "call-1", Content: "ok"}
	// Then silence: the provider accepted the follow-up model request and
	// never responds. The channel stays open so the idle watchdog — not a
	// channel close — owns the silence.
	if p.clock.idleManualClock != nil {
		testlimit.Beside(p.t, func() { p.clock.hang(p.t) })
	}
	return h, nil
}

func (p *stallScriptProvider) Resume(_ context.Context, sessionID string, _ agent.Spec) (agent.Handle, error) {
	if sessionID == "" {
		return nil, agent.ErrSessionNotFound
	}
	p.resumes.Add(1)
	n := int(p.resumes.Load()) - 1
	h := &stallScriptHandle{
		provider: p,
		events:   make(chan agent.Event, 64),
	}
	h.events <- agent.InitEvent{SessionID: "stall-session"}
	// Replay the tool call and its result first: the resumed turn answers
	// the retry prompt, so its post-tool silence is the same hung shape
	// as the first turn's. Without this the resumed turn would open with
	// bare silence the detector deliberately ignores (pre-tool silence
	// cannot tell a hung request from a healthy long generation).
	h.events <- agent.ToolUseEvent{ToolName: "bash", ToolUseID: "recall-1", Input: map[string]any{"command": "go test ./..."}}
	h.events <- agent.ToolResultEvent{ToolName: "bash", ToolUseID: "recall-1", Content: "ok"}
	var turn []agent.Event
	if n < len(p.resumeTurns) {
		turn = p.resumeTurns[n]
	} else {
		turn = []agent.Event{agent.ResultEvent{Success: true, Message: "done"}}
	}
	for _, ev := range turn {
		h.events <- ev
	}
	if turn == nil {
		testlimit.Beside(p.t, func() { p.clock.hang(p.t) })
	}
	return h, nil
}

type stallScriptHandle struct {
	provider *stallScriptProvider
	events   chan agent.Event
}

func (h *stallScriptHandle) SessionID() string          { return "stall-session" }
func (h *stallScriptHandle) Events() <-chan agent.Event { return h.events }
func (h *stallScriptHandle) Inject(_ context.Context, _ string) error {
	return agent.ErrUnsupported
}

func (h *stallScriptHandle) Stop(_ context.Context) error {
	h.provider.stops.Add(1)
	return nil
}

// TestRun_StalledProviderRequestIsRetriedAndCompletes is the acceptance
// test: a fake provider that accepts a request and never responds has that
// request aborted and retried within the stall bound, and the session
// completes. The first turn ends in silence after a tool result — the hung
// provider request — so the ONLY signal that moves the seat is the stall
// detector firing, the hung request being stopped, and the turn resuming.
func TestRun_StalledProviderRequestIsRetriedAndCompletes(t *testing.T) {
	clock := newStallClock()
	provider := &stallScriptProvider{
		t:     t,
		clock: clock,
		resumeTurns: [][]agent.Event{
			{
				agent.AssistantTextEvent{Text: "Done.\nWORK_RESULT: passed"},
				agent.ResultEvent{Success: true, Message: "Done.\nWORK_RESULT: passed"},
			},
		},
	}
	res, _ := runScriptedSession(t, scriptedSession{
		workType:             WorkTypeQAStr,
		repository:           followUpRepository,
		pulls:                map[int]string{7: pullAtSessionCommit},
		providerStallTimeout: stallWindow,
		idleClock:            clock,
		providerStallRetries: 2,
		provider: func(base agent.HarnessProvider) agent.Provider {
			provider.HarnessProvider = base
			return provider
		},
		turns: []verdictScriptTurn{},
	})
	if res.Status != "completed" {
		t.Fatalf("Status = %q (%s: %s); want completed (the stalled request is retried, not fatal)", res.Status, res.FailureMode, res.Error)
	}
	if res.WorkResult != "passed" {
		t.Fatalf("WorkResult = %q; want passed from the resumed turn", res.WorkResult)
	}
	if provider.resumes.Load() == 0 {
		t.Fatalf("resumes = 0; want the stalled request stopped and the turn resumed")
	}
	if provider.stops.Load() == 0 {
		t.Fatalf("stops = 0; want the hung provider request aborted before the retry")
	}
	if res.TurnContinuations == nil || res.TurnContinuations.Retried != 1 {
		t.Fatalf("TurnContinuations = %+v; want one recorded stall retry", res.TurnContinuations)
	}
}

// TestRun_StalledProviderRequestExhaustedFailsAsProviderError pins the
// classification: a seat whose stalled requests keep stalling fails as
// provider-error — never no-progress — so the no-charge rule for
// provider-side failures applies. It drives the PRODUCTION entry point
// (Runner.Run) with a provider that stalls every turn. The idle watchdog
// is shortened so the test never waits on the production default: each
// resumed turn stalls again and exhausts the bound long before it.
func TestRun_StalledProviderRequestExhaustedFailsAsProviderError(t *testing.T) {
	clock := newStallClock()
	provider := &stallScriptProvider{
		t:     t,
		clock: clock,
		resumeTurns: [][]agent.Event{
			// The resumed turn stalls too: silence, no terminal.
			nil,
			nil,
			nil,
		},
	}
	res, _ := runScriptedSession(t, scriptedSession{
		workType:             WorkTypeQAStr,
		repository:           followUpRepository,
		pulls:                map[int]string{7: pullAtSessionCommit},
		providerStallTimeout: stallWindow,
		idleClock:            clock,
		providerStallRetries: 2,
		idleTimeout:          30 * time.Second,
		provider: func(base agent.HarnessProvider) agent.Provider {
			provider.HarnessProvider = base
			return provider
		},
		turns: []verdictScriptTurn{},
	})
	if res.Status != "failed" || res.FailureMode != FailureProviderError {
		t.Fatalf("Status = %q, FailureMode = %q; want failed/%s (a stall that exhausts its retries is a provider error, not no-progress)", res.Status, res.FailureMode, FailureProviderError)
	}
	if res.TurnContinuations == nil || res.TurnContinuations.Retried != 2 || !res.TurnContinuations.Exhausted {
		t.Fatalf("TurnContinuations = %+v; want 2 retries and exhausted", res.TurnContinuations)
	}
	if provider.resumes.Load() != 2 {
		t.Fatalf("resumes = %d; want 2 (one per stall retry)", provider.resumes.Load())
	}
}

// TestRun_StalledProviderRequestDisabledSkipsRetries pins the opt-out: a
// negative retry count disables the stall retries, so a stall ends the
// seat without resuming. It drives the PRODUCTION entry point
// (Runner.Run).
func TestRun_StalledProviderRequestDisabledSkipsRetries(t *testing.T) {
	clock := newStallClock()
	provider := &stallScriptProvider{
		t:     t,
		clock: clock,
		resumeTurns: [][]agent.Event{
			{
				agent.AssistantTextEvent{Text: "Done.\nWORK_RESULT: passed"},
				agent.ResultEvent{Success: true, Message: "Done.\nWORK_RESULT: passed"},
			},
		},
	}
	res, _ := runScriptedSession(t, scriptedSession{
		workType:             WorkTypeQAStr,
		repository:           followUpRepository,
		pulls:                map[int]string{7: pullAtSessionCommit},
		providerStallTimeout: stallWindow,
		idleClock:            clock,
		providerStallRetries: -1,
		idleTimeout:          time.Hour,
		provider: func(base agent.HarnessProvider) agent.Provider {
			provider.HarnessProvider = base
			return provider
		},
		turns: []verdictScriptTurn{},
	})
	if res.Status != "failed" || res.FailureMode != FailureProviderError {
		t.Fatalf("Status = %q, FailureMode = %q; want failed/%s", res.Status, res.FailureMode, FailureProviderError)
	}
	if provider.resumes.Load() != 0 {
		t.Fatalf("resumes = %d; want 0 (retries disabled)", provider.resumes.Load())
	}
}

// detector at the consumeEvents level: post-tool silence with no tool
// call in flight flags providerStall (not just noProgress), while the
// idle watchdog still owns the outer window. The time is simulated. The
// script opens with a tool call and its result: the detector only arms
// after a tool result, never on pre-tool silence.
func TestConsumeEvents_StallDetectorFiresWithoutToolCallInFlight(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t) // Its server listens on a socket, so it stays outside the simulated time.
	synctest.Test(t, func(t *testing.T) {
		r.idleTimeout = 10 * time.Second
		r.providerStallTimeout = 30 * time.Millisecond

		events := make(chan agent.Event, 4)
		events <- agent.ToolUseEvent{ToolName: "bash", ToolUseID: "call-1"}
		events <- agent.ToolResultEvent{ToolName: "bash", ToolUseID: "call-1", Content: "ok"}
		handle := &fakeHandle{events: events}
		wpath := t.TempDir()
		qw := QueuedWork{QueuedWork: queuedWorkBase("STALL-1")}

		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		enforcer := NewBudgetEnforcer(nil, time.Now())

		obs, err := r.consumeEvents(ctx, handle, wpath, qw, nil, enforcer, noopSink{}, nil, nil)
		if !obs.providerStall {
			t.Fatalf("obs.providerStall = false; want true (silence with no tool in flight is a stall)")
		}
		if obs.noProgress {
			t.Fatalf("obs.noProgress = true; want false (the stall is its own signal, not the idle cut-off)")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v; want context.Canceled (detector cancels the stream ctx)", err)
		}
	})
}

// TestConsumeEvents_SlowToolDoesNotTripStallDetector is the invariant: a
// slow tool with no output keeps the detector re-armed while the call runs,
// so the stream stays alive past the stall window. The tool's own bounded
// timeout still ends the CALL with an error the agent sees.
func TestConsumeEvents_SlowToolDoesNotTripStallDetector(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	r.idleTimeout = 10 * time.Second
	r.providerStallTimeout = 30 * time.Millisecond
	clk := newIdleManualClock()
	r.idleClock = clk

	events := make(chan agent.Event, 4)
	handle := &fakeHandle{events: events}
	wpath := t.TempDir()
	qw := QueuedWork{QueuedWork: queuedWorkBase("STALL-2")}

	type consumeResult struct {
		obs streamObservation
		err error
	}
	done := make(chan consumeResult, 1)
	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	go func() {
		enforcer := NewBudgetEnforcer(nil, time.Now())
		obs, err := r.consumeEvents(ctx, handle, wpath, qw, nil, enforcer, noopSink{}, nil, nil)
		done <- consumeResult{obs: obs, err: err}
	}()

	// The call starts; the consumer observes it synchronously before the
	// first idle re-arm, so waiting for reset 1 proves the call is tracked
	// as in flight.
	events <- agent.ToolUseEvent{ToolName: "bash", ToolUseID: "slow-1"}
	clk.waitForIdleResets(t, 1)

	// Two silent stall windows elapse while the call runs; the detector
	// must re-arm instead of flagging, so the stream stays alive.
	clk.fire()
	clk.waitForIdleResets(t, 2)
	clk.fire()
	clk.waitForIdleResets(t, 3)
	select {
	case res := <-done:
		t.Fatalf("consumeEvents returned early: err = %v, providerStall = %v; want the slow tool to keep the stream alive", res.err, res.obs.providerStall)
	default:
	}

	events <- agent.ToolResultEvent{ToolName: "bash", ToolUseID: "slow-1", Content: "done after a long run"}
	events <- agent.ResultEvent{Success: true}

	var res consumeResult
	select {
	case res = <-done:
	case <-time.After(testlimit.Hang):
		t.Fatal("consumeEvents did not return after the tool result and terminal event")
	}
	if res.err != nil {
		t.Fatalf("consumeEvents: %v; want nil (slow tool must suppress the stall detector)", res.err)
	}
	if res.obs.providerStall {
		t.Fatalf("obs.providerStall = true; want false (a tool in flight is not a stalled request)")
	}
	if !res.obs.terminalSuccess {
		t.Fatalf("obs.terminalSuccess = false; want true (turn completed after the tool result)")
	}
}

// TestConsumeEvents_PreToolSilenceNeverTripsStallDetector is the B1
// regression: a healthy long generation or reasoning pass BEFORE the
// first tool result emits no agent event while it streams, and must never
// trip the stall detector — the detector only arms after a tool result.
// The stream opens with bare silence — no tool call, no tool result —
// and the turn completes after several stall windows. The detector stays
// disarmed throughout: only the outer idle watchdog owns pre-tool
// silence. The time is simulated.
func TestConsumeEvents_PreToolSilenceNeverTripsStallDetector(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t) // Its server listens on a socket, so it stays outside the simulated time.
	synctest.Test(t, func(t *testing.T) {
		r.idleTimeout = 10 * time.Second
		r.providerStallTimeout = 30 * time.Millisecond

		events := make(chan agent.Event, 4)
		handle := &fakeHandle{events: events}
		wpath := t.TempDir()
		qw := QueuedWork{QueuedWork: queuedWorkBase("STALL-3")}

		type consumeResult struct {
			obs streamObservation
			err error
		}
		done := make(chan consumeResult, 1)
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		go func() {
			enforcer := NewBudgetEnforcer(nil, time.Now())
			obs, err := r.consumeEvents(ctx, handle, wpath, qw, nil, enforcer, noopSink{}, nil, nil)
			done <- consumeResult{obs: obs, err: err}
		}()

		// Several stall windows elapse with no tool result yet; the detector
		// must stay disarmed, so the stream stays alive. The idle watchdog
		// owns pre-tool silence and only re-arms on observed events, so the
		// count stays at zero throughout — the assertion is the absence of
		// an early return below, after the time of the stall window has
		// elapsed three times over.
		time.Sleep(100 * time.Millisecond)
		select {
		case res := <-done:
			t.Fatalf("consumeEvents returned early: err = %v, providerStall = %v; want pre-tool silence to keep the stream alive", res.err, res.obs.providerStall)
		default:
		}

		// The generation lands after the silence: text, then terminal. The
		// turn completes with no stall flagged.
		events <- agent.AssistantTextEvent{Text: "Done.\nWORK_RESULT: passed"}
		events <- agent.ResultEvent{Success: true, Message: "Done.\nWORK_RESULT: passed"}

		var res consumeResult
		select {
		case res = <-done:
		case <-time.After(testlimit.Hang):
			t.Fatal("consumeEvents did not return after the assistant text and terminal event")
		}
		if res.err != nil {
			t.Fatalf("consumeEvents: %v; want nil (pre-tool silence must not trip the stall detector)", res.err)
		}
		if res.obs.providerStall {
			t.Fatalf("obs.providerStall = true; want false (pre-tool silence is a healthy generation, not a stalled request)")
		}
		if !res.obs.terminalSuccess {
			t.Fatalf("obs.terminalSuccess = false; want true (turn completed after the generation landed)")
		}
	})
}

// TestConsumeEvents_ModelOutputAfterToolResultDisarmsStallDetector pins
// the other half of the B1 regression: once a tool result has armed the
// window, any model output — assistant text, a usage report, progress or
// sub-agent lifecycle — disarms it. A healthy response that arrives just
// inside the window must not be cut off by the timer firing right after
// it. In simulated time the text lands 20ms into a 100ms
// window, and the turn then stays silent past the window end.
func TestConsumeEvents_ModelOutputAfterToolResultDisarmsStallDetector(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t) // Its server listens on a socket, so it stays outside the simulated time.
	synctest.Test(t, func(t *testing.T) {
		r.idleTimeout = 10 * time.Second
		r.providerStallTimeout = 100 * time.Millisecond

		events := make(chan agent.Event, 8)
		handle := &fakeHandle{events: events}
		wpath := t.TempDir()
		qw := QueuedWork{QueuedWork: queuedWorkBase("STALL-4")}

		type consumeResult struct {
			obs streamObservation
			err error
		}
		done := make(chan consumeResult, 1)
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		go func() {
			enforcer := NewBudgetEnforcer(nil, time.Now())
			obs, err := r.consumeEvents(ctx, handle, wpath, qw, nil, enforcer, noopSink{}, nil, nil)
			done <- consumeResult{obs: obs, err: err}
		}()

		// The tool call runs, then its result arms the window.
		events <- agent.ToolUseEvent{ToolName: "bash", ToolUseID: "slow-1"}
		events <- agent.ToolResultEvent{ToolName: "bash", ToolUseID: "slow-1", Content: "ok"}

		// Model output arrives inside the window and disarms the detector;
		// the turn then stays silent past the window end without flagging.
		time.Sleep(20 * time.Millisecond)
		events <- agent.AssistantTextEvent{Text: "working through it"}
		time.Sleep(200 * time.Millisecond)
		select {
		case res := <-done:
			t.Fatalf("consumeEvents returned early: err = %v, providerStall = %v; want model output to disarm the detector", res.err, res.obs.providerStall)
		default:
		}

		events <- agent.ResultEvent{Success: true}
		var res consumeResult
		select {
		case res = <-done:
		case <-time.After(testlimit.Hang):
			t.Fatal("consumeEvents did not return after the terminal event")
		}
		if res.err != nil {
			t.Fatalf("consumeEvents: %v; want nil (model output after the tool result must disarm the detector)", res.err)
		}
		if res.obs.providerStall {
			t.Fatalf("obs.providerStall = true; want false (the model answered; there is no hung request)")
		}
	})
}

// slowStreamScriptProvider replays the review probe's shape NARROWED to
// what the detector may act on: the first turn answers its tool result
// with a healthy generation — a model output tick inside the stall window
// that disarms the detector, then the finished text after a further
// silence the disarmed detector ignores — and every resumed turn answers
// the same way. The tick models a harness that reports output while a
// response streams; pi, codex and claude do not do so today for text or
// tool-call input (claude reports thinking progress only), which is why
// the detector is off by default. A resumed turn that opened with bare silence longer than
// the window would be a true stall (the detector arms on the replayed
// tool result), so the probe's resumed turns answer at once: the test
// asserts the FIRST turn is never aborted, i.e. resumes stays zero.
type slowStreamScriptProvider struct {
	agent.HarnessProvider
	t       *testing.T
	clock   stallClock
	resumes atomic.Int32
}

func (p *slowStreamScriptProvider) Spawn(_ context.Context, _ agent.Spec) (agent.Handle, error) {
	h := &slowStreamScriptHandle{events: make(chan agent.Event, 64)}
	h.events <- agent.InitEvent{SessionID: "slow-stream-session"}
	h.events <- agent.ToolUseEvent{ToolName: "bash", ToolUseID: "call-1", Input: map[string]any{"command": "go test ./..."}}
	h.events <- agent.ToolResultEvent{ToolName: "bash", ToolUseID: "call-1", Content: "ok"}
	// Healthy generation: a model output tick arrives inside the window
	// and disarms the detector, then the answer lands after a further
	// silence the disarmed detector ignores.
	testlimit.Beside(p.t, func() {
		p.clock.answer(p.t, h.events, agent.AssistantTextEvent{Text: "working through it"})
		h.events <- agent.AssistantTextEvent{Text: "Done.\nWORK_RESULT: passed"}
		h.events <- agent.ResultEvent{Success: true, Message: "Done.\nWORK_RESULT: passed"}
	})
	return h, nil
}

func (p *slowStreamScriptProvider) Resume(_ context.Context, sessionID string, _ agent.Spec) (agent.Handle, error) {
	if sessionID == "" {
		return nil, agent.ErrSessionNotFound
	}
	p.resumes.Add(1)
	h := &slowStreamScriptHandle{events: make(chan agent.Event, 64)}
	h.events <- agent.InitEvent{SessionID: "slow-stream-session"}
	h.events <- agent.AssistantTextEvent{Text: "Done.\nWORK_RESULT: passed"}
	h.events <- agent.ResultEvent{Success: true, Message: "Done.\nWORK_RESULT: passed"}
	return h, nil
}

type slowStreamScriptHandle struct {
	events chan agent.Event
}

func (h *slowStreamScriptHandle) SessionID() string          { return "slow-stream-session" }
func (h *slowStreamScriptHandle) Events() <-chan agent.Event { return h.events }
func (h *slowStreamScriptHandle) Inject(_ context.Context, _ string) error {
	return agent.ErrUnsupported
}

func (h *slowStreamScriptHandle) Stop(_ context.Context) error { return nil }

// TestRun_SlowHealthyGenerationAfterToolResultIsNotRetried is the
// end-to-end B1 regression: a healthy generation that answers after the
// tool result — a model output tick inside the stall window, then the
// finished text after a further silence — completes with no stall retry
// and no regenerated turn. It drives the PRODUCTION entry point
// (Runner.Run).
func TestRun_SlowHealthyGenerationAfterToolResultIsNotRetried(t *testing.T) {
	clock := newStallClock()
	provider := &slowStreamScriptProvider{t: t, clock: clock}
	res, _ := runScriptedSession(t, scriptedSession{
		workType:             WorkTypeQAStr,
		repository:           followUpRepository,
		pulls:                map[int]string{7: pullAtSessionCommit},
		providerStallTimeout: stallWindow,
		idleClock:            clock,
		providerStallRetries: 2,
		idleTimeout:          30 * time.Second,
		provider: func(base agent.HarnessProvider) agent.Provider {
			provider.HarnessProvider = base
			return provider
		},
		turns: []verdictScriptTurn{},
	})
	if res.Status != "completed" {
		t.Fatalf("Status = %q (%s: %s); want completed (a healthy slow generation is not a stall)", res.Status, res.FailureMode, res.Error)
	}
	if res.WorkResult != "passed" {
		t.Fatalf("WorkResult = %q; want passed from the slow generation", res.WorkResult)
	}
	if provider.resumes.Load() != 0 {
		t.Fatalf("resumes = %d; want 0 (no stall retry for a healthy generation)", provider.resumes.Load())
	}
	if res.TurnContinuations != nil && res.TurnContinuations.Retried != 0 {
		t.Fatalf("TurnContinuations = %+v; want no recorded stall retry", res.TurnContinuations)
	}
}

// TestRun_StallDetectorDefaultsToDisabled pins the opt-in: with no
// explicit stall window the detector stays disarmed, so a post-tool
// silence ends at the idle watchdog exactly as before — never as a
// provider-error stall, and never with a resume.
func TestRun_StallDetectorDefaultsToDisabled(t *testing.T) {
	provider := &stallScriptProvider{t: t}
	res, _ := runScriptedSession(t, scriptedSession{
		workType:   WorkTypeQAStr,
		repository: followUpRepository,
		pulls:      map[int]string{7: pullAtSessionCommit},
		// No providerStallTimeout: the detector stays disarmed.
		idleTimeout: 300 * time.Millisecond,
		provider: func(base agent.HarnessProvider) agent.Provider {
			provider.HarnessProvider = base
			return provider
		},
		turns: []verdictScriptTurn{},
	})
	if res.Status != "failed" || res.FailureMode != FailureNoProgress {
		t.Fatalf("Status = %q, FailureMode = %q; want failed/%s (an opted-out stall still ends at the idle watchdog)", res.Status, res.FailureMode, FailureNoProgress)
	}
	if provider.resumes.Load() != 0 {
		t.Fatalf("resumes = %d; want 0 (the disabled detector never resumes)", provider.resumes.Load())
	}
}

// TestRun_ProviderErrorThenSilenceStaysNoProgressByDefault pins the default
// classification: with the detector off, a turn that reported a provider
// error and then went silent (a harness that began its own retry and hung)
// ends at the idle watchdog as FailureNoProgress, exactly as before the
// detector existed. Only a stall the retry rail gave up on reads as a
// provider error.
func TestRun_ProviderErrorThenSilenceStaysNoProgressByDefault(t *testing.T) {
	res, _ := runScriptedSession(t, scriptedSession{
		workType:    WorkTypeQAStr,
		repository:  followUpRepository,
		pulls:       map[int]string{7: pullAtSessionCommit},
		idleTimeout: 300 * time.Millisecond,
		turns: []verdictScriptTurn{
			{toolCalls: 1, providerError: "upstream 503 service unavailable", hang: true},
		},
	})
	if res.Status != "failed" || res.FailureMode != FailureNoProgress {
		t.Fatalf("Status = %q, FailureMode = %q (%s); want failed/%s (the idle cut-off owns a silence the detector did not flag)", res.Status, res.FailureMode, res.Error, FailureNoProgress)
	}
}

// startedHandle is an agent.Handle over a caller-filled events channel that
// reports when the consumer first reads it.
type startedHandle struct {
	events  chan agent.Event
	started chan struct{}
	once    sync.Once
}

func newStartedHandle(evs ...agent.Event) *startedHandle {
	h := &startedHandle{events: make(chan agent.Event, 8), started: make(chan struct{})}
	for _, ev := range evs {
		h.events <- ev
	}
	return h
}

func (h *startedHandle) SessionID() string { return "" }
func (h *startedHandle) Events() <-chan agent.Event {
	h.once.Do(func() { close(h.started) })
	return h.events
}
func (h *startedHandle) Inject(context.Context, string) error { return nil }
func (h *startedHandle) Stop(context.Context) error           { return nil }

// drainWithoutStallDetector runs a follow-up drain on h until ctx ends.
func drainWithoutStallDetector(ctx context.Context, t *testing.T, r *Runner, h *startedHandle, done chan<- struct{}) {
	defer close(done)
	_, _ = r.consumeEventsWithoutStallDetector(ctx, h, t.TempDir(), QueuedWork{QueuedWork: queuedWorkBase("STALL-TAIL")}, nil, NewBudgetEnforcer(nil, time.Now()), noopSink{}, nil, nil)
}

// TestConsumeEvents_TailDrainLeavesOtherSessionsArmed pins that disarming
// the detector for a follow-up drain is per call: Runner is shared across
// concurrent sessions, so one session's tail drain must neither disarm
// another session's first turn while it runs nor lose the configured
// window when overlapping drains finish out of order.
func TestConsumeEvents_TailDrainLeavesOtherSessionsArmed(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t) // Its server listens on a socket, so it stays outside the simulated time.
	synctest.Test(t, func(t *testing.T) {
		r.idleTimeout = 5 * time.Second
		r.providerStallTimeout = 50 * time.Millisecond
		postToolHang := func() *startedHandle {
			return newStartedHandle(
				agent.ToolUseEvent{ToolName: "bash", ToolUseID: "call-1"},
				agent.ToolResultEvent{ToolName: "bash", ToolUseID: "call-1", Content: "ok"},
			)
		}
		firstTurn := func(key string) streamObservation {
			ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
			defer cancel()
			obs, _ := r.consumeEvents(ctx, postToolHang(), t.TempDir(), QueuedWork{QueuedWork: queuedWorkBase(key)}, nil, NewBudgetEnforcer(nil, time.Now()), noopSink{}, nil, nil)
			return obs
		}

		// Two follow-up drains overlap; the first one started ends first.
		a, b := newStartedHandle(), newStartedHandle()
		actx, acancel := context.WithCancel(context.Background())
		bctx, bcancel := context.WithCancel(context.Background())
		adone, bdone := make(chan struct{}), make(chan struct{})
		go drainWithoutStallDetector(actx, t, r, a, adone)
		<-a.started
		go drainWithoutStallDetector(bctx, t, r, b, bdone)
		<-b.started

		// While both drains run, another session's first turn stays armed.
		if obs := firstTurn("STALL-CONCURRENT"); !obs.providerStall {
			t.Fatalf("providerStall = false (noProgress = %v); want a post-tool hang flagged while another session drains a follow-up", obs.noProgress)
		}
		acancel()
		<-adone
		bcancel()
		<-bdone

		// After both drains, a later session's first turn is still armed.
		if obs := firstTurn("STALL-AFTER"); !obs.providerStall {
			t.Fatalf("providerStall = false (noProgress = %v); want the configured window to survive overlapping follow-up drains", obs.noProgress)
		}
	})
}

// TestConsumeEvents_StreamProgressDisarmsStallDetector pins the liveness
// signal: a stream-progress event after the tool result — a streaming
// delta arriving from the model endpoint — disarms the stall window the
// same way model output does. A healthy long generation whose harnesses
// report deltas while it streams (pi message deltas, codex item deltas,
// stream-json partial frames) stays alive past the window end; a hung
// request emits no deltas and still trips it. The time is simulated, as in
// TestConsumeEvents_ModelOutputAfterToolResultDisarmsStallDetector.
func TestConsumeEvents_StreamProgressDisarmsStallDetector(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t) // Its server listens on a socket, so it stays outside the simulated time.
	synctest.Test(t, func(t *testing.T) {
		r.idleTimeout = 10 * time.Second
		r.providerStallTimeout = 100 * time.Millisecond

		events := make(chan agent.Event, 8)
		handle := &fakeHandle{events: events}
		wpath := t.TempDir()
		qw := QueuedWork{QueuedWork: queuedWorkBase("STALL-5")}

		type consumeResult struct {
			obs streamObservation
			err error
		}
		done := make(chan consumeResult, 1)
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		go func() {
			enforcer := NewBudgetEnforcer(nil, time.Now())
			obs, err := r.consumeEvents(ctx, handle, wpath, qw, nil, enforcer, noopSink{}, nil, nil)
			done <- consumeResult{obs: obs, err: err}
		}()

		// The tool call runs, then its result arms the window.
		events <- agent.ToolUseEvent{ToolName: "bash", ToolUseID: "slow-1"}
		events <- agent.ToolResultEvent{ToolName: "bash", ToolUseID: "slow-1", Content: "ok"}

		// A streaming delta arrives inside the window and disarms the
		// detector; the turn then stays silent past the window end — a live
		// generation still forming its answer — without flagging.
		time.Sleep(20 * time.Millisecond)
		events <- agent.StreamProgressEvent()
		time.Sleep(200 * time.Millisecond)
		select {
		case res := <-done:
			t.Fatalf("consumeEvents returned early: err = %v, providerStall = %v; want stream progress to disarm the detector", res.err, res.obs.providerStall)
		default:
		}

		events <- agent.ResultEvent{Success: true}
		var res consumeResult
		select {
		case res = <-done:
		case <-time.After(testlimit.Hang):
			t.Fatal("consumeEvents did not return after the terminal event")
		}
		if res.err != nil {
			t.Fatalf("consumeEvents: %v; want nil (stream progress after the tool result must disarm the detector)", res.err)
		}
		if res.obs.providerStall {
			t.Fatalf("obs.providerStall = true; want false (deltas are arriving; the request is alive)")
		}
	})
}

// TestConsumeEvents_StreamProgressKeepsSlowGenerationAlive is the
// end-to-end shape the follow-up scope asks for: a healthy generation
// that reports ONLY stream-progress ticks while it streams — no
// assistant text until the finished answer — completes with no stall
// retry. The ticks arrive once per stall window, as real streaming
// deltas do; the finished text lands after several windows of
// progress-only silence. It drives the PRODUCTION entry point
// (Runner.Run).
func TestConsumeEvents_StreamProgressKeepsSlowGenerationAlive(t *testing.T) {
	clock := newStallClock()
	provider := &progressTickProvider{t: t, clock: clock}
	res, _ := runScriptedSession(t, scriptedSession{
		workType:             WorkTypeQAStr,
		repository:           followUpRepository,
		pulls:                map[int]string{7: pullAtSessionCommit},
		providerStallTimeout: stallWindow,
		idleClock:            clock,
		providerStallRetries: 2,
		idleTimeout:          30 * time.Second,
		provider: func(base agent.HarnessProvider) agent.Provider {
			provider.HarnessProvider = base
			return provider
		},
		turns: []verdictScriptTurn{},
	})
	if res.Status != "completed" {
		t.Fatalf("Status = %q (%s: %s); want completed (streaming deltas prove the generation is alive)", res.Status, res.FailureMode, res.Error)
	}
	if res.WorkResult != "passed" {
		t.Fatalf("WorkResult = %q; want passed from the slow generation", res.WorkResult)
	}
	if provider.resumes.Load() != 0 {
		t.Fatalf("resumes = %d; want 0 (no stall retry for a live generation)", provider.resumes.Load())
	}
	if res.TurnContinuations != nil && res.TurnContinuations.Retried != 0 {
		t.Fatalf("TurnContinuations = %+v; want no recorded stall retry", res.TurnContinuations)
	}
}

// progressTickProvider replays a healthy generation that reports only
// stream-progress ticks while it streams: the first turn answers its
// tool result with a tick per stall window, then the finished text after
// several windows of progress-only silence — the real streaming shape
// (deltas arrive, the complete message lands once). Resumed turns answer
// at once; the test asserts the FIRST turn is never aborted.
type progressTickProvider struct {
	agent.HarnessProvider
	t       *testing.T
	clock   stallClock
	resumes atomic.Int32
}

func (p *progressTickProvider) Spawn(_ context.Context, _ agent.Spec) (agent.Handle, error) {
	h := &progressTickHandle{events: make(chan agent.Event, 64)}
	h.events <- agent.InitEvent{SessionID: "progress-tick-session"}
	h.events <- agent.ToolUseEvent{ToolName: "bash", ToolUseID: "call-1", Input: map[string]any{"command": "go test ./..."}}
	h.events <- agent.ToolResultEvent{ToolName: "bash", ToolUseID: "call-1", Content: "ok"}
	testlimit.Beside(p.t, func() {
		p.clock.answer(p.t, h.events, agent.StreamProgressEvent())
		for range 4 {
			p.clock.stream(p.t, h.events, agent.StreamProgressEvent())
		}
		h.events <- agent.AssistantTextEvent{Text: "Done.\nWORK_RESULT: passed"}
		h.events <- agent.ResultEvent{Success: true, Message: "Done.\nWORK_RESULT: passed"}
	})
	return h, nil
}

func (p *progressTickProvider) Resume(_ context.Context, sessionID string, _ agent.Spec) (agent.Handle, error) {
	if sessionID == "" {
		return nil, agent.ErrSessionNotFound
	}
	p.resumes.Add(1)
	h := &progressTickHandle{events: make(chan agent.Event, 64)}
	h.events <- agent.InitEvent{SessionID: "progress-tick-session"}
	h.events <- agent.AssistantTextEvent{Text: "Done.\nWORK_RESULT: passed"}
	h.events <- agent.ResultEvent{Success: true, Message: "Done.\nWORK_RESULT: passed"}
	return h, nil
}

type progressTickHandle struct {
	events chan agent.Event
}

func (h *progressTickHandle) SessionID() string          { return "progress-tick-session" }
func (h *progressTickHandle) Events() <-chan agent.Event { return h.events }
func (h *progressTickHandle) Inject(_ context.Context, _ string) error {
	return agent.ErrUnsupported
}

func (h *progressTickHandle) Stop(_ context.Context) error { return nil }
