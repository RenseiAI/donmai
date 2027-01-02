package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/interview"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

func TestHeartbeatService_ReportsExplicitZeroCapacity(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	t.Setenv("DONMAI_DAEMON_FORCE_STUB", "0")

	requests := make(chan map[string]json.RawMessage, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/workers/capacity-worker/heartbeat" ||
			r.Header.Get("Authorization") != "Bearer capacity-fixture-token" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- body
		_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
	}))
	t.Cleanup(server.Close)

	maximum := 2
	heartbeat := NewHeartbeatService(HeartbeatOptions{
		WorkerID: "capacity-worker", Hostname: "capacity-fixture",
		OrchestratorURL: server.URL, RuntimeJWT: "capacity-fixture-token",
		GetActiveCount: func() int { return 1 },
		GetMaxCount:    func() int { return maximum },
		GetStatus:      func() RegistrationStatus { return RegistrationBusy },
	})
	for _, wanted := range []int{2, 0} {
		maximum = wanted
		ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
		err := heartbeat.sendOneResult(ctx)
		cancel()
		if err != nil {
			t.Fatalf("send capacity %d heartbeat: %v", wanted, err)
		}
		var body map[string]json.RawMessage
		select {
		case body = <-requests:
		default:
			t.Fatal("heartbeat returned without an HTTP request")
		}
		raw, present := body["maxSessions"]
		var actual int
		if !present || json.Unmarshal(raw, &actual) != nil || actual != wanted {
			t.Fatalf("heartbeat omitted or changed capacity: present=%t raw=%s want=%d", present, raw, wanted)
		}
		if string(body["activeCount"]) != "1" {
			t.Fatalf("held worker occupancy changed: %s", body["activeCount"])
		}
	}
}

func TestHeartbeatService_StartStop(t *testing.T) {
	var count int32
	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID: "w1", Hostname: "h", IntervalSeconds: 1,
		GetActiveCount: func() int { return 0 },
		GetMaxCount:    func() int { return 1 },
		GetStatus:      func() RegistrationStatus { return RegistrationIdle },
		OnHeartbeat:    func(_ HeartbeatPayload) { atomic.AddInt32(&count, 1) },
	})
	hs.Start()
	if !hs.IsRunning() {
		t.Fatal("expected running after Start")
	}
	// Wait for the immediate first heartbeat.
	deadline := time.Now().Add(testlimit.Hang)
	for time.Now().Before(deadline) && atomic.LoadInt32(&count) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if atomic.LoadInt32(&count) == 0 {
		t.Fatal("expected at least one heartbeat")
	}
	hs.Stop()
	if hs.IsRunning() {
		t.Fatal("expected not running after Stop")
	}
	got := hs.LastPayload()
	if got.WorkerID != "w1" {
		t.Errorf("LastPayload.WorkerID = %q", got.WorkerID)
	}
}

func TestHeartbeatService_IdempotentStart(_ *testing.T) {
	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID: "x", Hostname: "h",
		GetActiveCount: func() int { return 0 },
		GetMaxCount:    func() int { return 1 },
		GetStatus:      func() RegistrationStatus { return RegistrationIdle },
	})
	hs.Start()
	hs.Start() // should be a no-op
	hs.Stop()
}

// TestHeartbeatService_HitsPlatformEndpoint verifies the heartbeat HTTP call
// targets /api/workers/<id>/heartbeat with the runtime JWT in the
// Authorization header and { activeCount, maxSessions } in the body.
func TestHeartbeatService_HitsPlatformEndpoint(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")

	var (
		mu    sync.Mutex
		count int
		path  string
		auth  string
		body  map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		count++
		path = r.URL.Path
		auth = r.Header.Get("Authorization")
		buf, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(buf, &body)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"acknowledged":     true,
			"serverTime":       time.Now().UTC().Format(time.RFC3339),
			"pendingWorkCount": 0,
		})
	}))
	t.Cleanup(srv.Close)

	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID:        "wkr_test1",
		Hostname:        "h",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "runtime.jwt.value",
		IntervalSeconds: 1,
		GetActiveCount:  func() int { return 3 },
		GetMaxCount:     func() int { return 8 },
		GetStatus:       func() RegistrationStatus { return RegistrationIdle },
	})
	hs.Start()
	t.Cleanup(hs.Stop)

	// Wait for the immediate first heartbeat to round-trip.
	deadline := time.Now().Add(testlimit.Hang)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := count
		mu.Unlock()
		if got > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if count == 0 {
		t.Fatal("expected at least one heartbeat HTTP call")
	}
	if path != "/api/workers/wkr_test1/heartbeat" {
		t.Errorf("path = %q, want /api/workers/wkr_test1/heartbeat", path)
	}
	if auth != "Bearer runtime.jwt.value" {
		t.Errorf("auth = %q, want Bearer runtime.jwt.value", auth)
	}
	if got, _ := body["activeCount"].(float64); got != 3 {
		t.Errorf("body.activeCount = %v, want 3", body["activeCount"])
	}
	if got, _ := body["maxSessions"].(float64); got != 8 {
		t.Errorf("body.maxSessions = %v, want 8", body["maxSessions"])
	}
}

func TestHeartbeatService_ReportsExplicitEmptyAdmissionAfterFinalDisable(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")

	var (
		mu       sync.Mutex
		requests []map[string]any
		report   = ProjectAdmissionReport{
			Mode:              ProjectAdmissionModeEnumerated,
			EnabledProjectIDs: []string{"proj-last"},
			Entries: []ProjectAllowlistEntry{{
				ID: "proj-last", Repository: "https://example.test/last.git",
			}},
		}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode heartbeat: %v", err)
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, body)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
	}))
	t.Cleanup(srv.Close)

	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID: "wkr_empty_admission", Hostname: "h", OrchestratorURL: srv.URL,
		RuntimeJWT: "runtime.jwt.value", IntervalSeconds: 3600,
		GetActiveCount: func() int { return 0 },
		GetMaxCount:    func() int { return 1 },
		GetStatus:      func() RegistrationStatus { return RegistrationIdle },
		GetProjectAdmission: func() ProjectAdmissionReport {
			mu.Lock()
			defer mu.Unlock()
			return ProjectAdmissionReport{
				Mode:              report.Mode,
				EnabledProjectIDs: append([]string(nil), report.EnabledProjectIDs...),
				Entries:           append([]ProjectAllowlistEntry(nil), report.Entries...),
			}
		},
	})
	if err := hs.StartSynchronized(context.Background()); err != nil {
		t.Fatalf("initial heartbeat: %v", err)
	}
	t.Cleanup(hs.Stop)

	mu.Lock()
	report.EnabledProjectIDs = []string{}
	mu.Unlock()
	if err := hs.SendNow(context.Background()); err != nil {
		t.Fatalf("final-disable heartbeat: %v", err)
	}
	if err := hs.SendNow(context.Background()); err != nil {
		t.Fatalf("unchanged heartbeat: %v", err)
	}

	mu.Lock()
	if len(requests) != 3 {
		mu.Unlock()
		t.Fatalf("heartbeats = %d, want 3", len(requests))
	}
	first, disabled, unchanged := requests[0], requests[1], requests[2]
	mu.Unlock()

	if got, ok := first["enabledProjectIds"].([]any); !ok || len(got) != 1 || got[0] != "proj-last" {
		t.Fatalf("initial enabledProjectIds = %#v, want [proj-last]", first["enabledProjectIds"])
	}
	if first["allowlistHash"] == disabled["allowlistHash"] {
		t.Fatal("final disable did not change the folded admission hash")
	}
	ids, present := disabled["enabledProjectIds"]
	if !present {
		t.Fatal("final-disable heartbeat omitted enabledProjectIds; want explicit []")
	}
	if got, ok := ids.([]any); !ok || len(got) != 0 {
		t.Fatalf("final-disable enabledProjectIds = %#v, want []", ids)
	}
	if _, present := unchanged["enabledProjectIds"]; present {
		t.Fatalf("unchanged heartbeat re-sent enabledProjectIds: %#v", unchanged["enabledProjectIds"])
	}
	if _, present := unchanged["allowlist"]; present {
		t.Fatalf("unchanged heartbeat re-sent repository entries: %#v", unchanged["allowlist"])
	}
}

