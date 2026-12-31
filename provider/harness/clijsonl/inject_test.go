package clijsonl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

// fakeMultiCLI returns a /bin/sh script that emits one body for the
// initial spawn (no --resume argv) and a different body for `claude
// --resume <id>` invocations. Used to drive Inject() tests where we
// need both the parent and the resume subprocess to produce
// distinguishable JSONL streams.
//
// Both bodies are interpolated via heredoc — embed only literal
// lines; no shell-special characters that would need escaping.
func fakeMultiCLI(t *testing.T, parentBody, resumeBody, traceFile string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake CLI uses /bin/sh; skip on windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "fake-claude-multi.sh")
	// The script writes argv to traceFile so tests can assert on the
	// flags the provider passed for resume invocations.
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + traceFile + "\n" +
		"case \" $* \" in\n" +
		"  *' --resume '*)\n" +
		"    cat <<'CLAUDE_RESUME_EOF'\n" +
		resumeBody + "\n" +
		"CLAUDE_RESUME_EOF\n" +
		"    ;;\n" +
		"  *)\n" +
		"    cat <<'CLAUDE_PARENT_EOF'\n" +
		parentBody + "\n" +
		"CLAUDE_PARENT_EOF\n" +
		"    ;;\n" +
		"esac\n"
	if err := testexec.WriteFile(path, []byte(script), 0o600); err != nil { //nolint:gosec // test fixture script needs exec bit
		t.Fatalf("write fake cli: %v", err)
	}
	if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec // test fixture script needs exec bit
		t.Fatalf("chmod fake cli: %v", err)
	}
	return path
}

func TestHandle_Inject_HappyPath(t *testing.T) {
	t.Parallel()

	traceFile := filepath.Join(t.TempDir(), "argv-trace.log")
	parentBody := `{"type":"system","subtype":"init","session_id":"sess-inject-1"}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Turn 1."}]}}
{"type":"result","subtype":"success","is_error":false,"num_turns":1,"total_cost_usd":0.001,"usage":{"input_tokens":5,"output_tokens":2}}`
	resumeBody := `{"type":"system","subtype":"init","session_id":"sess-inject-1"}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Turn 2 (resumed)."}]}}
{"type":"result","subtype":"success","is_error":false,"num_turns":1,"total_cost_usd":0.001,"usage":{"input_tokens":4,"output_tokens":3}}`
	cli := fakeMultiCLI(t, parentBody, resumeBody, traceFile)

	h := spawnFake(t, cli, agent.Spec{Prompt: "first turn"})
	defer func() { _ = h.Stop(t.Context()) }()

	// Drain parent's events: init + assistant + result. Then call
	// Inject and continue draining the resume subprocess's events.
	parentEvents := drainUntilResult(t, h)
	if len(parentEvents) != 3 {
		t.Fatalf("parent events = %d, want 3 (init+assistant+result): %v", len(parentEvents), parentEvents)
	}
	if h.SessionID() != "sess-inject-1" {
		t.Fatalf("SessionID = %q after parent, want sess-inject-1", h.SessionID())
	}

	if err := h.Inject(t.Context(), "follow up please"); err != nil {
		t.Fatalf("Inject: %v", err)
	}

	// Drain the resume subprocess's events: init + assistant + result.
	resumeEvents := drainUntilResult(t, h)
	if len(resumeEvents) != 3 {
		t.Fatalf("resume events = %d, want 3: %v", len(resumeEvents), resumeEvents)
	}
	if at, ok := resumeEvents[1].(agent.AssistantTextEvent); !ok || !strings.Contains(at.Text, "Turn 2") {
		t.Errorf("resume assistant event mismatch: %#v", resumeEvents[1])
	}

	// Verify the resume subprocess was invoked with --resume <session-id>.
	traceBytes, err := os.ReadFile(traceFile) //nolint:gosec // traceFile is a temp path created in this test
	if err != nil {
		t.Fatalf("read argv trace: %v", err)
	}
	trace := string(traceBytes)
	if !strings.Contains(trace, "--resume sess-inject-1") {
		t.Errorf("argv trace missing '--resume sess-inject-1': %q", trace)
	}
}

