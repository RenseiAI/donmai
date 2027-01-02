package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

func TestMoveFinalCheckpoint(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"pty", "headless"} {
		for _, scenario := range []string{"unknown", "empty", "unchanged", "writes", "rejected", "timeout", "branch", "index", "mode", "excluded", "invalid"} {
			t.Run(kind+"/"+scenario, func(t *testing.T) {
				t.Parallel() // the timeout cases wait for a minute
				checkMoveFinalCheckpoint(t, kind, scenario)
			})
		}
	}
}

func TestMoveFinalCheckpointAfterGroupExit(t *testing.T) {
	fx := setupMoveWorkareaFixture(t)
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, []string{"sh", "-c", `cd "$1" && cat; trap '' HUP TERM; (sleep 0.5; echo late > descendant) </dev/null >/dev/null 2>&1 &`, "sh", fx.repoDir})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	w := postMove(d, `{"moveId":"group","ptyQuietIntervalMs":20}`)
	if w.Code != 200 {
		t.Fatalf("move: %d %s", w.Code, w.Body)
	}
	if got := runMoveTestGit(t, fx.bareRemote, "ls-tree", worktree.MoveCheckpointRefPrefix+"group", "descendant"); got == "" {
		t.Fatal("checkpoint before descendant exit")
	}
}

