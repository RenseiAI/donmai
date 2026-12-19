package sessionshim

// prep.go — the non-adoptable workspace-preparation progress sidecar a
// launching shim worker writes while cloning, fetching, adding a worktree, or
// running workspace setup commands before publishing its discovery record.
//
// # WHY NON-ADOPTABLE AND NOT A RECORD FIELD
//
// The §D6 discovery Record is published only after the harness starts, and
// Registry.Scan enumerates only the `.json` record suffix. Storing preparation
// progress under the `.prep` suffix keeps it completely invisible to
// Registry.Scan, ScanTombstones, ScanWithdrawnAbsences, and every daemon
// restart adoption scan. An older daemon never sees the file, and a restarting
// daemon never mistakes a still-preparing launch for an adoptable or
// quarantined shim.
//
// # REAL PROGRESS ONLY
//
// WorkspacePrepReporter never runs a background timer or blind heartbeat: every
// update is driven exclusively by a step transition or real observed bytes from
// git/setup subprocesses. A hung clone that writes zero bytes advances neither
// ProgressSeq nor LastProgressUnixNano, so the daemon's stall timeout fires and
// reaps the stuck worker.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	prepSidecarSchemaVersion = 1
	// prepSuffix deliberately does NOT end in `.json` so Registry.Scan,
	// ScanTombstones, and adoption scans never see it.
	prepSuffix               = ".prep"
	maxPrepSidecarBytes      = 2 << 10 // 2 KiB
	maxPrepPhaseBytes        = 64
	maxPrepDetailBytes       = 256
	defaultPrepWriteInterval = time.Second
)

// WorkspacePrepState is the lifecycle phase recorded in a launch's prep
// sidecar.
type WorkspacePrepState string

const (
	// WorkspacePrepPreparing reports that the worker is actively preparing its
	// workspace (clone, fetch, worktree add, or setup commands).
	WorkspacePrepPreparing WorkspacePrepState = "preparing_workspace"
	// WorkspacePrepComplete reports that workspace preparation finished and the
	// worker is proceeding to launch its harness and publish discovery.
	WorkspacePrepComplete WorkspacePrepState = "ready_for_harness"
)

// Standard sub-phase names carried in WorkspacePrepRecord.Phase.
const (
	WorkspacePrepPhaseClone       = "clone"
	WorkspacePrepPhaseFetch       = "fetch"
	WorkspacePrepPhaseWorktreeAdd = "worktree_add"
	WorkspacePrepPhaseSetup       = "setup"
)

// WorkspacePrepRecord is the secret-free, non-adoptable progress snapshot a
// launching worker publishes while preparing its workspace.
type WorkspacePrepRecord struct {
	SchemaVersion int    `json:"schemaVersion"`
	OrgID         string `json:"orgId"`
	SessionID     string `json:"sessionId"`
	ProcessEpoch  uint64 `json:"processEpoch"`

	PID               int    `json:"pid"`
	ProcessStartedAt  int64  `json:"processStartedAt,omitempty"`
	ProcessStartTicks int64  `json:"processStartTicks,omitempty"`
	BootID            string `json:"bootId,omitempty"`

	State  WorkspacePrepState `json:"state"`
	Phase  string             `json:"phase,omitempty"`
	Detail string             `json:"detail,omitempty"`

	ProgressSeq   uint64 `json:"progressSeq"`
	BytesObserved uint64 `json:"bytesObserved,omitempty"`

	StartedAtUnixNano    int64 `json:"startedAtUnixNano"`
	LastProgressUnixNano int64 `json:"lastProgressUnixNano"`
	CompletedAtUnixNano  int64 `json:"completedAtUnixNano,omitempty"`
}

// Identity returns the lifecycle identity this sidecar belongs to.
func (p WorkspacePrepRecord) Identity() Identity {
	return Identity{OrgID: p.OrgID, SessionID: p.SessionID}
}

// ProcessIdentity returns the process identity carried in the record.
func (p WorkspacePrepRecord) ProcessIdentity() ProcessIdentity {
	return ProcessIdentity{
		PID:        p.PID,
		StartedAt:  p.ProcessStartedAt,
		StartTicks: p.ProcessStartTicks,
		BootID:     p.BootID,
	}
}

