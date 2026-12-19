package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPowerState_ProductionDefaults(t *testing.T) {
	t.Parallel()

	if DefaultChargedThresholdPct != 80 {
		t.Errorf("DefaultChargedThresholdPct = %d, want 80", DefaultChargedThresholdPct)
	}
	if DefaultLowBatteryPct != 20 {
		t.Errorf("DefaultLowBatteryPct = %d, want 20", DefaultLowBatteryPct)
	}
	if DefaultProbeTimeout != 5*time.Second {
		t.Errorf("DefaultProbeTimeout = %v, want 5s", DefaultProbeTimeout)
	}
	if DefaultProbeWaitDelay != 500*time.Millisecond {
		t.Errorf("DefaultProbeWaitDelay = %v, want 500ms", DefaultProbeWaitDelay)
	}
	if DefaultPowerStopTimeout != 2*time.Second {
		t.Errorf("DefaultPowerStopTimeout = %v, want 2s", DefaultPowerStopTimeout)
	}
	if DefaultPowerPollInterval != 30*time.Second {
		t.Errorf("DefaultPowerPollInterval = %v, want 30s", DefaultPowerPollInterval)
	}
	if DefaultPowerStateMaxAge != 90*time.Second {
		t.Errorf("DefaultPowerStateMaxAge = %v, want 90s (3 * 30s)", DefaultPowerStateMaxAge)
	}
	if DefaultPowerDebounce != 500*time.Millisecond {
		t.Errorf("DefaultPowerDebounce = %v, want 500ms", DefaultPowerDebounce)
	}
	if DefaultPowerMinEmitInterval != 5*time.Second {
		t.Errorf("DefaultPowerMinEmitInterval = %v, want 5s", DefaultPowerMinEmitInterval)
	}
	if DefaultPowerRateWindow != time.Minute {
		t.Errorf("DefaultPowerRateWindow = %v, want 1m", DefaultPowerRateWindow)
	}
	if DefaultPowerMaxEmitsPerMin != 6 {
		t.Errorf("DefaultPowerMaxEmitsPerMin = %d, want 6", DefaultPowerMaxEmitsPerMin)
	}

	pw := NewPowerWatcher(PowerWatcherOptions{})
	if pw.opts.ProbeTimeout != DefaultProbeTimeout {
		t.Errorf("watcher ProbeTimeout = %v, want %v", pw.opts.ProbeTimeout, DefaultProbeTimeout)
	}
	if pw.opts.StopTimeout != DefaultPowerStopTimeout {
		t.Errorf("watcher StopTimeout = %v, want %v", pw.opts.StopTimeout, DefaultPowerStopTimeout)
	}
	if pw.opts.PollInterval != DefaultPowerPollInterval {
		t.Errorf("watcher PollInterval = %v, want %v", pw.opts.PollInterval, DefaultPowerPollInterval)
	}
	if pw.opts.MaxCacheAge != DefaultPowerStateMaxAge {
		t.Errorf("watcher MaxCacheAge = %v, want %v", pw.opts.MaxCacheAge, DefaultPowerStateMaxAge)
	}
	if pw.opts.DebounceDuration != DefaultPowerDebounce {
		t.Errorf("watcher DebounceDuration = %v, want %v", pw.opts.DebounceDuration, DefaultPowerDebounce)
	}
	if pw.opts.MinEmitInterval != DefaultPowerMinEmitInterval {
		t.Errorf("watcher MinEmitInterval = %v, want %v", pw.opts.MinEmitInterval, DefaultPowerMinEmitInterval)
	}
	if pw.opts.RateWindow != DefaultPowerRateWindow {
		t.Errorf("watcher RateWindow = %v, want %v", pw.opts.RateWindow, DefaultPowerRateWindow)
	}
	if pw.opts.MaxEmitsPerMin != DefaultPowerMaxEmitsPerMin {
		t.Errorf("watcher MaxEmitsPerMin = %d, want %d", pw.opts.MaxEmitsPerMin, DefaultPowerMaxEmitsPerMin)
	}
}

func TestHostPowerState_JSONOmitEmpty(t *testing.T) {
	t.Parallel()

	raw, err := json.Marshal(HostPowerState{
		Class:  PowerClassDesktopAC,
		Source: PowerSourceAC,
	})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if decoded["class"] != string(PowerClassDesktopAC) {
		t.Errorf("class = %v, want %q", decoded["class"], PowerClassDesktopAC)
	}
	if decoded["source"] != string(PowerSourceAC) {
		t.Errorf("source = %v, want %q", decoded["source"], PowerSourceAC)
	}
	for _, omitted := range []string{"batteryPct", "hasBattery", "charging", "lidClosed", "lowBattery", "stale", "observedAt"} {
		if _, present := decoded[omitted]; present {
			t.Errorf("expected key %q to be omitted from JSON %s", omitted, raw)
		}
	}
}

func TestClassifyPowerState_DesktopRequiresAC(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	defaults := DefaultPowerStateThresholds()

	tests := []struct {
		name      string
		source    PowerSource
		wantClass PowerClass
	}{
		{name: "no battery with AC is desktop_ac", source: PowerSourceAC, wantClass: PowerClassDesktopAC},
		{name: "no battery with unknown source is unknown", source: PowerSourceUnknown, wantClass: PowerClassUnknown},
		{name: "no battery with battery source is unknown", source: PowerSourceBattery, wantClass: PowerClassUnknown},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := classifyPowerState(rawPowerObservation{
				source:     tt.source,
				hasBattery: powerBoolPtr(false),
			}, defaults, now)
			if got.Class != tt.wantClass {
				t.Fatalf("classifyPowerState(hasBattery=false, source=%q).Class = %q, want %q", tt.source, got.Class, tt.wantClass)
			}
		})
	}
}

func TestPowerState_ThresholdBoundaries(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	defaults := DefaultPowerStateThresholds()

	t.Run("macOS charged threshold 79 vs 80 and low battery 20 vs 21", func(t *testing.T) {
		t.Parallel()

		c79 := parseDarwinPowerState(
			"Now drawing from 'AC Power'\n -InternalBattery-0 (id=1)\t79%; charging; 0:30 remaining present: true\n",
			"", defaults, now,
		)
		if c79.Class != PowerClassLaptopACCharging {
			t.Errorf("darwin 79%% charging class = %q, want %q", c79.Class, PowerClassLaptopACCharging)
		}

		c80 := parseDarwinPowerState(
			"Now drawing from 'AC Power'\n -InternalBattery-0 (id=1)\t80%; charging; 0:25 remaining present: true\n",
			"", defaults, now,
		)
		if c80.Class != PowerClassLaptopACCharged {
			t.Errorf("darwin 80%% charging class = %q, want %q", c80.Class, PowerClassLaptopACCharged)
		}

		b20 := parseDarwinPowerState(
			"Now drawing from 'Battery Power'\n -InternalBattery-0 (id=1)\t20%; discharging; 0:50 remaining present: true\n",
			"", defaults, now,
		)
		if b20.LowBattery == nil || !*b20.LowBattery {
			t.Errorf("darwin 20%% LowBattery = %v, want true (inclusive <= 20)", b20.LowBattery)
		}

		b21 := parseDarwinPowerState(
			"Now drawing from 'Battery Power'\n -InternalBattery-0 (id=1)\t21%; discharging; 0:55 remaining present: true\n",
			"", defaults, now,
		)
		if b21.LowBattery == nil || *b21.LowBattery {
			t.Errorf("darwin 21%% LowBattery = %v, want false", b21.LowBattery)
		}
	})

	t.Run("Linux charged threshold 79 vs 80 and low battery 20 vs 21", func(t *testing.T) {
		t.Parallel()

		writeLinux := func(acOnline, capStr, status string) *HostPowerState {
			root := writeLinuxFixtureTree(t, map[string]string{
				"sys/class/power_supply/AC/type":       "Mains\n",
				"sys/class/power_supply/AC/online":     acOnline + "\n",
				"sys/class/power_supply/BAT0/type":     "Battery\n",
				"sys/class/power_supply/BAT0/present":  "1\n",
				"sys/class/power_supply/BAT0/capacity": capStr + "\n",
				"sys/class/power_supply/BAT0/status":   status + "\n",
			})
			return sampleLinuxPowerStateFromRoot(root, defaults, now)
		}

		if got := writeLinux("1", "79", "Charging"); got.Class != PowerClassLaptopACCharging {
			t.Errorf("linux 79%% charging class = %q, want %q", got.Class, PowerClassLaptopACCharging)
		}
		if got := writeLinux("1", "80", "Charging"); got.Class != PowerClassLaptopACCharged {
			t.Errorf("linux 80%% charging class = %q, want %q", got.Class, PowerClassLaptopACCharged)
		}
		if got := writeLinux("0", "20", "Discharging"); got.LowBattery == nil || !*got.LowBattery {
			t.Errorf("linux 20%% LowBattery = %v, want true (inclusive <= 20)", got.LowBattery)
		}
		if got := writeLinux("0", "21", "Discharging"); got.LowBattery == nil || *got.LowBattery {
			t.Errorf("linux 21%% LowBattery = %v, want false", got.LowBattery)
		}
	})
}

