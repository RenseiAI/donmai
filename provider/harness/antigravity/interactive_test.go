package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/agent/conformance"
	"github.com/RenseiAI/donmai/attachwire"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/sessionshim"
)

// interactiveCollector captures both live PTY output bytes and marker labels
// from an InteractiveSession subscription.
type interactiveCollector struct {
	mu      sync.Mutex
	out     strings.Builder
	markers []string
	done    chan struct{}
}

func startCollector(t *testing.T, sess agent.InteractiveSession) *interactiveCollector {
	t.Helper()
	sub, err := sess.Subscribe(0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	c := &interactiveCollector{done: make(chan struct{})}
	go func() {
		defer close(c.done)
		defer func() { _ = sub.Close() }()
		for f := range sub.Frames() {
			switch f.Type {
			case attachwire.TypeOutput:
				data := attachwire.DecodeOutput(f.Payload).Data
				c.mu.Lock()
				c.out.Write(data)
				c.mu.Unlock()
			case attachwire.TypeMarker:
				m, err := attachwire.DecodeMarker(f.Payload)
				if err == nil {
					c.mu.Lock()
					c.markers = append(c.markers, m.Label)
					c.mu.Unlock()
				}
			}
		}
	}()
	return c
}

func (c *interactiveCollector) output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

func (c *interactiveCollector) markerList() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.markers...)
}

func (c *interactiveCollector) waitOutput(t *testing.T, substr string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		if strings.Contains(c.output(), substr) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for PTY output %q; got:\n%s", substr, c.output())
}

