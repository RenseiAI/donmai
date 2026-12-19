package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// sessionShimReadoptionDisposition is what one re-adoption pass concluded.
//
// It replaces a bool because the caller's answer differs per outcome and one
// of them did not exist before: a window that ended while the shim was still
// observable is not the same fact as a shim that is gone, and quarantining both
// with one reason is how an operator lost the ability to tell a carrier that
// never came back from a harness that died (§D8, amendment 2026-09-03).
type sessionShimReadoptionDisposition uint8

const (
	// readoptionRefused: no re-adoption was attempted — disabled, misconfigured,
	// re-entered inside the previous window, or the daemon is stopping.
	readoptionRefused sessionShimReadoptionDisposition = iota
	// readoptionSucceeded: the lineage is adopted again under a strictly newer
	// generation and the receiver has been told.
	readoptionSucceeded
	// readoptionLineageGone: the shim is no longer observable, or the control
	// plane already holds conflicting adoption evidence. The ordinary
	// controller-loss quarantine applies.
	readoptionLineageGone
	// readoptionWindowExhausted: the lineage-live window ended with the shim
	// still observable — the one outcome the dead-shim path cannot produce.
	readoptionWindowExhausted
	// readoptionAttemptsSpent: a fixed-attempt budget ran out. The caller's
	// disposition is the same as readoptionLineageGone's, but the fact is not:
	// "the attempts ran out" and "the shim is no longer there" are different
	// things, and an enum member whose name says the second while meaning the
	// first is documentation that lies.
	readoptionAttemptsSpent
	// readoptionShutdown leaves the live lineage to final daemon release.
	readoptionShutdown
	// readoptionComposingReleased is internal only: the composing layer no
	// longer holds this lineage (LineageLive answered false inside the
	// attempt). The fixed-attempt hold maps it to readoptionAttemptsSpent
	// while the shim stays observable; every other path maps it to
	// readoptionLineageGone, so a decisive, recorded, or vanished LineageGone
	// is never relabelled by a predicate that flips at the same time.
	readoptionComposingReleased
	// readoptionLineageConflict: the composing authority permanently refused
	// this exact lineage (ErrSessionShimLineageConflict). Re-presenting the
	// same shim, process epoch, and controller can never change the answer, so
	// the pass ends at once and quarantines under QuarantineLineageConflict.
	readoptionLineageConflict
)

// sessionShimReadoptionOutcome pairs a re-adoption pass's disposition with any
// terminal refusal error whose text should become the quarantine detail.
type sessionShimReadoptionOutcome struct {
	disposition sessionShimReadoptionDisposition
	err         error
}

// readoptSessionShimAfterControllerLoss re-adopts ONE live shim whose
// controller stream this daemon closed because its durable carrier refused.
//
// The loss the composing carrier suffered — a relay redeploy, a transport
// reset — leaves the shim, its harness, and its discovery record exactly where
// they were. Quarantining that lineage at once hands it to the shim's orphan
// deadline, which then reaps a healthy harness for a fault nobody at either
// end had (§D8 reserves that outcome for a daemon that never returned). This
// runs the pipeline the startup pass runs — dial, prepare, durable adoption,
// complete batch, carrier activation — for exactly this identity, bounded by
// the configured policy, and reports readoptionSucceeded once the lineage is
// adopted again under a strictly newer generation. The shim disarms its own
// orphan clock on that adoption.
//
// Which bound applies is the policy's mode (§D8, amendment 2026-09-03).
// ReadoptionFixedAttempts spends a fixed attempt count inside the shim's own
// orphan deadline. ReadoptionLineageLive spends a window that may exceed that
// deadline, held open only while this daemon can still SEE the lineage, and
// paid for with a periodic keepalive that re-arms the shim's clock — because a
// daemon that is visibly still dialling is not the absent daemon the orphan
// rule bounds.
//
// The lost entry stays in d.shims.adopted throughout: the receiver holds the
// lineage adopted at that generation, and every projection built meanwhile
// must keep saying so. The swap to the new controller happens under the lock,
// only when the lost controller is still the adopted one, and is undone when
// the batch that would have told the receiver about it does not commit.
// attemptBudget, when positive, replaces the configured policy for THIS run
// with that many fixed attempts. It is how the durable-acknowledgement
// ambiguity path takes its last look at a lineage without either skipping the
// look (which ADR-2026-09-03 rejects by name) or re-entering a full
// lineage-live window it has already spent. The re-entry guard below still uses
// the CONFIGURED policy's window: which window governs "lost again too soon" is
// a property of the deployment, not of one reduced run.
func (d *Daemon) readoptSessionShimAfterControllerLoss(
	id sessionshim.Identity,
	lost adoptedShim,
	attemptBudget int,
) sessionShimReadoptionDisposition {
	return d.readoptSessionShimAfterCarrierLoss(id, lost, attemptBudget, false).disposition
}

