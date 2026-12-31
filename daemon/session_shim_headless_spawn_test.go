//go:build darwin || linux

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/daemon/seatbudget"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/runtime/workarea"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

const (
	envDaemonHeadlessShimHelper     = "DONMAI_TEST_DAEMON_HEADLESS_SHIM_HELPER"
	envDaemonHeadlessLauncherHelper = "DONMAI_TEST_DAEMON_HEADLESS_LAUNCHER_HELPER"
	envHeadlessHelperInfoPath       = "DONMAI_TEST_HEADLESS_INFO_PATH"
	envHeadlessHelperWorkareaParent = "DONMAI_TEST_HEADLESS_WORKAREA_PARENT"
	envHeadlessLauncherConfigPath   = "DONMAI_TEST_HEADLESS_LAUNCHER_CONFIG"
)

type headlessHelperInfo struct {
	PID  int `json:"pid"`
	PPID int `json:"ppid"`
	SID  int `json:"sid"`
}

func runDaemonHeadlessShimHelper() int {
	launch, err := sessionshim.LaunchFromEnv(os.Getenv)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "headless helper launch: %v\n", err)
		return 2
	}
	registry, err := sessionshim.NewRegistry(launch.RegistryDir)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "headless helper registry: %v\n", err)
		return 2
	}
	parentDir := os.Getenv(envHeadlessHelperWorkareaParent)
	layout, _, err := workarea.DiscoverLayout(parentDir, launch.Identity.SessionID, "")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "headless helper workarea: %v\n", err)
		return 2
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inProc := sessionshim.NewInProcessRunner(cancel)

	shim, err := sessionshim.StartHeadless(sessionshim.HeadlessOptions{
		Identity:     launch.Identity,
		Registry:     registry,
		Runner:       inProc,
		WorkareaPath: layout.Repository.String(),
		WorkareaRoot: layout.Root.String(),
		OutboxKey:    workarea.StandaloneOutboxKey(launch.Identity.SessionID, 1),
		OutboxState:  sessionshim.HeadlessOutboxPending,
		Orphan:       launch.Orphan,
		ProcessEpoch: launch.ProcessEpoch,
	})
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "headless helper start: %v\n", err)
		return 2
	}

	_, _ = fmt.Fprintln(os.Stdout, "headless-shim-stdout-marker")
	_, _ = fmt.Fprintln(os.Stderr, "headless-shim-stderr-marker")

	if infoPath := os.Getenv(envHeadlessHelperInfoPath); infoPath != "" {
		sid, _ := unix.Getsid(0)
		raw, _ := json.Marshal(headlessHelperInfo{
			PID:  os.Getpid(),
			PPID: os.Getppid(),
			SID:  sid,
		})
		_ = os.WriteFile(infoPath, raw, 0o600) //nolint:gosec // G703: test-only helper path from test harness
	}

	<-ctx.Done()
	shim.SetHeadlessOutbox(workarea.StandaloneOutboxKey(launch.Identity.SessionID, 1), sessionshim.HeadlessOutboxDelivered)
	inProc.Finish(sessionshim.RunnerExit{ExitCode: 0})
	timer := time.NewTimer(shim.FinalizeBound() + 2*time.Second)
	select {
	case <-shim.TerminalDone():
	case <-timer.C:
	}
	timer.Stop()
	_ = shim.Close()
	return 0
}

type headlessLauncherConfig struct {
	Dir       string `json:"dir"`
	Registry  string `json:"registry"`
	SessionID string `json:"sessionId"`
	InfoPath  string `json:"infoPath"`
	OutPath   string `json:"outPath"`
}

type headlessLauncherOutput struct {
	DaemonPID  int    `json:"daemonPid"`
	DaemonSID  int    `json:"daemonSid"`
	WorkerPID  int    `json:"workerPid"`
	Generation uint64 `json:"generation"`
}

