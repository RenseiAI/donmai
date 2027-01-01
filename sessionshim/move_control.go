package sessionshim

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/shimwire"
)

const (
	defaultShimMoveStopBound    = 30 * time.Second
	defaultShimPTYQuietInterval = 10 * time.Second
)

// ErrMoveControlUnsupported is returned when the peer shim predates
// cooperative session-move control (for example, it rejects the optional
// moveControl field with CodeMalformed).
var ErrMoveControlUnsupported = errors.New("sessionshim: cooperative move control unsupported by shim")

type moveControlCall struct {
	req   shimwire.MoveControl
	done  chan struct{}
	reply shimwire.MoveControl
	err   error
}

// PTYMoveHooks supplies optional harness-specific hooks for cooperative
// session-move stop on a PTY-hosted shim: turn-completed safe point, clean
// exit, post-exit activity flush, and SupportsTranscriptRead.
type PTYMoveHooks struct {
	CleanExit       func(ctx context.Context) error
	CleanExitBytes  []byte
	TurnCompleted   func() (waiting bool, ch <-chan struct{})
	ActivityFlushed func() <-chan struct{}
	SupportsRead    bool
	ReadTranscript  func(ctx context.Context) (agent.TranscriptReadResult, error)
	HadTailEvents   func() bool
	// StopBeside stops a process of the session that runs beside the terminal
	// program. It returns once that process is gone.
	StopBeside func(ctx context.Context) error
}

// HeadlessMovePrepareResult reports what a headless runner observed while
// quiescing for a cooperative session-move stop before checkpointing.
type HeadlessMovePrepareResult struct {
	Interrupted bool
	LostWork    []shimwire.MoveControlLostWork
}

// HeadlessMoveCoordinator is optionally implemented by a headless RunnerProcess
// (such as *InProcessRunner) that supports the 2-phase cooperative move stop:
// PrepareMoveStop (quiesce / wait for active tools / interrupt before
// checkpoint), AbortMoveStop (resume if checkpoint push fails), and
// StopWithReason (complete stop after checkpoint push succeeds).
type HeadlessMoveCoordinator interface {
	HeadlessMoveStopper
	PrepareMoveStop(ctx context.Context, stopBound time.Duration) (HeadlessMovePrepareResult, error)
	AbortMoveStop()
}

// SetMovePrepareTimeout overrides how long a prepared cooperative move may
// wait for Commit before the shim automatically aborts it (unfreezing PTY
// input or aborting headless quiesce) for requests without a move budget.
func (s *Shim) SetMovePrepareTimeout(d time.Duration) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.movePrepareTimeout = d
	s.mu.Unlock()
}

func (s *Shim) armPreparedMoveLocked() {
	if s.movePrepareTimer != nil {
		s.movePrepareTimer.Stop()
		s.movePrepareTimer = nil
	}
	s.movePrepared = true
	s.movePreparedGen++
	gen := s.movePreparedGen
	timeout := s.movePrepareTimeout
	if s.moveOwner != nil && !s.moveOwner.leaseEnd.IsZero() {
		timeout = time.Until(s.moveOwner.leaseEnd)
	} else if timeout <= 0 {
		timeout = movebudget.DefaultTimeout
	}
	s.movePrepareTimer = time.AfterFunc(timeout, func() {
		s.autoAbortPreparedMove(gen)
	})
}

func (s *Shim) clearPreparedMoveLocked() {
	s.movePrepared = false
	if s.movePrepareTimer != nil {
		s.movePrepareTimer.Stop()
		s.movePrepareTimer = nil
	}
}

// takePreparedMoveAbortLocked clears prepared-move state and returns a
// callback to run after releasing s.mu that unfreezes PTY input or aborts
// headless quiesce. Controller loss must also cancel an in-flight PTY clean exit.
func (s *Shim) takePreparedMoveAbortLocked(controllerLost bool) func() {
	owner := s.moveOwner
	if owner == nil || owner.ctx.Err() != nil {
		return nil
	}
	owner.cancel()
	if !s.movePrepared {
		// In-flight handlers retain ownership until their cleanup finishes.
		return nil
	}
	s.clearPreparedMoveLocked()
	s.headlessMovePrep = nil
	sess, runner := s.sess, s.runner
	return func() {
		if sess != nil {
			sess.ResolveMoveHold(controllerLost)
		}
		if sess != nil && owner.ownsFreeze {
			sess.AbortPreparedMove(func() { s.releaseMove(owner) })
			return
		}
		if coord, ok := runner.(HeadlessMoveCoordinator); ok && coord != nil {
			if r, ok := runner.(*InProcessRunner); ok && controllerLost {
				r.retainMoveFolder()
			}
			coord.AbortMoveStop()
		}
		s.releaseMove(owner)
	}
}

