package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/internal/gitexec"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

// Sentinel errors for resumed-session workspace handling. All three are
// deterministic: Provision refuses immediately without retrying.
var (
	// ErrResumeBranchMissing is returned when a resumed session's predecessor
	// branch does not exist on the remote and no explicit clean-base policy
	// was selected.
	ErrResumeBranchMissing = errors.New("runtime/worktree: predecessor branch missing on remote")
	// ErrInvalidWorkspacePolicy is returned when a resume workspace policy
	// value is unrecognized.
	ErrInvalidWorkspacePolicy = errors.New("runtime/worktree: invalid workspace policy")
	// ErrResumeBranchTipMismatch is returned when the remote branch tip does
	// not match the verified commit SHA pinned for the resume.
	ErrResumeBranchTipMismatch = errors.New("runtime/worktree: predecessor branch tip mismatch")
)

const defaultRemoteBranchProbeTimeout = 15 * time.Second

// RemoteBranchStatus describes the read-only probe result for a branch ref on
// a remote repository.
type RemoteBranchStatus struct {
	Branch string
	Remote string
	Exists bool
	TipSHA string
}

// ResumeWorkspaceSpec configures isolated worktree provisioning for a resumed
// session. The successor always receives its own new isolated worktree (never
// reusing a predecessor worktree in place).
type ResumeWorkspaceSpec struct {
	// PredecessorBranch is the branch the predecessor worked on. Empty means
	// the predecessor recorded no branch (normal isolated base worktree).
	PredecessorBranch string
	// Policy controls missing-branch handling: "" / "branch" requires
	// PredecessorBranch to exist on the remote; "clean-base" explicitly
	// allows a fresh isolated worktree from the repository's base branch
	// without recovering unpushed local edits.
	Policy conversation.WorkspacePolicy
	// ExpectedTipSHA, when non-empty, requires the remote branch tip to match
	// this exact commit SHA.
	ExpectedTipSHA string
}

type preparedResumeWorkspace struct {
	policy         conversation.WorkspacePolicy
	checkoutBranch string
	verifiedTip    string
	cleanBase      bool
	outcome        conversation.WorkspaceOutcome
}

// ProbeRemoteBranch performs a read-only check for refs/heads/<branch> on
// repoURL using git ls-remote --heads. It never mutates any local or remote
// state and only matches branch heads (never tags).
func ProbeRemoteBranch(ctx context.Context, repoURL, branch string) (RemoteBranchStatus, error) {
	if strings.TrimSpace(repoURL) == "" {
		return RemoteBranchStatus{}, errors.New("runtime/worktree: repository URL required to probe remote branch")
	}
	if err := ValidateBranchBaseRef(branch); err != nil {
		return RemoteBranchStatus{}, err
	}
	probeCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		probeCtx, cancel = context.WithTimeout(ctx, defaultRemoteBranchProbeTimeout)
		defer cancel()
	}
	out, err := defaultRunner(probeCtx, "git", "ls-remote", "--heads", "--", repoURL, "refs/heads/"+branch)
	if err != nil {
		return RemoteBranchStatus{}, fmt.Errorf("runtime/worktree: probe remote branch %q: %w (%s)", branch, err, gitDetail(out))
	}
	tip, exists := parseRemoteBranchListing(out, branch)
	return RemoteBranchStatus{
		Branch: branch,
		Remote: originRemote,
		Exists: exists,
		TipSHA: tip,
	}, nil
}

// ProbeRemoteBranch checks whether refs/heads/<branch> exists on repoURL using
// this manager's git runner and credential configuration.
func (m *Manager) ProbeRemoteBranch(ctx context.Context, repoURL, branch string) (RemoteBranchStatus, error) {
	if strings.TrimSpace(repoURL) == "" {
		return RemoteBranchStatus{}, errors.New("runtime/worktree: repository URL required to probe remote branch")
	}
	if err := ValidateBranchBaseRef(branch); err != nil {
		return RemoteBranchStatus{}, err
	}
	remoteURL := repoURL
	if m.gitAuth != nil {
		if clean, stripped := gitexec.CleanURL(repoURL); stripped {
			remoteURL = clean
		}
	}
	out, err := m.runRemoteWithCredentialRetry(ctx, "", "ls-remote", m.credentialPropagationDelays(), func() ([]byte, error) {
		out, err := m.runGit(ctx, repoURL, "ls-remote", "--heads", "--", remoteURL, "refs/heads/"+branch)
		if err != nil && isCredentialPropagationError(out) {
			err = fmt.Errorf("%w: %w (%s)", ErrCredentialPropagation, err, strings.TrimSpace(string(out)))
		}
		return out, err
	})
	if err != nil {
		return RemoteBranchStatus{}, fmt.Errorf("runtime/worktree: probe remote branch %q: %w (%s)", branch, err, gitDetail(out))
	}
	tip, exists := parseRemoteBranchListing(out, branch)
	return RemoteBranchStatus{
		Branch: branch,
		Remote: originRemote,
		Exists: exists,
		TipSHA: tip,
	}, nil
}

