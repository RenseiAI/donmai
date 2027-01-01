package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// preparedRun is a run behind a real headless shim whose move is prepared.
type preparedRun struct {
	ctrl      *sessionshim.Controller
	prepareID uint64
	done      chan struct{}
	res       *Result
}

func startPreparedRun(t *testing.T, l *preparedLaunch) *preparedRun {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mv") // a socket path must stay short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	reg, err := sessionshim.NewRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	proc := sessionshim.NewInProcessRunner(cancel)
	id := sessionshim.Identity{OrgID: "org", SessionID: "session"}
	shim, err := sessionshim.StartHeadless(sessionshim.HeadlessOptions{
		Identity: id, Registry: reg, Runner: proc, WorkareaPath: dir, ProcessEpoch: 1,
		Orphan: sessionshim.OrphanPolicy{Deadline: 30 * time.Second, TerminationGrace: 100 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := reg.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	r := &preparedRun{done: make(chan struct{})}
	r.ctrl, err = sessionshim.Dial(t.Context(), rec, sessionshim.ControllerOptions{
		ControllerID: "daemon", DialTimeout: 10 * time.Second, Workload: sessionshim.WorkloadHeadless,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.ctrl.Close() })

	// The run waits here until the move is prepared, so every stop below
	// falls between Prepare and Commit.
	hooked, prepared := make(chan struct{}), make(chan struct{})
	l.h.runner.onMoveControllerReady = func(c *HeadlessMoveController) {
		proc.SetMoveHooks(sessionshim.InProcessMoveHooks{
			Prepare: func(ctx context.Context, bound time.Duration) (sessionshim.HeadlessMovePrepareResult, error) {
				res, err := c.Prepare(ctx, bound)
				return sessionshim.HeadlessMovePrepareResult{Interrupted: res.Interrupted}, err
			},
			Retain: c.RetainMoveFolder,
			Abort:  c.Abort,
			Commit: func(ctx context.Context) error { _, err := c.Commit(ctx, 10*time.Second); return err },
		})
		close(hooked)
		<-prepared
	}
	go func() {
		defer close(r.done)
		r.res, _ = l.h.runner.Run(ctx, l.work)
		proc.Finish(sessionshim.RunnerExit{})
		<-shim.TerminalDone()
		_ = shim.Close()
	}()
	select {
	case <-hooked:
	case <-r.done:
		t.Fatal("run ended before it had a move controller")
	}
	reply, err := r.control(t, shimwire.MoveControlPrepare)
	close(prepared)
	if err != nil || reply.Status != "prepared" {
		t.Fatalf("prepare = %+v, %v", reply, err)
	}
	r.prepareID = reply.RequestID
	return r
}

func (r *preparedRun) control(t *testing.T, action shimwire.MoveControlAction) (shimwire.MoveControl, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	return r.ctrl.MoveControl(ctx, shimwire.MoveControl{
		Action: action, PrepareID: r.prepareID,
		TimeoutNanos: int64(30 * time.Second), StopBoundNanos: int64(5 * time.Second),
	})
}

func (r *preparedRun) wait(t *testing.T, bound time.Duration) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(bound):
		t.Errorf("run still open %v after the stop", bound)
	}
}

// The platform ends a session through the heartbeat. A prepared move must not
// keep that session alive, and its commit must not succeed.
func TestMoveStopByHeartbeat(t *testing.T) {
	for _, tt := range []struct {
		name     string
		takeover bool
		ended    bool // the program ended before the stop, so the run only waits for the move
	}{
		{name: "operator stop"},
		{name: "takeover", takeover: true},
		{name: "operator stop after the program ended", ended: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newMessageServer(t)
			l, p := newMessageLaunch(t, s)
			if !tt.ended {
				p.endless = func() {}
			}
			l.h.runner.hbInterval = 50 * time.Millisecond
			r := startPreparedRun(t, l)
			if tt.ended {
				select {
				case <-r.done:
					t.Fatal("run did not wait for the move")
				case <-time.After(2 * time.Second):
				}
			}
			s.mu.Lock()
			s.stop, s.refuse = !tt.takeover, tt.takeover
			s.mu.Unlock()
			r.wait(t, 5*time.Second)
			if reply, err := r.control(t, shimwire.MoveControlCommit); reply.Status == "committed" {
				t.Errorf("a stopped session moved: %+v, %v", reply, err)
			}
			r.wait(t, 20*time.Second)
		})
	}
}

