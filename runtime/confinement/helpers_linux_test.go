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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/RenseiAI/donmai/internal/testlimit"
)

// stageThreadEnv makes the stage in the test binary try to change threads
// between the restriction and the exec. Its value is "<mode>:<file>": it
// sets the stage's stageBeforeExec seam to hopThread, which records in the
// file whether the stage's goroutine moved. Mode "move" tries to move the
// goroutine as it is; mode "unlock" first undoes the stage's thread lock,
// standing in for a lock that does not hold, so the move can happen and the
// stage's last check before the exec must refuse it. The file must sit in a
// writable root of the stage's policy.
//
// Modes "restrict-noop" and "nnp-noop" leave the thread where it is and make
// the restriction not take on it instead: before the stage starts, the test
// binary installs a seccomp filter on every thread (see installStageNoop)
// that answers one of the stage's per-thread calls with success without
// running it. "restrict-noop" turns landlock_restrict_self into a no-op, so
// the thread that execs is the thread that "restricted" itself and carries no
// domain; "nnp-noop" turns prctl(PR_SET_NO_NEW_PRIVS) into a no-op, so the
// domain is applied (the launch runs in a user namespace of its own, where
// the stage may restrict itself without no_new_privs) and no_new_privs stays
// unset. The seam records the mode, the filter state and no_new_privs on the
// thread about to exec, so a test can tell that the mode was in force.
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
	case mode == "restrict-noop" || mode == "nnp-noop":
		state := installStageNoop(mode)
		stageBeforeExec = func() { recordStageNoop(record, mode, state) }
	}
}

// installStageNoop installs, on every thread of the process, a seccomp filter
// that answers the stage call named by mode with success without running it:
// landlock_restrict_self for "restrict-noop", prctl(PR_SET_NO_NEW_PRIVS) for
// "nnp-noop". A seccomp filter is inherited by every thread created after it
// and kept across exec. It returns the filter state read back from the
// process status ("seccomp=2 ..."), or "failed: <why>" when the filter could
// not be installed, so the test fails instead of passing on a stage that was
// never put in that state.
func installStageNoop(mode string) string {
	var arch uint32
	switch runtime.GOARCH {
	case "amd64":
		arch = unix.AUDIT_ARCH_X86_64
	case "arm64":
		arch = unix.AUDIT_ARCH_AARCH64
	default:
		return "failed: no seccomp architecture for " + runtime.GOARCH
	}
	// struct seccomp_data: nr at 0, arch at 4, args[0] at 16 (its low
	// 32 bits on these little-endian architectures).
	const offNR, offArch, offArg0 = 0, 4, 16
	noop := uint32(unix.SECCOMP_RET_ERRNO) // errno 0: success, the call not run
	allow := uint32(unix.SECCOMP_RET_ALLOW)
	load := func(off uint32) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: off}
	}
	jeq := func(k uint32, jt, jf uint8) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: k, Jt: jt, Jf: jf}
	}
	ret := func(k uint32) unix.SockFilter { return unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: k} }
	var filter []unix.SockFilter
	switch mode {
	case "restrict-noop":
		filter = []unix.SockFilter{
			load(offArch), jeq(arch, 0, 3),
			load(offNR), jeq(unix.SYS_LANDLOCK_RESTRICT_SELF, 0, 1),
			ret(noop),
			ret(allow),
		}
	case "nnp-noop":
		filter = []unix.SockFilter{
			load(offArch), jeq(arch, 0, 5),
			load(offNR), jeq(unix.SYS_PRCTL, 0, 3),
			load(offArg0), jeq(unix.PR_SET_NO_NEW_PRIVS, 0, 1),
			ret(noop),
			ret(allow),
		}
	default:
		return "failed: unknown mode " + mode
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]} //nolint:gosec // G115: a handful of instructions.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if mode == "restrict-noop" {
		// Installing a filter takes no_new_privs or CAP_SYS_ADMIN in the
		// user namespace; the stage sets no_new_privs itself right after, so
		// setting it here changes nothing the stage observes.
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			return "failed: no_new_privs: " + err.Error()
		}
	}
	// TSYNC puts the filter on every thread of the process, so the stage's
	// thread carries it wherever the runtime runs the stage.
	if _, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&prog))); errno != 0 { //nolint:gosec // G103: the raw seccomp call takes the program's address.
		return "failed: seccomp: " + errno.Error()
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "failed: status: " + err.Error()
	}
	state := ""
	for _, line := range strings.Split(string(status), "\n") {
		if value, ok := strings.CutPrefix(line, "Seccomp:"); ok {
			state = "seccomp=" + strings.TrimSpace(value)
		}
	}
	return state
}

// recordStageNoop writes what the stage looks like on the thread about to
// exec: the mode, the filter state installStageNoop read back, the thread id
// and no_new_privs read on this thread.
func recordStageNoop(record, mode, state string) {
	nnp, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0)
	nnpText := strconv.Itoa(nnp)
	if err != nil {
		nnpText = "unreadable"
	}
	verdict := fmt.Sprintf("noop mode=%s %s tid=%d no_new_privs=%s\n", mode, state, unix.Gettid(), nnpText)
	_ = os.WriteFile(record, []byte(verdict), 0o600) //nolint:gosec // G703: the path the test set in stageThreadEnv, in its own work directory.
}

// hopThread pushes the calling goroutine toward another thread: spare
// goroutines keep every processor busy while it blocks in system calls and
// sleeps, so the scheduler hands its processor to another thread and the
// goroutine resumes wherever one is free. It stops when the thread id
// changes, and then stays locked to the new thread, or after bound, and
// writes "moved from=<tid> to=<tid>" or "stayed tid=<tid>" to record. A
// goroutine locked to its thread always stays.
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
		// Read under a lock and keep it after a move: otherwise the goroutine
		// could be back on its first thread when the stage execs.
		runtime.LockOSThread()
		if now = unix.Gettid(); now == start {
			runtime.UnlockOSThread()
		}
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
	deadline := time.Now().Add(testlimit.Hang)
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
