package activity

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/agent"
)

// Activity-capture context marker wire vocabulary.
const (
	// ActivityCaptureContextKey is the contextKey carried on activity-capture
	// health markers (stale and resumed).
	ActivityCaptureContextKey = "activityCapture"

	// ActivityCaptureResumedValue is the contextValue emitted once when
	// delivery resumes after one or more dropped events.
	ActivityCaptureResumedValue = "resumed"

	// ActivityCaptureStaleValue is the contextValue emitted once when the
	// capture-health tracker enters the stale state.
	ActivityCaptureStaleValue = "stale"

	// ActivityCaptureStaleSubtype is the runner-internal SystemEvent subtype
	// mapped by Poster into the activityCapture=stale context activity.
	ActivityCaptureStaleSubtype = "activity_capture_stale"
)

// Capture states reported on interactive heartbeats and tracked per session.
const (
	CaptureStatusLive  = "live"
	CaptureStatusStale = "stale"
)

// Fixed vocabulary of stale capture reasons.
const (
	CaptureReasonRelayMissing         = "relay_missing"
	CaptureReasonRelayUnrecoverable   = "relay_unrecoverable"
	CaptureReasonTranscriptUnreadable = "transcript_unreadable"
	CaptureReasonDeliveryFailing      = "delivery_failing"
	CaptureReasonCredentialsRefused   = "credentials_refused"
	CaptureReasonUnrecognized         = "unrecognized"
)

// Fixed vocabulary of explicit interactive input states.
const (
	InputStateWorking          = "working"
	InputStateAwaitingInput    = "awaiting_input"
	InputStateAwaitingApproval = "awaiting_approval"
	InputStateUnknown          = "unknown"
)

// CanonicalCaptureReason validates reason against the fixed stale-reason
// vocabulary, returning CaptureReasonUnrecognized for anything else so no
// free-form text ever reaches wire markers.
func CanonicalCaptureReason(reason string) string {
	switch strings.TrimSpace(reason) {
	case CaptureReasonRelayMissing,
		CaptureReasonRelayUnrecoverable,
		CaptureReasonTranscriptUnreadable,
		CaptureReasonDeliveryFailing,
		CaptureReasonCredentialsRefused:
		return strings.TrimSpace(reason)
	default:
		return CaptureReasonUnrecognized
	}
}

// CaptureResumedContent formats the fixed-vocabulary Content for an
// activityCapture=resumed context marker. No free-form text is included.
func CaptureResumedContent(dropped int, from, to time.Time) string {
	return fmt.Sprintf(
		"activity capture resumed: dropped=%d from=%s to=%s",
		dropped,
		from.UTC().Format(time.RFC3339),
		to.UTC().Format(time.RFC3339),
	)
}

// CaptureStaleContent formats the fixed-vocabulary Content for an
// activityCapture=stale context marker.
func CaptureStaleContent(reason string) string {
	return "activity capture stale: reason=" + CanonicalCaptureReason(reason)
}

// CaptureStaleEvent constructs the SystemEvent the runner sends through its
// activity sink when the capture-health tracker enters stale.
func CaptureStaleEvent(reason string) agent.SystemEvent {
	return agent.SystemEvent{
		Subtype: ActivityCaptureStaleSubtype,
		Message: CanonicalCaptureReason(reason),
	}
}

// IsCaptureObservation reports whether ev is a genuine harness observation
// (relay lifecycle moment, conversation/rollout record, assistant/tool/usage
// event) rather than an internal health/control event.
func IsCaptureObservation(ev agent.Event) bool {
	if ev == nil {
		return false
	}
	switch e := ev.(type) {
	case agent.AssistantTextEvent,
		agent.ToolUseEvent,
		agent.ToolResultEvent,
		agent.ToolProgressEvent,
		agent.LlmCallEvent,
		agent.ReasoningEvent,
		agent.ContextUsageEvent,
		agent.InteractiveRequestEvent:
		return true
	case agent.SystemEvent:
		switch e.Subtype {
		case agent.SystemSubtypeHarnessLifecycle,
			"user_message",
			"turn_completed",
			"task_complete",
			"reasoning":
			return true
		}
	}
	return false
}

// CaptureSnapshot is a point-in-time read-only view of a session's
// activity-capture and input-state liveness.
type CaptureSnapshot struct {
	State          string
	Since          time.Time
	Reason         string
	LastObservedAt time.Time
	InputState     string
}

// CaptureTransition reports whether an observation caused a state transition
// between live and stale.
type CaptureTransition struct {
	EnteredStale  bool
	RecoveredLive bool
	Reason        string
}

// CaptureTrackerConfig configures a CaptureTracker.
type CaptureTrackerConfig struct {
	// Now overrides time.Now for deterministic tests.
	Now func() time.Time
	// RequireDelivery requires a successful delivery confirmation (via
	// ObserveDelivery) in addition to a captured observation before
	// transitioning from stale back to live. Interactive sessions wired to a
	// Poster set this to true.
	RequireDelivery bool
}

