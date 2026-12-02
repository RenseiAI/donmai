package acp_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/provider/acp"
)

func TestNewClientRequiresIdentityAndPermissionHandler(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		mutate func(*acp.Options)
	}{
		{"no client name", func(o *acp.Options) { o.ClientInfo.Name = "" }},
		{"no client version", func(o *acp.Options) { o.ClientInfo.Version = "" }},
		{"no permission handler", func(o *acp.Options) { o.RequestPermission = nil }},
		{"negative message limit", func(o *acp.Options) { o.MaxMessageBytes = -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := baseOptions(newRecorder())
			tc.mutate(&opts)
			r, w := io.Pipe()
			defer func() { _ = r.Close(); _ = w.Close() }()
			if c, err := acp.NewClient(r, w, opts); err == nil {
				_ = c.Close()
				t.Fatal("NewClient accepted incomplete options")
			}
		})
	}
}

func TestOutOfOrderResponses(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	pa.initialize(`{}`)

	modeErr := make(chan error, 1)
	go func() { modeErr <- pa.client.SetMode(ctxT(t), "s1", "auto") }()
	first := pa.recv()
	optsErr := make(chan error, 1)
	go func() {
		opts, err := pa.client.SetConfigOption(ctxT(t), "s1", "model", "deep")
		if err == nil && (len(opts) != 1 || opts[0].ID != "model") {
			err = errors.New("wrong config options decoded")
		}
		optsErr <- err
	}()
	second := pa.recv()
	if str(first["method"]) != acp.MethodSessionSetMode || str(second["method"]) != acp.MethodSessionSetConfigOption {
		t.Fatalf("unexpected requests %v / %v", first, second)
	}
	// Answer the later request first.
	pa.send(`{"jsonrpc":"2.0","id":` + string(second["id"]) + `,"result":{"configOptions":[{"id":"model","name":"Model","type":"select","currentValue":"deep","options":[]}]}}`)
	if err := <-optsErr; err != nil {
		t.Fatalf("second request: %v", err)
	}
	select {
	case err := <-modeErr:
		t.Fatalf("first request resolved by the second answer: %v", err)
	default:
	}
	pa.send(`{"jsonrpc":"2.0","id":` + string(first["id"]) + `,"result":{}}`)
	if err := <-modeErr; err != nil {
		t.Fatalf("first request: %v", err)
	}
}

func TestInboundFraming(t *testing.T) {
	t.Parallel()
	update := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}}}`
	cases := []struct {
		name          string
		lines         []string
		wantUpdates   int
		wantMalformed int64
		wantUnmatched int64
	}{
		{name: "plain line", lines: []string{update}, wantUpdates: 1},
		{name: "CRLF ending", lines: []string{update + "\r"}, wantUpdates: 1},
		{name: "blank lines between", lines: []string{"", "   ", update, ""}, wantUpdates: 1},
		{name: "non-JSON banner", lines: []string{"starting agent...", update}, wantUpdates: 1, wantMalformed: 1},
		{name: "JSON that is no message", lines: []string{`{"jsonrpc":"2.0"}`, `[1,2]`, update}, wantUpdates: 1, wantMalformed: 2},
		{name: "update without body", lines: []string{`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1"}}`, update}, wantUpdates: 1, wantMalformed: 1},
		{name: "known kind with a wrong body", lines: []string{`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"plan","entries":"nope"}}}`, update}, wantUpdates: 1, wantMalformed: 1},
		{name: "answer to no request", lines: []string{`{"jsonrpc":"2.0","id":999,"result":{}}`, `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"parse error"}}`, update}, wantUpdates: 1, wantUnmatched: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pa := newPipeAgent(t, nil)
			for _, l := range tc.lines {
				pa.send(l)
			}
			deadline := time.Now().Add(testTimeout)
			for len(pa.rec.snapshot()) < tc.wantUpdates {
				if time.Now().After(deadline) {
					t.Fatal("updates not delivered")
				}
				time.Sleep(5 * time.Millisecond)
			}
			// The update is the last line, so every earlier line was handled.
			st := pa.client.Stats()
			if len(pa.rec.snapshot()) != tc.wantUpdates || st.MalformedFrames != tc.wantMalformed || st.UnmatchedResponses != tc.wantUnmatched {
				t.Fatalf("updates %d, stats %+v", len(pa.rec.snapshot()), st)
			}
			if pa.client.Err() != nil {
				t.Fatalf("connection ended: %v", pa.client.Err())
			}
		})
	}
}

