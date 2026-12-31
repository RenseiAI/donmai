package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

// fakeServer is a goroutine-driven fake codex app-server that runs
// against the provider's stdin/stdout pipes. It implements just enough
// JSON-RPC behavior to drive a Handle through start → events → stop.
type fakeServer struct {
	stdin  *io.PipeReader // server reads from here (provider's stdin write end)
	stdout *io.PipeWriter // server writes here (provider's stdout read end)

	mu        sync.Mutex
	threads   map[string]bool
	names     map[string]string
	methods   []string
	params    []map[string]any
	mcpWrites []string
	activeMCP map[string]any

	// turnHold, when non-nil, holds turn/completed back until it is
	// closed (see holdTurnCompletion).
	turnHold chan struct{}

	// onInitialize, when set, runs as the initialize request arrives, before
	// it is answered. skillsList, when set, answers skills/list: a non-zero
	// code replies with that JSON-RPC error instead of result. Both are set
	// before run starts.
	onInitialize func()
	skillsList   func(params map[string]any) (result any, code int)

	// failNextBatchWrites makes the next N config/batchWrite requests fail
	// with a JSON-RPC error of failBatchWriteCode. Tests set it after acquire
	// so the release's first clear attempt fails and the retry succeeds. A
	// non-transient code (for example -32602) keeps the client's own
	// RequestWithRetry from masking the outer release retry.
	failNextBatchWrites int
	failBatchWriteCode  int

	// hangBatchWrite, when true, records config/batchWrite requests but
	// never answers them, so the client's per-attempt timeout fires. Tests
	// set it after acquire to prove the final release fits one shared
	// budget instead of holding the terminal past the run deadline.
	hangBatchWrite bool

	// dropReadbackMCPField, when set, is removed from every MCP server entry
	// config/read reports, the way a codex that does not know the field
	// drops it from its typed config. rejectBatchWriteContaining makes a
	// config/batchWrite whose encoded params contain it fail with -32602.
	// Both are set before run starts.
	dropReadbackMCPField       string
	rejectBatchWriteContaining string

	// realThreadWire switches thread/start to the codex-cli 0.171+ wire:
	// the response carries the full ThreadStartResponse field set and is
	// followed by a thread/started whose only param is the Thread object
	// (no top-level threadId); turn/start then sends no thread/started.
	realThreadWire bool

	// turnStarts, when set, says how the resume script answers each turn/start,
	// in order: 0 accepts, a code answers with that error, turnUnanswered says
	// nothing. Further ones are accepted. Guarded by mu.
	turnStarts []int
}

const turnUnanswered = 1

func newFakeServer() (*fakeServer, *io.PipeWriter, *io.PipeReader) {
	// Create the two pipes the provider uses:
	//   provider.stdin  → server reads
	//   provider.stdout ← server writes
	stdinReader, stdinWriter := io.Pipe()
	stdoutReader, stdoutWriter := io.Pipe()
	fs := &fakeServer{
		stdin:     stdinReader,
		stdout:    stdoutWriter,
		threads:   map[string]bool{},
		names:     map[string]string{},
		activeMCP: map[string]any{},
	}
	return fs, stdinWriter, stdoutReader
}

func (fs *fakeServer) write(t *testing.T, body any) {
	t.Helper()
	buf, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	_, _ = fs.stdout.Write(append(buf, '\n'))
}

func (fs *fakeServer) close() {
	_ = fs.stdin.Close()
	_ = fs.stdout.Close()
}

// holdTurnCompletion makes the next turn/start keep its turn open: the
// fake streams everything up to turn/completed and sends turn/completed
// only once release is called, so a test can act inside a live turn the
// way the real app-server writes rollout lines before it completes the
// turn. Release is idempotent and also runs at cleanup.
func (fs *fakeServer) holdTurnCompletion(t *testing.T) (release func()) {
	t.Helper()
	hold := make(chan struct{})
	fs.mu.Lock()
	fs.turnHold = hold
	fs.mu.Unlock()
	var once sync.Once
	release = func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)
	return release
}

func fakeMCPStatusData(active map[string]any) []map[string]any {
	data := make([]map[string]any, 0, len(active))
	for name := range active {
		data = append(data, map[string]any{
			"name":       name,
			"serverInfo": map[string]any{"name": name, "version": "fake"},
		})
	}
	return data
}

