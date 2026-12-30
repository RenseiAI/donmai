package runner

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// seedScratchIndex fills index, a throw-away index file, with HEAD, so that
// the working state can be staged without touching the checkout's own index.
// git runs one git command on the checkout with GIT_INDEX_FILE=index.
//
// The scratch index starts as a copy of the checkout's own one. That is what
// makes the `git add -A` after it cheap: an index also records the size and
// the times of every file at its last check, and git reads only the files that
// differ from the record. An index that `git read-tree` makes from nothing has
// no such records, so git reads and hashes every tracked file. In a checkout
// with many files on a busy disk that alone takes minutes.
func seedScratchIndex(index string, git func(args ...string) (string, error)) error {
	if copyCheckoutIndex(index, git) {
		return nil
	}
	if err := os.Remove(index); err != nil && !os.IsNotExist(err) {
		return err
	}
	_, err := git("read-tree", "HEAD")
	return err
}

// copyCheckoutIndex seeds index from the checkout's own index and reports
// whether the result can stand in for a fresh one.
func copyCheckoutIndex(index string, git func(args ...string) (string, error)) bool {
	gitDir, err := git("rev-parse", "--absolute-git-dir")
	if err != nil {
		return false
	}
	if err := copyWithTimes(filepath.Join(strings.TrimRight(gitDir, "\r\n"), "index"), index); err != nil {
		return false
	}
	// --reset drops what the session staged and unfinished merges, and keeps
	// the records of the entries that are as in HEAD. fsmonitor off: git must
	// compare the files itself, not trust marks another process set.
	if _, err := git("-c", "core.fsmonitor=false", "read-tree", "--reset", "HEAD"); err != nil {
		return false
	}
	// "H" is an ordinary entry. The others (assume-unchanged, skip-worktree)
	// make git ignore changes of the file, which would drop work silently.
	entries, err := git("ls-files", "-v", "-z")
	if err != nil {
		return false
	}
	for _, entry := range strings.Split(entries, "\x00") {
		if entry != "" && !strings.HasPrefix(entry, "H ") {
			return false
		}
	}
	return true
}

// copyWithTimes copies src to dst with its modification time. Git compares the
// time of an index with those of its entries: a file changed in the same
// moment the index was written is read again. A newer time on the copy would
// make git take such a file for unchanged.
func copyWithTimes(src, dst string) error {
	in, err := os.Open(src) //nolint:gosec // G304: the checkout's own index.
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // G304: a path in our own temporary directory.
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return fmt.Errorf("copy index: %w", err)
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}
