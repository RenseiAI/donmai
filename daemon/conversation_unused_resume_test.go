package daemon

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
)

// unusedResumeDaemon runs follow-ups of the ended session "pred". The worker of
// "succ" reports that it did not use the conversation and then runs next.
func unusedResumeDaemon(t *testing.T, next func(d *Daemon, url string)) (*Daemon, func(string) *SessionDetail, <-chan struct{}) {
	t.Helper()
	d, seen, ended := claimResumeDaemon(t, claimKeyCredential())
	// Match production ordering: finalize before the terminal listener drops the run detail.
	d.configureSessionCleanup(d.spawner)
	url := newQuotaTestServer(t, d).URL + "/api/daemon/sessions/succ/conversation"
	hook := d.spawner.opts.OnPreSpawn
	d.spawner.opts.OnPreSpawn = func(spec SessionSpec, env []string) ([]string, error) {
		if spec.SessionID == "succ" {
			run, ok := d.SessionDetail("succ")
			if !ok {
				t.Error("the follow-up has no detail")
				return hook(spec, env)
			}
			if resp, body := postJSON(t, url, conversation.Capture{ResumeNotStarted: true, RunPublishedAt: run.RunPublishedAt}); resp.StatusCode != http.StatusOK {
				t.Errorf("report of the unused conversation: %d %s", resp.StatusCode, body)
			}
			if next != nil {
				next(d, url)
			}
		}
		return hook(spec, env)
	}
	return d, seen, ended
}

// A follow-up that ends before its agent starts gives the conversation back. The
// next follow-up may name that failed session and still continues the original.
func TestUnusedResumeLeadsBack(t *testing.T) {
	for _, mode := range []string{"native", "auto"} {
		t.Run(mode, func(t *testing.T) {
			d, seen, ended := unusedResumeDaemon(t, nil)
			d.spawner.opts.WorkerCommand = []string{"/bin/sh", "-c", "exit 1"}
			spec, detail := resumeClaim("succ", mode)
			if _, err := d.AcceptWorkWithDetail(spec, detail); err != nil {
				t.Fatal(err)
			}
			waitSessionEnd(t, ended)
			waitForActiveCount(t, d.spawner, 0)
			if holder, ok := d.conversationStore().SuccessorOf("pred"); ok {
				t.Errorf("the unused follow-up %s still holds the conversation", holder)
			}

			spec, detail = resumeClaim("third", mode)
			spec.Resume.PredecessorSessionID = "succ"
			if _, err := d.AcceptWorkWithDetail(spec, detail); err != nil {
				t.Fatalf("follow-up of the failed session: %v", err)
			}
			got := seen("third")
			if got == nil || got.Resume == nil || got.Resume.Mode != conversation.ModeNative || got.NativeResume == nil || got.NativeResume.PredecessorSessionID != "pred" {
				t.Errorf("the conversation is lost: %+v", got)
			}
			waitForActiveCount(t, d.spawner, 0)
		})
	}
}

// An automatic follow-up that starts afresh keeps the retention it asked for.
func TestUnusedResumeKeepsRetention(t *testing.T) {
	d, _, ended := unusedResumeDaemon(t, func(d *Daemon, url string) {
		c := codexConversationFixture(t)
		c.ConversationID = "thread-1"
		if run, ok := d.SessionDetail("succ"); ok {
			c.RunPublishedAt = run.RunPublishedAt
		}
		if resp, body := postJSON(t, url, c); resp.StatusCode != http.StatusOK {
			t.Errorf("capture of the fresh conversation: %d %s", resp.StatusCode, body)
		}
	})
	spec, detail := resumeClaim("succ", "auto")
	one := 1
	spec.Resume.RetentionDays = &one
	if _, err := d.AcceptWorkWithDetail(spec, detail); err != nil {
		t.Fatal(err)
	}
	waitSessionEnd(t, ended)
	waitForActiveCount(t, d.spawner, 0)
	rec, ok, err := d.conversationStore().Get("succ")
	if err != nil || !ok || !rec.Ended() || rec.RetainUntil == nil {
		t.Fatalf("no ended record: found=%v err=%v", ok, err)
	}
	if want := rec.EndedAt.Add(24 * time.Hour); !rec.RetainUntil.Equal(want) {
		t.Errorf("kept until %v, want %v", rec.RetainUntil, want)
	}
}

// A launch that continues nothing does not depend on what is stored for its id.
func TestPlainLaunchWithoutUsableSettings(t *testing.T) {
	for _, id := range []string{"plain", "issue:42", "damaged"} {
		t.Run(id, func(t *testing.T) {
			d, seen, _ := claimResumeDaemon(t, claimKeyCredential())
			if id == "damaged" {
				dir := filepath.Join(d.conversationStore().Root(), id)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "record.json"), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			spec, detail := resumeClaim(id, "auto")
			spec.Resume = nil
			if _, err := d.AcceptWorkWithDetail(spec, detail); err != nil || seen(id) == nil {
				t.Errorf("launch refused: %v", err)
			}
			waitForActiveCount(t, d.spawner, 0)
		})
	}
}
