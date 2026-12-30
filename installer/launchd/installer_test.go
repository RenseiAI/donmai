package launchd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/installer/servicepriority"
)

// fakeRunner records calls and returns canned responses. Without one, no job is
// loaded: `launchctl print` fails as it does for an unknown label.
type fakeRunner struct {
	responses map[string]struct {
		out []byte
		err error
	}
	calls []string
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{responses: map[string]struct {
		out []byte
		err error
	}{}}
}

func (f *fakeRunner) set(key string, out string, err error) {
	f.responses[key] = struct {
		out []byte
		err error
	}{[]byte(out), err}
}

func (f *fakeRunner) Run(name string, args ...string) ([]byte, error) {
	key := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, key)
	if r, ok := f.responses[key]; ok {
		return r.out, r.err
	}
	if len(args) > 0 && args[0] == "print" {
		return []byte("Could not find service"), errors.New("exit status 113")
	}
	return nil, nil
}

func TestGeneratePlist_RegistersHostRunNotSeparateDaemonBinary(t *testing.T) {
	out, err := GeneratePlist("/usr/local/bin/af", "/tmp/o.log", "/tmp/e.log")
	if err != nil {
		t.Fatalf("GeneratePlist: %v", err)
	}

	// Locked decision: ProgramArguments must register a subcommand of the
	// host binary itself (NOT a separate daemon binary, NOT the legacy
	// `start` subcommand). The noun moved from `daemon run` to `host run`
	// when `daemon` became a deprecated alias of `host`.
	if !strings.Contains(out, "<string>/usr/local/bin/af</string>") {
		t.Errorf("expected host binary path in ProgramArguments, got:\n%s", out)
	}
	if !strings.Contains(out, "<string>host</string>") || !strings.Contains(out, "<string>run</string>") {
		t.Errorf("expected `host run` subcommand in ProgramArguments, got:\n%s", out)
	}
	if strings.Contains(out, "<string>start</string>") {
		t.Errorf("plist must NOT register the legacy `start` subcommand, got:\n%s", out)
	}
	if strings.Contains(out, "rensei-daemon") {
		t.Errorf("plist must NOT register the legacy rensei-daemon binary, got:\n%s", out)
	}
}

func TestGeneratePlist_EncodesKeyBehaviours(t *testing.T) {
	out, err := GeneratePlist("/opt/af", "/var/log/o.log", "/var/log/e.log")
	if err != nil {
		t.Fatalf("GeneratePlist: %v", err)
	}

	for _, want := range []string{
		"<key>Label</key>",
		"<string>" + LaunchdLabel + "</string>",
		"<key>RunAtLoad</key>",
		"<key>KeepAlive</key>",
		"<key>ThrottleInterval</key>",
		"<integer>30</integer>",
		"<key>StandardOutPath</key>",
		"<string>/var/log/o.log</string>",
		"<key>StandardErrorPath</key>",
		"<string>/var/log/e.log</string>",
		"<key>EnvironmentVariables</key>",
		"<key>HOME</key>",
		"<key>PATH</key>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected plist to contain %q", want)
		}
	}
}

// TestGeneratePlist_GoldenVariants pins the rendered plist per process-priority
// mode. The goldens carry a {{HOME}} placeholder that the test substitutes with
// the temp HOME it renders under, so no developer path is committed.
func TestGeneratePlist_GoldenVariants(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cases := []struct {
		name     string
		priority servicepriority.Mode
		golden   string
	}{
		{name: "unset reads as default", priority: "", golden: "testdata/default.plist.golden"},
		{name: "default", priority: servicepriority.Default, golden: "testdata/default.plist.golden"},
		{name: "interactive", priority: servicepriority.Interactive, golden: "testdata/interactive.plist.golden"},
		{name: "background", priority: servicepriority.Background, golden: "testdata/background.plist.golden"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := GeneratePlistWithOptions("/usr/local/bin/af", "/tmp/o.log", "/tmp/e.log", InstallOptions{ProcessPriority: tc.priority})
			if err != nil {
				t.Fatalf("GeneratePlistWithOptions: %v", err)
			}
			raw, err := os.ReadFile(tc.golden)
			if err != nil {
				t.Fatalf("read golden %s: %v", tc.golden, err)
			}
			want := strings.ReplaceAll(string(raw), "{{HOME}}", escapeXML(home))
			if got != want {
				t.Errorf("plist mismatch for %s\n--- got ---\n%s\n--- want ---\n%s", tc.name, got, want)
			}
		})
	}
}

