package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

// manualUpdateClock is a controllable updateClock: After returns a channel
// the test fires on demand, so scheduled ticks run deterministically
// through production Start/Stop.
type manualUpdateClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []chan time.Time
}

func newManualUpdateClock(now time.Time) *manualUpdateClock {
	return &manualUpdateClock{now: now}
}

func (m *manualUpdateClock) Now() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.now
}

func (m *manualUpdateClock) After(_ time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	m.mu.Lock()
	m.waiters = append(m.waiters, ch)
	m.mu.Unlock()
	return ch
}

func (m *manualUpdateClock) waiterCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.waiters)
}

// fire delivers the current time to every registered waiter exactly once.
func (m *manualUpdateClock) fire() {
	m.mu.Lock()
	waiters := m.waiters
	m.waiters = nil
	now := m.now
	m.mu.Unlock()
	for _, w := range waiters {
		w <- now
	}
}

func waitForUpdateCondition(t *testing.T, timeout time.Duration, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting: %s", msg)
}

// updateProbeServer serves a fixed manifest/binary/bundle triple while
// counting hits per artifact kind, so tests observe exactly which update
// stages a tick or Update reached.
type updateProbeServer struct {
	srv          *httptest.Server
	manifestHits atomic.Int32
	binaryHits   atomic.Int32
	sigHits      atomic.Int32
	otherHits    atomic.Int32
}

func newUpdateProbeServer(t *testing.T, version string, binary []byte, bundle string) *updateProbeServer {
	t.Helper()
	p := &updateProbeServer{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/latest.json"):
			p.manifestHits.Add(1)
			_ = json.NewEncoder(w).Encode(VersionManifest{Version: version, SHA256: hexSHA256(binary)})
		case strings.HasSuffix(r.URL.Path, ".sigstore"):
			p.sigHits.Add(1)
			_, _ = w.Write([]byte(bundle))
		case strings.HasSuffix(r.URL.Path, "latest.json"):
			p.otherHits.Add(1)
			http.Error(w, "unexpected manifest path", http.StatusNotFound)
		default:
			p.binaryHits.Add(1)
			_, _ = w.Write(binary)
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func writeAutoUpdateDaemonConfig(t *testing.T, schedule, cdnBase string, signers bool) string {
	t.Helper()
	return writeAutoUpdateDaemonConfigScheduled(t, schedule, cdnBase, true, signers)
}

func writeAutoUpdateDaemonConfigScheduled(t *testing.T, schedule, cdnBase string, scheduled, signers bool) string {
	t.Helper()
	dir := t.TempDir()
	signerBlock := ""
	if signers {
		signerBlock = `  signers:
    - san: releases@example.com
      issuer: https://issuer.example
`
	}
	scheduledYAML := "false"
	if scheduled {
		scheduledYAML = "true"
	}
	body := fmt.Sprintf(`apiVersion: donmai.dev/v1
kind: LocalDaemon
machine:
  id: scheduler-fixture
capacity:
  maxConcurrentSessions: 1
  maxVCpuPerSession: 1
  maxMemoryMbPerSession: 1024
  reservedForSystem:
    vCpu: 1
    memoryMb: 1024
orchestrator:
  url: https://platform.example.com
autoUpdate:
  channel: stable
  schedule: %s
  drainTimeoutSeconds: 1
  scheduled: %s
  cdnBase: %s
%s`, schedule, scheduledYAML, cdnBase, signerBlock)
	path := filepath.Join(dir, "daemon.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAutoUpdateCDNBase_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.yaml")
	body := []byte(`apiVersion: donmai.dev/v1
kind: LocalDaemon
machine:
  id: test-machine
capacity:
  maxConcurrentSessions: 1
  maxVCpuPerSession: 1
  maxMemoryMbPerSession: 1024
  reservedForSystem:
    vCpu: 1
    memoryMb: 1024
orchestrator:
  url: https://platform.example.com
autoUpdate:
  channel: stable
  schedule: nightly
  drainTimeoutSeconds: 600
  scheduled: true
  cdnBase: https://updates.example.com/cdn
  signers:
    - san: releases@example.com
      issuer: https://issuer.example
`)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got := cfg.AutoUpdate.CDNBase; got != "https://updates.example.com/cdn" {
		t.Fatalf("CDNBase = %q, want the configured origin", got)
	}
	if !cfg.AutoUpdate.Scheduled {
		t.Fatal("Scheduled = false, want true (opt-in round-trips)")
	}
	if err := WriteConfig(path, cfg); err != nil {
		t.Fatalf("WriteConfig: %v", err)
	}
	reloaded, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.AutoUpdate.CDNBase != "https://updates.example.com/cdn" {
		t.Fatalf("round-trip CDNBase = %q", reloaded.AutoUpdate.CDNBase)
	}
	if !reloaded.AutoUpdate.Scheduled {
		t.Fatal("round-trip Scheduled = false, want true")
	}
}

func TestAutoUpdateCDNBase_Validation(t *testing.T) {
	cases := []struct {
		name    string
		cdnBase string
		wantErr bool
	}{
		{"empty stays inert", "", false},
		{"https ok", "https://updates.example.com", false},
		{"http ok", "http://127.0.0.1:9", false},
		{"ftp rejected", "ftp://updates.example.com", true},
		{"missing scheme rejected", "updates.example.com", true},
		{"missing host rejected", "https://", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &Config{
				Machine:      MachineConfig{ID: "m"},
				Orchestrator: OrchestratorConfig{URL: "https://platform.example.com"},
				AutoUpdate:   AutoUpdateConfig{Channel: ChannelStable, Schedule: ScheduleNightly, Scheduled: true, CDNBase: c.cdnBase},
			}
			err := validateConfig(cfg)
			if c.wantErr && err == nil {
				t.Fatalf("validateConfig(%q) = nil, want rejection", c.cdnBase)
			}
			if !c.wantErr && err != nil {
				t.Fatalf("validateConfig(%q) = %v, want acceptance", c.cdnBase, err)
			}
		})
	}
}

func TestEffectiveUpdateCDNBase_LinkTimeOverride(t *testing.T) {
	// The compiled default is empty in this repo, so an unconfigured host
	// stays inert. A downstream build sets it at link time:
	// go build -ldflags "-X github.com/RenseiAI/donmai/daemon.UpdateCDNBase=<origin>"
	orig := UpdateCDNBase
	t.Cleanup(func() { UpdateCDNBase = orig })
	UpdateCDNBase = ""
	if got := effectiveUpdateCDNBase(AutoUpdateConfig{}); got != "" {
		t.Fatalf("effective with empty default = %q, want empty (inert)", got)
	}
	UpdateCDNBase = "https://compiled.example.com"
	if got := effectiveUpdateCDNBase(AutoUpdateConfig{}); got != "https://compiled.example.com" {
		t.Fatalf("effective with compiled default = %q, want the link-time origin", got)
	}
	cfg := AutoUpdateConfig{CDNBase: "https://operator.example.com"}
	if got := effectiveUpdateCDNBase(cfg); got != "https://operator.example.com" {
		t.Fatalf("explicit cdnBase = %q, want operator precedence over the link-time default", got)
	}
	u := NewUpdater(UpdaterOptions{CurrentVersion: "0.1.0", Config: AutoUpdateConfig{Channel: ChannelStable}})
	wantPrefix := "https://compiled.example.com/stable/latest.json"
	if got := u.BuildManifestURL(ChannelStable); got != wantPrefix {
		t.Fatalf("NewUpdater manifest URL = %q, want %q (link-time default reached the updater)", got, wantPrefix)
	}
}

func TestAutoUpdateSchedulerWanted(t *testing.T) {
	withOrigin := "https://updates.example.com"
	signed := []UpdateSigner{{SAN: "releases@example.com", Issuer: "https://issuer.example"}}
	cases := []struct {
		name      string
		schedule  UpdateSchedule
		scheduled bool
		cdnBase   string
		signers   []UpdateSigner
		want      bool
	}{
		{"nightly opted-in", ScheduleNightly, true, withOrigin, signed, true},
		{"on-release opted-in", ScheduleOnRelease, true, withOrigin, signed, true},
		{"scheduled off stays inert", ScheduleNightly, false, withOrigin, signed, false},
		{"scheduled off with on-release stays inert", ScheduleOnRelease, false, withOrigin, signed, false},
		{"manual never schedules", ScheduleManual, true, withOrigin, signed, false},
		{"empty schedule never schedules", "", true, withOrigin, signed, false},
		{"missing origin stays inert", ScheduleNightly, true, "", signed, false},
		{"absent consent stays inert", ScheduleNightly, true, withOrigin, nil, false},
		{"unconfigured stays inert", "", false, "", nil, false},
		// A configured origin alone (as needed for consented push
		// upgrades) must never start background pulls: scheduled pull
		// is opt-in and off by default.
		{"origin alone without scheduled stays inert", ScheduleNightly, false, withOrigin, signed, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &Config{AutoUpdate: AutoUpdateConfig{
				Channel:   ChannelStable,
				Schedule:  c.schedule,
				Scheduled: c.scheduled,
				CDNBase:   c.cdnBase,
				Signers:   c.signers,
			}}
			if got := autoUpdateSchedulerWanted(cfg); got != c.want {
				t.Fatalf("wanted = %v, want %v", got, c.want)
			}
		})
	}
	if autoUpdateSchedulerWanted(nil) {
		t.Fatal("wanted(nil) = true, want false")
	}
}

