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
	rec, found, err := store.Finalize(id, status, reason, time.Now(), d.conversationRetention())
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

// conversationLiveness classifies the predecessor for a resume decision.
// An unended record whose session this host no longer runs and whose
// harness process is proven gone is closed as failed here.
func (d *Daemon) conversationLiveness(id string, rec *conversation.Record) conversation.Liveness {
	if d.sessionRunningHere(id) {
		return conversation.LivenessRunning
	}
	if rec == nil || rec.Ended() {
		return conversation.LivenessEnded
	}
	if !d.processGone(rec.HarnessPID) {
		return conversation.LivenessUnproven
	}
	d.finalizeConversation(rec.SessionID, conversation.EndStatusFailed, "harness process gone without a recorded end")
	return conversation.LivenessProvenDead
}

// processGone is the liveness probe; a test seam over
// conversation.ProcessGone.
func (d *Daemon) processGone(pid int) bool {
	if d.opts.conversationProcessGone != nil {
		return d.opts.conversationProcessGone(pid)
	}
	return conversation.ProcessGone(pid)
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
		d.conversationLiveness(unended[i].SessionID, &unended[i])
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
	if errors.Is(err, conversation.ErrInvalidSessionID) || (err == nil && !found) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found", "sessionId": id})
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, ConversationView{Record: rec, RetainedReadable: store.RetainedReadable(id), Running: s.daemon.sessionRunningHere(id)})
}

// ConversationView is the GET answer: the record plus what this host
// observes now.
type ConversationView struct {
	conversation.Record
	// RetainedReadable reports whether the retained copy is on disk now.
	RetainedReadable bool `json:"retainedReadable"`
	// Running reports whether this host still runs the session.
	Running bool `json:"running"`
}

// ResumeRequest is the body of POST /api/daemon/sessions/<id>/resume.
type ResumeRequest struct {
	// Mode is auto (default), native or lossy.
	Mode string `json:"mode,omitempty"`
	// DryRun answers the decision without launching anything.
	DryRun bool `json:"dryRun,omitempty"`
	// Credential is the successor's account or key identity, when the
	// caller knows it. Absent defers the comparison to the successor's
	// runner, which refuses (native) or starts fresh (auto) on a mismatch.
	Credential *conversation.Credential `json:"credential,omitempty"`
	// Adopt names an ended session's surviving codex state when this host
	// holds no conversation record for it: a session that ended before
	// capture existed. Ignored when a record exists.
	Adopt *AdoptCodexState `json:"adopt,omitempty"`
	// Successor is the successor's launch spec. Required unless DryRun;
	// on a dry run its spec's harness, when set, is checked.
	Successor *ResumeSuccessor `json:"successor,omitempty"`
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
	// Credential is the operator's statement of the account or key the
	// session ran with. Empty infers this host's codex login when
	// CodexHome's login link is still that login's own file; otherwise the
	// credential is unverified and a native resume refuses.
	Credential *conversation.Credential `json:"credential,omitempty"`
}

// ResumeSuccessor is the successor's launch request, exactly as the
// ordinary accept path takes it. Spec.SessionID is the successor's new id.
type ResumeSuccessor struct {
	Spec   *SessionSpec   `json:"spec,omitempty"`
	Detail *SessionDetail `json:"detail,omitempty"`
}

// ResumeResponse answers a resume request.
type ResumeResponse struct {
	PredecessorSessionID string                `json:"predecessorSessionId"`
	SuccessorSessionID   string                `json:"successorSessionId,omitempty"`
	RequestedMode        conversation.Mode     `json:"requestedMode"`
	Mode                 conversation.Mode     `json:"mode,omitempty"`
	Refused              bool                  `json:"refused"`
	Reasons              []conversation.Reason `json:"reasons,omitempty"`
	Harness              string                `json:"harness,omitempty"`
	ConversationID       string                `json:"conversationId,omitempty"`
	Branch               string                `json:"branch,omitempty"`
	DryRun               bool                  `json:"dryRun,omitempty"`
	Successor            *SessionHandle        `json:"successor,omitempty"`
}