// Validate enforces the sidecar schema and size bounds on an encoded or decoded
// WorkspacePrepRecord.
func (p WorkspacePrepRecord) Validate() error {
	if p.SchemaVersion != prepSidecarSchemaVersion {
		return errors.New("sessionshim: workspace prep sidecar schemaVersion is not the current version")
	}
	if err := p.Identity().Validate(); err != nil {
		return err
	}
	if p.ProcessEpoch == 0 {
		return errors.New("sessionshim: workspace prep sidecar processEpoch must be positive")
	}
	if p.PID <= 0 {
		return errors.New("sessionshim: workspace prep sidecar pid must be positive")
	}
	switch p.State {
	case WorkspacePrepPreparing:
	case WorkspacePrepComplete:
		if p.CompletedAtUnixNano <= 0 {
			return errors.New("sessionshim: completed workspace prep sidecar requires completedAtUnixNano")
		}
	default:
		return errors.New("sessionshim: workspace prep sidecar state is not valid")
	}
	if len(p.Phase) > maxPrepPhaseBytes || strings.ContainsAny(p.Phase, "\x00\r\n") {
		return errors.New("sessionshim: workspace prep sidecar phase is not well-formed")
	}
	if len(p.Detail) > maxPrepDetailBytes || strings.ContainsAny(p.Detail, "\x00\r\n") {
		return errors.New("sessionshim: workspace prep sidecar detail is not well-formed")
	}
	if p.StartedAtUnixNano <= 0 || p.LastProgressUnixNano <= 0 {
		return errors.New("sessionshim: workspace prep sidecar timestamps must be positive")
	}
	return nil
}

func (p WorkspacePrepRecord) encode() ([]byte, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, errors.New("sessionshim: encode workspace prep sidecar")
	}
	if len(raw) > maxPrepSidecarBytes {
		return nil, errors.New("sessionshim: workspace prep sidecar exceeds the size bound")
	}
	return raw, nil
}

func decodeWorkspacePrepRecord(data []byte) (WorkspacePrepRecord, error) {
	var p WorkspacePrepRecord
	if len(data) > maxPrepSidecarBytes {
		return p, errors.New("sessionshim: workspace prep sidecar exceeds the size bound")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&p); err != nil {
		return p, errors.New("sessionshim: decode workspace prep sidecar")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return p, errors.New("sessionshim: workspace prep sidecar has trailing data")
	}
	return p, p.Validate()
}

func prepSidecarName(id Identity, processEpoch uint64) string {
	correlation := id.Key() + "\x1f" + strconv.FormatUint(processEpoch, 10)
	sum := sha256.Sum256([]byte(correlation))
	return hex.EncodeToString(sum[:]) + prepSuffix
}

// PutWorkspacePrep durably publishes one launch's workspace-preparation
// progress sidecar, replacing any previous snapshot for the same identity and
// process epoch.
func (r *Registry) PutWorkspacePrep(rec WorkspacePrepRecord) error {
	raw, err := rec.encode()
	if err != nil {
		return err
	}
	return r.publish(prepSidecarName(rec.Identity(), rec.ProcessEpoch), raw)
}

// WorkspacePrep reads the workspace-preparation progress sidecar for one
// identity and process epoch.
//
// ok=false with a nil error means no sidecar exists (the worker has not
// started workspace preparation or predates prep reporting). A sidecar that
// exists but fails the size, identity, or schema bounds returns an error.
func (r *Registry) WorkspacePrep(id Identity, processEpoch uint64) (WorkspacePrepRecord, bool, error) {
	raw, err := r.readEntry(prepSidecarName(id, processEpoch))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return WorkspacePrepRecord{}, false, nil
		}
		return WorkspacePrepRecord{}, false, err
	}
	rec, err := decodeWorkspacePrepRecord(raw)
	if err != nil {
		return WorkspacePrepRecord{}, false, err
	}
	if rec.Identity() != id || rec.ProcessEpoch != processEpoch {
		return WorkspacePrepRecord{}, false, errors.New("sessionshim: workspace prep sidecar does not match the requested launch")
	}
	return rec, true, nil
}

