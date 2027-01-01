package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

func TestConversationBeforeScratchCleanup(t *testing.T) {
	for _, mode := range []string{"direct", "failure", "stop", "cancel", "shim", "shim failure", "shim signal"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			dir := restartScratch(t)
			requireScratchOK(t, os.Mkdir(filepath.Join(dir, "home"), 0o700))
			script := `set -e
cd "$TMPDIR"
mkdir -p home/sessions
printf 'earlier turn' > home/sessions/rollout-thread.jsonl
touch home/auth.json home/mcp-gateway-fallback-bearer`
			switch mode {
			case "failure":
				script += "\nexit 1"
			case "stop", "cancel":
				script += "\ntouch ready; exec sleep 30"
			}
			s, _, _ := seatTmpSpawner(t, "/bin/sh", "-c", script)
			d := newConversationDaemon(t)
			d.spawner = s
			d.configureSessionCleanup(s)
			spec := seatTmpSpec("background", dir)
			spec.Harness = conversation.HarnessCodex
			home := filepath.Join(dir, "home")
			capture := conversation.Capture{
				Harness: spec.Harness, StateKind: conversation.StateKindCodexHome,
				ConversationID: "thread", StatePath: home,
				CredentialFiles: []string{filepath.Join(home, "auth.json"), filepath.Join(home, "mcp-gateway-fallback-bearer")},
			}
			store := d.conversationStore()
			if _, err := store.Capture(spec.SessionID, capture, time.Now()); err != nil {
				t.Fatal(err)
			}
			s.On(func(ev SessionEvent) {
				if ev.Kind == SessionEventEnded {
					if _, err := os.Lstat(dir); !os.IsNotExist(err) {
						t.Error("scratch directory still present at Ended")
					}
				}
			})
			ended := sessionEnds(s)
			switch mode {
			case "shim", "shim failure", "shim signal":
				claim, err := s.prepareSessionTmpDir(spec.SessionID, dir)
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
				cmd.Env = []string{"TMPDIR=" + dir}
				if err := cmd.Run(); err != nil {
					t.Fatal(err)
				}
				id := sessionshim.Identity{OrgID: "o", SessionID: spec.SessionID}
				d.shims.adopted[id] = adoptedShim{launched: true, spec: spec, sessionTmp: claim}
				var exit shimwire.ExitMsg
				if mode == "shim failure" {
					exit.ExitCode = 1
				}
				if mode == "shim signal" {
					exit.Signal = "TERM"
				}
				d.finishAdoptedShim(id, exit)
			default:
				if _, err := s.AcceptWork(spec); err != nil {
					t.Fatal(err)
				}
				if mode == "stop" || mode == "cancel" {
					waitForSeatFile(t, filepath.Join(dir, "ready"))
					if mode == "stop" {
						if !s.StopSession(spec.SessionID) {
							t.Fatal("stop refused")
						}
					} else if err := s.ForceKillSession(spec.SessionID); err != nil {
						t.Fatal(err)
					}
				}
			}
			waitSessionEnd(t, ended)
			waitForActiveCount(t, s, 0)
			checkRetainedTurn(t, store, spec.SessionID, capture)
		})
	}
}

