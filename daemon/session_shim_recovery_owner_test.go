package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

// These tests walk the owner table in session_shim_recovery_owner.go.

func runningRecovery(d *Daemon, id sessionshim.Identity) *sessionShimRecoveryClaim {
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return d.shims.recoveryClaims[id]
}

func retryPending(d *Daemon, id sessionshim.Identity) bool {
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return d.shims.recoveryRetries[id] != nil
}

type rebindOutcome struct {
	result SessionShimRebindResult
	err    error
}

func startRebind(ctx context.Context, f *readoptFixture) <-chan rebindOutcome {
	done := make(chan rebindOutcome, 1)
	go func() {
		result, err := f.daemon.RebindAdoptedSessionShim(ctx, f.id.OrgID, f.id.SessionID)
		done <- rebindOutcome{result, err}
	}()
	return done
}

// requireReplacement waits for the session to be recovered from lost, still
// adopted and never withdrawn.
func requireReplacement(t *testing.T, f *readoptFixture, lost *sessionshim.Controller) {
	t.Helper()
	waitFor(t, readoptionGuard, "a live replacement controller", func() bool {
		entry, err := f.daemon.adoptedShimEntry(f.id.OrgID, f.id.SessionID)
		return err == nil && entry.controller != lost && entry.carrierBound && !closed(entry.controller) &&
			runningRecovery(f.daemon, f.id) == nil
	})
	if q := f.daemon.QuarantinedSessions(); len(q) != 0 {
		t.Fatalf("quarantined = %+v, want none", q)
	}
}

// blockedAdoption is a durable adoption callback whose first call blocks until
// the test answers it or the caller's context ends.
type blockedAdoption struct {
	calls   atomic.Int32
	entered chan struct{}
	answer  chan error
}

func newBlockedAdoption() *blockedAdoption {
	return &blockedAdoption{entered: make(chan struct{}), answer: make(chan error, 1)}
}

func (b *blockedAdoption) adopt(ctx context.Context, _ int) error {
	if b.calls.Add(1) > 1 {
		return nil
	}
	close(b.entered)
	select {
	case err := <-b.answer:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// expiringContext times out when the test says so, not when a clock does, so a
// caller can be made to run out of time at an exact point.
type expiringContext struct {
	context.Context
	done chan struct{}
}

func (c expiringContext) Done() <-chan struct{} { return c.done }

func (c expiringContext) Err() error {
	if isClosed(c.done) {
		return errCallerOutOfTime
	}
	return nil
}

// errCallerOutOfTime tells the caller's own expiry from a limit of the product.
var errCallerOutOfTime = fmt.Errorf("the caller ran out of time: %w", context.DeadlineExceeded)

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// TestFailedRebindHandsRecoveryBack covers a connection whose end is seen while
// a rebind runs or after it: however the rebind fails, the session is re-adopted
// rather than left adopted on a dead controller, or withdrawn as a dead shim.
func TestFailedRebindHandsRecoveryBack(t *testing.T) {
	t.Parallel()
	refusal := errors.New("transient refusal")
	for _, tc := range []struct {
		name    string
		cause   shimStreamEndCause
		after   bool // the end is seen only once the rebind has failed
		timeout bool
		answer  error // nil cancels the rebind instead
	}{
		{name: "stall seen during, refused", cause: shimStreamConsumerStalled, answer: refusal},
		{name: "stall seen during, timed out", cause: shimStreamConsumerStalled, timeout: true},
		{name: "stall seen during, cancelled", cause: shimStreamConsumerStalled},
		{name: "replaced connection seen during, refused", cause: shimStreamEnded, answer: refusal},
		{name: "replaced connection seen after, refused", cause: shimStreamEnded, answer: refusal, after: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adoption := newBlockedAdoption()
			f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
				policy: SessionShimReadoptionPolicy{Attempts: 2, Backoff: 10 * time.Millisecond}, adoption: adoption.adopt,
			})
			lost := f.controller
			if tc.cause == shimStreamConsumerStalled {
				_ = lost.Close()
			} else {
				loseTheCarrierBinding(t, f)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			expire := make(chan struct{})
			if tc.timeout {
				ctx = expiringContext{context.Background(), expire}
			}
			rebind := startRebind(ctx, f)
			awaitRecoverySignal(t, adoption.entered, "the rebind to reach its adoption")
			if !tc.after {
				f.daemon.releaseShimIfLive(f.id, lost, tc.cause)
			}
			want := tc.answer
			switch {
			case tc.answer != nil:
				adoption.answer <- tc.answer
			case tc.timeout:
				want = errCallerOutOfTime
				close(expire)
			default:
				want = context.Canceled
				cancel()
			}
			if got := <-rebind; !errors.Is(got.err, want) {
				t.Fatalf("rebind = %s, %v, want a failure from %v", got.result, got.err, want)
			}
			if tc.after {
				f.daemon.releaseShimIfLive(f.id, lost, tc.cause)
			}
			requireReplacement(t, f, lost)
		})
	}
}

