package afcli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/daemon"
	"github.com/RenseiAI/donmai/installer/servicepriority"
	"github.com/RenseiAI/donmai/internal/testexec"
	"gopkg.in/yaml.v3"
)

func TestDaemonSetMaxConcurrentSessionsZeroPersists(t *testing.T) {
	for _, tc := range []struct{ name, capacity string }{
		{"prior_positive", "capacity:\n  maxConcurrentSessions: 3\n"},
		{"omitted", ""},
		{"null", "capacity:\n  maxConcurrentSessions: null\n"},
		{"merged", "defaults: &defaults {maxConcurrentSessions: 3, maxVCpuPerSession: 6}\ncapacity:\n  <<: *defaults\n"},
		{"alias", "defaults: &defaults {maxConcurrentSessions: 3, maxVCpuPerSession: 6}\ncapacity: *defaults\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			if err := os.WriteFile(path, []byte("machine: {id: capacity-fixture}\norchestrator: {url: https://example.test}\n"+tc.capacity), 0o600); err != nil {
				t.Fatal(err)
			}
			mock := &mockDaemon{setCapResp: &afclient.SetCapacityResponse{OK: true, Key: "capacity.maxConcurrentSessions", Value: "0"}}
			_, err := newTestHostCmd(mock, []string{"set", "capacity.maxConcurrentSessions", "0", "--config", path})
			if tc.name == "merged" || tc.name == "alias" {
				data, readErr := os.ReadFile(path)
				if err == nil || !strings.Contains(err.Error(), "please write this entry out") || readErr != nil || string(data) != "machine: {id: capacity-fixture}\norchestrator: {url: https://example.test}\n"+tc.capacity {
					t.Fatalf("expected unchanged refusal: %v %s", err, data)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]any
			if err := yaml.Unmarshal(body, &doc); err != nil {
				t.Fatal(err)
			}
			capacity, ok := doc["capacity"].(map[string]any)
			if !ok || capacity["maxConcurrentSessions"] != 0 {
				t.Fatalf("explicit command zero not persisted: %s", body)
			}
			if mock.setCapKey != "capacity.maxConcurrentSessions" || mock.setCapValue != "0" {
				t.Fatalf("runtime notification lost explicit zero: key=%s value=%s", mock.setCapKey, mock.setCapValue)
			}
		})
	}
}

// ── mock daemon ───────────────────────────────────────────────────────────────

// mockDaemon implements daemonDoer with configurable responses for testing.
type mockDaemon struct {
	statusResp    *afclient.DaemonStatusResponse
	statusErr     error
	statsResp     *afclient.DaemonStatsResponse
	statsErr      error
	actionResp    *afclient.DaemonActionResponse
	actionErr     error
	updateCalls   int
	updateReq     *afclient.DaemonUpdateRequest
	drainCalls    int
	drainSecs     int
	poolStatsResp *afclient.WorkareaPoolStats
	poolStatsErr  error
	evictResp     *afclient.EvictPoolResponse
	evictErr      error
	evictReq      *afclient.EvictPoolRequest
	setCapResp    *afclient.SetCapacityResponse
	setCapErr     error
	setCapKey     string
	setCapValue   string
}

func (m *mockDaemon) GetStatus() (*afclient.DaemonStatusResponse, error) {
	return m.statusResp, m.statusErr
}

func (m *mockDaemon) GetStats(_, _ bool) (*afclient.DaemonStatsResponse, error) {
	return m.statsResp, m.statsErr
}

func (m *mockDaemon) Pause() (*afclient.DaemonActionResponse, error) {
	return m.actionResp, m.actionErr
}

func (m *mockDaemon) Resume() (*afclient.DaemonActionResponse, error) {
	return m.actionResp, m.actionErr
}

func (m *mockDaemon) Stop() (*afclient.DaemonActionResponse, error) {
	return m.actionResp, m.actionErr
}

func (m *mockDaemon) Drain(secs int) (*afclient.DaemonActionResponse, error) {
	m.drainCalls++
	m.drainSecs = secs
	return m.actionResp, m.actionErr
}

func (m *mockDaemon) Update() (*afclient.DaemonActionResponse, error) {
	m.updateCalls++
	return m.actionResp, m.actionErr
}

func (m *mockDaemon) UpdateWithOptions(req afclient.DaemonUpdateRequest) (*afclient.DaemonActionResponse, error) {
	m.updateCalls++
	reqCopy := req
	m.updateReq = &reqCopy
	return m.actionResp, m.actionErr
}

func (m *mockDaemon) GetPoolStats() (*afclient.WorkareaPoolStats, error) {
	return m.poolStatsResp, m.poolStatsErr
}

func (m *mockDaemon) EvictPool(req afclient.EvictPoolRequest) (*afclient.EvictPoolResponse, error) {
	m.evictReq = &req
	return m.evictResp, m.evictErr
}

func (m *mockDaemon) SetCapacityConfig(key, value string) (*afclient.SetCapacityResponse, error) {
	m.setCapKey = key
	m.setCapValue = value
	return m.setCapResp, m.setCapErr
}

// newTestHostCmd builds the canonical `host` command tree with a mock daemon
// injected. Each call creates an independent command tree — safe for parallel
// tests. The lifecycle leaves it exercises are the same instances the hidden
// `daemon` alias builds (see addHostLifecycleCommands); host_test.go asserts
// that parity separately.
func newTestHostCmd(mock daemonDoer, args []string) (*bytes.Buffer, error) {
	factory := func(_ afclient.DaemonConfig) daemonDoer { return mock }
	ds := func() afclient.DataSource { return afclient.NewMockClient() }
	cmd := newHostCmdWithFactory(factory, ds, Config{HostBinaryVersion: "test"})
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf, err
}

// fixtureStatusResp returns a canned DaemonStatusResponse for tests.
func fixtureStatusResp() *afclient.DaemonStatusResponse {
	return &afclient.DaemonStatusResponse{
		Status:          afclient.DaemonReady,
		Version:         "0.1.0",
		MachineID:       "mac-studio-test",
		PID:             42,
		UptimeSeconds:   3725,
		ActiveSessions:  3,
		MaxSessions:     8,
		ProjectsAllowed: 2,
		Timestamp:       "2026-04-27T12:00:00Z",
	}
}

// fixtureStatsResp returns a canned DaemonStatsResponse for tests.
func fixtureStatsResp() *afclient.DaemonStatsResponse {
	return &afclient.DaemonStatsResponse{
		Capacity: afclient.MachineCapacity{
			MaxConcurrentSessions: 8,
			MaxVCpuPerSession:     4,
			MaxMemoryMbPerSession: 8192,
			ReservedVCpu:          2,
			ReservedMemoryMb:      4096,
		},
		ActiveSessions: 3,
		QueueDepth:     1,
		Timestamp:      "2026-04-27T12:00:00Z",
	}
}

// fixtureActionResp returns a canned OK DaemonActionResponse.
func fixtureActionResp() *afclient.DaemonActionResponse {
	return &afclient.DaemonActionResponse{OK: true, Message: "accepted"}
}

// ── install / uninstall (in-process) ────────────────────────────────────────────
//
// Install/uninstall/doctor used to shell out to a Node `rensei-daemon`
// subprocess; they are implemented in-process via
// installer. The tests below pin the in-process integration:
// install writes a unit/plist, uninstall removes it, and doctor inspects it.

// TestDaemonInstallHelp verifies the install command exposes the expected
// flags in its help output.
func TestDaemonInstallHelp(t *testing.T) {
	t.Parallel()

	cmd := newDaemonInstallCmd("donmai")
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"--bin-path", "--process-priority", "--user", "--system"} {
		if !strings.Contains(out, want) {
			t.Errorf("install --help missing flag %q; got:\n%s", want, out)
		}
	}
}

// TestDaemonInstallInProcessRegistersHostRun verifies the install command
// dispatches to the Go installer in-process — writing a unit/plist that
// registers `<host-binary> host run`.
//
// IMPORTANT: this test passes --skip-service-manager so it never invokes
// launchctl/systemctl. Without that flag, the underlying installer
// bootstraps the unit into the developer's user-level launchd domain
// (gui/<uid>) using a plist path inside t.TempDir(). The temp dir is
// deleted when the test ends, but the registration in launchd's domain
// survives — leaving launchd trying to spawn a deleted binary every
// 30 seconds (KeepAlive=true), which on a developer machine clobbers
// any real `dev.rensei.daemon` registration and produces a silent
// re-spawn loop that's only visible via `launchctl print` /
// `~/Library/Logs/rensei/daemon.log`. The launchctl-bootstrap path
// itself is exercised in installer/launchd/launchd_test.go with a
// stubbed runner.
func TestDaemonInstallInProcessRegistersHostRun(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	// Use a fake host binary path to make the assertions deterministic.
	hostBin := tmp + "/af-fake"
	if err := testexec.WriteFile(hostBin, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec
		t.Fatalf("seed fake host binary: %v", err)
	}

	cmd := newDaemonInstallCmd("donmai")
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("unsupported OS for in-process installer test")
	}
	// --skip-service-manager makes the install hermetic: writes the
	// unit/plist into HOME/$LaunchAgents only, never calls launchctl
	// bootstrap or systemctl enable. See doc above for why.
	cmd.SetArgs([]string{"--bin-path", hostBin, "--skip-service-manager"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("install (skip-service-manager): %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, hostBin+" host run") {
		t.Errorf("expected install output to register `<bin> host run`, got:\n%s", out)
	}
	if strings.Contains(out, "rensei-daemon install") || strings.Contains(out, "brew install rensei") {
		t.Errorf("install output should NOT reference the legacy rensei-daemon shell-out, got:\n%s", out)
	}

	// Defense-in-depth: if a future change to the install path makes
	// --skip-service-manager a no-op or otherwise lets launchctl run,
	// boot the registration out of the user's launchd domain so the
	// developer's machine doesn't enter a respawn loop pointing at a
	// soon-to-be-deleted t.TempDir() plist. Best-effort — if there's
	// nothing registered, bootout exits non-zero and we ignore it.
	t.Cleanup(func() { _ = launchctlBootoutTestUnit() })
}

// launchctlBootoutTestUnit removes a dev.rensei.daemon registration
// from the developer's user-level launchd domain ONLY when the
// registered plist path lives inside a temp directory — i.e. when the
// registration was created by a test whose t.TempDir() is about to be
// deleted. If the registered path is the developer's real plist
// (~/Library/LaunchAgents/dev.rensei.daemon.plist or similar), this is
// a no-op. That asymmetry is deliberate: we want defensive cleanup of
// test pollution but never destructive cleanup of a legitimate
// developer install.
//
// The path-inspection step uses `launchctl print` and parses the
// `path = ...` line from its output. If parsing fails (e.g. launchd
// changes the print format), we err on the side of NOT booting out.
func launchctlBootoutTestUnit() error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	uid := strconv.Itoa(os.Geteuid())
	target := "gui/" + uid + "/dev.rensei.daemon"

	out, err := exec.Command("launchctl", "print", target).CombinedOutput() //nolint:gosec // G204: target = "gui/<uid>/<hardcoded service>"
	if err != nil {
		// Most likely "service not found" — nothing to clean up.
		return nil
	}
	plistPath := parseLaunchctlPath(string(out))
	if plistPath == "" {
		// Couldn't parse the plist path — refuse to bootout to avoid
		// clobbering a real registration we can't identify.
		return nil
	}
	if !looksLikeTestTempPath(plistPath) {
		// Registered path is the developer's real plist. Leave it alone.
		return nil
	}
	_ = exec.Command("launchctl", "bootout", target).Run() //nolint:gosec // G204: target = "gui/<uid>/<hardcoded service>"
	return nil
}