func (c *interactiveCollector) waitPromptAfter(t *testing.T, substr string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		out := c.output()
		if idx := strings.Index(out, substr); idx >= 0 {
			if strings.Contains(out[idx+len(substr):], "\x1b[2K> ") {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for idle prompt after %q; got:\n%s", substr, c.output())
}

func (c *interactiveCollector) waitMarker(t *testing.T, label string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		if slices.Contains(c.markerList(), label) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for marker %q; markers so far: %v", label, c.markerList())
}

func (c *interactiveCollector) waitDone(t *testing.T) {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for interactive collector to finish")
	}
}

func (f *fixture) interactiveSpec(script, prompt string) agent.Spec {
	s := f.spec(script, prompt)
	s.Interactive = &agent.InteractiveSpec{Cols: 80, Rows: 24}
	return s
}

func (f *fixture) spawnInteractive(spec agent.Spec) (*interactiveHandle, agent.InteractiveSession) {
	f.t.Helper()
	// ptycli binds the PTY child's lifetime to the spawn context (watchCtx),
	// so keep ctx alive until test cleanup rather than cancelling on return.
	ctx, cancel := context.WithCancel(context.Background())
	h, err := f.provider.Spawn(ctx, spec)
	if err != nil {
		cancel()
		f.t.Fatalf("Spawn(interactive): %v", err)
	}
	ih := h.(*interactiveHandle)
	f.t.Cleanup(func() {
		sctx, scancel := context.WithTimeout(context.Background(), testTimeout)
		defer scancel()
		_ = ih.Stop(sctx)
		cancel()
	})
	return ih, ih.InteractiveSession()
}

func writePTY(t *testing.T, sess agent.InteractiveSession, s string) {
	t.Helper()
	if _, err := sess.WriteInput([]byte(s)); err != nil {
		t.Fatalf("WriteInput(%q): %v", s, err)
	}
}

// TestInteractive_ManifestAndAdmission verifies AC 1: interactive sessions
// are declared in the manifest, admitted by PrepareHarness, and return an
// InteractiveCapable handle with a non-nil InteractiveSession.
func TestInteractive_ManifestAndAdmission(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	m := f.provider.Manifest()
	if !m.Caps.SupportsInteractivePTY {
		t.Fatal("Manifest().Caps.SupportsInteractivePTY = false, want true")
	}
	if _, ok := m.PromptProfile(agent.PromptModeHumanControlled); !ok {
		t.Fatal("Manifest() missing PromptModeHumanControlled prompt profile")
	}
	if _, ok := m.ToolLifecycleProfile(agent.PromptModeHumanControlled); !ok {
		t.Fatal("Manifest() missing PromptModeHumanControlled tool lifecycle profile")
	}

	spec := f.interactiveSpec("", "")
	if _, err := agent.PrepareHarness(spec, m); err != nil {
		t.Fatalf("PrepareHarness denied interactive spec: %v", err)
	}

	h, sess := f.spawnInteractive(spec)
	if sess == nil {
		t.Fatal("InteractiveSession() returned nil")
	}
	writePTY(t, sess, "\x04")
	evs := drain(t, h)
	if err := conformance.CheckEventContract(evs); err != nil {
		t.Fatalf("event contract: %v; kinds %v", err, kinds(evs))
	}
}

// TestInteractive_Scenarios covers the Spec 07 interactive scenario table:
// fresh with prompt, fresh without prompt, steer mid-turn, cancel mid-turn,
// EOF at idle, Stop during turn, program crash, sign-in-required error,
// and quota refusal.
func TestInteractive_Scenarios(t *testing.T) {
	cases := []struct {
		name           string
		script         string
		initialPrompt  string
		drive          func(t *testing.T, f *fixture, h *interactiveHandle, sess agent.InteractiveSession, col *interactiveCollector)
		wantMethods    []string
		wantSuccess    bool
		wantSubtype    string
		wantCondition  ConditionKind
		wantAssistant  []string
		wantPTY        []string
		forbidPTY      []string
		wantMinPrompts int
		wantCancels    int
	}{
		{
			name:          "fresh session with a prompt",
			initialPrompt: "hello",
			drive: func(t *testing.T, _ *fixture, _ *interactiveHandle, sess agent.InteractiveSession, col *interactiveCollector) {
				col.waitPromptAfter(t, "Done.")
				writePTY(t, sess, "\x04")
			},
			wantMethods:    []string{"initialize", "session/new", "session/prompt"},
			wantSuccess:    true,
			wantAssistant:  []string{"Hello", "Done."},
			wantPTY:        []string{"Hello", "[tool] Read file", "[plan]", "Done."},
			wantMinPrompts: 1,
		},
		{
			name:          "fresh session without a prompt",
			initialPrompt: "",
			drive: func(t *testing.T, _ *fixture, _ *interactiveHandle, sess agent.InteractiveSession, col *interactiveCollector) {
				col.waitOutput(t, "> ")
				writePTY(t, sess, "echo interactive-reply\r")
				col.waitPromptAfter(t, "echo interactive-reply\r\ninteractive-reply")
				writePTY(t, sess, "\x04")
			},
			wantMethods:    []string{"initialize", "session/new", "session/prompt"},
			wantSuccess:    true,
			wantAssistant:  []string{"interactive-reply"},
			wantPTY:        []string{"interactive-reply"},
			wantMinPrompts: 1,
		},
		{
			name:          "steer mid-turn",
			initialPrompt: "hold initial-work",
			drive: func(t *testing.T, f *fixture, _ *interactiveHandle, sess agent.InteractiveSession, col *interactiveCollector) {
				col.waitOutput(t, "initial-work")
				writePTY(t, sess, "change course\r")
				col.waitPromptAfter(t, "steered: change course")
				waitFor(t, func() bool { return f.readReport().Steers == 1 })
				writePTY(t, sess, "\x04")
			},
			wantMethods:    []string{"initialize", "session/new", "session/prompt", "session/prompt"},
			wantSuccess:    true,
			wantAssistant:  []string{"initial-work", "steered: change course"},
			wantPTY:        []string{"initial-work", "steered: change course"},
			wantMinPrompts: 1,
		},
		{
			name:          "cancel mid-turn stays alive and double ctrl-c exits",
			initialPrompt: "wait-cancel",
			drive: func(t *testing.T, f *fixture, _ *interactiveHandle, sess agent.InteractiveSession, col *interactiveCollector) {
				col.waitOutput(t, "working")
				writePTY(t, sess, "\x03")
				col.waitPromptAfter(t, "[cancelled]")
				waitFor(t, func() bool { return f.readReport().Cancels == 1 })
				// Session stays alive: run a second turn after cancel.
				writePTY(t, sess, "echo after-cancel\r")
				col.waitPromptAfter(t, "echo after-cancel\r\nafter-cancel")
				// First Ctrl-C at idle warns; second Ctrl-C exits cleanly.
				writePTY(t, sess, "\x03")
				col.waitPromptAfter(t, "Press Ctrl-C again")
				writePTY(t, sess, "\x03")
			},
			wantMethods:    []string{"initialize", "session/new", "session/prompt", "session/prompt"},
			wantSuccess:    true,
			wantAssistant:  []string{"after-cancel"},
			wantPTY:        []string{"[cancelled]", "after-cancel"},
			wantMinPrompts: 2,
			wantCancels:    1,
		},
		{
			name:          "EOF at idle",
			initialPrompt: "",
			drive: func(t *testing.T, _ *fixture, _ *interactiveHandle, sess agent.InteractiveSession, col *interactiveCollector) {
				col.waitOutput(t, "> ")
				writePTY(t, sess, "\x04")
			},
			wantMethods: []string{"initialize", "session/new"},
			wantSuccess: true,
		},
		{
			name:          "Stop during a turn",
			initialPrompt: "wait-cancel",
			drive: func(t *testing.T, f *fixture, h *interactiveHandle, _ agent.InteractiveSession, col *interactiveCollector) {
				col.waitOutput(t, "working")
				waitFor(t, func() bool { return f.readReport().Prompts == 1 })
				ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
				defer cancel()
				if err := h.Stop(ctx); err != nil {
					t.Fatalf("Stop: %v", err)
				}
			},
			wantMethods:    []string{"initialize", "session/new", "session/prompt"},
			wantSuccess:    false,
			wantSubtype:    "stopped",
			wantMinPrompts: 1,
			wantCancels:    1,
		},
		{
			name:           "program crash",
			initialPrompt:  "crash",
			wantMethods:    []string{"initialize", "session/new", "session/prompt"},
			wantSuccess:    false,
			wantSubtype:    "agent_exited",
			wantMinPrompts: 1,
		},
		{
			name:          "sign-in-required error hides url and code",
			script:        "authurl",
			initialPrompt: "hello",
			wantMethods:   []string{"initialize", "session/new"},
			wantSuccess:   false,
			wantSubtype:   string(ConditionSignInRequired),
			wantCondition: ConditionSignInRequired,
			wantPTY:       []string{SignInInstruction},
			forbidPTY:     []string{"://", "ABCD-1234", "signin.invalid"},
		},
		{
			name:           "quota refusal",
			initialPrompt:  "quota-error",
			wantMethods:    []string{"initialize", "session/new", "session/prompt"},
			wantSuccess:    false,
			wantSubtype:    string(ConditionQuotaExhausted),
			wantCondition:  ConditionQuotaExhausted,
			wantPTY:        []string{QuotaInstruction},
			wantMinPrompts: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			spec := f.interactiveSpec(tc.script, tc.initialPrompt)
			h, sess := f.spawnInteractive(spec)
			col := startCollector(t, sess)

			if tc.drive != nil {
				tc.drive(t, f, h, sess, col)
			}
			evs := drain(t, h)
			col.waitDone(t)

			if err := conformance.CheckEventContract(evs); err != nil {
				t.Fatalf("event contract: %v; kinds %v", err, kinds(evs))
			}
			term := terminalOf(t, evs)
			if term.Success != tc.wantSuccess {
				t.Fatalf("terminal = %+v, want Success=%v", term, tc.wantSuccess)
			}
			if tc.wantSubtype != "" && term.ErrorSubtype != tc.wantSubtype {
				t.Errorf("ErrorSubtype = %q, want %q", term.ErrorSubtype, tc.wantSubtype)
			}
			if tc.wantCondition != "" {
				c := h.Condition()
				if c == nil || c.Kind != tc.wantCondition {
					t.Errorf("Condition() = %+v, want %q", c, tc.wantCondition)
				}
			}

			var gotAssistant []string
			for _, ev := range evs {
				if a, ok := ev.(agent.AssistantTextEvent); ok {
					gotAssistant = append(gotAssistant, a.Text)
				}
			}
			for _, want := range tc.wantAssistant {
				if !slices.Contains(gotAssistant, want) {
					t.Errorf("assistant events = %v, missing %q", gotAssistant, want)
				}
			}

			ptyOut := col.output()
			for _, want := range tc.wantPTY {
				if !strings.Contains(ptyOut, want) {
					t.Errorf("PTY output missing %q:\n%s", want, ptyOut)
				}
			}
			for _, bad := range tc.forbidPTY {
				if strings.Contains(ptyOut, bad) {
					t.Errorf("PTY output contains forbidden %q:\n%s", bad, ptyOut)
				}
			}

			r := f.readReport()
			if len(tc.wantMethods) > 0 && !slices.Equal(r.Methods, tc.wantMethods) {
				t.Errorf("stub methods = %v, want %v", r.Methods, tc.wantMethods)
			}
			if r.Prompts < tc.wantMinPrompts {
				t.Errorf("stub prompts = %d, want >= %d", r.Prompts, tc.wantMinPrompts)
			}
			if tc.wantCancels > 0 && r.Cancels < tc.wantCancels {
				t.Errorf("stub cancels = %d, want >= %d", r.Cancels, tc.wantCancels)
			}
		})
	}
}

