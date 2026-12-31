package daemon

// session_shim_successor_hold_test.go — a successor daemon whose control plane
// is slow keeps every released session alive and adopts it once ready.
//
// Each scenario starts three real shims with echo harnesses and no controller
// — the state a predecessor leaves them in when it exits for a self-update —
// whose 90 s orphan deadlines run on one fake clock the successor daemon
// shares. A fake control plane answers registration, heartbeat and poll, and
// a readiness endpoint the test scripts into timeouts, throttling and
// recovery. A driver advances the clock while Start runs.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/internal/fakeclock"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/sessionshim"
)

const successorOrphanDeadline = 90 * time.Second

// successorDeadlockGuard bounds every real-time wait in these scenarios. It
// only ends a test that would otherwise hang; nothing waits on it to pass.
const successorDeadlockGuard = 2 * time.Minute

// successorPlane is the fake control plane. ready decides each readiness
// answer from the simulated time and the per-controller call count.
type successorPlane struct {
	server *httptest.Server
	mu     sync.Mutex
	ready  func(controller string, now time.Time, call int) (status int, retryAfter string)
	calls  map[string]int
	clock  *fakeclock.Clock
	// inflight counts readiness requests on the wire; the driver holds the
	// clock still while one is, as it does for a hold exchange.
	inflight atomic.Int32
}

