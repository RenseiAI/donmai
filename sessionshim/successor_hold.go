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
// it exited, crashed or gave up — the hold lapses one deadline after its last
// renewal and the ordinary reap runs, so an abandoned session is still bounded.
//
// Expiry, renewal and controller installation are decided under s.mu, so
// exactly one of them wins each race: a renewal that loses to an expiry is
// refused, an expiry that loses to a renewal is fenced by the episode the
// renewal advanced, and a controller installation revokes both.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/RenseiAI/donmai/shimwire"
)

var (
	// ErrHoldSuperseded reports that the shim honours a hold from a successor
	// with a higher epoch. The caller is no longer the successor for this
	// lineage and must stop holding and not adopt it.
	ErrHoldSuperseded = errors.New("sessionshim: successor hold superseded")

	// ErrHoldUnsupported reports a shim that predates successor holds: it
	// refused the hold field as malformed. The caller falls back to a plain
	// orphan keepalive, which extends the deadline but cannot defer expiry.
	ErrHoldUnsupported = errors.New("sessionshim: shim does not support successor holds")
)

// orphanHold is the hold a shim honours in its current orphan episode.
type orphanHold struct {
	holderID string
	epoch    int64
	since    time.Time
	until    time.Time
	// warned records that the prolonged-hold warning was logged once.
	warned bool
}

// HoldOptions identifies the successor placing a hold.
type HoldOptions struct {
	KeepAliveOptions
	// HolderID is the successor's controller id, for diagnostics and to keep
	// one holder's since-instant across renewals.
	HolderID string
	// HolderEpoch orders competing successors; higher wins. A daemon uses its
	// start instant in Unix nanoseconds.
	HolderEpoch int64
}

// HoldResult is what the shim reported for one hold exchange.
type HoldResult struct {
	// Hello is the shim's authenticated Hello on this exchange: session,
	// process epoch and the controller generation it last committed.
	Hello shimwire.Hello
	// Deadline is the instant the shim re-armed its deadline to. Zero after a
	// cancel.
	Deadline time.Time
	// HeldSince is when this holder's hold began.
	HeldSince time.Time
	// Cancelled reports that the shim accepted a cancel and is reaping.
	Cancelled bool
}

// HoldOrphan places or renews a successor hold on one orphaned shim.
//
// Errors: ErrHoldSuperseded when a newer successor holds the lineage;
// ErrHoldUnsupported for a shim that predates holds; ErrKeepAliveRefused when
// the shim is not orphaned (a controller is attached, or its deadline already
// fired); ErrKeepAliveUnobservable when the shim cannot be reached.
func HoldOrphan(ctx context.Context, rec Record, opts HoldOptions) (HoldResult, error) {
	return exchangeHold(ctx, rec, opts, false)
}

// CancelHeldOrphan ends one orphaned shim's episode and reaps its harness at
// once. It is the local cancellation path for a session no daemon can adopt
// yet: a cancel only ever narrows, so it needs no authority beyond the
// same-uid local socket every orphan exchange already authenticates.
func CancelHeldOrphan(ctx context.Context, rec Record, opts HoldOptions) (HoldResult, error) {
	return exchangeHold(ctx, rec, opts, true)
}

func exchangeHold(ctx context.Context, rec Record, opts HoldOptions, cancel bool) (HoldResult, error) {
	if opts.HolderID == "" || opts.HolderEpoch <= 0 {
		return HoldResult{}, fmt.Errorf("%w: hold needs a holder id and a positive epoch", ErrKeepAliveRefused)
	}
	answer, hello, err := exchangeOrphanBeat(ctx, rec, opts.KeepAliveOptions, shimwire.HeartbeatMsg{
		Phase: shimwire.PhaseOrphaned,
		Hold:  &shimwire.OrphanHold{HolderID: opts.HolderID, HolderEpoch: opts.HolderEpoch, Cancel: cancel},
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
			}
		}
		return result, err
	}
	if answer.Hold == nil {
		return result, fmt.Errorf("%w: shim answered a hold without echoing it", ErrKeepAliveRefused)
	}
	if answer.Hold.HolderID != opts.HolderID || answer.Hold.HolderEpoch != opts.HolderEpoch {
		return result, fmt.Errorf("%w: shim honours holder %q epoch %d", ErrHoldSuperseded,
			answer.Hold.HolderID, answer.Hold.HolderEpoch)
	}
	if answer.Hold.HeldSinceUnixNano != 0 {
		result.HeldSince = time.Unix(0, answer.Hold.HeldSinceUnixNano)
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
	if req.HolderID == "" || req.HolderEpoch <= 0 || req.HeldSinceUnixNano != 0 {
		_ = sendError(w, shimwire.CodeMalformed, "hold needs a holder id and a positive epoch")
		return errOrphanKeepaliveServed
	}
	if req.Cancel {
		return s.serveHoldCancel(w, req)
	}
	deadline, since, code, detail := s.renewHold(req)
	if code != "" {
		_ = sendError(w, code, detail)
		return errOrphanKeepaliveServed
	}
	if err := writeTyped(w, shimwire.TypeHeartbeat, func() ([]byte, error) {
		return shimwire.EncodeHeartbeat(shimwire.HeartbeatMsg{
			Phase:            shimwire.PhaseOrphaned,
			OrphanDeadlineAt: deadline.UnixNano(),
			Hold: &shimwire.OrphanHold{
				HolderID: req.HolderID, HolderEpoch: req.HolderEpoch,
				HeldSinceUnixNano: since.UnixNano(),
			},
		})
	}); err != nil {
		return fmt.Errorf("sessionshim: answer successor hold: %w", err)
	}
	return errOrphanKeepaliveServed
}

