package activity_test

import (
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/activity"
)

func TestCaptureTracker_EventSequences(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(10 * time.Second)
	t2 := t0.Add(20 * time.Second)
	t3 := t0.Add(30 * time.Second)
	t4 := t0.Add(40 * time.Second)
	t5 := t0.Add(50 * time.Second)

	tests := []struct {
		name            string
		requireDelivery bool
		run             func(tr *activity.CaptureTracker)
		wantState       string
		wantReason      string
		wantLastObs     time.Time
		wantInputState  string
	}{
		{
			name:           "initial state is live and unknown with zero lastObservedAt",
			run:            func(_ *activity.CaptureTracker) {},
			wantState:      activity.CaptureStatusLive,
			wantReason:     "",
			wantLastObs:    time.Time{},
			wantInputState: activity.InputStateUnknown,
		},
		{
			name: "prompt submit transitions to working",
			run: func(tr *activity.CaptureTracker) {
				tr.ObserveEvent(agent.HarnessLifecycleEvent(agent.HarnessLifecycleUserPromptSubmit), t1)
			},
			wantState:      activity.CaptureStatusLive,
			wantLastObs:    t1,
			wantInputState: activity.InputStateWorking,
		},
		{
			name: "prompt submit then stop transitions to awaiting_input",
			run: func(tr *activity.CaptureTracker) {
				tr.ObserveEvent(agent.HarnessLifecycleEvent(agent.HarnessLifecycleUserPromptSubmit), t1)
				tr.ObserveEvent(agent.HarnessLifecycleEvent(agent.HarnessLifecycleStop), t2)
			},
			wantState:      activity.CaptureStatusLive,
			wantLastObs:    t2,
			wantInputState: activity.InputStateAwaitingInput,
		},
		{
			name: "stop then tool event transitions back to working",
			run: func(tr *activity.CaptureTracker) {
				tr.ObserveEvent(agent.HarnessLifecycleEvent(agent.HarnessLifecycleStop), t1)
				tr.ObserveEvent(agent.ToolUseEvent{ToolName: "Bash"}, t2)
			},
			wantState:      activity.CaptureStatusLive,
			wantLastObs:    t2,
			wantInputState: activity.InputStateWorking,
		},
		{
			name: "permission request transitions to awaiting_approval",
			run: func(tr *activity.CaptureTracker) {
				tr.ObserveEvent(agent.HarnessLifecycleEvent(agent.HarnessLifecycleUserPromptSubmit), t1)
				tr.ObserveEvent(agent.HarnessLifecycleEvent(agent.HarnessLifecyclePermissionRequest), t2)
			},
			wantState:      activity.CaptureStatusLive,
			wantLastObs:    t2,
			wantInputState: activity.InputStateAwaitingApproval,
		},
		{
			name: "permission request then tool result transitions back to working",
			run: func(tr *activity.CaptureTracker) {
				tr.ObserveEvent(agent.HarnessLifecycleEvent(agent.HarnessLifecyclePermissionRequest), t1)
				tr.ObserveEvent(agent.ToolResultEvent{ToolName: "Bash", Content: "ok"}, t2)
			},
			wantState:      activity.CaptureStatusLive,
			wantLastObs:    t2,
			wantInputState: activity.InputStateWorking,
		},
		{
			name: "user_message working and turn_completed awaiting_input",
			run: func(tr *activity.CaptureTracker) {
				tr.ObserveEvent(agent.SystemEvent{Subtype: "user_message", Message: "hello"}, t1)
				tr.ObserveEvent(agent.SystemEvent{Subtype: "turn_completed"}, t2)
			},
			wantState:      activity.CaptureStatusLive,
			wantLastObs:    t2,
			wantInputState: activity.InputStateAwaitingInput,
		},
		{
			name: "stale capture forces input state unknown and freezes lastObservedAt",
			run: func(tr *activity.CaptureTracker) {
				tr.ObserveEvent(agent.HarnessLifecycleEvent(agent.HarnessLifecycleUserPromptSubmit), t1)
				tr.ObserveCaptureHealth(agent.CaptureHealthRelayUnrecoverable, t2)
				// Further observations while stale must not change lastObservedAt.
				tr.ObserveEvent(agent.AssistantTextEvent{Text: "while stale"}, t3)
				tr.ObservePTYOutput(t4)
			},
			wantState:      activity.CaptureStatusStale,
			wantReason:     activity.CaptureReasonRelayUnrecoverable,
			wantLastObs:    t1,
			wantInputState: activity.InputStateUnknown,
		},
		{
			name:            "delivery failing enters stale and keeps lastObservedAt frozen until recovered delivery",
			requireDelivery: true,
			run: func(tr *activity.CaptureTracker) {
				tr.ObserveEvent(agent.AssistantTextEvent{Text: "work"}, t1)
				tr.ObserveDelivery(activity.DeliveryEvent{Delivered: false, ObservedAt: t1, At: t2, StatusCode: 401})
				// Another observation during outage must not move lastObservedAt.
				tr.ObserveEvent(agent.ToolUseEvent{ToolName: "Read"}, t3)
				tr.ObserveDelivery(activity.DeliveryEvent{Delivered: false, ObservedAt: t3, At: t4, StatusCode: 401})
			},
			wantState:      activity.CaptureStatusStale,
			wantReason:     activity.CaptureReasonDeliveryFailing,
			wantLastObs:    t1,
			wantInputState: activity.InputStateUnknown,
		},
		{
			name:            "delivery failure with credentials refused uses credentials_refused reason",
			requireDelivery: true,
			run: func(tr *activity.CaptureTracker) {
				tr.ObserveEvent(agent.AssistantTextEvent{Text: "work"}, t1)
				tr.ObserveDelivery(activity.DeliveryEvent{
					Delivered:          false,
					ObservedAt:         t1,
					At:                 t2,
					StatusCode:         401,
					CredentialsRefused: true,
				})
			},
			wantState:      activity.CaptureStatusStale,
			wantReason:     activity.CaptureReasonCredentialsRefused,
			wantLastObs:    t1,
			wantInputState: activity.InputStateUnknown,
		},
		{
			name:            "recovery after delivery failure returns to live and advances lastObservedAt",
			requireDelivery: true,
			run: func(tr *activity.CaptureTracker) {
				tr.ObserveEvent(agent.AssistantTextEvent{Text: "before"}, t1)
				tr.ObserveDelivery(activity.DeliveryEvent{Delivered: false, ObservedAt: t1, At: t2, StatusCode: 401})
				tr.ObserveEvent(agent.ToolUseEvent{ToolName: "Edit"}, t3)
				tr.ObserveDelivery(activity.DeliveryEvent{Delivered: true, ObservedAt: t3, At: t4})
			},
			wantState:      activity.CaptureStatusLive,
			wantReason:     "",
			wantLastObs:    t3,
			wantInputState: activity.InputStateWorking,
		},
		{
			name:            "capture failure recovery requires both capture ok and delivered observation",
			requireDelivery: true,
			run: func(tr *activity.CaptureTracker) {
				tr.ObserveEvent(agent.AssistantTextEvent{Text: "before"}, t1)
				tr.ObserveCaptureHealth(agent.CaptureHealthTranscriptUnreadable, t2)
				tr.ObserveCaptureHealth(agent.CaptureHealthOK, t3)
				// Captured but not yet delivered -> still stale.
				tr.ObserveEvent(agent.AssistantTextEvent{Text: "after"}, t4)
			},
			wantState:      activity.CaptureStatusStale,
			wantReason:     activity.CaptureReasonTranscriptUnreadable,
			wantLastObs:    t1,
			wantInputState: activity.InputStateUnknown,
		},
		{
			name:            "capture failure recovers once post-failure observation is captured and delivered",
			requireDelivery: true,
			run: func(tr *activity.CaptureTracker) {
				tr.ObserveEvent(agent.AssistantTextEvent{Text: "before"}, t1)
				tr.ObserveCaptureHealth(agent.CaptureHealthRelayMissing, t2)
				tr.ObserveCaptureHealth(agent.CaptureHealthOK, t3)
				tr.ObserveEvent(agent.HarnessLifecycleEvent(agent.HarnessLifecycleStop), t4)
				tr.ObserveDelivery(activity.DeliveryEvent{Delivered: true, ObservedAt: t4, At: t5})
			},
			wantState:      activity.CaptureStatusLive,
			wantReason:     "",
			wantLastObs:    t4,
			wantInputState: activity.InputStateAwaitingInput,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tr := activity.NewCaptureTracker(activity.CaptureTrackerConfig{
				Now:             func() time.Time { return t0 },
				RequireDelivery: tt.requireDelivery,
			})
			tt.run(tr)
			snap := tr.Snapshot()
			if snap.State != tt.wantState {
				t.Errorf("State = %q, want %q", snap.State, tt.wantState)
			}
			if snap.Reason != tt.wantReason {
				t.Errorf("Reason = %q, want %q", snap.Reason, tt.wantReason)
			}
			if !snap.LastObservedAt.Equal(tt.wantLastObs) {
				t.Errorf("LastObservedAt = %v, want %v", snap.LastObservedAt, tt.wantLastObs)
			}
			if snap.InputState != tt.wantInputState {
				t.Errorf("InputState = %q, want %q", snap.InputState, tt.wantInputState)
			}
		})
	}
}

