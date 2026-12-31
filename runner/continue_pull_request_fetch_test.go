package runner

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/gitexec"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// startAuthedGitHTTPServer serves bareRepo over Git's smart-HTTP protocol,
// requiring every request to carry wantAuth in the Authorization header.
// Unauthenticated requests receive 403 Forbidden, reproducing a private
// remote repository inside a sandboxed runner with no OS credential helper.
func startAuthedGitHTTPServer(t *testing.T, bareRepo, wantAuth string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Authorization")) > 1 {
			http.Error(w, "duplicate authorization", http.StatusBadRequest)
			return
		}
		if wantAuth != "" && r.Header.Get("Authorization") != wantAuth {
			if len(r.Header.Values("Authorization")) != 0 {
				t.Error("unexpected authorization field")
			}
			// A 401 makes Git replace the response with a credential prompt.
			http.Error(w, "authentication required for private repo", http.StatusForbidden)
			return
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info/refs") && r.URL.Query().Get("service") == "git-upload-pack":
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = w.Write([]byte("001e# service=git-upload-pack\n0000"))
			cmd := exec.CommandContext(r.Context(), "git", "upload-pack", "--stateless-rpc", "--advertise-refs", bareRepo) //nolint:gosec // test fixture
			out, err := cmd.Output()
			if err != nil {
				http.Error(w, "upload-pack advertise failed: "+err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(out)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			cmd := exec.CommandContext(r.Context(), "git", "upload-pack", "--stateless-rpc", bareRepo) //nolint:gosec // test fixture
			cmd.Stdin = r.Body
			cmd.Stdout = w
			_ = cmd.Run()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/org/repo.git"
}

// TestCheckoutContinuePullRequest_SingleBranchCloneMissingPRBranch verifies
// that continuing a PR checks out a PR head branch that is completely missing
// from the initial single-branch clone (both locally and under
// refs/remotes/origin/*) across local and authenticated remote sandbox modes.
func TestCheckoutContinuePullRequest_SingleBranchCloneMissingPRBranch(t *testing.T) {
	const prBranch = "continued/pr-missing-from-initial-clone"
	const secretToken = "ghp_sandboxtoken1234567890abcdef"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+secretToken))

	sessionHeader := func(count int, scope string) func(*testing.T, string) continueFetchOptions {
		return func(t *testing.T, repoURL string) continueFetchOptions {
			key := "http.extraHeader"
			switch scope {
			case "repo":
				key = "http." + repoURL + ".extraHeader"
			case "lower":
				key = "http." + repoURL + ".extraheader"
			case "host":
				key = "http." + strings.TrimSuffix(repoURL, "/org/repo.git") + "/.extraHeader"
			case "different":
				key = "http." + strings.Replace(repoURL, "/org/", "/ORG/", 1) + ".extraHeader"
			}
			env := map[string]string{"GIT_CONFIG_COUNT": fmt.Sprint(count), "GIT_CONFIG_KEY_0": key, "GIT_CONFIG_VALUE_0": "Authorization: " + wantAuth}
			for i := 1; i < count; i++ {
				env[fmt.Sprintf("GIT_CONFIG_KEY_%d", i)] = "http.extraHeader"
				env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)] = "X-Client: runner"
			}
			// Sandbox launchers can also export the declared configuration.
			for k, v := range env {
				t.Setenv(k, v)
			}
			return (&Runner{}).continueFetchOptions(QueuedWork{Env: env})
		}
	}
	managerAuth := func(t *testing.T, repoURL string) continueFetchOptions {
		wtm, err := worktree.NewManager(worktree.Options{
			ParentDir: t.TempDir(),
			GitAuth: func(_ context.Context, _ string) (string, bool, error) {
				return "Authorization: " + wantAuth, true, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return continueFetchOptions{wt: wtm, repoURL: repoURL, sessionID: "sess-single-branch"}
	}
	cases := []struct {
		mirror     bool
		name       string
		setupAuth  func(t *testing.T, repoURL string) continueFetchOptions
		wantDenied bool
	}{
		{name: "unscoped", setupAuth: sessionHeader(1, "")},
		{name: "scoped", setupAuth: sessionHeader(1, "repo")},
		{name: "scoped lowercase", setupAuth: sessionHeader(1, "lower")},
		{name: "scoped host", setupAuth: sessionHeader(1, "host")},
		{name: "different path case", setupAuth: sessionHeader(1, "different"), wantDenied: true},
		{name: "two", setupAuth: sessionHeader(2, "")},
		{name: "many", setupAuth: sessionHeader(129, "")},
		{name: "worker scoped", setupAuth: func(t *testing.T, repoURL string) continueFetchOptions {
			sessionHeader(1, "repo")(t, repoURL)
			return continueFetchOptions{}
		}},
		{name: "worker header", setupAuth: func(t *testing.T, repoURL string) continueFetchOptions {
			sessionHeader(1, "")(t, repoURL)
			return continueFetchOptions{}
		}},
		{name: "ambient token", wantDenied: true, setupAuth: func(t *testing.T, repoURL string) continueFetchOptions {
			parsed, err := url.Parse(repoURL)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("GH_HOST", parsed.Hostname())
			t.Setenv("GH_TOKEN", secretToken)
			return continueFetchOptions{}
		}},
		{name: "session token", wantDenied: true, setupAuth: func(t *testing.T, repoURL string) continueFetchOptions {
			parsed, err := url.Parse(repoURL)
			if err != nil {
				t.Fatal(err)
			}
			return (&Runner{}).continueFetchOptions(QueuedWork{Env: map[string]string{"GH_HOST": parsed.Hostname(), "GH_TOKEN": secretToken}})
		}},
		{
			name: "single-branch clone with dispatched repoURL userinfo and clean origin",
			setupAuth: func(_ *testing.T, repoURL string) continueFetchOptions {
				dirty := strings.Replace(repoURL, "http://", "http://x-access-token:"+secretToken+"@", 1)
				return continueFetchOptions{repoURL: dirty}
			},
		},
		{name: "single-branch clone with worktree.Manager GitAuth", setupAuth: managerAuth},
		{name: "no suffix", setupAuth: func(_ *testing.T, repoURL string) continueFetchOptions {
			return continueFetchOptions{repoURL: strings.Replace(strings.TrimSuffix(repoURL, ".git"), "http://", "http://x-access-token:"+secretToken+"@", 1)}
		}},
		{name: "managed", setupAuth: managerAuth},
		{name: "mirror", setupAuth: managerAuth, mirror: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
			t.Setenv("GITHUB_TOKEN", "")
			t.Setenv("GH_TOKEN", "")
			t.Setenv("GH_HOST", "")

			bare, seed := backstopRemoteFixture(t)
			gitRun(t, seed, "push", "-q", "origin", "origin/develop:refs/heads/"+prBranch)
			prHead := gitRun(t, bare, "rev-parse", "refs/heads/"+prBranch)
			repoURL := startAuthedGitHTTPServer(t, bare, wantAuth)

			// Clone ONLY main (--single-branch) using temporary header so the
			// initial clone lacks the PR branch AND has bare origin URL on disk.
			cloneDir := filepath.Join(t.TempDir(), "clone")
			cloneCmd := exec.Command("git", "-c", "http.extraHeader=Authorization: "+wantAuth, "clone", "--single-branch", "--branch", "main", repoURL, cloneDir) //nolint:gosec // test fixture
			if out, err := cloneCmd.CombinedOutput(); err != nil {
				t.Fatalf("git clone --single-branch: %v\n%s", err, out)
			}
			// Prove the PR branch is truly absent from the initial clone.
			if _, err := runGit(context.Background(), cloneDir, gitIdentity{}, "rev-parse", "--verify", "refs/remotes/origin/"+prBranch); err == nil {
				t.Fatalf("fixture setup: refs/remotes/origin/%s already present in single-branch clone", prBranch)
			}

			opts := tc.setupAuth(t, repoURL)
			if tc.mirror {
				mirror := filepath.Join(t.TempDir(), "local@mirror")
				if err := os.Symlink(bare, mirror); err != nil {
					t.Fatal(err)
				}
				opts = continueFetchOptions{sessionEnv: map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "url." + mirror + ".insteadOf", "GIT_CONFIG_VALUE_0": repoURL}}
			}
			if tc.name == "managed" {
				gitRun(t, cloneDir, "remote", "set-url", "origin", repoURL+"/unused")
				gitRun(t, cloneDir, "config", "http."+repoURL+".extraHeader", "Authorization: stale")
			}
			cpr := &prompt.ContinuePullRequest{Number: 42, HeadRef: prBranch, HeadSha: prHead}
			qw := QueuedWork{Env: opts.sessionEnv}
			qw.Repository, qw.SessionID, qw.ContinuePullRequest = opts.repoURL, opts.sessionID, cpr
			err := (&Runner{wt: opts.wt}).checkoutContinuePullRequest(t.Context(), cloneDir, qw)
			if tc.wantDenied {
				if err == nil || !strings.Contains(err.Error(), "authentication required for private repo") {
					t.Fatal("expected unauthenticated fetch")
				}
				return
			}
			if err != nil {
				t.Fatalf("checkoutContinuePullRequest: %v", err)
			}
			if got := gitRun(t, cloneDir, "branch", "--show-current"); got != prBranch {
				t.Fatalf("checked out branch = %q, want %q", got, prBranch)
			}
			if got := gitRun(t, cloneDir, "rev-parse", "HEAD"); got != prHead {
				t.Fatalf("HEAD = %q, want %q", got, prHead)
			}
			if got := gitRun(t, cloneDir, "rev-parse", "--verify", "refs/remotes/origin/"+prBranch); got != prHead {
				t.Fatalf("refs/remotes/origin/%s = %q, want %q", prBranch, got, prHead)
			}
		})
	}
}

