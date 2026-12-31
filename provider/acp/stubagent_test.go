package acp_test

// A scripted ACP agent for the contract tests. The test binary runs it as a
// child process when stubAgentEnv is set (see TestMain), so the tests drive
// a real subprocess over real pipes.
//
// Flags (comma-separated in stubAgentEnv):
//
//	deaf=N      never read input; sleep N seconds (default 30)
//	grandchild  start a deaf child holding this process's output, then exit
//	version=N   answer initialize with protocol version N (default 1)
//	auth        session/new fails with -32000 until authenticate("test-key")
//	garbage     write a non-JSON line and a JSON non-message before answering initialize
//	unknown     on session/new also send an unknown notification, an unknown
//	            session update kind and an unknown request
//
// Prompts are scripted by their first text block:
//
//	hello        every typed update kind, then end_turn
//	permission   a tool call and a permission request; reports the answer
//	wait-cancel  a permission request, then waits for session/cancel
//	exit         one chunk, then the process exits with status 3
//	steer        waits for a second prompt on the session, which steers it
//	stall        a permission request, then the agent stops reading input
//	quota        a quota notice as message text, then end_turn
//	oversize     a message chunk of 64 KiB
//	read <path>  asks the client for the file and reports what came back

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const stubAgentEnv = "ACP_CONTRACT_STUB_AGENT"

type stubAgent struct {
	flags map[string]string

	wmu sync.Mutex
	out io.Writer

	mu        sync.Mutex
	nextID    int64
	waiting   map[int64]chan json.RawMessage
	cancelled map[string]chan struct{}
	steer     map[string]chan string
	authed    bool

	sessions atomic.Int64
	late     chan json.RawMessage // a request that a later one makes the agent answer
}

type stubMsg struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

func runStubAgent(spec string, in io.Reader, out io.Writer) int {
	a := &stubAgent{
		flags:     map[string]string{},
		out:       out,
		waiting:   map[int64]chan json.RawMessage{},
		cancelled: map[string]chan struct{}{},
		steer:     map[string]chan string{},
		late:      make(chan json.RawMessage, 1),
	}
	for _, f := range strings.Split(spec, ",") {
		k, v, _ := strings.Cut(f, "=")
		a.flags[k] = v
	}
	switch {
	case a.has("deaf"):
		// Never read input, so the client's writes fill the pipe.
		secs := 600
		if v := a.flags["deaf"]; v != "" {
			_, _ = fmt.Sscanf(v, "%d", &secs)
		}
		time.Sleep(time.Duration(secs) * time.Second)
		return 0
	case a.has("grandchild"):
		// Start a deaf child that inherits this process's output, then exit.
		exe, err := os.Executable()
		if err != nil {
			return 1
		}
		cmd := exec.Command(exe, "-test.run=^$") //nolint:gosec // re-executes this test binary
		cmd.Env = append(os.Environ(), stubAgentEnv+"=deaf=3")
		cmd.Stdout = out
		if err := cmd.Start(); err != nil {
			return 1
		}
		return 0
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	// The agent exits when its input closes, abandoning turns in flight.
	for sc.Scan() {
		var m stubMsg
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			fmt.Fprintf(os.Stderr, "stub: bad frame %q\n", sc.Text())
			continue
		}
		switch {
		case m.Method == "" && m.ID != nil:
			var sid string
			var id int64
			_ = json.Unmarshal(m.ID, &sid)
			_, _ = fmt.Sscanf(sid, "agent-%d", &id)
			a.mu.Lock()
			ch := a.waiting[id]
			delete(a.waiting, id)
			a.mu.Unlock()
			if ch != nil {
				body := m.Result
				if m.Error != nil {
					body = m.Error
				}
				ch <- body
			}
		case m.ID == nil:
			a.notification(m)
		case m.Method == "session/prompt" && strings.Contains(string(m.Params), `"text":"stall"`):
			// Ask permission, then stop reading input for good.
			var p struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(m.Params, &p)
			a.send(map[string]any{"jsonrpc": "2.0", "id": "agent-stall", "method": "session/request_permission", "params": map[string]any{
				"sessionId": p.SessionID, "toolCall": map[string]any{"toolCallId": "t9"},
				"options": []any{map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"}},
			}})
			time.Sleep(30 * time.Second)
			return 0
		default:
			go a.request(m)
		}
	}
	return 0
}

func (a *stubAgent) send(v any) {
	b, _ := json.Marshal(v)
	a.wmu.Lock()
	defer a.wmu.Unlock()
	_, _ = a.out.Write(append(b, '\n'))
}

func (a *stubAgent) result(id json.RawMessage, v any) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": v})
}

