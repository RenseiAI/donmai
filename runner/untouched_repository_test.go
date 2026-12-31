package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/runtime/workarea"
	"github.com/RenseiAI/donmai/stagewire"
)

// commitFile commits one file, or an empty commit when name is "".
func commitFile(t *testing.T, dir, name string) {
	t.Helper()
	if name != "" {
		writeFile(t, dir, name, "change\n")
		gitRun(t, dir, "add", "-A")
	}
	gitRun(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-q", "--allow-empty", "-m", "change")
}

// commitUpstream adds a commit to a branch of a bare repository, as someone
// else's push does.
func commitUpstream(t *testing.T, bare, branch string) {
	t.Helper()
	gitRun(t, bare, "update-ref", "refs/heads/"+branch, bareCommit(t, bare, "upstream"))
}

// startedCheckout clones a repository named "other" the way a session starts on
// it, and returns the bare repository too.
func startedCheckout(t *testing.T) (string, rescueTarget) {
	t.Helper()
	bare, dir := makeBareRepo(t), filepath.Join(t.TempDir(), "other")
	seed := filepath.Join(t.TempDir(), "seed")
	gitRun(t, bare, "clone", "-q", bare, seed)
	writeFile(t, seed, ".gitignore", "ignored/\n")
	commitFile(t, seed, "dist/app.js")
	gitRun(t, seed, "push", "-q", "origin", "HEAD:main")
	commitUpstream(t, bare, "feature")
	// A release tag can name a commit no branch has.
	gitRun(t, bare, "update-ref", "refs/tags/released", bareCommit(t, bare, "release"))
	gitRun(t, bare, "clone", "-q", bare, dir)
	gitRun(t, dir, "checkout", "-q", "-b", "session")
	target := rescueTarget{name: "other", path: dir, base: gitRun(t, dir, "rev-parse", "HEAD")}
	var err error
	if target.startRefs, err = target.refs(t.Context()); err != nil {
		t.Fatal(err)
	}
	return bare, target
}

// TestExcuseUntouched pins the one decision that differs from asking every
// mutable repository for a pull request: want "" excuses the sibling, any
// other text is why it still owes one. Nothing else on the result may change.
func TestExcuseUntouched(t *testing.T) {
	const pushed = "commits that are not upstream"
	for _, tc := range []struct {
		name, want string
		sparse     bool
		act        func(t *testing.T, dir, bare string)
	}{
		{name: "nothing done"},
		{name: "fetched", act: func(t *testing.T, dir, bare string) {
			commitUpstream(t, bare, "main")
			commitUpstream(t, bare, "new")
			gitRun(t, dir, "fetch", "-q")
		}},
		{name: "pulled", act: func(t *testing.T, dir, bare string) {
			commitUpstream(t, bare, "main")
			gitRun(t, dir, "pull", "-q", "--ff-only", "origin", "main")
		}},
		{name: "pulled on main", act: func(t *testing.T, dir, bare string) {
			commitUpstream(t, bare, "main")
			gitRun(t, dir, "checkout", "-q", "main")
			gitRun(t, dir, "pull", "-q")
		}},
		{name: "pulled and republished", act: func(t *testing.T, dir, bare string) {
			commitUpstream(t, bare, "main")
			gitRun(t, dir, "pull", "-q", "--ff-only", "origin", "main")
			gitRun(t, dir, "push", "-q", "origin", "HEAD:refs/heads/session")
		}},
		{name: "looked at a branch", act: func(t *testing.T, dir, _ string) {
			gitRun(t, dir, "checkout", "-q", "feature")
			gitRun(t, dir, "checkout", "-q", "-")
		}},
		{name: "left on an upstream commit", act: func(t *testing.T, dir, _ string) { gitRun(t, dir, "checkout", "-q", "origin/feature") }},
		{name: "own branch and tag without a commit", act: func(t *testing.T, dir, _ string) {
			gitRun(t, dir, "checkout", "-q", "-b", "look")
			gitRun(t, dir, "update-ref", "refs/tags/here", "HEAD")
		}},
		{name: "edit stashed and dropped", act: func(t *testing.T, dir, _ string) {
			writeFile(t, dir, "dist/app.js", "edit")
			gitRun(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "stash", "-q")
			gitRun(t, dir, "stash", "drop", "-q")
		}},
		{name: "commit discarded", want: "commit was made", act: func(t *testing.T, dir, _ string) {
			commitFile(t, dir, "")
			gitRun(t, dir, "reset", "-q", "--hard", "HEAD~1")
		}},
		{name: "ignored file", act: func(t *testing.T, dir, _ string) { writeFile(t, dir, "ignored/cache", "x") }},
		{name: "declared sparse", sparse: true, act: func(t *testing.T, dir, _ string) { gitRun(t, dir, "sparse-checkout", "set", "docs") }},
		{name: "repacked", act: func(t *testing.T, dir, _ string) { gitRun(t, dir, "gc", "-q") }},

		{name: "new file", want: "uncommitted", act: func(t *testing.T, dir, _ string) {
			gitRun(t, dir, "config", "status.showUntrackedFiles", "no")
			writeFile(t, dir, "coverage/lcov.info", "x")
		}},
		{name: "tracked build output", want: "uncommitted", act: func(t *testing.T, dir, _ string) { writeFile(t, dir, "dist/app.js", "edit") }},
		{name: "mode change", want: "uncommitted", act: func(t *testing.T, dir, _ string) {
			gitRun(t, dir, "config", "core.fileMode", "false")
			if err := os.Chmod(filepath.Join(dir, "dist/app.js"), 0o700); err != nil { //nolint:gosec // G302: the mode is the change.
				t.Fatal(err)
			}
		}},
		{name: "skip-worktree edit", want: "uncommitted", act: func(t *testing.T, dir, _ string) {
			gitRun(t, dir, "update-index", "--skip-worktree", "dist/app.js")
			writeFile(t, dir, "dist/app.js", "edit")
		}},
		{name: "skip-worktree deletion", want: "hidden", act: func(t *testing.T, dir, _ string) {
			gitRun(t, dir, "update-index", "--skip-worktree", "dist/app.js")
			_ = os.Remove(filepath.Join(dir, "dist/app.js"))
		}},
		{name: "assume-unchanged edit", want: "hidden", act: func(t *testing.T, dir, _ string) {
			gitRun(t, dir, "update-index", "--assume-unchanged", "dist/app.js")
			writeFile(t, dir, "dist/app.js", "edit")
		}},
		{name: "commit", want: pushed, act: func(t *testing.T, dir, _ string) { commitFile(t, dir, "") }},
		{name: "commit on another branch", want: pushed, act: func(t *testing.T, dir, _ string) {
			gitRun(t, dir, "checkout", "-q", "main")
			commitFile(t, dir, "")
			gitRun(t, dir, "checkout", "-q", "-")
		}},
		{name: "commit under a tag", want: pushed, act: func(t *testing.T, dir, _ string) {
			commitFile(t, dir, "")
			gitRun(t, dir, "update-ref", "refs/tags/kept", "HEAD")
			gitRun(t, dir, "reset", "-q", "--hard", "HEAD~1")
		}},
		{name: "stash", want: pushed, act: func(t *testing.T, dir, _ string) {
			writeFile(t, dir, "dist/app.js", "edit")
			gitRun(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "stash", "-q")
		}},
		{name: "pushed", want: pushed, act: func(t *testing.T, dir, _ string) {
			commitFile(t, dir, "")
			gitRun(t, dir, "push", "-q", "origin", "HEAD:refs/heads/session")
		}},
		{name: "pushed and cleaned up", want: pushed, act: func(t *testing.T, dir, _ string) {
			gitRun(t, dir, "checkout", "-q", "-b", "own")
			commitFile(t, dir, "")
			gitRun(t, dir, "push", "-q", "origin", "own")
			gitRun(t, dir, "checkout", "-q", "main")
			gitRun(t, dir, "branch", "-q", "-D", "own")
		}},
		{name: "pushed to main", want: pushed, act: func(t *testing.T, dir, _ string) {
			gitRun(t, dir, "checkout", "-q", "main")
			commitFile(t, dir, "")
			gitRun(t, dir, "push", "-q", "origin", "main")
		}},
		{name: "pushed by address, then fetched", want: pushed, act: func(t *testing.T, dir, bare string) {
			commitFile(t, dir, "")
			gitRun(t, dir, "push", "-q", "file://"+bare, "HEAD:refs/heads/session")
			gitRun(t, dir, "fetch", "-q")
		}},
		{name: "pushed to main by address, then fetched", want: "commit was made", act: func(t *testing.T, dir, bare string) {
			commitFile(t, dir, "")
			gitRun(t, dir, "push", "-q", "file://"+bare, "HEAD:refs/heads/main")
			gitRun(t, dir, "fetch", "-q")
		}},
		{name: "pushed, then every ref to it deleted", want: "commit was made", act: func(t *testing.T, dir, _ string) {
			gitRun(t, dir, "checkout", "-q", "-b", "own")
			commitFile(t, dir, "")
			gitRun(t, dir, "push", "-q", "origin", "own")
			gitRun(t, dir, "checkout", "-q", "session")
			gitRun(t, dir, "branch", "-q", "-D", "own")
			gitRun(t, dir, "branch", "-q", "-dr", "origin/own")
		}},
		{name: "no reflog", want: "reflog", act: func(t *testing.T, dir, _ string) {
			gitRun(t, dir, "reflog", "expire", "--expire=now", "--all")
		}},
		{name: "linked worktree", want: "worktrees", act: func(t *testing.T, dir, _ string) {
			gitRun(t, dir, "worktree", "add", "-q", filepath.Join(t.TempDir(), "linked"), "origin/main")
		}},
		{name: "submodule", want: "modules", act: func(t *testing.T, dir, _ string) {
			if err := os.MkdirAll(filepath.Join(dir, ".git", "modules", "lib"), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unreadable directory", want: "src", act: func(t *testing.T, dir, _ string) {
			if os.Geteuid() == 0 {
				t.Skip("root reads every directory")
			}
			writeFile(t, dir, "src/new.go", "package src\n")
			locked := filepath.Join(dir, "src")
			if err := os.Chmod(locked, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:gosec // G302: directory in t.TempDir()
		}},
		{name: "broken index", want: "git", act: func(t *testing.T, dir, _ string) { writeFile(t, dir, ".git/index", "invalid") }},
		{name: "checkout removed", want: "git", act: func(_ *testing.T, dir, _ string) { _ = os.RemoveAll(dir) }},
		{name: "stopped", want: "canceled"},
		{name: "start not recorded", want: "start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bare, target := startedCheckout(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.act != nil {
				tc.act(t, target.path, bare)
			}
			excused := tc.want == ""
			switch tc.name {
			case "stopped":
				cancel()
			case "start not recorded":
				target.startRefs = nil
			}
			got := target.untouched(ctx, tc.sparse)
			if (got == nil) != (tc.want == "") || got != nil && !strings.Contains(got.Error(), tc.want) {
				t.Errorf("untouched = %v, want %q", got, tc.want)
			}

			selected := workarea.NormalizedRepository{Name: "primary", Authority: workarea.RepositoryMutable}
			other := workarea.NormalizedRepository{Name: "other", Authority: workarea.RepositoryMutable}
			declaration := &workarea.NormalizedDeclaration{Selected: selected, Repositories: []workarea.NormalizedRepository{selected, other}}
			res := &Result{rescueTargets: []rescueTarget{{name: "primary"}, target}}
			res.PullRequestURL = followUpPR
			res.BackstopReport = &agent.BackstopReport{Repositories: []agent.RepositoryBackstopReport{{Name: "primary", Report: agent.BackstopReport{PRCreated: true}}}}
			if tc.sparse {
				declaration.Repositories[1].Source.Paths = []string{"docs"}
			}
			var qw QueuedWork
			qw.WorkType = WorkTypeDevelopmentStr
			want := *res
			want.untouchedMissing = excused
			minimalRunner(t).excuseUntouched(ctx, qw, res, "session", declaration)
			if !reflect.DeepEqual(*res, want) {
				t.Errorf("excused = %v, want %v; result %+v", res.untouchedMissing, excused, *res)
			}
		})
	}
}

// TestUpstreamStart: only a checkout that starts on an upstream commit can be
// excused later. One restored from another host has the commits of the session
// before it and no branch of origin.
func TestUpstreamStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  func(t *testing.T, dir string)
		ok   bool
	}{
		{name: "clone", act: func(*testing.T, string) {}, ok: true},
		{name: "release tag", act: func(t *testing.T, dir string) { gitRun(t, dir, "checkout", "-q", "--detach", "released") }, ok: true},
		{name: "earlier commit", act: func(t *testing.T, dir string) { commitFile(t, dir, "") }},
		{name: "restored", act: func(t *testing.T, dir string) {
			for _, ref := range []string{originBranches + "HEAD", originBranches + "main", originBranches + "feature", "refs/tags/released"} {
				gitRun(t, dir, "update-ref", "--no-deref", "-d", ref)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, target := startedCheckout(t)
			tc.act(t, target.path)
			refs, err := target.upstreamStart(t.Context())
			if (err == nil) != tc.ok || (refs != nil) != tc.ok {
				t.Errorf("refs %v, error %v; want recorded = %v", refs, err, tc.ok)
			}
		})
	}
}