func (m *Manager) probeParentOriginBranch(ctx context.Context, parentRepoPath, repoURL, branch string) (RemoteBranchStatus, error) {
	if strings.TrimSpace(parentRepoPath) == "" {
		return RemoteBranchStatus{}, errors.New("runtime/worktree: ParentRepoPath required to probe origin branch")
	}
	if err := ValidateBranchBaseRef(branch); err != nil {
		return RemoteBranchStatus{}, err
	}
	out, err := m.runRemoteWithCredentialRetry(ctx, "", "ls-remote", m.credentialPropagationDelays(), func() ([]byte, error) {
		out, err := m.runGit(ctx, repoURL, "-C", parentRepoPath, "ls-remote", "--heads", originRemote, "refs/heads/"+branch)
		if err != nil && isCredentialPropagationError(out) {
			err = fmt.Errorf("%w: %w (%s)", ErrCredentialPropagation, err, strings.TrimSpace(string(out)))
		}
		return out, err
	})
	if err != nil {
		return RemoteBranchStatus{}, fmt.Errorf("runtime/worktree: probe remote branch %q: %w (%s)", branch, err, gitDetail(out))
	}
	tip, exists := parseRemoteBranchListing(out, branch)
	return RemoteBranchStatus{
		Branch: branch,
		Remote: originRemote,
		Exists: exists,
		TipSHA: tip,
	}, nil
}

// parseRemoteBranchListing parses `git ls-remote --heads` output and matches
// only the exact refs/heads/<branch> entry with a valid commit SHA.
func parseRemoteBranchListing(out []byte, branch string) (string, bool) {
	wantRef := "refs/heads/" + branch
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		sha, ref, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		sha = strings.ToLower(strings.TrimSpace(sha))
		ref = strings.TrimSpace(ref)
		if ref == wantRef && branchTipSHA(sha) {
			return sha, true
		}
	}
	return "", false
}

func validateResumeWorkspace(spec ProvisionSpec) error {
	rw := spec.ResumeWorkspace
	if rw == nil {
		return nil
	}
	if _, ok := conversation.ParseWorkspacePolicy(string(rw.Policy)); !ok {
		return fmt.Errorf("%w: unknown workspace policy %q (want %q or %q)",
			ErrInvalidWorkspacePolicy, rw.Policy, conversation.WorkspacePolicyBranch, conversation.WorkspacePolicyCleanBase)
	}
	if spec.Mode == ModeShared {
		return errors.New("runtime/worktree: resumed session requires an isolated exclusive worktree")
	}
	if rw.PredecessorBranch != "" {
		if spec.Strategy == StrategyEmpty {
			return errors.New("runtime/worktree: predecessor branch cannot be verified for an empty workarea")
		}
		if err := ValidateBranchBaseRef(rw.PredecessorBranch); err != nil {
			return err
		}
	}
	if expected := strings.ToLower(strings.TrimSpace(rw.ExpectedTipSHA)); expected != "" && !branchTipSHA(expected) {
		return fmt.Errorf("%w: invalid expected tip %q", ErrResumeBranchTipMismatch, rw.ExpectedTipSHA)
	}
	return nil
}

