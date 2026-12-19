package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

type readoptConflictMode struct {
	name                   string
	policy                 SessionShimReadoptionPolicy
	reenterInsideWindow    bool
	useClock               bool
	heldPastWindow         func(clock *virtualShimClock, started time.Time, prepareCalls *atomic.Int64) func(context.Context, sessionshim.Identity) bool
	wantRetryDisposition   sessionShimReadoptionDisposition
	wantMinRetryPrepareCnt int64
}

type readoptConflictPrepareCase struct {
	name         string
	refusalText  string
	err          error
	wantTerminal bool
}

func readoptConflictModes() []readoptConflictMode {
	const window = 10 * time.Second
	return []readoptConflictMode{
		{
			name: "lineage-live",
			policy: SessionShimReadoptionPolicy{
				Mode:              ReadoptionLineageLive,
				Backoff:           time.Second,
				BackoffCap:        4 * time.Second,
				Window:            window,
				KeepaliveInterval: 30 * time.Millisecond,
			},
			useClock:               true,
			wantRetryDisposition:   readoptionWindowExhausted,
			wantMinRetryPrepareCnt: 2,
		},
		{
			name: "lineage-live-reentered-past-window",
			policy: SessionShimReadoptionPolicy{
				Mode:              ReadoptionLineageLive,
				Backoff:           time.Second,
				BackoffCap:        4 * time.Second,
				Window:            window,
				KeepaliveInterval: 30 * time.Millisecond,
			},
			reenterInsideWindow: true,
			useClock:            true,
			heldPastWindow: func(clock *virtualShimClock, started time.Time, _ *atomic.Int64) func(context.Context, sessionshim.Identity) bool {
				return func(context.Context, sessionshim.Identity) bool {
					return clock.Now().Before(started.Add(2 * window))
				}
			},
			wantRetryDisposition:   readoptionWindowExhausted,
			wantMinRetryPrepareCnt: 2,
		},
		{
			name: "fixed-attempts",
			policy: SessionShimReadoptionPolicy{
				Mode:     ReadoptionFixedAttempts,
				Attempts: 3,
				Backoff:  time.Millisecond,
			},
			wantRetryDisposition:   readoptionAttemptsSpent,
			wantMinRetryPrepareCnt: 3,
		},
		{
			name: "fixed-attempts-with-hold",
			policy: SessionShimReadoptionPolicy{
				Mode:       ReadoptionFixedAttempts,
				Attempts:   2,
				Backoff:    time.Millisecond,
				BackoffCap: 2 * time.Second,
			},
			useClock: true,
			heldPastWindow: func(_ *virtualShimClock, _ time.Time, prepareCalls *atomic.Int64) func(context.Context, sessionshim.Identity) bool {
				return func(context.Context, sessionshim.Identity) bool {
					return prepareCalls.Load() < 4
				}
			},
			wantRetryDisposition:   readoptionAttemptsSpent,
			wantMinRetryPrepareCnt: 4,
		},
	}
}

func readoptConflictPrepareCases() []readoptConflictPrepareCase {
	return []readoptConflictPrepareCase{
		{
			name:         "lineage-conflict-with-prepare-conflict",
			refusalText:  "handoff generation mismatch",
			err:          fmt.Errorf("handoff generation mismatch: %w", errors.Join(ErrSessionShimAdoptionPrepareConflict, ErrSessionShimLineageConflict)),
			wantTerminal: true,
		},
		{
			name:         "lineage-conflict-alone",
			refusalText:  "lineage permanently rejected",
			err:          fmt.Errorf("lineage permanently rejected: %w", ErrSessionShimLineageConflict),
			wantTerminal: true,
		},
		{
			name:        "prepare-conflict-only",
			refusalText: "transient reservation conflict",
			err:         fmt.Errorf("transient reservation conflict: %w", ErrSessionShimAdoptionPrepareConflict),
		},
		{
			name:        "prepare-unavailable",
			refusalText: "authority timed out",
			err:         fmt.Errorf("authority timed out: %w", ErrSessionShimAdoptionPrepareUnavailable),
		},
		{
			name:        "transport-error",
			refusalText: "connection reset by peer",
			err:         errors.New("connection reset by peer"),
		},
	}
}

