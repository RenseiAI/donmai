package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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

		req := httptest.NewRequest(http.MethodPost, "/api/daemon/sessions/"+sessionID+"/move-stop", bytes.NewBufferString(`{"moveId":"move-prod-pty-1","ptyQuietIntervalMs":30,"stopBoundMs":40000}`))
		rec := &moveDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		srv.httpd.Handler.ServeHTTP(rec, req)
		if !rec.extended {
			t.Error("move receipt still subject to server timeout")
		}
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
		_, srv, shim, ctrl := startAndAdoptPTYShim(t, "org-1", sessionID, fx.workareaRoot, fx.repoDir,
			[]string{"/bin/sh", "-c", "while true; do printf 'busy\\n'; sleep 0.01; done"})

		// Consume output as the daemon does. Otherwise the noisy PTY can
		// fill the event queue and block the reader behind its own output.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case _, ok := <-ctrl.Events():
					if !ok {
						return
					}
				}
			}
		}()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/daemon/sessions/"+sessionID+"/move-stop", bytes.NewBufferString(`{"moveId":"move-prod-timeout","ptyQuietIntervalMs":100,"stopBoundMs":120}`))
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

	testHeadless := func(t *testing.T, scenario string) {
		t.Helper()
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
		var handle agent.Handle = h
		if scenario == "stop-error" {
			handle = &failedMoveHandle{h}
		}
		moveCtrl := runner.NewHeadlessMoveController(handle, agent.Capabilities{SupportsInterrupt: true})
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
				if scenario == "late-tool" {
					moveCtrl.ObserveEvent(agent.ToolUseEvent{ToolUseID: "late"})
				}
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
		if scenario == "record-error" {
			// Keep the connected socket alive but remove the registry path.
			if err := os.Rename(regDir, filepath.Join(shortShimTestDir(t), "offline")); err != nil {
				t.Fatal(err)
			}
		}
		if scenario != "interrupted" {
			_, err := d.StopForMove(t.Context(), StopForMoveRequest{SessionID: sessionID, MoveID: scenario, StopBound: 40 * time.Millisecond})
			ref := worktree.MoveCheckpointRefPrefix + scenario
			present := strings.Contains(runMoveTestGit(t, "", "ls-remote", fx.bareRemote, ref), ref)
			var refusal *runner.MoveStopRefusalError
			if scenario == "late-tool" {
				if !errors.As(err, &refusal) || refusal.Code != runner.MoveRefusalSafePointTimeout || present || h.stopped.Load() || runCtx.Err() != nil || !moveCtrl.CanStartNewTurn() {
					t.Fatalf("late tool: stopped=%t checkpoint=%t err=%v", h.stopped.Load(), present, err)
				}
			} else {
				if !h.stopped.Load() || err == nil || errors.As(err, &refusal) || !strings.Contains(err.Error(), ref) || !present {
					t.Fatalf("stop failure: stopped=%t checkpoint=%t error names ref=%t", h.stopped.Load(), present, err != nil && strings.Contains(err.Error(), ref))
				}
				if scenario == "record-error" && (runCtx.Err() == nil || !strings.Contains(err.Error(), "tombstone")) {
					t.Fatal("expected terminal record failure after runner exit")
				}
			}
			return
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
	}
	t.Run("adopted headless shim (InProcessRunner + HeadlessMoveController) via HTTP records lostWork and pushes checkpoint", func(t *testing.T) { testHeadless(t, "interrupted") })
	for _, scenario := range []string{"late-tool", "record-error", "stop-error"} {
		t.Run("adopted headless shim "+scenario, func(t *testing.T) { testHeadless(t, scenario) })
	}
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

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		reqCtx := cancelOnCheckpoint{Context: ctx, cancel: cancel, path: filepath.Join(fx.bareRemote, worktree.MoveCheckpointRefPrefix+"move-cancel-commit")}
		_, err := d.StopForMove(reqCtx, StopForMoveRequest{
			SessionID:        sessionID,
			MoveID:           "move-cancel-commit",
			PTYQuietInterval: 20 * time.Millisecond,
			StopBound:        2 * time.Second,
		})
		if err == nil || ctx.Err() == nil {
			t.Fatal("expected cancellation before commit")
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

func TestAdoptedMoveHTTPSAuthorization(t *testing.T) {
	fx := setupMoveWorkareaFixture(t)
	var pushed atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Test move" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// Serve the two smart HTTP push requests against the fixture repository.
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		var cmd *exec.Cmd
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("service") == "git-receive-pack":
			w.Header().Set("Content-Type", "application/x-git-receive-pack-advertisement")
			_, _ = w.Write([]byte("001f# service=git-receive-pack\n0000"))
			cmd = exec.CommandContext(ctx, "git", "receive-pack", "--stateless-rpc", "--advertise-refs", ".")
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-receive-pack"):
			w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
			cmd = exec.CommandContext(ctx, "git", "receive-pack", "--stateless-rpc", ".")
			cmd.Stdin = r.Body
			pushed.Store(true)
		default:
			http.NotFound(w, r)
			return
		}
		cmd.Dir = fx.bareRemote
		cmd.Stdout = w
		if err := cmd.Run(); err != nil {
			t.Errorf("receive-pack: %v", err)
		}
	}))
	defer server.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSL_CAINFO", ca)
	remote := server.URL + "/" + filepath.Base(fx.bareRemote)
	runMoveTestGit(t, fx.repoDir, "remote", "set-url", "origin", remote)
	const id = "move-https"
	d, _, _, _ := startAndAdoptPTYShim(t, "org-1", id, fx.workareaRoot, fx.repoDir, []string{"cat"})
	d.opts.GitAuth = func(_ context.Context, url string) (string, bool, error) {
		if url != remote {
			return "", true, errors.New("unexpected remote")
		}
		return "Authorization: Test move", true, nil
	}
	_, err := d.StopForMove(t.Context(), StopForMoveRequest{SessionID: id, MoveID: id, PTYQuietInterval: 20 * time.Millisecond, StopBound: 2 * time.Second})
	if !pushed.Load() {
		t.Error("adopted shim checkpoint push lacked scoped authorization")
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestAdoptedMoveCommitFailure(t *testing.T) {
	t.Parallel()
	fx := setupMoveWorkareaFixture(t)
	const id = "move-exit-error"
	d, _, shim, _ := startAndAdoptPTYShim(t, "org-1", id, fx.workareaRoot, fx.repoDir, []string{"cat"})
	var attempted atomic.Bool
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExit: func(context.Context) error {
		attempted.Store(true)
		return errors.New("exit unavailable")
	}})
	_, err := d.StopForMove(t.Context(), StopForMoveRequest{SessionID: id, MoveID: id, PTYQuietInterval: 20 * time.Millisecond, StopBound: time.Second})
	if !attempted.Load() || err == nil {
		t.Fatal("expected failed clean exit to refuse commit")
	}
	if _, err := shim.Session().WriteInput([]byte("still-alive\n")); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(runMoveTestGit(t, "", "ls-remote", fx.bareRemote, worktree.MoveCheckpointRefPrefix+id)); got != "" {
		t.Fatal("failed commit left checkpoint behind")
	}
}

