package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
	t.Parallel()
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

				ResumeHasPrompt: true,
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
				replacement.installRegisteredIdentity(newWorker, newToken)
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
			if !detail.ResumeHasPrompt {
				t.Error("lost resume prompt flag on restart")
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

// TestSessionDetailStore_RestoreAdoptedCredentialRace exercises the store-level
// ordering between credential refreshes/registrations and restoreAdopted.
func TestSessionDetailStore_RestoreAdoptedCredentialRace(t *testing.T) {
	t.Parallel()
	digest := sha256.Sum256([]byte("runner-read-token"))

	cases := []struct {
		name         string
		run          func(s *sessionDetailStore)
		wantWorkerID string
		wantToken    string
		wantAwaiting bool
		// Optional follow-up refresh after restore to verify the entry stays
		// reachable by subsequent scoped refreshes.
		followUpPrev   string
		followUpWorker string
		followUpToken  string
		wantFollowUp   int
	}{
		{
			name: "refresh same id before insert",
			run: func(s *sessionDetailStore) {
				s.UpdateRuntimeCredentials("wkr-1", "wkr-1", "tok-2")
				s.restoreAdopted(&SessionDetail{SessionID: "sess", WorkerID: "wkr-1", AuthToken: "tok-1"}, digest, false)
			},
			wantWorkerID:   "wkr-1",
			wantToken:      "tok-2",
			wantAwaiting:   false,
			followUpPrev:   "wkr-1",
			followUpWorker: "wkr-1",
			followUpToken:  "tok-3",
			wantFollowUp:   1,
		},
		{
			name: "refresh new id before insert",
			run: func(s *sessionDetailStore) {
				s.UpdateRuntimeCredentials("wkr-1", "wkr-2", "tok-2")
				s.restoreAdopted(&SessionDetail{SessionID: "sess", WorkerID: "wkr-1", AuthToken: "tok-1"}, digest, false)
			},
			wantWorkerID:   "wkr-2",
			wantToken:      "tok-2",
			wantAwaiting:   false,
			followUpPrev:   "wkr-2",
			followUpWorker: "wkr-3",
			followUpToken:  "tok-3",
			wantFollowUp:   1,
		},
		{
			name: "two chained refreshes before insert",
			run: func(s *sessionDetailStore) {
				s.UpdateRuntimeCredentials("wkr-1", "wkr-2", "tok-2")
				s.UpdateRuntimeCredentials("wkr-2", "wkr-3", "tok-3")
				s.restoreAdopted(&SessionDetail{SessionID: "sess", WorkerID: "wkr-1", AuthToken: "tok-1"}, digest, false)
			},
			wantWorkerID:   "wkr-3",
			wantToken:      "tok-3",
			wantAwaiting:   false,
			followUpPrev:   "wkr-3",
			followUpWorker: "wkr-4",
			followUpToken:  "tok-4",
			wantFollowUp:   1,
		},
		{
			name: "stamp before awaiting insert",
			run: func(s *sessionDetailStore) {
				s.stampAwaitingIdentity("wkr-reg", "tok-reg")
				s.restoreAdopted(&SessionDetail{SessionID: "sess", WorkerID: "sidecar-prev-gen", AuthToken: ""}, digest, true)
			},
			wantWorkerID:   "wkr-reg",
			wantToken:      "tok-reg",
			wantAwaiting:   false,
			followUpPrev:   "wkr-reg",
			followUpWorker: "wkr-reg",
			followUpToken:  "tok-reg-2",
			wantFollowUp:   1,
		},
		{
			name: "stamp and refresh before awaiting insert",
			run: func(s *sessionDetailStore) {
				s.stampAwaitingIdentity("wkr-reg", "tok-reg")
				s.UpdateRuntimeCredentials("wkr-reg", "wkr-rot", "tok-rot")
				s.restoreAdopted(&SessionDetail{SessionID: "sess", WorkerID: "sidecar-prev-gen", AuthToken: ""}, digest, true)
			},
			wantWorkerID:   "wkr-rot",
			wantToken:      "tok-rot",
			wantAwaiting:   false,
			followUpPrev:   "wkr-rot",
			followUpWorker: "wkr-rot-2",
			followUpToken:  "tok-rot-2",
			wantFollowUp:   1,
		},
		{
			name: "foreign id refresh before insert",
			run: func(s *sessionDetailStore) {
				s.UpdateRuntimeCredentials("wkr-foreign", "wkr-foreign-2", "tok-foreign")
				s.restoreAdopted(&SessionDetail{SessionID: "sess", WorkerID: "wkr-own", AuthToken: "tok-own"}, digest, false)
			},
			wantWorkerID: "wkr-own",
			wantToken:    "tok-own",
			wantAwaiting: false,
		},
		{
			name: "primary stamp before non-awaiting additional-scope insert",
			run: func(s *sessionDetailStore) {
				s.stampAwaitingIdentity("wkr-primary", "tok-primary")
				s.restoreAdopted(&SessionDetail{SessionID: "sess", WorkerID: "wkr-ext", AuthToken: ""}, digest, false)
			},
			wantWorkerID: "wkr-ext",
			wantToken:    "",
			wantAwaiting: false,
		},
		{
			name: "refresh after insert",
			run: func(s *sessionDetailStore) {
				s.restoreAdopted(&SessionDetail{SessionID: "sess", WorkerID: "wkr-1", AuthToken: "tok-1"}, digest, false)
				s.UpdateRuntimeCredentials("wkr-1", "wkr-2", "tok-2")
			},
			wantWorkerID: "wkr-2",
			wantToken:    "tok-2",
			wantAwaiting: false,
		},
		{
			name: "cycle-safe rotation back to prior worker id",
			run: func(s *sessionDetailStore) {
				s.UpdateRuntimeCredentials("wkr-1", "wkr-2", "tok-2")
				s.UpdateRuntimeCredentials("wkr-2", "wkr-1", "tok-3")
				s.restoreAdopted(&SessionDetail{SessionID: "sess", WorkerID: "wkr-1", AuthToken: "tok-1"}, digest, false)
			},
			wantWorkerID: "wkr-1",
			wantToken:    "tok-3",
			wantAwaiting: false,
		},
		{
			name: "partial token-only then id-only updates before insert",
			run: func(s *sessionDetailStore) {
				s.UpdateRuntimeCredentials("wkr-1", "", "tok-2")
				s.UpdateRuntimeCredentials("wkr-1", "wkr-2", "")
				s.restoreAdopted(&SessionDetail{SessionID: "sess", WorkerID: "wkr-1", AuthToken: "tok-1"}, digest, false)
			},
			wantWorkerID: "wkr-2",
			wantToken:    "tok-2",
			wantAwaiting: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSessionDetailStore()
			tc.run(s)

			got, ok := s.Get("sess")
			if !ok {
				t.Fatal("restored entry missing")
			}
			if got.WorkerID != tc.wantWorkerID || got.AuthToken != tc.wantToken {
				t.Errorf("credentials = (%q, %q), want (%q, %q)",
					got.WorkerID, got.AuthToken, tc.wantWorkerID, tc.wantToken)
			}
			s.mu.RLock()
			gotAwaiting := s.restored["sess"]
			s.mu.RUnlock()
			if gotAwaiting != tc.wantAwaiting {
				t.Errorf("awaiting = %v, want %v", gotAwaiting, tc.wantAwaiting)
			}

			if tc.followUpPrev != "" {
				if n := s.UpdateRuntimeCredentials(tc.followUpPrev, tc.followUpWorker, tc.followUpToken); n != tc.wantFollowUp {
					t.Fatalf("follow-up UpdateRuntimeCredentials updated %d, want %d", n, tc.wantFollowUp)
				}
				after, ok := s.Get("sess")
				if !ok {
					t.Fatal("restored entry missing after follow-up refresh")
				}
				if after.WorkerID != tc.followUpWorker || after.AuthToken != tc.followUpToken {
					t.Errorf("after follow-up credentials = (%q, %q), want (%q, %q)",
						after.WorkerID, after.AuthToken, tc.followUpWorker, tc.followUpToken)
				}
			}
		})
	}
}

