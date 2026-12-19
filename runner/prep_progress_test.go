package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/kit"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/sessionshim"
)

type recordingPrepObserver struct {
	mu          sync.Mutex
	begins      []string
	progresses  []string
	details     []string
	totalBytes  int
	completed   int
	orderEvents []string
}

func (o *recordingPrepObserver) Begin(phase, detail string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.begins = append(o.begins, phase)
	o.details = append(o.details, detail)
	o.orderEvents = append(o.orderEvents, "begin:"+phase)
	return nil
}

func (o *recordingPrepObserver) Progress(phase string, bytesDelta int, detail string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.progresses = append(o.progresses, phase)
	o.details = append(o.details, detail)
	o.totalBytes += bytesDelta
	o.orderEvents = append(o.orderEvents, "progress:"+phase)
	return nil
}

func (o *recordingPrepObserver) Complete() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.completed++
	o.orderEvents = append(o.orderEvents, "complete")
	return nil
}

func (o *recordingPrepObserver) recordSpawn() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.orderEvents = append(o.orderEvents, "spawn")
}

type prepOrderProvider struct {
	agent.HarnessProvider
	observer *recordingPrepObserver
}

func (p *prepOrderProvider) Spawn(ctx context.Context, spec agent.Spec) (agent.Handle, error) {
	p.observer.recordSpawn()
	return p.HarnessProvider.Spawn(ctx, spec)
}

