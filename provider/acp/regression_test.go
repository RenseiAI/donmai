package acp_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/provider/acp"
)

// initializeResult completes initialize with a full result object.
func (p *pipeAgent) initializeResult(result string) {
	p.t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := p.client.Initialize(context.Background())
		done <- err
	}()
	m := p.recv()
	p.send(`{"jsonrpc":"2.0","id":` + string(m["id"]) + `,"result":` + result + `}`)
	if err := <-done; err != nil {
		p.t.Fatalf("initialize: %v", err)
	}
}

// recvWhere returns the next client frame that matches, skipping others.
func (p *pipeAgent) recvWhere(match func(map[string]json.RawMessage) bool) map[string]json.RawMessage {
	p.t.Helper()
	for {
		if m := p.recv(); match(m) {
			return m
		}
	}
}

func hasID(id string) func(map[string]json.RawMessage) bool {
	return func(m map[string]json.RawMessage) bool { return string(m["id"]) == id && m["method"] == nil }
}

// TestShutdownHonoursDeadlineWithBlockedWrite: an agent that stops reading
// its input lets a large write fill the pipe. Shutdown must still kill it
// by its deadline, and the blocked call must fail with ErrClosed.
func TestShutdownHonoursDeadlineWithBlockedWrite(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^$") //nolint:gosec // re-executes this test binary as the stub agent
	cmd.Env = append(os.Environ(), stubAgentEnv+"=deaf")
	p, err := acp.Start(cmd, baseOptions(newRecorder()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })

	callErr := make(chan error, 1)
	go func() {
		callErr <- p.Call(context.Background(), "_test/big", map[string]string{"b": strings.Repeat("x", 4<<20)}, nil)
	}()
	time.Sleep(300 * time.Millisecond) // let the write fill the pipe and block

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		_ = p.Shutdown(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(testlimit.Hang):
		t.Fatal("Shutdown still blocked 5s after a 500ms deadline")
	}
	select {
	case <-p.Exited():
	default:
		t.Fatal("agent not killed by Shutdown")
	}
	select {
	case err := <-callErr:
		if !errors.Is(err, acp.ErrClosed) {
			t.Fatalf("blocked call error %v, want ErrClosed", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("blocked call never returned")
	}
}

// TestShutdownEndsCallsWhenGrandchildHoldsOutput: the agent exits but a
// child it started keeps the output pipe open. Exited closes; calls stay
// pending until Shutdown, which then ends them.
func TestShutdownEndsCallsWhenGrandchildHoldsOutput(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^$") //nolint:gosec // re-executes this test binary as the stub agent
	cmd.Env = append(os.Environ(), stubAgentEnv+"=grandchild")
	p, err := acp.Start(cmd, baseOptions(newRecorder()))
	if err != nil {
		t.Fatal(err)
	}
	callErr := make(chan error, 1)
	go func() { callErr <- p.Call(context.Background(), "_test/x", nil, nil) }()
	select {
	case <-p.Exited():
	case <-time.After(testTimeout):
		t.Fatal("agent did not exit")
	}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	_ = p.Shutdown(ctx)
	select {
	case err := <-callErr:
		if !errors.Is(err, acp.ErrClosed) {
			t.Fatalf("call error %v, want ErrClosed", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("call still pending after Shutdown")
	}
}

// TestCancelOutsideTurnDoesNotReachNextTurn: a Cancel sent while no turn
// runs must not answer the next turn's permission requests.
func TestCancelOutsideTurnDoesNotReachNextTurn(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	pa := newPipeAgent(t, func(o *acp.Options) {
		o.RequestPermission = func(_ context.Context, req acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
			calls.Add(1)
			return acp.Selected(req.Options[0].OptionID), nil
		}
	})
	pa.initialize(`{}`)
	if err := pa.client.Cancel("s1"); err != nil {
		t.Fatal(err)
	}
	if m := pa.recv(); str(m["method"]) != acp.MethodSessionCancel {
		t.Fatalf("expected session/cancel, got %v", m)
	}
	assertNextTurnAsksHandler(t, pa, &calls)
}

// TestCancelBetweenLastUpdateAndAnswer: the stop arrives after the turn's
// last update but before its answer. The turn ends normally, and the next
// turn's permission requests still reach the handler.
func TestCancelBetweenLastUpdateAndAnswer(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	pa := newPipeAgent(t, func(o *acp.Options) {
		o.RequestPermission = func(_ context.Context, req acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
			calls.Add(1)
			return acp.Selected(req.Options[0].OptionID), nil
		}
	})
	pa.initialize(`{}`)
	done := make(chan error, 1)
	go func() {
		_, err := pa.client.Prompt(context.Background(), acp.PromptRequest{SessionID: "s1", Prompt: text("first")})
		done <- err
	}()
	pr := pa.recv()
	pa.send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}}}`)
	pa.rec.waitText(t, "done")
	if err := pa.client.Cancel("s1"); err != nil {
		t.Fatal(err)
	}
	if m := pa.recv(); str(m["method"]) != acp.MethodSessionCancel {
		t.Fatalf("expected session/cancel, got %v", m)
	}
	pa.send(`{"jsonrpc":"2.0","id":` + string(pr["id"]) + `,"result":{"stopReason":"end_turn"}}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertNextTurnAsksHandler(t, pa, &calls)
}

func assertNextTurnAsksHandler(t *testing.T, pa *pipeAgent, calls *atomic.Int32) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := pa.client.Prompt(context.Background(), acp.PromptRequest{SessionID: "s1", Prompt: text("next turn")})
		done <- err
	}()
	pr := pa.recv()
	pa.send(`{"jsonrpc":"2.0","id":"perm-next","method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"t1"},"options":[{"optionId":"ok","name":"OK","kind":"allow_once"}]}}`)
	ans := pa.recvWhere(hasID(`"perm-next"`))
	pa.send(`{"jsonrpc":"2.0","id":` + string(pr["id"]) + `,"result":{"stopReason":"end_turn"}}`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || !strings.Contains(string(ans["result"]), `"selected"`) {
		t.Fatalf("next turn's permission answered %s with %d handler calls", ans["result"], calls.Load())
	}
}

