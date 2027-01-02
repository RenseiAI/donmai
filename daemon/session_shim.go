package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/attachclient"
	"github.com/RenseiAI/donmai/attachwire"
	"github.com/RenseiAI/donmai/internal/statepath"
	"github.com/RenseiAI/donmai/runtime/workarea"
	"github.com/RenseiAI/donmai/sessionshim"
	"github.com/RenseiAI/donmai/shimwire"
)

// SessionShimAdoptionEvidence is the exact local fact handed to a composing
// carrier after controller generation commits and before the daemon advertises
// ready. The correlation fields are deliberately per session: session-shim-v1
// defines no host-wide controller generation.
type SessionShimAdoptionEvidence struct {
	Identity             sessionshim.Identity
	HostID               string
	ControllerID         string
	ShimID               string
	ProcessEpoch         uint64
	ControllerGeneration uint64
	LastForwardedSeq     uint64
	Extensions           shimwire.Extensions
	PreparedCorrelation  []byte
	ObservedAtUnixNano   int64
	ProtocolVersion      uint32
	CarrierCompatible    bool
	// ContinuationSupported is authenticated controller capability evidence
	// available before publication, never permission to inspect or mutate.
	ContinuationSupported  bool
	CarrierIncompatibility SessionShimCarrierIncompatibility
	// SnapshotProxy is the exact just-adopted controller capability. It is
	// callable during OnAdoption, before the controller enters the daemon's
	// published adopted map, so carrier takeover can perform its mandatory fresh
	// resync without a circular lookup. Nil for selected v1.
	SnapshotProxy *SessionShimSnapshotProxy
}

// SessionShimSnapshotProxy exposes only the two fresh authoritative snapshot
// operations. It owns no VT and has no cache/fabrication fallback.
type SessionShimSnapshotProxy struct {
	controller *sessionshim.Controller
	daemon     *Daemon
	identity   sessionshim.Identity
	active     atomic.Bool
	// carrierInstalled releases the consumer gate of the controller under
	// adoption. It is armed when the proxy stages the mandatory Snapshot —
	// the earliest point at which the carrier dial has landed and the staging
	// side is armed — so a durable output batch parked ahead of the Snapshot
	// may persist without meeting "no carrier candidate" while the dial is
	// still in flight. Nil where the consumer gate is not wired.
	carrierInstalled func()
}

// Inspect returns a fresh read-only shim-owned screen and atSeq.
func (p *SessionShimSnapshotProxy) Inspect(ctx context.Context) (shimwire.SnapshotResult, error) {
	if p == nil || p.controller == nil || !p.active.Load() {
		return shimwire.SnapshotResult{}, fmt.Errorf("session shim: %w: authoritative snapshot proxy unavailable", shimwire.ErrVersionMismatch)
	}
	return p.controller.InspectSnapshot(ctx)
}

// Emit asks the shim-owned PTY host to emit exactly one snapshot frame and
// waits until the daemon's ordered durable stream consumer has accepted it.
func (p *SessionShimSnapshotProxy) Emit(ctx context.Context) (shimwire.SnapshotResult, error) {
	if p == nil || p.controller == nil || !p.active.Load() {
		return shimwire.SnapshotResult{}, fmt.Errorf("session shim: %w: authoritative snapshot proxy unavailable", shimwire.ErrVersionMismatch)
	}
	staged := false
	if p.daemon != nil {
		cfg := p.daemon.sessionShimConfig()
		if cfg.RequireAuthoritativeSnapshot && cfg.OnAdoptionPublished != nil {
			if err := p.daemon.beginStagedSessionShimSnapshot(p.identity); err != nil {
				return shimwire.SnapshotResult{}, err
			}
			staged = true
			// The carrier dial has landed and the staging side is armed, so
			// a consumer parked on a durable output batch ahead of this
			// Snapshot may persist: this is the earliest point at which the
			// carrier exists in this daemon. The adoption verdict still
			// travels on the consumer gate.
			if p.carrierInstalled != nil {
				p.carrierInstalled()
			}
		}
	}
	result, err := p.controller.EmitSnapshot(ctx)
	if err != nil || !result.InStream || p.daemon == nil {
		if staged {
			p.daemon.cancelStagedSessionShimSnapshot(p.identity)
		}
		return result, err
	}
	if staged {
		// D14's one staged exception: OnSessionEventDurable stores the paired raw
		// HostFrame and its strict receipt while the ordered event consumer remains
		// blocked on the not-yet-permitted host_ack. The selected-v3 result is
		// correlation-only and carries no duplicate bytes. Waiting for the forwarded
		// cursor here would make local publication depend on activation and deadlock.
		want := result.AtSeq + 1
		if err := p.daemon.waitStagedSessionShimSnapshot(ctx, p.identity, want); err != nil {
			p.daemon.cancelStagedSessionShimSnapshot(p.identity)
			return shimwire.SnapshotResult{}, err
		}
		return result, nil
	}
	// The result is completion/correlation evidence, not a second transmission:
	// the exact frame is delivered once through OnSessionEventDurable. The result
	// is ordered after the emitted frame on shimwire, but takeover is
	// not complete until the daemon's early consumer has durably crossed that
	// frame. This also drains arbitrarily large replay before OnAdoption returns.
	want := result.AtSeq + 1
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for p.daemon.SessionShimForwardedSeq(p.identity.OrgID, p.identity.SessionID) < want {
		select {
		case <-ctx.Done():
			return shimwire.SnapshotResult{}, fmt.Errorf("session shim: wait for emitted snapshot durability: %w", ctx.Err())
		case <-ticker.C:
		}
	}
	return result, nil
}

func (p *SessionShimSnapshotProxy) deactivate() {
	if p != nil {
		p.active.Store(false)
	}
}

// SessionShimCarrierIncompatibility is typed capability evidence for a shim
// that remains adopted/capacity-charged but cannot back the composing carrier.
type SessionShimCarrierIncompatibility string

// ErrSessionShimCarrierConfig reports an activation configuration that cannot
// durably consume the authoritative emitted frame.
var ErrSessionShimCarrierConfig = errors.New("session shim: authoritative snapshot carrier configuration incomplete")

const (
	// SessionShimCarrierCompatible means selected local wire satisfies the
	// composing carrier's declared requirements.
	SessionShimCarrierCompatible SessionShimCarrierIncompatibility = ""
	// SessionShimCarrierAuthoritativeSnapshotV2Required reports selected v1's
	// typed external-carrier refusal while retaining local controller ownership.
	SessionShimCarrierAuthoritativeSnapshotV2Required SessionShimCarrierIncompatibility = "authoritative_snapshot_unsupported"
	// SessionShimCarrierDurableHostFrameV3Required reports selected v2's typed
	// external-carrier refusal while retaining ownership and snapshot authority.
	SessionShimCarrierDurableHostFrameV3Required SessionShimCarrierIncompatibility = "durable_host_frame_unsupported"
)

// SessionShimAdoptionPreparation is the post-Hello, pre-Welcome fact supplied
// to a composing carrier reservation. HostID is already resolved for the
// identity's organization; shim/process/generation values come only from the
// authenticated live Hello.
type SessionShimAdoptionPreparation struct {
	Identity                    sessionshim.Identity
	HostID                      string
	ControllerID                string
	ShimID                      string
	ProcessEpoch                uint64
	CurrentControllerGeneration shimwire.Generation
	LocalResumeFrom             uint64
	LastHostSeq                 uint64
	// LastForwardedSeq is a deprecated alias for LocalResumeFrom-1. It is not
	// external carrier proof authority.
	LastForwardedSeq uint64
	SelectedVersion  uint32

	// Cause names WHY this preparation is being asked for, and Attempt counts
	// it within one adoption of one lineage (1 for the first).
	//
	// They are not diagnostics. A composing authority that mints a reservation
	// owns disposing of the one it is superseding, and it cannot do that if
	// every ask looks like a first ask. A cause of
	// SessionShimPrepareCauseCarrierCursorDrift is this daemon stating that an
	// earlier reservation for this lineage is admitted, pre-active, and now
	// stale — the authority is expected to abandon it before reserving above
	// the carrier-epoch floor, or to answer a typed conflict.
	//
	// An Attempt above 1 under SessionShimPrepareCauseInitial is the other
	// re-ask this daemon makes: the PREVIOUS ask was never answered (see
	// ErrSessionShimAdoptionPrepareUnavailable), so whether it minted anything
	// is unknown to this side. The lineage is still being adopted for the first
	// time — that is why the cause stays "initial".
	//
	// Correctness does NOT rest on an authority reading this number, and it is
	// deliberately not stated as an obligation on one. A re-ask carries the same
	// organization, session, shim, process epoch, controller AND controller
	// generation as the ask before it — the generation because no Welcome is
	// written when a preparation fails, so nothing the shim committed moved. An
	// authority that keys a reservation on that content therefore resolves a
	// re-ask as the SAME preparation and replays the reservation it already
	// holds, rather than minting a second one. The number is here so an
	// authority that wants to tell a re-ask from a first ask can, and so its
	// logs can say which; one that ignores it is still correct.
	Cause   SessionShimAdoptionPrepareCause
	Attempt int
}

// SessionShimAdoptionPrepareCause is the closed set of reasons a preparation is
// requested.
type SessionShimAdoptionPrepareCause string

const (
	// SessionShimPrepareCauseInitial is the first ask for one adoption. Nothing
	// is outstanding for the lineage.
	SessionShimPrepareCauseInitial SessionShimAdoptionPrepareCause = "initial"
	// SessionShimPrepareCauseCarrierCursorDrift is a re-ask after the durable
	// adoption refused the previous proof as drifted. The previous reservation
	// is admitted and pre-active; this ask supersedes it.
	SessionShimPrepareCauseCarrierCursorDrift SessionShimAdoptionPrepareCause = "carrier_cursor_drift"
)

// ErrSessionShimAdoptionPrepareConflict is how a composing authority says its
// answer is a REFUSAL, not a failure: the ask conflicts with state it already
// holds for this lineage (a reservation it will not supersede, an episode whose
// bytes changed under the same idempotency key). Re-asking cannot change it, so
// the daemon spends none of its remaining budget on it and quarantines with the
// conflict as the detail. Composing callers wrap their typed conflict with %w.
var ErrSessionShimAdoptionPrepareConflict = errors.New("session shim: adoption preparation conflicted")

// SessionShimAdoptionPreparationState is the closed result posture returned by
// the additive proof-v2 composing prepare seam.
type SessionShimAdoptionPreparationState string

const (
	// SessionShimPreparationFreshCandidate follows the full proof-v2 reservation,
	// receipt, mandatory-Snapshot, adoption, and activation pipeline.
	SessionShimPreparationFreshCandidate SessionShimAdoptionPreparationState = "fresh_candidate"
	// SessionShimPreparationAdoptedCandidateRecovery rehydrates the exact
	// already-consumed candidate with its original bearer and retained receipt.
	SessionShimPreparationAdoptedCandidateRecovery SessionShimAdoptionPreparationState = "adopted_candidate_recovery"
)

// SessionShimRecoveryCorrelation is opaque authority returned by a composing
// resolver. Its bytes are private, non-JSON, defensively copied, and redacted
// under every fmt verb.
type SessionShimRecoveryCorrelation struct {
	value []byte
}

// NewSessionShimRecoveryCorrelation freezes exact non-empty opaque bytes.
func NewSessionShimRecoveryCorrelation(value []byte) (SessionShimRecoveryCorrelation, error) {
	if len(value) == 0 {
		return SessionShimRecoveryCorrelation{}, errors.New("session shim: adopted-candidate recovery correlation is empty")
	}
	return SessionShimRecoveryCorrelation{value: append([]byte(nil), value...)}, nil
}

// Bytes returns a defensive copy for the composing callback that owns the
// correlation's protocol. Donmai never parses these bytes.
func (c SessionShimRecoveryCorrelation) Bytes() []byte { return append([]byte(nil), c.value...) }

// IsZero reports whether no recovery correlation is present.
func (c SessionShimRecoveryCorrelation) IsZero() bool { return len(c.value) == 0 }

// Format prevents opaque authority bytes from reaching logs or errors.
func (SessionShimRecoveryCorrelation) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "<redacted-session-shim-recovery-correlation>")
}

// SessionShimAdoptedCandidateRecovery contains only the immutable result
// server-resolved after proof/receipt adoption consume. Credential and
// correlation are opaque/non-JSON; the remaining fields are non-secret exact
// comparison evidence.
type SessionShimAdoptedCandidateRecovery struct {
	Credential          attachclient.V2RetainedCredential `json:"-"`
	RecoveryCorrelation SessionShimRecoveryCorrelation    `json:"-"`
	CarrierEpoch        uint64                            `json:"carrierEpoch"`
	PreStageAckSeq      uint64                            `json:"preStageAckSeq"`
	StagedHighWater     uint64                            `json:"stagedHighWater"`
	ResumeFrom          uint64                            `json:"resumeFrom"`
	CredentialExpiresAt time.Time                         `json:"credentialExpiresAt"`
	ResumeDisposition   attachclient.V2ResumeDisposition  `json:"-"`
}

// Format keeps original credential, recovery correlation, and retained raw
// Snapshot bytes out of logs while preserving bounded non-secret comparison
// evidence useful for diagnostics.
func (r SessionShimAdoptedCandidateRecovery) Format(state fmt.State, _ rune) {
	_, _ = fmt.Fprintf(state,
		"{carrierEpoch:%d preStageAckSeq:%d stagedHighWater:%d resumeFrom:%d credentialExpiresAt:%s authority:%s <redacted-recovery-authority>}",
		r.CarrierEpoch, r.PreStageAckSeq, r.StagedHighWater, r.ResumeFrom,
		r.CredentialExpiresAt.UTC().Format(time.RFC3339), r.ResumeDisposition.Authority)
}

// SessionShimAdoptionPreparationResult is the additive typed prepare result.
// Existing PrepareAdoption callers keep returning sessionshim.PreparedAdoption;
// PrepareAdoptionV2 returns this shape and the two callbacks are mutually
// exclusive.
type SessionShimAdoptionPreparationResult struct {
	State                    SessionShimAdoptionPreparationState  `json:"state"`
	PreparedAdoption         sessionshim.PreparedAdoption         `json:"-"`
	AdoptedCandidateRecovery *SessionShimAdoptedCandidateRecovery `json:"-"`
}

// SessionShimAbandonedPreparation identifies one answered preparation the daemon
// gave up before the session's durable adoption committed.
type SessionShimAbandonedPreparation struct {
	Identity     sessionshim.Identity
	ShimID       string
	ProcessEpoch uint64
	// CarrierEpoch is the carrier epoch the preparation resolved, or zero when it
	// named none.
	CarrierEpoch uint64
	// State is the preparation's own state. For adopted_candidate_recovery only
	// this recovery attempt was abandoned: the epoch belongs to the original
	// candidate, which stays recoverable.
	State SessionShimAdoptionPreparationState
	// AdoptionAttempted reports that OnAdoption ran for this preparation and
	// returned an error. Only the embedder knows whether that call committed
	// anything; a candidate it did commit must be recovered, not disposed of.
	AdoptionAttempted bool
}

// SessionShimAdoptionEvidenceV2 pairs the unchanged V1 adoption evidence with
// the exact additive proof-v2 preparation outcome for one synchronous callback.
// The recovery credential is not retained in the daemon's adopted-session map.
type SessionShimAdoptionEvidenceV2 struct {
	Evidence          SessionShimAdoptionEvidence
	PreparationResult SessionShimAdoptionPreparationResult
}

// Format prevents PreparedAdoption correlation and retained recovery authority
// from becoming loggable through a detailed struct format.
func (r SessionShimAdoptionPreparationResult) Format(state fmt.State, _ rune) {
	_, _ = fmt.Fprintf(state, "{state:%s <redacted-preparation-authority>}", r.State)
}

// SessionShimAdoptionReceipt is opaque durable correlation state returned by a
// composing carrier. Donmai never parses or rewrites it. The exact bytes are
// retained in memory and handed back with terminal evidence so a downstream
// implementation can carry its own fence and adoption revisions without
// importing that control-plane schema into OSS.
type SessionShimAdoptionReceipt struct {
	DurableCorrelation []byte
}

// SessionShimAdoptionOutcome pairs one committed local adoption with the exact
// durable per-session receipt returned by the composing callback.
type SessionShimAdoptionOutcome struct {
	Evidence SessionShimAdoptionEvidence
	Receipt  SessionShimAdoptionReceipt
}

// SessionShimClearedDisposition is the closed set of dispositions a cleared
// quarantine entry may carry. There is exactly one: a lineage can be reported
// abandoned, never dead — absence of evidence proves unobservability, not
// death, the same rule the absent attestation encodes.
type SessionShimClearedDisposition string

// SessionShimDispositionAbandoned is the only admissible cleared disposition.
// The control plane converts the lineage's recovery obligation from active to
// abandoned — it never resolves it, because no terminal evidence exists.
const SessionShimDispositionAbandoned SessionShimClearedDisposition = "abandoned"

// SessionShimClearedReason is a closed token naming why a lineage was cleared
// without terminal evidence. Free-form text is deliberately not admissible:
// the receiver refuses a reason it does not recognize.
type SessionShimClearedReason string

// SessionShimClearedReasonAcceptanceClearWithoutTerminalEvidence is the reason
// the token-gated acceptance quarantine-clear sends: the fixture proved its
// helper's process and record are gone, but no tombstone exists and none may
// be manufactured.
const SessionShimClearedReasonAcceptanceClearWithoutTerminalEvidence SessionShimClearedReason = "acceptance_clear_without_terminal_evidence"

// Known reports whether r is an assigned cleared-reason token.
func (r SessionShimClearedReason) Known() bool {
	return r == SessionShimClearedReasonAcceptanceClearWithoutTerminalEvidence
}

// SessionShimClearedQuarantine reports one currently-quarantined, unterminated
// lineage this daemon is explicitly abandoning rather than silently omitting.
//
// It exists because a complete adoption batch that simply OMITS a lineage the
// composer still holds is refused — genuine omission stays refused — while a
// quarantine cleared without terminal evidence has nothing to report through
// the tombstoned section either. This entry is the third disposition: it
// carries the exact lifecycle identity of the quarantined entry it clears
// (identity fields only — never live-only projection facts such as age or
// capacity charge) plus the explicit disposition and closed reason. The
// receiver converts the lineage's recovery obligation active → abandoned,
// removes it from the completeness set and the host quarantine projection, and
// advances the revision; the batch receipt must echo each entry exactly before
// this daemon forgets the lineage locally.
type SessionShimClearedQuarantine struct {
	OrgID     string `json:"orgId"`
	SessionID string `json:"sessionId"`

	ShimID       string `json:"shimId,omitempty"`
	ProcessEpoch uint64 `json:"processEpoch,omitempty"`
	// ControllerGeneration mirrors the quarantined entry's committed or last
	// authenticated generation. Zero is the explicit conservative "unknown",
	// exactly as on the quarantined projection entry it clears.
	ControllerGeneration uint64 `json:"controllerGeneration"`

	Disposition SessionShimClearedDisposition `json:"disposition"`
	Reason      SessionShimClearedReason      `json:"reason"`
}

// Identity returns the cleared lineage's lifecycle identity.
func (c SessionShimClearedQuarantine) Identity() sessionshim.Identity {
	return sessionshim.Identity{OrgID: c.OrgID, SessionID: c.SessionID}
}

// Validate refuses a cleared entry that does not name an exact shim
// incarnation or that carries anything but the closed disposition/reason
// vocabulary. The incarnation requirement is the same rule the absent
// attestation enforces: clearing "some shim for this session" could abandon a
// live lineage the daemon still owes.
func (c SessionShimClearedQuarantine) Validate() error {
	if err := c.Identity().Validate(); err != nil {
		return err
	}
	if c.ShimID == "" || c.ProcessEpoch == 0 {
		return errors.New("session shim: cleared quarantine requires the exact shim incarnation")
	}
	if c.Disposition != SessionShimDispositionAbandoned {
		return fmt.Errorf("session shim: cleared quarantine disposition %q is not admissible", c.Disposition)
	}
	if !c.Reason.Known() {
		return fmt.Errorf("session shim: cleared quarantine reason %q is not a known token", c.Reason)
	}
	return nil
}

// sortSessionShimClearedQuarantines orders cleared entries by the same full
// tuple SortQuarantined uses, so the section is deterministic across publishes
// and the receiver's byte-exact echo has one canonical order to echo.
func sortSessionShimClearedQuarantines(in []SessionShimClearedQuarantine) {
	sort.Slice(in, func(i, j int) bool {
		if in[i].OrgID != in[j].OrgID {
			return in[i].OrgID < in[j].OrgID
		}
		if in[i].SessionID != in[j].SessionID {
			return in[i].SessionID < in[j].SessionID
		}
		if in[i].ShimID != in[j].ShimID {
			return in[i].ShimID < in[j].ShimID
		}
		if in[i].ProcessEpoch != in[j].ProcessEpoch {
			return in[i].ProcessEpoch < in[j].ProcessEpoch
		}
		return in[i].ControllerGeneration < in[j].ControllerGeneration
	})
}

// SessionShimAdoptionBatch is one complete per-organization startup
// publication. ExpectedRevision is opaque compare-and-swap state resolved just
// before publication; all outcome slices are complete and deterministic.
type SessionShimAdoptionBatch struct {
	OrgID            string
	HostID           string
	ExpectedRevision []byte
	// BatchDigest is a stable fingerprint of everything below — the batch's
	// idempotency key, resolved at the single commit choke point after the
	// sections are ordered. A composing plane sends it with the commit and
	// echoes it back on SessionShimAdoptionRevisionAdvanced, which is what lets
	// this daemon recognise an already-committed batch as its own after its copy
	// of the answer was lost.
	//
	// Encoding: SHA-256 over RFC 8785 canonical JSON of the
	// session-shim-adoption-batch-v1 document, rendered as exactly 64 lowercase
	// hexadecimal characters. The document omits its own digest member, and the
	// expected revision never enters it either.
	BatchDigest string
	Adopted     []SessionShimAdoptionOutcome
	Quarantined []sessionshim.QuarantinedSession
	Tombstoned  []SessionShimTerminalEvidence
	// Cleared enumerates currently-quarantined unterminated lineages this batch
	// explicitly abandons. Each entry must name a lineage the receiver still
	// holds quarantined; the commit removes it from the completeness set and the
	// host quarantine projection. A batch that OMITS a held lineage without a
	// cleared entry remains refused.
	Cleared []SessionShimClearedQuarantine
}

// SessionShimAdoptionBatchReceipt is the durable host-level revision retained
// after a complete batch publication.
type SessionShimAdoptionBatchReceipt struct {
	DurableCorrelation []byte
	// AdoptionRevision is the non-secret current scope revision returned after
	// the complete batch commit. Hosted attested recovery requires it; legacy
	// composing callbacks may leave it empty for source compatibility.
	AdoptionRevision string
	// Cleared echoes the batch's cleared entries exactly — same entries, same
	// order, byte-identical fields. The daemon refuses a receipt whose echo
	// disagrees and keeps projecting the lineage quarantined; it forgets a
	// cleared lineage only after this confirmed commit.
	Cleared []SessionShimClearedQuarantine
}

// SessionShimScopeCredentialReceipt is the bounded non-secret authority fact
// Donmai retains for one served scope during auth-only recovery. Bearers remain
// owned by the composing credential hook and never enter this type.
type SessionShimScopeCredentialReceipt struct {
	Scope            string
	WorkerHostID     string
	AdoptionRevision string
}

// SessionShimCarrierActivation identifies one exact v2 candidate that must be
// active after local adoption publication. CarrierEpoch is comparison evidence,
// never lifecycle identity or authority by itself.
type SessionShimCarrierActivation struct {
	OrgID        string
	SessionID    string
	CarrierEpoch uint64
}

// SessionShimCarrierActivationReceipt is the exact carrier_active evidence
// returned by the post-publication hook. AckSeq must exactly resolve the staged
// mandatory Snapshot for this correlation before Donmai advances shim heartbeat.
type SessionShimCarrierActivationReceipt struct {
	Activation SessionShimCarrierActivation
	AckSeq     uint64
}

// SessionShimControlRef is the exact authenticated local authority captured
// from one adoption. It contains no credential or terminal data. Every field
// must still match the daemon's current adopted controller before a composed
// carrier callback may mutate the shim.
type SessionShimControlRef struct {
	Identity             sessionshim.Identity
	ShimID               string
	ProcessEpoch         uint64
	ControllerGeneration uint64
}

// SessionShimPublishedBatchReceipt is the non-secret activation view of one
// retained scope batch. The callback never receives opaque durable selectors.
type SessionShimPublishedBatchReceipt struct {
	Scope            string
	AdoptionRevision string
}

// SessionShimAdoptionPublication is the immutable non-secret input to the
// post-publication activation hook.
type SessionShimAdoptionPublication struct {
	ControllerID string
	Batches      []SessionShimPublishedBatchReceipt
	Carriers     []SessionShimCarrierActivation
}

// SessionShimAbsentAttestation reports a lineage this daemon PROVED it can no
// longer observe, without ever having watched it terminate.
//
// It exists because there are two facts a daemon can hold about a shim that is
// gone, and only one of them is a tombstone. A shim that exits cleanly writes
// its own terminal record: exit code, last sequence, and positive proof that
// it reaped its harness process group. A shim that is SIGKILLed, or whose
// registry record is removed underneath it, writes nothing — and the lineage
// it leaves behind is unreportable. It cannot be tombstoned, because no
// tombstone exists and manufacturing one would forge the reap proof a claim
// release depends on; and it cannot simply be dropped, because a complete
// adoption batch that omits a lineage the composer still holds is refused.
//
// So this says only what was actually checked, and the receiver must treat it
// as strictly weaker than a tombstone: enough to stop carrying a lineage that
// can no longer be observed, never enough to conclude the harness died. The
// shim vanishing says nothing about the process group it was supervising.
type SessionShimAbsentAttestation struct {
	// ProcessIdentityAbsent is true when the recorded (pid, start time) pair is
	// proven not to be running. The start time is what makes this a proof
	// rather than a guess: a bare pid can be reused by an unrelated process.
	ProcessIdentityAbsent bool
	// RegistryRecordAbsent is true when the shim's registry record is gone.
	//
	// Both facts are required together, and they are separate fields rather
	// than one boolean because either alone means something different: a dead
	// process with a live record is still adoptable, and a missing record with
	// a live process is a shim no daemon may forget about.
	RegistryRecordAbsent bool
	ObservedAtUnixNano   int64
}

// Complete reports whether this attestation proves both of its facts. A
// partial attestation is not weaker evidence, it is no evidence.
func (a SessionShimAbsentAttestation) Complete() bool {
	return a.ProcessIdentityAbsent && a.RegistryRecordAbsent && a.ObservedAtUnixNano > 0
}

// SessionShimTerminalEvidence is emitted after a tombstone positively proves
// process-group reap, or — carrying Absent instead — after this daemon proved
// a lineage is no longer observable. It carries every local correlation plus
// the exact opaque adoption receipt returned above. When a daemon discovers a
// tombstone after an unplanned gap, Adoption is nil: the callback receives the
// positive tombstone as such and must not manufacture a live-adoption fact the
// daemon never observed.
type SessionShimTerminalEvidence struct {
	Identity     sessionshim.Identity
	HostID       string
	ShimID       string
	ProcessEpoch uint64
	// Absent, when set, replaces Tombstone: this evidence proves the lineage is
	// unobservable, not that it ended. The two are mutually exclusive, and a
	// receiver that treats an attestation as a reap proof reintroduces exactly
	// the double execution the restart fence exists to prevent.
	Absent *SessionShimAbsentAttestation
	// Adoption is present when this daemon observed the live controller
	// generation that preceded the terminal fact. It is nil for an orphan
	// tombstone discovered after restart; D9 permits that authenticated positive
	// proof without fabricating a live-adoption receipt.
	Adoption                   *SessionShimAdoptionEvidence
	DurableAdoptionCorrelation []byte
	Tombstone                  sessionshim.Tombstone
	// EndReason is a sentence for the person whose session this was. It is set
	// when this host ended the session because it was held, and nothing could
	// reconnect it in time, or because it was stopped while held. Show it with
	// the ended session: nobody was connected to it at that moment.
	EndReason string
}

