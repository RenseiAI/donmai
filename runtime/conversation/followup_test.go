package conversation

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFollowupUnmarked(t *testing.T) {
	s := NewStore(t.TempDir())
	c := codexFixture(t)
	c.Credential = Credential{Kind: CredentialKindHostLogin, Fingerprint: "example"}
	for _, id := range []string{"first", "refresh"} {
		if id == "refresh" {
			c.LaunchCredentialVersion = LaunchCredentialVersion
			if rec, err := s.Capture(id, c, time.Now()); err != nil || !rec.Credential.Known() {
				t.Fatal(err)
			}
		}
		c.LaunchCredentialVersion = 0
		if _, err := s.CaptureForRun(id, c, time.Now(), time.Time{}); err != nil {
			t.Fatal(err)
		}
		rec, _, err := s.Get(id)
		if err != nil || rec.Credential.Known() || !rec.CredentialUnverified {
			t.Error("unmarked credential verified")
		}
	}
}

// A refresh that could not verify the login does not go out with the earlier one.
func TestFollowupUnverifiedRefresh(t *testing.T) {
	c := codexFixture(t)
	store := NewStore(t.TempDir())
	if _, err := store.Capture("s", c, time.Now()); err != nil {
		t.Fatal(err)
	}
	c.Credential, c.CredentialUnverified = Credential{}, true
	rec, err := store.Capture("s", c, time.Now())
	if err != nil || rec.Credential.Known() || !rec.CredentialUnverified {
		t.Errorf("err=%v, credential known=%v, unverified=%v", err, rec.Credential.Known(), rec.CredentialUnverified)
	}
}

func TestFollowupOverrideLink(t *testing.T) {
	s := NewStore(t.TempDir())
	outside := t.TempDir()
	target := filepath.Join(outside, retentionFileName)
	writeFile(t, target, "5")
	if err := os.Symlink(outside, filepath.Join(s.Root(), "again")); err != nil {
		t.Fatal(err)
	}
	_ = s.ClearRunOverrides("again", false)
	if !exists(target) {
		t.Fatal("cleared override outside store")
	}
}
