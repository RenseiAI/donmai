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
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/provider/harness/codex"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/conversation"
	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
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

// Check reservations before active sessions so a handoff between the
// two checks cannot hide a launch.
func (d *Daemon) sessionStartingOrRunning(id string) bool {
	return d.sessionReserved(id) || d.sessionRunningHere(id)
}

func (d *Daemon) sessionReserved(id string) bool {
	if details := d.sessionDetails; details != nil {
		details.mu.RLock()
		reserved := details.reserved[id] != nil
		details.mu.RUnlock()
		if reserved {
			return true
		}
	}
	if s := d.Spawner(); s != nil {
		s.mu.Lock()
		_, reserved := s.spawnReservations[id]
		s.mu.Unlock()
		return reserved
	}
	return false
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

// Login comparison outcomes reported alongside a conversation's saved-state
// availability, resume preflight, and diagnostics.
const (
	LoginStatusMatch     = "match"
	LoginStatusDifferent = "different"
	LoginStatusUnknown   = "unknown"
)

const reasonInheritanceDepth = "inheritance_depth_exhausted"

func (d *Daemon) inheritanceDepth() int {
	if cfg := d.Config(); cfg != nil {
		if n := cfg.SessionConversation.MaxInheritanceDepth; n > 0 && n <= maxConversationInheritanceDepth {
			return n
		}
	}
	return 16
}

// classifyLoginStatus distinguishes whether the conversation's recorded login
// matches, differs from, or cannot be verified against the current login.
func classifyLoginStatus(conversationCred, currentCred conversation.Credential) string {
	if !conversationCred.Known() || !currentCred.Known() {
		return LoginStatusUnknown
	}
	if conversationCred == currentCred {
		return LoginStatusMatch
	}
	return LoginStatusDifferent
}

func credentialPtr(c conversation.Credential) *conversation.Credential {
	if !c.Known() {
		return nil
	}
	cp := c
	return &cp
}

func containsSessionID(ids []string, target string) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}

// conversationOrgID leaves the scope unknown when a legacy session has
// neither live detail nor a launch receipt.
func (d *Daemon) conversationOrgID(store *conversation.Store, id string) string {
	if detail, ok := d.SessionDetail(id); ok && detail.OrganizationID != "" {
		return detail.OrganizationID
	}
	if receipt, ok, _ := store.GetLaunchReceipt(id); ok {
		return receipt.OrganizationID
	}
	return ""
}

// effectiveConversationSource walks backward from sessionID across spawn-failed
// native successors that are no longer running and never created a conversation
// record of their own, returning the owning predecessor session id, the visited
// successor ids, and whether the configured limit prevented resolution. A session
// that is still running, holds its own record (valid or corrupt/unreadable), or
// was not a native successor stops the walk immediately.
func (d *Daemon) effectiveConversationSource(store *conversation.Store, sessionID, orgID string) (source string, chain []string, exhausted bool) {
	start := sessionID
	limit := d.inheritanceDepth()
	cur := start
	for {
		_, found, err := store.Get(cur)
		if err != nil {
			return start, nil, false
		}
		if found {
			return cur, chain, false
		}
		out, ok := store.ResumeOutcomeOf(cur)
		if !ok || out.Mode != conversation.ModeNative || out.EndStatus != conversation.EndStatusFailed {
			if cur != start {
				if _, found, err := store.GetLaunchReceipt(cur); err == nil && found {
					return cur, chain, false
				}
			}
			return start, nil, false
		}
		if !inheritanceReceiptsMatchOrg(store, orgID, cur, nil) || d.sessionRunningHere(cur) || d.shimLiveness(cur, orgID) != conversation.LivenessEnded {
			return start, nil, false
		}
		pred := strings.TrimSpace(out.PredecessorSessionID)
		if pred == "" || pred == cur || containsSessionID(chain, pred) {
			return start, nil, false
		}
		if len(chain) >= limit {
			return start, nil, true
		}
		chain = append(chain, cur)
		cur = pred
	}
}

// finalizeConversation closes id's record at its end: retain the
// conversation, delete declared credentials, stamp the retention deadline.
func (d *Daemon) finalizeConversation(id, status, reason string) (missing bool) {
	store := d.conversationStore()
	if store == nil || id == "" {
		slog.Warn("daemon: cannot verify conversation record at session end", "session_id", id, "reason", "conversation store or session unavailable")
		return false
	}
	unlock := d.lockPredecessor(id)
	defer unlock()
	// The spawner marks a worker terminal before delivering its end event.
	// A running handle here belongs to a newer delivery of the same id.
	if spawner := d.Spawner(); spawner != nil {
		for _, h := range spawner.ActiveSessions() {
			if h.SessionID == id && h.State == SessionRunning {
				return false
			}
		}
	}
	// A missing detail cannot authorize closing a published run. Older
	// workers that never carried a publication still match a legacy record.
	var published time.Time
	if detail, ok := d.SessionDetail(id); ok {
		published = detail.RunPublishedAt
	}
	prior, exists, err := store.Get(id)
	if err != nil || exists && !prior.RunPublishedAt.Equal(published) {
		return false
	}
	retention, err := d.runRetention(id, &prior)
	if err != nil {
		logRunStaysOpen(id, err)
		return false
	}
	opts := conversation.FinalizeOptions{Status: status, Reason: reason, EndedAt: d.conversationNow(), Retention: retention, Now: d.conversationNow()}
	out, hasOutcome := store.ResumeOutcomeOf(id)
	if exists {
		opts.Expected = &prior
	} else {
		opts.ExpectedPublication = &published
	}
	rec, found, err := store.FinalizeWith(id, opts)
	if err != nil {
		slog.Warn( //nolint:gosec // G706: structured slog handler escapes values; the id is a daemon-validated session id
			"daemon: conversation retention incomplete", "session_id", id, "err", err)
	}
	// A missing capture alone cannot distinguish a failed worker from a
	// successful one whose report was lost. Persist the first terminal event
	// before releasing anything so recovery can make the same decision.
	if err == nil && hasOutcome && out.Mode == conversation.ModeNative && out.EndStatus == "" {
		out.EndStatus = status
		if writeErr := store.PutResumeOutcome(id, out); writeErr != nil {
			slog.Warn("daemon: cannot persist native resume end status", "err", writeErr)
		} else if !found && status == conversation.EndStatusFailed {
			orgID := d.conversationOrgID(store, id)
			if d.shimLiveness(id, orgID) == conversation.LivenessEnded {
				target, chain, exhausted := d.effectiveConversationSource(store, out.PredecessorSessionID, orgID)
				if !exhausted && inheritanceReceiptsMatchOrg(store, orgID, target, chain) {
					store.ReleaseSuccessor(target, id)
				}
			}
		}
	}
	if found && err == nil {
		logConversationRetention(rec)
	}
	return !found && err == nil
}