func continuedRunner(t *testing.T, authHeader string) (*Runner, QueuedWork) {
	t.Helper()
	wtm, err := worktree.NewManager(worktree.Options{
		ParentDir: t.TempDir(), CredentialPropagationRetryDelays: []time.Duration{0},
		GitAuth: func(_ context.Context, _ string) (string, bool, error) {
			return "Authorization: " + authHeader, true, nil
		},
	})
	if err != nil {
		t.Fatalf("worktree.NewManager: %v", err)
	}

	platform := mockPlatformServer(t)
	t.Cleanup(platform.Close)
	poster, err := result.NewPoster(result.Options{
		PlatformURL: platform.URL,
		WorkerID:    "test-worker",
		AuthToken:   "token",
		HTTPClient:  platform.Client(),
		BaseDelay:   1,
	})
	if err != nil {
		t.Fatalf("result.NewPoster: %v", err)
	}
	reg := NewRegistry()
	prov, err := stub.New()
	if err != nil {
		t.Fatalf("stub.New: %v", err)
	}
	if err := reg.Register(prov); err != nil {
		t.Fatalf("reg.Register: %v", err)
	}

	r, err := New(Options{
		Registry:               reg,
		WorktreeManager:        wtm,
		Poster:                 poster,
		HTTPClient:             platform.Client(),
		MaxSessionDuration:     -1,
		SkipBackstop:           true,
		SkipSteering:           true,
		SkipPostSession:        true,
		PreserveWorktreeAlways: true,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}
	qw := QueuedWork{
		QueuedWork:      queuedWorkBase("CONT-SANDBOX-1"),
		PlatformURL:     platform.URL,
		WorkerID:        "test-worker",
		AuthToken:       "token",
		ResolvedProfile: ResolvedProfile{Provider: agent.ProviderStub},
	}
	return r, qw
}

// TestRun_ContinuePR_SandboxAuthedFetchMissingBranch proves end-to-end through
// Runner.Run: when worktree.Manager uses GitAuth (stripping credentials from
// origin's URL on disk), continuing a PR authenticates the fetch, materializes
// the remote-tracking ref, and checks out the PR branch at its dispatched head.
func TestRun_ContinuePR_SandboxAuthedFetchMissingBranch(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")

	bare, seed := backstopRemoteFixture(t)
	const prBranch = "continued/pr-missing-from-initial-clone"
	gitRun(t, seed, "push", "-q", "origin", "origin/develop:refs/heads/"+prBranch)
	prHead := gitRun(t, bare, "rev-parse", "refs/heads/"+prBranch)

	const secretToken = "ghp_sandboxtoken1234567890abcdef"
	authHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+secretToken))
	repoURL := startAuthedGitHTTPServer(t, bare, authHeader)

	r, qw := continuedRunner(t, authHeader)
	qw.Repository = repoURL
	qw.WorkType = "review"
	qw.ContinuePullRequest = &prompt.ContinuePullRequest{
		Number:  42,
		HeadRef: prBranch,
		HeadSha: prHead,
	}

	res, runErr := r.Run(context.Background(), qw)
	if runErr != nil {
		t.Fatalf("Runner.Run failed: %v (status=%q mode=%q err=%q)", runErr, res.Status, res.FailureMode, res.Error)
	}
	if res.Status != "completed" {
		t.Fatalf("Status = %q (%s: %s); want completed", res.Status, res.FailureMode, res.Error)
	}
	if got := gitRun(t, res.WorktreePath, "branch", "--show-current"); got != prBranch {
		t.Fatalf("checked out branch = %q, want %q", got, prBranch)
	}
	if got := gitRun(t, res.WorktreePath, "rev-parse", "HEAD"); got != prHead {
		t.Fatalf("HEAD = %q, want %q", got, prHead)
	}
	if got := gitRun(t, res.WorktreePath, "rev-parse", "--verify", "refs/remotes/origin/"+prBranch); got != prHead {
		t.Fatalf("refs/remotes/origin/%s = %q, want %q", prBranch, got, prHead)
	}
	// Only the manager can authenticate the isolated probe after a rejected push.
	gitRun(t, seed, "checkout", "-q", "--detach", prHead)
	gitRun(t, seed, "commit", "--allow-empty", "-qm", "advance continued branch")
	gitRun(t, seed, "push", "-q", "origin", "HEAD:refs/heads/"+prBranch)
	writeFile(t, res.WorktreePath, "session.txt", "local work")
	qw.WorkType = "development"
	report := r.runBackstop(t.Context(), qw, prBranch, res, nil)
	if !report.ContinueDiverged || report.Pushed {
		t.Fatal("expected typed divergence after the authenticated remote advanced")
	}
}

