//go:build unix

package runner

import (
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runtime/state"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

func TestRunnerOnHarnessProcessGroupHookReceivesSpawnedPGID(t *testing.T) {
	t.Parallel()

	//nolint:gosec // G204: fixed test-only argv
	cmd := exec.Command("/bin/sleep", "600")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	wantPGID := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-wantPGID, syscall.SIGKILL)
		_ = cmd.Wait()
	})

	dir := t.TempDir()
	wm, err := worktree.NewManager(worktree.Options{ParentDir: dir})
	if err != nil {
		t.Fatalf("worktree.NewManager: %v", err)
	}
	poster, err := result.NewPoster(result.Options{PlatformURL: "http://127.0.0.1:1", WorkerID: "w1", AuthToken: "t1"})
	if err != nil {
		t.Fatalf("result.NewPoster: %v", err)
	}

	var (
		mu  sync.Mutex
		got []int
	)
	r, err := New(Options{
		Registry:        NewRegistry(),
		WorktreeManager: wm,
		Poster:          poster,
		OnHarnessProcessGroup: func(pgid int) {
			mu.Lock()
			got = append(got, pgid)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}

	statePath := filepath.Join(dir, "state.json")
	if err := r.store.Write(statePath, &state.State{SessionID: "sess-pgid"}); err != nil {
		t.Fatalf("seed state: %v", err)
	}
	r.recordSessionProcessGroup(statePath, "sess-pgid", cmd.Process.Pid, dir)

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != wantPGID {
		t.Fatalf("OnHarnessProcessGroup got %v, want [%d]", got, wantPGID)
	}
}
