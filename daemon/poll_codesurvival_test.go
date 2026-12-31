package daemon

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RenseiAI/donmai/codesurvival"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/worker"
)

type scanPollBody string

func (body scanPollBody) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
}

const survivalBatchJSON = `"batchWork":[{"batchJobId":"first","batchKind":"code-survival-scan"},{"batchJobId":"second","workType":"code-survival-scan"}]`

func scanPollOptions(body string) PollOptions {
	return PollOptions{
		WorkerID:        "worker",
		HTTPClient:      &http.Client{Transport: scanPollBody(body)},
		IntervalSeconds: 3600,
	}
}

func TestScanPollKeepsOtherLanesMoving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		opts := scanPollOptions(`{` + survivalBatchJSON + `,
 "work":[{"sessionId":"session"}],
 "landingWork":[{"orgId":"o","repoId":"r"}],
 "kgExtractWork":[{"batchJobId":"extract","workType":"kg-extraction"}]}`)
		var work []PollWorkItem
		var kg string
		scans := make(chan worker.BatchWorkItem, 2)
		opts.OnWork = func(item PollWorkItem) error { work = append(work, item); return nil }
		opts.OnKgExtractWork = func(_ context.Context, item worker.BatchWorkItem) error { kg = item.BatchJobID; return nil }
		opts.OnCodeSurvival = func(ctx context.Context, item worker.BatchWorkItem) error {
			scans <- item
			<-ctx.Done()
			return ctx.Err()
		}
		p := NewPollService(opts)
		p.Start()
		defer p.Stop()
		synctest.Wait()
		select {
		case item := <-scans:
			if item.Kind() != codesurvival.WorkTypeCodeSurvivalScan || !strings.Contains(string(item.Raw), item.BatchJobID) {
				t.Errorf("wrong scan envelope %v", item)
			}
		default:
			t.Error("no scan started")
		}
		if len(work) != 2 || work[0].SessionID != "session" || work[1].WorkType != LandingWorkType || work[1].OrganizationID != "o" || work[1].Repository != "r" || kg != "extract" {
			t.Errorf("unexpected session/landing count %d or extraction %q while scanning", len(work), kg)
		}
	})
}

func TestScanPollSerializesAcrossPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		opts := scanPollOptions("{" + survivalBatchJSON + "}")
		started := make(chan string, 4)
		release := make(chan struct{})
		opts.OnCodeSurvival = func(_ context.Context, item worker.BatchWorkItem) error {
			started <- item.BatchJobID
			<-release
			return nil
		}
		p := NewPollService(opts)
		p.pollOnce(t.Context())
		p.pollOnce(t.Context())
		synctest.Wait()
		if got := len(started); got != 1 {
			t.Errorf("started %d scans before releasing first, want 1", got)
		}
		close(release)
		p.scanWG.Wait()
		if len(started) != 4 {
			t.Fatalf("ran %d scans, want 4", len(started))
		}
	})
}

func TestScanPollDeadlineIncludesQueue(t *testing.T) {
	t.Setenv("DONMAI_CODE_SURVIVAL_RUN_TIMEOUT", "50m")
	synctest.Test(t, func(t *testing.T) {
		opts := scanPollOptions("{" + survivalBatchJSON + "}")
		warnings := make(chan string, 4)
		opts.LogWarn = func(format string, args ...any) { warnings <- fmt.Sprintf(format, args...) }
		started := make(chan time.Time, 2)
		opts.OnCodeSurvival = func(ctx context.Context, _ worker.BatchWorkItem) error {
			deadline, _ := ctx.Deadline()
			started <- deadline
			<-ctx.Done()
			return ctx.Err()
		}
		p := NewPollService(opts)
		received := time.Now()
		p.pollOnce(t.Context())
		synctest.Wait()
		time.Sleep(codeSurvivalTimeout)
		synctest.Wait()
		if len(started) != 1 {
			t.Fatalf("started %d scans, want only one", len(started))
		}
		if budget := (<-started).Sub(received); budget != codeSurvivalTimeout || budget <= 0 || budget > 55*time.Minute {
			t.Errorf("unexpected scan budget %v", budget)
		}
		if len(warnings) != 2 {
			t.Fatalf("got %d warnings, want two", len(warnings))
		}
		logs := <-warnings + "\n" + <-warnings
		for _, id := range []string{"first", "second"} {
			if strings.Count(logs, id) != 1 {
				t.Errorf("want one warning per job, got %s", logs)
			}
		}
	})
}

func TestScanPollLogsFailureOnce(t *testing.T) {
	opts := scanPollOptions(`{"batchWork":[{"batchJobId":"broken","workType":"code-survival-scan"}]}`)
	lockPollTestSlog(t)
	var logs strings.Builder
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(original) })
	opts.LogWarn = func(format string, args ...any) { slog.Warn(fmt.Sprintf(format, args...)) }
	p := NewPollService(opts)
	p.pollOnce(t.Context())
	p.scanWG.Wait()
	if strings.Count(logs.String(), "broken") != 1 {
		t.Fatalf("expected one rejection warning, got %s", logs.String())
	}
}