func newSuccessorPlane(t *testing.T, clock *fakeclock.Clock) *successorPlane {
	t.Helper()
	p := &successorPlane{calls: make(map[string]int), clock: clock}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/readiness":
			controller := r.URL.Query().Get("controller")
			p.mu.Lock()
			p.calls[controller]++
			call := p.calls[controller]
			ready := p.ready
			p.mu.Unlock()
			status, retryAfter := ready(controller, clock.Now(), call)
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			w.WriteHeader(status)
		case r.URL.Path == RegisterEndpoint:
			raw, _ := io.ReadAll(r.Body)
			var presented SessionShimHostAttestation
			_ = json.Unmarshal(raw, &presented)
			resp := RegisterResponse{
				WorkerID: "worker-" + presented.ControllerID, RuntimeToken: "runtime-" + presented.ControllerID,
				HeartbeatInterval: 3_600_000, PollInterval: 3_600_000,
			}
			if presented.Supports() {
				resp.SessionShim = activationTestCredentialReceipt(presented, SessionShimCredentialStateRecovering, "host-successor", "revision-successor")
			}
			_ = json.NewEncoder(w).Encode(resp)
		case strings.HasSuffix(r.URL.Path, "/heartbeat"):
			var body heartbeatRequestBody
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(heartbeatResponseBody{Acknowledged: true, SessionShim: body.SessionShim})
		case strings.HasSuffix(r.URL.Path, "/poll"):
			_ = json.NewEncoder(w).Encode(PollResponse{Work: []PollWorkItem{}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *successorPlane) setReady(f func(controller string, now time.Time, call int) (int, string)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ready = f
}

func (p *successorPlane) readinessCalls(controller string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[controller]
}

// resolver is the embedder's readiness adapter: one request per call, a
// gateway timeout or throttle surfaces as an error, Retry-After included.
func (p *successorPlane) resolver(controller string) func() (SessionShimCarrierProofV2Readiness, error) {
	return func() (SessionShimCarrierProofV2Readiness, error) {
		p.inflight.Add(1)
		defer p.inflight.Add(-1)
		resp, err := p.server.Client().Get(p.server.URL + "/readiness?controller=" + controller)
		if err != nil {
			return SessionShimCarrierProofV2Readiness{}, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode == http.StatusOK {
			return testSessionShimProofV2Readiness()
		}
		err = fmt.Errorf("readiness: control plane answered %d", resp.StatusCode)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return SessionShimCarrierProofV2Readiness{}, fmt.Errorf("%w: %w", ErrSessionShimReadinessUnauthorized, err)
		}
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			var secs int
			_, _ = fmt.Sscanf(ra, "%d", &secs)
			return SessionShimCarrierProofV2Readiness{}, NewSessionShimReadinessRetryAfterError(err, time.Duration(secs)*time.Second)
		}
		return SessionShimCarrierProofV2Readiness{}, err
	}
}

// successorFixture is the released host: shims, registry, clock and plane.
type successorFixture struct {
	t *testing.T
	// daemons are the successors under test; the driver holds the clock
	// still while any of them has a hold exchange in flight.
	daemonsMu sync.Mutex
	daemons   []*Daemon
	// launched are the successors whose Start is running; until each has
	// placed its holds or returned, simulated time stands still.
	launched []*successorLaunch
	clock    *fakeclock.Clock
	plane    *successorPlane
	// resolving counts resolver calls in flight for tests without a plane.
	resolving   atomic.Int32
	dir         string
	registryDir string
	shims       []*sessionshim.Shim
	ids         []sessionshim.Identity
}

const successorOrg = "org-successor"

func newSuccessorFixture(t *testing.T, harnesses int) *successorFixture {
	t.Helper()
	// Real registration is the default; the scenarios run in parallel, so
	// they refuse an environment that forces stub mode instead of setting it.
	if stubModeRequested() {
		t.Skip("the environment forces stub registration")
	}
	dir, err := os.MkdirTemp("/tmp", "dsh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f := &successorFixture{t: t, clock: fakeclock.New(time.Unix(1_800_000_000, 0)), dir: dir, registryDir: filepath.Join(dir, "registry")}
	f.plane = newSuccessorPlane(t, f.clock)
	registry, err := sessionshim.NewRegistry(f.registryDir)
	if err != nil {
		t.Fatal(err)
	}
	echo, err := daemonShimEchoSpec()
	if err != nil {
		t.Fatal(err)
	}
	for i := range harnesses {
		id := sessionshim.Identity{OrgID: successorOrg, SessionID: fmt.Sprintf("session-held-%d", i)}
		shim, err := sessionshim.Start(sessionshim.Options{
			Identity: id, Registry: registry, ProcessEpoch: uint64(10 + i),
			Spec: echo, WorkareaPath: filepath.Join(dir, fmt.Sprintf("wa%d", i)),
			Orphan:    sessionshim.OrphanPolicy{Deadline: successorOrphanDeadline, TerminationGrace: time.Second},
			Now:       f.clock.Now,
			AfterFunc: func(d time.Duration, fn func()) sessionshim.OrphanTimer { return f.clock.AfterFunc(d, fn) },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
			defer cancel()
			_ = shim.Terminate(ctx)
		})
		f.shims = append(f.shims, shim)
		f.ids = append(f.ids, id)
	}
	// The first session was launched by a daemon that persisted its detail
	// sidecar; the others are legacy sessions without one.
	raw, _ := json.Marshal(map[string]string{"sessionId": f.ids[0].SessionID, "projectName": "project-held"})
	sidecar := sessionshim.NewSessionDetailSidecar(f.ids[0], 10, sha256.Sum256([]byte("read-token-0")), "worker-predecessor", raw)
	if err := registry.PutSessionDetailSidecar(sidecar); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *successorFixture) newDaemon(controller string) *Daemon {
	f.t.Helper()
	return f.newDaemonWith(controller, nil)
}

// newDaemonWith lets a test adjust the session-shim configuration.
func (f *successorFixture) newDaemonWith(controller string, adjust func(*SessionShimConfig)) *Daemon {
	f.t.Helper()
	dir := filepath.Join(f.dir, controller)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	configPath := filepath.Join(dir, "daemon.yaml")
	cfg := DefaultConfig()
	cfg.Machine.ID = "successor-" + controller
	cfg.Orchestrator.URL = f.plane.server.URL
	cfg.Orchestrator.AuthToken = "rsp_live_successor"
	if err := WriteConfig(configPath, cfg); err != nil {
		f.t.Fatal(err)
	}
	att := activationTestAttestation()
	shimCfg := SessionShimConfig{
		EnableAdoption: true, EnableOwnership: true, RequireCredentialAttestation: true,
		GetCarrierProofV2Readiness: f.plane.resolver(controller),
		ControllerID:               controller, AttestationCapabilities: att.Capabilities,
		OrgID: successorOrg, RegistryDir: f.registryDir,
		Orphan: sessionshim.OrphanPolicy{Deadline: successorOrphanDeadline, TerminationGrace: time.Second},
		OnAdoptionBatch: func(context.Context, SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
			return SessionShimAdoptionBatchReceipt{DurableCorrelation: []byte("successor"), AdoptionRevision: "revision-batch"}, nil
		},
		OnAdoptionPublished: func(context.Context, SessionShimAdoptionPublication) ([]SessionShimCarrierActivationReceipt, error) {
			return nil, nil
		},
		OnCarrierActivationAcknowledged: func(SessionShimPublishedBatchReceipt) {},
	}
	if adjust != nil {
		adjust(&shimCfg)
	}
	d := New(Options{
		ConfigPath: configPath, JWTPath: filepath.Join(dir, "daemon.jwt"),
		HTTPHost: "127.0.0.1", HTTPPort: 0, SkipWizard: true,
		OrchestratorHTTPClient: f.plane.server.Client(),
		SessionShim:            shimCfg,
	})
	d.shims.setSessionShimClock(f.clock.Now, f.clock.After)
	d.shims.readinessJitter = func(delay time.Duration) time.Duration { return delay }
	f.t.Cleanup(func() { _ = d.Stop(context.Background()) })
	f.daemonsMu.Lock()
	f.daemons = append(f.daemons, d)
	f.daemonsMu.Unlock()
	return d
}

// successorLaunch is one running Start.
type successorLaunch struct {
	d        *Daemon
	returned atomic.Bool
}

// launch runs d.Start(ctx) and delivers its result. Simulated time stands
// still from here until the successor has placed its holds or Start has
// returned: a real successor scans and holds within milliseconds of launch,
// so however slow the test host is, no fake deadline may pass in that window.
func (f *successorFixture) launch(ctx context.Context, d *Daemon) <-chan error {
	l := &successorLaunch{d: d}
	f.daemonsMu.Lock()
	f.launched = append(f.launched, l)
	f.daemonsMu.Unlock()
	result := make(chan error, 1)
	go func() {
		err := d.Start(ctx)
		l.returned.Store(true)
		result <- err
	}()
	return result
}

// exchanging reports whether simulated time must stand still: a successor
// is still launching, or has a hold exchange, readiness call or adoption
// pass in flight.
func (f *successorFixture) exchanging() bool {
	if (f.plane != nil && f.plane.inflight.Load() > 0) || f.resolving.Load() > 0 {
		return true
	}
	f.daemonsMu.Lock()
	defer f.daemonsMu.Unlock()
	for _, l := range f.launched {
		if !l.returned.Load() && !l.d.shims.holdScanned.Load() {
			return true
		}
	}
	for _, d := range f.daemons {
		if d.shims.holdExchanges.Load() > 0 || d.shims.adoptingHeld.Load() || d.shims.readinessAttempts.Load() > 0 {
			return true
		}
	}
	return false
}

// settle waits, after the clock fired timers, until what they woke has
// visibly acted: a callback ran to completion, and each woken waiter either
// started an exchange or armed its next wait. Pending counts the waits still
// armed; before is that count ahead of the advance. A woken goroutine that
// simply ends never re-arms, so the wait is bounded.
func (f *successorFixture) settle(before int) {
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if f.clock.Running() == 0 && (f.exchanging() || f.clock.Pending() >= before) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	// Let a woken goroutine finish the step it started.
	time.Sleep(5 * time.Millisecond)
}

// drive advances the shared clock one simulated second every few real
// milliseconds until stop is closed, so every timer on it — retry waits, hold
// renewals, orphan deadlines — keeps its real ordering.
func (f *successorFixture) drive(stop <-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(6 * time.Millisecond):
				// A hold exchange is a real socket round trip; simulated
				// time stands still until it lands, as it effectively
				// does against a real deadline.
				if f.exchanging() {
					continue
				}
				before, step := f.clock.Pending(), f.nextStep()
				// An exchange may have started since, and a step that ends at
				// the deadline it armed would expire it before it reached the
				// wire. It counts itself first, so look again.
				if f.exchanging() {
					continue
				}
				if f.clock.Advance(step) > 0 {
					// A timer just fired: the goroutine it woke (a renewal,
					// a retry) acts before simulated time moves on.
					f.settle(before)
				}
			}
		}
	}()
	return done
}

