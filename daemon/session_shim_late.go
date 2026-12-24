package daemon

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// session_shim_late.go — sessions whose shim did not answer when the daemon
// started.
//
// The startup pass does not wait for a shim that does not answer: every other
// session of the host would wait with it. It publishes such a session as
// quarantined, unreachable, with an unknown generation. When the setup is finished,
// the daemon asks each of these shims again, holds the ones that answer, and adopts
// each as soon as it can:
//
//	setup running    the session is quarantined, and its hold is renewed if it has one
//	setup finished   the shim is asked until it answers, the hold ends or the session
//	                 is over
//	shim answers     the session takes its turn (session_shim_turn.go) and runs the
//	                 re-adoption of a lost session, which publishes it as adopted
//
// The same rules as during the start keep a session from having two daemons: one
// that a newer daemon holds or controls is left to it.

// sessionShimLatePauseMax caps the pause between two questions, or between two
// attempts to adopt.
const sessionShimLatePauseMax = 5 * time.Second

// adoptUnansweredSessionShims hands every session that the startup pass left
// without an answer to its own adoption. It is called once the setup is finished,
// because an adoption publishes a revision that would refuse the heartbeat which
// finishes it.
func (d *Daemon) adoptUnansweredSessionShims() {
	if d.shims == nil {
		return
	}
	d.shims.mu.Lock()
	unanswered := d.shims.unanswered
	d.shims.unanswered = nil
	d.shims.mu.Unlock()
	previous := d.currentSessionShimHold()
	unanswered = slices.DeleteFunc(unanswered, func(rec sessionshim.Record) bool {
		return previous.lostSession(rec.Identity())
	})
	if len(unanswered) == 0 {
		return
	}
	registry, err := d.sessionShimRegistry()
	if err != nil {
		slog.Warn("session shim: sessions whose shim did not answer cannot be adopted later", "error", err)
		return
	}
	h := d.holdLateSessionShims(registry, previous, unanswered)
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	if d.shims.reconcileStopped {
		return
	}
	var late sync.WaitGroup
	for _, rec := range unanswered {
		late.Go(func() { h.adoptWhenAnswered(rec) })
	}
	d.shims.wg.Go(func() {
		late.Wait()
		h.release()
	})
}

// holdLateSessionShims replaces the hold in effect with one over records alone. It
// keeps what the previous one knows about them.
func (d *Daemon) holdLateSessionShims(
	registry *sessionshim.Registry, previous *sessionShimSuccessorHold, records []sessionshim.Record,
) *sessionShimSuccessorHold {
	previous.quiesce()
	h := newSessionShimSuccessorHold(d, registry, d.sessionShimConfig())
	h.replaces, h.late = true, true
	close(h.done) // Each session renews its own hold.
	d.shims.adoptingHeld.Store(false)
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	if previous != nil {
		h.holder = previous.holder
		maps.Copy(h.lost, previous.lost)
		maps.Copy(h.asked, previous.asked)
		previous.released = true
	}
	late := make(map[sessionshim.Identity]bool, len(records))
	for _, rec := range records {
		id := rec.Identity()
		late[id] = true
		h.inDoubt(id)
		if _, held := d.shims.pendingHolds[id]; !held {
			h.unplaced[id] = sessionShimUnplacedHold{record: rec}
		}
	}
	maps.DeleteFunc(d.shims.pendingHolds, func(id sessionshim.Identity, _ sessionShimPendingHold) bool { return !late[id] })
	d.shims.successorHold = h
	return h
}

// lateSessionShimState is what a daemon knows about the hold of a late session.
type lateSessionShimState int

const (
	// lateGone: nothing is left to adopt here.
	lateGone lateSessionShimState = iota
	// lateSilent: the shim owes an answer.
	lateSilent
	// lateRefused: the shim still sees a controller.
	lateRefused
	// lateHeld: this daemon holds the session.
	lateHeld
)

func (h *sessionShimSuccessorHold) lateState(id sessionshim.Identity) lateSessionShimState {
	h.d.shims.mu.RLock()
	defer h.d.shims.mu.RUnlock()
	if p, held := h.d.shims.pendingHolds[id]; held {
		if p.unanswered {
			return lateSilent
		}
		return lateHeld
	}
	u, unplaced := h.unplaced[id]
	switch {
	case !unplaced:
		return lateGone
	case u.refused:
		return lateRefused
	default:
		return lateSilent
	}
}

// sessionShimLateLimits measures how long the attempts to adopt a late session have
// failed, and how long its shim has refused a hold without a break. The time in
// which the shim is silent again counts for neither.
type sessionShimLateLimits struct {
	state                            lateSessionShimState
	since, failedSince, refusedSince time.Time
}

