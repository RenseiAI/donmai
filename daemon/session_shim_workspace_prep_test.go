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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/afclient"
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
	prepDuration := 700 * time.Millisecond
	if raw := os.Getenv(envDaemonShimHelperPrepDurationMS); raw != "" {
		if ms, parseErr := strconv.Atoi(raw); parseErr == nil && ms > 0 {
			prepDuration = time.Duration(ms) * time.Millisecond
		}
	}

	switch mode {
	case "slow_clone":
		_ = rep.Begin(sessionshim.WorkspacePrepPhaseClone, "cloning repository")
		deadline := time.Now().Add(prepDuration)
		step := 1
		for time.Now().Before(deadline) {
			time.Sleep(35 * time.Millisecond)
			_ = rep.Progress(sessionshim.WorkspacePrepPhaseClone, 1024,
				fmt.Sprintf("Receiving objects: %d%%", step*10))
			step++
		}
		_ = rep.Complete()
		return 0, false
	case "hung_clone":
		_ = rep.Begin(sessionshim.WorkspacePrepPhaseClone, "cloning repository")
		// Block silently with zero further progress until reaped by the daemon.
		time.Sleep(60 * time.Second)
		return 0, true
	case "post_prep_hang":
		_ = rep.Begin(sessionshim.WorkspacePrepPhaseClone, "cloning repository")
		deadline := time.Now().Add(prepDuration)
		for time.Now().Before(deadline) {
			time.Sleep(35 * time.Millisecond)
			_ = rep.Progress(sessionshim.WorkspacePrepPhaseClone, 512, "Receiving objects")
		}
		_ = rep.Complete()
		// Preparation finished, now hang without ever publishing discovery.
		time.Sleep(60 * time.Second)
		return 0, true
	case "die_mid_prep":
		_ = rep.Begin(sessionshim.WorkspacePrepPhaseClone, "cloning repository")
		time.Sleep(40 * time.Millisecond)
		fmt.Fprintln(os.Stderr, "fatal: simulated clone transport failure")
		return 2, true
	default:
		return 0, false
	}
}

