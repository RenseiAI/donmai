package conversation

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRecoveryPublication(t *testing.T) {
	for _, mode := range []string{"late close", "legacy", "collision", "replay", "stale"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			s := NewStore(t.TempDir())
			first := time.Now().Add(-time.Hour)
			started := first
			if mode == "legacy" {
				started = time.Time{}
			}
			c := codexFixture(t)
			c.HarnessPID = 42
			c.Credential = Credential{Kind: CredentialKindHostLogin, Fingerprint: "first"}
			old, err := s.CaptureForRun("s", c, first, started)
			if err != nil {
				t.Fatal(err)
			}
			if !old.RunPublishedAt.Equal(started) {
				t.Error("publication missing")
			}
			name := ArchiveKey("s", first)
			next := codexFixture(t)
			next.Credential = Credential{}
			next.HarnessPID = 0
			published := first.Add(time.Minute)
			next.RunPublishedAt = published
			switch mode {
			case "late close":
				if _, _, err := s.Finalize("s", "", "", time.Now(), time.Hour); err != nil {
					t.Fatal(err)
				}
			case "collision":
				if _, err := s.CaptureForRun(name, next, time.Now(), published); err != nil {
					t.Fatal(err)
				}
			case "replay":
				old.SessionID = name
				if err := s.putLocked(old); err != nil {
					t.Fatal(err)
				}
			case "stale":
				if _, err := s.CaptureForRun("s", next, time.Now(), first.Add(-time.Minute)); err == nil {
					t.Error("accepted stale capture")
				}
				return
			}
			got, err := s.CaptureForRun("s", next, time.Now(), published)
			if mode == "collision" {
				prior, _, _ := s.Get("s")
				other, _, _ := s.Get(name)
				if err == nil || prior.StatePath != c.StatePath || other.StatePath != next.StatePath {
					t.Error("overwrote collision")
				}
				return
			}
			if err != nil || got.HarnessPID != 0 || got.Credential.Known() || !got.RunPublishedAt.Equal(published) {
				t.Fatalf("replacement not fresh: %v", err)
			}
			if mode == "late close" {
				return
			}
			if _, found, err := s.Finalize(name, "", "", time.Now(), time.Hour); err != nil || !found || !s.RetainedReadable(name) {
				t.Fatalf("missing archive: %v", err)
			}
			if _, err := s.Sweep(time.Now().Add(2*time.Hour), time.Hour, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(s.Root(), name)); !os.IsNotExist(err) {
				t.Error("archive did not expire")
			}
		})
	}
}

func TestRecoveryArchiveDestination(t *testing.T) {
	for _, mode := range []string{"link", "staged", "interrupted"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			s := NewStore(t.TempDir())
			first := time.Now().Add(-time.Hour)
			old := codexFixture(t)
			if _, err := s.CaptureForRun("s", old, first, first); err != nil {
				t.Fatal(err)
			}
			name := ArchiveKey("s", first)
			dir := filepath.Join(s.Root(), name)
			switch mode {
			case "link":
				if err := os.Symlink(t.TempDir(), dir); err != nil {
					t.Fatal(err)
				}
			case "staged":
				writeFile(t, filepath.Join(dir, "staged", "turn"), "another session")
			case "interrupted":
				writeFile(t, filepath.Join(dir, ".record-interrupted"), "partial")
			}
			now := time.Now()
			next := codexFixture(t)
			next.RunPublishedAt = now
			_, err := s.CaptureForRun("s", next, now, now)
			if mode == "interrupted" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			rec, found, readErr := s.Get("s")
			if err == nil || readErr != nil || !found || rec.StatePath != old.StatePath {
				t.Error("replaced an open run without a safe destination")
			}
			if _, err := os.Stat(filepath.Join(dir, "record.json")); !os.IsNotExist(err) {
				t.Error("published in another directory")
			}
		})
	}
}

