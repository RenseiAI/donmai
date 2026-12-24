package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RenseiAI/donmai/agent"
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
	// point, an in-flight tool call, or a clean harness exit during a move stop.
	DefaultMoveStopBound = 30 * time.Second

	defaultMoveTranscriptReadTimeout = 5 * time.Second
	defaultMoveSignalGrace           = 5 * time.Second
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

	noNewTurns atomic.Bool

	mu          sync.Mutex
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
	return !c.noNewTurns.Load()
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

func (c *HeadlessMoveController) idleSignal() (bool, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.activeTools) == 0, c.idleCh
}

func (c *HeadlessMoveController) snapshotLostWork(reason string) []agent.LostWorkItem {
	c.mu.Lock()
	defer c.mu.Unlock()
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
//  4. Interrupt/quiesce BEFORE returning so no timed-out active tool mutates
//     workarea files after the checkpoint is captured. When idle at a safe
//     point, only cooperative Interrupt (when SupportsInterrupt) runs here;
//     handle.Stop is deferred to Commit so a failed checkpoint push leaves the
//     predecessor alive.
func (c *HeadlessMoveController) Prepare(
	ctx context.Context,
	stopBound time.Duration,
) (HeadlessMovePrepareResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	handle := c.currentHandle()
	if c == nil || handle == nil {
		return HeadlessMovePrepareResult{}, &MoveStopRefusalError{
			Code:    MoveRefusalSessionNotRunning,
			Message: "headless session handle is not active",
		}
	}
	if stopBound <= 0 {
		stopBound = DefaultMoveStopBound
	}

	// 1. Prevent any new turn from starting.
	c.noNewTurns.Store(true)

	// 2. Wait up to stopBound for any in-flight tool call to finish.
	boundCtx, cancelBound := context.WithTimeout(ctx, stopBound)
	defer cancelBound()

	for {
		idle, ch := c.idleSignal()
		if idle {
			break
		}
		select {
		case <-ch:
		case <-boundCtx.Done():
			goto afterWait
		}
	}

afterWait:
	// 3. Snapshot any tool call still in flight after the stop bound expired.
	lostWork := c.snapshotLostWork("interrupted_at_stop_bound")

	// 4. Quiesce before checkpoint capture:
	// - When SupportsInterrupt is declared and implemented, interrupt at the
	//   safe point (or interrupt the timed-out active tool call).
	// - When a tool call is STILL running past stopBound without
	//   SupportsInterrupt, stop the handle before checkpointing so the
	//   runaway tool cannot mutate files after the checkpoint is taken.
	interrupted := false
	handle = c.currentHandle()
	if c.caps.SupportsInterrupt {
		if intr, ok := handle.(agent.Interruptible); ok {
			intrCtx, cancelIntr := context.WithTimeout(context.WithoutCancel(ctx), stopBound)
			if err := intr.Interrupt(intrCtx); err == nil {
				interrupted = true
			}
			cancelIntr()
		}
	}
	if len(lostWork) > 0 && !interrupted && handle != nil {
		stopCtx, cancelStop := context.WithTimeout(context.WithoutCancel(ctx), max(stopBound, defaultMoveSignalGrace))
		_ = handle.Stop(stopCtx)
		cancelStop()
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
	c.prepared = nil
	c.mu.Unlock()
	c.noNewTurns.Store(false)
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
	handle := c.currentHandle()
	if c == nil || handle == nil {
		return nil, &MoveStopRefusalError{
			Code:    MoveRefusalSessionNotRunning,
			Message: "headless session handle is not active",
		}
	}
	if stopBound <= 0 {
		stopBound = DefaultMoveStopBound
	}
	c.mu.Lock()
	prep := c.prepared
	c.prepared = nil
	c.mu.Unlock()
	if prep == nil {
		res, err := c.Prepare(ctx, stopBound)
		if err != nil {
			return nil, err
		}
		prep = &res
	}

	stopCtx, cancelStop := context.WithTimeout(context.WithoutCancel(ctx), max(stopBound, defaultMoveSignalGrace))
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

	// StopBound bounds both waiting for a safe point and waiting for the
	// harness clean exit path before signalling. Defaults to 30s.
	StopBound time.Duration

	// CleanExitBytes is written to the PTY via WriteCleanExit when the handle
	// does not implement agent.CleanExiter. Defaults to EOT ("\x04").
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
//  4. Invoke the harness clean exit path (agent.CleanExiter or CleanExitBytes)
//     to flush its transcript; signal via handle.Stop ONLY if the process does
//     not exit within StopBound.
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
	cleanExitBytes := opts.CleanExitBytes
	if len(cleanExitBytes) == 0 {
		cleanExitBytes = []byte{0x04} // EOT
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
	if !alreadyExited {
		safeCtx, cancelSafe := context.WithTimeout(ctx, stopBound)
		defer cancelSafe()

		source, err := waitPTYSafePoint(safeCtx, handle, isess, moveCtrl, quietInterval)
		if err != nil {
			if moveCtrl != nil && moveCtrl.InputFrozen() {
				_ = moveCtrl.UnfreezeInput()
			}
			return nil, &MoveStopRefusalError{
				Code:    MoveRefusalSafePointTimeout,
				Message: "PTY session did not reach a safe point within the stop bound; predecessor left running",
				Cause:   err,
			}
		}
		result.SafePointSource = source
	}

	// 2. Freeze viewer input before checkpointing / clean exit.
	if !alreadyExited && moveCtrl != nil {
		if err := moveCtrl.FreezeInput(); err != nil && !isPTYExited(isess) {
			return nil, &MoveStopRefusalError{
				Code:    MoveRefusalSessionNotRunning,
				Message: "failed to freeze PTY input",
				Cause:   err,
			}
		}
	}

	// 3. Push the git move checkpoint BEFORE ending the predecessor.
	// If it fails, unfreeze input and leave the predecessor alive.
	if opts.CheckpointFn != nil {
		if err := opts.CheckpointFn(ctx); err != nil {
			if moveCtrl != nil {
				_ = moveCtrl.UnfreezeInput()
			}
			return nil, &MoveStopRefusalError{
				Code:    MoveRefusalCheckpointPushFailed,
				Message: "move checkpoint push failed; predecessor left running with PTY input unfrozen",
				Cause:   err,
			}
		}
	}

	// 4. Invoke harness clean exit path so it flushes its transcript.
	// Signal only on stop-bound expiry.
	if !alreadyExited && !isPTYExited(isess) {
		exitCtx, cancelExit := context.WithTimeout(context.WithoutCancel(ctx), stopBound)
		result.CleanExitUsed = true
		if exiter, hasExiter := handle.(agent.CleanExiter); hasExiter {
			_ = exiter.CleanExit(exitCtx)
		} else if moveCtrl != nil {
			_, _ = moveCtrl.WriteCleanExit(cleanExitBytes)
		}

		select {
		case <-isess.Done():
			// Harness exited cleanly within stop bound.
		case <-exitCtx.Done():
			result.EscalatedToSignal = true
			sigCtx, cancelSig := context.WithTimeout(context.WithoutCancel(ctx), defaultMoveSignalGrace)
			_ = handle.Stop(sigCtx)
			cancelSig()
			<-isess.Done()
		}
		cancelExit()
	}

	// 5. Wait briefly for any trailing activity flush, then invoke optional
	// SupportsTranscriptRead hook and compute completeness.
	if flusher, ok := handle.(agent.InteractiveActivityFlusher); ok {
		flushWait := min(stopBound, 2*time.Second)
		timer := time.NewTimer(flushWait)
		select {
		case <-flusher.ActivityFlushed():
		case <-timer.C:
		case <-ctx.Done():
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}

	readCtx, cancelRead := context.WithTimeout(context.WithoutCancel(ctx), defaultMoveTranscriptReadTimeout)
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
			if err != nil {
				readErr = err
			} else {
				readEvents = tr.Events
				readGaps = tr.Gaps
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
