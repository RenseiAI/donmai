package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/heartbeat"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// fakeLockRefreshUpstream is a control plane that accepts lock refreshes
// only from the CURRENT worker credentials and records what each one carried.
type fakeLockRefreshUpstream struct {
	srv *httptest.Server

	mu        sync.Mutex
	workerID  string
	token     string
	refreshes []observedLockRefresh
}

type observedLockRefresh struct {
	authorization string
	workerID      string
	status        int
}

func newFakeLockRefreshUpstream(t *testing.T, workerID, token string) *fakeLockRefreshUpstream {
	t.Helper()
	u := &fakeLockRefreshUpstream{workerID: workerID, token: token}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/lock-refresh") {
			http.NotFound(w, r)
			return
		}
		var body struct {
			WorkerID string `json:"workerId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		u.mu.Lock()
		status := http.StatusOK
		if r.Header.Get("Authorization") != "Bearer "+u.token || body.WorkerID != u.workerID {
			status = http.StatusUnauthorized
		}
		u.refreshes = append(u.refreshes, observedLockRefresh{
			authorization: r.Header.Get("Authorization"), workerID: body.WorkerID, status: status,
		})
		u.mu.Unlock()
		if status != http.StatusOK {
			http.Error(w, "unauthorized", status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"refreshed": true})
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *fakeLockRefreshUpstream) observed() []observedLockRefresh {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]observedLockRefresh(nil), u.refreshes...)
}

// fetchDetailAs reads the session detail the way a runner does: with the
// per-session read token as the bearer.
func fetchDetailAs(t *testing.T, base, sessionID, bearer string) (int, SessionDetail) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+"/api/daemon/sessions/"+sessionID, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET detail: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var detail SessionDetail
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
			t.Fatalf("decode detail: %v", err)
		}
	}
	return resp.StatusCode, detail
}

// TestAdoptedSessionKeepsFreshCredentialsAcrossDaemonRestart pins the restart
// contract for a session's runtime credentials. A session is launched under
// shim ownership, the daemon "restarts" (a replacement daemon with a fresh
// in-memory store adopts the still-running shim), and the control plane now
// accepts only the replacement's re-registered worker identity.
//
// Before the fix the replacement had no detail entry for the adopted session:
// the runner's detail read answered 404, the runner kept presenting the old
// worker token, and every lock refresh was refused until the session was
// orphaned.
func TestAdoptedSessionKeepsFreshCredentialsAcrossDaemonRestart(t *testing.T) {
	const (
		orgID         = "org-restart-credentials"
		oldWorker     = "worker-before-restart"
		oldToken      = "token-before-restart"
		newWorker     = "worker-after-restart"
		newToken      = "token-after-restart"
		rotatedToken  = "token-after-rotation"
		operatorToken = "operator-control-token"
		mcpSecret     = "mcp-secret-value"
	)
	cases := []struct {
		name      string
		sessionID string
		// registeredBeforeAdoption models the hosted order (the daemon
		// registers, then adopts). False models adopt-before-register, where
		// the registration stamps the entry afterwards.
		registeredBeforeAdoption bool
	}{
		{name: "registered before adoption", sessionID: "lineage-credentials-a", registeredBeforeAdoption: true},
		{name: "adopted before registration", sessionID: "lineage-credentials-b", registeredBeforeAdoption: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newFakeLockRefreshUpstream(t, oldWorker, oldToken)
			f := newShimSpawnFixture(t)
			sessionID := tc.sessionID

			// Accept: the original daemon publishes the detail and mints the
			// read token before the shim launches, exactly as acceptWork does.
			lease, ok := f.daemon.sessionDetails.Reserve(sessionID, oldWorker, oldToken)
			if !ok {
				t.Fatal("Reserve refused a fresh session")
			}
			if !f.daemon.sessionDetails.Publish(lease, &SessionDetail{ //nolint:gosec // G101: test fixture values
				SessionID:      sessionID,
				OrganizationID: orgID,
				ProjectName:    "p1",
				IssueID:        "issue-restart",
				Repository:     "https://user:repo-password@example.invalid/x/y",
				PlatformURL:    upstream.srv.URL,
				WorkerID:       oldWorker,
				AuthToken:      oldToken,
				McpAuthToken:   mcpSecret,
			}) {
				t.Fatal("Publish refused the reserved detail")
			}
			readToken, ok := f.daemon.sessionDetails.readTokenFor(sessionID)
			if !ok {
				t.Fatal("no read token minted at reserve")
			}
			spec := f.interactiveSpec(sessionID)
			spec.OrganizationID = orgID
			if _, err := f.daemon.spawner.AcceptWork(spec); err != nil {
				t.Fatalf("launch: %v", err)
			}

			// The persisted sidecar must carry nothing secret.
			entries, err := os.ReadDir(f.registry)
			if err != nil {
				t.Fatalf("read registry: %v", err)
			}
			sawDetail := false
			for _, e := range entries {
				if !strings.HasSuffix(e.Name(), ".detail") {
					continue
				}
				sawDetail = true
				raw, err := os.ReadFile(filepath.Join(f.registry, e.Name()))
				if err != nil {
					t.Fatalf("read sidecar: %v", err)
				}
				for _, secret := range []string{oldToken, readToken, mcpSecret, "repo-password"} {
					if strings.Contains(string(raw), secret) {
						t.Errorf("detail sidecar carries a secret %q: %s", secret, raw)
					}
				}
			}
			if !sawDetail {
				t.Fatal("launch wrote no session detail sidecar")
			}

			// Restart: the original daemon's memory is gone; a replacement
			// re-registers under a new worker identity and adopts the shim.
			f.daemon.ReleaseAdoptedSessionShims()
			upstream.mu.Lock()
			upstream.workerID, upstream.token = newWorker, newToken
			upstream.mu.Unlock()

			replacement := New(Options{
				SkipRegistration: true,
				ControlToken:     operatorToken,
				SessionShim: SessionShimConfig{
					EnableAdoption: true,
					RegistryDir:    f.registry,
					HostID:         "host-restart-credentials",
					OrgID:          orgID,
					OnAdoptionBatch: func(context.Context, SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
						return SessionShimAdoptionBatchReceipt{DurableCorrelation: []byte("restart-credentials-batch")}, nil
					},
					OnSessionEventDurable: func(sessionshim.Identity, sessionshim.ControllerEvent) error { return nil },
				},
			})
			t.Cleanup(func() {
				_ = replacement.StopAdoptedSessionShim(orgID, sessionID, shimwire.StopHostShutdown)
				replacement.ReleaseAdoptedSessionShims()
			})
			register := func() {
				replacement.mu.Lock()
				replacement.workerID, replacement.jwt = newWorker, newToken
				replacement.mu.Unlock()
				replacement.sessionDetails.stampAwaitingIdentity(newWorker, newToken)
			}
			if tc.registeredBeforeAdoption {
				register()
			}
			if err := replacement.adoptSessionShims(context.Background()); err != nil {
				t.Fatalf("startup adoption: %v", err)
			}
			if !tc.registeredBeforeAdoption {
				register()
			}

			daemonSrv := httptest.NewServer(NewServer(replacement).httpd.Handler)
			t.Cleanup(daemonSrv.Close)

			status, detail := fetchDetailAs(t, daemonSrv.URL, sessionID, readToken)
			if status != http.StatusOK {
				t.Fatalf("adopted session detail status = %d, want 200", status)
			}
			if detail.WorkerID != newWorker || detail.AuthToken != newToken {
				t.Fatalf("adopted session credentials = (%q, %q), want the re-registered (%q, %q)",
					detail.WorkerID, detail.AuthToken, newWorker, newToken)
			}
			if detail.ProjectName != "p1" || detail.IssueID != "issue-restart" || detail.PlatformURL != upstream.srv.URL {
				t.Errorf("restored identity = %+v, want the launch-time project, issue and platform", detail)
			}
			if detail.McpAuthToken != "" {
				t.Errorf("restored detail carries an MCP token %q; nothing secret is persisted", detail.McpAuthToken)
			}
			// A bearer that is not the session's read token gets no credentials.
			if status, other := fetchDetailAs(t, daemonSrv.URL, sessionID, "not-the-read-token"); status != http.StatusOK || other.AuthToken != "" {
				t.Errorf("foreign bearer: status %d, authToken %q; want the redacted detail", status, other.AuthToken)
			}

			// The runner's heartbeat resolves credentials through the
			// daemon's detail route on every tick, as `agent run` does.
			fixed := time.Unix(1_700_000_000, 0)
			pulser, err := heartbeat.New(heartbeat.Config{
				SessionID:          sessionID,
				WorkerID:           oldWorker,
				AuthToken:          oldToken,
				BaseURL:            upstream.srv.URL,
				Interval:           time.Hour,
				MaxAttemptsPerTick: 1,
				HTTPClient:         upstream.srv.Client(),
				Now:                func() time.Time { return fixed },
				Sleep:              func(time.Duration) {},
				CredentialProvider: func(context.Context) (heartbeat.RuntimeCredentials, error) {
					_, fresh := fetchDetailAs(t, daemonSrv.URL, sessionID, readToken)
					return heartbeat.RuntimeCredentials{WorkerID: fresh.WorkerID, AuthToken: fresh.AuthToken}, nil
				},
			})
			if err != nil {
				t.Fatalf("heartbeat.New: %v", err)
			}
			if err := pulser.Start(context.Background()); err != nil {
				t.Fatalf("pulser.Start: %v", err)
			}
			_ = pulser.Stop()
			got := upstream.observed()
			if len(got) == 0 {
				t.Fatal("no lock refresh reached the upstream")
			}
			if first := got[0]; first.status != http.StatusOK || first.workerID != newWorker || first.authorization != "Bearer "+newToken {
				t.Fatalf("lock refresh = %+v, want the re-registered credentials accepted", first)
			}

			// From here on the ordinary refresher keeps the entry fresh.
			if n := replacement.UpdateSessionRuntimeCredentials(newWorker, newWorker, rotatedToken); n != 1 {
				t.Fatalf("UpdateSessionRuntimeCredentials updated %d entries, want the adopted one", n)
			}
			if _, rotated := fetchDetailAs(t, daemonSrv.URL, sessionID, readToken); rotated.AuthToken != rotatedToken {
				t.Fatalf("after rotation authToken = %q, want %q", rotated.AuthToken, rotatedToken)
			}
		})
	}
}

// TestRestoredSessionDetailStoreLifecycle pins the store half: a restored
// entry authenticates only its read token's digest, never displaces an entry
// this generation accepted, and is dropped with its credential when the
// adopted session ends.
func TestRestoredSessionDetailStoreLifecycle(t *testing.T) {
	t.Parallel()
	digest := sha256.Sum256([]byte("read-token"))
	cases := []struct {
		name   string
		check  func(t *testing.T, s *sessionDetailStore)
		accept bool
	}{
		{
			name: "digest authenticates the read token only",
			check: func(t *testing.T, s *sessionDetailStore) {
				if !s.verifySessionReadToken("sess", "read-token") {
					t.Error("restored entry refused its own read token")
				}
				if s.verifySessionReadToken("sess", "other") {
					t.Error("restored entry accepted a foreign token")
				}
			},
		},
		{
			name:   "an accepted entry is never displaced",
			accept: true,
			check: func(t *testing.T, s *sessionDetailStore) {
				got, _ := s.Get("sess")
				if got.WorkerID != "accepted-worker" {
					t.Errorf("WorkerID = %q, want the accepted entry's", got.WorkerID)
				}
				if s.deleteRestored("sess") {
					t.Error("deleteRestored removed an accepted entry")
				}
			},
		},
		{
			name: "terminal drops entry and credential",
			check: func(t *testing.T, s *sessionDetailStore) {
				if !s.deleteRestored("sess") {
					t.Fatal("deleteRestored refused a restored entry")
				}
				if _, ok := s.Get("sess"); ok {
					t.Error("restored entry outlived its session")
				}
				if s.verifySessionReadToken("sess", "read-token") {
					t.Error("read credential outlived its session")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSessionDetailStore()
			if tc.accept {
				s.Set(&SessionDetail{SessionID: "sess", WorkerID: "accepted-worker"})
			}
			restored := s.restoreAdopted(&SessionDetail{SessionID: "sess", WorkerID: "restored-worker"}, digest, false)
			if restored == tc.accept {
				t.Fatalf("restoreAdopted = %v with accepted entry %v", restored, tc.accept)
			}
			tc.check(t, s)
		})
	}
}