func newReadoptConflictFixture(
	t *testing.T,
	mode readoptConflictMode,
	prepareErr error,
) (*readoptFixture, *atomic.Int64, *virtualShimClock) {
	t.Helper()
	var prepareCalls atomic.Int64
	var clock *virtualShimClock
	var started time.Time
	if mode.useClock {
		clock = newVirtualShimClock()
		started = clock.Now()
	}
	var heldPastWindow func(context.Context, sessionshim.Identity) bool
	if mode.heldPastWindow != nil {
		heldPastWindow = mode.heldPastWindow(clock, started, &prepareCalls)
	}
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
		policy: mode.policy,
		prepare: func(context.Context, SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
			prepareCalls.Add(1)
			return sessionshim.PreparedAdoption{}, prepareErr
		},
		lineageLive:    alwaysLive,
		heldPastWindow: heldPastWindow,
		clock:          clock,
	})
	if mode.reenterInsideWindow {
		f.daemon.shims.mu.Lock()
		entry := f.daemon.shims.adopted[f.id]
		entry.readoptedAtUnixNano = f.daemon.shimNow().Add(-time.Second).UnixNano()
		f.daemon.shims.adopted[f.id] = entry
		f.daemon.shims.mu.Unlock()
	}
	return f, &prepareCalls, clock
}

