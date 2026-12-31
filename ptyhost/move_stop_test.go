package ptyhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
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
	if err := sess.FreezeInput(t.Context()); err != nil {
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
	if err := sess.FreezeInput(t.Context()); err != nil {
		t.Fatalf("FreezeInput(2): %v", err)
	}
	if _, err := sess.WriteCleanExit(t.Context(), []byte{0x04}); err != nil {
		t.Fatalf("WriteCleanExit: %v", err)
	}
	select {
	case <-sess.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("cat did not exit after WriteCleanExit EOT")
	}
}

func TestClosedPTYDropsDeferredMoveMarker(t *testing.T) {
	s := &Session{nextSeq: 1}
	s.inputFrozen.Store(true)
	barrier, _ := s.BeginOutputBarrier()
	defer barrier.Release()
	released := 0
	s.AbortPreparedMove(func() { released++ })
	if s.InputFrozen() || released != 0 {
		t.Fatal("expected reopened input with move still reserved")
	}
	s.closePTY()
	if released != 1 {
		t.Fatal("closed terminal left move waiting on the adoption barrier")
	}
	barrier.Release()
	if released != 1 || s.nextSeq != 1 {
		t.Fatal("barrier release repeated cleanup or emitted a late marker")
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

func TestMoveWriteDeadline(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	sess := mustSpawn(t, Spec{Command: []string{"sh", "-c", `stty raw -echo && touch "$1" && exec sleep 10`, "sh", ready}})
	for until := time.Now().Add(4 * time.Second); ; {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal("terminal not ready")
		}
		time.Sleep(time.Millisecond)
	}
	if err := sess.FreezeInput(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := sess.WriteCleanExit(ctx, make([]byte, 64<<10)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("exit write returned %v", err)
	}
	if err := sess.UnfreezeInput(); err != nil || sess.InputFrozen() {
		t.Fatalf("unfreeze: %v", err)
	}
	if time.Since(start) > 300*time.Millisecond {
		t.Fatal("unfreeze waited for writer")
	}
	if err := sess.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	after, release := context.WithTimeout(t.Context(), time.Second)
	defer release()
	for !sess.writeMu.TryLock() {
		select {
		case <-after.Done():
			t.Fatal("writer still running after close")
		case <-time.After(time.Millisecond):
		}
	}
	sess.writeMu.Unlock()
}

type exitWriter struct {
	agent.InteractiveMoveController
	errs []error
	sent int
}

func (w *exitWriter) WriteCleanExit(context.Context, []byte) (int, error) {
	err := w.errs[w.sent]
	w.sent++
	return 0, err
}

// A program can leave between two interrupts, so that the next write fails.
func TestMoveExitDuringWrite(t *testing.T) {
	t.Parallel()
	other := errors.New("other")
	for _, tt := range []struct {
		name  string
		write error
		want  error
	}{
		{"session exited", errExited, nil},
		{"terminal closed", &os.PathError{Op: "write", Path: "/dev/ptmx", Err: os.ErrClosed}, nil},
		{"other side gone", &os.PathError{Op: "write", Path: "/dev/ptmx", Err: syscall.EIO}, nil},
		{"other failure", other, other},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := &exitWriter{errs: []error{nil, tt.write}}
			if err := RequestMoveExit(context.Background(), w, make(chan struct{}), nil); !errors.Is(err, tt.want) {
				t.Errorf("RequestMoveExit = %v, want %v", err, tt.want)
			}
			if w.sent != 2 {
				t.Errorf("writes = %d, want 2", w.sent)
			}
		})
	}
}
