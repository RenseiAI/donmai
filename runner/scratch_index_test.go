package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const scratchTrackedFiles = 40

// longAgo is a file time that no index written by the test can share.
var longAgo = time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

func setFileTime(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// scratchCheckout is a failed session's clone with many tracked files that
// carry work of the session: one changed, one new, one deleted file. Git runs
// every file it reads through a clean filter, which writes the file's name to
// the returned log; delay is a shell command the filter runs first.
func scratchCheckout(t *testing.T, delay string) (bare, wt, readLog string, res *Result) {
	t.Helper()
	bare, wt, res = checkpointCheckout(t)
	res.FailureMode = FailureBudgetExceeded
	readLog = filepath.Join(t.TempDir(), "read")
	for i := range scratchTrackedFiles {
		path := fmt.Sprintf("tree/f%02d.txt", i)
		writeFile(t, wt, path, fmt.Sprintf("content %d\n", i))
		setFileTime(t, filepath.Join(wt, path), longAgo)
	}
	writeFile(t, wt, ".gitattributes", "tree/* filter=count\n")
	gitRun(t, wt, "add", "-A")
	gitRun(t, wt, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-qm", "tree")
	gitRun(t, wt, "push", "-q", "origin", "HEAD")
	res.rescueTargets[0].base = gitRun(t, wt, "rev-parse", "HEAD")
	gitRun(t, wt, "config", "filter.count.clean", fmt.Sprintf("echo %%f >> '%s'; %s cat", readLog, delay))

	writeFile(t, wt, "tree/f00.txt", "changed by the session\n")
	writeFile(t, wt, "tree/new.txt", "new in the session\n")
	if err := os.Remove(filepath.Join(wt, "tree/f01.txt")); err != nil {
		t.Fatal(err)
	}
	return bare, wt, readLog, res
}

// TestFailedSession_StagingReadsOnlyTheChangedFiles: saving a failed session's
// work must not read the whole checkout. On a busy disk that took longer than
// the checkpoint may take, and the work never left the host.
func TestFailedSession_StagingReadsOnlyTheChangedFiles(t *testing.T) {
	t.Parallel()
	requireFewReads := func(t *testing.T, readLog string) {
		t.Helper()
		raw, err := os.ReadFile(readLog) //nolint:gosec // G304: test-owned path.
		if err != nil {
			t.Fatal(err)
		}
		read := strings.Fields(string(raw))
		slices.Sort(read)
		if got, want := slices.Compact(read), []string{"tree/f00.txt", "tree/new.txt"}; !slices.Equal(got, want) {
			t.Errorf("git read %d files: %v; want only %v", len(got), got, want)
		}
	}
	t.Run("checkpoint on the remote", func(t *testing.T) {
		t.Parallel()
		bare, _, readLog, res := scratchCheckout(t, "")
		qw := QueuedWork{QueuedWork: queuedWorkBase("WIP-READS")}
		(&Runner{logger: noopLogger()}).checkpointFailedSession(qw, res)
		if res.WIPRef == nil {
			t.Fatalf("no checkpoint; warnings: %v", res.PostSessionWarnings)
		}
		if got := gitRun(t, bare, "show", res.WIPRef.Ref+":tree/f00.txt"); got != "changed by the session" {
			t.Errorf("tree/f00.txt on the remote = %q", got)
		}
		requireFewReads(t, readLog)
	})
	t.Run("rescue patch", func(t *testing.T) {
		t.Parallel()
		_, _, readLog, res := scratchCheckout(t, "")
		dir := t.TempDir()
		archive, err := (&Runner{logger: noopLogger(), now: time.Now}).rescueCheckout("WIP-READS",
			func() (string, error) { return dir, nil }, res.rescueTargets[0])
		if err != nil {
			t.Fatal(err)
		}
		if archive == (rescueArchive{}) {
			t.Fatal("no archive")
		}
		requireFewReads(t, readLog)
	})
}

// TestCheckpointFailedSession_NamesTheLimitThatRanOut: a checkpoint that could
// not be saved in time says so, and says which limit it was.
func TestCheckpointFailedSession_NamesTheLimitThatRanOut(t *testing.T) {
	setDuration(t, &checkpointSaveTimeout, 3*time.Second)
	_, _, _, res := scratchCheckout(t, "sleep 20;")
	qw := QueuedWork{QueuedWork: queuedWorkBase("WIP-SLOW")}
	(&Runner{logger: noopLogger()}).checkpointFailedSession(qw, res)
	if res.WIPRef != nil || len(res.PostSessionWarnings) != 1 {
		t.Fatalf("WIPRef=%v warnings=%v; want one warning", res.WIPRef, res.PostSessionWarnings)
	}
	if want := "saving the working state did not finish within its limit of 3s"; !strings.Contains(res.PostSessionWarnings[0], want) {
		t.Fatalf("warning = %q; want %q", res.PostSessionWarnings[0], want)
	}
}

// TestCheckpointDirtyWorktree_SavesTheSameStateAsAFreshIndex: whatever is in
// the checkout's own index, the saved tree is the one that staging every file
// anew gives, and the checkout's index is left as it was.
func TestCheckpointDirtyWorktree_SavesTheSameStateAsAFreshIndex(t *testing.T) {
	t.Parallel()
	commitAs := []string{"-c", "user.name=test", "-c", "user.email=test@example.com"}
	for _, tc := range []struct {
		name    string
		arrange func(t *testing.T, wt, index string)
	}{
		{"plain changes", func(*testing.T, string, string) {}},
		{"changes the session has staged", func(t *testing.T, wt, _ string) {
			gitRun(t, wt, "add", "-A")
			writeFile(t, wt, "tree/new.txt", "changed again after staging\n")
		}},
		{"a staged file that is gone again", func(t *testing.T, wt, _ string) {
			gitRun(t, wt, "add", "-A")
			if err := os.Remove(filepath.Join(wt, "tree/new.txt")); err != nil {
				t.Fatal(err)
			}
		}},
		{"a file staged only as intended", func(t *testing.T, wt, _ string) {
			gitRun(t, wt, "add", "-N", "tree/new.txt")
		}},
		{"a changed file marked assume-unchanged", func(t *testing.T, wt, _ string) {
			gitRun(t, wt, "update-index", "--assume-unchanged", "tree/f00.txt")
		}},
		{"a changed file marked skip-worktree", func(t *testing.T, wt, _ string) {
			gitRun(t, wt, "update-index", "--skip-worktree", "tree/f00.txt")
		}},
		{"an unfinished merge", func(t *testing.T, wt, _ string) {
			gitRun(t, wt, "checkout", "-q", "--", "tree")
			for _, side := range []string{"left", "right"} {
				gitRun(t, wt, "checkout", "-q", "-B", side, "origin/HEAD")
				writeFile(t, wt, "tree/f02.txt", side+"\n")
				gitRun(t, wt, append(commitAs, "commit", "-qam", side)...)
			}
			if out, err := runGit(t.Context(), wt, gitIdentity{Name: "test", Email: "test@example.com"}, "merge", "left"); err == nil {
				t.Fatalf("the merge did not conflict: %s", out)
			}
		}},
		{"a change in the moment the index was written", func(t *testing.T, wt, index string) {
			// Same size and same times: only the time of the index tells git
			// that it must read the file.
			gitRun(t, wt, "config", "core.trustctime", "false")
			gitRun(t, wt, "add", "-A")
			gitRun(t, wt, append(commitAs, "commit", "-qm", "before")...)
			path := filepath.Join(wt, "tree/f03.txt")
			before := readFile(t, path)
			writeFile(t, wt, "tree/f03.txt", strings.ToUpper(before))
			setFileTime(t, path, longAgo)
			setFileTime(t, index, longAgo)
		}},
		{"no index", func(t *testing.T, _, index string) {
			if err := os.Remove(index); err != nil {
				t.Fatal(err)
			}
		}},
		{"a damaged index", func(t *testing.T, _, index string) {
			if err := os.WriteFile(index, []byte("not an index"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, wt, _, res := scratchCheckout(t, "")
			index := filepath.Join(wt, ".git", "index")
			tc.arrange(t, wt, index)
			head := gitRun(t, wt, "rev-parse", "HEAD")
			indexBefore, _ := os.ReadFile(index) //nolint:gosec // G304: test-owned path; may be missing.

			// The reference: every file read anew into an index made from nothing.
			fresh := []string{"GIT_INDEX_FILE=" + filepath.Join(t.TempDir(), "fresh")}
			var want string
			for _, args := range [][]string{{"read-tree", "HEAD"}, {"add", "-A"}, {"write-tree"}} {
				out, err := gitStdout(t.Context(), wt, fresh, args...)
				if err != nil {
					t.Fatal(err)
				}
				want = strings.TrimSpace(out)
			}

			sha, warnings, skipped, err := checkpointDirtyWorktree(t.Context(), res.rescueTargets[0], head,
				QueuedWork{QueuedWork: queuedWorkBase("WIP-SAME")})
			if err != nil || skipped || sha == "" {
				t.Fatalf("checkpoint = %q, skipped %v, warnings %v, error %v", sha, skipped, warnings, err)
			}
			if got := gitRun(t, wt, "rev-parse", sha+"^{tree}"); got != want {
				t.Errorf("the checkpoint differs from the working state:\n%s", gitRun(t, wt, "diff", "--stat", want, got))
			}
			if indexAfter, _ := os.ReadFile(index); string(indexAfter) != string(indexBefore) { //nolint:gosec // G304: as above.
				t.Error("the checkout's own index was changed")
			}
		})
	}
}