// TestSlowPermissionHandlerAndCancel: a handler that returns after Cancel
// must not produce a second answer.
func TestSlowPermissionHandlerAndCancel(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 1)
	returned := make(chan struct{})
	pa := newPipeAgent(t, func(o *acp.Options) {
		o.RequestPermission = func(ctx context.Context, req acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
			entered <- struct{}{}
			<-ctx.Done()
			time.Sleep(20 * time.Millisecond)
			defer close(returned)
			return acp.Selected(req.Options[0].OptionID), nil
		}
	})
	pa.initialize(`{}`)
	go func() {
		_, _ = pa.client.Prompt(context.Background(), acp.PromptRequest{SessionID: "s1", Prompt: text("go")})
	}()
	pr := pa.recv()
	pa.send(`{"jsonrpc":"2.0","id":"perm-1","method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"t1"},"options":[{"optionId":"ok","name":"OK","kind":"allow_once"}]}}`)
	<-entered
	go func() { _ = pa.client.Cancel("s1") }()
	<-returned
	var answers, cancels int
	hang := time.After(testTimeout)
	var quiet <-chan time.Time
	for collecting := true; collecting; {
		if quiet == nil && answers > 0 && cancels > 0 {
			quiet = time.After(200 * time.Millisecond) // for a second one of either
		}
		select {
		case m := <-pa.frames:
			switch {
			case string(m["id"]) == `"perm-1"`:
				answers++
				if !strings.Contains(string(m["result"]), `"cancelled"`) {
					t.Fatalf("answer %s, want cancelled", m["result"])
				}
			case str(m["method"]) == acp.MethodSessionCancel:
				cancels++
			}
		case <-quiet:
			collecting = false
		case <-hang:
			collecting = false
		}
	}
	if answers != 1 || cancels != 1 {
		t.Fatalf("%d answers and %d session/cancel frames, want 1 and 1", answers, cancels)
	}
	pa.send(`{"jsonrpc":"2.0","id":` + string(pr["id"]) + `,"result":{"stopReason":"cancelled"}}`)
}