// TestHeartbeatService_ReregisterOn401 covers the runtime-token refresh
// path: when the server returns 401 (token expired), the service invokes
// OnReregister, swaps in the fresh credentials, and retries the heartbeat
// without losing the tick.
func TestHeartbeatService_ReregisterOn401(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")

	var (
		callsBefore atomic.Int32
		callsAfter  atomic.Int32
		reregister  atomic.Int32
		seenAuths   atomic.Value // last auth header
		seenPaths   atomic.Value
	)
	seenAuths.Store("")
	seenPaths.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuths.Store(r.Header.Get("Authorization"))
		seenPaths.Store(r.URL.Path)
		// First worker id sees a 401 (simulating expired runtime JWT).
		// After re-register the worker id changes; that path returns 200.
		if strings.Contains(r.URL.Path, "/wkr_old/") {
			callsBefore.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"Runtime token expired"}`))
			return
		}
		callsAfter.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
	}))
	t.Cleanup(srv.Close)

	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID:        "wkr_old",
		Hostname:        "h",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "expired.jwt",
		IntervalSeconds: 60, // long — we only want the immediate first send
		GetActiveCount:  func() int { return 0 },
		GetMaxCount:     func() int { return 4 },
		GetStatus:       func() RegistrationStatus { return RegistrationIdle },
		OnReregister: func(_ context.Context, _ string) (string, string, error) {
			reregister.Add(1)
			return "wkr_new", "fresh.jwt", nil
		},
	})
	hs.Start()
	t.Cleanup(hs.Stop)

	deadline := time.Now().Add(testlimit.Hang)
	for time.Now().Before(deadline) && callsAfter.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if got := callsBefore.Load(); got != 1 {
		t.Errorf("expected exactly 1 stale-credential call, got %d", got)
	}
	if got := reregister.Load(); got != 1 {
		t.Errorf("expected exactly 1 OnReregister call, got %d", got)
	}
	if got := callsAfter.Load(); got != 1 {
		t.Errorf("expected exactly 1 fresh-credential retry, got %d", got)
	}
	if got, _ := seenAuths.Load().(string); got != "Bearer fresh.jwt" {
		t.Errorf("final Authorization = %q, want Bearer fresh.jwt", got)
	}
	if got, _ := seenPaths.Load().(string); got != "/api/workers/wkr_new/heartbeat" {
		t.Errorf("final path = %q, want /api/workers/wkr_new/heartbeat", got)
	}
	gotID, gotJWT := hs.CurrentCredentials()
	if gotID != "wkr_new" || gotJWT != "fresh.jwt" {
		t.Errorf("CurrentCredentials = (%q, %q), want (wkr_new, fresh.jwt)", gotID, gotJWT)
	}
}

// TestHeartbeatService_ReregisterOn404 covers the case where the worker
// itself is no longer recognised: the platform returns 404 and the
// daemon must re-register. Same recovery path as 401.
func TestHeartbeatService_ReregisterOn404(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")

	var (
		gotFresh atomic.Bool
		regs     atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/wkr_gone/") {
			http.Error(w, `{"error":"Worker not found"}`, http.StatusNotFound)
			return
		}
		gotFresh.Store(true)
		_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
	}))
	t.Cleanup(srv.Close)

	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID:        "wkr_gone",
		Hostname:        "h",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "stale.jwt",
		IntervalSeconds: 60,
		GetActiveCount:  func() int { return 0 },
		GetMaxCount:     func() int { return 4 },
		GetStatus:       func() RegistrationStatus { return RegistrationIdle },
		OnReregister: func(_ context.Context, _ string) (string, string, error) {
			regs.Add(1)
			return "wkr_back", "back.jwt", nil
		},
	})
	hs.Start()
	t.Cleanup(hs.Stop)

	deadline := time.Now().Add(testlimit.Hang)
	for time.Now().Before(deadline) && !gotFresh.Load() {
		time.Sleep(20 * time.Millisecond)
	}
	if !gotFresh.Load() {
		t.Fatal("expected post-reregister heartbeat to succeed")
	}
	if regs.Load() != 1 {
		t.Errorf("OnReregister calls = %d, want 1", regs.Load())
	}
}

// TestHeartbeatService_ReregisterFailure_NoCredSwap verifies that when the
// re-register itself fails, the service does NOT clobber its current
// credentials — the next tick will retry the same stale credentials and
// loop into the same recovery branch. This mirrors the bash sidecar's
// behaviour and avoids dropping into an unrecoverable state.
func TestHeartbeatService_ReregisterFailure_NoCredSwap(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	var warns atomic.Int32
	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID:        "wkr_x",
		Hostname:        "h",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "old",
		IntervalSeconds: 60,
		GetActiveCount:  func() int { return 0 },
		GetMaxCount:     func() int { return 4 },
		GetStatus:       func() RegistrationStatus { return RegistrationIdle },
		LogWarn:         func(string, ...any) { warns.Add(1) },
		OnReregister: func(_ context.Context, _ string) (string, string, error) {
			return "", "", &reregisterErr{}
		},
	})
	hs.Start()
	t.Cleanup(hs.Stop)

	testlimit.Wait(t, "the warning about the failed re-register", func() bool { return warns.Load() >= 2 })
	gotID, gotJWT := hs.CurrentCredentials()
	if gotID != "wkr_x" || gotJWT != "old" {
		t.Errorf("credentials clobbered after failed re-register: (%q, %q)", gotID, gotJWT)
	}
}

type reregisterErr struct{}

func (*reregisterErr) Error() string { return "no platform" }

// TestHeartbeatService_AllowlistHashOnly_OnUnchangedBeats verifies the
// Phase 1d optimisation: first beat carries the full Allowlist payload;
// subsequent beats with an unchanged hash include only AllowlistHash;
// the full payload reappears when the allowlist mutates.
func TestHeartbeatService_AllowlistHashOnly_OnUnchangedBeats(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		payloads []HeartbeatPayload
		current  = []ProjectAllowlistEntry{{ID: "alpha", Repository: "github.com/x/alpha"}}
	)

	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID: "w1", Hostname: "h", IntervalSeconds: 1,
		GetActiveCount: func() int { return 0 },
		GetMaxCount:    func() int { return 1 },
		GetStatus:      func() RegistrationStatus { return RegistrationIdle },
		GetAllowlist: func() []ProjectAllowlistEntry {
			mu.Lock()
			defer mu.Unlock()
			out := make([]ProjectAllowlistEntry, len(current))
			copy(out, current)
			return out
		},
		OnHeartbeat: func(p HeartbeatPayload) {
			mu.Lock()
			payloads = append(payloads, p)
			mu.Unlock()
		},
	})

	hs.sendOne(context.Background())
	hs.sendOne(context.Background())
	hs.sendOne(context.Background())

	mu.Lock()
	if len(payloads) != 3 {
		mu.Unlock()
		t.Fatalf("got %d payloads, want 3", len(payloads))
	}
	p0, p1, p2 := payloads[0], payloads[1], payloads[2]
	mu.Unlock()

	if p0.AllowlistHash == "" {
		t.Error("first beat: AllowlistHash empty")
	}
	if len(p0.Allowlist) != 1 || p0.Allowlist[0].ID != "alpha" {
		t.Errorf("first beat: Allowlist = %v, want [{alpha, ...}]", p0.Allowlist)
	}
	if p1.AllowlistHash != p0.AllowlistHash {
		t.Errorf("second beat hash %q != first %q", p1.AllowlistHash, p0.AllowlistHash)
	}
	if p1.Allowlist != nil {
		t.Errorf("second beat: Allowlist should be nil (hash unchanged), got %v", p1.Allowlist)
	}
	if p2.Allowlist != nil {
		t.Errorf("third beat: Allowlist should be nil (hash unchanged), got %v", p2.Allowlist)
	}

	// Mutate; next beat re-includes full payload.
	mu.Lock()
	current = []ProjectAllowlistEntry{
		{ID: "alpha", Repository: "github.com/x/alpha"},
		{ID: "beta", Repository: "github.com/x/beta"},
	}
	mu.Unlock()
	hs.sendOne(context.Background())

	mu.Lock()
	p3 := payloads[3]
	mu.Unlock()
	if p3.AllowlistHash == p0.AllowlistHash {
		t.Error("fourth beat: hash should differ after mutation")
	}
	if len(p3.Allowlist) != 2 {
		t.Errorf("fourth beat: Allowlist len = %d, want 2", len(p3.Allowlist))
	}
}

// TestHeartbeatService_AllowlistOmittedWhenUnconfigured verifies that a
// daemon with no GetAllowlist callback emits payloads with empty
// AllowlistHash and nil Allowlist (pre-Phase-1d wire shape preserved).
func TestHeartbeatService_AllowlistOmittedWhenUnconfigured(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		captured HeartbeatPayload
	)
	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID: "w1", Hostname: "h", IntervalSeconds: 1,
		GetActiveCount: func() int { return 0 },
		GetMaxCount:    func() int { return 1 },
		GetStatus:      func() RegistrationStatus { return RegistrationIdle },
		OnHeartbeat: func(p HeartbeatPayload) {
			mu.Lock()
			captured = p
			mu.Unlock()
		},
	})
	hs.sendOne(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if captured.AllowlistHash != "" {
		t.Errorf("AllowlistHash = %q, want empty", captured.AllowlistHash)
	}
	if captured.Allowlist != nil {
		t.Errorf("Allowlist = %v, want nil", captured.Allowlist)
	}
}

// TestHeartbeatService_LoadRoundTrips confirms the item-8 per-beat load sample
// is wired end-to-end: when GetLoad reports ok, the outbound body carries a
// nested load:{cpu,memory} object with the exact key names the platform
// heartbeat route parses (heartbeat/route.ts:127-138 → last_cpu_pct/last_mem_pct).
func TestHeartbeatService_LoadRoundTrips(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")

	var (
		mu  sync.Mutex
		raw map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		buf, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(buf, &raw)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
	}))
	t.Cleanup(srv.Close)

	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID:        "wkr_load",
		Hostname:        "h",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "runtime.jwt.value",
		IntervalSeconds: 60,
		GetActiveCount:  func() int { return 1 },
		GetMaxCount:     func() int { return 4 },
		GetStatus:       func() RegistrationStatus { return RegistrationIdle },
		GetLoad: func() (float64, float64, bool) {
			return 37.5, 62.0, true
		},
	})
	hs.sendOne(context.Background())

	mu.Lock()
	defer mu.Unlock()
	load, ok := raw["load"].(map[string]any)
	if !ok {
		t.Fatalf("body.load missing or not an object: %v", raw["load"])
	}
	if got, _ := load["cpu"].(float64); got != 37.5 {
		t.Errorf("load.cpu = %v, want 37.5", load["cpu"])
	}
	if got, _ := load["memory"].(float64); got != 62.0 {
		t.Errorf("load.memory = %v, want 62.0", load["memory"])
	}
}

// TestHeartbeatService_LoadOmittedWhenSamplerMisses confirms the load key is
// omitted entirely (omitempty on the *heartbeatLoadFields pointer) when GetLoad
// reports ok=false or is nil — so an absent sample is distinguishable from a
// genuine {cpu:0,memory:0} and an old platform simply ignores the missing key.
func TestHeartbeatService_LoadOmittedWhenSamplerMisses(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")

	cases := []struct {
		name    string
		getLoad func() (float64, float64, bool)
	}{
		{"nil sampler", nil},
		{"sampler miss (ok=false)", func() (float64, float64, bool) { return 12, 34, false }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu  sync.Mutex
				raw map[string]any
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				buf, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(buf, &raw)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
			}))
			t.Cleanup(srv.Close)

			hs := NewHeartbeatService(HeartbeatOptions{
				WorkerID:        "wkr_noload",
				Hostname:        "h",
				OrchestratorURL: srv.URL,
				RuntimeJWT:      "runtime.jwt.value",
				IntervalSeconds: 60,
				GetActiveCount:  func() int { return 0 },
				GetMaxCount:     func() int { return 1 },
				GetStatus:       func() RegistrationStatus { return RegistrationIdle },
				GetLoad:         tc.getLoad,
			})
			hs.sendOne(context.Background())

			mu.Lock()
			defer mu.Unlock()
			if _, present := raw["load"]; present {
				t.Errorf("expected load key absent, got %v", raw["load"])
			}
		})
	}
}

// TestHeartbeatService_ActiveSessionCountsRoundTrips confirms the coherent
// occupancy snapshot is wired end-to-end as distinct activeCount and
// activeInteractiveCount values.
func TestHeartbeatService_ActiveSessionCountsRoundTrips(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")

	var (
		mu  sync.Mutex
		raw map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		buf, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(buf, &raw)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
	}))
	t.Cleanup(srv.Close)

	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID:               "wkr_interactive",
		Hostname:               "h",
		OrchestratorURL:        srv.URL,
		RuntimeJWT:             "runtime.jwt.value",
		IntervalSeconds:        60,
		GetActiveSessionCounts: func() (int, int) { return 3, 2 },
		GetActiveCount:         func() int { return 99 },
		GetMaxCount:            func() int { return 4 },
		GetStatus:              func() RegistrationStatus { return RegistrationIdle },
	})
	hs.sendOne(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if got, _ := raw["activeCount"].(float64); got != 3 {
		t.Errorf("body.activeCount = %v, want 3", raw["activeCount"])
	}
	got, present := raw["activeInteractiveCount"]
	if !present {
		t.Fatalf("body.activeInteractiveCount missing, want 2")
	}
	if v, _ := got.(float64); v != 2 {
		t.Errorf("body.activeInteractiveCount = %v, want 2", got)
	}
}

func TestHeartbeatService_LegacyActiveInteractiveCountRoundTrips(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")

	for _, tc := range []struct {
		name        string
		active      int
		interactive int
	}{
		{name: "nonzero", active: 3, interactive: 2},
		{name: "classified zero", active: 0, interactive: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu  sync.Mutex
				raw map[string]any
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				buf, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(buf, &raw)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
			}))
			t.Cleanup(srv.Close)

			hs := NewHeartbeatService(HeartbeatOptions{
				WorkerID:                  "wkr_legacy_interactive",
				Hostname:                  "h",
				OrchestratorURL:           srv.URL,
				RuntimeJWT:                "runtime.jwt.value",
				IntervalSeconds:           60,
				GetActiveCount:            func() int { return tc.active },
				GetActiveInteractiveCount: func() int { return tc.interactive },
				GetMaxCount:               func() int { return 4 },
				GetStatus:                 func() RegistrationStatus { return RegistrationIdle },
			})
			hs.sendOne(context.Background())

			mu.Lock()
			defer mu.Unlock()
			if got, _ := raw["activeCount"].(float64); got != float64(tc.active) {
				t.Errorf("body.activeCount = %v, want %d", raw["activeCount"], tc.active)
			}
			got, present := raw["activeInteractiveCount"]
			if !present {
				t.Fatal("body.activeInteractiveCount missing for legacy callback")
			}
			if got != float64(tc.interactive) {
				t.Errorf("body.activeInteractiveCount = %v, want %d", got, tc.interactive)
			}
		})
	}
}

func TestHeartbeatService_LegacyActiveInteractiveCountOmitsImpossibleTornSample(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")

	var (
		stateMu        sync.Mutex
		activeNow      int
		interactiveNow int
	)
	activeSampled := make(chan struct{})
	releaseInteractiveSample := make(chan struct{})

	var (
		bodyMu sync.Mutex
		raw    map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyMu.Lock()
		buf, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(buf, &raw)
		bodyMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
	}))
	t.Cleanup(srv.Close)

	var (
		warningMu     sync.Mutex
		warningFormat string
		warningArgs   []any
	)
	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID:        "wkr_legacy_torn",
		Hostname:        "h",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "runtime.jwt.value",
		IntervalSeconds: 60,
		GetActiveCount: func() int {
			stateMu.Lock()
			active := activeNow
			stateMu.Unlock()
			close(activeSampled)
			return active
		},
		GetActiveInteractiveCount: func() int {
			<-releaseInteractiveSample
			stateMu.Lock()
			defer stateMu.Unlock()
			return interactiveNow
		},
		GetMaxCount: func() int { return 4 },
		GetStatus:   func() RegistrationStatus { return RegistrationIdle },
		LogWarn: func(format string, args ...any) {
			warningMu.Lock()
			warningFormat = format
			warningArgs = append([]any(nil), args...)
			warningMu.Unlock()
		},
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		hs.sendOne(context.Background())
	}()

	// The legacy active callback observed (0,0). Advance the coherent state to
	// (1,1) before releasing the separately sampled interactive callback. The
	// two valid instants therefore tear into the impossible legacy pair (0,1).
	<-activeSampled
	stateMu.Lock()
	activeNow = 1
	interactiveNow = 1
	stateMu.Unlock()
	close(releaseInteractiveSample)

	select {
	case <-done:
	case <-time.After(testlimit.Hang):
		t.Fatal("heartbeat did not complete after releasing legacy sample barrier")
	}

	payload := hs.LastPayload()
	if payload.ActiveSessions != 0 {
		t.Fatalf("payload.ActiveSessions = %d, want sampled legacy value 0", payload.ActiveSessions)
	}
	if payload.ActiveInteractiveSessions != nil {
		t.Fatalf("payload.ActiveInteractiveSessions = %d, want nil for impossible legacy pair", *payload.ActiveInteractiveSessions)
	}

	bodyMu.Lock()
	if got := raw["activeCount"]; got != float64(0) {
		bodyMu.Unlock()
		t.Fatalf("body.activeCount = %v, want 0", got)
	}
	if got, present := raw["activeInteractiveCount"]; present {
		bodyMu.Unlock()
		t.Fatalf("body.activeInteractiveCount = %v, want key omitted for impossible legacy pair", got)
	}
	bodyMu.Unlock()

	warningMu.Lock()
	defer warningMu.Unlock()
	if !strings.Contains(warningFormat, "invalid legacy occupancy sample") {
		t.Fatalf("warning format = %q, want invalid legacy occupancy sample", warningFormat)
	}
	if len(warningArgs) != 2 || warningArgs[0] != 0 || warningArgs[1] != 1 {
		t.Fatalf("warning args = %v, want [0 1]", warningArgs)
	}
}

// TestHeartbeatService_ActiveInteractiveCountOmittedWhenUnclassified confirms
// the `activeInteractiveCount` key is omitted entirely (pointer + omitempty)
// when both interactive-classification callbacks are nil. It asserts key
// ABSENCE, not `== 0`, so a genuine classified zero remains distinguishable.
func TestHeartbeatService_ActiveInteractiveCountOmittedWhenUnclassified(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")

	var (
		mu  sync.Mutex
		raw map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		buf, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(buf, &raw)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
	}))
	t.Cleanup(srv.Close)

	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID:        "wkr_nointeractive",
		Hostname:        "h",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "runtime.jwt.value",
		IntervalSeconds: 60,
		GetActiveCount:  func() int { return 1 },
		GetMaxCount:     func() int { return 4 },
		GetStatus:       func() RegistrationStatus { return RegistrationIdle },
		// Both interactive-classification callbacks deliberately nil.
	})
	hs.sendOne(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if _, present := raw["activeInteractiveCount"]; present {
		t.Errorf("expected activeInteractiveCount key absent, got %v", raw["activeInteractiveCount"])
	}
}

func TestHeartbeatService_ActiveSessionCountsTakePrecedence(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")

	var (
		mu  sync.Mutex
		raw map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		buf, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(buf, &raw)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
	}))
	t.Cleanup(srv.Close)

	var atomicCalls, legacyActiveCalls, legacyInteractiveCalls int32
	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID:        "wkr_atomic_occupancy",
		Hostname:        "h",
		OrchestratorURL: srv.URL,
		RuntimeJWT:      "runtime.jwt.value",
		IntervalSeconds: 60,
		GetActiveSessionCounts: func() (int, int) {
			atomic.AddInt32(&atomicCalls, 1)
			return 3, 0
		},
		GetActiveCount: func() int {
			atomic.AddInt32(&legacyActiveCalls, 1)
			return 99
		},
		GetActiveInteractiveCount: func() int {
			atomic.AddInt32(&legacyInteractiveCalls, 1)
			return 88
		},
		GetMaxCount: func() int { return 4 },
		GetStatus:   func() RegistrationStatus { return RegistrationIdle },
	})
	hs.sendOne(context.Background())

	if got := atomic.LoadInt32(&atomicCalls); got != 1 {
		t.Fatalf("GetActiveSessionCounts calls = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&legacyActiveCalls); got != 0 {
		t.Fatalf("GetActiveCount calls = %d, want 0 when coherent callback is configured", got)
	}
	if got := atomic.LoadInt32(&legacyInteractiveCalls); got != 0 {
		t.Fatalf("GetActiveInteractiveCount calls = %d, want 0 when coherent callback is configured", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := raw["activeCount"]; got != float64(3) {
		t.Errorf("body.activeCount = %v, want 3", got)
	}
	got, present := raw["activeInteractiveCount"]
	if !present {
		t.Fatal("body.activeInteractiveCount missing for classified zero occupancy")
	}
	if got != float64(0) {
		t.Errorf("body.activeInteractiveCount = %v, want 0", got)
	}
}

func TestHeartbeatService_ActiveSessionCountsCoherentUnderConcurrentLifecycle(t *testing.T) {
	spawner := NewWorkerSpawner(SpawnerOptions{})
	started := make(chan struct{})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		close(started)
		phase := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			spawner.mu.Lock()
			clear(spawner.sessions)
			switch phase {
			case 1:
				spawner.sessions["headless"] = &spawnedSession{
					spec: SessionSpec{SessionID: "headless"},
				}
			case 2:
				spawner.sessions["interview"] = &spawnedSession{
					spec: SessionSpec{SessionID: "interview", Mode: interview.InterviewRunMode},
				}
			case 3:
				spawner.sessions["interactive"] = &spawnedSession{
					spec: SessionSpec{SessionID: "interactive", Mode: interactiveRunMode},
				}
			case 4:
				spawner.sessions["interactive"] = &spawnedSession{
					spec: SessionSpec{SessionID: "interactive", Mode: interactiveRunMode},
				}
				spawner.sessions["interview"] = &spawnedSession{
					spec: SessionSpec{SessionID: "interview", Mode: interview.InterviewRunMode},
				}
				spawner.sessions["unknown"] = &spawnedSession{
					spec: SessionSpec{SessionID: "unknown", Mode: "interactive-preview"},
				}
			}
			phase = (phase + 1) % 5
			spawner.mu.Unlock()
		}
	}()
	<-started
	defer func() {
		close(stop)
		wg.Wait()
	}()

	hs := NewHeartbeatService(HeartbeatOptions{
		WorkerID:               "wkr_concurrent_occupancy",
		Hostname:               "h",
		RuntimeJWT:             "stub.runtime.jwt",
		GetActiveSessionCounts: spawner.ActiveSessionCounts,
		// This fallback deliberately disagrees with the live spawner. If sendOne
		// stops using the coherent callback, classification disappears and the
		// assertions below fail.
		GetActiveCount: func() int { return 99 },
		GetMaxCount:    func() int { return 4 },
		GetStatus:      func() RegistrationStatus { return RegistrationIdle },
	})

	valid := map[[2]int]bool{
		{0, 0}: true,
		{1, 0}: true,
		{1, 1}: true,
		{3, 2}: true,
	}
	for range 10_000 {
		hs.sendOne(context.Background())
		payload := hs.LastPayload()
		if payload.ActiveInteractiveSessions == nil {
			t.Fatal("classified occupancy omitted activeInteractiveSessions")
		}
		activeInteractive := *payload.ActiveInteractiveSessions
		if activeInteractive > payload.ActiveSessions {
			t.Fatalf("heartbeat interactive occupancy exceeds total: active=%d interactive=%d",
				payload.ActiveSessions, activeInteractive)
		}
		if !valid[[2]int{payload.ActiveSessions, activeInteractive}] {
			t.Fatalf("torn heartbeat occupancy: active=%d interactive=%d",
				payload.ActiveSessions, activeInteractive)
		}
	}
}

func TestHeartbeatPayload_ActiveInteractiveSessionsJSONCompatibility(t *testing.T) {
	t.Run("unclassified omits introspection field", func(t *testing.T) {
		buf, err := json.Marshal(HeartbeatPayload{ActiveSessions: 2})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var raw map[string]any
		if err := json.Unmarshal(buf, &raw); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, present := raw["activeInteractiveSessions"]; present {
			t.Fatalf("activeInteractiveSessions unexpectedly present: %s", buf)
		}
	})

	t.Run("classified zero remains present", func(t *testing.T) {
		zero := 0
		buf, err := json.Marshal(HeartbeatPayload{
			ActiveSessions:            2,
			ActiveInteractiveSessions: &zero,
		})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var raw map[string]any
		if err := json.Unmarshal(buf, &raw); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		got, present := raw["activeInteractiveSessions"]
		if !present {
			t.Fatalf("activeInteractiveSessions missing: %s", buf)
		}
		if got != float64(0) {
			t.Fatalf("activeInteractiveSessions = %v, want 0", got)
		}
	})
}

// TestHeartbeatRequestBody_CarriesStatusOnTheWire asserts on the SERIALIZED
// request body, not on HeartbeatPayload. The daemon computes its lifecycle
// status every beat, but the struct that is actually marshalled is
// heartbeatRequestBody — a struct-level assertion on HeartbeatPayload would
// pass while the value never left the process, which is exactly how the
// status key came to be silently dropped.
//
// The server uses `status` to exclude a draining host from dispatch, and an
// absent key must stay distinguishable from an empty one: a daemon with
// nothing to report sends no key at all.
func TestHeartbeatRequestBody_CarriesStatusOnTheWire(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		status      RegistrationStatus
		wantPresent bool
		wantValue   string
	}{
		{name: "idle", status: RegistrationIdle, wantPresent: true, wantValue: "idle"},
		{name: "busy", status: RegistrationBusy, wantPresent: true, wantValue: "busy"},
		{name: "draining", status: RegistrationDraining, wantPresent: true, wantValue: "draining"},
		{name: "unreported status omits the key", status: "", wantPresent: false},
		{name: "whitespace-only status omits the key", status: "   ", wantPresent: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var (
				mu  sync.Mutex
				raw []byte
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				buf, _ := io.ReadAll(r.Body)
				mu.Lock()
				raw = buf
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
			}))
			t.Cleanup(srv.Close)

			hs := NewHeartbeatService(HeartbeatOptions{
				WorkerID:        "wkr_status",
				Hostname:        "h",
				OrchestratorURL: srv.URL,
				RuntimeJWT:      "runtime.jwt.value",
				IntervalSeconds: 1,
				GetActiveCount:  func() int { return 0 },
				GetMaxCount:     func() int { return 1 },
				GetStatus:       func() RegistrationStatus { return tt.status },
			})
			hs.sendOne(context.Background())

			mu.Lock()
			body := append([]byte(nil), raw...)
			mu.Unlock()
			if len(body) == 0 {
				t.Fatal("heartbeat endpoint received no body")
			}

			var decoded map[string]any
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Fatalf("unmarshal request body: %v (%s)", err, body)
			}
			got, present := decoded["status"]
			if present != tt.wantPresent {
				t.Fatalf("status key present = %v, want %v (body: %s)", present, tt.wantPresent, body)
			}
			if tt.wantPresent && got != tt.wantValue {
				t.Errorf("status = %v, want %q (body: %s)", got, tt.wantValue, body)
			}
		})
	}
}

// TestHeartbeatRequestBody_CarriesQuotaOnTheWire asserts on the SERIALIZED
// request body: the quota snapshot the daemon composes every beat must
// reach the wire under the quota key, and an unconfigured daemon must
// omit the key entirely.
func TestHeartbeatRequestBody_CarriesQuotaOnTheWire(t *testing.T) {
	t.Parallel()

	duration := 10080
	withQuota := []agent.UsageAccount{
		{
			ID:       "opaque-account-1",
			Provider: "codex",
			Plan:     "promax",
			LimitID:  "codex",
			Limits: agent.MakeUsageLimits("2026-10-06T12:00:00.000Z", []agent.UsageWindow{
				{ID: "primary", Kind: agent.UsageWindowWeekly, Label: "Weekly", UsedPercent: 1, WindowDurationMins: &duration},
			}),
		},
	}

	tests := []struct {
		name        string
		getQuota    func() []agent.UsageAccount
		wantPresent bool
	}{
		{name: "quota snapshot rides the beat", getQuota: func() []agent.UsageAccount { return withQuota }, wantPresent: true},
		{name: "nil callback omits the key", getQuota: nil, wantPresent: false},
		{name: "empty report omits the key", getQuota: func() []agent.UsageAccount { return nil }, wantPresent: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var (
				mu  sync.Mutex
				raw []byte
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				buf, _ := io.ReadAll(r.Body)
				mu.Lock()
				raw = buf
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
			}))
			t.Cleanup(srv.Close)

			hs := NewHeartbeatService(HeartbeatOptions{
				WorkerID:        "wkr_quota",
				Hostname:        "h",
				OrchestratorURL: srv.URL,
				RuntimeJWT:      "runtime.jwt.value",
				IntervalSeconds: 1,
				GetActiveCount:  func() int { return 0 },
				GetMaxCount:     func() int { return 1 },
				GetStatus:       func() RegistrationStatus { return RegistrationIdle },
				GetQuota:        tt.getQuota,
			})
			hs.sendOne(context.Background())

			mu.Lock()
			body := append([]byte(nil), raw...)
			mu.Unlock()
			if len(body) == 0 {
				t.Fatal("heartbeat endpoint received no body")
			}

			var decoded map[string]any
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Fatalf("unmarshal request body: %v (%s)", err, body)
			}
			got, present := decoded["quota"]
			if present != tt.wantPresent {
				t.Fatalf("quota key present = %v, want %v (body: %s)", present, tt.wantPresent, body)
			}
			if !tt.wantPresent {
				return
			}
			entries, ok := got.([]any)
			if !ok || len(entries) != 1 {
				t.Fatalf("quota = %v, want one account entry", got)
			}
			entry, _ := entries[0].(map[string]any)
			if entry["provider"] != "codex" || entry["plan"] != "promax" {
				t.Errorf("quota entry = %v, want the codex/promax snapshot", entry)
			}
			if _, hasEmail := entry["email"]; hasEmail {
				t.Errorf("quota entry carries an email address: %v", entry)
			}
		})
	}
}

// TestHeartbeatRequestBody_QuotaAuthCheckGolden pins the SERIALIZED quota
// array that reaches the wire. The quota-window fields stay as they were
// before authCheck existed; each probed account adds exactly harness, ok
// and checkedAt, with checkedAt the probe time rather than the beat time.
func TestHeartbeatRequestBody_QuotaAuthCheckGolden(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	later := base.Add(5 * time.Minute)
	good := func(at time.Time) agent.UsageLimits {
		return agent.MakeUsageLimits(agent.ISOTime(at), quotaTestWindows())
	}
	const window = `{"id":"primary","kind":"weekly","label":"Weekly","usedPercent":1,"windowDurationMins":10080}`

	tests := []struct {
		name     string
		getQuota func() []agent.UsageAccount
		want     string
	}{
		{
			name: "successful probe is ok at the probe time",
			getQuota: func() []agent.UsageAccount {
				q := &quotaState{}
				q.noteCodexProbe("opaque-account-1", "promax", good(base), base)
				return (&Daemon{quota: q}).QuotaSnapshot()
			},
			want: `[{"id":"opaque-account-1","provider":"codex","plan":"promax","limitId":"codex",` +
				`"limits":{"checkedAt":"2026-10-06T12:00:00Z","windows":[` + window + `]},` +
				`"authCheck":{"harness":"codex","ok":true,"checkedAt":"2026-10-06T12:00:00Z"}}]`,
		},
		{
			name: "failed probe keeps the windows and reports not ok",
			getQuota: func() []agent.UsageAccount {
				q := &quotaState{}
				q.noteClaudeProbe("opaque-account-2", good(base), base)
				q.noteClaudeProbe("opaque-account-2", quotaTestRefusedProbe(later), later)
				return (&Daemon{quota: q}).QuotaSnapshot()
			},
			want: `[{"id":"opaque-account-2","provider":"claude",` +
				`"limits":{"checkedAt":"2026-10-06T12:00:00Z","windows":[` + window + `]},` +
				`"authCheck":{"harness":"claude","ok":false,"checkedAt":"2026-10-06T12:05:00Z"}}]`,
		},
		{
			name: "no check attempted omits the authCheck key",
			getQuota: func() []agent.UsageAccount {
				return []agent.UsageAccount{{
					ID:       "opaque-account-2",
					Provider: "claude",
					Limits:   good(base),
				}}
			},
			want: `[{"id":"opaque-account-2","provider":"claude",` +
				`"limits":{"checkedAt":"2026-10-06T12:00:00Z","windows":[` + window + `]}}]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var (
				mu  sync.Mutex
				raw []byte
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				buf, _ := io.ReadAll(r.Body)
				mu.Lock()
				raw = buf
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
			}))
			t.Cleanup(srv.Close)

			hs := NewHeartbeatService(HeartbeatOptions{
				WorkerID:        "wkr_quota_auth",
				Hostname:        "h",
				OrchestratorURL: srv.URL,
				RuntimeJWT:      "runtime.jwt.value",
				IntervalSeconds: 1,
				GetActiveCount:  func() int { return 0 },
				GetMaxCount:     func() int { return 1 },
				GetStatus:       func() RegistrationStatus { return RegistrationIdle },
				GetQuota:        tt.getQuota,
			})
			hs.sendOne(context.Background())

			mu.Lock()
			body := append([]byte(nil), raw...)
			mu.Unlock()
			var decoded struct {
				Quota json.RawMessage `json:"quota"`
			}
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Fatalf("unmarshal request body: %v (%s)", err, body)
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, decoded.Quota); err != nil {
				t.Fatalf("compact quota %q: %v (body: %s)", decoded.Quota, err, body)
			}
			if got := compact.String(); got != tt.want {
				t.Fatalf("quota on the wire =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

// errManagedTrustTestCallback simulates an embedder refusing an observation.
var errManagedTrustTestCallback = errors.New("test callback refusal")

// Managed-update-trust transport: every test drives sendOneResult over local
// HTTP fixtures. The envelope wire is NEW (the adapter owns it); the digest
// is the lowercase SHA-256 of the exact policy bytes.
func managedTrustTestPolicy() (policy, digest string) {
	const doc = `{"version":1,"signers":[{"issuer":"https://example.invalid","subject":"test@example.invalid"}],"publicRootsPem":[]}`
	sum := sha256.Sum256([]byte(doc))
	return doc, hex.EncodeToString(sum[:])
}

func managedTrustConfigured() string {
	policy, digest := managedTrustTestPolicy()
	quoted, _ := json.Marshal(policy)
	return `{"state":"configured","policyJson":` + string(quoted) + `,"digest":"` + digest + `"}`
}

type managedTrustCapture struct {
	mu           sync.Mutex
	observations []ManagedUpdateTrustObservation
	warns        []string
}

func (c *managedTrustCapture) observe(obs ManagedUpdateTrustObservation) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.observations = append(c.observations, obs)
	return nil
}

func managedTrustTestOptions(srvURL string, mc *managedTrustCapture) HeartbeatOptions {
	return HeartbeatOptions{
		WorkerID: "trust-worker", Hostname: "trust-host",
		OrchestratorURL: srvURL, RuntimeJWT: "trust.jwt",
		HTTPClient:                            &http.Client{Timeout: 5 * time.Second},
		GetActiveCount:                        func() int { return 0 },
		GetMaxCount:                           func() int { return 1 },
		GetStatus:                             func() RegistrationStatus { return RegistrationIdle },
		ManagedUpdateTrustEnabled:             true,
		ManagedUpdateTrustResponseBudgetBytes: 1 << 20,
		OnManagedUpdateTrustObservation:       mc.observe,
		LogWarn:                               func(string, ...any) {},
	}
}

// AC-1: an enrolled beat sends the exact enrollment member and delivers the
// exact policy bytes/digest on both the normal path and the 401-refresh
// retry. Mutant: omit enrollment or skip retry delivery.
func TestHeartbeatManagedUpdateTrust_EnrolledBeatDeliversExactPolicy(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	configured := managedTrustConfigured()
	policy, digest := managedTrustTestPolicy()

	var (
		mu       sync.Mutex
		requests [][]byte
		phase    atomic.Int32
		seen401  atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, buf)
		mu.Unlock()
		if phase.Load() == 1 && !seen401.Load() {
			seen401.Store(true)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"Runtime token expired"}`))
			return
		}
		_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":` + configured + `}`))
	}))
	t.Cleanup(srv.Close)

	mc := &managedTrustCapture{}
	opts := managedTrustTestOptions(srv.URL, mc)
	opts.OnReregister = func(context.Context, string) (string, string, error) {
		return "trust-worker", "fresh.jwt", nil
	}
	hs := NewHeartbeatService(opts)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := hs.sendOneResult(ctx); err != nil {
		t.Fatalf("enrolled beat: %v", err)
	}
	phase.Store(1)
	if err := hs.sendOneResult(ctx); err != nil {
		t.Fatalf("enrolled beat after 401: %v", err)
	}

	mc.mu.Lock()
	defer mc.mu.Unlock()
	if len(mc.observations) != 2 {
		t.Fatalf("observations = %d, want 2 (normal + refresh retry)", len(mc.observations))
	}
	for i, obs := range mc.observations {
		if obs.Kind != ManagedUpdateTrustConfigured || string(obs.PolicyJSON) != policy || obs.Digest != digest {
			t.Fatalf("observation %d kind = %q, want exact configured bytes/digest", i, obs.Kind)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("requests = %d, want 3 (normal + 401 + retry)", len(requests))
	}
	for i, raw := range requests {
		var body map[string]json.RawMessage
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("request %d malformed: %v", i, err)
		}
		if got := string(body["managedUpdateTrust"]); got != `{"version":1,"enabled":true}` {
			t.Fatalf("request %d enrollment = %s, want exact member", i, got)
		}
	}
}

