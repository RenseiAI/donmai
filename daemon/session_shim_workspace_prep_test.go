package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/sessionshim"
)

func runDaemonShimHelperPrep(launch sessionshim.Launch, mode string) (int, bool) {
	registry, err := sessionshim.NewRegistry(launch.RegistryDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "daemon shim helper: registry:", err)
		return 1, true
	}
	self, err := sessionshim.Self()
	if err != nil {
		fmt.Fprintln(os.Stderr, "daemon shim helper: self:", err)
		return 1, true
	}
	rep := sessionshim.NewWorkspacePrepReporterWithRegistry(
		registry, launch.Identity, launch.ProcessEpoch, self, 20*time.Millisecond, nil,
	)
	switch mode {
	case "slow_clone":
		if !runDaemonShimHelperGatedClone(registry, launch, self) {
			return 1, true
		}
		return 0, false
	case "hung_clone":
		_ = rep.Begin(sessionshim.WorkspacePrepPhaseClone, "cloning repository")
		// Block silently with zero further progress until reaped by the daemon.
		time.Sleep(2 * time.Minute)
		return 0, true
	case "post_prep_hang":
		if runDaemonShimHelperGatedClone(registry, launch, self) {
			// Preparation finished, now hang without ever publishing discovery.
			time.Sleep(2 * time.Minute)
		}
		return 1, true
	case "die_mid_prep":
		_ = rep.Begin(sessionshim.WorkspacePrepPhaseClone, "cloning repository")
		time.Sleep(40 * time.Millisecond)
		fmt.Fprintln(os.Stderr, "fatal: simulated clone transport failure")
		return 2, true
	default:
		return 0, false
	}
}

