package daemon

import (
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/sessionshim"
)

// TestSessionEndedByItsShimCanBeResumed ends a session the way a daemon that
// lost its connection sees it: no exit is observed, the shim ends the harness at
// its orphan deadline and leaves a tombstone. The session must then be over for
// this daemon too, and a new session must be able to resume it. The capture names
// no harness process, so the tombstone is the only proof there is.
func TestSessionEndedByItsShimCanBeResumed(t *testing.T) {
	f := newShimSpawnFixture(t, func(cfg *SessionShimConfig) {
		cfg.Readoption.Disabled = true
	})
	f.stopShimTime()
	d := f.daemon
	d.opts.ConversationDir = t.TempDir()
	d.spawner.opts.ShimOwns = d.shimOwnsSession
	spec := f.interactiveSpec("sess-orphaned")
	d.sessionDetails.Set(&SessionDetail{SessionID: spec.SessionID, OrganizationID: f.orgID, AuthToken: "runtime-token"})
	if _, err := d.spawner.AcceptWork(spec); err != nil {
		t.Fatalf("AcceptWork: %v", err)
	}
	capture := codexConversationFixture(t)
	capture.AdapterVersion = "codex/interactive/tool-lifecycle-v2"
	capture.HarnessPID = 0
	if _, err := d.conversationStore().Capture(spec.SessionID, capture, time.Now()); err != nil {
		t.Fatal(err)
	}
	resume := func() (*ResumeResponse, int) {
		login := capture.Credential
		return d.ResumeSession(spec.SessionID, ResumeRequest{Mode: "native", DryRun: true, Credential: &login})
	}
	entry, err := d.adoptedShimEntry(f.orgID, spec.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	_ = entry.controller.Close()
	waitFor(t, testlimit.Hang, "quarantine after the lost connection", func() bool {
		return len(d.AdoptedSessionShims()) == 0 && len(d.QuarantinedSessions()) == 1
	})
	if resp, status := resume(); status != http.StatusConflict || !hasReason(resp.Reasons, conversation.ReasonPredecessorRunning) {
		t.Errorf("while the harness still runs: status %d, reasons %+v, want %s", status, resp.Reasons, conversation.ReasonPredecessorRunning)
	}

	registry, err := d.sessionShimRegistry()
	if err != nil {
		t.Fatal(err)
	}
	f.outliveOrphanDeadline(t, registry, f.identity(spec.SessionID))
	waitFor(t, time.Minute, "the orphan deadline to end the session", func() bool {
		return d.SessionShimOccupancy() == 0
	})
	var (
		resp   *ResumeResponse
		status int
	)
	for deadline := time.Now().Add(testlimit.Hang); ; time.Sleep(20 * time.Millisecond) {
		if resp, status = resume(); status == http.StatusOK || time.Now().After(deadline) {
			break
		}
	}
	if status != http.StatusOK || resp.Mode != conversation.ModeNative {
		t.Fatalf("resume of the ended session: status %d, mode %q, reasons %+v", status, resp.Mode, resp.Reasons)
	}
	if _, held := d.SessionDetail(spec.SessionID); held {
		t.Error("the daemon still holds the ended session's detail and its credential")
	}
	if _, held := d.sessionReadToken(spec.SessionID); held {
		t.Error("the ended session's read credential is still valid")
	}
	rec, _, err := d.conversationStore().Get(spec.SessionID)
	if err != nil || !rec.Ended() || rec.EndReason != provenGoneEndReasons[EvidenceShimReaped] {
		t.Errorf("conversation record = %+v, %v, want one that ended because the shim reaped the harness", rec, err)
	}
}

// TestEndOfAQuarantinedSessionTouchesOnlyThatSession covers what may still be
// there when the end of a quarantined lineage is proven.
func TestEndOfAQuarantinedSessionTouchesOnlyThatSession(t *testing.T) {
	t.Parallel()
	key := shimIncarnation{identity: sessionshim.Identity{OrgID: "org", SessionID: "sess"}, shimID: "shim", processEpoch: 1}
	for _, tc := range []struct {
		name string
		// before changes the daemon after the quarantine and before the end.
		before     func(d *Daemon)
		wantDetail bool
		wantEnded  bool
	}{
		{name: "reaped by its shim", wantEnded: true},
		{name: "a later session has the id", wantDetail: true, before: func(d *Daemon) {
			d.sessionDetails.Delete("sess")
			d.sessionDetails.Set(&SessionDetail{SessionID: "sess"})
		}},
		{name: "the session is adopted again", wantDetail: true, before: func(d *Daemon) {
			d.shims.adopted = map[sessionshim.Identity]adoptedShim{key.identity: {}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := newConversationDaemon(t)
			d.sessionDetails.Set(&SessionDetail{SessionID: "sess"})
			if _, err := d.conversationStore().Capture("sess", codexConversationFixture(t), time.Now()); err != nil {
				t.Fatal(err)
			}
			d.shims.mu.Lock()
			d.noteQuarantinedDetailLocked(key)
			d.shims.mu.Unlock()
			if tc.before != nil {
				tc.before(d)
			}
			d.endQuarantinedSession(key, time.Now())
			d.shims.wg.Wait()
			if _, held := d.SessionDetail("sess"); held != tc.wantDetail {
				t.Errorf("detail held = %v, want %v", held, tc.wantDetail)
			}
			rec, _, err := d.conversationStore().Get("sess")
			if err != nil || rec.Ended() != tc.wantEnded {
				t.Errorf("conversation ended = %v, %v, want %v", rec.Ended(), err, tc.wantEnded)
			}
		})
	}
}

// TestVanishedShimKeepsItsSessionsDetail pins which report ends a session. A
// tombstone proves that the harness is gone. An absent attestation proves only
// that the shim is: its harness may still work on the conversation, and the
// detail is what refuses a second one.
func TestVanishedShimKeepsItsSessionsDetail(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		tombstone  bool
		wantStatus int
	}{
		{"shim vanished, harness unknown", false, http.StatusConflict},
		{"reaped by its shim", true, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newAbsentProducerFixture(t)
			d := f.daemon
			d.opts.ConversationDir = t.TempDir()
			id := sessionshim.Identity{OrgID: "org", SessionID: "sess"}
			key := shimIncarnation{identity: id, shimID: "shim", processEpoch: 7}
			d.sessionDetails.Set(&SessionDetail{SessionID: id.SessionID, OrganizationID: id.OrgID})
			capture := codexConversationFixture(t)
			capture.AdapterVersion = "codex/interactive/tool-lifecycle-v2"
			if _, err := d.conversationStore().Capture(id.SessionID, capture, time.Now()); err != nil {
				t.Fatal(err)
			}
			if tc.tombstone {
				if err := f.registry.PutTombstone(sessionshim.Tombstone{
					SchemaVersion: sessionshim.RecordSchemaVersion, OrgID: id.OrgID, SessionID: id.SessionID,
					ShimID: key.shimID, ProcessEpoch: key.processEpoch, HarnessPID: os.Getpid(), HarnessStartedAt: 1,
					GroupReaped: true, ObservedAtUnixNano: time.Now().UnixNano(),
				}); err != nil {
					t.Fatal(err)
				}
			}
			f.putRecord(id, key.shimID, key.processEpoch, deadProcess(), f.deadSocketPath())
			f.quarantine(id, key.shimID, key.processEpoch)
			d.shims.mu.Lock()
			d.noteQuarantinedDetailLocked(key)
			d.shims.mu.Unlock()

			d.reconcileQuarantinedTombstones()
			d.shims.wg.Wait()

			if reports := f.reported(); len(reports) != 1 || (reports[0].Absent != nil) == tc.tombstone || len(d.QuarantinedSessions()) != 0 {
				t.Fatalf("reports = %+v, %d still quarantined; the end was not handed over", reports, len(d.QuarantinedSessions()))
			}
			if _, held := d.SessionDetail(id.SessionID); held == tc.tombstone {
				t.Errorf("detail held = %v", held)
			}
			login := capture.Credential
			if resp, status := d.ResumeSession(id.SessionID, ResumeRequest{Mode: "native", DryRun: true, Credential: &login}); status != tc.wantStatus {
				t.Errorf("resume: status %d, reasons %+v, want %d", status, resp.Reasons, tc.wantStatus)
			}
			d.shims.mu.RLock()
			defer d.shims.mu.RUnlock()
			if len(d.shims.quarantinedDetails) != 0 {
				t.Error("the note about the detail outlives the lineage")
			}
		})
	}
}
