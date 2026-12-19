package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// sessionMirrorLease is the minimal lease contract held on behalf of a
// single-repository clone worker. *repokeeper.Lease satisfies it directly.
type sessionMirrorLease interface {
	Dir() string
	Release()
}

type mirrorLeaseEntry struct {
	sessionID string
	lease     sessionMirrorLease
}

// sessionMirrorLeaseRegistry tracks repository-keeper mirror leases acquired
// on behalf of running workers. Keeping the leases inside the daemon ensures
// workers never touch the keeper's lock files directly, and guarantees every
// lease is released on clone completion, clone failure, launch abandon,
// session exit, or daemon shutdown.
type sessionMirrorLeaseRegistry struct {
	mu       sync.Mutex
	nextSeq  uint64
	leases   map[string]mirrorLeaseEntry
	bySess   map[string]map[string]struct{}
	inFlight map[string]map[uint64]context.CancelFunc

	// acquireOverride is an optional test seam that replaces
	// d.RepoKeeperMirror for lease-lifecycle tests.
	acquireOverride func(ctx context.Context, remote string) (sessionMirrorLease, bool)
}

func (d *Daemon) acquireMirrorLeaseHandle(ctx context.Context, remote string) (sessionMirrorLease, bool) {
	d.mirrorLeases.mu.Lock()
	override := d.mirrorLeases.acquireOverride
	d.mirrorLeases.mu.Unlock()
	if override != nil {
		return override(ctx, remote)
	}
	lease, ok := d.RepoKeeperMirror(ctx, remote)
	if !ok || lease == nil {
		return nil, false
	}
	return lease, true
}

// acquireSessionMirrorLease acquires a keeper mirror lease for sessionID and
// remote, tracking it so it can never outlive the session or launch.
func (d *Daemon) acquireSessionMirrorLease(ctx context.Context, sessionID, remote string) (leaseID, dir string, ok bool) {
	if d == nil || sessionID == "" || strings.TrimSpace(remote) == "" {
		return "", "", false
	}
	reqCtx, cancel := context.WithCancel(ctx)
	d.mirrorLeases.mu.Lock()
	d.mirrorLeases.nextSeq++
	seq := d.mirrorLeases.nextSeq
	if d.mirrorLeases.inFlight == nil {
		d.mirrorLeases.inFlight = make(map[string]map[uint64]context.CancelFunc)
	}
	if d.mirrorLeases.inFlight[sessionID] == nil {
		d.mirrorLeases.inFlight[sessionID] = make(map[uint64]context.CancelFunc)
	}
	d.mirrorLeases.inFlight[sessionID][seq] = cancel
	d.mirrorLeases.mu.Unlock()

	defer func() {
		cancel()
		d.mirrorLeases.mu.Lock()
		if m := d.mirrorLeases.inFlight[sessionID]; m != nil {
			delete(m, seq)
			if len(m) == 0 {
				delete(d.mirrorLeases.inFlight, sessionID)
			}
		}
		d.mirrorLeases.mu.Unlock()
	}()

	lease, acquired := d.acquireMirrorLeaseHandle(reqCtx, remote)
	if !acquired || lease == nil {
		return "", "", false
	}
	dir = lease.Dir()
	if dir == "" || reqCtx.Err() != nil {
		lease.Release()
		return "", "", false
	}

	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		lease.Release()
		return "", "", false
	}
	leaseID = hex.EncodeToString(nonce[:])

	d.mirrorLeases.mu.Lock()
	if reqCtx.Err() != nil {
		d.mirrorLeases.mu.Unlock()
		lease.Release()
		return "", "", false
	}
	if d.mirrorLeases.leases == nil {
		d.mirrorLeases.leases = make(map[string]mirrorLeaseEntry)
	}
	if d.mirrorLeases.bySess == nil {
		d.mirrorLeases.bySess = make(map[string]map[string]struct{})
	}
	if d.mirrorLeases.bySess[sessionID] == nil {
		d.mirrorLeases.bySess[sessionID] = make(map[string]struct{})
	}
	d.mirrorLeases.leases[leaseID] = mirrorLeaseEntry{sessionID: sessionID, lease: lease}
	d.mirrorLeases.bySess[sessionID][leaseID] = struct{}{}
	d.mirrorLeases.mu.Unlock()
	return leaseID, dir, true
}