// run reads JSON-RPC requests from stdin and replies according to a
// deterministic script. Specifically it:
//   - replies to `initialize` with empty result
//   - applies config/batchWrite and reports config plus initialized MCP status
//   - replies to `thread/start` with a fresh thread id
//   - replies to `turn/start` with empty result, then emits a canned
//     event sequence ending in turn/completed
//   - replies to all other requests with empty result
func (fs *fakeServer) run(t *testing.T, threadID string) {
	dec := json.NewDecoder(fs.stdin)
	for {
		var msg map[string]any
		if err := dec.Decode(&msg); err != nil {
			return
		}
		method, _ := msg["method"].(string)
		idRaw, hasID := msg["id"]
		fs.mu.Lock()
		fs.methods = append(fs.methods, method)
		params, _ := msg["params"].(map[string]any)
		fs.params = append(fs.params, params)
		if method == "config/batchWrite" {
			encoded, _ := json.Marshal(msg["params"])
			fs.mcpWrites = append(fs.mcpWrites, string(encoded))
		}
		fs.mu.Unlock()
		switch {
		case method == "initialize" && hasID:
			if fs.onInitialize != nil {
				fs.onInitialize()
			}
			fs.replyOK(t, idRaw)
		case method == "skills/list" && hasID && fs.skillsList != nil:
			result, code := fs.skillsList(params)
			if code != 0 {
				fs.write(t, map[string]any{"jsonrpc": "2.0", "id": idRaw, "error": map[string]any{"code": code, "message": "skills/list failed"}})
				continue
			}
			fs.write(t, map[string]any{"jsonrpc": "2.0", "id": idRaw, "result": result})
		case method == "config/batchWrite" && hasID:
			fs.mu.Lock()
			hang := fs.hangBatchWrite
			fs.mu.Unlock()
			if hang {
				continue
			}
			fs.mu.Lock()
			failRemaining := fs.failNextBatchWrites
			failCode := fs.failBatchWriteCode
			if failRemaining > 0 {
				fs.failNextBatchWrites = failRemaining - 1
			}
			fs.mu.Unlock()
			if reject := fs.rejectBatchWriteContaining; reject != "" {
				encoded, _ := json.Marshal(msg["params"])
				if strings.Contains(string(encoded), reject) {
					fs.write(t, map[string]any{"jsonrpc": "2.0", "id": idRaw, "error": map[string]any{"code": -32602, "message": "unknown field"}})
					continue
				}
			}
			if failRemaining > 0 {
				code := failCode
				if code == 0 {
					code = -32602
				}
				fs.write(t, map[string]any{"jsonrpc": "2.0", "id": idRaw, "error": map[string]any{"code": code, "message": "injected batchWrite failure"}})
				continue
			}
			params, _ := msg["params"].(map[string]any)
			edits, _ := params["edits"].([]any)
			if len(edits) == 1 {
				edit, _ := edits[0].(map[string]any)
				if edit["keyPath"] == codexMCPConfigKeyPath {
					if value, ok := edit["value"].(map[string]any); ok {
						fs.mu.Lock()
						fs.activeMCP = value
						fs.mu.Unlock()
					}
				}
			}
			fs.write(t, map[string]any{
				"jsonrpc": "2.0", "id": idRaw,
				"result": map[string]any{"filePath": params["filePath"], "status": "ok", "version": "fake"},
			})
		case method == "config/read" && hasID:
			fs.mu.Lock()
			active := fs.activeMCP
			fs.mu.Unlock()
			if drop := fs.dropReadbackMCPField; drop != "" {
				typed := make(map[string]any, len(active))
				for name, raw := range active {
					entry, _ := raw.(map[string]any)
					kept := make(map[string]any, len(entry))
					for key, value := range entry {
						if key != drop {
							kept[key] = value
						}
					}
					typed[name] = kept
				}
				active = typed
			}
			fs.write(t, map[string]any{
				"jsonrpc": "2.0", "id": idRaw,
				"result": map[string]any{"config": map[string]any{codexMCPConfigKeyPath: active}, "origins": map[string]any{}},
			})
		case method == "mcpServerStatus/list" && hasID:
			fs.mu.Lock()
			active := fs.activeMCP
			fs.mu.Unlock()
			fs.write(t, map[string]any{
				"jsonrpc": "2.0", "id": idRaw,
				"result": map[string]any{"data": fakeMCPStatusData(active)},
			})
		case method == "thread/start" && hasID:
			fs.mu.Lock()
			fs.threads[threadID] = true
			fs.mu.Unlock()
			fs.mu.Lock()
			realWire := fs.realThreadWire
			fs.mu.Unlock()
			if !realWire {
				fs.write(t, map[string]any{
					"jsonrpc": "2.0",
					"id":      idRaw,
					"result":  map[string]any{"thread": map[string]any{"id": threadID}},
				})
				continue
			}
			thread := realWireThread(threadID)
			fs.write(t, map[string]any{"jsonrpc": "2.0", "id": idRaw, "result": realWireThreadStartResponse(thread)})
			fs.write(t, map[string]any{"jsonrpc": "2.0", "method": "thread/started", "params": map[string]any{"thread": thread}})
		case method == "thread/name/set" && hasID:
			params, _ := msg["params"].(map[string]any)
			threadID, _ := params["threadId"].(string)
			name, _ := params["name"].(string)
			fs.mu.Lock()
			fs.names[threadID] = name
			fs.mu.Unlock()
			fs.replyOK(t, idRaw)
		case method == "thread/read" && hasID:
			params, _ := msg["params"].(map[string]any)
			threadID, _ := params["threadId"].(string)
			fs.mu.Lock()
			name := fs.names[threadID]
			fs.mu.Unlock()
			fs.write(t, map[string]any{
				"jsonrpc": "2.0", "id": idRaw,
				"result": map[string]any{"thread": map[string]any{"id": threadID, "name": name}},
			})
		case method == "turn/start" && hasID:
			fs.replyOK(t, idRaw)
			// Drive a canned event sequence on the stream.
			fs.mu.Lock()
			realWire := fs.realThreadWire
			fs.mu.Unlock()
			if !realWire {
				fs.write(t, map[string]any{
					"jsonrpc": "2.0",
					"method":  "thread/started",
					"params":  map[string]any{"threadId": threadID, "thread": map[string]any{"id": threadID}},
				})
			}
			fs.write(t, map[string]any{
				"jsonrpc": "2.0",
				"method":  "turn/started",
				"params":  map[string]any{"threadId": threadID, "turn": map[string]any{"id": "t1"}},
			})
			// Streamed delta maps to the content-free stream-progress
			// liveness signal; the full text is carried by the matching
			// item/completed below.
			fs.write(t, map[string]any{
				"jsonrpc": "2.0",
				"method":  "item/agentMessage/delta",
				"params":  map[string]any{"threadId": threadID, "delta": "hello world"},
			})
			fs.write(t, map[string]any{
				"jsonrpc": "2.0",
				"method":  "item/completed",
				"params": map[string]any{
					"threadId": threadID,
					"item":     map[string]any{"id": "m1", "type": "agentMessage", "text": "hello world"},
				},
			})
			completed := map[string]any{
				"jsonrpc": "2.0",
				"method":  "turn/completed",
				"params": map[string]any{
					"threadId": threadID,
					"turn": map[string]any{
						"status": "completed",
						"usage":  map[string]any{"input_tokens": 100, "output_tokens": 50},
					},
				},
			}
			fs.mu.Lock()
			hold := fs.turnHold
			fs.mu.Unlock()
			if hold == nil {
				fs.write(t, completed)
				continue
			}
			// Held turn: complete it off this loop so the fake keeps
			// answering requests (Stop's turn/interrupt) meanwhile.
			go func() {
				<-hold
				fs.write(t, completed)
			}()
		case hasID:
			fs.replyOK(t, idRaw)
		}
	}
}