// TestRun_ContinuePR_TerminalReasonCapturesRedactedGitStderr verifies that
// when continue-PR fetch fails with git exit 128 during Runner.Run, git's
// stderr is captured into the session's terminal reason (res.Error and
// res.OutputTail) with all credentials stripped.
func TestRun_ContinuePR_TerminalReasonCapturesRedactedGitStderr(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")

	bare, _ := backstopRemoteFixture(t)
	const secretToken = "ghp_terminalreasonsecret123456789"
	const fineGrainedPAT = "github_pat_11ABCDEFG_secret987654321"
	const login, password = "fixture-login", "fixture:password"
	wantAuth, _ := basicAuthHeader(login, password)
	wantAuth = strings.TrimPrefix(wantAuth, "Authorization: ")

	// Allow initial clone with auth, then reject the subsequent PR fetch with
	// a 403 stderr line that deliberately echoes secret credentials.
	var fetchPhase atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fetchPhase.Load() {
			// Echo both the wire payload and the decoded credentials.
			payload := strings.TrimPrefix(r.Header.Get("Authorization"), "Basic ")
			http.Error(w, fmt.Sprintf("denied %s please retry %s / %s for https://other-login:%s@example.test/org/repo.git token=%s Authorization: Bearer %s", payload, login, password, secretToken, fineGrainedPAT, secretToken), http.StatusForbidden)
			return
		}
		if r.Header.Get("Authorization") != wantAuth {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info/refs") && r.URL.Query().Get("service") == "git-upload-pack":
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = w.Write([]byte("001e# service=git-upload-pack\n0000"))
			cmd := exec.CommandContext(r.Context(), "git", "upload-pack", "--stateless-rpc", "--advertise-refs", bare) //nolint:gosec // test fixture
			out, _ := cmd.Output()
			_, _ = w.Write(out)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			cmd := exec.CommandContext(r.Context(), "git", "upload-pack", "--stateless-rpc", bare) //nolint:gosec // test fixture
			cmd.Stdin = r.Body
			cmd.Stdout = w
			_ = cmd.Run()
			fetchPhase.Store(true)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	r, qw := continuedRunner(t, wantAuth)
	qw.Repository = srv.URL + "/org/repo.git"
	qw.WorkType = "review"
	qw.ContinuePullRequest = &prompt.ContinuePullRequest{
		Number:  42,
		HeadRef: "continued/pr-denied",
		HeadSha: continueFixtureSHA(),
	}

	res, runErr := r.Run(context.Background(), qw)
	if runErr == nil {
		t.Fatal("expected Runner.Run to fail on denied PR fetch")
	}
	if res.Status != "failed" || res.FailureMode != FailureWorktreeProvision {
		t.Fatalf("Status=%q FailureMode=%q, want failed/%s", res.Status, res.FailureMode, FailureWorktreeProvision)
	}
	for _, field := range []struct {
		name string
		val  string
	}{
		{"runErr", runErr.Error()},
		{"res.Error", res.Error},
		{"res.OutputTail", res.OutputTail},
	} {
		if !strings.Contains(field.val, "403") && !strings.Contains(strings.ToLower(field.val), "fatal:") {
			t.Errorf("%s omitted git stderr detail: %q", field.name, field.val)
		}
		if !strings.Contains(field.val, "denied [REDACTED] please retry") {
			t.Errorf("%s did not redact the echoed auth payload", field.name)
		}
		if strings.Contains(field.val, login) || strings.Contains(field.val, password) || strings.Contains(field.val, "other-login") {
			t.Errorf("%s exposed a login or password", field.name)
		}
		if strings.Contains(field.val, secretToken) || strings.Contains(field.val, fineGrainedPAT) {
			t.Errorf("%s leaked credentials: %q", field.name, field.val)
		}
	}
}

// TestCheckoutContinuePullRequest_CapturesRedactedStderr proves that when git
// fetch fails (e.g. exit 128), git's stderr is captured into the error with
// credentials stripped instead of surfacing only "exit status 128".
func TestCheckoutContinuePullRequest_CapturesRedactedStderr(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")

	_, repo := backstopRemoteFixture(t)
	const secretTok = "ghp_leakedsecret1234567890abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "denied for token "+secretTok, http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	dirtyOrigin := strings.Replace(srv.URL, "http://", "http://x-access-token:"+secretTok+"@", 1) + "/org/repo.git"
	gitRun(t, repo, "remote", "set-url", "origin", dirtyOrigin)

	err := checkoutContinuePullRequest(context.Background(), repo, &prompt.ContinuePullRequest{
		Number:  99,
		HeadRef: "feature/missing",
		HeadSha: continueFixtureSHA(),
	})
	if err == nil {
		t.Fatal("expected fetch error, got nil")
	}
	msg := err.Error()
	if strings.Contains(msg, secretTok) {
		t.Fatalf("credential leaked into error message: %q", msg)
	}
	if !strings.Contains(msg, "403") && !strings.Contains(strings.ToLower(msg), "unable to access") && !strings.Contains(strings.ToLower(msg), "fatal:") {
		t.Fatalf("error message omitted git stderr detail: %q", msg)
	}
}

func TestStripGitCredentials(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		raw        string
		extra      []string
		wantAbsent []string
		wantKeep   string
	}{
		{
			name:       "escaped userinfo",
			raw:        "denied first%40login second%40part https://first@login:second@part@example.test/git",
			extra:      gitexec.FailureSecrets("https://first%40login:second%40part@example.test/git", ""),
			wantAbsent: []string{"first", "second", "part"}, wantKeep: "denied",
		},
		{
			name: "ssh transport", raw: "git fetch denied", extra: gitexec.FailureSecrets("ssh://git@example.test/org/repo", ""), wantKeep: "git fetch",
		},
		{
			name:       "url userinfo",
			raw:        "fatal: unable to access 'https://x-access-token:supersecret@github.com/org/repo.git/': The requested URL returned error: 403",
			wantAbsent: []string{"x-access-token", "supersecret"},
			wantKeep:   "403",
		},
		{
			name:       "fine-grained pat and authorization header",
			raw:        "remote: Authorization: Basic dXNlcjpwYXNz\nremote: rejected github_pat_11TEST_abcdefgh123456",
			wantAbsent: []string{"dXNlcjpwYXNz", "github_pat_11TEST_abcdefgh123456"},
			wantKeep:   "remote:",
		},
		{
			name:       "explicit extra secret",
			raw:        "fatal: remote rejected custom-raw-token-value during fetch",
			extra:      []string{"custom-raw-token-value"},
			wantAbsent: []string{"custom-raw-token-value"},
			wantKeep:   "during fetch",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := gitexec.StripCredentials(tc.raw, tc.extra...)
			for _, secret := range tc.wantAbsent {
				if strings.Contains(got, secret) {
					t.Errorf("stripGitCredentials leaked %q in %q", secret, got)
				}
			}
			if !strings.Contains(got, tc.wantKeep) {
				t.Errorf("stripGitCredentials lost diagnostic text %q in %q", tc.wantKeep, got)
			}
		})
	}
}