// runDaemonShimHelperGatedClone is a clone that advances only when the parent
// test says so: it reports one chunk of real progress each time the next step
// file appears in the gate directory, and completes once the "complete" file
// does. The test therefore controls every transition, however slowly this
// process is scheduled. It reports false if the test never released it.
func runDaemonShimHelperGatedClone(registry *sessionshim.Registry, launch sessionshim.Launch, self sessionshim.ProcessIdentity) bool {
	gate := os.Getenv(envDaemonShimHelperPrepGateDir)
	// A nanosecond write interval publishes every step; none is throttled away.
	rep := sessionshim.NewWorkspacePrepReporterWithRegistry(
		registry, launch.Identity, launch.ProcessEpoch, self, time.Nanosecond, nil,
	)
	_ = rep.Begin(sessionshim.WorkspacePrepPhaseClone, "cloning repository")
	// The expiry only stops a helper orphaned by a killed test run.
	expiry := time.Now().Add(2 * time.Minute)
	for step := 1; time.Now().Before(expiry); {
		if _, err := os.Stat(filepath.Join(gate, "complete")); err == nil { //nolint:gosec // G703: the gate directory is this test's own temp dir
			_ = rep.Complete()
			return true
		}
		if _, err := os.Stat(filepath.Join(gate, strconv.Itoa(step))); err == nil { //nolint:gosec // G703: the gate directory is this test's own temp dir
			_ = rep.Progress(sessionshim.WorkspacePrepPhaseClone, 1024, gatedCloneDetail(step))
			step++
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func gatedCloneDetail(step int) string {
	return fmt.Sprintf("Receiving objects: %d%%", step*10)
}

// tickingShimLaunchProcess runs a step each time the wait probes its launched
// process, which it does once per poll on its own goroutine. Scripted time and
// sidecar writes therefore advance in step with the wait, with nothing running
// concurrently and nothing left writing when the wait returns.
type tickingShimLaunchProcess struct {
	*fakeShimLaunchProcess
	tick func()
}

func (p tickingShimLaunchProcess) Alive() (bool, error) {
	p.tick()
	return p.fakeShimLaunchProcess.Alive()
}

func TestAwaitShimRecordWorkspacePrepLifecycle(t *testing.T) {
	started := sessionshim.ProcessIdentity{PID: 5252, StartedAt: 987654321}

	// launchPrep is what one scripted launch can do on a given tick.
	type launchPrep struct {
		reg    *sessionshim.Registry
		id     sessionshim.Identity
		launch sessionshim.Launch
		proc   *fakeShimLaunchProcess
		rep    *sessionshim.WorkspacePrepReporter
	}
	begin := func(t *testing.T, p launchPrep) {
		t.Helper()
		if err := p.rep.Begin(sessionshim.WorkspacePrepPhaseClone, "cloning repo"); err != nil {
			t.Fatalf("Begin: %v", err)
		}
	}
	progress := func(t *testing.T, p launchPrep, tick int) {
		t.Helper()
		if err := p.rep.Progress(sessionshim.WorkspacePrepPhaseClone, 1024, fmt.Sprintf("chunk %d", tick)); err != nil {
			t.Fatalf("Progress: %v", err)
		}
	}
	complete := func(t *testing.T, p launchPrep) {
		t.Helper()
		if err := p.rep.Complete(); err != nil {
			t.Fatalf("Complete: %v", err)
		}
	}

	// All durations below are on the scripted clock, which moves by tickEvery on
	// each poll; none of them is a wall-clock limit.
	tests := []struct {
		name              string
		liveBound         time.Duration
		prepStallBound    time.Duration
		prepMaxBound      time.Duration
		tickEvery         time.Duration
		script            func(t *testing.T, p launchPrep, tick int)
		wantRecord        bool
		wantAbandonedLive bool
		wantErrSentinel   error
		wantAbandonReason string
		minElapsed        time.Duration
		maxElapsed        time.Duration
		wantSawPrepStatus bool
	}{
		{
			name:           "slow clone emitting real progress past liveBound still adopts",
			liveBound:      200 * time.Millisecond,
			prepStallBound: 180 * time.Millisecond,
			prepMaxBound:   5 * time.Second,
			tickEvery:      50 * time.Millisecond,
			script: func(t *testing.T, p launchPrep, tick int) {
				switch {
				case tick == 1:
					begin(t, p)
				case tick <= 10: // progress for more than 2x liveBound
					progress(t, p, tick)
				case tick == 11:
					complete(t, p)
				case tick == 12:
					if err := p.reg.Put(validShimDiscoveryRecord(p.reg.Dir(), p.id, p.launch.ProcessEpoch, started, "shim-slow-clone")); err != nil {
						t.Fatalf("Put: %v", err)
					}
				}
			},
			wantRecord:        true,
			minElapsed:        600 * time.Millisecond,
			maxElapsed:        700 * time.Millisecond,
			wantSawPrepStatus: true,
		},
		{
			name:           "hung clone with no progress is reaped with workspace_prep_stalled",
			liveBound:      500 * time.Millisecond,
			prepStallBound: 160 * time.Millisecond,
			prepMaxBound:   5 * time.Second,
			tickEvery:      50 * time.Millisecond,
			script: func(t *testing.T, p launchPrep, tick int) {
				if tick == 1 {
					begin(t, p) // and never any further progress
				}
			},
			wantAbandonedLive: true,
			wantErrSentinel:   errShimWorkspacePrepStalled,
			wantAbandonReason: shimAbandonReasonWorkspacePrepStalled,
			minElapsed:        160 * time.Millisecond,
			maxElapsed:        300 * time.Millisecond,
			wantSawPrepStatus: true,
		},
		{
			name:           "worker finishes prep past liveBound but never writes discovery is reaped at liveBound after prep completion",
			liveBound:      180 * time.Millisecond,
			prepStallBound: 200 * time.Millisecond,
			prepMaxBound:   5 * time.Second,
			tickEvery:      50 * time.Millisecond,
			script: func(t *testing.T, p launchPrep, tick int) {
				switch {
				case tick == 1:
					begin(t, p)
				case tick <= 6:
					progress(t, p, tick)
				case tick == 7:
					complete(t, p)
				}
			},
			wantAbandonedLive: true,
			wantErrSentinel:   errShimPostPrepDiscoveryTimeout,
			wantAbandonReason: shimAbandonReasonPostPrepDiscovery,
			minElapsed:        530 * time.Millisecond, // 350ms prep + 180ms liveBound
			maxElapsed:        700 * time.Millisecond,
			wantSawPrepStatus: true,
		},
		{
			name:           "worker exceeding overall prep ceiling is reaped with workspace_prep_ceiling_exceeded",
			liveBound:      150 * time.Millisecond,
			prepStallBound: 400 * time.Millisecond,
			prepMaxBound:   250 * time.Millisecond,
			tickEvery:      30 * time.Millisecond,
			script: func(t *testing.T, p launchPrep, tick int) {
				if tick == 1 {
					begin(t, p)
					return
				}
				progress(t, p, tick)
			},
			wantAbandonedLive: true,
			wantErrSentinel:   errShimWorkspacePrepCeilingExceeded,
			wantAbandonReason: shimAbandonReasonWorkspacePrepCeiling,
			minElapsed:        280 * time.Millisecond, // first seen at 30ms + 250ms ceiling
			maxElapsed:        400 * time.Millisecond,
			wantSawPrepStatus: true,
		},
		{
			name:              "legacy worker without prep sidecar is reaped at liveBound from spawn",
			liveBound:         200 * time.Millisecond,
			prepStallBound:    5 * time.Second,
			prepMaxBound:      5 * time.Second,
			tickEvery:         50 * time.Millisecond,
			script:            func(*testing.T, launchPrep, int) {},
			wantAbandonedLive: true,
			wantAbandonReason: shimAbandonReasonDiscoveryBound,
			minElapsed:        200 * time.Millisecond,
			maxElapsed:        300 * time.Millisecond,
		},
		{
			name:           "foreign-PID prep sidecar is ignored and does not extend liveBound",
			liveBound:      180 * time.Millisecond,
			prepStallBound: 5 * time.Second,
			prepMaxBound:   5 * time.Second,
			tickEvery:      50 * time.Millisecond,
			script: func(t *testing.T, p launchPrep, tick int) {
				if tick == 1 {
					foreign := sessionshim.ProcessIdentity{PID: started.PID, StartedAt: started.StartedAt + 99}
					p.rep = sessionshim.NewWorkspacePrepReporterWithRegistry(p.reg, p.id, p.launch.ProcessEpoch, foreign, time.Millisecond, nil)
					begin(t, p)
				}
			},
			wantAbandonedLive: true,
			wantAbandonReason: shimAbandonReasonDiscoveryBound,
			minElapsed:        180 * time.Millisecond,
			maxElapsed:        300 * time.Millisecond,
		},
		{
			name:           "worker dying mid-prep ends immediately without abandoned-live classification",
			liveBound:      10 * time.Second,
			prepStallBound: 10 * time.Second,
			prepMaxBound:   10 * time.Second,
			tickEvery:      30 * time.Millisecond,
			script: func(t *testing.T, p launchPrep, tick int) {
				switch tick {
				case 1:
					begin(t, p)
				case 3:
					p.proc.mu.Lock()
					p.proc.aliveUntil = time.Unix(1, 0) // long past: exited
					p.proc.mu.Unlock()
				}
			},
			wantAbandonedLive: false,
			maxElapsed:        100 * time.Millisecond,
			wantSawPrepStatus: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withShortShimDiscoveryGrace(t, 2, 5*time.Millisecond)
			dir := t.TempDir()
			reg, err := sessionshim.NewRegistry(dir)
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}
			id := sessionshim.Identity{OrgID: "org-prep", SessionID: "sess-prep"}
			start := time.Unix(1_700_000_000, 0)
			now := start
			clock := func() time.Time { return now }
			p := launchPrep{
				reg:    reg,
				id:     id,
				launch: sessionshim.Launch{Identity: id, RegistryDir: dir, ProcessEpoch: 1},
				proc:   &fakeShimLaunchProcess{},
				rep:    sessionshim.NewWorkspacePrepReporterWithRegistry(reg, id, 1, started, time.Millisecond, clock),
			}
			tick := 0
			process := tickingShimLaunchProcess{fakeShimLaunchProcess: p.proc, tick: func() {
				tick++
				if tick > 100 {
					t.Fatalf("wait still running after %s of scripted time", now.Sub(start))
				}
				now = now.Add(tc.tickEvery)
				tc.script(t, p, tick)
			}}

			sawPreparing := false
			// The launch clock is already expired: every case is about what the
			// wait does past it.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			rec, err := awaitShimRecord(ctx, shimDiscoveryWait{
				registry:       reg,
				id:             id,
				launch:         p.launch,
				started:        started,
				process:        process,
				now:            clock,
				liveBound:      tc.liveBound,
				prepStallBound: tc.prepStallBound,
				prepMaxBound:   tc.prepMaxBound,
				onPrepUpdate: func(prep *sessionshim.WorkspacePrepRecord) {
					if prep != nil && prep.State == sessionshim.WorkspacePrepPreparing {
						sawPreparing = true
					}
				},
			})
			elapsed := now.Sub(start)

			if tc.minElapsed > 0 && elapsed < tc.minElapsed {
				t.Fatalf("wait ended too early after %s, want at least %s (err=%v)", elapsed, tc.minElapsed, err)
			}
			if tc.maxElapsed > 0 && elapsed > tc.maxElapsed {
				t.Fatalf("wait took %s, want at most %s (err=%v)", elapsed, tc.maxElapsed, err)
			}
			if tc.wantSawPrepStatus && !sawPreparing {
				t.Fatalf("onPrepUpdate never reported WorkspacePrepPreparing")
			}
			if tc.wantRecord {
				if err != nil {
					t.Fatalf("awaitShimRecord failed: %v", err)
				}
				if rec.PID != started.PID {
					t.Fatalf("returned record PID = %d, want %d", rec.PID, started.PID)
				}
				return
			}
			if err == nil {
				t.Fatalf("awaitShimRecord succeeded (%+v), want failure", rec)
			}
			if got := errors.Is(err, errShimDiscoveryAbandonedLiveProcess); got != tc.wantAbandonedLive {
				t.Fatalf("errors.Is(err, errShimDiscoveryAbandonedLiveProcess) = %v, want %v (err: %v)",
					got, tc.wantAbandonedLive, err)
			}
			if tc.wantErrSentinel != nil && !errors.Is(err, tc.wantErrSentinel) {
				t.Fatalf("errors.Is(err, %v) = false, err = %v", tc.wantErrSentinel, err)
			}
			if tc.wantAbandonReason != "" && shimDiscoveryAbandonReason(err) != tc.wantAbandonReason {
				t.Fatalf("shimDiscoveryAbandonReason = %q, want %q (err: %v)",
					shimDiscoveryAbandonReason(err), tc.wantAbandonReason, err)
			}
		})
	}
}