func TestNextAutoUpdateDelay(t *testing.T) {
	loc := time.Local
	morning := time.Date(2026, 5, 4, 1, 0, 0, 0, loc)
	if got := nextAutoUpdateDelay(morning, ScheduleNightly); got != 2*time.Hour {
		t.Fatalf("nightly at 01:00 waits %v, want 2h to 03:00", got)
	}
	after := time.Date(2026, 5, 4, 4, 30, 0, 0, loc)
	want := 22*time.Hour + 30*time.Minute
	if got := nextAutoUpdateDelay(after, ScheduleNightly); got != want {
		t.Fatalf("nightly at 04:30 waits %v, want %v", got, want)
	}
	if got := nextAutoUpdateDelay(morning, ScheduleOnRelease); got != time.Hour {
		t.Fatalf("on-release waits %v, want 1h", got)
	}
	// Manual/empty fall back to the nightly cadence shape (positive and
	// bounded by 24h); the wanted predicate — not the delay — keeps them
	// inert, since the loop only exists for opted-in configs.
	if got := nextAutoUpdateDelay(morning, ScheduleManual); got <= 0 || got > 24*time.Hour {
		t.Fatalf("manual delay = %v, want a positive sub-24h delay", got)
	}
}

func startOptedInSchedulerDaemon(t *testing.T, schedule string, probe *updateProbeServer) (*Daemon, *manualUpdateClock) {
	t.Helper()
	cdnBase := ""
	if probe != nil {
		cdnBase = probe.srv.URL
	}
	path := writeAutoUpdateDaemonConfig(t, schedule, cdnBase, true)
	clock := newManualUpdateClock(time.Date(2026, 5, 4, 1, 0, 0, 0, time.Local))
	d := New(Options{
		ConfigPath:       path,
		JWTPath:          filepath.Join(t.TempDir(), "daemon.jwt"),
		SkipWizard:       true,
		SkipRegistration: true,
		Version:          "0.1.0",
		SpawnerOptions:   SpawnerOptions{WorkerCommand: []string{"/bin/false"}},
		SessionShim:      SessionShimConfig{RegistryDir: t.TempDir()},
	})
	d.autoUpdateClock = clock
	d.autoUpdateRunBound = testlimit.Hang
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		if err := d.Stop(ctx); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	return d, clock
}

