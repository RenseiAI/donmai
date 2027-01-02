package runner

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/shimwire"
)

// StopReasonSessionMove is the cooperative stop reason used for session moves
// across runner, shim, and daemon (ADR-2026-11-23 D2 step 3).
const StopReasonSessionMove = shimwire.StopReasonSessionMove

// Default cooperative session-move stop bounds (ADR-2026-11-23 D2 step 3).
const (
	// DefaultPTYQuietInterval is the default terminal-quiet duration treated
	// as a safe point when a PTY adapter exposes no turn-completed signal.
	DefaultPTYQuietInterval = 10 * time.Second

	// DefaultMoveStopBound is the default upper bound for waiting on a safe
	// point or an in-flight tool call during a move stop.
	DefaultMoveStopBound = 30 * time.Second
)

// MoveStopRefusalCode is the closed set of typed refusal codes returned when
// a cooperative session-move stop refuses before ending the predecessor.
type MoveStopRefusalCode string

// Closed set of typed move-stop refusal codes.
const (
	MoveRefusalSafePointTimeout     MoveStopRefusalCode = "safe_point_timeout"
	MoveRefusalCheckpointPushFailed MoveStopRefusalCode = "checkpoint_push_failed"
	MoveRefusalSessionNotRunning    MoveStopRefusalCode = "session_not_running"
	MoveRefusalInvalidRequest       MoveStopRefusalCode = "invalid_request"
	MoveRefusalNotSupported         MoveStopRefusalCode = "move_not_supported"
)

// MoveStopRefusalError is a typed refusal returned when a cooperative
// session-move stop cannot proceed safely. Before terminal status emission,
// a refusal guarantees the predecessor stays alive (and PTY input is unfrozen).
type MoveStopRefusalError struct {
	Code    MoveStopRefusalCode `json:"code"`
	Message string              `json:"message"`
	Cause   error               `json:"-"`
	// KeptCheckpoints are references of this session's moves that stay on the
	// remote until a person removes them.
	KeptCheckpoints []worktree.KeptMoveCheckpoint `json:"keptCheckpoints,omitempty"`
}

// Error implements error.
func (e *MoveStopRefusalError) Error() string {
	if e == nil {
		return ""
	}
	text := fmt.Sprintf("session move refused (%s): %s", e.Code, e.Message)
	if e.Cause != nil {
		text += fmt.Sprintf(": %v", e.Cause)
	}
	for _, kept := range e.KeptCheckpoints {
		text += "; checkpoint kept"
		if kept.Ref == worktree.MoveCheckpointRefPrefix+kept.MoveID {
			text += ", use another move id"
		}
		text += ": " + kept.String()
	}
	return text
}

// MoveRefusalCode lets the shim recognize a reversible refusal without importing runner.
func (e *MoveStopRefusalError) MoveRefusalCode() string { return string(e.Code) }