// SessionShimConfig configures per-session shim ownership and daemon adoption
// (ADR-2026-08-17). EnableAdoption defaults to false, preserving the accepted
// migration law and standalone behavior.
type SessionShimConfig struct {
	// EnableAdoption turns on the startup adoption pass (§D11 step 3).
	EnableAdoption bool

	// EnableOwnership makes this daemon LAUNCH new interactive sessions under
	// per-session shim ownership (§D11 step 2). It is separate from
	// EnableAdoption on purpose, and the separation is the migration order
	// itself: a fleet turns adoption on first so a daemon can take over shims it
	// finds, and only then starts creating them. Reversing that would produce
	// shims no daemon in the fleet knows how to adopt.
	EnableOwnership bool

	// EnableHeadlessOwnership makes this daemon LAUNCH new non-interactive
	// (headless, dispatched) seats under per-session shim ownership when
	// EnableOwnership is also on and the host meets the kill-scope requirement
	// (a reachable transient systemd scope on Linux, or launchd on macOS). Off
	// by default; the zero value preserves direct-owned headless seats
	// byte-for-byte.
	//
	// Rollout guard: this switch MUST stay off on any host whose control plane
	// has not yet deployed the consumer side:
	//   - terminal-status idempotency;
	//   - lease and terminal acceptance from a replacement registration;
	//   - fence consumption over headless rows.
	EnableHeadlessOwnership bool

	// ControllerID optionally overrides the opaque process-scoped controller
	// correlation. Empty generates one high-entropy id once in daemon.New.
	ControllerID string

	// RequireCredentialAttestation enables the D12 hosted-recovery contract.
	// The daemon constructs one immutable attestation from its resolved
	// controller id, shimwire protocol range, and AttestationCapabilities. The
	// zero value keeps registration, refresh, cache, heartbeat, and startup order
	// byte-compatible with pre-D12 embedders.
	RequireCredentialAttestation bool

	// AttestationCapabilities is the caller-declared, non-secret capability set.
	// It is sorted and frozen once in New; duplicates and empty names are refused.
	// Hosted activation requires the exact closed set returned by
	// RequiredSessionShimHostCapabilities.
	AttestationCapabilities []string

	// GetCarrierProofV2Readiness returns current, independently persisted proof-
	// v2 readiness. Donmai calls it before initial registration, every refresh
	// installation, and every hosted heartbeat projection. The carrier-owned
	// durable acknowledgement and all four composing support facts must each be
	// explicitly true; one is never inferred from the others.
	//
	// It is resolved on one cadence per host and the answer is cached for every
	// other consumer, so this is not called once per session, per poll tick or
	// per admission. It is called with no daemon lock held, and it must return
	// promptly and must not re-enter the daemon.
	//
	// An error from it is an UNKNOWN readiness, not a refusal: it never
	// withdraws a readiness this host had already established. An answer whose
	// five facts are not all true is a definite not-ready and does withdraw.
	GetCarrierProofV2Readiness func() (SessionShimCarrierProofV2Readiness, error)

	// ReadinessStaleAfter bounds how long readiness may stay unknown before the
	// daemon stops giving the resolver the benefit of the doubt and withdraws
	// with reason "stale". Zero selects DefaultSessionShimReadinessStaleAfter.
	ReadinessStaleAfter time.Duration

	// AcquireRecoveryScopes performs auth-only acquisition for served scopes in
	// addition to the primary registration scope. It retains all credentials and
	// returns only deterministic non-secret scope/host/revision receipts. Its
	// result must exactly cover AdoptionBatchOrgIDs excluding the primary scope.
	//
	// primary is the primary scope's receipt exactly as the founding round trip
	// resolved it — the registration on the inline path, the declaring refresh
	// on a deferred composition install: Scope is OrgID, WorkerHostID the stable
	// host authority, AdoptionRevision the revision the control plane answered
	// with. It is non-secret, and the embedder must RETAIN it for its own
	// host-authority lookups rather than re-derive it: the only other way to
	// learn the host id is to present the attestation again, and a presentation
	// outside the credential refresher's lock races the lanes the refresher
	// keeps on one identity — the control plane sees the posture flip-flop,
	// answers an attestation conflict, and revokes the losing credential. The
	// hook is called AFTER the primary receipt is retained here and BEFORE any
	// readiness resolver that needs the host id runs, so the embedder can
	// record it first.
	AcquireRecoveryScopes func(ctx context.Context, attestation SessionShimHostAttestation, primary SessionShimScopeCredentialReceipt) ([]SessionShimScopeCredentialReceipt, error)

	// RequireAuthoritativeSnapshot declares that the composing external attach
	// carrier needs fresh inspect/emit proxying and the selected-v3 raw HostFrame
	// rail. It also requires the exact hosted credential attestation. Selected v1
	// and v2 are still adopted and capacity-charged, but their carrier callbacks
	// are not activated.
	RequireAuthoritativeSnapshot bool

	// EventBacklogBudget overrides the per-session controller event backlog
	// budget, in payload bytes. Zero uses sessionshim.EventBacklogBudget, which
	// equals the shim's own output ring budget. A host running many sessions at
	// once may want a smaller per-session budget; setting it BELOW what the
	// shim's ring holds makes the daemon the first component to give up on a
	// burst again.
	EventBacklogBudget int

	// EventBacklogStallDeadline overrides how long a session's carrier may go
	// without taking a whole backlog budget's worth of bytes before the
	// controller fails closed and the session is released to quarantine. Zero
	// uses the sessionshim default. Values below the package floor (which sits
	// above the durable-heartbeat receipt wait bound) are raised to it rather
	// than honoured: a deadline under that bound severs carriers through the
	// very knob meant to tune the back-pressure.
	EventBacklogStallDeadline time.Duration

	// EventBacklogDropBound overrides how long a stalled carrier is HELD after
	// the stall deadline has been crossed, before it is finally dropped and the
	// session released to quarantine with its harness retained. Zero uses the
	// sessionshim default; a value under the resolved stall deadline is clamped
	// up rather than honoured, because a drop bound below the deadline deletes
	// the hold instead of tuning it.
	//
	// Crossing the stall deadline is NOT a drop: it publishes the carrier as
	// degraded and keeps stalling, which is what makes a slow durable path cost
	// throughput instead of costing seats.
	EventBacklogDropBound time.Duration

	// OrgID is the organization half of the lifecycle identity (§D2). A
	// standalone OSS daemon has no organization boundary, so it defaults to
	// "local" — a real value rather than an empty one, because the identity is
	// hashed into a filename and an empty half would make every session on the
	// host key off its session id alone with no room to ever add a second tenant.
	OrgID string

	// HostID is the durable host authority named by restart fences. It is NOT
	// the controller id or worker-registration id. Empty means no stable host
	// identity is exposed; it never falls back to another correlation.
	HostID string

	// HostIDForOrg resolves the durable host authority inside one organization.
	// A multi-organization hosted composition uses this because worker-host row
	// ids may be tenant-scoped. It supersedes HostID for non-empty org ids. Error
	// fails adoption/fencing closed; no worker/controller id is substituted.
	HostIDForOrg func(context.Context, string) (string, error)

	// LaunchTimeout bounds how long a launch waits for the new shim to publish
	// its discovery record and complete a handshake. Zero uses
	// defaultShimLaunchTimeout.
	LaunchTimeout time.Duration

	// WorkspacePrepStallTimeout bounds how long a launching worker may stay in
	// workspace preparation (clone, fetch, worktree add, setup) with zero new
	// observed progress before the daemon abandons and reaps it. Zero defaults
	// to 2 × liveDiscoveryTimeout() (4m at the shipped 30s LaunchTimeout).
	WorkspacePrepStallTimeout time.Duration

	// WorkspacePrepMaxTimeout bounds the total duration of workspace
	// preparation even while progress keeps arriving, preventing an unbounded
	// trickle from holding a capacity slot indefinitely. Zero defaults to 30m
	// (or WorkspacePrepStallTimeout when larger).
	WorkspacePrepMaxTimeout time.Duration

	// RegistryDir is where discovery records, sockets, and tombstones live.
	// Empty resolves through the injected state-directory seam, so no
	// install-specific path is compiled in.
	RegistryDir string

	// Orphan bounds the shim-owned controller-loss rule (§D8). A zero policy
	// uses sessionshim.DefaultOrphanPolicy.
	//
	// ExternalReleaseThreshold is how a composing deployment declares the
	// smallest interval after which something OUTSIDE this host would consider a
	// session abandoned. Setting it makes the §D8 inequality checkable; leaving
	// it zero means "nothing external can release a claim", which is true of a
	// standalone daemon.
	Orphan sessionshim.OrphanPolicy

	// StartupRelayDrainWindow is how long the STARTUP composition pass will keep
	// re-dialling one carrier outage — a relay draining for a planned restart,
	// or one that cannot be reached at all — before it treats a lineage's
	// refusal as terminal. Zero uses a default derived from the planned-restart
	// contract's own worst case; see sessionShimStartupRelayDrainWindow.
	//
	// It is its own field, and not a reading of Readoption, because it answers
	// its own question. Readoption bounds patience about a live carrier fault on
	// a host that is already up and already advertising capacity. This bounds
	// how long boot may block before the host can advertise any capacity at all,
	// and the thing it is waiting out is a property of the RELAY, not of this
	// daemon's re-adoption appetite. Erring long is the cheap direction: the
	// pass withholds readiness rather than withdrawing it, while a lineage this
	// pass gives up on is quarantined with no recovery path anywhere.
	//
	// It is bounded above by sessionShimStartupRelayDrainCap however it is set.
	StartupRelayDrainWindow time.Duration

	// Readoption bounds the re-adoption this daemon attempts when an adopted
	// shim's controller stream ends without a terminal observation while the
	// shim's discovery record is still live (§D10: the shim and its harness are
	// alive; only the controller connection is gone). A zero policy uses
	// DefaultSessionShimReadoptionPolicy; Disabled keeps the pre-existing
	// disposition — quarantine `socket_unreachable` at once, no re-dial.
	Readoption SessionShimReadoptionPolicy

	// LineageLive answers whether the COMPOSING layer still holds this lineage.
	// It is the second half of ReadoptionLineageLive's bound: the daemon checks
	// the shim's own discovery record itself, and asks this whether the
	// composition that owns the session still wants it. Nil means "yes" — a
	// standalone daemon has nothing above it to ask — so leaving it unset
	// leaves the discovery record as the only observation, which is correct and
	// is the OSS default. An embedder implementing this predicate answers the
	// composing-layer half only; the shim half — running or orphaned — is the
	// shared shimwire.Phase.HarnessLive predicate, the same one the daemon's
	// own rebind gate consults. A predicate that re-lists phases itself risks
	// drifting into a running-only copy that abandons orphaned shims still
	// holding a live harness.
	//
	// CALL RATE: once per re-adoption attempt, and once per PACED keepalive
	// tick during a lineage-live window — so at most once per attempt plus once
	// per resolved keepalive interval (a third of the orphan deadline by
	// default), whichever is more frequent. It is deliberately NOT consulted on
	// the fast probes the keepalive makes before its first honoured exchange.
	// Once a window has been continued under ReadoptionHeldPastWindow (or was
	// re-entered under it), the conjunction that gates the continuation asks it
	// again: up to three calls per attempt (window end, the per-attempt
	// continuation check, and the attempt's own gate) plus one per paced tick.
	// It runs off the daemon's lock, under its own bounded context.
	LineageLive func(context.Context, sessionshim.Identity) bool

	// RetryInstallFailure is asked before InstallSessionShimComposition tries
	// again within one call. False returns the error at once, for a caller that
	// installs another configuration instead. Nil retries. It is not asked about
	// a typed refusal, which is never retried within the call.
	RetryInstallFailure func(error) bool

	// ReadoptionHeldPastWindow answers whether the COMPOSING layer holds this
	// lineage on terms the lineage-live window does not bound. It is the opt-in
	// for a session that only its owner, or a duration quota, may end — an
	// interactive session is the shape it exists for — and a true answer is the
	// composing layer's statement of two facts at once: no stop has been
	// requested and no session duration quota is spent, AND nothing outside
	// this host will release the lineage's claim while the answer stays true.
	// The second is what keeps §D8's inequality honest once the keepalive runs
	// past the window: the external release threshold no longer bounds a
	// lineage this predicate holds, so the predicate is the bound.
	//
	// While it answers true the window CONTINUES instead of exhausting: when it
	// ends with the shim still observable, the daemon starts another window
	// with the keepalive still armed and the backoff still capped, and a
	// controller lost again inside the previous window is re-adopted (after
	// one backoff) instead of quarantined. In fixed-attempt mode the same true
	// answer holds the lineage past its spent attempt budget instead: the daemon
	// keeps the orphan keepalive running and retries with capped backoff
	// indefinitely until the carrier returns or positive evidence ends the
	// hold (a decisive released answer, an expired credential, a released
	// lineage, an explicit stop or shutdown). Nothing else changes. Every attempt
	// still runs the full prepare-and-adopt pipeline, so no carrier is ever
	// granted without a fresh preparation, and the lineage is never more than
	// adopted at its retained revision. The moment the predicate answers false
	// — or LineageLive does, or the shim stops being observable — the window
	// ends the ordinary way: OnReadoptionWindowExhausted, then the
	// unconditional withdrawal (ADR-2026-09-03-readoption-exhaustion-withdraws,
	// amendment 2026-10-21). A fixed-attempt hold ends the same way the bounded
	// budget would, under the spent-budget detail, except through the
	// decisive-release and credential-expiry sentinels, which withdraw at once.
	//
	// It must answer FALSE on any error, timeout, or uncertainty, and must not
	// block past its context or panic (a panic is recovered and read as false).
	// It must also answer false for any lineage whose session class has an
	// external release bound — a dispatched, non-interactive run is the usual
	// one — so an embedder never wires it session-class-blind.
	//
	// Nil keeps the bounded behaviour, which is the OSS default. It is consulted
	// only together with LineageLive (configuration is refused without it), at
	// every window end, on every attempt and every paced keepalive tick once a
	// window has been continued, on a re-entry inside the previous window, and
	// past a spent fixed-attempt budget. It runs off the daemon's lock, under
	// its own bounded context.
	ReadoptionHeldPastWindow func(context.Context, sessionshim.Identity) bool

	// OnReadoptionWindowExhausted runs exactly once when a ReadoptionLineageLive
	// window ends with the shim STILL observable — the case the dead-shim path
	// cannot produce. It runs BEFORE the lineage is withdrawn, off the daemon's
	// lock, so a composition can record the distinction — or start its own
	// repair — while the lineage is still adopted.
	OnReadoptionWindowExhausted func(context.Context, sessionshim.Identity)

	// OnSessionShimCarrierBindLost runs when this daemon learns a lineage's
	// carrier binding is gone: the controller stream ended for a carrier fault
	// and re-adoption is about to begin. It exists so an embedder is TOLD
	// rather than left polling SessionShimDiagnostics for a transition the
	// daemon already knows the instant it happens. It runs off the daemon's
	// lock and its error, if any, is the embedder's to handle — the daemon's
	// own disposition does not depend on it.
	OnSessionShimCarrierBindLost func(context.Context, sessionshim.Identity)

	// OnSessionShimRebind runs after RebindAdoptedSessionShim has re-adopted a
	// lineage daemon-side, so a composition can re-establish whatever it binds
	// alongside the adoption. It is OPTIONAL: with it nil, a rebind is still a
	// real daemon-side re-adoption and still reports SessionShimRebound. It
	// runs off the daemon's lock; an error fails the rebind.
	OnSessionShimRebind func(context.Context, sessionshim.Identity) error

	// RestartBudget is how long a planned restart is expected to take. It sizes
	// the restart fence's hold window together with the orphan bound.
	RestartBudget time.Duration

	// FenceStore is the OPTIONAL composing-plane restart-fence persister (§D9).
	// Nil is fully supported: a standalone daemon has no remote reaper to fence
	// against and still gets the local bounded-orphan rule. This field retains the
	// v0.67 source contract; hosted activation uses ExactFenceStore below.
	FenceStore sessionshim.FenceStore

	// ExactFenceStore is the additive hosted restart-fence persister. When set,
	// RequestSessionShimRestartFence uses the exact request-byte and durable
	// revision contract. It is separate so the v0.67 FenceStore field remains
	// source-compatible for OSS embedders.
	ExactFenceStore sessionshim.ExactFenceStore

	// PrepareAdoption runs after the live shim's authenticated Hello exposes its
	// current per-shim generation and before Welcome proposes new authority. It
	// atomically resolves the exact next generation and generic carrier_epoch
	// extension, allowing a durable carrier reservation to bind the two. An error
	// aborts startup rather than producing a ready-but-unreachable session.
	PrepareAdoption func(context.Context, SessionShimAdoptionPreparation) (sessionshim.PreparedAdoption, error)

	// PrepareAdoptionV2 is the additive typed proof-v2 prepare seam. It is
	// mutually exclusive with PrepareAdoption. The adopted_candidate_recovery
	// result explicitly supplies retained original-credential, remaining-validity,
	// candidate, Snapshot, cursor, and recovery-correlation evidence.
	PrepareAdoptionV2 func(context.Context, SessionShimAdoptionPreparation) (SessionShimAdoptionPreparationResult, error)

	// OnAdoptionPreparationAbandoned runs when a launch or re-adoption gives up
	// a preparation the composing authority answered before OnAdoption succeeded
	// for it. The daemon will not present that preparation again, so an authority
	// that retained the reservation may dispose of it instead of refusing the
	// next attempt over it.
	//
	// It is OPTIONAL; nil changes nothing. It runs once per abandoned
	// preparation, bounded by CallbackTimeout, before the next attempt for the
	// session, and off the daemon's locks. For a re-adoption it also runs inside
	// the policy's AttemptTimeout, so it cannot delay the next attempt past the
	// shim's orphan deadline. Configuring it reserves
	// SessionShimReadoptionPolicy.AbandonedPreparationReserve of that timeout,
	// which the attempt itself then does without. It must return when its context
	// ends. A preparation superseded by a retried dial of one re-adoption is
	// reported before the replacement is asked for.
	//
	// An implementor MUST match the exact incarnation and CarrierEpoch and leave
	// every other carrier alone: an earlier epoch of the same session may still
	// be the active one. Once OnAdoption succeeds the candidate is consumed and
	// may only be recovered, so a later batch or activation failure is not
	// reported here. Neither is a preparation the startup pass gave up on.
	OnAdoptionPreparationAbandoned func(context.Context, SessionShimAbandonedPreparation)

	// OnAdoption runs after the shim commits the new controller generation and
	// before readiness/claim advertisement. It returns only after the composing
	// layer has durably rehydrated its external carrier and, when applicable,
	// posted adoption evidence. Its opaque receipt is retained for terminal
	// correlation. An error aborts the launch/startup pass fail-closed.
	//
	// WRAPPING CONTRACT — an implementor MUST return a transport refusal with
	// its TYPE intact, i.e. wrapped with %w (or returned unchanged), all the way
	// up. IsSessionShimRelayUnavailable must keep answering true for it. That
	// predicate is what tells the startup pass "the carrier was never reached,
	// nothing was learned about this lineage" from "this lineage was refused",
	// and it is the difference between a bounded re-dial and a quarantined
	// lineage whose harness then reaps itself on the shim's orphan deadline. An
	// implementation that renders such a refusal with %v, or rebuilds it with
	// errors.New(err.Error()), silently reverts this daemon to condemning a
	// live lineage over a relay that was restarting.
	OnAdoption func(context.Context, SessionShimAdoptionEvidence) (SessionShimAdoptionReceipt, error)

	// OnAdoptionV2 consumes the additive typed proof-v2 preparation outcome. It
	// is mutually exclusive with OnAdoption and is required with
	// PrepareAdoptionV2, keeping the original callback and evidence shape frozen.
	//
	// The same WRAPPING CONTRACT as OnAdoption applies, and it matters more
	// here: this is the seam a composing daemon dials attach-v2 through, so a
	// planned relay restart reaches this daemon as an attachclient refusal or
	// not at all. Return it with %w; IsSessionShimRelayUnavailable is the
	// predicate that must keep answering true.
	OnAdoptionV2 func(context.Context, SessionShimAdoptionEvidenceV2) (SessionShimAdoptionReceipt, error)

	// OnTerminalEvidence runs after exact process-group reap proof exists and
	// before Donmai disposes the tombstone. It must durably post or retain the
	// terminal fact before returning nil. Error retains the tombstone for exact,
	// idempotent replay on a later reconciliation/startup pass.
	OnTerminalEvidence func(context.Context, SessionShimTerminalEvidence) error

	// AdoptionBatchOrgIDs enumerates organizations that require a complete host
	// adoption publication even when no shim record exists for that scope.
	AdoptionBatchOrgIDs []string

	// PrepareAdoptionBatch resolves the opaque expected host revision used by
	// the composing store's final per-org compare-and-swap.
	PrepareAdoptionBatch func(context.Context, string, string) ([]byte, error)

	// OnAdoptionBatch atomically publishes the complete adopted/quarantined/
	// tombstoned/cleared outcome after every per-session durable callback and
	// before adoptionComplete/Ready. Error fails startup closed. When the batch
	// carries cleared entries, the returned receipt must echo them exactly
	// (same entries, same order); the daemon refuses a receipt that does not.
	OnAdoptionBatch func(context.Context, SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error)

	// OnAdoptionPublished is the D13 activation edge. It runs only after every
	// per-session and per-scope commit and after the complete local set is
	// published. It must return the exact complete carrier set it activated plus
	// each exact carrier_active durable cursor.
	OnAdoptionPublished func(context.Context, SessionShimAdoptionPublication) ([]SessionShimCarrierActivationReceipt, error)

	// OnCarrierActivationAcknowledged is the infallible local-authority release
	// edge for one exact scope/revision. It runs only after the server has echoed
	// that current revision on heartbeat, before global admission may reopen.
	// Stale, foreign, readiness-only, and no-pending acknowledgements never call
	// it. A composer uses this to release its retained remote-ACKed carrier set.
	// The hook is synchronous, bounded, infallible, and non-reentrant: Donmai
	// holds the publication serialization barrier while invoking it, so it must
	// not call back into adoption, publication, or heartbeat acknowledgement.
	OnCarrierActivationAcknowledged func(SessionShimPublishedBatchReceipt)

	// OnAdoptionActivated announces that an adoption publication has completed
	// carrier activation for one scope and is now waiting only for the control
	// plane to echo that exact revision back on heartbeat. It runs once per
	// scope still awaiting acknowledgement, in scope order.
	//
	// It exists for an embedder that owns a scope's own heartbeat lane. Donmai
	// rings the lane it owns immediately (HeartbeatService.SendNow) so a
	// dynamically published adoption does not sit behind a full heartbeat
	// interval; this hook is that same edge offered to lanes donmai does not
	// own, so a satellite scope need not wait one out either.
	//
	// Optional, best-effort, bounded by CallbackTimeout, and never fatal — an
	// adoption that already committed is not undone by a hook. It MAY call
	// heartbeat send paths; it MUST NOT call back into adoption or publication.
	//
	// Ordering: donmai fires this AFTER its own immediate beat, and on the
	// dynamic launch path only once the publication serialization barrier has
	// been released. Firing it under that barrier would forbid the very thing
	// the hook is for — a beat whose acknowledgement needs the same barrier
	// would deadlock against the launch that raised it.
	OnAdoptionActivated func(ctx context.Context, scope, adoptionRevision string)

	// CallbackTimeout bounds PrepareAdoption, OnAdoption, and
	// OnTerminalEvidence. Zero uses the launch timeout/default.
	CallbackTimeout time.Duration

	// ExpectedWorkarea returns the workarea this daemon believes a session
	// belongs to, for the adoption-time workarea identity check. Nil skips only
	// the daemon-side half; the record-versus-live-shim half always runs.
	ExpectedWorkarea func(orgID, sessionID string) string
	// ExpectedWorkareaRoot cross-checks the optional session-owned root in new
	// records. Old records without it remain adoptable.
	ExpectedWorkareaRoot func(orgID, sessionID string) string

	// OnSessionEvent, when set, receives EVERY event from every adopted session:
	// output frames carrying the shim-allocated sequence, declared gaps,
	// snapshots, error frames, and the terminal Exit.
	//
	// It is the attachment point for a composing carrier. The daemon deliberately
	// does not interpret output — §D5 makes the shim the sole allocator of host
	// sequence, and a daemon that re-framed or renumbered what it forwards would
	// be fabricating the continuity the ADR forbids. What arrives here is what
	// the shim produced, in order, gaps included.
	//
	// It is called from the per-session consumer goroutine and MUST NOT block
	// indefinitely: a stalled consumer stops acknowledgements, which costs the
	// next adoption an avoidable replay gap.
	OnSessionEvent func(sessionshim.Identity, sessionshim.ControllerEvent)

	// OnSessionEventDurable is the optional durable carrier handoff. Unlike
	// OnSessionEvent, this callback is not an observer: a nil callback means no
	// carrier durability is available, and a non-nil callback must return nil
	// only after it has durably accepted the event. Output and snapshot sequence
	// state advances, and the shim heartbeat acknowledgement is sent, only after
	// that successful return. It MUST be bounded for the same reason as
	// OnSessionEvent. An embedder that recognizes a platform durable-persistence
	// failure must wrap ErrSessionShimCarrierLostPlatform so re-adoption classifies
	// it as a carrier fault rather than a shim-side failure.
	OnSessionEventDurable func(sessionshim.Identity, sessionshim.ControllerEvent) error

	// OnSessionEventDurableBatch optionally hands adjacent selected-v3 Output
	// HostFrames to a bounded durable window. It preserves exact FrameBytes and
	// returns the highest contiguous carrier ACK, including a confirmed prefix
	// on error. A nil error requires the entire batch to be acknowledged. A zero
	// high-water means no acknowledged member. The daemon persists only that
	// prefix and closes/re-adopts on error or an invalid receipt. Callbacks must
	// honor the supplied deadline. Gap, Snapshot, Exit and other barriers still
	// use OnSessionEventDurable synchronously; that callback remains required.
	OnSessionEventDurableBatch func(context.Context, sessionshim.Identity, []sessionshim.ControllerEvent) (ackedThrough uint64, err error)

	// ResumeFrom returns the first output sequence the composing durable store
	// still needs (its last_forwarded_seq + 1). Nil delegates to the shim's
	// fsync-backed ACK sidecar, or the start of the stream when none exists. An
	// explicit callback may advance but cannot regress that sidecar silently.
	ResumeFrom func(orgID, sessionID string) uint64
}

func (c SessionShimConfig) requiresStableHostIdentity() bool {
	return c.HostIDForOrg != nil || c.PrepareAdoption != nil || c.PrepareAdoptionV2 != nil || c.OnAdoption != nil || c.OnAdoptionV2 != nil ||
		c.OnTerminalEvidence != nil || c.PrepareAdoptionBatch != nil || c.OnAdoptionBatch != nil ||
		c.OnAdoptionPublished != nil || c.FenceStore != nil || c.ExactFenceStore != nil
}

func (c SessionShimConfig) validateSnapshotCarrier() error {
	if c.PrepareAdoption != nil && c.PrepareAdoptionV2 != nil {
		return fmt.Errorf("%w: PrepareAdoption and PrepareAdoptionV2 cannot both be configured", ErrSessionShimCarrierConfig)
	}
	if c.OnAdoption != nil && c.OnAdoptionV2 != nil {
		return fmt.Errorf("%w: OnAdoption and OnAdoptionV2 cannot both be configured", ErrSessionShimCarrierConfig)
	}
	if (c.PrepareAdoptionV2 == nil) != (c.OnAdoptionV2 == nil) {
		return fmt.Errorf("%w: PrepareAdoptionV2 and OnAdoptionV2 must be configured together", ErrSessionShimCarrierConfig)
	}
	if !c.RequireAuthoritativeSnapshot {
		return nil
	}
	if !c.RequireCredentialAttestation {
		return fmt.Errorf("%w: RequireAuthoritativeSnapshot needs the exact hosted credential attestation", ErrSessionShimCarrierConfig)
	}
	if c.GetCarrierProofV2Readiness == nil {
		return fmt.Errorf("%w: RequireAuthoritativeSnapshot needs proof-v2 readiness evidence", ErrSessionShimCarrierConfig)
	}
	if (c.PrepareAdoption == nil && c.PrepareAdoptionV2 == nil) || (c.OnAdoption == nil && c.OnAdoptionV2 == nil) ||
		c.OnSessionEventDurable == nil || c.OnAdoptionBatch == nil || c.OnAdoptionPublished == nil ||
		c.OnCarrierActivationAcknowledged == nil {
		return fmt.Errorf("%w: RequireAuthoritativeSnapshot needs PrepareAdoption, OnAdoption, OnSessionEventDurable, OnAdoptionBatch, OnAdoptionPublished, and OnCarrierActivationAcknowledged", ErrSessionShimCarrierConfig)
	}
	if c.ResumeFrom != nil {
		return fmt.Errorf("%w: proof-resolving PrepareAdoption and free-standing ResumeFrom cannot both be configured", ErrSessionShimCarrierConfig)
	}
	return nil
}

func (d *Daemon) resolveSessionShimCarrierProofV2Readiness() (SessionShimCarrierProofV2Readiness, error) {
	return d.resolveSessionShimCarrierProofV2ReadinessContext(context.Background())
}

// resolveSessionShimCarrierProofV2ReadinessContext resolves readiness through
// the one in-flight call for this authority, and stops waiting — leaving the
// call to finish for the next caller to join — when ctx ends. Abandoning a
// wait is an unknown readiness, never a refusal.
func (d *Daemon) resolveSessionShimCarrierProofV2ReadinessContext(ctx context.Context) (SessionShimCarrierProofV2Readiness, error) {
	if !d.sessionShimEnabled() {
		return SessionShimCarrierProofV2Readiness{}, nil
	}
	resolve := d.sessionShimConfig().GetCarrierProofV2Readiness
	if resolve == nil {
		return SessionShimCarrierProofV2Readiness{}, fmt.Errorf(
			"%w: proof-v2 readiness resolver is required", ErrSessionShimReadinessMisconfigured,
		)
	}
	call := d.joinSessionShimReadinessCall(resolve)
	select {
	case <-call.done:
	case <-ctx.Done():
		return SessionShimCarrierProofV2Readiness{}, fmt.Errorf(
			"%w: proof-v2 readiness wait abandoned: %w", ErrSessionShimReadinessUnavailable, ctx.Err(),
		)
	}
	readiness, err := call.readiness, call.err
	if err != nil {
		return SessionShimCarrierProofV2Readiness{}, fmt.Errorf(
			"%w: resolve proof-v2 readiness: %w", ErrSessionShimReadinessUnavailable, err,
		)
	}
	if err := readiness.validate(); err != nil {
		return SessionShimCarrierProofV2Readiness{}, fmt.Errorf("%w: %w", ErrSessionShimReadinessRejected, err)
	}
	return readiness, nil
}

// beginSessionShimRecoveryHeartbeatBarrier closes every new-work rail before a
// dynamic adoption publication can change a scope's authoritative revision.
// Carrier activation is necessary but does not clear this fence: only the
// exact current server-echoed heartbeat does.
func (d *Daemon) beginSessionShimRecoveryHeartbeatBarrier() {
	if !d.sessionShimEnabled() {
		return
	}
	d.lifecycleMu.Lock()
	if spawner := d.Spawner(); spawner != nil {
		spawner.Pause()
	}
	if d.stopGen == nil {
		switch d.State() {
		case StateRunning, StateStopped:
			d.setState(StateRecovering)
		}
	}
	d.lifecycleMu.Unlock()
}

// withdrawSessionShimProofV2Readiness closes every new-work rail on the first
// dynamic readiness failure. The atomic fence flips first so heartbeat capacity,
// poll/claim, and Daemon.AcceptWork fail closed even while the spawner/lifecycle
// projections are converging on recovering.
func (d *Daemon) withdrawSessionShimProofV2Readiness() {
	if !d.sessionShimEnabled() {
		return
	}
	// Recorded even when the fence is already up: a publication may have raised
	// it first, and this reason must survive that one being repaired.
	d.sessionShimProofWithdrawn.Store(true)
	if !d.sessionShimReadinessWithdrawn.CompareAndSwap(false, true) {
		return
	}
	d.lifecycleMu.Lock()
	if spawner := d.Spawner(); spawner != nil {
		spawner.Pause()
	}
	if d.stopGen == nil && d.State() == StateRunning {
		d.setState(StateRecovering)
	}
	d.lifecycleMu.Unlock()
	slog.Warn("session shim: proof-v2 readiness withdrawn; admission paused")
}

// lowerSessionShimReadinessFence lowers the admission fence together with the
// proof-v2 reason recorded beside it.
func (d *Daemon) lowerSessionShimReadinessFence() {
	d.sessionShimProofWithdrawn.Store(false)
	d.sessionShimReadinessWithdrawn.Store(false)
}

// sessionShimPublicationCheckpoint is one scope's exact publication posture,
// captured under publicationMu immediately before a dynamic adoption attempt
// mutates it. It exists because the attempt closes the heartbeat lane
// (carrierActivationComplete drops, the recovery barrier pauses admission) on
// the promise that the attempt will either commit or restore — and before this
// checkpoint existed the failure path restored nothing: the projection kept
// erroring, HeartbeatService skipped every beat, and a NACKed launch left the
// daemon permanently silent with no repair channel.
type sessionShimPublicationCheckpoint struct {
	scope                       string
	adoptionComplete            bool
	carrierActivationComplete   bool
	adoptionCompletedAtUnixNano int64
	pendingRevision             string
	pendingAckPresent           bool
	readinessWithdrawn          bool
	lifecycleState              State
	spawnerAccepting            bool
}

// checkpointSessionShimPublication snapshots the last-committed posture for
// one scope. Callers must hold publicationMu: the checkpoint is only coherent
// while no other dynamic publication can move the flags it captures.
func (d *Daemon) checkpointSessionShimPublication(scope string) sessionShimPublicationCheckpoint {
	cp := sessionShimPublicationCheckpoint{
		scope:              scope,
		lifecycleState:     d.State(),
		readinessWithdrawn: d.sessionShimReadinessWithdrawn.Load(),
	}
	if spawner := d.Spawner(); spawner != nil {
		cp.spawnerAccepting = spawner.IsAccepting()
	}
	d.shims.mu.RLock()
	cp.adoptionComplete = d.shims.adoptionComplete
	cp.carrierActivationComplete = d.shims.carrierActivationComplete
	cp.adoptionCompletedAtUnixNano = d.shims.adoptionCompletedAtUnixNano
	cp.pendingRevision, cp.pendingAckPresent = d.shims.pendingHeartbeatAcks[scope]
	d.shims.mu.RUnlock()
	return cp
}

// rollbackSessionShimPublication restores the pre-attempt posture after a
// dynamic publication failed BEFORE its durable batch committed.
//
// The beat is the repair channel and must never fall silent: restoring the
// last-committed projection means the next beat re-attests exactly the state
// the platform last acknowledged, so a control plane that cleared or demoted
// the host's row while the attempt was in flight receives a correcting beat
// instead of eternal silence. The barrier's invariant — never announce an
// adoption that did not commit — holds because everything restored here was
// already announced and acknowledged; the rolled-back beat says nothing new.
//
// Admission reopens with the projection: nothing durable advanced, so the base
// a queued launch would publish from is exactly the base this attempt started
// from, and there is nothing left for a heartbeat acknowledgement to clear on
// this scope's behalf (on the measured failure path the readiness fence was
// never even withdrawn, so no acknowledgement edge could ever have reopened
// admission — the restore has to do it directly).
//
// Callers must hold publicationMu.
func (d *Daemon) rollbackSessionShimPublication(cp sessionShimPublicationCheckpoint) {
	d.shims.mu.Lock()
	d.shims.adoptionComplete = cp.adoptionComplete
	d.shims.carrierActivationComplete = cp.carrierActivationComplete
	d.shims.adoptionCompletedAtUnixNano = cp.adoptionCompletedAtUnixNano
	if cp.pendingAckPresent {
		d.shims.pendingHeartbeatAcks[cp.scope] = cp.pendingRevision
	} else {
		delete(d.shims.pendingHeartbeatAcks, cp.scope)
	}
	// Same critical section as the pending-ack bookkeeping, mirroring
	// updateSessionShimAdoptionRevision: a heartbeat must never observe the
	// fence without the bookkeeping it fences, in either direction.
	if cp.readinessWithdrawn {
		d.sessionShimReadinessWithdrawn.Store(true)
	} else {
		d.lowerSessionShimReadinessFence()
	}
	d.shims.mu.Unlock()
	d.lifecycleMu.Lock()
	if d.stopGen == nil && d.State() == StateRecovering && cp.lifecycleState != StateRecovering {
		d.setState(cp.lifecycleState)
	}
	if spawner := d.Spawner(); spawner != nil && cp.spawnerAccepting {
		spawner.Resume()
	}
	d.lifecycleMu.Unlock()
	slog.Warn("session shim: dynamic publication failed; rolled back to the last-committed projection so the heartbeat lane stays live",
		"scope", cp.scope)
}

// restoreSessionShimHeartbeatLane re-arms only the heartbeat projection after
// a dynamic publication whose durable batch DID commit could not complete
// locally (a stale published entry, a refused carrier activation).
//
// The committed revision is real and retained, so admission deliberately stays
// latched closed exactly as before — but the projection flags are restored so
// the beat keeps flowing and attests the committed truth, rather than skipping
// forever with "carrier activation is not complete" while the platform's row
// decays with no channel left to repair it.
//
// Callers must hold publicationMu.
func (d *Daemon) restoreSessionShimHeartbeatLane(cp sessionShimPublicationCheckpoint) {
	d.shims.mu.Lock()
	d.shims.adoptionComplete = cp.adoptionComplete
	d.shims.carrierActivationComplete = cp.carrierActivationComplete
	d.shims.mu.Unlock()
	slog.Warn("session shim: committed dynamic publication could not complete; admission stays closed but the heartbeat lane stays live",
		"scope", cp.scope)
}

// latchSessionShimPublicationFailure closes admission after a dynamic
// publication whose durable batch committed could not complete locally.
//
// activationFailed says the failure is recorded against an exact adopted
// incarnation (noteFailedSessionShimActivation): its activation was refused, or
// never ran because the committed revision could not be retained. A later
// re-adoption, which retains its own revision before it activates, or exact
// terminal proof can resolve either. Every other failure is
// unclassified: nothing this daemon can observe proves it repaired, so it is
// recorded separately and never cleared by an activation recovery.
//
// Callers must hold publicationMu.
func (d *Daemon) latchSessionShimPublicationFailure(activationFailed bool) {
	d.shims.dynamicPublicationFailed = true
	if activationFailed {
		return
	}
	d.shims.mu.Lock()
	d.shims.unclassifiedPublicationFailure = true
	d.shims.mu.Unlock()
}

