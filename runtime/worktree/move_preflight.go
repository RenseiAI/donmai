package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

var movePullHead = regexp.MustCompile(`^refs/pull/[0-9]+/head$`)

type moveRepository struct {
	dir    string
	config []string
}

func (r moveRepository) git(ctx context.Context, args ...string) (string, error) {
	cmd := withGitConfig(r.config, "-C", r.dir)
	out, err := runMoveGit(ctx, "", "", []string{"GIT_NO_LAZY_FETCH=1"}, nil, append(cmd, args...)...)
	if err != nil {
		return "", fmt.Errorf("cannot inspect %s, check repository permissions and Git state: %w", args[0], err)
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// Never let a tracked path below a replacement link refer to its target.
func movePathInfo(root, path string) (os.FileInfo, error) {
	dir := root
	for part := range strings.SplitSeq(filepath.Dir(path), string(filepath.Separator)) {
		if part == "." {
			continue
		}
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, syscall.ENOTDIR
		}
	}
	return os.Lstat(filepath.Join(root, path))
}

func checkMoveSurroundings(ctx context.Context, root string) error {
	for dir := filepath.Dir(root); ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			r := moveRepository{root, moveCheckpointHardenedConfig()}
			paths, err := r.git(ctx, "ls-files", "-z", "--", ".")
			if err != nil {
				return err
			}
			if paths != "" {
				return errors.New("inside a larger repository, move its top folder instead")
			}
			return nil
		} else if !os.IsNotExist(err) {
			return err
		}
		if filepath.Dir(dir) == dir {
			return nil
		}
	}
}

func (r moveRepository) checkHistory(ctx context.Context) error {
	top, err := r.git(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return errors.New("cannot locate Git's top folder, repair the checkout")
	}
	resolved, err := filepath.EvalSymlinks(top)
	if err != nil || resolved != r.dir {
		return errors.New("the Git top folder is not this folder, repair the checkout or core.worktree")
	}
	markers := []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_LOG", "rebase-merge", "rebase-apply", "sequencer"}
	ops := []string{"merge", "cherry-pick", "revert", "bisect", "rebase", "rebase or am", "sequencer operation"}
	args := []string{"rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir"}
	for _, m := range markers {
		args = append(args, "--git-path", m)
	}
	out, err := r.git(ctx, args...)
	paths := strings.Split(out, "\n")
	if err != nil || len(paths) != len(markers)+2 {
		return errors.New("cannot inspect Git operations, check the checkout")
	}
	for i, p := range paths[2:] {
		if _, err := os.Lstat(p); err == nil {
			return fmt.Errorf("unfinished operation %s, finish or abort the %s", markers[i], ops[i])
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("cannot inspect %s, check permissions", markers[i])
		}
	}
	for _, dir := range paths[:2] {
		if err := checkGitDirectory(ctx, dir); err != nil {
			return err
		}
	}
	head, err := r.git(ctx, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || !branchTipSHA(head) {
		return errors.New("no supported HEAD commit, commit work in a SHA-1 repository before moving")
	}
	refs, err := r.git(ctx, "for-each-ref", "--format=%(refname)")
	if err != nil {
		return err
	}
	stash := false
	for ref := range strings.SplitSeq(refs, "\n") {
		switch {
		case ref == "refs/stash":
			stash = true
		case movePullHead.MatchString(ref):
			// The runner fetches the pull request head into the clone.
		case strings.HasPrefix(ref, "refs/heads/"), strings.HasPrefix(ref, "refs/remotes/"), strings.HasPrefix(ref, "refs/tags/"), strings.HasPrefix(ref, "refs/donmai/"):
		default:
			return fmt.Errorf("unsupported Git reference %q", ref)
		}
	}
	if stash {
		block := paths[0] == paths[1]
		if !block {
			branch, err := r.git(ctx, "rev-parse", "--abbrev-ref", "HEAD")
			if err != nil {
				return err
			}
			subjects, err := r.git(ctx, "log", "-g", "--format=%gs", "refs/stash")
			if err != nil {
				return err
			}
			for line := range strings.SplitSeq(subjects, "\n") {
				if strings.HasPrefix(line, "WIP on "+branch+":") || strings.HasPrefix(line, "On "+branch+":") {
					block = true
					break
				}
			}
		}
		if block {
			return errors.New("apply or drop the stash before moving")
		}
	}
	// Branches are shared across worktrees, HEAD reflogs are not. A tip
	// reachable from HEAD or a remote also carries all its ancestors.
	local, err := r.git(ctx, "rev-list", "--branches", "--not", "HEAD", "--remotes", "--glob=refs/pull/*")
	if err != nil {
		return err
	}
	if local != "" {
		tips, err := r.git(ctx, "for-each-ref", "--format=%(objectname) %(refname:strip=2)", "refs/heads/")
		if err != nil {
			return err
		}
		unpublished := make(map[string]bool)
		for sha := range strings.SplitSeq(local, "\n") {
			unpublished[sha] = true
		}
		var branches []string
		for tip := range strings.SplitSeq(tips, "\n") {
			sha, name, _ := strings.Cut(tip, " ")
			if unpublished[sha] {
				branches = append(branches, name)
			}
		}
		return fmt.Errorf("push local branches before moving: %q", branches)
	}

	// Keep the checkout-specific check for commits retained only by tags.
	if _, err := r.git(ctx, "reflog", "exists", "HEAD"); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil
		}
		return err
	}
	log, err := r.git(ctx, "log", "-g", "--format=%H", "HEAD")
	if err != nil || log == "" {
		return err
	}
	tags, err := r.git(ctx, "rev-list", "--tags", "--not", "HEAD", "--remotes", "--glob=refs/pull/*")
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for sha := range strings.SplitSeq(log, "\n") {
		seen[sha] = true
	}
	for sha := range strings.SplitSeq(tags, "\n") {
		if seen[sha] {
			return errors.New("commit made here is only on a local tag, push it before moving")
		}
	}
	return nil
}

