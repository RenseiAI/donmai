package codesurvival

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type interruptGit struct {
	*stubGit
	stage     string
	interrupt func()
}

func (g interruptGit) run(ctx context.Context, dir string, args ...string) (string, error) {
	if args[0] == g.stage {
		g.interrupt()
		return "", ctx.Err()
	}
	return g.stubGit.run(ctx, dir, args...)
}

func TestScanInterrupted(t *testing.T) {
	for _, stage := range []string{"clone", "timeout", "cat-file", "blame", "reachability"} {
		t.Run(stage, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
			item := fixtureItem(srv.URL)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			git := interruptGit{newStubGit(), stage, cancel}
			want := context.Canceled
			if stage == "timeout" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 10*time.Millisecond)
				defer stop()
				want = context.DeadlineExceeded
				git.stage = "clone"
				git.interrupt = func() { <-ctx.Done() }
			}
			git.responses["diff-tree --no-commit-id --name-only -r --diff-filter=AM "+item.MergeSha] = stubResp{out: "main.go"}
			for _, ref := range []string{item.MergeSha, "HEAD"} {
				git.responses["blame -l --line-porcelain "+ref+" -- main.go"] = stubResp{out: blameAtLine(item.MergeSha, 1)}
			}
			e := NewExecutor(Options{GitRunner: git, CallerLogsFailures: true, GoReachability: func(context.Context, *slog.Logger, string, map[string][]int) reachabilityResult {
				if stage == "reachability" {
					cancel()
				}
				return reachabilityResult{}
			}})
			err := e.Handle(ctx, item)
			srv.Close()
			if !errors.Is(err, want) || hits.Load() != 0 {
				t.Errorf("got %v and %d requests, want %v and zero", err, hits.Load(), want)
			}
		})
	}
}

func TestScanOutcomeLog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	for _, tc := range []struct{ name, want string }{
		{"success", "scan complete"}, {"clone", "repo_gone"}, {"commit", "shallow_history"}, {"failed", "workarea_failed"}, {"delivery", "POST failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs strings.Builder
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			item := fixtureItem(srv.URL)
			git := newStubGit()
			opts := Options{GitRunner: git, Logger: logger, CallerLogsFailures: true}
			switch tc.name {
			case "clone":
				item.GitCredential.CloneURL = ""
			case "commit":
				git.responses["cat-file -e "+item.MergeSha+"^{commit}"] = stubResp{err: errors.New("missing")}
			case "failed":
				opts.WorkareaProvider = func() (Workarea, error) { return Workarea{}, errors.New(item.GitCredential.Token) }
			case "delivery":
				item.ResultEndpoint += "%"
			}
			e := NewExecutor(opts)
			if e.logger != logger {
				t.Error("supplied logger replaced")
			}
			err := e.Handle(t.Context(), item)
			if (err == nil) != (tc.name == "success") {
				t.Error("unexpected handler outcome")
			}
			if err != nil {
				logger.Warn("incomplete", "job", item.BatchJobID, "err", err)
			}
			line := logs.String()
			if strings.Count(line, "\n") != 1 || !strings.Contains(line, item.BatchJobID) || !strings.Contains(line, tc.want) {
				t.Errorf("want one job log containing %q", tc.want)
			}
			if strings.Contains(line, item.GitCredential.Token) || strings.Contains(line, item.ResultAuth) || strings.Contains(line, srv.URL) {
				t.Error("sensitive log output")
			}
		})
	}
}

type scanTransport func(*http.Request) (*http.Response, error)

func (f scanTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestScanRequestContext(t *testing.T) {
	deadline := time.Now().Add(10 * time.Second)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	client := &http.Client{Transport: scanTransport(func(req *http.Request) (*http.Response, error) {
		if got, ok := req.Context().Deadline(); !ok || !got.Equal(deadline) {
			t.Error("result request lost scan deadline")
		}
		cancel()
		if req.Context().Err() != context.Canceled {
			t.Error("request still active after cancellation")
		}
		return nil, context.Canceled
	})}
	e := NewExecutor(Options{GitRunner: newStubGit(), HTTPClient: client, CallerLogsFailures: true})
	if err := e.Handle(ctx, fixtureItem("/result")); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want cancellation", err)
	}
}
