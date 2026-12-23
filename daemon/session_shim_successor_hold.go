package daemon

// session_shim_successor_hold.go — a successor daemon protects the sessions
// its predecessor released BEFORE it waits on its control plane.
//
// The orphan deadline of every released shim starts when the old controller
// disconnects. Launching the successor spends part of it, and the successor
// then needs its control plane (readiness, registration, adoption
// preparation) before it may adopt. When that control plane was slow, the one
// readiness call failed, Start returned, and every shim reaped its harness at
// its deadline although the successor could see all of them.
//
// So Start now runs in this order:
//
//  1. Scan the discovery registry and place a successor hold on every
//     orphaned shim over the existing authenticated local handshake. The
//     hold grants nothing: no generation, credential or controller
//     authority. Held sessions count toward capacity and show in the
//     session list, so nothing is dispatched on top of them.
//  2. Resolve readiness with bounded retries inside the remaining orphan
//     budget (a five-second cap per attempt, jittered backoff from 250 ms to
//     five seconds, a ten-second reserve kept for adoption, Retry-After
//     honoured, one call in flight per authority). Past the budget the
//     successor stays visibly pending and retries at a slower capped
//     cadence while the holds keep the harnesses alive. Cancellation,
//     supersession by a newer successor, and a decisive refusal stop it; a
//     timeout is always an unknown, never a refusal.
//  3. The normal fenced adoption then runs once. Its own handshake rereads
//     each shim's generation and proposes a strictly greater one, so a hold
//     never substitutes for the fence.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

const (
	// sessionShimStartupReadinessAttemptCap bounds one readiness attempt.
	sessionShimStartupReadinessAttemptCap = 5 * time.Second
	// The fast retry backoff: 250 ms doubling to 5 s, jittered.
	sessionShimStartupReadinessBackoffBase = 250 * time.Millisecond
	sessionShimStartupReadinessBackoffMax  = 5 * time.Second
	// sessionShimStartupAdoptionReserve is the part of the orphan budget the
	// fast loop never spends: adoption itself needs it.
	sessionShimStartupAdoptionReserve = 10 * time.Second
	// sessionShimStartupSlowCadence is the capped retry cadence once the fast
	// budget is spent and the successor is pending on its holds.
	sessionShimStartupSlowCadence = 30 * time.Second
	// sessionShimHoldRenewMax caps the interval between hold renewals. The
	// renewal runs at a third of the shortest remaining deadline, so two
	// renewals can be lost before any hold lapses.
	sessionShimHoldRenewMax = 30 * time.Second
	sessionShimHoldRenewMin = time.Second
	// sessionShimLineageEndedConfirmSpacing is how far apart two negative
	// LineageLive answers must be before an interactive lineage counts as
	// ended.
	sessionShimLineageEndedConfirmSpacing = 30 * time.Second
)

// SessionShimDefaultHoldCeiling bounds a successor hold on a headless
// (dispatched) session when the configuration declares no external release
// threshold. Measured from controller loss on the shim's own clock, it stays
// below the claim-release thresholds control planes commonly apply, so a held
// run is reaped — with its orphaned terminal cause recorded — before its work
// can be re-dispatched elsewhere.
const SessionShimDefaultHoldCeiling = 10 * time.Minute

// ErrSessionShimSuccessorSuperseded reports that a newer successor daemon
// holds every session this one was holding. This daemon stops its startup and
// adopts nothing, so each session keeps exactly one controller.
var ErrSessionShimSuccessorSuperseded = errors.New("session shim: superseded by a newer successor daemon")

// ErrSessionShimReadinessUnauthorized is the decisive readiness answer for a
// control plane that refused this daemon's credentials (HTTP 401 or 403). A
// readiness resolver wraps its error with it; the startup wait then ends at
// once instead of retrying, Start fails, and the supervised restart re-reads
// credentials. Errors wrapping afclient.ErrUnauthorized or
// afclient.ErrNotAuthenticated are treated the same way.
var ErrSessionShimReadinessUnauthorized = errors.New("session shim: control plane refused this daemon's credentials")

// SessionShimReadinessRetryAfter is implemented by a readiness resolver error
// that carries the control plane's requested retry delay (Retry-After). The
// startup retry waits at least that long before its next attempt. It is
// honoured only when the resolver supplies it, for example through
// NewSessionShimReadinessRetryAfterError.
type SessionShimReadinessRetryAfter interface {
	RetryAfter() time.Duration
}

type sessionShimRetryAfterError struct {
	err   error
	after time.Duration
}

func (e *sessionShimRetryAfterError) Error() string             { return e.err.Error() }
func (e *sessionShimRetryAfterError) Unwrap() error             { return e.err }
func (e *sessionShimRetryAfterError) RetryAfter() time.Duration { return e.after }

