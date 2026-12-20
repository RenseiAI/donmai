package worktree

import (
	"context"
	"encoding/pem"
	"errors"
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
	chk, err := CreateMoveCheckpoint(ctx, workareaRoot, moveID, CreateMoveCheckpointOptions{})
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
	for _, want := range []string{"outside-notes.txt", "service/local.log"} {
		if !slices.Contains(chk.NotCrossed, want) {
			t.Errorf("NotCrossed = %v, missing %q", chk.NotCrossed, want)
		}
	}

	// Materialize into a clean temp dir and verify exact branch + uncommitted diff.
	successorDir := filepath.Join(t.TempDir(), "successor")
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
	incCfgBody := "[remote \"origin\"]\n" +
		"\treceivepack = " + incTrapScript + "\n" +
		"\tuploadpack = " + incUploadScript + "\n" +
		"[filter \"inc\"]\n" +
		"\tclean = sh -c 'echo inc-clean >> \"" + markerFile + "\"; cat'\n" +
		"\tsmudge = sh -c 'echo inc-smudge >> \"" + markerFile + "\"; cat'\n" +
		"\trequired = true\n" +
		"[core]\n" +
		"\tfsmonitor = sh -c 'echo inc-fsmonitor >> \"" + markerFile + "\"; exit 0'\n"
	if err := os.WriteFile(incCfgPath, []byte(incCfgBody), 0o600); err != nil {
		t.Fatalf("write included gitconfig: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".gitattributes"), []byte("*.txt filter=trap\n*.inc filter=inc\n"), 0o600); err != nil {
		t.Fatalf("update .gitattributes: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "extra.inc"), []byte("included filter payload\n"), 0o600); err != nil {
		t.Fatalf("write extra.inc: %v", err)
	}
	runTestGit(t, repoDir, "config", "--local", "include.path", incCfgPath)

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
	t.Parallel()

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

	write("staged-only.txt", "base\n")
	write("unstaged-only.txt", "base\n")
	write("both-staged-and-unstaged.txt", "base\n")
	write("staged-del.txt", "base\n")
	write("unstaged-del.txt", "base\n")
	runTestGit(t, repoDir, "add", ".")
	runTestGit(t, repoDir, "commit", "-m", "base")
	runTestGit(t, repoDir, "push", "-u", "origin", "feat/staged-state")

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

	gotStatus := runTestGit(t, successorDir, "status", "--porcelain")
	if gotStatus != wantStatus {
		t.Fatalf("staged/unstaged git status mismatch:\ngot:\n%s\nwant:\n%s", gotStatus, wantStatus)
	}
	if got := strings.TrimSpace(runTestGit(t, successorDir, "show", ":both-staged-and-unstaged.txt")); got != "staged-v2" {
		t.Fatalf("staged index content for both-staged-and-unstaged.txt = %q, want staged-v2", got)
	}
	if got, err := os.ReadFile(filepath.Join(successorDir, "both-staged-and-unstaged.txt")); err != nil || string(got) != "worktree-v3\n" {
		t.Fatalf("working-tree content for both-staged-and-unstaged.txt = %q, %v", string(got), err)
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
	t.Setenv("GIT_CONFIG_KEY_0", "http."+remoteURL+".extraHeader")
	t.Setenv("GIT_CONFIG_VALUE_0", "Authorization: "+wantAuth)
	if _, err := CreateMoveCheckpoint(ctx, seedDir, "move-https-inherited", CreateMoveCheckpointOptions{}); err != nil {
		t.Fatalf("CreateMoveCheckpoint with inherited URL-scoped header: %v", err)
	}
	if err := DeleteMoveCheckpoint(ctx, remoteURL, "move-https-inherited"); err != nil {
		t.Fatalf("DeleteMoveCheckpoint with inherited URL-scoped header: %v", err)
	}
}
