package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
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
	h := newCompositionHarness(t)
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
	h.registerReply = func(w http.ResponseWriter) bool {
		_, _ = w.Write([]byte(`{"workerId":"worker-composition","runtimeToken":"runtime-composition","heartbeatInterval":3600000,"pollInterval":3600000,"deadSessionsAccepted":["first","second"]}`))
		return true
	}
	h.mu.Unlock()
	h.start(t.Context())
	check := func(index int, want string) {
		t.Helper()
		bodies := h.registrations()
		if len(bodies) != index+1 {
			t.Fatalf("got %d registrations, want %d", len(bodies), index+1)
		}
		var req struct {
			HostInfo     HostInfo
			DeadSessions []struct {
				SessionID string
				StartedAt time.Time
			}
		}
		if err := json.Unmarshal(bodies[index], &req); err != nil {
			t.Fatal(err)
		}
		if want == "first" && len(req.DeadSessions) == 1 && req.DeadSessions[0].StartedAt.UnixNano() != first.StartedAt {
			t.Fatal("wrong start time")
		}
		if len(req.DeadSessions) != 1 || req.DeadSessions[0].SessionID != want || req.DeadSessions[0].StartedAt.IsZero() || req.HostInfo.StartedAt != h.daemon.StartedAt().UTC().Format(time.RFC3339) {
			t.Fatalf("expected only %s with timestamps, got %+v", want, req.DeadSessions)
		}
	}
	check(1, "first")
	time.Sleep(10 * time.Second)
	check(1, "first")
	release("second")
	waitForCondition(t, 6*time.Second, "late registration", func() bool { return len(h.registrations()) >= 3 })
	check(2, "second")
	if _, err := h.daemon.credentials.Reregister(t.Context()); err != nil {
		t.Fatal(err)
	}
	var next map[string]json.RawMessage
	if err := json.Unmarshal(h.registrations()[3], &next); err != nil || next["deadSessions"] != nil {
		t.Fatal("accepted deaths replayed")
	}
}

