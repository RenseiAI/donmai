package antigravity

// Invariants for the usage read and the refusal table, in the style of
// compliance_test.go: the usage read is the documented command and nothing
// else, and no refusal ever leads to another sign-in.

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// TestRule1_UsageReadIsTheDocumentedCommand pins the usage read's argv,
// program, environment and working directory: the resolved program by its
// absolute path, exactly `-p /usage --output-format json`, the host
// sign-in environment with nothing added, and none of the program's files
// touched.
func TestRule1_UsageReadIsTheDocumentedCommand(t *testing.T) {
	t.Parallel()
	if want := []string{"-p", "/usage", "--output-format", "json"}; !slices.Equal(usageArgs, want) {
		t.Fatalf("usageArgs = %v, want %v", usageArgs, want)
	}
	u := newUsageFixture(t, "", "windows.json", 0, nil)
	conf := filepath.Join(u.home, ".gemini")
	if err := os.MkdirAll(conf, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(conf, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(conf, 0o700) }) //nolint:gosec // G302: restores a t.TempDir() directory so cleanup can remove it.

	if got := u.read(); got.Check.Verdict != LoginSignedIn {
		t.Fatalf("reading = %+v", got)
	}
	r := u.headless()
	if !slices.Equal(r.Argv, usageArgs) {
		t.Errorf("program argv = %v, want exactly %v", r.Argv, usageArgs)
	}
	if r.Argv0 != u.program {
		t.Errorf("argv[0] = %q, want the resolved program %q", r.Argv0, u.program)
	}
	for _, never := range []string{"--login", "--dangerously-skip-permissions", "--gemini-dir", "--app-data-dir", "--log-file", "acp"} {
		if slices.Contains(r.Argv, never) {
			t.Errorf("program argv carries %s", never)
		}
	}
	realCwd, _ := filepath.EvalSymlinks(u.cwd)
	if gotCwd, _ := filepath.EvalSymlinks(r.Cwd); gotCwd != realCwd {
		t.Errorf("working directory = %q, want %q", r.Cwd, u.cwd)
	}
	inherited := map[string]bool{}
	for _, kv := range u.env {
		k, _, _ := strings.Cut(kv, "=")
		inherited[k] = true
	}
	inherited[stubReportEnv] = true
	for _, k := range r.EnvKeys {
		if slices.Contains(hostSignInStrippedEnv, k) {
			t.Errorf("the program received %s on host sign-in", k)
		}
		if strings.HasPrefix(k, "AGY_") || k == "GEMINI_HOME" || (k == "SSH_CONNECTION" && !inherited[k]) {
			t.Errorf("the program received %s", k)
		}
		if !inherited[k] {
			t.Errorf("the adapter added %s", k)
		}
	}
	if !slices.Contains(r.EnvKeys, "HOME") {
		t.Error("the inherited HOME did not reach the program; the fixture is not testing what it claims")
	}
	for _, p := range u.fsys.touched() {
		if strings.HasPrefix(p, u.home) {
			t.Errorf("the usage read touched %q under the home directory", p)
		}
	}
}

// TestRule1_UsageReadRefusesProgramInDirectory: the read refuses, without
// running anything, a relative working directory or one that holds the
// program.
func TestRule1_UsageReadRefusesProgramInDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(dir, "agy")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o700); err != nil { //nolint:gosec // G306: an executable fixture in t.TempDir().
		t.Fatal(err)
	}
	p, err := New(Options{ClientInfo: testClient, BinaryPath: script})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, d := range []string{dir, "relative/dir"} {
		got := p.ReadUsage(context.Background(), d)
		if got.Check.Verdict != LoginUnknown || got.Limits.Unavailable == nil || got.Limits.Unavailable.Reason != agent.UsageUnavailableProbeFailed {
			t.Errorf("ReadUsage(%q) = %+v, want a failed read", d, got)
		}
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the program in the working directory ran")
	}
}

