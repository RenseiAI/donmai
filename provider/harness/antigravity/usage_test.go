package antigravity

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

// The headless stub: what the program does when started as `agy -p ...`.
// It writes what it saw to stubReportEnv, prints the file named by
// stubUsageOutEnv and exits with the status in stubUsageExitEnv. With the
// script flag "usage-hang" it never exits; with "usage-orphan" it first
// starts a child of its own, writes the child's pid to stubChildPIDEnv,
// and never exits.
const (
	stubUsageOutEnv  = "ACPSTUB_USAGE_OUT"
	stubUsageExitEnv = "ACPSTUB_USAGE_EXIT"
	stubChildPIDEnv  = "ACPSTUB_CHILD_PID"
)

// readTime is the clock every usage fixture is read at.
var readTime = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

type headlessReport struct {
	Argv0   string   `json:"argv0"`
	Argv    []string `json:"argv"`
	Cwd     string   `json:"cwd"`
	EnvKeys []string `json:"envKeys"`
}

func runStubHeadless(script string) int {
	cwd, _ := os.Getwd()
	r := headlessReport{Argv0: os.Args[0], Argv: os.Args[1:], Cwd: cwd}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		r.EnvKeys = append(r.EnvKeys, k)
	}
	sort.Strings(r.EnvKeys)
	if path := os.Getenv(stubReportEnv); path != "" {
		b, _ := json.Marshal(r)
		_ = os.WriteFile(path, b, 0o600) //nolint:gosec // G703: the test names the report path.
	}
	if strings.Contains(script, "usage-orphan") {
		child := exec.Command("/bin/sleep", "300")
		if child.Start() == nil {
			_ = os.WriteFile(os.Getenv(stubChildPIDEnv), []byte(strconv.Itoa(child.Process.Pid)), 0o600) //nolint:gosec // G703: the test names the file.
		}
		time.Sleep(time.Hour)
	}
	if strings.Contains(script, "usage-hang") {
		time.Sleep(time.Hour)
	}
	if path := os.Getenv(stubUsageOutEnv); path != "" {
		b, _ := os.ReadFile(path) //nolint:gosec // G304: a fixture the test names.
		_, _ = os.Stdout.Write(b)
	}
	code, _ := strconv.Atoi(os.Getenv(stubUsageExitEnv))
	return code
}

// usageFixture is a provider whose inherited environment drives the
// headless stub, as a session's environment drives the protocol stub.
type usageFixture struct {
	*fixture
	runs string
	home string
	env  []string
}

func newUsageFixture(t *testing.T, script, out string, exit int, mutate func(*Options)) *usageFixture {
	t.Helper()
	u := &usageFixture{runs: filepath.Join(t.TempDir(), "runs"), home: t.TempDir()}
	u.env = append(withoutKey(withoutKey(os.Environ(), "HOME"), "GEMINI_API_KEY"),
		"HOME="+u.home,
		"GEMINI_API_KEY=ambient-key", "GOOGLE_API_KEY=ambient-key", "GOOGLE_CLOUD_PROJECT=p",
		stubScriptEnv+"="+script, stubRunsEnv+"="+u.runs,
		stubUsageExitEnv+"="+strconv.Itoa(exit),
	)
	if out != "" {
		abs, err := filepath.Abs(filepath.Join("testdata", "usage", out))
		if err != nil {
			t.Fatal(err)
		}
		u.env = append(u.env, stubUsageOutEnv+"="+abs)
	}
	u.fixture = newFixture(t, func(o *Options) {
		o.now = func() time.Time { return readTime }
		o.inherited = func() []string {
			return append(append([]string{}, u.env...), stubReportEnv+"="+u.fixture.report)
		}
		if mutate != nil {
			mutate(o)
		}
	})
	return u
}

func (u *usageFixture) read() UsageReading {
	u.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	return u.provider.ReadUsage(ctx, u.cwd)
}

