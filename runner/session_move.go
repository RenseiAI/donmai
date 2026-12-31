package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/ptyhost"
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
}

// Error implements error.
func (e *MoveStopRefusalError) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause != nil {
		return fmt.Sprintf("session move refused (%s): %s: %v", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("session move refused (%s): %s", e.Code, e.Message)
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

// HeadlessMoveController tracks active turns and in-flight tool calls for a
// running headless session so a cooperative StopReasonSessionMove can stop
// starting new turns, interrupt at a safe point if SupportsInterrupt, wait up
// to the stop bound for active tool calls, and record any interrupted tool
// calls in LostWork.
type HeadlessMoveController struct {
	caps agent.Capabilities

	mu                         sync.Mutex
	turnGate                   chan struct{} // non-nil from Prepare until the move resolves
	starting                   chan struct{} // closed once the new handle is bound or the attempt fails
	committed                  bool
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
	return &HeadlessMoveController{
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
		if c.committed {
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
	c.turnGate = make(chan struct{})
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
	resCopy := res
	c.prepared = &resCopy
	c.mu.Unlock()
	return res, nil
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

func (c *HeadlessMoveController) releaseTurnsLocked() {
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

// PTYMoveStopOptions configures a PTY cooperative session-move stop.
type PTYMoveStopOptions struct {
	// QuietInterval is the terminal-quiet duration treated as a safe point
	// when the handle provides no agent.TurnSignalSource. Defaults to 10s.
	QuietInterval time.Duration

	// StopBound bounds waiting for a safe point. Defaults to 30s.
	StopBound time.Duration

	// CleanExitBytes may specify a single Ctrl-D for EOF-safe programs.
	// Otherwise use bounded Ctrl-C attempts.
	CleanExitBytes []byte

	// HadTailEvents reports whether the live transcript tail delivered any
	// structured conversation events prior to stop.
	HadTailEvents bool

	// CheckpointFn, when non-nil, runs AFTER reaching the safe point and
	// freezing viewer input, and BEFORE invoking clean exit or signalling.
	// On error, input is unfrozen, the predecessor keeps running, and
	// MoveRefusalCheckpointPushFailed is returned.
	CheckpointFn func(ctx context.Context) error
}

// PTYMoveStopResult records the outcome of a PTY cooperative move stop.
type PTYMoveStopResult struct {
	StopReason             shimwire.StopReason          `json:"stopReason"`
	SafePointSource        string                       `json:"safePointSource"`
	CleanExitUsed          bool                         `json:"cleanExitUsed"`
	EscalatedToSignal      bool                         `json:"escalatedToSignal"`
	TranscriptEvents       []agent.Event                `json:"-"`
	TranscriptCompleteness agent.TranscriptCompleteness `json:"transcriptCompleteness"`
	TranscriptGaps         []string                     `json:"transcriptGaps,omitempty"`
}

// StopPTYForMove executes the PTY cooperative session-move stop protocol
// (ADR-2026-11-23 D2 step 3, D3.3, D8):
//  1. Wait up to StopBound for a safe point (adapter TurnSignalSource where
//     available, otherwise terminal quiet for QuietInterval, default 10s).
//     If not reached within StopBound, refuse with MoveRefusalSafePointTimeout
//     without ending the predecessor or leaving input frozen.
//  2. Freeze viewer input (notifying attached viewers that the session is about
//     to move and unsent typed text is lost).
//  3. Run opts.CheckpointFn if set; if it fails, unfreeze viewer input, leave
//     the predecessor running, and refuse with MoveRefusalCheckpointPushFailed.
//  4. Request a non-submitting exit, then signal if the program stays alive.
//  5. Read and normalize the final transcript via SupportsTranscriptRead
//     (agent.TranscriptReader) when supported and compute completeness
//     (complete | partial | none).
func StopPTYForMove(
	ctx context.Context,
	handle agent.Handle,
	caps agent.Capabilities,
	opts PTYMoveStopOptions,
) (*PTYMoveStopResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ic, ok := handle.(agent.InteractiveCapable)
	if !ok || ic == nil || ic.InteractiveSession() == nil {
		return nil, &MoveStopRefusalError{
			Code:    MoveRefusalSessionNotRunning,
			Message: "PTY interactive session is not active",
		}
	}
	isess := ic.InteractiveSession()
	moveCtrl, _ := isess.(agent.InteractiveMoveController)

	quietInterval := opts.QuietInterval
	if quietInterval <= 0 {
		quietInterval = DefaultPTYQuietInterval
	}
	stopBound := opts.StopBound
	if stopBound <= 0 {
		stopBound = DefaultMoveStopBound
	}
	result := &PTYMoveStopResult{
		StopReason: StopReasonSessionMove,
	}

	alreadyExited := false
	select {
	case <-isess.Done():
		alreadyExited = true
		result.SafePointSource = "already_exited"
	default:
	}

	// 1. Wait for safe point bounded by stopBound.
	safeCtx, cancelSafe := context.WithTimeout(ctx, stopBound)
	defer cancelSafe()
	if !alreadyExited {
		source, err := waitPTYSafePoint(safeCtx, handle, isess, moveCtrl, quietInterval)
		if err != nil {
			return nil, &MoveStopRefusalError{
				Code:    MoveRefusalSafePointTimeout,
				Message: "PTY session did not reach a safe point within the stop bound; predecessor left running",
				Cause:   err,
			}
		}
		result.SafePointSource = source
	}

	// 2. Freeze viewer input before checkpointing / clean exit.
	ownsFreeze := !alreadyExited && moveCtrl != nil && !moveCtrl.InputFrozen()
	if ownsFreeze {
		if err := moveCtrl.FreezeInput(safeCtx); err != nil {
			if moveCtrl.InputFrozen() {
				_ = moveCtrl.UnfreezeInput()
			}
			if safeCtx.Err() != nil {
				return nil, &MoveStopRefusalError{Code: MoveRefusalSafePointTimeout, Message: "PTY input still busy at the safe point deadline", Cause: err}
			}
			if !isPTYExited(isess) {
				return nil, &MoveStopRefusalError{
					Code:    MoveRefusalSessionNotRunning,
					Message: "failed to freeze PTY input",
					Cause:   err,
				}
			}
		}
	}

	// 3. Push the git move checkpoint BEFORE ending the predecessor.
	// If it fails, unfreeze input and leave the predecessor alive.
	if opts.CheckpointFn != nil {
		if err := opts.CheckpointFn(ctx); err != nil {
			if ownsFreeze {
				_ = moveCtrl.UnfreezeInput()
			}
			return nil, &MoveStopRefusalError{
				Code:    MoveRefusalCheckpointPushFailed,
				Message: "move checkpoint push failed; predecessor left running with PTY input unfrozen",
				Cause:   err,
			}
		}
	}

	if err := ctx.Err(); err != nil {
		if ownsFreeze {
			_ = moveCtrl.UnfreezeInput()
		}
		return nil, &MoveStopRefusalError{Code: MoveRefusalSafePointTimeout, Message: "move canceled or timed out before clean exit", Cause: err}
	}
	// 4. Reserve a third for signal escalation and transcript capture.
	if !alreadyExited && !isPTYExited(isess) {
		// Standalone callers without a move deadline supply only StopBound.
		if _, ok := ctx.Deadline(); !ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, stopBound)
			defer cancel()
		}
		exitCtx, cancelExit := movebudget.Phase(ctx, 3)
		var exitErr error
		if exiter, ok := handle.(agent.CleanExiter); ok {
			result.CleanExitUsed = true
			exitErr = exiter.CleanExit(exitCtx)
		} else if moveCtrl != nil {
			result.CleanExitUsed = true
			exitErr = ptyhost.RequestMoveExit(exitCtx, moveCtrl, isess.Done(), opts.CleanExitBytes)
		}
		if !result.CleanExitUsed || errors.Is(exitErr, ptyhost.ErrMoveSignal) {
			cancelExit()
		}
		if exitErr != nil && exitCtx.Err() == nil {
			reversible := ptyhost.CanRefuseCleanExit(exitCtx, isess.Done(), exitErr)
			cancelExit()
			if ownsFreeze {
				_ = moveCtrl.UnfreezeInput()
			}
			if !reversible {
				return nil, fmt.Errorf("PTY clean exit uncertain: %w", exitErr)
			}
			return nil, &MoveStopRefusalError{Code: MoveRefusalNotSupported, Message: "PTY clean exit failed", Cause: exitErr}
		}

		select {
		case <-isess.Done():
			// Harness exited cleanly.
		case <-exitCtx.Done():
			if err := ctx.Err(); err != nil {
				cancelExit()
				if ownsFreeze {
					_ = moveCtrl.UnfreezeInput()
				}
				return nil, fmt.Errorf("PTY clean exit uncertain: %w", err)
			}
			result.EscalatedToSignal = true
			sigCtx, cancelSig := movebudget.SignalPhase(ctx)
			err := handle.Stop(sigCtx)
			if err == nil {
				select {
				case <-isess.Done():
				case <-sigCtx.Done():
					err = sigCtx.Err()
				}
			}
			cancelSig()
			if err != nil {
				cancelExit()
				if ownsFreeze {
					_ = moveCtrl.UnfreezeInput()
				}
				return nil, fmt.Errorf("PTY signal stop uncertain: %w", err)
			}
		}
		cancelExit()
	}

	// 5. Wait briefly for any trailing activity flush, then invoke optional
	// SupportsTranscriptRead hook and compute completeness.
	if flusher, ok := handle.(agent.InteractiveActivityFlusher); ok {
		flushCtx, cancel := movebudget.Phase(ctx, 2)
		select {
		case <-flusher.ActivityFlushed():
		case <-flushCtx.Done():
		}
		cancel()
	}

	// Reserve the final tenth for terminal status and the reply.
	readCtx, cancelRead := movebudget.Phase(ctx, 10)
	defer cancelRead()

	var (
		readEvents []agent.Event
		readGaps   []string
		readErr    error
		supported  bool
	)
	if caps.SupportsTranscriptRead {
		if reader, ok := handle.(agent.TranscriptReader); ok {
			supported = true
			tr, err := reader.ReadTranscript(readCtx)
			readEvents, readGaps = tr.Events, tr.Gaps
			readErr = movebudget.TranscriptError(readCtx, err)
			if readErr == nil {
				if tr.Completeness == agent.TranscriptCompletenessNone && opts.HadTailEvents && len(readGaps) == 0 {
					readGaps = append(readGaps, "post-stop transcript unavailable; falling back to live tail")
				}
				if tr.Completeness.Known() && len(readGaps) == 0 && (tr.Completeness != agent.TranscriptCompletenessComplete || len(readEvents) > 0) {
					result.TranscriptEvents = readEvents
					result.TranscriptCompleteness = tr.Completeness
					result.TranscriptGaps = tr.Gaps
					return result, nil
				}
			}
		}
	}

	completeness, gaps := agent.ComputeTranscriptCompleteness(supported, readErr, readEvents, readGaps, opts.HadTailEvents)
	result.TranscriptEvents = readEvents
	result.TranscriptCompleteness = completeness
	result.TranscriptGaps = gaps
	return result, nil
}

func waitPTYSafePoint(
	ctx context.Context,
	handle agent.Handle,
	isess agent.InteractiveSession,
	moveCtrl agent.InteractiveMoveController,
	quietInterval time.Duration,
) (string, error) {
	if turnSrc, ok := handle.(agent.TurnSignalSource); ok {
		waiting, ch := turnSrc.TurnCompleted()
		if waiting {
			return "turn_completed", nil
		}
		if ch != nil {
			select {
			case <-ch:
				return "turn_completed", nil
			case <-isess.Done():
				return "already_exited", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	}
	if moveCtrl == nil {
		return "", errors.New("PTY session does not expose terminal quiet observation")
	}
	if err := moveCtrl.WaitQuiet(ctx, quietInterval); err != nil {
		return "", err
	}
	return "terminal_quiet", nil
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

func isPTYExited(isess agent.InteractiveSession) bool {
	select {
	case <-isess.Done():
		return true
	default:
		return false
	}
}
