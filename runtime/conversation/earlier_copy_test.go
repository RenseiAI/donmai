package conversation

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const day = 24 * time.Hour

var bothHarnesses = []string{HarnessCodex, HarnessClaude}

// copyRuns plays runs of one session s that report the same conversation.
type copyRuns struct {
	*Store
	t *testing.T
	// harness is the one all runs use, start the first report and end the first
	// run's end.
	harness    string
	start, end time.Time
}

func newCopyRuns(t *testing.T, harness string) copyRuns {
	start := time.Now().Add(-40 * day)
	return copyRuns{NewStore(t.TempDir()), t, harness, start, start.Add(time.Minute)}
}

func (r copyRuns) capture() Capture {
	if r.harness != HarnessClaude {
		return codexFixture(r.t)
	}
	c := claudeFixture(r.t)
	c.LaunchCredentialVersion, c.Credential = LaunchCredentialVersion, Credential{Kind: CredentialKindHostLogin, Fingerprint: "f"}
	return c
}

func (r copyRuns) transcript() string {
	if r.harness == HarnessClaude {
		return "projects/-old-cwd/conv-1.jsonl"
	}
	return "sessions/2026/12/17/rollout-2026-12-17T00-00-00-thread-1.jsonl"
}

func (r copyRuns) report(c Capture, at time.Time, period *time.Duration) {
	r.t.Helper()
	c.RunPublishedAt = at
	if _, err := r.CaptureWithRetention("s", c, at, at, period); err != nil {
		r.t.Fatal(err)
	}
}

func (r copyRuns) finish(at time.Time) Record {
	r.t.Helper()
	rec, found, err := r.FinalizeWith("s", FinalizeOptions{Status: EndStatusEnded, EndedAt: at, Retention: 30 * day, Now: at})
	if err != nil || !found {
		r.t.Fatalf("end: %v, found %v", err, found)
	}
	return rec
}

// first plays a whole first run that keeps its copy for period.
func (r copyRuns) first(period time.Duration) {
	r.t.Helper()
	r.report(r.capture(), r.start, &period)
	r.finish(r.end)
	if r.saved() == "" {
		r.t.Fatal("the first run saved nothing")
	}
}

// edit changes the stored record the way a crash or an older version left it.
func (r copyRuns) edit(change func(*Record)) {
	r.t.Helper()
	rec, _, err := r.Get("s")
	if err == nil {
		change(&rec)
		err = r.putLocked(rec)
	}
	if err != nil {
		r.t.Fatal(err)
	}
}

func (r copyRuns) path(name string) string { return filepath.Join(r.Root(), "s", name) }

// saved is the transcript in the session's own copy, "" without one.
func (r copyRuns) saved() string {
	raw, _ := os.ReadFile(filepath.Join(r.path("state"), r.transcript())) //nolint:gosec // G304: test path
	return string(raw)
}

// block makes the saved copy unreadable for every user, until the returned
// function is called. The time of its folder stays as it was.
func (r copyRuns) block() (restore func()) {
	r.t.Helper()
	top, _, _ := strings.Cut(r.transcript(), "/")
	state := r.path("state")
	folder, aside := filepath.Join(state, top), filepath.Join(r.t.TempDir(), "aside")
	info, err := os.Stat(state)
	if err != nil {
		r.t.Fatal(err)
	}
	do := func(errs ...error) {
		r.t.Helper()
		if err := errors.Join(append(errs, os.Chtimes(state, time.Time{}, info.ModTime()))...); err != nil {
			r.t.Fatal(err)
		}
	}
	do(os.Rename(folder, aside), os.Symlink(folder, folder))
	return func() { do(os.Remove(folder), os.Rename(aside, folder)) }
}

func loseHome(c Capture) { _ = os.RemoveAll(c.StatePath) }

// reopen is a run that died after copying, before its record said so.
func reopen(rec *Record) {
	rec.EndedAt, rec.RetainUntil, rec.Retained, rec.RetainedFiles, rec.EndStatus = nil, nil, false, 0, ""
}

func fromEarlierRun(rec Record) bool { return rec.Earlier != nil && !rec.Earlier.Until.IsZero() }