// TestReadoptLineageConflictMatrix verifies AC-1, AC-2, AC-3, and AC-5 across
// every re-adoption mode and prepare-error class on the full controller-loss
// withdrawal path.
func TestReadoptLineageConflictMatrix(t *testing.T) {
	t.Parallel()
	for _, mode := range readoptConflictModes() {
		for _, prep := range readoptConflictPrepareCases() {
			t.Run(mode.name+"/"+prep.name, func(t *testing.T) {
				t.Parallel()
				f, prepareCalls, _ := newReadoptConflictFixture(t, mode, prep.err)

				if got := len(f.daemon.AdoptedSessionShims()); got != 1 {
					t.Fatalf("adopted before loss = %d, want 1", got)
				}

				f.daemon.releaseShimIfLive(f.id, f.controller, shimStreamCarrierLost)

				gotCalls := prepareCalls.Load()
				if prep.wantTerminal {
					if gotCalls != 1 {
						t.Fatalf("prepare calls = %d, want 1 for terminal lineage conflict", gotCalls)
					}
				} else if gotCalls < mode.wantMinRetryPrepareCnt {
					t.Fatalf("prepare calls = %d, want at least %d retries for non-terminal error", gotCalls, mode.wantMinRetryPrepareCnt)
				}

				wantReason := sessionshim.QuarantineSocketUnreachable
				if prep.wantTerminal {
					wantReason = sessionshim.QuarantineLineageConflict
				}

				// AC-2: quarantined with expected reason and refusal detail,
				// visible in daemon status and session-shim quarantine output,
				// adopted slot released, and published via adoption batch.
				if adopted := f.daemon.AdoptedSessionShims(); len(adopted) != 0 {
					t.Fatalf("AdoptedSessionShims() = %+v, want empty after quarantine", adopted)
				}
				status := f.daemon.SessionShimDiagnostics()
				if len(status.Adopted) != 0 {
					t.Fatalf("SessionShimDiagnostics().Adopted = %+v, want empty", status.Adopted)
				}
				if len(status.Quarantined) != 1 || status.Quarantined[0].Reason != wantReason {
					t.Fatalf("SessionShimDiagnostics().Quarantined = %+v, want 1 entry with reason %q", status.Quarantined, wantReason)
				}

				quarantined := f.daemon.QuarantinedSessions()
				if len(quarantined) != 1 {
					t.Fatalf("QuarantinedSessions() = %+v, want 1 entry", quarantined)
				}
				q := quarantined[0]
				if q.Reason != wantReason {
					t.Fatalf("quarantine reason = %q, want %q", q.Reason, wantReason)
				}
				if !q.Reason.Known() {
					t.Fatalf("quarantine reason %q is not in the closed registry", q.Reason)
				}
				if !q.ConsumesCapacity {
					t.Fatal("quarantined session has ConsumesCapacity=false, want true")
				}
				if prep.wantTerminal && !strings.Contains(q.Detail, prep.refusalText) {
					t.Fatalf("quarantine detail = %q, want it to contain refusal text %q", q.Detail, prep.refusalText)
				}

				adoptions, batches := f.snapshot()
				if adoptions != 0 {
					t.Fatalf("OnAdoption calls = %d, want 0 when preparation failed", adoptions)
				}
				if len(batches) == 0 {
					t.Fatal("expected quarantine publication through OnAdoptionBatch, got 0 batches")
				}
				lastBatch := batches[len(batches)-1]
				if len(lastBatch.Adopted) != 0 {
					t.Fatalf("published batch Adopted = %+v, want empty", lastBatch.Adopted)
				}
				if len(lastBatch.Quarantined) != 1 || lastBatch.Quarantined[0].Reason != wantReason {
					t.Fatalf("published batch Quarantined = %+v, want 1 entry with reason %q", lastBatch.Quarantined, wantReason)
				}

				// AC-3: no orphan keepalive is sent after the terminal answer.
				if prep.wantTerminal {
					beforeKA := f.daemon.sessionShimKeepaliveObservations(f.id)
					recBefore, recErr := f.registry.Get(f.id)
					if recErr != nil {
						t.Fatalf("registry.Get after quarantine: %v", recErr)
					}
					if mode.policy.Mode == ReadoptionFixedAttempts {
						if beforeKA.extensions != 0 || beforeKA.refusals != 0 {
							t.Fatalf("fixed mode sent keepalives on terminal attempt: %+v", beforeKA)
						}
					} else {
						// Keepalive goroutine has already stopped synchronously
						// before readopt returned; confirm no deadline extension
						// occurs past a full keepalive interval.
						time.Sleep(2 * mode.policy.KeepaliveInterval)
						afterKA := f.daemon.sessionShimKeepaliveObservations(f.id)
						if afterKA.extensions != beforeKA.extensions {
							t.Fatalf("keepalive extensions grew from %d to %d after terminal answer",
								beforeKA.extensions, afterKA.extensions)
						}
						recAfter, recErr := f.registry.Get(f.id)
						if recErr != nil {
							t.Fatalf("registry.Get after wait: %v", recErr)
						}
						if recAfter.OrphanDeadlineUnixNano != recBefore.OrphanDeadlineUnixNano {
							t.Fatalf("shim orphan deadline advanced from %d to %d after terminal answer",
								recBefore.OrphanDeadlineUnixNano, recAfter.OrphanDeadlineUnixNano)
						}
					}
				}

				// Requirement 5: quarantine must not kill the harness.
				if _, err := f.registry.GetTombstoneIncarnation(f.id, f.controller.Hello().ShimID, f.controller.Hello().ProcessEpoch); err == nil {
					t.Fatal("quarantine left a terminal tombstone; harness must not be killed")
				}
				if phase := f.recordPhase(t); phase == "exited" {
					t.Fatalf("record phase = %q after quarantine; harness must stay alive", phase)
				}
			})
		}
	}
}