// TestManyConcurrentCallsAnsweredShuffled: each of 200 concurrent calls
// gets its own answer whatever the order.
func TestManyConcurrentCallsAnsweredShuffled(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	const n = 200
	type result struct {
		i    int
		echo string
		err  error
	}
	out := make(chan result, n)
	for i := range n {
		go func() {
			var r struct {
				Echo string `json:"echo"`
			}
			err := pa.client.Call(context.Background(), "_test/echo", map[string]int{"i": i}, &r)
			out <- result{i, r.Echo, err}
		}()
	}
	type req struct {
		id string
		i  int
	}
	reqs := make([]req, 0, n)
	for len(reqs) < n {
		m := pa.recv()
		var p struct {
			I int `json:"i"`
		}
		_ = json.Unmarshal(m["params"], &p)
		reqs = append(reqs, req{string(m["id"]), p.I})
	}
	rand.Shuffle(len(reqs), func(a, b int) { reqs[a], reqs[b] = reqs[b], reqs[a] })
	for _, r := range reqs {
		pa.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"echo":"v%d"}}`, r.id, r.i))
	}
	for range n {
		r := <-out
		if r.err != nil || r.echo != fmt.Sprintf("v%d", r.i) {
			t.Fatalf("call %d got %q, %v", r.i, r.echo, r.err)
		}
	}
}

// TestOutputClosedFailsEveryPendingCall: when the agent's output ends,
// every call in flight fails with ErrClosed at once.
func TestOutputClosedFailsEveryPendingCall(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	errs := make(chan error, 10)
	for range 10 {
		go func() { errs <- pa.client.Call(context.Background(), "_test/x", nil, nil) }()
	}
	for range 10 {
		pa.recv()
	}
	_ = pa.toCl.Close()
	for range 10 {
		select {
		case err := <-errs:
			if !errors.Is(err, acp.ErrClosed) {
				t.Fatalf("error %v, want ErrClosed", err)
			}
		case <-time.After(testTimeout):
			t.Fatal("pending call hung after the agent's output closed")
		}
	}
}

type panickingTerminal struct{ fakeTerminal }

func (panickingTerminal) Create(context.Context, acp.CreateTerminalRequest) (string, error) {
	panic("terminal boom")
}

// TestCallbackPanicsAreContained: a panic in any caller callback is
// recovered, reported, and the connection keeps working.
func TestCallbackPanicsAreContained(t *testing.T) {
	t.Parallel()
	update := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}}}}`
	cases := []struct {
		name       string
		mutate     func(*acp.Options)
		trigger    string
		wantAnswer bool
		wantReport string
	}{
		{
			name: "update handler",
			mutate: func(o *acp.Options) {
				next := o.OnUpdate
				o.OnUpdate = func(n acp.SessionNotification) {
					if n.Update.Chunk.Content.Text == "boom" {
						panic("update boom")
					}
					next(n)
				}
			},
			trigger:    fmt.Sprintf(update, "boom"),
			wantReport: "OnUpdate",
		},
		{
			name: "unknown-message hook",
			mutate: func(o *acp.Options) {
				o.OnUnknown = func(acp.UnknownMessage) { panic("unknown boom") }
			},
			trigger:    `{"jsonrpc":"2.0","method":"_vendor/ping"}`,
			wantReport: "OnUnknown",
		},
		{
			name: "protocol-error hook",
			mutate: func(o *acp.Options) {
				o.OnProtocolError = func(error) { panic("hook boom") }
			},
			trigger: "not json",
		},
		{
			name: "permission handler",
			mutate: func(o *acp.Options) {
				o.RequestPermission = func(context.Context, acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
					panic("permission boom")
				}
			},
			trigger:    `{"jsonrpc":"2.0","id":"r1","method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"t"},"options":[]}}`,
			wantAnswer: true,
			wantReport: "handler for session/request_permission",
		},
		{
			name: "file handler",
			mutate: func(o *acp.Options) {
				o.ReadTextFile = func(context.Context, acp.ReadTextFileRequest) (string, error) { panic("file boom") }
			},
			trigger:    `{"jsonrpc":"2.0","id":"r1","method":"fs/read_text_file","params":{"sessionId":"s1","path":"/x"}}`,
			wantAnswer: true,
			wantReport: "handler for fs/read_text_file",
		},
		{
			name:       "terminal handler",
			mutate:     func(o *acp.Options) { o.Terminal = panickingTerminal{} },
			trigger:    `{"jsonrpc":"2.0","id":"r1","method":"terminal/create","params":{"sessionId":"s1","command":"ls"}}`,
			wantAnswer: true,
			wantReport: "handler for terminal/create",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pa := newPipeAgent(t, tc.mutate)
			pa.send(tc.trigger)
			if tc.wantAnswer {
				m := pa.recvWhere(hasID(`"r1"`))
				if got := string(m["error"]); !strings.Contains(got, `"code":-32603`) || strings.Contains(got, "boom") {
					t.Fatalf("answer %s, want an internal error without the panic value", got)
				}
			}
			// The connection still delivers updates.
			pa.send(fmt.Sprintf(update, "after"))
			pa.rec.waitText(t, "after")
			if pa.client.Err() != nil || pa.client.Stats().CallbackPanics != 1 {
				t.Fatalf("err %v, stats %+v", pa.client.Err(), pa.client.Stats())
			}
			if tc.wantReport != "" {
				pa.rec.mu.Lock()
				var got *acp.CallbackPanicError
				for _, e := range pa.rec.protoErrs {
					errors.As(e, &got)
				}
				pa.rec.mu.Unlock()
				if got == nil || got.Callback != tc.wantReport {
					t.Fatalf("reported panic %+v, want callback %q", got, tc.wantReport)
				}
			}
		})
	}
}

