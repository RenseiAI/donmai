package sessionshim

// provisioning.go — the secret-free provisional progress sidecar a freshly
// launched worker writes while it is still provisioning (cloning the
// repository, installing the kit toolchain, and fetching dependencies) and
// before the harness PTY starts under shim ownership.
//
// # WHY A SIDECAR AND NOT A DISCOVERY RECORD
//
// A live discovery Record (.json) is adoptable by any daemon generation's
// startup scan and has a closed schema decoded with DisallowUnknownFields.
// A worker that is still cloning has not started a shim socket or harness PTY
// yet, so writing a .json record would make a restarted daemon try to adopt,
// quarantine, or tombstone a shim that does not exist.
//
// Storing provisioning progress under its own suffix (.provisioning) keeps
// Registry.Scan and Registry.ScanTombstones blind to it: a restart scan never
// adopts, quarantines, or tombstones a provisional record, and an older daemon
// never sees the file at all.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strconv"
	"time"
)

const (
	provisioningProgressSchemaVersion = 1
	// provisioningSuffix deliberately does NOT end in recordSuffix (".json")
	// or tombstoneSuffix (".tombstone.json"): Registry.Scan filters on
	// recordSuffix and must never see a provisional record as a live shim.
	provisioningSuffix = ".provisioning"
	// maxProvisioningProgressBytes bounds one provisional progress file on
	// disk. The payload holds only identifiers, phase, and timestamp.
	maxProvisioningProgressBytes = 1 << 10 // 1 KiB
)

// ProvisioningPhase names the worker's current pre-harness lifecycle phase.
type ProvisioningPhase string

const (
	// ProvisioningPhaseClone marks repository worktree provisioning.
	ProvisioningPhaseClone ProvisioningPhase = "clone"
	// ProvisioningPhaseToolchain marks kit toolchain provisioning.
	ProvisioningPhaseToolchain ProvisioningPhase = "toolchain"
	// ProvisioningPhaseDeps marks repository dependency installation.
	ProvisioningPhaseDeps ProvisioningPhase = "deps"
	// ProvisioningPhaseHarness marks provisioning complete and harness start
	// underway; the daemon switches from the provisioning stall bound to the
	// harness-start discovery bound measured from this transition.
	ProvisioningPhaseHarness ProvisioningPhase = "harness"
)

// Valid reports whether p is one of the known provisioning phases.
func (p ProvisioningPhase) Valid() bool {
	switch p {
	case ProvisioningPhaseClone, ProvisioningPhaseToolchain, ProvisioningPhaseDeps, ProvisioningPhaseHarness:
		return true
	default:
		return false
	}
}

// ProvisioningProgress is one launch's provisional heartbeat published while
// the worker is preparing the worktree and before the shim starts. It carries
// no secrets and is never adoptable as a live shim.
type ProvisioningProgress struct {
	SchemaVersion int    `json:"schemaVersion"`
	OrgID         string `json:"orgId"`
	SessionID     string `json:"sessionId"`
	ProcessEpoch  uint64 `json:"processEpoch"`

	PID               int    `json:"pid,omitempty"`
	ProcessStartedAt  int64  `json:"processStartedAt,omitempty"`
	ProcessStartTicks int64  `json:"processStartTicks,omitempty"`
	BootID            string `json:"bootId,omitempty"`

	Phase             ProvisioningPhase `json:"phase"`
	UpdatedAtUnixNano int64             `json:"updatedAt"`
}

// NewProvisioningProgress builds a provisioning progress record at the current
// schema version.
func NewProvisioningProgress(
	id Identity,
	processEpoch uint64,
	proc ProcessIdentity,
	phase ProvisioningPhase,
	at time.Time,
) ProvisioningProgress {
	return ProvisioningProgress{
		SchemaVersion:     provisioningProgressSchemaVersion,
		OrgID:             id.OrgID,
		SessionID:         id.SessionID,
		ProcessEpoch:      processEpoch,
		PID:               proc.PID,
		ProcessStartedAt:  proc.StartedAt,
		ProcessStartTicks: proc.StartTicks,
		BootID:            proc.BootID,
		Phase:             phase,
		UpdatedAtUnixNano: at.UTC().UnixNano(),
	}
}

// Identity returns the lifecycle identity this progress record belongs to.
func (p ProvisioningProgress) Identity() Identity {
	return Identity{OrgID: p.OrgID, SessionID: p.SessionID}
}

