package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
)

// heartbeatFirst is a start context that gives a heartbeat loop that runs
// before the daemon does the time to send its first heartbeat. Start asks for
// the context's error right before it sets the state to running.
type heartbeatFirst struct {
	context.Context //nolint:containedctx // it is the context.
	h               *compositionHarness
}

func (c heartbeatFirst) Err() error {
	heartbeat := c.h.daemon.heartbeatService()
	for end := time.Now().Add(testlimit.Hang); heartbeat != nil && heartbeat.IsRunning() && time.Now().Before(end); time.Sleep(time.Millisecond) {
		if len(c.h.heartbeats()) > 0 {
			break
		}
	}
	return c.Context.Err()
}

// TestFirstHeartbeatWaitsForRunning starts a daemon without durable sessions.
// Its first heartbeat must not call the host draining, because the server keeps
// that until the next one.
func TestFirstHeartbeatWaitsForRunning(t *testing.T) {
	t.Parallel()
	h := newParallelCompositionHarness(t)
	h.start(heartbeatFirst{context.Background(), h})
	for end := time.Now().Add(testlimit.Hang); len(h.heartbeats()) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no heartbeat after the start")
		}
	}
	if first := h.heartbeats()[0]; first.Status != string(RegistrationIdle) {
		t.Errorf("first heartbeat says %q, want %q", first.Status, RegistrationIdle)
	}
}