// CaptureTracker tracks per-session activity-capture health and explicit input
// state for interactive sessions. Safe for concurrent use.
type CaptureTracker struct {
	mu              sync.Mutex
	nowFn           func() time.Time
	requireDelivery bool

	state          string
	stateSince     time.Time
	reason         string
	lastObservedAt time.Time
	rawInputState  string

	relayReason      string
	transcriptReason string
	deliveryReason   string

	capturedAfterFailure  bool
	deliveredAfterFailure bool
	pendingObservedAt     time.Time
}

// NewCaptureTracker returns a new CaptureTracker initialized in the live state
// with input state unknown.
func NewCaptureTracker(cfg CaptureTrackerConfig) *CaptureTracker {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &CaptureTracker{
		nowFn:           nowFn,
		requireDelivery: cfg.RequireDelivery,
		state:           CaptureStatusLive,
		stateSince:      nowFn().UTC(),
		rawInputState:   InputStateUnknown,
	}
}

func (t *CaptureTracker) now(at time.Time) time.Time {
	if !at.IsZero() {
		return at.UTC()
	}
	return t.nowFn().UTC()
}

// Snapshot returns a read-only snapshot of the current capture and input state.
// While capture is stale, InputState is always reported as InputStateUnknown
// and LastObservedAt remains frozen at the last captured observation before
// entering stale.
func (t *CaptureTracker) Snapshot() CaptureSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	inputState := t.rawInputState
	if t.state == CaptureStatusStale {
		inputState = InputStateUnknown
	}
	return CaptureSnapshot{
		State:          t.state,
		Since:          t.stateSince,
		Reason:         t.reason,
		LastObservedAt: t.lastObservedAt,
		InputState:     inputState,
	}
}

// ObserveEvent feeds a harness observation into the tracker, updating the
// derived input state and (when live) lastObservedAt. When stale, lastObservedAt
// stays frozen until recovery completes.
func (t *CaptureTracker) ObserveEvent(ev agent.Event, at time.Time) CaptureTransition {
	t.mu.Lock()
	defer t.mu.Unlock()

	ts := t.now(at)
	if next, ok := deriveInputState(ev); ok {
		t.rawInputState = next
	}
	if !IsCaptureObservation(ev) {
		return CaptureTransition{}
	}

	if t.state == CaptureStatusLive {
		t.lastObservedAt = ts
		return CaptureTransition{}
	}

	// While stale, preserve lastObservedAt unchanged. Record the observation
	// for recovery once capture channels are healthy again.
	if t.relayReason == "" && t.transcriptReason == "" {
		t.capturedAfterFailure = true
		t.pendingObservedAt = ts
		if !t.requireDelivery && t.deliveryReason == "" {
			return t.recoverLocked(ts)
		}
	}
	return CaptureTransition{}
}

// ObservePTYOutput records live PTY output as an observation when capture is
// live, updating lastObservedAt without altering input state or prematurely
// clearing a stale state.
func (t *CaptureTracker) ObservePTYOutput(at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == CaptureStatusLive {
		t.lastObservedAt = t.now(at)
	}
}

// ObserveCaptureHealth processes a harness capture-health token
// (relay_missing, relay_unrecoverable, transcript_unreadable, or ok).
func (t *CaptureTracker) ObserveCaptureHealth(status string, at time.Time) CaptureTransition {
	t.mu.Lock()
	defer t.mu.Unlock()

	ts := t.now(at)
	switch status {
	case agent.CaptureHealthRelayMissing:
		t.relayReason = CaptureReasonRelayMissing
		return t.enterStaleLocked(CaptureReasonRelayMissing, ts)
	case agent.CaptureHealthRelayUnrecoverable:
		t.relayReason = CaptureReasonRelayUnrecoverable
		return t.enterStaleLocked(CaptureReasonRelayUnrecoverable, ts)
	case agent.CaptureHealthTranscriptUnreadable:
		t.transcriptReason = CaptureReasonTranscriptUnreadable
		return t.enterStaleLocked(CaptureReasonTranscriptUnreadable, ts)
	case agent.CaptureHealthOK:
		t.relayReason = ""
		t.transcriptReason = ""
		t.refreshReasonLocked()
		return CaptureTransition{}
	default:
		return CaptureTransition{}
	}
}

// ObserveRelayHealth updates only the relay health component.
func (t *CaptureTracker) ObserveRelayHealth(reason string, at time.Time) CaptureTransition {
	t.mu.Lock()
	defer t.mu.Unlock()
	ts := t.now(at)
	if reason == "" || reason == agent.CaptureHealthOK {
		t.relayReason = ""
		t.refreshReasonLocked()
		return CaptureTransition{}
	}
	canonical := CanonicalCaptureReason(reason)
	t.relayReason = canonical
	return t.enterStaleLocked(canonical, ts)
}

// ObserveTranscriptHealth updates only the conversation-transcript health
// component.
func (t *CaptureTracker) ObserveTranscriptHealth(ok bool, at time.Time) CaptureTransition {
	t.mu.Lock()
	defer t.mu.Unlock()
	ts := t.now(at)
	if ok {
		t.transcriptReason = ""
		t.refreshReasonLocked()
		return CaptureTransition{}
	}
	t.transcriptReason = CaptureReasonTranscriptUnreadable
	return t.enterStaleLocked(CaptureReasonTranscriptUnreadable, ts)
}

