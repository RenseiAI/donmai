package worktree

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

func moveSource(t *testing.T) (string, string) {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "repo.git")
	runTestGit(t, "", "init", "--bare", bare)
	repo := t.TempDir()
	runTestGit(t, "", "clone", bare, repo)
	runTestGit(t, repo, "checkout", "-b", "topic")
	runTestGit(t, repo, "commit", "--allow-empty", "-m", "base")
	return repo, bare
}

func TestMoveURLUserInfo(t *testing.T) {
	repo, bare := moveSource(t)
	const user = "fixture-user"
	remote := (&url.URL{Scheme: "file", User: url.User(user), Path: bare}).String()
	check := func(t *testing.T, err, want error) {
		t.Helper()
		var typed *MoveCheckpointError
		if !errors.Is(err, want) || !errors.As(err, &typed) || typed.Op != "resolve-auth" || strings.Contains(fmt.Sprintf("%v %s", err, typed.Remote), user) {
			t.Fatal("expected a typed refusal without URL user info")
		}
	}
	t.Run("create", func(t *testing.T) {
		runTestGit(t, repo, "remote", "set-url", "origin", remote)
		result, err := CreateMoveCheckpoint(t.Context(), repo, "create", CreateMoveCheckpointOptions{})
		if result != nil || runTestGit(t, bare, "for-each-ref", MoveCheckpointRefPrefix) != "" {
			t.Fatal("published checkpoint with URL user info")
		}
		check(t, err, ErrMoveCheckpointPushFailed)
	})
	runTestGit(t, repo, "remote", "set-url", "origin", bare)
	if _, err := CreateMoveCheckpoint(t.Context(), repo, "restore", CreateMoveCheckpointOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Run("restore", func(t *testing.T) {
		dir := t.TempDir()
		_, err := MaterializeFromMoveCheckpoint(t.Context(), MaterializeMoveCheckpointSpec{TargetDir: dir, RemoteURL: remote, MoveID: "restore"})
		if _, statErr := os.Lstat(filepath.Join(dir, ".git", "config")); !os.IsNotExist(statErr) {
			t.Fatal("installed remote with URL user info")
		}
		check(t, err, ErrMoveCheckpointMaterializeFailed)
	})
	t.Run("failed_push", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests.Add(1); w.WriteHeader(http.StatusForbidden) }))
		defer server.Close()
		runTestGit(t, repo, "remote", "set-url", "origin", strings.Replace(server.URL, "//", "//"+user+"@", 1)+"/repo.git")
		_, err := CreateMoveCheckpoint(t.Context(), repo, "fail", CreateMoveCheckpointOptions{})
		if requests.Load() != 0 {
			t.Error("push reached remote before refusal")
		}
		check(t, err, ErrMoveCheckpointPushFailed)
	})
	t.Run("delete", func(t *testing.T) {
		check(t, DeleteMoveCheckpoint(t.Context(), remote, "restore"), ErrMoveCheckpointDeleteFailed)
	})
	for _, scheme := range []string{"ssh", "http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			u := url.URL{Scheme: scheme, Host: "127.0.0.1", Path: "/repo"}
			for _, login := range []*url.Userinfo{url.User(user), url.UserPassword(user, user)} {
				if _, password := login.Password(); scheme == "ssh" && !password {
					continue
				}
				u.User = login
				fail := func(context.Context, string) (string, bool, error) {
					t.Fatal("user info reached auth callback")
					return "", false, nil
				}
				runTestGit(t, repo, "remote", "set-url", "origin", u.String())
				result, err := CreateMoveCheckpoint(t.Context(), repo, "reject", CreateMoveCheckpointOptions{GitAuth: fail})
				check(t, err, ErrMoveCheckpointPushFailed)
				dir := t.TempDir()
				restored, err := MaterializeFromMoveCheckpoint(t.Context(), MaterializeMoveCheckpointSpec{TargetDir: dir, RemoteURL: u.String(), MoveID: "restore", GitAuth: fail})
				check(t, err, ErrMoveCheckpointMaterializeFailed)
				if _, err := os.Lstat(filepath.Join(dir, ".git")); !os.IsNotExist(err) || result != nil || restored != nil {
					t.Fatal("refused URL produced a checkout or receipt")
				}
				check(t, DeleteMoveCheckpointWithOptions(t.Context(), u.String(), "restore", DeleteMoveCheckpointOptions{GitAuth: fail}), ErrMoveCheckpointDeleteFailed)
			}
		})
	}
}

