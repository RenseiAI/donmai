package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

func TestConversationBeforeScratchCleanup(t *testing.T) {
	for _, mode := range []string{"direct", "failure", "stop", "cancel", "shim", "shim failure", "shim signal"} {
		t.Run(mode, func(t *testing.T) {
			dir, err := deriveSessionTmpDir("conversation-")
			if err != nil {
				t.Fatal(err)
			}
			script := `set -e
cd "$TMPDIR"
mkdir -p home/sessions
printf 'earlier turn' > home/sessions/rollout-thread.jsonl
touch home/auth.json home/mcp-gateway-fallback-bearer`
			switch mode {
			case "failure":
				script += "\nexit 1"
			case "stop", "cancel":
				script += "\ntouch ready; exec sleep 30"
			}
			s, _, _ := seatTmpSpawner(t, "/bin/sh", "-c", script)
			d := newConversationDaemon(t)
			d.spawner = s
			d.configureSessionCleanup(s)
			spec := seatTmpSpec("background", dir)
			spec.Harness = conversation.HarnessCodex
			home := filepath.Join(dir, "home")
			capture := conversation.Capture{
				Harness: spec.Harness, StateKind: conversation.StateKindCodexHome,
				ConversationID: "thread", StatePath: home,
				CredentialFiles: []string{filepath.Join(home, "auth.json"), filepath.Join(home, "mcp-gateway-fallback-bearer")},
			}
			store := d.conversationStore()
			if _, err := store.Capture(spec.SessionID, capture, time.Now()); err != nil {
				t.Fatal(err)
			}
			s.On(func(ev SessionEvent) {
				if ev.Kind == SessionEventEnded {
					if _, err := os.Lstat(dir); !os.IsNotExist(err) {
						t.Error("scratch directory still present at Ended")
					}
				}
			})
			ended := sessionEnds(s)
			switch mode {
			case "shim", "shim failure", "shim signal":
				claim, err := s.prepareSessionTmpDir(spec.SessionID, dir)
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
				cmd.Env = []string{"TMPDIR=" + dir}
				if err := cmd.Run(); err != nil {
					t.Fatal(err)
				}
				id := sessionshim.Identity{OrgID: "o", SessionID: spec.SessionID}
				d.shims.adopted[id] = adoptedShim{launched: true, spec: spec, sessionTmp: claim}
				var exit shimwire.ExitMsg
				if mode == "shim failure" {
					exit.ExitCode = 1
				}
				if mode == "shim signal" {
					exit.Signal = "TERM"
				}
				d.finishAdoptedShim(id, exit)
			default:
				if _, err := s.AcceptWork(spec); err != nil {
					t.Fatal(err)
				}
				if mode == "stop" || mode == "cancel" {
					waitForSeatFile(t, filepath.Join(dir, "ready"))
					if mode == "stop" {
						if !s.StopSession(spec.SessionID) {
							t.Fatal("stop refused")
						}
					} else if err := s.ForceKillSession(spec.SessionID); err != nil {
						t.Fatal(err)
					}
				}
			}
			waitSessionEnd(t, ended)
			waitForActiveCount(t, s, 0)
			if !store.RetainedReadable(spec.SessionID) {
				t.Fatal("no readable retained conversation")
			}
			rec, found, err := store.Get(spec.SessionID)
			if err != nil || !found || rec.RetainedFiles != 1 || len(rec.CredentialsDeleted) != 2 {
				t.Error("expected one rollout retained and both credentials deleted")
			}
			dst, err := store.RetainedPath(spec.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			if readSeatFile(t, filepath.Join(dst, "sessions", "rollout-thread.jsonl")) != "earlier turn" {
				t.Error("lost earlier turn")
			}
			for _, path := range capture.CredentialFiles {
				if _, err := os.Lstat(filepath.Join(dst, filepath.Base(path))); !os.IsNotExist(err) {
					t.Error("credential copied")
				}
			}
		})
	}
}

func TestEmptyConversationWarning(t *testing.T) {
	for harness, kind := range map[string]string{conversation.HarnessCodex: conversation.StateKindCodexHome, conversation.HarnessClaude: conversation.StateKindClaudeConfig} {
		t.Run(harness, func(t *testing.T) {
			d := newConversationDaemon(t)
			for _, id := range []string{"ended", "recovered"} {
				capture := conversation.Capture{Harness: harness, StateKind: kind, StatePath: t.TempDir(), ConversationID: "thread"}
				if _, err := d.conversationStore().Capture(id, capture, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			logs, restore := captureSlog(t)
			defer restore()
			d.finalizeConversation("ended", conversation.EndStatusEnded, "")
			d.finalizeConversationAt("recovered", conversation.EndStatusFailed, "", time.Now())
			output := string(logs.snapshot())
			if strings.Count(output, `"level":"WARN"`) != 2 || strings.Count(output, "no conversation files") != 2 || strings.Contains(output, "conversation retained") {
				t.Error("empty copies must warn on both end paths")
			}
		})
	}
}
