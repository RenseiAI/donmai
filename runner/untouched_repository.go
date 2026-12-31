package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/runtime/workarea"
)

// A session with several mutable repositories owes a pull request for each of
// them. The one exception is a repository the session provably never changed.
// Everything that is not proven keeps the pull request owed: a state Git
// could not read, a warning, a timeout, or a start that was not recorded.

const (
	originBranches = "refs/remotes/origin/"
	// untouchedCheckTimeout bounds the check of one checkout.
	untouchedCheckTimeout = time.Minute
)

// excuseUntouched records on res whether every pull request the session still
// owes is for a repository it never changed, while a repository it did change
// has the session's own pull request. A session that already failed keeps its
// failure.
func (r *Runner) excuseUntouched(ctx context.Context, qw QueuedWork, res *Result, branch string, declaration *workarea.NormalizedDeclaration) {
	if declaration == nil || !qw.requiresPR() || res.FailureMode != "" || res.Status == "failed" || res.untouchedMissing {
		return
	}
	if len(missingMutablePullRequests(res, *declaration)) > 0 {
		res.untouchedMissing = r.onlyUntouchedMissing(ctx, qw, res, branch, *declaration)
	}
}

func (r *Runner) onlyUntouchedMissing(ctx context.Context, qw QueuedWork, res *Result, branch string, declaration workarea.NormalizedDeclaration) bool {
	if res.PullRequestURL == "" && declaration.Selected.Authority != workarea.RepositoryMutable {
		return false
	}
	pullRequests := declaredPullRequests(res, declaration)
	delivered := false
	for _, repository := range declaration.Repositories {
		if repository.Authority != workarea.RepositoryMutable {
			continue
		}
		var target rescueTarget
		for _, t := range res.rescueTargets {
			if t.name == repository.Name {
				target = t
			}
		}
		selected := repository.Name == declaration.Selected.Name
		changed := target.untouched(ctx, len(repository.Source.Paths) > 0)
		switch url := pullRequests[repository.Name]; {
		case url == "" || selected && res.PullRequestURL == "":
			if changed != nil {
				r.logger.Debug("repository still needs its pull request",
					"sessionId", qw.SessionID, "repository", repository.Name, "reason", changed)
				return false
			}
		case changed != nil && !delivered:
			delivered = r.ownPullRequest(ctx, qw, res, branch, declaration, repository, target.path, url)
		}
	}
	return delivered
}

// ownPullRequest reports whether url is the session's own pull request for
// repository. One named in a manifest is only a claim, and one that belongs to
// somebody else can be checked out, so a commit must have been made here too.
func (r *Runner) ownPullRequest(ctx context.Context, qw QueuedWork, res *Result, branch string, declaration workarea.NormalizedDeclaration, repository workarea.NormalizedRepository, path, url string) bool {
	if res.BackstopReport != nil {
		for _, backstop := range res.BackstopReport.Repositories {
			if backstop.Name == repository.Name && backstop.Report.PRCreated {
				return true
			}
		}
	}
	if made, err := (rescueTarget{path: path}).committed(ctx); err != nil || !made {
		return false
	}
	declaration.Selected = repository
	verifier := r.newSessionPullRequestVerifier(ctx, qw, &declaration, path, branch, "", false)
	outcome, _, _ := verifier.verify(ctx, url)
	return outcome == candidateAccepted
}

// recordStartRefs records every branch, tag and remote-tracking branch of the
// checkouts before the agent runs. A session with one mutable repository has
// none to excuse, and a re-entered one no longer knows its start.
func (r *Runner) recordStartRefs(ctx context.Context, res *Result, sessionID string) {
	if len(res.rescueTargets) < 2 {
		return
	}
	if provisioned, err := r.wt.Result(sessionID); err != nil || provisioned.Reentered {
		return
	}
	for i := range res.rescueTargets {
		target := &res.rescueTargets[i]
		refsCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if refs, err := target.upstreamStart(refsCtx); err == nil {
			target.startRefs = refs
		}
		cancel()
	}
}

// upstreamStart returns the checkout's refs when its HEAD is upstream's: on a
// branch of origin or on a tag. A checkout that was restored from another host
// has neither, and can start on commits of an earlier session.
func (t rescueTarget) upstreamStart(ctx context.Context) (map[string]string, error) {
	own, err := t.read(ctx, "rev-list", "--max-count=1", "HEAD", "--not", "--tags", "--glob="+originBranches+"*")
	if err != nil {
		return nil, err
	}
	if own != "" {
		return nil, errors.New("it starts on commits that are not upstream")
	}
	return t.refs(ctx)
}

