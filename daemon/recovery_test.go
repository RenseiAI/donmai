package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	providercodex "github.com/RenseiAI/donmai/provider/harness/codex"
	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/sessionshim"
)

func recoveryDaemon(t *testing.T) (*Daemon, *WorkerSpawner, string) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	d := newConversationDaemon(t)
	s, r, _ := seatTmpSpawner(t)
	d.spawner = s
	d.configureSessionCleanup(s)
	return d, s, r
}

func TestRecoveryRelaunch(t *testing.T) {
	for _, mode := range []string{"another", "same", "failed", "living", "copy", "unreadable", "between", "shared", "no report", "no detail"} {
		t.Run(mode, func(t *testing.T) {
			d, s, r := recoveryDaemon(t)
			const id = "repeat"
			dir := restartScratch(t)
			requireScratchOK(t, saveSessionTmpRecord(r, sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{id: {Path: dir}}}))
			store := d.conversationStore()
			now := time.Now().Add(-time.Hour)
			home := filepath.Join(dir, "home")
			file := filepath.Join(home, "sessions", "rollout-thread.jsonl")
			mustWrite(t, file, []byte("first"), 0o600)
			resolved, err := filepath.EvalSymlinks(home)
			requireScratchOK(t, err)
			c := conversation.Capture{Harness: conversation.HarnessCodex, StateKind: conversation.StateKindCodexHome, ConversationID: "thread", StatePath: resolved, HarnessPID: 42, RunPublishedAt: now}
			_, err = store.CaptureForRun(id, c, now, now)
			requireScratchOK(t, err)
			target := dir
			if mode == "another" {
				requireScratchOK(t, store.PutRetentionDays(id, 2))
			}
			if mode == "another" || mode == "living" || mode == "between" {
				target = restartScratch(t)
			}
			claim, err := s.prepareSessionTmpDir(id, target)
			requireScratchOK(t, err)
			gone := mode != "living" && mode != "no report" && mode != "no detail"
			name := id
			s.removeScratch = func(path string) error {
				if path == dir && !store.RetainedReadable(name) {
					t.Error("removal started before the earlier copy was readable")
					return os.ErrPermission
				}
				switch path {
				case dir:
					return os.RemoveAll(dir)
				case target:
					return os.RemoveAll(target)
				default:
					t.Error("unexpected removal target")
					return os.ErrPermission
				}
			}
			publish := func() {
				if mode == "no detail" {
					return
				}
				started := time.Now()
				d.sessionDetails.Set(&SessionDetail{SessionID: id, RunPublishedAt: started})
				if mode == "failed" || mode == "unreadable" || mode == "no report" {
					return
				}
				next := codexConversationFixture(t)
				if mode == "shared" {
					next = c
					next.HarnessPID = 0
				} else {
					name = conversation.ArchiveKey(id, now)
				}
				next.RunPublishedAt = started
				resp, b := postJSON(t, newQuotaTestServer(t, d).URL+"/api/daemon/sessions/"+id+"/conversation", next)
				if resp.StatusCode != 200 {
					t.Fatalf("capture %s", b)
				}
				rec, _, err := store.Get(id)
				requireScratchOK(t, err)
				if rec.HarnessPID == 42 {
					t.Error("inherited earlier process")
				}
			}
			d.opts.conversationProcessGone = func(pid int) bool {
				if mode == "between" && name == id {
					publish()
				}
				return gone && pid == 42
			}
			if mode == "between" {
				d.sweepConversations(time.Now())
				rec, _, err := store.Get(id)
				requireScratchOK(t, err)
				if rec.Ended() {
					t.Fatal("pass closed replacement")
				}
			} else {
				publish()
			}
			broken := ""
			switch mode {
			case "unreadable":
				broken = filepath.Join(store.Root(), id, "record.json")
			case "copy":
				broken = filepath.Dir(file)
			}
			if broken != "" {
				requireScratchOK(t, os.Rename(broken, broken+".saved"))
				if mode == "copy" {
					requireScratchOK(t, os.Symlink(broken+".saved", broken))
				} else {
					requireScratchOK(t, os.Mkdir(broken, 0o700))
				}
			}
			if mode == "failed" {
				s.cleanupSessionTmpClaim(id, claim)
			} else {
				d.onSessionEndedConversation(SessionEvent{Kind: SessionEventEnded, Spec: seatTmpSpec(id, target)})
				s.CleanupSessionTmpDir(id)
			}
			d.sessionDetails.Delete(id)
			if mode != "shared" {
				if _, err := os.Stat(dir); err != nil {
					t.Fatal("removed before copy")
				}
			}
			if !gone || broken != "" {
				d.sweepConversations(time.Now())
				if _, err := os.Stat(dir); err != nil {
					t.Fatal("removed pending scratch")
				}
				rec, ok, err := store.Get(name)
				if mode != "unreadable" && (err != nil || !ok || rec.Ended()) {
					t.Fatal("lost pending run")
				}
				gone = true
				if broken != "" {
					requireScratchOK(t, os.Remove(broken))
					requireScratchOK(t, os.Rename(broken+".saved", broken))
				}
			}
			d.sweepConversations(time.Now())
			if mode == "another" {
				rec, _, _ := store.Get(name)
				if rec.EndedAt == nil || rec.RetainUntil == nil || rec.RetainUntil.Sub(*rec.EndedAt) != 48*time.Hour {
					t.Error("archive lost retention")
				}
			}
			dst, err := store.RetainedPath(name)
			requireScratchOK(t, err)
			if !store.RetainedReadable(name) || readSeatFile(t, filepath.Join(dst, "sessions", filepath.Base(file))) != "first" {
				t.Error("missing retained first turn")
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Error("scratch not reclaimed")
			}
		})
	}
}

func recoveryLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func widenRecoveryDir(dir string) error {
	f, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Chmod(".", 0o750)
}

func TestRecoveryRegistry(t *testing.T) {
	for _, mode := range []string{"missing", "wide", "gone", "announced", "misnamed", "incomplete", "organizations", "hold", "refused", "once"} {
		t.Run(mode, func(t *testing.T) {
			d, _, r := recoveryDaemon(t)
			dir := restartScratch(t)
			requireScratchOK(t, saveSessionTmpRecord(r, sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{"repeat": {Path: dir}, "other": {Path: restartScratch(t)}}}))
			regdir := d.sessionShimConfig().RegistryDir
			calls := 0
			d.opts.conversationProcessGone = func(pid int) bool { calls++; return pid == 42 }
			put := func(path, org string, pid int) {
				reg, err := sessionshim.NewRegistry(path)
				requireScratchOK(t, err)
				key := sessionshim.Identity{OrgID: org, SessionID: "repeat"}
				rec := validShimDiscoveryRecord(path, key, 1, sessionshim.ProcessIdentity{PID: pid}, "shim")
				rec.SocketPath = reg.SocketPath(key)
				requireScratchOK(t, reg.Put(rec))
				if mode == "misnamed" {
					requireScratchOK(t, os.Rename(filepath.Join(path, key.RecordName()), filepath.Join(path, "wrong.json")))
				}
			}
			switch mode {
			case "missing", "gone":
				if mode == "gone" {
					_, err := d.sessionShimRegistry()
					requireScratchOK(t, err)
				}
				requireScratchOK(t, os.Remove(regdir))
			case "wide":
				requireScratchOK(t, widenRecoveryDir(regdir))
			case "hold", "refused":
				path := t.TempDir()
				reg, err := sessionshim.NewRegistry(path)
				requireScratchOK(t, err)
				if mode == "hold" {
					d.shims.successorHold = &sessionShimSuccessorHold{registry: reg}
					requireScratchOK(t, os.Remove(path))
				} else {
					d.opts.SessionShimPendingSetup = &SessionShimPendingSetup{RegistryDir: path}
					d.shims.setupClosed = true
					mustWrite(t, filepath.Join(path, "bad.json"), []byte("{"), 0o600)
				}
			case "announced":
				path := t.TempDir()
				d.shims.setupPending = &sessionShimAnnouncedSetup{cfg: SessionShimConfig{RegistryDir: path}}
				put(path, "one", 43)
			case "misnamed":
				put(regdir, "one", 43)
			case "incomplete":
				put(regdir, "one", 42)
				mustWrite(t, filepath.Join(regdir, "broken.json"), []byte("{"), 0o600)
			case "organizations":
				put(regdir, "one", 43)
				put(regdir, "two", 42)
			case "once":
				put(regdir, "one", 43)
			}
			buf := recoveryLog(t)
			d.sweepSessionTmpDirs()
			if mode == "wide" || mode == "missing" || mode == "gone" {
				d.shimLiveness("repeat", "one")
				d.shimTombstone("repeat", "one")
				d.liveAdoptedCodexHomes(t.Context())
				if mode != "gone" && d.openedShimRegistry() != nil {
					t.Error("cleanup installed a registry")
				}
			}
			if mode == "once" && calls != 1 {
				t.Fatalf("registry probes %d", calls)
			}
			_, err := os.Stat(dir)
			if mode == "missing" || mode == "incomplete" {
				// The damaged file says nothing about a session with a readable dead shim.
				if !os.IsNotExist(err) {
					t.Errorf("%s registry blocked cleanup", mode)
				}
			} else {
				requireScratchOK(t, err)
			}
			fi, err := os.Stat(regdir)
			if mode == "wide" && (err != nil || fi.Mode().Perm() != 0o750) {
				t.Error("repaired mode")
			}
			if (mode == "missing" || mode == "gone") && !os.IsNotExist(err) {
				t.Error("created registry")
			}
			if mode == "incomplete" {
				d.sweepSessionTmpDirs()
				if strings.Count(buf.String(), "retained pending proof") != 1 || strings.Count(buf.String(), "registry_unreadable=1") != 3 {
					t.Fatal(buf.String())
				}
			}
		})
	}
}

