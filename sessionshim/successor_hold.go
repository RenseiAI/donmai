package sessionshim

// successor_hold.go — keeping an orphaned harness alive while a local
// successor daemon waits for authority to adopt it.
//
// The orphan deadline (§D8) starts when the old controller disconnects. During
// a daemon replacement the successor spends part of that budget launching, and
// then has to reach its control plane before it may adopt anything. A slow
// control plane used to cost every live harness its work: the deadline fired
// while the successor was still waiting, although the successor could see the
// shim and nothing was wrong with the session.
//
// A hold separates "a local daemon is here and intends to adopt" from "a
// daemon has authority". The successor places a hold as soon as it starts,
// before any network call, and renews it while it waits. A held deadline
// re-arms instead of reaping. The hold carries no generation, credential or
// controller authority: it cannot write input, it cannot adopt, and it ends
// the moment a controller is installed. When the successor stops renewing —
// it exited, crashed, gave up, or reached its hold ceiling — the hold lapses
// one deadline after its last renewal and the ordinary reap runs.
//
// How long a successor may keep renewing is the successor's decision (the
// hold ceiling, measured from OrphanedSince). The shim reports the instant it
// lost its controller so every successor measures the same ceiling.
//
// Expiry, renewal, cancel and controller installation are decided under s.mu,
// so exactly one of them wins each race: a renewal that loses to an expiry is
// refused, an expiry that loses to a renewal is fenced by the episode the
// renewal advanced, and a controller installation revokes all of them.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/RenseiAI/donmai/shimwire"
)

var (
	// ErrHoldSuperseded reports that the shim honours a newer successor's
	// hold. The caller is no longer the successor for this lineage and must
	// stop holding and not adopt it.
	ErrHoldSuperseded = errors.New("sessionshim: successor hold superseded")

	// ErrHoldUnsupported reports a shim that predates successor holds: it
	// refused the hold field as malformed. The caller falls back to a plain
	// orphan keepalive, which extends the deadline but cannot defer expiry.
	ErrHoldUnsupported = errors.New("sessionshim: shim does not support successor holds")

	// ErrHoldCeilingReached reports that the shim refused a hold because its
	// ceiling has passed since the shim lost its controller. Nothing extends
	// the harness further; the current deadline (or an earlier hold's) runs
	// out as usual.
	ErrHoldCeilingReached = errors.New("sessionshim: successor hold ceiling reached")
)

// orphanHold is the hold a shim honours in its current orphan episode.
type orphanHold struct {
	holderID   string
	generation uint64
	since      time.Time
	until      time.Time
	// warned records that the prolonged-hold warning was logged once.
	warned bool
}

// HoldOptions identifies the successor placing a hold.
type HoldOptions struct {
	KeepAliveOptions
	// HolderID is the successor's controller id, for diagnostics.
	HolderID string
	// HolderGeneration is the generation this shim assigned the caller on an
	// earlier exchange, or zero to place a new hold. The newest holder wins.
	HolderGeneration uint64
	// Reason is logged by the shim on a cancel.
	Reason string
	// Ceiling, when positive, is how long after losing its controller the
	// shim may still place or renew this hold. Zero places no ceiling.
	Ceiling time.Duration
}

// HoldResult is what the shim reported for one hold exchange.
type HoldResult struct {
	// Hello is the shim's authenticated Hello on this exchange: session,
	// workload, process epoch and the controller generation it last committed.
	Hello shimwire.Hello
	// Generation is the holder generation the shim honours for the caller;
	// present it on every later renewal or cancel.
	Generation uint64
	// Deadline is the instant the shim re-armed its deadline to. Zero after a
	// cancel.
	Deadline time.Time
	// HeldSince is when this holder's hold began.
	HeldSince time.Time
	// OrphanedSince is when the shim lost its controller. Zero from a shim
	// that does not report it.
	OrphanedSince time.Time
	// Cancelled reports that the shim accepted a cancel and is reaping.
	Cancelled bool
}

// HoldOrphan places or renews a successor hold on one orphaned shim.
//
// Errors: ErrHoldSuperseded when a newer successor holds the lineage. If the shim
// named that holder, the result has its Generation and HeldSince;
// ErrHoldUnsupported for a shim that predates holds; ErrKeepAliveRefused when
// the shim is not orphaned (a controller is attached, or its deadline already
// fired); ErrKeepAliveUnobservable when the shim cannot be reached.
func HoldOrphan(ctx context.Context, rec Record, opts HoldOptions) (HoldResult, error) {
	return exchangeHold(ctx, rec, opts, false)
}