// TestRefusedRebindBatchHandsRecoveryBack covers an end seen while the rebind's
// replacement is installed but not yet committed. The replacement is then taken
// out again, so it never owned the session's recovery.
func TestRefusedRebindBatchHandsRecoveryBack(t *testing.T) {
	t.Parallel()
	f := newReadoptFixture(t, SessionShimReadoptionPolicy{Attempts: 2, Backoff: 10 * time.Millisecond},
		func(int) error { return nil })
	lost := f.controller
	_ = lost.Close()
	var batches atomic.Int32
	f.refuseBatches(func(SessionShimAdoptionBatch) error {
		if batches.Add(1) > 1 {
			return nil
		}
		f.daemon.releaseShimIfLive(f.id, lost, shimStreamConsumerStalled)
		if got := <-startRebind(context.Background(), f); got.result != SessionShimRebindInProgress {
			t.Errorf("second rebind = %s, %v, want in progress", got.result, got.err)
		}
		return errors.New("batch refused")
	})
	if got := <-startRebind(context.Background(), f); got.err == nil {
		t.Fatalf("rebind = %s, want the refused batch", got.result)
	}
	requireReplacement(t, f, lost)
}

// TestSuccessfulRebindSettlesAWaitingRelease is the other half: the release that
// waited finds a replacement and must neither replace nor withdraw it.
func TestSuccessfulRebindSettlesAWaitingRelease(t *testing.T) {
	t.Parallel()
	adoption := newBlockedAdoption()
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
		policy: SessionShimReadoptionPolicy{Attempts: 2, Backoff: 10 * time.Millisecond}, adoption: adoption.adopt,
	})
	lost := f.controller
	entry := f.lostEntry(t)
	rebind := startRebind(context.Background(), f)
	awaitRecoverySignal(t, adoption.entered, "the rebind to reach its adoption")
	f.daemon.releaseShimIfLive(f.id, lost, shimStreamConsumerStalled)
	// A withdrawal decided before the rebind began waits for it as well.
	withdrawn := make(chan struct{})
	go func() {
		defer close(withdrawn)
		f.daemon.quarantineLostSessionShim(f.id, entry, sessionshim.QuarantineSocketUnreachable, sessionShimControllerLostDetail)
	}()
	adoption.answer <- nil
	if got := <-rebind; got.err != nil || got.result != SessionShimRebound {
		t.Fatalf("rebind = %s, %v, want rebound", got.result, got.err)
	}
	rebound, err := f.daemon.adoptedShimEntry(f.id.OrgID, f.id.SessionID)
	if err != nil {
		t.Fatalf("adopted entry: %v", err)
	}
	awaitRecoverySignal(t, withdrawn, "the withdrawal to stand down")
	f.daemon.releaseShimIfLive(f.id, lost, shimStreamEnded) // a late close of the old generation
	requireReplacement(t, f, lost)
	if current, err := f.daemon.adoptedShimEntry(f.id.OrgID, f.id.SessionID); err != nil || current.controller != rebound.controller {
		t.Fatalf("the rebound controller was replaced: %v", err)
	}
	if got := adoption.calls.Load(); got != 1 {
		t.Fatalf("durable adoptions = %d, want only the rebind's", got)
	}
}

// TestDueRetryWaitsForARunningRebind covers a retry whose turn comes while a
// rebind runs: it does not publish beside it, and does not spend its only
// attempt on it.
func TestDueRetryWaitsForARunningRebind(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answer error
		want   sessionShimReadoptionDisposition
		calls  int32
	}{
		"rebind fails":    {errors.New("transient refusal"), readoptionSucceeded, 2},
		"rebind succeeds": {nil, readoptionShutdown, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			adoption := newBlockedAdoption()
			f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
				policy: SessionShimReadoptionPolicy{Attempts: 1}, adoption: adoption.adopt,
			})
			lost := f.lostEntry(t)
			rebind := startRebind(context.Background(), f)
			awaitRecoverySignal(t, adoption.entered, "the rebind to reach its adoption")
			retry := make(chan sessionShimReadoptionDisposition, 1)
			go func() { retry <- f.daemon.readoptSessionShimAfterControllerLoss(f.id, lost, 0) }()
			waitFor(t, readoptionGuard, "the retry to start", func() bool { return retryPending(f.daemon, f.id) })
			select {
			case got := <-retry:
				t.Fatalf("retry ended with disposition %d while the rebind was running", got)
			case <-time.After(50 * time.Millisecond):
			}
			adoption.answer <- tc.answer
			if got := <-rebind; (got.err == nil) != (tc.answer == nil) {
				t.Fatalf("rebind = %s, %v", got.result, got.err)
			}
			if got := <-retry; got != tc.want {
				t.Fatalf("retry disposition = %d, want %d", got, tc.want)
			}
			requireReplacement(t, f, lost.controller)
			if got := adoption.calls.Load(); got != tc.calls {
				t.Fatalf("durable adoptions = %d, want %d", got, tc.calls)
			}
		})
	}
}