func TestRecoveryLegacyBoundary(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	s := NewStore(t.TempDir())
	c := codexFixture(t)
	first := time.Now().Add(-time.Hour)
	if err := s.putLocked(Record{SessionID: "s", Capture: c, CapturedAt: first}); err != nil {
		t.Fatal(err)
	}
	c.ConversationID = "another"
	c.RunPublishedAt = time.Now()
	if _, err := s.CaptureForRun("s", c, time.Now(), c.RunPublishedAt); err != nil {
		t.Fatal(err)
	}
	if rec, ok, err := s.Get(ArchiveKey("s", first)); err != nil || !ok || rec.OriginalSessionID != "s" || !s.PendingScratch("s", c.StatePath) {
		t.Error("legacy thread overwritten")
	}
	started := time.Now()
	c.RunPublishedAt = time.Time{}
	if _, err := s.CaptureForRun("s", c, time.Now(), started); err == nil {
		t.Error("accepted worker across publication boundary")
	}
}

// TestRecoveryRunKeepsItsHome reports a run twice through a link that leads
// somewhere else, or nowhere, the second time.
func TestRecoveryRunKeepsItsHome(t *testing.T) {
	for _, gone := range []bool{false, true} {
		t.Run(fmt.Sprintf("gone=%t", gone), func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			s := NewStore(t.TempDir())
			own, foreign := codexFixture(t), codexFixture(t)
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(own.StatePath, link); err != nil {
				t.Fatal(err)
			}
			c := own
			c.StatePath = link
			c.CredentialFiles = []string{filepath.Join(link, "auth.json")}
			c.RunPublishedAt = time.Now()
			first, err := s.CaptureForRun("s", c, time.Now(), c.RunPublishedAt)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if !gone {
				if err := os.Symlink(foreign.StatePath, link); err != nil {
					t.Fatal(err)
				}
			}
			second, err := s.CaptureForRun("s", c, time.Now(), c.RunPublishedAt)
			if err != nil || second.ResolvedStatePath != first.ResolvedStatePath {
				t.Fatalf("home after the second report = %q, %v, want %q", second.ResolvedStatePath, err, first.ResolvedStatePath)
			}
			if !gone {
				// Another conversation of the same run has a home of its own.
				other := NewStore(t.TempDir())
				if _, err := other.CaptureForRun("s", own, time.Now(), c.RunPublishedAt); err != nil {
					t.Fatal(err)
				}
				next := foreign
				next.ConversationID, next.RunPublishedAt = "another", c.RunPublishedAt
				rec, err := other.CaptureForRun("s", next, time.Now(), c.RunPublishedAt)
				if err != nil || rec.ResolvedStatePath == first.ResolvedStatePath {
					t.Errorf("home of another conversation = %q, %v", rec.ResolvedStatePath, err)
				}
			}
			rec, _, err := s.Finalize("s", EndStatusEnded, "", time.Now(), time.Hour)
			if err != nil || !rec.Ended() || !s.RetainedReadable("s") {
				t.Fatalf("end = %+v, %v", rec, err)
			}
			if _, err := os.Stat(own.CredentialFiles[0]); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("login file of the run stays: %v", err)
			}
			if _, err := os.Stat(foreign.CredentialFiles[0]); err != nil {
				t.Errorf("login file of another folder: %v", err)
			}
			if gone {
				return
			}
			// Only the same run keeps the home. The next one is where the link leads.
			c.RunPublishedAt = time.Now()
			next, err := s.CaptureForRun("s", c, time.Now(), c.RunPublishedAt)
			if err != nil || next.ResolvedStatePath == first.ResolvedStatePath {
				t.Errorf("home of the next run = %q, %v", next.ResolvedStatePath, err)
			}
		})
	}
}