// enter notes the state of the session at now.
func (l *sessionShimLateLimits) enter(state lateSessionShimState, now time.Time) {
	if l.state == lateSilent && !l.failedSince.IsZero() {
		l.failedSince = l.failedSince.Add(now.Sub(l.since))
	}
	switch {
	case state != lateRefused:
		l.refusedSince = time.Time{}
	case l.refusedSince.IsZero():
		l.refusedSince = now
	}
	l.state, l.since = state, now
}

// failed notes a failed attempt and returns how long they have failed.
func (l *sessionShimLateLimits) failed(now time.Time) time.Duration {
	if l.failedSince.IsZero() {
		l.failedSince = now
	}
	return now.Sub(l.failedSince)
}

// adoptWhenAnswered asks rec's shim until it answers, and adopts it.
func (h *sessionShimSuccessorHold) adoptWhenAnswered(rec sessionshim.Record) {
	d, id := h.d, rec.Identity()
	defer func() {
		d.shims.mu.Lock()
		delete(h.unplaced, id)
		if !h.released {
			h.removeLocked(id)
		}
		d.shims.mu.Unlock()
	}()
	pause := sessionShimSilentPause
	var limits sessionShimLateLimits
	for {
		if h.ctx.Err() != nil || !sessionShimIncarnationStillLive(h.registry, id, rec.ShimID, rec.ProcessEpoch) {
			return
		}
		state := h.lateState(id)
		limits.enter(state, time.Now())
		switch state {
		case lateGone:
			slog.Warn("session shim: a session whose shim did not answer at the start is not adopted any more", "session", id.String())
			return
		case lateHeld:
			adopted, err := h.adoptLate(rec)
			switch {
			case adopted:
				return
			case err == nil:
				// Its hold changed meanwhile.
			case sessionShimLateAdoptionOver(err):
				d.publishQuarantineAfterConsumingTerminalProof(id.OrgID)
				slog.Warn("session shim: the late adoption of a session is refused; it stays quarantined",
					"session", id.String(), "error", err)
				return
			}
			if err == nil {
				break
			}
			if limits.failed(time.Now()) >= h.cfg.readoption().WorstCaseWindow() {
				d.publishQuarantineAfterConsumingTerminalProof(id.OrgID)
				slog.Error("session shim: a session whose shim answered late could not be adopted; it stays quarantined",
					"session", id.String(), "error", err)
				return
			}
			slog.Warn("session shim: the late adoption of a session failed; trying again",
				"session", id.String(), "retryIn", pause, "error", err)
		case lateRefused:
			if time.Since(limits.refusedSince) >= min(sessionShimHoldSettle, h.cfg.Orphan.Deadline/3) {
				h.leave(id)
				return
			}
			if h.askLate(rec) {
				continue
			}
		case lateSilent:
			if h.askLate(rec) {
				continue
			}
		}
		select {
		case <-time.After(pause):
		case <-h.ctx.Done():
			return
		}
		pause = min(2*pause, sessionShimLatePauseMax)
	}
}

// askLate asks rec's shim for a hold once and reports whether it has one now.
func (h *sessionShimSuccessorHold) askLate(rec sessionshim.Record) bool {
	h.d.shims.mu.RLock()
	_, held := h.d.shims.pendingHolds[rec.Identity()]
	h.d.shims.mu.RUnlock()
	<-h.ask(rec, !held)
	return h.lateState(rec.Identity()) == lateHeld
}

// untouched reports that nobody took rec's session since its shim last answered this
// daemon. A shim records the deadline of a hold before it answers, and records again
// when another daemon holds or adopts the session. So the record tells what
// stillOurs would, without a question: a slow answer in the turn of one session
// would delay every other one.
func (h *sessionShimSuccessorHold) untouched(rec sessionshim.Record) bool {
	now, err := h.registry.Get(rec.Identity())
	if err != nil || now.ShimID != rec.ShimID || now.ProcessEpoch != rec.ProcessEpoch {
		return false
	}
	h.d.shims.mu.RLock()
	defer h.d.shims.mu.RUnlock()
	p, held := h.d.shims.pendingHolds[rec.Identity()]
	return held && now.OrphanDeadlineUnixNano == p.deadline.UnixNano()
}

// sessionShimLateAdoptionOver reports an answer that another attempt cannot change.
func sessionShimLateAdoptionOver(err error) bool {
	var recorded *SessionShimAdoptionEvidenceRecorded
	return errors.As(err, &recorded) || isSessionShimDecisiveRelease(err)
}

