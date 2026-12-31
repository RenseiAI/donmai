//go:build darwin || linux

package sessionshim

import (
	"context"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/shimwire"
)

func TestInProcessMoveDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	r := NewInProcessRunner(nil)
	r.SetMoveHooks(InProcessMoveHooks{Prepare: func(_ context.Context, bound time.Duration) (HeadlessMovePrepareResult, error) {
		if bound <= 0 || bound > 500*time.Millisecond {
			t.Errorf("prepare bound %s exceeds move deadline", bound)
		}
		return HeadlessMovePrepareResult{}, nil
	}})
	r.selfPgrp = func() int { return 1 }
	r.RegisterHarnessPGID(10)
	killed := false
	r.kill = func(_ int, sig syscall.Signal) error {
		if sig == syscall.SIGKILL {
			killed = true
			r.Finish(RunnerExit{})
		}
		return nil
	}
	r.gone = func(int) (bool, error) { return killed, nil }
	if err := r.StopWithReason(ctx, shimwire.StopReasonSessionMove); err != nil || !killed {
		t.Fatalf("signal grace consumed move deadline: %v", err)
	}
}

func TestInProcessRunnerIdentityAndCompletion(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := NewInProcessRunner(cancel)

	if got := r.PID(); got != os.Getpid() {
		t.Fatalf("PID() = %d, want %d", got, os.Getpid())
	}
	if _, ok := r.Exit(); ok {
		t.Fatal("Exit() reported ok before Finish")
	}
	if reaped, err := r.HarnessGroupsReaped(); err != nil || reaped {
		t.Fatalf("HarnessGroupsReaped() before Done with no groups = (%v, %v), want (false, nil)", reaped, err)
	}

	r.Finish(RunnerExit{ExitCode: 7})
	select {
	case <-r.Done():
	default:
		t.Fatal("Done() did not close after Finish")
	}
	exit, ok := r.Exit()
	if !ok || exit.ExitCode != 7 || exit.Signal != "" {
		t.Fatalf("Exit() = (%+v, %v), want ({ExitCode:7}, true)", exit, ok)
	}
	if reaped, err := r.HarnessGroupsReaped(); err != nil || !reaped {
		t.Fatalf("HarnessGroupsReaped() after Done with no groups = (%v, %v), want (true, nil)", reaped, err)
	}
	if ctx.Err() != nil {
		t.Fatalf("Finish unexpectedly canceled run context: %v", ctx.Err())
	}
}

func TestInProcessRunnerStopSignalsOnlyHarnessGroupsAndNeverOwnGroup(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		cmdArgs   []string
		stopGrace time.Duration
	}{
		{
			name:      "graceful sigterm",
			cmdArgs:   []string{"/bin/sleep", "60"},
			stopGrace: 2 * time.Second,
		},
		{
			name:      "ignores sigterm escalates to sigkill",
			cmdArgs:   []string{"/bin/sh", "-c", "trap '' TERM; sleep 600"},
			stopGrace: 150 * time.Millisecond,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			//nolint:gosec // G204: fixed test-only argv
			cmd := exec.Command(tc.cmdArgs[0], tc.cmdArgs[1:]...)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatalf("start child: %v", err)
			}
			pgid := cmd.Process.Pid
			t.Cleanup(func() {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
				_ = cmd.Wait()
			})

			var canceled atomic.Bool
			ctx, cancel := context.WithCancel(context.Background())
			r := NewInProcessRunner(func() {
				canceled.Store(true)
				cancel()
			}, WithStopGrace(tc.stopGrace))

			// Registering our own process group or invalid pgids must be ignored.
			ownPgrp := syscall.Getpgrp()
			r.RegisterHarnessPGID(ownPgrp)
			r.RegisterHarnessPGID(0)
			r.RegisterHarnessPGID(1)
			r.RegisterHarnessPGID(-5)
			r.RegisterHarnessPGID(pgid)

			if reaped, err := r.HarnessGroupsReaped(); err != nil || reaped {
				t.Fatalf("HarnessGroupsReaped() while child live = (%v, %v), want (false, nil)", reaped, err)
			}

			go func() {
				_ = cmd.Wait()
				r.Finish(RunnerExit{ExitCode: 1})
			}()

			// Wait briefly for the trap-ignoring shell to install its TERM trap.
			if tc.name == "ignores sigterm escalates to sigkill" {
				time.Sleep(150 * time.Millisecond)
			}

			stopCtx, stopCancel := context.WithTimeout(context.Background(), testlimit.Hang)
			defer stopCancel()
			if err := r.Stop(stopCtx); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if !canceled.Load() || ctx.Err() == nil {
				t.Fatal("Stop did not cancel run context")
			}

			// Our own process group is obviously still alive (this test survived),
			// and the child's harness group must now be reaped.
			if reaped, err := r.HarnessGroupsReaped(); err != nil || !reaped {
				t.Fatalf("HarnessGroupsReaped() after Stop = (%v, %v), want (true, nil)", reaped, err)
			}
		})
	}
}

func TestInProcessRunnerStopNeverCallsKillOnOwnGroupEvenWithDirectHook(t *testing.T) {
	t.Parallel()

	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := NewInProcessRunner(cancel, WithStopGrace(50*time.Millisecond))

	ownPgrp := syscall.Getpgrp()
	var signaled []int
	r.kill = func(pid int, _ syscall.Signal) error {
		signaled = append(signaled, pid)
		return nil
	}
	r.gone = func(int) (bool, error) { return true, nil }

	// Attempt to force own pgid directly into the map to verify Stop's own guard.
	r.mu.Lock()
	r.pgids[ownPgrp] = struct{}{}
	r.mu.Unlock()
	r.Finish(RunnerExit{})

	stopCtx, stopCancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer stopCancel()
	if err := r.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	for _, target := range signaled {
		if target == -ownPgrp || target == ownPgrp {
			t.Fatalf("Stop signaled own process group %d (targets=%v)", ownPgrp, signaled)
		}
	}
}