func TestAdoptedMoveDisconnectDuringCommit(t *testing.T) {
	t.Parallel()
	fx := setupMoveWorkareaFixture(t)
	const id = "move-disconnect"
	d, _, shim, ctrl := startAndAdoptPTYShim(t, "org-1", id, fx.workareaRoot, fx.repoDir, []string{"cat"})
	cancelled := make(chan struct{})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExit: func(ctx context.Context) error {
		_ = ctrl.Close()
		<-ctx.Done()
		if errors.Is(ctx.Err(), context.Canceled) {
			close(cancelled)
		}
		return ctx.Err()
	}})
	_, err := d.StopForMove(t.Context(), StopForMoveRequest{SessionID: id, MoveID: id, PTYQuietInterval: 20 * time.Millisecond, StopBound: 3 * time.Second})
	if err == nil {
		t.Fatal("expected disconnect to refuse commit")
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("controller loss did not cancel clean exit")
	}
	// CleanExit signals cancellation before the commit handler's deferred unfreeze.
	waitForCondition(t, 2*time.Second, "PTY input to reopen after disconnect", func() bool {
		return !shim.Session().InputFrozen()
	})
	if _, err := shim.Session().WriteInput([]byte("still-alive\n")); err != nil {
		t.Fatal(err)
	}
}