// AC-2: malformed envelopes, wrong digests, missing/unavailable members,
// oversized bodies, cross-origin finals, and terminal auth failures all
// refuse with no configured event while the beat stays live.
// Mutant: bypass any guard.
func TestHeartbeatManagedUpdateTrust_RefusesUntrustedProjections(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	valid := managedTrustConfigured()
	policy, digest := managedTrustTestPolicy()
	policyQuoted, _ := json.Marshal(policy)
	big, _ := json.Marshal(strings.Repeat("a", ManagedUpdatePolicyMaxBytes+1))

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":` + valid + `}`))
	}))
	t.Cleanup(target.Close)

	var (
		respBody atomic.Value
		mode     atomic.Int32 // 0: body verbatim; 1: redirect to target; 2: 401
	)
	respBody.Store(`{"acknowledged":true}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 1:
			http.Redirect(w, r, target.URL+"/api/workers/trust-worker/heartbeat", http.StatusTemporaryRedirect)
		case 2:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"Runtime token expired"}`))
		default:
			_, _ = w.Write([]byte(respBody.Load().(string)))
		}
	}))
	t.Cleanup(srv.Close)

	tests := []struct {
		name       string
		set        func()
		budget     int
		wantReason string
		wantErr    bool
	}{
		{"wrong digest", func() {
			respBody.Store(`{"acknowledged":true,"managedUpdateTrust":{"state":"configured","policyJson":` + string(policyQuoted) + `,"digest":"` + strings.Repeat("0", 64) + `"}}`)
		}, 0, "digest-mismatch", false},
		{"uppercase digest", func() {
			respBody.Store(`{"acknowledged":true,"managedUpdateTrust":{"state":"configured","policyJson":` + string(policyQuoted) + `,"digest":"` + strings.ToUpper(digest) + `"}}`)
		}, 0, "digest-mismatch", false},
		{"unavailable", func() {
			respBody.Store(`{"acknowledged":true,"managedUpdateTrust":{"state":"unavailable"}}`)
		}, 0, "unavailable", false},
		{"oversized policy", func() {
			respBody.Store(`{"acknowledged":true,"managedUpdateTrust":{"state":"configured","policyJson":` + string(big) + `,"digest":"` + strings.Repeat("0", 64) + `"}}`)
		}, 0, "oversized-policy", false},
		{"response overflow", func() {
			respBody.Store(`{"acknowledged":true,"managedUpdateTrust":` + valid + `}`)
		}, 16, "response-exceeds-budget", false},
		{"unparseable body", func() { respBody.Store(`{"acknowledged":`) }, 0, "unparseable-response", false},
		{"not acknowledged", func() {
			respBody.Store(`{"acknowledged":false,"managedUpdateTrust":` + valid + `}`)
		}, 0, "not-acknowledged", false},
		{"cross-origin final", func() { mode.Store(1) }, 0, "wrong-origin", false},
		{"terminal auth failure", func() { mode.Store(2) }, 0, "authentication-failed", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mode.Store(0)
			tt.set()
			mc := &managedTrustCapture{}
			opts := managedTrustTestOptions(srv.URL, mc)
			if tt.budget > 0 {
				opts.ManagedUpdateTrustResponseBudgetBytes = tt.budget
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err := NewHeartbeatService(opts).sendOneResult(ctx)
			if tt.wantErr && err == nil {
				t.Fatalf("expected beat error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("beat failed on rejected trust data: %v", err)
			}
			mc.mu.Lock()
			defer mc.mu.Unlock()
			if len(mc.observations) != 1 {
				t.Fatalf("observations = %d, want 1", len(mc.observations))
			}
			obs := mc.observations[0]
			if obs.Kind != ManagedUpdateTrustRefused || obs.Reason != tt.wantReason {
				t.Fatalf("observation = (%q, %q), want (refused, %q)", obs.Kind, obs.Reason, tt.wantReason)
			}
			if len(obs.PolicyJSON) != 0 || obs.Digest != "" {
				t.Fatalf("refusal carries policy bytes/digest")
			}
		})
	}
}