// readoptSessionShimAfterCarrierLoss runs bounded re-adoption for one lost
// controller. When platformPersistLoss is true (a carrier loss caused by the
// durable persistence path), the loss does not count as a second shim-side
// loss inside the re-entry window.
func (d *Daemon) readoptSessionShimAfterCarrierLoss(
	id sessionshim.Identity,
	lost adoptedShim,
	attemptBudget int,
	platformPersistLoss bool,
) sessionShimReadoptionOutcome {
	if d.shims.recoveryCtx.Err() != nil {
		return sessionShimReadoptionOutcome{disposition: readoptionShutdown}
	}
	cfg := d.sessionShimConfig()
	policy := cfg.readoption()
	if policy.Disabled || lost.controller == nil {
		return sessionShimReadoptionOutcome{disposition: readoptionRefused}
	}
	if err := policy.Validate(); err != nil {
		// adoptSessionShims refuses to start on this, so reaching it here means
		// a daemon that never ran startup adoption. Refuse the same way rather
		// than running a policy whose own fields disagree.
		slog.Warn("session shim: re-adoption policy is invalid", "session", id.String(), "error", err)
		return sessionShimReadoptionOutcome{disposition: readoptionRefused}
	}
	window := policy.WorstCaseWindow()
	reentered := false
	if !platformPersistLoss && lost.readoptedAtUnixNano != 0 {
		if since := d.shimNow().Sub(time.Unix(0, lost.readoptedAtUnixNano)); since < window {
			// Re-adopted inside the window and lost again: this carrier is not
			// one a bounded retry can restore, and every further cycle costs an
			// adoption revision the receiver has to re-attest. The bound is the
			// window that GOVERNED the previous re-adoption, which in
			// lineage-live mode is ten minutes, not the fixed-mode arithmetic.
			//
			// The one exception is a lineage the composing layer holds past
			// the window (amendment 2026-10-21): quarantining it here hands a
			// harness its owner never asked to stop to the orphan deadline —
			// the exact reap the continuation exists to prevent. It re-enters
			// as an already-continued window, paced by one backoff before its
			// first attempt, so a flapping carrier still costs at most one
			// adoption revision per backoff.
			if !d.sessionShimReadoptionHeldPastWindow(d.shims.recoveryCtx, cfg, id) {
				slog.Warn("session shim: controller lost again inside the re-adoption window; quarantining rather than re-adopting",
					"session", id.String(), "sinceReadoption", since, "window", window, "mode", policy.Mode)
				return sessionShimReadoptionOutcome{disposition: readoptionRefused}
			}
			if d.shims.recoveryCtx.Err() != nil {
				return sessionShimReadoptionOutcome{disposition: readoptionShutdown}
			}
			slog.Warn("session shim: controller lost again inside the re-adoption window; the composing layer holds the lineage past the window, re-adopting",
				"session", id.String(), "sinceReadoption", since, "window", window, "mode", policy.Mode)
			// With attemptBudget > 0 (the durable-acknowledgement ambiguity
			// path's last look) the policy below becomes fixed attempts, which
			// run strictly inside the orphan deadline with no keepalive, so
			// "reentered" has nothing to pace there and is dropped: the held
			// lineage gets that bounded look instead of an outright refusal.
			reentered = true
		}
	}
	registry, err := d.sessionShimRegistry()
	if err != nil {
		slog.Warn("session shim: re-adoption after controller loss has no registry", "session", id.String(), "error", err)
		return sessionShimReadoptionOutcome{disposition: readoptionRefused}
	}
	if attemptBudget > 0 {
		policy = SessionShimReadoptionPolicy{
			Mode:           ReadoptionFixedAttempts,
			Attempts:       attemptBudget,
			Backoff:        policy.Backoff,
			AttemptTimeout: policy.AttemptTimeout,
		}
	}
	hello := lost.controller.Hello()
	if policy.Mode == ReadoptionLineageLive {
		return d.readoptSessionShimWithinLivenessWindow(registry, cfg, policy, id, lost, hello, reentered)
	}
	// A reduced run (attemptBudget > 0, the durable-acknowledgement ambiguity
	// path's last look) never holds past its budget: the single look the
	// ambiguity path buys stays a single look, even for a held lineage.
	return d.readoptSessionShimWithinFixedAttempts(registry, cfg, policy, id, lost, hello, attemptBudget == 0)
}

// readoptSessionShimWithinFixedAttempts is the 2026-09-02 bound: a fixed
// attempt count whose worst case ends strictly inside the shim's orphan
// deadline, with no keepalive because none is needed. When the composing
// layer holds the lineage past the bound (SessionShimConfig.
// ReadoptionHeldPastWindow) and this is a full configured run (allowHold),
// spending the budget with the shim still observable does not quarantine:
// the lineage stays adopted and the hold retries indefinitely with the
// keepalive running and capped backoff instead of reaping a healthy harness
// on silence. A reduced run — the durable-acknowledgement ambiguity path's
// last look, which replaces the configured policy with one fixed attempt —
// never holds: that look runs strictly inside the orphan deadline with no
// keepalive, so the held lineage gets that bounded look instead of an
// unbounded hold against a durable side the ambiguity design says cannot
// answer it.
func (d *Daemon) readoptSessionShimWithinFixedAttempts(
	registry *sessionshim.Registry,
	cfg SessionShimConfig,
	policy SessionShimReadoptionPolicy,
	id sessionshim.Identity,
	lost adoptedShim,
	hello shimwire.Hello,
	allowHold bool,
) sessionShimReadoptionOutcome {
	backoff := policy.Backoff
	for attempt := 1; attempt <= policy.Attempts; attempt++ {
		if attempt > 1 {
			if !d.sleepSessionShimRecoveryBackoff(backoff) {
				return sessionShimReadoptionOutcome{disposition: readoptionShutdown}
			}
			backoff *= 2
		}
		outcome, done := d.readoptSessionShimAttempt(registry, cfg, id, lost, hello, attempt, policy.Attempts)
		if done {
			if outcome.disposition == readoptionComposingReleased {
				// The composing layer let go inside the bounded run: the
				// lineage withdraws the way a vanished shim would, not
				// as a spent budget.
				return sessionShimReadoptionOutcome{disposition: readoptionLineageGone}
			}
			return outcome
		}
	}
	if allowHold && d.shims.recoveryCtx.Err() == nil &&
		sessionShimIncarnationStillLive(registry, id, hello.ShimID, hello.ProcessEpoch) &&
		d.sessionShimReadoptionHeldPastWindow(d.shims.recoveryCtx, cfg, id) {
		slog.Warn("session shim: bounded re-adoption attempts spent with the shim still observable and held; holding past the budget",
			"session", id.String(), "attempts", policy.Attempts)
		return d.holdFixedAttemptsPastBudget(registry, cfg, policy, id, lost, hello, policy.Attempts+1)
	}
	return sessionShimReadoptionOutcome{disposition: readoptionAttemptsSpent}
}

