package daemon

// Invariants of the daemon's Antigravity slot, mirroring the adapter's own
// compliance tests (provider/harness/antigravity/compliance_test.go): the
// daemon runs the program only through the adapter's documented usage read,
// opens nothing under the program's configuration folder, makes no network
// call of its own, and reports only the observation vocabulary. Every case
// runs a fake program written into the test's temp directory.

import (
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/observation"
	"github.com/RenseiAI/donmai/tempown"
)

const antigravityObservationSource = "antigravity_observation.go"

// antigravityHangGuard bounds waits that end by themselves. It only stops a
// test that hangs: a busy machine can take seconds to start a program.
const antigravityHangGuard = 45 * time.Second

// TestAntigravitySlot_SourceInvariants: the slot's source imports no
// network or process package (the adapter's usage read is its only way to
// run the program), names no provider host and no sign-in material, and
// names no home or program configuration folder.
func TestAntigravitySlot_SourceInvariants(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(antigravityObservationSource)
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	file, err := parser.ParseFile(token.NewFileSet(), antigravityObservationSource, src, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range file.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		if path == "net" || strings.HasPrefix(path, "net/") || strings.HasPrefix(path, "crypto/tls") || path == "os/exec" || path == "syscall" {
			t.Errorf("%s imports %s; the slot runs the program only through the adapter's usage read and calls no provider itself", antigravityObservationSource, path)
		}
	}
	lower := strings.ToLower(src)
	for _, word := range []string{
		"googleapis", "google.com", "cloudcode", "://", "www.",
		"oauth", "token", "keyring", "keychain", "client_secret", "refresh_token",
		"userhomedir", "homedir", ".gemini", "\".antigravity", "/.antigravity", "$home", "getenv(\"home\")",
		"checklogin", "spawn(", "resume(",
	} {
		if strings.Contains(lower, word) {
			t.Errorf("%s contains %q", antigravityObservationSource, word)
		}
	}
	if n := strings.Count(src, ".ReadUsage("); n != 1 {
		t.Errorf("%s calls ReadUsage %d times; the one documented read is the slot's only use of the program", antigravityObservationSource, n)
	}
}

// antigravityHome is a home directory whose program configuration folders
// hold sign-in-like files and cannot be read.
func antigravityHome(t *testing.T) (home, secret string) {
	t.Helper()
	home = t.TempDir()
	secret = "sentinel-sign-in-material"
	for _, folder := range []string{".gemini", ".antigravity"} {
		conf := filepath.Join(home, folder, "antigravity-cli")
		if err := os.MkdirAll(conf, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(conf, "credentials.json"), []byte(secret), 0o600); err != nil {
			t.Fatal(err)
		}
		locked := filepath.Join(home, folder)
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:gosec // G302: restores a t.TempDir() directory so cleanup can remove it.
	}
	return home, secret
}

// fakeAntigravity writes a program named agy that records its arguments and
// working directory, appends its process id to a runs file, then prints
// answer and exits with code; with hang set it never answers. The answer,
// the code and the hang switch are files beside it, so a test can change
// them between reads (setAntigravityAnswer).
func fakeAntigravity(t *testing.T, answer string, code int, hang bool) (program, record string) {
	t.Helper()
	dir := t.TempDir()
	program = filepath.Join(dir, "bin", "agy")
	record = filepath.Join(dir, "record")
	if err := os.MkdirAll(filepath.Dir(program), 0o700); err != nil {
		t.Fatal(err)
	}
	setAntigravityAnswer(t, program, answer, code, hang)
	script := "#!/bin/sh\nd='" + dir + "'\n" +
		"{ pwd; for a in \"$@\"; do printf '%s\\n' \"$a\"; done; } > \"$d/record\"\n" +
		"echo $$ >> \"$d/runs\"\n" +
		"if [ -e \"$d/hang\" ]; then exec /bin/sleep 600; fi\n" +
		"cat \"$d/answer\"\nexit \"$(cat \"$d/code\")\"\n"
	if err := os.WriteFile(program, []byte(script), 0o700); err != nil { //nolint:gosec // G306: an executable fixture in t.TempDir().
		t.Fatal(err)
	}
	return program, record
}

// setAntigravityAnswer changes what the fake program answers next.
func setAntigravityAnswer(t *testing.T, program, answer string, code int, hang bool) {
	t.Helper()
	dir := filepath.Dir(filepath.Dir(program))
	if err := os.WriteFile(filepath.Join(dir, "answer"), []byte(answer), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "code"), []byte(strconv.Itoa(code)), 0o600); err != nil {
		t.Fatal(err)
	}
	hangFile := filepath.Join(dir, "hang")
	if hang {
		if err := os.WriteFile(hangFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	} else if err := os.Remove(hangFile); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

// antigravityRunPIDs lists the process id of every run of the fake program.
func antigravityRunPIDs(t *testing.T, program string) []int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(program)), "runs"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, field := range strings.Fields(string(raw)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	return pids
}

func antigravityDaemon(program string) *Daemon {
	return &Daemon{quota: &quotaState{}, config: &Config{Harness: HarnessConfig{Antigravity: AntigravityHarnessConfig{BinaryPath: program}}}}
}

// antigravityItems returns the report's Antigravity items as JSON objects.
func antigravityItems(t *testing.T, r *ObservationScanResult) []map[string]any {
	t.Helper()
	raw, err := json.Marshal(r.Report)
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, it := range report.Items {
		if attrs, _ := it["attributes"].(map[string]any); attrs["harness"] == agent.UsageHarnessAntigravity {
			out = append(out, it)
		}
	}
	return out
}

