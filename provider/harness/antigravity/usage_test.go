package antigravity

import (
	"context"
	"encoding/json"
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
	deadline := time.Now().Add(5 * time.Second)
	for child.Signal(syscall.Signal(0)) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("process %d the program started outlived the read's deadline", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