func (r moveRepository) checkFiles(ctx context.Context) ([]string, error) {
	index, err := r.git(ctx, "ls-files", "-v", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var sparse []string
	var tracked strings.Builder
	for entry := range strings.SplitSeq(index, "\x00") {
		if entry == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		meta, path, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 || !filepath.IsLocal(path) || fields[3] != "0" {
			return nil, errors.New("invalid or unmerged index, resolve conflicts before moving")
		}
		info, err := movePathInfo(r.dir, path)
		switch {
		case fields[0] == "S" && os.IsNotExist(err):
			sparse = append(sparse, path)
		case fields[0] != "H":
			return nil, fmt.Errorf("index flag %q on %q, clear assume-unchanged or skip-worktree before moving", fields[0], path)
		}
		if fields[1] == "160000" {
			if err != nil || !info.IsDir() {
				return nil, fmt.Errorf("submodule %q missing or replaced, restore its empty folder", path)
			}
			entries, err := os.ReadDir(filepath.Join(r.dir, path))
			if err != nil {
				return nil, err
			}
			if len(entries) != 0 {
				return nil, fmt.Errorf("populated submodule %q, move it separately", path)
			}
			continue
		}
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return nil, errors.New("unreadable tracked path, check folder permissions")
		}
		if info.Mode().IsRegular() {
			tracked.WriteString(path)
			tracked.WriteByte(0)
		}
		if !info.IsDir() && !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			return nil, fmt.Errorf("tracked path %q is special, restore a regular file or remove it", path)
		}
	}
	// Status can trust cached timestamps for a smudged file. We cannot
	// prove its clean representation without running a repository driver.
	if tracked.Len() != 0 {
		args := withGitConfig(r.config, "-C", r.dir, "check-attr", "--cached", "-z", "--stdin", "filter")
		out, err := runMoveGit(ctx, "", "", nil, []byte(tracked.String()), args...)
		if err != nil {
			return nil, fmt.Errorf("inspect indexed filters: %w", err)
		}
		for records := string(out); records != ""; {
			path, rest, ok := strings.Cut(records, "\x00filter\x00")
			value, tail, end := strings.Cut(rest, "\x00")
			if !ok || !end {
				return nil, errors.New("invalid Git filter attributes")
			}
			if value != "unspecified" && value != "unset" {
				return nil, fmt.Errorf("cannot verify indexed filter %q on %q", value, path)
			}
			records = tail
		}
	}
	return sparse, nil
}

func checkGitDirectory(ctx context.Context, dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		switch name {
		case "commit-coauthor":
			// The successor installs its own session attribution.
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() {
				continue
			}
		case "HEAD", "config", "config.worktree", "description", "hooks", "info", "objects", "refs", "logs", "packed-refs", "index",
			"COMMIT_EDITMSG", "ORIG_HEAD", "FETCH_HEAD", "AUTO_MERGE", "branches", "shallow", "gc.log", "gc.pid", "worktrees", "modules",
			"commondir", "gitdir", "lfs", "rr-cache", "fsmonitor--daemon", "fsmonitor--daemon.ipc":
			continue
		}
		if strings.HasSuffix(name, ".lock") {
			return fmt.Errorf("%q: a Git command is running or was interrupted", name)
		}
		if !strings.HasPrefix(name, "sharedindex.") {
			return fmt.Errorf("unsupported Git state %q", name)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "info", "grafts")); err == nil {
		return errors.New("unsupported Git state info/grafts")
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}