func TestRecoveryClaim(t *testing.T) {
	for _, mode := range []string{"lock", "matching", "gone", "owner", "foreign", "reuse"} {
		t.Run(mode, func(t *testing.T) {
			d, s, r := recoveryDaemon(t)
			dir := restartScratch(t)
			requireScratchOK(t, os.Remove(dir))
			sessionTmpAfterCreateHookForTest = func(string) {
				if s.sessionTmpRecordMu.TryLock() {
					s.sessionTmpRecordMu.Unlock()
					t.Error("preparation unlocked")
				}
			}
			t.Cleanup(func() { sessionTmpAfterCreateHookForTest = nil })
			claim, err := s.prepareSessionTmpDir("repeat", dir)
			requireScratchOK(t, err)
			buf := recoveryLog(t)
			switch mode {
			case "lock":
				return
			case "matching":
				s.finishScratchRecord("repeat", dir+"-different", true)
			case "gone":
				requireScratchOK(t, os.RemoveAll(dir))
				s.CleanupSessionTmpDir("repeat")
			case "owner", "foreign":
				if mode == "foreign" {
					requireScratchOK(t, writeSessionTmpOwner(dir, "other", claim.Gen))
				} else {
					requireScratchOK(t, writeSessionTmpOwner(dir, "repeat", claim.Gen+1))
				}
				s.CleanupSessionTmpDir("repeat")
				if !strings.Contains(buf.String(), dir) {
					t.Error("missing ownership warning")
				}
			case "reuse":
				record, err := loadSessionTmpRecord(r)
				requireScratchOK(t, err)
				self, err := sessionshim.Self()
				requireScratchOK(t, err)
				entry := record.Entries["repeat"]
				if entry.StartedAt == 0 || entry.StartedAt != self.StartedAt || entry.StartTicks != self.StartTicks || entry.BootID != self.BootID {
					t.Fatal("missing process identity")
				}
				entry.StartedAt++
				if entry.StartTicks != 0 {
					entry.StartTicks++
				}
				record.Entries["repeat"] = entry
				requireScratchOK(t, saveSessionTmpRecord(r, record))
				d.sweepSessionTmpDirs()
			}
			record, err := loadSessionTmpRecord(r)
			requireScratchOK(t, err)
			e, ok := record.Entries["repeat"]
			if mode == "gone" || mode == "reuse" {
				if ok {
					t.Error("stale entry")
				}
			} else if !ok || e.Path != dir || e.PID == 0 {
				t.Error("forgot current entry")
			}
		})
	}
}

func TestRecoveryStop(t *testing.T) {
	d, s, r := recoveryDaemon(t)
	requireScratchOK(t, saveSessionTmpRecord(r, sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{"repeat": {Path: restartScratch(t)}}}))
	entered, release := make(chan struct{}), make(chan struct{})
	s.removeScratch = func(string) error {
		close(entered)
		<-release
		return os.ErrPermission
	}
	d.startConversationSweepLoop(t.Context())
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("removal never started")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err := d.Stop(ctx)
	close(release)
	if err == nil || ctx.Err() == nil {
		t.Error("stop returned before pass completed")
	}
	requireScratchOK(t, d.Stop(t.Context()))
	select {
	case <-d.conversationSweepDone:
	default:
		t.Error("loop still running")
	}
}

func TestRecoveryRemoval(t *testing.T) {
	d, s, r := recoveryDaemon(t)
	dir := restartScratch(t)
	_, err := s.prepareSessionTmpDir("repeat", dir)
	requireScratchOK(t, err)
	s.removeScratch = func(string) error {
		record, err := loadSessionTmpRecord(r)
		requireScratchOK(t, err)
		if record.Entries["repeat"].Path != dir {
			t.Error("forgot before removal")
		}
		return os.ErrPermission
	}
	buf := recoveryLog(t)
	s.CleanupSessionTmpDir("repeat")
	d.sweepSessionTmpDirs()
	record, err := loadSessionTmpRecord(r)
	requireScratchOK(t, err)
	if e := record.Entries["repeat"]; e.Path != dir || e.PID != 0 {
		t.Fatal("failed removal not queued")
	}
	if !strings.Contains(buf.String(), "removal_failed=1") || !strings.Contains(buf.String(), dir) {
		t.Fatal(buf.String())
	}
	s.removeScratch = nil
	d.sweepSessionTmpDirs()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("retry did not remove scratch")
	}
}

func TestRecoveryForeignMarker(t *testing.T) {
	d, _, r := recoveryDaemon(t)
	dir := restartScratch(t)
	requireScratchOK(t, writeSessionTmpOwner(dir, "other", 1))
	requireScratchOK(t, saveSessionTmpRecord(r, sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{"repeat": {Path: dir}}}))
	buf := recoveryLog(t)
	d.sweepSessionTmpDirs()
	record, err := loadSessionTmpRecord(r)
	requireScratchOK(t, err)
	if _, err := os.Stat(dir); err != nil || record.Entries["repeat"].Path != dir || !strings.Contains(buf.String(), "ownership_failed=1") || !strings.Contains(buf.String(), dir) {
		t.Fatal("foreign scratch must stay on record with a warning")
	}
}

func TestRecoveryTombstones(t *testing.T) {
	for _, mode := range []string{"reaped", "ambiguous", "unreadable"} {
		t.Run(mode, func(t *testing.T) {
			d, _, r := recoveryDaemon(t)
			putTestTombstone(t, d, true)
			reg := d.openedShimRegistry()
			switch mode {
			case "unreadable":
				mustWrite(t, filepath.Join(reg.Dir(), "bad.tombstone.json"), []byte("{"), 0o600)
			case "ambiguous":
				requireScratchOK(t, reg.PutTombstone(sessionshim.Tombstone{
					SchemaVersion: sessionshim.RecordSchemaVersion,
					OrgID:         d.sessionShimConfig().orgID(), SessionID: "pred",
					ShimID: "second", ProcessEpoch: 2, ObservedAtUnixNano: time.Now().UnixNano(), GroupReaped: true,
				}))
			}
			store := d.conversationStore()
			c := codexConversationFixture(t)
			c.HarnessPID = 0
			_, err := store.Capture("pred", c, time.Now().Add(-time.Minute))
			requireScratchOK(t, err)
			dir := restartScratch(t)
			requireScratchOK(t, saveSessionTmpRecord(r, sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{"pred": {Path: dir}}}))
			d.sweepConversations(time.Now())
			_, err = os.Stat(dir)
			// A damaged end record never says that a session still runs.
			if mode != "ambiguous" {
				if !os.IsNotExist(err) || !store.RetainedReadable("pred") {
					t.Fatal("missing retained conversation or leftover scratch")
				}
			} else if err != nil || store.RetainedReadable("pred") {
				t.Fatal("uncertain tombstone allowed cleanup")
			}
		})
	}
}

func TestRecoveryOrdinaryEnd(t *testing.T) {
	for _, state := range []string{"present", "empty", "gone"} {
		for _, broken := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/damaged=%t", state, broken), func(t *testing.T) {
				d, s, r := recoveryDaemon(t)
				if broken {
					mustWrite(t, filepath.Join(d.sessionShimConfig().RegistryDir, "other.json"), []byte("{"), 0o600)
				}
				for run := 1; run <= 2; run++ {
					c := codexConversationFixture(t)
					if state != "present" {
						requireScratchOK(t, os.RemoveAll(filepath.Join(c.StatePath, "sessions")))
					}
					c.RunPublishedAt = time.Now()
					d.sessionDetails.Set(&SessionDetail{SessionID: "pred", RunPublishedAt: c.RunPublishedAt})
					_, err := d.conversationStore().CaptureForRun("pred", c, time.Now(), c.RunPublishedAt)
					requireScratchOK(t, err)
					if state == "gone" {
						requireScratchOK(t, os.RemoveAll(c.StatePath))
					}
					d.onSessionEndedConversation(SessionEvent{Kind: SessionEventEnded, Spec: seatTmpSpec("pred", "")})
					d.sessionDetails.Delete("pred")
					rec, ok, err := d.conversationStore().Get("pred")
					if err != nil || !ok || !rec.Ended() || rec.Retained != (state == "present") {
						t.Fatalf("run %d did not close correctly", run)
					}
					dir := restartScratch(t)
					requireScratchOK(t, saveSessionTmpRecord(r, sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{"pred": {Path: dir}}}))
					s.SweepSessionTmpDirs(nil)
					if _, err := os.Stat(dir); !os.IsNotExist(err) {
						t.Error("closed run blocked scratch")
					}
					resp, status := d.ResumeSession("pred", ResumeRequest{Mode: "auto", DryRun: true, Credential: &c.Credential})
					if status != 200 || (resp.Mode == conversation.ModeNative) != (state == "present") {
						t.Errorf("run %d resume %d %s", run, status, resp.Mode)
					}
				}
			})
		}
	}
}

