//go:build unix

package claude

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/processgroup"
)

const (
	modelVersionGroupGrace   = 250 * time.Millisecond
	modelVersionGroupMaxWait = 2 * time.Second
	modelVersionObserveStep  = 10 * time.Millisecond
)

// ownedGroup is how a probe reads and signals its process group.
type ownedGroup struct {
	check   func() error
	inspect func(group int) (processgroup.State, error)
	signal  func(pid int, sig syscall.Signal) error
}

// runOwnedModelVersionProbe is the only waiter. A started child is kept
// unreaped through every group inspection and signal, pinning its PID against
// reuse. The group's writers must be observed quiet before the private home
// can be removed; an uncertain result is an error with quiescent=false.
func runOwnedModelVersionProbe(ctx context.Context, cmd *exec.Cmd) (quiescent bool, runErr error) {
	return runOwnedProbe(ctx, cmd, ownedGroup{processgroup.Check, processgroup.Inspect, syscall.Kill})
}

func runOwnedProbe(ctx context.Context, cmd *exec.Cmd, owned ownedGroup) (quiescent bool, runErr error) {
	if err := owned.check(); err != nil {
		// No probe process was started, so the CLI was never asked.
		return true, fmt.Errorf("%w: inspect support for owned version probe: %w", agent.ErrProbeUnfinished, err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return true, err // no probe process was started
	}
	group := cmd.Process.Pid
	tick := time.NewTicker(modelVersionObserveStep)
	defer tick.Stop()
	var observationErr error
observe:
	for {
		state, err := owned.inspect(group)
		if err != nil {
			observationErr = err
			break
		}
		if !state.Anchored {
			observationErr = errors.New("version probe lost its unreaped child anchor")
			break
		}
		if !state.LeaderRunning {
			break
		}
		select {
		case <-ctx.Done():
			break observe
		case <-tick.C:
		}
	}
	stopErr := stopModelVersionGroup(group, owned)
	// No group operation follows Wait, including on inspection failure.
	waitErr := cmd.Wait()
	if observationErr != nil || stopErr != nil {
		return false, errors.Join(observationErr, stopErr, waitErr)
	}
	if errors.Is(waitErr, exec.ErrWaitDelay) {
		return false, waitErr // inherited pipes may still have writers
	}
	return true, waitErr
}

func stopModelVersionGroup(group int, owned ownedGroup) error {
	selfGroup, err := syscall.Getpgid(os.Getpid())
	if err != nil || group <= 1 || group == selfGroup {
		return errors.New("refusing unsafe version probe process group")
	}
	inspect := func() (bool, error) {
		state, err := owned.inspect(group)
		if err != nil {
			return false, err
		}
		if !state.Anchored {
			return false, errors.New("version probe lost its unreaped child anchor")
		}
		return state.WritersRunning, nil
	}
	running, err := inspect()
	if err != nil || !running {
		return err
	}
	send := func(sig syscall.Signal) error {
		if err := owned.signal(-group, sig); err != nil {
			ended, inspectErr := processgroup.EndsAfterRefusedSignal(inspect)
			if ended {
				return nil
			}
			return errors.Join(fmt.Errorf("signal owned version probe group: %w", err), inspectErr)
		}
		return nil
	}
	if err := send(syscall.SIGTERM); err != nil {
		return err
	}
	limit := time.NewTimer(modelVersionGroupGrace)
	defer limit.Stop()
	tick := time.NewTicker(modelVersionObserveStep)
	defer tick.Stop()
	// On a busy machine this loop can run long after its limits. The group is
	// given up only after its SIGKILL and one more look at it.
	killed, expired := false, false
	for {
		running, err := inspect()
		if err != nil || !running {
			return err
		}
		if expired {
			return errors.New("owned version probe group did not quiesce")
		}
		select {
		case <-limit.C:
			if killed {
				expired = true
				continue
			}
			if err := send(syscall.SIGKILL); err != nil {
				return err
			}
			killed = true
			limit.Reset(modelVersionGroupMaxWait - modelVersionGroupGrace)
		case <-tick.C:
		}
	}
}