// The second run of a conversation ends a day after the first one and leaves no
// conversation of its own.
func TestEarlierCopyStays(t *testing.T) {
	a, b := Credential{Kind: "api-key", Fingerprint: "a"}, Credential{Kind: "api-key", Fingerprint: "b"}
	for _, harness := range bothHarnesses {
		for _, tc := range []struct {
			name          string
			first, second time.Duration
			accounts      [2]Credential
			lose          func(Capture, string)
			keep          bool
			days          int // the deadline, in days after the first end
		}{
			{name: "home gone", first: 30 * day, second: 30 * day, accounts: [2]Credential{a, a}, keep: true, days: 30},
			{name: "home empty", first: 30 * day, second: 30 * day, accounts: [2]Credential{a, a}, keep: true, days: 30, lose: func(c Capture, _ string) {
				_ = os.RemoveAll(filepath.Join(c.StatePath, "sessions"))
				_ = os.RemoveAll(filepath.Join(c.StatePath, "projects"))
			}},
			{name: "transcript gone", first: 30 * day, second: 30 * day, accounts: [2]Credential{a, a}, keep: true, days: 30, lose: func(c Capture, transcript string) {
				_ = os.Remove(filepath.Join(c.StatePath, transcript))
			}},
			{name: "shorter period", first: 30 * day, second: day, accounts: [2]Credential{a, a}, keep: true, days: 2},
			{name: "keep nothing", first: 30 * day, second: 0, accounts: [2]Credential{a, a}, keep: true, days: 1},
			{name: "deadline passed", first: 0, second: 30 * day, accounts: [2]Credential{a, a}, days: 31},
			{name: "other account", first: 30 * day, second: 30 * day, accounts: [2]Credential{a, b}, days: 31},
			{name: "first account unknown", first: 30 * day, second: 30 * day, accounts: [2]Credential{{}, a}, days: 31},
			{name: "second account unknown", first: 30 * day, second: 30 * day, accounts: [2]Credential{a, {}}, days: 31},
			{name: "both accounts unknown", first: 30 * day, second: 30 * day, days: 31},
		} {
			t.Run(harness+"/"+tc.name, func(t *testing.T) {
				r := newCopyRuns(t, harness)
				c := r.capture()
				c.Credential, c.CredentialFiles = tc.accounts[0], nil
				r.report(c, r.start, &tc.first)
				r.finish(r.end)
				c = r.capture()
				c.Credential, c.CredentialFiles = tc.accounts[1], nil
				r.report(c, r.start.Add(day), &tc.second)
				if tc.lose == nil {
					loseHome(c)
				} else {
					tc.lose(c, r.transcript())
				}
				open, _, _ := r.Get("s")
				preview, _ := r.PreviewRetained(open, r.end.Add(day))
				rec := r.finish(r.end.Add(day))
				if kept := r.saved() != ""; kept != tc.keep || rec.Retained != tc.keep || preview != tc.keep || fromEarlierRun(rec) != tc.keep {
					t.Errorf("kept %v, preview %v, record %+v; want %v", kept, preview, rec, tc.keep)
				}
				if want := r.end.Add(time.Duration(tc.days) * day); !rec.RetainUntil.Equal(want) {
					t.Errorf("deadline %v, want %v", rec.RetainUntil, want)
				}
				if _, err := r.Sweep(*rec.RetainUntil, 30*day, nil); err != nil || exists(r.path("")) {
					t.Errorf("left after the deadline (%v)", err)
				}
			})
		}
	}
}

// What a second run reports or leaves itself replaces the copy, as before.
func TestEarlierCopyIsReplaced(t *testing.T) {
	month := 30 * day
	for _, tc := range []struct {
		name, harness string
		change        func(*Capture, string)
		files         int
		saved         string
	}{
		{"another conversation", HarnessCodex, func(c *Capture, _ string) { c.ConversationID = "other" }, 1, ""},
		{"another conversation without files", HarnessCodex, func(c *Capture, _ string) { c.ConversationID = "nowhere" }, 0, ""},
		{"own shorter files", HarnessCodex, func(c *Capture, transcript string) {
			_ = os.WriteFile(filepath.Join(c.StatePath, transcript), []byte("short"), 0o600)
		}, 1, "short"},
		{"side files of another account", HarnessClaude, func(c *Capture, transcript string) {
			c.Credential.Fingerprint = "other"
			_ = os.Remove(filepath.Join(c.StatePath, transcript))
		}, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCopyRuns(t, tc.harness)
			r.first(month)
			c := r.capture()
			tc.change(&c, r.transcript())
			r.report(c, r.start.Add(day), &month)
			rec := r.finish(r.end.Add(day))
			if r.saved() != tc.saved || rec.RetainedFiles != tc.files || fromEarlierRun(rec) || !rec.RetainUntil.Equal(r.end.Add(day+month)) {
				t.Errorf("saved %q, record %+v", r.saved(), rec)
			}
		})
	}
	t.Run("unreadable home", func(t *testing.T) {
		r := newCopyRuns(t, HarnessCodex)
		r.first(month)
		c := r.capture()
		r.report(c, r.start.Add(day), &month)
		sessions := filepath.Join(c.StatePath, "sessions")
		if err := os.RemoveAll(sessions); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(sessions, sessions); err != nil { // fails to read for every user
			t.Fatal(err)
		}
		rec, _, err := r.Finalize("s", EndStatusEnded, "", r.end.Add(day), month)
		if err == nil || rec.Ended() || r.saved() == "" {
			t.Errorf("error %v, ended %v, saved %q", err, rec.Ended(), r.saved())
		}
	})
}

