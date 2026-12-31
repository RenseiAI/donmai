package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// MoveSessionClass identifies whether a live session bound for cooperative
// session-move stop is headless or PTY-hosted.
type MoveSessionClass string

// Closed set of session classes supported by MoveSessionBinding.
const (
	MoveSessionClassHeadless MoveSessionClass = "headless"
	MoveSessionClassPTY      MoveSessionClass = "pty"
)

// MoveSessionBinding binds a running session on the daemon to its cooperative
// session-move stop surface, workarea root, and terminal status emitter.
type MoveSessionBinding struct {
	SessionID          string
	Class              MoveSessionClass
	WorkareaRoot       string
	Remote             string
	Handle             agent.Handle
	HeadlessController *runner.HeadlessMoveController
	Capabilities       agent.Capabilities
	CleanExitBytes     []byte
	HadTailEvents      bool
	// EmitTerminalStatus is invoked ONLY after the cooperative stop and git
	// move checkpoint push both succeed. It is never called on refusal.
	EmitTerminalStatus func(ctx context.Context, status string, res *StopForMoveResult) error
}

// Preserve the existing stop bound range for callers.
const maxMoveStopBound = math.MaxInt64 - 20*time.Second

// StopForMoveRequest configures Daemon.StopForMove.
type StopForMoveRequest struct {
	SessionID    string `json:"sessionId"`
	MoveID       string `json:"moveId"`
	WorkareaRoot string `json:"workareaRoot,omitempty"`
	Remote       string `json:"remote,omitempty"`
	// StopBound limits the wait for a safe point. Zero uses the default.
	StopBound time.Duration `json:"stopBound,omitempty"`
	// Timeout covers the entire move, including publication and stop.
	// Zero defaults to 180 seconds.
	Timeout time.Duration `json:"timeout,omitempty"`
	// PTYQuietInterval sets the required quiet period. Zero uses the default.
	PTYQuietInterval time.Duration `json:"ptyQuietInterval,omitempty"`
}

// StopForMoveResult records the completed cooperative move stop and pushed
// git move checkpoint metadata.
type StopForMoveResult struct {
	SessionID              string                        `json:"sessionId"`
	MoveID                 string                        `json:"moveId"`
	StopReason             shimwire.StopReason           `json:"stopReason"`
	TerminalStatus         string                        `json:"terminalStatus"`
	Checkpoint             worktree.MoveCheckpointResult `json:"checkpoint"`
	NotCrossed             []string                      `json:"notCrossed,omitempty"`
	LostWork               []agent.LostWorkItem          `json:"lostWork,omitempty"`
	SafePointSource        string                        `json:"safePointSource,omitempty"`
	CleanExitUsed          bool                          `json:"cleanExitUsed,omitempty"`
	UnsentInputNotCarried  bool                          `json:"unsentInputNotCarried,omitempty"`
	EscalatedToSignal      bool                          `json:"escalatedToSignal,omitempty"`
	Interrupted            bool                          `json:"interrupted,omitempty"`
	TranscriptCompleteness agent.TranscriptCompleteness  `json:"transcriptCompleteness,omitempty"`
	TranscriptEvents       []agent.Event                 `json:"-"`
	TranscriptGaps         []string                      `json:"transcriptGaps,omitempty"`
}

// RegisterMoveSession is an explicit in-process embedding seam that binds a
// live handle directly on the daemon for Daemon.StopForMove. Production
// multi-process sessions do not call this; they use the adopted-shim
// MoveControl handshake (prepare -> checkpoint -> commit/abort) over shimwire.
func (d *Daemon) RegisterMoveSession(binding *MoveSessionBinding) error {
	if d == nil {
		return errors.New("daemon: nil daemon")
	}
	if binding == nil || strings.TrimSpace(binding.SessionID) == "" {
		return errors.New("daemon: move session binding requires a session id")
	}
	if binding.Class != MoveSessionClassHeadless && binding.Class != MoveSessionClassPTY {
		return fmt.Errorf("daemon: unsupported move session class %q", binding.Class)
	}
	d.moveSessionsMu.Lock()
	defer d.moveSessionsMu.Unlock()
	if d.moveSessions == nil {
		d.moveSessions = make(map[string]*MoveSessionBinding)
	}
	d.moveSessions[binding.SessionID] = binding
	return nil
}