// TestInteractive_StopEndsAtItsOwnLimit stops a session whose program ignores
// both its closed input and TERM. The turn ends 300 ms after the cancel, so the
// TERM of the terminal's owner arrives before the limit of the console. The
// console must still kill the program at that limit and report the stop, and
// not wait until the owner kills both of them five seconds later.
func TestInteractive_StopEndsAtItsOwnLimit(t *testing.T) {
	t.Parallel()
	const (
		grace = 2 * time.Second
		limit = grace * 3 / 2
		tries = 3
	)
	// A busy machine may make a stop slower, so one stop within the limit is
	// enough. The result must be right every time.
	for try := 1; ; try++ {
		f := newFixture(t, func(o *Options) { o.StopGrace = grace })
		h, terminal := f.spawnInteractive(f.interactiveSpec("ignore-exit", "wait-cancel"))
		startCollector(t, terminal).waitOutput(t, "working")

		stopped := make(chan error, 1)
		start := time.Now()
		go func() { stopped <- h.Stop(context.Background()) }()
		// The time ends with the result. The console itself needs one more
		// second to exit when it was built with the race detector.
		var result agent.ResultEvent
		var took time.Duration
		for ev := testlimit.Receive(t, "an event", h.Events()); ev != nil; ev = testlimit.Receive(t, "an event", h.Events()) {
			if r, ok := ev.(agent.ResultEvent); ok {
				result, took = r, time.Since(start)
			}
		}
		if err := testlimit.Receive(t, "Stop", stopped); err != nil {
			t.Fatalf("Stop: %v", err)
		}

		exit, ok := terminal.Exit()
		if !ok || exit.ExitCode != 0 || exit.Signal != "" || result.Success || result.ErrorSubtype != "stopped" {
			t.Fatalf("after %v: exit %+v (%v), result %q %v; want exit 0 and result stopped", took, exit, ok, result.ErrorSubtype, result.Errors)
		}
		if took < grace {
			t.Fatalf("stopped after %v, before the grace of %v: the program did not ignore the stop", took, grace)
		}
		if took <= limit {
			return
		}
		if try == tries {
			t.Fatalf("stopped after %v with a grace of %v, want at most %v", took, grace, limit)
		}
		t.Logf("try %d: stopped after %v, want at most %v", try, took, limit)
	}
}

