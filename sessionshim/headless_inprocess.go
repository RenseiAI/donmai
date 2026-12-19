package sessionshim

import (
	"context"
	"os"
	"sync"
	"syscall"
	"time"
)

// defaultInProcessStopGrace bounds how long InProcessRunner.Stop waits after
// cancelling the run context and sending SIGTERM to registered harness process
// groups before escalating to SIGKILL. Matches ptycli/clijsonl's grace window.
const defaultInProcessStopGrace = 5 * time.Second

// InProcessRunnerOption configures NewInProcessRunner.
type InProcessRunnerOption func(*InProcessRunner)

// WithStopGrace overrides the SIGTERM-to-SIGKILL escalation grace window.
// Non-positive values keep the default.
func WithStopGrace(d time.Duration) InProcessRunnerOption {
	return func(r *InProcessRunner) {
		if d > 0 {
			r.stopGrace = d
		}
	}
}

// InProcessRunner adapts an in-process runner run to RunnerProcess for
// headless shim ownership (where the worker process hosts the shim in process).
//
// PID() returns os.Getpid() as correlation only and is never used as a reap
// proof. Stop cancels the run context and runs a bounded SIGTERM→grace→SIGKILL
// teardown over every registered harness process group without ever signalling
// the caller's own process group. HarnessGroupsReaped checks ProcessGroupGone
// over every registered harness process group; when no harness group was
// registered, the run is considered reaped only after Done closes.
type InProcessRunner struct {
	cancel    context.CancelFunc
	stopGrace time.Duration
	done      chan struct{}
	doneOnce  sync.Once

	mu     sync.Mutex
	pgids  map[int]struct{}
	exit   RunnerExit
	exitOK bool

	// Injectable OS hooks for deterministic testing. Nil uses the real OS calls.
	selfPgrp func() int
	kill     func(int, syscall.Signal) error
	gone     func(int) (bool, error)
}