// NewSessionShimReadinessRetryAfterError wraps a resolver error with the
// control plane's Retry-After delay.
func NewSessionShimReadinessRetryAfterError(err error, after time.Duration) error {
	if err == nil {
		return nil
	}
	return &sessionShimRetryAfterError{err: err, after: after}
}

// sessionShimReadinessDecisive reports a readiness failure the startup wait
// must not retry: a refusal, a misconfiguration, or refused credentials.
func sessionShimReadinessDecisive(err error) bool {
	return errors.Is(err, ErrSessionShimReadinessRejected) ||
		errors.Is(err, ErrSessionShimReadinessMisconfigured) ||
		errors.Is(err, ErrSessionShimReadinessUnauthorized) ||
		errors.Is(err, afclient.ErrUnauthorized) ||
		errors.Is(err, afclient.ErrNotAuthenticated)
}

// sessionShimPendingHold is one released session this successor holds but has
// not adopted.
type sessionShimPendingHold struct {
	record    sessionshim.Record
	hello     shimwire.Hello
	deadline  time.Time
	heldSince time.Time
	// generation is the holder generation the shim assigned this successor.
	generation uint64
	// orphanedSince is when the shim lost its controller, as it reported (or,
	// for a shim that predates holds, a conservative estimate).
	orphanedSince time.Time
	// legacy marks a shim that predates holds: it is kept alive with plain
	// orphan keepalives, which extend its deadline but cannot defer expiry.
	legacy bool
	// failures counts consecutive renewals that could not reach the shim.
	failures int
	// pastCeiling records that an interactive session is held past the
	// ceiling a headless one would stop at (logged once).
	pastCeiling bool
}

// sessionShimSuccessorHold is the startup hold over every released session.
type sessionShimSuccessorHold struct {
	d         *Daemon
	registry  *sessionshim.Registry
	holder    string
	firstScan time.Time

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}

	supersedeOnce sync.Once
	superseded    chan struct{}

	// empty closes once no held session remains (each was adopted elsewhere,
	// cancelled, reached its ceiling or ended), so the readiness wait stops
	// waiting for a control plane on behalf of nothing.
	emptyOnce sync.Once
	empty     chan struct{}

	// lost are sessions a newer successor took over; this one never adopts
	// them. Guarded by d.shims.mu.
	lost map[sessionshim.Identity]struct{}

	// lineageDoubts are interactive lineages whose LineageLive answered no
	// and is not yet confirmed. Guarded by d.shims.mu.
	lineageDoubts map[sessionshim.Identity]sessionShimLineageDoubt
}

func newSessionShimSuccessorHold(d *Daemon, registry *sessionshim.Registry) *sessionShimSuccessorHold {
	return &sessionShimSuccessorHold{
		d: d, registry: registry,
		holder:     d.shimIdentity().controllerID,
		firstScan:  d.shimNow(),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
		superseded: make(chan struct{}),
		empty:      make(chan struct{}),
		lost:       make(map[sessionshim.Identity]struct{}),

		lineageDoubts: make(map[sessionshim.Identity]sessionShimLineageDoubt),
	}
}

// beginSessionShimSuccessorHold scans the registry and holds every orphaned
// shim. It returns nil when shim adoption is off or nothing is held, and never
// fails Start: a hold that cannot be placed leaves the shim on its ordinary
// deadline, exactly as before holds existed.
func (d *Daemon) beginSessionShimSuccessorHold() *sessionShimSuccessorHold {
	if d.shims == nil {
		return nil
	}
	defer d.shims.holdScanned.Store(true)
	if !d.sessionShimEnabled() || !d.sessionShimConfig().EnableAdoption {
		return nil
	}
	registry, err := d.sessionShimRegistry()
	if err != nil {
		slog.Warn("session shim: successor hold could not open the registry", "error", err)
		return nil
	}
	entries, err := registry.Scan()
	if err != nil {
		slog.Warn("session shim: successor hold could not scan the registry", "error", err)
		return nil
	}
	h := newSessionShimSuccessorHold(d, registry)
	d.shims.mu.Lock()
	d.shims.successorHold = h
	d.shims.mu.Unlock()
	records := make([]sessionshim.Record, 0, len(entries))
	for _, entry := range entries {
		if entry.Err == nil {
			records = append(records, entry.Record)
		}
	}
	h.pruneLegacyFirstSeen(records)
	h.holdAll(records, true)
	d.shims.mu.Lock()
	held := len(d.shims.pendingHolds)
	if held == 0 && !h.isSuperseded() {
		d.shims.successorHold = nil
	}
	d.shims.mu.Unlock()
	if held == 0 && !h.isSuperseded() {
		return nil
	}
	slog.Info("session shim: successor holds released sessions while it waits for authority",
		"held", held, "holder", h.holder)
	go h.renewLoop()
	return h
}

