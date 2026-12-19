package afclient

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The refusal error prints its prefix once and its cause once. The doubled
// form — "daemon restart preflight refused: daemon restart preflight refused"
// — came from appending the server's message, which is the same fixed string
// as the sentinel prefix.
func TestRestartPreflightRefusalErrorPrintsCauseOnce(t *testing.T) {
	withCause := (&DaemonRestartPreflightRefusalError{
		Code:    DaemonRestartPreflightRefusalCode,
		Cause:   DaemonRestartCauseFenceRefused,
		Message: "daemon restart preflight refused",
	}).Error()
	if withCause != "daemon restart preflight refused (restart_fence_refused)" {
		t.Fatalf("Error() = %q, want the prefix with the cause in parentheses", withCause)
	}
	if got := strings.Count(withCause, "daemon restart preflight refused"); got != 1 {
		t.Fatalf("prefix appears %d times in %q, want exactly once", got, withCause)
	}
	if got := strings.Count(withCause, DaemonRestartCauseFenceRefused); got != 1 {
		t.Fatalf("cause appears %d times in %q, want exactly once", got, withCause)
	}

	// A causeless legacy refusal (older daemon) must not double the prefix
	// either: the server's message IS the prefix.
	legacy := (&DaemonRestartPreflightRefusalError{
		Code:    DaemonRestartPreflightRefusalCode,
		Message: "daemon restart preflight refused",
	}).Error()
	if got := strings.Count(legacy, "daemon restart preflight refused"); got != 1 {
		t.Fatalf("legacy prefix appears %d times in %q, want exactly once", got, legacy)
	}
}

// A 409 carrying the additive cause field still decodes as the typed refusal
// (the closed top-level code is untouched and remains the discriminator), and
// the cause survives to the caller.
func TestPrepareRestartDecodesRefusalCause(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w,
			`{"error":"daemon restart preflight refused","code":"restart_preflight_refused","cause":"restart_fence_refused"}`)
	}))
	t.Cleanup(srv.Close)

	_, err := NewDaemonClientFromURL(srv.URL).PrepareRestart()
	var refusal *DaemonRestartPreflightRefusalError
	if !errors.As(err, &refusal) {
		t.Fatalf("PrepareRestart error = %v, want the typed refusal despite the additive cause field", err)
	}
	if refusal.Cause != DaemonRestartCauseFenceRefused {
		t.Fatalf("refusal cause = %q, want %q", refusal.Cause, DaemonRestartCauseFenceRefused)
	}
	if got := strings.Count(err.Error(), "daemon restart preflight refused"); got != 1 {
		t.Fatalf("prefix appears %d times in %q, want exactly once", got, err.Error())
	}
	if got := strings.Count(err.Error(), DaemonRestartCauseFenceRefused); got != 1 {
		t.Fatalf("cause appears %d times in %q, want exactly once", got, err.Error())
	}
}

