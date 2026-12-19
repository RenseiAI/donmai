package conversation

import (
	"strings"
	"testing"
)

func TestParseWorkspacePolicy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		in     string
		want   WorkspacePolicy
		wantOK bool
	}{
		{name: "empty defaults to branch", in: "", want: WorkspacePolicyBranch, wantOK: true},
		{name: "explicit branch", in: "branch", want: WorkspacePolicyBranch, wantOK: true},
		{name: "hyphenated clean-base", in: "clean-base", want: WorkspacePolicyCleanBase, wantOK: true},
		{name: "underscored clean_base", in: "clean_base", want: WorkspacePolicyCleanBase, wantOK: true},
		{name: "unknown policy rejected", in: "reuse", wantOK: false},
		{name: "wrong case rejected", in: "CLEAN-BASE", wantOK: false},
		{name: "surrounding space rejected", in: " clean-base ", wantOK: false},
		{name: "partial name rejected", in: "clean", wantOK: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := ParseWorkspacePolicy(tc.in)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("ParseWorkspacePolicy(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestWorkspaceMessagesAreExplicitAndHonest(t *testing.T) {
	t.Parallel()
	missing := MissingBranchMessage("agent/pred-1", "origin")
	for _, want := range []string{"agent/pred-1", "origin", "unpushed local edits cannot be recovered", "--workspace=clean-base"} {
		if !strings.Contains(missing, want) {
			t.Errorf("MissingBranchMessage missing %q: %s", want, missing)
		}
	}

	cleanNote := CleanBaseWorkspaceNote("agent/pred-1", "origin", "main")
	for _, want := range []string{"agent/pred-1", "origin", "main", "not recovered"} {
		if !strings.Contains(cleanNote, want) {
			t.Errorf("CleanBaseWorkspaceNote missing %q: %s", want, cleanNote)
		}
	}
	if strings.Contains(strings.ToLower(cleanNote), "edits recovered") {
		t.Errorf("CleanBaseWorkspaceNote must never claim edits were recovered: %s", cleanNote)
	}

	verified := VerifiedBranchWorkspaceNote("agent/pred-1", "origin", "0123456789abcdef0123456789abcdef01234567")
	for _, want := range []string{"agent/pred-1", "origin", "0123456789abcdef0123456789abcdef01234567", "isolated worktree"} {
		if !strings.Contains(verified, want) {
			t.Errorf("VerifiedBranchWorkspaceNote missing %q: %s", want, verified)
		}
	}
}
