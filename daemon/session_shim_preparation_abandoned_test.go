package daemon

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// TestReadoptionReportsAbandonedPreparation models an authority that keeps each
// reservation until it is activated or reported abandoned, and refuses any
// other ask meanwhile. The first adoption is refused, so the retry succeeds only
// if the abandoned preparation was named exactly, and before the next ask.
func TestReadoptionReportsAbandonedPreparation(t *testing.T) {
	t.Parallel()
	f := newReadoptIsolationFixture(t, SessionShimReadoptionPolicy{Attempts: 2, Backoff: 10 * time.Millisecond})
	d := f.daemon
	id := f.ids[0]
	entry := f.entry(t, id)
	hello := entry.controller.Hello()

	var (
		mu        sync.Mutex
		reserved  uint64
		first     uint64
		abandoned []SessionShimAbandonedPreparation
		refused   bool
	)
	prepare := d.opts.SessionShim.PrepareAdoption
	d.opts.SessionShim.PrepareAdoption = func(ctx context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
		mu.Lock()
		defer mu.Unlock()
		if reserved != 0 {
			return sessionshim.PreparedAdoption{}, errors.New("an earlier reservation is still held")
		}
		prepared, err := prepare(ctx, p)
		if err == nil {
			reserved = f.probe.carrierEpoch.Load()
			if first == 0 {
				first = reserved
			}
		}
		return prepared, err
	}
	adopt := d.opts.SessionShim.OnAdoption
	d.opts.SessionShim.OnAdoption = func(ctx context.Context, evidence SessionShimAdoptionEvidence) (SessionShimAdoptionReceipt, error) {
		mu.Lock()
		refuse := !refused
		refused = true
		mu.Unlock()
		if refuse {
			return SessionShimAdoptionReceipt{}, errors.New("adoption refused")
		}
		return adopt(ctx, evidence)
	}
	d.opts.SessionShim.OnAdoptionPreparationAbandoned = func(ctx context.Context, a SessionShimAbandonedPreparation) {
		if ctx.Err() != nil {
			t.Error("hook ran on an expired context")
		}
		// Proves the hook runs off the publication barrier.
		d.shims.publicationMu.Lock()
		defer d.shims.publicationMu.Unlock()
		mu.Lock()
		defer mu.Unlock()
		abandoned = append(abandoned, a)
		if a.CarrierEpoch == reserved {
			reserved = 0
		}
	}
	d.refreshSessionShimIdentity()

	generation := entry.controller.Generation()
	f.loseCarrier(t, id)
	waitFor(t, readoptionGuard, "the retry to re-adopt after the abandoned preparation", func() bool {
		return f.readopted(id, generation)
	})
	mu.Lock()
	defer mu.Unlock()
	if len(abandoned) != 1 {
		t.Fatalf("abandoned preparations = %+v, want exactly one", abandoned)
	}
	want := SessionShimAbandonedPreparation{
		Identity: id, ShimID: hello.ShimID, ProcessEpoch: hello.ProcessEpoch,
		CarrierEpoch: first, State: SessionShimPreparationFreshCandidate, AdoptionAttempted: true,
	}
	if abandoned[0] != want {
		t.Fatalf("abandoned = %+v, want %+v", abandoned[0], want)
	}
}

// TestCommittedAdoptionIsNeverReportedAbandoned pins the boundary: once
// OnAdoption succeeds the candidate is consumed, and a refused batch must leave
// it recoverable instead of inviting the authority to dispose of it.
func TestCommittedAdoptionIsNeverReportedAbandoned(t *testing.T) {
	t.Parallel()
	f := newReadoptIsolationFixture(t, SessionShimReadoptionPolicy{Attempts: 2, Backoff: 10 * time.Millisecond})
	d := f.daemon
	id := f.ids[0]
	var refuse sync.Once
	commit := d.opts.SessionShim.OnAdoptionBatch
	d.opts.SessionShim.OnAdoptionBatch = func(ctx context.Context, batch SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
		var err error
		refuse.Do(func() { err = errors.New("batch refused") })
		if err != nil {
			return SessionShimAdoptionBatchReceipt{}, err
		}
		return commit(ctx, batch)
	}
	d.opts.SessionShim.OnAdoptionPreparationAbandoned = func(_ context.Context, a SessionShimAbandonedPreparation) {
		t.Errorf("committed adoption reported abandoned: %+v", a)
	}
	d.refreshSessionShimIdentity()
	generation := f.entry(t, id).controller.Generation()
	f.loseCarrier(t, id)
	waitFor(t, readoptionGuard, "the session to re-adopt after the refused batch", func() bool {
		return f.readopted(id, generation)
	})
}

