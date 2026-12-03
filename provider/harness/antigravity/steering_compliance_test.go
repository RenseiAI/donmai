package antigravity

import (
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// Invariants for steering and resume, in compliance_test.go's style. Each
// names the integration rule it holds.

// TestRule8_ResumeKeepsTheSignIn: a resume launches the program exactly as a
// spawn does. On host sign-in it never authenticates, never passes a key or
// a sign-in flag, and strips an ambient key; on an own key it names only the
// documented key method. Nothing chooses or changes the sign-in.
func TestRule8_ResumeKeepsTheSignIn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		script   string
		mode     agent.AuthMode
		env      map[string]string
		wantAuth []string
		wantKey  bool
	}{
		{name: "host sign-in", script: "resume", mode: agent.AuthHostSession},
		{name: "own key", script: "resume,auth", mode: agent.AuthBYOK, env: map[string]string{"GEMINI_API_KEY": "session-key"}, wantAuth: []string{ownKeyMethod}, wantKey: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, func(o *Options) {
				o.inherited = func() []string { return append(os.Environ(), "GEMINI_API_KEY=ambient", "GOOGLE_API_KEY=ambient") }
			})
			spec := func(prompt string) agent.Spec {
				s := f.spec(tc.script, prompt)
				s.AuthMode = tc.mode
				for k, v := range tc.env {
					s.Env[k] = v
				}
				return s
			}
			first := f.spawn(spec("say one"))
			drain(t, first)
			spawned := f.readReport()
			h, err := resume(t, f, first.SessionID(), spec("recall"))
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			drain(t, h)
			resumed := f.readReport()
			if !slices.Equal(resumed.Argv, spawned.Argv) {
				t.Errorf("resume argv %v differs from spawn argv %v", resumed.Argv, spawned.Argv)
			}
			for _, a := range resumed.Argv {
				if a == "--login" || a == "--gemini-dir" || a == "--app-data-dir" {
					t.Errorf("resume argv carries %s", a)
				}
			}
			if !slices.Equal(resumed.Authenticate, tc.wantAuth) {
				t.Errorf("resume authenticate = %v, want %v", resumed.Authenticate, tc.wantAuth)
			}
			if resumed.Env["GEMINI_API_KEY"] != tc.wantKey || resumed.Env["GOOGLE_API_KEY"] && !tc.wantKey {
				t.Errorf("resume key variables = %v", resumed.Env)
			}
			if resumed.Env["GEMINI_HOME"] || len(resumed.AgyPrefixed) > 0 {
				t.Errorf("resume moved the program's storage: %v %v", resumed.Env, resumed.AgyPrefixed)
			}
		})
	}
}

// TestRule8_ResumeNeverStartsAnotherSession: a resume either reopens the
// stored program session or fails; it never creates a new one in its
// place, whatever the program advertises.
func TestRule8_ResumeNeverStartsAnotherSession(t *testing.T) {
	t.Parallel()
	for _, script := range []string{"", "resume", "load"} {
		f := newFixture(t, nil)
		_, _ = resume(t, f, "stored-session", f.spec(script, "recall"))
		if r := f.readReport(); slices.Contains(r.Methods, "session/new") || r.Prompts != 0 {
			t.Errorf("script %q: methods %v prompts %d", script, r.Methods, r.Prompts)
		}
	}
}

// TestRule7_SteeringGoesOnlyToTheRootSession: a steering message reaches
// the program only under the session's own root session id. A steer aimed
// at any other session id (a sub-agent's, or one the program never named)
// is refused before anything is written, even while the root turn runs, and
// Inject uses the root. The wire is checked before any error, so a steer
// that leaks to another session fails here for that reason.
func TestRule7_SteeringGoesOnlyToTheRootSession(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	h := f.spawn(f.spec("", "hold first"))
	waitFor(t, func() bool { return f.readReport().Prompts == 1 })
	strayErr := h.proc.Steer(injectCtx(t), acp.PromptRequest{
		SessionID: "child-session-of-the-program",
		Prompt:    []acp.ContentBlock{acp.TextBlock("stray")},
	})
	injectErr := h.Inject(injectCtx(t), "second")
	drain(t, h)
	r := f.readReport()
	for _, sid := range r.SessionIDs {
		if sid != h.SessionID() {
			t.Fatalf("a message carried session %q, not the root %q", sid, h.SessionID())
		}
	}
	if !errors.Is(strayErr, acp.ErrNotSent) {
		t.Fatalf("steer to another session = %v, want it refused before sending", strayErr)
	}
	if injectErr != nil || r.Steers != 1 {
		t.Fatalf("Inject = %v, steers = %d; want the message steered into the root turn", injectErr, r.Steers)
	}
}
