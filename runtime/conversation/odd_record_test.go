package conversation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestOddCaptureStaysOpen closes records that name no conversation this version
// can read.
func TestOddCaptureStaysOpen(t *testing.T) {
	for name, change := range map[string]func(*Capture){
		"unknown kind":  func(c *Capture) { c.StateKind = "later-kind" },
		"empty kind":    func(c *Capture) { c.StateKind = "" },
		"empty path":    func(c *Capture) { c.StatePath = "" },
		"relative path": func(c *Capture) { c.StatePath = "home" },
	} {
		t.Run(name, func(t *testing.T) {
			s := NewStore(t.TempDir())
			c := codexFixture(t)
			scratch := filepath.Dir(c.StatePath)
			change(&c)
			if err := s.putLocked(Record{SessionID: "s", Capture: c, CapturedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if rec, _, err := s.Finalize("s", EndStatusEnded, "", time.Now(), time.Hour); err == nil || rec.Ended() {
				t.Errorf("ended %t, %v, want an open record and an error", rec.Ended(), err)
			}
			// The folder is kept whatever the record names: here its home is in
			// it, in the next check it is not.
			for _, dir := range []string{scratch, t.TempDir()} {
				if !s.PendingScratch("s", dir) {
					t.Errorf("the folder %s is free to delete", dir)
				}
			}
		})
	}
}

// TestRelativeStoreKeepsSavedCopy retries an end that broke off after the copy,
// in a store with a relative folder. The home is empty by then.
func TestRelativeStoreKeepsSavedCopy(t *testing.T) {
	t.Chdir(t.TempDir())
	s := NewStore("store")
	c := codexFixture(t)
	now := time.Now()
	if err := s.putLocked(Record{SessionID: "s", Capture: c, CapturedAt: now, Earlier: &EarlierCopy{}}); err != nil {
		t.Fatal(err)
	}
	saved, err := s.RetainedPath("s")
	if err != nil {
		t.Fatal(err)
	}
	if err := CopyTree(filepath.Join(c.StatePath, "sessions"), filepath.Join(saved, "sessions")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(c.StatePath, "sessions")); err != nil {
		t.Fatal(err)
	}
	if rec, _, err := s.Finalize("s", EndStatusEnded, "", now, time.Hour); err != nil || !rec.Retained || !s.RetainedReadable("s") {
		t.Errorf("retained %t, %v, want the saved copy", rec.Retained, err)
	}
}

// TestPendingScratchOtherSpelling records a home in another spelling than the
// folder that is about to be deleted.
func TestPendingScratchOtherSpelling(t *testing.T) {
	scratch := filepath.Join(t.TempDir(), "scratch")
	home := filepath.Join(scratch, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	moved, loop := t.TempDir(), filepath.Join(t.TempDir(), "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(filepath.Dir(scratch), "SCRATCH")
	_, apart := os.Stat(other)
	for _, tc := range []struct {
		name, path, resolved string
		want                 bool
	}{
		{"home in the folder", filepath.Join(other, "home"), "", true},
		{"home is the folder", other, "", true},
		{"home behind a link that moved", moved, filepath.Join(other, "home"), true},
		{"home elsewhere", moved, moved, false},
		{"home that cannot be read", moved, loop, true},
		{"home elsewhere, saved path gone", moved, filepath.Join(moved, "gone"), false},
		{"home that is gone", filepath.Join(other, "gone"), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if apart != nil && strings.Contains(tc.path+tc.resolved, other) {
				t.Skip("this volume tells upper and lower case apart")
			}
			s := NewStore(t.TempDir())
			c := Capture{Harness: HarnessCodex, ConversationID: "thread", StateKind: StateKindCodexHome, StatePath: tc.path}
			if err := s.putLocked(Record{SessionID: "s", Capture: c, ResolvedStatePath: tc.resolved, CapturedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if got := s.PendingScratch("s", scratch); got != tc.want {
				t.Errorf("pending %t, want %t", got, tc.want)
			}
		})
	}
}