// TestExcuseUntouched_SelectedRepository: an untouched repository beside a
// delivered one does not make up for the selected repository's own pull
// request.
func TestExcuseUntouched_SelectedRepository(t *testing.T) {
	_, target := startedCheckout(t)
	for _, tc := range []struct {
		name      string
		authority workarea.RepositoryAuthority
		pr, claim string
		want      bool
	}{
		{name: "delivered", authority: workarea.RepositoryMutable, pr: followUpPR, want: true},
		{name: "claim refused", authority: workarea.RepositoryMutable, claim: followUpPR},
		{name: "read-only", authority: workarea.RepositoryReadOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := workarea.NormalizedRepository{Name: "primary", Authority: tc.authority}
			declaration := &workarea.NormalizedDeclaration{Selected: selected, Repositories: []workarea.NormalizedRepository{
				selected, {Name: "delivered", Authority: workarea.RepositoryMutable}, {Name: "other", Authority: workarea.RepositoryMutable},
			}}
			res := &Result{rescueTargets: []rescueTarget{{name: "primary"}, {name: "delivered"}, target}}
			res.PullRequestURL = tc.pr
			res.Manifest = &agent.TurnManifest{Repositories: &[]agent.TurnManifestRepository{{Name: "primary", PullRequestURL: tc.claim}}}
			res.BackstopReport = &agent.BackstopReport{Repositories: []agent.RepositoryBackstopReport{{Name: "delivered", Report: agent.BackstopReport{PRURL: followUpPR, PRCreated: true}}}}
			var qw QueuedWork
			qw.WorkType = WorkTypeDevelopmentStr
			minimalRunner(t).excuseUntouched(t.Context(), qw, res, "session", declaration)
			if res.untouchedMissing != tc.want {
				t.Errorf("excused = %v, want %v", res.untouchedMissing, tc.want)
			}
		})
	}
}

