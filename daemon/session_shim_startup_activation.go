package daemon

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

// The startup pass publishes every session it adopted and then asks the
// embedder to activate their carriers. One carrier that cannot be activated
// used to fail that pass, and with it the setup: every controller was closed
// and every shim on the host ended at its orphan deadline.
//
// A failure now stays with its session:
//
//	setup running   the session is adopted, its controller stays attached (so
//	                no orphan deadline runs) and nothing recovers it yet
//	setup finished  the controller is closed and the ordinary re-adoption
//	                recovers the session, for at most one orphan deadline
//	then            the session is quarantined, like any other whose recovery
//	                bound is spent
//
// The recovery waits for the setup because a re-adoption publishes a new
// adoption revision, which would refuse the heartbeat that finishes the setup.

// startupActivationFailure is one session waiting for the setup to finish.
type startupActivationFailure struct {
	id       sessionshim.Identity
	released chan struct{}
	// unreported is set while the embedder has not been told that the carrier is
	// not bound: it may have opened one without answering in time.
	unreported bool
}

const (
	// startupActivationRetryRounds bounds the one-at-a-time asks after a refused
	// or incomplete common one, in callback timeouts.
	startupActivationRetryRounds = 2
	// startupRepairBackoffDivisor caps the backoff between recovery attempts at
	// this fraction of the orphan deadline, so several of them fit into it.
	startupRepairBackoffDivisor = 6
	// startupReserveDivisor keeps the reserve below in proportion for a short
	// orphan deadline.
	startupReserveDivisor = 6
)

// startupDeadlineReserve is the end of an orphan deadline no startup recovery
// starts an attempt in: the attempt itself needs it.
func startupDeadlineReserve(deadline time.Duration) time.Duration {
	return min(sessionShimStartupAdoptionReserve, deadline/startupReserveDivisor)
}