func runDaemonHeadlessLauncherHelper() int {
	raw, err := os.ReadFile(os.Getenv(envHeadlessLauncherConfigPath)) //nolint:gosec // G703: test-only helper config path from test harness
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "launcher read config: %v\n", err)
		return 2
	}
	var cfg headlessLauncherConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "launcher parse config: %v\n", err)
		return 2
	}
	d := New(Options{
		SkipRegistration: true,
		SessionShim: SessionShimConfig{
			EnableAdoption:          true,
			EnableOwnership:         true,
			EnableHeadlessOwnership: true,
			OrgID:                   "test-org",
			RegistryDir:             cfg.Registry,
			LaunchTimeout:           testlimit.Hang,
			Orphan: sessionshim.OrphanPolicy{
				Deadline:          10 * testlimit.Hang,
				TerminationGrace:  2 * time.Second,
				PropagationMargin: 0,
			},
		},
	})
	d.shimScope = hermeticShimScope()
	d.spawner = NewWorkerSpawner(SpawnerOptions{
		Projects:              []ProjectConfig{{ID: "p1", Repository: "https://example.invalid/x/y"}},
		EnabledProjectIDs:     []string{"p1"},
		MaxConcurrentSessions: 2,
		WorkerCommand:         []string{os.Args[0], "-test.run", "TestMain"},
		WorktreeParentDir:     cfg.Dir,
		BaseEnv: map[string]string{
			envDaemonHeadlessShimHelper:     "1",
			envHeadlessHelperWorkareaParent: cfg.Dir,
			envHeadlessHelperInfoPath:       cfg.InfoPath,
			"GOMAXPROCS":                    "2",
		},
	})
	d.spawner.opts.ShimOwns = d.shimOwnsSession
	d.spawner.opts.ShimSpawn = d.launchSessionShim
	d.spawner.Resume()

	handle, err := d.spawner.AcceptWork(SessionSpec{
		SessionID:  cfg.SessionID,
		ProjectID:  "p1",
		Repository: "https://example.invalid/x/y",
	})
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "launcher accept: %v\n", err)
		return 2
	}
	entry, err := d.adoptedShimEntry("test-org", cfg.SessionID)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "launcher adopted entry: %v\n", err)
		return 2
	}
	sid, _ := unix.Getsid(0)
	out, _ := json.Marshal(headlessLauncherOutput{
		DaemonPID:  os.Getpid(),
		DaemonSID:  sid,
		WorkerPID:  handle.PID,
		Generation: uint64(entry.controller.Generation()),
	})
	_ = os.WriteFile(cfg.OutPath, out, 0o600)

	// Release controller connection without killing the shim, then exit so
	// the shim is reparented to PID 1 (or the host subreaper).
	d.ReleaseAdoptedSessionShims()
	return 0
}