// holdCeiling is how long after controller loss this successor may keep a
// session held, or zero for no ceiling.
//
// With a declared external release threshold the ceiling comes from the §D8
// inequality itself: a hold renewed for the last time before
// threshold − (deadline + termination grace + propagation margin) lapses, and
// the harness is reaped and observed, strictly before the threshold — even if
// this daemon dies right after that renewal. Without one, a headless session
// is held for at most SessionShimDefaultHoldCeiling.
//
// An interactive session is never re-dispatched, so it may be held past that
// ceiling — but only where the existing readoption rule would also extend it:
// no external threshold is declared, or the composing layer's LineageLive
// still holds the lineage. Otherwise it stops at the same ceiling.
func (h *sessionShimSuccessorHold) holdCeiling(rec sessionshim.Record) time.Duration {
	cfg := h.d.sessionShimConfig()
	o := cfg.Orphan
	ceiling := sessionShimBaseHoldCeiling(o)
	if rec.Workload == sessionshim.WorkloadHeadless {
		return ceiling
	}
	if o.ExternalReleaseThreshold <= 0 {
		return 0
	}
	if cfg.LineageLive != nil && !h.lineageEndedConfirmed(cfg, rec.Identity()) {
		return 0
	}
	return ceiling
}

// lineageEndedConfirmed asks the composing layer whether it still holds an
// interactive lineage and reports true only for a confirmed "no".
//
// The predicate answers a bool, so a transient failure behind it (a registry
// read that failed, a timeout) is indistinguishable from a definite "no".
// Ending an interactive harness cannot be undone, so one negative answer never
// does it: the lineage counts as ended only after at least two negative
// answers spaced at least sessionShimLineageEndedConfirmSpacing apart, with
// no positive answer in between. A positive answer, or a predicate that
// panics, keeps the session held.
func (h *sessionShimSuccessorHold) lineageEndedConfirmed(cfg SessionShimConfig, id sessionshim.Identity) bool {
	held := func() (held bool) {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("session shim: LineageLive panicked; keeping the session held", "session", id.String(), "panic", r)
				held = true
			}
		}()
		return h.d.sessionShimLineageHeldContext(h.d.shims.recoveryCtx, cfg, id)
	}()
	now := h.d.shimNow()
	h.d.shims.mu.Lock()
	if held {
		delete(h.lineageDoubts, id)
		h.d.shims.mu.Unlock()
		return false
	}
	doubt := h.lineageDoubts[id]
	if doubt.negatives == 0 {
		doubt.since = now
	}
	doubt.negatives++
	h.lineageDoubts[id] = doubt
	h.d.shims.mu.Unlock()
	ended := doubt.negatives >= 2 && now.Sub(doubt.since) >= sessionShimLineageEndedConfirmSpacing
	if !ended {
		slog.Warn("session shim: the composing layer answered that it no longer holds a held interactive lineage; "+
			"keeping it held until a later answer confirms it", "session", id.String(), "negatives", doubt.negatives)
	}
	return ended
}

// sessionShimLineageDoubt counts consecutive negative LineageLive answers.
type sessionShimLineageDoubt struct {
	negatives int
	since     time.Time
}

// sessionShimBaseHoldCeiling is the ceiling a headless hold stops at; see
// holdCeiling. It is at least a nanosecond, because zero means "no ceiling" on
// the wire.
func sessionShimBaseHoldCeiling(o sessionshim.OrphanPolicy) time.Duration {
	if o.ExternalReleaseThreshold > 0 {
		return max(o.ExternalReleaseThreshold-o.Deadline-o.TerminationGrace-o.PropagationMargin, time.Nanosecond)
	}
	return SessionShimDefaultHoldCeiling
}

func (h *sessionShimSuccessorHold) options(rec sessionshim.Record) sessionshim.HoldOptions {
	h.d.shims.mu.RLock()
	generation := h.d.shims.pendingHolds[rec.Identity()].generation
	h.d.shims.mu.RUnlock()
	return sessionshim.HoldOptions{
		KeepAliveOptions: sessionshim.KeepAliveOptions{
			ExpectedShimID: rec.ShimID, ExpectedProcessEpoch: rec.ProcessEpoch,
		},
		HolderID: h.holder, HolderGeneration: generation,
	}
}

// holdAll places (initial) or renews every hold in parallel, so one shim that
// cannot be reached costs the others nothing.
func (h *sessionShimSuccessorHold) holdAll(records []sessionshim.Record, initial bool) {
	var wg sync.WaitGroup
	for _, rec := range records {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.holdOne(rec, initial)
		}()
	}
	wg.Wait()
}

