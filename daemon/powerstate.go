package daemon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PowerClass categorizes the host's current power posture for scheduling and
// telemetry. Values are stable wire strings carried on daemon heartbeats.
type PowerClass string

// Host power classification constants.
const (
	PowerClassDesktopAC        PowerClass = "desktop_ac"
	PowerClassLaptopACCharged  PowerClass = "laptop_ac_charged"
	PowerClassLaptopACCharging PowerClass = "laptop_ac_charging"
	PowerClassLaptopBattery    PowerClass = "laptop_battery"
	PowerClassUnknown          PowerClass = "unknown"
)

// PowerSource identifies the host's active power supply.
type PowerSource string

// Host power source constants.
const (
	PowerSourceAC      PowerSource = "ac"
	PowerSourceBattery PowerSource = "battery"
	PowerSourceUnknown PowerSource = "unknown"
)

// Default thresholds, staleness TTL, and watcher bounds for host power
// telemetry.
//
// Idle cost budget: at DefaultPowerPollInterval (30s), the background watcher
// takes 2,880 samples/day. On macOS each sample invokes at most two short-lived
// read-only commands (pmset + ioreg) under one shared DefaultProbeTimeout
// deadline (<= 5,760 subprocesses/day); on Linux sampling reads sysfs/procfs
// directly (0 subprocesses/day). Heartbeats never probe inline and read only
// the watcher's in-memory cache.
const (
	// DefaultChargedThresholdPct is the battery percentage at or above which
	// a plugged-in laptop is classified as laptop_ac_charged rather than
	// laptop_ac_charging.
	DefaultChargedThresholdPct = 80
	// DefaultLowBatteryPct is the battery percentage at or below which
	// LowBattery is reported as true (inclusive: pct <= 20).
	DefaultLowBatteryPct = 20

	// DefaultProbeTimeout is the single overall deadline shared across all
	// OS commands/reads for one power state sample.
	DefaultProbeTimeout = 5 * time.Second
	// DefaultProbeWaitDelay bounds how long exec.CommandContext waits for
	// child/grandchild stdout/stderr pipes to close after context cancellation
	// kills the direct probe process.
	DefaultProbeWaitDelay = 500 * time.Millisecond
	// DefaultPowerStopTimeout bounds how long PowerWatcher.Stop waits for the
	// background watcher goroutine to exit after cancellation.
	DefaultPowerStopTimeout = 2 * time.Second
	// DefaultPowerPollInterval is the default polling cadence for
	// PowerWatcher (30s = 2,880 samples/day; <= 5,760 macOS subprocesses/day,
	// 0 Linux subprocesses/day).
	DefaultPowerPollInterval = 30 * time.Second
	// DefaultPowerStateMaxAge is the default staleness TTL (3 * poll interval)
	// after which PowerWatcher.CachedState degrades to unknown.
	DefaultPowerStateMaxAge = 3 * DefaultPowerPollInterval
	// DefaultPowerDebounce is the default settle window before a power state
	// transition re-samples and fires OnTransition.
	DefaultPowerDebounce = 500 * time.Millisecond
	// DefaultPowerMinEmitInterval is the default minimum spacing between
	// consecutive transition callbacks.
	DefaultPowerMinEmitInterval = 5 * time.Second
	// DefaultPowerRateWindow is the default sliding window for capping
	// transition callbacks under flapping hardware.
	DefaultPowerRateWindow = 1 * time.Minute
	// DefaultPowerMaxEmitsPerMin is the default maximum number of transition
	// callbacks permitted within DefaultPowerRateWindow.
	DefaultPowerMaxEmitsPerMin = 6
)

// PowerStateThresholds configures battery classification cutoffs. Zero or
// out-of-range values fall back to package defaults.
type PowerStateThresholds struct {
	ChargedThresholdPct int
	LowBatteryPct       int
}

// DefaultPowerStateThresholds returns the package default classification
// thresholds.
func DefaultPowerStateThresholds() PowerStateThresholds {
	return PowerStateThresholds{
		ChargedThresholdPct: DefaultChargedThresholdPct,
		LowBatteryPct:       DefaultLowBatteryPct,
	}
}

func normalizePowerThresholds(t PowerStateThresholds) PowerStateThresholds {
	if t.ChargedThresholdPct <= 0 || t.ChargedThresholdPct > 100 {
		t.ChargedThresholdPct = DefaultChargedThresholdPct
	}
	if t.LowBatteryPct <= 0 || t.LowBatteryPct > 100 {
		t.LowBatteryPct = DefaultLowBatteryPct
	}
	return t
}

// HostPowerState describes the host's current power posture as reported on
// daemon heartbeats. Every detail field is additive and omitted when
// unavailable.
type HostPowerState struct {
	Class      PowerClass  `json:"class"`
	Source     PowerSource `json:"source"`
	HasBattery *bool       `json:"hasBattery,omitempty"`
	BatteryPct *int        `json:"batteryPct,omitempty"`
	Charging   *bool       `json:"charging,omitempty"`
	LidClosed  *bool       `json:"lidClosed,omitempty"`
	LowBattery *bool       `json:"lowBattery,omitempty"`
	Stale      bool        `json:"stale,omitempty"`
	ObservedAt string      `json:"observedAt,omitempty"`
}

