package runner

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// startAuthedGitHTTPServer serves bareRepo over Git's smart-HTTP protocol,
// requiring every request to carry wantAuth in the Authorization header.
// Unauthenticated requests receive 401 Unauthorized, reproducing a private
// remote repository inside a sandboxed runner with no OS credential helper.
func startAuthedGitHTTPServer(t *testing.T, bareRepo, wantAuth string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if wantAuth != "" && r.Header.Get("Authorization") != wantAuth {
			w.Header().Set("WWW-Authenticate", `Basic realm="git-fixture"`)
			http.Error(w, "remote: authentication required for private repo", http.StatusUnauthorized)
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

	cases := []struct {
		name      string
		setupAuth func(t *testing.T, repoURL string) continueFetchOptions
	}{
		{
			name: "single-branch clone with inherited unscoped GIT_CONFIG extraHeader",
			setupAuth: func(t *testing.T, _ string) continueFetchOptions {
				t.Setenv("GIT_CONFIG_COUNT", "1")
				t.Setenv("GIT_CONFIG_KEY_0", "http.extraHeader")
				t.Setenv("GIT_CONFIG_VALUE_0", "Authorization: "+wantAuth)
				return continueFetchOptions{}
			},
		},
		{
			name: "single-branch clone with GH_TOKEN and matching GH_HOST",
			setupAuth: func(t *testing.T, repoURL string) continueFetchOptions {
				parsed, err := url.Parse(repoURL)
				if err != nil {
					t.Fatal(err)
				}
				host := parsed.Hostname()
				t.Setenv("GH_HOST", host)
				t.Setenv("GH_TOKEN", secretToken)
				return continueFetchOptions{}
			},
		},
		{
			name: "single-branch clone with dispatched repoURL userinfo and clean origin",
			setupAuth: func(_ *testing.T, repoURL string) continueFetchOptions {
				dirty := strings.Replace(repoURL, "http://", "http://x-access-token:"+secretToken+"@", 1)
				return continueFetchOptions{repoURL: dirty}
			},
		},
		{
			name: "single-branch clone with worktree.Manager GitAuth",
			setupAuth: func(t *testing.T, repoURL string) continueFetchOptions {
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
			},
		},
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
			cpr := &prompt.ContinuePullRequest{Number: 42, HeadRef: prBranch, HeadSha: prHead}
			if err := checkoutContinuePullRequestWithOptions(context.Background(), cloneDir, cpr, opts); err != nil {
				t.Fatalf("checkoutContinuePullRequestWithOptions: %v", err)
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

	wtm, err := worktree.NewManager(worktree.Options{
		ParentDir: t.TempDir(),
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
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+secretToken))

	// Allow initial clone with auth, then reject the subsequent PR fetch with
	// a 403 stderr line that deliberately echoes secret credentials.
	fetchPhase := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fetchPhase {
			http.Error(w, fmt.Sprintf("denied for https://x-access-token:%s@example.test/org/repo.git token=%s Authorization: Bearer %s", secretToken, fineGrainedPAT, secretToken), http.StatusForbidden)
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
			fetchPhase = true
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	wtm, err := worktree.NewManager(worktree.Options{
		ParentDir: t.TempDir(),
		GitAuth: func(_ context.Context, _ string) (string, bool, error) {
			return "Authorization: " + wantAuth, true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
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
		t.Fatal(err)
	}
	reg := NewRegistry()
	prov, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(prov); err != nil {
		t.Fatal(err)
	}
	r, err := New(Options{
		Registry:           reg,
		WorktreeManager:    wtm,
		Poster:             poster,
		HTTPClient:         platform.Client(),
		MaxSessionDuration: -1,
		SkipBackstop:       true,
		SkipSteering:       true,
		SkipPostSession:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	qw := QueuedWork{
		QueuedWork:      queuedWorkBase("CONT-SANDBOX-STDERR"),
		PlatformURL:     platform.URL,
		WorkerID:        "test-worker",
		AuthToken:       "token",
		ResolvedProfile: ResolvedProfile{Provider: agent.ProviderStub},
	}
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
		{"res.Error", res.Error},
		{"res.OutputTail", res.OutputTail},
	} {
		if !strings.Contains(field.val, "403") && !strings.Contains(strings.ToLower(field.val), "fatal:") {
			t.Errorf("%s omitted git stderr detail: %q", field.name, field.val)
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

func TestResolveContinueFetchAuth(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		originURL  string
		repoURL    string
		env        []string
		wantHeader string
		wantRemote string
	}{
		{
			name:      "local path returns no auth",
			originURL: "/tmp/bare.git",
			env:       []string{"GH_TOKEN=ghp_abc1234567890"},
		},
		{
			name:      "ssh remote returns no auth",
			originURL: "git@github.com:org/repo.git",
			env:       []string{"GH_TOKEN=ghp_abc1234567890"},
		},
		{
			name:       "clean origin inherits userinfo from matching dispatched repoURL",
			originURL:  "https://github.com/org/repo.git",
			repoURL:    "https://x-access-token:tok123@github.com/org/repo.git",
			wantHeader: "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:tok123")),
			wantRemote: "https://github.com/org/repo.git",
		},
		{
			name:      "userinfo from different repoURL is never applied",
			originURL: "https://github.com/org/repo.git",
			repoURL:   "https://x-access-token:tok123@github.com/other/repo.git",
		},
		{
			name:      "inherited unscoped http.extraHeader is re-scoped to origin",
			originURL: "https://github.com/org/repo.git",
			env: []string{
				"GIT_CONFIG_COUNT=1",
				"GIT_CONFIG_KEY_0=http.extraHeader",
				"GIT_CONFIG_VALUE_0=Authorization: Bearer scoped-me",
			},
			wantHeader: "Authorization: Bearer scoped-me",
			wantRemote: "https://github.com/org/repo.git",
		},
		{
			name:      "inherited scoped header wins over unscoped header",
			originURL: "https://github.com/org/repo.git",
			env: []string{
				"GIT_CONFIG_COUNT=2",
				"GIT_CONFIG_KEY_0=http.extraHeader",
				"GIT_CONFIG_VALUE_0=Authorization: Bearer wrong",
				"GIT_CONFIG_KEY_1=http.https://github.com/org/repo.git.extraHeader",
				"GIT_CONFIG_VALUE_1=Authorization: Bearer right",
			},
			wantHeader: "Authorization: Bearer right",
			wantRemote: "https://github.com/org/repo.git",
		},
		{
			name:       "github HTTPS origin uses GH_TOKEN fallback",
			originURL:  "https://github.com/org/repo.git",
			env:        []string{"GH_TOKEN=ghs_tokenvalue1234567890"},
			wantHeader: "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:ghs_tokenvalue1234567890")),
			wantRemote: "https://github.com/org/repo.git",
		},
		{
			name:      "non-github HTTPS origin never receives GH_TOKEN",
			originURL: "https://gitlab.example.com/org/repo.git",
			env:       []string{"GH_TOKEN=ghs_tokenvalue1234567890"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, _ := resolveContinueFetchAuth(tc.originURL, tc.repoURL, tc.env)
			if got.Header != tc.wantHeader || got.RemoteURL != tc.wantRemote {
				t.Fatalf("resolveContinueFetchAuth() = %+v, want {Header:%q RemoteURL:%q}", got, tc.wantHeader, tc.wantRemote)
			}
		})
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
			name:       "url userinfo",
			raw:        "fatal: unable to access 'https://x-access-token:supersecret@github.com/org/repo.git/': The requested URL returned error: 403",
			wantAbsent: []string{"supersecret"},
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
			got := stripGitCredentials(tc.raw, tc.extra...)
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