// TestReadoptAfterControllerLossDispositionOnLineageConflict directly pins the
// exact disposition returned by readoptSessionShimAfterControllerLoss for every
// mode × prepare-error combination.
func TestReadoptAfterControllerLossDispositionOnLineageConflict(t *testing.T) {
	t.Parallel()
	for _, mode := range readoptConflictModes() {
		for _, prep := range readoptConflictPrepareCases() {
			t.Run(mode.name+"/"+prep.name, func(t *testing.T) {
				t.Parallel()
				f, prepareCalls, _ := newReadoptConflictFixture(t, mode, prep.err)
				lost := f.lostEntry(t)

				got := f.daemon.readoptSessionShimAfterControllerLoss(f.id, lost, 0)
				wantDisposition := mode.wantRetryDisposition
				if prep.wantTerminal {
					wantDisposition = readoptionLineageConflict
				}
				if got != wantDisposition {
					t.Fatalf("disposition = %d, want %d", got, wantDisposition)
				}
				gotCalls := prepareCalls.Load()
				if prep.wantTerminal {
					if gotCalls != 1 {
						t.Fatalf("prepare calls = %d, want 1", gotCalls)
					}
					if mode.policy.Mode == ReadoptionFixedAttempts {
						if ka := f.daemon.sessionShimKeepaliveObservations(f.id); ka.extensions != 0 || ka.refusals != 0 {
							t.Fatalf("fixed mode ran keepalive on terminal refusal: %+v", ka)
						}
					} else {
						before := f.daemon.sessionShimKeepaliveObservations(f.id)
						time.Sleep(2 * mode.policy.KeepaliveInterval)
						after := f.daemon.sessionShimKeepaliveObservations(f.id)
						if after.extensions != before.extensions {
							t.Fatalf("keepalive extensions grew from %d to %d after terminal answer",
								before.extensions, after.extensions)
						}
					}
				} else if gotCalls < mode.wantMinRetryPrepareCnt {
					t.Fatalf("prepare calls = %d, want at least %d", gotCalls, mode.wantMinRetryPrepareCnt)
				}
			})
		}
	}
}