func TestAutoUpdateScheduler_StartStop_OptedInRunsAtApprovedTick(t *testing.T) {
	for _, schedule := range []string{string(ScheduleNightly), string(ScheduleOnRelease)} {
		t.Run(schedule, func(t *testing.T) {
			probe := newUpdateProbeServer(t, "9.9.9", []byte("new-binary"), "not-a-bundle")
			d, clock := startOptedInSchedulerDaemon(t, schedule, probe)
			if d.autoUpdateScheduler == nil {
				t.Fatal("opted-in config started no scheduler through Start")
			}
			waitForUpdateCondition(t, testlimit.Hang, "scheduler tick wait", func() bool {
				return clock.waiterCount() > 0
			})
			clock.fire()
			// One tick: manifest pre-check plus Update's own re-check, then
			// the binary and bundle downloads on the way to fail-closed
			// verification.
			waitForUpdateCondition(t, testlimit.Hang, "manifest re-check", func() bool {
				return probe.manifestHits.Load() >= 2
			})
			waitForUpdateCondition(t, testlimit.Hang, "binary download", func() bool {
				return probe.binaryHits.Load() == 1
			})
			// The bundle download follows the binary download inside the
			// same attempt; poll rather than asserting once, since the
			// binary hit is already visible while the bundle fetch is
			// still in flight under suite load.
			waitForUpdateCondition(t, testlimit.Hang, "bundle download", func() bool {
				return probe.sigHits.Load() == 1
			})
			// The failed attempt leaves the daemon draining by contract:
			// failures never silently resume. Poll: the bundle hit above
			// lands when the server receives the request, before
			// verification finishes and the state transition publishes.
			waitForUpdateCondition(t, testlimit.Hang, "draining after failed scheduled update", func() bool {
				return d.State() == StateDraining
			})
		})
	}
}

func TestAutoUpdateScheduler_StartStop_InertWithoutOptIn(t *testing.T) {
	probe := newUpdateProbeServer(t, "9.9.9", []byte("new-binary"), "not-a-bundle")
	cases := []struct {
		name      string
		schedule  string
		scheduled bool
		cdnBase   bool
		signers   bool
	}{
		{"manual makes no calls", string(ScheduleManual), true, true, true},
		{"missing origin makes no calls", string(ScheduleNightly), true, false, true},
		{"absent consent makes no calls", string(ScheduleNightly), true, true, false},
		// A configured origin alone (push consent) never schedules:
		// scheduled pull is opt-in and off by default.
		{"scheduled off makes no calls", string(ScheduleNightly), false, true, true},
		{"scheduled off on-release makes no calls", string(ScheduleOnRelease), false, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cdnBase := ""
			if c.cdnBase {
				cdnBase = probe.srv.URL
			}
			path := writeAutoUpdateDaemonConfigScheduled(t, c.schedule, cdnBase, c.scheduled, c.signers)
			clock := newManualUpdateClock(time.Date(2026, 5, 4, 1, 0, 0, 0, time.Local))
			d := New(Options{
				ConfigPath:       path,
				JWTPath:          filepath.Join(t.TempDir(), "daemon.jwt"),
				SkipWizard:       true,
				SkipRegistration: true,
				Version:          "0.1.0",
				SpawnerOptions:   SpawnerOptions{WorkerCommand: []string{"/bin/false"}},
				SessionShim:      SessionShimConfig{RegistryDir: t.TempDir()},
			})
			d.autoUpdateClock = clock
			d.autoUpdateRunBound = testlimit.Hang
			if err := d.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
				defer cancel()
				if err := d.Stop(ctx); err != nil {
					t.Errorf("Stop: %v", err)
				}
			})
			if d.autoUpdateScheduler != nil {
				t.Fatalf("%s: scheduler started, want inert", c.name)
			}
			before := probe.manifestHits.Load() + probe.binaryHits.Load() + probe.sigHits.Load()
			time.Sleep(200 * time.Millisecond)
			if after := probe.manifestHits.Load() + probe.binaryHits.Load() + probe.sigHits.Load(); after != before {
				t.Fatalf("%s: probe hits moved %d -> %d, want zero scheduled calls", c.name, before, after)
			}
		})
	}
}