// TestShimOwnsSessionHeadlessSelectionMatrix covers every axis of Requirement 2
// and AC1/AC3: switch off/on, mode, kill-scope availability, GOOS, EnableOwnership,
// pendingComposition, and the closed directOwnershipReason returned by
// shimOwnershipDecision.
func TestShimOwnsSessionHeadlessSelectionMatrix(t *testing.T) {
	t.Parallel()

	allModes := []string{interactiveRunMode, "", "headless", "interview", "batch", "autonomous"}

	cases := []struct {
		name                     string
		enableOwnership          bool
		enableHeadless           bool
		pendingComposition       bool
		scope                    shimScopeProbe
		wantInteractive          bool
		wantInteractiveReason    string
		wantNonInteractive       bool
		wantNonInteractiveReason string
	}{
		{
			name:                     "switch off darwin",
			enableOwnership:          true,
			enableHeadless:           false,
			scope:                    shimScopeProbe{goos: "darwin"},
			wantInteractive:          true,
			wantInteractiveReason:    "",
			wantNonInteractive:       false,
			wantNonInteractiveReason: afclient.DirectOwnershipReasonModeNotEligible,
		},
		{
			name:                     "switch off linux systemd available",
			enableOwnership:          true,
			enableHeadless:           false,
			scope:                    linuxSystemdShimScope(),
			wantInteractive:          true,
			wantInteractiveReason:    "",
			wantNonInteractive:       false,
			wantNonInteractiveReason: afclient.DirectOwnershipReasonModeNotEligible,
		},
		{
			name:                     "switch on darwin",
			enableOwnership:          true,
			enableHeadless:           true,
			scope:                    shimScopeProbe{goos: "darwin"},
			wantInteractive:          true,
			wantInteractiveReason:    "",
			wantNonInteractive:       true,
			wantNonInteractiveReason: "",
		},
		{
			name:                     "switch on linux systemd available",
			enableOwnership:          true,
			enableHeadless:           true,
			scope:                    linuxSystemdShimScope(),
			wantInteractive:          true,
			wantInteractiveReason:    "",
			wantNonInteractive:       true,
			wantNonInteractiveReason: "",
		},
		{
			name:                     "switch on linux placement none falls back to direct",
			enableOwnership:          true,
			enableHeadless:           true,
			scope:                    shimScopeProbe{goos: "linux", placement: func() seatbudget.Placement { return seatbudget.PlacementNone }},
			wantInteractive:          true,
			wantInteractiveReason:    "",
			wantNonInteractive:       false,
			wantNonInteractiveReason: afclient.DirectOwnershipReasonKillScopeUnavailable,
		},
		{
			name:                     "switch on linux cgroupfs only falls back to direct",
			enableOwnership:          true,
			enableHeadless:           true,
			scope:                    shimScopeProbe{goos: "linux", placement: func() seatbudget.Placement { return seatbudget.PlacementCgroupFS }},
			wantInteractive:          true,
			wantInteractiveReason:    "",
			wantNonInteractive:       false,
			wantNonInteractiveReason: afclient.DirectOwnershipReasonKillScopeUnavailable,
		},
		{
			name:            "switch on linux bus mismatch falls back to direct",
			enableOwnership: true,
			enableHeadless:  true,
			scope: shimScopeProbe{
				goos:        "linux",
				placement:   func() seatbudget.Placement { return seatbudget.PlacementSystemd },
				userScope:   func() bool { return true },
				ownBusClass: func() string { return "system" },
			},
			wantInteractive:          true,
			wantInteractiveReason:    "",
			wantNonInteractive:       false,
			wantNonInteractiveReason: afclient.DirectOwnershipReasonKillScopeUnavailable,
		},
		{
			name:                     "switch on unsupported os windows",
			enableOwnership:          true,
			enableHeadless:           true,
			scope:                    shimScopeProbe{goos: "windows"},
			wantInteractive:          true,
			wantInteractiveReason:    "",
			wantNonInteractive:       false,
			wantNonInteractiveReason: afclient.DirectOwnershipReasonKillScopeUnavailable,
		},
		{
			name:                     "switch on unsupported os freebsd",
			enableOwnership:          true,
			enableHeadless:           true,
			scope:                    shimScopeProbe{goos: "freebsd"},
			wantInteractive:          true,
			wantInteractiveReason:    "",
			wantNonInteractive:       false,
			wantNonInteractiveReason: afclient.DirectOwnershipReasonKillScopeUnavailable,
		},
		{
			name:                     "ownership off suppresses both",
			enableOwnership:          false,
			enableHeadless:           true,
			scope:                    shimScopeProbe{goos: "darwin"},
			wantInteractive:          false,
			wantInteractiveReason:    afclient.DirectOwnershipReasonOwnershipDisabled,
			wantNonInteractive:       false,
			wantNonInteractiveReason: afclient.DirectOwnershipReasonOwnershipDisabled,
		},
		{
			name:                     "pending composition suppresses both",
			enableOwnership:          true,
			enableHeadless:           true,
			pendingComposition:       true,
			scope:                    shimScopeProbe{goos: "darwin"},
			wantInteractive:          false,
			wantInteractiveReason:    afclient.DirectOwnershipReasonCompositionPending,
			wantNonInteractive:       false,
			wantNonInteractiveReason: afclient.DirectOwnershipReasonCompositionPending,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := New(Options{
				SkipRegistration: true,
				SessionShim: SessionShimConfig{
					EnableOwnership:         tc.enableOwnership,
					EnableHeadlessOwnership: tc.enableHeadless,
				},
			})
			d.shimScope = tc.scope
			if tc.pendingComposition {
				id := d.shimIdentity()
				cp := *id
				cp.pendingComposition = true
				d.shimIdentityRef.Store(&cp)
			}
			for _, mode := range allModes {
				wantOwned := tc.wantNonInteractive
				wantReason := tc.wantNonInteractiveReason
				if mode == interactiveRunMode {
					wantOwned = tc.wantInteractive
					wantReason = tc.wantInteractiveReason
				}
				spec := SessionSpec{SessionID: "s1", Mode: mode}
				gotOwned, gotReason := d.shimOwnershipDecision(spec)
				if gotOwned != wantOwned || gotReason != wantReason {
					t.Errorf("shimOwnershipDecision(mode=%q) = (%v, %q), want (%v, %q)",
						mode, gotOwned, gotReason, wantOwned, wantReason)
				}
				if got := d.shimOwnsSession(spec); got != wantOwned {
					t.Errorf("shimOwnsSession(mode=%q) = %v, want %v", mode, got, wantOwned)
				}
			}
		})
	}
}