func TestMoveUnsupportedScheme(t *testing.T) {
	repo, bare := moveSource(t)
	runTestGit(t, repo, "remote", "set-url", "origin", "unsupported://"+bare)
	_, err := CreateMoveCheckpoint(t.Context(), repo, "scheme", CreateMoveCheckpointOptions{GitAuth: func(context.Context, string) (string, bool, error) {
		t.Fatal("unsupported remote reached auth")
		return "", false, nil
	}})
	var typed *MoveCheckpointError
	if !errors.Is(err, ErrMoveCheckpointPushFailed) || !errors.As(err, &typed) || typed.Op != "remote-url" || typed.Detail != "unsupported remote URL scheme" {
		t.Fatal("missing unsupported scheme refusal")
	}
}

func TestMoveRetryAfterReplayFailure(t *testing.T) {
	repo, bare := moveSource(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repo, "add", "link")
	runTestGit(t, repo, "commit", "-m", "link")
	runTestGit(t, repo, "commit", "--allow-empty", "-m", moveCheckpointTrailerIntent+" !")
	runTestGit(t, repo, "push", "origin", "HEAD:"+MoveCheckpointRefPrefix+"bad")
	checkpoint, err := CreateMoveCheckpoint(t.Context(), repo, "good", CreateMoveCheckpointOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"replay", "install", "read_only", "missing_parent"} {
		t.Run(phase, func(t *testing.T) {
			root := t.TempDir()
			first := filepath.Join(root, "nested", "first")
			if phase != "missing_parent" {
				if err := os.MkdirAll(first, 0o710); err != nil {
					t.Fatal(err)
				}
			}
			if phase == "read_only" {
				if err := syscall.Chmod(first, 0o550); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := os.Lstat(first)
			second := filepath.Join(root, "second")
			sentinel := filepath.Join(root, "keep")
			if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			pair := *checkpoint
			pair.Repos = append(pair.Repos[:1:1], checkpoint.Repos[0])
			pair.Repos[0].RepoPath = "nested/first"
			pair.Repos[1].RepoPath = "second"
			op := "install"
			if phase == "replay" {
				op = "restore-intent"
				pair.Repos[1].CheckpointSHA = ""
				pair.Repos[1].BaseCommitSHA = ""
				pair.Repos[1].CheckpointRef = MoveCheckpointRefPrefix + "bad"
			} else if err := os.Symlink(sentinel, second); err != nil {
				t.Fatal(err)
			}
			_, err := MaterializeWorkareaFromMoveCheckpoint(t.Context(), root, &pair)
			var typed *MoveCheckpointError
			if !errors.As(err, &typed) || typed.Op != op {
				t.Fatalf("wanted %s, got %v", op, err)
			}
			if before == nil {
				if _, err := os.Lstat(filepath.Dir(first)); !os.IsNotExist(err) {
					t.Error("created parent left behind")
				}
			} else {
				after, err := os.Lstat(first)
				if err != nil || after.Mode() != before.Mode() || phase == "replay" && !os.SameFile(before, after) {
					t.Error("first directory changed")
				}
				if entries, err := os.ReadDir(first); err != nil || len(entries) != 0 {
					t.Error("first checkout left behind")
				}
			}
			if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep" {
				t.Fatal("unrelated file changed")
			}
			if phase != "replay" {
				if link, err := os.Readlink(second); err != nil || link != sentinel {
					t.Fatal("symlink changed")
				}
				if err := os.Remove(second); err != nil {
					t.Fatal(err)
				}
			}
			if phase == "read_only" {
				// Some systems refuse to rename over a read-only directory.
				if err := syscall.Chmod(first, 0o710); err != nil {
					t.Fatal(err)
				}
			}
			pair.Repos[1] = checkpoint.Repos[0]
			pair.Repos[1].RepoPath = "second"
			if results, err := MaterializeWorkareaFromMoveCheckpoint(t.Context(), root, &pair); err != nil || len(results) != 2 {
				t.Errorf("retry failed: %v", err)
			}
		})
	}
	t.Run("linked_parent", func(t *testing.T) {
		target, outside := t.TempDir(), t.TempDir()
		if err := os.Symlink(outside, filepath.Join(target, "link")); err != nil {
			t.Fatal(err)
		}
		checkpoint.Repos[0].RepoPath = "link/nested"
		if _, err := MaterializeWorkareaFromMoveCheckpoint(t.Context(), target, checkpoint); !errors.Is(err, ErrMoveCheckpointMaterializeFailed) {
			t.Error("linked parent accepted")
		}
		if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
			t.Error("restore escaped target")
		}
	})
	for _, target := range []string{t.TempDir(), filepath.Join(t.TempDir(), "new")} {
		before, statErr := os.Lstat(target)
		spec := MaterializeMoveCheckpointSpec{TargetDir: target, RemoteURL: bare, WorkBranch: "topic", MoveID: "bad"}
		_, err := MaterializeFromMoveCheckpoint(t.Context(), spec)
		var typed *MoveCheckpointError
		if !errors.As(err, &typed) || typed.Op != "restore-intent" {
			t.Fatalf("wanted late failure, got %v", err)
		}
		entries, readErr := os.ReadDir(target)
		if len(entries) != 0 || os.IsNotExist(readErr) != os.IsNotExist(statErr) {
			t.Error("failed replay changed destination")
		}
		if before != nil {
			if after, err := os.Lstat(target); err != nil || !os.SameFile(before, after) {
				t.Error("existing directory replaced on failure")
			}
		}
		spec.MoveID = "good"
		if _, err := MaterializeFromMoveCheckpoint(t.Context(), spec); err != nil {
			t.Errorf("retry failed: %v", err)
		}
		allowed := os.FileMode(0o750)
		if before != nil {
			allowed = before.Mode().Perm()
		}
		if info, err := os.Stat(target); err != nil || info.Mode().Perm()&^allowed != 0 {
			t.Error("restore broadened access")
		}
	}
}

