package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// validateResumeWorkspacePolicy strictly validates a workspace policy string
// for resume preflight and claim admission.
func validateResumeWorkspacePolicy(raw string) (conversation.WorkspacePolicy, *conversation.Reason) {
	policy, ok := conversation.ParseWorkspacePolicy(raw)
	if !ok {
		return "", &conversation.Reason{
			Code: reasonInvalidRequest,
			Message: fmt.Sprintf(
				"unknown workspace policy %q; want %q or %q",
				raw, conversation.WorkspacePolicyBranch, conversation.WorkspacePolicyCleanBase,
			),
		}
	}
	return policy, nil
}

// isProbeableGitRemote reports whether repoURL looks like a real git remote
// (local filesystem path or scheme URL) rather than a bare project slug.
func isProbeableGitRemote(repoURL string) bool {
	u := strings.TrimSpace(repoURL)
	if u == "" {
		return false
	}
	if filepath.IsAbs(u) {
		return true
	}
	for _, prefix := range []string{"file://", "https://", "http://", "ssh://", "git://", "git@"} {
		if strings.HasPrefix(u, prefix) {
			return true
		}
	}
	return false
}

func (d *Daemon) probeResumeBranch(ctx context.Context, repoURL, branch string) (worktree.RemoteBranchStatus, error) {
	if d.opts.conversationBranchProbe != nil {
		return d.opts.conversationBranchProbe(ctx, repoURL, branch)
	}
	return worktree.ProbeRemoteBranch(ctx, repoURL, branch)
}

// evaluateResumeWorkspace checks whether the predecessor's pushed branch exists
// on the remote and applies the requested workspace policy. It is strictly
// read-only (safe for both preflight and claim admission).
func (d *Daemon) evaluateResumeWorkspace(policy conversation.WorkspacePolicy, repoURL, branch string) (*conversation.WorkspaceOutcome, *conversation.Reason) {
	if policy == "" {
		policy = conversation.WorkspacePolicyBranch
	}
	branch = strings.TrimSpace(branch)
	repoURL = strings.TrimSpace(repoURL)
	if branch == "" {
		return &conversation.WorkspaceOutcome{
			Policy: policy,
			Status: conversation.WorkspaceStatusNoBranch,
			Note:   "predecessor recorded no branch; successor will use a fresh isolated worktree",
		}, nil
	}
	if d.opts.conversationBranchProbe == nil && !isProbeableGitRemote(repoURL) {
		return &conversation.WorkspaceOutcome{
			Policy: policy,
			Status: conversation.WorkspaceStatusUnverified,
			Branch: branch,
			Remote: "origin",
			Note:   "remote branch could not be verified before launch; worktree provisioning will verify it before starting the harness",
		}, nil
	}
	status, err := d.probeResumeBranch(context.Background(), repoURL, branch)
	if err != nil {
		return &conversation.WorkspaceOutcome{
			Policy: policy,
			Status: conversation.WorkspaceStatusUnverified,
			Branch: branch,
			Remote: "origin",
			Note:   "remote branch probe did not complete before launch (" + err.Error() + "); worktree provisioning will verify it before starting the harness",
		}, nil
	}
	remote := status.Remote
	if remote == "" {
		remote = "origin"
	}
	if !status.Exists {
		if policy == conversation.WorkspacePolicyCleanBase {
			return &conversation.WorkspaceOutcome{
				Policy: policy,
				Status: conversation.WorkspaceStatusCleanBase,
				Branch: branch,
				Remote: remote,
				Note:   conversation.CleanBaseWorkspaceNote(branch, remote, ""),
			}, nil
		}
		msg := conversation.MissingBranchMessage(branch, remote)
		outcome := &conversation.WorkspaceOutcome{
			Policy: policy,
			Status: conversation.WorkspaceStatusBranchMissing,
			Branch: branch,
			Remote: remote,
			Note:   msg,
		}
		reason := &conversation.Reason{
			Code:    conversation.ReasonWorkspaceBranchMissing,
			Message: msg,
		}
		return outcome, reason
	}
	return &conversation.WorkspaceOutcome{
		Policy:      policy,
		Status:      conversation.WorkspaceStatusBranchVerified,
		Branch:      branch,
		Remote:      remote,
		VerifiedTip: status.TipSHA,
		Note:        conversation.VerifiedBranchWorkspaceNote(branch, remote, status.TipSHA),
	}, nil
}

// applyResumeWorkspaceToDetail configures the successor's SessionDetail branch
// and NativeResume workspace fields according to the resolved workspace outcome.
func applyResumeWorkspaceToDetail(detail *SessionDetail, ev resumeEvaluation, policy conversation.WorkspacePolicy) {
	if detail == nil {
		return
	}
	if ev.workspace != nil && ev.workspace.Status == conversation.WorkspaceStatusCleanBase {
		if detail.Branch == ev.branch {
			detail.Branch = ""
		}
	} else if detail.Branch == "" && ev.branch != "" {
		// The successor works in a new isolated worktree on the predecessor's branch.
		detail.Branch = ev.branch
	}
	if detail.NativeResume != nil {
		detail.NativeResume.WorkspacePolicy = string(policy)
		detail.NativeResume.PredecessorBranch = ev.branch
		if ev.workspace != nil && ev.workspace.Status == conversation.WorkspaceStatusBranchVerified {
			detail.NativeResume.ExpectedBranchTip = ev.workspace.VerifiedTip
		}
	}
}
