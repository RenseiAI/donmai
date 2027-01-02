//go:build darwin || linux

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/prompt"
	providerstub "github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/sessionshim"
)

func folderShell(t *testing.T, script string, args ...string) {
	t.Helper()
	if out, err := exec.CommandContext(t.Context(), "sh", append([]string{"-ec", script, "sh"}, args...)...).CombinedOutput(); err != nil { //nolint:gosec // fixed test scripts
		t.Errorf("%v %s", err, out)
	}
}

// startFolderSession runs a terminal session that runs exit once the move asks
// it to end. Its arguments are the work folder, the spare one, the place for the
// original, the repository, the branch and the remote.
func startFolderSession(t *testing.T, fx folderSwapFixture, exit string) (*Daemon, *sessionshim.Shim) {
	t.Helper()
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, []string{
		"sh", "-c", "cat; set -e; " + exit, "sh", fx.workareaRoot, fx.spare, fx.away, fx.repoDir, fx.branch, fx.bareRemote,
	})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	return d, shim
}

// The agent makes a repository while the move waits for the safe point. The
// first capture reads it, and the exit script replaces it with a reset copy.
func TestMoveFolderCreatedWhileWaiting(t *testing.T) {
	fx := newFolderSwapFixture(t)
	hidden := fx.workareaRoot + ".hidden"
	if err := os.Rename(fx.repoDir, hidden); err != nil {
		t.Fatal(err)
	}
	d, shim := startFolderSession(t, fx, `cp -R "$4" "$2/copy"; git -C "$2/copy" reset -q --hard "origin/$5"; git -C "$2/copy" clean -fdq; mv "$4" "$3"; mv "$2/copy" "$4"`)
	var once sync.Once
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}, TurnCompleted: func() (bool, <-chan struct{}) {
		once.Do(func() {
			if err := os.Rename(hidden, fx.repoDir); err != nil {
				t.Error(err)
			}
		})
		return true, nil
	}})
	w := postMove(d, folderSwapBody)
	if _, err := os.Stat(filepath.Join(fx.away, "new_feature.go")); err != nil {
		t.Fatalf("not replaced: %v (%d %s)", err, w.Code, w.Body)
	}
	requireFolderIncomplete(t, fx, w, true)
	// A lost reply is no lost work: every later one names the checkpoint again.
	kept := decodeFolderSwap(t, w).KeptCheckpoints
	w = postMove(d, strings.Replace(folderSwapBody, `"swap"`, `"again"`, 1))
	if later := decodeFolderSwap(t, w).KeptCheckpoints; len(kept) != 1 || !slices.Contains(later, kept[0]) {
		t.Errorf("SILENT LOSS: the later reply names %+v, want %+v", later, kept)
	}
}

// The repository is replaced while the first capture reads it, so the reset
// copy must not become the checkpoint. Nothing is pushed yet.
func TestMoveFolderReplacedDuringFirstCapture(t *testing.T) {
	fx := newFolderSwapFixture(t)
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, []string{"cat"})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	var once sync.Once
	d.opts.GitAuth = func(context.Context, string) (string, bool, error) {
		once.Do(func() { folderShell(t, `mv "$1" "$3"; mv "$2/app" "$1"`, fx.repoDir, fx.spare, fx.away) })
		return "", false, nil
	}
	w := postMove(d, folderSwapBody)
	requireFolderRefused(t, fx, shim, w)
	if res := decodeFolderSwap(t, w); len(res.KeptCheckpoints) != 0 || !strings.Contains(res.Error, `repository "app" was replaced`) {
		t.Errorf("the capture itself did not notice: %s", w.Body)
	}
}

