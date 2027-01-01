package sessionshim

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/shimwire"
)

func testIdentity() Identity { return Identity{OrgID: "org-a", SessionID: "sess-a"} }

// resolvedTempDir is a conversation home as the registry publishes it. The
// system's temporary directory may itself lie behind a link.
func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func testRecord(t *testing.T, id Identity, reg *Registry) Record {
	t.Helper()
	return Record{
		SchemaVersion:     RecordSchemaVersion,
		OrgID:             id.OrgID,
		SessionID:         id.SessionID,
		ShimID:            "shim-1",
		ProcessEpoch:      1,
		PID:               os.Getpid(),
		ProcessStartedAt:  1700000000,
		SocketPath:        reg.SocketPath(id),
		SocketDevice:      1,
		SocketInode:       2,
		ProtocolMin:       shimwire.ProtocolMin,
		ProtocolMax:       shimwire.ProtocolMax,
		Phase:             shimwire.PhaseRunning,
		WorkareaPath:      "/w/a",
		CreatedAtUnixNano: time.Now().UnixNano(),
	}
}

func newTestRegistry(t *testing.T) *Registry {
	t.Helper()
	reg, err := NewRegistry(shortTempDir(t))
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return reg
}

func TestRegistryPutGetRoundTrip(t *testing.T) {
	t.Parallel()

	reg := newTestRegistry(t)
	id := testIdentity()
	want := testRecord(t, id, reg)
	if err := reg.Put(want); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := reg.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ShimID != want.ShimID || got.Identity() != id || got.WorkareaPath != want.WorkareaPath {
		t.Fatalf("Get = %+v, want %+v", got, want)
	}
}

func TestRegistryPublishesWithBoundedPermissions(t *testing.T) {
	t.Parallel()

	reg := newTestRegistry(t)
	id := testIdentity()
	if err := reg.Put(testRecord(t, id, reg)); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// §D6: records are 0600 under a 0700 directory. A widened record would put
	// every live session's socket path in reach of another local user.
	dirInfo, err := os.Stat(reg.Dir())
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != RegistryDirMode {
		t.Fatalf("registry dir mode = %#o, want %#o", perm, RegistryDirMode)
	}
	fileInfo, err := os.Stat(filepath.Join(reg.Dir(), id.RecordName()))
	if err != nil {
		t.Fatalf("stat record: %v", err)
	}
	if perm := fileInfo.Mode().Perm(); perm != RecordFileMode {
		t.Fatalf("record mode = %#o, want %#o", perm, RecordFileMode)
	}
}

func TestRegistryLeavesNoTemporaryFilesBehind(t *testing.T) {
	t.Parallel()

	// A publish that leaked its temp file would grow the directory without bound
	// and would make a scan see half-written records.
	reg := newTestRegistry(t)
	id := testIdentity()
	for i := 0; i < 5; i++ {
		if err := reg.Put(testRecord(t, id, reg)); err != nil {
			t.Fatalf("Put #%d: %v", i, err)
		}
	}
	ents, err := os.ReadDir(reg.Dir())
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(ents) != 1 {
		names := make([]string, len(ents))
		for i, e := range ents {
			names[i] = e.Name()
		}
		t.Fatalf("registry holds %d entries after 5 republishes: %v", len(ents), names)
	}
}

func TestRegistryRefusesWidenedRecordMode(t *testing.T) {
	t.Parallel()

	reg := newTestRegistry(t)
	id := testIdentity()
	if err := reg.Put(testRecord(t, id, reg)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	path := filepath.Join(reg.Dir(), id.RecordName())
	// The widened mode is the FIXTURE, not an oversight: this test exists to
	// prove the reader refuses a record another local user could have written.
	if err := os.Chmod(path, 0o644); err != nil { //nolint:gosec // G302: deliberately widened to prove ErrRegistryUnsafe fires
		t.Fatalf("chmod: %v", err)
	}
	// Widened ownership is quarantine EVIDENCE, not something to silently repair:
	// a record another user could have written is not a record to trust.
	if _, err := reg.Get(id); !errors.Is(err, ErrRegistryUnsafe) {
		t.Fatalf("Get widened record = %v, want ErrRegistryUnsafe", err)
	}
}

func TestRegistryRefusesRecordWithUnknownField(t *testing.T) {
	t.Parallel()

	// This is the mechanical guard behind "the discovery record contains no
	// secrets": the schema is CLOSED, so a writer that adds a token field
	// produces a record this reader refuses rather than silently carries.
	reg := newTestRegistry(t)
	id := testIdentity()
	rec := testRecord(t, id, reg)
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var asMap map[string]any
	if err := json.Unmarshal(raw, &asMap); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	asMap["carrierBearerToken"] = "a-secret-that-must-not-be-carried"
	tampered, err := json.Marshal(asMap)
	if err != nil {
		t.Fatalf("marshal tampered: %v", err)
	}
	if err := os.WriteFile(filepath.Join(reg.Dir(), id.RecordName()), tampered, RecordFileMode); err != nil {
		t.Fatalf("write tampered: %v", err)
	}

	_, err = reg.Get(id)
	if !errors.Is(err, ErrRecordInvalid) {
		t.Fatalf("Get record with unknown field = %v, want ErrRecordInvalid", err)
	}
}

func TestRegistryRefusesOversizedEntry(t *testing.T) {
	t.Parallel()

	reg := newTestRegistry(t)
	id := testIdentity()
	huge := make([]byte, MaxRecordBytes+1)
	for i := range huge {
		huge[i] = 'x'
	}
	if err := os.WriteFile(filepath.Join(reg.Dir(), id.RecordName()), huge, RecordFileMode); err != nil {
		t.Fatalf("write oversized: %v", err)
	}
	if _, err := reg.Get(id); !errors.Is(err, ErrRecordInvalid) {
		t.Fatalf("Get oversized record = %v, want ErrRecordInvalid", err)
	}
}

func TestRegistryScanReportsBadEntriesInsteadOfAborting(t *testing.T) {
	t.Parallel()

	// A single corrupt file must not blind a starting daemon to every other live
	// session — and the corrupt entry is itself something the daemon must account
	// for, so it is reported rather than skipped.
	reg := newTestRegistry(t)
	good := Identity{OrgID: "org-a", SessionID: "good"}
	if err := reg.Put(testRecord(t, good, reg)); err != nil {
		t.Fatalf("Put good: %v", err)
	}
	bad := Identity{OrgID: "org-a", SessionID: "bad"}
	if err := os.WriteFile(filepath.Join(reg.Dir(), bad.RecordName()), []byte("{not json"), RecordFileMode); err != nil {
		t.Fatalf("write bad: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := reg.ScanContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled scan: %v", err)
	}
	entries, err := reg.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("Scan returned %d entries, want 2", len(entries))
	}
	var sawGood, sawBad bool
	for _, e := range entries {
		switch {
		case e.Err == nil && e.Record.Identity() == good:
			sawGood = true
		case e.Err != nil:
			sawBad = true
		}
	}
	if !sawGood {
		t.Error("Scan lost the healthy record because a sibling was corrupt")
	}
	if !sawBad {
		t.Error("Scan silently dropped the corrupt entry instead of reporting it")
	}
}