// releaseSessionMirrorLease releases one previously acquired lease belonging
// to sessionID. Idempotent: releasing an already-released or unknown lease is
// a no-op returning false.
func (d *Daemon) releaseSessionMirrorLease(sessionID, leaseID string) bool {
	if d == nil || sessionID == "" || leaseID == "" {
		return false
	}
	d.mirrorLeases.mu.Lock()
	entry, ok := d.mirrorLeases.leases[leaseID]
	if !ok || entry.sessionID != sessionID {
		d.mirrorLeases.mu.Unlock()
		return false
	}
	delete(d.mirrorLeases.leases, leaseID)
	if set := d.mirrorLeases.bySess[sessionID]; set != nil {
		delete(set, leaseID)
		if len(set) == 0 {
			delete(d.mirrorLeases.bySess, sessionID)
		}
	}
	d.mirrorLeases.mu.Unlock()
	entry.lease.Release()
	return true
}

// releaseSessionMirrorLeases releases every open mirror lease held for
// sessionID and cancels any in-flight acquire for it.
func (d *Daemon) releaseSessionMirrorLeases(sessionID string) {
	if d == nil || sessionID == "" {
		return
	}
	d.mirrorLeases.mu.Lock()
	var cancels []context.CancelFunc
	for _, cancel := range d.mirrorLeases.inFlight[sessionID] {
		cancels = append(cancels, cancel)
	}
	var toRelease []sessionMirrorLease
	for leaseID := range d.mirrorLeases.bySess[sessionID] {
		if entry, ok := d.mirrorLeases.leases[leaseID]; ok {
			toRelease = append(toRelease, entry.lease)
			delete(d.mirrorLeases.leases, leaseID)
		}
	}
	delete(d.mirrorLeases.bySess, sessionID)
	d.mirrorLeases.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	for _, lease := range toRelease {
		lease.Release()
	}
}

// releaseAllSessionMirrorLeases releases every open mirror lease held by the
// daemon and cancels all in-flight acquires. Called on daemon shutdown.
func (d *Daemon) releaseAllSessionMirrorLeases() {
	if d == nil {
		return
	}
	d.mirrorLeases.mu.Lock()
	var cancels []context.CancelFunc
	for _, perSess := range d.mirrorLeases.inFlight {
		for _, cancel := range perSess {
			cancels = append(cancels, cancel)
		}
	}
	var toRelease []sessionMirrorLease
	for id, entry := range d.mirrorLeases.leases {
		toRelease = append(toRelease, entry.lease)
		delete(d.mirrorLeases.leases, id)
	}
	clear(d.mirrorLeases.bySess)
	d.mirrorLeases.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	for _, lease := range toRelease {
		lease.Release()
	}
}

type mirrorAcquireRequest struct {
	Remote string `json:"remote"`
}

type mirrorAcquireResponse struct {
	OK      bool   `json:"ok"`
	LeaseID string `json:"leaseId,omitempty"`
	Dir     string `json:"dir,omitempty"`
}

type mirrorReleaseRequest struct {
	LeaseID string `json:"leaseId"`
}

type mirrorReleaseResponse struct {
	OK bool `json:"ok"`
}