func TestHandle_Inject_ChildEnvSanitized(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake CLI uses /bin/sh; skip on windows")
	}
	t.Setenv("ATTACH_TOKEN", "parent-secret")
	t.Setenv("ATTACH_TOKEN_FILE", "/parent/token")
	t.Setenv("ATTACH_URL", "wss://parent.invalid/v1/rooms/room-1")

	report := filepath.Join(t.TempDir(), "env-report.log")
	dir := t.TempDir()
	path := filepath.Join(dir, "env-check-claude.sh")
	script := "#!/bin/sh\n" +
		"mode=parent\n" +
		"case \" $* \" in *' --resume '*) mode=resume ;; esac\n" +
		"status=leaked\n" +
		"if [ \"${ATTACH_TOKEN+x}${ATTACH_TOKEN_FILE+x}${ATTACH_URL+x}\" = \"\" ] && [ \"$SAFE_CHILD_ENV\" = \"present\" ]; then status=clean; fi\n" +
		"printf '%s:%s\\n' \"$mode\" \"$status\" >> " + report + "\n" +
		"printf '%s\\n' '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"sess-env-1\"}'\n" +
		"printf '%s\\n' '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"num_turns\":1,\"usage\":{}}'\n"
	if err := testexec.WriteFile(path, []byte(script), 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatalf("write fake cli: %v", err)
	}
	if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec // test fixture script needs exec bit
		t.Fatalf("chmod fake cli: %v", err)
	}

	h := spawnFake(t, path, agent.Spec{
		Prompt: "first turn",
		Env: map[string]string{
			"ATTACH_TOKEN":      "spec-secret",
			"ATTACH_TOKEN_FILE": "/spec/token",
			"ATTACH_URL":        "wss://spec.invalid/v1/rooms/room-1",
			"SAFE_CHILD_ENV":    "present",
		},
	})
	defer func() { _ = h.Stop(t.Context()) }()

	_ = drainUntilResult(t, h)
	if err := h.Inject(t.Context(), "follow up"); err != nil {
		t.Fatalf("Inject: %v", err)
	}
	_ = drainUntilResult(t, h)

	body, err := os.ReadFile(report) //nolint:gosec // report is a test-owned temp file
	if err != nil {
		t.Fatalf("read env report: %v", err)
	}
	if got, want := strings.TrimSpace(string(body)), "parent:clean\nresume:clean"; got != want {
		t.Fatalf("child env report:\n got: %q\nwant: %q", got, want)
	}
}

func TestHandle_Inject_BeforeInit_Errors(t *testing.T) {
	t.Parallel()

	// Use a CLI that sleeps before emitting anything, so the
	// SessionID never gets captured before we call Inject.
	dir := t.TempDir()
	path := filepath.Join(dir, "slow-init-claude.sh")
	script := "#!/bin/sh\nsleep 600\n"
	if err := testexec.WriteFile(path, []byte(script), 0o600); err != nil { //nolint:gosec // test fixture script needs exec bit
		t.Fatalf("write: %v", err)
	}
	if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec // test fixture script needs exec bit
		t.Fatalf("chmod fake cli: %v", err)
	}
	h := spawnFake(t, path, agent.Spec{Prompt: "x"})
	defer func() { _ = h.Stop(t.Context()) }()

	err := h.Inject(t.Context(), "too early")
	if err == nil {
		t.Fatal("Inject before InitEvent should error")
	}
	if !errors.Is(err, ErrSessionNotReady) {
		t.Errorf("Inject error %v should wrap ErrSessionNotReady", err)
	}
}

func TestHandle_Inject_InFlightConflict_Errors(t *testing.T) {
	t.Parallel()

	traceFile := filepath.Join(t.TempDir(), "argv-trace.log")
	parentBody := `{"type":"system","subtype":"init","session_id":"sess-inflight-1"}
{"type":"result","subtype":"success","is_error":false,"num_turns":0,"usage":{}}`
	// Resume body waits for the release file so the first Inject is still
	// running when the second one fires. The script's case branch handles
	// this: when --resume is present, wait before emitting events.
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	path := filepath.Join(dir, "slow-resume-claude.sh")
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + traceFile + "\n" +
		"case \" $* \" in\n" +
		"  *' --resume '*)\n" +
		"    while [ -e \"$0\" ] && [ ! -e '" + release + "' ]; do sleep 0.05; done\n" +
		"    echo '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"sess-inflight-1\"}'\n" +
		"    echo '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"num_turns\":1,\"usage\":{}}'\n" +
		"    ;;\n" +
		"  *)\n" +
		"    cat <<'PARENT_EOF'\n" +
		parentBody + "\n" +
		"PARENT_EOF\n" +
		"    ;;\n" +
		"esac\n"
	if err := testexec.WriteFile(path, []byte(script), 0o600); err != nil { //nolint:gosec // test fixture script needs exec bit
		t.Fatalf("write: %v", err)
	}
	if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec // test fixture script needs exec bit
		t.Fatalf("chmod fake cli: %v", err)
	}
	h := spawnFake(t, path, agent.Spec{Prompt: "x"})
	defer func() { _ = h.Stop(t.Context()) }()

	// Wait for parent init so SessionID is captured.
	_ = drainUntilResult(t, h)
	if h.SessionID() == "" {
		t.Fatal("SessionID empty after parent drain")
	}

	// Fire first Inject in a goroutine; the slow resume keeps it in flight
	// until the release.
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- h.Inject(t.Context(), "first")
	}()

	// Spin briefly to let the goroutine acquire injectInFlight.
	deadline := time.Now().Add(testlimit.Hang)
	for time.Now().Before(deadline) && !h.injectInFlight.Load() {
		time.Sleep(5 * time.Millisecond)
	}
	if !h.injectInFlight.Load() {
		t.Fatal("first Inject did not flip injectInFlight")
	}

	// Second Inject should immediately error.
	err := h.Inject(t.Context(), "second")
	if err == nil {
		t.Fatal("second Inject should error while first is in flight")
	}
	if !errors.Is(err, ErrInjectInFlight) {
		t.Errorf("second Inject error %v should wrap ErrInjectInFlight", err)
	}

	// Drain resume events so the first Inject can complete.
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	go func() { _ = drainUntilResult(t, h) }()

	// Wait for first Inject to complete.
	select {
	case err := <-firstDone:
		if err != nil {
			t.Errorf("first Inject: %v", err)
		}
	case <-time.After(testlimit.Hang):
		t.Fatal("first Inject did not complete")
	}
}

