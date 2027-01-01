package codesurvival

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/worker"
)

type versionProbe struct {
	*stubGit
	ctx context.Context
}

func (g *versionProbe) run(ctx context.Context, dir string, args ...string) (string, error) {
	if args[0] == "--version" {
		g.ctx = ctx
	}
	return g.stubGit.run(ctx, dir, args...)
}

func TestCodeSurvivalLaneExecutesClaim(t *testing.T) {
	var hits atomic.Int32
	var auth string
	var result CodeSurvivalScanResult
	srv := captureServer(t, &hits, &auth, &result)
	defer srv.Close()
	git := &versionProbe{stubGit: newStubGit()}
	lane := NewLane(Options{GitRunner: git, WorkerVersion: "test", Logger: discardLogger()})
	item := fixtureItem(srv.URL)
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := lane.Handler(ctx, worker.BatchWorkItem{BatchJobID: item.BatchJobID, WorkType: lane.Capability, Raw: raw}); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 || result.Executor.WorkerVersion != "test" {
		t.Fatalf("got %d results with version %q", hits.Load(), result.Executor.WorkerVersion)
	}
	cancel()
	if git.ctx == nil || git.ctx.Err() != context.Canceled {
		t.Error("git version probe escaped scan cancellation")
	}
}

func TestCodeSurvivalLaneReturnsIncompleteResults(t *testing.T) {
	var hits atomic.Int32
	var auth string
	var result CodeSurvivalScanResult
	srv := captureServer(t, &hits, &auth, &result)
	defer srv.Close()
	lane := NewLane(Options{GitRunner: newStubGit(), CallerLogsFailures: true})
	for _, tc := range []struct{ endpoint, want string }{{srv.URL, "codesurvival: scan skipped: repo_gone"}, {"", "codesurvival: result POST failed (scan skipped: repo_gone)"}} {
		item := fixtureItem(tc.endpoint)
		item.GitCredential.CloneURL = ""
		raw, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		err = lane.Handler(t.Context(), worker.BatchWorkItem{BatchJobID: item.BatchJobID, WorkType: lane.Capability, Raw: raw})
		if err == nil || err.Error() != tc.want {
			t.Errorf("got %v, want %s", err, tc.want)
		}
	}
	if hits.Load() != 1 || result.Status != StatusSkipped {
		t.Error("expected one skipped result")
	}
}

func TestScanRunTimeout(t *testing.T) {
	for setting, want := range map[string]time.Duration{"": 15 * time.Minute, "4m": 4 * time.Minute, "50m": 50 * time.Minute, "invalid": 15 * time.Minute, "0s": 15 * time.Minute, "1h": 15 * time.Minute} {
		t.Run("timeout="+setting, func(t *testing.T) {
			t.Setenv("DONMAI_CODE_SURVIVAL_RUN_TIMEOUT", setting)
			var logs strings.Builder
			git := &versionProbe{stubGit: newStubGit()}
			e := NewExecutor(Options{GitRunner: git, CallerLogsFailures: true, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
			item := fixtureItem("")
			item.GitCredential.CloneURL = ""
			if err := e.Handle(context.Background(), item); err == nil || strings.Contains(err.Error(), "RUN_TIMEOUT") {
				t.Errorf("unexpected result %v", err)
			}
			deadline, ok := git.ctx.Deadline()
			if left := time.Until(deadline); !ok || left > want || left < want-time.Minute {
				t.Errorf("scan has %s, want %s", left, want)
			}
			if warned := strings.Contains(logs.String(), "invalid DONMAI_CODE_SURVIVAL_RUN_TIMEOUT"); warned != (setting != "" && want == 15*time.Minute) {
				t.Errorf("unexpected log %q", logs.String())
			}
		})
	}
}

// The setting cannot help a scan whose claim ran out first.
func TestScanClaimExpiry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	err := NewExecutor(Options{GitRunner: newStubGit(), CallerLogsFailures: true}).Handle(ctx, fixtureItem(""))
	if err == nil || err.Error() != context.DeadlineExceeded.Error() {
		t.Errorf("unexpected result %v", err)
	}
}