// readoptSessionShimWithinLivenessWindow is the lineage-live bound: retry with
// exponential backoff capped at BackoffCap for Window, for exactly as long as
// this daemon can still observe the shim alive and holding the lineage.
//
// The keepalive runs for the whole window and stops with it. That ordering is
// the safety property: the moment this function returns — success, exhaustion,
// or a lineage that vanished — nothing is extending the shim's clock any more,
// so a shim this daemon has stopped working on is back on its ordinary orphan
// deadline without anyone having to remember to put it there.
//
// A window whose end finds the shim observable and the lineage held past the
// window (SessionShimConfig.ReadoptionHeldPastWindow) does not end: another
// window starts in place, with the keepalive still armed (amendment
// 2026-10-21). From then on — and from the start, for a window re-entered
// under that same authority — the continuation is re-asked on every attempt
// and every paced keepalive tick, so the instant the composing layer lets go
// (a stop was requested, a duration quota ran out) the window ends the
// ordinary way, through sessionShimWindowExhausted and the withdrawal.
func (d *Daemon) readoptSessionShimWithinLivenessWindow(
	registry *sessionshim.Registry,
	cfg SessionShimConfig,
	policy SessionShimReadoptionPolicy,
	id sessionshim.Identity,
	lost adoptedShim,
	hello shimwire.Hello,
	reentered bool,
) sessionShimReadoptionOutcome {
	deadline := d.shimNow().Add(policy.Window)
	var pastWindow atomic.Bool
	pastWindow.Store(reentered)
	stopKeepalive := d.startSessionShimOrphanKeepaliveWhile(registry, cfg, id, hello, func(ctx context.Context) bool {
		if pastWindow.Load() {
			return d.sessionShimReadoptionHeldPastWindow(ctx, cfg, id)
		}
		return d.sessionShimLineageHeldContext(ctx, cfg, id)
	})
	defer stopKeepalive()
	// windowEnded is the ONE place a window's end is decided: continue in place
	// when the lineage is held past it, otherwise the exhaustion outcome.
	windowEnded := func() (sessionShimReadoptionOutcome, bool) {
		if d.shims.recoveryCtx.Err() != nil {
			return sessionShimReadoptionOutcome{disposition: readoptionShutdown}, true
		}
		if sessionShimIncarnationStillLive(registry, id, hello.ShimID, hello.ProcessEpoch) &&
			d.sessionShimReadoptionHeldPastWindow(d.shims.recoveryCtx, cfg, id) {
			slog.Warn("session shim: the re-adoption window ended with the shim still observable; the composing layer holds the lineage past the window, continuing",
				"session", id.String(), "deadline", deadline)
			pastWindow.Store(true)
			deadline = d.shimNow().Add(policy.Window)
			return sessionShimReadoptionOutcome{disposition: readoptionRefused}, false
		}
		return sessionShimReadoptionOutcome{disposition: d.sessionShimWindowExhausted(registry, cfg, id, hello, deadline)}, true
	}
	backoff := policy.Backoff
	for attempt := 1; ; attempt++ {
		if attempt > 1 || reentered {
			remaining := deadline.Sub(d.shimNow())
			if remaining <= 0 || backoff >= remaining {
				// Either the window is over, or the next attempt could not
				// start inside it. Both are the window ending, and both must
				// reach the same outcome — the exit that breaks one backoff
				// early is the DOMINANT one, and gating the outcome on a clock
				// comparison instead of on this fact is how the exhaustion
				// outcome came to be unreachable in the common case.
				if outcome, done := windowEnded(); done {
					return outcome
				}
			}
			if !d.sleepSessionShimWindowBackoff(backoff) {
				return sessionShimReadoptionOutcome{disposition: readoptionShutdown}
			}
			if backoff *= 2; backoff > policy.BackoffCap {
				backoff = policy.BackoffCap
			}
		}
		if !d.shimNow().Before(deadline) {
			if outcome, done := windowEnded(); done {
				return outcome
			}
		}
		if pastWindow.Load() && !d.sessionShimReadoptionHeldPastWindow(d.shims.recoveryCtx, cfg, id) {
			// The window this attempt would run in exists only because the
			// composing layer held the lineage past the last one, and it no
			// longer does. That is this window ending.
			return sessionShimReadoptionOutcome{disposition: d.sessionShimWindowExhausted(registry, cfg, id, hello, deadline)}
		}
		outcome, done := d.readoptSessionShimAttempt(registry, cfg, id, lost, hello, attempt, 0)
		if done {
			if outcome.disposition == readoptionComposingReleased {
				// The composing layer let go inside the window: the
				// window ends the way a vanished shim would, through
				// the ordinary withdrawal.
				return sessionShimReadoptionOutcome{disposition: readoptionLineageGone}
			}
			return outcome
		}
	}
}