// UnregisterMoveSession removes a previously registered move session binding.
func (d *Daemon) UnregisterMoveSession(sessionID string) {
	if d == nil || sessionID == "" {
		return
	}
	d.moveSessionsMu.Lock()
	defer d.moveSessionsMu.Unlock()
	delete(d.moveSessions, sessionID)
}

func (d *Daemon) lookupMoveSession(sessionID string) (*MoveSessionBinding, bool) {
	d.moveSessionsMu.Lock()
	defer d.moveSessionsMu.Unlock()
	if d.moveSessions == nil {
		return nil, false
	}
	b, ok := d.moveSessions[sessionID]
	return b, ok
}

// StopForMove performs a cooperative StopReasonSessionMove stop on the
// specified running session, pushes a hardened git move checkpoint for every
// repository in its workarea to refs/donmai/move-checkpoints/<move-id>, and
// emits the terminal "moved" status only after both stop and checkpoint push
// succeed.
//
// In production, sessions owned via sessionshim (both interactive PTY shims
// and headless InProcessRunner shims) execute the 2-phase cooperative move
// control handshake (prepare -> checkpoint -> commit, with abort + unfreeze
// on checkpoint failure and checkpoint rollback on explicit refusal). Unbound
// sessions without cooperative move support are refused cleanly without
// pushing a checkpoint or terminating the predecessor.
func (d *Daemon) StopForMove(ctx context.Context, req StopForMoveRequest) (*StopForMoveResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if d == nil {
		return nil, &runner.MoveStopRefusalError{
			Code:    runner.MoveRefusalSessionNotRunning,
			Message: "daemon is nil",
		}
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" || strings.Contains(sessionID, "/") || strings.Contains(sessionID, "..") {
		return nil, &runner.MoveStopRefusalError{
			Code:    runner.MoveRefusalInvalidRequest,
			Message: "invalid session id",
		}
	}
	if err := worktree.ValidateMoveID(req.MoveID); err != nil {
		return nil, &runner.MoveStopRefusalError{
			Code:    runner.MoveRefusalInvalidRequest,
			Message: "invalid move id",
			Cause:   err,
		}
	}

	if req.Timeout == 0 {
		req.Timeout = movebudget.DefaultTimeout
	}
	if req.Timeout < 0 || req.StopBound < 0 || req.StopBound > min(req.Timeout, maxMoveStopBound) || req.PTYQuietInterval < 0 || req.PTYQuietInterval > req.Timeout {
		return nil, &runner.MoveStopRefusalError{Code: runner.MoveRefusalInvalidRequest, Message: "durations must be nonnegative and stopBoundMs and ptyQuietIntervalMs cannot exceed timeoutMs"}
	}
	// Hold the session ID through rollback, even after a shim aborts its
	// preparation or the runner replaces the binding.
	d.moveSessionsMu.Lock()
	if d.moveInProgress[sessionID] {
		d.moveSessionsMu.Unlock()
		return nil, &runner.MoveStopRefusalError{Code: runner.MoveRefusalInvalidRequest, Message: "move already in progress"}
	}
	if d.moveInProgress == nil {
		d.moveInProgress = make(map[string]bool)
	}
	d.moveInProgress[sessionID] = true
	d.moveSessionsMu.Unlock()
	defer func() {
		d.moveSessionsMu.Lock()
		delete(d.moveInProgress, sessionID)
		d.moveSessionsMu.Unlock()
	}()
	moveCtx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	// Short moves need time to publish and stop after waiting for quiet.
	if req.PTYQuietInterval == 0 {
		req.PTYQuietInterval = min(runner.DefaultPTYQuietInterval, movebudget.Remaining(moveCtx)/2)
	}
	var res *StopForMoveResult
	var err error
	if binding, ok := d.lookupMoveSession(sessionID); ok {
		res, err = d.stopBoundSessionForMove(moveCtx, sessionID, req, binding)
	} else {
		res, err = d.stopAdoptedShimForMove(moveCtx, ctx, sessionID, req)
	}
	if refusal, ok := err.(*runner.MoveStopRefusalError); ok && (errors.Is(moveCtx.Err(), context.DeadlineExceeded) || errors.Is(refusal, context.DeadlineExceeded)) {
		return nil, &runner.MoveStopRefusalError{Code: runner.MoveRefusalSafePointTimeout, Message: fmt.Sprintf("move timeout after %s", req.Timeout), Cause: refusal}
	}
	return res, err
}

