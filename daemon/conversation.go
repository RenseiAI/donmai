package daemon

// conversation.go — native resume of an ended session's harness
// conversation (ADR-2026-11-23, 2026-12-17 amendment, D11).
//
// Three local routes:
//
//	POST /api/daemon/sessions/<id>/conversation  the runner's capture (session credential)
//	GET  /api/daemon/sessions/<id>/conversation  the durable record (control credential)
//	POST /api/daemon/sessions/<id>/resume        launch a successor (control credential)
//
// The record outlives the session: when the session ends the daemon copies
// its harness conversation into a retention directory it owns, deletes the
// credential files the adapter declared, and keeps the copy for the
// configured retention (sessionConversation.retentionDays, default 30). A
// successor resuming natively gets its own staged copy; the retained copy is
// never moved.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/runtime/statehome"
	"github.com/RenseiAI/donmai/sessionshim"
)

// conversationSweepInterval is how often the retention sweep runs.
const conversationSweepInterval = time.Hour

// conversationStore returns the daemon's conversation store, creating it on
// first use under Options.ConversationDir (default: conversations/ under
// the state home). Nil when no location resolves.
func (d *Daemon) conversationStore() *conversation.Store {
	d.conversationsOnce.Do(func() {
		dir := d.opts.ConversationDir
		if dir == "" {
			dir = statehome.StateDir("conversations")
		}
		if dir != "" {
			d.conversations = conversation.NewStore(dir)
		}
	})
	return d.conversations
}

// conversationRetention is the configured retention period.
func (d *Daemon) conversationRetention() time.Duration {
	if cfg := d.Config(); cfg != nil {
		return cfg.SessionConversation.RetentionPeriod()
	}
	return SessionConversationConfig{}.RetentionPeriod()
}

// sessionRunningHere reports whether this daemon still runs id: it holds
// the session's detail (deleted at the end) or lists it active.
func (d *Daemon) sessionRunningHere(id string) bool {
	if _, ok := d.SessionDetail(id); ok {
		return true
	}
	for _, h := range d.ActiveSessions() {
		if h.SessionID == id {
			return true
		}
	}
	return false
}

// finalizeConversation closes id's record at its end: retain the
// conversation, delete declared credentials, stamp the retention deadline.
func (d *Daemon) finalizeConversation(id, status, reason string) {
	store := d.conversationStore()
	if store == nil || id == "" {
		return
	}
	retention := d.conversationRetention()
	if out, ok := store.ResumeOutcomeOf(id); ok && out.RetentionDays != nil {
		retention = SessionConversationConfig{RetentionDays: out.RetentionDays}.RetentionPeriod()
	} else if days, ok := store.RetentionDaysOf(id); ok {
		retention = SessionConversationConfig{RetentionDays: &days}.RetentionPeriod()
	}
	rec, found, err := store.Finalize(id, status, reason, time.Now(), retention)
	if err != nil {
		slog.Warn( //nolint:gosec // G706: structured slog handler escapes values; the id is a daemon-validated session id
			"daemon: conversation retention incomplete", "session_id", id, "err", err)
	}
	if found && err == nil {
		slog.Info( //nolint:gosec // G706: structured slog handler escapes values; the id is a daemon-validated session id
			"daemon: conversation retained", "session_id", id, "files", rec.RetainedFiles,
			"credentials_deleted", len(rec.CredentialsDeleted), "retain_until", rec.RetainUntil)
	}
}

// onSessionEndedConversation is the spawner hook that closes a session's
// conversation record when the session ends.
func (d *Daemon) onSessionEndedConversation(ev SessionEvent) {
	if ev.Kind != SessionEventEnded {
		return
	}
	status, reason := conversation.EndStatusEnded, "session ended"
	if ev.ExitErr != nil {
		status, reason = conversation.EndStatusFailed, ev.ExitErr.Error()
	}
	d.finalizeConversation(ev.Spec.SessionID, status, reason)
}

// Predecessor liveness as the resume preflight states it, with the kind of
// evidence behind it (ResumeResponse.Predecessor, PredecessorEvidence).
// Only positive evidence is "ended": a session this host never saw, holds
// no record of, or cannot prove gone is "unknown", never ended.
const (
	PredecessorRunning = "running"
	PredecessorEnded   = "ended"
	PredecessorUnknown = "unknown"
)

// Evidence kinds behind a predecessor's liveness.
const (
	// EvidenceRunningHere: this host runs the session now.
	EvidenceRunningHere = "running_here"
	// EvidenceRecordedEnd: this host observed the session end.
	EvidenceRecordedEnd = "recorded_end"
	// EvidenceProcessGone: no process has the recorded harness pid.
	EvidenceProcessGone = "process_gone"
	// EvidencePIDReused: the recorded harness pid now names another process
	// (its OS start identity differs).
	EvidencePIDReused = "pid_reused"
	// EvidenceShimReaped: the session shim's tombstone proves it reaped the
	// harness process group.
	EvidenceShimReaped = "shim_reaped"
	// EvidenceAdoptedState: the record was adopted from surviving state,
	// which proves nothing about the session's process.
	EvidenceAdoptedState = "adopted_state"
	// EvidenceNoProof: an unended record whose harness is not proven gone.
	EvidenceNoProof = "no_proof"
	// EvidenceNoRecord: this host holds no record of the session.
	EvidenceNoRecord = "no_record"
)

// adoptedEndReason ends a record adopted from surviving codex state.
const adoptedEndReason = "adopted from surviving codex state"

// provenGoneEndReasons are the end reasons a proven-dead record is closed
// with, by evidence kind; a later read maps the reason back.
var provenGoneEndReasons = map[string]string{
	EvidenceProcessGone: "harness process gone without a recorded end",
	EvidencePIDReused:   "harness pid names another process without a recorded end",
	EvidenceShimReaped:  "session shim reaped the harness without a recorded end",
}

// predecessorClass maps a decision liveness and its evidence to the
// preflight's statement.
func predecessorClass(evidence string) string {
	switch evidence {
	case EvidenceRunningHere:
		return PredecessorRunning
	case EvidenceRecordedEnd, EvidenceProcessGone, EvidencePIDReused, EvidenceShimReaped:
		return PredecessorEnded
	}
	return PredecessorUnknown
}