func (a *stubAgent) fail(id json.RawMessage, code int, msg string) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
}

func (a *stubAgent) update(sessionID string, u map[string]any) {
	a.send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": sessionID, "update": u}})
}

func (a *stubAgent) chunk(sessionID, text string) {
	a.update(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}})
}

// ask sends a request to the client and waits for the answer body (the
// result, or the error object).
func (a *stubAgent) ask(method string, params any) json.RawMessage {
	a.mu.Lock()
	a.nextID++
	id := a.nextID
	ch := make(chan json.RawMessage, 1)
	a.waiting[id] = ch
	a.mu.Unlock()
	// String ids exercise the client's id handling for agent requests.
	a.send(map[string]any{"jsonrpc": "2.0", "id": fmt.Sprintf("agent-%d", id), "method": method, "params": params})
	return <-ch
}

func (a *stubAgent) notification(m stubMsg) {
	if m.Method != "session/cancel" {
		return
	}
	var p struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(m.Params, &p)
	a.mu.Lock()
	ch := a.cancelled[p.SessionID]
	if ch == nil {
		ch = make(chan struct{})
		a.cancelled[p.SessionID] = ch
	}
	select {
	case <-ch:
	default:
		close(ch)
	}
	a.mu.Unlock()
}

func (a *stubAgent) cancelChan(sessionID string) chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	ch := a.cancelled[sessionID]
	if ch == nil {
		ch = make(chan struct{})
		a.cancelled[sessionID] = ch
	}
	return ch
}

func (a *stubAgent) request(m stubMsg) {
	switch m.Method {
	case "initialize":
		a.initialize(m)
	case "authenticate":
		var p struct {
			MethodID string `json:"methodId"`
		}
		_ = json.Unmarshal(m.Params, &p)
		if p.MethodID != "test-key" {
			a.fail(m.ID, -32602, "unknown auth method")
			return
		}
		a.mu.Lock()
		a.authed = true
		a.mu.Unlock()
		a.result(m.ID, map[string]any{})
	case "session/new":
		a.newSession(m)
	case "session/load":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(m.Params, &p)
		a.send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": p.SessionID, "update": map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "text", "text": "earlier question"}}}})
		a.chunk(p.SessionID, "earlier answer")
		a.result(m.ID, map[string]any{"modes": map[string]any{"currentModeId": "default", "availableModes": []any{map[string]any{"id": "default", "name": "Default"}}}})
	case "session/resume":
		a.result(m.ID, map[string]any{})
	case "session/list":
		a.result(m.ID, map[string]any{"sessions": []any{map[string]any{"sessionId": "sess-old", "cwd": "/work", "title": "Earlier"}}, "nextCursor": "c2"})
	case "session/close":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(m.Params, &p)
		if p.SessionID == "gone" {
			a.fail(m.ID, -32002, "session not found")
			return
		}
		a.result(m.ID, map[string]any{})
	case "session/set_mode":
		var p struct {
			ModeID string `json:"modeId"`
		}
		_ = json.Unmarshal(m.Params, &p)
		switch {
		case p.ModeID == "never":
			return
		case p.ModeID == "late":
			a.late <- m.ID
		case p.ModeID == "answer-late":
			a.result(<-a.late, map[string]any{})
			a.result(m.ID, map[string]any{})
		default:
			a.result(m.ID, map[string]any{})
		}
	case "session/set_config_option":
		var p struct {
			ConfigID string          `json:"configId"`
			Value    json.RawMessage `json:"value"`
		}
		_ = json.Unmarshal(m.Params, &p)
		a.result(m.ID, map[string]any{"configOptions": []any{map[string]any{"id": p.ConfigID, "name": "Model", "type": "select", "category": "model", "currentValue": p.Value, "options": []any{map[string]any{"value": "fast", "name": "Fast"}, map[string]any{"value": "deep", "name": "Deep"}}}}})
	case "session/prompt":
		a.prompt(m)
	default:
		a.fail(m.ID, -32601, "method not found")
	}
}

