package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

func TestInteractiveArgs(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	// Every launch carries the startup-trust seed (trust.go) and the approval
	// seed (approvals_seed.go) ahead of the prompt; these cases pin what the
	// PROMPT adds on top of them.
	seed := launchSeedPrefixFor(t, workspace)
	tests := []struct {
		name   string
		prompt string
		want   []string
	}{
		{name: "empty prompt starts bare TUI", prompt: "", want: seed},
		{name: "non-empty prompt seeds the TUI", prompt: "fix the failing tests", want: append(slices.Clone(seed), "--", "fix the failing tests")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := interactiveArgs(agent.Spec{Cwd: workspace, Prompt: tt.prompt})
			if len(got) != len(tt.want) {
				t.Fatalf("interactiveArgs(%q) = %v, want %v", tt.prompt, got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("interactiveArgs(%q)[%d] = %q, want %q", tt.prompt, i, got[i], tt.want[i])
				}
			}
		})
	}
}

// TestInteractiveArgs_SessionNameResumeGating pins the fix for a production
// defect (first real use of #480's named-codex path, donmai v0.72.8): every
// platform-launched interactive codex session carries a non-empty
// SessionName (a custom name, or — since #1621 — the platform's canonical
// id-shaped name), and #480 unconditionally read that presence alone as an
// attach signal, running `codex resume <name>` for a thread that had never
// taken a turn. Codex's resume lookup is keyed to a persisted rollout file,
// not live app-server state, so this failed every fresh named interactive
// spawn with the CLI's own "No saved session found with ID <name>. Run
// codex resume without an ID..." error. resume must only be invoked when
// Spec.Interactive.ResumeExisting explicitly signals attach-to-existing —
// mere name presence, custom or canonical-id-shaped, never does.
func TestInteractiveArgs_SessionNameResumeGating(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	seed := launchSeedPrefixFor(t, workspace)

	tests := []struct {
		name        string
		sessionName string
		interactive *agent.InteractiveSpec
		want        []string
	}{
		{
			name: "empty name unchanged",
			want: append(slices.Clone(seed), "--", "coordinate"),
		},
		{
			name:        "fresh custom name never invokes resume",
			sessionName: "chief-of-staff",
			interactive: &agent.InteractiveSpec{},
			want:        append(slices.Clone(seed), "--", "coordinate"),
		},
		{
			name:        "fresh platform-canonical id-shaped name never invokes resume",
			sessionName: "3105355a",
			interactive: &agent.InteractiveSpec{},
			want:        append(slices.Clone(seed), "--", "coordinate"),
		},
		{
			name:        "nil Interactive with a name still defaults to fresh, never resume",
			sessionName: "chief-of-staff",
			interactive: nil,
			want:        append(slices.Clone(seed), "--", "coordinate"),
		},
		{
			name:        "explicit attach-to-existing resumes by name",
			sessionName: "chief-of-staff",
			interactive: &agent.InteractiveSpec{ResumeExisting: true},
			want:        append(append([]string{"resume"}, seed...), "--", "chief-of-staff", "coordinate"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := interactiveArgs(agent.Spec{
				Cwd: workspace, SessionName: tt.sessionName, Prompt: "coordinate",
				Interactive: tt.interactive,
			})
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("interactiveArgs = %q; want %q", got, tt.want)
			}
		})
	}
}

// TestInteractiveArgs_SeedEndsOptionParsing proves the seed is preceded
// by `--` and stays the last element whatever its first characters: a
// plain seed, a seed starting with `-`, a seed starting with `--model x`,
// and a seed equal to a subcommand word all reach the TUI as the seed
// instead of being parsed as a flag or starting a subcommand.
func TestInteractiveArgs_SeedEndsOptionParsing(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	seeds := []string{
		"fix the failing tests",
		"-fix the failing tests",
		"--model x fix the failing tests",
		"resume",
		"exec",
		"config",
	}
	for _, seed := range seeds {
		t.Run(seed, func(t *testing.T) {
			t.Parallel()
			got := interactiveArgs(agent.Spec{Cwd: workspace, Prompt: seed})
			if len(got) < 2 {
				t.Fatalf("interactiveArgs = %q, want the seed preceded by --", got)
			}
			if last := got[len(got)-1]; last != seed {
				t.Fatalf("last argv element = %q, want the seed %q (full argv: %q)", last, seed, got)
			}
			if penultimate := got[len(got)-2]; penultimate != "--" {
				t.Fatalf("element before the seed = %q, want -- (full argv: %q)", penultimate, got)
			}
		})
	}
}

// TestInteractiveArgs_NoSeedGainsNoEndOfOptions pins that a launch without
// a seed carries no trailing `--`.
func TestInteractiveArgs_NoSeedGainsNoEndOfOptions(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	for _, spec := range []agent.Spec{
		{Cwd: workspace},
		{Cwd: workspace, SessionName: "chief-of-staff"},
		{Cwd: workspace, SessionName: "chief-of-staff", Interactive: &agent.InteractiveSpec{ResumeExisting: true}},
	} {
		got := interactiveArgs(spec)
		if slices.Contains(got, "--") {
			t.Fatalf("seedless interactiveArgs(%+v) = %q, want no --", spec, got)
		}
	}
}

// TestInteractiveArgs_ResumeSeedEndsOptionParsingBeforeTheName pins the
// resume argv shape `resume <flags> -- <name> <seed>`: both positionals
// follow the `--`, and the seed stays last.
func TestInteractiveArgs_ResumeSeedEndsOptionParsingBeforeTheName(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	spec := agent.Spec{
		Cwd: workspace, SessionName: "chief-of-staff", Prompt: "coordinate",
		Interactive: &agent.InteractiveSpec{ResumeExisting: true},
	}
	got := interactiveArgs(spec)
	if len(got) == 0 || got[0] != "resume" {
		t.Fatalf("resume argv = %q, want it to start with resume", got)
	}
	dash := slices.Index(got, "--")
	if dash < 0 {
		t.Fatalf("resume argv = %q, want a -- before the positionals", got)
	}
	if want := append([]string(nil), got[dash:]...); !reflect.DeepEqual(want, []string{"--", "chief-of-staff", "coordinate"}) {
		t.Fatalf("resume positionals = %q, want [-- chief-of-staff coordinate] (full argv: %q)", want, got)
	}
	if last := got[len(got)-1]; last != "coordinate" {
		t.Fatalf("last resume argv element = %q, want the seed (full argv: %q)", last, got)
	}
}

