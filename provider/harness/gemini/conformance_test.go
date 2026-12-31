package gemini

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/agent/conformance"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

// The response bodies under testdata/conformance are SYNTHETIC. They were not
// recorded from a live session: they are built from the response shapes in
// Google's published generateContent reference (candidates[].content.parts,
// finishReason, usageMetadata, promptFeedback.blockReason, modelVersion,
// responseId). They prove this adapter against the documented wire shapes
// with no network and no key; they do NOT prove the live service behaves as
// documented. A body may carry a {{ECHO}} placeholder, which the replay
// server fills with the text of the last turn of the request, so an echoed
// token comes back out of the model the way a real model would repeat it.

// fixtureBody loads one synthetic response body and fills {{ECHO}} with the
// JSON-escaped echo text.
func fixtureBody(t *testing.T, name, echo string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "conformance", name)) //nolint:gosec // fixed test fixture directory
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	escaped, err := json.Marshal(echo)
	if err != nil {
		t.Fatalf("escape echo: %v", err)
	}
	return strings.ReplaceAll(string(raw), "{{ECHO}}", strings.Trim(string(escaped), `"`))
}

// replayRequest is the slice of a generateContent request the replay server
// routes on.
type replayRequest struct {
	Contents []requestContent `json:"contents"`
	Tools    []requestTool    `json:"tools"`
}

// lastTurnText returns the text a model would echo for the final turn: the
// plain text of the last content, or a functionResponse's payload.
func (r replayRequest) lastTurnText() string {
	if len(r.Contents) == 0 {
		return ""
	}
	var b strings.Builder
	for _, part := range r.Contents[len(r.Contents)-1].Parts {
		b.WriteString(part.Text)
		if part.FunctionResponse != nil {
			raw, _ := json.Marshal(part.FunctionResponse.Response)
			b.Write(raw)
		}
	}
	return b.String()
}

func (r replayRequest) lastIsFunctionResponse() bool {
	if len(r.Contents) == 0 {
		return false
	}
	for _, part := range r.Contents[len(r.Contents)-1].Parts {
		if part.FunctionResponse != nil {
			return true
		}
	}
	return false
}

// replayServer answers every generateContent POST with the fixture pick
// chooses for the decoded request. It records each request it served and
// asserts the key header on every one.
type replayServer struct {
	*httptest.Server
	requests atomic.Int32
	seen     chan replayRequest
}

func newReplayServer(t *testing.T, pick func(req replayRequest, n int) string) *replayServer {
	t.Helper()
	rs := &replayServer{seen: make(chan replayRequest, 32)}
	rs.Server = httptest.NewServer(rs.handler(t, pick))
	t.Cleanup(rs.Close)
	return rs
}

// handler answers each request with the fixture that pick names.
func (rs *replayServer) handler(t *testing.T, pick func(req replayRequest, n int) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-goog-api-key"); got != "fixture-key" {
			t.Errorf("x-goog-api-key = %q, want the configured key", got)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		var req replayRequest
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		n := int(rs.requests.Add(1))
		select {
		case rs.seen <- req:
		default:
		}
		writeJSON(w, fixtureBody(t, pick(req, n), req.lastTurnText()))
	})
}