func TestRecoveryMarker(t *testing.T) {
	for _, mode := range []string{"old", "alive", "archive", "damaged"} {
		t.Run(mode, func(t *testing.T) {
			d, _, _ := recoveryDaemon(t)
			store := d.conversationStore()
			c := codexConversationFixture(t)
			start := time.Now().Add(-time.Hour)
			c.RunPublishedAt = start
			if mode == "alive" {
				self, err := sessionshim.Self()
				requireScratchOK(t, err)
				c.HarnessPID, c.HarnessStartedAt = self.PID, self.StartedAt
				c.HarnessStartTicks, c.HarnessBootID = self.StartTicks, self.BootID
			} else {
				c.HarnessPID = 0
			}
			_, err := store.CaptureForRun("pred", c, start, start)
			requireScratchOK(t, err)
			observed := start.Add(time.Minute)
			if mode == "old" {
				observed = start
			}
			putScopedTombstone(t, d, "", "pred", true, observed, nil)
			if mode == "damaged" {
				mustWrite(t, filepath.Join(d.sessionShimConfig().RegistryDir, "other.json"), []byte("{"), 0o600)
			}
			resp, status := d.ResumeSession("pred", ResumeRequest{Mode: "native", DryRun: true, Credential: &c.Credential})
			if (status == 200) != (mode == "archive" || mode == "damaged") {
				t.Errorf("marker preview %d %s", status, resp.Mode)
			}
			name := "pred"
			if mode == "archive" {
				next := codexConversationFixture(t)
				next.RunPublishedAt = time.Now()
				_, err = store.CaptureForRun(name, next, time.Now(), next.RunPublishedAt)
				requireScratchOK(t, err)
				requireScratchOK(t, store.PutRetentionDays(name, 2))
				name = conversation.ArchiveKey("pred", start)
				d.sessionDetails.Set(&SessionDetail{SessionID: "pred"})
				d.sweepConversations(time.Now())
				if rec, _, _ := store.Get(name); rec.Ended() {
					t.Fatal("ignored active session")
				}
				d.sessionDetails.Delete("pred")
			}
			d.sweepConversations(time.Now())
			rec, ok, err := store.Get(name)
			if err != nil || !ok || rec.Ended() != (mode == "archive" || mode == "damaged") {
				t.Fatal("marker applied to wrong run")
			}
			if mode == "archive" && (rec.RetainUntil == nil || !rec.RetainUntil.Equal(observed.Add(48*time.Hour))) {
				t.Error("lost session retention")
			}
		})
	}
}

func TestRecoveryCleanupWarning(t *testing.T) {
	d, s, r := recoveryDaemon(t)
	buf := recoveryLog(t)
	c := codexConversationFixture(t)
	_, err := d.conversationStore().Capture("open", c, time.Now())
	requireScratchOK(t, err)
	checked := false
	d.opts.CodexOrphanSweeper = func(_ context.Context, opts providercodex.SweepOptions) providercodex.SweepReport {
		if _, ok := opts.ProtectedHomes[c.StatePath]; !ok {
			t.Error("open home not protected")
		}
		checked = true
		return providercodex.SweepReport{}
	}
	d.sweepCodexOrphans(t.Context())
	if !checked {
		t.Fatal("healthy sweep skipped")
	}
	// One damaged record conceals the home of one session, not of all.
	regdir := d.sessionShimConfig().RegistryDir
	mustWrite(t, filepath.Join(regdir, "bad.json"), []byte("{"), 0o600)
	checked = false
	d.sweepCodexOrphans(t.Context())
	if !checked {
		t.Error("one damaged record stopped the sweep")
	}
	d.opts.CodexOrphanSweeper = func(context.Context, providercodex.SweepOptions) providercodex.SweepReport {
		t.Fatal("unsafe sweep")
		return providercodex.SweepReport{}
	}
	requireScratchOK(t, widenRecoveryDir(regdir))
	d.sweepCodexOrphans(t.Context())
	d.sweepCodexOrphans(t.Context())
	if strings.Count(buf.String(), "registry_unreadable=1 open_runs=1") != 1 {
		t.Error("missing or repeated codex warning")
	}
	mustChmod(t, regdir, 0o700)
	s.spawnReservations = map[string]struct{}{"active": {}}
	record := sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{"active": {PID: os.Getpid(), Path: restartScratch(t)}}}
	requireScratchOK(t, saveSessionTmpRecord(r, record))
	d.sweepSessionTmpDirs()
	record.Entries["dead"] = sessionTmpRecordEntry{Path: restartScratch(t)}
	requireScratchOK(t, saveSessionTmpRecord(r, record))
	d.sweepSessionTmpDirs()
	if !strings.Contains(buf.String(), `retained pending proof" registry_unreadable=1`) {
		t.Error("active session consumed warning")
	}
}

func TestRecoveryPartialRemoval(t *testing.T) {
	d, s, _ := recoveryDaemon(t)
	dir := restartScratch(t)
	_, err := s.prepareSessionTmpDir("pred", dir)
	requireScratchOK(t, err)
	s.removeScratch = func(path string) error {
		if path != dir {
			t.Fatal("unexpected removal path")
		}
		requireScratchOK(t, os.Remove(filepath.Join(dir, sessionTmpOwnerFile)))
		return os.ErrPermission
	}
	s.CleanupSessionTmpDir("pred")
	s.removeScratch = nil
	d.sweepSessionTmpDirs()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("partial removal never retried")
	}
}

func TestRecoveryLateCapture(t *testing.T) {
	for _, later := range []bool{false, true} {
		d, _, _ := recoveryDaemon(t)
		start := time.Now().Add(-time.Minute)
		d.sessionDetails.Set(&SessionDetail{SessionID: "late", RunPublishedAt: start})
		c := codexConversationFixture(t)
		c.RunPublishedAt = start
		if later {
			c.RunPublishedAt = time.Now()
		}
		d.opts.conversationNow = func() time.Time {
			_, err := d.conversationStore().CaptureForRun("late", c, time.Now(), c.RunPublishedAt)
			requireScratchOK(t, err)
			return time.Now()
		}
		d.finalizeConversation("late", conversation.EndStatusEnded, "")
		if rec, _, _ := d.conversationStore().Get("late"); rec.Ended() == later {
			t.Error("late capture closed for wrong publication")
		}
	}
}

func TestRecoveryQuarantine(t *testing.T) {
	d, _, _ := recoveryDaemon(t)
	key := shimIncarnation{identity: sessionshim.Identity{OrgID: "org", SessionID: "pred"}}
	_, err := d.conversationStore().Capture("pred", codexConversationFixture(t), time.Now().Add(-time.Hour))
	requireScratchOK(t, err)
	d.sessionDetails.Set(&SessionDetail{SessionID: "pred", RunPublishedAt: time.Now()})
	d.shims.mu.Lock()
	d.noteQuarantinedDetailLocked(key)
	d.shims.mu.Unlock()
	d.endQuarantinedSession(key, time.Now())
	d.shims.wg.Wait()
	if rec, ok, err := d.conversationStore().Get("pred"); err != nil || !ok || rec.Ended() {
		t.Error("quarantine closed previous run")
	}
}

func TestRecoveryProtectedPath(t *testing.T) {
	for _, mode := range []string{"alias", "reservation"} {
		t.Run(mode, func(t *testing.T) {
			_, s, r := recoveryDaemon(t)
			dir := restartScratch(t)
			entries := map[string]sessionTmpRecordEntry{"dead": {Path: dir}}
			if mode == "alias" {
				resolved, err := filepath.EvalSymlinks(dir)
				requireScratchOK(t, err)
				if resolved == dir {
					resolved = filepath.Join(t.TempDir(), "alias")
					requireScratchOK(t, os.Symlink(dir, resolved))
				}
				entries["active"] = sessionTmpRecordEntry{PID: os.Getpid(), Path: resolved}
			}
			requireScratchOK(t, saveSessionTmpRecord(r, sessionTmpRecord{Version: 1, Entries: entries}))
			s.sweepSessionTmpDirs(t.Context(), nil, func(id string) bool {
				if mode == "reservation" {
					s.mu.Lock()
					s.spawnReservations = map[string]struct{}{id: {}}
					s.mu.Unlock()
				}
				return false
			})
			if _, err := os.Stat(dir); err != nil {
				t.Error("removed protected path")
			}
		})
	}
}

func TestRecoveryMissingSource(t *testing.T) {
	d, s, _ := recoveryDaemon(t)
	c := codexConversationFixture(t)
	_, err := d.conversationStore().Capture("pred", c, time.Now())
	requireScratchOK(t, err)
	requireScratchOK(t, os.RemoveAll(c.StatePath))
	dir := restartScratch(t)
	_, err = s.prepareSessionTmpDir("pred", dir)
	requireScratchOK(t, err)
	s.CleanupSessionTmpDir("pred")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("missing source blocked different directory")
	}
}

