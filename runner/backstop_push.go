package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// The backstop's own push runs in two steps:
//
//  1. `git push --dry-run`: git reads the remote, asks the credential helper
//     and runs the repository's pre-push hook exactly as for a real push, but
//     sends nothing.
//  2. `git push --no-verify` of the commit the hook has just accepted.
//
// A single push cannot do this. Git asks the credential helper once, before
// the hook, and keeps that answer for the upload after it. A token that
// expires while the hook runs is refused with HTTP 401 although a newer one
// is already on disk. As its own command, the upload asks the helper after
// the hook. The two steps also keep the time of a slow hook (type checks,
// tests) out of the time the upload may take, so each limit names what ran
// out.

// Limits of the backstop. Each is applied with withLimit, so that a test can
// prove it without waiting for it.
const (
	// backstopStepTimeout bounds the local git work before the commit, the
	// checks between the commit and the push, and the pull request calls
	// after it, each separately.
	backstopStepTimeout = 90 * time.Second
	// backstopHookTimeout bounds each step that runs the repository's hooks:
	// the backstop's commit, and step 1. Hooks that take 20 minutes on a busy
	// host are known; a hook that hangs must still end.
	backstopHookTimeout = 30 * time.Minute
	// backstopUploadTimeout bounds step 2, which runs no hook.
	backstopUploadTimeout = 5 * time.Minute
)

// Waits of the backstop. Variables so that a test can shorten them.
var (
	// backstopAuthRetryDelay is the pause before the one repeat of a refused
	// push, so that a replacement token can be published and accepted.
	backstopAuthRetryDelay = 10 * time.Second
	// backstopWaitDelay bounds the wait for output pipes that a process the
	// hook left behind keeps open after git has ended.
	backstopWaitDelay = 5 * time.Second
)

// errBackstopStopped ends a running backstop when the session loses its right
// to publish.
var errBackstopStopped = errors.New("the session was stopped")

// pushAuthRefusedRE matches git's own lines for credentials the remote refused:
// the first when it reads the remote (before the hook), the second when it
// uploads. Anchored, so that the output of a hook does not match by chance.
var pushAuthRefusedRE = regexp.MustCompile(`(?m)^(fatal: Authentication failed for |error: RPC failed; HTTP 401\b)`)

// backstopContext returns the context of one backstop run. It is detached from
// ctx, because the work is published also when the session ran out of time.
// But a pre-push hook can run for many minutes, so a session that is cancelled
// or loses its ownership in that time stops the backstop: it may no longer
// push. A cancellation counts also after the session's time is over.
func backstopContext(ctx context.Context, lostOwnership <-chan struct{}) (context.Context, context.CancelFunc) {
	backstopCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	ctx = callerContext(ctx)
	done := ctx.Done()
	if ctx.Err() != nil {
		done = nil // already over when the backstop starts: publish anyway
	}
	go func() {
		for {
			select {
			case <-backstopCtx.Done():
				return
			case <-lostOwnership:
				cancel(errBackstopStopped)
				return
			case <-done:
				if errors.Is(ctx.Err(), context.Canceled) {
					cancel(errBackstopStopped)
					return
				}
				done = nil // the session's time is over, its right to push is not
			}
		}
	}()
	return backstopCtx, func() { cancel(nil) }
}

type callerContextKey struct{}

// withCallerContext makes ctx available to callerContext below a context that
// adds the session's time limit. Once that limit has passed, the derived
// context can no longer tell that ctx was cancelled.
func withCallerContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, callerContextKey{}, ctx)
}

// callerContext returns the context the session was started with, without the
// session's own time limit.
func callerContext(ctx context.Context) context.Context {
	if caller, ok := ctx.Value(callerContextKey{}).(context.Context); ok {
		return caller
	}
	return ctx
}

type ownershipCheckKey struct{}

// ownershipCheckTimeout bounds the question whether the session still holds
// its claim. A refusal must last this long to count: as long as the three
// failed heartbeats that end a session otherwise.
const ownershipCheckTimeout = 90 * time.Second

// withOwnershipCheck gives a backstop the check that publishHead makes right
// before the upload.
func withOwnershipCheck(ctx context.Context, check func(context.Context) error) context.Context {
	return context.WithValue(ctx, ownershipCheckKey{}, check)
}