// TestRule8_NoSignInSelectedAfterRefusal: every row of the refusal table
// ends with exactly one program process, one initialize, at most one
// session/new and one prompt, and no authenticate call; the usage read
// runs the program exactly once whatever it reports; and no type that
// carries a refusal can name another sign-in.
func TestRule8_NoSignInSelectedAfterRefusal(t *testing.T) {
	t.Parallel()
	for _, prompt := range []string{
		"suspended", "suspended-error", "validation-error", "subscription-error", "quota", "quota-error", "quota-reset-error", "refusal-stop", "abnormal-error", "crash",
		`error-json {"code":-32603,"message":"TOS_VIOLATION","data":{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}}`,
	} {
		t.Run("session "+prompt, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			runs := filepath.Join(t.TempDir(), "runs")
			spec := f.spec("", prompt)
			spec.Env[stubRunsEnv] = runs
			drain(t, f.spawn(spec))
			assertSingleAttempt(t, f.readReport(), runCount(t, runs))
		})
	}
	t.Run("session sign-in required", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, nil)
		runs := filepath.Join(t.TempDir(), "runs")
		spec := f.spec("auth", "hello")
		spec.Env[stubRunsEnv] = runs
		if _, err := f.provider.Spawn(context.Background(), spec); !IsCondition(err, ConditionSignInRequired) {
			t.Fatalf("Spawn = %v", err)
		}
		assertSingleAttempt(t, f.readReport(), runCount(t, runs))
	})
	for _, out := range []string{"auth-error.json", "suspended-error.json", "validation-error.json", "subscription-error.json", "quota-error.json"} {
		t.Run("usage "+out, func(t *testing.T) {
			t.Parallel()
			u := newUsageFixture(t, "", out, 1, nil)
			if got := u.read(); got.Condition == nil {
				t.Fatalf("no condition from %s", out)
			}
			if n := runCount(t, u.runs); n != 1 {
				t.Errorf("the program ran %d times after a refusal", n)
			}
		})
	}
	for _, v := range []any{ConditionError{}, UsageReading{}, LoginCheck{}, Options{}} {
		typ := reflect.TypeOf(v)
		for i := range typ.NumField() {
			name := strings.ToLower(typ.Field(i).Name)
			for _, word := range []string{"account", "profile", "login", "user", "home", "credential", "email", "alternate", "fallback", "next"} {
				if strings.Contains(name, word) {
					t.Errorf("%s.%s could name another sign-in", typ.Name(), typ.Field(i).Name)
				}
			}
		}
	}
	// No function or variable in the package retries, rotates or fails
	// over.
	fset := token.NewFileSet()
	for name, src := range packageSources(t) {
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				lower := strings.ToLower(id.Name)
				for _, word := range []string{"retry", "rotate", "failover", "switchlogin", "nextlogin", "otherlogin"} {
					if strings.Contains(lower, word) {
						t.Errorf("%s: identifier %s", fset.Position(id.Pos()), id.Name)
					}
				}
			}
			return true
		})
	}
}

func protocolErr(message, data string) *ConditionError {
	return classifyProtocolError(message, json.RawMessage(data), false)
}

func assertSingleAttempt(t *testing.T, r stubReport, runs int) {
	t.Helper()
	count := func(method string) int {
		n := 0
		for _, m := range r.Methods {
			if m == method {
				n++
			}
		}
		return n
	}
	if runs != 1 || count("initialize") != 1 || count("session/new") > 1 || r.Prompts > 1 || len(r.Authenticate) != 0 {
		t.Errorf("runs %d, methods %v, prompts %d, authenticate %v; want one attempt and no sign-in call", runs, r.Methods, r.Prompts, r.Authenticate)
	}
}

