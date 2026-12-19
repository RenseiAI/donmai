package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

// TestSessionShimProvisioningTimeoutDefaults verifies the default provisioning
// stall timeout (at least 2x liveDiscoveryTimeout) and overall provisioning
// ceiling (at least 30m) while leaving liveDiscoveryTimeout at 120s.
func TestSessionShimProvisioningTimeoutDefaults(t *testing.T) {
	t.Parallel()

	cfg := SessionShimConfig{}
	live := cfg.liveDiscoveryTimeout()
	if live != 120*time.Second {
		t.Fatalf("liveDiscoveryTimeout() = %s, want 120s", live)
	}
	stall := cfg.provisioningStallTimeout()
	if stall < 2*live {
		t.Fatalf("provisioningStallTimeout() = %s, want at least 2x liveDiscoveryTimeout (%s)", stall, 2*live)
	}
	maxDur := cfg.provisioningMaxTimeout()
	if maxDur < 30*time.Minute {
		t.Fatalf("provisioningMaxTimeout() = %s, want at least 30m", maxDur)
	}

	custom := SessionShimConfig{
		LaunchTimeout:            10 * time.Second,
		ProvisioningStallTimeout: 90 * time.Second,
		ProvisioningMaxTimeout:   45 * time.Minute,
	}
	if got := custom.provisioningStallTimeout(); got != 90*time.Second {
		t.Fatalf("custom provisioningStallTimeout() = %s, want 90s", got)
	}
	if got := custom.provisioningMaxTimeout(); got != 45*time.Minute {
		t.Fatalf("custom provisioningMaxTimeout() = %s, want 45m", got)
	}
}

