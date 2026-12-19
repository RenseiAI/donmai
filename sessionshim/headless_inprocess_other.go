//go:build !darwin && !linux

package sessionshim

import "syscall"

func currentProcessGroup() int { return 0 }

func lookupProcessGroup(int) (int, bool) { return 0, false }

func signalProcessGroup(int, syscall.Signal) error { return ErrShimUnsupported }
