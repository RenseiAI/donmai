package sessionshim

// detail.go — the secret-free session-detail sidecar a launching daemon writes
// beside a shim's discovery record, so a LATER daemon generation can keep
// serving the session's runner after a restart.
//
// # WHY IT EXISTS
//
// A daemon keeps each session's runtime credentials in memory and serves them
// to the session's runner on the local session-detail route. The runner
// re-reads that route on every platform call to pick up rotated credentials.
// The in-memory entry is filled only when work is first accepted, so a
// restarted daemon that re-adopted a still-running shim had no entry for it:
// the runner's every read answered 404, it kept presenting the credentials the
// previous daemon generation held, and the control plane — which re-issued
// them when the new generation registered — rejected every lock refresh and
// heartbeat until it declared the session orphaned.
//
// The runner already holds the credential it reads with: the per-session read
// token minted at accept. Persisting a DIGEST of that token (never the token)
// plus the session's non-secret identity lets the adopting daemon reinstall
// the entry, authenticate the runner's next read and answer it with the
// credentials of the generation that now owns the session.
//
// # WHAT IS NOT IN IT
//
// No bearer, runtime token, read token, environment snapshot, prompt or
// endpoint secret. Detail is an opaque JSON object the daemon builds from an
// allowlist of identity fields; this package bounds and validates the
// envelope and never interprets it.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"strconv"
)

const (
	sessionDetailSidecarSchemaVersion = 1
	// sessionDetailSuffix deliberately does NOT end in the record suffix: a
	// name ending in `.json` would be enumerated by Scan as a discovery record.
	sessionDetailSuffix = ".detail"
	// maxSessionDetailSidecarBytes bounds one sidecar on disk. It matches the
	// registry's per-entry read bound, which every reader enforces before
	// decoding anything.
	maxSessionDetailSidecarBytes = MaxRecordBytes
)

// SessionDetailSidecar is one launch's restorable session-detail identity.
type SessionDetailSidecar struct {
	SchemaVersion int    `json:"schemaVersion"`
	OrgID         string `json:"orgId"`
	SessionID     string `json:"sessionId"`
	ProcessEpoch  uint64 `json:"processEpoch"`

	// ReadTokenSHA256 is the lowercase hex SHA-256 of the per-session read
	// token the launching daemon stated in the runner's environment. The
	// token itself is never written: the digest is enough to authenticate
	// the runner's read and useless for minting one.
	ReadTokenSHA256 string `json:"readTokenSha256"`
	// WorkerID is the worker identity the session was claimed under. It is an
	// identifier, not a credential; a restoring daemon uses it only when it
	// does not itself hold the session's scope.
	WorkerID string `json:"workerId,omitempty"`
	// Detail is the daemon's secret-free projection of the session detail,
	// stored opaque.
	Detail json.RawMessage `json:"detail,omitempty"`
}

// NewSessionDetailSidecar builds the sidecar for one launch at the current
// schema version. readTokenSHA256 is the digest of the session's read token;
// detail is the caller's secret-free projection, stored opaque.
func NewSessionDetailSidecar(id Identity, processEpoch uint64, readTokenSHA256 [sha256.Size]byte, workerID string, detail json.RawMessage) SessionDetailSidecar {
	return SessionDetailSidecar{
		SchemaVersion:   sessionDetailSidecarSchemaVersion,
		OrgID:           id.OrgID,
		SessionID:       id.SessionID,
		ProcessEpoch:    processEpoch,
		ReadTokenSHA256: hex.EncodeToString(readTokenSHA256[:]),
		WorkerID:        workerID,
		Detail:          detail,
	}
}

// ReadTokenDigest returns the decoded read-token digest. Valid only on a
// sidecar that passed Validate.
func (s SessionDetailSidecar) ReadTokenDigest() [sha256.Size]byte {
	var out [sha256.Size]byte
	raw, err := hex.DecodeString(s.ReadTokenSHA256)
	if err == nil && len(raw) == sha256.Size {
		copy(out[:], raw)
	}
	return out
}

