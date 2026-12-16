package codex

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
)

// newHeadlessLiveTestProvider builds a headless provider whose app-server has
// not started yet, so the protected MCP store can still be pinned at spawn.
func newHeadlessLiveTestProvider(t *testing.T, root string, configure func(*fakeServer)) (*Provider, *fakeServer) {
	t.Helper()
	fs, stdinW, stdoutR := newFakeServer()
	if configure != nil {
		configure(fs)
	}
	go fs.run(t, "thread-live")
	p, err := New(Options{
		skipProcess: true, stdinOverride: stdinW, stdoutOverride: stdoutR,
		verifyMCPReadback: true, configTempDir: root,
	})
	if err != nil {
		fs.close()
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		_ = p.Shutdown(context.Background())
		fs.close()
	})
	return p, fs
}

// gatewayEntriesWritten returns the platform gateway entry of every
// non-empty config/batchWrite the fake app-server received, in order.
func gatewayEntriesWritten(t *testing.T, fs *fakeServer) []map[string]any {
	t.Helper()
	fs.mu.Lock()
	writes := append([]string(nil), fs.mcpWrites...)
	fs.mu.Unlock()
	var out []map[string]any
	for _, write := range writes {
		var params struct {
			Edits []struct {
				Value map[string]map[string]any `json:"value"`
			} `json:"edits"`
		}
		if err := json.Unmarshal([]byte(write), &params); err != nil || len(params.Edits) != 1 {
			t.Fatalf("unexpected batchWrite %s: %v", write, err)
		}
		if entry, ok := params.Edits[0].Value["donmai-platform"]; ok {
			out = append(out, entry)
		}
	}
	return out
}

func gatewayEntryAuthorization(entry map[string]any) string {
	headers, _ := entry["http_headers"].(map[string]any)
	auth, _ := headers["Authorization"].(string)
	return auth
}