func TestRunnerReportsWorkspacePrepProgressAndCompletesBeforeSpawn(t *testing.T) {
	t.Parallel()

	obs := &recordingPrepObserver{}
	srv := mockPlatformServer(t)
	t.Cleanup(srv.Close)
	reg := NewRegistry()
	baseStub, err := stub.New()
	if err != nil {
		t.Fatalf("stub.New: %v", err)
	}
	if err := reg.Register(&prepOrderProvider{
		HarnessProvider: baseStub.(agent.HarnessProvider),
		observer:        obs,
	}); err != nil {
		t.Fatalf("reg.Register: %v", err)
	}

	wtDir := t.TempDir()
	wt, err := worktree.NewManager(worktree.Options{
		ParentDir: wtDir,
		CommandRunner: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "clone" {
				dst := args[len(args)-1]
				if mkErr := os.MkdirAll(filepath.Join(dst, ".git"), 0o750); mkErr != nil {
					return nil, mkErr
				}
				return []byte("Receiving objects: 100% (10/10), done.\n"), nil
			}
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	poster, err := result.NewPoster(result.Options{
		PlatformURL: srv.URL,
		WorkerID:    "worker-1",
		AuthToken:   "tok",
		HTTPClient:  srv.Client(),
		BaseDelay:   1,
	})
	if err != nil {
		t.Fatalf("NewPoster: %v", err)
	}

	r, err := New(Options{
		Registry:              reg,
		WorktreeManager:       wt,
		Poster:                poster,
		HTTPClient:            srv.Client(),
		SkipBackstop:          true,
		SkipSteering:          true,
		SkipPostSession:       true,
		WorkspacePrepObserver: obs,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}

	qw := QueuedWork{
		QueuedWork: prompt.QueuedWork{
			SessionID:       "sess-prep-runner",
			Repository:      "https://example.com/org/repo.git",
			IssueIdentifier: "ENG-1102",
			Title:           "prep order test",
		},
		PlatformURL: srv.URL,
		WorkerID:    "worker-1",
		AuthToken:   "tok",
		ResolvedProfile: ResolvedProfile{
			Provider: agent.ProviderStub,
		},
	}

	_, _ = r.Run(context.Background(), qw)

	obs.mu.Lock()
	defer obs.mu.Unlock()
	if len(obs.begins) != 1 || obs.begins[0] != sessionshim.WorkspacePrepPhaseClone {
		t.Fatalf("begins = %v, want [%s]", obs.begins, sessionshim.WorkspacePrepPhaseClone)
	}
	if obs.totalBytes == 0 {
		t.Fatalf("totalBytes = 0, want real clone progress bytes observed")
	}
	if obs.completed != 1 {
		t.Fatalf("completed = %d, want 1", obs.completed)
	}
	completeIdx, spawnIdx := -1, -1
	for i, ev := range obs.orderEvents {
		if ev == "complete" && completeIdx < 0 {
			completeIdx = i
		}
		if ev == "spawn" && spawnIdx < 0 {
			spawnIdx = i
		}
	}
	if completeIdx < 0 || spawnIdx < 0 || completeIdx >= spawnIdx {
		t.Fatalf("orderEvents = %v, want complete strictly before spawn", obs.orderEvents)
	}
}

func TestShellExecerReportsRealOutputBytesOnly(t *testing.T) {
	t.Parallel()

	var (
		mu         sync.Mutex
		totalBytes int
	)
	execer := shellExecer{
		onProgress: func(bytesDelta int) {
			mu.Lock()
			totalBytes += bytesDelta
			mu.Unlock()
		},
	}

	code, err := execer.Exec(context.Background(), t.TempDir(), "echo '+ export NPM_TOKEN=npm_EXAMPLE_SECRET_12345'", nil)
	if err != nil || code != 0 {
		t.Fatalf("Exec = (%d, %v), want (0, nil)", code, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if totalBytes == 0 {
		t.Fatalf("progress bytes = 0, want >0")
	}
}

func TestRunnerSetupProgressNeverLeaksSecretCommandOutput(t *testing.T) {
	const (
		npmSecretLine    = "+ export NPM_TOKEN=npm_EXAMPLE_SECRET_12345"
		bearerSecretLine = "Authorization: Bearer ghp_EXAMPLE_SECRET_67890"
	)

	// Install a fake `go` binary on PATH that emits a secret-bearing line during
	// `go mod download` so depsInstallExecer exercises the real production path.
	binDir := t.TempDir()
	fakeGo := filepath.Join(binDir, "go")
	script := "#!/bin/sh\necho '" + bearerSecretLine + "' >&2\nexit 0\n"
	if err := os.WriteFile(fakeGo, []byte(script), 0o700); err != nil { //nolint:gosec // test helper binary
		t.Fatalf("write fake go: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	obs := &recordingPrepObserver{}
	srv := mockPlatformServer(t)
	t.Cleanup(srv.Close)
	reg := NewRegistry()
	baseStub, err := stub.New()
	if err != nil {
		t.Fatalf("stub.New: %v", err)
	}
	if err := reg.Register(&prepOrderProvider{
		HarnessProvider: baseStub.(agent.HarnessProvider),
		observer:        obs,
	}); err != nil {
		t.Fatalf("reg.Register: %v", err)
	}

	wtDir := t.TempDir()
	wt, err := worktree.NewManager(worktree.Options{
		ParentDir: wtDir,
		CommandRunner: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "clone" {
				dst := args[len(args)-1]
				if mkErr := os.MkdirAll(filepath.Join(dst, ".git"), 0o750); mkErr != nil {
					return nil, mkErr
				}
				// Drop a go.mod so step 2b-bis runs `go mod download`.
				if wErr := os.WriteFile(filepath.Join(dst, "go.mod"), []byte("module example.com/test\n\ngo 1.26\n"), 0o600); wErr != nil {
					return nil, wErr
				}
				return []byte("Receiving objects: 100% (10/10), done.\n"), nil
			}
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	poster, err := result.NewPoster(result.Options{
		PlatformURL: srv.URL,
		WorkerID:    "worker-1",
		AuthToken:   "tok",
		HTTPClient:  srv.Client(),
		BaseDelay:   1,
	})
	if err != nil {
		t.Fatalf("NewPoster: %v", err)
	}

	r, err := New(Options{
		Registry:              reg,
		WorktreeManager:       wt,
		Poster:                poster,
		HTTPClient:            srv.Client(),
		SkipBackstop:          true,
		SkipSteering:          true,
		SkipPostSession:       true,
		WorkspacePrepObserver: obs,
		KitComposer: func(_ string, target kit.CompositionTarget, _ []kit.Selection) (*kit.ToolchainDemand, error) {
			return &kit.ToolchainDemand{
				OS:               target.OS,
				Kits:             []string{"test-kit"},
				ToolchainInstall: []string{"echo '" + npmSecretLine + "'"},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}

	qw := QueuedWork{
		QueuedWork: prompt.QueuedWork{
			SessionID:       "sess-prep-secret-guard",
			Repository:      "https://example.com/org/repo.git",
			IssueIdentifier: "ENG-1103",
			Title:           "setup secret hygiene",
		},
		PlatformURL: srv.URL,
		WorkerID:    "worker-1",
		AuthToken:   "tok",
		ResolvedProfile: ResolvedProfile{
			Provider: agent.ProviderStub,
		},
	}

	_, _ = r.Run(context.Background(), qw)

	obs.mu.Lock()
	defer obs.mu.Unlock()
	if obs.totalBytes == 0 {
		t.Fatalf("totalBytes = 0, want real bytes observed from setup/deps commands")
	}
	sawToolchainLabel := false
	sawDepsLabel := false
	for _, d := range obs.details {
		for _, forbidden := range []string{"NPM_TOKEN", "npm_EXAMPLE_SECRET_12345", "Bearer", "ghp_EXAMPLE_SECRET_67890", "Authorization"} {
			if strings.Contains(d, forbidden) {
				t.Fatalf("WorkspacePrepObserver detail leaked raw setup output %q (matched %q)", d, forbidden)
			}
		}
		if d == "installing toolchain" {
			sawToolchainLabel = true
		}
		if d == "installing repository dependencies" {
			sawDepsLabel = true
		}
	}
	if !sawToolchainLabel {
		t.Fatalf("did not observe fixed 'installing toolchain' label in details=%v", obs.details)
	}
	if !sawDepsLabel {
		t.Fatalf("did not observe fixed 'installing repository dependencies' label in details=%v", obs.details)
	}
}