// logRunStaysOpen names the one reason why a proven end does not close a run.
// Any period of our own could delete the only copy too early.
func logRunStaysOpen(id string, err error) {
	slog.Warn("daemon: conversation stays open, its retention setting cannot be read", "session_id", id, "err", err) //nolint:gosec // G706: structured slog handler escapes values; the id is a daemon-validated session id
}

func logConversationRetention(rec conversation.Record) {
	if rec.RetainedFiles == 0 {
		slog.Warn("daemon: no conversation files retained", "session_id", rec.SessionID)
		return
	}
	if e := rec.Earlier; e != nil && !e.Until.IsZero() {
		slog.Warn("daemon: run left no conversation files, the copy of an earlier run stays and lacks the later turns", "session_id", rec.SessionID, "retain_until", rec.RetainUntil)
		return
	}
	slog.Info("daemon: conversation retained", "session_id", rec.SessionID, "files", rec.RetainedFiles,
		"credentials_deleted", len(rec.CredentialsDeleted), "retain_until", rec.RetainUntil)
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
	missing := d.finalizeConversation(ev.Spec.SessionID, status, reason)
	harness := conversation.NormalizeHarness(ev.Spec.Harness)
	if missing && (harness == conversation.HarnessCodex || harness == conversation.HarnessClaude) {
		slog.Warn("daemon: session ended without a conversation record", "session_id", ev.Spec.SessionID, "reason", "no conversation capture received")
	}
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
	case EvidenceRunningHere, EvidenceLiveOwner:
		return PredecessorRunning
	case EvidenceRecordedEnd, EvidenceProcessGone, EvidencePIDReused, EvidenceShimReaped:
		return PredecessorEnded
	}
	return PredecessorUnknown
}

// endedEvidence is the evidence behind an ended record, read back from the
// reason it was closed with.
func endedEvidence(reason string) string {
	if reason == adoptedEndReason {
		return EvidenceAdoptedState
	}
	if reason == orphanReapedEndReason {
		return EvidenceShimReaped
	}
	for evidence, r := range provenGoneEndReasons {
		if reason == r {
			return evidence
		}
	}
	return EvidenceRecordedEnd
}

// harnessProvenGoneScoped reports whether an unended session's harness is
// proven gone, and by what evidence ("" when it is not): the recorded
// harness process is gone or its pid now names another process (the OS
// start identity no longer matches), or the session shim that owned the
// session left an org-scoped tombstone proving it reaped the harness
// process group.
func (d *Daemon) harnessProvenGoneScoped(rec *conversation.Record, orgID string) (string, time.Time) {
	if orgID == "" {
		orgID = rec.OrganizationID
	}
	// A missing end marker is a zero one, which belongs to no run.
	tomb, _ := d.shimTombstone(runSessionID(rec), orgID)
	return d.runProvenGone(rec, tomb)
}

// runProvenGone judges a run by its own process, or else by the one of the
// session's end markers that was recorded for this run.
func (d *Daemon) runProvenGone(rec *conversation.Record, tombs ...sessionshim.Tombstone) (string, time.Time) {
	evidence := d.harnessProcessGone(rec.Capture)
	// An unresolved start identity vetoes the markers, but a bare PID may
	// have been reused.
	if evidence != "" || rec.HarnessPID > 0 && (rec.HarnessStartedAt != 0 || rec.HarnessStartTicks != 0) {
		return evidence, time.Time{}
	}
	var own []sessionshim.Tombstone
	for _, t := range tombs {
		e := conversation.Evidence{Started: time.Unix(0, t.HarnessStartedAt), Observed: t.ObservedAt()}
		if t.ResumeKey != nil {
			e.ConversationID = t.ResumeKey.ThreadID
		}
		if rec.Owns(e) {
			own = append(own, t)
		}
	}
	if len(own) != 1 || !own[0].GroupReaped {
		return "", time.Time{}
	}
	return EvidenceShimReaped, own[0].ObservedAt()
}

// harnessProcessGone is the process half of harnessProvenGoneScoped. A
// recorded start identity is compared to whatever the pid names now; a bare
// pid proves death only when no process has it at all.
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