func (s *Shim) autoAbortPreparedMove(gen uint64) {
	s.mu.Lock()
	if !s.movePrepared || s.movePreparedGen != gen {
		s.mu.Unlock()
		return
	}
	abortFn := s.takePreparedMoveAbortLocked(false)
	s.mu.Unlock()
	if abortFn != nil {
		abortFn()
	}
}

// SetPTYMoveHooks registers harness-specific cooperative move-stop hooks on a
// PTY-hosted shim. Safe to call after Start.
func (s *Shim) SetPTYMoveHooks(hooks PTYMoveHooks) {
	if s == nil {
		return
	}
	copyHooks := hooks
	if len(hooks.CleanExitBytes) > 0 {
		copyHooks.CleanExitBytes = append([]byte(nil), hooks.CleanExitBytes...)
	}
	s.mu.Lock()
	s.ptyMoveHooks = &copyHooks
	s.mu.Unlock()
}

func (s *Shim) snapshotPTYMoveHooks() PTYMoveHooks {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ptyMoveHooks == nil {
		return PTYMoveHooks{}
	}
	out := *s.ptyMoveHooks
	if len(out.CleanExitBytes) > 0 {
		out.CleanExitBytes = append([]byte(nil), out.CleanExitBytes...)
	}
	return out
}

// MoveControl executes one generation-fenced cooperative session-move control
// phase (prepare, commit, or abort) against the adopted shim and returns its
// correlated reply. On error a nonzero RequestID means the entire request
// was written, so the caller must account for effects at the peer.
func (c *Controller) MoveControl(ctx context.Context, req shimwire.MoveControl) (shimwire.MoveControl, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return shimwire.MoveControl{}, err
	}
	if c == nil {
		return shimwire.MoveControl{}, errors.New("sessionshim: nil controller")
	}

	c.moveMu.Lock()
	if c.moveCalls == nil {
		c.moveCalls = make(map[uint64]*moveControlCall)
	}
	c.nextMoveID++
	req.RequestID = c.nextMoveID
	call := &moveControlCall{
		req:  req,
		done: make(chan struct{}),
	}
	c.moveCalls[req.RequestID] = call
	c.moveMu.Unlock()

	defer func() {
		c.moveMu.Lock()
		delete(c.moveCalls, req.RequestID)
		c.moveMu.Unlock()
	}()

	err := c.w.WriteVersionContext(ctx, c.selected, shimwire.TypeHeartbeat, func() ([]byte, error) {
		if end, ok := ctx.Deadline(); ok && req.TimeoutNanos > 0 {
			req.TimeoutNanos = min(req.TimeoutNanos, int64(time.Until(end)))
			if req.TimeoutNanos <= 0 {
				return nil, context.DeadlineExceeded
			}
		}
		return shimwire.EncodeHeartbeat(shimwire.HeartbeatMsg{Generation: c.gen, MoveControl: &req})
	})
	if err != nil {
		return shimwire.MoveControl{}, err
	}

	sent := shimwire.MoveControl{RequestID: req.RequestID}
	select {
	case <-call.done:
		if call.err != nil {
			return sent, call.err
		}
		return call.reply, nil
	case <-ctx.Done():
		return sent, ctx.Err()
	case <-c.done:
		if cause := c.StreamEndCause(); cause != nil {
			return sent, cause
		}
		return sent, errors.New("sessionshim: shim connection closed during move control")
	}
}

func (c *Controller) acceptMoveControlReply(reply shimwire.MoveControl) {
	c.moveMu.Lock()
	call := c.moveCalls[reply.RequestID]
	if call != nil {
		delete(c.moveCalls, reply.RequestID)
	}
	c.moveMu.Unlock()
	if call == nil {
		return
	}
	call.reply = reply
	close(call.done)
}

