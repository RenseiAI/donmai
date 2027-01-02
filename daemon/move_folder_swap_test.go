//go:build darwin || linux

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/sessionshim"
)

// Everything goes through the move-stop HTTP handler, Daemon.StopForMove and a
// real shim. Only the two wording lists below may need an adjustment.

// folderSwapClaims are sentences that are false once another folder is at the
// path.
var folderSwapClaims = []string{
	"folder kept",
	"only in the work folder",
	"are in the work folder",
}

// folderSwapReason must match the error of a replaced or missing folder.
var folderSwapReason = regexp.MustCompile(`(?i)replaced|swapped|different|not the same|no longer|\bchanged\b|unavailable|moved away|renamed`)

type folderSwapFixture struct {
	moveWorkareaFixture
	spare string // another work folder with a clean clone of the same branch
	away  string // where the original folder goes
	link  string // symlink name, not created here
	done  string // written when the exit script has run to its end
}

func newFolderSwapFixture(t *testing.T) folderSwapFixture {
	t.Helper()
	fx := folderSwapFixture{moveWorkareaFixture: setupMoveWorkareaFixture(t)}
	// Siblings of a t.TempDir folder are removed with it.
	fx.spare = fx.workareaRoot + ".spare"
	fx.away = fx.workareaRoot + ".away"
	fx.link = fx.workareaRoot + ".link"
	fx.done = fx.workareaRoot + ".done"
	if err := os.Mkdir(fx.spare, 0o700); err != nil {
		t.Fatal(err)
	}
	runMoveTestGit(t, "", "clone", "-q", "-b", fx.branch, fx.bareRemote, filepath.Join(fx.spare, "app"))
	return fx
}

// swap does in Go what the clean clone script does in the shell.
func (fx folderSwapFixture) swap() error {
	if err := os.Rename(fx.workareaRoot, fx.away); err != nil {
		return err
	}
	return os.Rename(fx.spare, fx.workareaRoot)
}

// swapShell is the same swap, once, for hooks and wrappers.
func (fx folderSwapFixture) swapShell() string {
	root, spare, away := folderSwapQuote(fx.workareaRoot), folderSwapQuote(fx.spare), folderSwapQuote(fx.away)
	return fmt.Sprintf("if test -d %s; then mv %s %s && mv %s %s; fi", spare, root, away, spare, root)
}

func folderSwapQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func (fx folderSwapFixture) git(t *testing.T, args ...string) string {
	t.Helper()
	return strings.TrimSpace(runMoveTestGit(t, fx.bareRemote, args...))
}

type folderSwapReply struct {
	Error string `json:"error"`
	StopForMoveResult
}

func decodeFolderSwap(t *testing.T, w *httptest.ResponseRecorder) folderSwapReply {
	t.Helper()
	var res folderSwapReply
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode move reply %d: %v", w.Code, err)
	}
	return res
}

const folderSwapBody = `{"moveId":"swap","ptyQuietIntervalMs":20,"timeoutMs":60000}`

// watchFolderHandles fails if this process still holds one of the folders
// after the move. Call it before the move, and the result after it.
func watchFolderHandles(t *testing.T, dirs ...string) func() {
	t.Helper()
	want := make([]syscall.Stat_t, len(dirs))
	for i, dir := range dirs {
		if err := syscall.Stat(dir, &want[i]); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		t.Helper()
		for fd := range 4096 {
			var st syscall.Stat_t
			if syscall.Fstat(fd, &st) != nil {
				continue
			}
			for i := range want {
				if st.Dev == want[i].Dev && st.Ino == want[i].Ino {
					t.Errorf("descriptor %d still holds %s after the move", fd, dirs[i])
				}
			}
		}
	}
}

// requireFolderMoved checks success with the change made by the exit script.
func requireFolderMoved(t *testing.T, fx folderSwapFixture, w *httptest.ResponseRecorder) {
	t.Helper()
	res := decodeFolderSwap(t, w)
	if w.Code != 200 || res.TerminalStatus != "moved" || len(res.Checkpoint.Repos) != 1 {
		t.Fatalf("expected moved, got %d %s", w.Code, w.Body)
	}
	rec := res.Checkpoint.Repos[0]
	if got := fx.git(t, "rev-parse", rec.CheckpointRef); got != rec.CheckpointSHA {
		t.Fatalf("checkpoint ref is %s, reported %s", got, rec.CheckpointSHA)
	}
	for _, name := range []string{"late", "new_feature.go"} {
		if fx.git(t, "ls-tree", rec.CheckpointSHA, name) == "" {
			t.Errorf("SILENT LOSS: moved without %s", name)
		}
	}
}

