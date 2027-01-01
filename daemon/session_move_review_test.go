package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

func postMove(d *Daemon, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	NewServer(d).handleSessionMoveStop(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), "live")
	return w
}

func TestMoveIntentRefusal(t *testing.T) {
	fx := setupMoveWorkareaFixture(t)
	runMoveTestGit(t, fx.repoDir, "add", "-f", "-N", "debug.log")
	h := &daemonMoveHeadlessHandle{}
	d := adoptWaitingHeadless(t, fx, runner.NewHeadlessMoveController(h, agent.Capabilities{}))
	w := postMove(d, `{"moveId":"intent"}`)
	var refusal moveStopHTTPRefusal
	if w.Code != 409 || json.Unmarshal(w.Body.Bytes(), &refusal) != nil || !strings.Contains(refusal.Error, "debug.log") || !strings.Contains(refusal.Error, "git reset") || h.stopped.Load() {
		t.Fatalf("intent returned %d, error=%q stopped=%v", w.Code, refusal.Error, h.stopped.Load())
	}
}

func TestMoveStrictBody(t *testing.T) {
	h := &daemonMoveHeadlessHandle{}
	d := adoptWaitingHeadless(t, setupMoveWorkareaFixture(t), runner.NewHeadlessMoveController(h, agent.Capabilities{}))
	const valid = `{"moveId":"one"}`
	for i, body := range []string{valid + " {}", valid + "!", `{"moveId":"one","moveId":"two"}`, `{"MoveId":"one"}`, `{"moveId":"one","unknown":1}`, valid + strings.Repeat(" ", 1<<16), `null`, `[]`, `{"moveId":"one","remote":null}`, `{"moveId":"one","stopBoundMs":null}`} {
		w := postMove(d, body)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_request") || h.stopped.Load() {
			t.Errorf("case %d returned %d stopped=%v", i, w.Code, h.stopped.Load())
		}
	}
	if w := postMove(&Daemon{}, valid+strings.Repeat(" ", (1<<16)-len(valid))); w.Code != 404 {
		t.Errorf("valid body returned %d", w.Code)
	}
}

func TestMoveWholeLimit(t *testing.T) {
	for _, field := range []string{"stopBoundMs", "ptyQuietIntervalMs"} {
		if w := postMove(&Daemon{}, `{"moveId":"one","timeoutMs":20,"`+field+`":21}`); w.Code != 400 {
			t.Errorf("%s larger than timeout returned %d", field, w.Code)
		}
	}
	root := t.TempDir()
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", root, root, []string{"cat"})
	stubMoveCapture(d)
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}, SupportsRead: true, ReadTranscript: func(ctx context.Context) (agent.TranscriptReadResult, error) {
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
		return agent.TranscriptReadResult{}, nil
	}})
	start := time.Now()
	w := postMove(d, `{"moveId":"one","timeoutMs":800,"ptyQuietIntervalMs":10}`)
	var res StopForMoveResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.TranscriptCompleteness != agent.TranscriptCompletenessNone || !strings.Contains(strings.Join(res.TranscriptGaps, " "), "timeout") || time.Since(start) > time.Second {
		t.Fatalf("transcript timeout returned %d gaps=%v", w.Code, res.TranscriptGaps)
	}
}

func TestMovePrepareNoAnswer(t *testing.T) {
	root := t.TempDir()
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", root, root, []string{"cat"})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{TurnCompleted: func() (bool, <-chan struct{}) { time.Sleep(500 * time.Millisecond); return true, nil }})
	start := time.Now()
	w := postMove(d, `{"moveId":"one","timeoutMs":100}`)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "timeout") || time.Since(start) > 400*time.Millisecond {
		t.Fatalf("unanswered prepare returned %d", w.Code)
	}
	time.Sleep(550 * time.Millisecond)
	if shim.Session().InputFrozen() {
		t.Fatal("late prepare froze input")
	}
}

