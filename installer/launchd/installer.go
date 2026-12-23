// Package launchd implements the macOS launchd installer for the daemon.
//
// This is the Go port of the legacy TypeScript installer at
// donmai-libraries/packages/daemon/src/launchd-installer.ts.
//
// The installer registers the host binary's `daemon run` subcommand as the
// LaunchAgent's ProgramArguments — it does NOT register a separate
// `rensei-daemon` binary (locked decision). The host binary
// is whichever executable invoked the install (`af`, `rensei`, etc.,
// resolved via os.Executable), and the subcommand is `daemon run`.
//
// Architecture reference:
//
//	donmai-architecture/011-local-daemon-fleet.md §macOS (launchd)
//
// Plist path:    ~/Library/LaunchAgents/dev.donmai.daemon.plist
// Log path:      ~/Library/Logs/donmai/daemon.log
// Error log:     ~/Library/Logs/donmai/daemon-error.log
//
// The log directory is derived from the brand-neutral host-state seam
// (github.com/RenseiAI/donmai/runtime/statehome) and defaults to "donmai";
// an embedder may rebrand it once at process init.
//
// Restart contract:
//
//	The plist sets KeepAlive=<dict><SuccessfulExit><false/><Crashed><true/></dict>:
//	launchd restarts on a non-zero exit (crash, OOM, panic) but NOT after a
//	clean `daemon run` returning 0 (operator-initiated stops stick). A 30s
//	ThrottleInterval prevents rapid-restart storms on crash loops. The
//	unconfigured first run is not a crash: the setup refusal exits clean on
//	macOS, so KeepAlive parks the job until the operator runs setup and
//	reloads it instead of respawning it about every ThrottleInterval.
//
// Durability contract (session-hosting daemons):
//
//	ExitTimeOut (ExitTimeOutSeconds) covers the daemon's graceful session
//	drain so launchd does not SIGKILL the job process group mid-drain;
//	AbandonProcessGroup orphans hosted session children instead of killing
//	them with the job; LegacyTimers keeps heartbeat/token-refresh timers
//	from being deferred by launchd timer coalescing on battery.
//
// Process priority contract:
//
//	servicepriority.Background adds ProcessType=Background, LowPriorityIO and
//	LowPriorityBackgroundIO to the plist (ProcessPriorityPlistKeys). launchd
//	applies them to the daemon and every process it spawns, and
//	ProgramArguments is unchanged, so the host binary stays its first
//	argument. servicepriority.Interactive adds only ProcessType=Interactive,
//	which lifts the light resource limits launchd applies to a job without a
//	ProcessType. The default mode leaves the plist byte-for-byte as it was,
//	and so keeps those limits. A running job never changes: launchd applies
//	the keys when it starts a process from the newly loaded plist.
package launchd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/installer/servicepriority"
	"github.com/RenseiAI/donmai/runtime/statehome"
)

// ── Constants ────────────────────────────────────────────────────────────────

// LaunchdLabel is the OSS daemon's launchd label — used in the plist and as
// the launchctl service ID for the `donmai` binary. Downstream binaries
// keep their own labels so parallel installs never clobber each other's
// service registrations; this installer only ever writes its own label.
const LaunchdLabel = "dev.donmai.daemon"

// RenseiDaemonLabel is the launchd label used by a downstream embedding
// binary. Exported so embedders can reference the canonical value without
// duplicating the string literal. Must never be used by the OSS donmai
// installer — keep the two registrations disjoint.
const RenseiDaemonLabel = "dev.rensei.daemon"

// ExitTimeOutSeconds is the launchd ExitTimeOut written into the generated
// plist: the window between launchd's SIGTERM and its SIGKILL of the whole
// job process group. It must be at least the daemon's graceful session
// drain — the config default is 600s (daemon config drainTimeoutSeconds) —
// or every restart/upgrade/plist reload SIGKILLs hosted sessions mid-drain.
// 630 = the 600s config-default drain + 30s escalation margin. If the drain
// default ever grows, grow this with it (a pinning test asserts coverage).
const ExitTimeOutSeconds = 630

// DaemonSubcommand is the subcommand the host binary registers for the
// LaunchAgent entrypoint. The locked decision is to register a subcommand of
// the host binary itself, NOT a separate daemon binary.
//
// The noun moved from `daemon run` to `host run` when `daemon` became a hidden
// deprecated alias of `host`. Units written by an earlier build still invoke
// `daemon run`; that keeps working until the alias is removed, so an operator
// must re-run `host install` before upgrading past that release.
const DaemonSubcommand = "host run"

