package claude

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

func TestInteractiveArgs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		spec agent.Spec
		want []string
	}{
		{
			name: "empty prompt starts bare REPL",
			spec: agent.Spec{},
			want: nil,
		},
		{
			name: "non-empty prompt seeds the REPL",
			spec: agent.Spec{Prompt: "fix the bug"},
			want: []string{"--", "fix the bug"},
		},
		{
			name: "session name precedes the prompt",
			spec: agent.Spec{SessionName: "chief-of-staff", Prompt: "coordinate"},
			want: []string{"--name", "chief-of-staff", "--", "coordinate"},
		},
		{
			name: "autonomous adds bypassPermissions and the Linear MCP deny list before the prompt",
			spec: agent.Spec{Prompt: "fix the bug", Autonomous: true},
			want: append([]string{"--permission-mode", "bypassPermissions", "--disallowedTools", strings.Join(linearMCPDisallowList, ","), "--"}, "fix the bug"),
		},
		{
			name: "autonomous with empty prompt is still a valid flag-only argv",
			spec: agent.Spec{Autonomous: true},
			want: []string{"--permission-mode", "bypassPermissions", "--disallowedTools", strings.Join(linearMCPDisallowList, ",")},
		},
		{
			name: "system prompt append precedes the positional prompt",
			spec: agent.Spec{Prompt: "fix the bug", SystemPromptAppend: "use project conventions"},
			want: []string{"--append-system-prompt", "use project conventions", "--", "fix the bug"},
		},
		{
			name: "empty system prompt append adds no flag",
			spec: agent.Spec{Prompt: "fix the bug", SystemPromptAppend: ""},
			want: []string{"--", "fix the bug"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := interactiveArgs(tt.spec)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("interactiveArgs(%+v) = %q, want %q", tt.spec, got, tt.want)
			}
		})
	}
}

func TestInteractiveArgs_EffortFlagOnlyWhenKnown(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		effort   agent.EffortLevel
		wantFlag bool
		wantVal  string
	}{
		{name: "empty omits the flag", effort: "", wantFlag: false},
		{name: "unrecognised value omits the flag", effort: agent.EffortLevel("none"), wantFlag: false},
		{name: "another harness naming omits the flag", effort: agent.EffortLevel("minimal"), wantFlag: false},
		{name: "known level emits the flag", effort: agent.EffortHigh, wantFlag: true, wantVal: "high"},
		{name: "known max emits the flag", effort: agent.EffortMax, wantFlag: true, wantVal: "max"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := interactiveArgs(agent.Spec{Prompt: "fix the bug", Effort: tt.effort})
			idx := slices.Index(got, "--effort")
			if !tt.wantFlag {
				if idx >= 0 {
					t.Errorf("interactive argv carries --effort %q for unrecognised effort %q: %q", got[idx+1], tt.effort, got)
				}
				return
			}
			if idx < 0 || idx+1 >= len(got) || got[idx+1] != tt.wantVal {
				t.Errorf("interactive argv missing --effort %s for effort %q: %q", tt.wantVal, tt.effort, got)
			}
			if last := got[len(got)-1]; last != "fix the bug" {
				t.Errorf("prompt must stay last: %q", got)
			}
		})
	}
}

func TestInteractiveArgs_MCPConfigPrecedesPositionalPrompt(t *testing.T) {
	t.Parallel()
	got := interactiveArgsWithMCP(agent.Spec{Prompt: "fix the bug"}, "/tmp/session-mcp.json")
	want := []string{"--mcp-config", "/tmp/session-mcp.json", "--strict-mcp-config", "--", "fix the bug"}
	if !slices.Equal(got, want) {
		t.Fatalf("interactiveArgsWithMCP = %q, want %q", got, want)
	}
}

