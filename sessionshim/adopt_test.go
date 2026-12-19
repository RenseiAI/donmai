package sessionshim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/shimwire"
)

func TestAdoptQuarantinedSessionPreservesCause(t *testing.T) {
	t.Parallel()
	if !peerCredSupported() {
		t.Skip("session shim adoption is unsupported on this platform")
	}

	errPrepareConflict := errors.New("authority refused preparation")
	errLineageConflict := errors.New("lineage permanently refused")

	for _, tc := range []struct {
		name        string
		setup       func(t *testing.T, reg *Registry, dir string, id Identity) AdoptOptions
		wantReason  QuarantineReason
		wantTargets []error
	}{
		{
			name: "preparation-conflict quarantine preserves full error chain",
			setup: func(t *testing.T, reg *Registry, dir string, id Identity) AdoptOptions {
				t.Helper()
				startInProcessShim(t, reg, dir, id, 1)
				return AdoptOptions{
					Registry:     reg,
					ControllerID: "controller-cause-prep",
					Prepare: func(context.Context, AdoptionPreparation) (PreparedAdoption, error) {
						return PreparedAdoption{}, fmt.Errorf("stale handoff: %w", errors.Join(errPrepareConflict, errLineageConflict))
					},
					QuarantinePreparationFailure: func(err error) bool {
						return errors.Is(err, errPrepareConflict)
					},
				}
			},
			wantReason:  QuarantineAdoptionFailed,
			wantTargets: []error{ErrAdoptionPreparation, errPrepareConflict, errLineageConflict},
		},
		{
			name: "generic adoption-failure quarantine preserves ErrAdoptionRefused",
			setup: func(t *testing.T, reg *Registry, dir string, id Identity) AdoptOptions {
				t.Helper()
				startInProcessShim(t, reg, dir, id, 1)
				return AdoptOptions{
					Registry:     reg,
					ControllerID: "controller-cause-generic",
					ExpectedWorkarea: func(Identity) string {
						return filepath.Join(dir, "different-workarea")
					},
				}
			},
			wantReason:  QuarantineIdentityMismatch,
			wantTargets: []error{ErrAdoptionRefused},
		},
		{
			name: "socket-unreachable adoption failure preserves underlying error",
			setup: func(t *testing.T, reg *Registry, dir string, id Identity) AdoptOptions {
				t.Helper()
				proc, err := Self()
				if err != nil {
					t.Fatalf("Self: %v", err)
				}
				rec := Record{
					SchemaVersion:     RecordSchemaVersion,
					OrgID:             id.OrgID,
					SessionID:         id.SessionID,
					ShimID:            "shim-missing-sock",
					ProcessEpoch:      1,
					PID:               proc.PID,
					ProcessStartedAt:  proc.StartedAt,
					ProcessStartTicks: proc.StartTicks,
					BootID:            proc.BootID,
					SocketPath:        filepath.Join(dir, "missing.sock"),
					ProtocolMin:       shimwire.ProtocolMin,
					ProtocolMax:       shimwire.ProtocolMax,
					Phase:             shimwire.PhaseRunning,
					WorkareaPath:      filepath.Join(dir, "workarea"),
					CreatedAtUnixNano: time.Now().UnixNano(),
				}
				if err := reg.Put(rec); err != nil {
					t.Fatalf("Put: %v", err)
				}
				return AdoptOptions{
					Registry:     reg,
					ControllerID: "controller-cause-sock",
					DialTimeout:  time.Second,
				}
			},
			wantReason:  QuarantineSocketUnreachable,
			wantTargets: []error{fs.ErrNotExist},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := shortTempDir(t)
			reg, err := NewRegistry(dir)
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}
			id := Identity{OrgID: "org-cause", SessionID: "sess-cause"}
			opts := tc.setup(t, reg, dir, id)

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			res, err := Adopt(ctx, opts)
			if err != nil {
				t.Fatalf("Adopt: %v", err)
			}
			defer res.Close()

			if len(res.Adopted) != 0 {
				t.Fatalf("adopted %d controllers, want 0", len(res.Adopted))
			}
			if len(res.Quarantined) != 1 {
				t.Fatalf("quarantined %d sessions, want 1: %+v", len(res.Quarantined), res.Quarantined)
			}
			q := res.Quarantined[0]
			if q.Reason != tc.wantReason {
				t.Fatalf("quarantine reason = %q, want %q", q.Reason, tc.wantReason)
			}
			if q.Cause == nil {
				t.Fatal("QuarantinedSession.Cause is nil, want the original adoption error chain")
			}
			for _, target := range tc.wantTargets {
				if !errors.Is(q.Cause, target) {
					t.Errorf("errors.Is(q.Cause, %v) = false (cause = %v)", target, q.Cause)
				}
			}
		})
	}
}

func TestQuarantinedSessionJSONOmitsCause(t *testing.T) {
	t.Parallel()

	if !QuarantineLineageConflict.Known() {
		t.Fatalf("QuarantineLineageConflict (%q) is not in the closed registry", QuarantineLineageConflict)
	}
	if QuarantineLineageConflict != QuarantineReason("lineage_conflict") {
		t.Fatalf("QuarantineLineageConflict = %q, want %q", QuarantineLineageConflict, "lineage_conflict")
	}

	now := time.Unix(1_700_000_100, 0)
	rec := Record{
		OrgID:             "org-json",
		SessionID:         "sess-json",
		ShimID:            "shim-json",
		ProcessEpoch:      7,
		ProtocolMin:       1,
		ProtocolMax:       3,
		Phase:             shimwire.PhaseRunning,
		CreatedAtUnixNano: now.Add(-45 * time.Second).UnixNano(),
	}

	for _, reason := range []QuarantineReason{
		QuarantineProtocolMismatch,
		QuarantineSocketUnreachable,
		QuarantineAdoptionFailed,
		QuarantineDurableAckTimeout,
		QuarantineLineageConflict,
	} {
		t.Run(string(reason), func(t *testing.T) {
			t.Parallel()
			withoutCause := NewQuarantinedSession(rec, reason, "authority refused lineage", now)
			withCause := withoutCause
			withCause.Cause = fmt.Errorf("underlying cause: %w", os.ErrPermission)

			rawWithout, err := json.Marshal(withoutCause)
			if err != nil {
				t.Fatalf("json.Marshal(withoutCause): %v", err)
			}
			rawWith, err := json.Marshal(withCause)
			if err != nil {
				t.Fatalf("json.Marshal(withCause): %v", err)
			}
			if !bytes.Equal(rawWithout, rawWith) {
				t.Fatalf("JSON changed when Cause was set:\nwithout: %s\nwith:    %s", rawWithout, rawWith)
			}
			if strings.Contains(strings.ToLower(string(rawWith)), "cause") {
				t.Fatalf("serialized JSON unexpectedly contains cause field: %s", rawWith)
			}
		})
	}
}