// nextStep is how far the driver may move simulated time at once: straight to
// the next pending timer, since nothing on the clock happens before it, but at
// least a second and at most thirty.
func (f *successorFixture) nextStep() time.Duration {
	step := time.Second
	if due, ok := f.clock.NextDue(); ok {
		step = min(max(due.Sub(f.clock.Now()), time.Second), 30*time.Second)
	}
	return step
}

// startDriven runs Start while the clock is driven, and returns its result.
func (f *successorFixture) startDriven(d *Daemon, during func()) error {
	f.t.Helper()
	stop := make(chan struct{})
	driven := f.drive(stop)
	defer func() { close(stop); <-driven }()
	// A failing test cancels Start before the daemon's own cleanup stops it,
	// so an assertion failure ends the test instead of hanging the package.
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan struct{})
	f.t.Cleanup(func() {
		cancel()
		select {
		case <-returned:
		case <-time.After(10 * time.Second):
		}
	})
	started := f.launch(ctx, d)
	result := make(chan error, 1)
	go func() { result <- <-started; close(returned) }()
	if during != nil {
		during()
	}
	select {
	case err := <-result:
		return err
	case <-time.After(successorDeadlockGuard):
		f.t.Fatal("Start did not return")
		return nil
	}
}

// waitForSuccessor waits for a condition the scenario makes inevitable.
// Simulated time stands still while a successor launches or exchanges, so
// how long the condition takes in real time depends only on host load; the
// bound is a deadlock guard, not a timing assumption.
func waitForSuccessor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(successorDeadlockGuard)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func reaped(s *sessionshim.Shim) bool {
	select {
	case <-s.TerminalDone():
		return true
	default:
		return false
	}
}