func TestOutboundFramesAreSingleLines(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	pa.initialize(`{}`)
	go func() {
		_, _ = pa.client.Prompt(context.Background(), acp.PromptRequest{SessionID: "s1", Prompt: text("line one\nline two\r\n end")})
	}()
	m := pa.recv() // recv fails the test on a frame that is not one JSON line
	var params acp.PromptRequest
	if err := json.Unmarshal(m["params"], &params); err != nil || params.Prompt[0].Text != "line one\nline two\r\n end" {
		t.Fatalf("prompt text did not survive framing: %+v %v", params, err)
	}
	if string(m["jsonrpc"]) != `"2.0"` {
		t.Fatalf("jsonrpc member %s", m["jsonrpc"])
	}
}

func TestCapabilityGuardsSendNothing(t *testing.T) {
	t.Parallel()
	abs := t.TempDir()
	cases := []struct {
		name string
		call func(c *acp.Client) error
	}{
		{"session/load without loadSession", func(c *acp.Client) error {
			_, err := c.LoadSession(context.Background(), acp.LoadSessionRequest{SessionID: "s", Cwd: abs})
			return err
		}},
		{"session/resume without resume", func(c *acp.Client) error {
			_, err := c.ResumeSession(context.Background(), acp.LoadSessionRequest{SessionID: "s", Cwd: abs})
			return err
		}},
		{"session/list without list", func(c *acp.Client) error {
			_, err := c.ListSessions(context.Background(), acp.ListSessionsRequest{})
			return err
		}},
		{"session/close without close", func(c *acp.Client) error { return c.CloseSession(context.Background(), "s") }},
		{"additional directories", func(c *acp.Client) error {
			_, err := c.NewSession(context.Background(), acp.NewSessionRequest{Cwd: abs, AdditionalDirectories: []string{abs}})
			return err
		}},
		{"http MCP server", func(c *acp.Client) error {
			_, err := c.NewSession(context.Background(), acp.NewSessionRequest{Cwd: abs, MCPServers: []acp.MCPServer{{Type: acp.MCPTransportHTTP, Name: "m", URL: "http://127.0.0.1:1"}}})
			return err
		}},
		{"system prompt", func(c *acp.Client) error {
			_, err := c.NewSession(context.Background(), acp.NewSessionRequest{Cwd: abs, SystemPrompt: &acp.SystemPrompt{Mode: acp.SystemPromptAppend, Content: text("x")}})
			return err
		}},
		{"image prompt", func(c *acp.Client) error {
			_, err := c.Prompt(context.Background(), acp.PromptRequest{SessionID: "s", Prompt: []acp.ContentBlock{{Type: acp.ContentImage, Data: "AA==", MimeType: "image/png"}}})
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pa := newPipeAgent(t, nil)
			pa.initialize(`{"loadSession":false}`)
			if err := tc.call(pa.client); !errors.Is(err, acp.ErrCapabilityNotAdvertised) {
				t.Fatalf("error %v, want ErrCapabilityNotAdvertised", err)
			}
			pa.expectSilence(50 * time.Millisecond)
		})
	}

	t.Run("before initialize", func(t *testing.T) {
		t.Parallel()
		pa := newPipeAgent(t, nil)
		if _, err := pa.client.NewSession(context.Background(), acp.NewSessionRequest{Cwd: abs}); !errors.Is(err, acp.ErrNotInitialized) {
			t.Fatalf("error %v, want ErrNotInitialized", err)
		}
		pa.expectSilence(50 * time.Millisecond)
	})
	t.Run("relative cwd", func(t *testing.T) {
		t.Parallel()
		pa := newPipeAgent(t, nil)
		pa.initialize(`{}`)
		if _, err := pa.client.NewSession(context.Background(), acp.NewSessionRequest{Cwd: "work"}); err == nil {
			t.Fatal("relative cwd accepted")
		}
		pa.expectSilence(50 * time.Millisecond)
	})
}

