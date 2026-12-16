package codex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
)

const liveGatewayLaunchBearer = "launch-bearer-fixture"

func liveGatewayFixtureServers() []agent.MCPServerConfig {
	return []agent.MCPServerConfig{
		{
			Name: "donmai-platform",
			Type: "http",
			URL:  "https://platform.example/api/mcp/session-1",
			Headers: map[string]string{
				"Authorization": "Bearer " + liveGatewayLaunchBearer,
				"X-Trace":       "on",
			},
		},
		{Name: "local-tool", Type: "stdio", Command: "/bin/true"},
	}
}

func TestLiveGatewayServersRewritesOnlyQualifyingGateway(t *testing.T) {
	t.Parallel()
	tokenFile := filepath.Join(t.TempDir(), "mcp-token")
	notPlatform := liveGatewayFixtureServers()
	notPlatform[0].Name = "custom"
	tests := []struct {
		name    string
		servers []agent.MCPServerConfig
		env     map[string]string
		goos    string
		want    bool
	}{
		{"token file set", liveGatewayFixtureServers(), map[string]string{mcpGatewayTokenFileEnv: tokenFile}, "linux", true},
		{"token file unset", liveGatewayFixtureServers(), nil, "linux", false},
		{"token file blank", liveGatewayFixtureServers(), map[string]string{mcpGatewayTokenFileEnv: "  "}, "linux", false},
		{"token file relative", liveGatewayFixtureServers(), map[string]string{mcpGatewayTokenFileEnv: "mcp-token"}, "linux", false},
		{"windows", liveGatewayFixtureServers(), map[string]string{mcpGatewayTokenFileEnv: tokenFile}, "windows", false},
		{"not the platform gateway", notPlatform, map[string]string{mcpGatewayTokenFileEnv: tokenFile}, "linux", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, bearer, authKey, ok := liveGatewayServers(tc.servers, tc.env, "/tmp/fallback", tc.goos)
			if ok != tc.want {
				t.Fatalf("ok = %v, want %v", ok, tc.want)
			}
			helper, hasHelper := agent.ProtectedRuntimeMCPHeadersHelper(out[0])
			if !tc.want {
				if hasHelper || out[0].Headers["Authorization"] == "" {
					t.Fatalf("non-qualifying gateway was rewritten: %#v", out[0])
				}
				return
			}
			if bearer != liveGatewayLaunchBearer || authKey != "Authorization" {
				t.Fatalf("bearer/authKey = %q/%q", bearer, authKey)
			}
			if !hasHelper || strings.Contains(helper, liveGatewayLaunchBearer) || !strings.Contains(helper, tokenFile) {
				t.Fatalf("helper = %q", helper)
			}
			if _, present := out[0].Headers["Authorization"]; present || out[0].Headers["X-Trace"] != "on" {
				t.Fatalf("headers = %#v", out[0].Headers)
			}
			if tc.servers[0].Headers["Authorization"] == "" {
				t.Fatal("input servers were mutated")
			}
			if len(out) != 2 || out[1].Name != "local-tool" {
				t.Fatalf("trailing servers changed: %#v", out)
			}
		})
	}
}

func runGatewayHelper(t *testing.T, helper string) string {
	t.Helper()
	out, err := exec.Command("/bin/sh", "-c", helper).Output() //nolint:gosec // test-authored helper text
	if err != nil {
		t.Fatalf("helper failed: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func TestLiveGatewayHelperRereadsTokenFileAndFallsBack(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell helper")
	}
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "it's token")
	fallback := filepath.Join(dir, codexMCPGatewayFallbackFile)
	if err := writeGatewayFallbackBearer(fallback, "fallback-bearer"); err != nil {
		t.Fatal(err)
	}
	helper := liveGatewayHeadersHelper(tokenFile, fallback)
	steps := []struct {
		name  string
		write func() error
		want  string
	}{
		{"missing live file uses fallback", func() error { return nil }, "fallback-bearer"},
		{"launch token", func() error { return os.WriteFile(tokenFile, []byte("first\n"), 0o600) }, "first"},
		{"atomic rotation", func() error {
			next := tokenFile + ".next"
			if err := os.WriteFile(next, []byte("second"), 0o600); err != nil {
				return err
			}
			return os.Rename(next, tokenFile)
		}, "second"},
		{"empty live file uses fallback", func() error { return os.WriteFile(tokenFile, nil, 0o600) }, "fallback-bearer"},
	}
	for _, step := range steps {
		if err := step.write(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		var got map[string]string
		raw := runGatewayHelper(t, helper)
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("%s: helper output %q: %v", step.name, raw, err)
		}
		if got["Authorization"] != "Bearer "+step.want || len(got) != 1 {
			t.Fatalf("%s: headers = %#v, want Bearer %s", step.name, got, step.want)
		}
	}
}