// ValidatePowerState verifies that ps contains only recognized enum values,
// in-range battery percentages ([0, 100]), and a valid RFC3339 ObservedAt
// timestamp when present.
func ValidatePowerState(ps *HostPowerState) error {
	if ps == nil {
		return errors.New("power state is nil")
	}
	if !isValidPowerClass(ps.Class) {
		return fmt.Errorf("invalid power class %q", ps.Class)
	}
	if !isValidPowerSource(ps.Source) {
		return fmt.Errorf("invalid power source %q", ps.Source)
	}
	if ps.BatteryPct != nil && (*ps.BatteryPct < 0 || *ps.BatteryPct > 100) {
		return fmt.Errorf("battery percentage %d out of range [0, 100]", *ps.BatteryPct)
	}
	if ps.ObservedAt != "" {
		if _, err := time.Parse(time.RFC3339, ps.ObservedAt); err != nil {
			return fmt.Errorf("invalid observedAt timestamp %q: %w", ps.ObservedAt, err)
		}
	}
	return nil
}

// NormalizePowerState returns a defensive, sanitized copy of ps suitable for
// wire serialization. Unrecognized classes or sources are downgraded to
// "unknown", out-of-range BatteryPct values are dropped, and invalid
// ObservedAt timestamps are cleared. A nil input returns nil.
func NormalizePowerState(ps *HostPowerState) *HostPowerState {
	if ps == nil {
		return nil
	}
	out := &HostPowerState{
		Class:  ps.Class,
		Source: ps.Source,
	}
	if !isValidPowerClass(out.Class) {
		out.Class = PowerClassUnknown
	}
	if !isValidPowerSource(out.Source) {
		out.Source = PowerSourceUnknown
	}
	if ps.HasBattery != nil {
		out.HasBattery = powerBoolPtr(*ps.HasBattery)
	}
	if ps.BatteryPct != nil && *ps.BatteryPct >= 0 && *ps.BatteryPct <= 100 {
		out.BatteryPct = powerIntPtr(*ps.BatteryPct)
	}
	if ps.Charging != nil {
		out.Charging = powerBoolPtr(*ps.Charging)
	}
	if ps.LidClosed != nil {
		out.LidClosed = powerBoolPtr(*ps.LidClosed)
	}
	if ps.LowBattery != nil {
		out.LowBattery = powerBoolPtr(*ps.LowBattery)
	}
	out.Stale = ps.Stale
	if ps.ObservedAt != "" {
		if ts, err := time.Parse(time.RFC3339, ps.ObservedAt); err == nil {
			out.ObservedAt = ts.UTC().Format(time.RFC3339)
		}
	}
	return out
}

func clonePowerState(ps *HostPowerState) *HostPowerState {
	if ps == nil {
		return nil
	}
	out := &HostPowerState{
		Class:      ps.Class,
		Source:     ps.Source,
		Stale:      ps.Stale,
		ObservedAt: ps.ObservedAt,
	}
	if ps.HasBattery != nil {
		out.HasBattery = powerBoolPtr(*ps.HasBattery)
	}
	if ps.BatteryPct != nil {
		out.BatteryPct = powerIntPtr(*ps.BatteryPct)
	}
	if ps.Charging != nil {
		out.Charging = powerBoolPtr(*ps.Charging)
	}
	if ps.LidClosed != nil {
		out.LidClosed = powerBoolPtr(*ps.LidClosed)
	}
	if ps.LowBattery != nil {
		out.LowBattery = powerBoolPtr(*ps.LowBattery)
	}
	return out
}

func isValidPowerClass(c PowerClass) bool {
	switch c {
	case PowerClassDesktopAC,
		PowerClassLaptopACCharged,
		PowerClassLaptopACCharging,
		PowerClassLaptopBattery,
		PowerClassUnknown:
		return true
	default:
		return false
	}
}

func isValidPowerSource(s PowerSource) bool {
	switch s {
	case PowerSourceAC, PowerSourceBattery, PowerSourceUnknown:
		return true
	default:
		return false
	}
}

func powerBoolPtr(v bool) *bool { return &v }
func powerIntPtr(v int) *int    { return &v }

// SamplePowerState probes the local host's power posture using stdlib-only OS
// interfaces under a single DefaultProbeTimeout overall deadline. It is
// fail-open and panic-recovered: on unsupported operating systems or probe
// failures it returns a valid unknown HostPowerState.
func SamplePowerState() *HostPowerState {
	return SamplePowerStateContext(context.Background())
}

