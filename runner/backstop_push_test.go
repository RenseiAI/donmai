package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cgi" //nolint:gosec // G504: concerns Go before 1.6.3; a test-only server for git http-backend.
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/runtime/heartbeat"
)

// pushRemote is a local smart-HTTP git server that accepts one token at a
// time, and a clone whose credential helper answers from a file. A test moves
// both files, so tokens expire and are replaced at exact points, not by time.
type pushRemote struct {
	bare, repo string
	// accepted holds the token the server accepts now; offered the token the
	// credential helper hands out now; asked one line per question to it.
	accepted, offered, asked string
	hookRuns                 string
}

const (
	oldPushToken = "tok-old-3f9c"
	newPushToken = "tok-new-81be"
)

// useShell is a script line that sets the content of path.
func useShell(path, content string) string {
	return fmt.Sprintf("printf %%s %s > %q\n", content, path)
}

// ignoreHostGitConfig: no credential of the host may answer instead of the
// helper of a pushRemote.
func ignoreHostGitConfig(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// newPushRemote needs ignoreHostGitConfig in the test or its parent.
func newPushRemote(t *testing.T, session string) *pushRemote {
	t.Helper()
	execPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Skipf("git --exec-path: %v", err)
	}
	backend := filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Skipf("git http-backend is not installed: %v", err)
	}
	state := t.TempDir()
	p := &pushRemote{
		accepted: filepath.Join(state, "accepted"),
		offered:  filepath.Join(state, "offered"),
		asked:    filepath.Join(state, "asked"),
		hookRuns: filepath.Join(state, "hook-runs"),
	}
	writeFile(t, state, "accepted", oldPushToken)
	writeFile(t, state, "offered", oldPushToken)

	p.bare, p.repo = backstopRemoteFixture(t)
	gitRun(t, p.bare, "config", "http.receivepack", "true")
	handler := &cgi.Handler{Path: backend, Env: []string{
		"GIT_PROJECT_ROOT=" + p.bare, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=x",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*",
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accepted, readErr := os.ReadFile(p.accepted)
		if _, token, ok := r.BasicAuth(); readErr != nil || !ok || token != string(accepted) {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	helper := filepath.Join(state, "helper")
	p.script(t, helper, fmt.Sprintf(`[ "$1" = get ] || exit 0
echo asked >> %[1]q
echo username=x
echo "password=$(cat %[2]q)"
`, p.asked, p.offered))
	gitRun(t, p.repo, "remote", "set-url", "origin", srv.URL)
	gitRun(t, p.repo, "config", "credential.helper", helper)
	gitRun(t, p.repo, "checkout", "-q", "-b", session)
	writeFile(t, p.repo, "src/fix.go", "package fix\n")
	return p
}

func (p *pushRemote) script(t *testing.T, path, body string) {
	t.Helper()
	//nolint:gosec // G306: a script must carry the exec bit.
	if err := testexec.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// aWhile is the part of a hook during which a test lets time pass: the hook
// says that it runs, and goes on when the test says so.
func (p *pushRemote) aWhile() string {
	return fmt.Sprintf("touch %q; until [ -e %q ]; do sleep 0.02; done\n", p.hookRuns+".waits", p.hookRuns+".goes-on")
}

// letPass moves clock by d as soon as a hook is in aWhile.
func (p *pushRemote) letPass(ctx context.Context, clock *fakeClock, d time.Duration) {
	for ctx.Err() == nil {
		if _, err := os.Stat(p.hookRuns + ".waits"); err == nil {
			clock.advance(d)
			_ = os.WriteFile(p.hookRuns+".goes-on", nil, 0o600)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// installHook installs a pre-push hook that counts its runs.
func (p *pushRemote) installHook(t *testing.T, body string) {
	t.Helper()
	p.installHookNamed(t, "pre-push", fmt.Sprintf("cat > /dev/null\necho run >> %q\n%s", p.hookRuns, body))
}

func (p *pushRemote) installHookNamed(t *testing.T, name, body string) {
	t.Helper()
	dir := filepath.Join(p.repo, ".git", "hooks")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	p.script(t, filepath.Join(dir, name), body)
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // G304: test-owned path.
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func setDuration(t *testing.T, target *time.Duration, value time.Duration) {
	t.Helper()
	previous := *target
	*target = value
	t.Cleanup(func() { *target = previous })
}

// TestGitPush_TokenThatExpiresDuringThePrePushHookIsRefused records the git
// behaviour publishHead is built around: a plain push asks the credential
// helper once, before the hook, and uploads with that answer after the hook,
// also when the helper has a newer token by then.
func TestGitPush_TokenThatExpiresDuringThePrePushHookIsRefused(t *testing.T) {
	const session = "agent/plain-push"
	ignoreHostGitConfig(t)
	p := newPushRemote(t, session)
	p.installHook(t, useShell(p.accepted, newPushToken)+useShell(p.offered, newPushToken))

	out, err := runGit(context.Background(), p.repo, gitIdentity{}, "push", "origin", "HEAD:refs/heads/"+session)
	if err == nil {
		t.Fatalf("plain push succeeded; git now asks for a credential after the hook:\n%s", out)
	}
	if !strings.Contains(out, "HTTP 401") || !pushAuthRefusedRE.MatchString(out) {
		t.Errorf("output = %q; want git's HTTP 401 refusal, recognised by pushAuthRefusedRE", out)
	}
	if got := countLines(t, p.asked); got != 1 {
		t.Errorf("credential helper asked %d times; want once, before the hook", got)
	}
}

// TestRunBackstop_PushSurvivesSlowHooksAndExpiredTokens drives the backstop
// against a real smart-HTTP remote and a real pre-push hook. No case waits for
// a limit: a fakeClock says how long a hook took.
//
//nolint:tparallel // the environment is set once for all cases, which a parallel test may not do.
func TestRunBackstop_PushSurvivesSlowHooksAndExpiredTokens(t *testing.T) {
	cases := []struct {
		name string
		// arrange installs hooks and moves tokens.
		arrange    func(t *testing.T, p *pushRemote)
		wantPushed bool
		// hookTakes is the time that passes during the hook's aWhile.
		hookTakes time.Duration
		// wantDiagnostics must all appear when the push fails.
		wantDiagnostics []string
		wantHookRuns    int
		// continued: the session continues a pull request whose branch is the
		// session branch; wantDiverged says that its head moved meanwhile.
		continued, wantDiverged bool
	}{
		{
			name: "token expires while the hook runs",
			arrange: func(t *testing.T, p *pushRemote) {
				p.installHook(t, useShell(p.accepted, newPushToken)+useShell(p.offered, newPushToken))
			},
			wantPushed:   true,
			wantHookRuns: 1,
		},
		{
			name: "replacement token arrives only after the upload was refused",
			arrange: func(t *testing.T, p *pushRemote) {
				p.installHook(t, useShell(p.accepted, newPushToken))
				// The second answer (the upload's first) is still the old
				// token; the refresh lands right after it.
				p.script(t, filepath.Join(filepath.Dir(p.asked), "helper"), fmt.Sprintf(`[ "$1" = get ] || exit 0
echo asked >> %[1]q
echo username=x
echo "password=$(cat %[2]q)"
[ "$(wc -l < %[1]q)" -lt 2 ] || %[3]s`, p.asked, p.offered, useShell(p.offered, newPushToken)))
			},
			wantPushed:   true,
			wantHookRuns: 1,
		},
		{
			name: "no replacement token ever arrives",
			arrange: func(t *testing.T, p *pushRemote) {
				p.installHook(t, useShell(p.accepted, newPushToken))
			},
			wantDiagnostics: []string{"the upload (the pre-push hook had passed) failed", "Authentication failed"},
			wantHookRuns:    1,
		},
		{
			name: "token has expired before the hook runs",
			arrange: func(t *testing.T, p *pushRemote) {
				p.installHook(t, "")
				writeFile(t, filepath.Dir(p.accepted), "accepted", newPushToken)
				// The first answer is the old token; the refresh lands right
				// after it.
				p.script(t, filepath.Join(filepath.Dir(p.asked), "helper"), fmt.Sprintf(`[ "$1" = get ] || exit 0
echo asked >> %[1]q
echo username=x
echo "password=$(cat %[2]q)"
%[3]s`, p.asked, p.offered, useShell(p.offered, newPushToken)))
			},
			wantPushed:   true,
			wantHookRuns: 1,
		},
		{
			name: "head of the continued pull request moves, and the hook is slow",
			arrange: func(t *testing.T, p *pushRemote) {
				p.installHook(t, p.aWhile())
				gitRun(t, p.bare, "update-ref", "refs/heads/"+gitRun(t, p.repo, "branch", "--show-current"), "refs/heads/develop")
			},
			hookTakes:       20 * time.Minute,
			continued:       true,
			wantDiverged:    true,
			wantDiagnostics: []string{"moved after dispatch"},
			wantHookRuns:    1,
		},
		{
			name: "hook runs longer than the limits of the other steps",
			arrange: func(t *testing.T, p *pushRemote) {
				p.installHook(t, p.aWhile())
			},
			hookTakes:    20 * time.Minute,
			wantPushed:   true,
			wantHookRuns: 1,
		},
		{
			name: "hook never ends",
			arrange: func(t *testing.T, p *pushRemote) {
				p.installHook(t, "sleep 300 &\necho $! > "+strconv.Quote(p.hookRuns+".pid")+"\n"+p.aWhile()+"wait\n")
			},
			hookTakes:       31 * time.Minute,
			wantDiagnostics: []string{"pre-push hook", "did not finish within its limit of 30m0s"},
			wantHookRuns:    1,
		},
		{
			name: "hook refuses the push",
			arrange: func(t *testing.T, p *pushRemote) {
				p.installHook(t, "echo 'type check failed: HTTP 401 is not handled'\necho 'token=ghp_0123456789abcdefghijABCDEFGHIJ456789'\nexit 1\n")
			},
			wantDiagnostics: []string{"pre-push hook", "type check failed"},
			wantHookRuns:    1,
		},
		{
			name: "hook leaves a process behind that holds the output open",
			arrange: func(t *testing.T, p *pushRemote) {
				p.installHook(t, "sleep 20 &\n")
			},
			wantPushed:   true,
			wantHookRuns: 1,
		},
		{
			name: "commit hook runs longer than the limits of the other steps",
			arrange: func(t *testing.T, p *pushRemote) {
				p.installHook(t, "")
				p.installHookNamed(t, "pre-commit", p.aWhile())
			},
			hookTakes:    20 * time.Minute,
			wantPushed:   true,
			wantHookRuns: 1,
		},
		{
			name: "commit hook never ends",
			arrange: func(t *testing.T, p *pushRemote) {
				p.installHook(t, "")
				p.installHookNamed(t, "pre-commit", "sleep 300 &\necho $! > "+strconv.Quote(p.hookRuns+".pid")+"\n"+p.aWhile()+"wait\n")
			},
			hookTakes:       31 * time.Minute,
			wantDiagnostics: []string{"git commit", "commit hooks", "did not finish within its limit of 30m0s"},
		},
		{
			name: "commit hook refuses the commit",
			arrange: func(t *testing.T, p *pushRemote) {
				p.installHook(t, "")
				p.installHookNamed(t, "pre-commit", "echo 'lint failed in src/fix.go'\necho 'token=ghp_0123456789abcdefghijABCDEFGHIJ456789'\nexit 1\n")
			},
			wantDiagnostics: []string{"git commit", "commit hooks", "lint failed in src/fix.go"},
		},
	}
	const pullRequest = "https://github.com/example/repo/pull/1"
	ignoreHostGitConfig(t)
	stubGhRecordingArgs(t, pullRequest)
	setDuration(t, &backstopAuthRetryDelay, 10*time.Millisecond)
	setDuration(t, &backstopWaitDelay, time.Second)
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			session := fmt.Sprintf("agent/push-%d", i)
			p := newPushRemote(t, session)
			tc.arrange(t, p)
			clock, ctx := newFakeClock()
			go p.letPass(t.Context(), clock, tc.hookTakes)

			res := &Result{}
			res.WorktreePath = p.repo
			qw := QueuedWork{QueuedWork: queuedWorkBase("ENG-88")}
			if tc.continued {
				qw.Repository = p.bare
				qw.ContinuePullRequest = &prompt.ContinuePullRequest{Number: 1, HeadRef: session}
			}
			before := remoteRefs(t, p.bare)["refs/heads/"+session]
			r := minimalRunner(t)
			var logged strings.Builder
			r.logger = slog.New(slog.NewTextHandler(&logged, nil))
			report := r.runBackstop(ctx, qw, session, res, nil)

			// What an ended context would make of the checks before the push.
			if strings.Contains(logged.String(), "detached HEAD") {
				t.Errorf("the checkout is on the session branch, but the log says otherwise:\n%s", logged.String())
			}

			if report.Pushed != tc.wantPushed {
				t.Fatalf("Pushed = %t; want %t (diagnostics: %s)", report.Pushed, tc.wantPushed, report.Diagnostics)
			}
			// Pushed work without its pull request is not delivered.
			if tc.wantPushed && report.PRURL != pullRequest {
				t.Errorf("PRURL = %q; want %q (diagnostics: %s)", report.PRURL, pullRequest, report.Diagnostics)
			}
			if report.ContinueDiverged != tc.wantDiverged {
				t.Errorf("ContinueDiverged = %t; want %t (diagnostics: %s)", report.ContinueDiverged, tc.wantDiverged, report.Diagnostics)
			}
			published := remoteRefs(t, p.bare)["refs/heads/"+session]
			if head := gitRun(t, p.repo, "rev-parse", "HEAD"); tc.wantPushed && published != head {
				t.Errorf("remote session branch = %q; want HEAD %s", published, head)
			} else if !tc.wantPushed && published != before {
				t.Errorf("remote session branch = %q; want it as before (%q)", published, before)
			}
			for _, want := range tc.wantDiagnostics {
				if !strings.Contains(report.Diagnostics, want) {
					t.Errorf("diagnostics = %q; want %q", report.Diagnostics, want)
				}
			}
			for _, secret := range []string{oldPushToken, newPushToken, "ghp_"} {
				if strings.Contains(report.Diagnostics, secret) {
					t.Errorf("diagnostics carry a token: %q", report.Diagnostics)
				}
			}
			if got := countLines(t, p.hookRuns); got != tc.wantHookRuns {
				t.Errorf("hook ran %d times; want %d", got, tc.wantHookRuns)
			}
			if pid, err := os.ReadFile(p.hookRuns + ".pid"); err == nil {
				requireProcessGone(t, strings.TrimSpace(string(pid)))
			}
		})
	}
}

// requireProcessGone fails unless the process has ended, or ends shortly: an
// orphan stays visible until init has reaped it.
func requireProcessGone(t *testing.T, raw string) {
	t.Helper()
	pid, err := strconv.Atoi(raw)
	if err != nil {
		t.Fatalf("pid %q: %v", raw, err)
	}
	for deadline := time.Now().Add(testlimit.Hang); ; time.Sleep(20 * time.Millisecond) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d, started by the hook, still runs after the limit ended the push", pid)
		}
	}
}

// TestBackstopContext pins when a running backstop is stopped: a session that
// is cancelled or loses its ownership may no longer push; one that only ran
// out of time still delivers its work.
func TestBackstopContext(t *testing.T) {
	expired := func() (context.Context, context.CancelFunc) {
		return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	}
	live := func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) }
	cases := []struct {
		name          string
		parent        func() (context.Context, context.CancelFunc)
		cancelBefore  bool
		cancelAfter   bool
		loseOwnership bool
		wantStopped   bool
	}{
		{name: "session goes on", parent: live},
		{name: "session cancelled during the backstop", parent: live, cancelAfter: true, wantStopped: true},
		{name: "ownership lost during the backstop", parent: live, loseOwnership: true, wantStopped: true},
		{name: "ownership lost after the time was over", parent: expired, loseOwnership: true, wantStopped: true},
		{name: "time was over before", parent: expired},
		{name: "already cancelled before", parent: live, cancelBefore: true},
		{
			name: "session cancelled after the time was over",
			parent: func() (context.Context, context.CancelFunc) {
				caller, stop := context.WithCancel(context.Background())
				limited, cancel := context.WithDeadline(withCallerContext(caller), time.Now().Add(-time.Second))
				t.Cleanup(cancel)
				return limited, stop
			},
			cancelAfter: true,
			wantStopped: true,
		},
		{
			name: "time runs out during the backstop",
			parent: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 20*time.Millisecond)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent, cancelParent := tc.parent()
			defer cancelParent()
			if tc.cancelBefore {
				cancelParent()
			}
			lost := make(chan struct{})
			ctx, cancel := backstopContext(parent, lost)
			defer cancel()
			if tc.cancelAfter {
				cancelParent()
			}
			if tc.loseOwnership {
				close(lost)
			}
			if tc.wantStopped {
				select {
				case <-ctx.Done():
				case <-time.After(testlimit.Hang):
					t.Fatal("the backstop was not stopped")
				}
				if cause := context.Cause(ctx); cause != errBackstopStopped {
					t.Errorf("cause = %v; want %v", cause, errBackstopStopped)
				}
				return
			}
			select {
			case <-ctx.Done():
				t.Errorf("the backstop was stopped: %v", context.Cause(ctx))
			case <-time.After(200 * time.Millisecond):
			}
		})
	}
}

