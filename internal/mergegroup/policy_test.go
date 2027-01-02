package mergegroup

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/RenseiAI/donmai/internal/testexec"
)

const testCmdAnchor = "python3 scripts/run-ci-tests.py --coverage=coverage.out"

func TestDecisionIsNoRetry(t *testing.T) {
	if Decision != "no-retry" {
		t.Fatalf("Decision = %q, want no-retry", Decision)
	}
	if MaxAttempts != 1 {
		t.Fatalf("MaxAttempts = %d, want 1", MaxAttempts)
	}
}

func TestEventMatrixNeverRetries(t *testing.T) {
	events := []string{EventPush, EventPullRequest, EventMergeGroup}
	for _, event := range events {
		if got := MaxAttemptsFor(event); got != 1 {
			t.Errorf("MaxAttemptsFor(%q) = %d, want 1", event, got)
		}
		if AllowsRetry(event) {
			t.Errorf("AllowsRetry(%q) = true, want false", event)
		}
	}
}

func TestResolveNeverMasksFlake(t *testing.T) {
	cases := []struct {
		name string
		exit []int
		want bool
	}{
		{"fail then pass still fails", []int{1, 0}, false},
		{"fail fail fails", []int{1, 2}, false},
		{"pass passes", []int{0}, true},
		{"empty fails", nil, false},
	}
	for _, tc := range cases {
		got, attempts := Resolve(tc.exit)
		if got != tc.want {
			t.Errorf("%s: Resolve = %v, want %v", tc.name, got, tc.want)
		}
		if len(tc.exit) > 0 && attempts != 1 {
			t.Errorf("%s: attempts = %d, want 1", tc.name, attempts)
		}
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func repoWorkflow(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func repoRunnerScript(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", "run-ci-tests.py"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestValidateWorkflowAcceptsRepoWorkflow(t *testing.T) {
	if err := ValidateWorkflow(repoWorkflow(t)); err != nil {
		t.Fatalf("ValidateWorkflow(repo ci.yml) = %v, want nil", err)
	}
}

func TestValidateWorkflowRejectsRetry(t *testing.T) {
	base := repoWorkflow(t)
	withRetry := strings.Replace(base, "timeout-minutes: 30",
		"timeout-minutes: 30\n      continue-on-error: true", 1)
	err := ValidateWorkflow(withRetry)
	if err == nil {
		t.Fatal("ValidateWorkflow with continue-on-error = nil, want error")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "continue-on-error") {
		t.Fatalf("ValidateWorkflow with continue-on-error = %v, want continue-on-error error", err)
	}
	withAttempts := strings.Replace(base, "timeout-minutes: 30",
		"timeout-minutes: 30\n      max-attempts: 3", 1)
	err = ValidateWorkflow(withAttempts)
	if err == nil {
		t.Fatal("ValidateWorkflow with max-attempts = nil, want error")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "max-attempts") {
		t.Fatalf("ValidateWorkflow with max-attempts = %v, want max-attempts error", err)
	}
}

func TestValidateWorkflowRejectsExitZeroMasking(t *testing.T) {
	base := repoWorkflow(t)
	cases := map[string]string{
		"semicolon-true": strings.Replace(base,
			testCmdAnchor, testCmdAnchor+"; true", 1),
		"semicolon-noop": strings.Replace(base,
			testCmdAnchor, testCmdAnchor+"; :", 1),
		"and-true": strings.Replace(base,
			testCmdAnchor, testCmdAnchor+" && true", 1),
		"exit-single": strings.Replace(base,
			testCmdAnchor, testCmdAnchor+"; exit 0", 1),
		"exit-tab": strings.Replace(base,
			testCmdAnchor, testCmdAnchor+"; exit\t0", 1),
		"exit-double-space": strings.Replace(base,
			testCmdAnchor, testCmdAnchor+"; exit  0", 1),
		"semicolon-bin-true": strings.Replace(base,
			testCmdAnchor, testCmdAnchor+"; /bin/true", 1),
		"semicolon-usr-bin-true": strings.Replace(base,
			testCmdAnchor, testCmdAnchor+"; /usr/bin/true", 1),
		"and-bin-true": strings.Replace(base,
			testCmdAnchor, testCmdAnchor+" && /bin/true", 1),
		"set-plus-e": strings.Replace(base,
			"set -o pipefail\n          "+testCmdAnchor,
			"set -o pipefail\n          set +e\n          "+testCmdAnchor, 1),
	}
	for name, txt := range cases {
		if txt == base {
			t.Fatalf("case %s: insertion anchor not found", name)
		}
		if err := ValidateWorkflow(txt); err == nil {
			t.Errorf("ValidateWorkflow(%s) = nil, want error", name)
		}
	}
}

func TestValidateWorkflowRejectsPipeMasking(t *testing.T) {
	base := repoWorkflow(t)
	cases := map[string]string{
		"pipe-cat": strings.Replace(base, "timeout-minutes: 30",
			"timeout-minutes: 30\n      - name: Extra pipe\n        run: "+testCmdAnchor+" | cat", 1),
		"pipe-tee": strings.Replace(base, "timeout-minutes: 30",
			"timeout-minutes: 30\n      - name: Extra pipe\n        run: go test -race -coverprofile=coverage.out ./... | tee out.log", 1),
	}
	for name, txt := range cases {
		if err := ValidateWorkflow(txt); err == nil {
			t.Errorf("ValidateWorkflow(%s) = nil, want error", name)
		}
	}
}

func TestValidateWorkflowRejectsAlwaysRerun(t *testing.T) {
	base := repoWorkflow(t)
	withRerun := strings.Replace(base, "timeout-minutes: 30",
		"timeout-minutes: 30\n      - name: Follow-up checks\n        if: always()\n        run: "+testCmdAnchor, 1)
	if err := ValidateWorkflow(withRerun); err == nil {
		t.Fatal("ValidateWorkflow with if: always() rerun = nil, want error")
	}
	// cancelled() does not run after a failure, so it must stay allowed.
	withCancelled := strings.Replace(base, "timeout-minutes: 30",
		"timeout-minutes: 30\n      - name: Cleanup\n        if: cancelled()\n        run: echo cleanup", 1)
	if err := ValidateWorkflow(withCancelled); err != nil {
		t.Fatalf("ValidateWorkflow with if: cancelled() cleanup = %v, want nil", err)
	}
}

func TestValidateWorkflowRejectsMakeTestRerun(t *testing.T) {
	base := repoWorkflow(t)
	cases := map[string]string{
		"failure-make-test": strings.Replace(base, "timeout-minutes: 30",
			"timeout-minutes: 30\n      - name: Follow-up checks\n        if: failure()\n        run: make test", 1),
		"always-make-test": strings.Replace(base, "timeout-minutes: 30",
			"timeout-minutes: 30\n      - name: Follow-up checks\n        if: always()\n        run: make test", 1),
	}
	for name, txt := range cases {
		if err := ValidateWorkflow(txt); err == nil {
			t.Errorf("ValidateWorkflow(%s) = nil, want error", name)
		}
	}
}

func TestValidateWorkflowRejectsConfinementRunRemoval(t *testing.T) {
	base := repoWorkflow(t)
	macosRun := "go test -race -count=1 -timeout 15m -v ./runtime/confinement/..."
	if !strings.Contains(base, macosRun) {
		t.Fatalf("repo workflow missing macos run %q", macosRun)
	}
	withoutMacosRun := strings.Replace(base, macosRun, "echo holding-for-macos", 1)
	if err := ValidateWorkflow(withoutMacosRun); err == nil {
		t.Error("ValidateWorkflow without macos confinement run = nil, want error")
	}
	linuxRun := "go test -race -count=1 -timeout 15m -v -run 'TestLinux_|TestLandlockStage_|TestLandlockRuleset_|TestCheck_' ./runtime/confinement/"
	if !strings.Contains(base, linuxRun) {
		t.Fatalf("repo workflow missing linux run %q", linuxRun)
	}
	withoutLinuxRun := strings.Replace(base, linuxRun, "echo holding-for-linux", 1)
	if err := ValidateWorkflow(withoutLinuxRun); err == nil {
		t.Error("ValidateWorkflow without linux confinement run = nil, want error")
	}
}

func TestValidateWorkflowRejectsFailureRerun(t *testing.T) {
	base := repoWorkflow(t)
	// Neutral step name: no retry/attempt word, only if: failure() + runner.
	withRerun := strings.Replace(base, "timeout-minutes: 30",
		"timeout-minutes: 30\n      - name: Follow-up checks\n        if: failure()\n        run: "+testCmdAnchor, 1)
	if err := ValidateWorkflow(withRerun); err == nil {
		t.Fatal("ValidateWorkflow with if: failure() rerun = nil, want error")
	}
}

func TestValidateWorkflowRejectsJobLevelRerun(t *testing.T) {
	base := repoWorkflow(t)
	// A rerun job gated on failure()/always() re-executes the suite even
	// though the condition sits at job level, away from any test chunk.
	cases := map[string]string{
		"failure-needs": base + "\n  rerun-tests:\n    needs: test\n    if: failure()\n    runs-on: ubuntu-latest\n    steps:\n      - name: Rerun tests\n        run: go test -race ./...\n",
		"always-needs":  base + "\n  rerun-tests:\n    needs: test\n    if: always()\n    runs-on: ubuntu-latest\n    steps:\n      - name: Rerun tests\n        run: go test -race ./...\n",
	}
	for name, txt := range cases {
		if err := ValidateWorkflow(txt); err == nil {
			t.Errorf("ValidateWorkflow(%s) = nil, want error", name)
		}
	}
}

func TestValidateWorkflowRejectsSetPlusAnywhere(t *testing.T) {
	base := repoWorkflow(t)
	// `set +` disarms errexit wherever it sits, even in a step that never
	// names the suite and even with non-single spacing.
	cases := map[string]string{
		"set-plus-e-alone": strings.Replace(base, "timeout-minutes: 30",
			"timeout-minutes: 30\n      - name: Loosen shell\n        run: set +e", 1),
		"set-plus-double-space": strings.Replace(base, "timeout-minutes: 30",
			"timeout-minutes: 30\n      - name: Loosen shell\n        run: set  +e", 1),
	}
	for name, txt := range cases {
		if err := ValidateWorkflow(txt); err == nil {
			t.Errorf("ValidateWorkflow(%s) = nil, want error", name)
		}
	}
}

func TestValidateWorkflowRejectsDisabledJobOrStep(t *testing.T) {
	base := repoWorkflow(t)
	cases := map[string]string{
		// Job-level gate: the whole test job never runs.
		"job-level-false": strings.Replace(base, "  test:\n",
			"  test:\n    if: ${{ false }}\n", 1),
		"job-level-literal": strings.Replace(base, "  test:\n",
			"  test:\n    if: false\n", 1),
		// Step-level gate: the coverage step never runs.
		"step-level-false": strings.Replace(base, "      - name: Test\n",
			"      - name: Test\n        if: ${{ false }}\n", 1),
	}
	for name, txt := range cases {
		if txt == base {
			t.Fatalf("case %s: insertion anchor not found", name)
		}
		if err := ValidateWorkflow(txt); err == nil {
			t.Errorf("ValidateWorkflow(%s) = nil, want error", name)
		}
	}
}

func TestValidateWorkflowRejectsCoverageRunFilter(t *testing.T) {
	base := repoWorkflow(t)
	cases := map[string]string{
		"run-no-match": strings.Replace(base,
			testCmdAnchor, testCmdAnchor+" -run '^DoesNotExist$'", 1),
		"run-equals": strings.Replace(base,
			testCmdAnchor, testCmdAnchor+" -run='^DoesNotExist$'", 1),
		"skip-all": strings.Replace(base,
			testCmdAnchor, testCmdAnchor+" -skip '.*'", 1),
	}
	for name, txt := range cases {
		if txt == base {
			t.Fatalf("case %s: insertion anchor not found", name)
		}
		if err := ValidateWorkflow(txt); err == nil {
			t.Errorf("ValidateWorkflow(%s) = nil, want error", name)
		}
	}
}

func TestValidateSplit(t *testing.T) {
	base := repoWorkflow(t)
	if err := ValidateSplit(base); err != nil {
		t.Fatal(err)
	}
	const testStep = "      - name: Test\n"
	const covStep = "      - name: Coverage summary\n"
	for name, change := range map[string][2]string{
		"runner command removed":      {testCmdAnchor + ` \`, `echo skipped \`},
		"test summary pipe removed":   {`| python3 scripts/test-summary.py "all packages (${SPLIT_PACKAGES} split)"`, `| cat`},
		"coverage summary removed":    {`run: go tool cover -func=coverage.out`, `run: echo done`},
		"pattern changed for a step":  {testStep, testStep + "        env:\n          SPLIT_TESTS: ^TestA\n"},
		"packages changed in a shell": {"          " + testCmdAnchor, "          SPLIT_PACKAGES=./runner\n          " + testCmdAnchor},
		"test step not in the queue":  {testStep, testStep + "        if: github.event_name == 'pull_request'\n"},
		"coverage not in the queue":   {covStep, covStep + "        if: github.event_name == 'pull_request'\n"},
		"job not in the queue":        {"    runs-on: ubuntu-24.04\n", "    runs-on: ubuntu-24.04\n    if: github.event_name == 'pull_request'\n"},
		"runner command commented":    {"          " + testCmdAnchor, "          # " + testCmdAnchor},
	} {
		broken := strings.Replace(base, change[0], change[1], 1)
		if broken == base {
			t.Errorf("%s: %q is not in the workflow", name, change[0])
		} else if err := ValidateSplit(broken); err == nil {
			t.Errorf("%s: accepted", name)
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
}

func TestValidateRunnerScript(t *testing.T) {
	base := repoRunnerScript(t)
	if err := ValidateRunnerScript(base); err != nil {
		t.Fatalf("ValidateRunnerScript(repo run-ci-tests.py) = %v, want nil", err)
	}
	for name, change := range map[string][2]string{
		"drops module discovery":          {`"./..."`, `"./daemon"`},
		"drops race detector":             {`"go", "test", "-race", "-p", "1"`, `"go", "test", "-p", "1"`},
		"drops run filter":                {`"-run", unit.run_pattern`, `"-v"`},
		"drops skip filter":               {`"-skip", unit.skip_pattern`, `"-v"`},
		"drops split filter builder":      {`build_split_part_filters`, `raw_split_filters`},
		"drops SPLIT_PACKAGES read":       {`os.environ.get("SPLIT_PACKAGES"`, `os.environ.get("OTHER_PACKAGES"`},
		"drops SPLIT_TESTS read":          {`os.environ.get("SPLIT_TESTS"`, `os.environ.get("OTHER_TESTS"`},
		"drops coverprofile":              {`f"-coverprofile={cov_path}"`, `"-v"`},
		"drops missing coverage check":    {`ran tests but produced no coverage profile`, `ignored`},
		"masks failure exit":              {`if failed or merge_rc != 0:`, `if False:`},
		"adds retry logic":                {`if failed or merge_rc != 0:`, `retry = True\n        if failed or merge_rc != 0:`},
		"hardcodes SPLIT_TESTS":           {`DEFAULT_SLOTS = 4`, `SPLIT_TESTS = "^TestA"\nDEFAULT_SLOTS = 4`},
		"reintroduces test2json":          {`DEFAULT_SLOTS = 4`, `WRAPPER = "test2json"\nDEFAULT_SLOTS = 4`},
		"reintroduces direct test binary": {`DEFAULT_SLOTS = 4`, `FLAG = "-test.run=^TestA"\nDEFAULT_SLOTS = 4`},
		"reintroduces go test -c":         {`DEFAULT_SLOTS = 4`, `COMPILE = "-c"\nDEFAULT_SLOTS = 4`},
	} {
		broken := strings.ReplaceAll(base, change[0], change[1])
		if broken == base {
			t.Errorf("%s: %q is not in run-ci-tests.py", name, change[0])
		} else if err := ValidateRunnerScript(broken); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRunCITestsScriptEndToEnd(t *testing.T) {
	root := repoRoot(t)
	runnerPath := filepath.Join(root, "scripts", "run-ci-tests.py")
	summaryPath := filepath.Join(root, "scripts", "test-summary.py")

	modDir := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(modDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("go.mod", "module example.com/citestprobe\n\ngo 1.24\n")
	writeFile("alpha/alpha.go", "package alpha\nfunc Add(a, b int) int { return a + b }\n")
	writeFile("alpha/alpha_test.go", `package alpha
import "testing"
func TestAddOne(t *testing.T) { if Add(1, 2) != 3 { t.Fatal("bad") } }
func TestAddTwo(t *testing.T) { if Add(2, 3) != 5 { t.Fatal("bad") } }
`)
	writeFile("beta/beta.go", "package beta\nfunc Mul(a, b int) int { return a * b }\n")
	writeFile("beta/beta_test.go", `package beta
import "testing"
func TestMul(t *testing.T) { if Mul(3, 4) != 12 { t.Fatal("bad") } }
`)
	writeFile("notest/notest.go", "package notest\nfunc Unused() int { return 7 }\n")
	writeFile("splitpkg/split.go", `package splitpkg
func Low() int { return 1 }
func Mid() int { return 2 }
func High() int { return 3 }
`)
	writeFile("splitpkg/split_test.go", `package splitpkg
import "testing"
func TestAlpha(t *testing.T) { if Low() != 1 { t.Fatal("bad") } }
func TestBeta(t *testing.T) { if Mid() != 2 { t.Fatal("bad") } }
func TestZeta(t *testing.T) { if High() != 3 { t.Fatal("bad") } }
`)

	runUnified := func(extraEnv ...string) (string, error) {
		covOut := filepath.Join(modDir, "coverage.out")
		//nolint:gosec // G204: test invokes repo script with controlled args
		cmd := exec.Command("python3", runnerPath, "--coverage="+covOut, "--slots=4", "--batch-size=2")
		cmd.Dir = modDir
		cmd.Env = append(os.Environ(), "GOWORK=off")
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// 1. Passing run: verify exact test count and atomic coverage parity.
	rawJSON, err := runUnified("SPLIT_PACKAGES=./splitpkg", "SPLIT_TESTS=^Test[A-O]")
	if err != nil {
		t.Fatalf("unified runner failed: %v\n%s", err, rawJSON)
	}
	//nolint:gosec // G204: test invokes repo test-summary.py
	sumCmd := exec.Command("python3", summaryPath, "probe")
	sumCmd.Stdin = strings.NewReader(rawJSON)
	sumOut, err := sumCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("test-summary.py failed: %v\n%s", err, sumOut)
	}
	if !strings.Contains(string(sumOut), "totals: 6 passed, 0 failed, 0 skipped across 5 packages") {
		t.Fatalf("unexpected summary totals:\n%s", sumOut)
	}

	covData, err := os.ReadFile(filepath.Join(modDir, "coverage.out"))
	if err != nil {
		t.Fatalf("missing merged coverage.out: %v", err)
	}
	if !strings.HasPrefix(string(covData), "mode: atomic\n") {
		t.Fatalf("coverage.out header = %q, want mode: atomic", strings.SplitN(string(covData), "\n", 2)[0])
	}
	//nolint:gosec // G204: fixed go tool cover command on test temp dir
	covCmd := exec.Command("go", "tool", "cover", "-func="+filepath.Join(modDir, "coverage.out"))
	covCmd.Dir = modDir
	covCmd.Env = append(os.Environ(), "GOWORK=off")
	covSummary, err := covCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go tool cover failed: %v\n%s", err, covSummary)
	}
	totalRe := regexp.MustCompile(`total:\s+\(statements\)\s+([0-9.]+%)`)
	unifiedMatch := totalRe.FindStringSubmatch(string(covSummary))
	if unifiedMatch == nil {
		t.Fatalf("go tool cover output missing total line:\n%s", covSummary)
	}
	// 5 of 6 functions are covered (notest.Unused is uncovered) -> 83.3%.
	if unifiedMatch[1] != "83.3%" {
		t.Fatalf("merged coverage = %s, want 83.3%%\n%s", unifiedMatch[1], covSummary)
	}

	// 1b. Overlapping SPLIT_TESTS patterns: TestAlpha matches both pattern 1 and
	// pattern 2, so it must still execute once when part 2 skips earlier parts.
	overlapJSON, err := runUnified("SPLIT_PACKAGES=./splitpkg", "SPLIT_TESTS=^TestAlpha ^Test[A-O]")
	if err != nil {
		t.Fatalf("overlapping split run failed: %v\n%s", err, overlapJSON)
	}
	//nolint:gosec // G204: test invokes repo test-summary.py
	overlapSumCmd := exec.Command("python3", summaryPath, "overlap-probe")
	overlapSumCmd.Stdin = strings.NewReader(overlapJSON)
	overlapSumOut, err := overlapSumCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("test-summary.py failed on overlap run: %v\n%s", err, overlapSumOut)
	}
	if !strings.Contains(string(overlapSumOut), "totals: 6 passed, 0 failed, 0 skipped across 6 packages") {
		t.Fatalf("overlapping split summary totals mismatch:\n%s", overlapSumOut)
	}
	alphaPasses := 0
	for _, line := range strings.Split(overlapJSON, "\n") {
		var ev struct {
			Action string `json:"Action"`
			Test   string `json:"Test"`
		}
		if json.Unmarshal([]byte(line), &ev) == nil && ev.Action == "pass" && ev.Test == "TestAlpha" {
			alphaPasses++
		}
	}
	if alphaPasses != 1 {
		t.Fatalf("TestAlpha passed %d times under overlapping SPLIT_TESTS, want exactly 1:\n%s", alphaPasses, overlapJSON)
	}

	// 2. Fail-closed on missing or invalid split env vars.
	if _, err := runUnified("SPLIT_PACKAGES=", "SPLIT_TESTS=^Test[A-O]"); err == nil {
		t.Error("empty SPLIT_PACKAGES succeeded, want error")
	}
	if _, err := runUnified("SPLIT_PACKAGES=./splitpkg", "SPLIT_TESTS="); err == nil {
		t.Error("empty SPLIT_TESTS succeeded, want error")
	}
	if _, err := runUnified("SPLIT_PACKAGES=./doesnotexist", "SPLIT_TESTS=^Test[A-O]"); err == nil {
		t.Error("unknown SPLIT_PACKAGES succeeded, want error")
	}

	// 3. Failure in split part 2 must exit non-zero (no retry, no masking).
	writeFile("splitpkg/split_test.go", `package splitpkg
import "testing"
func TestAlpha(t *testing.T) { if Low() != 1 { t.Fatal("bad") } }
func TestBeta(t *testing.T) { if Mid() != 2 { t.Fatal("bad") } }
func TestZeta(t *testing.T) { t.Fatal("intentional part 2 failure") }
`)
	if out, err := runUnified("SPLIT_PACKAGES=./splitpkg", "SPLIT_TESTS=^Test[A-O]"); err == nil {
		t.Fatalf("part 2 failure succeeded, want non-zero:\n%s", out)
	}

	// 4. Failure in non-split package must exit non-zero.
	writeFile("splitpkg/split_test.go", `package splitpkg
import "testing"
func TestAlpha(t *testing.T) { if Low() != 1 { t.Fatal("bad") } }
func TestBeta(t *testing.T) { if Mid() != 2 { t.Fatal("bad") } }
func TestZeta(t *testing.T) { if High() != 3 { t.Fatal("bad") } }
`)
	writeFile("alpha/alpha_test.go", `package alpha
import "testing"
func TestAddOne(t *testing.T) { t.Fatal("intentional non-split failure") }
func TestAddTwo(t *testing.T) { if Add(2, 3) != 5 { t.Fatal("bad") } }
`)
	if out, err := runUnified("SPLIT_PACKAGES=./splitpkg", "SPLIT_TESTS=^Test[A-O]"); err == nil {
		t.Fatalf("non-split failure succeeded, want non-zero:\n%s", out)
	}
}

func TestValidateWorkflowRejectsMultilineLoopRetry(t *testing.T) {
	base := repoWorkflow(t)
	multilineLoop := "for i in 1 2\ndo\n  if " + testCmdAnchor + "; then break; fi\ndone"
	cases := map[string]string{
		"multiline-for-do": strings.Replace(base,
			testCmdAnchor, multilineLoop, 1),
		"cond-make-rerun": strings.Replace(base, "timeout-minutes: 30",
			"timeout-minutes: 30\n      - name: Follow-up checks\n        run: if ! make test; then make test; fi", 1),
	}
	for name, txt := range cases {
		if txt == base {
			t.Fatalf("case %s: insertion anchor not found", name)
		}
		if err := ValidateWorkflow(txt); err == nil {
			t.Errorf("ValidateWorkflow(%s) = nil, want error", name)
		}
	}
}

func TestValidateWorkflowRejectsFakePipefail(t *testing.T) {
	base := repoWorkflow(t)
	withEcho := strings.Replace(base,
		"set -o pipefail\n          "+testCmdAnchor,
		"echo pipefail\n          "+testCmdAnchor, 1)
	if withEcho == base {
		t.Fatal("insertion anchor not found")
	}
	if err := ValidateWorkflow(withEcho); err == nil {
		t.Fatal("ValidateWorkflow with echo pipefail = nil, want error")
	}
}

func TestValidateWorkflowRejectsPipeOrFallback(t *testing.T) {
	base := repoWorkflow(t)
	cases := map[string]string{
		"or-true": strings.Replace(base,
			testCmdAnchor, testCmdAnchor+" || true", 1),
		"or-rerun": strings.Replace(base,
			testCmdAnchor, testCmdAnchor+" || "+testCmdAnchor, 1),
	}
	for name, txt := range cases {
		if txt == base {
			t.Fatalf("case %s: insertion anchor not found", name)
		}
		if err := ValidateWorkflow(txt); err == nil {
			t.Errorf("ValidateWorkflow(%s) = nil, want error", name)
		}
	}
}

func TestValidateWorkflowRejectsRepeatedSuite(t *testing.T) {
	base := repoWorkflow(t)
	twice := strings.Replace(base,
		testCmdAnchor, testCmdAnchor+"\n          go test -race ./...", 1)
	if twice == base {
		t.Fatal("insertion anchor not found")
	}
	if err := ValidateWorkflow(twice); err == nil {
		t.Fatal("ValidateWorkflow with repeated suite = nil, want error")
	}
}

func TestValidateWorkflowRejectsEchoOnlyCoverage(t *testing.T) {
	base := repoWorkflow(t)
	echoOnly := strings.Replace(base,
		testCmdAnchor, "echo "+testCmdAnchor, 1)
	if echoOnly == base {
		t.Fatal("insertion anchor not found")
	}
	if err := ValidateWorkflow(echoOnly); err == nil {
		t.Fatal("ValidateWorkflow with echo-only coverage = nil, want error")
	}
}

func TestValidateWorkflowRejectsMissingDecision(t *testing.T) {
	base := repoWorkflow(t)
	stripped := strings.ReplaceAll(base, Marker, "")
	if err := ValidateWorkflow(stripped); err == nil {
		t.Fatal("ValidateWorkflow without decision marker = nil, want error")
	}
}

func TestValidateWorkflowRejectsMissingCoverage(t *testing.T) {
	base := repoWorkflow(t)
	stripped := strings.ReplaceAll(base, Inventory[0].Snippet, "removed-coverage")
	if err := ValidateWorkflow(stripped); err == nil {
		t.Fatal("ValidateWorkflow without coverage snippet = nil, want error")
	}
}

func TestValidateWorkflowRejectsMissingTrigger(t *testing.T) {
	base := repoWorkflow(t)
	stripped := strings.ReplaceAll(base, "merge_group:", "removed-trigger:")
	if err := ValidateWorkflow(stripped); err == nil {
		t.Fatal("ValidateWorkflow without merge_group trigger = nil, want error")
	}
}

func TestValidateWorkflowRejectsRetryAction(t *testing.T) {
	base := repoWorkflow(t)
	withAction := strings.Replace(base, "timeout-minutes: 30",
		"timeout-minutes: 30\n      - uses: nick-fields/retry@v3", 1)
	if err := ValidateWorkflow(withAction); err == nil {
		t.Fatal("ValidateWorkflow with retry action = nil, want error")
	}
}

func TestValidateWorkflowRejectsRelocatedCoverage(t *testing.T) {
	base := repoWorkflow(t)
	removed := strings.Replace(base, Inventory[0].Snippet, "removed-coverage", 1)
	relocated := removed + "\n  extra-holder:\n    runs-on: ubuntu-latest\n    steps:\n      - run: " + Inventory[0].Snippet + "\n"
	if err := ValidateWorkflow(relocated); err == nil {
		t.Fatal("ValidateWorkflow with relocated coverage = nil, want error")
	}
}

func TestValidateWorkflowRejectsShadowBypasses(t *testing.T) {
	base := repoWorkflow(t)
	cases := map[string]string{
		"commented-trigger": strings.Replace(base, "  merge_group:", "  # merge_group:", 1),
		"disabled-confinement": strings.ReplaceAll(
			base, "live_darwin_test.go", "# live_darwin_test.go",
		),
		"expression-continue-on-error": strings.Replace(base, "timeout-minutes: 30",
			"timeout-minutes: 30\n      continue-on-error: ${{ true }}", 1),
		"shell-retry": strings.Replace(base,
			testCmdAnchor,
			"for i in 1 2; do "+testCmdAnchor+" && break; sleep 1; done", 1),
	}
	for name, txt := range cases {
		if err := ValidateWorkflow(txt); err == nil {
			t.Errorf("ValidateWorkflow(%s) = nil, want error", name)
		}
	}
}

func writeProbeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func envWithout(base []string, drop ...string) []string {
	skip := make(map[string]bool, len(drop))
	for _, k := range drop {
		skip[k] = true
	}
	out := make([]string, 0, len(base))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if skip[k] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func TestRunCITestsFailsWhenSplitPartKilled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix signal test")
	}
	root := repoRoot(t)
	runnerPath := filepath.Join(root, "scripts", "run-ci-tests.py")
	summaryPath := filepath.Join(root, "scripts", "test-summary.py")
	modDir := writeProbeModule(t, map[string]string{
		"go.mod":     "module example.com/killprobe\n\ngo 1.24\n",
		"alpha/a.go": "package alpha\nfunc A() int { return 1 }\n",
		"alpha/a_test.go": `package alpha
import "testing"
func TestAlpha(t *testing.T) { if A() != 1 { t.Fatal("bad") } }
`,
		"splitpkg/s.go": "package splitpkg\nfunc Low() int { return 1 }\nfunc High() int { return 2 }\n",
		"splitpkg/s_test.go": `package splitpkg
import (
	"os"
	"syscall"
	"testing"
	"time"
)
func TestAlpha(t *testing.T) { if Low() != 1 { t.Fatal("bad") } }
func TestZeta(t *testing.T) {
	if High() != 2 {
		t.Fatal("bad")
	}
	_ = syscall.Kill(os.Getppid(), syscall.SIGKILL)
	time.Sleep(time.Second)
	t.Log("parent-not-killed")
}
`,
	})
	covOut := filepath.Join(modDir, "coverage.out")
	//nolint:gosec // G204: test invokes repo script with controlled args
	cmd := exec.Command("python3", runnerPath, "--coverage="+covOut, "--slots=2", "--batch-size=2")
	cmd.Dir = modDir
	cmd.Env = append(os.Environ(), "GOWORK=off", "SPLIT_PACKAGES=./splitpkg", "SPLIT_TESTS=^Test[A-O]")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("killed split part succeeded (exit 0), want non-zero:\n%s", out)
	}
	if strings.Contains(string(out), "parent-not-killed") {
		t.Fatalf("parent go test process survived SIGKILL:\n%s", out)
	}

	const part1Pkg = "example.com/killprobe/splitpkg (part 1)"
	const part2Pkg = "example.com/killprobe/splitpkg (part 2)"
	var sawPart1Pass, sawPart2PkgFail, sawZetaDone bool
	for _, rawLine := range strings.Split(string(out), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev struct {
			Action  string `json:"Action"`
			Package string `json:"Package"`
			Test    string `json:"Test"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		if ev.Package == part1Pkg && ev.Test == "" && ev.Action == "pass" {
			sawPart1Pass = true
		}
		if ev.Package == part2Pkg && ev.Test == "" && ev.Action == "fail" {
			sawPart2PkgFail = true
		}
		if ev.Package == part2Pkg && ev.Test == "TestZeta" && (ev.Action == "pass" || ev.Action == "fail") {
			sawZetaDone = true
		}
	}
	if !sawPart1Pass {
		t.Fatalf("expected package pass event for %q:\n%s", part1Pkg, out)
	}
	if !sawPart2PkgFail {
		t.Fatalf("expected synthetic package fail event for %q:\n%s", part2Pkg, out)
	}
	if sawZetaDone {
		t.Fatalf("TestZeta finished normally instead of its parent go test being killed:\n%s", out)
	}

	summaryFile := filepath.Join(t.TempDir(), "step-summary.md")
	//nolint:gosec // G204: invokes repo test-summary.py with controlled args
	sumCmd := exec.Command("python3", summaryPath, "killprobe")
	sumCmd.Stdin = strings.NewReader(string(out))
	sumCmd.Env = append(envWithout(os.Environ(), "GITHUB_STEP_SUMMARY"), "GITHUB_STEP_SUMMARY="+summaryFile)
	sumOut, sumErr := sumCmd.CombinedOutput()
	if sumErr == nil {
		t.Fatalf("test-summary.py exited 0 on killed split part, want non-zero:\n%s", sumOut)
	}
	sumBytes, readErr := os.ReadFile(summaryFile)
	if readErr != nil {
		t.Fatalf("read step summary: %v", readErr)
	}
	if !strings.Contains(string(sumBytes), "`"+part2Pkg+"`") {
		t.Fatalf("step summary missing killed split part %q:\n%s", part2Pkg, sumBytes)
	}
}

func TestRunCITestsFailsOnMissingPackageEndEventAndTruncatedJSON(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell shim / syscall test")
	}
	root := repoRoot(t)
	runnerPath := filepath.Join(root, "scripts", "run-ci-tests.py")
	summaryPath := filepath.Join(root, "scripts", "test-summary.py")
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("look up go binary: %v", err)
	}

	runSummary := func(rawJSON string) (stdout, summary string, exitErr error) {
		t.Helper()
		summaryFile := filepath.Join(t.TempDir(), "step-summary.md")
		//nolint:gosec // G204: invokes repo test-summary.py with controlled args
		sumCmd := exec.Command("python3", summaryPath, "probe")
		sumCmd.Stdin = strings.NewReader(rawJSON)
		sumCmd.Env = append(envWithout(os.Environ(), "GITHUB_STEP_SUMMARY"), "GITHUB_STEP_SUMMARY="+summaryFile)
		outBytes, runErr := sumCmd.CombinedOutput()
		sumBytes, readErr := os.ReadFile(summaryFile)
		if readErr != nil {
			t.Fatalf("read step summary: %v (stdout:\n%s)", readErr, outBytes)
		}
		return string(outBytes), string(sumBytes), runErr
	}

	t.Run("zero-exit without terminal package event", func(t *testing.T) {
		modDir := writeProbeModule(t, map[string]string{
			"go.mod":     "module example.com/silentprobe\n\ngo 1.24\n",
			"alpha/a.go": "package alpha\nfunc A() int { return 1 }\n",
			"alpha/a_test.go": `package alpha
import "testing"
func TestAlpha(t *testing.T) { if A() != 1 { t.Fatal("bad") } }
`,
			"splitpkg/s.go": "package splitpkg\nfunc S() int { return 1 }\n",
			"splitpkg/s_test.go": `package splitpkg
import "testing"
func TestAlpha(t *testing.T) { if S() != 1 { t.Fatal("bad") } }
func TestZeta(t *testing.T) { if S() != 1 { t.Fatal("bad") } }
`,
		})
		shimDir := t.TempDir()
		shimPath := filepath.Join(shimDir, "go")
		shim := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "test" ]; then
  for arg in "$@"; do
    case "$arg" in
      example.com/silentprobe/alpha)
        printf '{"Action":"start","Package":"example.com/silentprobe/alpha"}\n'
        exit 0
        ;;
    esac
  done
fi
exec %q "$@"
`, realGo)
		if err := testexec.WriteFile(shimPath, []byte(shim), 0o700); err != nil { //nolint:gosec // G306: a test command; it needs the exec bit.
			t.Fatal(err)
		}
		covOut := filepath.Join(modDir, "coverage.out")
		//nolint:gosec // G204: test invokes repo script with controlled args
		cmd := exec.Command("python3", runnerPath, "--coverage="+covOut, "--slots=2", "--batch-size=2")
		cmd.Dir = modDir
		cmd.Env = append(
			envWithout(os.Environ(), "PATH"),
			"PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"GOWORK=off",
			"SPLIT_PACKAGES=./splitpkg",
			"SPLIT_TESTS=^Test[A-O]",
		)
		out, runErr := cmd.CombinedOutput()
		if runErr == nil {
			t.Fatalf("runner exited 0 when alpha emitted no terminal event:\n%s", out)
		}
		if !strings.Contains(string(out), "produced no terminal go test event") {
			t.Fatalf("missing diagnostic for missing terminal event:\n%s", out)
		}
		_, summary, sumErr := runSummary(string(out))
		if sumErr == nil {
			t.Fatalf("test-summary.py exited 0 on missing terminal package event:\n%s", out)
		}
		if !strings.Contains(summary, "`example.com/silentprobe/alpha`") {
			t.Fatalf("step summary missing failed package alpha:\n%s", summary)
		}
	})

	t.Run("syscall Exit(0) inside test", func(t *testing.T) {
		modDir := writeProbeModule(t, map[string]string{
			"go.mod":     "module example.com/sysexitprobe\n\ngo 1.24\n",
			"alpha/a.go": "package alpha\nfunc A() int { return 1 }\n",
			"alpha/a_test.go": `package alpha
import (
	"syscall"
	"testing"
)
func TestAlpha(t *testing.T) {
	if A() != 1 {
		t.Fatal("bad")
	}
	syscall.Exit(0)
}
`,
			"splitpkg/s.go": "package splitpkg\nfunc S() int { return 1 }\n",
			"splitpkg/s_test.go": `package splitpkg
import "testing"
func TestAlpha(t *testing.T) { if S() != 1 { t.Fatal("bad") } }
func TestZeta(t *testing.T) { if S() != 1 { t.Fatal("bad") } }
`,
		})
		covOut := filepath.Join(modDir, "coverage.out")
		//nolint:gosec // G204: test invokes repo script with controlled args
		cmd := exec.Command("python3", runnerPath, "--coverage="+covOut, "--slots=2", "--batch-size=2")
		cmd.Dir = modDir
		cmd.Env = append(os.Environ(), "GOWORK=off", "SPLIT_PACKAGES=./splitpkg", "SPLIT_TESTS=^Test[A-O]")
		out, runErr := cmd.CombinedOutput()
		if runErr == nil {
			t.Fatalf("runner exited 0 when test called syscall.Exit(0):\n%s", out)
		}
		_, summary, sumErr := runSummary(string(out))
		if sumErr == nil {
			t.Fatalf("test-summary.py exited 0 on syscall.Exit(0):\n%s", out)
		}
		if !strings.Contains(summary, "`example.com/sysexitprobe/alpha`") {
			t.Fatalf("step summary missing failed package alpha:\n%s", summary)
		}
	})

	t.Run("truncated JSON line gets newline before synthetic fail", func(t *testing.T) {
		modDir := writeProbeModule(t, map[string]string{
			"go.mod":        "module example.com/truncprobe\n\ngo 1.24\n",
			"splitpkg/s.go": "package splitpkg\nfunc S() int { return 1 }\n",
			"splitpkg/s_test.go": `package splitpkg
import "testing"
func TestAlpha(t *testing.T) { if S() != 1 { t.Fatal("bad") } }
func TestZeta(t *testing.T) { if S() != 1 { t.Fatal("bad") } }
`,
		})
		shimDir := t.TempDir()
		shimPath := filepath.Join(shimDir, "go")
		shim := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "test" ]; then
  for arg in "$@"; do
    if [ "$arg" = "^Test[A-O]" ]; then
      printf '{"Action":"output","Package":"example.com/truncprobe/splitpkg","Output":"cut-off'
      exit 137
    fi
  done
fi
exec %q "$@"
`, realGo)
		if err := testexec.WriteFile(shimPath, []byte(shim), 0o700); err != nil { //nolint:gosec // G306: a test command; it needs the exec bit.
			t.Fatal(err)
		}
		covOut := filepath.Join(modDir, "coverage.out")
		//nolint:gosec // G204: test invokes repo script with controlled args
		cmd := exec.Command("python3", runnerPath, "--coverage="+covOut, "--slots=2", "--batch-size=2")
		cmd.Dir = modDir
		cmd.Env = append(
			envWithout(os.Environ(), "PATH"),
			"PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"GOWORK=off",
			"SPLIT_PACKAGES=./splitpkg",
			"SPLIT_TESTS=^Test[A-O]",
		)
		out, runErr := cmd.CombinedOutput()
		if runErr == nil {
			t.Fatalf("runner exited 0 on truncated JSON failure:\n%s", out)
		}

		const wantPkg = "example.com/truncprobe/splitpkg (part 1)"
		sawCleanFail := false
		for _, rawLine := range strings.Split(string(out), "\n") {
			line := strings.TrimSpace(rawLine)
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var ev struct {
				Action  string `json:"Action"`
				Package string `json:"Package"`
				Test    string `json:"Test"`
			}
			if json.Unmarshal([]byte(line), &ev) == nil && ev.Package == wantPkg && ev.Test == "" && ev.Action == "fail" {
				sawCleanFail = true
			}
		}
		if !sawCleanFail {
			t.Fatalf("synthetic fail event was glued to truncated JSON line or missing:\n%s", out)
		}
		_, summary, sumErr := runSummary(string(out))
		if sumErr == nil {
			t.Fatalf("test-summary.py exited 0 on truncated JSON fail stream:\n%s", out)
		}
		if !strings.Contains(summary, "`"+wantPkg+"`") {
			t.Fatalf("step summary missing failed split part %q:\n%s", wantPkg, summary)
		}
	})
}

func TestRunCITestsPreservesCleanEnvForSplitParts(t *testing.T) {
	root := repoRoot(t)
	runnerPath := filepath.Join(root, "scripts", "run-ci-tests.py")
	modDir := writeProbeModule(t, map[string]string{
		"go.mod":     "module example.com/envprobe\n\ngo 1.24\n",
		"alpha/a.go": "package alpha\nfunc A() int { return 1 }\n",
		"alpha/a_test.go": `package alpha
import "testing"
func TestAlpha(t *testing.T) { if A() != 1 { t.Fatal("bad") } }
`,
		"splitpkg/s.go": "package splitpkg\nfunc Low() int { return 1 }\nfunc High() int { return 2 }\n",
		"splitpkg/s_test.go": `package splitpkg
import (
	"os"
	"testing"
)
func checkClean(t *testing.T) {
	t.Helper()
	if val, ok := os.LookupEnv("GIT_TERMINAL_PROMPT"); ok {
		t.Fatalf("unexpected inherited GIT_TERMINAL_PROMPT=%q in split part", val)
	}
}
func TestAlpha(t *testing.T) { checkClean(t); if Low() != 1 { t.Fatal("bad") } }
func TestZeta(t *testing.T) { checkClean(t); if High() != 2 { t.Fatal("bad") } }
`,
	})
	covOut := filepath.Join(modDir, "coverage.out")
	//nolint:gosec // G204: test invokes repo script with controlled args
	cmd := exec.Command("python3", runnerPath, "--coverage="+covOut, "--slots=2", "--batch-size=2")
	cmd.Dir = modDir
	cmd.Env = append(envWithout(os.Environ(), "GIT_TERMINAL_PROMPT"),
		"GOWORK=off", "SPLIT_PACKAGES=./splitpkg", "SPLIT_TESTS=^Test[A-O]")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("split part inherited unexpected env (err=%v):\n%s", err, out)
	}
}

func TestRunCITestsEndsSplitChildHoldingStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix child-process stdout test")
	}
	root := repoRoot(t)
	runnerPath := filepath.Join(root, "scripts", "run-ci-tests.py")
	modDir := writeProbeModule(t, map[string]string{
		"go.mod":     "module example.com/hangprobe\n\ngo 1.24\n",
		"alpha/a.go": "package alpha\nfunc A() int { return 1 }\n",
		"alpha/a_test.go": `package alpha
import "testing"
func TestAlpha(t *testing.T) { if A() != 1 { t.Fatal("bad") } }
`,
		"splitpkg/s.go": "package splitpkg\nfunc Low() int { return 1 }\nfunc High() int { return 2 }\n",
		"splitpkg/s_test.go": `package splitpkg
import (
	"os"
	"os/exec"
	"testing"
)
func TestAlpha(t *testing.T) { if Low() != 1 { t.Fatal("bad") } }
func TestZeta(t *testing.T) {
	if High() != 2 {
		t.Fatal("bad")
	}
	c := exec.Command("sleep", "60")
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
}
`,
	})
	covOut := filepath.Join(modDir, "coverage.out")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	//nolint:gosec // G204: test invokes repo script with controlled args
	cmd := exec.CommandContext(ctx, "python3", runnerPath, "--coverage="+covOut, "--slots=2", "--batch-size=2")
	cmd.Dir = modDir
	cmd.Env = append(envWithout(os.Environ(), "GOFLAGS"),
		"GOWORK=off", "GOFLAGS=-timeout=2s", "SPLIT_PACKAGES=./splitpkg", "SPLIT_TESTS=^Test[A-O]")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("runner hung past deadline (%v) when split child held stdout; output:\n%s", ctx.Err(), out)
	}
	if err == nil {
		t.Fatalf("runner exited 0 when split child held stdout, want non-zero:\n%s", out)
	}
	if !strings.Contains(string(out), "splitpkg") {
		t.Fatalf("output missing failing split package name:\n%s", out)
	}
}

