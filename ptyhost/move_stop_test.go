package ptyhost

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/attachwire"
)

func TestSession_FreezeUnfreezeAndCleanExit(t *testing.T) {
	t.Parallel()

	sess, err := Spawn(Spec{
		Command: []string{"/bin/sh", "-c", "cat"},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = sess.Stop(ctx)
	})

	sub, err := sess.Subscribe(0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	if sess.InputFrozen() {
		t.Fatal("InputFrozen = true before FreezeInput")
	}
	if err := sess.FreezeInput(); err != nil {
		t.Fatalf("FreezeInput: %v", err)
	}
	if !sess.InputFrozen() {
		t.Fatal("InputFrozen = false after FreezeInput")
	}

	if _, err := sess.WriteInput([]byte("blocked\n")); !errors.Is(err, ErrInputFrozen) {
		t.Fatalf("WriteInput while frozen = %v, want ErrInputFrozen", err)
	}
	if _, err := sess.WriteAttributedInput([]byte("user-1"), []byte("blocked\n")); !errors.Is(err, ErrInputFrozen) {
		t.Fatalf("WriteAttributedInput while frozen = %v, want ErrInputFrozen", err)
	}

	if err := sess.UnfreezeInput(); err != nil {
		t.Fatalf("UnfreezeInput: %v", err)
	}
	if sess.InputFrozen() {
		t.Fatal("InputFrozen = true after UnfreezeInput")
	}
	if _, err := sess.WriteInput([]byte("allowed\n")); err != nil {
		t.Fatalf("WriteInput after unfreeze: %v", err)
	}

	// Verify pre-move and refused markers reached attached subscribers.
	sawStart, sawRefused := false, false
	deadline := time.After(2 * time.Second)
	for !(sawStart && sawRefused) {
		select {
		case f := <-sub.Frames():
			if f.Type == attachwire.TypeMarker {
				marker, decErr := attachwire.DecodeMarker(f.Payload)
				if decErr == nil {
					if marker.Label == agent.MarkerMoveStarting {
						sawStart = true
					}
					if marker.Label == agent.MarkerMoveRefused {
						sawRefused = true
					}
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for move markers (sawStart=%v sawRefused=%v)", sawStart, sawRefused)
		}
	}

	// Re-freeze and prove WriteCleanExit can still send EOT to end `cat` cleanly.
	if err := sess.FreezeInput(); err != nil {
		t.Fatalf("FreezeInput(2): %v", err)
	}
	if _, err := sess.WriteCleanExit([]byte{0x04}); err != nil {
		t.Fatalf("WriteCleanExit: %v", err)
	}
	select {
	case <-sess.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("cat did not exit after WriteCleanExit EOT")
	}
}

func TestSession_WaitQuiet(t *testing.T) {
	t.Parallel()

	t.Run("noisy session fails quiet wait at bound", func(t *testing.T) {
		t.Parallel()
		sess, err := Spawn(Spec{
			Command: []string{"/bin/sh", "-c", "while true; do printf 'tick\\n'; sleep 0.01; done"},
		})
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = sess.Stop(ctx)
		})

		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		err = sess.WaitQuiet(ctx, 80*time.Millisecond)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WaitQuiet on noisy session = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("idle session satisfies quiet wait", func(t *testing.T) {
		t.Parallel()
		sess, err := Spawn(Spec{
			Command: []string{"/bin/sh", "-c", "printf 'ready\\n'; sleep 30"},
		})
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = sess.Stop(ctx)
		})

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := sess.WaitQuiet(ctx, 40*time.Millisecond); err != nil {
			t.Fatalf("WaitQuiet on idle session: %v", err)
		}
	})
}
