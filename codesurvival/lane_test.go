package codesurvival

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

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