// TestGeneratePlist_ProcessPriorityKeepsHostBinaryFirst pins the property that
// makes the launchd-native background mechanism preferable to a wrapper
// command: ProgramArguments is identical in every mode, so consumers that read
// ProgramArguments[0] as the host binary keep working.
func TestGeneratePlist_ProcessPriorityKeepsHostBinaryFirst(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	argsRe := regexp.MustCompile(`(?s)<key>ProgramArguments</key>\s*<array>(.*?)</array>`)
	var want string
	for _, mode := range servicepriority.Modes() {
		out, err := GeneratePlistWithOptions("/usr/local/bin/af", "/tmp/o.log", "/tmp/e.log", InstallOptions{ProcessPriority: mode})
		if err != nil {
			t.Fatalf("%s: GeneratePlistWithOptions: %v", mode, err)
		}
		m := argsRe.FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("%s: no ProgramArguments in plist:\n%s", mode, out)
		}
		if !strings.HasPrefix(strings.TrimSpace(m[1]), "<string>/usr/local/bin/af</string>") {
			t.Errorf("%s: ProgramArguments[0] is not the host binary:\n%s", mode, m[1])
		}
		if want == "" {
			want = m[1]
		} else if m[1] != want {
			t.Errorf("%s: ProgramArguments differ from the first mode:\n%s\nvs\n%s", mode, m[1], want)
		}
	}
}

func TestGeneratePlist_ProcessPriorityKeysPerMode(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	lowIOKeys := []string{"<key>LowPriorityIO</key>", "<key>LowPriorityBackgroundIO</key>"}
	for _, tc := range []struct {
		priority        servicepriority.Mode
		wantProcessType string // empty means no ProcessType key
		wantLowIO       bool
	}{
		{priority: ""},
		{priority: servicepriority.Default},
		{priority: servicepriority.Interactive, wantProcessType: "Interactive"},
		{priority: servicepriority.Background, wantProcessType: "Background", wantLowIO: true},
	} {
		out, err := GeneratePlistWithOptions("/usr/local/bin/af", "/tmp/o.log", "/tmp/e.log", InstallOptions{ProcessPriority: tc.priority})
		if err != nil {
			t.Fatalf("%q: GeneratePlistWithOptions: %v", tc.priority, err)
		}
		for _, key := range lowIOKeys {
			if got := strings.Contains(out, key); got != tc.wantLowIO {
				t.Errorf("mode %q: contains %s = %v, want %v", tc.priority, key, got, tc.wantLowIO)
			}
		}
		if got, want := strings.Contains(out, "<key>ProcessType</key>"), tc.wantProcessType != ""; got != want {
			t.Errorf("mode %q: contains ProcessType = %v, want %v", tc.priority, got, want)
		}
		if pair := "<key>ProcessType</key>\n  <string>" + tc.wantProcessType + "</string>"; tc.wantProcessType != "" && !strings.Contains(out, pair) {
			t.Errorf("mode %q: ProcessType value is not %s", tc.priority, tc.wantProcessType)
		}
	}
}

func TestGeneratePlist_RejectsUnknownProcessPriority(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, mode := range []servicepriority.Mode{"utility", "faster"} {
		if _, err := GeneratePlistWithOptions("/usr/local/bin/af", "/tmp/o.log", "/tmp/e.log", InstallOptions{ProcessPriority: mode}); err == nil {
			t.Errorf("mode %q: expected an error", mode)
		}
	}
}