// CancelHeldOrphan ends one orphaned shim's episode and reaps its harness at
// once. It is the local cancellation path for a session no daemon can adopt
// yet: a cancel only ever narrows, so it needs no authority beyond the
// same-uid local socket every orphan exchange already authenticates. A cancel
// presenting a generation older than the honoured hold is refused.
func CancelHeldOrphan(ctx context.Context, rec Record, opts HoldOptions) (HoldResult, error) {
	return exchangeHold(ctx, rec, opts, true)
}

func exchangeHold(ctx context.Context, rec Record, opts HoldOptions, cancel bool) (HoldResult, error) {
	if opts.HolderID == "" || opts.Ceiling < 0 {
		return HoldResult{}, fmt.Errorf("%w: hold needs a holder id and a non-negative ceiling", ErrKeepAliveRefused)
	}
	answer, hello, err := exchangeOrphanBeat(ctx, rec, opts.KeepAliveOptions, shimwire.HeartbeatMsg{
		Phase: shimwire.PhaseOrphaned,
		Hold: &shimwire.OrphanHold{
			HolderID: opts.HolderID, HolderGeneration: opts.HolderGeneration,
			Cancel: cancel, Reason: opts.Reason, CeilingNanos: int64(opts.Ceiling),
		},
	})
	result := HoldResult{Hello: hello}
	if err != nil {
		var refusal *orphanBeatRefusal
		if errors.As(err, &refusal) {
			switch refusal.code {
			case shimwire.CodeStaleGeneration:
				return result, fmt.Errorf("%w: %s", ErrHoldSuperseded, refusal.detail)
			case shimwire.CodeMalformed:
				return result, fmt.Errorf("%w: %w", ErrHoldUnsupported, err)
			case shimwire.CodeTimeout:
				return result, fmt.Errorf("%w: %s", ErrHoldCeilingReached, refusal.detail)
			}
		}
		return result, err
	}
	if answer.Hold == nil {
		return result, fmt.Errorf("%w: shim answered a hold without echoing it", ErrKeepAliveRefused)
	}
	result.Generation = answer.Hold.HolderGeneration
	if answer.Hold.HeldSinceUnixNano != 0 {
		result.HeldSince = time.Unix(0, answer.Hold.HeldSinceUnixNano)
	}
	// The shim refuses a stale generation itself. A newer one for the same holder
	// means that a controller ended the earlier hold and is gone again.
	if answer.Hold.HolderID != opts.HolderID || answer.Hold.HolderGeneration < opts.HolderGeneration {
		return result, fmt.Errorf("%w: shim honours holder %q generation %d", ErrHoldSuperseded,
			answer.Hold.HolderID, answer.Hold.HolderGeneration)
	}
	if answer.Hold.OrphanedSinceUnixNano != 0 {
		result.OrphanedSince = time.Unix(0, answer.Hold.OrphanedSinceUnixNano)
	}
	if cancel {
		if answer.Phase != shimwire.PhaseExited {
			return result, fmt.Errorf("%w: cancel answered phase %q", ErrKeepAliveRefused, answer.Phase)
		}
		result.Cancelled = true
		return result, nil
	}
	if answer.Phase != shimwire.PhaseOrphaned || answer.OrphanDeadlineAt == 0 {
		return result, fmt.Errorf("%w: hold answered phase %q without a deadline", ErrKeepAliveRefused, answer.Phase)
	}
	result.Deadline = time.Unix(0, answer.OrphanDeadlineAt)
	return result, nil
}

// serveOrphanHold answers one hold or cancel on a connection that offered a
// Heartbeat carrying a hold where a Welcome belongs.
func (s *Shim) serveOrphanHold(w *shimwire.Writer, req shimwire.OrphanHold) error {
	if s.refuseHolds {
		// Test seam: answer exactly as a shim that predates holds does.
		_ = sendError(w, shimwire.CodeMalformed, "keepalive did not decode")
		return errOrphanKeepaliveServed
	}
	if req.HolderID == "" || req.CeilingNanos < 0 || req.HeldSinceUnixNano != 0 || req.OrphanedSinceUnixNano != 0 {
		_ = sendError(w, shimwire.CodeMalformed, "hold needs a holder id, a non-negative ceiling and no answer fields")
		return errOrphanKeepaliveServed
	}
	if req.Cancel {
		return s.serveHoldCancel(w, req)
	}
	answer, deadline, code, detail := s.renewHold(req)
	if code != "" {
		_ = sendError(w, code, detail)
		return errOrphanKeepaliveServed
	}
	if err := writeTyped(w, shimwire.TypeHeartbeat, func() ([]byte, error) {
		return shimwire.EncodeHeartbeat(shimwire.HeartbeatMsg{
			Phase:            shimwire.PhaseOrphaned,
			OrphanDeadlineAt: deadline.UnixNano(),
			Hold:             &answer,
		})
	}); err != nil {
		return fmt.Errorf("sessionshim: answer successor hold: %w", err)
	}
	return errOrphanKeepaliveServed
}