// What a session did with nested checkouts before the move never refuses it.
func TestMoveFolderOrdinarySessions(t *testing.T) {
	const ignore = `printf 'build/\n.claude/\n*.log\n' > "$1/.gitignore"; `
	for _, tc := range []struct{ name, before, after string }{
		{"build folder made again", ignore + `mkdir "$1/build"; echo x > "$1/build/o"`, `rm -r "$1/build"; mkdir "$1/build"`},
		{"clean build removes a dependency checkout", ignore + `mkdir -p "$1/build/_deps"; git clone -q -b "$3" "$2" "$1/build/_deps/dep"`, `rm -rf "$1/build/_deps/dep"`},
		{"agent worktree removed", ignore + `git -C "$1" worktree add -q --detach "$1/.claude/worktrees/a"`, `git -C "$1" worktree remove --force "$1/.claude/worktrees/a"`},
		{"nested checkout moved away", `git clone -q -b "$3" "$2" "$1/nested"`, `mv "$1/nested" "$1/../../"$(basename "$(dirname "$1")").nested`},
		{"repository cloned again", ``, `cp -R "$1" "$1.again"; rm -rf "$1"; mv "$1.again" "$1"`},
		{"split index", `git -C "$1" config core.splitIndex true; git -C "$1" update-index --split-index`, ``},
		{"ignored checkout stays", ignore + `git clone -q -b "$3" "$2" "$1/build/dep"`, ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFolderSwapFixture(t)
			if tc.before != "" {
				folderShell(t, tc.before, fx.repoDir, fx.bareRemote, fx.branch)
			}
			d, _ := startFolderSession(t, fx, `echo late > "$4/late"`)
			if tc.name == "nested checkout moved away" {
				// The refusal tells the person to move it away. Then the move works.
				w := postMove(d, `{"moveId":"first","ptyQuietIntervalMs":10}`)
				if w.Code != 409 || !strings.Contains(w.Body.String(), "nested") {
					t.Fatalf("nested checkout: %d %s", w.Code, w.Body)
				}
			}
			if tc.after != "" {
				folderShell(t, tc.after, fx.repoDir)
			}
			requireFolderMoved(t, fx, postMove(d, folderSwapBody))
		})
	}
}

// The folder stays the same, but the exit script throws the work away. The
// first checkpoint is then the only copy.
func TestMoveFolderResetInPlace(t *testing.T) {
	fx := newFolderSwapFixture(t)
	d, _ := startFolderSession(t, fx, `cd "$4"; git reset -q --hard; git clean -fdq`)
	w := postMove(d, folderSwapBody)
	if res := decodeFolderSwap(t, w); w.Code != 200 || res.TerminalStatus != "moved" || fx.git(t, "ls-tree", res.Checkpoint.Repos[0].CheckpointSHA, "new_feature.go") != "" {
		t.Fatalf("expected a move of the clean state, got %d %s", w.Code, w.Body)
	}
	kept := requireKeptWork(t, fx, w, 1)
	// All such references of one repository have one name to list them by.
	if got := fx.git(t, "for-each-ref", "--format=%(refname)", worktree.MoveCheckpointRefPrefix+"recovery-*"); got != kept[0].Ref {
		t.Errorf("listed %q, want %q", got, kept[0].Ref)
	}
	// The printed command works where pushes go elsewhere, and only for the
	// commit that it names.
	_, remove, found := strings.Cut(kept[0].String(), "no longer needed: ")
	folderShell(t, `git -C "$1" config remote.origin.pushurl "$1/elsewhere"`, fx.repoDir)
	other := exec.CommandContext(t.Context(), "sh", "-c", strings.Replace(remove, kept[0].SHA, fx.git(t, "rev-parse", fx.branch), 1)) //nolint:gosec // the command under test
	other.Dir = fx.repoDir
	if out, err := other.CombinedOutput(); !found || err == nil {
		t.Errorf("removed another commit: %s", out)
	}
	requireKeptWork(t, fx, w, 1)
	folderShell(t, `cd "$1"; `+remove, fx.repoDir)
	if got := fx.git(t, "for-each-ref", "--format=%(refname)", kept[0].Ref); got != "" {
		t.Errorf("the command left %s", got)
	}
}

// requireNewRepositoryNamed checks the loud result for a repository that no
// checkpoint holds.
func requireNewRepositoryNamed(t *testing.T, fx folderSwapFixture, w *httptest.ResponseRecorder, path string) {
	t.Helper()
	requireFolderIncomplete(t, fx, w, false)
	if !strings.Contains(w.Body.String(), `repository \"`+path+`\" is new`) || strings.Contains(w.Body.String(), "folder kept") {
		t.Errorf("the new repository is not named: %s", w.Body)
	}
}

