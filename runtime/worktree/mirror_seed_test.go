package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/RenseiAI/donmai/runtime/repokeeper"
)

type stubMirrorProvider struct {
	dir      string
	ok       bool
	acquired atomic.Int32
	released atomic.Int32
	active   atomic.Int32
}

func (p *stubMirrorProvider) Acquire(_ context.Context, _, _ string) (MirrorLease, bool) {
	if !p.ok {
		return MirrorLease{}, false
	}
	p.acquired.Add(1)
	p.active.Add(1)
	var once sync.Once
	return MirrorLease{
		Dir: p.dir,
		Release: func() {
			once.Do(func() {
				p.released.Add(1)
				p.active.Add(-1)
			})
		},
	}, true
}

// TestSingleRepoCloneMirrorArguments exercises BOTH single-repository clone
// paths (provisionLayoutOnce via Provision, and provisionOnce directly) in a
// table:
//   - with a ready mirror -> --reference <mirrorDir> --dissociate, lease released (B-3, B-5)
//   - with no mirror provider / ok=false -> no --reference, no --dissociate (B-4)
//   - reference clone failure (e.g. missing mirror mid-clone) -> degrades to plain clone, lease released
//   - total clone failure -> returns error and still releases lease (B-5)
func TestSingleRepoCloneMirrorArguments(t *testing.T) {
	t.Parallel()

	const mirrorDir = "/var/tmp/keeper-mirror.git"

	tests := []struct {
		name               string
		pathKind           string // "provisionLayoutOnce" or "provisionOnce"
		mirrorOK           bool
		withProvider       bool
		failRefClone       bool
		failAllClones      bool
		wantErr            bool
		wantFirstHasRef    bool
		wantFallbackPlain  bool
		wantAcquiredLeases int32
	}{
		{
			name:               "provisionLayoutOnce with ready mirror uses reference and dissociate",
			pathKind:           "provisionLayoutOnce",
			withProvider:       true,
			mirrorOK:           true,
			wantFirstHasRef:    true,
			wantAcquiredLeases: 1,
		},
		{
			name:               "provisionLayoutOnce with Acquire ok=false runs plain clone",
			pathKind:           "provisionLayoutOnce",
			withProvider:       true,
			mirrorOK:           false,
			wantFirstHasRef:    false,
			wantAcquiredLeases: 0,
		},
		{
			name:               "provisionLayoutOnce without provider runs plain clone",
			pathKind:           "provisionLayoutOnce",
			withProvider:       false,
			wantFirstHasRef:    false,
			wantAcquiredLeases: 0,
		},
		{
			name:               "provisionLayoutOnce degrades to plain clone when reference clone fails",
			pathKind:           "provisionLayoutOnce",
			withProvider:       true,
			mirrorOK:           true,
			failRefClone:       true,
			wantFirstHasRef:    true,
			wantFallbackPlain:  true,
			wantAcquiredLeases: 1,
		},
		{
			name:               "provisionLayoutOnce releases lease on clone failure",
			pathKind:           "provisionLayoutOnce",
			withProvider:       true,
			mirrorOK:           true,
			failAllClones:      true,
			wantErr:            true,
			wantFirstHasRef:    true,
			wantFallbackPlain:  true,
			wantAcquiredLeases: 1,
		},
		{
			name:               "provisionOnce with ready mirror uses reference and dissociate",
			pathKind:           "provisionOnce",
			withProvider:       true,
			mirrorOK:           true,
			wantFirstHasRef:    true,
			wantAcquiredLeases: 1,
		},
		{
			name:               "provisionOnce with Acquire ok=false runs plain clone",
			pathKind:           "provisionOnce",
			withProvider:       true,
			mirrorOK:           false,
			wantFirstHasRef:    false,
			wantAcquiredLeases: 0,
		},
		{
			name:               "provisionOnce without provider runs plain clone",
			pathKind:           "provisionOnce",
			withProvider:       false,
			wantFirstHasRef:    false,
			wantAcquiredLeases: 0,
		},
		{
			name:               "provisionOnce degrades to plain clone when reference clone fails",
			pathKind:           "provisionOnce",
			withProvider:       true,
			mirrorOK:           true,
			failRefClone:       true,
			wantFirstHasRef:    true,
			wantFallbackPlain:  true,
			wantAcquiredLeases: 1,
		},
		{
			name:               "provisionOnce releases lease on clone failure",
			pathKind:           "provisionOnce",
			withProvider:       true,
			mirrorOK:           true,
			failAllClones:      true,
			wantErr:            true,
			wantFirstHasRef:    true,
			wantFallbackPlain:  true,
			wantAcquiredLeases: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var mu sync.Mutex
			var clones [][]string
			var leaseActiveDuringClone bool

			provider := &stubMirrorProvider{dir: mirrorDir, ok: tc.mirrorOK}
			runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name != "git" || len(args) == 0 || args[0] != "clone" {
					return nil, nil
				}
				mu.Lock()
				clones = append(clones, append([]string(nil), args...))
				if provider.active.Load() > 0 {
					leaseActiveDuringClone = true
				}
				mu.Unlock()

				hasRef := slices.Contains(args, "--reference")
				if tc.failAllClones {
					return []byte("fatal: remote hung up unexpectedly"), errors.New("exit status 128")
				}
				if tc.failRefClone && hasRef {
					return []byte("fatal: reference repository '/var/tmp/keeper-mirror.git' is not a local repository"), errors.New("exit status 128")
				}
				dst := args[len(args)-1]
				if err := os.MkdirAll(filepath.Join(dst, ".git"), 0o750); err != nil {
					return nil, err
				}
				return nil, nil
			}

			opts := Options{
				ParentDir:     t.TempDir(),
				CommandRunner: runner,
				RetryDelay:    1,
			}
			if tc.withProvider {
				opts.MirrorProvider = provider
			}
			mgr, err := NewManager(opts)
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}

			spec := ProvisionSpec{
				SessionID: "sess-mirror-test",
				RepoURL:   "https://example.test/org/repo.git",
				Strategy:  StrategyClone,
			}
			var runErr error
			switch tc.pathKind {
			case "provisionLayoutOnce":
				_, runErr = mgr.Provision(context.Background(), spec)
			case "provisionOnce":
				dst := filepath.Join(t.TempDir(), "checkout")
				runErr = mgr.provisionOnce(context.Background(), dst, spec)
			default:
				t.Fatalf("unknown pathKind %q", tc.pathKind)
			}

			if tc.wantErr && runErr == nil {
				t.Fatal("expected error, got nil")
			}
			if !tc.wantErr && runErr != nil {
				t.Fatalf("unexpected error: %v", runErr)
			}

			mu.Lock()
			gotClones := append([][]string(nil), clones...)
			wasActive := leaseActiveDuringClone
			mu.Unlock()

			if len(gotClones) == 0 {
				t.Fatal("no git clone invocation recorded")
			}
			first := gotClones[0]
			firstHasRef := slices.Contains(first, "--reference")
			firstHasDissociate := slices.Contains(first, "--dissociate")
			if firstHasRef != tc.wantFirstHasRef {
				t.Fatalf("first clone args = %v; has --reference = %v, want %v", first, firstHasRef, tc.wantFirstHasRef)
			}
			if tc.wantFirstHasRef {
				if !firstHasDissociate {
					t.Fatalf("first clone args = %v; missing mandatory --dissociate", first)
				}
				refIdx := slices.Index(first, "--reference")
				if refIdx < 0 || refIdx+1 >= len(first) || first[refIdx+1] != mirrorDir {
					t.Fatalf("first clone args = %v; want --reference %q", first, mirrorDir)
				}
				if !wasActive {
					t.Fatal("mirror lease was not held during git clone")
				}
			} else if firstHasDissociate {
				t.Fatalf("plain clone args = %v; unexpected --dissociate", first)
			}

			if tc.wantFallbackPlain {
				foundPlain := false
				for _, invocation := range gotClones[1:] {
					if !slices.Contains(invocation, "--reference") && !slices.Contains(invocation, "--dissociate") {
						foundPlain = true
						break
					}
				}
				if !foundPlain {
					t.Fatalf("expected a plain-clone fallback after reference failure, got clones: %v", gotClones)
				}
			}

			if tc.withProvider {
				// Provision retries on error (MaxSpawnRetries), so failAllClones on
				// provisionLayoutOnce acquires+releases on each attempt, always
				// returning active count to 0.
				if tc.wantAcquiredLeases == 0 && provider.acquired.Load() != 0 {
					t.Fatalf("acquired = %d, want 0", provider.acquired.Load())
				}
				if tc.wantAcquiredLeases > 0 && provider.acquired.Load() < tc.wantAcquiredLeases {
					t.Fatalf("acquired = %d, want at least %d", provider.acquired.Load(), tc.wantAcquiredLeases)
				}
				if got := provider.active.Load(); got != 0 {
					t.Fatalf("active leases after provisioning = %d, want 0", got)
				}
				if provider.released.Load() != provider.acquired.Load() {
					t.Fatalf("released = %d != acquired = %d", provider.released.Load(), provider.acquired.Load())
				}
			}
		})
	}
}