// parseLaunchctlPath extracts the value of the `path = ...` line from
// `launchctl print` output. Returns "" when the line is absent or
// malformed so the caller can treat parse failure as "do not act".
func parseLaunchctlPath(out string) string {
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "path = ") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "path = "))
		}
	}
	return ""
}

// looksLikeTestTempPath returns true when the given plist path is
// inside a directory tree commonly used for test temp dirs:
// macOS's `/private/var/folders/.../T/...` and `/var/folders/.../T/...`,
// `$TMPDIR`, and `/tmp`. Anything else (notably
// `~/Library/LaunchAgents/...`) returns false so cleanup leaves real
// developer installs intact.
func looksLikeTestTempPath(p string) bool {
	if p == "" {
		return false
	}
	if strings.HasPrefix(p, "/private/var/folders/") || strings.HasPrefix(p, "/var/folders/") {
		return true
	}
	if strings.HasPrefix(p, "/tmp/") {
		return true
	}
	if tmp := os.Getenv("TMPDIR"); tmp != "" && strings.HasPrefix(p, tmp) {
		return true
	}
	return false
}

// TestDaemonInstallWipesCachedJWT verifies the install command removes
// any pre-existing daemon.jwt so the daemon's first boot performs a
// fresh registration handshake with the orchestrator. Without this,
// re-installing on a machine that previously ran the daemon would
// short-circuit Register() on the stale cache and poll a workerId
// the orchestrator no longer recognizes — the "Worker not found" 404
// loop. Uses --skip-service-manager so the test stays hermetic.
func TestDaemonInstallWipesCachedJWT(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	// Pre-seed a stale cache. Place it at the canonical location the
	// runtime helper consults so the wipe logic finds it the same way
	// production code will.
	jwtPath := filepath.Join(tmp, ".donmai", "daemon.jwt")
	if err := os.MkdirAll(filepath.Dir(jwtPath), 0o750); err != nil {
		t.Fatalf("mkdir .donmai: %v", err)
	}
	if err := os.WriteFile(jwtPath, []byte(`{"workerId":"wkr_dead"}`), 0o600); err != nil {
		t.Fatalf("seed stale JWT: %v", err)
	}

	hostBin := tmp + "/af-fake"
	if err := testexec.WriteFile(hostBin, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec
		t.Fatalf("seed fake host binary: %v", err)
	}

	cmd := newDaemonInstallCmd("donmai")
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--bin-path", hostBin, "--skip-service-manager"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("install: %v", err)
	}

	if _, err := os.Stat(jwtPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("cache file at %s should be wiped after install (err=%v); install must remove stale cache so the daemon re-registers cleanly", jwtPath, err)
	}
	if !strings.Contains(buf.String(), "Cleared cached JWT") {
		t.Errorf("install output should announce the wipe so operators see what happened; got:\n%s", buf.String())
	}
}

// TestDaemonUninstallWipesCachedJWT mirrors the install-side test for
// the uninstall path. Wiping at uninstall ensures a subsequent install
// — even one that reuses an existing daemon.yaml without re-minting —
// starts clean.
func TestDaemonUninstallWipesCachedJWT(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	jwtPath := filepath.Join(tmp, ".donmai", "daemon.jwt")
	if err := os.MkdirAll(filepath.Dir(jwtPath), 0o750); err != nil {
		t.Fatalf("mkdir .donmai: %v", err)
	}
	if err := os.WriteFile(jwtPath, []byte(`{"workerId":"wkr_dead"}`), 0o600); err != nil {
		t.Fatalf("seed stale JWT: %v", err)
	}

	cmd := newDaemonUninstallCmd("donmai")
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--skip-service-manager"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("uninstall: %v", err)
	}

	if _, err := os.Stat(jwtPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("cache file at %s should be wiped after uninstall (err=%v)", jwtPath, err)
	}
}

// priorityServiceMarkers returns the service-definition fragments that mark the
// background process-priority mode on this OS, or skips the test where the
// installer is not supported.
func priorityServiceMarkers(t *testing.T) []string {
	t.Helper()
	switch runtime.GOOS {
	case "darwin":
		return []string{
			"<key>ProcessType</key>\n  <string>Background</string>",
			"<key>LowPriorityIO</key>", "<key>LowPriorityBackgroundIO</key>",
		}
	case "linux":
		return []string{"Nice=19\n", "CPUSchedulingPolicy=idle\n", "IOSchedulingClass=idle\n"}
	default:
		t.Skipf("installer only supports darwin/linux; this is %s", runtime.GOOS)
		return nil
	}
}

// installWithArgs runs `install --skip-service-manager` under the isolated HOME
// and returns its output and the service definition it wrote.
func installWithArgs(t *testing.T, hostBin string, args ...string) (output, service string) {
	t.Helper()
	cmd := newDaemonInstallCmd("donmai")
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs(append([]string{"--bin-path", hostBin, "--skip-service-manager"}, args...))
	if err := cmd.Execute(); err != nil {
		t.Fatalf("install %v: %v\n%s", args, err, buf.String())
	}
	output = buf.String()
	var servicePath string
	for _, line := range strings.Split(output, "\n") {
		if rest, ok := strings.CutPrefix(line, "Service registered: "); ok {
			servicePath = rest
		}
	}
	if servicePath == "" {
		t.Fatalf("install output has no service path:\n%s", output)
	}
	content, err := os.ReadFile(servicePath)
	if err != nil {
		t.Fatalf("read service definition: %v", err)
	}
	t.Cleanup(func() { _ = launchctlBootoutTestUnit() })
	return output, string(content)
}

func isolatedHostBin(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	hostBin := filepath.Join(tmp, "af-fake")
	if err := testexec.WriteFile(hostBin, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // test fixture must be executable
		t.Fatalf("seed fake host binary: %v", err)
	}
	return hostBin
}

// TestDaemonInstallProcessPriority pins what each mode writes, per OS: launchd
// keys on macOS, systemd directives on Linux, and nothing at all for the
// default. The service entrypoint is the plain host command in every mode.
func TestDaemonInstallProcessPriority(t *testing.T) {
	markers := priorityServiceMarkers(t)
	cases := []struct {
		name       string
		args       []string
		wantMarked bool
		wantLine   string // substring of the install output; empty means no priority line
		wantAbsent string // substring that must not appear
	}{
		{name: "flag omitted", args: nil, wantAbsent: "Process priority:"},
		{name: "explicit default", args: []string{"--process-priority", "default"}, wantLine: "Process priority: default"},
		{name: "interactive", args: []string{"--process-priority", "interactive"}, wantLine: "Process priority: interactive"},
		{name: "background", args: []string{"--process-priority", "background"}, wantMarked: true, wantLine: "Process priority: background"},
		{name: "case and space are ignored", args: []string{"--process-priority", " Background "}, wantMarked: true, wantLine: "Process priority: background"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hostBin := isolatedHostBin(t)
			out, service := installWithArgs(t, hostBin, tc.args...)

			if want := "Service command: " + hostBin + " host run\n"; !strings.Contains(out, want) {
				t.Errorf("install output missing the unwrapped service command %q:\n%s", want, out)
			}
			if tc.wantLine != "" && !strings.Contains(out, tc.wantLine) {
				t.Errorf("install output missing %q:\n%s", tc.wantLine, out)
			}
			if tc.wantAbsent != "" && strings.Contains(out, tc.wantAbsent) {
				t.Errorf("install output must not contain %q:\n%s", tc.wantAbsent, out)
			}
			for _, marker := range markers {
				if got := strings.Contains(service, marker); got != tc.wantMarked {
					t.Errorf("service definition contains %q = %v, want %v:\n%s", marker, got, tc.wantMarked, service)
				}
			}
		})
	}
}

// TestDaemonInstallInteractivePriority pins what the interactive mode changes in
// the service definition: exactly the ProcessType on macOS, nothing on Linux.
// It also pins that a later install without the flag keeps the mode.
func TestDaemonInstallInteractivePriority(t *testing.T) {
	_ = priorityServiceMarkers(t) // skips where the installer is unsupported
	const processType = "<key>ProcessType</key>\n  <string>Interactive</string>\n"
	hostBin := isolatedHostBin(t)

	_, defaultService := installWithArgs(t, hostBin)
	_, service := installWithArgs(t, hostBin, "--process-priority", "interactive")
	if runtime.GOOS == "linux" {
		if service != defaultService {
			t.Errorf("interactive unit differs from the default unit:\n%s", service)
		}
	} else {
		if !strings.Contains(service, processType) {
			t.Errorf("interactive plist has no ProcessType=Interactive:\n%s", service)
		}
		if strings.Contains(service, "<key>LowPriority") {
			t.Errorf("interactive plist must not carry low-priority I/O keys:\n%s", service)
		}
	}

	out, kept := installWithArgs(t, hostBin)
	if kept != service {
		t.Errorf("re-install without the flag changed the service definition:\n%s", kept)
	}
	if !strings.Contains(out, "Process priority: interactive (kept from the previous install") {
		t.Errorf("re-install output must say the mode was kept:\n%s", out)
	}
}

