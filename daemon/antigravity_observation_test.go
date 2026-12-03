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
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/observation"
	"github.com/RenseiAI/donmai/tempown"
)

const antigravityObservationSource = "antigravity_observation.go"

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
// working directory, then prints answer and exits with code; with hang set
// it never answers.
func fakeAntigravity(t *testing.T, answer string, code int, hang bool) (program, record string) {
	t.Helper()
	dir := t.TempDir()
	program = filepath.Join(dir, "bin", "agy")
	record = filepath.Join(dir, "record")
	answerFile := filepath.Join(dir, "answer")
	if err := os.MkdirAll(filepath.Dir(program), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(answerFile, []byte(answer), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n{ pwd; for a in \"$@\"; do printf '%s\\n' \"$a\"; done; } > '" + record + "'\n"
	if hang {
		script += "exec /bin/sleep 600\n"
	}
	script += "cat '" + answerFile + "'\nexit " + strconv.Itoa(code) + "\n"
	if err := os.WriteFile(program, []byte(script), 0o700); err != nil { //nolint:gosec // G306: an executable fixture in t.TempDir().
		t.Fatal(err)
	}
	return program, record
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
			d.observationScan.timeout = 2 * time.Second
			start := time.Now()
			result, err := d.ScanObservations(context.Background(), nil)
			if err != nil {
				t.Fatalf("scan: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 10*time.Second {
				t.Fatalf("scan took %s; its time limit did not cover the slot", elapsed)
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

			// The program ran exactly as the documented usage read, in a
			// directory the daemon owns, outside the home.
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