func (m *Manager) prepareResumeWorkspace(ctx context.Context, parentRepoPath string, spec ProvisionSpec) (*preparedResumeWorkspace, error) {
	rw := spec.ResumeWorkspace
	if rw == nil {
		return nil, nil
	}
	policy, ok := conversation.ParseWorkspacePolicy(string(rw.Policy))
	if !ok {
		return nil, fmt.Errorf("%w: unknown workspace policy %q (want %q or %q)",
			ErrInvalidWorkspacePolicy, rw.Policy, conversation.WorkspacePolicyBranch, conversation.WorkspacePolicyCleanBase)
	}
	if rw.PredecessorBranch == "" {
		return &preparedResumeWorkspace{
			policy: policy,
			outcome: conversation.WorkspaceOutcome{
				Policy: policy,
				Status: conversation.WorkspaceStatusNoBranch,
				Note:   "predecessor recorded no branch; provisioned a fresh isolated worktree from the repository base branch",
			},
		}, nil
	}
	var (
		status RemoteBranchStatus
		err    error
	)
	switch spec.Strategy {
	case StrategyClone:
		status, err = m.ProbeRemoteBranch(ctx, spec.RepoURL, rw.PredecessorBranch)
	case StrategyWorktreeAdd:
		status, err = m.probeParentOriginBranch(ctx, parentRepoPath, spec.RepoURL, rw.PredecessorBranch)
	default:
		return nil, fmt.Errorf("runtime/worktree: unsupported strategy %s for resumed branch %q", spec.Strategy, rw.PredecessorBranch)
	}
	if err != nil {
		return nil, err
	}
	if !status.Exists {
		if policy != conversation.WorkspacePolicyCleanBase {
			return nil, fmt.Errorf("%w: %s", ErrResumeBranchMissing, conversation.MissingBranchMessage(rw.PredecessorBranch, originRemote))
		}
		return &preparedResumeWorkspace{
			policy:    policy,
			cleanBase: true,
			outcome: conversation.WorkspaceOutcome{
				Policy:     policy,
				Status:     conversation.WorkspaceStatusCleanBase,
				Branch:     rw.PredecessorBranch,
				Remote:     originRemote,
				BaseBranch: spec.BaseRef,
				Note:       conversation.CleanBaseWorkspaceNote(rw.PredecessorBranch, originRemote, spec.BaseRef),
			},
		}, nil
	}
	expected := strings.ToLower(strings.TrimSpace(rw.ExpectedTipSHA))
	if expected != "" && !strings.EqualFold(status.TipSHA, expected) {
		return nil, fmt.Errorf("%w: remote branch %q is at %s, want verified tip %s",
			ErrResumeBranchTipMismatch, rw.PredecessorBranch, status.TipSHA, expected)
	}
	return &preparedResumeWorkspace{
		policy:         policy,
		checkoutBranch: rw.PredecessorBranch,
		verifiedTip:    status.TipSHA,
		outcome: conversation.WorkspaceOutcome{
			Policy:      policy,
			Status:      conversation.WorkspaceStatusBranchVerified,
			Branch:      rw.PredecessorBranch,
			Remote:      originRemote,
			VerifiedTip: status.TipSHA,
			Note:        conversation.VerifiedBranchWorkspaceNote(rw.PredecessorBranch, originRemote, status.TipSHA),
		},
	}, nil
}

// fetchParentResumeBranch fetches the verified predecessor branch ref into the
// parent repository before `git worktree add` checks it out at its exact tip.
func (m *Manager) fetchParentResumeBranch(ctx context.Context, parent string, spec ProvisionSpec, prep *preparedResumeWorkspace) error {
	if prep == nil || prep.checkoutBranch == "" {
		return nil
	}
	refSpec := "+refs/heads/" + prep.checkoutBranch + ":refs/remotes/origin/" + prep.checkoutBranch
	fetchUnlock, err := acquireParentWorktreeFetchLock(ctx, parent)
	if err != nil {
		return fmt.Errorf("runtime/worktree: lock parent for resume branch fetch: %w", err)
	}
	defer fetchUnlock()
	observer := m.progressObserverFor(spec)
	out, err := m.runRemoteWithCredentialRetry(ctx, spec.SessionID, "fetch", m.credentialPropagationDelays(), func() ([]byte, error) {
		out, err := m.runGitWithProgress(ctx, spec.RepoURL, ProgressPhaseFetch, true, observer,
			"-C", parent, "fetch", "--no-tags", originRemote, "--", refSpec)
		if err != nil && isCredentialPropagationError(out) {
			err = fmt.Errorf("%w: %w (%s)", ErrCredentialPropagation, err, strings.TrimSpace(string(out)))
		}
		return out, err
	})
	if err != nil {
		return fmt.Errorf("runtime/worktree: fetch predecessor branch %q: %w (%s)", prep.checkoutBranch, err, gitDetail(out))
	}
	tip, err := m.exactBranchTrackingTip(ctx, parent, prep.checkoutBranch)
	if err != nil {
		return fmt.Errorf("runtime/worktree: resolve predecessor branch %q tip: %w", prep.checkoutBranch, err)
	}
	if expected := strings.ToLower(strings.TrimSpace(spec.ResumeWorkspace.ExpectedTipSHA)); expected != "" && !strings.EqualFold(tip, expected) {
		return fmt.Errorf("%w: fetched branch %q is at %s, want verified tip %s",
			ErrResumeBranchTipMismatch, prep.checkoutBranch, tip, expected)
	}
	prep.verifiedTip = tip
	prep.outcome.VerifiedTip = tip
	prep.outcome.Note = conversation.VerifiedBranchWorkspaceNote(prep.checkoutBranch, originRemote, tip)
	return nil
}