func newFixtureProvider(t *testing.T, endpoint string) *Provider {
	t.Helper()
	p, err := New(Options{APIKey: "fixture-key", Endpoint: endpoint})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

// echoOnly answers every request with the echo fixture.
func echoOnly(replayRequest, int) string { return "echo_final.json" }

// TestConformance_SharedSuite runs the shared harness certification suite
// against the Gemini loop over synthetic fixtures. The expectations below are
// the measured outcome, pinned so a change in either direction is visible:
// a check that starts passing must have its row updated, and a check that
// starts failing fails this test.
func TestConformance_SharedSuite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rs := &replayServer{seen: make(chan replayRequest, 32)}
		provider, err := New(Options{APIKey: "fixture-key", Endpoint: "https://gemini.example", HTTPClient: testlimit.Client(rs.handler(t, echoOnly))})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		report, err := conformance.Run(t.Context(), conformance.Subject{
			Provider: provider,
			BaseSpec: agent.Spec{Cwd: t.TempDir(), Model: DefaultModel},
			EchoPrompt: func(nonce string) string {
				return "Reply with exactly this token: " + nonce + "\nThen wait for further instructions."
			},
			// The loop keeps its event channel open after the terminal result so
			// a steering message can continue the conversation; each probe
			// therefore runs until this bound, and Stop closes the session.
			ProbeTimeout: 2 * time.Second,
			Adaptation: &conformance.AdaptationFixture{
				Spec: agent.Spec{
					Prompt:       "do the work",
					Model:        DefaultModel,
					AllowedTools: []string{"Read", "Bash"},
					Env:          map[string]string{"GEMINI_API_KEY": "fixture-secret-value"},
				},
				SecretValues: []string{"fixture-secret-value"},
			},
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		t.Log("\n" + report.Text())

		want := map[conformance.CheckID]conformance.Status{
			conformance.IDSingleInit:          conformance.StatusPass,
			conformance.IDTerminalContract:    conformance.StatusPass,
			conformance.IDCompleteText:        conformance.StatusPass,
			conformance.IDChannelCloses:       conformance.StatusFail,
			conformance.IDStopIdempotent:      conformance.StatusPass,
			conformance.IDNoticeMechanism:     conformance.StatusPass,
			conformance.IDNoticeBuildDrives:   conformance.StatusPass,
			conformance.IDNoticeLiveDelivery:  conformance.StatusPass,
			conformance.IDResumeContinues:     conformance.StatusNotApplicable,
			conformance.IDResumeHistoryLoaded: conformance.StatusNotApplicable,
			conformance.IDReceiptPlanValid:    conformance.StatusPass,
			conformance.IDReceiptModeProfiles: conformance.StatusPass,
			conformance.IDReceiptSecretFree:   conformance.StatusPass,
		}
		for id, status := range want {
			got, ok := report.Result(id)
			if !ok {
				t.Errorf("check %s missing from the report", id)
				continue
			}
			if got.Status != status {
				t.Errorf("check %s = %s (%s), want %s", id, got.Status, got.Reason, status)
			}
		}
		if len(report.Results) != len(want) {
			t.Errorf("report has %d results, the pinned table has %d: a check was added or removed", len(report.Results), len(want))
		}
	})
}

// TestFixture_ToolRoundTrip drives a function call through the loop: the
// model asks for a native Read, the session-local executor runs it, and the
// functionResponse folded back lets the model finish.
func TestFixture_ToolRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("fixture-file-contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := newReplayServer(t, func(req replayRequest, _ int) string {
		if req.lastIsFunctionResponse() {
			return "tool_result_final.json"
		}
		return "tool_call_read.json"
	})
	h, err := newFixtureProvider(t, srv.URL).Spawn(t.Context(), agent.Spec{Prompt: "read notes", Cwd: dir})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer func() { _ = h.Stop(context.Background()) }()

	events := drainUntilResult(t, h)
	var use *agent.ToolUseEvent
	var result *agent.ToolResultEvent
	var final agent.ResultEvent
	for _, ev := range events {
		switch e := ev.(type) {
		case agent.ToolUseEvent:
			use = &e
		case agent.ToolResultEvent:
			result = &e
		case agent.ResultEvent:
			final = e
		}
	}
	if use == nil || use.ToolName != "Read" || use.ToolUseID != "call-read-1" {
		t.Fatalf("tool use = %#v, want Read call-read-1", use)
	}
	if result == nil || result.IsError || result.Content != "fixture-file-contents" || result.ToolUseID != "call-read-1" {
		t.Fatalf("tool result = %#v, want the file contents for call-read-1", result)
	}
	if !final.Success || final.Cost == nil || final.Cost.NumTurns != 2 {
		t.Fatalf("final = %#v, want success over two turns", final)
	}
	if final.Cost.CachedInputTokens != 20 || final.Cost.ReasoningTokens != 5 {
		t.Errorf("usage = %#v, want 20 cached and 5 reasoning tokens from usageMetadata", final.Cost)
	}
	if err := conformance.CheckEventContract(events); err != nil {
		t.Errorf("event contract: %v", err)
	}
}

