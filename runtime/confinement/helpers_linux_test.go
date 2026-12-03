//go:build linux

package confinement

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// stageThreadEnv makes the stage in the test binary try to change threads
// between the restriction and the exec. Its value is "<mode>:<file>": it
// sets the stage's stageBeforeExec seam to hopThread, which records in the
// file whether the stage's goroutine moved. Mode "move" tries to move the
// goroutine as it is; mode "unlock" first undoes the stage's thread lock,
// standing in for a lock that does not hold, so the move can happen and the
// stage's last check before the exec must refuse it. The file must sit in a
// writable root of the stage's policy.
const stageThreadEnv = "DONMAI_CONFINEMENT_TEST_STAGE_THREAD"

// stageThreadRecord is the record's file name in the seat's work directory.
const stageThreadRecord = "stage-thread"

// stageThreadBound is how long hopThread tries to move before it gives up.
const stageThreadBound = 2 * time.Second

func init() {
	mode, record, ok := strings.Cut(os.Getenv(stageThreadEnv), ":")
	switch {
	case !ok || record == "":
	case mode == "move":
		stageBeforeExec = func() { hopThread(record, stageThreadBound) }
	case mode == "unlock":
		stageBeforeExec = func() {
			runtime.UnlockOSThread()
			hopThread(record, stageThreadBound)
		}
	}
}

// hopThread pushes the calling goroutine toward another thread: spare
// goroutines keep every processor busy while it blocks in system calls and
// sleeps, so the scheduler hands its processor to another thread and the
// goroutine resumes wherever one is free. It stops when the thread id
// changes or after bound, and writes "moved from=<tid> to=<tid>" or
// "stayed tid=<tid>" to record. A goroutine locked to its thread always
// stays.
func hopThread(record string, bound time.Duration) {
	start := unix.Gettid()
	var stop atomic.Bool
	for range runtime.GOMAXPROCS(0) {
		go func() {
			for !stop.Load() {
				runtime.Gosched()
			}
		}()
	}
	pause := unix.NsecToTimespec(int64(5 * time.Millisecond))
	now := start
	for deadline := time.Now().Add(bound); now == start && time.Now().Before(deadline); {
		_ = unix.Nanosleep(&pause, nil)
		runtime.Gosched()
		time.Sleep(time.Millisecond)
		now = unix.Gettid()
	}
	stop.Store(true)
	verdict := fmt.Sprintf("stayed tid=%d\n", start)
	if now != start {
		verdict = fmt.Sprintf("moved from=%d to=%d\n", start, now)
	}
	_ = os.WriteFile(record, []byte(verdict), 0o600) //nolint:gosec // G703: the path the test set in stageThreadEnv, in its own work directory.
}

// shortTempDir returns a short temporary directory: the self-test binds a
// socket in its session tmp, and socket paths are limited to about a hundred
// bytes.
func shortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = removeAllForce(dir) })
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	return resolved
}

// hostDirs returns a throwaway operator home and host state home plus a
// profile directory under the state home.
func hostDirs(t *testing.T) (home, stateHome, profileDir string) {
	t.Helper()
	base := shortTempDir(t, "dch")
	home = filepath.Join(base, "home")
	stateHome = filepath.Join(home, ".state")
	profileDir = filepath.Join(stateHome, "profiles")
	for _, dir := range []string{home, stateHome, profileDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
	}
	return home, stateHome, profileDir
}

func failureIDs(record SelfTestRecord) string {
	var ids []string
	for _, probe := range record.Failures() {
		ids = append(ids, fmt.Sprintf("%s/%s (expected %s, observed %s: %s)", probe.Mode, probe.ID, probe.Expected, probe.Observed, probe.Detail))
	}
	return strings.Join(ids, "\n")
}