func TestDarwinProbe_SingleOverallDeadline(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	defaults := DefaultPowerStateThresholds()

	t.Run("slow pmset plus hung ioreg bounded by single overall deadline", func(t *testing.T) {
		t.Parallel()
		const overallTimeout = 100 * time.Millisecond

		ctx, cancel := context.WithTimeout(context.Background(), overallTimeout)
		t.Cleanup(cancel)

		var ioregCalls atomic.Int32
		runner := func(callCtx context.Context, name string, _ ...string) (string, error) {
			switch name {
			case "pmset":
				select {
				case <-time.After(55 * time.Millisecond):
					return "Now drawing from 'AC Power'\n -InternalBattery-0 (id=1)\t90%; charged; 0:00 remaining present: true\n", nil
				case <-callCtx.Done():
					return "", callCtx.Err()
				}
			case "ioreg":
				ioregCalls.Add(1)
				<-callCtx.Done()
				return "", callCtx.Err()
			default:
				return "", errors.New("unexpected command")
			}
		}

		start := time.Now()
		got := sampleDarwinPowerStateWithRunner(ctx, overallTimeout, runner, defaults, now)
		elapsed := time.Since(start)

		if ioregCalls.Load() != 1 {
			t.Fatalf("expected ioreg to be attempted once, got %d", ioregCalls.Load())
		}
		// Must finish at ~1x overallTimeout (100ms), strictly below 2x (200ms).
		if elapsed > 165*time.Millisecond {
			t.Fatalf("sample elapsed = %v, exceeds single overall timeout %v (double-budget leak)", elapsed, overallTimeout)
		}
		if got.Class != PowerClassLaptopACCharged {
			t.Errorf("Class = %q, want %q (pmset succeeded before ioreg timed out)", got.Class, PowerClassLaptopACCharged)
		}
		if got.LidClosed != nil {
			t.Errorf("LidClosed = %v, want nil when ioreg timed out", *got.LidClosed)
		}
	})

	t.Run("hung pmset aborts at single deadline without spawning ioreg", func(t *testing.T) {
		t.Parallel()
		const overallTimeout = 80 * time.Millisecond

		ctx, cancel := context.WithTimeout(context.Background(), overallTimeout)
		t.Cleanup(cancel)

		var ioregCalls atomic.Int32
		runner := func(callCtx context.Context, name string, _ ...string) (string, error) {
			if name == "ioreg" {
				ioregCalls.Add(1)
			}
			<-callCtx.Done()
			return "", callCtx.Err()
		}

		start := time.Now()
		got := sampleDarwinPowerStateWithRunner(ctx, overallTimeout, runner, defaults, now)
		elapsed := time.Since(start)

		if elapsed > 150*time.Millisecond {
			t.Fatalf("hung pmset elapsed = %v, want <= 150ms", elapsed)
		}
		if ioregCalls.Load() != 0 {
			t.Fatalf("ioreg was called %d times after pmset timed out, want 0", ioregCalls.Load())
		}
		if got.Class != PowerClassUnknown || got.Source != PowerSourceUnknown {
			t.Errorf("got (%q, %q), want (unknown, unknown)", got.Class, got.Source)
		}
	})

	t.Run("background context without deadline receives DefaultProbeTimeout", func(t *testing.T) {
		t.Parallel()

		var (
			sawDeadline bool
			remaining   time.Duration
		)
		runner := func(callCtx context.Context, name string, _ ...string) (string, error) {
			if name == "pmset" {
				if dl, ok := callCtx.Deadline(); ok {
					sawDeadline = true
					remaining = time.Until(dl)
				}
				return "Now drawing from 'AC Power'\n", nil
			}
			return "", nil
		}

		got := sampleDarwinPowerStateWithRunner(context.Background(), DefaultProbeTimeout, runner, defaults, now)
		if !sawDeadline {
			t.Fatal("sampleDarwinPowerStateWithRunner did not attach a deadline to deadline-less context")
		}
		if remaining <= 0 || remaining > DefaultProbeTimeout+50*time.Millisecond {
			t.Fatalf("attached deadline remaining = %v, want in (0, %v]", remaining, DefaultProbeTimeout)
		}
		if got.Class != PowerClassDesktopAC {
			t.Errorf("Class = %q, want %q", got.Class, PowerClassDesktopAC)
		}
	})
}