// holdEligibleLocked reports why this shim cannot honour a hold from req, or
// "" when it can. s.mu must be held.
func (s *Shim) holdEligibleLocked(req shimwire.OrphanHold) (shimwire.ErrorCode, string) {
	if s.ctrl != nil || s.phase != shimwire.PhaseOrphaned || s.orphanTimer == nil || s.orphanExpiring {
		return shimwire.CodePhaseUnknown, "hold outside an armed orphan deadline"
	}
	if s.hold != nil && req.HolderEpoch < s.hold.epoch {
		return shimwire.CodeStaleGeneration, "a newer successor holds this session"
	}
	return "", ""
}

// renewHold places or renews req's hold and re-arms the deadline in a fresh
// episode, so a firing of the previous timer that is already waiting on s.mu
// is fenced out rather than reaping a harness that is still held.
func (s *Shim) renewHold(req shimwire.OrphanHold) (time.Time, time.Time, shimwire.ErrorCode, string) {
	s.mu.Lock()
	if code, detail := s.holdEligibleLocked(req); code != "" {
		s.mu.Unlock()
		return time.Time{}, time.Time{}, code, detail
	}
	now := s.now()
	if s.hold == nil || s.hold.holderID != req.HolderID || s.hold.epoch != req.HolderEpoch {
		s.hold = &orphanHold{holderID: req.HolderID, epoch: req.HolderEpoch, since: now}
	}
	hold := s.hold
	hold.until = now.Add(s.orphan.Deadline)
	prolonged := !hold.warned && now.Sub(hold.since) >= s.orphan.Deadline
	if prolonged {
		hold.warned = true
	}
	s.orphanTimer.Stop()
	s.orphanEpisode++
	episode := s.orphanEpisode
	s.orphanTimer = s.afterFunc(s.orphan.Deadline, func() { s.onOrphanDeadline(episode) })
	since, until := hold.since, hold.until
	s.mu.Unlock()
	if prolonged {
		// Surface a prolonged hold: the harness has outlived the deadline it
		// would have reaped at because a successor is still waiting for its
		// control plane. It stays pending until adoption, cancel or lapse.
		s.logger.Warn("sessionshim: harness kept past its orphan deadline by a pending successor",
			"session", s.id.String(), "shim", s.shimID, "holder", req.HolderID, "heldSince", since)
	}
	if err := s.publishOrphanRecord(episode, until); err != nil {
		s.logger.Warn("sessionshim: republish record on successor hold", "session", s.id.String(), "error", err)
	}
	return until, since, "", ""
}

// serveHoldCancel ends the orphan episode at a local cancel and reaps. It
// takes the same linearization point as a firing deadline, so a cancel and a
// controller installation cannot both win.
func (s *Shim) serveHoldCancel(w *shimwire.Writer, req shimwire.OrphanHold) error {
	s.mu.Lock()
	if code, detail := s.holdEligibleLocked(req); code != "" {
		s.mu.Unlock()
		_ = sendError(w, code, detail)
		return errOrphanKeepaliveServed
	}
	var since time.Time
	if s.hold != nil {
		since = s.hold.since
	}
	s.orphanTimer.Stop()
	s.orphanTimer = nil
	s.orphanEpisode++
	s.orphanExpiring = true
	s.hold = nil
	s.mu.Unlock()
	s.logger.Warn("sessionshim: held orphan cancelled locally; reaping harness process group",
		"session", s.id.String(), "shim", s.shimID, "holder", req.HolderID)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), s.orphan.TerminationGrace+5*time.Second)
		defer cancel()
		if err := s.Terminate(ctx); err != nil {
			s.logger.Error("sessionshim: cancelled orphan termination", "session", s.id.String(), "error", err)
		}
	}()
	answer := &shimwire.OrphanHold{HolderID: req.HolderID, HolderEpoch: req.HolderEpoch}
	if !since.IsZero() {
		answer.HeldSinceUnixNano = since.UnixNano()
	}
	if err := writeTyped(w, shimwire.TypeHeartbeat, func() ([]byte, error) {
		return shimwire.EncodeHeartbeat(shimwire.HeartbeatMsg{Phase: shimwire.PhaseExited, Hold: answer})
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