func TestHandle_Inject_CtxCancel_KillsSubprocess(t *testing.T) {
	t.Parallel()

	traceFile := filepath.Join(t.TempDir(), "argv-trace.log")
	parentBody := `{"type":"system","subtype":"init","session_id":"sess-cancel-1"}
{"type":"result","subtype":"success","is_error":false,"num_turns":0,"usage":{}}`
	// The resume subprocess sleeps so we have time to cancel.
	dir := t.TempDir()
	path := filepath.Join(dir, "long-resume-claude.sh")
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + traceFile + "\n" +
		"case \" $* \" in\n" +
		"  *' --resume '*)\n" +
		"    sleep 600\n" +
		"    ;;\n" +
		"  *)\n" +
		"    cat <<'PARENT_EOF'\n" +
		parentBody + "\n" +
		"PARENT_EOF\n" +
		"    ;;\n" +
		"esac\n"
	if err := testexec.WriteFile(path, []byte(script), 0o600); err != nil { //nolint:gosec // test fixture script needs exec bit
		t.Fatalf("write: %v", err)
	}
	if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec // test fixture script needs exec bit
		t.Fatalf("chmod fake cli: %v", err)
	}
	h := spawnFake(t, path, agent.Spec{Prompt: "x"})
	defer func() { _ = h.Stop(t.Context()) }()

	_ = drainUntilResult(t, h)
	if h.SessionID() == "" {
		t.Fatal("SessionID empty")
	}

	injectCtx, cancel := context.WithCancel(t.Context())
	injectDone := make(chan error, 1)
	go func() { injectDone <- h.Inject(injectCtx, "go") }()

	// Wait for the inject to start, then cancel.
	deadline := time.Now().Add(testlimit.Hang)
	for time.Now().Before(deadline) && !h.injectInFlight.Load() {
		time.Sleep(5 * time.Millisecond)
	}
	if !h.injectInFlight.Load() {
		t.Fatal("Inject did not start")
	}
	cancel()

	// Inject should return promptly after cancel.
	select {
	case err := <-injectDone:
		if err == nil {
			t.Fatal("Inject after cancel should return non-nil error")
		}
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Logf("Inject returned %v (expected ctx.Err)", err)
		}
	case <-time.After(stopGracePeriod + 5*time.Second):
		t.Fatal("Inject did not return after ctx cancel + grace period")
	}
}

// drainUntilResult reads from h.Events until a terminal ResultEvent
// or ErrorEvent (with synthetic terminal codes) is observed, then
// returns. Used by Inject tests where the events channel stays open
// after a turn completes (between-turn injection semantic).
func drainUntilResult(t *testing.T, h agent.Handle) []agent.Event {
	t.Helper()
	var got []agent.Event
	deadline := time.NewTimer(testlimit.Hang)
	defer deadline.Stop()
	for {
		select {
		case ev, ok := <-h.Events():
			if !ok {
				return got
			}
			got = append(got, ev)
			if seenTerminal(got) {
				return got
			}
		case <-deadline.C:
			t.Fatalf("drainUntilResult: timed out; got %d events", len(got))
		}
	}
}

