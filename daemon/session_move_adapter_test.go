//go:build darwin || linux

package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/provider/harness/claude"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// The adapter of a real harness sends the first TERM and used to kill on its
// own timer, before the grace of the move ended and without a report.
func TestMoveAdapterGrace(t *testing.T) {
	t.Parallel()
	// Saving runs in a child of the process. A second TERM would end it.
	const (
		trap   = `trap 'touch saving; sleep 7 && mv partial saved; exit 0' TERM; touch ready; while :; do sleep 0.05; done`
		ignore = `trap '' TERM; touch ready; sleep 7; mv partial saved`
		helper = `(trap 'sleep 7 && mv partial saved; exit 0' TERM; touch ready; while :; do sleep 0.05; done) </dev/null >/dev/null 2>&1 & trap 'exit 0' TERM; while :; do sleep 0.05; done`
	)
	for _, tc := range []struct {
		name, program string
		followUp      bool
		grace         string
		kill          bool
		during        string // what happens while the process saves
	}{
		{"save", trap, false, "10000", false, ""},
		{"kill", trap, false, "1000", true, ""},
		{"zero", ignore, false, "0", true, ""},
		{"helper save", helper, false, "10000", false, ""},
		{"run ends", trap, false, "20000", false, "run ends"},
		{"stop", trap, false, "20000", false, "stop"},
		{"follow-up save", trap, true, "10000", false, ""},
		{"follow-up kill", trap, true, "1000", true, ""},
		{"follow-up zero", ignore, true, "0", true, ""},
		{"follow-up helper save", helper, true, "10000", false, ""},
		{"follow-up helper kill", helper, true, "1000", true, ""},
		{"follow-up run ends", trap, true, "20000", false, "run ends"},
		{"follow-up stop", trap, true, "20000", false, "stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "partial"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			program := "#!/bin/sh\ncat >/dev/null\n"
			if tc.followUp {
				program += `case "$*" in *--resume*) ;; *) echo '{"type":"result","subtype":"success"}'; exit 0 ;; esac` + "\n"
			}
			bin := filepath.Join(t.TempDir(), "claude")
			if err := testexec.WriteFile(bin, []byte(program+tc.program+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			provider, err := claude.New(claude.Options{Binary: bin})
			if err != nil {
				t.Fatal(err)
			}
			run, end := context.WithCancel(context.WithoutCancel(t.Context()))
			t.Cleanup(end)
			group := 0
			handle, err := provider.Spawn(run, agent.Spec{Prompt: "one", Cwd: root, Autonomous: true, OnProcessSpawned: func(pid int) { group = pid }})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = handle.Stop(context.Background()) })
			if tc.followUp {
				for ev := range handle.Events() {
					if _, ended := ev.(agent.ResultEvent); ended {
						break
					}
				}
				go func() { _ = handle.Inject(run, "two") }()
			}
			exists := func(name string) bool { _, err := os.Stat(filepath.Join(root, name)); return err == nil }
			waitMoveCondition(t, func() bool { return exists("ready") })
			// The runner stops the process when its run ends.
			teardown := func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_ = handle.Stop(ctx)
			}
			d := adoptHeadlessRun(run, t, moveWorkareaFixture{workareaRoot: root, repoDir: root}, runner.NewHeadlessMoveController(handle, provider.Capabilities()), end, teardown, group)
			start := time.Now()
			moved := make(chan *httptest.ResponseRecorder, 1)
			go func() { moved <- postMove(d, `{"moveId":"adapter","exitGraceMs":`+tc.grace+`}`) }()
			if tc.during != "" {
				waitMoveCondition(t, func() bool { return exists("saving") })
			}
			switch tc.during {
			case "run ends":
				end()
			case "stop":
				w := httptest.NewRecorder()
				NewServer(d).handleSessionStop(w, httptest.NewRequest(http.MethodPost, "/", nil), "live")
				if w.Code != http.StatusOK {
					t.Fatalf("stop answered %d %s", w.Code, w.Body)
				}
			}
			w := <-moved
			elapsed := time.Since(start)
			var res StopForMoveResult
			if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || w.Code != 200 || res.ExitGraceMs == nil {
				t.Fatalf("status %d, error %v: %s", w.Code, err, w.Body)
			}
			if saved := exists("saved"); saved == tc.kill || slices.Contains(res.NotCrossed, "saved") == tc.kill || res.EscalatedToSignal != tc.kill || strings.Contains(res.Warning, "half written") != tc.kill {
				t.Fatalf("saved %v, files %v, kill reported %v, warning %q after %v", saved, res.NotCrossed, res.EscalatedToSignal, res.Warning, elapsed)
			}
		})
	}
}

// A stop that arrives while the checkpoint is published ends the session, and
// the move with it.
func TestMoveStopBeforeCommit(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"terminal", "headless"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			fx := setupMoveWorkareaFixture(t)
			var d *Daemon
			if kind == "terminal" {
				d, _, _, _ = startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, []string{"cat"})
			} else {
				d = adoptWaitingHeadless(t, fx, runner.NewHeadlessMoveController(&daemonMoveHeadlessHandle{}, agent.Capabilities{}))
			}
			hook := "#!/bin/sh\ntest -f entered && exit 0\ntouch entered\nfor i in $(seq 1 600); do test -f release && exit 0; sleep .05; done\nexit 1\n"
			if err := testexec.WriteFile(filepath.Join(fx.bareRemote, "hooks", "pre-receive"), []byte(hook), 0o700); err != nil {
				t.Fatal(err)
			}
			moved := make(chan *httptest.ResponseRecorder, 1)
			go func() { moved <- postMove(d, `{"moveId":"first","ptyQuietIntervalMs":1}`) }()
			waitMoveCondition(t, func() bool { _, err := os.Stat(filepath.Join(fx.bareRemote, "entered")); return err == nil })
			w := httptest.NewRecorder()
			NewServer(d).handleSessionStop(w, httptest.NewRequest(http.MethodPost, "/", nil), "live")
			if w.Code != http.StatusOK {
				t.Fatalf("stop answered %d %s", w.Code, w.Body)
			}
			if err := os.WriteFile(filepath.Join(fx.bareRemote, "release"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			w = <-moved
			refs := runMoveTestGit(t, fx.bareRemote, "for-each-ref", worktree.MoveCheckpointRefPrefix)
			if !strings.Contains(w.Body.String(), `"code":"session_not_running"`) || refs != "" {
				t.Fatalf("move answered %d %s, checkpoints %q", w.Code, w.Body, refs)
			}
		})
	}
}