// holdOne places (initial) or renews the hold on one shim and records the
// outcome. A renewal never re-adds a session that left the pending set while
// it was in flight — a local cancel, for one.
//
// Only a definite answer ends a hold: the shim refused it (a controller is
// attached, or its deadline already fired), a newer successor holds it, or
// its ceiling passed. A shim that cannot be reached keeps its entry and is
// retried until the last deadline it reported passes; only then has it
// certainly lapsed.
func (h *sessionShimSuccessorHold) holdOne(rec sessionshim.Record, initial bool) {
	id := rec.Identity()
	h.d.shims.holdExchanges.Add(1)
	defer h.d.shims.holdExchanges.Add(-1)
	ctx, cancel := context.WithTimeout(h.d.shims.recoveryCtx, sessionshim.DefaultKeepAliveTimeout)
	defer cancel()
	opts := h.options(rec)
	ceiling := h.holdCeiling(rec)
	opts.Ceiling = ceiling
	result, err := sessionshim.HoldOrphan(ctx, rec, opts)
	switch {
	case err == nil:
		h.store(id, initial, func(p *sessionShimPendingHold) {
			p.hello, p.deadline, p.generation, p.failures = result.Hello, result.Deadline, result.Generation, 0
			if !result.HeldSince.IsZero() {
				p.heldSince = result.HeldSince
			}
			if !result.OrphanedSince.IsZero() {
				p.orphanedSince = result.OrphanedSince
			}
		}, rec)
		h.notePastCeiling(id, rec)
	case errors.Is(err, sessionshim.ErrHoldUnsupported):
		h.keepAliveLegacy(ctx, rec, initial, ceiling)
	case errors.Is(err, sessionshim.ErrHoldSuperseded):
		h.lose(id, err)
	case errors.Is(err, sessionshim.ErrHoldCeilingReached):
		h.ceilingReached(rec, err)
	case errors.Is(err, sessionshim.ErrKeepAliveRefused):
		h.d.shims.mu.RLock()
		prev, held := h.d.shims.pendingHolds[id]
		h.d.shims.mu.RUnlock()
		if held && result.Hello.SessionID == id.SessionID && result.Hello.Generation > prev.hello.Generation {
			// Generation recheck: a controller committed a newer generation
			// while this successor held the session. Another successor
			// adopted it; adopting here would displace that controller.
			h.lose(id, fmt.Errorf("generation advanced from %d to %d: %w",
				prev.hello.Generation, result.Hello.Generation, err))
			return
		}
		// A definite answer that the shim is not held-orphaned: a controller
		// is attached or its deadline already fired. The adoption pass
		// classifies it as before.
		h.drop(id, err)
	default:
		h.renewalFailed(rec, initial, err)
	}
}

// store applies update to id's pending entry, creating it only on the
// initial scan.
func (h *sessionShimSuccessorHold) store(id sessionshim.Identity, initial bool, update func(*sessionShimPendingHold), rec sessionshim.Record) {
	h.d.shims.mu.Lock()
	defer h.d.shims.mu.Unlock()
	p, ok := h.d.shims.pendingHolds[id]
	if !ok && !initial {
		return
	}
	if !ok {
		p = sessionShimPendingHold{record: rec}
	}
	update(&p)
	h.d.shims.pendingHolds[id] = p
}

// keepAliveLegacy keeps a shim that predates holds alive with plain orphan
// keepalives. Such a shim cannot report when it lost its controller, and it
// enforces no ceiling, so the daemon does both: the ceiling runs from a
// conservative estimate, one whole deadline before ANY successor first saw this
// shim incarnation. That first sighting is persisted beside the registry, so a
// chain of restarting successors shares one ceiling instead of each starting a
// fresh one. Where the sighting cannot be persisted, the shim is not extended
// at all and keeps the deadline it already has.
func (h *sessionShimSuccessorHold) keepAliveLegacy(ctx context.Context, rec sessionshim.Record, initial bool, ceiling time.Duration) {
	id := rec.Identity()
	seen, serr := h.legacyFirstSeen(rec)
	if serr != nil {
		h.drop(id, fmt.Errorf("record first sighting of a shim that predates holds: %w", serr))
		return
	}
	estimate := seen.Add(-h.d.sessionShimConfig().Orphan.Deadline)
	if ceiling > 0 && !h.d.shimNow().Before(estimate.Add(ceiling)) {
		h.ceilingReached(rec, sessionshim.ErrHoldCeilingReached)
		return
	}
	deadline, err := sessionshim.KeepAlive(ctx, rec, h.options(rec).KeepAliveOptions)
	switch {
	case err == nil:
		h.store(id, initial, func(p *sessionShimPendingHold) {
			p.deadline, p.legacy, p.failures, p.orphanedSince = deadline, true, 0, estimate
		}, rec)
	case errors.Is(err, sessionshim.ErrKeepAliveRefused):
		h.drop(id, err)
	default:
		h.renewalFailed(rec, initial, err)
	}
}