// The commit arrives while the run still stops its program.
func TestMoveCommitDuringStop(t *testing.T) {
	for _, takeover := range []bool{false, true} {
		t.Run(fmt.Sprintf("takeover %v", takeover), func(t *testing.T) {
			s := newMessageServer(t)
			l, p := newMessageLaunch(t, s)
			l.h.runner.hbInterval = 50 * time.Millisecond
			p.endless = func() {}
			stopping, once := make(chan struct{}), sync.Once{}
			p.onStop = func() {
				once.Do(func() { close(stopping) })
				time.Sleep(500 * time.Millisecond)
			}
			r := startPreparedRun(t, l)
			s.mu.Lock()
			s.stop, s.refuse = !takeover, takeover
			s.mu.Unlock()
			select {
			case <-stopping:
			case <-time.After(10 * time.Second):
				t.Fatal("the run did not stop its program")
			}
			if reply, err := r.control(t, shimwire.MoveControlCommit); err != nil || reply.Status != "refused" {
				t.Errorf("commit = %+v, %v; want a refusal", reply, err)
			}
			r.wait(t, 20*time.Second)
		})
	}
}

// A stop ends the run before it ends the move. Otherwise a turn that waited
// for the move starts in a session that is being stopped.
func TestMoveStopStartsNoTurn(t *testing.T) {
	t.Run("follow-up", func(t *testing.T) {
		for range 2 {
			l, p := newFollowUpLaunch(t, followUpEndings["unfinished"])
			p.resumeFailure = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
			r := startPreparedRun(t, l)
			time.Sleep(300 * time.Millisecond) // the run reaches the turn gate
			if err := r.ctrl.Stop(shimwire.StopOperator); err != nil {
				t.Fatal(err)
			}
			r.wait(t, 20*time.Second)
			if len(p.resumed) != 0 || r.res.Status == "completed" {
				t.Fatalf("resumed %d times, status %q", len(p.resumed), r.res.Status)
			}
		}
	})
	t.Run("message", func(t *testing.T) {
		for range 2 {
			s := newMessageServer(t, message("m1"))
			l, p := newMessageLaunch(t, s)
			p.caps.SupportsMessageInjection = true
			p.nextCost = &agent.CostData{}
			r := startPreparedRun(t, l)
			time.Sleep(500 * time.Millisecond)
			if err := r.ctrl.Stop(shimwire.StopOperator); err != nil {
				t.Fatal(err)
			}
			r.wait(t, 20*time.Second)
			if len(p.resumed) != 0 || s.outcomes()["m1"] == "delivered" {
				t.Fatalf("resumed %d times, outcomes %v", len(p.resumed), s.outcomes())
			}
		}
	})
}

// interruptedHandle holds its Interrupt open until the test lets it go.
type interruptedHandle struct {
	*idleHandle
	in, out chan struct{}
}

func (h *interruptedHandle) Interrupt(context.Context) error { close(h.in); <-h.out; return nil }

// A session that is lost while the move is being prepared has no move left
// that a commit could finish.
func TestMoveEndedDuringPrepare(t *testing.T) {
	h := &interruptedHandle{newIdleHandle(), make(chan struct{}), make(chan struct{})}
	c := NewHeadlessMoveController(h, agent.Capabilities{SupportsInterrupt: true})
	prepared := make(chan error, 1)
	go func() {
		_, err := c.Prepare(t.Context(), time.Second)
		prepared <- err
	}()
	<-h.in
	lost := make(chan struct{})
	close(lost)
	c.stopped = lost
	end := c.refuseWhenStopped()
	c.moveHold.AwaitMoveDecision(time.Minute)
	end()
	close(h.out)
	var refusal *MoveStopRefusalError
	if err := <-prepared; !errors.As(err, &refusal) || refusal.Code != MoveRefusalSessionNotRunning {
		t.Fatalf("prepare = %v", err)
	}
	if _, err := c.Commit(t.Context(), time.Second); err == nil {
		t.Fatal("the ended move was committed")
	}
}
