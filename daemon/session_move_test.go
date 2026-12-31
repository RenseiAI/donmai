package daemon

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/RenseiAI/donmai/shimwire"
)

type daemonMovePTYHandle struct {
	sess           *ptyhost.Session
	events         chan agent.Event
	transcriptRes  agent.TranscriptReadResult
	transcriptRead atomic.Bool
}

func (h *daemonMovePTYHandle) SessionID() string                            { return "daemon-pty-move" }
func (h *daemonMovePTYHandle) Events() <-chan agent.Event                   { return h.events }
func (h *daemonMovePTYHandle) Inject(context.Context, string) error         { return nil }
func (h *daemonMovePTYHandle) Stop(ctx context.Context) error               { return h.sess.Stop(ctx) }
func (h *daemonMovePTYHandle) InteractiveSession() agent.InteractiveSession { return h.sess }
func (h *daemonMovePTYHandle) CleanExit(ctx context.Context) error {
	_, err := h.sess.WriteCleanExit(ctx, []byte{0x04})
	return err
}

func (h *daemonMovePTYHandle) ReadTranscript(context.Context) (agent.TranscriptReadResult, error) {
	h.transcriptRead.Store(true)
	return h.transcriptRes, nil
}

type daemonMoveHeadlessHandle struct {
	events      chan agent.Event
	interrupted atomic.Bool
	stopped     atomic.Bool
}

func (h *daemonMoveHeadlessHandle) SessionID() string                    { return "daemon-hl-move" }
func (h *daemonMoveHeadlessHandle) Events() <-chan agent.Event           { return h.events }
func (h *daemonMoveHeadlessHandle) Inject(context.Context, string) error { return nil }
func (h *daemonMoveHeadlessHandle) Interrupt(context.Context) error {
	h.interrupted.Store(true)
	return nil
}

func (h *daemonMoveHeadlessHandle) Stop(context.Context) error {
	h.stopped.Store(true)
	return nil
}

func runMoveTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...) //nolint:gosec // test helper invokes git with deterministic fixture arguments
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Donmai Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Donmai Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v (dir=%s): %v\n%s", args, dir, err, string(out))
	}
	return string(out)
}

type moveWorkareaFixture struct {
	bareRemote        string
	workareaRoot      string
	repoDir           string
	branch            string
	baseHead          string
	predecessorStatus string
}

func setupMoveWorkareaFixture(t *testing.T) moveWorkareaFixture {
	t.Helper()
	bareRemote := filepath.Join(t.TempDir(), "bare-remote.git")
	runMoveTestGit(t, "", "init", "--bare", bareRemote)

	workareaRoot := t.TempDir()
	repoDir := filepath.Join(workareaRoot, "app")
	runMoveTestGit(t, "", "clone", bareRemote, repoDir)
	const branch = "feat/move-integration"
	runMoveTestGit(t, repoDir, "checkout", "-b", branch)

	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	write(filepath.Join(repoDir, ".gitignore"), "*.log\n")
	write(filepath.Join(repoDir, "tracked.go"), "package app\n\nconst Version = 1\n")
	write(filepath.Join(repoDir, "remove.txt"), "delete me\n")
	runMoveTestGit(t, repoDir, "add", ".gitignore", "tracked.go", "remove.txt")
	runMoveTestGit(t, repoDir, "commit", "-m", "base work commit")
	runMoveTestGit(t, repoDir, "push", "-u", "origin", branch)

	baseHead := strings.TrimSpace(runMoveTestGit(t, repoDir, "rev-parse", "HEAD"))

	// Uncommitted working-tree state:
	// - 1 modified tracked file (tracked.go)
	// - 1 deleted tracked file (remove.txt)
	// - 1 untracked non-ignored file (new_feature.go)
	// - 1 .gitignore'd file (debug.log)
	// - 1 outside-repo file (outside.txt)
	write(filepath.Join(repoDir, "tracked.go"), "package app\n\nconst Version = 2\n")
	if err := os.Remove(filepath.Join(repoDir, "remove.txt")); err != nil {
		t.Fatalf("remove tracked file: %v", err)
	}
	write(filepath.Join(repoDir, "new_feature.go"), "package app\n\nfunc NewFeature() {}\n")
	write(filepath.Join(repoDir, "debug.log"), "ignored debug output\n")
	write(filepath.Join(workareaRoot, "outside.txt"), "file outside git repo\n")

	status := runMoveTestGit(t, repoDir, "status", "--porcelain")
	return moveWorkareaFixture{
		bareRemote:        bareRemote,
		workareaRoot:      workareaRoot,
		repoDir:           repoDir,
		branch:            branch,
		baseHead:          baseHead,
		predecessorStatus: status,
	}
}