func TestAutoUpdateScheduler_OverlappingTicksInvokeOneAttempt(t *testing.T) {
	probe := newUpdateProbeServer(t, "9.9.9", []byte("new-binary"), "not-a-bundle")
	d := newRestartTestDaemon(t, nil)
	d.opts.Version = "0.1.0"
	d.config = &Config{AutoUpdate: AutoUpdateConfig{
		Channel: ChannelStable, Schedule: ScheduleNightly, Scheduled: true, DrainTimeoutSeconds: 1,
		CDNBase: probe.srv.URL,
		Signers: []UpdateSigner{
			{SAN: "releases@example.com", Issuer: "https://issuer.example"},
		},
	}}
	entered := make(chan struct{})
	release := make(chan struct{})
	var entries atomic.Int32
	d.runPreparedUpdate = func(context.Context, AutoUpdateConfig, string) (*UpdateResult, error) {
		entries.Add(1)
		close(entered)
		<-release
		return &UpdateResult{Updated: false, Version: "0.1.0", Reason: "test-hold"}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	s := &autoUpdateScheduler{
		daemon: d,
		clock:  systemUpdateClock{},
		ctx:    ctx,
		cancel: cancel,
		quit:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.attemptOnce() }()
	<-entered
	// The overlapping tick must return while the first attempt is held.
	secondDone := make(chan struct{})
	go func() { defer wg.Done(); s.attemptOnce(); close(secondDone) }()
	select {
	case <-secondDone:
	case <-time.After(testlimit.Hang):
		t.Fatal("overlapping tick did not return while the first attempt was held")
	}
	if got := entries.Load(); got != 1 {
		t.Fatalf("update entries = %d, want exactly 1 for overlapping ticks", got)
	}
	close(release)
	wg.Wait()
}

func TestAutoUpdateScheduler_StopBoundsNeverSettlingFetch(t *testing.T) {
	hanging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/latest.json") {
			<-r.Context().Done()
			return
		}
		http.Error(w, "unexpected", http.StatusNotFound)
	}))
	t.Cleanup(hanging.Close)
	// Drive the production lifecycle: Start owns the loop, Stop must
	// release it. Calling the private start/stop helpers here would pass
	// even if Daemon.Stop never tore the loop down, so this test pins
	// the public Stop hook instead.
	path := writeAutoUpdateDaemonConfig(t, string(ScheduleOnRelease), hanging.URL, true)
	clock := newManualUpdateClock(time.Now())
	d := New(Options{
		ConfigPath:       path,
		JWTPath:          filepath.Join(t.TempDir(), "daemon.jwt"),
		SkipWizard:       true,
		SkipRegistration: true,
		Version:          "0.1.0",
		SpawnerOptions:   SpawnerOptions{WorkerCommand: []string{"/bin/false"}},
		SessionShim:      SessionShimConfig{RegistryDir: t.TempDir()},
	})
	d.autoUpdateClock = clock
	d.autoUpdateRunBound = time.Second
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if d.autoUpdateScheduler == nil {
		t.Fatal("opted-in config started no scheduler through production Start")
	}
	waitForUpdateCondition(t, testlimit.Hang, "scheduler tick wait", func() bool {
		return clock.waiterCount() > 0
	})
	clock.fire()
	waitForUpdateCondition(t, testlimit.Hang, "attempt in flight", func() bool {
		s := d.autoUpdateScheduler
		return s != nil && s.inFlight.Load()
	})
	// The attempt bound is drain (1s from the fixture config) plus the
	// 1s injected run bound; production Stop must join well inside a
	// generous ceiling even though the manifest fetch never settles.
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	if err := d.Stop(ctx); err != nil {
		t.Fatalf("production Stop: %v", err)
	}
	if elapsed := time.Since(start); elapsed > testlimit.Hang {
		t.Fatalf("production Stop took %v with a never-settling fetch, want within the attempt bound", elapsed)
	}
	if d.autoUpdateScheduler != nil {
		t.Fatal("scheduler ownership not released by production Stop")
	}
}

func TestAutoUpdateScheduler_AttemptBoundedByTotalDeadline(t *testing.T) {
	hanging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/latest.json") {
			<-r.Context().Done()
			return
		}
		http.Error(w, "unexpected", http.StatusNotFound)
	}))
	t.Cleanup(hanging.Close)
	d := newRestartTestDaemon(t, nil)
	d.opts.Version = "0.1.0"
	d.config = &Config{AutoUpdate: AutoUpdateConfig{
		Channel: ChannelStable, Schedule: ScheduleOnRelease, Scheduled: true, DrainTimeoutSeconds: 1,
		CDNBase: hanging.URL,
		Signers: []UpdateSigner{
			{SAN: "releases@example.com", Issuer: "https://issuer.example"},
		},
	}}
	// The attempt context (drain 1s + run 1s = 2s) must bound the
	// never-settling manifest fetch even though the parent context stays
	// open: replacing the attempt timeout with a bare cancel leaves this
	// attempt hanging until the parent deadline.
	parent, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	s := &autoUpdateScheduler{daemon: d, clock: systemUpdateClock{}}
	s.ctx = parent
	d.autoUpdateRunBound = time.Second
	s.attemptOnce()
	if parent.Err() != nil {
		t.Fatal("attemptOnce held a never-settling fetch until the parent deadline, want within the drain+run bound")
	}
	// A pre-check failure never enters Update, so the machine never drains.
	if state := d.State(); state != StateRunning {
		t.Fatalf("state after pre-check failure = %q, want running (never drained)", state)
	}
}

func TestAutoUpdateScheduler_UpToDateReleaseNeverDrains(t *testing.T) {
	probe := newUpdateProbeServer(t, "0.1.0", []byte("current-binary"), "not-a-bundle")
	d := newRestartTestDaemon(t, nil)
	d.opts.Version = "0.1.0"
	d.config = &Config{AutoUpdate: AutoUpdateConfig{
		Channel: ChannelStable, Schedule: ScheduleNightly, Scheduled: true, DrainTimeoutSeconds: 1,
		CDNBase: probe.srv.URL,
		Signers: []UpdateSigner{
			{SAN: "releases@example.com", Issuer: "https://issuer.example"},
		},
	}}
	s := &autoUpdateScheduler{daemon: d, clock: systemUpdateClock{}}
	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	s.ctx = ctx
	s.attemptOnce()
	if state := d.State(); state != StateRunning {
		t.Fatalf("state after up-to-date tick = %q, want running (never drained)", state)
	}
	if got := probe.binaryHits.Load(); got != 0 {
		t.Fatalf("binary downloads = %d, want 0 for an unchanged release", got)
	}
	if got := probe.manifestHits.Load(); got != 1 {
		t.Fatalf("manifest checks = %d, want exactly the pre-check", got)
	}
}

func TestAutoUpdateScheduler_NewerReleaseReachesRealUpdateFailsClosed(t *testing.T) {
	probe := newUpdateProbeServer(t, "9.9.9", []byte("new-binary"), "not-a-bundle")
	d := newRestartTestDaemon(t, nil)
	d.opts.Version = "0.1.0"
	d.config = &Config{AutoUpdate: AutoUpdateConfig{
		Channel: ChannelStable, Schedule: ScheduleNightly, Scheduled: true, DrainTimeoutSeconds: 1,
		CDNBase: probe.srv.URL,
		Signers: []UpdateSigner{
			{SAN: "releases@example.com", Issuer: "https://issuer.example"},
		},
	}}
	s := &autoUpdateScheduler{daemon: d, clock: systemUpdateClock{}}
	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	s.ctx = ctx
	s.attemptOnce()
	// The tick entered the real Update path: manifest re-check plus binary
	// and bundle downloads, then fail-closed verification with no swap.
	if got := probe.manifestHits.Load(); got < 2 {
		t.Fatalf("manifest checks = %d, want pre-check plus Update re-check", got)
	}
	if got := probe.binaryHits.Load(); got != 1 {
		t.Fatalf("binary downloads = %d, want 1 (Update entered)", got)
	}
	if got := probe.sigHits.Load(); got != 1 {
		t.Fatalf("bundle downloads = %d, want 1", got)
	}
	// A reached-but-unverifiable update leaves the daemon draining: the
	// failure never silently resumes.
	if state := d.State(); state != StateDraining {
		t.Fatalf("state after failed scheduled update = %q, want draining", state)
	}
}

