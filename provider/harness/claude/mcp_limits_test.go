package claude

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/clijsonl"
)

// The deny list the runner gives every headless session.
var runnerDenyFloor = []string{"AskUserQuestion", "mcp__claude_ai_Linear__*"}

// mcpFlagsOf returns the MCP flags of argv, in order.
func mcpFlagsOf(argv []string) []string {
	var out []string
	for i, arg := range argv {
		switch arg {
		case "--mcp-config":
			out = append(out, arg, argv[i+1])
		case "--strict-mcp-config":
			out = append(out, arg)
		}
	}
	return out
}

// TestArgs_ToolLimitsAlwaysIsolateMCP: a session with tool limits never loads
// the MCP servers of the host's own settings, on either lane, fresh or
// resumed; one without limits keeps the CLI's own behaviour.
func TestArgs_ToolLimitsAlwaysIsolateMCP(t *testing.T) {
	t.Parallel()
	const file = "/tmp/donmai-claude-mcp-1.json"
	empty := []string{"--mcp-config", clijsonl.EmptyMCPConfig, "--strict-mcp-config"}
	own := []string{"--mcp-config", file, "--strict-mcp-config"}
	interactive := &agent.InteractiveSpec{}
	for _, tc := range []struct {
		name string
		spec agent.Spec
		path string
		want []string
	}{
		{"denied tools, no file", agent.Spec{DisallowedTools: append([]string{"Bash"}, runnerDenyFloor...)}, "", empty},
		{"allowed tools, no file", agent.Spec{AllowedTools: []string{"Read"}}, "", empty},
		{"denied tools, file", agent.Spec{DisallowedTools: []string{"Bash"}}, file, own},
		{"no limits, file", agent.Spec{}, file, own},
		{"no limits, no file", agent.Spec{}, "", nil},
		{"runner deny floor only, no file", agent.Spec{Autonomous: true, DisallowedTools: runnerDenyFloor}, "", nil},
		{"interactive, denied tools, no file", agent.Spec{Interactive: interactive, DisallowedTools: []string{"Bash"}}, "", empty},
		{"interactive, any declared deny, no file", agent.Spec{Interactive: interactive, DisallowedTools: []string{"AskUserQuestion"}}, "", empty},
		{"interactive, denied tools, file", agent.Spec{Interactive: interactive, DisallowedTools: []string{"Bash"}}, file, own},
		{"interactive, no limits, no file", agent.Spec{Interactive: interactive}, "", nil},
	} {
		tc.spec.Prompt = "go"
		argvs := map[string][]string{}
		if tc.spec.Interactive != nil {
			argvs["interactive"] = interactiveArgsWith(tc.spec, tc.path, "")
			if tail := argvs["interactive"]; !slices.Equal(tail[len(tail)-2:], []string{"--", "go"}) {
				t.Errorf("%s: the prompt is not last: %q", tc.name, tail)
			}
		} else {
			argvs["fresh"], _ = buildArgs(tc.spec, tc.path, "", "owned")
			argvs["resumed"], _ = buildArgs(tc.spec, tc.path, "sess-1", "")
		}
		for lane, argv := range argvs {
			if got := mcpFlagsOf(argv); !slices.Equal(got, tc.want) {
				t.Errorf("%s (%s): MCP flags = %q, want %q", tc.name, lane, got, tc.want)
			}
		}
	}
}

