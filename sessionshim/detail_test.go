package sessionshim

import (
	"crypto/sha256"
	"encoding/json"
	"testing"
)

// TestSessionDetailSidecarContract pins the restorable-detail sidecar: it
// round-trips per launch, refuses malformed envelopes, and is disposed with
// the session sidecar it sits beside.
func TestSessionDetailSidecarContract(t *testing.T) {
	t.Parallel()
	id := testIdentity()
	digest := sha256.Sum256([]byte("read-token"))
	cases := []struct {
		name    string
		sidecar SessionDetailSidecar
		wantErr bool
	}{
		{name: "well formed", sidecar: NewSessionDetailSidecar(id, 3, digest, "worker-1", json.RawMessage(`{"sessionId":"sess-a"}`))},
		{name: "no detail", sidecar: NewSessionDetailSidecar(id, 3, digest, "", nil)},
		{name: "bad digest", sidecar: func() SessionDetailSidecar {
			s := NewSessionDetailSidecar(id, 3, digest, "", nil)
			s.ReadTokenSHA256 = "not-hex"
			return s
		}(), wantErr: true},
		{name: "detail not an object", sidecar: NewSessionDetailSidecar(id, 3, digest, "", json.RawMessage(`"x"`)), wantErr: true},
		{name: "oversized", sidecar: NewSessionDetailSidecar(id, 3, digest, "", json.RawMessage(`{"x":"`+string(make([]byte, MaxRecordBytes))+`"}`)), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reg := newTestRegistry(t)
			err := reg.PutSessionDetailSidecar(tc.sidecar)
			if tc.wantErr {
				if err == nil {
					t.Fatal("PutSessionDetailSidecar accepted a malformed sidecar")
				}
				return
			}
			if err != nil {
				t.Fatalf("PutSessionDetailSidecar: %v", err)
			}
			got, found, err := reg.SessionDetailSidecar(id, 3)
			if err != nil || !found {
				t.Fatalf("SessionDetailSidecar = found %v, err %v", found, err)
			}
			if got.ReadTokenDigest() != digest || got.WorkerID != tc.sidecar.WorkerID {
				t.Fatalf("round trip = %+v, want %+v", got, tc.sidecar)
			}
			if _, found, _ := reg.SessionDetailSidecar(id, 4); found {
				t.Fatal("another epoch read this launch's sidecar")
			}
			if err := reg.RemoveSessionSidecar(id, 3); err != nil {
				t.Fatalf("RemoveSessionSidecar: %v", err)
			}
			if _, found, err := reg.SessionDetailSidecar(id, 3); found || err != nil {
				t.Fatalf("after disposal found %v, err %v; want gone", found, err)
			}
		})
	}
}