func TestAutoUpdateScheduler_PreflightRefusal(t *testing.T) {
	for _, tc := range []struct {
		name             string
		initial          State
		count            int
		otherRefusal     bool
		want             State
		wantAccepting    bool
		wantDrainMode    afclient.DrainMode
		wantRetryApplies bool
	}{
		{
			name:             "direct sessions enter direct_owned drain and retry",
			initial:          StateRunning,
			count:            2,
			want:             StateDraining,
			wantAccepting:    false,
			wantDrainMode:    afclient.DrainModeDirectOwned,
			wantRetryApplies: true,
		},
		{
			name:          "existing drain stays closed",
			initial:       StateDraining,
			count:         1,
			want:          StateDraining,
			wantAccepting: false,
			wantDrainMode: afclient.DrainModeAll,
		},
		{
			name:          "existing pause stays closed",
			initial:       StatePaused,
			count:         1,
			want:          StatePaused,
			wantAccepting: false,
			wantDrainMode: "",
		},
		{
			name:          "other refusal stays closed",
			initial:       StateRunning,
			otherRefusal:  true,
			want:          StateDraining,
			wantAccepting: false,
			wantDrainMode: afclient.DrainModeAll,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := newUpdateProbeServer(t, "9.9.9", []byte("new-binary"), "not-a-bundle")
			d := newRestartTestDaemon(t, nil)
			d.opts.Version = "0.1.0"
			d.config = &Config{AutoUpdate: AutoUpdateConfig{
				Channel: ChannelStable, Schedule: ScheduleNightly, Scheduled: true, DrainTimeoutSeconds: 1,
				CDNBase: probe.srv.URL,
				Signers: []UpdateSigner{{SAN: "releases@example.com", Issuer: "https://issuer.example"}},
			}}
			d.setState(tc.initial)
			if tc.initial != StateRunning {
				d.spawner.Pause()
			}
			for i := range tc.count {
				id := fmt.Sprintf("direct-%d", i)
				d.spawner.sessions[id] = &spawnedSession{
					handle: SessionHandle{SessionID: id, Ownership: afclient.SessionOwnershipDirect, DirectOwnershipReason: afclient.DirectOwnershipReasonModeNotEligible},
					spec:   SessionSpec{SessionID: id},
				}
			}
			if tc.otherRefusal {
				d.shims.restartID = func() (string, error) { return "", errors.New("entropy unavailable") }
			}
			ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
			defer cancel()
			s := &autoUpdateScheduler{daemon: d, clock: systemUpdateClock{}, ctx: ctx}
			d.autoUpdateScheduler = s
			logs, restore := captureSlog(t)
			defer restore()
			s.attemptOnce()
			if got := probe.manifestHits.Load(); got != 1 {
				t.Errorf("manifest checks = %d, want only the pre-check", got)
			}
			if got := probe.binaryHits.Load(); got != 0 {
				t.Errorf("binary downloads = %d, want 0 on refusal", got)
			}
			if got := d.State(); got != tc.want {
				t.Errorf("state after refusal = %q, want %q", got, tc.want)
			}
			if got := d.spawner.IsAccepting(); got != tc.wantAccepting {
				t.Errorf("accepting after refusal = %t, want %t", got, tc.wantAccepting)
			}
			if got := d.DrainMode(); got != tc.wantDrainMode {
				t.Errorf("drainMode after refusal = %q, want %q", got, tc.wantDrainMode)
			}
			checkStatus := func(wantCount int) {
				t.Helper()
				rec := httptest.NewRecorder()
				NewServer(d).httpd.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/daemon/status", nil))
				var status afclient.DaemonStatusResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &status); rec.Code != http.StatusOK || err != nil {
					t.Fatalf("status = %d, decode error = %v", rec.Code, err)
				}
				got := status.AutoUpdateDeferral
				if wantCount == 0 {
					if got != nil {
						t.Errorf("unexpected auto-update deferral: %+v", got)
					}
				} else if got == nil || got.Cause != "direct_owned_sessions" || got.DirectOwnedSessions != wantCount || got.Since == "" || len(got.BlockingSessions) != wantCount {
					t.Errorf("auto-update deferral = %+v, want direct_owned_sessions with count %d, since, and blockingSessions", got, wantCount)
				}
			}
			checkStatus(tc.count)
			if tc.count > 0 {
				for _, field := range []string{`"cause":"direct_owned_sessions"`, fmt.Sprintf(`"direct_owned_sessions":%d`, tc.count)} {
					if !strings.Contains(string(logs.snapshot()), field) {
						t.Errorf("scheduled refusal log missing %s", field)
					}
				}
			}
			if tc.wantRetryApplies {
				clear(d.spawner.sessions)
				s.attemptOnce()
				if got := probe.binaryHits.Load(); got != 1 {
					t.Errorf("binary downloads after sessions finish = %d, want 1 on next tick", got)
				}
				checkStatus(0)
			}
		})
	}
}