func TestRunCITestsFailsWhenUnitMissingCoverageProfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell wrapper test")
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("locate go: %v", err)
	}
	root := repoRoot(t)
	runnerPath := filepath.Join(root, "scripts", "run-ci-tests.py")
	modDir := writeProbeModule(t, map[string]string{
		"go.mod":     "module example.com/covprobe\n\ngo 1.24\n",
		"alpha/a.go": "package alpha\nfunc A() int { return 1 }\n",
		"alpha/a_test.go": `package alpha
import "testing"
func TestAlpha(t *testing.T) { if A() != 1 { t.Fatal("bad") } }
`,
		"beta/b.go": "package beta\nfunc B() int { return 2 }\n",
		"beta/b_test.go": `package beta
import "testing"
func TestBeta(t *testing.T) { if B() != 2 { t.Fatal("bad") } }
`,
		"notest/n.go":   "package notest\nfunc N() int { return 3 }\n",
		"splitpkg/s.go": "package splitpkg\nfunc Low() int { return 1 }\nfunc High() int { return 2 }\n",
		"splitpkg/s_test.go": `package splitpkg
import "testing"
func TestAlpha(t *testing.T) { if Low() != 1 { t.Fatal("bad") } }
func TestZeta(t *testing.T) { if High() != 2 { t.Fatal("bad") } }
`,
	})
	shimDir := t.TempDir()
	shimPath := filepath.Join(shimDir, "go")
	shim := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
