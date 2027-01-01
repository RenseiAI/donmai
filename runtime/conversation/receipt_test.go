package conversation

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNormalizeHarness(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want string
	}{
		{in: "claude", want: HarnessClaude},
		{in: "CLAUDE", want: HarnessClaude},
		{in: " claude ", want: HarnessClaude},
		{in: "claude-code", want: HarnessClaude},
		{in: "Claude-Code", want: HarnessClaude},
		{in: "codex", want: HarnessCodex},
		{in: "CODEX", want: HarnessCodex},
		{in: " pi ", want: "pi"},
		{in: "", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			t.Parallel()
			if got := NormalizeHarness(tc.in); got != tc.want {
				t.Fatalf("NormalizeHarness(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestLaunchReceiptRoundTrip(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 12, 30, 0, 0, time.UTC)
	days := 14

	tests := []struct {
		name        string
		in          LaunchReceipt
		wantHarness string
		wantProjDir string
	}{
		{
			name: "claude alias normalized and project dir derived from cwd",
			in: LaunchReceipt{
				LaunchCredentialVersion: LaunchCredentialVersion,
				SessionID:               "sess-claude-1",
				PredecessorSessionID:    "sess-claude-0",
				OrganizationID:          "org-alpha",
				Harness:                 "claude",
				Credential:              Credential{Kind: CredentialKindHostLogin, Fingerprint: "0123456789abcdef0123456789abcdef"},
				Cwd:                     "/tmp/worktrees/sess-claude-1",
				Branch:                  "feat/alpha",
				Locator:                 LaunchLocator{ClaudeConfigDir: "/tmp/claude-cfg"},
				LaunchedAt:              now,
				RetentionDays:           &days,
			},
			wantHarness: HarnessClaude,
			wantProjDir: ClaudeProjectDirName("/tmp/worktrees/sess-claude-1"),
		},
		{
			name: "codex receipt preserves org, credential, cwd, branch and codex home",
			in: LaunchReceipt{
				LaunchCredentialVersion: LaunchCredentialVersion,
				Version:                 LaunchReceiptVersion,
				SessionID:               "sess-codex-1",
				OrganizationID:          "org-beta",
				Harness:                 "CODEX",
				Credential:              Credential{Kind: CredentialKindAPIKey, Fingerprint: "fedcba9876543210fedcba9876543210"},
				Cwd:                     "/tmp/worktrees/sess-codex-1",
				Branch:                  "fix/beta",
				Locator:                 LaunchLocator{CodexHome: "/tmp/donmai-codex-home-abc"},
				LaunchedAt:              now,
			},
			wantHarness: HarnessCodex,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := NewStore(t.TempDir())
			if err := store.WriteLaunchReceipt(tc.in); err != nil {
				t.Fatalf("WriteLaunchReceipt: %v", err)
			}

			path, err := store.LaunchReceiptPath(tc.in.SessionID)
			if err != nil {
				t.Fatalf("LaunchReceiptPath: %v", err)
			}
			info, err := os.Lstat(path)
			if err != nil {
				t.Fatalf("lstat receipt: %v", err)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
				t.Fatalf("receipt mode = %04o, want 0600", info.Mode().Perm())
			}

			got, found, err := store.GetLaunchReceipt(tc.in.SessionID)
			if err != nil || !found {
				t.Fatalf("GetLaunchReceipt = (%+v, %v, %v), want found without error", got, found, err)
			}
			if got.Version != LaunchReceiptVersion {
				t.Errorf("Version = %d, want %d", got.Version, LaunchReceiptVersion)
			}
			if got.SessionID != tc.in.SessionID {
				t.Errorf("SessionID = %q, want %q", got.SessionID, tc.in.SessionID)
			}
			if got.PredecessorSessionID != tc.in.PredecessorSessionID {
				t.Errorf("PredecessorSessionID = %q, want %q", got.PredecessorSessionID, tc.in.PredecessorSessionID)
			}
			if got.OrganizationID != tc.in.OrganizationID {
				t.Errorf("OrganizationID = %q, want %q", got.OrganizationID, tc.in.OrganizationID)
			}
			if got.Harness != tc.wantHarness {
				t.Errorf("Harness = %q, want %q", got.Harness, tc.wantHarness)
			}
			if got.Credential != tc.in.Credential {
				t.Errorf("Credential = %+v, want %+v", got.Credential, tc.in.Credential)
			}
			if got.Cwd != tc.in.Cwd {
				t.Errorf("Cwd = %q, want %q", got.Cwd, tc.in.Cwd)
			}
			if got.Branch != tc.in.Branch {
				t.Errorf("Branch = %q, want %q", got.Branch, tc.in.Branch)
			}
			if got.Locator.ClaudeProjectDir != tc.wantProjDir {
				t.Errorf("Locator.ClaudeProjectDir = %q, want %q", got.Locator.ClaudeProjectDir, tc.wantProjDir)
			}
			if got.Locator.CodexHome != tc.in.Locator.CodexHome {
				t.Errorf("Locator.CodexHome = %q, want %q", got.Locator.CodexHome, tc.in.Locator.CodexHome)
			}
			if got.Locator.ClaudeConfigDir != tc.in.Locator.ClaudeConfigDir {
				t.Errorf("Locator.ClaudeConfigDir = %q, want %q", got.Locator.ClaudeConfigDir, tc.in.Locator.ClaudeConfigDir)
			}
			if !got.LaunchedAt.Equal(now) {
				t.Errorf("LaunchedAt = %v, want %v", got.LaunchedAt, now)
			}
			if tc.in.RetentionDays != nil {
				if got.RetentionDays == nil || *got.RetentionDays != *tc.in.RetentionDays {
					t.Errorf("RetentionDays = %v, want %d", got.RetentionDays, *tc.in.RetentionDays)
				}
			}

			// Verify no leftover temp files remain in the session directory.
			entries, err := os.ReadDir(filepath.Dir(path))
			if err != nil {
				t.Fatalf("readdir session dir: %v", err)
			}
			if len(entries) != 1 || entries[0].Name() != "launch-receipt.json" {
				t.Fatalf("unexpected files in session dir: %v", entries)
			}
		})
	}
}

func TestLaunchReceiptWritesNoSecrets(t *testing.T) {
	t.Parallel()
	const (
		rawAnthropicKey = "sk-ant-test-super-secret-value-987654321"
		rawOpenAIKey    = "sk-openai-test-super-secret-value-123456"
		rawOAuthToken   = "oauth-bearer-secret-material-xyz"
		rawCodexJWT     = "eyJhbGciOiJub25lIn0.eyJzdWIiOiJ1c2VyLTQyIiwiaHR0cHM6Ly9hcGkub3BlbmFpLmNvbS9hdXRoIjp7ImNoYXRncHRfYWNjb3VudF9pZCI6ImFjY3QtNDIifX0.signature-secret-bytes"
	)

	codexHome := t.TempDir()
	writeFile(t, filepath.Join(codexHome, CodexLoginFile), `{"tokens":{"account_id":"acct-42","id_token":"`+rawCodexJWT+`","access_token":"`+rawOAuthToken+`"}}`)

	claudeCfg := t.TempDir()
	writeFile(t, filepath.Join(claudeCfg, claudeAccountFile), `{"oauthAccount":{"accountUuid":"acct-claude-1","organizationUuid":"org-claude-1"},"accessToken":"`+rawOAuthToken+`"}`)

	cases := []struct {
		name      string
		sessionID string
		harness   string
		cred      Credential
		secrets   []string
	}{
		{
			name:      "claude api key",
			sessionID: "sess-sec-1",
			harness:   HarnessClaude,
			cred:      CredentialFor(HarnessClaude, map[string]string{"ANTHROPIC_API_KEY": rawAnthropicKey}, nil, "/nonexistent"),
			secrets:   []string{rawAnthropicKey},
		},
		{
			name:      "codex api key",
			sessionID: "sess-sec-2",
			harness:   HarnessCodex,
			cred:      CredentialFor(HarnessCodex, map[string]string{"OPENAI_API_KEY": rawOpenAIKey}, nil, "/nonexistent"),
			secrets:   []string{rawOpenAIKey},
		},
		{
			name:      "codex host login",
			sessionID: "sess-sec-3",
			harness:   HarnessCodex,
			cred:      LoginFileCredential(HarnessCodex, filepath.Join(codexHome, CodexLoginFile)),
			secrets:   []string{rawCodexJWT, rawOAuthToken, "acct-42", "user-42"},
		},
		{
			name:      "claude host login",
			sessionID: "sess-sec-4",
			harness:   HarnessClaude,
			cred:      LoginFileCredential(HarnessClaude, filepath.Join(claudeCfg, claudeAccountFile)),
			secrets:   []string{rawOAuthToken, "acct-claude-1", "org-claude-1"},
		},
	}

	store := NewStore(t.TempDir())
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.cred.Known() {
				t.Fatalf("expected known credential for %s", tc.name)
			}
			err := store.WriteLaunchReceipt(LaunchReceipt{
				SessionID:      tc.sessionID,
				OrganizationID: "org-sec",
				Harness:        tc.harness,
				Credential:     tc.cred,
				Cwd:            "/tmp/worktrees/" + tc.sessionID,
				LaunchedAt:     time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
			})
			if err != nil {
				t.Fatalf("WriteLaunchReceipt: %v", err)
			}
			path, err := store.LaunchReceiptPath(tc.sessionID)
			if err != nil {
				t.Fatalf("LaunchReceiptPath: %v", err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read receipt: %v", err)
			}
			body := string(raw)
			for _, secret := range tc.secrets {
				if strings.Contains(body, secret) {
					t.Errorf("launch-receipt.json leaked secret/raw identifier %q:\n%s", secret, body)
				}
			}
			if !strings.Contains(body, tc.cred.Fingerprint) {
				t.Errorf("launch-receipt.json missing expected fingerprint %q", tc.cred.Fingerprint)
			}
		})
	}
}

