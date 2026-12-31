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
//  4. A session whose shim does not answer is left out of that adoption, so that
//     the others do not wait for it, and adopted later (session_shim_late.go).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

const (
	// sessionShimRedialAsks is how often a stalled shim is asked who has it before
	// the adoption pass gives up its extra dial, and sessionShimRedialPause the time
	// between two requests.
	sessionShimRedialAsks  = 3
	sessionShimRedialPause = 100 * time.Millisecond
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
	// sessionShimUnplacedDivisor is how often within an orphan deadline a session
	// is asked for that could not be held yet.
	sessionShimUnplacedDivisor = 9
	// sessionShimSilentPause is how long a daemon that asks many shims waits for the
	// next answer before it goes on without the rest, and the first pause between
	// two questions to one that does not answer.
	sessionShimSilentPause = time.Second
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
	// unanswered records that the last exchange got no answer. The shim may have
	// placed a new hold for it, with a generation this daemon has not learned.
	unanswered bool
	// pastCeiling records that an interactive session is held past the
	// ceiling a headless one would stop at (logged once).
	pastCeiling bool
	// attached records that the shim refused a renewal during this daemon's own
	// adoption pass: it has a controller, so it needs no hold.
	attached bool
}

// sessionShimSuccessorHold is the startup hold over every released session.
type sessionShimSuccessorHold struct {
	d        *Daemon
	registry *sessionshim.Registry
	holder   string
	// firstScan is when this daemon first looked for released sessions. A hold
	// that began later is not an older daemon's.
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

	// cfg is the configuration the held sessions are judged by. It is the
	// hold's own, because a daemon waiting for its session setup has none.
	cfg SessionShimConfig
	// setupEnds is when a hold for a pending setup stops, or zero. It outlasts
	// failed setups, each of which starts a new orphan episode in the shim.
	setupEnds time.Time
	// unplaced are sessions whose first hold could not be placed yet; they are
	// asked for again. Guarded by d.shims.mu.
	unplaced map[sessionshim.Identity]sessionShimUnplacedHold
	// asked are sessions that must not be asked for as if for the first time,
	// because that would take them from a newer daemon: the shim may already have
	// placed a hold whose number this daemon does not know. The value is the time
	// from which a hold cannot be an older daemon's, or zero if the shim had none.
	// Guarded by d.shims.mu.
	asked map[sessionshim.Identity]time.Time
	// turns has one token for each session that is asked during an adoption pass.
	// See turn. Guarded by d.shims.mu.
	turns map[sessionshim.Identity]chan struct{}
	// setupLimit is the announced limit that setupEnds results from. A session
	// without a controller for that long ends even if several daemons held it in
	// turn.
	setupLimit time.Duration
	// replaces marks a hold that follows an earlier one of this daemon, whose own
	// adoption pass advanced the generation of its shims.
	replaces bool
	// stopAdoptionRenewal ends the renewal that runs during an adoption pass and
	// waits for it, or is nil.
	stopAdoptionRenewal func()

	// ctx ends the questions of this hold, and asks counts those in flight.
	ctx    context.Context
	cancel context.CancelFunc
	asks   sync.WaitGroup
	// asking has the question of each session that is being asked. Guarded by
	// d.shims.mu.
	asking map[sessionshim.Identity]*sessionShimQuestion
	// quiet are the sessions whose shim left its last question unanswered, also
	// while it is asked again. Guarded by d.shims.mu.
	quiet map[sessionshim.Identity]bool
	// released marks a hold whose answers no longer count. Guarded by d.shims.mu.
	released bool
	// late marks a hold that outlives its setup (session_shim_late.go).
	late bool
}

// sessionShimQuestion is a hold exchange in flight.
type sessionShimQuestion struct {
	done chan struct{} // closed at the end
	// passedOver marks one that holdAnswering went on without. Guarded by
	// d.shims.mu.
	passedOver bool
}

// sessionShimUnplacedHold is a session whose first hold the shim refused, perhaps
// only because it still sees its last controller, or did not answer.
type sessionShimUnplacedHold struct {
	record  sessionshim.Record
	refused bool
	// asking marks a session that is being asked for the first time.
	asking bool
	// own marks a refusal by a shim that still has the controller of this
	// daemon's last startup pass, which is closed.
	own bool
}