func TestMoveFolderNewRepository(t *testing.T) {
	const clone = `git clone -q -b "$5" "$6" "$1/zz-new"; echo work > "$1/zz-new/work"`
	t.Run("by the exit script", func(t *testing.T) {
		fx := newFolderSwapFixture(t)
		d, _ := startFolderSession(t, fx, clone)
		requireNewRepositoryNamed(t, fx, postMove(d, folderSwapBody), "zz-new")
	})
	// In an ordinary folder no compared time changes, only the second search
	// finds it.
	for _, parent := range []string{"", "notes"} {
		t.Run("during the final capture/"+parent, func(t *testing.T) {
			fx := newFolderSwapFixture(t)
			folder := filepath.Join(fx.workareaRoot, parent)
			if err := os.MkdirAll(folder, 0o700); err != nil {
				t.Fatal(err)
			}
			d, _ := startFolderSession(t, fx, `echo late > "$4/late"`)
			var once sync.Once
			onFinalCapture(d, func(string) {
				once.Do(func() { folderShell(t, clone, folder, "", "", "", fx.branch, fx.bareRemote) })
			})
			requireNewRepositoryNamed(t, fx, postMove(d, folderSwapBody), filepath.Join(parent, "zz-new"))
		})
	}
}

// The repository is replaced right after the final capture, and stays so.
func TestMoveFolderReplacedAfterFinalCapture(t *testing.T) {
	fx := newFolderSwapFixture(t)
	d, _ := startFolderSession(t, fx, ":")
	d.moveRefresh = func(ctx context.Context, root string, first worktree.MoveCheckpointResult, opts worktree.CreateMoveCheckpointOptions) (worktree.MoveCheckpointResult, error) {
		res, err := worktree.RefreshMoveCheckpoint(ctx, root, first, opts)
		folderShell(t, `mv "$1" "$3"; mv "$2/app" "$1"`, fx.repoDir, fx.spare, fx.away)
		return res, err
	}
	requireFolderIncomplete(t, fx, postMove(d, folderSwapBody), true)
}

// onFinalCapture calls act with the remote of each repository that the final
// capture is about to read. It reads a repository's files after that call.
func onFinalCapture(d *Daemon, act func(remote string)) (attempts *atomic.Int32) {
	var final atomic.Bool
	attempts = &atomic.Int32{}
	d.opts.GitAuth = func(_ context.Context, url string) (string, bool, error) {
		if final.Load() {
			act(url)
		}
		return "", false, nil
	}
	d.moveRefresh = func(ctx context.Context, root string, first worktree.MoveCheckpointResult, opts worktree.CreateMoveCheckpointOptions) (worktree.MoveCheckpointResult, error) {
		attempts.Add(1)
		final.Store(true)
		defer final.Store(false)
		return worktree.RefreshMoveCheckpoint(ctx, root, first, opts)
	}
	return attempts
}