// untouched returns nil when the checkout holds nothing of the session's own,
// else what was found or could not be checked.
func (t rescueTarget) untouched(ctx context.Context, sparse bool) error {
	if t.base == "" || t.startRefs == nil {
		return errors.New("its start was not recorded")
	}
	ctx, cancel := context.WithTimeout(ctx, untouchedCheckTimeout)
	defer cancel()

	// Linked worktrees and submodules have files and branches of their own.
	for _, dir := range []string{"worktrees", "modules"} {
		if _, err := os.Lstat(filepath.Join(t.path, ".git", dir)); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("it has %s", dir)
		}
	}

	// The options override settings that hide changes; with sparse checkout
	// on, a skip-worktree file that is present is compared as well.
	status, err := t.read(ctx, "--no-optional-locks", "-c", "core.fileMode=true", "-c", "core.fsmonitor=false", "-c", "core.sparseCheckout=true",
		"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return err
	}
	if status != "" {
		return errors.New("it has uncommitted changes")
	}
	files, err := t.read(ctx, "ls-files", "-v", "-z")
	if err != nil {
		return err
	}
	for entry := range strings.SplitSeq(files, "\x00") {
		// A lower-case tag is assume-unchanged, S is skip-worktree.
		if entry != "" && (entry[0] >= 'a' && entry[0] <= 'z' || entry[0] == 'S' && !sparse) {
			return errors.New("it has files hidden from git status")
		}
	}

	refs, err := t.refs(ctx)
	if err != nil {
		return err
	}
	// Commits are upstream's when a branch of origin that was there at the
	// start has them. What the session pushed says nothing about a pull
	// request, and a branch that is new since then may be its own.
	commits := []string{"rev-list", "--max-count=1", "HEAD"}
	upstream := []string{"--not", t.base, "--exclude=" + originBranches + "HEAD"}
	for ref, commit := range refs {
		start, known := t.startRefs[ref]
		if known && start == commit || ref == originBranches+"HEAD" {
			continue
		}
		fetched := false
		if strings.HasPrefix(ref, originBranches) {
			if fetched, err = t.onlyFetched(ctx, ref); err != nil {
				return err
			}
			if !known || !fetched {
				upstream = append(upstream, "--exclude="+ref)
			}
		}
		if !fetched {
			commits = append(commits, commit)
		}
	}
	own, err := t.read(ctx, append(append(commits, upstream...), "--glob="+originBranches+"*")...)
	if err != nil {
		return err
	}
	if own != "" {
		return errors.New("it has commits that are not upstream")
	}
	made, err := t.committed(ctx)
	if err != nil {
		return err
	}
	if made {
		return errors.New("a commit was made in it")
	}
	return nil
}

// ownCommit matches the reflog entry of a commit made in the checkout.
var ownCommit = regexp.MustCompile(`(?m)^(commit|cherry-pick|revert|am)\b|: Merge made |\(pick\)`)

// committed reports whether a commit was made in the checkout. One that was
// pushed by address and fetched back looks like upstream's everywhere else.
func (t rescueTarget) committed(ctx context.Context) (bool, error) {
	moves, err := t.read(ctx, "reflog", "show", "--all", "--format=%gs")
	if err == nil && moves == "" {
		err = errors.New("it has no reflog")
	}
	return ownCommit.MatchString(moves), err
}

// refs lists the checkout's refs with the object each one names.
func (t rescueTarget) refs(ctx context.Context) (map[string]string, error) {
	out, err := t.read(ctx, "for-each-ref", "--format=%(refname) %(objectname)")
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for line := range strings.Lines(out) {
		if ref, object, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			refs[ref] = object
		}
	}
	return refs, nil
}

// onlyFetched reports whether every recorded move of a remote-tracking branch
// was a fetch. A push moves it too.
func (t rescueTarget) onlyFetched(ctx context.Context, ref string) (bool, error) {
	out, err := t.read(ctx, "reflog", "show", "--format=%gs", ref)
	if err != nil || out == "" {
		return false, err
	}
	for move := range strings.Lines(out) {
		if !strings.HasPrefix(move, "fetch") && !strings.HasPrefix(move, "pull") {
			return false, nil
		}
	}
	return true, nil
}

// read runs one git command and takes any warning for a failure: git skips
// what it cannot read, warns, and still exits with success.
func (t rescueTarget) read(ctx context.Context, args ...string) (string, error) {
	var out bytes.Buffer
	warning, err := gitExecWarn(ctx, t.path, nil, &out, args...)
	if err != nil {
		return "", err
	}
	if warning != "" {
		return "", errors.New(firstLine(warning))
	}
	return out.String(), nil
}
