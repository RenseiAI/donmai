package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

// The session setup is what turns released shims into adopted sessions: the
// startup pass, and for an embedder that finishes its composition later, the
// whole of InstallSessionShimComposition. Two rules hold for both.
//
// A failure that concerns every session is retried. The released shims are held
// again at once, and the setup runs again after a short backoff. Each failure is
// logged and shown in the diagnostics, and the last one is returned.
//
// Shims are held for as long as an announced setup is still to come
// (Options.SessionShimPendingSetup): from the start of the daemon, through any
// number of failed installs, until one succeeds, AbandonSessionShimSetup is
// called, or the announced limit is reached. A session still held at the limit is
// ended with a recorded reason, so none stays on a host without an owner for
// ever.

const (
	sessionShimSetupBackoffBase = 250 * time.Millisecond
	sessionShimSetupBackoffMax  = 5 * time.Second
	// A caller that announced its setup retries by itself, so one install spends
	// only this fraction of the orphan deadline on its own attempts.
	sessionShimAnnouncedRetryDivisor = 3
	// A shim refuses a hold until it has noticed that its controller is gone,
	// which takes it a moment after this daemon closes one.
	sessionShimHoldSettle     = 10 * time.Second
	sessionShimHoldSettlePoll = 20 * time.Millisecond
)

// SessionShimPendingSetup announces a session setup that will be installed after
// Start. It carries what the daemon needs to hold released sessions until then;
// each field means what the field of the same name in SessionShimConfig does,
// and should have the same value.
type SessionShimPendingSetup struct {
	// RegistryDir is the shim registry the setup will use. Empty means the
	// default directory. An install that names another one is refused.
	RegistryDir string
	// ControllerID names this daemon as the holder. Empty generates one.
	ControllerID string
	// Orphan is the orphan policy the setup will use.
	Orphan sessionshim.OrphanPolicy
	// LineageLive reports whether an interactive session is still wanted. With
	// an ExternalReleaseThreshold in Orphan and without this check, interactive
	// sessions are held only up to the ceiling that threshold implies.
	LineageLive func(context.Context, sessionshim.Identity) bool
	// HoldLimit is how long sessions are held without a successful install,
	// counted from the start of the daemon and, for a session no daemon has
	// controlled since, from the loss of its last controller. Zero or less means
	// SessionShimDefaultHoldCeiling (10 minutes).
	HoldLimit time.Duration
}

// sessionShimAnnouncedSetup is an announced setup that has neither succeeded nor
// been abandoned.
type sessionShimAnnouncedSetup struct {
	cfg   SessionShimConfig
	limit time.Duration
	ends  time.Time
}

// holdLimits returns the announced limit and its end, or zeros.
func (a *sessionShimAnnouncedSetup) holdLimits() (time.Duration, time.Time) {
	if a == nil {
		return 0, time.Time{}
	}
	return a.limit, a.ends
}

// AbandonSessionShimSetup reports that the session setup announced with
// Options.SessionShimPendingSetup will not follow. The daemon stops holding the
// released sessions; each is then back on its ordinary orphan deadline. An
// install that is running at that moment is not interrupted, but the sessions are
// not held again if it fails. It is safe to call at any time and more than once. A
// process that is about to exit need not call it.
func (d *Daemon) AbandonSessionShimSetup(reason string) {
	if d.shims == nil {
		return
	}
	d.sessionShimSetupMu.Lock()
	defer d.sessionShimSetupMu.Unlock()
	d.shims.mu.Lock()
	announced := d.shims.setupPending
	d.shims.setupPending = nil
	d.shims.setupClosed = true
	d.shims.mu.Unlock()
	if announced == nil {
		return
	}
	slog.Warn("session shim: no session setup will follow; released sessions are no longer held", "reason", reason)
	if !d.installingComposition.Load() {
		d.currentSessionShimHold().release()
	}
}

// announceSessionShimSetup starts the limit of the setup the options announce,
// if any, and returns it.
func (d *Daemon) announceSessionShimSetup() *sessionShimAnnouncedSetup {
	declared := d.opts.SessionShimPendingSetup
	if declared == nil {
		return nil
	}
	limit := declared.HoldLimit
	if limit <= 0 {
		limit = SessionShimDefaultHoldCeiling
	}
	announced := &sessionShimAnnouncedSetup{
		cfg: resolveSessionShimConfig(SessionShimConfig{
			RegistryDir: declared.RegistryDir, ControllerID: declared.ControllerID,
			Orphan: declared.Orphan, LineageLive: declared.LineageLive,
		}),
		limit: limit, ends: d.shimNow().Add(limit),
	}
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	if d.shims.setupClosed {
		return nil
	}
	d.shims.setupPending = announced
	return announced
}

