package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

type runnerResumeGitFixture struct {
	originURL     string
	mainSHA       string
	pushedBranch  string
	pushedTipSHA  string
	missingBranch string
	deletedPredWT string
}

func newRunnerResumeGitFixture(t *testing.T) runnerResumeGitFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not on PATH")
	}
	work := t.TempDir()
	bare := filepath.Join(t.TempDir(), "origin.git")
	git := func(dir string, args ...string) string {
		t.Helper()
		//nolint:gosec // test fixture uses git from PATH.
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
	pushedTipSHA := commit("pushed.txt", "pushed predecessor file\n")
	git(work, "checkout", "main")

	git(work, "clone", "--bare", work, bare)
	git(bare, "symbolic-ref", "HEAD", "refs/heads/main")
	git(work, "remote", "add", "origin", bare)
	git(work, "push", "origin", "refs/heads/"+pushedBranch)

	// Simulate a deleted predecessor worktree directory (gone from disk).
	deletedPredWT := filepath.Join(t.TempDir(), "dead-predecessor-wt")

	return runnerResumeGitFixture{
		originURL:     "file://" + bare,
		mainSHA:       mainSHA,
		pushedBranch:  pushedBranch,
		pushedTipSHA:  pushedTipSHA,
		missingBranch: "agent/pred-never-pushed",
		deletedPredWT: deletedPredWT,
	}
}