// Unwrap returns the underlying cause error, if any.
func (e *MoveStopRefusalError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// HeadlessMoveStopOptions configures a headless cooperative session-move stop.
type HeadlessMoveStopOptions struct {
	// StopBound bounds how long to wait for an active tool call to finish
	// before interrupting it and recording it in LostWork. Defaults to
	// DefaultMoveStopBound.
	StopBound time.Duration

	// CheckpointFn, when non-nil, pushes the git move checkpoint before
	// terminating the predecessor. If it returns an error, StopForMove refuses
	// with MoveRefusalCheckpointPushFailed without terminating the predecessor.
	CheckpointFn func(ctx context.Context) error
}

// HeadlessMoveStopResult records the outcome of a headless cooperative move stop.
type HeadlessMoveStopResult struct {
	StopReason  shimwire.StopReason  `json:"stopReason"`
	Interrupted bool                 `json:"interrupted"`
	LostWork    []agent.LostWorkItem `json:"lostWork,omitempty"`
}

// HeadlessMovePrepareResult records the quiesced state captured in Phase 1
// (before git move checkpointing).
type HeadlessMovePrepareResult struct {
	Interrupted bool                 `json:"interrupted"`
	LostWork    []agent.LostWorkItem `json:"lostWork,omitempty"`
}

type activeToolRecord struct {
	id   string
	name string
}

// A PTY shim and the runner must fence teardown on the same decision.
type folderMoveHold interface {
	PrepareMoveHold() bool
	ResolveMoveHold(bool)
	AwaitMoveDecision(time.Duration) bool
}

// HeadlessMoveController tracks active turns and in-flight tool calls for a
// running headless session so a cooperative StopReasonSessionMove can stop
// starting new turns, interrupt at a safe point if SupportsInterrupt, wait up
// to the stop bound for active tool calls, and record any interrupted tool
// calls in LostWork.
type HeadlessMoveController struct {
	moveHold folderMoveHold
	caps     agent.Capabilities

	mu                         sync.Mutex
	turnGate                   chan struct{} // non-nil from Prepare until the move resolves
	starting                   chan struct{} // closed once the new handle is bound or the attempt fails
	committed                  bool
	stopped                    <-chan struct{} // closes when a stop or takeover ends the run; nil never does
	toolStarts, preparedStarts uint64

	handle      agent.Handle
	activeTools map[string]activeToolRecord
	idleCh      chan struct{}
	prepared    *HeadlessMovePrepareResult
}

// NewHeadlessMoveController creates a cooperative move-stop controller for
// handle with capability matrix caps.
func NewHeadlessMoveController(handle agent.Handle, caps agent.Capabilities) *HeadlessMoveController {
	idle := make(chan struct{})
	close(idle)
	var hold folderMoveHold = &movebudget.Hold{}
	if h, ok := handle.(agent.InteractiveCapable); ok {
		if session, ok := h.InteractiveSession().(folderMoveHold); ok {
			hold = session
		}
	}
	return &HeadlessMoveController{
		moveHold:    hold,
		handle:      handle,
		caps:        caps,
		activeTools: make(map[string]activeToolRecord),
		idleCh:      idle,
	}
}

// SetHandle updates the live handle when the runner rebinds across a follow-up
// or steering turn.
func (c *HeadlessMoveController) SetHandle(handle agent.Handle) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.handle = handle
	c.mu.Unlock()
}

func (c *HeadlessMoveController) currentHandle() agent.Handle {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.handle
}

// CanStartNewTurn reports whether the runner is allowed to begin another turn.
// Once StopForMove begins, this returns false so no new turn starts.
func (c *HeadlessMoveController) CanStartNewTurn() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.turnGate == nil && !c.committed
}

func (c *HeadlessMoveController) waitForTurn(ctx context.Context) error {
	return c.awaitTurn(ctx, false)
}

// beginTurn reserves the start through the provider call and handle rebind.
// Pair each successful call with finishTurnStart, including failed attempts.
func (c *HeadlessMoveController) beginTurn(ctx context.Context) error {
	return c.awaitTurn(ctx, true)
}

// Recheck after every wake in case a second move has already begun.
func (c *HeadlessMoveController) awaitTurn(ctx context.Context, reserve bool) error {
	for c != nil {
		c.mu.Lock()
		if c.committed || c.stoppedNow() {
			c.mu.Unlock()
			return context.Canceled
		}
		gate := c.turnGate
		if gate == nil {
			gate = c.starting
		}
		if gate == nil {
			err := ctx.Err()
			if reserve && err == nil {
				c.starting = make(chan struct{})
			}
			c.mu.Unlock()
			return err
		}
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-gate:
		}
	}
	return ctx.Err()
}

func (c *HeadlessMoveController) finishTurnStart(handle agent.Handle) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.handle = handle
	close(c.starting)
	c.starting = nil
	c.mu.Unlock()
}

