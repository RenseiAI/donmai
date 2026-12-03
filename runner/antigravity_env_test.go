package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
	"github.com/RenseiAI/donmai/provider/harness/antigravity"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/runtime/env"
)

// The test binary doubles as a stand-in for the user's agy program: run
// under the name agy with testRoleEnv=acp-agent it speaks just enough of the
// Agent Client Protocol for one turn. It never reads a configuration folder
// and makes no network call. acpAgentReportEnv names the file it records
// what it saw in.
const acpAgentReportEnv = "DONMAI_RUNNER_TEST_ACP_REPORT"

// acpAgentResumeEnv, when set, makes the stand-in advertise session/resume,
// answer it, and write its report to the report path plus its process id,
// so a woken session's program keeps a report of its own.
const acpAgentResumeEnv = "DONMAI_RUNNER_TEST_ACP_RESUME"

// acpAgentNoAppendAfterEnv, when set, names a marker file: a start that
// finds it does not advertise system prompt append, and every start
// creates it. A test that creates it first gets a program that never
// advertises it; otherwise the first program does and later ones do not.
const acpAgentNoAppendAfterEnv = "DONMAI_RUNNER_TEST_ACP_NO_APPEND_AFTER"

// acpAgentHTTPMCPEnv, when set, makes the stand-in advertise HTTP MCP
// servers.
const acpAgentHTTPMCPEnv = "DONMAI_RUNNER_TEST_ACP_HTTP_MCP"

// acpAgentStartsEnv, when set, names a file the stand-in appends its
// process id to at every start.
const acpAgentStartsEnv = "DONMAI_RUNNER_TEST_ACP_STARTS"

// acpAgentReport is what the stand-in program saw.
type acpAgentReport struct {
	Methods []string `json:"methods"`
	Home    string   `json:"home"`
	HasHome bool     `json:"hasHome"`
	// EnvKeys are the names (never the values) in the program's environment.
	EnvKeys []string `json:"envKeys"`
	// NewSession is the last session/new params as received.
	NewSession json.RawMessage `json:"newSession,omitempty"`
}