func TestInstall_WritesBackgroundProcessPriority(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	plistPath := filepath.Join(tmp, "test.plist")

	if _, err := Install(InstallOptions{
		HostBinPath:     "/usr/local/bin/af",
		ProcessPriority: servicepriority.Background,
		PlistPath:       plistPath,
		LogPath:         filepath.Join(tmp, "o.log"),
		ErrorLogPath:    filepath.Join(tmp, "e.log"),
		SkipLaunchctl:   true,
	}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	content, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	for _, want := range []string{"<key>ProcessType</key>", "<string>Background</string>", "<key>LowPriorityIO</key>"} {
		if !strings.Contains(string(content), want) {
			t.Errorf("installed plist missing %q:\n%s", want, content)
		}
	}
}

// TestGeneratePlist_KeepAliveOnlyOnFailure pins the SuccessfulExit=false
// shape of the KeepAlive dict. The May-2026 incident saw the boolean form
// (`<key>KeepAlive</key><true/>`) respawn the daemon within 30s of every
// `rensei host stop`, because launchd treats the boolean true as "always
// restart on exit". The dict form below restarts only on a non-zero exit
// (crash recovery preserved) while leaving operator-initiated stops to
// stick. Asserts the dict markup specifically so a regression to the
// boolean form is caught by the test, not by an angry operator.
func TestGeneratePlist_KeepAliveOnlyOnFailure(t *testing.T) {
	out, err := GeneratePlist("/opt/af", "/tmp/o.log", "/tmp/e.log")
	if err != nil {
		t.Fatalf("GeneratePlist: %v", err)
	}

	// The KeepAlive value must be a dict carrying SuccessfulExit=false plus
	// the explicit Crashed=true crash-respawn half (durability keys), not
	// the bare <true/> boolean form. We match the rendered substring
	// including whitespace between the open tag and the dict body so a
	// future refactor that splits these across lines still passes.
	keepAliveDictRe := regexp.MustCompile(
		`<key>KeepAlive</key>\s*<dict>\s*<key>SuccessfulExit</key>\s*<false/>\s*<key>Crashed</key>\s*<true/>\s*</dict>`,
	)
	if !keepAliveDictRe.MatchString(out) {
		t.Errorf("expected KeepAlive dict with SuccessfulExit=false and Crashed=true, got:\n%s", out)
	}

	// Belt-and-suspenders: the bare boolean form (`<key>KeepAlive</key>\s*<true/>`)
	// must not be present anywhere in the plist.
	keepAliveTrueRe := regexp.MustCompile(`<key>KeepAlive</key>\s*<true/>`)
	if keepAliveTrueRe.MatchString(out) {
		t.Errorf("regressed to boolean KeepAlive=true (respawns on clean stop):\n%s", out)
	}
}

// TestGeneratePlist_DurabilityKeys pins the four durability keys that stop
// launchd from killing hosted sessions with the daemon job. Each row is a
// rendered-fragment guard: ExitTimeOut must cover the daemon's stop (or
// launchd SIGKILLs the daemon before it has ended its sessions),
// AbandonProcessGroup orphans session
// children instead of killing them with the job, KeepAlive/Crashed makes
// crash respawn explicit, and LegacyTimers keeps heartbeat/token-refresh
// timers from being coalesced-deferred on battery.
func TestGeneratePlist_DurabilityKeys(t *testing.T) {
	out, err := GeneratePlist("/opt/af", "/tmp/o.log", "/tmp/e.log")
	if err != nil {
		t.Fatalf("GeneratePlist: %v", err)
	}

	tests := []struct {
		name string
		re   string
	}{
		{"ExitTimeOut", `<key>ExitTimeOut</key>\s*<integer>` + strconv.Itoa(ExitTimeOutSeconds) + `</integer>`},
		{"AbandonProcessGroup true", `<key>AbandonProcessGroup</key>\s*<true/>`},
		{"KeepAlive Crashed true", `<key>Crashed</key>\s*<true/>`},
		{"LegacyTimers true", `<key>LegacyTimers</key>\s*<true/>`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !regexp.MustCompile(tt.re).MatchString(out) {
				t.Errorf("plist missing durability fragment %q, got:\n%s", tt.re, out)
			}
		})
	}
}

func TestGeneratePlist_EscapesXMLSpecials(t *testing.T) {
	out, err := GeneratePlist("/usr/local/bin/af<weird>&path", "/tmp/o.log", "/tmp/e.log")
	if err != nil {
		t.Fatalf("GeneratePlist: %v", err)
	}
	if !strings.Contains(out, "&lt;weird&gt;&amp;path") {
		t.Errorf("expected XML-special characters to be escaped in plist")
	}
}

func TestGeneratePlist_RequiresHostBinPath(t *testing.T) {
	if _, err := GeneratePlist("", "/tmp/o.log", "/tmp/e.log"); err == nil {
		t.Errorf("expected error when hostBinPath is empty")
	}
}