drop=0
for arg in "$@"; do
  if [[ "$arg" == *"example.com/covprobe/beta"* ]]; then
    drop=1
  fi
done
if [[ "$drop" -eq 1 ]]; then
  filtered=()
  for arg in "$@"; do
    case "$arg" in
      -coverprofile=*) ;;
      *) filtered+=("$arg") ;;
    esac
  done
  exec %q "${filtered[@]}"
fi
exec %q "$@"
`, realGo, realGo)
	if err := testexec.WriteFile(shimPath, []byte(shim), 0o700); err != nil { //nolint:gosec // G306: a test command; it needs the exec bit.
		t.Fatal(err)
	}
	covOut := filepath.Join(modDir, "coverage.out")
	//nolint:gosec // G204: test invokes repo script with controlled args
	cmd := exec.Command("python3", runnerPath, "--coverage="+covOut, "--slots=2", "--batch-size=1")
	cmd.Dir = modDir
	cmd.Env = append(envWithout(os.Environ(), "PATH"),
		"PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GOWORK=off", "SPLIT_PACKAGES=./splitpkg", "SPLIT_TESTS=^Test[A-O]")
	out, runErr := cmd.CombinedOutput()
	if runErr == nil {
		t.Fatalf("missing coverage profile for beta succeeded (exit 0), want non-zero:\n%s", out)
	}
	if !strings.Contains(string(out), "example.com/covprobe/beta") {
		t.Fatalf("error output did not name unit missing coverage profile:\n%s", out)
	}
}

func TestSplitPartitionIsCompleteAndBalanced(t *testing.T) {
	wf := stripComments(repoWorkflow(t))
	reTests := regexp.MustCompile(`(?m)^\s*SPLIT_TESTS:\s*(.+?)\s*$`)
	match := reTests.FindStringSubmatch(wf)
	if match == nil {
		t.Fatal("SPLIT_TESTS not found in .github/workflows/ci.yml")
	}
	patterns := strings.Fields(strings.Trim(match[1], `"'`))
	// 2 or 3 explicit patterns => 3 or 4 parts (last part is the catch-all complement).
	if len(patterns) < 2 || len(patterns) > 3 {
		t.Fatalf("SPLIT_TESTS has %d patterns (%d parts), want 2-3 patterns (3-4 parts) so each split part finishes within Go's 10-minute per-package test timeout: %q",
			len(patterns), len(patterns)+1, match[1])
	}
	compiled := make([]*regexp.Regexp, len(patterns))
	for i, pat := range patterns {
		if strings.Contains(pat, "/") {
			t.Fatalf("SPLIT_TESTS pattern %q contains '/': subtest separators break top-level completeness", pat)
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			t.Fatalf("SPLIT_TESTS pattern %q invalid regexp: %v", pat, err)
		}
		compiled[i] = re
	}

	assignPart := func(name string) int {
		hits := 0
		part := -1
		for idx := range compiled {
			runOK := compiled[idx].MatchString(name)
			skipHit := false
			for prev := 0; prev < idx; prev++ {
				if compiled[prev].MatchString(name) {
					skipHit = true
					break
				}
			}
			if runOK && !skipHit {
				hits++
				part = idx + 1
			}
		}
		anyPrev := false
		for _, re := range compiled {
			if re.MatchString(name) {
				anyPrev = true
				break
			}
		}
		if !anyPrev {
			hits++
			part = len(compiled) + 1
		}
		if hits != 1 {
			t.Fatalf("test %q assigned to %d parts, want exactly 1", name, hits)
		}
		return part
	}

	// Synthetic edge cases: unmatched prefixes, underscore, digit, unicode, Example, Fuzz.
	synthetic := []string{
		"TestAlpha", "TestHost", "TestList", "TestRunAlpha", "TestRun_Alpha", "TestRun_Zeta",
		"TestRuntimeFoo", "TestSession", "TestZeta", "Test_Underscore", "Test0Numeric",
		"TestUnicodeÄ", "ExampleAlpha", "FuzzAlpha",
	}
	for _, name := range synthetic {
		p := assignPart(name)
		if name == "Test_Underscore" || name == "Test0Numeric" || name == "ExampleAlpha" || name == "FuzzAlpha" {
			if p != len(compiled)+1 {
				t.Errorf("unmatched %q assigned to part %d, want catch-all part %d", name, p, len(compiled)+1)
			}
		}
	}

	// Live completeness across all real ./daemon and ./runner top-level tests,
	// read from source via go/build + go/parser to avoid recompiling both packages.
	root := repoRoot(t)
	minExpected := map[string]int{"./daemon": 500, "./runner": 300}
	for _, pkg := range []string{"./daemon", "./runner"} {
		names := listPackageTestsFromSource(t, filepath.Join(root, pkg))
		counts := make([]int, len(compiled)+1)
		total := 0
		for _, name := range names {
			p := assignPart(name)
			counts[p-1]++
			total++
		}
		if total < minExpected[pkg] {
			t.Fatalf("%s listed %d tests, want at least %d (source test discovery may have dropped names)", pkg, total, minExpected[pkg])
		}
		for i, c := range counts {
			if c == 0 {
				t.Errorf("%s part %d has 0 tests (counts=%v)", pkg, i+1, counts)
			}
			if pkg == "./daemon" && c*100 > total*40 {
				t.Errorf("%s part %d has %d/%d tests (>40%%), split is unbalanced (counts=%v)", pkg, i+1, c, total, counts)
			}
		}
	}

	// End-to-end multi-part run verifying every test (including unmatched names,
	// Example) runs once and a package with no test files still completes cleanly.
	runnerPath := filepath.Join(root, "scripts", "run-ci-tests.py")
	summaryPath := filepath.Join(root, "scripts", "test-summary.py")
	modDir := writeProbeModule(t, map[string]string{
		"go.mod":       "module example.com/partprobe\n\ngo 1.24\n",
		"notests/n.go": "package notests\nfunc N() int { return 1 }\n",
		"splitpkg/s.go": `package splitpkg
func F1() int { return 1 }
func F2() int { return 2 }
func F3() int { return 3 }
func F4() int { return 4 }
func F5() int { return 5 }
func F6() int { return 6 }
`,
		"splitpkg/s_test.go": `package splitpkg
import (
	"fmt"
	"testing"
)
func TestAlpha(t *testing.T) { if F1() != 1 { t.Fatal("bad") } }
func TestHotel(t *testing.T) { if F2() != 2 { t.Fatal("bad") } }
func TestRun_Alpha(t *testing.T) { if F3() != 3 { t.Fatal("bad") } }
func TestRun_Zeta(t *testing.T) { if F4() != 4 { t.Fatal("bad") } }
func Test_Unmatched(t *testing.T) { if F5() != 5 { t.Fatal("bad") } }
func Example_six() {
	fmt.Println(F6())
	// Output: 6
}
`,
	})
	covOut := filepath.Join(modDir, "coverage.out")
	//nolint:gosec // G204: test invokes repo script with controlled args
	cmd := exec.Command("python3", runnerPath, "--coverage="+covOut, "--slots=4", "--batch-size=2")
	cmd.Dir = modDir
	cmd.Env = append(os.Environ(), "GOWORK=off", "SPLIT_PACKAGES=./splitpkg", "SPLIT_TESTS="+strings.Trim(match[1], `"'`))
	rawJSON, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("multi-part split run failed: %v\n%s", err, rawJSON)
	}
	//nolint:gosec // G204: test invokes repo test-summary.py
	sumCmd := exec.Command("python3", summaryPath, "parts")
	sumCmd.Stdin = strings.NewReader(string(rawJSON))
	sumOut, err := sumCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("test-summary.py failed: %v\n%s", err, sumOut)
	}
	wantSummary := fmt.Sprintf("totals: 6 passed, 0 failed, 0 skipped across %d packages", len(compiled)+2)
	if !strings.Contains(string(sumOut), wantSummary) {
		t.Fatalf("multi-part summary = \n%s\nwant %q", sumOut, wantSummary)
	}
}

