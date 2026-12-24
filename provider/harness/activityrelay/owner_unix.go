//go:build unix

package activityrelay

import (
	"os"
	"syscall"
)

// ownedByCurrentUserOS reports whether info is owned by the current process's
// effective user ID.
func ownedByCurrentUserOS(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return int(st.Uid) == os.Getuid()
}
