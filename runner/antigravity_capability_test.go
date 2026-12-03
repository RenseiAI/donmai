package runner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/executioncell"
	"github.com/RenseiAI/donmai/provider/acp"
	"github.com/RenseiAI/donmai/provider/harness/antigravity"
	"github.com/RenseiAI/donmai/provider/harness/codex"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/stagewire"
)

// Sessions that reach the Antigravity harness through Run, with the real
// adapter and the stand-in program, when the program lacks a capability
// the session needs (the adapter learns it at initialize).

// programStarts returns the process ids the stand-in recorded, one per
// start.
func programStarts(t *testing.T, path string) []int {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own file.
	if err != nil {
		t.Fatalf("the program never started: %v", err)
	}
	var pids []int
	for _, line := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(line)
		if err != nil {
			t.Fatalf("starts file line %q: %v", line, err)
		}
		pids = append(pids, pid)
	}
	return pids
}

// programGone reports whether pid no longer exists: the adapter reaps the
// program before it returns a refusal.
func programGone(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return true
	}
	return errors.Is(p.Signal(syscall.Signal(0)), os.ErrProcessDone)
}

// TestAntigravityCapabilityRefusalThroughRunner: a session reached through
// Run whose program does not advertise system prompt append (every session
// the runner composes appends instructions), or HTTP MCP servers (the
// runner composes the platform's HTTP MCP gateway for a session with a
// session bearer), ends spawn-failed with the typed code and channel in its
// failure text and its terminal status, after exactly one program start
// under a stage retry policy of two retries, and the program is gone.
func TestAntigravityCapabilityRefusalThroughRunner(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(t *testing.T)
		bearer  bool
		channel string
	}{
		{"system prompt append not advertised", func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "no-append")
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(acpAgentNoAppendAfterEnv, marker)
		}, false, "harness_protocol"},
		{"HTTP MCP servers not advertised", func(*testing.T) {}, true, "mcp_server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup(t)
			starts := filepath.Join(t.TempDir(), "starts")
			t.Setenv(acpAgentStartsEnv, starts)
			platform := newRecordingPlatformServer(t)
			var provider *antigravityThroughRunner
			res, _ := runScriptedSession(t, scriptedSession{
				workType: "qa", skipSteering: true, harness: string(agent.HarnessAntigravity), platform: platform,
				provider: func(base agent.HarnessProvider) agent.Provider {
					provider, _ = newAntigravityThroughRunner(t, base, nil)
					return provider
				},
				work: func(qw *QueuedWork) {
					qw.Retry = &stagewire.Retry{Retries: 2}
					if tc.bearer {
						qw.McpAuthToken = "runner-test-session-bearer"
					}
				},
			})
			provider.mu.Lock()
			spec, spawnErr := provider.spec, provider.spawnErr
			provider.mu.Unlock()
			if tc.bearer && !slices.ContainsFunc(spec.MCPServers, func(s agent.MCPServerConfig) bool { return s.Type == "http" }) {
				t.Fatalf("Spec.MCPServers = %+v; want the runner's HTTP gateway", spec.MCPServers)
			}
			want := "(delivery_unsupported, channel=" + tc.channel + ")"
			if !errors.Is(spawnErr, agent.ErrSpawnFailed) || !strings.Contains(spawnErr.Error(), want) {
				t.Fatalf("adapter answer = %v; want the typed refusal %s", spawnErr, want)
			}
			if res.Status != "failed" || res.FailureMode != FailureSpawn || !strings.Contains(res.Error, want) {
				t.Fatalf("Status=%q Mode=%q Error=%q; want failed/spawn-failed carrying %s", res.Status, res.FailureMode, res.Error, want)
			}
			var status struct {
				FailureMode string `json:"failureMode"`
				Error       struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			raw, _ := json.Marshal(platform.terminalStatus(t))
			if err := json.Unmarshal(raw, &status); err != nil || status.FailureMode != FailureSpawn || !strings.Contains(status.Error.Message, want) {
				t.Fatalf("terminal status %s; want spawn-failed carrying %s", raw, want)
			}
			pids := programStarts(t, starts)
			if len(pids) != 1 {
				t.Fatalf("program starts = %v; want exactly one under a retry policy", pids)
			}
			if !programGone(pids[0]) {
				t.Fatalf("the program (pid %d) is still running after the refusal", pids[0])
			}
		})
	}
}

