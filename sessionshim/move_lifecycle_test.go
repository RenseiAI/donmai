package sessionshim

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/fakeclock"
	"github.com/RenseiAI/donmai/shimwire"
)

func TestMoveControllerLifetime(t *testing.T) {
	for _, mode := range []string{"replace", "close"} {
		t.Run(mode, func(t *testing.T) {
			reg, s, id, ctrl := startKeepaliveShim(t, fakeclock.New(time.Now()), time.Minute)
			defer func() { _ = ctrl.Close() }()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			prepare := func(c *Controller) {
				prep, err := c.MoveControl(ctx, shimwire.MoveControl{Action: shimwire.MoveControlPrepare, QuietIntervalNanos: int64(time.Millisecond)})
				if err != nil || prep.Status != "prepared" || !s.Session().InputFrozen() {
					t.Fatalf("prepare = %q %v", prep.Status, err)
				}
			}
			prepare(ctrl)
			var next *Controller
			if mode == "close" {
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				rec, err := reg.Get(id)
				if err != nil {
					t.Fatal(err)
				}
				next, err = Dial(ctx, rec, ControllerOptions{ControllerID: "next"})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = next.Close() }()
			}
			s.mu.Lock()
			pending := s.movePrepareTimer != nil || s.moveOwner != nil || s.movePrepared
			s.mu.Unlock()
			if pending || s.Session().InputFrozen() {
				t.Fatal("old preparation still active")
			}
			if next != nil {
				prepare(next)
				s.autoAbortPreparedMove(1)
				if !s.Session().InputFrozen() {
					t.Fatal("old timeout aborted successor")
				}
			}
		})
	}
}

func TestMoveGeneration(t *testing.T) {
	for _, gen := range []shimwire.Generation{0, 1} {
		t.Run(fmt.Sprint(gen), func(t *testing.T) {
			var buf bytes.Buffer
			ctrl := &controllerConn{w: shimwire.NewWriter(&buf), selected: shimwire.V6}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			owner := &moveAttempt{ctrl: ctrl, id: 1, ctx: ctx, cancel: cancel, released: make(chan struct{})}
			s := &Shim{ctrl: ctrl, gen: 2, moveOwner: owner, movePrepared: true}
			abort := shimwire.MoveControl{Action: shimwire.MoveControlAbort, RequestID: 2, PrepareID: 1}
			err := s.dispatchMoveControl(ctrl, shimwire.HeartbeatMsg{Generation: gen, MoveControl: &abort}, nil)
			if err != nil || ctx.Err() != nil || s.moveOwner != owner || !s.movePrepared {
				t.Fatalf("stale abort changed preparation: %v", err)
			}
			msg, err := shimwire.NewReader(&buf).Read()
			if err != nil {
				t.Fatal(err)
			}
			reply, err := shimwire.DecodeError(msg.Body)
			if err != nil || reply.Code != shimwire.CodeStaleGeneration {
				t.Fatalf("expected stale generation: %v %v", reply.Code, err)
			}
		})
	}
}

type moveTestRefusal struct{ error }

func (moveTestRefusal) MoveRefusalCode() string { return "session_not_running" }

func TestMoveWrappedRefusal(t *testing.T) {
	r := NewInProcessRunner(func() {})
	r.SetMoveHooks(InProcessMoveHooks{Prepare: func(context.Context, time.Duration) (HeadlessMovePrepareResult, error) {
		return HeadlessMovePrepareResult{}, fmt.Errorf("prepare: %w", moveTestRefusal{context.Canceled})
	}})
	s := &Shim{runner: r}
	reply := s.handleHeadlessMoveControl(t.Context(), nil, shimwire.MoveControl{Action: shimwire.MoveControlPrepare})
	if reply.Status != "refused" || reply.RefusalCode != "session_not_running" {
		t.Errorf("refused with %q", reply.RefusalCode)
	}
}

