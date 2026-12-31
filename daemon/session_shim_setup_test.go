package daemon

// session_shim_setup_test.go — a daemon takes over the sessions its predecessor
// released, and something goes wrong on the way. Every session here is a real
// shim process with an echo harness; the daemons talk to a fake control plane and
// run in real time with short orphan deadlines.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// sleepers runs subtests that spend most of their time asleep, all at once. They
// share the slot of their parent: with t.Parallel each would keep one of the few
// slots of the package (one for each processor) from a test that has work to do.
type sleepers struct {
	t  *testing.T
	wg sync.WaitGroup
}

func newSleepers(t *testing.T) *sleepers { return &sleepers{t: t} }

// run starts one subtest, which must not call t.Parallel.
func (s *sleepers) run(name string, test func(t *testing.T)) {
	s.wg.Go(func() { s.t.Run(name, test) })
}

// wait returns when every subtest has ended.
func (s *sleepers) wait() { s.wg.Wait() }

// setupHost is one machine with sessions that a predecessor released, and the
// embedder every successor on it reports to.
type setupHost struct {
	t        *testing.T
	launcher *shimSpawnFixture
	ids      []sessionshim.Identity
	deadline time.Duration
	released time.Time

	mu       sync.Mutex
	open     map[sessionshim.Identity]string
	doubled  []string
	evidence map[sessionshim.Identity]SessionShimTerminalEvidence
	revision int
}

// setupDeadline is the orphan deadline of a session that has to outlive it. The
// shims run on the real clock, and a busy machine can stop every process of a test
// for several seconds: a shorter deadline then ends sessions that were held.
const setupDeadline = 8 * time.Second

// retryDeadline leaves a setup that is tried again within the call, for a third of
// the deadline, room for slow attempts on a busy machine.
const retryDeadline = 45 * time.Second

func newSetupHost(t *testing.T, sessions int, deadline time.Duration) *setupHost {
	t.Helper()
	h := &setupHost{
		t: t, deadline: deadline,
		open:     map[sessionshim.Identity]string{},
		evidence: map[sessionshim.Identity]SessionShimTerminalEvidence{},
	}
	h.launcher = newShimSpawnFixture(t, func(cfg *SessionShimConfig) {
		cfg.Orphan = sessionshim.OrphanPolicy{Deadline: deadline, TerminationGrace: 200 * time.Millisecond}
	})
	for i := range sessions {
		name := fmt.Sprintf("setup-%d", i)
		if _, err := h.launcher.daemon.spawner.AcceptWork(h.launcher.interactiveSpec(name)); err != nil {
			t.Fatalf("launch %s: %v", name, err)
		}
		h.ids = append(h.ids, h.launcher.identity(name))
	}
	return h
}

// release is the end of the predecessor: every shim starts its orphan deadline.
func (h *setupHost) release() {
	h.t.Helper()
	h.launcher.daemon.ReleaseAdoptedSessionShims()
	h.released = time.Now()
	registry, err := sessionshim.NewRegistry(h.launcher.registry)
	if err != nil {
		h.t.Fatal(err)
	}
	waitFor(h.t, readoptionGuard, "the shims to notice the release", func() bool {
		return !slices.ContainsFunc(h.ids, func(id sessionshim.Identity) bool {
			rec, err := registry.Get(id)
			if errors.Is(err, fs.ErrNotExist) {
				// With a short deadline it may have ended before this looks.
				return false
			}
			return err != nil || rec.OrphanDeadlineUnixNano == 0
		})
	})
}

// past waits until the deadline the shims started at their release is over.
func (h *setupHost) past(deadlines float64) {
	time.Sleep(time.Until(h.released.Add(time.Duration(deadlines * float64(h.deadline)))))
}

// hideSockets makes every shim unreachable until the returned func is called.
func (h *setupHost) hideSockets() (restore func()) {
	h.t.Helper()
	registry, err := sessionshim.NewRegistry(h.launcher.registry)
	if err != nil {
		h.t.Fatal(err)
	}
	var paths []string
	for _, id := range h.ids {
		rec, err := registry.Get(id)
		if err != nil {
			h.t.Fatal(err)
		}
		if err := os.Rename(rec.SocketPath, rec.SocketPath+".hidden"); err != nil {
			h.t.Fatal(err)
		}
		paths = append(paths, rec.SocketPath)
	}
	return func() {
		for _, path := range paths {
			if err := os.Rename(path+".hidden", path); err != nil {
				h.t.Error(err)
			}
		}
	}
}

func (d *Daemon) passGeneration(id sessionshim.Identity) shimwire.Generation {
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return d.shims.passGenerations[id]
}

func (h *setupHost) alive(id sessionshim.Identity) bool {
	registry, err := sessionshim.NewRegistry(h.launcher.registry)
	if err != nil {
		h.t.Fatal(err)
	}
	record, err := registry.Get(id)
	if err != nil {
		return false
	}
	live, err := sessionshim.ProcessIdentity{
		PID: record.PID, StartedAt: record.ProcessStartedAt,
		StartTicks: record.ProcessStartTicks, BootID: record.BootID,
	}.Alive()
	return err == nil && live
}