// activateStartupSessionShimCarriers activates the carriers of every session the
// startup pass published. It returns an error only when ctx has ended; a session
// whose carrier could not be activated is recorded for its own recovery.
//
// The embedder is asked for all carriers at once, as always. If that call fails
// or leaves some out, every carrier without a receipt is asked for once more on
// its own, so the one at fault cannot hide behind the others. A carrier with a
// receipt is open, and asking for it again would open it twice. If its session
// could not take the receipt, as when its shim is slow to store it, the same
// receipt is tried once more instead.
func (d *Daemon) activateStartupSessionShimCarriers(ctx context.Context, entries map[sessionshim.Identity]adoptedShim) error {
	failures := make(map[sessionshim.Identity]error)
	waiting := make(map[SessionShimCarrierActivation]sessionshim.Identity, len(entries))
	carriers := make([]SessionShimCarrierActivation, 0, len(entries))
	readiness := d.sessionShimActivationReadiness()
	for id, entry := range entries {
		carrier, needed, err := d.publishedSessionShimCarrier(id, entry)
		switch {
		case err != nil:
			failures[id] = err
		case needed && readiness != nil:
			failures[id] = readiness
		case needed:
			waiting[carrier] = id
			carriers = append(carriers, carrier)
		}
	}
	sortSessionShimCarrierActivations(carriers)
	unsettled := make(map[SessionShimCarrierActivation]SessionShimCarrierActivationReceipt)
	settle := func(receipt SessionShimCarrierActivationReceipt) {
		id := waiting[receipt.Activation]
		if err := d.settleSessionShimCarrierActivations(entries, []SessionShimCarrierActivationReceipt{receipt}); err != nil {
			failures[id] = err
			unsettled[receipt.Activation] = receipt
			return
		}
		delete(failures, id)
		delete(waiting, receipt.Activation)
	}
	ask := func(ctx context.Context, asked []SessionShimCarrierActivation) {
		receipts, err := d.askSessionShimCarrierActivation(ctx, asked)
		count := make(map[SessionShimCarrierActivation]int, len(receipts))
		for _, receipt := range receipts {
			count[receipt.Activation]++
		}
		for _, carrier := range asked {
			id := waiting[carrier]
			switch {
			case count[carrier] == 1:
			case err != nil:
				failures[id] = err
			default:
				failures[id] = errors.New("session shim: carrier activation callback did not return exactly one receipt for this carrier")
			}
		}
		for _, receipt := range receipts {
			if _, known := waiting[receipt.Activation]; known && count[receipt.Activation] == 1 {
				settle(receipt)
			}
		}
	}
	if len(carriers) > 0 {
		ask(ctx, carriers)
	}
	if len(carriers) > 1 && len(waiting) > 0 {
		timeout := d.sessionShimConfig().callbackTimeout()
		ends := time.Now().Add(startupActivationRetryRounds * timeout)
		for i, carrier := range carriers {
			left := time.Until(ends)
			if _, still := waiting[carrier]; !still || left <= 0 || ctx.Err() != nil {
				continue
			}
			if receipt, given := unsettled[carrier]; given {
				settle(receipt)
				continue
			}
			// An equal share, so that a carrier that hangs leaves time for the
			// rest, but never too little to be answered.
			share := max(left/time.Duration(len(carriers)-i), timeout/4)
			askCtx, cancel := context.WithTimeout(ctx, share)
			ask(askCtx, []SessionShimCarrierActivation{carrier})
			cancel()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for id, err := range failures {
		d.noteStartupActivationFailure(id, entries[id].controller, err)
	}
	d.shims.mu.Lock()
	d.shims.carrierActivationComplete = true
	d.shims.mu.Unlock()
	return nil
}

// noteStartupActivationFailure records one session for recovery after the setup.
// It does not latch the publication failure a dynamic publication would: that
// closes the host for new work, and here nothing but this session is affected.
func (d *Daemon) noteStartupActivationFailure(id sessionshim.Identity, ctrl *sessionshim.Controller, err error) {
	if !d.noteFailedSessionShimActivation(id, ctrl) {
		// It ended, or its own loss was already handled.
		return
	}
	slog.Error("session shim: a carrier could not be activated during startup; every other session continues and this one is recovered on its own",
		"session", id.String(), "error", err)
	unreported := d.noteSessionShimCarrierBindLost(id, ctrl)
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	// The gate stays: it keeps the consumer parked on the staged Snapshot.
	delete(d.shims.stagingSnapshots, id)
	delete(d.shims.pendingSnapshots, id)
	d.shims.startupFailures[ctrl] = &startupActivationFailure{id: id, released: make(chan struct{}), unreported: unreported}
}

// releaseStartupActivationFailures hands every recorded session to its own
// recovery. It is called once the setup is finished.
func (d *Daemon) releaseStartupActivationFailures() {
	if d.shims == nil {
		return
	}
	cfg := d.sessionShimConfig()
	ends := d.shimNow().Add(cfg.orphanDeadlineOfResolvedConfig())
	d.shims.mu.Lock()
	failures := d.shims.startupFailures
	d.shims.startupFailures = make(map[*sessionshim.Controller]*startupActivationFailure)
	for ctrl, failure := range failures {
		if entry, ok := d.shims.adopted[failure.id]; ok && entry.controller == ctrl {
			d.shims.startupRepairs[shimIncarnationFor(entry.adoption)] = ends
		}
	}
	d.shims.mu.Unlock()
	for ctrl, failure := range failures {
		// The consumer sees its stream end, finds the failed activation and
		// re-adopts, exactly as after a failed re-adoption.
		d.cancelStagedSessionShimSnapshot(failure.id)
		_ = ctrl.Close()
		go func() {
			defer close(failure.released)
			if failure.unreported {
				d.raiseSessionShimCarrierBindLost(cfg, failure.id)
			}
		}()
	}
}

// awaitStartupActivationRelease holds the release of a session whose activation
// failed during a setup that is still running. It reports false on shutdown.
func (d *Daemon) awaitStartupActivationRelease(ctrl *sessionshim.Controller) bool {
	d.shims.mu.RLock()
	failure := d.shims.startupFailures[ctrl]
	d.shims.mu.RUnlock()
	if failure == nil {
		return true
	}
	select {
	case <-failure.released:
		return true
	case <-d.shims.recoveryCtx.Done():
		return false
	}
}

// startupRepairDeadline returns when the recovery of a session whose activation
// failed at startup must start its last attempt, or false if this session has no
// such recovery. The shim's own deadline started when its controller closed, just
// before this is called.
func (d *Daemon) startupRepairDeadline(cfg SessionShimConfig, entry adoptedShim) (time.Time, bool) {
	d.shims.mu.RLock()
	ends, ok := d.shims.startupRepairs[shimIncarnationFor(entry.adoption)]
	d.shims.mu.RUnlock()
	if !ok {
		return time.Time{}, false
	}
	deadline := cfg.orphanDeadlineOfResolvedConfig()
	last := d.shimNow().Add(deadline - startupDeadlineReserve(deadline))
	if ends.Before(last) {
		last = ends
	}
	return last, true
}

// repairStartupActivation re-adopts a session whose activation failed at startup
// until its carrier is active or last has passed. Unlike a fixed number of
// attempts, this uses the time the shim has left, and a replacement whose own
// activation fails again may re-enter it. Nothing extends the orphan deadline.
func (d *Daemon) repairStartupActivation(
	ctx context.Context,
	registry *sessionshim.Registry,
	cfg SessionShimConfig,
	policy SessionShimReadoptionPolicy,
	id sessionshim.Identity,
	lost adoptedShim,
	last time.Time,
) sessionShimReadoptionDisposition {
	hello := lost.controller.Hello()
	limit := cfg.orphanDeadlineOfResolvedConfig() / startupRepairBackoffDivisor
	backoff := min(policy.Backoff, limit)
	// A replacement that failed as well has just published a revision.
	wait := lost.readoption != nil
	for attempt := 1; ; attempt++ {
		if wait {
			if d.shimNow().Add(backoff).After(last) {
				return readoptionAttemptsSpent
			}
			if !d.sleepSessionShimWindowBackoff(ctx, backoff) {
				return readoptionShutdown
			}
			backoff = min(2*backoff, limit)
		}
		wait = true
		// Nothing extends the orphan deadline here either.
		disposition, done := d.readoptSessionShimAttempt(ctx, registry, cfg, id, lost, hello, attempt, 0,
			sessionShimTurnWait{limit: max(0, last.Sub(d.shimNow()))})
		if done {
			if disposition == readoptionComposingReleased {
				return readoptionLineageGone
			}
			return disposition
		}
	}
}