// newFakeRefreshServerAndRefresher builds a real CredentialRefresher wired to
// d.installRefreshedIdentity (the same callback Daemon.Start registers) backed
// by an httptest.Server that serves queued refresh or full-reregister steps.
type fakeRefreshStep struct {
	// reregister selects the 404-refresh -> POST /api/workers/register path
	// (which changes the worker id). False keeps the same worker id via
	// POST /api/workers/<id>/refresh-token.
	reregister bool
	workerID   string
	token      string
}

func newTestCredentialRefresher(t *testing.T, d *Daemon, initialWorkerID, initialToken string, steps []fakeRefreshStep) *CredentialRefresher {
	t.Helper()
	var (
		mu  sync.Mutex
		idx int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if idx >= len(steps) {
			mu.Unlock()
			http.Error(w, "no queued refresh step", http.StatusInternalServerError)
			return
		}
		step := steps[idx]
		if strings.HasSuffix(r.URL.Path, "/refresh-token") {
			if step.reregister {
				mu.Unlock()
				http.NotFound(w, r)
				return
			}
			idx++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"runtimeToken":      step.token,
				"heartbeatInterval": 30000,
				"pollInterval":      5000,
			})
			return
		}
		if r.URL.Path == RegisterEndpoint {
			idx++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"workerId":          step.workerID,
				"runtimeToken":      step.token,
				"heartbeatInterval": 30000,
				"pollInterval":      5000,
			})
			return
		}
		mu.Unlock()
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	regOpts := RegistrationOptions{
		OrchestratorURL:       srv.URL,
		RegistrationToken:     "rsk_live_interleaving_test", //nolint:gosec // synthetic test fixture
		Hostname:              "host-interleaving",
		JWTPath:               filepath.Join(t.TempDir(), "daemon.jwt"),
		HTTPClient:            srv.Client(),
		MinReregisterInterval: -1,
	}
	return NewCredentialRefresher(CredentialRefresherOptions{
		Registration: regOpts,
		WorkerID:     initialWorkerID,
		RuntimeJWT:   initialToken,
		OnRefreshed: func(result *RefreshTokenResult) {
			d.installRefreshedIdentity(result.WorkerID, result.RuntimeToken)
		},
	})
}