// TestInteractiveArgs_SystemPromptAppendMatchesHeadless is the regression
// guard for the prompt-delivery defect: an interactive REPL must receive the
// same composed system append as a headless invocation of the same Spec.
func TestInteractiveArgs_SystemPromptAppendMatchesHeadless(t *testing.T) {
	t.Parallel()

	const flag = "--append-system-prompt"
	flagValueOf := func(argv []string) (string, bool) {
		i := slices.Index(argv, flag)
		if i < 0 || i+1 >= len(argv) {
			return "", false
		}
		return argv[i+1], true
	}

	t.Run("non-empty append", func(t *testing.T) {
		t.Parallel()
		spec := agent.Spec{Prompt: "ship it", SystemPromptAppend: "follow local conventions"}

		headless, _ := buildArgs(spec, "", "", "")
		headlessAppend, ok := flagValueOf(headless)
		if !ok {
			t.Fatalf("headless buildArgs dropped %s", flag)
		}

		interactiveAppend, ok := flagValueOf(interactiveArgs(spec))
		if !ok {
			t.Fatalf("interactiveArgs dropped %s", flag)
		}
		if interactiveAppend != headlessAppend {
			t.Error("system prompt append divergence between interactive and headless argv")
		}
	})

	t.Run("empty append", func(t *testing.T) {
		t.Parallel()
		spec := agent.Spec{Prompt: "ship it"}

		headless, _ := buildArgs(spec, "", "", "")
		if _, ok := flagValueOf(headless); ok {
			t.Errorf("headless buildArgs emitted %s for an empty append", flag)
		}
		if _, ok := flagValueOf(interactiveArgs(spec)); ok {
			t.Errorf("interactiveArgs emitted %s for an empty append", flag)
		}
	})
}

// TestInteractiveArgs_AutonomousMatchesHeadlessPermissionMode is the
// regression guard for the defect this mapping fixes: Spec.Autonomous used to
// be DROPPED on the interactive path, so the same Spec produced a bypassing
// headless run and a default-permission-mode interactive REPL. It asserts the
// two spawn modes agree by comparing against buildArgs' own output rather than
// a hard-coded string, so a future edit to the headless flag pair cannot
// silently re-open the divergence.
func TestInteractiveArgs_AutonomousMatchesHeadlessPermissionMode(t *testing.T) {
	t.Parallel()

	const flag = "--permission-mode"

	permissionModeOf := func(argv []string) (string, bool) {
		i := slices.Index(argv, flag)
		if i < 0 || i+1 >= len(argv) {
			return "", false
		}
		return argv[i+1], true
	}

	t.Run("autonomous", func(t *testing.T) {
		t.Parallel()
		spec := agent.Spec{Prompt: "ship it", Autonomous: true}

		headless, _ := buildArgs(spec, "", "", "")
		headlessMode, ok := permissionModeOf(headless)
		if !ok {
			t.Fatalf("headless buildArgs dropped %s for an autonomous spec: %q", flag, headless)
		}

		interactiveMode, ok := permissionModeOf(interactiveArgs(spec))
		if !ok {
			t.Fatalf("interactiveArgs dropped %s for an autonomous spec: %q", flag, interactiveArgs(spec))
		}
		if interactiveMode != headlessMode {
			t.Errorf("permission-mode divergence: interactive=%q headless=%q", interactiveMode, headlessMode)
		}
		if interactiveMode != "bypassPermissions" {
			t.Errorf("permission-mode = %q, want %q", interactiveMode, "bypassPermissions")
		}
	})

	t.Run("not autonomous", func(t *testing.T) {
		t.Parallel()
		spec := agent.Spec{Prompt: "ship it"}

		headless, _ := buildArgs(spec, "", "", "")
		if _, ok := permissionModeOf(headless); ok {
			t.Errorf("headless buildArgs emitted %s for a non-autonomous spec: %q", flag, headless)
		}
		got := interactiveArgs(spec)
		if slices.Contains(got, flag) {
			t.Errorf("interactiveArgs emitted %s for a non-autonomous spec: %q", flag, got)
		}
		// The REPL must be left to the CLI's own default, not silently
		// widened — no permission flag of any shape.
		for _, a := range got {
			if strings.HasPrefix(a, "--permission") || a == "--dangerously-skip-permissions" {
				t.Errorf("non-autonomous interactive argv carries a permission flag %q: %q", a, got)
			}
		}
	})
}