// TestLaunchReportsAbandonedPreparation pins the same report on the launch path.
func TestLaunchReportsAbandonedPreparation(t *testing.T) {
	t.Parallel()
	f := newReadoptIsolationFixture(t, SessionShimReadoptionPolicy{Disabled: true})
	d := f.daemon
	d.opts.SessionShim.OnAdoption = func(context.Context, SessionShimAdoptionEvidence) (SessionShimAdoptionReceipt, error) {
		return SessionShimAdoptionReceipt{}, errors.New("carrier refused")
	}
	var abandoned []SessionShimAbandonedPreparation
	d.opts.SessionShim.OnAdoptionPreparationAbandoned = func(_ context.Context, a SessionShimAbandonedPreparation) {
		abandoned = append(abandoned, a)
	}
	d.refreshSessionShimIdentity()
	if _, err := d.spawner.AcceptWork(f.interactiveSpec("abandoned-launch")); err == nil {
		t.Fatal("refused launch succeeded")
	}
	if len(abandoned) != 1 || abandoned[0].Identity != f.identity("abandoned-launch") ||
		abandoned[0].CarrierEpoch != f.probe.carrierEpoch.Load() || abandoned[0].ShimID == "" {
		t.Fatalf("abandoned preparations = %+v, want the launch's own", abandoned)
	}
}

// TestReadoptionPreparationCrossesOnlyTheFailedActivationFence pins each reason
// the fence can be raised against the one that permits a re-adoption.
func TestReadoptionPreparationCrossesOnlyTheFailedActivationFence(t *testing.T) {
	t.Parallel()
	f := newReadoptIsolationFixture(t, SessionShimReadoptionPolicy{Disabled: true})
	d := f.daemon
	adopted := f.entry(t, f.ids[1])
	failed := f.entry(t, f.ids[0])
	hello := adopted.controller.Hello()
	evidence := sessionshim.AdoptionPreparation{
		Identity: f.ids[1], ShimID: hello.ShimID, ProcessEpoch: hello.ProcessEpoch, SelectedVersion: shimwire.V3,
	}
	for _, tc := range []struct {
		name    string
		arrange func(*sessionshim.AdoptionPreparation)
		allowed bool
	}{
		{name: "failed activation only", allowed: true, arrange: func(*sessionshim.AdoptionPreparation) {}},
		{name: "ordinary pending heartbeat", arrange: func(*sessionshim.AdoptionPreparation) { clear(d.shims.failedActivations) }},
		{name: "unclassified failure", arrange: func(*sessionshim.AdoptionPreparation) { d.shims.unclassifiedPublicationFailure = true }},
		{name: "proof readiness withdrawn too", arrange: func(*sessionshim.AdoptionPreparation) { d.withdrawSessionShimProofV2Readiness() }},
		{name: "another incarnation", arrange: func(p *sessionshim.AdoptionPreparation) { p.ProcessEpoch++ }},
		{name: "session not adopted", arrange: func(p *sessionshim.AdoptionPreparation) { p.Identity = f.identity("unknown") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d.lowerSessionShimReadinessFence()
			d.shims.unclassifiedPublicationFailure = false
			if !d.noteFailedSessionShimActivation(f.ids[0], failed.controller) {
				t.Fatal("failed activation was not recorded")
			}
			d.sessionShimReadinessWithdrawn.Store(true)
			input := evidence
			tc.arrange(&input)
			_, err := d.prepareSessionShimReadoption(context.Background(), "host-readopt-isolation", input)
			if tc.allowed && err != nil {
				t.Fatalf("re-adoption preparation refused: %v", err)
			}
			if !tc.allowed && !errors.Is(err, errSessionShimRecoveryHeartbeatPending) {
				t.Fatalf("error = %v, want the recovery heartbeat refusal", err)
			}
			if _, err := d.prepareSessionShimAdoption(context.Background(), "host-readopt-isolation", input); !errors.Is(err, errSessionShimRecoveryHeartbeatPending) {
				t.Fatalf("launch preparation error = %v, want the recovery heartbeat refusal", err)
			}
		})
	}
}