func (f *successorFixture) assertNoKills(except map[int]bool) {
	f.t.Helper()
	for i, s := range f.shims {
		if except[i] {
			continue
		}
		if reaped(s) {
			f.t.Errorf("harness %s was reaped although nothing cancelled it", f.ids[i])
		}
	}
}

func adoptedCount(d *Daemon) int {
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return len(d.shims.adopted)
}

func pendingCount(d *Daemon) int {
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return len(d.pendingSessionShimHoldsNotAdoptedLocked())
}

// assertServingAdopted checks every live session after a successful start:
// one controller, one capacity slot, detail, log, renewed credentials and
// lease, and a cancel that works through the adopted controller.
func (f *successorFixture) assertServingAdopted(d *Daemon, live []int) {
	t := f.t
	t.Helper()
	// A session whose shim was slow to answer follows after the start.
	waitForSuccessor(t, fmt.Sprintf("%d adopted sessions", len(live)), func() bool {
		return adoptedCount(d) == len(live) && pendingCount(d) == 0 &&
			!slices.ContainsFunc(live, func(i int) bool {
				_, ok := d.sessionDetails.Get(f.ids[i].SessionID)
				return !ok
			})
	})
	if got := d.claimGateOccupancy(); got != len(live) {
		t.Fatalf("capacity occupancy = %d, want %d (a held session must not be charged twice)", got, len(live))
	}
	if got := pendingCount(d); got != 0 {
		t.Fatalf("held-but-unadopted sessions after adoption = %d, want 0", got)
	}
	workerID, token := d.RuntimeCredentials()
	if workerID == "" {
		t.Fatal("successor has no worker identity after start")
	}
	for _, i := range live {
		id := f.ids[i]
		ctrl, err := d.adoptedShimController(id.OrgID, id.SessionID)
		if err != nil {
			t.Fatalf("%s: no adopted controller: %v", id, err)
		}
		if ctrl.ControllerID() != d.shimIdentity().controllerID {
			t.Fatalf("%s: controller %q, want this successor", id, ctrl.ControllerID())
		}
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		_, err = d.InspectAdoptedSessionShimSnapshot(ctx, id.OrgID, id.SessionID)
		cancel()
		if err != nil {
			t.Fatalf("%s: log/screen snapshot after adoption: %v", id, err)
		}
		detail, ok := d.sessionDetails.Get(id.SessionID)
		if !ok {
			t.Fatalf("%s: no session detail after adoption", id)
		}
		if detail.WorkerID != workerID || detail.AuthToken != token {
			t.Fatalf("%s: detail credentials = %q/%q, want this successor's %q", id, detail.WorkerID, detail.AuthToken, workerID)
		}
	}
	if live[0] == 0 && !d.sessionDetails.verifySessionReadToken(f.ids[0].SessionID, "read-token-0") {
		t.Fatal("the sidecar session's runner can no longer read its detail")
	}
	// Renewed credentials reach every adopted session, which is what keeps the
	// runner's work lease renewing.
	if n := d.UpdateSessionRuntimeCredentials(workerID, workerID, "runtime-rotated"); n < len(live) {
		t.Fatalf("credential renewal reached %d sessions, want %d", n, len(live))
	}
	for _, i := range live {
		if detail, _ := d.sessionDetails.Get(f.ids[i].SessionID); detail.AuthToken != "runtime-rotated" {
			t.Fatalf("%s: renewed credential not applied", f.ids[i])
		}
	}
	// Cancellation works after adoption.
	last := live[len(live)-1]
	if !d.StopSession(f.ids[last].SessionID) {
		t.Fatalf("StopSession(%s) after adoption refused", f.ids[last])
	}
	select {
	case <-f.shims[last].TerminalDone():
	case <-time.After(testlimit.Hang):
		t.Fatalf("%s: cancel after adoption did not reap", f.ids[last])
	}
}