// readoptSessionShimAttempt runs the liveness gate and ONE re-adoption attempt,
// reporting whether the pass is over. Both modes share it so neither can come
// to gate liveness differently from the other.
func (d *Daemon) readoptSessionShimAttempt(
	registry *sessionshim.Registry,
	cfg SessionShimConfig,
	id sessionshim.Identity,
	lost adoptedShim,
	hello shimwire.Hello,
	attempt int,
	attempts int,
) (sessionShimReadoptionOutcome, bool) {
	d.shims.mu.RLock()
	hook := d.shims.transportRecoveryAttemptHook
	d.shims.mu.RUnlock()
	if hook != nil && lost.carrierTransportLoss != nil {
		hook()
	}
	// This is the admission fence shared with Stop. A child of the lifetime
	// context is cancelled synchronously, including when Stop wins immediately
	// after admission; no scheduled channel watcher grants permission to start.
	d.lifecycleMu.Lock()
	if d.stopGen != nil || d.shims.recoveryCtx.Err() != nil {
		d.lifecycleMu.Unlock()
		return sessionShimReadoptionOutcome{disposition: readoptionShutdown}, true
	}
	attemptCtx, cancel := context.WithCancel(d.shims.recoveryCtx)
	d.lifecycleMu.Unlock()
	defer cancel()
	if !sessionShimIncarnationStillLive(registry, id, hello.ShimID, hello.ProcessEpoch) {
		// The record is gone or the shim already left its proof on disk:
		// there is nothing to re-adopt, and the caller's path consumes the
		// tombstone before it publishes anything.
		return sessionShimReadoptionOutcome{disposition: readoptionLineageGone}, true
	}
	if !d.sessionShimLineageHeldContext(attemptCtx, cfg, id) {
		// The composing layer no longer holds this lineage. Retrying would
		// re-adopt something nobody upstream wants, and every further keepalive
		// would extend the clock of a harness that should be reaped on the
		// ordinary deadline. The distinct disposition carries that reason out
		// so the fixed-attempt hold can report the spent budget while every
		// other path reports the ordinary withdrawal — without re-asking a
		// predicate that may have flipped under a decisive, recorded, or
		// vanished answer on the same attempt.
		slog.Warn("session shim: the composing layer no longer holds this lineage; stopping re-adoption",
			"session", id.String(), "attempt", attempt)
		if d.shims.recoveryCtx.Err() != nil {
			return sessionShimReadoptionOutcome{disposition: readoptionShutdown}, true
		}
		return sessionShimReadoptionOutcome{disposition: readoptionComposingReleased}, true
	}
	if d.shims.recoveryCtx.Err() != nil {
		return sessionShimReadoptionOutcome{disposition: readoptionShutdown}, true
	}
	err := d.readoptSessionShimOnce(attemptCtx, registry, cfg, id, lost, hello, d.shimNow().UnixNano())
	if d.shims.recoveryCtx.Err() != nil {
		return sessionShimReadoptionOutcome{disposition: readoptionShutdown}, true
	}
	if err == nil {
		slog.Info("session shim: re-adopted a live shim after controller loss",
			"session", id.String(), "attempt", attempt)
		return sessionShimReadoptionOutcome{disposition: readoptionSucceeded}, true
	}
	var recorded *SessionShimAdoptionEvidenceRecorded
	if errors.As(err, &recorded) {
		// The control plane already holds adoption evidence this batch
		// conflicts with; presenting the same lineage again cannot change
		// that answer, so every further attempt would only spend prepares.
		slog.Warn("session shim: re-adoption refused as already-recorded evidence; quarantining",
			"session", id.String(), "attempt", attempt, "error", err)
		return sessionShimReadoptionOutcome{disposition: readoptionLineageGone}, true
	}
	if errors.Is(err, ErrSessionShimLineageConflict) {
		// The composing authority permanently refused this exact lineage:
		// re-presenting the same shim, process epoch and controller can never
		// change the answer. End the pass at once so the caller quarantines
		// under QuarantineLineageConflict and withdraws the adopted slot.
		slog.Warn("session shim: re-adoption permanently refused for this lineage; quarantining",
			"session", id.String(), "attempt", attempt, "error", err)
		return sessionShimReadoptionOutcome{disposition: readoptionLineageConflict, err: err}, true
	}
	if isSessionShimDecisiveRelease(err) {
		// A decisive, authenticated released answer — or an expired credential
		// the hold must never extend — is positive evidence the session should
		// end, even when the shim is still observable. It ends a continued
		// window or a fixed-attempt hold at once rather than retrying
		// through it.
		slog.Warn("session shim: re-adoption answered with positive evidence the lineage should end",
			"session", id.String(), "attempt", attempt, "error", err)
		return sessionShimReadoptionOutcome{disposition: readoptionLineageGone}, true
	}
	slog.Warn("session shim: re-adoption attempt after controller loss failed",
		"session", id.String(), "attempt", attempt, "attempts", attempts, "error", err)
	return sessionShimReadoptionOutcome{disposition: readoptionRefused}, false
}

// sessionShimLineageHeld asks the composing layer whether it still holds this
// lineage. A nil predicate means yes: a standalone daemon has nothing above it
// to ask, and the discovery record it checked already is then the whole
// observation.
func (d *Daemon) sessionShimLineageHeldContext(parent context.Context, cfg SessionShimConfig, id sessionshim.Identity) bool {
	if cfg.LineageLive == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(parent, cfg.callbackTimeout())
	defer cancel()
	return cfg.LineageLive(ctx, id)
}

// sessionShimReadoptionHeldPastWindow is the conjunction a continued window
// needs: the composing layer still holds the lineage at all (LineageLive) AND
// holds it on terms the window does not bound (ReadoptionHeldPastWindow). An
// unset continuation predicate — the OSS default — or an unset LineageLive
// answers false, so nothing continues without both.
func (d *Daemon) sessionShimReadoptionHeldPastWindow(parent context.Context, cfg SessionShimConfig, id sessionshim.Identity) bool {
	if cfg.ReadoptionHeldPastWindow == nil || cfg.LineageLive == nil {
		return false
	}
	if !d.sessionShimLineageHeldContext(parent, cfg, id) {
		return false
	}
	ctx, cancel := context.WithTimeout(parent, cfg.callbackTimeout())
	defer cancel()
	return callReadoptionHeldPastWindow(ctx, cfg.ReadoptionHeldPastWindow, id)
}

// callReadoptionHeldPastWindow runs the embedder's predicate and answers false
// if it panics. The predicate is consulted from the keepalive goroutine, where
// an unrecovered panic would take the whole daemon down; a predicate that
// cannot answer has not said the lineage is held, so false is the fail-closed
// reading.
func callReadoptionHeldPastWindow(ctx context.Context, held func(context.Context, sessionshim.Identity) bool, id sessionshim.Identity) (answer bool) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("session shim: ReadoptionHeldPastWindow panicked; treating the lineage as not held past the window",
				"session", id.String(), "panic", r)
			answer = false
		}
	}()
	return held(ctx, id)
}

// sessionShimWindowExhausted classifies the end of a lineage-live window and,
// when the shim is still observable, raises the one notification that
// distinguishes it from a shim that died.
//
// The notification runs BEFORE the caller withdraws the lineage, and the
// withdrawal that follows is unconditional
// (ADR-2026-09-03-readoption-exhaustion-withdraws, amending rule 8). A window
// the composing layer holds past its end never reaches here while it does —
// see readoptSessionShimWithinLivenessWindow.
//
// It is the ONLY producer of readoptionWindowExhausted, which is what makes
// "fires exactly once per exhausted window" a property of the code shape rather
// than of a flag every exit has to remember to set.
func (d *Daemon) sessionShimWindowExhausted(
	registry *sessionshim.Registry,
	cfg SessionShimConfig,
	id sessionshim.Identity,
	hello shimwire.Hello,
	deadline time.Time,
) sessionShimReadoptionDisposition {
	if d.shims.recoveryCtx.Err() != nil {
		return readoptionShutdown
	}
	if !sessionShimIncarnationStillLive(registry, id, hello.ShimID, hello.ProcessEpoch) {
		return readoptionLineageGone
	}
	slog.Warn("session shim: the re-adoption window ended with the shim still observable",
		"session", id.String(), "deadline", deadline)
	if cfg.OnReadoptionWindowExhausted != nil {
		ctx, cancel := context.WithTimeout(d.shims.recoveryCtx, cfg.callbackTimeout())
		cfg.OnReadoptionWindowExhausted(ctx, id)
		cancel()
	}
	if d.shims.recoveryCtx.Err() != nil {
		return readoptionShutdown
	}
	return readoptionWindowExhausted
}

