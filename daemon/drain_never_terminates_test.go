package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/daemon/seatbudget"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/sessionshim"
)

// drainFixture is a daemon whose spawner owns one long-running session that
// never exits on its own. Every termination request is counted through the
// spawner's process-group seam, so a test can prove StopSession never ran.
type drainFixture struct {
	d       *Daemon
	spawner *WorkerSpawner
	srv     *Server
	stops   atomic.Int32
	stopAt  atomic.Int64
}

const drainFixtureSession = "long-running"

func newDrainFixture(t *testing.T, cfg *Config) *drainFixture {
	t.Helper()
	f := &drainFixture{}
	f.d = New(Options{})
	if cfg != nil {
		f.d.config = cfg
	}
	f.spawner = NewWorkerSpawner(SpawnerOptions{})
	f.spawner.terminateProcessGroup = func(*exec.Cmd) error {
		f.stopAt.CompareAndSwap(0, time.Now().UnixNano())
		f.stops.Add(1)
		return nil
	}
	f.spawner.mu.Lock()
	f.spawner.sessions[drainFixtureSession] = &spawnedSession{
		handle: SessionHandle{SessionID: drainFixtureSession},
		spec:   SessionSpec{SessionID: drainFixtureSession},
		cancel: func() {},
	}
	f.spawner.mu.Unlock()
	f.d.spawner = f.spawner
	f.d.setState(StateRunning)
	f.srv = NewServer(f.d)
	return f
}

// finishSession simulates the session exiting on its own.
func (f *drainFixture) finishSession() {
	f.spawner.mu.Lock()
	delete(f.spawner.sessions, drainFixtureSession)
	f.spawner.mu.Unlock()
}

// postDrain runs the drain handler in the background with ctx as the request
// context and returns the recorder once the handler has returned.
func (f *drainFixture) postDrain(ctx context.Context, body string) <-chan *responseDeadlineRecorder {
	done := make(chan *responseDeadlineRecorder, 1)
	recorder := &responseDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequest(http.MethodPost, "/api/daemon/drain", strings.NewReader(body)).WithContext(ctx)
	go func() {
		f.srv.handleDrain(recorder, req)
		done <- recorder
	}()
	return done
}

