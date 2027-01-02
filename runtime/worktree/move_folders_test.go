//go:build darwin || linux

package worktree

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A folder that is held open keeps its inode after somebody deleted it, so no
// later folder is taken for it. Without that, many file systems of Linux give the
// inode to another folder. Others (macOS, tmpfs) never do, and prove nothing.
func TestHeldFoldersKeepInode(t *testing.T) {
	for _, held := range []bool{false, true} {
		parent := t.TempDir()
		root := filepath.Join(parent, "root")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		old, err := os.Lstat(root)
		if err != nil {
			t.Fatal(err)
		}
		folders := &HeldFolders{}
		t.Cleanup(folders.Close)
		if held {
			if err := folders.hold(root, nil); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Remove(root); err != nil {
			t.Fatal(err)
		}
		// The last new folder takes the place of the deleted one.
		again := false
		for i := 0; i < 2000 && !again; i++ {
			_ = os.Rename(root, filepath.Join(parent, strconv.Itoa(i)))
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			now, err := os.Lstat(root)
			if err != nil {
				t.Fatal(err)
			}
			again = os.SameFile(old, now)
		}
		if !held {
			if !again {
				t.Skip("this file system does not use an inode again")
			}
			continue
		}
		if err := folders.Check(); err == nil || !strings.Contains(err.Error(), "was replaced") {
			t.Errorf("check = %v for another folder, same inode %v", err, again)
		}
	}
}

// watch relies on the file system: a rename updates the change time of the
// renamed folder. This runs on every platform in CI.
func TestHeldFoldersWatch(t *testing.T) {
	away := func(path string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			t.Helper()
			for _, move := range [][2]string{{path, "../away"}, {"../away", path}} {
				if err := os.Rename(filepath.Join(root, move[0]), filepath.Join(root, move[1])); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	rename := func(from, to string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			t.Helper()
			if err := os.Rename(filepath.Join(root, from), filepath.Join(root, to)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name string
		want string // "" nothing, "touched", or the text of a replaced folder
		act  func(*testing.T, string)
	}{
		{"nothing", "", func(*testing.T, string) {}},
		{"read, and written further down", "", func(t *testing.T, root string) {
			t.Helper()
			if _, err := os.ReadDir(filepath.Join(root, "group", "deep", "app")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "group", "deep", "app", ".git", "objects", "new"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"repository away and back", "touched", away("group/deep/app")},
		{"Git directory away and back", "touched", away("group/deep/app/.git")},
		{"parent away and back", "touched", away("group/deep")},
		{"Git directory of a linked checkout away and back", "touched", away("store/metadata")},
		{"Git directory behind a link away and back", "touched", away("store/behind")},
		{"root away and back", "touched", away(".")},
		{"gone", `repository "group/deep/app" is gone`, rename("group", "other")},
		{"replaced", `repository "linked" was replaced`, func(t *testing.T, root string) {
			t.Helper()
			rename("linked", "old")(t, root)
			if err := os.Mkdir(filepath.Join(root, "linked"), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "root")
			for _, dir := range []string{"group/deep/app/.git/objects", "linked", "store/metadata", "symlinked", "store/behind"} {
				if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(root, "linked", ".git"), []byte("gitdir: ../store/metadata\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../store/behind", filepath.Join(root, "symlinked", ".git")); err != nil {
				t.Fatal(err)
			}
			repos, _, err := discoverWorkareaRepos(t.Context(), root)
			if err != nil || len(repos) != 3 {
				t.Fatalf("found %d repositories, %v", len(repos), err)
			}
			folders := &HeldFolders{}
			defer folders.Close()
			if err := folders.hold(root, repos); err != nil {
				t.Fatal(err)
			}
			check, err := folders.watch()
			if err != nil {
				t.Fatal(err)
			}
			// Older Linux kernels take file times from a tick of up to 10 ms.
			time.Sleep(20 * time.Millisecond)
			tc.act(t, root)
			err = check()
			switch tc.want {
			case "":
				if err != nil {
					t.Error(err)
				}
			case "touched":
				if !errors.Is(err, ErrMoveFolderTouched) {
					t.Errorf("check = %v, want only changed times", err)
				}
			default:
				if err == nil || errors.Is(err, ErrMoveFolderTouched) || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("check = %v, want %q", err, tc.want)
				}
			}
		})
	}
}
