package daemon

// session_detail_restore.go — keeping a re-adopted session's runner on the
// credentials of the daemon generation that now owns it.
//
// A runner re-reads GET /api/daemon/sessions/<id> before each platform call
// and takes the worker id and runtime token it finds there. The store that
// answers that route is in memory and filled only at accept, so before this
// file a restarted daemon that re-adopted a still-running shim answered 404
// for every one of those reads. The runner kept presenting the previous
// generation's worker token, which the control plane had replaced when the
// new generation registered, and its lock refreshes, activity posts and step
// heartbeats were rejected until the session was declared orphaned.
//
// The fix is a pull, not a push. There is no authenticated runner↔daemon
// channel to push credentials over: the shim controller connection carries
// PTY frames between the daemon and the shim, and the runner is a child of
// the shim with no endpoint of its own. The runner already pulls, and already
// holds the per-session read token it pulls with. So at accept the launching
// generation persists, beside the shim's discovery record, a secret-free
// projection of the detail plus a SHA-256 of that read token; at adoption the
// new generation reinstalls the entry stamped with its own worker identity,
// and UpdateRuntimeCredentials keeps it fresh from then on.

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"

	"github.com/RenseiAI/donmai/runtime/conversation"
	"github.com/RenseiAI/donmai/sessionshim"
)

// restorableSessionDetail is the secret-free identity projection of d that a
// later daemon generation may restore. It is an ALLOWLIST: a credential field
// added to SessionDetail later is not persisted by accident. Free text
// (prompt, body, contexts) and receipts are left out too — the runner read
// them at bootstrap and never re-reads them.
func restorableSessionDetail(d *SessionDetail) *SessionDetail {
	// Preserve the claim identity for a pre-start refusal, without restoring
	// launch instructions, prompts or credentials.
	var claim *conversation.ResumeOutcome
	if d.NativeResume != nil {
		claim = &conversation.ResumeOutcome{Mode: conversation.ModeNative, PredecessorSessionID: d.NativeResume.PredecessorSessionID}
	}
	return &SessionDetail{
		Resume:            claim,
		RunPublishedAt:    d.RunPublishedAt,
		SessionID:         d.SessionID,
		AgentCardID:       d.AgentCardID,
		AgentCardName:     d.AgentCardName,
		SessionName:       d.SessionName,
		IssueID:           d.IssueID,
		IssueIdentifier:   d.IssueIdentifier,
		LinearSessionID:   d.LinearSessionID,
		ProviderSessionID: d.ProviderSessionID,
		ProjectName:       d.ProjectName,
		ProjectID:         d.ProjectID,
		RepositoryID:      d.RepositoryID,
		OrganizationID:    d.OrganizationID,
		Repository:        redactRepositoryURL(d.Repository),
		ResumeHasPrompt:   d.ResumeHasPrompt,
		WorkType:          d.WorkType,
		WorkTypeRole:      d.WorkTypeRole,
		Branch:            d.Branch,
		Harness:           d.Harness,
		ServingHost:       d.ServingHost,
		PlatformURL:       d.PlatformURL,
		CredentialPoolID:  d.CredentialPoolID,
	}
}

// writeSessionDetailSidecar persists the restorable detail of the session the
// shim launch names. It runs after the accept published the detail and minted
// the read token, so both are in the store. A session with neither (a direct
// spawner launch with no accepted detail) has nothing a runner could read and
// writes nothing.
func (d *Daemon) writeSessionDetailSidecar(registry *sessionshim.Registry, id sessionshim.Identity, processEpoch uint64) error {
	if d.sessionDetails == nil || registry == nil {
		return nil
	}
	detail, ok := d.sessionDetails.Get(id.SessionID)
	if !ok {
		return nil
	}
	token, ok := d.sessionDetails.readTokenFor(id.SessionID)
	if !ok {
		return nil
	}
	// The projection is an allowlist that never copies AuthToken (or any
	// other credential field), so the struct's credential-shaped fields are
	// empty and omitted from the encoding.
	raw, err := json.Marshal(restorableSessionDetail(detail)) //nolint:gosec // G117: allowlist projection; credential fields are never set
	if err != nil {
		return fmt.Errorf("encode restorable session detail: %w", err)
	}
	sidecar := sessionshim.NewSessionDetailSidecar(id, processEpoch, sha256.Sum256([]byte(token)), detail.WorkerID, raw)
	if err := registry.PutSessionDetailSidecar(sidecar); err != nil {
		return fmt.Errorf("write session detail sidecar: %w", err)
	}
	return nil
}