// TestInteractive_OwnEndKeepsItsResult: the person ends the session, the
// program hangs, and an ordinary stop reaches the terminal while the console
// already counts down its own limit.
func TestInteractive_OwnEndKeepsItsResult(t *testing.T) {
	t.Parallel()
	f := newFixture(t, func(o *Options) { o.StopGrace = 3 * time.Second })
	h, terminal := f.spawnInteractive(f.interactiveSpec("ignore-exit", ""))
	startCollector(t, terminal).waitOutput(t, "> ")
	writePTY(t, terminal, "\x04")
	time.Sleep(time.Second)
	stopped := make(chan error, 1)
	go func() { stopped <- terminal.(*ptyhost.Session).Stop(context.Background()) }()
	var result agent.ResultEvent
	for ev := testlimit.Receive(t, "an event", h.Events()); ev != nil; ev = testlimit.Receive(t, "an event", h.Events()) {
		if r, ok := ev.(agent.ResultEvent); ok {
			result = r
		}
	}
	if err := testlimit.Receive(t, "Stop", stopped); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !result.Success {
		t.Fatalf("result %q %v; want the success of the ended session", result.ErrorSubtype, result.Errors)
	}
}

// TestInteractive_PermissionsTable covers allow-listed, deny-listed,
// ask->approve, ask->deny, and ask->Stop, asserting ACP responses and
// marker ordering.
func TestInteractive_PermissionsTable(t *testing.T) {
	cases := []struct {
		name        string
		mutateSpec  func(*agent.Spec)
		prompt      string
		drive       func(t *testing.T, h *interactiveHandle, sess agent.InteractiveSession, col *interactiveCollector)
		wantAnswer  string
		wantMarkers []string
		wantStop    bool
	}{
		{
			name: "allow-listed answered without prompting",
			mutateSpec: func(s *agent.Spec) {
				s.AllowedTools = []string{"Bash(go test:*)"}
			},
			prompt: askPrompt(t, execCall("go test ./...")),
			drive: func(t *testing.T, _ *interactiveHandle, sess agent.InteractiveSession, col *interactiveCollector) {
				col.waitPromptAfter(t, "permission: allow-once")
				writePTY(t, sess, "\x04")
			},
			wantAnswer:  "permission: allow-once",
			wantMarkers: nil,
		},
		{
			name: "deny-listed refused without prompting",
			mutateSpec: func(s *agent.Spec) {
				s.DisallowedTools = []string{"Bash(git push --force:*)"}
			},
			prompt: askPrompt(t, execCall("git push --force origin main")),
			drive: func(t *testing.T, _ *interactiveHandle, sess agent.InteractiveSession, col *interactiveCollector) {
				col.waitPromptAfter(t, "permission: reject-once")
				writePTY(t, sess, "\x04")
			},
			wantAnswer:  "permission: reject-once",
			wantMarkers: nil,
		},
		{
			name: "ask approved by person",
			mutateSpec: func(s *agent.Spec) {
				s.PermissionConfig = &agent.PermissionConfig{DefaultDecision: "prompt"}
			},
			prompt: askPrompt(t, execCall("go test ./...")),
			drive: func(t *testing.T, _ *interactiveHandle, sess agent.InteractiveSession, col *interactiveCollector) {
				col.waitMarker(t, agent.MarkerApprovalPending)
				col.waitOutput(t, "[permission] Allow")
				writePTY(t, sess, "y\r")
				col.waitMarker(t, agent.MarkerApprovalResolved)
				col.waitPromptAfter(t, "permission: allow-once")
				writePTY(t, sess, "\x04")
			},
			wantAnswer:  "permission: allow-once",
			wantMarkers: []string{agent.MarkerApprovalPending, agent.MarkerApprovalResolved},
		},
		{
			name: "ask denied by person",
			mutateSpec: func(s *agent.Spec) {
				s.PermissionConfig = &agent.PermissionConfig{DefaultDecision: "prompt"}
			},
			prompt: askPrompt(t, execCall("go test ./...")),
			drive: func(t *testing.T, _ *interactiveHandle, sess agent.InteractiveSession, col *interactiveCollector) {
				col.waitMarker(t, agent.MarkerApprovalPending)
				col.waitOutput(t, "[permission] Allow")
				writePTY(t, sess, "n\r")
				col.waitMarker(t, agent.MarkerApprovalResolved)
				col.waitPromptAfter(t, "permission: reject-once")
				writePTY(t, sess, "\x04")
			},
			wantAnswer:  "permission: reject-once",
			wantMarkers: []string{agent.MarkerApprovalPending, agent.MarkerApprovalResolved},
		},
		{
			name: "ask pending when stopped is answered deny",
			mutateSpec: func(s *agent.Spec) {
				s.PermissionConfig = &agent.PermissionConfig{DefaultDecision: "prompt"}
			},
			prompt: askPrompt(t, execCall("go test ./...")),
			drive: func(t *testing.T, h *interactiveHandle, _ agent.InteractiveSession, col *interactiveCollector) {
				col.waitMarker(t, agent.MarkerApprovalPending)
				col.waitOutput(t, "[permission] Allow")
				ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
				defer cancel()
				if err := h.Stop(ctx); err != nil {
					t.Fatalf("Stop: %v", err)
				}
			},
			wantMarkers: []string{agent.MarkerApprovalPending, agent.MarkerApprovalResolved},
			wantStop:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			spec := f.interactiveSpec("", tc.prompt)
			if tc.mutateSpec != nil {
				tc.mutateSpec(&spec)
			}
			h, sess := f.spawnInteractive(spec)
			col := startCollector(t, sess)

			tc.drive(t, h, sess, col)
			evs := drain(t, h)
			col.waitDone(t)

			if err := conformance.CheckEventContract(evs); err != nil {
				t.Fatalf("event contract: %v", err)
			}
			if !slices.Equal(col.markerList(), tc.wantMarkers) {
				t.Errorf("markers = %v, want %v", col.markerList(), tc.wantMarkers)
			}
			if tc.wantStop {
				if term := terminalOf(t, evs); term.Success || term.ErrorSubtype != "stopped" {
					t.Errorf("terminal = %+v, want stopped", term)
				}
				return
			}
			if !strings.Contains(marshalAll(t, evs), tc.wantAnswer) {
				t.Errorf("events missing %q:\n%s", tc.wantAnswer, marshalAll(t, evs))
			}
		})
	}
}

