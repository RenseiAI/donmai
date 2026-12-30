package clijsonl

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestResumeArgv_Limits: the session's own limits ride a --resume turn beside
// the other pairs; any other value or shape vetoes the whole fragment.
func TestResumeArgv_Limits(t *testing.T) {
	t.Parallel()
	const file = "/tmp/donmai-claude-mcp-1.json"
	plugin := []string{"--plugin-dir", "/tmp/donmai-skills-1"}
	tools := []string{"--max-turns", "7", "--allowedTools", "Read,Edit", "--disallowedTools", "Bash"}
	session := []string{
		"--add-dir", "/w/a", "--add-dir", "/w/b", "--plugin-dir", "/tmp/donmai-skills-1", "--model", "sonnet",
		"--max-turns", "7", "--effort", "high", "--append-system-prompt", "- never push\n- be brief",
	}
	mcp := func(value string) []string { return []string{"--mcp-config", value, "--strict-mcp-config"} }
	for _, tc := range []struct {
		name        string
		extra, want []string
	}{
		{"empty configuration", mcp(EmptyMCPConfig), mcp(EmptyMCPConfig)},
		{"session file", mcp(file), mcp(file)},
		{"tool limits", tools, tools},
		{"everything", slices.Concat(plugin, tools, mcp(file)), slices.Concat(plugin, tools, mcp(file))},
		{"in another order", slices.Concat(mcp(file), tools, plugin), slices.Concat(plugin, tools, mcp(file))},
		{"whole session", slices.Concat(session, mcp(file)), slices.Concat(session, mcp(file))},
		{"model twice", slices.Concat([]string{"--model", "opus"}, session), nil},
		{"model is a flag", []string{"--model", "--verbose"}, nil},
		{"directory is a flag", []string{"--add-dir", "--verbose"}, nil},
		{"unknown effort", []string{"--effort", "minimal"}, nil},
		{"empty instructions", []string{"--append-system-prompt", ""}, nil},
		{"foreign file", mcp("/repo/.mcp.json"), nil},
		{"relative file", mcp("donmai-claude-mcp-1.json"), nil},
		{"unclean file", mcp("/tmp/x/../donmai-claude-mcp-1.json"), nil},
		{"inline servers", mcp(`{"mcpServers":{"x":{"command":"x"}}}`), nil},
		{"not strict", []string{"--mcp-config", file}, nil},
		{"another flag instead of strict", []string{"--mcp-config", file, "--verbose"}, nil},
		{"strict apart", slices.Concat([]string{"--mcp-config", file}, tools, []string{"--strict-mcp-config"}), nil},
		{"strict alone", []string{"--strict-mcp-config"}, nil},
		{"configuration twice", slices.Concat(mcp(file), mcp(file)), nil},
		{"tool list twice", slices.Concat(tools[2:4], tools), nil},
		{"tool list is a flag", []string{"--disallowedTools", "--model"}, nil},
		{"tool list is empty", []string{"--allowedTools", ""}, nil},
		{"no turn cap", []string{"--max-turns", "0"}, nil},
		{"foreign pair", slices.Concat([]string{"--agent", "x"}, tools), nil},
	} {
		argv, _ := resumeArgv("sess-1", "follow up", tc.extra)
		base, _ := resumeArgv("sess-1", "follow up", nil)
		want := slices.Insert(slices.Clone(base), len(base)-2, tc.want...)
		if !slices.Equal(argv, want) {
			t.Errorf("%s: argv = %q, want %q", tc.name, argv, want)
		}
	}
}

// TestInject_RefusesATurnWithoutItsLimits: when the arguments to repeat are
// vetoed, the turn does not start without them.
func TestInject_RefusesATurnWithoutItsLimits(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "started")
	h := &Handle{resumeExtraArgs: []string{"--disallowedTools", ""}}
	h.binary = filepath.Join(filepath.Dir(marker), "cli")
	if err := os.WriteFile(h.binary, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o700); err != nil { //nolint:gosec // an executable fixture
		t.Fatal(err)
	}
	sid := "sess-1"
	h.sessionID.Store(&sid)
	if err := h.Inject(t.Context(), "follow up"); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("Inject = %v, want a refusal", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the follow-up process started (stat: %v)", err)
	}
}
