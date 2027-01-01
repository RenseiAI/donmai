package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/RenseiAI/donmai/agent"
)

type daemonMoveHeadlessHandle struct {
	events      chan agent.Event
	interrupted atomic.Bool
	stopped     atomic.Bool
}

func (h *daemonMoveHeadlessHandle) SessionID() string                    { return "daemon-hl-move" }
func (h *daemonMoveHeadlessHandle) Events() <-chan agent.Event           { return h.events }
func (h *daemonMoveHeadlessHandle) Inject(context.Context, string) error { return nil }
func (h *daemonMoveHeadlessHandle) Interrupt(context.Context) error {
	h.interrupted.Store(true)
	return nil
}

func (h *daemonMoveHeadlessHandle) Stop(context.Context) error {
	h.stopped.Store(true)
	return nil
}

func runMoveTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...) //nolint:gosec // test helper invokes git with deterministic fixture arguments
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Donmai Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Donmai Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v (dir=%s): %v\n%s", args, dir, err, string(out))
	}
	return string(out)
}

type moveWorkareaFixture struct {
	bareRemote        string
	workareaRoot      string
	repoDir           string
	branch            string
	baseHead          string
	predecessorStatus string
}

func setupMoveWorkareaFixture(t *testing.T) moveWorkareaFixture {
	t.Helper()
	bareRemote := filepath.Join(t.TempDir(), "bare-remote.git")
	runMoveTestGit(t, "", "init", "--bare", bareRemote)

	workareaRoot := t.TempDir()
	repoDir := filepath.Join(workareaRoot, "app")
	runMoveTestGit(t, "", "clone", bareRemote, repoDir)
	const branch = "feat/move-integration"
	runMoveTestGit(t, repoDir, "checkout", "-b", branch)

	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	write(filepath.Join(repoDir, ".gitignore"), "*.log\n")
	write(filepath.Join(repoDir, "tracked.go"), "package app\n\nconst Version = 1\n")
	write(filepath.Join(repoDir, "remove.txt"), "delete me\n")
	runMoveTestGit(t, repoDir, "add", ".gitignore", "tracked.go", "remove.txt")
	runMoveTestGit(t, repoDir, "commit", "-m", "base work commit")
	runMoveTestGit(t, repoDir, "push", "-u", "origin", branch)

	baseHead := strings.TrimSpace(runMoveTestGit(t, repoDir, "rev-parse", "HEAD"))

	// Uncommitted working-tree state:
	// - 1 modified tracked file (tracked.go)
	// - 1 deleted tracked file (remove.txt)
	// - 1 untracked non-ignored file (new_feature.go)
	// - 1 .gitignore'd file (debug.log)
	// - 1 outside-repo file (outside.txt)
	write(filepath.Join(repoDir, "tracked.go"), "package app\n\nconst Version = 2\n")
	if err := os.Remove(filepath.Join(repoDir, "remove.txt")); err != nil {
		t.Fatalf("remove tracked file: %v", err)
	}
	write(filepath.Join(repoDir, "new_feature.go"), "package app\n\nfunc NewFeature() {}\n")
	write(filepath.Join(repoDir, "debug.log"), "ignored debug output\n")
	write(filepath.Join(workareaRoot, "outside.txt"), "file outside git repo\n")

	status := runMoveTestGit(t, repoDir, "status", "--porcelain")
	return moveWorkareaFixture{
		bareRemote:        bareRemote,
		workareaRoot:      workareaRoot,
		repoDir:           repoDir,
		branch:            branch,
		baseHead:          baseHead,
		predecessorStatus: status,
	}
}
