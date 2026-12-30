package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

func TestDaemonLaunchPersistsIdentityReceipt(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	retentionDays := 21
	const (
		claudeAPIKey = "sk-ant-launch-secret-should-never-be-persisted"
		codexAPIKey  = "sk-codex-launch-secret-should-never-be-persisted"
	)

	tests := []struct {
		name           string
		shimOwned      bool
		spec           SessionSpec
		detail         *SessionDetail
		wantHarness    string
		wantOrgID      string
		wantBranch     string
		wantCredKind   string
		wantCodexHome  string
		wantClaudeCfg  string
		wantSecretGone string
	}{
		{
			name: "direct claude launch normalizes alias and records locator",
			spec: SessionSpec{
				SessionID:                 "sess-launch-claude",
				Repository:                "github.com/a/b",
				Ref:                       "main",
				Harness:                   "claude",
				HarnessStateRetentionDays: &retentionDays,
				Env: map[string]string{
					"ANTHROPIC_API_KEY": claudeAPIKey,
					"CLAUDE_CONFIG_DIR": "/tmp/custom-claude-config",
				},
			},
			detail: &SessionDetail{
				SessionID:      "sess-launch-claude",
				OrganizationID: "org-detail",
				Branch:         "feat/claude-orphan",
			},
			wantHarness:    conversation.HarnessClaude,
			wantOrgID:      "org-detail",
			wantBranch:     "feat/claude-orphan",
			wantCredKind:   conversation.CredentialKindAPIKey,
			wantClaudeCfg:  "/tmp/custom-claude-config",
			wantSecretGone: claudeAPIKey,
		},
		{
			name: "direct codex launch records account fingerprint and codex home",
			spec: SessionSpec{
				SessionID:      "sess-launch-codex",
				OrganizationID: "org-codex",
				Repository:     "github.com/a/b",
				Ref:            "fix/codex-orphan",
				Harness:        conversation.HarnessCodex,
				Env: map[string]string{
					"CODEX_API_KEY": codexAPIKey,
					"CODEX_HOME":    "/tmp/donmai-codex-home-launch-1",
				},
			},
			detail: &SessionDetail{
				SessionID: "sess-launch-codex",
			},
			wantHarness:    conversation.HarnessCodex,
			wantOrgID:      "org-codex",
			wantBranch:     "fix/codex-orphan",
			wantCredKind:   conversation.CredentialKindAPIKey,
			wantCodexHome:  "/tmp/donmai-codex-home-launch-1",
			wantSecretGone: codexAPIKey,
		},
		{
			name:      "shim-owned claude launch persists receipt with host login fingerprint",
			shimOwned: true,
			spec: SessionSpec{
				SessionID:      "sess-launch-shim",
				OrganizationID: "org-shim",
				Repository:     "github.com/a/b",
				Ref:            "main",
				Mode:           interactiveRunMode,
				Harness:        "claude",
			},
			detail: &SessionDetail{
				SessionID:      "sess-launch-shim",
				OrganizationID: "org-shim",
				Branch:         "feat/shim-session",
			},
			wantHarness:  conversation.HarnessClaude,
			wantOrgID:    "org-shim",
			wantBranch:   "feat/shim-session",
			wantCredKind: conversation.CredentialKindHostLogin,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			worktreeParent := t.TempDir()
			convDir := t.TempDir()

			opts := SpawnerOptions{
				Projects:              []ProjectConfig{{ID: "p1", Repository: "github.com/a/b"}},
				MaxConcurrentSessions: 4,
				WorktreeParentDir:     worktreeParent,
				WorkerCommand:         []string{"/bin/sh", "-c", "exit 0"},
				StdoutPrefixWriter:    discardPrefixWriter{},
				StderrPrefixWriter:    discardPrefixWriter{},
				Now:                   func() time.Time { return fixedNow },
			}
			if tc.shimOwned {
				opts.ShimOwns = func(SessionSpec) bool { return true }
				opts.ShimSpawn = func(spec SessionSpec, project ProjectConfig, _ []string) (*SessionHandle, error) {
					return &SessionHandle{
						SessionID:    spec.SessionID,
						PID:          4242,
						AcceptedAt:   fixedNow.UTC().Format(time.RFC3339),
						State:        SessionRunning,
						Ownership:    afclient.SessionOwnershipShim,
						ProjectName:  project.ID,
						Repository:   spec.Repository,
						Harness:      spec.Harness,
						WorktreePath: filepath.Join(worktreeParent, spec.SessionID),
						WorkareaRoot: filepath.Join(worktreeParent, spec.SessionID),
					}, nil
				}
			}

			d := newSessionDetailLifecycleDaemon(opts)
			d.opts.ConversationDir = convDir
			d.opts.SessionShim = SessionShimConfig{RegistryDir: t.TempDir()}
			d.opts.conversationHostCredential = testHostCredential
			ended := sessionEnds(d.spawner)

			handle, err := d.AcceptWorkWithDetail(tc.spec, tc.detail)
			if err != nil {
				t.Fatalf("AcceptWorkWithDetail: %v", err)
			}
			if !tc.shimOwned {
				waitSessionEnd(t, ended)
			}

			wantCwd := filepath.Join(worktreeParent, tc.spec.SessionID)
			if handle.WorktreePath != wantCwd {
				t.Fatalf("handle.WorktreePath = %q, want %q", handle.WorktreePath, wantCwd)
			}

			store := d.conversationStore()
			receipt, found, err := store.GetLaunchReceipt(tc.spec.SessionID)
			if err != nil || !found {
				t.Fatalf("GetLaunchReceipt = (%+v, %v, %v), want persisted receipt", receipt, found, err)
			}
			if receipt.Version != conversation.LaunchReceiptVersion {
				t.Errorf("Version = %d, want %d", receipt.Version, conversation.LaunchReceiptVersion)
			}
			if receipt.SessionID != tc.spec.SessionID {
				t.Errorf("SessionID = %q, want %q", receipt.SessionID, tc.spec.SessionID)
			}
			if receipt.OrganizationID != tc.wantOrgID {
				t.Errorf("OrganizationID = %q, want %q", receipt.OrganizationID, tc.wantOrgID)
			}
			if receipt.Harness != tc.wantHarness {
				t.Errorf("Harness = %q, want %q", receipt.Harness, tc.wantHarness)
			}
			if receipt.Cwd != wantCwd {
				t.Errorf("Cwd = %q, want %q", receipt.Cwd, wantCwd)
			}
			if receipt.Branch != tc.wantBranch {
				t.Errorf("Branch = %q, want %q", receipt.Branch, tc.wantBranch)
			}
			wantCred := d.hostCredential(tc.wantHarness, tc.spec.AuthMode, tc.spec.Env)
			if receipt.Credential != wantCred || receipt.Credential.Kind != tc.wantCredKind {
				t.Errorf("Credential = %+v, want %+v (kind %q)", receipt.Credential, wantCred, tc.wantCredKind)
			}
			if !receipt.LaunchedAt.Equal(fixedNow) {
				t.Errorf("LaunchedAt = %v, want %v", receipt.LaunchedAt, fixedNow)
			}
			if tc.wantHarness == conversation.HarnessClaude {
				wantProj := conversation.ClaudeProjectDirName(wantCwd)
				if receipt.Locator.ClaudeProjectDir != wantProj {
					t.Errorf("Locator.ClaudeProjectDir = %q, want %q", receipt.Locator.ClaudeProjectDir, wantProj)
				}
				if tc.wantClaudeCfg != "" && receipt.Locator.ClaudeConfigDir != tc.wantClaudeCfg {
					t.Errorf("Locator.ClaudeConfigDir = %q, want %q", receipt.Locator.ClaudeConfigDir, tc.wantClaudeCfg)
				}
			}
			if tc.wantCodexHome != "" && receipt.Locator.CodexHome != tc.wantCodexHome {
				t.Errorf("Locator.CodexHome = %q, want %q", receipt.Locator.CodexHome, tc.wantCodexHome)
			}
			if tc.spec.HarnessStateRetentionDays != nil {
				if receipt.RetentionDays == nil || *receipt.RetentionDays != *tc.spec.HarnessStateRetentionDays {
					t.Errorf("RetentionDays = %v, want %d", receipt.RetentionDays, *tc.spec.HarnessStateRetentionDays)
				}
			}

			// Verify raw secrets never appear on disk.
			receiptPath, err := store.LaunchReceiptPath(tc.spec.SessionID)
			if err != nil {
				t.Fatalf("LaunchReceiptPath: %v", err)
			}
			raw, err := os.ReadFile(receiptPath)
			if err != nil {
				t.Fatalf("read launch-receipt.json: %v", err)
			}
			if tc.wantSecretGone != "" && strings.Contains(string(raw), tc.wantSecretGone) {
				t.Fatalf("launch-receipt.json leaked raw secret %q", tc.wantSecretGone)
			}

			// Confirm the receipt survives when record.json is absent or deleted.
			if _, hasRec, err := store.Get(tc.spec.SessionID); err != nil || hasRec {
				t.Fatalf("expected record.json absent, got found=%v err=%v", hasRec, err)
			}
			_ = os.Remove(filepath.Join(filepath.Dir(receiptPath), "record.json"))
			after, stillFound, err := store.GetLaunchReceipt(tc.spec.SessionID)
			if err != nil || !stillFound || after.Credential != wantCred || after.Cwd != wantCwd {
				t.Fatalf("receipt after record.json removal = (%+v, %v, %v), want intact receipt", after, stillFound, err)
			}
		})
	}
}

