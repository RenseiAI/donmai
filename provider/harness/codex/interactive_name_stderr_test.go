package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/coder/websocket"
)

// This file pins the interactive named-session bootstrap half of the
// bounded-stderr-capture change: startNamedInteractiveAppServer (the process
// itself), namedInteractiveAppServer.close (the unexpected-exit case that
// feeds ptycli's cleanup-failure ResultEvent), and spawnNamedInteractivePTY's
// naming-failure path in interactive.go (the exact handle.Stop(ctx) call site
// item 2(b) names).

const (
	// codexFakeNamedAppServerEnv switches the package test binary into a
	// minimal `codex app-server --listen unix://<socket>` role: a websocket
	// JSON-RPC server on the socket named by --listen, speaking just enough
	// of the bootstrap handshake (initialize / initialized) to drive
	// startNamedInteractiveAppServer's fresh-session path.
	codexFakeNamedAppServerEnv = "DONMAI_CODEX_FAKE_NAMED_APP_SERVER"
	// codexFakeNamedAppServerStderrEnv carries base64-encoded bytes the fake
	// writes to its own stderr at its configured crash point.
	codexFakeNamedAppServerStderrEnv = "DONMAI_CODEX_FAKE_NAMED_APP_SERVER_STDERR"
	// codexFakeNamedAppServerCrashModeEnv selects when the fake dies:
	//   "before_listen" — writes stderr and os.Exit(1)s before ever binding
	//                     the --listen socket (simulates a crash so early
	//                     even the raw dial never succeeds).
	//   "after_init"    — completes initialize and reads the "initialized"
	//                     notification, THEN writes stderr and os.Exit(1)s —
	//                     simulating a crash (e.g. during MCP server
	//                     startup) after the bootstrap has already
	//                     succeeded and the session is considered live.
	//   "save_on_term"  — answers SIGTERM by renaming "partial" to "saved" in
	//                     its working directory, which takes a second.
	codexFakeNamedAppServerCrashModeEnv = "DONMAI_CODEX_FAKE_NAMED_APP_SERVER_CRASH"

	// codexFakePTYClientEnv makes the package test binary exit 0 immediately
	// — the exact "PTY client exits 0" bug signature this change exists to
	// stop hiding: a downstream --remote client that only observes a
	// dropped connection looks like a clean, successful exit.
	codexFakePTYClientEnv = "DONMAI_CODEX_FAKE_PTY_CLIENT"

	// codexFakeNamedAppServerDiagnostic and codexFakeNamedAppServerSecret are
	// the fixed diagnostic line and secret every test in this file plants in
	// the fake's stderr and then asserts on: the diagnostic must survive
	// into the excerpt, and the secret must not.
	codexFakeNamedAppServerDiagnostic = `fatal: failed to start MCP server "fixture": exit status 1`
	codexFakeNamedAppServerSecret     = "sk-do-not-leak-this-interactive-secret"
)

