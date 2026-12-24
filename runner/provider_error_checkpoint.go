package runner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/tempown"
)

// Limits of a WIP checkpoint. Together with the local rescue after them they
// stay well under ten minutes: the session's heartbeats have ended by then, so
// the platform hears nothing of it until its result is posted. Variables so a
// test can prove them without waiting for them.
var (
	// checkpointSaveTimeout bounds the local part: staging the working state
	// and searching it for secrets.
	checkpointSaveTimeout = 2 * time.Minute
	// checkpointPushTimeout bounds the push, separately, so that a slow local
	// part leaves the push its time.
	checkpointPushTimeout = 2 * time.Minute
)

// checkpointWaitDelay bounds how long a git command waits for its output after
// the timeout killed git: a filter that outlives git keeps the output open
// otherwise.
const checkpointWaitDelay = 2 * time.Second

// checkpointProviderError preserves a failed provider-error session on a WIP
// branch the platform can retry from. Best-effort only: any failure is logged
// and recorded as a warning on res, but the original provider-error result
// stays authoritative.
//
// Only work that owes a commit is checkpointed. A verdict-only session's
// checkout holds scratch, never a deliverable — the backstop never commits or
// pushes it either — and a session that changed nothing has nothing to keep.
// Both are resumable without a checkpoint: a retry from the dispatch loses
// nothing.
func (r *Runner) checkpointProviderError(qw QueuedWork, res *Result) {
	if res == nil || res.Status != "failed" || res.FailureMode != FailureProviderError || res.Resumable || res.ResumeCheckpoint != nil {
		return
	}
	if !qw.requiresPR() {
		res.Resumable = true
		return
	}
	target, ok := providerErrorCheckpointTarget(res)
	if !ok {
		return
	}
	checkpoint, warnings, err := createProviderErrorCheckpoint(context.Background(), qw, target)
	res.PostSessionWarnings = append(res.PostSessionWarnings, warnings...)
	if err != nil {
		warning := fmt.Sprintf("provider-error WIP checkpoint failed: %v", err)
		res.PostSessionWarnings = append(res.PostSessionWarnings, warning)
		r.logger.Warn("provider-error WIP checkpoint failed",
			"sessionId", qw.SessionID,
			"path", target.path,
			"err", err,
		)
		return
	}
	res.Resumable = true
	if checkpoint == nil {
		r.logger.Info("provider-error session left no work of its own; resumable without a WIP checkpoint",
			"sessionId", qw.SessionID,
		)
		return
	}
	res.ResumeCheckpoint = checkpoint
	r.logger.Info("provider-error WIP checkpoint pushed",
		"sessionId", qw.SessionID,
		"branch", checkpoint.Branch,
		"commitSha", checkpoint.CommitSHA,
	)
}

// providerErrorCheckpointTarget chooses the repository-shaped checkout the WIP
// branch contract can currently represent. The result wire is singular, so a
// multi-repository workarea checkpoints the selected checkout (WorktreePath)
// when it is mutable; a non-selected mutable leaf keeps the existing local
// rescue path until the result contract grows per-repository checkpointing.
func providerErrorCheckpointTarget(res *Result) (rescueTarget, bool) {
	if res == nil || len(res.rescueTargets) == 0 {
		return rescueTarget{}, false
	}
	if res.WorktreePath != "" {
		clean := filepath.Clean(res.WorktreePath)
		for _, target := range res.rescueTargets {
			if filepath.Clean(target.path) == clean {
				return target, true
			}
		}
	}
	if len(res.rescueTargets) == 1 {
		return res.rescueTargets[0], true
	}
	return rescueTarget{}, false
}

// createProviderErrorCheckpoint pushes the session's work to wip/<session>:
// the uncommitted working state as one commit on HEAD, or HEAD itself when
// the session committed but left nothing uncommitted. It returns nil when the
// session produced nothing — no change of its own and HEAD still at the
// commit it started on — so no branch is pushed for it.
//
// No local branch is written: the commit is pushed by name, so no ref the
// checkout or another session owns can be moved, and none is left behind in
// a shared repository. The push is never forced and skips repository hooks:
// a WIP checkpoint is unverified by definition, and a pre-push hook (a test
// suite) would outlast the timeout.
func createProviderErrorCheckpoint(ctx context.Context, qw QueuedWork, target rescueTarget) (*agent.ResumeCheckpoint, []string, error) {
	branch := "wip/" + qw.SessionID
	checkpoint, warnings, err := createWIPCheckpoint(ctx, qw, target, "refs/heads/"+branch)
	if err != nil || checkpoint == nil {
		return nil, warnings, err
	}
	return &agent.ResumeCheckpoint{Branch: branch, CommitSHA: checkpoint.CommitSHA}, warnings, nil
}