func TestDaemonLaunchReceiptWriteFailureIsNonFatal(t *testing.T) {
	t.Parallel()
	worktreeParent := t.TempDir()
	convDir := t.TempDir()

	// Place a symlink at the session's conversation directory so writing the
	// launch receipt is rejected by the symlink guard. The launch itself must
	// still succeed.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(convDir, "sess-symlink-nonfatal")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	d := newSessionDetailLifecycleDaemon(SpawnerOptions{
		Projects:              []ProjectConfig{{ID: "p1", Repository: "github.com/a/b"}},
		MaxConcurrentSessions: 4,
		WorktreeParentDir:     worktreeParent,
		WorkerCommand:         []string{"/bin/sh", "-c", "exit 0"},
		StdoutPrefixWriter:    discardPrefixWriter{},
		StderrPrefixWriter:    discardPrefixWriter{},
	})
	d.opts.ConversationDir = convDir
	d.opts.SessionShim = SessionShimConfig{RegistryDir: t.TempDir()}
	d.opts.conversationHostCredential = testHostCredential
	ended := sessionEnds(d.spawner)

	handle, err := d.AcceptWorkWithDetail(
		SessionSpec{SessionID: "sess-symlink-nonfatal", OrganizationID: "org-1", Repository: "github.com/a/b", Harness: "claude"},
		&SessionDetail{SessionID: "sess-symlink-nonfatal", OrganizationID: "org-1", Branch: "feat/nonfatal"},
	)
	if err != nil || handle == nil {
		t.Fatalf("AcceptWorkWithDetail failed on receipt write error: handle=%v err=%v", handle, err)
	}
	waitSessionEnd(t, ended)

	if _, err := os.Lstat(filepath.Join(outside, "launch-receipt.json")); !os.IsNotExist(err) {
		t.Fatalf("receipt was written through a symlinked session directory: %v", err)
	}
}