// sessionShimReadoptionPublicationRefused reports whether an earlier
// publication failure forbids publishing a RE-ADOPTION. A failure made only of
// recoverable activation refusals does not: re-adopting a session this daemon
// already holds is the repair, and refusing it would strand every sibling
// behind one session. New launches never consult this; they stay refused for
// as long as the latch is set.
//
// Callers must hold publicationMu.
func (d *Daemon) sessionShimReadoptionPublicationRefused() bool {
	if !d.shims.dynamicPublicationFailed {
		return false
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return !d.shims.activationFailureRecoverableLocked()
}

// sessionShimReadoptionPreparationAllowed reports whether a preparation may
// cross the raised readiness fence. It may only when the fence is up solely
// because of a recoverable activation failure and the exact incarnation being
// prepared is one this daemon still holds adopted.
func (d *Daemon) sessionShimReadoptionPreparationAllowed(evidence sessionshim.AdoptionPreparation) bool {
	if d.sessionShimProofWithdrawn.Load() {
		return false
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	if len(d.shims.failedActivations) == 0 || !d.shims.activationFailureRecoverableLocked() {
		return false
	}
	current, adopted := d.shims.adopted[evidence.Identity]
	return adopted && !current.terminal && current.shimID == evidence.ShimID &&
		current.adoption.ProcessEpoch == evidence.ProcessEpoch
}

// AcknowledgeSessionShimRecoveryHeartbeat is the only dynamic reopening edge.
// Primary and satellite heartbeat services invoke it with their explicit scope
// after an exact server acknowledgement. A second live readiness resolution is
// required so a stale positive projection cannot reopen a daemon after either
// the scope revision or durable store changed in flight.
//
// While a recoverable activation failure is unresolved, an exact
// acknowledgement still releases its scope's pending carriers — those sessions
// activated, and holding them would strand them behind an unrelated one — but
// admission stays closed until the failed activation is resolved as well.
func (d *Daemon) AcknowledgeSessionShimRecoveryHeartbeat(
	orgID string,
	acknowledged SessionShimHeartbeatProjection,
) {
	if !d.sessionShimEnabled() || !d.sessionShimReadinessWithdrawn.Load() {
		return
	}
	// Only an ESTABLISHED readiness reopens. A degraded beat is acknowledged
	// like any other — that is the point of keeping it flowing — but a beat
	// that published unknown or not-ready asserts liveness, never recovery.
	if acknowledged.ReadinessState != "" && acknowledged.ReadinessState != SessionShimReadinessReady {
		return
	}
	d.shims.publicationMu.Lock()
	defer d.shims.publicationMu.Unlock()
	if !d.sessionShimReadinessWithdrawn.Load() {
		return
	}
	// Cached, not re-resolved: this re-sample verifies that the authority the
	// server just echoed is still the authority this host holds. Resolving
	// again would ask the embedder twice per beat and would compare the beat
	// against a different readiness observation than the one it carried.
	current, err := d.sessionShimHeartbeatProjection(orgID, sessionShimReadinessCadence)
	if err != nil || !acknowledged.exactEqual(current) {
		return
	}
	var activationAcknowledgement *SessionShimPublishedBatchReceipt
	d.shims.mu.Lock()
	if d.shims.dynamicPublicationFailed && !d.shims.activationFailureRecoverableLocked() {
		d.shims.mu.Unlock()
		return
	}
	if len(d.shims.pendingHeartbeatAcks) > 0 {
		pendingRevision, pending := d.shims.pendingHeartbeatAcks[orgID]
		if !pending || pendingRevision != acknowledged.AdoptionRevision {
			d.shims.mu.Unlock()
			return
		}
		delete(d.shims.pendingHeartbeatAcks, orgID)
		activationAcknowledgement = &SessionShimPublishedBatchReceipt{
			Scope: orgID, AdoptionRevision: pendingRevision,
		}
	}
	pendingScopes := len(d.shims.pendingHeartbeatAcks)
	d.shims.mu.Unlock()
	if acknowledged.ReadinessState == SessionShimReadinessReady {
		// The control plane acknowledged an established readiness, so a proof
		// withdrawal no longer stands behind the fence — even if a failed
		// activation keeps the fence itself raised.
		d.sessionShimProofWithdrawn.Store(false)
	}
	if activationAcknowledgement != nil {
		if hook := d.sessionShimConfig().OnCarrierActivationAcknowledged; hook != nil {
			hook(*activationAcknowledgement)
		}
	}
	if pendingScopes != 0 {
		return
	}
	if !d.SessionShimAdoptionComplete() || !d.SessionShimCarrierActivationComplete() {
		return
	}
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	if d.stopGen != nil || !d.sessionShimReadinessWithdrawn.Load() {
		return
	}
	if d.shims.dynamicPublicationFailed {
		// Re-check at the final reopening edge. A consumer can record a failed
		// activation after this acknowledgement's first snapshot, and the inner
		// publication latch must remain closed unless the exact recovered set is
		// still empty after every heartbeat and lifecycle check passed.
		d.shims.mu.Lock()
		activationRecovered := d.shims.activationFailureRecoverableLocked() && len(d.shims.failedActivations) == 0
		if activationRecovered {
			d.shims.activationFailureRecoveryArmed = false
		}
		d.shims.mu.Unlock()
		if !activationRecovered {
			return
		}
		d.shims.dynamicPublicationFailed = false
	}
	switch d.State() {
	case StateRecovering:
		if spawner := d.Spawner(); spawner != nil {
			spawner.Resume()
		}
		d.setState(StateRunning)
		d.lowerSessionShimReadinessFence()
	case StateRunning:
		// The fence was raised while this daemon was already SERVING. Every
		// other path that raises it also moves the lifecycle to recovering
		// first, so this case did not exist — but a composition installed after
		// startup publishes its adoption revision without ever leaving
		// StateRunning, which is the entire point of installing it late.
		//
		// The acknowledgement is still the one reopening edge; the state the
		// daemon happened to be in when the fence went up is not what the fence
		// is about. Without this case the fence stays raised for the life of the
		// process and the poll lane never claims again — a host that came up
		// faster and then silently stopped taking work.
		//
		// Nothing paused the spawner on this path (the paths that do also leave
		// recovering), so nothing is resumed here.
		d.lowerSessionShimReadinessFence()
	case StatePaused, StateDraining:
		// Preserve an operator pause. The acknowledged heartbeat clears only the
		// proof-v2 fence; ResumeContext remains the explicit admission edge for a
		// manual pause or non-terminal drain.
		d.lowerSessionShimReadinessFence()
	}
}

// sessionShimActivatedScope is one scope whose adoption publication has
// completed carrier activation and is still waiting for the control plane to
// echo that revision back on heartbeat.
type sessionShimActivatedScope struct {
	scope    string
	revision string
}

// sessionShimActivatedScopes snapshots those scopes, in scope order.
//
// It reports nothing unless carrier activation is actually complete. The
// projection a beat would carry is refused until then (see
// SessionShimHeartbeatProjection), so announcing activation earlier would be
// announcing a state this daemon cannot yet prove.
func (d *Daemon) sessionShimActivatedScopes() []sessionShimActivatedScope {
	if d.shims == nil {
		return nil
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	if !d.shims.carrierActivationComplete || len(d.shims.pendingHeartbeatAcks) == 0 {
		return nil
	}
	out := make([]sessionShimActivatedScope, 0, len(d.shims.pendingHeartbeatAcks))
	for scope, revision := range d.shims.pendingHeartbeatAcks {
		out = append(out, sessionShimActivatedScope{scope: scope, revision: revision})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].scope < out[j].scope })
	return out
}

// notifySessionShimAdoptionActivated offers OnAdoptionActivated one already
// snapshotted scope at a time.
//
// The snapshot is taken by the caller BEFORE any beat this daemon rings itself,
// so the set announced is the one that existed when activation completed rather
// than whatever survived donmai's own acknowledgement. Best-effort and
// infallible by construction: the hook returns nothing, each call is bounded by
// CallbackTimeout, and every scope is offered even if an earlier one was slow —
// the acknowledgement each hook chases is per-scope.
func (d *Daemon) notifySessionShimAdoptionActivated(ctx context.Context, scopes []sessionShimActivatedScope) {
	hook := d.sessionShimConfig().OnAdoptionActivated
	if hook == nil {
		return
	}
	for _, activated := range scopes {
		func() {
			hookCtx, cancel := d.sessionShimCallbackContext(ctx)
			defer cancel()
			hook(hookCtx, activated.scope, activated.revision)
		}()
	}
}

// defaultShimRegistryDir resolves the registry location through the injected
// state-directory seam.
func defaultShimRegistryDir() string {
	return statepath.Resolve("session-shims", "")
}

// adoptedShim is one session under this daemon's control.
//
// ShimID is recorded here at adoption time rather than read back off the
// controller on demand. That keeps the reporting paths — capacity, the restart
// fence, host diagnostics — independent of whether a live connection is still
// held, which is exactly when those paths matter most.
type adoptedShim struct {
	moveDone   <-chan struct{} // closed after final capture or refusal
	controller *sessionshim.Controller
	shimID     string
	// workload records the shim workload (interactive or headless) for
	// inspection even when a test constructs an adoptedShim without a live
	// controller. When controller is non-nil, controller.Workload() is
	// authoritative.
	workload sessionshim.Workload
	// carrierActivationResolved records only that this exact adopted entry's
	// remote carrier receipt resolved the pending Snapshot or consumed recovery
	// and its cursor persisted. Local viewer-mutation authority stays held until
	// the later exact scope heartbeat invokes OnCarrierActivationAcknowledged.
	// Absence of pending state alone never proves either fact.
	carrierActivationResolved bool
	// handle is the published SessionHandle for a shim this daemon LAUNCHED. A
	// shim adopted at startup has none: the spec that created it belonged to a
	// daemon generation that is gone, and inventing project/repository fields
	// from nothing would put guesses on an operator-facing surface.
	handle SessionHandle
	// spec is retained only for a shim this daemon launched. Its exact value is
	// the lifecycle payload delivered to ordinary WorkerSpawner listeners; an
	// adopted shim deliberately has no fabricated spec.
	spec SessionSpec
	// sessionTmp is the executor-owned scratch-directory claim prepared for
	// a shim this daemon launched (zero when the session carries none). A
	// shim adopted after a restart has none: the creating generation is gone,
	// and its directory is covered by the startup sweep instead.
	sessionTmp sessionTmpClaim
	// launched distinguishes "this daemon created it" from "this daemon adopted
	// it after a restart" — a diagnostic distinction only (§D11: ownership mode
	// is a diagnostic field, never a second lifecycle authority).
	launched bool
	// terminal serializes immutable Exit handling. The entry stays present while
	// synchronous Ended listeners run, preserving capacity ownership until their
	// generation-scoped cleanup is complete.
	terminal bool
	// adoption and its opaque receipt remain attached to this exact controller
	// generation until terminal proof is handed downstream.
	adoption        SessionShimAdoptionEvidence
	adoptionReceipt SessionShimAdoptionReceipt
	// consumedRecovery is the non-secret local activation resolution for a
	// proof/receipt adoption that committed before the prior controller died. It
	// binds carrier_active to the original staged high-water and exact replayed
	// adoption receipt without retaining the bearer, recovery correlation, raw
	// Snapshot, or any authority that could mint a second candidate.
	consumedRecovery *sessionShimConsumedRecovery
	// readoptedAtUnixNano is when this entry's controller replaced one whose
	// stream ended without a terminal observation (see
	// readoptSessionShimAfterControllerLoss). Zero for a launched or
	// startup-adopted controller. It is what bounds re-adoption ACROSS losses:
	// a lineage re-adopted inside the policy's window is not re-adopted again.
	readoptedAtUnixNano int64
	// readoption is the run that installed this entry, nil for a launched or
	// startup-adopted controller. Re-adoption is paced from its end.
	readoption *sessionShimReadoptionRun
	// carrierBound records whether this lineage's carrier binding is one this
	// daemon currently believes holds. It is SEEDED TRUE at adoption — a
	// lineage that completed the adoption pipeline is bound, and reporting
	// otherwise would make "already bound" a state no healthy session can ever
	// report — and cleared the moment a controller stream ends for a carrier
	// fault. A rebind sets it back.
	carrierBound bool
	// carrierBoundAtUnixNano and carrierLostAtUnixNano are stamped on their OWN
	// transitions and never on each other's. One field written by both is how a
	// caller asking "how long has this lineage been unbound" got the moment it
	// was last BOUND, an answer wrong in sign.
	carrierBoundAtUnixNano int64
	carrierLostAtUnixNano  int64
	// carrierTransportLoss is the exact non-nil cause reported by an embedding
	// carrier watcher before it closes this controller. The existing controller
	// consumer reads it to enter the bounded platform-carrier recovery path.
	carrierTransportLoss error
	// rebindFailed records that a rebind of this controller failed. It may have
	// reached the shim, which then closed this connection, so the connection's
	// end no longer says anything about the shim.
	rebindFailed bool
}

type sessionShimConsumedRecovery struct {
	preStageAckSeq  uint64
	stagedHighWater uint64
	adoptionReceipt SessionShimAdoptionReceipt
}

func newSessionShimConsumedRecovery(
	preparation SessionShimAdoptionPreparationResult,
	receipt SessionShimAdoptionReceipt,
) *sessionShimConsumedRecovery {
	if preparation.State != SessionShimPreparationAdoptedCandidateRecovery ||
		preparation.AdoptedCandidateRecovery == nil {
		return nil
	}
	return &sessionShimConsumedRecovery{
		preStageAckSeq:  preparation.AdoptedCandidateRecovery.PreStageAckSeq,
		stagedHighWater: preparation.AdoptedCandidateRecovery.StagedHighWater,
		adoptionReceipt: cloneSessionShimAdoptionReceipt(receipt),
	}
}

type shimIncarnation struct {
	identity     sessionshim.Identity
	shimID       string
	processEpoch uint64
}

// sessionShimTerminalReport is the per-incarnation durable-handoff state the
// reconcile keeps so repeated passes cannot re-commit or re-POST one tombstone.
type sessionShimTerminalReport struct {
	// inFlight is non-nil while one pass owns the durable handoff and is closed
	// when it finishes. A second pass SKIPS rather than waiting — the owner's
	// bound is a platform round trip, and a lineage whose report is in flight is
	// still quarantined, so the row a skipping pass projects is the right one
	// (see reconcileQuarantinedTombstones). The channel is still closed on
	// release so a future waiter needs no second mechanism.
	inFlight  chan struct{}
	committed bool
	retryAt   time.Time
}

type sessionShimAdoptionCorrelation struct {
	evidence SessionShimAdoptionEvidence
	receipt  SessionShimAdoptionReceipt
}

// sessionShimState is the daemon's live view of per-session shim ownership.
type sessionShimState struct {
	mu sync.RWMutex
	// publicationMu serializes the full dynamic adoption -> batch -> local
	// publication -> carrier activation transaction. Composing batch revisions
	// are global across served scopes, so overlapping dynamic publications would
	// otherwise each validate a transient incomplete set.
	publicationMu sync.Mutex
	// turns lets the sessions of this host reconnect one after another. A turn is
	// taken before publicationMu, never under it.
	turns sessionShimTurns
	// dynamicPublicationFailed is protected by publicationMu. A launch already
	// queued across the old admission edge must not publish after an earlier
	// serialized activation failed and closed readiness.
	dynamicPublicationFailed bool
	// failedActivations names exact committed incarnations whose carrier
	// activation gate failed. An entry remains until a later re-adoption
	// activates its carrier, or exact group-reaped terminal evidence is durably
	// handed off and the resulting complete projection commits. Protected by mu.
	failedActivations map[shimIncarnation]struct{}
	// activationFailureRecoveryArmed distinguishes the recoverable activation
	// failure above from any other post-commit publication failure that must keep
	// dynamicPublicationFailed latched. Protected by mu; the latch itself still
	// changes only under publicationMu.
	activationFailureRecoveryArmed bool
	// unclassifiedPublicationFailure records that a post-commit failure other
	// than an activation refusal also set the latch. Once set it is never
	// cleared, so a later activation recovery cannot carry it away. Protected
	// by mu.
	unclassifiedPublicationFailure bool
	// clock, when set, replaces the real clock for EVERY session-shim timing
	// decision: the instants the readoption window is measured in and the
	// waits between its attempts. Nil in every production daemon.
	//
	// It is an atomic pointer rather than an ordinary field because the
	// readoption window reads it from goroutines that already hold (or are
	// about to take) mu, and a clock behind that same lock would either
	// deadlock or race. One clock behind one seam is also the point: the round
	// this supersedes derived the window from an injected clock and then handed
	// the result to context.WithDeadline, which measures against the real
	// monotonic clock, so every attempt under a fake clock either expired
	// instantly or never — which is why nothing about the window could be
	// tested at all.
	clock atomic.Pointer[sessionShimClock]
	// askClock, when set, times the questions of a successor hold instead of the
	// real clock. Nil in every production daemon.
	askClock atomic.Pointer[sessionShimAskClock]
	// batchTimer and keepaliveAfter, when set, stand in for the real timers of an
	// output window and of the orphan keepalive. Nil in every production daemon.
	batchTimer     func() outputBatchTimer
	keepaliveAfter func(time.Duration) <-chan time.Time
	// pendingHolds are released sessions this successor holds but has not
	// adopted; successorHold is the startup hold renewing them. Both guarded
	// by mu. See session_shim_successor_hold.go.
	pendingHolds  map[sessionshim.Identity]sessionShimPendingHold
	successorHold *sessionShimSuccessorHold
	// firstHoldScan is when this daemon first looked for released sessions.
	firstHoldScan time.Time
	// passGenerations are the generations of the controllers this daemon's last
	// startup passes got. Guarded by mu.
	passGenerations map[sessionshim.Identity]shimwire.Generation
	// endedHolds are the shims this daemon has ended while it held them. A
	// record can outlast its shim for a moment, and is not to be held again.
	endedHolds map[shimIncarnation]struct{}
	// unanswered are the sessions the startup pass quarantined because their shim
	// did not answer (session_shim_late.go).
	unanswered []sessionshim.Record
	// holdExchanges counts hold exchanges in flight. Production never reads
	// it; a test driving a fake clock holds time still while one runs, so a
	// slow socket round trip cannot age a fake deadline past it.
	holdExchanges atomic.Int32
	// holdScanned is set once the startup scan has placed its holds (or
	// found nothing to hold). Like holdExchanges it is read only by tests
	// driving a fake clock: simulated time must not move between a
	// successor's launch and its holds, as no real time passes there.
	holdScanned atomic.Bool
	// adoptingHeld is set from the final hold recheck until the hold is
	// released — the adoption pass over held sessions. Like holdExchanges it
	// is read only by tests driving a fake clock.
	adoptingHeld atomic.Bool
	// readinessAttempts counts startup readiness attempts in flight, from before
	// each arms its cap on the clock. Like holdExchanges it is read only by
	// tests driving a fake clock.
	readinessAttempts atomic.Int32
	// readinessJitter, when set, replaces the random jitter on the startup
	// readiness backoff. Nil in every production daemon.
	readinessJitter func(time.Duration) time.Duration
	// keepalives counts the orphan-clock extensions this daemon has had
	// honoured per lineage during a re-adoption window. It is bookkeeping the
	// window itself does not read: without it, "the daemon extended the shim's
	// clock" is a claim no test and no operator can check.
	keepalives map[sessionshim.Identity]sessionShimKeepaliveState
	registry   *sessionshim.Registry
	// openedRegistryDirs are the registry directories this daemon has opened,
	// including those a later configuration replaced.
	openedRegistryDirs []string

	adopted     map[sessionshim.Identity]adoptedShim
	launching   map[sessionshim.Identity]launchingShim
	quarantined []sessionshim.QuarantinedSession
	tombstoned  []sessionshim.Tombstone
	// reportingTerminal marks incarnations whose durable terminal handoff is in
	// flight, already committed, or cooling off after a refusal, so the
	// reconcile's many call sites cannot double-report one tombstone and a
	// polling caller cannot amplify one refusal into a burst of commits.
	reportingTerminal map[shimIncarnation]sessionShimTerminalReport
	// absenceProofs retains the unobservability observation this daemon already
	// made for an incarnation whose discovery record it has since withdrawn, so
	// a refused report retries without re-probing. The DURABLE copy of the same
	// fact is the registry's absence sidecar, which is what makes the retry
	// survive a restart — see session_shim_absent_attestation_producer.go.
	absenceProofs map[shimIncarnation]sessionShimAbsenceProof
	// afterFirstAbsenceObservation, when set, runs between the two separated
	// readings the absence probe requires. Nil in every production daemon: it
	// exists so a test can make a process come back, or its record change,
	// inside the exact window the probe is there to catch. Set once, under mu,
	// before the pass that reads it.
	afterFirstAbsenceObservation func(shimIncarnation)
	// absenceLiveness, when set, replaces the OS-backed reading of a recorded
	// process identity in the absence probe. Nil in every production daemon: it
	// exists so a test can script the misreads the probe is built to survive —
	// a reading that ERRORS, and a live process that reads gone once and alive
	// on the re-read — neither of which can be produced from the real process
	// table (darwin folds four errnos onto "no such process" internally, and a
	// hidepid/namespace ENOENT needs a host this test does not have). It is the
	// same seam, for the same reason, as launchProcess above. Set once, under
	// mu, before the pass that reads it.
	absenceLiveness func(sessionshim.ProcessIdentity) (bool, error)
	// afterTombstoneFetch, when set, runs in a reconcile pass between its
	// tombstone read and its claim. Nil in every production daemon: it exists so
	// a test can hold passes inside the exact window a loaded runner opens on
	// its own — the one in which the owner finishes, disposes the proof and
	// forgets the mark while another pass still holds the tombstone it fetched.
	// Set once, under mu, before the passes that read it start.
	afterTombstoneFetch func(shimIncarnation)
	// afterAmbiguousLaunchDischarge, when set, runs as the LAST statement of the
	// detached discharge started by releaseAmbiguousLaunchSessionShim, reporting
	// whether the lineage's recovery obligation was discharged inside the bound.
	// Nil in every production daemon: it exists so a test can join a goroutine
	// that is deliberately off the accept path, without waiting on the whole
	// consumer WaitGroup (which also joins long-lived per-session consumers and
	// would therefore never return mid-test). Set once, before the launch that
	// arms it.
	afterAmbiguousLaunchDischarge func(sessionshim.Identity, bool)
	// launchProcess, when set, replaces the OS-backed control the discovery wait
	// uses to ask whether a freshly launched worker is still alive and to stop it
	// when the wait abandons it. Nil in every production daemon: it exists so a
	// test can script a process's liveness deterministically, or observe the pid
	// a real launch spawned — which is otherwise unobservable, because
	// startShimProcess releases the process handle by design. Set once, under mu,
	// before the launch that reads it.
	launchProcess func(sessionshim.ProcessIdentity) shimLaunchProcess
	// discoveryClock is a test seam for the clock the discovery wait measures its
	// liveness and workspace-preparation bounds on. Nil uses time.Now.
	discoveryClock func() time.Time
	// reconcileAfter is a test seam for the timer between two reconciliation
	// attempts. Nil uses a real timer.
	reconcileAfter func(time.Duration) <-chan time.Time
	// relayDrainClock is a test seam for the clock the startup pass bounds and
	// spaces its relay re-dials on. Nil uses real time.
	relayDrainClock *sessionShimRelayDrainClock
	fence           *sessionshim.Fence
	fences          map[string]sessionshim.Fence
	fenceRequests   map[string]sessionshim.FenceRequest
	// forwarded is the highest output sequence this daemon durably forwarded per
	// session — the resume point a LATER adoption asks the shim to replay from
	// (§D5). The daemon records only this; it never allocates sequence.
	forwarded map[sessionshim.Identity]uint64
	// correlations survive a controller disconnect so the later exact tombstone
	// callback still receives the same opaque durable adoption receipt.
	correlations       map[shimIncarnation]sessionShimAdoptionCorrelation
	quarantinedDetails map[shimIncarnation]sessionDetailLease
	batchReceipts      map[string]SessionShimAdoptionBatchReceipt
	credentialReceipts map[string]SessionShimScopeCredentialReceipt
	// declaringComposition is set only while a deferred composition install is
	// performing the ONE refresh that first presents its attestation. That
	// refresh's receipt is the scope's founding authority, so it has nothing
	// retained to be checked against; every other refresh does, and is.
	declaringComposition bool
	// pendingHeartbeatAcks binds every dynamically published scope to the exact
	// adoption revision whose first server-echoed heartbeat must be observed
	// before local capacity, poll, claim, and spawn admission reopen. A later
	// same-scope revision supersedes the older pending acknowledgement.
	pendingHeartbeatAcks map[string]string
	// stagingSnapshots marks the one mandatory emitting snapshot call before it
	// reaches the ordered event consumer. pendingSnapshots retains the exact event
	// until carrier_active returns its durable ack; activationGates backpressure
	// every later event without advancing forwarded or shim Heartbeat.
	stagingSnapshots map[sessionshim.Identity]bool
	pendingSnapshots map[sessionshim.Identity]sessionshim.ControllerEvent
	activationGates  map[sessionshim.Identity]*shimAdoptionGate
	// restart is the one controller-local planned-restart authorization. It is
	// deliberately memory-only: a replacement controller resolves adoption from
	// authenticated live correlations and never inherits this old controller's
	// stop permission. The separate audit file records state but is never read as
	// recovery authority.
	restart *restartPreparation
	// acceptanceRefusals and acceptanceQuarantines are populated only through
	// the dormant, bearer-authenticated installed-artifact acceptance control.
	// They never derive authority from request data: a quarantine is admitted
	// only after a live registry record is matched to an already-adopted
	// lifecycle, and a refusal can affect only that exact lifecycle.
	acceptanceRefusals   map[sessionshim.Identity]acceptanceRefusalState
	acceptanceQuarantine map[shimIncarnation]sessionshim.ProcessIdentity
	// ambiguityCycles counts each lineage's CONSECUTIVE controller-stream exits
	// on an exhausted durable-acknowledgement ambiguity bound. A successful
	// re-adoption hands back a fresh controller with a fresh bound, so without
	// this the retry a slow durable side is owed would never end; see
	// maxConsecutiveDurableAckAmbiguityCycles. Any other ending, and the
	// withdrawal itself, clears the entry.
	ambiguityCycles map[sessionshim.Identity]int
	// reconciling marks scopes with one commit-outcome reconciliation pass in
	// flight, so concurrent triggers (an ambiguous commit and the
	// revision-stale beat it causes) arm exactly one bounded loop.
	// reconcileStop is closed when the daemon releases its shims; a
	// reconciliation loop parked in backoff exits on it instead of outliving
	// the daemon. Protected by mu; the channel itself is assigned once.
	reconciling          map[string]bool
	reconcileRefusalNext map[string]time.Time
	reconcileStop        chan struct{}
	reconcileStopped     bool
	// reconverging is the live, operator-visible condition for a scope whose
	// reconciliation keeps re-arming against a control plane that reports a
	// further advanced revision. A host stuck here is serving correctly but is
	// not converging, which is invisible from every other status field.
	reconverging map[string]sessionShimReconvergenceState
	// restartStateWriter and restartID are package-private test seams. Production
	// uses the atomic secret-free state writer and crypto/rand identifier.
	restartStateWriter func(restartPreparationAudit) error
	restartID          func() (string, error)
	restartNow         func() time.Time
	// wg joins the per-session event consumers so shutdown cannot race one that
	// is still writing bookkeeping.
	wg sync.WaitGroup
	// Recovery has a shorter lifetime than terminal reconciliation: Stop cancels
	// it at drain admission, while terminal reconciliation runs until release.
	recoveryCtx    context.Context
	recoveryCancel context.CancelFunc
	// test-only barriers for exact controller-consumer/recovery ordering.
	afterReleaseShimIfLive       func()
	beforeQuarantineShim         func()
	transportRecoveryAttemptHook func()
	// adoptionComplete records that the §D4 pass ran to completion. Capacity and
	// readiness read it: a daemon that has NOT finished adopting must not
	// advertise, because it does not yet know what is occupied.
	adoptionComplete bool
	// adoptionCompletedAtUnixNano is the completion observation for the current
	// controller's §D4 pass. Zero means adoption is disabled or did not complete.
	adoptionCompletedAtUnixNano int64
	// carrierActivationComplete is distinct from adoptionComplete and means the
	// exact remote carrier_active receipt/cursor set resolved. Local control
	// authority remains held until each changed scope's later exact heartbeat
	// invokes OnCarrierActivationAcknowledged.
	carrierActivationComplete bool
	// recoveryClaims and recoveryRetries say who owns each session's recovery;
	// see session_shim_recovery_owner.go.
	recoveryClaims  map[sessionshim.Identity]*sessionShimRecoveryClaim
	recoveryRetries map[sessionshim.Identity]*sessionShimRecoveryRetry
	// startupFailures are sessions whose carrier the startup pass could not
	// activate and whose controllers stay attached until the setup is over;
	// startupRepairs bounds their recovery after that. Protected by mu. See
	// session_shim_startup_activation.go.
	startupFailures map[*sessionshim.Controller]*startupActivationFailure
	startupRepairs  map[shimIncarnation]time.Time
	// guardedLogs are the log files a startup pass already guards, so a second
	// pass does not start a second guard. Protected by mu.
	guardedLogs map[string]struct{}
	// setupPending, while set, is the setup an embedder announced and has
	// neither installed nor abandoned. Protected by mu. See session_shim_setup.go.
	setupPending *sessionShimAnnouncedSetup
	// setupClosed records that the announced setup succeeded or was abandoned.
	// Protected by mu.
	setupClosed bool
	// uninstalledCarriers are activated carriers a failed setup let go of and
	// the embedder has not been told about yet. Protected by mu.
	uninstalledCarriers []sessionshim.Identity
}

// guardAdoptedShimLogLocked guards an adopted shim's log file until it is
// removed. Callers hold mu.
func (s *sessionShimState) guardAdoptedShimLogLocked(path string) {
	if _, running := s.guardedLogs[path]; running {
		return
	}
	s.guardedLogs[path] = struct{}{}
	go func() {
		runShimChildLogGuard(path)
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.guardedLogs, path)
	}()
}

// clearFailedActivationLocked records that an incarnation's carrier is active
// after all. Callers hold mu.
func (s *sessionShimState) clearFailedActivationLocked(incarnation shimIncarnation) {
	delete(s.failedActivations, incarnation)
	delete(s.startupRepairs, incarnation)
}

// activationFailureRecoverableLocked reports whether every publication failure
// behind the latch is a recoverable activation refusal. Callers hold mu.
func (s *sessionShimState) activationFailureRecoverableLocked() bool {
	return s.activationFailureRecoveryArmed && !s.unclassifiedPublicationFailure
}

// carrierHeld is the bind state this daemon reports: the recorded binding, for
// as long as the exact controller it was made on is still connected. The stream
// can close well before its consumer gets to record the loss, for one when that
// consumer is what stalled. An entry whose terminal observation has arrived
// keeps its recorded state, since there is nothing left to replace.
func (e adoptedShim) carrierHeld() bool {
	return e.carrierBound && (e.terminal || e.controller == nil || !e.controller.Closed())
}

func newSessionShimState() *sessionShimState {
	recoveryCtx, recoveryCancel := context.WithCancel(context.Background())
	return &sessionShimState{
		adopted:              make(map[sessionshim.Identity]adoptedShim),
		launching:            make(map[sessionshim.Identity]launchingShim),
		keepalives:           make(map[sessionshim.Identity]sessionShimKeepaliveState),
		recoveryClaims:       make(map[sessionshim.Identity]*sessionShimRecoveryClaim),
		recoveryRetries:      make(map[sessionshim.Identity]*sessionShimRecoveryRetry),
		startupFailures:      make(map[*sessionshim.Controller]*startupActivationFailure),
		startupRepairs:       make(map[shimIncarnation]time.Time),
		guardedLogs:          make(map[string]struct{}),
		pendingHolds:         make(map[sessionshim.Identity]sessionShimPendingHold),
		passGenerations:      make(map[sessionshim.Identity]shimwire.Generation),
		endedHolds:           make(map[shimIncarnation]struct{}),
		forwarded:            make(map[sessionshim.Identity]uint64),
		correlations:         make(map[shimIncarnation]sessionShimAdoptionCorrelation),
		reportingTerminal:    make(map[shimIncarnation]sessionShimTerminalReport),
		absenceProofs:        make(map[shimIncarnation]sessionShimAbsenceProof),
		fences:               make(map[string]sessionshim.Fence),
		fenceRequests:        make(map[string]sessionshim.FenceRequest),
		batchReceipts:        make(map[string]SessionShimAdoptionBatchReceipt),
		credentialReceipts:   make(map[string]SessionShimScopeCredentialReceipt),
		failedActivations:    make(map[shimIncarnation]struct{}),
		pendingHeartbeatAcks: make(map[string]string),
		stagingSnapshots:     make(map[sessionshim.Identity]bool),
		pendingSnapshots:     make(map[sessionshim.Identity]sessionshim.ControllerEvent),
		activationGates:      make(map[sessionshim.Identity]*shimAdoptionGate),
		acceptanceRefusals:   make(map[sessionshim.Identity]acceptanceRefusalState),
		acceptanceQuarantine: make(map[shimIncarnation]sessionshim.ProcessIdentity),
		ambiguityCycles:      make(map[sessionshim.Identity]int),
		reconciling:          make(map[string]bool),
		reconcileRefusalNext: make(map[string]time.Time),
		reconcileStop:        make(chan struct{}),
		recoveryCtx:          recoveryCtx,
		recoveryCancel:       recoveryCancel,
	}
}

// stopRecovery ends this state's automatic recovery lifetime. Terminal
// reconciliation retains its separate lifetime until final shim release.
func (s *sessionShimState) stopRecovery() {
	s.recoveryCancel()
}

// sessionShimKeepaliveState is one lineage's keepalive bookkeeping for the
// current re-adoption window: how many extensions the shim honoured, how many
// consecutive refusals have followed the last honoured one, and the deadline
// that one re-armed to.
type sessionShimKeepaliveState struct {
	extensions           int
	refusals             int
	lastDeadlineUnixNano int64
}

// sessionShimClock is the one injectable clock the session-shim paths use. Both
// fields are always set together: a now without a matching wait is exactly the
// two-clock split this seam exists to prevent.
type sessionShimClock struct {
	now   func() time.Time
	after func(time.Duration) <-chan time.Time
}

// setSessionShimClock installs an injected clock. It is called from tests only,
// before the goroutines that read it start.
func (s *sessionShimState) setSessionShimClock(now func() time.Time, after func(time.Duration) <-chan time.Time) {
	s.clock.Store(&sessionShimClock{now: now, after: after})
}

// sessionShimAskClock is the injectable clock of the questions a successor hold
// asks its shims. It is apart from sessionShimClock: the answers come from real
// processes, also when a test advances the retry loops by hand.
type sessionShimAskClock struct {
	// pause stands in for time.After between two answers.
	pause func(time.Duration) <-chan time.Time
	// limit stands in for context.WithTimeout around one question.
	limit func(context.Context, time.Duration) (context.Context, context.CancelFunc)
}

// askPause waits for the next answer of several shims.
func (s *sessionShimState) askPause(wait time.Duration) <-chan time.Time {
	if clock := s.askClock.Load(); clock != nil {
		return clock.pause(wait)
	}
	return time.After(wait)
}

// askLimit bounds one question to a shim.
func (s *sessionShimState) askLimit(ctx context.Context) (context.Context, context.CancelFunc) {
	if clock := s.askClock.Load(); clock != nil {
		return clock.limit(ctx, sessionshim.DefaultKeepAliveTimeout)
	}
	return context.WithTimeout(ctx, sessionshim.DefaultKeepAliveTimeout)
}

// askTimeout is the bound of one exchange inside a question. An injected clock
// ends the question itself.
func (s *sessionShimState) askTimeout() time.Duration {
	if s.askClock.Load() != nil {
		return 24 * time.Hour
	}
	return sessionshim.DefaultKeepAliveTimeout
}

// setDeclaringComposition arms (or disarms) the founding-declaration window
// for a deferred composition install. See declaringComposition.
func (s *sessionShimState) setDeclaringComposition(declaring bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.declaringComposition = declaring
}

func shimIncarnationFor(evidence SessionShimAdoptionEvidence) shimIncarnation {
	return shimIncarnation{
		identity:     evidence.Identity,
		shimID:       evidence.ShimID,
		processEpoch: evidence.ProcessEpoch,
	}
}

// sessionShimConfig returns the effective configuration.
//
// It reads the CURRENT identity generation rather than a value snapshotted at
// New, which is what lets a composition installed after startup take effect for
// every caller at once (see session_shim_composition.go).
func (d *Daemon) sessionShimConfig() SessionShimConfig {
	return resolveSessionShimConfig(*d.shimIdentity().config)
}

// resolveSessionShimConfig fills the defaults of one configuration.
func resolveSessionShimConfig(cfg SessionShimConfig) SessionShimConfig {
	if cfg.RegistryDir == "" {
		cfg.RegistryDir = defaultShimRegistryDir()
	}
	if cfg.Orphan.Deadline == 0 {
		policy := sessionshim.DefaultOrphanPolicy()
		policy.ExternalReleaseThreshold = cfg.Orphan.ExternalReleaseThreshold
		preferred := policy.Deadline
		if operator, ok := operatorOrphanDeadline(); ok {
			preferred = operator
		}
		// The default (and the operator's value) is what this host WANTS. What
		// it may actually take is bounded by whatever external release threshold
		// the composition declared: §D8 rejects a violating policy at startup
		// and prevents session admission, so handing a standalone-sized default
		// to a composed deployment would bring the host up refusing everything.
		policy.Deadline = sessionShimOrphanDeadlineUnderExternalRelease(policy, preferred)
		if policy.Deadline < preferred {
			slog.Debug("session shim: orphan deadline reduced to fit the declared external release threshold",
				"preferred", preferred, "deadline", policy.Deadline,
				"externalReleaseThreshold", policy.ExternalReleaseThreshold)
		}
		cfg.Orphan = policy
	}
	return cfg
}

// operatorOrphanDeadline reads the §D8 orphan deadline an operator set on this
// installed host, in milliseconds.
//
// The knob already exists on the launch contract this daemon writes into every
// shim's environment; reading the same key here is what makes it settable from
// outside the embedder's source, which is where an operator actually is when a
// deployment's grace turns out to be wrong. An embedder that configures
// OrphanPolicy.Deadline explicitly still wins — this only fills the default —
// and an unreadable or non-positive value is ignored rather than obeyed, since
// OrphanPolicy.Validate would refuse a daemon that took it literally.
func operatorOrphanDeadline() (time.Duration, bool) {
	raw, ok := os.LookupEnv(sessionshim.EnvOrphanDeadlineMS)
	if !ok || raw == "" {
		return 0, false
	}
	millis, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || millis <= 0 {
		slog.Warn("session shim: ignoring an unreadable operator orphan deadline",
			"env", sessionshim.EnvOrphanDeadlineMS, "value", raw)
		return 0, false
	}
	return time.Duration(millis) * time.Millisecond, true
}

// defaultShimOrgID is the organization identity a standalone OSS daemon uses.
const defaultShimOrgID = "local"

// orgID returns the effective organization half of every lifecycle identity.
func (c SessionShimConfig) orgID() string {
	if c.OrgID == "" {
		return defaultShimOrgID
	}
	return c.OrgID
}

// orgIDForSession resolves the organization half of one lifecycle identity.
// The per-session value is authoritative when present; OrgID remains the
// source-compatible standalone/legacy fallback.
func (c SessionShimConfig) orgIDForSession(spec SessionSpec) string {
	if spec.OrganizationID != "" {
		return spec.OrganizationID
	}
	return c.orgID()
}

// sessionResumeKey reads the non-secret native resume locator for the local
// status endpoint and org-scoped resume lookup. When organizationID is
// non-empty, only that exact organization is queried; it never falls back to
// the default org or scans other tenants by session id alone.
func (d *Daemon) sessionResumeKey(sessionID, organizationID string) (*sessionshim.ResumeKey, bool) {
	if sessionID == "" {
		return nil, false
	}
	registry, err := d.sessionShimRegistry()
	if err != nil {
		return nil, false
	}
	orgID := strings.TrimSpace(organizationID)
	if orgID == "" {
		orgID = d.sessionShimConfig().orgID()
	}
	record, err := registry.Get(sessionshim.Identity{OrgID: orgID, SessionID: sessionID})
	if err != nil || record.ResumeKey == nil {
		return nil, false
	}
	key := *record.ResumeKey
	return &key, true
}

