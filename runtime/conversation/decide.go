package conversation

import "time"

// Mode is a resume mode.
type Mode string

// Resume modes. Auto is the default: native when every precondition holds,
// otherwise lossy with the failed preconditions reported. Native is strict:
// any failed precondition refuses. Lossy always starts a fresh conversation
// seeded with a briefing (built elsewhere).
const (
	ModeAuto   Mode = "auto"
	ModeNative Mode = "native"
	ModeLossy  Mode = "lossy"
)

// ParseMode maps a request value onto a Mode; empty is Auto.
func ParseMode(s string) (Mode, bool) {
	switch Mode(s) {
	case "", ModeAuto:
		return ModeAuto, true
	case ModeNative, ModeLossy:
		return Mode(s), true
	}
	return "", false
}

// Reason codes. The list is closed (ADR-2026-11-23, 2026-12-17 amendment).
const (
	ReasonStateMissing                = "state_missing"
	ReasonStateCorrupt                = "state_corrupt"
	ReasonStateUnreadable             = "state_unreadable"
	ReasonStateExpired                = "state_expired"
	ReasonDiscoveryAmbiguous          = "discovery_ambiguous"
	ReasonDiscoveryIncomplete         = "discovery_incomplete"
	ReasonDiscoverySubagentOnly       = "discovery_subagent_only"
	ReasonCandidateChanged            = "candidate_changed"
	ReasonUnsupportedHarness          = "unsupported_harness"
	ReasonHarnessMismatch             = "harness_mismatch"
	ReasonCredentialMismatch          = "credential_mismatch"   //nolint:gosec // G101: a reason code, not a credential.
	ReasonCredentialUnverified        = "credential_unverified" //nolint:gosec // G101: a reason code, not a credential.
	ReasonPredecessorRunning          = "predecessor_running"
	ReasonPredecessorLivenessUnproven = "predecessor_liveness_unproven"
	// ReasonHarnessResumeUnconfirmed is recorded on a successor's capture,
	// not returned by Decide: an auto resume whose harness did not start
	// the resume, or started a conversation other than the requested one.
	// The successor runs as a fresh conversation (lossy).
	ReasonHarnessResumeUnconfirmed = "harness_resume_unconfirmed"
)

// Reason is one failed precondition.
type Reason struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Liveness is what the host knows about the predecessor's process.
type Liveness int

// Liveness values.
const (
	// LivenessEnded: the record carries an end.
	LivenessEnded Liveness = iota
	// LivenessRunning: the host still runs the session.
	LivenessRunning
	// LivenessProvenDead: no end was recorded, the host does not run the
	// session, and its recorded harness process is gone. The caller closes
	// the record as failed before deciding.
	LivenessProvenDead
	// LivenessUnproven: no end was recorded and the host cannot prove the
	// harness process is gone.
	LivenessUnproven
)

// Request is a resume decision's input from the caller.
type Request struct {
	Mode Mode
	// Harness is the successor's harness; empty means the predecessor's.
	Harness string
	// Credential is the successor's credential identity: an API key's
	// digest or the host login's account identity. Unknown cannot prove the
	// same account and reports credential_unverified.
	Credential Credential
	// CredentialPending requires the runner to verify the successor before launch.
	CredentialPending bool
}

// Decision is the outcome: the mode the successor starts in, or a refusal.
type Decision struct {
	// Mode is ModeNative or ModeLossy; empty when Refused.
	Mode    Mode     `json:"mode,omitempty"`
	Refused bool     `json:"refused"`
	Reasons []Reason `json:"reasons,omitempty"`
}

// SupportedHarness reports whether native resume is implemented for h.
func SupportedHarness(h string) bool { return h == HarnessCodex || h == HarnessClaude }

