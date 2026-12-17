package codex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
)

// TestSweepOrphans_RecordsTheAccountBeforeDeletingTheLogin pins the sweep's
// cleanup ordering, the same rule as session end: a retained home's login
// link is deleted only after the account it holds is recorded in the home
// (its identity only, never the login), so a later adoption of the home's
// resumable state still knows which account the session ran as.
func TestSweepOrphans_RecordsTheAccountBeforeDeletingTheLogin(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := filepath.Join(root, codexHomePrefix+"retained-login")
	rolloutDir := filepath.Join(home, "sessions", "2026", "12", "17")
	if err := os.MkdirAll(rolloutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rolloutDir, "rollout-2026-12-17T00-00-00-thread-kept.jsonl"), []byte(`{"type":"session_meta"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	login := []byte(`{"tokens":{"access_token":"secret-access","account_id":"acct-retained"}}`)
	if err := os.WriteFile(filepath.Join(home, codexAuthFileName), login, 0o600); err != nil {
		t.Fatal(err)
	}
	want := conversation.AccountCredential(conversation.HarnessCodex, login)
	persistDonmaiOwnerManifest(home, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	ageTree(t, home, time.Now(), 24*time.Hour)

	SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour})

	if _, err := os.Lstat(filepath.Join(home, codexAuthFileName)); !os.IsNotExist(err) {
		t.Fatalf("the login survived the sweep: %v", err)
	}
	got := conversation.StateCredential(conversation.Capture{StateKind: conversation.StateKindCodexHome, StatePath: home})
	if !want.Known() || got != want {
		t.Fatalf("account after the sweep = %+v, want the deleted login's %+v", got, want)
	}
	record, err := os.ReadFile(filepath.Join(home, conversation.AccountRecordFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(record) == "" || containsAny(string(record), "secret-access", "acct-retained") {
		t.Fatalf("account record %q carries login content", record)
	}
}

// TestSweepOrphans_KeepsTheLoginWhenTheAccountCannotBeRecorded pins the
// failure half: when the account record cannot be written the login is
// kept for a later sweep rather than deleted unrecorded.
func TestSweepOrphans_KeepsTheLoginWhenTheAccountCannotBeRecorded(t *testing.T) {
	requireManifestVerification(t)
	root := t.TempDir()
	home := filepath.Join(root, codexHomePrefix+"unrecordable")
	rolloutDir := filepath.Join(home, "sessions", "2026", "12", "17")
	if err := os.MkdirAll(rolloutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rolloutDir, "rollout-2026-12-17T00-00-00-thread-kept.jsonl"), []byte(`{"type":"session_meta"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, codexAuthFileName), []byte(`{"tokens":{"account_id":"acct-x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A directory where the record would go: the write cannot land.
	if err := os.Mkdir(filepath.Join(home, conversation.AccountRecordFile), 0o700); err != nil {
		t.Fatal(err)
	}
	persistDonmaiOwnerManifest(home, donmaiOwnerManifest{OwnerPID: fakeDeadPID(t), StartedAt: time.Now()})
	ageTree(t, home, time.Now(), 24*time.Hour)

	report := SweepOrphans(context.Background(), SweepOptions{Root: root, MinAge: time.Hour})

	if _, err := os.Stat(filepath.Join(home, codexAuthFileName)); err != nil {
		t.Fatalf("the login was deleted although its account was not recorded: %v (report %+v)", err, report)
	}
	if report.Errors == 0 {
		t.Errorf("report = %+v, want the unrecorded account counted as an error", report)
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