// heldShimLaunch is one end-to-end launch whose helper the test holds in
// workspace preparation. The daemon's discovery bounds run on a clock that
// moves only when the test ages it, so process start-up and scheduling delays
// cost nothing.
type heldShimLaunch struct {
	f    *shimSpawnFixture
	spec SessionSpec
	gate string

	aged       atomic.Int64
	clockReads atomic.Int64

	done   chan struct{}
	handle *SessionHandle // valid once done is closed
	err    error          // valid once done is closed
}

// startHeldShimLaunch begins AcceptWork for sessionID with the helper in mode.
func startHeldShimLaunch(t *testing.T, f *shimSpawnFixture, mode, sessionID string) *heldShimLaunch {
	t.Helper()
	l := &heldShimLaunch{f: f, spec: f.interactiveSpec(sessionID), gate: t.TempDir(), done: make(chan struct{})}
	f.daemon.spawner.opts.BaseEnv[envDaemonShimHelperPrepMode] = mode
	f.daemon.spawner.opts.BaseEnv[envDaemonShimHelperPrepGateDir] = l.gate

	base := time.Now()
	f.daemon.shims.mu.Lock()
	f.daemon.shims.discoveryClock = func() time.Time {
		l.clockReads.Add(1)
		return base.Add(time.Duration(l.aged.Load()))
	}
	f.daemon.shims.mu.Unlock()

	f.daemon.sessionDetails.Set(&SessionDetail{
		SessionID:       l.spec.SessionID,
		OrganizationID:  l.spec.OrganizationID,
		IssueIdentifier: "ENG-1101",
		Repository:      l.spec.Repository,
	})
	go func() {
		defer close(l.done)
		l.handle, l.err = f.daemon.spawner.AcceptWork(l.spec)
	}()
	// On a failure part-way, age the launch past every bound so the daemon
	// reaps the held helper before the fixture is torn down.
	t.Cleanup(func() {
		l.age(24 * time.Hour)
		<-l.done
	})
	return l
}

