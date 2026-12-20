package daemon

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/sessionshim"
)

// Typed discovery-abandon causes for workspace preparation. Every sentinel
// below is wrapped alongside errShimDiscoveryAbandonedLiveProcess so
// launchSessionShim stops and reaps the live worker while surfacing a precise,
// machine-readable reason in logs and abort errors.
var (
	// errShimWorkspacePrepStalled reports that a launching worker stayed in
	// workspace preparation with zero new observed progress for
	// WorkspacePrepStallTimeout.
	errShimWorkspacePrepStalled = errors.New("workspace_prep_stalled")

	// errShimWorkspacePrepCeilingExceeded reports that workspace preparation
	// exceeded the overall WorkspacePrepMaxTimeout ceiling even while progress
	// kept arriving.
	errShimWorkspacePrepCeilingExceeded = errors.New("workspace_prep_ceiling_exceeded")

	// errShimPostPrepDiscoveryTimeout reports that workspace preparation
	// finished cleanly, but the worker still failed to publish its discovery
	// record within liveBound measured from preparation completion.
	errShimPostPrepDiscoveryTimeout = errors.New("post_prep_discovery_timeout")
)

const (
	shimAbandonReasonWorkspacePrepStalled = "workspace_prep_stalled"
	shimAbandonReasonWorkspacePrepCeiling = "workspace_prep_ceiling_exceeded"
	shimAbandonReasonPostPrepDiscovery    = "post_prep_discovery_timeout"
	shimAbandonReasonDiscoveryBound       = "discovery_bound_exceeded"
)

// shimDiscoveryAbandonReason maps a discovery-abandon error onto a closed
// structured reason token for logs and operator diagnostics.
func shimDiscoveryAbandonReason(err error) string {
	switch {
	case errors.Is(err, errShimWorkspacePrepStalled):
		return shimAbandonReasonWorkspacePrepStalled
	case errors.Is(err, errShimWorkspacePrepCeilingExceeded):
		return shimAbandonReasonWorkspacePrepCeiling
	case errors.Is(err, errShimPostPrepDiscoveryTimeout):
		return shimAbandonReasonPostPrepDiscovery
	default:
		return shimAbandonReasonDiscoveryBound
	}
}

// launchingShim tracks one in-flight shim launch while it is preparing its
// workspace and awaiting discovery, so ActiveSessions and SessionDetail can
// project "preparing workspace" instead of silence.
type launchingShim struct {
	processEpoch uint64
	handle       SessionHandle
	mode         string
}

type launchingSessionProjection struct {
	State         SessionState
	StatusReason  string
	WorkspacePrep *SessionWorkspacePrepStatus
}

func (d *Daemon) registerLaunchingShim(
	id sessionshim.Identity,
	processEpoch uint64,
	spec SessionSpec,
	project ProjectConfig,
	workarea string,
	workareaRoot string,
	pid int,
) {
	if d.shims == nil {
		return
	}
	handle := SessionHandle{
		SessionID:        spec.SessionID,
		PID:              pid,
		AcceptedAt:       d.shimNow().UTC().Format(time.RFC3339),
		State:            SessionStarting,
		Ownership:        afclient.SessionOwnershipShim,
		WorktreePath:     workarea,
		WorkareaRoot:     workareaRoot,
		ProjectName:      project.ID,
		Repository:       spec.Repository,
		Harness:          spec.Harness,
		AgentCardID:      spec.AgentCardID,
		AgentCardName:    spec.AgentCardName,
		Model:            spec.Model,
		ModelProvider:    sessionDisplaySurface(spec),
		ModelAuthor:      sessionDisplayAxis(spec.ModelAuthor),
		EndpointOperator: sessionDisplayAxis(spec.EndpointOperator),
		Protocol:         sessionDisplayAxis(spec.Protocol),
		WorkType:         spec.WorkType,
		WorkTypeRole:     spec.WorkTypeRole,
	}
	d.shims.mu.Lock()
	if d.shims.launching == nil {
		d.shims.launching = make(map[sessionshim.Identity]launchingShim)
	}
	d.shims.launching[id] = launchingShim{
		processEpoch: processEpoch,
		handle:       handle,
		mode:         spec.Mode,
	}
	d.shims.mu.Unlock()
}

func (d *Daemon) updateLaunchingShimPrep(id sessionshim.Identity, processEpoch uint64, prep *sessionshim.WorkspacePrepRecord) {
	if d.shims == nil {
		return
	}
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	entry, ok := d.shims.launching[id]
	if !ok || entry.processEpoch != processEpoch {
		return
	}
	if prep != nil && prep.State == sessionshim.WorkspacePrepPreparing {
		entry.handle.State = SessionPreparingWorkspace
		entry.handle.StatusReason = SessionStatusReasonPreparingWorkspace
		entry.handle.WorkspacePrep = workspacePrepStatusFromRecord(*prep)
	} else {
		entry.handle.State = SessionStarting
		entry.handle.StatusReason = ""
		entry.handle.WorkspacePrep = nil
	}
	d.shims.launching[id] = entry
}