func (d *Daemon) worktreeGitAuth() worktree.GitAuth {
	if d == nil || d.opts.GitAuth == nil {
		return nil
	}
	return worktree.GitAuth(d.opts.GitAuth)
}

func (d *Daemon) stopBoundSessionForMove(
	ctx context.Context,
	sessionID string,
	req StopForMoveRequest,
	binding *MoveSessionBinding,
) (*StopForMoveResult, error) {
	workareaRoot := req.WorkareaRoot
	if workareaRoot == "" {
		workareaRoot = binding.WorkareaRoot
	}
	remote := req.Remote
	if remote == "" {
		remote = binding.Remote
	}
	gitAuth := d.worktreeGitAuth()

	var checkpoint worktree.MoveCheckpointResult
	checkpointFn := func(chkCtx context.Context) error {
		if workareaRoot == "" {
			return nil
		}
		res, err := worktree.PublishMoveCheckpoint(chkCtx, workareaRoot, req.MoveID, worktree.CreateMoveCheckpointOptions{
			Remote:  remote,
			GitAuth: gitAuth,
		})
		if res != nil {
			checkpoint = *res
		}
		return err
	}

	out := &StopForMoveResult{
		SessionID:      sessionID,
		MoveID:         req.MoveID,
		StopReason:     shimwire.StopReasonSessionMove,
		TerminalStatus: "moved",
	}

	switch binding.Class {
	case MoveSessionClassPTY:
		ptyRes, err := runner.StopPTYForMove(ctx, binding.Handle, binding.Capabilities, runner.PTYMoveStopOptions{
			QuietInterval:  req.PTYQuietInterval,
			StopBound:      req.StopBound,
			CleanExitBytes: binding.CleanExitBytes,
			HadTailEvents:  binding.HadTailEvents,
			CheckpointFn:   checkpointFn,
		})
		if err != nil {
			if refusal, ok := err.(*runner.MoveStopRefusalError); ok {
				refusal.Cause = errors.Join(refusal.Cause, checkpoint.Rollback(ctx, gitAuth))
				return nil, err
			}
			return nil, moveCommitFailure(checkpoint, err)
		}
		out.SafePointSource = ptyRes.SafePointSource
		out.CleanExitUsed = ptyRes.CleanExitUsed
		out.UnsentInputNotCarried = true
		out.EscalatedToSignal = ptyRes.EscalatedToSignal
		out.TranscriptCompleteness = ptyRes.TranscriptCompleteness
		out.TranscriptEvents = ptyRes.TranscriptEvents
		out.TranscriptGaps = ptyRes.TranscriptGaps

	case MoveSessionClassHeadless:
		ctrl := binding.HeadlessController
		if ctrl == nil {
			ctrl = runner.NewHeadlessMoveController(binding.Handle, binding.Capabilities)
		}
		hlRes, err := ctrl.StopForMove(ctx, runner.HeadlessMoveStopOptions{
			StopBound:    req.StopBound,
			CheckpointFn: checkpointFn,
		})
		if err != nil {
			// Stop errors may wrap provider errors. Only a direct refusal is reversible.
			if refusal, ok := err.(*runner.MoveStopRefusalError); ok {
				refusal.Cause = errors.Join(refusal.Cause, checkpoint.Rollback(ctx, gitAuth))
				return nil, err
			}
			return nil, moveCommitFailure(checkpoint, err)
		}
		out.Interrupted = hlRes.Interrupted
		out.LostWork = hlRes.LostWork

	default:
		return nil, &runner.MoveStopRefusalError{
			Code:    runner.MoveRefusalInvalidRequest,
			Message: fmt.Sprintf("unsupported session class %q", binding.Class),
		}
	}

	out.Checkpoint = checkpoint
	out.NotCrossed = append([]string(nil), checkpoint.NotCrossed...)

	defer func() {
		d.moveSessionsMu.Lock()
		defer d.moveSessionsMu.Unlock()
		if d.moveSessions[sessionID] == binding {
			delete(d.moveSessions, sessionID)
		}
	}()
	if binding.EmitTerminalStatus != nil {
		if err := binding.EmitTerminalStatus(ctx, "moved", out); err != nil {
			return nil, moveCommitFailure(checkpoint, fmt.Errorf("daemon: emit terminal moved status: %w", err))
		}
	}

	return out, nil
}