func (l *heldShimLaunch) age(d time.Duration) { l.aged.Add(int64(d)) }

// release lets the helper take the named step.
func (l *heldShimLaunch) release(t *testing.T, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(l.gate, name), nil, 0o600); err != nil { //nolint:gosec // G703: the gate directory is this test's own temp dir
		t.Fatalf("release gate %s: %v", name, err)
	}
}

// waitFor blocks on a signal from the daemon. Its deadline is only a hang
// guard, and an accept that ends early fails at once with the daemon's error.
func (l *heldShimLaunch) waitFor(t *testing.T, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(testlimit.Hang)
	for !ready() {
		select {
		case <-l.done:
			t.Fatalf("AcceptWork ended while waiting for %s: handle = %+v, err = %v", what, l.handle, l.err)
		case <-time.After(5 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// result waits for AcceptWork to return.
func (l *heldShimLaunch) result(t *testing.T) (*SessionHandle, error) {
	t.Helper()
	select {
	case <-l.done:
	case <-time.After(testlimit.Hang):
		t.Fatal("AcceptWork did not return")
	}
	return l.handle, l.err
}

// inState reports whether the launching session is projected in state.
func (l *heldShimLaunch) inState(state SessionState) func() bool {
	return func() bool {
		projection, ok := l.f.daemon.launchingSessionStatus(l.spec.SessionID, "")
		return ok && projection.State == state
	}
}

func TestLaunchSessionShimEndToEndSlowCloneReachesActiveAndSurfacesPreparingWorkspace(t *testing.T) {
	// The launch clock is real: the slow clone is held until it has expired.
	// DialTimeout follows it, so it must also cover a handshake on a busy host.
	const launchTimeout = time.Second
	// The bounds below run on a test-controlled clock that moves only between
	// progress steps, so process start-up and scheduling delays cost nothing.
	// Each step is inside the stall bound; two or more silent steps are not.
	const (
		stallBound = 15 * time.Second
		stepAge    = 6 * time.Second
		steps      = 4 // 24s in total: past the stall bound and 4x launchTimeout
	)
	withShortShimDiscoveryGrace(t, 2, 5*time.Millisecond)
	f := newShimSpawnFixture(t, func(cfg *SessionShimConfig) {
		cfg.LaunchTimeout = launchTimeout
		cfg.CallbackTimeout = 30 * time.Second
		cfg.WorkspacePrepStallTimeout = stallBound
		cfg.WorkspacePrepMaxTimeout = 10 * time.Minute
	})
	logs, restore := captureSlog(t)
	defer restore()

	srv := NewServer(f.daemon)
	ts := httptest.NewServer(srv.httpd.Handler)
	t.Cleanup(ts.Close)
	client := afclient.NewDaemonClientFromURL(ts.URL)

	l := startHeldShimLaunch(t, f, "slow_clone", "slow-clone-e2e")
	spec := l.spec

	// listed reports whether GET /api/daemon/sessions projects the session as
	// preparing its workspace with the given progress detail.
	listed := func(detail string) func() bool {
		return func() bool {
			handles, err := client.GetSessions()
			if err != nil {
				return false
			}
			for _, h := range handles {
				if h.SessionID == spec.SessionID &&
					h.State == afclient.SessionStatePreparingWorkspace &&
					h.StatusReason == afclient.SessionStatusReasonPreparingWorkspace &&
					h.WorkspacePrep != nil &&
					h.WorkspacePrep.Phase == sessionshim.WorkspacePrepPhaseClone &&
					h.WorkspacePrep.Detail == detail {
					return true
				}
			}
			return false
		}
	}

	l.waitFor(t, "GET /api/daemon/sessions to project preparing_workspace", listed("cloning repository"))
	l.waitFor(t, "GET /api/daemon/sessions/<id> to project preparing_workspace", func() bool {
		resp, err := http.Get(ts.URL + "/api/daemon/sessions/" + spec.SessionID) //nolint:gosec // localhost test server
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		var detail SessionDetail
		return json.NewDecoder(resp.Body).Decode(&detail) == nil &&
			detail.State == SessionPreparingWorkspace &&
			detail.StatusReason == SessionStatusReasonPreparingWorkspace &&
			detail.WorkspacePrep != nil &&
			detail.WorkspacePrep.Phase == sessionshim.WorkspacePrepPhaseClone
	})
	l.waitFor(t, "the plain launch timeout to expire with the clone still running", func() bool {
		return bytes.Contains(logs.snapshot(), []byte("still waiting for the discovery record"))
	})

	for step := 1; step <= steps; step++ {
		l.age(stepAge)
		l.release(t, strconv.Itoa(step))
		l.waitFor(t, "the daemon to observe progress step "+strconv.Itoa(step), listed(gatedCloneDetail(step)))
	}
	l.release(t, "complete")

	handle, acceptErr := l.result(t)
	if acceptErr != nil {
		t.Fatalf("AcceptWork failed for slow clone with real progress: %v", acceptErr)
	}
	if handle == nil || handle.State != SessionRunning {
		t.Fatalf("AcceptWork handle = %+v, want running handle", handle)
	}

	// Once adopted, the session list must show running with no prep status.
	handles, err := client.GetSessions()
	if err != nil {
		t.Fatalf("GetSessions after adoption: %v", err)
	}
	foundRunning := false
	for _, h := range handles {
		if h.SessionID == spec.SessionID {
			foundRunning = true
			if h.State != string(SessionRunning) || h.StatusReason != "" || h.WorkspacePrep != nil {
				t.Fatalf("adopted handle = %+v, want state=running with cleared prep status", h)
			}
		}
	}
	if !foundRunning {
		t.Fatalf("adopted session %s missing from GET /api/daemon/sessions", spec.SessionID)
	}
}

func TestLaunchSessionShimEndToEndHungCloneReapedWithPreciseReason(t *testing.T) {
	withShortShimDiscoveryGrace(t, 2, 5*time.Millisecond)
	const stallBound = 15 * time.Second
	f := newShimSpawnFixture(t)
	f.daemon.opts.SessionShim.LaunchTimeout = 80 * time.Millisecond
	f.daemon.opts.SessionShim.WorkspacePrepStallTimeout = stallBound
	f.daemon.opts.SessionShim.WorkspacePrepMaxTimeout = 10 * time.Minute
	process := f.captureLaunchProcess(t)

	buf, restore := captureSlog(t)
	defer restore()

	l := startHeldShimLaunch(t, f, "hung_clone", "hung-clone-e2e")
	l.waitFor(t, "the clone to be observed", l.inState(SessionPreparingWorkspace))
	l.age(stallBound + time.Second)
	handle, err := l.result(t)
	if err == nil {
		t.Fatalf("AcceptWork succeeded (%+v) for hung clone, want workspace_prep_stalled failure", handle)
	}
	if !errors.Is(err, errShimWorkspacePrepStalled) || !strings.Contains(err.Error(), shimAbandonReasonWorkspacePrepStalled) {
		t.Fatalf("AcceptWork error = %v, want %q", err, shimAbandonReasonWorkspacePrepStalled)
	}
	if !strings.Contains(string(buf.snapshot()), shimAbandonReasonWorkspacePrepStalled) {
		t.Fatalf("logs did not record reason %q:\n%s", shimAbandonReasonWorkspacePrepStalled, buf.snapshot())
	}

	launched := process.identity()
	if launched.PID <= 0 {
		t.Fatal("no launched process captured")
	}
	if alive, aliveErr := launched.Alive(); alive || aliveErr != nil {
		t.Fatalf("hung clone worker %s still alive after reap (err: %v)", launched, aliveErr)
	}
	assertShimChildReaped(t, launched.PID)
}

func TestLaunchSessionShimEndToEndPostPrepHangReapedAtLiveBound(t *testing.T) {
	withShortShimDiscoveryGrace(t, 2, 5*time.Millisecond)
	const (
		launchTimeout = 80 * time.Millisecond
		liveBound     = shimLiveDiscoveryExtensionFactor * launchTimeout
		stallBound    = 15 * time.Second
	)
	f := newShimSpawnFixture(t)
	f.daemon.opts.SessionShim.LaunchTimeout = launchTimeout
	f.daemon.opts.SessionShim.WorkspacePrepStallTimeout = stallBound
	f.daemon.opts.SessionShim.WorkspacePrepMaxTimeout = 10 * time.Minute
	process := f.captureLaunchProcess(t)

	// Prep outlasts liveBound with real progress, then completes and hangs. The
	// worker must be reaped liveBound after completion, NOT during prep.
	l := startHeldShimLaunch(t, f, "post_prep_hang", "post-prep-hang-e2e")
	l.waitFor(t, "the clone to be observed", l.inState(SessionPreparingWorkspace))
	l.age(2 * liveBound)
	l.release(t, "1")
	l.waitFor(t, "progress past liveBound", func() bool {
		projection, ok := f.daemon.launchingSessionStatus(l.spec.SessionID, "")
		return ok && projection.WorkspacePrep != nil && projection.WorkspacePrep.Detail == gatedCloneDetail(1)
	})
	l.release(t, "complete")
	l.waitFor(t, "preparation to complete", l.inState(SessionStarting))

	// Just inside the post-prep bound the daemon keeps waiting through several
	// more polls; one millisecond past it, it gives up.
	l.age(liveBound - time.Millisecond)
	reads := l.clockReads.Load()
	l.waitFor(t, "further polls inside the post-prep bound", func() bool { return l.clockReads.Load() >= reads+4 })
	l.age(2 * time.Millisecond)
	handle, err := l.result(t)
	if err == nil {
		t.Fatalf("AcceptWork succeeded (%+v) for worker hanging after prep, want post_prep_discovery_timeout", handle)
	}
	if !errors.Is(err, errShimPostPrepDiscoveryTimeout) {
		t.Fatalf("AcceptWork error = %v, want %v", err, errShimPostPrepDiscoveryTimeout)
	}
	launched := process.identity()
	if launched.PID <= 0 {
		t.Fatal("no launched process captured")
	}
	if alive, aliveErr := launched.Alive(); alive || aliveErr != nil {
		t.Fatalf("post-prep hung worker %s still alive after reap (err: %v)", launched, aliveErr)
	}
	assertShimChildReaped(t, launched.PID)
}

func TestLaunchSessionShimEndToEndDeathMidPrepIncludesChildLogTail(t *testing.T) {
	withShortShimDiscoveryGrace(t, 2, 5*time.Millisecond)
	f := newShimSpawnFixture(t)
	// Every bound is far beyond the elapsed limit below, so only noticing the
	// death can end the accept in time, however slowly the helper starts.
	f.daemon.opts.SessionShim.LaunchTimeout = 10 * time.Minute
	f.daemon.opts.SessionShim.WorkspacePrepStallTimeout = 10 * time.Minute
	f.daemon.spawner.opts.BaseEnv[envDaemonShimHelperPrepMode] = "die_mid_prep"
	process := f.captureLaunchProcess(t)

	spec := f.interactiveSpec("die-mid-prep-e2e")
	start := time.Now()
	_, err := f.daemon.spawner.AcceptWork(spec)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("AcceptWork succeeded for worker that died mid-prep")
	}
	if elapsed > time.Minute {
		t.Fatalf("AcceptWork took %s for a worker that died mid-prep, want immediate exit", elapsed)
	}
	if !strings.Contains(err.Error(), "simulated clone transport failure") {
		t.Fatalf("AcceptWork error = %v, want child log tail carrying 'simulated clone transport failure'", err)
	}
	assertShimChildReaped(t, process.identity().PID)
}

func TestRestartAdoptionScanIgnoresWorkspacePrepSidecars(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	reg, err := sessionshim.NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := sessionshim.Identity{OrgID: "org-restart", SessionID: "sess-orphan-prep"}
	self, err := sessionshim.Self()
	if err != nil {
		t.Fatalf("Self: %v", err)
	}
	rep := sessionshim.NewWorkspacePrepReporterWithRegistry(reg, id, 1, self, time.Millisecond, nil)
	if err := rep.Begin(sessionshim.WorkspacePrepPhaseClone, "cloning repo"); err != nil {
		t.Fatalf("Begin: %v", err)
	}

	d := New(Options{
		SkipRegistration: true,
		SessionShim: SessionShimConfig{
			EnableAdoption: true,
			RegistryDir:    dir,
			OrgID:          "org-restart",
		},
	})
	if err := d.adoptSessionShims(context.Background()); err != nil {
		t.Fatalf("adoptSessionShims: %v", err)
	}
	adopted, quarantined := d.sessionShimCounts()
	if adopted != 0 || quarantined != 0 {
		t.Fatalf("startup adoption counts = (adopted=%d, quarantined=%d), want (0, 0) for non-adoptable prep sidecar",
			adopted, quarantined)
	}
}

func TestRedactSessionDetailClearsWorkspacePrep(t *testing.T) {
	t.Parallel()

	orig := &SessionDetail{
		SessionID:    "sess-redact-prep",
		AuthToken:    "secret-jwt",
		State:        SessionPreparingWorkspace,
		StatusReason: SessionStatusReasonPreparingWorkspace,
		WorkspacePrep: &SessionWorkspacePrepStatus{
			Phase:          sessionshim.WorkspacePrepPhaseSetup,
			Detail:         "+ export NPM_TOKEN=npm_EXAMPLE_SECRET_12345",
			ProgressSeq:    4,
			BytesObserved:  512,
			StartedAt:      "2026-12-19T14:00:00Z",
			LastProgressAt: "2026-12-19T14:00:05Z",
		},
	}

	redacted := redactSessionDetail(orig)
	if redacted.WorkspacePrep != nil {
		t.Fatalf("redactSessionDetail left WorkspacePrep non-nil: %+v", redacted.WorkspacePrep)
	}
	if redacted.State != SessionPreparingWorkspace || redacted.StatusReason != SessionStatusReasonPreparingWorkspace {
		t.Fatalf("redactSessionDetail altered state/reason = (%q, %q), want (%q, %q)",
			redacted.State, redacted.StatusReason, SessionPreparingWorkspace, SessionStatusReasonPreparingWorkspace)
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(redacted); err != nil { //nolint:gosec // G117: test verifies redactSessionDetail cleared AuthToken and WorkspacePrep
		t.Fatalf("encode redacted detail: %v", err)
	}
	raw := buf.String()
	for _, forbidden := range []string{"workspacePrep", "NPM_TOKEN", "npm_EXAMPLE_SECRET_12345", "secret-jwt"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("redacted detail JSON leaked %q: %s", forbidden, raw)
		}
	}
	// Original stored detail must not be mutated.
	if orig.WorkspacePrep == nil {
		t.Fatal("redactSessionDetail mutated original SessionDetail.WorkspacePrep")
	}
}

func TestServerSessionDetailRedactsWorkspacePrepForUnauthenticatedCaller(t *testing.T) {
	t.Parallel()

	const token = "operator-control-token-123"
	d := New(Options{
		SkipRegistration: true,
		ControlToken:     token,
	})
	id := sessionshim.Identity{OrgID: "org-redact", SessionID: "sess-http-redact"}
	d.sessionDetails.Set(&SessionDetail{
		SessionID:      id.SessionID,
		OrganizationID: id.OrgID,
		AuthToken:      "worker-bearer-secret",
	})
	d.registerLaunchingShim(id, 1, SessionSpec{
		SessionID:      id.SessionID,
		OrganizationID: id.OrgID,
	}, ProjectConfig{ID: "proj-1"}, "/tmp/wt", "/tmp/wt", 12345)
	d.updateLaunchingShimPrep(id, 1, &sessionshim.WorkspacePrepRecord{
		State:                sessionshim.WorkspacePrepPreparing,
		Phase:                sessionshim.WorkspacePrepPhaseSetup,
		Detail:               "installing toolchain",
		ProgressSeq:          2,
		BytesObserved:        1024,
		StartedAtUnixNano:    time.Now().UnixNano(),
		LastProgressUnixNano: time.Now().UnixNano(),
	})

	srv := NewServer(d)
	ts := httptest.NewServer(srv.httpd.Handler)
	t.Cleanup(ts.Close)

	// Unauthenticated GET /api/daemon/sessions/<id>: must expose State &
	// StatusReason ("preparing workspace") while redacting WorkspacePrep.
	resp, err := http.Get(ts.URL + "/api/daemon/sessions/" + id.SessionID) //nolint:gosec // localhost test server
	if err != nil {
		t.Fatalf("unauthenticated GET detail: %v", err)
	}
	var unauthDetail SessionDetail
	if err := json.NewDecoder(resp.Body).Decode(&unauthDetail); err != nil {
		_ = resp.Body.Close()
		t.Fatalf("decode unauthenticated detail: %v", err)
	}
	_ = resp.Body.Close()
	if unauthDetail.State != SessionPreparingWorkspace || unauthDetail.StatusReason != SessionStatusReasonPreparingWorkspace {
		t.Fatalf("unauthenticated detail state/reason = (%q, %q), want (%q, %q)",
			unauthDetail.State, unauthDetail.StatusReason, SessionPreparingWorkspace, SessionStatusReasonPreparingWorkspace)
	}
	if unauthDetail.WorkspacePrep != nil {
		t.Fatalf("unauthenticated detail leaked WorkspacePrep: %+v", unauthDetail.WorkspacePrep)
	}

	// Authenticated GET /api/daemon/sessions/<id>: includes WorkspacePrep.
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/daemon/sessions/"+id.SessionID, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	authResp, err := http.DefaultClient.Do(req) //nolint:gosec // localhost test server
	if err != nil {
		t.Fatalf("authenticated GET detail: %v", err)
	}
	var authDetail SessionDetail
	if err := json.NewDecoder(authResp.Body).Decode(&authDetail); err != nil {
		_ = authResp.Body.Close()
		t.Fatalf("decode authenticated detail: %v", err)
	}
	_ = authResp.Body.Close()
	if authDetail.WorkspacePrep == nil || authDetail.WorkspacePrep.Phase != sessionshim.WorkspacePrepPhaseSetup {
		t.Fatalf("authenticated detail WorkspacePrep = %+v, want non-nil setup status", authDetail.WorkspacePrep)
	}

	// GET /api/daemon/sessions exposes preparing_workspace with fixed phase
	// label and never leaks secret-bearing text.
	handles, err := afclient.NewDaemonClientFromURL(ts.URL).GetSessions()
	if err != nil {
		t.Fatalf("GetSessions: %v", err)
	}
	if len(handles) != 1 || handles[0].State != afclient.SessionStatePreparingWorkspace ||
		handles[0].StatusReason != afclient.SessionStatusReasonPreparingWorkspace ||
		handles[0].WorkspacePrep == nil || handles[0].WorkspacePrep.Detail != "installing toolchain" {
		t.Fatalf("GetSessions = %+v, want single preparing_workspace handle with fixed label", handles)
	}
}