// TestRefusalTable_Sessions: one fixture per row of the refusal table, end
// to end through the stub agent.
func TestRefusalTable_Sessions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		prompt  string
		subtype string
		code    string
		reset   func(string) bool
	}{
		{"suspended", "suspended", "TOS_VIOLATION", nil},
		{"suspended-error", "suspended", "TOS_VIOLATION", nil},
		{"validation-error", "verification_required", "VALIDATION_REQUIRED", nil},
		{"subscription-error", "subscription_required", "SUBSCRIPTION_REQUIRED", nil},
		{"quota", "quota", "RESOURCE_EXHAUSTED", resetWithin(3*time.Hour + 10*time.Minute)},
		{"quota-error", "quota", "QUOTA_EXHAUSTED", func(s string) bool { return s == "" }},
		{"quota-reset-error", "quota", "QUOTA_EXHAUSTED", resetWithin(2 * time.Hour)},
		{`error-json {"code":-32603,"message":"quota","data":{"reason":"QUOTA_EXHAUSTED","quotaResetTimeStamp":"2001-01-01T00:00:00Z"}}`, "quota", "QUOTA_EXHAUSTED", noReset},
		{`error-json {"code":-32603,"message":"quota","data":{"reason":"QUOTA_EXHAUSTED","quotaResetTimeStamp":"0001-01-01T00:00:00Z"}}`, "quota", "QUOTA_EXHAUSTED", noReset},
		{`error-json {"code":-32603,"message":"quota","data":{"reason":"QUOTA_EXHAUSTED","quotaResetTimeStamp":"9999-12-31T23:59:59Z"}}`, "quota", "QUOTA_EXHAUSTED", noReset},
		{`error-json {"code":-32603,"message":"QUOTA_EXHAUSTED: resets at 2001-01-01T00:00:00Z"}`, "quota", "QUOTA_EXHAUSTED", noReset},
		{`error-json {"code":-32603,"message":"TOS_VIOLATION: disabled","data":{"error":{"status":"RESOURCE_EXHAUSTED"}}}`, "suspended", "TOS_VIOLATION", nil},
		{`error-json {"code":-32603,"message":"This service has been disabled in this account for violation of Terms of Service.","data":{"error":{"status":"RESOURCE_EXHAUSTED"}}}`, "suspended", "TOS_VIOLATION", nil},
		{`error-json {"code":-32603,"message":"quota","data":{"error":{"code":429,"message":"This service has been disabled in this account for violation of Terms of Service"}}}`, "suspended", "TOS_VIOLATION", nil},
		{`error-json {"code":429,"message":"rate limited","data":{"error":{"details":[{"reason":"VALIDATION_REQUIRED"}]}}}`, "verification_required", "VALIDATION_REQUIRED", nil},
		{`error-json {"code":-32603,"message":"RESOURCE_EXHAUSTED","data":{"error":{"details":[{"reason":"SUBSCRIPTION_REQUIRED"}]}}}`, "subscription_required", "SUBSCRIPTION_REQUIRED", nil},
		{`error-json {"code":-32603,"message":"tool failed","data":{"error":{"message":"exit status 1: grep TOS_VIOLATION"}}}`, "session_error", "", nil},
		{`error-json {"code":-32603,"message":"tool failed: grep VALIDATION_REQUIRED"}`, "session_error", "", nil},
		{`error-json {"code":-32603,"message":"forbidden: SUBSCRIPTION_REQUIRED"}`, "subscription_required", "SUBSCRIPTION_REQUIRED", nil},
		{`error-json {"code":-32603,"message":"403 PERMISSION_DENIED: TOS_VIOLATION"}`, "suspended", "TOS_VIOLATION", nil},
		{`error-json {"code":-32603,"message":"Error: This service has been disabled in this account for violation of Terms of Service."}`, "suspended", "TOS_VIOLATION", nil},
		{`error-json {"code":-32603,"message":"tool failed","data":{"error":{"message":"TOS_VIOLATION: disabled"}}}`, "suspended", "TOS_VIOLATION", nil},
		{"refusal-stop", "stop_refusal", "", nil},
		{"abnormal-error", "session_error", "", nil},
		{"crash", "agent_exited", "", nil},
	} {
		t.Run(tc.prompt, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			h := f.spawn(f.spec("", tc.prompt))
			term := terminalOf(t, drain(t, h))
			if r := f.readReport(); r.Prompts != 1 || len(r.Authenticate) != 0 {
				t.Errorf("prompts %d, authenticate %v; want one prompt and no sign-in call", r.Prompts, r.Authenticate)
			}
			if term.Success || term.ErrorSubtype != tc.subtype {
				t.Fatalf("terminal = %+v, want a failure %s", term, tc.subtype)
			}
			c := h.Condition()
			if tc.code == "" {
				if c != nil || term.Upstream != nil {
					t.Errorf("an unrecognized end carries condition %+v, upstream %+v", c, term.Upstream)
				}
				return
			}
			if c == nil || c.Code != tc.code || term.Upstream == nil || term.Upstream.ProviderCode != tc.code {
				t.Fatalf("condition %+v, upstream %+v; want code %s", c, term.Upstream, tc.code)
			}
			if tc.reset != nil && (!tc.reset(c.ResetAt) || term.Upstream.ResetAt != c.ResetAt) {
				t.Errorf("resetAt = %q (upstream %q)", c.ResetAt, term.Upstream.ResetAt)
			}
			if c.Kind != ConditionQuotaExhausted && c.ResetAt != "" {
				t.Errorf("a %s refusal carries a reset time", c.Kind)
			}
		})
	}
}