// TestInteractiveArgs_ModelMatchesHeadless is the regression guard for the
// platform-model-selection defect: the interactive REPL used to DROP
// Spec.Model entirely, so a session dispatched with a platform-resolved
// model (ResolvedProfile.Model on the wire, projected onto Spec.Model by
// translateSpec) launched under the CLI's own default model in interactive
// mode while the headless run built from the identical Spec honored the
// selection via buildArgs' "--model" flag (cli_args.go). It asserts the two
// spawn modes agree by comparing against buildArgs' own output rather than a
// hard-coded string, mirroring
// TestInteractiveArgs_AutonomousMatchesHeadlessPermissionMode above.
func TestInteractiveArgs_ModelMatchesHeadless(t *testing.T) {
	t.Parallel()

	const flag = "--model"
	modelOf := func(argv []string) (string, bool) {
		i := slices.Index(argv, flag)
		if i < 0 || i+1 >= len(argv) {
			return "", false
		}
		return argv[i+1], true
	}

	t.Run("model selected", func(t *testing.T) {
		t.Parallel()
		spec := agent.Spec{Prompt: "ship it", Model: "gpt-5.6-sol"}

		headless, _ := buildArgs(spec, "", "", "")
		headlessModel, ok := modelOf(headless)
		if !ok {
			t.Fatalf("headless buildArgs dropped %s", flag)
		}

		interactiveModel, ok := modelOf(interactiveArgs(spec))
		if !ok {
			t.Fatalf("interactiveArgs dropped %s for a selected model: %q", flag, interactiveArgs(spec))
		}
		if interactiveModel != headlessModel {
			t.Errorf("model divergence: interactive=%q headless=%q", interactiveModel, headlessModel)
		}
	})

	t.Run("no model selected", func(t *testing.T) {
		t.Parallel()
		spec := agent.Spec{Prompt: "ship it"}

		headless, _ := buildArgs(spec, "", "", "")
		if _, ok := modelOf(headless); ok {
			t.Errorf("headless buildArgs emitted %s with no model selected: %q", flag, headless)
		}
		got := interactiveArgs(spec)
		if _, ok := modelOf(got); ok {
			t.Errorf("interactiveArgs emitted %s with no model selected: %q", flag, got)
		}
		// The REPL must be left to the CLI's own default model, not silently
		// widened — no --model flag of any shape.
		if slices.Contains(got, flag) {
			t.Errorf("non-selected interactive argv carries a %s flag: %q", flag, got)
		}
	})
}

// TestInteractiveArgs_SeedEndsOptionParsing proves the seed is preceded
// by `--` and stays the last element whatever its first characters: a
// plain seed, a seed starting with `-`, a seed starting with `--model x`,
// and a seed equal to a subcommand word all reach the REPL as the seed
// instead of being parsed as a flag or starting a subcommand. Exact
// reserved words arrive neutralised (single leading space, via
// claudeSeedMessage) because `--` alone does not stop them; every other
// seed arrives byte for byte.
func TestInteractiveArgs_SeedEndsOptionParsing(t *testing.T) {
	t.Parallel()
	seeds := []string{
		"fix the bug",
		"-fix the bug",
		"--model x fix the bug",
		"resume",
		"exec",
		"config",
	}
	for _, seed := range seeds {
		t.Run(seed, func(t *testing.T) {
			t.Parallel()
			got := interactiveArgs(agent.Spec{Prompt: seed, Autonomous: true})
			wantSeed := claudeSeedMessage(seed)
			if len(got) < 2 {
				t.Fatalf("interactiveArgs = %q, want the seed preceded by --", got)
			}
			if last := got[len(got)-1]; last != wantSeed {
				t.Fatalf("last argv element = %q, want the seed %q (full argv: %q)", last, wantSeed, got)
			}
			if penultimate := got[len(got)-2]; penultimate != "--" {
				t.Fatalf("element before the seed = %q, want -- (full argv: %q)", penultimate, got)
			}
		})
	}
}

// TestInteractiveArgs_ReservedWordSeedIsNeutralised pins every exact
// reserved command from `claude --help`: each must reach the child as
// `" "+word` preceded by `--` and last, so it parses as the prompt
// instead of starting that subcommand. A plain seed and a dash-leading
// non-reserved seed must pass through byte for byte. Recorded-CLI
// evidence: `claude -- auth` and `claude -- mcp` dispatch to those
// subcommands, while the single-space forms start the REPL (the child
// times out waiting for input instead of printing subcommand usage).
func TestInteractiveArgs_ReservedWordSeedIsNeutralised(t *testing.T) {
	t.Parallel()
	for word := range claudeReservedSubcommands {
		t.Run(word, func(t *testing.T) {
			t.Parallel()
			got := interactiveArgs(agent.Spec{Prompt: word})
			want := " " + word
			if len(got) < 2 {
				t.Fatalf("interactiveArgs(%q) = %q, want -- plus the neutralised seed", word, got)
			}
			if last := got[len(got)-1]; last != want {
				t.Fatalf("last argv element = %q, want the neutralised seed %q (full argv: %q)", last, want, got)
			}
			if penultimate := got[len(got)-2]; penultimate != "--" {
				t.Fatalf("element before the seed = %q, want -- (full argv: %q)", penultimate, got)
			}
		})
	}
	t.Run("plain seed unchanged", func(t *testing.T) {
		t.Parallel()
		got := interactiveArgs(agent.Spec{Prompt: "fix the bug"})
		if last := got[len(got)-1]; last != "fix the bug" {
			t.Fatalf("plain seed altered: %q", got)
		}
	})
	t.Run("dash seed without exact match unchanged", func(t *testing.T) {
		t.Parallel()
		got := interactiveArgs(agent.Spec{Prompt: "--bogus hello"})
		if last := got[len(got)-1]; last != "--bogus hello" {
			t.Fatalf("dash seed altered: %q", got)
		}
		if penultimate := got[len(got)-2]; penultimate != "--" {
			t.Fatalf("element before the seed = %q, want -- (full argv: %q)", penultimate, got)
		}
	})
}