// RemoveWorkspacePrep deletes one launch's workspace-preparation sidecar.
// Idempotent: a missing file is not an error.
func (r *Registry) RemoveWorkspacePrep(id Identity, processEpoch uint64) error {
	root, err := r.openRoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.Remove(prepSidecarName(id, processEpoch)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.New("sessionshim: remove workspace prep sidecar")
	}
	return nil
}

// WorkspacePrepReporter publishes throttled, real-progress workspace-prep
// updates to the registry's non-adoptable `.prep` sidecar.
//
// It never spawns a ticker or background heartbeat: if the underlying clone or
// setup command hangs silently with zero output, no write occurs and the
// daemon's stall timeout reaps the worker.
type WorkspacePrepReporter struct {
	registry     *Registry
	id           Identity
	processEpoch uint64
	proc         ProcessIdentity
	minInterval  time.Duration
	now          func() time.Time

	mu            sync.Mutex
	startedAt     time.Time
	lastWrite     time.Time
	lastProgress  time.Time
	phase         string
	detail        string
	progressSeq   uint64
	bytesObserved uint64
	completed     bool
}

// NewWorkspacePrepReporter constructs a reporter for a worker launched under
// the per-session shim launch contract.
func NewWorkspacePrepReporter(launch Launch) (*WorkspacePrepReporter, error) {
	registry, err := NewRegistry(launch.RegistryDir)
	if err != nil {
		return nil, err
	}
	proc, err := Self()
	if err != nil {
		return nil, err
	}
	return NewWorkspacePrepReporterWithRegistry(registry, launch.Identity, launch.ProcessEpoch, proc, defaultPrepWriteInterval, nil), nil
}

// NewWorkspacePrepReporterWithRegistry constructs a reporter against an
// explicit registry, process identity, throttle interval, and clock.
func NewWorkspacePrepReporterWithRegistry(
	registry *Registry,
	id Identity,
	processEpoch uint64,
	proc ProcessIdentity,
	minInterval time.Duration,
	now func() time.Time,
) *WorkspacePrepReporter {
	if minInterval <= 0 {
		minInterval = defaultPrepWriteInterval
	}
	if now == nil {
		now = time.Now
	}
	return &WorkspacePrepReporter{
		registry:     registry,
		id:           id,
		processEpoch: processEpoch,
		proc:         proc,
		minInterval:  minInterval,
		now:          now,
	}
}

// Begin records the start of workspace preparation (or an explicit phase
// transition) and publishes immediately without waiting for the throttle
// interval.
func (w *WorkspacePrepReporter) Begin(phase, detail string) error {
	if w == nil || w.registry == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.completed {
		return nil
	}
	ts := w.now()
	if w.startedAt.IsZero() {
		w.startedAt = ts
	}
	if cleanPhase := sanitizePrepPhase(phase); cleanPhase != "" {
		w.phase = cleanPhase
	}
	if cleanDetail := sanitizePrepDetail(detail); cleanDetail != "" {
		w.detail = cleanDetail
	}
	w.progressSeq++
	w.lastProgress = ts
	w.lastWrite = ts
	return w.publishLocked(WorkspacePrepPreparing, time.Time{})
}