// TestFixture_OfferedToolsAreExecutable pins that every tool declared to the
// model is one the executor runs, and that a call for a tool the loop does
// not implement comes back as a structured error the model can recover from.
func TestFixture_OfferedToolsAreExecutable(t *testing.T) {
	t.Parallel()
	srv := newReplayServer(t, func(req replayRequest, _ int) string {
		if req.lastIsFunctionResponse() {
			return "echo_final.json"
		}
		return "unsupported_tool_call.json"
	})
	h, err := newFixtureProvider(t, srv.URL).Spawn(t.Context(), agent.Spec{Prompt: "search", Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer func() { _ = h.Stop(context.Background()) }()

	events := drainUntilResult(t, h)
	first := <-srv.seen
	var offered []string
	for _, tool := range first.Tools {
		for _, decl := range tool.FunctionDeclarations {
			offered = append(offered, decl.Name)
			if !executableTool(decl.Name) {
				t.Errorf("offered tool %q cannot be executed by the session-local executor", decl.Name)
			}
		}
	}
	if got, want := strings.Join(offered, ","), strings.Join(nativeToolNames, ","); got != want {
		t.Errorf("offered tools = %s, want %s", got, want)
	}
	var result *agent.ToolResultEvent
	for _, ev := range events {
		if e, ok := ev.(agent.ToolResultEvent); ok {
			result = &e
		}
	}
	if result == nil || !result.IsError || !strings.Contains(result.Content, "not implemented") {
		t.Fatalf("result for an unimplemented tool = %#v, want a structured error", result)
	}
}

// TestFixture_PromptBlockedIsTerminalError pins the blocked-prompt shape: no
// candidates, promptFeedback.blockReason set, one terminal error.
func TestFixture_PromptBlockedIsTerminalError(t *testing.T) {
	t.Parallel()
	srv := newReplayServer(t, func(replayRequest, int) string { return "prompt_blocked.json" })
	h, err := newFixtureProvider(t, srv.URL).Spawn(t.Context(), agent.Spec{Prompt: "x"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer func() { _ = h.Stop(context.Background()) }()

	events := drainUntilResult(t, h)
	last, ok := events[len(events)-1].(agent.ErrorEvent)
	if !ok || last.Code != "prompt_blocked" {
		t.Fatalf("last event = %#v, want a prompt_blocked ErrorEvent", events[len(events)-1])
	}
	if err := conformance.CheckTerminalContract(events); err != nil {
		t.Errorf("terminal contract: %v", err)
	}
}

// TestFixture_OneShotStructuredCompletion pins the one-shot declaration: a
// schema-constrained completion returns validated structured output over a
// single generateContent request that carries the schema natively, offers no
// tools, and ends at the terminal result although the loop keeps its event
// channel open.
func TestFixture_OneShotStructuredCompletion(t *testing.T) {
	t.Parallel()
	var captured atomic.Pointer[rawRequest]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var raw rawRequest
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Errorf("decode request: %v", err)
		}
		captured.Store(&raw)
		writeJSON(w, fixtureBody(t, "structured_final.json", ""))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
	defer cancel()
	schema := json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`)
	got, err := agent.SpawnComplete(ctx, newFixtureProvider(t, srv.URL), agent.OneShotRequest{
		Messages:       []agent.Message{{Role: "user", Content: "answer in json"}},
		ResponseSchema: schema,
	})
	if err != nil {
		t.Fatalf("SpawnComplete: %v", err)
	}
	if !got.SchemaOK || string(got.Structured) != `{"answer":"fixture"}` {
		t.Errorf("result = %+v, want schema-valid structured output", got)
	}
	req := captured.Load()
	if req == nil {
		t.Fatal("no request reached the server")
	}
	if len(req.Tools) != 0 {
		t.Errorf("one-shot request offered tools %s, want none", req.Tools)
	}
	if req.GenerationConfig.ResponseMimeType != "application/json" || len(req.GenerationConfig.ResponseSchema) == 0 {
		t.Errorf("generationConfig = %+v, want native responseSchema with application/json", req.GenerationConfig)
	}
}

// rawRequest decodes the parts of a generateContent request the one-shot
// test inspects without going through the adapter's own types.
type rawRequest struct {
	Tools            json.RawMessage `json:"tools"`
	GenerationConfig struct {
		ResponseMimeType string          `json:"responseMimeType"`
		ResponseSchema   json.RawMessage `json:"responseSchema"`
	} `json:"generationConfig"`
}