func TestDarwinProbe_RealSubprocessDeadlineAndWaitDelay(t *testing.T) {
	// Not parallel: subtest overrides PATH via t.Setenv to inject a fake pmset binary.
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	defaults := DefaultPowerStateThresholds()

	t.Run("real hung pmset script aborts under sample timeout instead of hanging 30s", func(t *testing.T) {
		binDir := t.TempDir()
		pmsetPath := filepath.Join(binDir, "pmset")
		script := "#!/bin/sh\nexec sleep 30\n"
		//nolint:gosec // G306: executable fake pmset script inside t.TempDir().
		if err := os.WriteFile(pmsetPath, []byte(script), 0o700); err != nil {
			t.Fatalf("write fake pmset: %v", err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		start := time.Now()
		got := sampleDarwinPowerStateWithRunner(context.Background(), 150*time.Millisecond, runPowerCommand, defaults, now)
		elapsed := time.Since(start)

		if elapsed > 1500*time.Millisecond {
			t.Fatalf("real hung pmset elapsed = %v, want < 1.5s (deadline not enforced)", elapsed)
		}
		if got.Class != PowerClassUnknown || got.Source != PowerSourceUnknown {
			t.Errorf("got (%q, %q), want (unknown, unknown)", got.Class, got.Source)
		}
	})

	t.Run("runPowerCommand WaitDelay unblocks when grandchild holds stdout open", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		t.Cleanup(cancel)

		start := time.Now()
		_, err := runPowerCommand(ctx, "/bin/sh", "-c", "sleep 30 & exec sleep 30")
		elapsed := time.Since(start)

		if err == nil {
			t.Fatal("expected error from timed-out command, got nil")
		}
		// 100ms timeout + 500ms WaitDelay = ~600ms; without WaitDelay this blocks 30s.
		if elapsed > 1800*time.Millisecond {
			t.Fatalf("runPowerCommand elapsed = %v, want < 1.8s (WaitDelay did not close grandchild pipe)", elapsed)
		}
	})
}

func TestPowerWatcher_CachedStateNonBlockingAndStaleness(t *testing.T) {
	t.Parallel()

	t.Run("Start returns immediately and heartbeat never probes inline while probe hangs", func(t *testing.T) {
		t.Parallel()

		var probeCalls atomic.Int32
		probeStarted := make(chan struct{}, 1)
		probeCancelled := make(chan struct{}, 1)

		pw := NewPowerWatcher(PowerWatcherOptions{
			SampleContextFunc: func(ctx context.Context) *HostPowerState {
				probeCalls.Add(1)
				select {
				case probeStarted <- struct{}{}:
				default:
				}
				<-ctx.Done()
				select {
				case probeCancelled <- struct{}{}:
				default:
				}
				return unknownPowerState(time.Now().UTC())
			},
			ProbeTimeout: 5 * time.Second,
			PollInterval: 30 * time.Second,
		})

		startBegin := time.Now()
		pw.Start(context.Background())
		startElapsed := time.Since(startBegin)
		if startElapsed > 50*time.Millisecond {
			pw.Stop()
			t.Fatalf("PowerWatcher.Start() blocked for %v while first probe hung, want < 50ms", startElapsed)
		}

		select {
		case <-probeStarted:
		case <-time.After(200 * time.Millisecond):
			pw.Stop()
			t.Fatal("background probe never started")
		}

		var (
			mu   sync.Mutex
			body []byte
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			body = b
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
		}))
		t.Cleanup(srv.Close)

		hs := NewHeartbeatService(HeartbeatOptions{
			WorkerID:        "wkr_cached_only",
			Hostname:        "host-cached",
			OrchestratorURL: srv.URL,
			RuntimeJWT:      "runtime.jwt.value",
			IntervalSeconds: 60,
			GetActiveCount:  func() int { return 0 },
			GetMaxCount:     func() int { return 4 },
			GetStatus:       func() RegistrationStatus { return RegistrationIdle },
			GetPowerState:   pw.CachedState,
		})

		beatCtx, beatCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		t.Cleanup(beatCancel)
		beatStart := time.Now()
		if err := hs.sendOneResult(beatCtx); err != nil {
			pw.Stop()
			t.Fatalf("heartbeat failed while probe hung: %v", err)
		}
		beatElapsed := time.Since(beatStart)
		if beatElapsed > 50*time.Millisecond {
			pw.Stop()
			t.Fatalf("heartbeat elapsed = %v while probe hung, want < 50ms", beatElapsed)
		}
		if calls := probeCalls.Load(); calls != 1 {
			pw.Stop()
			t.Fatalf("probeCalls = %d, want 1 (heartbeat must not invoke probe inline)", calls)
		}

		mu.Lock()
		raw := append([]byte(nil), body...)
		mu.Unlock()

		var wire struct {
			PowerState *HostPowerState `json:"powerState"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			pw.Stop()
			t.Fatalf("unmarshal heartbeat body: %v", err)
		}
		if wire.PowerState == nil || wire.PowerState.Class != PowerClassUnknown || wire.PowerState.Source != PowerSourceUnknown {
			pw.Stop()
			t.Fatalf("wire powerState before first sample = %+v, want unknown/unknown", wire.PowerState)
		}
		if wire.PowerState.ObservedAt != "" {
			pw.Stop()
			t.Fatalf("wire powerState.ObservedAt before first sample = %q, want empty", wire.PowerState.ObservedAt)
		}

		// Stop must abort the hung probe promptly instead of waiting 5s.
		stopStart := time.Now()
		pw.Stop()
		stopElapsed := time.Since(stopStart)
		if stopElapsed > 150*time.Millisecond {
			t.Fatalf("PowerWatcher.Stop() took %v to cancel hung probe, want < 150ms", stopElapsed)
		}
		select {
		case <-probeCancelled:
		default:
			t.Fatal("in-flight hung probe did not observe context cancellation on Stop()")
		}
	})

	t.Run("fresh cache preserves ObservedAt and stale cache degrades to unknown", func(t *testing.T) {
		t.Parallel()

		var clockMu sync.Mutex
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		getNow := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			clockMu.Lock()
			now = now.Add(d)
			clockMu.Unlock()
		}

		const wantObservedAt = "2026-06-15T12:00:00Z"
		pw := NewPowerWatcher(PowerWatcherOptions{
			SampleContextFunc: func(_ context.Context) *HostPowerState {
				return &HostPowerState{
					Class:      PowerClassLaptopACCharged,
					Source:     PowerSourceAC,
					HasBattery: powerBoolPtr(true),
					BatteryPct: powerIntPtr(92),
					ObservedAt: wantObservedAt,
				}
			},
			PollInterval: 30 * time.Second,
			MaxCacheAge:  90 * time.Second,
			Now:          getNow,
		})

		// Before Start, cache is empty -> never-sampled unknown (no stale, no observedAt).
		before := pw.CachedState()
		if before.Class != PowerClassUnknown || before.Source != PowerSourceUnknown || before.Stale || before.ObservedAt != "" {
			t.Fatalf("CachedState before Start = %+v, want unknown with Stale=false and empty ObservedAt", before)
		}
		beforeJSON, err := json.Marshal(before)
		if err != nil {
			t.Fatalf("marshal never-sampled state: %v", err)
		}
		var beforeMap map[string]any
		if err := json.Unmarshal(beforeJSON, &beforeMap); err != nil {
			t.Fatalf("unmarshal never-sampled state: %v", err)
		}
		if _, present := beforeMap["stale"]; present {
			t.Fatalf("never-sampled wire JSON must omit stale key: %s", beforeJSON)
		}
		if _, present := beforeMap["observedAt"]; present {
			t.Fatalf("never-sampled wire JSON must omit observedAt key: %s", beforeJSON)
		}

		pw.Start(context.Background())
		t.Cleanup(pw.Stop)
		select {
		case <-pw.Ready():
		case <-time.After(500 * time.Millisecond):
			t.Fatal("timed out waiting for initial cache population")
		}

		// Fresh sample within TTL preserves exact ObservedAt, Stale=false, and returns a defensive copy.
		fresh := pw.CachedState()
		if fresh.Class != PowerClassLaptopACCharged || fresh.Stale || fresh.ObservedAt != wantObservedAt {
			t.Fatalf("fresh CachedState = %+v, want laptop_ac_charged Stale=false @ %s", fresh, wantObservedAt)
		}
		*fresh.BatteryPct = 1
		if check := pw.CachedState(); check.BatteryPct == nil || *check.BatteryPct != 92 {
			t.Fatalf("CachedState did not return a defensive copy: got %v", check.BatteryPct)
		}

		// Exactly at MaxCacheAge (90s) is still fresh.
		advance(90 * time.Second)
		atBoundary := pw.CachedState()
		if atBoundary.Class != PowerClassLaptopACCharged || atBoundary.Stale {
			t.Fatalf("CachedState at MaxCacheAge boundary = %+v, want fresh laptop_ac_charged", atBoundary)
		}

		// Past MaxCacheAge (90s + 1ns) degrades to unknown with Stale=true and preserves ObservedAt.
		advance(time.Nanosecond)
		stale := pw.CachedState()
		if stale.Class != PowerClassUnknown || stale.Source != PowerSourceUnknown || !stale.Stale || stale.ObservedAt != wantObservedAt {
			t.Fatalf("stale CachedState = %+v, want unknown/unknown Stale=true ObservedAt=%q", stale, wantObservedAt)
		}
		staleJSON, err := json.Marshal(stale)
		if err != nil {
			t.Fatalf("marshal stale state: %v", err)
		}
		var staleMap map[string]any
		if err := json.Unmarshal(staleJSON, &staleMap); err != nil {
			t.Fatalf("unmarshal stale state: %v", err)
		}
		if staleVal, ok := staleMap["stale"].(bool); !ok || !staleVal {
			t.Fatalf("stale wire JSON must carry stale:true, got %s", staleJSON)
		}
		if obsVal, _ := staleMap["observedAt"].(string); obsVal != wantObservedAt {
			t.Fatalf("stale wire JSON observedAt = %q, want %q (%s)", obsVal, wantObservedAt, staleJSON)
		}
	})
}

func TestPowerWatcher_PeriodicRefreshKeepsUnchangedCacheFresh(t *testing.T) {
	t.Parallel()

	var sampleSeq atomic.Int32
	baseTime := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	pw := NewPowerWatcher(PowerWatcherOptions{
		SampleContextFunc: func(_ context.Context) *HostPowerState {
			n := sampleSeq.Add(1)
			return &HostPowerState{
				Class:      PowerClassDesktopAC,
				Source:     PowerSourceAC,
				HasBattery: powerBoolPtr(false),
				ObservedAt: baseTime.Add(time.Duration(n) * time.Second).Format(time.RFC3339),
			}
		},
		PollInterval: 30 * time.Millisecond,
		MaxCacheAge:  80 * time.Millisecond,
	})
	pw.Start(context.Background())
	t.Cleanup(pw.Stop)

	select {
	case <-pw.Ready():
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for initial baseline")
	}

	initialObs := pw.CachedState().ObservedAt

	// Wait well past MaxCacheAge (80ms) while power state never changes.
	// Periodic background polls must refresh cachedAt and ObservedAt so the
	// steady desktop host never degrades to unknown/stale.
	time.Sleep(160 * time.Millisecond)

	got := pw.CachedState()
	if got.Class != PowerClassDesktopAC || got.Source != PowerSourceAC {
		t.Fatalf("CachedState after >MaxCacheAge with unchanged state = %+v, want desktop_ac/ac (background refresh missing)", got)
	}
	if got.Stale {
		t.Fatalf("CachedState.Stale = true after periodic refreshes, want false")
	}
	if got.ObservedAt == initialObs {
		t.Fatalf("CachedState.ObservedAt stayed at %q; expected periodic refresh to update it", initialObs)
	}
}

func TestPowerWatcher_StopBoundedOnUninterruptibleProbe(t *testing.T) {
	t.Parallel()

	probeStarted := make(chan struct{}, 1)
	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })

	var (
		warnMu sync.Mutex
		warns  []string
	)
	pw := NewPowerWatcher(PowerWatcherOptions{
		// SampleFunc ignores context cancellation, simulating an uninterruptible syscall/probe.
		SampleFunc: func() *HostPowerState {
			select {
			case probeStarted <- struct{}{}:
			default:
			}
			<-unblock
			return &HostPowerState{Class: PowerClassDesktopAC, Source: PowerSourceAC}
		},
		StopTimeout:  80 * time.Millisecond,
		PollInterval: 30 * time.Second,
		LogWarn: func(format string, _ ...any) {
			warnMu.Lock()
			warns = append(warns, format)
			warnMu.Unlock()
		},
	})
	pw.Start(context.Background())

	select {
	case <-probeStarted:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("probe never started")
	}

	stopBegin := time.Now()
	pw.Stop()
	elapsed := time.Since(stopBegin)

	if elapsed > 250*time.Millisecond {
		t.Fatalf("PowerWatcher.Stop() blocked %v on uninterruptible probe, want <= 250ms (StopTimeout=80ms)", elapsed)
	}
	warnMu.Lock()
	defer warnMu.Unlock()
	found := false
	for _, w := range warns {
		if strings.Contains(w, "stop timed out") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected stop-timeout warning log, got %v", warns)
	}
}

func TestPowerWatcher_RateWindowResetsAfterExpiry(t *testing.T) {
	t.Parallel()

	const maxEmits = 6

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var (
		stateMu   sync.Mutex
		onBattery bool
		emitCount atomic.Int32
		emitCh    = make(chan struct{}, 20)
	)

	pw := NewPowerWatcher(PowerWatcherOptions{
		SampleContextFunc: func(_ context.Context) *HostPowerState {
			stateMu.Lock()
			batt := onBattery
			stateMu.Unlock()
			if batt {
				return &HostPowerState{Class: PowerClassLaptopBattery, Source: PowerSourceBattery}
			}
			return &HostPowerState{Class: PowerClassLaptopACCharged, Source: PowerSourceAC}
		},
		OnTransition: func(_, _ *HostPowerState) {
			emitCount.Add(1)
			select {
			case emitCh <- struct{}{}:
			default:
			}
		},
		PollInterval:     4 * time.Millisecond,
		DebounceDuration: 10 * time.Millisecond,
		MinEmitInterval:  -1,
		RateWindow:       time.Minute,
		MaxEmitsPerMin:   maxEmits,
		Now:              getNow,
	})
	pw.Start(context.Background())
	t.Cleanup(pw.Stop)

	select {
	case <-pw.Ready():
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for baseline")
	}

	// Exhaust all 6 emits inside the first 1-minute window.
	for i := 0; i < maxEmits; i++ {
		stateMu.Lock()
		onBattery = !onBattery
		stateMu.Unlock()
		select {
		case <-emitCh:
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("timed out waiting for emit %d/%d", i+1, maxEmits)
		}
		advance(1 * time.Second)
	}
	if got := emitCount.Load(); got != maxEmits {
		t.Fatalf("emits after filling window = %d, want %d", got, maxEmits)
	}

	// A 7th transition inside the same window must be suppressed.
	stateMu.Lock()
	onBattery = !onBattery
	stateMu.Unlock()
	time.Sleep(40 * time.Millisecond)
	if got := emitCount.Load(); got != maxEmits {
		t.Fatalf("7th transition inside active window emitted (%d), want %d", got, maxEmits)
	}

	// Advance fake clock past the 1-minute RateWindow: the window MUST reset
	// and allow the pending/subsequent transition to emit.
	advance(time.Minute)

	select {
	case <-emitCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("rate window did not reset after RateWindow elapsed (no 7th emit)")
	}
	if got := emitCount.Load(); got < maxEmits+1 {
		t.Fatalf("emits after RateWindow reset = %d, want >= %d", got, maxEmits+1)
	}
}

func TestPowerWatcher_SamplerPanicRecoveredAndLoopStaysAlive(t *testing.T) {
	t.Parallel()

	var (
		calls  atomic.Int32
		warnMu sync.Mutex
		warns  []string
		emitCh = make(chan *HostPowerState, 4)
	)

	pw := NewPowerWatcher(PowerWatcherOptions{
		SampleContextFunc: func(_ context.Context) *HostPowerState {
			n := calls.Add(1)
			switch n {
			case 1:
				return &HostPowerState{Class: PowerClassLaptopACCharged, Source: PowerSourceAC}
			case 2, 3:
				panic("simulated watcher sampler panic")
			default:
				return &HostPowerState{Class: PowerClassLaptopBattery, Source: PowerSourceBattery}
			}
		},
		OnTransition: func(_, next *HostPowerState) {
			select {
			case emitCh <- next:
			default:
			}
		},
		PollInterval:     8 * time.Millisecond,
		DebounceDuration: 15 * time.Millisecond,
		MinEmitInterval:  -1,
		MaxEmitsPerMin:   10,
		LogWarn: func(format string, _ ...any) {
			warnMu.Lock()
			warns = append(warns, format)
			warnMu.Unlock()
		},
	})
	pw.Start(context.Background())
	t.Cleanup(pw.Stop)

	select {
	case next := <-emitCh:
		if next.Class != PowerClassLaptopBattery {
			t.Fatalf("emitted Class = %q, want %q", next.Class, PowerClassLaptopBattery)
		}
	case <-time.After(600 * time.Millisecond):
		t.Fatal("watcher did not stay alive to emit transition after sampler panics")
	}

	warnMu.Lock()
	defer warnMu.Unlock()
	if len(warns) < 2 {
		t.Fatalf("expected >= 2 panic warnings logged, got %d (%v)", len(warns), warns)
	}
}

func TestPowerWatcher_PostDebounceResample(t *testing.T) {
	t.Parallel()

	t.Run("glitch reverting during debounce window does not emit even with long poll interval", func(t *testing.T) {
		t.Parallel()

		var (
			stateMu sync.Mutex
			current = &HostPowerState{Class: PowerClassLaptopACCharged, Source: PowerSourceAC}
			calls   atomic.Int32
			sawB    = make(chan struct{}, 1)
			emits   atomic.Int32
		)

		pw := NewPowerWatcher(PowerWatcherOptions{
			SampleContextFunc: func(_ context.Context) *HostPowerState {
				n := calls.Add(1)
				stateMu.Lock()
				st := clonePowerState(current)
				stateMu.Unlock()
				if n == 2 && st.Class == PowerClassLaptopBattery {
					select {
					case sawB <- struct{}{}:
					default:
					}
				}
				return st
			},
			OnTransition: func(_, _ *HostPowerState) {
				emits.Add(1)
			},
			// PollInterval >> DebounceDuration so NO poll tick runs during debounce.
			PollInterval:     120 * time.Millisecond,
			DebounceDuration: 45 * time.Millisecond,
			MinEmitInterval:  -1,
			MaxEmitsPerMin:   10,
		})
		pw.Start(context.Background())
		t.Cleanup(pw.Stop)

		select {
		case <-pw.Ready():
		case <-time.After(500 * time.Millisecond):
			t.Fatal("timed out waiting for watcher baseline")
		}

		// Flip to B before first poll tick.
		stateMu.Lock()
		current = &HostPowerState{Class: PowerClassLaptopBattery, Source: PowerSourceBattery}
		stateMu.Unlock()

		// Wait until poll tick 1 observes B and arms the 45ms debounce timer.
		select {
		case <-sawB:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("timed out waiting for poll tick to observe B")
		}

		// Revert back to A BEFORE the 45ms debounce expires (and before next 120ms poll).
		stateMu.Lock()
		current = &HostPowerState{Class: PowerClassLaptopACCharged, Source: PowerSourceAC}
		stateMu.Unlock()

		time.Sleep(90 * time.Millisecond)

		if got := emits.Load(); got != 0 {
			t.Fatalf("glitch reverted during debounce emitted %d times, want 0", got)
		}
		if cached := pw.CachedState(); cached.Class != PowerClassLaptopACCharged {
			t.Errorf("CachedState after post-debounce revert = %q, want %q", cached.Class, PowerClassLaptopACCharged)
		}
	})

	t.Run("state B advancing to C during debounce emits fresh C not stale B", func(t *testing.T) {
		t.Parallel()

		var (
			stateMu sync.Mutex
			current = &HostPowerState{
				Class:      PowerClassLaptopACCharged,
				Source:     PowerSourceAC,
				ObservedAt: "2026-06-15T12:00:00Z",
			}
			calls  atomic.Int32
			sawB   = make(chan struct{}, 1)
			emitCh = make(chan *HostPowerState, 4)
		)

		pw := NewPowerWatcher(PowerWatcherOptions{
			SampleContextFunc: func(_ context.Context) *HostPowerState {
				n := calls.Add(1)
				stateMu.Lock()
				st := clonePowerState(current)
				stateMu.Unlock()
				if n == 2 && st.Class == PowerClassLaptopACCharging {
					select {
					case sawB <- struct{}{}:
					default:
					}
				}
				return st
			},
			OnTransition: func(_, next *HostPowerState) {
				select {
				case emitCh <- next:
				default:
				}
			},
			PollInterval:     120 * time.Millisecond,
			DebounceDuration: 45 * time.Millisecond,
			MinEmitInterval:  -1,
			MaxEmitsPerMin:   10,
		})
		pw.Start(context.Background())
		t.Cleanup(pw.Stop)

		select {
		case <-pw.Ready():
		case <-time.After(500 * time.Millisecond):
			t.Fatal("timed out waiting for watcher baseline")
		}

		// Move A -> B before first poll tick.
		stateMu.Lock()
		current = &HostPowerState{
			Class:      PowerClassLaptopACCharging,
			Source:     PowerSourceAC,
			ObservedAt: "2026-06-15T12:00:30Z",
		}
		stateMu.Unlock()

		select {
		case <-sawB:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("timed out waiting for poll tick to observe B")
		}

		// Move B -> C during the 45ms debounce window (before next 120ms poll tick).
		stateMu.Lock()
		current = &HostPowerState{
			Class:      PowerClassLaptopBattery,
			Source:     PowerSourceBattery,
			ObservedAt: "2026-06-15T12:00:31Z",
		}
		stateMu.Unlock()

		select {
		case emitted := <-emitCh:
			if emitted.Class != PowerClassLaptopBattery {
				t.Fatalf("emitted Class = %q, want %q (fresh post-debounce C, not stale B)", emitted.Class, PowerClassLaptopBattery)
			}
			if emitted.ObservedAt != "2026-06-15T12:00:31Z" {
				t.Fatalf("emitted ObservedAt = %q, want %q", emitted.ObservedAt, "2026-06-15T12:00:31Z")
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("timed out waiting for post-debounce emit of C")
		}
	})
}

func TestPowerWatcher_MinEmitIntervalBlocksRapidSecondEmit(t *testing.T) {
	t.Parallel()

	var (
		stateMu   sync.Mutex
		onBattery bool
		emits     atomic.Int32
		emitCh    = make(chan struct{}, 10)
	)

	pw := NewPowerWatcher(PowerWatcherOptions{
		SampleContextFunc: func(_ context.Context) *HostPowerState {
			stateMu.Lock()
			batt := onBattery
			stateMu.Unlock()
			if batt {
				return &HostPowerState{Class: PowerClassLaptopBattery, Source: PowerSourceBattery}
			}
			return &HostPowerState{Class: PowerClassLaptopACCharged, Source: PowerSourceAC}
		},
		OnTransition: func(_, _ *HostPowerState) {
			emits.Add(1)
			select {
			case emitCh <- struct{}{}:
			default:
			}
		},
		PollInterval:     4 * time.Millisecond,
		DebounceDuration: 10 * time.Millisecond,
		// High per-window cap so ONLY MinEmitInterval can block the second emit.
		MinEmitInterval: 200 * time.Millisecond,
		RateWindow:      time.Minute,
		MaxEmitsPerMin:  100,
	})
	pw.Start(context.Background())
	t.Cleanup(pw.Stop)

	select {
	case <-pw.Ready():
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for baseline")
	}

	// First transition emits.
	stateMu.Lock()
	onBattery = true
	stateMu.Unlock()
	select {
	case <-emitCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for first emit")
	}

	// Immediate second transition (well inside 200ms MinEmitInterval) must be blocked.
	stateMu.Lock()
	onBattery = false
	stateMu.Unlock()
	time.Sleep(60 * time.Millisecond)

	if got := emits.Load(); got != 1 {
		t.Fatalf("emits inside MinEmitInterval = %d, want 1", got)
	}

	// After MinEmitInterval elapses, the settled transition is admitted.
	select {
	case <-emitCh:
	case <-time.After(400 * time.Millisecond):
		t.Fatal("timed out waiting for emit after MinEmitInterval elapsed")
	}
	if got := emits.Load(); got != 2 {
		t.Fatalf("emits after MinEmitInterval = %d, want 2", got)
	}
}

func TestPowerWatcher_PerWindowCapBlocksEvenWhenSpaced(t *testing.T) {
	t.Parallel()

	const maxEmits = 3

	var (
		stateMu   sync.Mutex
		onBattery bool
		emitCount atomic.Int32
	)

	pw := NewPowerWatcher(PowerWatcherOptions{
		SampleContextFunc: func(_ context.Context) *HostPowerState {
			stateMu.Lock()
			batt := onBattery
			stateMu.Unlock()
			if batt {
				return &HostPowerState{Class: PowerClassLaptopBattery, Source: PowerSourceBattery}
			}
			return &HostPowerState{Class: PowerClassLaptopACCharged, Source: PowerSourceAC}
		},
		OnTransition: func(_, _ *HostPowerState) {
			emitCount.Add(1)
		},
		PollInterval:     3 * time.Millisecond,
		DebounceDuration: 8 * time.Millisecond,
		// Tiny MinEmitInterval (1ms << 22ms spacing) so ONLY MaxEmitsPerMin enforces the cap.
		MinEmitInterval: 1 * time.Millisecond,
		RateWindow:      10 * time.Second,
		MaxEmitsPerMin:  maxEmits,
	})
	pw.Start(context.Background())
	t.Cleanup(pw.Stop)

	select {
	case <-pw.Ready():
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for baseline")
	}

	for i := 0; i < 15; i++ {
		stateMu.Lock()
		onBattery = !onBattery
		stateMu.Unlock()
		time.Sleep(22 * time.Millisecond)
	}

	got := emitCount.Load()
	if got != maxEmits {
		t.Fatalf("per-window cap emits = %d across 15 spaced transitions, want exactly %d", got, maxEmits)
	}
}

func TestParseDarwinPowerState_AllClassesAndEdgeCases(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	defaults := DefaultPowerStateThresholds()

	tests := []struct {
		name           string
		pmsetOut       string
		ioregOut       string
		thresholds     PowerStateThresholds
		wantClass      PowerClass
		wantSource     PowerSource
		wantHasBattery *bool
		wantPct        *int
		wantCharging   *bool
		wantLidClosed  *bool
		wantLowBattery *bool
	}{
		{
			name:           "desktop on AC without internal battery",
			pmsetOut:       "Now drawing from 'AC Power'\n",
			thresholds:     defaults,
			wantClass:      PowerClassDesktopAC,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(false),
		},
		{
			name: "desktop on AC with external UPS only",
			pmsetOut: "Now drawing from 'AC Power'\n" +
				" -UPS1500 (id=87293952)\t100%; charging present: true\n",
			thresholds:     defaults,
			wantClass:      PowerClassDesktopAC,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(false),
		},
		{
			name: "laptop on AC fully charged lid open",
			pmsetOut: "Now drawing from 'AC Power'\n" +
				" -InternalBattery-0 (id=12345678)\t100%; charged; 0:00 remaining present: true\n",
			ioregOut:       "  \"AppleClamshellState\" = No\n",
			thresholds:     defaults,
			wantClass:      PowerClassLaptopACCharged,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(100),
			wantCharging:   powerBoolPtr(false),
			wantLidClosed:  powerBoolPtr(false),
			wantLowBattery: powerBoolPtr(false),
		},
		{
			name: "laptop on AC charging at threshold lid closed",
			pmsetOut: "Now drawing from 'AC Power'\n" +
				" -InternalBattery-0 (id=12345678)\t80%; charging; 0:30 remaining present: true\n",
			ioregOut:       "  \"AppleClamshellState\" = Yes\n",
			thresholds:     defaults,
			wantClass:      PowerClassLaptopACCharged,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(80),
			wantCharging:   powerBoolPtr(true),
			wantLidClosed:  powerBoolPtr(true),
			wantLowBattery: powerBoolPtr(false),
		},
		{
			name: "laptop on AC finishing charge",
			pmsetOut: "Now drawing from 'AC Power'\n" +
				" -InternalBattery-0 (id=12345678)\t99%; finishing charge; 0:05 remaining present: true\n",
			thresholds:     defaults,
			wantClass:      PowerClassLaptopACCharged,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(99),
			wantCharging:   powerBoolPtr(true),
			wantLowBattery: powerBoolPtr(false),
		},
		{
			name: "laptop on AC attached not charging below threshold",
			pmsetOut: "Now drawing from 'AC Power'\n" +
				" -InternalBattery-0 (id=12345678)\t75%; AC attached; not charging present: true\n",
			thresholds:     defaults,
			wantClass:      PowerClassLaptopACCharged,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(75),
			wantCharging:   powerBoolPtr(false),
			wantLowBattery: powerBoolPtr(false),
		},
		{
			name: "laptop on AC charging below threshold",
			pmsetOut: "Now drawing from 'AC Power'\n" +
				" -InternalBattery-0 (id=12345678)\t42%; charging; 1:15 remaining present: true\n",
			ioregOut:       "  \"AppleClamshellState\" = No\n",
			thresholds:     defaults,
			wantClass:      PowerClassLaptopACCharging,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(42),
			wantCharging:   powerBoolPtr(true),
			wantLidClosed:  powerBoolPtr(false),
			wantLowBattery: powerBoolPtr(false),
		},
		{
			name: "laptop on AC charging low battery",
			pmsetOut: "Now drawing from 'AC Power'\n" +
				" -InternalBattery-0 (id=12345678)\t15%; charging; 2:00 remaining present: true\n",
			thresholds:     defaults,
			wantClass:      PowerClassLaptopACCharging,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(15),
			wantCharging:   powerBoolPtr(true),
			wantLowBattery: powerBoolPtr(true),
		},
		{
			name: "laptop on battery normal level lid closed",
			pmsetOut: "Now drawing from 'Battery Power'\n" +
				" -InternalBattery-0 (id=12345678)\t63%; discharging; 4:20 remaining present: true\n",
			ioregOut:       "  \"AppleClamshellState\" = Yes\n",
			thresholds:     defaults,
			wantClass:      PowerClassLaptopBattery,
			wantSource:     PowerSourceBattery,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(63),
			wantCharging:   powerBoolPtr(false),
			wantLidClosed:  powerBoolPtr(true),
			wantLowBattery: powerBoolPtr(false),
		},
		{
			name: "laptop on battery low level",
			pmsetOut: "Now drawing from 'Battery Power'\n" +
				" -InternalBattery-0 (id=12345678)\t12%; discharging; 0:45 remaining present: true\n",
			ioregOut:       "  \"AppleClamshellState\" = No\n",
			thresholds:     defaults,
			wantClass:      PowerClassLaptopBattery,
			wantSource:     PowerSourceBattery,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(12),
			wantCharging:   powerBoolPtr(false),
			wantLidClosed:  powerBoolPtr(false),
			wantLowBattery: powerBoolPtr(true),
		},
		{
			name: "custom thresholds classify 70 pct charging as charged",
			pmsetOut: "Now drawing from 'AC Power'\n" +
				" -InternalBattery-0 (id=12345678)\t70%; charging; 0:45 remaining present: true\n",
			thresholds:     PowerStateThresholds{ChargedThresholdPct: 70, LowBatteryPct: 30},
			wantClass:      PowerClassLaptopACCharged,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(70),
			wantCharging:   powerBoolPtr(true),
			wantLowBattery: powerBoolPtr(false),
		},
		{
			name:       "empty pmset output returns unknown",
			pmsetOut:   "",
			thresholds: defaults,
			wantClass:  PowerClassUnknown,
			wantSource: PowerSourceUnknown,
		},
		{
			name:       "malformed corrupt pmset output returns unknown",
			pmsetOut:   "corrupt garbage %%% 99999% ???\n",
			ioregOut:   "AppleClamshellState = maybe\n",
			thresholds: defaults,
			wantClass:  PowerClassUnknown,
			wantSource: PowerSourceUnknown,
		},
		{
			name: "out-of-range battery percentage is ignored safely",
			pmsetOut: "Now drawing from 'Battery Power'\n" +
				" -InternalBattery-0 (id=12345678)\t999%; discharging; present: true\n",
			thresholds:     defaults,
			wantClass:      PowerClassLaptopBattery,
			wantSource:     PowerSourceBattery,
			wantHasBattery: powerBoolPtr(true),
			wantCharging:   powerBoolPtr(false),
		},
		{
			name: "internal battery with present false treated as no battery",
			pmsetOut: "Now drawing from 'AC Power'\n" +
				" -InternalBattery-0 (id=12345678)\t0%; discharging; present: false\n",
			thresholds:     defaults,
			wantClass:      PowerClassDesktopAC,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(false),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := parseDarwinPowerState(tt.pmsetOut, tt.ioregOut, tt.thresholds, now)
			assertPowerState(t, got, tt.wantClass, tt.wantSource, tt.wantHasBattery, tt.wantPct, tt.wantCharging, tt.wantLidClosed, tt.wantLowBattery)
			if err := ValidatePowerState(got); err != nil {
				t.Fatalf("ValidatePowerState() error = %v", err)
			}
			if got.ObservedAt != "2026-06-15T12:00:00Z" {
				t.Errorf("ObservedAt = %q, want %q", got.ObservedAt, "2026-06-15T12:00:00Z")
			}
		})
	}
}

func TestSampleLinuxPowerStateFromRoot_AllClassesAndEdgeCases(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	defaults := DefaultPowerStateThresholds()

	tests := []struct {
		name           string
		files          map[string]string
		thresholds     PowerStateThresholds
		wantClass      PowerClass
		wantSource     PowerSource
		wantHasBattery *bool
		wantPct        *int
		wantCharging   *bool
		wantLidClosed  *bool
		wantLowBattery *bool
	}{
		{
			name: "desktop with Mains online=1 and no battery",
			files: map[string]string{
				"sys/class/power_supply/AC/type":   "Mains\n",
				"sys/class/power_supply/AC/online": "1\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassDesktopAC,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(false),
		},
		{
			name: "desktop server with empty power_supply and DMI desktop chassis",
			files: map[string]string{
				"sys/class/dmi/id/chassis_type": "23\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassDesktopAC,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(false),
		},
		{
			name: "desktop ignores peripheral device-scoped battery",
			files: map[string]string{
				"sys/class/power_supply/AC/type":            "Mains\n",
				"sys/class/power_supply/AC/online":          "1\n",
				"sys/class/power_supply/hid-mouse/type":     "Battery\n",
				"sys/class/power_supply/hid-mouse/scope":    "Device\n",
				"sys/class/power_supply/hid-mouse/present":  "1\n",
				"sys/class/power_supply/hid-mouse/status":   "Discharging\n",
				"sys/class/power_supply/hid-mouse/capacity": "40\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassDesktopAC,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(false),
		},
		{
			name: "desktop ignores peripheral battery by name when scope file is absent",
			files: map[string]string{
				"sys/class/power_supply/AC/type":                  "Mains\n",
				"sys/class/power_supply/AC/online":                "1\n",
				"sys/class/power_supply/hidpp_battery_0/type":     "Battery\n",
				"sys/class/power_supply/hidpp_battery_0/present":  "1\n",
				"sys/class/power_supply/hidpp_battery_0/status":   "Discharging\n",
				"sys/class/power_supply/hidpp_battery_0/capacity": "35\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassDesktopAC,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(false),
		},
		{
			name: "unrecognized battery name without scope fails open to unknown not laptop_battery",
			files: map[string]string{
				"sys/class/power_supply/mystery_dev_0/type":     "Battery\n",
				"sys/class/power_supply/mystery_dev_0/present":  "1\n",
				"sys/class/power_supply/mystery_dev_0/status":   "Discharging\n",
				"sys/class/power_supply/mystery_dev_0/capacity": "55\n",
			},
			thresholds: defaults,
			wantClass:  PowerClassUnknown,
			wantSource: PowerSourceUnknown,
		},
		{
			name: "desktop DMI chassis with BAT0 missing scope fails open to unknown not laptop_battery",
			files: map[string]string{
				"sys/class/dmi/id/chassis_type":        "3\n",
				"sys/class/power_supply/BAT0/type":     "Battery\n",
				"sys/class/power_supply/BAT0/present":  "1\n",
				"sys/class/power_supply/BAT0/status":   "Discharging\n",
				"sys/class/power_supply/BAT0/capacity": "55\n",
			},
			thresholds: defaults,
			wantClass:  PowerClassUnknown,
			wantSource: PowerSourceUnknown,
		},
		{
			name: "Full battery with mains explicitly offline online=0 is NOT AC",
			files: map[string]string{
				"sys/class/power_supply/AC/type":       "Mains\n",
				"sys/class/power_supply/AC/online":     "0\n",
				"sys/class/power_supply/BAT0/type":     "Battery\n",
				"sys/class/power_supply/BAT0/present":  "1\n",
				"sys/class/power_supply/BAT0/capacity": "100\n",
				"sys/class/power_supply/BAT0/status":   "Full\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassLaptopBattery,
			wantSource:     PowerSourceBattery,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(100),
			wantCharging:   powerBoolPtr(false),
			wantLowBattery: powerBoolPtr(false),
		},
		{
			name: "Not charging battery with mains explicitly offline online=0 is NOT AC",
			files: map[string]string{
				"sys/class/power_supply/AC/type":       "Mains\n",
				"sys/class/power_supply/AC/online":     "0\n",
				"sys/class/power_supply/BAT0/type":     "Battery\n",
				"sys/class/power_supply/BAT0/present":  "1\n",
				"sys/class/power_supply/BAT0/capacity": "78\n",
				"sys/class/power_supply/BAT0/status":   "Not charging\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassLaptopBattery,
			wantSource:     PowerSourceBattery,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(78),
			wantCharging:   powerBoolPtr(false),
			wantLowBattery: powerBoolPtr(false),
		},
		{
			name: "laptop AC full with lid open",
			files: map[string]string{
				"sys/class/power_supply/ACAD/type":     "Mains\n",
				"sys/class/power_supply/ACAD/online":   "1\n",
				"sys/class/power_supply/BAT0/type":     "Battery\n",
				"sys/class/power_supply/BAT0/present":  "1\n",
				"sys/class/power_supply/BAT0/capacity": "100\n",
				"sys/class/power_supply/BAT0/status":   "Full\n",
				"proc/acpi/button/lid/LID0/state":      "state:      open\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassLaptopACCharged,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(100),
			wantCharging:   powerBoolPtr(false),
			wantLidClosed:  powerBoolPtr(false),
			wantLowBattery: powerBoolPtr(false),
		},
		{
			name: "laptop AC not charging at 75 pct",
			files: map[string]string{
				"sys/class/power_supply/ACAD/type":     "Mains\n",
				"sys/class/power_supply/ACAD/online":   "1\n",
				"sys/class/power_supply/BAT0/type":     "Battery\n",
				"sys/class/power_supply/BAT0/present":  "1\n",
				"sys/class/power_supply/BAT0/capacity": "75\n",
				"sys/class/power_supply/BAT0/status":   "Not charging\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassLaptopACCharged,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(75),
			wantCharging:   powerBoolPtr(false),
			wantLowBattery: powerBoolPtr(false),
		},
		{
			name: "laptop AC charging at or above threshold with lid closed",
			files: map[string]string{
				"sys/class/power_supply/USB0/type":     "USB\n",
				"sys/class/power_supply/USB0/online":   "1\n",
				"sys/class/power_supply/BAT0/type":     "Battery\n",
				"sys/class/power_supply/BAT0/present":  "1\n",
				"sys/class/power_supply/BAT0/capacity": "88\n",
				"sys/class/power_supply/BAT0/status":   "Charging\n",
				"proc/acpi/button/lid/LID0/state":      "state:      closed\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassLaptopACCharged,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(88),
			wantCharging:   powerBoolPtr(true),
			wantLidClosed:  powerBoolPtr(true),
			wantLowBattery: powerBoolPtr(false),
		},
		{
			name: "laptop AC charging below threshold",
			files: map[string]string{
				"sys/class/power_supply/AC/type":       "Mains\n",
				"sys/class/power_supply/AC/online":     "1\n",
				"sys/class/power_supply/BAT0/type":     "Battery\n",
				"sys/class/power_supply/BAT0/present":  "1\n",
				"sys/class/power_supply/BAT0/capacity": "45\n",
				"sys/class/power_supply/BAT0/status":   "Charging\n",
				"proc/acpi/button/lid/LID0/state":      "state:      open\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassLaptopACCharging,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(45),
			wantCharging:   powerBoolPtr(true),
			wantLidClosed:  powerBoolPtr(false),
			wantLowBattery: powerBoolPtr(false),
		},
		{
			name: "laptop on battery normal level lid closed",
			files: map[string]string{
				"sys/class/power_supply/AC/type":       "Mains\n",
				"sys/class/power_supply/AC/online":     "0\n",
				"sys/class/power_supply/BAT0/type":     "Battery\n",
				"sys/class/power_supply/BAT0/present":  "1\n",
				"sys/class/power_supply/BAT0/capacity": "60\n",
				"sys/class/power_supply/BAT0/status":   "Discharging\n",
				"proc/acpi/button/lid/LID0/state":      "state:      closed\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassLaptopBattery,
			wantSource:     PowerSourceBattery,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(60),
			wantCharging:   powerBoolPtr(false),
			wantLidClosed:  powerBoolPtr(true),
			wantLowBattery: powerBoolPtr(false),
		},
		{
			name: "laptop on battery low level",
			files: map[string]string{
				"sys/class/power_supply/AC/type":       "Mains\n",
				"sys/class/power_supply/AC/online":     "0\n",
				"sys/class/power_supply/BAT0/type":     "Battery\n",
				"sys/class/power_supply/BAT0/present":  "1\n",
				"sys/class/power_supply/BAT0/capacity": "15\n",
				"sys/class/power_supply/BAT0/status":   "Discharging\n",
				"proc/acpi/button/lid/LID0/state":      "state:      open\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassLaptopBattery,
			wantSource:     PowerSourceBattery,
			wantHasBattery: powerBoolPtr(true),
			wantPct:        powerIntPtr(15),
			wantCharging:   powerBoolPtr(false),
			wantLidClosed:  powerBoolPtr(false),
			wantLowBattery: powerBoolPtr(true),
		},
		{
			name:       "missing sysfs and procfs returns unknown",
			files:      map[string]string{},
			thresholds: defaults,
			wantClass:  PowerClassUnknown,
			wantSource: PowerSourceUnknown,
		},
		{
			name: "laptop DMI with no readable power_supply returns unknown",
			files: map[string]string{
				"sys/class/dmi/id/chassis_type": "10\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassUnknown,
			wantSource:     PowerSourceUnknown,
			wantHasBattery: powerBoolPtr(true),
		},
		{
			name: "corrupt and out-of-range sysfs values fail open cleanly",
			files: map[string]string{
				"sys/class/power_supply/AC/type":       "Mains\n",
				"sys/class/power_supply/AC/online":     "garbage\n",
				"sys/class/power_supply/BAT0/type":     "Battery\n",
				"sys/class/power_supply/BAT0/present":  "1\n",
				"sys/class/power_supply/BAT0/capacity": "999\n",
				"sys/class/power_supply/BAT0/status":   "corrupt\n",
				"proc/acpi/button/lid/LID0/state":      "state: unknown\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassUnknown,
			wantSource:     PowerSourceUnknown,
			wantHasBattery: powerBoolPtr(true),
		},
		{
			name: "empty battery bay present=0 ignored",
			files: map[string]string{
				"sys/class/power_supply/AC/type":      "Mains\n",
				"sys/class/power_supply/AC/online":    "1\n",
				"sys/class/power_supply/BAT0/type":    "Battery\n",
				"sys/class/power_supply/BAT0/present": "0\n",
			},
			thresholds:     defaults,
			wantClass:      PowerClassDesktopAC,
			wantSource:     PowerSourceAC,
			wantHasBattery: powerBoolPtr(false),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := writeLinuxFixtureTree(t, tt.files)
			got := sampleLinuxPowerStateFromRoot(root, tt.thresholds, now)
			assertPowerState(t, got, tt.wantClass, tt.wantSource, tt.wantHasBattery, tt.wantPct, tt.wantCharging, tt.wantLidClosed, tt.wantLowBattery)
			if err := ValidatePowerState(got); err != nil {
				t.Fatalf("ValidatePowerState() error = %v", err)
			}
		})
	}

	t.Run("cancelled context returns unknown without reading sysfs or DMI", func(t *testing.T) {
		t.Parallel()
		root := writeLinuxFixtureTree(t, map[string]string{
			"sys/class/dmi/id/chassis_type": "23\n",
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got := sampleLinuxPowerStateFromRootContext(ctx, root, defaults, now)
		if got.Class != PowerClassUnknown || got.Source != PowerSourceUnknown {
			t.Fatalf("cancelled Linux probe returned (%q, %q), want (unknown, unknown)", got.Class, got.Source)
		}
	})
}

func TestNormalizeAndValidatePowerState(t *testing.T) {
	t.Parallel()

	if NormalizePowerState(nil) != nil {
		t.Fatal("NormalizePowerState(nil) != nil")
	}
	if err := ValidatePowerState(nil); err == nil {
		t.Fatal("ValidatePowerState(nil) = nil, want error")
	}

	malformed := &HostPowerState{
		Class:      PowerClass("bogus_class"),
		Source:     PowerSource("solar"),
		HasBattery: powerBoolPtr(true),
		BatteryPct: powerIntPtr(-50),
		Charging:   powerBoolPtr(true),
		LidClosed:  powerBoolPtr(false),
		LowBattery: powerBoolPtr(true),
		ObservedAt: "not-a-timestamp",
	}
	if err := ValidatePowerState(malformed); err == nil {
		t.Fatal("ValidatePowerState(malformed) = nil, want error")
	}

	sanitized := NormalizePowerState(malformed)
	if err := ValidatePowerState(sanitized); err != nil {
		t.Fatalf("ValidatePowerState(NormalizePowerState(malformed)) error = %v", err)
	}
	if sanitized.Class != PowerClassUnknown {
		t.Errorf("Class = %q, want %q", sanitized.Class, PowerClassUnknown)
	}
	if sanitized.Source != PowerSourceUnknown {
		t.Errorf("Source = %q, want %q", sanitized.Source, PowerSourceUnknown)
	}
	if sanitized.BatteryPct != nil {
		t.Errorf("BatteryPct = %v, want nil for out-of-range -50", *sanitized.BatteryPct)
	}
	if sanitized.ObservedAt != "" {
		t.Errorf("ObservedAt = %q, want empty for invalid timestamp", sanitized.ObservedAt)
	}

	// Mutating original pointer fields must not affect sanitized copy.
	*malformed.HasBattery = false
	if sanitized.HasBattery == nil || !*sanitized.HasBattery {
		t.Error("NormalizePowerState did not defensively copy HasBattery")
	}

	// Upper out-of-range percentage also dropped; boundary values 0 and 100 survive.
	over := NormalizePowerState(&HostPowerState{
		Class:      PowerClassLaptopBattery,
		Source:     PowerSourceBattery,
		BatteryPct: powerIntPtr(999),
	})
	if over.BatteryPct != nil {
		t.Errorf("BatteryPct for 999 = %v, want nil", *over.BatteryPct)
	}
	for _, boundary := range []int{0, 100} {
		ps := NormalizePowerState(&HostPowerState{
			Class:      PowerClassLaptopBattery,
			Source:     PowerSourceBattery,
			BatteryPct: powerIntPtr(boundary),
		})
		if ps.BatteryPct == nil || *ps.BatteryPct != boundary {
			t.Errorf("boundary BatteryPct %d = %v, want %d", boundary, ps.BatteryPct, boundary)
		}
	}
}

func TestHeartbeatService_PowerStateRoundTripsAndResilience(t *testing.T) {
	t.Parallel()

	t.Run("valid power state round-trips on wire", func(t *testing.T) {
		t.Parallel()
		var (
			mu   sync.Mutex
			body []byte
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			body = b
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
		}))
		t.Cleanup(srv.Close)

		hs := NewHeartbeatService(HeartbeatOptions{
			WorkerID:        "wkr_power_valid",
			Hostname:        "host-a",
			OrchestratorURL: srv.URL,
			RuntimeJWT:      "runtime.jwt.value",
			IntervalSeconds: 60,
			GetActiveCount:  func() int { return 1 },
			GetMaxCount:     func() int { return 4 },
			GetStatus:       func() RegistrationStatus { return RegistrationIdle },
			GetPowerState: func() *HostPowerState {
				return &HostPowerState{
					Class:      PowerClassLaptopACCharged,
					Source:     PowerSourceAC,
					HasBattery: powerBoolPtr(true),
					BatteryPct: powerIntPtr(95),
					Charging:   powerBoolPtr(false),
					LidClosed:  powerBoolPtr(true),
					LowBattery: powerBoolPtr(false),
					ObservedAt: "2026-06-15T12:00:00Z",
				}
			},
		})
		if err := hs.sendOneResult(context.Background()); err != nil {
			t.Fatalf("sendOneResult() error = %v", err)
		}

		mu.Lock()
		raw := append([]byte(nil), body...)
		mu.Unlock()

		var wire struct {
			PowerState *HostPowerState `json:"powerState"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatalf("unmarshal heartbeat wire body: %v", err)
		}
		assertPowerState(t, wire.PowerState, PowerClassLaptopACCharged, PowerSourceAC,
			powerBoolPtr(true), powerIntPtr(95), powerBoolPtr(false), powerBoolPtr(true), powerBoolPtr(false))
	})

	t.Run("nil missing malformed and panicking power state never fail heartbeat", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name            string
			getPowerState   func() *HostPowerState
			wantKeyPresent  bool
			wantClass       PowerClass
			wantSource      PowerSource
			wantWarnContain string
		}{
			{
				name:           "nil callback omits powerState",
				getPowerState:  nil,
				wantKeyPresent: false,
			},
			{
				name:           "callback returning nil omits powerState",
				getPowerState:  func() *HostPowerState { return nil },
				wantKeyPresent: false,
			},
			{
				name: "malformed class source and negative pct are sanitized",
				getPowerState: func() *HostPowerState {
					return &HostPowerState{
						Class:      PowerClass("invalid_class"),
						Source:     PowerSource("invalid_source"),
						BatteryPct: powerIntPtr(-50),
						ObservedAt: "bad-time",
					}
				},
				wantKeyPresent: true,
				wantClass:      PowerClassUnknown,
				wantSource:     PowerSourceUnknown,
			},
			{
				name: "over-100 pct is sanitized without failing heartbeat",
				getPowerState: func() *HostPowerState {
					return &HostPowerState{
						Class:      PowerClassLaptopBattery,
						Source:     PowerSourceBattery,
						BatteryPct: powerIntPtr(999),
					}
				},
				wantKeyPresent: true,
				wantClass:      PowerClassLaptopBattery,
				wantSource:     PowerSourceBattery,
			},
			{
				name: "panicking callback is recovered and heartbeat succeeds",
				getPowerState: func() *HostPowerState {
					panic("simulated probe crash")
				},
				wantKeyPresent:  false,
				wantWarnContain: "power state sampler panicked",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var (
					mu       sync.Mutex
					body     []byte
					requests int
					warns    []string
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					b, _ := io.ReadAll(r.Body)
					mu.Lock()
					requests++
					body = b
					mu.Unlock()
					w.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
				}))
				t.Cleanup(srv.Close)

				hs := NewHeartbeatService(HeartbeatOptions{
					WorkerID:        "wkr_power_resilient",
					Hostname:        "host-b",
					OrchestratorURL: srv.URL,
					RuntimeJWT:      "runtime.jwt.value",
					IntervalSeconds: 60,
					GetActiveCount:  func() int { return 0 },
					GetMaxCount:     func() int { return 2 },
					GetStatus:       func() RegistrationStatus { return RegistrationIdle },
					GetPowerState:   tc.getPowerState,
					LogWarn: func(format string, _ ...any) {
						mu.Lock()
						warns = append(warns, format)
						mu.Unlock()
					},
				})

				if err := hs.sendOneResult(context.Background()); err != nil {
					t.Fatalf("sendOneResult() error = %v, want nil", err)
				}

				mu.Lock()
				gotRequests := requests
				raw := append([]byte(nil), body...)
				gotWarns := append([]string(nil), warns...)
				mu.Unlock()

				if gotRequests != 1 {
					t.Fatalf("heartbeat HTTP requests = %d, want 1", gotRequests)
				}

				var decoded map[string]any
				if err := json.Unmarshal(raw, &decoded); err != nil {
					t.Fatalf("wire body is not valid JSON: %v (%s)", err, raw)
				}
				_, present := decoded["powerState"]
				if present != tc.wantKeyPresent {
					t.Fatalf("powerState key present = %v, want %v (body: %s)", present, tc.wantKeyPresent, raw)
				}
				if tc.wantKeyPresent {
					var wire struct {
						PowerState *HostPowerState `json:"powerState"`
					}
					if err := json.Unmarshal(raw, &wire); err != nil {
						t.Fatalf("unmarshal powerState: %v", err)
					}
					if err := ValidatePowerState(wire.PowerState); err != nil {
						t.Fatalf("wire powerState failed validation: %v", err)
					}
					if wire.PowerState.Class != tc.wantClass {
						t.Errorf("wire powerState.Class = %q, want %q", wire.PowerState.Class, tc.wantClass)
					}
					if wire.PowerState.Source != tc.wantSource {
						t.Errorf("wire powerState.Source = %q, want %q", wire.PowerState.Source, tc.wantSource)
					}
					if wire.PowerState.BatteryPct != nil {
						t.Errorf("wire powerState.BatteryPct = %v, want nil after sanitizing out-of-range input", *wire.PowerState.BatteryPct)
					}
				}
				if tc.wantWarnContain != "" {
					found := false
					for _, w := range gotWarns {
						if strings.Contains(w, tc.wantWarnContain) {
							found = true
							break
						}
					}
					if !found {
						t.Errorf("expected warning containing %q, got %v", tc.wantWarnContain, gotWarns)
					}
				}
			})
		}
	})
}

