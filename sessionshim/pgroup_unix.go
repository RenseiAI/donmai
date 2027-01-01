//go:build darwin || linux

package sessionshim

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/internal/movebudget"
)

// ProcessGroupGone reports whether process group pgid has no live member left.
// It is the group-gone proof a headless runner gives the shim as its reap proof
// (RunnerProcess.HarnessGroupsReaped), and it never depends on the runner's
// PID, which under ADR-2026-10-07 D1 Option C is the shim's own process.
//
// kill(-pgid, 0) delivers no signal; it only asks the kernel whether the group
// has a member. ESRCH proves that none exists, and a nil answer proves one
// does. EPERM means no member could be signalled, which is ambiguous: on
// Linux it means a live member owned by another user, but darwin also answers
// EPERM for a group whose table entry still exists while it is being torn
// down — including a group whose only member is a zombie the parent has not
// yet waited. So on EPERM the members are counted directly
// (processGroupHasLiveMember) rather than guessed. Any other error, a count
// that cannot be read, or a zombie-only membership is unproved and returned:
// an exited-but-unwaited member still exists, and the runner must wait its
// harness before the proof can pass. That is also what keeps the platforms
// in agreement: Linux reports the same zombie-only group as alive (a zombie
// still answers kill), so a darwin "gone" there would be a cross-platform
// disagreement about one kernel state.
//
// A runner waits its harness before it asks, so "gone" means reaped rather
// than merely exited. The caller's own process group can never be proved gone,
// and pgid 0 or 1 would name the caller's group or every process, so all three
// are refused rather than probed.
func ProcessGroupGone(pgid int) (bool, error) {
	return processGroupGone(pgid, syscall.Kill)
}

// processGroupGone is ProcessGroupGone with the probe injected, so the EPERM
// branch can be driven deterministically.
func processGroupGone(pgid int, kill func(int, syscall.Signal) error) (bool, error) {
	if pgid <= 1 {
		return false, fmt.Errorf("%w: process group %d cannot be probed", ErrProcessIdentity, pgid)
	}
	if pgid == syscall.Getpgrp() {
		return false, fmt.Errorf("%w: process group %d is this process's own group", ErrProcessIdentity, pgid)
	}
	err := kill(-pgid, 0)
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, syscall.ESRCH):
		return true, nil
	case errors.Is(err, syscall.EPERM):
		live, countErr := processGroupHasLiveMember(pgid)
		if countErr != nil {
			return false, fmt.Errorf("sessionshim: count members of process group %d: %w", pgid, countErr)
		}
		return !live, nil
	default:
		return false, fmt.Errorf("sessionshim: probe process group %d: %w", pgid, err)
	}
}

// errZombieMemberPending reports a process group whose table entry still
// names a member, but only a zombie one: the reap is unproved, not
// disproved. Callers record the tombstone as not reaped and — after the
// runner has waited its harness — may ask again. It wraps no syscall
// error; errors.Is matches it by identity.
var errZombieMemberPending = errors.New("sessionshim: process group still names a zombie member; reap unproved")

// The PTY leader started a new session. After Wait its PID still names
// the group, even though Getpgid on the vanished leader would fail.
func stopMoveGroup(ctx context.Context, pgid int) error {
	return stopMoveGroupWithKill(ctx, pgid, syscall.Kill)
}

func stopMoveGroupWithKill(ctx context.Context, pgid int, kill func(int, syscall.Signal) error) error {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if err := ctx.Err(); err != nil {
			return err
		}
		gone, err := processGroupGone(pgid, kill)
		if errors.Is(err, errZombieMemberPending) {
			break // No live member to signal. Wait for the parent to reap.
		}
		if err != nil || gone {
			return err
		}
		if sig == syscall.SIGKILL || movebudget.Term(ctx, pgid) {
			err = kill(-pgid, sig)
		}
		if errors.Is(err, syscall.EPERM) {
			// The last live member may have exited between probe and signal.
			live, countErr := processGroupHasLiveMember(pgid)
			if errors.Is(countErr, errZombieMemberPending) {
				break
			}
			if countErr != nil {
				return countErr
			}
			if live {
				return err
			}
			return nil
		} else if err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		if sig == syscall.SIGKILL {
			if err == nil {
				movebudget.RecordKill(ctx)
			}
			break
		}
		grace := movebudget.TermGrace(ctx, min(750*time.Millisecond, movebudget.Remaining(ctx)/4))
		wait, cancel := context.WithTimeout(ctx, grace)
		err = waitMoveGroup(wait, pgid, kill)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
	return waitMoveGroup(ctx, pgid, kill)
}

// KILL is asynchronous. Only the group probe proves exit.
func waitMoveGroup(ctx context.Context, pgid int, kill func(int, syscall.Signal) error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		gone, err := processGroupGone(pgid, kill)
		if gone || (err != nil && !errors.Is(err, errZombieMemberPending)) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(15 * time.Millisecond):
		}
	}
}