func (h *setupHost) requireAlive(when string) {
	h.t.Helper()
	for _, id := range h.ids {
		if !h.alive(id) {
			h.t.Fatalf("%s: session %s has ended", when, id)
		}
	}
}

// setupDaemon is one successor on the host.
type setupDaemon struct {
	*compositionHarness
	host   *setupHost
	name   string
	events *shimEventRecorder
	stops  sync.Once
	// ahead is how far now is ahead of the real clock, in nanoseconds.
	ahead atomic.Int64
}

// now is the clock of a daemon for which a test lets time pass, while its shims
// stay in real time.
func (s *setupDaemon) now() time.Time { return time.Now().Add(time.Duration(s.ahead.Load())) }

func (h *setupHost) successor(name string, mutate ...func(*Options)) *setupDaemon {
	h.t.Helper()
	s := &setupDaemon{compositionHarness: newParallelCompositionHarness(h.t), host: h, name: name, events: newShimEventRecorder()}
	s.orgID, s.registryDir = h.launcher.orgID, h.launcher.registry
	s.attestation.ControllerID = "controller-" + name
	opts := s.daemon.opts
	opts.SessionShimPendingSetup = &SessionShimPendingSetup{RegistryDir: s.registryDir, Orphan: h.orphan()}
	for _, m := range mutate {
		m(&opts)
	}
	s.daemon = New(opts)
	s.daemon.shimScope = hermeticShimScope()
	h.t.Cleanup(s.stop)
	return s
}

func (h *setupHost) orphan() sessionshim.OrphanPolicy {
	return sessionshim.OrphanPolicy{Deadline: h.deadline, TerminationGrace: 200 * time.Millisecond}
}

func (s *setupDaemon) run() {
	s.t.Helper()
	if err := s.daemon.Start(context.Background()); err != nil {
		s.t.Fatalf("%s: start: %v", s.name, err)
	}
}

// stop ends the daemon; its embedder and the carriers it held end with it.
func (s *setupDaemon) stop() {
	s.stops.Do(func() {
		_ = s.daemon.Stop(context.Background())
		s.host.mu.Lock()
		defer s.host.mu.Unlock()
		maps.DeleteFunc(s.host.open, func(_ sessionshim.Identity, owner string) bool { return owner == s.name })
	})
}

// setup is the composition an embedder installs. It opens one carrier for each
// activation it answers and closes it when told that the binding is lost.
func (s *setupDaemon) setup(mutate ...func(*SessionShimConfig)) SessionShimConfig {
	h := s.host
	var epoch sync.Mutex
	carrier := uint64(time.Now().UnixNano())
	cfg := s.composedConfig(func(context.Context, SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.revision++
		return SessionShimAdoptionBatchReceipt{
			DurableCorrelation: fmt.Appendf(nil, "batch-%d", h.revision),
			AdoptionRevision:   fmt.Sprintf("revision-%d", h.revision),
		}, nil
	})
	cfg.Orphan = h.orphan()
	cfg.CallbackTimeout = 5 * time.Second
	cfg.RequireAuthoritativeSnapshot = true
	cfg.OnSessionEvent = s.events.record
	cfg.OnSessionEventDurable = func(sessionshim.Identity, sessionshim.ControllerEvent) error { return nil }
	cfg.LineageLive = func(context.Context, sessionshim.Identity) bool { return true }
	cfg.PrepareAdoption = func(_ context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
		epoch.Lock()
		defer epoch.Unlock()
		carrier++
		return sessionshim.PreparedAdoption{
			ControllerGeneration: p.CurrentControllerGeneration + 1,
			Extensions:           shimwire.Extensions{Values: map[string]string{shimwire.ExtCarrierEpoch: fmt.Sprint(carrier)}},
			ResumeFrom:           proofResolvedResume(p),
		}, nil
	}
	cfg.OnAdoption = func(ctx context.Context, evidence SessionShimAdoptionEvidence) (SessionShimAdoptionReceipt, error) {
		if _, err := evidence.SnapshotProxy.Emit(ctx); err != nil {
			return SessionShimAdoptionReceipt{}, err
		}
		return SessionShimAdoptionReceipt{DurableCorrelation: []byte("adoption-" + evidence.Identity.Key())}, nil
	}
	cfg.OnAdoptionPublished = func(_ context.Context, p SessionShimAdoptionPublication) ([]SessionShimCarrierActivationReceipt, error) {
		receipts := make([]SessionShimCarrierActivationReceipt, 0, len(p.Carriers))
		for _, carrier := range p.Carriers {
			id := sessionshim.Identity{OrgID: carrier.OrgID, SessionID: carrier.SessionID}
			s.daemon.shims.mu.RLock()
			pending := s.daemon.shims.pendingSnapshots[id]
			s.daemon.shims.mu.RUnlock()
			h.mu.Lock()
			if owner, open := h.open[id]; open {
				h.doubled = append(h.doubled, fmt.Sprintf("%s: %s opened a carrier while %s has one", id, s.name, owner))
			}
			h.open[id] = s.name
			h.mu.Unlock()
			receipts = append(receipts, SessionShimCarrierActivationReceipt{Activation: carrier, AckSeq: pending.Seq})
		}
		return receipts, nil
	}
	cfg.OnSessionShimCarrierBindLost = func(_ context.Context, id sessionshim.Identity) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.open[id] == s.name {
			delete(h.open, id)
		}
	}
	cfg.OnTerminalEvidence = func(_ context.Context, evidence SessionShimTerminalEvidence) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.evidence[evidence.Identity] = evidence
		return nil
	}
	for _, m := range mutate {
		m(&cfg)
	}
	return cfg
}

