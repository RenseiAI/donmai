package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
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

// StopForMoveRequest configures Daemon.StopForMove.
type StopForMoveRequest struct {
	SessionID        string        `json:"sessionId"`
	MoveID           string        `json:"moveId"`
	WorkareaRoot     string        `json:"workareaRoot,omitempty"`
	Remote           string        `json:"remote,omitempty"`
	StopBound        time.Duration `json:"stopBound,omitempty"`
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
// on checkpoint failure and checkpoint rollback on commit failure). Unbound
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

	if binding, hasBinding := d.lookupMoveSession(sessionID); hasBinding {
		return d.stopBoundSessionForMove(ctx, sessionID, req, binding)
	}
	return d.stopAdoptedShimForMove(ctx, sessionID, req)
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
	workareaRoot := strings.TrimSpace(req.WorkareaRoot)
	if workareaRoot == "" {
		workareaRoot = strings.TrimSpace(binding.WorkareaRoot)
	}
	remote := strings.TrimSpace(req.Remote)
	if remote == "" {
		remote = strings.TrimSpace(binding.Remote)
	}
	gitAuth := d.worktreeGitAuth()

	var checkpoint worktree.MoveCheckpointResult
	checkpointFn := func(chkCtx context.Context) error {
		if workareaRoot == "" {
			return nil
		}
		res, err := worktree.CreateMoveCheckpoint(chkCtx, workareaRoot, req.MoveID, worktree.CreateMoveCheckpointOptions{
			Remote:  remote,
			GitAuth: gitAuth,
		})
		if err != nil {
			return err
		}
		checkpoint = *res
		return nil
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
			rollbackMoveCheckpoint(ctx, checkpoint, gitAuth)
			return nil, err
		}
		out.SafePointSource = ptyRes.SafePointSource
		out.CleanExitUsed = ptyRes.CleanExitUsed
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
			rollbackMoveCheckpoint(ctx, checkpoint, gitAuth)
			return nil, err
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

	if binding.EmitTerminalStatus != nil {
		if err := binding.EmitTerminalStatus(ctx, "moved", out); err != nil {
			return nil, fmt.Errorf("daemon: emit terminal moved status: %w", err)
		}
	}
	d.UnregisterMoveSession(sessionID)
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

func (d *Daemon) stopAdoptedShimForMove(ctx context.Context, sessionID string, req StopForMoveRequest) (*StopForMoveResult, error) {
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

	abortPrepared := func() {
		abortCtx, cancelAbort := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelAbort()
		_, _ = ctrl.MoveControl(abortCtx, shimwire.MoveControl{Action: shimwire.MoveControlAbort})
	}

	// Phase 1: Prepare on the live shim (PTY safe-point wait + input freeze;
	// headless stop new turns + active tool wait + quiesce/interrupt).
	prep, err := ctrl.MoveControl(ctx, shimwire.MoveControl{
		Action:             shimwire.MoveControlPrepare,
		StopBoundNanos:     int64(req.StopBound),
		QuietIntervalNanos: int64(req.PTYQuietInterval),
	})
	if err != nil {
		// If ctx cancelled around the time the shim finished preparing, send a
		// detached Abort so the shim never stays frozen or quiesced.
		if ctx.Err() != nil {
			abortPrepared()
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
		res, chkErr := worktree.CreateMoveCheckpoint(ctx, workareaRoot, req.MoveID, worktree.CreateMoveCheckpointOptions{
			Remote:  req.Remote,
			GitAuth: gitAuth,
		})
		if chkErr != nil {
			abortPrepared()
			return nil, &runner.MoveStopRefusalError{
				Code:    runner.MoveRefusalCheckpointPushFailed,
				Message: "move checkpoint push failed; predecessor left running with input unfrozen",
				Cause:   chkErr,
			}
		}
		checkpoint = *res
	}

	// Phase 3: Commit the cooperative stop (PTY clean exit + transcript read;
	// headless StopWithReason + reap). On ANY commit failure or context
	// cancellation, abort the prepared move with a detached context AND roll
	// back pushed checkpoint refs so the predecessor never remains frozen.
	commit, err := ctrl.MoveControl(ctx, shimwire.MoveControl{
		Action:         shimwire.MoveControlCommit,
		StopBoundNanos: int64(req.StopBound),
	})
	if err != nil || commit.Status != "committed" {
		abortPrepared()
		rollbackMoveCheckpoint(ctx, checkpoint, gitAuth)
		msg := "cooperative move-stop commit failed after checkpoint push; predecessor unfrozen and checkpoint refs rolled back"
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
			Cause:   err,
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
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func rollbackMoveCheckpoint(ctx context.Context, checkpoint worktree.MoveCheckpointResult, gitAuth worktree.GitAuth) {
	if checkpoint.MoveID == "" || len(checkpoint.Repos) == 0 {
		return
	}
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	for _, repo := range checkpoint.Repos {
		if repo.RemoteURL != "" {
			_ = worktree.DeleteMoveCheckpointWithOptions(rollbackCtx, repo.RemoteURL, checkpoint.MoveID, worktree.DeleteMoveCheckpointOptions{
				GitAuth: gitAuth,
			})
		}
	}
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

type moveStopHTTPRequest struct {
	MoveID             string `json:"moveId"`
	Remote             string `json:"remote,omitempty"`
	StopBoundMs        int64  `json:"stopBoundMs,omitempty"`
	PTYQuietIntervalMs int64  `json:"ptyQuietIntervalMs,omitempty"`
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
	var body moveStopHTTPRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, &moveStopHTTPRefusal{
			Error:   "invalid move-stop request",
			Code:    runner.MoveRefusalInvalidRequest,
			Message: err.Error(),
		})
		return
	}
	req := StopForMoveRequest{
		SessionID: id,
		MoveID:    body.MoveID,
		Remote:    body.Remote,
	}
	if body.StopBoundMs > 0 {
		req.StopBound = time.Duration(body.StopBoundMs) * time.Millisecond
	}
	if body.PTYQuietIntervalMs > 0 {
		req.PTYQuietInterval = time.Duration(body.PTYQuietIntervalMs) * time.Millisecond
	}
	res, err := s.daemon.StopForMove(r.Context(), req)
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