func TestInstall_WritesPlistToTempPath(t *testing.T) {
	tmp := t.TempDir()
	plistPath := filepath.Join(tmp, "test.plist")
	logPath := filepath.Join(tmp, "logs", "daemon.log")
	errLogPath := filepath.Join(tmp, "logs", "daemon-error.log")

	fr := newFakeRunner()
	res, err := Install(InstallOptions{
		HostBinPath:  "/usr/local/bin/af",
		PlistPath:    plistPath,
		LogPath:      logPath,
		ErrorLogPath: errLogPath,
		Runner:       fr,
	})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if res.PlistPath != plistPath {
		t.Errorf("expected plist path %s, got %s", plistPath, res.PlistPath)
	}
	if res.HostBinPath != "/usr/local/bin/af" {
		t.Errorf("expected host bin /usr/local/bin/af, got %s", res.HostBinPath)
	}
	if !res.Loaded {
		t.Errorf("expected Loaded=true after successful bootstrap")
	}

	content, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	if !strings.Contains(string(content), "<string>/usr/local/bin/af</string>") {
		t.Errorf("plist must contain host binary path; got:\n%s", content)
	}

	// launchctl bootstrap should have been called.
	joined := strings.Join(fr.calls, "\n")
	if !strings.Contains(joined, "launchctl bootstrap") {
		t.Errorf("expected launchctl bootstrap call, got: %v", fr.calls)
	}
}

func TestInstall_SkipLaunchctl(t *testing.T) {
	tmp := t.TempDir()
	plistPath := filepath.Join(tmp, "test.plist")

	fr := newFakeRunner()
	res, err := Install(InstallOptions{
		HostBinPath:   "/usr/local/bin/af",
		PlistPath:     plistPath,
		LogPath:       filepath.Join(tmp, "o.log"),
		ErrorLogPath:  filepath.Join(tmp, "e.log"),
		SkipLaunchctl: true,
		Runner:        fr,
	})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if res.Loaded {
		t.Errorf("expected Loaded=false when SkipLaunchctl=true")
	}
	if len(fr.calls) != 0 {
		t.Errorf("expected no launchctl calls, got %v", fr.calls)
	}
}

// TestInstall_AlreadyLoadedNotError pins that a job which another caller loaded
// meanwhile counts as success, but only when launchd lists it.
func TestInstall_AlreadyLoadedNotError(t *testing.T) {
	const already = "service already bootstrapped: dev.donmai.daemon"
	l := &stubLaunchd{refusals: []string{already}, otherCaller: true}
	if res, _, err := l.install(t, "test.plist"); err != nil || !res.Loaded {
		t.Errorf("another caller loaded the job: Install() = (%+v, %v), want success", res, err)
	}
	l = &stubLaunchd{refusals: []string{already}}
	if res, _, err := l.install(t, "test.plist"); err == nil || res.Loaded {
		t.Errorf("nothing is loaded: Install() = (%+v, %v), want an error", res, err)
	}
}

func TestInstall_PropagatesBootstrapError(t *testing.T) {
	tmp := t.TempDir()
	plistPath := filepath.Join(tmp, "test.plist")

	fr := newFakeRunner()
	fr.set("launchctl bootstrap gui/"+itoa(os.Getuid())+" "+plistPath,
		"some other failure",
		errors.New("exit status 1"))

	if _, err := Install(InstallOptions{
		HostBinPath:  "/usr/local/bin/af",
		PlistPath:    plistPath,
		LogPath:      filepath.Join(tmp, "o.log"),
		ErrorLogPath: filepath.Join(tmp, "e.log"),
		Runner:       fr,
	}); err == nil {
		t.Errorf("expected error when bootstrap fails for non-already reasons")
	}
}

// stubLaunchd is a CommandRunner that behaves like launchd while a job stops:
// bootout by label returns at once, bootout by path blocks until the old
// process has ended, the old job stays listed until then, and bootstrap is
// refused as long as it is listed. Its clock moves when the installer sleeps
// and while a call blocks.
type stubLaunchd struct {
	clock       time.Duration
	loaded      bool          // the old job is registered at the start
	stopsAfter  time.Duration // how long it takes to stop after bootout
	never       bool          // the old job never stops, and bootout by path gives up
	otherPath   bool          // only bootout by path finds the old job
	noBlock     bool          // bootout by path returns at once too
	exitLimit   string        // the exit timeout line of launchctl print
	refusals    []string      // bootstrap output for successive refusals once it is gone
	otherCaller bool          // a refusal comes from a job that another caller loaded
	intruders   int           // how often another caller loads its job once the label is free

	stopping   bool
	stopAt     time.Duration
	newLoaded  bool
	jobs       int // jobs that others have loaded; the process of the next is 100 more
	bootstraps int
	waits      []time.Duration
	waitedAt   time.Duration // when OnUnloadWait was called
}

