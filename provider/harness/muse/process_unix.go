//go:build unix

package muse

import (
	"os/exec"
	"syscall"

	"github.com/RenseiAI/donmai/internal/processgroup"
)

// configureProcessGroup places the serve child in its own process
// group via Setpgid, so Stop can signal every descendant atomically.
// Borrowed from provider/harness/clijsonl (same shape, same reason:
// the host may fork helpers that inherit stdio).
func configureProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// signalProcessGroup sends sig to the child and to every helper in its group.
func signalProcessGroup(cmd *exec.Cmd, sig syscall.Signal) {
	processgroup.Signal(cmd, sig)
}