func TestScanIsDeterministicallyOrdered(t *testing.T) {
	t.Parallel()

	reg := newTestRegistry(t)
	for _, s := range []string{"s3", "s1", "s2"} {
		id := Identity{OrgID: "org-a", SessionID: s}
		if err := reg.Put(testRecord(t, id, reg)); err != nil {
			t.Fatalf("Put %s: %v", s, err)
		}
	}
	first, err := reg.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	second, err := reg.Scan()
	if err != nil {
		t.Fatalf("Scan again: %v", err)
	}
	for i := range first {
		if first[i].Name != second[i].Name {
			t.Fatalf("scan order is unstable at %d: %q then %q", i, first[i].Name, second[i].Name)
		}
	}
}

func TestPutTombstoneWithdrawsTheLiveRecord(t *testing.T) {
	t.Parallel()

	reg := newTestRegistry(t)
	id := testIdentity()
	if err := reg.Put(testRecord(t, id, reg)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	tomb := Tombstone{
		SchemaVersion: RecordSchemaVersion,
		OrgID:         id.OrgID, SessionID: id.SessionID,
		ShimID: "shim-1", ProcessEpoch: 1, HarnessPID: 4242, HarnessStartedAt: 17,
		ExitCode: 0, LastSeq: 12, GroupReaped: true,
		ObservedAtUnixNano: time.Now().UnixNano(),
	}
	if err := reg.PutTombstone(tomb); err != nil {
		t.Fatalf("PutTombstone: %v", err)
	}

	if _, err := reg.Get(id); err == nil {
		t.Fatal("live record survived tombstone publication; the session would look live and terminal at once")
	}
	got, err := reg.GetTombstone(id)
	if err != nil {
		t.Fatalf("GetTombstone: %v", err)
	}
	if !got.GroupReaped || got.HarnessPID != 4242 {
		t.Fatalf("GetTombstone = %+v", got)
	}

	// A tombstone must NOT be reported as a live record by a scan.
	entries, err := reg.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("Scan saw %d live records after tombstoning, want 0", len(entries))
	}
	tombs, err := reg.ScanTombstones()
	if err != nil {
		t.Fatalf("ScanTombstones: %v", err)
	}
	if len(tombs) != 1 {
		t.Fatalf("ScanTombstones returned %d, want 1", len(tombs))
	}
}

func TestRegistryResumeKeySurvivesTerminalPublication(t *testing.T) {
	t.Parallel()

	reg := newTestRegistry(t)
	id := testIdentity()
	if err := reg.Put(testRecord(t, id, reg)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	key := ResumeKey{CodexHome: resolvedTempDir(t), ThreadID: "thread-live"}
	if err := reg.PutResumeKey(id, key); err != nil {
		t.Fatalf("PutResumeKey: %v", err)
	}
	live, err := reg.Get(id)
	if err != nil || live.ResumeKey == nil || *live.ResumeKey != key {
		t.Fatalf("live resume key = %+v, err=%v", live.ResumeKey, err)
	}
	if err := reg.PutTombstone(Tombstone{
		SchemaVersion: RecordSchemaVersion, OrgID: id.OrgID, SessionID: id.SessionID,
		ShimID: "shim-1", ProcessEpoch: 1, GroupReaped: true, ObservedAtUnixNano: time.Now().UnixNano(),
	}); err != nil {
		t.Fatalf("PutTombstone: %v", err)
	}
	tombstone, err := reg.GetTombstone(id)
	if err != nil || tombstone.ResumeKey == nil || *tombstone.ResumeKey != key {
		t.Fatalf("terminal resume key = %+v, err=%v", tombstone.ResumeKey, err)
	}
}

// TestResumeKeySurvivesEveryRepublishOfALiveShim closes the gap the test above
// leaves: it publishes the key onto a LIVE shim and then drives every writer
// that rebuilds that shim's record from in-memory state, in the order the
// incident produced them.
//
// The record a shim republishes is composed from its own fields, and the resume
// key is not one of them — the harness writes it into the registry from its own
// goroutine. So a controller drop (armOrphan), a re-adoption (disarmOrphan) and
// a bare publishRecordWithDeadline each used to be a write that silently
// replaced the key with nothing, and PutTombstone's preserve-read then found
// nothing to carry.
func TestResumeKeySurvivesEveryRepublishOfALiveShim(t *testing.T) {
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	dir := shortTempDir(t)
	reg, err := NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := Identity{OrgID: "org-resume-live", SessionID: "sess-resume-live"}
	sh := startInProcessShim(t, reg, dir, id, 1)

	key := ResumeKey{CodexHome: resolvedTempDir(t), ThreadID: "01a0548d-9a06-7a30-a72c-f7c94b8c899c"}
	if err := reg.PutResumeKey(id, key); err != nil {
		t.Fatalf("PutResumeKey: %v", err)
	}

	for _, step := range []struct {
		name string
		run  func()
	}{
		{name: "controller loss arms the orphan clock", run: sh.armOrphan},
		{name: "a controller returns", run: sh.disarmOrphan},
		{name: "a bare deadline republish", run: func() {
			if err := sh.publishRecordWithDeadline(time.Now().Add(time.Hour)); err != nil {
				t.Fatalf("publishRecordWithDeadline: %v", err)
			}
		}},
		{name: "a bare republish", run: func() {
			if err := sh.publishRecord(); err != nil {
				t.Fatalf("publishRecord: %v", err)
			}
		}},
	} {
		step.run()
		rec, err := reg.Get(id)
		if err != nil {
			t.Fatalf("Get after %s: %v", step.name, err)
		}
		if rec.ResumeKey == nil || *rec.ResumeKey != key {
			t.Fatalf("resume key after %s = %+v, want %+v", step.name, rec.ResumeKey, key)
		}
	}

	// A second key never displaces the first: one session, one native
	// conversation.
	if err := reg.PutResumeKey(id, ResumeKey{CodexHome: dir, ThreadID: "some-other-thread"}); err != nil {
		t.Fatalf("second PutResumeKey: %v", err)
	}
	rec, err := reg.Get(id)
	if err != nil || rec.ResumeKey == nil || *rec.ResumeKey != key {
		t.Fatalf("resume key after a second publication = %+v, err=%v", rec.ResumeKey, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	if err := sh.Terminate(ctx); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	tombstone, err := reg.GetTombstone(id)
	if err != nil {
		t.Fatalf("GetTombstone: %v", err)
	}
	if tombstone.ResumeKey == nil || *tombstone.ResumeKey != key {
		t.Fatalf("terminal resume key = %+v, want %+v", tombstone.ResumeKey, key)
	}
}

// TestResumeKeyWritersSerializeOnOneLock pins the fix for the lost update the
// read-back alone cannot close.
//
// Both writers do Get → mutate → Put over the same file from different Registry
// handles in one process: the harness's PutResumeKey and the shim's republish.
// A read-back that is not inside the writer's own critical section still loses
// the interleaving Get/Get/Put(key)/Put(no key), and the naming window those two
// overlap in is tens of seconds wide. Holding the lock here proves each writer
// waits for it rather than merely reading before writing.
func TestResumeKeyWritersSerializeOnOneLock(t *testing.T) {
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	dir := shortTempDir(t)
	reg, err := NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := Identity{OrgID: "org-resume-lock", SessionID: "sess-resume-lock"}
	sh := startInProcessShim(t, reg, dir, id, 1)
	key := ResumeKey{CodexHome: resolvedTempDir(t), ThreadID: "01a0548d-9a06-7a30-a72c-f7c94b8c899c"}

	for _, tc := range []struct {
		name string
		call func() error
	}{
		{name: "the harness recording its key", call: func() error { return reg.PutResumeKey(id, key) }},
		{name: "the shim republishing its record", call: sh.publishRecord},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started, done := make(chan struct{}), make(chan error, 1)
			recordWriteMu.Lock()
			go func() {
				close(started)
				done <- tc.call()
			}()
			<-started
			select {
			case err := <-done:
				recordWriteMu.Unlock()
				t.Fatalf("%s completed while the record write lock was held (err=%v); "+
					"the two read-modify-write publishers do not share a lock", tc.name, err)
			case <-time.After(100 * time.Millisecond):
			}
			recordWriteMu.Unlock()
			if err := <-done; err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
		})
	}

	// And the property that serialization buys, under -race: whichever order the
	// two writers land in, the key is still there afterwards.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			if err := sh.publishRecord(); err != nil {
				t.Errorf("publishRecord: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		if err := reg.PutResumeKey(id, key); err != nil {
			t.Errorf("PutResumeKey: %v", err)
		}
	}()
	wg.Wait()
	rec, err := reg.Get(id)
	if err != nil || rec.ResumeKey == nil || *rec.ResumeKey != key {
		t.Fatalf("resume key after concurrent publication = %+v, err=%v", rec.ResumeKey, err)
	}
}