// acpAgentChild answers initialize, session/new and session/prompt; the
// prompt's turn is one message and a normal end.
func acpAgentChild() {
	report := acpAgentReport{}
	report.Home, report.HasHome = os.LookupEnv("HOME")
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		report.EnvKeys = append(report.EnvKeys, key)
	}
	resumable := os.Getenv(acpAgentResumeEnv) != ""
	advertiseAppend := true
	if marker := os.Getenv(acpAgentNoAppendAfterEnv); marker != "" {
		if _, err := os.Stat(marker); err == nil { //nolint:gosec // G703: the test names the marker path.
			advertiseAppend = false
		}
		_ = os.WriteFile(marker, nil, 0o600) //nolint:gosec // G703: the test names the marker path.
	}
	if starts := os.Getenv(acpAgentStartsEnv); starts != "" {
		if f, err := os.OpenFile(starts, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil { //nolint:gosec // G304: the test names the file.
			_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
			_ = f.Close()
		}
	}
	save := func() {
		if path := os.Getenv(acpAgentReportEnv); path != "" {
			if resumable {
				path += "." + strconv.Itoa(os.Getpid())
			}
			b, _ := json.Marshal(report)
			_ = os.WriteFile(path, b, 0o600) //nolint:gosec // G703: the test names the report path.
		}
	}
	save()
	out := json.NewEncoder(os.Stdout)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64<<10), 4<<20)
	for in.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				SessionID string `json:"sessionId"`
			} `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &msg) != nil || msg.ID == nil || msg.Method == "" {
			continue
		}
		report.Methods = append(report.Methods, msg.Method)
		if msg.Method == "session/new" {
			var raw struct {
				Params json.RawMessage `json:"params"`
			}
			_ = json.Unmarshal(in.Bytes(), &raw)
			report.NewSession = raw.Params
		}
		save()
		reply := func(result any) {
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
		}
		switch msg.Method {
		case "initialize":
			sessionCaps := map[string]any{}
			if advertiseAppend {
				sessionCaps["systemPrompt"] = map[string]any{}
			}
			if resumable {
				sessionCaps["resume"] = map[string]any{}
			}
			agentCaps := map[string]any{
				"loadSession": false, "promptCapabilities": map[string]any{},
				"sessionCapabilities": sessionCaps,
			}
			if os.Getenv(acpAgentHTTPMCPEnv) != "" {
				agentCaps["mcpCapabilities"] = map[string]any{"http": true}
			}
			reply(map[string]any{
				"protocolVersion": acp.ProtocolVersion,
				// Every session the runner composes appends instructions, which
				// reach the program only when it advertises system prompt append.
				"agentCapabilities": agentCaps,
				"authMethods":       []any{},
				"agentInfo":         map[string]any{"name": "runner-test-agent", "version": "0.0.1"},
			})
		case "session/new":
			reply(map[string]any{"sessionId": "runner-test-session"})
		case "session/resume":
			if !resumable {
				_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
				continue
			}
			reply(map[string]any{})
		case "session/prompt":
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
				"sessionId": msg.Params.SessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk", "messageId": "m1",
					"content": map[string]any{"type": "text", "text": "WORK_RESULT: passed\nREVIEW_VERDICT: APPROVE"},
				},
			}})
			reply(map[string]any{"stopReason": "end_turn"})
		default:
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
		}
	}
	os.Exit(0)
}

// antigravityThroughRunner registers the real Antigravity adapter under the
// stub provider's name, so the scripted session resolves it, and records the
// Spec the runner handed it and the adapter's answer.
type antigravityThroughRunner struct {
	agent.HarnessProvider
	adapter *antigravity.Provider
	// adjust, when set, changes the composed Spec before the adapter sees
	// it: a session the runner would carry with a stricter level or a
	// provider policy block.
	adjust func(*agent.Spec)

	mu       sync.Mutex
	spec     agent.Spec
	spawnErr error
	spawned  bool
	// resumeSpec and resumeErr are the Spec a wake handed Resume and the
	// adapter's answer; resumed reports that Resume was called.
	resumeSpec agent.Spec
	resumeErr  error
	resumed    bool
}

func (p *antigravityThroughRunner) Manifest() agent.HarnessManifest  { return p.adapter.Manifest() }
func (p *antigravityThroughRunner) Capabilities() agent.Capabilities { return p.adapter.Capabilities() }

func (p *antigravityThroughRunner) Spawn(ctx context.Context, spec agent.Spec) (agent.Handle, error) {
	if p.adjust != nil {
		p.adjust(&spec)
	}
	h, err := p.adapter.Spawn(ctx, spec)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.spec, p.spawnErr, p.spawned = spec, err, true
	return h, err
}

func (p *antigravityThroughRunner) Resume(ctx context.Context, id string, spec agent.Spec) (agent.Handle, error) {
	if p.adjust != nil {
		p.adjust(&spec)
	}
	h, err := p.adapter.Resume(ctx, id, spec)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resumeSpec, p.resumeErr, p.resumed = spec, err, true
	return h, err
}

// newAntigravityThroughRunner installs the stand-in program as agy outside
// any session directory and builds the real adapter over it. The program
// inherits this test process's environment, which is how the stand-in learns
// its role: nothing reaches it through the session's own variables.
func newAntigravityThroughRunner(t *testing.T, base agent.HarnessProvider, adjust func(*agent.Spec)) (*antigravityThroughRunner, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(t.TempDir(), "agy")
	if err := os.Symlink(exe, program); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(t.TempDir(), "acp-report.json")
	t.Setenv(testRoleEnv, "acp-agent")
	t.Setenv(acpAgentReportEnv, report)
	adapter, err := antigravity.New(antigravity.Options{
		ClientInfo: acp.Implementation{Name: "donmai", Version: "0.0.0-test"},
		BinaryPath: program,
	})
	if err != nil {
		t.Fatalf("antigravity.New: %v", err)
	}
	return &antigravityThroughRunner{HarnessProvider: base, adapter: adapter, adjust: adjust}, report
}

func readACPAgentReport(t *testing.T, path string) acpAgentReport {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own report path.
	if err != nil {
		t.Fatalf("the program never started: %v", err)
	}
	var r acpAgentReport
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	return r
}

// sessionLocationKeys are the variables of the runner's own environment that
// place a home or configuration directory; none may reach the Antigravity
// adapter through Spec.Env.
func sessionLocationKeys(specEnv map[string]string) []string {
	var found []string
	for key := range specEnv {
		upper := strings.ToUpper(key)
		if upper == "HOME" || upper == "USERPROFILE" || upper == "APPDATA" || upper == "LOCALAPPDATA" || strings.HasPrefix(upper, "XDG_") {
			found = append(found, key)
		}
	}
	return found
}

// TestAntigravitySessionSpawnsThroughRunnerEnvironment drives a Headless
// session that names the harness explicitly through Run with the real
// Antigravity adapter and the stand-in program; naming it is the only way
// a session reaches this harness. The runner's own environment
// composition must leave every home
// and configuration location out of Spec.Env (the adapter refuses a session
// that sets one), and the program must start with the home of the process it
// inherits. The session carries the runner's default Headless tool denials
// unchanged: the adapter answers them on the program's permission requests,
// so they do not keep the session from launching.
func TestAntigravitySessionSpawnsThroughRunnerEnvironment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	var provider *antigravityThroughRunner
	var report string
	res, _ := runScriptedSession(t, scriptedSession{
		workType: "qa", skipSteering: true, harness: string(agent.HarnessAntigravity),
		provider: func(base agent.HarnessProvider) agent.Provider {
			provider, report = newAntigravityThroughRunner(t, base, nil)
			return provider
		},
	})
	provider.mu.Lock()
	spec, spawnErr, spawned := provider.spec, provider.spawnErr, provider.spawned
	provider.mu.Unlock()
	if !spawned {
		t.Fatalf("the runner never reached the adapter: status %q (%s: %s)", res.Status, res.FailureMode, res.Error)
	}
	if len(spec.DisallowedTools) == 0 {
		t.Errorf("Spec.DisallowedTools is empty; want the runner's default Headless tool denials")
	}
	if keys := sessionLocationKeys(spec.Env); len(keys) != 0 {
		t.Errorf("Spec.Env sets %v; the runner must leave home and configuration locations to the inherited environment", keys)
	}
	if spawnErr != nil {
		t.Fatalf("the adapter refused the session the runner composed: %v", spawnErr)
	}
	if spec.Env["DONMAI_SESSION_ID"] == "" {
		t.Errorf("Spec.Env = %v; want the runner's session variables", spec.Env)
	}
	r := readACPAgentReport(t, report)
	if !r.HasHome || r.Home != home {
		t.Errorf("the program's HOME = %q (set %v); want the inherited %q", r.Home, r.HasHome, home)
	}
	if got := strings.Join(r.Methods, ","); got != "initialize,session/new,session/prompt" {
		t.Errorf("protocol methods = %s; want initialize,session/new,session/prompt", got)
	}
	if res.Status != "completed" {
		t.Errorf("Status = %q (%s: %s); want completed", res.Status, res.FailureMode, res.Error)
	}
}

// TestAntigravityProgramInheritsOnlyTheFilteredEnvironment pins the
// inherited layer on this harness's path. The runner composes no host
// environment for it, so the adapter's own composition is the only filter
// between the worker's environment and the program: another provider's keys,
// the control credential and the session read credential never reach the
// program, a Google key never replaces the host sign-in, and an ordinary
// variable of the worker still does.
func TestAntigravityProgramInheritsOnlyTheFilteredEnvironment(t *testing.T) {
	const ordinary = "DONMAI_RUNNER_TEST_ORDINARY"
	withheld := []string{
		"ANTHROPIC_API_KEY", "OPENAI_API_KEY", // two other providers
		"DONMAI_CONTROL_TOKEN",  // the control credential
		env.SessionReadTokenEnv, // the session read credential
		"GEMINI_API_KEY",        // a Google key, withheld for every harness
		// A Google credential the shared filter passes and only the host
		// sign-in strip removes.
		"GOOGLE_APPLICATION_CREDENTIALS",
	}
	for _, key := range withheld {
		t.Setenv(key, "runner-test-withheld")
	}
	t.Setenv(ordinary, "inherited")
	var provider *antigravityThroughRunner
	var report string
	res, _ := runScriptedSession(t, scriptedSession{
		workType: "qa", skipSteering: true,
		provider: func(base agent.HarnessProvider) agent.Provider {
			provider, report = newAntigravityThroughRunner(t, base, nil)
			return provider
		},
	})
	provider.mu.Lock()
	spawnErr := provider.spawnErr
	provider.mu.Unlock()
	if spawnErr != nil {
		t.Fatalf("the adapter refused the session: %v (status %q)", spawnErr, res.Status)
	}
	seen := map[string]bool{}
	for _, key := range readACPAgentReport(t, report).EnvKeys {
		seen[key] = true
	}
	for _, key := range withheld {
		if seen[key] {
			t.Errorf("the program's environment carries %s; the inherited layer must withhold it", key)
		}
	}
	if !seen[ordinary] {
		t.Errorf("the program's environment lacks %s; an ordinary variable of the worker must be inherited", ordinary)
	}
}

// TestAntigravitySessionRefusalsThroughRunner pins the sessions the adapter
// still refuses before the program starts, each with its typed error: a tool
// approval level stricter than bypass, which permission answers cannot
// enforce, and a provider policy block that does not allow the session's MCP
// servers.
func TestAntigravitySessionRefusalsThroughRunner(t *testing.T) {
	stdio := agent.MCPServerConfig{Name: "code", Command: "/usr/bin/true"}
	for _, tc := range []struct {
		name   string
		adjust func(*agent.Spec)
		check  func(error) bool
	}{
		{
			name: "stricter tool approval",
			adjust: func(spec *agent.Spec) {
				spec.ExecutionSecurity = &agent.ExecutionSecurity{Version: 1, Levels: agent.IndexZeroExecutionSecurityLevels()}
				spec.ExecutionSecurity.Levels.ToolApproval = agent.ToolApprovalDenyList
			},
			check: func(err error) bool {
				var typed *agent.ExecutionSecurityError
				return errors.As(err, &typed) && typed.Code == agent.ExecutionSecurityUnrenderable &&
					typed.Dimension == agent.ExecutionSecurityToolApproval
			},
		},
		{
			name: "provider policy block",
			adjust: func(spec *agent.Spec) {
				spec.MCPServers = append(spec.MCPServers, stdio)
				spec.ProviderPolicy = &agent.ProviderPolicy{
					ContractVersion: agent.ProviderPolicyVersion, Digest: "sha256:runner-test", Provider: "google",
					Harness: string(agent.HarnessAntigravity), LoginType: "subscription",
					Switches: map[agent.PolicySwitch]agent.PolicyValue{agent.SwitchHookContext: agent.PolicyOff, agent.SwitchHeadlessSessions: agent.PolicyOn},
				}
			},
			check: func(err error) bool {
				var refusal *agent.PolicyRefusal
				return errors.As(err, &refusal) && refusal.Switch == agent.SwitchHookContext
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var provider *antigravityThroughRunner
			var report string
			res, _ := runScriptedSession(t, scriptedSession{
				workType: "qa", skipSteering: true,
				provider: func(base agent.HarnessProvider) agent.Provider {
					provider, report = newAntigravityThroughRunner(t, base, tc.adjust)
					return provider
				},
			})
			provider.mu.Lock()
			spawnErr, spawned := provider.spawnErr, provider.spawned
			provider.mu.Unlock()
			if !spawned {
				t.Fatalf("the runner never reached the adapter: status %q (%s: %s)", res.Status, res.FailureMode, res.Error)
			}
			if !tc.check(spawnErr) {
				t.Fatalf("adapter answer = %v; want the typed refusal", spawnErr)
			}
			if _, err := os.Stat(report); err == nil {
				t.Errorf("the program started; a refused session must not start it")
			}
			if res.Status == "completed" {
				t.Errorf("Status = completed; want the refusal to fail the session")
			}
		})
	}
}

// TestSessionSpecEnvUnchangedForOtherHarnesses pins that a harness which does
// not declare InheritsProcessEnv receives exactly the historical Spec.Env:
// the host environment composed with the session layer.
func TestSessionSpecEnvUnchangedForOtherHarnesses(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	session := map[string]string{"DONMAI_SESSION_ID": "s1", "PATH": "/guard:/usr/bin"}
	base, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	composer := env.NewComposer()
	got := sessionSpecEnv(composer, base, session)
	want := envToMap(composer.Compose(hostEnv(), agent.Spec{Env: session}))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Spec.Env for a harness without InheritsProcessEnv differs from the historical composition")
	}
	if got["HOME"] != os.Getenv("HOME") {
		t.Fatalf("Spec.Env HOME = %q; want the host's %q", got["HOME"], os.Getenv("HOME"))
	}
}