func (l *stubLaunchd) listed() bool {
	if l.stopping && !l.never && l.clock >= l.stopAt {
		l.loaded, l.stopping = false, false
		if l.intruders > 0 {
			l.intruders--
			l.jobs++
			l.loaded = true
		}
	}
	return l.loaded
}

func (l *stubLaunchd) Run(_ string, args ...string) ([]byte, error) {
	switch args[0] {
	case "bootout":
		byPath := len(args) == 3
		if !l.listed() || (l.otherPath && !byPath) {
			return []byte("Boot-out failed: 3: No such process"), errors.New("exit status 3")
		}
		if !l.stopping {
			l.stopping, l.stopAt = true, l.clock+l.stopsAfter
		}
		if byPath && !l.never && !l.noBlock {
			l.clock = max(l.clock, l.stopAt)
		}
		return nil, nil
	case "print":
		if l.listed() || l.newLoaded {
			return fmt.Appendf(nil, "gui/501/x = {\n\tstate = running\n%s\tpid = %d\n}\n", l.exitLimit, 100*(l.jobs+1)), nil
		}
		return []byte("Could not find service"), errors.New("exit status 113")
	case "bootstrap":
		l.bootstraps++
		if l.listed() {
			return []byte("Bootstrap failed: 5: Input/output error"), errors.New("exit status 5")
		}
		if len(l.refusals) > 0 {
			out := l.refusals[0]
			l.refusals = l.refusals[1:]
			l.newLoaded = l.otherCaller
			return []byte(out), errors.New("exit status 5")
		}
		l.newLoaded = true
		return nil, nil
	}
	return nil, errors.New("unexpected launchctl call")
}

func (l *stubLaunchd) install(t *testing.T, plistName string) (InstallResult, string, error) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	plistPath := filepath.Join(tmp, plistName)
	epoch := time.Unix(0, 0)
	res, err := Install(InstallOptions{
		HostBinPath:  "/usr/local/bin/af",
		PlistPath:    plistPath,
		LogPath:      filepath.Join(tmp, "o.log"),
		ErrorLogPath: filepath.Join(tmp, "e.log"),
		Runner:       l,
		OnUnloadWait: func(limit time.Duration) { l.waits, l.waitedAt = append(l.waits, limit), l.clock },
		now:          func() time.Time { return epoch.Add(l.clock) },
		sleep:        func(d time.Duration) { l.clock += d },
	})
	return res, plistPath, err
}

// TestInstall_WaitsForTheOldJobToStop pins that install says at once that it
// waits, with the limit launchd reports, and loads the new job only after
// launchd has dropped the old one.
func TestInstall_WaitsForTheOldJobToStop(t *testing.T) {
	const sixty = "\texit timeout = 60\n"
	for _, tc := range []struct {
		name      string
		launchd   stubLaunchd
		wantWaits []time.Duration
	}{
		{name: "nothing loaded"},
		{name: "stops at once", launchd: stubLaunchd{loaded: true, exitLimit: sixty}},
		{name: "stops after 15 seconds", launchd: stubLaunchd{loaded: true, stopsAfter: 15 * time.Second, exitLimit: sixty}, wantWaits: []time.Duration{time.Minute}},
		{name: "is killed at the exit timeout", launchd: stubLaunchd{loaded: true, noBlock: true, stopsAfter: time.Minute + time.Second, exitLimit: sixty}, wantWaits: []time.Duration{time.Minute}},
		{name: "launchd reports no exit timeout", launchd: stubLaunchd{loaded: true, stopsAfter: 2 * time.Minute}, wantWaits: []time.Duration{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &tc.launchd
			res, _, err := l.install(t, "test.plist")
			if err != nil {
				t.Fatalf("Install: %v", err)
			}
			if !res.Loaded || !l.newLoaded {
				t.Errorf("Loaded = %v, job registered = %v, want both", res.Loaded, l.newLoaded)
			}
			if l.bootstraps != 1 {
				t.Errorf("bootstrap ran %d times, want 1, after the old job was gone", l.bootstraps)
			}
			if l.clock < l.stopsAfter || l.clock > l.stopsAfter+unloadPollInterval {
				t.Errorf("waited %s for a job that stops after %s", l.clock, l.stopsAfter)
			}
			if !slices.Equal(l.waits, tc.wantWaits) || l.waitedAt != 0 {
				t.Errorf("OnUnloadWait calls = %v at %s, want %v at once", l.waits, l.waitedAt, tc.wantWaits)
			}
		})
	}
}

