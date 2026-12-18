package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/RenseiAI/donmai/daemon/seatbudget"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// headlessRunnerSleeperEnv selects the runner role the headless shim helper
// starts: this test binary re-executed, idle until signalled. It stands in for
// the `agent run` worker a production headless supervisor starts.
const headlessRunnerSleeperEnv = "DONMAI_TEST_DAEMON_SHIM_HEADLESS_RUNNER"

func runHeadlessRunnerSleeper() int {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	return 0
}

// helperRunner is the headless helper's RunnerProcess: the sleeper child in
// a process group of its own, the shape the production supervisor uses.
type helperRunner struct {
	cmd  *exec.Cmd
	done chan struct{}

	mu   sync.Mutex
	exit sessionshim.RunnerExit
	ok   bool
}

func (r *helperRunner) PID() int              { return r.cmd.Process.Pid }
func (r *helperRunner) Done() <-chan struct{} { return r.done }

func (r *helperRunner) Exit() (sessionshim.RunnerExit, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.exit, r.ok
}

func (r *helperRunner) Stop(ctx context.Context) error {
	_ = syscall.Kill(-r.cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		_ = syscall.Kill(-r.cmd.Process.Pid, syscall.SIGKILL)
		return ctx.Err()
	}
}

func (r *helperRunner) HarnessGroupsReaped() (bool, error) {
	return sessionshim.ProcessGroupGone(r.cmd.Process.Pid)
}

func runDaemonShimHeadlessHelper(launch sessionshim.Launch) int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "daemon shim helper: executable:", err)
		return 1
	}
	//nolint:gosec // G204: this test binary; the runner role is selected by env
	cmd := exec.Command(exe, "-test.run", "TestMain")
	cmd.Env = append(os.Environ(), headlessRunnerSleeperEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "daemon shim helper: start runner:", err)
		return 1
	}
	r := &helperRunner{cmd: cmd, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		r.mu.Lock()
		r.ok = true
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			r.exit = sessionshim.RunnerExit{ExitCode: uint64(max(exitErr.ExitCode(), 1))} //nolint:gosec // G115: bounded below by 1
		}
		r.mu.Unlock()
		close(r.done)
	}()
	shim, err := sessionshim.StartHeadlessFromEnv(launch, r)
	if err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		fmt.Fprintln(os.Stderr, "daemon shim helper: start headless:", err)
		return 1
	}
	<-shim.Done()
	return 0
}

// headlessSpec is a dispatched headless session: the empty run mode.
func (f *shimSpawnFixture) headlessSpec(sessionID string) SessionSpec {
	spec := f.interactiveSpec(sessionID)
	spec.Mode = headlessRunMode
	return spec
}

func enableHeadlessOwnership(cfg *SessionShimConfig) { cfg.EnableHeadlessOwnership = true }