// Progress records real observed bytes or a sub-phase transition during
// workspace preparation. Calls with zero bytes, empty detail, and no phase
// change are ignored so idle polls can never keep a hung worker alive.
func (w *WorkspacePrepReporter) Progress(phase string, bytesDelta int, detail string) error {
	if w == nil || w.registry == nil {
		return nil
	}
	cleanPhase := sanitizePrepPhase(phase)
	cleanDetail := sanitizePrepDetail(detail)

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.completed {
		return nil
	}
	phaseChanged := cleanPhase != "" && cleanPhase != w.phase
	if bytesDelta <= 0 && cleanDetail == "" && !phaseChanged {
		return nil
	}
	ts := w.now()
	if w.startedAt.IsZero() {
		w.startedAt = ts
	}
	if bytesDelta > 0 {
		w.bytesObserved += uint64(bytesDelta)
	}
	if cleanPhase != "" {
		w.phase = cleanPhase
	}
	if cleanDetail != "" {
		w.detail = cleanDetail
	}
	w.lastProgress = ts

	// Publish immediately on first write, on any phase transition, or once the
	// throttle interval has elapsed since the previous disk write.
	if !w.lastWrite.IsZero() && !phaseChanged && ts.Sub(w.lastWrite) < w.minInterval {
		return nil
	}
	w.progressSeq++
	w.lastWrite = ts
	return w.publishLocked(WorkspacePrepPreparing, time.Time{})
}

// Complete marks workspace preparation finished and publishes immediately so
// the daemon starts the post-preparation discovery bound.
func (w *WorkspacePrepReporter) Complete() error {
	if w == nil || w.registry == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.completed {
		return nil
	}
	ts := w.now()
	if w.startedAt.IsZero() {
		w.startedAt = ts
	}
	w.completed = true
	w.progressSeq++
	w.lastProgress = ts
	w.lastWrite = ts
	return w.publishLocked(WorkspacePrepComplete, ts)
}

func (w *WorkspacePrepReporter) publishLocked(state WorkspacePrepState, completedAt time.Time) error {
	rec := WorkspacePrepRecord{
		SchemaVersion:        prepSidecarSchemaVersion,
		OrgID:                w.id.OrgID,
		SessionID:            w.id.SessionID,
		ProcessEpoch:         w.processEpoch,
		PID:                  w.proc.PID,
		ProcessStartedAt:     w.proc.StartedAt,
		ProcessStartTicks:    w.proc.StartTicks,
		BootID:               w.proc.BootID,
		State:                state,
		Phase:                w.phase,
		Detail:               w.detail,
		ProgressSeq:          w.progressSeq,
		BytesObserved:        w.bytesObserved,
		StartedAtUnixNano:    w.startedAt.UnixNano(),
		LastProgressUnixNano: w.lastProgress.UnixNano(),
	}
	if !completedAt.IsZero() {
		rec.CompletedAtUnixNano = completedAt.UnixNano()
	}
	return w.registry.PutWorkspacePrep(rec)
}

func sanitizePrepPhase(phase string) string {
	phase = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == 0 || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, phase))
	if len(phase) > maxPrepPhaseBytes {
		phase = phase[:maxPrepPhaseBytes]
	}
	return phase
}

func sanitizePrepDetail(detail string) string {
	// Git --progress emits carriage-return-separated status updates; retain the
	// most recent non-empty segment.
	segments := strings.FieldsFunc(detail, func(r rune) bool {
		return r == '\r' || r == '\n' || r == 0
	})
	picked := ""
	for i := len(segments) - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(segments[i]); trimmed != "" {
			picked = trimmed
			break
		}
	}
	if picked == "" {
		return ""
	}
	picked = redactDetailCredentials(picked)
	if len(picked) > maxPrepDetailBytes {
		picked = picked[:maxPrepDetailBytes]
	}
	return picked
}

// redactDetailCredentials strips any userinfo segment from URLs that might
// appear in subprocess progress lines so secrets never enter the sidecar.
func redactDetailCredentials(s string) string {
	const marker = "://"
	var out strings.Builder
	rest := s
	for {
		idx := strings.Index(rest, marker)
		if idx < 0 {
			out.WriteString(rest)
			return out.String()
		}
		out.WriteString(rest[:idx+len(marker)])
		after := rest[idx+len(marker):]
		// Scan to the end of the authority component (first '/', whitespace, or quote).
		end := strings.IndexAny(after, "/ \t'\"")
		authority := after
		tail := ""
		if end >= 0 {
			authority = after[:end]
			tail = after[end:]
		}
		if at := strings.LastIndexByte(authority, '@'); at >= 0 {
			out.WriteString(authority[at+1:])
		} else {
			out.WriteString(authority)
		}
		rest = tail
	}
}