func (s *setupDaemon) install(cfg SessionShimConfig) {
	s.t.Helper()
	if err := s.daemon.InstallSessionShimComposition(context.Background(), cfg); err != nil {
		s.t.Fatalf("%s: install: %v", s.name, err)
	}
}

func (s *setupDaemon) quarantined(id sessionshim.Identity) bool {
	return slices.ContainsFunc(s.daemon.QuarantinedSessions(), func(q sessionshim.QuarantinedSession) bool { return q.Identity() == id })
}

// requireServing proves that each session has exactly this daemon's carrier and
// still answers through it.
func (s *setupDaemon) requireServing(ids ...sessionshim.Identity) {
	s.t.Helper()
	defer func() {
		if s.t.Failed() {
			for _, id := range ids {
				s.t.Logf("%s: shim alive = %t", id, s.host.alive(id))
			}
			s.t.Logf("adopted = %v, quarantined = %+v", s.daemon.AdoptedSessionShims(), s.daemon.QuarantinedSessions())
		}
	}()
	for _, id := range ids {
		waitFor(s.t, readoptionGuard, id.String()+" to be served by "+s.name, func() bool {
			s.host.mu.Lock()
			owner := s.host.open[id]
			s.host.mu.Unlock()
			entry, err := s.daemon.adoptedShimEntry(id.OrgID, id.SessionID)
			return owner == s.name && err == nil && entry.carrierActivationResolved && entry.carrierHeld()
		})
		token := "via-" + s.name + "-" + id.SessionID
		if err := s.daemon.WriteAdoptedSessionShimInput(id.OrgID, id.SessionID, []byte(token+"\r")); err != nil {
			s.t.Fatalf("%s: write to %s: %v", s.name, id, err)
		}
		waitFor(s.t, readoptionGuard, id.String()+" to answer "+s.name, func() bool {
			out, _ := s.events.output(id)
			return strings.Contains(out, "ack:"+token)
		})
	}
	s.host.requireOneCarrierEach()
}

func (h *setupHost) requireOneCarrierEach() {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.doubled) != 0 {
		h.t.Fatalf("a session had two open carriers: %v", h.doubled)
	}
}

func (h *setupHost) requireServingWithout(s *setupDaemon, lost sessionshim.Identity) {
	h.t.Helper()
	for _, id := range h.ids {
		if id != lost {
			s.requireServing(id)
		}
	}
}

var errSetupInjected = errors.New("injected setup failure")