func TestPowerWatcher_DebounceAndMeaningfulTransitions(t *testing.T) {
	t.Parallel()

	t.Run("rapid burst coalesces to one emit and pct-only drift does not emit", func(t *testing.T) {
		t.Parallel()

		var (
			stateMu sync.Mutex
			current = &HostPowerState{
				Class:      PowerClassLaptopACCharged,
				Source:     PowerSourceAC,
				HasBattery: powerBoolPtr(true),
				BatteryPct: powerIntPtr(95),
				LowBattery: powerBoolPtr(false),
			}
			emitsMu sync.Mutex
			emits   []struct{ prev, next *HostPowerState }
			emitCh  = make(chan struct{}, 10)
		)

		setState := func(ps *HostPowerState) {
			stateMu.Lock()
			current = ps
			stateMu.Unlock()
		}

		pw := NewPowerWatcher(PowerWatcherOptions{
			SampleFunc: func() *HostPowerState {
				stateMu.Lock()
				defer stateMu.Unlock()
				return clonePowerState(current)
			},
			OnTransition: func(prev, next *HostPowerState) {
				emitsMu.Lock()
				emits = append(emits, struct{ prev, next *HostPowerState }{prev: prev, next: next})
				emitsMu.Unlock()
				select {
				case emitCh <- struct{}{}:
				default:
				}
			},
			PollInterval:     5 * time.Millisecond,
			DebounceDuration: 40 * time.Millisecond,
			MinEmitInterval:  -1,
			RateWindow:       time.Minute,
			MaxEmitsPerMin:   10,
		})
		pw.Start(context.Background())
		t.Cleanup(pw.Stop)

		select {
		case <-pw.Ready():
		case <-time.After(500 * time.Millisecond):
			t.Fatal("timed out waiting for baseline")
		}

		// Battery percentage drift with identical routing posture should NOT emit.
		setState(&HostPowerState{
			Class:      PowerClassLaptopACCharged,
			Source:     PowerSourceAC,
			HasBattery: powerBoolPtr(true),
			BatteryPct: powerIntPtr(90),
			LowBattery: powerBoolPtr(false),
		})
		time.Sleep(70 * time.Millisecond)

		emitsMu.Lock()
		if len(emits) != 0 {
			t.Fatalf("pct-only drift triggered %d emits, want 0", len(emits))
		}
		emitsMu.Unlock()

		// Rapid burst within debounce window: A -> B -> C should coalesce into 1 emit (A -> C).
		setState(&HostPowerState{
			Class:      PowerClassLaptopACCharging,
			Source:     PowerSourceAC,
			HasBattery: powerBoolPtr(true),
			BatteryPct: powerIntPtr(70),
			LowBattery: powerBoolPtr(false),
		})
		time.Sleep(15 * time.Millisecond)
		setState(&HostPowerState{
			Class:      PowerClassLaptopBattery,
			Source:     PowerSourceBattery,
			HasBattery: powerBoolPtr(true),
			BatteryPct: powerIntPtr(68),
			LowBattery: powerBoolPtr(false),
		})

		select {
		case <-emitCh:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("timed out waiting for coalesced transition emit")
		}

		time.Sleep(80 * time.Millisecond)

		emitsMu.Lock()
		defer emitsMu.Unlock()
		if len(emits) != 1 {
			t.Fatalf("burst emit count = %d, want 1", len(emits))
		}
		if emits[0].prev.Class != PowerClassLaptopACCharged || emits[0].next.Class != PowerClassLaptopBattery {
			t.Fatalf("coalesced transition = %s -> %s, want %s -> %s",
				emits[0].prev.Class, emits[0].next.Class,
				PowerClassLaptopACCharged, PowerClassLaptopBattery)
		}
	})

	t.Run("lidClosed and lowBattery changes trigger transitions", func(t *testing.T) {
		t.Parallel()

		var (
			stateMu sync.Mutex
			current = &HostPowerState{
				Class:      PowerClassLaptopBattery,
				Source:     PowerSourceBattery,
				HasBattery: powerBoolPtr(true),
				BatteryPct: powerIntPtr(50),
				LidClosed:  powerBoolPtr(false),
				LowBattery: powerBoolPtr(false),
			}
			emits  []*HostPowerState
			emitMu sync.Mutex
			emitCh = make(chan struct{}, 10)
		)

		pw := NewPowerWatcher(PowerWatcherOptions{
			SampleFunc: func() *HostPowerState {
				stateMu.Lock()
				defer stateMu.Unlock()
				return clonePowerState(current)
			},
			OnTransition: func(_, next *HostPowerState) {
				emitMu.Lock()
				emits = append(emits, next)
				emitMu.Unlock()
				select {
				case emitCh <- struct{}{}:
				default:
				}
			},
			PollInterval:     5 * time.Millisecond,
			DebounceDuration: 20 * time.Millisecond,
			MinEmitInterval:  -1,
			RateWindow:       time.Minute,
			MaxEmitsPerMin:   10,
		})
		pw.Start(context.Background())
		t.Cleanup(pw.Stop)

		select {
		case <-pw.Ready():
		case <-time.After(500 * time.Millisecond):
			t.Fatal("timed out waiting for baseline")
		}

		// Lid closes (Class and Source unchanged).
		stateMu.Lock()
		current.LidClosed = powerBoolPtr(true)
		stateMu.Unlock()
		select {
		case <-emitCh:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("timed out waiting for lidClosed transition")
		}

		// LowBattery flips true (Class, Source, LidClosed unchanged).
		stateMu.Lock()
		current.BatteryPct = powerIntPtr(15)
		current.LowBattery = powerBoolPtr(true)
		stateMu.Unlock()
		select {
		case <-emitCh:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("timed out waiting for lowBattery transition")
		}

		emitMu.Lock()
		defer emitMu.Unlock()
		if len(emits) != 2 {
			t.Fatalf("emits = %d, want 2", len(emits))
		}
		if emits[0].LidClosed == nil || !*emits[0].LidClosed {
			t.Errorf("first transition LidClosed = %v, want true", emits[0].LidClosed)
		}
		if emits[1].LowBattery == nil || !*emits[1].LowBattery {
			t.Errorf("second transition LowBattery = %v, want true", emits[1].LowBattery)
		}
	})
}