// restoreAdoptedSessionDetail reinstalls the detail entry of a session this
// daemon generation adopted rather than accepted, so the session's runner can
// keep reading fresh credentials from it.
//
// Which credentials the entry carries depends on whose scope the session is:
//   - the primary registration's scope (every session of a single-scope host):
//     this daemon's current worker id and runtime token. When adoption runs
//     before registration, the entry waits and the registration stamps it.
//   - an additional served scope (cfg.AdoptionBatchOrgIDs): the embedder holds
//     that scope's credentials, not this daemon. The entry keeps the worker
//     id it was claimed under and no token, so the embedder's refresher —
//     UpdateSessionRuntimeCredentials scoped to that worker id — re-stamps it.
func (d *Daemon) restoreAdoptedSessionDetail(registry *sessionshim.Registry, cfg SessionShimConfig, id sessionshim.Identity, processEpoch uint64) {
	if d.sessionDetails == nil || registry == nil {
		return
	}
	sidecar, found, err := registry.SessionDetailSidecar(id, processEpoch)
	if err != nil {
		slog.Error("session shim: adopted session's detail sidecar is unreadable; its runner cannot refresh credentials from this daemon",
			"session", id.String(), "error", err)
		return
	}
	if !found {
		d.restoreLegacyAdoptedSessionDetail(cfg, id)
		return
	}
	var detail SessionDetail
	if len(sidecar.Detail) > 0 {
		if err := json.Unmarshal(sidecar.Detail, &detail); err != nil {
			slog.Error("session shim: adopted session's detail sidecar does not decode; its runner cannot refresh credentials from this daemon",
				"session", id.String(), "error", err)
			return
		}
	}
	detail.SessionID = id.SessionID
	detail.WorkerID = sidecar.WorkerID
	detail.AuthToken = ""
	awaiting := false
	if !cfg.servesAdditionalScope(id.OrgID) {
		if workerID, token := d.RuntimeCredentials(); workerID != "" {
			detail.WorkerID, detail.AuthToken = workerID, token
		} else {
			awaiting = true
		}
	}
	if d.beforeRestoreAdoptedDetail != nil {
		d.beforeRestoreAdoptedDetail()
	}
	workerID, awaiting, ok := d.sessionDetails.restoreAdoptedResolved(&detail, sidecar.ReadTokenDigest(), awaiting)
	if !ok {
		return
	}
	slog.Info("session shim: restored the adopted session's credential entry",
		"session", id.String(), "workerId", workerID, "awaitingRegistration", awaiting)
}

// servesAdditionalScope reports whether orgID is one of the additional scopes
// this host composes for besides its primary registration scope.
func (c SessionShimConfig) servesAdditionalScope(orgID string) bool {
	return orgID != c.orgID() && slices.Contains(c.AdoptionBatchOrgIDs, orgID)
}

// restoreAdopted installs a restored detail for a session this generation did
// not accept. It never replaces an entry or a reservation: an accept in this
// generation owns its own detail. awaiting marks an entry adopted before this
// daemon held a worker identity.
func (s *sessionDetailStore) restoreAdopted(d *SessionDetail, readTokenDigest [sha256.Size]byte, awaiting bool) bool {
	_, _, ok := s.restoreAdoptedResolved(d, readTokenDigest, awaiting)
	return ok
}

