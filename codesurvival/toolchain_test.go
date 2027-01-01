package codesurvival

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/internal/testlimit"
	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
	"github.com/RenseiAI/donmai/worker"
	"golang.org/x/tools/go/callgraph/rta"
)

const scanGoScript = `#!/bin/sh
echo "$GOTOOLCHAIN $*" >> calls
case "$*" in
 "env GOVERSION")
  case "$GOTOOLCHAIN" in
   go1.26.12+auto)
    case "$CANDIDATE" in
      error) echo "private proxy error" >&2; exit 1 ;;
      slow) exec sleep 20 ;;
      *) echo "$CANDIDATE" ;;
    esac ;;
   *) [ "$HOST_GO" != error ] || exit 1; echo "$HOST_GO" ;;
  esac ;;
 "env GOTOOLCHAIN GOPROXY")
  [ "$SETTINGS" != error ] || exit 1
  echo "$SETTINGS" ;;
 *) GOTOOLCHAIN=local GOPROXY=off exec "$REAL_GO" "$@" ;;
esac
`

func installScanGo(t *testing.T) {
	t.Helper()
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := testexec.WriteFile(filepath.Join(bin, "go"), []byte(scanGoScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GO", realGo)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOTOOLCHAIN", "auto")
	t.Setenv("HOST_GO", "go1.99.1")
	t.Setenv("SETTINGS", "auto\ndirect")
	t.Setenv("CANDIDATE", "go1.26.12")
}

func scanGoCalls(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func TestScanGoSettings(t *testing.T) {
	installScanGo(t)
	const versionCall = "auto env GOVERSION\n"
	const settingsCalls = versionCall + "auto env GOTOOLCHAIN GOPROXY\n"
	for _, tc := range []struct{ name, key, value, calls string }{
		{"devel", "build", "devel go1.26-abc", ""},
		{"rc", "build", "go1.26rc1", ""},
		{"experiment", "build", "go1.26.12 X:experiment", ""},
		{"suffix", "build", "go1.26.12-custom", ""},
		{"same", "HOST_GO", "go1.26.13", versionCall},
		{"older", "HOST_GO", "go1.25.1", versionCall},
		{"failed", "HOST_GO", "error", versionCall},
		{"multiline", "HOST_GO", "go1.99.1 X:test\nprivate", versionCall},
		{"unknown", "HOST_GO", "unknown", versionCall},
		{"local", "SETTINGS", "local\ndirect", settingsCalls},
		{"path", "SETTINGS", "path\ndirect", settingsCalls},
		{"fixed", "SETTINGS", "go1.27.1\ndirect", settingsCalls},
		{"fixedAuto", "SETTINGS", "go1.27.1+auto\ndirect", settingsCalls},
		{"fixedPath", "SETTINGS", "go1.27.1+path\ndirect", settingsCalls},
		{"proxyOff", "SETTINGS", "auto\noff", settingsCalls},
		{"missingProxy", "SETTINGS", "auto", settingsCalls},
		{"settingsError", "SETTINGS", "error", settingsCalls},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			g := goRelease("go1.26.12")
			if tc.key == "build" {
				g = goRelease(tc.value)
			} else {
				t.Setenv(tc.key, tc.value)
			}
			env, selected, _ := g.selectGo(t.Context(), discardLogger(), dir)
			if got := scanGoCalls(t, dir); got != tc.calls {
				t.Fatalf("calls %q, want %q", got, tc.calls)
			}
			if !slices.Equal(env, runtimeenv.FilterRunnerOnly(os.Environ())) {
				t.Fatal("changed environment")
			}
			want := "go1.99.1"
			switch {
			case tc.key == "build" || tc.name == "failed" || tc.name == "multiline" || tc.name == "unknown":
				want = ""
			case tc.key == "HOST_GO":
				want = tc.value
			}
			if selected != want {
				t.Fatalf("selected %q, want %q", selected, want)
			}
		})
	}
}