func TestDaemonFailedLaunchWritesNoReceipt(t *testing.T) {
	t.Parallel()
	convDir := t.TempDir()

	d := newSessionDetailLifecycleDaemon(SpawnerOptions{
		Projects:              []ProjectConfig{{ID: "p1", Repository: "github.com/a/b"}},
		MaxConcurrentSessions: 4,
		WorktreeParentDir:     t.TempDir(),
		WorkerCommand:         []string{"/bin/sh", "-c", "exit 0"},
		StdoutPrefixWriter:    discardPrefixWriter{},
		StderrPrefixWriter:    discardPrefixWriter{},
	})
	d.opts.ConversationDir = convDir
	d.opts.SessionShim = SessionShimConfig{RegistryDir: t.TempDir()}
	d.opts.conversationHostCredential = testHostCredential

	// Unconfigured repository fails admission.
	_, err := d.AcceptWorkWithDetail(
		SessionSpec{SessionID: "sess-rejected", OrganizationID: "org-1", Repository: "github.com/unconfigured/repo", Harness: "codex"},
		&SessionDetail{SessionID: "sess-rejected", OrganizationID: "org-1"},
	)
	if err == nil {
		t.Fatal("expected unconfigured repository to fail AcceptWorkWithDetail")
	}
	if _, found, err := d.conversationStore().GetLaunchReceipt("sess-rejected"); err != nil || found {
		t.Fatalf("failed launch left a receipt: found=%v err=%v", found, err)
	}
}

func TestDaemonResumedSuccessorPersistsLaunchReceipt(t *testing.T) {
	t.Parallel()
	d, _, ended := claimResumeDaemon(t, claimKeyCredential())
	d.spawner.opts.WorktreeParentDir = t.TempDir()
	retention := 10
	spec, detail := resumeClaim("succ-receipt", "native")
	spec.OrganizationID = "org-resume"
	detail.OrganizationID = "org-resume"
	spec.Resume.RetentionDays = &retention

	handle, err := d.AcceptWorkWithDetail(spec, detail)
	if err != nil {
		t.Fatalf("AcceptWorkWithDetail: %v", err)
	}
	waitSessionEnd(t, ended)

	receipt, found, err := d.conversationStore().GetLaunchReceipt("succ-receipt")
	if err != nil || !found {
		t.Fatalf("GetLaunchReceipt(succ-receipt) = (%+v, %v, %v), want persisted receipt", receipt, found, err)
	}
	if receipt.OrganizationID != "org-resume" || receipt.Harness != conversation.HarnessCodex {
		t.Errorf("receipt org/harness = %q/%q, want org-resume/codex", receipt.OrganizationID, receipt.Harness)
	}
	if receipt.Cwd != handle.WorktreePath || receipt.Branch != "feature/x" {
		t.Errorf("receipt cwd/branch = %q/%q, want %q/feature/x", receipt.Cwd, receipt.Branch, handle.WorktreePath)
	}
	if receipt.RetentionDays == nil || *receipt.RetentionDays != retention {
		t.Errorf("receipt RetentionDays = %v, want %d", receipt.RetentionDays, retention)
	}
}