func TestAutoUpdateScheduler_RevokedConsentStopsScheduledRequests(t *testing.T) {
	// Drives the production opt-in path end to end: production Start owns
	// the loop, the production yaml-watcher callback adopts the revoked
	// config, and the next production tick (manual clock fired through
	// run) must make no further requests. Removing the adoption leaves
	// the old allowlist in memory and the next tick drains the host.
	revoke := []struct {
		name   string
		mutate func(*Config)
		desc   string
	}{
		{"cleared origin", func(c *Config) { c.AutoUpdate.CDNBase = "" }, "cleared origin"},
		{"scheduled off", func(c *Config) { c.AutoUpdate.Scheduled = false }, "scheduled off"},
		{"manual schedule", func(c *Config) { c.AutoUpdate.Schedule = ScheduleManual }, "manual schedule"},
		{"removed signers", func(c *Config) { c.AutoUpdate.Signers = nil }, "removed signers"},
	}
	for _, r := range revoke {
		t.Run(r.name, func(t *testing.T) {
			probe := newUpdateProbeServer(t, "9.9.9", []byte("new-binary"), "not-a-bundle")
			d, clock := startOptedInSchedulerDaemon(t, string(ScheduleNightly), probe)
			// First tick proves the loop is live: manifest traffic flows.
			waitForUpdateCondition(t, testlimit.Hang, "scheduler tick wait", func() bool {
				return clock.waiterCount() > 0
			})
			clock.fire()
			// Wait for the first attempt to settle before capturing the
			// baseline: a live tick performs the manifest pre-check (1)
			// plus Update's own re-check (1), then the binary and bundle
			// downloads on the way to fail-closed verification. Capturing
			// after only >=1 manifest races the second fetch under load:
			// it lands after the capture and is miscounted as a
			// post-revocation call. Poll for the full settled shape
			// (as the opted-in tick test does) before revoking.
			waitForUpdateCondition(t, testlimit.Hang, "first tick settled", func() bool {
				return probe.manifestHits.Load() >= 2 && probe.binaryHits.Load() == 1 && probe.sigHits.Load() == 1
			})
			waitForUpdateCondition(t, testlimit.Hang, "draining after first tick", func() bool {
				return d.State() == StateDraining
			})
			baseManifest, baseBinary, baseSig := probe.manifestHits.Load(), probe.binaryHits.Load(), probe.sigHits.Load()
			current := d.Config()
			if current == nil {
				t.Fatal("no config loaded")
			}
			revoked := *current
			if current.AutoUpdate.Signers != nil {
				signers := make([]UpdateSigner, len(current.AutoUpdate.Signers))
				copy(signers, current.AutoUpdate.Signers)
				revoked.AutoUpdate.Signers = signers
			}
			r.mutate(&revoked)
			d.onYamlChanged(&revoked)
			// Adoption is synchronous: the live config must reflect the
			// revocation immediately, without a restart.
			after := d.Config()
			if after == nil {
				t.Fatal("config missing after reload")
			}
			switch r.name {
			case "cleared origin":
				if got := after.AutoUpdate.CDNBase; got != "" {
					t.Fatalf("CDNBase after %s = %q, want empty", r.desc, got)
				}
			case "scheduled off":
				if after.AutoUpdate.Scheduled {
					t.Fatalf("Scheduled after %s = true, want false", r.desc)
				}
			case "manual schedule":
				if got := after.AutoUpdate.Schedule; got != ScheduleManual {
					t.Fatalf("Schedule after %s = %q, want manual", r.desc, got)
				}
			case "removed signers":
				if got := len(after.AutoUpdate.Signers); got != 0 {
					t.Fatalf("Signers after %s = %d, want 0", r.desc, got)
				}
			}
			// Revocation stops the loop promptly: no goroutine, no timer.
			if d.autoUpdateScheduler != nil {
				t.Fatalf("scheduler still running after %s, want stopped without restart", r.desc)
			}
			// Even driving the stale scheduler struct directly (the
			// strongest shadow: the exact tick body with the revoked
			// live config) must stay silent.
			stale := &autoUpdateScheduler{daemon: d, clock: systemUpdateClock{}}
			ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
			defer cancel()
			stale.ctx = ctx
			stale.attemptOnce()
			if got := probe.manifestHits.Load(); got != baseManifest {
				t.Fatalf("manifest requests after %s = %d, want %d (no scheduled calls)", r.desc, got, baseManifest)
			}
			if got := probe.binaryHits.Load(); got != baseBinary {
				t.Fatalf("binary requests after %s = %d, want %d", r.desc, got, baseBinary)
			}
			if got := probe.sigHits.Load(); got != baseSig {
				t.Fatalf("bundle requests after %s = %d, want %d", r.desc, got, baseSig)
			}
		})
	}
}

