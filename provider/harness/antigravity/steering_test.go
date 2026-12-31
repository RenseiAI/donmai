package antigravity

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/agent/conformance"
)

// Tests named TestSteeringStubOrder_ rely on the order in which the stub
// agent answers a steering prompt and its turn. That order is unproven
// against the real program; the first live session will capture it.

// hasText reports whether an assistant message in evs contains s.
func hasText(evs []agent.Event, s string) bool {
	for _, ev := range evs {
		if a, ok := ev.(agent.AssistantTextEvent); ok && strings.Contains(a.Text, s) {
			return true
		}
	}
	return false
}

func injectCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	t.Cleanup(cancel)
	return ctx
}

// TestSteeringStubOrder_MessageSteersTheRunningTurn: a message injected while the
// turn runs is sent as a second session/prompt, joins that turn, and the
// session still ends with one terminal event.
func TestSteeringStubOrder_MessageSteersTheRunningTurn(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	h := f.spawn(f.spec("", "hold first"))
	waitFor(t, func() bool { return f.readReport().Prompts == 1 })
	if err := h.Inject(injectCtx(t), "second"); err != nil {
		t.Fatalf("Inject during the turn: %v", err)
	}
	evs := drain(t, h)
	if !hasText(evs, "steered: second") {
		t.Fatalf("the steering message never reached the turn; kinds %v", kinds(evs))
	}
	if term := terminalOf(t, evs); !term.Success {
		t.Fatalf("terminal = %+v", term)
	}
	if err := conformance.CheckEventContract(evs); err != nil {
		t.Fatal(err)
	}
	r := f.readReport()
	if r.Prompts != 1 || r.Steers != 1 {
		t.Fatalf("prompts=%d steers=%d, want one turn steered once", r.Prompts, r.Steers)
	}
}

// TestSteeringStubOrder_MessageBeforeTheTurnWaitsForIt: a message injected before
// the turn has started waits for it and steers it.
func TestSteeringStubOrder_MessageBeforeTheTurnWaitsForIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	h := f.spawn(f.spec("", "hold first"))
	if err := h.Inject(injectCtx(t), "early"); err != nil {
		t.Fatalf("Inject before the turn: %v", err)
	}
	if evs := drain(t, h); !hasText(evs, "steered: early") {
		t.Fatalf("early message lost; kinds %v", kinds(evs))
	}
}

