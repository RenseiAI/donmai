package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// Preserve the existing stop bound range for callers.
const maxMoveStopBound = math.MaxInt64 - 20*time.Second

// finalCaptureRepeats is how often the final capture is repeated while nothing
// but change times differs. More than one is normal. After a program that ended
// with an error the runner changes the Git directory in two steps: it removes its
// commit credit, and git status for its own checkpoint writes the index. Each can
// fall into another capture, and an open editor can add one.
const finalCaptureRepeats = 4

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
	// ExitGraceMs is the TERM wait. Nil defaults to five seconds, zero skips waiting.
	ExitGraceMs *int64 `json:"exitGraceMs,omitempty"`
	// FinalCaptureReserve defaults to the smaller of 20 seconds and half the timeout.
	FinalCaptureReserve time.Duration `json:"finalCaptureReserve,omitempty"`
	// PTYQuietInterval sets the required quiet period. Zero uses the default.
	PTYQuietInterval time.Duration `json:"ptyQuietInterval,omitempty"`
}

// StopForMoveResult records the completed cooperative move stop and pushed
// git move checkpoint metadata.
type StopForMoveResult struct {
	ExitGraceMs           *int64                        `json:"exitGraceMs,omitempty"`
	Warning               string                        `json:"warning,omitempty"`
	FinalCaptureReserveMs int64                         `json:"finalCaptureReserveMs"`
	SessionID             string                        `json:"sessionId"`
	MoveID                string                        `json:"moveId"`
	StopReason            shimwire.StopReason           `json:"stopReason"`
	TerminalStatus        string                        `json:"terminalStatus"`
	Checkpoint            worktree.MoveCheckpointResult `json:"checkpoint"`
	// KeptCheckpoints are references of this session's moves, this one and
	// earlier ones, that stay on the remote until a person removes them.
	KeptCheckpoints        []worktree.KeptMoveCheckpoint `json:"keptCheckpoints,omitempty"`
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
	if req.FinalCaptureReserve < 0 || req.FinalCaptureReserve >= req.Timeout {
		return nil, &runner.MoveStopRefusalError{Code: runner.MoveRefusalInvalidRequest, Message: "finalCaptureReserveMs must be nonnegative and below timeoutMs"}
	}
	if req.ExitGraceMs != nil && (*req.ExitGraceMs < 0 || *req.ExitGraceMs > math.MaxInt64/int64(time.Millisecond) || time.Duration(*req.ExitGraceMs)*time.Millisecond >= req.Timeout) {
		return nil, &runner.MoveStopRefusalError{Code: runner.MoveRefusalInvalidRequest, Message: "exitGraceMs must be nonnegative and below timeoutMs"}
	}
	if req.FinalCaptureReserve == 0 {
		req.FinalCaptureReserve = min(20*time.Second, req.Timeout/2).Truncate(time.Millisecond)
	}
	// Hold the session ID through rollback, even after a shim aborts preparation.
	d.moveInProgressMu.Lock()
	if d.moveInProgress[sessionID] {
		d.moveInProgressMu.Unlock()
		return nil, &runner.MoveStopRefusalError{Code: runner.MoveRefusalInvalidRequest, Message: "move already in progress"}
	}
	if d.moveInProgress == nil {
		d.moveInProgress = make(map[string]bool)
	}
	d.moveInProgress[sessionID] = true
	d.moveInProgressMu.Unlock()
	defer func() {
		d.moveInProgressMu.Lock()
		delete(d.moveInProgress, sessionID)
		d.moveInProgressMu.Unlock()
	}()
	moveCtx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	// Short moves need time to publish and stop after waiting for quiet.
	if req.PTYQuietInterval == 0 {
		req.PTYQuietInterval = min(runner.DefaultPTYQuietInterval, movebudget.Remaining(moveCtx)/2)
	}
	res, err := d.stopAdoptedShimForMove(moveCtx, ctx, sessionID, req)
	if res != nil {
		res.FinalCaptureReserveMs = req.FinalCaptureReserve.Milliseconds()
	}
	refusal, _ := err.(*runner.MoveStopRefusalError)
	var kept []worktree.KeptMoveCheckpoint
	if res != nil {
		kept = res.Checkpoint.KeptCheckpoints
	} else if refusal != nil {
		kept, refusal.KeptCheckpoints = refusal.KeptCheckpoints, nil
	}
	kept = d.rememberKeptMoves(sessionID, kept)
	if refusal != nil && (errors.Is(moveCtx.Err(), context.DeadlineExceeded) || errors.Is(refusal, context.DeadlineExceeded)) {
		refusal = &runner.MoveStopRefusalError{Code: runner.MoveRefusalSafePointTimeout, Message: fmt.Sprintf("move timeout after %s", req.Timeout), Cause: refusal}
		err = refusal
	}
	if refusal != nil {
		refusal.KeptCheckpoints = kept
	}
	if res != nil && len(kept) > 0 {
		res.KeptCheckpoints = kept
		// Each entry ends with a command, so no full stop follows it.
		text := "Checkpoints kept until a person removes them"
		for _, k := range kept {
			text += "; " + k.String()
		}
		res.Warning = strings.TrimSpace(res.Warning + " " + text)
		if err != nil {
			err = fmt.Errorf("%w. %s", err, text)
		}
	}
	return res, err
}