func TestRecoveryUnusedRegistry(t *testing.T) {
	d, s, r := recoveryDaemon(t)
	path := filepath.Join(t.TempDir(), "unused")
	d.opts.SessionShimPendingSetup = &SessionShimPendingSetup{RegistryDir: path}
	restartOpts := d.opts
	for _, stage := range []string{"fresh", "abandoned", "restart"} {
		switch stage {
		case "abandoned":
			d.AbandonSessionShimSetup("no launch")
		case "restart":
			d = New(restartOpts)
			d.spawner = s
			d.configureSessionCleanup(s)
		}
		if stage != "abandoned" {
			setup := d.announceSessionShimSetup()
			d.holdReleasedSessionShims(setup.cfg, false)
		}
		c := codexConversationFixture(t)
		d.opts.conversationProcessGone = func(int) bool { return true }
		store := d.conversationStore()
		_, err := store.Capture(stage, c, time.Now().Add(-time.Minute))
		requireScratchOK(t, err)
		for _, mode := range []string{"native", "auto", "lossy"} {
			if _, status := d.ResumeSession(stage, ResumeRequest{Mode: mode, DryRun: true, Credential: &c.Credential}); status != 200 {
				t.Errorf("%s %s preview returned %d", stage, mode, status)
			}
		}
		dir := restartScratch(t)
		requireScratchOK(t, saveSessionTmpRecord(r, sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{stage: {Path: dir}}}))
		ran := false
		d.opts.CodexOrphanSweeper = func(context.Context, providercodex.SweepOptions) providercodex.SweepReport {
			ran = true
			return providercodex.SweepReport{}
		}
		d.sweepCodexOrphans(t.Context())
		d.sweepConversations(time.Now())
		if _, err := os.Stat(dir); !os.IsNotExist(err) || !ran || !store.RetainedReadable(stage) {
			t.Errorf("%s cleanup incomplete", stage)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("created unused registry")
		}
	}
	requireScratchOK(t, os.Mkdir(path, 0o700))
	if _, status := d.ResumeSession("restart", ResumeRequest{Mode: "lossy", DryRun: true}); status != 200 {
		t.Fatal("refused existing registry")
	}
	requireScratchOK(t, os.Remove(path))
	if _, status := d.ResumeSession("restart", ResumeRequest{Mode: "lossy", DryRun: true}); status == 200 {
		t.Error("trusted vanished registry")
	}
}

func TestRecoveryMarkerRetry(t *testing.T) {
	for _, mode := range []string{"interrupted adoption", "bare pid", "alias"} {
		t.Run(mode, func(t *testing.T) {
			d, _, _ := recoveryDaemon(t)
			c := codexConversationFixture(t)
			c.HarnessPID = 0
			observed := time.Now().Add(-time.Minute)
			captured := observed.Add(-time.Minute)
			putScopedTombstone(t, d, "", "pred", true, observed, nil)
			switch mode {
			case "interrupted adoption":
				// Crash after retainCandidateOnce's capture, before finalization.
				captured = observed
			case "bare pid":
				c.HarnessPID = os.Getpid()
			case "alias":
				link := filepath.Join(t.TempDir(), "alias")
				requireScratchOK(t, os.Symlink(d.sessionShimConfig().RegistryDir, link))
				d.opts.SessionShimPendingSetup = &SessionShimPendingSetup{RegistryDir: link}
			}
			store := d.conversationStore()
			_, err := store.Capture("pred", c, captured)
			requireScratchOK(t, err)
			if _, status := d.ResumeSession("pred", ResumeRequest{Mode: "native", DryRun: true, Credential: &c.Credential}); status != 200 {
				t.Errorf("preview returned %d", status)
			}
			d.sweepConversations(time.Now())
			if !store.RetainedReadable("pred") {
				t.Error("marker did not close run")
			}
		})
	}
}

func TestRecoveryHeldWarning(t *testing.T) {
	d, _, r := recoveryDaemon(t)
	key := sessionshim.Identity{OrgID: "org", SessionID: "held"}
	d.shims.pendingHolds = map[sessionshim.Identity]sessionShimPendingHold{key: {}}
	reg, err := d.sessionShimRegistry()
	requireScratchOK(t, err)
	rec := validShimDiscoveryRecord(reg.Dir(), key, 1, sessionshim.ProcessIdentity{PID: os.Getpid()}, "shim")
	rec.SocketPath = reg.SocketPath(key)
	requireScratchOK(t, reg.Put(rec))
	d.opts.conversationProcessGone = func(pid int) bool { return pid != os.Getpid() }
	scratch := restartScratch(t)
	record := sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{"held": {Path: scratch}}}
	requireScratchOK(t, saveSessionTmpRecord(r, record))
	buf := recoveryLog(t)
	d.sweepSessionTmpDirs()
	if _, err := os.Stat(scratch); err != nil || strings.Contains(buf.String(), "retained pending proof") {
		t.Error("healthy hold lost its scratch or consumed warning")
	}
	record.Entries["unknown"] = sessionTmpRecordEntry{Path: restartScratch(t), PID: os.Getpid()}
	requireScratchOK(t, saveSessionTmpRecord(r, record))
	buf.Reset()
	d.sweepSessionTmpDirs()
	if !strings.Contains(buf.String(), `retained pending proof" registry_unreadable=0 conversation_not_copied=0 process_alive=2`) {
		t.Error("missing warning for unknown owner")
	}
}

func TestRecoveryAbandonedHoldRegistry(t *testing.T) {
	d, _, r := recoveryDaemon(t)
	path := t.TempDir()
	d.opts.SessionShimPendingSetup = &SessionShimPendingSetup{RegistryDir: path}
	setup := d.announceSessionShimSetup()
	d.holdReleasedSessionShims(setup.cfg, false)
	d.AbandonSessionShimSetup("no launch")
	requireScratchOK(t, os.Remove(path))
	dir := restartScratch(t)
	requireScratchOK(t, saveSessionTmpRecord(r, sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{"previous": {Path: dir}}}))
	d.sweepSessionTmpDirs()
	if _, err := os.Stat(dir); err != nil {
		t.Error("forgot vanished registry after hold release")
	}
}

func TestRecoveryIncompleteInventory(t *testing.T) {
	d, _, _ := recoveryDaemon(t)
	store := d.conversationStore()
	c := codexConversationFixture(t)
	_, err := store.Capture("open", c, time.Now())
	requireScratchOK(t, err)
	path := filepath.Join(store.Root(), "open", "record.json")
	data, err := os.ReadFile(path)
	requireScratchOK(t, err)
	mustChmod(t, path, 0)
	if os.Geteuid() == 0 {
		mustWrite(t, path, []byte("{"), 0o600)
	}
	now := time.Now()
	_, err = store.Capture("expired", codexConversationFixture(t), now)
	requireScratchOK(t, err)
	_, _, err = store.Finalize("expired", conversation.EndStatusEnded, "", now, time.Hour)
	requireScratchOK(t, err)
	gone := codexConversationFixture(t)
	gone.OrganizationID = d.sessionShimConfig().orgID()
	_, err = store.Capture("gone", gone, now)
	requireScratchOK(t, err)
	d.opts.conversationProcessGone = func(int) bool { return true }
	d.sweepConversations(now.Add(2 * time.Hour))
	// The unreadable record stays. The others are judged on their own evidence.
	if _, err := os.Stat(c.CredentialFiles[0]); err != nil {
		t.Error("the run with the unreadable record lost its login file")
	}
	if store.RetainedReadable("expired") {
		t.Error("an unreadable record stopped the retention of another run")
	}
	if rec, _, err := store.Get("gone"); err != nil || !rec.Ended() || !store.RetainedReadable("gone") {
		t.Errorf("an unreadable record kept another run open: %v", err)
	}
	if _, err := os.Stat(gone.CredentialFiles[0]); !os.IsNotExist(err) {
		t.Error("an unreadable record kept the login file of another run")
	}
	called := false
	d.opts.CodexOrphanSweeper = func(_ context.Context, opts providercodex.SweepOptions) providercodex.SweepReport {
		called = true
		if _, ok := opts.ProtectedHomes[c.StatePath]; !ok {
			t.Error("sweep allowed deletion of an uncopied home")
		}
		return providercodex.SweepReport{}
	}
	d.sweepCodexOrphans(t.Context())
	if called {
		t.Fatal("swept with incomplete inventory")
	}
	mustChmod(t, path, 0o600)
	mustWrite(t, path, data, 0o600)
	d.sweepCodexOrphans(t.Context())
	if !called {
		t.Error("no retry after repair")
	}
}