// TestTerminalProofOfAFailedActivationStillNeedsItsHeartbeat covers the case the
// early release creates: the failed scope's revision is already acknowledged
// when terminal proof resolves it, and another scope beats first.
func TestTerminalProofOfAFailedActivationStillNeedsItsHeartbeat(t *testing.T) {
	t.Parallel()
	f := newReadoptIsolationFixture(t, SessionShimReadoptionPolicy{Disabled: true})
	d := f.daemon
	const other = "other-org"
	enableHostedFullHostFramesForTest(t, d, other)
	entry := f.entry(t, f.ids[0])
	d.shims.publicationMu.Lock()
	d.latchSessionShimPublicationFailure(d.noteFailedSessionShimActivation(f.ids[0], entry.controller))
	d.beginSessionShimRecoveryHeartbeatBarrier()
	d.sessionShimReadinessWithdrawn.Store(true)
	d.shims.publicationMu.Unlock()

	hello := entry.controller.Hello()
	batch := SessionShimAdoptionBatch{OrgID: f.orgID, Tombstoned: []SessionShimTerminalEvidence{{Tombstone: sessionshim.Tombstone{
		OrgID: f.orgID, SessionID: f.ids[0].SessionID, ShimID: hello.ShimID,
		ProcessEpoch: hello.ProcessEpoch, GroupReaped: true,
	}}}}
	if err := d.retainRepublishedSessionShimReceipt(f.orgID, batch,
		SessionShimAdoptionBatchReceipt{AdoptionRevision: "terminal-revision"}); err != nil {
		t.Fatal(err)
	}
	projection, err := d.SessionShimHeartbeatProjection(other)
	if err != nil {
		t.Fatal(err)
	}
	d.AcknowledgeSessionShimRecoveryHeartbeat(other, projection)
	if d.State() != StateRecovering || d.spawner.IsAccepting() {
		t.Fatal("another scope's heartbeat reopened admission before the terminal revision was acknowledged")
	}
	f.acknowledge(t)
	if d.State() != StateRunning || !d.spawner.IsAccepting() {
		t.Fatalf("terminal heartbeat did not reopen: state=%s", d.State())
	}
}

// TestRefusedReadoptionReportsAbandonedPreparation pins the report for a
// re-adoption that was prepared and then turned away at the publication latch.
func TestRefusedReadoptionReportsAbandonedPreparation(t *testing.T) {
	t.Parallel()
	f := newReadoptIsolationFixture(t, SessionShimReadoptionPolicy{Attempts: 1, Backoff: 50 * time.Millisecond})
	d := f.daemon
	abandoned := make(chan SessionShimAbandonedPreparation, 64)
	d.opts.SessionShim.OnAdoptionPreparationAbandoned = func(_ context.Context, a SessionShimAbandonedPreparation) {
		select {
		case abandoned <- a:
		default:
		}
	}
	d.refreshSessionShimIdentity()
	d.shims.publicationMu.Lock()
	d.latchSessionShimPublicationFailure(false)
	d.shims.publicationMu.Unlock()
	epoch := f.probe.carrierEpoch.Load() + 1
	f.loseCarrier(t, f.ids[0])
	select {
	case got := <-abandoned:
		if got.Identity != f.ids[0] || got.CarrierEpoch != epoch || got.AdoptionAttempted {
			t.Fatalf("abandoned = %+v, want %s at carrier epoch %d with no adoption attempted", got, f.ids[0], epoch)
		}
	case <-time.After(readoptionGuard):
		t.Fatal("the refused re-adoption never reported its preparation abandoned")
	}
}

// TestFailedActivationWithNothingStagedStillReadopts covers the consumer that is
// not parked on a staged Snapshot when its activation fails: it sees only its
// own stream end, which must still lead to the repair and not to quarantine.
func TestFailedActivationWithNothingStagedStillReadopts(t *testing.T) {
	t.Parallel()
	f := newReadoptIsolationFixture(t, SessionShimReadoptionPolicy{Attempts: 2, Backoff: 10 * time.Millisecond})
	d := f.daemon
	id := f.ids[0]
	entry := f.entry(t, id)
	d.shims.publicationMu.Lock()
	d.latchSessionShimPublicationFailure(d.noteFailedSessionShimActivation(id, entry.controller))
	d.beginSessionShimRecoveryHeartbeatBarrier()
	d.sessionShimReadinessWithdrawn.Store(true)
	d.shims.publicationMu.Unlock()
	_ = entry.controller.Close()
	waitFor(t, readoptionGuard, "the session to re-adopt", func() bool {
		if q := d.QuarantinedSessions(); len(q) != 0 {
			t.Fatalf("quarantined = %+v, want a re-adoption", q)
		}
		return f.readopted(id, entry.controller.Generation())
	})
}

