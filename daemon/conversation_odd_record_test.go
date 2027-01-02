package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	providercodex "github.com/RenseiAI/donmai/provider/harness/codex"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

// TestOddRecordKeepsItsFiles ends two sessions: one with a record that this
// version cannot interpret, one with a good record. Nothing of the first is
// deleted at its end, in the hourly pass or in the sweep of old Codex homes. The
// second is cleaned as always.
func TestOddRecordKeepsItsFiles(t *testing.T) {
	for _, tc := range []struct {
		name, field, value string
		unresolved         bool // the record lacks the path resolved earlier too
	}{
		{"unknown kind", "stateKind", "later-kind", false},
		{"empty kind", "stateKind", "", false},
		{"empty path", "statePath", "", true},
		{"relative path", "statePath", "donmai-codex-home-test", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, s, _ := recoveryDaemon(t)
			d.opts.conversationProcessGone = func(int) bool { return true }
			store := d.conversationStore()
			dirs := map[string]string{}
			for _, id := range []string{"odd", "good"} {
				dirs[id] = restartScratch(t)
				c := codexConversationFixture(t)
				home := filepath.Join(dirs[id], filepath.Base(c.StatePath))
				requireScratchOK(t, os.Rename(c.StatePath, home))
				c.StatePath, c.CredentialFiles = home, []string{filepath.Join(home, "auth.json")}
				_, err := store.Capture(id, c, time.Now())
				requireScratchOK(t, err)
				_, err = s.prepareSessionTmpDir(id, dirs[id])
				requireScratchOK(t, err)
			}
			home := filepath.Join(dirs["odd"], "donmai-codex-home-test")
			path := filepath.Join(store.Root(), "odd", "record.json")
			raw, err := os.ReadFile(path) //nolint:gosec // G304: a file of this test.
			requireScratchOK(t, err)
			var fields map[string]any
			requireScratchOK(t, json.Unmarshal(raw, &fields))
			fields[tc.field] = tc.value
			if tc.unresolved {
				delete(fields, "resolvedStatePath")
			}
			raw, err = json.Marshal(fields)
			requireScratchOK(t, err)
			mustWrite(t, path, raw, 0o600)

			check := func(when string) {
				t.Helper()
				for _, file := range []string{"auth.json", "sessions/2026/12/17/rollout-2026-12-17T00-00-00-thread-1.jsonl"} {
					if _, err := os.Stat(filepath.Join(home, file)); err != nil {
						t.Errorf("%s: %v", when, err)
					}
				}
				if rec, ok, err := store.Get("odd"); err != nil || !ok || rec.Ended() {
					t.Errorf("%s: found %t, ended %t, %v, want an open record", when, ok, rec.Ended(), err)
				}
			}
			for _, id := range []string{"odd", "good"} {
				d.finalizeConversation(id, conversation.EndStatusEnded, "")
				s.CleanupSessionTmpDir(id)
			}
			check("end of the session")
			d.sweepConversations(time.Now())
			check("hourly pass")
			if _, err := os.Stat(dirs["good"]); !os.IsNotExist(err) || !store.RetainedReadable("good") {
				t.Errorf("the good record: folder %v, copy readable %t", err, store.RetainedReadable("good"))
			}
			old := time.Now().Add(-90 * 24 * time.Hour)
			var paths []string
			requireScratchOK(t, filepath.WalkDir(dirs["odd"], func(p string, _ os.DirEntry, err error) error {
				paths = append(paths, p)
				return err
			}))
			for _, p := range paths {
				requireScratchOK(t, os.Chtimes(p, old, old))
			}
			swept := false
			d.opts.CodexOrphanSweeper = func(ctx context.Context, opts providercodex.SweepOptions) providercodex.SweepReport {
				opts.Root, swept = dirs["odd"], true
				return providercodex.SweepOrphans(ctx, opts)
			}
			d.sweepCodexOrphans(t.Context())
			if !swept {
				t.Error("one odd record stopped the sweep")
			}
			check("sweep of old homes")
		})
	}
}

// TestUnresolvedPathInTheSweep has records whose path cannot be resolved. Only a
// Codex home that a good record names stops the sweep. Otherwise it runs, and what
// the record names is protected as written, also the folder of a login file.
func TestUnresolvedPathInTheSweep(t *testing.T) {
	loop := filepath.Join(t.TempDir(), "loop")
	requireScratchOK(t, os.Symlink(loop, loop))
	gone, login := filepath.Join(t.TempDir(), "gone"), filepath.Join(t.TempDir(), "login")
	for _, tc := range []struct {
		name, kind, path, resolved string
		protects                   []string // nil: no sweep
	}{
		{"unknown kind", "later-kind", loop, "", []string{loop, login}},
		{"unknown kind, good path", "later-kind", gone, gone, []string{gone, login}},
		{"unknown kind, saved path only", "later-kind", "", gone, []string{gone, login}},
		{"codex home", conversation.StateKindCodexHome, loop, "", nil},
		{"codex home, saved path only", conversation.StateKindCodexHome, "", loop, []string{loop, login}},
		{"codex home, relative path", conversation.StateKindCodexHome, "home", loop, []string{loop, login}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _, _ := recoveryDaemon(t)
			raw, err := json.Marshal(map[string]any{
				"sessionId": "odd", "harness": "later", "conversationId": "thread", "stateKind": tc.kind,
				"statePath": tc.path, "resolvedStatePath": tc.resolved, "credentialFiles": []string{filepath.Join(login, "auth.json")},
			})
			requireScratchOK(t, err)
			mustWrite(t, filepath.Join(d.conversationStore().Root(), "odd", "record.json"), raw, 0o600)
			var swept map[string]struct{}
			d.opts.CodexOrphanSweeper = func(_ context.Context, opts providercodex.SweepOptions) providercodex.SweepReport {
				swept = opts.ProtectedHomes
				return providercodex.SweepReport{}
			}
			d.sweepCodexOrphans(t.Context())
			if (swept != nil) != (tc.protects != nil) {
				t.Fatalf("swept %t, want %t", swept != nil, tc.protects != nil)
			}
			for _, path := range tc.protects {
				if _, ok := swept[path]; !ok {
					t.Errorf("%s is not protected", path)
				}
			}
		})
	}
}

// TestRelaunchDropsStagedCopy starts an id again that an earlier run used to
// continue another session. Its copy goes. A launch with a resume directive leaves
// it to the admission.
func TestRelaunchDropsStagedCopy(t *testing.T) {
	for name, resume := range map[string]*ResumeDirective{"new work": nil, "follow-up": {}} {
		t.Run(name, func(t *testing.T) {
			d, _, _ := recoveryDaemon(t)
			staged := filepath.Join(d.conversationStore().Root(), "again", "staged")
			mustWrite(t, filepath.Join(staged, "turn"), []byte("earlier"), 0o600)
			requireScratchOK(t, d.recordHarnessStateRetention(SessionSpec{SessionID: "again", Resume: resume}))
			if _, err := os.Stat(staged); os.IsNotExist(err) != (resume == nil) {
				t.Errorf("staged copy: %v", err)
			}
		})
	}
}
