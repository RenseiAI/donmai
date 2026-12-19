package conversation

import "fmt"

// WorkspacePolicy controls how a resumed session's isolated worktree handles
// the predecessor's branch on the remote.
type WorkspacePolicy string

const (
	// WorkspacePolicyBranch is the default policy: verify that the
	// predecessor's pushed branch exists on the remote and check it out at
	// its verified tip in a new isolated worktree. If the branch is absent
	// on the remote, refuse rather than silently falling back to base.
	WorkspacePolicyBranch WorkspacePolicy = "branch"
	// WorkspacePolicyCleanBase explicitly permits provisioning a fresh
	// isolated worktree from the repository's base branch when the
	// predecessor's pushed branch does not exist on the remote. Unpushed
	// local edits from the predecessor are never recovered.
	WorkspacePolicyCleanBase WorkspacePolicy = "clean-base"
)

// ParseWorkspacePolicy validates and normalizes a workspace policy string.
// Empty and "branch" map to WorkspacePolicyBranch; "clean-base" and
// "clean_base" map to WorkspacePolicyCleanBase. Any other value is rejected.
func ParseWorkspacePolicy(s string) (WorkspacePolicy, bool) {
	switch s {
	case "", string(WorkspacePolicyBranch):
		return WorkspacePolicyBranch, true
	case string(WorkspacePolicyCleanBase), "clean_base":
		return WorkspacePolicyCleanBase, true
	default:
		return "", false
	}
}

// ReasonWorkspaceBranchMissing reports that the predecessor's branch does not
// exist on the remote and no explicit clean-base choice was supplied.
const ReasonWorkspaceBranchMissing = "workspace_branch_missing"

// WorkspaceStatus describes how a resumed session's isolated workspace was
// resolved.
type WorkspaceStatus string

const (
	// WorkspaceStatusBranchVerified means the predecessor's pushed branch was
	// verified on the remote and the successor checks it out at its verified
	// tip in a new isolated worktree.
	WorkspaceStatusBranchVerified WorkspaceStatus = "branch_verified"
	// WorkspaceStatusBranchMissing means the predecessor's branch does not
	// exist on the remote and no explicit clean-base policy was supplied.
	WorkspaceStatusBranchMissing WorkspaceStatus = "branch_missing"
	// WorkspaceStatusCleanBase means the predecessor's branch was missing on
	// the remote and the caller explicitly chose clean-base: the successor
	// starts from a fresh isolated worktree on the repository's base branch,
	// without recovering unpushed local edits.
	WorkspaceStatusCleanBase WorkspaceStatus = "clean_base"
	// WorkspaceStatusNoBranch means the predecessor recorded no branch, so
	// the successor uses a normal isolated worktree with no predecessor branch
	// requirement.
	WorkspaceStatusNoBranch WorkspaceStatus = "no_branch"
	// WorkspaceStatusUnverified means the remote could not be checked yet
	// (for example, repository URL or remote credentials were unavailable at
	// preflight); worktree provisioning still verifies the branch before the
	// harness starts.
	WorkspaceStatusUnverified WorkspaceStatus = "unverified"
)

// WorkspaceOutcome records the resolved workspace state for a resumed session.
type WorkspaceOutcome struct {
	Policy      WorkspacePolicy `json:"policy"`
	Status      WorkspaceStatus `json:"status"`
	Branch      string          `json:"branch,omitempty"`
	Remote      string          `json:"remote,omitempty"`
	VerifiedTip string          `json:"verifiedTip,omitempty"`
	BaseBranch  string          `json:"baseBranch,omitempty"`
	Note        string          `json:"note,omitempty"`
}

// MissingBranchMessage builds an explicit refusal message naming the missing
// branch and remote, stating that unpushed local edits cannot be recovered,
// and naming the explicit clean-base opt-in.
func MissingBranchMessage(branch, remote string) string {
	remoteLabel := remote
	if remoteLabel == "" {
		remoteLabel = "origin"
	}
	return fmt.Sprintf(
		"predecessor branch %q is missing on remote %s (never pushed or deleted); unpushed local edits cannot be recovered; pass --workspace=clean-base (workspacePolicy: %q) to proceed from a fresh base worktree",
		branch, remoteLabel, WorkspacePolicyCleanBase,
	)
}

// CleanBaseWorkspaceNote builds the recorded note when a resumed session
// proceeds on a fresh isolated base worktree after an explicit clean-base
// choice. It explicitly records that unpushed local edits were not recovered.
func CleanBaseWorkspaceNote(branch, remote, baseBranch string) string {
	remoteLabel := remote
	if remoteLabel == "" {
		remoteLabel = "origin"
	}
	if baseBranch != "" {
		return fmt.Sprintf(
			"predecessor branch %q was missing on remote %s; provisioned a fresh isolated worktree from base branch %q; unpushed local edits from the predecessor were not recovered",
			branch, remoteLabel, baseBranch,
		)
	}
	return fmt.Sprintf(
		"predecessor branch %q was missing on remote %s; provisioned a fresh isolated worktree from the repository base branch; unpushed local edits from the predecessor were not recovered",
		branch, remoteLabel,
	)
}

// VerifiedBranchWorkspaceNote builds the recorded note when the predecessor's
// pushed branch was verified on the remote and checked out at its verified tip.
func VerifiedBranchWorkspaceNote(branch, remote, tip string) string {
	remoteLabel := remote
	if remoteLabel == "" {
		remoteLabel = "origin"
	}
	return fmt.Sprintf(
		"verified predecessor branch %q on remote %s at tip %s for a new isolated worktree",
		branch, remoteLabel, tip,
	)
}
