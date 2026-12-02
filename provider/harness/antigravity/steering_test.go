package antigravity

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/agent/conformance"
)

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

// TestSteering_MessageSteersTheRunningTurn: a message injected while the
// turn runs is sent as a second session/prompt, joins that turn, and the
// session still ends with one terminal event.
func TestSteering_MessageSteersTheRunningTurn(t *testing.T) {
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

// TestSteering_MessageBeforeTheTurnWaitsForIt: a message injected before
// the turn has started waits for it and steers it.
func TestSteering_MessageBeforeTheTurnWaitsForIt(t *testing.T) {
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

// TestSteering_UndeliveredIsReported: every way a message can fail to join
// the turn is an error, never a silent nil.
func TestSteering_UndeliveredIsReported(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		script     string
		wantNoTurn bool
	}{
		{script: "steer-refuse", wantNoTurn: false},
		{script: "steer-late", wantNoTurn: true},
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
			if got := errors.Is(err, agent.ErrNoTurnRunning); got != tc.wantNoTurn {
				t.Fatalf("Inject error %v: ErrNoTurnRunning=%v, want %v", err, got, tc.wantNoTurn)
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

// TestSteering_StopDuringSteer: Stop while a steering prompt is unanswered
// still cancels, waits for the turn to end, and the message is reported.
func TestSteering_StopDuringSteer(t *testing.T) {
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
	if err := <-injected; !errors.Is(err, agent.ErrNoTurnRunning) {
		t.Fatalf("Inject during Stop = %v, want ErrNoTurnRunning", err)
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

// TestSteering_MessageArrivingAsTheTurnEnds races a message against the
// end of a turn. Whichever wins, the message either joined the turn (nil
// and its text in the turn) or is reported (ErrNoTurnRunning); the session
// still ends with exactly one terminal event.
func TestSteering_MessageArrivingAsTheTurnEnds(t *testing.T) {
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
		switch {
		case err == nil && !hasText(evs, "racer"):
			t.Fatal("Inject returned nil but the message is not in the turn")
		case err != nil && !errors.Is(err, agent.ErrNoTurnRunning):
			t.Fatalf("Inject = %v, want nil or ErrNoTurnRunning", err)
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
// neither method gets no new session in place of the old one.
func TestResume_NeitherAdvertisedIsUnsupported(t *testing.T) {
	t.Parallel()
	f, sid := resumeFixture(t, "", "say x")
	_, err := resume(t, f, sid, f.spec("", "recall"))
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

// TestSteering_ConformanceTiers: the shared suite certifies live delivery
// over the declared channel and resume on a fresh adapter instance.
func TestSteering_ConformanceTiers(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	report, err := conformance.Run(context.Background(), conformance.Subject{
		Provider:     f.provider,
		BaseSpec:     f.spec("resume", "unused"),
		EchoPrompt:   func(nonce string) string { return "hold " + nonce },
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