func (a *stubAgent) has(flag string) bool {
	_, ok := a.flags[flag]
	return ok
}

func (a *stubAgent) initialize(m stubMsg) {
	var p struct {
		ProtocolVersion    int             `json:"protocolVersion"`
		ClientInfo         json.RawMessage `json:"clientInfo"`
		ClientCapabilities json.RawMessage `json:"clientCapabilities"`
	}
	_ = json.Unmarshal(m.Params, &p)
	version := 1
	if v := a.flags["version"]; v != "" {
		_, _ = fmt.Sscanf(v, "%d", &version)
	}
	if a.has("garbage") {
		a.wmu.Lock()
		_, _ = a.out.Write([]byte("this is a banner, not a message\n{\"jsonrpc\":\"2.0\"}\n\n"))
		a.wmu.Unlock()
	}
	var authMethods []any
	if a.has("auth") {
		authMethods = []any{map[string]any{"id": "test-key", "name": "Test key", "description": "reads a key from the environment"}}
	}
	a.result(m.ID, map[string]any{
		"protocolVersion": version,
		"agentCapabilities": map[string]any{
			"loadSession":        true,
			"promptCapabilities": map[string]any{"image": false, "embeddedContext": true},
			"mcpCapabilities":    map[string]any{"http": true},
			"sessionCapabilities": map[string]any{
				"resume": map[string]any{}, "list": map[string]any{}, "close": map[string]any{},
			},
		},
		"authMethods": authMethods,
		"agentInfo":   map[string]any{"name": "stub-agent", "version": "0.0.1"},
		"_meta": map[string]any{
			"seen": map[string]any{"protocolVersion": p.ProtocolVersion, "clientInfo": p.ClientInfo, "clientCapabilities": p.ClientCapabilities},
		},
	})
}

func (a *stubAgent) newSession(m stubMsg) {
	a.mu.Lock()
	authed := a.authed
	a.mu.Unlock()
	if a.has("auth") && !authed {
		a.fail(m.ID, -32000, "Authentication required")
		return
	}
	id := fmt.Sprintf("sess-%d", a.sessions.Add(1))
	if a.has("unknown") {
		a.send(map[string]any{"jsonrpc": "2.0", "method": "_vendor/hello", "params": map[string]any{"x": 1}})
		a.update(id, map[string]any{"sessionUpdate": "future_kind", "payload": map[string]any{"y": 2}})
		go func() {
			body := a.ask("_vendor/ask", map[string]any{"sessionId": id})
			a.chunk(id, "unknown request answer: "+string(body))
		}()
	}
	a.result(m.ID, map[string]any{
		"sessionId": id,
		"modes":     map[string]any{"currentModeId": "default", "availableModes": []any{map[string]any{"id": "default", "name": "Default"}, map[string]any{"id": "auto", "name": "Auto"}}},
		"configOptions": []any{map[string]any{
			"id": "model", "name": "Model", "type": "select", "category": "model", "currentValue": "fast",
			"options": []any{map[string]any{"group": "g1", "name": "Group", "options": []any{map[string]any{"value": "fast", "name": "Fast"}, map[string]any{"value": "deep", "name": "Deep"}}}},
		}},
	})
}