func TestMoveShortDefaults(t *testing.T) {
	root := t.TempDir()
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", root, root, []string{"cat"})
	// Exercise the default quiet interval without spending the rest of the
	// short budget waiting for signal escalation.
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	stubMoveCapture(d)
	w := postMove(d, `{"moveId":"short","timeoutMs":6000}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"finalCaptureReserveMs":3000`) {
		t.Fatalf("short defaults returned %d %s", w.Code, w.Body)
	}
}

func TestMovePrepareLimitReason(t *testing.T) {
	root := t.TempDir()
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", root, root, []string{"cat"})
	shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{TurnCompleted: func() (bool, <-chan struct{}) { return false, make(chan struct{}) }})
	w := postMove(d, `{"moveId":"waiting","timeoutMs":300}`)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "300ms") || shim.Session().InputFrozen() {
		t.Fatalf("missing limit: %d %s", w.Code, w.Body)
	}
}

func TestMoveCommitBudget(t *testing.T) {
	for _, scenario := range []string{"extended", "unconfirmed"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", root, root, []string{"cat"})
			stubMoveCapture(d)
			check := func(ctx context.Context) {
				end, ok := ctx.Deadline()
				if !ok || time.Until(end) < 3*time.Minute || time.Until(end) > 6*time.Minute {
					t.Error("extended move deadline did not reach shim")
				}
			}
			entered, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExit: func(ctx context.Context) error {
				if scenario == "unconfirmed" {
					// Simulate a peer that sends no Commit answer until after the deadline.
					close(entered)
					<-release
				} else {
					check(ctx)
				}
				_, err := shim.Session().WriteCleanExit(ctx, []byte{4})
				return err
			}, SupportsRead: true, ReadTranscript: func(ctx context.Context) (agent.TranscriptReadResult, error) {
				if scenario == "extended" {
					check(ctx)
				}
				return agent.TranscriptReadResult{}, nil
			}})
			if scenario == "extended" {
				if w := postMove(d, `{"moveId":"long","timeoutMs":360000,"ptyQuietIntervalMs":10}`); w.Code != 200 {
					t.Fatalf("extended move: %d", w.Code)
				}
				return
			}
			reply := make(chan *httptest.ResponseRecorder, 1)
			go func() { reply <- postMove(d, `{"moveId":"unconfirmed","timeoutMs":8000,"ptyQuietIntervalMs":10}`) }()
			select {
			case <-entered:
			case w := <-reply:
				t.Fatalf("move returned %d before Commit", w.Code)
			case <-time.After(10 * time.Second):
				t.Fatal("Commit never started")
			}
			w := <-reply
			ref := worktree.MoveCheckpointRefPrefix + "unconfirmed"
			if w.Code != 500 || !strings.Contains(w.Body.String(), ref) || !strings.Contains(w.Body.String(), "incomplete") {
				t.Fatalf("unconfirmed commit returned %d without recovery", w.Code)
			}
		})
	}
}

