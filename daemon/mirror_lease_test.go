package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingMirrorStore models a repository-keeper store that counts open leases
// so tests can prove every exit path (clone success, clone failure, launch
// abandon, session end, daemon stop) leaves zero leases open.
type countingMirrorStore struct {
	mu       sync.Mutex
	dir      string
	allow    bool
	acquired atomic.Int32
	released atomic.Int32
	active   atomic.Int32
}

type countingMirrorLease struct {
	dir   string
	store *countingMirrorStore
	once  sync.Once
}

func (l *countingMirrorLease) Dir() string { return l.dir }

func (l *countingMirrorLease) Release() {
	l.once.Do(func() {
		l.store.released.Add(1)
		l.store.active.Add(-1)
	})
}

func (s *countingMirrorStore) acquire(_ context.Context, _ string) (sessionMirrorLease, bool) {
	s.mu.Lock()
	allow, dir := s.allow, s.dir
	s.mu.Unlock()
	if !allow {
		return nil, false
	}
	s.acquired.Add(1)
	s.active.Add(1)
	return &countingMirrorLease{dir: dir, store: s}, true
}

// TestSessionMirrorLeaseLifecycleAllExitPaths verifies B-4 and B-5 across
// every exit path using a counting fake store:
//   - clone success (worker releases via /mirror/release)
//   - clone failure (worker releases via /mirror/release)
//   - launch abandon (worker never releases; daemon releases on abandon)
//   - session end (worker exits without releasing; daemon releases on end)
//   - daemon shutdown (daemon releases all open leases on Stop)
//   - Acquire returning ok=false (degrades with ok:false, zero leases opened)
func TestSessionMirrorLeaseLifecycleAllExitPaths(t *testing.T) {
	tests := []struct {
		name         string
		allow        bool
		endPath      string // "release", "abandon", "session_end", "daemon_stop"
		wantOK       bool
		wantAcquired int32
	}{
		{
			name:         "clone success releases lease via endpoint",
			allow:        true,
			endPath:      "release",
			wantOK:       true,
			wantAcquired: 1,
		},
		{
			name:         "clone failure releases lease via endpoint",
			allow:        true,
			endPath:      "release",
			wantOK:       true,
			wantAcquired: 1,
		},
		{
			name:         "launch abandon releases un-released lease",
			allow:        true,
			endPath:      "abandon",
			wantOK:       true,
			wantAcquired: 1,
		},
		{
			name:         "session end releases un-released lease",
			allow:        true,
			endPath:      "session_end",
			wantOK:       true,
			wantAcquired: 1,
		},
		{
			name:         "daemon stop releases all open leases",
			allow:        true,
			endPath:      "daemon_stop",
			wantOK:       true,
			wantAcquired: 1,
		},
		{
			name:         "acquire returning ok=false degrades cleanly",
			allow:        false,
			endPath:      "none",
			wantOK:       false,
			wantAcquired: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			d, srv, cleanup := mustStartDaemon(t)
			defer cleanup()

			store := &countingMirrorStore{dir: "/tmp/fake-mirror-dir", allow: tc.allow}
			d.mirrorLeases.mu.Lock()
			d.mirrorLeases.acquireOverride = store.acquire
			d.mirrorLeases.mu.Unlock()

			const sessID = "sess-mirror-lifecycle"
			d.sessionDetails.Set(&SessionDetail{SessionID: sessID, Repository: "https://example.test/org/repo.git"})

			client := &http.Client{Timeout: 5 * time.Second}
			base := "http://" + srv.Addr()

			reqBody, _ := json.Marshal(mirrorAcquireRequest{Remote: "https://example.test/org/repo.git"})
			resp, err := client.Post(base+"/api/daemon/sessions/"+sessID+"/mirror/acquire", "application/json", bytes.NewReader(reqBody))
			if err != nil {
				t.Fatalf("POST mirror/acquire: %v", err)
			}
			var acq mirrorAcquireResponse
			if err := json.NewDecoder(resp.Body).Decode(&acq); err != nil {
				t.Fatalf("decode acquire response: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("POST mirror/acquire status = %d, want 200", resp.StatusCode)
			}
			if acq.OK != tc.wantOK {
				t.Fatalf("acquire ok = %v, want %v", acq.OK, tc.wantOK)
			}
			if tc.wantOK {
				if acq.Dir != store.dir || acq.LeaseID == "" {
					t.Fatalf("acquire response = %+v, want dir=%q and non-empty leaseId", acq, store.dir)
				}
				if got := store.active.Load(); got != 1 {
					t.Fatalf("active leases after acquire = %d, want 1", got)
				}
			}

			switch tc.endPath {
			case "release":
				relBody, _ := json.Marshal(mirrorReleaseRequest{LeaseID: acq.LeaseID})
				relResp, relErr := client.Post(base+"/api/daemon/sessions/"+sessID+"/mirror/release", "application/json", bytes.NewReader(relBody))
				if relErr != nil {
					t.Fatalf("POST mirror/release: %v", relErr)
				}
				_ = relResp.Body.Close()
				if relResp.StatusCode != http.StatusOK {
					t.Fatalf("POST mirror/release status = %d, want 200", relResp.StatusCode)
				}
				// Releasing a second time must be idempotent.
				relResp2, relErr2 := client.Post(base+"/api/daemon/sessions/"+sessID+"/mirror/release", "application/json", bytes.NewReader(relBody))
				if relErr2 != nil {
					t.Fatalf("second POST mirror/release: %v", relErr2)
				}
				_ = relResp2.Body.Close()
			case "abandon":
				d.releaseSessionMirrorLeases(sessID)
			case "session_end":
				d.spawner.emit(SessionEvent{Kind: SessionEventEnded, Spec: SessionSpec{SessionID: sessID}})
			case "daemon_stop":
				d.releaseAllSessionMirrorLeases()
			}

			if got := store.acquired.Load(); got != tc.wantAcquired {
				t.Fatalf("acquired count = %d, want %d", got, tc.wantAcquired)
			}
			if got := store.active.Load(); got != 0 {
				t.Fatalf("active leases after %s = %d, want 0 (leaked lease)", tc.endPath, got)
			}
			if got := store.released.Load(); got != tc.wantAcquired {
				t.Fatalf("released count = %d, want %d", got, tc.wantAcquired)
			}
		})
	}
}