// conversationLiveness classifies the predecessor for a resume decision,
// with the evidence behind it. An unended record whose session this host
// no longer runs is proven dead by either piece of evidence
// (harnessProvenGone) and is then closed as failed here; without one it
// stays unproven. A session with no record is Ended for the decision (it
// has no state to resume natively) but its evidence is no_record unless a
// shim tombstone proves the harness reaped.
func (d *Daemon) conversationLiveness(id string, rec *conversation.Record) (conversation.Liveness, string) {
	if d.sessionRunningHere(id) {
		return conversation.LivenessRunning, EvidenceRunningHere
	}
	if rec == nil {
		if d.shimReapedSession(id) {
			return conversation.LivenessEnded, EvidenceShimReaped
		}
		return conversation.LivenessEnded, EvidenceNoRecord
	}
	if rec.Ended() {
		return conversation.LivenessEnded, endedEvidence(rec.EndReason)
	}
	evidence := d.harnessProvenGone(rec)
	if evidence == "" {
		return conversation.LivenessUnproven, EvidenceNoProof
	}
	d.finalizeConversation(rec.SessionID, conversation.EndStatusFailed, provenGoneEndReasons[evidence])
	return conversation.LivenessProvenDead, evidence
}

// endedEvidence is the evidence behind an ended record, read back from the
// reason it was closed with.
func endedEvidence(reason string) string {
	if reason == adoptedEndReason {
		return EvidenceAdoptedState
	}
	for evidence, r := range provenGoneEndReasons {
		if reason == r {
			return evidence
		}
	}
	return EvidenceRecordedEnd
}

// harnessProvenGone reports whether an unended session's harness is
// proven gone, and by what evidence ("" when it is not): the recorded
// harness process is gone or its pid now names another process (the OS
// start identity no longer matches), or the session shim that owned the
// session left a tombstone proving it reaped the harness process group.
// An interactive session killed by a daemon restart is proven dead either
// way.
func (d *Daemon) harnessProvenGone(rec *conversation.Record) string {
	if evidence := d.harnessProcessGone(rec.Capture); evidence != "" {
		return evidence
	}
	if d.shimReapedSession(rec.SessionID) {
		return EvidenceShimReaped
	}
	return ""
}

// harnessProcessGone is the process half of harnessProvenGone. A recorded
// start identity is compared to whatever the pid names now; a bare pid
// proves death only when no process has it at all.
func (d *Daemon) harnessProcessGone(c conversation.Capture) string {
	if c.HarnessPID <= 0 {
		return ""
	}
	if d.opts.conversationProcessGone != nil {
		if d.opts.conversationProcessGone(c.HarnessPID) {
			return EvidenceProcessGone
		}
		return ""
	}
	if c.HarnessStartedAt != 0 || c.HarnessStartTicks != 0 {
		alive, err := sessionshim.ProcessIdentity{
			PID: c.HarnessPID, StartedAt: c.HarnessStartedAt,
			StartTicks: c.HarnessStartTicks, BootID: c.HarnessBootID,
		}.Alive()
		switch {
		case err != nil || alive:
			return ""
		case conversation.ProcessGone(c.HarnessPID):
			return EvidenceProcessGone
		default:
			return EvidencePIDReused
		}
	}
	if conversation.ProcessGone(c.HarnessPID) {
		return EvidenceProcessGone
	}
	return ""
}

// shimReapedSession reports whether a session shim tombstone for the
// session proves its harness process group reaped.
func (d *Daemon) shimReapedSession(sessionID string) bool {
	registry, err := d.sessionShimRegistry()
	if err != nil {
		return false
	}
	tombs, err := registry.ScanTombstones()
	if err != nil {
		return false
	}
	for _, t := range tombs {
		if t.SessionID == sessionID && t.GroupReaped {
			return true
		}
	}
	return false
}

// sweepConversations closes proven-dead unended records and removes
// records past their retention.
func (d *Daemon) sweepConversations(now time.Time) {
	store := d.conversationStore()
	if store == nil {
		return
	}
	unended, err := store.Unended()
	if err != nil {
		slog.Warn("daemon: conversation sweep could not list records", "err", err)
	}
	for i := range unended {
		_, _ = d.conversationLiveness(unended[i].SessionID, &unended[i])
	}
	removed, err := store.Sweep(now, d.conversationRetention())
	if err != nil {
		slog.Warn("daemon: conversation sweep incomplete", "err", err)
	}
	if len(removed) > 0 {
		slog.Info("daemon: conversation retention expired", "removed", len(removed))
	}
}

// startConversationSweepLoop runs sweepConversations once now and then
// hourly until ctx ends.
func (d *Daemon) startConversationSweepLoop(ctx context.Context) {
	if d.conversationStore() == nil {
		return
	}
	go func() {
		d.sweepConversations(time.Now())
		ticker := time.NewTicker(conversationSweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				d.sweepConversations(time.Now())
			}
		}
	}()
}

// conversationPath reports whether path is /api/daemon/sessions/<id>/<leaf>
// and returns the id.
func conversationPath(path, leaf string) (string, bool) {
	tail, ok := strings.CutPrefix(path, "/api/daemon/sessions/")
	if !ok {
		return "", false
	}
	id, ok := strings.CutSuffix(tail, "/"+leaf)
	if !ok || id == "" || strings.Contains(id, "/") {
		return "", false
	}
	return id, true
}

// handleConversationCapture is POST /api/daemon/sessions/<id>/conversation:
// the runner reports its harness conversation with its session credential.
func (s *Server) handleConversationCapture(w http.ResponseWriter, r *http.Request, id string) {
	if local := s.daemon.localRuntime.Load(); local != nil {
		if _, err := local.authenticate(r.Context(), id, localBearer(r)); err != nil {
			http.Error(w, "attempt authentication required", http.StatusUnauthorized)
			return
		}
	} else {
		// Credential before existence, as on the usage leaf: an
		// unauthenticated caller cannot probe session ids.
		if !s.sessionDetailAuthenticated(r, id) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or invalid session credential"})
			return
		}
		if !s.daemon.sessionRunningHere(id) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found", "sessionId": id})
			return
		}
	}
	store := s.daemon.conversationStore()
	if store == nil {
		http.Error(w, "conversation retention has no state directory", http.StatusServiceUnavailable)
		return
	}
	var capture conversation.Capture
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&capture); err != nil {
		http.Error(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return
	}
	rec, err := store.Capture(id, capture, time.Now())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, &rec)
}