func TestMoveSSHLogin(t *testing.T) {
	repo, bare := moveSource(t)
	// Keep Git's SSH argument construction, but serve both packs locally.
	bin := t.TempDir()
	for name, script := range map[string]string{
		"git": `#!/bin/sh
export GIT_SSH_COMMAND="'$(dirname "$0")/ssh'"
exec /usr/bin/git "$@"
`,
		"ssh": `#!/bin/sh
while [ "$#" -gt 2 ]; do shift; done
[ "$1" = git@127.0.0.1 ] || exit 1
case "$2" in
  "git-upload-pack '/repo'"|"git-upload-pack 'repo'") exec git-upload-pack "$(dirname "$0")/remote" ;;
  "git-receive-pack '/repo'"|"git-receive-pack 'repo'") exec git-receive-pack "$(dirname "$0")/remote" ;;
  *) exit 1 ;;
esac
`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Chmod(filepath.Join(bin, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(bare, filepath.Join(bin, "remote")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for name, remote := range map[string]string{"scp": "git@127.0.0.1:repo", "ssh": "ssh://git@127.0.0.1/repo"} {
		t.Run(name, func(t *testing.T) {
			runTestGit(t, repo, "remote", "set-url", "origin", remote)
			cp, err := CreateMoveCheckpoint(t.Context(), repo, name, CreateMoveCheckpointOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if cp.Repos[0].RemoteURL != remote {
				t.Fatal("receipt lost SSH login")
			}
			dir := t.TempDir()
			if _, err := MaterializeWorkareaFromMoveCheckpoint(t.Context(), dir, cp); err != nil {
				t.Fatal(err)
			}
			if runTestGit(t, dir, "config", "remote.origin.url") != remote+"\n" {
				t.Fatal("checkout lost SSH login")
			}
			if err := DeleteMoveCheckpoint(t.Context(), remote, name); err != nil {
				t.Fatal(err)
			}
			if runTestGit(t, bare, "for-each-ref", MoveCheckpointRefPrefix+name) != "" {
				t.Fatal("checkpoint retained")
			}
		})
	}
}

func TestMoveRollbackPreservesReplacement(t *testing.T) {
	root := t.TempDir()
	staged := filepath.Join(root, "stage")
	target := filepath.Join(root, "target")
	if err := os.Mkdir(staged, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var installed []moveEntry
	if err := installMoveCheckout(t.Context(), root, staged, target, &installed, true); err != nil {
		t.Fatal(err)
	}
	added := filepath.Join(target, "added")
	if err := os.WriteFile(added, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(target, "file")
	if err := os.Rename(added, replacement); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(replacement, added); err != nil {
		t.Fatal(err)
	}
	if err := rollbackMoveEntries(t.Context(), root, installed); err == nil {
		t.Error("expected incomplete rollback")
	}
	if data, err := os.ReadFile(replacement); err != nil || string(data) != "keep" {
		t.Error("replacement removed")
	}
	if link, err := os.Readlink(added); err != nil || link != replacement {
		t.Error("new link removed")
	}
}