// TestSteeringStubOrder_UndeliveredIsReported: every way a message can fail to join
// the turn is an error, never a silent nil. A refused message is the
// program's error; a message sent but answered after the turn is
// ErrDeliveryUnknown, never ErrNoTurnRunning, since it reached the program.
func TestSteeringStubOrder_UndeliveredIsReported(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		script      string
		wantUnknown bool
	}{
		{script: "steer-refuse", wantUnknown: false},
		{script: "steer-late", wantUnknown: true},
	} {
		t.Run(tc.script, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			h := f.spawn(f.spec(tc.script, "hold first"))
			waitFor(t, func() bool { return f.readReport().Prompts == 1 })
			err := h.Inject(injectCtx(t), "second")
			if err == nil {
				t.Fatal("Inject returned nil for a message the turn did not take")
			}
			if errors.Is(err, agent.ErrNoTurnRunning) {
				t.Fatalf("Inject error %v: a message the program received is reported as never sent", err)
			}
			if got := errors.Is(err, agent.ErrDeliveryUnknown); got != tc.wantUnknown {
				t.Fatalf("Inject error %v: ErrDeliveryUnknown=%v, want %v", err, got, tc.wantUnknown)
			}
			evs := drain(t, h)
			if hasText(evs, "steered:") {
				t.Fatal("a message reported undelivered shows in the turn")
			}
			if err := conformance.CheckEventContract(evs); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestSteering_IdleSessionTakesNoMessage: once the turn has ended the
// handle sends nothing and says so with ErrNoTurnRunning (and
// ErrUnsupported, so a caller wakes the session by Resume instead).
func TestSteering_IdleSessionTakesNoMessage(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	h := f.spawn(f.spec("", "say done"))
	drain(t, h)
	err := h.Inject(injectCtx(t), "after the end")
	if !errors.Is(err, agent.ErrNoTurnRunning) || !errors.Is(err, agent.ErrUnsupported) {
		t.Fatalf("Inject on an idle session = %v, want ErrNoTurnRunning and ErrUnsupported", err)
	}
	if r := f.readReport(); r.Prompts != 1 || r.Steers != 0 {
		t.Fatalf("prompts=%d steers=%d: an idle session must not be prompted", r.Prompts, r.Steers)
	}
}

// TestSteeringStubOrder_StopDuringSteer: Stop while a steering prompt is unanswered
// still cancels, waits for the turn to end, and the message is reported.
func TestSteeringStubOrder_StopDuringSteer(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	h := f.spawn(f.spec("steer-hang", "hold first"))
	waitFor(t, func() bool { return f.readReport().Prompts == 1 })
	injected := make(chan error, 1)
	ictx := injectCtx(t)
	go func() { injected <- h.Inject(ictx, "second") }()
	waitFor(t, func() bool { return f.readReport().Steers == 1 })
	if err := h.Stop(injectCtx(t)); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case <-h.done:
	default:
		t.Fatal("Stop returned before the session ended")
	}
	if err := <-injected; !errors.Is(err, agent.ErrDeliveryUnknown) {
		t.Fatalf("Inject during Stop = %v, want ErrDeliveryUnknown: the message was sent", err)
	}
	evs := drain(t, h)
	if term := terminalOf(t, evs); term.Success {
		t.Fatalf("terminal = %+v", term)
	}
	if err := conformance.CheckEventContract(evs); err != nil {
		t.Fatal(err)
	}
	if f.readReport().Cancels == 0 {
		t.Fatal("session/cancel never sent")
	}
}

// TestSteeringStubOrder_MessageArrivingAsTheTurnEnds races a message against the
// end of a turn. Whichever wins, the message joined the turn (nil, and the
// program ran it once), was never sent (ErrNoTurnRunning, and the program
// never ran it), or was sent without confirmation (ErrDeliveryUnknown); the
// session still ends with exactly one terminal event.
func TestSteeringStubOrder_MessageArrivingAsTheTurnEnds(t *testing.T) {
	t.Parallel()
	for i := 0; i < 4; i++ {
		f := newFixture(t, nil)
		h := f.spawn(f.spec("", "say quick"))
		var wg sync.WaitGroup
		var err error
		ictx := injectCtx(t)
		wg.Add(1)
		go func() {
			defer wg.Done()
			err = h.Inject(ictx, "racer")
		}()
		evs := drain(t, h)
		wg.Wait()
		ran := countOf(f.readReport().Ran, "racer")
		switch {
		case err == nil && ran != 1:
			t.Fatalf("Inject returned nil but the program ran the message %d times", ran)
		case errors.Is(err, agent.ErrNoTurnRunning) && ran != 0:
			t.Fatalf("Inject reported the message never sent, but the program ran it %d times", ran)
		case err != nil && !errors.Is(err, agent.ErrNoTurnRunning) && !errors.Is(err, agent.ErrDeliveryUnknown):
			t.Fatalf("Inject = %v, want nil, ErrNoTurnRunning or ErrDeliveryUnknown", err)
		}
		if cerr := conformance.CheckEventContract(evs); cerr != nil {
			t.Fatal(cerr)
		}
	}
}

// resumeFixture runs one session with script and prompt to its end and
// returns the fixture and the program session id it announced.
func resumeFixture(t *testing.T, script, prompt string) (*fixture, string) {
	t.Helper()
	f := newFixture(t, nil)
	h := f.spawn(f.spec(script, prompt))
	drain(t, h)
	if h.SessionID() == "" {
		t.Fatal("no session id")
	}
	return f, h.SessionID()
}

func resume(t *testing.T, f *fixture, sid string, spec agent.Spec) (*Handle, error) {
	t.Helper()
	h, err := f.provider.Resume(injectCtx(t), sid, spec)
	if err != nil {
		return nil, err
	}
	ah := h.(*Handle)
	t.Cleanup(func() { _ = ah.Stop(context.Background()) })
	return ah, nil
}

// TestResume_ReopensTheStoredSession: Resume reopens the program session
// with the method initialize advertised (session/resume first), never with
// session/new, and the program continues that session's history. History
// that session/load replays is not projected as events of the new turn.
func TestResume_ReopensTheStoredSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ script, method string }{
		{"resume", "session/resume"},
		{"load", "session/load"},
		{"resume,load", "session/resume"},
	} {
		t.Run(tc.script, func(t *testing.T) {
			t.Parallel()
			f, sid := resumeFixture(t, tc.script, "say remembered-line")
			h, err := resume(t, f, sid, f.spec(tc.script, "recall"))
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			evs := drain(t, h)
			if !hasText(evs, "history: say remembered-line") {
				t.Fatalf("the resumed session lost its history; kinds %v", kinds(evs))
			}
			if hasText(evs, "replayed:") {
				t.Fatal("replayed history surfaced as events of the new turn")
			}
			if init, ok := evs[0].(agent.InitEvent); !ok || init.SessionID != sid || h.SessionID() != sid {
				t.Fatalf("resumed session id = %q (init %v), want %q", h.SessionID(), evs[0], sid)
			}
			if err := conformance.CheckEventContract(evs); err != nil {
				t.Fatal(err)
			}
			r := f.readReport()
			if !slices.Contains(r.Methods, tc.method) || slices.Contains(r.Methods, "session/new") {
				t.Fatalf("methods = %v, want %s and no session/new", r.Methods, tc.method)
			}
		})
	}
}