// realWireThread is a Thread as codex-cli 0.171 reports it
// (v2/ThreadStartResponse.json definitions.Thread, required fields plus
// model and reasoningEffort).
func realWireThread(id string) map[string]any {
	return map[string]any{
		"id": id, "sessionId": id, "projectId": nil, "cliVersion": "0.171.0",
		"createdAt": 1764200000, "updatedAt": 1764200000, "cwd": "/tmp/wt",
		"ephemeral": false, "modelProvider": "openai", "model": "gpt-5.6-sol",
		"reasoningEffort": "medium", "preview": "", "source": "appServer",
		"status": map[string]any{"type": "idle"}, "turns": []any{},
	}
}

// realWireThreadStartResponse is a v2/ThreadStartResponse: every required
// field (approvalPolicy, approvalsReviewer, cwd, model, modelProvider,
// sandbox, thread) plus reasoningEffort, which reports the thread's
// configured default (model_reasoning_effort), never a requested effort:
// thread/start carries no effort parameter.
func realWireThreadStartResponse(thread map[string]any) map[string]any {
	return map[string]any{
		"thread": thread, "model": "gpt-5.6-sol", "modelProvider": "openai",
		"cwd": "/tmp/wt", "approvalPolicy": "on-request", "approvalsReviewer": "user",
		"sandbox":         map[string]any{"type": "workspaceWrite", "writableRoots": []any{}, "networkAccess": false},
		"reasoningEffort": "medium",
	}
}

