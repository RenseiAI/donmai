//go:build darwin

package sessionshim

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/RenseiAI/donmai/internal/testlimit"
)

// TestProcessGroupMemberCountTreatsZombiesAsUnproved pins darwin's member
// count: a group whose only member has exited but not been waited (a
// zombie) is unproved — neither live nor gone — and the same group with a
// running member is live. A zombie still exists in the kernel's table; its
// parent, the runner, must wait it before the reap proof can pass. Linux
// agrees: there a zombie still answers kill, so the group reads as alive.
// The platforms diverge only if darwin reports such a group as gone, which
// is the disagreement this test forbids.
func TestProcessGroupMemberCountTreatsZombiesAsUnproved(t *testing.T) {
	t.Parallel()

	//nolint:gosec // G204: fixed test-only argv
	running := exec.Command("/bin/sleep", "60")
	running.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := running.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-running.Process.Pid, syscall.SIGKILL)
		_ = running.Wait()
	})
	if live, err := processGroupHasLiveMember(running.Process.Pid); err != nil || !live {
		t.Fatalf("processGroupHasLiveMember(running group) = (%v,%v), want (true,nil)", live, err)
	}

	//nolint:gosec // G204: fixed test-only argv
	exited := exec.Command("/bin/sh", "-c", "exit 0")
	exited.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := exited.Start(); err != nil {
		t.Fatal(err)
	}
	pid := exited.Process.Pid
	t.Cleanup(func() { _ = exited.Wait() })
	deadline := time.Now().Add(testlimit.Hang)
	for {
		kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err == nil && kp != nil && kp.Proc.P_stat == darwinZombie {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d never became a zombie: (%v,%v)", pid, kp, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if live, err := processGroupHasLiveMember(pid); live || err == nil {
		t.Fatalf("processGroupHasLiveMember(zombie-only group) = (%v,%v), want (false,unproved)", live, err)
	}
	// Once the parent waits its harness, the zombie is reaped and the same
	// group proves gone: the runner's wait is what moves the proof, not the
	// exit alone.
	if err := exited.Wait(); err != nil {
		t.Fatalf("wait the zombie harness: %v", err)
	}
	if gone, err := ProcessGroupGone(pid); err != nil || !gone {
		t.Fatalf("ProcessGroupGone(waited group) = (%v,%v), want (true,nil)", gone, err)
	}
}

// TestProcessGroupMemberCountNeverTurnsAReadErrorIntoGone pins the darwin
// count's error handling: only an empty answer or ESRCH proves a group has no
// member. Any other sysctl failure is unproved, so the reap proof it feeds can
// never claim a group gone that it failed to read.
func TestProcessGroupMemberCountNeverTurnsAReadErrorIntoGone(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		err     error
		wantErr bool
	}{
		{"empty answer", nil, false},
		{"no such group", unix.ESRCH, false},
		{"invalid argument", unix.EINVAL, true},
		{"io error", unix.EIO, true},
		{"no such sysctl", unix.ENOENT, true},
	} {
		live, err := liveGroupMember(4242, nil, tc.err)
		if live {
			t.Fatalf("%s: liveGroupMember reported a live member from an empty answer", tc.name)
		}
		if (err != nil) != tc.wantErr {
			t.Fatalf("%s: liveGroupMember error = %v, want error %v", tc.name, err, tc.wantErr)
		}
	}
}

func TestMoveGroupSignalPermission(t *testing.T) {
	const pgid = 4242
	members := make([]unix.KinfoProc, 2)
	for i := range members {
		members[i].Eproc.Pgid = pgid
	}
	members[0].Proc.P_stat = darwinZombie
	if live, err := liveGroupMember(pgid, members, nil); !live || err != nil {
		t.Fatalf("zombie hid live member: %v, %v", live, err)
	}

	cmd := exec.Command("/bin/sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	pid := cmd.Process.Pid
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for _, denied := range []error{syscall.EPERM, syscall.EIO} {
		err := stopMoveGroupWithKill(ctx, pid, func(group int, sig syscall.Signal) error {
			if sig == 0 {
				return syscall.Kill(group, sig)
			}
			return denied
		})
		if !errors.Is(err, denied) {
			t.Fatalf("live group: got %v, want %v", err, denied)
		}
	}
	// Reproduce the race between a successful probe and the signal.
	pending, finish := context.WithTimeout(ctx, 150*time.Millisecond)
	defer finish()
	signaled := false
	err := stopMoveGroupWithKill(pending, pid, func(group int, sig syscall.Signal) error {
		if sig == 0 {
			return syscall.Kill(group, sig)
		}
		signaled = true
		if err := cmd.Process.Kill(); err != nil {
			return err
		}
		for pending.Err() == nil {
			if _, err := processGroupHasLiveMember(pid); errors.Is(err, errZombieMemberPending) {
				return syscall.EPERM
			}
			time.Sleep(time.Millisecond)
		}
		return errors.New("child never became a zombie")
	})
	if !signaled || !errors.Is(err, context.DeadlineExceeded) || pending.Err() == nil {
		t.Fatalf("signal during exit: %v", err)
	}
}