func TestTombstonesPersistPerIncarnationAndLegacyAPIsRefuseAmbiguity(t *testing.T) {
	t.Parallel()

	reg := newTestRegistry(t)
	id := testIdentity()
	first := Tombstone{
		SchemaVersion: RecordSchemaVersion,
		OrgID:         id.OrgID, SessionID: id.SessionID,
		ShimID: "shim-a", ProcessEpoch: 1, GroupReaped: true,
		ObservedAtUnixNano: time.Now().UnixNano(),
	}
	second := first
	second.ShimID = "shim-b"
	second.ProcessEpoch = 2
	second.ObservedAtUnixNano++
	if err := reg.PutTombstone(first); err != nil {
		t.Fatalf("PutTombstone first: %v", err)
	}
	if err := reg.PutTombstone(second); err != nil {
		t.Fatalf("PutTombstone second: %v", err)
	}
	tombstones, err := reg.ScanTombstones()
	if err != nil {
		t.Fatalf("ScanTombstones: %v", err)
	}
	if len(tombstones) != 2 || tombstones[0].ShimID != "shim-a" || tombstones[1].ShimID != "shim-b" {
		t.Fatalf("per-incarnation tombstones = %+v, want both exact proofs", tombstones)
	}
	if _, err := reg.GetTombstone(id); !errors.Is(err, ErrTombstoneAmbiguous) {
		t.Fatalf("legacy GetTombstone ambiguity = %v, want ErrTombstoneAmbiguous", err)
	}
	if err := reg.RemoveTombstone(id); !errors.Is(err, ErrTombstoneAmbiguous) {
		t.Fatalf("legacy RemoveTombstone ambiguity = %v, want ErrTombstoneAmbiguous", err)
	}
	if got, err := reg.GetTombstoneIncarnation(id, second.ShimID, second.ProcessEpoch); err != nil || got.ShimID != second.ShimID {
		t.Fatalf("GetTombstoneIncarnation second = %+v, %v", got, err)
	}
	if err := reg.RemoveTombstoneIncarnation(first); err != nil {
		t.Fatalf("RemoveTombstoneIncarnation first: %v", err)
	}
	if got, err := reg.GetTombstone(id); err != nil || got.ShimID != second.ShimID {
		t.Fatalf("legacy GetTombstone after exact removal = %+v, %v", got, err)
	}
}

func TestRemoveIsIdempotent(t *testing.T) {
	t.Parallel()

	// Both the shim's own teardown and a daemon janitor can reach removal, so a
	// missing entry is a normal outcome rather than an error.
	reg := newTestRegistry(t)
	id := testIdentity()
	if err := reg.Remove(id); err != nil {
		t.Fatalf("Remove absent record: %v", err)
	}
	if err := reg.RemoveTombstone(id); err != nil {
		t.Fatalf("RemoveTombstone absent: %v", err)
	}
}

func TestRecordValidationRejectsMissingStartIdentity(t *testing.T) {
	t.Parallel()

	// §D2: a bare PID is never evidence, so a record without start identity is
	// structurally invalid — it would force a reader to trust one.
	reg := newTestRegistry(t)
	rec := testRecord(t, testIdentity(), reg)
	rec.ProcessStartedAt = 0
	err := rec.Validate()
	if !errors.Is(err, ErrRecordInvalid) {
		t.Fatalf("Validate without start identity = %v, want ErrRecordInvalid", err)
	}
	if !strings.Contains(err.Error(), "processStartedAt") {
		t.Fatalf("error should name the missing field, got %v", err)
	}
}

func TestRecordValidationRejectsBadSchemaAndRange(t *testing.T) {
	t.Parallel()

	reg := newTestRegistry(t)
	base := testRecord(t, testIdentity(), reg)

	cases := []struct {
		name   string
		mutate func(*Record)
	}{
		{"wrong schema version", func(r *Record) { r.SchemaVersion = 99 }},
		{"empty shim id", func(r *Record) { r.ShimID = "" }},
		{"non-positive pid", func(r *Record) { r.PID = 0 }},
		{"empty socket path", func(r *Record) { r.SocketPath = "" }},
		{"inverted protocol range", func(r *Record) { r.ProtocolMin, r.ProtocolMax = 5, 1 }},
		{"unknown phase", func(r *Record) { r.Phase = "recovering" }},
		{"missing createdAt", func(r *Record) { r.CreatedAtUnixNano = 0 }},
		{"empty org", func(r *Record) { r.OrgID = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := base
			tc.mutate(&rec)
			if err := rec.Validate(); !errors.Is(err, ErrRecordInvalid) {
				t.Fatalf("Validate = %v, want ErrRecordInvalid", err)
			}
		})
	}
}

