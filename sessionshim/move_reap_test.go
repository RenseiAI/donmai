//go:build darwin || linux

package sessionshim

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestStopMoveGroupWaitsForReap(t *testing.T) {
	for _, mode := range []string{"delayed", "pending"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command("/bin/sh", "-c", "exit 0")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadAll(out); err != nil {
				t.Fatal(err)
			}
			// EOF precedes kernel teardown. Leave the dead child unwaited.
			time.Sleep(10 * time.Millisecond)
			ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
			defer cancel()
			start := time.Now()
			if mode == "delayed" {
				waited := make(chan error, 1)
				time.AfterFunc(60*time.Millisecond, func() { waited <- cmd.Wait() })
				err := stopMoveGroup(ctx, cmd.Process.Pid)
				elapsed := time.Since(start)
				if waitErr := <-waited; waitErr != nil {
					t.Fatal(waitErr)
				}
				if err != nil || elapsed < 60*time.Millisecond {
					t.Fatalf("delayed reap: %v after %v", err, elapsed)
				}
			} else {
				defer func() { _ = cmd.Wait() }()
				if err := stopMoveGroup(ctx, cmd.Process.Pid); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() == nil {
					t.Fatalf("pending reap: %v after %v", err, time.Since(start))
				}
			}
		})
	}
}