// TestInteractive_Resume covers session/resume, session/load (with history
// marked and not re-emitted as events), refusal when neither is advertised,
// and InteractiveSpec.ResumeExisting with Spec.SessionName.
func TestInteractive_Resume(t *testing.T) {
	t.Run("session/resume", func(t *testing.T) {
		f := newFixture(t, nil)
		h1, sess1 := f.spawnInteractive(f.interactiveSpec("resume", "echo first-turn"))
		col1 := startCollector(t, sess1)
		col1.waitPromptAfter(t, "first-turn")
		sid := h1.SessionID()
		writePTY(t, sess1, "\x04")
		drain(t, h1)
		col1.waitDone(t)

		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		h2Raw, err := f.provider.Resume(ctx, sid, f.interactiveSpec("resume", "recall"))
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		h2 := h2Raw.(*interactiveHandle)
		col2 := startCollector(t, h2.InteractiveSession())
		col2.waitPromptAfter(t, "history: echo first-turn")
		writePTY(t, h2.InteractiveSession(), "\x04")
		evs := drain(t, h2)
		col2.waitDone(t)

		if err := conformance.CheckEventContract(evs); err != nil {
			t.Fatalf("event contract: %v", err)
		}
		if r := f.readReport(); !slices.Equal(r.Methods, []string{"initialize", "session/resume", "session/prompt"}) {
			t.Errorf("methods = %v, want initialize, session/resume, session/prompt", r.Methods)
		}
	})

	t.Run("session/load renders history marked and does not re-emit events", func(t *testing.T) {
		f := newFixture(t, nil)
		h1, sess1 := f.spawnInteractive(f.interactiveSpec("load", "echo prior-work"))
		col1 := startCollector(t, sess1)
		col1.waitPromptAfter(t, "prior-work")
		sid := h1.SessionID()
		writePTY(t, sess1, "\x04")
		drain(t, h1)
		col1.waitDone(t)

		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		h2Raw, err := f.provider.Resume(ctx, sid, f.interactiveSpec("load", "echo fresh-turn"))
		if err != nil {
			t.Fatalf("Resume(load): %v", err)
		}
		h2 := h2Raw.(*interactiveHandle)
		col2 := startCollector(t, h2.InteractiveSession())
		col2.waitPromptAfter(t, "fresh-turn")
		writePTY(t, h2.InteractiveSession(), "\x04")
		evs := drain(t, h2)
		col2.waitDone(t)

		if err := conformance.CheckEventContract(evs); err != nil {
			t.Fatalf("event contract: %v", err)
		}
		ptyOut := col2.output()
		if !strings.Contains(ptyOut, "[history] > echo prior-work") || !strings.Contains(ptyOut, "[history] replayed: echo prior-work") {
			t.Errorf("PTY output missing [history] markers:\n%s", ptyOut)
		}
		for _, ev := range evs {
			if a, ok := ev.(agent.AssistantTextEvent); ok && strings.Contains(a.Text, "replayed:") {
				t.Errorf("replayed history was emitted as a new-turn event: %+v", a)
			}
		}
		if r := f.readReport(); !slices.Equal(r.Methods, []string{"initialize", "session/load", "session/prompt"}) {
			t.Errorf("methods = %v, want initialize, session/load, session/prompt", r.Methods)
		}
	})

	t.Run("neither advertised fails with ErrUnsupported and remembers noReopen", func(t *testing.T) {
		f := newFixture(t, nil)
		runsFile := fmt.Sprintf("%s.runs", f.report)
		spec1 := f.interactiveSpec("", "echo hello")
		spec1.Env[stubRunsEnv] = runsFile
		h1, sess1 := f.spawnInteractive(spec1)
		col1 := startCollector(t, sess1)
		col1.waitPromptAfter(t, "hello")
		sid := h1.SessionID()
		writePTY(t, sess1, "\x04")
		drain(t, h1)
		col1.waitDone(t)

		// First Resume is refused from noReopen memory without even starting
		// the program again.
		spec2 := f.interactiveSpec("", "echo again")
		spec2.Env[stubRunsEnv] = runsFile
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		_, err := f.provider.Resume(ctx, sid, spec2)
		if !errors.Is(err, agent.ErrUnsupported) || !errors.Is(err, agent.ErrSpawnFailed) {
			t.Fatalf("Resume = %v, want ErrSpawnFailed wrapping ErrUnsupported", err)
		}
		// Also test resuming an unknown id when provider has no memory yet:
		// program runs initialize, advertises neither, fails with ErrUnsupported
		// and starts no new session.
		_, err = f.provider.Resume(ctx, "unseen-session-id", spec2)
		if !errors.Is(err, agent.ErrUnsupported) || !errors.Is(err, agent.ErrSpawnFailed) {
			t.Fatalf("Resume(unseen) = %v, want ErrSpawnFailed wrapping ErrUnsupported", err)
		}
		if r := f.readReport(); slices.Contains(r.Methods, "session/new") {
			t.Errorf("a new session was started on Resume refusal: methods=%v", r.Methods)
		}
	})

	t.Run("ResumeExisting with SessionName reopens session", func(t *testing.T) {
		f := newFixture(t, nil)
		h1, sess1 := f.spawnInteractive(f.interactiveSpec("resume", "echo named-first"))
		col1 := startCollector(t, sess1)
		col1.waitPromptAfter(t, "named-first")
		sid := h1.SessionID()
		writePTY(t, sess1, "\x04")
		drain(t, h1)
		col1.waitDone(t)

		spec2 := f.interactiveSpec("resume", "recall")
		spec2.SessionName = sid
		spec2.Interactive.ResumeExisting = true
		h2, sess2 := f.spawnInteractive(spec2)
		col2 := startCollector(t, sess2)
		col2.waitPromptAfter(t, "history: echo named-first")
		writePTY(t, sess2, "\x04")
		drain(t, h2)
		col2.waitDone(t)
		if r := f.readReport(); !slices.Equal(r.Methods, []string{"initialize", "session/resume", "session/prompt"}) {
			t.Errorf("methods = %v, want initialize, session/resume, session/prompt", r.Methods)
		}
	})
}