// sessionMirrorPath reports whether path targets a session mirror-lease action
// (/api/daemon/sessions/<id>/mirror/acquire or .../mirror/release).
func sessionMirrorPath(path string) (sessionID, action string, ok bool) {
	const prefix = "/api/daemon/sessions/"
	tail, hasPrefix := strings.CutPrefix(path, prefix)
	if !hasPrefix {
		return "", "", false
	}
	for _, act := range []string{"acquire", "release"} {
		suffix := "/mirror/" + act
		if id, hasSuffix := strings.CutSuffix(tail, suffix); hasSuffix {
			if id == "" || strings.Contains(id, "/") {
				return "", "", false
			}
			return id, act, true
		}
	}
	return "", "", false
}

func (s *Server) authenticateSessionMirrorRequest(w http.ResponseWriter, r *http.Request, id string) (*SessionDetail, bool) {
	if local := s.daemon.localRuntime.Load(); local != nil {
		projection, err := local.authenticate(r.Context(), id, localBearer(r))
		if err != nil {
			http.Error(w, "attempt authentication required", http.StatusUnauthorized)
			return nil, false
		}
		detail, err := local.detail(projection)
		if err != nil {
			return nil, true
		}
		return detail, true
	}
	if !s.sessionDetailAuthenticated(r, id) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or invalid session credential"})
		return nil, false
	}
	detail, _ := s.daemon.SessionDetail(id)
	return detail, true
}

// selectTrustedMirrorRemote selects the daemon-admitted repository URL from
// detail that matches requested (or detail.Repository when requested is
// empty). The returned string always comes from the daemon's own admitted
// SessionDetail, never from the HTTP request body, preventing a worker from
// steering the keeper or git toward an unadmitted remote.
func selectTrustedMirrorRemote(detail *SessionDetail, requested string) (string, bool) {
	if detail == nil {
		return "", false
	}
	want := strings.TrimSpace(requested)
	if admitted := strings.TrimSpace(detail.Repository); admitted != "" {
		if want == "" || want == admitted {
			return admitted, true
		}
	}
	if detail.RepositoryDeclaration != nil && want != "" {
		for _, repo := range detail.RepositoryDeclaration.Repositories {
			if admitted := strings.TrimSpace(repo.Source.Repository); admitted != "" && want == admitted {
				return admitted, true
			}
		}
	}
	return "", false
}

// handleSessionMirrorAcquire handles POST /api/daemon/sessions/<id>/mirror/acquire.
// On keeper availability it returns {ok:true, leaseId, dir}; on any degradation
// (keeper disabled, unready, revoked, over budget, unadmitted remote, or error)
// it returns 200 OK with {ok:false} so the worker degrades cleanly to a plain
// clone.
func (s *Server) handleSessionMirrorAcquire(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	detail, authed := s.authenticateSessionMirrorRequest(w, r, id)
	if !authed {
		return
	}
	var req mirrorAcquireRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return
	}
	trustedRemote, ok := selectTrustedMirrorRemote(detail, req.Remote)
	if !ok {
		writeJSON(w, http.StatusOK, mirrorAcquireResponse{OK: false})
		return
	}
	// An initial bare mirror clone can exceed the control server's 30s default
	// WriteTimeout; clear the write deadline for this handler and let the
	// request context bound the wait.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	leaseID, dir, ok := s.daemon.acquireSessionMirrorLease(r.Context(), id, trustedRemote)
	if !ok {
		writeJSON(w, http.StatusOK, mirrorAcquireResponse{OK: false})
		return
	}
	writeJSON(w, http.StatusOK, mirrorAcquireResponse{
		OK:      true,
		LeaseID: leaseID,
		Dir:     dir,
	})
}

// handleSessionMirrorRelease handles POST /api/daemon/sessions/<id>/mirror/release.
// Release is idempotent so retries or concurrent teardown cleanups succeed.
func (s *Server) handleSessionMirrorRelease(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	if _, authed := s.authenticateSessionMirrorRequest(w, r, id); !authed {
		return
	}
	var req mirrorReleaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.daemon.releaseSessionMirrorLease(id, req.LeaseID)
	writeJSON(w, http.StatusOK, mirrorReleaseResponse{OK: true})
}