// AC-3: disabled hosts ignore projections (callback presence never enrolls)
// and unconfigured stays distinct. Mutant: remove the enable check.
func TestHeartbeatManagedUpdateTrust_DisabledIgnoresUnconfiguredDistinct(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	configured := managedTrustConfigured()

	var (
		mu       sync.Mutex
		requests [][]byte
		respBody atomic.Value
	)
	respBody.Store(`{"acknowledged":true,"managedUpdateTrust":` + configured + `}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, buf)
		mu.Unlock()
		_, _ = w.Write([]byte(respBody.Load().(string)))
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	offCap := &managedTrustCapture{}
	offOpts := managedTrustTestOptions(srv.URL, offCap)
	offOpts.ManagedUpdateTrustEnabled = false
	if err := NewHeartbeatService(offOpts).sendOneResult(ctx); err != nil {
		t.Fatalf("disabled beat: %v", err)
	}
	var disabledBody map[string]json.RawMessage
	if err := json.Unmarshal(requests[0], &disabledBody); err != nil {
		t.Fatalf("disabled request malformed: %v", err)
	}
	if _, enrolled := disabledBody["managedUpdateTrust"]; enrolled {
		t.Fatalf("disabled beat enrolled: %s", requests[0])
	}
	offCap.mu.Lock()
	offN := len(offCap.observations)
	offCap.mu.Unlock()
	if offN != 0 {
		t.Fatalf("disabled beat delivered %d observations", offN)
	}

	respBody.Store(`{"acknowledged":true,"managedUpdateTrust":{"state":"unconfigured"}}`)
	unCap := &managedTrustCapture{}
	if err := NewHeartbeatService(managedTrustTestOptions(srv.URL, unCap)).sendOneResult(ctx); err != nil {
		t.Fatalf("unconfigured beat: %v", err)
	}
	unCap.mu.Lock()
	defer unCap.mu.Unlock()
	if len(unCap.observations) != 1 || unCap.observations[0].Kind != ManagedUpdateTrustUnconfigured {
		t.Fatalf("want one unconfigured observation")
	}
	if len(unCap.observations[0].PolicyJSON) != 0 || unCap.observations[0].Digest != "" {
		t.Fatalf("unconfigured carries policy bytes/digest")
	}
}

// AC-3 duplicate half: a repeated valid digest delivers configured again for
// consumer recovery. Mutant: suppress duplicates.
func TestHeartbeatManagedUpdateTrust_RepeatedDigestDeliversAgain(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	configured := managedTrustConfigured()
	policy, digest := managedTrustTestPolicy()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":` + configured + `}`))
	}))
	t.Cleanup(srv.Close)
	mc := &managedTrustCapture{}
	hs := NewHeartbeatService(managedTrustTestOptions(srv.URL, mc))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		if err := hs.sendOneResult(ctx); err != nil {
			t.Fatalf("duplicate beat %d: %v", i, err)
		}
	}
	mc.mu.Lock()
	defer mc.mu.Unlock()
	if len(mc.observations) != 2 {
		t.Fatalf("duplicate digest observations = %d, want 2", len(mc.observations))
	}
	for i, o := range mc.observations {
		if o.Kind != ManagedUpdateTrustConfigured || string(o.PolicyJSON) != policy || o.Digest != digest {
			t.Fatalf("duplicate observation %d mismatch", i)
		}
	}
}