// createWIPCheckpoint saves the session's work as a commit and pushes it to
// ref. It returns nil when there is nothing to push, or when a warning says
// why the work must stay on this host.
func createWIPCheckpoint(ctx context.Context, qw QueuedWork, target rescueTarget, ref string) (*agent.WIPRef, []string, error) {
	saveCtx, cancel := context.WithTimeout(ctx, checkpointSaveTimeout)
	defer cancel()
	commitSHA, warnings, err := saveWIPCommit(saveCtx, qw, target, ref)
	if err != nil {
		if saveCtx.Err() != nil {
			err = fmt.Errorf("saving the working state did not finish within its limit of %s: %w", checkpointSaveTimeout, err)
		}
		return nil, warnings, err
	}
	if commitSHA == "" {
		return nil, warnings, nil
	}
	if err := runGitStep(ctx, target.path, gitIdentityFromSession(qw), "the upload of the WIP checkpoint",
		checkpointPushTimeout, "push", "--no-verify", "--no-follow-tags", "origin", commitSHA+":"+ref); err != nil {
		return nil, warnings, fmt.Errorf("push WIP ref %q: %w", ref, err)
	}
	return &agent.WIPRef{Ref: ref, CommitSHA: commitSHA}, warnings, nil
}

// saveWIPCommit returns the commit that holds the session's work and may be
// pushed to ref, or "" when there is none.
func saveWIPCommit(ctx context.Context, qw QueuedWork, target rescueTarget, ref string) (string, []string, error) {
	if _, err := os.Stat(target.path); err != nil {
		return "", nil, fmt.Errorf("stat checkout: %w", err)
	}
	head, err := captureHeadSHA(ctx, target.path)
	if err != nil {
		return "", nil, err
	}
	checkpointHead := head
	var warnings []string

	status, err := checkpointGitStdout(ctx, target.path, nil,
		"-c", "core.quotePath=false", "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return "", warnings, fmt.Errorf("git status: %w", err)
	}
	changed := target.meaningfulPaths(porcelainPaths(status))
	if len(changed) > 0 {
		commitSHA, dropped, skipped, commitErr := checkpointDirtyWorktree(ctx, target, head, qw)
		warnings = append(warnings, dropped...)
		if commitErr != nil {
			return "", warnings, commitErr
		}
		if skipped {
			return "", warnings, nil
		}
		if commitSHA != "" {
			checkpointHead = commitSHA
		}
	}
	if checkpointHead == head {
		committed, err := sessionCommitted(ctx, target, head)
		if strings.HasPrefix(ref, "refs/wip/") {
			var commits []string
			commits, err = unpushedCommits(ctx, target)
			committed = len(commits) > 0
		}
		if err != nil {
			return "", warnings, err
		}
		if !committed {
			return "", warnings, nil
		}
	}
	// The push publishes the committed history as well as any dirty delta
	// just checkpointed on top of it: the same name+content filter gates
	// the committed range, so a secret the session committed (rather than
	// left dirty) never leaves the host through the reserved ref. A denied
	// range skips the remote checkpoint with a warning; the local rescue
	// patch still preserves everything.
	denied, derr := checkpointHistoryDenied(ctx, target, checkpointHead, wipCheckpointSecretValues(qw))
	if derr != nil {
		return "", warnings, derr
	}
	if len(denied) > 0 {
		warnings = append(warnings, fmt.Sprintf("WIP checkpoint skipped: unpushed history holds secret-bearing path %s; work preserved locally", quoteWIPPaths(denied)))
		return "", warnings, nil
	}
	return checkpointHead, warnings, nil
}

// sessionCommitted reports whether HEAD carries commits the session made: it
// moved off the commit the checkout was provisioned at, or, when that commit
// is unknown, it holds commits no remote-tracking ref has.
func sessionCommitted(ctx context.Context, target rescueTarget, head string) (bool, error) {
	if target.base != "" {
		return head != target.base, nil
	}
	unpushed, err := unpushedCommits(ctx, target)
	if err != nil {
		return false, err
	}
	return len(unpushed) > 0, nil
}