func (c *Controller) failMoveControlFromError(body []byte) bool {
	em, err := shimwire.DecodeError(body)
	if err != nil {
		return false
	}
	c.moveMu.Lock()
	if len(c.moveCalls) == 0 {
		c.moveMu.Unlock()
		return false
	}
	// Match pending move calls when the peer refuses with malformed
	// (older shim predating MoveControl) or stale_generation.
	var callErr error
	switch em.Code {
	case shimwire.CodeMalformed:
		callErr = fmt.Errorf("%w: %s", ErrMoveControlUnsupported, em.Detail)
	case shimwire.CodeStaleGeneration:
		callErr = fmt.Errorf("sessionshim: move control refused (%s): %s", em.Code, em.Detail)
	default:
		c.moveMu.Unlock()
		return false
	}
	pending := make([]*moveControlCall, 0, len(c.moveCalls))
	for id, call := range c.moveCalls {
		pending = append(pending, call)
		delete(c.moveCalls, id)
	}
	c.moveMu.Unlock()
	for _, call := range pending {
		call.err = callErr
		close(call.done)
	}
	return true
}

func (c *Controller) failMoveControlCalls(err error) {
	if err == nil {
		err = errors.New("sessionshim: connection closed")
	}
	c.moveMu.Lock()
	pending := make([]*moveControlCall, 0, len(c.moveCalls))
	for id, call := range c.moveCalls {
		pending = append(pending, call)
		delete(c.moveCalls, id)
	}
	c.moveMu.Unlock()
	for _, call := range pending {
		call.err = err
		close(call.done)
	}
}

func (s *Shim) sendMoveControlReply(ctrl *controllerConn, end time.Time, reply shimwire.MoveControl) {
	ctx, cancel := context.WithDeadline(context.Background(), end)
	defer cancel()
	body, err := shimwire.EncodeHeartbeat(shimwire.HeartbeatMsg{
		Generation:  s.Generation(),
		Phase:       s.Phase(),
		MoveControl: &reply,
	})
	if err != nil || ctrl.w.WriteVersionContext(ctx, ctrl.selected, shimwire.TypeHeartbeat, func() ([]byte, error) { return body, nil }) != nil {
		ctrl.close()
	}
}

type moveAttempt struct {
	ownsFreeze bool // set under Shim.mu when preparation succeeds
	committing bool // guarded by Shim.mu
	leaseEnd   time.Time
	ctrl       *controllerConn
	id         uint64
	ctx        context.Context
	cancel     context.CancelFunc
	released   chan struct{} // closes when the attempt no longer owns the session
}

func (s *Shim) releaseMove(owner *moveAttempt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.moveOwner == owner {
		s.moveOwner = nil
		s.headlessMovePrep = nil
		close(owner.released)
	}
}

// besideNoMove returns teardown so that it never runs beside a move. A commit
// finishes first, because only its clock may kill. Before the commit the
// teardown ends the move, and until it returns no other move can start.
func (s *Shim) besideNoMove(teardown func()) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.teardowns++
	var ready func()
	if owner := s.moveOwner; owner != nil && owner.committing {
		ready = func() { <-owner.released }
	} else {
		// Ending the move lets waiting turns go on, so the run ends first.
		if r, ok := s.runner.(*InProcessRunner); ok && r.cancel != nil && s.moveOwner != nil {
			r.cancel()
		}
		ready = s.takePreparedMoveAbortLocked(false)
	}
	return func() {
		if ready != nil {
			ready()
		}
		teardown()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.teardowns--
	}
}

// explainStop names the end of the session as the reason of a refusal.
func (s *Shim) explainStop(reply *shimwire.MoveControl) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.teardowns > 0 || s.tombstoned {
		reply.Status, reply.RefusalCode, reply.RefusalMessage = "refused", "session_not_running", "the session is stopping or has ended"
	}
}

