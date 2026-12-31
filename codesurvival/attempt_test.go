package codesurvival

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/RenseiAI/donmai/internal/testexec"
)

func TestScanAttempt(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	for _, tc := range []struct {
		name         string
		status       int
		body, reason string
	}{
		{"empty", 200, "", "empty_clone"},
		{"block_page", 200, "<html>Blocked</html>", "empty_clone"},
		{"host", 401, "", "authentication_failed"},
		{"owner", 401, "", "authentication_failed"},
		{"repository", 401, "", "authentication_failed"},
		{"count", 401, "", "authentication_failed"},
		{"parameters", 401, "", "clone_failed"},
		{"proxy", 429, "", "rate_limited"},
		{"expired_token", 403, "Your token has expired", "forbidden"},
		{"token_expired", 403, "Token expired", "forbidden"},
		{"bad_credentials", 403, "Bad credentials", "forbidden"},
		{"retry", 403, "Request throttled. Please retry later.", "forbidden"},
		{"throttling", 403, "Request throttling in effect. Retry later.", "forbidden"},
		{"path_remote_limit", 403, "Repository owner/rate-limiter.git: rate-limit exceeded", "forbidden"},
		{"path_missing", 404, "Repository owner/rate-limiter.git not found", "repo_gone"},
		{"expired", 403, "Your access token is expired", "forbidden"},
		{"credentials", 403, "Invalid credentials", "forbidden"},
		{"invalid_login", 403, "Invalid username or token.", "forbidden"},
		{"short_expiry", 403, "Access token expired.", "forbidden"},
		{"abuse", 403, "You have triggered an abuse detection mechanism", "forbidden"},
		{"denied", 403, "Forbidden", "forbidden"},
		{"throttled", 403, "API rate limit exceeded", "forbidden"},
		{"misleading", 403, "Repository not found", "forbidden"},
		{"path_remote_missing", 404, "Repository rate-limiter not found", "repo_gone"},
		{"path_token", 401, "Unauthorized", "authentication_failed"},
		{"missing", 404, "Not Found", "repo_gone"},
		{"token", 401, "Unauthorized", "authentication_failed"},
		{"busy", 429, "Too many requests", "rate_limited"},
		{"server", 500, "Repository not found", "clone_failed"},
		{"disconnect", 0, "", "clone_failed"},
		{"no_git", 0, "", "git_missing"},
		{"workarea", 0, "", "workarea_failed"},
		{"unknown", 0, "", "clone_failed"},
	} {
		formats := []string{"text/plain"}
		if tc.status == http.StatusForbidden {
			formats = append(formats, "application/json", "text/html")
		}
		for _, format := range formats {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				var hits atomic.Int32
				var auth string
				var result CodeSurvivalScanResult
				srv := captureServer(t, &hits, &auth, &result)
				defer srv.Close()
				item := fixtureItem(srv.URL)
				token := item.GitCredential.Token
				remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tc.status == 0 {
						panic(http.ErrAbortHandler)
					}
					if r.Header.Get("X-Inherited") != "" {
						t.Error("inherited header reached remote")
						if tc.name != "parameters" {
							w.WriteHeader(404)
							return
						}
					}
					w.Header().Set("Content-Type", format)
					w.WriteHeader(tc.status)
					if tc.status == 200 {
						_, _ = fmt.Fprint(w, tc.body)
						return
					}
					message := tc.body + " " + token
					if format == "application/json" {
						_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
						return
					}
					_, _ = fmt.Fprint(w, message)
				}))
				defer remote.Close()
				item.GitCredential.CloneURL = strings.Replace(remote.URL, "://", "://user:"+token+"@", 1) + "/repo.git"
				if strings.HasPrefix(tc.name, "path_") || tc.status == 401 {
					item.GitCredential.CloneURL = strings.TrimSuffix(item.GitCredential.CloneURL, "/repo.git") + "/owner/rate-limiter.git"
				}
				var logs strings.Builder
				logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
				opts := Options{CallerLogsFailures: true, Logger: logger}
				switch tc.name {
				case "token", "parameters", "count":
					configureHostGit(t)
					if tc.name == "parameters" {
						item.GitCredential.CloneURL = remote.URL + "/repo.git"
						t.Setenv("GIT_CONFIG_PARAMETERS", `'credential.helper=!touch "$HELPER_MARKER"; :' 'http.extraHeader=X-Inherited: yes'`)
					} else if tc.name == "count" {
						t.Setenv("GIT_CONFIG_KEY_1", "http."+remote.URL+"/owner.extraHeader")
					}
				case "host", "owner", "repository", "proxy":
					scope := map[string]string{"host": "/", "owner": "/owner", "repository": "/owner/rate-limiter.git"}
					config := fmt.Sprintf("[http %q]\nextraHeader = X-Inherited: yes\n", remote.URL+scope[tc.name])
					if tc.name == "proxy" {
						t.Setenv("no_proxy", "")
						t.Setenv("NO_PROXY", "")
						item.GitCredential.CloneURL = "http://example.invalid/repo.git"
						config = "[http]\nproxy = " + remote.URL + "\n"
					}
					path := filepath.Join(t.TempDir(), "gitconfig")
					if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
						t.Fatal(err)
					}
					t.Setenv("GIT_CONFIG_GLOBAL", path)
				case "no_git":
					t.Setenv("PATH", t.TempDir())
				case "workarea":
					opts.WorkareaProvider = func() (Workarea, error) { return Workarea{}, errors.New(token) }
				case "unknown":
					// Make real git reject the transport before contacting the remote.
					t.Setenv("GIT_ALLOW_PROTOCOL", "file")
				}
				err := NewExecutor(opts).Handle(t.Context(), item)
				if err == nil || !strings.Contains(err.Error(), tc.reason) {
					t.Errorf("expected error containing %s", tc.reason)
				}
				if err != nil {
					logger.Warn("incomplete", "batchJobId", item.BatchJobID, "err", err)
				}
				line := logs.String()
				if strings.Count(line, "\n") != 1 || !strings.Contains(line, item.BatchJobID) || !strings.Contains(line, tc.reason) {
					t.Error("expected one job log with reason")
				}
				payload, _ := json.Marshal(result)
				if strings.Contains(line+string(payload), token) || strings.Contains(line, item.ResultAuth) || strings.Contains(line, remote.URL) {
					t.Error("sensitive output")
				}
				if tc.reason == "repo_gone" {
					if hits.Load() != 1 || result.Status != StatusSkipped || result.SkipReason == nil || *result.SkipReason != SkipRepoGone {
						t.Error("expected one repo_gone result")
					}
				} else if hits.Load() != 0 {
					t.Error("attempt failure posted a result")
				}
			})
		}
	}
}