// SessionShimReadoptionPolicy bounds how a daemon re-adopts a live shim whose
// controller stream ended without a terminal observation.
//
// The loss the policy exists for is the CARRIER's, not the shim's: a composing
// relay restarts, every durable append fails, the daemon closes its controller
// — and the shim, its harness, and its discovery record are all still there.
// Quarantining that lineage at once leaves it to the shim's orphan deadline,
// which is the very outcome §D8 reserves for a daemon that never came back.
// Re-adopting runs the exact pipeline the startup pass runs (dial, prepare,
// durable adoption, complete batch, carrier activation), so a lineage that is
// re-adopted stays adopted and the shim disarms its own orphan clock; only a
// lineage that cannot be re-adopted inside the bound is quarantined.
//
// There are two modes, and which one a deployment gets is its own choice
// (§D8, amendment 2026-09-03). The ZERO value is fixed-attempt mode, so an
// upgrade changes nothing until an embedder opts in.
//
// ReadoptionFixedAttempts is the 2026-09-02 behaviour and the one the doc on
// DefaultSessionShimReadoptionPolicy walks through: bounded attempts whose
// whole window — every attempt AND every backoff between them — ends strictly
// inside the shim's resolved orphan deadline, because the shim's clock starts
// the moment the controller stream ends and only a Welcome it accepts disarms
// it. Each attempt is bounded by AttemptTimeout rather than by the dynamic
// publication timeout (four callback timeouts, thirty seconds each in a
// composed deployment, so 120 s per attempt and a worst case of 3 × 120 s +
// 15 s of backoff = 375 s — several times any deadline a composing deployment
// resolves to). The deadline it is held to is whatever sessionShimConfig
// resolves: the standalone default is fifteen minutes; a composing deployment
// that declares an external release threshold and leaves Orphan.Deadline zero
// gets sessionShimOrphanDeadlineUnderExternalRelease's derivation — a
// three-minute threshold yields 3m − 5s − 30s − 30s = 115 s. The default
// fixed-attempt window is pinned strictly below both 90 s and 115 s in
// session_shim_readopt_test.go.
//
// ReadoptionLineageLive drops that containment on purpose. A carrier can be
// gone for longer than any orphan deadline a deployment would ever want to
// set, and reaping a healthy harness because a relay took four minutes to come
// back is the failure this mode exists to remove. In this mode the daemon
// retries with exponential backoff capped at BackoffCap for Window — which MAY
// exceed the resolved orphan deadline — for exactly as long as it can still
// SEE the lineage: the discovery record's incarnation is live, no tombstone
// exists, and the embedder's LineageLive predicate (SessionShimConfig.
// LineageLive) still says this daemon holds it. Because the window may outlast
// the shim's own deadline, the daemon carries a matching obligation: it sends
// the shim a periodic orphan keepalive (sessionshim.KeepAlive) that re-arms
// the shim's deadline for one further interval. A shim that stops answering
// that keepalive — or that this daemon can no longer observe — is back on its
// ordinary orphan deadline immediately, which is exactly the outcome the mode
// is willing to accept: the daemon never asks a shim it cannot see to stay
// alive. Window exhaustion with a live shim withdraws the lineage under a
// reason distinct from the dead-shim path, so an operator can tell a carrier
// that never came back from a harness that died, and
// SessionShimConfig.OnReadoptionWindowExhausted fires first, while the lineage
// is still adopted, so a composition that wants its own disposition gets it
// before the withdrawal rather than instead of it.
//
// There is deliberately no "keep it adopted" post-window option, and the
// corpus says so: ADR-2026-09-03-readoption-exhaustion-withdraws amends rule 8
// to make the withdrawal unconditional with the notification first. The
// keepalive stops when the window does, so a retained lineage's shim reaps on
// its own deadline within minutes and writes a tombstone that nothing consumes
// — the tombstone reconciler iterates the QUARANTINED set — leaving the daemon
// reporting an adopted lineage whose shim is gone, holding its capacity
// forever. That is a false complete-snapshot and a permanent capacity leak.
//
// Continuing is not keeping. SessionShimConfig.ReadoptionHeldPastWindow lets a
// composing layer that holds a lineage without an external release bound — an
// interactive session nobody asked to stop — start another window instead of
// exhausting this one (amendment 2026-10-21). In fixed-attempt mode the same
// predicate holds the lineage past its spent budget instead, with the
// keepalive running and capped backoff. The keepalive, the liveness
// gate, and the attempts all keep running, so the lineage is still under the
// same observation that would withdraw it the instant any of them fails; it is
// never an adopted entry nothing is watching.
//
// Attempts is read only in fixed mode; Window and KeepaliveInterval only in
// lineage-live mode. BackoffCap ceilings the doubling wherever the daemon
// retries past its initial bound: throughout a lineage-live window, and in a
// fixed-attempt hold past its budget (see
// DefaultSessionShimReadoptionBackoffCap). Validate refuses the combinations
// that would make one policy answer two ways, and it is checked when the
// configuration is installed, not when a fault arrives.
type SessionShimReadoptionPolicy struct {
	// Mode selects the bound. The zero value, ReadoptionFixedAttempts, is the
	// pre-existing behaviour.
	Mode SessionShimReadoptionMode
	// Disabled keeps the pre-existing disposition: no re-dial, immediate
	// quarantine. It is a separate flag so the zero policy means "default".
	Disabled bool
	// Attempts is how many re-adoptions are tried before quarantining in
	// ReadoptionFixedAttempts mode. Zero uses
	// defaultSessionShimReadoptionAttempts. Validate refuses a non-zero value
	// in ReadoptionLineageLive mode, where nothing reads it.
	Attempts int
	// Backoff is the delay before the second attempt; each later attempt
	// doubles it, capped at BackoffCap in lineage-live mode and in a
	// fixed-attempt hold past its budget. Zero uses
	// defaultSessionShimReadoptionBackoff.
	Backoff time.Duration
	// AttemptTimeout bounds ONE attempt end to end — dial, prepare, durable
	// adoption, complete batch, carrier activation. It is the number that
	// makes the fixed-mode window provable: without it an attempt runs under
	// the dynamic publication timeout, which is sized for a launch, not for a
	// shim whose orphan clock is already running. Zero uses
	// defaultSessionShimReadoptionAttemptTimeout. The dynamic publication
	// timeout still applies when it is the smaller of the two.
	AttemptTimeout time.Duration
	// Window is how long ReadoptionLineageLive keeps retrying while the shim
	// stays observable. Zero uses defaultSessionShimReadoptionWindow (10 min).
	// Validate refuses a non-zero value in fixed mode.
	Window time.Duration
	// BackoffCap ceilings the doubling in lineage-live mode and in a
	// fixed-attempt hold past its budget. Zero uses
	// DefaultSessionShimReadoptionBackoffCap (30 s). In fixed mode it is read
	// only by the hold (SessionShimConfig.ReadoptionHeldPastWindow); the
	// initial attempt budget keeps its uncapped doubling, and a zero value
	// stays zero after resolution so the default fixed window is unchanged.
	BackoffCap time.Duration
	// KeepaliveInterval is how often the daemon extends the shim's orphan
	// clock during a lineage-live window. Zero derives it from the resolved
	// orphan deadline (a third of it, floored at
	// minSessionShimKeepaliveInterval), which is what keeps the obligation
	// correct when a deployment changes its deadline and forgets this field.
	// Validate refuses a non-zero value in fixed mode.
	KeepaliveInterval time.Duration
	// AbandonedPreparationReserve is the part of each attempt's timeout kept for
	// SessionShimConfig.OnAdoptionPreparationAbandoned: the time the hook is
	// guaranteed even after an attempt that used everything else. The attempt
	// itself has that much less, so AttemptTimeout should cover both. An embedder
	// whose cleanup needs a full callback sets this to its CallbackTimeout.
	//
	// Zero uses a quarter of the effective attempt timeout, at most
	// defaultMaxSessionShimAbandonedPreparationReserve (2 s). The effective
	// timeout is AttemptTimeout, or four CallbackTimeouts when that is smaller.
	// A configured value is used exactly as given: startup is refused when it is
	// not below the effective attempt timeout, which would leave the attempt no
	// time, or when it exceeds CallbackTimeout, which bounds the hook anyway.
	// Without the hook nothing is reserved, but the value is still checked.
	AbandonedPreparationReserve time.Duration
}

// SessionShimReadoptionMode selects which bound a re-adoption policy runs
// under. The zero value is the pre-existing fixed-attempt behaviour, so an
// upgrade is inert until a composing deployment opts in (§D8, amendment
// 2026-09-03).
type SessionShimReadoptionMode uint8

const (
	// ReadoptionFixedAttempts bounds re-adoption by a fixed attempt count
	// whose worst case is strictly inside the resolved orphan deadline.
	ReadoptionFixedAttempts SessionShimReadoptionMode = iota
	// ReadoptionLineageLive bounds re-adoption by a window that may exceed the
	// orphan deadline, held open only while the daemon still observes the shim
	// alive and holding the lineage, and paid for with a periodic keepalive.
	ReadoptionLineageLive
)

// String names the mode for logs and diagnostics.
func (m SessionShimReadoptionMode) String() string {
	switch m {
	case ReadoptionFixedAttempts:
		return "fixed_attempts"
	case ReadoptionLineageLive:
		return "lineage_live"
	default:
		return "unknown"
	}
}

// ErrSessionShimReadoptionPolicy reports a re-adoption policy whose fields
// contradict its mode. It is returned when the configuration is INSTALLED, not
// when a carrier fault arrives: a policy that silently loses re-adoption is
// discovered during the incident it was configured to survive.
var ErrSessionShimReadoptionPolicy = errors.New("session shim: invalid re-adoption policy")

// ErrSessionShimLineageReleased reports a decisive, authenticated control-plane
// answer that the lineage is released or ended. It is the one OnAdoption
// refusal that ends a held lineage at once: unlike timeouts, 5xx, connection
// refused, or relay draining — all of which carry no fact about the lineage —
// a released answer is positive evidence the session should end, so the hold
// withdraws rather than retries. An embedder returns it (wrapped with %w) from
// OnAdoption or OnAdoptionV2 when the control plane authoritatively answers
// released or ended for this lineage.
var ErrSessionShimLineageReleased = errors.New("session shim: lineage released by the control plane")

// ErrSessionShimCredentialExpired reports that a credential the hold may not
// extend has expired on its own schedule. A hold never grants anything new
// and never extends credential lifetime: an expired credential ends the hold
// even when the shim is still observable and the composing layer still holds
// the lineage.
var ErrSessionShimCredentialExpired = errors.New("session shim: credential expired")

// Validate refuses a policy whose fields belong to a mode it is not in.
//
// The combination this exists for is {ReadoptionFixedAttempts, Window: 5m}:
// nothing rejected it before, the loop ran a five-minute window, WorstCaseWindow
// answered sixty seconds, and the re-entry guard therefore admitted a fresh
// window every minute. One policy, three answers. Refusing it here — at config
// load — is the only place that costs nobody an incident.
func (p SessionShimReadoptionPolicy) Validate() error {
	if p.Attempts < 0 || p.Backoff < 0 || p.AttemptTimeout < 0 ||
		p.Window < 0 || p.BackoffCap < 0 || p.KeepaliveInterval < 0 || p.AbandonedPreparationReserve < 0 {
		return fmt.Errorf("%w: no field may be negative (%+v)", ErrSessionShimReadoptionPolicy, p)
	}
	switch p.Mode {
	case ReadoptionFixedAttempts:
		if p.Window > 0 {
			return fmt.Errorf("%w: Window=%s is meaningless in %s mode; set Mode: ReadoptionLineageLive to use it",
				ErrSessionShimReadoptionPolicy, p.Window, p.Mode)
		}
		// BackoffCap is accepted: it ceilings the fixed-attempt hold past
		// its budget. KeepaliveInterval stays refused here; the hold derives
		// its interval from the orphan deadline.
		if p.KeepaliveInterval > 0 {
			return fmt.Errorf("%w: KeepaliveInterval=%s is meaningless in %s mode",
				ErrSessionShimReadoptionPolicy, p.KeepaliveInterval, p.Mode)
		}
	case ReadoptionLineageLive:
		if p.Attempts > 0 {
			return fmt.Errorf("%w: Attempts=%d is unread in %s mode; the window is the bound",
				ErrSessionShimReadoptionPolicy, p.Attempts, p.Mode)
		}
	default:
		return fmt.Errorf("%w: unknown mode %d", ErrSessionShimReadoptionPolicy, p.Mode)
	}
	return nil
}

const (
	defaultSessionShimReadoptionAttempts       = 3
	defaultSessionShimReadoptionBackoff        = 5 * time.Second
	defaultSessionShimReadoptionAttemptTimeout = 15 * time.Second
	defaultSessionShimReadoptionWindow         = 10 * time.Minute
	defaultSessionShimReadoptionBackoffCap     = DefaultSessionShimReadoptionBackoffCap
	// defaultMaxSessionShimAbandonedPreparationReserve caps the reserve derived
	// for a policy that leaves AbandonedPreparationReserve zero. It never caps a
	// configured one.
	defaultMaxSessionShimAbandonedPreparationReserve = 2 * time.Second
	// sessionShimKeepaliveDeadlineDivisor derives the keepalive interval from
	// the resolved orphan deadline. Three gives two whole missed keepalives of
	// slack before a shim that is still answering would reap itself, which is
	// what makes a single lost exchange a retry rather than an incident.
	sessionShimKeepaliveDeadlineDivisor = 3
	// minSessionShimKeepaliveInterval floors the keepalive interval — the
	// derived one AND a configured one — so neither a deployment with a very
	// short deadline nor one that simply asked for a small number turns the
	// keepalive into a busy loop against its own shim, and against the
	// embedder's LineageLive predicate with it.
	minSessionShimKeepaliveInterval = 250 * time.Millisecond
	// sessionShimKeepaliveRetryInterval is how long a window waits before
	// trying again while NOTHING has been honoured yet. The one benign reason
	// for that is a race the shim resolves in milliseconds — it arms its orphan
	// clock from its own serve-loop teardown — and spending a whole keepalive
	// interval discovering it would waste most of a short deadline.
	sessionShimKeepaliveRetryInterval = 20 * time.Millisecond
	// sessionShimReadoptionWindowExhaustedDetail is the quarantine detail that
	// makes "the carrier never came back" distinguishable from "the shim is
	// gone". Both are socket_unreachable — the closed reason registry is not
	// this change's to extend — and the amendment asks only that the reason
	// carried alongside it differ.
	sessionShimReadoptionWindowExhaustedDetail = "readoption_window_exhausted: the re-adoption window ended with the shim still observable"
	// sessionShimControllerLostDetail is the dead-shim detail, unchanged from
	// before this amendment: the lineage is no longer observable, or the
	// control plane already holds conflicting adoption evidence.
	sessionShimControllerLostDetail = "controller stream ended before a terminal observation"
	// sessionShimReadoptionAttemptsSpentDetail is a fixed-attempt budget that
	// ran out with nothing having gone wrong that this daemon could name. It is
	// its own sentence because "we stopped trying" and "there was nothing left
	// to try" are different operator-facing facts, and reporting the second for
	// the first is what makes an attempt budget look like a death.
	sessionShimReadoptionAttemptsSpentDetail = "readoption_attempts_spent: the bounded re-adoption attempts ran out with the shim still observable"
	// sessionShimDurableAckCyclesSpentDetail is the third consecutive lineage
	// exit on an exhausted durable-acknowledgement ambiguity bound: the durable
	// side is persistently slow rather than transiently slow, and re-adopting
	// again would only issue more batch commits against the dependency that
	// cannot answer them.
	sessionShimDurableAckCyclesSpentDetail = "durable_ack_cycles_spent: consecutive re-adoptions each ran the durable-acknowledgement ambiguity bound out"
)

// DefaultSessionShimReadoptionBackoffCap is the documented, configurable
// ceiling for the doubling re-adoption backoff (30s). A lineage-live window
// and a fixed-attempt hold past its budget both retry with this cap unless
// SessionShimReadoptionPolicy.BackoffCap overrides it, so re-attachment after
// a long outage waits at most one capped backoff rather than about as long as
// the outage lasted.
const DefaultSessionShimReadoptionBackoffCap = 30 * time.Second

// DefaultSessionShimReadoptionPolicy is the policy a zero value resolves to:
// three attempts of at most fifteen seconds each, the second after a five
// second backoff and the third after a further ten.
//
// Worst case, every attempt runs to its bound:
//
//	attempt 1  starts  0 s, ends ≤ 15 s
//	backoff             5 s            → 20 s
//	attempt 2  starts ≤ 20 s, ends ≤ 35 s
//	backoff            10 s            → 45 s
//	attempt 3  starts ≤ 45 s, ends ≤ 60 s
//
// so the window is 3 × 15 s + (5 s + 10 s) = 60 s: 30 s inside the 90 s the
// one composing deployment known today sets Orphan.Deadline to explicitly,
// and 55 s inside the 115 s that same deployment would instead derive from
// its three-minute external release threshold if it left the field zero —
// room in both for the shim to observe the Welcome. The backoffs follow the
// attempts, not a fixed schedule: an attempt that fails fast simply starts
// the next one sooner.
//
// It stays fixed-attempt after the 2026-09-03 amendment ON PURPOSE: the
// amendment makes lineage-live mode available, not automatic, and a default
// that silently multiplied every deployment's re-adoption bound by ten would
// be the upgrade nobody asked for. A deployment that wants the longer bound
// asks for it with DefaultLineageLiveSessionShimReadoptionPolicy.
func DefaultSessionShimReadoptionPolicy() SessionShimReadoptionPolicy {
	return SessionShimReadoptionPolicy{
		Mode:           ReadoptionFixedAttempts,
		Attempts:       defaultSessionShimReadoptionAttempts,
		Backoff:        defaultSessionShimReadoptionBackoff,
		AttemptTimeout: defaultSessionShimReadoptionAttemptTimeout,
	}
}

// DefaultLineageLiveSessionShimReadoptionPolicy is the opt-in policy of the
// 2026-09-03 amendment: retry for ten minutes with exponential backoff capped
// at thirty seconds, for as long as this daemon can still observe the shim
// alive and holding the lineage, extending the shim's orphan clock throughout.
//
// The window deliberately exceeds every orphan deadline a composing deployment
// resolves. That is the whole point — the deadline bounds a daemon that never
// came back, and a daemon that is visibly still here, still dialling, and still
// sending keepalives is not that daemon. The bound that replaces it is
// observation: the moment this daemon cannot see the lineage, the keepalives
// stop and the shim's own deadline governs again, unextended.
func DefaultLineageLiveSessionShimReadoptionPolicy() SessionShimReadoptionPolicy {
	return SessionShimReadoptionPolicy{
		Mode:           ReadoptionLineageLive,
		Backoff:        defaultSessionShimReadoptionBackoff,
		AttemptTimeout: defaultSessionShimReadoptionAttemptTimeout,
		Window:         defaultSessionShimReadoptionWindow,
		BackoffCap:     defaultSessionShimReadoptionBackoffCap,
	}
}

// readoption returns the effective re-adoption policy: the embedder's policy
// with every zero field resolved to its default, and nothing resolved that the
// policy's own mode does not read.
func (c SessionShimConfig) readoption() SessionShimReadoptionPolicy {
	policy := c.Readoption
	if policy.Backoff <= 0 {
		policy.Backoff = defaultSessionShimReadoptionBackoff
	}
	if policy.AttemptTimeout <= 0 {
		policy.AttemptTimeout = defaultSessionShimReadoptionAttemptTimeout
	}
	switch policy.Mode {
	case ReadoptionLineageLive:
		// Attempts stays zero: the window is the bound, and defaulting a field
		// no code path reads is how a policy comes to disagree with itself.
		if policy.Window <= 0 {
			policy.Window = defaultSessionShimReadoptionWindow
		}
		if policy.BackoffCap <= 0 {
			policy.BackoffCap = defaultSessionShimReadoptionBackoffCap
		}
	default:
		if policy.Attempts <= 0 {
			policy.Attempts = defaultSessionShimReadoptionAttempts
		}
		// No BackoffCap default here: the fixed-attempt initial budget does
		// not read it, so the resolved default fixed policy stays exactly what
		// it was, and the hold past the budget reads the default itself when
		// the resolved value is zero (see sessionShimHoldBackoffCap).
	}
	return policy
}

// sessionShimHoldBackoffCap is the ceiling a re-adoption hold past its
// initial bound doubles its backoff up to: the policy's configured BackoffCap,
// or DefaultSessionShimReadoptionBackoffCap when none is configured. A
// lineage-live policy resolves its cap in readoption(); a fixed-attempt policy
// keeps a zero cap after resolution (its initial budget never reads one), so
// the hold supplies the default here.
func sessionShimHoldBackoffCap(policy SessionShimReadoptionPolicy) time.Duration {
	if policy.BackoffCap > 0 {
		return policy.BackoffCap
	}
	return DefaultSessionShimReadoptionBackoffCap
}

// validateReadoptionAgainstOrphanPolicy refuses the configurations that only
// a policy and its orphan policy TOGETHER can be seen to be wrong — a
// lineage-live window, or a fixed-attempt hold past its budget, whose
// keepalive re-arms the orphan deadline. Validate cannot make these checks: it is a method on the policy
// and neither the orphan deadline nor the composing seams are in scope there.
//
// The first is the §D8 inequality itself. OrphanPolicy.Validate enforces
// `Deadline + TerminationGrace + PropagationMargin < ExternalReleaseThreshold`
// and refuses startup otherwise, because an external component that releases a
// claim while the harness is still running is double execution from a
// configuration change alone. A lineage-live window's keepalive re-arms that
// deadline for as long as the window runs, so the real bound becomes
// `Window + Deadline + grace + margin` — ten minutes past a three-minute
// threshold for the shipped default. The amendment authorizes exactly one thing
// in exchange: the extension continues only "while the daemon observes the shim
// process alive AND still holds the lineage", and "still holds the lineage" is
// the very claim the external releaser would take away. Only LineageLive can
// answer it. A nil predicate means "yes, always" — correct for a standalone
// daemon, which has nothing above it that can release anything, and unsound the
// moment a threshold is declared. So: declare a threshold, wire the predicate.
//
// The second is the keepalive interval against the deadline it has to keep
// re-arming. An interval at or above the deadline lets the shim reap between
// two keepalives, mid-window, which also makes the exhaustion outcome
// unreachable because the incarnation is already gone. The derived interval is
// a third of the deadline; a configured one is held to half, which is the
// loosest value that still leaves one whole missed exchange of slack.
func (c SessionShimConfig) validateReadoptionAgainstOrphanPolicy() error {
	policy := c.readoption()
	if c.ReadoptionHeldPastWindow != nil {
		// A hold past the bound is only meaningful for a bound, and it is only
		// safe while the composing layer can also say it still holds the
		// lineage at all: a standalone daemon's "yes, always" LineageLive would
		// turn a hold into a re-adoption nothing could ever release. In
		// lineage-live mode the bound is the window, which continues in place;
		// in fixed-attempt mode it is the attempt budget, past which the
		// daemon holds with the keepalive running and capped backoff.
		if policy.Disabled || (policy.Mode != ReadoptionLineageLive && policy.Mode != ReadoptionFixedAttempts) {
			return fmt.Errorf("%w: ReadoptionHeldPastWindow holds a %s lineage past its bound and is meaningless in %s mode (disabled=%t)",
				ErrSessionShimReadoptionPolicy, policy.Mode, policy.Mode, policy.Disabled)
		}
		if c.LineageLive == nil {
			return fmt.Errorf("%w: ReadoptionHeldPastWindow requires SessionShimConfig.LineageLive; holding a lineage "+
				"for a lineage nothing above this daemon can release would never end while the shim lives",
				ErrSessionShimReadoptionPolicy)
		}
	}
	if policy.Disabled || (policy.Mode != ReadoptionLineageLive && c.ReadoptionHeldPastWindow == nil) {
		return nil
	}
	if c.Orphan.ExternalReleaseThreshold > 0 && c.LineageLive == nil {
		return fmt.Errorf(
			"%w: %s mode extends the shim's orphan deadline for up to %s, so the time from controller "+
				"loss to a reaped harness becomes %s + %s + %s + %s, which is not strictly less than the "+
				"declared external release threshold %s — an external component could release the claim "+
				"while the harness is still running. The amendment permits the extension only while this "+
				"daemon still holds the lineage, and only SessionShimConfig.LineageLive can answer that, "+
				"so wire it or use %s mode",
			ErrSessionShimReadoptionPolicy, policy.Mode, policy.WorstCaseWindow(),
			policy.WorstCaseWindow(), c.Orphan.Deadline, c.Orphan.TerminationGrace, c.Orphan.PropagationMargin,
			c.Orphan.ExternalReleaseThreshold, ReadoptionFixedAttempts,
		)
	}
	deadline := c.orphanDeadlineOfResolvedConfig()
	// The EFFECTIVE interval, after the floor: a configured value below the
	// floor is paced at the floor, so the floor is what has to fit inside the
	// deadline. Checking the raw field would clear a policy the loop then runs
	// four times slower than the number that was checked.
	if interval := c.readoptionKeepaliveInterval(); interval*2 > deadline {
		return fmt.Errorf(
			"%w: a keepalive interval of %s leaves no slack against the %s orphan deadline it has to "+
				"keep re-arming; the shim would reap between two keepalives and the window's exhaustion "+
				"outcome would be unreachable. Use at most %s, or leave it zero to derive it",
			ErrSessionShimReadoptionPolicy, interval, deadline, deadline/2,
		)
	}
	return nil
}

// orphanDeadlineOfResolvedConfig is the deadline the shims this daemon
// launches are held to.
//
// It REQUIRES an already-resolved config — one that came through
// sessionShimConfig(), which fills Orphan.Deadline in from
// sessionShimOrphanDeadlineUnderExternalRelease when a composing deployment
// declares an external release threshold and leaves the field zero. Both
// callers are on that path. Handed a raw SessionShimConfig it would answer the
// standalone fifteen-minute default for a deployment whose real deadline is
// 115 s, and validate a keepalive interval against a deadline eight times the
// true one — which is the exact failure the validation exists to prevent.
func (c SessionShimConfig) orphanDeadlineOfResolvedConfig() time.Duration {
	if c.Orphan.Deadline > 0 {
		return c.Orphan.Deadline
	}
	return sessionshim.DefaultOrphanDeadline
}

// readoptionKeepaliveInterval is how often a lineage-live window extends the
// shim's orphan clock: the policy's own interval, or a third of the resolved
// orphan deadline when it leaves that to the daemon.
//
// Deriving it from the deadline rather than fixing a number is what keeps the
// obligation correct across a deployment that tightens Orphan.Deadline and
// never revisits this policy — the exact shape of drift that would otherwise
// let a shim reap itself in the middle of a window the daemon believes it is
// holding open.
//
// minSessionShimKeepaliveInterval floors BOTH answers. It used to floor only
// the derived one, which left the configured field as a way past it: a policy
// asking for ten milliseconds paced the loop — and with it the embedder's
// LineageLive predicate — at nearly ninety calls a second, against a shim that
// gains nothing from being asked more often than its own deadline needs. The
// floor is a property of what a keepalive costs, not of who chose the number,
// so it applies to both. A configured value below it is CLAMPED rather than
// refused: it is a number that is too eager, not a configuration that is
// unsafe, and refusing startup over eagerness would be the harsher answer to
// the milder mistake. The clamp says so out loud.
func (c SessionShimConfig) readoptionKeepaliveInterval() time.Duration {
	if configured := c.readoption().KeepaliveInterval; configured > 0 {
		if configured < minSessionShimKeepaliveInterval {
			slog.Warn("session shim: configured keepalive interval is below the floor; clamping",
				"configured", configured, "effective", minSessionShimKeepaliveInterval)
			return minSessionShimKeepaliveInterval
		}
		return configured
	}
	deadline := c.orphanDeadlineOfResolvedConfig()
	if interval := deadline / sessionShimKeepaliveDeadlineDivisor; interval > minSessionShimKeepaliveInterval {
		return interval
	}
	return minSessionShimKeepaliveInterval
}

// readoptionAttemptTimeout bounds one re-adoption attempt: the policy's
// AttemptTimeout, or the dynamic publication timeout when that is smaller.
// The policy can only tighten the pipeline's own bound, never loosen it.
func (c SessionShimConfig) readoptionAttemptTimeout() time.Duration {
	return min(c.readoption().AttemptTimeout, c.adoptionPublicationTimeout())
}

// abandonedPreparationReserve is the part of a re-adoption attempt's timeout
// kept for OnAdoptionPreparationAbandoned, so an attempt that spends everything
// else still ends, hook included, inside the bound WorstCaseWindow counts: the
// policy's AbandonedPreparationReserve, or the documented default. It is zero
// without the hook.
func (c SessionShimConfig) abandonedPreparationReserve() time.Duration {
	if c.OnAdoptionPreparationAbandoned == nil {
		return 0
	}
	if configured := c.Readoption.AbandonedPreparationReserve; configured > 0 {
		return configured
	}
	return min(c.readoptionAttemptTimeout()/4, defaultMaxSessionShimAbandonedPreparationReserve)
}

// validateAbandonedPreparationReserve refuses a configured reserve the attempt
// or the hook could not honour. It is not part of the policy's own Validate
// because the effective attempt timeout and CallbackTimeout are not in scope
// there. A disabled policy is checked too: an operator rebind still runs one
// attempt.
func (c SessionShimConfig) validateAbandonedPreparationReserve() error {
	reserve := c.Readoption.AbandonedPreparationReserve
	if attempt := c.readoptionAttemptTimeout(); reserve >= attempt {
		return fmt.Errorf("%w: AbandonedPreparationReserve=%s leaves no time for the attempt itself; "+
			"it must be below the effective attempt timeout %s",
			ErrSessionShimReadoptionPolicy, reserve, attempt)
	}
	if callback := c.callbackTimeout(); reserve > callback {
		return fmt.Errorf("%w: AbandonedPreparationReserve=%s exceeds the callback timeout %s that bounds "+
			"OnAdoptionPreparationAbandoned, so the hook could never use it",
			ErrSessionShimReadoptionPolicy, reserve, callback)
	}
	return nil
}

// WorstCaseWindow is the longest the policy can keep a lineage between
// controllers, in whichever mode the policy is in. An embedder checks its own
// policy against its own orphan deadline with this before configuring it, so
// it must answer for the bound the loop actually runs — a fixed-mode answer
// given for a lineage-live policy is how an embedder sized a 90 s deadline
// against a 60 s number and terminalized a live lineage anyway.
//
// In ReadoptionLineageLive mode the answer is the resolved Window, and it is
// EXPECTED to exceed the orphan deadline: the daemon's keepalive is what pays
// for that, not arithmetic. In ReadoptionFixedAttempts mode it is every
// attempt run to its AttemptTimeout plus every backoff slept between them.
//
// It is also the re-entry bound: unless ReadoptionHeldPastWindow holds it, a
// lineage re-adopted less than one window ago, or whose last automatic
// re-adoption never activated its carrier, is not re-adopted again — a carrier
// that keeps dropping is not a carrier a bounded retry can restore, and every
// cycle costs an adoption revision the receiver has to re-attest.
func (p SessionShimReadoptionPolicy) WorstCaseWindow() time.Duration {
	if p.Mode == ReadoptionLineageLive {
		if p.Window > 0 {
			return p.Window
		}
		return defaultSessionShimReadoptionWindow
	}
	attempts := p.Attempts
	if attempts <= 0 {
		attempts = defaultSessionShimReadoptionAttempts
	}
	attemptTimeout := p.AttemptTimeout
	if attemptTimeout <= 0 {
		attemptTimeout = defaultSessionShimReadoptionAttemptTimeout
	}
	backoff := p.Backoff
	if backoff <= 0 {
		backoff = defaultSessionShimReadoptionBackoff
	}
	total := time.Duration(attempts) * attemptTimeout
	for attempt := 2; attempt <= attempts; attempt++ {
		total += backoff
		backoff *= 2
	}
	return total
}

// durableAckAmbiguityWindow is the lineage-live re-adoption window this policy
// resolves to — and, by ADR-2026-09-03, the durable-acknowledgement ambiguity
// bound as well.
//
// The two are ONE configured value, not two that default identically: "a future
// change to one without considering the other could silently change both …
// Implementations MUST treat the two as one configured value." So this is the
// single place the window is resolved for that purpose, and every controller
// this daemon dials carries the answer.
//
// A fixed-attempts policy configures no window — its bound is attempt
// arithmetic, which answers a different question (how long a bounded RETRY
// runs) than this one (how long an alive-but-unproven lineage is tolerated
// before re-adoption decides). It therefore resolves to the same default
// lineage-live window the ADR names, exactly as an unset Window does.
func (p SessionShimReadoptionPolicy) durableAckAmbiguityWindow() time.Duration {
	if p.Window > 0 {
		return p.Window
	}
	return defaultSessionShimReadoptionWindow
}

// durableAckAmbiguityBound is the bound every controller this daemon dials is
// given, resolved from the re-adoption policy it is running.
func (c SessionShimConfig) durableAckAmbiguityBound() time.Duration {
	return c.readoption().durableAckAmbiguityWindow()
}

// launchTimeout returns the effective bound on one shim launch.
func (c SessionShimConfig) launchTimeout() time.Duration {
	if c.LaunchTimeout <= 0 {
		return defaultShimLaunchTimeout
	}
	return c.LaunchTimeout
}

func (c SessionShimConfig) callbackTimeout() time.Duration {
	if c.CallbackTimeout > 0 {
		return c.CallbackTimeout
	}
	return c.launchTimeout()
}

// sessionShimAdoptionPublicationStages is the depth of the dynamic adoption
// publication pipeline: durable adoption (OnAdoption/OnAdoptionV2), batch
// preparation (PrepareAdoptionBatch), batch commit (OnAdoptionBatch), and
// carrier activation (OnAdoptionPublished). Sequential, fixed, and each stage
// individually bounded by sessionShimCallbackContext.
const sessionShimAdoptionPublicationStages = 4

// adoptionPublicationTimeout bounds one whole dynamic adoption publication.
//
// It is derived, not chosen: every stage of the pipeline already runs under
// callbackTimeout, and the pipeline has a fixed depth, so the flow's bound is
// exactly the per-stage bound times that depth. Deriving it keeps this one
// stream bounded in one unit — a second hand-picked number is how the launch
// clock came to be the binding constraint on the batch prepare, handing it the
// one or two seconds discovery left over while the callback's own retry policy
// still held a full budget.
func (c SessionShimConfig) adoptionPublicationTimeout() time.Duration {
	return sessionShimAdoptionPublicationStages * c.callbackTimeout()
}

// sessionShimAdoptionPreparations retains, per identity, what the adoption
// pass's Prepare hook resolved for it: the typed preparation result and the
// host authority it was prepared under. Adopt runs its dials sequentially, so
// the maps need no lock of their own.
type sessionShimAdoptionPreparations struct {
	prepared map[sessionshim.Identity]SessionShimAdoptionPreparationResult
	hosts    map[sessionshim.Identity]string
	// inputs retains what the Prepare hook was ASKED, not only what it
	// answered. A stale carrier proof can only be repaired by preparing a new
	// one, and a second prepare needs the same local evidence the first was
	// resolved against — without it the pass has no way to re-ask and the only
	// remaining move is to condemn a lineage over a recoverable disagreement.
	inputs map[sessionshim.Identity]sessionshim.AdoptionPreparation
	// readoption marks a pass that re-adopts one session this daemon already
	// holds, whose preparation may cross a fence raised only by a recoverable
	// activation failure. The startup pass leaves it false.
	readoption bool
	// relayDrain is this pass's shared view of a relay that is not answering.
	// It is on the PASS and not on a lineage because a relay outage is one fact
	// about one process, and a serial composition that re-learned it per
	// lineage would multiply the outage by the lineage count and let the
	// composition ORDER decide which lineages survived it.
	relayDrain sessionShimRelayDrainBarrier
}