// TestHeadlessShimOwnershipSwitchMatrix pins the selection rule for headless
// sessions: owned only with both ownership switches on, only for the headless
// run mode, and only where the host provides a kill scope. Interactive
// ownership is untouched by the headless switch.
func TestHeadlessShimOwnershipSwitchMatrix(t *testing.T) {
	t.Parallel()
	systemd := func() seatbudget.Placement { return seatbudget.PlacementSystemd }
	none := func() seatbudget.Placement { return seatbudget.PlacementNone }
	cases := []struct {
		name      string
		ownership bool
		headless  bool
		mode      string
		goos      string
		placement func() seatbudget.Placement
		want      bool
	}{
		{"default off: headless", false, false, headlessRunMode, "darwin", none, false},
		{"ownership only: headless stays direct", true, false, headlessRunMode, "darwin", none, false},
		{"ownership only: interactive owned", true, false, interactiveRunMode, "darwin", none, true},
		{"headless switch without ownership", false, true, headlessRunMode, "darwin", none, false},
		{"both on: headless on darwin", true, true, headlessRunMode, "darwin", none, true},
		{"both on: headless on linux with systemd scope", true, true, headlessRunMode, "linux", systemd, true},
		{"both on: headless on linux without a scope", true, true, headlessRunMode, "linux", none, false},
		{"both on: headless on an unsupported platform", true, true, headlessRunMode, "freebsd", none, false},
		{"both on: interview stays direct", true, true, "interview", "darwin", none, false},
		{"both on: unknown mode stays direct", true, true, "batch", "darwin", none, false},
		{"both on: interactive still owned", true, true, interactiveRunMode, "darwin", none, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := New(Options{SkipRegistration: true, SessionShim: SessionShimConfig{
				EnableOwnership: tc.ownership, EnableHeadlessOwnership: tc.headless,
			}})
			d.shimScope = shimScopeProbe{goos: tc.goos, placement: tc.placement}
			if got := d.shimOwnsSession(SessionSpec{SessionID: "s", Mode: tc.mode}); got != tc.want {
				t.Fatalf("shimOwnsSession = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestHeadlessSessionLaunchesUnderAShimAndIsReadopted is the end-to-end
// proof of the switch: a headless session launches as a detached shim in its
// own session, its record carries the headless workload, it outlives its
// launching daemon's controllers, and a replacement daemon re-adopts it.
func TestHeadlessSessionLaunchesUnderAShimAndIsReadopted(t *testing.T) {
	f := newShimSpawnFixture(t, enableHeadlessOwnership, func(cfg *SessionShimConfig) {
		cfg.Orphan.Deadline = 15 * time.Second
	})
	first := f.daemon
	first.spawner.opts.ShimOwns = first.shimOwnsSession

	spec := f.headlessSpec("sess-headless")
	if !first.shimOwnsSession(spec) {
		t.Fatal("headless spec is not shim-owned with the switch on")
	}
	if _, err := first.spawner.AcceptWork(spec); err != nil {
		t.Fatalf("AcceptWork: %v", err)
	}
	id := f.identity(spec.SessionID)
	registry, err := sessionshim.NewRegistry(f.registry)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	rec, err := registry.Get(id)
	if err != nil {
		t.Fatalf("discovery record: %v", err)
	}
	if rec.Workload != sessionshim.WorkloadHeadless {
		t.Fatalf("record workload = %q, want %q", rec.Workload, sessionshim.WorkloadHeadless)
	}
	if rec.PID == os.Getpid() || rec.PID <= 1 {
		t.Fatalf("record pid = %d, want a separate shim process", rec.PID)
	}
	sid, err := unix.Getsid(rec.PID)
	if err != nil {
		t.Fatalf("getsid(%d): %v", rec.PID, err)
	}
	if sid != rec.PID {
		t.Fatalf("shim session id = %d, want its own session %d (setsid)", sid, rec.PID)
	}
	if ourSid, _ := unix.Getsid(0); sid == ourSid {
		t.Fatal("shim shares the daemon's session")
	}

	// The launching daemon goes away without stopping anything.
	first.ReleaseAdoptedSessionShims()
	if err := syscall.Kill(rec.PID, 0); err != nil {
		t.Fatalf("shim did not survive its daemon's release: %v", err)
	}

	replacement := New(Options{SkipRegistration: true, SessionShim: SessionShimConfig{
		EnableAdoption:          true,
		EnableHeadlessOwnership: true,
		OrgID:                   f.orgID,
		RegistryDir:             f.registry,
		Orphan:                  first.sessionShimConfig().Orphan,
	}})
	t.Cleanup(replacement.ReleaseAdoptedSessionShims)
	if err := replacement.adoptSessionShims(context.Background()); err != nil {
		t.Fatalf("replacement adoptSessionShims: %v", err)
	}
	adopted := replacement.AdoptedSessionShims()
	if len(adopted) != 1 || adopted[0] != id {
		t.Fatalf("replacement adopted %v, quarantined %v; want exactly %v", adopted, replacement.QuarantinedSessions(), id)
	}
	again, err := registry.Get(id)
	if err != nil || again.PID != rec.PID || again.ProcessStartedAt != rec.ProcessStartedAt {
		t.Fatalf("re-adopted record = %+v (err %v), want the same shim incarnation pid %d", again, err, rec.PID)
	}

	if err := replacement.StopAdoptedSessionShim(id.OrgID, id.SessionID, shimwire.StopHostShutdown); err != nil {
		t.Fatalf("StopAdoptedSessionShim: %v", err)
	}
	waitFor(t, 30*time.Second, "the re-adopting daemon to see the headless run end", func() bool {
		return replacement.SessionShimOccupancy() == 0
	})
	if proof := replacement.SessionShimTerminalProof(id.OrgID, id.SessionID); !proof.Proves() {
		t.Fatal("no terminal proof retained for the stopped headless session")
	}
}

// headlessLauncherEnv selects the launching-daemon role: this test binary
// re-executed as a separate daemon process that launches one headless session
// with the switch on and then exits, so the test can prove the session
// outlives the daemon PROCESS, not just its controllers.
const headlessLauncherEnv = "DONMAI_TEST_DAEMON_HEADLESS_LAUNCHER_DIR"

const headlessLauncherSession = "sess-outlives"

func headlessLaunchShimConfig(dir string) SessionShimConfig {
	return SessionShimConfig{
		EnableAdoption:          true,
		EnableOwnership:         true,
		EnableHeadlessOwnership: true,
		OrgID:                   "test-org",
		RegistryDir:             dir + "/registry",
		LaunchTimeout:           60 * time.Second,
		Orphan: sessionshim.OrphanPolicy{
			Deadline:         30 * time.Second,
			TerminationGrace: 500 * time.Millisecond,
		},
	}
}

func runHeadlessLauncherDaemon(dir string) int {
	// The role must not reach the workers this daemon launches, or each of
	// them would become a launcher too.
	_ = os.Unsetenv(headlessLauncherEnv)
	d := New(Options{SkipRegistration: true, SessionShim: headlessLaunchShimConfig(dir)})
	d.shimScope = hermeticShimScope()
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "launcher:", err)
		return 1
	}
	d.spawner = NewWorkerSpawner(SpawnerOptions{
		Projects:              []ProjectConfig{{ID: "p1", Repository: "https://example.invalid/x/y"}},
		EnabledProjectIDs:     []string{"p1"},
		MaxConcurrentSessions: 1,
		WorkerCommand:         []string{exe, "-test.run", "TestMain"},
		WorktreeParentDir:     dir,
		BaseEnv: map[string]string{
			envDaemonShimHelper: "1",
			"DONMAI_TEST_DAEMON_SESSION_SHIM_WORKAREA_PARENT": dir,
			"GOMAXPROCS": "2",
		},
	})
	d.spawner.opts.ShimSpawn = d.launchSessionShim
	d.spawner.opts.ShimOwns = d.shimOwnsSession
	d.spawner.Resume()
	if _, err := d.spawner.AcceptWork(SessionSpec{
		SessionID: headlessLauncherSession, ProjectID: "p1",
		Repository: "https://example.invalid/x/y", Mode: headlessRunMode,
	}); err != nil {
		fmt.Fprintln(os.Stderr, "launcher: AcceptWork:", err)
		return 1
	}
	// Exit without stopping anything: this is the daemon going away.
	d.ReleaseAdoptedSessionShims()
	return 0
}

// parentPID reads pid's parent from the kernel's own process table.
func parentPID(t *testing.T, pid int) int {
	t.Helper()
	if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		// Field 4, after the parenthesised command name.
		rest := string(raw)
		if i := strings.LastIndexByte(rest, ')'); i >= 0 {
			fields := strings.Fields(rest[i+1:])
			if len(fields) >= 2 {
				ppid, convErr := strconv.Atoi(fields[1])
				if convErr == nil {
					return ppid
				}
			}
		}
	}
	out, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output() //nolint:gosec // G204: fixed argv, numeric pid
	if err != nil {
		t.Fatalf("read parent of %d: %v", pid, err)
	}
	ppid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("parse parent of %d from %q: %v", pid, out, err)
	}
	return ppid
}

// TestHeadlessShimOutlivesItsLaunchingDaemonProcess replaces the daemon
// process itself: a separate daemon process launches a headless session with
// the switch on and exits. The session's shim must still be alive, reparented
// to init, in its own session, and a replacement daemon (this process) must
// re-adopt the same incarnation and see its run end when stopped.
func TestHeadlessShimOutlivesItsLaunchingDaemonProcess(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "dho")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launcher := exec.Command(exe, "-test.run", "TestMain") //nolint:gosec // G204: this test binary in the launcher role
	launcher.Env = append(os.Environ(), headlessLauncherEnv+"="+dir)
	if out, err := launcher.CombinedOutput(); err != nil {
		t.Fatalf("launching daemon process failed: %v\n%s", err, out)
	}

	id := sessionshim.Identity{OrgID: "test-org", SessionID: headlessLauncherSession}
	registry, err := sessionshim.NewRegistry(dir + "/registry")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := registry.Get(id)
	if err != nil {
		t.Fatalf("discovery record after the launching daemon exited: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(rec.PID, syscall.SIGKILL) })
	if rec.Workload != sessionshim.WorkloadHeadless {
		t.Fatalf("record workload = %q, want headless", rec.Workload)
	}
	if err := syscall.Kill(rec.PID, 0); err != nil {
		t.Fatalf("headless shim died with its daemon process: %v", err)
	}
	if ppid := parentPID(t, rec.PID); ppid != 1 {
		t.Fatalf("headless shim parent = %d, want init (1) after its daemon exited", ppid)
	}
	if sid, err := unix.Getsid(rec.PID); err != nil || sid != rec.PID {
		t.Fatalf("headless shim session = %d (err %v), want its own session %d", sid, err, rec.PID)
	}

	cfg := headlessLaunchShimConfig(dir)
	cfg.EnableOwnership = false
	replacement := New(Options{SkipRegistration: true, SessionShim: cfg})
	t.Cleanup(replacement.ReleaseAdoptedSessionShims)
	if err := replacement.adoptSessionShims(context.Background()); err != nil {
		t.Fatalf("replacement adoptSessionShims: %v", err)
	}
	if adopted := replacement.AdoptedSessionShims(); len(adopted) != 1 || adopted[0] != id {
		t.Fatalf("replacement adopted %v, quarantined %v; want exactly %v", adopted, replacement.QuarantinedSessions(), id)
	}
	if again, err := registry.Get(id); err != nil || again.PID != rec.PID || again.ProcessStartedAt != rec.ProcessStartedAt {
		t.Fatalf("re-adopted record = %+v (err %v), want the same incarnation", again, err)
	}
	if err := replacement.StopAdoptedSessionShim(id.OrgID, id.SessionID, shimwire.StopHostShutdown); err != nil {
		t.Fatalf("StopAdoptedSessionShim: %v", err)
	}
	waitFor(t, 30*time.Second, "the replacement daemon to see the headless run end", func() bool {
		return replacement.SessionShimOccupancy() == 0
	})
	waitFor(t, 30*time.Second, "the headless shim process to exit", func() bool {
		return syscall.Kill(rec.PID, 0) != nil
	})
}