// renewalFailed keeps a held session whose shim could not be reached. The
// renewal loop retries it; the interval shrinks with the time left before its
// last reported deadline, so the retries back off no further than that
// deadline allows. Once the deadline has passed the hold has certainly lapsed.
func (h *sessionShimSuccessorHold) renewalFailed(rec sessionshim.Record, initial bool, err error) {
	id := rec.Identity()
	now := h.d.shimNow()
	h.d.shims.mu.Lock()
	p, ok := h.d.shims.pendingHolds[id]
	if !ok && initial && rec.OrphanDeadlineUnixNano > 0 {
		// Never reached yet: the deadline its record publishes is the last one
		// known.
		p, ok = sessionShimPendingHold{record: rec, deadline: time.Unix(0, rec.OrphanDeadlineUnixNano)}, true
	}
	if !ok || !now.Before(p.deadline) {
		if ok {
			h.removeLocked(id)
		}
		h.d.shims.mu.Unlock()
		if ok {
			slog.Warn("session shim: held session unreachable past its last deadline; hold lapsed",
				"session", id.String(), "error", err)
		}
		return
	}
	p.failures++
	h.d.shims.pendingHolds[id] = p
	h.d.shims.mu.Unlock()
	slog.Warn("session shim: hold renewal could not reach the shim; retrying before its deadline",
		"session", id.String(), "failures", p.failures, "deadline", p.deadline, "error", err)
}

// ceilingReached ends this successor's hold on a session whose ceiling has
// passed. When the harness is alive only because it was held (its unheld
// deadline is behind it) the successor cancels it now, so it is reaped at once
// with a recorded reason — for a headless run, the orphaned terminal cause —
// instead of at the end of the last renewed deadline. Either way the shim
// refuses every further hold, so no successor extends it again.
func (h *sessionShimSuccessorHold) ceilingReached(rec sessionshim.Record, err error) {
	id := rec.Identity()
	h.d.shims.mu.Lock()
	p, ok := h.d.shims.pendingHolds[id]
	if ok {
		h.removeLocked(id)
	}
	h.d.shims.mu.Unlock()
	slog.Warn("session shim: hold ceiling reached before this daemon could adopt; the session ends",
		"session", id.String(), "workload", string(rec.Workload), "error", err)
	if !ok || p.orphanedSince.IsZero() {
		return
	}
	if p.legacy || h.d.shimNow().Before(p.orphanedSince.Add(h.d.sessionShimConfig().Orphan.Deadline)) {
		// A shim that predates holds cannot be cancelled; and one whose
		// unheld deadline is still ahead is not alive because of the hold.
		return
	}
	ctx, cancel := context.WithTimeout(h.d.shims.recoveryCtx, sessionshim.DefaultKeepAliveTimeout)
	defer cancel()
	opts := h.options(rec)
	opts.HolderGeneration = p.generation
	opts.Reason = "successor hold ceiling reached before the control plane was reachable"
	if _, cerr := sessionshim.CancelHeldOrphan(ctx, rec, opts); cerr != nil {
		slog.Warn("session shim: cancel at the hold ceiling failed; the last hold lapses on its own",
			"session", id.String(), "error", cerr)
	}
}

// notePastCeiling logs, once per session, an interactive session held past
// the ceiling a headless one would stop at.
func (h *sessionShimSuccessorHold) notePastCeiling(id sessionshim.Identity, rec sessionshim.Record) {
	if rec.Workload == sessionshim.WorkloadHeadless {
		return
	}
	h.d.shims.mu.Lock()
	p, ok := h.d.shims.pendingHolds[id]
	ceiling := sessionShimBaseHoldCeiling(h.d.sessionShimConfig().Orphan)
	log := ok && !p.pastCeiling && !p.orphanedSince.IsZero() && !h.d.shimNow().Before(p.orphanedSince.Add(ceiling))
	if log {
		p.pastCeiling = true
		h.d.shims.pendingHolds[id] = p
	}
	h.d.shims.mu.Unlock()
	if log {
		slog.Warn("session shim: interactive session still held while the control plane is unreachable; "+
			"it stays pending and can be stopped locally", "session", id.String(), "orphanedSince", p.orphanedSince)
	}
}

// removeLocked forgets one pending hold and closes empty when none remain.
// d.shims.mu must be held.
func (h *sessionShimSuccessorHold) removeLocked(id sessionshim.Identity) {
	delete(h.d.shims.pendingHolds, id)
	if len(h.d.shims.pendingHolds) == 0 {
		h.emptyOnce.Do(func() { close(h.empty) })
	}
}

func (h *sessionShimSuccessorHold) drop(id sessionshim.Identity, err error) {
	h.d.shims.mu.Lock()
	_, was := h.d.shims.pendingHolds[id]
	if was {
		h.removeLocked(id)
	}
	h.d.shims.mu.Unlock()
	if was {
		slog.Warn("session shim: successor hold ended for a session", "session", id.String(), "error", err)
	}
}