// ResumeCapableAdapterVersions are the adapter versions whose native resume
// fixture passes in the capability matrix (the matrix test pins the two
// lists equal). A recorded adapter version outside it is not resume-capable.
var ResumeCapableAdapterVersions = map[string]bool{
	"claude-code/headless/tool-lifecycle-v1":    true,
	"claude-code/interactive/tool-lifecycle-v2": true,
	"codex/headless/tool-lifecycle-v1":          true,
	"codex/interactive/tool-lifecycle-v1":       true,
	"codex/interactive/tool-lifecycle-v2":       true,
}

// resumeCapable reports whether rec's harness and adapter version can be
// resumed natively. A record without an adapter version is judged by its
// harness alone.
func resumeCapable(rec *Record) bool {
	if !SupportedHarness(rec.Harness) {
		return false
	}
	return rec.AdapterVersion == "" || ResumeCapableAdapterVersions[rec.AdapterVersion]
}

// Decide applies the preconditions to the predecessor's record. rec is nil
// when the host holds no record. stateReadable reports whether the retained
// copy is present on disk.
func Decide(rec *Record, stateReadable bool, liveness Liveness, req Request, now time.Time) Decision {
	return DecideWithStateReason(rec, stateReadable, nil, liveness, req, now)
}

// DecideWithStateReason is like Decide but replaces the generic state_missing
// reason with stateReason when rec is nil and the resolver already classified
// why state is unavailable (for example state_corrupt, state_unreadable,
// discovery_ambiguous, discovery_subagent_only, or candidate_changed).
func DecideWithStateReason(rec *Record, stateReadable bool, stateReason *Reason, liveness Liveness, req Request, now time.Time) Decision {
	// Two writers on one branch are never acceptable, whatever the mode.
	switch liveness {
	case LivenessRunning:
		return Decision{Refused: true, Reasons: []Reason{{ReasonPredecessorRunning, "the original session is still running on this host"}}}
	case LivenessUnproven:
		return Decision{Refused: true, Reasons: []Reason{{ReasonPredecessorLivenessUnproven, "the original session recorded no end and this host cannot prove its harness process is gone"}}}
	}
	if req.Mode == ModeLossy {
		return Decision{Mode: ModeLossy}
	}
	var reasons []Reason
	switch {
	case rec == nil && stateReason != nil:
		reasons = append(reasons, *stateReason)
	case rec == nil:
		reasons = append(reasons, Reason{ReasonStateMissing, "this host holds no conversation record for the session"})
	case rec.Expired(now):
		reasons = append(reasons, Reason{ReasonStateExpired, "the retained conversation passed its retention period"})
	case !rec.Retained || !stateReadable:
		if stateReason != nil {
			reasons = append(reasons, *stateReason)
		} else {
			reasons = append(reasons, Reason{ReasonStateMissing, "no retained conversation state is readable on this host"})
		}
	}
	if rec != nil {
		if !resumeCapable(rec) {
			reasons = append(reasons, Reason{ReasonUnsupportedHarness, "native resume is not qualified for " + rec.Harness + " adapter " + rec.AdapterVersion})
		}
		if req.Harness != "" && req.Harness != rec.Harness {
			reasons = append(reasons, Reason{ReasonHarnessMismatch, "the successor harness " + req.Harness + " cannot load a " + rec.Harness + " conversation"})
		}
		switch {
		case !rec.Credential.Known():
			reasons = append(reasons, Reason{ReasonCredentialUnverified, "the original session recorded no credential identity"})
		case req.CredentialPending && !req.Credential.Known():
		// The runner receives the required fingerprint with the staged state.
		case !req.Credential.Known():
			reasons = append(reasons, Reason{ReasonCredentialUnverified, "the successor's account or key cannot be identified"})
		case req.Credential != rec.Credential:
			reasons = append(reasons, Reason{ReasonCredentialMismatch, "the successor runs with a different account or key"})
		}
	}
	if len(reasons) == 0 {
		return Decision{Mode: ModeNative}
	}
	if req.Mode == ModeNative {
		return Decision{Refused: true, Reasons: reasons}
	}
	return Decision{Mode: ModeLossy, Reasons: reasons}
}
