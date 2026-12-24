package sessionshim

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/shimwire"
)

const (
	defaultShimMoveStopBound      = 30 * time.Second
	defaultShimPTYQuietInterval   = 10 * time.Second
	defaultShimMoveSignalGrace    = 5 * time.Second
	defaultShimTranscriptTimeout  = 5 * time.Second
	defaultShimMovePrepareTimeout = 60 * time.Second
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
// input or aborting headless quiesce). Non-positive values keep the 60s
// default.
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
	if timeout <= 0 {
		timeout = defaultShimMovePrepareTimeout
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
// headless quiesce. Returns nil when no move is currently prepared.
func (s *Shim) takePreparedMoveAbortLocked() func() {
	if !s.movePrepared {
		return nil
	}
	s.clearPreparedMoveLocked()
	s.headlessMovePrep = nil
	sess := s.sess
	runner := s.runner
	return func() {
		if sess != nil {
			_ = sess.UnfreezeInput()
		}
		if coord, ok := runner.(HeadlessMoveCoordinator); ok && coord != nil {
			coord.AbortMoveStop()
		}
	}
}

func (s *Shim) autoAbortPreparedMove(gen uint64) {
	s.mu.Lock()
	if !s.movePrepared || s.movePreparedGen != gen {
		s.mu.Unlock()
		return
	}
	abortFn := s.takePreparedMoveAbortLocked()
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
// correlated reply.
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

	cleanupCall := func() {
		c.moveMu.Lock()
		delete(c.moveCalls, req.RequestID)
		c.moveMu.Unlock()
	}

	body, err := shimwire.EncodeHeartbeat(shimwire.HeartbeatMsg{
		Generation:  c.gen,
		MoveControl: &req,
	})
	if err != nil {
		cleanupCall()
		return shimwire.MoveControl{}, err
	}
	if err := c.w.WriteVersion(c.selected, shimwire.TypeHeartbeat, body); err != nil {
		cleanupCall()
		return shimwire.MoveControl{}, err
	}

	select {
	case <-call.done:
		cleanupCall()
		if call.err != nil {
			return shimwire.MoveControl{}, call.err
		}
		return call.reply, nil
	case <-ctx.Done():
		cleanupCall()
		return shimwire.MoveControl{}, ctx.Err()
	case <-c.done:
		cleanupCall()
		if cause := c.StreamEndCause(); cause != nil {
			return shimwire.MoveControl{}, cause
		}
		return shimwire.MoveControl{}, errors.New("sessionshim: shim connection closed during move control")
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

func (s *Shim) sendMoveControlReply(ctrl *controllerConn, reply shimwire.MoveControl) {
	body, err := shimwire.EncodeHeartbeat(shimwire.HeartbeatMsg{
		Generation:  s.Generation(),
		Phase:       s.Phase(),
		MoveControl: &reply,
	})
	if err != nil {
		return
	}
	_ = ctrl.w.WriteVersion(ctrl.selected, shimwire.TypeHeartbeat, body)
}

func (s *Shim) dispatchPTYMoveControl(ctrl *controllerConn, heartbeat shimwire.HeartbeatMsg) error {
	if heartbeat.Generation == 0 || !s.authorized(heartbeat.Generation) {
		return sendError(ctrl.w, shimwire.CodeStaleGeneration, "move control rejected: stale controller generation")
	}
	req := *heartbeat.MoveControl
	go s.handlePTYMoveControl(ctrl, req)
	return nil
}

func (s *Shim) handlePTYMoveControl(ctrl *controllerConn, req shimwire.MoveControl) {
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
			s.sendMoveControlReply(ctrl, reply)
			return
		}
		alreadyExited := false
		select {
		case <-s.sess.Done():
			alreadyExited = true
			reply.SafePointSource = "already_exited"
		default:
		}
		if !alreadyExited {
			safeCtx, cancel := context.WithTimeout(context.Background(), stopBound)
			source, err := waitShimPTYSafePoint(safeCtx, s.sess, hooks, quietInterval)
			cancel()
			if err != nil {
				if s.sess.InputFrozen() {
					_ = s.sess.UnfreezeInput()
				}
				reply.Status = "refused"
				reply.RefusalCode = "safe_point_timeout"
				reply.RefusalMessage = "PTY session did not reach a safe point within the stop bound; predecessor left running"
				s.sendMoveControlReply(ctrl, reply)
				return
			}
			reply.SafePointSource = source
			if err := s.sess.FreezeInput(); err != nil {
				select {
				case <-s.sess.Done():
				default:
					reply.Status = "refused"
					reply.RefusalCode = "session_not_running"
					reply.RefusalMessage = fmt.Sprintf("failed to freeze PTY input: %v", err)
					s.sendMoveControlReply(ctrl, reply)
					return
				}
			}
			s.mu.Lock()
			s.armPreparedMoveLocked()
			s.mu.Unlock()
		}
		reply.Status = "prepared"
		s.sendMoveControlReply(ctrl, reply)

	case shimwire.MoveControlAbort:
		s.mu.Lock()
		s.clearPreparedMoveLocked()
		cancelCommit := s.moveCommitCancel
		s.moveCommitCancel = nil
		s.mu.Unlock()
		if cancelCommit != nil {
			cancelCommit()
		}
		if s.sess != nil {
			_ = s.sess.UnfreezeInput()
		}
		reply.Status = "aborted"
		s.sendMoveControlReply(ctrl, reply)

	case shimwire.MoveControlCommit:
		s.mu.Lock()
		s.clearPreparedMoveLocked()
		abortCtx, abortCancel := context.WithCancel(context.Background())
		s.moveCommitCancel = abortCancel
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			s.moveCommitCancel = nil
			s.mu.Unlock()
			abortCancel()
		}()
		if s.sess == nil {
			reply.Status = "refused"
			reply.RefusalCode = "session_not_running"
			reply.RefusalMessage = "PTY session is not active"
			s.sendMoveControlReply(ctrl, reply)
			return
		}
		alreadyExited := false
		select {
		case <-s.sess.Done():
			alreadyExited = true
		default:
		}
		if !alreadyExited {
			reply.CleanExitUsed = true
			exitCtx, cancelExit := context.WithTimeout(abortCtx, stopBound)
			if hooks.CleanExit != nil {
				_ = hooks.CleanExit(exitCtx)
			} else {
				exitBytes := hooks.CleanExitBytes
				if len(exitBytes) == 0 {
					exitBytes = []byte{0x04}
				}
				_, _ = s.sess.WriteCleanExit(exitBytes)
			}
			select {
			case <-s.sess.Done():
			case <-abortCtx.Done():
				cancelExit()
				reply.Status = "aborted"
				s.sendMoveControlReply(ctrl, reply)
				return
			case <-exitCtx.Done():
				reply.EscalatedToSignal = true
				sigCtx, cancelSig := context.WithTimeout(context.Background(), defaultShimMoveSignalGrace)
				_ = s.sess.Stop(sigCtx)
				cancelSig()
				<-s.sess.Done()
			}
			cancelExit()
		}

		if hooks.ActivityFlushed != nil {
			if flCh := hooks.ActivityFlushed(); flCh != nil {
				timer := time.NewTimer(min(stopBound, 2*time.Second))
				select {
				case <-flCh:
				case <-timer.C:
				}
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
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
			readCtx, cancelRead := context.WithTimeout(context.Background(), defaultShimTranscriptTimeout)
			tr, err := hooks.ReadTranscript(readCtx)
			cancelRead()
			if err != nil {
				readErr = err
			} else {
				readEvents = tr.Events
				readGaps = tr.Gaps
				if tr.Completeness.Known() && len(readGaps) == 0 && (tr.Completeness != agent.TranscriptCompletenessComplete || len(readEvents) > 0) {
					reply.TranscriptCompleteness = string(tr.Completeness)
					reply.TranscriptGaps = tr.Gaps
					reply.Status = "committed"
					s.sendMoveControlReply(ctrl, reply)
					return
				}
			}
		}
		completeness, gaps := agent.ComputeTranscriptCompleteness(supported, readErr, readEvents, readGaps, hadTail)
		reply.TranscriptCompleteness = string(completeness)
		reply.TranscriptGaps = gaps
		reply.Status = "committed"
		s.sendMoveControlReply(ctrl, reply)

	default:
		reply.Status = "refused"
		reply.RefusalCode = "invalid_request"
		reply.RefusalMessage = fmt.Sprintf("unknown move control action %q", req.Action)
		s.sendMoveControlReply(ctrl, reply)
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

func (s *Shim) dispatchHeadlessMoveControl(ctrl *controllerConn, heartbeat shimwire.HeartbeatMsg) error {
	if heartbeat.Generation == 0 || !s.authorized(heartbeat.Generation) {
		return sendError(ctrl.w, shimwire.CodeStaleGeneration, "move control rejected: stale controller generation")
	}
	req := *heartbeat.MoveControl
	go s.handleHeadlessMoveControl(ctrl, req)
	return nil
}

func (s *Shim) handleHeadlessMoveControl(ctrl *controllerConn, req shimwire.MoveControl) {
	reply := shimwire.MoveControl{
		RequestID: req.RequestID,
		Action:    req.Action,
	}
	coord, ok := s.runner.(HeadlessMoveCoordinator)
	if !ok || coord == nil {
		reply.Status = "refused"
		reply.RefusalCode = "move_not_supported"
		reply.RefusalMessage = "headless runner does not support cooperative session-move stop"
		s.sendMoveControlReply(ctrl, reply)
		return
	}

	stopBound := time.Duration(req.StopBoundNanos)
	if stopBound <= 0 {
		stopBound = defaultShimMoveStopBound
	}

	switch req.Action {
	case shimwire.MoveControlPrepare:
		prepCtx, cancel := context.WithTimeout(context.Background(), stopBound+defaultShimMoveSignalGrace)
		res, err := coord.PrepareMoveStop(prepCtx, stopBound)
		cancel()
		if err != nil {
			reply.Status = "refused"
			reply.RefusalCode = "move_not_supported"
			reply.RefusalMessage = err.Error()
			s.sendMoveControlReply(ctrl, reply)
			return
		}
		s.mu.Lock()
		s.headlessMovePrep = &res
		s.armPreparedMoveLocked()
		s.mu.Unlock()
		reply.Status = "prepared"
		reply.Interrupted = res.Interrupted
		reply.LostWork = append([]shimwire.MoveControlLostWork(nil), res.LostWork...)
		s.sendMoveControlReply(ctrl, reply)

	case shimwire.MoveControlAbort:
		s.mu.Lock()
		s.clearPreparedMoveLocked()
		s.headlessMovePrep = nil
		s.mu.Unlock()
		coord.AbortMoveStop()
		reply.Status = "aborted"
		s.sendMoveControlReply(ctrl, reply)

	case shimwire.MoveControlCommit:
		s.mu.Lock()
		s.clearPreparedMoveLocked()
		s.mu.Unlock()
		commitCtx, cancel := context.WithTimeout(context.Background(), stopBound+s.orphan.TerminationGrace+5*time.Second)
		err := s.terminateHeadlessStop(commitCtx, shimwire.StopReasonSessionMove)
		cancel()
		if err != nil {
			reply.Status = "refused"
			reply.RefusalCode = "session_not_running"
			reply.RefusalMessage = err.Error()
			s.sendMoveControlReply(ctrl, reply)
			return
		}
		s.mu.Lock()
		prep := s.headlessMovePrep
		s.headlessMovePrep = nil
		s.mu.Unlock()
		if prep != nil {
			reply.Interrupted = prep.Interrupted
			reply.LostWork = append([]shimwire.MoveControlLostWork(nil), prep.LostWork...)
		}
		reply.Status = "committed"
		s.sendMoveControlReply(ctrl, reply)

	default:
		reply.Status = "refused"
		reply.RefusalCode = "invalid_request"
		reply.RefusalMessage = fmt.Sprintf("unknown move control action %q", req.Action)
		s.sendMoveControlReply(ctrl, reply)
	}
}