func TestScanGoPass(t *testing.T) {
	installScanGo(t)
	const chosen = "go1.26.12+auto"
	const probes = "auto env GOVERSION\nauto env GOTOOLCHAIN GOPROXY\n"
	e := NewExecutor(Options{})
	for _, tc := range []struct {
		name, settings, candidate, wantEnv, wantVersion string
		fallback                                        bool
	}{
		{"cached", "auto\ndirect", "go1.26.12", chosen, "1.26.12", false},
		{"nextScan", "local\ndirect", "go1.26.12", "auto", "1.99.1", false},
		{"patch", "local+auto\ndirect", "go1.26.13", chosen, "1.26.13", false},
		{"proxyError", "auto\ndirect", "error", "auto", "1.99.1", true},
		{"malformed", "auto\ndirect", "go1.26.12 X:test\nprivate", "auto", "1.99.1", true},
		{"repository", "auto\ndirect", "go1.99.1", "auto", "1.99.1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("SETTINGS", tc.settings)
			t.Setenv("CANDIDATE", tc.candidate)
			src := "package main\nfunc main(){}"
			if tc.fallback {
				src += "\nvar _ = undefined"
			}
			mustWrite(t, filepath.Join(dir, "go.mod"), "module sample\n\ngo 1.23\n")
			mustWrite(t, filepath.Join(dir, "main.go"), src)
			e.goReachability = func(ctx context.Context, log *slog.Logger, path string, files map[string][]int) reachabilityResult {
				return goRelease("go1.26.12").analyzeWithRTA(ctx, log, path, files, rta.Analyze)
			}
			base := CodeSurvivalScanResult{Status: StatusOK}
			var logs strings.Builder
			e.applyReachability(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)), &base, dir, map[string][]int{"main.go": {2}})
			if tc.fallback {
				checkReason(t, base, SkipGoNewerThanScanner)
				if base.Status != StatusPartial || !strings.Contains(logs.String(), "using host Go") {
					t.Fatalf("fallback: %s %s", base.Status, logs.String())
				}
			} else if base.Status != StatusOK {
				t.Fatal(base)
			}
			calls := scanGoCalls(t, dir)
			prefix, questions := probes, 1
			if tc.name != "nextScan" {
				prefix += chosen + " env GOVERSION\n"
				questions++
				if strings.Count(logs.String(), "scanner=") != 1 ||
					!strings.Contains(logs.String(), "go1.99.1") || !strings.Contains(logs.String(), "go1.26.12") ||
					strings.Contains(logs.String(), "private") || strings.Contains(logs.String(), dir) {
					t.Fatalf("log %q", logs.String())
				}
			}
			if !strings.HasPrefix(calls, prefix) || !strings.Contains(calls, tc.wantEnv+" list ") ||
				strings.Count(calls, "env GOVERSION") != questions ||
				base.Executor.Toolchains.Go != tc.wantVersion || os.Getenv("GOTOOLCHAIN") != "auto" {
				t.Fatalf("toolchains %+v, calls:\n%s", base.Executor.Toolchains, calls)
			}
		})
	}
}

// The version chosen for a scan is reported however the analysis ends.
func TestScanGoReportedVersion(t *testing.T) {
	for _, tc := range []struct{ name, src, settings, want string }{
		{"missingImport", "package main\nimport _ \"example.invalid/missing\"\nfunc main(){}", "auto\ndirect", "1.26.12"},
		{"missingImportHostGo", "package main\nimport _ \"example.invalid/missing\"\nfunc main(){}", "local\ndirect", "1.99.1"},
		{"panic", "package sample", "auto\ndirect", "1.26.12"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installScanGo(t)
			t.Setenv("SETTINGS", tc.settings)
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "go.mod"), "module sample\n\ngo 1.23\n")
			mustWrite(t, filepath.Join(dir, "main.go"), tc.src)
			e := NewExecutor(Options{GoReachability: func(ctx context.Context, log *slog.Logger, path string, files map[string][]int) reachabilityResult {
				if tc.name == "panic" {
					log = slog.New(panicHandler{log.Handler()})
				}
				return goRelease("go1.26.12").analyzeWithRTA(ctx, log, path, files, rta.Analyze)
			}})
			base := CodeSurvivalScanResult{Status: StatusOK}
			diagnostic := e.applyReachability(t.Context(), discardLogger(), &base, dir, map[string][]int{"main.go": {1}})
			checkReason(t, base, SkipReachabilityError)
			if strings.Contains(diagnostic, "panic") != (tc.name == "panic") {
				t.Fatalf("diagnostic %q", diagnostic)
			}
			calls := scanGoCalls(t, dir)
			if got := base.Executor.Toolchains.Go; got != tc.want || strings.Contains(calls, "local env GOVERSION") {
				t.Fatalf("reported Go %q, want %q, calls:\n%s", got, tc.want, calls)
			}
		})
	}
}

// panicHandler fails on the warning for a library, after the Go was chosen.
type panicHandler struct{ slog.Handler }

func (panicHandler) Enabled(context.Context, slog.Level) bool { return true }

func (panicHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelWarn {
		panic("forced")
	}
	return nil
}