// TestAwaitShimRecordProvisioningPhases exercises every two-phase discovery
// disposition on millisecond-scaled timeouts:
//   - legacy worker with no provisioning signal (existing liveBound from spawn)
//   - steady progress past liveBound followed by harness + record (adopted)
//   - steady progress followed by a stall (abandoned with provisioning_stalled)
//   - provisioning complete followed by no record (abandoned at liveBound from completion)
//   - worker death mid-provisioning (immediate end, not abandoned-live)
//   - overall provisioning ceiling exceeded (abandoned-live)
func TestAwaitShimRecordProvisioningPhases(t *testing.T) {
	started := sessionshim.ProcessIdentity{PID: 5151, StartedAt: 222}

	tests := []struct {
		name              string
		launchBound       time.Duration
		liveBound         time.Duration
		stallTimeout      time.Duration
		maxTimeout        time.Duration
		aliveFor          time.Duration
		drive             func(t *testing.T, reg *sessionshim.Registry, dir string, id sessionshim.Identity, launch sessionshim.Launch)
		wantRecord        bool
		wantAbandonedLive bool
		wantStalled       bool
		minElapsed        time.Duration
		maxElapsed        time.Duration
	}{
		{
			name:              "no provisioning signal keeps legacy liveBound from spawn",
			launchBound:       25 * time.Millisecond,
			liveBound:         200 * time.Millisecond,
			stallTimeout:      400 * time.Millisecond,
			wantAbandonedLive: true,
			minElapsed:        150 * time.Millisecond,
			maxElapsed:        2 * time.Second,
		},
		{
			name:         "steady progress past liveBound then record is adopted",
			launchBound:  30 * time.Millisecond,
			liveBound:    200 * time.Millisecond,
			stallTimeout: 500 * time.Millisecond,
			drive: func(t *testing.T, reg *sessionshim.Registry, dir string, id sessionshim.Identity, launch sessionshim.Launch) {
				phases := []sessionshim.ProvisioningPhase{
					sessionshim.ProvisioningPhaseClone,
					sessionshim.ProvisioningPhaseClone,
					sessionshim.ProvisioningPhaseClone,
					sessionshim.ProvisioningPhaseClone,
					sessionshim.ProvisioningPhaseToolchain,
					sessionshim.ProvisioningPhaseDeps,
				}
				// Send progress every 60ms (well past liveBound=200ms and past
				// stallTimeout=500ms in total duration), then signal harness
				// complete and publish the discovery record.
				for _, ph := range phases {
					if err := reg.PutProvisioningProgress(sessionshim.NewProvisioningProgress(
						id, launch.ProcessEpoch, started, ph, time.Now(),
					)); err != nil {
						t.Errorf("PutProvisioningProgress(%s): %v", ph, err)
						return
					}
					time.Sleep(60 * time.Millisecond)
				}
				if err := reg.PutProvisioningProgress(sessionshim.NewProvisioningProgress(
					id, launch.ProcessEpoch, started, sessionshim.ProvisioningPhaseHarness, time.Now(),
				)); err != nil {
					t.Errorf("PutProvisioningProgress(harness): %v", err)
					return
				}
				time.Sleep(40 * time.Millisecond)
				rec := validShimDiscoveryRecord(dir, id, launch.ProcessEpoch, started, "shim-after-prov")
				if err := reg.Put(rec); err != nil {
					t.Errorf("Put record: %v", err)
				}
			},
			wantRecord: true,
			minElapsed: 300 * time.Millisecond,
			maxElapsed: 5 * time.Second,
		},
		{
			name:              "progress then stall abandons with provisioning_stalled",
			launchBound:       30 * time.Millisecond,
			liveBound:         5 * time.Second,
			stallTimeout:      160 * time.Millisecond,
			wantAbandonedLive: true,
			wantStalled:       true,
			drive: func(t *testing.T, reg *sessionshim.Registry, _ string, id sessionshim.Identity, launch sessionshim.Launch) {
				// Emit two updates then stop updating.
				for i := 0; i < 2; i++ {
					if err := reg.PutProvisioningProgress(sessionshim.NewProvisioningProgress(
						id, launch.ProcessEpoch, started, sessionshim.ProvisioningPhaseClone, time.Now(),
					)); err != nil {
						t.Errorf("PutProvisioningProgress: %v", err)
						return
					}
					time.Sleep(40 * time.Millisecond)
				}
			},
			minElapsed: 160 * time.Millisecond,
			maxElapsed: 2 * time.Second,
		},
		{
			name:              "provisioning complete then no record abandons at liveBound from completion",
			launchBound:       30 * time.Millisecond,
			liveBound:         200 * time.Millisecond,
			stallTimeout:      2 * time.Second,
			wantAbandonedLive: true,
			drive: func(t *testing.T, reg *sessionshim.Registry, _ string, id sessionshim.Identity, launch sessionshim.Launch) {
				// Provision for 260ms (> liveBound=200ms), then complete provisioning
				// without ever publishing a discovery record.
				for i := 0; i < 5; i++ {
					if err := reg.PutProvisioningProgress(sessionshim.NewProvisioningProgress(
						id, launch.ProcessEpoch, started, sessionshim.ProvisioningPhaseClone, time.Now(),
					)); err != nil {
						t.Errorf("PutProvisioningProgress: %v", err)
						return
					}
					time.Sleep(50 * time.Millisecond)
				}
				if err := reg.PutProvisioningProgress(sessionshim.NewProvisioningProgress(
					id, launch.ProcessEpoch, started, sessionshim.ProvisioningPhaseHarness, time.Now(),
				)); err != nil {
					t.Errorf("PutProvisioningProgress(harness): %v", err)
				}
			},
			// ~250ms provisioning + 200ms liveBound from completion = ~450ms total.
			minElapsed: 380 * time.Millisecond,
			maxElapsed: 2 * time.Second,
		},
		{
			name:         "process death mid-provisioning ends immediately",
			launchBound:  5 * time.Second,
			liveBound:    10 * time.Second,
			stallTimeout: 10 * time.Second,
			aliveFor:     90 * time.Millisecond,
			drive: func(_ *testing.T, reg *sessionshim.Registry, _ string, id sessionshim.Identity, launch sessionshim.Launch) {
				_ = reg.PutProvisioningProgress(sessionshim.NewProvisioningProgress(
					id, launch.ProcessEpoch, started, sessionshim.ProvisioningPhaseClone, time.Now(),
				))
			},
			maxElapsed: 2 * time.Second,
		},
		{
			name:              "overall provisioning ceiling abandons even when progress keeps arriving",
			launchBound:       30 * time.Millisecond,
			liveBound:         5 * time.Second,
			stallTimeout:      5 * time.Second,
			maxTimeout:        220 * time.Millisecond,
			wantAbandonedLive: true,
			drive: func(_ *testing.T, reg *sessionshim.Registry, _ string, id sessionshim.Identity, launch sessionshim.Launch) {
				for i := 0; i < 12; i++ {
					_ = reg.PutProvisioningProgress(sessionshim.NewProvisioningProgress(
						id, launch.ProcessEpoch, started, sessionshim.ProvisioningPhaseClone, time.Now(),
					))
					time.Sleep(30 * time.Millisecond)
				}
			},
			minElapsed: 180 * time.Millisecond,
			maxElapsed: 2 * time.Second,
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
			id := sessionshim.Identity{OrgID: "org-prov", SessionID: "sess-prov"}
			launch := sessionshim.Launch{Identity: id, RegistryDir: dir, ProcessEpoch: 1}
			process := &fakeShimLaunchProcess{}
			if tc.aliveFor > 0 {
				process.aliveUntil = time.Now().Add(tc.aliveFor)
			}

			var wg sync.WaitGroup
			if tc.drive != nil {
				wg.Add(1)
				go func() {
					defer wg.Done()
					tc.drive(t, reg, dir, id, launch)
				}()
				t.Cleanup(wg.Wait)
			}

			ctx, cancel := context.WithTimeout(context.Background(), tc.launchBound)
			defer cancel()
			start := time.Now()
			rec, err := awaitShimRecord(ctx, shimDiscoveryWait{
				registry:                 reg,
				id:                       id,
				launch:                   launch,
				started:                  started,
				process:                  process,
				liveBound:                tc.liveBound,
				provisioningStallTimeout: tc.stallTimeout,
				provisioningMaxTimeout:   tc.maxTimeout,
			})
			elapsed := time.Since(start)

			if tc.minElapsed > 0 && elapsed < tc.minElapsed {
				t.Fatalf("wait returned in %s, want at least %s (err=%v)", elapsed, tc.minElapsed, err)
			}
			if tc.maxElapsed > 0 && elapsed > tc.maxElapsed {
				t.Fatalf("wait took %s, want within %s (err=%v)", elapsed, tc.maxElapsed, err)
			}
			switch {
			case tc.wantRecord && err != nil:
				t.Fatalf("awaitShimRecord failed: %v", err)
			case tc.wantRecord && rec.PID != started.PID:
				t.Fatalf("awaitShimRecord returned %+v, want PID %d", rec, started.PID)
			case !tc.wantRecord && err == nil:
				t.Fatalf("awaitShimRecord succeeded (%+v), want failure", rec)
			}
			if got := errors.Is(err, errShimDiscoveryAbandonedLiveProcess); got != tc.wantAbandonedLive {
				t.Fatalf("errors.Is(errShimDiscoveryAbandonedLiveProcess) = %v, want %v (err=%v)", got, tc.wantAbandonedLive, err)
			}
			if got := errors.Is(err, errShimProvisioningStalled); got != tc.wantStalled {
				t.Fatalf("errors.Is(errShimProvisioningStalled) = %v, want %v (err=%v)", got, tc.wantStalled, err)
			}
			if tc.wantStalled && !strings.Contains(err.Error(), "provisioning_stalled") {
				t.Fatalf("stalled error %q does not contain provisioning_stalled", err.Error())
			}
			if tc.aliveFor > 0 {
				_, _, reaps := process.counts()
				if reaps == 0 {
					t.Fatal("dead process during provisioning was not reaped")
				}
			}
		})
	}
}

