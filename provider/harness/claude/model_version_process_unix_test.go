//go:build unix

package claude

import (
	"errors"
	"os/exec"
	"slices"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/processgroup"
)

// TestStopModelVersionGroup: a group gets SIGTERM, then SIGKILL, and is given
// up only when it still runs after both, however late a busy machine lets the
// loop run.
func TestStopModelVersionGroup(t *testing.T) {
	t.Parallel()
	const never = syscall.Signal(-1)
	both := []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}
	for name, tc := range map[string]struct {
		readTakes time.Duration
		endsOn    syscall.Signal
		want      []syscall.Signal
		wantAfter time.Duration // 0: not checked
		wantErr   bool
	}{
		"ends on SIGTERM":                     {endsOn: syscall.SIGTERM, want: both[:1]},
		"ends on SIGKILL":                     {endsOn: syscall.SIGKILL, want: both, wantAfter: modelVersionGroupGrace},
		"never ends":                          {endsOn: never, want: both, wantAfter: modelVersionGroupMaxWait, wantErr: true},
		"every read outlasts all the limits":  {endsOn: syscall.SIGKILL, readTakes: 2 * modelVersionGroupMaxWait, want: both},
		"never ends and outlasts all of them": {endsOn: never, readTakes: 2 * modelVersionGroupMaxWait, want: both, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const group = 1 << 30
				running := true
				var sent []syscall.Signal
				start := time.Now()
				err := stopModelVersionGroup(group, ownedGroup{
					inspect: func(int) (processgroup.State, error) {
						state := processgroup.State{Anchored: true, WritersRunning: running}
						time.Sleep(tc.readTakes)
						return state, nil
					},
					signal: func(pid int, sig syscall.Signal) error {
						if pid != -group {
							t.Errorf("signalled %d, want %d", pid, -group)
						}
						sent = append(sent, sig)
						running = running && sig != tc.endsOn
						return nil
					},
				})
				if (err != nil) != tc.wantErr || !slices.Equal(sent, tc.want) {
					t.Errorf("stop = %v after %v, want error %v after %v", err, sent, tc.wantErr, tc.want)
				}
				if took := time.Since(start); tc.wantAfter != 0 && took != tc.wantAfter {
					t.Errorf("stop took %v, want %v", took, tc.wantAfter)
				}
			})
		})
	}
}

// TestStopModelVersionGroup_RefusedSignal: a refused signal is an error unless
// the group ends.
func TestStopModelVersionGroup_RefusedSignal(t *testing.T) {
	t.Parallel()
	for name, endsAfter := range map[string]time.Duration{"exiting": 200 * time.Millisecond, "running on": time.Hour} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				err := stopModelVersionGroup(1<<30, ownedGroup{
					inspect: func(int) (processgroup.State, error) {
						return processgroup.State{Anchored: true, WritersRunning: time.Since(start) < endsAfter}, nil
					},
					signal: func(int, syscall.Signal) error { return syscall.EPERM },
				})
				if wantErr := endsAfter == time.Hour; (err != nil) != wantErr || wantErr && !errors.Is(err, syscall.EPERM) {
					t.Errorf("stop = %v, want an error %v", err, wantErr)
				}
			})
		})
	}
}

// TestStopModelVersionGroup_LooksAgainAfterSIGKILL: a loop that only runs
// again when all its limits have passed looks at the group before it gives up.
// Which of the passed limits it sees first is random, so it is tried often.
func TestStopModelVersionGroup_LooksAgainAfterSIGKILL(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for range 64 {
			killed, reads := false, 0
			err := stopModelVersionGroup(1<<30, ownedGroup{
				inspect: func(int) (processgroup.State, error) {
					if killed {
						reads++
					}
					if reads == 1 {
						time.Sleep(modelVersionGroupMaxWait)
					}
					return processgroup.State{Anchored: true, WritersRunning: reads < 2}, nil
				},
				signal: func(_ int, sig syscall.Signal) error {
					killed = sig == syscall.SIGKILL
					return nil
				},
			})
			if err != nil {
				t.Fatalf("stop = %v after %d reads, want the second read to prove the end", err, reads)
			}
		}
	})
}

// TestRunOwnedProbe_UnreadableGroupIsNotProvenEnded: without an answer about
// the group nothing is started, or what was started is not proven ended.
func TestRunOwnedProbe_UnreadableGroupIsNotProvenEnded(t *testing.T) {
	t.Parallel()
	broken := errors.New("broken")
	readable := func() error { return nil }
	t.Run("before the start", func(t *testing.T) {
		t.Parallel()
		cmd := exec.Command("/bin/sh", "-c", "exit 0")
		quiescent, err := runOwnedProbe(t.Context(), cmd, ownedGroup{check: func() error { return broken }})
		if !quiescent || !errors.Is(err, broken) || !errors.Is(err, agent.ErrProbeUnfinished) || cmd.Process != nil {
			t.Errorf("probe = quiescent %v, %v, started %v; want an unfinished check that started nothing", quiescent, err, cmd.Process != nil)
		}
	})
	for name, inspect := range map[string]func(int) (processgroup.State, error){
		"unreadable": func(int) (processgroup.State, error) { return processgroup.State{}, broken },
		"empty":      func(int) (processgroup.State, error) { return processgroup.State{}, nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			quiescent, err := runOwnedProbe(t.Context(), exec.Command("/bin/sh", "-c", "exit 0"), ownedGroup{readable, inspect, syscall.Kill})
			if quiescent || err == nil {
				t.Errorf("probe = quiescent %v, %v, want an unproven end", quiescent, err)
			}
		})
	}
}

// TestRunOwnedProbe_AnchorLostWhileObserving: a group that was once seen
// without its unreaped leader is not proven ended, whatever later reads say.
func TestRunOwnedProbe_AnchorLostWhileObserving(t *testing.T) {
	t.Parallel()
	reads := 0
	quiescent, err := runOwnedProbe(t.Context(), exec.Command("/bin/sh", "-c", "exit 0"), ownedGroup{
		check: func() error { return nil },
		inspect: func(int) (processgroup.State, error) {
			reads++
			return processgroup.State{Anchored: reads > 1}, nil
		},
		signal: func(int, syscall.Signal) error { return nil },
	})
	if quiescent || err == nil {
		t.Errorf("probe = quiescent %v, %v, want an unproven end", quiescent, err)
	}
}

// TestStopModelVersionGroup_AnchorLost: a group without its unreaped leader
// may belong to someone else, so it is neither signalled nor proven ended.
func TestStopModelVersionGroup_AnchorLost(t *testing.T) {
	t.Parallel()
	for name, running := range map[string]bool{"running": true, "ended": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var sent []syscall.Signal
				err := stopModelVersionGroup(1<<30, ownedGroup{
					inspect: func(int) (processgroup.State, error) {
						return processgroup.State{WritersRunning: running}, nil
					},
					signal: func(_ int, sig syscall.Signal) error {
						sent = append(sent, sig)
						return nil
					},
				})
				if err == nil || len(sent) != 0 {
					t.Errorf("stop = %v after signals %v, want an error and no signal", err, sent)
				}
			})
		})
	}
}