// TestResume_NeitherAdvertisedIsUnsupported: a program that advertises
// neither method gets no new session in place of the old one. The resume
// runs on a provider that did not open the session, so the program is
// started and asked (TestResume_RefusalRememberedForTheSession covers the
// provider that did).
func TestResume_NeitherAdvertisedIsUnsupported(t *testing.T) {
	t.Parallel()
	f, sid := resumeFixture(t, "", "say x")
	fresh, err := New(Options{ClientInfo: testClient, BinaryPath: f.program, StopGrace: f.provider.stopGrace})
	if err != nil {
		t.Fatal(err)
	}
	f.provider = fresh
	_, err = resume(t, f, sid, f.spec("", "recall"))
	if !errors.Is(err, agent.ErrUnsupported) {
		t.Fatalf("Resume = %v, want ErrUnsupported", err)
	}
	if r := f.readReport(); slices.Contains(r.Methods, "session/new") || r.Prompts != 0 {
		t.Fatalf("methods = %v prompts = %d: a new session was started in place of the resume", r.Methods, r.Prompts)
	}
}

// TestResume_UnknownSession: an id the program does not know is
// ErrSessionNotFound, and nothing is prompted.
func TestResume_UnknownSession(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	_, err := resume(t, f, "never-seen", f.spec("resume", "recall"))
	if !errors.Is(err, agent.ErrSessionNotFound) {
		t.Fatalf("Resume = %v, want ErrSessionNotFound", err)
	}
	if r := f.readReport(); r.Prompts != 0 || slices.Contains(r.Methods, "session/new") {
		t.Fatalf("report = %+v", r)
	}
}