// isSessionShimDecisiveRelease reports whether a re-adoption failure is positive
// evidence the session should end rather than silence to hold through. Only a
// decisive, authenticated released answer and an expired credential qualify: a
// timeout, 5xx, connection refused, relay draining, or any other refusal the
// carrier never examined carries no fact about the lineage, so a continued
// window or a fixed-attempt hold keeps retrying through it. Recorded-evidence
// conflicts are classified by the caller before this runs and never reach it.
func isSessionShimDecisiveRelease(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrSessionShimLineageReleased) || errors.Is(err, ErrSessionShimCredentialExpired)
}

// holdFixedAttemptsPastBudget retries indefinitely with capped backoff and a
// running orphan keepalive while the composing layer holds the lineage past
// its spent attempt budget. It is the fixed-mode half of the outage hold: the
// budgeted attempts are spent, but the harness is healthy and the control
// plane has offered no positive evidence the session should end, so the
// lineage stays adopted, the keepalive keeps extending the shim's clock, and
// harness output stays buffered on the host and locally observable until the
// carrier returns, the lineage is released, or an explicit stop, shutdown, or
// credential expiry ends the hold. The keepalive is gated on the same held-
// past-window conjunction as a continued window, so the moment the composing
// layer lets go the extensions stop at once and the lineage is withdrawn.
func (d *Daemon) holdFixedAttemptsPastBudget(registry *sessionshim.Registry, cfg SessionShimConfig, policy SessionShimReadoptionPolicy, id sessionshim.Identity, lost adoptedShim, hello shimwire.Hello, firstAttempt int) sessionShimReadoptionOutcome {
	stopKeepalive := d.startSessionShimOrphanKeepaliveWhile(registry, cfg, id, hello, func(ctx context.Context) bool {
		return d.sessionShimReadoptionHeldPastWindow(ctx, cfg, id)
	})
	defer stopKeepalive()
	backoffCap := sessionShimHoldBackoffCap(policy)
	backoff := policy.Backoff
	if backoff <= 0 {
		backoff = defaultSessionShimReadoptionBackoff
	}
	if backoff > backoffCap {
		backoff = backoffCap
	}
	for attempt := firstAttempt; ; attempt++ {
		if attempt > firstAttempt {
			if !d.sleepSessionShimWindowBackoff(backoff) {
				return sessionShimReadoptionOutcome{disposition: readoptionShutdown}
			}
			if backoff *= 2; backoff > backoffCap {
				backoff = backoffCap
			}
		}
		outcome, done := d.readoptSessionShimAttempt(registry, cfg, id, lost, hello, attempt, 0)
		if done {
			if outcome.disposition == readoptionComposingReleased {
				// The attempt carries its own reason: the composing layer
				// let go. While the shim stays observable that is the
				// hold ending under the ordinary bound outcome, so it
				// reports the spent budget, the way the bounded run
				// would. A decisive released answer, an expired
				// credential, recorded conflicting evidence, a permanent
				// lineage conflict, or a vanished shim keeps its own
				// disposition whatever a predicate re-asked afterwards would
				// say.
				if sessionShimIncarnationStillLive(registry, id, hello.ShimID, hello.ProcessEpoch) {
					return sessionShimReadoptionOutcome{disposition: readoptionAttemptsSpent}
				}
				return sessionShimReadoptionOutcome{disposition: readoptionLineageGone}
			}
			return outcome
		}
		if !d.sessionShimReadoptionHeldPastWindow(d.shims.recoveryCtx, cfg, id) {
			// Only the hold ended; the shim is still there. Withdrawing it
			// under the dead-shim detail would tell the operator a carrier
			// that never came back was a harness that died, so the hold
			// ends the way the bounded budget would: the spent-budget
			// outcome. A shim that vanished with the hold still withdraws
			// as LineageGone.
			if sessionShimIncarnationStillLive(registry, id, hello.ShimID, hello.ProcessEpoch) {
				return sessionShimReadoptionOutcome{disposition: readoptionAttemptsSpent}
			}
			return sessionShimReadoptionOutcome{disposition: readoptionLineageGone}
		}
	}
}

// sleepSessionShimRecoveryBackoff uses the fixed policy clock and recovery lifetime.
func (d *Daemon) sleepSessionShimRecoveryBackoff(backoff time.Duration) bool {
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	select {
	case <-timer.C:
		return d.shims.recoveryCtx.Err() == nil
	case <-d.shims.recoveryCtx.Done():
		return false
	}
}

// sleepSessionShimWindowBackoff uses the injectable window clock and recovery lifetime.
func (d *Daemon) sleepSessionShimWindowBackoff(backoff time.Duration) bool {
	select {
	case <-d.shimAfter(backoff):
		return true
	case <-d.shims.recoveryCtx.Done():
		return false
	}
}

// startSessionShimOrphanKeepalive extends the shim's orphan clock for as long
// as the returned stop function has not been called AND the composing layer
// still holds the lineage.
//
// This is the daemon half of the amendment's obligation, and without it the
// ten-minute window is a fiction under any deadline shorter than it: the shim
// would reap its own harness mid-window and the exhaustion outcome would be
// unreachable because the incarnation was already gone. A failing keepalive is
// deliberately NOT fatal to the loop — it extends nothing, which is exactly the
// "shim becomes unobservable falls back to the orphan deadline immediately"
// behaviour the amendment asks for, and the window's own liveness gate is what
// concludes the lineage is gone.
//
// The LineageLive check on every tick is the other half of the amendment's
// "and still holds the lineage". The attempt loop checks it too, but it checks
// it once per backoff — up to a whole BackoffCap apart — and an extension sent
// after the composing layer released the lineage is exactly the extension §D8's
// inequality forbids. The keepalive is the thing holding the harness alive, so
// the keepalive is where that question has to be asked.
//
// It paces on the REAL clock, not on the daemon's injectable one, and that is
// not an inconsistency: the thing being fed is the SHIM's orphan timer, which
// is a real timer in another process. Pacing this against a clock the shim
// cannot see is how a keepalive comes to be "sent" every thirty simulated
// seconds while the shim reaps itself after ninety real ones. The window's own
// arithmetic — which is this daemon's alone — stays entirely on the injectable
// clock.
func (d *Daemon) startSessionShimOrphanKeepalive(
	registry *sessionshim.Registry,
	cfg SessionShimConfig,
	id sessionshim.Identity,
	hello shimwire.Hello,
) func() {
	return d.startSessionShimOrphanKeepaliveWhile(registry, cfg, id, hello, func(ctx context.Context) bool {
		return d.sessionShimLineageHeldContext(ctx, cfg, id)
	})
}

