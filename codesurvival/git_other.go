//go:build !unix

package codesurvival

import "os/exec"

func isolateGit(*exec.Cmd) {}