// codexFakeNamedAppServerStderrEncoded base64-encodes the fixed diagnostic +
// bearer-token fixture every test in this file plants in the fake's stderr.
func codexFakeNamedAppServerStderrEncoded() string {
	raw := codexFakeNamedAppServerDiagnostic + "\nAuthorization: Bearer " + codexFakeNamedAppServerSecret + "\n"
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

// runCodexFakeNamedAppServer is the child-process entry point wired into
// TestMain (mcp_live_fixture_test.go). It never returns for the
// "before_listen" crash mode or once serving begins — the caller always sees
// this process end via os.Exit, matching how a real process dies.
func runCodexFakeNamedAppServer() {
	writeStderr := func() {
		encoded := os.Getenv(codexFakeNamedAppServerStderrEnv)
		if encoded == "" {
			return
		}
		if raw, err := base64.StdEncoding.DecodeString(encoded); err == nil {
			_, _ = os.Stderr.Write(raw)
		}
	}
	crashMode := os.Getenv(codexFakeNamedAppServerCrashModeEnv)
	if crashMode == "shutdown_diagnostic" {
		stopped := make(chan os.Signal, 1)
		signal.Notify(stopped, syscall.SIGTERM)
		go func() {
			<-stopped
			writeStderr()
			os.Exit(0)
		}()
	}
	if crashMode == "save_on_term" {
		stopped := make(chan os.Signal, 1)
		signal.Notify(stopped, syscall.SIGTERM)
		go func() {
			<-stopped
			time.Sleep(time.Second)
			_ = os.Rename("partial", "saved")
			os.Exit(0)
		}()
	}
	if crashMode == "before_listen" {
		writeStderr()
		os.Exit(1)
	}

	socketPath := ""
	for i, a := range os.Args {
		if a == "--listen" && i+1 < len(os.Args) {
			socketPath = strings.TrimPrefix(os.Args[i+1], "unix://")
		}
	}
	if socketPath == "" {
		os.Exit(2)
	}
	_ = os.Remove(socketPath) //nolint:gosec // G703: socketPath is this fixture's own --listen arg, a test-owned temp path
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		os.Exit(3)
	}

	hub := &fakeNamedAppServerHub{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		hub.add(conn)
		defer func() { _ = conn.CloseNow() }()
		ctx := context.Background()
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var inbound rpcInbound
			if json.Unmarshal(raw, &inbound) != nil {
				continue
			}
			switch inbound.Method {
			case "fixture/crash":
				writeStderr()
				os.Exit(1)
			case "initialize":
				configHome := os.Getenv("CODEX_HOME")
				if crashMode == "shutdown_diagnostic" {
					configHome = "deliberately-wrong-config-home"
				}
				result, _ := json.Marshal(map[string]any{"codexHome": configHome})
				body, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: inbound.ID, Result: result})
				if err := conn.Write(ctx, websocket.MessageText, body); err != nil {
					return
				}
			case "initialized":
				if crashMode == "after_init" {
					writeStderr()
					os.Exit(1)
				}
			case "thread/start":
				// Fresh-session shape (interactive.go's spawnNamedInteractivePTY):
				// the PTY's OWN connection sends this once it attaches with bare
				// --remote; the response goes back to IT, and the notification
				// broadcasts to every open connection (the diagnostic one is what
				// awaitAndNameLiveThreadWithRequestAndRetry is waiting on).
				threadID := fakeNamedAppServerThreadID
				result, _ := json.Marshal(map[string]any{"thread": map[string]any{"id": threadID}})
				body, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: inbound.ID, Result: result})
				if err := conn.Write(ctx, websocket.MessageText, body); err != nil {
					return
				}
				notifyBody, _ := json.Marshal(rpcRequest{
					JSONRPC: "2.0", Method: "thread/started",
					Params: map[string]any{"thread": map[string]any{"id": threadID}},
				})
				hub.broadcast(ctx, notifyBody)
			case "thread/name/set":
				var params struct {
					Name string `json:"name"`
				}
				_ = json.Unmarshal(inbound.Params, &params)
				hub.setName(params.Name)
				body, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: inbound.ID, Result: json.RawMessage(`{}`)})
				if err := conn.Write(ctx, websocket.MessageText, body); err != nil {
					return
				}
			case "thread/read":
				result, _ := json.Marshal(map[string]any{
					"thread": map[string]any{"id": fakeNamedAppServerThreadID, "name": hub.name()},
				})
				body, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: inbound.ID, Result: result})
				if err := conn.Write(ctx, websocket.MessageText, body); err != nil {
					return
				}
			case "thread/resume":
				// Attach-path existence check (resumeExistingNamedThreadWithRequest):
				// the re-adoption fixture resumes a thread-id-shaped name
				// whose rollout the test pre-plants, so acknowledge it.
				resumeID := os.Getenv(codexFakeNamedAppServerResumeThreadEnv)
				if resumeID == "" {
					resumeID = fakeNamedAppServerThreadID
				}
				var resumeParams struct {
					ThreadID string `json:"threadId"`
				}
				_ = json.Unmarshal(inbound.Params, &resumeParams)
				if resumeParams.ThreadID != resumeID {
					errBody, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: inbound.ID, Error: &rpcError{Code: -32600, Message: "no rollout found for thread id " + resumeParams.ThreadID}})
					_ = conn.Write(ctx, websocket.MessageText, errBody)
					return
				}
				resumeResult, _ := json.Marshal(map[string]any{"thread": map[string]any{"id": resumeID}})
				resumeBody, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: inbound.ID, Result: resumeResult})
				if err := conn.Write(ctx, websocket.MessageText, resumeBody); err != nil {
					return
				}
			}
		}
	})
	_ = (&http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}).Serve(listener)
}

