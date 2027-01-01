package daemon

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/sessionshim"
)

func TestSweepBeforeReport(t *testing.T) {
	const id = "succ"
	for _, tc := range []struct {
		name                            string
		days                            int
		plain, detailed, refuse, follow bool
	}{
		{"reuse", 90, false, false, false, false},
		{"spawn reservation", 90, true, false, false, false},
		{"detailed duplicate", 90, true, true, false, false},
		{"refused", 90, false, false, true, true},
		{"keep nothing", -1, false, false, false, false},
		{"staged", -1, false, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			d, _, ended := claimResumeDaemon(t, claimKeyCredential())
			store := d.conversationStore()
			spec, detail := resumeClaim(id, "native")
			spec.HarnessStateRetentionDays = &tc.days
			if tc.follow {
				spec.Resume.RetentionDays = &tc.days
			} else {
				spec.Resume = nil
			}
			if tc.days > 0 {
				past := time.Now().Add(-2 * time.Hour)
				_, err := store.Capture(id, codexConversationFixture(t), past)
				requireScratchOK(t, err)
				_, _, err = store.Finalize(id, conversation.EndStatusEnded, "", past, time.Hour)
				requireScratchOK(t, err)
				_, _, err = store.ClaimSuccessor(id, "old")
				requireScratchOK(t, err)
				requireScratchOK(t, store.PutResumeOutcome(id, conversation.ResumeOutcome{PredecessorSessionID: "old"}))
				requireScratchOK(t, store.PutRetentionDays(id, 3))
			}
			refusal := errors.New("refused")
			d.spawner.opts.WorkerCommand = []string{"/bin/sleep", "60"}
			d.spawner.opts.OnPreSpawn = func(_ SessionSpec, env []string) ([]string, error) {
				if tc.plain {
					duplicate := spec
					days := 2
					duplicate.HarnessStateRetentionDays = &days
					var duplicateDetail *SessionDetail
					if tc.detailed {
						// The record expires while the duplicate asks for the host's login.
						d.opts.conversationHostCredential = func(harness string, env map[string]string) conversation.Credential {
							d.sweepConversations(time.Now())
							return testHostCredential(harness, env)
						}
						duplicate, duplicateDetail = resumeClaim(id, "native")
						duplicate.HarnessStateRetentionDays = &days
					}
					if _, err := d.AcceptWorkWithDetail(duplicate, duplicateDetail); err == nil {
						t.Fatal("accepted duplicate")
					}
					if got, _ := store.RetentionDaysOf(id); got != tc.days {
						t.Errorf("duplicate changed retention to %d", got)
					}
				}
				if tc.days > 0 {
					d.sweepConversations(time.Now())
				}
				if tc.refuse {
					return nil, refusal
				}
				return env, nil
			}
			var err error
			if tc.plain {
				_, err = d.AcceptWork(spec)
			} else {
				_, err = d.AcceptWorkWithDetail(spec, detail)
			}
			if tc.refuse {
				if !errors.Is(err, refusal) {
					t.Fatalf("expected spawn refusal, got %v", err)
				}
				if _, ok := store.RetentionDaysOf(id); ok {
					t.Error("refused retention remains")
				}
				if _, ok := store.ResumeOutcomeOf(id); ok {
					t.Error("refused outcome remains")
				}
				return
			}
			requireScratchOK(t, err)
			t.Cleanup(func() { requireScratchOK(t, d.spawner.ForceKillSession(id)); waitSessionEnd(t, ended) })
			if tc.days < 0 {
				d.sweepConversations(time.Now())
			}
			if _, ok, err := store.Get(id); err != nil || ok || store.RetainedReadable(id) {
				t.Error("expired conversation remains")
			}
			if _, ok := store.SuccessorOf(id); ok {
				t.Error("expired claim remains")
			}
			if _, ok, err := store.GetLaunchReceipt(id); err != nil || !ok {
				t.Error("lost receipt")
			}
			if tc.follow {
				if _, ok := store.ResumeOutcomeOf(id); !ok {
					t.Error("lost outcome")
				}
				if _, err := os.Stat(filepath.Join(store.Root(), id, "staged", "sessions")); err != nil {
					t.Error("lost staged copy")
				}
			}
			c := codexConversationFixture(t)
			if run, ok := d.SessionDetail(id); ok {
				c.RunPublishedAt = run.RunPublishedAt
			}
			url := newQuotaTestServer(t, d).URL + "/api/daemon/sessions/" + id + "/conversation"
			if resp, body := postJSON(t, url, c); resp.StatusCode != http.StatusOK {
				t.Fatalf("report: %d %s", resp.StatusCode, body)
			}
			rec, ok, err := store.Get(id)
			if err != nil || !ok || rec.RunRetention == nil {
				t.Fatal("missing run retention")
			}
			if want := time.Duration(max(tc.days, 0)) * 24 * time.Hour; *rec.RunRetention != want {
				t.Errorf("retention %v, want %v", *rec.RunRetention, want)
			}
		})
	}
}

