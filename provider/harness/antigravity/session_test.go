package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/agent/conformance"
)

// TestSession_FullTurn drives one turn end to end against the stub agent
// and checks the mapped event sequence.
func TestSession_FullTurn(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	h := f.spawn(f.spec("", "hello"))
	evs := drain(t, h)
	if err := conformance.CheckEventContract(evs); err != nil {
		t.Fatalf("event contract: %v; kinds %v", err, kinds(evs))
	}
	want := []agent.EventKind{
		agent.EventInit, agent.EventSystem, agent.EventPlan, agent.EventReasoning, agent.EventAssistantText,
		agent.EventToolUse, agent.EventToolResult, agent.EventAssistantText, agent.EventResult,
	}
	if got := kinds(evs); !equalKinds(got, want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
	if id := evs[0].(agent.InitEvent).SessionID; id != "stub-session-1" || h.SessionID() != id {
		t.Errorf("session id = %q / %q", id, h.SessionID())
	}
	if r := evs[3].(agent.ReasoningEvent); r.Text != "thinking" {
		t.Errorf("reasoning = %q, want the joined chunks", r.Text)
	}
	if a := evs[4].(agent.AssistantTextEvent); a.Text != "Hello" {
		t.Errorf("assistant text = %q, want the joined chunks", a.Text)
	}
	use := evs[5].(agent.ToolUseEvent)
	res := evs[6].(agent.ToolResultEvent)
	if use.ToolUseID != "t1" || use.ToolName != "Read file" || use.Input["path"] != "a.go" {
		t.Errorf("tool use = %+v", use)
	}
	if res.ToolUseID != "t1" || res.Content != "package a" || res.IsError {
		t.Errorf("tool result = %+v", res)
	}
	term := terminalOf(t, evs)
	if !term.Success || term.Message != "Done." {
		t.Errorf("terminal = %+v", term)
	}
	if _, err := os.Stat(filepath.Join(f.cwd, ".agent", LogFileName)); err != nil {
		t.Errorf("program log not in the session state directory: %v", err)
	}
	if err := h.Stop(context.Background()); err != nil {
		t.Errorf("Stop after close = %v", err)
	}
}

func equalKinds(a, b []agent.EventKind) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestSession_Conformance runs the shared harness conformance suite against
// the stub agent; the event-contract tier must be earned.
func TestSession_Conformance(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	report, err := conformance.Run(context.Background(), conformance.Subject{
		Provider:     f.provider,
		BaseSpec:     f.spec("", "unused"),
		EchoPrompt:   func(nonce string) string { return "echo " + nonce },
		ProbeTimeout: testTimeout,
	})
	if err != nil {
		t.Fatalf("conformance.Run: %v", err)
	}
	for _, tr := range report.TierResults {
		if tr.Tier == conformance.TierEventContract && !tr.Earned {
			t.Fatalf("event-contract tier not earned: %s", tr.Reason)
		}
	}
}

// TestSession_StopCancelsTurn: Stop sends session/cancel and the session
// ends with one cancelled terminal event.
func TestSession_StopCancelsTurn(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	h := f.spawn(f.spec("", "wait-cancel"))
	var evs []agent.Event
	for ev := range h.Events() {
		evs = append(evs, ev)
		if a, ok := ev.(agent.AssistantTextEvent); ok && a.Text == "working" {
			t.Fatal("message flushed before the turn ended")
		}
		if ev.Kind() == agent.EventSystem {
			break
		}
	}
	// Wait until the stub is in the turn, then stop.
	waitFor(t, func() bool { return f.readReport().Prompts == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	evs = append(evs, drain(t, h)...)
	term := terminalOf(t, evs)
	if term.Success || term.ErrorSubtype != "cancelled" {
		t.Fatalf("terminal = %+v", term)
	}
	if got := f.readReport().Cancels; got != 1 {
		t.Errorf("session/cancel sent %d times, want 1", got)
	}
	if err := conformance.CheckTerminalContract(evs); err != nil {
		t.Errorf("terminal contract: %v", err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSession_PermissionRefusedOutsideBypass: below the bypass level the
// adapter refuses permission requests; at it, the request is allowed.
func TestSession_PermissionRefusedOutsideBypass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		bypass bool
		want   string
	}{
		{"no policy", false, "permission: deny"},
		{"bypass", true, "permission: allow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			spec := f.spec("", "permission")
			if tc.bypass {
				spec.ExecutionSecurity = bypassSecurity()
			}
			evs := drain(t, f.spawn(spec))
			if term := terminalOf(t, evs); term.Message != tc.want {
				t.Fatalf("terminal message = %q, want %q", term.Message, tc.want)
			}
		})
	}
}

// TestSession_AgentExits: a program that exits mid-turn ends the session
// with one failure terminal, never success.
func TestSession_AgentExits(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	evs := drain(t, f.spawn(f.spec("", "crash")))
	term := terminalOf(t, evs)
	if term.Success || term.ErrorSubtype != "agent_exited" {
		t.Fatalf("terminal = %+v", term)
	}
}

// TestCondition_SignInRequired: an auth-required answer to session/new
// fails Spawn with the typed condition carrying only the advertised method
// ids and the fixed instruction; authenticate is never called on host
// sign-in.
func TestCondition_SignInRequired(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	_, err := f.provider.Spawn(context.Background(), f.spec("auth", "hello"))
	if !errors.Is(err, agent.ErrSpawnFailed) || !errors.Is(err, agent.ErrNotAuthenticated) {
		t.Fatalf("Spawn error = %v, want ErrSpawnFailed and ErrNotAuthenticated", err)
	}
	var c *ConditionError
	if !errors.As(err, &c) || c.Kind != ConditionSignInRequired {
		t.Fatalf("Spawn error = %v, want a sign-in condition", err)
	}
	if strings.Join(c.AuthMethods, ",") != "oauth-personal,"+ownKeyMethod || c.Instruction != SignInInstruction {
		t.Errorf("condition = %+v", c)
	}
	r := f.readReport()
	if len(r.Authenticate) != 0 || r.Prompts != 0 {
		t.Errorf("authenticate calls %v, prompts %d; want none", r.Authenticate, r.Prompts)
	}
}

// TestCondition_SignInTextNeverSurfaces: sign-in addresses and codes the
// program prints (in an error answer, a non-JSON line or standard error)
// never reach an error, an event or the launch record.
func TestCondition_SignInTextNeverSurfaces(t *testing.T) {
	t.Parallel()
	t.Run("at session start", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, nil)
		_, err := f.provider.Spawn(context.Background(), f.spec("authurl", "hello"))
		if !IsCondition(err, ConditionSignInRequired) {
			t.Fatalf("Spawn error = %v", err)
		}
		if strings.Contains(err.Error(), "://") || strings.Contains(err.Error(), "ABCD-1234") {
			t.Fatalf("error carries the program's sign-in text: %v", err)
		}
	})
	t.Run("during a turn", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, nil)
		h := f.spawn(f.spec("", "url-error"))
		evs := drain(t, h)
		out := marshalAll(t, evs)
		if strings.Contains(out, "://") || strings.Contains(out, "ABCD-1234") {
			t.Fatalf("events carry the program's sign-in text:\n%s", out)
		}
		if term := terminalOf(t, evs); term.Success {
			t.Fatalf("terminal = %+v, want failure", term)
		}
		if tail := h.stderr.Tail(); strings.Contains(tail, "://") {
			t.Errorf("standard error tail kept an address: %q", tail)
		}
	})
}

