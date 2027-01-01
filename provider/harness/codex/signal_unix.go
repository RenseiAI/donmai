//go:build !windows

package codex

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/internal/processgroup"
)

func syscallSIGTERM() os.Signal { return syscall.SIGTERM }

func configureOwnedProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// ownedProcess is the sole waiter and signal authority for this child. Keeping
// the direct child unreaped reserves its PID, even when the launcher exits
// before its descendants. No group operation is permitted after Wait.
// stopResult is published before callbacks, including on inspection failure.
type ownedProcess struct {
	cmd     *exec.Cmd
	request chan struct{}
	grace   atomic.Int64 // shortest requested grace; MaxInt64 means no request
	stopped chan struct{}
	// clock holds the clock of a session move. It replaces every grace below.
	clock movebudget.Clock
	// Optional per-owner test observation, set before wait starts. It does not
	// grant signal authority to the observer.
	graceStarted chan struct{}
	stopErr      error
}

func newOwnedProcess(cmd *exec.Cmd) *ownedProcess {
	p := &ownedProcess{cmd: cmd, request: make(chan struct{}, 1), stopped: make(chan struct{})}
	p.grace.Store(math.MaxInt64)
	return p
}

func (p *ownedProcess) stop(grace time.Duration) error {
	if grace < 0 {
		grace = 0
	}
	for {
		previous := p.grace.Load()
		if int64(grace) >= previous {
			break
		}
		if p.grace.CompareAndSwap(previous, int64(grace)) {
			// The channel is only a wakeup. A full channel never loses the
			// stricter grace, which lives in the atomic minimum above.
			select {
			case p.request <- struct{}{}:
			default:
			}
			break
		}
	}
	<-p.stopped
	return p.stopErr
}

func (p *ownedProcess) wait() error {
	exited := make(chan error, 1)
	go func() { exited <- observeOwnedProcessExit(p.cmd.Process.Pid) }()
	grace := ownedProcessGrace
	observed := false
	select {
	case <-p.request:
		grace = time.Duration(p.grace.Load())
	case err := <-exited:
		observed = true
		if err != nil {
			p.stopErr = fmt.Errorf("observe owned Codex exit: %w", err)
		}
	}
	if p.stopErr == nil {
		p.stopErr = stopOwnedProcessGroupWithUpdates(p.cmd, grace, p.request, func() time.Duration {
			return time.Duration(p.grace.Load())
		}, &p.clock, p.graceStarted, processgroup.Inspect, syscall.Kill)
	}
	// On failure there is no quiescence proof. Return the error promptly and
	// retain the home; the sole waiter still reaps the child when it exits.
	if p.stopErr != nil {
		close(p.stopped)
	}
	// Join the non-reaping observer too, so it cannot attach to a reused PID.
	if !observed {
		<-exited
	}
	err := p.cmd.Wait()
	if p.stopErr == nil {
		close(p.stopped)
	}
	return err
}

// The syscall seams exercise disappearance and refused signals without ever
// targeting a foreign host process. They are local to this lifecycle operation.
func stopOwnedProcessGroup(cmd *exec.Cmd, grace time.Duration,
	inspect func(int) (processgroup.State, error), signal func(int, syscall.Signal) error,
) error {
	return stopOwnedProcessGroupWithUpdates(cmd, grace, nil, nil, nil, nil, inspect, signal)
}

func stopOwnedProcessGroupWithUpdates(cmd *exec.Cmd, grace time.Duration, updates <-chan struct{}, shortestGrace func() time.Duration, clock *movebudget.Clock, graceStarted chan<- struct{},
	inspect func(int) (processgroup.State, error), signal func(int, syscall.Signal) error,
) error {
	if cmd.Process == nil || cmd.ProcessState != nil || cmd.SysProcAttr == nil ||
		!cmd.SysProcAttr.Setpgid || cmd.SysProcAttr.Pgid != 0 || cmd.Process.Pid <= 0 {
		return errors.New("refusing to signal a process group without an unreaped owned leader")
	}
	group := cmd.Process.Pid
	state := func() (bool, error) {
		s, err := inspect(group)
		if err != nil {
			return false, fmt.Errorf("inspect owned Codex writers: %w", err)
		}
		if !s.Anchored {
			return false, errors.New("owned Codex process group lost its unreaped leader")
		}
		return s.WritersRunning, nil
	}
	send := func(sig syscall.Signal) error {
		if err := signal(-group, sig); err != nil {
			// Some kernels refuse signals to an exiting or zombie-only group. Errno
			// alone proves neither death nor ownership; inspect the still-pinned group.
			ended, inspectErr := processgroup.EndsAfterRefusedSignal(state)
			if ended {
				return nil
			}
			return errors.Join(fmt.Errorf("signal owned Codex process group: %w", err), inspectErr)
		}
		return nil
	}
	running, err := state()
	if err != nil || !running {
		return err
	}
	if clock.Term(group) {
		if err := send(syscall.SIGTERM); err != nil {
			return err
		}
	}
	graceStart := time.Now()
	if graceStarted != nil {
		close(graceStarted)
	}
	killed := false
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		running, err := state()
		if err != nil || !running {
			return err
		}
		limit := grace
		if shortestGrace != nil {
			if requested := shortestGrace(); requested < limit {
				limit = requested
			}
		}
		due := time.Since(graceStart) >= limit
		// In a move nothing shortens or outlasts the grace of the move.
		if left, moving := clock.Left(); moving {
			due = left == 0
		}
		if !killed && due {
			clock.RecordKill()
			if err := send(syscall.SIGKILL); err != nil {
				return err
			}
			killed = true
			continue
		}
		select {
		case <-updates:
		case <-tick.C:
		}
	}
}
