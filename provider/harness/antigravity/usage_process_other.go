//go:build !unix

package antigravity

import "os/exec"

// configureUsageProcess leaves the default: where process groups do not
// exist, the deadline kills the program itself.
func configureUsageProcess(*exec.Cmd) {}
