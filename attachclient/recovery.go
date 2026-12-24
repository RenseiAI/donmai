package attachclient

import (
	"errors"
	"time"

	"github.com/RenseiAI/donmai/attachwire"
)

// Ring recovery (§ 13 ring miss on the host leg).
//
// When the relay loses its ring or replay state — most commonly a relay
// restart — it can no longer place the host's stream. Re-attaching "fresh" (the
// full local ring from fromSeq 0, no gap declared) leaves a restarted relay
// with the same unplaceable stream, so it answers ring-miss again and the host
// loops forever. A recovery episode instead does, per attempt:
//
//  1. establishes a fresh subscription at the current local stream head (no
//     retransmission of history the relay no longer holds);
//  2. declares the missing host seq range explicitly — subscribe gapFrom/gapTo
//     on WSS, the § 14 batch gapFrom on the degraded lane — so the relay
//     truncates its ring at the gap and viewers resolve it as snapshot + tail;
//  3. sends a fresh full Snapshot of the current terminal state;
//  4. requires the relay's acknowledgement within RingRecoveryWindow
//     (snapshot_request on WSS; a 200 whose ack covers the Snapshot on the
//     degraded lane).
//
// A failed attempt (no acknowledgement in the window, or another ring miss)
// turns the status degraded and backs off on the ring-miss cadence before the
// next attempt. The PTY epoch and the harness are never touched: recovery only
// ever re-subscribes to the live Session.

// AttachState is the attach-health state RunHost reports through
// HostConfig.OnStatus.
type AttachState string

// The attach-health states.
const (
	// AttachLive: the host leg is attached and the relay holds its stream.
	AttachLive AttachState = "live"
	// AttachRecovering: the relay lost its ring state and a recovery attempt
	// (declared gap + fresh snapshot) is in flight.
	AttachRecovering AttachState = "recovering"
	// AttachDegraded: at least one recovery attempt failed; the session cannot
	// currently be viewed or driven through the relay. The PTY keeps running
	// and the host keeps retrying with backoff.
	AttachDegraded AttachState = "degraded"
)

// AttachStatus is one attach-health report.
type AttachStatus struct {
	State AttachState
	// Reason is a short human-readable cause for the current state.
	Reason string
	// FailedAttempts counts the failed recovery attempts in the current
	// episode (zero while live or on the first attempt).
	FailedAttempts int
	// Since is when the current State was entered.
	Since time.Time
	// GapFrom..GapTo is the most recently declared missing host seq range
	// (both zero when no gap has been declared in this episode).
	GapFrom, GapTo uint64
}

// ringRecovery is one recovery episode. Only the reconnect goroutine touches
// it (runWSSLeg and runDegraded run on that goroutine).
type ringRecovery struct {
	// gapFrom is the lowest host seq the relay is known to lack (>= 1).
	gapFrom  uint64
	failures int
	// declaredFrom/declaredTo are the range the latest attempt declared.
	declaredFrom, declaredTo uint64
}

// statusReporter rate-limits attach-health reports and their warning logs: a
// State change is reported at once, a repeat of the same State at most once per
// StatusInterval.
type statusReporter struct {
	last   AttachState
	lastAt time.Time
	since  time.Time
}

func (h *host) reportStatus(st AttachStatus) {
	now := h.now()
	r := &h.status
	if r.last == "" {
		r.last = AttachLive
	}
	changed := st.State != r.last
	if !changed && !r.lastAt.IsZero() && now.Sub(r.lastAt) < h.cfg.StatusInterval {
		return
	}
	if changed || r.since.IsZero() {
		r.since = now
	}
	r.last, r.lastAt = st.State, now
	st.Since = r.since

	switch st.State {
	case AttachLive:
		h.log.Info("attachclient: relay acknowledged ring recovery — host leg live again",
			"gapFrom", st.GapFrom, "gapTo", st.GapTo)
	default:
		h.log.Warn("attachclient: relay lost ring state — host leg "+string(st.State),
			"reason", st.Reason, "failedAttempts", st.FailedAttempts, "since", st.Since)
	}
	if h.cfg.OnStatus != nil {
		h.cfg.OnStatus(st)
	}
}

// noteRingMiss starts a recovery episode, or records a failed attempt when one
// is already in flight (the relay answered our recovery with another miss).
func (h *host) noteRingMiss(cause error) {
	from := uint64(1)
	var rm *RelayRingMissError
	if errors.As(cause, &rm) && rm.GapFrom > 0 {
		from = rm.GapFrom
	}
	if h.recovery == nil {
		h.recovery = &ringRecovery{gapFrom: from}
		h.reportStatus(AttachStatus{State: AttachRecovering, Reason: cause.Error()})
		return
	}
	h.recovery.gapFrom = min(h.recovery.gapFrom, from)
	h.recoveryFailed(cause)
}

// recoveryFailed records one failed recovery attempt and reports degraded.
func (h *host) recoveryFailed(cause error) {
	if h.recovery == nil {
		return
	}
	h.recovery.failures++
	h.reportStatus(AttachStatus{
		State:          AttachDegraded,
		Reason:         cause.Error(),
		FailedAttempts: h.recovery.failures,
		GapFrom:        h.recovery.declaredFrom,
		GapTo:          h.recovery.declaredTo,
	})
}

// recoveryAcked closes the episode: the relay acknowledged the declared gap
// and the fresh snapshot.
func (h *host) recoveryAcked() {
	if h.recovery == nil {
		return
	}
	st := AttachStatus{State: AttachLive, GapFrom: h.recovery.declaredFrom, GapTo: h.recovery.declaredTo}
	h.recovery = nil
	h.reportStatus(st)
}

// recoveryGap resolves the range to declare for a recovery attempt whose fresh
// subscription starts at head: everything from the lowest seq the relay lacks
// through head is gone for good. It is nil when there is nothing to declare
// (the stream has not produced a frame the relay could be missing).
func (h *host) recoveryGap(head attachwire.HostSeq) *seqGap {
	from, to := h.recovery.gapFrom, uint64(head)
	if from > to {
		return nil
	}
	h.recovery.declaredFrom, h.recovery.declaredTo = from, to
	return &seqGap{from: from, to: to}
}