func TestRecoveryEmptyReplacement(t *testing.T) {
	d, _, _ := recoveryDaemon(t)
	store := d.conversationStore()
	now := time.Now()
	c := codexConversationFixture(t)
	_, err := store.Capture("same", c, now)
	requireScratchOK(t, err)
	_, _, err = store.Finalize("same", conversation.EndStatusFailed, "", now, 24*time.Hour)
	requireScratchOK(t, err)
	if !store.RetainedReadable("same") {
		t.Fatal("missing first copy")
	}
	c.RunPublishedAt = now.Add(time.Minute)
	c.ConversationID = "empty"
	_, err = store.CaptureForRun("same", c, c.RunPublishedAt, c.RunPublishedAt)
	requireScratchOK(t, err)
	d.opts.conversationProcessGone = func(int) bool { return true }
	if resp, _ := d.ResumeSession("same", ResumeRequest{DryRun: true, Mode: "native"}); resp.SavedStateAvailable || !resp.Refused {
		t.Error("offered previous copy for empty run")
	}
	if os.Geteuid() != 0 {
		// A nonempty, inaccessible backup prevents rotation of the first copy.
		dst, err := store.RetainedPath("same")
		requireScratchOK(t, err)
		backup := dst + ".old"
		mustWrite(t, filepath.Join(backup, "file"), []byte("hold"), 0o600)
		mustChmod(t, backup, 0)
		_, _, rotateErr := store.Finalize("same", conversation.EndStatusFailed, "", c.RunPublishedAt, 30*24*time.Hour)
		mustChmod(t, backup, 0o700)
		open, found, err := store.Get("same")
		requireScratchOK(t, err)
		if rotateErr == nil || !found || open.Ended() || !store.RetainedReadable("same") {
			t.Error("failed rotation must leave the new run open and preserve the first copy")
		}
	}
	rec, _, err := store.Finalize("same", conversation.EndStatusFailed, "", c.RunPublishedAt, 30*24*time.Hour)
	requireScratchOK(t, err)
	if !rec.Ended() || rec.Expired(now.Add(48*time.Hour)) || store.RetainedReadable("same") {
		t.Fatal("empty replacement extended the first copy")
	}
}

func TestRecoveryUnreadableReceipt(t *testing.T) {
	d, _, _ := recoveryDaemon(t)
	store := d.conversationStore()
	now := time.Now()
	requireScratchOK(t, store.WriteLaunchReceipt(conversation.LaunchReceipt{Version: conversation.LaunchReceiptVersion, SessionID: "pending", Harness: conversation.HarnessCodex, LaunchedAt: now}))
	path, err := store.LaunchReceiptPath("pending")
	requireScratchOK(t, err)
	mustWrite(t, path, []byte("{"), 0o600)
	old := now.Add(-48 * time.Hour)
	requireScratchOK(t, os.Chtimes(filepath.Dir(path), old, old))
	if removed, err := store.Sweep(now, 24*time.Hour, nil); err == nil || len(removed) != 0 {
		t.Fatalf("unreadable receipt: removed=%v err=%v", removed, err)
	}
}

func TestRecoveryLinkedHome(t *testing.T) {
	for _, mode := range []string{"open", "shim"} {
		t.Run(mode, func(t *testing.T) {
			d, _, _ := recoveryDaemon(t)
			c := codexConversationFixture(t)
			root, err := filepath.EvalSymlinks(filepath.Dir(c.StatePath))
			requireScratchOK(t, err)
			alias := filepath.Join(t.TempDir(), "alias")
			requireScratchOK(t, os.Symlink(root, alias))
			c.StatePath = filepath.Join(alias, filepath.Base(c.StatePath))
			c.CredentialFiles = []string{filepath.Join(c.StatePath, "auth.json") + "/"}
			var republish func()
			if mode == "open" {
				_, err = d.conversationStore().Capture("open", c, time.Now())
			} else {
				reg, e := d.sessionShimRegistry()
				requireScratchOK(t, e)
				key := sessionshim.Identity{OrgID: "one", SessionID: "live"}
				rec := validShimDiscoveryRecord(reg.Dir(), key, 1, sessionshim.ProcessIdentity{PID: os.Getpid()}, "shim")
				rec.SocketPath = reg.SocketPath(key)
				rec.ResumeKey = &sessionshim.ResumeKey{CodexHome: c.StatePath, ThreadID: "thread"}
				err = reg.Put(rec)
				republish = func() {
					_, e := reg.PutRetainingResumeKey(rec)
					requireScratchOK(t, e)
				}
			}
			requireScratchOK(t, err)
			d.opts.CodexOrphanSweeper = func(ctx context.Context, opts providercodex.SweepOptions) providercodex.SweepReport {
				opts.Root = root
				return providercodex.SweepOrphans(ctx, opts)
			}
			for _, stage := range []string{"linked", "detached"} {
				if stage == "detached" {
					requireScratchOK(t, os.Remove(alias))
					if republish != nil {
						republish()
					}
				}
				if report := d.sweepCodexOrphans(t.Context()); report.SkippedProtected == 0 {
					t.Errorf("%s home unprotected", stage)
				}
			}
			requireScratchOK(t, os.Symlink(alias, alias))
			report := d.sweepCodexOrphans(t.Context())
			if mode == "open" && report.Scanned != 0 {
				t.Error("swept with unresolved home")
			}
			if mode == "shim" && report.SkippedProtected == 0 {
				t.Error("home of a live session lost its protection with its link")
			}
			if mode == "open" {
				store := d.conversationStore()
				if !store.PendingScratch("open", root) {
					t.Error("lost original scratch")
				}
				d.opts.conversationProcessGone = func(int) bool { return true }
				d.sweepConversations(time.Now())
				if !store.RetainedReadable("open") {
					t.Error("lost original transcript")
				}
				if _, err := os.Stat(filepath.Join(root, filepath.Base(c.StatePath), "auth.json")); !os.IsNotExist(err) {
					t.Error("original credentials remain")
				}
			}
		})
	}
}

// TestRecoveryDamagedRecord has two crashed runs and one damaged file. Only
// the run that the file name belongs to may stay open.
func TestRecoveryDamagedRecord(t *testing.T) {
	for _, org := range []string{"", "org-a"} {
		for _, mode := range []string{"same session", "another session", "set aside", "foreign name", "running under a foreign name", "end record", "end record of another"} {
			t.Run(fmt.Sprintf("org=%s/%s", org, mode), func(t *testing.T) {
				d, _, _ := recoveryDaemon(t)
				reg, err := d.sessionShimRegistry()
				requireScratchOK(t, err)
				store := d.conversationStore()
				for _, id := range []string{"crashed", "named"} {
					c := codexConversationFixture(t)
					c.OrganizationID = org
					_, err = store.Capture(id, c, time.Now())
					requireScratchOK(t, err)
				}
				d.opts.conversationProcessGone = func(pid int) bool { return pid != os.Getpid() }
				named := sessionshim.Identity{OrgID: d.effectiveShimOrgID(org), SessionID: "named"}
				stranger := sessionshim.Identity{OrgID: "org-b", SessionID: "stranger"}
				file := filepath.Join(reg.Dir(), map[string]string{
					"same session":          named.RecordName(),
					"another session":       stranger.RecordName(),
					"set aside":             named.RecordName() + ".unreadable",
					"foreign name":          "bad.json",
					"end record":            named.TombstoneName(),
					"end record of another": stranger.TombstoneName(),
				}[mode])
				if mode == "running under a foreign name" {
					rec := validShimDiscoveryRecord(reg.Dir(), named, 1, sessionshim.ProcessIdentity{PID: os.Getpid()}, "shim")
					rec.SocketPath = reg.SocketPath(named)
					requireScratchOK(t, reg.Put(rec))
					requireScratchOK(t, os.Rename(filepath.Join(reg.Dir(), named.RecordName()), filepath.Join(reg.Dir(), "moved.json")))
				} else {
					mustWrite(t, file, []byte("{"), 0o600)
				}
				buf := recoveryLog(t)
				open := func(id string) bool {
					rec, ok, err := store.Get(id)
					if err != nil || !ok {
						t.Fatalf("%s: found %t, %v", id, ok, err)
					}
					return !rec.Ended()
				}
				d.sweepConversations(time.Now())
				if open("crashed") {
					t.Error("a damaged file kept the run of another session open")
				}
				want := 0
				if mode == "same session" {
					want = 1
				}
				if open("named") != (want == 1 || mode == "running under a foreign name") {
					t.Errorf("run of the named session: open = %t", open("named"))
				}
				if got := strings.Count(buf.String(), "its session record cannot be read"); got != want {
					t.Errorf("%d log lines, want %d: %s", got, want, buf)
				}
				if want == 1 {
					// The hold ends with the file.
					requireScratchOK(t, os.Rename(file, file+".unreadable"))
					d.sweepConversations(time.Now())
					if open("named") {
						t.Error("the run stays open after its record was set aside")
					}
				}
			})
		}
	}
}