func noReset(s string) bool { return s == "" }

func resetWithin(d time.Duration) func(string) bool {
	start := time.Now()
	return func(s string) bool {
		t, err := time.Parse(time.RFC3339, s)
		return err == nil && !t.Before(start.Add(d).Add(-time.Second)) && !t.After(time.Now().Add(d).Add(time.Second))
	}
}

// TestClassifyRefusal_Table pins precedence and the narrow text rules for
// the rows this table added.
func TestClassifyRefusal_Table(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		got  *ConditionError
		want ConditionKind
		code string
	}{
		{"suspension outranks quota", protocolErr("", `{"status":"RESOURCE_EXHAUSTED","details":[{"reason":"TOS_VIOLATION"}]}`), ConditionAccessSuspended, "TOS_VIOLATION"},
		{"verification outranks quota", protocolErr("", `[{"reason":"QUOTA_EXHAUSTED"},{"reason":"VALIDATION_REQUIRED"}]`), ConditionVerificationRequired, "VALIDATION_REQUIRED"},
		{"suspension outranks verification", protocolErr("", `[{"reason":"VALIDATION_REQUIRED"},{"reason":"TOS_VIOLATION"}]`), ConditionAccessSuspended, "TOS_VIOLATION"},
		{"numeric 429 alone", protocolErr("", `{"error":{"code":429}}`), ConditionQuotaExhausted, "429"},
		{"a provider code beats 429", protocolErr("", `{"error":{"code":429,"details":[{"reason":"SUBSCRIPTION_REQUIRED"}]}}`), ConditionSubscriptionRequired, "SUBSCRIPTION_REQUIRED"},
		{"suspension sentence in the message beats quota data", protocolErr("This service has been disabled in this account for violation of Terms of Service.", `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`), ConditionAccessSuspended, "TOS_VIOLATION"},
		{"suspension code in the message beats quota data", protocolErr("TOS_VIOLATION", `{"error":{"status":"RESOURCE_EXHAUSTED"}}`), ConditionAccessSuspended, "TOS_VIOLATION"},
		{"suspension sentence in a data message beats 429", protocolErr("quota", `{"error":{"code":429,"message":"This service has been disabled in this account for violation of Terms of Service"}}`), ConditionAccessSuspended, "TOS_VIOLATION"},
		{"verification in the message beats subscription data", protocolErr("VALIDATION_REQUIRED", `{"reason":"SUBSCRIPTION_REQUIRED"}`), ConditionVerificationRequired, "VALIDATION_REQUIRED"},
		{"quota codes tie by table order", protocolErr("", `{"reason":"QUOTA_EXHAUSTED","status":"RESOURCE_EXHAUSTED"}`), ConditionQuotaExhausted, "RESOURCE_EXHAUSTED"},
		{"suspension beats the sign-in error", classifyRPCError(&acp.RPCError{Code: acp.CodeAuthRequired, Message: "TOS_VIOLATION"}, nil), ConditionAccessSuspended, "TOS_VIOLATION"},
		{"the sign-in error beats quota", classifyRPCError(&acp.RPCError{Code: acp.CodeAuthRequired, Message: "RESOURCE_EXHAUSTED"}, nil), ConditionSignInRequired, ""},
		{"429 in a reply's JSON is text", classifyNotice(`{"code": 429, "meaning": "Too Many Requests"}`), "", ""},
		{"a named code in a reply's JSON stays a notice", classifyNotice(`{"error":{"status":"RESOURCE_EXHAUSTED"}}`), ConditionQuotaExhausted, "RESOURCE_EXHAUSTED"},
		{"429 in text is text", classifyErrorText("request failed with 429"), "", ""},
		{"verification as the whole notice", classifyNotice("VALIDATION_REQUIRED: Verify your account to continue."), ConditionVerificationRequired, "VALIDATION_REQUIRED"},
		{"subscription as the whole notice", classifyNotice("SUBSCRIPTION_REQUIRED"), ConditionSubscriptionRequired, "SUBSCRIPTION_REQUIRED"},
		{"verification sentence alone is text", classifyNotice("Verify your account to continue."), "", ""},
		{"a mention is text", classifyNotice("I handled VALIDATION_REQUIRED in the client."), "", ""},
		{"error text led by a code", classifyErrorText("SUBSCRIPTION_REQUIRED: forbidden"), ConditionSubscriptionRequired, "SUBSCRIPTION_REQUIRED"},
		{"error text that is only a code", classifyErrorText("  VALIDATION_REQUIRED  "), ConditionVerificationRequired, "VALIDATION_REQUIRED"},
		{"error text by a label", classifyErrorText("forbidden: SUBSCRIPTION_REQUIRED"), ConditionSubscriptionRequired, "SUBSCRIPTION_REQUIRED"},
		{"a code after a status and a word", classifyErrorText("403 PERMISSION_DENIED: TOS_VIOLATION"), ConditionAccessSuspended, "TOS_VIOLATION"},
		{"a code after a status label", classifyErrorText("403 Forbidden: TOS_VIOLATION"), ConditionAccessSuspended, "TOS_VIOLATION"},
		{"a code after a wrapping label", classifyErrorText("request failed: VALIDATION_REQUIRED: verify your account"), ConditionVerificationRequired, "VALIDATION_REQUIRED"},
		{"the sentence after a label", classifyErrorText("Error: This service has been disabled in this account for violation of Terms of Service."), ConditionAccessSuspended, "TOS_VIOLATION"},
		{"the sentence after a bracketed label", classifyErrorText("[API Error: This service has been disabled in this account for violation of Terms of Service.]"), ConditionAccessSuspended, "TOS_VIOLATION"},
		{"a code after three chained labels", classifyErrorText("request failed: 403 PERMISSION_DENIED: forbidden: TOS_VIOLATION"), ConditionAccessSuspended, "TOS_VIOLATION"},
		{"a code after four chained labels is text", classifyErrorText("a: b: c: d: TOS_VIOLATION"), "", ""},
		{"a label of four words is not a label", classifyErrorText("the request was refused: TOS_VIOLATION"), "", ""},
		{"a label word with a digit is not a label", classifyErrorText("step2: TOS_VIOLATION"), "", ""},
		{"a code inside a label is text", classifyErrorText("grep TOS_VIOLATION: no match"), "", ""},
		{"a code quoted with no label is text", classifyErrorText("grep TOS_VIOLATION src/"), "", ""},
		{"a code quoted in prose is text", classifyErrorText(`the test asserts "TOS_VIOLATION" is handled`), "", ""},
		{"a command after a label is text", classifyErrorText("tool failed: grep TOS_VIOLATION src/"), "", ""},
		{"a code after a label in a data message", protocolErr("tool failed", `{"error":{"message":"PERMISSION_DENIED: TOS_VIOLATION"}}`), ConditionAccessSuspended, "TOS_VIOLATION"},
		{"the sentence after a label in a data message", protocolErr("tool failed", `{"error":{"message":"Error: This service has been disabled in this account for violation of Terms of Service."}}`), ConditionAccessSuspended, "TOS_VIOLATION"},
		{"a code quoted in the message is text", protocolErr("tool failed: grep TOS_VIOLATION returned 1", `{"error":{"status":"INTERNAL"}}`), "", ""},
		{"a code at the start of the message is typed", protocolErr("TOS_VIOLATION: disabled", `{"error":{"status":"INTERNAL"}}`), ConditionAccessSuspended, "TOS_VIOLATION"},
		{"a code quoted in a data message is text", protocolErr("tool failed", `{"error":{"message":"exit status 1: grep -r VALIDATION_REQUIRED ."}}`), "", ""},
		{"a code at the start of a data message is typed", protocolErr("tool failed", `{"error":{"message":"VALIDATION_REQUIRED: verify your account"}}`), ConditionVerificationRequired, "VALIDATION_REQUIRED"},
		{"the sentence quoted in a data message is text", protocolErr("tool failed", `{"error":{"message":"grep 'This service has been disabled in this account for violation of Terms of Service' returned 1"}}`), "", ""},
		{"the sentence quoted in the message is text", protocolErr("echo 'This service has been disabled in this account for violation of Terms of Service'", ""), "", ""},
		{"a quoted code does not outrank the data", protocolErr("cat TOS_VIOLATION.md", `{"error":{"status":"RESOURCE_EXHAUSTED"}}`), ConditionQuotaExhausted, "RESOURCE_EXHAUSTED"},
		{"error text, not a part of a word", classifyErrorText("VALIDATION_REQUIRED_X"), "", ""},
	} {
		switch {
		case tc.want == "" && tc.got != nil:
			t.Errorf("%s: got %+v, want none", tc.name, tc.got)
		case tc.want != "" && (tc.got == nil || tc.got.Kind != tc.want || tc.got.Code != tc.code):
			t.Errorf("%s: got %+v, want %s %s", tc.name, tc.got, tc.want, tc.code)
		}
	}
	for _, kind := range []ConditionKind{ConditionVerificationRequired, ConditionSubscriptionRequired, ConditionAccessSuspended, ConditionQuotaExhausted} {
		c := newCondition(kind, "X")
		if errors.Is(c, agent.ErrNotAuthenticated) || c.Instruction == "" || strings.Contains(c.Instruction, "://") {
			t.Errorf("%s: condition %+v", kind, c)
		}
	}
}