func TestPowerWatcher_AntiStormBound(t *testing.T) {
	t.Parallel()

	const maxEmits = 3

	var (
		stateMu   sync.Mutex
		onBattery bool
		emitCount atomic.Int32
	)

	pw := NewPowerWatcher(PowerWatcherOptions{
		SampleFunc: func() *HostPowerState {
			stateMu.Lock()
			batt := onBattery
			stateMu.Unlock()
			if batt {
				return &HostPowerState{Class: PowerClassLaptopBattery, Source: PowerSourceBattery}
			}
			return &HostPowerState{Class: PowerClassLaptopACCharged, Source: PowerSourceAC}
		},
		OnTransition: func(_, _ *HostPowerState) {
			emitCount.Add(1)
		},
		PollInterval:     3 * time.Millisecond,
		DebounceDuration: 8 * time.Millisecond,
		MinEmitInterval:  -1,
		RateWindow:       10 * time.Second,
		MaxEmitsPerMin:   maxEmits,
	})
	pw.Start(context.Background())
	t.Cleanup(pw.Stop)

	select {
	case <-pw.Ready():
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for baseline")
	}

	// Drive 50 sustained flapping transitions, each lasting past the 8ms debounce
	// window so debounce alone cannot suppress them — only the storm bound can.
	for i := 0; i < 50; i++ {
		stateMu.Lock()
		onBattery = !onBattery
		stateMu.Unlock()
		time.Sleep(15 * time.Millisecond)
	}

	got := emitCount.Load()
	if got == 0 {
		t.Fatal("expected at least 1 transition emit during flapping test, got 0")
	}
	if got > maxEmits {
		t.Fatalf("anti-storm bound violated: got %d emits across 50 transitions, want <= %d", got, maxEmits)
	}
}