// TestRebindIsRefusedWhileARetryAttempts pins the other direction.
func TestRebindIsRefusedWhileARetryAttempts(t *testing.T) {
	t.Parallel()
	adoption := newBlockedAdoption()
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
		policy: SessionShimReadoptionPolicy{Attempts: 1}, adoption: adoption.adopt,
	})
	lost := f.controller
	released := make(chan struct{})
	go func() {
		defer close(released)
		f.daemon.releaseShimIfLive(f.id, lost, shimStreamCarrierLost)
	}()
	awaitRecoverySignal(t, adoption.entered, "the retry to reach its adoption")
	if got := <-startRebind(context.Background(), f); got.result != SessionShimRebindInProgress || !errors.Is(got.err, ErrSessionShimRebindInProgress) {
		t.Fatalf("rebind = %s, %v, want in progress", got.result, got.err)
	}
	adoption.answer <- nil
	awaitRecoverySignal(t, released, "the retry to finish")
	requireReplacement(t, f, lost)
}

// TestShutdownEndsAReleaseWaitingForARebind pins that nothing is recovered or
// withdrawn once the daemon is shutting down.
func TestShutdownEndsAReleaseWaitingForARebind(t *testing.T) {
	t.Parallel()
	adoption := newBlockedAdoption()
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
		policy: SessionShimReadoptionPolicy{Attempts: 1}, adoption: adoption.adopt,
	})
	lost := f.controller
	_ = lost.Close()
	rebind := startRebind(context.Background(), f)
	awaitRecoverySignal(t, adoption.entered, "the rebind to reach its adoption")
	f.daemon.releaseShimIfLive(f.id, lost, shimStreamConsumerStalled)
	f.daemon.shims.recoveryCancel()
	adoption.answer <- errors.New("transient refusal")
	if got := <-rebind; got.err == nil {
		t.Fatalf("rebind = %s, want a failure", got.result)
	}
	f.daemon.waitShimConsumers()
	if calls, q := adoption.calls.Load(), f.daemon.QuarantinedSessions(); calls != 1 || len(q) != 0 {
		t.Fatalf("adoptions=%d quarantined=%+v after shutdown, want 1 and none", calls, q)
	}
}

// TestRebindCancelsAWaitingRetry covers a rebind that succeeds while the
// automatic retry sleeps, both between attempts and in the pace that follows a
// failed activation. The retry must end then, not take the session over later.
func TestRebindCancelsAWaitingRetry(t *testing.T) {
	t.Parallel()
	// Far longer than the test: a retry ends early or not at all. The orphan
	// deadline is longer still, so a slow rebind can use a whole attempt.
	const backoff, orphanDeadline = 2 * time.Minute, 10 * time.Minute
	for name, tc := range map[string]struct {
		policy  SessionShimReadoptionPolicy
		publish bool // fail the first activation, not the first preparation
	}{
		"fixed attempts, between attempts":    {policy: SessionShimReadoptionPolicy{Attempts: 2, Backoff: backoff}},
		"fixed attempts, after an activation": {policy: SessionShimReadoptionPolicy{Attempts: 1, Backoff: backoff}, publish: true},
		"lineage live, after an activation":   {policy: SessionShimReadoptionPolicy{Mode: ReadoptionLineageLive, Backoff: backoff}, publish: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newReadoptIsolationFixture(t, tc.policy, func(cfg *SessionShimConfig) {
				cfg.Orphan.Deadline = orphanDeadline
			})
			d, id := f.daemon, f.ids[0]
			var failures atomic.Int32
			prepare, publish := d.opts.SessionShim.PrepareAdoption, d.opts.SessionShim.OnAdoptionPublished
			if tc.publish {
				d.opts.SessionShim.OnAdoptionPublished = func(ctx context.Context, p SessionShimAdoptionPublication) ([]SessionShimCarrierActivationReceipt, error) {
					if failures.Add(1) == 1 {
						return nil, os.ErrDeadlineExceeded
					}
					return publish(ctx, p)
				}
			} else {
				d.opts.SessionShim.PrepareAdoption = func(ctx context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
					if failures.Add(1) == 1 {
						return sessionshim.PreparedAdoption{}, errors.New("transient refusal")
					}
					return prepare(ctx, p)
				}
			}
			d.refreshSessionShimIdentity()
			first := f.entry(t, id).controller
			sibling := f.entry(t, f.ids[1]).controller
			f.loseCarrier(t, id)
			waitFor(t, readoptionGuard, "a retry waiting after the failure", func() bool {
				return failures.Load() > 0 && retryPending(d, id) && runningRecovery(d, id) == nil &&
					(!tc.publish || f.entry(t, id).controller != first)
			})
			if result, err := d.RebindAdoptedSessionShim(context.Background(), id.OrgID, id.SessionID); err != nil || result != SessionShimRebound {
				t.Fatalf("rebind = %s, %v, want rebound", result, err)
			}
			rebound := f.entry(t, id).controller
			waitFor(t, readoptionGuard, "the superseded retry to end", func() bool { return !retryPending(d, id) })
			waitFor(t, readoptionGuard, "the rebind to settle", func() bool {
				_, err := d.SessionShimHeartbeatProjection(f.orgID)
				return err == nil
			})
			f.acknowledge(t)
			f.exchange(t, id, "after-rebind")
			if q := d.QuarantinedSessions(); len(q) != 0 {
				t.Fatalf("quarantined = %+v, want none", q)
			}
			if f.entry(t, id).controller != rebound || closed(rebound) || f.entry(t, f.ids[1]).controller != sibling || closed(sibling) {
				t.Fatal("the rebound session or its sibling lost its controller")
			}
		})
	}
}

