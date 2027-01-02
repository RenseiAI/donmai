package worktree

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// ErrMoveFolderTouched means that the folders are the same, but something was
// created, deleted or renamed in one of them while the capture read. Another
// capture can succeed.
var ErrMoveFolderTouched = errors.New("folder changed while it was read")

// MoveFolderError names the repository that is not the one the first capture
// read. An empty RepoPath is the work folder.
type MoveFolderError struct {
	RepoPath string
	Problem  string
}

func (e *MoveFolderError) Error() string {
	if e.RepoPath == "" {
		return "work folder " + e.Problem
	}
	return fmt.Sprintf("repository %q %s", e.RepoPath, e.Problem)
}

// HeldFolders are the work folder and the repositories that the first capture
// of a move found: each checkout and its real Git directory. The capture opens
// them before it reads the first file, and they stay open until the move ends,
// so that no other folder can get the same inode. Before the first capture the
// list is empty.
type HeldFolders struct {
	root string
	held []heldFolder
}

type heldFolder struct {
	repo, path string
	dir        *os.Root
}

func (f *HeldFolders) hold(root string, repos []discoveredWorkareaRepo) error {
	f.Close()
	f.root = root
	add := func(repo, path string) error {
		dir, err := moveDirectory(path)
		if err != nil {
			return fmt.Errorf("open %q: %w", path, err)
		}
		opened, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		f.held = append(f.held, heldFolder{repo, path, opened})
		return nil
	}
	if err := add("", root); err != nil {
		return err
	}
	for _, repo := range repos {
		if err := errors.Join(add(repo.relPath, repo.absPath), add(repo.relPath, filepath.Join(repo.absPath, ".git"))); err != nil {
			return err
		}
	}
	// A folder replaced since the search is not the one that was found.
	return f.Check()
}

// Close releases the folders and empties the list.
func (f *HeldFolders) Close() {
	for _, h := range f.held {
		_ = h.dir.Close()
	}
	f.root, f.held = "", nil
}

// Check fails when a path no longer names the folder that is held.
func (f *HeldFolders) Check() error {
	for _, h := range f.held {
		want, err := h.dir.Stat(".")
		if err != nil {
			return err
		}
		what := ""
		stat := os.Lstat
		if filepath.Base(h.path) == ".git" {
			what, stat = fmt.Sprintf("(Git directory %s) ", h.path), os.Stat
		}
		dir, err := moveDirectory(h.path)
		var got os.FileInfo
		if err == nil {
			got, err = stat(dir)
		}
		switch {
		case errors.Is(err, os.ErrNotExist):
			return &MoveFolderError{h.repo, what + "is gone, removed or moved away"}
		case err != nil:
			return &MoveFolderError{h.repo, what + "is unavailable: " + err.Error()}
		case !os.SameFile(want, got):
			return &MoveFolderError{h.repo, what + "was replaced"}
		}
	}
	return nil
}

// moveFolderState adds the change time. A rename updates it, and no process
// can set it back.
type moveFolderState struct {
	device, inode uint64
	changed       unix.Timespec
}

// watch returns a check that also fails when a folder was replaced and the
// original is back at its path. Renaming a folder does not touch those inside
// it, so every folder from the work folder down is compared. The parents of the
// work folder are not, nor is the main repository of a linked worktree outside
// it: that a rename of them is undone stays unnoticed. An entry created or
// deleted directly in one of the compared folders counts as well.
func (f *HeldFolders) watch() (func() error, error) {
	read := func() (map[string]moveFolderState, error) {
		states := map[string]moveFolderState{}
		add := func(path string) error {
			var st unix.Stat_t
			if err := unix.Lstat(path, &st); err != nil {
				return fmt.Errorf("folder unavailable %q: %w", path, err)
			}
			states[path] = moveFolderState{uint64(st.Dev), st.Ino, st.Ctim} //nolint:gosec,unconvert // the type of Dev differs by platform
			return nil
		}
		for _, h := range f.held {
			dir, err := moveDirectory(h.path)
			if err != nil {
				return nil, err
			}
			// A link and the folder behind it can both be replaced.
			if dir, err = filepath.EvalSymlinks(dir); err != nil {
				return nil, fmt.Errorf("folder unavailable %q: %w", h.path, err)
			}
			if err := add(dir); err != nil {
				return nil, err
			}
			for path := h.path; ; path = filepath.Dir(path) {
				if err := add(path); err != nil {
					return nil, err
				}
				if path == f.root {
					break
				}
			}
		}
		return states, nil
	}
	before, err := read()
	// Check says which repository it is, so its error goes first.
	if checked := f.Check(); checked != nil {
		return nil, checked
	}
	if err != nil {
		return nil, err
	}
	return func() error {
		if err := f.Check(); err != nil {
			return err
		}
		after, err := read()
		if err != nil {
			return err
		}
		for path, want := range before {
			if after[path] != want {
				return fmt.Errorf("%w: %q", ErrMoveFolderTouched, path)
			}
		}
		return nil
	}, nil
}