// ObserveEvent updates the controller's in-flight tool-call table from a
// normalized provider event stream.
func (c *HeadlessMoveController) ObserveEvent(ev agent.Event) {
	if c == nil || ev == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch e := ev.(type) {
	case agent.ToolUseEvent:
		c.toolStarts++
		wasEmpty := len(c.activeTools) == 0
		c.activeTools[e.ToolUseID] = activeToolRecord{
			id:   e.ToolUseID,
			name: e.ToolName,
		}
		if wasEmpty {
			c.idleCh = make(chan struct{})
		}
	case agent.ToolResultEvent:
		if _, exists := c.activeTools[e.ToolUseID]; exists {
			delete(c.activeTools, e.ToolUseID)
			if len(c.activeTools) == 0 {
				c.closeIdleLocked()
			}
		}
	case agent.ResultEvent:
		if len(c.activeTools) > 0 {
			clear(c.activeTools)
			c.closeIdleLocked()
		}
	case agent.ErrorEvent:
		if !e.SessionContinues && len(c.activeTools) > 0 {
			clear(c.activeTools)
			c.closeIdleLocked()
		}
	}
}

func (c *HeadlessMoveController) closeIdleLocked() {
	select {
	case <-c.idleCh:
	default:
		close(c.idleCh)
	}
}

func (c *HeadlessMoveController) snapshotLostWorkLocked(reason string) []agent.LostWorkItem {
	if len(c.activeTools) == 0 {
		return nil
	}
	out := make([]agent.LostWorkItem, 0, len(c.activeTools))
	for _, tc := range c.activeTools {
		out = append(out, agent.LostWorkItem{
			Kind:      "tool_call",
			ToolUseID: tc.id,
			ToolName:  tc.name,
			Reason:    reason,
		})
	}
	slices.SortFunc(out, func(a, b agent.LostWorkItem) int {
		if a.ToolUseID != b.ToolUseID {
			if a.ToolUseID < b.ToolUseID {
				return -1
			}
			return 1
		}
		if a.ToolName < b.ToolName {
			return -1
		}
		if a.ToolName > b.ToolName {
			return 1
		}
		return 0
	})
	return out
}

