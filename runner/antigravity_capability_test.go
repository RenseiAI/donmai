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
