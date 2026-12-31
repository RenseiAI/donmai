package codex

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

func TestAnnotateLaunchRPCError_NamesRejectedParameterAndPreservesUnwrap(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("rpc error -32600: thread/start.permissions requires experimentalApi capability")
	threadParams := map[string]any{
		"cwd":            "/tmp/secret-prompt-should-not-appear",
		"approvalPolicy": "on-request",
		"model":          "gpt-6.2-sol",
		"permissions":    codexReadShellProfileID,
		"config": map[string]any{
			"permissions": map[string]any{
				codexReadShellProfileID: map[string]any{"extends": ":read-only"},
			},
		},
	}
	err := annotateLaunchRPCError("thread/start", threadParams, nil, sentinel)
	if !errors.Is(err, sentinel) {
		t.Fatalf("errors.Is(err, sentinel) = false; got %v", err)
	}
	got := err.Error()
	if !strings.Contains(got, "permissions") {
		t.Errorf("error %q must name rejected parameter permissions", got)
	}
	if !strings.Contains(got, "config.default_permissions") {
		t.Errorf("error %q must diagnose missing config.default_permissions alongside config.permissions", got)
	}
	if strings.Contains(got, "secret-prompt-should-not-appear") {
		t.Errorf("error %q leaked param value", got)
	}
}

func TestAnnotateLaunchRPCError_OpaqueInvalidInputNamesSentParams(t *testing.T) {
	t.Parallel()
	turnParams := map[string]any{
		"threadId":       "thr_1",
		"input":          []map[string]any{{"type": "text", "text": "TOP_SECRET_PROMPT_VALUE"}},
		"cwd":            "/tmp/wt",
		"approvalPolicy": "on-request",
		"model":          "gpt-6.2-sol",
		"effort":         "high",
		"permissions":    codexReadShellProfileID,
	}
	err := annotateLaunchRPCError("turn/start", nil, turnParams, errors.New("invalid input parameter"))
	got := err.Error()
	for _, want := range []string{"rejected launch parameters:", "effort", "permissions", "model"} {
		if !strings.Contains(got, want) {
			t.Errorf("error %q missing %q", got, want)
		}
	}
	if strings.Contains(got, "TOP_SECRET_PROMPT_VALUE") {
		t.Errorf("error %q leaked prompt input", got)
	}
}

func TestAnnotateLaunchTurnFailure_WorkspaceRequirementsNamesParameter(t *testing.T) {
	t.Parallel()
	const rawErr = "failed to load workspace requirements: invalid input parameter"

	t.Run("missing default_permissions names config.default_permissions", func(t *testing.T) {
		t.Parallel()
		summary := summarizeLaunchParams("thread/start", map[string]any{
			"cwd":            "/tmp/wt",
			"approvalPolicy": "on-request",
			"model":          "gpt-6.2-sol",
			"permissions":    codexReadShellProfileID,
			"config": map[string]any{
				"permissions": map[string]any{codexReadShellProfileID: map[string]any{"extends": ":read-only"}},
			},
		}, map[string]any{
			"cwd":            "/tmp/wt",
			"approvalPolicy": "on-request",
			"model":          "gpt-6.2-sol",
			"permissions":    codexReadShellProfileID,
		})
		got := annotateLaunchTurnFailure(rawErr, summary)
		for _, want := range []string{rawErr, "config.default_permissions", "config.permissions", "permissions"} {
			if !strings.Contains(got, want) {
				t.Errorf("annotated error %q missing %q", got, want)
			}
		}
	})

	t.Run("with default_permissions still names permission config params", func(t *testing.T) {
		t.Parallel()
		summary := summarizeLaunchParams("thread/start", map[string]any{
			"cwd":         "/tmp/wt",
			"permissions": codexReadShellProfileID,
			"config": map[string]any{
				"default_permissions": codexReadShellProfileID,
				"permissions":         map[string]any{codexReadShellProfileID: map[string]any{"extends": ":read-only"}},
			},
		}, map[string]any{
			"cwd":         "/tmp/wt",
			"permissions": codexReadShellProfileID,
		})
		got := annotateLaunchTurnFailure(rawErr, summary)
		for _, want := range []string{rawErr, "config.permissions", "config.default_permissions", "permissions"} {
			if !strings.Contains(got, want) {
				t.Errorf("annotated error %q missing %q", got, want)
			}
		}
	})

	t.Run("non-parameter provider errors are unchanged", func(t *testing.T) {
		t.Parallel()
		summary := summarizeLaunchParams("thread/start", map[string]any{
			"permissions": codexReadShellProfileID,
		}, map[string]any{
			"permissions": codexReadShellProfileID,
		})
		for _, benign := range []string{
			"this session was not authenticated with one of your authorized hardware keys",
			"rate limit exceeded",
			"Connection failed: error sending request",
		} {
			if got := annotateLaunchTurnFailure(benign, summary); got != benign {
				t.Errorf("non-parameter error %q was altered to %q", benign, got)
			}
		}
	})
}

