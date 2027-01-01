//go:build unix

package clijsonl

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/movetest"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

func TestMoveClock(t *testing.T) {
	t.Parallel()
	for _, turn := range []string{"first", "follow-up"} {
		t.Run(turn, func(t *testing.T) {
			t.Parallel()
			a := movetest.Adapter{Own: stopGracePeriod, Start: func(t *testing.T, s movetest.Session) func(context.Context) error {
				bin := filepath.Join(t.TempDir(), "cli")
				script := "#!/bin/sh\ncat >/dev/null\n"
				if turn == "follow-up" {
					script += "case \"$*\" in *--resume*) ;; *) exit 0 ;; esac\n"
				}
				if err := testexec.WriteFile(bin, []byte(script+s.Program+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				h, err := SpawnBinaryWithOwnedSessionID(s.Run, bin, nil, "", "", nil, s.Dir, nil, s.Spawned, "session")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = h.Stop(context.Background()) })
				if turn == "follow-up" {
					<-h.done
					go func() { _ = h.Inject(s.Run, "next") }()
				}
				return h.Stop
			}}
			if turn == "follow-up" {
				a.Own = 0 // an ordinary stop kills a follow-up turn at once
			}
			a.Check(t)
		})
	}
}

// Without a move the end of the run still cuts a waiting stop short.
func TestRunEndKillsDuringOrdinaryStop(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(t.TempDir(), "cli")
	if err := testexec.WriteFile(bin, []byte("#!/bin/sh\ntrap '' TERM\ntouch ready\nwhile :; do sleep 0.05; done\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	run, end := context.WithCancel(t.Context())
	defer end()
	h, err := SpawnBinaryWithOwnedSessionID(run, bin, nil, "", "", nil, dir, nil, nil, "session")
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(testlimit.Hang); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the process did not start")
		}
	}
	time.AfterFunc(200*time.Millisecond, end)
	start := time.Now()
	if err := h.Stop(context.Background()); err != nil || time.Since(start) >= stopGracePeriod {
		t.Fatalf("error %v after %v", err, time.Since(start))
	}
}