func configureHostGit(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "called")
	t.Setenv("HELPER_MARKER", marker)
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "credential.helper")
	t.Setenv("GIT_CONFIG_VALUE_0", `!touch "$HELPER_MARKER"; :`)
	t.Setenv("GIT_CONFIG_KEY_1", "http.extraHeader")
	t.Setenv("GIT_CONFIG_VALUE_1", "X-Inherited: yes")
	t.Cleanup(func() {
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Error("host credential helper invoked")
		}
	})
}

func TestScanAttemptLocale(t *testing.T) {
	t.Setenv("LC_ALL", "POSIX")
	out, err := (execGitRunner{}).run(t.Context(), t.TempDir(), "-c", "alias.locale=!printenv LC_ALL", "locale")
	if err != nil || out != "C" {
		t.Errorf("git locale = %q, err = %v", out, err)
	}
}

func TestKilledScanGit(t *testing.T) {
	dir := t.TempDir()
	const script = `#!/bin/sh
case "$1" in
  blame) if [ "$4" = HEAD ]; then set -- blame-head; fi ;;
esac
if [ "$1" = "$STAGE" ]; then kill -9 $$; fi
case "$1" in
  rev-parse) echo "$MERGE" ;;
  diff-tree) echo file.txt ;;
  blame) echo "$MERGE 1 1 1" ;;
esac
`
	if err := testexec.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for _, stage := range []string{"rev-parse", "cat-file", "diff-tree", "blame", "blame-head"} {
		t.Run(stage, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
			defer srv.Close()
			item := fixtureItem(srv.URL)
			t.Setenv("MERGE", item.MergeSha)
			t.Setenv("STAGE", stage)
			err := NewExecutor(Options{CallerLogsFailures: true}).Handle(t.Context(), item)
			if err == nil || !strings.Contains(err.Error(), "git_interrupted") || hits.Load() != 0 {
				t.Errorf("got %v and %d posts, want interrupted Git and zero posts", err, hits.Load())
			}
		})
	}
}