func newSessionShimSuccessorHold(d *Daemon, registry *sessionshim.Registry, cfg SessionShimConfig) *sessionShimSuccessorHold {
	holder := cfg.ControllerID
	if holder == "" {
		holder = d.shimIdentity().controllerID
	}
	d.shims.mu.Lock()
	if d.shims.firstHoldScan.IsZero() {
		d.shims.firstHoldScan = d.shimNow()
	}
	firstScan := d.shims.firstHoldScan
	d.shims.mu.Unlock()
	ctx, cancel := context.WithCancel(d.shims.recoveryCtx)
	return &sessionShimSuccessorHold{
		d: d, registry: registry, cfg: cfg,
		ctx: ctx, cancel: cancel,
		asking:     make(map[sessionshim.Identity]*sessionShimQuestion),
		quiet:      make(map[sessionshim.Identity]bool),
		holder:     holder,
		unplaced:   make(map[sessionshim.Identity]sessionShimUnplacedHold),
		asked:      make(map[sessionshim.Identity]time.Time),
		turns:      make(map[sessionshim.Identity]chan struct{}),
		firstScan:  firstScan,
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
		superseded: make(chan struct{}),
		empty:      make(chan struct{}),
		lost:       make(map[sessionshim.Identity]struct{}),

		lineageDoubts: make(map[sessionshim.Identity]sessionShimLineageDoubt),
	}
}

// beginSessionShimSuccessorHold scans the registry and holds every orphaned
// shim: for this daemon's own startup pass, or for a session setup its embedder
// announced (Options.SessionShimPendingSetup). It returns the hold the startup
// pass has to wait for, or nil, and never fails Start: a hold that cannot be
// placed leaves the shim on its ordinary deadline, exactly as before holds
// existed.
func (d *Daemon) beginSessionShimSuccessorHold() *sessionShimSuccessorHold {
	if d.shims == nil {
		return nil
	}
	defer d.shims.holdScanned.Store(true)
	cfg := d.sessionShimConfig()
	if !d.sessionShimEnabled() || !cfg.EnableAdoption {
		if announced := d.announceSessionShimSetup(); announced != nil {
			d.holdReleasedSessionShims(announced.cfg, false)
		}
		return nil
	}
	registry, err := d.sessionShimRegistry()
	if err != nil {
		slog.Warn("session shim: successor hold could not open the registry", "error", err)
		return nil
	}
	return d.placeSessionShimHold(cfg, registry, nil, nil, false)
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
//
// A hold for an announced setup also ends when that setup's limit does, for
// every session.
func (h *sessionShimSuccessorHold) holdCeiling(rec sessionshim.Record) time.Duration {
	ceiling := h.workloadCeiling(rec)
	if h.setupEnds.IsZero() {
		return ceiling
	}
	h.d.shims.mu.RLock()
	since := h.d.shims.pendingHolds[rec.Identity()].orphanedSince
	h.d.shims.mu.RUnlock()
	if since.IsZero() {
		since = h.d.shimNow()
	}
	limit := max(min(h.setupEnds.Sub(since), h.setupLimit), time.Nanosecond)
	if ceiling > 0 {
		limit = min(limit, ceiling)
	}
	return limit
}

func (h *sessionShimSuccessorHold) workloadCeiling(rec sessionshim.Record) time.Duration {
	cfg := h.cfg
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
			Timeout:        h.d.shims.askTimeout(),
			ExpectedShimID: rec.ShimID, ExpectedProcessEpoch: rec.ProcessEpoch,
		},
		HolderID: h.holder, HolderGeneration: generation,
	}
}

// holdAll places (initial) or renews every hold in parallel, so one shim that
// cannot be reached costs the others nothing.
func (h *sessionShimSuccessorHold) holdAll(records []sessionshim.Record, initial bool) {
	for _, rec := range records {
		h.ask(rec, initial)
	}
	h.awaitAsks(nil, nil)
}

// holdAnswering is holdAll without the wait for silent shims: once one has answered,
// it returns when no other has for sessionShimSilentPause. The questions go on. It
// is for the first questions, before anybody knows which shims are silent. Until one
// answers, the machine may be slow, and going on would serve nobody sooner.
func (h *sessionShimSuccessorHold) holdAnswering(records []sessionshim.Record, initial bool) {
	answered := make(chan struct{}, len(records))
	for _, rec := range records {
		done := h.ask(rec, initial)
		go func() {
			<-done
			answered <- struct{}{}
		}()
	}
	var pause <-chan time.Time
	for range records {
		select {
		case <-answered:
			pause = h.d.shims.askPause(sessionShimSilentPause)
		case <-pause:
			h.passOver()
			return
		}
	}
}