// A second start of a session that already runs is refused before anything is
// written for it, whether or not the two bring a detail.
func TestDuplicateOfARunningSession(t *testing.T) {
	const id = "succ"
	kept, other := 30, -1
	for _, tc := range []struct {
		name                                  string
		detailed, duplicateDetailed, followUp bool
	}{
		{"plain then plain", false, false, false},
		{"plain then detailed", false, true, false},
		{"plain then detailed follow-up", false, true, true},
		{"detailed then plain", true, false, false},
		{"detailed then detailed follow-up", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			d, _, ended := claimResumeDaemon(t, claimKeyCredential())
			store := d.conversationStore()
			d.spawner.opts.WorkerCommand = []string{"/bin/sleep", "60"}
			start := func(days int, detailed, followUp bool) error {
				spec, detail := resumeClaim(id, "native")
				spec.HarnessStateRetentionDays = &days
				if !followUp {
					spec.Resume = nil
				}
				if !detailed {
					detail = nil
				}
				_, err := d.AcceptWorkWithDetail(spec, detail)
				return err
			}
			requireScratchOK(t, start(kept, tc.detailed, false))
			t.Cleanup(func() { requireScratchOK(t, d.spawner.ForceKillSession(id)); waitSessionEnd(t, ended) })

			if err := start(other, tc.duplicateDetailed, tc.followUp); err == nil {
				t.Fatal("accepted a duplicate")
			}

			if got, ok := store.RetentionDaysOf(id); !ok || got != kept {
				t.Errorf("duplicate changed retention to %d (set %v), want %d", got, ok, kept)
			}
			if receipt, ok, err := store.GetLaunchReceipt(id); err != nil || !ok || receipt.RetentionDays == nil || *receipt.RetentionDays != kept {
				t.Errorf("duplicate changed the launch receipt: %+v, found %v, err %v", receipt, ok, err)
			}
			if _, ok := store.ResumeOutcomeOf(id); ok {
				t.Error("duplicate left a resume outcome")
			}
			if _, ok := d.SessionDetail(id); ok != tc.detailed {
				t.Errorf("detail held %v, want %v", ok, tc.detailed)
			}
		})
	}
}

// The admission lasts until the launch receipt is written. A worker that ends
// at once must not let a second start in that the first receipt then overwrites.
func TestAdmissionCoversTheLaunchReceipt(t *testing.T) {
	const id = "succ"
	t.Setenv("TMPDIR", t.TempDir())
	d, _, ended := claimResumeDaemon(t, claimKeyCredential())
	d.opts.SpawnerOptions.OnPreSpawn = nil
	spec, _ := resumeClaim(id, "native")
	spec.Resume = nil
	days, other := 30, 2
	spec.HarnessStateRetentionDays = &days
	asked := 0
	// Without a detail or a hook the host's login is read for the receipt only.
	d.opts.conversationHostCredential = func(harness string, env map[string]string) conversation.Credential {
		if asked++; asked == 1 {
			waitSessionEnd(t, ended)
			waitForActiveCount(t, d.spawner, 0)
			second := spec
			second.HarnessStateRetentionDays = &other
			if _, err := d.AcceptWork(second); err == nil {
				t.Error("accepted a second start before the first receipt was written")
			}
		}
		return testHostCredential(harness, env)
	}
	_, err := d.AcceptWork(spec)
	requireScratchOK(t, err)
	if asked == 0 {
		t.Fatal("the receipt did not read the host's login")
	}
	receipt, ok, err := d.conversationStore().GetLaunchReceipt(id)
	if err != nil || !ok || receipt.RetentionDays == nil || *receipt.RetentionDays != days {
		t.Errorf("receipt %+v, found %v, err %v", receipt, ok, err)
	}
}