func newResumeWorkspaceRunner(t *testing.T) (*Runner, *resumeFakeProvider, string, string) {
	t.Helper()
	srv := mockPlatformServer(t)
	t.Cleanup(srv.Close)

	wtParent := t.TempDir()
	wtm, err := worktree.NewManager(worktree.Options{ParentDir: wtParent, RetryDelay: time.Millisecond})
	if err != nil {
		t.Fatalf("worktree.NewManager: %v", err)
	}
	poster, err := result.NewPoster(result.Options{
		PlatformURL: srv.URL,
		WorkerID:    "worker-1",
		AuthToken:   "tok",
		HTTPClient:  srv.Client(),
		BaseDelay:   1,
	})
	if err != nil {
		t.Fatalf("result.NewPoster: %v", err)
	}
	inner, err := stub.New()
	if err != nil {
		t.Fatalf("stub.New: %v", err)
	}
	provider := &resumeFakeProvider{Provider: inner}
	reg := NewRegistry()
	if err := reg.Register(provider); err != nil {
		t.Fatalf("Register: %v", err)
	}
	r, err := New(Options{
		Registry:               reg,
		WorktreeManager:        wtm,
		Poster:                 poster,
		HTTPClient:             srv.Client(),
		SkipBackstop:           true,
		SkipSteering:           true,
		SkipPostSession:        true,
		PreserveWorktreeAlways: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.loginLookup = noHostLogin
	return r, provider, wtParent, srv.URL
}

// TestRunnerResumeWorkspaceEndToEnd pins Requirement 6 across the runner loop
// with a real bare git remote and real worktree.Manager:
//   - Pushed branch exists (predecessor worktree gone) -> successor provisions
//     a brand-new isolated worktree on the pushed branch at its verified tip.
//   - Pushed branch missing without clean-base -> refused before spawning the
//     harness; no worktree created; no silent fallback to base.
//   - Pushed branch missing WITH clean-base -> succeeds in a new isolated
//     worktree off base on a fresh successor branch, records clean-base note in
//     PostSessionWarnings, and never claims unpushed edits were recovered.
//   - Invalid workspace policy -> refused cleanly before spawning the harness.
func TestRunnerResumeWorkspaceEndToEnd(t *testing.T) {
	t.Parallel()
	fix := newRunnerResumeGitFixture(t)

	gitOut := func(t *testing.T, dir string, args ...string) string {
		t.Helper()
		//nolint:gosec // test fixture uses git from PATH.
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	t.Run("pushed branch exists checked out in new isolated worktree", func(t *testing.T) {
		t.Parallel()
		r, provider, wtParent, platformURL := newResumeWorkspaceRunner(t)
		qw := QueuedWork{
			QueuedWork: prompt.QueuedWork{
				SessionID:       "succ-pushed",
				IssueIdentifier: "ENG-101",
				Title:           "Resume pushed branch",
				Repository:      fix.originURL,
			},
			Branch:          fix.pushedBranch,
			PlatformURL:     platformURL,
			WorkerID:        "worker-1",
			AuthToken:       "tok",
			ResolvedProfile: ResolvedProfile{Provider: provider.Name()},
			NativeResume: &agent.NativeResume{
				PredecessorSessionID: "pred-1",
				Harness:              "codex",
				ConversationID:       "thread-1",
				StagedPath:           t.TempDir(),
				Strict:               true,
				PredecessorBranch:    fix.pushedBranch,
				ExpectedBranchTip:    fix.pushedTipSHA,
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		res, err := r.Run(ctx, qw)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.WorktreePath == fix.deletedPredWT {
			t.Fatalf("successor reused dead predecessor worktree path %q", res.WorktreePath)
		}
		if filepath.Dir(res.WorktreePath) != wtParent || filepath.Base(res.WorktreePath) != "succ-pushed" {
			t.Errorf("WorktreePath = %q, want isolated dir under %q", res.WorktreePath, wtParent)
		}
		if head := gitOut(t, res.WorktreePath, "rev-parse", "HEAD"); head != fix.pushedTipSHA {
			t.Errorf("HEAD = %s, want verified pushed tip %s", head, fix.pushedTipSHA)
		}
		if branch := gitOut(t, res.WorktreePath, "symbolic-ref", "--short", "HEAD"); branch != fix.pushedBranch {
			t.Errorf("branch = %q, want %q", branch, fix.pushedBranch)
		}
		if _, statErr := os.Stat(filepath.Join(res.WorktreePath, "pushed.txt")); statErr != nil {
			t.Errorf("expected pushed.txt from predecessor branch: %v", statErr)
		}
		provider.mu.Lock()
		resumedID := provider.resumed
		provider.mu.Unlock()
		if resumedID != "thread-1" {
			t.Errorf("resumed conversation = %q, want thread-1", resumedID)
		}
	})

	t.Run("missing branch without clean-base refuses and never spawns harness", func(t *testing.T) {
		t.Parallel()
		r, provider, wtParent, platformURL := newResumeWorkspaceRunner(t)
		qw := QueuedWork{
			QueuedWork: prompt.QueuedWork{
				SessionID:       "succ-missing-refused",
				IssueIdentifier: "ENG-102",
				Title:           "Resume missing branch",
				Repository:      fix.originURL,
			},
			Branch:          fix.missingBranch,
			PlatformURL:     platformURL,
			WorkerID:        "worker-1",
			AuthToken:       "tok",
			ResolvedProfile: ResolvedProfile{Provider: provider.Name()},
			NativeResume: &agent.NativeResume{
				PredecessorSessionID: "pred-2",
				Harness:              "codex",
				ConversationID:       "thread-2",
				StagedPath:           t.TempDir(),
				Strict:               true,
				PredecessorBranch:    fix.missingBranch,
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		res, err := r.Run(ctx, qw)
		if !errors.Is(err, worktree.ErrResumeBranchMissing) {
			t.Fatalf("Run err = %v, want ErrResumeBranchMissing", err)
		}
		if res.Status != "failed" || res.FailureMode != FailureWorktreeProvision {
			t.Errorf("result = %+v, want failed/%s", res, FailureWorktreeProvision)
		}
		for _, want := range []string{fix.missingBranch, "origin", "unpushed local edits cannot be recovered", "--workspace=clean-base"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("err %q missing %q", err.Error(), want)
			}
		}
		if provider.spawns.Load() != 0 {
			t.Errorf("harness spawned %d times on refused missing branch", provider.spawns.Load())
		}
		provider.mu.Lock()
		resumedID := provider.resumed
		provider.mu.Unlock()
		if resumedID != "" {
			t.Errorf("harness Resume called (%q) on refused missing branch", resumedID)
		}
		if _, statErr := os.Stat(filepath.Join(wtParent, "succ-missing-refused")); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("refused missing branch created worktree directory: %v", statErr)
		}
	})

	t.Run("missing branch with clean-base succeeds on fresh isolated base worktree", func(t *testing.T) {
		t.Parallel()
		r, provider, wtParent, platformURL := newResumeWorkspaceRunner(t)
		qw := QueuedWork{
			QueuedWork: prompt.QueuedWork{
				SessionID:       "succ-clean-base",
				IssueIdentifier: "ENG-103",
				Title:           "Resume clean base",
				Repository:      fix.originURL,
			},
			PlatformURL:     platformURL,
			WorkerID:        "worker-1",
			AuthToken:       "tok",
			ResolvedProfile: ResolvedProfile{Provider: provider.Name()},
			NativeResume: &agent.NativeResume{
				PredecessorSessionID: "pred-3",
				Harness:              "codex",
				ConversationID:       "thread-3",
				StagedPath:           t.TempDir(),
				Strict:               true,
				PredecessorBranch:    fix.missingBranch,
				WorkspacePolicy:      string(conversation.WorkspacePolicyCleanBase),
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		res, err := r.Run(ctx, qw)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if filepath.Dir(res.WorktreePath) != wtParent || filepath.Base(res.WorktreePath) != "succ-clean-base" {
			t.Errorf("WorktreePath = %q, want isolated dir under %q", res.WorktreePath, wtParent)
		}
		if head := gitOut(t, res.WorktreePath, "rev-parse", "HEAD"); head != fix.mainSHA {
			t.Errorf("HEAD = %s, want clean base %s", head, fix.mainSHA)
		}
		if branch := gitOut(t, res.WorktreePath, "symbolic-ref", "--short", "HEAD"); branch != "agent/succ-clean-base" {
			t.Errorf("branch = %q, want fresh successor branch agent/succ-clean-base", branch)
		}
		if _, statErr := os.Stat(filepath.Join(res.WorktreePath, "pushed.txt")); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("clean-base worktree unexpectedly contains pushed.txt")
		}
		foundCleanBaseWarning := false
		for _, w := range res.PostSessionWarnings {
			if strings.Contains(w, fix.missingBranch) && strings.Contains(w, "not recovered") {
				foundCleanBaseWarning = true
			}
			if strings.Contains(strings.ToLower(w), "edits recovered") {
				t.Errorf("warning falsely claims edits were recovered: %q", w)
			}
		}
		if !foundCleanBaseWarning {
			t.Errorf("PostSessionWarnings = %v, want explicit clean-base note stating unpushed edits were not recovered", res.PostSessionWarnings)
		}
		provider.mu.Lock()
		resumedID := provider.resumed
		provider.mu.Unlock()
		if resumedID != "thread-3" {
			t.Errorf("resumed conversation = %q, want thread-3", resumedID)
		}
	})

	t.Run("invalid workspace policy refused cleanly", func(t *testing.T) {
		t.Parallel()
		r, provider, _, platformURL := newResumeWorkspaceRunner(t)
		qw := QueuedWork{
			QueuedWork: prompt.QueuedWork{
				SessionID:       "succ-bad-policy",
				IssueIdentifier: "ENG-104",
				Title:           "Resume invalid policy",
				Repository:      fix.originURL,
			},
			PlatformURL:     platformURL,
			WorkerID:        "worker-1",
			AuthToken:       "tok",
			ResolvedProfile: ResolvedProfile{Provider: provider.Name()},
			NativeResume: &agent.NativeResume{
				PredecessorSessionID: "pred-4",
				Harness:              "codex",
				ConversationID:       "thread-4",
				StagedPath:           t.TempDir(),
				Strict:               true,
				PredecessorBranch:    fix.pushedBranch,
				WorkspacePolicy:      "force-reuse",
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		res, err := r.Run(ctx, qw)
		if !errors.Is(err, worktree.ErrInvalidWorkspacePolicy) {
			t.Fatalf("Run err = %v, want ErrInvalidWorkspacePolicy", err)
		}
		if res.Status != "failed" || res.FailureMode != FailureWorktreeProvision {
			t.Errorf("result = %+v, want failed/%s", res, FailureWorktreeProvision)
		}
		if provider.spawns.Load() != 0 {
			t.Errorf("harness spawned on invalid workspace policy")
		}
	})
}