type moveDeadlineRecorder struct {
	*httptest.ResponseRecorder
	extended bool
}

func (r *moveDeadlineRecorder) SetWriteDeadline(d time.Time) error {
	r.extended = r.extended || d.IsZero() || time.Until(d) > 40*time.Second
	return nil
}

// Cancel at the first cancellation check after Git published the ref.
type cancelOnCheckpoint struct {
	context.Context
	cancel context.CancelFunc
	path   string
}

func (c cancelOnCheckpoint) Err() error {
	if _, err := os.Stat(c.path); err == nil {
		c.cancel()
	}
	return c.Context.Err()
}

type failedMoveHandle struct{ *daemonMoveHeadlessHandle }

func (h *failedMoveHandle) Stop(ctx context.Context) error {
	_ = h.daemonMoveHeadlessHandle.Stop(ctx)
	return context.DeadlineExceeded
}

func TestMoveCommitBoundStopError(t *testing.T) {
	fx := setupMoveWorkareaFixture(t)
	d := &Daemon{}
	const id = "bound-stop-error"
	h := &failedMoveHandle{&daemonMoveHeadlessHandle{}}
	if err := d.RegisterMoveSession(&MoveSessionBinding{SessionID: id, Class: MoveSessionClassHeadless, WorkareaRoot: fx.workareaRoot, Handle: h}); err != nil {
		t.Fatal(err)
	}
	_, err := d.StopForMove(t.Context(), StopForMoveRequest{SessionID: id, MoveID: id})
	ref := worktree.MoveCheckpointRefPrefix + id
	if !h.stopped.Load() || err == nil || !strings.Contains(err.Error(), ref) || !strings.Contains(runMoveTestGit(t, "", "ls-remote", fx.bareRemote, ref), ref) {
		t.Fatal("missing checkpoint or recovery ref after stop error")
	}
}

func TestMoveCommitCallerGone(t *testing.T) {
	fx := setupMoveWorkareaFixture(t)
	const id = "caller-gone"
	d, _, shim, _ := startAndAdoptPTYShim(t, "org-1", id, fx.workareaRoot, fx.repoDir, []string{"cat"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{ActivityFlushed: func() <-chan struct{} {
		cancel()
		time.Sleep(100 * time.Millisecond)
		return nil
	}})
	_, err := d.StopForMove(ctx, StopForMoveRequest{SessionID: id, MoveID: id, PTYQuietInterval: 20 * time.Millisecond, StopBound: time.Second})
	ref := worktree.MoveCheckpointRefPrefix + id
	if ctx.Err() == nil || !strings.Contains(runMoveTestGit(t, "", "ls-remote", fx.bareRemote, ref), ref) || err != nil {
		t.Fatalf("checkpoint lost or commit interrupted: %v", err)
	}
}

func TestMoveCommitLateAbort(t *testing.T) {
	fx := setupMoveWorkareaFixture(t)
	const id = "late-abort"
	_, _, shim, ctrl := startAndAdoptPTYShim(t, "org-1", id, fx.workareaRoot, fx.repoDir, []string{"cat"})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	prep, err := ctrl.MoveControl(ctx, shimwire.MoveControl{Action: shimwire.MoveControlPrepare, QuietIntervalNanos: int64(20 * time.Millisecond)})
	if err != nil || prep.Status != "prepared" {
		t.Fatalf("prepare: %v", err)
	}
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExit: func(exit context.Context) error {
		reply, err := ctrl.MoveControl(ctx, shimwire.MoveControl{Action: shimwire.MoveControlAbort, PrepareID: prep.RequestID})
		if err != nil || reply.Status == "aborted" || exit.Err() != nil {
			t.Error("late abort accepted")
		}
		_, err = shim.Session().WriteCleanExit(exit, []byte{4})
		return err
	}})
	reply, err := ctrl.MoveControl(ctx, shimwire.MoveControl{Action: shimwire.MoveControlCommit, PrepareID: prep.RequestID})
	if err != nil || reply.Status != "committed" {
		t.Fatalf("commit: %s %v", reply.Status, err)
	}
}