func TestSweepLaunchEvidence(t *testing.T) {
	for _, mode := range []string{"admitting", "reserved", "spawning", "unknown", "live", "damaged", "replacement"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			d, _, _ := claimResumeDaemon(t, claimKeyCredential())
			store := d.conversationStore()
			id := sessionshim.Identity{OrgID: "org", SessionID: "succ"}
			days := -1
			if mode == "replacement" {
				d.spawner.opts.OnPreSpawn = func(spec SessionSpec, _ []string) ([]string, error) {
					if _, ok := d.sessionDetails.Reserve(spec.SessionID, "", ""); !ok {
						t.Fatal("reserve")
					}
					requireScratchOK(t, store.PutRetentionDays(spec.SessionID, days))
					return nil, errors.New("refused")
				}
				spec, _ := resumeClaim(id.SessionID, "native")
				spec.Resume = nil
				if _, err := d.AcceptWork(spec); err == nil {
					t.Fatal("accepted duplicate")
				}
			} else {
				reg, err := d.sessionShimRegistry()
				requireScratchOK(t, err)
				requireScratchOK(t, store.PutRetentionDays(id.SessionID, days))
				requireScratchOK(t, store.WriteLaunchReceipt(conversation.LaunchReceipt{Version: conversation.LaunchReceiptVersion, SessionID: id.SessionID, OrganizationID: id.OrgID, Harness: conversation.HarnessCodex, LaunchedAt: time.Now(), RetentionDays: &days}))
				switch mode {
				case "admitting":
					d.admitting.Store(id.SessionID, struct{}{})
					d.sweepConversations(time.Now())
					d.admitting.Delete(id.SessionID)
				case "reserved":
					lease, ok := d.sessionDetails.Reserve(id.SessionID, "", "")
					if !ok {
						t.Fatal("reserve")
					}
					d.sweepConversations(time.Now())
					d.sessionDetails.DeleteIfOwner(lease)
				case "spawning":
					// Straight to the spawner: no admission and no detail.
					d.spawner.opts.OnPreSpawn = func(SessionSpec, []string) ([]string, error) {
						d.sweepConversations(time.Now())
						return nil, errors.New("refused")
					}
					spec, _ := resumeClaim(id.SessionID, "native")
					if _, err := d.spawner.AcceptWork(spec); err == nil {
						t.Fatal("spawned")
					}
				case "unknown":
					requireScratchOK(t, widenRecoveryDir(reg.Dir()))
					d.sweepConversations(time.Now())
					requireScratchOK(t, os.Chmod(reg.Dir(), sessionshim.RegistryDirMode))
				case "live":
					d.opts.conversationProcessGone = func(pid int) bool { return pid != os.Getpid() }
					rec := validShimDiscoveryRecord(reg.Dir(), id, 1, sessionshim.ProcessIdentity{PID: os.Getpid()}, "shim")
					rec.SocketPath = reg.SocketPath(id)
					requireScratchOK(t, reg.Put(rec))
					d.sweepConversations(time.Now())
					requireScratchOK(t, reg.RemoveIncarnation(id, "shim", 1))
				case "damaged":
					path := filepath.Join(reg.Dir(), id.RecordName())
					mustWrite(t, path, []byte("{"), 0o600)
					d.sweepConversations(time.Now())
					other := sessionshim.Identity{OrgID: "other", SessionID: id.SessionID}
					requireScratchOK(t, os.Rename(path, filepath.Join(reg.Dir(), other.RecordName())))
				}
				if _, ok, err := store.GetLaunchReceipt(id.SessionID); err != nil || !ok {
					t.Error("lost live receipt")
				}
			}
			if got, ok := store.RetentionDaysOf(id.SessionID); !ok || got != days {
				t.Error("lost launch setting")
			}
			if mode != "replacement" {
				d.sweepConversations(time.Now())
				if _, err := os.Stat(filepath.Join(store.Root(), id.SessionID)); !os.IsNotExist(err) {
					t.Error("expired receipt remains")
				}
			}
		})
	}
}