// loseFirstAdoptedReply fronts the fixture's shim with a socket that forwards
// the first handshake up to the shim's committed Adopted reply and then hangs
// up, so the controller must dial again against a generation that has moved.
// Every later connection passes through untouched. The returned count is how
// many replies were lost.
func (f *readoptFixture) loseFirstAdoptedReply(t *testing.T) func() int {
	t.Helper()
	record, err := f.registry.Get(f.id)
	if err != nil {
		t.Fatal(err)
	}
	target, path := record.SocketPath, filepath.Join(f.dir, "lost-reply.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu   sync.Mutex
		lost int
		wg   sync.WaitGroup
	)
	loseReply := func(client, shim net.Conn, atLoss func()) error {
		fromShim, fromClient := shimwire.NewReader(shim), shimwire.NewReader(client)
		hello, err := fromShim.Read()
		if err != nil {
			return err
		}
		if err := shimwire.NewWriter(client).WriteMessage(hello); err != nil {
			return err
		}
		welcome, err := fromClient.Read()
		if errors.Is(err, io.EOF) {
			return nil // It only asked whether the shim answers.
		}
		if err != nil {
			return err
		}
		atLoss()
		if err := shimwire.NewWriter(shim).WriteMessage(welcome); err != nil {
			return err
		}
		reply, err := fromShim.Read()
		if err != nil {
			return err
		}
		if reply.Type != shimwire.TypeAdopted {
			return errors.New("the shim did not commit the first Welcome")
		}
		mu.Lock()
		lost++
		mu.Unlock()
		return nil
	}
	serve := func(client net.Conn, lose *atomic.Bool) {
		defer client.Close() //nolint:errcheck
		shim, err := net.Dial("unix", target)
		if err != nil {
			t.Errorf("dial the shim: %v", err)
			return
		}
		defer shim.Close() //nolint:errcheck
		if lose.Load() {
			if err := loseReply(client, shim, func() { lose.Store(false) }); err != nil {
				t.Errorf("lose the first reply: %v", err)
			}
			return
		}
		done := make(chan struct{}, 2)
		for _, pair := range [][2]net.Conn{{client, shim}, {shim, client}} {
			go func() {
				_, _ = io.Copy(pair[0], pair[1])
				done <- struct{}{}
			}()
		}
		<-done
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		var lose atomic.Bool
		lose.Store(true)
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(client, &lose)
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		wg.Wait()
	})
	record.SocketPath = path
	record.SocketDevice, record.SocketInode = socketDeviceInode(t, path)
	if err := f.registry.Put(record); err != nil {
		t.Fatal(err)
	}
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return lost
	}
}

// TestSupersededPreparationIsReportedOnlyForAReadoption loses the Adopted reply
// after the shim commits, so one pass prepares the same session again. A
// re-adoption names the first preparation before it asks again. The startup pass
// adopts the session the same way and reports nothing, as the hook documents.
func TestSupersededPreparationIsReportedOnlyForAReadoption(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *readoptFixture, adoptedShim) *Daemon
		// reported says whether every preparation but the last is reported. On a busy
		// machine there can be more than two.
		reported bool
	}{
		{"startup", func(t *testing.T, f *readoptFixture, _ adoptedShim) *Daemon {
			cfg := f.daemon.opts.SessionShim
			cfg.EnableAdoption = true
			d := New(Options{SkipRegistration: true, SessionShim: cfg})
			t.Cleanup(d.ReleaseAdoptedSessionShims)
			if err := d.adoptSessionShims(context.Background()); err != nil {
				t.Fatalf("startup adoption: %v", err)
			}
			return d
		}, false},
		{"re-adoption", func(t *testing.T, f *readoptFixture, lost adoptedShim) *Daemon {
			if got := f.daemon.readoptSessionShimAfterControllerLoss(f.id, lost, 3); got != readoptionSucceeded {
				t.Fatalf("disposition = %d, want readoptionSucceeded", got)
			}
			return f.daemon
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu        sync.Mutex
				asked     []shimwire.Generation
				abandoned []SessionShimAbandonedPreparation
			)
			want := func(superseded int) int {
				if tc.reported {
					return superseded
				}
				return 0
			}
			f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
				prepare: func(_ context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
					mu.Lock()
					defer mu.Unlock()
					if len(abandoned) != want(len(asked)) {
						t.Errorf("abandoned before ask %d = %d, want %d", len(asked)+1, len(abandoned), want(len(asked)))
					}
					asked = append(asked, p.CurrentControllerGeneration)
					return sessionshim.PreparedAdoption{}, nil
				},
			})
			f.daemon.opts.SessionShim.OnAdoptionPreparationAbandoned = func(_ context.Context, a SessionShimAbandonedPreparation) {
				mu.Lock()
				defer mu.Unlock()
				abandoned = append(abandoned, a)
			}
			f.daemon.refreshSessionShimIdentity()
			lost := f.lostEntry(t)
			f.waitForOrphanArmed(t, readoptionGuard)
			replies := f.loseFirstAdoptedReply(t)

			d := tc.run(t, f, lost)
			if _, err := d.adoptedShimEntry(f.id.OrgID, f.id.SessionID); err != nil {
				t.Fatalf("the session was not adopted: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if replies() != 1 || len(asked) < 2 || asked[1] <= asked[0] {
				t.Fatalf("lost replies=%d preparations=%v, want one lost reply and a second ask at a higher generation", replies(), asked)
			}
			if len(abandoned) != want(len(asked)-1) {
				t.Fatalf("prepare=%d abandoned=%d, want %d: %+v", len(asked), len(abandoned), want(len(asked)-1), abandoned)
			}
		})
	}
}