func checkMoveFinalCheckpoint(t *testing.T, kind, scenario string) {
	fx := setupMoveWorkareaFixture(t)
	root, repo := fx.workareaRoot, fx.repoDir
	exit := ":"
	reason := ""
	switch scenario {
	case "unknown":
		root, repo, reason = "", "", "work folder"
	case "empty":
		exit = "echo exit > during-exit"
		root = t.TempDir()
		repo = root
		if err := os.WriteFile(filepath.Join(root, "notes"), []byte("local"), 0o600); err != nil {
			t.Fatal(err)
		}
	case "writes", "rejected", "timeout":
		exit = "echo exit > during-exit"
	case "branch":
		exit = "git branch -m renamed"
	case "index":
		exit = "git add tracked.go"
	case "mode":
		exit = "chmod +x tracked.go"
	case "excluded":
		exit = "touch late.log ../outside-late"
	case "invalid":
		exit = "touch .git/index.lock"
	}
	// A remote receive hook runs after the snapshot. Wait for the writer
	// before accepting the first push, so its edits cannot race the test.
	if err := os.Symlink(fx.repoDir, filepath.Join(fx.bareRemote, "source")); err != nil {
		t.Fatal(err)
	}
	hook := `#!/bin/sh
set -e
read old new ref
echo "$new" >> pushes
if test -f first; then
 case ` + scenario + ` in
 rejected) exit 1 ;;
 timeout) sleep 180 ;;
 esac
 exit 0
fi
echo "$new" > first
case ` + scenario + ` in
writes|rejected|timeout)
 (
 cd source
 # The writer belongs to the source checkout, outside receive-pack.
 env -i PATH="$PATH" git -c user.name=Test -c user.email=test@example.com commit --allow-empty -m late
 echo staged > tracked.go
 env -i PATH="$PATH" git add tracked.go
 echo unstaged > tracked.go
 rm new_feature.go
 echo push > during-push
 ) &
 wait $!
 ;;
esac
`
	if err := testexec.WriteFile(filepath.Join(fx.bareRemote, "hooks", "pre-receive"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	var d *Daemon
	var usable func() bool
	if kind == "pty" {
		host, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", root, repo, []string{"sh", "-c", `cd "$1" && cat; ` + exit, "sh", repo})
		shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
		d = host
		usable = func() bool {
			_, err := shim.Session().WriteInput([]byte("alive\n"))
			return err == nil && !shim.Session().InputFrozen()
		}
	} else {
		h := &daemonMoveHeadlessHandle{}
		ctrl := runner.NewHeadlessMoveController(waitingMoveHeadless{h, func(ctx context.Context) error {
			h.stopped.Store(true)
			cmd := exec.CommandContext(ctx, "sh", "-ec", exit)
			cmd.Dir = repo
			return cmd.Run()
		}}, agent.Capabilities{})
		d = adoptWaitingHeadless(t, moveWorkareaFixture{workareaRoot: root, repoDir: repo}, ctrl)
		usable = func() bool { return ctrl.CanStartNewTurn() && !h.stopped.Load() }
	}
	limit := 120000
	if scenario == "timeout" {
		limit = 75000 // two publications on a busy machine
	}
	start := time.Now()
	w := postMove(d, fmt.Sprintf(`{"moveId":"last","ptyQuietIntervalMs":20,"timeoutMs":%d}`, limit))
	git := func(args ...string) string { return strings.TrimSpace(runMoveTestGit(t, fx.bareRemote, args...)) }
	ref := worktree.MoveCheckpointRefPrefix + "last"
	if scenario == "empty" {
		var res StopForMoveResult
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.TerminalStatus != "moved" || !slices.Equal(res.NotCrossed, []string{"during-exit", "notes"}) || len(res.Checkpoint.Repos) != 0 || usable() {
			t.Fatalf("expected move listing local files, got %d", w.Code)
		}
		return
	}
	if reason != "" {
		if w.Code != 409 || !strings.Contains(w.Body.String(), reason) || !usable() || git("for-each-ref", worktree.MoveCheckpointRefPrefix) != "" {
			t.Fatalf("expected live refusal for %s, got %d", scenario, w.Code)
		}
		return
	}
	read := func(dir, path string) string {
		b, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	first := read(fx.bareRemote, "first")
	var res StopForMoveResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if scenario == "rejected" || scenario == "timeout" || scenario == "invalid" {
		if w.Code != 500 || res.TerminalStatus == "moved" || !strings.Contains(w.Body.String(), "incomplete") || !strings.Contains(w.Body.String(), "only in the work folder on this host") || len(res.Checkpoint.Repos) != 1 || res.Checkpoint.Repos[0].CheckpointSHA != first || git("rev-parse", ref) != first {
			t.Fatalf("expected incomplete move with first checkpoint, got %d", w.Code)
		}
		if scenario != "invalid" && (read(repo, "during-exit") != "exit" || read(repo, "during-push") != "push" || len(strings.Fields(read(fx.bareRemote, "pushes"))) != 2) {
			t.Fatal("missing local work or second attempt")
		}
		if scenario == "timeout" && time.Since(start) > time.Duration(limit)*time.Millisecond {
			t.Fatal("exceeded move budget")
		}
		return
	}
	if w.Code != 200 || res.TerminalStatus != "moved" || res.Checkpoint.MoveID != "last" || len(res.Checkpoint.Repos) != 1 {
		t.Fatalf("move failed: %d %s", w.Code, w.Body)
	}
	rec := res.Checkpoint.Repos[0]
	if rec.CheckpointRef != ref || git("rev-parse", ref) != rec.CheckpointSHA {
		t.Fatal("wrong remote checkpoint")
	}
	if scenario == "unchanged" {
		if read(fx.bareRemote, "pushes") != first {
			t.Fatal("republished unchanged work")
		}
		return
	}
	// Only a changed branch name or list of excluded files leaves the content
	// alone. Everything else keeps the first checkpoint, and the reply names it.
	want := []string{ref}
	if scenario != "branch" && scenario != "excluded" {
		if len(res.KeptCheckpoints) != 1 || res.KeptCheckpoints[0].SHA != first || git("rev-parse", res.KeptCheckpoints[0].Ref) != first {
			t.Fatalf("first checkpoint is not named: %+v", res.KeptCheckpoints)
		}
		want = append(want, res.KeptCheckpoints[0].Ref)
	} else if len(res.KeptCheckpoints) != 0 {
		t.Fatalf("kept the same content twice: %+v", res.KeptCheckpoints)
	}
	if refs := strings.Fields(git("for-each-ref", "--format=%(refname)", worktree.MoveCheckpointRefPrefix)); !slices.Equal(refs, want) {
		t.Fatalf("refs %v, want %v", refs, want)
	}
	if rec.CheckpointSHA == first {
		t.Fatal("returned stale checkpoint")
	}
	switch scenario {
	case "writes":
		if git("show", ref+":during-push") != "push" || git("show", ref+":during-exit") != "exit" || git("show", ref+"^2:tracked.go") != "staged" || git("show", ref+":tracked.go") != "unstaged" || git("ls-tree", ref, "new_feature.go") != "" || git("log", "-1", "--format=%s", ref+"^1") != "late" {
			t.Fatal("late changes missing")
		}
	case "index":
		if git("show", ref+"^2:tracked.go") != read(repo, "tracked.go") {
			t.Fatal("missing staged change")
		}
	case "branch":
		if rec.Branch != "renamed" {
			t.Fatal("wrong branch")
		}
	case "mode":
		if !strings.HasPrefix(git("ls-tree", ref, "tracked.go"), "100755") {
			t.Fatal("lost executable bit")
		}
	case "excluded":
		if !slices.Contains(res.NotCrossed, "app/late.log") || !slices.Contains(res.NotCrossed, "outside-late") || !slices.Equal(res.NotCrossed, res.Checkpoint.NotCrossed) {
			t.Fatal("wrong exclusions")
		}
	}
}

func TestMovePartialReplacement(t *testing.T) {
	t.Parallel()
	first, second := setupMoveWorkareaFixture(t), setupMoveWorkareaFixture(t)
	if err := os.Rename(second.repoDir, filepath.Join(first.workareaRoot, "other")); err != nil {
		t.Fatal(err)
	}
	for _, fx := range []moveWorkareaFixture{first, second} {
		hook := `#!/bin/sh
read old new ref
if ! test -f initial; then echo "$new" > initial; exit 0; fi
`
		if fx.bareRemote == second.bareRemote {
			hook += "exit 1\n"
		}
		if err := testexec.WriteFile(filepath.Join(fx.bareRemote, "hooks", "pre-receive"), []byte(hook), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", first.workareaRoot, first.repoDir, []string{"sh", "-c", `cat; echo exit > "$1/late"; echo exit > "$1/../other/late"`, "sh", first.repoDir})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	w := postMove(d, `{"moveId":"partial","ptyQuietIntervalMs":20}`)
	var res StopForMoveResult
	if w.Code != 500 || json.Unmarshal(w.Body.Bytes(), &res) != nil || len(res.Checkpoint.Repos) != 2 {
		t.Fatalf("expected both recovery refs, got %d", w.Code)
	}
	for _, rec := range res.Checkpoint.Repos {
		initial, err := os.ReadFile(filepath.Join(rec.RemoteURL, "initial"))
		if err != nil || strings.TrimSpace(string(initial)) != rec.CheckpointSHA || strings.TrimSpace(runMoveTestGit(t, rec.RemoteURL, "rev-parse", rec.CheckpointRef)) != rec.CheckpointSHA {
			t.Fatalf("lost first checkpoint for %s", rec.RepoPath)
		}
	}
}

func TestMoveExitCleanup(t *testing.T) {
	for _, side := range []string{"daemon", "shim"} {
		t.Run(side, func(t *testing.T) {
			fx := setupMoveWorkareaFixture(t)
			d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, []string{"cat"})
			done := make(chan struct{})
			shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}, SupportsRead: true, ReadTranscript: func(ctx context.Context) (agent.TranscriptReadResult, error) {
				go func() {
					defer close(done)
					if side == "daemon" {
						d.finishAdoptedShim(shim.Identity(), shimwire.ExitMsg{})
					} else {
						_ = shim.Close()
					}
				}()
				select {
				case <-done:
					t.Error("exit cleanup ran before move reply")
				case <-time.After(100 * time.Millisecond):
				case <-ctx.Done():
					return agent.TranscriptReadResult{}, ctx.Err()
				}
				return agent.TranscriptReadResult{}, nil
			}})
			w := postMove(d, `{"moveId":"cleanup","ptyQuietIntervalMs":20}`)
			if w.Code != 200 {
				t.Fatalf("move returned %d", w.Code)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("exit cleanup not released")
			}
		})
	}
}

// The server has updated both refs, but the client never gets confirmation.
// The original SHA in the error must be fetchable by its reported ref.
func TestMoveReplacementLostReply(t *testing.T) {
	fx := setupMoveWorkareaFixture(t)
	const hook = `#!/bin/sh
read old new ref
if test -f initial; then sleep 60; else echo "$new" >initial; fi
`
	if err := testexec.WriteFile(filepath.Join(fx.bareRemote, "hooks", "post-receive"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, []string{"sh", "-c", `cat; echo exit > "$1/late"`, "sh", fx.repoDir})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	w := postMove(d, `{"moveId":"lost","ptyQuietIntervalMs":20,"timeoutMs":30000}`)
	var res StopForMoveResult
	if w.Code != 500 || json.Unmarshal(w.Body.Bytes(), &res) != nil || len(res.Checkpoint.Repos) != 1 {
		t.Fatalf("expected recovery checkpoint, got %d", w.Code)
	}
	kept := res.Checkpoint.Repos[0]
	initial, err := os.ReadFile(filepath.Join(fx.bareRemote, "initial"))
	if err != nil || strings.TrimSpace(string(initial)) != kept.CheckpointSHA || strings.TrimSpace(runMoveTestGit(t, fx.bareRemote, "rev-parse", kept.CheckpointRef)) != kept.CheckpointSHA {
		t.Fatal("lost original checkpoint")
	}
	final := worktree.MoveCheckpointRefPrefix + "lost"
	if got := runMoveTestGit(t, fx.bareRemote, "show", final+":late"); got != "exit\n" {
		t.Fatal("replacement never reached remote")
	}
	// Only the final state holds the late work, so the reply names it as well.
	sha := strings.TrimSpace(runMoveTestGit(t, fx.bareRemote, "rev-parse", final))
	if !slices.ContainsFunc(res.KeptCheckpoints, func(k worktree.KeptMoveCheckpoint) bool { return k.Ref == final && k.SHA == sha }) || !strings.Contains(res.Warning, sha+" at "+final) {
		t.Errorf("final state %s is not named: %+v, %s", sha, res.KeptCheckpoints, res.Warning)
	}
}

func TestMoveStubbornGroup(t *testing.T) {
	root := setupMoveWorkareaFixture(t).workareaRoot
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", root, root, []string{"sh", "-c", `cd "$1" && trap '' HUP
cat
(trap 'echo late > descendant' TERM; touch ready; for n in 1 2 3 4 5 6; do sleep 1; done) </dev/null >/dev/null 2>&1 &
for n in 1 2 3 4 5 6 7 8 9 10; do test -f ready && exit 0; sleep 0.1; done
exit 1`, "sh", root})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	w := postMove(d, `{"moveId":"group","ptyQuietIntervalMs":100,"timeoutMs":60000}`)
	var res StopForMoveResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || !slices.Contains(res.NotCrossed, "descendant") {
		t.Fatalf("expected TERM write before group exit, got %d", w.Code)
	}
}

func TestMoveUnchangedSkipsRehearsal(t *testing.T) {
	fx := setupMoveWorkareaFixture(t)
	opts := worktree.CreateMoveCheckpointOptions{}
	if err := os.Mkdir(filepath.Join(fx.repoDir, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	runMoveTestGit(t, fx.repoDir, "config", "core.fileMode", "false")
	first, err := worktree.PublishMoveCheckpoint(t.Context(), fx.workareaRoot, "same", opts)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(first.NotCrossed, "app/empty") {
		t.Error("empty directory omitted from local paths")
	}
	bin := t.TempDir()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
case "$*" in *"init -- "*/replay) exit 1;; esac
exec "` + git + `" "$@"
`
	if err := testexec.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if _, err := worktree.RefreshMoveCheckpoint(t.Context(), fx.workareaRoot, *first, opts); err != nil {
		t.Errorf("unchanged refresh: %v", err)
	}
	tracked := filepath.Join(fx.repoDir, "tracked.go")
	data, err := os.ReadFile(tracked)
	if err != nil {
		t.Fatal(err)
	}
	if err := testexec.WriteFile(tracked, data, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := worktree.RefreshMoveCheckpoint(t.Context(), fx.workareaRoot, *first, opts); err == nil || !strings.Contains(err.Error(), "rehearse") {
		t.Errorf("unchecked mode change: %v", err)
	}
	if err := os.Chmod(tracked, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.repoDir, "changed"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := worktree.RefreshMoveCheckpoint(t.Context(), fx.workareaRoot, *first, opts); err == nil || !strings.Contains(err.Error(), "rehearse") {
		t.Fatalf("changed refresh: %v", err)
	}
}

func TestMoveMissingFolderAtExit(t *testing.T) {
	root := setupMoveWorkareaFixture(t).workareaRoot
	t.Cleanup(func() { _ = os.Rename(root+".old", root) })
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", root, root, []string{"sh", "-c", `cat; mv "$1" "$1.old"`, "sh", root})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	w := postMove(d, `{"moveId":"missing","ptyQuietIntervalMs":20}`)
	if w.Code != 500 || strings.Contains(w.Body.String(), "folder kept") || !strings.Contains(w.Body.String(), "folder unavailable") {
		t.Fatalf("missing folder reported incorrectly: %d", w.Code)
	}
}

func TestMoveRemoteOfflineAfterReplacement(t *testing.T) {
	fx := setupMoveWorkareaFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	// Let receive-pack commit both refs, lose its reply, then fail the probe.
	script := `#!/bin/sh
case " $* " in
 *" --atomic "*) "` + git + `" "$@" || exit 2; touch "` + bin + `/offline"; exit 1 ;;
 *" ls-remote "*) if test -f "` + bin + `/offline"; then exit 1; fi ;;
esac
exec "` + git + `" "$@"
`
	if err := testexec.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	t.Setenv("PATH", bin+":"+path)
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, []string{"sh", "-c", `cat; echo late > "$1/late"`, "sh", fx.repoDir})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	w := postMove(d, `{"moveId":"offline","ptyQuietIntervalMs":20}`)
	var res StopForMoveResult
	if w.Code != 500 || json.Unmarshal(w.Body.Bytes(), &res) != nil || len(res.Checkpoint.Repos) != 1 {
		t.Fatalf("missing incomplete checkpoint: %d", w.Code)
	}
	kept := res.Checkpoint.Repos[0]
	if kept.AlternateCheckpointRef == "" || kept.CheckpointRef != worktree.MoveCheckpointRefPrefix+"offline" || res.FinalCaptureReserveMs != 20000 {
		t.Fatal("missing recovery candidates or reserve")
	}
	if strings.Contains(w.Body.String(), "checkpoint retained at "+kept.CheckpointRef+":") {
		t.Error("unverified primary reported as confirmed")
	}
	// Nobody knows which of the two holds the first checkpoint. Both are listed.
	for _, ref := range []string{kept.CheckpointRef, kept.AlternateCheckpointRef} {
		if !slices.ContainsFunc(res.KeptCheckpoints, func(k worktree.KeptMoveCheckpoint) bool { return k.Ref == ref && k.SHA == kept.CheckpointSHA }) {
			t.Errorf("%s is not listed: %+v", ref, res.KeptCheckpoints)
		}
	}
	t.Setenv("PATH", path)
	restored, err := worktree.MaterializeWorkareaFromMoveCheckpoint(t.Context(), filepath.Join(t.TempDir(), "restore"), &res.Checkpoint)
	if err != nil || len(restored) != 1 || restored[0].CheckpointRef != kept.AlternateCheckpointRef || restored[0].CheckpointSHA != kept.CheckpointSHA {
		t.Fatalf("restore after reconnect: %v", err)
	}
}

func TestMoveFolderIdentity(t *testing.T) {
	for _, kind := range []string{"pty", "headless"} {
		for _, change := range []string{"missing", "replaced"} {
			t.Run(kind+"/"+change, func(t *testing.T) {
				root := filepath.Join(t.TempDir(), "work")
				if err := os.Mkdir(root, 0o700); err != nil {
					t.Fatal(err)
				}
				const script = `touch "$1/notes"; mv "$1" "$1.old"; if test "$2" = replaced; then mkdir "$1"; fi`
				var d *Daemon
				if kind == "pty" {
					host, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", root, root, []string{"sh", "-ec", "cat; " + script, "sh", root, change})
					shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
					d = host
				} else {
					ctrl := runner.NewHeadlessMoveController(waitingMoveHeadless{&daemonMoveHeadlessHandle{}, func(context.Context) error {
						if err := os.Rename(root, root+".old"); err != nil {
							return err
						}
						if change == "replaced" {
							return os.Mkdir(root, 0o700)
						}
						return nil
					}}, agent.Capabilities{})
					d = adoptWaitingHeadless(t, moveWorkareaFixture{workareaRoot: root, repoDir: root}, ctrl)
				}
				w := postMove(d, `{"moveId":"identity","ptyQuietIntervalMs":10}`)
				if w.Code != 500 || !strings.Contains(w.Body.String(), "folder unavailable") || strings.Contains(w.Body.String(), `"moved"`) {
					t.Fatalf("lost original folder: status %d", w.Code)
				}
			})
		}
	}
}

// A terminal program gets TERM from its session and can exit while its helper
// still saves. Proving the group gone must not send TERM again: that would end
// the child that does the saving.
func TestMoveTerminalHelperSaves(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "partial"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", root, root, []string{"sh", "-c", `cd "$1"; (trap '' HUP; trap 'sleep 2 && mv partial saved; exit 0' TERM; touch ready; while :; do sleep 0.05; done) </dev/null >/dev/null 2>&1 & trap 'exit 0' TERM; while :; do sleep 0.05; done`, "sh", root})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExit: func(context.Context) error { return ptyhost.ErrMoveSignal }})
	waitMoveCondition(t, func() bool { _, err := os.Stat(filepath.Join(root, "ready")); return err == nil })
	w := postMove(d, `{"moveId":"helper","ptyQuietIntervalMs":10,"exitGraceMs":30000}`)
	var res StopForMoveResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || !slices.Contains(res.NotCrossed, "saved") {
		t.Fatalf("status %d, files %v", w.Code, res.NotCrossed)
	}
}

func TestMoveExitGrace(t *testing.T) {
	for _, n := range []string{"-1", "1000", "1001", "null", "1.5", "9223372036854775807"} {
		if w := postMove(&Daemon{}, `{"moveId":"one","timeoutMs":1000,"exitGraceMs":`+n+`}`); w.Code != 400 {
			t.Errorf("accepted grace %s", n)
		}
	}
	for _, kind := range []string{"pty", "headless"} {
		for _, tc := range []struct {
			name, fields string
			kill         bool
			grace        int64
		}{
			{"save", "", false, 5000}, {"kill", `,"exitGraceMs":100`, true, 100}, {"zero", `,"exitGraceMs":0`, true, 0}, {"cap", `,"timeoutMs":15000,"finalCaptureReserveMs":12000`, true, -1},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				root := t.TempDir()
				child := `trap '' TERM HUP; touch ready; sleep 1; mv partial saved`
				if tc.kill {
					child = `trap '' TERM HUP; touch ready; exec sleep 60`
				}
				if err := os.WriteFile(filepath.Join(root, "partial"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				var d *Daemon
				if kind == "pty" {
					host, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", root, root, []string{"sh", "-ec", `cd "$1"; trap '' HUP; (` + child + `) </dev/null >/dev/null 2>&1 & cat`, "sh", root})
					shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
					d = host
				} else {
					cmd := exec.Command("sh", "-ec", child)
					cmd.Dir = root
					cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
					if err := cmd.Start(); err != nil {
						t.Fatal(err)
					}
					done := make(chan struct{})
					go func() { _ = cmd.Wait(); close(done) }()
					t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
					ctrl := runner.NewHeadlessMoveController(waitingMoveHeadless{&daemonMoveHeadlessHandle{}, func(context.Context) error { return nil }}, agent.Capabilities{})
					d = adoptWaitingHeadless(t, moveWorkareaFixture{workareaRoot: root, repoDir: root}, ctrl, cmd.Process.Pid)
				}
				waitMoveCondition(t, func() bool { _, err := os.Stat(filepath.Join(root, "ready")); return err == nil })
				start := time.Now()
				w := postMove(d, `{"moveId":"grace","ptyQuietIntervalMs":10`+tc.fields+`}`)
				var res StopForMoveResult
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.ExitGraceMs == nil || res.EscalatedToSignal != tc.kill || strings.Contains(w.Body.String(), "half written") != tc.kill || slices.Contains(res.NotCrossed, "saved") == tc.kill {
					t.Fatalf("unexpected exit result: status %d, escalated %v, files %v", w.Code, res.EscalatedToSignal, res.NotCrossed)
				}
				elapsed := time.Since(start)
				if tc.grace < 0 {
					// The reserve leaves at most three of the default five seconds.
					if *res.ExitGraceMs > 3000 || elapsed > 12*time.Second {
						t.Fatalf("grace consumed capture reserve: %d after %v", *res.ExitGraceMs, elapsed)
					}
				} else if *res.ExitGraceMs != tc.grace || tc.kill && elapsed < time.Duration(tc.grace)*time.Millisecond {
					t.Fatalf("wrong grace %d after %v", *res.ExitGraceMs, time.Since(start))
				}
			})
		}
	}
}
