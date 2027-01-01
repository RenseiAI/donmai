// Package mergegroup records and enforces the merge-queue flake policy.
// Decision: no-retry. Merge-group test jobs run once and never retry.
package mergegroup

import (
	"fmt"
	"regexp"
	"strings"
)

// Decision is the recorded flake-policy choice.
// MaxAttempts is the hard attempt bound every event gets under no-retry.
const (
	Decision    = "no-retry"
	MaxAttempts = 1
)

// Event names mirror the workflow trigger names.
const (
	EventPush        = "push"
	EventPullRequest = "pull_request"
	EventMergeGroup  = "merge_group"
)

// Entry is one inventory row: the job that must keep its coverage.
type Entry struct {
	Job     string
	Snippet string
}

// Inventory lists every merge-group test job and the coverage that must stay inside it.
var Inventory = []Entry{
	{Job: "test", Snippet: "python3 scripts/run-ci-tests.py --coverage=coverage.out"},
	{Job: "macos-confinement", Snippet: "live_darwin_test.go"},
	{Job: "linux-confinement", Snippet: "live_linux_test.go"},
}

// SplitSuite lists the workflow commands that together run every test once
// through the unified four-slot runner. Every unit — including each split part
// of SPLIT_PACKAGES — runs through ordinary `go test -race -coverprofile -json`
// with complementary -run/-skip filters built from SPLIT_TESTS.
var SplitSuite = []string{
	`python3 scripts/run-ci-tests.py --coverage=coverage.out \`,
	`| python3 scripts/test-summary.py "all packages (${SPLIT_PACKAGES} split)"`,
	`run: go tool cover -func=coverage.out`,
}

// RunnerScriptSnippets lists the required invariants inside
// scripts/run-ci-tests.py: full-module discovery, shared SPLIT_PACKAGES and
// SPLIT_TESTS env inputs, provably complete complementary -run/-skip filters,
// ordinary `go test -race -coverprofile -json` execution for every unit,
// missing-coverage-profile enforcement, and non-zero failure propagation.
var RunnerScriptSnippets = []string{
	`"./..."`,
	`os.environ.get("SPLIT_PACKAGES"`,
	`os.environ.get("SPLIT_TESTS"`,
	`"go", "test", "-race", "-p", "1"`,
	`"-run", unit.run_pattern`,
	`"-skip", unit.skip_pattern`,
	`build_split_part_filters`,
	`f"-coverprofile={cov_path}"`,
	`"-json"`,
	`ran tests but produced no coverage profile`,
	`if failed or merge_rc != 0:`,
}

// ForbiddenRunnerScriptSnippets lists patterns that must never reappear in
// scripts/run-ci-tests.py: invoking compiled test binaries directly or wrapping
// them with `go tool test2json` bypasses `go test`'s signal, env, and hang
// handling.
var ForbiddenRunnerScriptSnippets = []string{
	`test2json`,
	`"-test.run`,
	`"-test.skip`,
	`"go", "tool"`,
	`"-c"`,
}

// Marker is the verbatim decision line the verified workflow must carry.
const Marker = "flake-policy-decision: no-retry"

// MaxAttemptsFor returns the attempt bound for an event.
func MaxAttemptsFor(event string) int {
	_ = event
	return MaxAttempts
}

// AllowsRetry reports whether an event may retry a failed attempt.
func AllowsRetry(event string) bool {
	_ = event
	return false
}

// Resolve applies the no-retry bound to an injected exit sequence.
func Resolve(exits []int) (succeeded bool, attempts int) {
	if len(exits) == 0 {
		return false, 0
	}
	return exits[0] == 0, 1
}

var (
	maxAttemptsRe = regexp.MustCompile(`(?i)max-attempts\s*:`)
	retryActionRe = regexp.MustCompile(`(?i)uses\s*:\s*\S*retr(y|ies)`)
	// Deny-by-default rerun guards. Any job- or step-level `if:` that
	// runs on failure()/always() is a rerun gate however it is spelled,
	// and any `set +` disarms errexit wherever it sits. Both are judged
	// on the raw lines, not on whether a test command shares the chunk.
	rerunCondRe = regexp.MustCompile(`(?i)^\s*if\s*:.*(failure\(\)|always\(\))`)
	// A statically-false gate disables the job or step without deleting
	// it: the coverage is gone while the snippet stays on disk. Any YAML
	// `if:` (job- or step-level) whose expression contains a standalone
	// `false` is a disable, never a retry, and is rejected outright.
	disabledCondRe = regexp.MustCompile(`(?i)^\s*if\s*:.*\bfalse\b`)
	conditionRe    = regexp.MustCompile(`(?m)^\s*(- )?if\s*:`)
	splitValueRe   = regexp.MustCompile(`\bSPLIT_(PACKAGES|TESTS)["']?\s*[:=]`)
	setPlusRe      = regexp.MustCompile(`set\s+\+`)
	jobHeaderRe    = regexp.MustCompile(`^  [A-Za-z0-9_.-]+:`)
	// Shell loops may put `do` on the next line, so the loop shape is
	// matched across newlines within a step chunk.
	shellLoopRe = regexp.MustCompile(`(?i)\bfor\s+\S+\s+\bin\b[\s\S]*?\bdo\b|\bwhile\b[\s\S]*?\bdo\b|\buntil\b[\s\S]*?\bdo\b`)
	// A `make test` invocation that is not a longer target name: excludes
	// `make test-tagged`, `make test-shim-overlap`, and similar.
	makeTestRe = regexp.MustCompile(`\bmake test([^\w-]|$)`)
	// `-run`/`-skip` narrow the suite (a no-match filter runs zero tests
	// and exits 0), so the coverage command must not carry one.
	testFilterRe = regexp.MustCompile(`(?:^|\s)-run(?:=|\s)|(?:^|\s)-skip(?:=|\s)`)
	// pipefail is enabled only by a real `set` command carrying `-o
	// pipefail` (`set -o pipefail`, `set -euo pipefail`, `...; set -o
	// pipefail`, `... && set -o pipefail`). A bare mention such as
	// `echo pipefail`, or piping into `set` (`| set -o pipefail`, which
	// runs in a subshell), does not protect the step's pipe.
	pipefailSetRe   = regexp.MustCompile(`(?i)(?:^|;|&&)\s*set\s+[^\n;]*-[A-Za-z]*o\s+pipefail\b`)
	semicolonTrueRe = regexp.MustCompile(`(?i);\s*(/bin/true|/usr/bin/true|true)\b`)
	semicolonNoopRe = regexp.MustCompile(`;\s*:(?:\s|;|$)`)
	andTrueRe       = regexp.MustCompile(`(?i)&&\s*(/bin/true|/usr/bin/true|true)\b`)
	exitZeroRe      = regexp.MustCompile(`(?i)\bexit\s+0\b`)
)

func jobBlock(text, job string) (string, bool) {
	lines := strings.Split(text, "\n")
	header := "  " + job + ":"
	start := -1
	for i, line := range lines {
		if line == header || strings.HasPrefix(line, header+" ") || strings.HasPrefix(line, header+"\t") {
			start = i
			break
		}
	}
	if start < 0 {
		return "", false
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if jobHeaderRe.MatchString(lines[i]) {
			end = i
			break
		}
	}
	return strings.Join(lines[start:end], "\n"), true
}

func stripComments(text string) string {
	kept := make([]string, 0, len(text)/40+1)
	for _, line := range strings.Split(text, "\n") {
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func activeTrigger(code string) bool {
	lines := strings.Split(code, "\n")
	on, jobs := -1, -1
	for i, l := range lines {
		switch strings.TrimSpace(l) {
		case "on:":
			on = i
		case "jobs:":
			jobs = i
		}
		if on >= 0 && jobs > on {
			break
		}
	}
	if on < 0 {
		return false
	}
	if jobs < 0 {
		jobs = len(lines)
	}
	for _, l := range lines[on+1 : jobs] {
		t := strings.TrimSpace(l)
		if t == "merge_group:" || strings.HasPrefix(t, "merge_group: ") || strings.HasPrefix(t, "merge_group:\t") {
			return true
		}
	}
	return false
}

func hasContinueOnError(code string) bool {
	for _, l := range strings.Split(code, "\n") {
		ll := strings.ToLower(l)
		i := strings.Index(ll, "continue-on-error")
		if i < 0 {
			continue
		}
		rest := ll[i+len("continue-on-error"):]
		j := strings.Index(rest, ":")
		if j < 0 {
			continue
		}
		v := strings.TrimSpace(rest[j+1:])
		v = strings.Trim(v, `"' `+"\t")
		if v == "false" {
			continue
		}
		return true
	}
	return false
}

func stepChunks(code string) []string {
	var chunks []string
	var cur []string
	flush := func() {
		if len(cur) > 0 {
			chunks = append(chunks, strings.Join(cur, "\n"))
		}
		cur = nil
	}
	for _, l := range strings.Split(code, "\n") {
		// Split on job headers as well as steps so a chunk never spans
		// two jobs. Without this, a header line (e.g. max-attempts)
		// glues to the previous job's go test and trips the wrong guard.
		if jobHeaderRe.MatchString(l) {
			flush()
		} else if strings.HasPrefix(l, "      - ") {
			flush()
		}
		cur = append(cur, l)
	}
	flush()
	return chunks
}

func snippetActive(block, snippet string) bool {
	for _, s := range stepChunks(block) {
		if !strings.Contains(s, "run:") || !strings.Contains(s, snippet) {
			continue
		}
		for _, l := range strings.Split(s, "\n") {
			if !strings.Contains(l, snippet) {
				continue
			}
			ll := strings.ToLower(l)
			if strings.Contains(ll, "echo") || strings.Contains(ll, "printf") {
				continue
			}
			return true
		}
	}
	return false
}

// stripQuoted removes single- and double-quoted segments so a -run
// 'a|b' filter alternation is not mistaken for a shell pipe.
func stripQuoted(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	var q byte
	in := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !in && (c == '\'' || c == '"') {
			in = true
			q = c
			continue
		}
		if in && c == q {
			in = false
			continue
		}
		if in {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// pipefail counts only as a real `set` command enabling it (`set -o
// pipefail`, `set -euo pipefail`, ...). A mere mention such as
// `echo pipefail` leaves the default shell masking a failed producer
// behind a successful summary consumer, so it must not satisfy the check.
func pipefailEnabled(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		trim := strings.TrimSpace(stripQuoted(line))
		if pipefailSetRe.FindString(trim) != "" {
			return true
		}
	}
	return false
}

// chunkHasUnprotectedPipe reports a shell pipe in a test chunk without
// pipefail. The YAML `run: |` block marker is not a shell pipe, so the
// run header carrying only that marker is skipped; quoted -run filters
// are stripped before scanning.
func chunkHasUnprotectedPipe(s string) bool {
	if pipefailEnabled(s) {
		return false
	}
	for _, line := range strings.Split(s, "\n") {
		stripped := stripQuoted(line)
		trim := strings.TrimSpace(stripped)
		if strings.HasPrefix(trim, "run:") {
			after := strings.TrimSpace(strings.TrimPrefix(trim, "run:"))
			if after == "|" || after == "|-" || after == "|+" || after == "" {
				continue
			}
			tmp := strings.ReplaceAll(after, "||", "")
			if strings.Contains(tmp, "|") {
				return true
			}
			continue
		}
		tmp := strings.ReplaceAll(stripped, "||", "")
		if strings.Contains(tmp, "|") {
			return true
		}
	}
	return false
}

// hasCoverageFilter reports a -run/-skip narrowing flag in a step chunk
// that carries the required coverage snippet: the command is present but
// the suite would run zero tests and exit 0.
func hasCoverageFilter(block, snippet string) bool {
	for _, s := range stepChunks(block) {
		if !strings.Contains(s, "run:") || !strings.Contains(s, snippet) {
			continue
		}
		if testFilterRe.FindString(stripQuoted(s)) != "" {
			return true
		}
	}
	return false
}

// hasConfinementRun requires the live test execution itself, not just the
// guard grep that names the live file. Deleting the go test invocation
// while keeping the grep must fail the check.
func hasConfinementRun(block string) bool {
	for _, s := range stepChunks(block) {
		if !strings.Contains(s, "run:") {
			continue
		}
		var kept []string
		for _, l := range strings.Split(s, "\n") {
			ll := strings.ToLower(l)
			if strings.Contains(ll, "echo") || strings.Contains(ll, "printf") {
				continue
			}
			kept = append(kept, l)
		}
		joined := strings.Join(kept, "\n")
		if strings.Contains(joined, "go test") && strings.Contains(joined, "runtime/confinement") {
			return true
		}
	}
	return false
}

// ValidateSplit verifies that the test job runs every command of SplitSuite,
// that all of them read the same two values, and that no condition leaves one
// out.
func ValidateSplit(text string) error {
	code := stripComments(text)
	block, ok := jobBlock(code, "test")
	if !ok {
		return fmt.Errorf("the job of the split suite is missing")
	}
	if n := len(splitValueRe.FindAllString(code, -1)); n != 2 {
		return fmt.Errorf("the packages and the pattern of the split suite are set %d times, want once each", n)
	}
	chunks := stepChunks(block)
	if conditionRe.MatchString(chunks[0]) {
		return fmt.Errorf("the job of the split suite has a condition")
	}
	for _, command := range SplitSuite {
		found := 0
		for _, chunk := range chunks {
			for _, line := range strings.Split(chunk, "\n") {
				if strings.TrimSpace(line) != command {
					continue
				}
				found++
				if conditionRe.MatchString(chunk) {
					return fmt.Errorf("a step of the split suite has a condition: %s", command)
				}
			}
		}
		if found != 1 {
			return fmt.Errorf("the split suite has this command %d times, want once: %s", found, command)
		}
	}
	return nil
}

// ValidateRunnerScript verifies that scripts/run-ci-tests.py preserves full
// package discovery, race-enabled coverage, complementary split filters, and
// the no-retry policy.
func ValidateRunnerScript(script string) error {
	code := stripPythonCommentsAndDocstrings(script)
	for _, snippet := range RunnerScriptSnippets {
		if !strings.Contains(code, snippet) {
			return fmt.Errorf("runner script missing required invariant %s", snippet)
		}
	}
	for _, forbidden := range ForbiddenRunnerScriptSnippets {
		if strings.Contains(code, forbidden) {
			return fmt.Errorf("runner script must not invoke test binaries directly (found %s)", forbidden)
		}
	}
	lower := strings.ToLower(code)
	if strings.Contains(lower, "retry") || strings.Contains(lower, "attempt") {
		return fmt.Errorf("retry forbidden: runner script contains retry logic")
	}
	if strings.Contains(code, "SPLIT_PACKAGES =") || strings.Contains(code, "SPLIT_TESTS =") {
		return fmt.Errorf("runner script must not hardcode SPLIT_PACKAGES or SPLIT_TESTS")
	}
	return nil
}

func stripPythonCommentsAndDocstrings(script string) string {
	var out strings.Builder
	inDocstring := false
	for _, line := range strings.Split(script, "\n") {
		trimmed := strings.TrimSpace(line)
		if !inDocstring && strings.HasPrefix(trimmed, `"""`) {
			if strings.Count(trimmed, `"""`) == 1 {
				inDocstring = true
			}
			continue
		}
		if inDocstring {
			if strings.Contains(trimmed, `"""`) {
				inDocstring = false
			}
			continue
		}
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return out.String()
}

func hasShellRetry(code string) bool {
	for _, s := range stepChunks(code) {
		hasGoTest := strings.Contains(s, "go test")
		hasMakeTest := strings.Contains(s, "make test")
		hasRunner := strings.Contains(s, "run-ci-tests.py")
		// Cross-step retry: a rerun-conditioned step re-executes the
		// suite, whether it spells `go test`, the `make test` wrapper
		// (which runs `go test -race ./...`), or the unified runner.
		// `cancelled()` does not run after a failure, so it is not a retry.
		ll := strings.ToLower(s)
		if strings.Contains(ll, "failure()") || strings.Contains(ll, "always()") {
			if hasGoTest || hasMakeTest || hasRunner {
				return true
			}
		}
		if !hasGoTest && !hasMakeTest && !hasRunner {
			continue
		}
		if shellLoopRe.MatchString(s) {
			return true
		}
		// A second suite invocation in the same step is a retry however
		// it is spelled (`go test` again, the `make test` wrapper, or
		// the unified runner). `make test-...` targets (test-tagged,
		// test-shim-overlap) are not suite invocations and are excluded
		// by makeTestRe.
		if strings.Count(s, "go test")+len(makeTestRe.FindAllString(s, -1))+strings.Count(s, "run-ci-tests.py") > 1 {
			return true
		}
		if strings.Contains(s, "||") {
			return true
		}
		if strings.Contains(ll, "retry") || strings.Contains(ll, "attempt") {
			return true
		}
		// Exit-zero masking in any whitespace or path spelling.
		if exitZeroRe.FindString(s) != "" {
			return true
		}
		// Exit-zero masking: "; true" / "; :" / "&& true" (and the
		// /bin/true and /usr/bin/true spellings) after the test run
		// always succeeds, concealing a deterministic failure.
		if semicolonTrueRe.FindString(s) != "" {
			return true
		}
		if semicolonNoopRe.FindString(s) != "" {
			return true
		}
		if andTrueRe.FindString(s) != "" {
			return true
		}
		// A single pipe without pipefail masks the test exit status
		// even under `set -e`.
		if chunkHasUnprotectedPipe(s) {
			return true
		}
		// Disarming errexit in a test chunk lets a trailing
		// `; true` or `; exit 0` mask a failure.
		if strings.Contains(ll, "set +e") || strings.Contains(ll, "set +o errexit") {
			return true
		}
	}
	return false
}

// ValidateWorkflow verifies the documented decision and required coverage.
func ValidateWorkflow(text string) error {
	if !strings.Contains(text, Marker) {
		return fmt.Errorf("missing decision marker %q", Marker)
	}
	code := stripComments(text)
	if !activeTrigger(code) {
		return fmt.Errorf("workflow must keep the active merge_group trigger")
	}
	for _, e := range Inventory {
		block, ok := jobBlock(code, e.Job)
		if !ok {
			return fmt.Errorf("inventory job %q is missing", e.Job)
		}
		if !snippetActive(block, e.Snippet) {
			return fmt.Errorf("inventory job %q lost its active coverage %q", e.Job, e.Snippet)
		}
		if hasCoverageFilter(block, e.Snippet) {
			return fmt.Errorf("inventory job %q narrows its suite with a test filter", e.Job)
		}
		if (e.Job == "macos-confinement" || e.Job == "linux-confinement") && !hasConfinementRun(block) {
			return fmt.Errorf("inventory job %q lost its live test execution", e.Job)
		}
	}
	if hasContinueOnError(code) {
		return fmt.Errorf("retry forbidden: workflow adds continue-on-error")
	}
	if maxAttemptsRe.FindString(code) != "" {
		return fmt.Errorf("retry forbidden: workflow adds max-attempts")
	}
	if retryActionRe.FindString(code) != "" {
		return fmt.Errorf("retry forbidden: workflow adds a retry action")
	}
	for _, l := range strings.Split(code, "\n") {
		if rerunCondRe.MatchString(l) {
			return fmt.Errorf("retry forbidden: workflow adds a rerun condition")
		}
		if disabledCondRe.MatchString(l) {
			return fmt.Errorf("coverage disabled: workflow adds a disabling condition")
		}
	}
	if setPlusRe.FindString(code) != "" {
		return fmt.Errorf("retry forbidden: workflow disarms errexit")
	}
	if hasShellRetry(code) {
		return fmt.Errorf("retry forbidden: workflow adds a shell retry around tests")
	}
	return nil
}