// TestInteractive_Notices verifies AC 6 end-to-end against the real console
// control descriptor: idle start, mid-turn steer (confirmed and unknown),
// and mid-composition hold until submit or clear.
func TestInteractive_Notices(t *testing.T) {
	t.Run("idle notice starts a turn and acks", func(t *testing.T) {
		f := newFixture(t, nil)
		h, sess := f.spawnInteractive(f.interactiveSpec("", ""))
		col := startCollector(t, sess)
		col.waitOutput(t, "> ")

		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		if err := h.DeliverACPNotice(ctx, "echo notice-at-idle"); err != nil {
			t.Fatalf("DeliverACPNotice(idle): %v", err)
		}
		col.waitPromptAfter(t, "notice-at-idle")
		writePTY(t, sess, "\x04")
		evs := drain(t, h)
		col.waitDone(t)
		if !strings.Contains(marshalAll(t, evs), "notice-at-idle") {
			t.Errorf("notice response missing from events:\n%s", marshalAll(t, evs))
		}
	})

	t.Run("mid-turn steer confirms and steer-late returns ErrDeliveryUnknown", func(t *testing.T) {
		f := newFixture(t, nil)
		h, sess := f.spawnInteractive(f.interactiveSpec("", "hold working"))
		col := startCollector(t, sess)
		col.waitOutput(t, "working")

		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		if err := h.DeliverACPNotice(ctx, "steer-note"); err != nil {
			t.Fatalf("DeliverACPNotice(mid-turn): %v", err)
		}
		col.waitPromptAfter(t, "steered: steer-note")
		writePTY(t, sess, "\x04")
		drain(t, h)
		col.waitDone(t)

		// Now verify steer-late reports ErrDeliveryUnknown.
		f2 := newFixture(t, nil)
		h2, sess2 := f2.spawnInteractive(f2.interactiveSpec("steer-late", "hold working"))
		col2 := startCollector(t, sess2)
		col2.waitOutput(t, "working")
		err := h2.DeliverACPNotice(ctx, "late-steer")
		if !errors.Is(err, agent.ErrDeliveryUnknown) {
			t.Fatalf("DeliverACPNotice(steer-late) = %v, want ErrDeliveryUnknown", err)
		}
		col2.waitPromptAfter(t, "working")
		writePTY(t, sess2, "\x04")
		drain(t, h2)
		col2.waitDone(t)
	})

	t.Run("mid-composition notice is held until line is submitted or cleared", func(t *testing.T) {
		f := newFixture(t, nil)
		h, sess := f.spawnInteractive(f.interactiveSpec("", ""))
		col := startCollector(t, sess)
		col.waitOutput(t, "> ")

		// Begin typing a line without pressing Enter.
		writePTY(t, sess, "echo my-line")
		col.waitOutput(t, "echo my-line")

		noticeDone := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			noticeDone <- h.DeliverACPNotice(ctx, "echo queued-notice")
		}()

		// Give the control FD message time to arrive; while composing, the
		// notice must NOT run yet.
		time.Sleep(150 * time.Millisecond)
		select {
		case err := <-noticeDone:
			t.Fatalf("notice delivered while person was mid-line: %v", err)
		default:
		}
		if r := f.readReport(); r.Prompts != 0 {
			t.Fatalf("prompts = %d while composing, want 0", r.Prompts)
		}

		// Submit the human's line: it runs untouched first, then the held
		// notice runs at the turn boundary.
		writePTY(t, sess, "\r")
		select {
		case err := <-noticeDone:
			if err != nil {
				t.Fatalf("DeliverACPNotice after submit: %v", err)
			}
		case <-time.After(testTimeout):
			t.Fatal("timed out waiting for held notice after submit")
		}
		col.waitOutput(t, "my-line")
		col.waitPromptAfter(t, "queued-notice")
		writePTY(t, sess, "\x04")
		drain(t, h)
		col.waitDone(t)

		r := f.readReport()
		if !slices.Equal(r.Ran, []string{"echo my-line", "echo queued-notice"}) {
			t.Errorf("ran prompts = %v, want [echo my-line, echo queued-notice]", r.Ran)
		}
	})

	t.Run("mid-composition notice fires when line is cleared", func(t *testing.T) {
		f := newFixture(t, nil)
		h, sess := f.spawnInteractive(f.interactiveSpec("", ""))
		col := startCollector(t, sess)
		col.waitOutput(t, "> ")

		writePTY(t, sess, "ab")
		col.waitOutput(t, "> ab")

		noticeDone := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			noticeDone <- h.DeliverACPNotice(ctx, "echo after-clear")
		}()
		time.Sleep(150 * time.Millisecond)
		if r := f.readReport(); r.Prompts != 0 {
			t.Fatalf("prompts = %d while composing, want 0", r.Prompts)
		}

		// Clear the buffer with Ctrl-U: held notice now runs immediately.
		writePTY(t, sess, "\x15")
		select {
		case err := <-noticeDone:
			if err != nil {
				t.Fatalf("DeliverACPNotice after clear: %v", err)
			}
		case <-time.After(testTimeout):
			t.Fatal("timed out waiting for held notice after clear")
		}
		col.waitPromptAfter(t, "after-clear")
		writePTY(t, sess, "\x04")
		drain(t, h)
		col.waitDone(t)
	})
}