// passOver marks the questions in flight, so that nobody waits for them again. A
// session that is still held from an earlier setup counts as unanswered from now
// on: the pass must not dial it before its shim has said that no newer daemon took
// it meanwhile.
func (h *sessionShimSuccessorHold) passOver() {
	h.d.shims.mu.Lock()
	defer h.d.shims.mu.Unlock()
	for id, q := range h.asking {
		q.passedOver = true
		if p, held := h.d.shims.pendingHolds[id]; held {
			p.unanswered = true
			h.d.shims.pendingHolds[id] = p
		}
	}
}

// renewAnswering is holdAll without the wait for silent shims (quietNow). One that
// falls silent now costs a whole exchange, once. It returns early when the renewals
// are to end.
func (h *sessionShimSuccessorHold) renewAnswering(records []sessionshim.Record, initial bool) {
	quiet := h.quietNow()
	for _, rec := range records {
		h.ask(rec, initial)
	}
	h.awaitAsks(quiet, h.stop)
}

// quietNow returns the sessions whose shim left its last question unanswered, or
// has been passed over and still owes the answer.
func (h *sessionShimSuccessorHold) quietNow() map[sessionshim.Identity]bool {
	h.d.shims.mu.RLock()
	defer h.d.shims.mu.RUnlock()
	quiet := maps.Clone(h.quiet)
	for id, q := range h.asking {
		if q.passedOver {
			quiet[id] = true
		}
	}
	return quiet
}

// ask runs holdOne in the background, unless id's shim is already being asked, and
// returns a channel that closes at its end.
func (h *sessionShimSuccessorHold) ask(rec sessionshim.Record, initial bool) <-chan struct{} {
	id := rec.Identity()
	h.d.shims.mu.Lock()
	defer h.d.shims.mu.Unlock()
	if running := h.asking[id]; running != nil {
		return running.done
	}
	done := make(chan struct{})
	if h.released {
		close(done)
		return done
	}
	h.asking[id] = &sessionShimQuestion{done: done}
	if _, held := h.d.shims.pendingHolds[id]; initial && !held {
		h.unplaced[id] = sessionShimUnplacedHold{record: rec, asking: true}
	}
	h.asks.Go(func() {
		defer func() {
			h.d.shims.mu.Lock()
			defer h.d.shims.mu.Unlock()
			if h.unplaced[id].asking {
				delete(h.unplaced, id) // It is held now, or needs no hold.
			}
			delete(h.asking, id)
			close(done)
		}()
		h.holdOne(rec, initial)
	})
	return done
}

// awaitAsks waits for the questions in flight, but not for those to skipped
// sessions, and no longer than until stop closes.
func (h *sessionShimSuccessorHold) awaitAsks(skipped map[sessionshim.Identity]bool, stop <-chan struct{}) {
	h.d.shims.mu.RLock()
	var running []chan struct{}
	for id, q := range h.asking {
		if !skipped[id] {
			running = append(running, q.done)
		}
	}
	h.d.shims.mu.RUnlock()
	for _, done := range running {
		select {
		case <-done:
		case <-stop:
			return
		}
	}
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
	h.askOne(rec, initial, false)
}

