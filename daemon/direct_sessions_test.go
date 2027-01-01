package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
)

func launchDirect(t *testing.T, d *Daemon, id string) int {
	t.Helper()
	s := d.Spawner()
	s.SetProjectConfiguration([]ProjectConfig{{ID: "test", Repository: "https://example.org/repo"}}, []string{"test"})
	if err := s.SetMaxConcurrentSessions(2); err != nil {
		t.Fatal(err)
	}
	h, err := s.AcceptWork(SessionSpec{SessionID: id, Repository: "test", Ref: "main"})
	if err != nil {
		t.Fatal(err)
	}
	return h.PID
}

func TestDirectSessionsCrash(t *testing.T) {
	if dir := os.Getenv("TEST_DIRECT_HOST"); dir != "" {
		d := New(Options{
			ConfigPath:           filepath.Join(dir, "daemon.yaml"),
			JWTPath:              filepath.Join(dir, "daemon.jwt"),
			SkipWizard:           true,
			SessionShimStandDown: true,
			SpawnerOptions:       SpawnerOptions{WorkerCommand: []string{"/bin/sh", "-c", `for i in $(seq 1 600); do [ -f "$1/$DONMAI_SESSION_ID" ] && exit 0; sleep 0.1; done`, "worker", dir}},
		})
		if err := d.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		pid := launchDirect(t, d, "first")
		launchDirect(t, d, "second")
		p, err := sessionshim.ProcessIdentityFor(pid)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := durableAtomicReplace(dir, "ready", b, 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		return
	}
	t.Parallel()
	h := newParallelCompositionHarness(t)
	dir := filepath.Dir(h.daemon.opts.JWTPath)
	release := func(id string) {
		if err := durableAtomicReplace(dir, id, nil, 0o600); err != nil {
			t.Error(err)
		}
	}
	defer release("first")
	defer release("second")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(dir, "test-host")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "./test-host", "-test.run=^TestDirectSessionsCrash$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TEST_DIRECT_HOST="+dir)
	cmd.Stderr = os.Stderr
	cmd.Stdout = os.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var first sessionshim.ProcessIdentity
	waitForCondition(t, 10*time.Second, "host launch", func() bool {
		b, e := os.ReadFile(filepath.Join(dir, "ready"))
		return e == nil && json.Unmarshal(b, &first) == nil
	})
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if cmd.Wait() == nil {
		t.Fatal("host exited normally")
	}
	release("first")
	waitForCondition(t, 5*time.Second, "first exit", func() bool { alive, e := first.Alive(); return e == nil && !alive })
	h.mu.Lock()
	h.registerReply = func(w http.ResponseWriter, _ []byte) bool {
		_, _ = w.Write([]byte(`{"workerId":"worker-composition","runtimeToken":"runtime-composition","heartbeatInterval":3600000,"pollInterval":3600000,"deadSessionsAccepted":["first","second"]}`))
		return true
	}
	h.mu.Unlock()
	h.start(t.Context())
	noPause(h.daemon)
	report := func(index int) []DeadSession {
		t.Helper()
		bodies := h.registrations()
		if len(bodies) != index+1 {
			t.Fatalf("got %d registrations, want %d", len(bodies), index+1)
		}
		var req RegisterRequest
		if err := json.Unmarshal(bodies[index], &req); err != nil {
			t.Fatal(err)
		}
		if req.HostInfo == nil || req.HostInfo.StartedAt != h.daemon.StartedAt().UTC().Format(time.RFC3339) {
			t.Fatal("registration without the start time of this daemon")
		}
		return req.DeadSessions
	}
	// Registration 0 came from the daemon that was killed. The start itself
	// makes none, because the cached one is still good.
	waitForCondition(t, 6*time.Second, "first report", func() bool { return len(h.registrations()) >= 2 })
	if dead := report(1); len(dead) != 1 || dead[0].SessionID != "first" || dead[0].StartedAt.UnixNano() != first.StartedAt {
		t.Fatalf("reported %+v, want only the first session with its start time", dead)
	}
	time.Sleep(10 * time.Second)
	report(1)
	release("second")
	waitForCondition(t, 6*time.Second, "late report", func() bool { return len(h.registrations()) >= 3 })
	if dead := report(2); len(dead) != 1 || dead[0].SessionID != "second" || dead[0].StartedAt.IsZero() {
		t.Fatalf("reported %+v, want only the second session", dead)
	}
	if _, err := h.daemon.credentials.Reregister(t.Context()); err != nil {
		t.Fatal(err)
	}
	if dead := report(3); dead != nil {
		t.Fatalf("an ordinary registration carried a report: %+v", dead)
	}
}

// noPause lets the watcher report at every check.
func noPause(d *Daemon) {
	d.credentials.mu.Lock()
	defer d.credentials.mu.Unlock()
	d.credentials.opts.Registration.MinReregisterInterval = -1
}

// needsIdentity fails when a report could replace the identity at this moment.
func needsIdentity(t *testing.T, d *Daemon) {
	t.Helper()
	if d.identityUse.TryLock() {
		d.identityUse.Unlock()
		t.Error("a report of dead sessions can run during this step")
	}
}

