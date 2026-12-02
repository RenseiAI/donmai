//go:build unix

package antigravity

import (
	"os/exec"
	"syscall"
)

// configureUsageProcess starts the usage read in its own process group and
// makes cancellation kill the whole group, so a process the program starts
// cannot outlive the read's deadline.
func configureUsageProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
