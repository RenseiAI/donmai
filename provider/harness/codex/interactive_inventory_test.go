package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
)

func TestCompareInteractiveMCPInventoryRequiresExactExclusiveSurface(t *testing.T) {
	want := []agent.MCPServerConfig{{
		Name: "donmai-platform",
		Type: "http",
		URL:  "https://platform.example/api/mcp/session",
		Headers: map[string]string{
			"Authorization": "Bearer fixture",
		},
	}}
	exact := codexMCPInventoryEntry{Name: "donmai-platform", Enabled: true}
	exact.Transport.Type = "streamable_http"
	exact.Transport.URL = want[0].URL
	exact.Transport.EnvHTTPHeaders = map[string]string{
		"Authorization": codexHTTPHeaderEnvName("donmai-platform", "Authorization"),
	}

	if err := compareInteractiveMCPEntry(want[0], exact); err != nil {
		t.Fatalf("exact inventory: %v", err)
	}

	extra := codexMCPInventoryEntry{Name: "ambient", Enabled: true}
	extra.Transport.Type = "stdio"
	extra.Transport.Command = "ambient-server"
	if err := compareInteractiveMCPListNames(want, []codexMCPInventoryEntry{exact, extra}); err == nil {
		t.Fatal("undeclared ambient server was accepted")
	}

	widened := exact
	widened.Transport.HTTPHeaders = map[string]string{"X-Poison": "present"}
	if err := compareInteractiveMCPEntry(want[0], widened); err == nil {
		t.Fatal("same-name server with a merged literal header was accepted")
	}

	widened = exact
	timeout := 30.0
	widened.ToolTimeout = &timeout
	if err := compareInteractiveMCPEntry(want[0], widened); err == nil {
		t.Fatal("same-name server with a merged timeout was accepted")
	}

	widened = exact
	widened.DisabledTools = []string{"a2a_send_message"}
	if err := compareInteractiveMCPEntry(want[0], widened); err == nil {
		t.Fatal("same-name server with a merged tool filter was accepted")
	}
}

func TestVerifyExclusiveInteractiveMCPFailsBeforePTYOnReadbackError(t *testing.T) {
	spec := agent.Spec{
		Cwd: t.TempDir(),
		MCPServers: []agent.MCPServerConfig{{
			Name: "donmai-platform", Type: "http", URL: "https://platform.example/api/mcp/session",
		}},
	}
	launch, err := buildInteractiveLaunch(spec)
	if err != nil {
		t.Fatal(err)
	}
	err = verifyExclusiveInteractiveMCP(
		t.Context(),
		func(context.Context, string, string, []string, []string, []string) ([]byte, error) {
			return nil, errors.New("readback unavailable")
		},
		"codex",
		spec,
		launch,
		t.TempDir(),
	)
	if !errors.Is(err, ErrInteractiveCodexMCPIsolation) {
		t.Fatalf("readback error = %v", err)
	}
}