func (d *Daemon) announcedSessionShimSetup() *sessionShimAnnouncedSetup {
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return d.shims.setupPending
}

// finishSessionShimHold ends a setup attempt for good: the hold goes, unless an
// announced setup is still to come.
func (d *Daemon) finishSessionShimHold(succeeded bool) {
	d.shims.mu.Lock()
	if succeeded {
		d.shims.setupPending = nil
		d.shims.setupClosed = true
	}
	keep := d.shims.setupPending != nil
	d.shims.mu.Unlock()
	if !keep {
		d.releaseSessionShimSetupHold()
	}
}

// releaseSessionShimSetupHold ends the hold of a setup. One over sessions that are
// adopted later ends by itself.
func (d *Daemon) releaseSessionShimSetupHold() {
	if h := d.currentSessionShimHold(); h != nil && !h.late {
		h.release()
	}
}

// sessionShimSetupInvalid marks a configuration error: trying again cannot help.
type sessionShimSetupInvalid struct{ err error }

func (e *sessionShimSetupInvalid) Error() string { return e.err.Error() }
func (e *sessionShimSetupInvalid) Unwrap() error { return e.err }

// sessionShimSetupRetry is the state of one setup that keeps being tried.
type sessionShimSetupRetry struct {
	attempts int
	budget   time.Duration
	ends     time.Time
	// wanted is SessionShimConfig.RetryInstallFailure, or nil.
	wanted func(error) bool
}

// sessionShimSetupFinal reports a setup failure another attempt cannot cure, or
// one its caller has to decide about.
func sessionShimSetupFinal(err error) bool {
	var invalid *sessionShimSetupInvalid
	var founding *SessionShimFoundingRefused
	var durability *SessionShimDurabilityRefused
	return errors.As(err, &invalid) || errors.As(err, &founding) || errors.As(err, &durability) ||
		errors.Is(err, ErrSessionShimSuccessorSuperseded) || sessionShimReadinessDecisive(err)
}

// again records one failed attempt and waits until the next one is due. It
// reports false when there is to be none. The sessions are held meanwhile.
func (r *sessionShimSetupRetry) again(ctx context.Context, d *Daemon, cfg SessionShimConfig, err error) bool {
	r.attempts++
	message := err.Error()
	d.sessionShimSetupFailure.Store(&message)
	if ctx.Err() != nil || d.shims.recoveryCtx.Err() != nil || sessionShimSetupFinal(err) || !sessionShimsAtStake(cfg) {
		return false
	}
	if r.wanted != nil && !r.wanted(err) {
		return false
	}
	now := d.shimNow()
	if r.ends.IsZero() {
		r.ends = now.Add(r.budget)
	}
	wait := sessionShimSetupBackoffBase << min(r.attempts-1, 10)
	wait = min(wait, sessionShimSetupBackoffMax, cfg.Orphan.Deadline/startupRepairBackoffDivisor)
	if now.Add(wait).After(r.ends) {
		slog.Error("session shim: the session setup kept failing for every session; giving up",
			"attempts", r.attempts, "error", err)
		return false
	}
	slog.Error("session shim: the session setup failed for every session; trying again",
		"attempt", r.attempts, "retryIn", wait, "until", r.ends, "error", err)
	select {
	case <-d.shimAfter(wait):
		return true
	case <-ctx.Done():
	case <-d.shims.recoveryCtx.Done():
	}
	return false
}

// sessionShimsAtStake reports whether a failed setup may cost a session: a live
// shim is on record, or the record cannot be read.
func sessionShimsAtStake(cfg SessionShimConfig) bool {
	if _, err := os.Stat(cfg.RegistryDir); errors.Is(err, fs.ErrNotExist) {
		return false
	}
	registry, err := sessionshim.NewRegistry(cfg.RegistryDir)
	if err != nil {
		return true
	}
	entries, err := registry.Scan()
	if err != nil {
		return true
	}
	for _, entry := range entries {
		if entry.Err != nil {
			continue
		}
		rec := entry.Record
		if sessionShimIncarnationStillLive(registry, rec.Identity(), rec.ShimID, rec.ProcessEpoch) {
			return true
		}
	}
	return false
}

