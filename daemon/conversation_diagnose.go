package daemon

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"
)

// ConversationDiagnoseRequest carries the optional parameters for a
// non-mutating conversation resume diagnostic check.
type ConversationDiagnoseRequest struct {
	EndpointBound, PlatformGateway bool
	Interactive                    bool
	RequireSameAccount             bool
	OrganizationID                 string
	Mode                           string
	Harness                        string
	ConversationID                 string
	Cwd                            string
	Branch                         string
}

// DiagnosticDiscovery reports how the resolver located (or failed to locate)
// the predecessor's conversation state.
type DiagnosticDiscovery struct {
	Status           string `json:"status"`
	Source           string `json:"source,omitempty"`
	Harness          string `json:"harness,omitempty"`
	ConversationID   string `json:"conversationId,omitempty"`
	CandidatePath    string `json:"candidatePath,omitempty"`
	CandidateBinding string `json:"candidateBinding,omitempty"`
	Matches          int    `json:"matches,omitempty"`
	SubagentMatches  int    `json:"subagentMatches,omitempty"`
	Reason           string `json:"reason,omitempty"`
	Message          string `json:"message,omitempty"`
}

// DiagnosticIdentity reports a secret-free credential identity outcome
// (either historical predecessor proof or current host/request identity).
type DiagnosticIdentity struct {
	Status            string `json:"status"`
	Source            string `json:"source,omitempty"`
	Kind              string `json:"kind,omitempty"`
	Fingerprint       string `json:"fingerprint,omitempty"`
	MatchesHistorical *bool  `json:"matchesHistorical,omitempty"`
	Reason            string `json:"reason,omitempty"`
	Message           string `json:"message,omitempty"`
}

// DiagnosticLiveness reports the predecessor's process/shim liveness proof.
type DiagnosticLiveness struct {
	Status       string     `json:"status"`
	Evidence     string     `json:"evidence"`
	ProvablyDead bool       `json:"provablyDead"`
	EndedAt      *time.Time `json:"endedAt,omitempty"`
	ResumedBy    string     `json:"resumedBy,omitempty"`
	Reason       string     `json:"reason,omitempty"`
	Message      string     `json:"message,omitempty"`
}

// DiagnosticRetention reports the durable store record and retention state.
type DiagnosticRetention struct {
	RecordStatus    string     `json:"recordStatus"`
	Retained        bool       `json:"retained"`
	Readable        bool       `json:"readable"`
	RetainedFiles   int        `json:"retainedFiles,omitempty"`
	OriginalEndedAt *time.Time `json:"originalEndedAt,omitempty"`
	RetainUntil     *time.Time `json:"retainUntil,omitempty"`
	Expired         bool       `json:"expired"`
	Reason          string     `json:"reason,omitempty"`
	Message         string     `json:"message,omitempty"`
}

// DiagnosticWorkspace reports what is observed about the original workspace
// and branch (extensible for branch-tip verification in subsequent slices).
type DiagnosticWorkspace struct {
	Status         string `json:"status"`
	OriginalCwd    string `json:"originalCwd,omitempty"`
	WorktreeExists bool   `json:"worktreeExists"`
	Branch         string `json:"branch,omitempty"`
	Repository     string `json:"repository,omitempty"`
	Message        string `json:"message,omitempty"`
}

// ConversationDiagnoseResponse is the structured response from
// GET /api/daemon/sessions/<id>/conversation/diagnose. It is strictly
// non-mutating and reports separate outcomes for discovery, historical
// identity, current identity, liveness, retention, and workspace.
type ConversationDiagnoseResponse struct {
	LaunchAssumption   string                `json:"launchAssumption,omitempty"`
	SessionID          string                `json:"sessionId"`
	InheritedFrom      string                `json:"inheritedFrom,omitempty"`
	OrganizationID     string                `json:"organizationId,omitempty"`
	Mode               string                `json:"mode,omitempty"`
	EligibleNative     bool                  `json:"eligibleNative"`
	LoginStatus        string                `json:"loginStatus,omitempty"`
	Reasons            []conversation.Reason `json:"reasons,omitempty"`
	Discovery          DiagnosticDiscovery   `json:"discovery"`
	HistoricalIdentity DiagnosticIdentity    `json:"historicalIdentity"`
	CurrentIdentity    DiagnosticIdentity    `json:"currentIdentity"`
	Liveness           DiagnosticLiveness    `json:"liveness"`
	Retention          DiagnosticRetention   `json:"retention"`
	Workspace          DiagnosticWorkspace   `json:"workspace"`
}