// holdEligibleLocked reports why this shim cannot honour req, or "" when it
// can. s.mu must be held.
func (s *Shim) holdEligibleLocked(req shimwire.OrphanHold) (shimwire.ErrorCode, string) {
	if s.ctrl != nil || s.phase != shimwire.PhaseOrphaned || s.orphanTimer == nil || s.orphanExpiring {
		return shimwire.CodePhaseUnknown, "hold outside an armed orphan deadline"
	}
	if req.HolderGeneration == 0 || s.hold == nil {
		// A new holder always wins: successors start one after another, so
		// the one arriving now is the newest.
		return "", ""
	}
	if req.HolderGeneration != s.hold.generation {
		return shimwire.CodeStaleGeneration, "a newer successor holds this session"
	}
	return "", ""
}

// holdAnswerLocked renders the honoured hold for an answer. s.mu must be held.
func (s *Shim) holdAnswerLocked() shimwire.OrphanHold {
	answer := shimwire.OrphanHold{}
	if s.hold != nil {
		answer.HolderID = s.hold.holderID
		answer.HolderGeneration = s.hold.generation
		answer.HeldSinceUnixNano = s.hold.since.UnixNano()
	}
	if !s.orphanedAt.IsZero() {
		answer.OrphanedSinceUnixNano = s.orphanedAt.UnixNano()
	}
	return answer
}

// renewHold places or renews req's hold and re-arms the deadline in a fresh
// episode, so a firing of the previous timer that is already waiting on s.mu
// is fenced out rather than reaping a harness that is still held.
func (s *Shim) renewHold(req shimwire.OrphanHold) (shimwire.OrphanHold, time.Time, shimwire.ErrorCode, string) {
	s.mu.Lock()
	if code, detail := s.holdEligibleLocked(req); code != "" {
		s.mu.Unlock()
		return shimwire.OrphanHold{}, time.Time{}, code, detail
	}
	now := s.now()
	if req.CeilingNanos > 0 && !now.Before(s.orphanedAt.Add(time.Duration(req.CeilingNanos))) {
		// The ceiling is checked here, under s.mu and on the shim's clock, so
		// no successor — however late it starts — extends a harness past it.
		s.mu.Unlock()
		return shimwire.OrphanHold{}, time.Time{}, shimwire.CodeTimeout, "hold ceiling reached"
	}
	// Commit the exact deadline before changing the timer or holder. Rename
	// survives a process crash. Power-loss durability follows at full sync.
	until := now.Add(s.orphan.Deadline)
	if err := s.stageHoldLocked(until); err != nil {
		s.mu.Unlock()
		s.logger.Warn("sessionshim: publish pending hold", "error", err)
		return shimwire.OrphanHold{}, time.Time{}, shimwire.CodeInternal, "cannot publish hold deadline"
	}
	if req.HolderGeneration == 0 || s.hold == nil {
		s.holdGeneration++
		s.hold = &orphanHold{holderID: req.HolderID, generation: s.holdGeneration, since: now}
	}
	hold := s.hold
	hold.until = until
	prolonged := !hold.warned && now.Sub(s.orphanedAt) >= s.orphan.Deadline
	if prolonged {
		hold.warned = true
	}
	s.orphanTimer.Stop()
	s.orphanEpisode++
	episode := s.orphanEpisode
	s.orphanTimer = s.afterFunc(until.Sub(s.now()), func() { s.onOrphanDeadline(episode) })
	answer := s.holdAnswerLocked()
	orphanedAt := s.orphanedAt
	s.mu.Unlock()
	if prolonged {
		// Surface a prolonged hold: the harness has outlived the deadline it
		// would have reaped at because a successor is still waiting for its
		// control plane. It stays pending until adoption, cancel or lapse.
		s.logger.Warn("sessionshim: harness kept past its orphan deadline by a pending successor",
			"session", s.id.String(), "shim", s.shimID, "holder", req.HolderID, "orphanedSince", orphanedAt)
	}
	return answer, until, "", ""
}