func checkpointDirtyWorktree(ctx context.Context, target rescueTarget, head string, qw QueuedWork) (string, []string, bool, error) {
	worktreePath := target.path
	indexDir, err := tempown.MkdirTemp("", tempown.PrefixCheckpointIndex)
	if err != nil {
		return "", nil, false, fmt.Errorf("create scratch index dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(indexDir) }()
	index := filepath.Join(indexDir, "index")
	env := append([]string{
		"GIT_INDEX_FILE=" + index,
		"GIT_LITERAL_PATHSPECS=1",
	}, gitIdentityEnv(qw)...)
	if err := seedScratchIndex(index, func(args ...string) (string, error) {
		return checkpointGitStdout(ctx, worktreePath, env, args...)
	}); err != nil {
		return "", nil, false, fmt.Errorf("seed scratch index: %w", err)
	}
	if _, err := checkpointGitStdout(ctx, worktreePath, env, "add", "-A", "--", "."); err != nil {
		return "", nil, false, fmt.Errorf("stage working state: %w", err)
	}
	staged, err := checkpointGitStdout(ctx, worktreePath, env,
		"-c", "core.quotePath=false", "diff", "--cached", "--name-status", "--no-renames", "-z", "HEAD")
	if err != nil {
		return "", nil, false, fmt.Errorf("list staged working state: %w", err)
	}
	var excluded []string
	var survivors []string
	fields := strings.Split(staged, "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		status, path := fields[i], fields[i+1]
		if path == "" {
			continue
		}
		// A deleted tracked path removes the path from the checkpoint tree:
		// there is no blob to scan, so deletions never skip the checkpoint.
		// Name-denied deletions are dropped the same way: the tree omits the
		// file either way, so resurrecting it via reset would leak the secret
		// the deletion removes.
		if strings.HasPrefix(status, "D") {
			continue
		}
		if target.excludesFromWIPCheckpoint(path) {
			excluded = append(excluded, path)
		} else {
			survivors = append(survivors, path)
		}
	}
	// Content gate, fail closed on the whole checkpoint: every surviving blob
	// is scanned for the session's own secret values and for common token
	// shapes before it may enter the pushed tree. A hit or an unscannable
	// blob (over the size cap, binary, unreadable) skips the remote
	// checkpoint entirely with a warning that names the path, never the
	// value; the local rescue patch still preserves everything. Name-denied
	// paths above are dropped from the scratch index so ordinary credential
	// files do not block real work; content and unscannable paths are not
	// dropped file-by-file because a partial filtered push still publishes
	// the range the filter missed.
	values := wipCheckpointSecretValues(qw)
	var warnings []string
	var blocked []string
	for _, path := range survivors {
		hit, serr := stagedBlobHasSecret(ctx, worktreePath, env, path, values)
		if serr != nil || hit {
			blocked = append(blocked, path)
		}
	}
	if len(blocked) > 0 {
		warnings = append(warnings, fmt.Sprintf("WIP checkpoint skipped: dirty work holds secret-bearing path %s; work preserved locally", quoteWIPPaths(blocked)))
		return "", warnings, true, nil
	}
	for i := 0; i < len(excluded); i += rescueResetBatch {
		batch := excluded[i:min(i+rescueResetBatch, len(excluded))]
		if _, err := checkpointGitStdout(ctx, worktreePath, env, append([]string{"reset", "-q", "HEAD", "--"}, batch...)...); err != nil {
			return "", warnings, false, fmt.Errorf("drop non-work paths from scratch index: %w", err)
		}
	}
	tree, err := checkpointGitStdout(ctx, worktreePath, env, "write-tree")
	if err != nil {
		return "", warnings, false, fmt.Errorf("write working-state tree: %w", err)
	}
	tree = strings.TrimSpace(tree)
	if tree == "" {
		return "", warnings, false, fmt.Errorf("write working-state tree: empty tree id")
	}
	headTree, err := checkpointGitStdout(ctx, worktreePath, nil, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return "", warnings, false, fmt.Errorf("resolve HEAD tree: %w", err)
	}
	if tree == strings.TrimSpace(headTree) {
		return "", warnings, false, nil
	}
	commitSHA, err := checkpointGitStdout(ctx, worktreePath, env,
		"commit-tree", tree, "-p", head, "-m", "WIP checkpoint")
	if err != nil {
		return "", warnings, false, fmt.Errorf("commit scratch tree: %w", err)
	}
	commitSHA = strings.TrimSpace(commitSHA)
	if !headSHARE.MatchString(commitSHA) {
		return "", warnings, false, fmt.Errorf("commit scratch tree: unexpected output %q", commitSHA)
	}
	return commitSHA, warnings, false, nil
}

func gitIdentityFromSession(qw QueuedWork) gitIdentity {
	env := buildSessionEnv(qw)
	return gitIdentity{Name: env["GIT_AUTHOR_NAME"], Email: env["GIT_AUTHOR_EMAIL"]}
}

func gitIdentityEnv(qw QueuedWork) []string {
	id := gitIdentityFromSession(qw)
	return id.envOverrides()
}

// checkpointGitStdout also bounds pipes held open by checkout filters or hooks.
func checkpointGitStdout(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := gitCommand(ctx, dir, gitIdentity{}, args...)
	cmd.Env = append(cmd.Env, env...)
	cmd.WaitDelay = checkpointWaitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git checkpoint: %w (output: %s)", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