type failingExitPTYHandle struct {
	*daemonMovePTYHandle
	exit func(context.Context) error
}

func (h *failingExitPTYHandle) CleanExit(ctx context.Context) error { return h.exit(ctx) }

func TestMoveCommitExitBeforeDone(t *testing.T) {
	for _, id := range []string{"adopted", "bound", "closed-write", "live-refusal"} {
		t.Run(id, func(t *testing.T) {
			fx := setupMoveWorkareaFixture(t)
			d := &Daemon{}
			var sess *ptyhost.Session
			exit := func(ctx context.Context) error {
				switch id {
				case "closed-write":
					return &os.PathError{Op: "write", Path: "terminal", Err: os.ErrClosed}
				case "live-refusal":
					return errors.New("exit unavailable")
				}
				if _, err := sess.WriteCleanExit(ctx, []byte{4}); err != nil {
					t.Error(err)
				}
				return errors.New("exit write failed before wait")
			}
			command := []string{"/bin/sh", "-c", "cat; sleep 0.05"}
			if id == "adopted" {
				adopted, _, shim, _ := startAndAdoptPTYShim(t, "org-1", id, fx.workareaRoot, fx.repoDir, command)
				d = adopted
				sess = shim.Session()
				shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExit: exit})
			} else {
				s, err := ptyhost.Spawn(ptyhost.Spec{Command: command})
				if err != nil {
					t.Fatal(err)
				}
				sess = s
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					_ = s.Stop(ctx)
				})
				handle := &failingExitPTYHandle{&daemonMovePTYHandle{sess: s}, exit}
				if err := d.RegisterMoveSession(&MoveSessionBinding{SessionID: id, Class: MoveSessionClassPTY, WorkareaRoot: fx.workareaRoot, Handle: handle}); err != nil {
					t.Fatal(err)
				}
			}
			_, err := d.StopForMove(t.Context(), StopForMoveRequest{SessionID: id, MoveID: id, PTYQuietInterval: 20 * time.Millisecond, StopBound: time.Second})
			ref := worktree.MoveCheckpointRefPrefix + id
			published := strings.Contains(runMoveTestGit(t, "", "ls-remote", fx.bareRemote, ref), ref)
			if id == "live-refusal" {
				var refusal *runner.MoveStopRefusalError
				if !errors.As(err, &refusal) || published {
					t.Fatal("live refusal must roll back")
				}
				if _, err := sess.WriteInput([]byte("continue\n")); err != nil {
					t.Fatal(err)
				}
				return
			}
			if id != "closed-write" {
				select {
				case <-sess.Done():
				case <-time.After(time.Second):
					t.Fatal("expected harness to exit")
				}
			}
			var failure *MoveCommitError
			if !published || !errors.As(err, &failure) || failure.CheckpointRef != ref {
				t.Fatal("exit before done must preserve the remote checkpoint and report its ref")
			}
		})
	}
}

func TestMoveCommitUncertainExit(t *testing.T) {
	for _, id := range []string{"lost-reply", "exit-error"} {
		t.Run(id, func(t *testing.T) {
			fx := setupMoveWorkareaFixture(t)
			d, _, shim, ctrl := startAndAdoptPTYShim(t, "org-1", id, fx.workareaRoot, fx.repoDir, []string{"cat"})
			shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExit: func(ctx context.Context) error {
				if _, err := shim.Session().WriteCleanExit(ctx, []byte{4}); err != nil {
					return err
				}
				select {
				case <-shim.Session().Done():
				case <-ctx.Done():
					return ctx.Err()
				}
				if id == "lost-reply" {
					return ctrl.Close()
				}
				return errors.New("exit reported an error after termination")
			}})
			_, err := d.StopForMove(t.Context(), StopForMoveRequest{SessionID: id, MoveID: id, PTYQuietInterval: 20 * time.Millisecond, StopBound: 2 * time.Second})
			select {
			case <-shim.Session().Done():
			default:
				t.Fatal("expected harness exit")
			}
			ref := worktree.MoveCheckpointRefPrefix + id
			var refusal *runner.MoveStopRefusalError
			if err == nil || errors.As(err, &refusal) || !strings.Contains(err.Error(), ref) || !strings.Contains(runMoveTestGit(t, "", "ls-remote", fx.bareRemote, ref), ref) {
				t.Fatal("uncertain exit must keep and identify the checkpoint")
			}
		})
	}
}

