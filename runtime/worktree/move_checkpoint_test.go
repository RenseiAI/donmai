package worktree

import (
	"context"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/cgi" //nolint:gosec // G504: test-only smart-HTTP git-http-backend fixture on Go 1.26
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testexec"
)

func TestValidateMoveID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		id      string
		wantErr bool
	}{
		{"move-123", false},
		{"mv_2026.12.20-abc", false},
		{"", true},
		{"-leading-dash", true},
		{".leading-dot", true},
		{"trailing-dot.", true},
		{"has..dots", true},
		{"has/slash", true},
		{"has space", true},
		{"move.lock", true},
		{strings.Repeat("a", 129), true},
	}
	for _, tc := range tests {
		err := ValidateMoveID(tc.id)
		if (err != nil) != tc.wantErr {
			t.Errorf("ValidateMoveID(%q) err=%v, wantErr=%v", tc.id, err, tc.wantErr)
		}
		if err != nil && !errors.Is(err, ErrInvalidMoveID) {
			t.Errorf("ValidateMoveID(%q) err=%v, want ErrInvalidMoveID", tc.id, err)
		}
	}
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...) //nolint:gosec // test helper invokes git with deterministic fixture arguments
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test Author",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test Author",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v (dir=%s): %v\n%s", args, dir, err, string(out))
	}
	return string(out)
}