func TestMoveUncertainCommit(t *testing.T) {
	r := NewInProcessRunner(func() {})
	var aborted int
	r.SetMoveHooks(InProcessMoveHooks{
		Prepare: func(context.Context, time.Duration) (HeadlessMovePrepareResult, error) {
			return HeadlessMovePrepareResult{}, nil
		},
		Commit: func(context.Context) error { return context.DeadlineExceeded },
		Abort:  func() { aborted++ },
	})
	s := &Shim{runner: r}
	reply := s.handleHeadlessMoveControl(t.Context(), nil, shimwire.MoveControl{Action: shimwire.MoveControlCommit})
	if reply.Status != "failed" || aborted != 0 {
		t.Errorf("status=%q abort calls=%d", reply.Status, aborted)
	}
}

type moveDeadlineRunner struct {
	*reasonRecordingRunner
	deadline time.Time
}

func (r *moveDeadlineRunner) StopWithReason(ctx context.Context, reason shimwire.StopReason) error {
	r.deadline, _ = ctx.Deadline()
	return r.reasonRecordingRunner.StopWithReason(ctx, reason)
}

func TestMoveStopDeadline(t *testing.T) {
	r := &moveDeadlineRunner{reasonRecordingRunner: newReasonRecordingRunner()}
	s := &Shim{runner: r}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	want, _ := ctx.Deadline()
	if err := s.terminateRunnerWithReason(ctx, shimwire.StopReasonSessionMove); err != nil || !r.deadline.Equal(want) {
		t.Errorf("move deadline shortened: %v", err)
	}
}

func TestMoveTerminalProof(t *testing.T) {
	_, s, _, c := startKeepaliveShim(t, fakeclock.New(time.Now()), time.Minute)
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := s.Terminate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, read := range []bool{false, true} {
		t.Run(fmt.Sprintf("read=%t", read), func(t *testing.T) {
			pending := &Shim{sess: s.sess, terminalDone: make(chan struct{})}
			pending.SetPTYMoveHooks(PTYMoveHooks{SupportsRead: read, ReadTranscript: func(context.Context) (agent.TranscriptReadResult, error) {
				return agent.TranscriptReadResult{Completeness: agent.TranscriptCompletenessNone}, nil
			}})
			wait, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			reply := pending.handlePTYMoveControl(wait, nil, shimwire.MoveControl{Action: shimwire.MoveControlCommit})
			if reply.Status != "failed" {
				t.Fatalf("without terminal record: %q", reply.Status)
			}
		})
	}
}

func TestMoveTailCompleteness(t *testing.T) {
	_, s, _, c := startKeepaliveShim(t, fakeclock.New(time.Now()), time.Minute)
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := s.Terminate(ctx); err != nil {
		t.Fatal(err)
	}
	s.SetPTYMoveHooks(PTYMoveHooks{
		HadTailEvents: func() bool { return true },
		SupportsRead:  true,
		ReadTranscript: func(context.Context) (agent.TranscriptReadResult, error) {
			return agent.TranscriptReadResult{Completeness: agent.TranscriptCompletenessNone}, nil
		},
	})
	reply := s.handlePTYMoveControl(ctx, nil, shimwire.MoveControl{Action: shimwire.MoveControlCommit})
	if reply.Status != "committed" || reply.TranscriptCompleteness != "partial" {
		t.Fatalf("status=%q completeness=%q", reply.Status, reply.TranscriptCompleteness)
	}
}

type unprovedMoveRunner struct{ *InProcessRunner }

func (unprovedMoveRunner) HarnessGroupsReaped() (bool, error) { return false, nil }

