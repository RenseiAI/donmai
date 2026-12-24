package runner

import (
	"context"
	"fmt"
	"strings"

	"github.com/RenseiAI/donmai/runtime/workarea"
)

// reviewsPullRequestHead reports whether the session reviews a dispatched pull
// request, and so has to start at that pull request's head commit. The checkout
// cannot be left to the reviewer: a review session may run without a shell, or
// in a sandbox that cannot write .git, and would then read the default branch
// or give up. Other work dispatched with a pull request record keeps its branch
// point.
func reviewsPullRequestHead(qw QueuedWork) bool {
	return qw.PullRequest != nil && qw.requiresReviewVerdict()
}

// requireReviewedHead refuses a review whose checkout is not at the dispatched
// head. In a declared workarea it reads the repository the pull request belongs
// to. A re-entered workarea is left alone: an earlier attempt of this session
// started at the head, and may have moved on from it.
func (r *Runner) requireReviewedHead(ctx context.Context, qw QueuedWork, worktreePath string, declaration *workarea.NormalizedDeclaration, declaredPaths map[string]string) error {
	if receipt, err := r.wt.Result(qw.SessionID); err == nil && receipt.Reentered {
		return nil
	}
	pr := qw.PullRequest
	path := worktreePath
	if declaration != nil {
		path = ""
		for _, repository := range declaration.Repositories {
			if pr.BindsToRepository(repository.Source.Repository) == nil {
				path = declaredPaths[repository.Name]
				break
			}
		}
		if path == "" {
			return fmt.Errorf("runner: cannot review pull request #%d at %s: the session has no checkout of %s/%s",
				pr.Number, pr.HeadSHA, pr.Owner, pr.Repo)
		}
	}
	head, err := captureHeadSHA(ctx, path)
	if err != nil {
		return fmt.Errorf("runner: read the checkout of pull request #%d: %w", pr.Number, err)
	}
	if !strings.EqualFold(head, pr.HeadSHA) {
		return fmt.Errorf("runner: cannot review pull request #%d: the checkout is at %s, not at the dispatched head %s", pr.Number, head, pr.HeadSHA)
	}
	return nil
}
