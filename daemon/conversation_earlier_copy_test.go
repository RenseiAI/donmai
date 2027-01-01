package daemon

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
)

// The worker of a second run is dead and its home is gone. The preview of a
// follow-up says the same before and after the pass closes that run.
func TestEarlierCopyPreview(t *testing.T) {
	month := 30 * 24 * time.Hour
	known, other := claimKeyCredential(), conversation.Credential{Kind: "api-key", Fingerprint: "other"}
	for _, harness := range []string{conversation.HarnessCodex, conversation.HarnessClaude} {
		for _, tc := range []struct {
			name          string
			first, second time.Duration
			account       conversation.Credential
			receipt       bool // only the launch receipt names the account
			sideFiles     bool // Claude: the transcript is gone, side files are left
			refused       bool
		}{
			{name: "same account", first: month, second: month, account: known},
			{name: "same account, side files", first: month, second: month, account: known, sideFiles: true},
			{name: "other account", first: month, second: month, account: other, refused: true},
			{name: "account unknown", first: month, second: month, refused: true},
			{name: "account in the receipt only", first: month, second: month, receipt: true, refused: true},
			{name: "first deadline passed", first: time.Minute, second: month, account: known, refused: true},
		} {
			t.Run(harness+"/"+tc.name, func(t *testing.T) {
				d := newConversationDaemon(t)
				d.opts.conversationProcessGone = func(int) bool { return true }
				store := d.conversationStore()
				report := func(account conversation.Credential, at time.Time, period time.Duration) conversation.Capture {
					c := codexConversationFixture(t)
					if harness == conversation.HarnessClaude {
						c.Harness, c.StateKind, c.ConversationID, c.AdapterVersion = harness, conversation.StateKindClaudeConfig, "conv-1", ""
						c.StatePath = t.TempDir()
						side := filepath.Join(c.StatePath, "projects", "-x", "conv-1")
						requireScratchOK(t, os.MkdirAll(side, 0o700))
						requireScratchOK(t, os.WriteFile(filepath.Join(side, "a.jsonl"), []byte("side"), 0o600))
						requireScratchOK(t, os.WriteFile(side+".jsonl", []byte("main"), 0o600))
					}
					c.Credential, c.CredentialFiles, c.RunPublishedAt = account, nil, at
					_, err := store.CaptureWithRetention("a", c, at, at, &period)
					requireScratchOK(t, err)
					return c
				}
				start := time.Now().Add(-3 * time.Hour)
				report(known, start, tc.first)
				first, _, err := store.FinalizeWith("a", conversation.FinalizeOptions{Status: conversation.EndStatusEnded, EndedAt: start.Add(time.Minute), Now: start.Add(time.Minute)})
				requireScratchOK(t, err)
				c := report(tc.account, start.Add(90*time.Second), tc.second)
				if tc.receipt {
					requireScratchOK(t, store.WriteLaunchReceipt(conversation.LaunchReceipt{
						SessionID: "a", Harness: harness, LaunchCredentialVersion: conversation.LaunchCredentialVersion, Credential: known, LaunchedAt: start.Add(90 * time.Second),
					}))
				}
				if tc.sideFiles && harness == conversation.HarnessClaude {
					requireScratchOK(t, os.Remove(filepath.Join(c.StatePath, "projects", "-x", "conv-1.jsonl")))
				} else {
					requireScratchOK(t, os.RemoveAll(c.StatePath))
				}
				asked := tc.account
				if !asked.Known() {
					asked = known
				}
				var logged lockedBuffer
				previous := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
				t.Cleanup(func() { slog.SetDefault(previous) })
				preview := func() (bool, string) {
					got, status := d.ResumeSession("a", ResumeRequest{Mode: "native", DryRun: true, Credential: &asked})
					return got.Refused, fmt.Sprint(got.Mode, got.Refused, got.Reasons, status)
				}

				refused, before := preview()
				d.sweepConversations(time.Now())
				if _, after := preview(); refused != tc.refused || after != before {
					t.Errorf("refused %v, want %v\nbefore the pass %s\nafter it        %s", refused, tc.refused, before, after)
				}
				if warned := logged.count("the copy of an earlier run stays") == 1; warned == tc.refused {
					t.Errorf("warned %v, want %v", warned, !tc.refused)
				}
				rec, _, err := store.Get("a")
				if err != nil || !rec.Ended() || rec.Retained == tc.refused || !tc.refused && !rec.RetainUntil.Equal(*first.RetainUntil) {
					t.Errorf("record %+v, %v", rec, err)
				}
			})
		}
	}
}

// Session a ends, b continues it, and a is started again as a follow-up of b.
// The home of that run disappears.
func TestEarlierCopyThroughAcceptWork(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	var d *Daemon
	var url string
	lose := false
	d = newSessionDetailLifecycleDaemon(SpawnerOptions{
		Projects: []ProjectConfig{{ID: "x", Repository: "github.com/a/b"}}, MaxConcurrentSessions: 1,
		WorkerCommand: []string{"/bin/sh", "-c", "exit 0"}, StdoutPrefixWriter: discardPrefixWriter{}, StderrPrefixWriter: discardPrefixWriter{},
		OnPreSpawn: func(spec SessionSpec, env []string) ([]string, error) {
			detail, ok := d.SessionDetail(spec.SessionID)
			if !ok {
				return nil, fmt.Errorf("no detail of %s", spec.SessionID)
			}
			c := codexConversationFixture(t)
			c.Credential, c.RunPublishedAt = claimKeyCredential(), detail.RunPublishedAt
			if resp, body := postJSON(t, url+"/api/daemon/sessions/"+spec.SessionID+"/conversation", c); resp.StatusCode != 200 {
				return nil, fmt.Errorf("report of %s: %d %s", spec.SessionID, resp.StatusCode, body)
			}
			if lose {
				return env, os.RemoveAll(c.StatePath)
			}
			return env, nil
		},
	})
	d.opts.ConversationDir = t.TempDir()
	d.opts.SessionShim = SessionShimConfig{RegistryDir: privateRegistryDir(t)}
	d.opts.conversationHostCredential = testHostCredential
	d.configureSessionCleanup(d.spawner)
	url = newQuotaTestServer(t, d).URL
	ended := sessionEnds(d.spawner)
	run := func(id, from string) conversation.Record {
		t.Helper()
		spec, detail := resumeClaim(id, "native")
		if spec.Resume.PredecessorSessionID = from; from == "" {
			spec.Resume = nil
		}
		_, err := d.AcceptWorkWithDetail(spec, detail)
		requireScratchOK(t, err)
		waitSessionEnd(t, ended)
		waitForActiveCount(t, d.spawner, 0)
		rec, _, err := d.conversationStore().Get(id)
		requireScratchOK(t, err)
		return rec
	}

	first := run("a", "")
	run("b", "a")
	lose = true
	last := run("a", "b")
	if !last.Retained || !d.conversationStore().RetainedReadable("a") || !last.RetainUntil.Equal(*first.RetainUntil) {
		t.Errorf("the copy of the first run is lost or outlives its deadline %v: %+v", first.RetainUntil, last)
	}
	key := claimKeyCredential()
	if got, status := d.ResumeSession("a", ResumeRequest{Mode: "native", DryRun: true, Credential: &key}); got.Refused {
		t.Errorf("follow-up of a: %+v, %v", got, status)
	}
}
