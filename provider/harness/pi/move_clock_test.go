//go:build unix

package pi

import (
	"context"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/movetest"
)

func TestMoveClock(t *testing.T) {
	t.Parallel()
	movetest.Adapter{Own: termGrace, Start: func(t *testing.T, s movetest.Session) func(context.Context) error {
		_, session, err := spawnScripted(t, agent.Spec{}, handshakeEvent("one"), "")
		if err != nil {
			t.Fatal(err)
		}
		h := session.(*Handle)
		cmd := movetest.Command(s.Dir, s.Program)
		configureProcessGroup(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		s.Spawned(cmd.Process.Pid)
		h.cmd = cmd
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		return h.Stop
	}}.Check(t)
}