// fakeNamedAppServerThreadID is the fixed thread id runCodexFakeNamedAppServer
// hands out for the one thread its "thread/start" case ever creates.
const fakeNamedAppServerThreadID = "thread-fresh-fixture"

// codexFakeNamedAppServerResumeThreadEnv overrides which thread id the fake
// bootstrap app-server's thread/resume case acknowledges. The re-adoption
// test sets it to its thread-id-shaped session name so the attach-path
// existence check passes for exactly that thread.
const codexFakeNamedAppServerResumeThreadEnv = "DONMAI_CODEX_FAKE_NAMED_APP_SERVER_RESUME_THREAD"

// fakeNamedAppServerHub broadcasts to every websocket connection currently
// open on one fake bootstrap app-server process — standing in for the real
// app-server's own fan-out from one PTY-created thread to every other
// connection (the diagnostic bootstrap connection) watching for it.
type fakeNamedAppServerHub struct {
	mu    sync.Mutex
	conns []*websocket.Conn
	named string
}

func (h *fakeNamedAppServerHub) add(c *websocket.Conn) {
	h.mu.Lock()
	h.conns = append(h.conns, c)
	h.mu.Unlock()
}

func (h *fakeNamedAppServerHub) broadcast(ctx context.Context, body []byte) {
	h.mu.Lock()
	conns := append([]*websocket.Conn(nil), h.conns...)
	h.mu.Unlock()
	for _, c := range conns {
		_ = c.Write(ctx, websocket.MessageText, body)
	}
}

func (h *fakeNamedAppServerHub) setName(name string) {
	h.mu.Lock()
	h.named = name
	h.mu.Unlock()
}

func (h *fakeNamedAppServerHub) name() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.named
}

// codexFakeNamedAppServerOpts is the fixed Options every test in this file
// drives startNamedInteractiveAppServer with: short timeouts so a stuck
// fixture fails the test instead of hanging the suite.
var codexFakeNamedAppServerOpts = Options{HandshakeTimeout: testlimit.Hang, RPCTimeout: testlimit.Hang}

func codexAssertStderrExcerpt(t *testing.T, err error, wantContains string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected a non-nil error")
	}
	msg := err.Error()
	if !strings.Contains(msg, wantContains) {
		t.Fatalf("error does not contain %q: %v", wantContains, err)
	}
	if !strings.Contains(msg, "app-server stderr:") && !strings.Contains(msg, "stderr:") {
		t.Fatalf("error does not carry a labeled stderr excerpt: %v", err)
	}
	if !strings.Contains(msg, codexFakeNamedAppServerDiagnostic) {
		t.Fatalf("error dropped the diagnostic line the excerpt exists to preserve: %v", err)
	}
	if strings.Contains(msg, codexFakeNamedAppServerSecret) {
		t.Fatalf("error leaked the raw bearer token: %v", err)
	}
	if !strings.Contains(msg, "[REDACTED]") {
		t.Fatalf("error shows no redaction marker at all: %v", err)
	}
}