// TestOneFailedActivationCostsOnlyItsSession fails one session at each step
// between its shim and its carrier, first, in the middle and last. The install
// succeeds, and every other session is served at once.
func TestOneFailedActivationCostsOnlyItsSession(t *testing.T) {
	t.Parallel()
	// refuse answers the activation of every carrier but the failing one, for as
	// long as failing says so.
	refuse := func(cfg *SessionShimConfig, answer func(rest []SessionShimCarrierActivationReceipt, bad SessionShimCarrierActivation) ([]SessionShimCarrierActivationReceipt, error), failing func(string) bool) {
		publish := cfg.OnAdoptionPublished
		cfg.OnAdoptionPublished = func(ctx context.Context, p SessionShimAdoptionPublication) ([]SessionShimCarrierActivationReceipt, error) {
			bad := slices.IndexFunc(p.Carriers, func(c SessionShimCarrierActivation) bool { return failing(c.SessionID) })
			if bad < 0 {
				return publish(ctx, p)
			}
			carrier := p.Carriers[bad]
			p.Carriers = slices.Delete(slices.Clone(p.Carriers), bad, bad+1)
			receipts, err := publish(ctx, p)
			if err != nil {
				return nil, err
			}
			return answer(receipts, carrier)
		}
	}
	for _, tc := range []struct {
		name string
		at   int
		// lost sessions are quarantined; the others reconnect.
		lost bool
		// bounded failures use up time, so that the others may need a reconnect
		// on a busy machine.
		bounded bool
		fail    func(cfg *SessionShimConfig, failing func(string) bool)
	}{
		{name: "preparation refused/last", at: 2, lost: true, fail: func(cfg *SessionShimConfig, failing func(string) bool) {
			prepare := cfg.PrepareAdoption
			cfg.PrepareAdoption = func(ctx context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
				if failing(p.Identity.SessionID) {
					return sessionshim.PreparedAdoption{}, errSetupInjected
				}
				return prepare(ctx, p)
			}
		}},
		{name: "durable adoption refused/first", at: 0, lost: true, fail: func(cfg *SessionShimConfig, failing func(string) bool) {
			adopt := cfg.OnAdoption
			cfg.OnAdoption = func(ctx context.Context, e SessionShimAdoptionEvidence) (SessionShimAdoptionReceipt, error) {
				if failing(e.Identity.SessionID) {
					return SessionShimAdoptionReceipt{}, errSetupInjected
				}
				return adopt(ctx, e)
			}
		}},
		{name: "activation refused/first", at: 0, fail: func(cfg *SessionShimConfig, failing func(string) bool) {
			refuse(cfg, func(rest []SessionShimCarrierActivationReceipt, _ SessionShimCarrierActivation) ([]SessionShimCarrierActivationReceipt, error) {
				return rest, errSetupInjected
			}, failing)
		}},
		{name: "activation of all refused at once/middle", at: 1, fail: func(cfg *SessionShimConfig, failing func(string) bool) {
			publish := cfg.OnAdoptionPublished
			cfg.OnAdoptionPublished = func(ctx context.Context, p SessionShimAdoptionPublication) ([]SessionShimCarrierActivationReceipt, error) {
				if slices.ContainsFunc(p.Carriers, func(c SessionShimCarrierActivation) bool { return failing(c.SessionID) }) {
					return nil, errSetupInjected
				}
				return publish(ctx, p)
			}
		}},
		{name: "activation refused/last", at: 2, fail: func(cfg *SessionShimConfig, failing func(string) bool) {
			refuse(cfg, func(rest []SessionShimCarrierActivationReceipt, _ SessionShimCarrierActivation) ([]SessionShimCarrierActivationReceipt, error) {
				return rest, errSetupInjected
			}, failing)
		}},
		{name: "activation omitted/middle", at: 1, fail: func(cfg *SessionShimConfig, failing func(string) bool) {
			refuse(cfg, func(rest []SessionShimCarrierActivationReceipt, _ SessionShimCarrierActivation) ([]SessionShimCarrierActivationReceipt, error) {
				return rest, nil
			}, failing)
		}},
		{name: "wrong acknowledgement/last", at: 2, fail: func(cfg *SessionShimConfig, failing func(string) bool) {
			refuse(cfg, func(rest []SessionShimCarrierActivationReceipt, bad SessionShimCarrierActivation) ([]SessionShimCarrierActivationReceipt, error) {
				return append(rest, SessionShimCarrierActivationReceipt{Activation: bad, AckSeq: 1 << 40}), nil
			}, failing)
		}},
		{name: "activation hangs/first", at: 0, bounded: true, fail: func(cfg *SessionShimConfig, failing func(string) bool) {
			cfg.CallbackTimeout = time.Second
			publish := cfg.OnAdoptionPublished
			cfg.OnAdoptionPublished = func(ctx context.Context, p SessionShimAdoptionPublication) ([]SessionShimCarrierActivationReceipt, error) {
				if slices.ContainsFunc(p.Carriers, func(c SessionShimCarrierActivation) bool { return failing(c.SessionID) }) {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return publish(ctx, p)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newSetupHost(t, 3, 20*time.Second)
			s := h.successor("successor")
			h.release()
			s.run()
			bad := h.ids[tc.at]
			var mu sync.Mutex
			broken := true
			failing := func(session string) bool {
				mu.Lock()
				defer mu.Unlock()
				return broken && session == bad.SessionID
			}
			s.install(s.setup(func(cfg *SessionShimConfig) { tc.fail(cfg, failing) }))
			h.requireServingWithout(s, bad)
			for _, id := range h.ids {
				if tc.bounded || id == bad {
					continue
				}
				// Its second controller is the one the pass gave it.
				entry, err := s.daemon.adoptedShimEntry(id.OrgID, id.SessionID)
				if err != nil || entry.controller.Generation() != 2 {
					t.Fatalf("%s was not activated by the pass itself: %v", id, err)
				}
			}
			if !h.alive(bad) {
				t.Fatal("the failed attempt ended the session's process")
			}
			mu.Lock()
			broken = false
			mu.Unlock()
			if tc.lost {
				if !s.quarantined(bad) {
					t.Fatalf("%s is not quarantined", bad)
				}
				return
			}
			s.requireServing(h.ids...)
		})
	}
}

// TestSessionsRecoverWhenEveryActivationFailsForAWhile: no carrier can be
// activated during the install and the first reconnects.
func TestSessionsRecoverWhenEveryActivationFailsForAWhile(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 3, 20*time.Second)
	s := h.successor("successor")
	h.release()
	s.run()
	var mu sync.Mutex
	reconnects := map[string]int{}
	installed := false
	s.install(s.setup(func(cfg *SessionShimConfig) {
		publish := cfg.OnAdoptionPublished
		cfg.OnAdoptionPublished = func(ctx context.Context, p SessionShimAdoptionPublication) ([]SessionShimCarrierActivationReceipt, error) {
			mu.Lock()
			fail := !installed
			for _, c := range p.Carriers {
				if installed {
					reconnects[c.SessionID]++
					fail = fail || reconnects[c.SessionID] == 1
				}
			}
			mu.Unlock()
			if fail {
				return nil, errSetupInjected
			}
			return publish(ctx, p)
		}
		beat := cfg.OnCarrierActivationAcknowledged
		cfg.OnCarrierActivationAcknowledged = func(r SessionShimPublishedBatchReceipt) {
			mu.Lock()
			installed = true
			mu.Unlock()
			beat(r)
		}
	}))
	s.requireServing(h.ids...)
}

// TestAFailureOfTheWholeSetupIsTriedAgain: an error that concerns every session
// is reported, retried while the shims are held, and costs none of them.
func TestAFailureOfTheWholeSetupIsTriedAgain(t *testing.T) {
	t.Parallel()
	all := newSleepers(t)
	defer all.wait()
	all.run("batch refused", func(t *testing.T) {
		h := newSetupHost(t, 3, retryDeadline)
		s := h.successor("successor")
		h.release()
		s.run()
		calls := 0
		var shown string
		s.install(s.setup(func(cfg *SessionShimConfig) {
			batch := cfg.OnAdoptionBatch
			cfg.OnAdoptionBatch = func(ctx context.Context, b SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
				calls++
				if calls <= 2 {
					return SessionShimAdoptionBatchReceipt{}, errSetupInjected
				}
				shown = s.daemon.SessionShimDiagnostics().SetupFailure
				return batch(ctx, b)
			}
		}))
		if !strings.Contains(shown, errSetupInjected.Error()) {
			t.Fatalf("setup failure shown while it was retried = %q", shown)
		}
		if left := s.daemon.SessionShimDiagnostics().SetupFailure; left != "" {
			t.Fatalf("setup failure shown after success = %q", left)
		}
		s.requireServing(h.ids...)
	})
	all.run("registry cannot be opened", func(t *testing.T) {
		h := newSetupHost(t, 2, retryDeadline)
		s := h.successor("successor")
		h.release()
		s.run()
		away := h.launcher.registry + ".away"
		if err := os.Rename(h.launcher.registry, away); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.launcher.registry, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		// The link takes the place of the file in one step. Without a gap the
		// daemon cannot create an empty registry there.
		link := h.launcher.registry + ".link"
		if err := os.Symlink(away, link); err != nil {
			t.Fatal(err)
		}
		back := time.AfterFunc(time.Second, func() { _ = os.Rename(link, h.launcher.registry) })
		defer back.Stop()
		s.install(s.setup())
		s.requireServing(h.ids...)
	})
	all.run("first heartbeat refused", func(t *testing.T) {
		h := newSetupHost(t, 2, retryDeadline)
		s := h.successor("successor")
		h.release()
		s.run()
		// By now every carrier is open; the next install may open new ones only
		// after the embedder has heard that these are gone.
		s.setRefuseFirstProjectedHeartbeat(true)
		var refused *SessionShimFoundingRefused
		if err := s.daemon.InstallSessionShimComposition(context.Background(), s.setup()); !errors.As(err, &refused) {
			t.Fatalf("install = %v, want a founding refusal", err)
		}
		s.install(s.setup())
		s.requireServing(h.ids...)
	})
	all.run("the caller installs another configuration", func(t *testing.T) {
		h := newSetupHost(t, 2, setupDeadline)
		s := h.successor("successor")
		h.release()
		s.run()
		calls := 0
		err := s.daemon.InstallSessionShimComposition(context.Background(), s.setup(func(cfg *SessionShimConfig) {
			// Slow enough that the first session is no longer renewed when the
			// pass ends: only a new hold can keep it until the next install.
			prepare := cfg.PrepareAdoption
			cfg.PrepareAdoption = func(ctx context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
				time.Sleep(setupDeadline * 3 / 8)
				return prepare(ctx, p)
			}
			cfg.OnAdoptionBatch = func(context.Context, SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
				calls++
				return SessionShimAdoptionBatchReceipt{}, errSetupInjected
			}
			cfg.RetryInstallFailure = func(err error) bool { return !errors.Is(err, errSetupInjected) }
		}))
		if !errors.Is(err, errSetupInjected) || calls != 1 {
			t.Fatalf("install = %v after %d attempts, want the injected failure at once", err, calls)
		}
		time.Sleep(setupDeadline * 5 / 4)
		h.requireAlive("between two installs")
		for _, id := range h.ids {
			if s.daemon.passGeneration(id) == 0 {
				t.Fatalf("the failed pass did not record its controller of %s", id)
			}
		}
		if got := s.daemon.SessionShimOccupancy(); got != len(h.ids) {
			t.Fatalf("occupancy between two installs = %d, want %d", got, len(h.ids))
		}
		s.install(s.setup())
		s.requireServing(h.ids...)
	})
}

// TestSessionsAreHeldForALateSetup installs the setup within the orphan deadline
// and long after it.
func TestSessionsAreHeldForALateSetup(t *testing.T) {
	t.Parallel()
	all := newSleepers(t)
	defer all.wait()
	for _, tc := range []struct {
		name string
		at   float64
	}{{"within the deadline", 0.4}, {"after the deadline", 1.5}} {
		all.run(tc.name, func(t *testing.T) {
			h := newSetupHost(t, 3, setupDeadline)
			s := h.successor("successor")
			s.mu.Lock()
			s.registerBlockFor = 300 * time.Millisecond
			s.mu.Unlock()
			h.release()
			heldFirst := make(chan bool, 1)
			go func() {
				for len(s.registrations()) == 0 {
					time.Sleep(time.Millisecond)
				}
				heldFirst <- s.daemon.sessionShimHoldPending()
			}()
			s.run()
			if !<-heldFirst {
				t.Fatal("the registration went out before the sessions were held")
			}
			h.past(tc.at)
			h.requireAlive("before the setup")
			held := 0
			for _, handle := range s.daemon.sessionShimHandles() {
				if handle.Held {
					held++
				}
			}
			if held != len(h.ids) || s.daemon.SessionShimOccupancy() != len(h.ids) {
				t.Fatalf("held sessions listed = %d, occupancy = %d, want %d", held, s.daemon.SessionShimOccupancy(), len(h.ids))
			}
			s.install(s.setup())
			s.requireServing(h.ids...)
			if s.daemon.sessionShimHoldPending() {
				t.Fatal("the hold outlived the setup")
			}
		})
	}
}

// TestASessionThatCannotBeHeldAtFirstIsHeldLater starts the daemon while the
// shims still have their old controller, so that no first hold can be placed.
func TestASessionThatCannotBeHeldAtFirstIsHeldLater(t *testing.T) {
	t.Parallel()
	all := newSleepers(t)
	defer all.wait()
	// Room for a host that stands still for a few seconds between two renewals.
	const deadline = 2 * setupDeadline
	start := func(t *testing.T, unanswered bool) (*setupHost, *setupDaemon) {
		h := newSetupHost(t, 3, deadline)
		s := h.successor("successor")
		if unanswered {
			defer h.hideSockets()()
		}
		s.run()
		if got := pendingCount(s.daemon); got != 0 {
			t.Fatalf("%d sessions are held although their controller is attached", got)
		}
		return h, s
	}
	for name, unanswered := range map[string]bool{"refused": false, "not answered": true} {
		all.run(name, func(t *testing.T) {
			h, s := start(t, unanswered)
			h.release()
			h.past(1.5)
			h.requireAlive("before the setup")
			s.install(s.setup())
			s.requireServing(h.ids...)
		})
	}
	all.run("a slow setup right after the release", func(t *testing.T) {
		h, s := start(t, false)
		s.daemon.currentSessionShimHold().stopRenewing()
		h.release()
		s.install(s.setup(func(cfg *SessionShimConfig) {
			prepare := cfg.PrepareAdoption
			cfg.PrepareAdoption = func(ctx context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
				time.Sleep(deadline * 3 / 8)
				return prepare(ctx, p)
			}
		}))
		s.requireServing(h.ids...)
	})
}

// TestAHoldEndsWithoutASetup covers every end of a hold but an install.
func TestAHoldEndsWithoutASetup(t *testing.T) {
	t.Parallel()
	all := newSleepers(t)
	defer all.wait()
	ended := func(h *setupHost) func() bool {
		return func() bool { return !slices.ContainsFunc(h.ids, h.alive) }
	}
	all.run("at its limit, with a reason", func(t *testing.T) {
		h := newSetupHost(t, 2, setupDeadline)
		limit := func(o *Options) { o.SessionShimPendingSetup.HoldLimit = 2 * setupDeadline }
		first := h.successor("first", limit)
		h.release()
		first.run()
		h.past(1.5)
		h.requireAlive("under the first daemon")
		first.stop()
		// The limit counts from the loss of the last controller, so another
		// daemon does not start it anew.
		second := h.successor("second", limit)
		second.run()
		ends := second.daemon.announcedSessionShimSetup().ends
		waitFor(t, readoptionGuard, "the limit to end the sessions", ended(h))
		if now := time.Now(); !now.Before(ends) {
			t.Fatalf("sessions ended %v after the second daemon's own limit", now.Sub(ends))
		}
		shown := second.daemon.SessionShimDiagnostics().Ended
		if len(shown) != len(h.ids) || !strings.Contains(shown[0].Reason, "16s") {
			t.Fatalf("ended sessions shown = %+v", shown)
		}
		select {
		case <-second.daemon.currentSessionShimHold().done:
		case <-time.After(readoptionGuard):
			t.Fatal("the daemon still renews although nothing is held after the limit")
		}
		second.install(second.setup())
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, id := range h.ids {
			if got := h.evidence[id].EndReason; got != shown[0].Reason {
				t.Fatalf("%s: reason in the terminal evidence = %q, want %q", id, got, shown[0].Reason)
			}
		}
	})
	all.run("at its limit during a failing install", func(t *testing.T) {
		h := newSetupHost(t, 2, setupDeadline)
		s := h.successor("successor", func(o *Options) { o.SessionShimPendingSetup.HoldLimit = setupDeadline + time.Second })
		h.release()
		s.run()
		ends := s.daemon.announcedSessionShimSetup().ends
		if err := s.daemon.InstallSessionShimComposition(context.Background(), s.setup(func(cfg *SessionShimConfig) {
			cfg.OnAdoptionBatch = func(context.Context, SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
				time.Sleep(time.Until(ends))
				return SessionShimAdoptionBatchReceipt{}, errSetupInjected
			}
			cfg.CallbackTimeout = 2 * setupDeadline
		})); !errors.Is(err, errSetupInjected) {
			t.Fatalf("install = %v, want the injected failure", err)
		}
		waitFor(t, readoptionGuard, "the limit to end the sessions", ended(h))
		if shown := s.daemon.SessionShimDiagnostics().Ended; len(shown) != len(h.ids) {
			t.Fatalf("ended sessions shown = %+v", shown)
		}
	})
	all.run("when abandoned", func(t *testing.T) {
		h := newSetupHost(t, 2, setupDeadline)
		s := h.successor("successor")
		h.release()
		s.run()
		h.past(1.5)
		h.requireAlive("before the setup is abandoned")
		s.daemon.AbandonSessionShimSetup("no organization is configured")
		s.daemon.AbandonSessionShimSetup("again")
		if got := s.daemon.SessionShimOccupancy(); got != 0 {
			t.Fatalf("occupancy after the setup was abandoned = %d", got)
		}
		waitFor(t, readoptionGuard, "the ordinary deadline to end the sessions", ended(h))
	})
	all.run("never when nothing was announced", func(t *testing.T) {
		h := newSetupHost(t, 1, 2*time.Second)
		s := h.successor("successor", func(o *Options) { o.SessionShimPendingSetup = nil })
		h.release()
		s.run()
		s.daemon.AbandonSessionShimSetup("nothing to abandon")
		if s.daemon.sessionShimHoldPending() {
			t.Fatal("sessions are held although no setup was announced")
		}
		waitFor(t, readoptionGuard, "the ordinary deadline to end the session", ended(h))
	})
	all.run("not by a stop", func(t *testing.T) {
		h := newSetupHost(t, 2, setupDeadline)
		first := h.successor("first")
		h.release()
		first.run()
		h.past(1.5)
		first.stop()
		second := h.successor("second")
		second.run()
		second.install(second.setup())
		second.requireServing(h.ids...)
	})
}

// TestAnOlderDaemonDoesNotTakeSessionsBack lets a daemon that could not hold any
// session at first ask again when a newer daemon holds them all.
func TestAnOlderDaemonDoesNotTakeSessionsBack(t *testing.T) {
	t.Parallel()
	all := newSleepers(t)
	defer all.wait()
	for name, again := range map[string]func(*Daemon, *sessionShimSuccessorHold){
		"next renewal": func(_ *Daemon, hold *sessionShimSuccessorHold) {
			hold.holdAll(hold.takeUnplaced(false), true)
		},
		"after a failed setup": func(d *Daemon, hold *sessionShimSuccessorHold) {
			d.holdReleasedSessionShims(hold.cfg, true)
		},
	} {
		all.run(name, func(t *testing.T) {
			h := newSetupHost(t, 3, setupDeadline)
			older, newer := h.successor("older"), h.successor("newer")
			older.run()
			hold := older.daemon.currentSessionShimHold()
			hold.stopRenewing()
			h.release()
			newer.run()
			again(older.daemon, hold)
			hold = older.daemon.currentSessionShimHold()
			if got := pendingCount(older.daemon); got != 0 || !hold.isSuperseded() {
				t.Fatalf("the older daemon holds %d sessions, superseded = %v", got, hold.isSuperseded())
			}
			older.stop()
			h.past(1.5)
			h.requireAlive("after the older daemon stopped")
			newer.install(newer.setup())
			newer.requireServing(h.ids...)
		})
	}
}

// TestAReasonSurvivesALaterHold covers a session whose shim is already ending,
// or gone, when the daemon asks for it once more, as it does after another
// failed attempt of the setup.
func TestAReasonSurvivesALaterHold(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 1, 20*time.Second)
	s := h.successor("successor")
	h.release()
	s.run()
	registry, err := sessionshim.NewRegistry(h.launcher.registry)
	if err != nil {
		t.Fatal(err)
	}
	record, err := registry.Get(h.ids[0])
	if err != nil {
		t.Fatal(err)
	}
	const reason = "This session was ended for a test."
	hold := s.daemon.currentSessionShimHold()
	if err := hold.cancelHeld(record, hold.options(record).HolderGeneration, reason); err != nil {
		t.Fatalf("end the held session: %v", err)
	}
	shown := func(when string) {
		t.Helper()
		if got := s.daemon.SessionShimDiagnostics().Ended; len(got) != 1 || got[0].Reason != reason {
			t.Fatalf("%s: ended sessions shown = %+v, want the first reason", when, got)
		}
	}
	// The shim refuses this one, or is gone already.
	if err := hold.cancelHeld(record, 0, "This is not the reason."); err == nil {
		t.Fatal("a session that is ending was ended again")
	}
	waitFor(t, readoptionGuard, "the session to end", func() bool { return !h.alive(h.ids[0]) })
	// Its record was read before that, so it is asked for and does not answer.
	hold.holdAll([]sessionshim.Record{record}, true)
	if held := pendingCount(s.daemon); held != 0 {
		t.Fatalf("%d ended session(s) are held", held)
	}
	shown("after another hold")
	if err := hold.cancelHeld(record, 0, "This is not the reason either."); err == nil {
		t.Fatal("a session that has ended was ended again")
	}
	shown("after another attempt to end it")
}

