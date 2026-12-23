package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/installer/servicepriority"
)

// psThreads renders `ps -M -p 4242` output for threads with these priorities.
// Only the first thread's line has the user, terminal and command columns.
func psThreads(priorities ...int) string {
	var b strings.Builder
	b.WriteString("USER        PID   TT   %CPU STAT PRI     STIME     UTIME COMMAND\n")
	for i, pri := range priorities {
		if i == 0 {
			fmt.Fprintf(&b, "operator   4242   ??    2.6 S    %dT   0:29.86   8:44.47 /usr/local/bin/donmai host run --label 1.0 S 99T x\n", pri)
			continue
		}
		fmt.Fprintf(&b, "           4242         0.0 R+   %dT   0:01.39   0:01.27 \n", pri)
	}
	return b.String()
}

func TestObserveDarwinProcessPriority(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		outs         []string // one per ps run; the last one repeats
		err          error
		wantMode     servicepriority.Mode
		wantEvidence string
		wantWarning  string
		wantRuns     int
	}{
		{name: "background band", outs: []string{psThreads(4, 4, 4)}, wantMode: servicepriority.Background, wantEvidence: "ps PRI=4 (3 of 3 threads)"},
		{name: "launchd job without a process type", outs: []string{psThreads(20, 20)}, wantMode: servicepriority.Default, wantEvidence: "ps PRI=20 (2 of 2 threads)"},
		{name: "launchd job with the interactive process type", outs: []string{psThreads(31, 31)}, wantMode: servicepriority.Interactive, wantEvidence: "ps PRI=31 (2 of 2 threads)"},
		{name: "just above the background band", outs: []string{psThreads(5)}, wantMode: servicepriority.Default, wantEvidence: "ps PRI=5 (1 of 1 threads)"},
		{name: "just above the default band", outs: []string{psThreads(21)}, wantMode: servicepriority.Interactive, wantEvidence: "ps PRI=21 (1 of 1 threads)"},
		{name: "default with one raised thread", outs: []string{psThreads(46, 20, 20, 20)}, wantMode: servicepriority.Default, wantEvidence: "ps PRI=20 (3 of 4 threads)"},
		{name: "default with most threads raised", outs: []string{psThreads(46, 46, 46, 46, 46, 20, 20)}, wantMode: servicepriority.Default, wantEvidence: "ps PRI=20 (2 of 7 threads)"},
		{name: "background with most threads raised", outs: []string{psThreads(46, 46, 46, 4)}, wantMode: servicepriority.Background, wantEvidence: "ps PRI=4 (1 of 4 threads)"},
		{name: "default with one thread raised to the normal priority", outs: []string{psThreads(31, 20, 20)}, wantMode: servicepriority.Default, wantEvidence: "ps PRI=20 (2 of 3 threads)"},
		{name: "interactive with one lowered thread", outs: []string{psThreads(16, 31, 31, 46)}, wantMode: servicepriority.Interactive, wantEvidence: "ps PRI=31 (2 of 4 threads)"},
		{name: "a tie is a lowered interactive process", outs: []string{psThreads(16, 31)}, wantMode: servicepriority.Interactive, wantEvidence: "ps PRI=31 (1 of 2 threads)"},
		{name: "decimal comma", outs: []string{strings.ReplaceAll(psThreads(20, 20), "0.0", "0,0")}, wantMode: servicepriority.Default, wantEvidence: "ps PRI=20 (2 of 2 threads)"},
		{name: "every thread raised, then settled", outs: []string{psThreads(46, 46), psThreads(46, 20)}, wantMode: servicepriority.Default, wantEvidence: "ps PRI=20 (1 of 2 threads)", wantRuns: 2},
		{name: "every thread stays raised", outs: []string{psThreads(46, 46)}, wantWarning: "all 2 threads were temporarily raised", wantRuns: darwinPriorityAttempts},
		{name: "ps fails", outs: []string{"ps: no such process"}, err: errors.New("exit status 1"), wantWarning: "ps: no such process"},
		{name: "empty output", outs: []string{"\n"}, wantWarning: "ps listed no thread priority"},
		{name: "header only", outs: []string{psThreads()}, wantWarning: "ps listed no thread priority"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runs := 0
			got := observeDarwinProcessPriority(4242, func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name != "ps" || !slices.Equal(args, []string{"-M", "-p", "4242"}) {
					t.Errorf("ran %s %v, want ps -M against pid 4242", name, args)
				}
				out := tc.outs[min(runs, len(tc.outs)-1)]
				runs++
				return []byte(out), tc.err
			})
			if want := max(tc.wantRuns, 1); runs != want {
				t.Errorf("ps ran %d times, want %d", runs, want)
			}
			if tc.wantWarning != "" {
				if got.mode != "" || !strings.Contains(got.warning, tc.wantWarning) {
					t.Fatalf("observation = %+v, want no mode and a warning with %q", got, tc.wantWarning)
				}
				return
			}
			if got.warning != "" || got.mode != tc.wantMode || got.evidence != tc.wantEvidence {
				t.Fatalf("observation = %+v, want mode %q evidence %q", got, tc.wantMode, tc.wantEvidence)
			}
		})
	}
}

// TestObserveProcessPriority_ReadsRealPS pins the parser against the ps of the
// machine the test runs on.
func TestObserveProcessPriority_ReadsRealPS(t *testing.T) {
	for _, locale := range []string{"", "de_DE.UTF-8", "fa_IR.UTF-8"} {
		t.Run("LC_ALL="+locale, func(t *testing.T) {
			t.Setenv("LC_ALL", locale)
			got, supported := observeProcessPriority()
			if !supported || got.mode == "" {
				t.Fatalf("observeProcessPriority() = (%+v, %v), want an observed mode", got, supported)
			}
		})
	}
}