// PlistPath returns the absolute path to the LaunchAgent plist:
// ~/Library/LaunchAgents/dev.donmai.daemon.plist.
func PlistPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("launchd: resolve home dir: %w", err)
	}
	return filepath.Join(home, "Library", "LaunchAgents", LaunchdLabel+".plist"), nil
}

// LogDir returns the daemon log directory: ~/Library/Logs/<brand>, where
// <brand> defaults to "donmai" (configured via the runtime/statehome seam).
func LogDir() (string, error) {
	dir := statehome.LogDir()
	if dir == "" {
		return "", fmt.Errorf("launchd: resolve log dir: home directory unavailable")
	}
	return dir, nil
}

// LogPath returns the daemon stdout log path: ~/Library/Logs/<brand>/daemon.log.
func LogPath() (string, error) {
	p := statehome.LogPath()
	if p == "" {
		return "", fmt.Errorf("launchd: resolve log path: home directory unavailable")
	}
	return p, nil
}

// ErrorLogPath returns the daemon stderr log path:
// ~/Library/Logs/<brand>/daemon-error.log.
func ErrorLogPath() (string, error) {
	p := statehome.ErrorLogPath()
	if p == "" {
		return "", fmt.Errorf("launchd: resolve error log path: home directory unavailable")
	}
	return p, nil
}

// ── Options ──────────────────────────────────────────────────────────────────

// InstallOptions controls Install behaviour.
type InstallOptions struct {
	// HostBinPath is the absolute path to the host binary that exposes
	// `daemon run` (typically the running executable). Defaults to
	// os.Executable() when empty.
	HostBinPath string

	// ProcessPriority selects the process-priority mode the plist encodes.
	// The zero value reads as servicepriority.Default, which leaves the plist
	// byte-for-byte unchanged.
	ProcessPriority servicepriority.Mode

	// PlistPath overrides the output plist path (useful for tests).
	PlistPath string

	// LogPath overrides the stdout log path.
	LogPath string

	// ErrorLogPath overrides the stderr log path.
	ErrorLogPath string

	// SkipLaunchctl skips the `launchctl bootstrap` call after writing the
	// plist (useful for tests / CI).
	SkipLaunchctl bool

	// ConfigPath is the daemon config path to ensure before writing the
	// plist: the fresh-host config is seeded when absent, an existing
	// config is validated and left untouched. Empty means the daemon
	// default (~/.donmai/daemon.yaml). Without it the agent-mode start
	// would run the interactive wizard and crash-loop on a fresh host.
	ConfigPath string

	// Runner is an optional command runner for tests; nil means run real
	// commands via os/exec.
	Runner CommandRunner
}

// UninstallOptions controls Uninstall behaviour.
type UninstallOptions struct {
	PlistPath     string
	SkipLaunchctl bool
	Runner        CommandRunner
}

// DoctorOptions controls Doctor behaviour.
type DoctorOptions struct {
	PlistPath string
	Runner    CommandRunner
	// LaunchctlList overrides the function used to obtain `launchctl list
	// <label>` output. When nil, the real launchctl is invoked via Runner.
	LaunchctlList func() (string, error)
}

// DoctorCheck is a single check in a DoctorResult.
type DoctorCheck struct {
	Name   string
	Passed bool
	Detail string
}

// DoctorResult is the structured outcome of a launchd health check.
type DoctorResult struct {
	Healthy bool
	Checks  []DoctorCheck
}

// CommandRunner abstracts running launchctl/which commands so tests can
// inject deterministic implementations.
type CommandRunner interface {
	Run(name string, args ...string) ([]byte, error)
}

type execRunner struct{}

func (execRunner) Run(name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...) //nolint:gosec // arguments built locally; not user-controlled
	return cmd.CombinedOutput()
}

func runner(r CommandRunner) CommandRunner {
	if r == nil {
		return execRunner{}
	}
	return r
}

// ── Bin resolution ───────────────────────────────────────────────────────────

