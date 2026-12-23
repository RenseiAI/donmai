package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/installer/servicepriority"
)

// macOS thread priorities (`ps` PRI) of an ordinary process, by mode. launchd
// ProcessType=Background and taskpolicy -b put a process at 4. A launchd job
// without a ProcessType is utility-clamped to 20. A job with
// ProcessType=Interactive has 31, and so does a daemon started from a terminal:
// both have the normal application priority.
//
// Single threads leave these values for a moment. The kernel raises a thread
// that holds a file system lock (46 was measured), and lowers one that
// uses much CPU in the interactive mode (16 was measured). So the mode is the
// band that most threads are in, and a thread above the normal priority does not
// count: while a daemon starts and reads files, most of its threads can be raised
// at the same time.
const (
	darwinBackgroundPriorityCeiling = 4
	darwinDefaultPriorityCeiling    = 20
	darwinNormalPriorityCeiling     = 31
)

// darwinPriorityAttempts is how often the priorities are read when every
// thread is raised, and darwinPriorityRetryDelay the pause in between.
const (
	darwinPriorityAttempts   = 5
	darwinPriorityRetryDelay = 100 * time.Millisecond
)

// darwinThreadPriority matches the PRI column of one `ps -M` line: %CPU, STAT,
// then the priority with its scheduling-policy letter, for example
// "0.0 S    20T". ps -M ignores -o, and only the first line of a process has
// the user, terminal and command columns, so fields cannot be counted.
var darwinThreadPriority = regexp.MustCompile(`^.*?\d[.,]\d\s+[A-Z?]\S*\s+(\d+)[A-Z?]\s`)

type processPriorityRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

func runProcessPriorityCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // fixed system tool with a local pid argument
	// ps prints numbers in the digits of the locale.
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd.CombinedOutput()
}

// observeProcessPriority reads the priorities of the daemon's own threads with
// ps.
func observeProcessPriority() (processPriorityObservation, bool) {
	return observeDarwinProcessPriority(os.Getpid(), runProcessPriorityCommand), true
}

func observeDarwinProcessPriority(pid int, run processPriorityRunner) processPriorityObservation {
	for attempt := 1; ; attempt++ {
		priorities, err := readDarwinThreadPriorities(pid, run)
		if err != nil {
			return processPriorityObservation{warning: fmt.Sprintf("could not read the live process priority: %v", err)}
		}
		if obs, ok := classifyDarwinThreadPriorities(priorities); ok {
			return obs
		}
		if attempt == darwinPriorityAttempts {
			return processPriorityObservation{warning: fmt.Sprintf("could not read the live process priority: all %d threads were temporarily raised", len(priorities))}
		}
		time.Sleep(darwinPriorityRetryDelay)
	}
}

func readDarwinThreadPriorities(pid int, run processPriorityRunner) ([]int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := run(ctx, "ps", "-M", "-p", strconv.Itoa(pid))
	if err != nil {
		return nil, fmt.Errorf("ps: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	var priorities []int
	for _, line := range strings.Split(string(out), "\n") {
		match := darwinThreadPriority.FindStringSubmatch(line)
		if match == nil {
			continue // the header, or a trailing empty line
		}
		pri, err := strconv.Atoi(match[1])
		if err != nil {
			return nil, fmt.Errorf("parse ps PRI %q: %w", match[1], err)
		}
		priorities = append(priorities, pri)
	}
	if len(priorities) == 0 {
		return nil, errors.New("ps listed no thread priority")
	}
	return priorities, nil
}

// classifyDarwinThreadPriorities returns the mode whose band holds the most
// threads. It reports false when every thread is raised. A tie goes to the
// higher band, because a thread that uses much CPU is lowered into the next one.
func classifyDarwinThreadPriorities(priorities []int) (processPriorityObservation, bool) {
	bands := []struct {
		mode    servicepriority.Mode
		ceiling int
	}{
		{servicepriority.Background, darwinBackgroundPriorityCeiling},
		{servicepriority.Default, darwinDefaultPriorityCeiling},
		{servicepriority.Interactive, darwinNormalPriorityCeiling},
	}
	var obs processPriorityObservation
	most, floor := 0, -1
	for _, band := range bands {
		count, highest := 0, 0
		for _, pri := range priorities {
			if pri > floor && pri <= band.ceiling {
				count++
				highest = max(highest, pri)
			}
		}
		if count > 0 && count >= most {
			most = count
			obs = processPriorityObservation{
				mode:     band.mode,
				evidence: fmt.Sprintf("ps PRI=%d (%d of %d threads)", highest, count, len(priorities)),
			}
		}
		floor = band.ceiling
	}
	return obs, most > 0
}