// TestSessionMirrorEndpoints_AuthAndCrossSessionIsolation verifies that mirror
// lease endpoints require valid session credentials when control auth is
// enforced, and that one session cannot release another session's lease.
func TestSessionMirrorEndpoints_AuthAndCrossSessionIsolation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	d, srv, cleanup := mustStartDaemonWith(t, func(opts *Options) {
		opts.RequireControlToken = true
		opts.ControlToken = "operator-control-secret"
	})
	defer cleanup()

	store := &countingMirrorStore{dir: "/tmp/fake-mirror-auth", allow: true}
	d.mirrorLeases.mu.Lock()
	d.mirrorLeases.acquireOverride = store.acquire
	d.mirrorLeases.mu.Unlock()

	d.sessionDetails.Set(&SessionDetail{SessionID: "sess-a"})
	d.sessionDetails.Set(&SessionDetail{SessionID: "sess-b"})
	d.sessionDetails.mu.Lock()
	d.sessionDetails.readTokens["sess-a"] = "token-a"
	d.sessionDetails.readTokens["sess-b"] = "token-b"
	d.sessionDetails.mu.Unlock()

	client := &http.Client{Timeout: 5 * time.Second}
	base := "http://" + srv.Addr()

	// Missing credential must answer 401.
	reqBody, _ := json.Marshal(mirrorAcquireRequest{Remote: "https://example.test/org/repo.git"})
	unauthResp, err := client.Post(base+"/api/daemon/sessions/sess-a/mirror/acquire", "application/json", bytes.NewReader(reqBody))
	if err != nil {
		t.Fatalf("unauth POST mirror/acquire: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauthResp.StatusCode)
	}

	// Wrong session's credential must answer 401.
	wrongReq, _ := http.NewRequest(http.MethodPost, base+"/api/daemon/sessions/sess-a/mirror/acquire", bytes.NewReader(reqBody))
	wrongReq.Header.Set("Authorization", "Bearer token-b")
	wrongResp, err := client.Do(wrongReq)
	if err != nil {
		t.Fatalf("wrong-token POST mirror/acquire: %v", err)
	}
	_ = wrongResp.Body.Close()
	if wrongResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong-token status = %d, want 401", wrongResp.StatusCode)
	}

	// Valid session credential acquires the lease.
	goodReq, _ := http.NewRequest(http.MethodPost, base+"/api/daemon/sessions/sess-a/mirror/acquire", bytes.NewReader(reqBody))
	goodReq.Header.Set("Authorization", "Bearer token-a")
	goodResp, err := client.Do(goodReq)
	if err != nil {
		t.Fatalf("authed POST mirror/acquire: %v", err)
	}
	var acq mirrorAcquireResponse
	if err := json.NewDecoder(goodResp.Body).Decode(&acq); err != nil {
		t.Fatalf("decode acquire: %v", err)
	}
	_ = goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusOK || !acq.OK || acq.LeaseID == "" {
		t.Fatalf("authed acquire = status %d %+v, want 200 ok=true", goodResp.StatusCode, acq)
	}

	// Session B cannot release Session A's lease.
	relBody, _ := json.Marshal(mirrorReleaseRequest{LeaseID: acq.LeaseID})
	crossReq, _ := http.NewRequest(http.MethodPost, base+"/api/daemon/sessions/sess-b/mirror/release", bytes.NewReader(relBody))
	crossReq.Header.Set("Authorization", "Bearer token-b")
	crossResp, err := client.Do(crossReq)
	if err != nil {
		t.Fatalf("cross-session release: %v", err)
	}
	_ = crossResp.Body.Close()
	if store.active.Load() != 1 {
		t.Fatalf("session B released session A's lease; active = %d, want 1", store.active.Load())
	}

	// Session A releases its own lease cleanly.
	ownReq, _ := http.NewRequest(http.MethodPost, base+"/api/daemon/sessions/sess-a/mirror/release", bytes.NewReader(relBody))
	ownReq.Header.Set("Authorization", "Bearer token-a")
	ownResp, err := client.Do(ownReq)
	if err != nil {
		t.Fatalf("own release: %v", err)
	}
	_ = ownResp.Body.Close()
	if store.active.Load() != 0 {
		t.Fatalf("active leases after own release = %d, want 0", store.active.Load())
	}
}