// runCount is how many times the program was started.
func runCount(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

func (u *usageFixture) headless() headlessReport {
	u.t.Helper()
	var r headlessReport
	b, err := os.ReadFile(u.report)
	if err != nil {
		u.t.Fatalf("stub report: %v", err)
	}
	if err := json.Unmarshal(b, &r); err != nil {
		u.t.Fatalf("stub report: %v", err)
	}
	return r
}

// TestReadUsage_Fixtures runs the usage read against each fixture through
// the stub program and checks the outcome: windows only from a recognized
// report, unrecognized (never zero, never unlimited) for anything else,
// typed conditions for the program's errors, and exactly one run.
func TestReadUsage_Fixtures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		out       string
		exit      int
		verdict   LoginVerdict
		reason    agent.UnavailableReason // "" means windows
		windows   []string
		skipped   int
		condition ConditionKind
	}{
		{
			name: "weekly and five-hour per model group", out: "windows.json", verdict: LoginSignedIn,
			windows: []string{"gemini-five-hour", "gemini-weekly", "orchestrator-weekly"},
		},
		{name: "unknown buckets skipped, known kept", out: "partly-known.json", verdict: LoginSignedIn, windows: []string{"gemini-weekly"}, skipped: 7},
		{name: "reset in the past", out: "reset-past.json", verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized, skipped: 1},
		{name: "reset at the zero instant", out: "reset-zero.json", verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized, skipped: 1},
		{name: "reset far in the future", out: "reset-far.json", verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized, skipped: 1},
		{name: "reset beyond the window's length", out: "reset-beyond-window.json", verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized, skipped: 1},
		{name: "no known bucket", out: "no-known-bucket.json", verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized, skipped: 2},
		{name: "empty object", out: "empty-object.json", verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized},
		{name: "empty quota", out: "empty-quota.json", verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized},
		{name: "text report in an envelope", out: "text-envelope.json", verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized},
		{name: "two JSON values", out: "two-objects.json", verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized},
		{name: "text output", out: "text.txt", verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized},
		{name: "sign-in text never decides sign-in", out: "auth-text.txt", verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized},
		{name: "garbage", out: "garbage.txt", verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized},
		{name: "no output", verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized},
		{name: "non-zero exit with a usage report", out: "windows.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized},
		{name: "non-zero exit without output", exit: 2, verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized},
		{name: "authentication required", out: "auth-error.json", exit: 1, verdict: LoginNotSignedIn, reason: agent.UsageUnavailableProbeFailed, condition: ConditionSignInRequired},
		{name: "suspended (error)", out: "suspended-error.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableProbeFailed, condition: ConditionAccessSuspended},
		{name: "suspended (text)", out: "suspended.txt", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableProbeFailed, condition: ConditionAccessSuspended},
		{name: "verification required", out: "validation-error.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableProbeFailed, condition: ConditionVerificationRequired},
		{name: "subscription required", out: "subscription-error.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableProbeFailed, condition: ConditionSubscriptionRequired},
		{name: "quota", out: "quota-error.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableProbeFailed, condition: ConditionQuotaExhausted},
		{name: "other error", out: "other-error.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized},
		{name: "quota status and the suspension sentence", out: "mixed-quota-suspension-sentence.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableProbeFailed, condition: ConditionAccessSuspended},
		{name: "quota status and the suspension code as message", out: "mixed-quota-suspension-code.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableProbeFailed, condition: ConditionAccessSuspended},
		{name: "quota status and verification in a nested message", out: "mixed-quota-verification-in-details.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableProbeFailed, condition: ConditionVerificationRequired},
		{name: "sign-in error and a suspension", out: "mixed-auth-suspension.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableProbeFailed, condition: ConditionAccessSuspended},
		{name: "a code quoted inside the message", out: "quoted-code.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized},
		{name: "a code after a label", out: "labelled-subscription.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableProbeFailed, condition: ConditionSubscriptionRequired},
		{name: "a code after a status label", out: "labelled-suspension-code.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableProbeFailed, condition: ConditionAccessSuspended},
		{name: "the sentence after a label", out: "labelled-suspension-sentence.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableProbeFailed, condition: ConditionAccessSuspended},
		{name: "code and message of other types", out: "odd-types-suspension.json", exit: 1, verdict: LoginUnknown, reason: agent.UsageUnavailableProbeFailed, condition: ConditionAccessSuspended},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			u := newUsageFixture(t, "", tc.out, tc.exit, nil)
			got := u.read()
			if got.Check.Verdict != tc.verdict || got.Check.Harness != agent.UsageHarnessAntigravity || got.Check.CheckedAt == "" {
				t.Errorf("check = %+v, want verdict %s", got.Check, tc.verdict)
			}
			ids := make([]string, 0, len(got.Limits.Windows))
			for _, w := range got.Limits.Windows {
				ids = append(ids, w.ID)
			}
			sort.Strings(ids)
			if strings.Join(ids, ",") != strings.Join(tc.windows, ",") {
				t.Errorf("windows = %v, want %v", ids, tc.windows)
			}
			switch {
			case tc.reason == "" && got.Limits.Unavailable != nil:
				t.Errorf("unavailable = %+v, want windows", got.Limits.Unavailable)
			case tc.reason != "" && (got.Limits.Unavailable == nil || got.Limits.Unavailable.Reason != tc.reason):
				t.Errorf("unavailable = %+v, want %s", got.Limits.Unavailable, tc.reason)
			}
			if got.Skipped != tc.skipped {
				t.Errorf("skipped = %d, want %d", got.Skipped, tc.skipped)
			}
			if (got.Condition == nil) != (tc.condition == "") || (got.Condition != nil && got.Condition.Kind != tc.condition) {
				t.Errorf("condition = %+v, want %q", got.Condition, tc.condition)
			}
			// The shared derivation agrees with the check.
			if a, b := got.Check.AuthCheck(), agent.UsageAuthCheckAfterProbe(agent.UsageHarnessAntigravity, &got.Limits, time.Now()); (a == nil) != (b == nil) || (a != nil && a.OK != b.OK) {
				t.Errorf("AuthCheck %+v disagrees with UsageAuthCheckAfterProbe %+v", a, b)
			}
			if n := runCount(t, u.runs); n != 1 {
				t.Errorf("the program ran %d times, want exactly once", n)
			}
		})
	}
}

// TestReadUsage_Windows pins the mapping of the recognized shape.
func TestReadUsage_Windows(t *testing.T) {
	t.Parallel()
	u := newUsageFixture(t, "", "windows.json", 0, nil)
	got := u.read()
	byID := map[string]agent.UsageWindow{}
	for _, w := range got.Limits.Windows {
		byID[w.ID] = w
	}
	weekly, five := byID["gemini-weekly"], byID["gemini-five-hour"]
	if weekly.Kind != agent.UsageWindowWeekly || weekly.UsedPercent != 40 || weekly.ResetsAt != "2026-12-05T00:00:00Z" ||
		weekly.WindowDurationMins == nil || *weekly.WindowDurationMins != 7*24*60 || weekly.Label != "Weekly · gemini" {
		t.Errorf("weekly window = %+v", weekly)
	}
	if five.Kind != agent.UsageWindowSession || five.UsedPercent != 75 || five.WindowDurationMins == nil || *five.WindowDurationMins != 300 ||
		five.ResetsAt != "2026-12-02T11:00:00Z" {
		t.Errorf("five-hour window = %+v, want a reset an hour after the read", five)
	}
	if o := byID["orchestrator-weekly"]; o.UsedPercent != 0 || o.ResetsAt != "" {
		t.Errorf("a full window with no reset = %+v", o)
	}
	groups := map[string]bool{}
	for _, e := range got.Limits.Evidence {
		groups[e.Allowance] = true
		if e.Provider != agent.UsageHarnessAntigravity || e.Unit != agent.UsageUnitPercent || e.Billing != agent.UsageBillingUnknown {
			t.Errorf("evidence = %+v", e)
		}
	}
	if !groups["gemini"] || !groups["orchestrator"] || len(groups) != 2 {
		t.Errorf("model groups = %v, want gemini and orchestrator as scoped buckets", groups)
	}
}

// commandDataReadTime is the clock used to evaluate the command.data.groups
// golden fixtures, matching the relative refresh times in the fixture.
var commandDataReadTime = time.Date(2026, 12, 4, 14, 40, 0, 0, time.UTC)

// TestReadUsage_CommandDataGroups pins parsing of the command.data.groups
// usage envelope, including two separate quota pools, epoch reset_time
// omission, and leading non-JSON preamble tolerance.
func TestReadUsage_CommandDataGroups(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		out  string
	}{
		{name: "clean json", out: "command-data-groups.json"},
		{name: "leading deprecation warning", out: "command-data-groups-leading-warning.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			u := newUsageFixture(t, "", tc.out, 0, func(o *Options) {
				o.now = func() time.Time { return commandDataReadTime }
			})
			got := u.read()
			if got.Check.Verdict != LoginSignedIn {
				t.Fatalf("verdict = %s, want %s (limits = %+v)", got.Check.Verdict, LoginSignedIn, got.Limits)
			}
			auth := got.Check.AuthCheck()
			if auth == nil || !auth.OK {
				t.Fatalf("AuthCheck = %+v, want OK=true", auth)
			}
			if got.Limits.Unavailable != nil || got.Skipped != 0 || got.Condition != nil {
				t.Fatalf("reading = %+v, want recognized with 0 skipped and no condition", got)
			}
			if len(got.Limits.Windows) != 4 {
				t.Fatalf("windows = %+v, want 4 distinct windows across 2 pools", got.Limits.Windows)
			}

			byID := map[string]agent.UsageWindow{}
			for _, w := range got.Limits.Windows {
				byID[w.ID] = w
			}

			assertClose := func(field string, gotVal, wantVal float64) {
				t.Helper()
				if math.Abs(gotVal-wantVal) > 1e-6 {
					t.Errorf("%s = %.8f, want %.8f", field, gotVal, wantVal)
				}
			}

			gw, ok := byID["gemini-weekly"]
			if !ok {
				t.Fatalf("missing gemini-weekly in %+v", got.Limits.Windows)
			}
			assertClose("gemini-weekly UsedPercent", gw.UsedPercent, (1-0.5986483693122864)*100)
			if gw.Kind != agent.UsageWindowWeekly || gw.ResetsAt != "2026-12-09T19:03:43Z" ||
				gw.WindowDurationMins == nil || *gw.WindowDurationMins != 7*24*60 || gw.Label != "Weekly · Gemini Models" {
				t.Errorf("gemini-weekly = %+v", gw)
			}

			g5, ok := byID["gemini-5h"]
			if !ok {
				t.Fatalf("missing gemini-5h in %+v", got.Limits.Windows)
			}
			assertClose("gemini-5h UsedPercent", g5.UsedPercent, (1-0.8090718984603882)*100)
			if g5.Kind != agent.UsageWindowSession || g5.ResetsAt != "2026-12-04T15:32:52Z" ||
				g5.WindowDurationMins == nil || *g5.WindowDurationMins != 300 || g5.Label != "Five-hour · Gemini Models" {
				t.Errorf("gemini-5h = %+v", g5)
			}

			pw, ok := byID["3p-weekly"]
			if !ok {
				t.Fatalf("missing 3p-weekly in %+v", got.Limits.Windows)
			}
			if pw.Kind != agent.UsageWindowWeekly || pw.UsedPercent != 0 || pw.ResetsAt != "" ||
				pw.WindowDurationMins == nil || *pw.WindowDurationMins != 7*24*60 || pw.Label != "Weekly · Claude and GPT models" {
				t.Errorf("3p-weekly = %+v, want 0%% used with no reset time", pw)
			}

			p5, ok := byID["3p-5h"]
			if !ok {
				t.Fatalf("missing 3p-5h in %+v", got.Limits.Windows)
			}
			if p5.Kind != agent.UsageWindowSession || p5.UsedPercent != 0 || p5.ResetsAt != "" ||
				p5.WindowDurationMins == nil || *p5.WindowDurationMins != 300 || p5.Label != "Five-hour · Claude and GPT models" {
				t.Errorf("3p-5h = %+v, want 0%% used with no reset time", p5)
			}

			rawLimits, err := json.Marshal(got.Limits)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(rawLimits), "1970") {
				t.Errorf("serialized limits leaked epoch reset time: %s", rawLimits)
			}

			// Pools remain distinct in Evidence (not summed or collapsed).
			poolWindows := map[string][]string{}
			for _, e := range got.Limits.Evidence {
				if e.Provider != agent.UsageHarnessAntigravity || e.Unit != agent.UsageUnitPercent || e.Billing != agent.UsageBillingUnknown {
					t.Errorf("evidence = %+v", e)
				}
				if e.Allowance == "3p" && e.ResetsAt != nil {
					t.Errorf("3p evidence %q has ResetsAt = %q, want nil for epoch reset_time", e.Window, *e.ResetsAt)
				}
				if e.Allowance == "gemini" && e.ResetsAt == nil {
					t.Errorf("gemini evidence %q missing ResetsAt", e.Window)
				}
				poolWindows[e.Allowance] = append(poolWindows[e.Allowance], e.Window)
			}
			for k := range poolWindows {
				sort.Strings(poolWindows[k])
			}
			wantPools := map[string][]string{
				"gemini": {"gemini-5h", "gemini-weekly"},
				"3p":     {"3p-5h", "3p-weekly"},
			}
			if !reflect.DeepEqual(poolWindows, wantPools) {
				t.Errorf("evidence pools = %v, want %v", poolWindows, wantPools)
			}

			if a, b := got.Check.AuthCheck(), agent.UsageAuthCheckAfterProbe(agent.UsageHarnessAntigravity, &got.Limits, commandDataReadTime); (a == nil) != (b == nil) || (a != nil && a.OK != b.OK) {
				t.Errorf("AuthCheck %+v disagrees with UsageAuthCheckAfterProbe %+v", a, b)
			}
			if n := runCount(t, u.runs); n != 1 {
				t.Errorf("the program ran %d times, want once", n)
			}
		})
	}
}

// TestParseUsageReport_CommandDataEdgeCases verifies fail-closed guards and
// edge cases on the command.data.groups usage shape.
func TestParseUsageReport_CommandDataEdgeCases(t *testing.T) {
	t.Parallel()
	valid := `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.6,"reset_time":"2026-12-09T19:03:43Z"}]}]}}}`
	for _, tc := range []struct {
		name            string
		out             string
		exitedZero      bool
		verdict         LoginVerdict
		reason          agent.UnavailableReason
		windows         int
		skipped         int
		condition       ConditionKind
		wantFirstID     string
		wantFirstUsed   *float64
		wantEvidenceLen int
	}{
		{
			name: "status not SUCCESS fails closed", exitedZero: true,
			out:     `{"status":"ERROR","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.6}]}]}}}`,
			verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized,
		},
		{
			name: "missing status fails closed", exitedZero: true,
			out:     `{"command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.6}]}]}}}`,
			verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized,
		},
		{
			name: "command name not usage fails closed", exitedZero: true,
			out:     `{"status":"SUCCESS","command":{"name":"other","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.6}]}]}}}`,
			verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized,
		},
		{
			name: "empty groups fails closed", exitedZero: true,
			out:     `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[]}}}`,
			verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized,
		},
		{
			name: "zero valid buckets fails closed with skipped count", exitedZero: true,
			out:     `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-daily","window":"daily","remaining_fraction":0.5},{"id":"gemini-weekly","window":"weekly","remaining_fraction":1.5}]}]}}}`,
			verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized, skipped: 2,
		},
		{
			name: "non-numeric NaN string remaining_fraction fails closed", exitedZero: true,
			out:     `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":"NaN"}]}]}}}`,
			verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized,
		},
		{
			name: "repeated bucket id skips duplicate and keeps first", exitedZero: true,
			out:     `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.8,"reset_time":"1970-01-01T00:00:00Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0.2,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}`,
			verdict: LoginSignedIn, windows: 1, skipped: 1,
			wantFirstID: "gemini-5h", wantFirstUsed: floatPtr(20), wantEvidenceLen: 1,
		},
		{
			name: "non-zero exit with valid command payload fails closed", exitedZero: false,
			out:     valid,
			verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized,
		},
		{
			name: "five-hour window spelling accepted", exitedZero: true,
			out:     `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-five-hour","window":"five-hour","remaining_fraction":0.75,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}`,
			verdict: LoginSignedIn, windows: 1,
		},
		{
			name: "leading warning containing braces mid-line parses cleanly", exitedZero: true,
			out:     "Notice: fallback {default} active\n" + valid,
			verdict: LoginSignedIn, windows: 1,
		},
		{
			name: "leading warning followed by two JSON objects fails closed", exitedZero: true,
			out:     "Notice: deprecation warning\n" + valid + "\n" + valid,
			verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized,
		},
		{
			name: "leading warning followed by auth error reports not signed in", exitedZero: false,
			out:     "Notice: deprecation warning\n{\"error\":{\"code\":-32000,\"message\":\"Authentication required\"}}",
			verdict: LoginNotSignedIn, reason: agent.UsageUnavailableProbeFailed, condition: ConditionSignInRequired,
		},
		{
			name: "past non-epoch reset time skipped", exitedZero: true,
			out:     `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.5,"reset_time":"2001-01-01T00:00:00Z"}]}]}}}`,
			verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized, skipped: 1,
		},
		{
			name: "beyond-window reset time skipped", exitedZero: true,
			out:     `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.5,"reset_time":"2026-12-06T00:00:00Z"}]}]}}}`,
			verdict: LoginUnknown, reason: agent.UsageUnavailableUnrecognized, skipped: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := parseUsageReport([]byte(tc.out), tc.exitedZero, commandDataReadTime)
			if got.Check.Verdict != tc.verdict {
				t.Errorf("verdict = %s, want %s", got.Check.Verdict, tc.verdict)
			}
			if len(got.Limits.Windows) != tc.windows {
				t.Errorf("windows = %d (%+v), want %d", len(got.Limits.Windows), got.Limits.Windows, tc.windows)
			}
			if got.Skipped != tc.skipped {
				t.Errorf("skipped = %d, want %d", got.Skipped, tc.skipped)
			}
			if tc.wantFirstID != "" && (len(got.Limits.Windows) == 0 || got.Limits.Windows[0].ID != tc.wantFirstID) {
				t.Errorf("first window = %+v, want ID %q", got.Limits.Windows, tc.wantFirstID)
			}
			if tc.wantFirstUsed != nil && (len(got.Limits.Windows) == 0 || math.Abs(got.Limits.Windows[0].UsedPercent-*tc.wantFirstUsed) > 1e-6) {
				t.Errorf("first window used = %+v, want %.2f", got.Limits.Windows, *tc.wantFirstUsed)
			}
			if tc.wantEvidenceLen > 0 && len(got.Limits.Evidence) != tc.wantEvidenceLen {
				t.Errorf("evidence len = %d (%+v), want %d", len(got.Limits.Evidence), got.Limits.Evidence, tc.wantEvidenceLen)
			}
			switch {
			case tc.reason == "" && got.Limits.Unavailable != nil:
				t.Errorf("unavailable = %+v, want nil", got.Limits.Unavailable)
			case tc.reason != "" && (got.Limits.Unavailable == nil || got.Limits.Unavailable.Reason != tc.reason):
				t.Errorf("unavailable = %+v, want %s", got.Limits.Unavailable, tc.reason)
			}
			if (got.Condition == nil) != (tc.condition == "") || (got.Condition != nil && got.Condition.Kind != tc.condition) {
				t.Errorf("condition = %+v, want %q", got.Condition, tc.condition)
			}
		})
	}
}

func floatPtr(v float64) *float64 { return &v }

// TestCommandBucketWindow_NonFiniteRemainingFraction verifies NaN and ±Inf
// remaining fractions are explicitly rejected instead of clamping to 0% or 100%.
func TestCommandBucketWindow_NonFiniteRemainingFraction(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		val  float64
	}{
		{name: "NaN", val: math.NaN()},
		{name: "+Inf", val: math.Inf(1)},
		{name: "-Inf", val: math.Inf(-1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := tc.val
			w, pool, ok := commandBucketWindow("Gemini Models", usageCommandBucket{
				ID:                "gemini-weekly",
				Window:            "weekly",
				RemainingFraction: &v,
			}, commandDataReadTime)
			if ok {
				t.Fatalf("commandBucketWindow(%s) = (%+v, %q, true), want rejected (ok=false)", tc.name, w, pool)
			}
		})
	}
}

// TestReadUsage_Timeout: a program that never answers is killed at the
// usage timeout; the read fails as unknown and is not repeated.
func TestReadUsage_Timeout(t *testing.T) {
	t.Parallel()
	u := newUsageFixture(t, "usage-hang", "", 0, func(o *Options) { o.UsageTimeout = 300 * time.Millisecond })
	start := time.Now()
	got := u.read()
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("the read took %s past a 300ms timeout", elapsed)
	}
	if got.Check.Verdict != LoginUnknown || got.Limits.Unavailable == nil || got.Limits.Unavailable.Reason != agent.UsageUnavailableProbeFailed || got.Limits.Unavailable.Answered {
		t.Errorf("reading = %+v", got)
	}
	if n := runCount(t, u.runs); n != 1 {
		t.Errorf("the program ran %d times, want once", n)
	}
}

// TestCheckLogin_IsOneRead: the login check is the verdict of one usage
// read, carrying only harness, verdict and time.
func TestCheckLogin_IsOneRead(t *testing.T) {
	t.Parallel()
	u := newUsageFixture(t, "", "auth-error.json", 1, nil)
	c := u.provider.CheckLogin(context.Background(), u.cwd)
	if c.Verdict != LoginNotSignedIn {
		t.Fatalf("verdict = %s", c.Verdict)
	}
	if a := c.AuthCheck(); a == nil || a.OK || a.Harness != agent.UsageHarnessAntigravity || a.CheckedAt != c.CheckedAt {
		t.Errorf("AuthCheck = %+v", a)
	}
	if (LoginCheck{Verdict: LoginUnknown}).AuthCheck() != nil {
		t.Error("an unknown verdict became a reported check")
	}
	if n := runCount(t, u.runs); n != 1 {
		t.Errorf("the program ran %d times, want once", n)
	}
	typ := reflect.TypeOf(LoginCheck{})
	var fields []string
	for i := range typ.NumField() {
		fields = append(fields, typ.Field(i).Name)
	}
	if strings.Join(fields, ",") != "Harness,Verdict,CheckedAt" {
		t.Errorf("LoginCheck fields = %v; it carries harness, verdict and time only", fields)
	}
}

// TestReadUsage_DeadlineKillsWhatTheProgramStarted: at the deadline the
// whole process group goes, so a process the program started cannot
// outlive the read.
func TestReadUsage_DeadlineKillsWhatTheProgramStarted(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("process groups are a unix facility; elsewhere only the program itself is killed")
	}
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	u := newUsageFixture(t, "usage-orphan", "", 0, func(o *Options) { o.UsageTimeout = 500 * time.Millisecond })
	u.env = append(u.env, stubChildPIDEnv+"="+pidFile)
	if got := u.read(); got.Check.Verdict != LoginUnknown {
		t.Fatalf("reading = %+v", got)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("the stub did not start its child: %v", err)
	}
	pid, err := strconv.Atoi(string(b))
	if err != nil {
		t.Fatal(err)
	}
	child, _ := os.FindProcess(pid)
	t.Cleanup(func() { _ = child.Kill() })
	deadline := time.Now().Add(testlimit.Hang)
	for child.Signal(syscall.Signal(0)) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("process %d the program started outlived the read's deadline", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