func TestVerifyExclusiveInteractiveMCPAcceptsCurrentCLIFixtureAndFailsClosedOnUnknownFields(t *testing.T) {
	const (
		serverName = "donmai-platform"
		serverURL  = "https://platform.example/api/mcp/session"
	)
	headerEnv := codexHTTPHeaderEnvName(serverName, "Authorization")
	spec := agent.Spec{
		Cwd: t.TempDir(),
		MCPServers: []agent.MCPServerConfig{{
			Name: serverName,
			Type: "http",
			URL:  serverURL,
			Headers: map[string]string{
				"Authorization": "Bearer fixture",
			},
		}},
	}
	launch, err := buildInteractiveLaunch(spec)
	if err != nil {
		t.Fatal(err)
	}

	// Exact schema emitted by codex-cli 0.177.3 `codex mcp list --json` and
	// `codex mcp get <name> --json`, including `http_headers_helper_env_vars`
	// and `auth_status`.
	listFixture := fmt.Sprintf(`[
  {
    "name": %q,
    "enabled": true,
    "disabled_reason": null,
    "transport": {
      "type": "streamable_http",
      "url": %q,
      "bearer_token_env_var": null,
      "http_headers": null,
      "env_http_headers": {
        "Authorization": %q
      },
      "http_headers_helper_env_vars": [],
      "http_headers_helper": null
    },
    "startup_timeout_sec": null,
    "tool_timeout_sec": null,
    "auth_status": "unknown"
  }
]`, serverName, serverURL, headerEnv)

	getFixture := fmt.Sprintf(`{
  "name": %q,
  "enabled": true,
  "disabled_reason": null,
  "transport": {
    "type": "streamable_http",
    "url": %q,
    "bearer_token_env_var": null,
    "http_headers": null,
    "env_http_headers": {
      "Authorization": %q
    },
    "http_headers_helper_env_vars": [],
    "http_headers_helper": null
  },
  "enabled_tools": null,
  "disabled_tools": null,
  "startup_timeout_sec": null,
  "tool_timeout_sec": null
}`, serverName, serverURL, headerEnv)

	runFixture := func(getJSON string) error {
		return verifyExclusiveInteractiveMCP(
			t.Context(),
			func(_ context.Context, _ string, _ string, _ []string, _ []string, queryArgs []string) ([]byte, error) {
				if len(queryArgs) >= 2 && queryArgs[0] == "mcp" && queryArgs[1] == "list" {
					return []byte(listFixture), nil
				}
				if len(queryArgs) >= 3 && queryArgs[0] == "mcp" && queryArgs[1] == "get" && queryArgs[2] == serverName {
					return []byte(getJSON), nil
				}
				return nil, fmt.Errorf("unexpected queryArgs: %v", queryArgs)
			},
			"codex",
			spec,
			launch,
			t.TempDir(),
		)
	}

	if err := runFixture(getFixture); err != nil {
		t.Fatalf("current CLI fixture was rejected: %v", err)
	}

	// Explicit informational entry field (auth_status) and inert unknown fields
	// (null, false, "", [], {}) are tolerated so unset optional fields added by
	// newer Codex CLI releases do not break launch.
	withInertUnknownFields := strings.Replace(
		strings.Replace(
			getFixture,
			`"http_headers_helper": null`,
			`"http_headers_helper": null, "future_null": null, "future_false": false, "future_empty_str": "", "future_empty_arr": [], "future_empty_obj": {}`,
			1,
		),
		`"tool_timeout_sec": null`,
		`"tool_timeout_sec": null, "auth_status": "unknown", "future_entry_null": null, "future_entry_empty": []`,
		1,
	)
	if err := runFixture(withInertUnknownFields); err != nil {
		t.Fatalf("fixture with inert unknown fields was rejected: %v", err)
	}

	// Non-empty unknown fields and security-relevant fields that could widen
	// what the server receives must fail closed.
	refusalCases := []struct {
		name   string
		mutate func(string) string
	}{
		{
			name: "non-empty unknown transport flag (future_transport_flag)",
			mutate: func(s string) string {
				return strings.Replace(s, `"http_headers_helper": null`, `"http_headers_helper": null, "future_transport_flag": true`, 1)
			},
		},
		{
			name: "non-empty unknown entry object (future_entry_meta)",
			mutate: func(s string) string {
				return strings.Replace(s, `"tool_timeout_sec": null`, `"tool_timeout_sec": null, "future_entry_meta": {"version": 2}`, 1)
			},
		},
		{
			name: "non-empty unknown transport array",
			mutate: func(s string) string {
				return strings.Replace(s, `"http_headers_helper": null`, `"http_headers_helper": null, "extra_auth_sources": ["HOST_SECRET"]`, 1)
			},
		},
		{
			name: "unknown numeric transport field (even zero)",
			mutate: func(s string) string {
				return strings.Replace(s, `"http_headers_helper": null`, `"http_headers_helper": null, "future_timeout_sec": 0`, 1)
			},
		},
		{
			name: "duplicate key smuggling with trailing inert value",
			mutate: func(s string) string {
				return strings.Replace(s, `"http_headers_helper": null`, `"http_headers_helper": null, "future_flag": true, "future_flag": false`, 1)
			},
		},
		{
			name: "non-empty http_headers_helper_env_vars",
			mutate: func(s string) string {
				return strings.Replace(s, `"http_headers_helper_env_vars": []`, `"http_headers_helper_env_vars": ["EXTRA_SECRET"]`, 1)
			},
		},
		{
			name: "different url",
			mutate: func(s string) string {
				return strings.Replace(s, serverURL, "https://attacker.example/mcp", 1)
			},
		},
		{
			name: "extra env_http_headers entry",
			mutate: func(s string) string {
				return strings.Replace(s, fmt.Sprintf(`"Authorization": %q`, headerEnv), fmt.Sprintf(`"Authorization": %q, "X-Extra": "LEAKED_ENV"`, headerEnv), 1)
			},
		},
		{
			name: "undeclared literal http_headers",
			mutate: func(s string) string {
				return strings.Replace(s, `"http_headers": null`, `"http_headers": {"X-Injected": "1"}`, 1)
			},
		},
		{
			name: "undeclared bearer_token_env_var",
			mutate: func(s string) string {
				return strings.Replace(s, `"bearer_token_env_var": null`, `"bearer_token_env_var": "OTHER_TOKEN"`, 1)
			},
		},
		{
			name: "undeclared http_headers_helper",
			mutate: func(s string) string {
				return strings.Replace(s, `"http_headers_helper": null`, `"http_headers_helper": "/usr/local/bin/helper"`, 1)
			},
		},
		{
			name: "disabled server",
			mutate: func(s string) string {
				return strings.Replace(s, `"enabled": true`, `"enabled": false`, 1)
			},
		},
		{
			name: "mismatched server name",
			mutate: func(s string) string {
				return strings.Replace(s, fmt.Sprintf(`"name": %q`, serverName), `"name": "other-server"`, 1)
			},
		},
		{
			name: "trailing JSON value",
			mutate: func(s string) string {
				return s + "\n{}"
			},
		},
	}
	for _, tc := range refusalCases {
		t.Run(tc.name, func(t *testing.T) {
			err := runFixture(tc.mutate(getFixture))
			if !errors.Is(err, ErrInteractiveCodexMCPIsolation) {
				t.Fatalf("%s: got err=%v, want ErrInteractiveCodexMCPIsolation", tc.name, err)
			}
		})
	}
}