// pollScan hands item to the poll loop of the standalone worker, which sets no
// deadline, and returns the scan's error once the loop has polled again.
func pollScan(t *testing.T, e *Executor, item BatchWorkItem) error {
	t.Helper()
	body, err := json.Marshal(map[string]any{"batchWork": []BatchWorkItem{item}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var polls atomic.Int32
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if polls.Add(1) == 1 {
			_, _ = w.Write(body)
			return
		}
		_, _ = w.Write([]byte("{}"))
		cancel()
	}))
	defer coordinator.Close()
	hang := time.AfterFunc(testlimit.Hang, cancel)
	defer hang.Stop()

	client := worker.NewClient(coordinator.URL, "")
	client.WorkerID = "standalone"
	var results []error
	err = client.PollLoopWithBatch(ctx, 10*time.Millisecond, nil, func(ctx context.Context, item worker.BatchWorkItem) error {
		err := BatchHandler(e)(ctx, item)
		results = append(results, err)
		return err
	})
	if err != nil || len(results) != 1 || polls.Load() < 2 {
		t.Fatalf("loop: %v, %d polls, scans: %v", err, polls.Load(), results)
	}
	return results[0]
}

// The installed go command asks a local proxy for a release it does not have.
func TestScanGoFetch(t *testing.T) {
	const build = "go1.21.5"
	if !newerGo(runtime.Version(), build) {
		t.Skip("needs a newer Go")
	}
	for _, refuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("refuse=%t", refuse), func(t *testing.T) {
			var asked, posts atomic.Int32
			stop := make(chan struct{})
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, build) {
					asked.Add(1)
				}
				if !refuse {
					select {
					case <-stop:
					case <-r.Context().Done():
					}
				}
				http.Error(w, "refused", http.StatusForbidden)
			}))
			defer proxy.Close()
			defer close(stop)
			t.Setenv("GOTOOLCHAIN", "auto")
			t.Setenv("GOPROXY", proxy.URL)
			t.Setenv("GOMODCACHE", t.TempDir())
			t.Setenv("GOFLAGS", "-modcacherw")

			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "go.mod"), "module sample\n\ngo 1.21\n")
			mustWrite(t, filepath.Join(dir, "main.go"), "package main\nfunc main(){}")
			var got CodeSurvivalScanResult
			client := &http.Client{Transport: scanTransport(func(req *http.Request) (*http.Response, error) {
				posts.Add(1)
				if err := json.NewDecoder(req.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
			})}
			item := fixtureItem("https://example.invalid")
			git := newStubGit()
			git.responses["diff-tree --no-commit-id --name-only -r --diff-filter=AM "+item.MergeSha] = stubResp{out: "main.go"}
			for _, ref := range []string{item.MergeSha, "HEAD"} {
				git.responses["blame -l --line-porcelain "+ref+" -- main.go"] = stubResp{out: blameAtLine(item.MergeSha, 2)}
			}
			t.Setenv("DONMAI_CODE_SURVIVAL_RUN_TIMEOUT", "3s")
			if refuse {
				t.Setenv("DONMAI_CODE_SURVIVAL_RUN_TIMEOUT", "1m")
			}
			e := NewExecutor(Options{
				CallerLogsFailures: true, Logger: discardLogger(), GitRunner: git, HTTPClient: client,
				WorkareaProvider: func() (Workarea, error) { return Workarea{Path: dir, Release: func() {}}, nil },
				GoReachability: func(ctx context.Context, log *slog.Logger, path string, files map[string][]int) reachabilityResult {
					return goRelease(build).analyzeWithRTA(ctx, log, path, files, rta.Analyze)
				},
			})
			err := pollScan(t, e, item)
			if asked.Load() == 0 {
				t.Fatalf("the proxy was not asked for %s: %v", build, err)
			}
			if refuse {
				if err != nil || posts.Load() != 1 || got.Status != StatusOK || !newerGo("go"+got.Executor.Toolchains.Go, build) {
					t.Fatalf("no fallback to the installed Go: %v, %d posts, %+v", err, posts.Load(), got)
				}
				return
			}
			if !errors.Is(err, context.DeadlineExceeded) || posts.Load() != 0 ||
				!strings.Contains(err.Error(), "fetching the Go release "+build) ||
				!strings.Contains(err.Error(), "the scan used its 3s, set DONMAI_CODE_SURVIVAL_RUN_TIMEOUT to allow up to 50m0s") {
				t.Fatalf("%d posts: %v", posts.Load(), err)
			}
		})
	}
}

func TestScanGoCancellation(t *testing.T) {
	installScanGo(t)
	dir := t.TempDir()
	t.Setenv("CANDIDATE", "slow")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if data, _ := os.ReadFile(filepath.Join(dir, "calls")); strings.Contains(string(data), "+auto env GOVERSION") {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	start := time.Now()
	res := goRelease("go1.26.12").analyzeWithRTA(ctx, discardLogger(), dir, map[string][]int{"main.go": {1}}, rta.Analyze)
	if res.diagnostic != "the scan ended while fetching the Go release go1.26.12" || !res.partial || time.Since(start) > 10*time.Second {
		t.Fatalf("after %s: %+v", time.Since(start), res)
	}
	if calls := scanGoCalls(t, dir); strings.Contains(calls, " list ") {
		t.Fatalf("the analysis went on after the scan ended:\n%s", calls)
	}
}