func TestListPackageTestsFromSourceMatchesGoTestList(t *testing.T) {
	t.Run("valid package matches go test -list", func(t *testing.T) {
		modDir := writeProbeModule(t, map[string]string{
			"go.mod": "module example.com/discoverprobe\n\ngo 1.24\n",
			"probe/p.go": `package probe
func Value() int { return 1 }
`,
			"probe/p_test.go": `package probe

import (
	"fmt"
	"testing"
)

type receiver struct{}

func TestMain(m *testing.M) { m.Run() }
func TestAlpha(t *testing.T) {}
func Test_Underscore(t *testing.T) {}
func Test(t *testing.T) {}
func FuzzParse(f *testing.F) {}
func ExampleValue() {
	fmt.Println(Value())
	// Output: 1
}
func Example_suffix() {
	fmt.Println(Value())
	// Output: 1
}

// Non-test functions that must be ignored.
func (*receiver) TestMethod(t *testing.T) {}
func helper(t *testing.T) {}
`,
			"probe/ext_test.go": `package probe_test
import "testing"
func TestExternal(t *testing.T) {}
`,
			"probe/matched_test.go": `//go:build darwin || linux || windows

package probe
import "testing"
func TestBuildMatched(t *testing.T) {}
`,
			"probe/ignored_test.go": `//go:build ignore

package probe
import "testing"
func TestIgnored(t *testing.T) {}
`,
		})
		pkgDir := filepath.Join(modDir, "probe")
		got := listPackageTestsFromSource(t, pkgDir)
		slices.Sort(got)

		want := []string{
			"ExampleValue",
			"Example_suffix",
			"FuzzParse",
			"Test",
			"TestAlpha",
			"TestBuildMatched",
			"TestExternal",
			"Test_Underscore",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("listPackageTestsFromSource = %v, want %v", got, want)
		}

		// Cross-check against `go test -list .` on the tiny fixture package so any
		// divergence from Go's own discovery rules fails immediately.
		//nolint:gosec // G204: fixed go test -list on temp probe module
		listCmd := exec.Command("go", "test", "-list", ".", "./probe")
		listCmd.Dir = modDir
		listCmd.Env = append(os.Environ(), "GOWORK=off")
		listOut, err := listCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go test -list . ./probe: %v\n%s", err, listOut)
		}
		var fromGo []string
		for _, line := range strings.Split(string(listOut), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "ok ") || strings.HasPrefix(line, "ok\t") || strings.HasPrefix(line, "?") {
				continue
			}
			fromGo = append(fromGo, line)
		}
		slices.Sort(fromGo)
		if !slices.Equal(got, fromGo) {
			t.Fatalf("source discovery %v != go test -list %v", got, fromGo)
		}
	})

	t.Run("non-matching names and signatures ignored by AST filter", func(t *testing.T) {
		modDir := writeProbeModule(t, map[string]string{
			"go.mod": "module example.com/sigprobe\n\ngo 1.24\n",
			"probe/s_test.go": `package probe
import "testing"
func TestValid(t *testing.T) {}
func Testlowercase(t *testing.T) {}
func TestWrongParam(x int) {}
func TestTwoParams(t *testing.T, extra int) {}
func TestWithReturn(t *testing.T) int { return 0 }
func ExampleWithParam(x int) {}
`,
		})
		got := listPackageTestsFromSource(t, filepath.Join(modDir, "probe"))
		want := []string{"TestValid"}
		if !slices.Equal(got, want) {
			t.Fatalf("listPackageTestsFromSource = %v, want %v", got, want)
		}
	})
}