// TestStalledConsumerRecoversAfterAFailedRebind drives the whole sequence with
// nothing reached into: a durable consumer blocks, the reader drops its
// controller, the embedder rebinds, and the consumer notices the closed stream
// only while that rebind is being refused.
func TestStalledConsumerRecoversAfterAFailedRebind(t *testing.T) {
	t.Parallel()
	var armed atomic.Bool
	var stalled atomic.Value
	unblock := make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	f := newReadoptIsolationFixture(t, SessionShimReadoptionPolicy{Attempts: 3, Backoff: 20 * time.Millisecond}, func(cfg *SessionShimConfig) {
		cfg.EventBacklogBudget = 256
		cfg.EventBacklogStallDeadline = 50 * time.Millisecond
		cfg.EventBacklogDropBound = 200 * time.Millisecond
		durable := cfg.OnSessionEventDurable
		cfg.OnSessionEventDurable = func(id sessionshim.Identity, ev sessionshim.ControllerEvent) error {
			if armed.Load() && id == stalled.Load().(sessionshim.Identity) {
				<-unblock
			}
			if durable == nil {
				return nil
			}
			return durable(id, ev)
		}
	})
	// Runs before the fixture waits for its consumers, so a failure below cannot
	// leave that wait on the one blocked here.
	t.Cleanup(release)
	d, id := f.daemon, f.ids[0]
	stalled.Store(id)
	lost := f.entry(t, id).controller
	consumed := make(chan struct{}, 8)
	d.shims.mu.Lock()
	d.shims.afterReleaseShimIfLive = func() { consumed <- struct{}{} }
	d.shims.mu.Unlock()
	prepare := d.opts.SessionShim.PrepareAdoption
	var asks atomic.Int32
	d.opts.SessionShim.PrepareAdoption = func(ctx context.Context, p SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
		if asks.Add(1) == 1 {
			armed.Store(false)
			release()
			// Not bounded by ctx, which ends after a few seconds: the consumer
			// has to be seen ending while the rebind still runs.
			select {
			case <-consumed:
			case <-time.After(readoptionGuard):
				t.Error("the consumer's end was not seen while the rebind ran")
			}
			return sessionshim.PreparedAdoption{}, errors.New("transient refusal")
		}
		return prepare(ctx, p)
	}
	d.refreshSessionShimIdentity()
	armed.Store(true)
	// The package floor raises both bounds above to several seconds, and they
	// start only once the backlog is full, so this is a hang guard.
	waitFor(t, readoptionGuard, "the reader to drop the stalled consumer", func() bool {
		_ = d.WriteAdoptedSessionShimInput(id.OrgID, id.SessionID, []byte(strings.Repeat("x", 200)+"\r"))
		return lost.Closed()
	})
	if result, err := d.RebindAdoptedSessionShim(context.Background(), id.OrgID, id.SessionID); err == nil {
		t.Fatalf("rebind = %s, want the refused preparation", result)
	}
	waitFor(t, readoptionGuard, "the session to recover", func() bool { return f.readopted(id, lost.Generation()) })
	if q := d.QuarantinedSessions(); len(q) != 0 {
		t.Fatalf("quarantined = %+v, want none", q)
	}
}