// Publishing the second run's own copy breaks off. Whose copy state/ holds is
// unknown then, so a third run does not take it for the first one's.
func TestEarlierCopyAfterInterruptedPublication(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	month := 30 * day
	r := newCopyRuns(t, HarnessCodex)
	r.first(month)
	c := r.capture()
	c.Credential.Fingerprint = "other"
	r.report(c, r.start.Add(day), &month)
	writeFile(t, r.path("state.old/stuck/x"), "x") // the old copy cannot move here
	lock := func(mode os.FileMode) error { return os.Chmod(r.path("state.old/stuck"), mode) }
	t.Cleanup(func() { _ = lock(0o700) })
	if err := lock(0o500); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Finalize("s", EndStatusEnded, "", r.end.Add(day), month); err == nil {
		t.Fatal("the publication did not break off")
	}
	rec, _, err := r.Get("s")
	if err != nil || rec.Ended() || rec.Earlier != nil {
		t.Fatalf("record %+v, %v; want it open and without the entry", rec, err)
	}
	third := r.capture()
	r.report(third, r.start.Add(2*day), &month)
	loseHome(third)
	if err := lock(0o700); err != nil {
		t.Fatal(err)
	}
	if rec = r.finish(r.end.Add(2 * day)); rec.Retained || r.saved() != "" {
		t.Errorf("the third run has a copy of unknown origin: %+v", rec)
	}
}

// The save before the swap fails: the copy of the first run stays in place.
func TestEarlierCopyFailedSave(t *testing.T) {
	month := 30 * day
	r := newCopyRuns(t, HarnessCodex)
	r.first(month)
	c := r.capture()
	writeFile(t, filepath.Join(c.StatePath, r.transcript()), "second")
	r.report(c, r.start.Add(day), &month)
	rec, _, _ := r.Get("s")
	rec.CapturedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) // no record can hold this year
	if _, _, err := r.retainLocked(rec, r.end.Add(day)); err == nil || r.saved() == "second" {
		t.Errorf("saved %q, %v; want the first copy and an error", r.saved(), err)
	}
}

// An older version replaces the copy for the second run, another account's, and
// dies before it writes the record. The entry still names the first run.
func TestEarlierCopyReplacedByOlderVersion(t *testing.T) {
	month := 30 * day
	for _, second := range []string{"other", "f"} {
		r := newCopyRuns(t, HarnessCodex)
		r.first(month)
		c := r.capture()
		c.Credential.Fingerprint = second
		r.report(c, r.start.Add(day), &month)
		if open, _, _ := r.Get("s"); !fromEarlierRun(open) {
			t.Fatalf("no entry for the first copy: %+v", open)
		}
		if err := errors.Join(os.RemoveAll(r.path("state")), CopyTree(c.StatePath, r.path("state")), os.Chtimes(r.path("state"), time.Time{}, r.end.Add(day))); err != nil {
			t.Fatal(err)
		}
		// The pass at the first deadline leaves a copy that is not the first run's.
		if _, err := r.Sweep(r.end.Add(month), month, nil); err != nil || r.saved() == "" {
			t.Errorf("the pass took the second copy: %v", err)
		}
		third := r.capture()
		r.report(third, r.start.Add(2*day), &month)
		loseHome(third)
		open, _, _ := r.Get("s")
		preview, _ := r.PreviewRetained(open, r.end.Add(2*day))
		if rec := r.finish(r.end.Add(2 * day)); preview || rec.Retained || r.saved() != "" {
			t.Errorf("the third run has the copy of the second: preview %v, %+v", preview, rec)
		}
	}
}