func TestSuccessorHoldsReleasedSessionsThroughSlowReadiness(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		launchDelay time.Duration
		ready       func(start time.Time) func(string, time.Time, int) (int, string)
		minCalls    int
		// outage requires the held sessions to have outlived their own
		// orphan deadline while pending.
		outage bool
	}{
		{
			name: "first readiness call times out then succeeds",
			ready: func(time.Time) func(string, time.Time, int) (int, string) {
				return func(_ string, _ time.Time, call int) (int, string) {
					if call == 1 {
						return http.StatusGatewayTimeout, ""
					}
					return http.StatusOK, ""
				}
			},
			minCalls: 2,
		},
		{
			name:        "successor launches 30s into the orphan budget",
			launchDelay: 30 * time.Second,
			ready: func(time.Time) func(string, time.Time, int) (int, string) {
				return func(_ string, _ time.Time, call int) (int, string) {
					if call <= 2 {
						return http.StatusGatewayTimeout, ""
					}
					return http.StatusOK, ""
				}
			},
			minCalls: 3,
		},
		{
			name: "control plane outage longer than 90s then recovery",
			ready: func(start time.Time) func(string, time.Time, int) (int, string) {
				return func(_ string, now time.Time, call int) (int, string) {
					switch {
					case now.Before(start.Add(200*time.Second)) && call%3 == 0:
						return http.StatusTooManyRequests, "7"
					case now.Before(start.Add(200 * time.Second)):
						return http.StatusGatewayTimeout, ""
					}
					return http.StatusOK, ""
				}
			},
			minCalls: 4,
			outage:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSuccessorFixture(t, 3)
			f.clock.Advance(tc.launchDelay)
			start := f.clock.Now()
			f.plane.setReady(tc.ready(start))
			d := f.newDaemon("controller-successor")
			sawPending := false
			err := f.startDriven(d, func() {
				waitForSuccessor(t, "readiness attempts", func() bool { return f.plane.readinessCalls("controller-successor") >= 1 })
				if pendingCount(d) == 3 {
					sawPending = true
					if got := d.claimGateOccupancy(); got != 3 {
						t.Errorf("occupancy while pending = %d, want 3", got)
					}
				}
			})
			if err != nil {
				t.Fatalf("Start = %v, want the successor to adopt once readiness recovers", err)
			}
			if got := f.plane.readinessCalls("controller-successor"); got < tc.minCalls {
				t.Fatalf("readiness calls = %d, want at least %d", got, tc.minCalls)
			}
			if tc.outage {
				if !sawPending {
					t.Fatal("the held sessions were never visibly pending during the outage")
				}
				if elapsed := f.clock.Now().Sub(start); elapsed <= successorOrphanDeadline {
					t.Fatalf("outage lasted %s of simulated time, want more than the %s deadline", elapsed, successorOrphanDeadline)
				}
			}
			f.assertNoKills(nil)
			f.assertServingAdopted(d, []int{0, 1, 2})
		})
	}
}

