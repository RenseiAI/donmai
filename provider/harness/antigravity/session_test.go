package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/agent/conformance"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/provider/acp"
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
		agent.EventToolUse, agent.EventToolResult, agent.EventAssistantText, agent.EventSystem, agent.EventResult,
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

// TestClassifyNotice_Table pins what counts as a provider notice: the
// whole short message, anchored at its start. Text that mentions a code is
// ordinary text.
func TestClassifyNotice_Table(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		text string
		want ConditionKind
	}{
		{"This service has been disabled in this account for violation of Terms of Service. Please submit an appeal.", ConditionAccessSuspended},
		{"  RESOURCE_EXHAUSTED: You have exhausted your capacity on this model.", ConditionQuotaExhausted},
		{"QUOTA_EXHAUSTED", ConditionQuotaExhausted},
		{`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`, ConditionQuotaExhausted},
		{`{"error":{"details":[{"reason":"TOS_VIOLATION"}]}}`, ConditionAccessSuspended},
		{"I mapped RESOURCE_EXHAUSTED to HTTP 429 in the client.", ""},
		{"The handler rejects responses whose reason is TOS_VIOLATION.", ""},
		{"Renamed QUOTA_EXHAUSTED constant.", ""},
		{"RESOURCE_EXHAUSTED is the gRPC status we return now.", ""},
		{"QUOTA_EXHAUSTED.", ""},
		{"QUOTA_EXHAUSTED_TOTAL is now exported.", ""},
		{"RESOURCE_EXHAUSTED: " + strings.Repeat("x", maxNoticeBytes), ""},
		{`{"reason":"OTHER"}`, ""},
		{"I checked the quota for you; the limit is fine.", ""},
	} {
		got := classifyNotice(tc.text)
		switch {
		case tc.want == "" && got != nil:
			t.Errorf("classifyNotice(%q) = %s, want none", tc.text, got.Kind)
		case tc.want != "" && (got == nil || got.Kind != tc.want):
			t.Errorf("classifyNotice(%q) = %v, want %s", tc.text, got, tc.want)
		}
	}
}

// TestCondition_MentionsAreOrdinaryText: an answer that mentions a
// provider code ends the session successfully with the answer intact.
func TestCondition_MentionsAreOrdinaryText(t *testing.T) {
	t.Parallel()
	for _, answer := range []string{
		"I mapped RESOURCE_EXHAUSTED to HTTP 429 and added a test.",
		"Done: the handler now rejects responses whose reason is TOS_VIOLATION.",
		"Renamed QUOTA_EXHAUSTED constant.",
		"RESOURCE_EXHAUSTED is the gRPC status we return now.",
	} {
		t.Run(answer, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			h := f.spawn(f.spec("", "say "+answer))
			evs := drain(t, h)
			term := terminalOf(t, evs)
			if !term.Success || term.Message != answer || h.Condition() != nil {
				t.Fatalf("terminal = %+v, condition %v; want success with the answer", term, h.Condition())
			}
		})
	}
}

// TestCondition_SignInLinkRemoved: on host sign-in, an authorization link
// in the program's text (split across two chunks, or a device link in a
// plan entry) is replaced by the placeholder; the turn continues and ends
// normally. Text never decides sign-in.
func TestCondition_SignInLinkRemoved(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	h := f.spawn(f.spec("", "signin-link"))
	evs := drain(t, h)
	out := marshalAll(t, evs)
	for _, leak := range []string{"client_id", "redirect", "response_type", "accounts.invalid", "user_code", "WXYZ"} {
		if strings.Contains(out, leak) {
			t.Fatalf("events carry the link (%s):\n%s", leak, out)
		}
	}
	term := terminalOf(t, evs)
	if !term.Success || term.Message != "Open "+SignInLinkPlaceholder+" to continue." {
		t.Fatalf("terminal = %+v, want success with the placeholder", term)
	}
	if f.readReport().Cancels != 0 || h.Condition() != nil {
		t.Errorf("text cancelled the turn or set a condition")
	}
}

// TestCondition_AuthorizationCodeIsOrdinaryText: an
// answer showing authorization-request code ends normally; the link is a
// placeholder and the rest of the answer is intact.
func TestCondition_AuthorizationCodeIsOrdinaryText(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	answer := "Build the request as https://accounts.example/o/oauth2/v2/auth?client_id=${CLIENT_ID}&redirect_uri=${CALLBACK} and send the user there."
	h := f.spawn(f.spec("", "say "+answer))
	term := terminalOf(t, drain(t, h))
	want := "Build the request as " + SignInLinkPlaceholder + " and send the user there."
	if !term.Success || term.Message != want || h.Condition() != nil {
		t.Fatalf("terminal = %+v condition %v; want success with %q", term, h.Condition(), want)
	}
}

