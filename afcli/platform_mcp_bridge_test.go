package afcli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
	"github.com/RenseiAI/donmai/provider/harness/antigravity"
	"github.com/RenseiAI/donmai/provider/harness/codex"
	"github.com/RenseiAI/donmai/runner"
)

func TestPlatformMCPBridge_WiredToAgentRunAndDaemonProviderView(t *testing.T) {
	called := false
	bridge := func(qw runner.QueuedWork, p agent.Provider, _ agent.PromptSessionMode) (agent.MCPServerConfig, bool) {
		if p == nil {
			return agent.MCPServerConfig{}, false
		}
		hp, ok := p.(agent.HarnessProvider)
		if p.Name() != agent.ProviderAntigravity && (!ok || hp.Manifest().Name != agent.HarnessAntigravity) {
			return agent.MCPServerConfig{}, false
		}
		called = true
		return agent.MCPServerConfig{
			Name:    "platform-bridge",
			Type:    "stdio",
			Command: "/usr/local/bin/platform-bridge",
			Args:    []string{"mcp", "bridge", "--session", qw.SessionID},
		}, true
	}

	opts := agentRunOptions(Config{PlatformMCPBridge: bridge}, "embedder")
	var child runner.Options
	applyAgentRunCapabilityOptions(&child, opts)
	if child.PlatformMCPBridge == nil {
		t.Fatal("applyAgentRunCapabilityOptions dropped PlatformMCPBridge")
	}
	codexBin := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(codexBin, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatalf("write stub codex binary: %v", err)
	}
	if err := os.Chmod(codexBin, 0o700); err != nil { //nolint:gosec // executable stub in t.TempDir()
		t.Fatalf("chmod stub codex binary: %v", err)
	}
	codexProv, err := codex.New(codex.Options{CodexBin: codexBin})
	if err != nil {
		t.Fatalf("codex.New: %v", err)
	}
	if _, ok := child.PlatformMCPBridge(runner.QueuedWork{}, codexProv, agent.PromptModeHumanControlled); ok {
		t.Fatal("bridge hook must return false for Codex provider")
	}
	if called {
		t.Fatal("bridge hook must not activate for Codex provider")
	}
	agyBin := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(agyBin, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatalf("write stub agy binary: %v", err)
	}
	if err := os.Chmod(agyBin, 0o700); err != nil { //nolint:gosec // executable stub in t.TempDir()
		t.Fatalf("chmod stub agy binary: %v", err)
	}
	agyProv, err := antigravity.New(antigravity.Options{
		ClientInfo: acp.Implementation{Name: "test-host", Version: "1.0.0"},
		BinaryPath: agyBin,
	})
	if err != nil {
		t.Fatalf("antigravity.New: %v", err)
	}
	var qw runner.QueuedWork
	qw.SessionID = "sess-1"
	cfg, ok := child.PlatformMCPBridge(qw, agyProv, agent.PromptModeAutonomous)
	if !ok || !called || cfg.Type != "stdio" || cfg.Command != "/usr/local/bin/platform-bridge" {
		t.Fatalf("unexpected bridged config: ok=%v called=%v cfg=%+v", ok, called, cfg)
	}

	view, err := daemonProviderView(Config{PlatformMCPBridge: bridge}, quietLogger())
	if err != nil {
		t.Fatalf("daemonProviderView with PlatformMCPBridge: %v", err)
	}
	if view == nil {
		t.Fatal("daemonProviderView returned nil")
	}
}