func (s *Shim) stageHoldLocked(until time.Time) error {
	name := holdName(s.id, s.shimID, s.epoch)
	if until.UnixNano() <= 0 {
		return ErrRecordInvalid
	}
	if err := s.registry.replace(name, fmt.Appendf(nil, "%019d", until.UnixNano()), false); err != nil {
		return err
	}
	if !s.holdFlushQueued {
		s.holdFlushQueued = true
		go s.flushHold()
	}
	return nil
}

// At most one flush waits behind a slow record writer. Snapshot the newest
// renewal only after acquiring recordMu, in the same order as adoption.
func (s *Shim) flushHold() {
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	s.mu.Lock()
	s.holdFlushQueued = false
	if s.hold == nil || s.orphanExpiring || s.phase != shimwire.PhaseOrphaned {
		s.mu.Unlock()
		return
	}
	episode, until := s.orphanEpisode, s.hold.until
	s.mu.Unlock()
	if err := s.publishRecordWithDeadlineLocked(until); err != nil {
		s.logger.Warn("sessionshim: republish record on successor hold", "session", s.id.String(), "error", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if episode == s.orphanEpisode && s.hold != nil && s.hold.until.Equal(until) {
		s.clearPendingHoldLocked()
	}
}

func (s *Shim) clearPendingHoldLocked() {
	root, err := s.registry.openRoot()
	if err == nil {
		defer func() { _ = root.Close() }()
		err = removeHold(root, s.id, s.shimID, s.epoch)
	}
	if err != nil {
		s.logger.Warn("sessionshim: clear pending hold", "error", err)
	}
}

// serveHoldCancel ends the orphan episode at a local cancel and reaps. It
// takes the same linearization point as a firing deadline, so a cancel and a
// controller installation cannot both win. A headless run reaped this way
// records the orphaned terminal cause, like an expired deadline.
func (s *Shim) serveHoldCancel(w *shimwire.Writer, req shimwire.OrphanHold) error {
	s.mu.Lock()
	if code, detail := s.holdEligibleLocked(req); code != "" {
		s.mu.Unlock()
		_ = sendError(w, code, detail)
		return errOrphanKeepaliveServed
	}
	answer := s.holdAnswerLocked()
	answer.HolderID = req.HolderID
	answer.HolderGeneration = req.HolderGeneration
	s.orphanTimer.Stop()
	s.orphanTimer = nil
	s.orphanEpisode++
	s.orphanExpiring = true
	s.hold = nil
	s.mu.Unlock()
	s.logger.Warn("sessionshim: held orphan cancelled locally; reaping harness process group",
		"session", s.id.String(), "shim", s.shimID, "holder", req.HolderID, "reason", req.Reason)
	go s.besideNoMove(func() {
		ctx, cancel := context.WithTimeout(context.Background(), s.orphan.TerminationGrace+5*time.Second)
		defer cancel()
		if err := s.Terminate(ctx); err != nil {
			s.logger.Error("sessionshim: cancelled orphan termination", "session", s.id.String(), "error", err)
		}
	})()
	if err := writeTyped(w, shimwire.TypeHeartbeat, func() ([]byte, error) {
		return shimwire.EncodeHeartbeat(shimwire.HeartbeatMsg{Phase: shimwire.PhaseExited, Hold: &answer})
	}); err != nil {
		return fmt.Errorf("sessionshim: answer hold cancel: %w", err)
	}
	return errOrphanKeepaliveServed
}

// deferExpiryForHoldLocked re-arms a firing deadline to the hold's own expiry
// when a renewed hold is still live, and reports whether it did. A hold that
// has not been renewed within one deadline has lapsed and does not defer.
// s.mu must be held.
func (s *Shim) deferExpiryForHoldLocked() bool {
	if s.hold == nil {
		return false
	}
	now := s.now()
	if !now.Before(s.hold.until) {
		s.logger.Warn("sessionshim: successor hold lapsed without renewal",
			"session", s.id.String(), "holder", s.hold.holderID, "heldSince", s.hold.since)
		return false
	}
	if s.orphanTimer != nil {
		s.orphanTimer.Stop()
	}
	s.orphanEpisode++
	episode := s.orphanEpisode
	s.orphanTimer = s.afterFunc(s.hold.until.Sub(now), func() { s.onOrphanDeadline(episode) })
	return true
}