// sessionShimAdoptOptions assembles the ONE adoption pass this daemon runs —
// the composing prepare hook, the resume/workarea seams, and the workarea
// adoption journal — so the startup pass and a single-lineage re-adoption
// after controller loss dial through exactly the same pipeline. A second copy
// of this assembly is how one path would come to adopt what the other refuses.
func (d *Daemon) sessionShimAdoptOptions(
	registry *sessionshim.Registry,
	cfg SessionShimConfig,
) (sessionshim.AdoptOptions, *sessionShimAdoptionPreparations, error) {
	opts := sessionshim.AdoptOptions{
		Registry:                  registry,
		ControllerID:              d.controllerID(),
		EventBacklogBudget:        cfg.EventBacklogBudget,
		EventBacklogStallDeadline: cfg.EventBacklogStallDeadline,
		DurableAckAmbiguityBound:  cfg.durableAckAmbiguityBound(),
		EventBacklogDropBound:     cfg.EventBacklogDropBound,
		RequireFullHostFrames:     cfg.RequireAuthoritativeSnapshot && d.sessionShimEnabled(),
		AdoptHeadless:             cfg.EnableAdoption,
		Logger:                    slog.Default(),
	}
	preparations := &sessionShimAdoptionPreparations{
		prepared: make(map[sessionshim.Identity]SessionShimAdoptionPreparationResult),
		hosts:    make(map[sessionshim.Identity]string),
		inputs:   make(map[sessionshim.Identity]sessionshim.AdoptionPreparation),
	}
	if cfg.PrepareAdoption != nil || cfg.PrepareAdoptionV2 != nil || cfg.HostIDForOrg != nil {
		served := sessionShimServedScopes(cfg)
		opts.Prepare = func(prepareCtx context.Context, evidence sessionshim.AdoptionPreparation) (sessionshim.PreparedAdoption, error) {
			hostID, hostErr := d.sessionShimHostID(prepareCtx, evidence.Identity.OrgID)
			if hostErr != nil {
				if _, ok := served[evidence.Identity.OrgID]; !ok {
					hostErr = fmt.Errorf("%w: %w", errSessionShimOrganizationNotServed, hostErr)
				}
				return sessionshim.PreparedAdoption{}, hostErr
			}
			if prior, asked := preparations.prepared[evidence.Identity]; asked && preparations.readoption && prepareCtx.Err() == nil {
				// An earlier dial of this re-adoption was prepared and lost, and
				// the shim's generation floor moved past it. Say so before asking
				// again, so the authority does not refuse over its own leftover.
				// The startup pass makes no such report. On a spent attempt the
				// ask below fails and the re-adoption reports it on its way out.
				abandoned := abandonedSessionShimPreparation(preparations.inputs[evidence.Identity], prior)
				delete(preparations.prepared, evidence.Identity)
				d.notifySessionShimPreparationAbandoned(prepareCtx, abandoned)
			}
			prepare := d.prepareSessionShimAdoption
			if preparations.readoption {
				prepare = d.prepareSessionShimReadoption
			}
			prepared, err := prepare(prepareCtx, hostID, evidence)
			if err != nil {
				return sessionshim.PreparedAdoption{}, err
			}
			preparations.hosts[evidence.Identity] = hostID
			preparations.prepared[evidence.Identity] = prepared
			preparations.inputs[evidence.Identity] = evidence
			return prepared.PreparedAdoption, nil
		}
		// A composing authority's typed 409 is a decisive fact about this exact
		// authenticated lineage. Keep it visible and capacity-consuming so the
		// complete quarantine batch and restart fence can reconcile it. So is an
		// organization this host has no identity for. Any other failure is no
		// answer; see AdoptOptions.RedialStalledLast for what a startup pass
		// makes of one.
		opts.QuarantinePreparationFailure = func(err error) bool {
			return errors.Is(err, ErrSessionShimAdoptionPrepareConflict) ||
				errors.Is(err, errSessionShimOrganizationNotServed)
		}
	}
	if cfg.ResumeFrom != nil {
		resume := cfg.ResumeFrom
		opts.ResumeFrom = func(id sessionshim.Identity) uint64 {
			return resume(id.OrgID, id.SessionID)
		}
	}
	if cfg.ExpectedWorkarea != nil {
		expected := cfg.ExpectedWorkarea
		opts.ExpectedWorkarea = func(id sessionshim.Identity) string {
			return expected(id.OrgID, id.SessionID)
		}
	}
	if cfg.ExpectedWorkareaRoot != nil {
		expected := cfg.ExpectedWorkareaRoot
		opts.ExpectedWorkareaRoot = func(id sessionshim.Identity) string {
			return expected(id.OrgID, id.SessionID)
		}
	}
	if cfg.ExpectedWorkarea == nil && cfg.ExpectedWorkareaRoot == nil {
		worktreeParent := d.opts.SpawnerOptions.WorktreeParentDir
		if worktreeParent == "" {
			worktreeParent = statepath.Resolve("worktrees", "/tmp/.donmai/worktrees")
		}
		acquisitions, found, storeErr := workarea.OpenExistingAcquisitionStore(worktreeParent, nil)
		if storeErr != nil {
			return sessionshim.AdoptOptions{}, nil, fmt.Errorf("session shim: open workarea adoption journal: %w", storeErr)
		}
		if found {
			readyWorkareas, readyErr := acquisitions.ReadyRecords()
			if readyErr != nil {
				return sessionshim.AdoptOptions{}, nil, fmt.Errorf("session shim: read workarea adoption journal: %w", readyErr)
			}
			if len(readyWorkareas) > 0 {
				opts.ExpectedWorkareaLayout = func(id sessionshim.Identity) (string, string, error) {
					return resolveExpectedAdoptionWorkarea(acquisitions, worktreeParent, id.SessionID)
				}
			}
		}
	}
	return opts, preparations, nil
}

// validateSessionShimAdoption refuses a configuration no pass can run with.
func (d *Daemon) validateSessionShimAdoption(cfg SessionShimConfig) error {
	if err := cfg.validateSnapshotCarrier(); err != nil {
		return err
	}
	if d.sessionShimAttestationError() != nil {
		return d.sessionShimAttestationError()
	}

	// The §D8 inequality is validated at STARTUP, before any session is admitted.
	// A configuration whose orphan bound can outlast an external release
	// threshold is capable of double execution, and discovering that at deadline
	// time means discovering it from the damage.
	if err := cfg.Orphan.Validate(); err != nil {
		return fmt.Errorf("session shim: %w", err)
	}
	// The re-adoption policy is validated in the same breath and for the same
	// reason. A policy whose fields contradict its mode does not fail at
	// startup on its own: it fails silently during the carrier fault it was
	// configured to survive, which is the worst possible moment to discover a
	// typo.
	if err := cfg.Readoption.Validate(); err != nil {
		return err
	}
	if err := cfg.validateAbandonedPreparationReserve(); err != nil {
		return err
	}
	if err := cfg.validateReadoptionAgainstOrphanPolicy(); err != nil {
		return err
	}
	if d.sessionShimEnabled() && cfg.OnAdoptionBatch == nil {
		return errors.New("session shim: attested recovery requires OnAdoptionBatch")
	}
	return nil
}

// adoptSessionShims runs the §D4 startup pass: discover, classify, adopt every
// compatible live shim, and account for every quarantined one.
//
// It MUST complete before the daemon registers, advertises ready capacity, or
// claims work. Start calls it in exactly that position. Returning an error is a
// startup failure rather than a warning: a daemon that could not determine what
// is already running on this host cannot honestly advertise how much it can take.
//
// One session's failure is that session's alone: it is quarantined, or recovered
// later on its own (session_shim_startup_activation.go). An error therefore means
// something every session depends on. It leaves nothing behind that would refuse
// a second pass, and adoptSessionShimsRetrying runs one.
func (d *Daemon) adoptSessionShims(ctx context.Context) (err error) {
	cfg := d.sessionShimConfig()
	if err := d.validateSessionShimAdoption(cfg); err != nil {
		return &sessionShimSetupInvalid{err: err}
	}

	if !cfg.EnableAdoption {
		// §D11 step 1: inspection-only. The registry is still opened and scanned
		// so `host status` can SHOW what is out there, but nothing is adopted and
		// nothing is quarantined — this daemon claims no authority it has not
		// negotiated.
		return nil
	}

	restoreFence := d.checkpointSessionShimAdoptionFence()
	defer func() {
		if err != nil {
			restoreFence()
		}
	}()

	registry, err := d.sessionShimRegistry()
	if err != nil {
		return err
	}

	opts, preparations, err := d.sessionShimAdoptOptions(registry, cfg)
	if err != nil {
		return err
	}
	// A session this pass has to quarantine reaches its user again only after the
	// setup, on its own (session_shim_late.go).
	opts.RedialStalledLast = true
	preparedByID := preparations.prepared
	hostByID := preparations.hosts
	d.shims.mu.RLock()
	hold := d.shims.successorHold
	d.shims.mu.RUnlock()
	if hold != nil {
		// A successor adopts nothing a newer one took over, and nothing at all
		// once it is superseded: each session keeps exactly one controller.
		filter := opts.Filter
		opts.Filter = func(id sessionshim.Identity) bool {
			if hold.isSuperseded() || hold.lostSession(id) {
				return false
			}
			return filter == nil || filter(id)
		}
		opts.RedialAllowed = hold.stillOurs
		opts.Silent = hold.silent
	}

	result, err := sessionshim.Adopt(ctx, opts)
	if err != nil {
		if errors.Is(err, sessionshim.ErrShimUnsupported) {
			// §D3: a platform without a trustworthy peer-credential primitive
			// keeps adoption disabled rather than running unauthenticated. Nothing
			// was adopted and nothing is claimed to be occupied.
			slog.Warn("session shim: adoption unsupported on this platform; continuing without it")
			return nil
		}
		return fmt.Errorf("session shim: adopt: %w", err)
	}
	d.rememberPassControllers(result.Adopted)
	carrierActivationSettled := false
	defer func() {
		if !carrierActivationSettled {
			d.failPendingSessionShimActivations()
		}
	}()

	// declaredQuarantines collects entries a re-composition published for a
	// lineage this boot does NOT hold at that incarnation. They belong in the
	// live projection — the batch already carries them — but they evict
	// nothing, because the adopted entry under the same session id, if there is
	// one, is a DIFFERENT incarnation and is healthy.
	var declaredQuarantines []sessionshim.QuarantinedSession

	// The local generation is committed, but startup is still NOT ready. Give
	// the composing carrier each exact fact and require its durable handoff
	// before publishing adoptionComplete or starting registration.
	entries := make(map[sessionshim.Identity]adoptedShim, len(result.Adopted))
	// adoptionFailures collects lineages whose OWN durable-adoption callback
	// refused them, and whose refusal survived the bounded re-prepared re-dial
	// below where the refusal was a recoverable one. That is a fact about the
	// ONE lineage, never about
	// this daemon's ability to establish its host identity, so it must not
	// fail the whole composition closed the way sessionShimAdoptionEvidence's
	// host-resolution failure genuinely does below. Each failed lineage is
	// quarantined instead — no controller authority granted, its shim not
	// killed — and composition continues for every other lineage.
	adoptionFailures := make(map[sessionshim.Identity]sessionshim.QuarantinedSession)
	gates := make(map[*sessionshim.Controller]*shimAdoptionGate, len(result.Adopted))
	gatesCommitted := false
	defer func() {
		if !gatesCommitted {
			for _, gate := range gates {
				gate.finish(false)
			}
		}
	}()
	for _, c := range result.Adopted {
		id := c.Identity()
		preparation := preparedByID[id]
		// The consumer and its carrier-installed latch start together: staging
		// the mandatory Snapshot inside OnAdoption releases a consumer parked
		// on a durable output batch ahead of the Snapshot, while the gate
		// itself still carries the adoption verdict.
		gate, evidence, evidenceErr := d.startGatedAdoptionConsumer(ctx, c, preparation, hostByID[id])
		if evidenceErr != nil {
			// The host identity of this session's organization could not be
			// resolved. If this host serves the organization, its batch below
			// needs the same identity and fails the pass; if it does not, this
			// says nothing about any other session.
			slog.Error("session shim: could not resolve the adoption host for one session; quarantining it",
				"session", id.String(), "error", evidenceErr)
			_ = c.Close()
			hello := c.Hello()
			adoptionFailures[id] = sessionshim.QuarantinedSession{
				OrgID: id.OrgID, SessionID: id.SessionID,
				ShimID: hello.ShimID, ProcessEpoch: hello.ProcessEpoch,
				ControllerGeneration: uint64(c.Generation()),
				ProtocolMin:          hello.Min, ProtocolMax: hello.Max, Phase: hello.Phase,
				Reason:           sessionshim.QuarantineAdoptionFailed,
				Detail:           fmt.Sprintf("resolve adoption host: %v", evidenceErr),
				ConsumesCapacity: true,
			}
			continue
		}
		gates[c] = gate
		// Two refusals are AMBIGUOUS evidence rather than a verdict on the
		// lineage, and each gets the bounded re-dial the recovery corpus
		// requires before any terminal consequence: carrier cursor drift (a
		// stale proof — re-prepared, then re-dialled) and a relay that declined
		// to be reached at all (a planned restart's drain, or a dial that never
		// got through — the same proof, re-dialled after the floor it named).
		// Every other refusal keeps its single attempt. The final evidence and
		// preparation come back because a re-prepare mints new ones and the
		// receipt below belongs to that pair, not to the first.
		evidence, preparation, receipt, callbackErr := d.completeSessionShimAdoptionWithBoundedRedial(
			ctx, c, preparations, hostByID[id], evidence, preparation, gate,
		)
		delete(preparedByID, id)
		evidence.SnapshotProxy.deactivate()
		if callbackErr != nil {
			// Quarantine is now the answer only AFTER the bound above, and only
			// for a refusal this daemon could not reconcile. It is still a fact
			// about the ONE lineage: a quarantined lineage keeps its shim (never
			// killed), but no controller renews its orphan clock, so it will
			// self-teardown at the shim's configured orphan deadline. The detail
			// carries what refused it — for drift, both cursors and the number of
			// dials spent — so a reconciliation pass that re-attempts a
			// quarantined lineage before that deadline has something to read.
			slog.Error("session shim: durable adoption failed for one lineage; quarantining it and composing the rest of the host",
				"session", id.String(), "error", callbackErr)
			// Release what this lineage staged during its adoption. A mandatory
			// carrier Snapshot staged by a lineage that is now quarantined has
			// nothing left to resolve it — the entry never reaches the adopted
			// set the activation pass walks — and carrier activation refuses
			// the whole publication when ANY staged Snapshot is left over. That
			// is how one refused lineage took durable sessions away from every
			// other seat on the host.
			d.cancelStagedSessionShimSnapshot(id)
			hello := c.Hello()
			adoptionFailures[id] = sessionshim.QuarantinedSession{
				OrgID: id.OrgID, SessionID: id.SessionID,
				ShimID: hello.ShimID, ProcessEpoch: hello.ProcessEpoch,
				ControllerGeneration: uint64(c.Generation()),
				ProtocolMin:          hello.Min, ProtocolMax: hello.Max, Phase: hello.Phase,
				Reason:           sessionshim.QuarantineAdoptionFailed,
				Detail:           callbackErr.Error(),
				ConsumesCapacity: true,
			}
			continue
		}
		// The proxy is a synchronous takeover capability, not retained state.
		evidence.SnapshotProxy = nil
		entries[id] = adoptedShim{
			controller:      c,
			shimID:          c.Hello().ShimID,
			adoption:        evidence,
			adoptionReceipt: receipt,
			// A lineage that completed the adoption pipeline IS carrier-bound.
			// Seeding it here is what makes the bind observable answer for a
			// healthy session rather than only for one this daemon has itself
			// already rebound once.
			carrierBound:           true,
			carrierBoundAtUnixNano: d.shimNow().UnixNano(),
			consumedRecovery:       newSessionShimConsumedRecovery(preparation, receipt),
		}
		// The adoption is accepted. Reinstall the session's runtime-credential
		// entry so its runner's next detail read succeeds and carries this
		// generation's worker identity instead of answering 404 forever.
		d.restoreAdoptedSessionDetail(registry, cfg, id, c.Hello().ProcessEpoch)
	}

	// A startup tombstone is the orphan path's retained positive evidence. Post
	// it before readiness too: otherwise a controller could become ready while a
	// fenced claim remained needlessly unreconciled. Unproven tombstones were
	// classified as capacity-consuming quarantine by sessionshim.Adopt and never
	// enter this loop.
	//
	// Evidence that is not accepted stays on disk and its session is declared
	// quarantined, which is what the reconcile that hands it over again looks for.
	terminalOutcomes := make([]SessionShimTerminalEvidence, 0, len(result.Tombstoned))
	discharged := make([]sessionshim.Tombstone, 0, len(result.Tombstoned))
	var undischarged []sessionshim.QuarantinedSession
	keep := func(tombstone sessionshim.Tombstone, cause error) {
		slog.Error("session shim: durable terminal evidence for one session was not accepted; keeping it to hand it over again",
			"session", tombstone.Identity().String(), "error", cause)
		undischarged = append(undischarged, sessionshim.QuarantinedSession{
			OrgID: tombstone.OrgID, SessionID: tombstone.SessionID,
			ShimID: tombstone.ShimID, ProcessEpoch: tombstone.ProcessEpoch,
			Reason:           sessionshim.QuarantineAdoptionFailed,
			Detail:           fmt.Sprintf("terminal evidence not accepted: %v", cause),
			ConsumesCapacity: true,
		})
	}
	for _, tombstone := range result.Tombstoned {
		hostID, hostErr := d.sessionShimHostID(ctx, tombstone.OrgID)
		if hostErr != nil {
			keep(tombstone, hostErr)
			continue
		}
		evidence := SessionShimTerminalEvidence{
			Identity:     tombstone.Identity(),
			HostID:       hostID,
			ShimID:       tombstone.ShimID,
			ProcessEpoch: tombstone.ProcessEpoch,
			Tombstone:    tombstone,
			EndReason:    d.sessionShimEndReason(tombstone),
		}
		if callbackErr := d.reportSessionShimTerminalEvidence(ctx, evidence); callbackErr != nil {
			keep(tombstone, callbackErr)
			continue
		}
		terminalOutcomes = append(terminalOutcomes, evidence)
		discharged = append(discharged, tombstone)
	}
	if err := ctx.Err(); err != nil {
		// What looks like a refusal above may only be the end of this pass.
		result.Close()
		return fmt.Errorf("session shim: startup adoption: %w", err)
	}

	// A stale record is the OTHER thing this pass can prove and could not
	// report: sessionshim.Adopt files one only after proving the recorded
	// process identity is not running and finding no tombstone, which is §D10's
	// shim-absent case exactly. Discharging it here — before the batch is
	// composed — is what lets that batch legitimately omit the lineage. Before
	// this, the stale set was logged and dropped: the composer kept an active
	// recovery obligation for a lineage this daemon had stopped reporting, and
	// the restart fence it held had no discharge path at all.
	//
	// Whatever cannot be discharged comes back and is still owed to the
	// composer; nothing here fails the boot.
	staleBeforeDischarge := len(result.Stale)
	result.Stale = d.attestAbsentStaleSessionShims(ctx, registry, result.Stale)
	attestedAbsent := staleBeforeDischarge - len(result.Stale)
	// And the discharges a PREVIOUS incarnation of this daemon withdrew but
	// never got accepted. Their records are no longer discovery records, so
	// Adopt cannot have classified them stale above and nothing else on this
	// host can name them; without this pass the composer keeps an active
	// obligation for each one and refuses every later complete batch that omits
	// it. This is the half of the withdrawal that makes it survivable.
	resubmittedAbsent := d.resubmitWithdrawnSessionShimAbsences(ctx, registry)

	// AFTER the discharges above, never before them. What remains in
	// result.Stale is exactly the set this daemon still OWES the composer: a
	// record whose shim process is gone with no tombstone, which the absence
	// producer could not attest away. Those are DECLARED rather than dropped,
	// because the batch is a complete snapshot of the host and omitting a
	// lineage the control plane still holds is refused — the refusal that used
	// to abort the whole composition on every start, permanently, for one dead
	// seat. See session_shim_boot_tolerance.go for why the declaration is a
	// quarantine rather than a tombstone, and why it is made only for a scope
	// this daemon actually composes a batch for.
	//
	// Reading result.Stale any earlier would re-declare, as a live quarantine,
	// every lineage the discharge above had just retired — re-creating the
	// recovery obligation it discharged and re-charging its capacity slot on
	// the very same boot, in a batch that also carries the absent attestation
	// which retired it. The two passes are one ordered pair: discharge what can
	// be proven absent, declare only what is left.
	served := sessionShimServedScopes(cfg)
	staleDeclarations := append(sessionShimStaleLineageDeclarations(result.Stale, served, d.shimNow()), undischarged...)

	batchReceipts := make(map[string]SessionShimAdoptionBatchReceipt)
	if cfg.OnAdoptionBatch != nil {
		scopeSet := make(map[string]struct{})
		for _, orgID := range cfg.AdoptionBatchOrgIDs {
			scopeSet[orgID] = struct{}{}
		}
		for _, controller := range result.Adopted {
			scopeSet[controller.Identity().OrgID] = struct{}{}
		}
		for _, quarantined := range result.Quarantined {
			if !sessionShimQuarantineNamesALineage(quarantined) {
				// A registry entry too malformed to decode is quarantined with
				// whatever identity we have, which for a corrupt file is NONE.
				// Seeding the scope set from it asks for a batch scoped to the
				// empty organization, and the first thing that scope's loop
				// does is resolve a host identity for it — a hard failure of
				// the whole composition, on every start, for one corrupt file
				// on disk. The entry keeps its capacity charge and its place in
				// this daemon's LOCAL projection — host status and doctor still
				// show it, because something may still be running out there —
				// while naming no scope to compose for. The published heartbeat
				// projection is per-organization, so it never carried the entry
				// either: the charge is local, and only an operator removing
				// the file reclaims it.
				//
				// This is also the ONLY identity guard on this path. Filtering
				// again where the batch is composed would be unreachable by
				// construction, because an entry with no organization matches
				// no real scope there — and the two identity fields are
				// both-or-neither in every producer: the undecodable-entry path
				// sets neither, and every other quarantine takes its identity
				// from a record whose decode validated both. A future producer
				// that set an organization WITHOUT a session id would break
				// that, and would need the second guard back.
				continue
			}
			scopeSet[quarantined.OrgID] = struct{}{}
		}
		for _, stale := range staleDeclarations {
			scopeSet[stale.OrgID] = struct{}{}
		}
		for _, terminal := range terminalOutcomes {
			scopeSet[terminal.Identity.OrgID] = struct{}{}
		}
		if len(scopeSet) == 0 {
			scopeSet[cfg.orgID()] = struct{}{}
		}
		scopeOrgIDs := make([]string, 0, len(scopeSet))
		for orgID := range scopeSet {
			scopeOrgIDs = append(scopeOrgIDs, orgID)
		}
		sort.Strings(scopeOrgIDs)
		for _, orgID := range scopeOrgIDs {
			_, required := served[orgID]
			for _, entry := range entries {
				required = required || entry.adoption.Identity.OrgID == orgID
			}
			hostID, hostErr := d.sessionShimHostID(ctx, orgID)
			if hostErr != nil && !required {
				// An organization this host no longer serves, whose sessions are
				// all quarantined: nothing here could compose a batch for it, and
				// nobody holds this host to one.
				slog.Warn("session shim: leaving out the adoption batch of an organization this host does not serve",
					"organization", orgID, "error", hostErr)
				continue
			}
			if hostErr != nil {
				result.Close()
				return fmt.Errorf("session shim: resolve adoption batch host for organization %q: %w", orgID, hostErr)
			}
			batch := SessionShimAdoptionBatch{OrgID: orgID, HostID: hostID}
			for _, controller := range result.Adopted {
				id := controller.Identity()
				if failed, ok := adoptionFailures[id]; ok {
					// A batch is a COMPLETE snapshot: a lineage quarantined
					// for a failed durable adoption is still LIVE capacity
					// and must still be presented, never silently omitted,
					// or the commit is refused for an unaccounted-for
					// lineage.
					if id.OrgID == orgID {
						batch.Quarantined = append(batch.Quarantined, failed)
					}
					continue
				}
				entry := entries[id]
				if entry.adoption.Identity.OrgID == orgID {
					if entry.adoption.CarrierCompatible {
						batch.Adopted = append(batch.Adopted, SessionShimAdoptionOutcome{
							Evidence: entry.adoption,
							Receipt:  entry.adoptionReceipt,
						})
					} else {
						hello := entry.controller.Hello()
						batch.Quarantined = append(batch.Quarantined, sessionshim.QuarantinedSession{
							OrgID: entry.adoption.Identity.OrgID, SessionID: entry.adoption.Identity.SessionID,
							ShimID: hello.ShimID, ProcessEpoch: hello.ProcessEpoch,
							ControllerGeneration: entry.adoption.ControllerGeneration,
							ProtocolMin:          hello.Min, ProtocolMax: hello.Max, Phase: hello.Phase,
							Reason:           sessionShimCarrierQuarantineReason(entry.adoption.CarrierIncompatibility),
							ConsumesCapacity: true,
						})
					}
				}
			}
			for _, quarantined := range result.Quarantined {
				// No identity guard here on purpose: an entry with no
				// organization matches no real scope, so the scope filter above
				// is what keeps it out of every batch. A second check would be
				// unreachable by construction — untestable defensive code that
				// reads like a live invariant.
				if quarantined.OrgID == orgID {
					batch.Quarantined = append(batch.Quarantined, quarantined)
				}
			}
			for _, stale := range staleDeclarations {
				if stale.OrgID == orgID {
					batch.Quarantined = append(batch.Quarantined, stale)
				}
			}
			for _, terminal := range terminalOutcomes {
				if terminal.Identity.OrgID == orgID {
					batch.Tombstoned = append(batch.Tombstoned, terminal)
				}
			}
			receipt, batchErr := d.completeSessionShimAdoptionBatch(ctx, batch)
			if batchErr != nil {
				// A boot batch the control plane refuses because it ALREADY
				// HOLDS this lineage's adoption evidence — the planned-restart
				// collision — must cost that lineage its controller authority
				// and nothing else. Aborting here would close every controller
				// on the host and bring durable sessions up OFF, which is how a
				// single lineage's bookkeeping conflict reaped healthy
				// harnesses on an installed host.
				receipt, batchErr = d.commitBootBatchAroundRecordedEvidence(
					ctx, batch, batchErr, entries, adoptionFailures)
			}
			if batchErr != nil {
				// The other half of the completeness rule: the control plane
				// still holds lineages this daemon has no adoption of at that
				// exact incarnation. Declaring them is the only move that can
				// satisfy a rule the daemon cannot argue with, and it is
				// strictly narrower than withdrawing the host's durable
				// sessions.
				var declaredOmitted []sessionshim.QuarantinedSession
				receipt, declaredOmitted, batchErr = d.commitBootBatchDeclaringOmittedLineages(
					ctx, batch, batchErr, entries, adoptionFailures)
				declaredQuarantines = append(declaredQuarantines, declaredOmitted...)
			}
			if batchErr != nil && !required {
				slog.Warn("session shim: the adoption batch of an organization this host does not serve was not accepted",
					"organization", orgID, "error", batchErr)
				continue
			}
			if batchErr != nil {
				result.Close()
				// Every bounded recovery is spent. ONLY a refusal whose shape
				// says re-asking cannot help becomes the degraded posture; a
				// transport failure, a deadline, an expired credential, an
				// opaque status refusal or an ambiguous commit keeps its
				// ordinary error and its ordinary consequence, because those
				// are the failures the supervised restart path recovers from.
				if refused := newSessionShimDurabilityRefused(orgID, batchErr); refused != nil {
					return refused
				}
				return fmt.Errorf("session shim: durable adoption batch for organization %q: %w", orgID, batchErr)
			}
			heartbeatAckPending := d.sessionShimEnabled() && cfg.OnAdoptionPublished != nil &&
				cfg.OnCarrierActivationAcknowledged != nil
			if revisionErr := d.updateSessionShimAdoptionRevision(
				orgID, receipt.AdoptionRevision, heartbeatAckPending,
			); revisionErr != nil {
				result.Close()
				return fmt.Errorf("session shim: retain adoption revision for organization %q: %w", orgID, revisionErr)
			}
			batchReceipts[orgID] = receipt
		}
	}

	// The last moment at which a reason that concerns every carrier can still
	// end this pass without anything published.
	if err := d.sessionShimActivationReadiness(); err != nil {
		result.Close()
		return fmt.Errorf("session shim: activate published carriers: %w", err)
	}

	d.shims.mu.Lock()
	d.shims.carrierActivationComplete = false
	d.shims.registry = registry
	for id, entry := range entries {
		d.shims.adopted[id] = entry
		d.shims.correlations[shimIncarnationFor(entry.adoption)] = sessionShimAdoptionCorrelation{
			evidence: entry.adoption,
			receipt:  cloneSessionShimAdoptionReceipt(entry.adoptionReceipt),
		}
		// This entry's eventual termination runs through finishAdoptedShim (or
		// a later reconciliation pass), which disposes of the log file and, by
		// removing it, stops this goroutine. Without this, a daemon restart
		// would silently stop enforcing the redaction scrub and the 4 MiB cap
		// for every shim that outlives it — exactly the shim-outlives-daemon
		// case startShimProcess's own doc comment cites as the reason this file
		// is captured this way at all.
		d.shims.guardAdoptedShimLogLocked(shimChildLogPath(registry.Dir(), id))
		c := entry.controller
		if resumeFrom := c.ResumeFrom(); resumeFrom > 0 {
			// ResumeFrom is exactly last_forwarded_seq + 1. Seed the replacement
			// daemon's snapshot before its event consumer starts so an immediate
			// second planned restart cannot regress the durable correlation to zero.
			if durableBeforeAdoption := resumeFrom - 1; durableBeforeAdoption > d.shims.forwarded[id] {
				d.shims.forwarded[id] = durableBeforeAdoption
			}
		}
	}
	d.shims.quarantined = result.QuarantinedProjection()
	d.shims.unanswered = result.Unanswered
	for _, stale := range staleDeclarations {
		// The batch above published these; the live projection has to agree
		// with it beat for beat, because the receiver compares every heartbeat
		// against the snapshot the last committed batch stored and demotes a
		// host that disagrees.
		d.upsertShimQuarantineLocked(stale)
	}
	for _, declared := range declaredQuarantines {
		// Published by a re-composition for an incarnation this boot holds no
		// adoption of. Upserting is keyed by the full incarnation, so a live
		// adoption of the same session at a different one is untouched.
		d.upsertShimQuarantineLocked(declared)
	}
	for _, failed := range adoptionFailures {
		// upsertShimQuarantineLocked keeps this daemon's live-state
		// projection (§D7: visible, capacity-honest) in sync with what the
		// batch above already durably published for these lineages.
		d.upsertShimQuarantineLocked(failed)
	}
	d.shims.tombstoned = append(d.shims.tombstoned, discharged...)
	for orgID, receipt := range batchReceipts {
		d.shims.batchReceipts[orgID] = receipt
	}
	d.shims.mu.Unlock()
	forgetSessionShimEndReasons(registry.Dir(), entries)
	for c, gate := range gates {
		if _, failed := adoptionFailures[c.Identity()]; failed {
			// Never adopted: no controller authority granted, so its gate
			// resolves false exactly as an ordinary refused adoption would.
			// releaseShimIfLive would no-op here (this identity never enters
			// d.shims.adopted), so this closes the connection directly — the
			// shim itself is not killed, only this daemon's control socket
			// to it.
			gate.finish(false)
			_ = c.Close()
			continue
		}
		gate.finish(true)
	}
	gatesCommitted = true
	d.shims.mu.Lock()
	d.shims.adoptionComplete = true
	d.shims.adoptionCompletedAtUnixNano = time.Now().UTC().UnixNano()
	d.shims.mu.Unlock()
	if activationErr := d.activateStartupSessionShimCarriers(ctx, entries); activationErr != nil {
		d.uninstallAdoptedSessionShims()
		return fmt.Errorf("session shim: activate published carriers: %w", activationErr)
	}
	carrierActivationSettled = true
	// Startup's own beat is StartSynchronized, which Daemon.Start rings for the
	// scope it owns. Announce the activated set here so an embedder holding a
	// lane donmai does not own can ring that one too.
	d.notifySessionShimAdoptionActivated(ctx, d.sessionShimActivatedScopes())
	for _, tombstone := range discharged {
		// Withdraw the liveness claim BEFORE disposing the proof. A shim
		// publishes its tombstone and then removes its record, so a crash
		// between the two leaves both on disk — and disposing first collapses
		// "terminal, proven" into "a record whose process is gone", which §D10
		// classifies as stale and leaves unresolved with no proof left to
		// reach the other conclusion. Remove is idempotent, so the ordinary
		// case where the shim withdrew its own record costs nothing.
		if removeErr := registry.RemoveIncarnation(
			tombstone.Identity(), tombstone.ShimID, tombstone.ProcessEpoch); removeErr != nil {
			slog.Warn("session shim: withdraw startup discovery record after durable terminal handoff",
				"session", tombstone.Identity().String(), "error", removeErr)
			continue
		}
		if removeErr := registry.RemoveTombstoneIncarnation(tombstone); removeErr != nil {
			slog.Warn("session shim: dispose startup tombstone after durable terminal handoff",
				"session", tombstone.Identity().String(), "error", removeErr)
			continue
		}
		// The captured stdout/stderr file is disposed alongside the record/
		// tombstone above — see removeShimChildLog's doc comment.
		removeShimChildLog(registry.Dir(), tombstone.Identity())
	}

	slog.Info("session shim: startup adoption complete",
		"adopted", len(entries),
		"quarantined", len(result.Quarantined)+len(adoptionFailures)+len(staleDeclarations),
		"failedDurableAdoption", len(adoptionFailures),
		"tombstoned", len(discharged),
		"terminalEvidenceKept", len(undischarged),
		"staleDeclared", len(staleDeclarations)-len(undischarged),
		// Without these two, staleDeclared simply drops from N to N-discharged
		// with nothing on the line naming the difference — and "why is this
		// host declaring fewer lineages than it found?" is the first question
		// asked of a boot that discharged some.
		"attestedAbsent", attestedAbsent,
		"resubmittedAbsent", resubmittedAbsent,
		"occupiedSlots", result.OccupiedSlots()+len(staleDeclarations))
	return nil
}

func resolveExpectedAdoptionWorkarea(acquisitions *workarea.AcquisitionStore, parent, sessionID string) (string, string, error) {
	record, err := acquisitions.RecordForSessionID(sessionID)
	if err == nil {
		if record.State != workarea.AcquisitionReady {
			return "", "", fmt.Errorf("workarea acquisition is not ready")
		}
		declaration, readErr := workarea.ReadDeclaration(workarea.RootPath(record.FinalRoot))
		if readErr != nil {
			return "", "", readErr
		}
		selectedRepository := declaration.SelectedRepository
		if sessionID != record.SessionID {
			selectedRepository = ""
			for _, participant := range record.Participants {
				if participant.SessionID == sessionID {
					selectedRepository = participant.SelectedRepository
					break
				}
			}
		}
		for _, repository := range declaration.Repositories {
			if repository.Name == selectedRepository {
				return filepath.Join(record.FinalRoot, repository.Leaf), record.FinalRoot, nil
			}
		}
		return "", "", fmt.Errorf("selected repository is absent from the declaration")
	}
	if !errors.Is(err, workarea.ErrAcquisitionNotFound) {
		return "", "", err
	}
	layout, found, err := workarea.DiscoverLayout(parent, sessionID, "")
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", fmt.Errorf("no retained workarea for session %q", sessionID)
	}
	return layout.Repository.String(), layout.Root.String(), nil
}

func (d *Daemon) acquireSessionShimRecoveryReceipts(
	ctx context.Context,
	primary *SessionShimCredentialReceipt,
) error {
	if !d.sessionShimEnabled() {
		return nil
	}
	if primary == nil || primary.State != SessionShimCredentialStateRecovering {
		return errors.New("session shim: auth-only registration requires a recovering credential receipt")
	}
	cfg := d.sessionShimConfig()
	primaryScope := cfg.orgID()
	primaryReceipt := SessionShimScopeCredentialReceipt{
		Scope: primaryScope, WorkerHostID: primary.WorkerHostID, AdoptionRevision: primary.AdoptionRevision,
	}
	receipts := []SessionShimScopeCredentialReceipt{primaryReceipt}
	expected := make([]string, 0, len(cfg.AdoptionBatchOrgIDs))
	seen := make(map[string]bool, len(cfg.AdoptionBatchOrgIDs))
	for _, scope := range cfg.AdoptionBatchOrgIDs {
		if scope == "" {
			return errors.New("session shim: adoption batch scope must not be empty")
		}
		if seen[scope] {
			return fmt.Errorf("session shim: duplicate adoption batch scope %q", scope)
		}
		seen[scope] = true
		if scope != primaryScope {
			expected = append(expected, scope)
		}
	}
	sort.Strings(expected)
	if len(expected) > 0 && cfg.AcquireRecoveryScopes == nil {
		return errors.New("session shim: additional recovery scopes require AcquireRecoveryScopes")
	}
	if cfg.AcquireRecoveryScopes != nil {
		callbackCtx, cancel := d.sessionShimCallbackContext(ctx)
		additional, err := cfg.AcquireRecoveryScopes(
			callbackCtx,
			d.SessionShimHostAttestation(),
			cloneSessionShimScopeCredentialReceipt(primaryReceipt),
		)
		cancel()
		if err != nil {
			return fmt.Errorf("session shim: acquire additional recovery scopes: %w", err)
		}
		additional = append([]SessionShimScopeCredentialReceipt(nil), additional...)
		if err := validateSessionShimScopeReceipts(additional); err != nil {
			return err
		}
		if len(additional) != len(expected) {
			return errors.New("session shim: additional recovery scopes are partial or contain unexpected scopes")
		}
		for i, receipt := range additional {
			if receipt.Scope != expected[i] {
				return errors.New("session shim: additional recovery scopes do not exactly match the served scope set")
			}
		}
		receipts = append(receipts, additional...)
	}
	return d.retainSessionShimCredentialReceipts(receipts)
}