func TestCaptureTracker_StaleTransitionEmitsOnceUntilRecovered(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	tr := activity.NewCaptureTracker(activity.CaptureTrackerConfig{
		Now:             func() time.Time { return t0 },
		RequireDelivery: true,
	})

	tr1 := tr.ObserveDelivery(activity.DeliveryEvent{Delivered: false, At: t0.Add(time.Second), StatusCode: 401})
	if !tr1.EnteredStale || tr1.Reason != activity.CaptureReasonDeliveryFailing {
		t.Fatalf("first failure transition = %+v, want EnteredStale=true reason=delivery_failing", tr1)
	}
	// Repeated failures while already stale must not emit again.
	tr2 := tr.ObserveDelivery(activity.DeliveryEvent{Delivered: false, At: t0.Add(2 * time.Second), StatusCode: 401})
	if tr2.EnteredStale {
		t.Fatalf("second failure while stale unexpectedly reported EnteredStale=true: %+v", tr2)
	}
	// Recover then fail again -> must emit EnteredStale again.
	obsAt := t0.Add(3 * time.Second)
	tr.ObserveEvent(agent.AssistantTextEvent{Text: "ok"}, obsAt)
	rec := tr.ObserveDelivery(activity.DeliveryEvent{Delivered: true, ObservedAt: obsAt, At: obsAt})
	if !rec.RecoveredLive {
		t.Fatalf("expected RecoveredLive=true, got %+v", rec)
	}
	tr3 := tr.ObserveCaptureHealth(agent.CaptureHealthRelayUnrecoverable, t0.Add(4*time.Second))
	if !tr3.EnteredStale || tr3.Reason != activity.CaptureReasonRelayUnrecoverable {
		t.Fatalf("post-recovery failure transition = %+v, want EnteredStale=true reason=relay_unrecoverable", tr3)
	}
}