// TestRecordValidationPinsHeadlessSchema pins the headless arm of the record
// contract: workload headless is valid ONLY beside schema 2. A writer
// emitting workload headless at schema 1 or 3 must be refused here, because
// the quarantine path treats those bytes as malformed rather than adoptable.
func TestRecordValidationPinsHeadlessSchema(t *testing.T) {
	t.Parallel()

	reg := newTestRegistry(t)
	id := testIdentity()
	headless := func() Record {
		rec := testRecord(t, id, reg)
		rec.Workload = WorkloadHeadless
		rec.SchemaVersion = HeadlessRecordSchemaVersion
		rec.ProtocolMin, rec.ProtocolMax = shimwire.HeadlessMin, shimwire.HeadlessMax
		return rec
	}
	if err := headless().Validate(); err != nil {
		t.Fatalf("Validate headless schema %d = %v, want nil", HeadlessRecordSchemaVersion, err)
	}
	for _, version := range []int{RecordSchemaVersion, HeadlessRecordSchemaVersion + 1} {
		rec := headless()
		rec.SchemaVersion = version
		if err := rec.Validate(); !errors.Is(err, ErrRecordInvalid) {
			t.Fatalf("Validate headless schema %d = %v, want ErrRecordInvalid", version, err)
		}
		// The durable write path refuses too: Put encodes through Validate,
		// so a bad-schema headless record can never reach disk.
		if err := reg.Put(rec); !errors.Is(err, ErrRecordInvalid) {
			t.Fatalf("Put headless schema %d = %v, want ErrRecordInvalid", version, err)
		}
	}
}

// TestRecordValidationBindsHeadlessToTheV6Range pins the record half of the
// range binding (session-shim v6 §1): the headless workload on a range that
// includes any version below 6 is malformed, at Validate and at the durable
// write, so the startup pass quarantines it as record_malformed instead of
// letting a controller that predates the profile select it as a terminal
// session. A range starting at 6 stays valid, so a later headless version can
// widen the maximum.
func TestRecordValidationBindsHeadlessToTheV6Range(t *testing.T) {
	t.Parallel()

	reg := newTestRegistry(t)
	id := testIdentity()
	headless := func(protocolMin, protocolMax uint32) Record {
		rec := testRecord(t, id, reg)
		rec.Workload = WorkloadHeadless
		rec.SchemaVersion = HeadlessRecordSchemaVersion
		rec.ProtocolMin, rec.ProtocolMax = protocolMin, protocolMax
		return rec
	}
	for _, valid := range [][2]uint32{{shimwire.V6, shimwire.V6}, {shimwire.V6, shimwire.V6 + 1}} {
		if err := headless(valid[0], valid[1]).Validate(); err != nil {
			t.Fatalf("Validate headless [%d,%d] = %v, want nil", valid[0], valid[1], err)
		}
	}
	for _, malformed := range [][2]uint32{
		{shimwire.V1, shimwire.V5}, {shimwire.V1, shimwire.V6}, {shimwire.V5, shimwire.V6}, {shimwire.V5, shimwire.V5},
	} {
		rec := headless(malformed[0], malformed[1])
		if err := rec.Validate(); !errors.Is(err, ErrRecordInvalid) {
			t.Fatalf("Validate headless [%d,%d] = %v, want ErrRecordInvalid", malformed[0], malformed[1], err)
		}
		if err := reg.Put(rec); !errors.Is(err, ErrRecordInvalid) {
			t.Fatalf("Put headless [%d,%d] = %v, want ErrRecordInvalid", malformed[0], malformed[1], err)
		}
	}
	// The interactive record is untouched by the rule: the released range
	// stays valid exactly as before.
	if err := testRecord(t, id, reg).Validate(); err != nil {
		t.Fatalf("Validate interactive [%d,%d] = %v, want nil", shimwire.ProtocolMin, shimwire.ProtocolMax, err)
	}
}

// TestHeadlessExitValidationPinsKnownCauses pins the closed cause registry:
// a headless exit naming a cause outside it is refused, and a tombstone
// carrying that cause is refused at the durable write — never persisted as
// an immutable terminal observation a replacement daemon would replay.
func TestHeadlessExitValidationPinsKnownCauses(t *testing.T) {
	t.Parallel()

	if err := (HeadlessExit{Cause: HeadlessExitCompleted}).Validate(); err != nil {
		t.Fatalf("Validate completed exit = %v, want nil", err)
	}
	if err := (HeadlessExit{Cause: "bogus"}).Validate(); !errors.Is(err, ErrRecordInvalid) {
		t.Fatalf("Validate bogus-cause exit = %v, want ErrRecordInvalid", err)
	}

	reg := newTestRegistry(t)
	id := testIdentity()
	tomb := Tombstone{
		SchemaVersion: HeadlessRecordSchemaVersion, Workload: WorkloadHeadless,
		OrgID: id.OrgID, SessionID: id.SessionID,
		ShimID: "shim-1", ProcessEpoch: 1, HarnessPID: 4242, HarnessStartedAt: 17,
		ExitCode: 0, LastSeq: 1, GroupReaped: true,
		Cause:              "bogus",
		ObservedAtUnixNano: time.Now().UnixNano(),
	}
	if err := tomb.Validate(); !errors.Is(err, ErrRecordInvalid) {
		t.Fatalf("Validate bogus-cause tombstone = %v, want ErrRecordInvalid", err)
	}
	if err := reg.PutTombstone(tomb); !errors.Is(err, ErrRecordInvalid) {
		t.Fatalf("PutTombstone bogus-cause = %v, want ErrRecordInvalid", err)
	}
}