// TestSpawn_MCPIsolationRidesEveryTurn runs a session through Spawn, Inject
// and Resume with a recording CLI: every process of a session with tool
// limits is strict, with the session's own servers when it has some.
func TestSpawn_MCPIsolationRidesEveryTurn(t *testing.T) {
	t.Parallel()
	servers := []agent.MCPServerConfig{{Name: "own", Command: "/bin/true"}}
	for _, tc := range []struct {
		name    string
		deny    []string
		servers []agent.MCPServerConfig
		want    []string // spawn, inject, resume
	}{
		{"limits, no servers", []string{"Bash"}, nil, []string{"empty strict", "empty strict", "empty strict"}},
		{"limits, own servers", []string{"Bash"}, servers, []string{"own strict", "own strict", "own strict"}},
		{"no limits, no servers", runnerDenyFloor, nil, []string{"", "", ""}},
		{"no limits, own servers", runnerDenyFloor, servers, []string{"own strict", "own strict", "own strict"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workdir := t.TempDir()
			log := filepath.Join(workdir, "mcp.log")
			script := "#!/bin/sh\nset -eu\nseen=''\nprev=''\n" +
				"for a in \"$@\"; do\n" +
				"  if [ \"$prev\" = --mcp-config ]; then\n" +
				"    if [ \"$a\" = " + shQuote(clijsonl.EmptyMCPConfig) + " ]; then seen=empty; elif grep -q '\"own\"' \"$a\"; then seen=own; else seen=other; fi\n" +
				"  fi\n" +
				"  if [ \"$a\" = --strict-mcp-config ]; then seen=\"$seen strict\"; fi\n" +
				"  prev=\"$a\"\n" +
				"done\n" +
				"echo \"$seen\" >> " + shQuote(log) + "\n" +
				`printf '{"type":"system","subtype":"init","session_id":"sess-mcp"}\n'` + "\n" +
				`printf '{"type":"result","subtype":"success","is_error":false,"num_turns":1}\n'` + "\n"
			cli := writeFakeCLI(t, "fake-claude-mcp-limits.sh", script)
			p, err := New(Options{Binary: cli, LookPath: func(name string) (string, error) { return name, nil }})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			spec := agent.Spec{Prompt: "go", Cwd: workdir, DisallowedTools: tc.deny, MCPServers: tc.servers}
			h, err := p.Spawn(t.Context(), spec)
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			_ = drainUntilResult(t, h.Events(), time.Minute)
			if err := h.Inject(t.Context(), "follow up"); err != nil {
				t.Fatalf("Inject: %v", err)
			}
			_ = h.Stop(t.Context())
			r, err := p.Resume(t.Context(), "sess-mcp", spec)
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			_ = drainUntilResult(t, r.Events(), time.Minute)
			_ = r.Stop(t.Context())
			raw, err := os.ReadFile(log) //nolint:gosec // G304: test-local.
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n"); !slices.Equal(got, tc.want) {
				t.Errorf("MCP flags of spawn, inject, resume = %q, want %q", got, tc.want)
			}
		})
	}
}

// notRepeated are the flags of a headless start that a follow-up turn or a
// resume may lack or change, with whether a value follows. Any other flag must
// be the same in every process, so a new flag fails
// TestSpawn_ArgumentsAreTheSameInEveryProcess until it is repeated or listed.
var notRepeated = map[string]bool{
	"-p": false, "--verbose": false, "--output-format": true,
	"--name": true, "--session-id": true, "--resume": true,
	// Every process also gets --dangerously-skip-permissions, which is
	// compared and selects the same mode.
	"--permission-mode": true,
}

// repeatedOf returns argv without the flags in notRepeated.
func repeatedOf(argv []string) []string {
	var out []string
	for i := 0; i < len(argv); i++ {
		if hasValue, ok := notRepeated[argv[i]]; !ok {
			out = append(out, argv[i])
		} else if hasValue {
			i++
		}
	}
	return out
}