// TestSingleRepoMirrorCloneHasNoAlternates verifies B-3, B-5, and B-6 against
// real git and a real repokeeper.Store bare mirror:
//   - cloning with --reference <mirrorDir> --dissociate succeeds
//   - the resulting worktree has NO objects/info/alternates pointing at the mirror
//   - the lease is released after Provision
//   - removing the mirror afterwards leaves the worktree completely valid (git fsck).
func TestSingleRepoMirrorCloneHasNoAlternates(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git")
		cmd.Args = append(cmd.Args, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.test",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.test",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// Build a real source repository.
	srcRepo := t.TempDir()
	runGit(srcRepo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(srcRepo, "hello.txt"), []byte("hello mirror\n"), 0o600); err != nil {
		t.Fatalf("write source file: %v", err)
	}
	runGit(srcRepo, "add", "hello.txt")
	runGit(srcRepo, "commit", "-q", "-m", "initial commit")

	// Build a real bare mirror via repokeeper.Store on the same filesystem.
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	wtParent := filepath.Join(root, "worktrees")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtParent, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := repokeeper.New(stateDir, wtParent, nil)
	if err != nil {
		t.Fatalf("repokeeper.New: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var mirrorDir string
	var leased, released atomic.Int32
	provider := mirrorProviderFunc(func(ctx context.Context, _, remote string) (MirrorLease, bool) {
		lease, leaseErr := store.Ensure(ctx, remote, "host")
		if leaseErr != nil {
			return MirrorLease{}, false
		}
		leased.Add(1)
		mirrorDir = lease.Dir()
		var once sync.Once
		return MirrorLease{
			Dir: lease.Dir(),
			Release: func() {
				once.Do(func() {
					released.Add(1)
					lease.Release()
				})
			},
		}, true
	})

	mgr, err := NewManager(Options{
		ParentDir:      wtParent,
		MirrorProvider: provider,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	wtPath, err := mgr.Provision(context.Background(), ProvisionSpec{
		SessionID: "sess-real-mirror",
		RepoURL:   srcRepo,
		Strategy:  StrategyClone,
	})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if leased.Load() != 1 || released.Load() != 1 {
		t.Fatalf("lease counts: leased=%d released=%d, want 1/1", leased.Load(), released.Load())
	}

	// B-6: objects/info/alternates must not exist or point at the mirror.
	altPath := filepath.Join(wtPath, ".git", "objects", "info", "alternates")
	if data, statErr := os.ReadFile(altPath); statErr == nil {
		if strings.Contains(string(data), mirrorDir) || strings.TrimSpace(string(data)) != "" {
			t.Fatalf("alternates file %s still references mirror: %q", altPath, string(data))
		}
	} else if !os.IsNotExist(statErr) {
		t.Fatalf("read alternates: %v", statErr)
	}

	// Remove the mirror completely and verify the dissociated clone is
	// self-contained and passes git fsck.
	if err := os.RemoveAll(mirrorDir); err != nil {
		t.Fatalf("remove mirror dir: %v", err)
	}
	runGit(wtPath, "fsck", "--full")
	got, err := os.ReadFile(filepath.Join(wtPath, "hello.txt"))
	if err != nil || string(got) != "hello mirror\n" {
		t.Fatalf("cloned file = %q (err=%v), want %q", string(got), err, "hello mirror\n")
	}
}

type mirrorProviderFunc func(ctx context.Context, sessionID, remote string) (MirrorLease, bool)

func (f mirrorProviderFunc) Acquire(ctx context.Context, sessionID, remote string) (MirrorLease, bool) {
	return f(ctx, sessionID, remote)
}