// stubForge answers gh the way the forge does: it opens pull request 9, but
// not for a branch without commits beyond main, and only in a repository that
// is not named in refuse.
func stubForge(t *testing.T, refuse string) {
	t.Helper()
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "repo" ]; then echo PRIVATE; exit 0; fi
if [ "$2" = "view" ]; then exit 1; fi
while [ $# -gt 0 ]; do
  case "$1" in --head) head="$2";; --repo) repo="$2";; esac
  shift
done
case " %s " in *" $repo "*) echo "forbidden" 1>&2; exit 1;; esac
if [ "$(git rev-list --count "$(git ls-remote origin refs/heads/main | cut -f1)..HEAD")" = 0 ]; then
  echo "No commits between main and $head" 1>&2; exit 1
fi
echo "https://github.com/$repo/pull/9"
`, refuse)
	if err := testexec.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestRun_UntouchedRepository runs whole sessions. The expected end of each is
// computed from the rule that every mutable repository owes a pull request;
// untouched marks the only sessions that may end differently.
func TestRun_UntouchedRepository(t *testing.T) {
	const otherRepository = followUpRepository + "-other"
	otherPR := strings.Replace(followUpPR, "/repo/", "/repo-other/", 1)
	inventedPR := strings.TrimSuffix(followUpPR, "7") + "5"
	deliver := func(t *testing.T, dir string) {
		commitFile(t, dir, "work.txt")
		gitRun(t, dir, "push", "-q", "origin", "HEAD:refs/heads/"+scriptedSessionBranch, "HEAD:refs/pull/7/head")
	}
	for _, tc := range []struct {
		name string
		act  func(t *testing.T, primary, other, otherBare string)
		// idle: the agent does nothing in the selected repository.
		// claim: its manifest names a pull request for the other one,
		// invent: one for the selected repository that does not exist.
		idle, claim, invent bool
		// topology of the other repository: context is read-only, ref pins it.
		context bool
		ref     string
		refuse  string
		resumed bool
		budget  bool
		crash   bool
		// silent: the turn ends without a result.
		silent bool
		// foreign: pull request 7 is somebody else's, and the agent reports it.
		foreign bool

		untouched bool
		failure   string
		pr        string
	}{
		{name: "sibling untouched", untouched: true, pr: followUpPR},
		{name: "sibling pulled", untouched: true, pr: followUpPR, act: func(t *testing.T, _, other, bare string) {
			commitUpstream(t, bare, "main")
			gitRun(t, other, "pull", "-q", "--ff-only", "origin", "main")
		}},
		{name: "sibling untouched at a budget stop", budget: true, untouched: true, pr: followUpPR},
		{name: "selected untouched", idle: true, claim: true, untouched: true, act: func(t *testing.T, _, other, _ string) { deliver(t, other) }},
		{name: "selected untouched at a budget stop", idle: true, claim: true, budget: true, untouched: true, act: func(t *testing.T, _, other, _ string) { deliver(t, other) }},

		{name: "sibling committed", refuse: "example/repo-other", failure: FailureBackstop, pr: followUpPR, act: func(t *testing.T, _, other, _ string) { commitFile(t, other, "work.txt") }},
		{name: "sibling changed", refuse: "example/repo-other", failure: FailureBackstop, pr: followUpPR, act: func(t *testing.T, _, other, _ string) { writeFile(t, other, "work.txt", "x") }},
		{name: "sibling changed, recovered", pr: followUpPR, act: func(t *testing.T, _, other, _ string) { writeFile(t, other, "work.txt", "x") }},
		{name: "pinned sibling changed, recovered", ref: "main", pr: followUpPR, act: func(t *testing.T, _, other, _ string) { writeFile(t, other, "work.txt", "x") }},
		{name: "sibling changed at a budget stop", budget: true, failure: FailureBudgetExceeded, pr: followUpPR, act: func(t *testing.T, _, other, _ string) { writeFile(t, other, "work.txt", "x") }},
		{name: "nothing done", idle: true, failure: FailureNoChanges},
		{name: "nothing done, pull request claimed", idle: true, claim: true, failure: FailureBackstop},
		{name: "claimed pull request of the sibling does not exist", idle: true, claim: true, failure: FailureBackstop, act: func(t *testing.T, _, other, _ string) { commitFile(t, other, "work.txt") }},
		{name: "sibling pushed to main by address", failure: FailureBackstop, pr: followUpPR, act: func(t *testing.T, _, other, bare string) {
			commitFile(t, other, "work.txt")
			gitRun(t, other, "push", "-q", "file://"+bare, "HEAD:refs/heads/main")
			gitRun(t, other, "fetch", "-q")
		}},
		{name: "nothing done, somebody else's pull request checked out", idle: true, foreign: true, failure: FailureBackstop, pr: followUpPR, act: func(t *testing.T, primary, _, _ string) {
			gitRun(t, primary, "fetch", "-q", "origin", "refs/pull/7/head:theirs")
			gitRun(t, primary, "checkout", "-q", "theirs")
		}},
		{name: "resumed and delivered, sibling not looked at", resumed: true, failure: FailureBackstop, pr: followUpPR},
		{name: "resumed, all delivered before", idle: true, resumed: true, failure: FailureBackstop, pr: strings.TrimSuffix(followUpPR, "7") + "9"},
		{name: "resumed work without its pull request", idle: true, claim: true, resumed: true, refuse: "example/repo", failure: FailureBackstop, act: func(t *testing.T, _, other, _ string) { deliver(t, other) }},
		{name: "claimed pull request of the selected repository does not exist", invent: true, failure: FailureBackstop, pr: inventedPR},
		{name: "agent failed", crash: true, failure: FailureBackstop, pr: followUpPR},
		{name: "agent ended without a result", silent: true, failure: FailureBackstop, pr: followUpPR},

		{name: "both delivered, agent back on main", claim: true, pr: followUpPR, act: func(t *testing.T, primary, other, _ string) {
			deliver(t, other)
			gitRun(t, primary, "checkout", "-q", "main")
			gitRun(t, other, "checkout", "-q", "main")
		}},
		{name: "one repository with a context, leftovers", context: true, pr: followUpPR, act: func(t *testing.T, primary, _, _ string) {
			writeFile(t, primary, "coverage/lcov.info", "x")
			gitRun(t, primary, "checkout", "-q", "main")
			gitRun(t, primary, "branch", "-q", "-D", scriptedSessionBranch)
		}},
		{name: "one repository with a context, resumed", context: true, idle: true, resumed: true, pr: strings.TrimSuffix(followUpPR, "7") + "9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primaryBare, otherBare := githubRepositoryFixture(t, followUpRepository), githubRepositoryFixture(t, otherRepository)
			stubForge(t, tc.refuse)
			decl := &workarea.RepositoryDeclarationV1{Protocol: workarea.ProtocolSessionRootV1, Repositories: []workarea.DeclaredRepositoryV1{
				{Source: workarea.RepositorySource{Repository: followUpRepository}, Name: "primary", Role: workarea.RepositoryRolePrimary, Authority: workarea.RepositoryMutable},
				{Source: workarea.RepositorySource{Repository: otherRepository, Ref: tc.ref}, Name: "other", Role: workarea.RepositoryRoleSecondary, Authority: workarea.RepositoryMutable},
			}}
			if tc.context {
				decl.Repositories[1].Role, decl.Repositories[1].Authority = workarea.RepositoryRoleContext, workarea.RepositoryReadOnly
			}
			turn := verdictScriptTurn{text: "WORK_RESULT: passed", crash: tc.crash, silentClose: tc.silent}
			if !tc.idle {
				turn.text = "Opened " + followUpPR + "\n" + turn.text
				turn.files = map[string]string{"fix.go": "package fix\n"}
				turn.push = []string{"refs/pull/7/head", "refs/heads/" + scriptedSessionBranch}
			}
			if tc.foreign {
				gitRun(t, primaryBare, "update-ref", "refs/pull/7/head", bareCommit(t, primaryBare, "theirs"))
				turn.text = "Read " + followUpPR + "\n" + turn.text
			}
			if tc.claim {
				turn.manifest = `{"schemaVersion":1,"verdict":"passed","repositories":[{"name":"primary"},{"name":"other","pullRequestUrl":"` + otherPR + `"}]}`
			}
			if tc.invent {
				turn.text, turn.push = "WORK_RESULT: passed", nil
				turn.manifest = `{"schemaVersion":1,"verdict":"passed","repositories":[{"name":"primary","pullRequestUrl":"` + inventedPR + `"},{"name":"other"}]}`
			}
			if tc.act != nil {
				turn.during = func(t *testing.T, cwd string) {
					tc.act(t, cwd, filepath.Join(filepath.Dir(cwd), "other"), otherBare)
				}
			}
			cfg := scriptedSession{workType: "development", skipSteering: true, declaration: decl, backstop: true}
			if tc.budget {
				cfg.budget = tokenBudget()
				turn.events = concat(modelCall(turn.text, 500), modelCall("Checking CI.", 700, "checks"), modelCall("Next", 50))
				turn.text = ""
			}
			if tc.resumed {
				commitUpstream(t, primaryBare, "agent/earlier")
				cfg.work = func(q *QueuedWork) {
					q.Resume = &conversation.ResumeOutcome{PredecessorSessionID: "earlier", Workspace: &conversation.WorkspaceOutcome{Policy: conversation.WorkspacePolicyBranch, Branch: "agent/earlier"}}
					q.ResumeBriefing = "Prior work."
				}
			}
			cfg.turns = []verdictScriptTurn{turn}
			res, _ := runScriptedSession(t, cfg)

			normalized, err := decl.Normalize()
			if err != nil {
				t.Fatal(err)
			}
			missing := missingMutablePullRequests(res, normalized)
			owes := len(missing) > 0 || res.PullRequestURL == ""
			if owes != (tc.untouched || tc.failure != "") {
				t.Fatalf("missing pull requests %v do not match the case", missing)
			}
			if status := map[bool]string{true: "completed", false: "failed"}[!owes || tc.untouched]; res.Status != status || res.FailureMode != tc.failure || res.PullRequestURL != tc.pr {
				t.Errorf("got %s %q %s (%s), want %s %q %s", res.Status, res.FailureMode, res.PullRequestURL, res.Error, status, tc.failure, tc.pr)
			}
			if tc.failure == FailureBackstop && !strings.HasPrefix(res.Error, "completion contract missing pull requests for mutable repositories: "+strings.Join(missing, ", ")) {
				t.Errorf("error = %s", res.Error)
			}
			if tc.failure == "" && res.Error != "" {
				t.Errorf("error on a completed session: %s", res.Error)
			}
			if (res.BudgetBreach != nil) != tc.budget {
				t.Errorf("budget breach = %+v", res.BudgetBreach)
			}
			var qw QueuedWork
			qw.WorkType = cfg.workType
			want := stagewire.OutcomeSuccess
			if tc.failure != "" {
				want = stagewire.OutcomeFailure
			}
			if got := classifyStageOutcome(qw, res).outcome; got != want {
				t.Errorf("stage outcome = %s, want %s", got, want)
			}
			if tc.untouched && res.BackstopReport != nil && res.BackstopReport.DeliveryOutcome == agent.DeliveryOutcomeNoChanges {
				t.Error("a delivered session reads as one without changes")
			}
		})
	}
}