// TestAntigravitySlot_ScanWithFakeProgram runs the observations scan against
// a fake program for each answer the contract distinguishes, with a home
// whose program configuration folders cannot be read, and checks the item,
// the program's arguments and working directory, and that nothing of the
// home, the program or the sign-in material reaches the report.
func TestAntigravitySlot_ScanWithFakeProgram(t *testing.T) {
	home, secret := antigravityHome(t)
	t.Setenv("HOME", home)
	signedIn := `{"quota":{"gemini-weekly":{"remaining_fraction":0.6,"reset_in_seconds":86400},"gemini-five-hour":{"remaining_fraction":0.25,"reset_in_seconds":3600}}}`
	for _, tc := range []struct {
		name    string
		answer  string
		code    int
		hang    bool
		absent  bool
		state   observation.ReadinessState
		reasons []string
		windows int
		noItem  bool
	}{
		{name: "signed in", answer: signedIn, state: observation.ReadinessReady, windows: 2},
		{name: "not signed in", answer: `{"error":{"code":-32000,"message":"Authentication required"}}`, code: 1, state: observation.ReadinessUnavailable, reasons: []string{"login_refused"}},
		{name: "unreadable answer", answer: "not a report", state: observation.ReadinessUnknown},
		{name: "hung program", hang: true, state: observation.ReadinessUnknown, reasons: []string{"scan_timeout"}},
		{name: "program absent", absent: true, noItem: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			program, record := fakeAntigravity(t, tc.answer, tc.code, tc.hang)
			if tc.absent {
				program = filepath.Join(filepath.Dir(program), "missing", "agy")
			}
			// The daemon's usage directory is created under the test's own
			// temp directory, so the test can check it is gone afterwards.
			usageRoot := t.TempDir()
			t.Setenv("TMPDIR", usageRoot)
			d := antigravityDaemon(program)
			t.Cleanup(d.stopAntigravityReads)
			var result *ObservationScanResult
			if tc.hang {
				result = antigravityScanHungProgram(t, d, program)
			} else {
				var err error
				if result, err = d.ScanObservations(context.Background(), nil); err != nil {
					t.Fatalf("scan: %v", err)
				}
			}
			items := antigravityItems(t, result)
			raw, _ := json.Marshal(items)
			t.Logf("antigravity items: %s", raw)
			if tc.noItem {
				if len(items) != 0 {
					t.Fatalf("items = %s, want none for a host without the program", raw)
				}
				if _, err := os.Stat(record); err == nil {
					t.Fatal("a program ran on a host without one")
				}
				if runs := antigravityRunPIDs(t, program); len(runs) != 0 {
					t.Fatalf("runs = %v on a host without the program", runs)
				}
				return
			}
			if len(items) != 1 {
				t.Fatalf("items = %s, want one Antigravity login", raw)
			}
			it := items[0]
			readiness, _ := it["readiness"].(map[string]any)
			var reasons []string
			for _, r := range readiness["reasons"].([]any) {
				reasons = append(reasons, r.(string))
			}
			if readiness["state"] != string(tc.state) || !slices.Equal(reasons, tc.reasons) {
				t.Errorf("readiness = %v, want %s %v", readiness, tc.state, tc.reasons)
			}
			attrs, _ := it["attributes"].(map[string]any)
			if attrs["provider"] != observation.ProviderGoogleAntigravity || it["slot"] != observation.DefaultSlot || it["identity"] != string(observation.IdentityHostScoped) {
				t.Errorf("item = %s, want the provider's host-scoped default login", raw)
			}
			windows := 0
			for _, a := range attrs["allowances"].([]any) {
				windows += len(a.(map[string]any)["windows"].([]any))
			}
			if windows != tc.windows {
				t.Errorf("windows = %d, want %d", windows, tc.windows)
			}

			// The scan ran the program once, exactly as the documented
			// usage read, in a directory the daemon owns, outside the home.
			if runs := antigravityRunPIDs(t, program); len(runs) != 1 {
				t.Errorf("runs = %v, want one run per scan", runs)
			}
			got, err := os.ReadFile(record)
			if err != nil {
				t.Fatalf("the program did not run: %v", err)
			}
			lines := strings.Split(strings.TrimSpace(string(got)), "\n")
			if args := lines[1:]; !slices.Equal(args, []string{"-p", "/usage", "--output-format", "json"}) {
				t.Errorf("program arguments = %q, want the usage read only", args)
			}
			cwd := lines[0]
			realHome, _ := filepath.EvalSymlinks(home)
			if strings.HasPrefix(cwd, home) || strings.HasPrefix(cwd, realHome) || !strings.Contains(filepath.Base(cwd), tempown.PrefixAntigravityUsage) {
				t.Errorf("program ran in %q, want a daemon-owned usage directory outside the home", cwd)
			}
			if !tc.hang {
				left, err := filepath.Glob(filepath.Join(usageRoot, tempown.PrefixAntigravityUsage+"*"))
				if err != nil || len(left) != 0 {
					t.Errorf("usage directories %v outlived the read (%v)", left, err)
				}
			}

			// Nothing of the home, the program's location or the sign-in
			// material reaches the report.
			report, _ := json.Marshal(result)
			for _, leak := range []string{home, realHome, program, filepath.Dir(program), cwd, secret, "/usage"} {
				if strings.Contains(string(report), leak) {
					t.Errorf("report carries %q", leak)
				}
			}
		})
	}
}

