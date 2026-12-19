package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/sessionshim"
)

// TestRunnerProvisioningProgressOrderAndBeforeProvision verifies:
//  1. A provisioning progress signal (phase "clone") is emitted BEFORE
//     worktree.Manager.Provision invokes git clone (proved by blocking inside
//     the fake CommandRunner and asserting the signal is already on disk).
//  2. While Provision blocks, periodic heartbeats advance the progress
//     timestamp.
//  3. After Provision unblocks, phase transitions follow the exact sequence
//     clone -> toolchain -> deps -> harness.
func TestRunnerProvisioningProgressOrderAndBeforeProvision(t *testing.T) {
	srv := mockPlatformServer(t)
	t.Cleanup(srv.Close)

	shimDir := t.TempDir()
	id := sessionshim.Identity{OrgID: "org-runner-prov", SessionID: "sess-runner-prov"}
	launch := sessionshim.Launch{
		Identity:     id,
		RegistryDir:  shimDir,
		ProcessEpoch: 3,
		Orphan:       sessionshim.DefaultOrphanPolicy(),
	}
	for k, v := range launch.Env() {
		t.Setenv(k, v)
	}

	cloneEntered := make(chan struct{})
	releaseClone := make(chan struct{})
	var enterOnce sync.Once

	blockingRunner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "git" && len(args) > 0 && args[0] == "clone" {
			enterOnce.Do(func() { close(cloneEntered) })
			<-releaseClone
			dst := args[len(args)-1]
			if err := os.MkdirAll(filepath.Join(dst, ".git"), 0o750); err != nil {
				return nil, err
			}
			return nil, nil
		}
		return nil, nil
	}

	wtm, err := worktree.NewManager(worktree.Options{
		ParentDir:     t.TempDir(),
		CommandRunner: blockingRunner,
	})
	if err != nil {
		t.Fatalf("worktree.NewManager: %v", err)
	}
	poster, err := result.NewPoster(result.Options{
		PlatformURL: srv.URL,
		WorkerID:    "worker-1",
		AuthToken:   "tok",
		HTTPClient:  srv.Client(),
		BaseDelay:   1,
	})
	if err != nil {
		t.Fatalf("result.NewPoster: %v", err)
	}
	reg := NewRegistry()
	p, err := stub.New()
	if err != nil {
		t.Fatalf("stub.New: %v", err)
	}
	if err := reg.Register(p); err != nil {
		t.Fatalf("Register: %v", err)
	}

	var mu sync.Mutex
	var transitions []sessionshim.ProvisioningPhase
	var heartbeatCount int
	var lastPhase sessionshim.ProvisioningPhase

	r, err := New(Options{
		Registry:                      reg,
		WorktreeManager:               wtm,
		Poster:                        poster,
		HTTPClient:                    srv.Client(),
		SkipBackstop:                  true,
		SkipSteering:                  true,
		SkipPostSession:               true,
		PreserveWorktreeAlways:        true,
		ProvisioningHeartbeatInterval: 25 * time.Millisecond,
		OnProvisioningProgress: func(phase sessionshim.ProvisioningPhase, _ time.Time) {
			mu.Lock()
			defer mu.Unlock()
			heartbeatCount++
			if phase != lastPhase {
				transitions = append(transitions, phase)
				lastPhase = phase
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	qw := QueuedWork{
		QueuedWork:  queuedWorkBase("ENG-401"),
		WorkerID:    "worker-1",
		AuthToken:   "tok",
		PlatformURL: srv.URL,
		ResolvedProfile: ResolvedProfile{
			Provider: agent.ProviderStub,
		},
	}
	qw.SessionID = id.SessionID
	qw.Repository = "https://example.test/org/repo.git"

	runDone := make(chan error, 1)
	go func() {
		_, runErr := r.Run(context.Background(), qw)
		runDone <- runErr
	}()

	select {
	case <-cloneEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Provision to enter git clone")
	}

	// Verify the clone signal was ALREADY written to the session-shim registry
	// BEFORE Provision's git clone ran.
	shimReg, err := sessionshim.NewRegistry(shimDir)
	if err != nil {
		t.Fatalf("sessionshim.NewRegistry: %v", err)
	}
	firstProgress, ok, err := shimReg.ProvisioningProgress(id, launch.ProcessEpoch)
	if err != nil || !ok {
		t.Fatalf("ProvisioningProgress while blocked in Provision = (%+v, ok=%v, err=%v), want clone signal",
			firstProgress, ok, err)
	}
	if firstProgress.Phase != sessionshim.ProvisioningPhaseClone {
		t.Fatalf("initial phase = %q, want %q", firstProgress.Phase, sessionshim.ProvisioningPhaseClone)
	}

	// While blocked in Provision, periodic heartbeats must advance UpdatedAt.
	deadline := time.Now().Add(2 * time.Second)
	var advanced bool
	for time.Now().Before(deadline) {
		later, ok, err := shimReg.ProvisioningProgress(id, launch.ProcessEpoch)
		if err == nil && ok && later.UpdatedAtUnixNano > firstProgress.UpdatedAtUnixNano {
			advanced = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !advanced {
		close(releaseClone)
		<-runDone
		t.Fatal("provisioning heartbeat did not advance UpdatedAt while Provision was blocked")
	}

	// Unblock Provision and wait for Run to finish.
	close(releaseClone)
	if err := <-runDone; err != nil {
		t.Fatalf("Runner.Run: %v", err)
	}

	// Verify exact phase sequence: clone -> toolchain -> deps -> harness.
	wantTransitions := []sessionshim.ProvisioningPhase{
		sessionshim.ProvisioningPhaseClone,
		sessionshim.ProvisioningPhaseToolchain,
		sessionshim.ProvisioningPhaseDeps,
		sessionshim.ProvisioningPhaseHarness,
	}
	mu.Lock()
	gotTransitions := append([]sessionshim.ProvisioningPhase(nil), transitions...)
	gotBeats := heartbeatCount
	mu.Unlock()
	if !slices.Equal(gotTransitions, wantTransitions) {
		t.Fatalf("phase transitions = %v, want %v", gotTransitions, wantTransitions)
	}
	if gotBeats < len(wantTransitions)+1 {
		t.Fatalf("progress emissions = %d, want at least %d (transitions + heartbeats)", gotBeats, len(wantTransitions)+1)
	}

	// Final on-disk sidecar reflects provisioning complete ("harness").
	finalProgress, ok, err := shimReg.ProvisioningProgress(id, launch.ProcessEpoch)
	if err != nil || !ok {
		t.Fatalf("final ProvisioningProgress = (%+v, ok=%v, err=%v), want harness", finalProgress, ok, err)
	}
	if !finalProgress.IsComplete() {
		t.Fatalf("final phase = %q, want IsComplete()=true (%q)", finalProgress.Phase, sessionshim.ProvisioningPhaseHarness)
	}
}