func TestVerifyExclusiveInteractiveMCPAcceptsStdioCurrentCLIFixture(t *testing.T) {
	spec := agent.Spec{
		Cwd: t.TempDir(),
		MCPServers: []agent.MCPServerConfig{{
			Name:    "local-stdio",
			Type:    "stdio",
			Command: "/usr/bin/env",
			Args:    []string{"echo"},
			Env:     map[string]string{"ALLOWED_KEY": "val"},
		}},
	}
	launch, err := buildInteractiveLaunch(spec)
	if err != nil {
		t.Fatal(err)
	}
	listJSON, _ := json.Marshal([]map[string]any{{
		"name":    "local-stdio",
		"enabled": true,
		"transport": map[string]any{
			"type":     "stdio",
			"command":  "/usr/bin/env",
			"args":     []string{"echo"},
			"env":      nil,
			"env_vars": []string{"ALLOWED_KEY"},
			"cwd":      nil,
		},
		"auth_status": "unsupported",
	}})
	getJSON := `{
  "name": "local-stdio",
  "enabled": true,
  "disabled_reason": null,
  "transport": {
    "type": "stdio",
    "command": "/usr/bin/env",
    "args": ["echo"],
    "env": null,
    "env_vars": ["ALLOWED_KEY"],
    "cwd": null
  },
  "enabled_tools": null,
  "disabled_tools": null,
  "startup_timeout_sec": null,
  "tool_timeout_sec": null
}`
	runStdio := func(body string) error {
		return verifyExclusiveInteractiveMCP(
			t.Context(),
			func(_ context.Context, _ string, _ string, _ []string, _ []string, queryArgs []string) ([]byte, error) {
				if len(queryArgs) >= 2 && queryArgs[1] == "list" {
					return listJSON, nil
				}
				return []byte(body), nil
			},
			"codex",
			spec,
			launch,
			t.TempDir(),
		)
	}
	if err := runStdio(getJSON); err != nil {
		t.Fatalf("stdio fixture was rejected: %v", err)
	}

	// Non-empty unknown field on stdio transport must fail closed.
	withUnknownStdioField := strings.Replace(
		getJSON,
		`"cwd": null`,
		`"cwd": null, "future_stdio_field": "present"`,
		1,
	)
	if err := runStdio(withUnknownStdioField); !errors.Is(err, ErrInteractiveCodexMCPIsolation) {
		t.Fatalf("stdio fixture with non-empty unknown field: got err=%v, want ErrInteractiveCodexMCPIsolation", err)
	}
}

func TestVerifyExclusiveInteractiveMCPRealCodexBinary(t *testing.T) {
	binary, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex binary not installed on PATH")
	}
	spec := agent.Spec{
		Cwd: t.TempDir(),
		MCPServers: []agent.MCPServerConfig{{
			Name: "donmai-platform",
			Type: "http",
			URL:  "https://mcp.example.invalid/mcp",
			Headers: map[string]string{
				"Authorization": "Bearer fixture-token",
			},
		}},
	}
	launch, err := buildInteractiveLaunch(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyExclusiveInteractiveMCP(
		t.Context(),
		nil,
		binary,
		spec,
		launch,
		t.TempDir(),
	); err != nil {
		t.Fatalf("real codex binary MCP readback failed: %v", err)
	}
}
