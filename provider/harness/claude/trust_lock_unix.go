//go:build darwin || linux

package claude

import (
	"errors"
	"os"
	"syscall"
)

// tryTrustFileLock takes the kernel lock on the file at path without
// waiting. It returns errTrustLockBusy while another holder has it. The
// kernel drops the lock when its holder dies.
func tryTrustFileLock(path string) (unlock func(), err error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // harness-owned lock file beside the trust record
	if err != nil {
		return nil, err
	}
	fd := int(file.Fd()) //nolint:gosec // Flock requires int; OS file descriptors are int-sized
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
			return nil, errTrustLockBusy
		}
		return nil, err
	}
	return func() {
		_ = syscall.Flock(fd, syscall.LOCK_UN)
		_ = file.Close()
	}, nil
}
