package worktree_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

type resumeBranchFixture struct {
	origin        string
	barePath      string
	mainSHA       string
	pushedBranch  string
	pushedTipSHA  string
	tagOnlyName   string
	missingBranch string
}

func newResumeBranchFixture(t *testing.T) resumeBranchFixture {
	t.Helper()
	requireGit(t)

	work := t.TempDir()
	bare := filepath.Join(t.TempDir(), "origin.git")
	git := func(dir string, args ...string) string {
		t.Helper()
		//nolint:gosec // test fixture uses the git binary from PATH.
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(name, body string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		git(work, "add", name)
		git(work, "commit", "-m", "add "+name)
		return git(work, "rev-parse", "HEAD")
	}

	git(work, "init", "-b", "main")
	git(work, "config", "user.email", "test@example.com")
	git(work, "config", "user.name", "test")
	mainSHA := commit("README.md", "base\n")

	pushedBranch := "agent/pred-pushed"
	git(work, "checkout", "-b", pushedBranch)
	pushedTipSHA := commit("pushed.txt", "predecessor pushed work\n")

	// Create a tag with the same name as a non-existent branch to ensure
	// branch verification checks refs/heads/* only and is immune to tags.
	git(work, "checkout", "main")
	tagOnlyName := "agent/tag-only"
	git(work, "tag", tagOnlyName, mainSHA)

	git(work, "clone", "--bare", work, bare)
	git(bare, "symbolic-ref", "HEAD", "refs/heads/main")
	git(work, "remote", "add", "origin", bare)
	git(work, "push", "origin", "refs/heads/"+pushedBranch)
	git(work, "push", "origin", "refs/tags/"+tagOnlyName)

	return resumeBranchFixture{
		origin:        "file://" + bare,
		barePath:      bare,
		mainSHA:       mainSHA,
		pushedBranch:  pushedBranch,
		pushedTipSHA:  pushedTipSHA,
		tagOnlyName:   tagOnlyName,
		missingBranch: "agent/pred-unpushed",
	}
}

func runGitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	//nolint:gosec // test fixture uses git from PATH.
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestProvisionResumeWorkspaceClone pins Requirement 6 across all clone paths:
//   - Pushed branch exists -> successor checks it out at its verified tip in a
//     new isolated worktree (even though the predecessor's worktree is gone).
//   - Pushed branch missing (or tag-only) without clean-base -> refused with
//     ErrResumeBranchMissing naming the missing branch & unpushed edits; no
//     worktree directory is created and no silent fallback happens.
//   - Pushed branch missing WITH clean-base -> succeeds in a new isolated
//     worktree from base, records clean-base outcome, and never claims unpushed
//     edits were recovered.
//   - Invalid workspace policy -> refused cleanly with ErrInvalidWorkspacePolicy.
func TestProvisionResumeWorkspaceClone(t *testing.T) {
	t.Parallel()
	fix := newResumeBranchFixture(t)

	tests := []struct {
		name           string
		branch         string
		policy         conversation.WorkspacePolicy
		expectedTip    string
		wantErr        error
		wantErrSubstrs []string
		wantStatus     conversation.WorkspaceStatus
		wantHeadSHA    string
		wantBranch     string
		wantFile       string
		wantNoFile     string
	}{
		{
			name:        "pushed branch exists checked out at verified tip",
			branch:      fix.pushedBranch,
			policy:      "",
			wantStatus:  conversation.WorkspaceStatusBranchVerified,
			wantHeadSHA: fix.pushedTipSHA,
			wantBranch:  fix.pushedBranch,
			wantFile:    "pushed.txt",
		},
		{
			name:        "pushed branch exists with matching expected tip",
			branch:      fix.pushedBranch,
			policy:      conversation.WorkspacePolicyBranch,
			expectedTip: fix.pushedTipSHA,
			wantStatus:  conversation.WorkspaceStatusBranchVerified,
			wantHeadSHA: fix.pushedTipSHA,
			wantBranch:  fix.pushedBranch,
			wantFile:    "pushed.txt",
		},
		{
			name:        "pushed branch tip mismatch refused",
			branch:      fix.pushedBranch,
			policy:      conversation.WorkspacePolicyBranch,
			expectedTip: fix.mainSHA,
			wantErr:     worktree.ErrResumeBranchTipMismatch,
		},
		{
			name:    "missing branch refused without clean-base",
			branch:  fix.missingBranch,
			policy:  "",
			wantErr: worktree.ErrResumeBranchMissing,
			wantErrSubstrs: []string{
				fix.missingBranch,
				"origin",
				"unpushed local edits cannot be recovered",
				"--workspace=clean-base",
			},
		},
		{
			name:    "tag-only ref is not treated as pushed branch",
			branch:  fix.tagOnlyName,
			policy:  conversation.WorkspacePolicyBranch,
			wantErr: worktree.ErrResumeBranchMissing,
			wantErrSubstrs: []string{
				fix.tagOnlyName,
				"unpushed local edits cannot be recovered",
			},
		},
		{
			name:        "missing branch succeeds with explicit clean-base",
			branch:      fix.missingBranch,
			policy:      conversation.WorkspacePolicyCleanBase,
			wantStatus:  conversation.WorkspaceStatusCleanBase,
			wantHeadSHA: fix.mainSHA,
			wantBranch:  "main",
			wantNoFile:  "pushed.txt",
		},
		{
			name:        "missing branch accepts clean_base alias",
			branch:      fix.missingBranch,
			policy:      conversation.WorkspacePolicy("clean_base"),
			wantStatus:  conversation.WorkspaceStatusCleanBase,
			wantHeadSHA: fix.mainSHA,
			wantBranch:  "main",
			wantNoFile:  "pushed.txt",
		},
		{
			name:    "invalid workspace policy refused",
			branch:  fix.pushedBranch,
			policy:  conversation.WorkspacePolicy("reuse-in-place"),
			wantErr: worktree.ErrInvalidWorkspacePolicy,
		},
		{
			name:        "no predecessor branch provisions clean isolated base",
			branch:      "",
			policy:      "",
			wantStatus:  conversation.WorkspaceStatusNoBranch,
			wantHeadSHA: fix.mainSHA,
			wantBranch:  "main",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parentDir := t.TempDir()
			mgr, err := worktree.NewManager(worktree.Options{
				ParentDir:  parentDir,
				RetryDelay: time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}
			sessionID := "succ-" + strings.ReplaceAll(tc.name, " ", "-")
			wpath, err := mgr.Provision(context.Background(), worktree.ProvisionSpec{
				SessionID: sessionID,
				RepoURL:   fix.origin,
				Strategy:  worktree.StrategyClone,
				ResumeWorkspace: &worktree.ResumeWorkspaceSpec{
					PredecessorBranch: tc.branch,
					Policy:            tc.policy,
					ExpectedTipSHA:    tc.expectedTip,
				},
			})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Provision err = %v, want errors.Is(_, %v)", err, tc.wantErr)
				}
				for _, substr := range tc.wantErrSubstrs {
					if !strings.Contains(err.Error(), substr) {
						t.Errorf("err %q missing %q", err.Error(), substr)
					}
				}
				if _, statErr := os.Stat(filepath.Join(parentDir, sessionID)); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("refused provision left directory behind: %v", statErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Provision failed: %v", err)
			}
			if filepath.Dir(wpath) != parentDir || filepath.Base(wpath) != sessionID {
				t.Errorf("worktree path = %q, want isolated path under %q for %q", wpath, parentDir, sessionID)
			}
			head := runGitFixture(t, wpath, "rev-parse", "HEAD")
			if head != tc.wantHeadSHA {
				t.Errorf("HEAD = %s, want %s", head, tc.wantHeadSHA)
			}
			gotBranch := runGitFixture(t, wpath, "symbolic-ref", "--short", "HEAD")
			if gotBranch != tc.wantBranch {
				t.Errorf("branch = %q, want %q", gotBranch, tc.wantBranch)
			}
			if tc.wantFile != "" {
				if _, err := os.Stat(filepath.Join(wpath, tc.wantFile)); err != nil {
					t.Errorf("expected file %s from verified branch missing: %v", tc.wantFile, err)
				}
			}
			if tc.wantNoFile != "" {
				if _, err := os.Stat(filepath.Join(wpath, tc.wantNoFile)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("unexpected file %s present in clean-base worktree", tc.wantNoFile)
				}
			}
			receipt, err := mgr.Result(sessionID)
			if err != nil {
				t.Fatalf("Result: %v", err)
			}
			if receipt.ResumeWorkspace == nil || receipt.ResumeWorkspace.Status != tc.wantStatus {
				t.Fatalf("receipt.ResumeWorkspace = %+v, want status %s", receipt.ResumeWorkspace, tc.wantStatus)
			}
			if tc.wantStatus == conversation.WorkspaceStatusBranchVerified && receipt.ResumeWorkspace.VerifiedTip != fix.pushedTipSHA {
				t.Errorf("VerifiedTip = %q, want %q", receipt.ResumeWorkspace.VerifiedTip, fix.pushedTipSHA)
			}
			if tc.wantStatus == conversation.WorkspaceStatusCleanBase {
				if !strings.Contains(receipt.ResumeWorkspace.Note, "not recovered") {
					t.Errorf("clean-base note must state unpushed edits were not recovered: %q", receipt.ResumeWorkspace.Note)
				}
				if receipt.ResumeWorkspace.BaseBranch != "main" {
					t.Errorf("clean-base BaseBranch = %q, want main", receipt.ResumeWorkspace.BaseBranch)
				}
			}
		})
	}
}