// TestCondition_Refusals: quota and suspension notices end the session
// with a typed condition after exactly one prompt and no authenticate call.
func TestCondition_Refusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		prompt string
		kind   ConditionKind
		code   string
	}{
		{"quota", ConditionQuotaExhausted, "RESOURCE_EXHAUSTED"},
		{"quota-error", ConditionQuotaExhausted, "QUOTA_EXHAUSTED"},
		{"suspended", ConditionAccessSuspended, "TOS_VIOLATION"},
	} {
		t.Run(tc.prompt, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			h := f.spawn(f.spec("", tc.prompt))
			evs := drain(t, h)
			term := terminalOf(t, evs)
			if term.Success || term.ErrorSubtype != string(tc.kind) {
				t.Fatalf("terminal = %+v, want %s", term, tc.kind)
			}
			if term.Upstream == nil || term.Upstream.ProviderCode != tc.code {
				t.Errorf("upstream = %+v, want code %s", term.Upstream, tc.code)
			}
			if c := h.Condition(); c == nil || c.Kind != tc.kind {
				t.Errorf("Condition() = %+v", c)
			}
			r := f.readReport()
			if r.Prompts != 1 || len(r.Authenticate) != 0 {
				t.Errorf("prompts %d, authenticate %v; want exactly one prompt and no sign-in attempt", r.Prompts, r.Authenticate)
			}
		})
	}
}

