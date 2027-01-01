//go:build unix

package opencode

import (
	"os/exec"
	"syscall"

	"github.com/RenseiAI/donmai/internal/processgroup"
)

// configureProcessGroup places the child process in its own process
// group via Setpgid. This lets signalProcessGroup signal every
// descendant atomically — required because opencode may fork helper
// processes that inherit stdout, keeping the pipe open after the
// leader exits.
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