// TestAntigravityRunnerComposedMCPServerReachesSessionNew: the platform's
// HTTP MCP gateway the runner composes for a session with a session bearer
// reaches the program's session/new as an HTTP server, at the session's
// gateway address, when the program advertises HTTP MCP servers.
func TestAntigravityRunnerComposedMCPServerReachesSessionNew(t *testing.T) {
	t.Setenv(acpAgentHTTPMCPEnv, "1")
	var provider *antigravityThroughRunner
	var report string
	res, _ := runScriptedSession(t, scriptedSession{
		workType: "qa", skipSteering: true, harness: string(agent.HarnessAntigravity),
		provider: func(base agent.HarnessProvider) agent.Provider {
			provider, report = newAntigravityThroughRunner(t, base, nil)
			return provider
		},
		work: func(qw *QueuedWork) { qw.McpAuthToken = "runner-test-session-bearer" },
	})
	provider.mu.Lock()
	spawnErr := provider.spawnErr
	provider.mu.Unlock()
	if spawnErr != nil {
		t.Fatalf("the adapter refused the session: %v (status %q)", spawnErr, res.Status)
	}
	var sent struct {
		MCPServers []struct {
			Type string `json:"type"`
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"mcpServers"`
	}
	r := readACPAgentReport(t, report)
	if err := json.Unmarshal(r.NewSession, &sent); err != nil {
		t.Fatalf("session/new params %s: %v", r.NewSession, err)
	}
	found := false
	for _, s := range sent.MCPServers {
		if s.Name == platformMCPServerName() && s.Type == "http" && strings.HasSuffix(s.URL, "/api/mcp/"+queuedWorkBase("MANIFEST-FOLLOWUP").SessionID) {
			found = true
		}
	}
	if !found {
		t.Fatalf("session/new mcpServers = %s; want the runner's gateway %q", r.NewSession, platformMCPServerName())
	}
	if res.Status != "completed" {
		t.Errorf("Status = %q (%s: %s); want completed", res.Status, res.FailureMode, res.Error)
	}
}

// TestAntigravityIdleWakeCapabilityRefusal: a message after the turn wakes
// the session by Resume; the resumed program does not advertise system
// prompt append, so Resume ends with the typed refusal, the resumed program
// is gone, and the message is reported to its sender as not delivered
// (resume_failed), never lost; the session keeps its first turn's outcome.
func TestAntigravityIdleWakeCapabilityRefusal(t *testing.T) {
	t.Setenv(acpAgentResumeEnv, "1")
	t.Setenv(acpAgentNoAppendAfterEnv, filepath.Join(t.TempDir(), "no-append"))
	starts := filepath.Join(t.TempDir(), "starts")
	t.Setenv(acpAgentStartsEnv, starts)
	platform := newRecordingPlatformServer(t)
	var provider *antigravityThroughRunner
	res, _ := runScriptedSession(t, scriptedSession{
		workType: "qa", skipSteering: true, harness: string(agent.HarnessAntigravity), platform: platform,
		inject: "recall: a message that arrives after the turn",
		provider: func(base agent.HarnessProvider) agent.Provider {
			provider, _ = newAntigravityThroughRunner(t, base, nil)
			return provider
		},
	})
	provider.mu.Lock()
	spawnErr, resumeErr, resumed := provider.spawnErr, provider.resumeErr, provider.resumed
	provider.mu.Unlock()
	if spawnErr != nil {
		t.Fatalf("the first program was refused: %v", spawnErr)
	}
	if !resumed {
		t.Fatalf("the idle session was not woken: status %q (%s: %s)", res.Status, res.FailureMode, res.Error)
	}
	var denial *agent.PromptAdaptationError
	if !errors.As(resumeErr, &denial) || denial.Code != agent.PromptDenialDeliveryUnsupported || denial.Channel != agent.PromptChannelHarnessProtocol {
		t.Fatalf("Resume = %v; want the typed system prompt append refusal", resumeErr)
	}
	pids := programStarts(t, starts)
	if len(pids) != 2 {
		t.Fatalf("program starts = %v; want the first program and the woken one", pids)
	}
	for _, pid := range pids {
		if !programGone(pid) {
			t.Errorf("program pid %d is still running", pid)
		}
	}
	var notice string
	for _, body := range platform.activityPosts() {
		if strings.Contains(string(body), agent.MessageNotDeliveredPhrase) {
			notice = string(body)
		}
	}
	if notice == "" || !strings.Contains(notice, wakeResumeFailed) {
		t.Fatalf("no %q notice with reason %s among %d activity posts", agent.MessageNotDeliveredPhrase, wakeResumeFailed, len(platform.activityPosts()))
	}
	// The sender learns which capability refused the wake, not only the log.
	if !strings.Contains(notice, `"denial":"delivery_unsupported"`) || !strings.Contains(notice, `"channel":"harness_protocol"`) {
		t.Fatalf("the notice does not name the typed denial and its channel: %s", notice)
	}
	// The session's own turn finished before the message arrived; the
	// refused wake does not change its outcome.
	if res.Status != "completed" {
		t.Errorf("Status = %q (%s: %s); want the first turn's completed", res.Status, res.FailureMode, res.Error)
	}
}

// TestAntigravityPlatformMCPBridgeStdioReachesSessionNew proves that when an
// embedder supplies Options.PlatformMCPBridge returning a stdio bridge server,
// a dispatched Antigravity session whose ACP program does NOT advertise HTTP
// MCP servers (no acpAgentHTTPMCPEnv) succeeds end-to-end: session/new receives
// the stdio MCP server with no bearer token in argv/config, while the runner
// still supplies MCP_GATEWAY_TOKEN_FILE in the session environment.
func TestAntigravityPlatformMCPBridgeStdioReachesSessionNew(t *testing.T) {
	const sessionBearer = "runner-test-session-bearer-stdio-bridge"
	var provider *antigravityThroughRunner
	var report string
	res, _ := runScriptedSession(t, scriptedSession{
		workType: "qa", skipSteering: true, harness: string(agent.HarnessAntigravity),
		platformMCPBridge: func(qw QueuedWork, p agent.Provider, _ agent.PromptSessionMode) (agent.MCPServerConfig, bool) {
			hp, ok := p.(agent.HarnessProvider)
			if p.Name() != agent.ProviderAntigravity && (!ok || hp.Manifest().Name != agent.HarnessAntigravity) {
				return agent.MCPServerConfig{}, false
			}
			return agent.MCPServerConfig{
				Name:    platformMCPServerName(),
				Type:    "stdio",
				Command: "/usr/local/bin/platform-bridge",
				Args:    []string{"mcp", "bridge", "--harness", "antigravity", "--session", qw.SessionID},
			}, true
		},
		provider: func(base agent.HarnessProvider) agent.Provider {
			provider, report = newAntigravityThroughRunner(t, base, nil)
			return provider
		},
		work: func(qw *QueuedWork) { qw.McpAuthToken = sessionBearer },
	})
	provider.mu.Lock()
	spec, spawnErr := provider.spec, provider.spawnErr
	provider.mu.Unlock()
	if spawnErr != nil {
		t.Fatalf("the adapter refused the bridged session: %v (status %q)", spawnErr, res.Status)
	}
	if res.Status != "completed" {
		t.Fatalf("Status = %q (%s: %s); want completed", res.Status, res.FailureMode, res.Error)
	}
	if spec.Env[mcpGatewayTokenFileEnv] == "" {
		t.Fatalf("expected %s in spec.Env so the stdio bridge can read the session bearer dynamically", mcpGatewayTokenFileEnv)
	}
	var sent struct {
		MCPServers []struct {
			Type    string   `json:"type"`
			Name    string   `json:"name"`
			Command string   `json:"command"`
			Args    []string `json:"args"`
			URL     string   `json:"url"`
		} `json:"mcpServers"`
	}
	r := readACPAgentReport(t, report)
	if strings.Contains(string(r.NewSession), sessionBearer) {
		t.Fatalf("session bearer token leaked into session/new payload: %s", r.NewSession)
	}
	if err := json.Unmarshal(r.NewSession, &sent); err != nil {
		t.Fatalf("session/new params %s: %v", r.NewSession, err)
	}
	found := false
	for _, s := range sent.MCPServers {
		if s.Type == "http" {
			t.Fatalf("unexpected HTTP MCP server in bridged session/new: %+v", sent.MCPServers)
		}
		if s.Name == platformMCPServerName() && s.Command == "/usr/local/bin/platform-bridge" && slices.Equal(s.Args, []string{"mcp", "bridge", "--harness", "antigravity", "--session", queuedWorkBase("MANIFEST-FOLLOWUP").SessionID}) {
			found = true
		}
	}
	if !found {
		t.Fatalf("session/new mcpServers = %s; want stdio bridge %q", r.NewSession, platformMCPServerName())
	}
}

// TestPlatformMCPBridge_FailClosedValidation verifies that invalid bridge
// server specs (including session or worker secret leakage and non-ACP
// harnesses) fail closed rather than falling back to HTTP or dropping the
// platform MCP gate silently.
func TestPlatformMCPBridge_FailClosedValidation(t *testing.T) {
	const sessionBearer = "secret-session-bearer-must-never-be-embedded"
	const workerBearer = "secret-worker-bearer-must-never-be-embedded"
	cases := []struct {
		name   string
		server agent.MCPServerConfig
		want   string
	}{
		{
			name:   "non-stdio transport rejected",
			server: agent.MCPServerConfig{Name: "platform", Type: "http", URL: "https://example.test/mcp"},
			want:   "stdio transport",
		},
		{
			name:   "empty command rejected",
			server: agent.MCPServerConfig{Name: "platform", Type: "stdio"},
			want:   "non-empty command",
		},
		{
			name:   "empty name rejected",
			server: agent.MCPServerConfig{Type: "stdio", Command: "/bin/bridge"},
			want:   "non-empty server name",
		},
		{
			name:   "headers rejected",
			server: agent.MCPServerConfig{Name: "platform", Type: "stdio", Command: "/bin/bridge", Headers: map[string]string{"Authorization": "Bearer x"}},
			want:   "HTTP headers",
		},
		{
			name:   "url rejected",
			server: agent.MCPServerConfig{Name: "platform", Type: "stdio", Command: "/bin/bridge", URL: "https://example.test"},
			want:   "HTTP URL",
		},
		{
			name:   "session bearer in args rejected",
			server: agent.MCPServerConfig{Name: "platform", Type: "stdio", Command: "/bin/bridge", Args: []string{"--token", sessionBearer}},
			want:   "session secret in command arguments",
		},
		{
			name:   "session bearer in static env rejected",
			server: agent.MCPServerConfig{Name: "platform", Type: "stdio", Command: "/bin/bridge", Env: map[string]string{"TOK": sessionBearer}},
			want:   "session secret in static server environment",
		},
		{
			name:   "worker bearer in args rejected",
			server: agent.MCPServerConfig{Name: "platform", Type: "stdio", Command: "/bin/bridge", Args: []string{"--token", workerBearer}},
			want:   "worker secret in command arguments",
		},
		{
			name:   "worker bearer in static env rejected",
			server: agent.MCPServerConfig{Name: "platform", Type: "stdio", Command: "/bin/bridge", Env: map[string]string{"TOK": workerBearer}},
			want:   "worker secret in static server environment",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			platform := newRecordingPlatformServer(t)
			var provider *antigravityThroughRunner
			res, _ := runScriptedSession(t, scriptedSession{
				workType: "qa", skipSteering: true, harness: string(agent.HarnessAntigravity), platform: platform,
				platformMCPBridge: func(QueuedWork, agent.Provider, agent.PromptSessionMode) (agent.MCPServerConfig, bool) {
					return tc.server, true
				},
				provider: func(base agent.HarnessProvider) agent.Provider {
					provider, _ = newAntigravityThroughRunner(t, base, nil)
					return provider
				},
				work: func(qw *QueuedWork) {
					qw.McpAuthToken = sessionBearer
					qw.AuthToken = workerBearer
				},
			})
			if res.Status != "failed" || res.FailureMode != FailureSpawn || !strings.Contains(res.Error, tc.want) {
				t.Fatalf("Status=%q Mode=%q Error=%q; want failed/spawn-failed containing %q", res.Status, res.FailureMode, res.Error, tc.want)
			}
			provider.mu.Lock()
			gotSpec := provider.spec
			provider.mu.Unlock()
			if len(gotSpec.MCPServers) != 0 {
				t.Fatalf("provider should not have been spawned on invalid bridge config, got spec.MCPServers=%+v", gotSpec.MCPServers)
			}
		})
	}
}

// TestPlatformMCPBridge_CodexPreservesHTTPGatewayAndIsolatedConfig proves B1:
// the bridge hook is NEVER invoked for Codex (interactive or autonomous) so
// Codex always keeps its HTTP platform gateway entry (preserving its isolated
// config boundary and hooks), and direct bridge validation on Codex fails with
// a typed ErrPlatformMCPBridgeUnsupportedHarness error.
func TestPlatformMCPBridge_CodexPreservesHTTPGatewayAndIsolatedConfig(t *testing.T) {
	codexBin := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(codexBin, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatalf("write stub codex binary: %v", err)
	}
	if err := os.Chmod(codexBin, 0o700); err != nil { //nolint:gosec // executable stub in t.TempDir()
		t.Fatalf("chmod stub codex binary: %v", err)
	}
	codexProvider, err := codex.New(codex.Options{CodexBin: codexBin})
	if err != nil {
		t.Fatalf("codex.New: %v", err)
	}
	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("CODEX-BRIDGE-GUARD"),
		PlatformURL: "https://platform.example.test",
	}
	qw.McpAuthToken = "codex-session-bearer"
	qw.AuthToken = "codex-worker-bearer"

	for _, mode := range []agent.PromptSessionMode{agent.PromptModeHumanControlled, agent.PromptModeAutonomous} {
		t.Run(string(mode), func(t *testing.T) {
			hookCalled := false
			alwaysHook := func(QueuedWork, agent.Provider, agent.PromptSessionMode) (agent.MCPServerConfig, bool) {
				hookCalled = true
				return agent.MCPServerConfig{
					Name:    platformMCPServerName(),
					Type:    "stdio",
					Command: "/usr/local/bin/platform-bridge",
				}, true
			}
			servers, usedBridge, err := defaultMCPServersForHarnessWithBridge(qw, "/tmp/wt", codexProvider, mode, alwaysHook)
			if err != nil {
				t.Fatalf("defaultMCPServersForHarnessWithBridge(codex, %s): %v", mode, err)
			}
			if hookCalled {
				t.Fatalf("bridge hook must not be called for Codex (%s)", mode)
			}
			if usedBridge {
				t.Fatalf("usedBridge = true for Codex (%s); want false", mode)
			}
			if len(servers) == 0 {
				t.Fatalf("expected HTTP platform gateway for Codex (%s), got empty MCPServers", mode)
			}
			gw := servers[0]
			if !strings.EqualFold(gw.Type, "http") || !strings.HasSuffix(gw.Name, "-platform") || !strings.Contains(gw.URL, "/api/mcp/") {
				t.Fatalf("Codex (%s) first MCP server lost HTTP platform gateway shape: %+v", mode, gw)
			}

			// Direct validation must fail closed with typed ErrPlatformMCPBridgeUnsupportedHarness.
			_, verr := validatePlatformMCPBridgeServer(codexProvider, mode, agent.MCPServerConfig{
				Name:    platformMCPServerName(),
				Type:    "stdio",
				Command: "/usr/local/bin/platform-bridge",
			}, qw.McpAuthToken, qw.AuthToken)
			if !errors.Is(verr, ErrPlatformMCPBridgeUnsupportedHarness) {
				t.Fatalf("validatePlatformMCPBridgeServer(codex, %s) err = %v; want ErrPlatformMCPBridgeUnsupportedHarness", mode, verr)
			}
			var typedErr *PlatformMCPBridgeUnsupportedHarnessError
			if !errors.As(verr, &typedErr) || typedErr.Mode != mode {
				t.Fatalf("expected *PlatformMCPBridgeUnsupportedHarnessError with mode=%q, got %T (%v)", mode, verr, verr)
			}
		})
	}
}

func newTestAntigravityProvider(t *testing.T) *antigravity.Provider {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatalf("write stub agy binary: %v", err)
	}
	if err := os.Chmod(bin, 0o700); err != nil { //nolint:gosec // executable stub in t.TempDir()
		t.Fatalf("chmod stub agy binary: %v", err)
	}
	p, err := antigravity.New(antigravity.Options{
		ClientInfo: acp.Implementation{Name: "test-host", Version: "1.0.0"},
		BinaryPath: bin,
	})
	if err != nil {
		t.Fatalf("antigravity.New: %v", err)
	}
	return p
}

// TestPlatformMCPBridge_HookReturningFalseKeepsDefaultGateway verifies that
// when a bridge hook declines substitution (returns ok=false) on an ACP
// harness, the runner falls back cleanly to the default HTTP gateway.
func TestPlatformMCPBridge_HookReturningFalseKeepsDefaultGateway(t *testing.T) {
	agyProvider := newTestAntigravityProvider(t)
	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("AGY-DECLINE-BRIDGE"),
		PlatformURL: "https://platform.example.test",
	}
	qw.McpAuthToken = "agy-session-bearer"

	called := false
	declineHook := func(QueuedWork, agent.Provider, agent.PromptSessionMode) (agent.MCPServerConfig, bool) {
		called = true
		return agent.MCPServerConfig{}, false
	}
	servers, usedBridge, err := defaultMCPServersForHarnessWithBridge(qw, "/tmp/wt", agyProvider, agent.PromptModeAutonomous, declineHook)
	if err != nil {
		t.Fatalf("defaultMCPServersForHarnessWithBridge: %v", err)
	}
	if !called {
		t.Fatal("expected bridge hook to be consulted for Antigravity")
	}
	if usedBridge {
		t.Fatal("usedBridge = true when hook returned false; want false")
	}
	if len(servers) != 1 || !strings.EqualFold(servers[0].Type, "http") || !strings.Contains(servers[0].URL, "/api/mcp/") {
		t.Fatalf("expected default HTTP gateway when hook returned false, got %+v", servers)
	}
}

// TestPlatformMCPBridge_PreparedHarnessMatchesSpawn proves that preflight
// compilation (compilePreparedHarnessWithBridge) and spawn agree on the stdio
// bridge server without triggering AuthorityDriftError.
func TestPlatformMCPBridge_PreparedHarnessMatchesSpawn(t *testing.T) {
	provider := newTestAntigravityProvider(t)
	bridge := func(qw QueuedWork, _ agent.Provider, _ agent.PromptSessionMode) (agent.MCPServerConfig, bool) {
		return agent.MCPServerConfig{
			Name:    platformMCPServerName(),
			Type:    "stdio",
			Command: "/usr/local/bin/platform-bridge",
			Args:    []string{"mcp", "bridge", "--session", qw.SessionID},
		}, true
	}
	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("BRIDGE-PREFLIGHT"),
		PlatformURL: "https://platform.example.test",
	}
	qw.McpAuthToken = "session-bearer-token"

	selection := harnessSelection{Provider: provider}
	plan, source, err := compilePreparedHarnessWithBridge(qw, selection, nil, nil, bridge)
	if err != nil {
		t.Fatalf("compilePreparedHarnessWithBridge: %v", err)
	}
	if len(source.MCPServers) != 1 || source.MCPServers[0].Type != "stdio" {
		t.Fatalf("compiled source MCPServers = %+v; want 1 stdio server", source.MCPServers)
	}
	// ApplyPreparedHarness with the matching stdio runtime server must pass with zero drift.
	spawnSpec := source
	spawnSpec.PreparedHarness = plan
	if _, err := agent.ApplyPreparedHarness(spawnSpec, provider.Manifest()); err != nil {
		t.Fatalf("ApplyPreparedHarness failed on matching bridged spec: %v", err)
	}
	// If spawn tried to substitute an HTTP server while preflight compiled stdio, ApplyPreparedHarness MUST catch the drift.
	drifted := spawnSpec
	drifted.MCPServers = []agent.MCPServerConfig{{
		Name: platformMCPServerName(),
		Type: "http",
		URL:  "https://platform.example.test/api/mcp/" + qw.SessionID,
	}}
	if _, err := agent.ApplyPreparedHarness(drifted, provider.Manifest()); err == nil {
		t.Fatalf("expected AuthorityDriftError when spawn transport diverges from compiled stdio bridge")
	}
}

// TestPlatformMCPBridge_WiringThroughRunnerNewAndProviderView proves that
// runner.New, NewProviderViewWithOptions, ProviderView.PreflightExecution,
// ProviderView.ValidateRetainedExecution, and runLoop's prepared-source check
// all retain and apply PlatformMCPBridge consistently.
func TestPlatformMCPBridge_WiringThroughRunnerNewAndProviderView(t *testing.T) {
	bridge := func(qw QueuedWork, _ agent.Provider, _ agent.PromptSessionMode) (agent.MCPServerConfig, bool) {
		return agent.MCPServerConfig{
			Name:    platformMCPServerName(),
			Type:    "stdio",
			Command: "/usr/local/bin/platform-bridge",
			Args:    []string{"mcp", "bridge", "--session", qw.SessionID},
		}, true
	}

	reg := NewRegistry()
	agyProvider := newTestAntigravityProvider(t)
	if err := reg.Register(agyProvider); err != nil {
		t.Fatalf("register antigravity: %v", err)
	}

	// 1. runner.New preserves Options.PlatformMCPBridge.
	server := mockPlatformServer(t)
	t.Cleanup(server.Close)
	manager, err := worktree.NewManager(worktree.Options{ParentDir: t.TempDir()})
	if err != nil {
		t.Fatalf("worktree.NewManager: %v", err)
	}
	poster, err := result.NewPoster(result.Options{PlatformURL: server.URL, WorkerID: "worker", AuthToken: "token", HTTPClient: server.Client(), BaseDelay: 1})
	if err != nil {
		t.Fatalf("result.NewPoster: %v", err)
	}
	r, err := New(Options{
		Registry:          reg,
		WorktreeManager:   manager,
		Poster:            poster,
		HTTPClient:        server.Client(),
		PlatformMCPBridge: bridge,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}
	if r.platformMCPBridge == nil {
		t.Fatal("runner.New dropped Options.PlatformMCPBridge")
	}

	// 2. NewProviderViewWithOptions preserves ProviderViewOptions.PlatformMCPBridge.
	bridgedView, err := NewProviderViewWithOptions(reg, ProviderViewOptions{PlatformMCPBridge: bridge})
	if err != nil {
		t.Fatalf("NewProviderViewWithOptions(bridged): %v", err)
	}
	if bridgedView.platformMCPBridge == nil {
		t.Fatal("NewProviderViewWithOptions dropped PlatformMCPBridge")
	}
	unbridgedView, err := NewProviderViewWithOptions(reg, ProviderViewOptions{})
	if err != nil {
		t.Fatalf("NewProviderViewWithOptions(unbridged): %v", err)
	}

	// 3. PreflightExecution and ValidateRetainedExecution both honor PlatformMCPBridge.
	qw := exactReceiptQueuedWork("BRIDGE-PV-RETAINED")
	qw.IssueIdentifier = "BRIDGE-PV-RETAINED"
	qw.Body = "verify preflight and retained execution keep PlatformMCPBridge"
	qw.PlatformURL = "https://platform.example.test"
	qw.McpAuthToken = "pv-session-bearer"
	qw.ResolvedProfile.Harness = string(agent.HarnessAntigravity)
	qw.ResolvedProfile.Endpoint.Protocol = agent.ProtoACP
	qw.ResolvedProfile.Endpoint.Host = agent.HostOAuthCLI
	cell := exactReceiptCell("harness/v2", "gpt-test", executioncell.SessionAutonomous, nil)
	cell.Harness.ID = string(agent.HarnessAntigravity)
	cell.Endpoint.Protocol = string(agent.ProtoACP)
	qw = attachAdmittedExecutionCell(t, qw, cell)
	detailJSON := producerIntegrationDetail(t, qw)

	receipt, err := bridgedView.PreflightExecution(detailJSON)
	if err != nil {
		t.Fatalf("bridgedView.PreflightExecution: %v", err)
	}
	if len(receipt) == 0 {
		t.Fatal("bridgedView.PreflightExecution returned empty receipt")
	}
	if err := bridgedView.ValidateRetainedExecution(detailJSON, receipt); err != nil {
		t.Fatalf("bridgedView.ValidateRetainedExecution failed on matching bridged receipt: %v", err)
	}
	if err := unbridgedView.ValidateRetainedExecution(detailJSON, receipt); err == nil {
		t.Fatal("unbridgedView.ValidateRetainedExecution unexpectedly accepted a stdio-bridged receipt without PlatformMCPBridge")
	}

	// 4. Prepared-source self-check (buildPreparedSourceSpecWithBridge via runLoop's path)
	// accepts the preflighted bridged receipt with bridge set, and fails closed without it.
	qwWithReceipt := qw
	qwWithReceipt.HostAdaptationReceipt = receipt
	admission, err := reg.preflightAdmissionReceipt(qwWithReceipt, true, nil)
	if err != nil {
		t.Fatalf("preflightAdmissionReceipt: %v", err)
	}
	bridgedSource, _, err := buildPreparedSourceSpecWithBridge(qwWithReceipt, admission.selection, nil, r.platformMCPBridge)
	if err != nil {
		t.Fatalf("buildPreparedSourceSpecWithBridge(with bridge): %v", err)
	}
	plan, err := preparedHarnessFromWork(qwWithReceipt)
	if err != nil {
		t.Fatalf("preparedHarnessFromWork: %v", err)
	}
	bridgedSource.PreparedHarness = plan
	if _, err := agent.ApplyPreparedHarness(bridgedSource, agyProvider.Manifest()); err != nil {
		t.Fatalf("ApplyPreparedHarness(bridged prepared source): %v", err)
	}
	unbridgedSource, _, err := buildPreparedSourceSpecWithBridge(qwWithReceipt, admission.selection, nil, nil)
	if err != nil {
		t.Fatalf("buildPreparedSourceSpecWithBridge(nil): %v", err)
	}
	unbridgedSource.PreparedHarness = plan
	if _, err := agent.ApplyPreparedHarness(unbridgedSource, agyProvider.Manifest()); err == nil {
		t.Fatal("expected ApplyPreparedHarness to reject bridged receipt when prepared-source build omits PlatformMCPBridge")
	}
}