// TestHeadlessExitCausesAreExactlyTheContractSet pins the one closed cause
// registry the tombstone and the wire share (session-shim v6 §4): exactly
// completed, orphaned, stopped_for_resume and shim_failure. Every contract
// value is accepted by both the durable tombstone validator and the wire
// decoder; every other name, including each cause an earlier draft of the
// wire codec carried, is refused by both. The outbox-state coupling rides the
// same registry: none is valid only beside stopped_for_resume.
func TestHeadlessExitCausesAreExactlyTheContractSet(t *testing.T) {
	t.Parallel()

	contract := []string{"completed", "orphaned", "stopped_for_resume", "shim_failure"}
	if got := []HeadlessExitCause{HeadlessExitCompleted, HeadlessExitOrphaned, HeadlessExitStoppedForResume, HeadlessExitShimFailure}; len(got) != len(contract) {
		t.Fatalf("registry names %d causes, contract names %d", len(got), len(contract))
	} else {
		for i, cause := range got {
			if string(cause) != contract[i] {
				t.Fatalf("registry cause %d = %q, contract says %q", i, cause, contract[i])
			}
		}
	}
	refused := []string{
		"", "failed", "cancelled", "lost_ownership", "worker_exited_without_result",
		"exited", "stopped", "Completed", "COMPLETED", "interactive", "headless",
	}

	id := testIdentity()
	tombstone := func(cause HeadlessExitCause, state HeadlessOutboxState) Tombstone {
		tomb := Tombstone{
			SchemaVersion: HeadlessRecordSchemaVersion, Workload: WorkloadHeadless,
			OrgID: id.OrgID, SessionID: id.SessionID,
			ShimID: "shim-1", ProcessEpoch: 1, HarnessPID: 4242, HarnessStartedAt: 17,
			LastSeq: 1, GroupReaped: true,
			Cause: cause, OutboxState: state, OutboxKey: "org/sess/attempt-1",
			ObservedAtUnixNano: time.Now().UnixNano(),
		}
		if state == HeadlessOutboxNone {
			tomb.OutboxKey = ""
		}
		return tomb
	}
	wire := func(cause HeadlessExitCause, state HeadlessOutboxState) error {
		exit := shimwire.HeadlessExit{
			Seq: 1, ProcessEpoch: 1, GroupReaped: true, Cause: cause,
			OutboxKey: "org/sess/attempt-1", OutboxState: state, ObservedAt: 1760000000000000000,
		}
		if state == HeadlessOutboxNone {
			exit.OutboxKey = ""
		}
		body, err := json.Marshal(exit)
		if err != nil {
			t.Fatal(err)
		}
		_, err = shimwire.DecodeHeadlessExit(body)
		return err
	}

	for _, name := range contract {
		cause := HeadlessExitCause(name)
		state := HeadlessOutboxDelivered
		if cause == HeadlessExitStoppedForResume {
			state = HeadlessOutboxNone
		}
		if !cause.Known() {
			t.Fatalf("contract cause %q is not in the registry", name)
		}
		if err := tombstone(cause, state).Validate(); err != nil {
			t.Fatalf("tombstone with contract cause %q = %v, want valid", name, err)
		}
		if err := wire(cause, state); err != nil {
			t.Fatalf("wire HeadlessExit with contract cause %q = %v, want valid", name, err)
		}
	}
	for _, name := range refused {
		cause := HeadlessExitCause(name)
		if cause.Known() {
			t.Fatalf("non-contract cause %q is in the registry", name)
		}
		if err := tombstone(cause, HeadlessOutboxDelivered).Validate(); !errors.Is(err, ErrRecordInvalid) {
			t.Fatalf("tombstone with non-contract cause %q = %v, want ErrRecordInvalid", name, err)
		}
		if err := wire(cause, HeadlessOutboxDelivered); !errors.Is(err, shimwire.ErrMalformed) {
			t.Fatalf("wire HeadlessExit with non-contract cause %q = %v, want ErrMalformed", name, err)
		}
	}
	for _, name := range []string{"completed", "orphaned", "shim_failure"} {
		cause := HeadlessExitCause(name)
		if err := tombstone(cause, HeadlessOutboxNone).Validate(); !errors.Is(err, ErrRecordInvalid) {
			t.Fatalf("tombstone %q with outbox none = %v, want ErrRecordInvalid", name, err)
		}
		if err := wire(cause, HeadlessOutboxNone); !errors.Is(err, shimwire.ErrMalformed) {
			t.Fatalf("wire HeadlessExit %q with outbox none = %v, want ErrMalformed", name, err)
		}
	}
}

// TestInteractiveTombstoneRefusesHeadlessMembers pins the profile boundary
// on the tombstone contract: an interactive tombstone carrying any headless
// exit member — cause, outbox key, or outbox state — is refused, so a
// schema-1 tombstone leaking those members can never reach an older strict
// reader that would choke on them at adoption.
func TestInteractiveTombstoneRefusesHeadlessMembers(t *testing.T) {
	t.Parallel()

	reg := newTestRegistry(t)
	id := testIdentity()
	base := func() Tombstone {
		return Tombstone{
			SchemaVersion: RecordSchemaVersion,
			OrgID:         id.OrgID, SessionID: id.SessionID,
			ShimID: "shim-1", ProcessEpoch: 1, HarnessPID: 4242, HarnessStartedAt: 17,
			ExitCode: 0, LastSeq: 12, GroupReaped: true,
			ObservedAtUnixNano: time.Now().UnixNano(),
		}
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("Validate interactive tombstone = %v, want nil", err)
	}
	cases := []struct {
		name   string
		mutate func(*Tombstone)
	}{
		{"cause", func(tb *Tombstone) { tb.Cause = HeadlessExitCompleted }},
		{"outbox key", func(tb *Tombstone) { tb.OutboxKey = "outbox-1" }},
		{"outbox state", func(tb *Tombstone) { tb.OutboxState = HeadlessOutboxPending }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tomb := base()
			tc.mutate(&tomb)
			if err := tomb.Validate(); !errors.Is(err, ErrRecordInvalid) {
				t.Fatalf("Validate interactive tombstone with %s = %v, want ErrRecordInvalid", tc.name, err)
			}
			if err := reg.PutTombstone(tomb); !errors.Is(err, ErrRecordInvalid) {
				t.Fatalf("PutTombstone interactive tombstone with %s = %v, want ErrRecordInvalid", tc.name, err)
			}
		})
	}
}

func TestNewRegistryTightensAnExistingLooseDirectory(t *testing.T) {
	t.Parallel()

	// MkdirAll leaves an existing directory's mode alone, so a registry created
	// under a pre-existing 0755 path would be world-readable without this.
	dir := filepath.Join(shortTempDir(t), "loose")
	// A pre-existing loose directory is the FIXTURE: MkdirAll would leave it
	// alone, so this proves NewRegistry tightens it rather than inheriting it.
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: deliberately loose to prove NewRegistry chmods it to 0700
		t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := NewRegistry(dir); err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != RegistryDirMode {
		t.Fatalf("registry dir mode = %#o after NewRegistry, want %#o", perm, RegistryDirMode)
	}
}

func TestNewRegistryRequiresADirectory(t *testing.T) {
	t.Parallel()

	if _, err := NewRegistry(""); err == nil {
		t.Fatal("NewRegistry(\"\") succeeded; the state-directory seam is required")
	}
}