// TestRecoveryReportWithoutTime covers older workers, which never send the
// publication time of their run.
func TestRecoveryReportWithoutTime(t *testing.T) {
	for _, begin := range []string{"no record", "released record"} {
		t.Run(begin, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			s := NewStore(t.TempDir())
			c := codexFixture(t)
			started := time.Now()
			if begin == "released record" {
				if err := s.putLocked(Record{SessionID: "s", Capture: c, CapturedAt: started.Add(-time.Minute)}); err != nil {
					t.Fatal(err)
				}
			}
			another := c
			another.ConversationID = "another"
			if begin == "released record" {
				if _, err := s.CaptureForRun("s", another, time.Now(), started); err == nil {
					t.Error("another conversation without a time replaced a released record")
				}
			}
			for i := range 3 {
				if _, err := s.CaptureForRun("s", c, time.Now(), started); err != nil {
					t.Fatalf("report %d refused: %v", i+1, err)
				}
			}
			if _, err := s.CaptureForRun("s", another, time.Now(), started); err == nil {
				t.Error("accepted another conversation without a time")
			}
			next := time.Now()
			if _, err := s.CaptureForRun("s", c, time.Now(), next); err == nil {
				t.Error("a report without a time crossed to the next run")
			}
			c.RunPublishedAt = next
			if _, err := s.CaptureForRun("s", c, time.Now(), next); err != nil {
				t.Fatal(err)
			}
			c.RunPublishedAt = time.Time{}
			if _, err := s.CaptureForRun("s", c, time.Now(), next); err == nil {
				t.Error("accepted a report without a time for a run that has one")
			}
		})
	}
}

func TestRecoveryIncompleteClaudeCopy(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	for _, part := range []string{"project", "sidechain"} {
		t.Run(part, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			s := NewStore(t.TempDir())
			c := claudeFixture(t)
			now := time.Now()
			if _, err := s.Capture("session", c, now); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(c.StatePath, "projects", "-old-cwd")
			if part == "sidechain" {
				dir = filepath.Join(dir, c.ConversationID)
			}
			info, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0); err != nil {
				t.Fatal(err)
			}
			_, _, copyErr := s.Finalize("session", EndStatusEnded, "", now, time.Hour)
			if err := os.Chmod(dir, info.Mode().Perm()); err != nil {
				t.Fatal(err)
			}
			rec, found, err := s.Get("session")
			if err != nil || !found || rec.Ended() || copyErr == nil {
				t.Fatal("incomplete file list sealed the run")
			}
			rec, _, err = s.Finalize("session", EndStatusEnded, "", now, time.Hour)
			if err != nil || rec.RetainedFiles != 2 {
				t.Fatalf("retry retained %d files: %v", rec.RetainedFiles, err)
			}
		})
	}
}

// TestRecoveryOtherClaudeProject saves a conversation although another project
// folder of the same Claude home cannot be read.
func TestRecoveryOtherClaudeProject(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	for _, name := range []string{"-a-before", "-z-after"} {
		t.Run(name, func(t *testing.T) {
			s := NewStore(t.TempDir())
			c := claudeFixture(t)
			other := filepath.Join(c.StatePath, "projects", name)
			if err := os.MkdirAll(other, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(other, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(other, 0o700) }) //nolint:gosec // G302: directory in t.TempDir()
			now := time.Now()
			if _, err := s.Capture("session", c, now); err != nil {
				t.Fatal(err)
			}
			rec, _, err := s.Finalize("session", EndStatusEnded, "", now, time.Hour)
			if err != nil || !rec.Ended() || rec.RetainedFiles != 2 {
				t.Fatalf("ended=%t, %d files, %v", rec.Ended(), rec.RetainedFiles, err)
			}
		})
	}
}

// TestRecoveryClaudeHomeNotYetCreated accepts the first report of a Claude
// session whose home appears later, and keeps one record for the run.
func TestRecoveryClaudeHomeNotYetCreated(t *testing.T) {
	s := NewStore(t.TempDir())
	c := claudeFixture(t)
	link := filepath.Join(t.TempDir(), "home")
	target := c.StatePath
	c.StatePath = link
	at := time.Now().Add(-time.Minute)
	c.RunPublishedAt = at
	if _, err := s.CaptureForRun("session", c, at.Add(time.Second), at); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CaptureForRun("session", c, at.Add(2*time.Second), at); err != nil {
		t.Fatal(err)
	}
	open, err := s.Unended()
	if err != nil || len(open) != 1 {
		t.Fatalf("%d open records, %v, want 1", len(open), err)
	}
	rec, _, err := s.Finalize("session", EndStatusEnded, "", time.Now(), time.Hour)
	if err != nil || rec.RetainedFiles != 2 {
		t.Fatalf("%d files, %v", rec.RetainedFiles, err)
	}
}