// TestInstall_UnloadsAJobTheLabelFormCannot pins that install does not wait for
// a job that bootout by label failed to stop, but goes on to the path form.
func TestInstall_UnloadsAJobTheLabelFormCannot(t *testing.T) {
	l := &stubLaunchd{loaded: true, otherPath: true, stopsAfter: time.Second}
	res, _, err := l.install(t, "test.plist")
	if err != nil || !res.Loaded {
		t.Fatalf("Install() = (%+v, %v), want a loaded service", res, err)
	}
	if l.clock > 2*time.Second {
		t.Errorf("install took %s for a job that stops within a second of the path form", l.clock)
	}
}

// TestInstall_RetriesOnAsyncTeardownRace pins the retry for a launchd that has
// stopped listing the old job but still refuses the new one for a moment.
func TestInstall_RetriesOnAsyncTeardownRace(t *testing.T) {
	l := &stubLaunchd{loaded: true, refusals: []string{"Bootstrap failed: 5: Input/output error"}}
	res, _, err := l.install(t, "test.plist")
	if err != nil {
		t.Fatalf("Install must retry on exit 5; got: %v", err)
	}
	if !res.Loaded || l.bootstraps != 2 {
		t.Errorf("Loaded = %v after %d bootstrap calls, want true after 2", res.Loaded, l.bootstraps)
	}
}

// TestInstall_WithOtherCallers pins that a job which another caller loads during
// the reload is not taken for the old one. The reload replaces it, without
// waiting for it to go by itself, and when it is refused again because of yet
// another one, the service is loaded all the same.
func TestInstall_WithOtherCallers(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		intruders, wantBootstraps int
		noBlock                   bool
	}{
		{"one", 1, 1, false},
		{"one that bootout by path does not wait for", 1, 1, true},
		{"two", 2, 2, false},
		{"three", 3, 2, false},
		{"always another", 1000, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &stubLaunchd{loaded: true, stopsAfter: time.Second, noBlock: tc.noBlock, intruders: tc.intruders, exitLimit: "\texit timeout = 60\n"}
			res, _, err := l.install(t, "test.plist")
			if err != nil || !res.Loaded || !(l.listed() || l.newLoaded) {
				t.Errorf("Install() = (%+v, %v), want a loaded service", res, err)
			}
			if l.bootstraps != tc.wantBootstraps {
				t.Errorf("bootstrap ran %d times, want %d", l.bootstraps, tc.wantBootstraps)
			}
			if l.clock > 10*time.Second {
				t.Errorf("waited %s for jobs that stop within a second", l.clock)
			}
		})
	}
}

// TestInstall_SaysWhenTheServiceIsNotLoaded pins the failure report: it says
// that the service is not loaded and prints the command that loads it.
func TestInstall_SaysWhenTheServiceIsNotLoaded(t *testing.T) {
	const refused = "Bootstrap failed: 5: Input/output error"
	const inProgress = "Operation already in progress"
	for _, tc := range []struct {
		name           string
		launchd        *stubLaunchd
		wantBootstraps int
		wantStopping   bool
	}{
		{name: "launchd keeps refusing", launchd: &stubLaunchd{refusals: []string{refused, refused}}, wantBootstraps: 2},
		{name: "an operation stays in progress", launchd: &stubLaunchd{refusals: []string{inProgress, inProgress}}, wantBootstraps: 2},
		{name: "an operation stays in progress, with a code", launchd: &stubLaunchd{refusals: []string{"Bootstrap failed: 37: Operation already in progress", "Bootstrap failed: 37: Operation already in progress"}}, wantBootstraps: 2},
		{name: "an operation is in progress after a refusal", launchd: &stubLaunchd{refusals: []string{refused, inProgress}}, wantBootstraps: 2},
		{name: "a permanent failure is not retried", launchd: &stubLaunchd{refusals: []string{"Bootstrap failed: 125"}}, wantBootstraps: 1},
		{name: "a permanent failure next to another caller's job", launchd: &stubLaunchd{refusals: []string{"Bootstrap failed: 125"}, otherCaller: true}, wantBootstraps: 1},
		{name: "the old job outlives the exit timeout", launchd: &stubLaunchd{loaded: true, never: true, exitLimit: "\texit timeout = 60\n"}, wantBootstraps: 2, wantStopping: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, plistPath, err := tc.launchd.install(t, "it's a test.plist")
			if err == nil || res.Loaded {
				t.Fatalf("Install() = (%+v, %v), want an error and Loaded=false", res, err)
			}
			command := "launchctl bootstrap gui/" + itoa(os.Getuid()) + " '" + strings.ReplaceAll(plistPath, "'", `'\''`) + "'"
			for _, want := range []string{"the service " + LaunchdLabel + " is not loaded", "try again", command} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error is missing %q:\n%v", want, err)
				}
			}
			if got := strings.Contains(err.Error(), "the previous daemon is still stopping"); got != tc.wantStopping {
				t.Errorf("error names the previous daemon = %v, want %v:\n%v", got, tc.wantStopping, err)
			}
			if tc.launchd.bootstraps != tc.wantBootstraps {
				t.Errorf("bootstrap ran %d times, want %d", tc.launchd.bootstraps, tc.wantBootstraps)
			}
			if limit := time.Minute + unloadKillMargin + 2*unloadPollInterval; tc.launchd.clock > limit {
				t.Errorf("waited %s, want at most %s", tc.launchd.clock, limit)
			}
			if _, err := os.Stat(plistPath); err != nil {
				t.Errorf("the plist must stay for the printed command: %v", err)
			}
		})
	}
}