// adoptSessionShimsAtStartup runs the startup pass until it succeeds or its
// retry ends.
func (d *Daemon) adoptSessionShimsAtStartup(ctx context.Context) error {
	cfg := d.sessionShimConfig()
	deadline := cfg.Orphan.Deadline
	retry := sessionShimSetupRetry{budget: deadline - startupDeadlineReserve(deadline)}
	for {
		var err error
		if retry.attempts > 0 {
			err = d.reopenSessionShimAdoption()
		}
		if err == nil {
			err = d.adoptHeldSessionShims(ctx)
		}
		if err == nil {
			d.sessionShimSetupFailure.Store(nil)
			return nil
		}
		if !cfg.EnableAdoption {
			return err
		}
		d.holdReleasedSessionShims(cfg, true)
		d.reportUninstalledSessionShimCarriers(cfg)
		if !retry.again(ctx, d, cfg, err) {
			return err
		}
	}
}

// adoptHeldSessionShims rechecks the hold in effect and runs one adoption pass.
func (d *Daemon) adoptHeldSessionShims(ctx context.Context) error {
	if d.sessionShimConfig().EnableAdoption {
		hold := d.currentSessionShimHold()
		hold.recheckBeforeAdoption()
		if hold.isSuperseded() {
			return fmt.Errorf("session shim: %w", ErrSessionShimSuccessorSuperseded)
		}
	}
	return d.adoptSessionShims(ctx)
}

// reopenSessionShimAdoption resolves readiness again before another pass and
// lowers the fence a withdrawn readiness left behind.
func (d *Daemon) reopenSessionShimAdoption() error {
	if err := d.sessionShimReadinessGate(sessionShimReadinessResolveNow); err != nil {
		return err
	}
	d.shims.mu.RLock()
	pending := len(d.shims.pendingHeartbeatAcks)
	d.shims.mu.RUnlock()
	if pending == 0 {
		d.lowerSessionShimReadinessFence()
	}
	return nil
}

// checkpointSessionShimAdoptionFence returns a function that takes back what a
// pass did to the admission fence. The adoption revisions it retained stay: the
// control plane has them. Without this, a second pass finds the fence raised for
// a heartbeat nobody is going to send, and prepares nothing.
func (d *Daemon) checkpointSessionShimAdoptionFence() func() {
	withdrawn := d.sessionShimReadinessWithdrawn.Load()
	d.shims.mu.RLock()
	pending := maps.Clone(d.shims.pendingHeartbeatAcks)
	d.shims.mu.RUnlock()
	return func() {
		d.shims.mu.Lock()
		defer d.shims.mu.Unlock()
		d.shims.pendingHeartbeatAcks = pending
		if !withdrawn && !d.sessionShimProofWithdrawn.Load() {
			d.sessionShimReadinessWithdrawn.Store(false)
		}
	}
}

// uninstallAdoptedSessionShims lets go of every session a failed setup adopted,
// so that the next attempt starts from released shims. Their old consumers find
// nothing of theirs left and recover nothing. The embedder is told that each
// carrier is gone by reportUninstalledSessionShimCarriers, which the caller runs
// after it has held the sessions again and before it prepares a new carrier.
func (d *Daemon) uninstallAdoptedSessionShims() {
	d.shims.mu.Lock()
	adopted, failures := d.shims.adopted, d.shims.startupFailures
	d.shims.adopted = make(map[sessionshim.Identity]adoptedShim)
	d.shims.quarantined = nil
	d.shims.unanswered = nil
	d.shims.startupFailures = make(map[*sessionshim.Controller]*startupActivationFailure)
	for id, entry := range adopted {
		d.shims.clearFailedActivationLocked(shimIncarnationFor(entry.adoption))
		if entry.carrierBound {
			d.shims.uninstalledCarriers = append(d.shims.uninstalledCarriers, id)
		}
	}
	for _, failure := range failures {
		if failure.unreported {
			d.shims.uninstalledCarriers = append(d.shims.uninstalledCarriers, failure.id)
		}
	}
	d.shims.adoptionComplete = false
	d.shims.adoptionCompletedAtUnixNano = 0
	d.shims.carrierActivationComplete = false
	for _, retry := range d.shims.recoveryRetries {
		retry.cancel()
	}
	d.shims.mu.Unlock()
	d.failPendingSessionShimActivations()
	for _, failure := range failures {
		close(failure.released)
	}
	for _, entry := range adopted {
		if entry.controller != nil {
			_ = entry.controller.Close()
		}
	}
}

