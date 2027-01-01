//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package daemon

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testexec"
)

// TestRunSetupWizard_GitRemoteSuggestionIsBounded runs the wizard's real
// repository suggestion against a stub git on a test PATH. A git that never
// answers must not hold setup: the wizard reaches its next prompt, says the
// suggestion did not finish, and leaves no git process behind. A git that
// answers keeps the suggestion as before; a git with no remote, or no git
// at all, says so.
func TestRunSetupWizard_GitRemoteSuggestionIsBounded(t *testing.T) {
	const nextPrompt = "Add another project?"
	cases := []struct {
		name string
		// body is the stub git script after its first line, which records
		// the prompt setting git was given. STUB is replaced with its dir.
		// Empty means no git at all: PATH holds only the empty stub dir.
		body string
		// limit is generous for a stub that answers at once, so only the
		// hanging stub depends on the limit being reached.
		limit       time.Duration
		answers     []string
		wantLine    string
		notWant     []string
		wantProject string
		hangs       bool
	}{
		{
			name:        "remote found keeps the suggestion",
			body:        "echo git@github.com:acme/repo.git\n",
			limit:       time.Minute,
			answers:     []string{"y", "n"}, // add the detected repo, add another
			wantLine:    "  Detected: github.com/acme/repo  [add?] [Y/n]: ",
			notWant:     []string{"No repository suggested"},
			wantProject: "github.com/acme/repo",
		},
		{
			name:     "no remote says so",
			body:     "echo 'error: No such remote' >&2\nexit 2\n",
			limit:    time.Minute,
			answers:  []string{"n"},
			wantLine: "  No repository suggested: no git remote named origin was found here.\n",
			notWant:  []string{"Detected: github.com", "did not finish"},
		},
		{
			name:     "git not installed says so",
			limit:    time.Minute,
			answers:  []string{"n"},
			wantLine: "  No repository suggested: git is not available.\n",
			notWant:  []string{"Detected: github.com", "did not finish", "no git remote named origin"},
		},
		{
			name: "git that never answers is stopped at the limit",
			// The background child holds git's output pipe open, so only
			// stopping the whole process group lets setup go on cleanly.
			body:     "sleep 120 &\necho $! > STUB/child.pid\necho $$ > STUB/git.pid\nwait\n",
			limit:    2 * time.Second,
			answers:  []string{"n"},
			wantLine: "  No repository suggested: \"git remote get-url origin\" did not finish within 2s.\n",
			notWant:  []string{"Detected: github.com", "no git remote named origin"},
			hangs:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubDir := t.TempDir()
			if tc.body == "" {
				t.Setenv("PATH", stubDir)
			} else {
				script := "#!/bin/sh\nprintf '%s\\n' \"${GIT_TERMINAL_PROMPT-unset}\" > STUB/prompt\n" + tc.body
				script = strings.ReplaceAll(script, "STUB", stubDir)
				if err := testexec.WriteFile(filepath.Join(stubDir, "git"), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", stubDir+":/usr/bin:/bin")
			}
			t.Cleanup(func() { killRecordedStubProcesses(stubDir) })

			answers := append([]string{
				"my-machine", "home-net", "y", // machine
				"2", "1024", "4", "y", // capacity
				"1", "https://example.invalid", "synthetic-token", "y", // remote orchestrator
			}, tc.answers...)
			answers = append(answers, "n", "y", "stable", "manual", "30", "y") // admission, continue, updates
			tru := true
			var out bytes.Buffer
			type result struct {
				cfg *Config
				err error
			}
			done := make(chan result, 1)
			go func() {
				cfg, err := RunSetupWizard(WizardOptions{
					Stdin:            strings.NewReader(strings.Join(answers, "\n") + "\n"),
					Stdout:           &out,
					IsTTY:            &tru,
					CPUCount:         4,
					MemoryMB:         8192,
					SkipPing:         true,
					gitRemoteTimeout: tc.limit,
				})
				done <- result{cfg, err}
			}()
			var got result
			select {
			case got = <-done:
			case <-time.After(time.Minute):
				t.Fatalf("setup did not reach the step after the repository suggestion within a minute")
			}
			if got.err != nil {
				t.Fatalf("RunSetupWizard: %v\n%s", got.err, out.String())
			}
			text := out.String()
			at := strings.Index(text, tc.wantLine)
			if at < 0 {
				t.Fatalf("output lacks %q:\n%s", tc.wantLine, text)
			}
			if !strings.Contains(text[at:], nextPrompt) {
				t.Fatalf("wizard did not reach %q after %q:\n%s", nextPrompt, tc.wantLine, text)
			}
			for _, unwanted := range tc.notWant {
				if strings.Contains(text, unwanted) {
					t.Fatalf("output has %q:\n%s", unwanted, text)
				}
			}
			var repos []string
			for _, p := range got.cfg.EffectiveProjectConfigs() {
				repos = append(repos, p.Repository)
			}
			if tc.wantProject != "" && (len(repos) != 1 || repos[0] != tc.wantProject) {
				t.Fatalf("projects = %v, want [%s]", repos, tc.wantProject)
			}
			if tc.wantProject == "" && len(repos) != 0 {
				t.Fatalf("projects = %v, want none", repos)
			}
			if tc.body == "" {
				return
			}
			prompt, err := os.ReadFile(filepath.Join(stubDir, "prompt"))
			if err != nil {
				t.Fatalf("stub git did not run: %v", err)
			}
			if strings.TrimSpace(string(prompt)) != "0" {
				t.Fatalf("git ran with GIT_TERMINAL_PROMPT=%q, want 0", strings.TrimSpace(string(prompt)))
			}
			if tc.hangs {
				for _, name := range []string{"git.pid", "child.pid"} {
					pid := readStubPID(t, filepath.Join(stubDir, name))
					if !processGoneWithin(pid, 30*time.Second) {
						t.Fatalf("%s %d still running after setup moved on", name, pid)
					}
				}
			}
		})
	}
}

func readStubPID(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("stub git did not record its process before the limit: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		t.Fatalf("stub git recorded an unusable process id %q", raw)
	}
	return pid
}

// processGoneWithin polls instead of asserting at once: a killed child that
// was reparented is reaped by the system on its own schedule.
func processGoneWithin(pid int, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// killRecordedStubProcesses keeps a failed run from leaving the stub behind.
func killRecordedStubProcesses(stubDir string) {
	for _, name := range []string{"child.pid", "git.pid"} {
		raw, err := os.ReadFile(filepath.Join(stubDir, name)) //nolint:gosec // G703: stubDir is the test's own temp dir, joined with a fixed name
		if err != nil {
			continue
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 1 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}
