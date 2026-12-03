package antigravity

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/RenseiAI/donmai/agent"
)

// sessionLaunches drives the provider calls a runner makes for one session:
// the turn (Spawn, drained to its end), the end-of-session steering
// fallback (Stop, then Resume with the steering text) and one later message
// to the idle session (Resume again). It returns how often the program was
// started, the program session id and each Resume's error.
func sessionLaunches(t *testing.T, f *fixture, script string) (int, string, []error) {
	t.Helper()
	runs := filepath.Join(t.TempDir(), "runs")
	specFor := func(prompt string) agent.Spec {
		s := f.spec(script, prompt)
		s.Env[stubRunsEnv] = runs
		return s
	}
	h := f.spawn(specFor("say turn"))
	drain(t, h)
	sid := h.SessionID()
	if sid == "" {
		t.Fatal("no session id")
	}
	var errs []error
	var live agent.Handle = h
	for _, text := range []string{"say steering", "say later message"} {
		if err := live.Stop(injectCtx(t)); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		next, err := resume(t, f, sid, specFor(text))
		errs = append(errs, err)
		if err == nil {
			drain(t, next)
			live = next
		}
	}
	return runCount(t, runs), sid, errs
}

// TestResume_RefusalRememberedForTheSession: a program whose initialize
// answer advertised neither session/resume nor session/load is started once
// for a session's turn, its end-of-session steering and a later message;
// each resume is refused with the error a launch that asks returns
// (agent.ErrUnsupported under agent.ErrSpawnFailed). A program that
// advertises reopening is started for every resume, as before. A provider
// that has not seen the session starts the program and asks.
func TestResume_RefusalRememberedForTheSession(t *testing.T) {
	t.Parallel()
	t.Run("neither advertised", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, nil)
		launches, sid, errs := sessionLaunches(t, f, "")
		if launches != 1 {
			t.Fatalf("the program was started %d times, want 1", launches)
		}
		// The same session on a provider that never saw it: the program is
		// started, answers initialize, and is asked nothing more.
		fresh, err := New(Options{ClientInfo: testClient, BinaryPath: f.program, StopGrace: f.provider.stopGrace})
		if err != nil {
			t.Fatal(err)
		}
		runs := filepath.Join(t.TempDir(), "runs")
		spec := f.spec("", "say asked")
		spec.Env[stubRunsEnv] = runs
		_, asked := fresh.Resume(injectCtx(t), sid, spec)
		if n := runCount(t, runs); n != 1 {
			t.Fatalf("a provider without the session started the program %d times, want 1", n)
		}
		if m := f.readReport().Methods; !slices.Equal(m, []string{"initialize"}) {
			t.Fatalf("methods = %v, want initialize only", m)
		}
		for i, err := range append(errs, asked) {
			if !errors.Is(err, agent.ErrUnsupported) || !errors.Is(err, agent.ErrSpawnFailed) || err.Error() != asked.Error() {
				t.Fatalf("resume %d = %v, want %v", i, err, asked)
			}
		}
	})
	for _, script := range []string{"resume", "load"} {
		t.Run(script, func(t *testing.T) {
			t.Parallel()
			launches, _, errs := sessionLaunches(t, newFixture(t, nil), script)
			for i, err := range errs {
				if err != nil {
					t.Fatalf("resume %d: %v", i, err)
				}
			}
			if launches != 3 {
				t.Fatalf("the program was started %d times, want 3", launches)
			}
		})
	}
}

// TestResume_RefusalRememberedOnAProviderThatAsked: a provider that did not
// open the session starts the program to ask, once; when the answer
// advertises neither method, its next Resume of that session returns the
// same refusal without starting the program again.
func TestResume_RefusalRememberedOnAProviderThatAsked(t *testing.T) {
	t.Parallel()
	f, sid := resumeFixture(t, "", "say stored")
	fresh, err := New(Options{ClientInfo: testClient, BinaryPath: f.program, StopGrace: f.provider.stopGrace})
	if err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(t.TempDir(), "runs")
	spec := f.spec("", "say asked")
	spec.Env[stubRunsEnv] = runs
	_, first := fresh.Resume(injectCtx(t), sid, spec)
	if !errors.Is(first, agent.ErrUnsupported) || !errors.Is(first, agent.ErrSpawnFailed) {
		t.Fatalf("first Resume = %v, want ErrUnsupported under ErrSpawnFailed", first)
	}
	if n := runCount(t, runs); n != 1 {
		t.Fatalf("the first Resume started the program %d times, want 1", n)
	}
	_, second := fresh.Resume(injectCtx(t), sid, spec)
	if second == nil || second.Error() != first.Error() {
		t.Fatalf("second Resume = %v, want %v", second, first)
	}
	if n := runCount(t, runs); n != 1 {
		t.Fatalf("the program was started %d times across both Resumes, want 1", n)
	}
}

// TestNoReopenMemory_Bounded: the memory keeps at most
// maxRememberedNoReopen ids and forgets the oldest first.
func TestNoReopenMemory_Bounded(t *testing.T) {
	t.Parallel()
	var m noReopenMemory
	m.remember("")
	for i := range maxRememberedNoReopen + 1 {
		m.remember(fmt.Sprint("session-", i))
		m.remember(fmt.Sprint("session-", i))
	}
	if m.known("session-0") || m.known("") {
		t.Fatal("the oldest id was not forgotten, or an empty id was kept")
	}
	if !m.known("session-1") || !m.known(fmt.Sprint("session-", maxRememberedNoReopen)) {
		t.Fatal("an id within the bound was forgotten")
	}
	if len(m.ids) != maxRememberedNoReopen || len(m.order) != maxRememberedNoReopen {
		t.Fatalf("remembered %d ids (%d in order), want %d", len(m.ids), len(m.order), maxRememberedNoReopen)
	}
}