func TestWriteGatewayFallbackBearerIsPrivateAndExclusive(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), codexMCPGatewayFallbackFile)
	if err := writeGatewayFallbackBearer(path, "secret"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %04o, want 0600", info.Mode().Perm())
	}
	if raw, _ := os.ReadFile(path); string(raw) != "secret" { //nolint:gosec // test temp file
		t.Fatalf("content = %q", raw)
	}
	if err := writeGatewayFallbackBearer(path, "other"); err == nil {
		t.Fatal("existing fallback file was overwritten")
	}
}

// fakeCodexInventory models `codex mcp list|get --json` for a codex that
// either supports http_headers_helper, rejects it under --strict-config, or
// silently drops it.
func fakeCodexInventory(mode string, helper string) interactiveMCPInventoryRunner {
	return func(_ context.Context, _, _ string, _ []string, configArgs, queryArgs []string) ([]byte, error) {
		usesHelper := slices.ContainsFunc(configArgs, func(arg string) bool { return strings.Contains(arg, `"http_headers_helper"=`) })
		if usesHelper && mode == "strict-reject" {
			return nil, errors.New("unknown field http_headers_helper")
		}
		servers := liveGatewayFixtureServers()
		entries := make([]codexMCPInventoryEntry, 0, len(servers))
		for _, server := range servers {
			entry := codexMCPInventoryEntry{Name: server.Name, Enabled: true}
			if server.Type == "http" {
				entry.Transport.Type = "streamable_http"
				entry.Transport.URL = server.URL
				entry.Transport.EnvHTTPHeaders = map[string]string{}
				for header := range server.Headers {
					if usesHelper && header == "Authorization" {
						continue
					}
					entry.Transport.EnvHTTPHeaders[header] = codexHTTPHeaderEnvName(server.Name, header)
				}
				if usesHelper && mode == "supported" {
					h := helper
					entry.Transport.HTTPHeadersHelper = &h
				}
			} else {
				entry.Transport.Type = "stdio"
				entry.Transport.Command = server.Command
			}
			entries = append(entries, entry)
		}
		if slices.Contains(queryArgs, "list") {
			return json.Marshal(entries)
		}
		for _, entry := range entries {
			if entry.Name == queryArgs[2] {
				return json.Marshal(entry)
			}
		}
		return nil, errors.New("no such server")
	}
}

