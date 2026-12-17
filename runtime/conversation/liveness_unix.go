//go:build unix

package conversation

import (
	"errors"
	"syscall"
)

// ProcessGone reports whether pid is proven not to exist. A zero pid, a
// live process, or a process this user may not signal is never proof.
func ProcessGone(pid int) bool {
	if pid <= 0 {
		return false
	}
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