func TestContinuationExit(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	const burst = `i=0
while [ "$i" -le 70 ]; do
 echo '{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"progress"}]}}'
 i=$((i+1))
done
`
	// A child that keeps the pipes open until the fixture's directory is gone.
	const lingers = `while [ -e "$0" ]; do sleep 0.1; done`
	const result = `echo '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"usage":{}}'`
	for _, tc := range []struct {
		name, parent, resume string
		success              bool
	}{
		{"silent", "", "exit 0", false},
		{"inherited", "", lingers + " &\n" + result, true},
		{"previous", lingers + " &", result, true},
		{"burst", "", burst + result, true},
		{"burstFailure", "", burst + "exit 7", false},
		{"stop", "", burst + lingers, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cli := filepath.Join(t.TempDir(), "turn")
			script := `#!/bin/sh
case " $* " in
 *" --resume "*)
` + tc.resume + `
 ;;
 *)
 echo '{"type":"system","subtype":"init","session_id":"fixture"}'
` + tc.parent + "\n" + result + `
 ;;
esac
`
			if err := testexec.WriteFile(cli, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			h := spawnFake(t, cli, agent.Spec{Prompt: "start"})
			cleanupNaturalExitHandle(t, h)
			drainUntilResult(t, h)
			ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
			defer cancel()
			injected := make(chan error, 1)
			go func() { injected <- h.Inject(ctx, "continue") }()
			select {
			case err := <-injected:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("continuation blocked before event consumption")
			}
			select {
			case <-h.done:
			case <-ctx.Done():
				t.Fatal("previous process was not collected")
			}
			if tc.name == "stop" {
				if err := h.Stop(ctx); err != nil || h.injectInFlight.Load() || ctx.Err() != nil {
					t.Fatalf("stop did not collect continuation: %v, %v", err, ctx.Err())
				}
				return
			}
			progress := 0
			for {
				select {
				case ev, ok := <-h.Events():
					if _, text := ev.(agent.AssistantTextEvent); text {
						progress++
					}
					if !ok {
						t.Fatal("closed without a turn result")
					}
					if r, ok := ev.(agent.ResultEvent); ok {
						if strings.HasPrefix(tc.resume, burst) && progress != 71 {
							t.Fatalf("received %d progress events, want 71", progress)
						}
						if r.Success != tc.success || (!r.Success && len(r.Errors) == 0) {
							t.Fatalf("unexpected result: %+v", r)
						}
						return
					}
				case <-ctx.Done():
					t.Fatal("no terminal result after continuation exit")
				}
			}
		})
	}
}

func TestInitialExitWithoutOutput(t *testing.T) {
	h := spawnFake(t, fakeCLI(t, ""), agent.Spec{Prompt: "start"})
	cleanupNaturalExitHandle(t, h)
	naturalParentReaped(t, h)
	collect(t, h) // the diagnostic precedes the turn boundary
	select {
	case ev := <-h.Events():
		if r, ok := ev.(agent.ResultEvent); !ok || r.Success || len(r.Errors) == 0 {
			t.Fatalf("expected failed turn, got %#v", ev)
		}
	default:
		t.Fatal("missing turn boundary after diagnostic")
	}
}

func TestInitialScanFailure(t *testing.T) {
	const success = `{"type":"result","subtype":"success","is_error":false,"num_turns":1,"usage":{}}` + "\n"
	for _, prefix := range []string{"", success} {
		h := spawnFake(t, fakeCLI(t, prefix+strings.Repeat("x", 4<<20)), agent.Spec{Prompt: "start"})
		cleanupNaturalExitHandle(t, h)
		naturalParentReaped(t, h)
		// The reader is done. Expect one diagnostic and exactly one result.
		var events []agent.Event
		for len(h.Events()) > 0 {
			events = append(events, <-h.Events())
		}
		if len(events) != 2 {
			t.Fatalf("expected scan diagnostic and one result, got %#v", events)
		}
		first, second := events[0], events[1]
		if prefix != "" {
			first, second = second, first // the real result preceded the oversized line
		}
		diag, ok := first.(agent.ErrorEvent)
		if !ok || diag.Code != "stdout_scan" || !strings.Contains(diag.Message, "token too long") {
			t.Fatalf("expected scan diagnostic, got %#v", first)
		}
		r, ok := second.(agent.ResultEvent)
		if !ok || r.Success != (prefix != "") {
			t.Fatalf("unexpected result: %#v", second)
		}
		if !r.Success && (r.ErrorSubtype != diag.Code || len(r.Errors) != 1 || r.Errors[0] != diag.Message) {
			t.Fatalf("missing scan failure details: %#v", r)
		}
	}
}