// TestStartNamedInteractiveAppServer_CrashBeforeListenSurfacesExcerpt pins
// item 2(b): when the bootstrap app-server dies before the --listen socket
// is even bound (the earliest possible crash point — before any dial can
// ever succeed), the returned error still carries a bounded, redacted
// excerpt of what it printed.
//
// RED proof: remove the withAppServerStderr(...) wrapping at this call's
// dial-failure return in interactive_name.go (replace with the bare `err`)
// and this test fails — the returned error names only the dial timeout,
// nothing from stderr. Verified by reverting that call site: FAILED
// ("error does not contain..."), then PASSED again after restoring — see
// the completion report for the exact quotes.
func TestStartNamedInteractiveAppServer_CrashBeforeListenSurfacesExcerpt(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}
	spec := agent.Spec{SessionName: "chief-of-staff", Cwd: t.TempDir()}
	childEnv := map[string]string{
		codexFakeNamedAppServerEnv:          "1",
		codexFakeNamedAppServerCrashModeEnv: "before_listen",
		codexFakeNamedAppServerStderrEnv:    codexFakeNamedAppServerStderrEncoded(),
	}

	_, spawnErr := startNamedInteractiveAppServer(
		t.Context(), self, codexFakeNamedAppServerOpts, spec, interactiveLaunch{}, childEnv, t.TempDir(),
	)
	codexAssertStderrExcerpt(t, spawnErr, codexFakeNamedAppServerDiagnostic)
}