// TestLaunchSessionShimProvisioningAdoptedAndObservable exercises A-1 and A-2
// end-to-end through the real daemon HTTP API:
//   - a worker whose provisioning takes longer than liveDiscoveryTimeout()
//     publishes provisioning progress across clone -> toolchain -> deps -> harness
//   - while provisioning, GET /api/daemon/sessions and GET /api/daemon/sessions/<id>
//     report state="provisioning" with phase and lastProgressAt
//   - once provisioning completes and the shim starts, the session adopts as
//     state="running" with no leftover provisioning block.
func TestLaunchSessionShimProvisioningAdoptedAndObservable(t *testing.T) {
	withShortShimDiscoveryGrace(t, 2, 5*time.Millisecond)
	f := newShimSpawnFixture(t)
	// LaunchTimeout=100ms => liveDiscoveryTimeout()=400ms.
	// CallbackTimeout=5s keeps post-discovery handshake/adoption resilient on a
	// loaded host while LaunchTimeout stays short so liveDiscoveryTimeout() is
	// genuinely exceeded during the 650ms provisioning phase.
	f.daemon.opts.SessionShim.LaunchTimeout = 100 * time.Millisecond
	f.daemon.opts.SessionShim.CallbackTimeout = 5 * time.Second
	f.daemon.opts.SessionShim.ProvisioningStallTimeout = 1500 * time.Millisecond
	f.daemon.spawner.opts.BaseEnv[envDaemonShimHelperProvisionMS] = "650"

	srv := NewServer(f.daemon)
	errCh, err := srv.Start()
	if err != nil {
		t.Fatalf("Server.Start: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		<-errCh
	})

	f.daemon.setState(StateRunning)
	spec := f.interactiveSpec("slow-clone-observable")
	detail := &SessionDetail{
		SessionID:  spec.SessionID,
		Repository: spec.Repository,
		Harness:    spec.Harness,
	}

	type acceptResult struct {
		handle *SessionHandle
		err    error
	}
	done := make(chan acceptResult, 1)
	go func() {
		h, acceptErr := f.daemon.AcceptWorkWithDetail(spec, detail)
		done <- acceptResult{handle: h, err: acceptErr}
	}()

	// Poll GET /api/daemon/sessions and GET /api/daemon/sessions/<id> until we
	// observe state="provisioning" with phase and lastProgressAt on BOTH routes.
	client := &http.Client{Timeout: 2 * time.Second}
	baseURL := "http://" + srv.Addr()
	var sawListProvisioning bool
	var sawDetailProvisioning bool
	var observedPhases []string
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && !(sawListProvisioning && sawDetailProvisioning) {
		resp, reqErr := client.Get(baseURL + "/api/daemon/sessions")
		if reqErr == nil {
			var handles []SessionHandle
			if json.NewDecoder(resp.Body).Decode(&handles) == nil {
				for _, h := range handles {
					if h.SessionID == spec.SessionID && h.State == SessionProvisioning && h.Provisioning != nil {
						if h.Provisioning.Phase != "" && h.Provisioning.LastProgressAt != "" {
							sawListProvisioning = true
							observedPhases = append(observedPhases, h.Provisioning.Phase)
						}
					}
				}
			}
			_ = resp.Body.Close()
		}

		detailResp, detErr := client.Get(baseURL + "/api/daemon/sessions/" + spec.SessionID)
		if detErr == nil {
			var gotDetail SessionDetail
			if json.NewDecoder(detailResp.Body).Decode(&gotDetail) == nil {
				if gotDetail.State == SessionProvisioning && gotDetail.Provisioning != nil &&
					gotDetail.Provisioning.Phase != "" && gotDetail.Provisioning.LastProgressAt != "" {
					if _, parseErr := time.Parse(time.RFC3339Nano, gotDetail.Provisioning.LastProgressAt); parseErr == nil {
						sawDetailProvisioning = true
					}
				}
			}
			_ = detailResp.Body.Close()
		}
		time.Sleep(20 * time.Millisecond)
	}

	res := <-done
	if res.err != nil {
		t.Fatalf("AcceptWorkWithDetail failed for a slow-provisioning worker: %v", res.err)
	}
	if res.handle == nil || res.handle.State != SessionRunning {
		t.Fatalf("adopted handle = %+v, want running", res.handle)
	}
	if !sawListProvisioning {
		t.Error("GET /api/daemon/sessions never reported state=provisioning with phase and lastProgressAt")
	}
	if !sawDetailProvisioning {
		t.Error("GET /api/daemon/sessions/<id> never reported state=provisioning with phase and lastProgressAt")
	}
	if len(observedPhases) == 0 {
		t.Error("observed no provisioning phases")
	}

	// After adoption, session list must report state=running with no provisioning status.
	resp, err := client.Get(baseURL + "/api/daemon/sessions")
	if err != nil {
		t.Fatalf("GET /api/daemon/sessions after adoption: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var after []SessionHandle
	if err := json.NewDecoder(resp.Body).Decode(&after); err != nil {
		t.Fatalf("decode sessions after adoption: %v", err)
	}
	foundRunning := false
	for _, h := range after {
		if h.SessionID == spec.SessionID {
			if h.State != SessionRunning || h.Provisioning != nil {
				t.Fatalf("post-adoption handle = %+v, want running with nil Provisioning", h)
			}
			foundRunning = true
		}
	}
	if !foundRunning {
		t.Fatalf("session %q missing from GET /api/daemon/sessions after adoption", spec.SessionID)
	}

	// Stop the adopted shim cleanly so test teardown does not leak it.
	if !f.daemon.StopSession(spec.SessionID) {
		t.Errorf("StopSession(%q) = false", spec.SessionID)
	}
}

// TestLaunchSessionShimStalledProvisioningAbandonsAndReaps verifies A-3
// end-to-end: a real launched worker that emits clone progress and then stops
// updating is abandoned after ProvisioningStallTimeout with cause
// provisioning_stalled in both the log and abort reason, and its process group
// is stopped and reaped.
func TestLaunchSessionShimStalledProvisioningAbandonsAndReaps(t *testing.T) {
	withShortShimDiscoveryGrace(t, 2, 5*time.Millisecond)
	f := newShimSpawnFixture(t)
	f.daemon.opts.SessionShim.LaunchTimeout = 100 * time.Millisecond
	f.daemon.opts.SessionShim.ProvisioningStallTimeout = 200 * time.Millisecond
	f.daemon.spawner.opts.BaseEnv[envDaemonShimHelperProvisionStallMS] = "60000"
	process := f.captureLaunchProcess(t)

	buf, restore := captureSlog(t)
	defer restore()

	spec := f.interactiveSpec("stalled-provisioning")
	handle, err := f.daemon.spawner.AcceptWork(spec)
	if err == nil {
		t.Fatalf("AcceptWork succeeded (%+v) for a stalled provisioning worker", handle)
	}
	if !strings.Contains(err.Error(), "provisioning_stalled") {
		t.Fatalf("abort reason %q does not carry cause provisioning_stalled", err.Error())
	}
	if !strings.Contains(string(buf.snapshot()), "provisioning_stalled") {
		t.Fatalf("daemon logs do not carry cause provisioning_stalled:\n%s", buf.snapshot())
	}
	launched := process.identity()
	if launched.PID <= 0 {
		t.Fatal("no launched process identity captured")
	}
	if alive, aliveErr := launched.Alive(); alive || aliveErr != nil {
		t.Fatalf("stalled provisioning worker %s is still alive after abandon (err=%v)", launched, aliveErr)
	}
	assertShimChildReaped(t, launched.PID)
}

// TestRestartScanIgnoresProvisionalProvisioningRecord verifies A-6: a
// provisional provisioning sidecar left on disk in the session-shim registry is
// never adopted, quarantined, or tombstoned by a daemon restart adoption scan.
func TestRestartScanIgnoresProvisionalProvisioningRecord(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	reg, err := sessionshim.NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := sessionshim.Identity{OrgID: "org-restart", SessionID: "sess-provisional"}
	proc := sessionshim.ProcessIdentity{PID: 99999, StartedAt: 12345}
	if err := reg.PutProvisioningProgress(sessionshim.NewProvisioningProgress(
		id, 1, proc, sessionshim.ProvisioningPhaseClone, time.Now(),
	)); err != nil {
		t.Fatalf("PutProvisioningProgress: %v", err)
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

	d.shims.mu.RLock()
	adoptedCount := len(d.shims.adopted)
	quarantinedCount := len(d.shims.quarantined)
	tombstonedCount := len(d.shims.tombstoned)
	d.shims.mu.RUnlock()

	if adoptedCount != 0 || quarantinedCount != 0 || tombstonedCount != 0 {
		t.Fatalf("restart scan touched provisional record: adopted=%d quarantined=%d tombstoned=%d, want 0/0/0",
			adoptedCount, quarantinedCount, tombstonedCount)
	}
	if tombstones, err := reg.ScanTombstones(); err != nil || len(tombstones) != 0 {
		t.Fatalf("restart scan created tombstones=%+v (err=%v), want none", tombstones, err)
	}
}
