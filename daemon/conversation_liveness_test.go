package daemon

import (
	"net/http"
	"os/exec"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/sessionshim"
)

// exitedProcessIdentity starts a short-lived child, pins its process
// identity while it runs, and returns that identity once it has exited.
func exitedProcessIdentity(t *testing.T) sessionshim.ProcessIdentity {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "read _") //nolint:gosec // fixed test command.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	id, err := sessionshim.ProcessIdentityFor(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	_ = stdin.Close()
	_ = cmd.Wait()
	return id
}

// TestRestartKilledInteractiveSessionIsProvenDead pins liveness for the
// case native resume exists for: an interactive session a daemon restart
// killed, so it never recorded an end. The host proves it dead from the
// harness process the capture pinned (gone, or its pid now another
// process) or from the session shim's tombstone that reaped it, and then
// resumes it; without either it stays unproven and refuses in every mode.
// The real process probe runs here (no liveness seam).
func TestRestartKilledInteractiveSessionIsProvenDead(t *testing.T) {
	t.Parallel()
	self, err := sessionshim.Self()
	if err != nil {
		t.Fatal(err)
	}
	exited := exitedProcessIdentity(t)
	pinned := func(id sessionshim.ProcessIdentity) func(*conversation.Capture) {
		return func(c *conversation.Capture) {
			c.HarnessPID, c.HarnessStartedAt, c.HarnessStartTicks, c.HarnessBootID = id.PID, id.StartedAt, id.StartTicks, id.BootID
		}
	}
	reused := self
	reused.StartedAt--
	reused.StartTicks-- // a pid now naming ANOTHER process incarnation
	if reused.StartTicks < 0 {
		reused.StartTicks = 0
	}
	tombstone := func(reaped bool) func(*testing.T, *Daemon) {
		return func(t *testing.T, d *Daemon) {
			registry, err := d.sessionShimRegistry()
			if err != nil {
				t.Fatal(err)
			}
			if err := registry.PutTombstone(sessionshim.Tombstone{
				SchemaVersion: sessionshim.RecordSchemaVersion,
				OrgID:         d.sessionShimConfig().orgID(), SessionID: "pred",
				ShimID: "shim-pred", ProcessEpoch: 1, ObservedAtUnixNano: time.Now().UnixNano(),
				HarnessPID: exited.PID, HarnessStartedAt: exited.StartedAt, GroupReaped: reaped,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	tests := []struct {
		name     string
		capture  func(*conversation.Capture)
		shim     func(*testing.T, *Daemon)
		mode     string
		wantCode int
		wantMode conversation.Mode
		wantWhy  string
	}{
		{name: "no process and no tombstone stays unproven", mode: "lossy", wantCode: http.StatusConflict, wantWhy: conversation.ReasonPredecessorLivenessUnproven},
		{name: "the shim's reaped tombstone proves it dead", shim: tombstone(true), mode: "native", wantCode: http.StatusOK, wantMode: conversation.ModeNative},
		{name: "a tombstone that did not prove the reap stays unproven", shim: tombstone(false), mode: "auto", wantCode: http.StatusConflict, wantWhy: conversation.ReasonPredecessorLivenessUnproven},
		{name: "an exited harness process proves it dead", capture: pinned(exited), mode: "native", wantCode: http.StatusOK, wantMode: conversation.ModeNative},
		{name: "a pid that names another process proves it dead", capture: pinned(reused), mode: "native", wantCode: http.StatusOK, wantMode: conversation.ModeNative},
		{name: "a live harness process stays unproven", capture: pinned(self), mode: "lossy", wantCode: http.StatusConflict, wantWhy: conversation.ReasonPredecessorLivenessUnproven},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := newConversationDaemon(t)
			c := codexConversationFixture(t)
			c.AdapterVersion = "codex/interactive/tool-lifecycle-v2"
			c.HarnessPID = 0 // an interactive capture before this fix: no process
			if tc.capture != nil {
				tc.capture(&c)
			}
			if _, err := d.conversationStore().Capture("pred", c, time.Now()); err != nil {
				t.Fatal(err)
			}
			if tc.shim != nil {
				tc.shim(t, d)
			}
			login := c.Credential
			resp, status := d.ResumeSession("pred", ResumeRequest{Mode: tc.mode, DryRun: true, Credential: &login})
			if status != tc.wantCode || resp.Mode != tc.wantMode {
				t.Fatalf("status=%d mode=%q reasons=%+v; want %d %q", status, resp.Mode, resp.Reasons, tc.wantCode, tc.wantMode)
			}
			if tc.wantWhy != "" && !hasReason(resp.Reasons, tc.wantWhy) {
				t.Errorf("reasons = %+v, want %s", resp.Reasons, tc.wantWhy)
			}
			if tc.wantWhy == "" {
				rec, _, _ := d.conversationStore().Get("pred")
				if rec.Ended() {
					t.Errorf("dry-run preflight mutated proven-dead record: %+v", rec)
				}
				d.opts.conversationHostCredential = func(string, map[string]string) conversation.Credential { return login }
				detail := &SessionDetail{SessionID: "succ", Mode: "interactive"}
				if _, err := d.admitResume(SessionSpec{
					SessionID: "succ",
					Harness:   conversation.HarnessCodex,
					Resume:    &ResumeDirective{PredecessorSessionID: "pred", Mode: tc.mode},
				}, detail); err != nil {
					t.Fatalf("admitResume: %v", err)
				}
				rec, _, _ = d.conversationStore().Get("pred")
				if rec.EndStatus != conversation.EndStatusFailed {
					t.Errorf("proven-dead record after claim = %+v, want closed as failed", rec)
				}
			}
		})
	}
}

// TestPreflightStatesPredecessorLiveness pins the preflight's positive
// liveness statement: only evidence this host holds makes a predecessor
// "ended" (a recorded end, the harness process gone or its pid reused, or a
// reaped shim tombstone). A session this host never saw, an unended record
// without proof, and a record adopted from surviving state are "unknown",
// whatever the mode and status say.
func TestPreflightStatesPredecessorLiveness(t *testing.T) {
	t.Parallel()
	self, err := sessionshim.Self()
	if err != nil {
		t.Fatal(err)
	}
	reused := self
	reused.StartedAt--
	if reused.StartTicks > 0 {
		reused.StartTicks--
	}
	capture := func(mutate func(*conversation.Capture)) func(*testing.T, *Daemon) {
		return func(t *testing.T, d *Daemon) {
			c := codexConversationFixture(t)
			c.HarnessPID = 0
			if mutate != nil {
				mutate(&c)
			}
			if _, err := d.conversationStore().Capture("pred", c, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}
	tests := []struct {
		name         string
		setup        func(*testing.T, *Daemon)
		wantClass    string
		wantEvidence string
	}{
		{name: "never seen", wantClass: PredecessorUnknown, wantEvidence: EvidenceNoRecord},
		{name: "recorded end", setup: func(t *testing.T, d *Daemon) {
			capture(nil)(t, d)
			d.finalizeConversation("pred", conversation.EndStatusEnded, "session ended")
		}, wantClass: PredecessorEnded, wantEvidence: EvidenceRecordedEnd},
		{name: "running here", setup: func(t *testing.T, d *Daemon) {
			capture(nil)(t, d)
			d.sessionDetails.Set(&SessionDetail{SessionID: "pred"})
		}, wantClass: PredecessorRunning, wantEvidence: EvidenceRunningHere},
		{name: "unended without proof", setup: capture(nil), wantClass: PredecessorUnknown, wantEvidence: EvidenceNoProof},
		{name: "live harness", setup: capture(func(c *conversation.Capture) {
			c.HarnessPID, c.HarnessStartedAt, c.HarnessStartTicks, c.HarnessBootID = self.PID, self.StartedAt, self.StartTicks, self.BootID
		}), wantClass: PredecessorUnknown, wantEvidence: EvidenceNoProof},
		{name: "harness process gone", setup: capture(func(c *conversation.Capture) {
			id := exitedProcessIdentity(t)
			c.HarnessPID, c.HarnessStartedAt, c.HarnessStartTicks, c.HarnessBootID = id.PID, id.StartedAt, id.StartTicks, id.BootID
		}), wantClass: PredecessorEnded, wantEvidence: EvidenceProcessGone},
		{name: "harness pid reused", setup: capture(func(c *conversation.Capture) {
			c.HarnessPID, c.HarnessStartedAt, c.HarnessStartTicks, c.HarnessBootID = reused.PID, reused.StartedAt, reused.StartTicks, reused.BootID
		}), wantClass: PredecessorEnded, wantEvidence: EvidencePIDReused},
		{name: "reaped tombstone without a record", setup: func(t *testing.T, d *Daemon) {
			putTestTombstone(t, d, true)
		}, wantClass: PredecessorEnded, wantEvidence: EvidenceShimReaped},
		{name: "unreaped tombstone without a record", setup: func(t *testing.T, d *Daemon) {
			putTestTombstone(t, d, false)
		}, wantClass: PredecessorUnknown, wantEvidence: EvidenceNoRecord},
		{name: "adopted state", setup: func(t *testing.T, d *Daemon) {
			home := adoptableCodexHome(t, "thread-legacy", "/w/legacy")
			if _, err := d.adoptCodexState(d.conversationStore(), "pred", AdoptCodexState{CodexHome: home, ConversationID: "thread-legacy"}, false); err != nil {
				t.Fatal(err)
			}
		}, wantClass: PredecessorUnknown, wantEvidence: EvidenceAdoptedState},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := newConversationDaemon(t)
			if tc.setup != nil {
				tc.setup(t, d)
			}
			resp, _ := d.ResumeSession("pred", ResumeRequest{Mode: "auto", DryRun: true})
			if resp.Predecessor != tc.wantClass || resp.PredecessorEvidence != tc.wantEvidence {
				t.Fatalf("predecessor = %q (%q), want %q (%q); response %+v", resp.Predecessor, resp.PredecessorEvidence, tc.wantClass, tc.wantEvidence, resp)
			}
		})
	}
}

// putTestTombstone writes the session shim's tombstone for "pred".
func putTestTombstone(t *testing.T, d *Daemon, reaped bool) {
	t.Helper()
	registry, err := d.sessionShimRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.PutTombstone(sessionshim.Tombstone{
		SchemaVersion: sessionshim.RecordSchemaVersion,
		OrgID:         d.sessionShimConfig().orgID(), SessionID: "pred",
		ShimID: "shim-pred", ProcessEpoch: 1, ObservedAtUnixNano: time.Now().UnixNano(), GroupReaped: reaped,
	}); err != nil {
		t.Fatal(err)
	}
}
