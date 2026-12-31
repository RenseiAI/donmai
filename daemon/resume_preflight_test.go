package daemon

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/executioncell"
)

// TestAcceptWorkForwardsTheResumeToExecutionPreflight pins the host's half of
// a resumed session's first message: the plan is compiled from the preflight
// input, so the native resume block and the briefing must be in it.
func TestAcceptWorkForwardsTheResumeToExecutionPreflight(t *testing.T) {
	admission, cell := claimBoundAdmission(t)
	provider := &stubClaimGateProvider{realityJSON: mustMarshal(t, executioncell.ClaimLocalReality{
		PlacementID: "worker-local", HarnessAvailable: true, EndpointReachable: true,
		AuthBindingAvailable: true, AvailableCapabilities: cell.GrantedCapabilities,
		EvidenceTier: cell.EvidenceTier, RuntimeInventoryDigest: strings.Repeat("e", 64),
	})}
	d := startClaimGateDaemon(t, provider)
	resume := agent.NativeResume{ConversationID: "thread-1", StagedPath: "/staged", Prompt: "go on", Briefing: "carry-over"}
	detail := &SessionDetail{
		SessionID: "request-claim-gate-1", WorkerID: "worker-local",
		AdmissionReceipt: admission.Bytes(), EffectiveCell: mustMarshal(t, cell),
		ExecutionRuntimeBinding: mustMarshal(t, executioncell.RuntimeBinding{
			ContractVersion: executioncell.RuntimeBindingContractVersion,
			RequestID:       "request-claim-gate-1", WorkerID: "worker-local",
			PlacementID: "worker-local", ClaimID: "claim-resume",
		}),
		ResumeHasPrompt: true, NativeResume: &resume, ResumeBriefing: "briefing",
	}
	if _, err := d.AcceptWorkWithDetail(SessionSpec{SessionID: detail.SessionID, ProjectID: "resume-project"}, detail); err != nil {
		t.Fatalf("AcceptWorkWithDetail: %v", err)
	}
	input := provider.lastPreflightInput.Load()
	if input == nil {
		t.Fatal("preflight compiler received no input")
	}
	var wire struct {
		ResumeHasPrompt bool                `json:"resumeHasPrompt"`
		NativeResume    *agent.NativeResume `json:"nativeResume"`
		ResumeBriefing  string              `json:"resumeBriefing"`
	}
	if err := json.Unmarshal(*input, &wire); err != nil {
		t.Fatalf("decode preflight input: %v", err)
	}
	if !wire.ResumeHasPrompt || wire.NativeResume == nil || *wire.NativeResume != resume || wire.ResumeBriefing != "briefing" {
		t.Fatalf("preflight input resumes with %+v and %q, want %+v and the briefing", wire.NativeResume, wire.ResumeBriefing, resume)
	}
}
