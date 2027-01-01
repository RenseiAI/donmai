//go:build unix

package opencode

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/movetest"
	"github.com/RenseiAI/donmai/internal/testexec"
)

func TestMoveClock(t *testing.T) {
	t.Parallel()
	t.Run("run", func(t *testing.T) {
		t.Parallel()
		movetest.Adapter{Own: stopGracePeriod, Start: func(t *testing.T, s movetest.Session) func(context.Context) error {
			bin := filepath.Join(t.TempDir(), "cli")
			if err := testexec.WriteFile(bin, []byte("#!/bin/sh\n"+s.Program+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			p := &Provider{binary: bin}
			h, err := p.spawnCLI(s.Run, agent.Spec{Cwd: s.Dir, Prompt: "x", OnProcessSpawned: s.Spawned})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = h.Stop(context.Background()) })
			return h.Stop
		}}.Check(t)
	})
	t.Run("serve", func(t *testing.T) {
		t.Parallel()
		movetest.Adapter{Own: stopGracePeriod, Start: startServeHandle}.Check(t)
	})
}

// Only the adapter knows the process group of the server.
func startServeHandle(t *testing.T, s movetest.Session) func(context.Context) error {
	cmd := movetest.Command(s.Dir, s.Program)
	configureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	child := &serveChild{cmd: cmd, logger: slog.Default(), done: make(chan struct{})}
	go child.reap()
	p, client := &Provider{}, newFakeClient()
	resource := &openCodeServerResource{child: child}
	if err := p.registerResource(resource); err != nil {
		t.Fatal(err)
	}
	h := newServerHandle(child, client, client.sessionID, agent.Spec{}, slog.Default())
	h.releaseOwned = func() error { return p.releaseResource(resource) }
	if err := h.start(s.Run); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	return h.Stop
}