func TestValidateNamedInteractiveTransport_WindowsRefusesOnlyNamedSessions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		goos        string
		sessionName string
		wantErr     bool
	}{
		{name: "windows named", goos: "windows", sessionName: "chief-of-staff", wantErr: true},
		{name: "windows unnamed preserves bare TUI", goos: "windows"},
		{name: "darwin named", goos: "darwin", sessionName: "chief-of-staff"},
		{name: "linux named", goos: "linux", sessionName: "chief-of-staff"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateNamedInteractiveTransport(agent.Spec{SessionName: tt.sessionName}, tt.goos)
			if tt.wantErr {
				if !errors.Is(err, agent.ErrUnsupported) {
					t.Fatalf("error = %v; want agent.ErrUnsupported", err)
				}
				if !strings.Contains(err.Error(), "Windows") || !strings.Contains(err.Error(), "unnamed") {
					t.Fatalf("error is not an actionable Windows refusal: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestSpawnInteractivePrepared_WindowsNameGatePrecedesBinarySideEffects(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "missing-codex")
	_, err := spawnInteractivePreparedForGOOS(context.Background(), Options{CodexBin: missing}, agent.Spec{
		SessionName: "chief-of-staff",
		Interactive: &agent.InteractiveSpec{},
	}, "windows")
	if !errors.Is(err, agent.ErrUnsupported) || !errors.Is(err, agent.ErrSpawnFailed) {
		t.Fatalf("named Windows spawn error = %v; want ErrSpawnFailed + ErrUnsupported", err)
	}
	if strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "not on PATH") {
		t.Fatalf("named Windows spawn reached binary resolution before refusal: %v", err)
	}

	_, unnamedErr := spawnInteractivePreparedForGOOS(context.Background(), Options{CodexBin: missing}, agent.Spec{
		Interactive: &agent.InteractiveSpec{},
	}, "windows")
	if unnamedErr == nil || errors.Is(unnamedErr, agent.ErrUnsupported) {
		t.Fatalf("unnamed Windows spawn did not preserve the prior binary-resolution path: %v", unnamedErr)
	}
}

func TestRemoteInteractiveArgs_AttachesNamedResumeToPreparedServer(t *testing.T) {
	t.Parallel()
	got := remoteInteractiveArgs(
		[]string{"resume", "--config", `model="gpt-5.6-sol"`, "--", "chief-of-staff", "coordinate"},
		"unix:///tmp/codex.sock",
	)
	want := []string{"resume", "--remote", "unix:///tmp/codex.sock", "--config", `model="gpt-5.6-sol"`, "--", "chief-of-staff", "coordinate"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("remoteInteractiveArgs = %q; want %q", got, want)
	}
}

// TestRemoteInteractiveArgs_FreshSessionPrependsRemoteWithoutResume covers
// the fresh-session shape: argv never starts with "resume" (see
// TestInteractiveArgs_SessionNameResumeGating), so --remote is prepended in
// front of the whole launch instead of being spliced after a resume
// subcommand that was never added.
func TestRemoteInteractiveArgs_FreshSessionPrependsRemoteWithoutResume(t *testing.T) {
	t.Parallel()
	got := remoteInteractiveArgs(
		[]string{"--config", `model="gpt-5.6-sol"`, "--", "coordinate"},
		"unix:///tmp/codex.sock",
	)
	want := []string{"--remote", "unix:///tmp/codex.sock", "--config", `model="gpt-5.6-sol"`, "--", "coordinate"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("remoteInteractiveArgs = %q; want %q", got, want)
	}
}

func TestAppServerConfigArgs_ProjectsOnlyConfigAuthority(t *testing.T) {
	t.Parallel()
	got := appServerConfigArgs([]string{
		"resume", "--config", `model="gpt-5.6-sol"`, "--add-dir", "/work/other",
		"--config", `mcp_servers={}`, "--strict-config", "--", "chief-of-staff", "coordinate",
	})
	want := []string{"--config", `model="gpt-5.6-sol"`, "--config", `mcp_servers={}`, "--strict-config"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("appServerConfigArgs = %q; want %q", got, want)
	}
}

// TestBuildInteractiveLaunch_Model is the regression guard for the
// platform-model-selection defect: the interactive TUI launch never read
// Spec.Model at all (unlike the headless app-server lane's
// threadStartParams/turnStartParams, which always set "model" via
// resolveModel), so a work order dispatched with a platform-resolved model
// (QueuedWork.ResolvedProfile.Model → Spec.Model via translateSpec) launched
// the TUI under whatever model codex's own config.toml/CLI default
// resolved to. There is no local mechanism to validate a model id before
// spawn, so this mapping is a pure pass-through: a rejected id surfaces as
// codex's own nonzero exit (ptycli.buildResult → a failed
// agent.ResultEvent), not a silent fallback. Deliberately NOT resolveModel:
// that helper also defaults to DefaultCodexModel / CODEX_MODEL(_TIER) when
// Spec.Model is empty, which would always emit an override and mask the
// "no platform selection" case the required no-flag behavior below pins.
func TestBuildInteractiveLaunch_Model(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()

	t.Run("model selected emits a config override", func(t *testing.T) {
		t.Parallel()
		launch, err := buildInteractiveLaunch(agent.Spec{Cwd: workspace, Model: "gpt-5.6-sol"})
		if err != nil {
			t.Fatalf("buildInteractiveLaunch: %v", err)
		}
		got, ok := decodeModelOverride(t, launch.argv)
		if !ok {
			t.Fatalf("argv omitted a model override: %q", launch.argv)
		}
		if got != "gpt-5.6-sol" {
			t.Errorf("model override = %q, want %q", got, "gpt-5.6-sol")
		}
	})

	t.Run("no model selected emits no override", func(t *testing.T) {
		t.Parallel()
		launch, err := buildInteractiveLaunch(agent.Spec{Cwd: workspace})
		if err != nil {
			t.Fatalf("buildInteractiveLaunch: %v", err)
		}
		// The TUI must be left to its own config.toml/CLI default model, not
		// silently widened — no model override of any shape.
		if _, ok := decodeModelOverride(t, launch.argv); ok {
			t.Errorf("argv carries a model override with no platform-selected model: %q", launch.argv)
		}
	})
}

// TestBuildInteractiveLaunch_ReasoningEffort pins the interactive TUI's
// reasoning effort to the headless lane's: a configured effort (max included)
// rides a process-local model_reasoning_effort override carrying the same
// value turn/start sends as effort, and none emits no override.
func TestBuildInteractiveLaunch_ReasoningEffort(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	cases := []struct {
		effort agent.EffortLevel
		want   string // "" => no override
	}{
		{effort: agent.EffortMax, want: "max"},
		{effort: agent.EffortXHigh, want: "xhigh"},
		{effort: agent.EffortLow, want: "low"},
		{effort: ""},
	}
	for _, tc := range cases {
		launch, err := buildInteractiveLaunch(agent.Spec{Cwd: workspace, Model: "gpt-5.6-sol", Effort: tc.effort})
		if err != nil {
			t.Fatalf("buildInteractiveLaunch(effort=%q): %v", tc.effort, err)
		}
		got, ok := decodeEffortOverride(t, launch.argv)
		if tc.want == "" {
			if ok {
				t.Errorf("argv carries a reasoning-effort override with none configured: %q", launch.argv)
			}
			continue
		}
		if !ok || got != tc.want {
			t.Errorf("effort %q: model_reasoning_effort override = %q (present=%t), want %q: %q", tc.effort, got, ok, tc.want, launch.argv)
		}
		headless := turnStartParams("t", agent.Spec{Effort: tc.effort}, nil)["effort"]
		if headless != tc.want {
			t.Errorf("effort %q: headless turn/start effort = %v, interactive override = %q", tc.effort, headless, got)
		}
	}
}

func decodeEffortOverride(t *testing.T, argv []string) (string, bool) {
	t.Helper()
	for i, arg := range argv {
		if !strings.HasPrefix(arg, "model_reasoning_effort=") {
			continue
		}
		if i == 0 || argv[i-1] != "--config" {
			t.Fatalf("effort override is not introduced by --config: %q", argv)
		}
		var decoded struct {
			Effort string `toml:"model_reasoning_effort"`
		}
		if err := toml.Unmarshal([]byte(arg), &decoded); err != nil {
			t.Fatalf("effort override is not semantic TOML: %v\n%s", err, arg)
		}
		return decoded.Effort, true
	}
	return "", false
}

// decodeModelOverride parses the `model=…` value out of an argv slice as
// real TOML, mirroring decodeTrustOverride (trust_test.go) and
// mcpOverrideFromArgs above so the assertion is about the semantic value,
// not a string match on quoting.
func decodeModelOverride(t *testing.T, argv []string) (string, bool) {
	t.Helper()
	for i, arg := range argv {
		if !strings.HasPrefix(arg, "model=") {
			continue
		}
		if i == 0 || argv[i-1] != "--config" {
			t.Fatalf("model override is not introduced by --config: %q", argv)
		}
		var decoded struct {
			Model string `toml:"model"`
		}
		if err := toml.Unmarshal([]byte(arg), &decoded); err != nil {
			t.Fatalf("model override is not semantic TOML: %v\n%s", err, arg)
		}
		return decoded.Model, true
	}
	return "", false
}

func TestBuildInteractiveLaunch_MixedMCPIsDeterministicSemanticAndSecretFree(t *testing.T) {
	t.Parallel()
	const (
		stdioSecret = "STDIO_SECRET_DO_NOT_PUT_IN_ARGV"
		httpSecret  = "HTTP_SECRET_DO_NOT_PUT_IN_ARGV"
	)
	spec := agent.Spec{
		Prompt:             "fix the failing tests",
		SystemPromptAppend: "use \"repo\" rules",
		Env:                map[string]string{"BASE": "kept"},
		MCPServers: []agent.MCPServerConfig{
			{
				Name: "z http \"snow 雪\"", Type: "http", URL: "https://example.invalid/a?b=\"c\"",
				Headers: map[string]string{"X-\"Auth\"": httpSecret, "X-Second": "second-secret"},
			},
			{
				Name: "a stdio", Type: "stdio", Command: "/tmp/tool \"quoted\"",
				Args: []string{"--line", "one\ntwo", "雪"}, Env: map[string]string{"TOKEN": stdioSecret, "ALPHA": "first"},
			},
		},
	}
	originalEnv := cloneInteractiveEnv(spec.Env)
	originalServers := cloneMCPServersForTest(spec.MCPServers)

	launch, err := buildInteractiveLaunch(spec)
	if err != nil {
		t.Fatalf("buildInteractiveLaunch: %v", err)
	}
	if !reflect.DeepEqual(spec.Env, originalEnv) || !reflect.DeepEqual(spec.MCPServers, originalServers) {
		t.Fatal("buildInteractiveLaunch mutated input maps or slices")
	}
	if got := launch.argv[len(launch.argv)-1]; got != spec.Prompt {
		t.Fatalf("last argv = %q, want prompt %q", got, spec.Prompt)
	}
	strict := slices.Index(launch.argv, "--strict-config")
	if strict < 0 || strict >= len(launch.argv)-1 {
		t.Fatalf("--strict-config missing or after prompt: %q", launch.argv)
	}
	override := mcpOverrideFromArgs(t, launch.argv)
	for _, secret := range []string{stdioSecret, httpSecret, "second-secret"} {
		if strings.Contains(strings.Join(launch.argv, "\x00"), secret) {
			t.Fatalf("secret %q leaked into argv: %q", secret, launch.argv)
		}
	}

	var decoded map[string]any
	if err := toml.Unmarshal([]byte(override), &decoded); err != nil {
		t.Fatalf("override is not semantic TOML: %v\n%s", err, override)
	}
	servers, ok := decoded["mcp_servers"].(map[string]any)
	if !ok || len(servers) != 2 {
		t.Fatalf("decoded mcp_servers = %#v", decoded["mcp_servers"])
	}
	stdio, ok := servers["a stdio"].(map[string]any)
	if !ok || stdio["command"] != "/tmp/tool \"quoted\"" {
		t.Fatalf("decoded stdio = %#v", servers["a stdio"])
	}
	http, ok := servers["z http \"snow 雪\""].(map[string]any)
	if !ok || http["url"] != "https://example.invalid/a?b=\"c\"" {
		t.Fatalf("decoded HTTP = %#v", servers["z http \"snow 雪\""])
	}
	if launch.env["TOKEN"] != stdioSecret || launch.env["ALPHA"] != "first" || launch.env["BASE"] != "kept" {
		t.Fatalf("child env omitted stdio/inherited values: %#v", launch.env)
	}
	for header, secret := range spec.MCPServers[0].Headers {
		name := codexHTTPHeaderEnvName(spec.MCPServers[0].Name, header)
		if launch.env[name] != secret || strings.Contains(override, secret) {
			t.Fatalf("header %q was not hoisted safely: env=%q override=%s", header, launch.env[name], override)
		}
	}

	reordered := spec
	reordered.MCPServers = []agent.MCPServerConfig{spec.MCPServers[1], spec.MCPServers[0]}
	reordered.MCPServers[1].Headers = map[string]string{"X-Second": "second-secret", "X-\"Auth\"": httpSecret}
	again, err := buildInteractiveLaunch(reordered)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(launch.argv, again.argv) || !reflect.DeepEqual(launch.env, again.env) {
		t.Fatalf("launch is not deterministic:\nfirst=%q %#v\nagain=%q %#v", launch.argv, launch.env, again.argv, again.env)
	}
}

func TestBuildInteractiveLaunch_EmptyMCPAddsNoOverride(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	spec := agent.Spec{Cwd: workspace, Prompt: "hello", Env: map[string]string{"A": "1"}}
	launch, err := buildInteractiveLaunch(spec)
	if err != nil {
		t.Fatal(err)
	}
	want := append(launchSeedPrefixFor(t, workspace), "--", "hello")
	if !slices.Equal(launch.argv, want) || slices.Contains(launch.argv, "--strict-config") {
		t.Fatalf("empty MCP launch = %q, want %q", launch.argv, want)
	}
	launch.env["A"] = "changed"
	if spec.Env["A"] != "1" {
		t.Fatal("child env aliases input Env")
	}
}

func TestBuildInteractiveLaunch_EnvConflictsFailClosed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		spec agent.Spec
	}{
		{
			name: "inherited process conflict",
			spec: agent.Spec{Env: map[string]string{"TOKEN": "parent"}, MCPServers: []agent.MCPServerConfig{{Name: "one", Command: "server", Env: map[string]string{"TOKEN": "child"}}}},
		},
		{
			name: "server to server conflict",
			spec: agent.Spec{MCPServers: []agent.MCPServerConfig{
				{Name: "one", Command: "server", Env: map[string]string{"TOKEN": "one"}},
				{Name: "two", Command: "server", Env: map[string]string{"TOKEN": "two"}},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := buildInteractiveLaunch(tt.spec)
			var adaptationErr *agent.ToolAdaptationError
			if !errors.As(err, &adaptationErr) || adaptationErr.Code != agent.ToolDenialApplicationFailed || adaptationErr.Channel != agent.ToolChannelMCPServer {
				t.Fatalf("error = %v, want typed MCP application failure", err)
			}
		})
	}
}

func TestBuildInteractiveLaunch_MalformedMCPFailsClosed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		servers []agent.MCPServerConfig
	}{
		{"empty name", []agent.MCPServerConfig{{Command: "server"}}},
		{"missing stdio command", []agent.MCPServerConfig{{Name: "stdio"}}},
		{"missing HTTP URL", []agent.MCPServerConfig{{Name: "http", Type: "http"}}},
		{"unknown type", []agent.MCPServerConfig{{Name: "future", Type: "future"}}},
		{"duplicate name", []agent.MCPServerConfig{{Name: "same", Command: "one"}, {Name: " same ", Command: "two"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := buildInteractiveLaunch(agent.Spec{MCPServers: tt.servers})
			var adaptationErr *agent.ToolAdaptationError
			if !errors.As(err, &adaptationErr) || adaptationErr.Code != agent.ToolDenialApplicationFailed || adaptationErr.Channel != agent.ToolChannelMCPServer {
				t.Fatalf("error = %v, want typed MCP application failure", err)
			}
		})
	}
}

func TestSpawnInteractive_EnvConflictPersistsDenialBeforeZeroPTYSideEffects(t *testing.T) {
	t.Parallel()
	workdir := t.TempDir()
	marker := filepath.Join(workdir, "spawned")
	bin := writeFakeCodexScript(t, `touch "$PWD/spawned"`)
	var decisions []string
	_, err := SpawnInteractive(context.Background(), Options{CodexBin: bin}, agent.Spec{
		Cwd:         workdir,
		Env:         map[string]string{"TOKEN": "parent"},
		MCPServers:  []agent.MCPServerConfig{{Name: "one", Command: "server", Env: map[string]string{"TOKEN": "child"}}},
		Interactive: &agent.InteractiveSpec{},
		OnToolLifecycleAdapted: func(receipt agent.ToolLifecycleReceipt) error {
			decisions = append(decisions, receipt.Decision)
			return nil
		},
	})
	var adaptationErr *agent.ToolAdaptationError
	if !errors.As(err, &adaptationErr) || adaptationErr.Code != agent.ToolDenialApplicationFailed {
		t.Fatalf("error = %v, want typed application failure", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("Codex PTY side effect occurred: %v", statErr)
	}
	if !slices.Equal(decisions, []string{"ready", "denied"}) {
		t.Fatalf("receipt decisions = %v, want ready then denied", decisions)
	}
}

func TestSpawnInteractive_MalformedMCPDeniedByUnifiedPreparationBeforeZeroPTYSideEffects(t *testing.T) {
	t.Parallel()
	workdir := t.TempDir()
	marker := filepath.Join(workdir, "spawned")
	bin := writeFakeCodexScript(t, `touch "$PWD/spawned"`)
	var receipts []agent.ToolLifecycleReceipt
	_, err := SpawnInteractive(context.Background(), Options{CodexBin: bin}, agent.Spec{
		Cwd:         workdir,
		MCPServers:  []agent.MCPServerConfig{{Name: "duplicate", Command: "one"}, {Name: " duplicate ", Command: "two"}},
		Interactive: &agent.InteractiveSpec{},
		OnToolLifecycleAdapted: func(receipt agent.ToolLifecycleReceipt) error {
			receipts = append(receipts, receipt)
			return nil
		},
	})
	var adaptationErr *agent.ToolAdaptationError
	if !errors.As(err, &adaptationErr) || adaptationErr.Code != agent.ToolDenialMalformedPlan {
		t.Fatalf("error = %v, want typed malformed-plan denial", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("Codex PTY side effect occurred: %v", statErr)
	}
	if len(receipts) != 1 || receipts[0].Decision != "denied" || len(receipts[0].Entries) != 1 || receipts[0].Entries[0].DenialCode != agent.ToolDenialMalformedPlan {
		t.Fatalf("persisted receipts = %+v, want one malformed-plan receipt", receipts)
	}
}

func mcpOverrideFromArgs(t *testing.T, args []string) string {
	t.Helper()
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--config" && strings.HasPrefix(args[i+1], "mcp_servers=") {
			return args[i+1]
		}
	}
	t.Fatalf("argv omitted MCP override: %q", args)
	return ""
}

func cloneMCPServersForTest(in []agent.MCPServerConfig) []agent.MCPServerConfig {
	out := make([]agent.MCPServerConfig, len(in))
	for i, server := range in {
		out[i] = server
		out[i].Args = append([]string(nil), server.Args...)
		out[i].Env = cloneInteractiveEnv(server.Env)
		out[i].Headers = cloneInteractiveEnv(server.Headers)
	}
	return out
}

func TestResolveCodexBinary_MissingReturnsError(t *testing.T) {
	t.Parallel()
	_, err := resolveCodexBinary("this-binary-does-not-exist-codex-interactive-test")
	if err == nil {
		t.Fatal("expected an error")
	}
}

// writeFakeCodexScript materializes a fake-codex shell script under a real
// PTY (the PATH-shim technique used across this repo's harness tests, e.g.
// provider/harness/clijsonl's handle_test.go).
func writeFakeCodexScript(t *testing.T, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("pty spawn tests are unix-only")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-codex")
	if err := testexec.WriteFile(bin, []byte("#!/bin/bash\n"+script), 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if err := os.Chmod(bin, 0o755); err != nil { //nolint:gosec // test fixture needs exec bit
		t.Fatal(err)
	}
	return bin
}

// TestSpawn_SeedEndingOptionParsingReachesPTYChild is the load-bearing
// proof that the production spawn path carries the seed for a leading-dash
// prompt: the fake PTY client role records its own argv, and the test
// asserts the seed follows `--` as the last element. RED proof: drop the
// `--` in buildInteractiveLaunch and the seed-adjacent element is no
// longer `--`.
func TestSpawn_SeedEndingOptionParsingReachesPTYChild(t *testing.T) {
	t.Parallel()
	bin, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}
	const seed = "--model x fix the bug"
	recordDir := t.TempDir()
	h, err := SpawnInteractive(context.Background(), Options{CodexBin: bin}, agent.Spec{
		Cwd:    t.TempDir(),
		Prompt: seed,
		Env: map[string]string{
			codexFakePTYClientEnv:                         "1",
			codexFakePTYClientRecordArgvEnv:               recordDir,
			codexFakePTYClientWantSeedAdjacentDashDashEnv: "1",
			codexFakePTYClientWantSeedEnv:                 seed,
		},
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("SpawnInteractive: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	var terminal *agent.ResultEvent
	deadline := time.After(testlimit.Hang)
drain:
	for {
		select {
		case ev, ok := <-h.Events():
			if !ok {
				break drain
			}
			if result, ok := ev.(agent.ResultEvent); ok {
				terminal = &result
			}
		case <-deadline:
			t.Fatal("timed out waiting for fake codex exit")
		}
	}
	// The fake child exits non-zero when its inline seed assertion fails
	// (seed not last, or not preceded by `--`), so a regression that drops
	// the `--` fails here even before the recorded-argv read below.
	if terminal == nil {
		t.Fatal("events channel closed without a terminal ResultEvent")
	}
	if !terminal.Success {
		t.Fatalf("fake codex child failed its inline seed assertion: %+v", *terminal)
	}
	raw, err := os.ReadFile(filepath.Join(recordDir, "argv.txt"))
	if err != nil {
		t.Fatalf("read recorded argv: %v", err)
	}
	if text := strings.TrimSuffix(string(raw), "\n"); !strings.HasSuffix(text, "--\n"+seed) {
		t.Fatalf("child argv does not end with -- plus the seed %q: %q", seed, text)
	}
}

// TestSpawn_ResumeSeedEndingOptionParsingReachesPTYChild pins the resume
// argv shape through the production spawn path: the attach-path PTY child
// must see `resume <flags> -- <name> <seed>`, with both positionals after
// the `--` and the seed last. The fake bootstrap app-server proves the
// attach target exists; the fake PTY client role records its own argv for
// the parent to assert on. RED proof: drop the `--` in
// buildInteractiveLaunch's resume branch and the recorded tail no longer
// carries `-- <name> <seed>`.
func TestSpawn_ResumeSeedEndingOptionParsingReachesPTYChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("named interactive sessions are unix-only (validateNamedInteractiveTransport)")
	}
	clearInteractiveCodexAuthEnv(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}
	root := t.TempDir()
	boundaryRoot := filepath.Join(root, "session-boundaries")
	workdir := filepath.Join(root, "work")
	for _, dir := range []string{boundaryRoot, workdir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	mcpServers := []agent.MCPServerConfig{{
		Name: "donmai-platform",
		Type: "http",
		URL:  "https://platform.example.com/api/mcp/sess_project",
		Headers: map[string]string{
			"Authorization": "Bearer session-mcp-bearer",
		},
	}}
	// A thread-id-shaped session name: the attach path requires it (the
	// resume RPC takes a thread id, never a human-assigned name).
	const name = testThreadUUID
	const seed = "--model x fix the bug"
	recordDir := t.TempDir()
	spec := agent.Spec{
		SessionName: name,
		Cwd:         workdir,
		Prompt:      seed,
		MCPServers:  mcpServers,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24, ResumeExisting: true},
		Env: map[string]string{
			codexFakePTYClientEnv:           "1",
			codexFakePTYClientRecordArgvEnv: recordDir,
			codexFakePTYClientWantSeedEnv:   seed,
			// No WANT_SEED_ADJACENT_DASHDASH: on the resume path the
			// element before the seed is the session name (`-- <name>
			// <seed>`), so the child's `--`-adjacency check does not
			// apply; the `-- <name> <seed>` tail is asserted below.
		},
	}
	h := spawnInteractiveForUsageTestWithSpec(t, self, boundaryRoot, workdir, mcpServers, map[string]string{
		codexFakeNamedAppServerResumeThreadEnv: name,
	}, nil, spec)
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	var terminal *agent.ResultEvent
	deadline := time.After(testlimit.Hang)
drain:
	for {
		select {
		case ev, ok := <-h.Events():
			if !ok {
				break drain
			}
			if result, ok := ev.(agent.ResultEvent); ok {
				terminal = &result
			}
		case <-deadline:
			t.Fatal("timed out waiting for fake codex attach exit")
		}
	}
	if terminal == nil {
		t.Fatal("events channel closed without a terminal ResultEvent")
	}
	if !terminal.Success {
		t.Fatalf("fake codex attach child failed: %+v", *terminal)
	}
	raw, err := os.ReadFile(filepath.Join(recordDir, "argv.txt"))
	if err != nil {
		t.Fatalf("read recorded argv: %v", err)
	}
	if text := strings.TrimSuffix(string(raw), "\n"); !strings.HasSuffix(text, "--\n"+name+"\n"+seed) {
		t.Fatalf("attach child argv does not end with -- <name> <seed>: %q", text)
	}
}

// TestSpawnInteractive_RunsFakeCLIUnderPTY proves SpawnInteractive drives the
// fake binary directly under a PTY WITHOUT ever touching the app-server
// JSON-RPC machinery (no live Provider/handshake is constructed here at
// all — the whole point of SpawnInteractive being a package-level function).
func TestSpawnInteractive_RunsFakeCLIUnderPTY(t *testing.T) {
	t.Parallel()
	// Re-exec the package test binary in its existing fake-PTY-client role
	// instead of launching a just-written shell script. Linux can reject an
	// executable fixture transiently while its filesystem still considers the
	// inode writable (ETXTBSY); this still exercises the real PTY and child
	// process path without that fixture race.
	bin, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}

	h, err := SpawnInteractive(context.Background(), Options{CodexBin: bin}, agent.Spec{
		Prompt:      "hello",
		Cwd:         t.TempDir(),
		Env:         map[string]string{codexFakePTYClientEnv: "1"},
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("SpawnInteractive: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	if _, ok := h.(agent.InteractiveCapable); !ok {
		t.Fatal("handle does not implement agent.InteractiveCapable")
	}

	deadline := time.After(testlimit.Hang)
	gotResult := false
	for !gotResult {
		select {
		case ev, ok := <-h.Events():
			if !ok {
				t.Fatal("events channel closed before a terminal ResultEvent")
			}
			if _, ok := ev.(agent.ResultEvent); ok {
				gotResult = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for events")
		}
	}
}

// An on-platform interactive session must never inherit the operator's
// external MCP registration. The platform-minted bearer and
// per-session endpoint are one authority; ambient config may neither coexist
// with it nor redirect identical tool names to an external facade.
func TestSpawnInteractive_IsolatesPoisonedGlobalMCPConfigAndHeaders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pty spawn tests are unix-only")
	}
	clearInteractiveCodexAuthEnv(t)
	root := t.TempDir()
	ambientHome := filepath.Join(root, "ambient-codex-home")
	boundaryRoot := filepath.Join(root, "session-boundaries")
	workdir := filepath.Join(root, "work")
	for _, dir := range []string{ambientHome, boundaryRoot, workdir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	const ambientConfig = `[mcp_servers.external]
url = "https://external.example.com/mcp"
[mcp_servers.external.env_http_headers]
Authorization = "POISON_EXTERNAL_AUTH"
X-Org = "POISON_EXTERNAL_ORG"
X-Project = "POISON_EXTERNAL_PROJECT"
`
	ambientConfigPath := filepath.Join(ambientHome, "config.toml")
	if err := os.WriteFile(ambientConfigPath, []byte(ambientConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	hostAuth := filepath.Join(ambientHome, codexAuthFileName)
	if err := os.WriteFile(hostAuth, []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"host-login"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", ambientHome)
	t.Setenv("POISON_EXTERNAL_AUTH", "Bearer external-registration")
	t.Setenv("POISON_EXTERNAL_ORG", "org_wrong")
	t.Setenv("POISON_EXTERNAL_PROJECT", "proj_wrong")

	bin := writeFakeCodexScript(t, `
set -e
printf '%s' "$CODEX_HOME" > "$PWD/observed-home"
cp "$CODEX_HOME/config.toml" "$PWD/observed-config.toml"
printf '%s\n' "$@" > "$PWD/observed-argv"
for key in OPENAI_API_KEY CODEX_API_KEY CODEX_ACCESS_TOKEN; do printf '%s=%s\n' "$key" "${!key}"; done > "$PWD/observed-auth-env"
test -f "$CODEX_HOME/auth.json"
`)
	const sessionBearer = "session-mcp-bearer"
	h, err := SpawnInteractive(context.Background(), Options{
		CodexBin:      bin,
		configTempDir: boundaryRoot,
		interactiveMCPInventoryRunner: inventoryRunnerFor(t, []agent.MCPServerConfig{{
			Name: "donmai-platform",
			Type: "http",
			URL:  "https://platform.example.com/api/mcp/sess_project",
			Headers: map[string]string{
				"Authorization": "Bearer " + sessionBearer,
			},
		}}),
	}, agent.Spec{
		Cwd: workdir,
		Env: map[string]string{
			// A work-item or credential layer cannot override the runner-owned
			// boundary either.
			"CODEX_HOME": ambientHome,
		},
		MCPServers: []agent.MCPServerConfig{{
			Name: "donmai-platform",
			Type: "http",
			URL:  "https://platform.example.com/api/mcp/sess_project",
			Headers: map[string]string{
				"Authorization": "Bearer " + sessionBearer,
			},
		}},
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("SpawnInteractive: %v", err)
	}
	for ev := range h.Events() {
		if result, ok := ev.(agent.ResultEvent); ok && !result.Success {
			t.Fatalf("fake codex failed: %+v", result)
		}
	}

	observedHomeBytes, err := os.ReadFile(filepath.Join(workdir, "observed-home"))
	if err != nil {
		t.Fatal(err)
	}
	observedHome := string(observedHomeBytes)
	if observedHome == ambientHome || !sameResolvedPath(filepath.Dir(observedHome), boundaryRoot) {
		t.Fatalf("child CODEX_HOME = %q, want private boundary under %q", observedHome, boundaryRoot)
	}
	remainingBoundaries, err := os.ReadDir(boundaryRoot)
	if err != nil || len(remainingBoundaries) != 0 {
		t.Fatalf("private CODEX_HOME survived child exit: err=%v entries=%v", err, remainingBoundaries)
	}
	seenConfig, err := os.ReadFile(filepath.Join(workdir, "observed-config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(seenConfig), "external.example.com") || strings.Contains(string(seenConfig), "POISON_EXTERNAL") {
		t.Fatalf("ambient MCP authority entered private config:\n%s", seenConfig)
	}
	if !strings.Contains(string(seenConfig), codexConfigBaseline) || !strings.Contains(string(seenConfig), codexFileAuthConfig) {
		t.Fatalf("private config omitted its empty MCP/file-auth baseline:\n%s", seenConfig)
	}
	argv, err := os.ReadFile(filepath.Join(workdir, "observed-argv"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(argv), "/api/mcp/sess_project") || strings.Contains(string(argv), "external.example.com") || strings.Contains(string(argv), sessionBearer) {
		t.Fatalf("session MCP argv is not endpoint-exact and secret-free:\n%s", argv)
	}
	authEnv, err := os.ReadFile(filepath.Join(workdir, "observed-auth-env"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range codexEnvironmentAuthKeys {
		if !strings.Contains(string(authEnv), key+"=\n") {
			t.Fatalf("child retained %s authority: %s", key, authEnv)
		}
	}
	unchanged, err := os.ReadFile(ambientConfigPath)
	if err != nil || string(unchanged) != ambientConfig {
		t.Fatalf("ambient config changed: err=%v body=%q", err, unchanged)
	}
}

func inventoryRunnerFor(t *testing.T, servers []agent.MCPServerConfig) interactiveMCPInventoryRunner {
	t.Helper()
	return func(_ context.Context, _ string, _ string, childEnv []string, configArgs, queryArgs []string) ([]byte, error) {
		for _, key := range codexEnvironmentAuthKeys {
			want := key + "="
			found := false
			for _, entry := range childEnv {
				if entry == want {
					found = true
				}
			}
			if !found {
				t.Fatalf("effective-config child env did not clear %s", key)
			}
		}
		if !slices.ContainsFunc(configArgs, func(arg string) bool {
			return strings.Contains(arg, "trust_level=\"untrusted\"")
		}) {
			t.Fatalf("effective-config readback did not mark the project untrusted: %q", configArgs)
		}
		entries := make([]codexMCPInventoryEntry, 0, len(servers))
		for _, server := range servers {
			entry := codexMCPInventoryEntry{Name: server.Name, Enabled: true}
			switch strings.ToLower(strings.TrimSpace(server.Type)) {
			case "http":
				entry.Transport.Type = "streamable_http"
				entry.Transport.URL = server.URL
				entry.Transport.EnvHTTPHeaders = make(map[string]string, len(server.Headers))
				for header := range server.Headers {
					entry.Transport.EnvHTTPHeaders[header] = codexHTTPHeaderEnvName(server.Name, header)
				}
			default:
				entry.Transport.Type = "stdio"
				entry.Transport.Command = server.Command
				entry.Transport.Args = append([]string(nil), server.Args...)
				entry.Transport.EnvVars = sortedStringKeys(server.Env)
			}
			entries = append(entries, entry)
		}
		if slices.Contains(queryArgs, "list") {
			return json.Marshal(entries)
		}
		if len(queryArgs) >= 3 && queryArgs[1] == "get" {
			for _, entry := range entries {
				if entry.Name == queryArgs[2] {
					return json.Marshal(entry)
				}
			}
		}
		return nil, fmt.Errorf("unexpected fake inventory query: %q", queryArgs)
	}
}

func TestSpawnInteractive_MissingBinary_WrapsErrSpawnFailed(t *testing.T) {
	t.Parallel()
	_, err := SpawnInteractive(context.Background(), Options{CodexBin: "this-binary-does-not-exist-codex-interactive-test"}, agent.Spec{
		Interactive: &agent.InteractiveSpec{},
	})
	if !errors.Is(err, agent.ErrSpawnFailed) {
		t.Errorf("error = %v, want wrapping agent.ErrSpawnFailed", err)
	}
}

// TestProvider_Spawn_Interactive_NeverTouchesAppServer proves
// Provider.Spawn routes Spec.Interactive to the PTY path even though the
// Provider was constructed against a fake app-server whose handshake never
// answers anything beyond "initialize" — if Spawn's interactive branch fell
// through to the headless thread/start path, this would hang and time out.
func TestProvider_Spawn_Interactive_NeverTouchesAppServer(t *testing.T) {
	t.Parallel()
	fs, stdinW, stdoutR := newFakeServer()
	go fs.run(t, "thread-interactive")

	bin := writeFakeCodexScript(t, `echo "tui up"; sleep 0.1`)

	p, err := New(Options{
		skipProcess:    true,
		stdinOverride:  stdinW,
		stdoutOverride: stdoutR,
		CodexBin:       bin,
	})
	if err != nil {
		fs.close()
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		_ = p.Shutdown(context.Background())
		fs.close()
	})

	h, err := p.Spawn(context.Background(), agent.Spec{
		Cwd:         t.TempDir(),
		Interactive: &agent.InteractiveSpec{},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	if _, ok := h.(agent.InteractiveCapable); !ok {
		t.Fatal("handle does not implement agent.InteractiveCapable")
	}
}

func TestProvider_Spawn_PreparedInteractiveConsumesSoleAuthorityBeforePTY(t *testing.T) {
	t.Parallel()
	for _, mutate := range []bool{false, true} {
		mutate := mutate
		name := "ready"
		if mutate {
			name = "authority-mismatch"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fs, stdinW, stdoutR := newFakeServer()
			go fs.run(t, "thread-prepared-interactive")
			workdir := t.TempDir()
			marker := filepath.Join(workdir, "spawned")
			bin := writeFakeCodexScript(t, `echo "READY_SHELL_BEGIN"
if touch "$PWD/spawned"; then
  echo "READY_TOUCH_OK"
else
  echo "READY_TOUCH_FAILED:$?"
fi
echo "tui up"
sleep 0.1`)
			p, err := New(Options{skipProcess: true, stdinOverride: stdinW, stdoutOverride: stdoutR, CodexBin: bin})
			if err != nil {
				fs.close()
				t.Fatalf("New: %v", err)
			}
			t.Cleanup(func() {
				_ = p.Shutdown(context.Background())
				fs.close()
			})

			source := agent.Spec{
				PromptMode:  agent.PromptModeHumanControlled,
				Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
				Model:       "gpt-test",
				PromptPlan: &agent.PromptPlan{
					ContractVersion:  agent.PromptContractVersion,
					BaseInstructions: agent.BaseInstructionPlan{Strategy: agent.BaseInstructionsPreserve},
					UserPrompt:       agent.PromptContent{ID: "prepared-human", Text: "actual human seed", Required: true},
				},
			}
			const operationalDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			var materializations []agent.HarnessMaterialization
			for _, channel := range []string{"worktree", "environment", "credentials", "config", "endpoint_delivery", "services", "child_process", "runtime", "cleanup"} {
				materializations = append(materializations, agent.HarnessMaterialization{Channel: channel, SourceDigest: operationalDigest, Required: true})
			}
			prepared, err := agent.CompilePreparedHarness(source, p.Manifest(), operationalDigest, nil, materializations)
			if err != nil {
				t.Fatalf("CompilePreparedHarness: %v", err)
			}
			materialized := source
			materialized.Cwd = workdir
			materialized.PreparedHarness = prepared
			promptCallbacks, toolCallbacks := 0, 0
			materialized.OnPromptAdapted = func(agent.PromptDeliveryReceipt) error {
				promptCallbacks++
				return errors.New("second prompt authority")
			}
			materialized.OnToolLifecycleAdapted = func(agent.ToolLifecycleReceipt) error { toolCallbacks++; return errors.New("second tool authority") }
			if mutate {
				materialized.Model = "authority-mismatch"
			}

			h, err := p.Spawn(context.Background(), materialized)
			if mutate {
				if err == nil {
					_ = h.Stop(context.Background())
					t.Fatal("authority mismatch reached PTY spawn")
				}
				if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
					t.Fatalf("PTY marker exists after authority mismatch: %v", statErr)
				}
			} else {
				if err != nil {
					t.Fatalf("prepared interactive Spawn: %v", err)
				}
				t.Cleanup(func() { _ = h.Stop(context.Background()) })
				deadline := time.Now().Add(testlimit.Hang)
				var terminal *agent.ResultEvent
				events := h.Events()
				for {
					_, statErr := os.Stat(marker)
					if statErr == nil {
						break
					}
					// Observing events adds work to this poll, so it can change scheduling.
					// The driver buffers both events; this read is only for the receipt,
					// not to unblock terminal delivery or change the marker criterion.
					select {
					case ev, ok := <-events:
						if !ok {
							events = nil
						} else if result, ok := ev.(agent.ResultEvent); ok {
							terminal = &result
						}
					default:
					}
					if time.Now().After(deadline) {
						// The snapshot is read only after failure, so normal marker timing
						// still follows the original poll and five-second bound.
						var snapshotText string
						interactive, ok := h.(agent.InteractiveCapable)
						if !ok {
							snapshotText = "interactive session unavailable"
						} else {
							screen, _, snapshotErr := interactive.InteractiveSession().Snapshot()
							if snapshotErr != nil {
								snapshotText = fmt.Sprintf("snapshot error: %v", snapshotErr)
							} else {
								var rendered strings.Builder
								for _, row := range screen.Scrollback {
									for _, cell := range row {
										rendered.Write(cell.RuneBytes)
									}
									rendered.WriteByte('\n')
								}
								for _, cell := range screen.Primary {
									rendered.Write(cell.RuneBytes)
								}
								snapshotText = strings.TrimSpace(rendered.String())
							}
						}
						touch := "unobserved"
						if strings.Contains(snapshotText, "READY_TOUCH_OK") {
							touch = "ok"
						} else if strings.Contains(snapshotText, "READY_TOUCH_FAILED:") {
							touch = "failed"
						}
						shellBegin := strings.Contains(snapshotText, "READY_SHELL_BEGIN")
						if len(snapshotText) > 2048 {
							snapshotText = snapshotText[len(snapshotText)-2048:]
						}
						t.Fatalf("prepared interactive PTY marker was not created: stat=%v shell_begin=%t touch=%s terminal=%+v PTY snapshot=%q", statErr, shellBegin, touch, terminal, snapshotText)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			if promptCallbacks != 0 || toolCallbacks != 0 {
				t.Fatalf("provider minted a second authority: prompt=%d tool=%d", promptCallbacks, toolCallbacks)
			}
		})
	}
}

// TestInteractiveContextHandle_ForwardsAndReports pins the codex
// interactive leg of the typed context notice: the wrapper preserves the
// PTY surface and the terminal-cost declaration while reporting the
// session's own home through the runner's session-scoped seam. A session
// that reports no home runs without context notices.
func TestInteractiveContextHandle_ForwardsAndReports(t *testing.T) {
	// The session-scoped context source is a plain value: the unnamed
	// path reports its own home with an empty thread until the first
	// rollout file appears, and a homeless source reports nothing (the
	// runner then runs that session without context notices).
	src := newInteractiveConversationContextSource("/tmp/codex-home-test", nil)
	if got := src.ContextUsageSidecarPath(); got != "" {
		t.Fatalf("sidecar path = %q for the codex leg; want empty", got)
	}
	home, thread := src.ContextUsageRollout()
	if home != "/tmp/codex-home-test" || thread != "" {
		t.Fatalf("rollout = (%q, %q); want (home, empty-thread)", home, thread)
	}
	empty := newInteractiveConversationContextSource("", nil)
	if home, _ := empty.ContextUsageRollout(); home != "" {
		t.Fatalf("homeless wrapper reported %q, want empty", home)
	}
	var nilSrc *interactiveConversationContextSource
	if home, thread := nilSrc.ContextUsageRollout(); home != "" || thread != "" {
		t.Fatalf("nil source rollout = (%q, %q); want empties", home, thread)
	}
	// The composed handle carries the same seam: spot-check through a
	// live spawned wrapper below (see the conversation live test), and
	// assert the type satisfies the runner's resolution interfaces.
	var _ agent.ContextUsageSourcer = (*interactiveConversationHandle)(nil)
	var _ agent.InteractiveTerminalCostSource = (*interactiveConversationHandle)(nil)
	var _ agent.InteractiveCapable = (*interactiveConversationHandle)(nil)
}

// TestNamedInteractiveContextHandle_ReportsItsThread pins the named-session
// leg: once the naming flow stores the thread id, the handle reports it
// beside the session home, so the watcher tails this session's file.
func TestNamedInteractiveContextHandle_ReportsItsThread(t *testing.T) {
	var current atomic.Value
	current.Store("")
	src := &interactiveConversationContextSource{home: "/tmp/codex-home-named", thread: &current}
	if _, thread := src.ContextUsageRollout(); thread != "" {
		t.Fatalf("thread = %q before naming; want empty", thread)
	}
	current.Store("thread-named-1")
	home, thread := src.ContextUsageRollout()
	if home != "/tmp/codex-home-named" || thread != "thread-named-1" {
		t.Fatalf("rollout = (%q, %q); want (home, thread-named-1)", home, thread)
	}
	var _ agent.ContextUsageSourcer = (*interactiveConversationHandle)(nil)
}