// reportUninstalledSessionShimCarriers tells the embedder which of the carriers
// it activated are gone, and returns once it has been told of all.
func (d *Daemon) reportUninstalledSessionShimCarriers(cfg SessionShimConfig) {
	d.shims.mu.Lock()
	gone := d.shims.uninstalledCarriers
	d.shims.uninstalledCarriers = nil
	d.shims.mu.Unlock()
	var told sync.WaitGroup
	for _, id := range gone {
		told.Go(func() { d.raiseSessionShimCarrierBindLost(cfg, id) })
	}
	told.Wait()
}

// currentSessionShimHold returns the hold in effect, or nil.
func (d *Daemon) currentSessionShimHold() *sessionShimSuccessorHold {
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return d.shims.successorHold
}

// holdReleasedSessionShims replaces the hold in effect with a fresh one over
// every released session in cfg's registry. The sessions a newer daemon has taken
// over stay lost. After a failed attempt an announced limit that has passed
// meanwhile ends the sessions here, with the reason; before one, they are left to
// the attempt.
func (d *Daemon) holdReleasedSessionShims(cfg SessionShimConfig, afterFailure bool) {
	previous := d.currentSessionShimHold()
	previous.quiesce()
	if previous.isSuperseded() {
		return
	}
	announced := d.announcedSessionShimSetup()
	if !afterFailure && announced != nil && !d.shimNow().Before(announced.ends) {
		previous.release()
		return
	}
	if _, err := os.Stat(cfg.RegistryDir); err == nil {
		// An empty hold can be released before the first cleanup pass.
		d.seenShimRegistries.Store(filepath.Clean(cfg.RegistryDir), struct{}{})
	} else if previous == nil {
		// Nothing was ever launched here, and looking must not create it.
		return
	}
	registry, err := sessionshim.NewRegistry(cfg.RegistryDir)
	if err != nil {
		slog.Warn("session shim: the hold could not open the registry", "error", err)
		if previous == nil {
			return
		}
		// What was held before is still known, and is what must not lapse now.
		registry = previous.registry
	}
	d.shims.mu.Lock()
	d.shims.noteRegistryLocked(registry)
	d.shims.mu.Unlock()
	d.placeSessionShimHold(cfg, registry, previous, announced, afterFailure)
}

// placeSessionShimHold scans registry and holds every orphaned shim in it.
func (d *Daemon) placeSessionShimHold(
	cfg SessionShimConfig, registry *sessionshim.Registry,
	previous *sessionShimSuccessorHold, announced *sessionShimAnnouncedSetup, afterFailure bool,
) *sessionShimSuccessorHold {
	h := newSessionShimSuccessorHold(d, registry, cfg)
	h.setupLimit, h.setupEnds = announced.holdLimits()
	h.replaces = previous != nil || afterFailure
	entries, err := registry.Scan()
	if err != nil {
		slog.Warn("session shim: successor hold could not scan the registry", "error", err)
		if previous == nil {
			return nil
		}
	}
	d.shims.mu.Lock()
	for id, p := range d.shims.pendingHolds {
		p.attached = false
		d.shims.pendingHolds[id] = p
	}
	d.shims.mu.Unlock()
	var records []sessionshim.Record
	if err != nil {
		records = previous.pendingRecords()
	}
	for _, entry := range entries {
		if entry.Err == nil && !previous.lostSession(entry.Record.Identity()) {
			records = append(records, entry.Record)
		}
	}
	d.shims.mu.Lock()
	if previous != nil {
		maps.Copy(h.lost, previous.lost)
		// Keeps what inDoubt below cannot know: that a shim had no hold when it was
		// asked, so that every one since is a newer daemon's, whatever the clock says.
		maps.Copy(h.asked, previous.asked)
		maps.Copy(h.quiet, previous.quiet)
		// A shim answers a renewal with the holder it knows, so the name stays,
		// whatever controller id the setup itself uses.
		h.holder = previous.holder
		// The entries stay: each carries the generation that proves to its shim
		// that no newer daemon has held it since. This daemon's own pass is over.
		known := make(map[sessionshim.Identity]struct{}, len(records))
		for _, rec := range records {
			known[rec.Identity()] = struct{}{}
		}
		for id := range d.shims.pendingHolds {
			if _, ok := known[id]; !ok {
				delete(d.shims.pendingHolds, id)
			}
		}
	}
	d.shims.successorHold = h
	if h.replaces {
		// Only a daemon's first request may take a session from another one.
		for _, rec := range records {
			h.inDoubt(rec.Identity())
		}
	}
	d.shims.mu.Unlock()
	if err == nil {
		h.pruneLegacyFirstSeen(records)
		pruneSessionShimEndReasons(registry.Dir(), d.shimNow())
	}
	h.holdAnswering(records, true)
	if h.replaces {
		h.awaitReleased()
	}
	d.shims.mu.Lock()
	held := len(d.shims.pendingHolds)
	idle := held == 0
	for _, u := range h.unplaced {
		// Without an announced setup, nobody asks a shim again that refused.
		idle = idle && u.refused && h.setupLimit == 0
	}
	if idle && len(h.lost) == 0 {
		d.shims.successorHold = nil
	}
	d.shims.mu.Unlock()
	if idle {
		close(h.done)
		if len(h.lost) > 0 {
			// Kept so that the sessions a newer daemon took over stay lost.
			return h
		}
		h.cancel()
		return nil
	}
	slog.Info("session shim: successor holds released sessions while it waits for authority",
		"held", held, "holder", h.holder, "until", h.setupEnds)
	go h.renewLoop()
	return h
}