// A process outside the session puts another folder in place while the final
// capture reads a repository, and the original back before the comparison. Once,
// the capture is repeated and reads the original. If it happens every time, the
// move is incomplete. An older copy equals the first checkpoint, so that the
// capture finds no change and has nothing to push.
func TestMoveFolderAwayAndBackDuringFinalCapture(t *testing.T) {
	for _, tc := range []struct {
		name, folder string // relative to the work folder
		older        bool
	}{
		{"repository", "group/app", false},
		{"older repository", "group/app", true},
		{"older parent", "group", true},
		{"Git directory", "group/app/.git", false},
		{"work folder", ".", false},
	} {
		for _, always := range []bool{false, true} {
			if always && tc.name != "older repository" {
				continue
			}
			t.Run(fmt.Sprintf("%s/always=%v", tc.name, always), func(t *testing.T) {
				fx, second := newFolderSwapFixture(t), setupMoveWorkareaFixture(t)
				folderShell(t, `mkdir "$1/group"; mv "$1/app" "$1/group/app"; mv "$2" "$1/other"`, fx.workareaRoot, second.repoDir)
				fx.repoDir = filepath.Join(fx.workareaRoot, "group", "app")
				d, _ := startFolderSession(t, fx, `echo late > "$4/late"`)
				folder, copied := filepath.Join(fx.workareaRoot, tc.folder), filepath.Join(fx.spare, "copy")
				swaps := 0
				attempts := onFinalCapture(d, func(remote string) {
					switch {
					case remote == fx.bareRemote && (always || swaps == 0):
						swaps++
						folderShell(t, `cp -R "$1" "$2"`, fx.workareaRoot, copied)
						app := filepath.Join(copied, "group", "app")
						if tc.older {
							folderShell(t, `rm "$1/late"`, app)
						} else {
							folderShell(t, `git -C "$1" reset -q --hard "origin/$2"; git -C "$1" clean -fdq`, app, fx.branch)
						}
						folderShell(t, `mv "$1" "$2"; mv "$3" "$1"`, folder, fx.away, filepath.Join(copied, tc.folder))
					case remote == second.bareRemote:
						// The first repository is read by now.
						if _, err := os.Lstat(fx.away); err == nil {
							folderShell(t, `mv "$1" "$3"; mv "$2" "$1"; rm -rf "$4"`, folder, fx.away, fmt.Sprintf("%s/used%d", fx.spare, swaps), copied)
						}
					}
				})
				w := postMove(d, folderSwapBody)
				res := decodeFolderSwap(t, w)
				want := int32(2)
				if always {
					want = 1 + 4
				}
				if swaps == 0 || attempts.Load() != want || len(res.Checkpoint.Repos) != 2 {
					t.Fatalf("%d swaps, %d attempts: %d %s", swaps, attempts.Load(), w.Code, w.Body)
				}
				rec := res.Checkpoint.Repos[0]
				if got := fx.git(t, "rev-parse", rec.CheckpointRef); got != rec.CheckpointSHA {
					t.Errorf("%s is %s, reported %s", rec.CheckpointRef, got, rec.CheckpointSHA)
				}
				if fx.git(t, "ls-tree", rec.CheckpointSHA, "new_feature.go") == "" {
					t.Errorf("SILENT LOSS: the checkpoint does not hold the original work")
				}
				if always {
					if w.Code != 500 || res.TerminalStatus == "moved" || !strings.Contains(res.Error, "changed while it was read") {
						t.Errorf("expected incomplete, got %d %s", w.Code, w.Body)
					}
					return
				}
				if w.Code != 200 || fx.git(t, "ls-tree", rec.CheckpointSHA, "late") == "" {
					t.Errorf("SILENT LOSS or needless failure: %d %s", w.Code, w.Body)
				}
			})
		}
	}
}

// The replaced folder is back once the final capture has compared. Only the
// comparison inside the capture can have seen it.
func TestMoveFolderBackAfterComparison(t *testing.T) {
	fx := newFolderSwapFixture(t)
	d, _ := startFolderSession(t, fx, `echo late > "$4/late"`)
	swapped := false
	onFinalCapture(d, func(string) {
		if !swapped {
			swapped = true
			folderShell(t, `cp -R "$1" "$2/copy"; rm "$2/copy/late"; mv "$1" "$3"; mv "$2/copy" "$1"`, fx.repoDir, fx.spare, fx.away)
		}
	})
	refresh := d.moveRefresh
	d.moveRefresh = func(ctx context.Context, root string, first worktree.MoveCheckpointResult, opts worktree.CreateMoveCheckpointOptions) (worktree.MoveCheckpointResult, error) {
		res, err := refresh(ctx, root, first, opts)
		folderShell(t, `mv "$1" "$2/used"; mv "$3" "$1"`, fx.repoDir, fx.spare, fx.away)
		return res, err
	}
	w := postMove(d, folderSwapBody)
	requireFolderIncomplete(t, fx, w, true)
}