func conversationRequestOrg(r *http.Request) string {
	for _, value := range []string{r.URL.Query().Get("organizationId"), r.URL.Query().Get("org"), r.Header.Get("X-Donmai-Org")} {
		if org := strings.TrimSpace(value); org != "" {
			return org
		}
	}
	return ""
}

// handleConversationDiagnose serves
// GET /api/daemon/sessions/<id>/conversation/diagnose. It is strictly
// read-only and never writes to disk or mutates daemon state.
func (s *Server) handleConversationDiagnose(w http.ResponseWriter, r *http.Request, id string) {
	q := r.URL.Query()
	orgID := conversationRequestOrg(r)
	resp, status := s.daemon.DiagnoseConversation(id, ConversationDiagnoseRequest{
		OrganizationID:     orgID,
		Interactive:        q.Get("interactive") == "true",
		EndpointBound:      q.Get("endpointBound") == "true",
		PlatformGateway:    q.Get("platformGateway") == "true",
		RequireSameAccount: q.Get("requireSameAccount") == "true",
		Mode:               strings.TrimSpace(q.Get("mode")),
		Harness:            strings.TrimSpace(q.Get("harness")),
		ConversationID:     strings.TrimSpace(q.Get("conversationId")),
		Cwd:                strings.TrimSpace(q.Get("cwd")),
		Branch:             strings.TrimSpace(q.Get("branch")),
	})
	writeJSON(w, status, resp)
}

// DiagnoseConversation runs the shared read-only resolver for predecessorID
// and reports separate structured outcomes for discovery, historical
// identity, current identity, liveness, retention, and workspace. It
// performs zero mutations to disk or daemon state.
func (d *Daemon) DiagnoseConversation(predecessorID string, req ConversationDiagnoseRequest) (*ConversationDiagnoseResponse, int) {
	mode, ok := conversation.ParseMode(req.Mode)
	if !ok {
		return &ConversationDiagnoseResponse{
			SessionID:      predecessorID,
			OrganizationID: strings.TrimSpace(req.OrganizationID),
			Reasons:        []conversation.Reason{{Code: reasonInvalidRequest, Message: fmt.Sprintf("unknown mode %q", req.Mode)}},
		}, http.StatusBadRequest
	}
	res := d.resolveResume(resumeInput{
		predecessorID:      predecessorID,
		interactive:        req.Interactive,
		endpointBound:      req.EndpointBound,
		platformGateway:    req.PlatformGateway,
		requireSameAccount: req.RequireSameAccount,
		mode:               mode,
		harness:            strings.TrimSpace(req.Harness),
		conversationID:     strings.TrimSpace(req.ConversationID),
		cwd:                strings.TrimSpace(req.Cwd),
		orgID:              strings.TrimSpace(req.OrganizationID),
	})

	ev := res.eval
	resp := &ConversationDiagnoseResponse{
		SessionID:          predecessorID,
		InheritedFrom:      res.inheritedFrom,
		OrganizationID:     strings.TrimSpace(req.OrganizationID),
		Mode:               string(ev.mode),
		EligibleNative:     !ev.refused && ev.mode == conversation.ModeNative,
		LoginStatus:        ev.loginStatus,
		Reasons:            ev.reasons,
		Discovery:          buildDiagnosticDiscovery(res),
		HistoricalIdentity: buildHistoricalIdentity(res),
		LaunchAssumption:   res.eval.launchAssumption,
		CurrentIdentity:    buildCurrentIdentity(res),
		Liveness:           buildDiagnosticLiveness(res),
		Retention:          buildDiagnosticRetention(res),
		Workspace:          buildDiagnosticWorkspace(d.conversationWorktreeRoot(), res, req.Branch),
	}
	return resp, http.StatusOK
}

