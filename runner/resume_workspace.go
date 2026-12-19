package runner

import (
	"errors"
	"fmt"
	"strings"

	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// resolveResumeWorkspace derives the isolated-worktree policy and predecessor
// branch for a resumed successor session. Ordinary (non-resumed) sessions
// return (nil, nil), leaving their provisioning path unchanged.
func resolveResumeWorkspace(qw QueuedWork, repositoryFree bool) (*worktree.ResumeWorkspaceSpec, error) {
	if qw.NativeResume == nil && qw.Resume == nil {
		return nil, nil
	}
	rawPolicy := ""
	if qw.NativeResume != nil && strings.TrimSpace(qw.NativeResume.WorkspacePolicy) != "" {
		rawPolicy = strings.TrimSpace(qw.NativeResume.WorkspacePolicy)
	} else if qw.Resume != nil && qw.Resume.Workspace != nil {
		rawPolicy = string(qw.Resume.Workspace.Policy)
	}
	policy, ok := conversation.ParseWorkspacePolicy(rawPolicy)
	if !ok {
		return nil, fmt.Errorf("%w: unknown workspace policy %q (want %q or %q)",
			worktree.ErrInvalidWorkspacePolicy, rawPolicy, conversation.WorkspacePolicyBranch, conversation.WorkspacePolicyCleanBase)
	}
	if qw.WorkareaMode == worktree.ModeShared {
		return nil, errors.New("runner: resumed session requires an isolated exclusive worktree")
	}
	if repositoryFree {
		return &worktree.ResumeWorkspaceSpec{Policy: policy}, nil
	}
	predBranch := ""
	expectedTip := ""
	if qw.NativeResume != nil {
		predBranch = strings.TrimSpace(qw.NativeResume.PredecessorBranch)
		expectedTip = strings.TrimSpace(qw.NativeResume.ExpectedBranchTip)
	}
	if predBranch == "" && qw.Resume != nil && qw.Resume.Workspace != nil {
		predBranch = strings.TrimSpace(qw.Resume.Workspace.Branch)
		if expectedTip == "" {
			expectedTip = strings.TrimSpace(qw.Resume.Workspace.VerifiedTip)
		}
	}
	noBranchRecorded := qw.Resume != nil && qw.Resume.Workspace != nil && qw.Resume.Workspace.Status == conversation.WorkspaceStatusNoBranch
	if predBranch == "" && !noBranchRecorded && qw.Ref == "" && qw.BaseRef == "" && qw.ContinuePullRequest == nil {
		predBranch = strings.TrimSpace(qw.Branch)
	}
	return &worktree.ResumeWorkspaceSpec{
		PredecessorBranch: predBranch,
		Policy:            policy,
		ExpectedTipSHA:    expectedTip,
	}, nil
}
