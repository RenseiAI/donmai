package afcli

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/RenseiAI/donmai/internal/testlimit"
	providerstub "github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// The shim of an agent run starts before the runner makes the work folder.
// While the harness runs, a controller sends what the daemon sends for a move
// and captures the folder as the daemon does.
func TestAgentRunMoveLateWorkFolder(t *testing.T) {
	// Changes package variables and the environment, so it is not parallel.
	for _, key := range sessionshim.EnvKeys() {
		t.Setenv(key, "")
	}
	launchFrom, start, registry := launchFromEnvForAgentRun, startHeadlessShimForAgentRun, buildRegistryForAgentRun
	t.Cleanup(func() {
		launchFromEnvForAgentRun, startHeadlessShimForAgentRun, buildRegistryForAgentRun = launchFrom, start, registry
	})
	detailURL, parent, detail := setupAgentRunHeadlessFixture(t, "")
	dir, err := os.MkdirTemp("/tmp", "mvf") // a socket path must stay short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	launch := sessionshim.Launch{
		Identity:     sessionshim.Identity{OrgID: "org-test", SessionID: detail.SessionID},
		RegistryDir:  dir,
		Orphan:       sessionshim.OrphanPolicy{Deadline: 10 * testlimit.Hang, TerminationGrace: time.Second},
		ProcessEpoch: 1,
	}
	launchFromEnvForAgentRun = func() (sessionshim.Launch, error) { return launch, nil }
	startHeadlessShimForAgentRun = func(opts sessionshim.HeadlessOptions) (*sessionshim.Shim, error) {
		if _, err := os.Stat(opts.WorkareaRoot); !os.IsNotExist(err) {
			t.Errorf("the work folder exists before the run, the test proves nothing: %v", err)
		}
		return sessionshim.StartHeadless(opts)
	}
	captured := false
	capture := func() {
		shims, err := sessionshim.NewRegistry(dir)
		if err != nil {
			t.Error(err)
			return
		}
		rec, err := shims.Get(launch.Identity)
		if err != nil {
			t.Error(err)
			return
		}
		ctrl, err := sessionshim.Dial(t.Context(), rec, sessionshim.ControllerOptions{Workload: sessionshim.WorkloadHeadless, ControllerID: "daemon"})
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = ctrl.Close() }()
		ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
		defer cancel()
		limit := int64(testlimit.Hang / 2)
		prepared, err := ctrl.MoveControl(ctx, shimwire.MoveControl{Action: shimwire.MoveControlPrepare, StopBoundNanos: int64(2 * time.Second), TimeoutNanos: limit})
		if err != nil || prepared.Status != "prepared" {
			t.Errorf("an ordinary agent run cannot move: %+v %v", prepared, err)
			return
		}
		folders := &worktree.HeldFolders{}
		defer folders.Close()
		res, err := worktree.CreateMoveCheckpoint(ctx, rec.WorkareaRoot, "late-folder", worktree.CreateMoveCheckpointOptions{Folders: folders})
		if err != nil || len(res.Repos) != 1 {
			t.Errorf("capture: %+v %v", res, err)
		}
		if err := folders.Check(); err != nil {
			t.Error(err)
		}
		captured = true
		if reply, err := ctrl.MoveControl(ctx, shimwire.MoveControl{Action: shimwire.MoveControlAbort, PrepareID: prepared.RequestID, TimeoutNanos: limit}); err != nil || reply.Status != "aborted" {
			t.Errorf("abort: %+v %v", reply, err)
		}
	}
	buildRegistryForAgentRun = func(_ *slog.Logger, _ agentRunCtorHints, _ string) *runner.Registry {
		reg := runner.NewRegistry()
		p, err := providerstub.New()
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.Register(moveProbeProvider{Provider: p, probe: capture}); err != nil {
			t.Fatal(err)
		}
		return reg
	}
	cmd := &cobra.Command{}
	cmd.SetOut(&bytes.Buffer{})
	if err := runAgentRun(t.Context(), cmd, &agentRunOpts{sessionID: detail.SessionID, daemonURL: detailURL, worktree: parent, jsonOut: true}); err != nil {
		t.Errorf("run: %v", err)
	}
	if !captured {
		t.Error("nothing was captured")
	}
}
