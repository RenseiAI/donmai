//go:build unix

// Package processgroup reads the members of one process group from the
// kernel. It starts no process, so the answer does not wait for a listing
// tool to be scheduled on a busy machine. Signal 0 is no substitute: some
// kernels refuse it for a group of zombies, which says nothing about its end.
package processgroup

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"time"
)

const (
	refusedSignalWait = 2 * time.Second
	refusedSignalStep = 10 * time.Millisecond
)

// State says what is left of a process group led by a child of this process.
type State struct {
	// Anchored: the leader is still this process's child and is not reaped,
	// so the group's number cannot have been reused.
	Anchored bool
	// LeaderRunning: the leader has not exited.
	LeaderRunning bool
	// WritersRunning: a member, the leader included, has not exited.
	WritersRunning bool
}

// member is one process of a group. A zombie has exited, with all its threads,
// and is not reaped.
type member struct {
	pid, ppid int
	zombie    bool
}

// Inspect reads the state of group. A group that cannot be read in full is an
// error, never an ended group.
func Inspect(group int) (State, error) {
	return inspect(group, os.Getpid(), readMembers)
}

// inspect reads the group again before it says that nothing runs. A read is
// not a snapshot of one moment: a member can start a child that the read
// misses and exit before its own turn. That child exists before the second
// read starts. This is strong evidence and no strict proof, because a group
// that keeps forking could slip through both reads.
func inspect(group, parent int, read func(group int) ([]member, error)) (State, error) {
	if group <= 1 {
		return State{}, fmt.Errorf("processgroup: refusing to inspect group %d", group)
	}
	var state State
	for range 2 {
		members, err := read(group)
		if err != nil {
			return State{}, fmt.Errorf("processgroup: read group %d: %w", group, err)
		}
		if state = stateOf(members, group, parent); state.WritersRunning {
			break
		}
	}
	return state, nil
}

// LeftBehind reports whether a group still runs although its leader has exited.
// A group that cannot be read counts as running.
func LeftBehind(group int) bool {
	state, err := Inspect(group)
	return err != nil || state.WritersRunning && !state.LeaderRunning
}

// Reused reports whether the number of a group that this process once started
// belongs to somebody else by now. The number stays reserved while the group
// has a member, so a leader that runs under it is either a child of this
// process or a stranger.
func Reused(group int) bool {
	state, err := Inspect(group)
	return err == nil && state.LeaderRunning && !state.Anchored
}

// Signal sends sig to the group that cmd leads, and to cmd alone if there is no
// such group. Do not look the group up first: Getpgid fails once the leader has
// exited, while its helpers still run in the group.
func Signal(cmd *exec.Cmd, sig syscall.Signal) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 1 {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
		_ = cmd.Process.Signal(sig)
	}
}

// Check reports whether process groups can be read here, before a caller
// starts a process whose end it must prove.
func Check() error {
	members, err := readMembers(syscall.Getpgrp())
	if err != nil {
		return fmt.Errorf("processgroup: read own group: %w", err)
	}
	if !slices.ContainsFunc(members, func(m member) bool { return m.pid == os.Getpid() }) {
		return errors.New("processgroup: own group does not list this process")
	}
	return nil
}

// EndsAfterRefusedSignal reports whether a group that refused a signal ends by
// itself. macOS refuses signals to a process that is exiting, and on a busy
// machine still lists it as running for some hundred milliseconds. The refusal
// alone proves nothing: a group that keeps running, or cannot be read, has not
// ended.
func EndsAfterRefusedSignal(running func() (bool, error)) (bool, error) {
	for start := time.Now(); ; time.Sleep(refusedSignalStep) {
		if still, err := running(); err != nil || !still {
			return err == nil, err
		}
		if time.Since(start) >= refusedSignalWait {
			return false, nil
		}
	}
}

func stateOf(members []member, group, parent int) State {
	var state State
	for _, m := range members {
		if m.pid == group {
			state.Anchored = m.ppid == parent
			state.LeaderRunning = !m.zombie
		}
		state.WritersRunning = state.WritersRunning || !m.zombie
	}
	return state
}
