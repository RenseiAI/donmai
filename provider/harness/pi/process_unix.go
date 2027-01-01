//go:build unix

package pi

import (
	"os/exec"
	"syscall"

	"github.com/RenseiAI/donmai/internal/processgroup"
)

// configureProcessGroup places the child in its own process group so
// signalProcessGroup can signal every descendant atomically — pi may fork
// helper processes that inherit stdout, keeping the pipe open after the leader
// exits.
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