// Prepare executes Phase 1 of the headless cooperative session-move stop
// protocol before git move checkpointing:
//  1. Stop starting new turns.
//  2. Wait up to stopBound for any active tool call to finish.
//  3. Snapshot any tool call still active after stopBound in LostWork.
//  4. Interrupt cooperatively or refuse if a tool is still running.
//     Only Commit can stop the handle after a durable checkpoint.
func (c *HeadlessMoveController) Prepare(
	ctx context.Context,
	stopBound time.Duration,
) (HeadlessMovePrepareResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	handle := c.currentHandle()
	if c == nil || handle == nil {
		c.Abort()
		return HeadlessMovePrepareResult{}, &MoveStopRefusalError{
			Code:    MoveRefusalSessionNotRunning,
			Message: "headless session handle is not active",
		}
	}
	if stopBound <= 0 {
		stopBound = DefaultMoveStopBound
	}

	// 1. Prevent any new turn from starting.
	c.mu.Lock()
	if c.turnGate != nil || c.committed {
		c.mu.Unlock()
		return HeadlessMovePrepareResult{}, &MoveStopRefusalError{Code: MoveRefusalInvalidRequest, Message: "move already in progress"}
	}
	if !c.moveHold.PrepareMoveHold() {
		c.mu.Unlock()
		return HeadlessMovePrepareResult{}, &MoveStopRefusalError{Code: MoveRefusalSessionNotRunning, Message: "work folder teardown already started"}
	}
	gate := make(chan struct{})
	c.turnGate = gate
	starting := c.starting
	c.mu.Unlock()

	// 2. Share the stop bound across turn startup and active tools. An
	// interrupt cannot safely target a handle that is still being replaced.
	boundCtx, cancelBound := context.WithTimeout(ctx, stopBound)
	defer cancelBound()
	if starting != nil {
		select {
		case <-starting:
		case <-boundCtx.Done():
			c.Abort()
			if err := ctx.Err(); err != nil {
				return HeadlessMovePrepareResult{}, err
			}
			return HeadlessMovePrepareResult{}, &MoveStopRefusalError{
				Code:    MoveRefusalSafePointTimeout,
				Message: "turn start did not finish within the stop bound",
				Cause:   boundCtx.Err(),
			}
		}
	}

	// Take the tool generation and lost-work snapshot at the same safe point.
	c.mu.Lock()
	for len(c.activeTools) > 0 && boundCtx.Err() == nil {
		ch := c.idleCh
		c.mu.Unlock()
		select {
		case <-ch:
		case <-boundCtx.Done():
		}
		c.mu.Lock()
	}
	c.preparedStarts = c.toolStarts
	lostWork := c.snapshotLostWorkLocked("interrupted_at_stop_bound")
	c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		c.Abort()
		return HeadlessMovePrepareResult{}, err
	}

	// A terminal stop cannot be undone if the checkpoint fails.
	interrupted := false
	handle = c.currentHandle()
	if c.caps.SupportsInterrupt {
		if intr, ok := handle.(agent.Interruptible); ok {
			intrCtx, cancel := context.WithTimeout(ctx, movebudget.Remaining(ctx))
			if err := intr.Interrupt(intrCtx); err == nil {
				interrupted = true
			}
			cancel()
			if err := ctx.Err(); err != nil {
				c.Abort()
				return HeadlessMovePrepareResult{}, err
			}
		}
	}
	if len(lostWork) > 0 && !interrupted {
		c.Abort()
		return HeadlessMovePrepareResult{}, &MoveStopRefusalError{
			Code:    MoveRefusalSafePointTimeout,
			Message: "active tool call could not be interrupted within the stop bound",
			Cause:   boundCtx.Err(),
		}
	}

	res := HeadlessMovePrepareResult{
		Interrupted: interrupted,
		LostWork:    lostWork,
	}
	c.mu.Lock()
	if c.turnGate != gate {
		c.mu.Unlock()
		return HeadlessMovePrepareResult{}, &MoveStopRefusalError{Code: MoveRefusalSessionNotRunning, Message: "the move ended during its preparation"}
	}
	resCopy := res
	c.prepared = &resCopy
	c.mu.Unlock()
	return res, nil
}

// RetainMoveFolder protects the pending capture when its controller is lost.
// Abort still reopens the turn gate so a live program can continue.
func (c *HeadlessMoveController) RetainMoveFolder() {
	c.moveHold.ResolveMoveHold(true)
}

// Abort reverses Phase 1 if the git move checkpoint push fails so the
// predecessor can continue running.
func (c *HeadlessMoveController) Abort() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.releaseTurnsLocked()
	c.mu.Unlock()
}

// stoppedNow reports a session that must not move or start a turn any more.
func (c *HeadlessMoveController) stoppedNow() bool {
	select {
	case <-c.stopped:
		return true
	default:
		return false
	}
}

// refuseWhenStopped ends a pending move once the session is stopped or taken
// over, so that the run does not wait for its decision. The caller ends the watch.
func (c *HeadlessMoveController) refuseWhenStopped() (end func()) {
	ended := make(chan struct{})
	go func() {
		select {
		case <-c.stopped:
			c.moveHold.AwaitMoveDecision(0) // admits no later preparation
			c.Abort()
		case <-ended:
		}
	}()
	return func() { close(ended) }
}

func (c *HeadlessMoveController) releaseTurnsLocked() {
	c.moveHold.ResolveMoveHold(c.committed)
	c.prepared = nil
	if c.turnGate != nil {
		close(c.turnGate)
		c.turnGate = nil
	}
}