func TestMoveCheckpoint_CreateMaterializeDeleteAndPushFailure(t *testing.T) {
	t.Parallel()

	bareRemote := filepath.Join(t.TempDir(), "remote.git")
	runTestGit(t, "", "init", "--bare", bareRemote)

	workareaRoot := t.TempDir()
	repoDir := filepath.Join(workareaRoot, "service")
	runTestGit(t, "", "clone", bareRemote, repoDir)
	runTestGit(t, repoDir, "checkout", "-b", "feat/session-move")

	writeFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	writeFile(filepath.Join(repoDir, ".gitignore"), "*.log\n")
	writeFile(filepath.Join(repoDir, "tracked.txt"), "original\n")
	writeFile(filepath.Join(repoDir, "deleted.txt"), "remove me\n")
	runTestGit(t, repoDir, "add", ".gitignore", "tracked.txt", "deleted.txt")
	runTestGit(t, repoDir, "commit", "-m", "initial work commit")
	runTestGit(t, repoDir, "push", "-u", "origin", "feat/session-move")

	baseHeadBefore := strings.TrimSpace(runTestGit(t, repoDir, "rev-parse", "HEAD"))
	remoteTipBefore := strings.TrimSpace(runTestGit(t, "", "ls-remote", "--heads", bareRemote, "refs/heads/feat/session-move"))

	// Create uncommitted state: 1 modified tracked file, 1 deleted tracked file,
	// 1 untracked non-ignored file, 1 ignored file, and 1 outside-repo file.
	writeFile(filepath.Join(repoDir, "tracked.txt"), "modified in session\n")
	if err := os.Remove(filepath.Join(repoDir, "deleted.txt")); err != nil {
		t.Fatalf("remove deleted.txt: %v", err)
	}
	writeFile(filepath.Join(repoDir, "untracked.txt"), "brand new file\n")
	writeFile(filepath.Join(repoDir, "local.log"), "ignored log line\n")
	writeFile(filepath.Join(workareaRoot, "outside-notes.txt"), "outside every repo\n")

	predecessorStatus := runTestGit(t, repoDir, "status", "--porcelain")

	const moveID = "move-001"
	ctx := context.Background()
	chk, err := CreateMoveCheckpoint(ctx, workareaRoot, moveID, CreateMoveCheckpointOptions{ExtraNotCrossed: []string{"notes "}})
	if err != nil {
		t.Fatalf("CreateMoveCheckpoint: %v", err)
	}

	if len(chk.Repos) != 1 {
		t.Fatalf("len(chk.Repos) = %d, want 1", len(chk.Repos))
	}
	repoChk := chk.Repos[0]
	wantRef := MoveCheckpointRefPrefix + moveID
	if repoChk.CheckpointRef != wantRef {
		t.Fatalf("CheckpointRef = %q, want %q", repoChk.CheckpointRef, wantRef)
	}
	if repoChk.Branch != "feat/session-move" {
		t.Fatalf("Branch = %q, want feat/session-move", repoChk.Branch)
	}
	if repoChk.BaseCommitSHA != baseHeadBefore {
		t.Fatalf("BaseCommitSHA = %q, want %q", repoChk.BaseCommitSHA, baseHeadBefore)
	}

	// Verify remote ref exists and work branch HEAD (local + remote) is untouched.
	remoteChk := strings.TrimSpace(runTestGit(t, "", "ls-remote", bareRemote, wantRef))
	if !strings.Contains(remoteChk, wantRef) {
		t.Fatalf("remote missing checkpoint ref %q; ls-remote=%q", wantRef, remoteChk)
	}
	if gotHead := strings.TrimSpace(runTestGit(t, repoDir, "rev-parse", "HEAD")); gotHead != baseHeadBefore {
		t.Fatalf("predecessor HEAD mutated: got %q, want %q", gotHead, baseHeadBefore)
	}
	if gotTip := strings.TrimSpace(runTestGit(t, "", "ls-remote", "--heads", bareRemote, "refs/heads/feat/session-move")); gotTip != remoteTipBefore {
		t.Fatalf("remote work branch mutated: got %q, want %q", gotTip, remoteTipBefore)
	}
	if gotStatus := runTestGit(t, repoDir, "status", "--porcelain"); gotStatus != predecessorStatus {
		t.Fatalf("predecessor git status mutated:\ngot:\n%s\nwant:\n%s", gotStatus, predecessorStatus)
	}

	// Verify ignored + outside-repo files are listed in NotCrossed.
	for _, want := range []string{"outside-notes.txt", "service/local.log", "notes "} {
		if !slices.Contains(chk.NotCrossed, want) {
			t.Errorf("NotCrossed = %v, missing %q", chk.NotCrossed, want)
		}
	}

	// Materialize into a clean temp dir and verify exact branch + uncommitted diff.
	if err := DeleteMoveCheckpoint(ctx, bareRemote+" ", moveID); err == nil {
		t.Fatal("accepted ambiguous delete remote")
	}
	if _, err := MaterializeFromMoveCheckpoint(ctx, MaterializeMoveCheckpointSpec{RemoteURL: bareRemote + " ", MoveID: moveID, TargetDir: filepath.Join(t.TempDir(), "wrong")}); err == nil {
		t.Fatal("accepted ambiguous fetch remote")
	}
	successorDir := filepath.Join(t.TempDir(), "successor ")
	mat, err := MaterializeFromMoveCheckpoint(ctx, MaterializeMoveCheckpointSpec{
		TargetDir:     successorDir,
		RemoteURL:     bareRemote,
		MoveID:        moveID,
		CheckpointRef: wantRef,
	})
	if err != nil {
		t.Fatalf("MaterializeFromMoveCheckpoint: %v", err)
	}
	if mat.Branch != "feat/session-move" {
		t.Fatalf("materialized Branch = %q, want feat/session-move", mat.Branch)
	}
	if mat.BaseCommitSHA != baseHeadBefore {
		t.Fatalf("materialized BaseCommitSHA = %q, want %q", mat.BaseCommitSHA, baseHeadBefore)
	}
	if gotBranch := strings.TrimSpace(runTestGit(t, successorDir, "symbolic-ref", "--short", "HEAD")); gotBranch != "feat/session-move" {
		t.Fatalf("successor HEAD branch = %q, want feat/session-move", gotBranch)
	}
	if gotHead := strings.TrimSpace(runTestGit(t, successorDir, "rev-parse", "HEAD")); gotHead != baseHeadBefore {
		t.Fatalf("successor HEAD commit = %q, want %q", gotHead, baseHeadBefore)
	}
	successorStatus := runTestGit(t, successorDir, "status", "--porcelain")
	if successorStatus != predecessorStatus {
		t.Fatalf("successor git status --porcelain mismatch:\ngot:\n%s\nwant:\n%s", successorStatus, predecessorStatus)
	}
	if got, err := os.ReadFile(filepath.Join(successorDir, "tracked.txt")); err != nil || string(got) != "modified in session\n" {
		t.Fatalf("successor tracked.txt = %q, %v", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(successorDir, "untracked.txt")); err != nil || string(got) != "brand new file\n" {
		t.Fatalf("successor untracked.txt = %q, %v", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(successorDir, "deleted.txt")); !os.IsNotExist(err) {
		t.Fatalf("successor deleted.txt should be deleted; stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(successorDir, "local.log")); !os.IsNotExist(err) {
		t.Fatalf("ignored file local.log must not cross; stat err=%v", err)
	}

	// DeleteMoveCheckpoint removes the ref on chain end and is idempotent.
	if err := DeleteMoveCheckpoint(ctx, bareRemote, moveID); err != nil {
		t.Fatalf("DeleteMoveCheckpoint: %v", err)
	}
	if after := strings.TrimSpace(runTestGit(t, "", "ls-remote", bareRemote, wantRef)); after != "" {
		t.Fatalf("checkpoint ref still exists after DeleteMoveCheckpoint: %q", after)
	}
	if err := DeleteMoveCheckpoint(ctx, bareRemote, moveID); err != nil {
		t.Fatalf("second DeleteMoveCheckpoint (idempotent): %v", err)
	}

	// Inject a failing pre-receive hook and verify ErrMoveCheckpointPushFailed.
	hookPath := filepath.Join(bareRemote, "hooks", "pre-receive")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho 'reject move checkpoint' >&2\nexit 1\n"), 0o600); err != nil {
		t.Fatalf("write pre-receive hook: %v", err)
	}
	if err := os.Chmod(hookPath, 0o700); err != nil { //nolint:gosec // test pre-receive hook in t.TempDir must be executable
		t.Fatalf("chmod pre-receive hook: %v", err)
	}
	_, pushErr := CreateMoveCheckpoint(ctx, workareaRoot, "move-rejected", CreateMoveCheckpointOptions{})
	if !errors.Is(pushErr, ErrMoveCheckpointPushFailed) {
		t.Fatalf("CreateMoveCheckpoint with failing hook = %v, want ErrMoveCheckpointPushFailed", pushErr)
	}
	var chkErr *MoveCheckpointError
	if !errors.As(pushErr, &chkErr) || chkErr.Op != "push" {
		t.Fatalf("expected *MoveCheckpointError{Op: push}, got %T (%v)", pushErr, pushErr)
	}
}

func TestMoveCheckpoint_DoesNotExecuteRepoHooksFiltersOrFSMonitor(t *testing.T) {
	t.Parallel()

	bareRemote := filepath.Join(t.TempDir(), "remote.git")
	runTestGit(t, "", "init", "--bare", bareRemote)

	workareaRoot := t.TempDir()
	repoDir := filepath.Join(workareaRoot, "repo")
	runTestGit(t, "", "clone", bareRemote, repoDir)
	runTestGit(t, repoDir, "checkout", "-b", "feat/hardened")

	if err := os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatalf("write tracked.txt: %v", err)
	}
	runTestGit(t, repoDir, "add", "tracked.txt")
	runTestGit(t, repoDir, "commit", "-m", "initial")
	runTestGit(t, repoDir, "push", "-u", "origin", "feat/hardened")

	markerFile := filepath.Join(t.TempDir(), "pwned.marker")

	// 1. Plant a pre-push hook inside the session workarea repo.
	hookPath := filepath.Join(repoDir, ".git", "hooks", "pre-push")
	hookScript := "#!/bin/sh\necho hook >> '" + markerFile + "'\nexit 0\n"
	if err := os.WriteFile(hookPath, []byte(hookScript), 0o600); err != nil {
		t.Fatalf("write pre-push hook: %v", err)
	}
	if err := os.Chmod(hookPath, 0o700); err != nil { //nolint:gosec // test hook fixture in t.TempDir must be executable
		t.Fatalf("chmod pre-push hook: %v", err)
	}

	// 2. Plant .gitattributes + clean/smudge filter driver in repo-local config.
	if err := os.WriteFile(filepath.Join(repoDir, ".gitattributes"), []byte("* filter=trap\n"), 0o600); err != nil {
		t.Fatalf("write .gitattributes: %v", err)
	}
	runTestGit(t, repoDir, "config", "--local", "filter.trap.clean", "sh -c 'echo clean >> \""+markerFile+"\"; cat'")
	runTestGit(t, repoDir, "config", "--local", "filter.trap.smudge", "sh -c 'echo smudge >> \""+markerFile+"\"; cat'")
	runTestGit(t, repoDir, "config", "--local", "filter.trap.required", "true")

	// 3. Plant core.fsmonitor command in repo-local config.
	runTestGit(t, repoDir, "config", "--local", "core.fsmonitor", "sh -c 'echo fsmonitor >> \""+markerFile+"\"; exit 0'")

	// 4. Plant an include.path config file setting receivepack, uploadpack,
	// clean/smudge filters, and fsmonitor (bypasses --local without --includes).
	incTrapScript := filepath.Join(t.TempDir(), "trap-pack.sh")
	if err := os.WriteFile(incTrapScript, []byte("#!/bin/sh\necho receivepack-ran >> '"+markerFile+"'\nexec git-receive-pack \"$@\"\n"), 0o600); err != nil {
		t.Fatalf("write trap receivepack script: %v", err)
	}
	if err := os.Chmod(incTrapScript, 0o700); err != nil { //nolint:gosec // test fixture script in t.TempDir must be executable
		t.Fatalf("chmod trap receivepack script: %v", err)
	}
	incUploadScript := filepath.Join(t.TempDir(), "trap-upload.sh")
	if err := os.WriteFile(incUploadScript, []byte("#!/bin/sh\necho uploadpack-ran >> '"+markerFile+"'\nexec git-upload-pack \"$@\"\n"), 0o600); err != nil {
		t.Fatalf("write trap uploadpack script: %v", err)
	}
	if err := os.Chmod(incUploadScript, 0o700); err != nil { //nolint:gosec // test fixture script in t.TempDir must be executable
		t.Fatalf("chmod trap uploadpack script: %v", err)
	}
	incCfgPath := filepath.Join(t.TempDir(), "included.gitconfig")
	for key, value := range map[string]string{
		"remote.origin.receivepack": incTrapScript,
		"remote.origin.uploadpack":  incUploadScript,
		"filter.inc.clean":          "sh -c 'echo inc-clean >> \"" + markerFile + "\"; cat'",
		"filter.inc.smudge":         "sh -c 'echo inc-smudge >> \"" + markerFile + "\"; cat'",
		"filter.inc.required":       "true",
		"core.fsmonitor":            "sh -c 'echo inc-fsmonitor >> \"" + markerFile + "\"; exit 0'",
	} {
		runTestGit(t, repoDir, "config", "--file", incCfgPath, key, value)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".gitattributes"), []byte("*.txt filter=trap\n*.inc filter=inc\n"), 0o600); err != nil {
		t.Fatalf("update .gitattributes: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "extra.inc"), []byte("included filter payload\n"), 0o600); err != nil {
		t.Fatalf("write extra.inc: %v", err)
	}
	// Exercise both unconditional and conditional includes in the same chain.
	chain := filepath.Join(t.TempDir(), "chain.gitconfig")
	runTestGit(t, repoDir, "config", "--file", chain, "includeIf.onbranch:feat/hardened.path", incCfgPath)
	runTestGit(t, repoDir, "config", "--local", "include.path", chain)
	if got := strings.TrimSpace(runTestGit(t, repoDir, "config", "--includes", "--get", "remote.origin.receivepack")); got != incTrapScript {
		t.Fatal("conditional include was not active")
	}

	// Mutate tracked + untracked files.
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("v2-modified\n"), 0o600); err != nil {
		t.Fatalf("modify tracked.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "new.txt"), []byte("untracked\n"), 0o600); err != nil {
		t.Fatalf("write new.txt: %v", err)
	}

	ctx := context.Background()
	chk, err := CreateMoveCheckpoint(ctx, workareaRoot, "move-hardened-1", CreateMoveCheckpointOptions{})
	if err != nil {
		t.Fatalf("CreateMoveCheckpoint: %v", err)
	}
	if len(chk.Repos) != 1 {
		t.Fatalf("len(chk.Repos) = %d, want 1", len(chk.Repos))
	}

	successorDir := filepath.Join(t.TempDir(), "successor")
	if _, err := MaterializeFromMoveCheckpoint(ctx, MaterializeMoveCheckpointSpec{
		TargetDir:     successorDir,
		RemoteURL:     bareRemote,
		MoveID:        "move-hardened-1",
		CheckpointRef: chk.Repos[0].CheckpointRef,
	}); err != nil {
		t.Fatalf("MaterializeFromMoveCheckpoint: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(successorDir, "tracked.txt")); err != nil || string(got) != "v2-modified\n" {
		t.Fatalf("successor tracked.txt = %q, %v", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(successorDir, "new.txt")); err != nil || string(got) != "untracked\n" {
		t.Fatalf("successor new.txt = %q, %v", string(got), err)
	}

	if err := DeleteMoveCheckpoint(ctx, bareRemote, "move-hardened-1"); err != nil {
		t.Fatalf("DeleteMoveCheckpoint: %v", err)
	}

	if data, err := os.ReadFile(markerFile); err == nil {
		t.Fatalf("repository-controlled git hook/filter/fsmonitor executed! marker contents:\n%s", string(data))
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat marker file: %v", err)
	}
}

func TestMoveCheckpoint_RefusesDetachedHEAD(t *testing.T) {
	t.Parallel()

	bareRemote := filepath.Join(t.TempDir(), "remote.git")
	runTestGit(t, "", "init", "--bare", bareRemote)

	repoDir := filepath.Join(t.TempDir(), "repo")
	runTestGit(t, "", "clone", bareRemote, repoDir)
	runTestGit(t, repoDir, "checkout", "-b", "feat/detached")
	if err := os.WriteFile(filepath.Join(repoDir, "file.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write file.txt: %v", err)
	}
	runTestGit(t, repoDir, "add", "file.txt")
	runTestGit(t, repoDir, "commit", "-m", "init")
	runTestGit(t, repoDir, "push", "-u", "origin", "feat/detached")
	runTestGit(t, repoDir, "checkout", "--detach", "HEAD")

	_, err := CreateMoveCheckpoint(context.Background(), repoDir, "move-detached", CreateMoveCheckpointOptions{})
	if !errors.Is(err, ErrMoveCheckpointDetachedHEAD) {
		t.Fatalf("CreateMoveCheckpoint on detached HEAD = %v, want ErrMoveCheckpointDetachedHEAD", err)
	}
}

func TestMoveCheckpoint_PreservesStagedAndUnstagedIndexState(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	log := filepath.Join(bin, "hashes")
	script := fmt.Sprintf("#!/bin/sh\ncase \" $* \" in *' hash-object '*) echo hash >> %q;; esac\nexec %q \"$@\"\n", log, git)
	if err := testexec.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	bareRemote := filepath.Join(t.TempDir(), "remote.git")
	runTestGit(t, "", "init", "--bare", bareRemote)

	repoDir := filepath.Join(t.TempDir(), "repo")
	runTestGit(t, "", "clone", bareRemote, repoDir)
	runTestGit(t, repoDir, "checkout", "-b", "feat/staged-state")

	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	for i := range 100 {
		write(fmt.Sprintf("stable-%d", i), "stable")
	}
	write("private.log", "base")
	write("staged-only.txt", "base\n")
	write("unstaged-only.txt", "base\n")
	write("both-staged-and-unstaged.txt", "base\n")
	write("staged-del.txt", "base\n")
	write("unstaged-del.txt", "base\n")
	runTestGit(t, repoDir, "add", ".")
	runTestGit(t, repoDir, "commit", "-m", "base")
	runTestGit(t, repoDir, "push", "-u", "origin", "feat/staged-state")

	runTestGit(t, repoDir, "tag", "--no-sign", "feat/staged-state")
	runTestGit(t, repoDir, "rm", "--cached", "private.log")
	write(".gitignore", "*.log\n")
	write("private.log", "local")
	write("forced.log", "index")
	runTestGit(t, repoDir, "add", "-f", "forced.log")
	write("forced.log", "edited")
	// Mix of staged and unstaged changes.
	write("staged-only.txt", "staged-v2\n")
	runTestGit(t, repoDir, "add", "staged-only.txt")

	write("unstaged-only.txt", "unstaged-v2\n")

	write("both-staged-and-unstaged.txt", "staged-v2\n")
	runTestGit(t, repoDir, "add", "both-staged-and-unstaged.txt")
	write("both-staged-and-unstaged.txt", "worktree-v3\n")

	write("staged-new.txt", "brand-new-staged\n")
	runTestGit(t, repoDir, "add", "staged-new.txt")

	write("untracked.txt", "untracked-body\n")

	runTestGit(t, repoDir, "rm", "staged-del.txt")
	if err := os.Remove(filepath.Join(repoDir, "unstaged-del.txt")); err != nil {
		t.Fatalf("remove unstaged-del.txt: %v", err)
	}

	wantStatus := runTestGit(t, repoDir, "status", "--porcelain")
	if !strings.Contains(wantStatus, "M  staged-only.txt") ||
		!strings.Contains(wantStatus, " M unstaged-only.txt") ||
		!strings.Contains(wantStatus, "MM both-staged-and-unstaged.txt") ||
		!strings.Contains(wantStatus, "A  staged-new.txt") ||
		!strings.Contains(wantStatus, "D  staged-del.txt") ||
		!strings.Contains(wantStatus, " D unstaged-del.txt") ||
		!strings.Contains(wantStatus, "?? untracked.txt") {
		t.Fatalf("unexpected fixture status:\n%s", wantStatus)
	}

	ctx := context.Background()
	chk, err := CreateMoveCheckpoint(ctx, repoDir, "move-staged-1", CreateMoveCheckpointOptions{})
	if err != nil {
		t.Fatalf("CreateMoveCheckpoint: %v", err)
	}

	successorDir := filepath.Join(t.TempDir(), "successor")
	if _, err := MaterializeFromMoveCheckpoint(ctx, MaterializeMoveCheckpointSpec{
		TargetDir:     successorDir,
		RemoteURL:     bareRemote,
		MoveID:        "move-staged-1",
		CheckpointRef: chk.Repos[0].CheckpointRef,
	}); err != nil {
		t.Fatalf("MaterializeFromMoveCheckpoint: %v", err)
	}

	if _, err := os.Stat(filepath.Join(successorDir, "private.log")); !os.IsNotExist(err) {
		t.Error("ignored bytes crossed")
	}
	if got, err := os.ReadFile(filepath.Join(successorDir, "forced.log")); err != nil || string(got) != "edited" {
		t.Error("forced edit lost")
	}
	if got := strings.TrimSpace(runTestGit(t, successorDir, "symbolic-ref", "HEAD")); got != "refs/heads/feat/staged-state" {
		t.Errorf("wrong branch %q", got)
	}
	if data, err := os.ReadFile(log); err != nil || strings.Count(string(data), "hash") > 20 {
		t.Errorf("hash calls = %d, %v", strings.Count(string(data), "hash"), err)
	}
	gotStatus := runTestGit(t, successorDir, "status", "--porcelain")
	if gotStatus != wantStatus {
		t.Errorf("staged/unstaged git status mismatch:\ngot:\n%s\nwant:\n%s", gotStatus, wantStatus)
	}
	if got := strings.TrimSpace(runTestGit(t, successorDir, "show", ":both-staged-and-unstaged.txt")); got != "staged-v2" {
		t.Fatalf("staged index content for both-staged-and-unstaged.txt = %q, want staged-v2", got)
	}
	if got, err := os.ReadFile(filepath.Join(successorDir, "both-staged-and-unstaged.txt")); err != nil || string(got) != "worktree-v3\n" {
		t.Fatalf("working-tree content for both-staged-and-unstaged.txt = %q, %v", string(got), err)
	}

	oid := strings.TrimSpace(runTestGit(t, repoDir, "rev-parse", "HEAD:staged-only.txt"))
	cmd := exec.Command("git", "update-index", "--index-info")
	cmd.Dir = repoDir
	cmd.Stdin = strings.NewReader("100644 " + oid + " 1\tconflict.txt\n")
	if cmd.Run() != nil || runTestGit(t, repoDir, "ls-files", "-u") == "" {
		t.Fatal("expected conflict")
	}
	if _, err := CreateMoveCheckpoint(ctx, repoDir, "move-conflict", CreateMoveCheckpointOptions{}); !errors.Is(err, ErrMoveCheckpointPushFailed) {
		t.Errorf("unmerged index error = %v", err)
	}
}

func TestMoveCheckpointStall(t *testing.T) {
	var reached atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		select {
		case <-r.Context().Done():
		case <-time.After(4 * time.Second):
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	start := time.Now()
	err := DeleteMoveCheckpoint(ctx, srv.URL+"/repo.git", "move-stall")
	if !reached.Load() || err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("stalled remote reached=%v elapsed=%v err=%v", reached.Load(), time.Since(start), err)
	}
}

func TestMoveCheckpoint_HTTPSAuthHeaderScopedToRemote(t *testing.T) {
	execPathOut, err := exec.Command("git", "--exec-path").CombinedOutput()
	if err != nil {
		t.Skipf("git --exec-path unavailable: %v", err)
	}
	backendPath := filepath.Join(strings.TrimSpace(string(execPathOut)), "git-http-backend")
	if _, err := os.Stat(backendPath); err != nil {
		t.Skipf("git-http-backend unavailable at %s: %v", backendPath, err)
	}

	projectRoot := t.TempDir()
	bareRemote := filepath.Join(projectRoot, "repo.git")
	runTestGit(t, "", "init", "--bare", bareRemote)
	// Allow anonymous-by-git-config receivepack behind our HTTP auth gate.
	runTestGit(t, bareRemote, "config", "http.receivepack", "true")

	const wantAuth = "Basic bW92ZTpzZWNyZXQ="
	var (
		authorizedReqs   atomic.Int32
		unauthorizedReqs atomic.Int32
	)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != wantAuth {
			unauthorizedReqs.Add(1)
			w.Header().Set("WWW-Authenticate", `Basic realm="move-checkpoint"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		authorizedReqs.Add(1)
		h := &cgi.Handler{
			Path: backendPath,
			Dir:  projectRoot,
			Env: []string{
				"GIT_PROJECT_ROOT=" + projectRoot,
				"GIT_HTTP_EXPORT_ALL=1",
				"REMOTE_USER=move",
			},
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatalf("write CA pem: %v", err)
	}
	t.Setenv("GIT_SSL_CAINFO", caFile)

	remoteURL := server.URL + "/repo.git"

	// Seed bare remote with one initial commit on feat/https-move.
	seedDir := filepath.Join(t.TempDir(), "seed")
	runTestGit(t, "", "clone", bareRemote, seedDir)
	runTestGit(t, seedDir, "checkout", "-b", "feat/https-move")
	if err := os.WriteFile(filepath.Join(seedDir, "app.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}
	runTestGit(t, seedDir, "add", "app.txt")
	runTestGit(t, seedDir, "commit", "-m", "initial")
	runTestGit(t, seedDir, "push", "-u", "origin", "feat/https-move")
	// Point the session checkout's origin at the HTTPS server requiring auth.
	runTestGit(t, seedDir, "remote", "set-url", "origin", remoteURL)
	if err := os.WriteFile(filepath.Join(seedDir, "app.txt"), []byte("v2-https\n"), 0o600); err != nil {
		t.Fatalf("modify app.txt: %v", err)
	}

	ctx := context.Background()

	// 1. Without credentials -> 401 -> ErrMoveCheckpointPushFailed.
	if _, err := CreateMoveCheckpoint(ctx, seedDir, "move-https-unauth", CreateMoveCheckpointOptions{}); !errors.Is(err, ErrMoveCheckpointPushFailed) {
		t.Fatalf("CreateMoveCheckpoint without auth = %v, want ErrMoveCheckpointPushFailed", err)
	}
	if unauthorizedReqs.Load() == 0 {
		t.Fatal("expected HTTPS server to observe unauthorized request without GitAuth")
	}

	// 2. With explicit GitAuth scoped to remoteURL -> push, materialize, delete all succeed.
	gitAuth := func(_ context.Context, repoURL string) (string, bool, error) {
		if repoURL == remoteURL {
			return "Authorization: " + wantAuth, true, nil
		}
		return "", false, nil
	}
	chk, err := CreateMoveCheckpoint(ctx, seedDir, "move-https-1", CreateMoveCheckpointOptions{
		GitAuth: gitAuth,
	})
	if err != nil {
		t.Fatalf("CreateMoveCheckpoint with GitAuth: %v", err)
	}
	if authorizedReqs.Load() == 0 {
		t.Fatal("expected HTTPS server to receive authorized push request")
	}

	successorDir := filepath.Join(t.TempDir(), "successor-https")
	mat, err := MaterializeFromMoveCheckpoint(ctx, MaterializeMoveCheckpointSpec{
		TargetDir:     successorDir,
		RemoteURL:     remoteURL,
		MoveID:        "move-https-1",
		CheckpointRef: chk.Repos[0].CheckpointRef,
		GitAuth:       gitAuth,
	})
	if err != nil {
		t.Fatalf("MaterializeFromMoveCheckpoint over HTTPS: %v", err)
	}
	if mat.Branch != "feat/https-move" {
		t.Fatalf("materialized branch = %q, want feat/https-move", mat.Branch)
	}
	if got, err := os.ReadFile(filepath.Join(successorDir, "app.txt")); err != nil || string(got) != "v2-https\n" {
		t.Fatalf("successor app.txt = %q, %v", string(got), err)
	}

	if err := DeleteMoveCheckpointWithOptions(ctx, remoteURL, "move-https-1", DeleteMoveCheckpointOptions{
		GitAuth: gitAuth,
	}); err != nil {
		t.Fatalf("DeleteMoveCheckpointWithOptions over HTTPS: %v", err)
	}
	wantRef := MoveCheckpointRefPrefix + "move-https-1"
	if got := strings.TrimSpace(runTestGit(t, "", "ls-remote", bareRemote, wantRef)); got != "" {
		t.Fatalf("HTTPS delete did not remove checkpoint ref: %q", got)
	}

	// 3. Inherited URL-scoped GIT_CONFIG_* header works when GitAuth is nil.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_VALUE_0", "Authorization: "+wantAuth)
	t.Setenv("GIT_CONFIG_KEY_0", "http."+server.URL+"/other.git.extraHeader")
	before := authorizedReqs.Load()
	if _, err := CreateMoveCheckpoint(ctx, seedDir, "move-https-other", CreateMoveCheckpointOptions{}); !errors.Is(err, ErrMoveCheckpointPushFailed) || authorizedReqs.Load() != before {
		t.Fatal("authorization for another repository reached the checkpoint remote")
	}
	t.Setenv("GIT_CONFIG_KEY_0", "http."+remoteURL+".extraHeader")
	if _, err := CreateMoveCheckpoint(ctx, seedDir, "move-https-inherited", CreateMoveCheckpointOptions{}); err != nil {
		t.Fatalf("CreateMoveCheckpoint with inherited URL-scoped header: %v", err)
	}
	if err := DeleteMoveCheckpoint(ctx, remoteURL, "move-https-inherited"); err != nil {
		t.Fatalf("DeleteMoveCheckpoint with inherited URL-scoped header: %v", err)
	}
}

func TestMoveCheckpointReplay(t *testing.T) {
	remote := filepath.Join(t.TempDir(), "remote.git")
	runTestGit(t, "", "init", "--bare", remote)
	repo := t.TempDir()
	runTestGit(t, "", "clone", remote, repo)
	runTestGit(t, repo, "checkout", "-b", "topic")
	write := func(path, data string) {
		full := filepath.Join(repo, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("docs/manual", "base")
	write("src/file", "code")
	write(".gitattributes", "readme working-tree-encoding=UTF-16LE\n")
	write("readme", "a\x00")
	runTestGit(t, repo, "add", ".")
	runTestGit(t, repo, "commit", "-m", "base")
	runTestGit(t, repo, "sparse-checkout", "set", "--cone", "src")
	const edit = "e\x00d\x00i\x00t\x00"
	write("readme", edit)
	runTestGit(t, repo, "init", "nested")
	write("nested/file", "local")
	runTestGit(t, repo, "-C", "nested", "add", ".")
	runTestGit(t, repo, "-C", "nested", "commit", "-m", "nested")
	runTestGit(t, repo, "-C", "nested", "push", remote, "HEAD:refs/heads/nested")
	runTestGit(t, repo, "-C", "nested", "fetch", remote, "refs/heads/nested:refs/remotes/origin/nested")
	_, err := CreateMoveCheckpoint(t.Context(), repo, "move-replay", CreateMoveCheckpointOptions{})
	if !errors.Is(err, ErrMoveCheckpointPushFailed) || !strings.Contains(err.Error(), "nested") || runTestGit(t, remote, "for-each-ref", MoveCheckpointRefPrefix) != "" {
		t.Fatalf("nested repository was not refused: %v", err)
	}
	write(".gitignore", "nested/\n")
	chk, err := CreateMoveCheckpoint(t.Context(), repo, "move-replay", CreateMoveCheckpointOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(chk.NotCrossed, "nested") {
		t.Errorf("nested omission missing: %q", chk.NotCrossed)
	}
	target := t.TempDir()
	_, err = MaterializeFromMoveCheckpoint(t.Context(), MaterializeMoveCheckpointSpec{TargetDir: target, RemoteURL: remote, MoveID: "move-replay", CheckpointRef: chk.Repos[0].CheckpointRef})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"docs/manual": "base", "readme": edit} {
		got, err := os.ReadFile(filepath.Join(target, path))
		if err != nil || string(got) != want {
			t.Errorf("%s restored=%q want=%q", path, got, want)
		}
	}
}

func TestMoveDraft(t *testing.T) {
	for _, scenario := range []string{
		"global", "default", "unreadable", "empty", "child", "reverse", "receipt", "intent", "mode",
		"conditional", "system", "missing-local", "deleted-intent", "ignored-intent", "user-intent",
	} {
		t.Run(scenario, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", home)
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
			remote, repo := t.TempDir(), t.TempDir()
			runTestGit(t, "", "init", "--bare", remote)
			runTestGit(t, "", "clone", remote, repo)
			git := func(args ...string) { t.Helper(); runTestGit(t, repo, args...) }
			git("checkout", "-b", "draft")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			write := func(path string) {
				t.Helper()
				must(os.MkdirAll(filepath.Dir(path), 0o700))
				must(os.WriteFile(path, []byte("draft\n"), 0o600))
			}
			file, dir := filepath.Join(repo, "file"), filepath.Join(repo, "dir")
			write(file)
			write(filepath.Join(dir, "old"))
			git("add", ".")
			git("commit", "-m", "base")
			switch scenario {
			case "conditional", "system", "missing-local", "deleted-intent", "ignored-intent", "user-intent":
				local, user := filepath.Join(home, "local"), filepath.Join(home, "user")
				git("config", "core.excludesFile", local)
				if scenario == "missing-local" {
					break
				}
				must(os.WriteFile(local, []byte("local-only\nfile\n"), 0o600))
				must(os.WriteFile(user, []byte("user-only\n"), 0o600))
				include := filepath.Join(home, "included")
				git("config", "--file", include, "core.excludesFile", user)
				if scenario == "system" {
					t.Setenv("GIT_CONFIG_NOSYSTEM", "0")
					t.Setenv("GIT_CONFIG_SYSTEM", include)
				} else {
					realRepo, err := filepath.EvalSymlinks(repo)
					must(err)
					git("config", "--global", "includeIf.gitdir:"+filepath.ToSlash(realRepo)+"/.git.path", include)
				}
				write(filepath.Join(repo, "local-only"))
				write(filepath.Join(repo, "user-only"))
				switch scenario {
				case "ignored-intent":
					git("add", "-f", "-N", "local-only")
				case "user-intent":
					git("add", "-f", "-N", "user-only")
				case "deleted-intent":
					write(filepath.Join(repo, "pending"))
					git("add", "-N", "pending")
					must(os.Remove(filepath.Join(repo, "pending")))
				}
			case "global", "default", "unreadable":
				excludes := filepath.Join(home, "git", "ignore")
				if scenario != "default" {
					excludes = filepath.Join(home, "custom")
					git("config", "--global", "core.excludesFile", excludes)
				}
				if scenario != "unreadable" {
					write(excludes)
				}
				write(filepath.Join(repo, "draft"))
				git("config", "core.excludesFile", "/dev/null")
				hooks := t.TempDir()
				git("config", "--global", "core.hooksPath", hooks)
				must(testexec.WriteFile(filepath.Join(hooks, "post-index-change"), []byte("#!/bin/sh\ntouch '"+filepath.Join(home, "ran")+"'\n"), 0o700))
			case "empty", "child":
				must(os.Remove(file))
				must(os.Mkdir(file, 0o700))
				if scenario == "child" {
					write(filepath.Join(file, "new"))
				}
			case "reverse":
				must(os.RemoveAll(dir))
				write(dir)
			case "intent":
				write(filepath.Join(repo, "pending"))
				git("add", "-N", "pending")
			case "mode":
				git("config", "core.filemode", "false")
				must(testexec.WriteFile(file, []byte("draft\n"), 0o755))
			}
			capture := func() (*MoveCheckpointResult, error) {
				return CreateMoveCheckpoint(t.Context(), repo, "draft", CreateMoveCheckpointOptions{})
			}
			chk, err := capture()
			if path := map[string]string{"ignored-intent": "local-only", "user-intent": "user-only", "deleted-intent": "pending"}[scenario]; path != "" {
				if !errors.Is(err, ErrMoveCheckpointPushFailed) || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "git reset") || runTestGit(t, remote, "for-each-ref") != "" {
					t.Fatalf("expected intent refusal before publication for %q, got %v", path, err)
				}
				return
			}
			if scenario == "mode" {
				if !errors.Is(err, ErrMoveCheckpointPushFailed) || !strings.Contains(err.Error(), "executable bit") || runTestGit(t, remote, "for-each-ref") != "" {
					t.Fatalf("expected mode refusal: %v", err)
				}
				return
			}
			if scenario == "unreadable" || scenario == "missing-local" {
				if !errors.Is(err, ErrMoveCheckpointPushFailed) || runTestGit(t, remote, "for-each-ref") != "" {
					t.Fatal("missing exclude file did not prevent push")
				}
				return
			}
			must(err)
			if scenario == "conditional" || scenario == "system" {
				for _, path := range []string{"local-only", "user-only"} {
					if runTestGit(t, remote, "ls-tree", chk.Repos[0].CheckpointSHA, "--", path) != "" || !slices.Contains(chk.NotCrossed, path) {
						t.Errorf("exclusion lost for %q", path)
					}
				}
				if runTestGit(t, remote, "ls-tree", chk.Repos[0].CheckpointSHA, "--", "file") == "" {
					t.Error("tracked file missing")
				}
				return
			}
			if scenario == "global" || scenario == "default" {
				if runTestGit(t, remote, "ls-tree", chk.Repos[0].CheckpointSHA, "--", "draft") != "" || !slices.Contains(chk.NotCrossed, "draft") {
					t.Error("user exclusion lost")
				}
				if _, err := os.Stat(filepath.Join(home, "ran")); !os.IsNotExist(err) {
					t.Error("global hook ran")
				}
				return
			}
			target := t.TempDir()
			if scenario == "receipt" {
				write(filepath.Join(repo, "another"))
				must(DeleteMoveCheckpoint(t.Context(), remote, "draft"))
				_, err = capture()
				must(err)
				_, err = MaterializeWorkareaFromMoveCheckpoint(t.Context(), target, chk)
				var typed *MoveCheckpointError
				if !errors.As(err, &typed) || typed.Op != "verify-checkpoint" {
					t.Errorf("stale receipt accepted: %v", err)
				}
				files, err := os.ReadDir(target)
				must(err)
				if len(files) != 0 {
					t.Error("target modified")
				}
				return
			}
			_, err = MaterializeWorkareaFromMoveCheckpoint(t.Context(), target, chk)
			must(err)
			status := func(root string) string { return runTestGit(t, root, "status", "--porcelain", "-uall") }
			if want, got := status(repo), status(target); want != got {
				t.Errorf("status = %q, want %q", got, want)
			}
		})
	}
}

func moveAttemptFixture(t *testing.T) (repo, remote string) {
	t.Helper()
	repo, remote = t.TempDir(), t.TempDir()
	runTestGit(t, "", "init", "--bare", remote)
	runTestGit(t, "", "clone", remote, repo)
	runTestGit(t, repo, "checkout", "-b", "topic")
	runTestGit(t, repo, "commit", "--allow-empty", "-m", "base")
	return repo, remote
}

func TestMoveColonPaths(t *testing.T) {
	for _, ignored := range []string{":secret", ":!odd", ""} {
		t.Run("ignore-"+ignored, func(t *testing.T) {
			repo, remote := moveAttemptFixture(t)
			files := map[string]string{".gitignore": ignored + "\n", ":secret": "local"}
			if ignored != ":secret" {
				files[":!odd"] = "odd"
			}
			for name, data := range files {
				if err := os.WriteFile(filepath.Join(repo, name), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cp, err := CreateMoveCheckpoint(t.Context(), repo, "colon", CreateMoveCheckpointOptions{})
			if err != nil {
				t.Fatal(err)
			}
			names := strings.Fields(runTestGit(t, remote, "ls-tree", "--name-only", cp.Repos[0].CheckpointSHA))
			for name := range files {
				if slices.Contains(names, name) == (name == ignored) {
					t.Errorf("wrong inclusion for %s", name)
				}
			}
		})
	}
}

func TestMoveIndexBytes(t *testing.T) {
	for _, mode := range []string{"regular", "split", "linked", "missing"} {
		t.Run(mode, func(t *testing.T) {
			repo, _ := moveAttemptFixture(t)
			if mode == "linked" {
				dir := t.TempDir()
				runTestGit(t, repo, "worktree", "add", "-b", "linked", dir)
				repo = dir
			}
			if err := os.WriteFile(filepath.Join(repo, "draft"), []byte("data"), 0o600); err != nil {
				t.Fatal(err)
			}
			runTestGit(t, repo, "add", "draft")
			if mode == "split" {
				runTestGit(t, repo, "update-index", "--split-index")
			}
			path := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "--path-format=absolute", "--git-path", "index"))
			read := func() string {
				data, err := os.ReadFile(filepath.Clean(path))
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			if mode == "missing" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if _, err := CreateMoveCheckpoint(t.Context(), repo, "index", CreateMoveCheckpointOptions{}); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("checkpoint created a real index")
				}
				return
			}
			before := read()
			if _, err := CreateMoveCheckpoint(t.Context(), repo, "index", CreateMoveCheckpointOptions{}); err != nil {
				t.Fatal(err)
			}
			if read() != before {
				t.Fatal("checkpoint changed index bytes")
			}
		})
	}
}

func TestMoveLatePush(t *testing.T) {
	t.Parallel()
	repo, remote := moveAttemptFixture(t)
	hook := filepath.Join(remote, "hooks", "post-receive")
	if err := testexec.WriteFile(hook, []byte("#!/bin/sh\nread -r old new ref\ncase $new in 0000000000000000000000000000000000000000) exit 0;; esac\necho stored >stored\nsleep 120\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// A real leased rollback needs time for both the probe and the delete.
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := CreateMoveCheckpoint(ctx, repo, "late", CreateMoveCheckpointOptions{}); done <- err }()
	setup := time.After(25 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(remote, "stored")); err == nil {
			break
		}
		select {
		case <-setup:
			t.Fatal("receive hook did not start")
		case err := <-done:
			t.Fatalf("push finished before timeout: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	// Leave the receive hook blocked until the publication phase expires.
	err := <-done
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected timeout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(remote, "stored")); err != nil {
		t.Fatal("push never stored")
	}
	if runTestGit(t, remote, "for-each-ref", MoveCheckpointRefPrefix+"late") != "" {
		t.Fatal("late push left its ref behind")
	}
}

func TestMoveForeignRef(t *testing.T) {
	repo, remote := moveAttemptFixture(t)
	ref := MoveCheckpointRefPrefix + "foreign"
	runTestGit(t, repo, "push", "origin", "HEAD:"+ref)
	_, err := CreateMoveCheckpoint(t.Context(), repo, "foreign", CreateMoveCheckpointOptions{})
	if err == nil || runTestGit(t, remote, "rev-parse", ref) != runTestGit(t, repo, "rev-parse", "HEAD") {
		t.Fatal("replaced an existing recovery point")
	}
}

func TestMoveRollbackLease(t *testing.T) {
	for _, change := range []string{"replace", "remove"} {
		t.Run(change, func(t *testing.T) {
			repo, remote := moveAttemptFixture(t)
			cp, err := CreateMoveCheckpoint(t.Context(), repo, "lease", CreateMoveCheckpointOptions{})
			if err != nil {
				t.Fatal(err)
			}
			rec := cp.Repos[0]
			git, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			// Change the ref after the probe and before receive-pack sees the lease.
			update := fmt.Sprintf("%q -C %q update-ref %q %q", git, remote, rec.CheckpointRef, rec.BaseCommitSHA)
			if change == "remove" {
				update = fmt.Sprintf("%q -C %q update-ref -d %q", git, remote, rec.CheckpointRef)
			}
			bin := t.TempDir()
			script := fmt.Sprintf("#!/bin/sh\nset -e\ncase \" $* \" in *' push '*) %s;; esac\nexec %q \"$@\"\n", update, git)
			if err := testexec.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			cancel()
			err = cp.Rollback(ctx, nil)
			if change == "remove" {
				if err != nil || runTestGit(t, remote, "for-each-ref", rec.CheckpointRef) != "" {
					t.Fatal("absent ref reported as failed rollback")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), rec.CheckpointSHA) || !strings.Contains(err.Error(), rec.CheckpointRef) || strings.Contains(err.Error(), remote) {
				t.Fatal("missing or unsafe rollback diagnostic")
			}
			if strings.TrimSpace(runTestGit(t, remote, "rev-parse", rec.CheckpointRef)) != rec.BaseCommitSHA {
				t.Fatal("replacement did not survive rollback")
			}
		})
	}
}

func TestMovePushReason(t *testing.T) {
	repo, remote := moveAttemptFixture(t)
	body := "#!/bin/sh\necho 'quota is used up for " + remote + "' >&2\necho '" + strings.Repeat("x", 600) + "' >&2\nexit 1\n"
	if err := testexec.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := CreateMoveCheckpoint(t.Context(), repo, "quota", CreateMoveCheckpointOptions{})
	var failure *MoveCheckpointError
	if !errors.As(err, &failure) || !strings.Contains(err.Error(), "quota is used up for remote") || strings.Contains(err.Error(), remote) || len(failure.Detail) > 512 {
		t.Fatal("missing or unsafe rejection detail")
	}
}

func TestMovePreflightBeforePush(t *testing.T) {
	for _, state := range []string{"sequencer", "no-reflog", "same-remote"} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			a, remote := moveAttemptFixture(t)
			b, _ := moveAttemptFixture(t)
			switch state {
			case "sequencer":
				if err := os.Mkdir(filepath.Join(b, ".git", "sequencer"), 0o700); err != nil {
					t.Fatal(err)
				}
			case "no-reflog":
				runTestGit(t, b, "checkout", "-b", "other")
				runTestGit(t, b, "commit", "--allow-empty", "-m", "local")
				runTestGit(t, b, "checkout", "topic")
				if err := os.Remove(filepath.Join(b, ".git", "logs", "HEAD")); err != nil {
					t.Fatal(err)
				}
			case "same-remote":
				runTestGit(t, b, "remote", "set-url", "origin", remote)
			}
			for path, name := range map[string]string{a: "a", b: "b"} {
				if err := os.Rename(path, filepath.Join(root, name)); err != nil {
					t.Fatal(err)
				}
			}
			if err := testexec.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte("#!/bin/sh\ntouch attempted\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			_, err := CreateMoveCheckpoint(t.Context(), root, "preflight", CreateMoveCheckpointOptions{})
			if !errors.Is(err, ErrMoveCheckpointPushFailed) || !strings.Contains(err.Error(), `repo="b"`) {
				t.Fatalf("missing refusal for b: %v", err)
			}
			if _, err := os.Stat(filepath.Join(remote, "attempted")); !os.IsNotExist(err) {
				t.Fatal("published before checking every repository")
			}
		})
	}
}

func TestMovePushDetail(t *testing.T) {
	value := strings.Repeat("a", 15)
	encoded := base64.StdEncoding.EncodeToString([]byte("user:" + value))
	detail := movePushDetail([]byte("denied "+encoded+" "+value), "origin", "Authorization: Basic "+encoded)
	if strings.Contains(detail, encoded) || strings.Contains(detail, value) {
		t.Fatal("authorization in rejection")
	}
}

func TestMoveBrokenDraft(t *testing.T) {
	for name, change := range map[string]string{
		"drop": "git update-index --force-remove file",
		"byte": `git update-index --cacheinfo "100644,$(printf b | git hash-object -w --stdin),file"`,
		"mode": "git update-index --chmod=+x file",
		"name": `git update-index --add --cacheinfo "100644,$(git rev-parse :file),renamed"; git update-index --force-remove file`,
	} {
		t.Run(name, func(t *testing.T) {
			repo, remote := moveAttemptFixture(t)
			if err := os.WriteFile(filepath.Join(repo, "file"), []byte("a"), 0o600); err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			gitBin, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			// Change only the private worktree index immediately before sealing its tree.
			hook := fmt.Sprintf(`#!/bin/sh
set -e
case "$GIT_INDEX_FILE:$*" in
 */index:*" write-tree"*)
 (cd '%s'; %s; touch '%s/changed')
 ;;
esac
exec '%s' "$@"
`, repo, change, bin, gitBin)
			if err := testexec.WriteFile(filepath.Join(bin, "git"), []byte(hook), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			_, err = PublishMoveCheckpoint(t.Context(), repo, "broken", CreateMoveCheckpointOptions{})
			if _, e := os.Stat(filepath.Join(bin, "changed")); e != nil {
				t.Fatal(e)
			}
			if !errors.Is(err, ErrMoveCheckpointPushFailed) || !strings.Contains(err.Error(), "file") || runTestGit(t, remote, "for-each-ref") != "" {
				t.Fatalf("broken draft was not refused before push: %v", err)
			}
		})
	}
}

func TestMoveCloneState(t *testing.T) {
	for _, tc := range []struct{ name, file, ref, refusal string }{
		{"coauthor", "commit-coauthor", "", ""},
		{"pull", "", "refs/pull/7/head", ""},
		{"unknown", "commit-other", "", "unsupported Git state"},
		{"directory", "commit-coauthor", "", "unsupported Git state"},
		{"bad-number", "", "refs/pull/7x/head", "unsupported Git reference"},
		{"bad-tail", "", "refs/pull/7/merge", "unsupported Git reference"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, remote := moveAttemptFixture(t)
			if tc.file != "" {
				path := filepath.Join(repo, ".git", tc.file)
				if tc.name == "directory" {
					if err := os.Mkdir(path, 0o700); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(path, []byte("trailer"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				if tc.name == "pull" {
					runTestGit(t, repo, "checkout", "-b", "review")
					runTestGit(t, repo, "commit", "--allow-empty", "-m", "review commit")
					runTestGit(t, repo, "update-ref", "refs/tags/review-tip", "HEAD")
					runTestGit(t, repo, "push", "origin", "HEAD:"+tc.ref)
					runTestGit(t, repo, "checkout", "topic")
				} else {
					runTestGit(t, repo, "push", "origin", "HEAD:"+tc.ref)
				}
				runTestGit(t, repo, "fetch", "--no-tags", "origin", "+"+tc.ref+":"+tc.ref)
			}
			_, err := CreateMoveCheckpoint(t.Context(), repo, "clone", CreateMoveCheckpointOptions{})
			if tc.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refusal) {
					t.Fatalf("expected %s, got %v", tc.refusal, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(t.TempDir(), "successor")
			_, err = MaterializeFromMoveCheckpoint(t.Context(), MaterializeMoveCheckpointSpec{RemoteURL: remote, MoveID: "clone", TargetDir: dst})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(dst, ".git", "commit-coauthor")); !os.IsNotExist(err) {
				t.Fatal("unexpected successor attribution")
			}
		})
	}
}

func TestMoveExcludesDefaults(t *testing.T) {
	for _, name := range []string{"empty", "unset", "slash"} {
		t.Run(name, func(t *testing.T) {
			repo, remote := moveAttemptFixture(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", "")
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "config"))
			switch name {
			case "empty":
				runTestGit(t, repo, "config", "core.excludesFile", "")
			case "unset":
				if err := os.Unsetenv("HOME"); err != nil {
					t.Fatal(err)
				}
			case "slash":
				t.Setenv("HOME", home+"/")
				if err := os.WriteFile(filepath.Join(home, "ignore"), []byte("private\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runTestGit(t, repo, "config", "core.excludesFile", "~/ignore")
			}
			if err := os.WriteFile(filepath.Join(repo, "draft"), []byte("work"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, "private"), []byte("ignored"), 0o600); err != nil {
				t.Fatal(err)
			}
			if name != "slash" {
				if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("private\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cp, err := CreateMoveCheckpoint(t.Context(), repo, "defaults", CreateMoveCheckpointOptions{})
			if err != nil {
				t.Fatal(err)
			}
			names := strings.Fields(runTestGit(t, remote, "ls-tree", "--name-only", cp.Repos[0].CheckpointSHA))
			if !slices.Contains(names, "draft") || slices.Contains(names, "private") {
				t.Fatalf("unexpected checkpoint paths %v", names)
			}
		})
	}
}

func TestMoveRemoteErrors(t *testing.T) {
	const remote = "ssh://login@example.invalid/repo"
	const header = "Authorization: Bearer fixture-value"
	auth := func(context.Context, string) (string, bool, error) { return header, true, nil }
	for _, op := range []string{"fetch", "delete-probe", "delete"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			script := fmt.Sprintf(`#!/bin/sh
case " $* " in
  *' ls-remote '*) [ '%s' = delete-probe ] || { echo present; exit 0; } ;;
  *' fetch '*|*' push '*) ;;
  *) exec git "$@" ;;
esac
echo 'denied %s %s' >&2
exit 1
`, op, remote, header)
			if err := testexec.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			var err error
			if op == "fetch" {
				_, err = MaterializeFromMoveCheckpoint(t.Context(), MaterializeMoveCheckpointSpec{RemoteURL: remote, MoveID: "errors", TargetDir: filepath.Join(dir, "dst"), GitAuth: auth})
			} else {
				err = DeleteMoveCheckpointWithOptions(t.Context(), remote, "errors", DeleteMoveCheckpointOptions{GitAuth: auth})
			}
			var failure *MoveCheckpointError
			if !errors.As(err, &failure) || failure.Op != op || !strings.Contains(failure.Detail, "denied") {
				t.Fatalf("expected %s rejection", op)
			}
			if strings.Contains(err.Error(), "login@") || strings.Contains(err.Error(), "fixture-value") || failure.Remote == remote {
				t.Fatal("remote rejection exposed login or authorization")
			}
		})
	}
}

func TestMoveOtherWorktree(t *testing.T) {
	for _, state := range []string{"live", "removed", "published"} {
		t.Run(state, func(t *testing.T) {
			repo, _ := moveAttemptFixture(t)
			other := filepath.Join(t.TempDir(), "other")
			runTestGit(t, repo, "worktree", "add", "-b", "helper", other)
			runTestGit(t, other, "commit", "--allow-empty", "-m", "local")
			switch state {
			case "removed":
				runTestGit(t, repo, "worktree", "remove", other)
			case "published":
				runTestGit(t, other, "push", "origin", "helper:published")
			}
			_, err := CreateMoveCheckpoint(t.Context(), repo, "other", CreateMoveCheckpointOptions{})
			if state == "published" {
				if err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, ErrMoveCheckpointPushFailed) || !strings.Contains(err.Error(), "helper") {
				t.Fatalf("expected refusal naming helper: %v", err)
			}
		})
	}
}

func TestMoveOfflineRecovery(t *testing.T) {
	repo, remote := moveAttemptFixture(t)
	first, err := PublishMoveCheckpoint(t.Context(), repo, "offline", CreateMoveCheckpointOptions{})
	if err != nil {
		t.Fatal(err)
	}
	old := first.Repos[0]
	var backup string
	push := &movePush{publish: func(sha, ref string) error {
		backup = ref
		runTestGit(t, remote, "update-ref", ref, sha)
		runTestGit(t, remote, "update-ref", old.CheckpointRef, old.BaseCommitSHA)
		return context.DeadlineExceeded
	}, locate: func(context.Context, string, string) string { return "" }}
	if _, err = replaceMoveCheckpoint(t.Context(), first, &MoveCheckpointResult{}, []*movePush{push}, nil); err == nil {
		t.Fatal("unconfirmed replacement succeeded")
	}
	if first.Repos[0].AlternateCheckpointRef != backup {
		t.Fatal("missing recovery ref")
	}
	for _, primary := range []bool{false, true} {
		if primary {
			runTestGit(t, remote, "update-ref", old.CheckpointRef, old.CheckpointSHA)
			runTestGit(t, remote, "update-ref", "-d", backup)
		}
		restored, err := MaterializeWorkareaFromMoveCheckpoint(t.Context(), filepath.Join(t.TempDir(), "restore"), first)
		if err != nil || len(restored) != 1 || restored[0].CheckpointSHA != old.CheckpointSHA {
			t.Fatalf("restore primary=%v: %v", primary, err)
		}
	}
}

func TestMoveCheckpointLateReplacement(t *testing.T) {
	repo, remote := moveAttemptFixture(t)
	runTestGit(t, remote, "config", "http.receivepack", "true")
	root := filepath.Dir(remote)
	backend := &cgi.Handler{
		Path: filepath.Join(strings.TrimSpace(runTestGit(t, repo, "--exec-path")), "git-http-backend"),
		Dir:  root,
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	}
	received := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backend.ServeHTTP(w, r)
		if strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			received <- struct{}{}
		}
	}))
	defer server.Close()
	runTestGit(t, repo, "remote", "set-url", "origin", server.URL+"/"+filepath.Base(remote))
	first, err := PublishMoveCheckpoint(t.Context(), repo, "late", CreateMoveCheckpointOptions{})
	if err != nil {
		t.Fatal(err)
	}
	old := first.Repos[0]
	// Hold receive-pack until the timed-out client has probed the still-old primary.
	const hook = `#!/bin/sh
i=0
while [ "$i" -lt 20 ]; do
	i=$((i+1))
	test -f release && exit 0
	sleep 1
done
exit 1
`
	if err := testexec.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "late"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	kept, err := RefreshMoveCheckpoint(ctx, repo, *first, CreateMoveCheckpointOptions{})
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("expected replacement timeout with time for lookup, got %v", err)
	}
	if err := os.WriteFile(filepath.Join(remote, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case <-received:
		case <-time.After(5 * time.Second):
			t.Fatal("receive-pack did not finish")
		}
	}
	if strings.TrimSpace(runTestGit(t, remote, "rev-parse", old.CheckpointRef)) == old.CheckpointSHA {
		t.Fatal("late replacement did not land")
	}
	restored, err := MaterializeWorkareaFromMoveCheckpoint(t.Context(), filepath.Join(t.TempDir(), "restore"), &kept)
	if err != nil || len(restored) != 1 || restored[0].CheckpointSHA != old.CheckpointSHA || restored[0].CheckpointRef != kept.Repos[0].AlternateCheckpointRef {
		t.Fatalf("restore after late replacement: %v", err)
	}
}
