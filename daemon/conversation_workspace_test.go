package daemon

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
)

type daemonResumeGitFixture struct {
	originURL     string
	mainSHA       string
	pushedBranch  string
	pushedTipSHA  string
	missingBranch string
}

func newDaemonResumeGitFixture(t *testing.T) daemonResumeGitFixture {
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
	pushedTipSHA := commit("work.txt", "pushed predecessor commit\n")
	git(work, "checkout", "main")

	git(work, "clone", "--bare", work, bare)
	git(bare, "symbolic-ref", "HEAD", "refs/heads/main")
	git(work, "remote", "add", "origin", bare)
	git(work, "push", "origin", "refs/heads/"+pushedBranch)

	return daemonResumeGitFixture{
		originURL:     "file://" + bare,
		mainSHA:       mainSHA,
		pushedBranch:  pushedBranch,
		pushedTipSHA:  pushedTipSHA,
		missingBranch: "agent/pred-missing",
	}
}

func seedEndedPredecessorWithBranch(t *testing.T, d *Daemon, sessionID, repoURL, branch string, cred conversation.Credential) {
	t.Helper()
	c := codexConversationFixture(t)
	c.Repository = repoURL
	c.Branch = branch
	c.Credential = cred
	if _, err := d.conversationStore().Capture(sessionID, c, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.conversationStore().Finalize(sessionID, conversation.EndStatusEnded, "", time.Now(), 24*time.Hour); err != nil {
		t.Fatal(err)
	}
}

// TestSessionResumePreflightWorkspace pins Requirement 6 on the daemon
// preflight endpoint (POST /api/daemon/sessions/<id>/resume) using real bare
// git remotes:
//   - Pushed branch exists -> 200 OK with Workspace.Status == branch_verified
//     and exact VerifiedTip.
//   - Pushed branch missing without clean-base -> 409 Conflict refused in
//     native, auto, and lossy modes with workspace_branch_missing naming the
//     missing branch and stating unpushed local edits cannot be recovered.
//   - Pushed branch missing WITH clean-base -> 200 OK with clean_base outcome
//     explicitly stating unpushed local edits were not recovered.
//   - Invalid workspacePolicy -> 400 Bad Request with invalid_request.
//   - Dry-run leaves conversation store state unchanged.
func TestSessionResumePreflightWorkspace(t *testing.T) {
	t.Parallel()
	fix := newDaemonResumeGitFixture(t)
	sameCred := hostCodexCredential()

	tests := []struct {
		name           string
		branch         string
		mode           string
		policy         string
		wantHTTP       int
		wantRefused    bool
		wantReasonCode string
		wantWSStatus   conversation.WorkspaceStatus
		wantTip        string
	}{
		{
			name:         "pushed branch exists native",
			branch:       fix.pushedBranch,
			mode:         "native",
			policy:       "",
			wantHTTP:     http.StatusOK,
			wantWSStatus: conversation.WorkspaceStatusBranchVerified,
			wantTip:      fix.pushedTipSHA,
		},
		{
			name:           "missing branch refused in native without clean-base",
			branch:         fix.missingBranch,
			mode:           "native",
			policy:         "",
			wantHTTP:       http.StatusConflict,
			wantRefused:    true,
			wantReasonCode: conversation.ReasonWorkspaceBranchMissing,
			wantWSStatus:   conversation.WorkspaceStatusBranchMissing,
		},
		{
			name:           "missing branch refused in auto without clean-base",
			branch:         fix.missingBranch,
			mode:           "auto",
			policy:         "branch",
			wantHTTP:       http.StatusConflict,
			wantRefused:    true,
			wantReasonCode: conversation.ReasonWorkspaceBranchMissing,
			wantWSStatus:   conversation.WorkspaceStatusBranchMissing,
		},
		{
			name:           "missing branch refused in lossy without clean-base",
			branch:         fix.missingBranch,
			mode:           "lossy",
			policy:         "",
			wantHTTP:       http.StatusConflict,
			wantRefused:    true,
			wantReasonCode: conversation.ReasonWorkspaceBranchMissing,
			wantWSStatus:   conversation.WorkspaceStatusBranchMissing,
		},
		{
			name:         "missing branch allowed with clean-base",
			branch:       fix.missingBranch,
			mode:         "native",
			policy:       "clean-base",
			wantHTTP:     http.StatusOK,
			wantWSStatus: conversation.WorkspaceStatusCleanBase,
		},
		{
			name:         "missing branch allowed with clean_base alias",
			branch:       fix.missingBranch,
			mode:         "native",
			policy:       "clean_base",
			wantHTTP:     http.StatusOK,
			wantWSStatus: conversation.WorkspaceStatusCleanBase,
		},
		{
			name:           "invalid workspace policy returns 400",
			branch:         fix.pushedBranch,
			mode:           "native",
			policy:         "reuse-old-worktree",
			wantHTTP:       http.StatusBadRequest,
			wantRefused:    true,
			wantReasonCode: reasonInvalidRequest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := newConversationDaemon(t)
			seedEndedPredecessorWithBranch(t, d, "pred", fix.originURL, tc.branch, sameCred)
			srv := newQuotaTestServer(t, d)

			resp, raw := postJSON(t, srv.URL+"/api/daemon/sessions/pred/resume", ResumeRequest{
				Mode:            tc.mode,
				DryRun:          true,
				Credential:      &sameCred,
				WorkspacePolicy: tc.policy,
			})
			if resp.StatusCode != tc.wantHTTP {
				t.Fatalf("status = %d (%s), want %d", resp.StatusCode, raw, tc.wantHTTP)
			}
			var got ResumeResponse
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("decode response: %v (%s)", err, raw)
			}
			if got.Refused != tc.wantRefused {
				t.Fatalf("Refused = %v, want %v (reasons=%+v)", got.Refused, tc.wantRefused, got.Reasons)
			}
			if tc.wantReasonCode != "" && !hasReason(got.Reasons, tc.wantReasonCode) {
				t.Errorf("Reasons = %+v, want %q", got.Reasons, tc.wantReasonCode)
			}
			if tc.wantWSStatus != "" {
				if got.Workspace == nil || got.Workspace.Status != tc.wantWSStatus {
					t.Fatalf("Workspace = %+v, want status %s", got.Workspace, tc.wantWSStatus)
				}
				if tc.wantTip != "" && got.Workspace.VerifiedTip != tc.wantTip {
					t.Errorf("VerifiedTip = %q, want %q", got.Workspace.VerifiedTip, tc.wantTip)
				}
				if tc.wantWSStatus == conversation.WorkspaceStatusBranchMissing {
					if !strings.Contains(got.Workspace.Note, tc.branch) || !strings.Contains(got.Workspace.Note, "unpushed local edits cannot be recovered") || !strings.Contains(got.Workspace.Note, "--workspace=clean-base") {
						t.Errorf("branch_missing note lacks required detail: %q", got.Workspace.Note)
					}
				}
				if tc.wantWSStatus == conversation.WorkspaceStatusCleanBase {
					if !strings.Contains(got.Workspace.Note, "not recovered") {
						t.Errorf("clean_base note must state unpushed edits were not recovered: %q", got.Workspace.Note)
					}
				}
			}
			// Dry-run preflight must never claim the predecessor.
			if holder, ok := d.conversationStore().SuccessorOf("pred"); ok {
				t.Errorf("dry-run preflight mutated successor claim: %q", holder)
			}
		})
	}
}