// Identity returns the lifecycle identity this sidecar belongs to.
func (s SessionDetailSidecar) Identity() Identity {
	return Identity{OrgID: s.OrgID, SessionID: s.SessionID}
}

// Validate enforces the sidecar contract on an encoded or decoded value.
func (s SessionDetailSidecar) Validate() error {
	if s.SchemaVersion != sessionDetailSidecarSchemaVersion {
		return errors.New("sessionshim: session detail sidecar schemaVersion is not the current version")
	}
	if err := s.Identity().Validate(); err != nil {
		return err
	}
	digest, err := hex.DecodeString(s.ReadTokenSHA256)
	if err != nil || len(digest) != sha256.Size {
		return errors.New("sessionshim: session detail sidecar read-token digest is not well-formed")
	}
	if len(s.WorkerID) > maxSessionFieldBytes {
		return errors.New("sessionshim: session detail sidecar worker id is not well-formed")
	}
	if len(s.Detail) > 0 {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(s.Detail, &object); err != nil {
			return errors.New("sessionshim: session detail sidecar detail is not a JSON object")
		}
	}
	return nil
}

func (s SessionDetailSidecar) encode() ([]byte, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, errors.New("sessionshim: encode session detail sidecar")
	}
	if len(raw) > maxSessionDetailSidecarBytes {
		return nil, errors.New("sessionshim: session detail sidecar exceeds the size bound")
	}
	return raw, nil
}

func decodeSessionDetailSidecar(data []byte) (SessionDetailSidecar, error) {
	var s SessionDetailSidecar
	if len(data) > maxSessionDetailSidecarBytes {
		return s, errors.New("sessionshim: session detail sidecar exceeds the size bound")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&s); err != nil {
		return s, errors.New("sessionshim: decode session detail sidecar")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return s, errors.New("sessionshim: session detail sidecar has trailing data")
	}
	return s, s.Validate()
}

// sessionDetailSidecarName is the per-launch filename, digested from the
// lifecycle identity and the process epoch exactly as the session sidecar's.
func sessionDetailSidecarName(id Identity, processEpoch uint64) string {
	correlation := id.Key() + "\x1f" + strconv.FormatUint(processEpoch, 10)
	sum := sha256.Sum256([]byte(correlation))
	return hex.EncodeToString(sum[:]) + sessionDetailSuffix
}

// PutSessionDetailSidecar durably publishes one launch's restorable session
// detail, replacing any previous sidecar for the same identity and epoch.
func (r *Registry) PutSessionDetailSidecar(s SessionDetailSidecar) error {
	raw, err := s.encode()
	if err != nil {
		return err
	}
	return r.publish(sessionDetailSidecarName(s.Identity(), s.ProcessEpoch), raw)
}

// SessionDetailSidecar reads the session-detail sidecar for one identity and
// process epoch. ok=false with a nil error means none exists (a launch by a
// daemon that predates it, or a launch that had no published detail).
func (r *Registry) SessionDetailSidecar(id Identity, processEpoch uint64) (SessionDetailSidecar, bool, error) {
	raw, err := r.readEntry(sessionDetailSidecarName(id, processEpoch))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return SessionDetailSidecar{}, false, nil
		}
		return SessionDetailSidecar{}, false, err
	}
	s, err := decodeSessionDetailSidecar(raw)
	if err != nil {
		return SessionDetailSidecar{}, false, err
	}
	if s.Identity() != id || s.ProcessEpoch != processEpoch {
		return SessionDetailSidecar{}, false, errors.New("sessionshim: session detail sidecar does not match the requested launch")
	}
	return s, true, nil
}

// removeSessionDetailSidecar deletes one launch's detail sidecar. Idempotent.
func (r *Registry) removeSessionDetailSidecar(id Identity, processEpoch uint64) error {
	root, err := r.openRoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.Remove(sessionDetailSidecarName(id, processEpoch)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.New("sessionshim: remove session detail sidecar")
	}
	return nil
}