func isGoTestName(name, prefix string) bool {
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	if len(name) == len(prefix) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(name[len(prefix):])
	return !unicode.IsLower(r)
}

func isSinglePointerParam(params *ast.FieldList, typeName string) bool {
	if params == nil || len(params.List) != 1 {
		return false
	}
	f := params.List[0]
	if len(f.Names) > 1 {
		return false
	}
	star, ok := f.Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch x := star.X.(type) {
	case *ast.SelectorExpr:
		return x.Sel.Name == typeName
	case *ast.Ident:
		return x.Name == typeName
	default:
		return false
	}
}

func listPackageTestsFromSource(t *testing.T, dir string) []string {
	t.Helper()
	bpkg, err := build.Default.ImportDir(dir, 0)
	if err != nil {
		t.Fatalf("build.ImportDir(%s): %v", dir, err)
	}
	files := make([]string, 0, len(bpkg.TestGoFiles)+len(bpkg.XTestGoFiles))
	files = append(files, bpkg.TestGoFiles...)
	files = append(files, bpkg.XTestGoFiles...)

	fset := token.NewFileSet()
	var names []string
	for _, rel := range files {
		file, err := parser.ParseFile(fset, filepath.Join(dir, rel), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			if fn.Type.Results != nil && len(fn.Type.Results.List) > 0 {
				continue
			}
			name := fn.Name.Name
			switch {
			case name == "TestMain":
				continue
			case isGoTestName(name, "Test") && isSinglePointerParam(fn.Type.Params, "T"):
				names = append(names, name)
			case isGoTestName(name, "Fuzz") && isSinglePointerParam(fn.Type.Params, "F"):
				names = append(names, name)
			case isGoTestName(name, "Example") && (fn.Type.Params == nil || len(fn.Type.Params.List) == 0):
				names = append(names, name)
			}
		}
	}
	return names
}