func TestInProcessRunnerStopWaitsForHarnessGroupReapAfterDone(t *testing.T) {
	t.Parallel()

	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := NewInProcessRunner(cancel, WithStopGrace(30*time.Millisecond))

	var sigkillSent atomic.Bool
	var postKillChecks atomic.Int32
	r.kill = func(_ int, sig syscall.Signal) error {
		if sig == syscall.SIGKILL {
			sigkillSent.Store(true)
			r.Finish(RunnerExit{ExitCode: 1})
		}
		return nil
	}
	r.gone = func(int) (bool, error) {
		if !sigkillSent.Load() {
			return false, nil
		}
		// Simulate a reparented grandchild taking a few polls to be reaped
		// after the leader exited and closed Done().
		return postKillChecks.Add(1) >= 3, nil
	}

	fakePGID := syscall.Getpgrp() + 10000
	r.RegisterHarnessPGID(fakePGID)

	stopCtx, stopCancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer stopCancel()
	if err := r.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if reaped, err := r.HarnessGroupsReaped(); err != nil || !reaped {
		t.Fatalf("HarnessGroupsReaped() immediately after Stop = (%v, %v), want (true, nil)", reaped, err)
	}
}

func TestAdoptWithAdoptHeadlessAdoptsHeadlessShim(t *testing.T) {
	t.Parallel()

	dir := shortTempDir(t)
	registry, err := NewRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := NewInProcessRunner(cancel)

	id := Identity{OrgID: "org-adopt-headless", SessionID: "sess-adopt-headless"}
	shim, err := StartHeadless(HeadlessOptions{
		Identity:     id,
		Registry:     registry,
		Runner:       runner,
		WorkareaPath: dir + "/workarea",
		OutboxKey:    "outbox-key-1",
		OutboxState:  HeadlessOutboxPending,
		Orphan:       settledOrphanPolicy(),
		ProcessEpoch: 1,
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	t.Cleanup(func() {
		runner.Finish(RunnerExit{})
		_ = shim.Close()
	})

	// Initial adoption at generation 1.
	adoptCtx, adoptCancel := context.WithTimeout(ctx, healthyTimeout)
	defer adoptCancel()
	first, err := Adopt(adoptCtx, AdoptOptions{
		Registry:      registry,
		ControllerID:  "ctrl-1",
		AdoptHeadless: true,
		DialTimeout:   healthyTimeout,
	})
	if err != nil {
		t.Fatalf("first Adopt: %v", err)
	}
	if len(first.Adopted) != 1 {
		first.Close()
		t.Fatalf("first Adopt adopted %d, quarantined %+v, want 1 adopted", len(first.Adopted), first.Quarantined)
	}
	ctrl1 := first.Adopted[0]
	if ctrl1.Workload() != WorkloadHeadless {
		first.Close()
		t.Fatalf("ctrl1.Workload() = %q, want %q", ctrl1.Workload(), WorkloadHeadless)
	}
	if ctrl1.SelectedVersion() != shimwire.V6 || ctrl1.Generation() != 1 {
		first.Close()
		t.Fatalf("ctrl1 version=%d gen=%d, want v6 gen 1", ctrl1.SelectedVersion(), ctrl1.Generation())
	}
	first.Close()

	// Replacement adoption advances controller generation by 1.
	second, err := Adopt(adoptCtx, AdoptOptions{
		Registry:      registry,
		ControllerID:  "ctrl-2",
		AdoptHeadless: true,
		DialTimeout:   healthyTimeout,
	})
	if err != nil {
		t.Fatalf("second Adopt: %v", err)
	}
	defer second.Close()
	if len(second.Adopted) != 1 {
		t.Fatalf("second Adopt adopted %d, quarantined %+v, want 1 adopted", len(second.Adopted), second.Quarantined)
	}
	ctrl2 := second.Adopted[0]
	if ctrl2.Generation() != 2 {
		t.Fatalf("ctrl2.Generation() = %d, want 2", ctrl2.Generation())
	}

	// Updating outbox state before finishing reflects in the headless exit observation.
	shim.SetHeadlessOutbox("outbox-key-1", HeadlessOutboxDelivered)
	runner.Finish(RunnerExit{ExitCode: 0})

	select {
	case ev := <-ctrl2.Events():
		if ev.Kind != EventHeadlessExit {
			t.Fatalf("event kind = %q, want %q", ev.Kind, EventHeadlessExit)
		}
		if ev.HeadlessExit.OutboxState != HeadlessOutboxDelivered || ev.HeadlessExit.OutboxKey != "outbox-key-1" {
			t.Fatalf("HeadlessExit outbox = (%q, %q), want (%q, %q)",
				ev.HeadlessExit.OutboxKey, ev.HeadlessExit.OutboxState, "outbox-key-1", HeadlessOutboxDelivered)
		}
		if err := ctrl2.AcknowledgeHeadlessExit(adoptCtx); err != nil {
			t.Fatalf("AcknowledgeHeadlessExit: %v", err)
		}
	case <-time.After(healthyTimeout):
		t.Fatal("timed out waiting for EventHeadlessExit")
	}
}