// controllerID identifies this daemon process in shim diagnostics.
func (d *Daemon) controllerID() string {
	return d.shimIdentity().controllerID
}

// ControllerID returns the immutable process-scoped session-shim controller id.
func (d *Daemon) ControllerID() string { return d.controllerID() }

// SessionShimHostAttestation returns a defensive copy of the D12 tuple this
// process presents. Its zero value means attested recovery is off; the explicit
// stand-down is StandsDown(). The tuple is immutable within one generation —
// installing a composed configuration publishes a new one (see
// session_shim_composition.go), it never edits this one.
func (d *Daemon) SessionShimHostAttestation() SessionShimHostAttestation {
	return cloneSessionShimHostAttestation(d.shimIdentity().attestation)
}

func resolveSessionShimHostAttestation(cfg SessionShimConfig, controllerID string) (SessionShimHostAttestation, error) {
	if !cfg.RequireCredentialAttestation {
		return SessionShimHostAttestation{}, nil
	}
	if !cfg.EnableAdoption {
		return SessionShimHostAttestation{}, errors.New("session shim: credential attestation requires startup adoption")
	}
	capabilities, err := canonicalizeStringSet(cfg.AttestationCapabilities)
	if err != nil {
		return SessionShimHostAttestation{}, err
	}
	attestation := SessionShimHostAttestation{
		Supported:    SessionShimSupported,
		ControllerID: controllerID,
		ProtocolMin:  shimwire.ProtocolMin,
		ProtocolMax:  shimwire.ProtocolMax,
		Capabilities: capabilities,
	}
	if err := attestation.validate(); err != nil {
		return SessionShimHostAttestation{}, err
	}
	return attestation, nil
}

func resolveControllerID(cfg SessionShimConfig) (string, error) {
	if cfg.ControllerID != "" {
		if strings.TrimSpace(cfg.ControllerID) != cfg.ControllerID {
			return "", errors.New("session shim: controller id must not contain surrounding whitespace")
		}
		if cfg.ControllerID == "daemon" {
			return "", errors.New("session shim: controller id refuses reserved alias \"daemon\"")
		}
		if cfg.HostID != "" && cfg.ControllerID == cfg.HostID {
			return "", errors.New("session shim: controller id must differ from stable host id")
		}
		return cfg.ControllerID, nil
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("session shim: generate controller id: %w", err)
	}
	generated := "ctl_" + hex.EncodeToString(raw)
	if cfg.HostID != "" && generated == cfg.HostID {
		return "", errors.New("session shim: generated controller id aliases stable host id")
	}
	return generated, nil
}

func (d *Daemon) validateControllerAlias(value, kind string) error {
	if value != "" && value == d.controllerID() {
		return fmt.Errorf("session shim: controller id must differ from %s", kind)
	}
	return nil
}

// sessionShimHostID returns the host authority named by restart/adoption
// evidence for one organization. The resolver wins, then the explicit static
// config. No other correlation is ever substituted.
func (d *Daemon) sessionShimHostID(ctx context.Context, orgID string) (string, error) {
	cfg := d.sessionShimConfig()
	if d.sessionShimEnabled() {
		d.shims.mu.RLock()
		receipt, ok := d.shims.credentialReceipts[orgID]
		d.shims.mu.RUnlock()
		if !ok {
			return "", fmt.Errorf("session shim: no retained credential receipt for organization %q", orgID)
		}
		if err := d.validateControllerAlias(receipt.WorkerHostID, "stable host id"); err != nil {
			return "", err
		}
		return receipt.WorkerHostID, nil
	}
	if cfg.HostIDForOrg != nil {
		if err := (sessionshim.Identity{OrgID: orgID, SessionID: "scope"}).Validate(); err != nil {
			return "", fmt.Errorf("session shim: invalid organization fence scope: %w", err)
		}
		callbackCtx, cancel := d.sessionShimCallbackContext(ctx)
		defer cancel()
		hostID, err := cfg.HostIDForOrg(callbackCtx, orgID)
		if err != nil {
			return "", err
		}
		if hostID == "" {
			return "", fmt.Errorf("session shim: host identity resolver returned empty for organization %q", orgID)
		}
		if err := d.validateControllerAlias(hostID, "stable host id"); err != nil {
			return "", err
		}
		return hostID, nil
	}
	if cfg.HostID != "" {
		if err := d.validateControllerAlias(cfg.HostID, "stable host id"); err != nil {
			return "", err
		}
		return cfg.HostID, nil
	}
	if cfg.requiresStableHostIdentity() {
		return "", errors.New("session shim: stable host identity is required by composing callbacks")
	}
	return "", nil
}

func cloneShimExtensions(in shimwire.Extensions) shimwire.Extensions {
	out := shimwire.Extensions{Required: append([]string(nil), in.Required...)}
	if in.Values != nil {
		out.Values = make(map[string]string, len(in.Values))
		for key, value := range in.Values {
			out.Values[key] = value
		}
	}
	return out
}

func cloneSessionShimAdoptionReceipt(in SessionShimAdoptionReceipt) SessionShimAdoptionReceipt {
	return SessionShimAdoptionReceipt{DurableCorrelation: append([]byte(nil), in.DurableCorrelation...)}
}

func cloneSessionShimAdoptionEvidence(in SessionShimAdoptionEvidence) SessionShimAdoptionEvidence {
	in.Extensions = cloneShimExtensions(in.Extensions)
	in.PreparedCorrelation = append([]byte(nil), in.PreparedCorrelation...)
	return in
}

func (d *Daemon) sessionShimCallbackContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, d.sessionShimConfig().callbackTimeout())
}

// prepareSessionShimAdoption is the ordinary first ask for one adoption.
func (d *Daemon) prepareSessionShimAdoption(
	ctx context.Context,
	hostID string,
	evidence sessionshim.AdoptionPreparation,
) (SessionShimAdoptionPreparationResult, error) {
	return d.prepareSessionShimAdoptionForCause(ctx, hostID, evidence, SessionShimPrepareCauseInitial, 1)
}

// prepareSessionShimReadoption is the ordinary first ask for re-adopting a
// session this daemon already holds. It is refused behind the readiness fence
// exactly like any other ask, except when the fence is up only because of a
// recoverable activation failure: there the re-adoption is the repair the fence
// is waiting for. The live readiness gate still applies.
func (d *Daemon) prepareSessionShimReadoption(
	ctx context.Context,
	hostID string,
	evidence sessionshim.AdoptionPreparation,
) (SessionShimAdoptionPreparationResult, error) {
	if d.sessionShimReadinessWithdrawn.Load() && !d.sessionShimReadoptionPreparationAllowed(evidence) {
		return SessionShimAdoptionPreparationResult{}, errSessionShimRecoveryHeartbeatPending
	}
	return d.askSessionShimAdoptionPreparation(ctx, hostID, evidence, SessionShimPrepareCauseInitial, 1)
}

// errSessionShimOrganizationNotServed marks a session of an organization this
// host has neither configured nor any identity for.
var errSessionShimOrganizationNotServed = errors.New("session shim: this host does not serve the session's organization")

// errSessionShimRecoveryHeartbeatPending refuses a preparation behind the
// raised readiness fence.
var errSessionShimRecoveryHeartbeatPending = errors.New("session shim: proof-v2 recovery heartbeat is not acknowledged")

// prepareSessionShimAdoptionForCause is the same ask, told why. A re-ask must
// say so: the composing authority is the only party that can dispose of the
// reservation this one supersedes, and it cannot if every ask looks like a
// first ask.
func (d *Daemon) prepareSessionShimAdoptionForCause(
	ctx context.Context,
	hostID string,
	evidence sessionshim.AdoptionPreparation,
	cause SessionShimAdoptionPrepareCause,
	attempt int,
) (SessionShimAdoptionPreparationResult, error) {
	if d.sessionShimReadinessWithdrawn.Load() {
		return SessionShimAdoptionPreparationResult{}, errSessionShimRecoveryHeartbeatPending
	}
	return d.askSessionShimAdoptionPreparation(ctx, hostID, evidence, cause, attempt)
}

// askSessionShimAdoptionPreparation runs the preparation once its caller has
// settled the readiness fence.
func (d *Daemon) askSessionShimAdoptionPreparation(
	ctx context.Context,
	hostID string,
	evidence sessionshim.AdoptionPreparation,
	cause SessionShimAdoptionPrepareCause,
	attempt int,
) (SessionShimAdoptionPreparationResult, error) {
	// Refuse THIS preparation, and nothing wider. A per-lineage seam is not
	// where the host's admission fence belongs: the fence answers "may this host
	// serve", that question is settled by the host's own carrier proof, and the
	// beat resolves that proof live on every beat and withdraws on a definite
	// not-ready (sessionShimHeartbeatProjection). Withdrawing here as well made
	// a single lineage's failed round trip look like a host-wide verdict — and
	// because the fence only reopens on an ACKNOWLEDGED beat, a host that had
	// merely been unlucky could not get back on its own. Nothing is loosened:
	// the gate's refusal is still returned, so this launch is still refused, and
	// every other new-work seam (claim, admission, activation) consults the same
	// gate for itself.
	if err := d.sessionShimReadinessGate(sessionShimReadinessCadence); err != nil {
		return SessionShimAdoptionPreparationResult{}, err
	}
	if d.sessionShimConfig().RequireAuthoritativeSnapshot && evidence.SelectedVersion < shimwire.V3 {
		return SessionShimAdoptionPreparationResult{}, nil
	}
	cfg := d.sessionShimConfig()
	if cfg.PrepareAdoption != nil && cfg.PrepareAdoptionV2 != nil {
		return SessionShimAdoptionPreparationResult{}, fmt.Errorf("%w: PrepareAdoption and PrepareAdoptionV2 cannot both be configured", ErrSessionShimCarrierConfig)
	}
	if cfg.PrepareAdoption == nil && cfg.PrepareAdoptionV2 == nil {
		return SessionShimAdoptionPreparationResult{}, nil
	}
	callbackCtx, cancel := d.sessionShimCallbackContext(ctx)
	defer cancel()
	input := SessionShimAdoptionPreparation{
		Identity:                    evidence.Identity,
		HostID:                      hostID,
		ControllerID:                evidence.ControllerID,
		ShimID:                      evidence.ShimID,
		ProcessEpoch:                evidence.ProcessEpoch,
		CurrentControllerGeneration: evidence.CurrentControllerGeneration,
		LocalResumeFrom:             evidence.LocalResumeFrom,
		LastHostSeq:                 evidence.LastHostSeq,
		LastForwardedSeq:            evidence.LastForwardedSeq,
		SelectedVersion:             evidence.SelectedVersion,
		Cause:                       cause,
		Attempt:                     attempt,
	}
	var result SessionShimAdoptionPreparationResult
	var err error
	if cfg.PrepareAdoptionV2 != nil {
		result, err = cfg.PrepareAdoptionV2(callbackCtx, input)
	} else {
		var prepared sessionshim.PreparedAdoption
		prepared, err = cfg.PrepareAdoption(callbackCtx, input)
		result = SessionShimAdoptionPreparationResult{
			State: SessionShimPreparationFreshCandidate, PreparedAdoption: prepared,
		}
	}
	if err != nil {
		// Classified on the way out, so every caller can tell an authority that
		// REFUSED from one that did not answer. See
		// ErrSessionShimAdoptionPrepareUnavailable.
		return SessionShimAdoptionPreparationResult{}, classifySessionShimPrepareFailure(err)
	}
	if err := validateSessionShimAdoptionPreparationResult(result, evidence.ProcessEpoch, d.shimNow()); err != nil {
		return SessionShimAdoptionPreparationResult{}, err
	}
	prepared := result.PreparedAdoption
	if d.sessionShimConfig().RequireAuthoritativeSnapshot && prepared.ResumeFrom == nil {
		return SessionShimAdoptionPreparationResult{}, fmt.Errorf("%w: proof-bound carrier preparation omitted ResumeFrom", ErrSessionShimCarrierConfig)
	}
	prepared.Extensions = cloneShimExtensions(prepared.Extensions)
	prepared.Correlation = append([]byte(nil), prepared.Correlation...)
	if prepared.ResumeFrom != nil {
		resume := *prepared.ResumeFrom
		prepared.ResumeFrom = &resume
	}
	result.PreparedAdoption = prepared
	return cloneSessionShimAdoptionPreparationResult(result), nil
}

func validateSessionShimAdoptionPreparationResult(
	result SessionShimAdoptionPreparationResult,
	liveProcessEpoch uint64,
	now time.Time,
) error {
	switch result.State {
	case SessionShimPreparationFreshCandidate:
		if result.AdoptedCandidateRecovery != nil {
			return errors.New("session shim: fresh candidate preparation contains adopted recovery authority")
		}
		return nil
	case SessionShimPreparationAdoptedCandidateRecovery:
		recovery := result.AdoptedCandidateRecovery
		if recovery == nil || recovery.Credential.IsZero() || recovery.RecoveryCorrelation.IsZero() {
			return errors.New("session shim: adopted-candidate recovery is missing original credential or correlation")
		}
		if recovery.CarrierEpoch == 0 || recovery.StagedHighWater == ^uint64(0) ||
			recovery.ResumeFrom != recovery.StagedHighWater+1 || result.PreparedAdoption.ResumeFrom == nil ||
			*result.PreparedAdoption.ResumeFrom != recovery.ResumeFrom {
			return errors.New("session shim: adopted-candidate recovery cursor is not exact")
		}
		if len(result.PreparedAdoption.Correlation) != 0 {
			return errors.New("session shim: adopted-candidate recovery must not carry a new proof or receipt correlation")
		}
		carrierEpoch, ok := result.PreparedAdoption.Extensions.Get(shimwire.ExtCarrierEpoch)
		if !ok || carrierEpoch != strconv.FormatUint(recovery.CarrierEpoch, 10) {
			return errors.New("session shim: adopted-candidate recovery extension changed the original carrier")
		}
		resume := recovery.ResumeDisposition
		if err := resume.Validate(); err != nil {
			return fmt.Errorf("session shim: adopted-candidate recovery disposition: %w", err)
		}
		// ResumeDisposition is independently bound to the original bearer claims by
		// attachclient. Binding the same field here to authenticated shim Hello
		// evidence closes the other half of the authority chain before Welcome:
		// live shim PTY == retained disposition PTY == original bearer PTY.
		if liveProcessEpoch == 0 || resume.PTYEpoch != liveProcessEpoch {
			return errors.New("session shim: adopted-candidate recovery PTY epoch does not match the authenticated live shim")
		}
		if resume.ProofSchemaVersion != attachclient.V2ProofSchemaV2 ||
			resume.Authority != attachclient.V2ResumeAdoptedCandidateRecovery ||
			resume.CarrierEpoch != recovery.CarrierEpoch {
			return errors.New("session shim: adopted-candidate recovery disposition is not exact")
		}
		switch resume.State {
		case attachclient.V2ResumeReceiptStored, attachclient.V2ResumeServerRetained:
			if resume.AckSeq != recovery.PreStageAckSeq || resume.CandidateSnapshotSeq != recovery.StagedHighWater {
				return errors.New("session shim: adopted-candidate recovery disposition is not exact")
			}
		default:
			return errors.New("session shim: adopted-candidate recovery disposition is not exact")
		}
		if recovery.CredentialExpiresAt.IsZero() || !recovery.CredentialExpiresAt.After(now) {
			return fmt.Errorf("%w: adopted-candidate recovery original credential is expired", ErrSessionShimCredentialExpired)
		}
		return nil
	default:
		return errors.New("session shim: unknown proof-v2 adoption preparation state")
	}
}

func cloneSessionShimAdoptionPreparationResult(in SessionShimAdoptionPreparationResult) SessionShimAdoptionPreparationResult {
	in.PreparedAdoption.Extensions = cloneShimExtensions(in.PreparedAdoption.Extensions)
	in.PreparedAdoption.Correlation = append([]byte(nil), in.PreparedAdoption.Correlation...)
	if in.PreparedAdoption.ResumeFrom != nil {
		resume := *in.PreparedAdoption.ResumeFrom
		in.PreparedAdoption.ResumeFrom = &resume
	}
	if in.AdoptedCandidateRecovery != nil {
		recovery := *in.AdoptedCandidateRecovery
		recovery.Credential = recovery.Credential.Clone()
		clonedCorrelation, _ := NewSessionShimRecoveryCorrelation(recovery.RecoveryCorrelation.Bytes())
		recovery.RecoveryCorrelation = clonedCorrelation
		recovery.ResumeDisposition.CandidateSnapshot = append([]byte(nil), recovery.ResumeDisposition.CandidateSnapshot...)
		in.AdoptedCandidateRecovery = &recovery
	}
	return in
}

func (d *Daemon) sessionShimAdoptionEvidence(
	ctx context.Context,
	ctrl *sessionshim.Controller,
	preparation SessionShimAdoptionPreparationResult,
	preparedHostID string,
) (SessionShimAdoptionEvidence, error) {
	return d.sessionShimAdoptionEvidenceForGate(ctx, ctrl, preparation, preparedHostID, nil)
}

// sessionShimAdoptionEvidenceForGate builds the same evidence as
// sessionShimAdoptionEvidence and additionally arms the proxy's
// carrier-installed release on the consumer gate of the controller under
// adoption. Every path that starts a gated consumer passes the gate it
// started the consumer with; callers with no gated consumer pass nil and
// keep the historical proxy.
func (d *Daemon) sessionShimAdoptionEvidenceForGate(
	ctx context.Context,
	ctrl *sessionshim.Controller,
	preparation SessionShimAdoptionPreparationResult,
	preparedHostID string,
	gate *shimAdoptionGate,
) (SessionShimAdoptionEvidence, error) {
	prepared := preparation.PreparedAdoption
	lastForwarded := uint64(0)
	if resumeFrom := ctrl.ResumeFrom(); resumeFrom > 0 {
		lastForwarded = resumeFrom - 1
	}
	hostID := preparedHostID
	if hostID == "" {
		var err error
		hostID, err = d.sessionShimHostID(ctx, ctrl.Identity().OrgID)
		if err != nil {
			return SessionShimAdoptionEvidence{}, err
		}
	}
	carrierCompatible, carrierIncompatibility := sessionShimCarrierCompatibility(d.sessionShimConfig(), ctrl)
	evidence := SessionShimAdoptionEvidence{
		Identity:               ctrl.Identity(),
		HostID:                 hostID,
		ControllerID:           ctrl.ControllerID(),
		ShimID:                 ctrl.Hello().ShimID,
		ProcessEpoch:           ctrl.Hello().ProcessEpoch,
		ControllerGeneration:   uint64(ctrl.Generation()),
		LastForwardedSeq:       lastForwarded,
		Extensions:             cloneShimExtensions(ctrl.Adoption().Extensions),
		PreparedCorrelation:    append([]byte(nil), prepared.Correlation...),
		ObservedAtUnixNano:     d.shimNow().UnixNano(),
		ProtocolVersion:        ctrl.SelectedVersion(),
		CarrierCompatible:      carrierCompatible,
		ContinuationSupported:  ctrl.SupportsContinuation(),
		CarrierIncompatibility: carrierIncompatibility,
		SnapshotProxy: func() *SessionShimSnapshotProxy {
			if ctrl.SupportsAuthoritativeSnapshot() {
				proxy := &SessionShimSnapshotProxy{controller: ctrl, daemon: d, identity: ctrl.Identity()}
				proxy.active.Store(true)
				if gate != nil {
					proxy.carrierInstalled = gate.finishCarrierInstalled
				}
				return proxy
			}
			return nil
		}(),
	}
	if preparation.State == SessionShimPreparationAdoptedCandidateRecovery {
		evidence.SnapshotProxy = nil
	}
	return evidence, nil
}

func sessionShimCarrierCompatibility(cfg SessionShimConfig, ctrl *sessionshim.Controller) (bool, SessionShimCarrierIncompatibility) {
	if ctrl != nil && ctrl.Workload() == sessionshim.WorkloadHeadless {
		return true, SessionShimCarrierCompatible
	}
	if !cfg.RequireAuthoritativeSnapshot {
		return true, SessionShimCarrierCompatible
	}
	if !ctrl.SupportsAuthoritativeSnapshot() {
		return false, SessionShimCarrierAuthoritativeSnapshotV2Required
	}
	if !ctrl.SupportsFullHostFrames() {
		return false, SessionShimCarrierDurableHostFrameV3Required
	}
	return true, SessionShimCarrierCompatible
}

func sessionShimCarrierQuarantineReason(incompatibility SessionShimCarrierIncompatibility) sessionshim.QuarantineReason {
	if incompatibility == SessionShimCarrierDurableHostFrameV3Required {
		return sessionshim.QuarantineDurableHostFrameUnsupported
	}
	return sessionshim.QuarantineAuthoritativeSnapshotUnsupported
}

func (d *Daemon) completeSessionShimAdoption(
	ctx context.Context,
	evidence SessionShimAdoptionEvidence,
	preparation SessionShimAdoptionPreparationResult,
) (SessionShimAdoptionReceipt, error) {
	if !evidence.CarrierCompatible {
		return SessionShimAdoptionReceipt{}, nil
	}
	if preparation.State == SessionShimPreparationAdoptedCandidateRecovery && evidence.SnapshotProxy != nil {
		return SessionShimAdoptionReceipt{}, errors.New("session shim: adopted-candidate recovery must not receive new Snapshot authority")
	}
	cfg := d.sessionShimConfig()
	if cfg.OnAdoption == nil && cfg.OnAdoptionV2 == nil {
		return SessionShimAdoptionReceipt{}, nil
	}
	callbackCtx, cancel := d.sessionShimCallbackContext(ctx)
	defer cancel()
	var receipt SessionShimAdoptionReceipt
	var err error
	if cfg.OnAdoptionV2 != nil {
		receipt, err = cfg.OnAdoptionV2(callbackCtx, SessionShimAdoptionEvidenceV2{
			Evidence:          cloneSessionShimAdoptionEvidence(evidence),
			PreparationResult: cloneSessionShimAdoptionPreparationResult(preparation),
		})
	} else {
		receipt, err = cfg.OnAdoption(callbackCtx, cloneSessionShimAdoptionEvidence(evidence))
	}
	if err != nil {
		return SessionShimAdoptionReceipt{}, err
	}
	return cloneSessionShimAdoptionReceipt(receipt), nil
}

func (d *Daemon) reportSessionShimTerminalEvidence(ctx context.Context, evidence SessionShimTerminalEvidence) error {
	// Exactly one of the two proofs, and it must be a whole one. A report
	// carrying both would let a receiver pick the stronger reading of a
	// lineage the daemon only proved unobservable, which is how an
	// attestation silently becomes a reap proof.
	switch {
	case evidence.Absent != nil:
		if evidence.Tombstone != (sessionshim.Tombstone{}) {
			return errors.New("session shim: terminal evidence carries both an absent attestation and a tombstone")
		}
		if !evidence.Absent.Complete() {
			return errors.New("session shim: absent attestation does not prove both process and record absence")
		}
		if evidence.ShimID == "" || evidence.ProcessEpoch == 0 {
			return errors.New("session shim: absent attestation requires the exact shim incarnation")
		}
	case !evidence.Tombstone.GroupReaped:
		return errors.New("session shim: terminal tombstone does not prove process-group reap")
	}
	hook := d.sessionShimConfig().OnTerminalEvidence
	if hook == nil {
		return nil
	}
	if evidence.Adoption != nil {
		adoption := cloneSessionShimAdoptionEvidence(*evidence.Adoption)
		evidence.Adoption = &adoption
	}
	if evidence.Absent == nil && evidence.EndReason == "" {
		evidence.EndReason = d.sessionShimEndReason(evidence.Tombstone)
	}
	evidence.DurableAdoptionCorrelation = append([]byte(nil), evidence.DurableAdoptionCorrelation...)
	callbackCtx, cancel := d.sessionShimCallbackContext(ctx)
	defer cancel()
	return hook(callbackCtx, evidence)
}

func cloneSessionShimAdoptionBatch(in SessionShimAdoptionBatch) SessionShimAdoptionBatch {
	in.ExpectedRevision = append([]byte(nil), in.ExpectedRevision...)
	in.Adopted = append([]SessionShimAdoptionOutcome(nil), in.Adopted...)
	for i := range in.Adopted {
		in.Adopted[i].Evidence = cloneSessionShimAdoptionEvidence(in.Adopted[i].Evidence)
		in.Adopted[i].Receipt = cloneSessionShimAdoptionReceipt(in.Adopted[i].Receipt)
	}
	in.Quarantined = append([]sessionshim.QuarantinedSession(nil), in.Quarantined...)
	in.Tombstoned = append([]SessionShimTerminalEvidence(nil), in.Tombstoned...)
	for i := range in.Tombstoned {
		if in.Tombstoned[i].Adoption != nil {
			adoption := cloneSessionShimAdoptionEvidence(*in.Tombstoned[i].Adoption)
			in.Tombstoned[i].Adoption = &adoption
		}
		in.Tombstoned[i].DurableAdoptionCorrelation = append(
			[]byte(nil), in.Tombstoned[i].DurableAdoptionCorrelation...)
	}
	in.Cleared = append([]SessionShimClearedQuarantine(nil), in.Cleared...)
	return in
}

func (d *Daemon) completeSessionShimAdoptionBatch(ctx context.Context, batch SessionShimAdoptionBatch) (SessionShimAdoptionBatchReceipt, error) {
	cfg := d.sessionShimConfig()
	if cfg.OnAdoptionBatch == nil {
		return SessionShimAdoptionBatchReceipt{}, nil
	}
	// Order every section at the one place every batch passes through. The
	// receiver re-checks the order of ALL FOUR and refuses a batch that
	// disagrees, so leaving it to each assembling caller means whichever one
	// forgets ships an unpublishable batch — which is what happened to the
	// tombstoned section, ordered by nothing but append order until now.
	sortSessionShimAdoptionBatch(&batch)
	// The digest is resolved here, once, after ordering and before anything is
	// sent: it is the idempotency key both callbacks carry, and a key computed
	// per caller would differ between two presentations of the same set.
	digest, digestErr := sessionShimAdoptionBatchDigest(batch)
	if digestErr != nil {
		return SessionShimAdoptionBatchReceipt{}, digestErr
	}
	batch.BatchDigest = digest
	if cfg.PrepareAdoptionBatch != nil {
		callbackCtx, cancel := d.sessionShimCallbackContext(ctx)
		expected, err := cfg.PrepareAdoptionBatch(callbackCtx, batch.OrgID, batch.HostID)
		cancel()
		if err != nil {
			// A preparation that reports the expected revision already advanced
			// past ours, by exactly one, for a batch whose digest is the one we
			// are holding, is this daemon's own lost commit coming back. Adopt
			// its receipt instead of arguing with a control plane that already
			// did what we asked. Anything else stays a failure.
			if adopted, advance, ok := d.adoptAdvancedSessionShimAdoptionRevision(batch, err); ok {
				return d.retainAdoptedSessionShimAdvance(batch, adopted, advance)
			}
			return SessionShimAdoptionBatchReceipt{}, err
		}
		if len(expected) == 0 {
			return SessionShimAdoptionBatchReceipt{}, errors.New("session shim: adoption batch preparation omitted expected durable revision")
		}
		batch.ExpectedRevision = append([]byte(nil), expected...)
	}
	callbackCtx, cancel := d.sessionShimCallbackContext(ctx)
	defer cancel()
	receipt, err := cfg.OnAdoptionBatch(callbackCtx, cloneSessionShimAdoptionBatch(batch))
	if err != nil {
		if adopted, advance, ok := d.adoptAdvancedSessionShimAdoptionRevision(batch, err); ok {
			return d.retainAdoptedSessionShimAdvance(batch, adopted, advance)
		}
		if sessionShimCommitOutcomeUnknown(err) {
			// The commit request went out and no decoded refusal came back:
			// the control plane may have stamped this batch and advanced the
			// scope's adoption revision while our copy of the answer was lost.
			// Callers classify on this wrap and schedule reconciliation
			// instead of latching the superseded revision forever.
			return SessionShimAdoptionBatchReceipt{}, fmt.Errorf("%w: %w", errSessionShimAmbiguousBatchCommit, err)
		}
		return SessionShimAdoptionBatchReceipt{}, err
	}
	return d.validateSessionShimAdoptionBatchReceipt(batch, receipt)
}

// retainAdoptedSessionShimAdvance admits the receipt the control plane echoed
// for an already-committed batch, through exactly the validation a committed
// receipt passes.
//
// A refusal here is re-wrapped in the advance rather than surfaced as a plain
// error: the classification is what makes a caller re-arm reconciliation, and
// losing it at the last step would put the daemon straight back to serving a
// superseded revision — the failure this whole path exists to prevent.
func (d *Daemon) retainAdoptedSessionShimAdvance(
	batch SessionShimAdoptionBatch,
	adopted SessionShimAdoptionBatchReceipt,
	advance *SessionShimAdoptionRevisionAdvanced,
) (SessionShimAdoptionBatchReceipt, error) {
	receipt, err := d.validateSessionShimAdoptionBatchReceipt(batch, adopted)
	if err != nil {
		slog.Warn("session shim: the control plane's advanced adoption revision named this daemon's own batch but its echoed receipt "+
			"was refused (shim-adoption-reconvergence-2026-09-01)",
			"org", batch.OrgID, "revision", advance.Advanced, "error", err)
		return SessionShimAdoptionBatchReceipt{}, rewrapSessionShimAdvance(advance, err)
	}
	slog.Warn("session shim: adopting the control plane's advanced adoption revision as the outcome of this daemon's own commit "+
		"(shim-adoption-reconvergence-2026-09-01)",
		"org", batch.OrgID, "revision", receipt.AdoptionRevision, "digest", batch.BatchDigest)
	return receipt, nil
}

// validateSessionShimAdoptionBatchReceipt is the one place a batch receipt is
// admitted. Both routes in — the ordinary commit answer and the receipt an
// advanced-revision preparation echoed back for an already-committed batch —
// pass through it, so an adopted receipt is held to exactly the completeness
// the committed one is.
func (d *Daemon) validateSessionShimAdoptionBatchReceipt(
	batch SessionShimAdoptionBatch,
	receipt SessionShimAdoptionBatchReceipt,
) (SessionShimAdoptionBatchReceipt, error) {
	if len(receipt.DurableCorrelation) == 0 {
		return SessionShimAdoptionBatchReceipt{}, errors.New("session shim: adoption batch callback omitted durable revision receipt")
	}
	if (d.sessionShimEnabled() || d.sessionShimConfig().OnAdoptionPublished != nil) && receipt.AdoptionRevision == "" {
		return SessionShimAdoptionBatchReceipt{}, errors.New("session shim: attested adoption batch omitted adoption revision")
	}
	if err := validateSessionShimClearedReceiptEcho(batch.Cleared, receipt.Cleared); err != nil {
		return SessionShimAdoptionBatchReceipt{}, err
	}
	receipt.DurableCorrelation = append([]byte(nil), receipt.DurableCorrelation...)
	receipt.Cleared = append([]SessionShimClearedQuarantine(nil), receipt.Cleared...)
	return receipt, nil
}

// validateSessionShimClearedReceiptEcho requires a batch receipt to echo the
// cleared section exactly: same entries, same order, byte-identical fields.
//
// This daemon has no producer for the cleared/abandoned disposition any more —
// an acceptance clear leaves through a real terminal tombstone — so in practice
// this asserts that a receipt claims NOTHING the batch did not send. Keeping
// the check rather than deleting it is deliberate: receipt.Cleared is still
// copied and retained, and a retained field nothing validates is a field a
// receiver can fabricate for free. If a producer ever returns, the check is
// already the right one.
func validateSessionShimClearedReceiptEcho(sent, echoed []SessionShimClearedQuarantine) error {
	if len(echoed) != len(sent) {
		return fmt.Errorf("session shim: adoption batch receipt echoed %d cleared entries, want %d", len(echoed), len(sent))
	}
	for i := range sent {
		if echoed[i] != sent[i] {
			return fmt.Errorf("session shim: adoption batch receipt did not exactly echo cleared entry %d", i)
		}
	}
	return nil
}

// The daemon has no producer for the cleared/abandoned disposition any more.
// An acceptance clear leaves through a real terminal tombstone, and that was
// the only path that ever staged one. The WIRE types below the daemon
// (SessionShimClearedQuarantine, the batch's Cleared section, the receipt's
// echo of it) are retained because the composing plane accepts and records
// them, and the echo is still validated above; the local staging and the
// drop-at-commit bookkeeping are deleted rather than deprecated.

// sessionShimProjectionBatch assembles this daemon's complete durable
// projection for one organization from current state: everything adopted,
// everything quarantined, everything tombstoned. It takes the read lock itself.
//
// The platform's heartbeat preflight compares the beat's quarantine set against
// the snapshot the last adoption-batch commit stored, byte for byte, and demotes
// the host to `draining` when they disagree. So this projection is not merely
// informational: whatever changes the quarantine set must publish the result, or
// the host argues with the platform about its own state until something else
// happens to change it back.
func (d *Daemon) sessionShimProjectionBatch(orgID, hostID string) SessionShimAdoptionBatch {
	batch := SessionShimAdoptionBatch{OrgID: orgID, HostID: hostID}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	for _, entry := range d.shims.adopted {
		if entry.adoption.Identity.OrgID != batch.OrgID {
			continue
		}
		if entry.adoption.CarrierCompatible {
			batch.Adopted = append(batch.Adopted, SessionShimAdoptionOutcome{
				Evidence: cloneSessionShimAdoptionEvidence(entry.adoption),
				Receipt:  cloneSessionShimAdoptionReceipt(entry.adoptionReceipt),
			})
			continue
		}
		hello := entry.controller.Hello()
		batch.Quarantined = append(batch.Quarantined, sessionshim.QuarantinedSession{
			OrgID: entry.adoption.Identity.OrgID, SessionID: entry.adoption.Identity.SessionID,
			ShimID: entry.shimID, ProcessEpoch: hello.ProcessEpoch,
			ControllerGeneration: entry.adoption.ControllerGeneration,
			ProtocolMin:          hello.Min, ProtocolMax: hello.Max, Phase: hello.Phase,
			Reason: sessionShimCarrierQuarantineReason(entry.adoption.CarrierIncompatibility), ConsumesCapacity: true,
		})
	}
	for _, quarantined := range d.shims.quarantined {
		if quarantined.OrgID != batch.OrgID {
			continue
		}
		batch.Quarantined = append(batch.Quarantined, quarantined)
	}
	for _, tombstone := range d.shims.tombstoned {
		if tombstone.OrgID == batch.OrgID {
			batch.Tombstoned = append(batch.Tombstoned, SessionShimTerminalEvidence{
				Identity: tombstone.Identity(), HostID: batch.HostID,
				ShimID: tombstone.ShimID, ProcessEpoch: tombstone.ProcessEpoch, Tombstone: tombstone,
				EndReason: d.sessionShimEndReason(tombstone),
			})
		}
	}
	return batch
}