// saveDirect writes the list an earlier daemon would have left.
func saveDirect(t *testing.T, path string, workers map[string]directWorker) {
	t.Helper()
	l := loadDirectSessions(path)
	l.workers, l.dirty = workers, true
	if l.save(); l.dirty {
		t.Fatal("list not saved")
	}
}

// savedDirect reads the file without loadDirectSessions, which also removes the
// temporary file of a daemon with the same process number: here the one under test.
func savedDirect(path string) map[string]directWorker {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var file directSessionFile
	var workers map[string]directWorker
	if json.Unmarshal(b, &file) != nil || json.Unmarshal(file.Workers, &workers) != nil {
		return nil
	}
	return workers
}

func reportIn(t *testing.T, body []byte) []DeadSession {
	t.Helper()
	var req RegisterRequest
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatal(err)
	}
	return req.DeadSessions
}

func TestDirectSessionsReportsOnlyProvenDeaths(t *testing.T) {
	t.Parallel()
	h := newParallelCompositionHarness(t)
	path := h.daemon.opts.JWTPath + ".sessions"
	live, err := sessionshim.Self()
	if err != nil {
		t.Fatal(err)
	}
	gone := goneWorker(t)
	saveDirect(t, path, map[string]directWorker{
		"reused": gone, "live": {ProcessIdentity: live}, "unknown": {},
		"unpinned": {ProcessIdentity: sessionshim.ProcessIdentity{PID: live.PID}},
	})
	h.registerReply = func(w http.ResponseWriter, _ []byte) bool {
		_, _ = w.Write([]byte(`{"workerId":"worker-composition","runtimeToken":"runtime-composition","heartbeatInterval":3600000,"pollInterval":3600000,"deadSessionsAccepted":["reused","unknown","live"]}`))
		return true
	}
	h.start(t.Context())
	waitForCondition(t, 6*time.Second, "settled report", func() bool { return len(savedDirect(path)) == 3 })
	bodies := h.registrations()
	if len(bodies) != 2 || reportIn(t, bodies[0]) != nil {
		t.Fatalf("got %d registrations, want an ordinary one and the report", len(bodies))
	}
	if dead := reportIn(t, bodies[1]); len(dead) != 1 || dead[0].SessionID != "reused" || dead[0].StartedAt.UnixNano() != gone.StartedAt {
		t.Fatalf("wrong report %+v", dead)
	}
	if _, ok := savedDirect(path)["reused"]; ok {
		t.Fatal("accepted entry stayed")
	}
}

