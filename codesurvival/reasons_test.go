package codesurvival

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

func TestHandleReasons(t *testing.T) {
	rejected := reachabilityResult{partial: true, reason: SkipReachabilityError, sourceRejected: true, diagnostic: "failed packages: sample"}
	broad := reachabilityResult{reason: SkipGoBroadAnalysis}
	for _, caller := range []bool{false, true} {
		for _, tc := range []struct {
			name   string
			goPass reachabilityResult
			status ScanStatus
			want   ScanSkipReason
		}{
			{"partial", rejected, StatusPartial, "go_newer_than_scanner"},
			{"complete", broad, StatusOK, "go_broad_analysis"},
			{"plain", reachabilityResult{}, StatusOK, ""},
			{"missing", broad, StatusPartial, "go_broad_analysis"},
			{"missingOnly", reachabilityResult{}, StatusPartial, ""},
			{"both", rejected, StatusPartial, "go_newer_than_scanner"},
			{"ts", broad, StatusPartial, "reachability_timeout"},
			{"fallback", reachabilityResult{partial: true}, StatusPartial, "reachability_error"},
			{"failed", rejected, StatusPartial, "go_newer_than_scanner"},
			{"interrupted", broad, StatusOK, "go_broad_analysis"},
			{"skipped", reachabilityResult{}, StatusSkipped, "repo_gone"},
		} {
			t.Run(fmt.Sprintf("%s/caller=%t", tc.name, caller), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				item := fixtureItem("https://example.invalid")
				git := newStubGit()
				files := []string{"main.go"}
				switch tc.name {
				case "both", "ts":
					files = append(files, "main.ts")
				case "missing", "missingOnly":
					files = append(files, "gone.go")
				case "skipped":
					item.GitCredential.CloneURL = ""
				}
				git.responses["diff-tree --no-commit-id --name-only -r --diff-filter=AM "+item.MergeSha] = stubResp{out: strings.Join(files, "\n")}
				for _, file := range files {
					for _, ref := range []string{item.MergeSha, "HEAD"} {
						git.responses["blame -l --line-porcelain "+ref+" -- "+file] = stubResp{out: blameAtLine(item.MergeSha, 1)}
					}
				}
				git.responses["blame -l --line-porcelain HEAD -- gone.go"] = stubResp{err: errors.New("gone")}
				posts := 0
				var got CodeSurvivalScanResult
				client := &http.Client{Transport: scanTransport(func(req *http.Request) (*http.Response, error) {
					posts++
					body, err := io.ReadAll(req.Body)
					if err == nil {
						err = json.Unmarshal(body, &got)
					}
					if err != nil {
						t.Fatal(err)
					}
					if tc.name != "skipped" && !strings.Contains(string(body), `"toolchains":{"go":"1.27","goScanner":"1.26"`) {
						t.Errorf("toolchains missing: %s", body)
					}
					switch tc.name {
					case "failed":
						return nil, errors.New("unavailable")
					case "interrupted":
						cancel()
						return nil, context.Canceled
					}
					return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
				})}
				var logs strings.Builder
				e := NewExecutor(Options{
					Logger: slog.New(slog.NewTextHandler(&logs, nil)), CallerLogsFailures: caller, GitRunner: git, HTTPClient: client,
					GoReachability: func(context.Context, *slog.Logger, string, map[string][]int) reachabilityResult { return tc.goPass },
					TSRunner:       &stubTSRunner{avail: true, out: []byte(`{"status":"partial","reason":"timeout"}`)},
				})
				e.goVersions = func(context.Context, string, bool, string) (string, string) { return "go1.27", "go1.26" }
				err := e.Handle(ctx, item)
				if got.ContractVersion != 1 || posts != 1 || got.Status != tc.status {
					t.Fatalf("posts=%d result=%+v err=%v", posts, got, err)
				}
				checkReason(t, got, tc.want)
				line := logs.String()
				switch tc.name {
				case "skipped":
					if caller && fmt.Sprint(err) != "codesurvival: scan skipped: repo_gone" || !caller && err != nil {
						t.Fatalf("skip: %v", err)
					}
					return
				case "failed", "interrupted":
					if tc.name == "interrupted" && !errors.Is(err, context.Canceled) {
						t.Fatalf("cancellation lost: %v", err)
					}
					if caller || tc.name == "interrupted" {
						line = fmt.Sprint(err)
					} else if err != nil {
						t.Fatal(err)
					}
					if !strings.Contains(line, "result POST "+tc.name) || !strings.Contains(line, string(tc.want)) || strings.Contains(line, "skipped") {
						t.Fatal(line)
					}
					return
				}
				if err != nil || strings.Count(line, "scan complete") != 1 || strings.Contains(line, "scan skipped") {
					t.Fatalf("err=%v logs=%s", err, line)
				}
				_, completion, _ := strings.Cut(line, "scan complete")
				completion, _, _ = strings.Cut(completion, "\n")
				if tc.want != "" && !strings.Contains(completion, string(tc.want)) {
					t.Fatal(line)
				}
				const advice = "this host uses Go 1.27, this program was built with Go 1.26, so the Go analysis was not possible; use a release built with Go 1.27 or newer."
				if tc.goPass.sourceRejected {
					if !strings.Contains(completion, advice) || !strings.Contains(completion, "failed packages: sample") {
						t.Fatal(line)
					}
				} else if strings.Contains(line, "this host uses Go") {
					t.Fatal(line)
				}
				if tc.name == "both" && !strings.Contains(completion, "reachability_timeout") {
					t.Fatal(line)
				}
				if (got.HotWeighted != nil) != (tc.status == StatusOK || strings.HasPrefix(tc.name, "missing")) {
					t.Fatalf("weighting changed: %+v", got)
				}
			})
		}
	}
}
