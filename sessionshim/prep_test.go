package sessionshim

import (
	"strings"
	"testing"
	"time"
)

func TestWorkspacePrepSidecarRoundTripAndNonAdoptability(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	reg, err := NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := Identity{OrgID: "org-prep", SessionID: "sess-prep"}
	now := time.Now().UTC()
	want := WorkspacePrepRecord{
		SchemaVersion:        prepSidecarSchemaVersion,
		OrgID:                id.OrgID,
		SessionID:            id.SessionID,
		ProcessEpoch:         3,
		PID:                  4242,
		ProcessStartedAt:     123456789,
		State:                WorkspacePrepPreparing,
		Phase:                WorkspacePrepPhaseClone,
		Detail:               "Receiving objects: 50% (100/200)",
		ProgressSeq:          2,
		BytesObserved:        4096,
		StartedAtUnixNano:    now.UnixNano(),
		LastProgressUnixNano: now.Add(time.Second).UnixNano(),
	}
	if err := reg.PutWorkspacePrep(want); err != nil {
		t.Fatalf("PutWorkspacePrep: %v", err)
	}

	got, found, err := reg.WorkspacePrep(id, 3)
	if err != nil || !found {
		t.Fatalf("WorkspacePrep = (%+v, %v, %v), want found=true, err=nil", got, found, err)
	}
	if got != want {
		t.Fatalf("WorkspacePrep = %+v, want %+v", got, want)
	}

	// Different process epoch must not alias.
	if _, found, err := reg.WorkspacePrep(id, 4); err != nil || found {
		t.Fatalf("WorkspacePrep(epoch=4) = (found=%v, err=%v), want (false, nil)", found, err)
	}

	// Non-adoptability: Scan, ScanTombstones, and ScanWithdrawnAbsences must
	// completely ignore the `.prep` sidecar.
	if entries, err := reg.Scan(); err != nil || len(entries) != 0 {
		t.Fatalf("Scan() = (%+v, %v), want empty slice (prep sidecar must be non-adoptable)", entries, err)
	}
	if tombstones, err := reg.ScanTombstones(); err != nil || len(tombstones) != 0 {
		t.Fatalf("ScanTombstones() = (%+v, %v), want empty slice", tombstones, err)
	}
	if absences, err := reg.ScanWithdrawnAbsences(); err != nil || len(absences) != 0 {
		t.Fatalf("ScanWithdrawnAbsences() = (%+v, %v), want empty slice", absences, err)
	}

	// Remove is idempotent.
	if err := reg.RemoveWorkspacePrep(id, 3); err != nil {
		t.Fatalf("RemoveWorkspacePrep: %v", err)
	}
	if err := reg.RemoveWorkspacePrep(id, 3); err != nil {
		t.Fatalf("RemoveWorkspacePrep (second): %v", err)
	}
	if _, found, err := reg.WorkspacePrep(id, 3); err != nil || found {
		t.Fatalf("WorkspacePrep after remove = (found=%v, err=%v), want (false, nil)", found, err)
	}
}

