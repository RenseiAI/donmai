//go:build unix

package processgroup

import (
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
)

func TestStateOf(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		members []member
		want    State
	}{
		"running":                         {[]member{{42, 7, false}, {43, 42, false}}, State{true, true, true}},
		"exited leader, running child":    {[]member{{42, 7, true}, {43, 1, false}}, State{true, false, true}},
		"all exited":                      {[]member{{42, 7, true}, {43, 1, true}}, State{true, false, false}},
		"same number, another parent":     {[]member{{42, 99, false}}, State{false, true, true}},
		"leader missing or in no group":   {[]member{{43, 1, false}}, State{false, false, true}},
		"nothing listed is not an anchor": {nil, State{}},
	} {
		if got := stateOf(tc.members, 42, 7); got != tc.want {
			t.Errorf("%s: state = %+v, want %+v", name, got, tc.want)
		}
	}
}

// TestInspect_ReadsAgainBeforeItReportsAnEnd: only two reads that agree end a
// group, and a read that fails says nothing about it.
func TestInspect_ReadsAgainBeforeItReportsAnEnd(t *testing.T) {
	t.Parallel()
	broken := errors.New("broken")
	running, ended := []member{{42, 7, false}}, []member{{42, 7, true}}
	for name, tc := range map[string]struct {
		reads     [][]member // nil: the read fails
		want      State
		wantReads int
		wantErr   bool
	}{
		"running":             {[][]member{running}, State{true, true, true}, 1, false},
		"ended twice":         {[][]member{ended, ended}, State{true, false, false}, 2, false},
		"a late child":        {[][]member{ended, {{42, 7, true}, {43, 1, false}}}, State{true, false, true}, 2, false},
		"second read failing": {[][]member{ended, nil}, State{}, 2, true},
	} {
		reads := 0
		got, err := inspect(42, 7, func(int) ([]member, error) {
			reads++
			if members := tc.reads[reads-1]; members != nil {
				return members, nil
			}
			return nil, broken
		})
		if got != tc.want || reads != tc.wantReads || errors.Is(err, broken) != tc.wantErr {
			t.Errorf("%s: state = %+v, %v after %d reads, want %+v after %d", name, got, err, reads, tc.want, tc.wantReads)
		}
	}
}

func TestInspect_RefusesGroupsThatAreNoChild(t *testing.T) {
	t.Parallel()
	for _, group := range []int{-1, 0, 1} {
		if _, err := Inspect(group); err == nil {
			t.Errorf("Inspect(%d) succeeded", group)
		}
	}
}

func TestCheck(t *testing.T) {
	t.Parallel()
	if err := Check(); err != nil {
		t.Fatal(err)
	}
}

// TestEndsAfterRefusedSignal: a refused signal is excused only by the group's
// end, and the wait for that has a limit.
func TestEndsAfterRefusedSignal(t *testing.T) {
	t.Parallel()
	broken := errors.New("broken")
	for name, tc := range map[string]struct {
		endsAfter time.Duration
		readErr   error
		want      bool
		wantAfter time.Duration
	}{
		"has ended":  {want: true},
		"is exiting": {endsAfter: 200 * time.Millisecond, want: true, wantAfter: 200 * time.Millisecond},
		"runs on":    {endsAfter: time.Hour, wantAfter: refusedSignalWait},
		"unreadable": {readErr: broken},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				got, err := EndsAfterRefusedSignal(func() (bool, error) { return time.Since(start) < tc.endsAfter, tc.readErr })
				if took := time.Since(start); got != tc.want || !errors.Is(err, tc.readErr) || took != tc.wantAfter {
					t.Errorf("ended = %v, %v after %v, want %v, %v after %v", got, err, took, tc.want, tc.readErr, tc.wantAfter)
				}
			})
		})
	}
}

// TestInspect_FollowsRealGroup: the kernel's answer for a group whose leader
// exits before its child, from the start until the leader is reaped.
func TestInspect_FollowsRealGroup(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("/bin/sh", "-c", "sleep 600 & read -r _; exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	group := cmd.Process.Pid
	reaped := false
	t.Cleanup(func() {
		if !reaped {
			_ = syscall.Kill(-group, syscall.SIGKILL)
			_ = cmd.Wait()
		}
	})
	waitFor := func(want State) {
		t.Helper()
		var got State
		var err error
		for deadline := time.Now().Add(testlimit.Hang); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if got, err = Inspect(group); err != nil {
				t.Fatal(err)
			}
			if got == want {
				return
			}
		}
		t.Fatalf("state = %+v, want %+v", got, want)
	}
	waitFor(State{Anchored: true, LeaderRunning: true, WritersRunning: true})
	// Wait for the child, so the leader cannot exit before it exists.
	for deadline := time.Now().Add(testlimit.Hang); ; time.Sleep(time.Millisecond) {
		members, err := readMembers(group)
		if err != nil {
			t.Fatal(err)
		}
		if len(members) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("members = %+v, want the leader and its child", members)
		}
	}
	_ = stdin.Close()
	waitFor(State{Anchored: true, WritersRunning: true})
	if err := syscall.Kill(-group, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitFor(State{Anchored: true})
	_ = cmd.Wait()
	reaped = true
	if state, err := Inspect(group); err == nil && state.Anchored {
		t.Errorf("a reaped leader still anchors its group: %+v", state)
	}
}

// TestHelperOfExitedLeader: the helper still counts and still gets signals after
// its leader has exited, reaped or not.
func TestHelperOfExitedLeader(t *testing.T) {
	t.Parallel()
	for _, reaped := range []bool{false, true} {
		cmd := exec.Command("sh", "-c", "sleep 60 & exit 0")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		group := cmd.Process.Pid
		t.Cleanup(func() { _ = syscall.Kill(-group, syscall.SIGKILL) })
		if reaped {
			_ = cmd.Wait()
		}
		await := func(want bool) {
			for deadline := time.Now().Add(testlimit.Hang); LeftBehind(group) != want; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("reaped %v: left behind %v", reaped, !want)
				}
			}
		}
		await(true)
		if Reused(group) {
			t.Fatalf("reaped %v: the group of an own child belongs to a stranger", reaped)
		}
		Signal(cmd, syscall.SIGTERM)
		await(false)
	}
}

// TestReused: job control makes a grandchild the leader of its own group. It
// needs bash, because dash has no job control without a terminal.
func TestReused(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("bash", "-c", "set -m; sleep 60 >/dev/null 2>&1 & echo $!").Output()
	if err != nil {
		t.Fatal(err)
	}
	group, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-group, syscall.SIGKILL) })
	if !Reused(group) || LeftBehind(group) {
		t.Fatalf("the group of a stranger: reused %v, left behind %v", Reused(group), LeftBehind(group))
	}
}