// TestRecoveryReleasedRecord covers records of released versions, which carry no
// resolved path, when their state folder cannot be resolved any more.
func TestRecoveryReleasedRecord(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		ended, unreadable, refuse bool
	}{
		{name: "ended, folder gone", ended: true},
		{name: "ended, folder unreadable", ended: true, unreadable: true},
		{name: "open, folder gone"},
		{name: "open, folder unreadable", unreadable: true, refuse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unreadable && os.Geteuid() == 0 {
				t.Skip("root bypasses directory permissions")
			}
			t.Setenv("TMPDIR", t.TempDir())
			s := NewStore(t.TempDir())
			first := time.Now().Add(-time.Hour)
			old := Record{SessionID: "s", Capture: codexFixture(t), CapturedAt: first}
			if tc.ended {
				ended := first.Add(time.Minute)
				old.EndedAt, old.EndStatus = &ended, EndStatusEnded
			}
			if err := s.putLocked(old); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(s.Root(), "s", recordFileName)
			before, err := os.ReadFile(path) //nolint:gosec // G304: a path below this test's own store
			if err != nil {
				t.Fatal(err)
			}
			if tc.unreadable {
				parent := filepath.Dir(old.StatePath)
				if err := os.Chmod(parent, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(parent, 0o700) }) //nolint:gosec // G302: restores a directory
			} else if err := os.RemoveAll(old.StatePath); err != nil {
				t.Fatal(err)
			}

			next := codexFixture(t)
			next.RunPublishedAt = time.Now()
			rec, err := s.CaptureForRun("s", next, time.Now(), next.RunPublishedAt)
			archive, archived, archiveErr := s.Get(ArchiveKey("s", first))
			if archiveErr != nil {
				t.Fatal(archiveErr)
			}
			if tc.refuse {
				after, readErr := os.ReadFile(path) //nolint:gosec // G304: as above
				entries, listErr := os.ReadDir(s.Root())
				if err == nil || readErr != nil || listErr != nil || string(after) != string(before) || archived || len(entries) != 1 {
					t.Fatalf("report = %v, archived = %v, store holds %d entries", err, archived, len(entries))
				}
				return
			}
			if err != nil {
				t.Fatalf("report refused: %v", err)
			}
			if rec.Ended() || rec.StatePath != next.StatePath {
				t.Errorf("record = %+v, want the new run", rec)
			}
			// Only a run without an end still has something to recover.
			if archived == tc.ended {
				t.Errorf("archived = %v", archived)
			}
			if archived && (archive.OriginalSessionID != "s" || archive.StatePath != old.StatePath || archive.Ended()) {
				t.Errorf("archive = %+v, want the old run", archive)
			}
			// The next report of the same run is a refresh.
			if _, err := s.CaptureForRun("s", next, time.Now(), next.RunPublishedAt); err != nil {
				t.Errorf("second report refused: %v", err)
			}
		})
	}
}

// TestRecoveryEvidence asks for each observation of a session whether it was
// recorded for a run that was captured at minute 10.
func TestRecoveryEvidence(t *testing.T) {
	at := func(minute int) time.Time {
		return time.Unix(1_700_000_000, 0).Add(time.Duration(minute) * time.Minute)
	}
	timed := Record{Capture: Capture{ConversationID: "own", RunPublishedAt: at(9)}, CapturedAt: at(10)}
	untimed, archived, carried := timed, timed, timed
	untimed.RunPublishedAt = time.Time{}
	archived.SupersededAt = at(20)
	carried.RunPublishedAt = at(15) // a released version kept the capture time of the run before
	for _, tc := range []struct {
		name string
		run  Record
		seen Evidence
		want bool
	}{
		{"nothing known", timed, Evidence{}, true},
		{"process ran at the capture", timed, Evidence{Started: at(9), Observed: at(30), ConversationID: "own"}, true},
		{"seen at the capture itself", timed, Evidence{Observed: at(10)}, true},
		{"seen before the publication", timed, Evidence{Observed: at(8)}, false},
		{"untimed, seen before the capture", untimed, Evidence{Observed: at(9)}, false},
		{"process started later", timed, Evidence{Started: at(11), Observed: at(12)}, false},
		{"names another conversation", timed, Evidence{Started: at(9), Observed: at(12), ConversationID: "other"}, false},
		{"untimed, process ran at the capture", untimed, Evidence{Started: at(1), Observed: at(12)}, true},
		{"untimed, began before the capture", untimed, Evidence{Started: at(9)}, true},
		{"untimed, began later", untimed, Evidence{Started: at(11)}, false},
		{"archived, seen before the next run", archived, Evidence{Observed: at(19)}, true},
		{"archived, seen after the next run began", archived, Evidence{Observed: at(20)}, false},
		{"carried over, seen in the run before", carried, Evidence{Started: at(9), Observed: at(14)}, false},
		{"carried over, process of this run", carried, Evidence{Started: at(16), Observed: at(17)}, true},
	} {
		if got := tc.run.Owns(tc.seen); got != tc.want {
			t.Errorf("%s: %t, want %t", tc.name, got, tc.want)
		}
	}
}