// TestTerminalWithdrawalCannotBeUndoneByAnOrphanRepublish pins the invariant a
// full parallel -race run caught being violated.
//
// The reachable sequence is ordinary: a Stop reaps the harness while the
// controller connection is dropping, and that connection's teardown arms the
// orphan clock — which republishes the discovery record. If that republish can
// land after the tombstone withdrew the record, the session reads as live and
// terminal at once, and the resurrected record arms an orphan deadline for a
// harness that is already gone.
func TestTerminalWithdrawalCannotBeUndoneByAnOrphanRepublish(t *testing.T) {
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	dir := shortTempDir(t)
	reg, err := NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := Identity{OrgID: "org-resurrect", SessionID: "sess-resurrect"}

	sh, err := Start(Options{
		Identity:     id,
		Registry:     reg,
		Spec:         ptyhost.Spec{Command: []string{"/bin/sh", "-c", "sleep 600"}},
		WorkareaPath: dir,
		Orphan: OrphanPolicy{
			Deadline:          time.Hour, // never fires on its own during this test
			TerminationGrace:  500 * time.Millisecond,
			PropagationMargin: 0,
		},
		ProcessEpoch: 1,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = sh.Close() })

	if _, err := reg.Get(id); err != nil {
		t.Fatalf("no record published at start: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	if err := sh.Terminate(ctx); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if _, err := reg.GetTombstone(id); err != nil {
		t.Fatalf("no tombstone after Terminate: %v", err)
	}
	if _, err := reg.Get(id); err == nil {
		t.Fatal("the live discovery record survived Terminate")
	}

	// This is what a dropping controller connection does. It must be a no-op now,
	// not a resurrection — and it must not be a panic or an error either, because
	// the teardown path has no way to know it lost the race.
	sh.armOrphan()
	if _, err := reg.Get(id); err == nil {
		t.Fatal("arming the orphan clock after termination republished the discovery record")
	}
	// disarmOrphan republishes too, and reaches the same guard.
	sh.disarmOrphan()
	if _, err := reg.Get(id); err == nil {
		t.Fatal("disarming the orphan clock after termination republished the discovery record")
	}
	if _, err := reg.GetTombstone(id); err != nil {
		t.Fatalf("the tombstone was disturbed by a post-terminal republish: %v", err)
	}
}

// TestLegacyTombstoneAliasIsRefusedWhileASiblingRecordIsLive pins the one
// assertion the identity-only alias makes: "this SESSION's harness group was
// reaped".
//
// A v1 reader can only read the alias. §D7's duplicate-identity case makes a
// sibling lineage tombstoning beside a running session real — the acceptance
// seam creates exactly that — and writing the alias there tells such a reader
// the LIVE session's group is gone. Worse, the alias is deliberately never
// overwritten, so the real lineage's later tombstone could never replace it.
func TestLegacyTombstoneAliasIsRefusedWhileASiblingRecordIsLive(t *testing.T) {
	dir := shortTempDir(t)
	registry, err := NewRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	id := Identity{OrgID: "org-alias", SessionID: "session-alias"}
	live := Record{
		SchemaVersion: RecordSchemaVersion,
		OrgID:         id.OrgID, SessionID: id.SessionID,
		ShimID: "shim-live", ProcessEpoch: 1,
		PID: os.Getpid(), ProcessStartedAt: 1,
		SocketPath:  dir + "/live.sock",
		ProtocolMin: 1, ProtocolMax: 3,
		Phase:             shimwire.PhaseRunning,
		CreatedAtUnixNano: time.Now().UnixNano(),
	}
	if err := registry.Put(live); err != nil {
		t.Fatal(err)
	}
	sibling := Tombstone{
		SchemaVersion: RecordSchemaVersion,
		OrgID:         id.OrgID, SessionID: id.SessionID,
		ShimID: "shim-sibling", ProcessEpoch: 2,
		HarnessPID: os.Getpid(), HarnessStartedAt: 1,
		GroupReaped: true, ObservedAtUnixNano: time.Now().UnixNano(),
	}
	if err := registry.PutTombstone(sibling); err != nil {
		t.Fatalf("PutTombstone: %v", err)
	}

	// The exact incarnation is readable, as always.
	if _, err := registry.GetTombstoneIncarnation(id, "shim-sibling", 2); err != nil {
		t.Fatalf("per-incarnation tombstone missing: %v", err)
	}
	// The identity-only alias is NOT written while the identity has another
	// live record.
	if _, err := registry.readEntry(id.TombstoneName()); err == nil {
		t.Fatal("the identity-only alias was written while a sibling lineage is still live; a v1 reader " +
			"would conclude the live session's harness group was reaped")
	}
	// The live lineage is untouched by its sibling's terminal publication.
	if got, err := registry.Get(id); err != nil || got.ShimID != "shim-live" {
		t.Fatalf("live discovery record after a sibling tombstone = %+v, %v", got, err)
	}

	// Control: an identity whose only incarnation is the one that ended still
	// gets the alias, so v1 readers keep working for the ordinary case.
	soleID := Identity{OrgID: "org-alias", SessionID: "session-alias-sole"}
	sole := sibling
	sole.SessionID = soleID.SessionID
	sole.ShimID = "shim-sole"
	sole.ProcessEpoch = 1
	if err := registry.PutTombstone(sole); err != nil {
		t.Fatalf("PutTombstone(sole): %v", err)
	}
	if _, err := registry.readEntry(soleID.TombstoneName()); err != nil {
		t.Fatalf("the identity-only alias is missing for an unambiguous identity: %v", err)
	}
}

// TestLegacyTombstoneAliasScopeIsTheIdentity pins what the identity-only alias
// is allowed to depend on.
//
// The alias asserts something about ONE identity, and it is written on the
// terminal path under the shim's own record lock. Deciding it from a full
// registry scan made two things true that must not be: an unreadable file
// belonging to some unrelated session suppressed the alias for everyone, and a
// DEAD sibling's tombstone counted as evidence of a live sibling. Liveness is
// what a `.json` discovery record claims; a tombstone is the opposite claim.
func TestLegacyTombstoneAliasScopeIsTheIdentity(t *testing.T) {
	t.Parallel()
	id := Identity{OrgID: "org-alias", SessionID: "session-alias"}
	terminal := func(shimID string, epoch uint64) Tombstone {
		return Tombstone{
			SchemaVersion: RecordSchemaVersion,
			OrgID:         id.OrgID, SessionID: id.SessionID,
			ShimID: shimID, ProcessEpoch: epoch,
			HarnessPID: os.Getpid(), HarnessStartedAt: 1,
			ExitCode: 0, GroupReaped: true, ObservedAtUnixNano: 1700000000,
		}
	}
	liveRecord := func(shimID string, epoch uint64, reg *Registry) Record {
		return Record{
			SchemaVersion: RecordSchemaVersion,
			OrgID:         id.OrgID, SessionID: id.SessionID,
			ShimID:            shimID,
			ProcessEpoch:      epoch,
			PID:               os.Getpid(),
			ProcessStartedAt:  1700000000,
			SocketPath:        reg.SocketPath(id),
			SocketDevice:      1,
			SocketInode:       2,
			ProtocolMin:       shimwire.V1,
			ProtocolMax:       shimwire.V3,
			Phase:             shimwire.PhaseRunning,
			CreatedAtUnixNano: 1700000000,
		}
	}

	for _, tc := range []struct {
		name  string
		stage func(t *testing.T, reg *Registry, dir string)
		want  bool
	}{
		{
			name:  "no other entry: the alias is written",
			stage: func(*testing.T, *Registry, string) {},
			want:  true,
		},
		{
			name: "an unrelated unreadable entry is not this identity's business",
			stage: func(t *testing.T, _ *Registry, dir string) {
				t.Helper()
				other := Identity{OrgID: "org-alias", SessionID: "someone-else"}
				if err := os.WriteFile(filepath.Join(dir, other.RecordName()), []byte("{not json"), RecordFileMode); err != nil {
					t.Fatal(err)
				}
			},
			want: true,
		},
		{
			name: "a dead sibling that never owned the alias does not block it",
			stage: func(t *testing.T, _ *Registry, dir string) {
				t.Helper()
				sibling := terminal("shim-sibling", 9)
				raw, err := sibling.encode()
				if err != nil {
					t.Fatal(err)
				}
				// The exact-incarnation proof only: the sibling's tombstone is a
				// statement that IT is gone, not that anything is alive.
				if err := os.WriteFile(filepath.Join(dir, tombstoneIncarnationName(sibling)), raw, RecordFileMode); err != nil {
					t.Fatal(err)
				}
			},
			want: true,
		},
		{
			name: "a sibling that already owns the alias keeps it",
			stage: func(t *testing.T, reg *Registry, _ string) {
				t.Helper()
				if err := reg.PutTombstone(terminal("shim-sibling", 9)); err != nil {
					t.Fatal(err)
				}
			},
			want: false,
		},
		{
			name: "a LIVE sibling record refuses the alias",
			stage: func(t *testing.T, reg *Registry, _ string) {
				t.Helper()
				if err := reg.Put(liveRecord("shim-sibling", 9, reg)); err != nil {
					t.Fatal(err)
				}
			},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := shortTempDir(t)
			reg, err := NewRegistry(dir)
			if err != nil {
				t.Fatal(err)
			}
			tc.stage(t, reg, dir)
			mine := terminal("shim-mine", 3)
			safe, err := reg.legacyTombstoneAliasSafe(mine)
			if err != nil {
				t.Fatalf("legacyTombstoneAliasSafe: %v", err)
			}
			if safe != tc.want {
				t.Fatalf("legacyTombstoneAliasSafe = %t, want %t", safe, tc.want)
			}
			if err := reg.PutTombstone(mine); err != nil {
				t.Fatalf("PutTombstone: %v", err)
			}
			// The exact-incarnation proof is unconditional; only the alias is
			// scoped, so read it back to prove the decision above is the one
			// that reached disk.
			if _, err := reg.GetTombstoneIncarnation(id, mine.ShimID, mine.ProcessEpoch); err != nil {
				t.Fatalf("exact tombstone: %v", err)
			}
			raw, statErr := os.ReadFile(filepath.Join(dir, id.TombstoneName()))
			switch {
			case tc.want && statErr != nil:
				t.Fatalf("the legacy alias was not written: %v", statErr)
			case tc.want:
				alias, decErr := decodeTombstone(raw)
				if decErr != nil || alias.ShimID != mine.ShimID {
					t.Fatalf("alias carries %+v, %v, want this incarnation's proof", alias, decErr)
				}
			case !tc.want && statErr == nil:
				alias, decErr := decodeTombstone(raw)
				if decErr == nil && alias.ShimID == mine.ShimID {
					t.Fatal("the alias was overwritten with this incarnation's proof")
				}
			}
		})
	}
}

