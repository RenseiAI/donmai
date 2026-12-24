//go:build codex_integration

package runner

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/codex"
)

// The environment of the process that runs the session, which the test kills.
const (
	realCodexPlatform = "DONMAI_REAL_CODEX_PLATFORM"
	realCodexModel    = "DONMAI_REAL_CODEX_MODEL"
	realCodexLedger   = "DONMAI_REAL_CODEX_LEDGER"
)

// TestIntegration_RealCodexMessagesChild runs one headless session with the real
// Codex app-server and an approved plan.
func TestIntegration_RealCodexMessagesChild(t *testing.T) {
	platform := os.Getenv(realCodexPlatform)
	if platform == "" {
		t.Skip("runs only as a child of TestIntegration_RealCodexMessages")
	}
	res, err := runRealCodex(t, platform, os.Getenv(realCodexModel), os.Getenv(realCodexLedger))
	if err != nil || res.Status != "completed" {
		t.Fatalf("status = %q, failure = %q, error = %q, err = %v", res.Status, res.FailureMode, res.Error, err)
	}
	fmt.Printf("message turns: %d\n", res.MessageTurns)
}

// runRealCodex runs a session with an approved plan and the real Codex app-server.
func runRealCodex(t *testing.T, platform, model, ledger string) (*Result, error) {
	t.Helper()
	l := newPreparedLaunch(t, agent.HarnessCodex, false)
	provider, err := codex.New(codex.Options{CodexBin: os.Getenv("CODEX_BIN"), Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = provider.Shutdown(t.Context()) }()
	registry := NewRegistry()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	l.h.runner.registry = registry
	l.h.runner.messageLedgerDir = ledger
	l.h.runner.hbInterval = 100 * time.Millisecond
	l.work.PlatformURL = platform
	endpoint := *l.work.ResolvedProfile.Endpoint
	endpoint.BaseURL = model
	endpoint.Env = map[string]string{"AI_GATEWAY_API_KEY": "test-key"}
	l.work.ResolvedProfile.Endpoint = &endpoint
	l.approve(t)
	return l.run(t)
}

// scriptedModel answers Codex's model requests. Only the model is scripted;
// the harness process, its threads and its turns are real.
type scriptedModel struct {
	*httptest.Server
	mu    sync.Mutex
	turns []string // The conversation of each request.
	// onTurn runs before a request is answered.
	onTurn func(conversation string)
}

func newScriptedModel(t *testing.T, onTurn func(string)) *scriptedModel {
	t.Helper()
	m := &scriptedModel{onTurn: onTurn}
	m.Server = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(func() {
		m.CloseClientConnections()
		m.Close()
	})
	return m
}

func (m *scriptedModel) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/responses") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var body struct {
		Input []struct {
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
	}
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	var conversation strings.Builder
	for _, item := range body.Input {
		for _, part := range item.Content {
			fmt.Fprintf(&conversation, "%s: %s\n", item.Role, part.Text)
		}
	}
	m.mu.Lock()
	m.turns = append(m.turns, conversation.String())
	n := len(m.turns)
	m.mu.Unlock()
	m.onTurn(conversation.String())

	w.Header().Set("Content-Type", "text/event-stream")
	id, text := fmt.Sprintf("resp_%d", n), fmt.Sprintf("answer %d\nWORK_RESULT:passed", n)
	message := map[string]any{
		"type": "message", "id": fmt.Sprintf("msg_%d", n), "role": "assistant", "status": "completed",
		"content": []map[string]any{{"type": "output_text", "text": text, "annotations": []any{}}},
	}
	for _, event := range []map[string]any{
		{"type": "response.created", "response": map[string]any{"id": id, "status": "in_progress", "output": []any{}}},
		{"type": "response.output_item.done", "output_index": 0, "item": message},
		{"type": "response.completed", "response": map[string]any{
			"id": id, "status": "completed", "output": []any{message},
			"usage": map[string]any{
				"input_tokens": 100, "output_tokens": 10, "total_tokens": 110,
				"input_tokens_details": map[string]any{"cached_tokens": 0}, "output_tokens_details": map[string]any{"reasoning_tokens": 0},
			},
		}},
	} {
		data, _ := json.Marshal(event)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], data)
	}
}

// withMCP answers for the session's own MCP server, which Codex must reach
// before the launch is accepted.
func withMCP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "mcp") {
			next.ServeHTTP(w, r)
			return
		}
		var call struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"params"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&call) != nil {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if len(call.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{}
		switch call.Method {
		case "tools/list":
			result["tools"] = []any{}
		case "resources/list":
			result["resources"] = []any{}
		case "resources/templates/list":
			result["resourceTemplates"] = []any{}
		}
		if call.Method == "initialize" {
			result = map[string]any{
				"protocolVersion": call.Params.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{"name": "test", "version": "1"},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result})
	})
}