// TestInstall_AlreadyLoadedWhileStoppingIsNotSuccess pins that "already loaded"
// counts as success only when the old job is gone. Before that it means the job
// that is about to end.
func TestInstall_AlreadyLoadedWhileStoppingIsNotSuccess(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	plistPath := filepath.Join(tmp, "test.plist")
	domain := "gui/" + itoa(os.Getuid())
	fr := newFakeRunner()
	fr.set("launchctl print "+domain+"/"+LaunchdLabel, "state = running", nil)
	fr.set("launchctl bootstrap "+domain+" "+plistPath, "service already bootstrapped", errors.New("exit status 17"))
	clock := time.Unix(0, 0)
	res, err := Install(InstallOptions{
		HostBinPath: "/usr/local/bin/af", PlistPath: plistPath,
		LogPath: filepath.Join(tmp, "o.log"), ErrorLogPath: filepath.Join(tmp, "e.log"),
		Runner: fr,
		now:    func() time.Time { return clock },
		sleep:  func(d time.Duration) { clock = clock.Add(d) },
	})
	if err == nil || res.Loaded || !strings.Contains(err.Error(), "is not loaded") {
		t.Fatalf("Install() = (%+v, %v), want a not-loaded error", res, err)
	}
}

func TestUninstall_RemovesPlist(t *testing.T) {
	tmp := t.TempDir()
	plistPath := filepath.Join(tmp, "test.plist")
	if err := os.WriteFile(plistPath, []byte("<plist/>"), 0o600); err != nil {
		t.Fatalf("seed plist: %v", err)
	}

	fr := newFakeRunner()
	removed, err := Uninstall(UninstallOptions{
		PlistPath: plistPath,
		Runner:    fr,
	})
	if err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if !removed {
		t.Errorf("expected removed=true")
	}
	if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
		t.Errorf("expected plist removed; stat err=%v", err)
	}
	if !strings.Contains(strings.Join(fr.calls, "\n"), "launchctl bootout") {
		t.Errorf("expected launchctl bootout call, got %v", fr.calls)
	}
}

func TestUninstall_PlistNotPresent(t *testing.T) {
	tmp := t.TempDir()
	plistPath := filepath.Join(tmp, "missing.plist")

	removed, err := Uninstall(UninstallOptions{PlistPath: plistPath, SkipLaunchctl: true})
	if err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if removed {
		t.Errorf("expected removed=false on missing plist")
	}
}

func TestDoctor_PlistMissing(t *testing.T) {
	tmp := t.TempDir()
	plistPath := filepath.Join(tmp, "missing.plist")

	res, err := Doctor(DoctorOptions{
		PlistPath:     plistPath,
		LaunchctlList: func() (string, error) { return "", nil },
	})
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if res.Healthy {
		t.Errorf("expected Healthy=false when plist missing")
	}
	if got := findCheck(res, "plist-exists"); got == nil || got.Passed {
		t.Errorf("expected plist-exists check failed")
	}
}

