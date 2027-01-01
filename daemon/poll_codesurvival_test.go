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

func TestScanPollRunTimeout(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	mustWrite(t, filepath.Join(dir, "git"), []byte("#!/bin/sh\n[ \"$1\" = clone ] || exit 0\nexec sleep 600\n"), 0o700)
	t.Setenv("DONMAI_CODE_SURVIVAL_RUN_TIMEOUT", "500ms")
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"org_id":"o"}`))
	job := `{"batchJobId":"%s","batchKind":"code-survival-scan","contractVersion":1,"orgId":"o","resultAuth":"test.` + claims + `.test","gitCredential":{"cloneUrl":"fixture"}}`
	opts := scanPollOptions(fmt.Sprintf(`{"batchWork":[`+job+`,`+job+`]}`, "first", "second"))
	warnings := make(chan string, 4)
	opts.LogWarn = func(format string, args ...any) { warnings <- fmt.Sprintf(format, args...) }
	p := NewPollService(opts)
	ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
	defer cancel()
	p.pollOnce(ctx)
	p.scanWG.Wait()
	if len(warnings) != 2 {
		t.Fatalf("got %d warnings, want one per scan", len(warnings))
	}
	for range 2 {
		if got := <-warnings; !strings.Contains(got, "the scan used its 500ms, set DONMAI_CODE_SURVIVAL_RUN_TIMEOUT") {
			t.Errorf("unexpected warning %s", got)
		}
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

func TestSharedScanTurns(t *testing.T) {
	for _, action := range []string{"rotate", "stop running", "stop waiting"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				starts := make(chan string, 4)
				release := make(chan struct{}, 4)
				start := func(name string) *PollService {
					opts := scanPollOptions("{" + survivalBatchJSON + "}")
					opts.OnCodeSurvival = func(ctx context.Context, item worker.BatchWorkItem) error {
						starts <- name + "/" + item.BatchJobID
						select {
						case <-release:
						case <-ctx.Done():
						}
						return nil
					}
					p := NewPollService(opts)
					p.Start()
					synctest.Wait()
					return p
				}
				a := start("a")
				defer a.Stop()
				b := start("b")
				defer b.Stop()
				check := func(want string) {
					t.Helper()
					synctest.Wait()
					if len(starts) != 1 {
						t.Fatalf("got %d starts, want only %s", len(starts), want)
					}
					if got := <-starts; got != want {
						t.Fatalf("started %s, want %s", got, want)
					}
				}
				check("a/first")
				switch action {
				case "rotate":
					for _, want := range []string{"b/first", "a/second", "b/second"} {
						release <- struct{}{}
						check(want)
					}
				case "stop running":
					a.Stop()
					check("b/first")
				case "stop waiting":
					b.Stop()
					synctest.Wait()
					if len(starts) != 0 {
						t.Fatal("stopping a waiter released the running slot")
					}
					release <- struct{}{}
					check("a/second")
				}
			})
		})
	}
}

func TestSharedScanExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		opts := scanPollOptions("{}")
		release := make(chan struct{})
		opts.OnCodeSurvival = func(context.Context, worker.BatchWorkItem) error { <-release; return nil }
		a := NewPollService(opts)
		a.dispatchCodeSurvival(t.Context(), worker.BatchWorkItem{}, time.Now().Add(time.Hour))
		defer func() { close(release); a.scanWG.Wait() }()
		synctest.Wait()
		started := make(chan struct{}, 1)
		warnings := make(chan string, 2)
		opts.OnCodeSurvival = func(context.Context, worker.BatchWorkItem) error { started <- struct{}{}; return nil }
		opts.LogWarn = func(format string, args ...any) { warnings <- fmt.Sprintf(format, args...) }
		b := NewPollService(opts)
		b.dispatchCodeSurvival(t.Context(), worker.BatchWorkItem{BatchJobID: "expired"}, time.Now().Add(time.Minute))
		b.scanWG.Wait()
		if len(started) != 0 || len(warnings) != 1 || !strings.Contains(<-warnings, "expired") {
			t.Fatalf("expired claim started %d times or missing warning", len(started))
		}
	})
}

func TestScanLimitTwo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := &scanLimiter{limit: 2}
		opts := scanPollOptions("{" + survivalBatchJSON + "}")
		started := make(chan struct{}, 4)
		opts.OnCodeSurvival = func(ctx context.Context, _ worker.BatchWorkItem) error {
			started <- struct{}{}
			<-ctx.Done()
			return nil
		}
		for range 2 {
			p := NewPollService(opts)
			p.scans = limiter
			p.Start()
			defer p.Stop()
		}
		synctest.Wait()
		if _, running, waiting := limiter.status(); len(started) != 2 || running != 2 || waiting != 2 {
			t.Fatalf("starts=%d running=%d waiting=%d", len(started), running, waiting)
		}
	})
}

type panicPollResponses chan scanPollBody

func (r panicPollResponses) RoundTrip(req *http.Request) (*http.Response, error) {
	return (<-r).RoundTrip(req)
}

func TestPollHandlerPanic(t *testing.T) {
	for _, lane := range []string{"batchWork", "kgExtractWork"} {
		t.Run(lane, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				responses := make(panicPollResponses, 3)
				responses <- scanPollBody(`{"` + lane + `":[{"batchJobId":"first"}]}`)
				responses <- scanPollBody(`{"` + lane + `":[{"batchJobId":"next"}]}`)
				responses <- `{"work":[{"sessionId":"session"}]}`
				opts := scanPollOptions("")
				opts.HTTPClient.Transport = responses
				opts.IntervalSeconds = 1
				session := make(chan struct{})
				next := make(chan struct{})
				finished := make(chan struct{})
				opts.OnWork = func(PollWorkItem) error {
					close(session)
					<-next
					close(finished)
					return nil
				}
				var logs []string
				opts.LogWarn = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
				handler := func(ctx context.Context, item worker.BatchWorkItem) error {
					<-session
					if item.BatchJobID == "first" {
						panic("fictional-private-text")
					}
					close(next)
					<-ctx.Done()
					return nil
				}
				opts.OnCodeSurvival, opts.OnKgExtractWork = handler, handler
				p := NewPollService(opts)
				p.kgSem = make(chan struct{}, 1)
				p.Start()
				synctest.Wait()
				time.Sleep(2 * time.Second)
				synctest.Wait()
				select {
				case <-finished:
				default:
					t.Fatal("session did not continue")
				}
				p.Stop()
				if len(logs) != 1 || !strings.Contains(logs[0], "first") || !strings.Contains(logs[0], "runtime/debug.Stack") || strings.Contains(logs[0], "fictional-private-text") {
					t.Errorf("unexpected warnings: %v", logs)
				}
			})
		})
	}
}
