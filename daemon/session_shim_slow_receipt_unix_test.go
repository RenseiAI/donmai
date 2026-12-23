//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package daemon

import (
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// liveLossOrphanDeadline is how long the shims below keep a session without a
// controller. A test looks at the session only after more than that.
const liveLossOrphanDeadline = 8 * time.Second

func shortOrphanDeadline(cfg *SessionShimConfig) { cfg.Orphan.Deadline = liveLossOrphanDeadline }

// TestSessionOutlivesSlowAndRepeatedReceipts pauses a real shim process each time
// a heartbeat is due. The daemon gives up waiting for the receipt and sends the
// heartbeat again, so the shim answers late and more than once. After more than
// the orphan deadline of this, the session answers on its first connection.
func TestSessionOutlivesSlowAndRepeatedReceipts(t *testing.T) {
	t.Parallel()
	const pause = 7 * time.Second // over the five seconds the daemon waits
	f := newShimSpawnFixture(t, shortOrphanDeadline)
	d := f.daemon
	d.setState(StateRunning)
	d.shims.adoptionComplete = true
	d.opts.SessionShim.HostID = "host-slow-receipts"
	d.opts.SessionShim.RequireAuthoritativeSnapshot = true
	enableHostedFullHostFramesForTest(t, d, f.orgID)
	configureDynamicPublicationProbe(t, d, &dynamicPublicationProbe{})
	var shimPID, pauses atomic.Int64
	resume := func() {
		if pid := shimPID.Load(); pid != 0 {
			_ = syscall.Kill(int(pid), syscall.SIGCONT)
		}
	}
	t.Cleanup(resume)
	d.opts.SessionShim.OnSessionEventDurable = func(_ sessionshim.Identity, event sessionshim.ControllerEvent) error {
		if strings.Contains(string(event.Data), "ack:pause") {
			// The heartbeat for this frame follows as soon as this returns.
			if err := syscall.Kill(int(shimPID.Load()), syscall.SIGSTOP); err != nil {
				return err
			}
			pauses.Add(1)
			time.AfterFunc(pause, resume)
		}
		return nil
	}
	spec := f.interactiveSpec("sess-slow-receipts")
	if _, err := d.spawner.AcceptWork(spec); err != nil {
		t.Fatalf("AcceptWork: %v", err)
	}
	id := f.identity(spec.SessionID)
	entry, err := d.adoptedShimEntry(id.OrgID, id.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if entry.controller.SelectedVersion() < shimwire.V3 {
		t.Fatal("this connection has no heartbeat receipts")
	}
	shimPID.Store(int64(entry.controller.Hello().PID))

	const rounds = 2
	for _, token := range []string{"pause-one", "pause-two"} {
		f.exchange(t, id, token)
		time.Sleep(pause)
	}
	time.Sleep(liveLossOrphanDeadline + 2*time.Second)
	f.exchange(t, id, "after")
	if pauses.Load() != rounds {
		t.Errorf("the shim was paused %d times, want %d", pauses.Load(), rounds)
	}
	if now, err := d.adoptedShimEntry(id.OrgID, id.SessionID); err != nil || now.controller != entry.controller || now.controller.Closed() {
		t.Errorf("adopted entry = %+v, %v, want the first connection, still open", now, err)
	}
}