func TestAutoUpdateScheduler_SuccessfulSwapRequestsRestartOnce(t *testing.T) {
	// The scheduler owns completion of a successful swap: UpdateResult is
	// never discarded. The injected success below stands in for a real
	// signed-binary swap (fail-closed verification of a real swap is
	// pinned by the verifier and Update suites); the deciding logic under
	// test is the scheduler's handoff — latch applied, request exactly one
	// restart, and never re-apply the same release on the next tick.
	// Removing the handoff leaves the host draining on the old binary with
	// the next tick re-applying the same release.
	d := newRestartTestDaemon(t, nil)
	d.opts.Version = "0.1.0"
	probe := newUpdateProbeServer(t, "9.9.9", []byte("new-binary"), "not-a-bundle")
	d.config = &Config{AutoUpdate: AutoUpdateConfig{
		Channel: ChannelStable, Schedule: ScheduleNightly, Scheduled: true, DrainTimeoutSeconds: 1,
		CDNBase: probe.srv.URL,
		Signers: []UpdateSigner{
			{SAN: "releases@example.com", Issuer: "https://issuer.example"},
		},
	}}
	var restarts atomic.Int32
	d.autoUpdateRestartHook = func() { restarts.Add(1) }
	var updates atomic.Int32
	d.runPreparedUpdate = func(context.Context, AutoUpdateConfig, string) (*UpdateResult, error) {
		updates.Add(1)
		return &UpdateResult{Updated: true, Version: "9.9.9", Reason: "update-applied"}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	s := &autoUpdateScheduler{daemon: d, clock: systemUpdateClock{}}
	s.ctx = ctx
	s.attemptOnce()
	if got := restarts.Load(); got != 1 {
		t.Fatalf("restart requests after applied swap = %d, want exactly 1", got)
	}
	if got := updates.Load(); got != 1 {
		t.Fatalf("update entries = %d, want 1", got)
	}
	// A second tick must not re-enter Update for the same release: the
	// restart handoff owns completion and the old version still reports.
	s.attemptOnce()
	if got := updates.Load(); got != 1 {
		t.Fatalf("update entries after second tick = %d, want still 1 (no re-apply)", got)
	}
	if got := restarts.Load(); got != 1 {
		t.Fatalf("restart requests after second tick = %d, want still 1", got)
	}
}

func TestUpdate_ForwardsConfiguredOriginToProductionUpdater(t *testing.T) {
	probe := newUpdateProbeServer(t, "9.9.9", []byte("new-binary"), "not-a-bundle")
	d := newRestartTestDaemon(t, nil)
	d.opts.Version = "0.1.0"
	d.config = &Config{AutoUpdate: AutoUpdateConfig{
		Channel: ChannelStable, Schedule: ScheduleManual, Scheduled: true, DrainTimeoutSeconds: 1,
		CDNBase: probe.srv.URL,
		Signers: []UpdateSigner{
			{SAN: "releases@example.com", Issuer: "https://issuer.example"},
		},
	}}
	if _, err := d.Update(context.Background()); err != nil {
		t.Fatalf("Update: %v", err)
	}
	// Without origin forwarding the updater short-circuits to up-to-date
	// with zero requests; any manifest hit proves the configured origin
	// reached the production NewUpdater call.
	if got := probe.manifestHits.Load(); got == 0 {
		t.Fatal("manual update made zero manifest requests: configured origin never reached the updater")
	}
	if got := probe.binaryHits.Load(); got != 1 {
		t.Fatalf("binary downloads = %d, want 1 (full Update ran)", got)
	}
}

func TestAutoUpdateScheduler_DirectOwnedDrainConvergence(t *testing.T) {
	t.Parallel()

	newScheduledDaemon := func(t *testing.T, manifestVersion *atomic.Value, clk *manualUpdateClock) (*Daemon, *atomic.Int32, *atomic.Int32) {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/latest.json") {
				ver, _ := manifestVersion.Load().(string)
				_ = json.NewEncoder(w).Encode(VersionManifest{Version: ver, SHA256: hexSHA256([]byte("bin"))})
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(srv.Close)

		d := newRestartTestDaemon(t, nil)
		d.opts.Version = "0.1.0"
		d.autoUpdateClock = clk
		d.config = &Config{AutoUpdate: AutoUpdateConfig{
			Channel: ChannelStable, Schedule: ScheduleOnRelease, Scheduled: true, DrainTimeoutSeconds: 1,
			CDNBase: srv.URL,
			Signers: []UpdateSigner{{SAN: "releases@example.com", Issuer: "https://issuer.example"}},
		}}
		project := ProjectConfig{ID: "p", Repository: "github.com/a/b"}
		d.spawner.SetProjects([]ProjectConfig{project})
		d.spawner.opts.ShimOwnershipDecision = func(spec SessionSpec) (bool, string) {
			if spec.Mode == interactiveRunMode {
				return true, ""
			}
			return false, afclient.DirectOwnershipReasonModeNotEligible
		}
		d.spawner.opts.ShimSpawn = func(spec SessionSpec, _ ProjectConfig, _ []string) (*SessionHandle, error) {
			return &SessionHandle{SessionID: spec.SessionID, State: SessionRunning, Ownership: afclient.SessionOwnershipShim}, nil
		}
		var updates atomic.Int32
		var restarts atomic.Int32
		d.runPreparedUpdate = func(context.Context, AutoUpdateConfig, string) (*UpdateResult, error) {
			updates.Add(1)
			ver, _ := manifestVersion.Load().(string)
			return &UpdateResult{Updated: true, Version: ver, Reason: "applied"}, nil
		}
		d.autoUpdateRestartHook = func() { restarts.Add(1) }
		d.spawner.mu.Lock()
		d.spawner.sessions["long-direct"] = &spawnedSession{
			handle: SessionHandle{
				SessionID:             "long-direct",
				State:                 SessionRunning,
				Ownership:             afclient.SessionOwnershipDirect,
				DirectOwnershipReason: afclient.DirectOwnershipReasonModeNotEligible,
			},
			spec: SessionSpec{SessionID: "long-direct", Mode: ""},
		}
		d.spawner.mu.Unlock()
		d.startAutoUpdateScheduler()
		t.Cleanup(d.stopAutoUpdateScheduler)
		waitForUpdateCondition(t, testlimit.Hang, "scheduler waiting for first tick", func() bool {
			return clk.waiterCount() > 0
		})
		return d, &updates, &restarts
	}

	t.Run("holds direct_owned drain and applies when residual session ends", func(t *testing.T) {
		t.Parallel()
		t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
		clk := newManualUpdateClock(t0)
		var ver atomic.Value
		ver.Store("9.9.9")
		d, updates, restarts := newScheduledDaemon(t, &ver, clk)

		// Tick 1: deferred by long-direct -> enters direct_owned drain with since & blockingSessions.
		clk.fire()
		waitForUpdateCondition(t, testlimit.Hang, "scheduler enters direct_owned drain", func() bool {
			return d.State() == StateDraining && d.DrainMode() == afclient.DrainModeDirectOwned && d.autoUpdateDeferral() != nil
		})
		firstDef := d.autoUpdateDeferral()
		if firstDef.Since != t0.Format(time.RFC3339) {
			t.Fatalf("deferral.Since = %q, want %q", firstDef.Since, t0.Format(time.RFC3339))
		}
		if firstDef.DirectOwnedSessions != 1 || len(firstDef.BlockingSessions) != 1 || firstDef.BlockingSessions[0].SessionID != "long-direct" {
			t.Fatalf("deferral = %+v, want 1 blocking session long-direct", firstDef)
		}

		// While waiting: new shim work is admitted, new direct work is refused.
		if _, err := d.AcceptWork(SessionSpec{SessionID: "new-shim", Repository: "github.com/a/b", Mode: interactiveRunMode}); err != nil {
			t.Fatalf("AcceptWork(shim) during scheduled direct_owned drain: %v", err)
		}
		if _, err := d.AcceptWork(SessionSpec{SessionID: "new-direct", Repository: "github.com/a/b"}); !errors.Is(err, ErrDirectOwnedDrainAdmissionRefused) {
			t.Fatalf("AcceptWork(direct) during scheduled direct_owned drain = %v, want ErrDirectOwnedDrainAdmissionRefused", err)
		}

		// Tick 2 at a later time while still blocked preserves the original Since.
		clk.mu.Lock()
		clk.now = t0.Add(time.Hour)
		clk.mu.Unlock()
		waitForUpdateCondition(t, testlimit.Hang, "scheduler waiting for tick 2", func() bool {
			return clk.waiterCount() > 0
		})
		clk.fire()
		waitForUpdateCondition(t, testlimit.Hang, "scheduler waiting after tick 2", func() bool {
			return clk.waiterCount() > 0
		})
		if got := d.autoUpdateDeferral(); got == nil || got.Since != t0.Format(time.RFC3339) {
			t.Fatalf("deferral.Since after tick 2 = %+v, want preserved %q", got, t0.Format(time.RFC3339))
		}
		if updates.Load() != 0 {
			t.Fatalf("updates while direct session running = %d, want 0", updates.Load())
		}

		// Direct session finishes -> scheduler applies automatically without waiting for another tick.
		d.spawner.mu.Lock()
		delete(d.spawner.sessions, "long-direct")
		d.spawner.mu.Unlock()
		waitForUpdateCondition(t, testlimit.Hang, "scheduled update applied after direct session ended", func() bool {
			return updates.Load() == 1 && restarts.Load() == 1 && d.autoUpdateDeferral() == nil
		})
	})

	for _, op := range []struct {
		name      string
		action    func(*testing.T, *Daemon)
		wantState State
		wantAcc   bool
	}{
		{
			name: "operator Resume cancels scheduler drain and survives later tick",
			action: func(t *testing.T, d *Daemon) {
				if err := d.ResumeContext(context.Background()); err != nil {
					t.Fatalf("ResumeContext: %v", err)
				}
			},
			wantState: StateRunning,
			wantAcc:   true,
		},
		{
			name: "operator Pause cancels scheduler drain and survives later tick",
			action: func(t *testing.T, d *Daemon) {
				if !d.Pause() {
					t.Fatal("Pause during scheduler drain returned false")
				}
			},
			wantState: StatePaused,
			wantAcc:   false,
		},
	} {
		t.Run(op.name, func(t *testing.T) {
			t.Parallel()
			clk := newManualUpdateClock(time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC))
			var ver atomic.Value
			ver.Store("9.9.9")
			d, updates, _ := newScheduledDaemon(t, &ver, clk)

			clk.fire()
			waitForUpdateCondition(t, testlimit.Hang, "scheduler enters direct_owned drain", func() bool {
				return d.State() == StateDraining && d.DrainMode() == afclient.DrainModeDirectOwned && d.autoUpdateDeferral() != nil
			})
			waitForUpdateCondition(t, testlimit.Hang, "scheduler waiting for next tick", func() bool {
				return clk.waiterCount() > 0
			})

			op.action(t, d)
			if d.State() != op.wantState || d.spawner.IsAccepting() != op.wantAcc || d.DrainMode() != "" {
				t.Fatalf("after operator action: state=%q accepting=%v drainMode=%q", d.State(), d.spawner.IsAccepting(), d.DrainMode())
			}
			if d.autoUpdateDeferral() != nil {
				t.Fatalf("deferral after operator action = %+v, want nil", d.autoUpdateDeferral())
			}

			// Later tick for the SAME deferred release must not undo the operator's action.
			clk.fire()
			waitForUpdateCondition(t, testlimit.Hang, "scheduler settled after later tick", func() bool {
				return clk.waiterCount() > 0
			})
			if d.State() != op.wantState || d.spawner.IsAccepting() != op.wantAcc || d.DrainMode() != "" {
				t.Fatalf("after later tick: state=%q accepting=%v drainMode=%q, want (%q, %v, empty)",
					d.State(), d.spawner.IsAccepting(), d.DrainMode(), op.wantState, op.wantAcc)
			}
			if d.autoUpdateDeferral() != nil {
				t.Fatalf("deferral returned after later tick for cancelled release: %+v", d.autoUpdateDeferral())
			}
			if updates.Load() != 0 {
				t.Fatalf("updates = %d, want 0 after operator cancellation", updates.Load())
			}
		})
	}

	t.Run("release withdrawn leaves scheduler drain and clears deferral", func(t *testing.T) {
		t.Parallel()
		clk := newManualUpdateClock(time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC))
		var ver atomic.Value
		ver.Store("9.9.9")
		d, _, _ := newScheduledDaemon(t, &ver, clk)

		clk.fire()
		waitForUpdateCondition(t, testlimit.Hang, "scheduler enters direct_owned drain", func() bool {
			return d.State() == StateDraining && d.DrainMode() == afclient.DrainModeDirectOwned && d.autoUpdateDeferral() != nil
		})
		waitForUpdateCondition(t, testlimit.Hang, "scheduler waiting for next tick", func() bool {
			return clk.waiterCount() > 0
		})

		// Release withdrawn (manifest returns current version -> up-to-date).
		ver.Store("0.1.0")
		clk.fire()
		waitForUpdateCondition(t, testlimit.Hang, "scheduler leaves drain after withdrawal", func() bool {
			return d.State() == StateRunning && d.spawner.IsAccepting() && d.DrainMode() == "" && d.autoUpdateDeferral() == nil
		})
	})
}