// requireFolderIncomplete checks a loud result after Commit: recovery refs
// with the original work, and no false statement about the folder at the path.
// wordingRequired false only logs a wrong sentence; the rest is always checked.
func requireFolderIncomplete(t *testing.T, fx folderSwapFixture, w *httptest.ResponseRecorder, wordingRequired bool) {
	t.Helper()
	wording := t.Logf
	if wordingRequired {
		wording = t.Errorf
	}
	res := decodeFolderSwap(t, w)
	if w.Code == 200 || res.TerminalStatus == "moved" {
		t.Fatalf("SILENT LOSS: replaced folder reported as moved: %d %s", w.Code, w.Body)
	}
	if w.Code != 500 || !strings.Contains(res.Error, "incomplete") || len(res.Checkpoint.Repos) != 1 {
		t.Fatalf("expected an incomplete move with its recovery checkpoint, got %d %s", w.Code, w.Body)
	}
	rec := res.Checkpoint.Repos[0]
	kept := ""
	for _, ref := range []string{rec.CheckpointRef, rec.AlternateCheckpointRef} {
		if ref != "" && fx.git(t, "for-each-ref", "--format=%(objectname)", ref) == rec.CheckpointSHA {
			kept = ref
		}
	}
	if kept == "" {
		t.Fatalf("recovery ref is gone: %+v", rec)
	}
	if !slices.ContainsFunc(res.KeptCheckpoints, func(k worktree.KeptMoveCheckpoint) bool { return k.Ref == kept && k.SHA == rec.CheckpointSHA }) {
		t.Errorf("keptCheckpoints does not name %s: %+v", kept, res.KeptCheckpoints)
	}
	// The clean clone has neither of these changes.
	if fx.git(t, "ls-tree", rec.CheckpointSHA, "new_feature.go") == "" || !strings.Contains(fx.git(t, "show", rec.CheckpointSHA+":tracked.go"), "Version = 2") {
		t.Errorf("recovery ref %s does not hold the original work", kept)
	}
	if !strings.Contains(res.Error, rec.CheckpointRef) {
		t.Errorf("error does not name the recovery ref: %s", res.Error)
	}
	for _, claim := range folderSwapClaims {
		if strings.Contains(res.Error, claim) {
			wording("WORDING ONLY, the result is loud: error claims %q for a replaced folder: %s", claim, res.Error)
		}
	}
	if !folderSwapReason.MatchString(res.Error) {
		wording("WORDING ONLY, the result is loud: error does not say that the folder was replaced: %s", res.Error)
	}
}

// requireFolderRefused checks a refusal before Commit: session usable, no refs.
func requireFolderRefused(t *testing.T, fx folderSwapFixture, shim *sessionshim.Shim, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != 409 {
		t.Fatalf("expected a refusal before commit, got %d %s", w.Code, w.Body)
	}
	if refs := fx.git(t, "for-each-ref", worktree.MoveCheckpointRefPrefix); refs != "" {
		t.Errorf("refusal left refs: %s", refs)
	}
	if _, err := shim.Session().WriteInput([]byte("alive\n")); err != nil || shim.Session().InputFrozen() {
		t.Errorf("session not usable after the refusal: %v", err)
	}
}