// NewInProcessRunner returns a RunnerProcess backed by an in-process runner.
// cancel ends the runner's context when Stop is invoked; it may be nil.
func NewInProcessRunner(cancel context.CancelFunc, opts ...InProcessRunnerOption) *InProcessRunner {
	r := &InProcessRunner{
		cancel:    cancel,
		stopGrace: defaultInProcessStopGrace,
		done:      make(chan struct{}),
		pgids:     make(map[int]struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

// PID returns this process's PID for correlation only.
func (r *InProcessRunner) PID() int { return os.Getpid() }

// Done closes when Finish is called to record runner completion.
func (r *InProcessRunner) Done() <-chan struct{} { return r.done }

// Exit reports the runner's terminal exit once Finish has been called.
func (r *InProcessRunner) Exit() (RunnerExit, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.exit, r.exitOK
}

// Finish records the runner's terminal exit and closes Done. Safe to call more
// than once; only the first call records the exit.
func (r *InProcessRunner) Finish(exit RunnerExit) {
	r.doneOnce.Do(func() {
		r.mu.Lock()
		r.exit = exit
		r.exitOK = true
		r.mu.Unlock()
		close(r.done)
	})
}

// RegisterHarnessPGID records a harness process group started by the runner.
// Invalid groups (<= 1) and this process's own process group are ignored so
// Stop and HarnessGroupsReaped can never target the shim's own group.
func (r *InProcessRunner) RegisterHarnessPGID(pgid int) {
	if pgid <= 1 || pgid == r.ownPgrp() {
		return
	}
	r.mu.Lock()
	r.pgids[pgid] = struct{}{}
	r.mu.Unlock()
}

// RegisterHarnessPID resolves pid's process group and registers it when valid
// and distinct from this process's own group.
func (r *InProcessRunner) RegisterHarnessPID(pid int) {
	if pid <= 0 {
		return
	}
	if pgid, ok := lookupProcessGroup(pid); ok {
		r.RegisterHarnessPGID(pgid)
	}
}

// Stop cancels the runner context and performs a bounded SIGTERM→grace→SIGKILL
// teardown over every registered harness process group, never signalling this
// process's own group. It waits until both Done is closed and every registered
// harness process group is gone (or ctx expires) so callers that inspect
// HarnessGroupsReaped immediately after Stop never race a reparented descendant
// still being reaped after SIGKILL.
func (r *InProcessRunner) Stop(ctx context.Context) error {
	if r.cancel != nil {
		r.cancel()
	}
	r.signalRegisteredGroups(syscall.SIGTERM)

	grace := r.stopGrace
	if grace <= 0 {
		grace = defaultInProcessStopGrace
	}
	if r.waitDoneAndGroupsGone(ctx, grace) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.signalRegisteredGroups(syscall.SIGKILL)
	return r.waitDoneAndGroupsGoneUntilCtx(ctx)
}

// HarnessGroupsReaped reports whether every registered harness process group is
// proved gone via ProcessGroupGone. When no harness group was registered, it
// reports true only after Done has closed.
func (r *InProcessRunner) HarnessGroupsReaped() (bool, error) {
	pgids := r.snapshotPGIDs()
	if len(pgids) == 0 {
		select {
		case <-r.done:
			return true, nil
		default:
			return false, nil
		}
	}
	for _, pgid := range pgids {
		gone, err := r.pgroupGone(pgid)
		if err != nil {
			return false, err
		}
		if !gone {
			return false, nil
		}
	}
	return true, nil
}

func (r *InProcessRunner) snapshotPGIDs() []int {
	own := r.ownPgrp()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pgids) == 0 {
		return nil
	}
	out := make([]int, 0, len(r.pgids))
	for pgid := range r.pgids {
		if pgid <= 1 || pgid == own {
			continue
		}
		out = append(out, pgid)
	}
	return out
}

func (r *InProcessRunner) signalRegisteredGroups(sig syscall.Signal) {
	own := r.ownPgrp()
	for _, pgid := range r.snapshotPGIDs() {
		if pgid <= 1 || pgid == own {
			continue
		}
		_ = r.killGroup(pgid, sig)
	}
}

func (r *InProcessRunner) isDone() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func (r *InProcessRunner) waitDoneAndGroupsGone(ctx context.Context, grace time.Duration) bool {
	if r.isDone() && r.allRegisteredGroupsGone() {
		return true
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	doneCh := r.done
	for {
		select {
		case <-doneCh:
			doneCh = nil
			if r.allRegisteredGroupsGone() {
				return true
			}
		case <-ctx.Done():
			return false
		case <-timer.C:
			return r.isDone() && r.allRegisteredGroupsGone()
		case <-ticker.C:
			if r.isDone() && r.allRegisteredGroupsGone() {
				return true
			}
		}
	}
}

func (r *InProcessRunner) waitDoneAndGroupsGoneUntilCtx(ctx context.Context) error {
	select {
	case <-r.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if r.allRegisteredGroupsGone() {
		return nil
	}
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if r.allRegisteredGroupsGone() {
				return nil
			}
			r.signalRegisteredGroups(syscall.SIGKILL)
		}
	}
}

func (r *InProcessRunner) allRegisteredGroupsGone() bool {
	pgids := r.snapshotPGIDs()
	for _, pgid := range pgids {
		gone, err := r.pgroupGone(pgid)
		if err != nil || !gone {
			return false
		}
	}
	return true
}

func (r *InProcessRunner) ownPgrp() int {
	if r.selfPgrp != nil {
		return r.selfPgrp()
	}
	return currentProcessGroup()
}

func (r *InProcessRunner) killGroup(pgid int, sig syscall.Signal) error {
	if r.kill != nil {
		return r.kill(-pgid, sig)
	}
	return signalProcessGroup(pgid, sig)
}

func (r *InProcessRunner) pgroupGone(pgid int) (bool, error) {
	if r.gone != nil {
		return r.gone(pgid)
	}
	return ProcessGroupGone(pgid)
}

var _ RunnerProcess = (*InProcessRunner)(nil)