func (fs *fakeServer) replyOK(t *testing.T, id any) {
	fs.write(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  map[string]any{},
	})
}

func newTestProvider(t *testing.T) (*Provider, *fakeServer) {
	t.Helper()
	fs, stdinW, stdoutR := newFakeServer()
	// Start the fake server BEFORE New() — the initialize handshake
	// writes to stdin and blocks on a response, so the consumer must
	// already be running.
	go fs.run(t, "thread-A")
	p, err := New(Options{
		skipProcess:       true,
		stdinOverride:     stdinW,
		stdoutOverride:    stdoutR,
		verifyMCPReadback: true,
	})
	if err != nil {
		fs.close()
		t.Fatalf("New: %v", err)
	}
	// New defers the app-server start so Spawn/Resume can overlay the
	// per-session Spec.Env (see startLocked). Tests built on this helper reach
	// for provider internals that need a live client, so start it here; the
	// deferral itself is covered by the dedicated Spawn-boundary tests.
	if err := p.ensureStarted(); err != nil {
		fs.close()
		t.Fatalf("ensureStarted: %v", err)
	}
	t.Cleanup(func() {
		_ = p.Shutdown(context.Background())
		fs.close()
	})
	return p, fs
}

func TestHandle_SpawnEventsTerminalResult(t *testing.T) {
	p, _ := newTestProvider(t)

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	h, err := p.Spawn(ctx, agent.Spec{Prompt: "do work", Cwd: "/tmp/wt", Autonomous: true})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	got := drainEvents(t, h.Events(), testlimit.Hang)

	// Expect the canned sequence: init, system (turn_started),
	// system (stream progress from the streamed delta), assistant_text,
	// per-call usage, result.
	wantKinds := []agent.EventKind{
		agent.EventInit,
		agent.EventSystem,
		agent.EventSystem,
		agent.EventAssistantText,
		agent.EventLlmCall,
		agent.EventResult,
	}
	if len(got) != len(wantKinds) {
		t.Fatalf("expected %d events, got %d: %v", len(wantKinds), len(got), kindsOf(got))
	}
	for i, k := range wantKinds {
		if got[i].Kind() != k {
			t.Fatalf("event[%d] kind: expected %s, got %s", i, k, got[i].Kind())
		}
	}
	if h.SessionID() != "thread-A" {
		t.Fatalf("expected SessionID=thread-A, got %q", h.SessionID())
	}
}