// Reserve synchronously in wire order, before waiting for a safe point.
// Only the request that acquired this preparation may commit or abort it.
func (s *Shim) dispatchMoveControl(ctrl *controllerConn, heartbeat shimwire.HeartbeatMsg, handle func(context.Context, *controllerConn, shimwire.MoveControl) shimwire.MoveControl) error {
	if heartbeat.Generation == 0 || !s.authorized(heartbeat.Generation) {
		return sendError(ctrl.w, shimwire.CodeStaleGeneration, "move control rejected: stale controller generation")
	}
	req := *heartbeat.MoveControl
	// The peer sends a duration because the clocks may differ. Reserve
	// time for each reply, but keep the lease for the entire publication.
	left := time.Duration(req.TimeoutNanos)
	if left <= 0 {
		left = movebudget.DefaultTimeout
	}
	end := time.Now().Add(left)
	run := func(owner *moveAttempt) shimwire.MoveControl {
		phaseCtx, finish := context.WithDeadline(owner.ctx, end.Add(-left/20))
		defer finish()
		if req.Action != shimwire.MoveControlCommit {
			return handle(phaseCtx, ctrl, req)
		}
		phaseCtx, exit := movebudget.WithExit(phaseCtx, req.ExitGraceMs, time.Duration(req.FinalCaptureReserveMs)*time.Millisecond)
		result := handle(phaseCtx, ctrl, req)
		grace, killed := exit.Result()
		result.EscalatedToSignal = result.EscalatedToSignal || killed
		if req.ExitGraceMs != nil {
			result.ExitGraceMs = new(grace.Milliseconds())
		}
		return result
	}
	reply := shimwire.MoveControl{Action: req.Action, RequestID: req.RequestID, Status: "refused", RefusalCode: "invalid_request", RefusalMessage: "move is busy or no longer prepared"}
	s.explainStop(&reply)
	s.mu.Lock()
	owner := s.moveOwner
	matches := owner != nil && owner.ctrl == ctrl && owner.id == req.PrepareID && owner.ctx.Err() == nil
	switch {
	case s.ctrl != ctrl:
	case req.Action == shimwire.MoveControlPrepare && owner == nil && req.RequestID != 0 && s.teardowns == 0:
		ctx, cancel := context.WithCancel(context.Background())
		owner = &moveAttempt{ctrl: ctrl, id: req.RequestID, ctx: ctx, cancel: cancel, released: make(chan struct{})}
		if req.TimeoutNanos > 0 {
			owner.leaseEnd = end
		}
		s.moveOwner = owner
		s.mu.Unlock()
		go func() {
			result := run(owner)
			if result.Status != "prepared" {
				cancel()
				s.releaseMove(owner)
				s.explainStop(&result)
			}
			s.sendMoveControlReply(ctrl, end, result)
		}()
		return nil
	case matches && req.Action == shimwire.MoveControlCommit && s.movePrepared:
		owner.committing = true
		owner.leaseEnd = end
		s.clearPreparedMoveLocked()
		s.mu.Unlock()
		go func() {
			result := run(owner)
			if result.Status == "refused" {
				if s.sess != nil {
					s.sess.ResolveMoveHold(false)
				}
				owner.cancel()
				s.releaseMove(owner)
				s.sendMoveControlReply(ctrl, end, result)
				return
			}
			s.sendMoveControlReply(ctrl, end, result)
			if s.sess != nil {
				s.sess.ResolveMoveHold(true)
			}
			owner.cancel()
			s.releaseMove(owner)
		}()
		return nil
	case matches && owner.committing:
		// A duplicate commit or a late abort cannot promise a live predecessor.
		reply.Status = "failed"
		reply.RefusalCode = ""
		reply.RefusalMessage = "commit already in progress"
	case owner == nil && req.Action == shimwire.MoveControlAbort:
		// The lease may have already released this preparation.
		reply.Status = "aborted"
		reply.RefusalCode, reply.RefusalMessage = "", ""
	case matches && req.Action == shimwire.MoveControlAbort:
		abort := s.takePreparedMoveAbortLocked(false)
		s.mu.Unlock()
		if abort != nil {
			abort()
		}
		s.sendMoveControlReply(ctrl, end, shimwire.MoveControl{Action: req.Action, RequestID: req.RequestID, Status: "aborted"})
		return nil
	}
	s.mu.Unlock()
	s.sendMoveControlReply(ctrl, end, reply)
	return nil
}