func TestLaunchReceiptSecurityAndErrors(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	t.Run("absent receipt returns false without mutating disk", func(t *testing.T) {
		t.Parallel()
		root := filepath.Join(t.TempDir(), "conversations")
		store := NewStore(root)
		got, found, err := store.GetLaunchReceipt("sess-absent")
		if err != nil || found || got.SessionID != "" {
			t.Fatalf("GetLaunchReceipt(absent) = (%+v, %v, %v), want zero, false, nil", got, found, err)
		}
		if exists(root) {
			t.Fatal("GetLaunchReceipt created store root on disk")
		}
	})

	t.Run("invalid session ids rejected", func(t *testing.T) {
		t.Parallel()
		store := NewStore(t.TempDir())
		for _, id := range []string{"", ".", "..", "../escape", "a/b", `a\b`, "a..b", "-dash", strings.Repeat("x", 201)} {
			if err := store.WriteLaunchReceipt(LaunchReceipt{SessionID: id, Harness: HarnessCodex, LaunchedAt: now}); !errors.Is(err, ErrInvalidSessionID) {
				t.Errorf("WriteLaunchReceipt(%q) err = %v, want ErrInvalidSessionID", id, err)
			}
			if _, _, err := store.GetLaunchReceipt(id); !errors.Is(err, ErrInvalidSessionID) {
				t.Errorf("GetLaunchReceipt(%q) err = %v, want ErrInvalidSessionID", id, err)
			}
		}
	})

	t.Run("symlink session directory rejected on read and write", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		outside := t.TempDir()
		linkDir := filepath.Join(root, "sess-link-dir")
		if err := os.Symlink(outside, linkDir); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		store := NewStore(root)
		if err := store.WriteLaunchReceipt(LaunchReceipt{SessionID: "sess-link-dir", Harness: HarnessCodex, LaunchedAt: now}); !errors.Is(err, ErrLaunchReceiptUnreadable) {
			t.Fatalf("WriteLaunchReceipt(symlink dir) err = %v, want ErrLaunchReceiptUnreadable", err)
		}
		if exists(filepath.Join(outside, "launch-receipt.json")) {
			t.Fatal("WriteLaunchReceipt wrote through a symlinked session directory")
		}
		if _, _, err := store.GetLaunchReceipt("sess-link-dir"); !errors.Is(err, ErrLaunchReceiptUnreadable) {
			t.Fatalf("GetLaunchReceipt(symlink dir) err = %v, want ErrLaunchReceiptUnreadable", err)
		}
	})

	t.Run("symlink receipt file rejected on read and write", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		outsideFile := filepath.Join(t.TempDir(), "target.json")
		writeFile(t, outsideFile, `{"version":1,"sessionId":"sess-link-file","harness":"codex","launchedAt":"2026-12-19T12:00:00Z"}`)

		sessDir := filepath.Join(root, "sess-link-file")
		if err := os.MkdirAll(sessDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, filepath.Join(sessDir, "launch-receipt.json")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		store := NewStore(root)
		if err := store.WriteLaunchReceipt(LaunchReceipt{SessionID: "sess-link-file", Harness: HarnessCodex, LaunchedAt: now}); !errors.Is(err, ErrLaunchReceiptUnreadable) {
			t.Fatalf("WriteLaunchReceipt(symlink file) err = %v, want ErrLaunchReceiptUnreadable", err)
		}
		if _, _, err := store.GetLaunchReceipt("sess-link-file"); !errors.Is(err, ErrLaunchReceiptUnreadable) {
			t.Fatalf("GetLaunchReceipt(symlink file) err = %v, want ErrLaunchReceiptUnreadable", err)
		}
	})

	t.Run("symlink store root rejected", func(t *testing.T) {
		t.Parallel()
		realRoot := t.TempDir()
		linkRoot := filepath.Join(t.TempDir(), "store-link")
		if err := os.Symlink(realRoot, linkRoot); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		store := NewStore(linkRoot)
		if err := store.WriteLaunchReceipt(LaunchReceipt{SessionID: "sess-root-link", Harness: HarnessCodex, LaunchedAt: now}); !errors.Is(err, ErrLaunchReceiptUnreadable) {
			t.Fatalf("WriteLaunchReceipt(symlink root) err = %v, want ErrLaunchReceiptUnreadable", err)
		}
		if _, _, err := store.GetLaunchReceipt("sess-root-link"); !errors.Is(err, ErrLaunchReceiptUnreadable) {
			t.Fatalf("GetLaunchReceipt(symlink root) err = %v, want ErrLaunchReceiptUnreadable", err)
		}
	})

	t.Run("corrupt receipts return ErrLaunchReceiptCorrupt", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			raw  string
		}{
			{name: "malformed json", raw: "{not valid json"},
			{name: "unsupported version", raw: `{"version":99,"sessionId":"s1","harness":"codex","launchedAt":"2026-12-19T12:00:00Z"}`},
			{name: "mismatched session id", raw: `{"version":1,"sessionId":"other","harness":"codex","launchedAt":"2026-12-19T12:00:00Z"}`},
			{name: "missing harness", raw: `{"version":1,"sessionId":"s1","launchedAt":"2026-12-19T12:00:00Z"}`},
			{name: "missing launchedAt", raw: `{"version":1,"sessionId":"s1","harness":"codex"}`},
			{name: "relative cwd", raw: `{"version":1,"sessionId":"s1","harness":"codex","cwd":"rel/path","launchedAt":"2026-12-19T12:00:00Z"}`},
			{name: "traversal claude project dir", raw: `{"version":1,"sessionId":"s1","harness":"claude-code","locator":{"claudeProjectDir":"../escape"},"launchedAt":"2026-12-19T12:00:00Z"}`},
			{name: "partial credential", raw: `{"version":1,"sessionId":"s1","harness":"codex","credential":{"kind":"api-key"},"launchedAt":"2026-12-19T12:00:00Z"}`},
			{name: "unknown credential kind", raw: `{"version":1,"sessionId":"s1","harness":"codex","credential":{"kind":"raw-secret","fingerprint":"abc"},"launchedAt":"2026-12-19T12:00:00Z"}`},
			{name: "oversized payload", raw: `{"version":1,"sessionId":"s1","harness":"codex","branch":"` + strings.Repeat("a", maxLaunchReceiptBytes+16) + `","launchedAt":"2026-12-19T12:00:00Z"}`},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				writeFile(t, filepath.Join(root, "s1", "launch-receipt.json"), tc.raw)
				store := NewStore(root)
				_, found, err := store.GetLaunchReceipt("s1")
				if found || !errors.Is(err, ErrLaunchReceiptCorrupt) {
					t.Fatalf("GetLaunchReceipt(%s) = (found=%v, err=%v), want found=false, ErrLaunchReceiptCorrupt", tc.name, found, err)
				}
			})
		}
	})

	t.Run("unreadable receipt file returns ErrLaunchReceiptUnreadable", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0000 does not block reads on this platform/uid")
		}
		root := t.TempDir()
		path := filepath.Join(root, "s1", "launch-receipt.json")
		raw, _ := json.Marshal(LaunchReceipt{Version: LaunchReceiptVersion, SessionID: "s1", Harness: HarnessCodex, LaunchedAt: now})
		writeFile(t, path, string(raw))
		if err := os.Chmod(path, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

		store := NewStore(root)
		_, found, err := store.GetLaunchReceipt("s1")
		if found || !errors.Is(err, ErrLaunchReceiptUnreadable) {
			t.Fatalf("GetLaunchReceipt(unreadable) = (found=%v, err=%v), want found=false, ErrLaunchReceiptUnreadable", found, err)
		}
	})

	t.Run("write validation rejects invalid receipts", func(t *testing.T) {
		t.Parallel()
		store := NewStore(t.TempDir())
		invalid := []struct {
			name    string
			receipt LaunchReceipt
		}{
			{name: "missing harness", receipt: LaunchReceipt{SessionID: "s1", LaunchedAt: now}},
			{name: "invalid predecessor", receipt: LaunchReceipt{SessionID: "s1", Harness: HarnessCodex, PredecessorSessionID: "a/b", LaunchedAt: now}},
			{name: "double dot predecessor", receipt: LaunchReceipt{SessionID: "s1", Harness: HarnessCodex, PredecessorSessionID: "a..b", LaunchedAt: now}},
			{name: "unsupported version", receipt: LaunchReceipt{Version: 2, SessionID: "s1", Harness: HarnessCodex, LaunchedAt: now}},
			{name: "relative cwd", receipt: LaunchReceipt{SessionID: "s1", Harness: HarnessCodex, Cwd: "rel/dir", LaunchedAt: now}},
			{name: "relative codexHome", receipt: LaunchReceipt{SessionID: "s1", Harness: HarnessCodex, Locator: LaunchLocator{CodexHome: "rel/home"}, LaunchedAt: now}},
			{name: "relative claudeConfigDir", receipt: LaunchReceipt{SessionID: "s1", Harness: HarnessClaude, Locator: LaunchLocator{ClaudeConfigDir: "rel/cfg"}, LaunchedAt: now}},
			{name: "traversal claudeProjectDir", receipt: LaunchReceipt{SessionID: "s1", Harness: HarnessClaude, Locator: LaunchLocator{ClaudeProjectDir: "../escape"}, LaunchedAt: now}},
			{name: "partial credential", receipt: LaunchReceipt{SessionID: "s1", Harness: HarnessCodex, Credential: Credential{Kind: CredentialKindAPIKey}, LaunchedAt: now}},
			{name: "unknown credential kind", receipt: LaunchReceipt{SessionID: "s1", Harness: HarnessCodex, Credential: Credential{Kind: "token", Fingerprint: "abc"}, LaunchedAt: now}},
		}
		for _, tc := range invalid {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				if err := store.WriteLaunchReceipt(tc.receipt); err == nil {
					t.Fatalf("WriteLaunchReceipt(%s) succeeded, want validation error", tc.name)
				}
			})
		}
	})
}