func TestDirectSessionsDamagedFile(t *testing.T) {
	for name, damage := range map[string]func(*testing.T, string){
		"missing":   func(t *testing.T, path string) { must(t, os.Remove(path)) },
		"truncated": func(t *testing.T, path string) { must(t, os.Truncate(path, 20)) },
		"corrupt": func(t *testing.T, path string) {
			b, err := os.ReadFile(path)
			must(t, err)
			must(t, durableAtomicReplace(filepath.Dir(path), filepath.Base(path), bytes.Replace(b, []byte("reused"), []byte("broken"), 1), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCompositionHarness(t)
			path := h.daemon.opts.JWTPath + ".sessions"
			saveDirect(t, path, map[string]directWorker{"reused": goneWorker(t)})
			damage(t, path)
			h.start(t.Context())
			if h.daemon.directWatchDone != nil {
				t.Fatal("damaged file is watched")
			}
			h.daemon.Spawner().direct.begin("next")
			if got := savedDirect(path); len(got) != 1 {
				t.Fatalf("list holds %d entries, want the new one", len(got))
			}
		})
	}
}

// A file this daemon may not trust or cannot read stays as it is. Nothing is
// reported and nothing recorded, and sessions run as usual.
func TestDirectSessionsRejectedFile(t *testing.T) {
	for name, reject := range map[string]func(*testing.T, string){
		"open permissions": func(t *testing.T, path string) { must(t, os.Chmod(path, 0o644)) }, //nolint:gosec // G302: the case under test
		"unreadable": func(t *testing.T, path string) {
			must(t, os.Remove(path))
			must(t, os.Mkdir(path, 0o700))
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCompositionHarness(t)
			h.daemon.opts.SpawnerOptions.WorkerCommand = []string{"/bin/sh", "-c", "exit 0"}
			path := h.daemon.opts.JWTPath + ".sessions"
			saveDirect(t, path, map[string]directWorker{"gone": goneWorker(t)})
			reject(t, path)
			before, err := os.Lstat(path)
			must(t, err)
			h.start(t.Context())
			if h.daemon.Spawner().direct != nil || h.daemon.directWatchDone != nil {
				t.Fatal("rejected file is in use")
			}
			launchDirect(t, h.daemon, "next")
			waitForActiveCount(t, h.daemon.Spawner(), 0)
			must(t, h.daemon.Stop(t.Context()))
			after, err := os.Lstat(path)
			must(t, err)
			if !os.SameFile(before, after) || before.Mode() != after.Mode() || before.Size() != after.Size() {
				t.Fatal("rejected file was changed")
			}
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// An orchestrator that refuses the report, and only the report.
func TestDirectSessionsRefusedReportChangesNothing(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"no cached registration", "cached registration", "durable sessions"} {
		for _, status := range []int{http.StatusBadRequest, http.StatusInternalServerError} {
			t.Run(fmt.Sprintf("%s/%d", host, status), func(t *testing.T) {
				t.Parallel()
				h := newParallelCompositionHarness(t)
				path := h.daemon.opts.JWTPath + ".sessions"
				saveDirect(t, path, map[string]directWorker{"gone": goneWorker(t)})
				var refused atomic.Int32
				h.registerReply = func(w http.ResponseWriter, body []byte) bool {
					if !bytes.Contains(body, []byte("deadSessions")) {
						return false
					}
					w.WriteHeader(status)
					refused.Add(1)
					return true
				}
				atStart := 1
				if host == "cached registration" {
					atStart = 0
					must(t, SaveCachedJWT(h.daemon.opts.JWTPath, &RegisterResponse{WorkerID: "worker-composition", RuntimeToken: "runtime-composition"}, time.Now()))
				}
				h.start(t.Context())
				if n := len(h.registrations()); n != atStart {
					t.Fatalf("start made %d registrations, want %d", n, atStart)
				}
				if host == "durable sessions" {
					must(t, h.daemon.InstallSessionShimComposition(t.Context(), h.composedConfig(func(_ context.Context, batch SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
						return confirmedReceipt(batch, "revision"), nil
					})))
				}
				worker, token := h.daemon.RuntimeCredentials()
				waitForCondition(t, 6*time.Second, "refused report", func() bool { return refused.Load() == 1 })
				if w, tok := h.daemon.RuntimeCredentials(); w != worker || tok != token || h.daemon.State() != StateRunning {
					t.Fatalf("worker %q in state %q, want the same identity as before", w, h.daemon.State())
				}
				if _, err := h.daemon.credentials.Reregister(t.Context()); err != nil {
					t.Fatalf("ordinary registration after a refused report: %v", err)
				}
				if host == "durable sessions" && !h.daemon.SessionShimHostAttestation().Supports() {
					t.Fatal("refused report turned durable sessions off")
				}
				if _, ok := savedDirect(path)["gone"]; !ok {
					t.Fatal("refused entry lost")
				}
			})
		}
	}
}

// An accepted report whose credentials cannot be used leaves the identity alone.
func TestDirectSessionsReportKeepsIdentity(t *testing.T) {
	for name, tc := range map[string]struct {
		answer  string
		refused error
	}{
		"refused credentials": {`{"workerId":"new","runtimeToken":"new","deadSessionsAccepted":["gone"]}`, errors.New("refused")},
		"no token":            {`{"workerId":"old","deadSessionsAccepted":["gone"]}`, nil},
		"no worker":           {`{"deadSessionsAccepted":["gone"]}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			l := loadDirectSessions(filepath.Join(t.TempDir(), "sessions"))
			l.workers["gone"] = goneWorker(t)
			dead, _ := l.pending()
			report := &deadReport{sessions: dead}
			r := NewCredentialRefresher(CredentialRefresherOptions{
				WorkerID: "old", RuntimeJWT: "old",
				ValidateRefresh: func(*RefreshTokenResult) error { return tc.refused },
				Registration: RegistrationOptions{
					OrchestratorURL: "https://example.org", RegistrationToken: "rsk_live_test", JWTPath: filepath.Join(t.TempDir(), "jwt"),
					HTTPClient: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
						return registrationAnswer(r, http.StatusOK, tc.answer), nil
					})},
				},
			})
			if _, err := r.reregister(t.Context(), "test", report); err == nil {
				t.Fatal("unusable credentials adopted")
			}
			if worker, token := r.Current(); worker != "old" || token != "old" || !report.arrived || !slices.Equal(report.accepted, []string{"gone"}) {
				t.Fatalf("worker %q, report %+v, want the old identity and a settled report", worker, report)
			}
		})
	}
}

func TestDirectSessionsLifecycle(t *testing.T) {
	h := newCompositionHarness(t)
	h.daemon.opts.SpawnerOptions.WorkerCommand = []string{"/bin/sh", "-c", `if [ "$DONMAI_SESSION_ID" = stop ]; then exec sleep 60; fi`}
	h.daemon.stopWindowOverride = &stopWindow{grace: time.Second, reap: time.Second, rest: time.Second}
	h.start(t.Context())
	s := h.daemon.Spawner()
	path := h.daemon.opts.JWTPath + ".sessions"
	start := s.startCommand
	s.startCommand = func(cmd *exec.Cmd) error {
		workers := savedDirect(path)
		if w, ok := workers["normal"]; !ok || w.PID != 0 || len(workers) != 1 {
			t.Error("missing pre-start entry")
		}
		return start(cmd)
	}
	s.On(func(ev SessionEvent) {
		if ev.Kind == SessionEventEnded {
			if _, ok := savedDirect(path)[ev.Spec.SessionID]; !ok {
				t.Error("removed before end notification")
			}
		}
	})
	launchDirect(t, h.daemon, "normal")
	waitForActiveCount(t, s, 0)
	s.startCommand = start
	waitForCondition(t, 5*time.Second, "no entry after a normal exit", func() bool { return len(savedDirect(path)) == 0 })
	pid := launchDirect(t, h.daemon, "stop")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("expected private file")
	}
	w := savedDirect(path)["stop"]
	if w.PID != pid || w.StartedAt <= 0 {
		t.Fatal("missing identity")
	}
	if err := h.daemon.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(savedDirect(path)) != 0 {
		t.Fatal("entry after stop")
	}
}

func TestDirectSessionsShimAndStartFailure(t *testing.T) {
	s := NewWorkerSpawner(SpawnerOptions{
		Projects: []ProjectConfig{{ID: "test"}}, WorkerCommand: []string{filepath.Join(t.TempDir(), "absent")},
		ShimOwns: func(spec SessionSpec) bool { return spec.SessionID == "shim" },
		ShimSpawn: func(spec SessionSpec, _ ProjectConfig, _ []string) (*SessionHandle, error) {
			return &SessionHandle{SessionID: spec.SessionID}, nil
		},
	})
	path := filepath.Join(t.TempDir(), "sessions")
	s.direct = loadDirectSessions(path)
	if _, err := s.AcceptWork(SessionSpec{SessionID: "shim", Repository: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("shim touched direct list")
	}
	if _, err := s.AcceptWork(SessionSpec{SessionID: "failed", Repository: "test"}); err == nil {
		t.Fatal("expected launch failure")
	}
	if _, err := os.Stat(path); err != nil || len(savedDirect(path)) != 0 {
		t.Fatal("launch reservation not rolled back")
	}
}

func TestDirectSessionsUncertainIdentity(t *testing.T) {
	l := loadDirectSessions(filepath.Join(t.TempDir(), "sessions"))
	l.workers["worker"] = goneWorker(t)
	l.alive = func(sessionshim.ProcessIdentity) (bool, error) { return false, os.ErrPermission }
	if dead, watch := l.pending(); len(dead) != 0 || !watch {
		t.Fatal("unreadable identity must remain under observation")
	}
	l.alive = func(sessionshim.ProcessIdentity) (bool, error) { return false, nil }
	if dead, _ := l.pending(); len(dead) != 1 {
		t.Fatal("expected a report after a conclusive probe")
	}
}

// The process of an ended session is gone while its end is still being handled.
// Its end event reports it, so the list must not.
func TestDirectSessionsOwnSessionIsNeverReported(t *testing.T) {
	s := NewWorkerSpawner(SpawnerOptions{
		Projects: []ProjectConfig{{ID: "test"}}, WorkerCommand: []string{"/bin/sh", "-c", "exit 0"},
	})
	s.direct = loadDirectSessions(filepath.Join(t.TempDir(), "sessions"))
	handled := make(chan string, 1)
	s.On(func(ev SessionEvent) {
		if ev.Kind != SessionEventEnded {
			return
		}
		s.direct.mu.Lock()
		w := s.direct.workers["own"]
		s.direct.mu.Unlock()
		if alive, err := w.Alive(); w.PID == 0 || alive || err != nil {
			handled <- fmt.Sprintf("entry %+v alive=%v err=%v, want a recorded process that is gone", w, alive, err)
			return
		}
		dead, watch := s.direct.pending()
		if len(dead) != 0 || watch {
			handled <- fmt.Sprintf("own session reported: %+v, watched: %v", dead, watch)
			return
		}
		handled <- ""
	})
	if _, err := s.AcceptWork(SessionSpec{SessionID: "own", Repository: "test"}); err != nil {
		t.Fatal(err)
	}
	select {
	case problem := <-handled:
		if problem != "" {
			t.Fatal(problem)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("session did not end")
	}
	waitForActiveCount(t, s, 0)
	s.direct.save() // joins the write that follows the end
}

// The report and a step that needs the identity never run at the same time.
func TestDirectSessionsReportWaitsForIdentityUse(t *testing.T) {
	h := newCompositionHarness(t)
	saveDirect(t, h.daemon.opts.JWTPath+".sessions", map[string]directWorker{"gone": goneWorker(t)})
	reporting, release := make(chan struct{}), make(chan struct{})
	h.mu.Lock()
	h.registerReply = func(w http.ResponseWriter, body []byte) bool {
		if len(reportIn(t, body)) == 0 {
			return false
		}
		close(reporting)
		<-release
		_, _ = w.Write([]byte(`{"workerId":"worker-composition","runtimeToken":"runtime-composition","heartbeatInterval":3600000,"pollInterval":3600000,"deadSessionsAccepted":["gone"]}`))
		return true
	}
	h.mu.Unlock()
	h.daemon.identityUse.RLock()
	h.start(t.Context())
	select {
	case <-reporting:
		t.Error("report during a step that needs the identity")
	case <-time.After(2500 * time.Millisecond):
	}
	h.daemon.identityUse.RUnlock()
	select {
	case <-reporting:
	case <-time.After(10 * time.Second):
		t.Fatal("no report after the step")
	}
	needsIdentityWaits := make(chan struct{})
	go func() {
		defer close(needsIdentityWaits)
		h.daemon.identityUse.RLock()
		defer h.daemon.identityUse.RUnlock()
	}()
	select {
	case <-needsIdentityWaits:
		t.Error("a step started during the report")
	case <-time.After(100 * time.Millisecond):
	}
	// What other lanes remember from before the report must not bring the old
	// identity back.
	r := h.daemon.credentials
	r.mu.Lock()
	shared := refresherFor(r.opts.Registration)
	r.mu.Unlock()
	shared.mu.Lock()
	shared.remember(&RefreshTokenResult{WorkerID: "before"})
	shared.mu.Unlock()
	close(release)
	<-needsIdentityWaits
	shared.mu.Lock()
	defer shared.mu.Unlock()
	if shared.last != nil {
		t.Errorf("lanes still remember %q", shared.last.WorkerID)
	}
}

// An answer without a token is refused only for a report.
func TestDirectSessionsOrdinaryAnswerWithoutToken(t *testing.T) {
	t.Parallel()
	opts := RegistrationOptions{
		OrchestratorURL: "https://example.org", RegistrationToken: "rsk_live_test", ForceReregister: true,
		JWTPath: filepath.Join(t.TempDir(), "jwt"),
		HTTPClient: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			return registrationAnswer(r, http.StatusOK, `{"workerId":"w"}`), nil
		})},
	}
	_, err := Register(t.Context(), opts)
	must(t, err)
	opts.report = &deadReport{sessions: []DeadSession{{"1", time.Unix(0, 1)}}}
	if _, err := Register(t.Context(), opts); err == nil {
		t.Fatal("answer to a report without a token was accepted")
	}
}

// The entry of an ended session is gone before its ID can be taken again.
func TestDirectSessionsEntryGoesBeforeID(t *testing.T) {
	t.Parallel()
	s := NewWorkerSpawner(SpawnerOptions{})
	s.direct = loadDirectSessions(filepath.Join(t.TempDir(), "sessions"))
	s.direct.workers["x"] = directWorker{current: true}
	ended := &spawnedSession{released: make(chan struct{})}
	s.sessions["x"] = ended
	// With the list held, the end stops at the entry. The ID must still be taken.
	s.direct.mu.Lock()
	done := make(chan struct{})
	go func() { defer close(done); s.emitAndReleaseSession("x", ended, SessionEvent{}) }()
	select {
	case <-ended.released:
		t.Error("ID is free while the entry is there")
	case <-time.After(200 * time.Millisecond):
	}
	s.direct.mu.Unlock()
	<-done
	if _, ok := s.direct.workers["x"]; ok {
		t.Fatal("entry of an ended session stayed")
	}
}

// A slow disk delays the file, not those who count sessions. Stop waits for it.
func TestDirectSessionsSlowDisk(t *testing.T) {
	h := newCompositionHarness(t)
	end := filepath.Join(filepath.Dir(h.daemon.opts.JWTPath), "end")
	h.daemon.opts.SpawnerOptions.WorkerCommand = []string{"/bin/sh", "-c", `for i in $(seq 1 600); do [ -f "$1" ] && exit 0; sleep 0.1; done`, "worker", end}
	h.start(t.Context())
	s := h.daemon.Spawner()
	launchDirect(t, h.daemon, "slow")
	path, write := s.direct.path, s.direct.write
	writing, release := make(chan struct{}), make(chan struct{})
	s.direct.saveMu.Lock()
	s.direct.write = func(b []byte) error {
		close(writing)
		<-release
		return write(b)
	}
	s.direct.saveMu.Unlock()
	must(t, os.WriteFile(end, nil, 0o600))
	select {
	case <-writing:
	case <-time.After(10 * time.Second):
		t.Fatal("end was not saved")
	}
	counted := make(chan int, 1)
	go func() { counted <- s.ActiveCount() }()
	select {
	case n := <-counted:
		if n != 0 {
			t.Errorf("%d active sessions, want 0", n)
		}
	case <-time.After(5 * time.Second):
		t.Error("counting sessions waits for the disk")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- h.daemon.Stop(context.Background()) }()
	select {
	case err := <-stopped:
		t.Errorf("stop did not wait for the list: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	must(t, <-stopped)
	if n := len(savedDirect(path)); n != 0 {
		t.Fatalf("%d entries after a stop, want 0", n)
	}
}

// A write that hangs costs a stop its remaining time, never its result.
func TestDirectSessionsHangingDiskDoesNotFailStop(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	l := loadDirectSessions(filepath.Join(t.TempDir(), "sessions"))
	l.write = func([]byte) error { <-release; return nil }
	l.workers["ended"], l.dirty = directWorker{}, true
	d := New(Options{})
	d.spawner = NewWorkerSpawner(SpawnerOptions{})
	d.spawner.direct = l
	d.setState(StateRunning)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	must(t, d.Stop(ctx))
	if ctx.Err() == nil {
		t.Fatal("stop did not wait for the list")
	}
}

// The same holds for the write after the watcher's own report.
func TestDirectSessionsHangingReportWriteDoesNotFailStop(t *testing.T) {
	h := newCompositionHarness(t)
	saveDirect(t, h.daemon.opts.JWTPath+".sessions", map[string]directWorker{"gone": goneWorker(t)})
	h.mu.Lock()
	h.registerReply = func(w http.ResponseWriter, _ []byte) bool {
		_, _ = w.Write([]byte(`{"workerId":"worker-composition","runtimeToken":"runtime-composition","heartbeatInterval":3600000,"pollInterval":3600000,"deadSessionsAccepted":["gone"]}`))
		return true
	}
	h.mu.Unlock()
	h.start(t.Context())
	l := h.daemon.Spawner().direct
	writing, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	l.saveMu.Lock()
	l.write = func([]byte) error { close(writing); <-release; return nil }
	l.saveMu.Unlock()
	select {
	case <-writing:
	case <-time.After(10 * time.Second):
		t.Fatal("report was not saved")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	must(t, h.daemon.Stop(ctx))
}

// roundTrip answers requests in memory, so a test can run on synthetic time.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func registrationAnswer(r *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

// goneWorker is an entry whose process number now belongs to another process.
func goneWorker(t *testing.T) directWorker {
	t.Helper()
	p, err := sessionshim.Self()
	if err != nil {
		t.Fatal(err)
	}
	p.StartedAt -= int64(time.Second)
	if p.StartTicks > 0 {
		p.StartTicks++
	}
	return directWorker{ProcessIdentity: p}
}

func TestDirectSessionsStartAgain(t *testing.T) {
	for name, old := range map[string]directWorker{"dead": goneWorker(t), "without process number": {}} {
		t.Run(name, func(t *testing.T) {
			h := newCompositionHarness(t)
			path := h.daemon.opts.JWTPath + ".sessions"
			saveDirect(t, path, map[string]directWorker{"again": old})
			h.daemon.opts.SpawnerOptions.WorkerCommand = []string{"/bin/sh", "-c", "exec sleep 60"}
			h.daemon.stopWindowOverride = &stopWindow{grace: time.Second, reap: time.Second, rest: time.Second}
			h.start(t.Context())
			pid := launchDirect(t, h.daemon, "again")
			if w := savedDirect(path)["again"]; w.PID != pid {
				t.Fatalf("list names process %d, want %d", w.PID, pid)
			}
			if dead, _ := h.daemon.Spawner().direct.pending(); len(dead) != 0 {
				t.Fatalf("running session reported as dead: %+v", dead)
			}
		})
	}
}

func TestDirectSessionsStartAgainInShim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions")
	saveDirect(t, path, map[string]directWorker{"again": goneWorker(t), "other": goneWorker(t)})
	l := loadDirectSessions(path)
	s := NewWorkerSpawner(SpawnerOptions{
		Projects: []ProjectConfig{{ID: "test"}},
		ShimOwns: func(SessionSpec) bool { return true },
		ShimSpawn: func(spec SessionSpec, _ ProjectConfig, _ []string) (*SessionHandle, error) {
			if dead, _ := loadDirectSessions(path).pending(); len(dead) != 1 || dead[0].SessionID != "other" {
				t.Errorf("at the start the saved list reports %+v, want only the other session", dead)
			}
			return &SessionHandle{SessionID: spec.SessionID}, nil
		},
	})
	s.direct = l
	if _, err := s.AcceptWork(SessionSpec{SessionID: "again", Repository: "test"}); err != nil {
		t.Fatal(err)
	}
	if dead, _ := l.pending(); len(dead) != 1 || dead[0].SessionID != "other" {
		t.Fatalf("running session reported as dead: %+v", dead)
	}
}

// A host killed while it saved the list leaves a temporary file. In a container
// the next host often has the same process number, so the same temporary name.
func TestDirectSessionsLeftoverTemporaryFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions")
	if err := os.WriteFile(fmt.Sprintf("%s.tmp-%d", path, os.Getpid()), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	loadDirectSessions(path).begin("worker")
	if workers := savedDirect(path); len(workers) != 1 {
		t.Fatalf("saved list has %d entries, want 1", len(workers))
	}
}

// The answer to a report arrives after the same session was started again.
func TestDirectSessionsLateAnswer(t *testing.T) {
	for _, step := range []string{"before the process number", "running"} {
		t.Run(step, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions")
			l := loadDirectSessions(path)
			l.workers["again"] = goneWorker(t)
			l.workers["other"] = goneWorker(t)
			batch, _ := l.pending()
			if len(batch) != 2 {
				t.Fatalf("reported %+v, want both entries", batch)
			}
			l.begin("again")
			if step == "running" {
				l.started("again", os.Getpid())
			}
			want := l.workers["again"]
			l.delivered(&deadReport{sessions: batch, accepted: []string{"again", "other"}})
			l.save()
			if got, ok := l.workers["again"]; !ok || got != want {
				t.Fatalf("late answer changed the new entry: %+v, want %+v", got, want)
			}
			if _, ok := l.workers["other"]; ok {
				t.Fatal("confirmed entry stayed")
			}
			if saved := savedDirect(path); len(saved) != 1 {
				t.Fatalf("saved list has %d entries, want 1", len(saved))
			}
		})
	}
	// The new run can itself be left behind by a second crash. Then only the
	// start time tells the two reports apart.
	l := loadDirectSessions(filepath.Join(t.TempDir(), "sessions"))
	l.workers["again"] = goneWorker(t)
	batch, _ := l.pending()
	later := goneWorker(t)
	later.StartedAt++
	l.workers["again"] = later
	l.delivered(&deadReport{sessions: batch, accepted: []string{"again"}})
	l.save()
	if got := l.workers["again"]; got != later {
		t.Fatalf("answer settled an entry it did not name: %+v", got)
	}
}

type sentReport struct {
	at       time.Duration
	sessions string
}

// watchDirect runs the watcher on synthetic time over sessions "1", "2" and "3",
// whose processes carry the same numbers.
func watchDirect(ctx context.Context, t *testing.T, dir string, answer func(*http.Request) (*http.Response, error)) (l *directSessions, end func(pid int), sent func() []sentReport, done <-chan struct{}) {
	begin := time.Now()
	var mu sync.Mutex
	var reports []sentReport
	gone := map[int]bool{}
	l = loadDirectSessions(filepath.Join(dir, "sessions"))
	l.alive = func(p sessionshim.ProcessIdentity) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return !gone[p.PID], nil
	}
	for pid := 1; pid <= 3; pid++ {
		l.workers[fmt.Sprint(pid)] = directWorker{ProcessIdentity: sessionshim.ProcessIdentity{PID: pid, StartedAt: int64(pid)}}
	}
	r := NewCredentialRefresher(CredentialRefresherOptions{Registration: RegistrationOptions{
		OrchestratorURL: "https://example.org", RegistrationToken: "rsk_live_test", JWTPath: filepath.Join(dir, "jwt"),
		HTTPClient: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			var ids []string
			for _, d := range reportIn(t, body) {
				ids = append(ids, d.SessionID)
			}
			slices.Sort(ids)
			mu.Lock()
			reports = append(reports, sentReport{time.Since(begin), strings.Join(ids, " ")})
			mu.Unlock()
			return answer(req)
		})},
	}})
	ended := make(chan struct{})
	go func() { defer close(ended); l.monitor(ctx, r, &sync.RWMutex{}) }()
	return l, func(pid int) {
			mu.Lock()
			defer mu.Unlock()
			gone[pid] = true
		}, func() []sentReport {
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(reports)
		}, ended
}

func watchEnded(c <-chan struct{}) bool {
	synctest.Wait()
	select {
	case <-c:
		return true
	default:
		return false
	}
}

const acceptAll = `{"workerId":"w","runtimeToken":"r","deadSessionsAccepted":["1","2","3"]}`

func TestDirectSessionsRepeatsOnlyLostReports(t *testing.T) {
	status := func(code int) func(*http.Request) (*http.Response, error) {
		return func(r *http.Request) (*http.Response, error) { return registrationAnswer(r, code, ""), nil }
	}
	answer := func(body string) func(*http.Request) (*http.Response, error) {
		return func(r *http.Request) (*http.Response, error) { return registrationAnswer(r, http.StatusOK, body), nil }
	}
	for name, tc := range map[string]struct {
		first  func(*http.Request) (*http.Response, error)
		repeat bool
	}{
		"refused":     {status(http.StatusBadRequest), true},
		"unavailable": {status(http.StatusServiceUnavailable), true},
		"no answer":   {func(*http.Request) (*http.Response, error) { return nil, errors.New("unreachable") }, true},
		"silent":      {func(r *http.Request) (*http.Response, error) { <-r.Context().Done(); return nil, r.Context().Err() }, true},
		"not named":   {answer(`{"workerId":"w","runtimeToken":"r","deadSessionsAccepted":[]}`), false},
		"old answer":  {answer(`{"workerId":"w","runtimeToken":"r"}`), false},
		"broken 200":  {answer(`<html>`), false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				var accept atomic.Bool
				l, end, sent, done := watchDirect(t.Context(), t, dir, func(r *http.Request) (*http.Response, error) {
					if accept.Load() {
						return answer(acceptAll)(r)
					}
					return tc.first(r)
				})
				end(1)
				time.Sleep(3 * time.Minute)
				got := sent()
				if got[0] != (sentReport{2 * time.Second, "1"}) {
					t.Fatalf("first report %v, want session 1 at the first check", got[0])
				}
				if !tc.repeat && len(got) != 1 {
					t.Fatalf("report that arrived was repeated: %v", got)
				}
				if tc.repeat && len(got) < 2 {
					t.Fatal("lost report was not repeated")
				}
				for i, r := range got[1:] {
					if r.sessions != "1" || r.at-got[i].at < time.Minute {
						t.Fatalf("repeats %v, want session 1 at most once a minute", got)
					}
				}
				accept.Store(true)
				end(2)
				end(3)
				time.Sleep(2 * time.Minute)
				want := "2 3"
				if tc.repeat {
					want = "1 2 3"
				}
				if last := sent(); len(last) != len(got)+1 || last[len(got)].sessions != want {
					t.Fatalf("then reported %v, want one report about %s", last[len(got):], want)
				}
				if !watchEnded(done) {
					t.Fatal("watcher still runs with nothing left to watch")
				}
				left := 1
				if tc.repeat {
					left = 0
				}
				if len(l.workers) != left {
					t.Fatalf("%d entries left, want %d", len(l.workers), left)
				}
			})
		})
	}
}

// Sessions that end shortly after each other share a report.
func TestDirectSessionsReportsGoTogether(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		_, end, sent, done := watchDirect(t.Context(), t, dir, func(r *http.Request) (*http.Response, error) {
			return registrationAnswer(r, http.StatusOK, acceptAll), nil
		})
		end(1)
		time.Sleep(5 * time.Second)
		end(2)
		time.Sleep(5 * time.Second)
		end(3)
		time.Sleep(time.Minute)
		want := []sentReport{{2 * time.Second, "1"}, {62 * time.Second, "2 3"}}
		if got := sent(); !slices.Equal(got, want) {
			t.Fatalf("reports %v, want %v", got, want)
		}
		if !watchEnded(done) {
			t.Fatal("watcher still runs with nothing left to watch")
		}
	})
}

func TestDirectSessionsWatcherEndsWithDaemon(t *testing.T) {
	for _, step := range []string{"between checks", "during a report"} {
		t.Run(step, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				_, end, sent, done := watchDirect(ctx, t, dir, func(r *http.Request) (*http.Response, error) {
					<-r.Context().Done()
					return nil, r.Context().Err()
				})
				want := 0
				if step == "during a report" {
					end(1)
					want = 1
				}
				time.Sleep(3 * time.Second)
				if n := len(sent()); n != want || watchEnded(done) {
					t.Fatalf("%d reports before the stop, want %d and a running watcher", n, want)
				}
				cancel()
				if !watchEnded(done) {
					t.Fatal("watcher outlived the daemon")
				}
			})
		})
	}
	t.Run("daemon stop", func(t *testing.T) {
		h := newCompositionHarness(t)
		saveDirect(t, h.daemon.opts.JWTPath+".sessions", map[string]directWorker{"gone": goneWorker(t)})
		h.start(t.Context())
		done := h.daemon.directWatchDone
		if done == nil {
			t.Fatal("dead session is not watched")
		}
		// Hold the watcher in a report that does not notice the end of its
		// context: the stop has to wait for it.
		reporting, release := make(chan struct{}), make(chan struct{})
		r := h.daemon.credentials
		r.mu.Lock()
		r.opts.Registration.HTTPClient = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			close(reporting)
			<-release
			return nil, errors.New("canceled")
		})}
		r.mu.Unlock()
		select {
		case <-reporting:
		case <-time.After(10 * time.Second):
			t.Fatal("dead session was not reported")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		stopped := make(chan error, 1)
		go func() { stopped <- h.daemon.Stop(ctx) }()
		select {
		case err := <-stopped:
			close(release)
			t.Fatalf("stop did not wait for the watcher: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		close(release)
		must(t, <-stopped)
		select {
		case <-done:
		default:
			t.Fatal("watcher outlived the daemon")
		}
	})
}

func TestDirectSessionsWriteFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "sessions")
	s := NewWorkerSpawner(SpawnerOptions{
		Projects: []ProjectConfig{{ID: "test"}}, WorkerCommand: []string{"/bin/sh", "-c", "exit 0"},
	})
	s.direct = loadDirectSessions(path)
	ended := make(chan struct{}, 1)
	s.On(func(ev SessionEvent) {
		if ev.Kind == SessionEventEnded {
			ended <- struct{}{}
		}
	})
	if _, err := s.AcceptWork(SessionSpec{SessionID: "worker", Repository: "test"}); err != nil {
		t.Fatalf("session refused because the list cannot be written: %v", err)
	}
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("session did not run")
	}
	waitForActiveCount(t, s, 0)

	// The next write brings the file up to date, also with what failed before.
	s.direct.begin("later")
	must(t, os.Mkdir(filepath.Dir(path), 0o700))
	s.direct.save()
	if workers := savedDirect(path); len(workers) != 1 {
		t.Fatalf("saved list has %d entries, want 1", len(workers))
	}
	s.direct.started("later", 0)
	if dead, _ := loadDirectSessions(path).pending(); len(dead) > 0 {
		t.Fatal("reported an unpinned process")
	}
}