// SamplePowerStateContext probes the local host's power posture under a single
// overall deadline bounded by both ctx and DefaultProbeTimeout.
func SamplePowerStateContext(ctx context.Context) *HostPowerState {
	return SamplePowerStateWithThresholdsContext(ctx, DefaultPowerStateThresholds())
}

// SamplePowerStateWithThresholds probes the local host's power posture using
// caller-supplied classification thresholds.
func SamplePowerStateWithThresholds(thresholds PowerStateThresholds) *HostPowerState {
	return SamplePowerStateWithThresholdsContext(context.Background(), thresholds)
}

// SamplePowerStateWithThresholdsContext probes the local host's power posture
// using caller-supplied classification thresholds under one shared overall
// deadline bounded by both ctx and DefaultProbeTimeout.
func SamplePowerStateWithThresholdsContext(ctx context.Context, thresholds PowerStateThresholds) (state *HostPowerState) {
	now := time.Now().UTC()
	defer func() {
		if recover() != nil {
			state = unknownPowerState(now)
		}
	}()

	if ctx == nil {
		ctx = context.Background()
	}

	thresholds = normalizePowerThresholds(thresholds)
	switch runtime.GOOS {
	case "darwin":
		return sampleDarwinPowerStateWithRunner(ctx, DefaultProbeTimeout, runPowerCommand, thresholds, now)
	case "linux":
		probeCtx, cancel := context.WithTimeout(ctx, DefaultProbeTimeout)
		defer cancel()
		return sampleLinuxPowerStateFromRootContext(probeCtx, "/", thresholds, now)
	default:
		return unknownPowerState(now)
	}
}

func unknownPowerState(now time.Time) *HostPowerState {
	ps := &HostPowerState{
		Class:  PowerClassUnknown,
		Source: PowerSourceUnknown,
	}
	if !now.IsZero() {
		ps.ObservedAt = now.UTC().Format(time.RFC3339)
	}
	return ps
}

type rawPowerObservation struct {
	source      PowerSource
	hasBattery  *bool
	batteryPct  *int
	charging    *bool
	chargedHint bool
	lidClosed   *bool
}

func classifyPowerState(obs rawPowerObservation, thresholds PowerStateThresholds, now time.Time) *HostPowerState {
	thresholds = normalizePowerThresholds(thresholds)
	ps := &HostPowerState{
		Class:  PowerClassUnknown,
		Source: obs.source,
	}
	if !isValidPowerSource(ps.Source) {
		ps.Source = PowerSourceUnknown
	}
	if obs.hasBattery != nil {
		ps.HasBattery = powerBoolPtr(*obs.hasBattery)
	}
	if obs.batteryPct != nil && *obs.batteryPct >= 0 && *obs.batteryPct <= 100 {
		ps.BatteryPct = powerIntPtr(*obs.batteryPct)
	}
	if obs.charging != nil {
		ps.Charging = powerBoolPtr(*obs.charging)
	}
	if obs.lidClosed != nil {
		ps.LidClosed = powerBoolPtr(*obs.lidClosed)
	}
	if ps.HasBattery != nil && *ps.HasBattery && ps.BatteryPct != nil {
		ps.LowBattery = powerBoolPtr(*ps.BatteryPct <= thresholds.LowBatteryPct)
	}

	switch {
	case ps.HasBattery != nil && !*ps.HasBattery:
		if ps.Source == PowerSourceAC {
			ps.Class = PowerClassDesktopAC
		}
	case ps.HasBattery != nil && *ps.HasBattery:
		switch ps.Source {
		case PowerSourceBattery:
			ps.Class = PowerClassLaptopBattery
		case PowerSourceAC:
			switch {
			case ps.BatteryPct != nil && *ps.BatteryPct >= thresholds.ChargedThresholdPct:
				ps.Class = PowerClassLaptopACCharged
			case obs.chargedHint:
				ps.Class = PowerClassLaptopACCharged
			case ps.Charging != nil && !*ps.Charging:
				ps.Class = PowerClassLaptopACCharged
			case ps.Charging != nil && *ps.Charging:
				ps.Class = PowerClassLaptopACCharging
			case ps.BatteryPct != nil && *ps.BatteryPct < thresholds.ChargedThresholdPct:
				ps.Class = PowerClassLaptopACCharging
			default:
				ps.Class = PowerClassUnknown
			}
		default:
			ps.Class = PowerClassUnknown
		}
	default:
		ps.Class = PowerClassUnknown
	}

	if !now.IsZero() {
		ps.ObservedAt = now.UTC().Format(time.RFC3339)
	}
	return NormalizePowerState(ps)
}

// ── macOS (darwin) probe & parsers ─────────────────────────────────────────

type darwinCommandRunner func(ctx context.Context, name string, args ...string) (string, error)

