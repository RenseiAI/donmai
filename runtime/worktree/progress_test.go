package worktree_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

func installFakeGitBinary(t *testing.T, script string) string {
	t.Helper()
	binDir := t.TempDir()
	gitPath := filepath.Join(binDir, "git")
	if err := os.WriteFile(gitPath, []byte(script), 0o700); err != nil { //nolint:gosec // test helper executable
		t.Fatalf("write fake git: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return gitPath
}

func TestWorktreeProgressObserverWithFakeGitBinary(t *testing.T) {
	argvFile := filepath.Join(t.TempDir(), "git-argv.txt")
	installFakeGitBinary(t, `#!/bin/sh
if [ "$1" = "clone" ]; then
  printf '%s\n' "$@" > "$FAKE_GIT_ARGV"
  for last; do :; done
  echo "Cloning into '$last'..." >&2
  sleep 0.03
  printf 'Receiving objects:  50%% (50/100), 1.00 MiB\r' >&2
  sleep 0.03
  printf 'Receiving objects: 100%% (100/100), 2.00 MiB, done.\n' >&2
  mkdir -p "$last/.git"
  exit 0
fi
exit 0
`)
	t.Setenv("FAKE_GIT_ARGV", argvFile)

	var (
		mu     sync.Mutex
		events []worktree.ProgressEvent
	)
	m, err := worktree.NewManager(worktree.Options{
		ParentDir: t.TempDir(),
		ProgressObserver: func(ev worktree.ProgressEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	_, err = m.Provision(context.Background(), worktree.ProvisionSpec{
		SessionID: "sess-real-progress",
		RepoURL:   "https://example.com/org/repo.git",
		Branch:    "main",
		Strategy:  worktree.StrategyClone,
	})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}

	argvBytes, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("read fake git argv: %v", err)
	}
	argv := strings.Split(strings.TrimSpace(string(argvBytes)), "\n")
	if !slices.Contains(argv, "--progress") {
		t.Fatalf("fake git argv = %v, want --progress passed when ProgressObserver is set", argv)
	}

	mu.Lock()
	defer mu.Unlock()
	totalBytes := 0
	sawReceiving := false
	for _, ev := range events {
		if ev.Phase != worktree.ProgressPhaseClone {
			t.Fatalf("unexpected phase %q, want %q", ev.Phase, worktree.ProgressPhaseClone)
		}
		totalBytes += ev.BytesDelta
		if strings.Contains(ev.Detail, "Receiving objects:") {
			sawReceiving = true
		}
	}
	if totalBytes == 0 {
		t.Fatalf("observed 0 progress bytes from fake git, events=%+v", events)
	}
	if !sawReceiving {
		t.Fatalf("did not observe git progress detail line, events=%+v", events)
	}
}

func TestWorktreeProgressObserverDoesNotEmitBytesWhenGitHangs(t *testing.T) {
	installFakeGitBinary(t, `#!/bin/sh
# Block silently with zero stdout/stderr output until killed by ctx timeout.
exec sleep 600
`)

	var (
		mu         sync.Mutex
		byteEvents int
		startEvent int
	)
	ctx, pass := testlimit.Deadline(context.Background())
	defer pass()
	m, err := worktree.NewManager(worktree.Options{
		ParentDir: t.TempDir(),
		ProgressObserver: func(ev worktree.ProgressEvent) {
			mu.Lock()
			if ev.BytesDelta > 0 {
				byteEvents++
			} else {
				startEvent++
				time.AfterFunc(200*time.Millisecond, pass) // time for bytes to be reported
			}
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	_, err = m.Provision(ctx, worktree.ProvisionSpec{
		SessionID: "sess-hung-clone",
		RepoURL:   "https://example.com/org/repo.git",
		Strategy:  worktree.StrategyClone,
	})
	if err == nil {
		t.Fatal("Provision succeeded for hung git binary, want context timeout error")
	}

	mu.Lock()
	defer mu.Unlock()
	if startEvent != 1 {
		t.Fatalf("start events = %d, want 1", startEvent)
	}
	if byteEvents != 0 {
		t.Fatalf("byte progress events = %d during silent hung git, want 0 (no blind heartbeat)", byteEvents)
	}
}

func TestWorktreeNilProgressObserverOmitsProgressFlag(t *testing.T) {
	t.Parallel()

	var captured []string
	m, err := worktree.NewManager(worktree.Options{
		ParentDir: t.TempDir(),
		CommandRunner: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			captured = append([]string(nil), args...)
			dst := args[len(args)-1]
			_ = os.MkdirAll(dst, 0o750)
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if _, err := m.Provision(context.Background(), worktree.ProvisionSpec{
		SessionID: "sess-no-observer",
		RepoURL:   "https://example.com/org/repo.git",
		Strategy:  worktree.StrategyClone,
	}); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if slices.Contains(captured, "--progress") {
		t.Fatalf("args = %v, want --progress omitted when ProgressObserver is nil", captured)
	}
}

func TestWorktreeProgressObserverDropsNonProgressStderrLines(t *testing.T) {
	installFakeGitBinary(t, `#!/bin/sh
if [ "$1" = "clone" ]; then
  for last; do :; done
  echo "Authorization: Bearer ghp_EXAMPLE_SECRET_67890" >&2
  mkdir -p "$last/.git"
  exit 0
fi
exit 0
`)

	var (
		mu         sync.Mutex
		totalBytes int
		details    []string
	)
	m, err := worktree.NewManager(worktree.Options{
		ParentDir: t.TempDir(),
		ProgressObserver: func(ev worktree.ProgressEvent) {
			mu.Lock()
			totalBytes += ev.BytesDelta
			details = append(details, ev.Detail)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if _, err := m.Provision(context.Background(), worktree.ProvisionSpec{
		SessionID: "sess-git-secret-stderr",
		RepoURL:   "https://example.com/org/repo.git",
		Strategy:  worktree.StrategyClone,
	}); err != nil {
		t.Fatalf("Provision: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if totalBytes == 0 {
		t.Fatal("totalBytes = 0, want real stderr bytes counted")
	}
	for _, d := range details {
		if strings.Contains(d, "Bearer") || strings.Contains(d, "ghp_EXAMPLE_SECRET_67890") {
			t.Fatalf("ProgressEvent.Detail leaked arbitrary stderr line: %q", d)
		}
	}
}

func TestWorktreeProgressObserverResumeWorkspaceFetchAndCheckout(t *testing.T) {
	t.Parallel()
	fix := newResumeBranchFixture(t)

	var (
		mu     sync.Mutex
		phases = map[string]bool{}
	)
	mgr, err := worktree.NewManager(worktree.Options{
		ParentDir:  t.TempDir(),
		RetryDelay: time.Millisecond,
		ProgressObserver: func(ev worktree.ProgressEvent) {
			mu.Lock()
			phases[ev.Phase] = true
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	wpath, err := mgr.Provision(context.Background(), worktree.ProvisionSpec{
		SessionID: "sess-resume-progress",
		RepoURL:   fix.origin,
		Strategy:  worktree.StrategyClone,
		ResumeWorkspace: &worktree.ResumeWorkspaceSpec{
			PredecessorBranch: fix.pushedBranch,
		},
	})
	if err != nil {
		t.Fatalf("Provision resumed workspace: %v", err)
	}
	if head := runGitFixture(t, wpath, "rev-parse", "HEAD"); head != fix.pushedTipSHA {
		t.Fatalf("HEAD = %s, want %s", head, fix.pushedTipSHA)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, want := range []string{
		worktree.ProgressPhaseClone,
		worktree.ProgressPhaseFetch,
		worktree.ProgressPhaseCheckout,
	} {
		if !phases[want] {
			t.Fatalf("observed resume phases = %v, missing %q", phases, want)
		}
	}
}
