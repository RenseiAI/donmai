//go:build unix

package muse

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/internal/movetest"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

// withProcess gives h a real process.
func withProcess(t *testing.T, h *Handle, dir, program string) *Handle {
	cmd := movetest.Command(dir, program)
	configureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h.cmd, h.exited = cmd, make(chan struct{})
	go h.watchExit()
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return h
}

func TestMoveClock(t *testing.T) {
	t.Parallel()
	movetest.Adapter{Own: stopGracePeriod, Sweeps: true, Start: func(t *testing.T, s movetest.Session) func(context.Context) error {
		h, _ := spawnHanging(s.Run, t)
		withProcess(t, h, s.Dir, s.Program)
		s.Spawned(h.cmd.Process.Pid)
		return h.Stop
	}}.Check(t)
}

// The leader can exit while its helper still saves. An ordinary stop kills the
// helper at once. In a move the shim gives it the rest of the grace.
func TestMoveLeavesHelpersToShim(t *testing.T) {
	t.Parallel()
	for _, moving := range []bool{true, false} {
		dir := t.TempDir()
		saved := func(name string) bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
		h, _ := spawnHanging(context.WithoutCancel(t.Context()), t)
		withProcess(t, h, dir, `(trap '' TERM; touch ready; sleep 2; touch saved) </dev/null >/dev/null 2>&1 & trap 'exit 0' TERM; while :; do sleep 0.05; done`)
		for deadline := time.Now().Add(testlimit.Hang); !saved("ready"); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the helper did not start")
			}
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if moving {
			ctx, _ = movebudget.WithExit(ctx, new(int64(30_000)), 0)
		}
		if err := h.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(5 * time.Second); !saved("saved") && time.Now().Before(deadline); {
			time.Sleep(50 * time.Millisecond)
		}
		if saved("saved") != moving {
			t.Fatalf("moving %v, helper saved %v", moving, saved("saved"))
		}
	}
}