// TestClaimResumeWorkspacePolicy pins claim-time admission with real bare git
// remotes:
//   - Pushed branch exists -> admitted with detail.Branch set and
//     detail.NativeResume.ExpectedBranchTip pinned.
//   - Missing branch without clean-base -> refused before claiming predecessor
//     or launching worker.
//   - Missing branch WITH clean-base -> admitted, detail.Branch cleared for a
//     fresh base branch, NativeResume.WorkspacePolicy set to clean-base, and
//     outcome.Workspace persisted in the conversation store.
//   - Invalid workspace policy -> refused with invalid_request.
func TestClaimResumeWorkspacePolicy(t *testing.T) {
	t.Parallel()
	fix := newDaemonResumeGitFixture(t)

	newDaemon := func(t *testing.T, branch string) (*Daemon, func(string) *SessionDetail, <-chan struct{}) {
		t.Helper()
		d, seen, ended := claimResumeDaemon(t, claimKeyCredential())
		d.spawner.SetProjects([]ProjectConfig{{ID: "x", Repository: fix.originURL}})
		// Overwrite pred with the real bare remote URL and requested branch.
		d.conversationStore().DiscardSession("pred")
		seedEndedPredecessorWithBranch(t, d, "pred", fix.originURL, branch, claimKeyCredential())
		return d, seen, ended
	}

	t.Run("pushed branch exists pins verified tip on detail", func(t *testing.T) {
		t.Parallel()
		d, seen, ended := newDaemon(t, fix.pushedBranch)
		spec := SessionSpec{
			SessionID: "succ-verified", Repository: fix.originURL, Harness: conversation.HarnessCodex, Env: claimKeyEnv,
			Resume: &ResumeDirective{PredecessorSessionID: "pred", Mode: "native", ConversationID: "thread-1"},
		}
		detail := &SessionDetail{SessionID: "succ-verified", Repository: fix.originURL}
		if _, err := d.AcceptWorkWithDetail(spec, detail); err != nil {
			t.Fatalf("AcceptWorkWithDetail: %v", err)
		}
		waitSessionEnd(t, ended)
		got := seen("succ-verified")
		if got == nil || got.NativeResume == nil || got.Resume == nil || got.Resume.Workspace == nil {
			t.Fatalf("unexpected detail: %+v", got)
		}
		if got.Branch != fix.pushedBranch {
			t.Errorf("detail.Branch = %q, want %q", got.Branch, fix.pushedBranch)
		}
		if got.NativeResume.PredecessorBranch != fix.pushedBranch || got.NativeResume.ExpectedBranchTip != fix.pushedTipSHA {
			t.Errorf("NativeResume = %+v, want branch=%q tip=%q", got.NativeResume, fix.pushedBranch, fix.pushedTipSHA)
		}
		if got.Resume.Workspace.Status != conversation.WorkspaceStatusBranchVerified || got.Resume.Workspace.VerifiedTip != fix.pushedTipSHA {
			t.Errorf("Workspace outcome = %+v, want branch_verified at %s", got.Resume.Workspace, fix.pushedTipSHA)
		}
	})

	t.Run("missing branch without clean-base refuses before claiming", func(t *testing.T) {
		t.Parallel()
		d, _, _ := newDaemon(t, fix.missingBranch)
		spec := SessionSpec{
			SessionID: "succ-refused", Repository: fix.originURL, Harness: conversation.HarnessCodex, Env: claimKeyEnv,
			Resume: &ResumeDirective{PredecessorSessionID: "pred", Mode: "native", ConversationID: "thread-1"},
		}
		detail := &SessionDetail{SessionID: "succ-refused", Repository: fix.originURL}
		handle, err := d.AcceptWorkWithDetail(spec, detail)
		var refusal *ResumeRefusal
		if !errors.As(err, &refusal) || !hasReason(refusal.Reasons, conversation.ReasonWorkspaceBranchMissing) {
			t.Fatalf("err = %v, want ResumeRefusal with %s", err, conversation.ReasonWorkspaceBranchMissing)
		}
		if !strings.Contains(err.Error(), fix.missingBranch) || !strings.Contains(err.Error(), "unpushed local edits cannot be recovered") {
			t.Errorf("refusal error lacks detail: %v", err)
		}
		if handle != nil || len(d.ActiveSessions()) != 0 {
			t.Fatal("refused claim launched a worker")
		}
		if holder, ok := d.conversationStore().SuccessorOf("pred"); ok {
			t.Errorf("refused claim held predecessor claim for %q", holder)
		}
	})

	t.Run("missing branch with clean-base succeeds on clean base", func(t *testing.T) {
		t.Parallel()
		d, seen, ended := newDaemon(t, fix.missingBranch)
		spec := SessionSpec{
			SessionID: "succ-clean", Repository: fix.originURL, Harness: conversation.HarnessCodex, Env: claimKeyEnv,
			Resume: &ResumeDirective{
				PredecessorSessionID: "pred",
				Mode:                 "native",
				ConversationID:       "thread-1",
				WorkspacePolicy:      "clean-base",
			},
		}
		detail := &SessionDetail{SessionID: "succ-clean", Repository: fix.originURL}
		if _, err := d.AcceptWorkWithDetail(spec, detail); err != nil {
			t.Fatalf("AcceptWorkWithDetail: %v", err)
		}
		waitSessionEnd(t, ended)
		got := seen("succ-clean")
		if got == nil || got.NativeResume == nil || got.Resume == nil || got.Resume.Workspace == nil {
			t.Fatalf("unexpected detail: %+v", got)
		}
		if got.Branch != "" {
			t.Errorf("detail.Branch = %q, want empty so runner starts fresh branch off base", got.Branch)
		}
		if got.NativeResume.WorkspacePolicy != string(conversation.WorkspacePolicyCleanBase) || got.NativeResume.PredecessorBranch != fix.missingBranch {
			t.Errorf("NativeResume = %+v, want clean-base for %q", got.NativeResume, fix.missingBranch)
		}
		if got.Resume.Workspace.Status != conversation.WorkspaceStatusCleanBase || !strings.Contains(got.Resume.Workspace.Note, "not recovered") {
			t.Errorf("Workspace outcome = %+v, want clean_base noting unpushed edits not recovered", got.Resume.Workspace)
		}
		stored, ok := d.conversationStore().ResumeOutcomeOf("succ-clean")
		if !ok || stored.Workspace == nil || stored.Workspace.Status != conversation.WorkspaceStatusCleanBase {
			t.Errorf("stored outcome = %+v (%v), want clean_base workspace persisted", stored, ok)
		}
	})

	t.Run("invalid workspace policy refuses claim", func(t *testing.T) {
		t.Parallel()
		d, _, _ := newDaemon(t, fix.pushedBranch)
		spec := SessionSpec{
			SessionID: "succ-invalid", Repository: fix.originURL, Harness: conversation.HarnessCodex, Env: claimKeyEnv,
			Resume: &ResumeDirective{
				PredecessorSessionID: "pred",
				Mode:                 "native",
				WorkspacePolicy:      "dirty-reuse",
			},
		}
		detail := &SessionDetail{SessionID: "succ-invalid", Repository: fix.originURL}
		_, err := d.AcceptWorkWithDetail(spec, detail)
		var refusal *ResumeRefusal
		if !errors.As(err, &refusal) || !hasReason(refusal.Reasons, reasonInvalidRequest) {
			t.Fatalf("err = %v, want ResumeRefusal with %s", err, reasonInvalidRequest)
		}
	})
}