// TestHeadlessSwitchOnWithoutKillScopeFallsBackToDirectLaunch verifies AC3:
// with the switch on but no usable kill scope (systemd unavailable or
// unsupported OS), the seat launches direct-owned rather than failing.
func TestHeadlessSwitchOnWithoutKillScopeFallsBackToDirectLaunch(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		scope shimScopeProbe
	}{
		{
			name:  "linux without systemd scope",
			scope: shimScopeProbe{goos: "linux", placement: func() seatbudget.Placement { return seatbudget.PlacementNone }},
		},
		{
			name:  "unsupported os",
			scope: shimScopeProbe{goos: "freebsd"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			d := New(Options{
				SkipRegistration: true,
				SessionShim: SessionShimConfig{
					EnableAdoption:          true,
					EnableOwnership:         true,
					EnableHeadlessOwnership: true,
					OrgID:                   "test-org",
					RegistryDir:             filepath.Join(dir, "registry"),
				},
			})
			d.shimScope = tc.scope
			d.spawner = NewWorkerSpawner(SpawnerOptions{
				Projects:              []ProjectConfig{{ID: "p1", Repository: "https://example.invalid/x/y"}},
				EnabledProjectIDs:     []string{"p1"},
				MaxConcurrentSessions: 2,
				WorkerCommand:         []string{"/bin/sleep", "600"},
				WorktreeParentDir:     dir,
			})
			d.spawner.opts.ShimOwns = d.shimOwnsSession
			d.spawner.opts.ShimOwnershipDecision = d.shimOwnershipDecision
			d.spawner.opts.ShimSpawn = d.launchSessionShim
			d.spawner.Resume()
			t.Cleanup(func() { _ = d.spawner.StopSession("sess-direct") })

			handle, err := d.spawner.AcceptWork(SessionSpec{
				SessionID:  "sess-direct",
				ProjectID:  "p1",
				Repository: "https://example.invalid/x/y",
			})
			if err != nil {
				t.Fatalf("AcceptWork failed instead of falling back to direct: %v", err)
			}
			if handle == nil || handle.SessionID != "sess-direct" {
				t.Fatalf("handle = %+v, want sess-direct", handle)
			}
			if handle.Ownership != afclient.SessionOwnershipDirect || handle.DirectOwnershipReason != afclient.DirectOwnershipReasonKillScopeUnavailable {
				t.Fatalf("handle ownership/reason = (%q, %q), want (%q, %q)",
					handle.Ownership, handle.DirectOwnershipReason,
					afclient.SessionOwnershipDirect, afclient.DirectOwnershipReasonKillScopeUnavailable)
			}
			if got, _ := d.spawner.ActiveSessionCounts(); got != 1 {
				t.Fatalf("ActiveSessionCounts() = %d, want 1 (direct-owned)", got)
			}
			if got := d.SessionShimOccupancy(); got != 0 {
				t.Fatalf("SessionShimOccupancy() = %d, want 0 (not shim-owned)", got)
			}
		})
	}
}