// ResolveHostBinPath returns the absolute path to the host binary that
// `daemon run` should be invoked against. Priority:
//
//  1. Explicit hostBinPath argument.
//  2. os.Executable() — the currently-running binary.
func ResolveHostBinPath(hostBinPath string) (string, error) {
	if hostBinPath != "" {
		return hostBinPath, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("launchd: resolve host binary: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return exe, nil //nolint:nilerr // best-effort
	}
	return resolved, nil
}

// ── Plist generation ─────────────────────────────────────────────────────────

// GeneratePlist returns a launchd plist XML string for the daemon
// LaunchAgent. ProgramArguments registers `<hostBinPath> daemon run` —
// the locked decision (no separate rensei-daemon binary).
//
// Key behaviours encoded in the plist:
//
//   - RunAtLoad = true       — daemon starts when the user logs in.
//   - KeepAlive (dict)       — SuccessfulExit=false. See restart-contract
//     note at the top of the file.
//   - ThrottleInterval = 30  — crash restart throttle (prevents storms).
//     The unconfigured first run does NOT spin on it: the setup refusal
//     exits clean on macOS, which SuccessfulExit=false parks instead of
//     respawning (see the restart contract above).
//   - StandardOutPath / Err  — routes stdio to ~/Library/Logs/<brand>/.
//   - EnvironmentVariables   — sets HOME and PATH.
func GeneratePlist(hostBinPath, logPath, errorLogPath string) (string, error) {
	return GeneratePlistWithOptions(hostBinPath, logPath, errorLogPath, InstallOptions{})
}

// GeneratePlistWithOptions renders the launchd plist for the process-priority
// mode in opts. The default mode renders exactly what GeneratePlist always
// has; the other modes add the launchd keys from ProcessPriorityPlistKeys and
// leave ProgramArguments untouched.
func GeneratePlistWithOptions(hostBinPath, logPath, errorLogPath string, opts InstallOptions) (string, error) {
	if hostBinPath == "" {
		return "", fmt.Errorf("launchd: GeneratePlist: hostBinPath is required")
	}
	priorityKeys, err := ProcessPriorityPlistKeys(opts.ProcessPriority)
	if err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("launchd: resolve home dir: %w", err)
	}

	// Build a sensible PATH covering ~/.local/bin (user-local
	// installs of provider CLIs like `claude` land here when installed
	// via the upstream curl|sh script), Homebrew on Apple Silicon and
	// Intel, then the system bins. Prepending ~/.local/bin keeps the
	// user-scope install winning over a stale system-scope copy, which
	// matters because `claude` self-updates only the path it was
	// invoked from.
	pathEnv := strings.Join([]string{
		filepath.Join(home, ".local", "bin"),
		"/opt/homebrew/bin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
	}, ":")

	// Split daemon run subcommand into separate ProgramArguments entries
	// (launchd requires each argument as its own <string>).
	subArgs := strings.Fields(DaemonSubcommand)

	var argsXML strings.Builder
	argsXML.WriteString("    <string>")
	argsXML.WriteString(escapeXML(hostBinPath))
	argsXML.WriteString("</string>\n")
	for _, a := range subArgs {
		argsXML.WriteString("    <string>")
		argsXML.WriteString(escapeXML(a))
		argsXML.WriteString("</string>\n")
	}

	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
  "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>` + escapeXML(LaunchdLabel) + `</string>

  <key>ProgramArguments</key>
  <array>
` + argsXML.String() + `  </array>

  <key>RunAtLoad</key>
  <true/>

  <!--
    Restart on crash; do NOT restart after a clean stop. The boolean form
    (<true/>) respawned on any exit and turned a clean host stop into a
    no-op against the running process. SuccessfulExit=false means respawn
    only when the program exited unsuccessfully (crashes recover,
    operator-initiated stops stick). Crashed=true makes the crash-respawn
    half explicit rather than implied.
  -->
  <key>KeepAlive</key>
  <dict>
    <key>SuccessfulExit</key>
    <false/>
    <key>Crashed</key>
    <true/>
  </dict>

  <!-- Throttle crash-restarts to once per 30 seconds. -->
  <key>ThrottleInterval</key>
  <integer>30</integer>

  <!--
    Durability keys (see the pinning tests in installer_test.go):

    ExitTimeOut must cover the daemon's session drain. launchd's default
    exit window SIGKILLs the whole job process group long before the
    daemon's graceful drain (config default 600s, daemon config
    drainTimeoutSeconds) can finish, killing hosted sessions mid-drain on
    every restart/upgrade/plist reload. 630 = the 600s config-default
    drain + 30s escalation margin.

    AbandonProcessGroup orphans hosted session children instead of
    SIGKILLing them with the job — the prerequisite for any
    orphan-and-re-adopt supervision design.

    LegacyTimers stops launchd timer coalescing from deferring
    heartbeat/token-refresh timers on battery.
  -->
  <key>ExitTimeOut</key>
  <integer>` + strconv.Itoa(ExitTimeOutSeconds) + `</integer>

  <key>AbandonProcessGroup</key>
  <true/>

  <key>LegacyTimers</key>
  <true/>