// TestDaemonInstallHelpExplainsProcessPriority pins that the help names every
// mode and does not present default as the normal priority on macOS.
func TestDaemonInstallHelpExplainsProcessPriority(t *testing.T) {
	cmd := newDaemonInstallCmd("donmai")
	help := cmd.Long + "\n" + cmd.Flags().Lookup("process-priority").Usage
	for _, mode := range servicepriority.Modes() {
		if !strings.Contains(cmd.Long, "--process-priority "+string(mode)) {
			t.Errorf("long help does not explain mode %q", mode)
		}
		if usage := cmd.Flags().Lookup("process-priority").Usage; !strings.Contains(usage, `"`+string(mode)+`"`) {
			t.Errorf("flag usage does not list mode %q: %s", mode, usage)
		}
	}
	flat := strings.Join(strings.Fields(help), " ")
	for _, want := range []string{
		"it writes the same unit as default",
		"On macOS it is not: launchd runs such a service",
		"Choose interactive on a machine that mainly hosts sessions",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("help is missing %q:\n%s", want, cmd.Long)
		}
	}
}

// TestDaemonInstallKeepsProcessPriorityWhenFlagOmitted pins that re-running
// install without the flag, the documented recovery step after an upgrade or a
// daemon test run, keeps the saved mode. Only an explicit flag changes it.
func TestDaemonInstallKeepsProcessPriorityWhenFlagOmitted(t *testing.T) {
	markers := priorityServiceMarkers(t)
	hostBin := isolatedHostBin(t)

	assertBackground := func(step, service string, want bool) {
		t.Helper()
		for _, marker := range markers {
			if got := strings.Contains(service, marker); got != want {
				t.Errorf("%s: service definition contains %q = %v, want %v", step, marker, got, want)
			}
		}
	}

	_, service := installWithArgs(t, hostBin, "--process-priority", "background")
	assertBackground("explicit background", service, true)

	out, service := installWithArgs(t, hostBin)
	assertBackground("re-install without the flag", service, true)
	if !strings.Contains(out, "Process priority: background (kept from the previous install") {
		t.Errorf("re-install output must say the mode was kept:\n%s", out)
	}

	out, service = installWithArgs(t, hostBin, "--process-priority", "default")
	assertBackground("explicit default", service, false)
	if !strings.Contains(out, "Process priority: default") {
		t.Errorf("explicit default output missing the mode:\n%s", out)
	}

	out, service = installWithArgs(t, hostBin)
	assertBackground("re-install after explicit default", service, false)
	if strings.Contains(out, "Process priority:") {
		t.Errorf("a kept default is the unremarkable case and must stay silent:\n%s", out)
	}
}

// TestDaemonInstallReportsUnloadWait pins what an operator sees on macOS while
// install waits for the running daemon to stop, and when the new service cannot
// be loaded. A launchctl script on PATH stands in for the service manager.
func TestDaemonInstallReportsUnloadWait(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("launchd is macOS only")
	}
	hostBin := isolatedHostBin(t)
	stubDir := t.TempDir()
	// print finds the old job until bootout by path, which blocks on a real
	// launchd until the old process has ended; bootstrap always fails.
	script := `#!/bin/sh
dir="${0%/*}"
case "$1" in
print)
  [ -e "$dir/gone" ] && exit 113
  [ -e "$dir/stopping" ] && : >"$dir/gone"
  printf '\texit timeout = 60\n' ;;
bootout) : >"$dir/stopping"; [ $# -eq 3 ] && : >"$dir/gone"; exit 0 ;;
bootstrap) echo "Bootstrap failed: 125: stub"; exit 125 ;;
esac
`
	if err := testexec.WriteFile(filepath.Join(stubDir, "launchctl"), []byte(script), 0o755); err != nil { //nolint:gosec // test fixture must be executable
		t.Fatalf("write launchctl stub: %v", err)
	}
	t.Setenv("PATH", stubDir)

	cmd := newDaemonInstallCmd("donmai")
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--bin-path", hostBin})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "is not loaded") || !strings.Contains(err.Error(), "launchctl bootstrap gui/") {
		t.Errorf("error = %v, want it to say the service is not loaded and how to load it", err)
	}
	if want := "Waiting for the running daemon to stop (launchd allows 1m0s)."; strings.Count(stderr.String(), want) != 1 {
		t.Errorf("stderr must say %q once:\n%s", want, stderr.String())
	}
	if strings.Contains(stdout.String(), "Service registered") {
		t.Errorf("a failed install must not report a registered service:\n%s", stdout.String())
	}
}

func TestDaemonInstallRejectsInvalidProcessPriority(t *testing.T) {
	for _, value := range []string{"faster", "utility"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			cmd := newDaemonInstallCmd("donmai")
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{"--process-priority", value, "--skip-service-manager"})
			err := cmd.Execute()
			if err == nil {
				t.Fatalf("expected an error for --process-priority %s", value)
			}
			if want := "invalid --process-priority"; !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, want it to contain %q", err, want)
			}
			if !strings.Contains(err.Error(), "want default, interactive or background") {
				t.Fatalf("error = %v, want it to list the valid modes", err)
			}
		})
	}
}

// TestDaemonInstallNoLegacyShellOut verifies the install command does NOT
// fail with the old `rensei-daemon: command not found` error when the
// legacy binary is absent — the new in-process implementation never looks
// it up on PATH.
//
// Uses --skip-service-manager for the same reason as
// TestDaemonInstallInProcessRegistersDaemonRun (see that test's
// IMPORTANT note): without it, a developer-machine run of this test
// bootstraps a unit pointing at a t.TempDir() plist that gets deleted
// when the test ends, leaving launchd with a 30-second respawn loop
// against a missing file. Defensive launchctl bootout in t.Cleanup
// guards against future install-path changes that demote
// --skip-service-manager.
func TestDaemonInstallNoLegacyShellOut(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("PATH", t.TempDir()) // empty PATH — would have broken old shim

	cmd := newDaemonInstallCmd("donmai")
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--skip-service-manager"})
	err := cmd.Execute()
	if err != nil {
		if strings.Contains(err.Error(), "rensei-daemon") || strings.Contains(err.Error(), "brew install rensei") {
			t.Errorf("error must NOT reference legacy rensei-daemon binary; got: %v", err)
		}
	}
	t.Cleanup(func() { _ = launchctlBootoutTestUnit() })
}

// TestDaemonUninstallHelp verifies the uninstall command exposes the
// expected flags in its help output.
func TestDaemonUninstallHelp(t *testing.T) {
	t.Parallel()

	cmd := newDaemonUninstallCmd("donmai")
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"--user", "--system"} {
		if !strings.Contains(out, want) {
			t.Errorf("uninstall --help missing flag %q; got:\n%s", want, out)
		}
	}
}

// TestDaemonUninstallNoServiceInstalled verifies the uninstall command
// returns gracefully (no error) when no unit/plist is currently installed,
// rather than the legacy "rensei-daemon: command not found" failure.
//
// IMPORTANT: passes --skip-service-manager. Without it, this test calls
// `launchctl bootout gui/<uid>/dev.rensei.daemon` against the developer's
// real launchd domain — which boots out any properly-installed daemon
// and leaves the plist on disk but unregistered. HOME being a temp dir
// does NOT sandbox the launchctl call (the bootout is against the
// running launchd domain, not a HOME-relative path). Defensive
// bootout-on-cleanup guards against future regressions. The
// "real launchctl bootout returns service-not-found" code path is
// covered in installer/launchd/launchd_test.go with stubbed runners.
func TestDaemonUninstallNoServiceInstalled(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("PATH", t.TempDir())

	cmd := newDaemonUninstallCmd("donmai")
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--skip-service-manager"})
	if err := cmd.Execute(); err != nil {
		// Only "service manager not available" is acceptable — never the
		// legacy shell-out error.
		if strings.Contains(err.Error(), "rensei-daemon") {
			t.Errorf("error must NOT reference legacy rensei-daemon binary; got: %v", err)
		}
	}
	t.Cleanup(func() { _ = launchctlBootoutTestUnit() })
}

// ── parent help ───────────────────────────────────────────────────────────────

func TestDaemonParentHelp(t *testing.T) {
	t.Parallel()

	cmd := newDaemonCmd(Config{})
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"install", "uninstall", "setup", "status", "logs",
		"doctor", "pause", "resume", "update", "drain", "stop", "stats",
		"evict", "set",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("daemon --help missing subcommand %q; got:\n%s", want, out)
		}
	}
}

// ── status ────────────────────────────────────────────────────────────────────