// finalizeResumeWorkspace completes branch checkout/verification or clean-base
// recording on a freshly materialized isolated worktree.
func (m *Manager) finalizeResumeWorkspace(ctx context.Context, dst string, spec ProvisionSpec, prep *preparedResumeWorkspace) error {
	if prep == nil {
		return nil
	}
	if prep.cleanBase {
		baseBranch := strings.TrimSpace(spec.BaseRef)
		if baseBranch == "" {
			if out, err := m.runGit(ctx, "", "-C", dst, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
				if resolved := strings.TrimSpace(string(out)); resolved != "" {
					baseBranch = resolved
				}
			}
		}
		prep.outcome.BaseBranch = baseBranch
		prep.outcome.Note = conversation.CleanBaseWorkspaceNote(prep.outcome.Branch, originRemote, baseBranch)
		return nil
	}
	if prep.checkoutBranch == "" {
		return nil
	}
	if spec.Strategy == StrategyClone {
		observer := m.progressObserverFor(spec)
		refSpec := "+refs/heads/" + prep.checkoutBranch + ":refs/remotes/origin/" + prep.checkoutBranch
		out, err := m.runRemoteWithCredentialRetry(ctx, spec.SessionID, "fetch", m.credentialPropagationDelays(), func() ([]byte, error) {
			out, err := m.runGitWithProgress(ctx, spec.RepoURL, ProgressPhaseFetch, true, observer,
				"-C", dst, "fetch", "--no-tags", originRemote, "--", refSpec)
			if err != nil && isCredentialPropagationError(out) {
				err = fmt.Errorf("%w: %w (%s)", ErrCredentialPropagation, err, strings.TrimSpace(string(out)))
			}
			return out, err
		})
		if err != nil {
			_ = os.RemoveAll(dst)
			if isAbsentBaseRef(out) {
				return fmt.Errorf("%w: %s", ErrResumeBranchMissing, conversation.MissingBranchMessage(prep.checkoutBranch, originRemote))
			}
			return fmt.Errorf("runtime/worktree: fetch predecessor branch %q: %w (%s)", prep.checkoutBranch, err, gitDetail(out))
		}
		tip, err := m.exactBranchTrackingTip(ctx, dst, prep.checkoutBranch)
		if err != nil {
			_ = os.RemoveAll(dst)
			return fmt.Errorf("runtime/worktree: verify predecessor branch %q tip: %w", prep.checkoutBranch, err)
		}
		if expected := strings.ToLower(strings.TrimSpace(spec.ResumeWorkspace.ExpectedTipSHA)); expected != "" && !strings.EqualFold(tip, expected) {
			_ = os.RemoveAll(dst)
			return fmt.Errorf("%w: fetched branch %q is at %s, want verified tip %s",
				ErrResumeBranchTipMismatch, prep.checkoutBranch, tip, expected)
		}
		out, err = m.runGitWithProgress(ctx, "", ProgressPhaseCheckout, true, observer,
			"-C", dst, "checkout", "-B", prep.checkoutBranch, tip)
		if err != nil {
			_ = os.RemoveAll(dst)
			return fmt.Errorf("runtime/worktree: checkout predecessor branch %q at %s: %w (%s)",
				prep.checkoutBranch, tip, err, gitDetail(out))
		}
		prep.verifiedTip = tip
		prep.outcome.VerifiedTip = tip
		prep.outcome.Note = conversation.VerifiedBranchWorkspaceNote(prep.checkoutBranch, originRemote, tip)
	}
	if err := m.verifyCheckedOutResumeBranch(ctx, dst, prep.checkoutBranch, prep.verifiedTip); err != nil {
		if spec.Strategy == StrategyClone {
			_ = os.RemoveAll(dst)
		}
		return err
	}
	return nil
}

func (m *Manager) verifyCheckedOutResumeBranch(ctx context.Context, dst, branch, wantTip string) error {
	out, err := m.runGit(ctx, "", "-C", dst, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || strings.TrimSpace(string(out)) != "refs/heads/"+branch {
		return fmt.Errorf("%w: worktree HEAD did not select predecessor branch %q", ErrResumeBranchTipMismatch, branch)
	}
	out, err = m.runGit(ctx, "", "-C", dst, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("%w: resolve checked-out predecessor branch %q tip: %w (%s)", ErrResumeBranchTipMismatch, branch, err, gitDetail(out))
	}
	gotTip := strings.ToLower(strings.TrimSpace(string(out)))
	if !strings.EqualFold(gotTip, wantTip) {
		return fmt.Errorf("%w: worktree checked out %s for branch %q, want verified tip %s",
			ErrResumeBranchTipMismatch, gotTip, branch, wantTip)
	}
	return nil
}

func cloneWorkspaceOutcome(in *conversation.WorkspaceOutcome) *conversation.WorkspaceOutcome {
	if in == nil {
		return nil
	}
	cp := *in
	return &cp
}

func isDeterministicResumeWorkspaceErr(err error) bool {
	return errors.Is(err, ErrResumeBranchMissing) ||
		errors.Is(err, ErrInvalidWorkspacePolicy) ||
		errors.Is(err, ErrResumeBranchTipMismatch)
}