func (s *Shim) handlePTYMoveControl(moveCtx context.Context, ctrl *controllerConn, req shimwire.MoveControl) shimwire.MoveControl {
	hooks := s.snapshotPTYMoveHooks()
	stopBound := time.Duration(req.StopBoundNanos)
	if stopBound <= 0 {
		stopBound = defaultShimMoveStopBound
	}
	quietInterval := time.Duration(req.QuietIntervalNanos)
	if quietInterval <= 0 {
		quietInterval = defaultShimPTYQuietInterval
	}

	reply := shimwire.MoveControl{
		RequestID: req.RequestID,
		Action:    req.Action,
	}

	switch req.Action {
	case shimwire.MoveControlPrepare:
		if s.sess == nil {
			reply.Status = "refused"
			reply.RefusalCode = "session_not_running"
			reply.RefusalMessage = "PTY session is not active"
			return reply
		}
		if !s.sess.PrepareMoveHold() {
			reply.Status = "refused"
			reply.RefusalCode = "session_not_running"
			reply.RefusalMessage = "work folder teardown already started"
			return reply
		}
		defer func() {
			if reply.Status != "prepared" {
				s.sess.ResolveMoveHold(false)
			}
		}()
		ownsFreeze := false
		alreadyExited := false
		select {
		case <-s.sess.Done():
			alreadyExited = true
			reply.SafePointSource = "already_exited"
		default:
		}
		if !alreadyExited {
			safeCtx, cancel := context.WithTimeout(moveCtx, stopBound)
			defer cancel()
			source, err := waitShimPTYSafePoint(safeCtx, s.sess, hooks, quietInterval)
			if err != nil {
				reply.Status = "refused"
				reply.RefusalCode = "safe_point_timeout"
				reply.RefusalMessage = "PTY session did not reach a safe point within the stop bound; predecessor left running"
				return reply
			}
			reply.SafePointSource = source
			ownsFreeze, err = s.sess.AcquireInputFreeze(safeCtx)
			if err != nil {
				if safeCtx.Err() != nil {
					reply.Status = "refused"
					reply.RefusalCode = "safe_point_timeout"
					reply.RefusalMessage = "PTY input still busy at the safe point deadline"
					return reply
				}
				select {
				case <-s.sess.Done():
				default:
					reply.Status = "refused"
					reply.RefusalCode = "session_not_running"
					reply.RefusalMessage = fmt.Sprintf("failed to freeze PTY input: %v", err)
					return reply
				}
			}
		}
		s.mu.Lock()
		if s.ctrl != ctrl || moveCtx.Err() != nil {
			s.mu.Unlock()
			reply.Status = "aborted"
			if ownsFreeze {
				_ = s.sess.UnfreezeInput()
			}
			return reply
		}
		s.moveOwner.ownsFreeze = ownsFreeze
		s.armPreparedMoveLocked()
		s.mu.Unlock()
		reply.Status = "prepared"
		return reply

	case shimwire.MoveControlCommit:
		s.mu.Lock()
		ownsFreeze := s.moveOwner != nil && s.moveOwner.ownsFreeze
		s.mu.Unlock()

		defer func() {
			if ownsFreeze && moveCtx.Err() != nil {
				_ = s.sess.UnfreezeInput()
			}
		}()
		if s.sess == nil {
			reply.Status = "refused"
			reply.RefusalCode = "session_not_running"
			reply.RefusalMessage = "PTY session is not active"
			return reply
		}
		// The run limit can stop the session before or beside this commit.
		// That stop then belongs to the move, also if it is over already.
		joinCtx, cancelJoin := movebudget.SignalPhase(moveCtx)
		defer cancelJoin()
		joinStop := func() bool {
			select {
			case <-s.sess.Stopping():
				s.sess.JoinMove(joinCtx)
				return true
			default:
				return false
			}
		}
		stopping := joinStop()
		alreadyExited := false
		select {
		case <-s.sess.Done():
			alreadyExited = true
		default:
		}
		if moveCtx.Err() != nil {
			reply.Status = "aborted"
			return reply
		}
		if !alreadyExited {
			exitCtx, cancelExit := movebudget.Phase(moveCtx, 3)
			go func() {
				select {
				case <-s.sess.Stopping():
					joinStop()
					cancelExit()
				case <-exitCtx.Done():
				}
			}()
			var exitErr error
			switch {
			case stopping:
				cancelExit() // the program may be saving already
			case hooks.CleanExit != nil:
				exitErr = hooks.CleanExit(exitCtx)
			default:
				exitErr = ptyhost.RequestMoveExit(exitCtx, s.sess, s.sess.Done(), hooks.CleanExitBytes)
			}
			reply.CleanExitUsed = !stopping
			if errors.Is(exitErr, ptyhost.ErrMoveSignal) {
				cancelExit()
			}
			if exitErr != nil && exitCtx.Err() == nil {
				reversible := !s.sess.MoveExitWritten() && ptyhost.CanRefuseCleanExit(exitCtx, s.sess.Done(), exitErr)
				cancelExit()
				if ownsFreeze {
					_ = s.sess.UnfreezeInput()
				}
				reply.Status = "failed"
				if reversible {
					reply.Status = "refused"
					reply.RefusalCode = "move_not_supported"
				}
				reply.RefusalMessage = "PTY clean exit failed"
				return reply
			}
			select {
			case <-s.sess.Done():
			case <-exitCtx.Done():
				// Controller loss cancels both contexts. Only a deadline permits escalation.
				if moveCtx.Err() != nil {
					cancelExit()
					reply.Status = "aborted"
					return reply
				}
				reply.EscalatedToSignal = true
				sigCtx, cancelSig := movebudget.SignalPhase(moveCtx)
				err := s.sess.Stop(sigCtx)
				if err == nil {
					select {
					case <-s.sess.Done():
					case <-sigCtx.Done():
						err = sigCtx.Err()
					}
				}
				cancelSig()
				if err != nil {
					cancelExit()
					if ownsFreeze {
						_ = s.sess.UnfreezeInput()
					}
					reply.Status = "failed"
					reply.RefusalMessage = "PTY signal stop failed"
					return reply
				}
			}
			cancelExit()
		}

		// watchHarness publishes the tombstone before its courtesy flush.
		// Process exit alone is not evidence that the record was stored.
		select {
		case <-s.TerminalDone():
		case <-moveCtx.Done():
			reply.Status = "failed"
			reply.RefusalMessage = "PTY terminal record unavailable"
			return reply
		}

		s.sess.JoinMove(joinCtx)
		if err := stopMoveGroup(moveCtx, s.sess.PID()); err != nil {
			reply.Status = "failed"
			reply.RefusalMessage = "PTY process group exit unconfirmed"
			return reply
		}
		if hooks.StopBeside != nil {
			if err := hooks.StopBeside(moveCtx); err != nil {
				reply.Status = "failed"
				reply.RefusalMessage = "exit of the process beside the PTY unconfirmed"
				return reply
			}
		}
		reply.GroupExited = ctrl != nil && ctrl.moveGroupExit
		if hooks.ActivityFlushed != nil {
			if flCh := hooks.ActivityFlushed(); flCh != nil {
				flushCtx, cancel := movebudget.Phase(moveCtx, 2)
				select {
				case <-flCh:
				case <-flushCtx.Done():
				}
				cancel()
			}
		}

		hadTail := false
		if hooks.HadTailEvents != nil {
			hadTail = hooks.HadTailEvents()
		}
		var (
			readEvents []agent.Event
			readGaps   []string
			readErr    error
			supported  bool
		)
		if hooks.SupportsRead && hooks.ReadTranscript != nil {
			supported = true
			// Only optional transcript work yields time to the daemon's
			// final capture. Never shorten the process-group exit deadline.
			left := movebudget.Remaining(moveCtx)
			readCtx, cancel := context.WithTimeout(moveCtx, left-time.Duration(req.FinalCaptureReserveMs)*time.Millisecond)
			tr, err := hooks.ReadTranscript(readCtx)
			readEvents, readGaps = tr.Events, tr.Gaps
			readErr = movebudget.TranscriptError(readCtx, err)
			cancel()
			if readErr == nil {
				if tr.Completeness == agent.TranscriptCompletenessNone && hadTail && len(readGaps) == 0 {
					readGaps = append(readGaps, "post-stop transcript unavailable; falling back to live tail")
				}
				if tr.Completeness.Known() && len(readGaps) == 0 && (tr.Completeness != agent.TranscriptCompletenessComplete || len(readEvents) > 0) {
					reply.TranscriptCompleteness = string(tr.Completeness)
					reply.TranscriptGaps = tr.Gaps
					reply.Status = "committed"
					return reply
				}
			}
		}
		completeness, gaps := agent.ComputeTranscriptCompleteness(supported, readErr, readEvents, readGaps, hadTail)
		reply.TranscriptCompleteness = string(completeness)
		reply.TranscriptGaps = gaps
		reply.Status = "committed"
		return reply

	default:
		reply.Status = "refused"
		reply.RefusalCode = "invalid_request"
		reply.RefusalMessage = fmt.Sprintf("unknown move control action %q", req.Action)
		return reply
	}
}