func TestNamedInteractiveAppServerExitWaitsForStderrCapture(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	server, err := startNamedInteractiveAppServer(t.Context(), self, codexFakeNamedAppServerOpts,
		agent.Spec{SessionName: "stderr-order", Cwd: t.TempDir()}, interactiveLaunch{},
		map[string]string{
			codexFakeNamedAppServerEnv:       "1",
			codexFakeNamedAppServerStderrEnv: codexFakeNamedAppServerStderrEncoded(),
		}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.close() }()

	// Hold the real capture sink while the actual child writes its diagnostic
	// and exits. Process completion must not publish an incomplete excerpt.
	server.stderr.mu.Lock()
	locked := true
	defer func() {
		if locked {
			server.stderr.mu.Unlock()
		}
	}()
	if err := server.getClient().notify(t.Context(), "fixture/crash", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(testlimit.Hang)
	for {
		probeErr := server.cmd.Process.Signal(syscall.Signal(0))
		if errors.Is(probeErr, os.ErrProcessDone) || errors.Is(probeErr, syscall.ESRCH) {
			break
		}
		if probeErr != nil || time.Now().After(deadline) {
			t.Fatalf("fixture process did not exit: %v", probeErr)
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-server.exitDone:
		t.Fatal("process exit was published before stderr capture completed")
	case <-time.After(100 * time.Millisecond):
	}
	server.stderr.mu.Unlock()
	locked = false
	select {
	case <-server.exitDone:
	case <-time.After(testlimit.Hang):
		t.Fatal("process exit was not published after stderr capture completed")
	}
	codexAssertStderrExcerpt(t, server.close(), codexFakeNamedAppServerDiagnostic)
}

func TestNamedInteractiveSetupFailureCapturesShutdownStderr(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	_, setupErr := startNamedInteractiveAppServer(t.Context(), self, codexFakeNamedAppServerOpts,
		agent.Spec{SessionName: "shutdown-diagnostic", Cwd: t.TempDir()}, interactiveLaunch{},
		map[string]string{
			codexFakeNamedAppServerEnv:          "1",
			codexFakeNamedAppServerCrashModeEnv: "shutdown_diagnostic",
			codexFakeNamedAppServerStderrEnv:    codexFakeNamedAppServerStderrEncoded(),
		}, t.TempDir())
	codexAssertStderrExcerpt(t, setupErr, "did not confirm the selected config home")
}

// TestNamedInteractiveAppServer_CloseSurfacesExcerptOnUnexpectedExit pins the
// CORE fix, item 2(a): a bootstrap app-server that completes its handshake
// successfully (the session is considered live) and THEN dies on its own —
// before anything ever asked it to — makes close() return an
// excerpt-bearing error instead of nil. That error is exactly what
// ptycli.Handle.run's cleanup step turns into the session's terminal
// ResultEvent (ErrorSubtype "cleanup_failed"), which is how this reaches a
// session's failure evidence even though the downstream --remote PTY client
// itself would otherwise have exited 0 and reported nothing wrong.
//
// RED proof: in close(), delete the `if s.exitErr != nil { ... }` branch
// that calls unexpectedAppServerExitError and this test fails — close()
// returns nil for a process that crashed on its own. Verified by deleting
// that branch: FAILED ("close() returned nil..."), then PASSED again after
// restoring — see the completion report.
func TestNamedInteractiveAppServer_CloseSurfacesExcerptOnUnexpectedExit(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}
	spec := agent.Spec{SessionName: "chief-of-staff", Cwd: t.TempDir()}
	childEnv := map[string]string{
		codexFakeNamedAppServerEnv:          "1",
		codexFakeNamedAppServerCrashModeEnv: "after_init",
		codexFakeNamedAppServerStderrEnv:    codexFakeNamedAppServerStderrEncoded(),
	}

	server, startErr := startNamedInteractiveAppServer(
		t.Context(), self, codexFakeNamedAppServerOpts, spec, interactiveLaunch{}, childEnv, t.TempDir(),
	)
	if startErr != nil {
		t.Fatalf("startNamedInteractiveAppServer: %v", startErr)
	}

	// Wait for the fake's self-triggered crash rather than racing it with a
	// sleep: exitDone is closed exactly once cmd.Wait() returns.
	select {
	case <-server.exitDone:
	case <-time.After(testlimit.Hang):
		t.Fatal("bootstrap app-server did not exit after completing its handshake")
	}

	closeErr := server.close()
	if closeErr == nil {
		t.Fatal("close() returned nil for a process that crashed on its own before close was ever called")
	}
	if !strings.Contains(closeErr.Error(), "unexpectedly") {
		t.Fatalf("close() error does not describe the exit as unexpected: %v", closeErr)
	}
	codexAssertStderrExcerpt(t, closeErr, codexFakeNamedAppServerDiagnostic)
}

// TestSpawnNamedInteractivePTY_NamingFailureAttachesStderrExcerpt pins item
// 2(b) at the EXACT call site the task names: interactive.go's
// spawnNamedInteractivePTY, the handle.Stop(ctx) branch that runs when
// finishNamingLiveInteractiveThread fails. server.client is left nil so that
// call fails immediately and deterministically ("connection is not open")
// instead of depending on a real websocket handshake; server.stderr is
// pre-populated directly, exercising exactly the formatting this change
// added around that Stop() call without needing a full fake app-server or a
// real PTY-attach protocol.
//
// bin is this test binary running in "fake PTY client" mode
// (codexFakePTYClientEnv): it exits 0 immediately, the documented bug
// signature ("the PTY client exits 0") this whole change exists to stop
// hiding — proving the excerpt reaches the caller even when the PTY side
// itself reports nothing wrong.
//
// RED proof: in spawnNamedInteractivePTY, drop the `if excerpt != ""`
// wrapping and return the bare wrapped error instead of the excerpt-bearing
// one. Verified directly: FAILED ("error does not contain..."), then PASSED
// again after restoring — see the completion report.
func TestSpawnNamedInteractivePTY_NamingFailureAttachesStderrExcerpt(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}
	raw := codexFakeNamedAppServerDiagnostic + "\nAuthorization: Bearer " + codexFakeNamedAppServerSecret + "\n"
	stderrBuf := newBoundedBuffer(appServerStderrRetentionBytes)
	if _, err := stderrBuf.Write([]byte(raw)); err != nil {
		t.Fatalf("seed stderr buffer: %v", err)
	}

	server := &namedInteractiveAppServer{
		remoteURL: "unix:///dev/null",
		cmd:       exec.Command("true"), // never started; close()'s escalation path is not exercised here.
		socketDir: t.TempDir(),
		stderr:    stderrBuf,
	}

	spec := agent.Spec{
		SessionName: "chief-of-staff",
		Cwd:         t.TempDir(),
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
		Env:         map[string]string{codexFakePTYClientEnv: "1"},
	}

	_, spawnErr := spawnNamedInteractivePTY(
		t.Context(), self, Options{HandshakeTimeout: testlimit.Hang}, spec, interactiveLaunch{}, server,
		func() error { return nil },
	)
	codexAssertStderrExcerpt(t, spawnErr, codexFakeNamedAppServerDiagnostic)
}