// TestSlowAbandonedPreparationHookStaysInsideTheAttempt pins that a hook which
// uses all the time it is given cannot push the next attempt past the shim's
// orphan deadline. Nothing extends that deadline between fixed attempts, so the
// hook has to fit inside the attempt it reports on.
func TestSlowAbandonedPreparationHookStaysInsideTheAttempt(t *testing.T) {
	// Roomy for a slow second dial. An unbounded hook would take the whole
	// callback timeout and miss it; one that merely overruns is caught by the
	// time it was given.
	const orphanDeadline, callbackTimeout = 15 * time.Second, 30 * time.Second
	var hooked sync.Once
	ran := make(chan time.Duration, 1)
	given := make(chan time.Duration, 1)
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
		policy: SessionShimReadoptionPolicy{Attempts: 2, Backoff: 500 * time.Millisecond, AttemptTimeout: 2 * time.Second},
		orphan: sessionshim.OrphanPolicy{Deadline: orphanDeadline, TerminationGrace: 200 * time.Millisecond},
		prepare: func(context.Context, SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
			return sessionshim.PreparedAdoption{}, nil
		},
		adoption: func(ctx context.Context, attempt int) error {
			if attempt == 1 {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		},
	})
	f.daemon.opts.SessionShim.CallbackTimeout = callbackTimeout
	f.daemon.opts.SessionShim.OnAdoptionPreparationAbandoned = func(ctx context.Context, _ SessionShimAbandonedPreparation) {
		hooked.Do(func() {
			start := time.Now()
			if deadline, ok := ctx.Deadline(); ok {
				given <- deadline.Sub(start)
			}
			<-ctx.Done()
			ran <- time.Since(start)
		})
	}
	f.daemon.refreshSessionShimIdentity()
	if window := f.daemon.sessionShimConfig().readoption().WorstCaseWindow(); window >= orphanDeadline {
		t.Fatalf("window = %s, want one inside the orphan deadline", window)
	}
	lost := f.lostEntry(t)
	start := time.Now()
	got := f.daemon.readoptSessionShimAfterControllerLoss(f.id, lost, 0)
	if got != readoptionSucceeded {
		t.Fatalf("disposition = %d after %s, want readoptionSucceeded: the hook outlasted the orphan deadline", got, time.Since(start))
	}
	select {
	case spent := <-ran:
		if spent < 100*time.Millisecond {
			t.Fatalf("the hook was given %s after an attempt that used its whole bound, want usable time", spent)
		}
	default:
		t.Fatal("the abandoned preparation was never reported")
	}
	// An attempt that used its whole bound leaves the hook its reserve, no more.
	reserve := f.daemon.sessionShimConfig().abandonedPreparationReserve()
	select {
	case got := <-given:
		if got > reserve {
			t.Fatalf("the hook was given %s, want at most the reserved %s", got, reserve)
		}
	default:
		t.Fatal("the hook's context had no deadline")
	}
}

