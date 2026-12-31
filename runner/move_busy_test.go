package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/ptyhost"
)

func TestMoveBusyTerminal(t *testing.T) {
	for _, mode := range []string{"paste", "exit"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			sess, err := ptyhost.Spawn(ptyhost.Spec{Command: []string{"sh", "-c", `cd "$1" && stty raw -echo && touch ready && sleep 1 && exec cat >received`, "sh", dir}})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = sess.Stop(t.Context()) }()
			until := time.Now().Add(4 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
					break
				}
				if time.Now().After(until) {
					t.Fatal("raw terminal not ready")
				}
				time.Sleep(time.Millisecond)
			}
			payload := strings.Repeat("p", 64<<10)
			written := make(chan error, 1)
			if mode == "paste" {
				go func() { _, err := sess.WriteInput([]byte(payload)); written <- err }()
				time.Sleep(30 * time.Millisecond)
			}
			start := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			h := struct{ agent.InteractiveCapable }{&fakePTYMoveHandle{sess: sess}}
			pushed := false
			result, err := StopPTYForMove(ctx, h, agent.Capabilities{}, PTYMoveStopOptions{QuietInterval: time.Millisecond, CleanExitBytes: []byte(payload), CheckpointFn: func(context.Context) error { pushed = true; return nil }})
			if mode == "paste" {
				var refusal *MoveStopRefusalError
				if pushed || !errors.As(err, &refusal) || refusal.Code != MoveRefusalSafePointTimeout {
					t.Errorf("checkpoint=%v refusal=%v", pushed, err)
				}
			} else if err != nil || !result.EscalatedToSignal {
				t.Errorf("no signal escalation: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
				t.Errorf("move took %s", elapsed)
			}
			if mode == "paste" {
				if sess.InputFrozen() {
					t.Fatal("still frozen")
				}
				select {
				case err := <-written:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("paste blocked")
				}
				if _, err := sess.WriteInput([]byte("typed")); err != nil {
					t.Fatal(err)
				}
				for {
					data, _ := os.ReadFile(filepath.Join(dir, "received"))
					if string(data) == payload+"typed" {
						break
					}
					if time.Now().After(until) {
						t.Fatalf("received %d bytes", len(data))
					}
					time.Sleep(time.Millisecond)
				}
			}
		})
	}
}
