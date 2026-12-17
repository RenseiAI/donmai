//go:build !unix

package conversation

// ProcessGone never proves a process gone on a platform without a cheap
// existence probe, so an unended session there refuses resume.
func ProcessGone(int) bool { return false }
