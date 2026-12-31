package codesurvival

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/internal/gitexec"
	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
)

// gitRunner abstracts `git` invocation so tests can substitute a fixture
// without spawning child processes. repoPath is the cwd; args are passed to git
// verbatim.
type gitRunner interface {
	run(ctx context.Context, repoPath string, args ...string) (string, error)
}

// execGitRunner is the production gitRunner: exec.CommandContext("git", …) with
// CombinedOutput, matching runner.runGit's behaviour.
type execGitRunner struct{}

var errGitInterrupted = errors.New("codesurvival: git_interrupted")

func (execGitRunner) run(ctx context.Context, repoPath string, args ...string) (string, error) {
	// A URL-specific header outranks the unscoped reset in HardenedEnv.
	if len(args) >= 2 && args[0] == "clone" {
		if key, ok := gitexec.ExtraHeaderConfigKey(args[1]); ok {
			args = append([]string{"-c", key + "="}, args...)
		}
	}
	//nolint:gosec // G204: name is the hard-coded "git" binary; args are
	// constructed from validated batch-work fields at the call sites below.
	cmd := exec.CommandContext(ctx, "git", args...)
	isolateGit(cmd)
	cmd.WaitDelay = time.Second
	cmd.Dir = repoPath
	cmd.Env = gitexec.HardenedEnv(runtimeenv.FilterRunnerOnly(cmd.Environ()), true, gitexec.Auth{})
	// Git reads inherited -c parameters after the helper and header resets.
	cmd.Env = slices.DeleteFunc(cmd.Env, func(entry string) bool {
		return strings.HasPrefix(entry, "GIT_CONFIG_PARAMETERS=")
	})
	cmd.Env = append(cmd.Env, "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	// Only a normal Git exit can provide evidence about history or files.
	var exit *exec.ExitError
	if repoPath != "" && err != nil && (!errors.As(err, &exit) || !exit.Exited()) {
		return "", errGitInterrupted
	}
	return strings.TrimRight(string(out), " \n\t"), err
}

// scanPrSurvivalResult is the accumulated survival counts for one merged PR.
type scanPrSurvivalResult struct {
	linesTotalAtMerge int
	linesSurviving    int
	status            ScanStatus
	filesScanned      []string
	filesMissing      []string
	// survivingByFile maps a (repo-relative) file path to the set of HEAD line
	// numbers still attributed to the merge SHA. RW4 reachability consumes this
	// to map each surviving line onto a symbol; it is empty in the survival-only
	// fast path when no per-line capture is requested. Keyed by the file's path
	// at HEAD (the path `git blame HEAD -- <file>` was run against).
	survivingByFile map[string][]int
	// errorMessage is set when diff-tree itself failed (status will be empty).
	errorMessage string
	// diffTreeFailed is true when the initial diff-tree call errored — the
	// caller maps this to skipped/shallow_history.
	diffTreeFailed bool
	interrupted    bool
}

// scanPrSurvival drives `git diff-tree` + `git blame --line-porcelain` for one
// merged PR and yields the survival counts using the injected git runner.
//
//  1. `git diff-tree --no-commit-id --name-only -r --diff-filter=AM <mergeSha>`
//     lists the files the merge added/modified.
//  2. For each file, `git blame -l --line-porcelain <mergeSha> -- <file>` counts
//     lines authored at merge.
//  3. For the same file at HEAD, count lines still attributed to the merge SHA —
//     that's "surviving". A missing file at HEAD trips status=partial.
func scanPrSurvival(ctx context.Context, runner gitRunner, repoPath, mergeSha string) scanPrSurvivalResult {
	res := scanPrSurvivalResult{survivingByFile: map[string][]int{}}

	stdout, err := runner.run(ctx, repoPath,
		"diff-tree", "--no-commit-id", "--name-only", "-r", "--diff-filter=AM", mergeSha)
	if errors.Is(err, errGitInterrupted) {
		res.interrupted = true
		return res
	}
	if err != nil {
		res.diffTreeFailed = true
		res.errorMessage = err.Error()
		return res
	}

	var files []string
	for _, s := range strings.Split(stdout, "\n") {
		if t := strings.TrimSpace(s); t != "" {
			files = append(files, t)
		}
	}

	sawAnyFailure := false

	for _, file := range files {
		res.filesScanned = append(res.filesScanned, file)

		// Lines authored at merge: blame the merge SHA itself.
		blameAtMerge, mErr := runner.run(ctx, repoPath,
			"blame", "-l", "--line-porcelain", mergeSha, "--", file)
		if errors.Is(mErr, errGitInterrupted) {
			res.interrupted = true
			return res
		}
		if mErr != nil {
			// File may have moved/been deleted, or the merge SHA can't see it.
			// Skip — don't count toward total since we can't bound it.
			sawAnyFailure = true
			continue
		}
		atMergeLines := countLinesByCommit(blameAtMerge, mergeSha)
		if atMergeLines == 0 {
			// No lines attributable to this merge in this file. Skip to keep the
			// rate honest.
			continue
		}
		res.linesTotalAtMerge += atMergeLines

		// Lines surviving at HEAD: blame HEAD; count lines still attributed to
		// the merge SHA. A missing file at HEAD errors → 0 surviving + partial.
		blameAtHead, hErr := runner.run(ctx, repoPath,
			"blame", "-l", "--line-porcelain", "HEAD", "--", file)
		if errors.Is(hErr, errGitInterrupted) {
			res.interrupted = true
			return res
		}
		if hErr != nil {
			res.filesMissing = append(res.filesMissing, file)
			sawAnyFailure = true
			continue
		}
		survivingLines := survivingLinesByCommit(blameAtHead, mergeSha)
		res.linesSurviving += len(survivingLines)
		if len(survivingLines) > 0 {
			res.survivingByFile[file] = survivingLines
		}
	}

	switch {
	case len(files) == 0:
		// diff-tree returned nothing — benign for empty PRs.
		res.status = StatusOK
	case sawAnyFailure:
		res.status = StatusPartial
	default:
		res.status = StatusOK
	}
	return res
}
