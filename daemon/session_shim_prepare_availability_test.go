package daemon

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/sessionshim"
)

// errTestConflict409 is the shared client conflict sentinel wrapped as a
// composing authority's preparation failure: the transport decoded the HTTP
// 409, so the refusal text carries no status code of its own.
var errTestConflict409 = fmt.Errorf("prepare adoption: %w", afclient.ErrConflict)

// TestSessionShimPrepareFailureClassification pins the rule everything else in
// this file rests on: a composing authority's REFUSAL and its failure to answer
// are different facts, and only the second one may be retried. The
// classification is by sentinel and errors.Is, so rewording an embedder's
// message can never silently turn a refusal into a retryable failure or the
// other way round. The converting-branch 409 fold belongs to the same rule:
// a 409 carrying the closed refusal token is the same refusal in a
// transport's clothing, and must classify as a conflict — never retried.
func TestSessionShimPrepareFailureClassification(t *testing.T) {
	t.Parallel()
	conflict := fmt.Errorf("authority says no: %w", ErrSessionShimAdoptionPrepareConflict)
	lineageConflict := fmt.Errorf("stale handoff: %w", ErrSessionShimLineageConflict)
	for name, tc := range map[string]struct {
		err             error
		wantUnavailable bool
		wantConflict    bool
		wantSame        bool
	}{
		"nil is not a failure at all": {
			err: nil, wantSame: true,
		},
		"a typed conflict is an answer and is returned unchanged": {
			err: conflict, wantSame: true, wantConflict: true,
		},
		"a permanent lineage conflict is an answer and is returned unchanged": {
			err: lineageConflict, wantSame: true,
		},
		"a converting-branch 409 is the same refusal in transport clothing": {
			err:          errors.New("post adoption preparation: HTTP 409: branch converting-branch is converting"),
			wantConflict: true,
		},
		"a 409 without the refusal token is not a preparation conflict": {
			err:             errors.New("post adoption preparation: HTTP 409: some other conflict"),
			wantUnavailable: true,
		},
		"a shared client 409 conflict is the same refusal": {
			err:          fmt.Errorf("post adoption preparation: %w", errTestConflict409),
			wantConflict: true,
		},
		"the token without a 409 is not a transport refusal": {
			err:             errors.New("converting-branch state observed while polling"),
			wantUnavailable: true,
		},
		"a deadline is the authority not answering": {
			err:             fmt.Errorf("post adoption preparation: %w", context.DeadlineExceeded),
			wantUnavailable: true,
		},
		"a transport failure is the authority not answering": {
			err:             errors.New("unexpected EOF"),
			wantUnavailable: true,
		},
		"a server error is the authority not answering": {
			err:             errors.New("adoption preparation returned HTTP 503"),
			wantUnavailable: true,
		},
		"classification is idempotent": {
			err:             fmt.Errorf("%w: already classified", ErrSessionShimAdoptionPrepareUnavailable),
			wantUnavailable: true, wantSame: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := classifySessionShimPrepareFailure(tc.err)
			if tc.wantSame && !errors.Is(got, tc.err) && got != tc.err {
				t.Fatalf("classify(%v) = %v, want it returned unchanged", tc.err, got)
			}
			if gotUnavailable := errors.Is(got, ErrSessionShimAdoptionPrepareUnavailable); gotUnavailable != tc.wantUnavailable {
				t.Fatalf("classify(%v) unavailable = %v, want %v", tc.err, gotUnavailable, tc.wantUnavailable)
			}
			if gotConflict := errors.Is(got, ErrSessionShimAdoptionPrepareConflict); gotConflict != tc.wantConflict {
				t.Fatalf("classify(%v) conflict = %v, want %v", tc.err, gotConflict, tc.wantConflict)
			}
			if tc.err != nil && !errors.Is(got, tc.err) {
				t.Fatalf("classify(%v) = %v; the original cause must survive classification", tc.err, got)
			}
			if errors.Is(tc.err, ErrSessionShimAdoptionPrepareConflict) &&
				errors.Is(got, ErrSessionShimAdoptionPrepareUnavailable) {
				t.Fatalf("classify(%v) turned an authority's refusal into a retryable failure", tc.err)
			}
			if tc.wantConflict && errors.Is(got, ErrSessionShimAdoptionPrepareUnavailable) {
				t.Fatalf("classify(%v) turned a converting-branch refusal into a retryable failure", tc.err)
			}
		})
	}
}