// handleConversationRecord is GET /api/daemon/sessions/<id>/conversation.
func (s *Server) handleConversationRecord(w http.ResponseWriter, _ *http.Request, id string) {
	store := s.daemon.conversationStore()
	if store == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found", "sessionId": id})
		return
	}
	rec, found, err := store.Get(id)
	outcome, hasOutcome := store.ResumeOutcomeOf(id)
	if errors.Is(err, conversation.ErrInvalidSessionID) || (err == nil && !found && !hasOutcome) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found", "sessionId": id})
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	view := ConversationView{Record: rec, RetainedReadable: store.RetainedReadable(id), Running: s.daemon.sessionRunningHere(id)}
	if hasOutcome {
		view.Resume = &outcome
	}
	view.ResumedBy, _ = store.SuccessorOf(id)
	writeJSON(w, http.StatusOK, view)
}

// ConversationView is the GET answer: the record plus what this host
// observes now.
type ConversationView struct {
	conversation.Record
	// RetainedReadable reports whether the retained copy is on disk now.
	RetainedReadable bool `json:"retainedReadable"`
	// Running reports whether this host still runs the session.
	Running bool `json:"running"`
	// Resume is this session's own resume outcome, when it was started as
	// a successor.
	Resume *conversation.ResumeOutcome `json:"resume,omitempty"`
	// ResumedBy names the successor that resumed this session's
	// conversation.
	ResumedBy string `json:"resumedBy,omitempty"`
}

// ResumeDirective asks the host to start a claimed session as the
// successor of an ended one (ADR-2026-11-23 D11). It rides the claimed work
// item or session spec, so the successor is launched by the ordinary claim
// path and exactly once.
type ResumeDirective struct {
	// PredecessorSessionID is the ended session to continue.
	PredecessorSessionID string `json:"predecessorSessionId"`
	// Mode is auto (default), native or lossy.
	Mode string `json:"mode,omitempty"`
	// ConversationID, when set, is the conversation the caller expects the
	// predecessor's retained state to hold; another one is state_missing.
	ConversationID string `json:"conversationId,omitempty"`
	// RetentionDays overrides how long this successor's own conversation
	// is retained after it ends. Absent keeps the host's configured period.
	RetentionDays *int `json:"retentionDays,omitempty"`
	// Prompt is passed to a natively resumed conversation as its first new
	// user turn. Absent keeps the session's ordinary prompt.
	Prompt string `json:"prompt,omitempty"`
	// Briefing is the carry-over text a lossy continuation starts from. It
	// becomes the successor's initial prompt whenever this host runs the
	// successor lossy instead of natively: a directive whose native
	// preconditions fail under auto, and a native resume the harness does
	// not start under auto. A native resume never receives it. Absent keeps
	// the session's ordinary prompt.
	Briefing string `json:"briefing,omitempty"`
	// RequireSameAccount refuses the successor in every mode, lossy
	// included, unless this host's current account for the harness is the
	// one the predecessor recorded. The control plane sets it where a
	// provider's terms forbid carrying a session to another account.
	RequireSameAccount bool `json:"requireSameAccount,omitempty"`
	// Adopt names surviving codex state for a predecessor this host holds
	// no conversation record for. See AdoptCodexState.
	Adopt *AdoptCodexState `json:"adopt,omitempty"`
	// WorkspacePolicy controls how the successor's isolated worktree handles
	// a missing predecessor branch on the remote: "" / "branch" (default) or
	// "clean-base".
	WorkspacePolicy string `json:"workspacePolicy,omitempty"`
}

// ResumeRequest is the body of POST /api/daemon/sessions/<id>/resume, a
// read-only preflight: it answers what a successor claimed now would get
// and starts nothing. Successors are launched by claiming a session that
// carries a ResumeDirective.
type ResumeRequest struct {
	// Mode is auto (default), native or lossy.
	Mode string `json:"mode,omitempty"`
	// DryRun must be true: the route launches nothing.
	DryRun bool `json:"dryRun"`
	// Harness is the successor's harness. Absent assumes the predecessor's.
	Harness string `json:"harness,omitempty"`
	// ConversationID is the conversation the caller expects; see
	// ResumeDirective.ConversationID.
	ConversationID string `json:"conversationId,omitempty"`
	// Credential is the successor's account or key identity. Absent
	// compares this host's current credential for the harness.
	Credential *conversation.Credential `json:"credential,omitempty"`
	// RequireSameAccount asks what a successor under
	// ResumeDirective.RequireSameAccount would get.
	RequireSameAccount bool `json:"requireSameAccount,omitempty"`
	// Adopt names surviving codex state; see AdoptCodexState. A preflight
	// validates it without writing anything.
	Adopt *AdoptCodexState `json:"adopt,omitempty"`
	// WorkspacePolicy controls missing-branch handling: "" / "branch"
	// (default) or "clean-base".
	WorkspacePolicy string `json:"workspacePolicy,omitempty"`
	// Repository optionally supplies the git remote URL/path to verify the
	// predecessor's branch against when the stored record carries none.
	Repository string `json:"repository,omitempty"`
}