func TestMoveFolderSwappedByExitScript(t *testing.T) {
	const (
		moved      = "moved"
		incomplete = "incomplete"
		either     = "either" // moved with every change, or a loud result
	)
	// $1 work folder, $2 other folder, $3 away, $4 symlink, $5 original
	// repository. "late" is written to the original repository first.
	for _, tc := range []struct {
		name, script, want string
		viaLink            bool // the session's path is a symlink from the start
		repoRoot           bool // the work folder is the repository itself
		headless           bool
		looseWording       bool // the result is loud, only the wording is logged
	}{
		{name: "clean clone", script: `mv "$1" "$3"; mv "$2" "$1"`, want: incomplete},
		{name: "clean clone headless", script: `mv "$1" "$3"; mv "$2" "$1"`, want: incomplete, headless: true},
		{name: "clean clone as repository root", script: `mv "$1" "$3"; mv "$2" "$1"`, want: incomplete, repoRoot: true},
		// Nothing holds the old inode but the daemon. Linux can reuse it.
		{name: "deleted and recreated", script: `rm -rf "$1"; cp -R "$2" "$1"`, want: incomplete},
		{name: "symlink to another folder", script: `mv "$1" "$3"; ln -s "$2" "$1"`, want: incomplete},
		{name: "symlink to the original", script: `mv "$1" "$3"; ln -s "$3" "$1"`, want: either},
		{name: "renamed away", script: `mv "$1" "$3"`, want: incomplete},
		{name: "renamed away and back", script: `mv "$1" "$3"; mv "$3" "$1"`, want: moved},
		{name: "normal changes", script: `mkdir "$5/more"; echo x > "$5/more/file"; echo x > "$1/note"`, want: moved},
		{name: "nested repository replaced", script: `mv "$5" "$3"; mv "$2/app" "$5"`, want: incomplete},
		{name: "nested repository away and back", script: `mv "$5" "$3"; mv "$3" "$5"`, want: moved},
		// Both checkpoints would lack the late file, so this is never "moved".
		{name: "nested repository removed", script: `rm -rf "$5"`, want: incomplete},
		{name: "nested repository moved away", script: `mv "$5" "$3"`, want: incomplete},
		{name: "nested repository becomes symlink", script: `mv "$5" "$3"; ln -s "$2/app" "$5"`, want: incomplete, looseWording: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFolderSwapFixture(t)
			root, spare, away := fx.workareaRoot, fx.spare, fx.away
			if tc.repoRoot {
				root, spare, away = fx.repoDir, filepath.Join(fx.spare, "app"), fx.repoDir+".away"
			}
			sessionRoot, sessionRepo := root, fx.repoDir
			if tc.viaLink {
				if err := os.Symlink(root, fx.link); err != nil {
					t.Fatal(err)
				}
				sessionRoot, sessionRepo = fx.link, filepath.Join(fx.link, "app")
			}
			script := `set -e; echo late > "$5/late"; ` + tc.script + `; : > "$6"`
			args := []string{"sh", root, spare, away, fx.link, fx.repoDir, fx.done}

			var d *Daemon
			if tc.headless {
				h := &daemonMoveHeadlessHandle{}
				ctrl := runner.NewHeadlessMoveController(waitingMoveHeadless{h, func(ctx context.Context) error {
					h.stopped.Store(true)
					return exec.CommandContext(ctx, "sh", append([]string{"-c", script}, args...)...).Run() //nolint:gosec // fixed test script
				}}, agent.Capabilities{})
				d = adoptWaitingHeadless(t, moveWorkareaFixture{workareaRoot: sessionRoot, repoDir: sessionRepo}, ctrl)
			} else {
				host, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", sessionRoot, sessionRepo, append([]string{"sh", "-c", "cat; " + script}, args...))
				shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
				d = host
			}
			checkHandles := watchFolderHandles(t, root, fx.repoDir)
			w := postMove(d, folderSwapBody)
			checkHandles()
			if _, err := os.Stat(fx.done); err != nil {
				t.Fatalf("exit script did not finish, the case proves nothing: %v (%d %s)", err, w.Code, w.Body)
			}
			switch {
			case tc.want == moved, tc.want == either && w.Code == 200:
				requireFolderMoved(t, fx, w)
			default:
				requireFolderIncomplete(t, fx, w, !tc.looseWording)
			}
		})
	}
}

// The folder is replaced after the move began, but before the first capture.
// The session is still alive, so the only correct result is a refusal.
func TestMoveFolderSwappedDuringPrepare(t *testing.T) {
	fx := newFolderSwapFixture(t)
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, []string{"cat"})
	var once sync.Once
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}, TurnCompleted: func() (bool, <-chan struct{}) {
		once.Do(func() {
			if err := fx.swap(); err != nil {
				t.Error(err)
			}
		})
		return true, nil
	}})
	checkHandles := watchFolderHandles(t, fx.workareaRoot, fx.repoDir)
	w := postMove(d, folderSwapBody)
	checkHandles()
	requireFolderRefused(t, fx, shim, w)
}

// The folder is replaced after the first push and before Commit. The refusal
// must not delete the checkpoint: it is the only copy left at a known place.
// The next move takes what stands there now, and its reply names that copy.
func TestMoveFolderSwappedBetweenCaptures(t *testing.T) {
	t.Run("work folder", func(t *testing.T) { swapBetweenCaptures(t, false) })
	t.Run("repository", func(t *testing.T) { swapBetweenCaptures(t, true) })
}

