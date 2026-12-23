package daemon

import (
	"context"

	"github.com/RenseiAI/donmai/sessionshim"
)

// Every live adopted session has exactly one recovery owner, keyed by the exact
// controller it is adopted on:
//
//	owner       holds it while                                    recorded in
//	consumer    the controller is attached, or its end is unread  the consumer goroutine
//	automatic   that consumer's release re-adopts or withdraws    recoveryRetries, and recoveryClaims per attempt
//	rebind      an explicit rebind is running                     recoveryClaims
//	shutdown    recoveryCtx is cancelled                          recoveryCtx
//
// A claim covers one attempt or one withdrawal, never the wait between them, so
// a rebind may take a session whose retry is only waiting. N is the controller
// that was lost, N+1 its replacement:
//
//	event                                          next owner of the live session
//	N closes, no rebind running                    automatic, for N
//	N closes while a rebind of N runs              rebind; N's release waits for it
//	rebind commits N+1                             N+1's consumer; N's retry is cancelled, N's release is a no-op
//	rebind fails, times out, or is cancelled:
//	  N's release or retry was waiting             automatic, for N, at once
//	  N is still attached or its end is unread     N's consumer; that end is a lost carrier, not a dead shim
//	rebind asked while an attempt or withdrawal
//	  runs                                         unchanged; the rebind answers SessionShimRebindInProgress
//	retry due while a rebind runs                  rebind; the retry waits, then re-checks N
//	retry finished: N+1 installed                  N+1's consumer
//	retry finished: bound spent                    none: withdrawn under a claim, so no rebind can be half-way
//	late close of N after N+1 is installed         unchanged
//	shutdown                                       shutdown; every wait above ends without a withdrawal
//
// A committed bind therefore always supersedes a retry for an older generation.

// sessionShimRecoveryClaim is one attempt, rebind, or withdrawal in flight.
type sessionShimRecoveryClaim struct {
	// lost is the controller being replaced or withdrawn. An attempt installs
	// its replacement before the batch commits and may put lost back, so the
	// adopted entry alone cannot say whose recovery is running.
	lost *sessionshim.Controller
	done chan struct{}
}

// sessionShimRecoveryRetry is one automatic run, waiting or attempting.
type sessionShimRecoveryRetry struct {
	lost   *sessionshim.Controller
	cancel context.CancelFunc
}

// claimSessionShimRecoveryLocked takes the free claim for lost. The caller holds
// d.shims.mu and has checked that no claim exists.
func (d *Daemon) claimSessionShimRecoveryLocked(id sessionshim.Identity, lost *sessionshim.Controller) *sessionShimRecoveryClaim {
	claim := &sessionShimRecoveryClaim{lost: lost, done: make(chan struct{})}
	d.shims.recoveryClaims[id] = claim
	return claim
}

// awaitSessionShimRecoveryClaim takes the claim for lost, waiting out any claim
// in flight and reporting whether it had to. It returns nil once ctx ends or
// lost is no longer the adopted controller.
func (d *Daemon) awaitSessionShimRecoveryClaim(
	ctx context.Context, id sessionshim.Identity, lost *sessionshim.Controller,
) (claim *sessionShimRecoveryClaim, waited bool) {
	for ctx.Err() == nil {
		d.shims.mu.Lock()
		running := d.shims.recoveryClaims[id]
		if running == nil {
			if current, ok := d.shims.adopted[id]; ok && current.controller == lost {
				claim = d.claimSessionShimRecoveryLocked(id, lost)
			}
			d.shims.mu.Unlock()
			return claim, waited
		}
		d.shims.mu.Unlock()
		waited = true
		select {
		case <-running.done:
		case <-ctx.Done():
		}
	}
	return nil, waited
}

// releaseSessionShimRecoveryClaim ends claim, and only claim: a second release,
// or one that follows a newer claim, changes nothing.
func (d *Daemon) releaseSessionShimRecoveryClaim(id sessionshim.Identity, claim *sessionShimRecoveryClaim) {
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	d.releaseSessionShimRecoveryClaimLocked(id, claim)
}

func (d *Daemon) releaseSessionShimRecoveryClaimLocked(id sessionshim.Identity, claim *sessionShimRecoveryClaim) {
	if d.shims.recoveryClaims[id] == claim {
		delete(d.shims.recoveryClaims, id)
		close(claim.done)
	}
}

// endSessionShimRebind hands the session on from a finished rebind, in one step
// with its claim: to the replacement, cancelling any retry for the controller it
// replaced, or back to that controller.
func (d *Daemon) endSessionShimRebind(id sessionshim.Identity, claim *sessionShimRecoveryClaim) {
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	if current, ok := d.shims.adopted[id]; ok && current.controller == claim.lost {
		current.rebindFailed = true
		d.shims.adopted[id] = current
	} else if retry := d.shims.recoveryRetries[id]; retry != nil && retry.lost == claim.lost {
		retry.cancel()
	}
	d.releaseSessionShimRecoveryClaimLocked(id, claim)
}

// beginSessionShimRecoveryRetry registers the automatic run for lost and returns
// the context every wait in it uses. It ends at shutdown and as soon as a rebind
// replaces lost, which may already have happened.
func (d *Daemon) beginSessionShimRecoveryRetry(id sessionshim.Identity, lost *sessionshim.Controller) (context.Context, func()) {
	ctx, cancel := context.WithCancel(d.shims.recoveryCtx)
	retry := &sessionShimRecoveryRetry{lost: lost, cancel: cancel}
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	d.shims.recoveryRetries[id] = retry
	// With a claim in flight the adopted controller may be uncommitted; the
	// claim's own end settles the retry registered here.
	if current, ok := d.shims.adopted[id]; d.shims.recoveryClaims[id] == nil && (!ok || current.controller != lost) {
		cancel()
	}
	return ctx, func() {
		cancel()
		d.shims.mu.Lock()
		defer d.shims.mu.Unlock()
		if d.shims.recoveryRetries[id] == retry {
			delete(d.shims.recoveryRetries, id)
		}
	}
}

// releaseShimAfterRebind re-runs a release that found a rebind of the same
// controller in flight, once that rebind has ended. After a successful one there
// is a replacement, and nothing is owed.
func (d *Daemon) releaseShimAfterRebind(
	id sessionshim.Identity, ctrl *sessionshim.Controller, cause shimStreamEndCause, running *sessionShimRecoveryClaim,
) {
	defer d.shims.wg.Done()
	select {
	case <-running.done:
	case <-d.shims.recoveryCtx.Done():
		return
	}
	entry, err := d.adoptedShimEntry(id.OrgID, id.SessionID)
	if err != nil || entry.controller != ctrl {
		return
	}
	if registry, err := d.sessionShimRegistry(); err == nil {
		d.returnSessionShimRebindTime(d.shims.recoveryCtx, registry, d.sessionShimConfig(), id, entry)
	}
	d.releaseShimIfLive(id, ctrl, cause)
}

// returnSessionShimRebindTime re-arms the shim's orphan deadline once after a
// failed rebind. Automatic attempts are sized to fit one deadline, and the
// rebind they waited for spent part of it.
func (d *Daemon) returnSessionShimRebindTime(
	ctx context.Context, registry *sessionshim.Registry, cfg SessionShimConfig, id sessionshim.Identity, lost adoptedShim,
) {
	if !cfg.readoption().Disabled && d.sessionShimLineageHeldContext(ctx, cfg, id) {
		d.extendSessionShimOrphanDeadline(registry, id, lost.controller.Hello())
	}
}