// TestResume_RacesTheOldSession: stopping the old session while the new one
// resumes keeps the two apart: each ends with its own one terminal event,
// and nothing of the old turn appears in the new one.
func TestResume_RacesTheOldSession(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	old := f.spawn(f.spec("resume", "hold old-turn"))
	waitFor(t, func() bool { return f.readReport().Prompts == 1 })
	sid := old.SessionID()
	var wg sync.WaitGroup
	sctx := injectCtx(t)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = old.Stop(sctx)
	}()
	h, err := resume(t, f, sid, f.spec("resume", "recall"))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	evs := drain(t, h)
	wg.Wait()
	oldEvs := drain(t, old)
	for _, ev := range evs {
		if a, ok := ev.(agent.AssistantTextEvent); ok && a.Text == "old-turn" {
			t.Fatal("the old turn's output surfaced in the resumed session")
		}
	}
	for name, e := range map[string][]agent.Event{"old": oldEvs, "resumed": evs} {
		if err := conformance.CheckEventContract(e); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// TestSteeringStubOrder_ConformanceTiers: the shared suite certifies live delivery
// over the declared channel and resume on a fresh adapter instance.
func TestSteeringStubOrder_ConformanceTiers(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	// The suite asks for the prompt of the event contract first. The second is
	// the one of the session it steers, and only that turn has to stay open.
	var prompts atomic.Int32
	report, err := conformance.Run(context.Background(), conformance.Subject{
		Provider: f.provider,
		BaseSpec: f.spec("resume", "unused"),
		EchoPrompt: func(nonce string) string {
			if prompts.Add(1) == 2 {
				return "hold " + nonce
			}
			return "show " + nonce
		},
		ProbeTimeout: testTimeout,
		ResumeProvider: func(context.Context) (agent.HarnessProvider, error) {
			return New(Options{ClientInfo: testClient, BinaryPath: f.program, StopGrace: f.provider.stopGrace})
		},
	})
	if err != nil {
		t.Fatalf("conformance.Run: %v", err)
	}
	for _, tr := range report.TierResults {
		switch tr.Tier {
		case conformance.TierEventContract, conformance.TierLiveNotice, conformance.TierResume:
			if !tr.Earned {
				t.Errorf("%s tier not earned: %s", tr.Tier, tr.Reason)
			}
		}
	}
}

func countOf(list []string, s string) int {
	n := 0
	for _, v := range list {
		if v == s {
			n++
		}
	}
	return n
}

// TestSteeringStubOrder_ExactlyOnceUnderEveryProgramBehaviour: a caller that follows
// Inject's contract (wake the session by Resume with the same text only
// after ErrNoTurnRunning, never after ErrDeliveryUnknown) gets the message
// run exactly once, whichever way the program treats a second
// session/prompt.
func TestSteeringStubOrder_ExactlyOnceUnderEveryProgramBehaviour(t *testing.T) {
	t.Parallel()
	const msg = "payload-once"
	for _, tc := range []struct {
		name, script, prompt string
		idle, rejected       bool
		want                 error
	}{
		{name: "folded and confirmed in the turn", script: "resume", prompt: "hold first"},
		{name: "folded but the turn answered first", script: "resume,steer-fold-late", prompt: "hold first", want: agent.ErrDeliveryUnknown},
		{name: "queued as the next turn", script: "resume,steer-queue", prompt: "hold first", want: agent.ErrDeliveryUnknown},
		{name: "idle session", script: "resume", prompt: "say done", idle: true, want: agent.ErrNoTurnRunning},
		{name: "rejected", script: "resume,steer-refuse", prompt: "hold first", rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			h := f.spawn(f.spec(tc.script, tc.prompt))
			if tc.idle {
				drain(t, h)
			} else {
				waitFor(t, func() bool { return f.readReport().Prompts == 1 })
			}
			err := h.Inject(injectCtx(t), msg)
			drain(t, h)
			if tc.rejected {
				// The program refused it: reported, never run, never sent
				// again (not ErrNoTurnRunning).
				if err == nil || errors.Is(err, agent.ErrNoTurnRunning) || errors.Is(err, agent.ErrDeliveryUnknown) {
					t.Fatalf("Inject = %v, want the program's refusal", err)
				}
				if ran := countOf(f.readReport().Ran, msg); ran != 0 {
					t.Fatalf("a refused message ran %d times", ran)
				}
				return
			}
			ran := countOf(f.readReport().Ran, msg)
			if errors.Is(err, agent.ErrNoTurnRunning) {
				// The documented fallback: wake the session with the text.
				rh, rerr := resume(t, f, h.SessionID(), f.spec(tc.script, msg))
				if rerr != nil {
					t.Fatalf("Resume: %v", rerr)
				}
				drain(t, rh)
				ran += countOf(f.readReport().Ran, msg)
			}
			if ran != 1 {
				t.Fatalf("the program ran the message %d times, want exactly once (Inject = %v)", ran, err)
			}
			if (tc.want == nil && err != nil) || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("Inject = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestSteeringStubOrder_UnconfirmedMessageIsCancelled: when the turn ends before the
// program answers a steering prompt, session/cancel is sent before the
// program is shut down.
func TestSteeringStubOrder_UnconfirmedMessageIsCancelled(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	h := f.spawn(f.spec("steer-queue", "hold first"))
	waitFor(t, func() bool { return f.readReport().Prompts == 1 })
	if err := h.Inject(injectCtx(t), "second"); !errors.Is(err, agent.ErrDeliveryUnknown) {
		t.Fatalf("Inject = %v, want ErrDeliveryUnknown", err)
	}
	drain(t, h)
	if f.readReport().Cancels == 0 {
		t.Fatal("no session/cancel was sent for the unconfirmed message")
	}
}

// TestSteeringStubOrder_ContextEndsAfterTheMessageWasSent: a caller that stops
// waiting after the message reached the program gets ErrDeliveryUnknown,
// not a bare context error.
func TestSteeringStubOrder_ContextEndsAfterTheMessageWasSent(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	h := f.spawn(f.spec("steer-hang", "hold first"))
	waitFor(t, func() bool { return f.readReport().Prompts == 1 })
	ctx, cancel := context.WithCancel(context.Background())
	injected := make(chan error, 1)
	go func() { injected <- h.Inject(ctx, "second") }()
	waitFor(t, func() bool { return f.readReport().Steers == 1 })
	cancel()
	err := <-injected
	if !errors.Is(err, agent.ErrDeliveryUnknown) || !errors.Is(err, context.Canceled) {
		t.Fatalf("Inject = %v, want ErrDeliveryUnknown wrapping the context's error", err)
	}
	_ = h.Stop(injectCtx(t))
	drain(t, h)
}

// TestResume_BlankSessionID: Resume with no session id fails without
// launching the program, so it can never start a new session in its place.
func TestResume_BlankSessionID(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	_, err := resume(t, f, "", f.spec("resume", "recall"))
	if !errors.Is(err, agent.ErrSessionNotFound) {
		t.Fatalf("Resume(\"\") = %v, want ErrSessionNotFound", err)
	}
	if _, serr := os.Stat(f.report); serr == nil {
		if r := f.readReport(); len(r.Methods) > 0 {
			t.Fatalf("a blank resume reached the program: methods %v", r.Methods)
		}
	}
}

// TestResume_SignInRequired: a program that needs a sign-in to reopen the
// session reports the sign-in condition; the adapter neither authenticates
// nor starts another session.
func TestResume_SignInRequired(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	spec := f.spec("resume,auth", "recall")
	spec.AuthMode = agent.AuthHostSession
	_, err := resume(t, f, "stored-session", spec)
	if !errors.Is(err, agent.ErrNotAuthenticated) || !IsCondition(err, ConditionSignInRequired) {
		t.Fatalf("Resume = %v, want the sign-in condition", err)
	}
	r := f.readReport()
	if len(r.Authenticate) != 0 || r.Prompts != 0 || slices.Contains(r.Methods, "session/new") {
		t.Fatalf("authenticate %v prompts %d methods %v", r.Authenticate, r.Prompts, r.Methods)
	}
}

// TestSteering_ChannelDeclaredUnstableAndApproximated: the steering channel
// is declared only as far as it is proven. The program's answer order is
// unproven against the real program, so the harness is marked unstable and
// the notice channel approximated, never adaptation-verified.
func TestSteering_ChannelDeclaredUnstableAndApproximated(t *testing.T) {
	t.Parallel()
	m := (&Provider{}).Manifest()
	if m.Caps.NoticeDelivery != agent.NoticeDeliveryACP || !m.Caps.SupportsMessageInjection {
		t.Fatalf("notice delivery = %q injection = %v", m.Caps.NoticeDelivery, m.Caps.SupportsMessageInjection)
	}
	if m.Caps.NoticeDeliveryEvidence != agent.NoticeDeliveryApproximated {
		t.Fatalf("notice delivery evidence = %q, want %q until a fixture of the real program exists",
			m.Caps.NoticeDeliveryEvidence, agent.NoticeDeliveryApproximated)
	}
	if m.Stability != agent.StabilityUnstable || m.Base().Stability != agent.StabilityUnstable {
		t.Fatalf("stability = %q (base %q), want %q", m.Stability, m.Base().Stability, agent.StabilityUnstable)
	}
}