// The record of an ended run and the launch that reuses its id can belong to
// different organizations. The launch keeps its files, the record expires.
func TestSweepRecordOfAnotherOrganization(t *testing.T) {
	for _, mode := range []string{"damaged registry", "damaged receipt", "gone"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			d, _, _ := claimResumeDaemon(t, claimKeyCredential())
			store := d.conversationStore()
			id := sessionshim.Identity{OrgID: "org", SessionID: "succ"}
			ended := time.Now().Add(-2 * time.Hour)
			_, err := store.Capture(id.SessionID, codexConversationFixture(t), ended)
			requireScratchOK(t, err)
			_, _, err = store.Finalize(id.SessionID, conversation.EndStatusEnded, "", ended, time.Hour)
			requireScratchOK(t, err)
			days := -1
			requireScratchOK(t, store.PutRetentionDays(id.SessionID, days))
			requireScratchOK(t, store.WriteLaunchReceipt(conversation.LaunchReceipt{Version: conversation.LaunchReceiptVersion, SessionID: id.SessionID, OrganizationID: id.OrgID, Harness: conversation.HarnessCodex, LaunchedAt: time.Now(), RetentionDays: &days}))
			reg, err := d.sessionShimRegistry()
			requireScratchOK(t, err)
			dir := filepath.Join(store.Root(), id.SessionID)
			switch mode {
			case "damaged registry":
				mustWrite(t, filepath.Join(reg.Dir(), id.RecordName()), []byte("{"), 0o600)
			case "damaged receipt":
				mustWrite(t, filepath.Join(dir, "launch-receipt.json"), []byte("{"), 0o600)
			}

			d.sweepConversations(time.Now())

			if _, found, err := store.Get(id.SessionID); err != nil || found {
				t.Errorf("expired record: found %v, err %v", found, err)
			}
			got, kept := store.RetentionDaysOf(id.SessionID)
			if mode == "gone" {
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Error("files of a launch that is gone remain")
				}
			} else if !kept || got != days {
				t.Error("lost launch setting")
			}
			if _, ok, _ := store.GetLaunchReceipt(id.SessionID); mode == "damaged registry" && !ok {
				t.Error("lost live receipt")
			}
		})
	}
}

// A failed follow-up leads on to its predecessor only as long as its own
// record is kept. A pass that removes just the record must not change that.
func TestSweepFailedOutcome(t *testing.T) {
	for _, mode := range []string{"ended", "unknown", "ending", "reserved", "unreadable"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "unreadable" && os.Geteuid() == 0 {
				t.Skip("root reads every file")
			}
			t.Setenv("TMPDIR", t.TempDir())
			d, _, ended := claimResumeDaemon(t, claimKeyCredential())
			later := func() time.Time { return time.Now().Add(time.Second) }
			d.spawner.opts.WorkerCommand = []string{"/bin/sleep", "60"}
			d.spawner.beforeSessionCleanup = func(ev SessionEvent) {
				d.onSessionEndedConversation(ev)
				if mode == "ending" {
					d.sweepConversations(later())
				}
			}
			spec, detail := resumeClaim("mid", "native")
			days := -1
			spec.Resume.RetentionDays = &days
			_, err := d.AcceptWorkWithDetail(spec, detail)
			requireScratchOK(t, err)
			c := codexConversationFixture(t)
			c.HarnessPID = 0
			run, _ := d.SessionDetail("mid")
			c.RunPublishedAt = run.RunPublishedAt
			url := newQuotaTestServer(t, d).URL + "/api/daemon/sessions/mid/conversation"
			if resp, body := postJSON(t, url, c); resp.StatusCode != http.StatusOK {
				t.Fatalf("report: %d %s", resp.StatusCode, body)
			}
			requireScratchOK(t, d.spawner.ForceKillSession("mid"))
			waitSessionEnd(t, ended)
			waitForActiveCount(t, d.spawner, 0)
			switch mode {
			case "ended":
				d.sweepConversations(later())
			case "unknown":
				reg, err := d.sessionShimRegistry()
				requireScratchOK(t, err)
				requireScratchOK(t, widenRecoveryDir(reg.Dir()))
				d.sweepConversations(later())
				requireScratchOK(t, os.Chmod(reg.Dir(), sessionshim.RegistryDirMode))
			case "reserved", "unreadable":
				lease, _ := d.sessionDetails.Reserve("mid", "", "")
				outcome := filepath.Join(d.conversationStore().Root(), "mid", "resume.json")
				if mode == "unreadable" {
					requireScratchOK(t, os.Chmod(outcome, 0))
				}
				d.sweepConversations(later())
				if mode == "unreadable" {
					requireScratchOK(t, os.Chmod(outcome, 0o600))
				}
				d.sessionDetails.DeleteIfOwner(lease)
			}
			spec, detail = resumeClaim("next", "native")
			spec.Resume.PredecessorSessionID = "mid"
			if _, err = d.AcceptWorkWithDetail(spec, detail); err == nil {
				got, _ := d.SessionDetail("next")
				t.Errorf("follow-up of the expired session continued %q", got.NativeResume.PredecessorSessionID)
				requireScratchOK(t, d.spawner.ForceKillSession("next"))
				waitSessionEnd(t, ended)
			}
		})
	}
}