// TestProvisionResumeWorkspaceWorktreeAdd pins StrategyWorktreeAdd with a real
// bare remote and parent clone: verified pushed branch, missing branch refused
// without clean-base, and missing branch allowed with explicit clean-base.
func TestProvisionResumeWorkspaceWorktreeAdd(t *testing.T) {
	t.Parallel()
	fix := newResumeBranchFixture(t)

	parentClone := filepath.Join(t.TempDir(), "parent")
	runGitFixture(t, t.TempDir(), "clone", fix.origin, parentClone)

	mgr, err := worktree.NewManager(worktree.Options{
		ParentDir:  t.TempDir(),
		RetryDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Pushed branch exists -> checked out at verified tip in isolated worktree.
	wpath, err := mgr.Provision(context.Background(), worktree.ProvisionSpec{
		SessionID:      "wt-succ-verified",
		ParentRepoPath: parentClone,
		Strategy:       worktree.StrategyWorktreeAdd,
		ResumeWorkspace: &worktree.ResumeWorkspaceSpec{
			PredecessorBranch: fix.pushedBranch,
		},
	})
	if err != nil {
		t.Fatalf("verified worktree add: %v", err)
	}
	if head := runGitFixture(t, wpath, "rev-parse", "HEAD"); head != fix.pushedTipSHA {
		t.Errorf("HEAD = %s, want %s", head, fix.pushedTipSHA)
	}
	if branch := runGitFixture(t, wpath, "symbolic-ref", "--short", "HEAD"); branch != fix.pushedBranch {
		t.Errorf("branch = %q, want %q", branch, fix.pushedBranch)
	}

	// 2. Missing branch without clean-base -> refused.
	if _, err := mgr.Provision(context.Background(), worktree.ProvisionSpec{
		SessionID:      "wt-succ-missing",
		ParentRepoPath: parentClone,
		Strategy:       worktree.StrategyWorktreeAdd,
		ResumeWorkspace: &worktree.ResumeWorkspaceSpec{
			PredecessorBranch: fix.missingBranch,
		},
	}); !errors.Is(err, worktree.ErrResumeBranchMissing) {
		t.Fatalf("missing branch err = %v, want ErrResumeBranchMissing", err)
	}

	// 3. Missing branch WITH clean-base -> fresh base worktree.
	cleanPath, err := mgr.Provision(context.Background(), worktree.ProvisionSpec{
		SessionID:      "wt-succ-clean",
		ParentRepoPath: parentClone,
		BaseRef:        "main",
		Branch:         fix.missingBranch,
		Strategy:       worktree.StrategyWorktreeAdd,
		ResumeWorkspace: &worktree.ResumeWorkspaceSpec{
			PredecessorBranch: fix.missingBranch,
			Policy:            conversation.WorkspacePolicyCleanBase,
		},
	})
	if err != nil {
		t.Fatalf("clean-base worktree add: %v", err)
	}
	if head := runGitFixture(t, cleanPath, "rev-parse", "HEAD"); head != fix.mainSHA {
		t.Errorf("clean-base HEAD = %s, want %s", head, fix.mainSHA)
	}
	receipt, err := mgr.Result("wt-succ-clean")
	if err != nil {
		t.Fatalf("Result: %v", err)
	}
	if receipt.ResumeWorkspace == nil || receipt.ResumeWorkspace.Status != conversation.WorkspaceStatusCleanBase {
		t.Fatalf("receipt.ResumeWorkspace = %+v, want clean_base", receipt.ResumeWorkspace)
	}
}

// TestProvisionResumeWorkspaceDeletedRemoteBranch verifies that a branch that
// was pushed earlier and later deleted on the remote is treated as missing:
// refused without clean-base, and provisioned from base when clean-base is
// explicitly passed.
func TestProvisionResumeWorkspaceDeletedRemoteBranch(t *testing.T) {
	t.Parallel()
	fix := newResumeBranchFixture(t)
	runGitFixture(t, fix.barePath, "branch", "-D", fix.pushedBranch)

	mgr, err := worktree.NewManager(worktree.Options{
		ParentDir:  t.TempDir(),
		RetryDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := mgr.Provision(context.Background(), worktree.ProvisionSpec{
		SessionID: "succ-deleted-refused",
		RepoURL:   fix.origin,
		Strategy:  worktree.StrategyClone,
		ResumeWorkspace: &worktree.ResumeWorkspaceSpec{
			PredecessorBranch: fix.pushedBranch,
		},
	}); !errors.Is(err, worktree.ErrResumeBranchMissing) {
		t.Fatalf("deleted branch without clean-base err = %v, want ErrResumeBranchMissing", err)
	}

	wpath, err := mgr.Provision(context.Background(), worktree.ProvisionSpec{
		SessionID: "succ-deleted-clean",
		RepoURL:   fix.origin,
		Strategy:  worktree.StrategyClone,
		ResumeWorkspace: &worktree.ResumeWorkspaceSpec{
			PredecessorBranch: fix.pushedBranch,
			Policy:            conversation.WorkspacePolicyCleanBase,
		},
	})
	if err != nil {
		t.Fatalf("deleted branch with clean-base: %v", err)
	}
	if head := runGitFixture(t, wpath, "rev-parse", "HEAD"); head != fix.mainSHA {
		t.Errorf("HEAD = %s, want base %s", head, fix.mainSHA)
	}
}