// moveDirectory follows the gitfile of a linked worktree to its Git directory.
func moveDirectory(path string) (string, error) {
	if filepath.Base(path) != ".git" {
		return path, nil
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return path, err
	}
	if !info.Mode().IsRegular() || info.Size() > 8192 {
		return "", fmt.Errorf("invalid gitfile %q", path)
	}
	f, err := os.OpenInRoot(filepath.Dir(path), ".git")
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil {
		return "", err
	}
	dir, ok := strings.CutPrefix(strings.TrimRight(string(b), "\r\n"), "gitdir: ")
	if !ok || dir == "" || len(b) > 8192 {
		return "", fmt.Errorf("invalid gitfile %q", path)
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(filepath.Dir(path), dir)
	}
	return dir, nil
}

// sameMoveRepos compares two searches by path.
func sameMoveRepos(before, after []string) error {
	for _, path := range before {
		if !slices.Contains(after, path) {
			return &MoveFolderError{path, "is gone, removed or moved away"}
		}
	}
	for _, path := range after {
		if !slices.Contains(before, path) {
			return &MoveFolderError{path, "is new: it was created after the first checkpoint or while the files were read, and no checkpoint holds it"}
		}
	}
	return nil
}

func discoveredRepoPaths(repos []discoveredWorkareaRepo) []string {
	paths := make([]string, len(repos))
	for i, repo := range repos {
		paths[i] = repo.relPath
	}
	return paths
}

// KeptMoveCheckpoint is a reference that the move leaves on the remote because
// nothing else may hold this state of the files. Nobody removes it
// automatically.
type KeptMoveCheckpoint struct {
	MoveID    string `json:"moveId"`
	RepoPath  string `json:"repoPath"`
	Remote    string `json:"remote"`
	RemoteURL string `json:"remoteUrl,omitempty"`
	Ref       string `json:"ref"`
	SHA       string `json:"sha"`
	Reason    string `json:"reason"`
}

func (k KeptMoveCheckpoint) String() string {
	return fmt.Sprintf("repository %q: %s at %s (%s); when it is no longer needed: %s", k.RepoPath, k.SHA, k.Ref, k.Reason, k.removeCommand())
}

// removeCommand names the address that the move pushed to, because a remote can
// have another one for pushes. It removes only this commit, never a later one.
func (k KeptMoveCheckpoint) removeCommand() string {
	address := "'" + strings.ReplaceAll(cmp.Or(k.RemoteURL, k.Remote), "'", `'\''`) + "'"
	return fmt.Sprintf("git push --force-with-lease=%s:%s %s --delete %s", k.Ref, k.SHA, address, k.Ref)
}

func keepMoveCheckpoint(moveID string, repo MoveCheckpointRepo, reason string) KeptMoveCheckpoint {
	return KeptMoveCheckpoint{MoveID: moveID, RepoPath: repo.RepoPath, Remote: repo.Remote, RemoteURL: repo.RemoteURL, Ref: repo.CheckpointRef, SHA: repo.CheckpointSHA, Reason: reason}
}

// Keep names every reference of this publication instead of deleting it.
func (r *MoveCheckpointResult) Keep(reason string) []KeptMoveCheckpoint {
	kept := make([]KeptMoveCheckpoint, 0, len(r.Repos))
	for _, repo := range r.Repos {
		why := reason
		if repo.pushFailed {
			why += ", but its push failed or was not confirmed, so it may be missing"
		}
		alternate := repo.AlternateCheckpointRef
		if alternate != "" {
			why += ", at this reference or at " + alternate
		}
		kept = append(kept, keepMoveCheckpoint(r.MoveID, repo, why))
		if alternate != "" {
			other := repo
			other.CheckpointRef = alternate
			kept = append(kept, keepMoveCheckpoint(r.MoveID, other, reason+", at this reference or at "+repo.CheckpointRef))
		}
	}
	return kept
}
