package antigravity

// Invariants for the integration rules that tool policy answers, the
// sandbox switch and context delivery touch, in the style of
// compliance_test.go.

import (
	"context"
	"io/fs"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/harnessstate"
)

// Rule 9: the bypass flag never switches the deny baseline off, and the
// deny baseline holds at every level the adapter renders.

func TestRule9_DenyBaselineHoldsAtEveryLevel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		security *agent.ExecutionSecurity
	}{
		{"no section", nil},
		{"bypass", bypassSecurity()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			spec := f.spec("", askPrompt(t, execCall("git push --force origin main")))
			spec.ExecutionSecurity = tc.security
			spec.DisallowedTools = []string{"Bash(git push --force:*)"}
			if args := launchArgs("/s/agy-acp.log", spec); slices.Contains(args, flagDangerouslySkipPermits) {
				t.Fatalf("launchArgs = %v: the bypass flag with a deny entry", args)
			}
			if got := sessionMessage(t, f, spec); got != "permission: reject-once" {
				t.Fatalf("a call matching the deny baseline was answered %q", got)
			}
		})
	}
}

func TestRule9_BypassFlagNeverBelowBypassOrWithEntries(t *testing.T) {
	t.Parallel()
	for _, level := range agent.ExecutionSecurityLadder(agent.ExecutionSecurityToolApproval) {
		for _, entries := range []bool{false, true} {
			security := bypassSecurity()
			security.Levels.ToolApproval = level
			spec := agent.Spec{ExecutionSecurity: security}
			if entries {
				spec.PermissionConfig = &agent.PermissionConfig{DefaultDecision: "deny"}
			}
			want := level == agent.ToolApprovalBypass && !entries
			if got := slices.Contains(launchArgs("/s/agy-acp.log", spec), flagDangerouslySkipPermits); got != want {
				t.Errorf("level %s, entries %v: bypass flag %v, want %v", level, entries, got, want)
			}
		}
	}
}

// TestRule9_AskIsNeverAllowed: nobody attends a Headless session, so a
// request the policy would ask a person about is refused.
func TestRule9_AskIsNeverAllowed(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	spec := f.spec("", askPrompt(t, execCall("go test ./...")))
	spec.ExecutionSecurity = bypassSecurity()
	spec.PermissionConfig = &agent.PermissionConfig{DefaultDecision: "prompt"}
	if got := sessionMessage(t, f, spec); got != "permission: reject-once" {
		t.Fatalf("an ask was answered %q", got)
	}
}

// TestRule9_SandboxMeetsNoLevel: the sandbox flag is passed only where the
// session asks for confinement, and the manifest declares no level above
// index 0 for it to meet.
func TestRule9_SandboxMeetsNoLevel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		enabled bool
		level   agent.SandboxLevel
		want    bool
	}{
		{false, "", false},
		{true, "", true},
		{true, agent.SandboxReadOnly, true},
		{true, agent.SandboxWorkspaceWrite, true},
		{true, agent.SandboxFullAccess, false},
	} {
		spec := agent.Spec{SandboxEnabled: tc.enabled, SandboxLevel: tc.level}
		if got := slices.Contains(launchArgs("/s/agy-acp.log", spec), flagSandbox); got != tc.want {
			t.Errorf("sandbox %v/%q: flag %v, want %v", tc.enabled, tc.level, got, tc.want)
		}
	}
	p := &Provider{}
	if levels := p.Manifest().ExecutionSecurity.Levels; len(levels) != 0 {
		t.Fatalf("the manifest declares levels %+v; none is proven", levels)
	}
}

// Rule 3: nothing is written into the session's checkout but the program's
// log, and the adapter has no file-system write beyond that directory.

func TestRule3_NoWorkspaceRuleFileWritten(t *testing.T) {
	t.Parallel()
	typ := reflect.TypeOf((*fileSystem)(nil)).Elem()
	for i := range typ.NumMethod() {
		name := typ.Method(i).Name
		for _, write := range []string{"Write", "Create", "Rename", "Remove", "Chmod", "Symlink", "Link"} {
			if strings.HasPrefix(name, write) {
				t.Errorf("fileSystem.%s can write", name)
			}
		}
	}
	f := newFixture(t, nil)
	spec := f.spec("append", "hello")
	spec.ExecutionSecurity = bypassSecurity()
	spec.SystemPromptAppend = "Follow the house rules."
	spec.MCPServers = []agent.MCPServerConfig{{Name: "code", Command: "/usr/bin/true"}}
	evs := drain(t, f.spawn(spec))
	if term := terminalOf(t, evs); !term.Success {
		t.Fatalf("terminal = %+v", term)
	}
	if r := renderingOf(t, evs)[ChannelWorkspaceRuleFile]; r.Status != ChannelUnsupported {
		t.Fatalf("workspace rule file = %+v, want unsupported", r)
	}
	logFile := filepath.Join(harnessstate.RunnerStateDir, LogFileName)
	err := filepath.WalkDir(f.cwd, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(f.cwd, path)
		if d.IsDir() || rel == logFile {
			return nil
		}
		t.Errorf("%s was written into the checkout", rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Rule 2: the protocol's append is used only when the program advertises
// it, and no undocumented extension field is sent.

func TestRule2_AppendOnlyWhenAdvertised(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	spec := f.spec("", "hello")
	spec.SystemPromptAppend = "Follow the house rules."
	h, err := f.provider.Spawn(context.Background(), spec)
	if err == nil {
		_ = h.Stop(context.Background())
		t.Fatal("spawned with appended instructions the program did not advertise")
	}
	sent := string(f.readReport().NewSession)
	if strings.Contains(sent, "systemPrompt") || strings.Contains(sent, "_meta") {
		t.Fatalf("session/new carried %s", sent)
	}
}