// A link in a parent of the work folder is ordinary. The folder itself may not
// be one.
func TestMoveFolderBehindLink(t *testing.T) {
	for _, tc := range []struct {
		name, exit string
		last       bool
		want       int
	}{
		{"parent", `echo late > "$4/late"`, false, 200},
		{"parent, repository replaced", `mv "$4" "$3"; mv "$2/app" "$4"`, false, 500},
		{"parent, link points elsewhere", "", false, 500},
		{"last part", `:`, true, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFolderSwapFixture(t)
			link := filepath.Join(t.TempDir(), "link")
			target, root := filepath.Dir(fx.workareaRoot), filepath.Join(link, filepath.Base(fx.workareaRoot))
			if tc.last {
				target, root = fx.workareaRoot, link
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			exit := tc.exit
			if strings.Contains(tc.name, "elsewhere") {
				other := t.TempDir()
				exit = fmt.Sprintf(`cp -R "$2" %[1]q; rm %[2]q; ln -s %[3]q %[2]q`, filepath.Join(other, filepath.Base(root)), link, other)
			}
			session := fx
			session.workareaRoot, session.repoDir = root, filepath.Join(root, "app")
			d, _ := startFolderSession(t, session, exit)
			w := postMove(d, folderSwapBody)
			if w.Code != tc.want {
				t.Fatalf("got %d %s", w.Code, w.Body)
			}
			switch tc.want {
			case 200:
				requireFolderMoved(t, fx, w)
			case 500:
				requireFolderIncomplete(t, fx, w, true)
			}
		})
	}
}