// TestReadoptLineageConflictMidHoldStopsImmediately proves that once a lineage
// is already inside a continued window past its deadline OR inside a fixed-
// attempt hold past its budget, receiving ErrSessionShimLineageConflict ends
// the hold on that exact attempt, stops the orphan keepalive, and quarantines
// with QuarantineLineageConflict.
func TestReadoptLineageConflictMidHoldStopsImmediately(t *testing.T) {
	t.Parallel()
	const window = 5 * time.Second
	for _, tc := range []struct {
		name               string
		policy             SessionShimReadoptionPolicy
		conflictOnCall     int64
		waitForWindowCross bool
	}{
		{
			name: "continued-window-past-deadline",
			policy: SessionShimReadoptionPolicy{
				Mode:              ReadoptionLineageLive,
				Backoff:           time.Second,
				BackoffCap:        2 * time.Second,
				Window:            window,
				KeepaliveInterval: 30 * time.Millisecond,
			},
			waitForWindowCross: true,
		},
		{
			name: "fixed-attempt-hold-past-budget",
			policy: SessionShimReadoptionPolicy{
				Mode:       ReadoptionFixedAttempts,
				Attempts:   1,
				Backoff:    time.Millisecond,
				BackoffCap: time.Second,
			},
			conflictOnCall: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := newVirtualShimClock()
			started := clock.Now()
			var prepareCalls atomic.Int64
			var conflictCall atomic.Int64
			held := &heldPastWindowCounter{answer: func() bool { return true }}
			f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
				policy:         tc.policy,
				clock:          clock,
				lineageLive:    alwaysLive,
				heldPastWindow: held.predicate,
				prepare: func(context.Context, SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
					n := prepareCalls.Add(1)
					trigger := false
					if tc.waitForWindowCross {
						trigger = !clock.Now().Before(started.Add(window))
					} else {
						trigger = n >= tc.conflictOnCall
					}
					if trigger {
						conflictCall.CompareAndSwap(0, n)
						return sessionshim.PreparedAdoption{}, fmt.Errorf("mid-hold permanent refusal: %w", ErrSessionShimLineageConflict)
					}
					return sessionshim.PreparedAdoption{}, fmt.Errorf("transient outage: %w", ErrSessionShimAdoptionPrepareUnavailable)
				},
			})

			f.daemon.releaseShimIfLive(f.id, f.controller, shimStreamCarrierLost)

			if held.calls.Load() == 0 {
				t.Fatal("ReadoptionHeldPastWindow was never consulted; the hold never engaged")
			}
			gotConflictCall := conflictCall.Load()
			if gotConflictCall == 0 {
				t.Fatal("lineage conflict was never triggered")
			}
			if gotTotal := prepareCalls.Load(); gotTotal != gotConflictCall {
				t.Fatalf("prepare calls = %d after conflict on call %d; retried past terminal refusal", gotTotal, gotConflictCall)
			}
			quarantined := f.daemon.QuarantinedSessions()
			if len(quarantined) != 1 || quarantined[0].Reason != sessionshim.QuarantineLineageConflict {
				t.Fatalf("QuarantinedSessions() = %+v, want 1 entry with reason %q", quarantined, sessionshim.QuarantineLineageConflict)
			}
			if !strings.Contains(quarantined[0].Detail, "mid-hold permanent refusal") {
				t.Fatalf("quarantine detail = %q, want it to contain refusal text", quarantined[0].Detail)
			}
			if adopted := f.daemon.AdoptedSessionShims(); len(adopted) != 0 {
				t.Fatalf("AdoptedSessionShims() = %+v, want empty", adopted)
			}
			// Keepalive must have stopped synchronously before return.
			recBefore, err := f.registry.Get(f.id)
			if err != nil {
				t.Fatalf("registry.Get: %v", err)
			}
			time.Sleep(80 * time.Millisecond)
			recAfter, err := f.registry.Get(f.id)
			if err != nil {
				t.Fatalf("registry.Get after wait: %v", err)
			}
			if recAfter.OrphanDeadlineUnixNano != recBefore.OrphanDeadlineUnixNano {
				t.Fatalf("orphan deadline advanced from %d to %d after terminal refusal ended hold",
					recBefore.OrphanDeadlineUnixNano, recAfter.OrphanDeadlineUnixNano)
			}
		})
	}
}

// TestReadoptOncePreservesQuarantineCause verifies AC-4: the error returned by
// readoptSessionShimOnce for a quarantined candidate preserves the full
// underlying error chain for errors.Is/errors.As.
func TestReadoptOncePreservesQuarantineCause(t *testing.T) {
	t.Parallel()
	errDetail := errors.New("stale controller generation")
	for _, tc := range []struct {
		name           string
		prepareErr     error
		wantMatches    []error
		wantNotMatches []error
	}{
		{
			name:        "prepare conflict and lineage conflict",
			prepareErr:  fmt.Errorf("%w: %w", errDetail, errors.Join(ErrSessionShimAdoptionPrepareConflict, ErrSessionShimLineageConflict)),
			wantMatches: []error{sessionshim.ErrAdoptionPreparation, ErrSessionShimAdoptionPrepareConflict, ErrSessionShimLineageConflict, errDetail},
		},
		{
			name:           "lineage conflict alone",
			prepareErr:     fmt.Errorf("%w: %w", errDetail, ErrSessionShimLineageConflict),
			wantMatches:    []error{sessionshim.ErrAdoptionPreparation, ErrSessionShimLineageConflict, errDetail},
			wantNotMatches: []error{ErrSessionShimAdoptionPrepareConflict},
		},
		{
			name:           "prepare conflict alone",
			prepareErr:     fmt.Errorf("%w: %w", errDetail, ErrSessionShimAdoptionPrepareConflict),
			wantMatches:    []error{sessionshim.ErrAdoptionPreparation, ErrSessionShimAdoptionPrepareConflict, errDetail},
			wantNotMatches: []error{ErrSessionShimLineageConflict},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
				policy: SessionShimReadoptionPolicy{Attempts: 1, Backoff: time.Millisecond},
				prepare: func(context.Context, SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
					return sessionshim.PreparedAdoption{}, tc.prepareErr
				},
			})
			lost := f.lostEntry(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			err := f.daemon.readoptSessionShimOnce(
				ctx, f.registry, f.daemon.sessionShimConfig(), f.id, lost, lost.controller.Hello(), f.daemon.shimNow().UnixNano(),
			)
			if err == nil {
				t.Fatal("readoptSessionShimOnce returned nil, want quarantined error")
			}
			for _, want := range tc.wantMatches {
				if !errors.Is(err, want) {
					t.Errorf("errors.Is(%v, %v) = false, want true", err, want)
				}
			}
			for _, notWant := range tc.wantNotMatches {
				if errors.Is(err, notWant) {
					t.Errorf("errors.Is(%v, %v) = true, want false", err, notWant)
				}
			}
		})
	}
}

