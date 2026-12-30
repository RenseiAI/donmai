//go:build unix

package codesurvival

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// Git transport helpers inherit the output pipe. Stop them with the leader
// so cancellation can drain CombinedOutput and release the workarea.
func isolateGit(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