// TestAnUnansweredStopLeavesNoReason stops a held session whose shim cannot be
// reached. The session goes on, so nothing may say that it was ended.
func TestAnUnansweredStopLeavesNoReason(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 1, 20*time.Second)
	s := h.successor("successor")
	h.release()
	s.run()
	restore := h.hideSockets()
	pending, err := s.daemon.cancelPendingSessionShim(h.ids[0].SessionID)
	restore()
	if !pending || err == nil {
		t.Fatalf("stop = %v, %v; want a failure for a held session", pending, err)
	}
	ended := func(when string) {
		t.Helper()
		if shown := s.daemon.SessionShimDiagnostics().Ended; len(shown) != 0 {
			t.Fatalf("%s: shown as ended = %+v", when, shown)
		}
	}
	ended("while it is held")
	s.install(s.setup())
	s.requireServing(h.ids...)
	ended("when it is served")
	if files, err := os.ReadDir(filepath.Join(h.launcher.registry, sessionShimEndReasonDir)); err != nil || len(files) != 0 {
		t.Fatalf("reasons kept for a served session: %v, %v", files, err)
	}
}

// TestARestartDuringTheRecoveryLosesNothing stops the daemon while every session
// waits for its carrier; the next one takes them all.
func TestARestartDuringTheRecoveryLosesNothing(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 3, 15*time.Second)
	first := h.successor("first")
	h.release()
	first.run()
	first.install(first.setup(func(cfg *SessionShimConfig) {
		cfg.OnAdoptionPublished = func(context.Context, SessionShimAdoptionPublication) ([]SessionShimCarrierActivationReceipt, error) {
			return nil, errSetupInjected
		}
	}))
	first.stop()
	h.requireAlive("after the second restart")
	second := h.successor("second")
	second.run()
	second.install(second.setup())
	second.requireServing(h.ids...)
}

