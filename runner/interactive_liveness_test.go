package runner

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/attachwire"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/runtime/activity"
	"github.com/RenseiAI/donmai/runtime/heartbeat"
)

type recordedHeartbeatBody struct {
	SessionClass    string                  `json:"sessionClass"`
	LastActivityAt  string                  `json:"lastActivityAt"`
	ActivityCapture *heartbeat.CaptureState `json:"activityCapture"`
	InputState      string                  `json:"inputState"`
}

type recordedActivityBody struct {
	Type         string            `json:"type"`
	Content      string            `json:"content"`
	Timestamp    string            `json:"timestamp"`
	ContextKey   string            `json:"contextKey"`
	ContextValue string            `json:"contextValue"`
	ContextData  map[string]string `json:"contextData"`
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", msg)
}

func TestInteractive_DeliveryOutageMarksStaleAndResumesOnRecovery(t *testing.T) {
	t.Setenv(envAttachURL, "")
	t.Setenv(envAttachToken, "")

	var (
		activityStatus atomic.Int32
		actMu          sync.Mutex
		activities     []recordedActivityBody
		hbMu           sync.Mutex
		lastHB         recordedHeartbeatBody
		hbCount        int
	)
	activityStatus.Store(http.StatusOK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/lock-refresh"):
			raw, _ := io.ReadAll(r.Body)
			var body recordedHeartbeatBody
			if err := json.Unmarshal(raw, &body); err == nil {
				hbMu.Lock()
				lastHB = body
				hbCount++
				hbMu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"refreshed":true}`))
		case strings.HasSuffix(r.URL.Path, "/activity"):
			code := int(activityStatus.Load())
			if code != http.StatusOK {
				w.WriteHeader(code)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			var env struct {
				Activity recordedActivityBody `json:"activity"`
			}
			if err := json.Unmarshal(raw, &env); err == nil {
				actMu.Lock()
				activities = append(activities, env.Activity)
				actMu.Unlock()
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	t0 := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	curNow := t0
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		curNow = ts
		clockMu.Unlock()
	}

	poster, err := activity.New(activity.Config{
		SessionID:      "sess-liveness-1",
		WorkerID:       "w-1",
		BaseURL:        srv.URL,
		HTTPClient:     srv.Client(),
		Now:            nowFn,
		Sleep:          func(time.Duration) {},
		MaxRetries:     2,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     time.Millisecond,
	})
	if err != nil {
		t.Fatalf("activity.New: %v", err)
	}
	if err := poster.Start(context.Background()); err != nil {
		t.Fatalf("poster.Start: %v", err)
	}
	t.Cleanup(func() { _ = poster.Stop() })

	pulser, err := heartbeat.New(heartbeat.Config{
		SessionID:    "sess-liveness-1",
		WorkerID:     "w-1",
		IssueID:      "iss-1",
		BaseURL:      srv.URL,
		SessionClass: heartbeat.SessionClassInteractive,
		Interval:     20 * time.Millisecond,
		HTTPClient:   srv.Client(),
		Now:          nowFn,
	})
	if err != nil {
		t.Fatalf("heartbeat.New: %v", err)
	}
	if err := pulser.Start(context.Background()); err != nil {
		t.Fatalf("pulser.Start: %v", err)
	}
	t.Cleanup(func() { _ = pulser.Stop() })

	session := liveRecordingInteractiveSession()
	base := &fakeHandle{events: make(chan agent.Event, 32)}
	handle := &testInteractiveHandle{Handle: base, session: session}
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{SessionID: "sess-liveness-1", Mode: interactiveRunMode}}
	r := minimalRunner(t)
	r.now = nowFn

	doneCh := make(chan struct{})
	var (
		res    *Result
		runErr error
	)
	go func() {
		defer close(doneCh)
		res, runErr = r.dispatchInteractive(
			context.Background(), handle, t.TempDir(), qw, &Result{SessionID: qw.SessionID}, poster, pulser, nil, agent.NoticeDeliveryPTYNotice,
		)
	}()

	// 1. Initial live observation at T1 -> working + live + lastActivityAt=T1.
	t1 := t0.Add(10 * time.Second)
	setNow(t1)
	base.events <- agent.HarnessLifecycleEvent(agent.HarnessLifecycleUserPromptSubmit)

	waitUntil(t, 3*time.Second, func() bool {
		hbMu.Lock()
		defer hbMu.Unlock()
		return lastHB.ActivityCapture != nil &&
			lastHB.ActivityCapture.State == activity.CaptureStatusLive &&
			lastHB.InputState == activity.InputStateWorking &&
			lastHB.LastActivityAt == t1.UTC().Format(time.RFC3339)
	}, "live heartbeat with working inputState and T1 lastActivityAt")

	// 2. Endpoint starts returning 401 -> send two events past retry budget.
	// Tracker enters stale (delivery_failing), preserves lastActivityAt, sets inputState=unknown.
	activityStatus.Store(http.StatusUnauthorized)
	t2 := t0.Add(20 * time.Second)
	setNow(t2)
	base.events <- agent.AssistantTextEvent{Text: "dropped during 401 #1"}

	waitUntil(t, 3*time.Second, func() bool {
		hbMu.Lock()
		defer hbMu.Unlock()
		return lastHB.ActivityCapture != nil &&
			lastHB.ActivityCapture.State == activity.CaptureStatusStale &&
			lastHB.ActivityCapture.Reason == activity.CaptureReasonDeliveryFailing &&
			lastHB.InputState == activity.InputStateUnknown
	}, "stale heartbeat with delivery_failing reason")

	hbMu.Lock()
	frozenLastActivity := lastHB.LastActivityAt
	hbMu.Unlock()
	if frozenLastActivity != t2.UTC().Format(time.RFC3339) {
		t.Fatalf("frozen lastActivityAt = %q, want %q", frozenLastActivity, t2.UTC().Format(time.RFC3339))
	}

	// Send another event while already stale: lastActivityAt must NOT change while stale.
	t3 := t0.Add(30 * time.Second)
	setNow(t3)
	base.events <- agent.AssistantTextEvent{Text: "dropped during 401 #2"}
	waitUntil(t, 3*time.Second, func() bool {
		return poster.Stats().DroppedCount >= 2
	}, "second dropped event while stale")

	// Wait for at least one fresh heartbeat tick while still stale.
	hbMu.Lock()
	beforeTick := hbCount
	hbMu.Unlock()
	waitUntil(t, 3*time.Second, func() bool {
		hbMu.Lock()
		defer hbMu.Unlock()
		return hbCount > beforeTick
	}, "heartbeat tick while stale")

	hbMu.Lock()
	stillFrozen := lastHB.LastActivityAt
	stillState := lastHB.ActivityCapture
	hbMu.Unlock()
	if stillFrozen != frozenLastActivity {
		t.Fatalf("lastActivityAt changed while stale: got %q, want %q", stillFrozen, frozenLastActivity)
	}
	if stillState == nil || stillState.State != activity.CaptureStatusStale {
		t.Fatalf("activityCapture = %+v, want stale", stillState)
	}

	// 3. Recover endpoint to 200 and emit a new stop observation at T4.
	t4 := t0.Add(40 * time.Second)
	setNow(t4)
	activityStatus.Store(http.StatusOK)
	base.events <- agent.HarnessLifecycleEvent(agent.HarnessLifecycleStop)

	waitUntil(t, 3*time.Second, func() bool {
		hbMu.Lock()
		defer hbMu.Unlock()
		return lastHB.ActivityCapture != nil &&
			lastHB.ActivityCapture.State == activity.CaptureStatusLive &&
			lastHB.InputState == activity.InputStateAwaitingInput &&
			lastHB.LastActivityAt == t4.UTC().Format(time.RFC3339)
	}, "recovered live heartbeat with awaiting_input and T4 lastActivityAt")

	// Verify resumed marker strictly preceded the stop lifecycle event.
	actMu.Lock()
	gotActivities := append([]recordedActivityBody(nil), activities...)
	actMu.Unlock()
	resumedIdx := -1
	stopIdx := -1
	resumedCount := 0
	for i, a := range gotActivities {
		if a.ContextKey == activity.ActivityCaptureContextKey && a.ContextValue == activity.ActivityCaptureResumedValue {
			resumedIdx = i
			resumedCount++
		}
		if a.ContextKey == activity.HarnessLifecycleContextKey && a.ContextValue == agent.HarnessLifecycleStop {
			stopIdx = i
		}
	}
	if resumedCount != 1 {
		t.Fatalf("activityCapture=resumed count = %d, want 1 (activities=%+v)", resumedCount, gotActivities)
	}
	if resumedIdx < 0 || stopIdx < 0 || resumedIdx >= stopIdx {
		t.Fatalf("expected resumed marker (idx=%d) strictly before stop event (idx=%d)", resumedIdx, stopIdx)
	}
	if got := gotActivities[resumedIdx].ContextData["dropped"]; got != "2" {
		t.Fatalf("resumed dropped = %q, want 2", got)
	}

	// Finish session cleanly.
	session.mu.Lock()
	session.exit = attachwire.ExitPayload{ExitCode: 0}
	session.exitOK = true
	session.mu.Unlock()
	close(session.done)
	close(base.events)
	<-doneCh
	if runErr != nil || res == nil || res.Status != "completed" {
		t.Fatalf("dispatchInteractive = status %v err %v, want completed", res, runErr)
	}
}

func TestInteractive_CaptureHealthDegradationPostsSingleStaleMarkerAndRecovers(t *testing.T) {
	t.Setenv(envAttachURL, "")
	t.Setenv(envAttachToken, "")

	var (
		actMu      sync.Mutex
		activities []recordedActivityBody
		hbMu       sync.Mutex
		lastHB     recordedHeartbeatBody
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/lock-refresh"):
			raw, _ := io.ReadAll(r.Body)
			var body recordedHeartbeatBody
			if err := json.Unmarshal(raw, &body); err == nil {
				hbMu.Lock()
				lastHB = body
				hbMu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"refreshed":true}`))
		case strings.HasSuffix(r.URL.Path, "/activity"):
			raw, _ := io.ReadAll(r.Body)
			var env struct {
				Activity recordedActivityBody `json:"activity"`
			}
			if err := json.Unmarshal(raw, &env); err == nil {
				actMu.Lock()
				activities = append(activities, env.Activity)
				actMu.Unlock()
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	t0 := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	curNow := t0
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		curNow = ts
		clockMu.Unlock()
	}

	poster, err := activity.New(activity.Config{
		SessionID:  "sess-capture-health",
		WorkerID:   "w-1",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
		Now:        nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := poster.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = poster.Stop() })

	pulser, err := heartbeat.New(heartbeat.Config{
		SessionID:    "sess-capture-health",
		WorkerID:     "w-1",
		IssueID:      "iss-2",
		BaseURL:      srv.URL,
		SessionClass: heartbeat.SessionClassInteractive,
		Interval:     20 * time.Millisecond,
		HTTPClient:   srv.Client(),
		Now:          nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pulser.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pulser.Stop() })

	session := liveRecordingInteractiveSession()
	base := &fakeHandle{events: make(chan agent.Event, 32)}
	handle := &testInteractiveHandle{Handle: base, session: session}
	qw := QueuedWork{QueuedWork: prompt.QueuedWork{SessionID: "sess-capture-health", Mode: interactiveRunMode}}
	r := minimalRunner(t)
	r.now = nowFn

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		_, _ = r.dispatchInteractive(
			context.Background(), handle, t.TempDir(), qw, &Result{SessionID: qw.SessionID}, poster, pulser, nil, agent.NoticeDeliveryPTYNotice,
		)
	}()

	// Initial observation.
	t1 := t0.Add(5 * time.Second)
	setNow(t1)
	base.events <- agent.HarnessLifecycleEvent(agent.HarnessLifecycleUserPromptSubmit)
	waitUntil(t, 3*time.Second, func() bool {
		hbMu.Lock()
		defer hbMu.Unlock()
		return lastHB.InputState == activity.InputStateWorking
	}, "initial working state")

	// Emit relay_unrecoverable twice; only one stale marker should be posted.
	t2 := t0.Add(15 * time.Second)
	setNow(t2)
	base.events <- agent.CaptureHealthEvent(agent.CaptureHealthRelayUnrecoverable)
	base.events <- agent.CaptureHealthEvent(agent.CaptureHealthRelayUnrecoverable)

	waitUntil(t, 3*time.Second, func() bool {
		hbMu.Lock()
		defer hbMu.Unlock()
		return lastHB.ActivityCapture != nil &&
			lastHB.ActivityCapture.State == activity.CaptureStatusStale &&
			lastHB.ActivityCapture.Reason == activity.CaptureReasonRelayUnrecoverable &&
			lastHB.InputState == activity.InputStateUnknown &&
			lastHB.LastActivityAt == t1.UTC().Format(time.RFC3339)
	}, "stale heartbeat for relay_unrecoverable")

	waitUntil(t, 3*time.Second, func() bool {
		actMu.Lock()
		defer actMu.Unlock()
		for _, a := range activities {
			if a.ContextKey == activity.ActivityCaptureContextKey && a.ContextValue == activity.ActivityCaptureStaleValue {
				return true
			}
		}
		return false
	}, "stale context marker delivered")

	// Recover capture health and emit a new tool observation in the same process.
	t3 := t0.Add(25 * time.Second)
	setNow(t3)
	base.events <- agent.CaptureHealthEvent(agent.CaptureHealthOK)
	base.events <- agent.ToolUseEvent{ToolName: "Bash", ToolUseID: "tu-1"}

	waitUntil(t, 3*time.Second, func() bool {
		hbMu.Lock()
		defer hbMu.Unlock()
		return lastHB.ActivityCapture != nil &&
			lastHB.ActivityCapture.State == activity.CaptureStatusLive &&
			lastHB.InputState == activity.InputStateWorking &&
			lastHB.LastActivityAt == t3.UTC().Format(time.RFC3339)
	}, "recovered live heartbeat after capture health ok")

	actMu.Lock()
	staleMarkers := 0
	for _, a := range activities {
		if a.ContextKey == activity.ActivityCaptureContextKey && a.ContextValue == activity.ActivityCaptureStaleValue {
			staleMarkers++
			if a.ContextData["reason"] != activity.CaptureReasonRelayUnrecoverable {
				t.Errorf("stale marker reason = %q, want %q", a.ContextData["reason"], activity.CaptureReasonRelayUnrecoverable)
			}
		}
	}
	actMu.Unlock()
	if staleMarkers != 1 {
		t.Fatalf("stale marker count = %d, want exactly 1", staleMarkers)
	}

	session.mu.Lock()
	session.exit = attachwire.ExitPayload{ExitCode: 0}
	session.exitOK = true
	session.mu.Unlock()
	close(session.done)
	close(base.events)
	<-doneCh
}