func TestHandleTurnFailed_WorkspaceRequirementsRejectionNamesParameter(t *testing.T) {
	t.Parallel()
	srvR, cliW := io.Pipe()
	cliR, srvW := io.Pipe()
	t.Cleanup(func() {
		_ = srvR.Close()
		_ = cliW.Close()
		_ = cliR.Close()
		_ = srvW.Close()
	})

	go func() {
		dec := json.NewDecoder(srvR)
		enc := json.NewEncoder(srvW)
		for {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if err := dec.Decode(&req); err != nil {
				return
			}
			switch req.Method {
			case "initialize":
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
			case "config/batchWrite":
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"status": "ok"}})
			case "config/read":
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"config": map[string]any{"mcp_servers": map[string]any{}}}})
			case "mcpServerStatus/list":
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"data": []any{}}})
			case "skills/list":
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"data": []any{}}})
			case "thread/start":
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"thread": map[string]any{"id": "thr-lp-1"}}})
			case "turn/start":
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"turn": map[string]any{"id": "turn-1", "status": "inProgress"}}})
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"method":  "turn/completed",
					"params": map[string]any{
						"threadId": "thr-lp-1",
						"turn": map[string]any{
							"id":     "turn-1",
							"status": "failed",
							"error":  map[string]any{"message": "failed to load workspace requirements: invalid input parameter"},
						},
					},
				})
			}
		}
	}()

	p, err := New(Options{
		skipProcess:      true,
		stdinOverride:    cliW,
		stdoutOverride:   cliR,
		stderrOverride:   io.NopCloser(strings.NewReader("")),
		HandshakeTimeout: testlimit.Hang,
		RPCTimeout:       testlimit.Hang,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = p.Shutdown(t.Context()) })

	spec := agent.Spec{
		Cwd:          t.TempDir(),
		Model:        "gpt-6.2-sol",
		Effort:       agent.EffortHigh,
		Prompt:       "DO_NOT_LEAK_PROMPT_BODY",
		SandboxLevel: agent.SandboxWorkspaceWrite,
		Autonomous:   true,
		PermissionConfig: &agent.PermissionConfig{
			DisallowPatterns: []string{"Bash", "Read(~/.ssh/**)"},
		},
	}
	h, err := p.Spawn(t.Context(), spec)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	events := drainEvents(t, h.Events(), testlimit.Hang)
	var result *agent.ResultEvent
	for _, ev := range events {
		if r, ok := ev.(agent.ResultEvent); ok {
			r := r
			result = &r
		}
	}
	if result == nil || result.Success || len(result.Errors) == 0 {
		t.Fatalf("expected failed ResultEvent with error, got %+v", result)
	}
	msg := result.Errors[0]
	if !strings.Contains(msg, "failed to load workspace requirements: invalid input parameter") {
		t.Errorf("ResultEvent error %q lost provider message", msg)
	}
	if !strings.Contains(msg, "rejected launch parameter") {
		t.Errorf("ResultEvent error %q did not name rejected launch parameter", msg)
	}
	if strings.Contains(msg, "DO_NOT_LEAK_PROMPT_BODY") {
		t.Errorf("ResultEvent error %q leaked prompt text", msg)
	}
}