// startSessionShimOrphanKeepaliveWhile is startSessionShimOrphanKeepalive with
// the paced-tick predicate supplied by the window: LineageLive alone inside the
// window, and the held-past-window conjunction once it has been continued.
func (d *Daemon) startSessionShimOrphanKeepaliveWhile(
	registry *sessionshim.Registry,
	cfg SessionShimConfig,
	id sessionshim.Identity,
	hello shimwire.Hello,
	held func(context.Context) bool,
) func() {
	interval := cfg.readoptionKeepaliveInterval()
	// The observations are per WINDOW, not per daemon lifetime: "the daemon
	// extended this shim's clock" is a question about the window being asked
	// about.
	d.shims.mu.Lock()
	delete(d.shims.keepalives, id)
	d.shims.mu.Unlock()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		honoured := false
		// retry escalates from the fast probe up to the paced interval. It
		// ESCALATES rather than repeating because the two reasons a keepalive
		// goes unhonoured have opposite time constants: the benign one resolves
		// in milliseconds, and the other one — a shim binary that predates this
		// contract, which is every shim already running the first time this
		// change is rolled out — never resolves at all. Repeating the fast
		// probe held the loop at fifty exchanges a second for a whole window
		// against exactly those shims, each one taking the shim's handshake
		// lock and freezing its harness's output sequence through a round trip.
		retry := min(sessionShimKeepaliveRetryInterval, interval)
		paced := true
		for {
			if d.shims.recoveryCtx.Err() != nil {
				return
			}
			if paced {
				// The predicate is consulted on PACED ticks only. It is the
				// composing layer's answer, which in a composed deployment is a
				// control-plane query; asking it on every fast probe is how a
				// millisecond-scale fallback comes to drive a network call at
				// the same rate. A fast probe cannot extend anything the paced
				// tick before it was not already allowed to extend.
				if !held(d.shims.recoveryCtx) {
					// The composing layer let this lineage go. Stop extending
					// at once: from here the shim's own deadline governs,
					// unextended, which is what keeps the §D8 inequality true.
					slog.Warn("session shim: the composing layer released the lineage; stopping the orphan keepalive",
						"session", id.String())
					return
				}
			}
			if d.extendSessionShimOrphanDeadline(registry, id, hello) {
				honoured = true
			}
			wait := interval
			if !honoured {
				// Nothing has been honoured yet in this window. The reason
				// the FIRST probe is fast is one specific, benign race: the
				// shim arms its orphan clock from its own serve-loop teardown,
				// so a daemon that re-dials promptly can arrive before there is
				// a deadline to extend, and that resolves in milliseconds.
				// Waiting a whole interval to discover it would spend most of a
				// short deadline on it.
				//
				// The escalation is NOT a promise about how soon the first
				// honoured extension lands in general. A shim that stays
				// unextendable pushes the schedule to the cap — at the shipped
				// defaults the probes run 20, 40, 80 … 20480 ms, about 41 s in
				// total, and from there one paced 30 s interval, so the worst
				// case before a first honoured extension is roughly 1m11s. That
				// is deliberate and safe: until an extension is honoured the
				// shim is on its own unextended deadline, which is the bound
				// the amendment falls back to anyway. What the escalation buys
				// is that a shim which will never answer costs no more than one
				// that answers every time.
				wait = retry
				retry = min(retry*2, interval)
			}
			// Once the escalation has reached the configured interval the loop
			// is paced again, and the predicate resumes with it.
			paced = wait >= interval
			select {
			case <-d.shimKeepaliveAfter(wait):
			case <-stop:
				return
			case <-d.shims.recoveryCtx.Done():
				return
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// extendSessionShimOrphanDeadline sends ONE keepalive and records what the shim
// answered, reporting whether the clock was extended.
//
// The first failure of a window is logged at Warn, not Debug. A host running a
// shim binary that predates this contract answers every keepalive `malformed`,
// reaps at its plain orphan deadline mid-window, and the lineage is quarantined
// as if it had died — the daemon knows the obligation was never honoured, and
// an operator has no other way to find out.
func (d *Daemon) extendSessionShimOrphanDeadline(
	registry *sessionshim.Registry,
	id sessionshim.Identity,
	hello shimwire.Hello,
) bool {
	record, err := registry.Get(id)
	if err != nil {
		d.noteSessionShimKeepaliveRefused(id, "session shim: orphan keepalive found no discovery record", err)
		return false
	}
	ctx, cancel := context.WithTimeout(d.shims.recoveryCtx, sessionshim.DefaultKeepAliveTimeout)
	defer cancel()
	deadline, err := sessionshim.KeepAlive(ctx, record, sessionshim.KeepAliveOptions{
		ExpectedShimID:       hello.ShimID,
		ExpectedProcessEpoch: hello.ProcessEpoch,
	})
	if err != nil {
		d.noteSessionShimKeepaliveRefused(id, "session shim: orphan keepalive did not extend the deadline", err)
		return false
	}
	d.shims.mu.Lock()
	state := d.shims.keepalives[id]
	state.extensions++
	state.refusals = 0
	state.lastDeadlineUnixNano = deadline.UnixNano()
	d.shims.keepalives[id] = state
	d.shims.mu.Unlock()
	return true
}

// shimKeepaliveAfter is the keepalive's own wait. It is deliberately the REAL
// clock even when a fixture has injected one: the thing being paced against is
// the shim's orphan timer, which is a real timer in another process.
func (d *Daemon) shimKeepaliveAfter(wait time.Duration) <-chan time.Time {
	return time.After(wait)
}

// noteSessionShimKeepaliveRefused records one unhonoured keepalive and says so
// out loud the first time it happens in a window.
func (d *Daemon) noteSessionShimKeepaliveRefused(id sessionshim.Identity, msg string, err error) {
	d.shims.mu.Lock()
	state := d.shims.keepalives[id]
	state.refusals++
	first := state.refusals == 1
	extensions := state.extensions
	d.shims.keepalives[id] = state
	d.shims.mu.Unlock()
	if first {
		slog.Warn(msg, "session", id.String(), "extensionsThisWindow", extensions, "error", err)
		return
	}
	slog.Debug(msg, "session", id.String(), "error", err)
}

// sessionShimKeepaliveObservations reports what the current window's keepalive
// achieved for a lineage: honoured extensions, consecutive refusals, and the
// deadline the last honoured one re-armed to.
func (d *Daemon) sessionShimKeepaliveObservations(id sessionshim.Identity) sessionShimKeepaliveState {
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return d.shims.keepalives[id]
}

// sessionShimIncarnationStillLive answers whether the exact incarnation still
// has a live discovery record and no terminal tombstone.
func sessionShimIncarnationStillLive(registry *sessionshim.Registry, id sessionshim.Identity, shimID string, processEpoch uint64) bool {
	if _, err := registry.GetTombstoneIncarnation(id, shimID, processEpoch); err == nil {
		return false
	}
	live, err := registry.HasIncarnation(id, shimID, processEpoch)
	return err == nil && live
}

// readoptSessionShimOnce is one bounded attempt: the startup adoption pass
// filtered to this identity, then the dynamic publication the launch path runs
// after its own dial.
//
// The attempt runs under the policy's AttemptTimeout, not the dynamic
// publication timeout the launch path uses: the shim's orphan clock is already
// running and an attempt sized for a launch would spend the caller's whole
// bound on one dial.
//
// That bound is the ONLY real timer in the re-adoption path. Everything about
// the window — when it started, what remains, whether another attempt fits —
// is arithmetic over the daemon's own clock in the loop above, so an injected
// clock moves the window without moving this timeout and neither can be
// measured against the other by accident.
// readoptedAtUnixNano is the instant the installed entry records as its last
// AUTOMATIC re-adoption. The window passes "now"; an operator-driven rebind
// passes the lost entry's own value, so a repair does not spend the automatic
// budget — see RebindAdoptedSessionShim.
func (d *Daemon) readoptSessionShimOnce(
	ctx context.Context,
	registry *sessionshim.Registry,
	cfg SessionShimConfig,
	id sessionshim.Identity,
	lost adoptedShim,
	lostHello shimwire.Hello,
	readoptedAtUnixNano int64,
) error {
	ctx, cancel := context.WithTimeout(ctx, cfg.readoptionAttemptTimeout())
	defer cancel()
	opts, preparations, err := d.sessionShimAdoptOptions(registry, cfg)
	if err != nil {
		return err
	}
	opts.Filter = func(candidate sessionshim.Identity) bool { return candidate == id }
	result, err := sessionshim.Adopt(ctx, opts)
	if err != nil {
		return fmt.Errorf("session shim: re-adopt: %w", err)
	}
	if len(result.Adopted) != 1 {
		result.Close()
		if len(result.Quarantined) > 0 {
			q := result.Quarantined[0]
			if q.Cause != nil {
				return fmt.Errorf("session shim: re-adoption classified the shim %s: %w", q.Reason, q.Cause)
			}
			return fmt.Errorf("session shim: re-adoption classified the shim %s: %s", q.Reason, q.Detail)
		}
		return errors.New("session shim: re-adoption found no adoptable record")
	}
	ctrl := result.Adopted[0]
	if got := ctrl.Hello(); got.ShimID != lostHello.ShimID || got.ProcessEpoch != lostHello.ProcessEpoch {
		_ = ctrl.Close()
		return fmt.Errorf("session shim: a different incarnation answered the re-adoption (shim %q epoch %d, lost %q epoch %d)",
			got.ShimID, got.ProcessEpoch, lostHello.ShimID, lostHello.ProcessEpoch)
	}
	preparation := preparations.prepared[id]
	// The consumer and its carrier-installed latch start together (see
	// startGatedAdoptionConsumer): staging the mandatory Snapshot inside
	// OnAdoption releases a consumer parked on a durable output batch ahead
	// of the Snapshot, while the gate itself still carries the adoption
	// verdict. On evidence failure the controller close below releases the
	// parked consumer through the stream ending.
	gate, evidence, err := d.startGatedAdoptionConsumer(ctx, ctrl, preparation, preparations.hosts[id])
	if err != nil {
		_ = ctrl.Close()
		return fmt.Errorf("session shim: resolve re-adoption host: %w", err)
	}
	// Everything below is the launch path's publication, on the same barrier,
	// checkpoint, and heartbeat-barrier discipline — see launchSessionShim for
	// why each step is where it is.
	serializedPublication := cfg.OnAdoptionPublished != nil
	publicationSucceeded := !serializedPublication
	publicationCommitted := false
	ringPostActivationHeartbeat := false
	ringCorrectingHeartbeat := false
	defer func() {
		if ringPostActivationHeartbeat {
			activated := d.sessionShimActivatedScopes()
			d.ringSessionShimPostActivationHeartbeat(ctx)
			d.notifySessionShimAdoptionActivated(ctx, activated)
			return
		}
		if ringCorrectingHeartbeat {
			d.ringSessionShimHeartbeatDetached()
		}
	}()
	if serializedPublication {
		d.shims.publicationMu.Lock()
		if d.shims.dynamicPublicationFailed {
			d.shims.publicationMu.Unlock()
			evidence.SnapshotProxy.deactivate()
			gate.finish(false)
			_ = ctrl.Close()
			return errors.New("session shim: a prior dynamic adoption publication failed")
		}
		checkpoint := d.checkpointSessionShimPublication(id.OrgID)
		defer func() {
			if !publicationSucceeded {
				if publicationCommitted {
					d.shims.dynamicPublicationFailed = true
					d.restoreSessionShimHeartbeatLane(checkpoint)
				} else {
					d.rollbackSessionShimPublication(checkpoint)
				}
				ringCorrectingHeartbeat = true
			}
			d.shims.publicationMu.Unlock()
		}()
	}
	heartbeatBarrier := cfg.OnAdoptionPublished != nil && cfg.OnCarrierActivationAcknowledged != nil &&
		d.sessionShimEnabled()
	if cfg.OnAdoptionPublished != nil {
		if heartbeatBarrier {
			d.beginSessionShimRecoveryHeartbeatBarrier()
		} else {
			d.setState(StateRecovering)
		}
		d.shims.mu.Lock()
		d.shims.carrierActivationComplete = false
		d.shims.mu.Unlock()
	}
	receipt, err := d.completeSessionShimAdoption(ctx, evidence, preparation)
	evidence.SnapshotProxy.deactivate()
	if err != nil {
		d.cancelStagedSessionShimSnapshot(id)
		gate.finish(false)
		_ = ctrl.Close()
		return fmt.Errorf("session shim: durable re-adoption: %w", err)
	}
	evidence.SnapshotProxy = nil
	readopted := adoptedShim{
		controller:          ctrl,
		shimID:              ctrl.Hello().ShimID,
		handle:              lost.handle,
		spec:                lost.spec,
		launched:            lost.launched,
		adoption:            evidence,
		adoptionReceipt:     cloneSessionShimAdoptionReceipt(receipt),
		consumedRecovery:    newSessionShimConsumedRecovery(preparation, receipt),
		readoptedAtUnixNano: readoptedAtUnixNano,
		// The re-adoption ran the whole publication pipeline, so the carrier
		// binding holds again. The loss instant is carried forward: it is the
		// answer to "when was this lineage last unbound", and a re-adoption is
		// not a reason to forget it.
		carrierBound:           true,
		carrierBoundAtUnixNano: d.shimNow().UnixNano(),
		carrierLostAtUnixNano:  lost.carrierLostAtUnixNano,
	}
	if !d.installReadoptedSessionShim(id, lost.controller, readopted) {
		d.cancelStagedSessionShimSnapshot(id)
		gate.finish(false)
		_ = ctrl.Close()
		return errors.New("session shim: the lost controller is no longer the adopted entry")
	}
	batchReceipt, err := d.completeSessionShimAdoptionBatch(ctx, d.sessionShimProjectionBatch(id.OrgID, evidence.HostID))
	if err != nil {
		// Nothing durable advanced that this daemon can prove. Put the lost
		// entry back so the projection presents exactly what the receiver
		// holds — the caller's quarantine path builds its row from it — and
		// let an OUTCOME-UNKNOWN answer reach the reconciliation pass that
		// learns the committed revision through the refresher.
		d.restoreLostSessionShim(id, ctrl, lost)
		d.failPendingSessionShimActivations()
		gate.finish(false)
		_ = ctrl.Close()
		if errors.Is(err, errSessionShimAmbiguousBatchCommit) {
			d.scheduleSessionShimReconciliation(id.OrgID, sessionShimReconcileCauseAmbiguous)
		}
		return fmt.Errorf("session shim: re-adoption batch: %w", err)
	}
	publicationCommitted = true
	if err := d.updateSessionShimAdoptionRevision(id.OrgID, batchReceipt.AdoptionRevision, heartbeatBarrier); err != nil {
		d.failPendingSessionShimActivations()
		gate.finish(false)
		_ = ctrl.Close()
		return fmt.Errorf("session shim: retain re-adoption revision: %w", err)
	}
	d.shims.mu.Lock()
	if len(batchReceipt.DurableCorrelation) > 0 {
		d.shims.batchReceipts[id.OrgID] = batchReceipt
	}
	d.shims.mu.Unlock()
	gate.finish(true)
	if cfg.OnAdoptionPublished != nil {
		published := map[sessionshim.Identity]adoptedShim{id: readopted}
		if activationErr := d.activatePublishedSessionShimCarriers(ctx, published); activationErr != nil {
			// The batch is committed and the shim is adopted; only the carrier
			// did not activate. Same disposition as the launch path: keep the
			// claim and the visible capacity, withhold further claims.
			slog.Error("session shim: post-publication carrier activation failed after re-adoption",
				"session", id.String(), "error", activationErr)
			d.failPendingSessionShimActivations()
			_ = ctrl.Close()
			// This is the exact state RebindAdoptedSessionShim exists to
			// repair: adopted, live, and silent because the carrier binding
			// never completed. Marking it bound here — which the entry above
			// does by default, because every other path that installs one IS
			// bound — is what would make that state undetectable.
			if d.noteSessionShimCarrierBindLost(id, ctrl) {
				d.raiseSessionShimCarrierBindLost(cfg, id)
			}
			return nil
		}
		if !heartbeatBarrier {
			d.setState(StateRunning)
		}
	}
	publicationSucceeded = true
	ringPostActivationHeartbeat = heartbeatBarrier
	if !heartbeatBarrier {
		// No barrier was raised, but the batch still advanced the receiver's
		// revision and demoted its readiness until a beat re-attests it.
		d.ringSessionShimHeartbeatDetached()
	}
	return nil
}

// installReadoptedSessionShim swaps the re-adopted controller in for the lost
// one, under the lock, only while the lost one is still the adopted entry and
// the daemon has not released its shims. The correlation for the incarnation
// is replaced — same shim id and process epoch, new generation and receipt —
// and the durable forwarded cursor is seeded from the new controller's resume
// point exactly as the startup pass seeds it.
func (d *Daemon) installReadoptedSessionShim(id sessionshim.Identity, lost *sessionshim.Controller, entry adoptedShim) bool {
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	if d.shims.reconcileStopped {
		return false
	}
	current, ok := d.shims.adopted[id]
	if !ok || current.controller != lost {
		return false
	}
	d.shims.adopted[id] = entry
	d.shims.correlations[shimIncarnationFor(entry.adoption)] = sessionShimAdoptionCorrelation{
		evidence: entry.adoption,
		receipt:  cloneSessionShimAdoptionReceipt(entry.adoptionReceipt),
	}
	if resumeFrom := entry.controller.ResumeFrom(); resumeFrom > 0 {
		if durableBeforeAdoption := resumeFrom - 1; durableBeforeAdoption > d.shims.forwarded[id] {
			d.shims.forwarded[id] = durableBeforeAdoption
		}
	}
	return true
}

// restoreLostSessionShim puts the lost entry back after a re-adoption whose
// batch did not commit, so the projection presents what the receiver holds.
func (d *Daemon) restoreLostSessionShim(id sessionshim.Identity, readopted *sessionshim.Controller, lost adoptedShim) {
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	current, ok := d.shims.adopted[id]
	if !ok || current.controller != readopted {
		return
	}
	d.shims.adopted[id] = lost
	d.shims.correlations[shimIncarnationFor(lost.adoption)] = sessionShimAdoptionCorrelation{
		evidence: lost.adoption,
		receipt:  cloneSessionShimAdoptionReceipt(lost.adoptionReceipt),
	}
}