` + priorityKeys + `  <key>StandardOutPath</key>
  <string>` + escapeXML(logPath) + `</string>

  <key>StandardErrorPath</key>
  <string>` + escapeXML(errorLogPath) + `</string>

  <key>EnvironmentVariables</key>
  <dict>
    <key>HOME</key>
    <string>` + escapeXML(home) + `</string>
    <key>PATH</key>
    <string>` + escapeXML(pathEnv) + `</string>
  </dict>
</dict>
</plist>
`
	return plist, nil
}

// backgroundPlistKeys is the plist fragment for servicepriority.Background.
//
// ProcessType=Background gives the job the background scheduling band and QoS
// clamp; LowPriorityIO and LowPriorityBackgroundIO throttle its file system
// I/O. All of it is inherited by every child the daemon spawns, and none of it
// changes ProgramArguments, so the host binary stays the first argument.
//
// A job with no ProcessType already runs at utility QoS, so there is no
// separate "utility" mode: it would be indistinguishable from the default.
const backgroundPlistKeys = `  <!--
    Process priority "background": the daemon and every process it spawns
    run at background priority with throttled disk I/O. ProcessType=Background
    applies the background scheduling band and QoS clamp; LowPriorityIO and
    LowPriorityBackgroundIO throttle file system I/O. ProgramArguments is
    unchanged.
  -->
  <key>ProcessType</key>
  <string>Background</string>

  <key>LowPriorityIO</key>
  <true/>

  <key>LowPriorityBackgroundIO</key>
  <true/>

`

// interactivePlistKeys is the plist fragment for servicepriority.Interactive.
//
// launchd applies light resource limits (utility CPU priority and throttled
// disk I/O) to a job without a ProcessType, and to every child it spawns.
// ProcessType=Interactive removes them. The low-priority I/O keys stay out:
// they would bring the disk throttling back.
const interactivePlistKeys = `  <!--
    Process priority "interactive": the daemon and every process it spawns
    run at the normal priority of an application. Without a ProcessType,
    launchd runs them at utility priority with throttled disk I/O.
    ProgramArguments is unchanged.
  -->
  <key>ProcessType</key>
  <string>Interactive</string>