// TestInteractive_CostReporting verifies Requirement 3: reported USD usage
// flows through InteractiveTerminalCostSource and ResultEvent, while unknown
// usage stays nil (never zero).
func TestInteractive_CostReporting(t *testing.T) {
	t.Run("reported USD cost", func(t *testing.T) {
		f := newFixture(t, nil)
		h, sess := f.spawnInteractive(f.interactiveSpec("", "cost-usd"))
		col := startCollector(t, sess)
		col.waitPromptAfter(t, "priced")
		writePTY(t, sess, "\x04")
		evs := drain(t, h)
		col.waitDone(t)

		if !h.HasTerminalCost() {
			t.Error("HasTerminalCost() = false, want true after reported USD cost")
		}
		term := terminalOf(t, evs)
		if term.ObservedCostUsd == nil || *term.ObservedCostUsd != 0.42 {
			t.Errorf("ObservedCostUsd = %v, want 0.42", term.ObservedCostUsd)
		}
		if term.Cost == nil || term.Cost.TotalCostUsd != 0.42 {
			t.Errorf("Cost = %+v, want TotalCostUsd=0.42", term.Cost)
		}
	})

	t.Run("unknown cost stays unknown never zero", func(t *testing.T) {
		f := newFixture(t, nil)
		h, sess := f.spawnInteractive(f.interactiveSpec("", "echo free-of-cost-field"))
		col := startCollector(t, sess)
		col.waitPromptAfter(t, "free-of-cost-field")
		writePTY(t, sess, "\x04")
		evs := drain(t, h)
		col.waitDone(t)

		if h.HasTerminalCost() {
			t.Error("HasTerminalCost() = true when program reported no cost")
		}
		term := terminalOf(t, evs)
		if term.ObservedCostUsd != nil || term.Cost != nil {
			t.Errorf("ObservedCostUsd=%v Cost=%+v; want both nil (unknown)", term.ObservedCostUsd, term.Cost)
		}
	})
}

// TestInteractive_Conformance verifies AC 10: agent/conformance passes for
// the updated manifest including checkReceiptModeProfiles for
// PromptModeHumanControlled.
func TestInteractive_Conformance(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	report, err := conformance.Run(context.Background(), conformance.Subject{
		Provider:     f.provider,
		BaseSpec:     f.spec("", "unused"),
		EchoPrompt:   func(nonce string) string { return "echo " + nonce },
		ProbeTimeout: testTimeout,
		Adaptation: &conformance.AdaptationFixture{
			Spec: agent.Spec{
				PromptMode: agent.PromptModeHumanControlled,
				Prompt:     "hello",
				Interactive: &agent.InteractiveSpec{
					Cols: 80,
					Rows: 24,
				},
			},
			SecretValues: []string{"test-secret-never-persisted"},
		},
	})
	if err != nil {
		t.Fatalf("conformance.Run: %v", err)
	}
	for _, c := range report.Results {
		if c.ID == conformance.IDReceiptModeProfiles && c.Status != conformance.StatusPass {
			t.Fatalf("%s = %s (%s)", c.ID, c.Status, c.Reason)
		}
		if c.ID == conformance.IDReceiptPlanValid && c.Status != conformance.StatusPass {
			t.Fatalf("%s = %s (%s)", c.ID, c.Status, c.Reason)
		}
	}
	for _, tr := range report.TierResults {
		if tr.Tier == conformance.TierEventContract && !tr.Earned {
			t.Fatalf("event-contract tier not earned: %s", tr.Reason)
		}
		if tr.Tier == conformance.TierAdaptationReceipt && !tr.Earned {
			t.Fatalf("adaptation-receipt tier not earned: %s", tr.Reason)
		}
	}
}

// TestInteractive_SanitizesHostileProgramOutput verifies Requirement 1 end to
// end: hostile escape sequences emitted by the program over ACP are stripped
// before reaching the PTY.
func TestInteractive_SanitizesHostileProgramOutput(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	h, sess := f.spawnInteractive(f.interactiveSpec("", "hostile"))
	col := startCollector(t, sess)
	col.waitPromptAfter(t, "safe text")
	writePTY(t, sess, "\x04")
	drain(t, h)
	col.waitDone(t)

	out := col.output()
	for _, bad := range []string{"]52;", "cHduZWQ=", "evil-title", "1049h"} {
		if strings.Contains(out, bad) {
			t.Errorf("hostile sequence %q reached PTY output:\n%q", bad, out)
		}
	}
}