func TestAwaitShimRecordWorkspacePrepLifecycle(t *testing.T) {
	started := sessionshim.ProcessIdentity{PID: 5252, StartedAt: 987654321}

	tests := []struct {
		name              string
		launchBound       time.Duration
		liveBound         time.Duration
		prepStallBound    time.Duration
		prepMaxBound      time.Duration
		script            func(t *testing.T, reg *sessionshim.Registry, id sessionshim.Identity, launch sessionshim.Launch, proc *fakeShimLaunchProcess)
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
			launchBound:    40 * time.Millisecond,
			liveBound:      200 * time.Millisecond,
			prepStallBound: 180 * time.Millisecond,
			prepMaxBound:   5 * time.Second,
			script: func(t *testing.T, reg *sessionshim.Registry, id sessionshim.Identity, launch sessionshim.Launch, _ *fakeShimLaunchProcess) {
				rep := sessionshim.NewWorkspacePrepReporterWithRegistry(reg, id, launch.ProcessEpoch, started, 10*time.Millisecond, nil)
				stop := make(chan struct{})
				t.Cleanup(func() { close(stop) })
				go func() {
					_ = rep.Begin(sessionshim.WorkspacePrepPhaseClone, "cloning repo")
					// Emit real progress for 450ms (> 2x liveBound = 200ms).
					for i := 1; i <= 9; i++ {
						select {
						case <-stop:
							return
						case <-time.After(50 * time.Millisecond):
							_ = rep.Progress(sessionshim.WorkspacePrepPhaseClone, 2048, fmt.Sprintf("Receiving objects: %d%%", i*10))
						}
					}
					_ = rep.Complete()
					select {
					case <-stop:
						return
					case <-time.After(40 * time.Millisecond):
						_ = reg.Put(validShimDiscoveryRecord(reg.Dir(), id, launch.ProcessEpoch, started, "shim-slow-clone"))
					}
				}()
			},
			wantRecord:        true,
			minElapsed:        400 * time.Millisecond,
			maxElapsed:        4 * time.Second,
			wantSawPrepStatus: true,
		},
		{
			name:           "hung clone with no progress is reaped with workspace_prep_stalled",
			launchBound:    40 * time.Millisecond,
			liveBound:      500 * time.Millisecond,
			prepStallBound: 160 * time.Millisecond,
			prepMaxBound:   5 * time.Second,
			script: func(_ *testing.T, reg *sessionshim.Registry, id sessionshim.Identity, launch sessionshim.Launch, _ *fakeShimLaunchProcess) {
				rep := sessionshim.NewWorkspacePrepReporterWithRegistry(reg, id, launch.ProcessEpoch, started, 10*time.Millisecond, nil)
				_ = rep.Begin(sessionshim.WorkspacePrepPhaseClone, "cloning repo")
				// Never emits any further progress bytes.
			},
			wantAbandonedLive: true,
			wantErrSentinel:   errShimWorkspacePrepStalled,
			wantAbandonReason: shimAbandonReasonWorkspacePrepStalled,
			minElapsed:        140 * time.Millisecond,
			maxElapsed:        2 * time.Second,
			wantSawPrepStatus: true,
		},
		{
			name:           "worker finishes prep past liveBound but never writes discovery is reaped at liveBound after prep completion",
			launchBound:    40 * time.Millisecond,
			liveBound:      180 * time.Millisecond,
			prepStallBound: 200 * time.Millisecond,
			prepMaxBound:   5 * time.Second,
			script: func(t *testing.T, reg *sessionshim.Registry, id sessionshim.Identity, launch sessionshim.Launch, _ *fakeShimLaunchProcess) {
				rep := sessionshim.NewWorkspacePrepReporterWithRegistry(reg, id, launch.ProcessEpoch, started, 10*time.Millisecond, nil)
				stop := make(chan struct{})
				t.Cleanup(func() { close(stop) })
				go func() {
					_ = rep.Begin(sessionshim.WorkspacePrepPhaseClone, "cloning repo")
					for i := 1; i <= 5; i++ {
						select {
						case <-stop:
							return
						case <-time.After(50 * time.Millisecond):
							_ = rep.Progress(sessionshim.WorkspacePrepPhaseClone, 1024, "Receiving objects")
						}
					}
					_ = rep.Complete()
					// Never writes discovery record.
				}()
			},
			wantAbandonedLive: true,
			wantErrSentinel:   errShimPostPrepDiscoveryTimeout,
			wantAbandonReason: shimAbandonReasonPostPrepDiscovery,
			minElapsed:        400 * time.Millisecond, // ~250ms prep + ~180ms post-prep liveBound
			maxElapsed:        3 * time.Second,
			wantSawPrepStatus: true,
		},
		{
			name:           "worker exceeding overall prep ceiling is reaped with workspace_prep_ceiling_exceeded",
			launchBound:    40 * time.Millisecond,
			liveBound:      150 * time.Millisecond,
			prepStallBound: 400 * time.Millisecond,
			prepMaxBound:   250 * time.Millisecond,
			script: func(t *testing.T, reg *sessionshim.Registry, id sessionshim.Identity, launch sessionshim.Launch, _ *fakeShimLaunchProcess) {
				rep := sessionshim.NewWorkspacePrepReporterWithRegistry(reg, id, launch.ProcessEpoch, started, 10*time.Millisecond, nil)
				stop := make(chan struct{})
				t.Cleanup(func() { close(stop) })
				go func() {
					_ = rep.Begin(sessionshim.WorkspacePrepPhaseClone, "trickling")
					for i := 1; i <= 30; i++ {
						select {
						case <-stop:
							return
						case <-time.After(30 * time.Millisecond):
							_ = rep.Progress(sessionshim.WorkspacePrepPhaseClone, 1, fmt.Sprintf("byte %d", i))
						}
					}
				}()
			},
			wantAbandonedLive: true,
			wantErrSentinel:   errShimWorkspacePrepCeilingExceeded,
			wantAbandonReason: shimAbandonReasonWorkspacePrepCeiling,
			minElapsed:        220 * time.Millisecond,
			maxElapsed:        2 * time.Second,
			wantSawPrepStatus: true,
		},
		{
			name:           "legacy worker without prep sidecar is reaped at liveBound from spawn",
			launchBound:    40 * time.Millisecond,
			liveBound:      200 * time.Millisecond,
			prepStallBound: 5 * time.Second,
			prepMaxBound:   5 * time.Second,
			script: func(_ *testing.T, _ *sessionshim.Registry, _ sessionshim.Identity, _ sessionshim.Launch, _ *fakeShimLaunchProcess) {
				// Never writes a prep sidecar or discovery record.
			},
			wantAbandonedLive: true,
			wantAbandonReason: shimAbandonReasonDiscoveryBound,
			minElapsed:        180 * time.Millisecond,
			maxElapsed:        2 * time.Second,
		},
		{
			name:           "foreign-PID prep sidecar is ignored and does not extend liveBound",
			launchBound:    40 * time.Millisecond,
			liveBound:      180 * time.Millisecond,
			prepStallBound: 5 * time.Second,
			prepMaxBound:   5 * time.Second,
			script: func(_ *testing.T, reg *sessionshim.Registry, id sessionshim.Identity, launch sessionshim.Launch, _ *fakeShimLaunchProcess) {
				foreignProc := sessionshim.ProcessIdentity{PID: started.PID, StartedAt: started.StartedAt + 99}
				rep := sessionshim.NewWorkspacePrepReporterWithRegistry(reg, id, launch.ProcessEpoch, foreignProc, 10*time.Millisecond, nil)
				_ = rep.Begin(sessionshim.WorkspacePrepPhaseClone, "foreign clone")
			},
			wantAbandonedLive: true,
			wantAbandonReason: shimAbandonReasonDiscoveryBound,
			minElapsed:        150 * time.Millisecond,
			maxElapsed:        2 * time.Second,
		},
		{
			name:           "worker dying mid-prep ends immediately without abandoned-live classification",
			launchBound:    40 * time.Millisecond,
			liveBound:      10 * time.Second,
			prepStallBound: 10 * time.Second,
			prepMaxBound:   10 * time.Second,
			script: func(_ *testing.T, reg *sessionshim.Registry, id sessionshim.Identity, launch sessionshim.Launch, proc *fakeShimLaunchProcess) {
				rep := sessionshim.NewWorkspacePrepReporterWithRegistry(reg, id, launch.ProcessEpoch, started, 10*time.Millisecond, nil)
				_ = rep.Begin(sessionshim.WorkspacePrepPhaseClone, "cloning repo")
				proc.aliveUntil = time.Now().Add(90 * time.Millisecond)
			},
			wantAbandonedLive: false,
			maxElapsed:        2 * time.Second,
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
			launch := sessionshim.Launch{Identity: id, RegistryDir: dir, ProcessEpoch: 1}
			proc := &fakeShimLaunchProcess{}
			tc.script(t, reg, id, launch, proc)

			sawPreparing := false
			ctx, cancel := context.WithTimeout(context.Background(), tc.launchBound)
			defer cancel()
			start := time.Now()
			rec, err := awaitShimRecord(ctx, shimDiscoveryWait{
				registry:       reg,
				id:             id,
				launch:         launch,
				started:        started,
				process:        proc,
				liveBound:      tc.liveBound,
				prepStallBound: tc.prepStallBound,
				prepMaxBound:   tc.prepMaxBound,
				onPrepUpdate: func(prep *sessionshim.WorkspacePrepRecord) {
					if prep != nil && prep.State == sessionshim.WorkspacePrepPreparing {
						sawPreparing = true
					}
				},
			})
			elapsed := time.Since(start)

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

func TestLaunchSessionShimEndToEndSlowCloneReachesActiveAndSurfacesPreparingWorkspace(t *testing.T) {
	withShortShimDiscoveryGrace(t, 2, 5*time.Millisecond)
	f := newShimSpawnFixture(t)
	// LaunchTimeout = 80ms -> liveDiscoveryTimeout = 320ms.
	// Slow clone takes 750ms (> 2x liveBound) with real progress updates every 35ms.
	f.daemon.opts.SessionShim.LaunchTimeout = 80 * time.Millisecond
	f.daemon.opts.SessionShim.WorkspacePrepStallTimeout = 400 * time.Millisecond
	f.daemon.opts.SessionShim.WorkspacePrepMaxTimeout = 10 * time.Second
	f.daemon.spawner.opts.BaseEnv[envDaemonShimHelperPrepMode] = "slow_clone"
	f.daemon.spawner.opts.BaseEnv[envDaemonShimHelperPrepDurationMS] = "750"

	spec := f.interactiveSpec("slow-clone-e2e")
	f.daemon.sessionDetails.Set(&SessionDetail{
		SessionID:       spec.SessionID,
		OrganizationID:  spec.OrganizationID,
		IssueIdentifier: "ENG-1101",
		Repository:      spec.Repository,
	})

	srv := NewServer(f.daemon)
	ts := httptest.NewServer(srv.httpd.Handler)
	t.Cleanup(ts.Close)

	type acceptResult struct {
		handle *SessionHandle
		err    error
	}
	done := make(chan acceptResult, 1)
	go func() {
		h, err := f.daemon.spawner.AcceptWork(spec)
		done <- acceptResult{handle: h, err: err}
	}()

	// Poll GET /api/daemon/sessions and GET /api/daemon/sessions/<id> while
	// preparation is in flight and assert "preparing workspace" is surfaced.
	sawListPrep := false
	sawDetailPrep := false
	pollDeadline := time.Now().Add(3 * time.Second)
	client := afclient.NewDaemonClientFromURL(ts.URL)
	for time.Now().Before(pollDeadline) && (!sawListPrep || !sawDetailPrep) {
		if handles, err := client.GetSessions(); err == nil {
			for _, h := range handles {
				if h.SessionID == spec.SessionID &&
					h.State == afclient.SessionStatePreparingWorkspace &&
					h.StatusReason == afclient.SessionStatusReasonPreparingWorkspace &&
					h.WorkspacePrep != nil &&
					h.WorkspacePrep.Phase == sessionshim.WorkspacePrepPhaseClone {
					sawListPrep = true
				}
			}
		}
		if resp, err := http.Get(ts.URL + "/api/daemon/sessions/" + spec.SessionID); err == nil { //nolint:gosec // localhost test server
			var detail SessionDetail
			if decErr := json.NewDecoder(resp.Body).Decode(&detail); decErr == nil {
				if detail.State == SessionPreparingWorkspace &&
					detail.StatusReason == SessionStatusReasonPreparingWorkspace &&
					detail.WorkspacePrep != nil &&
					detail.WorkspacePrep.Phase == sessionshim.WorkspacePrepPhaseClone {
					sawDetailPrep = true
				}
			}
			_ = resp.Body.Close()
		}
		if sawListPrep && sawDetailPrep {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	res := <-done
	if res.err != nil {
		t.Fatalf("AcceptWork failed for slow clone with real progress: %v", res.err)
	}
	if res.handle == nil || res.handle.State != SessionRunning {
		t.Fatalf("AcceptWork handle = %+v, want running handle", res.handle)
	}
	if !sawListPrep {
		t.Fatal("GET /api/daemon/sessions never projected state=preparing_workspace / statusReason='preparing workspace'")
	}
	if !sawDetailPrep {
		t.Fatal("GET /api/daemon/sessions/<id> never projected state=preparing_workspace / statusReason='preparing workspace'")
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
	f := newShimSpawnFixture(t)
	f.daemon.opts.SessionShim.LaunchTimeout = 80 * time.Millisecond
	f.daemon.opts.SessionShim.WorkspacePrepStallTimeout = 250 * time.Millisecond
	f.daemon.opts.SessionShim.WorkspacePrepMaxTimeout = 10 * time.Second
	f.daemon.spawner.opts.BaseEnv[envDaemonShimHelperPrepMode] = "hung_clone"
	process := f.captureLaunchProcess(t)

	buf, restore := captureSlog(t)
	defer restore()

	spec := f.interactiveSpec("hung-clone-e2e")
	handle, err := f.daemon.spawner.AcceptWork(spec)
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
	f := newShimSpawnFixture(t)
	// LaunchTimeout = 80ms -> liveBound = 320ms.
	// Prep runs for 450ms (> liveBound) with real progress, then completes and hangs.
	// Worker must be reaped at ~liveBound after prep completion, NOT during prep!
	f.daemon.opts.SessionShim.LaunchTimeout = 80 * time.Millisecond
	f.daemon.opts.SessionShim.WorkspacePrepStallTimeout = 400 * time.Millisecond
	f.daemon.opts.SessionShim.WorkspacePrepMaxTimeout = 10 * time.Second
	f.daemon.spawner.opts.BaseEnv[envDaemonShimHelperPrepMode] = "post_prep_hang"
	f.daemon.spawner.opts.BaseEnv[envDaemonShimHelperPrepDurationMS] = "450"
	process := f.captureLaunchProcess(t)

	spec := f.interactiveSpec("post-prep-hang-e2e")
	start := time.Now()
	handle, err := f.daemon.spawner.AcceptWork(spec)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("AcceptWork succeeded (%+v) for worker hanging after prep, want post_prep_discovery_timeout", handle)
	}
	if !errors.Is(err, errShimPostPrepDiscoveryTimeout) {
		t.Fatalf("AcceptWork error = %v, want %v", err, errShimPostPrepDiscoveryTimeout)
	}
	if elapsed < 650*time.Millisecond {
		t.Fatalf("AcceptWork gave up after %s, want >= 650ms (~450ms prep + ~320ms post-prep liveBound)", elapsed)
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
	f.daemon.opts.SessionShim.LaunchTimeout = 10 * time.Second
	f.daemon.opts.SessionShim.WorkspacePrepStallTimeout = 10 * time.Second
	f.daemon.spawner.opts.BaseEnv[envDaemonShimHelperPrepMode] = "die_mid_prep"
	process := f.captureLaunchProcess(t)

	spec := f.interactiveSpec("die-mid-prep-e2e")
	start := time.Now()
	_, err := f.daemon.spawner.AcceptWork(spec)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("AcceptWork succeeded for worker that died mid-prep")
	}
	if elapsed > 5*time.Second {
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