// TestHeadlessShimLaunchDetachedRecordAndSpawnerCount verifies AC2, Req 4, Req 5:
// a headless seat with the switch on launches detached (distinct session id,
// reparented to PID 1 / subreaper once the launching daemon exits), publishes
// a discovery record with workload == headless and protocol range [6,6], stays
// absent from WorkerSpawner.ActiveSessionCounts(), writes output only to the
// per-session log file, and can be adopted by a replacement daemon.
func TestHeadlessShimLaunchDetachedRecordAndSpawnerCount(t *testing.T) {
	t.Parallel()

	dir, err := os.MkdirTemp("/tmp", "dhl")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	registryDir := filepath.Join(dir, "registry")
	infoPath := filepath.Join(dir, "worker-info.json")
	outPath := filepath.Join(dir, "launcher-out.json")
	cfgPath := filepath.Join(dir, "launcher-cfg.json")
	sessionID := "sess-headless-live"

	rawCfg, err := json.Marshal(headlessLauncherConfig{
		Dir:       dir,
		Registry:  registryDir,
		SessionID: sessionID,
		InfoPath:  infoPath,
		OutPath:   outPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, rawCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. In-process daemon launch: verify ActiveSessionCounts() == 0, record
	// workload == headless, range [6,6], session id != daemon sid, and log file.
	d := New(Options{
		SkipRegistration: true,
		SessionShim: SessionShimConfig{
			EnableAdoption:          true,
			EnableOwnership:         true,
			EnableHeadlessOwnership: true,
			OrgID:                   "test-org",
			RegistryDir:             registryDir,
			LaunchTimeout:           testlimit.Hang,
			Orphan: sessionshim.OrphanPolicy{
				Deadline:          10 * testlimit.Hang,
				TerminationGrace:  2 * time.Second,
				PropagationMargin: 0,
			},
		},
	})
	d.shimScope = hermeticShimScope()
	d.spawner = NewWorkerSpawner(SpawnerOptions{
		Projects:              []ProjectConfig{{ID: "p1", Repository: "https://example.invalid/x/y"}},
		EnabledProjectIDs:     []string{"p1"},
		MaxConcurrentSessions: 2,
		WorkerCommand:         []string{os.Args[0], "-test.run", "TestMain"},
		WorktreeParentDir:     dir,
		BaseEnv: map[string]string{
			envDaemonHeadlessShimHelper:     "1",
			envHeadlessHelperWorkareaParent: dir,
			envHeadlessHelperInfoPath:       infoPath,
			"GOMAXPROCS":                    "2",
		},
	})
	d.spawner.opts.ShimOwns = d.shimOwnsSession
	d.spawner.opts.ShimSpawn = d.launchSessionShim
	d.spawner.Resume()

	spec := SessionSpec{
		SessionID:  "sess-inproc-check",
		ProjectID:  "p1",
		Repository: "https://example.invalid/x/y",
	}
	handle, err := d.spawner.AcceptWork(spec)
	if err != nil {
		t.Fatalf("AcceptWork headless: %v", err)
	}
	t.Cleanup(func() {
		_ = d.StopAdoptedSessionShim("test-org", spec.SessionID, shimwire.StopPolicy)
		d.ReleaseAdoptedSessionShims()
	})
	if handle == nil || handle.PID <= 0 {
		t.Fatalf("handle = %+v, want running headless shim handle", handle)
	}
	if got, _ := d.spawner.ActiveSessionCounts(); got != 0 {
		t.Fatalf("WorkerSpawner.ActiveSessionCounts() = %d, want 0 for shim-owned headless seat", got)
	}
	if got := d.SessionShimOccupancy(); got != 1 {
		t.Fatalf("SessionShimOccupancy() = %d, want 1", got)
	}

	registry, err := sessionshim.NewRegistry(registryDir)
	if err != nil {
		t.Fatal(err)
	}
	id := sessionshim.Identity{OrgID: "test-org", SessionID: spec.SessionID}
	rec, err := registry.Get(id)
	if err != nil {
		t.Fatalf("registry.Get: %v", err)
	}
	if rec.Workload != sessionshim.WorkloadHeadless {
		t.Fatalf("record workload = %q, want %q", rec.Workload, sessionshim.WorkloadHeadless)
	}
	if rec.ProtocolMin != shimwire.HeadlessMin || rec.ProtocolMax != shimwire.HeadlessMax {
		t.Fatalf("record protocol range = [%d,%d], want [%d,%d]",
			rec.ProtocolMin, rec.ProtocolMax, shimwire.HeadlessMin, shimwire.HeadlessMax)
	}

	rawInfo, err := os.ReadFile(infoPath)
	if err != nil {
		t.Fatalf("read worker info: %v", err)
	}
	var info headlessHelperInfo
	if err := json.Unmarshal(rawInfo, &info); err != nil {
		t.Fatal(err)
	}
	daemonSID, err := unix.Getsid(0)
	if err != nil {
		t.Fatalf("Getsid(daemon): %v", err)
	}
	if info.SID == daemonSID || info.SID != info.PID {
		t.Fatalf("worker sid=%d pid=%d daemon sid=%d; want worker in its own session", info.SID, info.PID, daemonSID)
	}

	// Verify stdout and stderr went to the per-session log file.
	logPath := shimChildLogPath(registryDir, id)
	logRaw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read shim child log %s: %v", logPath, err)
	}
	if !strings.Contains(string(logRaw), "headless-shim-stdout-marker") ||
		!strings.Contains(string(logRaw), "headless-shim-stderr-marker") {
		t.Fatalf("shim child log missing expected markers:\n%s", logRaw)
	}

	// Stop the first check session cleanly before the reparenting check.
	if err := d.StopAdoptedSessionShim("test-org", spec.SessionID, shimwire.StopPolicy); err != nil {
		t.Fatalf("StopAdoptedSessionShim: %v", err)
	}
	waitFor(t, testlimit.Hang, "first headless session ended", func() bool {
		return d.SessionShimOccupancy() == 0
	})

	// 2. Launch from a separate daemon helper process that releases and exits,
	// proving the surviving headless shim is reparented to PID 1 (or subreaper)
	// and adopted by a replacement daemon at generation 2.
	_ = os.Remove(infoPath)
	//nolint:gosec // G204: re-execing this test binary in launcher helper mode
	launcher := exec.Command(os.Args[0], "-test.run", "TestMain")
	launcher.Env = append(os.Environ(),
		envDaemonHeadlessLauncherHelper+"=1",
		envHeadlessLauncherConfigPath+"="+cfgPath,
		"GOMAXPROCS=2",
	)
	if out, err := launcher.CombinedOutput(); err != nil {
		t.Fatalf("launcher helper failed: %v\n%s", err, out)
	}
	rawOut, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read launcher output: %v", err)
	}
	var lout headlessLauncherOutput
	if err := json.Unmarshal(rawOut, &lout); err != nil {
		t.Fatal(err)
	}
	if lout.Generation != 1 {
		t.Fatalf("initial controller generation = %d, want 1", lout.Generation)
	}

	// The launching daemon exited; verify the surviving worker's PPID is no
	// longer the exited daemon (reparented to PID 1 or the host's subreaper).
	ppid := readProcessPPID(t, lout.WorkerPID)
	if ppid == lout.DaemonPID || ppid == os.Getpid() {
		t.Fatalf("surviving worker pid=%d has ppid=%d (exited daemon=%d, test=%d); want reparented to PID 1 or subreaper",
			lout.WorkerPID, ppid, lout.DaemonPID, os.Getpid())
	}

	replacement := New(Options{
		SkipRegistration: true,
		SessionShim: SessionShimConfig{
			EnableAdoption:          true,
			EnableOwnership:         true,
			EnableHeadlessOwnership: true,
			OrgID:                   "test-org",
			RegistryDir:             registryDir,
			Orphan: sessionshim.OrphanPolicy{
				Deadline:          10 * testlimit.Hang,
				TerminationGrace:  2 * time.Second,
				PropagationMargin: 0,
			},
		},
	})
	replacement.shimScope = hermeticShimScope()
	if err := replacement.adoptSessionShims(context.Background()); err != nil {
		t.Fatalf("replacement adoptSessionShims: %v", err)
	}
	t.Cleanup(func() {
		_ = replacement.StopAdoptedSessionShim("test-org", sessionID, shimwire.StopPolicy)
		replacement.ReleaseAdoptedSessionShims()
	})

	adopted, err := replacement.adoptedShimEntry("test-org", sessionID)
	if err != nil {
		t.Fatalf("replacement did not adopt surviving headless shim: %v", err)
	}
	if adopted.controller.Workload() != sessionshim.WorkloadHeadless {
		t.Fatalf("adopted workload = %q, want headless", adopted.controller.Workload())
	}
	if adopted.controller.Generation() != 2 {
		t.Fatalf("adopted generation = %d, want 2", adopted.controller.Generation())
	}
	if adopted.controller.HarnessIdentity().PID != lout.WorkerPID {
		t.Fatalf("adopted worker pid = %d, want %d", adopted.controller.HarnessIdentity().PID, lout.WorkerPID)
	}
	if err := replacement.StopAdoptedSessionShim("test-org", sessionID, shimwire.StopPolicy); err != nil {
		t.Fatalf("stop adopted headless shim: %v", err)
	}
	waitFor(t, testlimit.Hang, "adopted headless session cleaned up", func() bool {
		return replacement.SessionShimOccupancy() == 0
	})
}