func TestEmptyConversationWarning(t *testing.T) {
	for harness, kind := range map[string]string{conversation.HarnessCodex: conversation.StateKindCodexHome, conversation.HarnessClaude: conversation.StateKindClaudeConfig} {
		t.Run(harness, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			d := newConversationDaemon(t)
			for _, id := range []string{"ended", "recovered"} {
				capture := conversation.Capture{Harness: harness, StateKind: kind, StatePath: t.TempDir(), ConversationID: "thread"}
				if harness == conversation.HarnessCodex {
					login := filepath.Join(capture.StatePath, "auth.json")
					mustWrite(t, login, []byte("login"), 0o600)
					capture.CredentialFiles = []string{login}
				}
				if _, err := d.conversationStore().Capture(id, capture, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			logs, restore := captureSlog(t)
			defer restore()
			d.finalizeConversation("ended", conversation.EndStatusEnded, "")
			prior, _, err := d.conversationStore().Get("recovered")
			requireScratchOK(t, err)
			d.finalizeJudgedConversation("recovered", conversation.EndStatusFailed, "", time.Now(), &prior)
			for _, id := range []string{"ended", "recovered"} {
				rec, ok, err := d.conversationStore().Get(id)
				if err != nil || !ok || !rec.Ended() || rec.RetainUntil == nil {
					t.Error("empty run did not expire")
				}
				if _, err := os.Stat(filepath.Join(rec.StatePath, "auth.json")); harness == conversation.HarnessCodex && !os.IsNotExist(err) {
					t.Error("login survived")
				}
			}
			output := string(logs.snapshot())
			if strings.Count(output, `"level":"WARN"`) != 2 || strings.Count(output, "no conversation files") != 2 || strings.Contains(output, "conversation retained") {
				t.Error("empty copies must warn on both end paths")
			}
		})
	}
}

func requireScratchOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func restartScratch(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "restart-")
	requireScratchOK(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestRestartConversationBeforeScratchCleanup(t *testing.T) {
	for _, mode := range []string{"dead", "continued", "adopted", "quarantined", "unproven", "copy failure", "unreadable"} {
		t.Run(mode, func(t *testing.T) {
			testRestartConversation(t, mode)
		})
	}
}

func testRestartConversation(t *testing.T, mode string) {
	t.Helper()
	h := newCompositionHarness(t)
	opts := h.daemon.opts
	opts.SessionShim.RegistryDir = h.registryDir
	opts.SpawnerOptions.WorkerCommand = []string{"/bin/sh", "-c", "exit 0"}
	opts.ConversationDir = t.TempDir()
	opts.SpawnerOptions.SessionTmpRecordDir = t.TempDir()
	var gone atomic.Bool
	gone.Store(mode != "unproven")
	started, probing := make(chan struct{}), make(chan struct{}, 1)
	opts.conversationProcessGone = func(int) bool {
		select {
		case probing <- struct{}{}:
		default:
		}
		select {
		case <-started:
			return gone.Load()
		case <-t.Context().Done():
			return false
		case <-time.After(testlimit.Hang):
			t.Error("startup waited for conversation recovery")
			return false
		}
	}
	h.daemon = New(opts)

	const id = "background"
	dir := restartScratch(t)
	home := filepath.Join(dir, "home")
	rollout := filepath.Join("sessions", "rollout-thread.jsonl")
	capture := conversation.Capture{
		Harness: conversation.HarnessCodex, StateKind: conversation.StateKindCodexHome,
		StatePath: home, ConversationID: "thread", HarnessPID: 42,
		CredentialFiles: []string{filepath.Join(home, "auth.json"), filepath.Join(home, "mcp-gateway-fallback-bearer")},
	}
	for _, path := range append([]string{filepath.Join(home, rollout)}, capture.CredentialFiles...) {
		mustWrite(t, path, []byte("earlier turn"), 0o600)
	}
	_, err := conversation.NewStore(opts.ConversationDir).Capture(id, capture, time.Now())
	requireScratchOK(t, err)
	// An unrelated stale stamp lets us observe completion of the real
	// startup sweep even when the conversation must remain open.
	record := sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{
		"_x": {Path: restartScratch(t)},
		id:   {Path: dir, PID: 2147483647},
	}}
	requireScratchOK(t, saveSessionTmpRecord(opts.SpawnerOptions.SessionTmpRecordDir, record))

	d := h.daemon
	identity := sessionshim.Identity{OrgID: h.orgID, SessionID: id}
	sessions := filepath.Join(home, "sessions")
	recordPath := filepath.Join(opts.ConversationDir, id, "record.json")
	switch mode {
	case "adopted":
		d.shims.adopted[identity] = adoptedShim{}
	case "quarantined":
		d.shims.quarantined = []sessionshim.QuarantinedSession{{OrgID: h.orgID, SessionID: id, ConsumesCapacity: true}}
	case "copy failure":
		requireScratchOK(t, os.Rename(sessions, sessions+".saved"))
		requireScratchOK(t, os.Symlink(sessions+".saved", sessions))
	case "unreadable":
		requireScratchOK(t, os.Rename(recordPath, recordPath+".saved"))
		requireScratchOK(t, os.Mkdir(recordPath, 0o700))
	}

	h.start(t.Context())
	if mode == "continued" {
		testlimit.Receive(t, "recovery to start", probing)
		sp := d.Spawner()
		sp.SetProjects([]ProjectConfig{{ID: "x", Repository: "github.com/a/b"}})
		ended := sessionEnds(sp)
		_, err = sp.AcceptWork(seatTmpSpec(id, ""))
		requireScratchOK(t, err)
		waitSessionEnd(t, ended)
		waitForActiveCount(t, sp, 0)
	}
	close(started)
	store := d.conversationStore()
	testlimit.Wait(t, "startup scratch sweep", func() bool {
		r, err := loadSessionTmpRecord(opts.SpawnerOptions.SessionTmpRecordDir)
		_, stale := r.Entries["_x"]
		return err == nil && !stale
	})
	if mode != "dead" && mode != "continued" {
		for _, path := range append([]string{filepath.Join(home, rollout)}, capture.CredentialFiles...) {
			if _, err := os.Stat(path); err != nil {
				t.Fatal("restart removed pending session state")
			}
		}
		switch mode {
		case "adopted", "quarantined":
			return
		case "unproven":
			gone.Store(true)
		case "copy failure", "unreadable":
			path := sessions
			if mode == "unreadable" {
				path = recordPath
			}
			requireScratchOK(t, os.Remove(path))
			requireScratchOK(t, os.Rename(path+".saved", path))
		}
		d.sweepConversations(time.Now())
	}
	testlimit.Wait(t, "record closed and scratch removed", func() bool {
		rec, found, err := store.Get(id)
		_, statErr := os.Lstat(dir)
		return err == nil && found && rec.Ended() && os.IsNotExist(statErr)
	})
	checkRetainedTurn(t, store, id, capture)
}

func checkRetainedTurn(t *testing.T, store *conversation.Store, id string, capture conversation.Capture) {
	t.Helper()
	if !store.RetainedReadable(id) {
		t.Fatal("no readable retained conversation")
	}
	rec, found, err := store.Get(id)
	if err != nil || !found || rec.RetainedFiles != 1 || len(rec.CredentialsDeleted) != 2 {
		t.Error("expected one rollout retained and both credentials deleted")
	}
	dst, err := store.RetainedPath(id)
	requireScratchOK(t, err)
	if readSeatFile(t, filepath.Join(dst, "sessions", "rollout-thread.jsonl")) != "earlier turn" {
		t.Error("lost earlier turn")
	}
	for _, path := range capture.CredentialFiles {
		if _, err := os.Lstat(filepath.Join(dst, filepath.Base(path))); !os.IsNotExist(err) {
			t.Error("credential copied")
		}
	}
}

// A session whose shim still runs keeps its scratch, also while it changes
// sets and while it is in neither, as a session that is only held.
func TestScratchSweepKeepsRunningShims(t *testing.T) {
	const id = "running"
	key := sessionshim.Identity{OrgID: "o", SessionID: id}
	quarantined := []sessionshim.QuarantinedSession{{OrgID: "o", SessionID: id, ConsumesCapacity: true}}
	setup := func(t *testing.T, pid int) (*Daemon, string) {
		t.Helper()
		s, _, _ := seatTmpSpawner(t)
		d := newConversationDaemon(t)
		d.spawner = s
		dir := restartScratch(t)
		record := sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{id: {Path: dir, PID: pid}}}
		requireScratchOK(t, saveSessionTmpRecord(s.opts.SessionTmpRecordDir, record))
		return d, dir
	}
	t.Run("stopping", func(t *testing.T) {
		d, dir := setup(t, 0)
		d.landingCancel()
		d.sweepSessionTmpDirs()
		_, err := os.Stat(dir)
		requireScratchOK(t, err)
	})
	t.Run("other daemon", func(t *testing.T) {
		d, dir := setup(t, os.Getppid())
		d.sweepConversations(time.Now())
		if _, err := os.Stat(dir); err != nil {
			t.Fatal("removed another daemon's scratch")
		}
	})
	t.Run("changes sets", func(t *testing.T) {
		d, dir := setup(t, 0)
		d.shims.quarantined = quarantined
		done := make(chan struct{})
		t.Cleanup(func() { <-done })
		go func() {
			defer close(done)
			for t.Context().Err() == nil {
				time.Sleep(50 * time.Microsecond)
				d.shims.mu.Lock()
				if _, ok := d.shims.adopted[key]; ok {
					delete(d.shims.adopted, key)
					d.shims.quarantined = quarantined
				} else {
					d.shims.quarantined = nil
					d.shims.adopted[key] = adoptedShim{}
				}
				d.shims.mu.Unlock()
			}
		}()
		for i := range 5000 {
			d.sweepSessionTmpDirs()
			if _, err := os.Lstat(dir); err != nil {
				t.Fatalf("sweep %d removed a running session's scratch", i)
			}
		}
	})
	t.Run("in neither set", func(t *testing.T) {
		d, dir := setup(t, 0)
		registry, err := d.sessionShimRegistry()
		requireScratchOK(t, err)
		mustWrite(t, filepath.Join(registry.Dir(), "000.json"), []byte("{"), 0o600)
		d.sweepSessionTmpDirs()
		_, err = os.Stat(dir)
		requireScratchOK(t, err)
		gone := false
		d.opts.conversationProcessGone = func(int) bool { return gone }
		rec := validShimDiscoveryRecord(registry.Dir(), key, 1, sessionshim.ProcessIdentity{PID: 42}, "shim")
		rec.SocketPath = registry.SocketPath(key)
		requireScratchOK(t, registry.Put(rec))
		d.sweepSessionTmpDirs()
		if _, err := os.Lstat(dir); err != nil {
			t.Fatal("sweep removed a running session's scratch")
		}
		gone = true
		d.sweepSessionTmpDirs()
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatal("scratch of an ended session stays")
		}
	})
}