// lose hands one session to the newer successor that holds it. This daemon
// keeps holding the rest; once every session it held is lost it stands down.
func (h *sessionShimSuccessorHold) lose(id sessionshim.Identity, err error) {
	h.d.shims.mu.Lock()
	h.lost[id] = struct{}{}
	_, was := h.d.shims.pendingHolds[id]
	standDown := len(h.d.shims.pendingHolds) == 0 || (was && len(h.d.shims.pendingHolds) == 1)
	if standDown {
		// Closed before the last entry leaves, so a reader that sees the
		// hold empty also sees why.
		h.supersedeOnce.Do(func() { close(h.superseded) })
	}
	if was {
		h.removeLocked(id)
	}
	h.d.shims.mu.Unlock()
	slog.Warn("session shim: a newer successor daemon holds this session; leaving it to that daemon",
		"session", id.String(), "error", err)
	if standDown {
		slog.Warn("session shim: a newer successor daemon holds every session this one held; standing down")
	}
}

// lostSession reports whether a newer successor took id over. Nil-safe.
func (h *sessionShimSuccessorHold) lostSession(id sessionshim.Identity) bool {
	if h == nil {
		return false
	}
	h.d.shims.mu.RLock()
	defer h.d.shims.mu.RUnlock()
	_, lost := h.lost[id]
	return lost
}

func (h *sessionShimSuccessorHold) isSuperseded() bool {
	if h == nil {
		return false
	}
	select {
	case <-h.superseded:
		return true
	default:
		return false
	}
}

// supersededC is nil-safe: a nil hold is never superseded.
func (h *sessionShimSuccessorHold) supersededC() <-chan struct{} {
	if h == nil {
		return nil
	}
	return h.superseded
}

// emptyC is nil-safe: a nil hold never empties.
func (h *sessionShimSuccessorHold) emptyC() <-chan struct{} {
	if h == nil {
		return nil
	}
	return h.empty
}

// budgetEnd is the earliest instant a held shim's deadline falls due, or zero
// when nothing is held.
func (h *sessionShimSuccessorHold) budgetEnd() time.Time {
	h.d.shims.mu.RLock()
	defer h.d.shims.mu.RUnlock()
	var end time.Time
	for _, p := range h.d.shims.pendingHolds {
		if end.IsZero() || p.deadline.Before(end) {
			end = p.deadline
		}
	}
	return end
}

func (h *sessionShimSuccessorHold) renewInterval() time.Duration {
	end := h.budgetEnd()
	if end.IsZero() {
		return sessionShimHoldRenewMax
	}
	interval := end.Sub(h.d.shimNow()) / 3
	return min(max(interval, sessionShimHoldRenewMin), sessionShimHoldRenewMax)
}

func (h *sessionShimSuccessorHold) pendingRecords() []sessionshim.Record {
	h.d.shims.mu.RLock()
	defer h.d.shims.mu.RUnlock()
	records := make([]sessionshim.Record, 0, len(h.d.shims.pendingHolds))
	for _, p := range h.d.shims.pendingHolds {
		records = append(records, p.record)
	}
	return records
}

// renewLoop renews every pending hold until release, supersession or the
// daemon's recovery lifetime ends.
func (h *sessionShimSuccessorHold) renewLoop() {
	defer close(h.done)
	for {
		select {
		case <-h.d.shimAfter(h.renewInterval()):
		case <-h.stop:
			return
		case <-h.superseded:
			return
		case <-h.d.shims.recoveryCtx.Done():
			return
		}
		select {
		case <-h.stop:
			return
		default:
		}
		h.holdAll(h.pendingRecords(), false)
	}
}

// stopRenewing ends the renewal loop. Idempotent and nil-safe.
func (h *sessionShimSuccessorHold) stopRenewing() {
	if h == nil {
		return
	}
	h.stopOnce.Do(func() {
		close(h.stop)
		<-h.done
	})
}

// recheckBeforeAdoption stops the renewal loop and renews every hold once,
// synchronously, immediately before the adoption pass. That final exchange is
// the generation recheck: a session a newer successor holds, or another
// controller adopted meanwhile, is refused to this one and the pass leaves it
// alone. Stopping the loop first keeps this successor's own adoption from
// being misread as a competitor's. Every hold was just renewed, so each shim
// has a full deadline for the pass.
func (h *sessionShimSuccessorHold) recheckBeforeAdoption() {
	if h == nil {
		return
	}
	h.d.shims.adoptingHeld.Store(true)
	h.stopRenewing()
	h.holdAll(h.pendingRecords(), false)
}