// TestRunBackstop_StoppedSessionEndsTheHook proves that a session that loses
// its right to push ends a running hook and publishes nothing.
func TestRunBackstop_StoppedSessionEndsTheHook(t *testing.T) {
	const session = "agent/stopped"
	ignoreHostGitConfig(t)
	p := newPushRemote(t, session)
	p.installHook(t, "sleep 300\n")
	lost := make(chan struct{})
	ctx, cancel := backstopContext(context.Background(), lost)
	defer cancel()
	go func() {
		defer close(lost)
		for deadline := time.Now().Add(testlimit.Hang); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(p.hookRuns); err == nil {
				return
			}
		}
	}()

	res := &Result{}
	res.WorktreePath = p.repo
	report := minimalRunner(t).runBackstop(ctx, QueuedWork{QueuedWork: queuedWorkBase("ENG-89")}, session, res, nil)
	if report.Pushed || !strings.Contains(report.Diagnostics, errBackstopStopped.Error()) {
		t.Errorf("report = %+v; want no push and the reason %q", report, errBackstopStopped)
	}
	if got := remoteRefs(t, p.bare)["refs/heads/"+session]; got != "" {
		t.Errorf("remote session branch = %q; want none", got)
	}
}

// TestRun_FailedPushNamesTheLimitAndTheSavedPatch drives a whole session whose
// final push fails for good: the result says which limit ran out and where the
// work is saved.
func TestRun_FailedPushNamesTheLimitAndTheSavedPatch(t *testing.T) {
	hooks := t.TempDir()
	p := &pushRemote{hookRuns: filepath.Join(t.TempDir(), "hook")}
	p.script(t, filepath.Join(hooks, "pre-push"), p.aWhile()+"sleep 300\n")
	clock, caller := newFakeClock()
	go p.letPass(t.Context(), clock, 31*time.Minute)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.hooksPath")
	t.Setenv("GIT_CONFIG_VALUE_0", hooks)
	stubGhRecordingArgs(t, "https://github.com/example/repo/pull/1")

	rescueDir := t.TempDir()
	res, _ := runScriptedSession(t, scriptedSession{
		workType:     "development",
		skipSteering: true,
		teardown:     true,
		backstop:     true,
		rescueDir:    rescueDir,
		caller:       caller,
		turns: []verdictScriptTurn{{
			files: map[string]string{"work.txt": "finished\n"},
			text:  "WORK_RESULT: passed",
		}},
	})
	if res.Status != "failed" || res.FailureMode != FailureBackstop {
		t.Fatalf("Status = %q (%s: %s); want failed (%s)", res.Status, res.FailureMode, res.Error, FailureBackstop)
	}
	patch := onlyRescuePatch(t, rescueDir)
	for _, want := range []string{"pre-push hook", "did not finish within its limit of 30m0s", patch} {
		if !strings.Contains(res.Error, want) {
			t.Errorf("Error = %q; want it to name %q", res.Error, want)
		}
	}
	if !slices.ContainsFunc(res.Result.PostSessionWarnings, func(w string) bool { return strings.Contains(w, patch) }) {
		t.Errorf("PostSessionWarnings = %q; want the saved patch named", res.Result.PostSessionWarnings)
	}
}