func TestMoveRequiresGroupProof(t *testing.T) {
	reg, err := NewRegistry(shortTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	proc := NewInProcessRunner(func() {})
	proc.SetMoveHooks(InProcessMoveHooks{Commit: func(context.Context) error { proc.Finish(RunnerExit{}); return nil }})
	shim, err := StartHeadless(HeadlessOptions{Identity: Identity{OrgID: "org", SessionID: "proof"}, Registry: reg, Runner: unprovedMoveRunner{proc}, Orphan: settledOrphanPolicy(), ProcessEpoch: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shim.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	reply := shim.handleHeadlessMoveControl(ctx, nil, shimwire.MoveControl{Action: shimwire.MoveControlCommit})
	if reply.Status != "failed" {
		t.Fatalf("unproved process group: %s", reply.Status)
	}
}

func TestMoveExitDecision(t *testing.T) {
	for _, mode := range []string{"late", "abort", "timeout", "refusal", "partial", "disconnect", "lost", "exited"} {
		t.Run(mode, func(t *testing.T) {
			_, s, _, c := startKeepaliveShim(t, fakeclock.New(time.Now()), time.Minute)
			defer func() { _ = c.Close() }()
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			finish := s.Session().AwaitMoveDecision
			if mode == "late" && finish(time.Second) {
				t.Fatal("ordinary teardown held")
			}
			if mode == "exited" {
				if err := s.Terminate(ctx); err != nil {
					t.Fatal(err)
				}
			}
			prep, err := c.MoveControl(ctx, shimwire.MoveControl{Action: shimwire.MoveControlPrepare, QuietIntervalNanos: int64(time.Millisecond)})
			if mode == "late" {
				if err != nil || prep.Status != "refused" {
					t.Fatalf("late prepare = %q %v", prep.Status, err)
				}
				return
			}
			if err != nil || prep.Status != "prepared" {
				t.Fatalf("prepare = %q %v", prep.Status, err)
			}
			if mode == "timeout" {
				start := time.Now()
				if !finish(50*time.Millisecond) || time.Since(start) < 50*time.Millisecond || time.Since(start) > time.Second {
					t.Fatal("missing bounded wait")
				}
				return
			}
			done := make(chan bool, 1)
			go func() { done <- finish(2 * time.Second) }()
			select {
			case <-done:
				t.Fatal("teardown raced preparation")
			case <-time.After(30 * time.Millisecond):
			}
			if mode == "lost" {
				_ = c.Close()
				if !<-done {
					t.Fatal("controller loss released folder")
				}
				return
			}
			action := shimwire.MoveControlCommit
			if mode == "abort" {
				action = shimwire.MoveControlAbort
			}
			s.SetPTYMoveHooks(PTYMoveHooks{CleanExit: func(ctx context.Context) error {
				if mode != "refusal" {
					if _, err := s.Session().WriteCleanExit(ctx, []byte("x")); err != nil {
						return err
					}
				}
				if mode == "disconnect" {
					_ = c.Close()
					<-ctx.Done()
				}
				return fmt.Errorf("exit interrupted")
			}})
			reply, err := c.MoveControl(ctx, shimwire.MoveControl{Action: action, PrepareID: prep.RequestID})
			want := map[string]string{"abort": "aborted", "partial": "failed", "refusal": "refused", "exited": "committed"}
			if mode != "disconnect" && (err != nil || reply.Status != want[mode]) {
				t.Errorf("decision = %q %v", reply.Status, err)
			}
			if kept := <-done; kept != (mode != "abort" && mode != "refusal") {
				t.Errorf("retention = %v", kept)
			}
		})
	}
}

func TestMoveRefusalReleasesBeforeReply(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	conn, _ := cleanupTestUnixPair(t)
	ctrl := &controllerConn{conn: conn, w: shimwire.NewWriter(a), selected: shimwire.V6}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &Shim{phase: shimwire.PhaseRunning, gen: 1, ctrl: ctrl, movePrepared: true, moveOwner: &moveAttempt{id: 1, ctrl: ctrl, ctx: ctx, cancel: cancel, released: make(chan struct{})}}
	msg := shimwire.HeartbeatMsg{Generation: 1, MoveControl: &shimwire.MoveControl{Action: shimwire.MoveControlCommit, RequestID: 2, PrepareID: 1}}
	if err := s.dispatchMoveControl(ctrl, msg, func(context.Context, *controllerConn, shimwire.MoveControl) shimwire.MoveControl {
		return shimwire.MoveControl{Action: shimwire.MoveControlCommit, RequestID: 2, Status: "refused"}
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.moveOwner != nil || ctx.Err() == nil {
		t.Fatal("refusal still owns move during reply")
	}
}