// AC-4: a failing observation callback never interrupts host-status or
// mutation delivery, and the next valid heartbeat recovers.
// Mutant: return early on callback error.
func TestHeartbeatManagedUpdateTrust_CallbackErrorPreservesDelivery(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	configured := managedTrustConfigured()
	policy, digest := managedTrustTestPolicy()

	var (
		mu       sync.Mutex
		requests [][]byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, buf)
		n := len(requests)
		mu.Unlock()
		if n == 1 {
			_, _ = w.Write([]byte(`{"acknowledged":true,"hostStatus":{"status":"pool_deleted"},` +
				`"pendingMutations":[{"id":"m1","op":"pool.deleted","params":{},"requestedAt":"2026-01-01T00:00:00Z","requestedBy":"test"}],` +
				`"managedUpdateTrust":` + configured + `}`))
			return
		}
		_, _ = w.Write([]byte(`{"acknowledged":true,"hostStatus":{"status":"ok"},"managedUpdateTrust":` + configured + `}`))
	}))
	t.Cleanup(srv.Close)

	mc := &managedTrustCapture{}
	var calls atomic.Int32
	var statuses atomic.Value
	statuses.Store([]string{})
	var gotMutations atomic.Int64
	opts := managedTrustTestOptions(srv.URL, mc)
	opts.OnManagedUpdateTrustObservation = func(obs ManagedUpdateTrustObservation) error {
		_ = mc.observe(obs)
		if calls.Add(1) == 1 {
			return errManagedTrustTestCallback
		}
		return nil
	}
	opts.OnHostStatus = func(detail HostStatusDetail) {
		statuses.Store(append(statuses.Load().([]string), detail.Status))
	}
	opts.OnPendingMutations = func(_ context.Context, muts []PendingMutation) ([]string, []HeartbeatMutationFailure) {
		gotMutations.Store(int64(len(muts)))
		return []string{"m1"}, nil
	}
	opts.LogWarn = func(msg string, _ ...any) {
		mc.mu.Lock()
		defer mc.mu.Unlock()
		mc.warns = append(mc.warns, msg)
	}
	hs := NewHeartbeatService(opts)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := hs.sendOneResult(ctx); err != nil {
		t.Fatalf("beat with failing callback: %v", err)
	}
	if err := hs.sendOneResult(ctx); err != nil {
		t.Fatalf("recovery beat: %v", err)
	}

	if got := statuses.Load().([]string); len(got) != 2 || got[0] != "pool_deleted" || got[1] != "ok" {
		t.Fatalf("host statuses = %v, want [pool_deleted ok]", got)
	}
	if gotMutations.Load() != 1 {
		t.Fatalf("pending mutations delivered = %d, want 1", gotMutations.Load())
	}
	mc.mu.Lock()
	defer mc.mu.Unlock()
	if len(mc.observations) != 2 {
		t.Fatalf("observations = %d, want 2", len(mc.observations))
	}
	for i, o := range mc.observations {
		if o.Kind != ManagedUpdateTrustConfigured || string(o.PolicyJSON) != policy || o.Digest != digest {
			t.Fatalf("observation %d mismatch", i)
		}
	}
	warned := false
	for _, w := range mc.warns {
		warned = warned || strings.Contains(w, "observation callback failed")
	}
	if !warned {
		t.Fatalf("callback error was not logged: %q", mc.warns)
	}
	mu.Lock()
	defer mu.Unlock()
	var second map[string]json.RawMessage
	if err := json.Unmarshal(requests[1], &second); err != nil {
		t.Fatalf("second request malformed: %v", err)
	}
	if got := string(second["appliedMutations"]); got != `["m1"]` {
		t.Fatalf("appliedMutations = %s, want [\"m1\"]", got)
	}
}