// finalPushPlatform is a platform double for a session whose pre-push hook has
// started: from then on it answers the ownership question by answer and
// records the step heartbeats and the moves of the work item.
type finalPushPlatform struct {
	started string // a file the hook creates
	mu      sync.Mutex
	steps   int // step heartbeats since the hook started
	moves   []string
}

func (f *finalPushPlatform) serve(t *testing.T, answer func() (int, string)) *recordingPlatformServer {
	t.Helper()
	rec := newRecordingPlatformServer(t)
	inner := rec.Config.Handler
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := os.Stat(f.started); err == nil {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			f.mu.Lock()
			refresh := strings.HasSuffix(r.URL.Path, "/lock-refresh")
			switch {
			case strings.HasSuffix(r.URL.Path, "/step-heartbeat"):
				f.steps++
			case strings.Contains(string(body), "updateIssue"):
				f.moves = append(f.moves, string(body))
			}
			f.mu.Unlock()
			if refresh {
				status, text := answer()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(text))
				return
			}
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	rec.Server = front
	return rec
}

// TestRun_SessionEndsDuringTheFinalPush drives whole sessions whose right to
// push ends, or whose time runs out, while the pre-push hook runs. A fakeClock
// ends the session's time.
//
//nolint:tparallel // the gh stub sets PATH, which a parallel test may not do; the cases share it.
func TestRun_SessionEndsDuringTheFinalPush(t *testing.T) {
	stubGhRecordingArgs(t, "https://github.com/example/repo/pull/1")
	const (
		kept      = `{"refreshed":true,"ok":true}`
		handedOff = `{"refreshed":false}`
		stop      = `{"refreshed":false,"stop":true}`
	)
	// The hook runs until the test ends it, at most for 40 seconds.
	const hook = "i=0; while [ $i -lt 400 ] && [ ! -e \"$dir/finish\" ]; do sleep 0.1; i=$((i+1)); done\ntouch \"$dir/done\"\n"
	for _, tc := range []struct {
		name string
		// timeEnds lets the session's time run out while the hook runs.
		timeEnds bool
		// refuse is the platform's answer once afterHook, or after the time is
		// over when it ends; before that the claim is confirmed.
		refuse       string
		refuseStatus int
		// afterHook lets the hook end first: only the question right before
		// the upload can notice the refusal.
		afterHook bool
		// hostStops cancels the caller's context after the time is over.
		hostStops bool

		wantPushed bool
		wantMode   string
		wantError  string
	}{
		{name: "stopped by an operator", refuse: stop, wantMode: FailureOperatorCancelled, wantError: "operator cancelled"},
		{name: "given to another worker", refuse: handedOff, wantMode: FailureLostOwnership, wantError: "ownership lost"},
		{name: "given to another worker after the time is over", timeEnds: true, refuse: handedOff, wantMode: FailureLostOwnership, wantError: "ownership lost"},
		{name: "given to another worker just before the upload", refuse: handedOff, afterHook: true, wantMode: FailureLostOwnership, wantError: "ownership lost"},
		{name: "claim refused by status just before the upload", refuse: "{}", refuseStatus: http.StatusConflict, afterHook: true, wantMode: FailureLostOwnership, wantError: "409"},
		{name: "host stops the session after the time is over", timeEnds: true, hostStops: true, wantMode: FailureTimeout, wantError: "stopped before its work was delivered"},
		{name: "time is over but the claim is kept", timeEnds: true, wantPushed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			touch := func(name string) { _ = os.WriteFile(filepath.Join(dir, name), nil, 0o600) }
			exists := func(name string) bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil } //nolint:gosec // G703: fixed names in a test directory.
			// Shorter than every limit of the final push.
			const limit = time.Minute
			clock, caller := newFakeClock()
			caller, stopCaller := context.WithCancel(caller)
			defer stopCaller()
			f := &finalPushPlatform{started: filepath.Join(dir, "started")}
			beats := 0 // since the time is over, or since the hook has started
			platform := f.serve(t, func() (int, string) {
				if tc.afterHook && !exists("done") {
					return http.StatusOK, kept
				}
				f.mu.Lock()
				beats++
				if beats == 1 {
					f.steps = 0
					if tc.timeEnds {
						clock.advance(limit)
					}
				}
				if beats == 2 && tc.refuseStatus != 0 {
					clock.advance(ownershipCheckTimeout) // the refusal has lasted
				}
				// More than can have been on their way when the time ended.
				enough := beats > 3 && f.steps > 3
				f.mu.Unlock()
				switch {
				case tc.hostStops:
					stopCaller()
				case tc.refuse != "":
					return max(tc.refuseStatus, http.StatusOK), tc.refuse
				case enough:
					touch("finish") // the beats went on after the time was over
				}
				return http.StatusOK, kept
			})

			hooks := filepath.Join(dir, "hooks")
			if err := os.Mkdir(hooks, 0o750); err != nil {
				t.Fatal(err)
			}
			(&pushRemote{}).script(t, filepath.Join(hooks, "pre-push"), fmt.Sprintf("cat > /dev/null\ndir=%q\ntouch \"$dir/started\"\n%s", dir, hook))

			interval := 200 * time.Millisecond
			if tc.afterHook {
				touch("finish")
				interval = time.Hour
			}
			var bare string
			res, _ := runScriptedSession(t, scriptedSession{
				workType: "development", skipSteering: true, teardown: true, backstop: true,
				rescueDir: t.TempDir(), platform: platform, caller: caller, maxDuration: limit,
				heartbeatInterval: interval, stepHeartbeatInterval: interval,
				work: func(qw *QueuedWork) {
					bare = qw.Repository
					qw.Transitions = stageTransitionsFixture()
				},
				turns: []verdictScriptTurn{{
					files: map[string]string{"work.txt": "finished\n"},
					text:  "WORK_RESULT: passed",
					during: func(t *testing.T, cwd string) {
						gitRun(t, cwd, "config", "core.hooksPath", hooks)
					},
				}},
			})

			if !exists("started") {
				t.Fatalf("the hook never ran: %s (%s)", res.FailureMode, res.Error)
			}
			pushed := false
			for ref := range remoteRefs(t, bare) {
				pushed = pushed || (strings.HasPrefix(ref, "refs/heads/") && ref != "refs/heads/main")
			}
			if pushed != tc.wantPushed {
				t.Errorf("pushed = %t; want %t", pushed, tc.wantPushed)
			}
			if tc.wantPushed {
				if !exists("finish") {
					t.Error("the heartbeats ended with the session's time, before the push was over")
				}
				if res.Status != "completed" {
					t.Errorf("Status = %q (%s: %s); want completed", res.Status, res.FailureMode, res.Error)
				}
				return
			}
			if !tc.afterHook && exists("done") {
				t.Error("the hook ran to its end; the end of the session did not stop it")
			}
			if res.Status != "failed" || res.FailureMode != tc.wantMode || !strings.Contains(res.Error, tc.wantError) {
				t.Errorf("Status = %q (%s: %s); want failed (%s: …%s…)", res.Status, res.FailureMode, res.Error, tc.wantMode, tc.wantError)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.moves) > 0 {
				t.Errorf("the work item was moved: %q", f.moves)
			}
		})
	}
}

