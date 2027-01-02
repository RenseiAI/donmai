package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/RenseiAI/donmai/internal/gitexec"
	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
	"github.com/RenseiAI/donmai/runtime/workarea"
)

// originRemote is the remote `git clone` creates. Fetching by remote NAME
// rather than by URL is what makes "the same credentialed remote the clone
// used" literally true: the URL stored under it is the one the clone
// succeeded with, including the userinfo-stripped rewrite the credential
// seam performs (see provisionOnceWithReference).
const originRemote = "origin"

// Sentinel errors for dispatched-pull-request provisioning. All of them are
// deterministic — isRetriable refuses them, so a session fails once with a
// stated reason instead of burning three spawn attempts on an outcome that
// cannot change.
var (
	// ErrPullRequestFetch is returned when the pull request's head could not
	// be brought into the clone at all: the ref does not exist (closed and
	// pruned, wrong number, a forge that does not publish refs/pull/*), the
	// remote refused the fetch, or the fetched ref will not resolve.
	ErrPullRequestFetch = errors.New("runtime/worktree: fetch pull request head")

	// ErrPullRequestRepositoryMismatch is returned when the record is bound to
	// a different repository than the one this session clones. It is raised
	// BEFORE any git command: the fetch would otherwise be the first thing to
	// notice, by which point the session has already reached out with a
	// credential on behalf of a record it should have refused.
	//
	// It is the comparison's own sentinel rather than a second one wrapping
	// it, so a caller can classify with either package's name and the stated
	// reason says the thing once.
	ErrPullRequestRepositoryMismatch = workarea.ErrPullRequestRepositoryMismatch

	// ErrPullRequestHeadMismatch is returned when the fetched tip is a
	// different commit from the one the dispatch recorded — the pull request
	// moved between dispatch and provisioning. It is NOT a transport failure
	// and must never be retried into success: the session is refused so no
	// review, approval or follow-up commit is attributed to a head nobody
	// chose.
	ErrPullRequestHeadMismatch = errors.New("runtime/worktree: pull request head moved after dispatch")

	// ErrPullRequestCheckout is returned when the verified head is in the
	// clone but could not be checked out.
	ErrPullRequestCheckout = errors.New("runtime/worktree: check out pull request head")
)