func TestCompetingSuccessorsLeaveOneControllerPerSession(t *testing.T) {
	t.Parallel()
	f := newSuccessorFixture(t, 3)
	f.plane.setReady(func(controller string, _ time.Time, _ int) (int, string) {
		if controller == "controller-older" {
			return http.StatusGatewayTimeout, ""
		}
		return http.StatusOK, ""
	})
	older := f.newDaemon("controller-older")
	newer := f.newDaemon("controller-newer")

	stop := make(chan struct{})
	driven := f.drive(stop)
	olderResult := f.launch(context.Background(), older)
	waitForSuccessor(t, "the older successor to hold every session", func() bool { return pendingCount(older) == 3 })
	var newerErr, olderErr error
	select {
	case newerErr = <-f.launch(context.Background(), newer):
	case <-time.After(successorDeadlockGuard):
		t.Fatal("the newer successor did not start")
	}
	select {
	case olderErr = <-olderResult:
	case <-time.After(successorDeadlockGuard):
		t.Fatal("the superseded successor did not stand down")
	}
	close(stop)
	<-driven

	if newerErr != nil {
		t.Fatalf("newer successor Start = %v", newerErr)
	}
	if !errors.Is(olderErr, ErrSessionShimSuccessorSuperseded) {
		t.Fatalf("older successor Start = %v, want ErrSessionShimSuccessorSuperseded", olderErr)
	}
	if got := adoptedCount(older); got != 0 {
		t.Fatalf("superseded successor adopted %d sessions, want 0", got)
	}
	f.assertNoKills(nil)
	f.assertServingAdopted(newer, []int{0, 1, 2})
}

func TestCancelDuringSuccessorHold(t *testing.T) {
	t.Parallel()
	f := newSuccessorFixture(t, 3)
	var recovered atomic.Bool
	f.plane.setReady(func(string, time.Time, int) (int, string) {
		if recovered.Load() {
			return http.StatusOK, ""
		}
		return http.StatusGatewayTimeout, ""
	})
	d := f.newDaemon("controller-successor")
	err := f.startDriven(d, func() {
		waitForSuccessor(t, "every session held", func() bool { return pendingCount(d) == 3 })
		if !d.StopSession(f.ids[2].SessionID) {
			t.Error("StopSession of a held session refused")
		}
		select {
		case <-f.shims[2].TerminalDone():
		case <-time.After(testlimit.Hang):
			t.Error("cancel during hold did not reap the held harness")
		}
		if got := d.claimGateOccupancy(); got != 2 {
			t.Errorf("occupancy after cancel during hold = %d, want 2", got)
		}
		recovered.Store(true)
	})
	if err != nil {
		t.Fatalf("Start = %v", err)
	}
	f.assertNoKills(map[int]bool{2: true})
	f.assertServingAdopted(d, []int{0, 1})
}

// newRetryPolicyDaemon is a composed daemon whose only collaborator is the
// readiness resolver, with one held session so the retry loop runs.
func newRetryPolicyDaemon(t *testing.T, clock *fakeclock.Clock, resolve func() (SessionShimCarrierProofV2Readiness, error)) (*Daemon, *sessionShimSuccessorHold) {
	t.Helper()
	att := activationTestAttestation()
	d := New(Options{SkipRegistration: true, SessionShim: SessionShimConfig{
		EnableAdoption: true, RequireCredentialAttestation: true,
		GetCarrierProofV2Readiness: resolve,
		ControllerID:               "controller-retry", AttestationCapabilities: att.Capabilities,
		OrgID: successorOrg, RegistryDir: t.TempDir(),
	}})
	d.shims.setSessionShimClock(clock.Now, clock.After)
	d.shims.readinessJitter = func(delay time.Duration) time.Duration { return delay }
	h := newSessionShimSuccessorHold(d, nil, d.sessionShimConfig())
	close(h.done)
	d.shims.mu.Lock()
	d.shims.pendingHolds[sessionshim.Identity{OrgID: successorOrg, SessionID: "held"}] = sessionShimPendingHold{
		deadline: clock.Now().Add(successorOrphanDeadline),
	}
	d.shims.successorHold = h
	d.shims.mu.Unlock()
	return d, h
}