// TestRecoveryUntimedRecord reports the conversation and folder of an open
// record that carries no publication time.
func TestRecoveryUntimedRecord(t *testing.T) {
	month, week := 30*24*time.Hour, 7*24*time.Hour
	for _, tc := range []struct {
		name         string
		later, timed bool // the run of the report began after the capture, and the report says when
		org          string
	}{
		{name: "same run", timed: true},
		{name: "same run without a time"},
		{name: "later run", later: true, timed: true},
		{name: "later run without a time", later: true},
		{name: "later run with an organization", later: true, timed: true, org: "org"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			s := NewStore(t.TempDir())
			c := codexFixture(t)
			c.HarnessPID = 42
			first := time.Now().Add(-time.Hour)
			if err := s.putLocked(Record{SessionID: "s", Capture: c, CapturedAt: first, RunRetention: &month}); err != nil {
				t.Fatal(err)
			}
			started := first.Add(-time.Minute)
			if tc.later {
				started = first.Add(time.Minute)
			}
			c.HarnessPID, c.OrganizationID = 0, tc.org
			if tc.timed {
				c.RunPublishedAt = started
			}
			for i := range 2 {
				rec, err := s.CaptureWithRetention("s", c, time.Now(), started, &week)
				if err != nil {
					t.Fatalf("report %d: %v", i+1, err)
				}
				wantPID, wantPeriod := 42, month
				if tc.later {
					wantPID, wantPeriod = 0, week
				}
				if rec.HarnessPID != wantPID || *rec.RunRetention != wantPeriod || rec.CapturedAt.Equal(first) == tc.later || rec.OrganizationID != tc.org {
					t.Errorf("report %d: process %d, period %v, captured %v, organization %q", i+1, rec.HarnessPID, *rec.RunRetention, rec.CapturedAt, rec.OrganizationID)
				}
			}
			// One copy covers both runs.
			if open, err := s.Unended(); err != nil || len(open) != 1 {
				t.Errorf("%d open records, %v, want one", len(open), err)
			}
		})
	}
}

// TestRecoveryRunOrganization lets a later run name an organization that the
// open run before it did not know, and refuses any other change.
func TestRecoveryRunOrganization(t *testing.T) {
	for _, tc := range []struct {
		name, before string
		ended, want  bool
	}{
		{name: "open, unknown", want: true},
		{name: "open, another", before: "another"},
		{name: "ended, unknown", ended: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			s := NewStore(t.TempDir())
			c := codexFixture(t)
			c.OrganizationID, c.RunPublishedAt = tc.before, time.Now()
			if _, err := s.CaptureForRun("s", c, time.Now(), c.RunPublishedAt); err != nil {
				t.Fatal(err)
			}
			if tc.ended {
				if _, _, err := s.Finalize("s", EndStatusEnded, "", time.Now(), time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			c.OrganizationID, c.RunPublishedAt = "org", time.Now()
			if _, err := s.CaptureForRun("s", c, time.Now(), c.RunPublishedAt); (err == nil) != tc.want {
				t.Errorf("later run: %v, want accepted = %t", err, tc.want)
			}
		})
	}
}

// TestRecoveryKeptPeriod offers the session's setting to runs that must not
// take it: one has a period of its own, the other has ended.
func TestRecoveryKeptPeriod(t *testing.T) {
	for _, ended := range []bool{false, true} {
		t.Run(fmt.Sprintf("ended=%t", ended), func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			s := NewStore(t.TempDir())
			month := 30 * 24 * time.Hour
			own := &month
			if ended {
				own = nil
			}
			if _, err := s.CaptureWithRetention("s", codexFixture(t), time.Now(), time.Time{}, own); err != nil {
				t.Fatal(err)
			}
			if ended {
				if _, _, err := s.Finalize("s", EndStatusEnded, "", time.Now(), month); err != nil {
					t.Fatal(err)
				}
			}
			for _, lost := range []bool{false, true} {
				if err := s.KeepRetention("s", time.Hour, lost); err != nil {
					t.Fatal(err)
				}
				rec, _, err := s.Get("s")
				if err != nil || rec.RunRetentionLost || (rec.RunRetention == nil) != ended || !ended && *rec.RunRetention != month {
					t.Errorf("lost=%t: period %v, lost %t, %v", lost, rec.RunRetention, rec.RunRetentionLost, err)
				}
			}
		})
	}
}

