package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
)

// stubGhRecordingEveryCall shadows `gh` on PATH with a stub that logs EVERY
// invocation (including `repo view` and `pr create`) to a file and answers
// `repo view` / `pr create` so tests can prove whether the forge was called
// at all.
func stubGhRecordingEveryCall(t *testing.T, prURL string) string {
	t.Helper()
	dir := t.TempDir()
	logFile := filepath.Join(dir, "gh-calls.log")
	script := fmt.Sprintf(`#!/bin/sh
printf 'CALL:%%s\n' "$*" >> %[1]q
if [ "$1" = "repo" ]; then echo PUBLIC; exit 0; fi
if [ "$1" = "pr" ] && [ "$2" = "create" ]; then
  echo %[2]q
  exit 0
fi
echo "unexpected gh argv: $*" 1>&2
exit 1
`, logFile, prURL)
	ghPath := filepath.Join(dir, "gh")
	//nolint:gosec // G306: stub executable must carry the exec bit.
	if err := testexec.WriteFile(ghPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write gh stub: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logFile
}

// TestRunBackstop_EmptyDiffDeliveryOutcomes table-tests the empty-diff check
// before pushing or calling the forge:
//   - zero commits beyond base with a clean tree (or only excluded artifacts,
//     or zero commits beyond an explicit BaseRef): no push, no forge call,
//     outcome == no_changes, message carries the agent's final text (not
//     "work completed, pushed");
//   - one commit beyond base: unchanged push + PR create;
//   - uncommitted changes only: existing auto-commit path then push + PR create.
func TestRunBackstop_EmptyDiffDeliveryOutcomes(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}

	const wantPRURL = "https://github.com/example/project/pull/501"
	const finalExplanation = "No change needed: already implemented in pkg/handler.go."

	cases := []struct {
		name           string
		baseRef        string
		summary        string
		setup          func(t *testing.T, remote, repo, session string)
		wantNoChanges  bool
		wantPushed     bool
		wantPRCreated  bool
		wantForgeCalls bool
		wantDiagSubstr string
	}{
		{
			name:    "zero commits beyond base and clean tree",
			summary: finalExplanation,
			setup: func(t *testing.T, _, repo, session string) {
				gitRun(t, repo, "checkout", "-q", "-b", session)
			},
			wantNoChanges:  true,
			wantPushed:     false,
			wantPRCreated:  false,
			wantForgeCalls: false,
			wantDiagSubstr: finalExplanation,
		},
		{
			name:    "zero commits beyond base with only excluded build artifacts",
			summary: finalExplanation,
			setup: func(t *testing.T, _, repo, session string) {
				gitRun(t, repo, "checkout", "-q", "-b", session)
				writeFile(t, repo, "node_modules/pkg/index.js", "// build artifact\n")
				writeFile(t, repo, ".donmai/code-index/index.json", `{"generated":true}`)
			},
			wantNoChanges:  true,
			wantPushed:     false,
			wantPRCreated:  false,
			wantForgeCalls: false,
			wantDiagSubstr: finalExplanation,
		},
		{
			name:    "zero commits beyond explicit BaseRef ahead of main",
			baseRef: "develop",
			summary: finalExplanation,
			setup: func(t *testing.T, _, repo, session string) {
				// develop in backstopRemoteFixture is 2 commits ahead of main.
				// Branching from origin/develop leaves 0 commits beyond develop
				// even though HEAD is 2 commits ahead of origin/main.
				gitRun(t, repo, "checkout", "-q", "-b", session, "origin/develop")
			},
			wantNoChanges:  true,
			wantPushed:     false,
			wantPRCreated:  false,
			wantForgeCalls: false,
			wantDiagSubstr: finalExplanation,
		},
		{
			name:    "one commit beyond base pushes and creates PR",
			summary: "Implemented the requested fix.",
			setup: func(t *testing.T, _, repo, session string) {
				gitRun(t, repo, "checkout", "-q", "-b", session)
				writeFile(t, repo, "src/committed.go", "package committed\n")
				gitRun(t, repo, "add", "src/committed.go")
				gitRun(t, repo, "commit", "-q", "-m", "feat: add committed file")
			},
			wantNoChanges:  false,
			wantPushed:     true,
			wantPRCreated:  true,
			wantForgeCalls: true,
		},
		{
			name:    "uncommitted changes only auto-commits then pushes and creates PR",
			summary: "Left changes unstaged.",
			setup: func(t *testing.T, _, repo, session string) {
				gitRun(t, repo, "checkout", "-q", "-b", session)
				writeFile(t, repo, "src/uncommitted.go", "package uncommitted\n")
			},
			wantNoChanges:  false,
			wantPushed:     true,
			wantPRCreated:  true,
			wantForgeCalls: true,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			remote, repo := backstopRemoteFixture(t)
			session := fmt.Sprintf("agent/empty-diff-%d", i)
			beforeRefs := remoteRefs(t, remote)
			tc.setup(t, remote, repo, session)

			ghLog := stubGhRecordingEveryCall(t, wantPRURL)

			qw := QueuedWork{QueuedWork: queuedWorkBase(fmt.Sprintf("EMPTY-%d", i))}
			qw.SessionID = fmt.Sprintf("sess-empty-diff-%d", i)
			qw.BaseRef = tc.baseRef

			res := &Result{
				Result: agent.Result{
					WorktreePath: repo,
					Summary:      tc.summary,
				},
			}
			report := minimalRunner(t).runBackstop(context.Background(), qw, session, res, nil)

			if report.NoChanges != tc.wantNoChanges {
				t.Errorf("report.NoChanges = %v; want %v (report=%+v)", report.NoChanges, tc.wantNoChanges, report)
			}
			if tc.wantNoChanges {
				if report.DeliveryOutcome != agent.DeliveryOutcomeNoChanges {
					t.Errorf("report.DeliveryOutcome = %q; want %q", report.DeliveryOutcome, agent.DeliveryOutcomeNoChanges)
				}
			} else if report.DeliveryOutcome != "" {
				t.Errorf("report.DeliveryOutcome = %q; want empty", report.DeliveryOutcome)
			}
			if report.Pushed != tc.wantPushed {
				t.Errorf("report.Pushed = %v; want %v", report.Pushed, tc.wantPushed)
			}
			if report.PRCreated != tc.wantPRCreated {
				t.Errorf("report.PRCreated = %v; want %v", report.PRCreated, tc.wantPRCreated)
			}

			afterRefs := remoteRefs(t, remote)
			_, remoteBranchExists := afterRefs["refs/heads/"+session]
			if remoteBranchExists != tc.wantPushed {
				t.Errorf("remote branch refs/heads/%s exists = %v; want %v", session, remoteBranchExists, tc.wantPushed)
			}
			if !tc.wantPushed {
				for ref, sha := range afterRefs {
					if beforeRefs[ref] != sha {
						t.Errorf("remote ref %s changed (%q -> %q) when no push should have occurred", ref, beforeRefs[ref], sha)
					}
				}
			}

			rawCalls, err := os.ReadFile(ghLog) //nolint:gosec // G304: path created by this test.
			if tc.wantForgeCalls {
				if err != nil {
					t.Fatalf("expected forge call, but gh log unreadable: %v", err)
				}
				if !strings.Contains(string(rawCalls), "CALL:pr create") {
					t.Errorf("gh calls = %q; want a pr create call", rawCalls)
				}
				if report.PRURL != wantPRURL {
					t.Errorf("report.PRURL = %q; want %q", report.PRURL, wantPRURL)
				}
			} else {
				if err == nil {
					t.Errorf("forge was called when zero commits existed; gh calls:\n%s", rawCalls)
				} else if !os.IsNotExist(err) {
					t.Fatalf("unexpected error reading gh log: %v", err)
				}
				if report.PRURL != "" {
					t.Errorf("report.PRURL = %q; want empty", report.PRURL)
				}
				if strings.Contains(report.Diagnostics, "work completed, pushed") {
					t.Errorf("report.Diagnostics = %q; must not contain %q", report.Diagnostics, "work completed, pushed")
				}
				if tc.wantDiagSubstr != "" && !strings.Contains(report.Diagnostics, tc.wantDiagSubstr) {
					t.Errorf("report.Diagnostics = %q; want it to contain %q", report.Diagnostics, tc.wantDiagSubstr)
				}
			}
		})
	}
}