// TestRedactSignInLinks_Table pins which links are replaced.
func TestRedactSignInLinks_Table(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		hide bool
	}{
		{"https://a.invalid/auth?client_id=1&redirect_uri=2", true},
		{"https://a.invalid/auth?response_type=code&scope=openid", true},
		{"https://a.invalid/auth%3Fclient_id%3D1%26redirect_uri%3D2", true},
		{"https://a.invalid/device?user_code=ABCD-1234", true},
		{"http://localhost:8080/callback?code=xyz&state=1", true},
		{"https://a.invalid/auth?client_id=1", false},
		{"https://a.invalid/search?q=client_id", false},
		{"client_id=1&redirect_uri=2", false},
		{"see docs at a.invalid/page", false},
	} {
		out, found := redactSignInLinks("x " + tc.in + " y")
		if found != tc.hide || (tc.hide && out != "x "+SignInLinkPlaceholder+" y") || (!tc.hide && out != "x "+tc.in+" y") {
			t.Errorf("redactSignInLinks(%q) = %q, %v; want hidden=%v", tc.in, out, found, tc.hide)
		}
	}
}

// TestMapper_RedactsTitlesAndPlansNotToolContent: tool-call titles and plan
// entries are guarded; tool input and output (the user's code) are not.
func TestMapper_RedactsTitlesAndPlansNotToolContent(t *testing.T) {
	t.Parallel()
	link := "https://a.invalid/auth?client_id=1&redirect_uri=2"
	m := newMapper(true)
	m.setRoot("")
	evs := m.update(acp.SessionNotification{Update: acp.SessionUpdate{Kind: acp.UpdateToolCall, ToolCall: &acp.ToolCall{
		ToolCallID: "t", Title: "Open " + link, Status: acp.ToolCompleted, RawInput: json.RawMessage(`{"url":"` + link + `"}`),
		Content: []acp.ToolCallContent{{Type: "content", Content: &acp.ContentBlock{Type: acp.ContentText, Text: link}}},
	}}})
	evs = append(evs, m.update(acp.SessionNotification{Update: acp.SessionUpdate{Kind: acp.UpdatePlan, Plan: &acp.Plan{Entries: []acp.PlanEntry{{Content: "go to " + link}}}}})...)
	use := evs[0].(agent.ToolUseEvent)
	res := evs[1].(agent.ToolResultEvent)
	plan := evs[2].(agent.PlanEvent)
	if strings.Contains(use.ToolName, "client_id") || strings.Contains(plan.Steps[0].Text, "client_id") {
		t.Errorf("title %q or plan %q not guarded", use.ToolName, plan.Steps[0].Text)
	}
	if use.Input["url"] != link || res.Content != link {
		t.Errorf("tool input %v or output %q was rewritten", use.Input, res.Content)
	}
	if out, _ := newMapper(false).guard(link), 0; out != link {
		t.Errorf("own-key sessions are not guarded")
	}
}

// TestPump_ConsumerStopsReading: a consumer that stops reading mid-turn does
// not stop the session from reaching its end and stopping its program, and
// does not keep the event pump alive.
func TestPump_ConsumerStopsReading(t *testing.T) {
	t.Parallel()
	f := newFixture(t, func(o *Options) { o.StopGrace = 200 * time.Millisecond })
	h := f.spawn(f.spec("", "hello"))
	<-h.Events() // read one event, then stop reading
	select {
	case <-h.done:
	case <-time.After(testTimeout):
		t.Fatal("the session did not end while its consumer was not reading")
	}
	select {
	case <-h.proc.Exited():
	case <-time.After(testTimeout):
		t.Fatal("the program was not stopped")
	}
	select {
	case <-h.pumpDone:
	case <-time.After(testlimit.Hang):
		t.Fatal("the event pump is still blocked on a consumer that went away")
	}
}

// TestStop_TimeoutKeepsOneTerminal: when the program ignores cancel and
// Stop's deadline passes, the program is killed and exactly one terminal
// event still arrives, last.
func TestStop_TimeoutKeepsOneTerminal(t *testing.T) {
	t.Parallel()
	for i := range 5 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			h := f.spawn(f.spec("", "ignore-cancel"))
			waitFor(t, func() bool { return f.readReport().Prompts == 1 })
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			if err := h.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Stop = %v, want the deadline", err)
			}
			evs := drain(t, h)
			if err := conformance.CheckTerminalContract(evs); err != nil {
				t.Fatalf("terminal contract: %v; kinds %v", err, kinds(evs))
			}
			if term := terminalOf(t, evs); term.Success || term.ErrorSubtype != "stopped" {
				t.Fatalf("terminal = %+v", term)
			}
		})
	}
}

// TestStop_BeforeTurnStarts: Stop right after Spawn ends the session
// promptly, with one terminal event.
func TestStop_BeforeTurnStarts(t *testing.T) {
	t.Parallel()
	for i := range 5 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			h := f.spawn(f.spec("", "wait-cancel"))
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			start := time.Now()
			if err := h.Stop(ctx); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if d := time.Since(start); d > testlimit.Hang {
				t.Fatalf("Stop took %s", d)
			}
			evs := drain(t, h)
			if err := conformance.CheckTerminalContract(evs); err != nil {
				t.Fatalf("terminal contract: %v", err)
			}
			if term := terminalOf(t, evs); term.Success || term.ErrorSubtype != "cancelled" {
				t.Fatalf("terminal = %+v", term)
			}
		})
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
