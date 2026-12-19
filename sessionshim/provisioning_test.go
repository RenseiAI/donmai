package sessionshim

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"
)

func TestProvisioningProgressRoundTripAndInvisibleToScan(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	reg, err := NewRegistry(dir)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	id := Identity{OrgID: "org-prov", SessionID: "sess-prov"}
	proc := ProcessIdentity{PID: 4321, StartedAt: 999_000}
	now := time.Date(2026, 12, 19, 10, 0, 0, 123456789, time.UTC)

	if strings.HasSuffix(provisioningProgressName(id, 1), recordSuffix) {
		t.Fatalf("provisioning filename %q ends with %q; Scan would enumerate it as a live shim",
			provisioningProgressName(id, 1), recordSuffix)
	}
	if strings.HasSuffix(provisioningProgressName(id, 1), tombstoneSuffix) {
		t.Fatalf("provisioning filename %q ends with %q; ScanTombstones would enumerate it",
			provisioningProgressName(id, 1), tombstoneSuffix)
	}

	if _, ok, err := reg.ProvisioningProgress(id, 1); err != nil || ok {
		t.Fatalf("absent ProvisioningProgress = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	want := NewProvisioningProgress(id, 1, proc, ProvisioningPhaseClone, now)
	if err := reg.PutProvisioningProgress(want); err != nil {
		t.Fatalf("PutProvisioningProgress: %v", err)
	}

	got, ok, err := reg.ProvisioningProgress(id, 1)
	if err != nil || !ok {
		t.Fatalf("ProvisioningProgress = (%+v, %v, %v), want found", got, ok, err)
	}
	if got != want {
		t.Fatalf("ProvisioningProgress = %+v, want %+v", got, want)
	}
	if got.IsComplete() {
		t.Error("clone phase reported IsComplete()=true, want false")
	}

	// Different epoch must not alias.
	if _, ok, err := reg.ProvisioningProgress(id, 2); err != nil || ok {
		t.Fatalf("different epoch ProvisioningProgress = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	// A provisional record must NEVER appear in Registry.Scan, ScanTombstones,
	// or Registry.Get (adoption, quarantine, or tombstoning on daemon restart).
	entries, err := reg.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("Scan returned %d entries for a provisional record, want 0: %+v", len(entries), entries)
	}
	tombstones, err := reg.ScanTombstones()
	if err != nil {
		t.Fatalf("ScanTombstones: %v", err)
	}
	if len(tombstones) != 0 {
		t.Fatalf("ScanTombstones returned %d entries for a provisional record, want 0", len(tombstones))
	}
	if _, err := reg.Get(id); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Get(%s) = %v, want fs.ErrNotExist", id, err)
	}

	// Advance to harness phase (provisioning complete).
	done := NewProvisioningProgress(id, 1, proc, ProvisioningPhaseHarness, now.Add(time.Second))
	if err := reg.PutProvisioningProgress(done); err != nil {
		t.Fatalf("PutProvisioningProgress(harness): %v", err)
	}
	got, ok, err = reg.ProvisioningProgress(id, 1)
	if err != nil || !ok {
		t.Fatalf("ProvisioningProgress(harness) = (%+v, %v, %v), want found", got, ok, err)
	}
	if !got.IsComplete() {
		t.Error("harness phase reported IsComplete()=false, want true")
	}

	// Remove is idempotent.
	if err := reg.RemoveProvisioningProgress(id, 1); err != nil {
		t.Fatalf("RemoveProvisioningProgress: %v", err)
	}
	if err := reg.RemoveProvisioningProgress(id, 1); err != nil {
		t.Fatalf("second RemoveProvisioningProgress: %v", err)
	}
	if _, ok, err := reg.ProvisioningProgress(id, 1); err != nil || ok {
		t.Fatalf("after remove ProvisioningProgress = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
}

func TestProvisioningProgressValidation(t *testing.T) {
	t.Parallel()

	id := Identity{OrgID: "org-v", SessionID: "sess-v"}
	proc := ProcessIdentity{PID: 10, StartedAt: 55}
	base := NewProvisioningProgress(id, 1, proc, ProvisioningPhaseClone, time.Now())

	tests := []struct {
		name   string
		mutate func(*ProvisioningProgress)
	}{
		{"wrong schema version", func(p *ProvisioningProgress) { p.SchemaVersion = 99 }},
		{"empty org", func(p *ProvisioningProgress) { p.OrgID = "" }},
		{"empty session", func(p *ProvisioningProgress) { p.SessionID = "" }},
		{"zero epoch", func(p *ProvisioningProgress) { p.ProcessEpoch = 0 }},
		{"unknown phase", func(p *ProvisioningProgress) { p.Phase = "unknown" }},
		{"missing timestamp", func(p *ProvisioningProgress) { p.UpdatedAtUnixNano = 0 }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := base
			tc.mutate(&p)
			if err := p.Validate(); err == nil {
				t.Fatalf("Validate() succeeded for %s, want error", tc.name)
			}
		})
	}
}
