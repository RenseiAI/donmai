//go:build darwin || linux

package daemon

import (
	"testing"
	"time"

	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// A consumer compares the adoption evidence with what it prepared. The move
// capability is a matter between daemon and shim and must stay out of it.
func TestMoveCapabilityStaysOutOfAdoptionEvidence(t *testing.T) {
	t.Parallel()
	for _, workload := range []sessionshim.Workload{sessionshim.WorkloadInteractive, sessionshim.WorkloadHeadless} {
		t.Run(string(workload), func(t *testing.T) {
			t.Parallel()
			registry, err := sessionshim.NewRegistry(shortShimTestDir(t))
			if err != nil {
				t.Fatal(err)
			}
			id := sessionshim.Identity{OrgID: "org", SessionID: "evidence"}
			orphan := sessionshim.OrphanPolicy{Deadline: 30 * time.Second, TerminationGrace: time.Second}
			if workload == sessionshim.WorkloadInteractive {
				shim, err := sessionshim.Start(sessionshim.Options{Identity: id, Registry: registry, ProcessEpoch: 1, Spec: ptyhost.Spec{Command: []string{"cat"}}, Orphan: orphan})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = shim.Terminate(t.Context()) }()
			} else {
				proc := sessionshim.NewInProcessRunner(func() {})
				shim, err := sessionshim.StartHeadless(sessionshim.HeadlessOptions{Identity: id, Registry: registry, ProcessEpoch: 1, Runner: proc, Orphan: orphan})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { proc.Finish(sessionshim.RunnerExit{}); _ = shim.Close() }()
			}
			d := &Daemon{shims: newSessionShimState()}
			for _, stage := range []struct{ name, epoch string }{{"launch", "7"}, {"takeover", "8"}} {
				rec, err := registry.Get(id)
				if err != nil {
					t.Fatal(err)
				}
				prepared := shimwire.Extensions{Values: map[string]string{shimwire.ExtCarrierEpoch: stage.epoch}}
				ctrl, err := sessionshim.Dial(t.Context(), rec, sessionshim.ControllerOptions{ControllerID: stage.name, Workload: workload, PrepareAdoption: func(in sessionshim.AdoptionPreparation) (sessionshim.PreparedAdoption, error) {
					resume := in.LastHostSeq + 1
					return sessionshim.PreparedAdoption{Extensions: prepared, ResumeFrom: &resume}, nil
				}})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = ctrl.Close() }()
				if offered, _ := ctrl.Hello().Extensions.Get(shimwire.ExtMoveGroupExit); offered != "1" {
					t.Fatalf("%s: the shim did not offer the move capability", stage.name)
				}
				evidence, err := d.sessionShimAdoptionEvidenceForGate(t.Context(), ctrl, SessionShimAdoptionPreparationResult{PreparedAdoption: sessionshim.PreparedAdoption{Extensions: prepared}}, "host", newShimAdoptionGate())
				if err != nil {
					t.Fatal(err)
				}
				if !evidence.Extensions.ExactEqual(prepared) {
					t.Errorf("%s: evidence %v, want the prepared %v", stage.name, evidence.Extensions, prepared)
				}
			}
		})
	}
}