func TestPrepareRestartDecodesDirectOwnedBlockingSessions(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{
			"error": "daemon restart preflight refused",
			"code": "restart_preflight_refused",
			"cause": "direct_owned_sessions",
			"directOwnedSessions": 2,
			"blockingSessions": [
				{"sessionId": "s-1", "mode": "headless", "directOwnershipReason": "mode_not_eligible"},
				{"sessionId": "s-2", "mode": "interactive", "directOwnershipReason": "composition_pending"}
			]
		}`)
	}))
	t.Cleanup(srv.Close)

	_, err := NewDaemonClientFromURL(srv.URL).PrepareRestart()
	var refusal *DaemonRestartPreflightRefusalError
	if !errors.As(err, &refusal) {
		t.Fatalf("PrepareRestart error = %v, want *DaemonRestartPreflightRefusalError", err)
	}
	if refusal.Cause != DaemonRestartCauseDirectOwnedSessions {
		t.Fatalf("refusal.Cause = %q, want %q", refusal.Cause, DaemonRestartCauseDirectOwnedSessions)
	}
	if refusal.DirectOwnedSessions != 2 {
		t.Fatalf("refusal.DirectOwnedSessions = %d, want 2", refusal.DirectOwnedSessions)
	}
	if len(refusal.BlockingSessions) != 2 {
		t.Fatalf("len(refusal.BlockingSessions) = %d, want 2", len(refusal.BlockingSessions))
	}
	if refusal.BlockingSessions[0] != (DaemonBlockingSession{
		SessionID: "s-1", Mode: "headless", DirectOwnershipReason: DirectOwnershipReasonModeNotEligible,
	}) {
		t.Fatalf("blocking[0] = %+v", refusal.BlockingSessions[0])
	}
	if refusal.BlockingSessions[1] != (DaemonBlockingSession{
		SessionID: "s-2", Mode: "interactive", DirectOwnershipReason: DirectOwnershipReasonCompositionPending,
	}) {
		t.Fatalf("blocking[1] = %+v", refusal.BlockingSessions[1])
	}
}

func TestDaemonClientDrainWithRequestAndOwnershipStatusDecode(t *testing.T) {
	t.Parallel()
	var gotDrainBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/daemon/drain":
			raw, _ := io.ReadAll(r.Body)
			gotDrainBody = string(raw)
			_, _ = io.WriteString(w, `{"ok":true,"message":"drained"}`)
		case "/api/daemon/status":
			_, _ = io.WriteString(w, `{
				"status": "draining",
				"drainMode": "direct_owned",
				"autoUpdateDeferral": {
					"cause": "direct_owned_sessions",
					"directOwnedSessions": 1,
					"since": "2026-12-19T10:00:00Z",
					"blockingSessions": [
						{"sessionId": "s-1", "mode": "headless", "directOwnershipReason": "ownership_disabled"}
					]
				}
			}`)
		case "/api/daemon/sessions":
			_, _ = io.WriteString(w, `[
				{"sessionId": "s-1", "pid": 101, "acceptedAt": "2026-12-19T10:00:00Z", "state": "running", "ownership": "direct", "directOwnershipReason": "ownership_disabled"},
				{"sessionId": "s-2", "pid": 102, "acceptedAt": "2026-12-19T10:00:01Z", "state": "running", "ownership": "shim"}
			]`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	client := NewDaemonClientFromURL(srv.URL)
	if _, err := client.DrainWithRequest(t.Context(), DaemonDrainRequest{Mode: DrainModeDirectOwned}); err != nil {
		t.Fatalf("DrainWithRequest: %v", err)
	}
	if !strings.Contains(gotDrainBody, `"mode":"direct_owned"`) {
		t.Fatalf("drain request body = %q, want mode direct_owned", gotDrainBody)
	}

	status, err := client.GetStatus()
	if err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	if status.DrainMode != DrainModeDirectOwned {
		t.Fatalf("status.DrainMode = %q, want %q", status.DrainMode, DrainModeDirectOwned)
	}
	if status.AutoUpdateDeferral == nil || status.AutoUpdateDeferral.Since != "2026-12-19T10:00:00Z" || len(status.AutoUpdateDeferral.BlockingSessions) != 1 {
		t.Fatalf("status.AutoUpdateDeferral = %+v", status.AutoUpdateDeferral)
	}

	sessions, err := client.GetSessions()
	if err != nil {
		t.Fatalf("GetSessions: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("len(sessions) = %d, want 2", len(sessions))
	}
	if sessions[0].Ownership != SessionOwnershipDirect || sessions[0].DirectOwnershipReason != DirectOwnershipReasonOwnershipDisabled {
		t.Fatalf("sessions[0] = %+v", sessions[0])
	}
	if sessions[1].Ownership != SessionOwnershipShim || sessions[1].DirectOwnershipReason != "" {
		t.Fatalf("sessions[1] = %+v", sessions[1])
	}
}