// sampleDarwinPowerStateWithRunner executes pmset and ioreg sequentially under
// one shared context deadline so a slow pmset plus a hung ioreg can never
// exceed a single probe timeout budget.
func sampleDarwinPowerStateWithRunner(
	ctx context.Context,
	timeout time.Duration,
	run darwinCommandRunner,
	thresholds PowerStateThresholds,
	now time.Time,
) *HostPowerState {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if probeCtx.Err() != nil {
		return unknownPowerState(now)
	}
	pmsetOut, pmsetErr := run(probeCtx, "pmset", "-g", "batt")
	if pmsetErr != nil || probeCtx.Err() != nil {
		return unknownPowerState(now)
	}
	ioregOut, _ := run(probeCtx, "ioreg", "-r", "-k", "AppleClamshellState", "-d", "4")
	return parseDarwinPowerState(pmsetOut, ioregOut, thresholds, now)
}

func runPowerCommand(ctx context.Context, name string, args ...string) (string, error) {
	//nolint:gosec // G204: callers pass fixed OS power telemetry commands and static flags.
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = DefaultProbeWaitDelay
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// parseDarwinPowerState parses `pmset -g batt` and `ioreg -r -k AppleClamshellState -d 4`
// outputs into a normalized HostPowerState.
func parseDarwinPowerState(pmsetOut, ioregOut string, thresholds PowerStateThresholds, now time.Time) *HostPowerState {
	obs := rawPowerObservation{
		source:    PowerSourceUnknown,
		lidClosed: parseDarwinClamshellState(ioregOut),
	}

	var (
		sawSourceHeader    bool
		sawInternalBattery bool
		internalPresent    bool
	)

	scanner := bufio.NewScanner(strings.NewReader(pmsetOut))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "now drawing from") {
			switch {
			case strings.Contains(lower, "ac power"):
				obs.source = PowerSourceAC
				sawSourceHeader = true
			case strings.Contains(lower, "battery power"):
				obs.source = PowerSourceBattery
				sawSourceHeader = true
			}
			continue
		}
		if strings.Contains(lower, "internalbattery") {
			sawInternalBattery = true
			if strings.Contains(lower, "present: false") {
				continue
			}
			internalPresent = true
			pct, charging, chargedHint := parseDarwinBatteryLine(line)
			if pct != nil {
				obs.batteryPct = pct
			}
			if charging != nil {
				obs.charging = charging
			}
			if chargedHint {
				obs.chargedHint = true
			}
		}
	}

	switch {
	case internalPresent:
		obs.hasBattery = powerBoolPtr(true)
	case sawSourceHeader && !sawInternalBattery:
		obs.hasBattery = powerBoolPtr(false)
	case sawSourceHeader && sawInternalBattery && !internalPresent:
		obs.hasBattery = powerBoolPtr(false)
	}

	return classifyPowerState(obs, thresholds, now)
}

func parseDarwinBatteryLine(line string) (pct *int, charging *bool, chargedHint bool) {
	// Example formats:
	//  -InternalBattery-0 (id=12345678)	100%; charged; 0:00 remaining present: true
	//  -InternalBattery-0 (id=12345678)	42%; charging; 1:15 remaining present: true
	//  -InternalBattery-0 (id=12345678)	80%; AC attached; not charging present: true
	//  -InternalBattery-0 (id=12345678)	99%; finishing charge; 0:05 remaining present: true
	//  -InternalBattery-0 (id=12345678)	63%; discharging; 4:20 remaining present: true
	parts := strings.Split(line, ";")
	for _, rawPart := range parts {
		part := strings.TrimSpace(rawPart)
		if part == "" {
			continue
		}
		if pct == nil {
			for _, tok := range strings.Fields(part) {
				if strings.HasSuffix(tok, "%") {
					numStr := strings.TrimSuffix(tok, "%")
					if n, err := strconv.Atoi(numStr); err == nil && n >= 0 && n <= 100 {
						pct = powerIntPtr(n)
						break
					}
				}
			}
		}
		lower := strings.ToLower(part)
		switch {
		case strings.Contains(lower, "not charging"):
			charging = powerBoolPtr(false)
			chargedHint = true
		case strings.Contains(lower, "discharging"):
			charging = powerBoolPtr(false)
		case strings.Contains(lower, "finishing charge"):
			charging = powerBoolPtr(true)
			chargedHint = true
		case strings.Contains(lower, "charged"):
			charging = powerBoolPtr(false)
			chargedHint = true
		case strings.Contains(lower, "charging"):
			charging = powerBoolPtr(true)
		}
	}
	return pct, charging, chargedHint
}

func parseDarwinClamshellState(ioregOut string) *bool {
	scanner := bufio.NewScanner(strings.NewReader(ioregOut))
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, "AppleClamshellState") {
			continue
		}
		_, rhs, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(rhs)) {
		case "yes", "true":
			return powerBoolPtr(true)
		case "no", "false":
			return powerBoolPtr(false)
		}
	}
	return nil
}

// ── Linux sysfs / procfs probe & parsers ───────────────────────────────────