// publishSessionShimProjection republishes an organization's durable projection
// after the quarantine set changed outside an adoption.
//
// Adoption and tombstone reconciliation already publish; a quarantine that
// arrives between them — a controller stream that ended without a terminal
// observation, or the acceptance seam — did not, and the host then failed every
// heartbeat until the shim happened to be tombstoned.
//
// A failure here is logged rather than returned: the callers are release paths
// that must not be blocked by the platform being unreachable, and the next
// adoption or tombstone republishes the same projection anyway. A caller that
// must observe the outcome — the acceptance clear waiting for its cleared
// entry's confirmed commit — uses republishSessionShimProjection directly.
func (d *Daemon) publishSessionShimProjection(ctx context.Context, orgID string) {
	_ = d.republishSessionShimProjection(ctx, orgID)
}

// republishSessionShimProjection publishes the organization's complete current
// projection and returns the first failure (host resolution, batch commit,
// receipt retention). Every failure is also logged, so the fire-and-forget
// wrapper above loses nothing.
func (d *Daemon) republishSessionShimProjection(ctx context.Context, orgID string) error {
	if d.shims == nil || d.sessionShimConfig().OnAdoptionBatch == nil || orgID == "" {
		return nil
	}
	// A caller can hold the spawner's lock, and a report needs the daemon's lock
	// before it lets go, so this must not wait. Reconciliation publishes instead.
	if !d.identityUse.TryRLock() {
		d.scheduleSessionShimReconciliation(orgID, sessionShimReconcileCauseIdentityReport)
		return errors.New("session shim: the worker identity is being replaced, publication follows")
	}
	defer d.identityUse.RUnlock()
	hostID, err := d.sessionShimHostID(ctx, orgID)
	if err != nil {
		slog.Warn("session shim: quarantine projection not published after host identity resolution failed",
			"org", orgID, "error", err)
		return fmt.Errorf("session shim: resolve host authority for republish: %w", err)
	}
	batch := d.sessionShimProjectionBatch(orgID, hostID)
	receipt, err := d.completeSessionShimAdoptionBatch(ctx, batch)
	if err != nil {
		var advanced *SessionShimAdoptionRevisionAdvanced
		if errors.As(err, &advanced) {
			// The control plane moved and this batch is NOT the batch that moved
			// it (an adoptable advance never reaches here — it returns a
			// receipt). Re-present the complete current projection at the
			// advanced revision, which is what one reconciliation pass does
			// after the refresher relearns the revision.
			d.scheduleSessionShimReconciliation(orgID, sessionShimReconcileCauseRevisionAdvanced)
		} else if errors.Is(err, errSessionShimAmbiguousBatchCommit) {
			// OUTCOME-UNKNOWN: the control plane may hold this batch and a
			// revision this daemon never learned. The beat keeps presenting
			// the last-committed projection meanwhile; reconciliation learns
			// the committed revision through the refresher and republishes
			// the complete batch. A trigger landing from inside the
			// reconciliation loop itself is deduplicated by the scope mark.
			d.scheduleSessionShimReconciliation(orgID, sessionShimReconcileCauseAmbiguous)
		}
		slog.Warn("session shim: quarantine projection not published",
			"org", orgID, "adopted", len(batch.Adopted), "quarantined", len(batch.Quarantined),
			"tombstoned", len(batch.Tombstoned), "cleared", len(batch.Cleared), "error", err)
		return err
	}
	// Committing a batch advances the host's adoption revision. The heartbeat
	// attests the revision this daemon believes it is at, and the platform
	// refuses — and demotes the host — when the two disagree. So a republish
	// that does not retain its own receipt trades one divergence for another.
	//
	// This batch activates no new carrier, so it creates no new heartbeat fence.
	// If an older carrier activation is already waiting, the republish advances
	// that pending cursor to the confirmed revision in the same atomic retention.
	if revisionErr := d.retainRepublishedSessionShimReceipt(orgID, batch, receipt); revisionErr != nil {
		slog.Warn("session shim: adoption revision not retained after republishing the projection",
			"org", orgID, "error", revisionErr)
		return revisionErr
	}
	slog.Info("session shim: republished the durable projection after a quarantine change",
		"org", orgID, "adopted", len(batch.Adopted), "quarantined", len(batch.Quarantined),
		"revision", receipt.AdoptionRevision)
	// Every batch commit demotes the receiver's readiness for this host until
	// a beat re-attests the committed revision and quarantine set. Left to the
	// periodic ticker that beat arrives up to a whole interval late, and for
	// that window the host refuses every poll. Ring it now — detached, because
	// this republish can run INSIDE a beat's own projection build (the
	// tombstone reconcile runs there) and the beat lane serializes its sends.
	d.ringSessionShimHeartbeatDetached()
	return nil
}

// ringSessionShimHeartbeatDetached rings one immediate beat on a goroutine of
// its own, bounded by one callback timeout.
//
// Detached is the point, not a convenience: the callers are republish paths
// that may already hold the publication barrier (a reconciliation pass) or run
// on the heartbeat lane's own goroutine (a tombstone handoff inside the
// projection build), and a synchronous SendNow from either would wait on a lock
// the caller holds. The beat still carries exactly the projection the daemon
// holds when it composes, which is at or past the republish that rang it.
func (d *Daemon) ringSessionShimHeartbeatDetached() {
	timeout := d.sessionShimConfig().callbackTimeout()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		d.ringSessionShimPostActivationHeartbeat(ctx)
	}()
}

// sortSessionShimAdoptionOutcomes puts a batch's adopted set in the exact order
// the platform's own comparator defines, rather than leaking Go map order.
//
// The receiving side re-checks the order and refuses a batch that disagrees, so
// the two comparators must be the same comparator. This one omitted
// ControllerGeneration, which the platform's includes: two adopted entries for
// one shim incarnation differing only in generation could be emitted in an
// order the platform rejects. SortQuarantined already keys on the full tuple.
func sortSessionShimAdoptionOutcomes(in []SessionShimAdoptionOutcome) {
	sort.Slice(in, func(i, j int) bool {
		a, b := in[i].Evidence, in[j].Evidence
		if a.Identity.OrgID != b.Identity.OrgID {
			return a.Identity.OrgID < b.Identity.OrgID
		}
		if a.Identity.SessionID != b.Identity.SessionID {
			return a.Identity.SessionID < b.Identity.SessionID
		}
		if a.ShimID != b.ShimID {
			return a.ShimID < b.ShimID
		}
		if a.ProcessEpoch != b.ProcessEpoch {
			return a.ProcessEpoch < b.ProcessEpoch
		}
		return a.ControllerGeneration < b.ControllerGeneration
	})
}

// sortSessionShimAdoptionBatch puts every section of one batch in the exact
// order the receiver's comparator defines.
func sortSessionShimAdoptionBatch(batch *SessionShimAdoptionBatch) {
	sortSessionShimAdoptionOutcomes(batch.Adopted)
	sessionshim.SortQuarantined(batch.Quarantined)
	sortSessionShimTerminalEvidence(batch.Tombstoned)
	sortSessionShimClearedQuarantines(batch.Cleared)
}

// sortSessionShimTerminalEvidence orders a batch's tombstoned set by the same
// tuple as every other section. A terminal entry carries no controller
// generation, so the lineage correlation is the whole key.
func sortSessionShimTerminalEvidence(in []SessionShimTerminalEvidence) {
	// Stable: the key ends at the process epoch, so two entries for one exact
	// incarnation compare equal and an unstable sort could reorder them between
	// two publications of the same set — which the receiver reads as a changed
	// batch.
	sort.SliceStable(in, func(i, j int) bool {
		a, b := in[i], in[j]
		if a.Identity.OrgID != b.Identity.OrgID {
			return a.Identity.OrgID < b.Identity.OrgID
		}
		if a.Identity.SessionID != b.Identity.SessionID {
			return a.Identity.SessionID < b.Identity.SessionID
		}
		if a.ShimID != b.ShimID {
			return a.ShimID < b.ShimID
		}
		return a.ProcessEpoch < b.ProcessEpoch
	})
}

func (d *Daemon) completeLaunchedSessionShimAdoptionBatch(
	ctx context.Context,
	evidence SessionShimAdoptionEvidence,
	receipt SessionShimAdoptionReceipt,
) (SessionShimAdoptionBatchReceipt, error) {
	if d.sessionShimConfig().OnAdoptionBatch == nil {
		return SessionShimAdoptionBatchReceipt{}, nil
	}
	batch := d.sessionShimProjectionBatch(evidence.Identity.OrgID, evidence.HostID)
	if evidence.CarrierCompatible {
		batch.Adopted = append(batch.Adopted, SessionShimAdoptionOutcome{
			Evidence: cloneSessionShimAdoptionEvidence(evidence), Receipt: cloneSessionShimAdoptionReceipt(receipt),
		})
	} else {
		batch.Quarantined = append(batch.Quarantined, sessionshim.QuarantinedSession{
			OrgID: evidence.Identity.OrgID, SessionID: evidence.Identity.SessionID,
			ShimID: evidence.ShimID, ProcessEpoch: evidence.ProcessEpoch,
			ControllerGeneration: evidence.ControllerGeneration,
			Reason:               sessionShimCarrierQuarantineReason(evidence.CarrierIncompatibility), ConsumesCapacity: true,
		})
	}
	return d.completeSessionShimAdoptionBatch(ctx, batch)
}

func cloneSessionShimScopeCredentialReceipt(in SessionShimScopeCredentialReceipt) SessionShimScopeCredentialReceipt {
	return in
}

func sortSessionShimScopeReceipts(in []SessionShimScopeCredentialReceipt) {
	sort.Slice(in, func(i, j int) bool { return in[i].Scope < in[j].Scope })
}

func validateSessionShimScopeReceipts(in []SessionShimScopeCredentialReceipt) error {
	for i, receipt := range in {
		if receipt.Scope == "" || receipt.WorkerHostID == "" || receipt.AdoptionRevision == "" {
			return fmt.Errorf("session shim: recovery scope receipt %d is incomplete", i)
		}
		if receipt.WorkerHostID == "daemon" {
			return fmt.Errorf("session shim: recovery scope %q uses a reserved stable host authority", receipt.Scope)
		}
		if i > 0 && in[i-1].Scope >= receipt.Scope {
			return errors.New("session shim: recovery scope receipts must be strictly ordered without duplicates")
		}
	}
	return nil
}

func (d *Daemon) retainSessionShimCredentialReceipts(receipts []SessionShimScopeCredentialReceipt) error {
	if !d.sessionShimEnabled() {
		return nil
	}
	cloned := append([]SessionShimScopeCredentialReceipt(nil), receipts...)
	sortSessionShimScopeReceipts(cloned)
	if err := validateSessionShimScopeReceipts(cloned); err != nil {
		return err
	}
	for _, receipt := range cloned {
		if err := d.validateControllerAlias(receipt.WorkerHostID, "stable host id"); err != nil {
			return err
		}
	}
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	for _, receipt := range cloned {
		if prior, ok := d.shims.credentialReceipts[receipt.Scope]; ok && prior != receipt {
			return fmt.Errorf("session shim: recovery scope %q changed authority or adoption revision", receipt.Scope)
		}
		d.shims.credentialReceipts[receipt.Scope] = cloneSessionShimScopeCredentialReceipt(receipt)
	}
	return nil
}

func (d *Daemon) sessionShimCredentialReceipts() []SessionShimScopeCredentialReceipt {
	if d.shims == nil {
		return nil
	}
	d.shims.mu.RLock()
	out := make([]SessionShimScopeCredentialReceipt, 0, len(d.shims.credentialReceipts))
	for _, receipt := range d.shims.credentialReceipts {
		out = append(out, cloneSessionShimScopeCredentialReceipt(receipt))
	}
	d.shims.mu.RUnlock()
	sortSessionShimScopeReceipts(out)
	return out
}

func (d *Daemon) updateSessionShimAdoptionRevision(scope, revision string, heartbeatAckPending bool) error {
	if !d.sessionShimEnabled() {
		return nil
	}
	if revision == "" {
		return errors.New("session shim: adoption revision is required")
	}
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	return d.updateSessionShimAdoptionRevisionLocked(scope, revision, heartbeatAckPending)
}

// updateSessionShimAdoptionRevisionLocked advances retained scope authority.
// Callers hold d.shims.mu so compound transitions can move every local mirror
// of one confirmed receipt atomically.
func (d *Daemon) updateSessionShimAdoptionRevisionLocked(scope, revision string, heartbeatAckPending bool) error {
	receipt, ok := d.shims.credentialReceipts[scope]
	if !ok {
		return fmt.Errorf("session shim: no credential receipt retained for scope %q", scope)
	}
	receipt.AdoptionRevision = revision
	d.shims.credentialReceipts[scope] = receipt
	if heartbeatAckPending {
		d.shims.pendingHeartbeatAcks[scope] = revision
		// The lifecycle state and spawner are already closed. Publish the atomic
		// admission fence in the same critical section as the exact revision so a
		// heartbeat can never observe one without the other.
		d.sessionShimReadinessWithdrawn.Store(true)
	}
	return nil
}

// retainRepublishedSessionShimReceipt moves every local mirror of one confirmed
// scope receipt under the same lock. Carrier activation publishes the complete
// batch-receipt set, so exposing a new credential revision beside an older batch
// receipt would let another scope activate against a half-updated view.
func (d *Daemon) retainRepublishedSessionShimReceipt(
	scope string,
	batch SessionShimAdoptionBatch,
	receipt SessionShimAdoptionBatchReceipt,
) error {
	if !d.sessionShimEnabled() {
		return nil
	}
	if receipt.AdoptionRevision == "" {
		return errors.New("session shim: adoption revision is required")
	}
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	if err := d.updateSessionShimAdoptionRevisionLocked(scope, receipt.AdoptionRevision, false); err != nil {
		return err
	}
	d.shims.batchReceipts[scope] = receipt
	// A republish activates no new carrier, but it supersedes any older pending
	// heartbeat revision for this scope. The composing callback releases all
	// retained remote activations through the acknowledged revision, so advancing
	// this cursor preserves that release while making the next exact beat match.
	if _, pending := d.shims.pendingHeartbeatAcks[scope]; pending {
		d.shims.pendingHeartbeatAcks[scope] = receipt.AdoptionRevision
	}
	// Resolve only from terminal evidence in the exact batch that this receipt
	// confirms. Live tombstoned state can advance while the callback is in
	// flight; consulting it here would let an older receipt authorize a newer
	// terminal disposition it never carried.
	resolvedFailure := false
	for failed := range d.shims.failedActivations {
		if failed.identity.OrgID != scope {
			continue
		}
		for _, evidence := range batch.Tombstoned {
			terminal := evidence.Tombstone
			if terminal.GroupReaped && terminal.Identity() == failed.identity && terminal.ShimID == failed.shimID &&
				terminal.ProcessEpoch == failed.processEpoch {
				delete(d.shims.failedActivations, failed)
				resolvedFailure = true
				break
			}
		}
	}
	// The failed activation's own revision may already be acknowledged. The
	// terminal revision that resolves it still needs its exact heartbeat before
	// admission reopens, whichever scope beats first.
	if resolvedFailure && d.sessionShimReadinessWithdrawn.Load() {
		d.shims.pendingHeartbeatAcks[scope] = receipt.AdoptionRevision
	}
	return nil
}

func (d *Daemon) validateAndRetainSessionShimRefreshReceipt(result *RefreshTokenResult) error {
	if !d.sessionShimEnabled() {
		return nil
	}
	scope := d.sessionShimConfig().orgID()
	// A refresh installs recovery credentials. Readiness is deliberately not a
	// precondition here: a degraded heartbeat is the evidence that starts the
	// reconciliation this credential is required to perform. Claims and
	// adoption preparation retain their readiness gates.
	if result == nil || result.SessionShim == nil {
		return errors.New("session shim: refresh omitted credential receipt")
	}
	receipt := result.SessionShim
	// The receiver's readiness may lag this process after a degraded beat.
	// Requiring the two states to agree would prevent installing the very
	// credentials needed to publish recovery. This receipt renews credentials;
	// it neither grants adoption nor changes the local readiness fence. The
	// refresher has already checked the exact controller/protocol attestation.
	if receipt.State != SessionShimCredentialStateRecovering && receipt.State != SessionShimCredentialStateReady {
		return fmt.Errorf("session shim: refresh receipt has invalid state %q", receipt.State)
	}
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	prior, ok := d.shims.credentialReceipts[scope]
	if !ok {
		if d.shims.declaringComposition {
			// The refresh that declares a deferred composition IS the round
			// trip that establishes this scope's host authority. There is
			// nothing retained yet to compare against, and retention is the
			// installer's next step — see declareSessionShimComposition.
			return nil
		}
		return fmt.Errorf("session shim: no retained credential receipt for refresh scope %q", scope)
	}
	if prior.WorkerHostID != receipt.WorkerHostID {
		return errors.New("session shim: refresh changed stable host authority")
	}
	prior.AdoptionRevision = receipt.AdoptionRevision
	d.shims.credentialReceipts[scope] = prior
	return nil
}

func sessionShimCarrierActivationFor(evidence SessionShimAdoptionEvidence) (SessionShimCarrierActivation, bool, error) {
	raw, ok := evidence.Extensions.Get(shimwire.ExtCarrierEpoch)
	if !ok {
		return SessionShimCarrierActivation{}, false, nil
	}
	epoch, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || epoch == 0 || strconv.FormatUint(epoch, 10) != raw {
		return SessionShimCarrierActivation{}, false, errors.New("session shim: carrier_epoch must be a canonical positive uint64")
	}
	return SessionShimCarrierActivation{
		OrgID: evidence.Identity.OrgID, SessionID: evidence.Identity.SessionID, CarrierEpoch: epoch,
	}, true, nil
}

func sortSessionShimCarrierActivations(in []SessionShimCarrierActivation) {
	sort.Slice(in, func(i, j int) bool {
		if in[i].OrgID != in[j].OrgID {
			return in[i].OrgID < in[j].OrgID
		}
		if in[i].SessionID != in[j].SessionID {
			return in[i].SessionID < in[j].SessionID
		}
		return in[i].CarrierEpoch < in[j].CarrierEpoch
	})
}

func exactSessionShimCarrierActivationSet(a, b []SessionShimCarrierActivation) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (d *Daemon) beginStagedSessionShimSnapshot(id sessionshim.Identity) error {
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	if _, pending := d.shims.pendingSnapshots[id]; d.shims.stagingSnapshots[id] || pending {
		return errors.New("session shim: a mandatory carrier Snapshot is already staged")
	}
	d.shims.stagingSnapshots[id] = true
	d.shims.activationGates[id] = newShimAdoptionGate()
	return nil
}

func (d *Daemon) cancelStagedSessionShimSnapshot(id sessionshim.Identity) {
	d.shims.mu.Lock()
	delete(d.shims.stagingSnapshots, id)
	delete(d.shims.pendingSnapshots, id)
	gate := d.shims.activationGates[id]
	delete(d.shims.activationGates, id)
	d.shims.mu.Unlock()
	gate.finish(false)
}

func (d *Daemon) failPendingSessionShimActivations() {
	d.shims.mu.Lock()
	gates := make([]*shimAdoptionGate, 0, len(d.shims.activationGates))
	for _, gate := range d.shims.activationGates {
		gates = append(gates, gate)
	}
	d.shims.stagingSnapshots = make(map[sessionshim.Identity]bool)
	d.shims.pendingSnapshots = make(map[sessionshim.Identity]sessionshim.ControllerEvent)
	d.shims.activationGates = make(map[sessionshim.Identity]*shimAdoptionGate)
	d.shims.mu.Unlock()
	for _, gate := range gates {
		gate.finish(false)
	}
}

func (d *Daemon) retainStagedSessionShimSnapshot(id sessionshim.Identity, event sessionshim.ControllerEvent) (*shimAdoptionGate, bool) {
	d.shims.mu.Lock()
	defer d.shims.mu.Unlock()
	if !d.shims.stagingSnapshots[id] || event.Kind != sessionshim.EventHostFrame ||
		event.FrameType != attachwire.TypeSnapshot || event.RequestID == 0 {
		return nil, false
	}
	delete(d.shims.stagingSnapshots, id)
	if _, pending := d.shims.pendingSnapshots[id]; pending {
		return d.shims.activationGates[id], false
	}
	d.shims.pendingSnapshots[id] = event
	return d.shims.activationGates[id], true
}

func (d *Daemon) isStagedSessionShimSnapshot(id sessionshim.Identity, event sessionshim.ControllerEvent) bool {
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return d.shims.stagingSnapshots[id] && event.Kind == sessionshim.EventHostFrame &&
		event.FrameType == attachwire.TypeSnapshot && event.RequestID != 0
}