type retiringContext struct {
	context.Context
	retire func()
}

func (c *retiringContext) Err() error {
	if c.retire != nil {
		c.retire()
		c.retire = nil
	}
	return c.Context.Err()
}

func TestRecoveryRelist(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	reg := newTestRegistry(t)
	id := Identity{OrgID: "org", SessionID: "session"}
	if err := reg.Put(testRecord(t, id, reg)); err != nil {
		t.Fatal(err)
	}
	ctx := &retiringContext{Context: t.Context(), retire: func() {
		if err := os.Remove(filepath.Join(reg.Dir(), id.RecordName())); err != nil {
			t.Fatal(err)
		}
	}}
	if records, _, err := reg.ScanCleanup(ctx); err != nil || len(records) != 0 {
		t.Error("did not refresh vanished entry")
	}
}

// TestScanCleanupJudgesEachFile pins that a file which cannot be used takes
// nothing away from the evidence in the others.
func TestScanCleanupJudgesEachFile(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	reg := newTestRegistry(t)
	put := func(session string) Identity {
		id := Identity{OrgID: "org", SessionID: session}
		if err := reg.Put(testRecord(t, id, reg)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(reg.Dir(), name), []byte("{"), RecordFileMode); err != nil {
			t.Fatal(err)
		}
	}
	good, moved := put("good"), put("moved")
	if err := os.Rename(filepath.Join(reg.Dir(), moved.RecordName()), filepath.Join(reg.Dir(), "moved.json")); err != nil {
		t.Fatal(err)
	}
	damaged := Identity{OrgID: "org", SessionID: "damaged"}
	ended := Identity{OrgID: "org", SessionID: "ended"}
	if err := reg.PutTombstone(testTombstone(ended, nil)); err != nil {
		t.Fatal(err)
	}
	write(damaged.RecordName())
	write(damaged.TombstoneName())
	write("other.tombstone.json")
	write(damaged.RecordName() + unreadableSuffix)

	entries, tombs, err := reg.ScanCleanup(t.Context())
	if err != nil {
		t.Fatalf("one damaged file failed the list: %v", err)
	}
	got := make(map[string]ScanEntry)
	for _, e := range entries {
		got[e.Name] = e
	}
	if len(got) != 3 {
		t.Errorf("entries = %v, want the good, the damaged and the moved record", got)
	}
	if e := got[good.RecordName()]; e.Err != nil || e.Record.Identity() != good {
		t.Errorf("good record = %+v", e)
	}
	if e := got[damaged.RecordName()]; !errors.Is(e.Err, ErrRecordInvalid) || e.Record.SessionID != "" {
		t.Errorf("damaged record = %+v", e)
	}
	if e := got["moved.json"]; !errors.Is(e.Err, ErrRecordInvalid) || e.Record.Identity() != moved {
		t.Errorf("record under a foreign name = %+v", e)
	}
	if len(tombs) != 1 || tombs[0].Identity() != ended {
		t.Errorf("end records = %+v, want only the readable one", tombs)
	}
}

func TestRegistryRelativeHome(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	reg := newTestRegistry(t)
	rec := testRecord(t, testIdentity(), reg)
	alias := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), alias); err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, alias)
	if err != nil {
		t.Fatal(err)
	}
	rec.ResumeKey = &ResumeKey{CodexHome: relative, ThreadID: "thread"}
	if err := reg.Put(rec); !errors.Is(err, ErrRecordInvalid) {
		t.Errorf("relative home accepted: %v", err)
	}
}

func testTombstone(id Identity, key *ResumeKey) Tombstone {
	return Tombstone{
		SchemaVersion: RecordSchemaVersion, OrgID: id.OrgID, SessionID: id.SessionID,
		ShimID: "shim-1", ProcessEpoch: 1, HarnessPID: 4242, HarnessStartedAt: 17,
		GroupReaped: true, ObservedAtUnixNano: time.Now().UnixNano(), ResumeKey: key,
	}
}

// damageRecord cuts a record short, as a failing disk would.
func damageRecord(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, info.Size()/2); err != nil {
		t.Fatal(err)
	}
}

func widenRecord(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0o644); err != nil { //nolint:gosec // G302: the unsafe mode is the point
		t.Fatal(err)
	}
}

