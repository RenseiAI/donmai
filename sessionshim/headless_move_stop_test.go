package sessionshim

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/shimwire"
)

type reasonRecordingRunner struct {
	mu       sync.Mutex
	reason   shimwire.StopReason
	stopped  bool
	done     chan struct{}
	exit     RunnerExit
	hasExit  bool
	reaped   bool
	stopCall chan shimwire.StopReason
}

func newReasonRecordingRunner() *reasonRecordingRunner {
	return &reasonRecordingRunner{
		done:     make(chan struct{}),
		reaped:   true,
		stopCall: make(chan shimwire.StopReason, 1),
	}
}

func (r *reasonRecordingRunner) PID() int              { return os.Getpid() }
func (r *reasonRecordingRunner) Done() <-chan struct{} { return r.done }

func (r *reasonRecordingRunner) Exit() (RunnerExit, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.exit, r.hasExit
}

func (r *reasonRecordingRunner) Stop(ctx context.Context) error {
	return r.StopWithReason(ctx, "")
}

func (r *reasonRecordingRunner) StopWithReason(_ context.Context, reason shimwire.StopReason) error {
	r.mu.Lock()
	if !r.stopped {
		r.stopped = true
		r.reason = reason
		r.exit = RunnerExit{ExitCode: 0}
		r.hasExit = true
		close(r.done)
		r.stopCall <- reason
	}
	r.mu.Unlock()
	return nil
}

func (r *reasonRecordingRunner) HarnessGroupsReaped() (bool, error) {
	return r.reaped, nil
}

func TestHeadlessShim_DeliversStopReasonSessionMove(t *testing.T) {
	t.Parallel()

	dir := shortTempDir(t)
	registry, err := NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := Identity{OrgID: "org-move", SessionID: "sess-move-headless"}
	runner := newReasonRecordingRunner()
	shim, err := StartHeadless(HeadlessOptions{
		Identity:     id,
		Registry:     registry,
		Runner:       runner,
		WorkareaPath: dir + "/workarea",
		Orphan:       settledOrphanPolicy(),
		ProcessEpoch: 1,
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shim.Terminate(ctx)
		_ = shim.Close()
	})

	rec, err := registry.Get(id)
	if err != nil {
		t.Fatalf("registry.Get: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	ctrl, err := Dial(ctx, rec, ControllerOptions{
		Workload:     WorkloadHeadless,
		ControllerID: "controller-move",
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	if err := ctrl.Stop(shimwire.StopReasonSessionMove); err != nil {
		t.Fatalf("ctrl.Stop(StopReasonSessionMove): %v", err)
	}

	select {
	case got := <-runner.stopCall:
		if got != shimwire.StopReasonSessionMove {
			t.Fatalf("runner received StopReason = %q, want %q", got, shimwire.StopReasonSessionMove)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for HeadlessMoveStopper.StopWithReason")
	}
}
