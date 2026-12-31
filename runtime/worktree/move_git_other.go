//go:build !unix

package worktree

import "os/exec"

func configureMoveGitCancellation(_ *exec.Cmd) {}