func (d *Daemon) waitStagedSessionShimSnapshot(ctx context.Context, id sessionshim.Identity, sequence uint64) error {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		d.shims.mu.RLock()
		event, ok := d.shims.pendingSnapshots[id]
		d.shims.mu.RUnlock()
		if ok {
			if event.Kind != sessionshim.EventHostFrame || event.FrameType != attachwire.TypeSnapshot ||
				event.RequestID == 0 || event.Seq != sequence {
				return errors.New("session shim: staged mandatory Snapshot does not match the emitting result")
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("session shim: wait for staged mandatory Snapshot: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (d *Daemon) sessionShimPublishedBatchReceipts() []SessionShimPublishedBatchReceipt {
	d.shims.mu.RLock()
	out := make([]SessionShimPublishedBatchReceipt, 0, len(d.shims.batchReceipts))
	for scope, receipt := range d.shims.batchReceipts {
		out = append(out, SessionShimPublishedBatchReceipt{
			Scope: scope, AdoptionRevision: receipt.AdoptionRevision,
		})
	}
	d.shims.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Scope < out[j].Scope })
	return out
}

// sessionShimActivationReadiness reports the host-wide reason no carrier may be
// activated now, if there is one.
func (d *Daemon) sessionShimActivationReadiness() error {
	if d.sessionShimReadinessWithdrawn.Load() {
		d.shims.mu.RLock()
		awaitingPublicationHeartbeat := len(d.shims.pendingHeartbeatAcks) > 0
		d.shims.mu.RUnlock()
		if !awaitingPublicationHeartbeat {
			return errors.New("session shim: proof-v2 readiness is withdrawn")
		}
	}
	if err := d.sessionShimReadinessGate(sessionShimReadinessCadence); err != nil {
		d.withdrawSessionShimProofV2Readiness()
		return fmt.Errorf("session shim: proof-v2 activation readiness: %w", err)
	}
	return nil
}

// publishedSessionShimCarrier returns the carrier one published entry still has
// to activate. It reports false when the entry has none.
func (d *Daemon) publishedSessionShimCarrier(id sessionshim.Identity, entry adoptedShim) (SessionShimCarrierActivation, bool, error) {
	none := SessionShimCarrierActivation{}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	current, adopted := d.shims.adopted[id]
	if !adopted || current.controller != entry.controller {
		return none, false, fmt.Errorf("session shim: carrier activation publication is not the current adopted entry for %s", id)
	}
	_, pendingSnapshot := d.shims.pendingSnapshots[id]
	carrier, ok, err := sessionShimCarrierActivationFor(entry.adoption)
	if err != nil {
		return none, false, err
	}
	candidate := ok && entry.adoption.CarrierCompatible
	switch {
	case !pendingSnapshot && current.consumedRecovery == nil:
		if candidate && !current.carrierActivationResolved {
			return none, false, fmt.Errorf("session shim: published carrier candidate has no pending Snapshot or consumed recovery for %s", id)
		}
		return none, false, nil
	case candidate:
		return carrier, true, nil
	case entry.adoption.CarrierCompatible && d.sessionShimConfig().RequireAuthoritativeSnapshot:
		return none, false, errors.New("session shim: authoritative Snapshot carrier omitted carrier_epoch")
	default:
		return none, false, nil
	}
}

// activatePublishedSessionShimCarriers activates every carrier of one dynamic
// publication, or fails. The startup pass publishes many unrelated sessions at
// once and uses activateStartupSessionShimCarriers instead.
func (d *Daemon) activatePublishedSessionShimCarriers(
	ctx context.Context,
	entries map[sessionshim.Identity]adoptedShim,
) error {
	if err := d.sessionShimActivationReadiness(); err != nil {
		return err
	}
	carriers := make([]SessionShimCarrierActivation, 0, len(entries))
	for id, entry := range entries {
		carrier, needed, err := d.publishedSessionShimCarrier(id, entry)
		if err != nil {
			return err
		}
		if needed {
			carriers = append(carriers, carrier)
		}
	}
	sortSessionShimCarrierActivations(carriers)
	for i := 1; i < len(carriers); i++ {
		if carriers[i-1] == carriers[i] {
			return errors.New("session shim: duplicate carrier activation correlation")
		}
	}
	if len(carriers) == 0 {
		d.shims.mu.RLock()
		pending := len(d.shims.pendingSnapshots)
		d.shims.mu.RUnlock()
		if pending != 0 {
			return errors.New("session shim: staged Snapshot has no carrier activation correlation")
		}
		d.shims.mu.Lock()
		d.shims.carrierActivationComplete = true
		d.shims.mu.Unlock()
		return nil
	}
	activated, err := d.askSessionShimCarrierActivation(ctx, carriers)
	if err != nil {
		return err
	}
	activatedSet := make([]SessionShimCarrierActivation, len(activated))
	for i := range activated {
		activatedSet[i] = activated[i].Activation
	}
	if !exactSessionShimCarrierActivationSet(carriers, activatedSet) {
		return errors.New("session shim: carrier activation callback did not return the exact complete set")
	}
	d.shims.mu.RLock()
	staged := len(d.shims.pendingSnapshots)
	for _, carrier := range carriers {
		if _, own := d.shims.pendingSnapshots[sessionshim.Identity{OrgID: carrier.OrgID, SessionID: carrier.SessionID}]; own {
			staged--
		}
	}
	d.shims.mu.RUnlock()
	if staged != 0 {
		return errors.New("session shim: carrier activation left a staged Snapshot unresolved")
	}
	if err := d.settleSessionShimCarrierActivations(entries, activated); err != nil {
		return err
	}
	d.shims.mu.Lock()
	d.shims.carrierActivationComplete = true
	d.shims.mu.Unlock()
	return nil
}

// askSessionShimCarrierActivation makes one OnAdoptionPublished call for carriers
// and returns its receipts in carrier order. Receipts may accompany an error.
func (d *Daemon) askSessionShimCarrierActivation(
	ctx context.Context,
	carriers []SessionShimCarrierActivation,
) ([]SessionShimCarrierActivationReceipt, error) {
	hook := d.sessionShimConfig().OnAdoptionPublished
	if hook == nil {
		return nil, errors.New("session shim: carrier candidates require OnAdoptionPublished")
	}
	batches := d.sessionShimPublishedBatchReceipts()
	batchScopes := make(map[string]bool, len(batches))
	for _, batch := range batches {
		if batch.Scope == "" || batch.AdoptionRevision == "" {
			return nil, errors.New("session shim: carrier activation is missing a complete published batch receipt")
		}
		batchScopes[batch.Scope] = true
	}
	for _, carrier := range carriers {
		if !batchScopes[carrier.OrgID] {
			return nil, fmt.Errorf("session shim: carrier activation has no published batch for organization %q", carrier.OrgID)
		}
	}
	publication := SessionShimAdoptionPublication{
		ControllerID: d.controllerID(),
		Batches:      batches,
		Carriers:     append([]SessionShimCarrierActivation(nil), carriers...),
	}
	callbackCtx, cancel := d.sessionShimCallbackContext(ctx)
	defer cancel()
	activated, err := hook(callbackCtx, publication)
	activated = append([]SessionShimCarrierActivationReceipt(nil), activated...)
	sort.Slice(activated, func(i, j int) bool {
		a, b := activated[i].Activation, activated[j].Activation
		if a.OrgID != b.OrgID {
			return a.OrgID < b.OrgID
		}
		if a.SessionID != b.SessionID {
			return a.SessionID < b.SessionID
		}
		return a.CarrierEpoch < b.CarrierEpoch
	})
	return activated, err
}

// settleSessionShimCarrierActivations records activated carriers of published
// entries. Each receipt must resolve the exact staged Snapshot or consumed
// recovery of the entry it names; the first that does not fails the call.
func (d *Daemon) settleSessionShimCarrierActivations(
	entries map[sessionshim.Identity]adoptedShim,
	activated []SessionShimCarrierActivationReceipt,
) error {
	type resolvedActivation struct {
		id                  sessionshim.Identity
		sequence            uint64
		requestID           uint64
		gate                *shimAdoptionGate
		ctrl                *sessionshim.Controller
		consumedRecovery    bool
		recoveryPreStageAck uint64
		recoveryReceipt     SessionShimAdoptionReceipt
	}
	resolved := make([]resolvedActivation, 0, len(activated))
	d.shims.mu.Lock()
	for _, activation := range activated {
		id := sessionshim.Identity{
			OrgID: activation.Activation.OrgID, SessionID: activation.Activation.SessionID,
		}
		event, ok := d.shims.pendingSnapshots[id]
		entry, adopted := d.shims.adopted[id]
		published, wasPublished := entries[id]
		if !adopted || !wasPublished || entry.controller != published.controller {
			d.shims.mu.Unlock()
			return fmt.Errorf("session shim: carrier_active ack did not resolve the current adopted entry for %s", id)
		}
		recovery := entry.consumedRecovery
		if recovery == nil && ok && event.Kind == sessionshim.EventHostFrame &&
			event.FrameType == attachwire.TypeSnapshot && event.RequestID != 0 && activation.AckSeq == event.Seq {
			resolved = append(resolved, resolvedActivation{
				id: id, sequence: event.Seq, requestID: event.RequestID,
				gate: d.shims.activationGates[id], ctrl: entry.controller,
			})
			continue
		}
		if ok || recovery == nil || recovery.stagedHighWater == 0 ||
			activation.AckSeq != recovery.stagedHighWater || recovery.preStageAckSeq >= recovery.stagedHighWater ||
			len(recovery.adoptionReceipt.DurableCorrelation) == 0 ||
			!bytes.Equal(recovery.adoptionReceipt.DurableCorrelation, entry.adoptionReceipt.DurableCorrelation) ||
			published.consumedRecovery == nil ||
			published.consumedRecovery.preStageAckSeq != recovery.preStageAckSeq ||
			published.consumedRecovery.stagedHighWater != recovery.stagedHighWater ||
			!bytes.Equal(published.consumedRecovery.adoptionReceipt.DurableCorrelation, recovery.adoptionReceipt.DurableCorrelation) {
			d.shims.mu.Unlock()
			return fmt.Errorf("session shim: carrier_active ack did not exactly resolve the staged Snapshot or consumed recovery for %s", id)
		}
		resolved = append(resolved, resolvedActivation{
			id: id, sequence: recovery.stagedHighWater, ctrl: entry.controller,
			consumedRecovery: true, recoveryPreStageAck: recovery.preStageAckSeq,
			recoveryReceipt: cloneSessionShimAdoptionReceipt(recovery.adoptionReceipt),
		})
	}
	d.shims.mu.Unlock()
	for _, activation := range resolved {
		var acknowledger sessionShimCursorAcknowledger
		if activation.ctrl != nil {
			acknowledger = activation.ctrl
		}
		if err := d.recordShimForwardedSeqForController(activation.id, acknowledger, activation.sequence); err != nil {
			return fmt.Errorf("session shim: persist staged Snapshot acknowledgement for %s: %w", activation.id, err)
		}
	}
	d.shims.mu.Lock()
	for _, activation := range resolved {
		if activation.consumedRecovery {
			current, adopted := d.shims.adopted[activation.id]
			recovery := current.consumedRecovery
			if !adopted || current.controller != activation.ctrl || recovery == nil ||
				recovery.preStageAckSeq != activation.recoveryPreStageAck ||
				recovery.stagedHighWater != activation.sequence ||
				!bytes.Equal(recovery.adoptionReceipt.DurableCorrelation, activation.recoveryReceipt.DurableCorrelation) ||
				!bytes.Equal(current.adoptionReceipt.DurableCorrelation, activation.recoveryReceipt.DurableCorrelation) {
				d.shims.mu.Unlock()
				return fmt.Errorf("session shim: consumed recovery changed while persisting acknowledgement for %s", activation.id)
			}
			current.consumedRecovery = nil
			current.carrierActivationResolved = true
			d.shims.adopted[activation.id] = current
			d.shims.clearFailedActivationLocked(shimIncarnationFor(current.adoption))
			continue
		}
		current, pending := d.shims.pendingSnapshots[activation.id]
		if !pending || current.Seq != activation.sequence || current.RequestID != activation.requestID ||
			d.shims.activationGates[activation.id] != activation.gate {
			d.shims.mu.Unlock()
			return fmt.Errorf("session shim: staged Snapshot changed while persisting acknowledgement for %s", activation.id)
		}
		delete(d.shims.pendingSnapshots, activation.id)
		delete(d.shims.activationGates, activation.id)
		entry, adopted := d.shims.adopted[activation.id]
		if !adopted || entry.controller != activation.ctrl || entry.carrierActivationResolved {
			d.shims.mu.Unlock()
			return fmt.Errorf("session shim: adopted carrier changed while completing activation for %s", activation.id)
		}
		entry.carrierActivationResolved = true
		d.shims.adopted[activation.id] = entry
		d.shims.clearFailedActivationLocked(shimIncarnationFor(entry.adoption))
	}
	d.shims.mu.Unlock()
	for _, activation := range resolved {
		activation.gate.finish(true)
	}
	return nil
}

// SessionShimOccupancy returns how many capacity slots per-session shims hold.
//
// Adopted AND quarantined shims count. §D7 is explicit that a quarantined shim
// is still occupied capacity: its harness is running, this daemon simply has no
// authority over it. Excluding it would advertise slots that are physically in
// use and let the host claim work it cannot actually run. A session held for a
// setup that is still to come runs as well.
func (d *Daemon) SessionShimOccupancy() int {
	if d.shims == nil {
		return 0
	}
	d.reconcileQuarantinedTombstones()
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return len(d.shims.adopted) + len(d.shims.quarantined) + len(d.pendingSessionShimHoldsNotAdoptedLocked())
}

// wireShimAdmission makes spawner admission see shim-held sessions: their
// slots through ExternalOccupancy, so a restarted daemon does not accept
// against cores its surviving shims already use, and their ids through
// ExternalOwnedSessionIDs, so a re-dispatched session id already live under a
// shim is refused instead of launched a second time. The ids deliberately do
// NOT go through ExternalSessionIDs: that hook is also charged as capacity,
// and ExternalOccupancy already charges every shim, so one shim would hold two
// slots. Both suppliers run under the spawner mutex and take only the
// shim-state lock, so neither reenters the spawner.
func (d *Daemon) wireShimAdmission(opts *SpawnerOptions) {
	priorOwned := opts.ExternalOwnedSessionIDs
	opts.ExternalOwnedSessionIDs = func() []string {
		var ids []string
		if priorOwned != nil {
			ids = append(ids, priorOwned()...)
		}
		return append(ids, d.shimOwnedSessionIDs()...)
	}
	if opts.ExternalOccupancy == nil {
		opts.ExternalOccupancy = d.SessionShimOccupancy
	}
}

// shimOwnedSessionIDs reports the session ids currently held under
// per-session shim ownership — adopted and quarantined alike — so the
// spawner's duplicate-accept guard sees the ids the spawner's own registry
// never holds (their slots are charged by SessionShimOccupancy). A
// quarantined lineage still owns its session id: its harness is running, and
// re-dispatching that id would run the session twice.
func (d *Daemon) shimOwnedSessionIDs() []string {
	if d.shims == nil {
		return nil
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	seen := make(map[string]struct{}, len(d.shims.adopted)+len(d.shims.quarantined))
	for id := range d.shims.adopted {
		seen[id.SessionID] = struct{}{}
	}
	for _, q := range d.shims.quarantined {
		seen[q.SessionID] = struct{}{}
	}
	for id := range d.shims.pendingHolds {
		seen[id.SessionID] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	return out
}

// AdoptedSessionShims returns the identities currently under this daemon's
// control, for host diagnostics.
func (d *Daemon) AdoptedSessionShims() []sessionshim.Identity {
	if d.shims == nil {
		return nil
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	out := make([]sessionshim.Identity, 0, len(d.shims.adopted))
	for id := range d.shims.adopted {
		out = append(out, id)
	}
	return out
}

// SessionShimBinding is one adopted lineage's carrier-bind state.
//
// It is the observable an embedder needs to know WHEN to call
// RebindAdoptedSessionShim: a lineage that is adopted, live, and silent because
// its carrier binding never completed after the carrier returned looks exactly
// like a healthy one in every other projection.
type SessionShimBinding struct {
	// Identity is the lifecycle identity this row describes.
	Identity sessionshim.Identity
	// CarrierBound reports whether this daemon currently believes the carrier
	// binding holds. It is true from adoption and false from the moment the
	// controller stream closes, whichever side closed it, until a re-adoption
	// or a rebind restores it.
	CarrierBound bool
	// BoundAt is when the binding was last established, or the zero time.
	BoundAt time.Time
	// LastCarrierLossAt is when the binding was last LOST, or the zero time. It
	// is stamped on that transition alone, so "how long has this lineage been
	// unbound" is answerable from it. It is stamped when the daemon handles the
	// loss, which can trail CarrierBound turning false.
	LastCarrierLossAt time.Time
	// KeepaliveExtensions is how many times the current re-adoption window has
	// had its orphan-clock extension honoured by the shim, and
	// LastOrphanDeadline is what the last honoured one re-armed to. Zero
	// extensions during a lineage-live window is the signature of a shim binary
	// that predates the keepalive contract: it will reap on its plain orphan
	// deadline mid-window, and this is the only surface that says so.
	KeepaliveExtensions int
	LastOrphanDeadline  time.Time
}

// AdoptedSessionShimBindings returns the carrier-bind state of every lineage
// currently under this daemon's control.
//
// AdoptedSessionShims answers membership and keeps its source-compatible
// signature; this answers membership PLUS bind state, which is the projection
// an embedder drives the rebind seam from. The same two fields also ride
// SessionShimDiagnostics, so an operator reading `host status` and an embedder
// reading this cannot disagree.
func (d *Daemon) AdoptedSessionShimBindings() []SessionShimBinding {
	if d.shims == nil {
		return nil
	}
	d.shims.mu.RLock()
	out := make([]SessionShimBinding, 0, len(d.shims.adopted))
	for id, entry := range d.shims.adopted {
		keepalive := d.shims.keepalives[id]
		out = append(out, SessionShimBinding{
			Identity:            id,
			CarrierBound:        entry.carrierHeld(),
			BoundAt:             unixNanoTime(entry.carrierBoundAtUnixNano),
			LastCarrierLossAt:   unixNanoTime(entry.carrierLostAtUnixNano),
			KeepaliveExtensions: keepalive.extensions,
			LastOrphanDeadline:  unixNanoTime(keepalive.lastDeadlineUnixNano),
		})
	}
	d.shims.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Identity.OrgID != out[j].Identity.OrgID {
			return out[i].Identity.OrgID < out[j].Identity.OrgID
		}
		return out[i].Identity.SessionID < out[j].Identity.SessionID
	})
	return out
}

// unixNanoTime turns a stored Unix-nanosecond stamp into a time, keeping the
// zero stamp as the zero time rather than 1970 — "never happened" and "happened
// at the epoch" are different answers.
func unixNanoTime(unixNano int64) time.Time {
	if unixNano == 0 {
		return time.Time{}
	}
	return time.Unix(0, unixNano)
}

// QuarantinedSessions returns the bounded quarantine projection for host status
// and heartbeat payloads (§D7). The same projection reaches both surfaces, so an
// operator reading `host status` and a consumer reading a beat cannot disagree
// about what is quarantined.
func (d *Daemon) QuarantinedSessions() []sessionshim.QuarantinedSession {
	if d.shims == nil {
		return nil
	}
	d.reconcileQuarantinedTombstones()
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	if len(d.shims.quarantined) == 0 {
		return nil
	}
	out := make([]sessionshim.QuarantinedSession, len(d.shims.quarantined))
	copy(out, d.shims.quarantined)
	return out
}

// SessionShimAdoptionComplete reports whether the §D4 pass finished.
//
// Readiness reads this. Adoption disabled reads as complete, because a daemon
// that never adopts has nothing left to discover.
func (d *Daemon) SessionShimAdoptionComplete() bool {
	if d.shims == nil {
		return true
	}
	if !d.sessionShimConfig().EnableAdoption {
		return true
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return d.shims.adoptionComplete
}

// SessionShimOwnershipEnabled reports whether this daemon's resolved
// session-shim configuration enables ownership of new sessions (§D11 step
// 2). The upgrade acceptance probe reads the posture its selection-rule
// answer was taken under through this, rather than trusting the two flags
// it configured: a probe daemon whose composition never settled must read
// stale, never red.
func (d *Daemon) SessionShimOwnershipEnabled() bool {
	return d.sessionShimConfig().EnableOwnership
}

// SessionShimHeadlessOwnershipEnabled reports whether this daemon's resolved
// session-shim configuration enables launching non-interactive (headless)
// seats under per-session shim ownership.
func (d *Daemon) SessionShimHeadlessOwnershipEnabled() bool {
	return d.sessionShimConfig().EnableHeadlessOwnership
}

// SessionShimAdoptionEnabled reports whether this daemon's resolved
// session-shim configuration enables the startup adoption pass (§D11 step
// 3). It is the ownership flag's companion in the probe posture above.
func (d *Daemon) SessionShimAdoptionEnabled() bool {
	return d.sessionShimConfig().EnableAdoption
}

// SessionShimCarrierActivationComplete reports remote D13 exact-set completion.
// It does not mean local viewer-mutation authority has been released: hosted
// composers do that per scope from OnCarrierActivationAcknowledged after the
// exact adoption revision heartbeat. Admission therefore also requires the
// heartbeat fence to be clear.
func (d *Daemon) SessionShimCarrierActivationComplete() bool {
	if d.shims == nil || !d.sessionShimConfig().EnableAdoption {
		return true
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return d.shims.carrierActivationComplete
}

// SessionShimHeartbeatProjection returns one coherent scope-local snapshot for
// the first and subsequent strict heartbeats. It never includes credentials,
// opaque composing receipts, paths, or display detail.
//
// It is the seam that resolves readiness for the host: the beat refreshes, and
// every other consumer reads that sample for the rest of the cadence. A
// resolver failure does not fail the projection — it degrades it to unknown, so
// the beat still goes out on schedule and this host stays visibly alive while
// the readiness dependency is down. Only a definite not-ready withdraws, and
// only a permanent misconfiguration refuses to produce a projection at all.
func (d *Daemon) SessionShimHeartbeatProjection(orgID string) (SessionShimHeartbeatProjection, error) {
	return d.sessionShimHeartbeatProjection(orgID, sessionShimReadinessResolveNow)
}

func (d *Daemon) sessionShimHeartbeatProjection(
	orgID string,
	maxAge time.Duration,
) (SessionShimHeartbeatProjection, error) {
	if !d.sessionShimEnabled() {
		return SessionShimHeartbeatProjection{}, nil
	}
	sample := d.sessionShimReadinessWithin(maxAge)
	if sample.blocking != nil && errors.Is(sample.blocking, ErrSessionShimReadinessMisconfigured) {
		d.withdrawSessionShimProofV2Readiness()
		return SessionShimHeartbeatProjection{}, sample.blocking
	}
	if sample.state == SessionShimReadinessNotReady {
		d.withdrawSessionShimProofV2Readiness()
	}
	d.reconcileQuarantinedTombstones()
	d.shims.mu.RLock()
	receipt, ok := d.shims.credentialReceipts[orgID]
	if !ok {
		d.shims.mu.RUnlock()
		return SessionShimHeartbeatProjection{}, fmt.Errorf("session shim: no heartbeat authority receipt for organization %q", orgID)
	}
	projection := SessionShimHeartbeatProjection{
		Enabled:             true,
		AdoptionComplete:    d.shims.adoptionComplete,
		WorkerHostID:        receipt.WorkerHostID,
		ControllerID:        d.controllerID(),
		AdoptionRevision:    receipt.AdoptionRevision,
		ReadinessState:      sample.state,
		ReadinessReason:     sample.reason,
		ReadinessObservedAt: sample.observedAt(),
		// Zero for every non-ready sample by construction, so a degraded beat
		// omits the five facts rather than republishing them as false.
		SessionShimCarrierProofV2Readiness: sample.readiness,
		QuarantinedSessions:                []SessionShimQuarantinedSession{},
	}
	if !d.shims.carrierActivationComplete {
		d.shims.mu.RUnlock()
		return SessionShimHeartbeatProjection{}, errors.New("session shim: carrier activation is not complete")
	}
	for _, q := range d.shims.quarantined {
		if q.OrgID != orgID {
			continue
		}
		projection.QuarantinedSessions = append(projection.QuarantinedSessions, SessionShimQuarantinedSession{
			OrgID: q.OrgID, SessionID: q.SessionID, ShimID: q.ShimID,
			ProcessEpoch: q.ProcessEpoch, ControllerGeneration: strconv.FormatUint(q.ControllerGeneration, 10),
			ProtocolMin: q.ProtocolMin, ProtocolMax: q.ProtocolMax,
			Reason: string(q.Reason), AgeSeconds: q.AgeSeconds, ConsumesCapacity: q.ConsumesCapacity,
		})
	}
	for id, entry := range d.shims.adopted {
		if id.OrgID != orgID || entry.adoption.CarrierCompatible {
			continue
		}
		hello := entry.controller.Hello()
		projection.QuarantinedSessions = append(projection.QuarantinedSessions, SessionShimQuarantinedSession{
			OrgID: id.OrgID, SessionID: id.SessionID, ShimID: entry.shimID,
			ProcessEpoch: hello.ProcessEpoch, ControllerGeneration: strconv.FormatUint(entry.adoption.ControllerGeneration, 10),
			ProtocolMin: hello.Min, ProtocolMax: hello.Max,
			Reason: string(sessionShimCarrierQuarantineReason(entry.adoption.CarrierIncompatibility)), ConsumesCapacity: true,
		})
	}
	d.shims.mu.RUnlock()
	sort.Slice(projection.QuarantinedSessions, func(i, j int) bool {
		return sessionShimQuarantineLess(projection.QuarantinedSessions[i], projection.QuarantinedSessions[j])
	})
	if err := projection.validateReady(); err != nil {
		return SessionShimHeartbeatProjection{}, err
	}
	return projection, nil
}

// SessionShimDiagnostics returns the bounded secret-free ownership projection
// shared by localhost status and doctor. Adopted correlations come from the
// authenticated live Controller.Hello plus durable forwarded sequence; every
// quarantined correlation is retained separately and capacity-charged.
func (d *Daemon) SessionShimDiagnostics() afclient.DaemonSessionShimStatus {
	cfg := d.sessionShimConfig()
	status := afclient.DaemonSessionShimStatus{OwnershipMode: sessionShimOwnershipMode(cfg), ControllerID: d.controllerID()}
	status.DurabilityRefusal = d.sessionShimDurabilityRefusalStatus()
	if failure := d.sessionShimSetupFailure.Load(); failure != nil {
		status.SetupFailure = *failure
	}
	status.Ended = d.endedSessionShims()
	if d.shims == nil {
		status.AdoptionComplete = !cfg.EnableAdoption
		return status
	}
	d.shims.mu.RLock()
	status.AdoptionComplete = !cfg.EnableAdoption || d.shims.adoptionComplete
	status.CarrierActivationComplete = cfg.EnableAdoption && d.shims.carrierActivationComplete
	if d.shims.adoptionCompletedAtUnixNano > 0 {
		status.AdoptionCompletedAt = time.Unix(0, d.shims.adoptionCompletedAtUnixNano).UTC().Format(time.RFC3339Nano)
	}
	status.Adopted = make([]afclient.DaemonSessionShimAdoptedCorrelation, 0, len(d.shims.adopted))
	for id, entry := range d.shims.adopted {
		correlation := afclient.DaemonSessionShimAdoptedCorrelation{
			OrgID: id.OrgID, SessionID: id.SessionID, ShimID: entry.shimID,
			LastForwardedSeq: d.shims.forwarded[id], ConsumesCapacity: true,
			Source:              "adopted",
			ControllerID:        d.controllerID(),
			CarrierBound:        entry.carrierHeld(),
			LastCarrierLossAt:   entry.carrierLostAtUnixNano,
			KeepaliveExtensions: d.shims.keepalives[id].extensions,
			LastOrphanDeadline:  d.shims.keepalives[id].lastDeadlineUnixNano,
		}
		if entry.launched {
			correlation.Source = "launched"
		}
		if entry.controller != nil {
			hello := entry.controller.Hello()
			correlation.ShimID = hello.ShimID
			correlation.ProcessEpoch = hello.ProcessEpoch
			correlation.ControllerGeneration = uint64(entry.controller.Generation())
			correlation.HarnessPID = hello.HarnessPID
			correlation.HarnessStartedAt = hello.HarnessStartedAt
			correlation.ProtocolMin = hello.Min
			correlation.ProtocolMax = hello.Max
			correlation.ProtocolVersion = entry.controller.SelectedVersion()
			correlation.AuthoritativeSnapshot = entry.controller.SupportsAuthoritativeSnapshot()
			if cfg.RequireAuthoritativeSnapshot && !entry.adoption.CarrierCompatible {
				correlation.CarrierIncompatibility = string(entry.adoption.CarrierIncompatibility)
			}
			correlation.Phase = string(hello.Phase)
			if flow := entry.controller.BacklogFlowState(); flow.Degraded {
				correlation.StreamBackPressure = "degraded"
				correlation.StreamStalledSince = flow.StalledSince.UnixNano()
				correlation.StreamQueuedBytes = flow.QueuedBytes
				correlation.StreamBudgetBytes = flow.Budget
			}
		}
		status.Adopted = append(status.Adopted, correlation)
	}
	status.Quarantined = append([]sessionshim.QuarantinedSession(nil), d.shims.quarantined...)
	for scope, state := range d.shims.reconverging {
		status.Reconverging = append(status.Reconverging, afclient.DaemonSessionShimReconvergence{
			Scope: scope, Cause: state.cause, Rearms: state.rearms, AdvancedTo: state.advancedTo,
		})
	}
	d.shims.mu.RUnlock()
	sort.Slice(status.Reconverging, func(i, j int) bool {
		return status.Reconverging[i].Scope < status.Reconverging[j].Scope
	})
	for i := range status.Quarantined {
		// Detail is display-only and may contain a local socket/workarea path from
		// a comparison failure. Status/doctor need the closed reason and exact
		// correlation, not an unbounded path-bearing error string.
		status.Quarantined[i].Detail = ""
	}
	sort.Slice(status.Adopted, func(i, j int) bool {
		a, b := status.Adopted[i], status.Adopted[j]
		if a.OrgID != b.OrgID {
			return a.OrgID < b.OrgID
		}
		if a.SessionID != b.SessionID {
			return a.SessionID < b.SessionID
		}
		if a.ShimID != b.ShimID {
			return a.ShimID < b.ShimID
		}
		return a.ProcessEpoch < b.ProcessEpoch
	})
	sessionshim.SortQuarantined(status.Quarantined)
	status.OccupiedSlots = len(status.Adopted) + len(status.Quarantined)
	return status
}

// InspectAdoptedSessionShimSnapshot proxies a fresh read-only snapshot to the
// shim-owned PTY host. The daemon owns no VT and has no cache fallback.
func (d *Daemon) InspectAdoptedSessionShimSnapshot(ctx context.Context, orgID, sessionID string) (shimwire.SnapshotResult, error) {
	ctrl, err := d.adoptedShimController(orgID, sessionID)
	if err != nil {
		return shimwire.SnapshotResult{}, err
	}
	return ctrl.InspectSnapshot(ctx)
}

// EmitAdoptedSessionShimSnapshot proxies one emitting snapshot call to the
// shim-owned PTY host and returns its exact encoded interactive-attach frame.
func (d *Daemon) EmitAdoptedSessionShimSnapshot(ctx context.Context, orgID, sessionID string) (shimwire.SnapshotResult, error) {
	ctrl, err := d.adoptedShimController(orgID, sessionID)
	if err != nil {
		return shimwire.SnapshotResult{}, err
	}
	return ctrl.EmitSnapshot(ctx)
}

// EmitAdoptedSessionShimSnapshotFor emits one Snapshot only when the complete
// captured adoption authority is still current. The exact frame continues
// through the controller event stream; this result is correlation evidence,
// not a second transmission.
func (d *Daemon) EmitAdoptedSessionShimSnapshotFor(
	ctx context.Context,
	ref SessionShimControlRef,
) (shimwire.SnapshotResult, error) {
	ctrl, err := d.adoptedSessionShimControllerFor(ref)
	if err != nil {
		return shimwire.SnapshotResult{}, err
	}
	return ctrl.EmitSnapshot(ctx)
}

func (d *Daemon) adoptedShimController(orgID, sessionID string) (*sessionshim.Controller, error) {
	return d.lookupAdoptedShimController(orgID, sessionID, false)
}

// liveAdoptedShimController refuses mutations once the daemon has observed Exit.
// The terminal entry may remain during listener delivery so its controller can
// still serve final snapshots; retained transport does not imply a live target.
func (d *Daemon) liveAdoptedShimController(orgID, sessionID string) (*sessionshim.Controller, error) {
	return d.lookupAdoptedShimController(orgID, sessionID, true)
}

func (d *Daemon) lookupAdoptedShimController(orgID, sessionID string, requireLive bool) (*sessionshim.Controller, error) {
	id := sessionshim.Identity{OrgID: orgID, SessionID: sessionID}
	if err := id.Validate(); err != nil {
		return nil, err
	}
	d.shims.mu.RLock()
	entry, ok := d.shims.adopted[id]
	d.shims.mu.RUnlock()
	if !ok || entry.controller == nil {
		return nil, fmt.Errorf("session shim: %s is not adopted by this daemon", id)
	}
	if requireLive && entry.terminal {
		return nil, fmt.Errorf("session shim: %s: %w", id, sessionshim.ErrShimExited)
	}
	return entry.controller, nil
}

func sessionShimOwnershipMode(cfg SessionShimConfig) afclient.DaemonSessionShimOwnershipMode {
	switch {
	case cfg.EnableAdoption && cfg.EnableOwnership:
		return afclient.DaemonSessionShimAdoptionAndOwnership
	case cfg.EnableAdoption:
		return afclient.DaemonSessionShimAdoptionOnly
	case cfg.EnableOwnership:
		return afclient.DaemonSessionShimOwnershipOnly
	default:
		return afclient.DaemonSessionShimDisabled
	}
}

// SessionShimAdoptionBatchReceipt returns the durable host-level publication
// receipt retained for heartbeat/status composition in one organization.
func (d *Daemon) SessionShimAdoptionBatchReceipt(orgID string) (SessionShimAdoptionBatchReceipt, bool) {
	if d.shims == nil {
		return SessionShimAdoptionBatchReceipt{}, false
	}
	d.shims.mu.RLock()
	receipt, ok := d.shims.batchReceipts[orgID]
	d.shims.mu.RUnlock()
	receipt.DurableCorrelation = append([]byte(nil), receipt.DurableCorrelation...)
	return receipt, ok
}

// RequestSessionShimRestartFence obtains the durable, acknowledged restart fence
// a PLANNED restart requires (§D9).
//
// The fence enumerates every adopted AND quarantined session, because both kinds
// of harness are still running across the restart. If no acknowledgement
// arrives, this returns an error and the caller MUST refuse the restart and keep
// serving — an unfenced restart is exactly the split-brain the fence prevents.
func (d *Daemon) RequestSessionShimRestartFence(ctx context.Context, fenceID string) (sessionshim.Fence, error) {
	covered := d.sessionShimFenceSnapshot()
	scopeOrg := ""
	for _, session := range covered {
		if scopeOrg == "" {
			scopeOrg = session.OrgID
			continue
		}
		if session.OrgID != scopeOrg && d.sessionShimConfig().HostIDForOrg != nil {
			return sessionshim.Fence{}, fmt.Errorf(
				"%w: multi-organization host identity requires RequestSessionShimRestartFences",
				sessionshim.ErrFenceRequired,
			)
		}
	}
	fence, err := d.requestSessionShimRestartFence(ctx, fenceID, scopeOrg, covered)
	if err != nil {
		return sessionshim.Fence{}, err
	}
	if d.shims != nil {
		d.shims.mu.Lock()
		d.shims.fence = &fence
		d.shims.mu.Unlock()
	}
	return fence, nil
}

// RequestSessionShimRestartFences obtains one exact fence per organization.
//
// Hosted runtime credentials and lifecycle release predicates are tenant
// scoped, while one physical host may serve several organizations. A single
// cross-organization request cannot be authenticated without widening that
// boundary. This additive plural method snapshots once, partitions without
// collapsing identities, and requires every per-org acknowledgement before the
// caller may restart. The same fence id is safe across organizations because
// lifecycle scope is part of every covered identity and store key.
func (d *Daemon) RequestSessionShimRestartFences(ctx context.Context, fenceID string) ([]sessionshim.Fence, error) {
	if fenceID == "" {
		return nil, fmt.Errorf("%w: fence id is required", sessionshim.ErrFenceRequired)
	}
	covered := d.sessionShimFenceSnapshot()
	if len(covered) == 0 {
		return nil, nil
	}
	if d.sessionShimConfig().HostIDForOrg != nil {
		for _, session := range covered {
			if err := (sessionshim.Identity{OrgID: session.OrgID, SessionID: "scope"}).Validate(); err != nil {
				return nil, fmt.Errorf("%w: invalid organization fence scope: %w", sessionshim.ErrFenceRequired, err)
			}
		}
	}
	byOrg := make(map[string][]sessionshim.FencedSession)
	for _, session := range covered {
		byOrg[session.OrgID] = append(byOrg[session.OrgID], session)
	}
	orgIDs := make([]string, 0, len(byOrg))
	for orgID := range byOrg {
		orgIDs = append(orgIDs, orgID)
	}
	sort.Strings(orgIDs)

	fences := make([]sessionshim.Fence, 0, len(orgIDs))
	for _, orgID := range orgIDs {
		fence, err := d.requestSessionShimRestartFence(ctx, fenceID, orgID, byOrg[orgID])
		if err != nil {
			return fences, fmt.Errorf("session shim: restart fence for organization %q: %w", orgID, err)
		}
		fences = append(fences, fence)
		if d.shims != nil {
			d.shims.mu.Lock()
			d.shims.fences[orgID] = fence
			d.shims.mu.Unlock()
		}
	}
	return fences, nil
}

func (d *Daemon) sessionShimFenceSnapshot() []sessionshim.FencedSession {
	var covered []sessionshim.FencedSession
	if d.shims == nil {
		return covered
	}
	d.reconcileQuarantinedTombstones()
	d.shims.mu.RLock()
	for id, entry := range d.shims.adopted {
		coveredSession := sessionshim.FencedSession{
			OrgID: id.OrgID, SessionID: id.SessionID, ShimID: entry.shimID,
			LastForwardedSeq: d.shims.forwarded[id],
		}
		if entry.controller != nil {
			coveredSession.ProcessEpoch = entry.controller.Hello().ProcessEpoch
			coveredSession.ControllerGeneration = uint64(entry.controller.Generation())
		}
		covered = append(covered, coveredSession)
	}
	for _, q := range d.shims.quarantined {
		id := q.Identity()
		covered = append(covered, sessionshim.FencedSession{
			OrgID: q.OrgID, SessionID: q.SessionID, ShimID: q.ShimID, ProcessEpoch: q.ProcessEpoch,
			ControllerGeneration: q.ControllerGeneration,
			LastForwardedSeq:     d.shims.forwarded[id],
		})
	}
	d.shims.mu.RUnlock()
	// RequestFence preserves order byte-for-byte because the composing store's
	// durable acknowledgement must echo the exact request. The daemon owns the
	// snapshot order, so make it deterministic instead of leaking Go map order.
	sort.Slice(covered, func(i, j int) bool {
		if covered[i].OrgID != covered[j].OrgID {
			return covered[i].OrgID < covered[j].OrgID
		}
		if covered[i].SessionID != covered[j].SessionID {
			return covered[i].SessionID < covered[j].SessionID
		}
		if covered[i].ShimID != covered[j].ShimID {
			return covered[i].ShimID < covered[j].ShimID
		}
		if covered[i].ProcessEpoch != covered[j].ProcessEpoch {
			return covered[i].ProcessEpoch < covered[j].ProcessEpoch
		}
		if covered[i].ControllerGeneration != covered[j].ControllerGeneration {
			return covered[i].ControllerGeneration < covered[j].ControllerGeneration
		}
		return covered[i].LastForwardedSeq < covered[j].LastForwardedSeq
	})
	return covered
}

func (d *Daemon) requestSessionShimRestartFence(ctx context.Context, fenceID, orgID string, covered []sessionshim.FencedSession) (sessionshim.Fence, error) {
	cfg := d.sessionShimConfig()
	hostID, err := d.sessionShimHostID(ctx, orgID)
	if err != nil {
		return sessionshim.Fence{}, fmt.Errorf("%w: resolve host identity: %w", sessionshim.ErrFenceRequired, err)
	}
	if hostID == "" && (cfg.ExactFenceStore != nil || cfg.FenceStore != nil) {
		return sessionshim.Fence{}, fmt.Errorf("%w: stable host identity is required for a composing fence store", sessionshim.ErrFenceRequired)
	}
	policy := sessionshim.FencePolicy{RestartBudget: cfg.RestartBudget, Orphan: cfg.Orphan}
	var (
		fence    sessionshim.Fence
		fenceErr error
	)
	if cfg.ExactFenceStore != nil {
		requestKey := orgID + "\x1f" + fenceID
		d.shims.mu.Lock()
		request, ok := d.shims.fenceRequests[requestKey]
		d.shims.mu.Unlock()
		if ok && (request.Fence.HostID != hostID || !sameFencedSessions(request.Fence.Sessions, covered)) {
			return sessionshim.Fence{}, fmt.Errorf(
				"%w: retained fence id no longer matches host or covered correlations",
				sessionshim.ErrFenceRequired,
			)
		}
		if !ok {
			request, fenceErr = sessionshim.NewExactFenceRequest(fenceID, hostID, covered, policy, time.Now())
			if fenceErr != nil {
				return sessionshim.Fence{}, fenceErr
			}
			d.shims.mu.Lock()
			if retained, exists := d.shims.fenceRequests[requestKey]; exists {
				request = retained
			} else {
				d.shims.fenceRequests[requestKey] = sessionshim.CloneFenceRequest(request)
			}
			d.shims.mu.Unlock()
		}
		fence, fenceErr = sessionshim.AcknowledgeExactFence(ctx, cfg.ExactFenceStore, request)
	} else {
		fence, fenceErr = sessionshim.RequestFence(ctx, cfg.FenceStore, fenceID, hostID, covered, policy, time.Now())
	}
	if fenceErr != nil {
		return sessionshim.Fence{}, fenceErr
	}
	return fence, nil
}

func sameFencedSessions(a, b []sessionshim.FencedSession) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// SessionShimReleaseDecision is the SINGLE predicate every claim-release and
// terminalization path must consult (§D9/§D10).
//
// It exists as one method rather than a check sprinkled through each reaper for
// the reason the ADR names directly: a per-reaper check recreates split-brain
// through whichever path forgets it. Routing every caller here means a new
// release path either uses the contract or is visibly not using it.
//
// The rule it enforces: fence EXPIRY never releases a claim. Release requires
// either a terminal receipt from an adopted live owner, or a durable shim
// tombstone proving the harness process group was reaped. Without either, the
// session stays visible in reconciliation.
func (d *Daemon) SessionShimReleaseDecision(orgID, sessionID string, proof sessionshim.TerminalProof) sessionshim.ReleaseVerdict {
	id := sessionshim.Identity{OrgID: orgID, SessionID: sessionID}
	var fence *sessionshim.Fence
	if d.shims != nil {
		d.shims.mu.RLock()
		if scoped, ok := d.shims.fences[id.OrgID]; ok && scoped.Covers(id) {
			fenceCopy := scoped
			fence = &fenceCopy
		} else {
			fence = d.shims.fence
		}
		d.shims.mu.RUnlock()
	}
	// Every lineage this daemon STILL holds for the identity must be proven,
	// not just SOME lineage of it.
	//
	// §D10 requires proof that "that exact harness process group" was reaped.
	// One lifecycle identity can hold several incarnations at once (§D7's
	// duplicate-identity case), and the scalar proof is identity-scoped: a
	// sibling's group-reaped tombstone would otherwise answer ReleaseAllowed
	// for a session whose real harness is still running, for the rest of this
	// daemon's life, because the retained tombstone never expires. When no
	// fence enumerates the correlations, this daemon's own live set is the
	// enumeration.
	//
	// The set enumerated here is the REMAINING one: a terminalizing path drops
	// its own entry before it asks (finishAdoptedShim deletes the adopted entry,
	// then decides), so an empty set is the ordinary single-lineage case and any
	// member of a non-empty one is a SIBLING that is still running. That is why
	// the per-incarnation question is strictly incarnation-scoped and refuses
	// the identity-scoped AdoptedReceipt outright: a receipt can never name a
	// remaining sibling. This loop IS the receipt's real gate: it runs whenever
	// this daemon still holds a live correlation for the identity, and it never
	// admits the receipt for one, so any remaining sibling forces
	// ReleaseReconcile (or ReleaseHeld, under a live fence). Only once no live
	// correlation remains — the finishing lineage's own case, after it has
	// dropped its own entry — does this pre-check no-op and fall through to
	// sessionshim.ReleaseDecision below, which (this caller usually holding no
	// fence) admits the receipt via proof.Proves() rather than through its
	// fenced len(covered) <= 1 path.
	if live := d.liveSessionShimCorrelations(id); len(live) > 0 {
		for _, correlation := range live {
			if !sessionshim.TerminalProofCovers(proof, id, correlation.shimID, correlation.processEpoch) {
				if fence != nil && fence.Covers(id) && !fence.Expired(time.Now()) && fence.State == sessionshim.FenceHeld {
					return sessionshim.ReleaseHeld
				}
				return sessionshim.ReleaseReconcile
			}
		}
	}
	return sessionshim.ReleaseDecision(fence, id, proof, time.Now())
}

// liveSessionShimCorrelations enumerates the incarnations of one identity this
// daemon still holds: every adopted lineage and every quarantined one. A
// quarantined lineage counts — §D7 refuses it authority, not existence, and its
// harness is still running.
func (d *Daemon) liveSessionShimCorrelations(id sessionshim.Identity) []shimIncarnation {
	if d.shims == nil {
		return nil
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	var out []shimIncarnation
	if entry, ok := d.shims.adopted[id]; ok {
		correlation := shimIncarnation{identity: id, shimID: entry.shimID}
		if entry.controller != nil {
			hello := entry.controller.Hello()
			if hello.ShimID != "" {
				correlation.shimID = hello.ShimID
			}
			correlation.processEpoch = hello.ProcessEpoch
		}
		out = append(out, correlation)
	}
	for _, q := range d.shims.quarantined {
		if q.Identity() != id {
			continue
		}
		out = append(out, shimIncarnation{identity: id, shimID: q.ShimID, processEpoch: q.ProcessEpoch})
	}
	return out
}

// SessionShimTerminalProof gathers whatever durable evidence exists that a
// session's workload actually ended.
//
// It looks ONLY for positive observations: an adopted live owner reporting a
// terminal receipt, or a tombstone whose GroupReaped flag records a verified
// reap. Absence of a record, an unreachable socket, and a dead PID are all
// deliberately absent from this function — none of them observes a harness
// stopping, and treating them as proof is the exact inference §D10 forbids.
func (d *Daemon) SessionShimTerminalProof(orgID, sessionID string) sessionshim.TerminalProof {
	if d.shims == nil {
		return sessionshim.TerminalProof{}
	}
	id := sessionshim.Identity{OrgID: orgID, SessionID: sessionID}
	d.shims.mu.RLock()
	registry := d.shims.registry
	tombstones := append([]sessionshim.Tombstone(nil), d.shims.tombstoned...)
	d.shims.mu.RUnlock()

	if registry != nil {
		if durable, err := registry.ScanTombstones(); err == nil {
			tombstones = append(tombstones, durable...)
		}
	}
	type correlation struct {
		shimID       string
		processEpoch uint64
	}
	unique := make(map[correlation]sessionshim.Tombstone)
	for _, tombstone := range tombstones {
		if tombstone.Identity() != id || !tombstone.GroupReaped {
			continue
		}
		key := correlation{shimID: tombstone.ShimID, processEpoch: tombstone.ProcessEpoch}
		unique[key] = tombstone
	}
	proofTombstones := make([]sessionshim.Tombstone, 0, len(unique))
	for _, tombstone := range unique {
		proofTombstones = append(proofTombstones, tombstone)
	}
	proof := sessionshim.TerminalProof{}
	for i := range proofTombstones {
		tombstone := &proofTombstones[i]
		proof.Correlations = append(proof.Correlations, sessionshim.TerminalCorrelationProof{
			ShimID:       tombstone.ShimID,
			ProcessEpoch: tombstone.ProcessEpoch,
			Tombstone:    tombstone,
		})
	}
	if len(proofTombstones) == 1 {
		proof.Tombstone = &proofTombstones[0]
	}
	return proof
}

// ReleaseAdoptedSessionShims drops every adopted controller WITHOUT stopping any
// session.
//
// This is what an ordinary daemon shutdown does, and the asymmetry is the whole
// design: the daemon lets go of the socket, the shim keeps the harness and
// starts its bounded orphan clock, and the next daemon adopts. Stopping the
// sessions here would make a restart destructive again.
//
// It waits at most shimReleaseWait for the event consumers.
func (d *Daemon) ReleaseAdoptedSessionShims() {
	d.releaseAdoptedSessionShims(context.Background())
}

// releaseAdoptedSessionShims is ReleaseAdoptedSessionShims for a caller whose
// own time ends with ctx.
func (d *Daemon) releaseAdoptedSessionShims(ctx context.Context) {
	if d.shims == nil {
		return
	}
	d.shims.mu.Lock()
	d.shims.stopRecovery()
	adopted := d.shims.adopted
	d.shims.adopted = make(map[sessionshim.Identity]adoptedShim)
	d.shims.adoptionComplete = false
	d.shims.carrierActivationComplete = false
	d.shims.adoptionCompletedAtUnixNano = 0
	// Stop commit-outcome reconciliation with the shims it reconciles: a loop
	// parked in backoff exits on the closed channel, and the consumer join
	// below then observes a fully settled daemon.
	if !d.shims.reconcileStopped {
		d.shims.reconcileStopped = true
		close(d.shims.reconcileStop)
	}
	d.shims.mu.Unlock()
	for _, entry := range adopted {
		if entry.controller != nil {
			_ = entry.controller.Close()
		}
	}
	// A consumer whose carrier was not activated during a setup that has not
	// finished still waits for that.
	d.failPendingSessionShimActivations()
	// Join the event consumers: closing a controller ends its stream, and a
	// consumer still recording bookkeeping while Stop returns would make
	// "shut down" mean less than it says. A consumer can be held by an event
	// store that does not answer; a stop must not wait for that past its limit.
	// The shim keeps its output and its terminal record for the next daemon.
	d.waitShimConsumersWithin(ctx, shimReleaseWait)
}

// StopAdoptedSessionShim sends a generation-fenced Stop to one adopted session.
// A session this daemon has NOT adopted (including a quarantined one) is refused
// rather than reached for by another means — quarantine means no stop authority
// (§D7), and honouring it here is what keeps "quarantine, not kill" true.
func (d *Daemon) StopAdoptedSessionShim(orgID, sessionID string, reason shimwire.StopReason) error {
	if d.shims == nil {
		return errors.New("session shim: adoption is not configured")
	}
	id := sessionshim.Identity{OrgID: orgID, SessionID: sessionID}
	d.shims.mu.RLock()
	entry, ok := d.shims.adopted[id]
	d.shims.mu.RUnlock()
	if !ok {
		return fmt.Errorf("session shim: %s is not adopted by this daemon", id)
	}
	if entry.controller == nil {
		// An entry without a live connection cannot carry a generation-fenced
		// Stop, and reaching the shim by any other means would bypass the fence.
		return fmt.Errorf("session shim: %s has no live controller connection", id)
	}
	return entry.controller.Stop(reason)
}
