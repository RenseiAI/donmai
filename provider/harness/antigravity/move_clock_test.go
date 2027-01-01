package antigravity

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/internal/movetest"
	"github.com/RenseiAI/donmai/ptyhost"
)

// The program gets no TERM. Cancelling its turn and closing its input ask it
// to end, and the clock starts there. It has no process group of its own.
func TestMoveClock(t *testing.T) {
	t.Parallel()
	const own = 500 * time.Millisecond
	movetest.Adapter{Own: own, NoGroup: true, Start: func(t *testing.T, s movetest.Session) func(context.Context) error {
		f := newFixture(t, func(o *Options) { o.StopGrace = own })
		f.cwd = s.Dir
		h := f.spawn(f.spec("save-on-exit", "wait-cancel"))
		if err := os.WriteFile(filepath.Join(s.Dir, "ready"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return h.Stop
	}}.Check(t)
}

// The console of a terminal session starts the program in its own process
// group. After TERM the owner of the terminal has the clock, so the console no
// longer kills, also if the move ended the console with Ctrl-C before that. It
// reports a kill that it made before TERM.
func TestMoveClockConsole(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		own    time.Duration
		keys   []string
		killed bool // the session was over before the move
	}{
		{name: "running", own: 300 * time.Millisecond},
		{name: "interrupted by the move", own: 1500 * time.Millisecond, keys: []string{"\x03", "\x03"}},
		{name: "over", own: 300 * time.Millisecond, keys: []string{"\x04"}, killed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, func(o *Options) { o.StopGrace = tt.own })
			f.cwd = t.TempDir()
			if err := os.WriteFile(filepath.Join(f.cwd, "partial"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			h, terminal := f.spawnInteractive(f.interactiveSpec("save-on-exit", ""))
			for _, key := range tt.keys {
				writePTY(t, terminal, key)
				time.Sleep(300 * time.Millisecond)
			}
			if tt.killed {
				<-h.done
			}
			ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
			defer cancel()
			ctx, exit := movebudget.WithExit(ctx, new(int64(20_000)), 0)
			session := terminal.(*ptyhost.Session)
			session.JoinMove(ctx)
			if err := session.Stop(ctx); err != nil {
				t.Fatal(err)
			}
			<-session.Done()
			_, statErr := os.Stat(filepath.Join(f.cwd, "saved"))
			if _, killed := exit.Result(); killed != tt.killed || (statErr == nil) == tt.killed {
				t.Fatalf("saved: %v, kill reported %v", statErr, killed)
			}
		})
	}
}

// The move can also join a stop that already waits for less time.
func TestMoveKillsTurnThatIgnoresCancel(t *testing.T) {
	t.Parallel()
	for _, joins := range []bool{false, true} {
		t.Run(fmt.Sprintf("joins %v", joins), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			s := f.spawn(f.spec("", "ignore-cancel"))
			waitFor(t, func() bool { return f.readReport().Prompts == 1 })
			if joins {
				ordinary, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				go func() { _ = s.Stop(ordinary) }()
				time.Sleep(100 * time.Millisecond)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			const grace = 2 * time.Second
			ctx, exit := movebudget.WithExit(ctx, new(grace.Milliseconds()), 0)
			start := time.Now()
			err := s.Stop(ctx)
			if _, killed := exit.Result(); (err != nil && !joins) || !killed || time.Since(start) < grace || time.Since(start) > time.Minute {
				t.Fatalf("error %v, kill reported %v after %v", err, killed, time.Since(start))
			}
		})
	}
}