type adoptedShimLookup struct {
	found     bool
	ambiguous bool
	entry     adoptedShim
}

func (d *Daemon) lookupAdoptedShimBySessionID(sessionID string) adoptedShimLookup {
	if d.shims == nil {
		return adoptedShimLookup{}
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	var matches []adoptedShim
	for id, entry := range d.shims.adopted {
		if id.SessionID == sessionID && entry.controller != nil {
			matches = append(matches, entry)
		}
	}
	if len(matches) == 0 {
		return adoptedShimLookup{}
	}
	if len(matches) > 1 {
		return adoptedShimLookup{ambiguous: true}
	}
	return adoptedShimLookup{found: true, entry: matches[0]}
}

func (d *Daemon) stopAdoptedShimForMove(ctx, caller context.Context, sessionID string, req StopForMoveRequest) (*StopForMoveResult, error) {
	lookup := d.lookupAdoptedShimBySessionID(sessionID)
	if lookup.ambiguous {
		return nil, &runner.MoveStopRefusalError{
			Code:    runner.MoveRefusalInvalidRequest,
			Message: fmt.Sprintf("session %q is ambiguous across organizations", sessionID),
		}
	}
	if !lookup.found {
		if d.sessionRunningHere(sessionID) {
			return nil, &runner.MoveStopRefusalError{
				Code:    runner.MoveRefusalNotSupported,
				Message: fmt.Sprintf("session %q has no cooperative session-move controller; refusing without checkpointing or stopping", sessionID),
			}
		}
		return nil, &runner.MoveStopRefusalError{
			Code:    runner.MoveRefusalSessionNotRunning,
			Message: fmt.Sprintf("session %q is not running on this daemon", sessionID),
		}
	}

	ctrl := lookup.entry.controller
	workareaRoot := resolveAdoptedShimWorkareaRoot(req.WorkareaRoot, lookup.entry)
	gitAuth := d.worktreeGitAuth()

	abortPrepared := func(prepareID uint64) {
		// Release input first, retaining time for leased rollback.
		end, _ := ctx.Deadline()
		cleanup, finish := context.WithDeadline(context.WithoutCancel(ctx), end)
		defer finish()
		abortCtx, cancelAbort := movebudget.Phase(cleanup, 2)
		defer cancelAbort()
		reply, err := ctrl.MoveControl(abortCtx, shimwire.MoveControl{Action: shimwire.MoveControlAbort, PrepareID: prepareID, TimeoutNanos: int64(movebudget.Remaining(abortCtx))})
		if err != nil || reply.Status != "aborted" {
			_ = ctrl.Close()
		}
	}

	// Phase 1: Prepare on the live shim (PTY safe-point wait + input freeze;
	// headless stop new turns + active tool wait + quiesce/interrupt).
	prep, err := ctrl.MoveControl(ctx, shimwire.MoveControl{
		Action:             shimwire.MoveControlPrepare,
		StopBoundNanos:     int64(req.StopBound),
		QuietIntervalNanos: int64(req.PTYQuietInterval),
		TimeoutNanos:       int64(movebudget.Remaining(ctx)),
	})
	if err != nil {
		if prep.RequestID != 0 && !errors.Is(err, sessionshim.ErrMoveControlUnsupported) {
			abortPrepared(prep.RequestID)
		}
		code := runner.MoveRefusalSessionNotRunning
		if errors.Is(err, sessionshim.ErrMoveControlUnsupported) {
			code = runner.MoveRefusalNotSupported
		}
		return nil, &runner.MoveStopRefusalError{
			Code:    code,
			Message: "shim rejected cooperative move-stop prepare; predecessor left running",
			Cause:   err,
		}
	}
	if prep.Status != "prepared" {
		code := runner.MoveStopRefusalCode(prep.RefusalCode)
		if code == "" {
			code = runner.MoveRefusalNotSupported
		}
		msg := prep.RefusalMessage
		if code == runner.MoveRefusalSafePointTimeout {
			msg = fmt.Sprintf("%s (move timeout %s)", msg, req.Timeout)
		}
		if msg == "" {
			msg = "shim refused cooperative move-stop prepare"
		}
		return nil, &runner.MoveStopRefusalError{
			Code:    code,
			Message: msg,
		}
	}

	// Phase 2: Capture and push the hardened git move checkpoint while the
	// predecessor is at a safe point with input frozen / quiesced.
	var checkpoint worktree.MoveCheckpointResult
	if workareaRoot != "" {
		res, chkErr := worktree.PublishMoveCheckpoint(ctx, workareaRoot, req.MoveID, worktree.CreateMoveCheckpointOptions{
			Remote:  req.Remote,
			GitAuth: gitAuth,
		})
		if chkErr != nil {
			abortPrepared(prep.RequestID)
			if res != nil {
				chkErr = errors.Join(chkErr, res.Rollback(ctx, gitAuth))
			}
			return nil, &runner.MoveStopRefusalError{
				Code:    runner.MoveRefusalCheckpointPushFailed,
				Message: "move checkpoint push failed; predecessor left running",
				Cause:   chkErr,
			}
		}
		checkpoint = *res
	}

	// A caller may withdraw until commit is sent. After that, only an
	// explicit refusal proves it is safe to remove the checkpoint.
	refuseBeforeCommit := func(cause error) (*StopForMoveResult, error) {
		abortPrepared(prep.RequestID)
		cause = errors.Join(cause, checkpoint.Rollback(ctx, gitAuth))
		return nil, &runner.MoveStopRefusalError{Code: runner.MoveRefusalSafePointTimeout, Message: "move cancelled before commit", Cause: cause}
	}
	if err := caller.Err(); err != nil {
		return refuseBeforeCommit(err)
	}
	deadline, _ := ctx.Deadline()
	commitCtx, cancelCommit := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancelCommit()
	commit, err := ctrl.MoveControl(commitCtx, shimwire.MoveControl{
		Action:       shimwire.MoveControlCommit,
		PrepareID:    prep.RequestID,
		TimeoutNanos: int64(movebudget.Remaining(commitCtx)),
	})
	if err != nil {
		if commit.RequestID == 0 {
			return refuseBeforeCommit(err)
		}
		return nil, moveCommitFailure(checkpoint, err)
	}
	if commit.Status != "committed" {
		if commit.Status != "refused" {
			return nil, moveCommitFailure(checkpoint, fmt.Errorf("shim status %q: %s", commit.Status, commit.RefusalMessage))
		}
		abortPrepared(prep.RequestID)
		rollbackErr := checkpoint.Rollback(ctx, gitAuth)
		msg := "shim refused cooperative move-stop commit"
		if commit.RefusalMessage != "" {
			msg = commit.RefusalMessage
		}
		code := runner.MoveRefusalSessionNotRunning
		if commit.RefusalCode != "" {
			code = runner.MoveStopRefusalCode(commit.RefusalCode)
		}
		return nil, &runner.MoveStopRefusalError{
			Code:    code,
			Message: msg,
			Cause:   rollbackErr,
		}
	}

	lostSource := commit.LostWork
	if len(lostSource) == 0 {
		lostSource = prep.LostWork
	}
	var lostWork []agent.LostWorkItem
	if len(lostSource) > 0 {
		lostWork = make([]agent.LostWorkItem, 0, len(lostSource))
		for _, lw := range lostSource {
			lostWork = append(lostWork, agent.LostWorkItem{
				Kind:      lw.Kind,
				ToolUseID: lw.ToolUseID,
				ToolName:  lw.ToolName,
				Reason:    lw.Reason,
			})
		}
	}

	return &StopForMoveResult{
		SessionID:              sessionID,
		MoveID:                 req.MoveID,
		StopReason:             shimwire.StopReasonSessionMove,
		TerminalStatus:         "moved",
		Checkpoint:             checkpoint,
		NotCrossed:             append([]string(nil), checkpoint.NotCrossed...),
		LostWork:               lostWork,
		SafePointSource:        prep.SafePointSource,
		CleanExitUsed:          commit.CleanExitUsed,
		UnsentInputNotCarried:  prep.SafePointSource != "",
		EscalatedToSignal:      commit.EscalatedToSignal,
		Interrupted:            prep.Interrupted || commit.Interrupted,
		TranscriptCompleteness: agent.TranscriptCompleteness(commit.TranscriptCompleteness),
		TranscriptGaps:         append([]string(nil), commit.TranscriptGaps...),
	}, nil
}

func resolveAdoptedShimWorkareaRoot(explicit string, entry adoptedShim) string {
	for _, candidate := range []string{
		explicit,
		entry.controller.WorkareaRoot(),
		entry.controller.Hello().WorkareaPath,
		entry.handle.WorkareaRoot,
		entry.handle.WorktreePath,
	} {
		if candidate != "" {
			return candidate
		}
	}
	return ""
}

// MoveCommitError means the predecessor may have ended. CheckpointRef
// identifies the retained recovery point when a checkpoint was pushed.
type MoveCommitError struct {
	CheckpointRef string
	Cause         error
}

func (e *MoveCommitError) Error() string {
	if e.CheckpointRef == "" {
		return fmt.Sprintf("move commit failed: %v", e.Cause)
	}
	return fmt.Sprintf("move commit failed; checkpoint retained at %s: %v", e.CheckpointRef, e.Cause)
}

func moveCommitFailure(checkpoint worktree.MoveCheckpointResult, err error) error {
	failure := &MoveCommitError{Cause: err}
	if len(checkpoint.Repos) > 0 {
		failure.CheckpointRef = checkpoint.Repos[0].CheckpointRef
	}
	return failure
}

// MaterializeFromMoveCheckpoint materializes a fresh successor repository from
// a pushed move checkpoint ref with its original work branch restored and all
// uncommitted changes replayed as uncommitted working-tree state.
func (d *Daemon) MaterializeFromMoveCheckpoint(
	ctx context.Context,
	spec worktree.MaterializeMoveCheckpointSpec,
) (*worktree.MaterializeMoveCheckpointResult, error) {
	if spec.GitAuth == nil {
		spec.GitAuth = d.worktreeGitAuth()
	}
	return worktree.MaterializeFromMoveCheckpoint(ctx, spec)
}

// MaterializeWorkareaFromMoveCheckpoint materializes every repository recorded
// in checkpoint under targetRoot.
func (d *Daemon) MaterializeWorkareaFromMoveCheckpoint(
	ctx context.Context,
	targetRoot string,
	checkpoint *worktree.MoveCheckpointResult,
) ([]worktree.MaterializeMoveCheckpointResult, error) {
	return worktree.MaterializeWorkareaFromMoveCheckpoint(ctx, targetRoot, checkpoint, d.worktreeGitAuth())
}

// DeleteMoveCheckpoint deletes refs/donmai/move-checkpoints/<moveID> from
// remoteURL (for example on move-chain end).
func (d *Daemon) DeleteMoveCheckpoint(ctx context.Context, remoteURL, moveID string) error {
	return worktree.DeleteMoveCheckpointWithOptions(ctx, remoteURL, moveID, worktree.DeleteMoveCheckpointOptions{
		GitAuth: d.worktreeGitAuth(),
	})
}

// Read scalar tokens directly so case folding and duplicate keys cannot
// change a stop request. Reading through EOF also checks the size limit.
func decodeMoveStop(r io.Reader, req *StopForMoveRequest) error {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errors.New("expected a JSON object")
	}
	seen := make(map[string]bool)
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] {
			return errors.New("invalid or duplicate move-stop key")
		}
		seen[name] = true
		value, err := dec.Token()
		if err != nil {
			return err
		}
		var dest *time.Duration
		minMS, maxMS := int64(0), int64(math.MaxInt64/time.Millisecond)
		switch name {
		case "moveId", "remote":
			str, ok := value.(string)
			if !ok {
				return fmt.Errorf("%s must be a string", name)
			}
			if name == "moveId" {
				req.MoveID = str
			} else {
				req.Remote = str
			}
			continue
		case "stopBoundMs":
			dest = &req.StopBound
			maxMS = int64(maxMoveStopBound / time.Millisecond)
		case "ptyQuietIntervalMs":
			dest = &req.PTYQuietInterval
		case "timeoutMs":
			dest = &req.Timeout
			minMS = 1
		default:
			return fmt.Errorf("unknown move-stop key %q", name)
		}
		number, ok := value.(json.Number)
		ms, err := number.Int64()
		if !ok || err != nil || ms < minMS || ms > maxMS {
			return fmt.Errorf("%s must be an integer between %d and %d milliseconds", name, minMS, maxMS)
		}
		*dest = time.Duration(ms) * time.Millisecond
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return errors.New("incomplete move-stop object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data after move-stop object")
	}
	return nil
}