// TestAbandonedRequestsAreBounded: the client remembers at most
// MaxAbandonedRequests abandoned ids, forgetting the oldest first.
func TestAbandonedRequestsAreBounded(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	const extra = 5
	ids := make(chan string, acp.MaxAbandonedRequests+extra)
	go func() {
		for m := range pa.frames {
			if str(m["method"]) == "_test/abandon" {
				ids <- string(m["id"])
			}
		}
	}()
	done, cancel := context.WithCancel(context.Background())
	cancel()
	for range acp.MaxAbandonedRequests + extra {
		if err := pa.client.Call(done, "_test/abandon", nil, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("error %v, want context.Canceled", err)
		}
	}
	var all []string
	for range acp.MaxAbandonedRequests + extra {
		all = append(all, <-ids)
	}
	// The oldest id was forgotten: its answer is unmatched. The newest is
	// still remembered: its answer is late.
	pa.send(`{"jsonrpc":"2.0","id":` + all[0] + `,"result":{}}`)
	pa.send(`{"jsonrpc":"2.0","id":` + all[len(all)-1] + `,"result":{}}`)
	deadline := time.Now().Add(testTimeout)
	for {
		st := pa.client.Stats()
		if st.UnmatchedResponses == 1 && st.LateResponses == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("stats %+v, want 1 unmatched and 1 late", st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestAuthenticateRefusesTerminalMethod(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	pa.initializeResult(`{"protocolVersion":1,"authMethods":[{"id":"term","name":"Sign in from a terminal","type":"terminal","args":["--login"]},{"id":"key","name":"Key"}]}`)
	if err := pa.client.Authenticate(context.Background(), "term"); !errors.Is(err, acp.ErrTerminalAuthMethod) {
		t.Fatalf("error %v, want ErrTerminalAuthMethod", err)
	}
	pa.expectSilence(50 * time.Millisecond)
	go func() { _ = pa.client.Authenticate(context.Background(), "key") }()
	if m := pa.recv(); str(m["method"]) != acp.MethodAuthenticate {
		t.Fatalf("agent-type method not sent: %v", m)
	}
}

// TestMalformedKnownUpdateIsReportedWithRaw: a known update kind with a
// wrong field type is not delivered, but its raw JSON reaches the caller.
func TestMalformedKnownUpdateIsReportedWithRaw(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	pa.send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":"many","size":10}}}`)
	pa.send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"next"}}}}`)
	pa.rec.waitText(t, "next")
	pa.rec.mu.Lock()
	defer pa.rec.mu.Unlock()
	var ude *acp.UpdateDecodeError
	for _, e := range pa.rec.protoErrs {
		errors.As(e, &ude)
	}
	if ude == nil || ude.SessionID != "s1" || ude.Kind != acp.UpdateUsage || !strings.Contains(string(ude.Raw), `"used":"many"`) {
		t.Fatalf("reported %+v", ude)
	}
}

func TestUnhandledAgentRequestsGetMethodNotFound(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	pa.initialize(`{}`)
	for _, method := range []string{"fs/read_text_file", "fs/write_text_file", "terminal/create", "elicitation/create", "_x/y"} {
		pa.send(`{"jsonrpc":"2.0","id":"u","method":"` + method + `","params":{"sessionId":"s1","path":"/etc/hosts"}}`)
		if a := pa.recv(); !strings.Contains(string(a["error"]), `"code":-32601`) {
			t.Fatalf("%s answered %v", method, a)
		}
	}
	if pa.client.Err() != nil {
		t.Fatal(pa.client.Err())
	}
}

func TestRootedReaderEscapes(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(root, "sub"), outside} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o600))
	must(os.WriteFile(filepath.Join(root, "ok"), []byte("ok"), 0o600))
	must(os.Symlink(outside, filepath.Join(root, "dirlink")))
	must(os.Symlink("../../outside/secret", filepath.Join(root, "sub", "rel")))
	linkRoot := filepath.Join(base, "linkroot")
	must(os.Symlink(root, linkRoot))

	r, err := acp.NewRootedReader(root)
	must(err)
	lr, err := acp.NewRootedReader(linkRoot)
	must(err)
	cases := []struct {
		name   string
		reader *acp.RootedReader
		path   string
		want   string // empty: must fail
	}{
		{"plain file", r, filepath.Join(root, "ok"), "ok"},
		{"directory symlink out", r, filepath.Join(root, "dirlink", "secret"), ""},
		{"relative symlink out", r, filepath.Join(root, "sub", "rel"), ""},
		{"dot-dot out", r, root + "/sub/../../outside/secret", ""},
		{"absolute elsewhere", r, filepath.Join(outside, "secret"), ""},
		{"the root itself", r, root, ""},
		{"through a symlinked root", lr, filepath.Join(linkRoot, "ok"), "ok"},
		{"symlinked root, link out", lr, filepath.Join(linkRoot, "dirlink", "secret"), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := tc.reader.ReadTextFile(context.Background(), acp.ReadTextFileRequest{Path: tc.path})
			if tc.want == "" {
				if err == nil || got != "" {
					t.Fatalf("read %q succeeded: %q", tc.path, got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("read %q: %q, %v", tc.path, got, err)
			}
		})
	}
}

// TestProcessCloseStopsAndReapsStalledAgent: Close on a Process whose
// agent stopped reading, with a prompt pending, a permission handler
// running and a large write blocked, kills and reaps the agent and leaves
// no goroutines. Not parallel: it counts goroutines.
func TestProcessCloseStopsAndReapsStalledAgent(t *testing.T) {
	entered := make(chan struct{})
	p, _ := startStub(t, "", func(o *acp.Options) {
		o.RequestPermission = func(ctx context.Context, _ acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
			close(entered)
			<-ctx.Done()
			return acp.Cancelled(), nil
		}
	})
	_, s := startSession(t, p)
	promptErr := make(chan error, 1)
	go func() {
		_, err := p.Prompt(context.Background(), acp.PromptRequest{SessionID: s.SessionID, Prompt: text("stall")})
		promptErr <- err
	}()
	<-entered
	writeErr := make(chan error, 1)
	go func() {
		writeErr <- p.Call(context.Background(), "_test/big", map[string]string{"b": strings.Repeat("x", 4<<20)}, nil)
	}()
	time.Sleep(200 * time.Millisecond) // let the write fill the pipe

	start := time.Now()
	_ = p.Close()
	if took := time.Since(start); took > acp.ProcessCloseGrace+testlimit.Hang {
		t.Fatalf("Close took %s", took)
	}
	select {
	case <-p.Exited():
	default:
		t.Fatal("Close returned before the agent was reaped")
	}
	if err := syscall.Kill(p.Pid(), 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("agent process still present after Close: %v", err)
	}
	for _, ch := range []chan error{promptErr, writeErr} {
		if err := <-ch; !errors.Is(err, acp.ErrClosed) {
			t.Fatalf("call error %v, want ErrClosed", err)
		}
	}
	_ = p.Close() // a second Close returns at once
	waitNoClientGoroutines(t)
}

// TestAbandonedTurnStaysCancelled: after a Prompt's context ends, the
// client sends session/cancel and answers the session's permission
// requests "cancelled" until the agent answers the abandoned turn; a new
// Prompt waits for that answer, then runs a normal permission flow.
func TestAbandonedTurnStaysCancelled(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	pa := newPipeAgent(t, func(o *acp.Options) {
		o.RequestPermission = func(_ context.Context, req acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
			calls.Add(1)
			return acp.Selected(req.Options[0].OptionID), nil
		}
	})
	pa.initialize(`{}`)
	perm := func(id string) string {
		return `{"jsonrpc":"2.0","id":"` + id + `","method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"t1"},"options":[{"optionId":"ok","name":"OK","kind":"allow_once"}]}}`
	}

	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := pa.client.Prompt(ctx, acp.PromptRequest{SessionID: "s1", Prompt: text("first")})
		first <- err
	}()
	abandoned := pa.recv()
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("abandoned prompt error %v", err)
	}
	if m := pa.recv(); str(m["method"]) != acp.MethodSessionCancel {
		t.Fatalf("expected session/cancel after the context ended, got %v", m)
	}

	// The agent is still finishing the stopped turn and asks permission.
	pa.send(perm("p-a"))
	if ans := pa.recvWhere(hasID(`"p-a"`)); !strings.Contains(string(ans["result"]), `"cancelled"`) || calls.Load() != 0 {
		t.Fatalf("permission during abandoned turn answered %s, handler calls %d", ans["result"], calls.Load())
	}

	// A new prompt waits for the abandoned turn's answer.
	second := make(chan error, 1)
	go func() {
		resp, err := pa.client.Prompt(context.Background(), acp.PromptRequest{SessionID: "s1", Prompt: text("second")})
		if err == nil && resp.StopReason != acp.StopEndTurn {
			err = errors.New("stop reason " + resp.StopReason)
		}
		second <- err
	}()
	pa.expectSilence(100 * time.Millisecond)
	pa.send(`{"jsonrpc":"2.0","id":` + string(abandoned["id"]) + `,"result":{"stopReason":"cancelled"}}`)
	next := pa.recv()
	if str(next["method"]) != acp.MethodSessionPrompt {
		t.Fatalf("expected the new prompt after the late answer, got %v", next)
	}
	pa.send(perm("p-b"))
	if ans := pa.recvWhere(hasID(`"p-b"`)); !strings.Contains(string(ans["result"]), `"selected"`) || calls.Load() != 1 {
		t.Fatalf("permission in the new turn answered %s, handler calls %d", ans["result"], calls.Load())
	}
	pa.send(`{"jsonrpc":"2.0","id":` + string(next["id"]) + `,"result":{"stopReason":"end_turn"}}`)
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if st := pa.client.Stats(); st.LateResponses != 1 || st.UnmatchedResponses != 0 {
		t.Fatalf("stats %+v", st)
	}
}