// TestQuotaResetAt_Table: a reset is read only from the forms it names;
// anything else is no reset, never a guess.
func TestQuotaResetAt_Table(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		text, data, want string
	}{
		{"RESOURCE_EXHAUSTED: You have exhausted your capacity on this model. Resets in 3h 10m.", "", "2026-12-02T13:10:00Z"},
		{"Quota reached; resets in 2 hours and 5 minutes", "", "2026-12-02T12:05:00Z"},
		{"QUOTA_EXHAUSTED: resets in 1d", "", "2026-12-03T10:00:00Z"},
		{"QUOTA_EXHAUSTED: resets in 45s", "", "2026-12-02T10:00:45Z"},
		{"QUOTA_EXHAUSTED: resets at 2026-12-02T18:30:00+01:00.", "", "2026-12-02T17:30:00Z"},
		{"", `{"details":[{"metadata":{"quotaResetTimeStamp":"2026-12-04T00:00:00Z"}}]}`, "2026-12-04T00:00:00Z"},
		{"", `{"details":[{"metadata":{"quotaResetDelay":"90m"}}]}`, "2026-12-02T11:30:00Z"},
		{"Resets in 1h", `{"details":[{"retryDelay":"3.5s"}]}`, "2026-12-02T10:00:03Z"},
		{"QUOTA_EXHAUSTED: resets soon", "", ""},
		{"QUOTA_EXHAUSTED: resets in 400d", "", ""},
		{"QUOTA_EXHAUSTED: resets tomorrow at noon", "", ""},
		{"", `{"retryDelay":"-5s"}`, ""},
		{"", `{"quotaResetTimeStamp":"next week"}`, ""},
		{"", `{"quotaResetTimeStamp":"2001-01-01T00:00:00Z"}`, ""},
		{"", `{"quotaResetTimeStamp":"0001-01-01T00:00:00Z"}`, ""},
		{"", `{"quotaResetTimeStamp":"9999-12-31T23:59:59Z"}`, ""},
		{"", `{"quotaResetTimeStamp":"2027-01-03T10:00:00Z"}`, ""},
		{"", `{"quotaResetTimeStamp":"2026-12-02T09:59:30Z"}`, "2026-12-02T09:59:30Z"},
		{"", `{"quotaResetTimeStamp":"2026-12-02T09:58:00Z"}`, ""},
		{"QUOTA_EXHAUSTED: resets at 2001-01-01T00:00:00Z", "", ""},
		{"QUOTA_EXHAUSTED: resets at 9999-12-31T23:59:59Z", "", ""},
	} {
		if got := quotaResetAt(tc.text, json.RawMessage(tc.data), at); got != tc.want {
			t.Errorf("quotaResetAt(%q, %s) = %q, want %q", tc.text, tc.data, got, tc.want)
		}
	}
}