// ObserveCredentialsRefused records whether credential refresh is currently
// refused by the daemon.
func (t *CaptureTracker) ObserveCredentialsRefused(refused bool, at time.Time) CaptureTransition {
	t.mu.Lock()
	defer t.mu.Unlock()
	ts := t.now(at)
	if refused {
		t.deliveryReason = CaptureReasonCredentialsRefused
		return t.enterStaleLocked(CaptureReasonCredentialsRefused, ts)
	}
	if t.deliveryReason == CaptureReasonCredentialsRefused {
		t.deliveryReason = ""
		t.refreshReasonLocked()
	}
	return CaptureTransition{}
}

// ObserveDelivery feeds an activity Poster delivery outcome into the tracker.
// A drop enters stale (delivery_failing or credentials_refused). A successful
// delivery after a failure clears the delivery error and returns to live once
// capture is also healthy and a post-failure observation has been captured and
// delivered.
func (t *CaptureTracker) ObserveDelivery(ev DeliveryEvent) CaptureTransition {
	t.mu.Lock()
	defer t.mu.Unlock()

	ts := t.now(ev.At)
	if !ev.Delivered {
		reason := CaptureReasonDeliveryFailing
		if ev.CredentialsRefused {
			reason = CaptureReasonCredentialsRefused
		}
		t.deliveryReason = reason
		return t.enterStaleLocked(reason, ts)
	}

	t.deliveryReason = ""
	if t.state == CaptureStatusLive {
		return CaptureTransition{}
	}

	if t.relayReason != "" || t.transcriptReason != "" {
		t.refreshReasonLocked()
		return CaptureTransition{}
	}

	t.deliveredAfterFailure = true
	if !ev.ObservedAt.IsZero() {
		obs := ev.ObservedAt.UTC()
		t.capturedAfterFailure = true
		if t.pendingObservedAt.IsZero() || obs.After(t.pendingObservedAt) {
			t.pendingObservedAt = obs
		}
	}
	if t.capturedAfterFailure && t.deliveredAfterFailure {
		return t.recoverLocked(ts)
	}
	t.refreshReasonLocked()
	return CaptureTransition{}
}

func (t *CaptureTracker) enterStaleLocked(reason string, at time.Time) CaptureTransition {
	t.capturedAfterFailure = false
	t.deliveredAfterFailure = false
	t.pendingObservedAt = time.Time{}

	if t.state == CaptureStatusStale {
		if t.reason == "" {
			t.reason = reason
		}
		return CaptureTransition{}
	}
	t.state = CaptureStatusStale
	t.stateSince = at
	t.reason = reason
	return CaptureTransition{
		EnteredStale: true,
		Reason:       reason,
	}
}

func (t *CaptureTracker) refreshReasonLocked() {
	if t.state != CaptureStatusStale {
		return
	}
	switch {
	case t.relayReason != "":
		t.reason = t.relayReason
	case t.transcriptReason != "":
		t.reason = t.transcriptReason
	case t.deliveryReason != "":
		t.reason = t.deliveryReason
	}
}

func (t *CaptureTracker) recoverLocked(at time.Time) CaptureTransition {
	t.state = CaptureStatusLive
	t.stateSince = at
	t.reason = ""
	if !t.pendingObservedAt.IsZero() {
		t.lastObservedAt = t.pendingObservedAt
	}
	t.pendingObservedAt = time.Time{}
	t.capturedAfterFailure = false
	t.deliveredAfterFailure = false
	return CaptureTransition{RecoveredLive: true}
}

func deriveInputState(ev agent.Event) (string, bool) {
	if ev == nil {
		return "", false
	}
	switch e := ev.(type) {
	case agent.AssistantTextEvent,
		agent.ToolUseEvent,
		agent.ToolResultEvent,
		agent.ToolProgressEvent,
		agent.ReasoningEvent:
		return InputStateWorking, true
	case agent.InteractiveRequestEvent:
		if strings.Contains(strings.ToLower(string(e.RequestKind)), "approval") ||
			strings.Contains(strings.ToLower(string(e.RequestKind)), "permission") {
			return InputStateAwaitingApproval, true
		}
		return InputStateAwaitingInput, true
	case agent.SystemEvent:
		switch e.Subtype {
		case agent.SystemSubtypeHarnessLifecycle:
			switch e.Message {
			case agent.HarnessLifecycleUserPromptSubmit:
				return InputStateWorking, true
			case agent.HarnessLifecycleStop:
				return InputStateAwaitingInput, true
			case agent.HarnessLifecyclePermissionRequest:
				return InputStateAwaitingApproval, true
			}
		case "user_message", "reasoning":
			return InputStateWorking, true
		case "turn_completed", "task_complete":
			return InputStateAwaitingInput, true
		}
	}
	return "", false
}