// awaitReleased places the holds a shim refused because it had not noticed yet
// that this daemon closed its controller. One that still refuses at the end is
// left alone, unless it still has that controller. The renewals ask that one
// again, and one that does not answer.
func (h *sessionShimSuccessorHold) awaitReleased() {
	settle := min(sessionShimHoldSettle, h.cfg.Orphan.Deadline/3)
	for ends := time.Now().Add(settle); h.d.shims.recoveryCtx.Err() == nil; {
		refused := h.takeUnplaced(true)
		if len(refused) == 0 {
			return
		}
		time.Sleep(sessionShimHoldSettlePoll)
		h.holdAll(refused, true)
		if !time.Now().Before(ends) {
			h.leaveForeign()
			return
		}
	}
}

// leaveForeign gives up the sessions whose shim refused a hold because of a
// controller that is not this daemon's own.
func (h *sessionShimSuccessorHold) leaveForeign() {
	h.d.shims.mu.Lock()
	var foreign []sessionshim.Identity
	for id, u := range h.unplaced {
		if u.refused && !u.own {
			foreign = append(foreign, id)
			delete(h.unplaced, id)
		}
	}
	h.d.shims.mu.Unlock()
	for _, id := range foreign {
		h.leave(id)
	}
}

// rememberPassControllers records the controllers a startup pass got, so that a
// shim that is slow to notice their end is not taken for a newer daemon's.
func (d *Daemon) rememberPassControllers(controllers []*sessionshim.Controller) {
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	for _, c := range controllers {
		d.shims.passGenerations[c.Identity()] = c.Generation()
	}
}

// leave gives one session up without concluding that this daemon is superseded.
func (h *sessionShimSuccessorHold) leave(id sessionshim.Identity) {
	h.d.shims.mu.Lock()
	h.lost[id] = struct{}{}
	h.removeLocked(id)
	h.d.shims.mu.Unlock()
	slog.Warn("session shim: another controller is attached to this session; leaving it alone", "session", id.String())
}

// takeUnplaced removes the sessions without a first hold and returns them: all,
// or only those whose shim refused it.
func (h *sessionShimSuccessorHold) takeUnplaced(refusedOnly bool) []sessionshim.Record {
	h.d.shims.mu.Lock()
	defer h.d.shims.mu.Unlock()
	taken := make([]sessionshim.Record, 0, len(h.unplaced))
	for id, u := range h.unplaced {
		if !u.asking && (u.refused || !refusedOnly) {
			taken = append(taken, u.record)
			delete(h.unplaced, id)
		}
	}
	return taken
}

func (h *sessionShimSuccessorHold) hasUnplaced() bool {
	h.d.shims.mu.RLock()
	defer h.d.shims.mu.RUnlock()
	return len(h.unplaced) > 0
}

// sessionShimSetupRegistryMismatch refuses an install whose registry is not the
// announced one: the held sessions would never be adopted by it.
func sessionShimSetupRegistryMismatch(announced *sessionShimAnnouncedSetup, cfg SessionShimConfig) error {
	if announced == nil || filepath.Clean(announced.cfg.RegistryDir) == filepath.Clean(cfg.RegistryDir) {
		return nil
	}
	return fmt.Errorf("session shim: the setup uses registry %q, but %q was announced", cfg.RegistryDir, announced.cfg.RegistryDir)
}