// AdoptCodexState names a codex conversation that survives on disk without
// a conversation record. The host accepts it only while codexHome is
// present and readable and holds a rollout of the thread.
type AdoptCodexState struct {
	// CodexHome is the absolute CODEX_HOME the session ran under.
	CodexHome string `json:"codexHome"`
	// ConversationID is the recorded thread id. Empty infers it: the
	// newest top-level thread in CodexHome (whose cwd is Cwd, when set).
	ConversationID string `json:"conversationId,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	Branch         string `json:"branch,omitempty"`
}

// ResumeResponse answers a resume preflight.
type ResumeResponse struct {
	PredecessorSessionID string                `json:"predecessorSessionId"`
	RequestedMode        conversation.Mode     `json:"requestedMode"`
	Mode                 conversation.Mode     `json:"mode,omitempty"`
	Refused              bool                  `json:"refused"`
	Reasons              []conversation.Reason `json:"reasons,omitempty"`
	Harness              string                `json:"harness,omitempty"`
	ConversationID       string                `json:"conversationId,omitempty"`
	Branch               string                `json:"branch,omitempty"`
	DryRun               bool                  `json:"dryRun"`
	// CredentialSource says what the credential comparison used: the
	// request's credential, or this host's current one for the harness.
	CredentialSource string `json:"credentialSource,omitempty"`
	// ResumedBy names the successor that already resumed the predecessor.
	ResumedBy string `json:"resumedBy,omitempty"`
	// Predecessor is the predecessor's liveness as this host can prove it:
	// "running", "ended" or "unknown". Only positive evidence is "ended"
	// (PredecessorEvidence recorded_end, process_gone, pid_reused or
	// shim_reaped). A session this host never saw or holds no record of,
	// one adopted from surviving state, or one whose harness is not proven
	// gone is "unknown", and a caller must treat it as unproven, whatever
	// the mode and status say.
	Predecessor string `json:"predecessor"`
	// PredecessorEvidence names the evidence behind Predecessor.
	PredecessorEvidence string `json:"predecessorEvidence"`
	// Workspace reports how the successor's isolated worktree resolves the
	// predecessor's pushed branch (branch_verified, branch_missing,
	// clean_base, no_branch, or unverified).
	Workspace *conversation.WorkspaceOutcome `json:"workspace,omitempty"`
}

// handleSessionResume is POST /api/daemon/sessions/<id>/resume, the
// read-only preflight. 200 answers, 409 a native refusal, 400 a malformed
// request or one asking to launch.
func (s *Server) handleSessionResume(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req ResumeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return
	}
	resp, status := s.daemon.ResumeSession(id, req)
	writeJSON(w, status, resp)
}

// ResumeSession is the resume preflight, callable by an embedder directly.
// It returns the answer and its HTTP status and changes nothing.
func (d *Daemon) ResumeSession(predecessorID string, req ResumeRequest) (*ResumeResponse, int) {
	mode, ok := conversation.ParseMode(req.Mode)
	resp := &ResumeResponse{PredecessorSessionID: predecessorID, RequestedMode: mode, DryRun: req.DryRun}
	workspacePolicy, wsPolicyErr := validateResumeWorkspacePolicy(req.WorkspacePolicy)
	switch {
	case !ok:
		resp.Refused = true
		resp.Reasons = []conversation.Reason{{Code: reasonInvalidRequest, Message: fmt.Sprintf("unknown mode %q", req.Mode)}}
		return resp, http.StatusBadRequest
	case wsPolicyErr != nil:
		resp.Refused = true
		resp.Reasons = []conversation.Reason{*wsPolicyErr}
		return resp, http.StatusBadRequest
	case !req.DryRun:
		resp.Refused = true
		resp.Reasons = []conversation.Reason{{Code: reasonInvalidRequest, Message: "this route is a preflight and needs dryRun: true; launch a successor by claiming a session that carries a resume directive"}}
		return resp, http.StatusBadRequest
	}
	ev := d.evaluateResume(resumeInput{
		predecessorID: predecessorID, mode: mode, harness: req.Harness,
		conversationID: req.ConversationID, credential: req.Credential, adopt: req.Adopt,
		requireSameAccount: req.RequireSameAccount,
		workspacePolicy:    workspacePolicy,
		repository:         req.Repository,
	})
	resp.Mode, resp.Refused, resp.Reasons = ev.mode, ev.refused, ev.reasons
	resp.Harness, resp.ConversationID, resp.Branch = ev.harness, ev.conversationID, ev.branch
	resp.CredentialSource, resp.ResumedBy = ev.credentialSource, ev.resumedBy
	resp.Predecessor, resp.PredecessorEvidence = ev.predecessor, ev.evidence
	resp.Workspace = ev.workspace
	if ev.refused {
		return resp, http.StatusConflict
	}
	return resp, http.StatusOK
}

// reasonInvalidRequest marks a malformed resume request or directive. It is
// a request error, not one of the D11.7 precondition reasons.
const reasonInvalidRequest = "invalid_request"

// resumeInput is one resume evaluation's question.
type resumeInput struct {
	predecessorID  string
	successorID    string // empty for a preflight
	mode           conversation.Mode
	harness        string
	conversationID string
	// credential is the caller's statement; nil compares this host's
	// current credential for the harness, under env.
	credential *conversation.Credential
	env        map[string]string
	adopt      *AdoptCodexState
	orgID      string
	// persist adopts surviving state for real (a claim); a preflight only
	// validates it.
	persist bool
	// requireSameAccount refuses every mode, lossy included, unless the
	// successor's account is the one the predecessor recorded.
	requireSameAccount bool
	workspacePolicy    conversation.WorkspacePolicy
	repository         string
}

// resumeEvaluation is the answer: the mode to use (native or lossy), or a
// refusal, with every failed precondition.
type resumeEvaluation struct {
	mode             conversation.Mode
	refused          bool
	reasons          []conversation.Reason
	rec              *conversation.Record
	harness          string
	conversationID   string
	branch           string
	credential       conversation.Credential
	credentialSource string
	resumedBy        string
	// predecessor and evidence state the predecessor's liveness as the
	// host can prove it (PredecessorRunning/Ended/Unknown, Evidence*).
	predecessor string
	evidence    string
	workspace   *conversation.WorkspaceOutcome
}

// evaluateResume applies D11's preconditions to the predecessor: liveness,
// retained state (adopting surviving codex state when there is no
// record), expected conversation, harness, credential, and the
// at-most-once successor claim. Shared by the preflight and the claim path.
func (d *Daemon) evaluateResume(in resumeInput) resumeEvaluation {
	store := d.conversationStore()
	var rec *conversation.Record
	if store != nil {
		if got, found, err := store.Get(in.predecessorID); err == nil && found {
			rec = &got
		}
	}
	liveness, evidence := d.conversationLiveness(in.predecessorID, rec)
	if rec != nil && liveness == conversation.LivenessProvenDead {
		// Re-read: the liveness probe just closed it as failed.
		if got, found, err := store.Get(in.predecessorID); err == nil && found {
			rec = &got
		}
		liveness = conversation.LivenessEnded
	}
	var pre []conversation.Reason
	adopt := in.adopt
	if rec == nil && adopt == nil && liveness == conversation.LivenessEnded {
		adopt = d.shimResumeKeyAdoption(in.predecessorID, in.orgID)
	}
	if rec == nil && adopt != nil && liveness == conversation.LivenessEnded && store != nil {
		adopted, err := d.adoptCodexState(store, in.predecessorID, *adopt, !in.persist)
		if err != nil {
			pre = append(pre, conversation.Reason{Code: conversation.ReasonStateMissing, Message: "the named codex state cannot be adopted: " + err.Error()})
		} else {
			rec = adopted
		}
	}
	ev := resumeEvaluation{rec: rec, harness: in.harness, predecessor: predecessorClass(evidence), evidence: evidence}
	readable := false
	if rec != nil {
		readable = store.RetainedReadable(in.predecessorID) || (!in.persist && adopt != nil && rec.Retained)
		ev.conversationID, ev.branch = rec.ConversationID, rec.Branch
		if ev.harness == "" {
			ev.harness = rec.Harness
		}
		if in.conversationID != "" && in.conversationID != rec.ConversationID {
			pre = append(pre, conversation.Reason{
				Code:    conversation.ReasonStateMissing,
				Message: fmt.Sprintf("the retained conversation is %s, not the expected %s", rec.ConversationID, in.conversationID),
			})
		}
	}
	if in.credential != nil && in.credential.Known() {
		ev.credential, ev.credentialSource = *in.credential, "request"
	} else if ev.harness != "" {
		ev.credential, ev.credentialSource = d.hostCredential(ev.harness, in.env), "host"
	}
	if store != nil {
		if holder, ok := store.SuccessorOf(in.predecessorID); ok && holder != in.successorID {
			ev.resumedBy = holder
			pre = append(pre, conversation.Reason{
				Code:    conversation.ReasonPredecessorAlreadyResumed,
				Message: "session " + holder + " already resumed this conversation; a predecessor resumes at most once",
			})
		}
	}
	decision := conversation.Decide(rec, readable, liveness, conversation.Request{Mode: in.mode, Harness: in.harness, Credential: ev.credential}, time.Now())
	ev.mode, ev.refused, ev.reasons = decision.Mode, decision.Refused, decision.Reasons
	if len(pre) > 0 && !decision.Refused && in.mode != conversation.ModeLossy {
		ev.reasons = append(pre, ev.reasons...)
		if in.mode == conversation.ModeNative {
			ev.mode, ev.refused = "", true
		} else {
			ev.mode = conversation.ModeLossy
		}
	} else if len(pre) > 0 && decision.Refused {
		ev.reasons = append(pre, ev.reasons...)
	}
	if in.requireSameAccount && !ev.refused {
		if why, ok := sameAccount(rec, ev.credential); !ok {
			ev.mode, ev.refused = "", true
			ev.reasons = append(ev.reasons, why)
		}
	}
	if liveness == conversation.LivenessEnded {
		repoURL := strings.TrimSpace(in.repository)
		if repoURL == "" && rec != nil {
			repoURL = strings.TrimSpace(rec.Repository)
		}
		ws, wsReason := d.evaluateResumeWorkspace(in.workspacePolicy, repoURL, ev.branch)
		ev.workspace = ws
		if wsReason != nil {
			ev.mode, ev.refused = "", true
			ev.reasons = append(ev.reasons, *wsReason)
		}
	}
	return ev
}

// sameAccount is the account check a successor under RequireSameAccount
// passes in every mode, lossy included: the predecessor recorded an
// account or key and the successor's is the same one. A predecessor with
// no record, or either side unidentifiable, cannot prove it.
func sameAccount(rec *conversation.Record, successor conversation.Credential) (conversation.Reason, bool) {
	const policy = "; this continuation requires the same account"
	switch {
	case rec == nil || !rec.Credential.Known():
		return conversation.Reason{Code: conversation.ReasonCredentialUnverified, Message: "the original session recorded no account" + policy}, false
	case !successor.Known():
		return conversation.Reason{Code: conversation.ReasonCredentialUnverified, Message: "the successor's account or key cannot be identified" + policy}, false
	case successor != rec.Credential:
		return conversation.Reason{Code: conversation.ReasonCredentialMismatch, Message: "the successor runs with a different account or key" + policy}, false
	}
	return conversation.Reason{}, true
}

// ResumeRefusal is a claim refused because its resume directive asked for
// a native resume whose preconditions failed. It is permanent for this
// claim: the retained state lives on this host only.
type ResumeRefusal struct {
	PredecessorSessionID string
	Reasons              []conversation.Reason
}

func (e *ResumeRefusal) Error() string {
	parts := make([]string, 0, len(e.Reasons))
	for _, r := range e.Reasons {
		parts = append(parts, r.Code+": "+r.Message)
	}
	return "native resume of " + e.PredecessorSessionID + " refused: " + strings.Join(parts, "; ")
}

// admitResume applies a claimed session's resume directive before the
// ordinary admission: it decides native or lossy, claims the predecessor
// for this successor (at most once), stages a copy of the retained
// conversation, and records the outcome on the session's detail and in the
// conversation store. A refused native directive returns *ResumeRefusal.
// The returned rollback undoes what this call created when the admission
// that follows fails.
func (d *Daemon) admitResume(spec SessionSpec, detail *SessionDetail) (func(), error) {
	dir := spec.Resume
	noop := func() {}
	mode, ok := conversation.ParseMode(dir.Mode)
	workspacePolicy, wsPolicyErr := validateResumeWorkspacePolicy(dir.WorkspacePolicy)
	refuse := func(reasons ...conversation.Reason) (func(), error) {
		return noop, &ResumeRefusal{PredecessorSessionID: dir.PredecessorSessionID, Reasons: reasons}
	}
	switch {
	case !ok:
		return refuse(conversation.Reason{Code: reasonInvalidRequest, Message: fmt.Sprintf("unknown resume mode %q", dir.Mode)})
	case wsPolicyErr != nil:
		return refuse(*wsPolicyErr)
	case dir.PredecessorSessionID == "" || spec.SessionID == "":
		return refuse(conversation.Reason{Code: reasonInvalidRequest, Message: "a resume directive needs the predecessor's and the successor's session ids"})
	case dir.PredecessorSessionID == spec.SessionID:
		return refuse(conversation.Reason{Code: reasonInvalidRequest, Message: "a successor is a new session and needs its own id"})
	}
	store := d.conversationStore()
	if store == nil {
		if mode == conversation.ModeNative {
			return refuse(conversation.Reason{Code: conversation.ReasonStateMissing, Message: "this host keeps no conversation state"})
		}
		if dir.RequireSameAccount {
			why, _ := sameAccount(nil, conversation.Credential{})
			return refuse(why)
		}
		if detail != nil {
			briefLossySuccessor(detail, dir.Briefing)
		}
		return noop, nil
	}
	orgID := spec.OrganizationID
	repoURL := spec.Repository
	if detail != nil {
		if detail.OrganizationID != "" {
			orgID = detail.OrganizationID
		}
		if detail.Repository != "" {
			repoURL = detail.Repository
		}
	}
	ev := d.evaluateResume(resumeInput{
		predecessorID: dir.PredecessorSessionID, successorID: spec.SessionID, mode: mode,
		harness: spec.Harness, conversationID: dir.ConversationID, env: spec.Env,
		adopt: dir.Adopt, orgID: orgID, persist: true,
		requireSameAccount: dir.RequireSameAccount,
		workspacePolicy:    workspacePolicy,
		repository:         repoURL,
	})
	if ev.refused {
		return refuse(ev.reasons...)
	}
	degrade := func(reason conversation.Reason) (func(), error) {
		if mode == conversation.ModeNative {
			return refuse(append(ev.reasons, reason)...)
		}
		ev.mode = conversation.ModeLossy
		ev.reasons = append(ev.reasons, reason)
		return nil, nil
	}
	created := false
	var staged string
	if ev.mode == conversation.ModeNative && detail == nil {
		if r, err := degrade(conversation.Reason{Code: reasonInvalidRequest, Message: "a native resume needs the claim's session detail to carry the conversation"}); err != nil {
			return r, err
		}
	}
	if ev.mode == conversation.ModeNative {
		prior, _ := store.SuccessorOf(dir.PredecessorSessionID)
		holder, won, err := store.ClaimSuccessor(dir.PredecessorSessionID, spec.SessionID)
		switch {
		case err != nil:
			if r, err := degrade(conversation.Reason{Code: conversation.ReasonStateMissing, Message: "claiming the predecessor failed: " + err.Error()}); err != nil {
				return r, err
			}
		case !won:
			if r, err := degrade(conversation.Reason{Code: conversation.ReasonPredecessorAlreadyResumed, Message: "session " + holder + " already resumed this conversation"}); err != nil {
				return r, err
			}
		default:
			// A re-delivered claim of the same successor wins again but did
			// not create the claim, so its failure must not withdraw it.
			created = prior != spec.SessionID
		}
	}
	if ev.mode == conversation.ModeNative {
		path, err := store.Stage(dir.PredecessorSessionID, spec.SessionID)
		if err != nil {
			store.ReleaseSuccessor(dir.PredecessorSessionID, spec.SessionID)
			created = false
			if r, err := degrade(conversation.Reason{Code: conversation.ReasonStateMissing, Message: "staging the retained conversation failed: " + err.Error()}); err != nil {
				return r, err
			}
		} else {
			staged = path
		}
	}
	outcome := conversation.ResumeOutcome{
		PredecessorSessionID: dir.PredecessorSessionID, RequestedMode: mode, Mode: ev.mode,
		Reasons: ev.reasons, Harness: ev.harness, ConversationID: ev.conversationID,
		RetentionDays: dir.RetentionDays, Workspace: ev.workspace,
	}
	if detail != nil {
		if staged != "" {
			detail.NativeResume = &agent.NativeResume{
				PredecessorSessionID:          dir.PredecessorSessionID,
				Harness:                       ev.rec.Harness,
				ConversationID:                ev.rec.ConversationID,
				StagedPath:                    staged,
				Strict:                        mode == conversation.ModeNative,
				ExpectedCredentialKind:        ev.rec.Credential.Kind,
				ExpectedCredentialFingerprint: ev.rec.Credential.Fingerprint,
				Prompt:                        dir.Prompt,
				Briefing:                      dir.Briefing,
			}
		}
		applyResumeWorkspaceToDetail(detail, ev, workspacePolicy)
		if ev.mode == conversation.ModeLossy {
			briefLossySuccessor(detail, dir.Briefing)
		}
		out := outcome
		detail.Resume = &out
	}
	if err := store.PutResumeOutcome(spec.SessionID, outcome); err != nil {
		slog.Warn("daemon: resume outcome not recorded", "session_id", spec.SessionID, "err", err) //nolint:gosec // G706: structured slog handler escapes values.
	}
	return func() {
		if created {
			store.ReleaseSuccessor(dir.PredecessorSessionID, spec.SessionID)
			store.DiscardSession(spec.SessionID)
		}
	}, nil
}

// briefLossySuccessor makes the directive's briefing the initial prompt
// of a successor this host runs lossy: the first user turn of an
// interactive session (ResumeBriefing, which the runner delivers without
// the launch-argument size limit), or the user prompt of a headless one.
// A prompt the claim already carries is kept.
func briefLossySuccessor(detail *SessionDetail, briefing string) {
	if strings.TrimSpace(briefing) == "" {
		return
	}
	if detail.Mode == "interactive" {
		if detail.InitialPrompt == "" {
			detail.ResumeBriefing = briefing
		}
		return
	}
	if detail.StagePrompt == "" {
		detail.StagePrompt = briefing
	}
}

// shimResumeKeyAdoption reads the codex resume locator the session shim
// recorded for an interactive session (its live record, or the tombstone
// it left when it ended): the conversation of a session that ended before
// this host captured conversations. Nil when the shim recorded none.
func (d *Daemon) shimResumeKeyAdoption(sessionID, organizationID string) *AdoptCodexState {
	key, found := d.sessionResumeKey(sessionID, organizationID)
	if !found {
		registry, err := d.sessionShimRegistry()
		if err != nil {
			return nil
		}
		orgID := organizationID
		if orgID == "" {
			orgID = d.sessionShimConfig().orgID()
		}
		tomb, err := registry.GetTombstone(sessionshim.Identity{OrgID: orgID, SessionID: sessionID})
		if err != nil || tomb.ResumeKey == nil {
			return nil
		}
		key = tomb.ResumeKey
	}
	return &AdoptCodexState{CodexHome: key.CodexHome, ConversationID: key.ThreadID}
}

// adoptCodexState turns a surviving codex home into the predecessor's
// conversation record: captured, closed as ended, and retained like any
// other. A dry run validates the same way and builds the record in memory
// without writing anything.
func (d *Daemon) adoptCodexState(store *conversation.Store, predecessorID string, adopt AdoptCodexState, dryRun bool) (*conversation.Record, error) {
	home := strings.TrimSpace(adopt.CodexHome)
	if !filepath.IsAbs(home) {
		return nil, errors.New("codexHome must be an absolute path")
	}
	home, err := adoptableHome(home, d.opts.conversationAdoptRoots)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(home)
	if err != nil || !info.IsDir() {
		return nil, errors.New("codexHome is not present")
	}
	if _, err := os.ReadDir(home); err != nil {
		return nil, errors.New("codexHome is not readable")
	}
	id := strings.TrimSpace(adopt.ConversationID)
	if id == "" {
		inferred, ok := conversation.ResolveCodexThread(home, adopt.Cwd, time.Time{})
		if !ok {
			return nil, errors.New("codexHome holds no top-level thread to infer")
		}
		id = inferred
	}
	if !conversation.CodexThreadRetained(home, id) {
		return nil, fmt.Errorf("codexHome holds no readable rollout of thread %s", id)
	}
	capture := conversation.Capture{
		Harness:        conversation.HarnessCodex,
		ConversationID: id,
		StateKind:      conversation.StateKindCodexHome,
		StatePath:      home,
		Cwd:            adopt.Cwd,
		Branch:         adopt.Branch,
	}
	// A private per-session home (the harness names them
	// donmai-codex-home-*) still holds that session's login link and
	// gateway bearer; adopting it ends the session the same way capture
	// does, so they go. The operator's own codex home declares none.
	//
	// The account is read from that login link now — only its account
	// identity, before anything deletes it — so a native successor must run
	// as the same account. The operator's own codex home holds the host's
	// CURRENT login, not proof of the account the session ran with, so an
	// adoption of it (or of a private home whose link is gone) records no
	// account: credential_unverified, which native refuses and auto
	// continues lossy.
	if strings.HasPrefix(filepath.Base(home), "donmai-codex-home-") {
		capture.CredentialFiles = []string{filepath.Join(home, conversation.CodexLoginFile), filepath.Join(home, "mcp-gateway-fallback-bearer")}
		capture.Credential = conversation.StateCredential(capture)
	}
	if err := capture.Validate(); err != nil {
		return nil, err
	}
	now := time.Now()
	if dryRun {
		until := now.Add(d.conversationRetention())
		return &conversation.Record{SessionID: predecessorID, Capture: capture, CapturedAt: now, EndedAt: &now, EndStatus: conversation.EndStatusEnded, Retained: true, RetainUntil: &until}, nil
	}
	if _, err := store.Capture(predecessorID, capture, now); err != nil {
		return nil, err
	}
	rec, _, err := store.Finalize(predecessorID, conversation.EndStatusEnded, adoptedEndReason, now, d.conversationRetention())
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// adoptableHome resolves a named codex home and accepts it only under a
// root a codex home lives in on this host: the user's home directory or the
// temp directory where the harness creates private per-session homes
// (roots, when set, replaces both).
func adoptableHome(home string, roots []string) (string, error) {
	resolved, err := filepath.EvalSymlinks(filepath.Clean(home))
	if err != nil {
		return "", errors.New("codexHome is not present")
	}
	if len(roots) == 0 {
		if userHome, err := os.UserHomeDir(); err == nil {
			roots = append(roots, userHome)
		}
		roots = append(roots, os.TempDir())
	}
	for _, root := range roots {
		r, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		// A cleaned path with the root (plus a separator) as its prefix is
		// strictly inside it: Clean removed every "..".
		candidate := filepath.Clean(resolved)
		if strings.HasPrefix(candidate, filepath.Clean(r)+string(filepath.Separator)) {
			return candidate, nil
		}
	}
	return "", errors.New("codexHome is outside the user's home and temp directories")
}

// hostCredential is the credential identity a successor launched here
// with env runs as: an API key in env, else the account of this host's
// login for harness. A test seam replaces it so tests never read the
// host's own login files.
func (d *Daemon) hostCredential(harness string, env map[string]string) conversation.Credential {
	if d.opts.conversationHostCredential != nil {
		return d.opts.conversationHostCredential(harness, env)
	}
	home, _ := os.UserHomeDir()
	return conversation.CredentialFor(harness, env, os.Getenv, home)
}

// cloneResumeDirective copies a directive so a spec never aliases the work
// item it came from.
func cloneResumeDirective(in *ResumeDirective) *ResumeDirective {
	if in == nil {
		return nil
	}
	out := *in
	if in.RetentionDays != nil {
		days := *in.RetentionDays
		out.RetentionDays = &days
	}
	if in.Adopt != nil {
		adopt := *in.Adopt
		out.Adopt = &adopt
	}
	return &out
}

// cloneDays copies an optional day count.
func cloneDays(in *int) *int {
	if in == nil {
		return nil
	}
	days := *in
	return &days
}

// recordHarnessStateRetention keeps the work item's
// harnessStateRetentionDays for the session, read when it ends.
func (d *Daemon) recordHarnessStateRetention(spec SessionSpec) {
	if spec.HarnessStateRetentionDays == nil {
		return
	}
	store := d.conversationStore()
	if store == nil {
		return
	}
	if err := store.PutRetentionDays(spec.SessionID, *spec.HarnessStateRetentionDays); err != nil {
		slog.Warn("daemon: harness state retention not recorded", "session_id", spec.SessionID, "err", err) //nolint:gosec // G706: structured slog handler escapes values.
	}
}

// recordLaunchReceipt persists a minimal, credential-free launch identity
// receipt and state locator for an admitted session (direct-owned or
// shim-owned) so future orphaned transcripts remain provable if record.json
// is absent. Write failures are logged and never abort a session launch.
func (d *Daemon) recordLaunchReceipt(spec SessionSpec, detail *SessionDetail, handle *SessionHandle) {
	store := d.conversationStore()
	if store == nil || spec.SessionID == "" {
		return
	}
	harness := spec.Harness
	if harness == "" && detail != nil {
		harness = detail.Harness
		if harness == "" && detail.ModelProfile != nil {
			harness = detail.ModelProfile.Harness
		}
		if harness == "" && detail.ResolvedProfile != nil {
			harness = detail.ResolvedProfile.Harness
		}
	}
	if harness == "" && handle != nil {
		harness = handle.Harness
	}
	harness = conversation.NormalizeHarness(harness)
	if harness == "" {
		return
	}

	orgID := strings.TrimSpace(spec.OrganizationID)
	if detail != nil && strings.TrimSpace(detail.OrganizationID) != "" {
		orgID = strings.TrimSpace(detail.OrganizationID)
	}

	cwd := ""
	if handle != nil {
		cwd = strings.TrimSpace(handle.WorktreePath)
	}
	if cwd == "" && d.spawner != nil && d.spawner.opts.WorktreeParentDir != "" {
		if layout, err := sessionWorkareaLayout(d.spawner.opts.WorktreeParentDir, spec); err == nil {
			cwd = strings.TrimSpace(layout.Repository.String())
		}
	}
	if cwd != "" {
		if filepath.IsAbs(cwd) {
			cwd = filepath.Clean(cwd)
		} else {
			cwd = ""
		}
	}

	var branch string
	switch {
	case detail != nil && strings.TrimSpace(detail.Branch) != "":
		branch = strings.TrimSpace(detail.Branch)
	case detail != nil && strings.TrimSpace(detail.Ref) != "":
		branch = strings.TrimSpace(detail.Ref)
	default:
		branch = strings.TrimSpace(spec.Ref)
	}

	var locator conversation.LaunchLocator
	switch harness {
	case conversation.HarnessClaude:
		if cwd != "" {
			locator.ClaudeProjectDir = conversation.ClaudeProjectDirName(cwd)
		}
		locator.ClaudeConfigDir = claudeLaunchConfigDir(spec.Env)
	case conversation.HarnessCodex:
		switch {
		case detail != nil && detail.ResumeKey != nil && filepath.IsAbs(strings.TrimSpace(detail.ResumeKey.CodexHome)):
			locator.CodexHome = filepath.Clean(strings.TrimSpace(detail.ResumeKey.CodexHome))
		case spec.Resume != nil && spec.Resume.Adopt != nil && filepath.IsAbs(strings.TrimSpace(spec.Resume.Adopt.CodexHome)):
			locator.CodexHome = filepath.Clean(strings.TrimSpace(spec.Resume.Adopt.CodexHome))
		case filepath.IsAbs(strings.TrimSpace(spec.Env["CODEX_HOME"])):
			locator.CodexHome = filepath.Clean(strings.TrimSpace(spec.Env["CODEX_HOME"]))
		}
	}

	launchedAt := time.Now().UTC()
	if handle != nil && handle.AcceptedAt != "" {
		if parsed, err := time.Parse(time.RFC3339, handle.AcceptedAt); err == nil {
			launchedAt = parsed.UTC()
		}
	}

	retentionDays := cloneDays(spec.HarnessStateRetentionDays)
	if retentionDays == nil && spec.Resume != nil && spec.Resume.RetentionDays != nil {
		retentionDays = cloneDays(spec.Resume.RetentionDays)
	} else if retentionDays == nil && detail != nil && detail.Resume != nil && detail.Resume.RetentionDays != nil {
		retentionDays = cloneDays(detail.Resume.RetentionDays)
	}

	receipt := conversation.LaunchReceipt{
		Version:        conversation.LaunchReceiptVersion,
		SessionID:      spec.SessionID,
		OrganizationID: orgID,
		Harness:        harness,
		Credential:     d.hostCredential(harness, spec.Env),
		Cwd:            cwd,
		Branch:         branch,
		Locator:        locator,
		LaunchedAt:     launchedAt,
		RetentionDays:  retentionDays,
	}
	if err := store.WriteLaunchReceipt(receipt); err != nil {
		slog.Warn("daemon: launch receipt not recorded", "session_id", spec.SessionID, "err", err) //nolint:gosec // G706: structured slog handler escapes values.
	}
}

// claudeLaunchConfigDir returns the cleaned absolute Claude config directory
// the launched session will read, or "" when none resolves.
func claudeLaunchConfigDir(env map[string]string) string {
	for _, candidate := range []string{env["CLAUDE_CONFIG_DIR"], os.Getenv("CLAUDE_CONFIG_DIR")} {
		if dir := strings.TrimSpace(candidate); dir != "" && filepath.IsAbs(dir) {
			return filepath.Clean(dir)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		return filepath.Join(filepath.Clean(home), ".claude")
	}
	return ""
}

// errClaimTargetsAnotherHost releases a claim pinned to another host.
var errClaimTargetsAnotherHost = errors.New("claim targets another worker host")

// targetHostAdmission refuses a work item pinned to another host, when
// this host knows its own worker host id. A host that cannot name itself
// leaves the pin to the control plane that applied it.
func (d *Daemon) targetHostAdmission(item PollWorkItem) error {
	target := strings.TrimSpace(item.TargetWorkerHostID)
	if target == "" {
		return nil
	}
	self := d.workerHostIDFor(item.OrganizationID)
	if self == "" || self == target {
		return nil
	}
	return fmt.Errorf("%w: the item targets %s, this host is %s", errClaimTargetsAnotherHost, target, self)
}

// workerHostIDFor is this host's stable worker host id for orgID, or ""
// when it has none. A test seam overrides it.
func (d *Daemon) workerHostIDFor(orgID string) string {
	if d.opts.workerHostID != nil {
		return d.opts.workerHostID(orgID)
	}
	id, err := d.sessionShimHostID(context.Background(), orgID)
	if err != nil {
		return ""
	}
	return id
}