// rememberKeptMoves adds to the kept checkpoints of a session and returns all.
func (d *Daemon) rememberKeptMoves(sessionID string, added []worktree.KeptMoveCheckpoint) []worktree.KeptMoveCheckpoint {
	d.moveInProgressMu.Lock()
	defer d.moveInProgressMu.Unlock()
	if len(added) > 0 {
		if d.keptMoves == nil {
			d.keptMoves = make(map[string][]worktree.KeptMoveCheckpoint)
		}
		for _, k := range added {
			if !slices.ContainsFunc(d.keptMoves[sessionID], func(old worktree.KeptMoveCheckpoint) bool {
				return old.RemoteURL == k.RemoteURL && old.Ref == k.Ref && old.SHA == k.SHA
			}) {
				d.keptMoves[sessionID] = append(d.keptMoves[sessionID], k)
			}
		}
	}
	return slices.Clone(d.keptMoves[sessionID])
}

func (d *Daemon) worktreeGitAuth() worktree.GitAuth {
	if d == nil || d.opts.GitAuth == nil {
		return nil
	}
	return worktree.GitAuth(d.opts.GitAuth)
}

func (d *Daemon) publishMoveCheckpoint(ctx context.Context, root, id string, opts worktree.CreateMoveCheckpointOptions) (*worktree.MoveCheckpointResult, error) {
	publish := d.movePublish
	if publish == nil {
		publish = worktree.PublishMoveCheckpoint
	}
	res, err := publish(ctx, root, id, opts)
	if err == nil && res == nil {
		return nil, errors.New("missing move checkpoint result")
	}
	return res, err
}

func unknownMoveFolder() error {
	return &runner.MoveStopRefusalError{Code: runner.MoveRefusalCheckpointPushFailed, Message: "cannot resolve the session work folder; predecessor left running"}
}

type adoptedShimLookup struct {
	found     bool
	ambiguous bool
	entry     adoptedShim
}

// Hold this exact controller through the final capture. The terminal
// event can arrive before the peer sends its move commit reply.
func (d *Daemon) claimAdoptedShimForMove(sessionID string, done <-chan struct{}) adoptedShimLookup {
	if d.shims == nil {
		return adoptedShimLookup{}
	}
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	var match sessionshim.Identity
	var lookup adoptedShimLookup
	for id, entry := range d.shims.adopted {
		if id.SessionID == sessionID && entry.controller != nil && !entry.terminal {
			if lookup.found {
				return adoptedShimLookup{ambiguous: true}
			}
			match = id
			lookup = adoptedShimLookup{found: true, entry: entry}
		}
	}
	if lookup.found {
		lookup.entry.moveDone = done
		d.shims.adopted[match] = lookup.entry
	}
	return lookup
}

func (d *Daemon) stopAdoptedShimForMove(ctx, caller context.Context, sessionID string, req StopForMoveRequest) (*StopForMoveResult, error) {
	done := make(chan struct{})
	defer close(done)
	lookup := d.claimAdoptedShimForMove(sessionID, done)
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
	if workareaRoot == "" {
		return nil, unknownMoveFolder()
	}
	if ctrl.Hello().Extensions.Values[shimwire.ExtMoveGroupExit] != "1" {
		return nil, &runner.MoveStopRefusalError{Code: runner.MoveRefusalNotSupported, Message: "shim cannot prove process group exit; the session must end once after the host update before moves are supported"}
	}
	if ctrl.Hello().Extensions.Values[shimwire.ExtMoveExitGrace] != "1" {
		req.ExitGraceMs = nil
	} else if req.ExitGraceMs == nil {
		req.ExitGraceMs = new(int64(5000))
	}
	return d.moveWithPeer(ctx, caller, sessionID, req, workareaRoot, ctrl)
}

type movePeer interface {
	MoveControl(context.Context, shimwire.MoveControl) (shimwire.MoveControl, error)
	Close() error
}