// awaitDraining waits until the drain has closed admission.
func (f *drainFixture) awaitDraining(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(testlimit.Hang)
	for f.d.State() != StateDraining || f.spawner.IsAccepting() {
		if time.Now().After(deadline) {
			t.Fatalf("drain never began: state=%q accepting=%v", f.d.State(), f.spawner.IsAccepting())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// assertNoStopFor holds for d and fails if any termination was requested.
func (f *drainFixture) assertNoStopFor(t *testing.T, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if n := f.stops.Load(); n != 0 {
			t.Fatalf("StopSession ran %d time(s); a drain must not terminate this session", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func awaitDrainResponse(t *testing.T, done <-chan *responseDeadlineRecorder) *responseDeadlineRecorder {
	t.Helper()
	select {
	case rec := <-done:
		return rec
	case <-time.After(testlimit.Hang):
		t.Fatal("drain handler did not return")
		return nil
	}
}

// drainActionResponse mirrors the wire shape of the drain response body.
type drainActionResponse struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

func decodeDrainResponse(t *testing.T, rec *responseDeadlineRecorder) drainActionResponse {
	t.Helper()
	var resp drainActionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode drain response %q: %v", rec.Body.String(), err)
	}
	return resp
}

// TestDrainWithoutDeadlineNeverTerminates pins that a drain request with no
// explicit positive timeout waits for the session for as long as it runs and
// never terminates it — neither via the auto-update drain timeout nor via a
// built-in 30 s default.
func TestDrainWithoutDeadlineNeverTerminates(t *testing.T) {
	t.Parallel()
	autoUpdateTimeout := &Config{AutoUpdate: AutoUpdateConfig{DrainTimeoutSeconds: 1}}
	for _, tc := range []struct {
		name string
		cfg  *Config
		body string
	}{
		{name: "empty body with auto-update drain timeout", cfg: autoUpdateTimeout, body: ``},
		{name: "omitted timeout with auto-update drain timeout", cfg: autoUpdateTimeout, body: `{}`},
		{name: "zero timeout with auto-update drain timeout", cfg: autoUpdateTimeout, body: `{"timeoutSeconds":0}`},
		{name: "negative timeout with auto-update drain timeout", cfg: autoUpdateTimeout, body: `{"timeoutSeconds":-5}`},
		{name: "zero timeout without config", cfg: nil, body: `{"timeoutSeconds":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newDrainFixture(t, tc.cfg)
			done := f.postDrain(context.Background(), tc.body)
			f.awaitDraining(t)

			// Longer than the configured auto-update drain timeout.
			f.assertNoStopFor(t, 1500*time.Millisecond)
			select {
			case rec := <-done:
				t.Fatalf("drain returned %d %q while the session was still running", rec.Code, rec.Body.String())
			default:
			}

			f.finishSession()
			rec := awaitDrainResponse(t, done)
			if rec.Code != http.StatusOK {
				t.Fatalf("drain status = %d (%s), want 200", rec.Code, rec.Body.String())
			}
			if !decodeDrainResponse(t, rec).OK {
				t.Fatalf("drain response not OK: %s", rec.Body.String())
			}
			if n := f.stops.Load(); n != 0 {
				t.Fatalf("StopSession ran %d time(s) during a drain without a deadline", n)
			}
		})
	}
}

// TestDrainHasNoDefaultResponseDeadline pins that the silent 30 s (or
// auto-update) fallback is gone: without an explicit timeout the handler
// clears the response write deadline instead of deriving one.
func TestDrainHasNoDefaultResponseDeadline(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cfg  *Config
		body string
	}{
		{name: "no config", body: `{}`},
		{name: "auto-update drain timeout configured", cfg: &Config{AutoUpdate: AutoUpdateConfig{DrainTimeoutSeconds: 600}}, body: `{"timeoutSeconds":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := New(Options{})
			if tc.cfg != nil {
				d.config = tc.cfg
			}
			d.setState(StateRunning)
			srv := NewServer(d)
			recorder := &responseDeadlineRecorder{
				ResponseRecorder: httptest.NewRecorder(),
				writeDeadline:    time.Unix(1, 0), // sentinel: the handler must clear it
			}
			req := httptest.NewRequest(http.MethodPost, "/api/daemon/drain", strings.NewReader(tc.body))

			srv.handleDrain(recorder, req)

			if recorder.Code != http.StatusOK {
				t.Fatalf("drain status = %d, want 200", recorder.Code)
			}
			if !recorder.writeDeadline.IsZero() {
				t.Fatalf("write deadline = %s, want none (no default drain deadline)", recorder.writeDeadline)
			}
			if msg := decodeDrainResponse(t, recorder).Message; strings.Contains(msg, "timeout") {
				t.Fatalf("drain message %q reports a timeout that was never requested", msg)
			}
		})
	}
}

// TestDrainClientDisconnectNeverTerminates pins that cancelling the request
// (a client Ctrl-C) ends only the caller's wait: the daemon stays draining and
// the session keeps running, with or without an explicit deadline.
func TestDrainClientDisconnectNeverTerminates(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "no deadline", body: `{}`},
		{name: "explicit deadline not yet elapsed", body: `{"timeoutSeconds":60}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newDrainFixture(t, nil)
			ctx, disconnect := context.WithCancel(context.Background())
			defer disconnect()
			done := f.postDrain(ctx, tc.body)
			f.awaitDraining(t)

			disconnect()
			rec := awaitDrainResponse(t, done)
			if decodeDrainResponse(t, rec).OK {
				t.Fatalf("drain reported success after disconnect with a running session: %s", rec.Body.String())
			}
			f.assertNoStopFor(t, 200*time.Millisecond)
			if f.d.State() != StateDraining || f.spawner.IsAccepting() {
				t.Fatalf("after disconnect state/accepting = (%q, %v), want (draining, false)", f.d.State(), f.spawner.IsAccepting())
			}
			if len(f.spawner.ActiveSessions()) != 1 {
				t.Fatal("session left the registry after a client disconnect")
			}
		})
	}
}

// TestDrainExplicitDeadline pins the opt-in: an explicit positive timeout
// terminates the still-running session, but only after it elapses and only
// while that drain is still the active one.
func TestDrainExplicitDeadline(t *testing.T) {
	t.Parallel()

	t.Run("deadline elapses", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			f := newDrainFixture(t, nil)
			start := time.Now()
			done := f.postDrain(context.Background(), `{"timeoutSeconds":1}`)
			rec := awaitDrainResponse(t, done)
			if rec.Code != http.StatusConflict {
				t.Fatalf("drain status = %d (%s), want 409 incomplete", rec.Code, rec.Body.String())
			}
			if f.stops.Load() != 1 {
				t.Fatalf("StopSession ran %d time(s), want 1 after the explicit deadline", f.stops.Load())
			}
			if elapsed := time.Unix(0, f.stopAt.Load()).Sub(start); elapsed < time.Second {
				t.Fatalf("StopSession ran after %s, before the 1s deadline elapsed", elapsed)
			}
		})
	})

	t.Run("newer drain without deadline withdraws it", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			f := newDrainFixture(t, nil)
			first := f.postDrain(context.Background(), `{"timeoutSeconds":1}`)
			f.awaitDraining(t)
			second := f.postDrain(context.Background(), `{}`)

			rec := awaitDrainResponse(t, first)
			if decodeDrainResponse(t, rec).OK {
				t.Fatalf("superseded drain reported success: %s", rec.Body.String())
			}
			f.assertNoStopFor(t, 1500*time.Millisecond)
			f.finishSession()
			if rec := awaitDrainResponse(t, second); rec.Code != http.StatusOK {
				t.Fatalf("newer drain status = %d (%s), want 200", rec.Code, rec.Body.String())
			}
		})
	})
}

// TestPauseDuringDrainCancelsPendingTermination pins draining → paused: Pause
// succeeds while a drain with an explicit deadline is waiting, and the
// deadline never terminates the session afterwards.
func TestPauseDuringDrainCancelsPendingTermination(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newDrainFixture(t, nil)
		done := f.postDrain(context.Background(), `{"timeoutSeconds":1}`)
		f.awaitDraining(t)

		if !f.d.Pause() {
			t.Fatalf("Pause during drain refused (state %q)", f.d.State())
		}
		if f.d.State() != StatePaused || f.spawner.IsAccepting() {
			t.Fatalf("after Pause state/accepting = (%q, %v), want (paused, false)", f.d.State(), f.spawner.IsAccepting())
		}
		rec := awaitDrainResponse(t, done)
		if resp := decodeDrainResponse(t, rec); resp.OK || !strings.Contains(resp.Message, "pause") {
			t.Fatalf("drain response after Pause = %s, want a not-OK cancellation by pause", rec.Body.String())
		}
		f.assertNoStopFor(t, 1500*time.Millisecond)
		if f.d.State() != StatePaused {
			t.Fatalf("state = %q after the withdrawn deadline, want paused", f.d.State())
		}
		if f.d.Pause() {
			t.Fatal("Pause from paused reported a transition")
		}
	})
}

// TestResumeDuringDrainCancelsPendingTermination pins draining → running.
func TestResumeDuringDrainCancelsPendingTermination(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newDrainFixture(t, nil)
		done := f.postDrain(context.Background(), `{"timeoutSeconds":1}`)
		f.awaitDraining(t)

		if err := f.d.ResumeContext(context.Background()); err != nil {
			t.Fatalf("Resume during drain: %v", err)
		}
		if f.d.State() != StateRunning || !f.spawner.IsAccepting() {
			t.Fatalf("after Resume state/accepting = (%q, %v), want (running, true)", f.d.State(), f.spawner.IsAccepting())
		}
		rec := awaitDrainResponse(t, done)
		if resp := decodeDrainResponse(t, rec); resp.OK || !strings.Contains(resp.Message, "resume") {
			t.Fatalf("drain response after Resume = %s, want a not-OK cancellation by resume", rec.Body.String())
		}
		f.assertNoStopFor(t, 1500*time.Millisecond)
	})
}

func (f *drainFixture) awaitDirectOwnedDraining(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(testlimit.Hang)
	for f.d.State() != StateDraining || f.d.DrainMode() != afclient.DrainModeDirectOwned || !f.spawner.IsDrainingDirectOwned() {
		if time.Now().After(deadline) {
			t.Fatalf("direct_owned drain never began: state=%q drainMode=%q spawnerDirectDrain=%v",
				f.d.State(), f.d.DrainMode(), f.spawner.IsDrainingDirectOwned())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestDrainDirectOwned_LifecycleTable covers direct_owned drain completion,
// shim-only immediate completion, Pause, Resume, newer drain, restart prepare,
// update, Stop, and client disconnect, proving zero StopSession calls on
// direct_owned drain's account.
func TestDrainDirectOwned_LifecycleTable(t *testing.T) {
	t.Parallel()

	t.Run("shim_only_immediate_200", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{`{}`, `{"mode":"all"}`, `{"mode":"direct_owned"}`} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				f := newDrainFixture(t, nil)
				f.finishSession() // zero direct-owned sessions
				// Add a shim-owned session; neither drain mode may wait for or signal it.
				shimID := sessionshim.Identity{OrgID: "org", SessionID: "shim-only"}
				f.d.shims.mu.Lock()
				f.d.shims.adopted[shimID] = adoptedShim{
					shimID: "shim-id-1",
					handle: SessionHandle{SessionID: shimID.SessionID, State: SessionRunning, Ownership: afclient.SessionOwnershipShim},
				}
				f.d.shims.mu.Unlock()

				rec := awaitDrainResponse(t, f.postDrain(context.Background(), mode))
				if rec.Code != http.StatusOK || !decodeDrainResponse(t, rec).OK {
					t.Fatalf("drain(%s) with only shim sessions = %d %s, want 200 OK", mode, rec.Code, rec.Body.String())
				}
				if f.stops.Load() != 0 {
					t.Fatalf("StopSession ran %d time(s), want 0", f.stops.Load())
				}
			})
		}
	})

	t.Run("complete_while_shim_launches_admitted_and_direct_refused", func(t *testing.T) {
		t.Parallel()
		f := newDrainFixture(t, nil)
		project := ProjectConfig{ID: "p", Repository: "github.com/a/b"}
		f.spawner.SetProjects([]ProjectConfig{project})
		f.spawner.opts.ShimOwnershipDecision = func(spec SessionSpec) (bool, string) {
			if spec.Mode == interactiveRunMode {
				return true, ""
			}
			return false, afclient.DirectOwnershipReasonModeNotEligible
		}
		f.spawner.opts.ShimSpawn = func(spec SessionSpec, _ ProjectConfig, _ []string) (*SessionHandle, error) {
			return &SessionHandle{SessionID: spec.SessionID, State: SessionRunning, Ownership: afclient.SessionOwnershipShim}, nil
		}

		done := f.postDrain(context.Background(), `{"mode":"direct_owned"}`)
		f.awaitDirectOwnedDraining(t)

		// Status reports draining with drainMode=direct_owned.
		statusRec := httptest.NewRecorder()
		f.srv.handleStatus(statusRec, httptest.NewRequest(http.MethodGet, "/api/daemon/status", nil))
		var status afclient.DaemonStatusResponse
		if err := json.Unmarshal(statusRec.Body.Bytes(), &status); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		if status.Status != afclient.DaemonDraining || status.DrainMode != afclient.DrainModeDirectOwned {
			t.Fatalf("status = (%q, drainMode=%q), want (draining, direct_owned)", status.Status, status.DrainMode)
		}

		// Shim-selected launch is admitted through Daemon.AcceptWork during direct_owned drain.
		shimHandle, err := f.d.AcceptWork(SessionSpec{SessionID: "new-shim", Repository: project.Repository, Mode: interactiveRunMode})
		if err != nil {
			t.Fatalf("AcceptWork(shim) during direct_owned drain: %v", err)
		}
		if shimHandle.Ownership != afclient.SessionOwnershipShim {
			t.Fatalf("shimHandle.Ownership = %q, want shim", shimHandle.Ownership)
		}

		// Direct-path launch is refused with typed retryable error.
		_, err = f.d.AcceptWork(SessionSpec{SessionID: "new-direct", Repository: project.Repository})
		var drainErr *DirectOwnedDrainAdmissionError
		if !errors.As(err, &drainErr) || !drainErr.Retryable() {
			t.Fatalf("AcceptWork(direct) error = %v, want retryable *DirectOwnedDrainAdmissionError", err)
		}

		// Direct session finishes on its own -> drain returns 200 with zero stops.
		f.finishSession()
		rec := awaitDrainResponse(t, done)
		if rec.Code != http.StatusOK || !decodeDrainResponse(t, rec).OK {
			t.Fatalf("drain response = %d %s, want 200 OK", rec.Code, rec.Body.String())
		}
		if f.stops.Load() != 0 {
			t.Fatalf("StopSession ran %d time(s), want 0", f.stops.Load())
		}
	})

	for _, tc := range []struct {
		name            string
		supersede       func(t *testing.T, f *drainFixture, cancelClient context.CancelFunc)
		wantState       State
		wantDrainMode   afclient.DrainMode
		wantMaxStops    int32
		wantWaitOK      bool
		wantMsgContains string
	}{
		{
			name: "pause supersedes without terminating",
			supersede: func(t *testing.T, f *drainFixture, _ context.CancelFunc) {
				if !f.d.Pause() {
					t.Fatal("Pause during direct_owned drain returned false")
				}
			},
			wantState:       StatePaused,
			wantDrainMode:   "",
			wantMaxStops:    0,
			wantMsgContains: "pause",
		},
		{
			name: "resume supersedes without terminating",
			supersede: func(t *testing.T, f *drainFixture, _ context.CancelFunc) {
				if err := f.d.ResumeContext(context.Background()); err != nil {
					t.Fatalf("Resume during direct_owned drain: %v", err)
				}
			},
			wantState:       StateRunning,
			wantDrainMode:   "",
			wantMaxStops:    0,
			wantMsgContains: "resume",
		},
		{
			name: "newer all drain supersedes without terminating",
			supersede: func(t *testing.T, f *drainFixture, _ context.CancelFunc) {
				second := f.postDrain(context.Background(), `{"mode":"all"}`)
				deadline := time.Now().Add(testlimit.Hang)
				for (f.d.DrainMode() != afclient.DrainModeAll || f.spawner.IsDrainingDirectOwned()) && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
				if f.d.DrainMode() != afclient.DrainModeAll || f.spawner.IsDrainingDirectOwned() {
					t.Fatalf("newer all drain never superseded direct_owned drain: mode=%q directDrain=%v", f.d.DrainMode(), f.spawner.IsDrainingDirectOwned())
				}
				f.finishSession()
				if rec := awaitDrainResponse(t, second); rec.Code != http.StatusOK {
					t.Fatalf("second drain = %d %s, want 200", rec.Code, rec.Body.String())
				}
			},
			wantState:       StateDraining,
			wantDrainMode:   afclient.DrainModeAll,
			wantMaxStops:    0,
			wantMsgContains: "superseded",
		},
		{
			name: "restart prepare supersedes without terminating",
			supersede: func(t *testing.T, f *drainFixture, _ context.CancelFunc) {
				_, err := f.d.PrepareRestart(context.Background())
				if !errors.Is(err, ErrRestartPreflightRefused) {
					t.Fatalf("PrepareRestart = %v, want direct_owned refusal", err)
				}
			},
			wantState:       StateDraining,
			wantDrainMode:   afclient.DrainModeDirectOwned,
			wantMaxStops:    0,
			wantMsgContains: "superseded",
		},
		{
			name: "manual update supersedes without terminating",
			supersede: func(t *testing.T, f *drainFixture, _ context.CancelFunc) {
				f.d.config = &Config{}
				_, err := f.d.Update(context.Background())
				if !errors.Is(err, ErrRestartPreflightRefused) {
					t.Fatalf("Update = %v, want direct_owned refusal", err)
				}
			},
			wantState:       StateDraining,
			wantDrainMode:   afclient.DrainModeDirectOwned,
			wantMaxStops:    0,
			wantMsgContains: "superseded",
		},
		{
			name: "client disconnect keeps direct_owned drain active without terminating",
			supersede: func(_ *testing.T, _ *drainFixture, cancelClient context.CancelFunc) {
				cancelClient()
			},
			wantState:     StateDraining,
			wantDrainMode: afclient.DrainModeDirectOwned,
			wantMaxStops:  0,
		},
		{
			name: "stop supersedes direct_owned drain",
			supersede: func(_ *testing.T, f *drainFixture, _ context.CancelFunc) {
				stopCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()
				_ = f.d.Stop(stopCtx)
			},
			wantState:       StateDraining,
			wantDrainMode:   afclient.DrainModeAll,
			wantMaxStops:    1, // Stop itself owns termination, never direct_owned drain
			wantMsgContains: "superseded",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newDrainFixture(t, nil)
			clientCtx, cancelClient := context.WithCancel(context.Background())
			defer cancelClient()
			done := f.postDrain(clientCtx, `{"mode":"direct_owned"}`)
			f.awaitDirectOwnedDraining(t)

			tc.supersede(t, f, cancelClient)
			rec := awaitDrainResponse(t, done)
			resp := decodeDrainResponse(t, rec)
			if resp.OK != tc.wantWaitOK {
				t.Fatalf("drain OK = %v (%s), want %v", resp.OK, rec.Body.String(), tc.wantWaitOK)
			}
			if tc.wantMsgContains != "" && !strings.Contains(resp.Message, tc.wantMsgContains) {
				t.Fatalf("drain message = %q, want substring %q", resp.Message, tc.wantMsgContains)
			}
			if f.d.State() != tc.wantState {
				t.Fatalf("state = %q, want %q", f.d.State(), tc.wantState)
			}
			if f.d.DrainMode() != tc.wantDrainMode {
				t.Fatalf("drainMode = %q, want %q", f.d.DrainMode(), tc.wantDrainMode)
			}
			if tc.wantMaxStops == 0 {
				f.assertNoStopFor(t, 150*time.Millisecond)
			} else if f.stops.Load() > tc.wantMaxStops {
				t.Fatalf("StopSession ran %d time(s), want <= %d", f.stops.Load(), tc.wantMaxStops)
			}
		})
	}
}

func TestPollClaimGate_DirectOwnedDrain(t *testing.T) {
	t.Parallel()

	markShimReady := func(d *Daemon) {
		d.shims.mu.Lock()
		d.shims.adoptionComplete = true
		d.shims.carrierActivationComplete = true
		d.shims.mu.Unlock()
	}

	for _, tc := range []struct {
		name        string
		build       func() *Daemon
		wantBlocked bool
		wantReason  string
	}{
		{
			name: "ownership disabled in direct_owned drain blocks polling",
			build: func() *Daemon {
				d := New(Options{})
				d.setDrainMode(afclient.DrainModeDirectOwned)
				d.setState(StateDraining)
				return d
			},
			wantBlocked: true,
			wantReason:  "daemon is draining direct-owned sessions",
		},
		{
			name: "adoption_only (ownership disabled) in direct_owned drain blocks polling",
			build: func() *Daemon {
				d := New(Options{SessionShim: SessionShimConfig{EnableAdoption: true, EnableOwnership: false}})
				markShimReady(d)
				d.setDrainMode(afclient.DrainModeDirectOwned)
				d.setState(StateDraining)
				return d
			},
			wantBlocked: true,
			wantReason:  "daemon is draining direct-owned sessions",
		},
		{
			name: "composition pending in direct_owned drain blocks polling",
			build: func() *Daemon {
				d := New(Options{SessionShim: SessionShimConfig{EnableOwnership: true}})
				markShimReady(d)
				id := *d.shimIdentity()
				id.pendingComposition = true
				d.shimIdentityRef.Store(&id)
				d.setDrainMode(afclient.DrainModeDirectOwned)
				d.setState(StateDraining)
				return d
			},
			wantBlocked: true,
			wantReason:  "daemon is draining direct-owned sessions",
		},
		{
			name: "ownership enabled but headless not shim-eligible blocks polling",
			build: func() *Daemon {
				d := New(Options{SessionShim: SessionShimConfig{EnableOwnership: true}})
				markShimReady(d)
				d.spawner = NewWorkerSpawner(SpawnerOptions{
					ShimOwnershipDecision: d.shimOwnershipDecision,
				})
				d.setDrainMode(afclient.DrainModeDirectOwned)
				d.setState(StateDraining)
				return d
			},
			wantBlocked: true,
			wantReason:  "daemon is draining direct-owned sessions",
		},
		{
			name: "headless switch on with usable kill scope allows polling",
			build: func() *Daemon {
				d := New(Options{SessionShim: SessionShimConfig{
					EnableOwnership:         true,
					EnableHeadlessOwnership: true,
				}})
				d.shimScope = linuxSystemdShimScope()
				markShimReady(d)
				d.spawner = NewWorkerSpawner(SpawnerOptions{
					ShimOwnershipDecision: d.shimOwnershipDecision,
				})
				d.setDrainMode(afclient.DrainModeDirectOwned)
				d.setState(StateDraining)
				return d
			},
			wantBlocked: false,
			wantReason:  "",
		},
		{
			name: "headless switch on without usable kill scope blocks polling",
			build: func() *Daemon {
				d := New(Options{SessionShim: SessionShimConfig{
					EnableOwnership:         true,
					EnableHeadlessOwnership: true,
				}})
				d.shimScope = shimScopeProbe{
					goos:      "linux",
					placement: func() seatbudget.Placement { return seatbudget.PlacementNone },
				}
				markShimReady(d)
				d.spawner = NewWorkerSpawner(SpawnerOptions{
					ShimOwnershipDecision: d.shimOwnershipDecision,
				})
				d.setDrainMode(afclient.DrainModeDirectOwned)
				d.setState(StateDraining)
				return d
			},
			wantBlocked: true,
			wantReason:  "daemon is draining direct-owned sessions",
		},
		{
			name: "ownership enabled and both headless and interactive shim-eligible allows polling",
			build: func() *Daemon {
				d := New(Options{SessionShim: SessionShimConfig{EnableOwnership: true}})
				markShimReady(d)
				d.spawner = NewWorkerSpawner(SpawnerOptions{
					ShimOwnershipDecision: func(SessionSpec) (bool, string) { return true, "" },
				})
				d.setDrainMode(afclient.DrainModeDirectOwned)
				d.setState(StateDraining)
				return d
			},
			wantBlocked: false,
			wantReason:  "",
		},
		{
			name: "all drain mode blocks polling with draining reason",
			build: func() *Daemon {
				d := New(Options{})
				d.setDrainMode(afclient.DrainModeAll)
				d.setState(StateDraining)
				return d
			},
			wantBlocked: true,
			wantReason:  claimSuspendedReasonDraining,
		},
		{
			name: "running state allows polling",
			build: func() *Daemon {
				d := New(Options{})
				d.setState(StateRunning)
				return d
			},
			wantBlocked: false,
			wantReason:  "",
		},
		{
			name: "scheduler direct_owned drain with ownership disabled blocks polling",
			build: func() *Daemon {
				d := New(Options{})
				d.spawner = NewWorkerSpawner(SpawnerOptions{})
				d.setState(StateRunning)
				if _, entered := d.enterSchedulerDirectOwnedDrain(context.Background()); !entered {
					t.Fatal("enterSchedulerDirectOwnedDrain returned false")
				}
				return d
			},
			wantBlocked: true,
			wantReason:  "daemon is draining direct-owned sessions",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := tc.build()
			blocked, reason := d.PollClaimGate()()
			if blocked != tc.wantBlocked || reason != tc.wantReason {
				t.Fatalf("PollClaimGate()() = (blocked=%v, reason=%q), want (blocked=%v, reason=%q)",
					blocked, reason, tc.wantBlocked, tc.wantReason)
			}
		})
	}
}
