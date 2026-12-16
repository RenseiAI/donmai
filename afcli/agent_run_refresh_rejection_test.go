package afcli

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/daemon"
	"github.com/RenseiAI/donmai/runtime/heartbeat"
)

// lockedBuffer is a log sink safe for concurrent writers.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestAgentRunCredentialCacheSurfacesRefusedRefreshAndRecovers pins the
// runner half of the restart contract. While the daemon refuses the session's
// detail read (a restarted daemon that lost the entry answered 404 for a day),
// the cache keeps its cached credentials and says so ONCE at ERROR on the
// first repeat instead of only counting heartbeat strikes. When the daemon
// serves the session again, the cache takes the new worker identity and the
// heartbeat's lock refresh carries it.
func TestAgentRunCredentialCacheSurfacesRefusedRefreshAndRecovers(t *testing.T) {
	t.Parallel()
	const (
		sessionID = "sess-restart"
		readToken = "session-read-token"
		oldWorker = "worker-old"
		oldToken  = "token-old"
		newWorker = "worker-new"
		newToken  = "token-new"
	)
	cases := []struct {
		name          string
		refusedStatus int
		refusals      int
		wantErrors    int
	}{
		{name: "single refusal is not escalated", refusedStatus: http.StatusNotFound, refusals: 1, wantErrors: 0},
		{name: "repeated 404 is logged once", refusedStatus: http.StatusNotFound, refusals: 5, wantErrors: 1},
		{name: "repeated 401 is logged once", refusedStatus: http.StatusUnauthorized, refusals: 3, wantErrors: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var serving atomic.Bool
			daemonSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+readToken {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				if !serving.Load() {
					http.Error(w, "refused", tc.refusedStatus)
					return
				}
				_ = json.NewEncoder(w).Encode(&daemon.SessionDetail{ //nolint:gosec // G117: test fixture
					SessionID: sessionID, WorkerID: newWorker, AuthToken: newToken,
				})
			}))
			t.Cleanup(daemonSrv.Close)

			var lockAuth, lockWorker atomic.Value
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					WorkerID string `json:"workerId"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				lockAuth.Store(r.Header.Get("Authorization"))
				lockWorker.Store(body.WorkerID)
				_ = json.NewEncoder(w).Encode(map[string]bool{"refreshed": true})
			}))
			t.Cleanup(upstream.Close)

			logs := &lockedBuffer{}
			cache := newAgentRunCredentialCache(daemonSrv.Client(), daemonSrv.URL, sessionID, readToken,
				&daemon.SessionDetail{SessionID: sessionID, WorkerID: oldWorker, AuthToken: oldToken})
			cache.logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

			for i := 0; i < tc.refusals; i++ {
				got, err := cache.runnerCredentials(context.Background())
				if err == nil {
					t.Fatalf("refusal %d: no error", i+1)
				}
				if got.WorkerID != oldWorker || got.AuthToken != oldToken {
					t.Fatalf("refusal %d: credentials = %+v, want the cached ones", i+1, got)
				}
			}
			if n := strings.Count(logs.String(), "level=ERROR"); n != tc.wantErrors {
				t.Fatalf("ERROR lines = %d, want %d; logs:\n%s", n, tc.wantErrors, logs.String())
			}

			serving.Store(true)
			fixed := time.Unix(1_700_000_000, 0)
			pulser, err := heartbeat.New(heartbeat.Config{
				SessionID:          sessionID,
				WorkerID:           oldWorker,
				AuthToken:          oldToken,
				BaseURL:            upstream.URL,
				Interval:           time.Hour,
				MaxAttemptsPerTick: 1,
				HTTPClient:         upstream.Client(),
				Now:                func() time.Time { return fixed },
				Sleep:              func(time.Duration) {},
				CredentialProvider: func(ctx context.Context) (heartbeat.RuntimeCredentials, error) {
					creds, err := cache.runnerCredentials(ctx)
					return heartbeat.RuntimeCredentials{WorkerID: creds.WorkerID, AuthToken: creds.AuthToken}, err
				},
			})
			if err != nil {
				t.Fatalf("heartbeat.New: %v", err)
			}
			if err := pulser.Start(context.Background()); err != nil {
				t.Fatalf("pulser.Start: %v", err)
			}
			_ = pulser.Stop()
			if got, _ := lockWorker.Load().(string); got != newWorker {
				t.Errorf("lock-refresh workerId = %q, want %q", got, newWorker)
			}
			if got, _ := lockAuth.Load().(string); got != "Bearer "+newToken {
				t.Errorf("lock-refresh Authorization = %q, want the new token", got)
			}
			if tc.wantErrors > 0 && !strings.Contains(logs.String(), "accepts this session's credential refresh again") {
				t.Errorf("recovery not logged; logs:\n%s", logs.String())
			}
		})
	}
}