// confirmOwnership returns an error when the session may no longer push.
func confirmOwnership(ctx context.Context) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	check, ok := ctx.Value(ownershipCheckKey{}).(func(context.Context) error)
	if !ok {
		return nil
	}
	checkCtx, cancel := withLimit(ctx, ownershipCheckTimeout)
	defer cancel()
	return check(checkCtx)
}

// publishHead pushes the checkout's HEAD to branch on origin and to no other
// ref, never forced. See the comment at the top of this file. Both steps name
// the same commit, so what is uploaded is what the hook has checked, also when
// something moves HEAD meanwhile. --no-follow-tags: with push.followTags set,
// the upload would also send tags that the hook has not seen.
func publishHead(ctx context.Context, worktreePath string, id gitIdentity, branch string) error {
	shaCtx, cancel := withLimit(ctx, backstopStepTimeout)
	defer cancel()
	head, err := captureHeadSHA(shaCtx, worktreePath)
	if err != nil {
		return err
	}
	refspec := head + ":refs/heads/" + branch
	if err := runGitStep(ctx, worktreePath, id, "the check before the push, which runs the repository's pre-push hook,",
		backstopHookTimeout, "push", "--dry-run", "--no-follow-tags", "origin", refspec); err != nil {
		return err
	}
	if err := confirmOwnership(ctx); err != nil {
		return fmt.Errorf("the upload was not started: %w", err)
	}
	return runGitStep(ctx, worktreePath, id, "the upload (the pre-push hook had passed)",
		backstopUploadTimeout, "push", "--no-verify", "--no-follow-tags", "origin", refspec)
}

// runGitStep runs one git command under its own limit. When the remote refuses
// the credentials of a push, it runs the push once more, within the same
// limit: the new git process asks the credential helper again.
func runGitStep(ctx context.Context, worktreePath string, id gitIdentity, step string, limit time.Duration, args ...string) error {
	stepCtx, cancel := withLimit(ctx, limit)
	defer cancel()
	out, err := runGitGroup(stepCtx, worktreePath, id, args...)
	if err != nil && args[0] == "push" && stepCtx.Err() == nil && pushAuthRefusedRE.MatchString(out) {
		select {
		case <-stepCtx.Done():
		case <-time.After(backstopAuthRetryDelay):
			out, err = runGitGroup(stepCtx, worktreePath, id, args...)
		}
	}
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		err = fmt.Errorf("%s was ended: %w", step, context.Cause(ctx))
	case stepCtx.Err() != nil:
		err = fmt.Errorf("%s did not finish within its limit of %s", step, limit)
	default:
		err = fmt.Errorf("%s failed: %w", step, err)
	}
	// Hook output is repository-controlled and can be long.
	if tail := boundedFailureTail(out); tail != "" {
		err = fmt.Errorf("%w\noutput: %s", err, tail)
	}
	return err
}

// runGitGroup runs git in its own process group, so that the end of ctx
// also ends the hook and everything it started, not only git.
func runGitGroup(ctx context.Context, worktreePath string, id gitIdentity, args ...string) (string, error) {
	cmd := gitCommand(ctx, worktreePath, id, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = backstopWaitDelay
	out, err := cmd.CombinedOutput()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // git succeeded; a process the hook left behind held its output open
	}
	return strings.TrimRight(string(out), " \n\t"), err
}

// backstopReason returns the backstop's own account of what went wrong, as a
// further line of the session's error, or "".
func backstopReason(res *Result) string {
	if res.BackstopReport == nil || res.BackstopReport.Diagnostics == "" {
		return ""
	}
	return "\n" + res.BackstopReport.Diagnostics
}

// noteSavedWork tells the reader of a failed session's result where the work
// is that never reached the remote.
func noteSavedWork(res *Result, note string) {
	if res.Status == "completed" {
		return
	}
	// Both fields: the runner-side one was copied to the wire one before the
	// teardown began.
	res.PostSessionWarnings = append(res.PostSessionWarnings, note)
	res.Result.PostSessionWarnings = append(res.Result.PostSessionWarnings, note)
	if res.FailureMode == FailureBackstop {
		res.Error = strings.TrimPrefix(res.Error+"\n"+note, "\n")
	}
}