// TestIntegration_RealCodexMessages delivers messages to a session of the real
// Codex app-server: one that arrives while a turn runs, one that arrives when it
// has ended, and one whose turn is cut off because the session's process is
// killed before it acknowledged the message.
func TestIntegration_RealCodexMessages(t *testing.T) {
	bin := os.Getenv("CODEX_BIN")
	if bin == "" {
		t.Skip("CODEX_BIN is not set")
	}
	server := newMessageServer(t)
	platform := httptest.NewServer(withMCP(http.HandlerFunc(server.serve)))
	t.Cleanup(platform.Close)
	server.mu.Lock()
	server.lists = true
	known := map[string]bool{}
	enqueue := func(id string) { // With server.mu held.
		if !known[id] {
			known[id] = true
			server.queue = append(server.queue, message(id))
		}
	}
	server.refresh = func() {
		// A message is acknowledged once its turn has ended. The next one is
		// offered in the answer.
		if server.settled["m1"] != "" {
			enqueue("m2")
		}
		if server.settled["m2"] != "" {
			enqueue("m3")
		}
	}
	server.mu.Unlock()
	reached := make(chan struct{})
	var once sync.Once
	model := newScriptedModel(t, func(conversation string) {
		switch {
		case strings.Contains(conversation, "text of m3"):
			killed := false
			once.Do(func() { close(reached); killed = true })
			if killed {
				time.Sleep(5 * time.Second) // The process is killed in this turn.
			}
		case !strings.Contains(conversation, "text of m1") && !strings.Contains(conversation, "This may be a repeat"):
			// The first turn. It ends only after m1 was offered for a while.
			server.mu.Lock()
			enqueue("m1")
			server.mu.Unlock()
			time.Sleep(time.Second)
		}
	})
	ledger, scratch := t.TempDir(), t.TempDir()
	child := func() (*exec.Cmd, *strings.Builder) {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestIntegration_RealCodexMessagesChild$", "-test.v") //nolint:gosec // the current test executable
		out := &strings.Builder{}
		cmd.Stdout, cmd.Stderr = out, out
		cmd.WaitDelay = 5 * time.Second
		cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
			return strings.HasPrefix(kv, "CODEX_HOME=") || strings.HasPrefix(kv, "OPENAI_") || strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "TMPDIR=")
		}), "HOME="+scratch, "TMPDIR="+scratch, realCodexPlatform+"="+platform.URL, realCodexModel+"="+model.URL+"/v1", realCodexLedger+"="+ledger)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd, out
	}

	first, out := child()
	ended := make(chan error, 1)
	go func() { ended <- first.Wait() }()
	select {
	case <-reached:
		_ = first.Process.Kill()
		<-ended
	case err := <-ended:
		t.Fatalf("the session ended before m3: %v\n%s", err, out)
	case <-time.After(90 * time.Second):
		_ = first.Process.Kill()
		<-ended
		t.Fatalf("m3 did not arrive\n%s", out)
	}
	assertOutcomes(t, server, "m1:delivered", "m2:delivered")

	second, out := child()
	if err := second.Wait(); err != nil {
		t.Fatalf("the session's second run: %v\n%s", err, out)
	}
	assertOutcomes(t, server, "m1:delivered", "m2:delivered", "m3:delivered")

	model.mu.Lock()
	defer model.mu.Unlock()
	const repeat = "This may be a repeat"
	if len(model.turns) != 6 {
		t.Fatalf("%d model requests, want 6: the task and three messages, then the task and m3\n%s", len(model.turns), strings.Join(model.turns, "\n=====\n"))
	}
	for i, want := range [][]string{
		{testOrdinaryTask},
		{testOrdinaryTask, "text of m1"},
		{testOrdinaryTask, "text of m1", "text of m2"},
		{testOrdinaryTask, "text of m1", "text of m2", "text of m3"},
		{testOrdinaryTask},
		{testOrdinaryTask, "text of m3", repeat},
	} {
		for _, text := range []string{testOrdinaryTask, "text of m1", "text of m2", "text of m3", repeat} {
			count := strings.Count(model.turns[i], text)
			if slices.Contains(want, text) != (count > 0) || text != testOrdinaryTask && count > 1 {
				t.Errorf("request %d has %q %d times:\n%s", i+1, text, count, model.turns[i])
			}
		}
	}
	if !strings.Contains(out.String(), "message turns: 1") {
		t.Errorf("the second run reported:\n%s", out)
	}
}

// TestIntegration_RealCodexQuota: the model provider refuses the real Codex
// because the account's quota is used up. The session's result names the time
// from which the account can be used again.
func TestIntegration_RealCodexQuota(t *testing.T) {
	if os.Getenv("CODEX_BIN") == "" {
		t.Skip("CODEX_BIN is not set")
	}
	scratch := t.TempDir()
	t.Setenv("HOME", scratch)
	t.Setenv("CODEX_HOME", "")
	soon, later := time.Now().Add(time.Hour).Unix(), time.Now().Add(72*time.Hour).Unix()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/responses") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		for name, value := range map[string]any{
			"primary-used-percent": 100, "primary-window-minutes": 300, "primary-reset-at": soon,
			"secondary-used-percent": 100, "secondary-window-minutes": 10080, "secondary-reset-at": later,
		} {
			w.Header().Set("X-Codex-"+name, fmt.Sprint(value))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
			"type": "usage_limit_reached", "message": "The usage limit has been reached", "plan_type": "pro", "resets_at": later,
		}})
	}))
	t.Cleanup(model.Close)
	platform := httptest.NewServer(withMCP(http.HandlerFunc(newMessageServer(t).serve)))
	t.Cleanup(platform.Close)

	res, _ := runRealCodex(t, platform.URL, model.URL+"/v1", t.TempDir())
	if res.Status != "failed" || res.FailureMode != FailureProviderError || res.Upstream == nil {
		t.Fatalf("status = %q, failure = %q, error = %q, upstream = %+v; want a refused session", res.Status, res.FailureMode, res.Error, res.Upstream)
	}
	if want := time.Unix(later, 0).UTC().Format(time.RFC3339); res.Upstream.HTTPStatus != 429 || res.Upstream.ResetAt != want {
		t.Fatalf("upstream = %+v, want a 429 with the reset time %s", res.Upstream, want)
	}
}