func TestMoveLiteralPaths(t *testing.T) {
	for _, mode := range []string{"bound", "adopted", "nested"} {
		t.Run(mode, func(t *testing.T) {
			right, other := setupMoveWorkareaFixture(t), setupMoveWorkareaFixture(t)
			root := filepath.Join(t.TempDir(), "svc")
			if err := os.Rename(other.repoDir, root); err != nil {
				t.Fatal(err)
			}
			root += " "
			repo := root
			if mode == "nested" {
				root = t.TempDir()
				repo = filepath.Join(root, "app ")
			}
			if err := os.Rename(right.repoDir, repo); err != nil {
				t.Fatal(err)
			}
			d := &Daemon{}
			id := "live"
			var srv *Server
			if mode == "adopted" {
				d, srv, _, _ = startAndAdoptPTYShim(t, "org-1", id, root, repo, []string{"cat"})
			} else {
				bindMove(t, d, root)
				srv = NewServer(d)
			}
			w := httptest.NewRecorder()
			srv.httpd.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/daemon/sessions/live/move-stop", strings.NewReader(`{"moveId":"literal","ptyQuietIntervalMs":20}`)))
			var result StopForMoveResult
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
				t.Fatalf("move returned %d: %s", w.Code, w.Body)
			}
			ref := worktree.MoveCheckpointRefPrefix + "literal"
			if runMoveTestGit(t, "", "ls-remote", other.bareRemote, ref) != "" {
				t.Error("published sibling")
			}
			if runMoveTestGit(t, "", "ls-remote", right.bareRemote, ref) == "" {
				t.Fatal("missing checkpoint on bound remote")
			}
			target := filepath.Join(t.TempDir(), "restored ")
			if _, err := d.MaterializeWorkareaFromMoveCheckpoint(t.Context(), target, &result.Checkpoint); err != nil {
				t.Fatal(err)
			}
			if mode == "nested" {
				target = filepath.Join(target, "app ")
			}
			if _, err := os.Stat(filepath.Join(target, "new_feature.go")); err != nil {
				t.Fatal("missing literal checkout")
			}
		})
	}
}

func TestMovePriorFreeze(t *testing.T) {
	fx := setupMoveWorkareaFixture(t)
	_, srv, shim, _ := startAndAdoptPTYShim(t, "org-1", "live", fx.workareaRoot, fx.repoDir, []string{"cat"})
	if err := shim.Session().FreezeInput(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []runner.MoveStopRefusalCode{
		runner.MoveRefusalSafePointTimeout, runner.MoveRefusalCheckpointPushFailed, runner.MoveRefusalNotSupported,
	} {
		hooks := sessionshim.PTYMoveHooks{}
		switch phase {
		case runner.MoveRefusalSafePointTimeout:
			hooks.TurnCompleted = func() (bool, <-chan struct{}) { return false, make(chan struct{}) }
		case runner.MoveRefusalCheckpointPushFailed:
			runMoveTestGit(t, fx.repoDir, "remote", "rename", "origin", "away")
		case runner.MoveRefusalNotSupported:
			runMoveTestGit(t, fx.repoDir, "remote", "rename", "away", "origin")
			hooks.CleanExit = func(context.Context) error { return errors.New("exit refused") }
		}
		shim.SetPTYMoveHooks(hooks)
		w := httptest.NewRecorder()
		srv.httpd.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/daemon/sessions/live/move-stop", strings.NewReader(`{"moveId":"prior","ptyQuietIntervalMs":10,"stopBoundMs":250}`)))
		var refusal moveStopHTTPRefusal
		if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil || refusal.Code != phase {
			t.Fatalf("expected %s, got %s: %v", phase, refusal.Code, err)
		}
		if w.Code != http.StatusConflict || !shim.Session().InputFrozen() {
			t.Fatalf("%s returned %d frozen=%v", phase, w.Code, shim.Session().InputFrozen())
		}
	}
}