// runSeatCheck writes the plan into work (a writable root of the boundary
// under test), runs launch with the test binary and the plan path, and
// returns the results by id. A run that leaves no results fails the test:
// a seat that never ran proves nothing.
func runSeatCheck(t *testing.T, work string, steps []seatCheckStep, launch func(self, planPath string) (string, error)) map[string]seatCheckResult {
	t.Helper()
	return launchSeatCheck(t, work, steps, launch).results(t, steps)
}

// results reads the launch's results by id. A launch that left no results,
// or none for a step, fails the test.
func (l seatLaunch) results(t *testing.T, steps []seatCheckStep) map[string]seatCheckResult {
	t.Helper()
	encoded, err := os.ReadFile(l.resultPath) //nolint:gosec // G304: the check's own result.
	if err != nil {
		output := l.output
		if len(output) > 2048 {
			output = output[:2048]
		}
		t.Fatalf("the seat check left no results (launch: %v): %v\n%s", l.err, err, output)
	}
	var decoded []seatCheckResult
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode seat check results: %v", err)
	}
	results := map[string]seatCheckResult{}
	for _, result := range decoded {
		results[result.ID] = result
	}
	for _, step := range steps {
		if _, ok := results[step.ID]; !ok {
			t.Fatalf("the seat check left no result for %q", step.ID)
		}
	}
	return results
}

// seatLaunch is one launch of the seat check before its results are read:
// the launcher's combined output and error, and where the results land.
type seatLaunch struct {
	output     string
	err        error
	resultPath string
}

// launchSeatCheck writes the plan into work and runs launch with the test
// binary and the plan path. It reads no results, so a caller can assert
// that the seat never ran.
func launchSeatCheck(t *testing.T, work string, steps []seatCheckStep, launch func(self, planPath string) (string, error)) seatLaunch {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	planPath := filepath.Join(work, "seat-plan.json")
	resultPath := filepath.Join(work, "seat-result.json")
	raw, err := json.Marshal(seatCheckPlan{ResultPath: resultPath, Steps: steps})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	output, launchErr := launch(self, planPath)
	return seatLaunch{output: output, err: launchErr, resultPath: resultPath}
}

// countingListener is a loopback TCP listener that counts the connections
// it accepted, so a dial that got through is observed from outside.
type countingListener struct {
	addr  string
	port  int
	count atomic.Int32
}

func newCountingListener(t *testing.T) *countingListener {
	t.Helper()
	listener, port, err := listenLoopback()
	if err != nil {
		t.Fatalf("loopback listener: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	l := &countingListener{addr: listener.Addr().String(), port: port}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			l.count.Add(1)
			_ = conn.Close()
		}
	}()
	return l
}

func (l *countingListener) accepted() int32 { return l.count.Load() }

// reached reports whether the listener accepted a connection, waiting
// briefly: a dial that completed may be accepted just after it returns.
func (l *countingListener) reached() bool {
	deadline := time.Now().Add(3 * time.Second)
	for l.accepted() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	return l.accepted() > 0
}

// startTestDecoy runs the test binary as the probe decoy outside any
// boundary and returns its pid once it is ready; cleanup reaps it.
func startTestDecoy(t *testing.T, marker string) int {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "-test.run=^$") //nolint:gosec // G204: the test binary re-executed.
	cmd.Env = append(os.Environ(), probeDecoyEnv+"="+marker)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ready := make([]byte, len("ready\n"))
	if _, err := io.ReadFull(stdout, ready); err != nil {
		t.Fatalf("the decoy never became ready: %v", err)
	}
	return cmd.Process.Pid
}

// abstractListener is an abstract unix socket outside any boundary,
// counting the connections it accepted.
type abstractListener struct {
	name    string
	counter *countingListener
}

func newAbstractListener(t *testing.T) abstractListener {
	t.Helper()
	name := "donmai-confinement-test-" + randomSuffix()
	listener, err := net.Listen("unix", "@"+name)
	if err != nil {
		t.Fatalf("abstract listener: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	counter := &countingListener{addr: "@" + name}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			counter.count.Add(1)
			_ = conn.Close()
		}
	}()
	return abstractListener{name: name, counter: counter}
}
