package afcli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestDaemonMirrorProviderAcquireReleaseAndDegradation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		acquireStatus  int
		acquirePayload map[string]any
		wantOK         bool
		wantDir        string
		wantReleased   int32
	}{
		{
			name:          "ready mirror returns lease and releases on call",
			acquireStatus: http.StatusOK,
			acquirePayload: map[string]any{
				"ok":      true,
				"leaseId": "lease-123",
				"dir":     "/tmp/mirror/abc",
			},
			wantOK:       true,
			wantDir:      "/tmp/mirror/abc",
			wantReleased: 1,
		},
		{
			name:          "daemon reports ok=false degrades to plain clone",
			acquireStatus: http.StatusOK,
			acquirePayload: map[string]any{
				"ok": false,
			},
			wantOK:       false,
			wantReleased: 0,
		},
		{
			name:          "non-200 status degrades to plain clone",
			acquireStatus: http.StatusUnauthorized,
			wantOK:        false,
			wantReleased:  0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var gotAuth string
			var releasedCount atomic.Int32
			var releasedLeaseID string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				switch r.URL.Path {
				case "/api/daemon/sessions/sess-1/mirror/acquire":
					w.WriteHeader(tc.acquireStatus)
					if tc.acquirePayload != nil {
						_ = json.NewEncoder(w).Encode(tc.acquirePayload)
					}
				case "/api/daemon/sessions/sess-1/mirror/release":
					var req daemonMirrorReleaseReq
					_ = json.NewDecoder(r.Body).Decode(&req)
					releasedLeaseID = req.LeaseID
					releasedCount.Add(1)
					w.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			provider := newDaemonMirrorProvider(srv.URL, "session-bearer-tok", nil)
			lease, ok := provider.Acquire(context.Background(), "sess-1", "https://example.test/org/repo.git")
			if ok != tc.wantOK {
				t.Fatalf("Acquire ok = %v, want %v", ok, tc.wantOK)
			}
			if gotAuth != "Bearer session-bearer-tok" {
				t.Fatalf("Authorization header = %q, want Bearer session-bearer-tok", gotAuth)
			}
			if tc.wantOK {
				if lease.Dir != tc.wantDir {
					t.Fatalf("lease.Dir = %q, want %q", lease.Dir, tc.wantDir)
				}
				lease.Release()
				if releasedLeaseID != "lease-123" {
					t.Fatalf("released leaseId = %q, want lease-123", releasedLeaseID)
				}
			}
			if got := releasedCount.Load(); got != tc.wantReleased {
				t.Fatalf("release calls = %d, want %d", got, tc.wantReleased)
			}
		})
	}
}