func TestDoctor_AllChecksPass(t *testing.T) {
	tmp := t.TempDir()
	plistPath := filepath.Join(tmp, "test.plist")
	if err := os.WriteFile(plistPath, []byte("<plist/>"), 0o600); err != nil {
		t.Fatalf("seed plist: %v", err)
	}

	res, err := Doctor(DoctorOptions{
		PlistPath: plistPath,
		LaunchctlList: func() (string, error) {
			return `{
	"PID" = 12345;
	"Label" = "` + LaunchdLabel + `";
}`, nil
		},
	})
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if !res.Healthy {
		t.Errorf("expected Healthy=true; checks=%+v", res.Checks)
	}
	for _, c := range res.Checks {
		if !c.Passed {
			t.Errorf("expected check %q to pass; detail=%s", c.Name, c.Detail)
		}
	}
}

func TestDoctor_LoadedButNotRunning(t *testing.T) {
	tmp := t.TempDir()
	plistPath := filepath.Join(tmp, "test.plist")
	if err := os.WriteFile(plistPath, []byte("<plist/>"), 0o600); err != nil {
		t.Fatalf("seed plist: %v", err)
	}

	res, err := Doctor(DoctorOptions{
		PlistPath: plistPath,
		LaunchctlList: func() (string, error) {
			return `{
	"PID" = 0;
	"Label" = "` + LaunchdLabel + `";
}`, nil
		},
	})
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if res.Healthy {
		t.Errorf("expected Healthy=false when PID=0")
	}
	if got := findCheck(res, "daemon-running"); got == nil || got.Passed {
		t.Errorf("expected daemon-running check failed")
	}
}

func TestResolveHostBinPath_ExplicitOverride(t *testing.T) {
	got, err := ResolveHostBinPath("/explicit/af")
	if err != nil {
		t.Fatalf("ResolveHostBinPath: %v", err)
	}
	if got != "/explicit/af" {
		t.Errorf("expected explicit path, got %s", got)
	}
}

// TestGeneratePlist_PathIncludesUserLocalBin asserts the v0.5.1 fix:
// the plist's EnvironmentVariables.PATH must prepend ~/.local/bin so
// user-local installs of provider CLIs like `claude` are visible to
// the daemon.
func TestGeneratePlist_PathIncludesUserLocalBin(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	out, err := GeneratePlist("/usr/local/bin/af", "/tmp/o.log", "/tmp/e.log")
	if err != nil {
		t.Fatalf("GeneratePlist: %v", err)
	}

	wantSegment := filepath.Join(tmp, ".local", "bin")
	if !strings.Contains(out, wantSegment) {
		t.Errorf("plist PATH missing %q\n--- plist ---\n%s", wantSegment, out)
	}
	// Order matters: ~/.local/bin must come first so a user-scope
	// install wins over a stale system-scope copy.
	pathLineIdx := strings.Index(out, "<key>PATH</key>")
	if pathLineIdx < 0 {
		t.Fatalf("plist missing <key>PATH</key>\n%s", out)
	}
	rest := out[pathLineIdx:]
	stringStart := strings.Index(rest, "<string>")
	stringEnd := strings.Index(rest, "</string>")
	if stringStart < 0 || stringEnd < 0 || stringStart >= stringEnd {
		t.Fatalf("plist PATH value missing or malformed:\n%s", rest[:200])
	}
	pathVal := rest[stringStart+len("<string>") : stringEnd]
	parts := strings.Split(pathVal, ":")
	if len(parts) == 0 || parts[0] != wantSegment {
		t.Errorf("first PATH segment = %q, want %q (full=%q)", parts[0], wantSegment, pathVal)
	}
}

func TestPlistPath_HomeDependence(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	got, err := PlistPath()
	if err != nil {
		t.Fatalf("PlistPath: %v", err)
	}
	want := filepath.Join(tmp, "Library", "LaunchAgents", LaunchdLabel+".plist")
	if got != want {
		t.Errorf("expected %s, got %s", want, got)
	}
}

// ── helpers ─────────────────────────────────────────────────────────────────

func findCheck(res DoctorResult, name string) *DoctorCheck {
	for i := range res.Checks {
		if res.Checks[i].Name == name {
			return &res.Checks[i]
		}
	}
	return nil
}

// itoa is a small local helper to avoid importing strconv in tests just for
// formatting Getuid().
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := false
	if i < 0 {
		neg = true
		i = -i
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}