// Invalid-enabled enrollment is refused: enabled with a missing callback,
// non-positive budget, or without an explicit deadline-bound client sends no
// enrollment member and delivers zero observations.
func TestHeartbeatManagedUpdateTrust_InvalidEnabledRefusesEnrollment(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	t.Run("nil callback", func(t *testing.T) {
		var raw atomic.Value
		raw.Store([]byte(`{}`))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			buf, _ := io.ReadAll(r.Body)
			raw.Store(buf)
			_, _ = w.Write([]byte(`{"acknowledged":true}`))
		}))
		t.Cleanup(srv.Close)
		opts := managedTrustTestOptions(srv.URL, &managedTrustCapture{})
		opts.OnManagedUpdateTrustObservation = nil
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if err := NewHeartbeatService(opts).sendOneResult(ctx); err != nil {
			t.Fatalf("invalid-enabled beat: %v", err)
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(raw.Load().([]byte), &body); err != nil {
			t.Fatalf("request malformed: %v", err)
		}
		if _, enrolled := body["managedUpdateTrust"]; enrolled {
			t.Fatalf("nil-callback beat enrolled: %s", raw.Load().([]byte))
		}
	})
	for _, tt := range []struct {
		name   string
		mutate func(*HeartbeatOptions)
	}{
		{"zero budget", func(o *HeartbeatOptions) { o.ManagedUpdateTrustResponseBudgetBytes = 0 }},
		{"negative budget", func(o *HeartbeatOptions) { o.ManagedUpdateTrustResponseBudgetBytes = -1 }},
		{"nil client", func(o *HeartbeatOptions) { o.HTTPClient = nil }},
		{"deadline-less client", func(o *HeartbeatOptions) { o.HTTPClient = &http.Client{} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var raw atomic.Value
			raw.Store([]byte(`{}`))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				buf, _ := io.ReadAll(r.Body)
				raw.Store(buf)
				_, _ = w.Write([]byte(`{"acknowledged":true}`))
			}))
			t.Cleanup(srv.Close)
			mc := &managedTrustCapture{}
			opts := managedTrustTestOptions(srv.URL, mc)
			tt.mutate(&opts)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := NewHeartbeatService(opts).sendOneResult(ctx); err != nil {
				t.Fatalf("invalid-enabled beat: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(raw.Load().([]byte), &body); err != nil {
				t.Fatalf("request malformed: %v", err)
			}
			if _, enrolled := body["managedUpdateTrust"]; enrolled {
				t.Fatalf("%s beat enrolled: %s", tt.name, raw.Load().([]byte))
			}
			mc.mu.Lock()
			defer mc.mu.Unlock()
			if len(mc.observations) != 0 {
				t.Fatalf("%s delivered %d observations, want 0", tt.name, len(mc.observations))
			}
		})
	}
}