// fetchPullRequestHead materializes spec.PullRequest into a freshly cloned
// workarea and proves the result is the exact commit the dispatch recorded.
// It is a no-op when the spec carries no pull-request record, which keeps every
// pre-existing clone byte-identical.
//
// The sequence is deliberate:
//
//  1. Validate the record. A malformed number, head commit or local ref, or a
//     record with no owner/repo, is refused before any git invocation, so
//     nothing attacker-shaped can reach a refspec.
//  2. Check the record's owner/repo against the repository this session
//     clones. A record naming a different repository is refused here, still
//     before any git command — the session never reaches out on its behalf,
//     and there is no path by which another remote or another credential
//     could be used: step 3 fetches from `origin` and nothing else.
//  3. Fetch refs/pull/<n>/head into the record's local ref, over `origin`.
//     The forge serves that ref read-only from the BASE repository, so it
//     resolves with the credential the clone already used even when the head
//     lives on a fork. No token is minted, and none is handed to the agent.
//  4. Resolve the local ref and compare it byte-for-byte with the recorded
//     head. A difference fails the session naming BOTH commits.
//  5. Require the recorded base commit to be reachable. It is not fetched
//     separately and there is no fallback to baseRef.
//
// Errors are wrapped so the runner's existing clone-failure channel carries
// them verbatim into the session's stated failure reason. No credential is
// ever formatted into a message: git output is included, but the remote is
// named as "origin" and the repository URL — which may embed userinfo — is
// not.
func (m *Manager) fetchPullRequestHead(ctx context.Context, dst string, spec ProvisionSpec) error {
	pr := spec.PullRequest
	if pr == nil {
		return nil
	}
	if err := pr.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrPullRequestFetch, err)
	}
	if err := pr.BindsToRepository(spec.RepoURL); err != nil {
		return fmt.Errorf("runtime/worktree: refusing to provision pull request #%d: %w", pr.Number, err)
	}
	localRef := pr.ResolvedLocalRef()
	remoteRef := pr.RemoteHeadRef()

	observer := m.progressObserverFor(spec)
	var headers []string
	// Fetch retries can mint different headers and report the first failure.
	detail := func(out []byte) string {
		//nolint:gosec // Fixed local git query in the provisioned clone.
		origin, _ := exec.CommandContext(ctx, "git", "-C", dst, "remote", "get-url", originRemote).Output()
		return gitexec.FailureDetail(string(out), gitexec.FailureSecrets(string(origin), spec.RepoURL, headers...)...)
	}
	fetchOut, fetchErr := m.runRemoteWithCredentialRetry(ctx, spec.SessionID, "fetch", m.credentialPropagationDelays(), func() ([]byte, error) {
		out, header, err := m.runGitWithProgressHeader(ctx, spec.RepoURL, ProgressPhaseFetch, true, observer,
			"-C", dst, "fetch", "--no-tags", originRemote,
			"+"+remoteRef+":"+localRef)
		headers = append(headers, header)
		if err != nil && isCredentialPropagationError(out) {
			err = fmt.Errorf("%w: %w", ErrCredentialPropagation, err)
		}
		return out, err
	})
	if fetchErr != nil {
		return fmt.Errorf("%w: pull request #%d %s into %s: %w (%s)",
			ErrPullRequestFetch, pr.Number, remoteRef, localRef, fetchErr, detail(fetchOut))
	}

	out, header, err := m.runGitWithHeader(ctx, "", "-C", dst, "rev-parse", "--verify", "--end-of-options", localRef+"^{commit}")
	if err != nil {
		headers = append(headers, header)
		return fmt.Errorf("%w: resolve %s after fetching pull request #%d: %w (%s)",
			ErrPullRequestFetch, localRef, pr.Number, err, detail(out))
	}
	fetched := strings.TrimSpace(string(out))
	if !strings.EqualFold(fetched, pr.HeadSHA) {
		return fmt.Errorf("%w: pull request #%d dispatched at head %s but %s now resolves to %s; refusing to run against a head the dispatch did not choose",
			ErrPullRequestHeadMismatch, pr.Number, pr.HeadSHA, localRef, detail(out))
	}

	if err := m.requirePullRequestBase(ctx, dst, pr); err != nil {
		return err
	}
	m.logger.Debug("dispatched pull request head fetched and verified",
		"sessionId", spec.SessionID, "pullRequest", pr.Number, "localRef", localRef, "headSha", pr.HeadSHA)
	return nil
}

// checkoutPullRequestHead checks out the head fetchPullRequestHead verified. It
// names the commit and not the fetched ref, so nothing that moves the ref can
// change what the session starts on.
func (m *Manager) checkoutPullRequestHead(ctx context.Context, dst string, pr *workarea.PullRequestV1) error {
	out, err := m.runGit(ctx, "", "-C", dst, "checkout", "--detach", pr.HeadSHA, "--")
	if err != nil {
		return fmt.Errorf("%w: pull request #%d at %s: %w (%s)", ErrPullRequestCheckout, pr.Number, pr.HeadSHA, err, gitDetail(out))
	}
	return nil
}

// requirePullRequestBase requires the recorded base commit to be reachable in
// the clone once the head has been fetched. It is NOT fetched separately and
// there is deliberately no fallback to baseRef: a base commit the clone cannot
// see at this point means the base was rewritten since dispatch, and fetching
// the base branch's CURRENT tip instead would silently substitute a different
// comparison point — a diff, and any review resting on it, against something
// nobody chose. Failing names the commit so the dispatch can be redone.
//
// A record with no BaseSHA skips this entirely: the base is context for a diff,
// and a work source that does not name one is not asking for it.
func (m *Manager) requirePullRequestBase(ctx context.Context, dst string, pr *workarea.PullRequestV1) error {
	if pr.BaseSHA == "" {
		return nil
	}
	if m.hasCommit(ctx, dst, pr.BaseSHA) {
		return nil
	}
	return fmt.Errorf("%w: pull request #%d base commit %s (%s) is not reachable in the clone after fetching the head; the base moved after dispatch",
		ErrPullRequestFetch, pr.Number, pr.BaseSHA, baseRefLabel(pr))
}