// TestFormatNoChangesMessage table-tests message formatting, fallback,
// truncation bounds, UTF-8 rune safety, and secret redaction for the
// no_changes outcome.
func TestFormatNoChangesMessage(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		input       string
		wantExact   string
		wantSubstr  string
		wantAbsent  string
		wantClipped bool
	}{
		{
			name:      "empty falls back to default",
			input:     "",
			wantExact: defaultNoChangesMessage,
		},
		{
			name:      "whitespace only falls back to default",
			input:     "   \n\t  ",
			wantExact: defaultNoChangesMessage,
		},
		{
			name:       "short explanation preserved verbatim",
			input:      "No change needed: already implemented.",
			wantExact:  "no changes to deliver: No change needed: already implemented.",
			wantSubstr: "No change needed: already implemented.",
		},
		{
			name:        "long ASCII explanation truncated within bound",
			input:       "Already implemented. " + strings.Repeat("details ", 120),
			wantSubstr:  "Already implemented.",
			wantClipped: true,
		},
		{
			name:        "long multibyte explanation truncated on rune boundary",
			input:       "Already implemented: " + strings.Repeat("日本語テスト", 100),
			wantSubstr:  "Already implemented:",
			wantClipped: true,
		},
		{
			name:       "secret-shaped token redacted before inclusion",
			input:      "Already implemented; token ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 not needed.",
			wantSubstr: "Already implemented;",
			wantAbsent: "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := formatNoChangesMessage(tc.input)
			if !utf8.ValidString(got) {
				t.Fatalf("formatNoChangesMessage returned invalid UTF-8: %q", got)
			}
			if len(got) > maxNoChangesMessageBytes {
				t.Errorf("len(formatNoChangesMessage) = %d; want <= %d", len(got), maxNoChangesMessageBytes)
			}
			if strings.Contains(got, "work completed, pushed") {
				t.Errorf("message = %q; must not contain %q", got, "work completed, pushed")
			}
			if tc.wantExact != "" && got != tc.wantExact {
				t.Errorf("formatNoChangesMessage = %q; want %q", got, tc.wantExact)
			}
			if tc.wantSubstr != "" && !strings.Contains(got, tc.wantSubstr) {
				t.Errorf("formatNoChangesMessage = %q; want substring %q", got, tc.wantSubstr)
			}
			if tc.wantAbsent != "" && strings.Contains(got, tc.wantAbsent) {
				t.Errorf("formatNoChangesMessage = %q; must not contain %q", got, tc.wantAbsent)
			}
			if tc.wantClipped && !strings.HasSuffix(got, noChangesTruncatedSuffix) {
				t.Errorf("formatNoChangesMessage = %q; want truncation suffix %q", got, noChangesTruncatedSuffix)
			}
		})
	}
}

