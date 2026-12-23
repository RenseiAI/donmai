//go:build !windows && !darwin && !linux

package codex

import (
	"time"

	"github.com/RenseiAI/donmai/internal/processgroup"
)

// Portable fallback observes the unreaped child, never calling Wait itself.
func observeOwnedProcessExit(pid int) error {
	for {
		state, err := processgroup.Inspect(pid)
		if err != nil {
			return err
		}
		if !state.Anchored || !state.LeaderRunning {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
}