`

// ProcessPriorityPlistKeys returns the plist <key>/<value> fragment that
// encodes mode, ready to splice into the top-level <dict>. The default mode
// returns the empty string. It is exported so an embedder that renders its own
// plist can emit the same keys.
func ProcessPriorityPlistKeys(mode servicepriority.Mode) (string, error) {
	if err := servicepriority.Validate(mode); err != nil {
		return "", fmt.Errorf("launchd: %w", err)
	}
	switch servicepriority.Effective(mode) {
	case servicepriority.Interactive:
		return interactivePlistKeys, nil
	case servicepriority.Background:
		return backgroundPlistKeys, nil
	default:
		return "", nil
	}
}

// escapeXML returns s with the five XML predefined entities escaped.
func escapeXML(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		"\"", "&quot;",
		"'", "&apos;",
	)
	return r.Replace(s)
}

// ── Install ──────────────────────────────────────────────────────────────────

// InstallResult describes what Install wrote and registered.
type InstallResult struct {
	PlistPath   string
	HostBinPath string
	Loaded      bool
}

// Install writes the plist and bootstraps it via launchctl.
//
// Steps:
//  1. Resolve the host binary path.
//  2. Ensure a loadable daemon config exists (seed or validate).
//  3. Create ~/Library/Logs/<brand>/ if missing.
//  4. Write the plist.
//  5. Run `launchctl bootstrap gui/<uid> <plist>` unless skipped.
//
// Note: we use `launchctl bootstrap` (modern, supported on macOS 10.10+)
// instead of the deprecated `launchctl load -w`.
func Install(opts InstallOptions) (InstallResult, error) {
	hostBin, err := ResolveHostBinPath(opts.HostBinPath)
	if err != nil {
		return InstallResult{}, err
	}

	if _, err := EnsureFreshHostConfig(opts.ConfigPath); err != nil {
		return InstallResult{}, err
	}

	plistPath := opts.PlistPath
	if plistPath == "" {
		plistPath, err = PlistPath()
		if err != nil {
			return InstallResult{}, err
		}
	}

	logPath := opts.LogPath
	if logPath == "" {
		logPath, err = LogPath()
		if err != nil {
			return InstallResult{}, err
		}
	}
	errorLogPath := opts.ErrorLogPath
	if errorLogPath == "" {
		errorLogPath, err = ErrorLogPath()
		if err != nil {
			return InstallResult{}, err
		}
	}

	// Ensure log dir exists.
	// #nosec G301 -- the brand log dir must be readable by Console.app (0755 by macOS convention).
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return InstallResult{}, fmt.Errorf("launchd: mkdir log dir: %w", err)
	}
	// Ensure plist dir exists (normally present, be safe).
	// #nosec G301 -- Library/LaunchAgents is a standard 0755 directory on macOS.
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return InstallResult{}, fmt.Errorf("launchd: mkdir plist dir: %w", err)
	}

	plistContent, err := GeneratePlistWithOptions(hostBin, logPath, errorLogPath, opts)
	if err != nil {
		return InstallResult{}, err
	}

	if err := os.WriteFile(plistPath, []byte(plistContent), 0o644); err != nil { //nolint:gosec // plist must be readable by launchd
		return InstallResult{}, fmt.Errorf("launchd: write plist: %w", err)
	}

	res := InstallResult{PlistPath: plistPath, HostBinPath: hostBin}

	if opts.SkipLaunchctl {
		return res, nil
	}

	r := runner(opts.Runner)
	domain := fmt.Sprintf("gui/%d", os.Getuid())

	// Defensive bootout: launchd refuses to bootstrap a label that's
	// already registered, even if the previous registration is stale
	// (e.g. from a failed earlier install attempt or a binary upgrade
	// that left the prior plist path bound). The exact bootstrap error
	// shape varies — older macOS prints "service already loaded",
	// current versions print "Bootstrap failed: 5: Input/output error"
	// with no recognizable substring. Try BOTH bootout forms up front:
	// the label form succeeds against most registrations, the plist-
	// path form succeeds when launchd has the service bound to a
	// specific file path that no longer matches. Both calls are
	// idempotent — no-ops when the label isn't loaded.
	target := fmt.Sprintf("%s/%s", domain, LaunchdLabel)
	_, _ = r.Run("launchctl", "bootout", target)
	_, _ = r.Run("launchctl", "bootout", domain, plistPath)

	out, runErr := r.Run("launchctl", "bootstrap", domain, plistPath)
	if runErr != nil && bootstrapNeedsRetry(out) {
		// Async tear-down race: bootout returned before launchd
		// finished unbootstrapping (active children draining, signal
		// propagation, etc.). One bounded retry covers the common case
		// without burning operator time on permanent failures.
		time.Sleep(500 * time.Millisecond)
		_, _ = r.Run("launchctl", "bootout", target)
		_, _ = r.Run("launchctl", "bootout", domain, plistPath)
		out, runErr = r.Run("launchctl", "bootstrap", domain, plistPath)
	}
	if runErr != nil {
		// Already-loaded after our pre-bootout means the label is bound
		// to the same plist we just wrote — semantically a no-op for
		// the install caller. Other errors are real.
		txt := strings.ToLower(strings.TrimSpace(string(out)))
		if !strings.Contains(txt, "already") {
			return res, fmt.Errorf(
				"launchd: bootstrap: %w (%s)\n"+
					"hint: if this persists, run `launchctl bootout %s` then re-try `host install`",
				runErr, strings.TrimSpace(string(out)), target,
			)
		}
	}
	res.Loaded = true
	return res, nil
}

// bootstrapNeedsRetry returns true when the launchctl bootstrap stderr
// matches the async tear-down race pattern: the pre-bootout call
// returned before launchd actually cleared the prior registration, so
// bootstrap saw a phantom-still-loaded label and emitted exit 5 / I/O
// error. Idempotent retry after a brief settle is the right reflex;
// other failure shapes (permission, malformed plist, etc.) should
// propagate immediately.
func bootstrapNeedsRetry(out []byte) bool {
	txt := strings.ToLower(strings.TrimSpace(string(out)))
	// Modern macOS (>=12) signature.
	if strings.Contains(txt, "5: input/output error") {
		return true
	}
	// Pre-Sequoia variants saw "operation already in progress".
	if strings.Contains(txt, "operation already in progress") {
		return true
	}
	return false
}

// ── Uninstall ────────────────────────────────────────────────────────────────

// Uninstall bootstraps-out and removes the plist.
//
// Returns true when the plist was found and removed; false when not present.
func Uninstall(opts UninstallOptions) (bool, error) {
	plistPath := opts.PlistPath
	if plistPath == "" {
		var err error
		plistPath, err = PlistPath()
		if err != nil {
			return false, err
		}
	}

	if _, err := os.Stat(plistPath); os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("launchd: stat plist: %w", err)
	}

	if !opts.SkipLaunchctl {
		r := runner(opts.Runner)
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		// Best-effort: ignore errors so we still remove the plist file.
		_, _ = r.Run("launchctl", "bootout", domain, plistPath)
	}

	if err := os.Remove(plistPath); err != nil {
		return false, fmt.Errorf("launchd: remove plist: %w", err)
	}
	return true, nil
}

// ── Doctor ───────────────────────────────────────────────────────────────────

// pidRegexp matches `"PID" = 12345;` in launchctl list output.
var pidRegexp = regexp.MustCompile(`"PID"\s*=\s*(\d+)`)

// Doctor reports on the launchd installation health.
//
// Checks:
//  1. plist-exists       — plist file present at the expected path.
//  2. launchctl-loaded   — `launchctl list <label>` reports the label.
//  3. daemon-running     — launchctl-reported PID is nonzero.
func Doctor(opts DoctorOptions) (DoctorResult, error) {
	plistPath := opts.PlistPath
	if plistPath == "" {
		var err error
		plistPath, err = PlistPath()
		if err != nil {
			return DoctorResult{}, err
		}
	}

	checks := []DoctorCheck{}

	plistExists := false
	if _, err := os.Stat(plistPath); err == nil {
		plistExists = true
	}
	checks = append(checks, DoctorCheck{
		Name:   "plist-exists",
		Passed: plistExists,
		Detail: func() string {
			if plistExists {
				return "Found at " + plistPath
			}
			return "Not found at " + plistPath + " — run 'donmai host install'"
		}(),
	})

	var listOut string
	if opts.LaunchctlList != nil {
		out, err := opts.LaunchctlList()
		if err == nil {
			listOut = out
		}
	} else {
		r := runner(opts.Runner)
		out, _ := r.Run("launchctl", "list", LaunchdLabel)
		listOut = string(out)
	}

	loaded := strings.Contains(listOut, LaunchdLabel)
	loadedDetail := "Service '" + LaunchdLabel + "' is NOT loaded — try 'launchctl bootstrap gui/$(id -u) " + plistPath + "'"
	if loaded {
		loadedDetail = "Service '" + LaunchdLabel + "' is registered with launchd"
	}
	checks = append(checks, DoctorCheck{
		Name:   "launchctl-loaded",
		Passed: loaded,
		Detail: loadedDetail,
	})

	if loaded {
		var pid int
		if m := pidRegexp.FindStringSubmatch(listOut); m != nil {
			pid, _ = strconv.Atoi(m[1])
		}
		running := pid > 0
		logHint := statehome.LogPath()
		if logHint == "" {
			logHint = "the daemon log"
		}
		runningDetail := "Daemon process is not running (PID = 0). Check logs: " + logHint
		if running {
			runningDetail = fmt.Sprintf("Daemon running with PID %d", pid)
		}
		checks = append(checks, DoctorCheck{
			Name:   "daemon-running",
			Passed: running,
			Detail: runningDetail,
		})
	} else {
		checks = append(checks, DoctorCheck{
			Name:   "daemon-running",
			Passed: false,
			Detail: "Cannot check running state — service is not loaded",
		})
	}

	healthy := true
	for _, c := range checks {
		if !c.Passed {
			healthy = false
			break
		}
	}
	return DoctorResult{Healthy: healthy, Checks: checks}, nil
}