func TestPowerWatcher_PanicRecoveryAndConcurrentHeartbeatRace(t *testing.T) {
	t.Parallel()

	var (
		beats atomic.Int32
		flip  atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		beats.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
	}))
	t.Cleanup(srv.Close)

	samplePower := func() *HostPowerState {
		if flip.Load() {
			return &HostPowerState{
				Class:      PowerClassLaptopBattery,
				Source:     PowerSourceBattery,
				HasBattery: powerBoolPtr(true),
				BatteryPct: powerIntPtr(55),
				LowBattery: powerBoolPtr(false),
			}
		}
		return &HostPowerState{
			Class:      PowerClassLaptopACCharged,
			Source:     PowerSourceAC,
			HasBattery: powerBoolPtr(true),
			BatteryPct: powerIntPtr(95),
			LowBattery: powerBoolPtr(false),
		}
	}

	var (
		hbRef       atomic.Pointer[HeartbeatService]
		sampleCalls atomic.Int32
	)
	pwCtx, pwCancel := context.WithCancel(context.Background())
	pw := NewPowerWatcher(PowerWatcherOptions{
		SampleContextFunc: func(_ context.Context) *HostPowerState {
			if sampleCalls.Add(1) == 2 {
				panic("transient sampler panic")
			}
			return samplePower()
		},
		OnTransition: func(_, _ *HostPowerState) {
			hb := hbRef.Load()
			if hb == nil {
				return
			}
			sendCtx, cancel := context.WithTimeout(pwCtx, time.Second)
			defer cancel()
			_ = hb.SendNow(sendCtx)
		},
		PollInterval:     5 * time.Millisecond,
		DebounceDuration: 15 * time.Millisecond,
		MinEmitInterval:  20 * time.Millisecond,
		RateWindow:       time.Minute,
		MaxEmitsPerMin:   10,
	})

	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID:        "wkr_power_race",
		Hostname:        "host-race",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "runtime.jwt.value",
		IntervalSeconds: 1,
		GetActiveCount:  func() int { return 0 },
		GetMaxCount:     func() int { return 4 },
		GetStatus:       func() RegistrationStatus { return RegistrationIdle },
		GetPowerState:   pw.CachedState,
	})
	hbRef.Store(hs)
	hs.Start()
	t.Cleanup(hs.Stop)
	pw.Start(pwCtx)

	select {
	case <-pw.Ready():
	case <-time.After(500 * time.Millisecond):
		pwCancel()
		pw.Stop()
		t.Fatal("timed out waiting for baseline")
	}

	for i := 0; i < 6; i++ {
		flip.Store(i%2 == 1)
		time.Sleep(30 * time.Millisecond)
	}

	pwCancel()
	pw.Stop()
	pw.Stop()
	if pw.IsRunning() {
		t.Fatal("PowerWatcher still reports running after Stop()")
	}

	hs.Stop()
	if beats.Load() < 2 {
		t.Fatalf("expected at least 2 heartbeats (initial + power transitions), got %d", beats.Load())
	}
}