// TestRecoveryTwoConversationsOfOneRun gives both the end of their run, also
// when the second report names no organization.
func TestRecoveryTwoConversationsOfOneRun(t *testing.T) {
	for _, org := range []string{"org", ""} {
		t.Run("org="+org, func(t *testing.T) {
			s := NewStore(t.TempDir())
			at := time.Now().Add(-time.Hour)
			for i, id := range []string{"one", "two"} {
				c := codexFixture(t)
				c.ConversationID, c.OrganizationID, c.RunPublishedAt = id, "org", at
				if i == 1 {
					c.OrganizationID = org
				}
				if _, err := s.CaptureForRun("s", c, at.Add(time.Duration(i+1)*time.Minute), at); err != nil {
					t.Fatal(err)
				}
			}
			open, err := s.Unended()
			if err != nil || len(open) != 2 {
				t.Fatalf("%d open records, %v, want 2", len(open), err)
			}
			for _, rec := range open {
				if !rec.Owns(Evidence{Observed: time.Now()}) || rec.OrganizationID != "org" {
					t.Errorf("%s: %+v", rec.ConversationID, rec)
				}
			}
		})
	}
}

// TestRecoveryUntimedHome repeats a report when neither side knows a time and
// the link it names is gone or leads somewhere else.
func TestRecoveryUntimedHome(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprintf("moved=%t", moved), func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			s := NewStore(t.TempDir())
			c := codexFixture(t)
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(c.StatePath, link); err != nil {
				t.Fatal(err)
			}
			c.StatePath = link
			c.CredentialFiles = []string{filepath.Join(link, "auth.json")}
			first, err := s.Capture("s", c, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if moved {
				if err := os.Symlink(codexFixture(t).StatePath, link); err != nil {
					t.Fatal(err)
				}
			}
			again, err := s.Capture("s", c, time.Now())
			if err != nil || again.ResolvedStatePath != first.ResolvedStatePath {
				t.Errorf("home = %q, %v, want %q", again.ResolvedStatePath, err, first.ResolvedStatePath)
			}
			// Another spelling is no repetition and must lead somewhere itself.
			c.StatePath = link + "-other"
			c.CredentialFiles = nil
			if _, err := s.Capture("s", c, time.Now()); err == nil {
				t.Error("accepted a folder that does not exist")
			}
		})
	}
}

func TestSweepResumeOverwrite(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	s := NewStore(t.TempDir())
	put := func(pred string) {
		if err := s.PutResumeOutcome("succ", ResumeOutcome{PredecessorSessionID: pred}); err != nil {
			t.Fatal(err)
		}
	}
	put("old")
	removed, err := s.Sweep(time.Now().Add(2*time.Hour), time.Hour, func(string, string) bool {
		put("replacement")
		return false
	})
	if err != nil {
		t.Fatal(err)
	}
	if out, ok := s.ResumeOutcomeOf("succ"); !ok || out.PredecessorSessionID != "replacement" || len(removed) != 0 {
		t.Error("lost in-place resume update")
	}
}