func TestSummarySurfacesBuildAndVetErrorsAndFailedPackages(t *testing.T) {
	root := repoRoot(t)
	summaryPath := filepath.Join(root, "scripts", "test-summary.py")

	runSummary := func(modDir, pkgArg string) (stdout, summary string, exitErr error) {
		t.Helper()
		//nolint:gosec // G204: fixed go test -json on temp probe module
		goCmd := exec.Command("go", "test", "-json", pkgArg)
		goCmd.Dir = modDir
		goCmd.Env = append(os.Environ(), "GOWORK=off")
		rawJSON, _ := goCmd.CombinedOutput()

		summaryFile := filepath.Join(t.TempDir(), "step-summary.md")
		//nolint:gosec // G204: invokes repo test-summary.py with controlled args
		sumCmd := exec.Command("python3", summaryPath, "probe")
		sumCmd.Stdin = strings.NewReader(string(rawJSON))
		sumCmd.Env = append(envWithout(os.Environ(), "GITHUB_STEP_SUMMARY"), "GITHUB_STEP_SUMMARY="+summaryFile)
		outBytes, err := sumCmd.CombinedOutput()
		sumBytes, readErr := os.ReadFile(summaryFile)
		if readErr != nil {
			t.Fatalf("read step summary: %v (stdout:\n%s)", readErr, outBytes)
		}
		return string(outBytes), string(sumBytes), err
	}

	t.Run("compile error", func(t *testing.T) {
		modDir := writeProbeModule(t, map[string]string{
			"go.mod": "module example.com/compileerr\n\ngo 1.24\n",
			"broken/b_test.go": `package broken
import "testing"
func TestBroken(t *testing.T) { _ = undefinedBuildSymbol }
`,
		})
		out, summary, err := runSummary(modDir, "./...")
		if err == nil {
			t.Fatalf("test-summary.py exited 0 on compile error, want non-zero:\n%s", out)
		}
		if !strings.Contains(out, "undefined: undefinedBuildSymbol") {
			t.Fatalf("compile error text missing from stdout:\n%s", out)
		}
		if !strings.Contains(out, "FAIL\texample.com/compileerr/broken\t[build failed]") {
			t.Fatalf("failing package line missing from stdout:\n%s", out)
		}
		if !strings.Contains(summary, "### Failed packages") || !strings.Contains(summary, "`example.com/compileerr/broken`") {
			t.Fatalf("step summary missing failed package:\n%s", summary)
		}
	})

	t.Run("shared broken dependency", func(t *testing.T) {
		modDir := writeProbeModule(t, map[string]string{
			"go.mod":   "module example.com/depfail\n\ngo 1.24\n",
			"dep/d.go": "package dep\nfunc D() int { return undefinedDepSymbol }\n",
			"a/a_test.go": `package a
import (
	"testing"
	"example.com/depfail/dep"
)
func TestA(t *testing.T) { _ = dep.D() }
`,
			"b/b_test.go": `package b
import (
	"testing"
	"example.com/depfail/dep"
)
func TestB(t *testing.T) { _ = dep.D() }
`,
		})
		out, summary, err := runSummary(modDir, "./...")
		if err == nil {
			t.Fatalf("test-summary.py exited 0 on shared dep compile error, want non-zero:\n%s", out)
		}
		if !strings.Contains(out, "undefined: undefinedDepSymbol") {
			t.Fatalf("shared dependency compile error text missing from stdout:\n%s", out)
		}
		if !strings.Contains(summary, "`example.com/depfail/a`") || !strings.Contains(summary, "`example.com/depfail/b`") {
			t.Fatalf("step summary missing both failed dependents:\n%s", summary)
		}
	})

	t.Run("vet error", func(t *testing.T) {
		modDir := writeProbeModule(t, map[string]string{
			"go.mod": "module example.com/veterr\n\ngo 1.24\n",
			"badvet/v_test.go": `package badvet
import (
	"fmt"
	"testing"
)
func TestBadVet(t *testing.T) { _ = fmt.Sprintf("%d", "not-a-number") }
`,
		})
		out, summary, err := runSummary(modDir, "./...")
		if err == nil {
			t.Fatalf("test-summary.py exited 0 on vet error, want non-zero:\n%s", out)
		}
		if !strings.Contains(out, "fmt.Sprintf format %d") {
			t.Fatalf("vet error text missing from stdout:\n%s", out)
		}
		if !strings.Contains(summary, "### Failed packages") || !strings.Contains(summary, "`example.com/veterr/badvet`") {
			t.Fatalf("step summary missing failed vet package:\n%s", summary)
		}
	})

	t.Run("package failure without failing test", func(t *testing.T) {
		modDir := writeProbeModule(t, map[string]string{
			"go.mod": "module example.com/pkgfail\n\ngo 1.24\n",
			"exitmain/m_test.go": `package exitmain
import (
	"fmt"
	"os"
	"testing"
)
func TestMain(m *testing.M) {
	fmt.Println("setup aborted before tests")
	os.Exit(2)
}
func TestUnreached(t *testing.T) {}
`,
		})
		out, summary, err := runSummary(modDir, "./...")
		if err == nil {
			t.Fatalf("test-summary.py exited 0 on package-only failure, want non-zero:\n%s", out)
		}
		if !strings.Contains(out, "setup aborted before tests") {
			t.Fatalf("package failure output missing from stdout:\n%s", out)
		}
		if !strings.Contains(summary, "### Failed packages") || !strings.Contains(summary, "`example.com/pkgfail/exitmain`") {
			t.Fatalf("step summary missing failed package:\n%s", summary)
		}
	})

	runRawSummary := func(rawJSON string) (stdout, summary string, exitErr error) {
		t.Helper()
		summaryFile := filepath.Join(t.TempDir(), "step-summary.md")
		//nolint:gosec // G204: invokes repo test-summary.py with controlled args
		sumCmd := exec.Command("python3", summaryPath, "probe")
		sumCmd.Stdin = strings.NewReader(rawJSON)
		sumCmd.Env = append(envWithout(os.Environ(), "GITHUB_STEP_SUMMARY"), "GITHUB_STEP_SUMMARY="+summaryFile)
		outBytes, err := sumCmd.CombinedOutput()
		sumBytes, readErr := os.ReadFile(summaryFile)
		if readErr != nil {
			t.Fatalf("read step summary: %v (stdout:\n%s)", readErr, outBytes)
		}
		return string(outBytes), string(sumBytes), err
	}

	t.Run("orphan build-fail and leftover build-output", func(t *testing.T) {
		raw := strings.Join([]string{
			`{"Action":"build-output","ImportPath":"example.com/orphan/pkg","Output":"orphan.go:7:2: synthetic build error\n"}`,
			`{"Action":"build-fail","ImportPath":"example.com/orphan/pkg"}`,
		}, "\n") + "\n"
		out, summary, err := runRawSummary(raw)
		if err == nil {
			t.Fatalf("test-summary.py exited 0 on orphan build-fail, want non-zero:\n%s", out)
		}
		if !strings.Contains(out, "orphan.go:7:2: synthetic build error") {
			t.Fatalf("leftover build-output missing from stdout:\n%s", out)
		}
		if !strings.Contains(summary, "### Failed packages") || !strings.Contains(summary, "`example.com/orphan/pkg`") {
			t.Fatalf("step summary missing orphan build-fail package:\n%s", summary)
		}
	})

	t.Run("leftover build-output without package fail and empty-import build-fail", func(t *testing.T) {
		raw := strings.Join([]string{
			`{"Action":"build-output","ImportPath":"example.com/warn/pkg","Output":"warn.go:3:1: leftover compiler note\n"}`,
			`{"Action":"pass","Package":"example.com/warn/pkg","Elapsed":0.1}`,
		}, "\n") + "\n"
		out, _, err := runRawSummary(raw)
		if err != nil {
			t.Fatalf("passing stream with build-output note failed unexpectedly: %v\n%s", err, out)
		}
		if !strings.Contains(out, "warn.go:3:1: leftover compiler note") {
			t.Fatalf("unconsumed build-output was dropped at EOF:\n%s", out)
		}

		emptyFail := `{"Action":"build-fail","ImportPath":""}` + "\n"
		out, _, err = runRawSummary(emptyFail)
		if err == nil {
			t.Fatalf("empty-ImportPath build-fail exited 0, want non-zero:\n%s", out)
		}
	})
}