// TestSpawn_ArgumentsAreTheSameInEveryProcess compares the arguments a recording
// CLI gets at the start of a session, in a follow-up turn and in a resume:
// everything but the flags in notRepeated is the same in all three.
func TestSpawn_ArgumentsAreTheSameInEveryProcess(t *testing.T) {
	t.Parallel()
	turns := 7
	full := agent.Spec{
		Autonomous: true, SessionName: "worker", Model: "sonnet", Effort: agent.EffortHigh, Speed: agent.SpeedFast,
		SystemPromptAppend: "- be brief", MaxTurns: &turns,
		AllowedTools: []string{"Read", "Bash(git status:*)"}, DisallowedTools: append([]string{"WebFetch"}, runnerDenyFloor...),
		MCPToolNames: []string{"mcp__own__look"}, MCPServers: []agent.MCPServerConfig{{Name: "own", Command: "/bin/true"}},
		Env: map[string]string{"ANTHROPIC_BASE_URL": "http://127.0.0.1:1"},
	}
	full.Skills, _ = claudeSkillDelivery(t, agent.PromptModeAutonomous, nil)
	for _, tc := range []struct {
		name string
		spec agent.Spec
		want []string // flags that must be among the compared ones
	}{
		{"every flag", full, []string{
			"--settings", "--add-dir", "--plugin-dir", "--model", "--effort", "--append-system-prompt",
			"--max-turns", "--allowedTools", "--disallowedTools", "--mcp-config", "--strict-mcp-config",
		}},
		{"denied tools only", agent.Spec{DisallowedTools: []string{"Bash"}}, []string{"--disallowedTools", "--mcp-config", "--strict-mcp-config"}},
		{"runner deny floor only", agent.Spec{Autonomous: true, DisallowedTools: runnerDenyFloor}, []string{"--disallowedTools"}},
		{"no limits", agent.Spec{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workdir := t.TempDir()
			log := filepath.Join(workdir, "argv.log")
			// The temporary files differ by name between processes, so the
			// log holds what they contain.
			script := "#!/bin/sh\nset -eu\nprev=''\n" +
				"for a in \"$@\"; do\n" +
				"  if [ \"$prev\" = --mcp-config ] && [ -f \"$a\" ]; then a=$(tr -d '\\n' < \"$a\"); fi\n" +
				"  if [ \"$prev\" = --plugin-dir ]; then a=$(ls \"$a/skills\"); fi\n" +
				"  printf '%s\\n' \"$a\" >> " + shQuote(log) + "\n" +
				"  prev=\"$a\"\n" +
				"done\n" +
				"echo '=== end' >> " + shQuote(log) + "\n" +
				`printf '{"type":"system","subtype":"init","session_id":"sess-limits"}\n'` + "\n" +
				`printf '{"type":"result","subtype":"success","is_error":false,"num_turns":1}\n'` + "\n"
			cli := writeFakeCLI(t, "fake-claude-limits.sh", script)
			p, err := New(Options{Binary: cli, LookPath: func(name string) (string, error) { return name, nil }})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			p.skillTempDir = t.TempDir()
			spec := tc.spec
			spec.Prompt, spec.Cwd = "go", workdir
			h, err := p.Spawn(t.Context(), spec)
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			_ = drainUntilResult(t, h.Events(), time.Minute)
			if err := h.Inject(t.Context(), "follow up"); err != nil {
				t.Fatalf("Inject: %v", err)
			}
			_ = h.Stop(t.Context())
			r, err := p.Resume(t.Context(), "sess-limits", spec)
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			_ = drainUntilResult(t, r.Events(), time.Minute)
			_ = r.Stop(t.Context())
			raw, err := os.ReadFile(log) //nolint:gosec // G304: test-local.
			if err != nil {
				t.Fatal(err)
			}
			runs := strings.Split(strings.TrimSuffix(string(raw), "\n=== end\n"), "\n=== end\n")
			if len(runs) != 3 {
				t.Fatalf("%d processes started, want 3: %q", len(runs), runs)
			}
			start := repeatedOf(strings.Split(runs[0], "\n"))
			for _, flag := range tc.want {
				if !slices.Contains(start, flag) {
					t.Errorf("the start has no %s: %q", flag, start)
				}
			}
			for i, name := range []string{"follow-up turn", "resume"} {
				got := repeatedOf(strings.Split(runs[i+1], "\n"))
				if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(start))) {
					t.Errorf("%s arguments = %q, want those of the start %q", name, got, start)
				}
			}
		})
	}
}