// TestClassifyRefusal_Table pins the refusal table, including text that
// must not match.
func TestClassifyRefusal_Table(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		text string
		want ConditionKind
	}{
		{"This service has been disabled in this account for violation of Terms of Service.", ConditionAccessSuspended},
		{`{"reason": "TOS_VIOLATION"}`, ConditionAccessSuspended},
		{"RESOURCE_EXHAUSTED and TOS_VIOLATION", ConditionAccessSuspended},
		{"error: RESOURCE_EXHAUSTED", ConditionQuotaExhausted},
		{"QUOTA_EXHAUSTED", ConditionQuotaExhausted},
		{"I checked the quota for you; the limit is fine.", ""},
		{"MY_RESOURCE_EXHAUSTED_FLAG", ""},
		{"terms of service", ""},
	} {
		got := classifyRefusal(tc.text)
		switch {
		case tc.want == "" && got != nil:
			t.Errorf("classifyRefusal(%q) = %s, want none", tc.text, got.Kind)
		case tc.want != "" && (got == nil || got.Kind != tc.want):
			t.Errorf("classifyRefusal(%q) = %v, want %s", tc.text, got, tc.want)
		}
	}
}

// TestSession_OwnKey: an own-key session names the documented key method
// once; the key reaches the program through the session environment.
func TestSession_OwnKey(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	spec := f.spec("auth", "hello")
	spec.AuthMode = agent.AuthBYOK
	spec.Env["GEMINI_API_KEY"] = "test-key-value"
	h := f.spawn(spec)
	evs := drain(t, h)
	if term := terminalOf(t, evs); !term.Success {
		t.Fatalf("terminal = %+v", term)
	}
	r := f.readReport()
	if strings.Join(r.Authenticate, ",") != ownKeyMethod || !r.Env["GEMINI_API_KEY"] {
		t.Errorf("authenticate %v, key present %v", r.Authenticate, r.Env["GEMINI_API_KEY"])
	}
	launch, _ := json.Marshal(h.Launch())
	if strings.Contains(string(launch)+marshalAll(t, evs), "test-key-value") {
		t.Error("the key value reached the launch record or an event")
	}
}

// TestSession_PanickingPermissionNeverAllows: a permission answer whose
// handler panics is never "allowed", and the session fails as a defect.
func TestSession_PanickingPermissionNeverAllows(t *testing.T) {
	t.Parallel()
	f := newFixture(t, func(o *Options) { o.beforePermission = func() { panic("boom") } })
	spec := f.spec("", "permission")
	spec.ExecutionSecurity = bypassSecurity()
	evs := drain(t, f.spawn(spec))
	term := terminalOf(t, evs)
	if term.Success || term.ErrorSubtype != "adapter_defect" {
		t.Fatalf("terminal = %+v", term)
	}
	if strings.Contains(marshalAll(t, evs), "permission: allow") {
		t.Fatal("a panicking permission handler resulted in allow")
	}
}