// Both runs name the organization, or only the second one does. The first run
// ended, or died after copying.
func TestEarlierCopyOrganization(t *testing.T) {
	month := 30 * day
	for _, interrupted := range []bool{false, true} {
		for _, first := range []string{"org", ""} {
			r := newCopyRuns(t, HarnessCodex)
			c := r.capture()
			c.OrganizationID = first
			r.report(c, r.start, &month)
			r.finish(r.end)
			if interrupted {
				r.edit(reopen)
			}
			c = r.capture()
			c.OrganizationID = first
			r.report(c, r.start.Add(day), &month)
			c.OrganizationID = "org"
			r.report(c, r.start.Add(day), &month)
			loseHome(c)
			rec := r.finish(r.end.Add(day))
			if keep := first == "org"; rec.Retained != keep || (r.saved() != "") != keep || rec.OrganizationID != "org" {
				t.Errorf("interrupted %v, first organization %q: saved %q, record %+v", interrupted, first, r.saved(), rec)
			}
		}
	}
}

// What the saved copy holds decides too.
func TestEarlierCopyUnusable(t *testing.T) {
	month := 30 * day
	r := newCopyRuns(t, HarnessClaude)
	r.first(month)
	c := r.capture()
	r.report(c, r.start.Add(day), &month)
	loseHome(c)
	restore := r.block()
	rec, _, err := r.Finalize("s", EndStatusEnded, "", r.end.Add(day), month)
	if err == nil || rec.Ended() {
		t.Errorf("unreadable copy: ended %v, %v; want the run open", rec.Ended(), err)
	}
	restore()
	// The transcript is gone. A side file deeper down has its name.
	transcript := filepath.Join(r.path("state"), r.transcript())
	writeFile(t, filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents", filepath.Base(transcript)), "side")
	if err := os.Remove(transcript); err != nil {
		t.Fatal(err)
	}
	if rec = r.finish(r.end.Add(day)); rec.Retained {
		t.Errorf("side files alone stay as a conversation: %+v", rec)
	}
}

// The second run of three never ends. Its archive does not claim the copy.
func TestEarlierCopyThirdRun(t *testing.T) {
	month := 30 * day
	for _, files := range []int{0, 1} {
		r := newCopyRuns(t, HarnessCodex)
		r.first(month)
		second, third := r.capture(), r.capture()
		r.report(second, r.start.Add(day), &month)
		r.report(third, r.start.Add(2*day), &month)
		if files == 0 {
			loseHome(second)
		}
		loseHome(third)
		rec := r.finish(r.end.Add(2 * day))
		if r.saved() == "" || !rec.RetainUntil.Equal(r.end.Add(month)) {
			t.Errorf("saved %q until %v", r.saved(), rec.RetainUntil)
		}
		open, err := r.Unended()
		if err != nil || len(open) != 1 {
			t.Fatalf("open runs: %v, %v", open, err)
		}
		if open[0].Earlier == nil || fromEarlierRun(open[0]) {
			t.Errorf("the archive has the entry %+v", open[0].Earlier)
		}
		got, _, err := r.Finalize(open[0].SessionID, EndStatusFailed, "", r.end.Add(2*day), month)
		if err != nil || got.RetainedFiles != files || fromEarlierRun(got) {
			t.Errorf("archive %+v, %v", got, err)
		}
	}
}

// The pass removes the copy of an open run at its deadline, and nothing else.
func TestEarlierCopyExpiresInOpenRun(t *testing.T) {
	month := 30 * day
	r := newCopyRuns(t, HarnessCodex)
	r.first(month)
	c := r.capture()
	writeFile(t, filepath.Join(c.StatePath, r.transcript()), "second")
	r.report(c, r.start.Add(day), &month)
	others := []string{"staged/x", launchReceiptFileName, successorFileName, recordFileName}
	for _, name := range others[:3] {
		writeFile(t, r.path(name), "{}")
	}
	writeFile(t, r.path("state.old/x"), "x")
	due := r.end.Add(month)
	open, _, _ := r.Get("s")
	if _, err := r.Sweep(due.Add(-1), month, nil); err != nil || r.saved() == "" {
		t.Errorf("the copy goes before its deadline: %v", err)
	}

	removed, err := r.Sweep(due, month, func(string, string) bool { t.Error("asked whether the session runs"); return true })
	if err != nil || len(removed) != 0 || exists(r.path("state")) || exists(r.path("state.old")) {
		t.Errorf("removed %v, %v", removed, err)
	}
	for _, name := range others {
		if !exists(r.path(name)) {
			t.Errorf("%s is gone", name)
		}
	}
	// A run that ends after the pass read its record has its own copy there.
	rec := r.finish(due)
	if err := r.removeEarlierCopy("s", due); err != nil || !open.earlierDue(due) || r.saved() != "second" || fromEarlierRun(rec) {
		t.Errorf("saved %q, record %+v, %v", r.saved(), rec, err)
	}
	writeFile(t, r.path("state.old/x"), "x")
	if _, err := r.Sweep(rec.RetainUntil.Add(1), month, func(string, string) bool { return true }); err != nil || exists(r.path("state.old")) || exists(r.path(recordFileName)) || !exists(r.path("staged/x")) {
		t.Errorf("a live session keeps its old copy or loses its launch: %v", err)
	}
}

// A run dies after copying, before its record says so, and its home is gone.
func TestEarlierCopyAfterInterruptedEnd(t *testing.T) {
	ten, month := 10*day, 30*day
	for _, harness := range bothHarnesses {
		t.Run(harness+"/only run", func(t *testing.T) {
			r := newCopyRuns(t, harness)
			c := r.capture()
			r.report(c, r.start, &ten)
			r.finish(r.end)
			r.edit(reopen)
			loseHome(c)
			writeFile(t, r.path("state.old/x"), "x")
			rec := r.finish(r.end.Add(time.Hour))
			if r.saved() == "" || !rec.Retained || fromEarlierRun(rec) || !rec.RetainUntil.Equal(r.end.Add(time.Hour+ten)) || exists(r.path("state.old")) {
				t.Errorf("saved %q, record %+v", r.saved(), rec)
			}
		})
		t.Run(harness+"/only run, before any save", func(t *testing.T) {
			r := newCopyRuns(t, harness)
			c := r.capture()
			r.report(c, r.start, &ten)
			if err := CopyTree(c.StatePath, r.path("state")); err != nil {
				t.Fatal(err)
			}
			loseHome(c)
			if rec := r.finish(r.end); r.saved() == "" || !rec.Retained || fromEarlierRun(rec) {
				t.Errorf("saved %q, record %+v", r.saved(), rec)
			}
		})
		t.Run(harness+"/only run, unreadable copy", func(t *testing.T) {
			r := newCopyRuns(t, harness)
			c := r.capture()
			r.report(c, r.start, &ten)
			r.finish(r.end)
			r.edit(reopen)
			loseHome(c)
			r.block()
			open, _, _ := r.Get("s")
			preview, _ := r.PreviewRetained(open, r.end)
			if rec := r.finish(r.end.Add(day)); preview || rec.Retained || !rec.Ended() {
				t.Errorf("preview %v, record %+v; want the run closed with an empty copy", preview, rec)
			}
		})
		t.Run(harness+"/second run", func(t *testing.T) {
			r := newCopyRuns(t, harness)
			r.first(ten)
			c := r.capture()
			r.report(c, r.start.Add(day), &month)
			// No record can hold this year, so only the last write of the end fails.
			if _, _, err := r.FinalizeWith("s", FinalizeOptions{Status: EndStatusEnded, EndedAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC), Now: r.end.Add(day)}); err == nil {
				t.Fatal("the end was not interrupted")
			}
			loseHome(c)
			if _, err := r.Sweep(r.end.Add(ten), month, nil); err != nil { // the first run's deadline
				t.Fatal(err)
			}
			rec := r.finish(r.end.Add(11 * day))
			if r.saved() == "" || fromEarlierRun(rec) || !rec.RetainUntil.Equal(r.end.Add(41*day)) {
				t.Errorf("saved %q, record %+v", r.saved(), rec)
			}
		})
		for _, tc := range []struct {
			name   string
			change func(*Record)
			period *time.Duration
			until  time.Duration // after the second report; 0: the copy goes
			// unreadable is a copy that cannot be read while the next run reports.
			unreadable bool
		}{
			{"next run", func(*Record) {}, &month, ten, false},
			{"next run, unreadable copy", func(*Record) {}, &month, ten, true},
			{"period unknown", func(rec *Record) { rec.RunRetention = nil }, &month, month, false},
			{"both periods unknown", func(rec *Record) { rec.RunRetention = nil }, nil, 0, false},
			{"record of an older version", func(rec *Record) { rec.Earlier = nil }, &month, 0, false},
		} {
			t.Run(harness+"/"+tc.name, func(t *testing.T) {
				r := newCopyRuns(t, harness)
				r.first(ten)
				r.edit(func(rec *Record) { reopen(rec); tc.change(rec) })
				c, at := r.capture(), r.start.Add(day)
				restore := func() {}
				if tc.unreadable {
					restore = r.block()
				}
				r.report(c, at, tc.period)
				restore()
				loseHome(c)
				rec := r.finish(at.Add(time.Hour))
				if kept := r.saved() != ""; kept != (tc.until > 0) || fromEarlierRun(rec) != kept || kept && !rec.RetainUntil.Equal(at.Add(tc.until)) {
					t.Errorf("kept %v, record %+v", kept, rec)
				}
			})
		}
	}
}