// ProcessIdentity returns the process identity carried by this record.
func (p ProvisioningProgress) ProcessIdentity() ProcessIdentity {
	return ProcessIdentity{
		PID:        p.PID,
		StartedAt:  p.ProcessStartedAt,
		StartTicks: p.ProcessStartTicks,
		BootID:     p.BootID,
	}
}

// UpdatedAt returns the timestamp of this progress signal.
func (p ProvisioningProgress) UpdatedAt() time.Time {
	return time.Unix(0, p.UpdatedAtUnixNano).UTC()
}

// IsComplete reports whether provisioning has finished and harness startup has
// begun.
func (p ProvisioningProgress) IsComplete() bool {
	return p.Phase == ProvisioningPhaseHarness
}

// Validate enforces the closed schema contract on a provisioning progress
// record.
func (p ProvisioningProgress) Validate() error {
	if p.SchemaVersion != provisioningProgressSchemaVersion {
		return fmt.Errorf("sessionshim: provisioning progress schemaVersion %d, want %d",
			p.SchemaVersion, provisioningProgressSchemaVersion)
	}
	if err := p.Identity().Validate(); err != nil {
		return err
	}
	if p.ProcessEpoch == 0 {
		return errors.New("sessionshim: provisioning progress processEpoch must be positive")
	}
	if !p.Phase.Valid() {
		return fmt.Errorf("sessionshim: unknown provisioning phase %q", p.Phase)
	}
	if p.UpdatedAtUnixNano <= 0 {
		return errors.New("sessionshim: provisioning progress updatedAt is missing")
	}
	return nil
}

func (p ProvisioningProgress) encode() ([]byte, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("sessionshim: encode provisioning progress: %w", err)
	}
	if len(raw) > maxProvisioningProgressBytes {
		return nil, fmt.Errorf("sessionshim: provisioning progress is %d bytes, max %d",
			len(raw), maxProvisioningProgressBytes)
	}
	return raw, nil
}

func decodeProvisioningProgress(data []byte) (ProvisioningProgress, error) {
	var p ProvisioningProgress
	if len(data) > maxProvisioningProgressBytes {
		return p, fmt.Errorf("sessionshim: provisioning progress is %d bytes, max %d",
			len(data), maxProvisioningProgressBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("sessionshim: decode provisioning progress: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return p, errors.New("sessionshim: provisioning progress has trailing data")
	}
	return p, p.Validate()
}

// provisioningProgressName returns the per-launch filename for one identity
// and process epoch. Two launches of the same session never share a file.
func provisioningProgressName(id Identity, processEpoch uint64) string {
	correlation := id.Key() + "\x1f" + strconv.FormatUint(processEpoch, 10)
	sum := sha256.Sum256([]byte(correlation))
	return hex.EncodeToString(sum[:]) + provisioningSuffix
}

// PutProvisioningProgress durably publishes the worker's latest provisioning
// progress for its launch incarnation, replacing any prior update for the same
// identity and epoch.
func (r *Registry) PutProvisioningProgress(p ProvisioningProgress) error {
	raw, err := p.encode()
	if err != nil {
		return err
	}
	return r.publish(provisioningProgressName(p.Identity(), p.ProcessEpoch), raw)
}

// ProvisioningProgress reads the provisional progress sidecar for one identity
// and process epoch.
//
// ok=false with a nil error means no provisional progress exists (e.g. a
// worker that never emits provisioning progress, or a launch whose sidecar was
// already cleaned up).
func (r *Registry) ProvisioningProgress(id Identity, processEpoch uint64) (ProvisioningProgress, bool, error) {
	raw, err := r.readEntry(provisioningProgressName(id, processEpoch))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ProvisioningProgress{}, false, nil
		}
		return ProvisioningProgress{}, false, err
	}
	p, err := decodeProvisioningProgress(raw)
	if err != nil {
		return ProvisioningProgress{}, false, err
	}
	if p.Identity() != id || p.ProcessEpoch != processEpoch {
		return ProvisioningProgress{}, false, errors.New("sessionshim: provisioning progress does not match the requested launch")
	}
	return p, true, nil
}

// RemoveProvisioningProgress deletes the provisional progress sidecar for one
// identity and process epoch. Missing files are not an error.
func (r *Registry) RemoveProvisioningProgress(id Identity, processEpoch uint64) error {
	root, err := r.openRoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.Remove(provisioningProgressName(id, processEpoch)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("sessionshim: remove provisioning progress: %w", err)
	}
	return nil
}
