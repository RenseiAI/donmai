//go:build unix

package clijsonl

import (
	"os/exec"
	"syscall"

	"github.com/RenseiAI/donmai/internal/processgroup"
)

// configureProcessGroup places the child process in its own process
// group via Setpgid. This lets signalProcessGroup signal every
// descendant atomically — required because the claude CLI may fork
// helper processes (shell wrappers, MCP servers' children) that
// inherit stdout, keeping the pipe open even after the leader exits.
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
