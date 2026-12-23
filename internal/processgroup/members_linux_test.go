package processgroup

import (
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"syscall"
	"testing"
)

// procStat is the start of a /proc/<pid>/stat line, up to num_threads.
func procStat(pid int, name, state string, ppid, pgrp, threads int) string {
	return fmt.Sprintf("%d (%s) %s %d %d 42 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 %d", pid, name, state, ppid, pgrp, threads)
}

func TestProcMembers(t *testing.T) {
	t.Parallel()
	type process struct {
		stat     string
		statErr  error
		group    int
		groupErr error
	}
	leader := process{stat: procStat(42, "tool", "Z", 7, 42, 1)}
	for name, tc := range map[string]struct {
		other   process
		want    []member
		wantErr bool
	}{
		"member":                    {other: process{stat: procStat(43, "tool", "S", 42, 42, 1)}, want: []member{{42, 7, true}, {43, 42, false}}},
		"exited":                    {other: process{stat: procStat(43, "tool", "Z", 42, 42, 1)}, want: []member{{42, 7, true}, {43, 42, true}}},
		"only its main thread done": {other: process{stat: procStat(43, "tool", "Z", 42, 42, 2)}, want: []member{{42, 7, true}, {43, 42, false}}},
		"name with fields in it":    {other: process{stat: procStat(43, "a) Z 1 1 (b", "R", 42, 42, 1)}, want: []member{{42, 7, true}, {43, 42, false}}},
		"another group":             {other: process{stat: procStat(43, "tool", "S", 1, 9, 1)}, want: []member{{42, 7, true}}},
		"ended before the read":     {other: process{statErr: fs.ErrNotExist, groupErr: syscall.ESRCH}, want: []member{{42, 7, true}}},
		"unreadable, another group": {other: process{statErr: fs.ErrPermission, group: 9}, want: []member{{42, 7, true}}},
		"unreadable member":         {other: process{statErr: fs.ErrPermission, group: 42}, wantErr: true},
		"unreadable, not told":      {other: process{statErr: fs.ErrPermission, groupErr: syscall.EPERM}, wantErr: true},
		"cut short":                 {other: process{stat: "43 (tool) Z 42 42 42 0"}, wantErr: true},
		"empty":                     {other: process{}, wantErr: true},
		"parent not a number":       {other: process{stat: "43 (tool) S x 42 42 0 -1 0 0 0 0 0 0 0 0 0 20 0 1"}, wantErr: true},
		"threads not a number":      {other: process{stat: "43 (tool) Z 42 42 42 0 -1 0 0 0 0 0 0 0 0 0 20 0 x"}, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			processes := map[int]process{42: leader, 43: tc.other}
			got, err := procMembers(42,
				func() ([]int, error) { return []int{42, 43}, nil },
				func(pid int) ([]byte, error) { return []byte(processes[pid].stat), processes[pid].statErr },
				func(pid int) (int, error) { return processes[pid].group, processes[pid].groupErr })
			if (err != nil) != tc.wantErr || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("members = %+v, %v, want %+v, error %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestProcMembers_UnreadableListing(t *testing.T) {
	t.Parallel()
	broken := errors.New("broken")
	if _, err := procMembers(42, func() ([]int, error) { return nil, broken }, nil, nil); !errors.Is(err, broken) {
		t.Errorf("error = %v, want %v", err, broken)
	}
}

// TestInspect_FindsChildStartedDuringTheRead: the leader starts a child after
// the processes are listed and exits before its own status is read.
func TestInspect_FindsChildStartedDuringTheRead(t *testing.T) {
	t.Parallel()
	pids := []int{42}
	got, err := inspect(42, 7, func(group int) ([]member, error) {
		return procMembers(group,
			func() ([]int, error) { return pids, nil },
			func(pid int) ([]byte, error) {
				pids = []int{42, 43}
				if pid == 42 {
					return []byte(procStat(42, "sh", "Z", 7, 42, 1)), nil
				}
				return []byte(procStat(43, "sleep", "S", 1, 42, 1)), nil
			}, nil)
	})
	if want := (State{Anchored: true, WritersRunning: true}); err != nil || got != want {
		t.Errorf("state = %+v, %v, want %+v", got, err, want)
	}
}