// askOne is holdOne. With keepPastLimit, a session whose ceiling has passed is not
// ended.
func (h *sessionShimSuccessorHold) askOne(rec sessionshim.Record, initial, keepPastLimit bool) {
	id := rec.Identity()
	h.d.shims.holdExchanges.Add(1)
	defer h.d.shims.holdExchanges.Add(-1)
	h.d.shims.mu.RLock()
	_, ended := h.d.shims.endedHolds[sessionShimRecordIncarnation(rec)]
	h.d.shims.mu.RUnlock()
	if ended {
		h.drop(id, errors.New("this daemon has ended it"))
		return
	}
	ctx, cancel := h.d.shims.askLimit(h.ctx)
	defer cancel()
	free, ok := h.turn(ctx, id)
	if !ok {
		return // Its shim owes an answer to another question.
	}
	defer free()
	ceiling := h.holdCeiling(rec)
	result, err := h.exchange(ctx, rec, ceiling)
	h.d.shims.mu.Lock()
	delete(h.quiet, id) // renewalFailed puts it back.
	h.d.shims.mu.Unlock()
	switch {
	case err == nil:
		h.store(id, initial, func(p *sessionShimPendingHold) { p.renewed(result) }, rec)
		h.notePastCeiling(id, rec)
	case errors.Is(err, sessionshim.ErrHoldUnsupported):
		if keepPastLimit {
			ceiling = 0
		}
		h.keepAliveLegacy(ctx, rec, initial, ceiling)
	case errors.Is(err, sessionshim.ErrHoldSuperseded):
		h.lose(id, err)
	case errors.Is(err, sessionshim.ErrHoldCeilingReached):
		if !keepPastLimit {
			h.ceilingReached(rec, err)
		}
	case errors.Is(err, sessionshim.ErrKeepAliveRefused):
		h.d.shims.mu.RLock()
		prev, held := h.d.shims.pendingHolds[id]
		h.d.shims.mu.RUnlock()
		if held && !(initial && h.replaces) && result.Hello.SessionID == id.SessionID && result.Hello.Generation > prev.hello.Generation {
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
		h.refuse(rec, initial, result.Hello.Generation, err)
	default:
		h.renewalFailed(rec, initial, err)
	}
}

// refuse records that a shim has a controller or is ending. On a first exchange
// it may only not have noticed yet that its controller is gone, so awaitReleased
// or the next renewal asks again. generation is the last controller's, or zero.
func (h *sessionShimSuccessorHold) refuse(rec sessionshim.Record, initial bool, generation shimwire.Generation, err error) {
	if initial {
		h.d.shims.mu.Lock()
		own := generation != 0 && generation == h.d.shims.passGenerations[rec.Identity()]
		h.unplaced[rec.Identity()] = sessionShimUnplacedHold{record: rec, refused: true, own: own}
		h.asked[rec.Identity()] = time.Time{}
		h.d.shims.mu.Unlock()
	}
	if !initial || !h.replaces {
		h.drop(rec.Identity(), err)
	}
}

// exchange renews one hold. A shim ends a hold when a controller attaches and
// numbers the next one anew, so when the answer to that one was lost, this
// daemon's own hold looks like a newer daemon's. The next number tells them
// apart: the shim answers it with the name of the holder.
func (h *sessionShimSuccessorHold) exchange(ctx context.Context, rec sessionshim.Record, ceiling time.Duration) (sessionshim.HoldResult, error) {
	opts := h.options(rec)
	opts.Ceiling = ceiling
	h.d.shims.mu.RLock()
	unanswered := h.d.shims.pendingHolds[rec.Identity()].unanswered
	oldest, asked := h.asked[rec.Identity()]
	h.d.shims.mu.RUnlock()
	if asked && opts.HolderGeneration == 0 {
		return h.findHold(ctx, rec, opts, oldest)
	}
	result, err := sessionshim.HoldOrphan(ctx, rec, opts)
	if unanswered && opts.HolderGeneration > 0 && errors.Is(err, sessionshim.ErrHoldSuperseded) {
		opts.HolderGeneration++
		result, err = sessionshim.HoldOrphan(ctx, rec, opts)
	}
	return result, err
}

// findHold asks for a session whose holder this daemon does not know. A shim
// names its holder only to the number of that hold and refuses every other one
// without a change, so the numbers are tried in order. A shim without a hold
// accepts the first and assigns its own. Only a hold that began before oldest,
// an older daemon's, is replaced.
func (h *sessionShimSuccessorHold) findHold(ctx context.Context, rec sessionshim.Record, opts sessionshim.HoldOptions, oldest time.Time) (sessionshim.HoldResult, error) {
	for {
		opts.HolderGeneration++
		result, err := sessionshim.HoldOrphan(ctx, rec, opts)
		if !errors.Is(err, sessionshim.ErrHoldSuperseded) {
			return result, err
		}
		if result.Generation == 0 {
			continue // Another number.
		}
		if result.HeldSince.IsZero() || !result.HeldSince.Before(oldest) {
			return result, err
		}
		opts.HolderGeneration = 0
		return sessionshim.HoldOrphan(ctx, rec, opts)
	}
}

// inDoubt records that id's shim may have placed a hold for a request whose answer
// was lost. d.shims.mu must be held.
func (h *sessionShimSuccessorHold) inDoubt(id sessionshim.Identity) {
	if _, ok := h.asked[id]; !ok {
		h.asked[id] = h.firstScan
	}
}

// renewed records the shim's answer to a hold.
func (p *sessionShimPendingHold) renewed(result sessionshim.HoldResult) {
	p.hello, p.deadline, p.generation = result.Hello, result.Deadline, result.Generation
	p.failures, p.unanswered = 0, false
	if !result.HeldSince.IsZero() {
		p.heldSince = result.HeldSince
	}
	if !result.OrphanedSince.IsZero() {
		p.orphanedSince = result.OrphanedSince
	}
}

// store applies update to id's pending entry, creating it only on the
// initial scan.
func (h *sessionShimSuccessorHold) store(id sessionshim.Identity, initial bool, update func(*sessionShimPendingHold), rec sessionshim.Record) {
	h.d.shims.mu.Lock()
	defer h.d.shims.mu.Unlock()
	p, ok := h.d.shims.pendingHolds[id]
	if h.released || (!ok && !initial) {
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
	estimate := seen.Add(-h.cfg.Orphan.Deadline)
	if ceiling > 0 && !h.d.shimNow().Before(estimate.Add(ceiling)) {
		h.ceilingReached(rec, sessionshim.ErrHoldCeilingReached)
		return
	}
	deadline, err := sessionshim.KeepAlive(ctx, rec, h.options(rec).KeepAliveOptions)
	switch {
	case err == nil:
		h.store(id, initial, func(p *sessionShimPendingHold) {
			p.deadline, p.legacy, p.orphanedSince = deadline, true, estimate
			p.failures, p.unanswered = 0, false
		}, rec)
	case errors.Is(err, sessionshim.ErrKeepAliveRefused):
		h.refuse(rec, initial, 0, err)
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
	h.inDoubt(id)
	h.quiet[id] = true
	if h.released {
		h.d.shims.mu.Unlock()
		return
	}
	p, ok := h.d.shims.pendingHolds[id]
	if !ok && initial && rec.OrphanDeadlineUnixNano > 0 {
		// Never reached yet: the deadline its record publishes is the last one
		// known.
		p, ok = sessionShimPendingHold{record: rec, deadline: time.Unix(0, rec.OrphanDeadlineUnixNano)}, true
	}
	if !ok && initial {
		// Its record was read before it lost its controller, so its deadline is
		// not known.
		h.unplaced[id] = sessionShimUnplacedHold{record: rec}
		h.d.shims.mu.Unlock()
		slog.Warn("session shim: a released session did not answer its first hold; asking again",
			"session", id.String(), "error", err)
		return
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
	p.unanswered = true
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
	reason := "This session was ended because the background service on its host restarted and could not " +
		"reconnect it to the control plane in time."
	switch {
	case h.setupLimit > 0 && (ok || h.setupLimit >= h.cfg.Orphan.Deadline):
		// The announced limit is the end, wherever the unheld deadline is. A
		// session that an earlier daemon held up to it was never held by this
		// one, but its shim has just confirmed how long it has been alone.
		reason = fmt.Sprintf("This session was ended because the background service on its host restarted and "+
			"did not become ready to reconnect it within %s.", h.setupLimit)
	case !ok || p.orphanedSince.IsZero():
		return
	case h.d.shimNow().Before(p.orphanedSince.Add(h.cfg.Orphan.Deadline)):
		// One whose unheld deadline is still ahead is not alive because of the
		// hold.
		return
	}
	if p.legacy {
		// A shim that predates holds cannot be cancelled.
		return
	}
	if cerr := h.cancelHeld(rec, p.generation, reason); cerr != nil {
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
	ceiling := sessionShimBaseHoldCeiling(h.cfg.Orphan)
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
		if !p.attached && (end.IsZero() || p.deadline.Before(end)) {
			end = p.deadline
		}
	}
	return end
}

func (h *sessionShimSuccessorHold) renewInterval() time.Duration {
	end, now := h.budgetEnd(), h.d.shimNow()
	interval := sessionShimHoldRenewMax
	if !end.IsZero() {
		interval = min(max(end.Sub(now)/3, h.renewMin()), interval)
	}
	if h.setupLimit > 0 {
		// A session that still had its controller is asked for again in time,
		// and the end of the limit is a renewal of its own: it ends what is
		// still held.
		interval = min(interval, h.cfg.Orphan.Deadline/3)
		if left := h.limitEnd().Sub(now); left > 0 {
			interval = min(interval, max(left, sessionShimHoldSettlePoll))
		} else {
			interval = min(interval, h.renewMin())
		}
		if h.hasUnplaced() {
			interval = min(interval, h.cfg.Orphan.Deadline/sessionShimUnplacedDivisor)
		}
	}
	return interval
}

// limitEnd is the earliest instant the announced limit ends a held session.
func (h *sessionShimSuccessorHold) limitEnd() time.Time {
	h.d.shims.mu.RLock()
	defer h.d.shims.mu.RUnlock()
	end := h.setupEnds
	for _, p := range h.d.shims.pendingHolds {
		if own := p.orphanedSince.Add(h.setupLimit); !p.attached && !p.orphanedSince.IsZero() && own.Before(end) {
			end = own
		}
	}
	return end
}

// renewMin is the shortest renewal interval, less for a very short deadline.
func (h *sessionShimSuccessorHold) renewMin() time.Duration {
	return min(sessionShimHoldRenewMin, h.cfg.Orphan.Deadline/3)
}

func (h *sessionShimSuccessorHold) pendingRecords() []sessionshim.Record {
	h.d.shims.mu.RLock()
	defer h.d.shims.mu.RUnlock()
	records := make([]sessionshim.Record, 0, len(h.d.shims.pendingHolds))
	for _, p := range h.d.shims.pendingHolds {
		if !p.attached {
			records = append(records, p.record)
		}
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
		h.renewAnswering(h.pendingRecords(), false)
		if h.setupLimit > 0 && !h.isSuperseded() {
			// Its last controller may be gone by now.
			h.renewAnswering(h.takeUnplaced(false), true)
			if h.replaces {
				h.leaveForeign()
			}
			if h.limitOver() {
				return
			}
		}
	}
}

// limitOver reports whether the announced limit has passed and left nothing to
// ask for. One orphan deadline later, no session that this daemon did not reach
// can be waiting for it.
func (h *sessionShimSuccessorHold) limitOver() bool {
	h.d.shims.mu.RLock()
	defer h.d.shims.mu.RUnlock()
	now := h.d.shimNow()
	return !now.Before(h.setupEnds) && len(h.d.shims.pendingHolds) == 0 &&
		(len(h.unplaced) == 0 || !now.Before(h.setupEnds.Add(h.cfg.Orphan.Deadline)))
}

// startAdoptionRenewal keeps the sessions an adoption pass has not reached
// yet from their deadline: a pass over many sessions, or with a slow control
// plane, can take longer than one. Each session is renewed on its own, because a
// shim answers nobody else while the pass is connecting to it.
func (h *sessionShimSuccessorHold) startAdoptionRenewal() {
	if h.stopAdoptionRenewal != nil || h.isSuperseded() {
		return
	}
	ctx, cancel := context.WithCancel(h.ctx)
	var renewals sync.WaitGroup
	h.stopAdoptionRenewal = func() {
		cancel()
		renewals.Wait()
	}
	for _, rec := range h.pendingRecords() {
		renewals.Go(func() {
			for {
				wait, held := h.adoptionRenewWait(rec.Identity())
				if !held {
					return
				}
				select {
				case <-h.d.shimAfter(wait):
				case <-ctx.Done():
					return
				}
				h.renewDuringAdoption(ctx, rec)
			}
		})
	}
}

// adoptionRenewWait returns how long id's next renewal can wait, or false when
// it needs none.
func (h *sessionShimSuccessorHold) adoptionRenewWait(id sessionshim.Identity) (time.Duration, bool) {
	h.d.shims.mu.RLock()
	p, ok := h.d.shims.pendingHolds[id]
	h.d.shims.mu.RUnlock()
	if !ok || p.attached {
		return 0, false
	}
	return min(max(p.deadline.Sub(h.d.shimNow())/3, h.renewMin()), sessionShimHoldRenewMax), true
}

// renewDuringAdoption renews one hold while this daemon's own adoption pass may
// be connecting to the same shim. Only a newer holder ends the hold here. A
// refusal means that the shim has a controller, most likely this daemon's, and
// every other answer is settled after the pass.
func (h *sessionShimSuccessorHold) renewDuringAdoption(ctx context.Context, rec sessionshim.Record) {
	id := rec.Identity()
	done, ok := h.turn(ctx, id)
	if !ok {
		return
	}
	defer done()
	ctx, cancel := context.WithTimeout(ctx, sessionshim.DefaultKeepAliveTimeout)
	defer cancel()
	h.d.shims.mu.RLock()
	legacy := h.d.shims.pendingHolds[id].legacy
	h.d.shims.mu.RUnlock()
	var err error
	var renewed func(*sessionShimPendingHold)
	if legacy {
		var deadline time.Time
		deadline, err = sessionshim.KeepAlive(ctx, rec, h.options(rec).KeepAliveOptions)
		renewed = func(p *sessionShimPendingHold) { p.deadline = deadline }
	} else {
		var result sessionshim.HoldResult
		result, err = h.exchange(ctx, rec, h.holdCeiling(rec))
		renewed = func(p *sessionShimPendingHold) { p.renewed(result) }
	}
	switch {
	case err == nil:
		h.store(id, false, renewed, rec)
	case errors.Is(err, sessionshim.ErrHoldSuperseded):
		h.lose(id, err)
	case errors.Is(err, sessionshim.ErrKeepAliveRefused):
		h.store(id, false, func(p *sessionShimPendingHold) { p.attached = true }, rec)
	default:
		h.noAnswer(rec)
	}
}

// noAnswer records that the shim may still act on a request without an answer.
func (h *sessionShimSuccessorHold) noAnswer(rec sessionshim.Record) {
	h.store(rec.Identity(), false, func(p *sessionShimPendingHold) { p.unanswered = true }, rec)
}

// turn waits until nobody else asks id's shim, or reports false when ctx ends
// first. A renewal and stillOurs can ask at the same time. A dial of the pass that
// got through has ended the hold, so the first answer brings a new number, and the
// other question with the old one would look like a newer daemon's hold.
func (h *sessionShimSuccessorHold) turn(ctx context.Context, id sessionshim.Identity) (done func(), ok bool) {
	h.d.shims.mu.Lock()
	token := h.turns[id]
	if token == nil {
		token = make(chan struct{}, 1)
		h.turns[id] = token
	}
	h.d.shims.mu.Unlock()
	select {
	case token <- struct{}{}:
		return func() { <-token }, true
	case <-ctx.Done():
		return nil, false
	}
}

// stillOurs asks the shim itself who has it, directly before the adoption pass
// dials it once more: what this daemon knows from the last renewal can be
// sessionShimHoldRenewMax old. A session with a newer daemon is lost to it. One
// whose shim does not answer is not ours to take either.
func (h *sessionShimSuccessorHold) stillOurs(ctx context.Context, rec sessionshim.Record) bool {
	id := rec.Identity()
	done, ok := h.turn(ctx, id)
	if !ok {
		return false
	}
	defer done()
	h.d.shims.mu.Lock()
	p := h.d.shims.pendingHolds[id]
	h.inDoubt(id)
	h.d.shims.mu.Unlock()
	if p.legacy {
		return true // Its shim does not know holds, and need not answer to say so.
	}
	// A controller that the shim has now came after a hold it granted, or after a
	// record without one.
	released := p.hello.SessionID != "" || rec.Phase == shimwire.PhaseOrphaned
	var foreign error
	giveUp := func() bool {
		if foreign != nil {
			h.lose(id, fmt.Errorf("another daemon's controller is attached: %w", foreign))
		}
		return false
	}
	for unanswered := 0; ; {
		result, err := h.exchange(ctx, rec, h.holdCeiling(rec))
		switch {
		case err == nil:
			h.store(id, false, func(p *sessionShimPendingHold) { p.renewed(result) }, rec)
			return true
		case errors.Is(err, sessionshim.ErrHoldSuperseded):
			h.lose(id, err)
			return false
		case errors.Is(err, sessionshim.ErrHoldUnsupported), errors.Is(err, sessionshim.ErrHoldCeilingReached):
			return true
		case errors.Is(err, sessionshim.ErrKeepAliveRefused):
			if !released || result.Hello.Phase == shimwire.PhaseOrphaned {
				return true // The dial finds out what it is.
			}
			// An earlier dial of this pass may have got through without its answer.
			// The shim soon notices that this controller is gone.
			foreign = err
		default:
			h.noAnswer(rec)
			if unanswered++; unanswered == sessionShimRedialAsks {
				return giveUp()
			}
		}
		select {
		case <-time.After(sessionShimRedialPause):
		case <-ctx.Done():
			return giveUp()
		}
	}
}

// stopRenewing ends the renewals. Idempotent and nil-safe. A hold is stopped and
// replaced only by the one goroutine that runs its setup, or under
// sessionShimSetupMu while none runs.
func (h *sessionShimSuccessorHold) stopRenewing() {
	if h == nil {
		return
	}
	h.stopOnce.Do(func() {
		close(h.stop)
		<-h.done
	})
	if stop := h.stopAdoptionRenewal; stop != nil {
		h.stopAdoptionRenewal = nil
		stop()
	}
}

// recheckBeforeAdoption stops the renewal loop and renews every hold once,
// synchronously, immediately before the adoption pass. That final exchange is
// the generation recheck: a session a newer successor holds, or another
// controller adopted meanwhile, is refused to this one and the pass leaves it
// alone. Stopping the loop first keeps this successor's own adoption from
// being misread as a competitor's. Every hold was just renewed, so each shim
// has a full deadline for the pass, and one the pass has not reached by then is
// renewed again (startAdoptionRenewal).
//
// Nobody waits here for a shim that is known to be silent (quietNow):
// the pass leaves it out (silent), and its session is adopted later on its own
// (session_shim_late.go). One that falls silent just now costs one exchange.
func (h *sessionShimSuccessorHold) recheckBeforeAdoption() {
	if h == nil {
		return
	}
	h.d.shims.adoptingHeld.Store(true)
	h.stopRenewing()
	checked := time.Now()
	silent := h.quietNow()
	for _, rec := range h.pendingRecords() {
		h.ask(rec, false)
	}
	h.awaitAsks(silent, nil)
	if !h.isSuperseded() {
		// The pass may reach these last, so they need a hold as well.
		for _, rec := range h.takeUnplaced(false) {
			h.ask(rec, true)
		}
		h.awaitAsks(silent, nil)
	}
	if h.replaces {
		h.awaitReleased()
	}
	if time.Since(checked) >= sessionShimSilentPause {
		h.recheckAnswering()
	}
	h.startAdoptionRenewal()
}

// silent reports whether the pass has to leave id's shim out: it owes this daemon an
// answer, or it answered too late that it still has a controller, which after an
// earlier pass of this daemon can be a newer daemon's. Nil-safe.
func (h *sessionShimSuccessorHold) silent(id sessionshim.Identity) bool {
	if h == nil {
		return false
	}
	h.d.shims.mu.RLock()
	defer h.d.shims.mu.RUnlock()
	if p, held := h.d.shims.pendingHolds[id]; held {
		return p.unanswered && !p.attached
	}
	u, unplaced := h.unplaced[id]
	return unplaced && (!u.refused || h.replaces)
}

// recheckAnswering asks the held shims that answered last time once more, because
// a newer daemon may have taken one meanwhile. A session whose limit has passed
// does not end here: the pass follows at once and can still adopt it.
func (h *sessionShimSuccessorHold) recheckAnswering() {
	h.d.shims.mu.RLock()
	var answering []sessionshim.Record
	for _, p := range h.d.shims.pendingHolds {
		if !p.unanswered {
			answering = append(answering, p.record)
		}
	}
	h.d.shims.mu.RUnlock()
	var asks sync.WaitGroup
	for _, rec := range answering {
		asks.Go(func() { h.askOne(rec, false, true) })
	}
	asks.Wait()
}

// release stops renewing and forgets every pending hold. Adopted sessions
// are now controlled; anything left lapses one deadline after its last
// renewal. Idempotent and nil-safe.
func (h *sessionShimSuccessorHold) release() {
	if h == nil {
		return
	}
	h.stopRenewing()
	h.cancel()
	h.d.shims.adoptingHeld.Store(false)
	h.d.shims.mu.Lock()
	h.released = true
	clear(h.d.shims.pendingHolds)
	if h.d.shims.successorHold == h {
		h.d.shims.successorHold = nil
	}
	h.d.shims.mu.Unlock()
}

// quiesce stops renewing and ends every question, so that another hold can take
// over what this one knows. Nil-safe.
func (h *sessionShimSuccessorHold) quiesce() {
	if h == nil {
		return
	}
	h.stopRenewing()
	h.cancel()
	h.asks.Wait()
}

func (d *Daemon) sessionShimHoldContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(d.shims.recoveryCtx, sessionshim.DefaultKeepAliveTimeout)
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
	if err := h.cancelHeld(rec, matches[0].generation, "This session was stopped on its host while it waited to be reconnected."); err != nil {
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
	if hold.holdsNothing() {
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

// holdsNothing reports that there is no session to wait for the control plane with.
// One whose first answer is still due counts. Nil-safe.
func (h *sessionShimSuccessorHold) holdsNothing() bool {
	if h == nil {
		return true
	}
	nothing := func() bool {
		h.d.shims.mu.RLock()
		defer h.d.shims.mu.RUnlock()
		return len(h.d.shims.pendingHolds) == 0 && len(h.lost) == 0
	}
	if nothing() {
		h.awaitAsks(nil, nil)
	}
	return nothing()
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