// TestRecoveryUnreadablePolicyKeepsRunOpen takes a run whose retention setting
// cannot be read from its report through its end to the repair of the setting.
func TestRecoveryUnreadablePolicyKeepsRunOpen(t *testing.T) {
	for _, file := range []string{"retention-days", "resume.json"} {
		t.Run(file, func(t *testing.T) {
			d, _, _ := recoveryDaemon(t)
			store := d.conversationStore()
			damaged := filepath.Join(store.Root(), "pred", file)
			requireScratchOK(t, os.MkdirAll(damaged, 0o700))
			d.sessionDetails.Set(&SessionDetail{SessionID: "pred"})
			c := codexConversationFixture(t)
			if resp, body := postJSON(t, newQuotaTestServer(t, d).URL+"/api/daemon/sessions/pred/conversation", c); resp.StatusCode != 200 {
				t.Errorf("report returned %d: %s", resp.StatusCode, body)
			}
			buf := recoveryLog(t)
			d.opts.conversationProcessGone = func(int) bool { return true }
			for i, end := range []func(){
				func() {
					d.finalizeConversation("pred", conversation.EndStatusEnded, "")
					d.sessionDetails.Delete("pred")
				},
				func() { d.sweepConversations(time.Now()) },
			} {
				end()
				if rec, ok, err := store.Get("pred"); err != nil || !ok || rec.Ended() {
					t.Fatalf("end %d: found %t, ended %t, %v, want an open run", i+1, ok, rec.Ended(), err)
				}
				if got := strings.Count(buf.String(), "its retention setting cannot be read"); got != i+1 {
					t.Errorf("end %d: %d log lines: %s", i+1, got, buf)
				}
				if !store.PendingScratch("pred", filepath.Dir(c.StatePath)) {
					t.Errorf("end %d: the only copy lost its protection", i+1)
				}
			}
			requireScratchOK(t, os.Remove(damaged))
			requireScratchOK(t, store.PutRetentionDays("pred", 2))
			d.sweepConversations(time.Now())
			rec, _, err := store.Get("pred")
			requireScratchOK(t, err)
			if !rec.Ended() || rec.RetainUntil == nil || rec.RetainUntil.Sub(*rec.EndedAt) != 48*time.Hour || !store.RetainedReadable("pred") {
				t.Errorf("after the repair: %+v", rec)
			}
		})
	}
}

func TestRecoveryRunPolicy(t *testing.T) {
	for _, size := range []int{1, 179, 180, 200} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			d, _, _ := recoveryDaemon(t)
			store := d.conversationStore()
			id := strings.Repeat("a", size)
			url := newQuotaTestServer(t, d).URL + "/api/daemon/sessions/" + id + "/conversation"
			d.opts.conversationProcessGone = func(pid int) bool { return pid == 42 }
			var first string
			for i, days := range []int{2, 30, 7} {
				requireScratchOK(t, d.recordHarnessStateRetention(SessionSpec{SessionID: id, HarnessStateRetentionDays: &days}))
				c := codexConversationFixture(t)
				c.RunPublishedAt = time.Now()
				c.HarnessPID = 42
				if i == 0 {
					first = c.StatePath
				}
				d.sessionDetails.Set(&SessionDetail{SessionID: id, RunPublishedAt: c.RunPublishedAt})
				resp, b := postJSON(t, url, c)
				if resp.StatusCode != 200 {
					t.Fatalf("capture %d: %s", resp.StatusCode, b)
				}
				d.sweepConversations(time.Now())
				open, err := store.Unended()
				requireScratchOK(t, err)
				if len(open) != i+1 || !store.PendingScratch(id, first) {
					t.Fatal("lost live run or scratch protection")
				}
			}
			d.sessionDetails.Delete(id)
			open, err := store.Unended()
			requireScratchOK(t, err)
			d.sweepConversations(time.Now())
			for _, run := range open {
				rec, ok, err := store.Get(run.SessionID)
				if err != nil || !ok || rec.EndedAt == nil || rec.RetainUntil == nil || !store.RetainedReadable(run.SessionID) {
					t.Fatal("missing copy")
				}
				if rec.OriginalSessionID != id || (rec.SessionID != id && len(rec.SessionID) != len(conversation.ArchiveKey("a", time.Time{}))) {
					t.Error("archive identity mismatch")
				}
				if rec.StatePath == first && rec.RetainUntil.Sub(*rec.EndedAt) != 48*time.Hour {
					t.Errorf("archive retention = %v, want 48h", rec.RetainUntil.Sub(*rec.EndedAt))
				}
			}
			if store.PendingScratch(id, first) {
				t.Error("still pending after copy")
			}
		})
	}
}

func TestRecoveryReportIdentity(t *testing.T) {
	d, _, _ := recoveryDaemon(t)
	store := d.conversationStore()
	url := newQuotaTestServer(t, d).URL + "/api/daemon/sessions/pred/conversation"
	now := time.Now()
	d.sessionDetails.Set(&SessionDetail{SessionID: "pred", RunPublishedAt: now})
	c := codexConversationFixture(t)
	original := c.StatePath
	link := filepath.Join(t.TempDir(), "parent")
	requireScratchOK(t, os.Symlink(filepath.Dir(original), link))
	c.StatePath = filepath.Join(link, filepath.Base(original))
	c.CredentialFiles = []string{filepath.Join(c.StatePath, "auth.json") + "/"}
	report := func(capture conversation.Capture, want int) {
		t.Helper()
		if resp, _ := postJSON(t, url, capture); resp.StatusCode != want {
			t.Fatalf("report returned %d, want %d", resp.StatusCode, want)
		}
	}
	report(c, 200)
	old, _, err := store.Get("pred")
	requireScratchOK(t, err)
	other := codexConversationFixture(t)

	c.RunPublishedAt = now
	requireScratchOK(t, os.Remove(link))
	report(c, 200)
	requireScratchOK(t, os.Symlink(filepath.Dir(other.StatePath), link))
	report(c, 200)
	if kept, _, err := store.Get("pred"); err != nil || kept.ResolvedStatePath != old.ResolvedStatePath {
		t.Errorf("home of the run = %q, %v, want %q", kept.ResolvedStatePath, err, old.ResolvedStatePath)
	}
	_, found, err := store.Finalize("pred", "", "", time.Now(), time.Hour)
	if err != nil || !found || !store.RetainedReadable("pred") {
		t.Fatal("lost first home after link moved")
	}
	if _, err := os.Stat(filepath.Join(original, "auth.json")); !os.IsNotExist(err) {
		t.Error("original login remains")
	}
	if _, err := os.Stat(other.CredentialFiles[0]); err != nil {
		t.Error("replacement login removed")
	}
}

func TestRecoveryPolicyRetry(t *testing.T) {
	for _, file := range []string{"retention-days", "resume.json"} {
		t.Run(file, func(t *testing.T) {
			d, _, _ := recoveryDaemon(t)
			store := d.conversationStore()
			url := newQuotaTestServer(t, d).URL + "/api/daemon/sessions/pred/conversation"
			c := codexConversationFixture(t)
			d.sessionDetails.Set(&SessionDetail{SessionID: "pred"})
			path := filepath.Join(store.Root(), "pred", file)
			requireScratchOK(t, os.MkdirAll(path, 0o700))
			home := adoptableCodexHome(t, "thread-1", "/w")
			d.opts.conversationAdoptRoots = []string{filepath.Dir(home)}
			for _, damage := range []string{"directory", "empty"} {
				if damage == "empty" {
					requireScratchOK(t, os.Remove(path))
					mustWrite(t, path, nil, 0o600)
				}
				if resp, _ := postJSON(t, url, c); resp.StatusCode != 200 {
					t.Errorf("%s policy report returned %d", damage, resp.StatusCode)
				}
				if rec, ok, err := store.Get("pred"); err != nil || !ok || rec.RunRetention != nil {
					t.Errorf("found %t, %v, period %v, want a record without a period", ok, err, rec.RunRetention)
				}
				if _, reason := d.inspectCodexAdopt("pred", "", AdoptCodexState{CodexHome: home, ConversationID: "thread-1"}, "explicit_adopt", time.Time{}, time.Now()); reason == nil || reason.Code != conversation.ReasonStateUnreadable {
					t.Errorf("unexpected adoption decision %v", reason)
				}
			}
			requireScratchOK(t, os.Remove(path))
			requireScratchOK(t, store.PutRetentionDays("pred", 2))
			if resp, _ := postJSON(t, url, c); resp.StatusCode != 200 {
				t.Fatal("retry failed")
			}
			d.finalizeConversation("pred", conversation.EndStatusEnded, "")
			rec, _, err := store.Get("pred")
			if err != nil || !rec.Ended() || rec.RetainUntil.Sub(*rec.EndedAt) != 48*time.Hour {
				t.Error("repaired retention ignored")
			}
		})
	}
}

func TestRecoveryAdmissionReplacement(t *testing.T) {
	d, _, _ := recoveryDaemon(t)
	store := d.conversationStore()
	_, err := store.Capture("pred", codexConversationFixture(t), time.Now())
	requireScratchOK(t, err)
	next := codexConversationFixture(t)
	next.HarnessPID = os.Getpid()
	d.opts.conversationProcessGone = func(pid int) bool {
		if pid != 424242 {
			return false
		}
		next.RunPublishedAt = time.Now()
		_, err := store.CaptureForRun("pred", next, time.Now(), next.RunPublishedAt)
		requireScratchOK(t, err)
		return true
	}
	spec, detail := resumeClaim("next", "native")
	_, err = d.admitResume(spec, detail)
	rec, _, readErr := store.Get("pred")
	if err == nil || readErr != nil || rec.StatePath != next.StatePath || rec.Ended() {
		t.Fatal("admission did not leave replacement open")
	}
	if _, err := os.Stat(next.CredentialFiles[0]); err != nil {
		t.Fatal("admission removed replacement login")
	}
}