func TestSamplePowerState_SmokeValid(t *testing.T) {
	t.Parallel()
	ps := SamplePowerState()
	if err := ValidatePowerState(ps); err != nil {
		t.Fatalf("SamplePowerState() returned invalid state: %v (%+v)", err, ps)
	}
}

func TestDaemon_HeartbeatUsesCachedPowerStateNeverInlineProbe(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	cfg := DefaultConfig()
	cfg.Machine.ID = "test-machine"
	cfg.Capacity.MaxConcurrentSessions = 4
	cfg.Projects = []ProjectConfig{{ID: "demo", Repository: "github.com/example/repo"}}
	cfg.Orchestrator.URL = "http://127.0.0.1:1"
	cfg.Orchestrator.AuthToken = "local-stub-no-token"
	cfgPath := filepath.Join(tmp, "daemon.yaml")
	if err := WriteConfig(cfgPath, cfg); err != nil {
		t.Fatalf("WriteConfig() error = %v", err)
	}
	jwtPath := filepath.Join(tmp, "jwt.json")

	var (
		probeCalls     atomic.Int32
		probeStarted   = make(chan struct{}, 1)
		probeCancelled = make(chan struct{}, 1)
	)
	d := New(Options{
		ConfigPath: cfgPath,
		JWTPath:    jwtPath,
		SkipWizard: true,
		HTTPPort:   0,
	})
	d.powerSampleFunc = func(ctx context.Context) *HostPowerState {
		probeCalls.Add(1)
		select {
		case probeStarted <- struct{}{}:
		default:
		}
		<-ctx.Done()
		select {
		case probeCancelled <- struct{}{}:
		default:
		}
		return unknownPowerState(time.Now().UTC())
	}

	startBegin := time.Now()
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("Daemon.Start() error = %v", err)
	}
	if startElapsed := time.Since(startBegin); startElapsed > 2*time.Second {
		_ = d.Stop(context.Background())
		t.Fatalf("Daemon.Start() took %v while power probe hung (should not block on 5s probe)", startElapsed)
	}

	select {
	case <-probeStarted:
	case <-time.After(500 * time.Millisecond):
		_ = d.Stop(context.Background())
		t.Fatal("daemon power watcher probe never started")
	}

	// Trigger an immediate heartbeat while the probe is hung: it must read the
	// watcher's cache (unknown before first sample), complete quickly, and
	// NEVER invoke the probe inline.
	beatStart := time.Now()
	if err := d.heartbeat.SendNow(context.Background()); err != nil {
		_ = d.Stop(context.Background())
		t.Fatalf("heartbeat.SendNow() error = %v", err)
	}
	if beatElapsed := time.Since(beatStart); beatElapsed > 1*time.Second {
		_ = d.Stop(context.Background())
		t.Fatalf("heartbeat.SendNow() took %v while power probe hung, want < 1s (5s probe must not run inline)", beatElapsed)
	}
	last := d.heartbeat.LastPayload()
	if last.PowerState == nil || last.PowerState.Class != PowerClassUnknown || last.PowerState.Source != PowerSourceUnknown {
		_ = d.Stop(context.Background())
		t.Fatalf("heartbeat PowerState while first probe hung = %+v, want unknown/unknown", last.PowerState)
	}
	if calls := probeCalls.Load(); calls != 1 {
		_ = d.Stop(context.Background())
		t.Fatalf("power probe calls = %d, want 1 (heartbeat must read cache, never probe inline)", calls)
	}

	stopStart := time.Now()
	if err := d.Stop(context.Background()); err != nil {
		t.Fatalf("Daemon.Stop() error = %v", err)
	}
	if stopElapsed := time.Since(stopStart); stopElapsed > 1*time.Second {
		t.Fatalf("Daemon.Stop() took %v to cancel hung power probe", stopElapsed)
	}
	select {
	case <-probeCancelled:
	default:
		t.Fatal("Daemon.Stop() did not cancel in-flight hung power probe")
	}
}

func writeLinuxFixtureTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	return root
}

func assertPowerState(
	t *testing.T,
	got *HostPowerState,
	wantClass PowerClass,
	wantSource PowerSource,
	wantHasBattery *bool,
	wantPct *int,
	wantCharging *bool,
	wantLidClosed *bool,
	wantLowBattery *bool,
) {
	t.Helper()
	if got == nil {
		t.Fatal("HostPowerState is nil")
	}
	if got.Class != wantClass {
		t.Errorf("Class = %q, want %q", got.Class, wantClass)
	}
	if got.Source != wantSource {
		t.Errorf("Source = %q, want %q", got.Source, wantSource)
	}
	assertBoolPtr(t, "HasBattery", got.HasBattery, wantHasBattery)
	assertIntPtr(t, "BatteryPct", got.BatteryPct, wantPct)
	assertBoolPtr(t, "Charging", got.Charging, wantCharging)
	assertBoolPtr(t, "LidClosed", got.LidClosed, wantLidClosed)
	assertBoolPtr(t, "LowBattery", got.LowBattery, wantLowBattery)
}

func assertBoolPtr(t *testing.T, field string, got, want *bool) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Errorf("%s = %v, want nil", field, *got)
		}
		return
	}
	if got == nil {
		t.Errorf("%s = nil, want %v", field, *want)
		return
	}
	if *got != *want {
		t.Errorf("%s = %v, want %v", field, *got, *want)
	}
}

func assertIntPtr(t *testing.T, field string, got, want *int) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Errorf("%s = %d, want nil", field, *got)
		}
		return
	}
	if got == nil {
		t.Errorf("%s = nil, want %d", field, *want)
		return
	}
	if *got != *want {
		t.Errorf("%s = %d, want %d", field, *got, *want)
	}
}