func TestSweepRespectsLaunchReceipts(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	defaultRetention := 30 * 24 * time.Hour
	intp := func(v int) *int { return &v }

	tests := []struct {
		name          string
		launchedAt    time.Time
		retentionDays *int
		withRecord    bool
		recordEndedAt *time.Time
		wantRemoved   bool
	}{
		{
			name:        "orphan receipt inside default retention survives sweep",
			launchedAt:  now.Add(-29 * 24 * time.Hour),
			wantRemoved: false,
		},
		{
			name:        "orphan receipt past default retention is swept",
			launchedAt:  now.Add(-31 * 24 * time.Hour),
			wantRemoved: true,
		},
		{
			name:          "orphan receipt with shorter custom retention is swept",
			launchedAt:    now.Add(-8 * 24 * time.Hour),
			retentionDays: intp(7),
			wantRemoved:   true,
		},
		{
			name:          "orphan receipt with longer custom retention survives default expiry",
			launchedAt:    now.Add(-45 * 24 * time.Hour),
			retentionDays: intp(60),
			wantRemoved:   false,
		},
		{
			name:          "orphan receipt with negative retention is swept immediately",
			launchedAt:    now.Add(-time.Minute),
			retentionDays: intp(-1),
			wantRemoved:   true,
		},
		{
			name:          "receipt alongside expired record is swept with the session dir",
			launchedAt:    now.Add(-2 * 24 * time.Hour),
			withRecord:    true,
			recordEndedAt: func() *time.Time { ts := now.Add(-31 * 24 * time.Hour); return &ts }(),
			wantRemoved:   true,
		},
		{
			name:          "receipt alongside unexpired record survives sweep",
			launchedAt:    now.Add(-40 * 24 * time.Hour),
			withRecord:    true,
			recordEndedAt: func() *time.Time { ts := now.Add(-5 * 24 * time.Hour); return &ts }(),
			wantRemoved:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := NewStore(t.TempDir())
			err := store.WriteLaunchReceipt(LaunchReceipt{
				SessionID:     "sess-sweep",
				Harness:       HarnessClaude,
				Cwd:           "/tmp/worktrees/sess-sweep",
				LaunchedAt:    tc.launchedAt,
				RetentionDays: tc.retentionDays,
			})
			if err != nil {
				t.Fatalf("WriteLaunchReceipt: %v", err)
			}
			if tc.withRecord {
				c := codexFixture(t)
				if _, err := store.Capture("sess-sweep", c, *tc.recordEndedAt); err != nil {
					t.Fatal(err)
				}
				if _, _, err := store.Finalize("sess-sweep", EndStatusEnded, "done", *tc.recordEndedAt, defaultRetention); err != nil {
					t.Fatal(err)
				}
			}

			removed, err := store.Sweep(now, defaultRetention, nil)
			if err != nil {
				t.Fatalf("Sweep: %v", err)
			}
			if got := slices.Contains(removed, "sess-sweep"); got != tc.wantRemoved {
				t.Fatalf("removed = %v (list=%v), want %v", got, removed, tc.wantRemoved)
			}
			_, found, err := store.GetLaunchReceipt("sess-sweep")
			if err != nil {
				t.Fatalf("GetLaunchReceipt after sweep: %v", err)
			}
			if found == tc.wantRemoved {
				t.Fatalf("receipt present = %v after sweep, want %v", found, !tc.wantRemoved)
			}
		})
	}
}