func (s *sessionDetailStore) restoreAdoptedResolved(d *SessionDetail, readTokenDigest [sha256.Size]byte, awaiting bool) (string, bool, bool) {
	if d == nil || d.SessionID == "" {
		return "", false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.details[d.SessionID]; exists {
		return "", false, false
	}
	if _, exists := s.reserved[d.SessionID]; exists {
		return "", false, false
	}
	cp := *d
	if awaiting {
		if s.primaryIdentity.workerID != "" {
			cp.WorkerID = s.primaryIdentity.workerID
			cp.AuthToken = s.primaryIdentity.authToken
			awaiting = false
			s.applyCredentialRotationLocked(&cp)
		}
	} else {
		s.applyCredentialRotationLocked(&cp)
	}
	s.details[d.SessionID] = &cp
	s.generations[d.SessionID] = s.nextGenerationLocked()
	if s.readTokenDigests == nil {
		s.readTokenDigests = make(map[string][sha256.Size]byte)
	}
	s.readTokenDigests[d.SessionID] = readTokenDigest
	if s.restored == nil {
		s.restored = make(map[string]bool)
	}
	s.restored[d.SessionID] = awaiting
	return cp.WorkerID, awaiting, true
}

// stampAwaitingIdentity stamps workerID and authToken onto every restored
// entry still awaiting this daemon's worker identity. The registration that
// first gives the daemon an identity calls it; from then on the entries are
// attributed and UpdateRuntimeCredentials refreshes them like any other.
func (s *sessionDetailStore) stampAwaitingIdentity(workerID, authToken string) int {
	if workerID == "" {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.primaryIdentity = credentialRotation{
		workerID:  workerID,
		authToken: authToken,
	}
	stamped := 0
	for id, awaiting := range s.restored {
		if !awaiting {
			continue
		}
		if d := s.details[id]; d != nil {
			d.WorkerID = workerID
			d.AuthToken = authToken
			stamped++
		}
		s.restored[id] = false
	}
	return stamped
}

// deleteRestored removes id's entry only when it is a restored one. An
// adopted session's terminal path calls it: no accept in this generation owns
// the entry, so no Ended listener will.
func (s *sessionDetailStore) deleteRestored(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.restored[id]; !ok {
		return false
	}
	delete(s.details, id)
	delete(s.generations, id)
	delete(s.readTokens, id)
	delete(s.readTokenDigests, id)
	delete(s.restored, id)
	return true
}

// legacyReadTokenDigest is the digest a restored entry carries when no
// sidecar recorded the runner's read token. No bearer hashes to it, so every
// credentialed read of such an entry is refused, while the redacted operator
// reads (list, detail) and credential stamping work as for any adopted entry.
var legacyReadTokenDigest [sha256.Size]byte

// restoreLegacyAdoptedSessionDetail rebuilds the detail entry of an adopted
// session launched by a daemon that wrote no detail sidecar. The entry holds
// only what adoption proves — the session and its organization — and this
// daemon's worker identity, so the session is listed, its detail renders, a
// duplicate accept of the same id is refused, and runtime-credential refresh
// keeps it current. Its runner's read token was never persisted, so the
// credentialed read stays refused rather than trusting the first bearer.
func (d *Daemon) restoreLegacyAdoptedSessionDetail(cfg SessionShimConfig, id sessionshim.Identity) {
	detail := SessionDetail{SessionID: id.SessionID, OrganizationID: id.OrgID}
	awaiting := false
	if !cfg.servesAdditionalScope(id.OrgID) {
		if workerID, token := d.RuntimeCredentials(); workerID != "" {
			detail.WorkerID, detail.AuthToken = workerID, token
		} else {
			awaiting = true
		}
	}
	if d.beforeRestoreAdoptedDetail != nil {
		d.beforeRestoreAdoptedDetail()
	}
	_, awaiting, ok := d.sessionDetails.restoreAdoptedResolved(&detail, legacyReadTokenDigest, awaiting)
	if !ok {
		return
	}
	slog.Warn("session shim: adopted session has no detail sidecar (launched by an older daemon); "+
		"restored its listing and detail without a runner read credential",
		"session", id.String(), "awaitingRegistration", awaiting)
}