type capturedLogRecord struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type capturingSlogHandler struct {
	mu      sync.Mutex
	records []capturedLogRecord
}

func (h *capturingSlogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *capturingSlogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedLogRecord{
		level: r.Level,
		msg:   r.Message,
		attrs: attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *capturingSlogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *capturingSlogHandler) WithGroup(string) slog.Handler      { return h }

func (h *capturingSlogHandler) snapshot() []capturedLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]capturedLogRecord(nil), h.records...)
}

// TestReadoptLineageConflictLogsOnce verifies Requirement 6: a terminal lineage
// conflict logs one slog.Warn with session, attempt, and error attributes and
// does not log per retry.
func TestReadoptLineageConflictLogsOnce(t *testing.T) {
	handler := &capturingSlogHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(prev) })

	clock := newVirtualShimClock()
	f := newReadoptFixtureWithOptions(t, readoptFixtureOptions{
		policy: SessionShimReadoptionPolicy{
			Mode:              ReadoptionLineageLive,
			Backoff:           time.Second,
			BackoffCap:        4 * time.Second,
			Window:            10 * time.Second,
			KeepaliveInterval: 30 * time.Millisecond,
		},
		clock:       clock,
		lineageLive: alwaysLive,
		prepare: func(context.Context, SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error) {
			return sessionshim.PreparedAdoption{}, fmt.Errorf("permanent lineage conflict: %w", ErrSessionShimLineageConflict)
		},
	})
	lost := f.lostEntry(t)

	if got := f.daemon.readoptSessionShimAfterControllerLoss(f.id, lost, 0); got != readoptionLineageConflict {
		t.Fatalf("disposition = %d, want readoptionLineageConflict (%d)", got, readoptionLineageConflict)
	}

	var matched []capturedLogRecord
	for _, rec := range handler.snapshot() {
		if rec.level == slog.LevelWarn && strings.Contains(rec.msg, "permanently refused for this lineage") {
			matched = append(matched, rec)
		}
	}
	if len(matched) != 1 {
		t.Fatalf("found %d lineage-conflict Warn logs, want exactly 1: %+v", len(matched), matched)
	}
	rec := matched[0]
	if gotSession, ok := rec.attrs["session"].(string); !ok || gotSession != f.id.String() {
		t.Fatalf("Warn log session attr = %v, want %q", rec.attrs["session"], f.id.String())
	}
	if gotAttempt, ok := rec.attrs["attempt"].(int64); !ok || gotAttempt != 1 {
		t.Fatalf("Warn log attempt attr = %#v, want 1", rec.attrs["attempt"])
	}
	if rec.attrs["error"] == nil {
		t.Fatalf("Warn log missing error attr: %+v", rec.attrs)
	}
}
