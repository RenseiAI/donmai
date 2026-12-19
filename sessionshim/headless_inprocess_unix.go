//go:build darwin || linux

package sessionshim

import "syscall"

func currentProcessGroup() int {
	return syscall.Getpgrp()
}

func lookupProcessGroup(pid int) (int, bool) {
	pgid, err := syscall.Getpgid(pid)
	if err != nil || pgid <= 1 {
		return 0, false
	}
	return pgid, true
}

func signalProcessGroup(pgid int, sig syscall.Signal) error {
	return syscall.Kill(-pgid, sig)
}