// adoptLate takes the turn of a held session and adopts it. It returns false
// without an error when the session is no longer held.
func (h *sessionShimSuccessorHold) adoptLate(rec sessionshim.Record) (adopted bool, err error) {
	d, id := h.d, rec.Identity()
	renewIn := func() time.Duration {
		wait, held := h.adoptionRenewWait(id)
		if !held {
			return h.renewMin()
		}
		return wait
	}
	turn, err := d.takeSessionShimTurn(h.ctx, id, false, sessionShimTurnWait{
		limit: renewIn(),
		atLimit: func() (time.Duration, sessionShimReadoptionDisposition, bool) {
			h.renewDuringAdoption(h.ctx, rec)
			return renewIn(), readoptionLineageGone, h.lateState(id) != lateHeld
		},
	})
	defer turn.end()
	if err != nil {
		return false, nil
	}
	if !h.untouched(rec) {
		asking, cancel := context.WithTimeout(h.ctx, sessionShimHoldSettle)
		defer cancel()
		if !h.stillOurs(asking, rec) {
			return false, nil
		}
	}
	// The admission fence shared with Stop, as in readoptSessionShimAttempt.
	d.lifecycleMu.Lock()
	stopped := d.stopGen != nil || h.ctx.Err() != nil
	d.lifecycleMu.Unlock()
	if stopped {
		return false, nil
	}
	quarantined := false
	// The generation stays unknown, as in the first quarantine: a receiver may look
	// the session up by a published number, and the shim leaves that number behind
	// when the next dial loses its answer. The receiver would then hold two entries
	// and refuse every batch of this host that names one.
	quarantineAgain := func(entry adoptedShim, cause error) {
		d.shims.mu.Lock()
		defer d.shims.mu.Unlock()
		current, ok := d.shims.adopted[id]
		if !ok || current.controller != entry.controller {
			return
		}
		delete(d.shims.adopted, id)
		delete(d.shims.correlations, shimIncarnationFor(entry.adoption))
		hello := entry.controller.Hello()
		d.upsertShimQuarantineLocked(sessionshim.QuarantinedSession{
			OrgID: id.OrgID, SessionID: id.SessionID,
			ShimID: hello.ShimID, ProcessEpoch: hello.ProcessEpoch,
			ProtocolMin: hello.Min, ProtocolMax: hello.Max, Phase: hello.Phase,
			Reason: sessionshim.QuarantineAdoptionFailed, Detail: cause.Error(),
			ConsumesCapacity: true,
		})
		quarantined = true
	}
	err = d.readoptSessionShimOnce(h.ctx, h.registry, h.cfg, id, adoptedShim{},
		shimwire.Hello{ShimID: rec.ShimID, ProcessEpoch: rec.ProcessEpoch}, 0, 0, quarantineAgain)
	if quarantined {
		// Still in this turn. The receiver has the adoption but no batch with it, and
		// refuses the heartbeats until a batch says what this daemon holds.
		d.publishQuarantineAfterConsumingTerminalProof(id.OrgID)
	}
	if err != nil && !errors.Is(err, errSessionShimReadoptionNotActivated) {
		return false, err
	}
	// One that was not activated is adopted as well, and its consumer repairs it.
	slog.Info("session shim: adopted a session whose shim did not answer at the start", "session", id.String())
	_ = os.Remove(sessionShimEndReasonPath(h.registry.Dir(), rec))
	d.restoreAdoptedSessionDetail(h.registry, h.cfg, id, rec.ProcessEpoch)
	return true, nil
}

// installLateSessionShim moves a session from the quarantined to the adopted ones,
// and does for it what the startup pass does for the sessions it adopts.
func (d *Daemon) installLateSessionShim(registry *sessionshim.Registry, id sessionshim.Identity, entry adoptedShim) bool {
	key := shimIncarnationFor(entry.adoption)
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	quarantined := slices.IndexFunc(d.shims.quarantined, func(q sessionshim.QuarantinedSession) bool {
		return q.Identity() == id && q.ShimID == key.shimID && q.ProcessEpoch == key.processEpoch
	})
	if _, adopted := d.shims.adopted[id]; adopted || quarantined < 0 || d.shims.reconcileStopped {
		return false
	}
	d.shims.quarantined = slices.Delete(d.shims.quarantined, quarantined, quarantined+1)
	d.shims.adopted[id] = entry
	d.shims.correlations[key] = sessionShimAdoptionCorrelation{
		evidence: entry.adoption,
		receipt:  cloneSessionShimAdoptionReceipt(entry.adoptionReceipt),
	}
	if resumeFrom := entry.controller.ResumeFrom(); resumeFrom > d.shims.forwarded[id]+1 {
		d.shims.forwarded[id] = resumeFrom - 1
	}
	d.shims.guardAdoptedShimLogLocked(shimChildLogPath(registry.Dir(), id))
	return true
}