func TestScanPollStopJoinsAndRemovesClone(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "clone")
	t.Setenv("SCAN_MARKER", marker)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Publish the real clone destination atomically, then block until cancellation.
	script := `#!/bin/sh
[ "$1" = clone ] || exit 0
printf %s "$3" > "$SCAN_MARKER.tmp"
mv "$SCAN_MARKER.tmp" "$SCAN_MARKER"
exec sleep 600
`
	mustWrite(t, filepath.Join(dir, "git"), []byte(script), 0o700)
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"org_id":"o"}`))
	opts := scanPollOptions(`{"batchWork":[{"batchJobId":"running","batchKind":"code-survival-scan","contractVersion":1,"orgId":"o","resultAuth":"test.` + claims + `.test","gitCredential":{"cloneUrl":"fixture"}}]}`)
	p := NewPollService(opts)
	p.Start()
	t.Cleanup(p.Stop)
	path := string(waitForFile(t, marker, "scan clone"))
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
	defer cancel()
	if err := p.StopContext(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clone still present after stop: %v", err)
	}
}

func TestScanCompletedDuringStop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts := scanPollOptions("")
	opts.OnCodeSurvival = func(context.Context, worker.BatchWorkItem) error { cancel(); return nil }
	opts.LogWarn = func(string, ...any) { t.Error("completed scan logged as incomplete") }
	p := NewPollService(opts)
	p.dispatchCodeSurvival(ctx, worker.BatchWorkItem{BatchJobID: "done"}, time.Now().Add(codeSurvivalTimeout))
	p.scanWG.Wait()
	if ctx.Err() == nil {
		t.Error("handler never ran")
	}
}

func TestScanUnwiredPaddedTag(t *testing.T) {
	for _, tag := range effectiveRegistrationCapabilities([]string{" code-survival-scan "}, codesurvival.Lane{}) {
		if strings.TrimSpace(tag) == codesurvival.WorkTypeCodeSurvivalScan {
			t.Error("unwired scan advertised")
		}
	}
}

// Model a parent whose earlier deadline has elapsed but whose timer callback is delayed.
type delayedScanTimer struct{ context.Context }

func (delayedScanTimer) Deadline() (time.Time, bool) { return time.Unix(0, 0), true }

func TestScanSlotPastDeadline(t *testing.T) {
	opts := scanPollOptions("")
	opts.OnCodeSurvival = func(context.Context, worker.BatchWorkItem) error { t.Error("started expired scan"); return nil }
	var warning string
	opts.LogWarn = func(format string, args ...any) { warning = fmt.Sprintf(format, args...) }
	p := NewPollService(opts)
	p.dispatchCodeSurvival(delayedScanTimer{t.Context()}, worker.BatchWorkItem{BatchJobID: "late"}, time.Now())
	p.scanWG.Wait()
	if !strings.Contains(warning, "late") || !strings.Contains(warning, context.DeadlineExceeded.Error()) {
		t.Error("missing deadline warning")
	}
}

func TestScanPollRunBudget(t *testing.T) {
	for setting, want := range map[string]time.Duration{"": 15 * time.Minute, "4m": 4 * time.Minute, "invalid": 15 * time.Minute, "0s": 15 * time.Minute, "1h": 15 * time.Minute} {
		t.Run("timeout="+setting, func(t *testing.T) {
			t.Setenv("DONMAI_CODE_SURVIVAL_RUN_TIMEOUT", setting)
			synctest.Test(t, func(t *testing.T) {
				opts := scanPollOptions("{" + survivalBatchJSON + "}")
				started := 0
				opts.OnCodeSurvival = func(ctx context.Context, _ worker.BatchWorkItem) error {
					started++
					<-ctx.Done()
					return ctx.Err()
				}
				p := NewPollService(opts)
				start := time.Now()
				p.pollOnce(t.Context())
				p.scanWG.Wait()
				if elapsed := time.Since(start); started != 2 || elapsed != 2*want {
					t.Errorf("started=%d elapsed=%v", started, elapsed)
				}
			})
		})
	}
}

func TestScanPollStopDuringHTTP(t *testing.T) {
	for _, stage := range []string{"clone", "post"} {
		t.Run(stage, func(t *testing.T) {
			entered, release, disconnected := make(chan struct{}), make(chan struct{}), make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				close(entered)
				select {
				case <-release:
				case <-r.Context().Done():
					close(disconnected)
				}
			}))
			defer srv.Close()
			defer close(release)
			clone := ""
			if stage == "clone" {
				clone = srv.URL
			}
			claims := base64.RawURLEncoding.EncodeToString([]byte(`{"org_id":"o"}`))
			opts := scanPollOptions(`{"batchWork":[{"batchJobId":"job","batchKind":"code-survival-scan","contractVersion":1,"orgId":"o","resultAuth":"test.` + claims + `.test","gitCredential":{"cloneUrl":"` + clone + `"},"resultEndpoint":"` + srv.URL + `"}]}`)
			var logs strings.Builder
			opts.LogWarn = func(format string, args ...any) { fmt.Fprintf(&logs, format, args...) }
			p := NewPollService(opts)
			p.Start()
			t.Cleanup(p.Stop)
			select {
			case <-entered:
			case <-time.After(testlimit.Hang):
				t.Fatal("request never started")
			}
			ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
			defer cancel()
			if err := p.StopContext(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case <-disconnected:
			case <-ctx.Done():
				t.Fatal("request survived shutdown")
			}
			line := logs.String()
			if strings.Count(line, "job") != 1 || !strings.Contains(line, "context canceled") || (stage == "post" && !strings.Contains(line, "repo_gone")) {
				t.Error(line)
			}
		})
	}
}