// TestRun_EmptyDiffReportsNoChangesTerminalStatus exercises the full Runner.Run
// loop end-to-end when a headless PR-requiring session ends cleanly with zero
// commits and a clean worktree. It verifies that neither git push nor the
// forge CLI is called, and that the terminal /status payload reports the
// distinct typed no_changes outcome carrying the agent's final explanation.
func TestRun_EmptyDiffReportsNoChangesTerminalStatus(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}

	const agentFinalText = "No change needed: the guard is already implemented and tested."
	ghLog := stubGhRecordingEveryCall(t, "https://github.com/example/repo/pull/999")
	platform := newRecordingPlatformServer(t)

	res, _ := runScriptedSession(t, scriptedSession{
		platform:     platform,
		workType:     WorkTypeDevelopmentStr,
		repository:   followUpRepository,
		skipSteering: true,
		backstop:     true,
		turns: []verdictScriptTurn{{
			text: agentFinalText,
		}},
	})

	if res.FailureMode != FailureNoChanges {
		t.Fatalf("FailureMode = %q; want %q (status=%q error=%q)", res.FailureMode, FailureNoChanges, res.Status, res.Error)
	}
	if res.DeliveryOutcome != agent.DeliveryOutcomeNoChanges {
		t.Fatalf("DeliveryOutcome = %q; want %q", res.DeliveryOutcome, agent.DeliveryOutcomeNoChanges)
	}
	if res.BackstopReport == nil || !res.BackstopReport.NoChanges {
		t.Fatalf("BackstopReport = %+v; want NoChanges=true", res.BackstopReport)
	}
	if res.BackstopReport.Pushed || res.BackstopReport.PRCreated || res.PullRequestURL != "" {
		t.Fatalf("BackstopReport = %+v PullRequestURL = %q; want no push and no PR", res.BackstopReport, res.PullRequestURL)
	}
	if !strings.Contains(res.Error, agentFinalText) {
		t.Errorf("res.Error = %q; want it to contain %q", res.Error, agentFinalText)
	}
	if strings.Contains(res.Error, "work completed, pushed") {
		t.Errorf("res.Error = %q; must not contain %q", res.Error, "work completed, pushed")
	}
	if rawCalls, err := os.ReadFile(ghLog); err == nil { //nolint:gosec // G304: path created by this test.
		t.Errorf("forge was invoked on empty diff; gh calls:\n%s", rawCalls)
	} else if !os.IsNotExist(err) {
		t.Fatalf("unexpected error reading gh log: %v", err)
	}

	// Verify the terminal /status payload posted to the control plane carries
	// the distinct typed outcome and the agent's explanation.
	status := platform.terminalStatus(t)
	var failureMode, deliveryOutcome string
	if err := json.Unmarshal(status["failureMode"], &failureMode); err != nil {
		t.Fatalf("decode status.failureMode (%s): %v", status["failureMode"], err)
	}
	if err := json.Unmarshal(status["deliveryOutcome"], &deliveryOutcome); err != nil {
		t.Fatalf("decode status.deliveryOutcome (%s): %v", status["deliveryOutcome"], err)
	}
	if failureMode != FailureNoChanges {
		t.Errorf("posted failureMode = %q; want %q", failureMode, FailureNoChanges)
	}
	if deliveryOutcome != string(agent.DeliveryOutcomeNoChanges) {
		t.Errorf("posted deliveryOutcome = %q; want %q", deliveryOutcome, agent.DeliveryOutcomeNoChanges)
	}
	var errEnv struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(status["error"], &errEnv); err != nil {
		t.Fatalf("decode status.error (%s): %v", status["error"], err)
	}
	if !strings.Contains(errEnv.Message, agentFinalText) {
		t.Errorf("posted error.message = %q; want it to contain %q", errEnv.Message, agentFinalText)
	}
	if strings.Contains(errEnv.Message, "work completed, pushed") {
		t.Errorf("posted error.message = %q; must not contain %q", errEnv.Message, "work completed, pushed")
	}
}