// TestAdoptedSessionDetailRefreshInterleaving deterministically triggers
// credential refreshes and registration inside the window between the
// credential snapshot and sessionDetails.restoreAdopted during real shim
// adoption, then asserts the credentials served over GET /api/daemon/sessions/<id>.
func TestAdoptedSessionDetailRefreshInterleaving(t *testing.T) {
	t.Parallel()
	const (
		primaryOrg    = "org-primary-interleave"
		additionalOrg = "org-additional-interleave"
		operatorToken = "operator-interleave-token"
	)

	cases := []struct {
		name               string
		sessionOrg         string
		launchWorker       string
		launchToken        string
		additionalOrgs     []string
		initialWorker      string
		initialToken       string
		deleteSidecar      bool
		steps              []fakeRefreshStep
		onInterleave       func(t *testing.T, d *Daemon, refresher *CredentialRefresher)
		wantWorkerID       string
		wantToken          string
		afterAdopt         func(t *testing.T, d *Daemon, refresher *CredentialRefresher)
		wantAfterWorkerID  string
		wantAfterToken     string
		expectHTTPReadable bool
	}{
		{
			name:               "primary same-id refresh during adoption",
			sessionOrg:         primaryOrg,
			launchWorker:       "wkr-old-gen",
			launchToken:        "tok-old-gen",
			initialWorker:      "wkr-1",
			initialToken:       "tok-1",
			expectHTTPReadable: true,
			steps: []fakeRefreshStep{
				{workerID: "wkr-1", token: "tok-2"},
				{workerID: "wkr-1", token: "tok-3"},
			},
			onInterleave: func(t *testing.T, _ *Daemon, refresher *CredentialRefresher) {
				if _, err := refresher.Refresh(context.Background(), "proactive-expiry"); err != nil {
					t.Fatalf("interleaved refresh: %v", err)
				}
			},
			wantWorkerID: "wkr-1",
			wantToken:    "tok-2",
			afterAdopt: func(t *testing.T, _ *Daemon, refresher *CredentialRefresher) {
				if _, err := refresher.Refresh(context.Background(), "proactive-expiry"); err != nil {
					t.Fatalf("follow-up refresh: %v", err)
				}
			},
			wantAfterWorkerID: "wkr-1",
			wantAfterToken:    "tok-3",
		},
		{
			name:               "primary worker-id-changing refresh during adoption",
			sessionOrg:         primaryOrg,
			launchWorker:       "wkr-old-gen",
			launchToken:        "tok-old-gen",
			initialWorker:      "wkr-1",
			initialToken:       "tok-1",
			expectHTTPReadable: true,
			steps: []fakeRefreshStep{
				{reregister: true, workerID: "wkr-2", token: "tok-2"},
				{reregister: true, workerID: "wkr-3", token: "tok-3"},
			},
			onInterleave: func(t *testing.T, _ *Daemon, refresher *CredentialRefresher) {
				if _, err := refresher.Refresh(context.Background(), "worker-not-found"); err != nil {
					t.Fatalf("interleaved reregister refresh: %v", err)
				}
			},
			wantWorkerID: "wkr-2",
			wantToken:    "tok-2",
			afterAdopt: func(t *testing.T, _ *Daemon, refresher *CredentialRefresher) {
				if _, err := refresher.Refresh(context.Background(), "worker-not-found"); err != nil {
					t.Fatalf("follow-up reregister refresh: %v", err)
				}
			},
			wantAfterWorkerID: "wkr-3",
			wantAfterToken:    "tok-3",
		},
		{
			name:               "first registration during adoption",
			sessionOrg:         primaryOrg,
			launchWorker:       "wkr-old-gen",
			launchToken:        "tok-old-gen",
			expectHTTPReadable: true,
			onInterleave: func(_ *testing.T, d *Daemon, _ *CredentialRefresher) {
				d.installRegisteredIdentity("wkr-reg", "tok-reg")
			},
			wantWorkerID: "wkr-reg",
			wantToken:    "tok-reg",
			afterAdopt: func(_ *testing.T, d *Daemon, _ *CredentialRefresher) {
				d.installRefreshedIdentity("wkr-reg", "tok-reg-2")
			},
			wantAfterWorkerID: "wkr-reg",
			wantAfterToken:    "tok-reg-2",
		},
		{
			name:               "additional scope embedder refresh during adoption",
			sessionOrg:         additionalOrg,
			launchWorker:       "wkr-ext-1",
			launchToken:        "tok-ext-1",
			additionalOrgs:     []string{additionalOrg},
			initialWorker:      "wkr-primary",
			initialToken:       "tok-primary",
			expectHTTPReadable: true,
			onInterleave: func(_ *testing.T, d *Daemon, _ *CredentialRefresher) {
				d.UpdateSessionRuntimeCredentials("wkr-ext-1", "wkr-ext-2", "tok-ext-2")
			},
			wantWorkerID: "wkr-ext-2",
			wantToken:    "tok-ext-2",
			afterAdopt: func(t *testing.T, d *Daemon, _ *CredentialRefresher) {
				if n := d.UpdateSessionRuntimeCredentials("wkr-ext-2", "wkr-ext-3", "tok-ext-3"); n != 1 {
					t.Fatalf("follow-up UpdateSessionRuntimeCredentials updated %d, want 1", n)
				}
			},
			wantAfterWorkerID: "wkr-ext-3",
			wantAfterToken:    "tok-ext-3",
		},
		{
			name:               "foreign worker-id refresh during adoption leaves primary entry untouched",
			sessionOrg:         primaryOrg,
			launchWorker:       "wkr-old-gen",
			launchToken:        "tok-old-gen",
			initialWorker:      "wkr-primary-1",
			initialToken:       "tok-primary-1",
			expectHTTPReadable: true,
			onInterleave: func(_ *testing.T, d *Daemon, _ *CredentialRefresher) {
				d.UpdateSessionRuntimeCredentials("wkr-foreign-1", "wkr-foreign-2", "tok-foreign-2")
			},
			wantWorkerID: "wkr-primary-1",
			wantToken:    "tok-primary-1",
		},
		{
			name:               "primary refresh during additional-scope adoption leaves additional entry untouched",
			sessionOrg:         additionalOrg,
			launchWorker:       "wkr-ext-1",
			launchToken:        "tok-ext-1",
			additionalOrgs:     []string{additionalOrg},
			initialWorker:      "wkr-primary-1",
			initialToken:       "tok-primary-1",
			expectHTTPReadable: true,
			steps: []fakeRefreshStep{
				{reregister: true, workerID: "wkr-primary-2", token: "tok-primary-2"},
			},
			onInterleave: func(t *testing.T, _ *Daemon, refresher *CredentialRefresher) {
				if _, err := refresher.Refresh(context.Background(), "worker-not-found"); err != nil {
					t.Fatalf("interleaved primary refresh: %v", err)
				}
			},
			wantWorkerID: "wkr-ext-1",
			wantToken:    "",
		},
		{
			name:               "legacy adopted session refresh during adoption",
			sessionOrg:         primaryOrg,
			launchWorker:       "wkr-old-gen",
			launchToken:        "tok-old-gen",
			initialWorker:      "wkr-1",
			initialToken:       "tok-1",
			deleteSidecar:      true,
			expectHTTPReadable: false,
			steps: []fakeRefreshStep{
				{reregister: true, workerID: "wkr-2", token: "tok-2"},
				{reregister: true, workerID: "wkr-3", token: "tok-3"},
			},
			onInterleave: func(t *testing.T, _ *Daemon, refresher *CredentialRefresher) {
				if _, err := refresher.Refresh(context.Background(), "worker-not-found"); err != nil {
					t.Fatalf("interleaved legacy refresh: %v", err)
				}
			},
			wantWorkerID: "wkr-2",
			wantToken:    "tok-2",
			afterAdopt: func(t *testing.T, _ *Daemon, refresher *CredentialRefresher) {
				if _, err := refresher.Refresh(context.Background(), "worker-not-found"); err != nil {
					t.Fatalf("follow-up legacy refresh: %v", err)
				}
			},
			wantAfterWorkerID: "wkr-3",
			wantAfterToken:    "tok-3",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sessionID := fmt.Sprintf("interleave-session-%d", i)

			f := newShimSpawnFixture(t, func(cfg *SessionShimConfig) {
				cfg.OrgID = tc.sessionOrg
			})
			lease, ok := f.daemon.sessionDetails.Reserve(sessionID, tc.launchWorker, tc.launchToken)
			if !ok {
				t.Fatal("Reserve refused fresh session")
			}
			if !f.daemon.sessionDetails.Publish(lease, &SessionDetail{ //nolint:gosec // G101: test fixture values
				SessionID:      sessionID,
				OrganizationID: tc.sessionOrg,
				ProjectName:    "p1",
				WorkerID:       tc.launchWorker,
				AuthToken:      tc.launchToken,
			}) {
				t.Fatal("Publish refused reserved detail")
			}
			readToken, ok := f.daemon.sessionDetails.readTokenFor(sessionID)
			if !ok {
				t.Fatal("no read token minted")
			}
			spec := f.interactiveSpec(sessionID)
			spec.OrganizationID = tc.sessionOrg
			if _, err := f.daemon.spawner.AcceptWork(spec); err != nil {
				t.Fatalf("launch: %v", err)
			}
			f.daemon.ReleaseAdoptedSessionShims()

			if tc.deleteSidecar {
				entries, err := os.ReadDir(f.registry)
				if err != nil {
					t.Fatalf("read registry: %v", err)
				}
				for _, e := range entries {
					if strings.HasSuffix(e.Name(), ".detail") {
						if err := os.Remove(filepath.Join(f.registry, e.Name())); err != nil {
							t.Fatalf("remove sidecar: %v", err)
						}
					}
				}
			}

			replacement := New(Options{
				SkipRegistration: true,
				ControlToken:     operatorToken,
				SessionShim: SessionShimConfig{
					EnableAdoption:      true,
					RegistryDir:         f.registry,
					HostID:              "host-interleave",
					OrgID:               primaryOrg,
					AdoptionBatchOrgIDs: tc.additionalOrgs,
					OnAdoptionBatch: func(context.Context, SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
						return SessionShimAdoptionBatchReceipt{DurableCorrelation: []byte("interleave-batch")}, nil
					},
					OnSessionEventDurable: func(sessionshim.Identity, sessionshim.ControllerEvent) error { return nil },
				},
			})
			t.Cleanup(func() {
				_ = replacement.StopAdoptedSessionShim(tc.sessionOrg, sessionID, shimwire.StopHostShutdown)
				replacement.ReleaseAdoptedSessionShims()
			})

			if tc.initialWorker != "" {
				replacement.installRegisteredIdentity(tc.initialWorker, tc.initialToken)
			}
			var refresher *CredentialRefresher
			if len(tc.steps) > 0 {
				refresher = newTestCredentialRefresher(t, replacement, tc.initialWorker, tc.initialToken, tc.steps)
			}

			hookRan := false
			replacement.beforeRestoreAdoptedDetail = func() {
				hookRan = true
				tc.onInterleave(t, replacement, refresher)
			}
			if err := replacement.adoptSessionShims(context.Background()); err != nil {
				t.Fatalf("adoptSessionShims: %v", err)
			}
			if !hookRan {
				t.Fatal("beforeRestoreAdoptedDetail hook did not fire")
			}

			daemonSrv := httptest.NewServer(NewServer(replacement).httpd.Handler)
			t.Cleanup(daemonSrv.Close)

			assertCreds := func(label, wantWorker, wantTok string) {
				t.Helper()
				if tc.expectHTTPReadable {
					status, detail := fetchDetailAs(t, daemonSrv.URL, sessionID, readToken)
					if status != http.StatusOK {
						t.Fatalf("%s: GET detail status = %d, want 200", label, status)
					}
					if detail.WorkerID != wantWorker || detail.AuthToken != wantTok {
						t.Errorf("%s: HTTP detail credentials = (%q, %q), want (%q, %q)",
							label, detail.WorkerID, detail.AuthToken, wantWorker, wantTok)
					}
				} else {
					detail, ok := replacement.SessionDetail(sessionID)
					if !ok {
						t.Fatalf("%s: SessionDetail missing", label)
					}
					if detail.WorkerID != wantWorker || detail.AuthToken != wantTok {
						t.Errorf("%s: stored detail credentials = (%q, %q), want (%q, %q)",
							label, detail.WorkerID, detail.AuthToken, wantWorker, wantTok)
					}
				}
			}

			assertCreds("after adoption", tc.wantWorkerID, tc.wantToken)
			replacement.sessionDetails.mu.RLock()
			awaiting := replacement.sessionDetails.restored[sessionID]
			replacement.sessionDetails.mu.RUnlock()
			if awaiting {
				t.Errorf("restored[%q] still awaiting after adoption", sessionID)
			}

			if tc.afterAdopt != nil {
				tc.afterAdopt(t, replacement, refresher)
				assertCreds("after follow-up refresh", tc.wantAfterWorkerID, tc.wantAfterToken)
			}
		})
	}
}