// TestNoDeadlineEndsASessionDuringASlowFailingInstall: the pass takes longer than
// one orphan deadline before it reaches the last session, and then fails. What
// is left of that session's deadline at this moment is what the pass kept alive.
func TestNoDeadlineEndsASessionDuringASlowFailingInstall(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 3, setupDeadline)
	s := h.successor("successor")
	h.release()
	s.run()
	err := s.daemon.InstallSessionShimComposition(context.Background(), s.setup(func(cfg *SessionShimConfig) {
		prepare := cfg.PrepareAdoption
		cfg.PrepareAdoption = func(ctx context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
			// Three of these outlast a deadline. One alone must leave time: a shim
			// answers no renewal while its own preparation runs.
			time.Sleep(setupDeadline * 3 / 8)
			return prepare(ctx, p)
		}
		cfg.OnAdoptionBatch = func(context.Context, SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
			return SessionShimAdoptionBatchReceipt{}, errSetupInjected
		}
		cfg.RetryInstallFailure = func(error) bool { return false }
	}))
	if !errors.Is(err, errSetupInjected) {
		t.Fatalf("install = %v, want the injected failure", err)
	}
	h.requireAlive("right after the failed install")
	s.install(s.setup())
	s.requireServing(h.ids...)
}

// TestAFailedInstallLeavesANewerDaemonsSessionsAlone: a second daemon takes the
// sessions over while the first one's install fails.
func TestAFailedInstallLeavesANewerDaemonsSessionsAlone(t *testing.T) {
	t.Parallel()
	h := newSetupHost(t, 2, setupDeadline)
	older, newer := h.successor("older"), h.successor("newer")
	h.release()
	older.run()
	var once sync.Once
	_ = older.daemon.InstallSessionShimComposition(context.Background(), older.setup(func(cfg *SessionShimConfig) {
		batch := cfg.OnAdoptionBatch
		cfg.OnAdoptionBatch = func(ctx context.Context, b SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
			err := error(nil)
			once.Do(func() {
				newer.run()
				newer.install(newer.setup())
				err = errSetupInjected
			})
			if err != nil {
				return SessionShimAdoptionBatchReceipt{}, err
			}
			return batch(ctx, b)
		}
	}))
	if owned := older.daemon.AdoptedSessionShims(); len(owned) != 0 {
		t.Fatalf("the older daemon took %v back", owned)
	}
	newer.requireServing(h.ids...)
}