func TestSessionNewWireShape(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	pa.initialize(`{"mcpCapabilities":{"http":true},"sessionCapabilities":{"additionalDirectories":{},"systemPrompt":{}}}`)
	abs := t.TempDir()
	done := make(chan error, 1)
	go func() {
		_, err := pa.client.NewSession(context.Background(), acp.NewSessionRequest{
			Cwd:                   abs,
			AdditionalDirectories: []string{abs},
			MCPServers: []acp.MCPServer{
				{Name: "local", Command: "/bin/tool"},
				{Type: acp.MCPTransportHTTP, Name: "remote", URL: "http://127.0.0.1:9"},
			},
			SystemPrompt: &acp.SystemPrompt{Mode: acp.SystemPromptAppend, Content: text("be brief")},
		})
		done <- err
	}()
	m := pa.recv()
	got := string(m["params"])
	for _, want := range []string{
		`{"name":"local","command":"/bin/tool","args":[],"env":[]}`,
		`{"type":"http","name":"remote","url":"http://127.0.0.1:9","headers":[]}`,
		`"systemPrompt":{"mode":"append","content":[{"type":"text","text":"be brief"}]}`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("session/new params %s lack %s", got, want)
		}
	}
	pa.send(`{"jsonrpc":"2.0","id":` + string(m["id"]) + `,"result":{}}`)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "no sessionId") {
		t.Fatalf("answer without sessionId: %v", err)
	}
}