func TestSessionShimAdoptOptionsQuarantinesOnlyTypedPreparationConflict(t *testing.T) {
	t.Parallel()
	d := New(Options{SessionShim: SessionShimConfig{
		PrepareAdoption: func(context.Context, SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
			return sessionshim.PreparedAdoption{}, nil
		},
	}})
	opts, _, err := d.sessionShimAdoptOptions(&sessionshim.Registry{}, d.sessionShimConfig())
	if err != nil {
		t.Fatal(err)
	}
	if opts.QuarantinePreparationFailure == nil {
		t.Fatal("typed preparation classifier is absent")
	}
	conflict := fmt.Errorf("platform refusal: %w", ErrSessionShimAdoptionPrepareConflict)
	lineageConflict := fmt.Errorf("permanent refusal: %w", ErrSessionShimLineageConflict)
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"typed conflict":            {err: conflict, want: true},
		"permanent lineage refusal": {err: lineageConflict, want: true},
		"unavailable":               {err: ErrSessionShimAdoptionPrepareUnavailable},
		"deadline":                  {err: context.DeadlineExceeded},
		"untyped refusal text":      {err: errors.New("conflict")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := opts.QuarantinePreparationFailure(tc.err); got != tc.want {
				t.Fatalf("classifier(%v)=%v want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestAdoptionPreparationRefusesItselfWithoutWithdrawingHostReadiness is the
// readiness half of the rule. A definite not-ready still refuses the
// preparation — nothing is loosened — but the host-wide admission fence belongs
// to the seam that resolves the host's OWN carrier proof, which is the beat. A
// per-lineage seam that raised the fence made one session's failed round trip
// look like a verdict about the host, and the fence only reopens on an
// acknowledged beat, so the host could not recover on its own.
func TestAdoptionPreparationRefusesItselfWithoutWithdrawingHostReadiness(t *testing.T) {
	t.Parallel()
	incomplete, err := testSessionShimProofV2Readiness()
	if err != nil {
		t.Fatalf("build readiness: %v", err)
	}
	incomplete.DurableCarrierProofV2Ready = false
	d, _ := readinessTestDaemon(t, SessionShimConfig{}, func() (SessionShimCarrierProofV2Readiness, error) {
		return incomplete, nil
	})
	scope := d.sessionShimConfig().orgID()

	_, prepareErr := d.prepareSessionShimAdoption(
		context.Background(), "stable-host-readiness", sessionshim.AdoptionPreparation{},
	)
	if !errors.Is(prepareErr, ErrSessionShimReadinessRejected) {
		t.Fatalf("preparation under a definite not-ready = %v, want the gate's refusal", prepareErr)
	}
	if d.sessionShimReadinessWithdrawn.Load() {
		t.Fatal("one lineage's preparation withdrew the host's published readiness")
	}
	// The beat is the seam that owns the fence, and it is the one that raises it.
	//
	// Asserted HERE, before the host-level seams below, and the order is the
	// whole assertion. This change removes exactly ONE of the five withdrawal
	// sites — the per-lineage preparation — and the claim gate and admission
	// still withdraw for themselves on a refusal. Consulting either of them
	// first would raise the fence, and this assertion would then pass whatever
	// the beat did.
	if _, err := d.SessionShimHeartbeatProjection(scope); err != nil {
		t.Fatalf("beat under a definite not-ready: %v", err)
	}
	if !d.sessionShimReadinessWithdrawn.Load() {
		t.Fatal("the beat did not withdraw on the host's own definite not-ready")
	}

	// And nothing is loosened. Each host-level seam is checked on a daemon that
	// has raised no fence at all, so what refuses the work is demonstrably the
	// readiness gate itself and not a fence some earlier seam left behind.
	for name, seam := range map[string]func(*Daemon) error{
		"claim-gate": func(d *Daemon) error {
			if suspended, reason := d.claimSuspended(); !suspended {
				return fmt.Errorf("the claim gate stayed open (%q)", reason)
			}
			return nil
		},
		"admission": func(d *Daemon) error {
			if _, err := d.AcceptWork(SessionSpec{SessionID: "must-be-refused"}); err == nil {
				return errors.New("admission stayed open")
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fresh, _ := readinessTestDaemon(t, SessionShimConfig{}, func() (SessionShimCarrierProofV2Readiness, error) {
				return incomplete, nil
			})
			if fresh.sessionShimReadinessWithdrawn.Load() {
				t.Fatal("the fixture started with the fence already raised; this seam proves nothing")
			}
			if err := seam(fresh); err != nil {
				t.Fatalf("under a definite not-ready: %v", err)
			}
		})
	}
}

// unansweredPrepareAuthority is a composing authority that answers the first n
// adoption preparations with a deadline and every one after that normally. It
// records the Attempt number each ask carried, which is what proves the daemon
// told the authority a re-ask was a re-ask.
type unansweredPrepareAuthority struct {
	mu       sync.Mutex
	attempts []int
	refusals int
	healthy  func(context.Context, SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error)
}

func (a *unansweredPrepareAuthority) prepare(
	ctx context.Context,
	preparation SessionShimAdoptionPreparation,
) (sessionshim.PreparedAdoption, error) {
	a.mu.Lock()
	a.attempts = append(a.attempts, preparation.Attempt)
	unanswered := a.refusals > 0
	if unanswered {
		a.refusals--
	}
	a.mu.Unlock()
	if unanswered {
		// The exact field shape: the control plane was mid-rotation and the
		// round trip never completed.
		return sessionshim.PreparedAdoption{}, fmt.Errorf("post session-shim adoption preparation: %w", context.DeadlineExceeded)
	}
	return a.healthy(ctx, preparation)
}

func (a *unansweredPrepareAuthority) arm(refusals int) {
	a.mu.Lock()
	a.attempts = nil
	a.refusals = refusals
	a.mu.Unlock()
}

// invariantSnapshot is everything a failed launch of ONE lineage must leave
// exactly as it found it.
type invariantSnapshot struct {
	state              State
	withdrawn          bool
	accepting          bool
	adoptionComplete   bool
	activationComplete bool
	revision           string
	adopted            int
	quarantined        int
}

func (a *invariantSnapshot) String() string {
	return fmt.Sprintf(
		"state=%s withdrawn=%v accepting=%v adoptionComplete=%v activationComplete=%v revision=%q adopted=%d quarantined=%d",
		a.state, a.withdrawn, a.accepting, a.adoptionComplete, a.activationComplete, a.revision, a.adopted, a.quarantined,
	)
}

func snapshotHostInvariants(t *testing.T, d *Daemon, scope string) invariantSnapshot {
	t.Helper()
	projection, err := d.SessionShimHeartbeatProjection(scope)
	if err != nil {
		t.Fatalf("heartbeat projection: %v", err)
	}
	return invariantSnapshot{
		state:              d.State(),
		withdrawn:          d.sessionShimReadinessWithdrawn.Load(),
		accepting:          d.spawner.IsAccepting(),
		adoptionComplete:   d.SessionShimAdoptionComplete(),
		activationComplete: d.SessionShimCarrierActivationComplete(),
		revision:           projection.AdoptionRevision,
		adopted:            len(d.AdoptedSessionShims()),
		quarantined:        len(d.QuarantinedSessions()),
	}
}

// TestAnUnansweredPreparationIsBoundedAndCostsOneLineageOnly reproduces the
// live sequence end to end on real shim harnesses: a host is serving one
// adopted, durable lineage when the composing authority stops answering
// adoption preparations. Before this path existed, the ONE unanswered round
// trip a launch makes condemned the lineage on the first try and took the
// host's published readiness with it, and nothing short of a hand-written
// repair brought it back.
//
// Three facts are asserted, in the order the incident produced them:
//
//  1. the ask is repeated on fresh dials inside its bound, and each re-ask
//     tells the authority its attempt number;
//  2. a spent bound terminalizes THAT lineage and nothing else — readiness,
//     lifecycle, admission, the committed revision and every other lineage are
//     bit-for-bit what they were before the launch;
//  3. a later launch whose preparation IS answered adopts and republishes with
//     no daemon restart in between.
func TestAnUnansweredPreparationIsBoundedAndCostsOneLineageOnly(t *testing.T) {
	f := newShimSpawnFixture(t)
	d := f.daemon
	d.setState(StateRunning)
	d.shims.adoptionComplete = true
	d.opts.SessionShim.HostID = "host-prepare-availability"
	d.opts.SessionShim.RequireAuthoritativeSnapshot = true
	// The bounded ladder dials the harness up to three times and spends 600ms
	// of backoff doing it; the fixture's two-second deadline would reap the
	// harness mid-ladder and hide the recovery under test behind a dead socket.
	// Kept short all the same: the lineage this test cannot prepare is left for
	// its own orphan clock to reap, exactly as the corpus requires, and every
	// second of that is a live harness competing with the rest of the suite.
	d.opts.SessionShim.Orphan.Deadline = 6 * time.Second
	enableHostedFullHostFramesForTest(t, d, f.orgID)
	probe := &dynamicPublicationProbe{}
	probe.carrierEpoch.Store(40)
	configureDynamicPublicationProbe(t, d, probe)
	authority := &unansweredPrepareAuthority{healthy: d.opts.SessionShim.PrepareAdoption}
	d.opts.SessionShim.PrepareAdoption = authority.prepare

	// A durable, adopted, acknowledged lineage: the thing the incident cost.
	authority.arm(0)
	if _, err := d.spawner.AcceptWork(f.interactiveSpec("durable-one")); err != nil {
		t.Fatalf("baseline launch: %v", err)
	}
	baseline, err := d.SessionShimHeartbeatProjection(f.orgID)
	if err != nil {
		t.Fatalf("baseline projection: %v", err)
	}
	d.AcknowledgeSessionShimRecoveryHeartbeat(f.orgID, baseline)
	if d.State() != StateRunning || d.sessionShimReadinessWithdrawn.Load() {
		t.Fatalf("baseline did not reopen: state=%s withdrawn=%v", d.State(), d.sessionShimReadinessWithdrawn.Load())
	}
	before := snapshotHostInvariants(t, d, f.orgID)
	if before.adopted != 1 || before.quarantined != 0 || !before.adoptionComplete || !before.activationComplete {
		t.Fatalf("baseline host = %s, want one adopted durable lineage", &before)
	}

	// The authority stops answering. Bound spent, lineage terminal, host intact.
	authority.arm(sessionShimPrepareAttempts)
	handle, err := d.spawner.AcceptWork(f.interactiveSpec("prepare-unanswered"))
	if err == nil {
		t.Fatalf("AcceptWork = %+v, nil; an unpreparable launch must fail the accept", handle)
	}
	if !errors.Is(err, ErrSessionShimAdoptionPrepareUnavailable) {
		t.Fatalf("unpreparable launch error = %v, want the unanswered-preparation sentinel", err)
	}
	authority.mu.Lock()
	asks := append([]int(nil), authority.attempts...)
	authority.mu.Unlock()
	if len(asks) != sessionShimPrepareAttempts {
		t.Fatalf("preparation asks = %v, want %d bounded attempts", asks, sessionShimPrepareAttempts)
	}
	for i, attempt := range asks {
		if attempt != i+1 {
			t.Fatalf("preparation asks = %v; ask %d carried attempt %d, so the authority cannot tell a re-ask from a first ask",
				asks, i+1, attempt)
		}
	}
	after := snapshotHostInvariants(t, d, f.orgID)
	if after != before {
		t.Fatalf("one lineage's unanswered preparation changed the host:\n before %s\n  after %s", &before, &after)
	}

	// Recovery, with no daemon restart: the next launch's first re-ask is
	// answered and the lineage adopts.
	authority.arm(1)
	if _, err := d.spawner.AcceptWork(f.interactiveSpec("prepare-recovers")); err != nil {
		t.Fatalf("a launch after a spent preparation bound: %v", err)
	}
	authority.mu.Lock()
	asks = append([]int(nil), authority.attempts...)
	authority.mu.Unlock()
	if len(asks) != 2 || asks[0] != 1 || asks[1] != 2 {
		t.Fatalf("recovering launch asks = %v, want one unanswered ask then attempt 2", asks)
	}
	recovered, err := d.SessionShimHeartbeatProjection(f.orgID)
	if err != nil {
		t.Fatalf("projection after recovery: %v", err)
	}
	d.AcknowledgeSessionShimRecoveryHeartbeat(f.orgID, recovered)
	restored := snapshotHostInvariants(t, d, f.orgID)
	if restored.state != StateRunning || restored.withdrawn || !restored.accepting {
		t.Fatalf("host did not restore without a restart: %s", &restored)
	}
	if restored.adopted != 2 || restored.quarantined != 0 {
		t.Fatalf("host after recovery = %s, want both lineages adopted and none quarantined", &restored)
	}
	if restored.revision == before.revision {
		t.Fatalf("the recovered launch published no new revision: still %q", restored.revision)
	}
}

// TestAConvertingBranchRefusalIsTerminalOnTheFirstAttempt pins the fold this
// change exists for: a preparation the authority refuses because the branch is
// converting is an ANSWER, not an unanswered round trip, so it is terminal on
// the first attempt — no retry ladder is spent — and the same ordered teardown
// runs as for a spent bound: the launched worker is stopped before the accept
// fails, so it can never find its worktree gone.
func TestAConvertingBranchRefusalIsTerminalOnTheFirstAttempt(t *testing.T) {
	f := newShimSpawnFixture(t)
	d := f.daemon
	d.setState(StateRunning)
	d.shims.adoptionComplete = true
	d.opts.SessionShim.HostID = "host-prepare-conflict"
	d.opts.SessionShim.RequireAuthoritativeSnapshot = true
	d.opts.SessionShim.Orphan.Deadline = 6 * time.Second
	enableHostedFullHostFramesForTest(t, d, f.orgID)
	probe := &dynamicPublicationProbe{}
	probe.carrierEpoch.Store(40)
	configureDynamicPublicationProbe(t, d, probe)
	var mu sync.Mutex
	var asks []int
	healthy := d.opts.SessionShim.PrepareAdoption
	d.opts.SessionShim.PrepareAdoption = func(_ context.Context, preparation SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
		mu.Lock()
		asks = append(asks, preparation.Attempt)
		mu.Unlock()
		// The raw transport shape: the HTTP 409 the prepare endpoint
		// returns for a converting branch, handed back as a plain error.
		return sessionshim.PreparedAdoption{}, errors.New("post adoption preparation: HTTP 409: branch converting-branch is converting")
	}
	_ = healthy
	process := f.captureLaunchProcess(t)

	handle, err := d.spawner.AcceptWork(f.interactiveSpec("prepare-conflict"))
	if err == nil {
		t.Fatalf("AcceptWork succeeded (%+v) for a refused preparation", handle)
	}
	if !errors.Is(err, ErrSessionShimAdoptionPrepareConflict) {
		t.Fatalf("refused launch error = %v, want the preparation-conflict sentinel", err)
	}
	if errors.Is(err, ErrSessionShimAdoptionPrepareUnavailable) {
		t.Fatalf("refused launch error = %v; a refusal must never classify as unanswered", err)
	}
	mu.Lock()
	got := append([]int(nil), asks...)
	mu.Unlock()
	if len(got) != 1 || got[0] != 1 {
		t.Fatalf("preparation asks = %v, want exactly one terminal attempt", got)
	}
	launched := process.identity()
	if launched.PID <= 0 {
		t.Fatal("no launched process identity was captured; the launch never reached the discovery wait")
	}
	if alive, aliveErr := launched.Alive(); alive || aliveErr != nil {
		t.Fatalf("the refused worker %s is still alive after the accept failed (err: %v)", launched, aliveErr)
	}
	assertShimChildReaped(t, launched.PID)
	if got := len(d.AdoptedSessionShims()); got != 0 {
		t.Fatalf("adopted sessions = %d after a refused launch, want none", got)
	}
}

// TestASpentPrepareBoundStopsTheLaunchedWorker pins the ordered teardown half:
// a preparation bound spent on unanswered round trips stops the launched
// worker before the accept fails, so a still-running harness never finds its
// worktree gone. The existing end-to-end test proves the bound and the host
// invariants; this one proves the pid is gone.
func TestASpentPrepareBoundStopsTheLaunchedWorker(t *testing.T) {
	f := newShimSpawnFixture(t)
	d := f.daemon
	d.setState(StateRunning)
	d.shims.adoptionComplete = true
	d.opts.SessionShim.HostID = "host-prepare-bound-stop"
	d.opts.SessionShim.RequireAuthoritativeSnapshot = true
	d.opts.SessionShim.Orphan.Deadline = 6 * time.Second
	enableHostedFullHostFramesForTest(t, d, f.orgID)
	probe := &dynamicPublicationProbe{}
	probe.carrierEpoch.Store(40)
	configureDynamicPublicationProbe(t, d, probe)
	authority := &unansweredPrepareAuthority{healthy: d.opts.SessionShim.PrepareAdoption}
	d.opts.SessionShim.PrepareAdoption = authority.prepare
	process := f.captureLaunchProcess(t)

	authority.arm(sessionShimPrepareAttempts)
	handle, err := d.spawner.AcceptWork(f.interactiveSpec("prepare-bound-stop"))
	if err == nil {
		t.Fatalf("AcceptWork succeeded (%+v) for an unpreparable launch", handle)
	}
	if !errors.Is(err, ErrSessionShimAdoptionPrepareUnavailable) {
		t.Fatalf("unpreparable launch error = %v, want the unanswered-preparation sentinel", err)
	}
	launched := process.identity()
	if launched.PID <= 0 {
		t.Fatal("no launched process identity was captured; the launch never reached the discovery wait")
	}
	if alive, aliveErr := launched.Alive(); alive || aliveErr != nil {
		t.Fatalf("the unpreparable worker %s is still alive after the accept failed (err: %v)", launched, aliveErr)
	}
	assertShimChildReaped(t, launched.PID)
}
