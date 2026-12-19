package afclient

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRepoKeeperYAML_RoundTrip proves the repoKeeper.* settings travel from
// daemon.yaml through ReadDaemonYAML into the struct and back through
// WriteDaemonYAML with no loss.
func TestRepoKeeperYAML_RoundTrip(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.yaml")
	original := "machine:\n    id: keeper-test\n" +
		"capacity:\n    maxConcurrentSessions: 2\n" +
		"repoKeeper:\n    enabled: true\n    maxDiskGb: 5\n    fetchIntervalSeconds: 45\n    authorizationWindowSeconds: 120\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cfg, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatalf("ReadDaemonYAML: %v", err)
	}
	if cfg.RepoKeeper.Enabled == nil || !*cfg.RepoKeeper.Enabled || cfg.RepoKeeper.MaxDiskGb != 5 ||
		cfg.RepoKeeper.FetchIntervalSeconds != 45 || cfg.RepoKeeper.AuthorizationWindowSeconds != 120 {
		t.Fatalf("repoKeeper = %+v, want the seeded values", cfg.RepoKeeper)
	}
	if err := WriteDaemonYAML(path, cfg); err != nil {
		t.Fatalf("WriteDaemonYAML: %v", err)
	}
	reloaded, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatalf("ReadDaemonYAML(reload): %v", err)
	}
	if reloaded.RepoKeeper.Enabled == nil || *reloaded.RepoKeeper.Enabled != *cfg.RepoKeeper.Enabled ||
		reloaded.RepoKeeper.MaxDiskGb != cfg.RepoKeeper.MaxDiskGb ||
		reloaded.RepoKeeper.FetchIntervalSeconds != cfg.RepoKeeper.FetchIntervalSeconds ||
		reloaded.RepoKeeper.AuthorizationWindowSeconds != cfg.RepoKeeper.AuthorizationWindowSeconds {
		t.Errorf("reload repoKeeper = %+v, want %+v", reloaded.RepoKeeper, cfg.RepoKeeper)
	}
}

// TestRepoKeeperYAML_DefaultAndExplicitFalseSurvivesRewrite proves that an
// omitted repoKeeper block defaults to enabled, while an explicit
// enabled: false disables it and survives WriteDaemonYAML rewrites.
func TestRepoKeeperYAML_DefaultAndExplicitFalseSurvivesRewrite(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		yaml        string
		wantEnabled bool
		wantNil     bool
	}{
		{
			name:        "unset defaults to enabled",
			yaml:        "machine:\n    id: keeper-default\ncapacity:\n    maxConcurrentSessions: 2\n",
			wantEnabled: true,
			wantNil:     true,
		},
		{
			name:        "explicit false disables and survives rewrite",
			yaml:        "machine:\n    id: keeper-off\ncapacity:\n    maxConcurrentSessions: 2\nrepoKeeper:\n    enabled: false\n",
			wantEnabled: false,
			wantNil:     false,
		},
		{
			name:        "explicit true enables and survives rewrite",
			yaml:        "machine:\n    id: keeper-on\ncapacity:\n    maxConcurrentSessions: 2\nrepoKeeper:\n    enabled: true\n",
			wantEnabled: true,
			wantNil:     false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0o600); err != nil {
				t.Fatalf("seed: %v", err)
			}
			cfg, err := ReadDaemonYAML(path)
			if err != nil {
				t.Fatalf("ReadDaemonYAML: %v", err)
			}
			if cfg.RepoKeeper.IsEnabled() != tc.wantEnabled {
				t.Fatalf("IsEnabled() = %v, want %v", cfg.RepoKeeper.IsEnabled(), tc.wantEnabled)
			}
			if (cfg.RepoKeeper.Enabled == nil) != tc.wantNil {
				t.Fatalf("Enabled == nil is %v, want %v", cfg.RepoKeeper.Enabled == nil, tc.wantNil)
			}
			if err := WriteDaemonYAML(path, cfg); err != nil {
				t.Fatalf("WriteDaemonYAML: %v", err)
			}
			reloaded, err := ReadDaemonYAML(path)
			if err != nil {
				t.Fatalf("ReadDaemonYAML(reload): %v", err)
			}
			if reloaded.RepoKeeper.IsEnabled() != tc.wantEnabled {
				t.Fatalf("reloaded IsEnabled() = %v, want %v", reloaded.RepoKeeper.IsEnabled(), tc.wantEnabled)
			}
			if (reloaded.RepoKeeper.Enabled == nil) != tc.wantNil {
				t.Fatalf("reloaded Enabled == nil is %v, want %v", reloaded.RepoKeeper.Enabled == nil, tc.wantNil)
			}
		})
	}
}