// TestPromptAfterAbandonedTurn covers the ways a wait on an abandoned turn
// ends other than the agent's answer.
func TestPromptAfterAbandonedTurn(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		run  func(t *testing.T, pa *pipeAgent)
	}{
		{"new prompt gives up", func(t *testing.T, pa *pipeAgent) {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			_, err := pa.client.Prompt(ctx, acp.PromptRequest{SessionID: "s1", Prompt: text("again")})
			if !errors.Is(err, acp.ErrAbandonedTurnPending) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("error %v, want ErrAbandonedTurnPending and DeadlineExceeded", err)
			}
			pa.expectSilence(50 * time.Millisecond)
		}},
		{"session closed", func(t *testing.T, pa *pipeAgent) {
			closed := make(chan error, 1)
			go func() { closed <- pa.client.CloseSession(context.Background(), "s1") }()
			m := pa.recv()
			pa.send(`{"jsonrpc":"2.0","id":` + string(m["id"]) + `,"result":{}}`)
			if err := <-closed; err != nil {
				t.Fatal(err)
			}
			go func() {
				_, _ = pa.client.Prompt(context.Background(), acp.PromptRequest{SessionID: "s1", Prompt: text("again")})
			}()
			if m := pa.recv(); str(m["method"]) != acp.MethodSessionPrompt {
				t.Fatalf("prompt after close not sent: %v", m)
			}
		}},
		{"other sessions unaffected", func(t *testing.T, pa *pipeAgent) {
			go func() {
				_, _ = pa.client.Prompt(context.Background(), acp.PromptRequest{SessionID: "s2", Prompt: text("other")})
			}()
			if m := pa.recv(); str(m["method"]) != acp.MethodSessionPrompt {
				t.Fatalf("prompt on another session not sent: %v", m)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pa := newPipeAgent(t, nil)
			pa.initialize(`{"sessionCapabilities":{"close":{}}}`)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				_, _ = pa.client.Prompt(ctx, acp.PromptRequest{SessionID: "s1", Prompt: text("first")})
				close(done)
			}()
			pa.recv()
			cancel()
			<-done
			pa.recv() // session/cancel
			tc.run(t, pa)
		})
	}
}