// Archived records have their own storage key but share the session's registry and policy.
func runSessionID(rec *conversation.Record) string {
	if rec.OriginalSessionID != "" {
		return rec.OriginalSessionID
	}
	// Pre-upgrade archives used the capture timestamp as a suffix.
	return strings.TrimSuffix(rec.SessionID, fmt.Sprintf("-run-%d", rec.CapturedAt.UnixNano()))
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
		// Each record below is judged on its own evidence. One that cannot be
		// read stays, and must not keep the login files of the others.
		slog.Warn("daemon: conversation sweep could not list records", "err", err)
	}
	scan := d.scratchRegistryScan()
	warned := map[string]bool{}
	for i := range unended {
		if d.landingCtx != nil && d.landingCtx.Err() != nil {
			return
		}
		rec := &unended[i]
		id := runSessionID(rec)
		inv := scan()
		if inv == nil || inv.live[id] || d.sessionRunningHere(id) {
			continue
		}
		// The registry names a live record after its session, so a file that
		// cannot be used keeps exactly one run open. Any other name, and a
		// damaged end record, never speaks for a running session.
		key := sessionshim.Identity{OrgID: d.effectiveShimOrgID(rec.OrganizationID), SessionID: id}
		if err := inv.unusable[key.RecordName()]; err != nil {
			if !warned[key.RecordName()] {
				slog.Warn("daemon: conversation stays open, its session record cannot be read", "session_id", id, "err", err) //nolint:gosec // G706: structured slog handler escapes values; the id is a daemon-validated session id
			}
			warned[key.RecordName()] = true
			continue
		}
		evidence, endedAt := d.runProvenGone(rec, inv.tombs[key]...)
		if evidence != "" && (d.landingCtx == nil || d.landingCtx.Err() == nil) {
			d.finalizeJudgedConversation(rec.SessionID, conversation.EndStatusFailed, provenGoneEndReasons[evidence], endedAt, rec)
		}
	}
	// Retry deferred scratch on every pass, including records closed by
	// another recovery path since the previous pass.
	if d.landingCtx != nil && d.landingCtx.Err() != nil {
		return
	}
	d.sweepScratchWithScan(scan)
	if d.landingCtx != nil && d.landingCtx.Err() != nil {
		return
	}
	removed, err := store.Sweep(now, d.conversationRetention(), func(id, org string) bool {
		// Asked first: an admission ends only after its session is listed.
		if _, pending := d.admitting.Load(id); pending {
			return true
		}
		inv := scan()
		key := sessionshim.Identity{OrgID: d.effectiveShimOrgID(org), SessionID: id}
		return inv == nil || inv.live[id] || inv.unusable[key.RecordName()] != nil || d.sessionStartingOrRunning(id)
	})
	if err != nil {
		slog.Warn("daemon: conversation sweep incomplete", "err", err)
	}
	if len(removed) > 0 {
		slog.Info("daemon: conversation retention expired", "removed", len(removed))
	}
}

func (d *Daemon) finalizeJudgedConversation(id, status, reason string, endedAt time.Time, expected *conversation.Record) {
	store := d.conversationStore()
	if store == nil || id == "" {
		return
	}
	now := d.conversationNow()
	end := endedAt
	if end.IsZero() || end.After(now) {
		end = now
	}
	if expected == nil {
		return
	}
	retention, err := d.runRetention(id, expected)
	if err != nil {
		logRunStaysOpen(id, err)
		return
	}
	rec, found, err := store.FinalizeWith(id, conversation.FinalizeOptions{
		Expected:  expected,
		Status:    status,
		Reason:    reason,
		EndedAt:   end,
		Retention: retention,
		Now:       now,
	})
	if err != nil {
		slog.Warn( //nolint:gosec // G706: structured slog handler escapes values; the id is a daemon-validated session id
			"daemon: conversation retention incomplete", "session_id", id, "err", err)
	}
	if found && err == nil {
		logConversationRetention(rec)
	}
}