func buildDiagnosticDiscovery(res resumeResolution) DiagnosticDiscovery {
	out := DiagnosticDiscovery{
		Status:           res.discoveryStatus,
		Source:           res.discoverySource,
		Harness:          res.eval.harness,
		ConversationID:   res.eval.conversationID,
		CandidatePath:    res.discoveryPath,
		CandidateBinding: res.discoveryBinding,
		Matches:          res.discoveryMatches,
		SubagentMatches:  res.discoverySubagents,
		Reason:           res.discoveryReason,
		Message:          res.discoveryMessage,
	}
	if out.Status == "" {
		out.Status = "not_found"
	}
	return out
}

func buildHistoricalIdentity(res resumeResolution) DiagnosticIdentity {
	if res.eval.rec == nil && res.candidate == nil && !res.eval.conversationCredential.Known() {
		return DiagnosticIdentity{
			Status:  "not_applicable",
			Message: "no predecessor record or candidate available to verify historical account",
		}
	}
	proof := res.historicalProof
	switch proof.Status {
	case conversation.AccountProofVerified:
		return DiagnosticIdentity{
			Status:      "verified",
			Source:      proof.Source,
			Kind:        proof.Credential.Kind,
			Fingerprint: proof.Credential.Fingerprint,
		}
	case conversation.AccountProofConflict:
		msg := "conflicting historical account evidence"
		if proof.Err != nil {
			msg = proof.Err.Error()
		}
		return DiagnosticIdentity{
			Status:  "conflict",
			Reason:  conversation.ReasonCredentialUnverified,
			Message: msg,
		}
	case conversation.AccountProofUntrusted:
		msg := "historical account evidence failed ownership or symlink verification"
		if proof.Err != nil {
			msg = proof.Err.Error()
		}
		return DiagnosticIdentity{
			Status:  "unverified",
			Reason:  conversation.ReasonCredentialUnverified,
			Message: msg,
		}
	default:
		return DiagnosticIdentity{
			Status:  "unverified",
			Reason:  conversation.ReasonCredentialUnverified,
			Message: "no verified historical account proof recorded for the predecessor",
		}
	}
}

func buildCurrentIdentity(res resumeResolution) DiagnosticIdentity {
	if res.eval.credentialSource == "runner" {
		return DiagnosticIdentity{Status: "pending", Source: "runner", Message: "the runner must verify the account before launch"}
	}
	cred := res.eval.credential
	if !cred.Known() {
		if res.eval.harness == "" {
			return DiagnosticIdentity{
				Status:  "not_applicable",
				Message: "harness is unknown; current host identity not evaluated",
			}
		}
		return DiagnosticIdentity{
			Status:  "unverified",
			Source:  res.eval.credentialSource,
			Reason:  conversation.ReasonCredentialUnverified,
			Message: "current host credential identity for " + res.eval.harness + " could not be determined",
		}
	}
	out := DiagnosticIdentity{
		Status:      "verified",
		Source:      res.eval.credentialSource,
		Kind:        cred.Kind,
		Fingerprint: cred.Fingerprint,
	}
	if res.historicalProof.Status == conversation.AccountProofVerified && res.historicalProof.Credential.Known() {
		match := cred == res.historicalProof.Credential
		out.MatchesHistorical = &match
		if !match {
			out.Status = "mismatch"
			out.Reason = conversation.ReasonCredentialMismatch
			out.Message = "current identity does not match the predecessor's historical account"
		}
	}
	return out
}

func buildDiagnosticLiveness(res resumeResolution) DiagnosticLiveness {
	out := DiagnosticLiveness{
		Status:       res.eval.predecessor,
		Evidence:     res.eval.evidence,
		ProvablyDead: res.provablyDead,
		ResumedBy:    res.eval.resumedBy,
	}
	if !res.livenessEndedAt.IsZero() {
		t := res.livenessEndedAt
		out.EndedAt = &t
	} else if res.eval.rec != nil && res.eval.rec.EndedAt != nil {
		t := *res.eval.rec.EndedAt
		out.EndedAt = &t
	}
	switch res.liveness {
	case conversation.LivenessRunning:
		out.Reason = conversation.ReasonPredecessorRunning
		out.Message = "predecessor session or its private home owner is still running"
	case conversation.LivenessUnproven:
		out.Reason = conversation.ReasonPredecessorLivenessUnproven
		out.Message = "predecessor liveness cannot be proven dead"
	default:
		if out.ResumedBy != "" {
			out.Reason = conversation.ReasonPredecessorAlreadyResumed
			out.Message = "predecessor was already resumed by session " + out.ResumedBy
		}
	}
	return out
}