// TestPublishHead_UploadsExactlyWhatTheHookChecked: nothing reaches the remote
// that the pre-push hook has not seen.
func TestPublishHead_UploadsExactlyWhatTheHookChecked(t *testing.T) {
	const branch = "agent/exact"
	setup := func(t *testing.T, hook string) (bare, repo, head string) {
		t.Helper()
		bare, repo = backstopRemoteFixture(t)
		writeFile(t, repo, "work.txt", "work\n")
		gitRun(t, repo, "add", "-A")
		gitRun(t, repo, "commit", "-q", "-m", "work")
		hooks := t.TempDir()
		(&pushRemote{}).script(t, filepath.Join(hooks, "pre-push"), hook)
		gitRun(t, repo, "config", "core.hooksPath", hooks)
		return bare, repo, gitRun(t, repo, "rev-parse", "HEAD")
	}
	t.Run("a tag made by the hook stays local", func(t *testing.T) {
		bare, repo, head := setup(t, "cat > /dev/null\ngit tag -a by-hook -m x\n")
		gitRun(t, repo, "config", "push.followTags", "true")
		if err := publishHead(context.Background(), repo, gitIdentity{}, branch); err != nil {
			t.Fatal(err)
		}
		refs := remoteRefs(t, bare)
		if refs["refs/heads/"+branch] != head {
			t.Errorf("remote branch = %q; want %s", refs["refs/heads/"+branch], head)
		}
		if tags := gitRun(t, bare, "tag"); tags != "" {
			t.Errorf("tags on the remote = %q; want none", tags)
		}
		if tags := gitRun(t, repo, "tag"); tags != "by-hook" {
			t.Errorf("local tags = %q; the hook did not run as planned", tags)
		}
	})
	t.Run("the hook makes a commit", func(t *testing.T) {
		bare, repo, head := setup(t, "cat > /dev/null\ngit -c user.name=test -c user.email=test@example.com commit -q --allow-empty -m by-hook\n")
		if err := publishHead(context.Background(), repo, gitIdentity{}, branch); err != nil {
			t.Fatal(err)
		}
		if got := remoteRefs(t, bare)["refs/heads/"+branch]; got != head {
			t.Errorf("remote branch = %q; want %s, the commit that the hook was given", got, head)
		}
		if now := gitRun(t, repo, "rev-parse", "HEAD"); now == head {
			t.Error("the hook made no commit; it did not run as planned")
		}
	})
	t.Run("HEAD moves before the check", func(t *testing.T) {
		bare, repo, head := setup(t, "")
		// The hook refuses the commit that publishHead has read.
		(&pushRemote{}).script(t, filepath.Join(gitRun(t, repo, "config", "core.hooksPath"), "pre-push"),
			"if grep -q "+head+"; then echo refused by the hook; exit 1; fi\n")
		realGit, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		bin := t.TempDir()
		(&pushRemote{}).script(t, filepath.Join(bin, "git"),
			fmt.Sprintf("case \"$*\" in *--dry-run*) %[1]q reset -q --hard HEAD~1;; esac\nexec %[1]q \"$@\"\n", realGit))
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		err = publishHead(context.Background(), repo, gitIdentity{}, branch)
		if err == nil || !strings.Contains(err.Error(), "refused by the hook") {
			t.Errorf("error = %v; want the hook's refusal", err)
		}
		if got := remoteRefs(t, bare)["refs/heads/"+branch]; got != "" {
			t.Errorf("remote branch = %q; want none, the hook refused %s", got, head)
		}
	})
}