func waitForFileGone(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s still exists after the session released its MCP config", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestHeadlessLiveGatewayHeader pins that a headless Codex session uses the
// live http_headers_helper only when the app-server's config/read readback
// keeps it, and otherwise keeps the static Authorization header without
// poisoning the provider.
func TestHeadlessLiveGatewayHeader(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell helper")
	}
	tests := []struct {
		name          string
		configure     func(*fakeServer)
		withTokenFile bool
		wantLive      bool
		wantWrites    int
	}{
		{"codex keeps the helper", nil, true, true, 1},
		{"readback drops the helper", func(fs *fakeServer) { fs.dropReadbackMCPField = "http_headers_helper" }, true, false, 2},
		{"batchWrite rejects the helper", func(fs *fakeServer) { fs.rejectBatchWriteContaining = "http_headers_helper" }, true, false, 2},
		{"no token file", nil, false, false, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			tokenFile := filepath.Join(t.TempDir(), "mcp-token")
			p, fs := newHeadlessLiveTestProvider(t, root, tc.configure)
			release := fs.holdTurnCompletion(t)
			spec := agent.Spec{Prompt: "use the gateway", Cwd: t.TempDir(), MCPServers: liveGatewayFixtureServers()}
			if tc.withTokenFile {
				spec.Env = map[string]string{mcpGatewayTokenFileEnv: tokenFile}
			}
			h, err := p.Spawn(t.Context(), spec)
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			fallback := filepath.Join(p.config.home, codexMCPGatewayFallbackFile)

			if got := p.KeptLiveMCPGatewayBearer(tokenFile); got != tc.wantLive {
				t.Fatalf("KeptLiveMCPGatewayBearer = %v, want %v", got, tc.wantLive)
			}
			entries := gatewayEntriesWritten(t, fs)
			if len(entries) != tc.wantWrites {
				t.Fatalf("gateway writes = %d, want %d: %v", len(entries), tc.wantWrites, entries)
			}
			final := entries[len(entries)-1]
			helper, hasHelper := final["http_headers_helper"].(string)
			if !tc.wantLive {
				if hasHelper || gatewayEntryAuthorization(final) != "Bearer "+liveGatewayLaunchBearer {
					t.Fatalf("static fallback entry = %v", final)
				}
				if _, err := os.Stat(fallback); !os.IsNotExist(err) {
					t.Fatalf("fallback bearer exists for a static session: err=%v", err)
				}
				release()
				_ = drainEvents(t, h.Events(), 5*time.Second)
				return
			}

			if !hasHelper || gatewayEntryAuthorization(final) != "" || strings.Contains(helper, liveGatewayLaunchBearer) {
				t.Fatalf("live entry = %v", final)
			}
			info, err := os.Stat(fallback)
			if err != nil {
				t.Fatalf("fallback bearer: %v", err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("fallback mode = %04o, want 0600", info.Mode().Perm())
			}
			steps := []struct {
				name  string
				write func() error
				want  string
			}{
				{"no live file uses the launch bearer", func() error { return nil }, liveGatewayLaunchBearer},
				{"refreshed token file", func() error { return os.WriteFile(tokenFile, []byte("refreshed-1\n"), 0o600) }, "refreshed-1"},
				{"atomic rewrite", func() error {
					next := tokenFile + ".next"
					if err := os.WriteFile(next, []byte("refreshed-2"), 0o600); err != nil {
						return err
					}
					return os.Rename(next, tokenFile)
				}, "refreshed-2"},
				{"emptied token file uses the launch bearer", func() error { return os.WriteFile(tokenFile, nil, 0o600) }, liveGatewayLaunchBearer},
			}
			for _, step := range steps {
				if err := step.write(); err != nil {
					t.Fatalf("%s: %v", step.name, err)
				}
				var got map[string]string
				if err := json.Unmarshal([]byte(runGatewayHelper(t, helper)), &got); err != nil {
					t.Fatalf("%s: %v", step.name, err)
				}
				if got["Authorization"] != "Bearer "+step.want {
					t.Fatalf("%s: Authorization = %q, want Bearer %s", step.name, got["Authorization"], step.want)
				}
			}

			release()
			_ = drainEvents(t, h.Events(), 5*time.Second)
			waitForFileGone(t, fallback)
		})
	}
}

// TestSweepOrphans_ReclaimsHeadlessGatewayFallbackBearer pins that a crashed
// headless app-server home never keeps the fallback bearer its live gateway
// header wrote.
func TestSweepOrphans_ReclaimsHeadlessGatewayFallbackBearer(t *testing.T) {
	requireManifestVerification(t)
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell helper")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, fs := newHeadlessLiveTestProvider(t, root, nil)
	release := fs.holdTurnCompletion(t)
	tokenFile := filepath.Join(t.TempDir(), "mcp-token")
	var h agent.Handle
	h, err = p.Spawn(t.Context(), agent.Spec{
		Prompt: "use the gateway", Cwd: t.TempDir(), MCPServers: liveGatewayFixtureServers(),
		Env: map[string]string{mcpGatewayTokenFileEnv: tokenFile},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() {
		release()
		_ = drainEvents(t, h.Events(), 5*time.Second)
	})
	if !p.KeptLiveMCPGatewayBearer(tokenFile) {
		t.Fatal("headless session did not keep the live helper")
	}
	home := p.config.home
	fallback := filepath.Join(home, codexMCPGatewayFallbackFile)
	if _, err := os.Stat(fallback); err != nil {
		t.Fatalf("fallback bearer: %v", err)
	}
	if !strings.HasPrefix(filepath.Base(home), codexHomePrefix) || filepath.Dir(home) != root {
		t.Fatalf("headless home %s is outside the sweep root %s", home, root)
	}
	// Model a crash: the owning process is gone and the home has aged.
	persistDonmaiOwnerManifest(home, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	ageTree(t, home, time.Now(), 24*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour})
	if _, err := os.Stat(fallback); !os.IsNotExist(err) {
		t.Fatalf("fallback bearer survived the sweep: err=%v report=%+v", err, report)
	}
}