// TestInteractive_ShimOwnershipSurvivesControllerReplacement verifies AC 9:
// with shim ownership enabled, replacing the daemon controller mid-session
// leaves the console and `agy acp` child running, and a re-attached
// controller/viewer sees prior scrollback through snapshot and live tail for
// subsequent turns.
func TestInteractive_ShimOwnershipSurvivesControllerReplacement(t *testing.T) {
	regDir, err := os.MkdirTemp("/tmp", "agysh")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(regDir) })

	id := sessionshim.Identity{OrgID: "org-agy", SessionID: "sess-agy-shim"}
	launch := sessionshim.Launch{
		Identity:     id,
		RegistryDir:  regDir,
		Orphan:       sessionshim.DefaultOrphanPolicy(),
		ProcessEpoch: 1,
	}
	for k, v := range launch.Env() {
		t.Setenv(k, v)
	}

	f := newFixture(t, nil)
	h, sess := f.spawnInteractive(f.interactiveSpec("", "echo before-controller-restart"))
	col := startCollector(t, sess)
	col.waitPromptAfter(t, "before-controller-restart")

	reg, err := sessionshim.NewRegistry(regDir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	// First controller adopts the shim.
	adoptCtx, adoptCancel := context.WithTimeout(context.Background(), testTimeout)
	defer adoptCancel()
	res1, err := sessionshim.Adopt(adoptCtx, sessionshim.AdoptOptions{
		Registry:         reg,
		ControllerID:     "daemon-1",
		ExpectedWorkarea: func(sessionshim.Identity) string { return f.cwd },
	})
	if err != nil {
		t.Fatalf("Adopt(daemon-1): %v", err)
	}
	if len(res1.Adopted) != 1 {
		res1.Close()
		t.Fatalf("daemon-1 adopted %d shims, want 1", len(res1.Adopted))
	}

	// Simulate daemon restart: close daemon-1 and adopt with daemon-2.
	res1.Close()

	res2, err := sessionshim.Adopt(adoptCtx, sessionshim.AdoptOptions{
		Registry:         reg,
		ControllerID:     "daemon-2",
		ExpectedWorkarea: func(sessionshim.Identity) string { return f.cwd },
	})
	if err != nil {
		t.Fatalf("Adopt(daemon-2): %v", err)
	}
	t.Cleanup(res2.Close)
	if len(res2.Adopted) != 1 {
		t.Fatalf("daemon-2 adopted %d shims, want 1", len(res2.Adopted))
	}
	ctrl2 := res2.Adopted[0]

	// Snapshot via the replacement controller must carry prior scrollback.
	snap, err := ctrl2.InspectSnapshot(adoptCtx)
	if err != nil {
		t.Fatalf("InspectSnapshot: %v", err)
	}
	screen, err := attachwire.DecodeScreen(snap.Bytes)
	if err != nil {
		t.Fatalf("DecodeScreen: %v", err)
	}
	if !strings.Contains(screenText(screen), "before-controller-restart") {
		t.Errorf("replacement snapshot missing prior scrollback:\n%s", screenText(screen))
	}

	// Console and `agy acp` are still alive: send a second turn through the
	// replacement controller and observe it in the replacement controller's
	// live tail as well as the local collector.
	tailDone := make(chan string, 1)
	go func() {
		var b strings.Builder
		for ev := range ctrl2.Events() {
			if ev.Kind == sessionshim.EventOutput {
				b.Write(ev.Data)
			}
			if ev.Kind == sessionshim.EventHostFrame {
				if frame, err := attachwire.DecodeFrame(ev.FrameBytes); err == nil && frame.Type == attachwire.TypeOutput {
					b.Write(attachwire.DecodeOutput(frame.Payload).Data)
				}
			}
		}
		tailDone <- b.String()
	}()

	if err := ctrl2.WriteInput([]byte("echo after-controller-restart\r")); err != nil {
		t.Fatalf("WriteInput via replacement controller: %v", err)
	}
	col.waitPromptAfter(t, "echo after-controller-restart\r\nafter-controller-restart")

	if err := ctrl2.WriteInput([]byte("\x04")); err != nil {
		t.Fatalf("WriteInput EOF: %v", err)
	}
	evs := drain(t, h)
	col.waitDone(t)
	res2.Close()
	select {
	case tailOut := <-tailDone:
		if !strings.Contains(tailOut, "after-controller-restart") {
			t.Errorf("replacement controller tail missing live turn output:\n%s", tailOut)
		}
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for replacement controller event stream to close")
	}
	if err := conformance.CheckEventContract(evs); err != nil {
		t.Fatalf("event contract: %v", err)
	}
	if r := f.readReport(); r.Prompts != 2 {
		t.Errorf("stub prompts = %d, want 2 (before and after controller replacement)", r.Prompts)
	}
}

func screenText(s attachwire.Screen) string {
	var b strings.Builder
	for _, row := range s.Scrollback {
		for _, cell := range row {
			b.Write(cell.RuneBytes)
		}
		b.WriteByte('\n')
	}
	cols := 80
	if s.Cols > 0 && s.Cols <= 1024 {
		cols = int(s.Cols)
	}
	for i, cell := range s.Primary {
		b.Write(cell.RuneBytes)
		if (i+1)%cols == 0 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// Ensure json import stays used by helper assertions if needed.
var (
	_ = json.Marshal
	_ = os.Executable
)