// TestWriteDaemonYAMLWithCapacity_KeepsRetiredKeyStripped proves the rebase
// resolution keeps both halves: a legacy file carrying the retired
// per-repository clone override loses that key on write while the keeper
// overlay still lands. Guards the merge of the keeper overlay with the
// retired-key scrub in mergeDaemonYAML.
func TestWriteDaemonYAMLWithCapacity_KeepsRetiredKeyStripped(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.yaml")
	legacy := "projects:\n- id: foo-bar\n  repository: github.com/foo/bar\n  cloneStrategy: full\ncapacity:\n    maxConcurrentSessions: 2\n"
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cfg, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatalf("ReadDaemonYAML: %v", err)
	}
	if err := WriteDaemonYAMLWithCapacity(path, cfg, "repoKeeper.maxDiskGb", 5); err != nil {
		t.Fatalf("WriteDaemonYAMLWithCapacity: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reread: %v", err)
	}
	if strings.Contains(string(data), "cloneStrategy") {
		t.Errorf("retired clone override survived the write:\n%s", data)
	}
	reloaded, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatalf("ReadDaemonYAML(reload): %v", err)
	}
	if reloaded.RepoKeeper.MaxDiskGb != 5 {
		t.Errorf("repoKeeper.maxDiskGb = %d, want 5", reloaded.RepoKeeper.MaxDiskGb)
	}
	if reloaded.Capacity.MaxConcurrentSessions != 2 {
		t.Errorf("capacity.maxConcurrentSessions = %d, want 2 (undisturbed)", reloaded.Capacity.MaxConcurrentSessions)
	}
}

// TestWriteDaemonYAMLWithCapacity_RepoKeeperKeys drives the production
// WriteDaemonYAMLWithCapacity entry point for each repoKeeper.* key and
// proves the value lands in the repoKeeper block without disturbing the
// capacity block.
func TestWriteDaemonYAMLWithCapacity_RepoKeeperKeys(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		key   string
		value int
	}{
		{"repoKeeper.enabled", 0},
		{"repoKeeper.enabled", 1},
		{"repoKeeper.maxDiskGb", 5},
		{"repoKeeper.fetchIntervalSeconds", 45},
		{"repoKeeper.authorizationWindowSeconds", 120},
	} {
		t.Run(tc.key, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "daemon.yaml")
			if err := os.WriteFile(path, []byte("capacity:\n    maxConcurrentSessions: 2\n"), 0o600); err != nil {
				t.Fatalf("seed: %v", err)
			}
			cfg, err := ReadDaemonYAML(path)
			if err != nil {
				t.Fatalf("ReadDaemonYAML: %v", err)
			}
			if err := WriteDaemonYAMLWithCapacity(path, cfg, tc.key, tc.value); err != nil {
				t.Fatalf("WriteDaemonYAMLWithCapacity: %v", err)
			}
			reloaded, err := ReadDaemonYAML(path)
			if err != nil {
				t.Fatalf("ReadDaemonYAML(reload): %v", err)
			}
			if reloaded.Capacity.MaxConcurrentSessions != 2 {
				t.Errorf("capacity.maxConcurrentSessions = %d, want 2 (undisturbed)", reloaded.Capacity.MaxConcurrentSessions)
			}
			var got int64
			switch tc.key {
			case "repoKeeper.enabled":
				want := tc.value != 0
				if reloaded.RepoKeeper.Enabled == nil || *reloaded.RepoKeeper.Enabled != want {
					t.Errorf("repoKeeper.enabled = %v, want explicit %v", reloaded.RepoKeeper.Enabled, want)
				}
				return
			case "repoKeeper.maxDiskGb":
				got = reloaded.RepoKeeper.MaxDiskGb
			case "repoKeeper.fetchIntervalSeconds":
				got = reloaded.RepoKeeper.FetchIntervalSeconds
			case "repoKeeper.authorizationWindowSeconds":
				got = reloaded.RepoKeeper.AuthorizationWindowSeconds
			}
			if got != int64(tc.value) {
				t.Errorf("%s = %d, want %d", tc.key, got, tc.value)
			}
		})
	}
}