// TestInteractiveArgs_NoSeedGainsNoEndOfOptions pins that an argv without
// a seed carries no trailing `--`.
func TestInteractiveArgs_NoSeedGainsNoEndOfOptions(t *testing.T) {
	t.Parallel()
	for _, spec := range []agent.Spec{
		{},
		{Autonomous: true},
		{SessionName: "chief-of-staff"},
	} {
		got := interactiveArgs(spec)
		if slices.Contains(got, "--") {
			t.Fatalf("seedless interactiveArgs(%+v) = %q, want no --", spec, got)
		}
	}
	if got := interactiveArgsWith(agent.Spec{Autonomous: true}, "/tmp/session-mcp.json", `{"hooks":{}}`); slices.Contains(got, "--") {
		t.Fatalf("seedless interactiveArgsWith = %q, want no --", got)
	}
}

// TestInteractiveArgs_PromptIsAlwaysLast pins the positional-argument
// invariant: claude parses a bare prompt positionally, so any flag emitted
// after it would swallow it (or the prompt would be read as a flag value).
func TestInteractiveArgs_PromptIsAlwaysLast(t *testing.T) {
	t.Parallel()
	const prompt = "fix the bug"
	for _, autonomous := range []bool{false, true} {
		t.Run(map[bool]string{false: "not autonomous", true: "autonomous"}[autonomous], func(t *testing.T) {
			t.Parallel()
			got := interactiveArgs(agent.Spec{Prompt: prompt, Autonomous: autonomous})
			if len(got) == 0 {
				t.Fatal("interactiveArgs returned an empty argv for a non-empty prompt")
			}
			if last := got[len(got)-1]; last != prompt {
				t.Errorf("last argv element = %q, want the prompt %q (full argv: %q)", last, prompt, got)
			}
			if n := slices.Index(got, prompt); n != len(got)-1 {
				t.Errorf("prompt appears at index %d, want %d (full argv: %q)", n, len(got)-1, got)
			}
		})
	}
}