func TestDaemonStatusHumanOutput(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{statusResp: fixtureStatusResp()}
	mock.statusResp.MaxConcurrentScans, mock.statusResp.RunningScans, mock.statusResp.WaitingScans = 2, new(1), new(3)
	buf, err := newTestHostCmd(mock, []string{"status"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()

	for _, want := range []string{
		"Daemon:", "ready",
		"Machine:", "mac-studio-test",
		"Version:", "0.1.0",
		"PID:", "42",
		"Uptime:", "1h2m5s",
		"Sessions:", "3 / 8",
		"Projects:", "2 allowed",
		"1 / 2 running, 3 waiting",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status output missing %q; got:\n%s", want, out)
		}
	}
}

func TestDaemonStatusJSONOutput(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{statusResp: fixtureStatusResp()}
	if err := json.Unmarshal([]byte(`{"maxConcurrentScans":2,"runningScans":1,"waitingScans":3}`), mock.statusResp); err != nil {
		t.Fatal(err)
	}
	buf, err := newTestHostCmd(mock, []string{"status", "--json"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	var resp afclient.DaemonStatusResponse
	if err := json.Unmarshal(buf.Bytes(), &resp); err != nil {
		t.Fatalf("output not valid JSON: %v\n%s", err, buf.String())
	}
	if resp.MaxConcurrentScans != 2 || resp.RunningScans == nil || *resp.RunningScans != 1 || resp.WaitingScans == nil || *resp.WaitingScans != 3 {
		t.Error("missing JSON scan counts")
	}
	if resp.MachineID != "mac-studio-test" {
		t.Errorf("machineId = %q, want %q", resp.MachineID, "mac-studio-test")
	}
	if resp.Status != afclient.DaemonReady {
		t.Errorf("status = %q, want %q", resp.Status, afclient.DaemonReady)
	}
}

func TestDaemonStatusError(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{statusErr: fmt.Errorf("connection refused")}
	_, err := newTestHostCmd(mock, []string{"status"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	// daemonDownErr converts connection-refused errors into actionable user guidance.
	if !strings.Contains(err.Error(), "daemon is not running") {
		t.Errorf("error should mention daemon not running; got: %v", err)
	}
}

// ── stats ─────────────────────────────────────────────────────────────────────

func TestDaemonStatsHumanOutput(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{statsResp: fixtureStatsResp()}
	buf, err := newTestHostCmd(mock, []string{"stats"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()

	for _, want := range []string{
		"Active sessions:", "3 / 8",
		"Queue depth:", "1",
		"Max vCPU/session:", "4",
		"Max mem/session:", "8192",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stats output missing %q; got:\n%s", want, out)
		}
	}
}

func TestDaemonStatsJSONOutput(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{statsResp: fixtureStatsResp()}
	buf, err := newTestHostCmd(mock, []string{"stats", "--json"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	var resp afclient.DaemonStatsResponse
	if err := json.Unmarshal(buf.Bytes(), &resp); err != nil {
		t.Fatalf("output not valid JSON: %v\n%s", err, buf.String())
	}
	if resp.ActiveSessions != 3 {
		t.Errorf("activeSessions = %d, want 3", resp.ActiveSessions)
	}
}

func TestDaemonStatsWithPool(t *testing.T) {
	t.Parallel()

	resp := fixtureStatsResp()
	resp.Pool = &afclient.WorkareaPoolStats{
		TotalMembers:     5,
		ReadyMembers:     3,
		AcquiredMembers:  2,
		WarmingMembers:   0,
		InvalidMembers:   0,
		TotalDiskUsageMb: 1024,
	}
	mock := &mockDaemon{statsResp: resp}
	buf, err := newTestHostCmd(mock, []string{"stats", "--pool"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "Workarea pool:") {
		t.Errorf("stats --pool missing pool section; got:\n%s", out)
	}
	if !strings.Contains(out, "1024") {
		t.Errorf("stats --pool missing disk usage; got:\n%s", out)
	}
}

func TestDaemonStatsWithByMachine(t *testing.T) {
	t.Parallel()

	resp := fixtureStatsResp()
	resp.ByMachine = []afclient.MachineStats{
		{
			ID:             "mac-studio-test",
			Region:         "home-network",
			Status:         afclient.DaemonReady,
			Version:        "0.1.0",
			ActiveSessions: 3,
			Capacity:       afclient.MachineCapacity{MaxConcurrentSessions: 8},
			UptimeSeconds:  3725,
		},
	}
	mock := &mockDaemon{statsResp: resp}
	buf, err := newTestHostCmd(mock, []string{"stats", "--by-machine"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "Per-machine:") {
		t.Errorf("stats --by-machine missing section; got:\n%s", out)
	}
	if !strings.Contains(out, "mac-studio-test") {
		t.Errorf("stats --by-machine missing machine ID; got:\n%s", out)
	}
}

func TestDaemonStatsError(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{statsErr: fmt.Errorf("daemon unreachable")}
	_, err := newTestHostCmd(mock, []string{"stats"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "daemon unreachable") {
		t.Errorf("error should contain 'daemon unreachable'; got: %v", err)
	}
}

// ── pause ─────────────────────────────────────────────────────────────────────

func TestDaemonPauseSuccess(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{actionResp: fixtureActionResp()}
	buf, err := newTestHostCmd(mock, []string{"pause"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(buf.String(), "pause") {
		t.Errorf("output missing 'pause'; got:\n%s", buf.String())
	}
}

func TestDaemonPauseError(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{actionErr: fmt.Errorf("daemon offline")}
	_, err := newTestHostCmd(mock, []string{"pause"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "daemon offline") {
		t.Errorf("error should contain 'daemon offline'; got: %v", err)
	}
}

func TestDaemonPauseRejected(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{actionResp: &afclient.DaemonActionResponse{OK: false, Message: "already paused"}}
	_, err := newTestHostCmd(mock, []string{"pause"})
	if err == nil {
		t.Fatal("expected error for rejected action, got nil")
	}
	if !strings.Contains(err.Error(), "already paused") {
		t.Errorf("error should mention 'already paused'; got: %v", err)
	}
}

// ── resume ────────────────────────────────────────────────────────────────────

func TestDaemonResumeSuccess(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{actionResp: fixtureActionResp()}
	buf, err := newTestHostCmd(mock, []string{"resume"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(buf.String(), "resume") {
		t.Errorf("output missing 'resume'; got:\n%s", buf.String())
	}
}

// ── update ────────────────────────────────────────────────────────────────────

func TestDaemonUpdateSuccess(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{actionResp: fixtureActionResp()}
	buf, err := newTestHostCmd(mock, []string{"update"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(buf.String(), "update") {
		t.Errorf("output missing 'update'; got:\n%s", buf.String())
	}
	if mock.updateReq != nil {
		t.Errorf("plain update unexpectedly sent options: %+v", mock.updateReq)
	}
}

func TestDaemonUpdateFlags(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		args []string
		want afclient.DaemonUpdateRequest
	}{
		{
			name: "allow rollback with target version",
			args: []string{"update", "--allow-rollback", "--version", "v0.73.37"},
			want: afclient.DaemonUpdateRequest{
				TargetVersion: "v0.73.37",
				AllowRollback: true,
			},
		},
		{
			name: "override flag without named sessions",
			args: []string{"update", "--allow-rollback", "--allow-strand-headless"},
			want: afclient.DaemonUpdateRequest{
				AllowRollback:       true,
				AllowStrandHeadless: true,
			},
		},
		{
			name: "override flag with repeated strand-session flags",
			args: []string{"update", "--allow-rollback", "--allow-strand-headless", "--strand-session", "sess-1", "--strand-session", "sess-2"},
			want: afclient.DaemonUpdateRequest{
				AllowRollback:          true,
				AllowStrandHeadless:    true,
				StrandHeadlessSessions: []string{"sess-1", "sess-2"},
			},
		},
		{
			name: "override flag with comma-separated strand-session values",
			args: []string{"update", "--allow-rollback", "--allow-strand-headless", "--strand-session", "sess-1,sess-2"},
			want: afclient.DaemonUpdateRequest{
				AllowRollback:          true,
				AllowStrandHeadless:    true,
				StrandHeadlessSessions: []string{"sess-1", "sess-2"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mock := &mockDaemon{actionResp: fixtureActionResp()}
			if _, err := newTestHostCmd(mock, tc.args); err != nil {
				t.Fatalf("execute %v: %v", tc.args, err)
			}
			if mock.updateReq == nil {
				t.Fatalf("expected UpdateWithOptions call for args %v", tc.args)
			}
			if mock.updateReq.TargetVersion != tc.want.TargetVersion ||
				mock.updateReq.AllowRollback != tc.want.AllowRollback ||
				mock.updateReq.AllowStrandHeadless != tc.want.AllowStrandHeadless ||
				strings.Join(mock.updateReq.StrandHeadlessSessions, ",") != strings.Join(tc.want.StrandHeadlessSessions, ",") {
				t.Fatalf("updateReq = %+v, want %+v", *mock.updateReq, tc.want)
			}
		})
	}
}

// ── drain ─────────────────────────────────────────────────────────────────────

func TestDaemonDrainSuccess(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{actionResp: fixtureActionResp()}
	buf, err := newTestHostCmd(mock, []string{"drain"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(buf.String(), "drain") {
		t.Errorf("output missing 'drain'; got:\n%s", buf.String())
	}
	if mock.drainCalls != 1 {
		t.Errorf("Drain called %d times, want 1", mock.drainCalls)
	}
}

func TestDaemonDrainTimeout(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{actionResp: fixtureActionResp()}
	_, err := newTestHostCmd(mock, []string{"drain", "--timeout", "120"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if mock.drainSecs != 120 {
		t.Errorf("Drain timeout = %d, want 120", mock.drainSecs)
	}
}

// ── stop ──────────────────────────────────────────────────────────────────────

func TestDaemonStopSuccess(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{actionResp: fixtureActionResp()}
	buf, err := newTestHostCmd(mock, []string{"stop"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(buf.String(), "stop") {
		t.Errorf("output missing 'stop'; got:\n%s", buf.String())
	}
}

func TestDaemonStopError(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{actionErr: fmt.Errorf("not reachable")}
	_, err := newTestHostCmd(mock, []string{"stop"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

// ── httptest server integration ───────────────────────────────────────────────

// TestDaemonStatusHTTPMock exercises the full DaemonClient HTTP path against
// an httptest.Server, verifying that the client parses real JSON responses.
func TestDaemonStatusHTTPMock(t *testing.T) {
	t.Parallel()

	fixture := fixtureStatusResp()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/status" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fixture)
	}))
	t.Cleanup(srv.Close)

	client := afclient.NewDaemonClientFromURL(srv.URL)
	resp, err := client.GetStatus()
	if err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	if resp.MachineID != fixture.MachineID {
		t.Errorf("machineId = %q, want %q", resp.MachineID, fixture.MachineID)
	}
	if resp.Status != fixture.Status {
		t.Errorf("status = %q, want %q", resp.Status, fixture.Status)
	}
	if resp.ActiveSessions != fixture.ActiveSessions {
		t.Errorf("activeSessions = %d, want %d", resp.ActiveSessions, fixture.ActiveSessions)
	}
}

// TestDaemonStatsHTTPMock exercises the stats endpoint through the real HTTP client.
func TestDaemonStatsHTTPMock(t *testing.T) {
	t.Parallel()

	fixture := fixtureStatsResp()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/stats" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fixture)
	}))
	t.Cleanup(srv.Close)

	client := afclient.NewDaemonClientFromURL(srv.URL)
	resp, err := client.GetStats(false, false)
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if resp.ActiveSessions != fixture.ActiveSessions {
		t.Errorf("activeSessions = %d, want %d", resp.ActiveSessions, fixture.ActiveSessions)
	}
	if resp.QueueDepth != fixture.QueueDepth {
		t.Errorf("queueDepth = %d, want %d", resp.QueueDepth, fixture.QueueDepth)
	}
}

// TestDaemonActionHTTPMock exercises action endpoints (pause, resume, drain,
// stop, update) through a single httptest.Server.
func TestDaemonActionHTTPMock(t *testing.T) {
	t.Parallel()

	actionPaths := []string{
		"/api/daemon/pause",
		"/api/daemon/resume",
		"/api/daemon/drain",
		"/api/daemon/stop",
		"/api/daemon/update",
	}

	for _, path := range actionPaths {
		path := path
		t.Run(strings.TrimPrefix(path, "/api/daemon/"), func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != path {
					http.Error(w, "not found", http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(afclient.DaemonActionResponse{
					OK:      true,
					Message: "accepted",
				})
			}))
			t.Cleanup(srv.Close)

			client := afclient.NewDaemonClientFromURL(srv.URL)
			var (
				resp *afclient.DaemonActionResponse
				err  error
			)
			switch path {
			case "/api/daemon/pause":
				resp, err = client.Pause()
			case "/api/daemon/resume":
				resp, err = client.Resume()
			case "/api/daemon/drain":
				resp, err = client.Drain(0)
			case "/api/daemon/stop":
				resp, err = client.Stop()
			case "/api/daemon/update":
				resp, err = client.Update()
			}
			if err != nil {
				t.Fatalf("client method: %v", err)
			}
			if !resp.OK {
				t.Errorf("expected OK=true; got %+v", resp)
			}
		})
	}
}

// ── doctor (in-process) ─────────────────────────────────────────────────────────

// TestDaemonDoctorHelp verifies the doctor command exposes the expected flags.
func TestDaemonDoctorHelp(t *testing.T) {
	t.Parallel()

	cmd := newDaemonDoctorCmd("donmai")
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"--json", "--user", "--system", "--fix", "--config"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor --help missing flag %q; got:\n%s", want, out)
		}
	}
}

// TestDaemonDoctorReportsMissingService verifies that when no unit/plist is
// installed, doctor exits non-zero with a clear "service is not installed"
// message — and never references the legacy rensei-daemon binary.
func TestDaemonDoctorReportsMissingService(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	cmd := newDaemonDoctorCmd("donmai")
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs(nil)
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error when service is not installed")
	}
	if strings.Contains(err.Error(), "rensei-daemon") {
		t.Errorf("error must NOT reference legacy rensei-daemon binary; got: %v", err)
	}
	if !strings.Contains(err.Error(), "not installed") {
		t.Errorf("error should mention 'not installed'; got: %v", err)
	}

	// The doctor output must report binary-presence based on the *actual*
	// Go binary the installer would register.
	out := buf.String()
	if !strings.Contains(out, "Host binary:") || !strings.Contains(out, "Binary present:") {
		t.Errorf("expected doctor output to include Host binary / Binary present rows; got:\n%s", out)
	}
}

// TestDaemonDoctorJSONOutput verifies the --json flag emits a structured
// report of the in-process installer state.
func TestDaemonDoctorJSONOutput(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("installer only supports darwin/linux; this is %s", runtime.GOOS)
	}
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	cmd := newDaemonDoctorCmd("donmai")
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--json"})
	// Doctor returns an error when the service is not installed; we still
	// expect a JSON body on stdout.
	_ = cmd.Execute()

	// stdout must be valid JSON.
	var report map[string]any
	if err := json.Unmarshal(buf.Bytes(), &report); err != nil {
		t.Fatalf("expected --json to emit valid JSON; got: %v\noutput:\n%s", err, buf.String())
	}
	if _, ok := report["OS"]; !ok {
		t.Errorf("expected JSON to include OS field; got: %v", report)
	}
	if _, ok := report["Installed"]; !ok {
		t.Errorf("expected JSON to include Installed field; got: %v", report)
	}
}

// ── logs helper unit tests ────────────────────────────────────────────────────

func TestPrintLogLineNDJSON(t *testing.T) {
	t.Parallel()

	line := `{"time":"2026-04-27T12:00:00Z","level":"info","msg":"daemon ready"}`
	var buf bytes.Buffer
	printLogLine(&buf, line, true)
	out := buf.String()
	if !strings.Contains(out, "INFO") {
		t.Errorf("expected INFO level; got: %s", out)
	}
	if !strings.Contains(out, "daemon ready") {
		t.Errorf("expected message; got: %s", out)
	}
}

func TestPrintLogLineRaw(t *testing.T) {
	t.Parallel()

	line := `{"time":"2026-04-27T12:00:00Z","level":"info","msg":"daemon ready"}`
	var buf bytes.Buffer
	printLogLine(&buf, line, false)
	out := buf.String()
	// raw = false for parseJSON means don't parse → print as-is
	if !strings.Contains(out, `"msg"`) {
		t.Errorf("expected raw JSON output; got: %s", out)
	}
}

func TestPrintLogLinePlain(t *testing.T) {
	t.Parallel()

	line := "plain text log line"
	var buf bytes.Buffer
	printLogLine(&buf, line, true)
	if !strings.Contains(buf.String(), line) {
		t.Errorf("expected plain line; got: %s", buf.String())
	}
}

// ── helper functions ──────────────────────────────────────────────────────────

func TestFormatUptimeSeconds(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   int64
		want string
	}{
		{0, "0s"},
		{-1, "0s"},
		{45, "45s"},
		{60, "1m"},
		{3600, "1h"},
		{3725, "1h2m5s"},
		{3660, "1h1m"},
		{3605, "1h5s"},
		{125, "2m5s"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(fmt.Sprintf("%d", tc.in), func(t *testing.T) {
			t.Parallel()
			got := formatUptimeSeconds(tc.in)
			if got != tc.want {
				t.Errorf("formatUptimeSeconds(%d) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestExpandHomePath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in      string
		hasHome bool
	}{
		{"~/.donmai/daemon.log", true},
		{"/absolute/path", false},
		{"relative/path", false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.in, func(t *testing.T) {
			t.Parallel()
			got := expandHomePath(tc.in)
			if tc.hasHome && strings.HasPrefix(got, "~/") {
				t.Errorf("expandHomePath(%q) still starts with ~/: %q", tc.in, got)
			}
			if !tc.hasHome && got != tc.in {
				t.Errorf("expandHomePath(%q) modified non-~ path: %q", tc.in, got)
			}
		})
	}
}

func TestDaemonConfigBaseURL(t *testing.T) {
	t.Parallel()

	cases := []struct {
		cfg  afclient.DaemonConfig
		want string
	}{
		{afclient.DaemonConfig{Host: "127.0.0.1", Port: 7734}, "http://127.0.0.1:7734"},
		{afclient.DaemonConfig{Host: "", Port: 0}, "http://127.0.0.1:7734"},
		{afclient.DaemonConfig{Host: "10.0.0.1", Port: 9000}, "http://10.0.0.1:9000"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.want, func(t *testing.T) {
			t.Parallel()
			got := tc.cfg.BaseURL()
			if got != tc.want {
				t.Errorf("BaseURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestDaemonSetupWritesDefaultConfig verifies that `daemon setup` runs the
// in-process Go wizard and, in non-TTY environments, writes the
// default config to the path provided via --config.
func TestDaemonSetupWritesDefaultConfig(t *testing.T) {
	// Force the non-TTY path via the wizard skip env (mirrors
	// DONMAI_DAEMON_SKIP_WIZARD).
	t.Setenv("DONMAI_DAEMON_SKIP_WIZARD", "1")

	cfgPath := filepath.Join(t.TempDir(), "daemon.yaml")
	cmd := newDaemonSetupCmd("donmai")
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--config", cfgPath})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("daemon setup: %v", err)
	}
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatalf("expected config file at %s: %v", cfgPath, err)
	}
}

// TestDaemonClientTimeout verifies that a slow server causes a timeout error.
func TestDaemonClientTimeout(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Delay longer than client timeout (10s) — we use sleep proportional
		// to avoid making the test slow by configuring a short timeout.
		time.Sleep(200 * time.Millisecond) // short for test; real timeout is 10s
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	// Use a fresh client with a very short timeout to trigger the error.
	c := afclient.NewDaemonClientFromURL(srv.URL)
	// We cannot change the timeout on the exported client from outside the package,
	// but we can verify the error path by hitting a closed server.
	srv.Close()
	_, err := c.GetStatus()
	if err == nil {
		t.Fatal("expected error from closed server, got nil")
	}
}

// TestWriteDaemonStatusTable exercises the human-readable status renderer.
func TestWriteDaemonStatusTable(t *testing.T) {
	t.Parallel()

	r := fixtureStatusResp()
	r.ProcessPriority = &afclient.DaemonProcessPriorityStatus{Mode: "background", ConfiguredMode: "background", Evidence: "ps PRI=4"}
	r.SeatBudget = &afclient.SeatBudgetStatus{Mode: "best-effort", CPUs: 4, MemoryMB: 8192, Detail: "caps"}
	var buf bytes.Buffer
	if err := writeDaemonStatusTable(&buf, r); err != nil {
		t.Fatalf("writeDaemonStatusTable: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"mac-studio-test", "0.1.0", "42", "3 / 8", "2 allowed", "Process priority:", "background", "Seat budget:", "best-effort, 4 CPUs, 8192 MB"} {
		if !strings.Contains(out, want) {
			t.Errorf("table missing %q; got:\n%s", want, out)
		}
	}
	// The row names the mode, never the scheduler's raw value.
	for _, banned := range []string{"PRI", "ps "} {
		if strings.Contains(out, banned) {
			t.Errorf("table leaks the raw observation %q; got:\n%s", banned, out)
		}
	}
}

// TestWriteDaemonStatusTable_OlderDaemon pins that a daemon predating the
// processPriority field reads as "not reported" rather than "unsupported".
func TestWriteDaemonStatusTable_OlderDaemon(t *testing.T) {
	t.Parallel()

	var r afclient.DaemonStatusResponse
	if err := json.Unmarshal([]byte(`{"status":"ready","version":"0.0.1","machineId":"old","pid":1}`), &r); err != nil {
		t.Fatalf("decode older daemon status: %v", err)
	}
	var buf bytes.Buffer
	if err := writeDaemonStatusTable(&buf, &r); err != nil {
		t.Fatalf("writeDaemonStatusTable: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "Process priority:") || !strings.Contains(out, "not reported") {
		t.Errorf("older daemon must show the row as not reported; got:\n%s", out)
	}
	if strings.Contains(out, "unsupported") {
		t.Errorf("older daemon must not read as unsupported; got:\n%s", out)
	}
}

func TestFormatProcessPriorityStatus(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		status *afclient.DaemonProcessPriorityStatus
		want   string
	}{
		{name: "daemon does not report it", status: nil, want: "not reported"},
		{name: "empty mode", status: &afclient.DaemonProcessPriorityStatus{}, want: "not reported"},
		{name: "default", status: &afclient.DaemonProcessPriorityStatus{Mode: "default", Evidence: "ps PRI=20"}, want: "default"},
		{name: "interactive", status: &afclient.DaemonProcessPriorityStatus{Mode: "interactive", Evidence: "ps PRI=31"}, want: "interactive"},
		{name: "background", status: &afclient.DaemonProcessPriorityStatus{Mode: "background", Evidence: "ps PRI=4"}, want: "background"},
		{
			name:   "installed setting not applied yet",
			status: &afclient.DaemonProcessPriorityStatus{Mode: "default", ConfiguredMode: "background", Warning: "saved setting is background but the running daemon is default; restart the installed service to apply it (a daemon started from a terminal does not use it)"},
			want:   "default — saved setting is background but the running daemon is default; restart the installed service to apply it (a daemon started from a terminal does not use it)",
		},
		{
			name:   "observation failed",
			status: &afclient.DaemonProcessPriorityStatus{Mode: "unknown", Warning: "could not read the live process priority: boom"},
			want:   "unknown — could not read the live process priority: boom",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := formatProcessPriorityStatus(tc.status); got != tc.want {
				t.Errorf("formatProcessPriorityStatus() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestFormatSeatBudgetStatus pins the seat budget row: the posture with the
// values, none for budgeting off, not reported against an older daemon.
func TestFormatSeatBudgetStatus(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		status *afclient.SeatBudgetStatus
		want   string
	}{
		{name: "daemon does not report it", status: nil, want: "not reported"},
		{name: "empty mode", status: &afclient.SeatBudgetStatus{}, want: "not reported"},
		{name: "off", status: &afclient.SeatBudgetStatus{Mode: "none"}, want: "none"},
		{name: "off with a non-default class", status: &afclient.SeatBudgetStatus{Mode: "none", QoS: "utility"}, want: "none (seat QoS: utility)"},
		{name: "off with the default class stays bare", status: &afclient.SeatBudgetStatus{Mode: "none", QoS: "default"}, want: "none"},
		{name: "best effort", status: &afclient.SeatBudgetStatus{Mode: "best-effort", CPUs: 4, MemoryMB: 8192}, want: "best-effort, 4 CPUs, 8192 MB"},
		{name: "best effort with a class", status: &afclient.SeatBudgetStatus{Mode: "best-effort", CPUs: 4, MemoryMB: 8192, QoS: "utility"}, want: "best-effort, 4 CPUs, 8192 MB, seat QoS: utility"},
		{name: "best effort with a class and detail", status: &afclient.SeatBudgetStatus{Mode: "best-effort", CPUs: 4, QoS: "utility", Detail: "caps"}, want: "best-effort, 4 CPUs, seat QoS: utility — caps"},
		{name: "enforced with detail", status: &afclient.SeatBudgetStatus{Mode: "enforced", CPUs: 2, Detail: "via transient systemd scope"}, want: "enforced, 2 CPUs — via transient systemd scope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := formatSeatBudgetStatus(tc.status); got != tc.want {
				t.Errorf("formatSeatBudgetStatus() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestFormatConfinementStatus pins the confinement row: attested with the
// backend, degraded with the missing layer and the floor, unproven with
// the verdict word attached, none where no backend exists, not reported
// against an older daemon.
func TestFormatConfinementStatus(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		status *afclient.ConfinementStatus
		want   string
	}{
		{name: "daemon does not report it", status: nil, want: "not reported"},
		{name: "no backend", status: &afclient.ConfinementStatus{}, want: "none"},
		{name: "attested", status: &afclient.ConfinementStatus{Backend: "linux-mount-namespace", Attested: true}, want: "attested (linux-mount-namespace)"},
		{
			name:   "attested with floor",
			status: &afclient.ConfinementStatus{Backend: "linux-mount-namespace", Attested: true, Detail: "seat boundary holds at Linux 6.12 or newer"},
			want:   "attested (linux-mount-namespace) — seat boundary holds at Linux 6.12 or newer",
		},
		{
			name:   "degraded",
			status: &afclient.ConfinementStatus{Backend: "linux-mount-namespace", Degraded: "the scope layer is unenforced: Landlock ABI 5 has no signal or abstract-socket scope (ABI 6, Linux 6.12, needed)", Detail: "seat boundary is partial below Linux 6.12"},
			want:   "degraded — the scope layer is unenforced: Landlock ABI 5 has no signal or abstract-socket scope (ABI 6, Linux 6.12, needed) — seat boundary is partial below Linux 6.12",
		},
		{name: "backend without attestation", status: &afclient.ConfinementStatus{Backend: "macos-seatbelt"}, want: "macos-seatbelt (unproven)"},
		{
			name:   "unproven boundary",
			status: &afclient.ConfinementStatus{Backend: "macos-seatbelt", Detail: "seat boundary unproven at Linux 6.12 (Landlock ABI 6) for the full boundary or newer: no passing self-test recorded on this host"},
			want:   "macos-seatbelt — unproven: seat boundary unproven at Linux 6.12 (Landlock ABI 6) for the full boundary or newer: no passing self-test recorded on this host",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := formatConfinementStatus(tc.status); got != tc.want {
				t.Errorf("formatConfinementStatus() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestWriteDaemonStatsTable exercises the stats renderer.
func TestWriteDaemonStatsTable(t *testing.T) {
	t.Parallel()

	r := fixtureStatsResp()
	var buf bytes.Buffer
	if err := writeDaemonStatsTable(&buf, r, "donmai"); err != nil {
		t.Fatalf("writeDaemonStatsTable: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "3 / 8") {
		t.Errorf("stats table missing session count; got:\n%s", out)
	}
}

// ── evict ─────────────────────────────────────────────────────────────────────

func TestDaemonEvictSuccess(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{
		evictResp: &afclient.EvictPoolResponse{
			Evicted:       2,
			Message:       "2 members scheduled for eviction",
			CorrelationID: "corr-abc-123",
		},
	}
	buf, err := newTestHostCmd(mock, []string{
		"evict", "--repo", "github.com/foo/bar", "--older-than", "24h",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "evicted 2") {
		t.Errorf("output missing eviction count; got:\n%s", out)
	}
	if !strings.Contains(out, "corr-abc-123") {
		t.Errorf("output missing correlation ID; got:\n%s", out)
	}
	if mock.evictReq == nil {
		t.Fatal("EvictPool not called")
	}
	if mock.evictReq.RepoURL != "github.com/foo/bar" {
		t.Errorf("repoUrl = %q, want %q", mock.evictReq.RepoURL, "github.com/foo/bar")
	}
	wantSecs := int64(24 * 3600)
	if mock.evictReq.OlderThanSeconds != wantSecs {
		t.Errorf("olderThanSeconds = %d, want %d", mock.evictReq.OlderThanSeconds, wantSecs)
	}
}

func TestDaemonEvictJSONOutput(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{
		evictResp: &afclient.EvictPoolResponse{
			Evicted:       1,
			Message:       "done",
			CorrelationID: "corr-xyz",
		},
	}
	buf, err := newTestHostCmd(mock, []string{
		"evict", "--repo", "github.com/foo/bar", "--older-than", "1h", "--json",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	var resp afclient.EvictPoolResponse
	if err := json.Unmarshal(buf.Bytes(), &resp); err != nil {
		t.Fatalf("output not valid JSON: %v\n%s", err, buf.String())
	}
	if resp.Evicted != 1 {
		t.Errorf("evicted = %d, want 1", resp.Evicted)
	}
}

func TestDaemonEvictMissingRepo(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{}
	_, err := newTestHostCmd(mock, []string{"evict", "--older-than", "1h"})
	if err == nil {
		t.Fatal("expected error when --repo is missing")
	}
	if !strings.Contains(err.Error(), "--repo") {
		t.Errorf("error should mention --repo; got: %v", err)
	}
}

func TestDaemonEvictMissingOlderThan(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{}
	_, err := newTestHostCmd(mock, []string{"evict", "--repo", "github.com/foo/bar"})
	if err == nil {
		t.Fatal("expected error when --older-than is missing")
	}
	if !strings.Contains(err.Error(), "--older-than") {
		t.Errorf("error should mention --older-than; got: %v", err)
	}
}

func TestDaemonEvictNegativeDuration(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{}
	_, err := newTestHostCmd(mock, []string{
		"evict", "--repo", "github.com/foo/bar", "--older-than", "-1h",
	})
	if err == nil {
		t.Fatal("expected error for negative duration")
	}
}

func TestDaemonEvictInvalidDuration(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{}
	_, err := newTestHostCmd(mock, []string{
		"evict", "--repo", "github.com/foo/bar", "--older-than", "notaduration",
	})
	if err == nil {
		t.Fatal("expected error for invalid duration")
	}
}

func TestDaemonEvictError(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{evictErr: fmt.Errorf("pool not available")}
	_, err := newTestHostCmd(mock, []string{
		"evict", "--repo", "github.com/foo/bar", "--older-than", "24h",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "pool not available") {
		t.Errorf("error should mention 'pool not available'; got: %v", err)
	}
}

// ── evict HTTP mock ───────────────────────────────────────────────────────────

func TestDaemonEvictHTTPMock(t *testing.T) {
	t.Parallel()

	fixture := afclient.EvictPoolResponse{
		Evicted:       3,
		Message:       "3 pool members scheduled for eviction",
		CorrelationID: "corr-http-test",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/pool/evict" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fixture)
	}))
	t.Cleanup(srv.Close)

	client := afclient.NewDaemonClientFromURL(srv.URL)
	resp, err := client.EvictPool(afclient.EvictPoolRequest{
		RepoURL:          "github.com/foo/bar",
		OlderThanSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("EvictPool: %v", err)
	}
	if resp.Evicted != fixture.Evicted {
		t.Errorf("evicted = %d, want %d", resp.Evicted, fixture.Evicted)
	}
	if resp.CorrelationID != fixture.CorrelationID {
		t.Errorf("correlationId = %q, want %q", resp.CorrelationID, fixture.CorrelationID)
	}
}

// ── set ───────────────────────────────────────────────────────────────────────

func TestDaemonSetCapacitySuccess(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{
		setCapResp: &afclient.SetCapacityResponse{
			OK:      true,
			Key:     "capacity.poolMaxDiskGb",
			Value:   "50",
			Message: "updated",
		},
	}
	// Use a temp config path to avoid touching real ~/.donmai/daemon.yaml.
	tmpDir := t.TempDir()
	buf, err := newTestHostCmd(mock, []string{
		"set", "capacity.poolMaxDiskGb", "50",
		"--config", tmpDir + "/daemon.yaml",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "capacity.poolMaxDiskGb") {
		t.Errorf("output missing key; got:\n%s", out)
	}
	if mock.setCapKey != "capacity.poolMaxDiskGb" {
		t.Errorf("SetCapacityConfig key = %q, want %q", mock.setCapKey, "capacity.poolMaxDiskGb")
	}
	if mock.setCapValue != "50" {
		t.Errorf("SetCapacityConfig value = %q, want %q", mock.setCapValue, "50")
	}
}

func TestDaemonSetMaxConcurrentSessionsSuccess(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{
		setCapResp: &afclient.SetCapacityResponse{
			OK:      true,
			Key:     "capacity.maxConcurrentSessions",
			Value:   "6",
			Message: "updated",
		},
	}
	tmpDir := t.TempDir()
	buf, err := newTestHostCmd(mock, []string{
		"set", "capacity.maxConcurrentSessions", "6",
		"--config", tmpDir + "/daemon.yaml",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(buf.String(), "capacity.maxConcurrentSessions") {
		t.Errorf("output missing key; got:\n%s", buf.String())
	}
	if mock.setCapKey != "capacity.maxConcurrentSessions" {
		t.Errorf("SetCapacityConfig key = %q, want %q", mock.setCapKey, "capacity.maxConcurrentSessions")
	}
	cfg, readErr := afclient.ReadDaemonYAML(tmpDir + "/daemon.yaml")
	if readErr != nil {
		t.Fatalf("ReadDaemonYAML: %v", readErr)
	}
	if cfg.Capacity.MaxConcurrentSessions != 6 {
		t.Errorf("maxConcurrentSessions = %d, want 6", cfg.Capacity.MaxConcurrentSessions)
	}
}

func TestDaemonSetCapacityJSONOutput(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{
		setCapResp: &afclient.SetCapacityResponse{
			OK:      true,
			Key:     "capacity.poolMaxDiskGb",
			Value:   "100",
			Message: "updated",
		},
	}
	tmpDir := t.TempDir()
	buf, err := newTestHostCmd(mock, []string{
		"set", "capacity.poolMaxDiskGb", "100",
		"--config", tmpDir + "/daemon.yaml",
		"--json",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	var resp afclient.SetCapacityResponse
	if err := json.Unmarshal(buf.Bytes(), &resp); err != nil {
		t.Fatalf("output not valid JSON: %v\n%s", err, buf.String())
	}
	if !resp.OK {
		t.Errorf("OK = false, want true")
	}
}

func TestDaemonSetCapacityUnknownKey(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{}
	_, err := newTestHostCmd(mock, []string{"set", "capacity.unknownField", "42"})
	if err == nil {
		t.Fatal("expected error for unknown key")
	}
	if !strings.Contains(err.Error(), "unknown config key") {
		t.Errorf("error should mention 'unknown config key'; got: %v", err)
	}
}

func TestDaemonSetCapacityNegativeValue(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{}
	_, err := newTestHostCmd(mock, []string{"set", "capacity.poolMaxDiskGb", "-5"})
	if err == nil {
		t.Fatal("expected error for negative value")
	}
}

func TestDaemonSetCapacityNonIntegerValue(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{}
	_, err := newTestHostCmd(mock, []string{"set", "capacity.poolMaxDiskGb", "notanumber"})
	if err == nil {
		t.Fatal("expected error for non-integer value")
	}
}

func TestDaemonSetCapacityDaemonNotReachable(t *testing.T) {
	t.Parallel()

	// When the daemon is not running, SetCapacityConfig returns an error but
	// the command should succeed (YAML was already written).
	mock := &mockDaemon{setCapErr: fmt.Errorf("connection refused")}
	tmpDir := t.TempDir()
	buf, err := newTestHostCmd(mock, []string{
		"set", "capacity.poolMaxDiskGb", "20",
		"--config", tmpDir + "/daemon.yaml",
	})
	if err != nil {
		t.Fatalf("expected success when daemon unreachable; got: %v", err)
	}
	if !strings.Contains(buf.String(), "daemon not reachable") {
		t.Errorf("output should note daemon not reachable; got:\n%s", buf.String())
	}
}

func TestDaemonSetCapacityRejected(t *testing.T) {
	t.Parallel()

	mock := &mockDaemon{
		setCapResp: &afclient.SetCapacityResponse{
			OK:      false,
			Key:     "capacity.poolMaxDiskGb",
			Value:   "999",
			Message: "value exceeds hardware limit",
		},
	}
	tmpDir := t.TempDir()
	_, err := newTestHostCmd(mock, []string{
		"set", "capacity.poolMaxDiskGb", "999",
		"--config", tmpDir + "/daemon.yaml",
	})
	if err == nil {
		t.Fatal("expected error when daemon rejects set")
	}
	if !strings.Contains(err.Error(), "value exceeds hardware limit") {
		t.Errorf("error should mention rejection reason; got: %v", err)
	}
}

// ── set HTTP mock ─────────────────────────────────────────────────────────────

func TestDaemonSetCapacityHTTPMock(t *testing.T) {
	t.Parallel()

	fixture := afclient.SetCapacityResponse{
		OK:      true,
		Key:     "capacity.poolMaxDiskGb",
		Value:   "75",
		Message: "updated and reloaded",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/capacity" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fixture)
	}))
	t.Cleanup(srv.Close)

	client := afclient.NewDaemonClientFromURL(srv.URL)
	resp, err := client.SetCapacityConfig("capacity.poolMaxDiskGb", "75")
	if err != nil {
		t.Fatalf("SetCapacityConfig: %v", err)
	}
	if !resp.OK {
		t.Errorf("OK = false, want true")
	}
	if resp.Key != fixture.Key {
		t.Errorf("key = %q, want %q", resp.Key, fixture.Key)
	}
}

// ── pool stats (detailed) ─────────────────────────────────────────────────────

func TestDaemonStatsPoolPerKeyBreakdown(t *testing.T) {
	t.Parallel()

	resp := fixtureStatsResp()
	resp.Pool = &afclient.WorkareaPoolStats{
		TotalMembers:     4,
		ReadyMembers:     2,
		AcquiredMembers:  1,
		WarmingMembers:   1,
		InvalidMembers:   0,
		TotalDiskUsageMb: 2048,
		Members: []afclient.WorkareaPoolMember{
			{
				ID:           "wk-1",
				Repository:   "github.com/acme/api",
				ToolchainKey: "node-20",
				Status:       afclient.PoolMemberReady,
				DiskUsageMb:  512,
			},
			{
				ID:           "wk-2",
				Repository:   "github.com/acme/api",
				ToolchainKey: "node-20",
				Status:       afclient.PoolMemberAcquired,
				DiskUsageMb:  512,
			},
			{
				ID:           "wk-3",
				Repository:   "github.com/acme/web",
				ToolchainKey: "node-20+java-17",
				Status:       afclient.PoolMemberReady,
				DiskUsageMb:  512,
			},
			{
				ID:           "wk-4",
				Repository:   "github.com/acme/web",
				ToolchainKey: "node-20+java-17",
				Status:       afclient.PoolMemberWarming,
				DiskUsageMb:  512,
			},
		},
	}
	mock := &mockDaemon{statsResp: resp}
	buf, err := newTestHostCmd(mock, []string{"stats", "--pool"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	out := buf.String()

	// Aggregate section.
	if !strings.Contains(out, "Workarea pool:") {
		t.Errorf("missing 'Workarea pool:' header; got:\n%s", out)
	}
	if !strings.Contains(out, "2048") {
		t.Errorf("missing total disk usage; got:\n%s", out)
	}
	// Per-key breakdown.
	if !strings.Contains(out, "By (repo, toolchain):") {
		t.Errorf("missing per-key breakdown header; got:\n%s", out)
	}
	if !strings.Contains(out, "github.com/acme/api") {
		t.Errorf("missing repo github.com/acme/api; got:\n%s", out)
	}
	if !strings.Contains(out, "github.com/acme/web") {
		t.Errorf("missing repo github.com/acme/web; got:\n%s", out)
	}
	if !strings.Contains(out, "node-20+java-17") {
		t.Errorf("missing toolchain key node-20+java-17; got:\n%s", out)
	}
}

func TestWritePoolStatsSectionNoMembers(t *testing.T) {
	t.Parallel()

	p := &afclient.WorkareaPoolStats{
		TotalMembers:     2,
		ReadyMembers:     2,
		TotalDiskUsageMb: 256,
	}
	var buf bytes.Buffer
	if err := writePoolStatsSection(&buf, p); err != nil {
		t.Fatalf("writePoolStatsSection: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "Workarea pool:") {
		t.Errorf("missing header; got:\n%s", out)
	}
	// No members → no per-key table.
	if strings.Contains(out, "By (repo, toolchain):") {
		t.Errorf("unexpected per-key section with no members; got:\n%s", out)
	}
}

// TestGetPoolStatsHTTPMock exercises GetPoolStats via a real HTTP client.
func TestGetPoolStatsHTTPMock(t *testing.T) {
	t.Parallel()

	fixture := afclient.WorkareaPoolStats{
		TotalMembers:     3,
		ReadyMembers:     2,
		AcquiredMembers:  1,
		TotalDiskUsageMb: 768,
		Timestamp:        "2026-04-27T12:00:00Z",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/pool/stats" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fixture)
	}))
	t.Cleanup(srv.Close)

	client := afclient.NewDaemonClientFromURL(srv.URL)
	resp, err := client.GetPoolStats()
	if err != nil {
		t.Fatalf("GetPoolStats: %v", err)
	}
	if resp.TotalMembers != fixture.TotalMembers {
		t.Errorf("totalMembers = %d, want %d", resp.TotalMembers, fixture.TotalMembers)
	}
	if resp.TotalDiskUsageMb != fixture.TotalDiskUsageMb {
		t.Errorf("totalDiskUsageMb = %d, want %d", resp.TotalDiskUsageMb, fixture.TotalDiskUsageMb)
	}
}

// ── daemon.yaml capacity persistence ─────────────────────────────────────────

func TestWriteDaemonYAMLCapacityRoundtrip(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir() + "/daemon.yaml"
	cfg := &afclient.DaemonYAML{
		Capacity: afclient.CapacityConfig{PoolMaxDiskGb: 42},
	}
	if err := afclient.WriteDaemonYAML(tmp, cfg); err != nil {
		t.Fatalf("WriteDaemonYAML: %v", err)
	}
	read, err := afclient.ReadDaemonYAML(tmp)
	if err != nil {
		t.Fatalf("ReadDaemonYAML: %v", err)
	}
	if read.Capacity.PoolMaxDiskGb != 42 {
		t.Errorf("poolMaxDiskGb = %d, want 42", read.Capacity.PoolMaxDiskGb)
	}
}

// TestHostStopHelpStatesTheLimits pins the times the help promises.
func TestHostStopHelpStatesTheLimits(t *testing.T) {
	long := newDaemonStopCmd(nil, "donmai").Long
	for _, want := range []string{"within a minute", "45 seconds", "10 seconds", "SIGKILL", "keep running", "donmai host drain"} {
		if !strings.Contains(strings.Join(strings.Fields(long), " "), want) {
			t.Errorf("host stop help does not say %q:\n%s", want, long)
		}
	}
}

func TestSharedScanSetting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	const original = "capacity: {maxConcurrentScans: 1}\n---\nextra: true\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	mock := &mockDaemon{setCapResp: &afclient.SetCapacityResponse{OK: true}}
	_, err := newTestHostCmd(mock, []string{"set", "--config", path, "capacity.maxConcurrentScans", "2"})
	data, readErr := os.ReadFile(path)
	if err == nil || !strings.Contains(err.Error(), "capacity.maxConcurrentScans in daemon.yaml") || readErr != nil || string(data) != original || mock.setCapKey != "" {
		t.Fatalf("expected file guidance without writes or notification, got %v, read %v, file %q, key %q", err, readErr, data, mock.setCapKey)
	}
}

func TestHostSetPreservesScanLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	for _, value := range []string{"3", "2.5", "0"} {
		line := "maxConcurrentScans: " + value
		if err := os.WriteFile(path, []byte("capacity:\n  "+line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		mock := &mockDaemon{setCapResp: &afclient.SetCapacityResponse{OK: true}}
		if _, err := newTestHostCmd(mock, []string{"set", "--config", path, "capacity.poolMaxDiskGb", "8"}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), line+"\n") || !strings.Contains(string(data), "poolMaxDiskGb: 8") {
			t.Fatalf("expected %s alongside disk limit, got %q (%v)", line, data, err)
		}
	}
}

func TestDaemonStatusScanPresence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, response, table string
	}{
		{"older", "{}", "unavailable"},
		{"running only", `{"maxConcurrentScans":2,"runningScans":0}`, "unavailable"},
		{"waiting only", `{"maxConcurrentScans":2,"waitingScans":0}`, "unavailable"},
		{"idle", `{"maxConcurrentScans":2,"runningScans":0,"waitingScans":0}`, "0 / 2 running, 0 waiting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := &mockDaemon{statusResp: fixtureStatusResp()}
			if err := json.Unmarshal([]byte(tc.response), mock.statusResp); err != nil {
				t.Fatal(err)
			}
			buf, err := newTestHostCmd(mock, []string{"status", "--json"})
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(buf.Bytes(), &fields); err != nil {
				t.Fatal(err)
			}
			var sent map[string]json.RawMessage
			if err := json.Unmarshal([]byte(tc.response), &sent); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"maxConcurrentScans", "runningScans", "waitingScans"} {
				if !bytes.Equal(fields[key], sent[key]) {
					t.Errorf("%s = %s, want %s", key, fields[key], sent[key])
				}
			}
			buf, err = newTestHostCmd(mock, []string{"status"})
			if err != nil || !strings.Contains(buf.String(), tc.table) {
				t.Fatalf("want %q in table, got %s (%v)", tc.table, buf, err)
			}
		})
	}
}

func TestDaemonSetIndirectAliases(t *testing.T) {
	for _, tc := range []struct{ name, seed, changed string }{
		{"nested", "repoKeeper: {maxDiskGb: &disk 7}\ndefaults: &limits {poolMaxDiskGb: *disk}\ncapacity: *limits\n", "repoKeeper"},
		{"shadowed", "defaults: &n 1\nprojects: [{id: &n 4, repository: stub}]\nlimits: &limits {maxConcurrentScans: *n}\ncapacity: *limits\n", ""},
		{"independent", "defaults: &limits {poolMaxDiskGb: 7}\ncapacity: *limits\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			seed := "machine: {id: fixture}\norchestrator: {url: stub}\n" + tc.seed
			if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
				t.Fatal(err)
			}
			before, err := daemon.LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = newTestHostCmd(&mockDaemon{setCapResp: &afclient.SetCapacityResponse{OK: true}}, []string{"set", "--config", path, "repoKeeper.maxDiskGb", "9"})
			if tc.changed != "" {
				data, readErr := os.ReadFile(path)
				if err == nil || !strings.Contains(err.Error(), tc.changed) || !strings.Contains(err.Error(), "please write this entry out") || readErr != nil || string(data) != seed {
					t.Errorf("want refusal naming %s and unchanged file, got %v, unchanged=%t", tc.changed, err, string(data) == seed)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			after, err := daemon.LoadConfig(path)
			if err != nil || after.Capacity != before.Capacity {
				t.Fatalf("daemon capacity changed or reload failed (%v)", err)
			}
			cfg, err := afclient.ReadDaemonYAML(path)
			if err != nil || tc.changed == "" && cfg.RepoKeeper.MaxDiskGb != 9 {
				t.Fatalf("unexpected client readback (%v)", err)
			}
		})
	}
}

func TestHostSetKeepsAuthoredValues(t *testing.T) {
	for _, tc := range []struct{ name, key, enabled, disk, extra string }{
		{"yes", "capacity.maxConcurrentSessions", "yes", "50", ""},
		{"on", "capacity.maxConcurrentSessions", "on", "50", ""},
		{"float", "capacity.maxConcurrentSessions", "true", "50.0", ""},
		{"comments", "repoKeeper.fetchIntervalSeconds", "true", "50", ""},
		{"combined", "repoKeeper.fetchIntervalSeconds", "on", "50.0", ""},
		{"merge", "capacity.maxConcurrentSessions", "true", "50", `defaults: &defaults {cloneStrategy: full, extra: keep}
projects: [{<<: *defaults, id: p, repository: a}]
repositories: [{<<: *defaults, id: r, projectId: p, source: a}]
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			lines := []string{"enabled: " + tc.enabled + " # switch", "maxDiskGb: " + tc.disk + " # limit", "extra: retained # note"}
			seed := "machine: {id: fixture}\norchestrator: {url: stub}\ncapacity: {maxConcurrentSessions: 3}\nrepoKeeper:\n  " + strings.Join(lines, "\n  ") + "\n  fetchIntervalSeconds: 45\n" + tc.extra
			if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
				t.Fatal(err)
			}
			mock := &mockDaemon{setCapResp: &afclient.SetCapacityResponse{OK: true}}
			if _, err := newTestHostCmd(mock, []string{"set", "--config", path, tc.key, "0"}); err != nil {
				t.Fatal(err)
			}
			client, err := afclient.ReadDaemonYAML(path)
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := daemon.LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range lines {
				if !strings.Contains(string(data), line+"\n") {
					t.Errorf("missing %q", line)
				}
			}
			sessions, interval := 0, int64(45)
			if tc.key == "repoKeeper.fetchIntervalSeconds" {
				sessions, interval = 3, 0
			}
			if client.Capacity.MaxConcurrentSessions != sessions || loaded.Capacity.MaxConcurrentSessions != sessions || client.RepoKeeper.FetchIntervalSeconds != interval || loaded.RepoKeeper.FetchIntervalSeconds != interval || !client.RepoKeeper.Enabled || !loaded.RepoKeeper.Enabled || loaded.RepoKeeper.MaxDiskGb != 50 || client.RepoKeeper.MaxDiskGb != 50 {
				t.Errorf("wrong values after set: %s", data)
			}
		})
	}
}