func swapBetweenCaptures(t *testing.T, repository bool) {
	t.Helper()
	fx := newFolderSwapFixture(t)
	swap := fx
	if repository {
		swap.workareaRoot, swap.spare = fx.repoDir, filepath.Join(fx.spare, "app")
	}
	hook := "#!/bin/sh\n" + swap.swapShell() + "\n"
	if err := testexec.WriteFile(filepath.Join(fx.bareRemote, "hooks", "post-receive"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, []string{"cat"})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	checkHandles := watchFolderHandles(t, fx.workareaRoot, fx.repoDir)
	w := postMove(d, folderSwapBody)
	checkHandles()
	if _, err := os.Stat(fx.away); err != nil {
		t.Fatalf("hook did not replace the folder: %v", err)
	}
	if w.Code != 409 || !folderSwapReason.MatchString(w.Body.String()) {
		t.Fatalf("expected a refusal that says why, got %d %s", w.Code, w.Body)
	}
	if _, err := shim.Session().WriteInput([]byte("alive\n")); err != nil || shim.Session().InputFrozen() {
		t.Errorf("session not usable after the refusal: %v", err)
	}
	kept := requireKeptWork(t, fx, w, 1)
	if kept[0].Ref != worktree.MoveCheckpointRefPrefix+"swap" {
		t.Errorf("kept %s", kept[0].Ref)
	}
	// The same move id cannot overwrite or delete it.
	if w = postMove(d, folderSwapBody); w.Code != 409 {
		t.Fatalf("second move with the same id: %d %s", w.Code, w.Body)
	}
	requireKeptWork(t, fx, w, 1)
	w = postMove(d, strings.Replace(folderSwapBody, `"swap"`, `"again"`, 1))
	if w.Code != 200 {
		t.Fatalf("move with a new id: %d %s", w.Code, w.Body)
	}
	if again := requireKeptWork(t, fx, w, 1); again[0] != kept[0] {
		t.Errorf("the later reply names %+v, want %+v", again[0], kept[0])
	}
}

// requireKeptWork checks that the reply names every kept checkpoint, in its
// field and in words, and that each holds the original work.
func requireKeptWork(t *testing.T, fx folderSwapFixture, w *httptest.ResponseRecorder, count int) []worktree.KeptMoveCheckpoint {
	t.Helper()
	res := decodeFolderSwap(t, w)
	if len(res.KeptCheckpoints) != count {
		t.Fatalf("SILENT LOSS: want %d kept checkpoints, got %d %s", count, w.Code, w.Body)
	}
	text := res.Error + res.Warning
	for _, k := range res.KeptCheckpoints {
		if got := fx.git(t, "for-each-ref", "--format=%(objectname)", k.Ref); got != k.SHA {
			t.Errorf("SILENT LOSS: %s is %q, the reply says %s", k.Ref, got, k.SHA)
			continue
		}
		if fx.git(t, "ls-tree", k.SHA, "new_feature.go") == "" {
			t.Errorf("SILENT LOSS: %s does not hold the original work", k.Ref)
		}
		if !strings.Contains(text, k.SHA) || !strings.Contains(text, "git push --force-with-lease="+k.Ref+":"+k.SHA+" '"+fx.bareRemote+"' --delete "+k.Ref) {
			t.Errorf("the text does not say where the work is and how to remove it: %s", text)
		}
	}
	return res.KeptCheckpoints
}

// A process outside the session's group replaces the folder while the final
// capture runs, after any comparison made only at its start. The wrapper swaps
// before the first "symbolic-ref" that follows the session's exit.
func TestMoveFolderSwappedDuringFinalCapture(t *testing.T) {
	fx := newFolderSwapFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := "#!/bin/sh\ncase \" $* \" in *\" symbolic-ref \"*) if test -e " + folderSwapQuote(fx.done) + "; then " + fx.swapShell() + "; fi ;; esac\nexec " + folderSwapQuote(git) + " \"$@\"\n"
	if err := testexec.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, []string{"sh", "-c", `cat; echo late > "$1/late"; : > "$2"`, "sh", fx.repoDir, fx.done})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	checkHandles := watchFolderHandles(t, fx.workareaRoot, fx.repoDir)
	w := postMove(d, folderSwapBody)
	checkHandles()
	if _, err := os.Stat(fx.away); err != nil {
		t.Fatalf("folder was not replaced during the capture: %v (%d %s)", err, w.Code, w.Body)
	}
	if w.Code == 200 {
		// Only correct if the capture read the original folder throughout.
		requireFolderMoved(t, fx, w)
		return
	}
	requireFolderIncomplete(t, fx, w, true)
}

// A failed Commit skips the final capture, and with it any comparison made
// there. The first checkpoint must survive; the wording is logged by default.
func TestMoveFolderSwappedAndCommitFailed(t *testing.T) {
	fx := newFolderSwapFixture(t)
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, []string{"cat"})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExit: func(context.Context) error {
		if err := fx.swap(); err != nil {
			t.Error(err)
		}
		// A closed terminal is not reversible, so the shim answers "failed".
		return os.ErrClosed
	}})
	checkHandles := watchFolderHandles(t, fx.workareaRoot, fx.repoDir)
	w := postMove(d, folderSwapBody)
	checkHandles()
	requireFolderIncomplete(t, fx, w, false)
}

// What the session did before the move is its own state, a new folder as well.
func TestMoveFolderSwappedBeforeMove(t *testing.T) {
	fx := newFolderSwapFixture(t)
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, []string{"cat"})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	if err := fx.swap(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.repoDir, "new_feature.go"), []byte("again"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.repoDir, "late"), []byte("late"), 0o600); err != nil {
		t.Fatal(err)
	}
	requireFolderMoved(t, fx, postMove(d, folderSwapBody))
}