// The link leads elsewhere after the first push. The folder that was read is
// still there, but the session's path does not reach it any more.
func TestMoveFolderLinkChangedBetweenCaptures(t *testing.T) {
	fx := newFolderSwapFixture(t)
	link, other := filepath.Join(t.TempDir(), "link"), t.TempDir()
	if err := os.Symlink(filepath.Dir(fx.workareaRoot), link); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(link, filepath.Base(fx.workareaRoot))
	hook := fmt.Sprintf("#!/bin/sh\ncp -R %s %s\nrm %[3]s\nln -s %[4]s %[3]s\n", folderSwapQuote(fx.spare), folderSwapQuote(filepath.Join(other, filepath.Base(root))), folderSwapQuote(link), folderSwapQuote(other))
	if err := testexec.WriteFile(filepath.Join(fx.bareRemote, "hooks", "post-receive"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", root, filepath.Join(root, "app"), []string{"cat"})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	w := postMove(d, folderSwapBody)
	if target, err := os.Readlink(link); err != nil || target != other || w.Code != 409 {
		t.Fatalf("expected a refusal after the link changed: %s %v, %d %s", target, err, w.Code, w.Body)
	}
	requireKeptWork(t, fx, w, 1)
	// The reply of a move that ran out of time names it as well.
	d.movePublish = func(ctx context.Context, _, _ string, _ worktree.CreateMoveCheckpointOptions) (*worktree.MoveCheckpointResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	w = postMove(d, `{"moveId":"late","ptyQuietIntervalMs":20,"timeoutMs":1000}`)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "move timeout after 1s") {
		t.Fatalf("expected a timeout, got %d %s", w.Code, w.Body)
	}
	requireKeptWork(t, fx, w, 1)
}

// A linked checkout keeps its Git data elsewhere. Replacing that is a loss too.
func TestMoveFolderGitfile(t *testing.T) {
	fx := newFolderSwapFixture(t)
	metadata := filepath.Join(fx.workareaRoot, "metadata")
	folderShell(t, `mv "$1/.git" "$2"; echo "gitdir: ../metadata" > "$1/.git"`, fx.repoDir, metadata)
	d, _ := startFolderSession(t, fx, `mv "$1/metadata" "$3"; mv "$2/app/.git" "$1/metadata"`)
	w := postMove(d, folderSwapBody)
	requireFolderIncomplete(t, fx, w, true)
	if !strings.Contains(w.Body.String(), "a repository was replaced, is gone or is new") || !strings.Contains(w.Body.String(), filepath.Join(fx.repoDir, ".git")) {
		t.Errorf("the Git directory is not named: %s", w.Body)
	}
}

// The first repository is replaced while the second push is refused. Both
// references are named, and the text says that one may not exist.
func TestMoveFolderReplacedDuringPartialPush(t *testing.T) {
	fx, second := newFolderSwapFixture(t), setupMoveWorkareaFixture(t)
	folderShell(t, `mv "$1" "$2/other"`, second.repoDir, fx.workareaRoot)
	hook := fmt.Sprintf("#!/bin/sh\nmv %[1]s %[2]s\nmv %[3]s %[1]s\nexit 1\n", folderSwapQuote(fx.repoDir), folderSwapQuote(fx.away), folderSwapQuote(filepath.Join(fx.spare, "app")))
	if err := testexec.WriteFile(filepath.Join(second.bareRemote, "hooks", "pre-receive"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	d, _ := startFolderSession(t, fx, ":")
	w := postMove(d, folderSwapBody)
	res := decodeFolderSwap(t, w)
	if w.Code != 409 || len(res.KeptCheckpoints) != 2 {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	if k := res.KeptCheckpoints[0]; fx.git(t, "rev-parse", k.Ref) != k.SHA || strings.Contains(k.Reason, "may be missing") {
		t.Errorf("first repository: %+v", k)
	}
	if k := res.KeptCheckpoints[1]; !strings.Contains(k.Reason, "may be missing") {
		t.Errorf("second repository: %+v", k)
	}
}

// The first repository has its final state on the remote when the push of the
// second is rejected. The reply names that state too, not only the earlier one.
// If the second was also replaced, the text begins with its references: those of
// the first repository do not hold what is missing.
func TestMoveFolderFinalPushPartlyRejected(t *testing.T) {
	t.Run("rejected", func(t *testing.T) { finalPushPartlyRejected(t, false) })
	t.Run("rejected and replaced", func(t *testing.T) { finalPushPartlyRejected(t, true) })
}

func finalPushPartlyRejected(t *testing.T, replaced bool) {
	fx, second := newFolderSwapFixture(t), setupMoveWorkareaFixture(t)
	other := filepath.Join(fx.workareaRoot, "other")
	folderShell(t, `mv "$1" "$2"`, second.repoDir, other)
	replace := ":"
	if replaced {
		replace = fmt.Sprintf("mv %[1]s %[2]s; mv %[3]s %[1]s", folderSwapQuote(other), folderSwapQuote(fx.away), folderSwapQuote(filepath.Join(fx.spare, "app")))
	}
	hook := "#!/bin/sh\nif test -e pushed; then " + replace + "; exit 1; fi\ntouch pushed\n"
	if err := testexec.WriteFile(filepath.Join(second.bareRemote, "hooks", "pre-receive"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	d, _ := startFolderSession(t, fx, `echo late > "$4/late"`)
	w := postMove(d, folderSwapBody)
	res := decodeFolderSwap(t, w)
	if w.Code != 500 || res.TerminalStatus == "moved" {
		t.Fatalf("expected incomplete, got %d %s", w.Code, w.Body)
	}
	named := false
	for _, k := range res.KeptCheckpoints {
		if k.RepoPath == "app" && fx.git(t, "rev-parse", k.Ref) == k.SHA && fx.git(t, "ls-tree", k.SHA, "late") != "" {
			named = strings.Contains(res.Error, k.SHA)
		}
	}
	if !named {
		t.Errorf("the late work on the remote is not named: %s", w.Body)
	}
	if !replaced {
		return
	}
	rec := res.Checkpoint.Repos[1]
	lead := fmt.Sprintf("move commit failed; verify the recovery SHA at %s or %s: ", rec.CheckpointRef, rec.AlternateCheckpointRef)
	if rec.RepoPath != "other" || rec.AlternateCheckpointRef == "" || !strings.HasPrefix(res.Error, lead) || !strings.Contains(res.Error, `repository "other" was replaced`) {
		t.Errorf("the text does not begin with the replaced repository %+v: %s", rec, res.Error)
	}
}

// An open editor runs git status, which writes the index through a lock file in
// the Git directory. The capture is repeated for that.
func TestMoveFolderEditorStatus(t *testing.T) {
	fx := newFolderSwapFixture(t)
	d, _ := startFolderSession(t, fx, `echo late > "$4/late"`)
	var once sync.Once
	attempts := onFinalCapture(d, func(string) {
		once.Do(func() { folderShell(t, `touch "$1/.gitignore"; git -C "$1" status >/dev/null`, fx.repoDir) })
	})
	requireFolderMoved(t, fx, postMove(d, folderSwapBody))
	if attempts.Load() != 2 {
		t.Errorf("%d captures: git status did not touch the Git directory, the test proves nothing", attempts.Load())
	}
}

// pausedLog holds the runner back at one of its log lines until a context ends.
type pausedLog struct {
	slog.Handler
	line  string
	until context.Context
}

func (l pausedLog) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == l.line {
		<-l.until.Done()
	}
	return l.Handler.Handle(ctx, r)
}

// The real runner makes the work folder after the session began, and runs a real
// terminal session behind a shim. Once the program has ended, it removes its
// commit credit from the Git directory. If the program ended with an error, it
// also runs git status for a checkpoint of its own. Here each of these steps
// falls into another final capture, as with a slow platform or a large folder.
func TestMoveFolderRealRunner(t *testing.T) {
	t.Run("exit 0", func(t *testing.T) { moveRealRunner(t, 0) })
	t.Run("exit 1", func(t *testing.T) { moveRealRunner(t, 1) })
}

func moveRealRunner(t *testing.T, exit int) {
	fx := setupMoveWorkareaFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	mayRun, hasRun := filepath.Join(bin, "may-run"), filepath.Join(bin, "has-run")
	wrapper := fmt.Sprintf(`#!/bin/sh
case "$*" in *"status --porcelain=v1 -z --untracked-files=all"*)
  n=0; while ! test -e %[1]s && test $n -lt 600; do sleep 0.1; n=$((n+1)); done
  %[3]s "$@"; code=$?; touch %[2]s; exit $code ;;
esac
exec %[3]s "$@"
`, folderSwapQuote(mayRun), folderSwapQuote(hasRun), folderSwapQuote(git))
	if err := testexec.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"refreshed":true,"committed":true}`))
	}))
	t.Cleanup(platform.Close)
	launch := sessionshim.Launch{Identity: sessionshim.Identity{OrgID: "org", SessionID: "live"}, RegistryDir: shortShimTestDir(t), Orphan: sessionshim.DefaultOrphanPolicy(), ProcessEpoch: 1}
	for key, value := range launch.Env() {
		t.Setenv(key, value)
	}
	parent := t.TempDir()
	manager, err := worktree.NewManager(worktree.Options{ParentDir: parent})
	if err != nil {
		t.Fatal(err)
	}
	poster, err := result.NewPoster(result.Options{PlatformURL: platform.URL, WorkerID: "worker", AuthToken: "token", HTTPClient: platform.Client(), BaseDelay: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	provider, err := providerstub.New(providerstub.WithStubAgentCommand("/bin/sh", "-c", fmt.Sprintf(`trap 'echo late > late; exit %d' INT; echo work > new_feature.go; while IFS= read -r line; do echo ready > ready.log; done`, exit)))
	if err != nil {
		t.Fatal(err)
	}
	registry := runner.NewRegistry()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	capturing, captures := context.WithCancel(t.Context())
	defer captures()
	logger := slog.New(pausedLog{slog.Default().Handler(), "[interactive] session end", capturing})
	run, err := runner.New(runner.Options{Logger: logger, Registry: registry, WorktreeManager: manager, Poster: poster, HTTPClient: platform.Client(), SkipBackstop: true, SkipSteering: true, SkipPostSession: true, PreserveWorktreeAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "live")
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("the work folder exists before the run: %v", err)
	}
	var work runner.QueuedWork
	raw, err := json.Marshal(map[string]any{
		"sessionId": "live", "repository": fx.bareRemote, "ref": fx.branch, "branch": "agent/live", "workType": "development", "mode": prompt.InteractiveRunMode,
		"title": "move", "body": "move",
		"coAuthorName": "Owner", "coAuthorEmail": "owner" + "@" + "example.test", "resolvedProfile": map[string]string{"provider": string(provider.Name())},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &work); err != nil {
		t.Fatal(err)
	}
	work.PlatformURL, work.WorkerID, work.AuthToken = platform.URL, "worker", "token"
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		res, err := run.Run(ctx, work)
		t.Logf("run: %+v %v", res, err)
	}()
	t.Cleanup(func() { cancel(); <-ended })
	var repo string
	for deadline := time.Now().Add(testlimit.Hang); repo == ""; time.Sleep(10 * time.Millisecond) {
		for _, pattern := range []string{"ready.log", "*/ready.log"} {
			if found, _ := filepath.Glob(filepath.Join(root, pattern)); len(found) == 1 {
				repo = filepath.Dir(found[0])
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the session did not start")
		}
	}
	credit := filepath.Join(repo, ".git", "commit-coauthor")
	if _, err := os.Stat(credit); err != nil {
		t.Fatalf("nothing for the runner to remove: %v", err)
	}
	shims, err := sessionshim.NewRegistry(launch.RegistryDir)
	if err != nil {
		t.Fatal(err)
	}
	adopted, err := sessionshim.Adopt(t.Context(), sessionshim.AdoptOptions{Registry: shims, ControllerID: "daemon", DialTimeout: testlimit.Hang})
	if err != nil || len(adopted.Adopted) != 1 {
		t.Fatalf("adopt: %+v %v", adopted, err)
	}
	t.Cleanup(adopted.Close)
	d := &Daemon{shims: &sessionShimState{adopted: map[sessionshim.Identity]adoptedShim{launch.Identity: {controller: adopted.Adopted[0], handle: SessionHandle{SessionID: "live", WorkareaRoot: root, WorktreePath: repo}}}}}
	// Each step begins once a capture has read the change times, and the capture
	// goes on when the step is done.
	steps := []func(){func() {
		if _, err := os.Stat(credit); err != nil {
			t.Errorf("the runner did not wait, the test proves nothing: %v", err)
		}
		captures()
		waitMoveCondition(t, func() bool { _, err := os.Stat(credit); return os.IsNotExist(err) })
	}}
	if exit != 0 {
		steps = append(steps, func() {
			if err := os.WriteFile(mayRun, nil, 0o600); err != nil {
				t.Error(err)
			}
			waitMoveCondition(t, func() bool { _, err := os.Stat(hasRun); return err == nil })
		})
	}
	done := 0
	var attempts *atomic.Int32
	attempts = onFinalCapture(d, func(string) {
		if done < len(steps) && int(attempts.Load()) > done {
			done++
			steps[done-1]()
		}
	})
	w := postMove(d, folderSwapBody)
	requireFolderMoved(t, folderSwapFixture{moveWorkareaFixture: fx}, w)
	if int(attempts.Load()) <= len(steps) {
		t.Errorf("%d captures: a step of the runner did not touch the Git directory, the test proves nothing", attempts.Load())
	}
}

// A report of dead sessions replaces the identity of the daemon and needs
// nobody to use it. A move does not use it, so neither waits for the other.
func TestMoveAndIdentityReport(t *testing.T) {
	fx := newFolderSwapFixture(t)
	d, _ := startFolderSession(t, fx, `echo late > "$4/late"`)
	free := 0
	onFinalCapture(d, func(string) {
		if d.identityUse.TryLock() {
			free++
			d.identityUse.Unlock()
		}
	})
	requireFolderMoved(t, fx, postMove(d, folderSwapBody))
	if free == 0 {
		t.Error("the move holds the identity while it captures")
	}

	fx = newFolderSwapFixture(t)
	d, _ = startFolderSession(t, fx, `echo late > "$4/late"`)
	d.identityUse.Lock()
	defer d.identityUse.Unlock()
	w := make(chan *httptest.ResponseRecorder, 1)
	go func() { w <- postMove(d, folderSwapBody) }()
	select {
	case reply := <-w:
		requireFolderMoved(t, fx, reply)
	case <-time.After(testlimit.Hang):
		t.Fatal("the move waits for the report")
	}
}
