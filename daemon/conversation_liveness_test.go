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
				if rec.EndStatus != conversation.EndStatusFailed {
					t.Errorf("proven-dead record = %+v, want closed as failed", rec)
				}
			}
		})
	}
}