// Mixed-shape envelopes are refused: configured needs exactly
// state/policyJson/digest, unconfigured and unavailable carry no extra
// members. A producer-added field must never become configured or no-opinion.
func TestHeartbeatManagedUpdateTrust_RefusesMixedShapes(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	policy, digest := managedTrustTestPolicy()
	policyQuoted, _ := json.Marshal(policy)
	validDigest := `"` + digest + `"`
	tests := []struct {
		name string
		body string
	}{
		{"configured extra", `{"state":"configured","policyJson":` + string(policyQuoted) + `,"digest":` + validDigest + `,"extra":1}`},
		{"configured missing digest", `{"state":"configured","policyJson":` + string(policyQuoted) + `}`},
		{"configured missing policy", `{"state":"configured","digest":` + validDigest + `}`},
		{"unconfigured extra", `{"state":"unconfigured","extra":1}`},
		{"unavailable extra", `{"state":"unavailable","extra":1}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":` + tt.body + `}`))
			}))
			t.Cleanup(srv.Close)
			mc := &managedTrustCapture{}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := NewHeartbeatService(managedTrustTestOptions(srv.URL, mc)).sendOneResult(ctx); err != nil {
				t.Fatalf("beat failed on mixed shape: %v", err)
			}
			mc.mu.Lock()
			defer mc.mu.Unlock()
			if len(mc.observations) != 1 {
				t.Fatalf("observations = %d, want 1", len(mc.observations))
			}
			obs := mc.observations[0]
			if obs.Kind != ManagedUpdateTrustRefused || obs.Reason != "mixed-shape" {
				t.Fatalf("observation = (%q, %q), want (refused, mixed-shape)", obs.Kind, obs.Reason)
			}
			if len(obs.PolicyJSON) != 0 || obs.Digest != "" {
				t.Fatalf("refusal carries policy bytes/digest")
			}
		})
	}
}