func TestStartupReadinessRetryPolicy(t *testing.T) {
	t.Parallel()
	notReady := func() (SessionShimCarrierProofV2Readiness, error) {
		r, _ := testSessionShimProofV2Readiness()
		r.DurableCarrierProofV2Ready = false
		return r, nil
	}
	type env struct {
		clock   *fakeclock.Clock
		calls   *atomic.Int64
		release chan struct{}
	}
	cases := []struct {
		name    string
		resolve func(e env) func() (SessionShimCarrierProofV2Readiness, error)
		// hangs marks a resolver that blocks on purpose: the clock must keep
		// moving so the attempt cap can fire.
		hangs   bool
		during  func(t *testing.T, e env, d *Daemon, h *sessionShimSuccessorHold, cancel context.CancelFunc)
		wantErr error
		check   func(t *testing.T, e env, elapsed time.Duration)
	}{
		{
			name:  "hung call is capped at 5s, never duplicated, and counts as unknown",
			hangs: true,
			resolve: func(e env) func() (SessionShimCarrierProofV2Readiness, error) {
				return func() (SessionShimCarrierProofV2Readiness, error) {
					if e.calls.Add(1) == 1 {
						<-e.release
						return SessionShimCarrierProofV2Readiness{}, errors.New("upstream timeout")
					}
					return testSessionShimProofV2Readiness()
				}
			},
			during: func(t *testing.T, e env, d *Daemon, _ *sessionShimSuccessorHold, _ context.CancelFunc) {
				start := e.clock.Now()
				waitForSuccessor(t, "several capped attempts", func() bool { return e.clock.Now().Sub(start) > 30*time.Second })
				if got := e.calls.Load(); got != 1 {
					t.Errorf("resolver calls while the first is hung = %d, want 1 (one in flight per authority)", got)
				}
				d.readinessMu.Lock()
				state, reason := d.readinessCache.sample.state, d.readinessCache.sample.reason
				d.readinessMu.Unlock()
				if state != SessionShimReadinessUnknown || !strings.Contains(reason, "exceeded") {
					t.Errorf("capped attempt stored state %q reason %q, want unknown after the attempt cap", state, reason)
				}
				close(e.release)
			},
		},
		{
			name: "decisive refusal stops at once",
			resolve: func(e env) func() (SessionShimCarrierProofV2Readiness, error) {
				return func() (SessionShimCarrierProofV2Readiness, error) { e.calls.Add(1); return notReady() }
			},
			wantErr: ErrSessionShimReadinessRejected,
			check: func(t *testing.T, e env, _ time.Duration) {
				if got := e.calls.Load(); got != 1 {
					t.Errorf("calls after a decisive refusal = %d, want 1", got)
				}
			},
		},
		{
			name: "refused credentials stop at once",
			resolve: func(e env) func() (SessionShimCarrierProofV2Readiness, error) {
				return func() (SessionShimCarrierProofV2Readiness, error) {
					e.calls.Add(1)
					return SessionShimCarrierProofV2Readiness{}, fmt.Errorf("readiness: HTTP 401: %w", ErrSessionShimReadinessUnauthorized)
				}
			},
			wantErr: ErrSessionShimReadinessUnauthorized,
			check: func(t *testing.T, e env, _ time.Duration) {
				if got := e.calls.Load(); got != 1 {
					t.Errorf("calls after refused credentials = %d, want 1", got)
				}
			},
		},
		{
			name: "a client unauthorized error stops at once",
			resolve: func(e env) func() (SessionShimCarrierProofV2Readiness, error) {
				return func() (SessionShimCarrierProofV2Readiness, error) {
					e.calls.Add(1)
					return SessionShimCarrierProofV2Readiness{}, fmt.Errorf("readiness: %w", afclient.ErrUnauthorized)
				}
			},
			wantErr: afclient.ErrUnauthorized,
			check: func(t *testing.T, e env, _ time.Duration) {
				if got := e.calls.Load(); got != 1 {
					t.Errorf("calls after an unauthorized answer = %d, want 1", got)
				}
			},
		},
		{
			name: "no held session left ends the wait",
			resolve: func(e env) func() (SessionShimCarrierProofV2Readiness, error) {
				return func() (SessionShimCarrierProofV2Readiness, error) {
					e.calls.Add(1)
					return SessionShimCarrierProofV2Readiness{}, errors.New("unreachable")
				}
			},
			during: func(t *testing.T, e env, _ *Daemon, h *sessionShimSuccessorHold, _ context.CancelFunc) {
				waitForSuccessor(t, "a retry", func() bool { return e.calls.Load() >= 2 })
				h.drop(sessionshim.Identity{OrgID: successorOrg, SessionID: "held"}, errors.New("ended"))
			},
			wantErr: ErrSessionShimReadinessUnavailable,
		},
		{
			name: "Retry-After is honoured",
			resolve: func(e env) func() (SessionShimCarrierProofV2Readiness, error) {
				return func() (SessionShimCarrierProofV2Readiness, error) {
					if e.calls.Add(1) == 1 {
						return SessionShimCarrierProofV2Readiness{}, NewSessionShimReadinessRetryAfterError(errors.New("throttled"), 20*time.Second)
					}
					return testSessionShimProofV2Readiness()
				}
			},
			check: func(t *testing.T, _ env, elapsed time.Duration) {
				if elapsed < 20*time.Second {
					t.Errorf("retried after %s, want at least the 20s Retry-After", elapsed)
				}
			},
		},
		{
			name: "cancellation stops the loop",
			resolve: func(e env) func() (SessionShimCarrierProofV2Readiness, error) {
				return func() (SessionShimCarrierProofV2Readiness, error) {
					e.calls.Add(1)
					return SessionShimCarrierProofV2Readiness{}, errors.New("unreachable")
				}
			},
			during: func(t *testing.T, e env, _ *Daemon, _ *sessionShimSuccessorHold, cancel context.CancelFunc) {
				waitForSuccessor(t, "a retry", func() bool { return e.calls.Load() >= 2 })
				cancel()
			},
			wantErr: context.Canceled,
		},
		{
			name: "supersession stops the loop",
			resolve: func(e env) func() (SessionShimCarrierProofV2Readiness, error) {
				return func() (SessionShimCarrierProofV2Readiness, error) {
					e.calls.Add(1)
					return SessionShimCarrierProofV2Readiness{}, errors.New("unreachable")
				}
			},
			during: func(t *testing.T, e env, _ *Daemon, h *sessionShimSuccessorHold, _ context.CancelFunc) {
				waitForSuccessor(t, "a retry", func() bool { return e.calls.Load() >= 2 })
				h.lose(sessionshim.Identity{OrgID: successorOrg, SessionID: "held"}, errors.New("newer holder"))
			},
			wantErr: ErrSessionShimSuccessorSuperseded,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := env{clock: fakeclock.New(time.Unix(1_800_000_000, 0)), calls: new(atomic.Int64), release: make(chan struct{})}
			f := &successorFixture{clock: e.clock}
			resolve := tc.resolve(e)
			if !tc.hangs {
				// Simulated time stands still while an answering resolver
				// runs, so the attempt cap cannot fire before it answers.
				inner := resolve
				resolve = func() (SessionShimCarrierProofV2Readiness, error) {
					f.resolving.Add(1)
					defer f.resolving.Add(-1)
					return inner()
				}
			}
			d, h := newRetryPolicyDaemon(t, e.clock, resolve)
			if !tc.hangs {
				f.daemons = append(f.daemons, d)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stop := make(chan struct{})
			driven := f.drive(stop)
			start := e.clock.Now()
			result := make(chan error, 1)
			go func() { result <- d.awaitSessionShimStartupReadiness(ctx, h) }()
			if tc.during != nil {
				tc.during(t, e, d, h, cancel)
			}
			var err error
			select {
			case err = <-result:
			case <-time.After(testlimit.Hang):
				t.Fatal("readiness loop did not return")
			}
			elapsed := e.clock.Now().Sub(start)
			close(stop)
			<-driven
			if tc.wantErr == nil && err != nil {
				t.Fatalf("readiness loop = %v, want success", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("readiness loop = %v, want %v", err, tc.wantErr)
			}
			if tc.check != nil {
				tc.check(t, e, elapsed)
			}
		})
	}
}