func TestRecoveryLiveShim(t *testing.T) {
	d, _, _ := recoveryDaemon(t)
	reg, err := d.sessionShimRegistry()
	requireScratchOK(t, err)
	id := sessionshim.Identity{OrgID: d.sessionShimConfig().orgID(), SessionID: "pred"}
	rec := validShimDiscoveryRecord(reg.Dir(), id, 1, sessionshim.ProcessIdentity{PID: os.Getpid()}, "shim")
	rec.SocketPath = reg.SocketPath(id)
	requireScratchOK(t, reg.Put(rec))
	store := d.conversationStore()
	_, err = store.Capture("pred", codexConversationFixture(t), time.Now())
	requireScratchOK(t, err)
	d.opts.conversationProcessGone = func(pid int) bool { return pid == 424242 }
	d.sweepConversations(time.Now())
	if r, ok, err := store.Get("pred"); err != nil || !ok || r.Ended() {
		t.Fatal("closed run under live shim")
	}
	requireScratchOK(t, reg.RemoveIncarnation(id, "shim", 1))
	d.sweepConversations(time.Now())
	if !store.RetainedReadable("pred") {
		t.Fatal("did not recover after shim exit")
	}
}

func TestRecoveryTerminalHome(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprint(legacy), func(t *testing.T) {
			d, _, _ := recoveryDaemon(t)
			reg, err := d.sessionShimRegistry()
			requireScratchOK(t, err)
			id := sessionshim.Identity{OrgID: d.sessionShimConfig().orgID(), SessionID: "pred"}
			rec := validShimDiscoveryRecord(reg.Dir(), id, 1, sessionshim.ProcessIdentity{PID: os.Getpid()}, "shim")
			rec.SocketPath = reg.SocketPath(id)
			home := adoptableCodexHome(t, "thread-1", "/w")
			d.opts.conversationAdoptRoots = []string{filepath.Dir(home)}
			alias := filepath.Join(t.TempDir(), "alias")
			requireScratchOK(t, os.Symlink(home, alias))
			rec.ResumeKey = &sessionshim.ResumeKey{CodexHome: alias, ThreadID: "thread-1"}
			if legacy {
				raw, err := json.Marshal(rec)
				requireScratchOK(t, err)
				mustWrite(t, filepath.Join(reg.Dir(), id.RecordName()), raw, 0o600)
				rec.ResumeKey = nil
			}
			key, err := reg.PutRetainingResumeKey(rec)
			requireScratchOK(t, err)
			resolvedHome, err := filepath.EvalSymlinks(home)
			requireScratchOK(t, err)
			if key == nil || key.CodexHome != resolvedHome {
				t.Error("caller cached link")
			}
			requireScratchOK(t, os.Remove(alias))
			if legacy {
				requireScratchOK(t, os.Symlink(t.TempDir(), alias))
				key = &sessionshim.ResumeKey{CodexHome: alias, ThreadID: "thread-1"}
			}
			requireScratchOK(t, reg.PutTombstone(sessionshim.Tombstone{
				SchemaVersion: sessionshim.RecordSchemaVersion, OrgID: id.OrgID, SessionID: id.SessionID,
				ShimID: "shim", ProcessEpoch: 1, ObservedAtUnixNano: time.Now().UnixNano(),
				GroupReaped: true, ResumeKey: key,
			}))
			resp, status := d.ResumeSession("pred", ResumeRequest{Mode: "auto", DryRun: true})
			if status != 200 || resp.ConversationID != "thread-1" {
				t.Error("terminal resume lost first home")
			}
		})
	}
}

func TestRecoveryMissingPublication(t *testing.T) {
	d, _, _ := recoveryDaemon(t)
	url := newQuotaTestServer(t, d).URL + "/api/daemon/sessions/pred/conversation"
	now := time.Now()
	d.sessionDetails.Set(&SessionDetail{SessionID: "pred", RunPublishedAt: now})
	c := codexConversationFixture(t)
	if resp, _ := postJSON(t, url, c); resp.StatusCode != 200 {
		t.Fatal("first report rejected")
	}
	other := codexConversationFixture(t)
	other.ConversationID = "other"
	if resp, _ := postJSON(t, url, other); resp.StatusCode != 400 {
		t.Error("accepted replacement without publication")
	}
	if rec, _, err := d.conversationStore().Get("pred"); err != nil || rec.StatePath != c.StatePath || !rec.RunPublishedAt.Equal(now) {
		t.Error("first publication lost")
	}
}

// TestRecoveryPlainEnd ends a session normally whose worker leaves out its
// publication time, its process number, or both.
func TestRecoveryPlainEnd(t *testing.T) {
	for _, mode := range []string{"no time", "no process", "neither"} {
		t.Run(mode, func(t *testing.T) {
			d, s, r := recoveryDaemon(t)
			dir := restartScratch(t)
			requireScratchOK(t, saveSessionTmpRecord(r, sessionTmpRecord{Version: 1, Entries: map[string]sessionTmpRecordEntry{"pred": {Path: dir}}}))
			started := time.Now()
			d.sessionDetails.Set(&SessionDetail{SessionID: "pred", RunPublishedAt: started})
			c := codexConversationFixture(t)
			if mode != "no time" {
				c.HarnessPID = 0
			}
			if mode == "no process" {
				c.RunPublishedAt = started
			}
			url := newQuotaTestServer(t, d).URL + "/api/daemon/sessions/pred/conversation"
			for range 2 {
				if resp, body := postJSON(t, url, c); resp.StatusCode != 200 {
					t.Fatalf("report returned %d: %s", resp.StatusCode, body)
				}
			}
			d.onSessionEndedConversation(SessionEvent{Kind: SessionEventEnded, Spec: seatTmpSpec("pred", dir)})
			d.sessionDetails.Delete("pred")
			s.CleanupSessionTmpDir("pred")
			d.sweepConversations(time.Now())
			if rec, _, err := d.conversationStore().Get("pred"); err != nil || !rec.Ended() || !d.conversationStore().RetainedReadable("pred") {
				t.Errorf("conversation not saved: %+v, %v", rec, err)
			}
			for _, path := range []string{dir, c.CredentialFiles[0]} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("%s stays: %v", filepath.Base(path), err)
				}
			}
		})
	}
}

// TestRecoveryUntimedRun starts a session again on the conversation and folder
// of an open record without a publication time. The new run has no process
// number, so only its own end may close it, under its own retention period.
func TestRecoveryUntimedRun(t *testing.T) {
	for _, timed := range []bool{true, false} {
		t.Run(fmt.Sprintf("timed=%t", timed), func(t *testing.T) {
			d, _, _ := recoveryDaemon(t)
			d.opts.conversationProcessGone = func(int) bool { return true }
			store := d.conversationStore()
			c := codexConversationFixture(t)
			month := 30 * 24 * time.Hour
			_, err := store.CaptureWithRetention("pred", c, time.Now().Add(-time.Hour), time.Time{}, &month)
			requireScratchOK(t, err)
			requireScratchOK(t, store.PutRetentionDays("pred", 7))
			started := time.Now()
			d.sessionDetails.Set(&SessionDetail{SessionID: "pred", RunPublishedAt: started})
			c.HarnessPID = 0
			if timed {
				c.RunPublishedAt = started
			}
			if resp, body := postJSON(t, newQuotaTestServer(t, d).URL+"/api/daemon/sessions/pred/conversation", c); resp.StatusCode != 200 {
				t.Fatalf("report returned %d: %s", resp.StatusCode, body)
			}
			d.sessionDetails.Delete("pred")
			d.sweepConversations(time.Now())
			rec, _, err := store.Get("pred")
			requireScratchOK(t, err)
			if _, err := os.Stat(c.CredentialFiles[0]); err != nil || rec.Ended() {
				t.Fatalf("the earlier process closed the new run: %+v, login %v", rec, err)
			}
			putScopedTombstone(t, d, "", "pred", true, time.Now(), nil)
			d.sweepConversations(time.Now())
			rec, _, err = store.Get("pred")
			requireScratchOK(t, err)
			if !rec.Ended() || !store.RetainedReadable("pred") || rec.RetainUntil.Sub(*rec.EndedAt) != 7*24*time.Hour {
				t.Errorf("own end: %+v", rec)
			}
		})
	}
}