type moveStopHTTPRefusal struct {
	Error   string                     `json:"error"`
	Code    runner.MoveStopRefusalCode `json:"code"`
	Message string                     `json:"message"`
}

// handleSessionMoveStop serves POST /api/daemon/sessions/<id>/move-stop.
// The workarea root is always resolved from daemon-owned session state (never
// from untrusted HTTP input), and moveId is strictly validated against the
// ref-safe allowlist.
func (s *Server) handleSessionMoveStop(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if id == "" || strings.Contains(id, "/") || strings.Contains(id, "..") {
		http.NotFound(w, r)
		return
	}
	req := StopForMoveRequest{SessionID: id}
	if err := decodeMoveStop(http.MaxBytesReader(w, r.Body, 1<<16), &req); err != nil {
		writeJSON(w, http.StatusBadRequest, &moveStopHTTPRefusal{Error: "invalid move-stop request", Code: runner.MoveRefusalInvalidRequest, Message: err.Error()})
		return
	}
	// Apply the move budget in place of the server's shorter write timeout.
	if req.Timeout == 0 {
		req.Timeout = movebudget.DefaultTimeout
	}
	deadline := time.Now().Add(req.Timeout)
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		http.Error(w, "cannot extend move response deadline", http.StatusInternalServerError)
		return
	}
	// Leave time to write the response under the same HTTP deadline.
	request, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	move, finish := movebudget.Phase(request, 20)
	defer finish()
	res, err := s.daemon.StopForMove(move, req)
	if err != nil {
		var refusal *runner.MoveStopRefusalError
		if errors.As(err, &refusal) {
			status := http.StatusConflict
			switch refusal.Code {
			case runner.MoveRefusalInvalidRequest:
				status = http.StatusBadRequest
			case runner.MoveRefusalSessionNotRunning:
				status = http.StatusNotFound
			}
			writeJSON(w, status, &moveStopHTTPRefusal{
				Error:   refusal.Error(),
				Code:    refusal.Code,
				Message: refusal.Message,
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}