func (d *Daemon) unregisterLaunchingShim(id sessionshim.Identity, processEpoch uint64) {
	if d.shims == nil {
		return
	}
	d.shims.mu.Lock()
	if entry, ok := d.shims.launching[id]; ok && entry.processEpoch == processEpoch {
		delete(d.shims.launching, id)
	}
	d.shims.mu.Unlock()
}

func (d *Daemon) launchingSessionStatus(sessionID, orgID string) (launchingSessionProjection, bool) {
	if d.shims == nil || sessionID == "" {
		return launchingSessionProjection{}, false
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	for id, entry := range d.shims.launching {
		if id.SessionID != sessionID {
			continue
		}
		if orgID != "" && id.OrgID != orgID {
			continue
		}
		if _, adopted := d.shims.adopted[id]; adopted {
			return launchingSessionProjection{}, false
		}
		return launchingSessionProjection{
			State:         entry.handle.State,
			StatusReason:  entry.handle.StatusReason,
			WorkspacePrep: cloneWorkspacePrepStatus(entry.handle.WorkspacePrep),
		}, true
	}
	return launchingSessionProjection{}, false
}

func workspacePrepStatusFromRecord(rec sessionshim.WorkspacePrepRecord) *SessionWorkspacePrepStatus {
	status := &SessionWorkspacePrepStatus{
		Phase:         rec.Phase,
		Detail:        rec.Detail,
		ProgressSeq:   rec.ProgressSeq,
		BytesObserved: rec.BytesObserved,
	}
	if rec.StartedAtUnixNano > 0 {
		status.StartedAt = time.Unix(0, rec.StartedAtUnixNano).UTC().Format(time.RFC3339)
	}
	if rec.LastProgressUnixNano > 0 {
		status.LastProgressAt = time.Unix(0, rec.LastProgressUnixNano).UTC().Format(time.RFC3339)
	}
	return status
}

func cloneWorkspacePrepStatus(in *SessionWorkspacePrepStatus) *SessionWorkspacePrepStatus {
	if in == nil {
		return nil
	}
	cp := *in
	return &cp
}

// shimPrepTracker observes a launch's non-adoptable workspace-prep sidecar
// across both phases of awaitShimRecord.
//
// Progress timestamps are recorded against the daemon's own monotonic clock
// when ProgressSeq, BytesObserved, Phase, Detail, or State genuinely advances.
// A hung worker that stops writing leaves lastProgressSeenAt frozen, so the
// stall timeout fires deterministically regardless of wall-clock skew.
type shimPrepTracker struct {
	seen                bool
	completed           bool
	prepStartedAt       time.Time
	completedObservedAt time.Time
	lastProgressSeenAt  time.Time
	lastProgressSeq     uint64
	lastBytesObserved   uint64
	lastPhase           string
	lastDetail          string
	completionLogged    bool
}

func (t *shimPrepTracker) inProgress() bool {
	return t.seen && !t.completed
}

func (t *shimPrepTracker) poll(w *shimDiscoveryWait, now time.Time) {
	if w.registry == nil {
		return
	}
	rec, found, err := w.registry.WorkspacePrep(w.id, w.launch.ProcessEpoch)
	if err != nil || !found {
		return
	}
	if !shimWorkspacePrepMatchesLaunch(rec, w.id, w.launch, w.started) {
		return
	}
	switch rec.State {
	case sessionshim.WorkspacePrepComplete:
		if !t.completed {
			if !t.seen {
				t.seen = true
				t.prepStartedAt = now
			}
			t.completed = true
			t.completedObservedAt = now
			t.lastProgressSeenAt = now
			t.lastProgressSeq = rec.ProgressSeq
			t.lastBytesObserved = rec.BytesObserved
			t.lastPhase = rec.Phase
			t.lastDetail = rec.Detail
			if w.onPrepUpdate != nil {
				cp := rec
				w.onPrepUpdate(&cp)
			}
		}
	case sessionshim.WorkspacePrepPreparing:
		if t.completed {
			return
		}
		if !t.seen {
			t.seen = true
			t.prepStartedAt = now
			t.lastProgressSeenAt = now
			t.lastProgressSeq = rec.ProgressSeq
			t.lastBytesObserved = rec.BytesObserved
			t.lastPhase = rec.Phase
			t.lastDetail = rec.Detail
			if w.onPrepUpdate != nil {
				cp := rec
				w.onPrepUpdate(&cp)
			}
			return
		}
		if rec.ProgressSeq > t.lastProgressSeq ||
			rec.BytesObserved > t.lastBytesObserved ||
			rec.Phase != t.lastPhase ||
			rec.Detail != t.lastDetail {
			t.lastProgressSeenAt = now
			t.lastProgressSeq = rec.ProgressSeq
			t.lastBytesObserved = rec.BytesObserved
			t.lastPhase = rec.Phase
			t.lastDetail = rec.Detail
			if w.onPrepUpdate != nil {
				cp := rec
				w.onPrepUpdate(&cp)
			}
		}
	}
}

// shimWorkspacePrepMatchesLaunch enforces the same incarnation-binding check
// as shimDiscoveryRecordMatchesLaunch: a prep sidecar from a different PID,
// OS start time, or process epoch can never extend this launch's deadline.
func shimWorkspacePrepMatchesLaunch(
	rec sessionshim.WorkspacePrepRecord,
	id sessionshim.Identity,
	launch sessionshim.Launch,
	started sessionshim.ProcessIdentity,
) bool {
	if started.StartedAt == 0 || rec.ProcessStartedAt == 0 {
		return false
	}
	if rec.OrgID != id.OrgID || rec.SessionID != id.SessionID ||
		rec.ProcessEpoch != launch.ProcessEpoch || rec.PID != started.PID {
		return false
	}
	return rec.ProcessIdentity().Matches(started)
}

func (w *shimDiscoveryWait) effectivePrepStallBound() time.Duration {
	if w.prepStallBound > 0 {
		return w.prepStallBound
	}
	if w.liveBound > 0 {
		return shimWorkspacePrepStallFactor * w.liveBound
	}
	return 0
}

func (w *shimDiscoveryWait) effectivePrepMaxBound() time.Duration {
	if w.prepMaxBound > 0 {
		return w.prepMaxBound
	}
	stall := w.effectivePrepStallBound()
	if stall > defaultWorkspacePrepMaxTimeout {
		return stall
	}
	return defaultWorkspacePrepMaxTimeout
}

func (w *shimDiscoveryWait) checkPrepBounds(tracker *shimPrepTracker, start, now time.Time) error {
	if !tracker.inProgress() {
		return nil
	}
	if stallBound := w.effectivePrepStallBound(); stallBound > 0 {
		silentFor := now.Sub(tracker.lastProgressSeenAt)
		if silentFor >= stallBound {
			return w.stalledPrepError(start, tracker, silentFor)
		}
	}
	if maxBound := w.effectivePrepMaxBound(); maxBound > 0 {
		prepElapsed := now.Sub(tracker.prepStartedAt)
		if prepElapsed >= maxBound {
			return w.prepCeilingError(start, tracker, prepElapsed)
		}
	}
	return nil
}

func (w *shimDiscoveryWait) stalledPrepError(start time.Time, tracker *shimPrepTracker, silentFor time.Duration) error {
	phase := tracker.lastPhase
	if phase == "" {
		phase = "unknown"
	}
	slog.Error("session shim: workspace preparation stalled with no progress; abandoning live worker",
		"session", w.id.String(), "pid", w.started.PID,
		"reason", shimAbandonReasonWorkspacePrepStalled,
		"phase", phase,
		"silentFor", silentFor.Round(time.Millisecond).String(),
		"bytesObserved", tracker.lastBytesObserved,
		"elapsed", time.Since(start).Round(time.Millisecond).String())
	return fmt.Errorf("waiting for discovery record: %w: %w (phase=%s, no progress for %s, bytes=%d, total elapsed %s)",
		errShimDiscoveryAbandonedLiveProcess, errShimWorkspacePrepStalled,
		phase, silentFor.Round(time.Millisecond), tracker.lastBytesObserved,
		time.Since(start).Round(time.Millisecond))
}

func (w *shimDiscoveryWait) prepCeilingError(start time.Time, tracker *shimPrepTracker, prepElapsed time.Duration) error {
	phase := tracker.lastPhase
	if phase == "" {
		phase = "unknown"
	}
	slog.Error("session shim: workspace preparation exceeded overall ceiling; abandoning live worker",
		"session", w.id.String(), "pid", w.started.PID,
		"reason", shimAbandonReasonWorkspacePrepCeiling,
		"phase", phase,
		"prepElapsed", prepElapsed.Round(time.Millisecond).String(),
		"bytesObserved", tracker.lastBytesObserved,
		"elapsed", time.Since(start).Round(time.Millisecond).String())
	return fmt.Errorf("waiting for discovery record: %w: %w (phase=%s, prep elapsed %s, bytes=%d, total elapsed %s)",
		errShimDiscoveryAbandonedLiveProcess, errShimWorkspacePrepCeilingExceeded,
		phase, prepElapsed.Round(time.Millisecond), tracker.lastBytesObserved,
		time.Since(start).Round(time.Millisecond))
}

func (w *shimDiscoveryWait) postPrepTimeoutError(start time.Time, tracker *shimPrepTracker, lastErr error) error {
	postPrepElapsed := time.Since(tracker.completedObservedAt).Round(time.Millisecond)
	return fmt.Errorf("waiting for discovery record: %w: %w (%s after workspace preparation completed, total elapsed %s, last read: %v)",
		errShimDiscoveryAbandonedLiveProcess, errShimPostPrepDiscoveryTimeout,
		postPrepElapsed, time.Since(start).Round(time.Millisecond), lastErr)
}