func TestContinueFetchRetryFailure(t *testing.T) {
	t.Parallel()
	attempts := 0
	manager, err := worktree.NewManager(worktree.Options{
		ParentDir:                        t.TempDir(),
		CredentialPropagationRetryDelays: []time.Duration{0},
		GitAuth: func(context.Context, string) (string, bool, error) {
			attempts++
			return "Authorization: Bearer authentication", true, nil
		},
		EnvCommandRunner: func(context.Context, []string, string, ...string) ([]byte, error) {
			return []byte("authentication failed: Authorization: Bearer authentication"), errors.New("exit status 128")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = checkoutContinuePullRequestWithOptions(t.Context(), t.TempDir(), &prompt.ContinuePullRequest{HeadRef: "topic"}, continueFetchOptions{wt: manager, repoURL: "https://example.test/repo"})
	if attempts != 2 || !errors.Is(err, worktree.ErrCredentialPropagation) {
		t.Fatal("expected typed rejection after retry")
	}
	if strings.Contains(err.Error(), "authentication") || strings.Count(err.Error(), "failed") != 1 {
		t.Fatal("expected one redacted git diagnostic")
	}
}

func TestContinueFetchUserinfoEcho(t *testing.T) {
	for _, tc := range []struct{ name, user, pass string }{
		{"username only", "opaque-login", ""},
		{"login", "example-login", "fixture-password"},
		{"short", "xy", "z9"},
		{"inherited", "fixture-login", "fixture:password"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, repo := backstopRemoteFixture(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				user, pass, ok := req.BasicAuth()
				if !ok || user != tc.user || pass != tc.pass {
					t.Error("missing dispatched credentials")
				}
				http.Error(w, "denied "+user+" / "+pass+" retry", http.StatusForbidden)
			}))
			defer srv.Close()
			gitRun(t, repo, "remote", "set-url", "origin", srv.URL)
			login := url.User(tc.user)
			if tc.pass != "" {
				login = url.UserPassword(tc.user, tc.pass)
			}
			qw := QueuedWork{QueuedWork: queuedWorkBase("CONT-ECHO")}
			qw.Repository = strings.Replace(srv.URL, "://", "://"+login.String()+"@", 1)
			if tc.name == "inherited" {
				qw.Repository = srv.URL
				header, _ := basicAuthHeader(tc.user, tc.pass)
				qw.Env = map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "http.extraHeader", "GIT_CONFIG_VALUE_0": header}
			}
			qw.ContinuePullRequest = &prompt.ContinuePullRequest{HeadRef: "topic", HeadSha: continueFixtureSHA()}
			err := (&Runner{}).checkoutContinuePullRequest(t.Context(), repo, qw)
			if err == nil || !strings.Contains(err.Error(), "denied") {
				t.Fatal("missing remote diagnostic")
			}
			if strings.Contains(err.Error(), tc.user) || (tc.pass != "" && strings.Contains(err.Error(), tc.pass)) {
				t.Fatal("remote diagnostic exposed dispatched userinfo")
			}
		})
	}
}

