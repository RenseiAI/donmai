//go:build !unix

package activityrelay

import "os"

// ownedByCurrentUserOS falls back to true on platforms without POSIX UID
// metadata; symlink and directory checks still apply via os.Lstat.
func ownedByCurrentUserOS(os.FileInfo) bool { return true }