// A quarantined session whose shim left its tombstone has ended, although
// nobody has read the occupancy since. Its id is free for the next start.
func TestStartAfterQuarantinedSessionEnded(t *testing.T) {
	for name, detail := range map[string]*SessionDetail{"plain": nil, "detailed": {SessionID: "sess"}} {
		t.Run(name, func(t *testing.T) {
			f, ended := quarantineFixture(t, "/bin/sh", "-c", "exit 0")
			d := f.daemon
			quarantineEnded(t, f, "sess")
			_, err := d.AcceptWorkWithDetail(SessionSpec{SessionID: "sess", Repository: "github.com/a/b", Harness: "codex"}, detail)
			requireScratchOK(t, err)
			waitSessionEnd(t, ended)
			d.shims.wg.Wait()
		})
	}
}

func quarantineFixture(t *testing.T, worker ...string) (*absentProducerFixture, <-chan struct{}) {
	t.Helper()
	f := newAbsentProducerFixture(t)
	d := f.daemon
	d.opts.ConversationDir = t.TempDir()
	d.opts.conversationHostCredential = testHostCredential
	opts := SpawnerOptions{
		Projects:              []ProjectConfig{{ID: "x", Repository: "github.com/a/b"}},
		MaxConcurrentSessions: 2, WorkerCommand: worker,
		StdoutPrefixWriter: discardPrefixWriter{}, StderrPrefixWriter: discardPrefixWriter{},
	}
	d.wireShimAdmission(&opts)
	d.spawner = NewWorkerSpawner(opts)
	d.setState(StateRunning)
	return f, sessionEnds(d.spawner)
}

// quarantineEnded adds a quarantined session that has ended.
func quarantineEnded(t *testing.T, f *absentProducerFixture, id string) {
	t.Helper()
	requireScratchOK(t, f.registry.PutTombstone(sessionshim.Tombstone{
		SchemaVersion: sessionshim.RecordSchemaVersion, OrgID: "org", SessionID: id,
		ShimID: "shim", ProcessEpoch: 7, HarnessPID: os.Getpid(), HarnessStartedAt: 1,
		GroupReaped: true, ObservedAtUnixNano: time.Now().UnixNano(),
	}))
	f.quarantine(sessionshim.Identity{OrgID: "org", SessionID: id}, "shim", 7)
}

// The earlier run of an id ends while another session is released. The start
// that follows must not take it for running and drop its resume.
func TestResumeWhenEarlierRunEndsDuringRelease(t *testing.T) {
	f, ended := quarantineFixture(t, "/bin/sleep", "60")
	d := f.daemon
	stop := func() {
		_ = d.spawner.ForceKillSession("succ")
		waitSessionEnd(t, ended)
		waitForActiveCount(t, d.spawner, 0)
	}
	c := codexConversationFixture(t)
	c.Credential = claimKeyCredential()
	store := d.conversationStore()
	_, err := store.Capture("pred", c, time.Now())
	requireScratchOK(t, err)
	_, _, err = store.Finalize("pred", conversation.EndStatusEnded, "", time.Now(), time.Hour)
	requireScratchOK(t, err)
	spec, detail := resumeClaim("succ", "native")
	first := spec
	first.Resume = nil
	_, err = d.AcceptWork(first)
	requireScratchOK(t, err)
	d.opts.SessionShim.OnTerminalEvidence = func(context.Context, SessionShimTerminalEvidence) error {
		stop()
		return nil
	}
	quarantineEnded(t, f, "other")

	_, err = d.AcceptWorkWithDetail(spec, detail)
	requireScratchOK(t, err)
	defer stop()
	if _, ok := store.ResumeOutcomeOf("succ"); !ok {
		t.Error("started without its resume")
	}
	d.shims.wg.Wait()
}