func TestWorkspacePrepReporterThrottlingAndRealProgressOnly(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	reg, err := NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := Identity{OrgID: "org-rep", SessionID: "sess-rep"}
	proc := ProcessIdentity{PID: 9999, StartedAt: 555}
	clock := time.Unix(1_700_000_000, 0).UTC()
	rep := NewWorkspacePrepReporterWithRegistry(reg, id, 1, proc, time.Second, func() time.Time { return clock })

	if err := rep.Begin(WorkspacePrepPhaseClone, "cloning https://user:secret@example.com/org/repo.git"); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	rec, found, err := reg.WorkspacePrep(id, 1)
	if err != nil || !found {
		t.Fatalf("WorkspacePrep after Begin = (%v, %v)", found, err)
	}
	if rec.State != WorkspacePrepPreparing || rec.Phase != WorkspacePrepPhaseClone || rec.ProgressSeq != 1 {
		t.Fatalf("unexpected record after Begin: %+v", rec)
	}
	if strings.Contains(rec.Detail, "secret") || strings.Contains(rec.Detail, "user:") {
		t.Fatalf("credential leaked into prep detail: %q", rec.Detail)
	}

	// Zero progress (no bytes, no detail, same phase) must NOT advance ProgressSeq
	// even after the throttle interval has passed.
	clock = clock.Add(5 * time.Second)
	if err := rep.Progress(WorkspacePrepPhaseClone, 0, ""); err != nil {
		t.Fatalf("Progress(zero): %v", err)
	}
	rec, _, err = reg.WorkspacePrep(id, 1)
	if err != nil {
		t.Fatalf("WorkspacePrep after zero progress: %v", err)
	}
	if rec.ProgressSeq != 1 {
		t.Fatalf("ProgressSeq advanced to %d on zero progress, want 1", rec.ProgressSeq)
	}

	// Real byte progress within throttle interval accumulates bytes without
	// writing on every chunk, then flushes once interval passes.
	clock = clock.Add(2 * time.Second)
	if err := rep.Progress(WorkspacePrepPhaseClone, 128, "Receiving objects:  10%\rReceiving objects:  20%"); err != nil {
		t.Fatalf("Progress(first chunk): %v", err)
	}
	rec, _, err = reg.WorkspacePrep(id, 1)
	if err != nil {
		t.Fatalf("WorkspacePrep after first chunk: %v", err)
	}
	if rec.ProgressSeq != 2 || rec.BytesObserved != 128 || rec.Detail != "Receiving objects:  20%" {
		t.Fatalf("unexpected record after first chunk: %+v", rec)
	}

	// Sub-interval write is throttled (no disk write yet), but bytes accumulate.
	clock = clock.Add(200 * time.Millisecond)
	if err := rep.Progress(WorkspacePrepPhaseClone, 256, "Receiving objects:  35%"); err != nil {
		t.Fatalf("Progress(throttled chunk): %v", err)
	}
	rec, _, err = reg.WorkspacePrep(id, 1)
	if err != nil {
		t.Fatalf("WorkspacePrep after throttled chunk: %v", err)
	}
	if rec.ProgressSeq != 2 {
		t.Fatalf("ProgressSeq = %d inside throttle window, want 2", rec.ProgressSeq)
	}

	// Phase transition publishes immediately even inside throttle window.
	clock = clock.Add(100 * time.Millisecond)
	if err := rep.Progress(WorkspacePrepPhaseSetup, 64, "installing dependencies"); err != nil {
		t.Fatalf("Progress(phase change): %v", err)
	}
	rec, _, err = reg.WorkspacePrep(id, 1)
	if err != nil {
		t.Fatalf("WorkspacePrep after phase change: %v", err)
	}
	if rec.ProgressSeq != 3 || rec.Phase != WorkspacePrepPhaseSetup || rec.BytesObserved != 128+256+64 {
		t.Fatalf("unexpected record after phase change: %+v", rec)
	}

	// Complete transitions immediately and is idempotent.
	clock = clock.Add(50 * time.Millisecond)
	if err := rep.Complete(); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	rec, _, err = reg.WorkspacePrep(id, 1)
	if err != nil {
		t.Fatalf("WorkspacePrep after Complete: %v", err)
	}
	if rec.State != WorkspacePrepComplete || rec.CompletedAtUnixNano != clock.UnixNano() || rec.ProgressSeq != 4 {
		t.Fatalf("unexpected record after Complete: %+v", rec)
	}
	clock = clock.Add(10 * time.Second)
	if err := rep.Complete(); err != nil {
		t.Fatalf("Complete(second): %v", err)
	}
	if err := rep.Progress(WorkspacePrepPhaseSetup, 500, "ignored after complete"); err != nil {
		t.Fatalf("Progress(after complete): %v", err)
	}
	rec2, _, err := reg.WorkspacePrep(id, 1)
	if err != nil {
		t.Fatalf("WorkspacePrep after idempotent Complete: %v", err)
	}
	if rec2 != rec {
		t.Fatalf("record mutated after Complete: got %+v, want %+v", rec2, rec)
	}
}

func TestWorkspacePrepRecordValidation(t *testing.T) {
	t.Parallel()

	now := time.Now().UnixNano()
	base := func() WorkspacePrepRecord {
		return WorkspacePrepRecord{
			SchemaVersion:        prepSidecarSchemaVersion,
			OrgID:                "org-1",
			SessionID:            "sess-1",
			ProcessEpoch:         1,
			PID:                  100,
			State:                WorkspacePrepPreparing,
			Phase:                WorkspacePrepPhaseClone,
			ProgressSeq:          1,
			StartedAtUnixNano:    now,
			LastProgressUnixNano: now,
		}
	}

	tests := []struct {
		name   string
		mutate func(*WorkspacePrepRecord)
	}{
		{name: "wrong schemaVersion", mutate: func(r *WorkspacePrepRecord) { r.SchemaVersion = 99 }},
		{name: "zero processEpoch", mutate: func(r *WorkspacePrepRecord) { r.ProcessEpoch = 0 }},
		{name: "zero pid", mutate: func(r *WorkspacePrepRecord) { r.PID = 0 }},
		{name: "invalid state", mutate: func(r *WorkspacePrepRecord) { r.State = "unknown" }},
		{name: "complete without completedAt", mutate: func(r *WorkspacePrepRecord) { r.State = WorkspacePrepComplete }},
		{name: "newline in phase", mutate: func(r *WorkspacePrepRecord) { r.Phase = "clone\n" }},
		{name: "newline in detail", mutate: func(r *WorkspacePrepRecord) { r.Detail = "line1\nline2" }},
		{name: "zero timestamps", mutate: func(r *WorkspacePrepRecord) { r.LastProgressUnixNano = 0 }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := base()
			tc.mutate(&rec)
			if err := rec.Validate(); err == nil {
				t.Fatalf("Validate() succeeded for %s, want error", tc.name)
			}
		})
	}
}
