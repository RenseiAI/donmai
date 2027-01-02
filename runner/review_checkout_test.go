package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/runtime/workarea"
)

// reviewedPullRequestFixture serves followUpRepository from disk with pull
// request 7, whose head adds change.go on top of main. No branch holds that
// commit: a session has it only when the runner brought it in.
func reviewedPullRequestFixture(t *testing.T) (mainSHA, headSHA string) {
	t.Helper()
	bare := githubRepositoryFixture(t, followUpRepository)
	mainSHA = gitRun(t, bare, "rev-parse", "main")

	work := filepath.Join(t.TempDir(), "contributor")
	gitRun(t, bare, "clone", "-q", bare, work)
	if err := os.WriteFile(filepath.Join(work, "change.go"), []byte("package change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, work, "add", "change.go")
	gitRun(t, work, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "the change under review")
	gitRun(t, work, "push", "-q", "origin", "HEAD:refs/pull/7/head")
	return mainSHA, gitRun(t, work, "rev-parse", "HEAD")
}

// declaredWorkarea declares repository as the session's only, mutable one.
func declaredWorkarea(repository string) *workarea.RepositoryDeclarationV1 {
	return &workarea.RepositoryDeclarationV1{
		Protocol: workarea.ProtocolSessionRootV1,
		Repositories: []workarea.DeclaredRepositoryV1{{
			Source: workarea.RepositorySource{Repository: repository},
			Name:   "primary", Role: workarea.RepositoryRolePrimary, Authority: workarea.RepositoryMutable,
		}},
	}
}

// TestReviewStartsAtDispatchedHead pins where a session with a pull request
// record starts, through a full Run: the agent of a review finds the
// dispatched commit and its files checked out without running git itself, and
// work that is not a review keeps the default branch as its branch point.
func TestReviewStartsAtDispatchedHead(t *testing.T) {
	tests := []struct {
		name       string
		workType   string
		role       string
		declared   bool
		wantAtHead bool
	}{
		{name: "qa", workType: "qa", wantAtHead: true},
		{name: "acceptance", workType: "acceptance", wantAtHead: true},
		{name: "custom review work", workType: "gatekeeping", role: "review", wantAtHead: true},
		{name: "qa in a declared workarea", workType: "qa", declared: true, wantAtHead: true},
		{name: "development keeps its branch point", workType: "development"},
		{name: "declared development keeps its branch point", workType: "development", declared: true},
		{name: "custom inflight work keeps its branch point", workType: "chief-of-staff", role: "inflight"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mainSHA, headSHA := reviewedPullRequestFixture(t)
			var started string
			var sawChange bool
			cfg := scriptedSession{
				workType: tt.workType, workTypeRole: tt.role, skipSteering: true,
				work: func(qw *QueuedWork) {
					qw.Repository = followUpRepository
					qw.PullRequest = &workarea.PullRequestV1{
						Owner: "example", Repo: "repo", Number: 7, HeadSHA: headSHA, BaseSHA: mainSHA, BaseRef: "main",
					}
				},
				turns: []verdictScriptTurn{{
					text: "WORK_RESULT: passed",
					during: func(t *testing.T, cwd string) {
						started = gitRun(t, cwd, "rev-parse", "HEAD")
						_, err := os.Stat(filepath.Join(cwd, "change.go"))
						sawChange = err == nil
					},
				}},
			}
			if tt.declared {
				cfg.declaration = declaredWorkarea(followUpRepository)
			}
			res, _ := runScriptedSession(t, cfg)
			want := mainSHA
			if tt.wantAtHead {
				want = headSHA
			}
			if started != want {
				t.Errorf("agent started at %q, want %q (main %s, pull request head %s; status %q, error %q)",
					started, want, mainSHA, headSHA, res.Status, res.Error)
			}
			if sawChange != tt.wantAtHead {
				t.Errorf("pull request's file in the checkout = %v, want %v", sawChange, tt.wantAtHead)
			}
			if tt.wantAtHead && res.Status != "completed" {
				t.Errorf("Status = %q (%s: %s), want completed", res.Status, res.FailureMode, res.Error)
			}
		})
	}
}

// TestReviewWithoutItsHeadStartsNoAgent pins the other half: a review that
// cannot be put on its commit ends as a provisioning failure, which a work
// source can dispatch again, and no agent runs on another commit.
func TestReviewWithoutItsHeadStartsNoAgent(t *testing.T) {
	const otherRepository = "https://github.com/example/other"
	tests := []struct {
		name     string
		number   int
		declared string
		wantText []string
	}{
		{name: "the pull request ref is missing", number: 99, wantText: []string{"pull request #99"}},
		{name: "the pull request ref is missing in a declared workarea", number: 99, declared: followUpRepository, wantText: []string{"pull request #99"}},
		{name: "no declared repository is the pull request's", number: 7, declared: otherRepository, wantText: []string{"pull request #7", "example/repo"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, headSHA := reviewedPullRequestFixture(t)
			agentRan := false
			cfg := scriptedSession{
				workType: "qa", skipSteering: true,
				work: func(qw *QueuedWork) {
					if tt.declared == "" {
						qw.Repository = followUpRepository
					}
					qw.PullRequest = &workarea.PullRequestV1{Owner: "example", Repo: "repo", Number: tt.number, HeadSHA: headSHA}
				},
				turns: []verdictScriptTurn{{text: "WORK_RESULT: passed", before: func() { agentRan = true }}},
			}
			if tt.declared != "" {
				if tt.declared == otherRepository {
					githubRepositoryFixture(t, otherRepository)
				}
				cfg.declaration = declaredWorkarea(tt.declared)
			}
			res, _ := runScriptedSession(t, cfg)
			if agentRan {
				t.Error("an agent started without the commit under review")
			}
			if res.Status != "failed" || res.FailureMode != FailureWorktreeProvision {
				t.Errorf("Status = %q, FailureMode = %q, want failed as %q", res.Status, res.FailureMode, FailureWorktreeProvision)
			}
			for _, want := range tt.wantText {
				if !strings.Contains(res.Error, want) {
					t.Errorf("Error = %q, want it to mention %q", res.Error, want)
				}
			}
		})
	}
}