// release stops renewing and forgets every pending hold. Adopted sessions
// are now controlled; anything left lapses one deadline after its last
// renewal. Idempotent and nil-safe.
func (h *sessionShimSuccessorHold) release() {
	if h == nil {
		return
	}
	h.stopRenewing()
	h.d.shims.adoptingHeld.Store(false)
	h.d.shims.mu.Lock()
	clear(h.d.shims.pendingHolds)
	if h.d.shims.successorHold == h {
		h.d.shims.successorHold = nil
	}
	h.d.shims.mu.Unlock()
}

// cancelPendingSessionShim is the local cancel for a held session nobody has
// adopted yet. It reports whether the session was pending here.
func (d *Daemon) cancelPendingSessionShim(sessionID string) (bool, error) {
	if d.shims == nil {
		return false, nil
	}
	d.shims.mu.RLock()
	h := d.shims.successorHold
	var matches []sessionShimPendingHold
	for id, p := range d.shims.pendingHolds {
		if id.SessionID == sessionID {
			matches = append(matches, p)
		}
	}
	d.shims.mu.RUnlock()
	if len(matches) == 0 || h == nil {
		return false, nil
	}
	if len(matches) != 1 {
		return true, errors.New("bare session id is ambiguous across organizations")
	}
	rec := matches[0].record
	ctx, cancel := context.WithTimeout(d.shims.recoveryCtx, sessionshim.DefaultKeepAliveTimeout)
	defer cancel()
	opts := h.options(rec)
	opts.Reason = "stopped locally while held"
	if _, err := sessionshim.CancelHeldOrphan(ctx, rec, opts); err != nil {
		return true, fmt.Errorf("cancel held session: %w", err)
	}
	d.shims.mu.Lock()
	h.removeLocked(rec.Identity())
	d.shims.mu.Unlock()
	return true, nil
}

// heldSessionHandles lists the sessions a starting successor holds, for the
// session list it serves before Start returns. Never nil.
func (d *Daemon) heldSessionHandles() []SessionHandle {
	if d.shims == nil {
		return []SessionHandle{}
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	out := make([]SessionHandle, 0, len(d.shims.pendingHolds))
	if d.shims.successorHold == nil {
		return out
	}
	for _, id := range d.pendingSessionShimHoldsNotAdoptedLocked() {
		out = append(out, d.heldSessionHandleLocked(id))
	}
	return out
}

// heldSessionHandleLocked projects one held session. d.shims.mu must be held.
func (d *Daemon) heldSessionHandleLocked(id sessionshim.Identity) SessionHandle {
	hold := d.shims.pendingHolds[id]
	handle := SessionHandle{SessionID: id.SessionID, State: SessionRunning, Held: true, WorktreePath: hold.hello.WorkareaPath, Ownership: afclient.SessionOwnershipShim}
	if !hold.heldSince.IsZero() {
		handle.AcceptedAt = hold.heldSince.UTC().Format(time.RFC3339)
	}
	return handle
}

// sessionShimHoldPending reports whether a starting successor holds sessions.
func (d *Daemon) sessionShimHoldPending() bool {
	if d.shims == nil {
		return false
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return d.shims.successorHold != nil
}

// pendingSessionShimHoldsNotAdoptedLocked lists held sessions not yet adopted
// or quarantined, so a session is never counted twice. d.shims.mu must be held.
func (d *Daemon) pendingSessionShimHoldsNotAdoptedLocked() []sessionshim.Identity {
	out := make([]sessionshim.Identity, 0, len(d.shims.pendingHolds))
	for id := range d.shims.pendingHolds {
		if _, adopted := d.shims.adopted[id]; adopted {
			continue
		}
		quarantined := false
		for _, q := range d.shims.quarantined {
			if q.Identity() == id {
				quarantined = true
				break
			}
		}
		if !quarantined {
			out = append(out, id)
		}
	}
	return out
}

// awaitSessionShimStartupReadiness is the startup readiness gate. With no held
// session it is the single resolution it always was. With held sessions it
// retries as the file comment describes.
func (d *Daemon) awaitSessionShimStartupReadiness(ctx context.Context, hold *sessionShimSuccessorHold) error {
	if hold == nil {
		return d.sessionShimReadinessGate(sessionShimReadinessResolveNow)
	}
	pendingLogged := false
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("session shim readiness: %w", err)
		}
		if hold.isSuperseded() {
			return ErrSessionShimSuccessorSuperseded
		}
		sample := d.resolveSessionShimReadinessAttempt(ctx, sessionShimStartupReadinessAttemptCap)
		if sample.blocking == nil {
			if pendingLogged {
				slog.Info("session shim: readiness recovered; adopting held sessions", "attempts", attempt)
			}
			return nil
		}
		err := sample.blocking
		if sessionShimReadinessDecisive(err) {
			// A decisive answer, not an outage: stop at once. Start fails and
			// the supervised restart runs; the holds lapse one deadline after
			// their last renewal, inside their ceiling, unless that restart
			// holds them again.
			return err
		}
		wait := d.sessionShimStartupReadinessBackoff(attempt)
		var retryAfter SessionShimReadinessRetryAfter
		if errors.As(err, &retryAfter) && retryAfter.RetryAfter() > wait {
			wait = retryAfter.RetryAfter()
		}
		fastEnd := hold.budgetEnd().Add(-sessionShimStartupAdoptionReserve)
		if d.shimNow().Add(wait).Add(sessionShimStartupReadinessAttemptCap).After(fastEnd) {
			// The fast budget is spent. Stay pending on the holds and retry at
			// the slower capped cadence instead of giving up.
			wait = max(wait, sessionShimStartupSlowCadence)
			if !pendingLogged {
				pendingLogged = true
				slog.Warn("session shim: control plane readiness is still unavailable; held sessions stay pending",
					"attempts", attempt, "retryEvery", wait, "error", err)
			}
		}
		select {
		case <-d.shimAfter(wait):
		case <-ctx.Done():
			return fmt.Errorf("session shim readiness: %w", ctx.Err())
		case <-hold.supersededC():
			return ErrSessionShimSuccessorSuperseded
		case <-hold.emptyC():
			if hold.isSuperseded() {
				return ErrSessionShimSuccessorSuperseded
			}
			return fmt.Errorf("session shim readiness: no held session remains: %w", err)
		}
	}
}