func waitShimPTYSafePoint(
	ctx context.Context,
	sess interface {
		Done() <-chan struct{}
		WaitQuiet(context.Context, time.Duration) error
	},
	hooks PTYMoveHooks,
	quietInterval time.Duration,
) (string, error) {
	if hooks.TurnCompleted != nil {
		waiting, ch := hooks.TurnCompleted()
		if waiting {
			return "turn_completed", nil
		}
		if ch != nil {
			select {
			case <-ch:
				return "turn_completed", nil
			case <-sess.Done():
				return "already_exited", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	}
	if err := sess.WaitQuiet(ctx, quietInterval); err != nil {
		return "", err
	}
	return "terminal_quiet", nil
}

func (s *Shim) handleHeadlessMoveControl(moveCtx context.Context, ctrl *controllerConn, req shimwire.MoveControl) shimwire.MoveControl {
	reply := shimwire.MoveControl{
		RequestID: req.RequestID,
		Action:    req.Action,
	}
	coord, ok := s.runner.(HeadlessMoveCoordinator)
	if !ok || coord == nil {
		reply.Status = "refused"
		reply.RefusalCode = "move_not_supported"
		reply.RefusalMessage = "headless runner does not support cooperative session-move stop"
		return reply
	}

	stopBound := time.Duration(req.StopBoundNanos)
	if stopBound <= 0 {
		stopBound = defaultShimMoveStopBound
	}

	switch req.Action {
	case shimwire.MoveControlPrepare:
		res, err := coord.PrepareMoveStop(moveCtx, stopBound)
		if err != nil {
			coord.AbortMoveStop()
			reply.Status = "refused"
			reply.RefusalCode = "move_not_supported"
			var refusal interface{ MoveRefusalCode() string }
			if errors.As(err, &refusal) {
				reply.RefusalCode = refusal.MoveRefusalCode()
			} else if errors.Is(err, context.DeadlineExceeded) {
				reply.RefusalCode = "safe_point_timeout"
			}
			reply.RefusalMessage = err.Error()
			return reply
		}
		s.mu.Lock()
		if s.ctrl != ctrl || moveCtx.Err() != nil {
			s.mu.Unlock()
			reply.Status = "aborted"
			coord.AbortMoveStop()
			return reply
		}
		s.headlessMovePrep = &res
		s.armPreparedMoveLocked()
		s.mu.Unlock()
		reply.Status = "prepared"
		reply.Interrupted = res.Interrupted
		reply.LostWork = append([]shimwire.MoveControlLostWork(nil), res.LostWork...)
		return reply

	case shimwire.MoveControlCommit:
		err := s.terminateHeadlessStop(moveCtx, shimwire.StopReasonSessionMove)
		if err != nil {
			reply.Status = "failed"
			// Only a direct refusal precedes the irreversible handle stop.
			if refusal, ok := err.(interface{ MoveRefusalCode() string }); ok {
				reply.Status = "refused"
				reply.RefusalCode = refusal.MoveRefusalCode()
			}
			reply.RefusalMessage = err.Error()
			return reply
		}
		if gone, err := s.runner.HarnessGroupsReaped(); err != nil || !gone {
			reply.Status = "failed"
			reply.RefusalMessage = "headless process group exit unconfirmed"
			return reply
		}
		reply.GroupExited = ctrl != nil && ctrl.moveGroupExit
		s.mu.Lock()
		prep := s.headlessMovePrep
		s.headlessMovePrep = nil
		s.mu.Unlock()
		if prep != nil {
			reply.Interrupted = prep.Interrupted
			reply.LostWork = append([]shimwire.MoveControlLostWork(nil), prep.LostWork...)
		}
		reply.Status = "committed"
		return reply

	default:
		reply.Status = "refused"
		reply.RefusalCode = "invalid_request"
		reply.RefusalMessage = fmt.Sprintf("unknown move control action %q", req.Action)
		return reply
	}
}