// TestAntigravitySlot_ProgramRemovedMarksGone: a host whose program is gone
// at the next scan stops reporting the login, so the full scan marks it gone.
func TestAntigravitySlot_ProgramRemovedMarksGone(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	program, _ := fakeAntigravity(t, `{"quota":{"gemini-weekly":{"remaining_fraction":0.5,"reset_in_seconds":600}}}`, 0, false)
	d := antigravityDaemon(program)
	first, err := d.ScanObservations(context.Background(), nil)
	if err != nil || len(antigravityItems(t, first)) != 1 {
		t.Fatalf("first scan = %v, %v; want the signed-in login", first, err)
	}
	if err := os.Remove(program); err != nil {
		t.Fatal(err)
	}
	d.observationScan.lastAt = time.Now().Add(-2 * observationScanMinInterval)
	second, err := d.ScanObservations(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if items := antigravityItems(t, second); len(items) != 0 || !second.Report.Full {
		t.Fatalf("second scan items = %v (full %v), want the login gone from a full report", items, second.Report.Full)
	}
	if snapshot := d.QuotaSnapshot(); len(snapshot) != 0 {
		t.Fatalf("quota snapshot = %+v, want no Antigravity account", snapshot)
	}
}

const (
	antigravitySignedIn  = `{"quota":{"gemini-weekly":{"remaining_fraction":0.6,"reset_in_seconds":86400},"gemini-five-hour":{"remaining_fraction":0.25,"reset_in_seconds":3600}}}`
	antigravityExhausted = `{"quota":{"gemini-five-hour":{"remaining_fraction":0,"reset_in_seconds":3600}}}`
)

// antigravityTrigger is one way the daemon may be asked to read the login.
type antigravityTriggerCase struct {
	name string
	fire func(t *testing.T, d *Daemon)
}

// antigravityLocalMarks is what a local rescan reported about the login.
type antigravityLocalMarks struct{ refused bool }

// antigravityLocalRescanNow posts body to the local control API's scan
// handler, as `host observations --rescan` does.
func antigravityLocalRescanNow(t *testing.T, d *Daemon, body string) antigravityLocalMarks {
	t.Helper()
	return antigravityLocalRescanUnder(context.Background(), t, d, body)
}

// antigravityLocalRescanUnder is antigravityLocalRescanNow for a request that
// ends with ctx.
func antigravityLocalRescanUnder(ctx context.Context, t *testing.T, d *Daemon, body string) antigravityLocalMarks {
	t.Helper()
	d.observationScan.mu.Lock()
	d.observationScan.lastAt = time.Time{}
	d.observationScan.mu.Unlock()
	rec := httptest.NewRecorder()
	(&Server{daemon: d}).handleObservationScan(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/daemon/observations/scan", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("local rescan %s: %d %s", body, rec.Code, rec.Body.String())
	}
	var result struct {
		Marks []struct {
			Refused bool `json:"refused"`
		} `json:"marks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	var out antigravityLocalMarks
	for _, m := range result.Marks {
		out.refused = out.refused || m.Refused
	}
	return out
}

// antigravityScanNow runs a scan now: the local rescan (no retry) when
// local is set, else a control plane's.
func antigravityScanNow(t *testing.T, d *Daemon, local bool) *ObservationScanResult {
	t.Helper()
	ctx := context.Background()
	if local {
		ctx = withLocalRescan(ctx, false)
	}
	d.observationScan.mu.Lock()
	d.observationScan.lastAt = time.Time{}
	d.observationScan.mu.Unlock()
	result, err := d.ScanObservations(ctx, nil)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	return result
}

// antigravityScanHungProgram scans while the fake program hangs, and returns
// the result of a scan that its own time limit ended after the program had
// started. A busy machine can need longer than a short limit to start a
// program; then the next scan gets a longer one. Every limit stays well below
// the adapter's own, so only the scan's limit can end the read in time.
func antigravityScanHungProgram(t *testing.T, d *Daemon, program string) *ObservationScanResult {
	t.Helper()
	for _, limit := range []time.Duration{time.Second, 5 * time.Second, 30 * time.Second} {
		d.observationScan.timeout = limit
		ageAntigravityReads(d)
		start := time.Now()
		result := antigravityScanNow(t, d, false)
		d.antigravityRuns.wg.Wait()
		if elapsed := time.Since(start); elapsed > limit+20*time.Second {
			t.Fatalf("scan and read took %s; the scan's limit of %s did not end the read", elapsed, limit)
		}
		if len(antigravityRunPIDs(t, program)) > 0 {
			return result
		}
	}
	t.Fatal("the program did not start within any scan's time limit")
	return nil
}

// antigravityRetryHungProgram is antigravityRetryRefused for a program that
// hangs: the request ends once the program runs, not after a fixed time, so the
// read always ends without an answer from a program that did start.
func antigravityRetryHungProgram(program string) antigravityTriggerCase {
	runs := filepath.Join(filepath.Dir(filepath.Dir(program)), "runs")
	size := func() int64 {
		info, err := os.Stat(runs)
		if err != nil {
			return 0
		}
		return info.Size()
	}
	return antigravityTriggerCase{antigravityRetryRefused.name, func(t *testing.T, d *Daemon) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		watched := make(chan struct{})
		before := size()
		go func() {
			defer close(watched)
			for size() == before && ctx.Err() == nil {
				time.Sleep(20 * time.Millisecond)
			}
			cancel()
		}()
		antigravityLocalRescanUnder(ctx, t, d, `{"retryRefused":true}`)
		cancel()
		<-watched
	}}
}

var (
	antigravityServerScan = antigravityTriggerCase{"server scan", func(t *testing.T, d *Daemon) {
		antigravityScanNow(t, d, false)
	}}
	antigravityLocalScan = antigravityTriggerCase{"local scan", func(t *testing.T, d *Daemon) {
		antigravityLocalRescanNow(t, d, `{}`)
	}}
	antigravityRetryRefused = antigravityTriggerCase{"local scan with retryRefused", func(t *testing.T, d *Daemon) {
		antigravityLocalRescanNow(t, d, `{"retryRefused":true}`)
	}}
	// A control plane's observations.scan whose params carry retryRefused:
	// the field is not part of the mutation and is ignored.
	antigravityMutationRetry = antigravityTriggerCase{"observations.scan with retryRefused", func(t *testing.T, d *Daemon) {
		t.Helper()
		d.observationScan.mu.Lock()
		d.observationScan.lastAt = time.Time{}
		d.observationScan.mu.Unlock()
		id := "scan-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		d.ApplyObservationMutations(primaryObservationRegistration)(context.Background(), []PendingMutation{
			{ID: id, Op: observationsScanOp, Params: json.RawMessage(`{"retryRefused":true}`)},
		})
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			applied, failures, _ := d.DrainDeferredScanAcksFor(primaryObservationRegistration)
			if len(failures) > 0 {
				t.Fatalf("observations.scan failed: %+v", failures)
			}
			if slices.Contains(applied, id) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("observations.scan did not complete")
	}}
	antigravitySessionStart = antigravityTriggerCase{"session start", func(_ *testing.T, d *Daemon) {
		d.readAntigravityAtSessionStart(SessionEvent{Kind: SessionEventStarted, Spec: SessionSpec{Harness: agent.UsageHarnessAntigravity}})
	}}
	antigravityPoll = antigravityTriggerCase{"poll", func(_ *testing.T, d *Daemon) {
		d.antigravityQuotaProbe()(context.Background(), d.quota)
	}}
)

// fireAntigravity fires a trigger, waits for any read it started, and
// returns how many times the program ran.
func fireAntigravity(t *testing.T, d *Daemon, program string, trigger antigravityTriggerCase) int {
	t.Helper()
	before := len(antigravityRunPIDs(t, program))
	trigger.fire(t, d)
	d.antigravityRuns.wg.Wait()
	return len(antigravityRunPIDs(t, program)) - before
}

// ageAntigravityReads moves the last read past the read gap.
func ageAntigravityReads(d *Daemon) {
	d.quota.mu.Lock()
	d.quota.antigravity.startedAt = time.Now().Add(-2 * antigravityReadGap)
	d.quota.mu.Unlock()
}

// antigravityItem returns the daemon's one Antigravity item now.
func antigravityItem(t *testing.T, d *Daemon) map[string]any {
	t.Helper()
	result, err := d.ObservationsNow()
	if err != nil {
		t.Fatal(err)
	}
	items := antigravityItems(t, result)
	if len(items) != 1 {
		t.Fatalf("antigravity items = %v, want one", items)
	}
	return items[0]
}

// itemReadiness returns an item's readiness state, reasons and window count.
func itemReadiness(it map[string]any) (state string, reasons []string, windows int) {
	readiness, _ := it["readiness"].(map[string]any)
	state, _ = readiness["state"].(string)
	for _, r := range readiness["reasons"].([]any) {
		reasons = append(reasons, r.(string))
	}
	attrs, _ := it["attributes"].(map[string]any)
	for _, a := range attrs["allowances"].([]any) {
		windows += len(a.(map[string]any)["windows"].([]any))
	}
	return state, reasons, windows
}

func readAdapterFixture(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "provider", "harness", "antigravity", "testdata", "usage", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestAntigravitySlot_RefusalHoldsUntilLocalRescan: after the program
// refuses the account (each of the three refusals), no trigger runs it
// again, across a restart too, and the item reports the refusal; only a
// local rescan runs it, once, and clears the refusal.
func TestAntigravitySlot_RefusalHoldsUntilLocalRescan(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	for _, tc := range []struct {
		name, fixture, condition string
	}{
		{"suspended", "suspended-error.json", "suspended"},
		{"verification required", "validation-error.json", "verification_required"},
		{"subscription required", "subscription-error.json", "subscription_required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			program, _ := fakeAntigravity(t, readAdapterFixture(t, tc.fixture), 1, false)
			opts := Options{
				QuotaProbeBinaries:  map[string]string{agent.UsageHarnessAntigravity: program},
				AntigravityStateDir: t.TempDir(),
			}
			d := New(opts)
			t.Cleanup(d.stopAntigravityReads)
			if n := fireAntigravity(t, d, program, antigravityServerScan); n != 1 {
				t.Fatalf("first scan ran the program %d times, want 1", n)
			}
			wantRefused := func(t *testing.T, d *Daemon) {
				t.Helper()
				state, reasons, windows := itemReadiness(antigravityItem(t, d))
				if state != string(observation.ReadinessUnavailable) || !slices.Equal(reasons, []string{"login_refused"}) || windows != 0 {
					t.Errorf("item = %s %v with %d windows, want unavailable [login_refused] with none", state, reasons, windows)
				}
			}
			wantRefused(t, d)
			raw, err := os.ReadFile(filepath.Join(opts.AntigravityStateDir, antigravityRefusalFile))
			if err != nil || !strings.Contains(string(raw), `"condition":"`+tc.condition+`"`) {
				t.Fatalf("persisted refusal = %s (%v), want condition %s", raw, err, tc.condition)
			}
			// Each trigger, past the read gap, runs nothing.
			for _, trigger := range []antigravityTriggerCase{antigravityServerScan, antigravitySessionStart, antigravityPoll} {
				ageAntigravityReads(d)
				if n := fireAntigravity(t, d, program, trigger); n != 0 {
					t.Errorf("%s ran a refused account's program %d times, want 0", trigger.name, n)
				}
			}
			wantRefused(t, d)
			// A restarted daemon keeps the refusal. Moving the restored last
			// start past the gap leaves only the refusal to stop each read.
			restarted := New(opts)
			t.Cleanup(restarted.stopAntigravityReads)
			ageAntigravityReads(restarted)
			for _, trigger := range []antigravityTriggerCase{antigravityServerScan, antigravitySessionStart, antigravityPoll, antigravityLocalScan, antigravityMutationRetry} {
				if n := fireAntigravity(t, restarted, program, trigger); n != 0 {
					t.Errorf("after a restart, %s ran a refused account's program %d times, want 0", trigger.name, n)
				}
			}
			wantRefused(t, restarted)
			if marks := antigravityLocalRescanNow(t, restarted, `{}`); !marks.refused {
				t.Error("a local rescan under a refusal does not mark the login refused")
			}
			// A retry whose read has no verdict leaves the refusal in force;
			// a second retry inside the gap does not run.
			for _, answer := range []struct {
				name  string
				hang  bool
				retry antigravityTriggerCase
			}{{name: "garbage", retry: antigravityRetryRefused}, {name: "hang", hang: true, retry: antigravityRetryHungProgram(program)}} {
				setAntigravityAnswer(t, program, "not a report", 0, answer.hang)
				ageAntigravityReads(restarted)
				if n := fireAntigravity(t, restarted, program, answer.retry); n != 1 {
					t.Fatalf("retry (%s) ran the program %d times, want 1", answer.name, n)
				}
				// A run that must not happen would answer at once, so a failure is
				// quick to report.
				setAntigravityAnswer(t, program, "not a report", 0, false)
				if n := fireAntigravity(t, restarted, program, antigravityRetryRefused); n != 0 {
					t.Errorf("a second retry inside the gap (%s) ran the program %d times, want 0", answer.name, n)
				}
				if _, err := os.Stat(filepath.Join(opts.AntigravityStateDir, antigravityRefusalFile)); err != nil {
					t.Errorf("after a retry with no verdict (%s) the refusal file is gone: %v", answer.name, err)
				}
				wantRefused(t, restarted)
				ageAntigravityReads(restarted)
				if n := fireAntigravity(t, restarted, program, antigravityServerScan); n != 0 {
					t.Errorf("after a retry with no verdict (%s), server scan ran the program %d times, want 0", answer.name, n)
				}
			}
			// A retry that reads signed in clears it.
			setAntigravityAnswer(t, program, antigravitySignedIn, 0, false)
			ageAntigravityReads(restarted)
			if n := fireAntigravity(t, restarted, program, antigravityRetryRefused); n != 1 {
				t.Fatalf("retry ran the program %d times, want 1", n)
			}
			if state, _, windows := itemReadiness(antigravityItem(t, restarted)); state != string(observation.ReadinessReady) || windows != 2 {
				t.Errorf("after the retry item = %s with %d windows, want ready with 2", state, windows)
			}
			if _, err := os.Stat(filepath.Join(opts.AntigravityStateDir, antigravityRefusalFile)); !os.IsNotExist(err) {
				t.Errorf("refusal file after a clearing retry: %v, want gone", err)
			}
		})
	}
}

// TestAntigravitySlot_UnreadableStateFailsClosed: a refusal file that
// cannot be decoded holds a refusal, and a start file that cannot be
// decoded counts as a start at load time.
func TestAntigravitySlot_UnreadableStateFailsClosed(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	for _, file := range []string{antigravityRefusalFile, antigravityStartFile} {
		t.Run(file, func(t *testing.T) {
			program, _ := fakeAntigravity(t, antigravitySignedIn, 0, false)
			opts := Options{
				QuotaProbeBinaries:  map[string]string{agent.UsageHarnessAntigravity: program},
				AntigravityStateDir: t.TempDir(),
			}
			if err := os.WriteFile(filepath.Join(opts.AntigravityStateDir, file), []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
			d := New(opts)
			t.Cleanup(d.stopAntigravityReads)
			for _, trigger := range []antigravityTriggerCase{antigravityServerScan, antigravitySessionStart, antigravityPoll} {
				if n := fireAntigravity(t, d, program, trigger); n != 0 {
					t.Errorf("with an unreadable %s, %s ran the program %d times, want 0", file, trigger.name, n)
				}
			}
			if file == antigravityRefusalFile {
				state, reasons, _ := itemReadiness(antigravityItem(t, d))
				if state != string(observation.ReadinessUnavailable) || !slices.Equal(reasons, []string{"login_refused"}) {
					t.Errorf("with an unreadable refusal file item = %s %v, want unavailable [login_refused]", state, reasons)
				}
			}
		})
	}
}

// TestAntigravitySlot_ReadGapSurvivesRestart: the last program start is
// recorded, so a daemon restarted inside the gap does not run the program.
func TestAntigravitySlot_ReadGapSurvivesRestart(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	program, _ := fakeAntigravity(t, antigravitySignedIn, 0, false)
	opts := Options{
		QuotaProbeBinaries:  map[string]string{agent.UsageHarnessAntigravity: program},
		AntigravityStateDir: t.TempDir(),
	}
	d := New(opts)
	t.Cleanup(d.stopAntigravityReads)
	if n := fireAntigravity(t, d, program, antigravityServerScan); n != 1 {
		t.Fatalf("first scan ran the program %d times, want 1", n)
	}
	restarted := New(opts)
	t.Cleanup(restarted.stopAntigravityReads)
	for _, trigger := range []antigravityTriggerCase{antigravityServerScan, antigravitySessionStart, antigravityPoll} {
		if n := fireAntigravity(t, restarted, program, trigger); n != 0 {
			t.Errorf("restarted inside the gap, %s ran the program %d times, want 0", trigger.name, n)
		}
	}
}

// TestAntigravitySlot_LatestReadWins: a read with no verdict after a
// signed-in read reports unknown with no windows, never the earlier ready.
func TestAntigravitySlot_LatestReadWins(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	program, _ := fakeAntigravity(t, antigravitySignedIn, 0, false)
	d := antigravityDaemon(program)
	t.Cleanup(d.stopAntigravityReads)
	fireAntigravity(t, d, program, antigravityServerScan)
	if state, _, windows := itemReadiness(antigravityItem(t, d)); state != string(observation.ReadinessReady) || windows != 2 {
		t.Fatalf("first read = %s with %d windows, want ready with 2", state, windows)
	}
	setAntigravityAnswer(t, program, "not a report", 0, false)
	ageAntigravityReads(d)
	if n := fireAntigravity(t, d, program, antigravityServerScan); n != 1 {
		t.Fatalf("second scan ran the program %d times, want 1", n)
	}
	state, reasons, windows := itemReadiness(antigravityItem(t, d))
	if state != string(observation.ReadinessUnknown) || len(reasons) != 0 || windows != 0 {
		t.Errorf("after a read with no verdict item = %s %v with %d windows, want unknown with none", state, reasons, windows)
	}
	if snapshot := d.QuotaSnapshot(); len(snapshot) != 0 {
		t.Errorf("quota snapshot = %+v, want no windows from an earlier read", snapshot)
	}
}

// TestAntigravitySlot_ReadGapAndTriggers: one run per scan; inside the read
// gap no trigger but the local rescan runs the program, and nothing runs
// on a heartbeat or for another harness's session start.
func TestAntigravitySlot_ReadGapAndTriggers(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	program, _ := fakeAntigravity(t, antigravitySignedIn, 0, false)
	d := antigravityDaemon(program)
	t.Cleanup(d.stopAntigravityReads)
	other := antigravityTriggerCase{"another harness's session start", func(_ *testing.T, d *Daemon) {
		d.readAntigravityAtSessionStart(SessionEvent{Kind: SessionEventStarted, Spec: SessionSpec{Harness: agent.UsageHarnessClaude}})
	}}
	heartbeat := antigravityTriggerCase{"heartbeat", func(_ *testing.T, d *Daemon) {
		_ = d.ObservationReport()
		_ = d.QuotaSnapshot()
	}}
	for _, step := range []struct {
		trigger antigravityTriggerCase
		want    int
	}{
		{heartbeat, 0},
		{other, 0},
		{antigravityServerScan, 1},
		{antigravityServerScan, 0},
		{antigravitySessionStart, 0},
		{antigravityPoll, 0},
		{heartbeat, 0},
		{antigravityLocalScan, 1},
	} {
		if n := fireAntigravity(t, d, program, step.trigger); n != step.want {
			t.Errorf("%s ran the program %d times, want %d", step.trigger.name, n, step.want)
		}
	}
	ageAntigravityReads(d)
	if n := fireAntigravity(t, d, program, antigravitySessionStart); n != 1 {
		t.Errorf("session start past the gap ran the program %d times, want 1", n)
	}
}

// TestAntigravitySlot_DisabledItemNeverRuns: daemon.yaml disabling the item
// stops every read, the local rescan included; pushed policy stops reads
// only when every registration the daemon holds is governed and none
// enables the item. One tenant's policy never stops another tenant's read,
// and a registration never governed passes through.
func TestAntigravitySlot_DisabledItemNeverRuns(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	key := observationSlotKey{observation.KindSubscriptionLogin, observation.DefaultSlot, agent.UsageHarnessAntigravity}
	enables := map[observationSlotKey]observationPolicyItem{key: {Kind: key.kind, Slot: key.slot, Harness: key.harness, Enabled: true}}
	disables := map[observationSlotKey]observationPolicyItem{key: {Kind: key.kind, Slot: key.slot, Harness: key.harness}}
	omits := map[observationSlotKey]observationPolicyItem{}
	registered := func(d *Daemon) { d.workerID = "worker-a" }
	tenantB := func(d *Daemon, policy map[observationSlotKey]observationPolicyItem) {
		d.ApplyObservationMutations("tenant-b")
		if policy != nil {
			d.setObservationPolicy("tenant-b", policy)
		}
	}
	yamlDisables := func(d *Daemon) {
		d.config.Observations = &ObservationsConfig{Items: []LocalObservationItem{{Kind: key.kind, Slot: key.slot, Harness: key.harness, Disabled: true}}}
	}
	// A readable item runs twice: the server scan once, session start and
	// poll fall inside the read gap, and the local rescan reads again.
	for _, tc := range []struct {
		name  string
		setup func(d *Daemon)
		runs  int
	}{
		{name: "no registration", runs: 2, setup: func(*Daemon) {}},
		{name: "daemon.yaml disables it", setup: yamlDisables},
		{name: "A enables, daemon.yaml disables it", setup: func(d *Daemon) {
			registered(d)
			d.setObservationPolicy(primaryObservationRegistration, enables)
			yamlDisables(d)
		}},
		{name: "A omits it", setup: func(d *Daemon) {
			registered(d)
			d.setObservationPolicy(primaryObservationRegistration, omits)
		}},
		{name: "A disables it", setup: func(d *Daemon) {
			registered(d)
			d.setObservationPolicy(primaryObservationRegistration, disables)
		}},
		{name: "A enables it", runs: 2, setup: func(d *Daemon) {
			registered(d)
			d.setObservationPolicy(primaryObservationRegistration, enables)
		}},
		{name: "A enables, B omits", runs: 2, setup: func(d *Daemon) {
			registered(d)
			d.setObservationPolicy(primaryObservationRegistration, enables)
			tenantB(d, omits)
		}},
		{name: "A omits, B omits", setup: func(d *Daemon) {
			registered(d)
			d.setObservationPolicy(primaryObservationRegistration, omits)
			tenantB(d, omits)
		}},
		{name: "A never governed, B omits", runs: 2, setup: func(d *Daemon) {
			registered(d)
			tenantB(d, omits)
		}},
		// B is held only because an embedder wired it; it was never
		// governed, so it passes through.
		{name: "A omits, B wired and never governed", runs: 2, setup: func(d *Daemon) {
			registered(d)
			d.setObservationPolicy(primaryObservationRegistration, omits)
			tenantB(d, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			program, _ := fakeAntigravity(t, antigravitySignedIn, 0, false)
			d := antigravityDaemon(program)
			t.Cleanup(d.stopAntigravityReads)
			tc.setup(d)
			total := 0
			for _, trigger := range []antigravityTriggerCase{antigravityServerScan, antigravitySessionStart, antigravityPoll, antigravityLocalScan} {
				total += fireAntigravity(t, d, program, trigger)
			}
			if total != tc.runs {
				t.Errorf("the program ran %d times, want %d", total, tc.runs)
			}
			if tc.runs == 0 {
				if state, _, _ := itemReadiness(antigravityItem(t, d)); state != string(observation.ReadinessUnknown) {
					t.Errorf("disabled item = %s, want unknown from what is known", state)
				}
			}
		})
	}
}

// TestAntigravitySlot_NoReadAfterStop: once the daemon stopped, no trigger
// starts a read.
func TestAntigravitySlot_NoReadAfterStop(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	program, _ := fakeAntigravity(t, antigravitySignedIn, 0, false)
	d := New(Options{QuotaProbeBinaries: map[string]string{agent.UsageHarnessAntigravity: program}})
	stopCtx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	_ = d.Stop(stopCtx)
	for _, trigger := range []antigravityTriggerCase{antigravitySessionStart, antigravityServerScan, antigravityLocalScan, antigravityPoll} {
		if n := fireAntigravity(t, d, program, trigger); n != 0 {
			t.Errorf("after the daemon's stop, %s ran the program %d times, want 0", trigger.name, n)
		}
	}
}

// TestAntigravitySlot_PeriodicReadWaitsOneInterval: the poller reads
// nothing when it starts; its first read is one interval later.
func TestAntigravitySlot_PeriodicReadWaitsOneInterval(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	program, _ := fakeAntigravity(t, antigravitySignedIn, 0, false)
	d := antigravityDaemon(program)
	t.Cleanup(d.stopAntigravityReads)
	// Three seconds is below the floor the configuration enforces; the
	// interval source is replaced so the test need not wait five minutes.
	poller := newQuotaPoller(d.quota, d.quotaProbes())
	const interval = 3 * time.Second
	poller.antigravityInterval = func() time.Duration { return interval }
	started := time.Now()
	poller.Start()
	t.Cleanup(poller.Stop)
	deadline := time.Now().Add(antigravityHangGuard)
	for len(antigravityRunPIDs(t, program)) == 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if runs := antigravityRunPIDs(t, program); len(runs) != 1 {
		t.Fatalf("runs %v, want the first periodic read one interval after start", runs)
	}
	// The daemon's own record of the read's start, so a slow machine cannot
	// make an early read look late or a timely one look early.
	d.quota.mu.Lock()
	readAt := d.quota.antigravity.startedAt
	d.quota.mu.Unlock()
	if waited := readAt.Sub(started); waited < interval {
		t.Fatalf("the first periodic read started %s after the poller, want at least %s", waited, interval)
	}
}

// processGone waits until pid no longer runs. The wait is a hang guard that
// ends before the adapter's own limit could kill the program instead.
func processGone(pid int) bool {
	deadline := time.Now().Add(testlimit.Hang)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// TestAntigravitySlot_HungProgramHoldsOnlyItsSlot: a hung program times
// out only the Antigravity item, the Claude, Codex and Muse items are
// unchanged, and the scan deadline kills the program and removes its
// usage directory.
func TestAntigravitySlot_HungProgramHoldsOnlyItsSlot(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	usageRoot := t.TempDir()
	t.Setenv("TMPDIR", usageRoot)
	program, _ := fakeAntigravity(t, "", 0, true)
	d := antigravityDaemon(program)
	t.Cleanup(d.stopAntigravityReads)
	checked := time.Now().UTC().Format(time.RFC3339)
	window := []agent.UsageWindow{{ID: "primary", Kind: agent.UsageWindowSession, UsedPercent: 5}}
	d.quota.noteCodexProbe("acct-codex", "pro", agent.MakeUsageLimits(checked, window), time.Now())
	d.quota.noteClaudeProbe("acct-claude", agent.MakeUsageLimits(checked, window), time.Now())
	d.quota.noteMuseProbe("muse", agent.MakeUsageLimits(checked, window), time.Now())
	noop := func(context.Context, *quotaState) {}
	d.observationScan.probes = map[string]quotaProbeFunc{
		agent.UsageHarnessCodex: noop, agent.UsageHarnessClaude: noop, agent.UsageHarnessMuse: noop,
	}
	others := func(r *ObservationScanResult) map[string]string {
		raw, _ := json.Marshal(r.Report)
		var report struct {
			Items []json.RawMessage `json:"items"`
		}
		_ = json.Unmarshal(raw, &report)
		out := map[string]string{}
		for _, it := range report.Items {
			var probe struct {
				Attributes struct {
					Harness string `json:"harness"`
				} `json:"attributes"`
			}
			_ = json.Unmarshal(it, &probe)
			if probe.Attributes.Harness != agent.UsageHarnessAntigravity {
				out[probe.Attributes.Harness] = string(it)
			}
		}
		return out
	}
	before, err := d.ObservationsNow()
	if err != nil {
		t.Fatal(err)
	}
	result := antigravityScanHungProgram(t, d, program)
	if got, want := others(result), others(before); len(want) != 3 || !reflect.DeepEqual(got, want) {
		t.Errorf("other harnesses' items after the scan = %v, want unchanged %v", got, want)
	}
	items := antigravityItems(t, result)
	if len(items) != 1 {
		t.Fatalf("antigravity items = %v, want one", items)
	}
	if state, reasons, _ := itemReadiness(items[0]); state != string(observation.ReadinessUnknown) || !slices.Equal(reasons, []string{"scan_timeout"}) {
		t.Errorf("hung item = %s %v, want unknown [scan_timeout]", state, reasons)
	}
	pids := antigravityRunPIDs(t, program)
	if len(pids) != 1 {
		t.Fatalf("runs = %v, want one", pids)
	}
	if !processGone(pids[0]) {
		t.Errorf("the hung program (pid %d) still runs after the scan deadline", pids[0])
	}
	d.antigravityRuns.wg.Wait()
	if left, _ := filepath.Glob(filepath.Join(usageRoot, tempown.PrefixAntigravityUsage+"*")); len(left) != 0 {
		t.Errorf("usage directories %v outlived the read", left)
	}
}

// TestAntigravitySlot_SessionStartReadEndsWithTheDaemon: a session-start
// read of a hung program is the one read: scans join it. It ends when the
// daemon stops: the program is killed and its usage directory removed.
func TestAntigravitySlot_SessionStartReadEndsWithTheDaemon(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	usageRoot := t.TempDir()
	t.Setenv("TMPDIR", usageRoot)
	program, _ := fakeAntigravity(t, "", 0, true)
	d := antigravityDaemon(program)
	antigravitySessionStart.fire(t, d)
	deadline := time.Now().Add(antigravityHangGuard)
	for len(antigravityRunPIDs(t, program)) == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	pids := antigravityRunPIDs(t, program)
	if len(pids) != 1 {
		t.Fatalf("runs = %v, want the session-start read", pids)
	}
	// A scan, the local rescan included, joins the read in flight: one
	// program at a time. The program runs already, so a short limit only ends
	// the scans.
	d.observationScan.timeout = 500 * time.Millisecond
	antigravityScanNow(t, d, false)
	antigravityScanNow(t, d, true)
	if runs := antigravityRunPIDs(t, program); len(runs) != 1 {
		t.Errorf("runs = %v while a read was in flight, want the one read", runs)
	}
	d.stopAntigravityReads()
	if !processGone(pids[0]) {
		t.Errorf("the program (pid %d) outlived the daemon's stop", pids[0])
	}
	if left, _ := filepath.Glob(filepath.Join(usageRoot, tempown.PrefixAntigravityUsage+"*")); len(left) != 0 {
		t.Errorf("usage directories %v outlived the daemon's stop", left)
	}
}

// TestAntigravitySlot_QuotaSnapshotAndClaimLanes: a signed-in reading puts
// the login in the quota snapshot and the served claim lanes, and an
// exhausted window refuses Antigravity host-session work at claim.
func TestAntigravitySlot_QuotaSnapshotAndClaimLanes(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	program, _ := fakeAntigravity(t, antigravityExhausted, 0, false)
	d := antigravityDaemon(program)
	t.Cleanup(d.stopAntigravityReads)
	fireAntigravity(t, d, program, antigravityServerScan)
	snapshot := d.QuotaSnapshot()
	if len(snapshot) != 1 || snapshot[0].Provider != agent.UsageHarnessAntigravity || snapshot[0].ID != "" {
		t.Fatalf("quota snapshot = %+v, want the host-scoped Antigravity account", snapshot)
	}
	if lanes := quotaServedClaimLanesForSnapshot(snapshot, nil, nil); !slices.Contains(lanes.harnesses, agent.UsageHarnessAntigravity) {
		t.Errorf("served claim lanes = %v, want antigravity", lanes.harnesses)
	}
	if err := decideQuotaClaimAdmission(snapshot, string(agent.AuthHostSession), agent.UsageHarnessAntigravity, time.Now()); err == nil {
		t.Error("an exhausted Antigravity window admitted host-session work")
	}
}

// TestSubscriptionLoginReport_AntigravityWindowFallback: only a window id
// the encoder refuses drops the Antigravity windows; any other encoding
// error stays an error.
func TestSubscriptionLoginReport_AntigravityWindowFallback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		window  agent.UsageWindow
		wantErr bool
	}{
		{name: "bucket name not a slug", window: agent.UsageWindow{ID: "Gemini Weekly", Kind: agent.UsageWindowWeekly, UsedPercent: 5}},
		{name: "window kind refused", window: agent.UsageWindow{ID: "gemini-weekly", Kind: "fortnightly", UsedPercent: 5}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			account := agent.UsageAccount{
				Provider:  agent.UsageHarnessAntigravity,
				Limits:    agent.MakeUsageLimits(observationNow.UTC().Format(time.RFC3339), []agent.UsageWindow{tc.window}),
				AuthCheck: &agent.UsageAuthCheck{OK: true, CheckedAt: observationNow.UTC().Format(time.RFC3339)},
			}
			report, err := subscriptionLoginReport([]quotaSlot{{accounts: []agent.UsageAccount{account}, antigravity: true}}, observationNow)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("report = %+v, want the encoding error", report)
				}
				return
			}
			if err != nil || report == nil || len(report.Items) != 1 {
				t.Fatalf("report = %+v, %v; want the item without windows", report, err)
			}
		})
	}
}

// TestAntigravitySlot_FutureStartCountsAsNow: a recorded start later than
// the load time (the clock was ahead) counts as a start at load time, and a
// start later than a claim (the clock stepped back) counts as one then, so
// a retry is possible one gap later, not a day later.
func TestAntigravitySlot_FutureStartCountsAsNow(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	program, _ := fakeAntigravity(t, antigravitySignedIn, 0, false)
	opts := Options{
		QuotaProbeBinaries:  map[string]string{agent.UsageHarnessAntigravity: program},
		AntigravityStateDir: t.TempDir(),
	}
	ahead := time.Now().Add(24 * time.Hour)
	if err := writeAntigravityState(opts.AntigravityStateDir, antigravityStartFile, antigravityStart{Version: 1, StartedAt: ahead.UTC().Format(time.RFC3339Nano)}); err != nil {
		t.Fatal(err)
	}
	if err := writeAntigravityState(opts.AntigravityStateDir, antigravityRefusalFile, antigravityRefusal{Version: 1, Condition: "suspended", RefusedAt: time.Now().UTC().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	loadedAt := time.Now()
	d := New(opts)
	t.Cleanup(d.stopAntigravityReads)
	d.quota.mu.Lock()
	restored := d.quota.antigravity.startedAt
	d.quota.mu.Unlock()
	if restored.Before(loadedAt) || restored.After(time.Now()) {
		t.Errorf("restored start = %s, want the load time", restored)
	}
	if !d.quota.claimAntigravityStart(loadedAt.Add(antigravityReadGap+time.Second), antigravityRetryRefusedTrigger) {
		t.Error("a retry one gap after load did not start: the day-ahead start was not counted as the load time")
	}

	// The clock steps back while the daemon runs.
	q := &quotaState{}
	now := time.Now()
	q.setAntigravityStarted(now.Add(24 * time.Hour))
	if q.claimAntigravityStart(now, antigravityScanTrigger) {
		t.Error("a scan started inside the gap of a start counted as now")
	}
	if !q.claimAntigravityStart(now.Add(antigravityReadGap+time.Second), antigravityScanTrigger) {
		t.Error("a scan one gap after the clock stepped back did not start")
	}
}

// TestAntigravitySlot_RefusedMarksOnlyTheAntigravityLogin: while the
// Antigravity account is refused, the Codex, Claude and Muse marks are not.
func TestAntigravitySlot_RefusedMarksOnlyTheAntigravityLogin(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	program, _ := fakeAntigravity(t, readAdapterFixture(t, "suspended-error.json"), 1, false)
	d := antigravityDaemon(program)
	t.Cleanup(d.stopAntigravityReads)
	checked := time.Now().UTC().Format(time.RFC3339)
	window := []agent.UsageWindow{{ID: "primary", Kind: agent.UsageWindowSession, UsedPercent: 5}}
	d.quota.noteCodexProbe("acct-codex", "pro", agent.MakeUsageLimits(checked, window), time.Now())
	d.quota.noteClaudeProbe("acct-claude", agent.MakeUsageLimits(checked, window), time.Now())
	d.quota.noteMuseProbe("muse", agent.MakeUsageLimits(checked, window), time.Now())
	fireAntigravity(t, d, program, antigravityServerScan)
	result, err := d.ObservationsNow()
	if err != nil {
		t.Fatal(err)
	}
	harnessOf := map[observation.Ref]string{}
	for _, it := range result.Report.Items {
		harnessOf[it.Ref()] = observationHarness(it)
	}
	got := map[string]bool{}
	for _, m := range result.Marks {
		got[harnessOf[m.Ref]] = m.Refused
	}
	want := map[string]bool{
		agent.UsageHarnessCodex: false, agent.UsageHarnessClaude: false, agent.UsageHarnessMuse: false,
		agent.UsageHarnessAntigravity: true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("refused marks by harness = %v, want %v", got, want)
	}
}

// TestAntigravitySlot_CommandDataGroupsTwoPools verifies the daemon projects
// the command.data.groups report as readiness "ready" with two distinct quota
// pool allowances ("gemini" and "3p") and four windows total, without summing
// pools or emitting epoch reset times.
func TestAntigravitySlot_CommandDataGroupsTwoPools(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	base := readAdapterFixture(t, "command-data-groups.json")
	now := time.Now().UTC().Truncate(time.Second)
	wantWeeklyReset := now.Add(5 * 24 * time.Hour).Format(time.RFC3339)
	wantFiveHourReset := now.Add(45 * time.Minute).Format(time.RFC3339)
	answer := strings.ReplaceAll(base, "2026-12-09T19:03:43Z", wantWeeklyReset)
	answer = strings.ReplaceAll(answer, "2026-12-04T15:32:52Z", wantFiveHourReset)
	warningAnswer := "Gemini 3.6 Flash (High) is no longer available. Using Gemini 4 Neon (High).\n" + answer

	for _, tc := range []struct {
		name   string
		answer string
	}{
		{name: "clean json", answer: answer},
		{name: "leading deprecation warning", answer: warningAnswer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			program, _ := fakeAntigravity(t, tc.answer, 0, false)
			d := antigravityDaemon(program)
			t.Cleanup(d.stopAntigravityReads)
			result, err := d.ScanObservations(context.Background(), nil)
			if err != nil {
				t.Fatalf("scan: %v", err)
			}
			rawReport, err := json.Marshal(result.Report)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(rawReport), "1970") {
				t.Fatalf("report leaked epoch reset time: %s", rawReport)
			}
			items := antigravityItems(t, result)
			if len(items) != 1 {
				t.Fatalf("items = %v, want one Antigravity login", items)
			}
			it := items[0]
			state, reasons, totalWindows := itemReadiness(it)
			if state != string(observation.ReadinessReady) || len(reasons) != 0 || totalWindows != 4 {
				t.Fatalf("readiness = %s %v windows = %d, want ready [] with 4 windows (report: %s)", state, reasons, totalWindows, rawReport)
			}
			attrs, _ := it["attributes"].(map[string]any)
			billing, _ := attrs["billing"].(map[string]any)
			if billing["mode"] != observation.BillingAllowance {
				t.Errorf("billing.mode = %v, want %s", billing["mode"], observation.BillingAllowance)
			}
			allowances, _ := attrs["allowances"].([]any)
			if len(allowances) != 2 {
				t.Fatalf("allowances = %v, want 2 separate pools (gemini and 3p)", allowances)
			}
			byPool := map[string]map[string]map[string]any{}
			for _, rawA := range allowances {
				a := rawA.(map[string]any)
				id := a["id"].(string)
				wins := map[string]map[string]any{}
				for _, rawW := range a["windows"].([]any) {
					w := rawW.(map[string]any)
					wins[w["id"].(string)] = w
				}
				byPool[id] = wins
			}
			gemini, ok := byPool["gemini"]
			if !ok || len(gemini) != 2 {
				t.Fatalf("gemini pool = %v, want 2 windows", gemini)
			}
			if gw := gemini["gemini-weekly"]; gw == nil || math.Abs(gw["used"].(float64)-(1-0.5986483693122864)*100) > 1e-6 || gw["resetsAt"] != wantWeeklyReset {
				t.Errorf("gemini-weekly = %v, want ~40.14%% used resetting at %s", gw, wantWeeklyReset)
			}
			if g5 := gemini["gemini-5h"]; g5 == nil || math.Abs(g5["used"].(float64)-(1-0.8090718984603882)*100) > 1e-6 || g5["resetsAt"] != wantFiveHourReset {
				t.Errorf("gemini-5h = %v, want ~19.09%% used resetting at %s", g5, wantFiveHourReset)
			}
			thirdParty, ok := byPool["3p"]
			if !ok || len(thirdParty) != 2 {
				t.Fatalf("3p pool = %v, want 2 windows", thirdParty)
			}
			for _, id := range []string{"3p-weekly", "3p-5h"} {
				w := thirdParty[id]
				if w == nil || w["used"].(float64) != 0 {
					t.Errorf("%s = %v, want 0%% used", id, w)
				}
				if _, hasReset := w["resetsAt"]; hasReset {
					t.Errorf("%s has resetsAt = %v, want omitted for epoch reset_time", id, w["resetsAt"])
				}
			}
		})
	}
}