func (a *stubAgent) prompt(m stubMsg) {
	var p struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct {
			Text string `json:"text"`
		} `json:"prompt"`
	}
	_ = json.Unmarshal(m.Params, &p)
	text := ""
	if len(p.Prompt) > 0 {
		text = p.Prompt[0].Text
	}
	sid := p.SessionID
	end := func(reason string) { a.result(m.ID, map[string]any{"stopReason": reason}) }

	a.mu.Lock()
	steerCh := a.steer[sid]
	a.mu.Unlock()
	if steerCh != nil {
		steerCh <- text
		end("end_turn")
		return
	}

	switch {
	case text == "hello":
		a.update(sid, map[string]any{"sessionUpdate": "plan", "entries": []any{map[string]any{"content": "say hello", "priority": "high", "status": "in_progress"}}})
		a.update(sid, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "thinking"}})
		a.chunk(sid, "Hello")
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t1", "title": "Read file", "kind": "read", "status": "pending", "locations": []any{map[string]any{"path": "/work/a.go", "line": 3}}})
		a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t1", "status": "completed", "content": []any{
			map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "ok"}},
			map[string]any{"type": "diff", "path": "/work/a.go", "oldText": "a", "newText": "b"},
		}})
		a.update(sid, map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": []any{map[string]any{"name": "review", "description": "Review changes"}}})
		a.update(sid, map[string]any{"sessionUpdate": "current_mode_update", "currentModeId": "auto"})
		a.update(sid, map[string]any{"sessionUpdate": "config_option_update", "configOptions": []any{map[string]any{"id": "model", "name": "Model", "type": "select", "currentValue": "deep", "options": []any{}}}})
		a.update(sid, map[string]any{"sessionUpdate": "session_info_update", "title": "Greeting"})
		a.update(sid, map[string]any{"sessionUpdate": "usage_update", "used": 100, "size": 1000, "cost": map[string]any{"amount": 0.5, "currency": "USD"}})
		end("end_turn")
	case text == "permission":
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t2", "title": "Run tests", "kind": "execute", "status": "pending"})
		body := a.ask("session/request_permission", map[string]any{
			"sessionId": sid,
			"toolCall":  map[string]any{"toolCallId": "t2", "title": "Run tests"},
			"options": []any{
				map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
				map[string]any{"optionId": "deny", "name": "Deny", "kind": "reject_once"},
			},
		})
		a.chunk(sid, "permission answer: "+string(body))
		a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t2", "status": "completed"})
		end("end_turn")
	case text == "wait-cancel":
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t3", "title": "Delete files", "kind": "delete", "status": "pending"})
		body := a.ask("session/request_permission", map[string]any{
			"sessionId": sid,
			"toolCall":  map[string]any{"toolCallId": "t3"},
			"options":   []any{map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"}},
		})
		<-a.cancelChan(sid)
		a.chunk(sid, "permission answer: "+string(body))
		a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t3", "status": "failed"})
		end("cancelled")
	case text == "exit":
		a.chunk(sid, "about to exit")
		os.Exit(3)
	case text == "steer":
		ch := make(chan string, 1)
		a.mu.Lock()
		a.steer[sid] = ch
		a.mu.Unlock()
		a.chunk(sid, "working")
		next := <-ch
		a.mu.Lock()
		delete(a.steer, sid)
		a.mu.Unlock()
		a.chunk(sid, "steered by: "+next)
		end("end_turn")
	case text == "quota":
		a.chunk(sid, "Quota exhausted for this model. Resets in 3h 10m.")
		end("end_turn")
	case text == "oversize":
		a.chunk(sid, strings.Repeat("x", 64<<10))
		end("end_turn")
	case strings.HasPrefix(text, "read "):
		body := a.ask("fs/read_text_file", map[string]any{"sessionId": sid, "path": strings.TrimPrefix(text, "read "), "line": 2, "limit": 1})
		a.chunk(sid, "read answer: "+string(body))
		end("end_turn")
	default:
		end("refusal")
	}
}
