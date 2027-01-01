//go:build !unix

package processgroup

// LeftBehind knows no process groups on this platform.
func LeftBehind(int) bool { return false }

// Reused knows no process groups on this platform.
func Reused(int) bool { return false }
