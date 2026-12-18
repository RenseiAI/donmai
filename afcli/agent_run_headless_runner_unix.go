//go:build darwin || linux

package afcli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

// headlessRunner is the sessionshim.RunnerProcess a headless supervisor owns:
// the `agent run` worker re-executed as a child in its own process group.
type headlessRunner struct {
	cmd   *exec.Cmd
	pgid  int
	grace time.Duration
	done  chan struct{}

	mu     sync.Mutex
	exit   sessionshim.RunnerExit
	exitOK bool
}

var _ sessionshim.RunnerProcess = (*headlessRunner)(nil)

// startHeadlessRunner starts exe with args and env as the run's process group
// leader. stdin is the null device; stdout and stderr are this process's own,
// which the launching daemon pointed at the session's log file.
func startHeadlessRunner(exe string, args, env []string, grace time.Duration) (*headlessRunner, error) {
	cmd := exec.Command(exe, args...) //nolint:gosec // G204: re-executes this same binary with the arguments it was launched with
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("session shim: start the headless runner: %w", err)
	}
	r := &headlessRunner{cmd: cmd, pgid: cmd.Process.Pid, grace: grace, done: make(chan struct{})}
	go r.wait()
	return r, nil
}

func (r *headlessRunner) wait() {
	err := r.cmd.Wait()
	exit, ok := runnerExitFromWait(err)
	r.mu.Lock()
	r.exit, r.exitOK = exit, ok
	r.mu.Unlock()
	close(r.done)
}

// runnerExitFromWait maps exec.Cmd.Wait's result onto a RunnerExit. The
// second value is false when the wait failed for a reason other than the
// process's own exit, which leaves the observation unauthoritative.
func runnerExitFromWait(err error) (sessionshim.RunnerExit, bool) {
	if err == nil {
		return sessionshim.RunnerExit{}, true
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return sessionshim.RunnerExit{ExitCode: 1}, false
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if ok && status.Signaled() {
		return sessionshim.RunnerExit{
			ExitCode: 128 + uint64(status.Signal()), //nolint:gosec // G115: signal numbers are small and positive
			Signal:   status.Signal().String(),
		}, true
	}
	code := exitErr.ExitCode()
	if code < 0 {
		return sessionshim.RunnerExit{ExitCode: 1}, false
	}
	return sessionshim.RunnerExit{ExitCode: uint64(code)}, true
}

func (r *headlessRunner) PID() int { return r.cmd.Process.Pid }

func (r *headlessRunner) Done() <-chan struct{} { return r.done }

func (r *headlessRunner) Exit() (sessionshim.RunnerExit, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.exit, r.exitOK
}

// Stop is the bounded SIGTERM, grace, SIGKILL teardown of the runner's process
// group. It never signals the supervisor's own group.
func (r *headlessRunner) Stop(ctx context.Context) error {
	if r.pgid == syscall.Getpgrp() {
		return errors.New("session shim: refusing to signal the supervisor's own process group")
	}
	_ = syscall.Kill(-r.pgid, syscall.SIGTERM)
	grace := time.NewTimer(r.grace)
	defer grace.Stop()
	select {
	case <-r.done:
		return nil
	case <-grace.C:
	case <-ctx.Done():
	}
	_ = syscall.Kill(-r.pgid, syscall.SIGKILL)
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("session shim: headless runner group %d outlived its stop: %w", r.pgid, ctx.Err())
	}
}

// HarnessGroupsReaped proves the runner's process group has no member left.
// A harness the runner moved into a group of its own is outside this proof;
// the runner waits its harnesses before it exits, and an unproved group is
// reported unproved, never assumed gone.
func (r *headlessRunner) HarnessGroupsReaped() (bool, error) {
	select {
	case <-r.done:
	default:
		return false, nil
	}
	return sessionshim.ProcessGroupGone(r.pgid)
}