func TestDirectSessionsRecovery(t *testing.T) {
	for _, scenario := range []string{"older server", "offline", "missing", "truncated", "corrupt", "unreadable"} {
		t.Run(scenario, func(t *testing.T) {
			h := newCompositionHarness(t)
			path := h.daemon.opts.JWTPath + ".sessions"
			p, err := sessionshim.Self()
			if err != nil {
				t.Fatal(err)
			}
			old := p
			old.StartedAt -= int64(time.Second)
			if old.StartTicks > 0 {
				old.StartTicks++
			}
			l := loadDirectSessions(path)
			l.workers["reused"] = directWorker{ProcessIdentity: old}
			l.workers["live"] = directWorker{ProcessIdentity: p}
			l.workers["unknown"] = directWorker{}
			l.workers["unpinned"] = directWorker{ProcessIdentity: sessionshim.ProcessIdentity{PID: p.PID}}
			if scenario != "missing" && scenario != "unreadable" {
				if err := l.saveLocked(); err != nil {
					t.Fatal(err)
				}
			}
			switch scenario {
			case "truncated":
				if err := os.Truncate(path, 20); err != nil {
					t.Fatal(err)
				}
			case "corrupt":
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := durableAtomicReplace(filepath.Dir(path), filepath.Base(path), bytes.Replace(b, []byte("reused"), []byte("broken"), 1), 0o600); err != nil {
					t.Fatal(err)
				}
			case "unreadable":
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			case "offline":
				if err := SaveCachedJWT(h.daemon.opts.JWTPath, &RegisterResponse{WorkerID: "worker-composition", RuntimeToken: "runtime-composition"}, time.Now()); err != nil {
					t.Fatal(err)
				}
				var calls atomic.Int32
				h.registerReply = func(w http.ResponseWriter) bool {
					if calls.Add(1) == 1 {
						w.WriteHeader(http.StatusServiceUnavailable)
						return true
					}
					_, _ = w.Write([]byte(`{"workerId":"worker-composition","runtimeToken":"runtime-composition","deadSessionsAccepted":["reused","unknown","live"]}`))
					return true
				}
			}
			h.start(t.Context())
			if scenario == "offline" {
				waitForCondition(t, 6*time.Second, "outage recovery", func() bool { return len(h.registrations()) >= 2 })
				if err := h.daemon.credentials.WaitReregister(t.Context()); err != nil {
					t.Fatal(err)
				}
				got := loadDirectSessions(path)
				if _, ok := got.workers["reused"]; ok || len(got.workers) != 3 {
					t.Fatal("expected only the reported worker removed")
				}
			} else if scenario == "older server" {
				if _, watch := h.daemon.Spawner().direct.pending(true); !watch {
					t.Fatal("live worker no longer watched")
				}
				if pending, _ := h.daemon.Spawner().direct.pending(true); len(pending) != 0 {
					t.Fatal("legacy response scheduled a redundant retry")
				}
				if len(loadDirectSessions(path).workers) != 4 {
					t.Fatal("unacknowledged entry lost")
				}
				if _, err := h.daemon.credentials.Reregister(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			reports := scenario == "offline" || scenario == "older server"
			bodies := h.registrations()
			want := 1
			if reports {
				want = 2
			}
			if len(bodies) != want {
				t.Fatalf("unexpected registration count %d", len(bodies))
			}
			for _, b := range bodies {
				var req struct {
					Dead []DeadSession `json:"deadSessions"`
				}
				if err := json.Unmarshal(b, &req); err != nil {
					t.Fatal(err)
				}
				if reports {
					if len(req.Dead) != 1 || req.Dead[0].SessionID != "reused" || req.Dead[0].StartedAt.UnixNano() != old.StartedAt {
						t.Fatalf("wrong report %+v", req.Dead)
					}
				} else if req.Dead != nil {
					t.Fatalf("unexpected report %+v", req.Dead)
				}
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
		workers := loadDirectSessions(path).workers
		if w, ok := workers["normal"]; !ok || w.PID != 0 || len(workers) != 1 {
			t.Error("missing pre-start entry")
		}
		return start(cmd)
	}
	s.On(func(ev SessionEvent) {
		if ev.Kind == SessionEventEnded {
			if _, ok := loadDirectSessions(path).workers[ev.Spec.SessionID]; !ok {
				t.Error("removed before end notification")
			}
		}
	})
	launchDirect(t, h.daemon, "normal")
	waitForActiveCount(t, s, 0)
	s.startCommand = start
	if len(loadDirectSessions(path).workers) != 0 {
		t.Fatal("entry after normal exit")
	}
	pid := launchDirect(t, h.daemon, "stop")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("expected private file")
	}
	w := loadDirectSessions(path).workers["stop"]
	if w.PID != pid || w.StartedAt <= 0 {
		t.Fatal("missing identity")
	}
	if err := h.daemon.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(loadDirectSessions(path).workers) != 0 {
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
	if _, err := os.Stat(path); err != nil || len(loadDirectSessions(path).workers) != 0 {
		t.Fatal("launch reservation not rolled back")
	}
}

func TestDirectSessionsUncertainIdentity(t *testing.T) {
	l := loadDirectSessions(filepath.Join(t.TempDir(), "sessions"))
	p, err := sessionshim.Self()
	if err != nil {
		t.Fatal(err)
	}
	l.workers["worker"] = directWorker{ProcessIdentity: p}
	l.alive = func(sessionshim.ProcessIdentity) (bool, error) { return false, os.ErrPermission }
	if dead, watch := l.pending(true); len(dead) != 0 || !watch {
		t.Fatal("unreadable identity must remain under observation")
	}
	l.alive = func(sessionshim.ProcessIdentity) (bool, error) { return false, nil }
	batch, _ := l.pending(true)
	if len(batch) != 1 {
		t.Fatal("expected a report after a conclusive probe")
	}
	l.delivered(batch, []string{})
	if pending, _ := l.pending(true); len(pending) != 1 {
		t.Fatal("empty acceptance lost the retry")
	}
	l.delivered(batch, []string{"worker"})
	l.delivered(batch, []string{"worker"})
	if pending, watch := l.pending(false); len(pending) != 0 || watch {
		t.Fatal("duplicate acknowledgement left work pending")
	}
}

func TestDirectSessionsWriteFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "sessions")
	l := loadDirectSessions(path)
	if err := l.begin("worker"); err == nil || len(l.workers) != 0 {
		t.Fatal("failed write retained a reservation")
	}
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := l.begin("worker"); err != nil {
		t.Fatal(err)
	}
	l.started("worker", 0)
	if err := l.begin("worker"); err == nil {
		t.Fatal("overwrote pending session")
	}
	if pending, _ := loadDirectSessions(path).pending(false); len(pending) > 0 {
		t.Fatal("reported an unpinned process")
	}
}