// handleSessionResume is POST /api/daemon/sessions/<id>/resume. It decides
// native or lossy against the predecessor's record, stages a copy of the
// retained conversation for a native successor, and admits the successor
// through the ordinary accept path. 200 answers a dry run, 202 a launch,
// 409 a refusal (nothing started), 400 a malformed request.
func (s *Server) handleSessionResume(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req ResumeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return
	}
	resp, status := s.daemon.ResumeSession(id, req)
	writeJSON(w, status, resp)
}

// ResumeSession is the resume route's body, callable by an embedder
// directly. It returns the answer and its HTTP status.
func (d *Daemon) ResumeSession(predecessorID string, req ResumeRequest) (*ResumeResponse, int) {
	var reqSpec *SessionSpec
	var reqDetail *SessionDetail
	if req.Successor != nil {
		reqSpec, reqDetail = req.Successor.Spec, req.Successor.Detail
	}
	mode, ok := conversation.ParseMode(req.Mode)
	resp := &ResumeResponse{PredecessorSessionID: predecessorID, RequestedMode: mode, DryRun: req.DryRun}
	if !ok {
		resp.Refused = true
		resp.Reasons = []conversation.Reason{{Code: "invalid_request", Message: fmt.Sprintf("unknown mode %q", req.Mode)}}
		return resp, http.StatusBadRequest
	}
	if !req.DryRun && (reqSpec == nil || reqSpec.SessionID == "" || reqDetail == nil) {
		resp.Refused = true
		resp.Reasons = []conversation.Reason{{Code: "invalid_request", Message: "successor.spec (with the successor's new sessionId) and successor.detail are required unless dryRun"}}
		return resp, http.StatusBadRequest
	}
	if reqSpec != nil {
		resp.SuccessorSessionID = reqSpec.SessionID
		if reqSpec.SessionID == predecessorID {
			resp.Refused = true
			resp.Reasons = []conversation.Reason{{Code: "invalid_request", Message: "a successor is a new session and needs its own id"}}
			return resp, http.StatusBadRequest
		}
	}
	store := d.conversationStore()
	var rec *conversation.Record
	readable := false
	if store != nil {
		if got, found, err := store.Get(predecessorID); err == nil && found {
			rec = &got
		}
	}
	liveness := d.conversationLiveness(predecessorID, rec)
	if rec != nil && liveness == conversation.LivenessProvenDead {
		// Re-read: the liveness probe just closed it as failed.
		if got, found, err := store.Get(predecessorID); err == nil && found {
			rec = &got
		}
		liveness = conversation.LivenessEnded
	}
	var adoptReason *conversation.Reason
	adopt := req.Adopt
	if rec == nil && adopt == nil && liveness == conversation.LivenessEnded {
		orgID := ""
		if reqSpec != nil {
			orgID = reqSpec.OrganizationID
		}
		adopt = d.shimResumeKeyAdoption(predecessorID, orgID)
	}
	if rec == nil && adopt != nil && liveness == conversation.LivenessEnded && store != nil {
		adopted, err := d.adoptCodexState(store, predecessorID, *adopt, req.DryRun)
		if err != nil {
			adoptReason = &conversation.Reason{Code: conversation.ReasonStateMissing, Message: "the named codex state cannot be adopted: " + err.Error()}
		} else {
			rec = adopted
		}
	}
	if rec != nil {
		readable = store.RetainedReadable(predecessorID) || (req.DryRun && adopt != nil && rec.Retained)
		resp.Harness, resp.ConversationID, resp.Branch = rec.Harness, rec.ConversationID, rec.Branch
	}
	creq := conversation.Request{Mode: mode}
	if req.Credential != nil {
		creq.Credential = *req.Credential
	}
	if reqSpec != nil {
		creq.Harness = reqSpec.Harness
	}
	decision := conversation.Decide(rec, readable, liveness, creq, time.Now())
	resp.Mode, resp.Refused, resp.Reasons = decision.Mode, decision.Refused, decision.Reasons
	if adoptReason != nil {
		resp.Reasons = append([]conversation.Reason{*adoptReason}, resp.Reasons...)
	}
	if decision.Refused {
		return resp, http.StatusConflict
	}
	if req.DryRun {
		return resp, http.StatusOK
	}
	spec, detail := *reqSpec, *reqDetail
	detail.SessionID = spec.SessionID
	// The successor works in a new worktree on the predecessor's branch.
	if rec != nil && rec.Branch != "" {
		if detail.Branch == "" {
			detail.Branch = rec.Branch
		}
	}
	if decision.Mode == conversation.ModeNative {
		staged, err := store.Stage(predecessorID, spec.SessionID)
		if err != nil {
			if mode == conversation.ModeNative {
				resp.Mode, resp.Refused = "", true
				resp.Reasons = append(resp.Reasons, conversation.Reason{Code: conversation.ReasonStateMissing, Message: "staging the retained conversation failed: " + err.Error()})
				return resp, http.StatusConflict
			}
			resp.Mode = conversation.ModeLossy
			resp.Reasons = append(resp.Reasons, conversation.Reason{Code: conversation.ReasonStateMissing, Message: "staging the retained conversation failed: " + err.Error()})
		} else {
			detail.NativeResume = &agent.NativeResume{
				PredecessorSessionID:          predecessorID,
				Harness:                       rec.Harness,
				ConversationID:                rec.ConversationID,
				StagedPath:                    staged,
				Strict:                        mode == conversation.ModeNative,
				ExpectedCredentialKind:        rec.Credential.Kind,
				ExpectedCredentialFingerprint: rec.Credential.Fingerprint,
			}
		}
	}
	handle, err := d.AcceptWorkWithDetail(spec, &detail)
	if err != nil {
		if detail.NativeResume != nil {
			// The staged copy belongs to a successor that never started.
			if dir, derr := store.RetainedPath(spec.SessionID); derr == nil {
				_ = os.RemoveAll(filepath.Dir(dir))
			}
		}
		resp.Refused = true
		resp.Mode = ""
		resp.Reasons = append(resp.Reasons, conversation.Reason{Code: "accept_failed", Message: err.Error()})
		return resp, http.StatusConflict
	}
	resp.Successor = handle
	return resp, http.StatusAccepted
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
		Credential:     adoptedCodexCredential(home, adopt.Credential),
	}
	// A private per-session home (the harness names them
	// donmai-codex-home-*) still holds that session's login link and
	// gateway bearer; adopting it ends the session the same way capture
	// does, so they go. The operator's own codex home declares none.
	if strings.HasPrefix(filepath.Base(home), "donmai-codex-home-") {
		capture.CredentialFiles = []string{filepath.Join(home, "auth.json"), filepath.Join(home, "mcp-gateway-fallback-bearer")}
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
	rec, _, err := store.Finalize(predecessorID, conversation.EndStatusEnded, "adopted from surviving codex state", now, d.conversationRetention())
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
		if rel, err := filepath.Rel(r, resolved); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.Join(r, rel), nil
		}
	}
	return "", errors.New("codexHome is outside the user's home and temp directories")
}

// adoptedCodexCredential is the adopted session's credential identity: the
// caller's when given; this host's codex login when the home's auth link is
// that login's own file; otherwise unknown.
func adoptedCodexCredential(home string, given *conversation.Credential) conversation.Credential {
	if given != nil && given.Known() {
		return *given
	}
	userHome, _ := os.UserHomeDir()
	login := conversation.CredentialFor(conversation.HarnessCodex, nil, os.Getenv, userHome)
	slot := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if slot == "" && userHome != "" {
		slot = filepath.Join(userHome, ".codex")
	}
	linked, err1 := os.Stat(filepath.Join(home, "auth.json"))
	hostAuth, err2 := os.Stat(filepath.Join(slot, "auth.json")) //nolint:gosec // G703: stat only, of the operator's own codex login slot.
	if err1 == nil && err2 == nil && os.SameFile(linked, hostAuth) {
		return login
	}
	if filepath.Clean(home) == filepath.Clean(slot) {
		return login
	}
	return conversation.Credential{}
}