// TestAdoptedSessionRegistrationStampingViaStart drives the daemon's real Start
// registration path (adopt-before-register) against a fake registration server
// and asserts that an adopted session exposes the registered credentials on
// GET /api/daemon/sessions/<id> with the session's read token.
func TestAdoptedSessionRegistrationStampingViaStart(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_FORCE_STUB", "0")
	const (
		orgID         = "org-start-registration"
		sessionID     = "lineage-start-registration"
		oldWorker     = "wkr-before-start"
		oldToken      = "tok-before-start"
		regWorker     = "wkr-registered-by-start"
		regToken      = "tok-registered-by-start"
		rotatedToken  = "tok-rotated-after-start"
		operatorToken = "operator-start-token"
	)

	f := newShimSpawnFixture(t, func(cfg *SessionShimConfig) {
		cfg.OrgID = orgID
	})
	lease, ok := f.daemon.sessionDetails.Reserve(sessionID, oldWorker, oldToken)
	if !ok {
		t.Fatal("Reserve refused fresh session")
	}
	if !f.daemon.sessionDetails.Publish(lease, &SessionDetail{ //nolint:gosec // G101: test fixture values
		SessionID:      sessionID,
		OrganizationID: orgID,
		ProjectName:    "p1",
		WorkerID:       oldWorker,
		AuthToken:      oldToken,
	}) {
		t.Fatal("Publish refused reserved detail")
	}
	readToken, ok := f.daemon.sessionDetails.readTokenFor(sessionID)
	if !ok {
		t.Fatal("no read token minted")
	}
	spec := f.interactiveSpec(sessionID)
	spec.OrganizationID = orgID
	if _, err := f.daemon.spawner.AcceptWork(spec); err != nil {
		t.Fatalf("launch: %v", err)
	}
	f.daemon.ReleaseAdoptedSessionShims()

	var registerCalls atomic.Int32
	orchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case RegisterEndpoint:
			registerCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"workerId":          regWorker,
				"runtimeToken":      regToken,
				"heartbeatInterval": 60000,
				"pollInterval":      60000,
			})
		case "/api/workers/" + regWorker + "/refresh-token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"runtimeToken":      rotatedToken,
				"heartbeatInterval": 60000,
				"pollInterval":      60000,
			})
		case "/api/workers/" + regWorker + "/heartbeat":
			_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
		case "/api/workers/" + regWorker + "/poll":
			_ = json.NewEncoder(w).Encode(map[string]any{"work": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(orchSrv.Close)

	dir, err := os.MkdirTemp("", "donmai-start-reg-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	configPath := filepath.Join(dir, "daemon.yaml")
	cfg := DefaultConfig()
	cfg.Machine.ID = "host-start-reg-test"
	cfg.Orchestrator.URL = orchSrv.URL
	cfg.Orchestrator.AuthToken = "rsk_live_start_registration_test" //nolint:gosec // synthetic test fixture
	if err := WriteConfig(configPath, cfg); err != nil {
		t.Fatalf("WriteConfig: %v", err)
	}

	replacement := New(Options{
		ConfigPath:             configPath,
		JWTPath:                filepath.Join(dir, "daemon.jwt"),
		SkipWizard:             true,
		ControlToken:           operatorToken,
		OrchestratorHTTPClient: orchSrv.Client(),
		SessionShim: SessionShimConfig{
			EnableAdoption: true,
			RegistryDir:    f.registry,
			HostID:         "host-start-reg",
			OrgID:          orgID,
			OnAdoptionBatch: func(context.Context, SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
				return SessionShimAdoptionBatchReceipt{DurableCorrelation: []byte("start-reg-batch")}, nil
			},
			OnSessionEventDurable: func(sessionshim.Identity, sessionshim.ControllerEvent) error { return nil },
		},
	})
	t.Cleanup(func() {
		_ = replacement.StopAdoptedSessionShim(orgID, sessionID, shimwire.StopHostShutdown)
		_ = replacement.Stop(context.Background())
		replacement.ReleaseAdoptedSessionShims()
	})

	if err := replacement.Start(context.Background()); err != nil {
		t.Fatalf("replacement.Start: %v", err)
	}
	if registerCalls.Load() == 0 {
		t.Fatal("real registration endpoint was not called by Start")
	}

	daemonSrv := httptest.NewServer(NewServer(replacement).httpd.Handler)
	t.Cleanup(daemonSrv.Close)

	status, detail := fetchDetailAs(t, daemonSrv.URL, sessionID, readToken)
	if status != http.StatusOK {
		t.Fatalf("GET detail status = %d, want 200", status)
	}
	if detail.WorkerID != regWorker || detail.AuthToken != regToken {
		t.Fatalf("registered adopted credentials = (%q, %q), want (%q, %q)",
			detail.WorkerID, detail.AuthToken, regWorker, regToken)
	}

	// Verify the daemon's real CredentialRefresher keeps the adopted entry fresh.
	replacement.mu.RLock()
	creds := replacement.credentials
	replacement.mu.RUnlock()
	if creds == nil {
		t.Fatal("Start did not construct CredentialRefresher")
	}
	if _, err := creds.Refresh(context.Background(), "proactive-expiry"); err != nil {
		t.Fatalf("creds.Refresh: %v", err)
	}
	_, rotated := fetchDetailAs(t, daemonSrv.URL, sessionID, readToken)
	if rotated.WorkerID != regWorker || rotated.AuthToken != rotatedToken {
		t.Fatalf("rotated adopted credentials = (%q, %q), want (%q, %q)",
			rotated.WorkerID, rotated.AuthToken, regWorker, rotatedToken)
	}
}

// TestAdoptedSessionDetailConcurrentRefreshAndRestore runs concurrent
// credential refreshes alongside concurrent session-detail restores and
// verifies every restored entry converges onto the final credentials without
// data races or cross-scope contamination.
func TestAdoptedSessionDetailConcurrentRefreshAndRestore(t *testing.T) {
	t.Parallel()
	const (
		primaryOrg    = "org-smoke-primary"
		additionalOrg = "org-smoke-additional"
		primaryCount  = 16
		addlCount     = 8
		refreshSteps  = 40
	)

	reg, err := sessionshim.NewRegistry(t.TempDir())
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	cfg := SessionShimConfig{
		OrgID:               primaryOrg,
		AdoptionBatchOrgIDs: []string{additionalOrg},
	}

	d := New(Options{SkipRegistration: true, SessionShim: cfg})
	// Seed primary and additional-scope sidecars.
	primaryIDs := make([]sessionshim.Identity, primaryCount)
	for i := range primaryIDs {
		id := sessionshim.Identity{OrgID: primaryOrg, SessionID: fmt.Sprintf("smoke-primary-%d", i)}
		primaryIDs[i] = id
		raw, err := json.Marshal(map[string]string{"sessionId": id.SessionID, "organizationId": primaryOrg})
		if err != nil {
			t.Fatalf("marshal sidecar: %v", err)
		}
		sc := sessionshim.NewSessionDetailSidecar(id, 1, sha256.Sum256([]byte("tok-"+id.SessionID)), "wkr-old", raw)
		if err := reg.PutSessionDetailSidecar(sc); err != nil {
			t.Fatalf("PutSessionDetailSidecar: %v", err)
		}
	}
	addlIDs := make([]sessionshim.Identity, addlCount)
	for i := range addlIDs {
		id := sessionshim.Identity{OrgID: additionalOrg, SessionID: fmt.Sprintf("smoke-addl-%d", i)}
		addlIDs[i] = id
		raw, err := json.Marshal(map[string]string{"sessionId": id.SessionID, "organizationId": additionalOrg})
		if err != nil {
			t.Fatalf("marshal sidecar: %v", err)
		}
		sc := sessionshim.NewSessionDetailSidecar(id, 1, sha256.Sum256([]byte("tok-"+id.SessionID)), "wkr-ext-0", raw)
		if err := reg.PutSessionDetailSidecar(sc); err != nil {
			t.Fatalf("PutSessionDetailSidecar: %v", err)
		}
	}

	start := make(chan struct{})
	var wg sync.WaitGroup

	// Primary registration followed by serialized primary refreshes (alternating
	// same-id token rotations and worker-id-changing rotations).
	var (
		primaryMu      sync.Mutex
		primaryStep    int
		finalExtWorker string
		finalExtToken  string
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		d.installRegisteredIdentity("wkr-p-0", "tok-p-0")
		var inner sync.WaitGroup
		for range 4 {
			inner.Add(1)
			go func() {
				defer inner.Done()
				for range refreshSteps / 4 {
					primaryMu.Lock()
					primaryStep++
					step := primaryStep
					var nextWorker string
					if step%3 == 0 {
						nextWorker = fmt.Sprintf("wkr-p-%d", step)
					} else {
						nextWorker, _ = d.RuntimeCredentials()
					}
					nextToken := fmt.Sprintf("tok-p-%d", step)
					d.installRefreshedIdentity(nextWorker, nextToken)
					primaryMu.Unlock()
				}
			}()
		}
		inner.Wait()
	}()

	// Additional-scope embedder refreshes running concurrently.
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		prevWorker := "wkr-ext-0"
		for step := 1; step <= refreshSteps; step++ {
			nextWorker := prevWorker
			if step%4 == 0 {
				nextWorker = fmt.Sprintf("wkr-ext-%d", step)
			}
			nextToken := fmt.Sprintf("tok-ext-%d", step)
			d.UpdateSessionRuntimeCredentials(prevWorker, nextWorker, nextToken)
			prevWorker = nextWorker
			finalExtWorker = nextWorker
			finalExtToken = nextToken
		}
	}()

	// Concurrent restores of primary and additional-scope sessions.
	for _, id := range primaryIDs {
		wg.Add(1)
		go func(id sessionshim.Identity) {
			defer wg.Done()
			<-start
			d.restoreAdoptedSessionDetail(reg, cfg, id, 1)
		}(id)
	}
	for _, id := range addlIDs {
		wg.Add(1)
		go func(id sessionshim.Identity) {
			defer wg.Done()
			<-start
			d.restoreAdoptedSessionDetail(reg, cfg, id, 1)
		}(id)
	}

	close(start)
	wg.Wait()

	finalPrimaryWorker, finalPrimaryToken := d.RuntimeCredentials()
	for _, id := range primaryIDs {
		got, ok := d.SessionDetail(id.SessionID)
		if !ok {
			t.Fatalf("missing primary session %s", id.SessionID)
		}
		if got.WorkerID != finalPrimaryWorker || got.AuthToken != finalPrimaryToken {
			t.Errorf("primary %s = (%q, %q), want (%q, %q)",
				id.SessionID, got.WorkerID, got.AuthToken, finalPrimaryWorker, finalPrimaryToken)
		}
		d.sessionDetails.mu.RLock()
		awaiting := d.sessionDetails.restored[id.SessionID]
		d.sessionDetails.mu.RUnlock()
		if awaiting {
			t.Errorf("primary %s still awaiting", id.SessionID)
		}
	}
	for _, id := range addlIDs {
		got, ok := d.SessionDetail(id.SessionID)
		if !ok {
			t.Fatalf("missing additional-scope session %s", id.SessionID)
		}
		if got.WorkerID != finalExtWorker || got.AuthToken != finalExtToken {
			t.Errorf("additional %s = (%q, %q), want (%q, %q)",
				id.SessionID, got.WorkerID, got.AuthToken, finalExtWorker, finalExtToken)
		}
	}
}

// TestSessionDetailStore_CredentialRotationsBounded verifies that repeated
// worker-id rotations keep the store's rotation map within its fixed bound
// while retaining the most recent rotations.
func TestSessionDetailStore_CredentialRotationsBounded(t *testing.T) {
	t.Parallel()
	s := newSessionDetailStore()
	total := maxTrackedCredentialRotations + 50
	for i := range total {
		prev := fmt.Sprintf("wkr-%d", i)
		next := fmt.Sprintf("wkr-%d", i+1)
		tok := fmt.Sprintf("tok-%d", i+1)
		s.UpdateRuntimeCredentials(prev, next, tok)
	}

	s.mu.RLock()
	gotLen := len(s.credentialRotations)
	s.mu.RUnlock()
	if gotLen > maxTrackedCredentialRotations {
		t.Fatalf("credentialRotations len = %d, want <= %d", gotLen, maxTrackedCredentialRotations)
	}

	// Recent rotations are still replayed accurately.
	digest := sha256.Sum256([]byte("bounded-read-token"))
	recentPrev := fmt.Sprintf("wkr-%d", total-5)
	if !s.restoreAdopted(&SessionDetail{SessionID: "sess-recent", WorkerID: recentPrev, AuthToken: "stale"}, digest, false) {
		t.Fatal("restoreAdopted returned false")
	}
	got, ok := s.Get("sess-recent")
	if !ok {
		t.Fatal("restored entry missing")
	}
	wantWorker := fmt.Sprintf("wkr-%d", total)
	wantToken := fmt.Sprintf("tok-%d", total)
	if got.WorkerID != wantWorker || got.AuthToken != wantToken {
		t.Errorf("recent restored credentials = (%q, %q), want (%q, %q)",
			got.WorkerID, got.AuthToken, wantWorker, wantToken)
	}
}