func TestMoveCleanupBudget(t *testing.T) {
	first, second := setupMoveWorkareaFixture(t), setupMoveWorkareaFixture(t)
	if err := os.Rename(second.repoDir, filepath.Join(first.workareaRoot, "second")); err != nil {
		t.Fatal(err)
	}
	hook := func(remote, name, body string) {
		t.Helper()
		if err := testexec.WriteFile(filepath.Join(remote, "hooks", name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	hook(second.bareRemote, "pre-receive", "touch entered; sleep 40")
	hook(first.bareRemote, "post-receive", "read -r old new ref; case $new in 0000000000000000000000000000000000000000) touch deleting; sleep 40;; esac")
	d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", first.workareaRoot, first.repoDir, []string{"cat"})
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(`{"moveId":"shared","timeoutMs":15000,"ptyQuietIntervalMs":10}`))
	done := make(chan struct{})
	start := time.Now()
	go func() {
		NewServer(d).handleSessionMoveStop(w, req, "live")
		close(done)
	}()
	waitMoveCondition(t, func() bool { _, err := os.Stat(filepath.Join(second.bareRemote, "entered")); return err == nil })
	// Both receive hooks stay blocked until their respective deadlines.
	select {
	case <-done:
	case <-time.After(time.Until(start.Add(15250 * time.Millisecond))):
		t.Fatal("cleanup exceeded move timeout")
	}
	if _, err := os.Stat(filepath.Join(first.bareRemote, "deleting")); err != nil || !strings.Contains(w.Body.String(), "could not verify or remove checkpoint") {
		t.Error("missing rollback timeout warning")
	}
	if w.Code != 409 || !strings.Contains(w.Body.String(), "may still appear") || !strings.Contains(w.Body.String(), "second") || !strings.Contains(w.Body.String(), "another move id") {
		t.Error("missing uncertain push warning")
	}
	if runMoveTestGit(t, "", "ls-remote", first.bareRemote, worktree.MoveCheckpointRefPrefix+"shared") != "" {
		t.Error("first reference remains")
	}
	if _, err := shim.Session().WriteInput([]byte("alive\n")); err != nil || shim.Session().InputFrozen() {
		t.Fatal("input still frozen")
	}
}

func TestMoveTerminalInput(t *testing.T) {
	// The program owns its prompt. In particular, restored text need never
	// have crossed the viewer input path. Record every byte in raw mode.
	const program = `
stty raw -echo || exit 1
printf '%s' "$1"
: > "$2"
case "$1" in
  'Question?') exec cat >> "$2" ;;
  '') count=1 ;;
  *) count=2 ;;
esac
exec dd bs=1 count="$count" >> "$2" 2>/dev/null`
	for _, tc := range []struct{ name, prompt, want string }{
		{"empty", "", "\x03"},
		{"restored", "previous prompt", "\x03\x03"},
		{"question", "Question?", "\x03\x03\x03\x03"},
		{"multiline", "line one\nline two", "\x03\x03"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := setupMoveWorkareaFixture(t)
			log := filepath.Join(t.TempDir(), "received")
			cmd := []string{"sh", "-c", program, "sh", tc.prompt, log}
			d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, cmd)
			sess := shim.Session()
			hooks := sessionshim.PTYMoveHooks{CleanExitBytes: []byte("/exit\r")}
			if tc.name == "question" {
				hooks.CleanExit = sess.InterruptForMove
			}
			shim.SetPTYMoveHooks(hooks)
			for end := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
				if _, err := os.Stat(log); err == nil {
					break
				}
				if time.Now().After(end) || t.Context().Err() != nil {
					t.Fatal("terminal not ready")
				}
			}
			w := postMove(d, `{"moveId":"draft","ptyQuietIntervalMs":50,"timeoutMs":120000}`)
			got, err := os.ReadFile(log)
			if err != nil || string(got) != tc.want {
				t.Fatalf("move input %q, want %q (%v)", got, tc.want, err)
			}
			select {
			case <-sess.Done():
			default:
				t.Fatal("terminal still running")
			}
			var result StopForMoveResult
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.TerminalStatus != "moved" || result.EscalatedToSignal != (tc.name == "question") || !result.UnsentInputNotCarried {
				t.Fatalf("move response %d %s", w.Code, w.Body)
			}
			dst := filepath.Join(t.TempDir(), "successor")
			if _, err := d.MaterializeFromMoveCheckpoint(t.Context(), worktree.MaterializeMoveCheckpointSpec{TargetDir: dst, RemoteURL: fx.bareRemote, MoveID: "draft"}); err != nil {
				t.Fatal(err)
			}
			if got := runMoveTestGit(t, dst, "status", "--porcelain"); got != fx.predecessorStatus {
				t.Fatalf("restored work %q", got)
			}
		})
	}
}

