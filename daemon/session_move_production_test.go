package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

func shortShimTestDir(t *testing.T) string {
	t.Helper()
	// Unix domain socket paths on macOS are capped at 104 bytes; /tmp keeps
	// registry + socket paths well within the limit.
	dir, err := os.MkdirTemp("/tmp", "dm-mv-")
	if err != nil {
		t.Fatalf("mkdirtemp /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func startAndAdoptPTYShim(
	t *testing.T,
	orgID, sessionID, workareaRoot, workareaPath string,
	cmd []string,
) (*Daemon, *Server, *sessionshim.Shim, *sessionshim.Controller) {
	t.Helper()
	regDir := shortShimTestDir(t)
	registry, err := sessionshim.NewRegistry(regDir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := sessionshim.Identity{OrgID: orgID, SessionID: sessionID}
	shim, err := sessionshim.Start(sessionshim.Options{
		Identity:     id,
		Registry:     registry,
		ProcessEpoch: 1,
		WorkareaPath: workareaPath,
		WorkareaRoot: workareaRoot,
		Spec: ptyhost.Spec{
			Command: cmd,
		},
		Orphan: sessionshim.OrphanPolicy{
			Deadline:         30 * time.Second,
			TerminationGrace: time.Second,
		},
	})
	if err != nil {
		t.Fatalf("sessionshim.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = shim.Terminate(ctx)
		_ = shim.Close()
	})

	rec, err := registry.Get(id)
	if err != nil {
		t.Fatalf("registry.Get: %v", err)
	}
	dialCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	ctrl, err := sessionshim.Dial(dialCtx, rec, sessionshim.ControllerOptions{
		ControllerID: "daemon-move-test",
	})
	if err != nil {
		t.Fatalf("sessionshim.Dial: %v", err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	d := &Daemon{
		shims: &sessionShimState{
			adopted: map[sessionshim.Identity]adoptedShim{
				id: {
					controller: ctrl,
					shimID:     rec.ShimID,
					handle: SessionHandle{
						SessionID:    sessionID,
						WorkareaRoot: workareaRoot,
						WorktreePath: workareaPath,
					},
				},
			},
		},
	}
	return d, NewServer(d), shim, ctrl
}

func TestHTTPMoveStop_ProductionAdoptedShimsAndUnboundRefusal(t *testing.T) {
	t.Parallel()

	t.Run("adopted PTY shim via HTTP runs safe point, freezes, clean-exits, reads transcript, pushes hardened checkpoint", func(t *testing.T) {
		t.Parallel()
		fx := setupMoveWorkareaFixture(t)
		const sessionID = "sess-prod-pty-1"
		d, srv, shim, _ := startAndAdoptPTYShim(t, "org-1", sessionID, fx.workareaRoot, fx.repoDir, []string{"/bin/sh", "-c", "cat"})

		var readCalled atomic.Bool
		shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{
			CleanExitBytes: []byte{0x04},
			SupportsRead:   true,
			ReadTranscript: func(context.Context) (agent.TranscriptReadResult, error) {
				readCalled.Store(true)
				return agent.TranscriptReadResult{
					Events:       []agent.Event{agent.AssistantTextEvent{Text: "finalized turn"}},
					Completeness: agent.TranscriptCompletenessComplete,
				}, nil
			},
		})

		req := httptest.NewRequest(http.MethodPost, "/api/daemon/sessions/"+sessionID+"/move-stop", bytes.NewBufferString(`{"moveId":"move-prod-pty-1","ptyQuietIntervalMs":30,"stopBoundMs":2000}`))
		rec := httptest.NewRecorder()
		srv.httpd.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST move-stop status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}

		var resp StopForMoveResult
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp.StopReason != shimwire.StopReasonSessionMove || resp.TerminalStatus != "moved" {
			t.Fatalf("unexpected stop/status: %+v", resp)
		}
		if resp.SafePointSource != "terminal_quiet" || !resp.CleanExitUsed || resp.EscalatedToSignal {
			t.Fatalf("unexpected PTY lifecycle fields: %+v", resp)
		}
		if resp.TranscriptCompleteness != agent.TranscriptCompletenessComplete || !readCalled.Load() {
			t.Fatalf("TranscriptCompleteness = %q (readCalled=%v), want complete", resp.TranscriptCompleteness, readCalled.Load())
		}
		for _, want := range []string{"app/debug.log", "outside.txt"} {
			if !slices.Contains(resp.NotCrossed, want) {
				t.Errorf("NotCrossed = %v, missing %q", resp.NotCrossed, want)
			}
		}

		// Verify checkpoint materialized matches predecessor exact diff.
		wantRef := worktree.MoveCheckpointRefPrefix + "move-prod-pty-1"
		successorDir := filepath.Join(t.TempDir(), "successor")
		mat, err := d.MaterializeFromMoveCheckpoint(context.Background(), worktree.MaterializeMoveCheckpointSpec{
			TargetDir:     successorDir,
			RemoteURL:     fx.bareRemote,
			MoveID:        "move-prod-pty-1",
			CheckpointRef: wantRef,
		})
		if err != nil {
			t.Fatalf("MaterializeFromMoveCheckpoint: %v", err)
		}
		if mat.Branch != fx.branch {
			t.Fatalf("materialized branch = %q, want %q", mat.Branch, fx.branch)
		}
		if got := runMoveTestGit(t, successorDir, "status", "--porcelain"); got != fx.predecessorStatus {
			t.Fatalf("successor git status mismatch:\ngot:\n%s\nwant:\n%s", got, fx.predecessorStatus)
		}
		select {
		case <-shim.Session().Done():
		case <-time.After(2 * time.Second):
			t.Fatal("predecessor PTY did not exit after committed move-stop")
		}
	})

	t.Run("adopted PTY shim safe-point timeout via HTTP refuses with 409, keeps predecessor alive and unfrozen", func(t *testing.T) {
		t.Parallel()
		fx := setupMoveWorkareaFixture(t)
		const sessionID = "sess-prod-pty-noisy"
		_, srv, shim, _ := startAndAdoptPTYShim(t, "org-1", sessionID, fx.workareaRoot, fx.repoDir,
			[]string{"/bin/sh", "-c", "while true; do printf 'busy\\n'; sleep 0.01; done"})

		req := httptest.NewRequest(http.MethodPost, "/api/daemon/sessions/"+sessionID+"/move-stop", bytes.NewBufferString(`{"moveId":"move-prod-timeout","ptyQuietIntervalMs":100,"stopBoundMs":120}`))
		rec := httptest.NewRecorder()
		srv.httpd.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("POST move-stop status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
		}
		var refusal moveStopHTTPRefusal
		if err := json.Unmarshal(rec.Body.Bytes(), &refusal); err != nil {
			t.Fatalf("decode refusal: %v", err)
		}
		if refusal.Code != runner.MoveRefusalSafePointTimeout {
			t.Fatalf("refusal.Code = %q, want %q", refusal.Code, runner.MoveRefusalSafePointTimeout)
		}
		if shim.Session().InputFrozen() {
			t.Fatal("PTY input remained frozen after safe-point timeout refusal")
		}
		select {
		case <-shim.Session().Done():
			t.Fatal("predecessor PTY exited on safe-point timeout refusal")
		default:
		}
		wantRef := worktree.MoveCheckpointRefPrefix + "move-prod-timeout"
		if got := strings.TrimSpace(runMoveTestGit(t, "", "ls-remote", fx.bareRemote, wantRef)); got != "" {
			t.Fatalf("checkpoint ref pushed despite safe-point timeout refusal: %q", got)
		}
	})

	t.Run("adopted PTY shim checkpoint push failure via HTTP aborts and unfreezes input, keeps predecessor alive", func(t *testing.T) {
		t.Parallel()
		fx := setupMoveWorkareaFixture(t)
		hookPath := filepath.Join(fx.bareRemote, "hooks", "pre-receive")
		if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho 'reject' >&2\nexit 1\n"), 0o600); err != nil {
			t.Fatalf("write pre-receive hook: %v", err)
		}
		if err := os.Chmod(hookPath, 0o700); err != nil { //nolint:gosec // test hook in t.TempDir must be executable
			t.Fatalf("chmod pre-receive hook: %v", err)
		}

		const sessionID = "sess-prod-pty-pushfail"
		_, srv, shim, _ := startAndAdoptPTYShim(t, "org-1", sessionID, fx.workareaRoot, fx.repoDir, []string{"/bin/sh", "-c", "cat"})

		req := httptest.NewRequest(http.MethodPost, "/api/daemon/sessions/"+sessionID+"/move-stop", bytes.NewBufferString(`{"moveId":"move-prod-pushfail","ptyQuietIntervalMs":25,"stopBoundMs":2000}`))
		rec := httptest.NewRecorder()
		srv.httpd.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("POST move-stop status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
		}
		var refusal moveStopHTTPRefusal
		if err := json.Unmarshal(rec.Body.Bytes(), &refusal); err != nil {
			t.Fatalf("decode refusal: %v", err)
		}
		if refusal.Code != runner.MoveRefusalCheckpointPushFailed {
			t.Fatalf("refusal.Code = %q, want %q", refusal.Code, runner.MoveRefusalCheckpointPushFailed)
		}
		if shim.Session().InputFrozen() {
			t.Fatal("PTY input remained frozen after checkpoint push refusal")
		}
		if _, err := shim.Session().WriteInput([]byte("alive\n")); err != nil {
			t.Fatalf("WriteInput failed after HTTP checkpoint push refusal unfreeze: %v", err)
		}
		select {
		case <-shim.Session().Done():
			t.Fatal("predecessor PTY exited on checkpoint push refusal")
		default:
		}
	})

	t.Run("adopted headless shim (InProcessRunner + HeadlessMoveController) via HTTP records lostWork and pushes checkpoint", func(t *testing.T) {
		t.Parallel()
		fx := setupMoveWorkareaFixture(t)
		regDir := shortShimTestDir(t)
		registry, err := sessionshim.NewRegistry(regDir)
		if err != nil {
			t.Fatalf("NewRegistry: %v", err)
		}
		const sessionID = "sess-prod-hl-1"
		id := sessionshim.Identity{OrgID: "org-1", SessionID: sessionID}

		runCtx, runCancel := context.WithCancel(context.Background())
		t.Cleanup(runCancel)
		inProc := sessionshim.NewInProcessRunner(runCancel)

		h := &daemonMoveHeadlessHandle{events: make(chan agent.Event, 4)}
		moveCtrl := runner.NewHeadlessMoveController(h, agent.Capabilities{SupportsInterrupt: true})
		moveCtrl.ObserveEvent(agent.ToolUseEvent{ToolUseID: "tool-prod-1", ToolName: "Bash"})

		inProc.SetMoveHooks(sessionshim.InProcessMoveHooks{
			Prepare: func(prepCtx context.Context, stopBound time.Duration) (sessionshim.HeadlessMovePrepareResult, error) {
				res, prepErr := moveCtrl.Prepare(prepCtx, stopBound)
				if prepErr != nil {
					return sessionshim.HeadlessMovePrepareResult{}, prepErr
				}
				lost := make([]shimwire.MoveControlLostWork, 0, len(res.LostWork))
				for _, lw := range res.LostWork {
					lost = append(lost, shimwire.MoveControlLostWork{
						Kind:      lw.Kind,
						ToolUseID: lw.ToolUseID,
						ToolName:  lw.ToolName,
						Reason:    lw.Reason,
					})
				}
				return sessionshim.HeadlessMovePrepareResult{
					Interrupted: res.Interrupted,
					LostWork:    lost,
				}, nil
			},
			Abort: moveCtrl.Abort,
			Commit: func(commitCtx context.Context) error {
				_, commitErr := moveCtrl.Commit(commitCtx, runner.DefaultMoveStopBound)
				return commitErr
			},
		})
		go func() {
			<-runCtx.Done()
			inProc.Finish(sessionshim.RunnerExit{ExitCode: 0})
		}()

		shim, err := sessionshim.StartHeadless(sessionshim.HeadlessOptions{
			Identity:     id,
			Registry:     registry,
			Runner:       inProc,
			WorkareaPath: fx.repoDir,
			WorkareaRoot: fx.workareaRoot,
			Orphan: sessionshim.OrphanPolicy{
				Deadline:         30 * time.Second,
				TerminationGrace: time.Second,
			},
			ProcessEpoch: 1,
		})
		if err != nil {
			t.Fatalf("StartHeadless: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = shim.Terminate(ctx)
			_ = shim.Close()
		})

		rec, err := registry.Get(id)
		if err != nil {
			t.Fatalf("registry.Get: %v", err)
		}
		dialCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		ctrl, err := sessionshim.Dial(dialCtx, rec, sessionshim.ControllerOptions{
			Workload:     sessionshim.WorkloadHeadless,
			ControllerID: "daemon-move-hl-test",
		})
		if err != nil {
			t.Fatalf("Dial headless: %v", err)
		}
		t.Cleanup(func() { _ = ctrl.Close() })

		d := &Daemon{
			shims: &sessionShimState{
				adopted: map[sessionshim.Identity]adoptedShim{
					id: {
						controller: ctrl,
						shimID:     rec.ShimID,
						handle: SessionHandle{
							SessionID:    sessionID,
							WorkareaRoot: fx.workareaRoot,
							WorktreePath: fx.repoDir,
						},
					},
				},
			},
		}
		srv := NewServer(d)

		req := httptest.NewRequest(http.MethodPost, "/api/daemon/sessions/"+sessionID+"/move-stop", bytes.NewBufferString(`{"moveId":"move-prod-hl-1","stopBoundMs":40}`))
		httpRec := httptest.NewRecorder()
		srv.httpd.Handler.ServeHTTP(httpRec, req)
		if httpRec.Code != http.StatusOK {
			t.Fatalf("POST move-stop headless status = %d, want 200 (body=%s)", httpRec.Code, httpRec.Body.String())
		}
		var resp StopForMoveResult
		if err := json.Unmarshal(httpRec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp.StopReason != shimwire.StopReasonSessionMove || resp.TerminalStatus != "moved" {
			t.Fatalf("unexpected headless response: %+v", resp)
		}
		if !resp.Interrupted || !h.interrupted.Load() || !h.stopped.Load() {
			t.Fatalf("expected headless interrupt + stop, got %+v", resp)
		}
		if len(resp.LostWork) != 1 || resp.LostWork[0].ToolUseID != "tool-prod-1" || resp.LostWork[0].ToolName != "Bash" {
			t.Fatalf("LostWork = %+v, want tool-prod-1/Bash", resp.LostWork)
		}
		wantRef := worktree.MoveCheckpointRefPrefix + "move-prod-hl-1"
		if got := strings.TrimSpace(runMoveTestGit(t, "", "ls-remote", fx.bareRemote, wantRef)); !strings.Contains(got, wantRef) {
			t.Fatalf("headless move checkpoint ref missing on remote: %q", got)
		}
		select {
		case <-inProc.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("headless InProcessRunner did not finish after move-stop commit")
		}
	})

	t.Run("unbound running session via HTTP refuses with 409 move_not_supported without pushing checkpoint or stopping", func(t *testing.T) {
		t.Parallel()
		fx := setupMoveWorkareaFixture(t)
		const sessionID = "sess-unbound-1"
		store := newSessionDetailStore()
		store.Set(&SessionDetail{SessionID: sessionID})
		d := &Daemon{sessionDetails: store}
		srv := NewServer(d)

		req := httptest.NewRequest(http.MethodPost, "/api/daemon/sessions/"+sessionID+"/move-stop", bytes.NewBufferString(`{"moveId":"move-unbound-1"}`))
		httpRec := httptest.NewRecorder()
		srv.httpd.Handler.ServeHTTP(httpRec, req)
		if httpRec.Code != http.StatusConflict {
			t.Fatalf("POST move-stop unbound status = %d, want 409 (body=%s)", httpRec.Code, httpRec.Body.String())
		}
		var refusal moveStopHTTPRefusal
		if err := json.Unmarshal(httpRec.Body.Bytes(), &refusal); err != nil {
			t.Fatalf("decode refusal: %v", err)
		}
		if refusal.Code != runner.MoveRefusalNotSupported {
			t.Fatalf("refusal.Code = %q, want %q", refusal.Code, runner.MoveRefusalNotSupported)
		}
		wantRef := worktree.MoveCheckpointRefPrefix + "move-unbound-1"
		if got := strings.TrimSpace(runMoveTestGit(t, "", "ls-remote", fx.bareRemote, wantRef)); got != "" {
			t.Fatalf("checkpoint pushed for unbound session: %q", got)
		}
		if _, stillPresent := d.SessionDetail(sessionID); !stillPresent {
			t.Fatal("unbound session detail was unexpectedly removed")
		}
	})

	t.Run("cancelled request ctx after prepare triggers detached abort, unfreezes PTY, and rolls back checkpoint", func(t *testing.T) {
		t.Parallel()
		fx := setupMoveWorkareaFixture(t)
		const sessionID = "sess-prod-pty-cancel-commit"
		d, _, shim, _ := startAndAdoptPTYShim(t, "org-1", sessionID, fx.workareaRoot, fx.repoDir, []string{"/bin/sh", "-c", "cat"})

		// Block CleanExit briefly until the request context cancels so commit
		// fails with context.Canceled after Prepare + Checkpoint already ran.
		reqCtx, cancelReq := context.WithCancel(context.Background())
		t.Cleanup(cancelReq)

		// Cancel reqCtx as soon as the remote bare repo receives the checkpoint
		// ref via post-receive? Even cleaner: cancel reqCtx via a GitAuth hook
		// or inside CleanExit right as commit begins!
		shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{
			CleanExit: func(context.Context) error {
				cancelReq()
				// Delay exit so controller's MoveControl(commit) observes ctx.Canceled.
				time.Sleep(150 * time.Millisecond)
				return nil
			},
		})

		_, err := d.StopForMove(reqCtx, StopForMoveRequest{
			SessionID:        sessionID,
			MoveID:           "move-cancel-commit",
			PTYQuietInterval: 20 * time.Millisecond,
			StopBound:        2 * time.Second,
		})
		if err == nil {
			t.Fatal("StopForMove succeeded despite cancelled request context during commit")
		}

		// Daemon must have sent MoveControlAbort with context.WithoutCancel,
		// unfreezing PTY input, leaving predecessor alive, and rolling back
		// the pushed checkpoint ref.
		deadline := time.Now().Add(2 * time.Second)
		for shim.Session().InputFrozen() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if shim.Session().InputFrozen() {
			t.Fatal("PTY input remained frozen after cancelled commit")
		}
		if _, writeErr := shim.Session().WriteInput([]byte("still-alive\n")); writeErr != nil {
			t.Fatalf("WriteInput failed after cancelled commit abort: %v", writeErr)
		}
		select {
		case <-shim.Session().Done():
			t.Fatal("predecessor PTY exited despite cancelled commit")
		default:
		}
		wantRef := worktree.MoveCheckpointRefPrefix + "move-cancel-commit"
		if got := strings.TrimSpace(runMoveTestGit(t, "", "ls-remote", fx.bareRemote, wantRef)); got != "" {
			t.Fatalf("checkpoint ref was not rolled back after cancelled commit: %q", got)
		}
	})
}