func TestHandle_FreshThreadIsNamedBeforeFirstTurn(t *testing.T) {
	p, fs := newTestProvider(t)

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	h, err := p.Spawn(ctx, agent.Spec{
		SessionName: "chief-of-staff",
		Prompt:      "coordinate",
		Cwd:         "/tmp/wt",
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	_ = drainEvents(t, h.Events(), testlimit.Hang)

	fs.mu.Lock()
	methods := append([]string(nil), fs.methods...)
	params := append([]map[string]any(nil), fs.params...)
	fs.mu.Unlock()
	start := -1
	name := -1
	turn := -1
	for i, method := range methods {
		switch method {
		case "thread/start":
			start = i
		case "thread/name/set":
			name = i
			if params[i]["threadId"] != "thread-A" || params[i]["name"] != "chief-of-staff" {
				t.Fatalf("thread/name/set params = %#v", params[i])
			}
		case "turn/start":
			turn = i
		}
	}
	if start < 0 || name <= start || turn <= name {
		t.Fatalf("method order = %v; want thread/start -> thread/name/set -> turn/start", methods)
	}
}

func TestHandle_InjectReturnsUnsupported(t *testing.T) {
	p, _ := newTestProvider(t)
	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	h, err := p.Spawn(ctx, agent.Spec{Prompt: "x", Cwd: "/tmp"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if err := h.Inject(ctx, "follow up"); !errors.Is(err, agent.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported, got %v", err)
	}
}

func TestHandle_ApprovalBridge_AutoApproveEmitsToolEvents(t *testing.T) {
	t.Parallel()
	fs, stdinW, stdoutR := newFakeServer()

	// Custom server: respond to initialize/thread/start/turn/start
	// then send an approval server-request mid-turn. Started BEFORE
	// New() so the initialize handshake unblocks.
	threadID := "thread-AP"
	go func() {
		dec := json.NewDecoder(fs.stdin)
		emittedApproval := false
		for {
			var msg map[string]any
			if err := dec.Decode(&msg); err != nil {
				return
			}
			method, _ := msg["method"].(string)
			idRaw, hasID := msg["id"]
			switch {
			case method == "initialize" && hasID:
				fs.replyOK(t, idRaw)
			case method == "thread/start" && hasID:
				fs.write(t, map[string]any{
					"jsonrpc": "2.0", "id": idRaw,
					"result": map[string]any{"thread": map[string]any{"id": threadID}},
				})
			case method == "turn/start" && hasID:
				fs.replyOK(t, idRaw)
				if !emittedApproval {
					emittedApproval = true
					// Approval server-request.
					fs.write(t, map[string]any{
						"jsonrpc": "2.0", "id": 999,
						"method": "execCommandApproval",
						"params": map[string]any{
							"threadId": threadID,
							"command":  "pnpm test",
						},
					})
					// Then a terminal turn/completed.
					fs.write(t, map[string]any{
						"jsonrpc": "2.0",
						"method":  "turn/completed",
						"params": map[string]any{
							"threadId": threadID,
							"turn":     map[string]any{"status": "completed"},
						},
					})
				}
			case hasID:
				fs.replyOK(t, idRaw)
			}
		}
	}()

	p, err := New(Options{
		skipProcess:    true,
		stdinOverride:  stdinW,
		stdoutOverride: stdoutR,
	})
	if err != nil {
		fs.close()
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		_ = p.Shutdown(context.Background())
		fs.close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	h, err := p.Spawn(ctx, agent.Spec{Prompt: "hi", Cwd: "/tmp/wt", Autonomous: true})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	got := drainEvents(t, h.Events(), testlimit.Hang)

	// Must include exactly one ToolUseEvent + ToolResultEvent for
	// the approval, plus the terminal ResultEvent.
	var sawToolUse, sawToolResult, sawResult bool
	for _, ev := range got {
		switch e := ev.(type) {
		case agent.ToolUseEvent:
			if e.ToolName == "shell" && e.Input["command"] == "pnpm test" {
				sawToolUse = true
			}
		case agent.ToolResultEvent:
			if e.ToolName == "shell" {
				sawToolResult = true
			}
		case agent.ResultEvent:
			sawResult = true
		}
	}
	if !sawToolUse || !sawToolResult || !sawResult {
		t.Fatalf("missing approval events (toolUse=%v toolResult=%v result=%v) in: %v",
			sawToolUse, sawToolResult, sawResult, kindsOf(got))
	}
}

func TestHandle_ApprovalBridge_DenyEmitsSystemEventAndDeclines(t *testing.T) {
	t.Parallel()
	fs, stdinW, stdoutR := newFakeServer()

	threadID := "thread-D"
	var approvalReply atomic.Value // map[string]any — captured response
	go func() {
		dec := json.NewDecoder(fs.stdin)
		emittedApproval := false
		for {
			var msg map[string]any
			if err := dec.Decode(&msg); err != nil {
				return
			}
			method, _ := msg["method"].(string)
			idRaw, hasID := msg["id"]
			// Capture the response to our approval (no method, has
			// id 999).
			if !hasID && msg["jsonrpc"] != nil {
				continue
			}
			if method == "" && hasID {
				if id, ok := idRaw.(float64); ok && int(id) == 999 {
					approvalReply.Store(msg)
				}
				continue
			}
			switch {
			case method == "initialize" && hasID:
				fs.replyOK(t, idRaw)
			case method == "thread/start" && hasID:
				fs.write(t, map[string]any{
					"jsonrpc": "2.0", "id": idRaw,
					"result": map[string]any{"thread": map[string]any{"id": threadID}},
				})
			case method == "turn/start" && hasID:
				fs.replyOK(t, idRaw)
				if !emittedApproval {
					emittedApproval = true
					fs.write(t, map[string]any{
						"jsonrpc": "2.0", "id": 999,
						"method": "execCommandApproval",
						"params": map[string]any{
							"threadId": threadID,
							"command":  "rm -rf /",
						},
					})
					fs.write(t, map[string]any{
						"jsonrpc": "2.0",
						"method":  "turn/completed",
						"params": map[string]any{
							"threadId": threadID,
							"turn":     map[string]any{"status": "completed"},
						},
					})
				}
			case hasID:
				fs.replyOK(t, idRaw)
			}
		}
	}()

	p, err := New(Options{
		skipProcess:    true,
		stdinOverride:  stdinW,
		stdoutOverride: stdoutR,
	})
	if err != nil {
		fs.close()
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		_ = p.Shutdown(context.Background())
		fs.close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	h, err := p.Spawn(ctx, agent.Spec{Prompt: "hi", Cwd: "/tmp/wt", Autonomous: true})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	got := drainEvents(t, h.Events(), testlimit.Hang)

	var sawDeny bool
	for _, ev := range got {
		if se, ok := ev.(agent.SystemEvent); ok && se.Subtype == "approval_denied" {
			sawDeny = true
		}
	}
	if !sawDeny {
		t.Fatalf("expected approval_denied SystemEvent, got: %v", kindsOf(got))
	}

	// Wait briefly for the JSON-RPC response on the wire.
	deadline := time.Now().Add(testlimit.Hang)
	for time.Now().Before(deadline) {
		if approvalReply.Load() != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rep, _ := approvalReply.Load().(map[string]any)
	if rep == nil {
		t.Fatalf("no approval reply observed")
	}
	result, ok := rep["result"].(map[string]any)
	if !ok || result["decision"] != "decline" {
		t.Fatalf("expected decline, got result=%v", rep)
	}
}

func TestHandle_StopIsIdempotent(t *testing.T) {
	p, _ := newTestProvider(t)
	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	h, err := p.Spawn(ctx, agent.Spec{Prompt: "x", Cwd: "/tmp/wt", Autonomous: true})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
}

// TestHandle_EventChannelCloseRace is the regression test for the event-channel
// close protocol. Prior to the fix, the events channel had
// multiple potential closers (failNow via onClientClose, forward's
// defer, Stop) and multiple senders (emit / forward) with no shared
// guard. Under -race -count=N, a forward goroutine could be in the
// middle of emit() at line 223 (the ctx.Done error event) while a
// concurrent failNow had already closed h.events, panicking with
// "send on closed channel".
//
// This test reproduces the exact race shape: spawn a handle that is
// actively forwarding notifications, then concurrently fire ctx
// cancellation and Provider.Shutdown so emit() and failNow() race on
// the same Handle. With the fix in place, eventsClosed + eventsMu
// serialize the close vs send and the test passes cleanly under
// -race -count=10.
func TestHandle_EventChannelCloseRace(t *testing.T) {
	t.Parallel()
	const handleCount = 8

	for i := 0; i < handleCount; i++ {
		fs, stdinW, stdoutR := newFakeServer()
		threadID := "thread-RACE"

		// Server: drive a slow trickle of notifications so the
		// forwarder is reliably mid-emit when shutdown fires.
		go func() {
			defer fs.close()
			dec := json.NewDecoder(fs.stdin)
			emitted := false
			for {
				var msg map[string]any
				if err := dec.Decode(&msg); err != nil {
					return
				}
				method, _ := msg["method"].(string)
				idRaw, hasID := msg["id"]
				switch {
				case method == "initialize" && hasID:
					fs.replyOK(t, idRaw)
				case method == "thread/start" && hasID:
					fs.write(t, map[string]any{
						"jsonrpc": "2.0", "id": idRaw,
						"result": map[string]any{"thread": map[string]any{"id": threadID}},
					})
				case method == "turn/start" && hasID:
					fs.replyOK(t, idRaw)
					if !emitted {
						emitted = true
						// Stream a burst of small notifications so
						// the forwarder is reliably executing emit
						// when Provider.Shutdown lands. Use completed
						// agentMessage items (each maps to one event);
						// streamed deltas map to the stream-progress
						// signal, not to content events.
						for n := 0; n < 32; n++ {
							fs.write(t, map[string]any{
								"jsonrpc": "2.0",
								"method":  "item/completed",
								"params": map[string]any{
									"threadId": threadID,
									"item":     map[string]any{"id": "m", "type": "agentMessage", "text": "x"},
								},
							})
						}
					}
				case hasID:
					fs.replyOK(t, idRaw)
				}
			}
		}()

		p, err := New(Options{
			skipProcess:    true,
			stdinOverride:  stdinW,
			stdoutOverride: stdoutR,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		h, err := p.Spawn(ctx, agent.Spec{Prompt: "stress", Cwd: "/tmp/wt", Autonomous: true})
		if err != nil {
			cancel()
			_ = p.Shutdown(context.Background())
			t.Fatalf("Spawn: %v", err)
		}

		// Drain a few events to ensure the forwarder is up and
		// running, then race ctx cancel against Provider.Shutdown.
		// Both paths attempt to close the events channel; without
		// the fix, one would panic emit() in the other.
		var drained int
	drainLoop:
		for drained < 4 {
			select {
			case _, ok := <-h.Events():
				if !ok {
					break drainLoop
				}
				drained++
			case <-time.After(2 * time.Second):
				break drainLoop
			}
		}

		// Fire ctx cancel and Shutdown concurrently. Per the close protocol
		// these are the two close paths (forward's ctx.Done emit +
		// failNow via onClientClose) that previously raced.
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			cancel()
		}()
		go func() {
			defer wg.Done()
			_ = p.Shutdown(context.Background())
		}()
		wg.Wait()

		// Drain remaining events to completion. The events channel
		// MUST close (ok=false). If it does not, forward leaked.
		closed := false
		for !closed {
			select {
			case _, ok := <-h.Events():
				if !ok {
					closed = true
				}
			case <-time.After(testlimit.Hang):
				t.Fatalf("iteration %d: events channel did not close after Shutdown+cancel", i)
			}
		}
	}
}

// TestHandle_FailNowAndStopRaceClosingEvents stresses the failNow vs
// Stop race directly without the fakeServer overhead. Both paths used
// to share closeOnce and could leave the events channel half-closed
// (h.closed closed but h.events not, or vice versa) depending on which
// goroutine won the closeOnce. After the close-protocol fix they share the
// idempotent closeEvents + signalClosed helpers and converge cleanly.
func TestHandle_FailNowAndStopRaceClosingEvents(t *testing.T) {
	t.Parallel()
	for i := 0; i < 256; i++ {
		// Construct a Handle directly — no Provider, no client. The
		// race is purely between Stop() and failNow() over the same
		// events / closed channels.
		h := newHandle(nil, nil, agent.Spec{}, HandleOptions{})

		var wg sync.WaitGroup
		wg.Add(3)
		// Goroutine 1: spam emit() to hit the closed-channel send
		// window.
		go func() {
			defer wg.Done()
			for k := 0; k < 64; k++ {
				h.emit(agent.SystemEvent{Subtype: "stress", Message: "x"})
			}
		}()
		// Goroutine 2: Stop the handle.
		go func() {
			defer wg.Done()
			_ = h.Stop(context.Background())
		}()
		// Goroutine 3: failNow the handle.
		go func() {
			defer wg.Done()
			h.failNow(errors.New("synthetic crash"))
		}()
		wg.Wait()

		// Both close paths must converge on the same terminal state:
		// h.closed is closed, h.events is closed. Reading from a
		// closed buffered channel drains values then returns ok=false.
		drainCount := 0
		for {
			_, ok := <-h.events
			if !ok {
				break
			}
			drainCount++
			if drainCount > 1024 {
				t.Fatalf("iteration %d: events channel did not close after Stop+failNow", i)
			}
		}
		select {
		case <-h.closed:
		default:
			t.Fatalf("iteration %d: h.closed was not closed after Stop+failNow", i)
		}
	}
}

func drainEvents(t *testing.T, ch <-chan agent.Event, timeout time.Duration) []agent.Event {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var out []agent.Event
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
		case <-timer.C:
			t.Fatalf("timed out draining events; collected %d so far: %v", len(out), kindsOf(out))
			return out
		}
	}
}

func kindsOf(events []agent.Event) []agent.EventKind {
	out := make([]agent.EventKind, len(events))
	for i, e := range events {
		out[i] = e.Kind()
	}
	return out
}