// TestSpawn_SeedEndingOptionParsingReachesChildArgvLast is the
// load-bearing proof that the production Spawn path carries the seed:
// the fake binary echoes its own argv, and the test asserts the seed
// follows `--` as the last element through Spawn (not only the argv
// helper). RED proof: drop the `--` in interactiveArgsWith and the
// seed-adjacent element is no longer `--`.
func TestSpawn_SeedEndingOptionParsingReachesChildArgvLast(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("pty spawn tests are unix-only")
	}
	workdir := t.TempDir()
	const seed = "--model x fix the bug"
	p := newFakeInteractiveProvider(t, `printf '%s\n' "$@" > "$PWD/argv.txt"`)
	h, err := p.Spawn(context.Background(), agent.Spec{
		Prompt:      seed,
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	deadline := time.After(testlimit.Hang)
	for {
		select {
		case _, ok := <-h.Events():
			if !ok {
				goto exited
			}
		case <-deadline:
			t.Fatal("timed out waiting for fake claude exit")
		}
	}
exited:
	raw, err := os.ReadFile(filepath.Join(workdir, "argv.txt"))
	if err != nil {
		t.Fatalf("read echoed argv: %v", err)
	}
	// printf '%s\n' splits nothing here (the fake echoes whole args),
	// but argv elements containing real newlines (the --settings JSON
	// is one element) would split lines; check the raw text tail
	// instead: it must end with the `--` line plus the seed.
	text := strings.TrimSuffix(string(raw), "\n")
	if !strings.HasSuffix(text, "--\n"+seed) {
		t.Fatalf("child argv does not end with -- plus the seed: %q", text)
	}
}

// TestSpawn_ReservedWordSeedReachesChildNeutralised is the production-path
// pin for the reserved-word neutralisation: a seed that is exactly a
// registered subcommand must reach the PTY child as `" "+word` preceded
// by `--` and last, so the real CLI parses it as the prompt. RED proof:
// drop claudeSeedMessage and the tail is `--` plus the bare word.
func TestSpawn_ReservedWordSeedReachesChildNeutralised(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("pty spawn tests are unix-only")
	}
	workdir := t.TempDir()
	const seed = "auth"
	const wantSeed = " " + seed
	p := newFakeInteractiveProvider(t, `printf '%s\n' "$@" > "$PWD/argv.txt"`)
	h, err := p.Spawn(context.Background(), agent.Spec{
		Prompt:      seed,
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	deadline := time.After(testlimit.Hang)
	for {
		select {
		case _, ok := <-h.Events():
			if !ok {
				goto exited
			}
		case <-deadline:
			t.Fatal("timed out waiting for fake claude exit")
		}
	}
exited:
	raw, err := os.ReadFile(filepath.Join(workdir, "argv.txt"))
	if err != nil {
		t.Fatalf("read echoed argv: %v", err)
	}
	text := strings.TrimSuffix(string(raw), "\n")
	if !strings.HasSuffix(text, "--\n"+wantSeed) {
		t.Fatalf("child argv does not end with -- plus the neutralised seed %q: %q", wantSeed, text)
	}
}

// newFakeInteractiveProvider builds a Provider whose binary is a fake-claude
// script, run under a real PTY by ptycli. Mirrors the PATH-shim technique in
// provider/harness/clijsonl's handle_test.go.
func newFakeInteractiveProvider(t *testing.T, script string) *Provider {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("pty spawn tests are unix-only")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-claude")
	if err := testexec.WriteFile(bin, []byte("#!/bin/bash\n"+script), 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if err := os.Chmod(bin, 0o755); err != nil { //nolint:gosec // test fixture needs exec bit
		t.Fatal(err)
	}
	p, err := New(Options{Binary: bin, LookPath: func(string) (string, error) { return bin, nil }})
	if err != nil {
		t.Fatalf("New(fake): %v", err)
	}
	return p
}

// TestInteractiveArgs_ToolPolicyMatchesHeadless is the regression guard for
// the defect this mapping fixes: Spec.AllowedTools/Spec.DisallowedTools used
// to be DROPPED on the interactive path, so a stamped session adapted cleanly
// on the headless lane and denied closed on the interactive lane even though
// the CLI honors the same --allowedTools/--disallowedTools flags in both
// spawn modes (proven on the live binary: the REPL's permission panel renders
// a stamped allow entry under Allow and a stamped deny entry under Deny).
// It asserts the two spawn modes agree by comparing against buildArgs' own
// output rather than a hard-coded string, so a future edit to the headless
// flag pair cannot silently re-open the divergence — mirroring
// TestInteractiveArgs_AutonomousMatchesHeadlessPermissionMode above.
func TestInteractiveArgs_ToolPolicyMatchesHeadless(t *testing.T) {
	t.Parallel()

	flagValueOf := func(argv []string, flag string) (string, bool) {
		i := slices.Index(argv, flag)
		if i < 0 || i+1 >= len(argv) {
			return "", false
		}
		return argv[i+1], true
	}

	t.Run("stamped lists", func(t *testing.T) {
		t.Parallel()
		spec := agent.Spec{Prompt: "ship it", AllowedTools: []string{"Read", "Bash(git:*)"}, DisallowedTools: []string{"Write"}}

		headless, _ := buildArgs(spec, "", "", "")
		wantAllow, ok := flagValueOf(headless, "--allowedTools")
		if !ok {
			t.Fatalf("headless buildArgs dropped --allowedTools: %q", headless)
		}
		wantDeny, ok := flagValueOf(headless, "--disallowedTools")
		if !ok {
			t.Fatalf("headless buildArgs dropped --disallowedTools: %q", headless)
		}

		got := interactiveArgs(spec)
		gotAllow, ok := flagValueOf(got, "--allowedTools")
		if !ok {
			t.Fatalf("interactiveArgs dropped --allowedTools for a stamped spec: %q", got)
		}
		gotDeny, ok := flagValueOf(got, "--disallowedTools")
		if !ok {
			t.Fatalf("interactiveArgs dropped --disallowedTools for a stamped spec: %q", got)
		}
		if gotAllow != wantAllow {
			t.Errorf("allowedTools divergence: interactive=%q headless=%q", gotAllow, wantAllow)
		}
		if gotDeny != wantDeny {
			t.Errorf("disallowedTools divergence: interactive=%q headless=%q", gotDeny, wantDeny)
		}
		if last := got[len(got)-1]; last != "ship it" {
			t.Errorf("prompt must stay last: %q", got)
		}
	})

	t.Run("unstamped", func(t *testing.T) {
		t.Parallel()
		spec := agent.Spec{Prompt: "ship it"}

		headless, _ := buildArgs(spec, "", "", "")
		if _, ok := flagValueOf(headless, "--allowedTools"); ok {
			t.Errorf("headless buildArgs emitted --allowedTools with nothing stamped: %q", headless)
		}
		if _, ok := flagValueOf(headless, "--disallowedTools"); ok {
			t.Errorf("headless buildArgs emitted --disallowedTools with nothing stamped: %q", headless)
		}
		got := interactiveArgs(spec)
		if _, ok := flagValueOf(got, "--allowedTools"); ok {
			t.Errorf("interactiveArgs emitted --allowedTools with nothing stamped: %q", got)
		}
		if _, ok := flagValueOf(got, "--disallowedTools"); ok {
			t.Errorf("interactiveArgs emitted --disallowedTools with nothing stamped: %q", got)
		}
	})

	t.Run("autonomous merges the Linear MCP block list on both lanes", func(t *testing.T) {
		t.Parallel()
		spec := agent.Spec{Prompt: "ship it", Autonomous: true, DisallowedTools: []string{"Write"}}

		headless, _ := buildArgs(spec, "", "", "")
		wantDeny, ok := flagValueOf(headless, "--disallowedTools")
		if !ok {
			t.Fatalf("headless buildArgs dropped --disallowedTools for an autonomous spec: %q", headless)
		}
		if !strings.Contains(wantDeny, "mcp__claude_ai_Linear__list_issues") {
			t.Fatalf("headless --disallowedTools missing the Linear MCP block list: %q", wantDeny)
		}

		gotDeny, ok := flagValueOf(interactiveArgs(spec), "--disallowedTools")
		if !ok {
			t.Fatalf("interactiveArgs dropped --disallowedTools for an autonomous spec")
		}
		if gotDeny != wantDeny {
			t.Errorf("disallowedTools divergence: interactive=%q headless=%q", gotDeny, wantDeny)
		}
	})

	t.Run("mcp tool names merge into allowedTools on both lanes", func(t *testing.T) {
		t.Parallel()
		spec := agent.Spec{Prompt: "ship it", AllowedTools: []string{"Read"}, MCPToolNames: []string{"mcp__tools__read"}}

		headless, _ := buildArgs(spec, "", "", "")
		wantAllow, ok := flagValueOf(headless, "--allowedTools")
		if !ok {
			t.Fatalf("headless buildArgs dropped --allowedTools for an MCP-name spec: %q", headless)
		}
		if !strings.Contains(wantAllow, "mcp__tools__read") {
			t.Fatalf("headless --allowedTools missing the MCP tool name: %q", wantAllow)
		}

		gotAllow, ok := flagValueOf(interactiveArgs(spec), "--allowedTools")
		if !ok {
			t.Fatalf("interactiveArgs dropped --allowedTools for an MCP-name spec")
		}
		if gotAllow != wantAllow {
			t.Errorf("allowedTools divergence: interactive=%q headless=%q", gotAllow, wantAllow)
		}
	})
}

// TestSpawn_Interactive_ToolPolicyReachesChildArgv is the load-bearing proof
// that a stamped Spec.AllowedTools/DisallowedTools list reaches the PTY
// child's argv: the fake binary echoes its own argv to a file, and the test
// asserts the --allowedTools/--disallowedTools flags blend in beside the
// session flags. RED proof: revert the allow/deny block in
// interactiveArgsWith and both flags vanish from the child's argv.
func TestSpawn_Interactive_ToolPolicyReachesChildArgv(t *testing.T) {
	t.Parallel()
	workdir := t.TempDir()
	p := newFakeInteractiveProvider(t, `echo "argv: $@" > "$PWD/argv.txt"`)

	h, err := p.Spawn(context.Background(), agent.Spec{
		Prompt:          "hello",
		Cwd:             workdir,
		Interactive:     &agent.InteractiveSpec{Cols: 80, Rows: 24},
		AllowedTools:    []string{"Read"},
		DisallowedTools: []string{"Bash"},
		MCPToolNames:    []string{"mcp__tools__read"},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	deadline := time.After(testlimit.Hang)
	for {
		select {
		case _, ok := <-h.Events():
			if !ok {
				goto exited
			}
		case <-deadline:
			t.Fatal("timed out waiting for fake Claude exit")
		}
	}
exited:
	body, err := os.ReadFile(filepath.Join(workdir, "argv.txt"))
	if err != nil {
		t.Fatalf("read echoed argv: %v", err)
	}
	argv := string(body)
	if !strings.Contains(argv, "--allowedTools") || !strings.Contains(argv, "Read") || !strings.Contains(argv, "mcp__tools__read") {
		t.Errorf("child argv missing the stamped allowed-tools list with the MCP tool name; got:\n%s", argv)
	}
	if !strings.Contains(argv, "--disallowedTools Bash") {
		t.Errorf("child argv missing the stamped disallowed-tools list; got:\n%s", argv)
	}
}

// TestSpawn_Interactive_RoutesThroughPTYNotHeadlessJSONL proves
// Spec.Interactive routes claude's Spawn through the ptycli path — not the
// headless clijsonl -p/--output-format stream-json path — end to end: the
// fake binary echoes its own argv (so a stray "-p" or "--output-format"
// would be visible) and the returned handle must satisfy
// agent.InteractiveCapable.
func TestSpawn_Interactive_RoutesThroughPTYNotHeadlessJSONL(t *testing.T) {
	t.Parallel()
	p := newFakeInteractiveProvider(t, `echo "argv: $@"`)

	h, err := p.Spawn(context.Background(), agent.Spec{
		Prompt:      "hello",
		Cwd:         t.TempDir(),
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	if _, ok := h.(agent.InteractiveCapable); !ok {
		t.Fatal("handle does not implement agent.InteractiveCapable")
	}

	deadline := time.After(testlimit.Hang)
	gotInit, gotResult := false, false
	for !gotResult {
		select {
		case ev, ok := <-h.Events():
			if !ok {
				t.Fatal("events channel closed before a terminal ResultEvent")
			}
			switch ev.(type) {
			case agent.InitEvent:
				gotInit = true
			case agent.ResultEvent:
				gotResult = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for events")
		}
	}
	if !gotInit {
		t.Error("never observed an InitEvent")
	}
}

func TestSpawn_Interactive_MCPConfigIsDeliveredAndCleanedOnChildExit(t *testing.T) {
	t.Parallel()
	workdir := t.TempDir()
	tokenPath := filepath.Join(workdir, "live-token")
	p := newFakeInteractiveProvider(t, `
set -e
while (($#)); do
  if [[ "$1" == "--mcp-config" ]]; then
    printf '%s' "$2" > "$PWD/mcp-path"
    cp "$2" "$PWD/mcp-seen.json"
    shift 2
    continue
  fi
  shift
done
`)
	h, err := p.Spawn(context.Background(), agent.Spec{
		Prompt: "hello",
		Cwd:    workdir,
		Env:    map[string]string{testMCPGatewayFileEnv: tokenPath},
		MCPServers: []agent.MCPServerConfig{{
			Name: "donmai-platform", Type: "http", URL: "https://example.com/api/mcp/session",
			Headers: map[string]string{"Authorization": "Bearer spawn-token"},
		}},
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	deadline := time.After(testlimit.Hang)
	for {
		select {
		case _, ok := <-h.Events():
			if !ok {
				goto exited
			}
		case <-deadline:
			t.Fatal("timed out waiting for fake Claude exit")
		}
	}

exited:
	pathBody, err := os.ReadFile(filepath.Join(workdir, "mcp-path"))
	if err != nil {
		t.Fatalf("read observed MCP path: %v", err)
	}
	if _, err := os.Stat(string(pathBody)); !os.IsNotExist(err) { //nolint:gosec // test-owned fake child emits its generated temp path
		t.Fatalf("per-session MCP config was not removed on child exit: %v", err)
	}
	seen, err := os.ReadFile(filepath.Join(workdir, "mcp-seen.json"))
	if err != nil {
		t.Fatalf("read copied MCP config: %v", err)
	}
	assertLiveGatewayConfig(t, seen, tokenPath)
}

// TestInteractiveHandle_ExposesSessionSidecarPath pins the claude
// interactive leg of the typed context notice: the spawned handle reports
// the session's own sidecar path through the runner's session-scoped seam,
// so the watcher polls this session's file — never a process-wide
// variable. A handle without a channel reports none and runs without
// context notices.
func TestInteractiveHandle_ExposesSessionSidecarPath(t *testing.T) {
	hook := newTestStopHookChannel(t)
	h := &interactiveHandle{notices: hook}
	got := h.ContextUsageSidecarPath()
	if got == "" {
		t.Fatal("sidecar path is empty for a session with a channel")
	}
	if got != hook.sidecarPath() {
		t.Fatalf("sidecar path = %q, want the session channel's %q", got, hook.sidecarPath())
	}
	bare := &interactiveHandle{}
	if path := bare.ContextUsageSidecarPath(); path != "" {
		t.Fatalf("channel-less handle reported %q, want empty", path)
	}
	var nilHandle *interactiveHandle
	if path := nilHandle.ContextUsageSidecarPath(); path != "" {
		t.Fatalf("nil handle reported %q, want empty", path)
	}
	// The seam assertion: the runner resolves through this interface.
	var _ agent.ContextUsageSourcer = h
}

// TestInteractiveArgs_BypassGrantAllowsOperatorBypass pins that an interactive
// session granted toolApproval "bypass" starts with the flag that lets the
// operator enter bypassPermissions, without starting in that mode, and that
// any narrower grant or a missing section leaves the flag off.
func TestInteractiveArgs_BypassGrantAllowsOperatorBypass(t *testing.T) {
	t.Parallel()

	const allow = "--allow-dangerously-skip-permissions"
	grant := func(level agent.ExecutionSecurityLevel) *agent.ExecutionSecurity {
		return &agent.ExecutionSecurity{Version: 1, Levels: agent.ExecutionSecurityLevels{ToolApproval: level}}
	}

	cases := []struct {
		name      string
		spec      agent.Spec
		wantAllow bool
	}{
		{"bypass grant", agent.Spec{Prompt: "hi", ExecutionSecurity: grant(agent.ToolApprovalBypass)}, true},
		{"deny-list grant", agent.Spec{Prompt: "hi", ExecutionSecurity: grant(agent.ToolApprovalDenyList)}, false},
		{"allow-list grant", agent.Spec{Prompt: "hi", ExecutionSecurity: grant(agent.ToolApprovalAllowList)}, false},
		{"no section", agent.Spec{Prompt: "hi"}, false},
		{"autonomous bypass", agent.Spec{Prompt: "hi", Autonomous: true, ExecutionSecurity: grant(agent.ToolApprovalBypass)}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := interactiveArgs(tc.spec)
			if slices.Contains(got, allow) != tc.wantAllow {
				t.Fatalf("%s present = %v, want %v: %q", allow, !tc.wantAllow, tc.wantAllow, got)
			}
			if !tc.spec.Autonomous && slices.Contains(got, "--permission-mode") {
				t.Errorf("non-autonomous session must start in the CLI default mode, got %q", got)
			}
		})
	}
}

// TestInteractiveArgs_StartInBypass pins that a human-controlled session
// asking to start in bypass launches with --permission-mode
// bypassPermissions only under a toolApproval "bypass" stamp, keeps the
// operator's --allow-dangerously-skip-permissions escape hatch, and that
// every other spec renders exactly as it did before the field existed.
func TestInteractiveArgs_StartInBypass(t *testing.T) {
	t.Parallel()

	const allow = "--allow-dangerously-skip-permissions"
	grant := func(level agent.ExecutionSecurityLevel) *agent.ExecutionSecurity {
		return &agent.ExecutionSecurity{Version: 1, Levels: agent.ExecutionSecurityLevels{ToolApproval: level}}
	}
	cases := []struct {
		name string
		spec agent.Spec
		want []string
	}{
		{
			name: "bypass stamp and request start in bypass",
			spec: agent.Spec{Prompt: "hi", StartInBypass: true, ExecutionSecurity: grant(agent.ToolApprovalBypass)},
			want: []string{allow, "--permission-mode", "bypassPermissions", "--", "hi"},
		},
		{
			name: "bypass stamp without request keeps the CLI default mode",
			spec: agent.Spec{Prompt: "hi", ExecutionSecurity: grant(agent.ToolApprovalBypass)},
			want: []string{allow, "--", "hi"},
		},
		{
			name: "deny-list stamp ignores the request",
			spec: agent.Spec{Prompt: "hi", StartInBypass: true, ExecutionSecurity: grant(agent.ToolApprovalDenyList)},
			want: []string{"--", "hi"},
		},
		{
			name: "human-approval stamp ignores the request",
			spec: agent.Spec{Prompt: "hi", StartInBypass: true, ExecutionSecurity: grant(agent.ToolApprovalHumanApprovalForWrites)},
			want: []string{"--", "hi"},
		},
		{
			name: "no section ignores the request",
			spec: agent.Spec{Prompt: "hi", StartInBypass: true},
			want: []string{"--", "hi"},
		},
		{
			name: "autonomous session is already bypass and adds nothing",
			spec: agent.Spec{Prompt: "hi", Autonomous: true, StartInBypass: true, ExecutionSecurity: grant(agent.ToolApprovalBypass)},
			want: []string{"--permission-mode", "bypassPermissions", "--disallowedTools", strings.Join(dedupAndSort(append([]string(nil), linearMCPDisallowList...)), ","), "--", "hi"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := interactiveArgs(tc.spec)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("interactiveArgs = %q, want %q", got, tc.want)
			}
		})
	}
}