// TestRegistryAlwaysRecordsTheEnd pins that nothing about the live record or the
// conversation home keeps a dead session recorded as living, and that phase
// changes before the end are written under the same conditions.
func TestRegistryAlwaysRecordsTheEnd(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// spoil changes what is on disk after the key was published.
		spoil func(t *testing.T, record, home, link string)
		// unreadable says that the record itself cannot be read any more.
		unreadable bool
	}{
		{name: "damaged record", unreadable: true, spoil: func(t *testing.T, record, _, _ string) {
			t.Helper()
			damageRecord(t, record)
		}},
		{name: "wrong permissions", unreadable: true, spoil: func(t *testing.T, record, _, _ string) {
			t.Helper()
			widenRecord(t, record)
		}},
		{name: "home gone", spoil: func(t *testing.T, _, home, _ string) {
			t.Helper()
			if err := os.RemoveAll(home); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "link gone", spoil: func(t *testing.T, _, _, link string) {
			t.Helper()
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "link and home gone", spoil: func(t *testing.T, _, home, link string) {
			t.Helper()
			if err := errors.Join(os.Remove(link), os.RemoveAll(home)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "link in a circle", spoil: func(t *testing.T, _, home, _ string) {
			t.Helper()
			if err := errors.Join(os.RemoveAll(home), os.Symlink(home, home)); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		for _, phaseChange := range []bool{false, true} {
			name := tc.name + "/end"
			if phaseChange {
				name = tc.name + "/phase change"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				reg := newTestRegistry(t)
				id := testIdentity()
				base := resolvedTempDir(t)
				home, link := filepath.Join(base, "home"), filepath.Join(base, "link")
				if err := errors.Join(os.Mkdir(home, 0o700), os.Symlink(home, link)); err != nil {
					t.Fatal(err)
				}
				rec := testRecord(t, id, reg)
				if err := reg.Put(rec); err != nil {
					t.Fatal(err)
				}
				if err := reg.PutResumeKey(id, ResumeKey{CodexHome: link, ThreadID: "thread"}); err != nil {
					t.Fatal(err)
				}
				// The shim holds what its last write returned.
				held, err := reg.PutRetainingResumeKey(rec)
				if err != nil {
					t.Fatal(err)
				}
				want := ResumeKey{CodexHome: home, ThreadID: "thread"}
				if held == nil || *held != want {
					t.Fatalf("held key = %+v, want %+v", held, want)
				}
				if !tc.unreadable {
					// The published home wins over another spelling of it.
					held = &ResumeKey{CodexHome: link, ThreadID: "thread"}
				}
				path := filepath.Join(reg.Dir(), id.RecordName())
				tc.spoil(t, path, home, link)

				if phaseChange {
					rec.Phase, rec.ResumeKey = shimwire.PhaseOrphaned, held
					if _, err := reg.PutRetainingResumeKey(rec); err != nil {
						t.Fatalf("phase change: %v", err)
					}
					got, err := reg.Get(id)
					if err != nil || got.Phase != shimwire.PhaseOrphaned || got.ResumeKey == nil || *got.ResumeKey != want {
						t.Fatalf("record after the phase change = %+v, key %+v, %v", got, got.ResumeKey, err)
					}
				}
				if err := reg.PutTombstone(testTombstone(id, held)); err != nil {
					t.Fatalf("end not recorded: %v", err)
				}
				tomb, err := reg.GetTombstoneIncarnation(id, "shim-1", 1)
				if err != nil || tomb.ResumeKey == nil || *tomb.ResumeKey != want {
					t.Fatalf("end record key = %+v, %v, want %+v", tomb.ResumeKey, err, want)
				}
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the live record is still there: %v", err)
				}
				// An entry that cannot be read would keep this session in doubt.
				if records, tombs, err := reg.ScanCleanup(t.Context()); err != nil || len(records) != 0 || len(tombs) != 1 {
					t.Errorf("inventory = %d live, %d ended, %v", len(records), len(tombs), err)
				}
			})
		}
	}
}

// TestShimEndsWithoutItsHome drives the same through a running shim whose
// session removed its own temporary home.
func TestShimEndsWithoutItsHome(t *testing.T) {
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}
	t.Parallel()
	dir := shortTempDir(t)
	reg, err := NewRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	id := Identity{OrgID: "org-home", SessionID: "sess-home"}
	sh := startInProcessShim(t, reg, dir, id, 1)
	home := resolvedTempDir(t)
	want := ResumeKey{CodexHome: home, ThreadID: "thread"}
	if err := reg.PutResumeKey(id, want); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(home); err != nil {
		t.Fatal(err)
	}
	sh.disarmOrphan()
	if rec, err := reg.Get(id); err != nil || rec.Phase != shimwire.PhaseRunning || rec.ResumeKey == nil || *rec.ResumeKey != want {
		t.Errorf("phase change not recorded: phase %q, key %+v, %v", rec.Phase, rec.ResumeKey, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
	defer cancel()
	if err := sh.Terminate(ctx); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if tomb, err := reg.GetTombstone(id); err != nil || tomb.ResumeKey == nil || *tomb.ResumeKey != want {
		t.Errorf("end record key = %+v, %v, want %+v", tomb.ResumeKey, err, want)
	}
	if _, err := reg.Get(id); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the live record is still there: %v", err)
	}
}

// TestUnreadableRecordAtTheEnd pins what happens to the file: its bytes are
// kept, and one that names another incarnation is not this end's to withdraw.
func TestUnreadableRecordAtTheEnd(t *testing.T) {
	t.Parallel()
	for _, own := range []bool{true, false} {
		t.Run("own="+strconv.FormatBool(own), func(t *testing.T) {
			t.Parallel()
			reg := newTestRegistry(t)
			id := testIdentity()
			rec := testRecord(t, id, reg)
			if !own {
				rec.ShimID, rec.ProcessEpoch = "shim-2", 2
			}
			if err := reg.Put(rec); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(reg.Dir(), id.RecordName())
			before, err := os.ReadFile(path) //nolint:gosec // G304: a path below this test's own registry
			if err != nil {
				t.Fatal(err)
			}
			widenRecord(t, path)
			if err := reg.PutTombstone(testTombstone(id, nil)); err != nil {
				t.Fatalf("end not recorded: %v", err)
			}
			kept := path
			if own {
				kept += unreadableSuffix
			}
			if after, err := os.ReadFile(kept); err != nil || string(after) != string(before) { //nolint:gosec // G304: as above
				t.Errorf("record not kept at %s: %v", filepath.Base(kept), err)
			}
			if entries, err := reg.Scan(); err != nil || (len(entries) == 0) != own {
				t.Errorf("listing = %d entries, %v", len(entries), err)
			}
		})
	}
}

// TestFirstPublicationNeedsItsHome pins the one write that may refuse a home
// that cannot be resolved. A key that arrives later is kept as it was given.
func TestFirstPublicationNeedsItsHome(t *testing.T) {
	t.Parallel()
	reg := newTestRegistry(t)
	id := testIdentity()
	rec := testRecord(t, id, reg)
	gone := &ResumeKey{CodexHome: filepath.Join(t.TempDir(), "gone"), ThreadID: "thread"}
	rec.ResumeKey = gone
	if err := reg.Put(rec); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first publication = %v, want a missing home", err)
	}
	rec.ResumeKey = nil
	if err := reg.Put(rec); err != nil {
		t.Fatal(err)
	}
	if err := reg.PutResumeKey(id, *gone); err != nil {
		t.Fatalf("PutResumeKey: %v", err)
	}
	if got, err := reg.Get(id); err != nil || got.ResumeKey == nil || *got.ResumeKey != *gone {
		t.Fatalf("key = %+v, %v, want %+v", got.ResumeKey, err, gone)
	}
}