// TestClassifyBackstopStop: what a stop during the final push means depends on
// who stopped the session and on what was delivered by then.
func TestClassifyBackstopStop(t *testing.T) {
	t.Parallel()
	delivered := agent.BackstopReport{Triggered: true, Pushed: true, PRURL: "https://github.com/example/repo/pull/1"}
	failed := agent.BackstopReport{Triggered: true, Diagnostics: "git push failed"}
	for _, tc := range []struct {
		name          string
		report        agent.BackstopReport
		lost, stopped bool
		wantErr       error
		wantMode      string
	}{
		{name: "nothing happened", report: delivered},
		{name: "nothing happened, push failed", report: failed},
		{name: "claim lost before the push", report: failed, lost: true, stopped: true, wantErr: heartbeat.ErrLostOwnership, wantMode: FailureLostOwnership},
		{name: "claim lost after the push", report: delivered, lost: true, wantErr: heartbeat.ErrLostOwnership, wantMode: FailureLostOwnership},
		{name: "stopped before the push", report: failed, stopped: true, wantErr: context.Canceled, wantMode: FailureTimeout},
		{name: "stopped between push and pull request", report: agent.BackstopReport{Triggered: true, Pushed: true, Diagnostics: "gh pr create failed"}, stopped: true, wantErr: context.Canceled, wantMode: FailureTimeout},
		{name: "stopped after the delivery", report: delivered, stopped: true},
		{name: "stopped with nothing to deliver", report: agent.BackstopReport{Triggered: true, NoChanges: true, Diagnostics: "no changes"}, stopped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lost := make(chan struct{})
			if tc.lost {
				close(lost)
			}
			res := &Result{}
			res.Status = "completed"
			res.BackstopReport = &tc.report
			if err := classifyBackstopStop(res, nil, lost, tc.stopped); !errors.Is(err, tc.wantErr) || (err == nil) != (tc.wantErr == nil) {
				t.Errorf("error = %v; want %v", err, tc.wantErr)
			}
			wantStatus := "completed"
			if tc.wantErr != nil {
				wantStatus = "failed"
			}
			if res.Status != wantStatus || res.FailureMode != tc.wantMode {
				t.Errorf("Status = %q (%s); want %q (%s)", res.Status, res.FailureMode, wantStatus, tc.wantMode)
			}
		})
	}
}

// TestNoteSavedWork: a session that delivered its work gets no warning about a
// copy that nobody has to fetch.
func TestNoteSavedWork(t *testing.T) {
	t.Parallel()
	for status, want := range map[string]int{"completed": 0, "failed": 1} {
		res := &Result{}
		res.Status = status
		noteSavedWork(res, "saved")
		if len(res.PostSessionWarnings) != want || len(res.Result.PostSessionWarnings) != want {
			t.Errorf("%s: warnings = %q and %q; want %d each", status, res.PostSessionWarnings, res.Result.PostSessionWarnings, want)
		}
	}
}