func (d *Daemon) moveWithPeer(ctx, caller context.Context, sessionID string, req StopForMoveRequest, workareaRoot string, ctrl movePeer) (*StopForMoveResult, error) {
	workareaRoot = filepath.Clean(workareaRoot)
	folder, err := os.OpenFile(workareaRoot, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, &runner.MoveStopRefusalError{Code: runner.MoveRefusalCheckpointPushFailed, Message: "cannot open session work folder as a readable directory without a final symlink; predecessor left running", Cause: err}
	}
	defer func() { _ = folder.Close() }()
	// The first capture fills it. It stays open until the final one is compared.
	folders := &worktree.HeldFolders{}
	defer folders.Close()
	gitAuth := d.worktreeGitAuth()
	// A refused move removes its checkpoint only while every folder that it was
	// read from is still in place. Otherwise it can be the only copy of the work.
	drop := func(res *worktree.MoveCheckpointResult) ([]worktree.KeptMoveCheckpoint, error) {
		if res == nil {
			return nil, nil
		}
		// The second check follows the session's own path, which can lead
		// through a link to another folder by now.
		if err := errors.Join(folders.Check(), (worktree.CreateMoveCheckpointOptions{Workarea: folder}).CheckWorkarea(workareaRoot)); err != nil {
			return res.Keep("the move was refused and a folder was replaced or is gone"), err
		}
		return nil, res.Rollback(ctx, gitAuth)
	}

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
	opts := worktree.CreateMoveCheckpointOptions{Workarea: folder, Folders: folders, Remote: req.Remote, GitAuth: gitAuth}
	res, chkErr := d.publishMoveCheckpoint(ctx, workareaRoot, req.MoveID, opts)
	if chkErr == nil {
		chkErr = opts.CheckWorkarea(workareaRoot)
	}
	if chkErr == nil {
		chkErr = folders.Check()
	}
	if chkErr != nil {
		abortPrepared(prep.RequestID)
		kept, err := drop(res)
		return nil, &runner.MoveStopRefusalError{
			Code:            runner.MoveRefusalCheckpointPushFailed,
			Message:         "move checkpoint push failed; predecessor left running",
			Cause:           errors.Join(chkErr, err),
			KeptCheckpoints: kept,
		}
	}
	checkpoint := *res

	// A caller may withdraw until commit is sent. After that, only an
	// explicit refusal proves it is safe to remove the checkpoint.
	refuseBeforeCommit := func(cause error) (*StopForMoveResult, error) {
		abortPrepared(prep.RequestID)
		kept, err := drop(&checkpoint)
		return nil, &runner.MoveStopRefusalError{Code: runner.MoveRefusalSafePointTimeout, Message: "move cancelled before commit", Cause: errors.Join(cause, err), KeptCheckpoints: kept}
	}
	if err := caller.Err(); err != nil {
		return refuseBeforeCommit(err)
	}
	deadline, _ := ctx.Deadline()
	commitCtx, cancelCommit := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancelCommit()
	out := &StopForMoveResult{SessionID: sessionID, MoveID: req.MoveID, StopReason: shimwire.StopReasonSessionMove, Checkpoint: checkpoint}
	commit, err := ctrl.MoveControl(commitCtx, shimwire.MoveControl{
		Action:                shimwire.MoveControlCommit,
		FinalCaptureReserveMs: req.FinalCaptureReserve.Milliseconds(),
		ExitGraceMs:           req.ExitGraceMs,
		PrepareID:             prep.RequestID,
		TimeoutNanos:          int64(movebudget.Remaining(commitCtx)),
	})
	if err != nil {
		if commit.RequestID == 0 {
			return refuseBeforeCommit(err)
		}
		return d.finishMove(commitCtx, workareaRoot, opts, out, err)
	}
	out.ExitGraceMs = commit.ExitGraceMs
	out.EscalatedToSignal = commit.EscalatedToSignal
	if req.ExitGraceMs == nil {
		out.Warning = "Older shim uses its own exit grace and may not report forced kills."
	}
	if commit.EscalatedToSignal {
		out.Warning = strings.TrimSpace(out.Warning + " Stop escalated to a signal. Files may be half written.")
	}
	if commit.Status != "committed" {
		if commit.Status != "refused" {
			return d.finishMove(commitCtx, workareaRoot, opts, out, fmt.Errorf("shim status %q: %s", commit.Status, commit.RefusalMessage))
		}
		abortPrepared(prep.RequestID)
		kept, dropErr := drop(&checkpoint)
		msg := "shim refused cooperative move-stop commit"
		if commit.RefusalMessage != "" {
			msg = commit.RefusalMessage
		}
		code := runner.MoveRefusalSessionNotRunning
		if commit.RefusalCode != "" {
			code = runner.MoveStopRefusalCode(commit.RefusalCode)
		}
		return nil, &runner.MoveStopRefusalError{
			Code:            code,
			Message:         msg,
			Cause:           dropErr,
			KeptCheckpoints: kept,
		}
	}

	if !commit.GroupExited {
		return d.finishMove(commitCtx, workareaRoot, opts, out, errors.New("shim did not prove process group exit"))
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

	out.LostWork = lostWork
	out.SafePointSource = prep.SafePointSource
	out.CleanExitUsed = commit.CleanExitUsed
	out.UnsentInputNotCarried = prep.SafePointSource != ""
	out.Interrupted = prep.Interrupted || commit.Interrupted
	out.TranscriptCompleteness = agent.TranscriptCompleteness(commit.TranscriptCompleteness)
	out.TranscriptGaps = append([]string(nil), commit.TranscriptGaps...)
	return d.finishMove(commitCtx, workareaRoot, opts, out, nil)
}

// finishMove is the only path to moved. A nil stop error means that the
// runner or shim proved group exit. Preserve the recovery refs on every error.
func (d *Daemon) finishMove(ctx context.Context, root string, opts worktree.CreateMoveCheckpointOptions, out *StopForMoveResult, cause error) (*StopForMoveResult, error) {
	folderErr := opts.Folders.Check()
	if cause == nil && folderErr == nil {
		// After the irreversible stop, caller cancellation must not strand late writes.
		deadline, _ := ctx.Deadline()
		finalCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
		defer cancel()
		refresh := d.moveRefresh
		if refresh == nil {
			refresh = worktree.RefreshMoveCheckpoint
		}
		out.Checkpoint, cause = refresh(finalCtx, root, out.Checkpoint, opts)
		// Something was created or deleted beside the files that were read, for
		// example the lock file of a git status. Any other result is final.
		for n := 0; n < finalCaptureRepeats && errors.Is(cause, worktree.ErrMoveFolderTouched); n++ {
			out.Checkpoint, cause = refresh(finalCtx, root, out.Checkpoint, opts)
		}
		if cause == nil {
			cause = opts.CheckWorkarea(root)
		}
	}
	if folderErr == nil {
		folderErr = opts.Folders.Check()
	}
	var replaced *worktree.MoveFolderError
	if folderErr != nil && !errors.As(cause, &replaced) {
		cause = errors.Join(cause, folderErr)
	}
	out.NotCrossed = append([]string(nil), out.Checkpoint.NotCrossed...)
	if cause != nil {
		detail := "later changes are only in the work folder on this host; folder kept"
		switch known := errors.As(cause, &replaced); {
		case known && replaced.RepoPath != "":
			detail = "a repository was replaced, is gone or is new; later changes may be missing"
		case known || folderErr != nil || opts.CheckWorkarea(root) != nil:
			detail = "work folder unavailable; later changes may be missing"
		}
		out.Checkpoint.KeptCheckpoints = append(out.Checkpoint.KeptCheckpoints, out.Checkpoint.Keep("the move is incomplete, this can be the only copy")...)
		return out, moveCommitFailure(out.Checkpoint, fmt.Errorf("move incomplete; %s: %w", detail, cause))
	}
	out.TerminalStatus = "moved"
	return out, nil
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
	CheckpointRef          string
	AlternateCheckpointRef string
	Cause                  error
}

func (e *MoveCommitError) Error() string {
	if e.AlternateCheckpointRef != "" {
		return fmt.Sprintf("move commit failed; verify the recovery SHA at %s or %s: %v", e.CheckpointRef, e.AlternateCheckpointRef, e.Cause)
	}
	if e.CheckpointRef == "" {
		return fmt.Sprintf("move commit failed: %v", e.Cause)
	}
	return fmt.Sprintf("move commit failed; checkpoint retained at %s: %v", e.CheckpointRef, e.Cause)
}

func moveCommitFailure(checkpoint worktree.MoveCheckpointResult, err error) error {
	failure := &MoveCommitError{Cause: err}
	var folder *worktree.MoveFolderError
	errors.As(err, &folder)
	for i, repo := range checkpoint.Repos {
		if i == 0 || folder != nil && folder.RepoPath == repo.RepoPath {
			failure.CheckpointRef = repo.CheckpointRef
			failure.AlternateCheckpointRef = repo.AlternateCheckpointRef
		}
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
		case "exitGraceMs":
			// Parsed separately so explicit zero survives.
		case "finalCaptureReserveMs":
			dest = &req.FinalCaptureReserve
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
		if name == "exitGraceMs" {
			req.ExitGraceMs = &ms
			continue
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

	KeptCheckpoints []worktree.KeptMoveCheckpoint `json:"keptCheckpoints,omitempty"`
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
		if res != nil {
			writeJSON(w, http.StatusInternalServerError, struct {
				Error string `json:"error"`
				*StopForMoveResult
			}{err.Error(), res})
			return
		}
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

				KeptCheckpoints: refusal.KeptCheckpoints,
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}