func TestDaemon_StopForMove_CheckpointMaterializeDeleteAndPushFailureRefusal(t *testing.T) {
	t.Parallel()

	t.Run("PTY stop for move pushes checkpoint, leaves work branch untouched, materializes exact diff, deletes ref", func(t *testing.T) {
		t.Parallel()
		fx := setupMoveWorkareaFixture(t)
		d := &Daemon{}

		sess, err := ptyhost.Spawn(ptyhost.Spec{
			Command: []string{"/bin/sh", "-c", "cat"},
		})
		if err != nil {
			t.Fatalf("ptyhost.Spawn: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = sess.Stop(ctx)
		})

		handle := &daemonMovePTYHandle{
			sess:   sess,
			events: make(chan agent.Event),
			transcriptRes: agent.TranscriptReadResult{
				Events:       []agent.Event{agent.AssistantTextEvent{Text: "checkpointed turn"}},
				Completeness: agent.TranscriptCompletenessComplete,
			},
		}
		var emittedStatus atomic.Value
		var emittedCount atomic.Int32
		if err := d.RegisterMoveSession(&MoveSessionBinding{
			SessionID:    "sess-move-pty-1",
			Class:        MoveSessionClassPTY,
			WorkareaRoot: fx.workareaRoot,
			Handle:       handle,
			Capabilities: agent.Capabilities{SupportsTranscriptRead: true},
			EmitTerminalStatus: func(_ context.Context, status string, _ *StopForMoveResult) error {
				emittedStatus.Store(status)
				emittedCount.Add(1)
				return nil
			},
		}); err != nil {
			t.Fatalf("RegisterMoveSession: %v", err)
		}

		const moveID = "move-daemon-001"
		res, err := d.StopForMove(context.Background(), StopForMoveRequest{
			SessionID:        "sess-move-pty-1",
			MoveID:           moveID,
			PTYQuietInterval: 25 * time.Millisecond,
			StopBound:        2 * time.Second,
		})
		if err != nil {
			t.Fatalf("StopForMove: %v", err)
		}

		if res.StopReason != shimwire.StopReasonSessionMove {
			t.Errorf("StopReason = %q, want %q", res.StopReason, shimwire.StopReasonSessionMove)
		}
		if res.TerminalStatus != "moved" || emittedCount.Load() != 1 || emittedStatus.Load() != "moved" {
			t.Errorf("terminal status emission mismatch: res=%q count=%d emitted=%v", res.TerminalStatus, emittedCount.Load(), emittedStatus.Load())
		}
		if res.TranscriptCompleteness != agent.TranscriptCompletenessComplete || !handle.transcriptRead.Load() {
			t.Errorf("TranscriptCompleteness = %q (read=%v), want complete", res.TranscriptCompleteness, handle.transcriptRead.Load())
		}

		wantRef := worktree.MoveCheckpointRefPrefix + moveID
		remoteRef := strings.TrimSpace(runMoveTestGit(t, "", "ls-remote", fx.bareRemote, wantRef))
		if !strings.Contains(remoteRef, wantRef) {
			t.Fatalf("remote missing %q; ls-remote=%q", wantRef, remoteRef)
		}
		if gotHead := strings.TrimSpace(runMoveTestGit(t, fx.repoDir, "rev-parse", "HEAD")); gotHead != fx.baseHead {
			t.Fatalf("predecessor work branch HEAD changed: got %q, want %q", gotHead, fx.baseHead)
		}
		remoteBranchTip := strings.Fields(strings.TrimSpace(runMoveTestGit(t, "", "ls-remote", "--heads", fx.bareRemote, "refs/heads/"+fx.branch)))
		if len(remoteBranchTip) == 0 || remoteBranchTip[0] != fx.baseHead {
			t.Fatalf("remote work branch tip changed: got %v, want %q", remoteBranchTip, fx.baseHead)
		}

		for _, wantNotCrossed := range []string{"app/debug.log", "outside.txt"} {
			if !slices.Contains(res.NotCrossed, wantNotCrossed) {
				t.Errorf("NotCrossed = %v, missing %q", res.NotCrossed, wantNotCrossed)
			}
		}

		// Materialize successor into a clean temp dir and verify branch + exact uncommitted diff.
		successorDir := filepath.Join(t.TempDir(), "successor-app")
		mat, err := d.MaterializeFromMoveCheckpoint(context.Background(), worktree.MaterializeMoveCheckpointSpec{
			TargetDir:     successorDir,
			RemoteURL:     fx.bareRemote,
			MoveID:        moveID,
			CheckpointRef: wantRef,
		})
		if err != nil {
			t.Fatalf("MaterializeFromMoveCheckpoint: %v", err)
		}
		if mat.Branch != fx.branch {
			t.Fatalf("successor branch = %q, want %q", mat.Branch, fx.branch)
		}
		if gotHead := strings.TrimSpace(runMoveTestGit(t, successorDir, "rev-parse", "HEAD")); gotHead != fx.baseHead {
			t.Fatalf("successor HEAD = %q, want %q", gotHead, fx.baseHead)
		}
		successorStatus := runMoveTestGit(t, successorDir, "status", "--porcelain")
		if successorStatus != fx.predecessorStatus {
			t.Fatalf("git status --porcelain mismatch:\ngot:\n%s\nwant:\n%s", successorStatus, fx.predecessorStatus)
		}
		if _, err := os.Stat(filepath.Join(successorDir, "debug.log")); !os.IsNotExist(err) {
			t.Fatalf("ignored file debug.log should not exist in successor; err=%v", err)
		}

		// DeleteMoveCheckpoint deletes remote ref on chain end.
		if err := d.DeleteMoveCheckpoint(context.Background(), fx.bareRemote, moveID); err != nil {
			t.Fatalf("DeleteMoveCheckpoint: %v", err)
		}
		if after := strings.TrimSpace(runMoveTestGit(t, "", "ls-remote", fx.bareRemote, wantRef)); after != "" {
			t.Fatalf("checkpoint ref still present after DeleteMoveCheckpoint: %q", after)
		}
	})

	t.Run("push-hook failure returns typed refusal, keeps predecessor alive, unfreezes PTY input, emits no moved status", func(t *testing.T) {
		t.Parallel()
		fx := setupMoveWorkareaFixture(t)
		hookPath := filepath.Join(fx.bareRemote, "hooks", "pre-receive")
		if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho 'hook rejected checkpoint' >&2\nexit 1\n"), 0o600); err != nil {
			t.Fatalf("install pre-receive hook: %v", err)
		}
		if err := os.Chmod(hookPath, 0o700); err != nil { //nolint:gosec // test pre-receive hook in t.TempDir must be executable
			t.Fatalf("chmod pre-receive hook: %v", err)
		}

		d := &Daemon{}
		sess, err := ptyhost.Spawn(ptyhost.Spec{
			Command: []string{"/bin/sh", "-c", "cat"},
		})
		if err != nil {
			t.Fatalf("ptyhost.Spawn: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = sess.Stop(ctx)
		})

		handle := &daemonMovePTYHandle{
			sess:   sess,
			events: make(chan agent.Event),
		}
		var emittedCount atomic.Int32
		if err := d.RegisterMoveSession(&MoveSessionBinding{
			SessionID:    "sess-move-push-fail",
			Class:        MoveSessionClassPTY,
			WorkareaRoot: fx.workareaRoot,
			Handle:       handle,
			EmitTerminalStatus: func(_ context.Context, _ string, _ *StopForMoveResult) error {
				emittedCount.Add(1)
				return nil
			},
		}); err != nil {
			t.Fatalf("RegisterMoveSession: %v", err)
		}

		_, err = d.StopForMove(context.Background(), StopForMoveRequest{
			SessionID:        "sess-move-push-fail",
			MoveID:           "move-hook-reject",
			PTYQuietInterval: 20 * time.Millisecond,
			StopBound:        2 * time.Second,
		})
		var refusal *runner.MoveStopRefusalError
		if !errors.As(err, &refusal) || refusal.Code != runner.MoveRefusalCheckpointPushFailed {
			t.Fatalf("StopForMove err = %v, want *runner.MoveStopRefusalError{Code: %q}", err, runner.MoveRefusalCheckpointPushFailed)
		}
		if emittedCount.Load() != 0 {
			t.Fatalf("terminal moved status emitted %d time(s) after push refusal, want 0", emittedCount.Load())
		}
		if sess.InputFrozen() {
			t.Fatal("PTY input remained frozen after checkpoint push refusal")
		}
		if _, writeErr := sess.WriteInput([]byte("keep working\n")); writeErr != nil {
			t.Fatalf("WriteInput failed after refusal unfreeze: %v", writeErr)
		}
		select {
		case <-sess.Done():
			t.Fatal("predecessor PTY process terminated despite checkpoint push refusal")
		default:
		}
		wantRef := worktree.MoveCheckpointRefPrefix + "move-hook-reject"
		if got := strings.TrimSpace(runMoveTestGit(t, "", "ls-remote", fx.bareRemote, wantRef)); got != "" {
			t.Fatalf("rejected checkpoint ref unexpectedly exists on remote: %q", got)
		}
	})

	t.Run("PTY safe-point timeout refuses without ending predecessor or emitting moved status", func(t *testing.T) {
		t.Parallel()
		fx := setupMoveWorkareaFixture(t)
		d := &Daemon{}
		sess, err := ptyhost.Spawn(ptyhost.Spec{
			Command: []string{"/bin/sh", "-c", "while true; do printf 'working\\n'; sleep 0.01; done"},
		})
		if err != nil {
			t.Fatalf("ptyhost.Spawn: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = sess.Stop(ctx)
		})

		var emittedCount atomic.Int32
		if err := d.RegisterMoveSession(&MoveSessionBinding{
			SessionID:    "sess-move-noisy-pty",
			Class:        MoveSessionClassPTY,
			WorkareaRoot: fx.workareaRoot,
			Handle:       &daemonMovePTYHandle{sess: sess, events: make(chan agent.Event)},
			EmitTerminalStatus: func(_ context.Context, _ string, _ *StopForMoveResult) error {
				emittedCount.Add(1)
				return nil
			},
		}); err != nil {
			t.Fatalf("RegisterMoveSession: %v", err)
		}

		_, err = d.StopForMove(context.Background(), StopForMoveRequest{
			SessionID:        "sess-move-noisy-pty",
			MoveID:           "move-quiet-timeout",
			PTYQuietInterval: 100 * time.Millisecond,
			StopBound:        120 * time.Millisecond,
		})
		var refusal *runner.MoveStopRefusalError
		if !errors.As(err, &refusal) || refusal.Code != runner.MoveRefusalSafePointTimeout {
			t.Fatalf("StopForMove err = %v, want *runner.MoveStopRefusalError{Code: %q}", err, runner.MoveRefusalSafePointTimeout)
		}
		if emittedCount.Load() != 0 {
			t.Fatalf("terminal status emitted %d time(s) on safe-point refusal, want 0", emittedCount.Load())
		}
		if sess.InputFrozen() {
			t.Fatal("PTY input frozen after safe-point timeout refusal")
		}
		select {
		case <-sess.Done():
			t.Fatal("predecessor exited on safe-point timeout refusal")
		default:
		}
	})

	t.Run("headless StopForMove via HTTP route records lostWork and validates moveId", func(t *testing.T) {
		t.Parallel()
		fx := setupMoveWorkareaFixture(t)
		d := &Daemon{}
		srv := NewServer(d)

		h := &daemonMoveHeadlessHandle{events: make(chan agent.Event, 4)}
		ctrl := runner.NewHeadlessMoveController(h, agent.Capabilities{SupportsInterrupt: true})
		ctrl.ObserveEvent(agent.ToolUseEvent{ToolUseID: "tool-99", ToolName: "Shell"})

		if err := d.RegisterMoveSession(&MoveSessionBinding{
			SessionID:          "sess-move-hl-1",
			Class:              MoveSessionClassHeadless,
			WorkareaRoot:       fx.workareaRoot,
			Handle:             h,
			HeadlessController: ctrl,
			Capabilities:       agent.Capabilities{SupportsInterrupt: true},
		}); err != nil {
			t.Fatalf("RegisterMoveSession: %v", err)
		}

		// Invalid moveId -> 400 Bad Request.
		badReq := httptest.NewRequest(http.MethodPost, "/api/daemon/sessions/sess-move-hl-1/move-stop", bytes.NewBufferString(`{"moveId":"../escape"}`))
		badRec := httptest.NewRecorder()
		srv.httpd.Handler.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("invalid moveId status = %d, want 400 (body=%s)", badRec.Code, badRec.Body.String())
		}

		// Valid moveId -> 200 OK with lostWork + checkpoint.
		req := httptest.NewRequest(http.MethodPost, "/api/daemon/sessions/sess-move-hl-1/move-stop", bytes.NewBufferString(`{"moveId":"move-hl-001","stopBoundMs":40}`))
		rec := httptest.NewRecorder()
		srv.httpd.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("move-stop status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var resp StopForMoveResult
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp.StopReason != shimwire.StopReasonSessionMove || resp.TerminalStatus != "moved" {
			t.Errorf("unexpected response status/reason: %+v", resp)
		}
		if !resp.Interrupted || !h.interrupted.Load() || !h.stopped.Load() {
			t.Errorf("expected headless interrupt + stop, got %+v", resp)
		}
		if len(resp.LostWork) != 1 || resp.LostWork[0].ToolUseID != "tool-99" {
			t.Fatalf("LostWork = %+v, want tool-99", resp.LostWork)
		}
	})
}