// TestSessionMirrorAcquire_DegradesWhenKeeperDisabled verifies B-4 through the
// real HTTP endpoint when repoKeeper.enabled is explicitly false.
func TestSessionMirrorAcquire_DegradesWhenKeeperDisabled(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	disabled := false
	d, srv, cleanup := mustStartDaemonWith(t, func(opts *Options) {
		cfg, err := LoadConfig(opts.ConfigPath)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		cfg.RepoKeeper.Enabled = &disabled
		if err := WriteConfig(opts.ConfigPath, cfg); err != nil {
			t.Fatalf("WriteConfig: %v", err)
		}
	})
	defer cleanup()

	d.sessionDetails.Set(&SessionDetail{SessionID: "sess-disabled"})
	reqBody, _ := json.Marshal(mirrorAcquireRequest{Remote: "https://example.test/org/repo.git"})
	resp, err := http.Post("http://"+srv.Addr()+"/api/daemon/sessions/sess-disabled/mirror/acquire", "application/json", bytes.NewReader(reqBody)) //nolint:noctx // loopback test server
	if err != nil {
		t.Fatalf("POST mirror/acquire: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out mirrorAcquireResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.StatusCode != http.StatusOK || out.OK {
		t.Fatalf("disabled keeper mirror/acquire = status %d %+v, want 200 ok=false", resp.StatusCode, out)
	}
}