// The legacy typed consumer never sees the new state envelope: a
// configured envelope reaches only the observation callback, while the old
// shape reaches only the legacy callback.
func TestHeartbeatManagedUpdateTrust_LegacyFenceKeepsNewEnvelope(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	configured := managedTrustConfigured()
	legacyShape := `{"digest":"abc","signers":[],"trustRoot":"eA=="}`
	for _, tt := range []struct {
		name       string
		body       string
		wantObs    ManagedUpdateTrustObservationKind
		wantReason string
		wantLegacy int32
	}{
		{"new envelope", configured, ManagedUpdateTrustConfigured, "", 0},
		{"old shape", legacyShape, ManagedUpdateTrustUnconfigured, "", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":` + tt.body + `}`))
			}))
			t.Cleanup(srv.Close)
			mc := &managedTrustCapture{}
			var legacyCalls atomic.Int32
			opts := managedTrustTestOptions(srv.URL, mc)
			opts.OnManagedUpdateTrust = func(*ManagedUpdateTrustProjection) { legacyCalls.Add(1) }
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := NewHeartbeatService(opts).sendOneResult(ctx); err != nil {
				t.Fatalf("beat: %v", err)
			}
			mc.mu.Lock()
			defer mc.mu.Unlock()
			if len(mc.observations) != 1 {
				t.Fatalf("observations = %d, want 1", len(mc.observations))
			}
			obs := mc.observations[0]
			if obs.Kind != tt.wantObs || obs.Reason != tt.wantReason {
				t.Fatalf("observation = (%q, %q), want (%q, %q)", obs.Kind, obs.Reason, tt.wantObs, tt.wantReason)
			}
			if got := legacyCalls.Load(); got != tt.wantLegacy {
				t.Fatalf("legacy calls = %d, want %d", got, tt.wantLegacy)
			}
		})
	}
}

// Refusals on the 401-refresh retry refuse trust without failing the beat,
// just like the normal path.
func TestHeartbeatManagedUpdateTrust_RefreshRefusesUntrusted(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	policy, _ := managedTrustTestPolicy()
	policyQuoted, _ := json.Marshal(policy)
	badDigest := `{"state":"configured","policyJson":` + string(policyQuoted) + `,"digest":"` + strings.Repeat("0", 64) + `"}`
	valid := managedTrustConfigured()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":` + valid + `}`))
	}))
	t.Cleanup(target.Close)
	for _, tt := range []struct {
		name       string
		retryBody  string
		redirect   bool
		wantReason string
	}{
		{"retry digest mismatch", badDigest, false, "digest-mismatch"},
		{"retry cross-origin", "", true, "wrong-origin"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"error":"Runtime token expired"}`))
					return
				}
				if tt.redirect {
					http.Redirect(w, r, target.URL+"/api/workers/trust-worker/heartbeat", http.StatusTemporaryRedirect)
					return
				}
				_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":` + tt.retryBody + `}`))
			}))
			t.Cleanup(srv.Close)
			mc := &managedTrustCapture{}
			opts := managedTrustTestOptions(srv.URL, mc)
			opts.OnReregister = func(context.Context, string) (string, string, error) {
				return "trust-worker", "fresh.jwt", nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := NewHeartbeatService(opts).sendOneResult(ctx); err != nil {
				t.Fatalf("refresh beat failed: %v", err)
			}
			mc.mu.Lock()
			defer mc.mu.Unlock()
			if len(mc.observations) != 1 {
				t.Fatalf("observations = %d, want 1", len(mc.observations))
			}
			obs := mc.observations[0]
			if obs.Kind != ManagedUpdateTrustRefused || obs.Reason != tt.wantReason {
				t.Fatalf("observation = (%q, %q), want (refused, %q)", obs.Kind, obs.Reason, tt.wantReason)
			}
			if len(obs.PolicyJSON) != 0 || obs.Digest != "" {
				t.Fatalf("refusal carries policy bytes/digest")
			}
		})
	}
}

// An enrolled stub beat can never deliver configured data: it refuses with
// stub-credentials while staying live.
func TestHeartbeatManagedUpdateTrust_StubRefusesWithoutConfigured(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":` + managedTrustConfigured() + `}`))
	}))
	t.Cleanup(srv.Close)
	mc := &managedTrustCapture{}
	opts := managedTrustTestOptions(srv.URL, mc)
	opts.RuntimeJWT = "stub.test-token"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := NewHeartbeatService(opts).sendOneResult(ctx); err != nil {
		t.Fatalf("stub beat: %v", err)
	}
	mc.mu.Lock()
	defer mc.mu.Unlock()
	if len(mc.observations) != 1 {
		t.Fatalf("observations = %d, want 1", len(mc.observations))
	}
	obs := mc.observations[0]
	if obs.Kind != ManagedUpdateTrustRefused || obs.Reason != "stub-credentials" {
		t.Fatalf("observation = (%q, %q), want (refused, stub-credentials)", obs.Kind, obs.Reason)
	}
	if len(obs.PolicyJSON) != 0 || obs.Digest != "" {
		t.Fatalf("stub refusal carries policy bytes/digest")
	}
}

// A caller-owned client with a custom redirect policy still binds configured
// data to the final request URL: a cross-origin redirect refuses without
// failing the beat.
func TestHeartbeatManagedUpdateTrust_CustomRedirectCrossOriginRefused(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	valid := managedTrustConfigured()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"acknowledged":true,"managedUpdateTrust":` + valid + `}`))
	}))
	t.Cleanup(target.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/api/workers/trust-worker/heartbeat", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	mc := &managedTrustCapture{}
	opts := managedTrustTestOptions(srv.URL, mc)
	opts.HTTPClient = &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return nil
		},
	}
	// Rebuild explicit-client state: NewHeartbeatService captures the
	// caller-owned client at construction.
	svc := NewHeartbeatService(opts)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := svc.sendOneResult(ctx); err != nil {
		t.Fatalf("custom-redirect beat failed: %v", err)
	}
	mc.mu.Lock()
	defer mc.mu.Unlock()
	if len(mc.observations) != 1 {
		t.Fatalf("observations = %d, want 1", len(mc.observations))
	}
	obs := mc.observations[0]
	if obs.Kind != ManagedUpdateTrustRefused || obs.Reason != "wrong-origin" {
		t.Fatalf("observation = (%q, %q), want (refused, wrong-origin)", obs.Kind, obs.Reason)
	}
	if len(obs.PolicyJSON) != 0 || obs.Digest != "" {
		t.Fatalf("cross-origin refusal carries policy bytes/digest")
	}
}

// Absent, null, legacy-shaped, and unknown-state envelopes leave trust
// unchanged: they deliver Unconfigured, never a block, so an older
// coordinator (no member) or a legacy projection does not strand an
// opted-in host. The legacy consumer still decides legacy shapes.
func TestHeartbeatManagedUpdateTrust_AbsentUnknownLeavesUnchanged(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "1")
	legacyShape := `{"digest":"abc","signers":[],"trustRoot":"eA=="}`
	cases := []struct {
		name string
		body string
	}{
		{"absent member", `{"acknowledged":true}`},
		{"explicit null", `{"acknowledged":true,"managedUpdateTrust":null}`},
		{"legacy shape", `{"acknowledged":true,"managedUpdateTrust":` + legacyShape + `}`},
		{"unknown state", `{"acknowledged":true,"managedUpdateTrust":{"state":"future"}}`},
		{"empty object", `{"acknowledged":true,"managedUpdateTrust":{}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			mc := &managedTrustCapture{}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := NewHeartbeatService(managedTrustTestOptions(srv.URL, mc)).sendOneResult(ctx); err != nil {
				t.Fatalf("beat failed on %s: %v", tc.name, err)
			}
			mc.mu.Lock()
			defer mc.mu.Unlock()
			if len(mc.observations) != 1 {
				t.Fatalf("observations = %d, want 1", len(mc.observations))
			}
			obs := mc.observations[0]
			if obs.Kind != ManagedUpdateTrustUnconfigured {
				t.Fatalf("observation = (%q, %q), want (unconfigured, \"\")", obs.Kind, obs.Reason)
			}
			if len(obs.PolicyJSON) != 0 || obs.Digest != "" {
				t.Fatalf("unconfigured carries policy bytes/digest")
			}
		})
	}
}