// sampleLinuxPowerStateFromRoot probes Linux sysfs/procfs rooted at root
// (typically "/" in production, or a temporary fixture directory in tests).
func sampleLinuxPowerStateFromRoot(root string, thresholds PowerStateThresholds, now time.Time) *HostPowerState {
	return sampleLinuxPowerStateFromRootContext(context.Background(), root, thresholds, now)
}

func sampleLinuxPowerStateFromRootContext(ctx context.Context, root string, thresholds PowerStateThresholds, now time.Time) *HostPowerState {
	if ctx != nil && ctx.Err() != nil {
		return unknownPowerState(now)
	}
	if root == "" {
		root = "/"
	}
	obs := rawPowerObservation{
		source:    PowerSourceUnknown,
		lidClosed: readLinuxLidClosed(root),
	}

	chassis := readLinuxDMIChassisKind(root)
	psDir := filepath.Join(root, "sys", "class", "power_supply")
	entries, dirErr := os.ReadDir(psDir)

	var (
		acOnline         bool
		acOnlineSeen     bool
		batteryPresent   bool
		ambiguousBattery bool
		batteryPctSum    int
		batteryPctCount  int
		anyCharging      bool
		anyDischarging   bool
		anyFull          bool
		anyNotCharging   bool
	)

	if dirErr == nil {
		for _, entry := range entries {
			if ctx != nil && ctx.Err() != nil {
				return unknownPowerState(now)
			}
			name := entry.Name()
			entryDir := filepath.Join(psDir, name)
			supplyType := strings.ToLower(readTrimmedFile(filepath.Join(entryDir, "type")))
			if supplyType == "" {
				continue
			}
			switch {
			case supplyType == "mains" || supplyType == "ac" || strings.HasPrefix(supplyType, "usb"):
				switch readTrimmedFile(filepath.Join(entryDir, "online")) {
				case "1":
					acOnline = true
					acOnlineSeen = true
				case "0":
					acOnlineSeen = true
				}
			case supplyType == "battery":
				presentRaw := readTrimmedFile(filepath.Join(entryDir, "present"))
				if presentRaw == "0" {
					continue
				}
				scope := strings.ToLower(readTrimmedFile(filepath.Join(entryDir, "scope")))
				if scope == "device" || isKnownPeripheralBatteryName(name) {
					// Peripheral/device battery (e.g. wireless mouse, keyboard,
					// controller) must never classify a host as a laptop.
					continue
				}
				if scope == "" && (!isKnownSystemBatteryName(name) || chassis == dmiChassisDesktop) {
					// Battery lacks an explicit System scope and is either not
					// a recognized system battery name or sits on a desktop/
					// server chassis: refuse to guess laptop_battery.
					ambiguousBattery = true
					continue
				}
				batteryPresent = true
				if capRaw := readTrimmedFile(filepath.Join(entryDir, "capacity")); capRaw != "" {
					if n, err := strconv.Atoi(capRaw); err == nil && n >= 0 && n <= 100 {
						batteryPctSum += n
						batteryPctCount++
					}
				}
				switch strings.ToLower(readTrimmedFile(filepath.Join(entryDir, "status"))) {
				case "charging":
					anyCharging = true
				case "discharging":
					anyDischarging = true
				case "full":
					anyFull = true
				case "not charging":
					anyNotCharging = true
				}
			}
		}
	}

	switch {
	case batteryPresent:
		obs.hasBattery = powerBoolPtr(true)
		if batteryPctCount > 0 {
			obs.batteryPct = powerIntPtr(batteryPctSum / batteryPctCount)
		}
		switch {
		case acOnline:
			obs.source = PowerSourceAC
		case acOnlineSeen:
			// A mains/AC supply explicitly reports online=0 (offline). Never
			// infer AC from "Full" or "Not charging" while mains is offline.
			if anyCharging {
				obs.source = PowerSourceUnknown
			} else {
				obs.source = PowerSourceBattery
			}
		case anyDischarging:
			obs.source = PowerSourceBattery
		case anyCharging || anyFull || anyNotCharging:
			obs.source = PowerSourceAC
		default:
			obs.source = PowerSourceUnknown
		}
		switch {
		case anyCharging:
			obs.charging = powerBoolPtr(true)
		case anyDischarging || anyFull || anyNotCharging:
			obs.charging = powerBoolPtr(false)
		}
		obs.chargedHint = anyFull || anyNotCharging
	case ambiguousBattery:
		// Conservative fail-open when a battery lacks scope and cannot be
		// reliably attributed to a laptop system battery.
		obs.source = PowerSourceUnknown
	default:
		switch {
		case acOnline:
			obs.hasBattery = powerBoolPtr(false)
			obs.source = PowerSourceAC
		case chassis == dmiChassisDesktop:
			obs.hasBattery = powerBoolPtr(false)
			obs.source = PowerSourceAC
		case chassis == dmiChassisLaptop:
			obs.hasBattery = powerBoolPtr(true)
			obs.source = PowerSourceUnknown
		}
	}

	return classifyPowerState(obs, thresholds, now)
}