// TestAgentCancelsItsRequest proves $/cancel_request from the agent
// cancels the handler serving that request.
func TestAgentCancelsItsRequest(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	pa := newPipeAgent(t, func(o *acp.Options) {
		o.ReadTextFile = func(ctx context.Context, _ acp.ReadTextFileRequest) (string, error) {
			close(entered)
			<-ctx.Done()
			return "", ctx.Err()
		}
	})
	pa.initialize(`{}`)
	pa.send(`{"jsonrpc":"2.0","id":"r-1","method":"fs/read_text_file","params":{"sessionId":"s1","path":"/x"}}`)
	<-entered
	pa.send(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":"r-1"}}`)
	m := pa.recv()
	if string(m["id"]) != `"r-1"` || !strings.Contains(string(m["error"]), `"code":-32800`) {
		t.Fatalf("answer to cancelled request: %v", m)
	}
}

func TestOptionalHandlersAdvertisedAndServed(t *testing.T) {
	t.Parallel()
	var wrote acp.WriteTextFileRequest
	pa := newPipeAgent(t, func(o *acp.Options) {
		o.WriteTextFile = func(_ context.Context, req acp.WriteTextFileRequest) error {
			wrote = req
			return nil
		}
		o.Terminal = fakeTerminal{}
	})
	go func() { _, _ = pa.client.Initialize(context.Background()) }()
	m := pa.recv()
	if got := string(m["params"]); !strings.Contains(got, `"fs":{"readTextFile":false,"writeTextFile":true},"terminal":true`) {
		t.Fatalf("initialize params %s", got)
	}
	pa.send(`{"jsonrpc":"2.0","id":` + string(m["id"]) + `,"result":{"protocolVersion":1}}`)

	cases := []struct{ req, want string }{
		{`{"jsonrpc":"2.0","id":1,"method":"fs/write_text_file","params":{"sessionId":"s1","path":"/w/a.txt","content":"x"}}`, `"result":{}`},
		{`{"jsonrpc":"2.0","id":2,"method":"terminal/create","params":{"sessionId":"s1","command":"ls"}}`, `"result":{"terminalId":"term-ls"}`},
		{`{"jsonrpc":"2.0","id":3,"method":"terminal/output","params":{"sessionId":"s1","terminalId":"term-ls"}}`, `"output":"a.txt\n","truncated":false`},
		{`{"jsonrpc":"2.0","id":4,"method":"terminal/wait_for_exit","params":{"sessionId":"s1","terminalId":"term-ls"}}`, `"result":{"exitCode":0}`},
		{`{"jsonrpc":"2.0","id":5,"method":"terminal/kill","params":{"sessionId":"s1","terminalId":"term-ls"}}`, `"result":{}`},
		{`{"jsonrpc":"2.0","id":6,"method":"terminal/release","params":{"sessionId":"s1","terminalId":"term-ls"}}`, `"result":{}`},
		{`{"jsonrpc":"2.0","id":7,"method":"fs/read_text_file","params":{"sessionId":"s1","path":"/w/a.txt"}}`, `"code":-32601`},
		{`{"jsonrpc":"2.0","id":8,"method":"terminal/create","params":"bad"}`, `"code":-32602`},
	}
	for _, tc := range cases {
		pa.send(tc.req)
		raw, _ := json.Marshal(pa.recv())
		if !strings.Contains(strings.ReplaceAll(string(raw), `\\n`, `\n`), tc.want) {
			t.Fatalf("answer to %s: %s, want %s", tc.req, raw, tc.want)
		}
	}
	if wrote.Path != "/w/a.txt" || wrote.Content != "x" {
		t.Fatalf("write handler saw %+v", wrote)
	}
}

type fakeTerminal struct{}

func (fakeTerminal) Create(_ context.Context, req acp.CreateTerminalRequest) (string, error) {
	return "term-" + req.Command, nil
}

func (fakeTerminal) Output(context.Context, acp.TerminalRef) (acp.TerminalOutput, error) {
	return acp.TerminalOutput{Output: "a.txt\n"}, nil
}

func (fakeTerminal) WaitForExit(context.Context, acp.TerminalRef) (acp.TerminalExitStatus, error) {
	zero := 0
	return acp.TerminalExitStatus{ExitCode: &zero}, nil
}
func (fakeTerminal) Kill(context.Context, acp.TerminalRef) error    { return nil }
func (fakeTerminal) Release(context.Context, acp.TerminalRef) error { return nil }

func TestCloseFailsCallsInFlight(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	pa.initialize(`{}`)
	done := make(chan error, 1)
	go func() { done <- pa.client.SetMode(context.Background(), "s1", "auto") }()
	pa.recv()
	_ = pa.client.Close()
	err := <-done
	if !errors.Is(err, acp.ErrClosed) || !errors.Is(err, acp.ErrClientClosed) {
		t.Fatalf("error %v, want ErrClosed wrapping ErrClientClosed", err)
	}
	if err := pa.client.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestRootedReader(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("1\n2\n3\n4"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	r, err := acp.NewRootedReader(root)
	if err != nil {
		t.Fatal(err)
	}
	ip := func(i int) *int { return &i }
	cases := []struct {
		name    string
		path    string
		line    *int
		limit   *int
		want    string
		wantErr bool
	}{
		{name: "whole file", path: filepath.Join(root, "f.txt"), want: "1\n2\n3\n4"},
		{name: "line and limit", path: filepath.Join(root, "f.txt"), line: ip(2), limit: ip(2), want: "2\n3\n"},
		{name: "last line without newline", path: filepath.Join(root, "f.txt"), line: ip(4), want: "4"},
		{name: "past the end", path: filepath.Join(root, "f.txt"), line: ip(9), want: ""},
		{name: "dot-dot escape", path: filepath.Join(root, "..", filepath.Base(outside), "secret.txt"), wantErr: true},
		{name: "symlink escape", path: filepath.Join(root, "link.txt"), wantErr: true},
		{name: "relative path", path: "f.txt", wantErr: true},
		{name: "missing", path: filepath.Join(root, "none.txt"), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := r.ReadTextFile(context.Background(), acp.ReadTextFileRequest{Path: tc.path, Line: tc.line, Limit: tc.limit})
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
	if _, err := acp.NewRootedReader("relative"); err == nil {
		t.Fatal("relative root accepted")
	}
}