func TestContinueCredentialEcho(t *testing.T) {
	const clean = "https://github.com/org/repo"
	dir := t.TempDir()
	// Simulate git echoing server diagnostics without contacting the forge.
	if err := testexec.WriteFile(filepath.Join(dir, "git"), []byte(`#!/bin/sh
if [ "$1" = remote ]; then echo "$TEST_ORIGIN"; exit 0; fi
echo "$TEST_ECHO" >&2
exit 128
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, source := range []string{"origin", "dispatch", "manager-origin", "manager", "inherited", "other host", "token"} {
		t.Run(source, func(t *testing.T) {
			user, pass := "sampleLogin", "samplePass!"
			if source == "token" {
				user = "x-access-token"
			}
			embedded := "https://" + user + ":" + pass + "@github.com/org/repo"
			header, payload := basicAuthHeader(user, pass)
			raw := strings.TrimRight(payload, "=")
			echo := "denied " + user + " " + pass + " " + embedded + " " + payload + " " + raw + " " + header + " " + strings.TrimRight(header, "=")
			opts := continueFetchOptions{repoURL: clean}
			t.Setenv("TEST_ECHO", echo)
			t.Setenv("TEST_ORIGIN", clean)
			t.Setenv("GIT_CONFIG_COUNT", "0")
			t.Setenv("GH_TOKEN", "")
			t.Setenv("GITHUB_TOKEN", "")
			switch source {
			case "origin", "manager-origin":
				t.Setenv("TEST_ORIGIN", embedded)
			case "dispatch":
				opts.repoURL = embedded
			case "inherited", "other host":
				key := "http.extraHeader"
				if source == "other host" {
					key = "http.https://other.example/.extraHeader"
				}
				opts = (&Runner{}).continueFetchOptions(QueuedWork{Env: map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": key, "GIT_CONFIG_VALUE_0": "Authorization: Basic " + raw}})
				opts.repoURL = clean
			case "token":
				opts = (&Runner{}).continueFetchOptions(QueuedWork{Env: map[string]string{"GH_TOKEN": pass}})
				opts.repoURL = clean
			}
			if strings.HasPrefix(source, "manager") {
				var err error
				opts.wt, err = worktree.NewManager(worktree.Options{
					ParentDir: t.TempDir(),
					GitAuth: func(context.Context, string) (string, bool, error) {
						if source == "manager-origin" {
							return "", true, nil
						}
						return "Authorization: Basic " + raw, true, nil
					},
					EnvCommandRunner: func(context.Context, []string, string, ...string) ([]byte, error) {
						return []byte(echo), errors.New("exit status 128")
					},
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			err := checkoutContinuePullRequestWithOptions(t.Context(), dir, &prompt.ContinuePullRequest{HeadRef: "topic", HeadSha: continueFixtureSHA()}, opts)
			if err == nil || !strings.Contains(err.Error(), "denied") {
				t.Fatal("missing diagnostic")
			}
			for _, value := range []string{user, pass, raw} {
				if strings.Contains(err.Error(), value) {
					t.Fatal("credential in fetch error")
				}
			}
		})
	}
}

func TestContinueFetchHTTPConfig(t *testing.T) {
	var received atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Store(r.URL.Path + "|" + strings.Join(r.Header.Values("Authorization"), ","))
		http.Error(w, "denied", http.StatusBadRequest)
	}))
	defer server.Close()
	host := strings.Replace(server.URL, "127.0.0.1", "localhost", 1)
	repo := host + "/org/repo.git"
	dir := t.TempDir()
	gitRun(t, dir, "init")
	gitRun(t, dir, "remote", "add", "origin", repo)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_PARAMETERS", "")
	const header = "Authorization: Bearer session"
	for name, scope := range map[string]string{
		"exact": repo, "prefix": host + "/org/", "root": host + "/",
		"case":  strings.Replace(host, "localhost", "LOCALHOST", 1) + "/",
		"slash": repo + "/", "other": host + "/other/", "reset": repo,
	} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "http." + scope + ".extraHeader", "GIT_CONFIG_VALUE_0": header}
			if name == "reset" {
				env["GIT_CONFIG_COUNT"] = "2"
				env["GIT_CONFIG_KEY_0"] = "http." + host + "/.extraHeader"
				env["GIT_CONFIG_KEY_1"] = "http." + repo + ".extraHeader"
				env["GIT_CONFIG_VALUE_1"] = ""
			}
			for k, v := range env {
				t.Setenv(k, v)
			}
			received.Store("")
			cmd := exec.CommandContext(t.Context(), "git", "ls-remote", "origin")
			cmd.Dir = dir
			if err := cmd.Run(); err == nil || received.Load() == "" {
				t.Fatal("expected HTTP refusal")
			}
			want := received.Load()
			received.Store("")
			qw := QueuedWork{Env: env}
			qw.ContinuePullRequest = &prompt.ContinuePullRequest{HeadRef: "topic"}
			err := (&Runner{}).checkoutContinuePullRequest(t.Context(), dir, qw)
			if err == nil || received.Load() != want {
				t.Fatalf("received %q, ls-remote sent %q", received.Load(), want)
			}
		})
	}
}

func TestContinueSessionHeaderWins(t *testing.T) {
	bare, dir := backstopRemoteFixture(t)
	remote := startAuthedGitHTTPServer(t, bare, "Bearer session")
	gitRun(t, dir, "remote", "set-url", "origin", remote)
	qw := QueuedWork{Env: map[string]string{
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "http." + remote + ".extraHeader", "GIT_CONFIG_VALUE_0": "Authorization: Bearer session",
	}}
	qw.Repository = strings.Replace(remote, "://", "://reader@", 1)
	qw.ContinuePullRequest = &prompt.ContinuePullRequest{Number: 7, HeadRef: "develop", HeadSha: gitRun(t, bare, "rev-parse", "refs/heads/develop")}
	r := &Runner{}
	if !continueHeadDiverged(t.Context(), dir, "develop", r.continueFetchOptions(qw)) {
		t.Error("authenticated probe missed the remote change")
	}
	if err := r.checkoutContinuePullRequest(t.Context(), dir, qw); err != nil {
		t.Error("checkout with session header and URL login failed")
	}
}

// A launcher puts a session's login in the worker's environment, not in the
// work item. The clone uses it there; so must the fetch of the continued
// branch and the check whether that branch moved.
func TestContinueWorkerLogin(t *testing.T) {
	const helper = `!f() { test "$1" = get && echo username=x-access-token && echo "password=$GH_TOKEN"; }; f`
	header, encoded := basicAuthHeader("x-access-token", "fixture-session")
	for _, shape := range []string{"repository header", "host header", "unscoped header", "added to declared pairs", "helper", "user's own helper", "address after a reset"} {
		t.Run(shape, func(t *testing.T) {
			bare, _ := backstopRemoteFixture(t)
			backend, err := url.Parse(startAuthedGitHTTPServer(t, bare, "Basic "+encoded))
			if err != nil {
				t.Fatal(err)
			}
			backend.Path = ""
			proxy := httputil.NewSingleHostReverseProxy(backend)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "" {
					// Git asks a credential helper only after a 401.
					w.Header().Set("WWW-Authenticate", "Basic")
					http.Error(w, "login required", http.StatusUnauthorized)
					return
				}
				proxy.ServeHTTP(w, r)
			}))
			defer srv.Close()
			remote := srv.URL + "/org/repo.git"

			global := filepath.Join(t.TempDir(), "gitconfig")
			t.Setenv("GIT_CONFIG_GLOBAL", global)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("GIT_TERMINAL_PROMPT", "0")
			t.Setenv("GH_TOKEN", "")
			qw := QueuedWork{}
			pairs := [][2]string{{"http.extraHeader", ""}}
			switch shape {
			case "repository header":
				pairs = append(pairs, [2]string{"http." + remote + ".extraHeader", header})
			case "host header":
				pairs = append(pairs, [2]string{"http." + srv.URL + "/.extraHeader", header})
			case "unscoped header":
				pairs = append(pairs, [2]string{"http.extraHeader", header})
			case "added to declared pairs":
				qw.Env = map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "http.extraHeader", "GIT_CONFIG_VALUE_0": ""}
				pairs = append(pairs, [2]string{"http." + remote + ".extraHeader", header})
			case "helper":
				t.Setenv("GH_TOKEN", "fixture-session")
				pairs = append(pairs, [2]string{"credential.helper", ""}, [2]string{"credential." + srv.URL + ".helper", helper})
			case "user's own helper":
				t.Setenv("GH_TOKEN", "fixture-session")
				gitRun(t, bare, "config", "--file", global, "credential.helper", helper)
			case "address after a reset":
				pairs = [][2]string{{"http.extraHeader", "Authorization: Bearer stale"}, {"http.extraHeader", ""}}
				remote = strings.Replace(remote, "://", "://x-access-token:fixture-session@", 1)
			}
			for i, pair := range pairs {
				t.Setenv(fmt.Sprintf("GIT_CONFIG_KEY_%d", i), pair[0])
				t.Setenv(fmt.Sprintf("GIT_CONFIG_VALUE_%d", i), pair[1])
			}
			t.Setenv("GIT_CONFIG_COUNT", fmt.Sprint(len(pairs)))

			manager, err := worktree.NewManager(worktree.Options{ParentDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			dir, err := manager.Provision(t.Context(), worktree.ProvisionSpec{SessionID: "worker-login", RepoURL: remote, Strategy: worktree.StrategyClone})
			if err != nil {
				t.Fatalf("clone with the worker's login: %v", err)
			}
			qw.Repository = remote
			qw.ContinuePullRequest = &prompt.ContinuePullRequest{Number: 7, HeadRef: "develop", HeadSha: gitRun(t, bare, "rev-parse", "refs/heads/develop")}
			r := &Runner{wt: manager}
			if !continueHeadDiverged(t.Context(), dir, "develop", r.continueFetchOptions(qw)) {
				t.Error("the check for a moved branch did not use the worker's login")
			}
			if err := r.checkoutContinuePullRequest(t.Context(), dir, qw); err != nil {
				t.Errorf("the fetch did not use the worker's login: %v", err)
			}
		})
	}
}

func TestContinueWorkerHeaderEcho(t *testing.T) {
	_, encoded := basicAuthHeader("x-access-token", "fixture-secret")
	for name, env := range map[string]map[string]string{
		"header": {"GIT_CONFIG_KEY_0": "http.extraHeader", "GIT_CONFIG_VALUE_0": "Private-Token: fixture-secret"},
		"helper": {
			"GIT_CONFIG_KEY_0": "credential.helper", "GH_TOKEN": "fixture-secret",
			"GIT_CONFIG_VALUE_0": `!f() { test "$1" = get && echo username=x-access-token && echo "password=$GH_TOKEN"; }; f`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, password, ok := r.BasicAuth()
				if name == "helper" && !ok {
					w.Header().Set("WWW-Authenticate", "Basic")
					http.Error(w, "login required", http.StatusUnauthorized)
					return
				}
				http.Error(w, "denied "+r.Header.Get("Private-Token")+password+" "+r.Header.Get("Authorization"), http.StatusForbidden)
			}))
			defer srv.Close()
			dir := t.TempDir()
			gitRun(t, dir, "init")
			gitRun(t, dir, "remote", "add", "origin", srv.URL)
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("GIT_CONFIG_COUNT", "1")
			for key, value := range env {
				t.Setenv(key, value)
			}
			qw := QueuedWork{}
			qw.ContinuePullRequest = &prompt.ContinuePullRequest{HeadRef: "topic", HeadSha: continueFixtureSHA()}
			err := (&Runner{}).checkoutContinuePullRequest(t.Context(), dir, qw)
			if err == nil || !strings.Contains(err.Error(), "denied [REDACTED]") || strings.Contains(err.Error(), "fixture-secret") || strings.Contains(err.Error(), encoded) {
				t.Fatal("expected the remote's text without the login")
			}
		})
	}
}

func TestContinueBranchValidation(t *testing.T) {
	r, qw := continuedRunner(t, "Bearer session")
	qw.WorkType = "review"
	qw.Repository = t.TempDir()
	for _, name := range []string{"*", "a?", "a[b", "x:y", "x..y", "-flag", "refs/heads/-flag", "refs/heads/", "topic.lock", "topic/", "a//b", ".foo", "a/.foo", "a.lock/b", "topic.", "HEAD"} {
		c := &prompt.ContinuePullRequest{Number: 1, HeadRef: name, HeadSha: continueFixtureSHA()}
		if validateContinuePullRequest(c) == nil || continuePullRequestBranch(c) != "" {
			t.Errorf("accepted %q", name)
		}
		qw.ContinuePullRequest = c
		if res, err := r.Run(t.Context(), qw); err == nil || !strings.Contains(res.Error, "invalid branch") {
			t.Errorf("runner did not reject %q before provisioning", name)
		}
	}
}

// The names a continued head may have are the ones Git itself accepts.
func TestContinueBranchNamesMatchGit(t *testing.T) {
	for _, name := range []string{
		"main", "release./fix-12", "a/b./c", "x/-a", "refs/x", "head", "a.b/c_d-e", "x/HEAD", "lock", "a.locks",
		"HEAD", "-a", "topic.", "a./b.", "topic/", "/topic", "a//b", ".a", "a/.b", "a.lock", "a.lock/b", "a..b",
	} {
		want := exec.CommandContext(t.Context(), "git", "check-ref-format", "--branch", name).Run() == nil //nolint:gosec // G204: fixed test names
		c := &prompt.ContinuePullRequest{Number: 1, HeadRef: "refs/heads/" + name, HeadSha: continueFixtureSHA()}
		if got := validateContinuePullRequest(c) == nil; got != want {
			t.Errorf("%q: accepted = %v, git accepts = %v", name, got, want)
		}
	}
}

func TestContinueIsolatedProbe(t *testing.T) {
	bare, dir := backstopRemoteFixture(t)
	const header = "Authorization: Bearer session"
	good := startAuthedGitHTTPServer(t, bare, "Bearer session")
	var hits atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1); http.Error(w, "wrong destination", 400) }))
	defer trap.Close()
	wt, err := worktree.NewManager(worktree.Options{ParentDir: t.TempDir(), GitAuth: func(context.Context, string) (string, bool, error) { return header, true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"remote", "rewrite", "proxy"} {
		t.Run(mode, func(t *testing.T) {
			gitRun(t, dir, "remote", "set-url", "origin", good)
			switch mode {
			case "remote":
				gitRun(t, dir, "remote", "set-url", "origin", trap.URL)
			case "rewrite":
				gitRun(t, dir, "config", "url."+trap.URL+".insteadOf", good)
				t.Cleanup(func() { gitRun(t, dir, "config", "--unset-all", "url."+trap.URL+".insteadOf") })
			case "proxy":
				gitRun(t, dir, "config", "http.proxy", trap.URL)
			}
			for _, manager := range []*worktree.Manager{nil, wt} {
				opts := continueFetchOptions{wt: manager, repoURL: good, sessionEnv: map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "http.extraHeader", "GIT_CONFIG_VALUE_0": header}}
				if !continueHeadDiverged(t.Context(), dir, "develop", opts) || hits.Load() != 0 {
					t.Error("probe failed to use dispatched remote in isolation")
				}
			}
		})
	}
}

func TestContinueFetchTransport(t *testing.T) {
	var received atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Store(strings.Join(r.Header.Values("Authorization"), ","))
		http.Error(w, "denied", 400)
	}))
	defer srv.Close()
	dir := t.TempDir()
	gitRun(t, dir, "init")
	gitRun(t, dir, "remote", "add", "origin", srv.URL)
	gitRun(t, dir, "config", "http."+srv.URL+"/.sslVerify", "false")
	token, _ := basicAuthHeader("x-access-token", "fixture")
	basic := strings.TrimPrefix(token, "Authorization: ")
	named := strings.Replace(srv.URL, "://", "://reader@", 1)
	password := strings.Replace(named, "reader@", "reader:fixture@", 1)
	for _, tc := range []struct{ name, origin, dispatch, key, value, want string }{
		{"empty count", srv.URL + "/org/repo.git", "", "", "", basic},
		{"reset", srv.URL, "", "http.extraHeader", "", basic},
		{"other host", srv.URL, srv.URL, "http.https://other.example/extra.extraHeader", "Authorization: Bearer other", basic},
		{"different scope", srv.URL, "", "http." + srv.URL + "/other.extraHeader", "Authorization: Bearer session", ""},
		{"named", named, "", "http." + named + ".extraHeader", "Authorization: Bearer session", "Bearer session"},
		{"password", password, "", "", "", ""},
		{"path case", srv.URL + "/org/repo", password + "/Org/repo", "", "", basic},
		{"dispatch suffix", srv.URL + "/org/repo", password + "/org/repo.git", "", "", "Basic " + base64.StdEncoding.EncodeToString([]byte("reader:fixture"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gitRun(t, dir, "remote", "set-url", "origin", tc.origin)
			env := map[string]string{"GH_HOST": "127.0.0.1", "GH_TOKEN": "fixture", "GIT_CONFIG_COUNT": ""}
			if tc.key != "" {
				env["GIT_CONFIG_COUNT"] = "1"
				env["GIT_CONFIG_KEY_0"] = tc.key
				env["GIT_CONFIG_VALUE_0"] = tc.value
			}
			received.Store("no request")
			qw := QueuedWork{Env: env}
			qw.Repository = tc.dispatch
			qw.ContinuePullRequest = &prompt.ContinuePullRequest{HeadRef: "topic"}
			err := (&Runner{}).checkoutContinuePullRequest(t.Context(), dir, qw)
			if err == nil || received.Load() != tc.want {
				t.Error("unexpected HTTPS authorization")
			}
		})
	}
}

func TestContinueSlowGit(t *testing.T) {
	bare, repo := backstopRemoteFixture(t)
	remote := startAuthedGitHTTPServer(t, bare, "Bearer session")
	gitRun(t, repo, "remote", "set-url", "origin", remote)
	bin := t.TempDir()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", git)
	if err := testexec.WriteFile(filepath.Join(bin, "git"), []byte(`#!/bin/sh
case "$1" in remote|config) sleep 6;; esac
exec "$REAL_GIT" "$@"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	qw := QueuedWork{Env: map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "http.extraHeader", "GIT_CONFIG_VALUE_0": "Authorization: Bearer session"}}
	qw.Repository = remote
	qw.ContinuePullRequest = &prompt.ContinuePullRequest{HeadRef: "develop", HeadSha: gitRun(t, repo, "rev-parse", "origin/develop")}
	if err := (&Runner{}).checkoutContinuePullRequest(ctx, repo, qw); err != nil {
		t.Fatal(err)
	}
}