// TestRecoveryMarkerOfOneRun leaves end markers of a session behind and asks
// which of its runs they close. No run has a process number.
func TestRecoveryMarkerOfOneRun(t *testing.T) {
	now := time.Now()
	captured, published := now.Add(-time.Hour), now.Add(-30*time.Minute)
	for _, tc := range []struct {
		name          string
		second        bool // the second run reported a conversation as well
		tombs         []sessionshim.Tombstone
		first, latest bool // closed
	}{
		{name: "names another conversation", tombs: []sessionshim.Tombstone{{ResumeKey: &sessionshim.ResumeKey{CodexHome: "/other", ThreadID: "thread-2"}}}},
		{name: "process started later", tombs: []sessionshim.Tombstone{{HarnessStartedAt: published.UnixNano()}}},
		{name: "process of the run", tombs: []sessionshim.Tombstone{{HarnessStartedAt: captured.Add(-time.Minute).UnixNano()}}, first: true},
		{name: "after the next publication", second: true, tombs: []sessionshim.Tombstone{{}}, latest: true},
		{name: "names the second conversation", second: true, tombs: []sessionshim.Tombstone{{ResumeKey: &sessionshim.ResumeKey{CodexHome: "/other", ThreadID: "thread-2"}}}, latest: true},
		{name: "one for each run", second: true, tombs: []sessionshim.Tombstone{{ObservedAtUnixNano: published.Add(-time.Minute).UnixNano()}, {}}, first: true, latest: true},
		{name: "two for one run", tombs: []sessionshim.Tombstone{{ObservedAtUnixNano: published.UnixNano()}, {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _, _ := recoveryDaemon(t)
			store := d.conversationStore()
			reg, err := d.sessionShimRegistry()
			requireScratchOK(t, err)
			report := func(thread string, at time.Time) conversation.Capture {
				c := codexConversationFixture(t)
				mustWrite(t, filepath.Join(c.StatePath, "sessions", "2026", "12", "17", "rollout-2026-12-17T00-00-00-"+thread+".jsonl"), []byte("turn\n"), 0o600)
				c.HarnessPID, c.ConversationID, c.RunPublishedAt = 0, thread, at
				_, err := store.CaptureForRun("pred", c, at, at)
				requireScratchOK(t, err)
				return c
			}
			first, name := report("thread-1", captured), "pred"
			var second conversation.Capture
			if tc.second {
				second, name = report("thread-2", published), conversation.ArchiveKey("pred", captured)
			}
			for i, tomb := range tc.tombs {
				tomb.SchemaVersion, tomb.OrgID, tomb.SessionID = sessionshim.RecordSchemaVersion, d.sessionShimConfig().orgID(), "pred"
				tomb.ShimID, tomb.ProcessEpoch, tomb.GroupReaped = fmt.Sprintf("shim-%d", i), 1, true
				if tomb.ObservedAtUnixNano == 0 {
					tomb.ObservedAtUnixNano = now.UnixNano()
				}
				requireScratchOK(t, reg.PutTombstone(tomb))
			}
			if !tc.second {
				if _, status := d.ResumeSession("pred", ResumeRequest{Mode: "native", DryRun: true, Credential: &first.Credential}); (status == 200) != tc.first {
					t.Errorf("resume preview returned %d", status)
				}
			}
			d.sweepConversations(now)
			check := func(name string, c conversation.Capture, closed bool) {
				t.Helper()
				rec, ok, err := store.Get(name)
				_, login := os.Stat(c.CredentialFiles[0])
				if err != nil || !ok || rec.Ended() != closed || os.IsNotExist(login) != closed || store.RetainedReadable(name) != closed {
					t.Errorf("%s: ended %t, login %v, %v, want closed = %t", rec.ConversationID, rec.Ended(), login, err, closed)
				}
			}
			check(name, first, tc.first)
			if tc.second {
				check("pred", second, tc.latest)
			}
		})
	}
}

// TestRecoveryPolicyOfOneRun launches a session again while a run of it is
// still open that has no retention period of its own.
func TestRecoveryPolicyOfOneRun(t *testing.T) {
	for _, mode := range []string{"reported", "not reported", "unreadable"} {
		t.Run(mode, func(t *testing.T) {
			d, _, _ := claimResumeDaemon(t, claimKeyCredential())
			d.opts.conversationProcessGone = func(int) bool { return true }
			store := d.conversationStore()
			captured := time.Now().Add(-time.Hour)
			_, err := store.Capture("open", codexConversationFixture(t), captured)
			requireScratchOK(t, err)
			requireScratchOK(t, store.PutRetentionDays("open", 30))
			if mode == "unreadable" {
				mustWrite(t, filepath.Join(store.Root(), "open", "retention-days"), nil, 0o600)
			}
			name, stop := "open", errors.New("worker stopped")
			d.spawner.opts.OnPreSpawn = func(SessionSpec, []string) ([]string, error) {
				if mode == "reported" {
					next := codexConversationFixture(t)
					next.RunPublishedAt = time.Now()
					period, err := d.conversationRetentionFor("open")
					requireScratchOK(t, err)
					_, err = store.CaptureWithRetention("open", next, time.Now(), next.RunPublishedAt, &period)
					requireScratchOK(t, err)
					name = conversation.ArchiveKey("open", captured)
				}
				return nil, stop
			}
			spec, detail := resumeClaim("open", "native")
			days := 1
			spec.Resume, spec.HarnessStateRetentionDays = nil, &days
			if _, err := d.AcceptWorkWithDetail(spec, detail); !errors.Is(err, stop) {
				t.Fatalf("launch: %v", err)
			}
			d.sessionDetails.Delete("open")
			d.sweepConversations(time.Now())
			rec, _, err := store.Get(name)
			requireScratchOK(t, err)
			if mode == "unreadable" {
				if rec.Ended() {
					t.Errorf("closed with the period of a later run: %v", rec.RetainUntil)
				}
				return
			}
			if !rec.Ended() || rec.RetainUntil.Sub(*rec.EndedAt) != 30*24*time.Hour || !store.RetainedReadable(name) {
				t.Errorf("earlier run: %+v", rec)
			}
			if mode == "reported" {
				if rec, _, err := store.Get("open"); err != nil || !rec.Ended() || rec.RetainUntil.Sub(*rec.EndedAt) != 24*time.Hour {
					t.Errorf("later run: %+v, %v", rec, err)
				}
			}
		})
	}
}

// TestRecoveryLostPolicy replaces a setting nobody could read. No later
// launch, pass or report may give the run the setting of another one.
func TestRecoveryLostPolicy(t *testing.T) {
	for _, mode := range []string{"launched twice", "launched during a pass", "reported again", "refused before"} {
		t.Run(mode, func(t *testing.T) {
			d, _, _ := claimResumeDaemon(t, claimKeyCredential())
			store := d.conversationStore()
			at := time.Now().Add(-time.Hour)
			c := codexConversationFixture(t)
			c.RunPublishedAt = at
			_, err := store.CaptureForRun("open", c, at, at)
			requireScratchOK(t, err)
			file := filepath.Join(store.Root(), "open", "retention-days")
			mustWrite(t, file, nil, 0o600)
			stop := errors.New("worker stopped")
			d.spawner.opts.OnPreSpawn = func(SessionSpec, []string) ([]string, error) { return nil, stop }
			launch := func() {
				spec, detail := resumeClaim("open", "native")
				days := 1
				spec.HarnessStateRetentionDays = &days
				if mode == "refused before" {
					spec.Resume.ConversationID = "no-such-thread"
				} else {
					spec.Resume = nil
				}
				if _, err := d.AcceptWorkWithDetail(spec, detail); err == nil || errors.Is(err, stop) == (mode == "refused before") {
					t.Fatalf("launch: %v", err)
				}
				d.sessionDetails.Delete("open")
			}
			during := mode == "launched during a pass"
			if !during {
				launch()
			}
			switch mode {
			case "launched twice":
				launch()
			case "reported again":
				period, err := d.conversationRetentionFor("open")
				requireScratchOK(t, err)
				_, err = store.CaptureWithRetention("open", c, time.Now(), at, &period)
				requireScratchOK(t, err)
			case "refused before":
				mustWrite(t, file, []byte("30"), 0o600)
			}
			d.opts.conversationProcessGone = func(int) bool {
				if during {
					during = false
					launch()
				}
				return true
			}
			d.sweepConversations(time.Now())
			rec, _, err := store.Get("open")
			requireScratchOK(t, err)
			if mode == "refused before" {
				if !rec.Ended() || rec.RetainUntil.Sub(*rec.EndedAt) != 30*24*time.Hour {
					t.Errorf("run did not keep its own setting: %+v", rec)
				}
			} else if rec.Ended() {
				t.Errorf("closed with the period of a later launch: %v", rec.RetainUntil)
			}
		})
	}
}

// TestRecoveryDamagedRecordWarnsOnce sweeps several open runs of the session
// whose live record is damaged.
func TestRecoveryDamagedRecordWarnsOnce(t *testing.T) {
	d, _, _ := recoveryDaemon(t)
	store := d.conversationStore()
	for i := range 3 {
		c := codexConversationFixture(t)
		c.RunPublishedAt = time.Now().Add(time.Duration(i-3) * time.Minute)
		_, err := store.CaptureForRun("pred", c, c.RunPublishedAt, c.RunPublishedAt)
		requireScratchOK(t, err)
	}
	reg, err := d.sessionShimRegistry()
	requireScratchOK(t, err)
	key := sessionshim.Identity{OrgID: d.sessionShimConfig().orgID(), SessionID: "pred"}
	mustWrite(t, filepath.Join(reg.Dir(), key.RecordName()), []byte("{"), 0o600)
	buf := recoveryLog(t)
	for pass := 1; pass <= 2; pass++ {
		d.sweepConversations(time.Now())
		if open, err := store.Unended(); err != nil || len(open) != 3 {
			t.Fatalf("%d open runs, %v, want 3", len(open), err)
		}
		if got := strings.Count(buf.String(), "its session record cannot be read"); got != pass {
			t.Errorf("pass %d: %d log lines: %s", pass, got, buf)
		}
	}
}