// Commit finishes the headless cooperative session-move stop after the git
// move checkpoint has been durably pushed.
func (c *HeadlessMoveController) Commit(
	ctx context.Context,
	stopBound time.Duration,
) (*HeadlessMoveStopResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if stopBound <= 0 {
		stopBound = DefaultMoveStopBound
	}
	if c == nil {
		return nil, &MoveStopRefusalError{Code: MoveRefusalSessionNotRunning, Message: "missing move controller"}
	}
	c.mu.Lock()
	if c.prepared == nil {
		c.mu.Unlock()
		if _, err := c.Prepare(ctx, stopBound); err != nil {
			return nil, err
		}
		c.mu.Lock()
	}
	prep, handle := c.prepared, c.handle
	if prep == nil || handle == nil {
		c.releaseTurnsLocked()
		c.mu.Unlock()
		return nil, &MoveStopRefusalError{Code: MoveRefusalSessionNotRunning, Message: "headless session is no longer prepared"}
	}
	if c.stoppedNow() {
		c.releaseTurnsLocked()
		c.mu.Unlock()
		return nil, &MoveStopRefusalError{Code: MoveRefusalSessionNotRunning, Message: "the session was stopped or taken over"}
	}
	if c.toolStarts != c.preparedStarts {
		c.releaseTurnsLocked()
		c.mu.Unlock()
		return nil, &MoveStopRefusalError{Code: MoveRefusalSafePointTimeout, Message: "tool started during checkpoint"}
	}
	if err := ctx.Err(); err != nil {
		c.releaseTurnsLocked()
		c.mu.Unlock()
		return nil, &MoveStopRefusalError{Code: MoveRefusalSafePointTimeout, Message: "move canceled or timed out before stop", Cause: err}
	}
	// Calling Stop is irreversible even if it returns an error. Wake
	// waiting turns with cancellation before handing control to the adapter.
	c.committed = true
	c.releaseTurnsLocked()
	c.mu.Unlock()

	stopCtx, cancelStop := context.WithTimeout(ctx, movebudget.Remaining(ctx))
	defer cancelStop()
	if err := handle.Stop(stopCtx); err != nil {
		return nil, fmt.Errorf("runner: headless session-move stop: %w", err)
	}

	return &HeadlessMoveStopResult{
		StopReason:  StopReasonSessionMove,
		Interrupted: prep.Interrupted,
		LostWork:    prep.LostWork,
	}, nil
}

// StopForMove executes the headless cooperative session-move stop protocol
// (ADR-2026-11-23 D2 step 3) by composing Prepare -> CheckpointFn -> Commit.
func (c *HeadlessMoveController) StopForMove(
	ctx context.Context,
	opts HeadlessMoveStopOptions,
) (*HeadlessMoveStopResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := c.Prepare(ctx, opts.StopBound); err != nil {
		if ctx.Err() != nil {
			return nil, &MoveStopRefusalError{Code: MoveRefusalSafePointTimeout, Message: "move canceled or timed out during preparation", Cause: err}
		}
		return nil, err
	}
	if opts.CheckpointFn != nil {
		if err := opts.CheckpointFn(ctx); err != nil {
			c.Abort()
			return nil, &MoveStopRefusalError{
				Code:    MoveRefusalCheckpointPushFailed,
				Message: "move checkpoint push failed; predecessor left running",
				Cause:   err,
			}
		}
	}
	return c.Commit(ctx, opts.StopBound)
}

func (r *Runner) setActiveMoveController(sessionID string, ctrl *HeadlessMoveController) {
	if r == nil || sessionID == "" {
		return
	}
	r.moveCtrlMu.Lock()
	if r.moveCtrls == nil {
		r.moveCtrls = map[string]*HeadlessMoveController{}
	}
	r.moveCtrls[sessionID] = ctrl
	r.moveCtrlMu.Unlock()
}

func (r *Runner) clearActiveMoveController(sessionID string) {
	if r == nil || sessionID == "" {
		return
	}
	r.moveCtrlMu.Lock()
	delete(r.moveCtrls, sessionID)
	r.moveCtrlMu.Unlock()
}

func (r *Runner) observeMoveEvent(sessionID string, ev agent.Event) {
	if r == nil || sessionID == "" || ev == nil {
		return
	}
	r.moveCtrlMu.Lock()
	ctrl := r.moveCtrls[sessionID]
	r.moveCtrlMu.Unlock()
	if ctrl != nil {
		ctrl.ObserveEvent(ev)
	}
}