// startConversationSweepLoop runs sweepConversations once now and then
// hourly until ctx ends.
func (d *Daemon) startConversationSweepLoop(ctx context.Context) {
	if d.conversationStore() == nil {
		return
	}
	done := make(chan struct{})
	d.conversationSweepDone = done
	go func() {
		defer close(done)
		d.sweepConversations(time.Now())
		ticker := time.NewTicker(conversationSweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-d.landingCtx.Done():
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
		http.Error(w, "invalid body", http.StatusBadRequest)
		return
	}
	capture.Harness = conversation.NormalizeHarness(capture.Harness)
	capture.OrganizationID = strings.TrimSpace(capture.OrganizationID)
	var started time.Time
	if detail, ok := s.daemon.SessionDetail(id); ok {
		if detail.SessionID != id || (detail.OrganizationID != "" && capture.OrganizationID != "" && detail.OrganizationID != capture.OrganizationID) {
			http.Error(w, "conversation does not match session", http.StatusBadRequest)
			return
		}
		started = detail.RunPublishedAt
		if !started.IsZero() &&
			detail.Resume != nil && detail.Resume.Mode == conversation.ModeNative && detail.Resume.PredecessorSessionID != "" {
			// The claim lies on the session that owns the conversation, which is
			// not the named predecessor after a failed launch in between.
			pred := detail.Resume.PredecessorSessionID
			if detail.NativeResume != nil && detail.NativeResume.PredecessorSessionID != "" {
				pred = detail.NativeResume.PredecessorSessionID
			}
			unlock := s.daemon.lockPredecessor(pred)
			defer unlock()
			if capture.ResumeNotStarted && capture.RunPublishedAt.Equal(started) {
				current, active := s.daemon.SessionDetail(id)
				rec, found, err := store.Get(id)
				if !active || !current.RunPublishedAt.Equal(started) || err != nil || found && (!rec.Ended() || !started.After(*rec.EndedAt)) {
					http.Error(w, "invalid resume report", http.StatusConflict)
					return
				}
				if holder, ok := store.SuccessorOf(pred); ok && holder == id {
					// The session goes on, and it can still fail without a
					// conversation of its own. Its outcome then leads the next
					// follow-up back to this one, and it holds its retention.
					store.DiscardStaged(id)
					store.ReleaseSuccessor(pred, id)
				}
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		if capture.OrganizationID == "" {
			capture.OrganizationID = detail.OrganizationID
		}
	}
	if capture.ResumeNotStarted {
		http.Error(w, "invalid resume report", http.StatusConflict)
		return
	}
	receipt, hasReceipt, err := store.GetLaunchReceipt(id)
	if err != nil || (hasReceipt && receipt.OrganizationID != "" && capture.OrganizationID != "" && receipt.OrganizationID != capture.OrganizationID) {
		http.Error(w, "cannot verify conversation owner", http.StatusBadRequest)
		return
	}
	if capture.OrganizationID == "" {
		capture.OrganizationID = receipt.OrganizationID
	}
	// A refused report would lose the conversation with the worker's scratch
	// directory. Without a period the run stays open until one can be read.
	var period *time.Duration
	if retention, err := s.daemon.conversationRetentionFor(id); err == nil {
		period = &retention
	} else {
		slog.Warn("daemon: conversation recorded without its retention setting", "session_id", id, "err", err) //nolint:gosec // G706: structured slog handler escapes values; the id is a daemon-validated session id
	}
	rec, err := store.CaptureWithRetention(id, capture, s.daemon.conversationNow(), started, period)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, &rec)
}

// handleConversationRecord is GET /api/daemon/sessions/<id>/conversation.
func (s *Server) handleConversationRecord(w http.ResponseWriter, r *http.Request, id string) {
	store := s.daemon.conversationStore()
	if store == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found", "sessionId": id})
		return
	}
	orgID := conversationRequestOrg(r)
	if orgID == "" {
		orgID = s.daemon.conversationOrgID(store, id)
	}
	sourceID, chain, exhausted := s.daemon.effectiveConversationSource(store, id, orgID)
	recordOrg, valid := receiptScope(store, orgID, sourceID, chain)
	if !valid {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found", "sessionId": id})
		return
	}
	if exhausted {
		writeJSON(w, http.StatusConflict, map[string]string{"error": reasonInheritanceDepth, "sessionId": id})
		return
	}
	inherited := sourceID != id
	rec, found, err := store.Get(sourceID)
	if errors.Is(err, conversation.ErrInvalidSessionID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found", "sessionId": id})
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	outcome, hasOutcome := store.ResumeOutcomeOf(id)
	receipt, hasReceipt, _ := store.GetLaunchReceipt(sourceID)
	if (found && recordOrg != "" && rec.OrganizationID != "" && recordOrg != rec.OrganizationID) || (!found && !hasOutcome && !hasReceipt) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found", "sessionId": id})
		return
	}
	view := ConversationView{
		Running: s.daemon.sessionRunningHere(id),
	}
	switch {
	case found:
		if !rec.Credential.Known() && !rec.CredentialUnverified && hasReceipt && receipt.Credential.Known() {
			rec.Credential = receipt.Credential
		}
		view.Record = rec
		view.SessionID = id
		view.RetainedReadable = store.RetainedReadable(sourceID)
		view.SavedStateAvailable = rec.Retained && view.RetainedReadable && !rec.Expired(s.daemon.conversationNow())
	case hasReceipt:
		view.Record = conversation.Record{
			SessionID: id,
			Capture: conversation.Capture{
				Harness:        receipt.Harness,
				OrganizationID: receipt.OrganizationID,
				Credential:     receipt.Credential,
				Cwd:            receipt.Cwd,
				Branch:         receipt.Branch,
			},
			CapturedAt: receipt.LaunchedAt,
		}
	default:
		view.Record = conversation.Record{
			SessionID: id,
			Capture: conversation.Capture{
				Harness:        conversation.NormalizeHarness(outcome.Harness),
				ConversationID: outcome.ConversationID,
			},
		}
	}
	if inherited {
		view.InheritedFrom = sourceID
	}
	if hasOutcome {
		view.Resume = &outcome
	}
	if holder, ok := store.SuccessorOf(sourceID); ok && (!inherited || !containsSessionID(chain, holder)) {
		view.ResumedBy = holder
	}
	view.Login = credentialPtr(view.Credential)
	var currentCred conversation.Credential
	if harness := conversation.NormalizeHarness(view.Harness); harness != "" {
		currentCred = s.daemon.hostCredential(harness, "", nil)
	}
	view.CurrentLogin = credentialPtr(currentCred)
	view.LoginStatus = classifyLoginStatus(view.Credential, currentCred)
	writeJSON(w, http.StatusOK, view)
}

// ConversationView is the GET answer: the record plus what this host
// observes now.
type ConversationView struct {
	conversation.Record
	// InheritedFrom names the predecessor session whose conversation record
	// this session inherited after failing at spawn without creating a
	// conversation of its own.
	InheritedFrom string `json:"inheritedFrom,omitempty"`
	// Login is the non-secret provider account or API key identity that the
	// conversation ran under, when known.
	Login *conversation.Credential `json:"login,omitempty"`
	// CurrentLogin is this host's current provider account or API key
	// identity for the conversation's harness, when known.
	CurrentLogin *conversation.Credential `json:"currentLogin,omitempty"`
	// LoginStatus classifies Login against CurrentLogin: "match",
	// "different", or "unknown".
	LoginStatus string `json:"loginStatus,omitempty"`
	// SavedStateAvailable reports whether retained conversation state is
	// unexpired and readable on this host.
	SavedStateAvailable bool `json:"savedStateAvailable"`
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
	// CandidateBinding optionally pins the opaque candidate binding observed
	// during preview so claim-time rediscovery refuses if the on-disk
	// candidate changed.
	CandidateBinding string `json:"candidateBinding,omitempty"`
	// Cwd optionally hints the predecessor's original working directory for
	// orphan discovery when it differs from <state home>/worktrees/<id>.
	Cwd string `json:"cwd,omitempty"`
}

// ResumeRequest is the body of POST /api/daemon/sessions/<id>/resume, a
// read-only preflight: it answers what a successor claimed now would get
// and starts nothing. Successors are launched by claiming a session that
// carries a ResumeDirective.
type ResumeRequest struct {
	// OrganizationID scopes shim and record resolution to this exact
	// organization. Never falls back across tenants.
	OrganizationID string `json:"organizationId,omitempty"`
	// Mode is auto (default), native or lossy.
	Mode string `json:"mode,omitempty"`
	// DryRun must be true: the route launches nothing.
	DryRun bool `json:"dryRun"`
	// Harness is the successor's harness. Absent assumes the predecessor's.
	Harness string `json:"harness,omitempty"`
	// ConversationID is the conversation the caller expects; see
	// ResumeDirective.ConversationID.
	ConversationID string `json:"conversationId,omitempty"`
	// Cwd optionally hints the predecessor's original working directory for
	// orphan discovery when it differs from <state home>/worktrees/<id>.
	Cwd string `json:"cwd,omitempty"`
	// CandidateBinding optionally verifies a previously observed opaque
	// candidate binding.
	CandidateBinding string `json:"candidateBinding,omitempty"`
	// Interactive selects the PTY login path for credential lookup.
	Interactive     bool `json:"interactive,omitempty"`
	EndpointBound   bool `json:"endpointBound,omitempty"`
	PlatformGateway bool `json:"platformGateway,omitempty"`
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
	// ConversationID is the recorded thread id. Empty requires a unique
	// top-level thread in CodexHome (whose cwd is Cwd, when set).
	ConversationID string `json:"conversationId,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	Branch         string `json:"branch,omitempty"`
}

// ResumeResponse answers a resume preflight.
type ResumeResponse struct {
	PredecessorSessionID string                `json:"predecessorSessionId"`
	InheritedFrom        string                `json:"inheritedFrom,omitempty"`
	RequestedMode        conversation.Mode     `json:"requestedMode"`
	Mode                 conversation.Mode     `json:"mode,omitempty"`
	Refused              bool                  `json:"refused"`
	Reasons              []conversation.Reason `json:"reasons,omitempty"`
	Harness              string                `json:"harness,omitempty"`
	ConversationID       string                `json:"conversationId,omitempty"`
	Branch               string                `json:"branch,omitempty"`
	// CandidateBinding is the opaque binding token for an unretained
	// candidate discovered during preview. Passing it on claim ensures
	// claim-time rediscovery adopts the exact same candidate.
	CandidateBinding string `json:"candidateBinding,omitempty"`
	DryRun           bool   `json:"dryRun"`
	// CredentialSource is "runner" when final verification must wait for launch.
	// Otherwise it identifies the request's credential, or this host's current one for the harness.
	CredentialSource string `json:"credentialSource,omitempty"`
	LaunchAssumption string `json:"launchAssumption,omitempty"`
	// ConversationLogin is the non-secret provider account or API key
	// identity that the original conversation ran under, when known.
	ConversationLogin *conversation.Credential `json:"conversationLogin,omitempty"`
	// CurrentLogin is the non-secret provider account or API key identity
	// evaluated for the successor, when known.
	CurrentLogin *conversation.Credential `json:"currentLogin,omitempty"`
	// LoginStatus classifies ConversationLogin against CurrentLogin:
	// "match", "different", or "unknown".
	LoginStatus string `json:"loginStatus,omitempty"`
	// SavedStateAvailable reports whether retained conversation state is
	// unexpired and readable on this host.
	SavedStateAvailable bool `json:"savedStateAvailable"`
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
	if strings.TrimSpace(req.OrganizationID) == "" {
		req.OrganizationID = conversationRequestOrg(r)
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
		predecessorID:      predecessorID,
		mode:               mode,
		harness:            req.Harness,
		conversationID:     req.ConversationID,
		cwd:                req.Cwd,
		candidateBinding:   req.CandidateBinding,
		credential:         req.Credential,
		interactive:        req.Interactive,
		endpointBound:      req.EndpointBound,
		platformGateway:    req.PlatformGateway,
		adopt:              req.Adopt,
		orgID:              req.OrganizationID,
		requireSameAccount: req.RequireSameAccount,
		workspacePolicy:    workspacePolicy,
		repository:         req.Repository,
	})
	resp.InheritedFrom = ev.inheritedFrom
	resp.Mode, resp.Refused, resp.Reasons = ev.mode, ev.refused, ev.reasons
	resp.Harness, resp.ConversationID, resp.Branch = ev.harness, ev.conversationID, ev.branch
	resp.CandidateBinding = ev.candidateBinding
	resp.LaunchAssumption = ev.launchAssumption
	resp.CredentialSource, resp.ResumedBy = ev.credentialSource, ev.resumedBy
	resp.ConversationLogin = credentialPtr(ev.conversationCredential)
	resp.CurrentLogin = credentialPtr(ev.credential)
	resp.LoginStatus = ev.loginStatus
	resp.SavedStateAvailable = ev.savedStateAvailable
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
	predecessorID    string
	mode             conversation.Mode
	harness          string
	conversationID   string
	cwd              string
	candidateBinding string
	interactive      bool
	platformGateway  bool
	endpointBound    bool
	// credential is the caller's statement. Nil uses the projected host launch.
	credential *conversation.Credential
	authMode   string
	env        map[string]string
	adopt      *AdoptCodexState
	orgID      string
	// requireSameAccount refuses every mode, lossy included, unless the
	// successor's account is the one the predecessor recorded.
	requireSameAccount bool
	workspacePolicy    conversation.WorkspacePolicy
	repository         string
}

// resumeEvaluation is the answer: the mode to use (native or lossy), or a
// refusal, with every failed precondition.
type resumeEvaluation struct {
	mode                   conversation.Mode
	refused                bool
	reasons                []conversation.Reason
	rec                    *conversation.Record
	inheritedFrom          string
	harness                string
	conversationID         string
	branch                 string
	candidateBinding       string
	conversationCredential conversation.Credential
	credential             conversation.Credential
	credentialSource       string
	loginStatus            string
	savedStateAvailable    bool
	resumedBy              string
	launchAssumption       string
	// predecessor and evidence state the predecessor's liveness as the
	// host can prove it (PredecessorRunning/Ended/Unknown, Evidence*).
	predecessor string
	evidence    string
	workspace   *conversation.WorkspaceOutcome
}

// evaluateResume runs the shared read-only resolver and returns its
// evaluation without mutating disk or daemon state.
func (d *Daemon) evaluateResume(in resumeInput) resumeEvaluation {
	return d.resolveResume(in).eval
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
// ordinary admission: under a per-predecessor lock it runs the shared
// resolver, closes proven-dead unended records or retains an eligible
// orphaned candidate once, claims the predecessor for this successor (at
// most once), stages a copy of the retained conversation, and records the
// outcome on the session's detail and in the conversation store. A refused
// native directive returns *ResumeRefusal. The returned rollback undoes
// what this call created when the admission that follows fails.
func (d *Daemon) admitResume(spec SessionSpec, detail *SessionDetail) (func(ownsFolder bool), error) {
	dir := spec.Resume
	noop := func(bool) {}
	mode, ok := conversation.ParseMode(dir.Mode)
	workspacePolicy, wsPolicyErr := validateResumeWorkspacePolicy(dir.WorkspacePolicy)
	refuse := func(reasons ...conversation.Reason) (func(ownsFolder bool), error) {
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
			briefLossySuccessor(detail, dir)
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

	unlock := d.lockPredecessor(dir.PredecessorSessionID)
	defer func() { unlock() }()

	input := resumeInput{
		predecessorID:      dir.PredecessorSessionID,
		mode:               mode,
		harness:            spec.Harness,
		conversationID:     dir.ConversationID,
		cwd:                dir.Cwd,
		candidateBinding:   dir.CandidateBinding,
		authMode:           spec.AuthMode,
		interactive:        spec.Mode == interactiveRunMode || detail != nil && detail.Mode == interactiveRunMode,
		endpointBound:      hasResumeEndpoint(detail),
		platformGateway:    hasPlatformGateway(detail),
		env:                spec.Env,
		adopt:              dir.Adopt,
		orgID:              orgID,
		requireSameAccount: dir.RequireSameAccount,
		workspacePolicy:    workspacePolicy,
		repository:         repoURL,
	}
	res := d.resolveResume(input)
	claimTarget := dir.PredecessorSessionID
	if res.inheritedFrom != "" && res.inheritedFrom != dir.PredecessorSessionID {
		target := res.inheritedFrom
		unlock()
		unlock = d.lockPredecessors(dir.PredecessorSessionID, target)
		res = d.resolveResume(input)
		if res.inheritedFrom != "" {
			claimTarget = res.inheritedFrom
		}
	}
	if res.liveness == conversation.LivenessProvenDead && res.finalizeRecord != nil {
		d.finalizeJudgedConversation(
			claimTarget,
			conversation.EndStatusFailed,
			provenGoneEndReasons[res.eval.evidence],
			res.livenessEndedAt,
			res.finalizeRecord,
		)
		res = d.resolveResume(input)
		if res.inheritedFrom != "" {
			claimTarget = res.inheritedFrom
		} else {
			claimTarget = dir.PredecessorSessionID
		}
	}
	ev := res.eval
	if ev.refused {
		return refuse(ev.reasons...)
	}
	if dir.RequireSameAccount && detail == nil {
		return refuse(conversation.Reason{Code: reasonInvalidRequest, Message: "account verification requires session detail"})
	}
	degrade := func(reason conversation.Reason) (func(ownsFolder bool), error) {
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
		if claimTarget != dir.PredecessorSessionID {
			if existingHolder, ok := store.SuccessorOf(claimTarget); ok && containsSessionID(res.inheritedChain, existingHolder) {
				store.ReleaseSuccessor(claimTarget, existingHolder)
			}
		}
		holder, won, err := store.ClaimSuccessor(claimTarget, spec.SessionID)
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
			created = true
		}
	}
	if ev.mode == conversation.ModeNative && res.candidate != nil {
		retainedRec, err := d.retainCandidateOnce(store, claimTarget, res.candidate, res.now)
		if err != nil {
			if created {
				store.ReleaseSuccessor(claimTarget, spec.SessionID)
				created = false
			}
			if r, err := degrade(conversation.Reason{Code: conversation.ReasonStateMissing, Message: "retaining the discovered conversation failed: " + err.Error()}); err != nil {
				return r, err
			}
		} else {
			ev.rec = retainedRec
		}
	}
	if ev.mode == conversation.ModeNative {
		path, err := store.Stage(claimTarget, spec.SessionID)
		if err != nil {
			if created {
				store.ReleaseSuccessor(claimTarget, spec.SessionID)
				created = false
			}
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
	if dir.RequireSameAccount {
		cred := ev.rec.Credential
		outcome.RequiredCredential = &cred
	}
	if detail != nil {
		if staged != "" {
			detail.ResumeHasPrompt = strings.TrimSpace(dir.Prompt) != ""
			detail.NativeResume = &agent.NativeResume{
				PredecessorSessionID:          claimTarget,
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
			briefLossySuccessor(detail, dir)
		}
		out := outcome
		detail.Resume = &out
	}
	err := d.keepRunRetention(store, spec.SessionID)
	if err == nil {
		err = store.PutResumeOutcome(spec.SessionID, outcome)
	}
	if err != nil {
		if created {
			store.ReleaseSuccessor(claimTarget, spec.SessionID)
		}
		return refuse(conversation.Reason{Code: conversation.ReasonStateMissing, Message: "could not save the successor resume policy"})
	}
	return func(ownsFolder bool) {
		if created {
			store.ReleaseSuccessor(claimTarget, spec.SessionID)
			if ownsFolder {
				store.DiscardAdmission(spec.SessionID)
			}
		}
	}, nil
}

// briefLossySuccessor hands the directive's briefing to a successor this host
// runs lossy. The runner starts the session from it, as the first user turn of
// an interactive session or the user prompt of a headless one, and the host
// compiles the session's plan from the same field, so it must not be folded
// into the claim's own prompts: an admitted payload replaces those. A prompt
// the claim already carries is kept.
func briefLossySuccessor(detail *SessionDetail, dir *ResumeDirective) {
	own := detail.StagePrompt
	if detail.Mode == "interactive" {
		own = detail.InitialPrompt
	}
	first := own
	if own == "" && strings.TrimSpace(dir.Briefing) != "" {
		detail.ResumeBriefing = dir.Briefing
		first = dir.Briefing
	}
	detail.ResumeHasPrompt = prompt.EndsWithMessage(first, dir.Prompt)
}

// shimResumeKeyAdoptionWithMeta returns the exact org-scoped shim resume
// locator along with its source ("shim_live" or "shim_tombstone") and the
// tombstone's original end time when present.
func (d *Daemon) shimResumeKeyAdoptionWithMeta(sessionID, organizationID string) (*AdoptCodexState, string, time.Time) {
	if key, found := d.sessionResumeKey(sessionID, organizationID); found {
		return &AdoptCodexState{CodexHome: key.CodexHome, ConversationID: key.ThreadID}, "shim_live", time.Time{}
	}
	tomb, ok := d.shimTombstone(sessionID, organizationID)
	if !ok || tomb.ResumeKey == nil {
		return nil, "", time.Time{}
	}
	return &AdoptCodexState{CodexHome: tomb.ResumeKey.CodexHome, ConversationID: tomb.ResumeKey.ThreadID}, "shim_tombstone", tomb.ObservedAt()
}

// adoptCodexState turns a surviving codex home into the predecessor's
// conversation record: captured, closed as ended, and retained like any
// other. A dry run validates the same way and builds the record in memory
// without writing anything.
func (d *Daemon) adoptCodexState(store *conversation.Store, predecessorID string, adopt AdoptCodexState, dryRun bool) (*conversation.Record, error) {
	now := d.conversationNow()
	cand, reason := d.inspectCodexAdopt(predecessorID, "", adopt, "explicit_adopt", time.Time{}, now)
	if reason != nil {
		return nil, errors.New(reason.Message)
	}
	d.reconcileLaunchReceipt(store, predecessorID, cand)
	if dryRun {
		return candidateRecord(predecessorID, cand, now), nil
	}
	return d.retainCandidateOnce(store, predecessorID, cand, now)
}

// adoptableHome resolves a named codex home and accepts it only under a
// root a codex home lives in on this host: the user's home directory or the
// temp directory where the harness creates private per-session homes
// (roots, when set, replaces both). Containment under a trusted root is
// verified before any filesystem access on home, and every path component
// inside the root is inspected through os.OpenRoot so symlinks and path
// traversal are rejected.
func adoptableHome(home string, roots []string) (string, error) {
	if !filepath.IsAbs(home) {
		return "", errors.New("codexHome must be an absolute path")
	}
	if hasPathTraversalSegment(home) {
		return "", errors.New("codexHome must not contain path traversal")
	}
	clean := filepath.Clean(home)
	if len(roots) == 0 {
		if userHome, err := os.UserHomeDir(); err == nil {
			roots = append(roots, userHome)
		}
		roots = append(roots, os.TempDir())
	}
	for _, root := range roots {
		cleanRoot := filepath.Clean(root)
		resolvedRoot, err := filepath.EvalSymlinks(cleanRoot)
		if err != nil {
			continue
		}
		resolvedRoot = filepath.Clean(resolvedRoot)
		rootVariants := []string{cleanRoot}
		if resolvedRoot != cleanRoot {
			rootVariants = append(rootVariants, resolvedRoot)
		}
		for _, candidateRoot := range rootVariants {
			rel, err := filepath.Rel(candidateRoot, clean)
			if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || hasPathTraversalSegment(rel) {
				continue
			}
			confined, err := verifyReadableDirInRoot(resolvedRoot, rel)
			if err != nil {
				return "", err
			}
			candidate := filepath.Clean(confined)
			rootPrefix := filepath.Clean(resolvedRoot) + string(filepath.Separator)
			if !strings.HasPrefix(candidate, rootPrefix) {
				continue
			}
			return candidate, nil
		}
	}
	return "", errors.New("codexHome is outside the user's home and temp directories")
}

// verifyReadableDirInRoot opens trustedRoot via os.OpenRoot, verifies that
// rel (a strictly relative path) contains no symlink components at any
// prefix and names a readable directory, and returns the canonical path
// inside trustedRoot.
func verifyReadableDirInRoot(trustedRoot, rel string) (string, error) {
	r, err := os.OpenRoot(trustedRoot)
	if err != nil {
		return "", errors.New("codexHome is not present")
	}
	defer func() { _ = r.Close() }()

	parts := strings.Split(filepath.Clean(rel), string(filepath.Separator))
	var prefix string
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", errors.New("codexHome must not contain path traversal")
		}
		if prefix == "" {
			prefix = part
		} else {
			prefix = filepath.Join(prefix, part)
		}
		info, err := r.Lstat(prefix)
		if err != nil {
			return "", errors.New("codexHome is not present")
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("codexHome must not be a symlink")
		}
		if !info.IsDir() {
			return "", errors.New("codexHome is not a directory")
		}
	}
	f, err := r.Open(prefix)
	if err != nil {
		return "", errors.New("codexHome is not readable")
	}
	_, rerr := f.Readdirnames(1)
	_ = f.Close()
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return "", errors.New("codexHome is not readable")
	}
	return filepath.Join(trustedRoot, prefix), nil
}

// hostCredential is the credential identity a successor launched here
// with env runs as: a key that reaches the child, else the account of this host's
// login for harness. A test seam replaces it so tests never read the
// host's own login files.
func (d *Daemon) hostCredential(harness, authMode string, env map[string]string) conversation.Credential {
	return d.launchCredential(conversation.NormalizeHarness(harness), authMode, env, false, false)
}

func hasPlatformGateway(detail *SessionDetail) bool {
	return detail != nil && detail.PlatformURL != "" && detail.McpAuthToken != ""
}

func hasResumeEndpoint(detail *SessionDetail) bool {
	if detail == nil || detail.ResolvedProfile == nil {
		return false
	}
	profile := detail.ResolvedProfile
	return profile.Endpoint != nil || strings.EqualFold(strings.TrimSpace(profile.ServingHost), string(agent.HostGateway))
}

func (d *Daemon) launchCredential(harness, authMode string, env map[string]string, interactive, platformGateway bool) conversation.Credential {
	if d.opts.conversationHostCredential != nil {
		return d.opts.conversationHostCredential(harness, conversation.CredentialEnv(harness, authMode, env))
	}
	// Reproduce the worker's inherited layer, then the runner's filtering.
	process := map[string]string{}
	for _, entry := range composeEnv(d.opts.SpawnerOptions.BaseEnv, runtimeenv.FilterHostOwnedMap(env)) {
		k, v, _ := strings.Cut(entry, "=")
		process[k] = v
	}
	spec := agent.Spec{AuthMode: agent.AuthMode(authMode), Env: map[string]string{}}
	composer := runtimeenv.NewComposer()
	// A blocked override can still arrive through the runner's session
	// payload. In that case the inherited login cannot prove the account.
	if conversation.HasBlockedCredential(harness, conversation.CredentialEnv(harness, authMode, env), composer.IsBlocked) {
		return conversation.Credential{}
	}
	for _, entry := range composer.Compose(process, agent.Spec{}) {
		k, v, _ := strings.Cut(entry, "=")
		spec.Env[k] = v
	}
	if interactive {
		if harness == conversation.HarnessCodex && platformGateway {
			return codex.PlatformInteractiveCredential(conversation.Capture{Harness: harness}, spec.Env, func(k string) string { return process[k] }, process["HOME"])
		}
		spec.Interactive = &agent.InteractiveSpec{}
	}
	return runner.LaunchCredential(conversation.Capture{Harness: harness}, spec, func(k string) string { return process[k] }, process["HOME"])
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

// keepRunRetention hands the session's setting to an open run that has none,
// directly before a launch replaces it. A launch refused earlier changes nothing.
func (d *Daemon) keepRunRetention(store *conversation.Store, id string) error {
	period, unread := d.conversationRetentionFor(id)
	return store.KeepRetention(id, period, unread != nil)
}

// recordHarnessStateRetention keeps the work item's
// harnessStateRetentionDays for the session, read when it ends.
func (d *Daemon) recordHarnessStateRetention(spec SessionSpec) error {
	store := d.conversationStore()
	if store == nil {
		return nil
	}
	// With a directive, the resume admission already replaced the setting.
	if spec.Resume == nil {
		if err := d.keepRunRetention(store, spec.SessionID); err != nil {
			slog.Warn("daemon accept: earlier conversation setting not saved", "session_id", spec.SessionID, "err", err)
		}
		// An earlier run of this id may have been staged to continue another.
		store.DiscardStaged(spec.SessionID)
	}
	if err := store.ClearRunOverrides(spec.SessionID, spec.Resume != nil); err != nil {
		return err
	}
	if spec.HarnessStateRetentionDays != nil {
		return store.PutRetentionDays(spec.SessionID, *spec.HarnessStateRetentionDays)
	}
	return nil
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
	if spawner := d.Spawner(); cwd == "" && spawner != nil && spawner.opts.WorktreeParentDir != "" {
		if layout, err := sessionWorkareaLayout(spawner.opts.WorktreeParentDir, spec); err == nil {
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

	predecessorID := ""
	switch {
	case spec.Resume != nil && strings.TrimSpace(spec.Resume.PredecessorSessionID) != "":
		predecessorID = strings.TrimSpace(spec.Resume.PredecessorSessionID)
	case detail != nil && detail.Resume != nil && strings.TrimSpace(detail.Resume.PredecessorSessionID) != "":
		predecessorID = strings.TrimSpace(detail.Resume.PredecessorSessionID)
	}

	// An endpoint or a spawn hook decides the login later. Without them the
	// daemon has looked itself, and a login it cannot name is not the host's.
	decidedLater := hasResumeEndpoint(detail) || d.opts.SpawnerOptions.OnPreSpawn != nil
	var credential conversation.Credential
	if !decidedLater {
		credential = d.launchCredential(harness, spec.AuthMode, spec.Env, spec.Mode == interactiveRunMode || detail != nil && detail.Mode == interactiveRunMode, hasPlatformGateway(detail))
	}
	receipt := conversation.LaunchReceipt{
		Version:                 conversation.LaunchReceiptVersion,
		LaunchCredentialVersion: conversation.LaunchCredentialVersion,
		SessionID:               spec.SessionID,
		PredecessorSessionID:    predecessorID,
		OrganizationID:          orgID,
		Harness:                 harness,
		Credential:              credential,
		OwnCredential:           !credential.Known() && (!decidedLater || conversation.HasOwnCredential(harness, conversation.CredentialEnv(harness, spec.AuthMode, spec.Env))),
		Cwd:                     cwd,
		Branch:                  branch,
		Locator:                 locator,
		LaunchedAt:              launchedAt,
		RetentionDays:           retentionDays,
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