func buildDiagnosticRetention(res resumeResolution) DiagnosticRetention {
	out := DiagnosticRetention{
		RecordStatus: string(res.recordState),
		Readable:     res.stateReadable,
	}
	switch res.recordState {
	case conversation.RecordStateCorrupt:
		out.Reason = conversation.ReasonStateCorrupt
		if res.recordErr != nil {
			out.Message = res.recordErr.Error()
		}
		return out
	case conversation.RecordStateUnreadable:
		out.Reason = conversation.ReasonStateUnreadable
		if res.recordErr != nil {
			out.Message = res.recordErr.Error()
		}
		return out
	}
	if rec := res.eval.rec; rec != nil {
		out.Retained = rec.Retained && res.candidate == nil
		out.RetainedFiles = rec.RetainedFiles
		out.OriginalEndedAt = rec.EndedAt
		out.RetainUntil = rec.RetainUntil
		out.Expired = rec.Expired(res.now)
		if out.Expired {
			out.Reason = conversation.ReasonStateExpired
			out.Message = "conversation passed its retention period"
		} else if res.candidate != nil {
			out.Message = "unretained candidate will be retained once at claim"
		}
	} else {
		out.Reason = conversation.ReasonStateMissing
		out.Message = "no retained record exists on this host"
	}
	return out
}

func buildDiagnosticWorkspace(worktreeRoot string, res resumeResolution, requestedBranch string) DiagnosticWorkspace {
	cwd := res.originalCwd
	var branch, repo string
	if res.eval.rec != nil {
		if cwd == "" {
			cwd = res.eval.rec.Cwd
		}
		branch = res.eval.rec.Branch
		repo = res.eval.rec.Repository
	}
	if branch == "" {
		branch = strings.TrimSpace(requestedBranch)
	}
	out := DiagnosticWorkspace{
		Status:      "unknown",
		OriginalCwd: cwd,
		Branch:      branch,
		Repository:  repo,
	}
	if cwd != "" {
		if exists, checked := worktreeExistsUnderRoot(worktreeRoot, cwd); checked {
			if exists {
				out.WorktreeExists = true
				out.Status = "worktree_present"
			} else {
				out.Status = "worktree_missing"
				out.Message = "original worktree directory is absent on disk"
			}
		} else {
			out.Status = "worktree_missing"
			out.Message = "original worktree path is outside the daemon worktree root"
		}
	} else if branch != "" {
		out.Status = "branch_recorded"
	}
	return out
}

// worktreeExistsUnderRoot checks whether cwd names an existing directory
// strictly beneath worktreeRoot using os.OpenRoot, so untrusted paths
// outside the daemon's worktree root are never statted.
func worktreeExistsUnderRoot(worktreeRoot, cwd string) (exists bool, checked bool) {
	if worktreeRoot == "" || !filepath.IsAbs(cwd) || hasPathTraversalSegment(cwd) {
		return false, false
	}
	cleanRoot := filepath.Clean(worktreeRoot)
	resolvedRoot, err := filepath.EvalSymlinks(cleanRoot)
	if err != nil {
		return false, false
	}
	resolvedRoot = filepath.Clean(resolvedRoot)
	cleanCwd := filepath.Clean(cwd)
	variants := []string{cleanRoot}
	if resolvedRoot != cleanRoot {
		variants = append(variants, resolvedRoot)
	}
	for _, root := range variants {
		rel, err := filepath.Rel(root, cleanCwd)
		if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		r, err := os.OpenRoot(resolvedRoot)
		if err != nil {
			return false, false
		}
		info, serr := r.Stat(rel)
		_ = r.Close()
		return serr == nil && info.IsDir(), true
	}
	return false, false
}