func readProcessPPID(t *testing.T, pid int) int {
	t.Helper()
	//nolint:gosec // G204: fixed ps command querying numeric pid
	out, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		t.Fatalf("ps ppid for %d: %v", pid, err)
	}
	ppid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("parse ppid %q: %v", string(out), err)
	}
	return ppid
}

// TestDaemonConfigFileSessionShimHeadlessSwitchDefaultsOffAndRoundTrips verifies
// Requirement 1 and Requirement 6: the config file exposes the switch, its zero
// value keeps headless ownership off, and enabling it in daemon.yaml reaches
// the running daemon.
func TestDaemonConfigFileSessionShimHeadlessSwitchDefaultsOffAndRoundTrips(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "daemon.yaml")

	cfg := DefaultConfig()
	if cfg.SessionShim.EnableHeadlessOwnership || cfg.SessionShim.EnableOwnership || cfg.SessionShim.EnableAdoption {
		t.Fatalf("DefaultConfig().SessionShim = %+v, want all false", cfg.SessionShim)
	}
	cfg.Orchestrator.URL = "http://127.0.0.1:1"
	cfg.SessionShim = SessionShimFileConfig{
		EnableAdoption:          true,
		EnableOwnership:         true,
		EnableHeadlessOwnership: true,
	}
	if err := WriteConfig(cfgPath, cfg); err != nil {
		t.Fatalf("WriteConfig: %v", err)
	}
	loaded, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !loaded.SessionShim.EnableAdoption || !loaded.SessionShim.EnableOwnership || !loaded.SessionShim.EnableHeadlessOwnership {
		t.Fatalf("loaded SessionShim = %+v, want all true", loaded.SessionShim)
	}

	d := New(Options{
		ConfigPath:       cfgPath,
		JWTPath:          filepath.Join(dir, "daemon.jwt"),
		SkipWizard:       true,
		SkipRegistration: true,
		SessionShim:      SessionShimConfig{RegistryDir: filepath.Join(dir, "shims")},
	})
	d.shimScope = shimScopeProbe{goos: "darwin"}
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("daemon Start: %v", err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })

	if !d.SessionShimHeadlessOwnershipEnabled() {
		t.Fatal("SessionShimHeadlessOwnershipEnabled() = false after loading daemon.yaml with enableHeadlessOwnership: true")
	}
	if !d.SessionShimOwnsSession(SessionSpec{SessionID: "s-headless"}) {
		t.Fatal("SessionShimOwnsSession(headless) = false on darwin with daemon.yaml switches enabled")
	}
}