// TestAbandonedPreparationReserveIsConfigurable pins the reserve an embedder
// gets: the documented default, or exactly what the policy asks for.
func TestAbandonedPreparationReserveIsConfigurable(t *testing.T) {
	t.Parallel()
	hook := func(context.Context, SessionShimAbandonedPreparation) {}
	for _, tc := range []struct {
		name              string
		hook              func(context.Context, SessionShimAbandonedPreparation)
		attempt, callback time.Duration
		reserve, want     time.Duration
		refused           bool
	}{
		{name: "default is capped", hook: hook, attempt: 16 * time.Second, callback: 10 * time.Second, want: 2 * time.Second},
		{name: "default is a quarter", hook: hook, attempt: 4 * time.Second, callback: 10 * time.Second, want: time.Second},
		{name: "a whole callback", hook: hook, attempt: 16 * time.Second, callback: 10 * time.Second, reserve: 10 * time.Second, want: 10 * time.Second},
		{name: "no hook reserves nothing", attempt: 16 * time.Second, callback: 10 * time.Second, reserve: 5 * time.Second},
		{name: "negative", hook: hook, attempt: 16 * time.Second, callback: 10 * time.Second, reserve: -1, refused: true},
		{name: "the whole attempt", hook: hook, attempt: 8 * time.Second, callback: 10 * time.Second, reserve: 8 * time.Second, refused: true},
		{name: "the whole default attempt", hook: hook, callback: 20 * time.Second, reserve: 15 * time.Second, refused: true},
		{name: "the whole publication", hook: hook, attempt: 16 * time.Second, callback: 2 * time.Second, reserve: 8 * time.Second, refused: true},
		{name: "past the callback", hook: hook, attempt: 16 * time.Second, callback: 10 * time.Second, reserve: 11 * time.Second, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := SessionShimConfig{
				RegistryDir:     t.TempDir(),
				CallbackTimeout: tc.callback,
				Readoption:      SessionShimReadoptionPolicy{AttemptTimeout: tc.attempt, AbandonedPreparationReserve: tc.reserve},

				OnAdoptionPreparationAbandoned: tc.hook,
			}
			err := New(Options{SkipRegistration: true, SessionShim: cfg}).adoptSessionShims(context.Background())
			if tc.refused != errors.Is(err, ErrSessionShimReadoptionPolicy) || (!tc.refused && err != nil) {
				t.Fatalf("startup error = %v, want refused=%v", err, tc.refused)
			}
			if got := cfg.abandonedPreparationReserve(); !tc.refused && got != tc.want {
				t.Fatalf("reserve = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestConfiguredReserveReachesTheAbandonedPreparationHook pins that the hook is
// given the configured time after an attempt that used everything else.
func TestConfiguredReserveReachesTheAbandonedPreparationHook(t *testing.T) {
	t.Parallel()
	const reserve = 1500 * time.Millisecond
	var attemptEnds time.Time
	given := make(chan [2]time.Duration, 1)
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
		policy: SessionShimReadoptionPolicy{
			Attempts: 1, AttemptTimeout: 3 * time.Second, AbandonedPreparationReserve: reserve,
		},
		prepare: func(context.Context, SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
			return sessionshim.PreparedAdoption{}, nil
		},
		adoption: func(ctx context.Context, _ int) error {
			attemptEnds, _ = ctx.Deadline()
			<-ctx.Done()
			return ctx.Err()
		},
	})
	// A machine that starts the hook late moves the hook's deadline with it, so
	// the reserve lies between what is left at the start of the hook and what is
	// left since the end of the attempt.
	f.daemon.opts.SessionShim.OnAdoptionPreparationAbandoned = func(ctx context.Context, _ SessionShimAbandonedPreparation) {
		deadline, _ := ctx.Deadline()
		given <- [2]time.Duration{time.Until(deadline), deadline.Sub(attemptEnds)}
	}
	f.daemon.refreshSessionShimIdentity()
	if got := f.daemon.readoptSessionShimAfterControllerLoss(f.id, f.lostEntry(t), 0); got != readoptionAttemptsSpent {
		t.Fatalf("disposition = %d, want readoptionAttemptsSpent", got)
	}
	select {
	case got := <-given:
		if got[0] > reserve || got[1] < reserve {
			t.Fatalf("the hook was given between %s and %s, want the configured %s", got[0], got[1], reserve)
		}
	default:
		t.Fatal("the abandoned preparation was never reported")
	}
}