func TestMoveBeforePrepare(t *testing.T) {
	for _, mode := range []string{"legacy", "unknown", "missing", "link", "file"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			if mode == "unknown" {
				root = ""
			}
			d, _, s, c := startAndAdoptPTYShim(t, "org", "live", root, root, []string{"cat"})
			switch mode {
			case "missing", "link", "file":
				if err := os.Rename(root, root+".old"); err != nil {
					t.Fatal(err)
				}
				if mode == "link" {
					if err := os.Symlink(root+".old", root); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "file" {
					if err := os.WriteFile(root, nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			case "legacy":
				delete(c.Hello().Extensions.Values, shimwire.ExtMoveGroupExit)
			}
			entered := make(chan struct{}, 1)
			s.SetPTYMoveHooks(sessionshim.PTYMoveHooks{TurnCompleted: func() (bool, <-chan struct{}) {
				select {
				case entered <- struct{}{}:
				default:
				}
				return true, nil
			}})
			w := postMove(d, `{"moveId":"before","ptyQuietIntervalMs":5}`)
			if len(entered) != 0 || w.Code != 409 || (mode == "legacy" && !strings.Contains(w.Body.String(), "host update")) {
				t.Fatalf("prepare calls=%d status=%d", len(entered), w.Code)
			}
		})
	}
}

func TestMoveCaptureReserve(t *testing.T) {
	for _, n := range []string{"-1", "1000", "1001", "null", "1.5"} {
		if w := postMove(&Daemon{}, `{"moveId":"one","timeoutMs":1000,"finalCaptureReserveMs":`+n+`}`); w.Code != 400 {
			t.Errorf("reserve %s returned %d", n, w.Code)
		}
	}
	root := t.TempDir()
	d, _, s, _ := startAndAdoptPTYShim(t, "org", "live", root, root, []string{"cat"})
	stubMoveCapture(d)
	s.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}, SupportsRead: true, ReadTranscript: func(ctx context.Context) (agent.TranscriptReadResult, error) {
		end, _ := ctx.Deadline()
		if time.Until(end) > 3*time.Second {
			t.Error("reserve did not reach transcript")
		}
		return agent.TranscriptReadResult{}, nil
	}})
	w := postMove(d, `{"moveId":"one","ptyQuietIntervalMs":10,"timeoutMs":10000,"finalCaptureReserveMs":7500}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"finalCaptureReserveMs":7500`) {
		t.Fatalf("explicit reserve returned %d", w.Code)
	}
}

func stubMoveCapture(d *Daemon) {
	d.movePublish = func(_ context.Context, _, id string, _ worktree.CreateMoveCheckpointOptions) (*worktree.MoveCheckpointResult, error) {
		return &worktree.MoveCheckpointResult{MoveID: id, Repos: []worktree.MoveCheckpointRepo{{RepoPath: ".", CheckpointRef: worktree.MoveCheckpointRefPrefix + id}}}, nil
	}
	d.moveRefresh = func(_ context.Context, _ string, first worktree.MoveCheckpointResult, _ worktree.CreateMoveCheckpointOptions) (worktree.MoveCheckpointResult, error) {
		return first, nil
	}
}

type unprovenMovePeer struct{}

func (unprovenMovePeer) Close() error { return nil }
func (unprovenMovePeer) MoveControl(_ context.Context, req shimwire.MoveControl) (shimwire.MoveControl, error) {
	if req.Action == shimwire.MoveControlPrepare {
		return shimwire.MoveControl{RequestID: 1, Status: "prepared"}, nil
	}
	return shimwire.MoveControl{RequestID: 2, Status: "committed"}, nil
}

func TestMoveMissingProof(t *testing.T) {
	d := &Daemon{}
	stubMoveCapture(d)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	res, err := d.moveWithPeer(ctx, ctx, "live", StopForMoveRequest{MoveID: "proof"}, t.TempDir(), unprovenMovePeer{})
	if err == nil || !strings.Contains(err.Error(), "incomplete") || res == nil || res.TerminalStatus == "moved" || len(res.Checkpoint.Repos) != 1 {
		t.Fatal("unproven commit did not retain an incomplete checkpoint")
	}
}

func TestMoveLegacyExitGrace(t *testing.T) {
	root := t.TempDir()
	d, _, s, c := startAndAdoptPTYShim(t, "org", "live", root, root, []string{"cat"})
	delete(c.Hello().Extensions.Values, shimwire.ExtMoveExitGrace)
	s.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
	w := postMove(d, `{"moveId":"legacy","ptyQuietIntervalMs":10,"exitGraceMs":100}`)
	var res StopForMoveResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.ExitGraceMs != nil || !strings.Contains(res.Warning, "Older shim") {
		t.Fatalf("legacy grace: %d %q", w.Code, res.Warning)
	}
}
