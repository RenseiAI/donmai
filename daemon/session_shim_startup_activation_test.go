package daemon

import (
	"context"
	"slices"
	"testing"

	"github.com/RenseiAI/donmai/attachwire"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// TestACarrierWithAReceiptIsNotOpenedAgain covers a session that cannot take the
// receipt of its carrier at first, as when its shim is slow to store it. The
// carrier is open by then, so the daemon must not ask for it a second time.
func TestACarrierWithAReceiptIsNotOpenedAgain(t *testing.T) {
	t.Parallel()
	const staged = uint64(12)
	for _, tc := range []struct {
		name    string
		settles bool
	}{{"the second try succeeds", true}, {"no try succeeds", false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			omitted := sessionshim.Identity{OrgID: "org", SessionID: "a-omitted"}
			slow := sessionshim.Identity{OrgID: "org", SessionID: "b-slow"}
			var (
				d     *Daemon
				asked [][]string
			)
			// stage sets the Snapshot sequence a receipt for id has to name.
			stage := func(id sessionshim.Identity, seq uint64) {
				d.shims.mu.Lock()
				defer d.shims.mu.Unlock()
				d.shims.pendingSnapshots[id] = sessionshim.ControllerEvent{
					Kind: sessionshim.EventHostFrame, FrameType: attachwire.TypeSnapshot, RequestID: 99, Seq: seq,
				}
			}
			d = New(Options{SessionShim: SessionShimConfig{
				EnableAdoption: true, ControllerID: "controller",
				OnAdoptionPublished: func(_ context.Context, p SessionShimAdoptionPublication) ([]SessionShimCarrierActivationReceipt, error) {
					var sessions []string
					var receipts []SessionShimCarrierActivationReceipt
					for _, carrier := range p.Carriers {
						sessions = append(sessions, carrier.SessionID)
						if len(asked) == 0 && carrier.SessionID == omitted.SessionID {
							continue
						}
						receipts = append(receipts, SessionShimCarrierActivationReceipt{Activation: carrier, AckSeq: staged})
					}
					asked = append(asked, sessions)
					if len(asked) > 1 && tc.settles {
						stage(slow, staged)
					}
					return receipts, nil
				},
			}})
			d.shims.adoptionComplete = true
			d.shims.batchReceipts["org"] = SessionShimAdoptionBatchReceipt{DurableCorrelation: []byte("batch"), AdoptionRevision: "revision"}
			entries := map[sessionshim.Identity]adoptedShim{}
			for _, id := range []sessionshim.Identity{omitted, slow} {
				entry := adoptedShim{carrierBound: true, adoption: SessionShimAdoptionEvidence{
					Identity: id, CarrierCompatible: true,
					Extensions: shimwire.Extensions{Values: map[string]string{shimwire.ExtCarrierEpoch: "7"}},
				}}
				if id == slow && !tc.settles {
					// Only names the controller whose activation failed; it is never used.
					entry.controller = &sessionshim.Controller{}
				}
				entries[id], d.shims.adopted[id] = entry, entry
				d.shims.activationGates[id] = newShimAdoptionGate()
			}
			stage(omitted, staged)
			stage(slow, staged+1)

			if err := d.activateStartupSessionShimCarriers(t.Context(), entries); err != nil {
				t.Fatalf("activate: %v", err)
			}
			want := [][]string{{omitted.SessionID, slow.SessionID}, {omitted.SessionID}}
			if !slices.EqualFunc(asked, want, slices.Equal[[]string]) {
				t.Errorf("asked for %v, want %v", asked, want)
			}
			if !d.shims.adopted[omitted].carrierActivationResolved {
				t.Error("the omitted carrier was not activated when asked for on its own")
			}
			if got := d.shims.adopted[slow].carrierActivationResolved; got != tc.settles {
				t.Errorf("slow session activated = %t, want %t", got, tc.settles)
			}
			// A session that never takes its receipt is recovered on its own, which
			// first tells the embedder that the carrier is lost.
			if got := len(d.shims.startupFailures) == 1; got == tc.settles {
				t.Errorf("%d sessions left to recover, slow session activated = %t", len(d.shims.startupFailures), tc.settles)
			}
		})
	}
}