func isKnownPeripheralBatteryName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{
		"hidpp_battery_",
		"hid-",
		"wacom_",
		"sony_",
		"ps-controller-battery",
		"xbox_",
		"nintendo_",
		"bluetooth",
		"apple_mfi",
		"corsair",
		"logitech",
		"razer",
		"steelseries",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func isKnownSystemBatteryName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch lower {
	case "batt", "battery", "macsmc-battery", "axp20x-battery", "rk817-battery", "qcom-battmgr-bat", "cw2015-battery", "rt9455-battery", "ug3105_battery":
		return true
	}
	for _, prefix := range []string{"bat", "cmb", "sbs-", "bq27", "max170"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

type dmiChassisKind uint8

const (
	dmiChassisUnknown dmiChassisKind = iota
	dmiChassisDesktop
	dmiChassisLaptop
)

// readLinuxDMIChassisKind reads SMBIOS chassis_type under sysfs to distinguish
// desktops/servers from laptops when /sys/class/power_supply has no battery.
func readLinuxDMIChassisKind(root string) dmiChassisKind {
	raw := readTrimmedFile(filepath.Join(root, "sys", "class", "dmi", "id", "chassis_type"))
	if raw == "" {
		return dmiChassisUnknown
	}
	code, err := strconv.Atoi(raw)
	if err != nil {
		return dmiChassisUnknown
	}
	switch code {
	case 3, 4, 5, 6, 7, 13, 15, 16, 17, 23, 24, 25, 28, 29, 35, 36:
		return dmiChassisDesktop
	case 8, 9, 10, 11, 14, 30, 31, 32:
		return dmiChassisLaptop
	default:
		return dmiChassisUnknown
	}
}

func readLinuxLidClosed(root string) *bool {
	pattern := filepath.Join(root, "proc", "acpi", "button", "lid", "*", "state")
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return nil
	}
	sort.Strings(matches)
	for _, path := range matches {
		raw := strings.ToLower(readTrimmedFile(path))
		switch {
		case strings.Contains(raw, "closed"):
			return powerBoolPtr(true)
		case strings.Contains(raw, "open"):
			return powerBoolPtr(false)
		}
	}
	return nil
}

func readTrimmedFile(path string) string {
	//nolint:gosec // G304: path is joined beneath a fixed sysfs/procfs probe root.
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// ── Debounced, storm-bounded, cache-backing PowerWatcher ───────────────────

// PowerWatcherOptions configure a PowerWatcher.
type PowerWatcherOptions struct {
	// SampleContextFunc reads the current host power state using a bounded
	// context cancelled on ProbeTimeout or watcher shutdown. Preferred over
	// SampleFunc. When both are nil, defaults to SamplePowerStateContext.
	SampleContextFunc func(ctx context.Context) *HostPowerState
	// SampleFunc returns the current host power state when SampleContextFunc
	// is nil.
	SampleFunc func() *HostPowerState
	// OnTransition is invoked when a meaningful routing-state change settles
	// past DebounceDuration (confirmed by a post-debounce re-sample) and is
	// admitted by the rate limiter.
	OnTransition func(prev, next *HostPowerState)
	// ProbeTimeout bounds the single overall deadline for each sample.
	// Defaults to DefaultProbeTimeout (5s).
	ProbeTimeout time.Duration
	// StopTimeout bounds how long Stop() waits for the watcher goroutine to
	// exit after cancelling its context. Defaults to DefaultPowerStopTimeout (2s).
	StopTimeout time.Duration
	// PollInterval sets how often the probe is polled. Defaults to
	// DefaultPowerPollInterval (30s).
	PollInterval time.Duration
	// MaxCacheAge is the staleness TTL for CachedState(). Zero defaults to
	// DefaultPowerStateMaxAge when PollInterval is default, or 3*PollInterval
	// when a custom PollInterval is supplied.
	MaxCacheAge time.Duration
	// DebounceDuration sets how long a newly observed transition waits before
	// re-sampling and emitting. Defaults to DefaultPowerDebounce (500ms).
	DebounceDuration time.Duration
	// MinEmitInterval enforces a minimum spacing between consecutive emits.
	// Zero uses DefaultPowerMinEmitInterval (5s); negative disables spacing
	// while keeping the sliding-window cap active.
	MinEmitInterval time.Duration
	// RateWindow is the sliding window duration for MaxEmitsPerMin. Zero uses
	// DefaultPowerRateWindow (1m).
	RateWindow time.Duration
	// MaxEmitsPerMin caps transition callbacks per RateWindow so flapping
	// power hardware cannot storm heartbeats. Zero uses
	// DefaultPowerMaxEmitsPerMin (6).
	MaxEmitsPerMin int
	// Now provides the clock for cache staleness and rate-limit accounting.
	// Defaults to time.Now.
	Now func() time.Time
	// LogWarn records non-fatal watcher errors or recovered panics. Defaults
	// to a no-op.
	LogWarn func(format string, args ...any)
}

// PowerWatcher monitors host power state transitions in the background, caches
// the latest sample for non-blocking heartbeat reads via CachedState(), and
// triggers OnTransition only when routing-relevant state changes (Class,
// Source, LidClosed, or LowBattery), confirmed after DebounceDuration and
// hard-bounded against flapping storms.
type PowerWatcher struct {
	opts PowerWatcherOptions

	cacheMu     sync.RWMutex
	cachedState *HostPowerState
	cachedAt    time.Time

	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	ready   chan struct{}
	done    chan struct{}
}

// NewPowerWatcher constructs a PowerWatcher with safe production defaults
// applied.
func NewPowerWatcher(opts PowerWatcherOptions) *PowerWatcher {
	if opts.SampleContextFunc == nil {
		if opts.SampleFunc != nil {
			fn := opts.SampleFunc
			opts.SampleContextFunc = func(_ context.Context) *HostPowerState { return fn() }
		} else {
			opts.SampleContextFunc = SamplePowerStateContext
		}
	}
	if opts.ProbeTimeout <= 0 {
		opts.ProbeTimeout = DefaultProbeTimeout
	}
	if opts.StopTimeout <= 0 {
		opts.StopTimeout = DefaultPowerStopTimeout
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultPowerPollInterval
	}
	if opts.MaxCacheAge <= 0 {
		if opts.PollInterval == DefaultPowerPollInterval {
			opts.MaxCacheAge = DefaultPowerStateMaxAge
		} else {
			opts.MaxCacheAge = 3 * opts.PollInterval
		}
	}
	if opts.DebounceDuration <= 0 {
		opts.DebounceDuration = DefaultPowerDebounce
	}
	if opts.MinEmitInterval == 0 {
		opts.MinEmitInterval = DefaultPowerMinEmitInterval
	}
	if opts.RateWindow <= 0 {
		opts.RateWindow = DefaultPowerRateWindow
	}
	if opts.MaxEmitsPerMin <= 0 {
		opts.MaxEmitsPerMin = DefaultPowerMaxEmitsPerMin
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.LogWarn == nil {
		opts.LogWarn = func(string, ...any) {}
	}
	return &PowerWatcher{opts: opts}
}

// CachedState returns a defensive copy of the most recently cached power state
// without invoking any OS probe or subprocess.
//
// Wire distinction:
//   - Never sampled yet: returns unknown/unknown with Stale=false and empty ObservedAt.
//   - Cached sample older than MaxCacheAge: returns unknown/unknown with Stale=true
//     and the stale sample's ObservedAt preserved.
//   - Fresh sample: returns a defensive copy with Stale=false and its ObservedAt.
func (w *PowerWatcher) CachedState() *HostPowerState {
	if w == nil {
		return &HostPowerState{Class: PowerClassUnknown, Source: PowerSourceUnknown}
	}
	w.cacheMu.RLock()
	cached := w.cachedState
	cachedAt := w.cachedAt
	w.cacheMu.RUnlock()

	if cached == nil || cachedAt.IsZero() {
		return &HostPowerState{Class: PowerClassUnknown, Source: PowerSourceUnknown}
	}
	if w.opts.Now().Sub(cachedAt) > w.opts.MaxCacheAge {
		return &HostPowerState{
			Class:      PowerClassUnknown,
			Source:     PowerSourceUnknown,
			Stale:      true,
			ObservedAt: cached.ObservedAt,
		}
	}
	return clonePowerState(cached)
}

func (w *PowerWatcher) recordCache(ps *HostPowerState) {
	if ps == nil {
		return
	}
	w.cacheMu.Lock()
	w.cachedState = clonePowerState(ps)
	w.cachedAt = w.opts.Now()
	w.cacheMu.Unlock()
}

// Start launches the watcher goroutine and returns immediately without
// blocking on the initial probe. Subsequent calls while running are no-ops.
func (w *PowerWatcher) Start(ctx context.Context) {
	if w == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	w.mu.Lock()
	if w.running {
		w.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	ready := make(chan struct{})
	done := make(chan struct{})
	w.cancel = cancel
	w.ready = ready
	w.done = done
	w.running = true
	w.mu.Unlock()

	go w.loop(runCtx, ready, done)
}

// Ready returns a channel that is closed once the watcher goroutine has
// completed its initial baseline sample (or exited on cancellation).
func (w *PowerWatcher) Ready() <-chan struct{} {
	if w == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	w.mu.Lock()
	ready := w.ready
	w.mu.Unlock()
	if ready == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return ready
}

// Stop cancels the watcher goroutine (aborting any in-flight probe) and waits
// up to StopTimeout for it to exit so a wedged probe can never hang daemon
// shutdown indefinitely. Safe to call multiple times or on a nil/unstarted
// watcher.
func (w *PowerWatcher) Stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	cancel := w.cancel
	done := w.done
	w.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done == nil {
		return
	}
	timer := time.NewTimer(w.opts.StopTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		w.opts.LogWarn("power watcher stop timed out after %v; abandoning wedged probe goroutine", w.opts.StopTimeout)
	}
}

// IsRunning reports whether the watcher goroutine is currently active.
func (w *PowerWatcher) IsRunning() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.running
}

func (w *PowerWatcher) loop(ctx context.Context, ready, done chan struct{}) {
	var readyOnce sync.Once
	markReady := func() {
		readyOnce.Do(func() { close(ready) })
	}
	defer func() {
		markReady()
		w.mu.Lock()
		w.running = false
		w.mu.Unlock()
		close(done)
	}()
	if ctx.Err() != nil {
		return
	}

	// Take the initial baseline asynchronously inside the watcher goroutine so
	// Start() never blocks daemon startup.
	lastEmitted := w.safeSample(ctx)
	if ctx.Err() != nil {
		return
	}
	w.recordCache(lastEmitted)
	markReady()

	var (
		pending       *HostPowerState
		debounceTimer *time.Timer
		debounceCh    <-chan time.Time
		emitTimes     []time.Time
	)

	stopDebounce := func() {
		if debounceTimer != nil {
			if !debounceTimer.Stop() {
				select {
				case <-debounceTimer.C:
				default:
				}
			}
			debounceTimer = nil
			debounceCh = nil
		}
	}
	defer stopDebounce()

	resetDebounce := func() {
		stopDebounce()
		debounceTimer = time.NewTimer(w.opts.DebounceDuration)
		debounceCh = debounceTimer.C
	}

	ticker := time.NewTicker(w.opts.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cur := w.safeSample(ctx)
			if ctx.Err() != nil {
				return
			}
			if cur == nil {
				continue
			}
			w.recordCache(cur)
			if !powerStateChanged(lastEmitted, cur) {
				pending = nil
				stopDebounce()
				continue
			}
			if pending == nil || powerStateChanged(pending, cur) {
				pending = cur
				resetDebounce()
			}
		case <-debounceCh:
			debounceTimer = nil
			debounceCh = nil
			if pending == nil {
				continue
			}
			// Re-sample once after the debounce window settles so a transient
			// glitch that already reverted does not emit and any further
			// transition during debounce emits the fresh settled state.
			fresh := w.safeSample(ctx)
			if ctx.Err() != nil {
				return
			}
			pending = nil
			if fresh == nil {
				continue
			}
			w.recordCache(fresh)
			if !powerStateChanged(lastEmitted, fresh) {
				continue
			}
			now := w.opts.Now()
			if !w.allowEmit(&emitTimes, now) {
				continue
			}
			prev := clonePowerState(lastEmitted)
			next := clonePowerState(fresh)
			lastEmitted = next
			emitTimes = append(emitTimes, now)
			w.safeOnTransition(prev, next)
		}
	}
}

func (w *PowerWatcher) allowEmit(emitTimes *[]time.Time, now time.Time) bool {
	times := *emitTimes
	if w.opts.RateWindow > 0 && len(times) > 0 {
		cutoff := now.Add(-w.opts.RateWindow)
		keep := times[:0]
		for _, ts := range times {
			if ts.After(cutoff) {
				keep = append(keep, ts)
			}
		}
		times = keep
		*emitTimes = times
	}
	if w.opts.MaxEmitsPerMin > 0 && len(times) >= w.opts.MaxEmitsPerMin {
		return false
	}
	if w.opts.MinEmitInterval > 0 && len(times) > 0 && now.Sub(times[len(times)-1]) < w.opts.MinEmitInterval {
		return false
	}
	return true
}

func (w *PowerWatcher) safeSample(ctx context.Context) (ps *HostPowerState) {
	probeCtx, cancel := context.WithTimeout(ctx, w.opts.ProbeTimeout)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			w.opts.LogWarn("power watcher sampler panicked: %v", r)
			ps = nil
		}
	}()
	return NormalizePowerState(w.opts.SampleContextFunc(probeCtx))
}

func (w *PowerWatcher) safeOnTransition(prev, next *HostPowerState) {
	if w.opts.OnTransition == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			w.opts.LogWarn("power watcher transition callback panicked: %v", r)
		}
	}()
	w.opts.OnTransition(prev, next)
}

// powerStateChanged reports whether two snapshots differ on routing-relevant
// posture fields: Class, Source, LidClosed, or LowBattery.
func powerStateChanged(prev, next *HostPowerState) bool {
	if prev == nil && next == nil {
		return false
	}
	if prev == nil || next == nil {
		return true
	}
	if prev.Class != next.Class || prev.Source != next.Source {
		return true
	}
	if !boolPtrEqual(prev.LidClosed, next.LidClosed) {
		return true
	}
	if !boolPtrEqual(prev.LowBattery, next.LowBattery) {
		return true
	}
	return false
}

func boolPtrEqual(a, b *bool) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}