// baseRefLabel names the base branch in a failure reason, or says plainly that
// the record did not carry one.
func baseRefLabel(pr *workarea.PullRequestV1) string {
	if ref := strings.TrimSpace(pr.BaseRef); ref != "" {
		return "baseRef " + ref
	}
	return "no baseRef recorded"
}

// hasCommit reports whether an object id names a commit already present in the
// clone. It is a pure local lookup — no remote, no credential.
func (m *Manager) hasCommit(ctx context.Context, dst, commit string) bool {
	_, err := m.runGit(ctx, "", "-C", dst, "cat-file", "-e", commit+"^{commit}")
	return err == nil
}

// HasGitAuth reports whether the manager was configured with a per-invocation
// GitAuth callback. Callers that perform post-provision remote operations on
// the worktree can check this and route fetches through FetchBranch so they
// receive the same scoped authorization and credential-propagation retries.
func (m *Manager) HasGitAuth() bool {
	return m != nil && m.gitAuth != nil
}

// FetchBranch uses the dispatched address for both authentication and fetch,
// independently of the origin stored by a single-branch clone.
func (m *Manager) FetchBranch(ctx context.Context, dst, repoURL, sessionID, branch string) ([]byte, error) {
	remote, _ := gitexec.CleanURL(repoURL)
	if !m.HasGitAuth() || remote == "" || branch == "" {
		return nil, errors.New("runtime/worktree: missing managed branch fetch parameters")
	}
	refSpec := "+refs/heads/" + branch + ":refs/remotes/origin/" + branch
	var headers []string
	out, err := m.runRemoteWithCredentialRetry(ctx, sessionID, "fetch", m.credentialPropagationDelays(), func() ([]byte, error) {
		header, suppress, err := m.gitAuth(ctx, remote)
		if err != nil {
			return nil, errors.New("runtime/worktree: cannot resolve branch fetch authorization")
		}
		headers = append(headers, header)
		env := gitexec.HardenedEnv([]string{"GIT_CONFIG_PARAMETERS="}, suppress, gitexec.Auth{Header: header, RemoteURL: remote, ResetScoped: true})
		return m.envRunner(ctx, env, "git", "-C", dst, "fetch", "--no-tags", "--", remote, refSpec)
	})
	if err != nil && isCredentialPropagationError(out) {
		err = fmt.Errorf("%w: %w", ErrCredentialPropagation, err)
	}
	return []byte(gitexec.StripCredentials(string(out), gitexec.FailureSecrets("", repoURL, headers...)...)), err
}

// ContinuedBranchTip reads the dispatched remote outside the agent checkout.
// Without managed authentication it uses the worker's environment, whose
// credential helpers may need it, with the session's numbered Git config.
func (m *Manager) ContinuedBranchTip(ctx context.Context, remote, branch string, config []string) (string, bool) {
	args := []string{"ls-remote", "--heads", "--", remote, "refs/heads/" + branch}
	var out []byte
	var err error
	if m.HasGitAuth() {
		out, err = m.runPublicationGit(ctx, remote, args...)
	} else {
		//nolint:gosec // fixed git operation with a literal remote after --.
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = "/"
		cmd.Env = append(runtimeenv.FilterRunnerOnly(os.Environ()), "GIT_CONFIG_PARAMETERS=", "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never")
		cmd.Env = append(cmd.Env, config...)
		out, err = cmd.Output()
	}
	if err != nil {
		return "", false
	}
	return parseRemoteBranchListing(out, branch)
}

func gitDetail(out []byte) string {
	return gitexec.FailureDetail(string(out))
}