func TestPreferLiveInteractiveGatewayHeader(t *testing.T) {
	t.Parallel()
	authEnv := codexHTTPHeaderEnvName("donmai-platform", "Authorization")
	tests := []struct {
		name     string
		inv      string
		tokenEnv bool
		resume   bool
		wantLive bool
	}{
		{"supported codex uses helper", "supported", true, false, true},
		{"supported codex on resume uses helper", "supported", true, true, true},
		{"strict codex rejects field keeps static", "strict-reject", true, false, false},
		{"old codex drops field keeps static", "drops", true, false, false},
		{"no token file keeps static", "supported", false, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tokenFile := filepath.Join(t.TempDir(), "mcp-token")
			env := map[string]string{}
			if tc.tokenEnv {
				env[mcpGatewayTokenFileEnv] = tokenFile
			}
			spec := agent.Spec{Cwd: t.TempDir(), Env: env, MCPServers: liveGatewayFixtureServers(), Prompt: "hi"}
			if tc.resume {
				spec.SessionName = "named"
				spec.Interactive = &agent.InteractiveSpec{ResumeExisting: true}
			}
			launch, err := buildInteractiveLaunchEnv(spec, func(string) string { return "" })
			if err != nil {
				t.Fatal(err)
			}
			if launch.argv[launch.mcpOverrideIndex-1] != "--config" || !strings.Contains(launch.argv[launch.mcpOverrideIndex], "mcp_servers") {
				t.Fatalf("mcpOverrideIndex %d does not address the MCP override in %q", launch.mcpOverrideIndex, launch.argv)
			}
			config, err := newCodexConfigBoundary(t.TempDir(), false)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = config.remove() })
			fallback := filepath.Join(config.home, codexMCPGatewayFallbackFile)
			helper := liveGatewayHeadersHelper(tokenFile, fallback)
			opts := Options{interactiveMCPInventoryRunner: fakeCodexInventory(tc.inv, helper)}
			spec.Env = launch.env

			gotSpec, gotLaunch, live := preferLiveInteractiveGatewayHeader(t.Context(), opts, "codex", spec, launch, config, "linux")
			if live != tc.wantLive {
				t.Fatalf("live = %v, want %v", live, tc.wantLive)
			}
			// The runner's bearer-expiry advisory is suppressed only when the
			// helper was actually kept, and the record is consumed once.
			p := &Provider{}
			if kept := p.KeptLiveMCPGatewayBearer(tokenFile); kept != tc.wantLive {
				t.Fatalf("KeptLiveMCPGatewayBearer = %v, want %v", kept, tc.wantLive)
			}
			if p.KeptLiveMCPGatewayBearer(tokenFile) {
				t.Fatal("live bearer record was not consumed")
			}
			override := gotLaunch.argv[gotLaunch.mcpOverrideIndex]
			_, fallbackErr := os.Stat(fallback)
			if !tc.wantLive {
				if strings.Contains(override, "http_headers_helper") || gotLaunch.env[authEnv] != "Bearer "+liveGatewayLaunchBearer {
					t.Fatalf("static launch not kept: %s", override)
				}
				if !errors.Is(fallbackErr, os.ErrNotExist) {
					t.Fatalf("fallback file left behind: %v", fallbackErr)
				}
				return
			}
			if !strings.Contains(override, `"http_headers_helper"=`) || strings.Contains(override, liveGatewayLaunchBearer) {
				t.Fatalf("live override = %s", override)
			}
			if _, present := gotLaunch.env[authEnv]; present {
				t.Fatal("static Authorization variable still reaches the child")
			}
			if gotLaunch.env[codexHTTPHeaderEnvName("donmai-platform", "X-Trace")] != "on" {
				t.Fatal("non-Authorization header variable was dropped")
			}
			if h, ok := agent.ProtectedRuntimeMCPHeadersHelper(gotSpec.MCPServers[0]); !ok || h != helper {
				t.Fatalf("spec helper = %q", h)
			}
			info, err := os.Stat(fallback)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("fallback mode = %04o", info.Mode().Perm())
			}
			if raw, _ := os.ReadFile(fallback); string(raw) != liveGatewayLaunchBearer { //nolint:gosec // test temp file
				t.Fatalf("fallback content = %q", raw)
			}
			if err := config.remove(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(fallback); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("fallback survived boundary removal: %v", err)
			}
		})
	}
}

func TestCompareInteractiveMCPEntryHeadersHelper(t *testing.T) {
	t.Parallel()
	plain := agent.MCPServerConfig{Name: "p", Type: "http", URL: "https://x.example/api/mcp/s"}
	withHelper, err := agent.WithProtectedRuntimeMCPHeadersHelper(plain, "helper-a")
	if err != nil {
		t.Fatal(err)
	}
	entry := func(helper *string) codexMCPInventoryEntry {
		e := codexMCPInventoryEntry{Name: "p", Enabled: true}
		e.Transport.Type = "streamable_http"
		e.Transport.URL = plain.URL
		e.Transport.HTTPHeadersHelper = helper
		return e
	}
	a, b := "helper-a", "helper-b"
	tests := []struct {
		name string
		want agent.MCPServerConfig
		got  codexMCPInventoryEntry
		ok   bool
	}{
		{"requested helper reads back", withHelper, entry(&a), true},
		{"requested helper missing", withHelper, entry(nil), false},
		{"requested helper differs", withHelper, entry(&b), false},
		{"unrequested helper widens", plain, entry(&a), false},
		{"no helper either side", plain, entry(nil), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := compareInteractiveMCPEntry(tc.want, tc.got); (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}
