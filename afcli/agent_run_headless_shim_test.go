package afcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/daemon"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/prompt"
	providerstub "github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/workarea"
	"github.com/RenseiAI/donmai/sessionshim"
)

func setupAgentRunHeadlessFixture(t *testing.T, mode string) (detailURL, worktreeDir string, detail *daemon.SessionDetail) {
	t.Helper()
	repo := makeSpecDecoratorBareRepo(t)
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"refreshed":true,"committed":true}`))
	}))
	t.Cleanup(platform.Close)

	detail = &daemon.SessionDetail{
		SessionID:       "11111111-1111-4111-8111-111111111111",
		IssueIdentifier: "ENG-101",
		Repository:      repo,
		Ref:             "main",
		Mode:            mode,
		WorkType:        "acceptance",
		Body:            "headless shim agent run test",
		WorkerID:        "worker-test-1",
		AuthToken:       "tok-test-1",
		PlatformURL:     platform.URL,
		ResolvedProfile: &daemon.SessionResolvedProfile{Provider: "stub"},
	}
	detailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/daemon/sessions/"+detail.SessionID {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(detail) //nolint:gosec // G117: fixed test-only credentials
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(detailSrv.Close)
	return detailSrv.URL, t.TempDir(), detail
}

// Exercise the hooks while the real agent run loop is consuming events.
type moveProbeProvider struct {
	agent.Provider
	probe func()
}

func (p moveProbeProvider) Spawn(ctx context.Context, spec agent.Spec) (agent.Handle, error) {
	h, err := p.Provider.Spawn(ctx, spec)
	if err != nil {
		return nil, err
	}
	return &moveProbeHandle{Handle: h, probe: sync.OnceFunc(p.probe)}, nil
}

type moveProbeHandle struct {
	agent.Handle
	probe func()
}

func (h *moveProbeHandle) Events() <-chan agent.Event {
	h.probe()
	return h.Handle.Events()
}

func TestRunAgentRunHeadlessShimContractMatrix(t *testing.T) {
	// Mutates package-level seam vars and env; run sequentially.
	for _, key := range sessionshim.EnvKeys() {
		t.Setenv(key, "")
	}

	origLaunch := launchFromEnvForAgentRun
	origStart := startHeadlessShimForAgentRun
	origRegistry := buildRegistryForAgentRun
	t.Cleanup(func() {
		launchFromEnvForAgentRun = origLaunch
		startHeadlessShimForAgentRun = origStart
		buildRegistryForAgentRun = origRegistry
	})

	t.Run("no launch contract uses direct path unchanged", func(t *testing.T) {
		detailURL, wtDir, detail := setupAgentRunHeadlessFixture(t, "")
		var startCalls atomic.Int32
		launchFromEnvForAgentRun = func() (sessionshim.Launch, error) {
			return sessionshim.Launch{}, sessionshim.ErrNoLaunch
		}
		startHeadlessShimForAgentRun = func(opts sessionshim.HeadlessOptions) (*sessionshim.Shim, error) {
			startCalls.Add(1)
			return sessionshim.StartHeadless(opts)
		}
		buildRegistryForAgentRun = func(_ *slog.Logger, _ agentRunCtorHints, _ string) *runner.Registry {
			reg := runner.NewRegistry()
			p, _ := providerstub.New()
			_ = reg.Register(p)
			return reg
		}

		cmd := &cobra.Command{}
		var out bytes.Buffer
		cmd.SetOut(&out)
		err := runAgentRun(context.Background(), cmd, &agentRunOpts{
			sessionID: detail.SessionID,
			daemonURL: detailURL,
			worktree:  wtDir,
			jsonOut:   true,
		})
		if err != nil {
			t.Fatalf("runAgentRun without launch contract: %v", err)
		}
		if got := startCalls.Load(); got != 0 {
			t.Fatalf("StartHeadless called %d times without launch contract, want 0", got)
		}
	})

	t.Run("malformed launch contract fails closed without running harness", func(t *testing.T) {
		detailURL, wtDir, detail := setupAgentRunHeadlessFixture(t, "")
		var startCalls atomic.Int32
		var registryCalls atomic.Int32
		launchFromEnvForAgentRun = func() (sessionshim.Launch, error) {
			return sessionshim.LaunchFromEnv(func(k string) string {
				if k == sessionshim.EnvOwnership {
					return "1"
				}
				return ""
			})
		}
		startHeadlessShimForAgentRun = func(opts sessionshim.HeadlessOptions) (*sessionshim.Shim, error) {
			startCalls.Add(1)
			return sessionshim.StartHeadless(opts)
		}
		buildRegistryForAgentRun = func(_ *slog.Logger, _ agentRunCtorHints, _ string) *runner.Registry {
			registryCalls.Add(1)
			reg := runner.NewRegistry()
			p, _ := providerstub.New()
			_ = reg.Register(p)
			return reg
		}

		cmd := &cobra.Command{}
		err := runAgentRun(context.Background(), cmd, &agentRunOpts{
			sessionID: detail.SessionID,
			daemonURL: detailURL,
			worktree:  wtDir,
			jsonOut:   false,
		})
		if err == nil {
			t.Fatal("runAgentRun with malformed launch contract succeeded, want fail-closed error")
		}
		if got := startCalls.Load(); got != 0 {
			t.Fatalf("StartHeadless called %d times on malformed contract, want 0", got)
		}
		if got := registryCalls.Load(); got != 0 {
			t.Fatalf("harness registry constructed %d times on malformed contract, want 0", got)
		}
	})

	t.Run("valid launch contract starts headless shim and awaits terminal observation", func(t *testing.T) {
		detailURL, wtDir, detail := setupAgentRunHeadlessFixture(t, "")
		regDir, err := os.MkdirTemp("/tmp", "afh")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(regDir) })

		launch := sessionshim.Launch{
			Identity:     sessionshim.Identity{OrgID: "org-test", SessionID: detail.SessionID},
			RegistryDir:  regDir,
			Orphan:       sessionshim.OrphanPolicy{Deadline: 10 * testlimit.Hang, TerminationGrace: time.Second},
			ProcessEpoch: 3,
		}
		var captured sessionshim.HeadlessOptions
		var startCalls, prepares atomic.Int32
		launchFromEnvForAgentRun = func() (sessionshim.Launch, error) {
			return launch, nil
		}
		startHeadlessShimForAgentRun = func(opts sessionshim.HeadlessOptions) (*sessionshim.Shim, error) {
			startCalls.Add(1)
			captured = opts
			return sessionshim.StartHeadless(opts)
		}
		buildRegistryForAgentRun = func(_ *slog.Logger, _ agentRunCtorHints, _ string) *runner.Registry {
			reg := runner.NewRegistry()
			p, _ := providerstub.New()
			_ = reg.Register(moveProbeProvider{Provider: p, probe: func() {
				r, ok := captured.Runner.(*sessionshim.InProcessRunner)
				if !ok {
					t.Error("missing in-process runner")
					return
				}
				// A second Prepare succeeds only if Abort reopened the turn gate.
				for range 2 {
					if _, err := r.PrepareMoveStop(t.Context(), time.Second); err != nil {
						t.Errorf("prepare move: %v", err)
						return
					}
					prepares.Add(1)
					r.AbortMoveStop()
				}
			}})
			return reg
		}

		cmd := &cobra.Command{}
		var out bytes.Buffer
		cmd.SetOut(&out)
		if err := runAgentRun(context.Background(), cmd, &agentRunOpts{
			sessionID: detail.SessionID,
			daemonURL: detailURL,
			worktree:  wtDir,
			jsonOut:   true,
		}); err != nil {
			t.Fatalf("runAgentRun with valid headless launch contract: %v", err)
		}
		if prepares.Load() != 2 {
			t.Error("move hooks did not prepare twice")
		}
		if got := startCalls.Load(); got != 1 {
			t.Fatalf("StartHeadless called %d times, want 1", got)
		}
		if captured.Identity != launch.Identity {
			t.Fatalf("StartHeadless identity = %+v, want %+v", captured.Identity, launch.Identity)
		}
		if captured.ProcessEpoch != launch.ProcessEpoch {
			t.Fatalf("StartHeadless epoch = %d, want %d", captured.ProcessEpoch, launch.ProcessEpoch)
		}
		if captured.Orphan != launch.Orphan {
			t.Fatalf("StartHeadless orphan = %+v, want %+v", captured.Orphan, launch.Orphan)
		}
		wantOutboxKey := workarea.StandaloneOutboxKey(detail.SessionID, shimTerminalAttempt)
		if captured.OutboxKey != wantOutboxKey {
			t.Fatalf("StartHeadless outboxKey = %q, want %q", captured.OutboxKey, wantOutboxKey)
		}
		if captured.WorkareaPath != filepath.Join(wtDir, detail.SessionID) {
			t.Fatalf("StartHeadless workareaPath = %q, want %q", captured.WorkareaPath, filepath.Join(wtDir, detail.SessionID))
		}
		if captured.Runner == nil || captured.Runner.PID() != os.Getpid() {
			t.Fatalf("StartHeadless runner PID = %v, want %d", captured.Runner, os.Getpid())
		}
		exit, ok := captured.Runner.Exit()
		if !ok || exit.ExitCode != 0 {
			t.Fatalf("in-process runner Exit() = (%+v, %v), want ({ExitCode:0}, true)", exit, ok)
		}

		// Tombstone must already be persisted before runAgentRun returns.
		registry, err := sessionshim.NewRegistry(regDir)
		if err != nil {
			t.Fatal(err)
		}
		tomb, err := registry.GetTombstone(launch.Identity)
		if err != nil {
			t.Fatalf("registry.GetTombstone = (%+v, err=%v), want persisted tombstone", tomb, err)
		}
		if tomb.Workload != sessionshim.WorkloadHeadless || tomb.Cause != sessionshim.HeadlessExitCompleted {
			t.Fatalf("tombstone workload=%q cause=%q, want headless/completed", tomb.Workload, tomb.Cause)
		}
		if tomb.OutboxKey != wantOutboxKey || tomb.OutboxState != sessionshim.HeadlessOutboxDelivered {
			t.Fatalf("tombstone outbox = (%q, %q), want (%q, %q)",
				tomb.OutboxKey, tomb.OutboxState, wantOutboxKey, sessionshim.HeadlessOutboxDelivered)
		}
	})

	t.Run("StartHeadless failure fails closed without running harness", func(t *testing.T) {
		detailURL, wtDir, detail := setupAgentRunHeadlessFixture(t, "")
		regDir := t.TempDir()
		launchFromEnvForAgentRun = func() (sessionshim.Launch, error) {
			return sessionshim.Launch{
				Identity:     sessionshim.Identity{OrgID: "org-test", SessionID: detail.SessionID},
				RegistryDir:  regDir,
				Orphan:       sessionshim.OrphanPolicy{Deadline: 10 * testlimit.Hang, TerminationGrace: time.Second},
				ProcessEpoch: 1,
			}, nil
		}
		startHeadlessShimForAgentRun = func(sessionshim.HeadlessOptions) (*sessionshim.Shim, error) {
			return nil, errors.New("injected start failure")
		}
		var spawned atomic.Int32
		buildRegistryForAgentRun = func(_ *slog.Logger, _ agentRunCtorHints, _ string) *runner.Registry {
			reg := runner.NewRegistry()
			p, _ := providerstub.New()
			_ = reg.Register(p)
			return reg
		}

		cmd := &cobra.Command{}
		err := runAgentRun(context.Background(), cmd, &agentRunOpts{
			sessionID: detail.SessionID,
			daemonURL: detailURL,
			worktree:  wtDir,
			jsonOut:   false,
		})
		if err == nil {
			t.Fatal("runAgentRun succeeded despite StartHeadless failure, want fail-closed error")
		}
		if got := spawned.Load(); got != 0 {
			t.Fatalf("harness spawned %d times after StartHeadless failure, want 0", got)
		}
	})

	t.Run("interactive mode leaves shim ownership to ptycli", func(t *testing.T) {
		detailURL, wtDir, detail := setupAgentRunHeadlessFixture(t, prompt.InteractiveRunMode)
		regDir := t.TempDir()
		var startCalls atomic.Int32
		launchFromEnvForAgentRun = func() (sessionshim.Launch, error) {
			return sessionshim.Launch{
				Identity:     sessionshim.Identity{OrgID: "org-test", SessionID: detail.SessionID},
				RegistryDir:  regDir,
				Orphan:       sessionshim.OrphanPolicy{Deadline: 10 * testlimit.Hang, TerminationGrace: time.Second},
				ProcessEpoch: 1,
			}, nil
		}
		startHeadlessShimForAgentRun = func(opts sessionshim.HeadlessOptions) (*sessionshim.Shim, error) {
			startCalls.Add(1)
			return sessionshim.StartHeadless(opts)
		}
		buildRegistryForAgentRun = func(_ *slog.Logger, _ agentRunCtorHints, _ string) *runner.Registry {
			reg := runner.NewRegistry()
			p, _ := providerstub.New()
			_ = reg.Register(p)
			return reg
		}

		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		cmd := &cobra.Command{}
		_ = runAgentRun(ctx, cmd, &agentRunOpts{
			sessionID: detail.SessionID,
			daemonURL: detailURL,
			worktree:  wtDir,
			jsonOut:   false,
		})
		if got := startCalls.Load(); got != 0 {
			t.Fatalf("StartHeadless called %d times for interactive mode, want 0", got)
		}
	})
}
