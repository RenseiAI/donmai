package sessionshim

import (
	"context"
	"errors"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/shimwire"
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

// InProcessMoveHooks wires a live headless runner's cooperative session-move
// stop controller into InProcessRunner so StopWithReason and MoveControl reach
// the active harness handle without circular imports between sessionshim and
// runner.
type InProcessMoveHooks struct {
	// Retain runs before Abort on controller loss.
	Retain  func()
	Prepare func(ctx context.Context, stopBound time.Duration) (HeadlessMovePrepareResult, error)
	Abort   func()
	Commit  func(ctx context.Context) error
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

	mu        sync.Mutex
	pgids     map[int]struct{}
	exit      RunnerExit
	exitOK    bool
	moveHooks *InProcessMoveHooks
	prepared  bool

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
	grace := r.stopGrace
	if grace <= 0 {
		grace = defaultInProcessStopGrace
	}
	return r.stop(ctx, grace)
}

func (r *InProcessRunner) stop(ctx context.Context, grace time.Duration) error {
	if r.cancel != nil {
		r.cancel()
	}
	r.signalRegisteredGroups(ctx, syscall.SIGTERM)

	if r.waitDoneAndGroupsGone(ctx, movebudget.TermGrace(ctx, grace)) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.signalRegisteredGroups(ctx, syscall.SIGKILL)
	return r.waitDoneAndGroupsGoneUntilCtx(ctx)
}

// Compile-time assertions: InProcessRunner satisfies HeadlessMoveStopper and
// HeadlessMoveCoordinator.
var (
	_ HeadlessMoveStopper     = (*InProcessRunner)(nil)
	_ HeadlessMoveCoordinator = (*InProcessRunner)(nil)
)

// SetMoveHooks installs cooperative session-move stop hooks on r once the
// runner has spawned its live harness handle.
func (r *InProcessRunner) SetMoveHooks(hooks InProcessMoveHooks) {
	if r == nil {
		return
	}
	copyHooks := hooks
	r.mu.Lock()
	r.moveHooks = &copyHooks
	r.mu.Unlock()
}

// PrepareMoveStop executes Phase 1 of a headless cooperative session-move stop:
// stop starting new turns, wait up to stopBound for active tool calls, record
// any timed-out tool calls in LostWork, and interrupt/quiesce before the daemon
// captures the git move checkpoint.
func (r *InProcessRunner) PrepareMoveStop(ctx context.Context, stopBound time.Duration) (HeadlessMovePrepareResult, error) {
	if r == nil {
		return HeadlessMovePrepareResult{}, errors.New("sessionshim: nil in-process runner")
	}
	r.mu.Lock()
	hooks := r.moveHooks
	r.mu.Unlock()
	if hooks == nil || hooks.Prepare == nil {
		return HeadlessMovePrepareResult{}, errors.New("sessionshim: headless runner has no cooperative move hooks installed")
	}
	res, err := hooks.Prepare(ctx, stopBound)
	if err != nil {
		return HeadlessMovePrepareResult{}, err
	}
	r.mu.Lock()
	r.prepared = true
	r.mu.Unlock()
	return res, nil
}

func (r *InProcessRunner) retainMoveFolder() {
	r.mu.Lock()
	hooks := r.moveHooks
	r.mu.Unlock()
	if hooks != nil && hooks.Retain != nil {
		hooks.Retain()
	}
}

// AbortMoveStop reverses Phase 1 if the daemon's move checkpoint push fails so
// the predecessor keeps running.
func (r *InProcessRunner) AbortMoveStop() {
	if r == nil {
		return
	}
	r.mu.Lock()
	hooks := r.moveHooks
	r.prepared = false
	r.mu.Unlock()
	if hooks != nil && hooks.Abort != nil {
		hooks.Abort()
	}
}

// StopWithReason implements HeadlessMoveStopper: when stopping for
// StopReasonSessionMove with cooperative move hooks wired, runs the cooperative
// commit path (and prepare if not already run) before cancelling the runner
// context and reaping harness process groups.
func (r *InProcessRunner) StopWithReason(ctx context.Context, reason shimwire.StopReason) error {
	if r == nil {
		return nil
	}
	if reason == shimwire.StopReasonSessionMove {
		r.mu.Lock()
		hooks := r.moveHooks
		wasPrepared := r.prepared
		r.prepared = false
		r.mu.Unlock()
		if hooks != nil {
			if !wasPrepared && hooks.Prepare != nil {
				if _, err := hooks.Prepare(ctx, movebudget.Remaining(ctx)); err != nil {
					r.AbortMoveStop()
					return err
				}
			}
			if hooks.Commit != nil {
				// Leave time for process-group teardown after the adapter stops.
				// The adapter may own groups that the runner never registered.
				commitCtx, cancel := movebudget.Phase(movebudget.WithGroups(ctx, r.RegisterHarnessPGID), 5)
				err := hooks.Commit(commitCtx)
				cancel()
				if err != nil {
					// Only a direct refusal proves Stop was never attempted.
					if _, refused := err.(interface{ MoveRefusalCode() string }); refused {
						r.AbortMoveStop()
					}
					return err
				}
			}
		}
		// Leave half of teardown for SIGKILL and proof of exit.
		return r.stop(ctx, movebudget.Remaining(ctx)/2)
	}
	return r.Stop(ctx)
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

func (r *InProcessRunner) signalRegisteredGroups(ctx context.Context, sig syscall.Signal) {
	own := r.ownPgrp()
	for _, pgid := range r.snapshotPGIDs() {
		if pgid <= 1 || pgid == own || sig == syscall.SIGTERM && !movebudget.Term(ctx, pgid) {
			continue
		}
		if err := r.killGroup(pgid, sig); err == nil && sig == syscall.SIGKILL {
			movebudget.RecordKill(ctx)
		}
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
			r.signalRegisteredGroups(ctx, syscall.SIGKILL)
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