// sessionShimStartupReadinessBackoff is the jittered delay after attempt n:
// 250 ms doubling to a 5 s cap, each drawn from [delay/2, delay].
func (d *Daemon) sessionShimStartupReadinessBackoff(attempt int) time.Duration {
	delay := sessionShimStartupReadinessBackoffBase
	for i := 1; i < attempt && delay < sessionShimStartupReadinessBackoffMax; i++ {
		delay *= 2
	}
	delay = min(delay, sessionShimStartupReadinessBackoffMax)
	if d.shims != nil && d.shims.readinessJitter != nil {
		return d.shims.readinessJitter(delay)
	}
	half := delay / 2
	return half + rand.N(half+1) //nolint:gosec // G404: retry jitter, not security
}

// resolveSessionShimReadinessAttempt is one capped readiness attempt that
// stores its answer in the shared cache. The cap runs on the session-shim
// clock. An attempt that hits the cap is an unknown, never a refusal.
func (d *Daemon) resolveSessionShimReadinessAttempt(ctx context.Context, limit time.Duration) sessionShimReadinessSample {
	d.shims.readinessAttempts.Add(1)
	defer d.shims.readinessAttempts.Add(-1)
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	timedOut := make(chan struct{})
	go func() {
		select {
		case <-d.shimAfter(limit):
			close(timedOut)
			cancel()
		case <-attemptCtx.Done():
		}
	}()
	d.readinessResolveMu.Lock()
	defer d.readinessResolveMu.Unlock()
	readiness, err := d.resolveSessionShimCarrierProofV2ReadinessContext(attemptCtx)
	// Only an abandoned wait is a capped attempt. An answer that arrived
	// keeps its own error even if the cap fired just after it.
	if err != nil && errors.Is(err, context.Canceled) {
		select {
		case <-timedOut:
			err = fmt.Errorf("%w: readiness attempt exceeded %s: %w",
				ErrSessionShimReadinessUnavailable, limit, context.DeadlineExceeded)
		default:
		}
	}
	return d.storeSessionShimReadiness(readiness, err)
}

// sessionShimReadinessCall is one resolver invocation shared by every caller
// for the same authority. A caller that stops waiting leaves it running; the
// next caller joins it instead of starting a second call.
type sessionShimReadinessCall struct {
	done      chan struct{}
	readiness SessionShimCarrierProofV2Readiness
	err       error
}

func (d *Daemon) sessionShimReadinessAuthority() string {
	return d.sessionShimConfig().orgID() + "\x00" + d.shimIdentity().controllerID
}

// joinSessionShimReadinessCall returns the in-flight call for this authority,
// starting one when none is outstanding.
func (d *Daemon) joinSessionShimReadinessCall(resolve func() (SessionShimCarrierProofV2Readiness, error)) *sessionShimReadinessCall {
	key := d.sessionShimReadinessAuthority()
	d.readinessCallMu.Lock()
	defer d.readinessCallMu.Unlock()
	if call := d.readinessCalls[key]; call != nil {
		return call
	}
	if d.readinessCalls == nil {
		d.readinessCalls = make(map[string]*sessionShimReadinessCall)
	}
	call := &sessionShimReadinessCall{done: make(chan struct{})}
	d.readinessCalls[key] = call
	go func() {
		call.readiness, call.err = resolve()
		d.readinessCallMu.Lock()
		if d.readinessCalls[key] == call {
			delete(d.readinessCalls, key)
		}
		d.readinessCallMu.Unlock()
		close(call.done)
	}()
	return call
}
