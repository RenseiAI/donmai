package attachclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/attachwire"
	attachwirev2 "github.com/RenseiAI/donmai/attachwire/v2"
	spanruntime "github.com/RenseiAI/donmai/runtime/span"
	"github.com/coder/websocket"
)

// V2HostConfig configures one generic native WSS v2 candidate. This is a
// deliberately small carrier client for composing daemons; it owns no PTY or
// durable journal and never treats a socket write as durable success.
type V2HostConfig struct {
	AttachURL   string
	TokenSource TokenSource
	HTTPClient  *http.Client
	Logger      *slog.Logger
	DialTimeout time.Duration
	// WriteTimeout bounds each post-subscription frame flush on this leg.
	// Zero selects 30 seconds. Negative durations are invalid.
	WriteTimeout time.Duration
	ReadLimit    int64
	Now          func() time.Time

	// Traceparent and Tracestate carry the dispatch W3C trace context as
	// correlation-only telemetry for the v2 upgrade handshake. The composing
	// daemon supplies both explicitly on every dial; they are never derived
	// from claims and never persist in authority records. Each field is
	// validated independently at handshake construction and omitted when
	// absent or malformed, so an empty config emits neither header. Trace
	// inputs confer no carrier authority.
	Traceparent string
	Tracestate  string

	// DurableHighWater is the caller's LOCAL durable acknowledgement floor,
	// loaded before this leg is admitted. On a fresh candidate it is a floor for
	// regression detection only — never the leg's seed. The signed carrier
	// boundary is the authority for where a fresh leg starts, because the
	// external carrier alone owns the durable journal high water and is
	// legitimately ahead of a local sidecar by the whole un-acknowledged window.
	// Only the reverse skew (this value ABOVE the signed boundary) refuses, with
	// V2CarrierCursorDriftError. Zero is the safe over-replay default.
	//
	// On a resume it still seeds the leg: a resume disposition carries its own
	// exact cursor, which withDefaults requires this field to equal.
	DurableHighWater uint64

	// ResumeDisposition is explicit caller-retained evidence for reconnecting the
	// same authenticated carrier epoch after a client/relay process restart.
	// Nil is the normal fresh-candidate posture. A non-nil value never weakens the
	// fresh path: it is validated exactly and suppresses a duplicate Snapshot.
	ResumeDisposition *V2ResumeDisposition

	// Authority callbacks are invoked only after carrier_active. Before that,
	// Input/Resize/Kill are refused locally even if a non-conforming relay sends
	// them. SnapshotRequest is separate because exactly one mandatory resync is
	// permitted while the leg is a candidate.
	OnInput           func(context.Context, attachwire.InputPayload) error
	OnResize          func(context.Context, attachwire.ResizePayload) error
	OnKill            func(context.Context, attachwire.Kill) error
	OnSnapshotRequest func(context.Context, attachwire.SnapshotRequest) error
	// ContinuationSource enables positive schema advertisement only while the
	// selected local source reports complete continuation support.
	ContinuationSource ContinuationSource
}

// V2ResumeState is the closed durable carrier-reload posture.
type V2ResumeState string

const (
	// V2ResumeReceiptStored resumes a pre-active candidate whose exact mandatory
	// Snapshot and frozen receipt already exist durably at the relay.
	V2ResumeReceiptStored V2ResumeState = "receipt_stored"
	// V2ResumeServerRetained resumes an adopted proof-v2 candidate retained
	// atomically by the relay. The original bearer identifies the exact retained
	// receipt, so no raw Snapshot bytes cross the composing boundary. Exact
	// bounded cursor and gap evidence remains for signed-proof comparison. This
	// mode is never inferred from missing bytes.
	V2ResumeServerRetained V2ResumeState = "server_retained"
	// V2ResumeActive resumes an already-active equal carrier at journal high-water.
	V2ResumeActive V2ResumeState = "active"
)

// V2ResumeAuthority identifies why an already-retained carrier may reconnect.
// It is explicit so a proof-v1 token can never drift into a fresh admission and
// a changed controller can never equal-active rebind an old carrier.
type V2ResumeAuthority string

const (
	// V2ResumeSameHandoff is exact replay/drain of the original controller
	// handoff. It is the only authority accepted with the frozen proof-v1 claim
	// profile.
	V2ResumeSameHandoff V2ResumeAuthority = "same_handoff"
	// V2ResumeAdoptedCandidateRecovery rehydrates a proof-v2 candidate whose
	// proof and Snapshot receipt were already consumed by adoption. It may cross
	// arbitrary controller generations but reuses the exact original bearer,
	// jti, candidate epoch, staged Snapshot, and cursor.
	V2ResumeAdoptedCandidateRecovery V2ResumeAuthority = "adopted_candidate_recovery"
)

// V2ResumeDisposition carries only the exact non-secret evidence needed to
// reconnect the already-prepared equal carrier inside the current composing
// daemon without generating another mandatory Snapshot. Authority says whether
// this is exact same-handoff replay/drain or server-resolved recovery after the
// original proof/receipt adoption consume. An already-active carrier under a
// changed controller never uses this type: it reserves a strictly higher
// proof-v2 candidate and follows the full mandatory-Snapshot pipeline.
//
// For receipt_stored, AckSeq is the pre-staged daemon/shim cursor while
// CandidateSnapshotSeq and CandidateSnapshot identify the already-journaled
// raw Snapshot. GapFromSeq/GapToSeq/GapReason are either all zero or the exact
// proof-bound controller_unforwarded N+1..K transition immediately before that
// Snapshot.
//
// For server_retained, the exact original proof-v2 bearer, PTY/carrier epochs,
// AckSeq N, CandidateSnapshotSeq K+1, and optional N+1..K gap remain as bounded
// comparison evidence, but CandidateSnapshot must be absent. Attachclient binds
// those fields to the authenticated proof, while the Relay proves its in-lock
// retained candidate by acknowledging exactly K+1 in carrier_active. Missing
// Snapshot bytes under receipt_stored remain an error and are never inferred to
// mean server retention.
// The Relay-private request UUID is deliberately absent because the ratified
// host wire never exposes it; Relay binds that correlation internally. PTYEpoch
// and CarrierEpoch must exactly equal the authenticated token claims in both
// states. For active, candidate-specific fields are absent.
type V2ResumeDisposition struct {
	ProofSchemaVersion   V2ProofSchemaVersion
	Authority            V2ResumeAuthority
	State                V2ResumeState
	PTYEpoch             uint64
	CarrierEpoch         uint64
	AckSeq               uint64
	CandidateSnapshotSeq uint64
	CandidateSnapshot    []byte
	GapFromSeq           uint64
	GapToSeq             uint64
	GapReason            attachwirev2.GapReason
}

func (c *V2HostConfig) withDefaults() error {
	if c.AttachURL == "" || !strings.Contains(c.AttachURL, "/v2/") {
		return errors.New("attachclient: v2 AttachURL with /v2/ path is required")
	}
	if c.TokenSource == nil {
		return errors.New("attachclient: v2 TokenSource is required")
	}
	if c.HTTPClient == nil {
		c.HTTPClient = http.DefaultClient
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if c.DialTimeout <= 0 {
		c.DialTimeout = defaultDialTimeout
	}
	if c.WriteTimeout < 0 {
		return errors.New("attachclient: negative v2 write timeout")
	}
	if c.WriteTimeout == 0 {
		c.WriteTimeout = 30 * time.Second
	}
	if c.ReadLimit <= 0 {
		c.ReadLimit = defaultReadLimitBytes
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.ResumeDisposition != nil {
		resume := cloneV2ResumeDisposition(*c.ResumeDisposition)
		var err error
		resume, err = normalizeV2ResumeDisposition(resume)
		if err != nil {
			return err
		}
		if err := validateV2ResumeDisposition(resume); err != nil {
			return err
		}
		if c.DurableHighWater != 0 && c.DurableHighWater != resume.AckSeq {
			return errors.New("attachclient: v2 resume acknowledged cursor conflicts with DurableHighWater")
		}
		c.DurableHighWater = resume.AckSeq
		c.ResumeDisposition = &resume
	}
	return nil
}

func cloneV2ResumeDisposition(in V2ResumeDisposition) V2ResumeDisposition {
	in.CandidateSnapshot = append([]byte(nil), in.CandidateSnapshot...)
	return in
}

// Format prevents the retained raw Snapshot from reaching logs while keeping
// the bounded non-secret resume comparison fields visible.
func (r V2ResumeDisposition) Format(state fmt.State, _ rune) {
	_, _ = fmt.Fprintf(state,
		"{proofSchema:%s authority:%s state:%s ptyEpoch:%d carrierEpoch:%d ackSeq:%d candidateSnapshotSeq:%d gap:%d..%d/%s <redacted-snapshot>}",
		r.ProofSchemaVersion, r.Authority, r.State, r.PTYEpoch, r.CarrierEpoch, r.AckSeq,
		r.CandidateSnapshotSeq, r.GapFromSeq, r.GapToSeq, r.GapReason)
}

// Validate checks the exact closed resume shape without dialing or exposing
// credential material. Composing recovery seams use it before retaining a
// disposition for later DialV2HostCandidate.
func (r V2ResumeDisposition) Validate() error {
	normalized, err := normalizeV2ResumeDisposition(r)
	if err != nil {
		return err
	}
	return validateV2ResumeDisposition(normalized)
}

func normalizeV2ResumeDisposition(resume V2ResumeDisposition) (V2ResumeDisposition, error) {
	if resume.ProofSchemaVersion == "" && resume.Authority == "" {
		resume.ProofSchemaVersion = V2ProofSchemaV1
		resume.Authority = V2ResumeSameHandoff
		return resume, nil
	}
	if resume.ProofSchemaVersion == "" || resume.Authority == "" {
		return V2ResumeDisposition{}, errors.New("attachclient: v2 resume proof schema and authority must be supplied together")
	}
	return resume, nil
}

func validateV2ResumeDisposition(resume V2ResumeDisposition) error {
	if resume.CarrierEpoch == 0 {
		return errors.New("attachclient: v2 resume carrier epoch is required")
	}
	if resume.ProofSchemaVersion != V2ProofSchemaV1 && resume.ProofSchemaVersion != V2ProofSchemaV2 {
		return errors.New("attachclient: v2 resume proof schema version is required")
	}
	if resume.Authority != V2ResumeSameHandoff && resume.Authority != V2ResumeAdoptedCandidateRecovery {
		return errors.New("attachclient: v2 resume authority is required")
	}
	if resume.ProofSchemaVersion == V2ProofSchemaV1 && resume.Authority != V2ResumeSameHandoff {
		return errors.New("attachclient: retained proof-v1 is exact same-handoff replay/drain only")
	}
	if resume.Authority == V2ResumeAdoptedCandidateRecovery &&
		resume.State != V2ResumeReceiptStored && resume.State != V2ResumeServerRetained {
		return errors.New("attachclient: adopted-candidate recovery requires receipt-stored or server-retained state")
	}
	switch resume.State {
	case V2ResumeActive:
		if resume.AckSeq == 0 || resume.CandidateSnapshotSeq != 0 || len(resume.CandidateSnapshot) != 0 ||
			resume.GapFromSeq != 0 || resume.GapToSeq != 0 || resume.GapReason != "" {
			return errors.New("attachclient: active v2 resume disposition is not exact")
		}
		return nil
	case V2ResumeReceiptStored:
		if resume.CandidateSnapshotSeq <= resume.AckSeq || len(resume.CandidateSnapshot) == 0 {
			return errors.New("attachclient: receipt-stored v2 resume disposition is incomplete")
		}
		frame, err := attachwire.DecodeFrame(resume.CandidateSnapshot)
		if err != nil || !bytes.Equal(frame.Encode(), resume.CandidateSnapshot) ||
			frame.Type != attachwire.TypeSnapshot || frame.Seq != resume.CandidateSnapshotSeq {
			return errors.New("attachclient: receipt-stored v2 resume Snapshot is not exact")
		}
		envelope, err := attachwire.DecodeSnapshotEnvelope(frame.Payload)
		if err != nil || envelope.AtSeq != frame.Seq-1 {
			return errors.New("attachclient: receipt-stored v2 resume Snapshot correlation is not exact")
		}
		gapAbsent := resume.GapFromSeq == 0 && resume.GapToSeq == 0 && resume.GapReason == ""
		gapExact := resume.GapFromSeq == resume.AckSeq+1 &&
			resume.GapToSeq == resume.CandidateSnapshotSeq-1 &&
			resume.GapReason == attachwirev2.GapControllerUnforwarded
		if !gapAbsent && !gapExact {
			return errors.New("attachclient: receipt-stored v2 resume gap is not exact")
		}
		return nil
	case V2ResumeServerRetained:
		if resume.ProofSchemaVersion != V2ProofSchemaV2 ||
			resume.Authority != V2ResumeAdoptedCandidateRecovery ||
			resume.CandidateSnapshotSeq <= resume.AckSeq || len(resume.CandidateSnapshot) != 0 {
			return errors.New("attachclient: server-retained v2 resume disposition is not exact")
		}
		gapAbsent := resume.GapFromSeq == 0 && resume.GapToSeq == 0 && resume.GapReason == ""
		gapExact := resume.GapFromSeq == resume.AckSeq+1 &&
			resume.GapToSeq == resume.CandidateSnapshotSeq-1 &&
			resume.GapReason == attachwirev2.GapControllerUnforwarded
		if !gapAbsent && !gapExact {
			return errors.New("attachclient: server-retained v2 resume gap is not exact")
		}
		return nil
	default:
		return errors.New("attachclient: unknown v2 resume disposition")
	}
}

// V2HostCandidate is one authenticated exact v2 leg. Its methods are safe for
// concurrent activation, inbound control, and durable event callbacks.
type V2HostCandidate struct {
	cfg    V2HostConfig
	claims v2HostClaims
	conn   *websocket.Conn

	legCtx      context.Context
	durableDone chan struct{}
	writeDone   chan struct{}
	mu          sync.Mutex
	closed      bool
	err         error
	// remoteActive is the exact carrier_active evidence. active is the separate
	// composing-daemon local-publication release and gates authority callbacks.
	remoteActive bool
	active       bool
	// One shared activation flight makes concurrent callers observe one wire
	// request and one immutable remote completion. Local authority remains a
	// separate explicit release; remote evidence alone never opens callbacks.
	activationStarted   bool
	activationCompleted bool
	activationDone      chan struct{}
	activationAck       uint64
	activationErr       error
	localActiveCh       chan struct{}
	localActiveOnce     sync.Once
	ackSeq              uint64
	ackVersion          uint64
	// highestSent is the highest sequence-bearing raw frame flushed on this leg.
	highestSent         uint64
	writingSeq          uint64
	heldAck             uint64
	writeCtx            context.Context
	gapTo               uint64
	gapReason           attachwirev2.GapReason
	gapPending          bool
	candidateSent       bool
	snapshotRequestSeen bool
	pendingSeq          uint64
	pendingRaw          []byte
	pendingBatch        [][]byte
	resumeDisposition   *V2ResumeDisposition
	notify              chan struct{}
	closedCh            chan struct{}

	continuation     *continuationUploadState
	snapshotRequests chan attachwire.SnapshotRequest
	cancel           context.CancelFunc
}

// DialV2HostCandidate authenticates and subscribes one non-active candidate.
// It requires an exact v2 token and exact subprotocol echo; it never falls back
// to v1 or the degraded carrier.
func DialV2HostCandidate(ctx context.Context, cfg V2HostConfig) (*V2HostCandidate, error) {
	if err := cfg.withDefaults(); err != nil {
		return nil, err
	}
	token, err := cfg.TokenSource(ctx)
	if err != nil {
		return nil, fmt.Errorf("attachclient: v2 token source: %w", err)
	}
	claims, err := parseV2HostClaims(token, cfg.Now())
	if err != nil {
		return nil, err
	}
	if err := validateV2ProofDisposition(claims, cfg); err != nil {
		return nil, err
	}
	if cfg.ResumeDisposition != nil &&
		(cfg.ResumeDisposition.PTYEpoch != claims.Epoch || cfg.ResumeDisposition.CarrierEpoch != claims.CarrierEpoch) {
		return nil, errors.New("attachclient: v2 resume disposition does not match the authenticated carrier")
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, cfg.DialTimeout)
	header := http.Header{"Authorization": {"Bearer " + token}}
	if spanruntime.ValidTraceparent(cfg.Traceparent) {
		header.Set("traceparent", cfg.Traceparent)
	}
	if spanruntime.ValidTracestate(cfg.Tracestate) {
		header.Set("tracestate", cfg.Tracestate)
	}
	conn, resp, err := websocket.Dial(dialCtx, cfg.AttachURL, &websocket.DialOptions{
		HTTPClient:   cfg.HTTPClient,
		HTTPHeader:   header,
		Subprotocols: []string{attachwirev2.SubprotocolVersion},
	})
	cancelDial()
	if err != nil {
		// A drain-window refusal is answered before the upgrade and before token
		// verification, so it is the whole answer this dial gets. Typing it here
		// is what lets a composing daemon tell "the relay is restarting" apart
		// from "this candidate was rejected" — the difference between a re-dial
		// and a quarantined lineage.
		if restart := RelayRestartRefusal(resp); restart != nil {
			return nil, restart
		}
		return nil, newRelayDialError("attachclient: v2 wss dial", err)
	}
	if conn.Subprotocol() != attachwirev2.SubprotocolVersion {
		got := conn.Subprotocol()
		_ = conn.Close(websocket.StatusProtocolError, "v2 subprotocol not negotiated")
		return nil, fmt.Errorf("attachclient: v2 subprotocol %q not echoed (got %q)", attachwirev2.SubprotocolVersion, got)
	}
	conn.SetReadLimit(cfg.ReadLimit)
	legCtx, cancel := context.WithCancel(context.Background())
	// A fresh leg is seeded from the SIGNED carrier boundary, not from the local
	// acknowledgement floor. Every pre-active contiguity assertion below is
	// phrased against claims.CarrierBoundary — the mandatory Snapshot must sit at
	// ResolvedBoundary+1, and a proof-bound controller_unforwarded gap must begin
	// at CarrierBoundary+1 — so seeding from anything else silently re-imposed
	// the equality this dial no longer requires. A resume keeps its own exact
	// cursor: withDefaults has already pinned DurableHighWater to it.
	seed := cfg.DurableHighWater
	if cfg.ResumeDisposition == nil {
		seed = claims.CarrierBoundary
	}
	candidate := &V2HostCandidate{
		cfg: cfg, claims: claims, conn: conn, legCtx: legCtx, notify: make(chan struct{}),
		closedCh: make(chan struct{}), ackSeq: seed, highestSent: seed,
		snapshotRequests: make(chan attachwire.SnapshotRequest, 1), localActiveCh: make(chan struct{}), cancel: cancel,
	}
	candidate.continuation = newContinuationUploadState(cfg.ContinuationSource, cfg.AttachURL, cfg.HTTPClient, cfg.Logger)
	if cfg.ResumeDisposition != nil {
		resume := cloneV2ResumeDisposition(*cfg.ResumeDisposition)
		candidate.resumeDisposition = &resume
		switch resume.State {
		case V2ResumeReceiptStored:
			candidate.candidateSent = true
			candidate.snapshotRequestSeen = true
			candidate.highestSent = resume.CandidateSnapshotSeq
			candidate.pendingSeq = resume.CandidateSnapshotSeq
			candidate.pendingRaw = append([]byte(nil), resume.CandidateSnapshot...)
		case V2ResumeServerRetained:
			candidate.candidateSent = true
			candidate.snapshotRequestSeen = true
			candidate.highestSent = resume.CandidateSnapshotSeq
			candidate.pendingSeq = resume.CandidateSnapshotSeq
		case V2ResumeActive:
			candidate.highestSent = resume.AckSeq
		}
	}
	subscribe, err := attachwirev2.BuildControlFrame(attachwire.Subscribe{
		ContinuationSchemas: continuationSchemas(cfg.ContinuationSource),
		SessionID:           claims.SessionID, AsRole: attachwire.RoleHost,
		Epoch: int64Pointer(claims.Epoch), ResumeFrom: nil,
	})
	if err != nil {
		_ = candidate.Close()
		return nil, err
	}
	if err := conn.Write(ctx, websocket.MessageBinary, subscribe.Encode()); err != nil {
		_ = candidate.Close()
		return nil, fmt.Errorf("attachclient: v2 subscribe: %w", err)
	}
	go candidate.readLoop(legCtx)
	return candidate, nil
}

func validateV2ProofDisposition(claims v2HostClaims, cfg V2HostConfig) error {
	if cfg.ResumeDisposition == nil {
		if claims.ProofSchemaVersion != V2ProofSchemaV2 {
			return errors.New("attachclient: fresh v2 candidate requires proof schema v2")
		}
		// An INEQUALITY, matching the durable-proof contract every other
		// enforcement site encodes: the carrier's signed boundary may be ahead of
		// the local acknowledgement floor by the whole window of frames it
		// journaled but never acknowledged back, and an abrupt exit of the
		// previous composing daemon freezes that window permanently. Refusing
		// that skew rejected the carrier's own successfully admitted reservation.
		// Only the reverse — a local floor above the signed boundary — is
		// evidence, and it is evidence of a STALE PROOF, so it is typed for the
		// caller to re-prepare against rather than an anonymous refusal.
		if cfg.DurableHighWater > claims.CarrierBoundary {
			return &V2CarrierCursorDriftError{
				DurableHighWater: cfg.DurableHighWater,
				CarrierBoundary:  claims.CarrierBoundary,
			}
		}
		return nil
	}
	resume := *cfg.ResumeDisposition
	resumeName := "receipt-stored"
	if resume.State == V2ResumeServerRetained {
		resumeName = "server-retained"
	}
	if resume.ProofSchemaVersion != claims.ProofSchemaVersion {
		return errors.New("attachclient: v2 resume proof schema does not match the original bearer")
	}
	switch resume.State {
	case V2ResumeReceiptStored, V2ResumeServerRetained:
		if resume.AckSeq != claims.CarrierBoundary ||
			resume.CandidateSnapshotSeq != claims.ResolvedBoundary+1 {
			return fmt.Errorf("attachclient: %s resume does not match signed proof boundaries", resumeName)
		}
		if claims.ResolvedBoundary == claims.CarrierBoundary {
			if resume.GapFromSeq != 0 || resume.GapToSeq != 0 || resume.GapReason != "" {
				return fmt.Errorf("attachclient: %s resume invented a proof gap", resumeName)
			}
		} else if resume.GapFromSeq != claims.CarrierBoundary+1 ||
			resume.GapToSeq != claims.ResolvedBoundary ||
			resume.GapReason != attachwirev2.GapControllerUnforwarded {
			return fmt.Errorf("attachclient: %s resume proof gap does not match signed boundaries", resumeName)
		}
	case V2ResumeActive:
		if resume.AckSeq < claims.ResolvedBoundary+1 {
			return errors.New("attachclient: active resume regresses the activated proof transition")
		}
	}
	return nil
}

func int64Pointer(value uint64) *int64 {
	if value > uint64(^uint64(0)>>1) {
		return nil
	}
	converted := int64(value) //nolint:gosec // range checked above
	return &converted
}

// WaitMandatorySnapshotRequest returns the one pre-active resync request. A
// second request before activation is a terminal protocol error.
func (c *V2HostCandidate) WaitMandatorySnapshotRequest(ctx context.Context) (attachwire.SnapshotRequest, error) {
	c.mu.Lock()
	resuming := c.resumeDisposition != nil
	c.mu.Unlock()
	if resuming {
		return attachwire.SnapshotRequest{}, errors.New("attachclient: resumed v2 carrier must not request another mandatory Snapshot")
	}
	select {
	case request := <-c.snapshotRequests:
		if request.Reason != attachwire.ReasonResync {
			return attachwire.SnapshotRequest{}, errors.New("attachclient: v2 candidate snapshot request is not resync")
		}
		return request, nil
	case <-ctx.Done():
		return attachwire.SnapshotRequest{}, ctx.Err()
	case <-c.done():
		return attachwire.SnapshotRequest{}, c.terminalError()
	}
}

// SendCandidateSnapshot writes the exact mandatory sequence-bearing Snapshot
// while the leg is still non-active. It deliberately does not wait for host_ack:
// the strict stored receipt drives adoption publication and carrier_active later
// resolves this pending cursor.
func (c *V2HostCandidate) SendCandidateSnapshot(ctx context.Context, raw []byte) error {
	if err := c.beginDurable(ctx); err != nil {
		return err
	}
	defer c.endDurable()
	return c.sendCandidateSnapshotLocked(ctx, raw)
}

// SendClaimsBoundCandidateSnapshot applies the fresh candidate transition
// carried by the authenticated proof and then writes its mandatory Snapshot.
// When the signed resolved boundary K is ahead of the signed carrier boundary
// N, it emits exactly controller_unforwarded N+1..K before Snapshot K+1. When
// K equals N it emits no gap. Composing callers therefore never parse the
// bearer or trust a duplicated boundary supplied outside this client.
func (c *V2HostCandidate) SendClaimsBoundCandidateSnapshot(ctx context.Context, raw []byte) error {
	if err := c.beginDurable(ctx); err != nil {
		return err
	}
	defer c.endDurable()

	if c.claims.ResolvedBoundary > c.claims.CarrierBoundary {
		c.mu.Lock()
		gapAlreadyApplied := c.gapPending &&
			c.gapTo == c.claims.ResolvedBoundary &&
			c.gapReason == attachwirev2.GapControllerUnforwarded
		c.mu.Unlock()
		if !gapAlreadyApplied {
			if err := c.declareHostGapWithReasonLocked(
				ctx,
				c.claims.CarrierBoundary+1,
				c.claims.ResolvedBoundary,
				attachwirev2.GapControllerUnforwarded,
			); err != nil {
				return err
			}
		}
	}
	return c.sendCandidateSnapshotLocked(ctx, raw)
}

func (c *V2HostCandidate) sendCandidateSnapshotLocked(ctx context.Context, raw []byte) error {
	frame, err := attachwire.DecodeFrame(raw)
	if err != nil || frame.Type != attachwire.TypeSnapshot || frame.Seq == 0 {
		return errors.New("attachclient: v2 candidate requires an exact sequence-bearing Snapshot frame")
	}
	envelope, err := attachwire.DecodeSnapshotEnvelope(frame.Payload)
	if err != nil || frame.Seq != c.claims.ResolvedBoundary+1 || envelope.AtSeq != c.claims.ResolvedBoundary {
		return errors.New("attachclient: v2 candidate Snapshot does not match signed resolved boundary")
	}
	c.mu.Lock()
	if c.closed || c.resumeDisposition != nil || c.active || c.candidateSent || !c.snapshotRequestSeen {
		c.mu.Unlock()
		return errors.New("attachclient: v2 candidate Snapshot is late, duplicate, or unavailable")
	}
	if c.claims.ResolvedBoundary > c.claims.CarrierBoundary &&
		(!c.gapPending || c.gapReason != attachwirev2.GapControllerUnforwarded) {
		c.mu.Unlock()
		return errors.New("attachclient: v2 candidate omitted the proof-bound controller gap")
	}
	if c.claims.ResolvedBoundary == c.claims.CarrierBoundary && c.gapPending {
		c.mu.Unlock()
		return errors.New("attachclient: v2 candidate invented a proof-bound gap")
	}
	if c.gapPending {
		if frame.Seq != c.gapTo+1 {
			c.mu.Unlock()
			return errors.New("attachclient: v2 candidate gap is not followed by its authoritative Snapshot")
		}
	} else if frame.Seq != c.highestSent+1 {
		c.mu.Unlock()
		return errors.New("attachclient: v2 candidate Snapshot is not contiguous with the durable cursor")
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	c.candidateSent = true
	c.gapPending = false
	c.gapReason = ""
	c.pendingSeq = frame.Seq
	c.pendingRaw = append([]byte(nil), raw...)
	done := c.startWriteLocked("write v2 candidate Snapshot", frame.Seq, c.pendingRaw)
	c.mu.Unlock()
	return waitV2Write(ctx, done)
}

// DeclareHostGap sends the exact replay-gap disposition. The following durable
// send must be the authoritative Snapshot at toSeq+1.
func (c *V2HostCandidate) DeclareHostGap(ctx context.Context, fromSeq, toSeq uint64) error {
	return c.DeclareHostGapWithReason(ctx, fromSeq, toSeq, attachwirev2.GapRingEvicted)
}

// DeclareHostGapWithReason sends one exact gap from the closed v2 reason set.
// controller_unforwarded is accepted only for the signed proof-bound N+1..K
// transition; ordinary callers retain DeclareHostGap's ring_evicted default.
func (c *V2HostCandidate) DeclareHostGapWithReason(
	ctx context.Context,
	fromSeq, toSeq uint64,
	reason attachwirev2.GapReason,
) error {
	if err := c.beginDurable(ctx); err != nil {
		return err
	}
	defer c.endDurable()
	return c.declareHostGapWithReasonLocked(ctx, fromSeq, toSeq, reason)
}

func (c *V2HostCandidate) declareHostGapWithReasonLocked(
	ctx context.Context,
	fromSeq, toSeq uint64,
	reason attachwirev2.GapReason,
) error {
	if fromSeq == 0 || toSeq < fromSeq ||
		(reason != attachwirev2.GapRingEvicted && reason != attachwirev2.GapControllerUnforwarded) {
		return errors.New("attachclient: invalid v2 host gap")
	}
	c.mu.Lock()
	if c.closed || c.resumeDisposition != nil || c.pendingSeq != 0 || len(c.pendingBatch) != 0 || c.gapPending || fromSeq != c.ackSeq+1 {
		c.mu.Unlock()
		return errors.New("attachclient: v2 host gap does not begin at the contiguous durable cursor")
	}
	if !c.active {
		if reason != attachwirev2.GapControllerUnforwarded || !c.snapshotRequestSeen ||
			fromSeq != c.claims.CarrierBoundary+1 || toSeq != c.claims.ResolvedBoundary ||
			c.claims.ResolvedBoundary <= c.claims.CarrierBoundary {
			c.mu.Unlock()
			return errors.New("attachclient: pre-active gap does not match signed controller_unforwarded proof boundaries")
		}
	} else if reason == attachwirev2.GapControllerUnforwarded {
		c.mu.Unlock()
		return errors.New("attachclient: controller_unforwarded gap is not legal after activation")
	}
	control, err := attachwirev2.BuildControlFrame(attachwirev2.HostGap{
		FromSeq: attachwirev2.DecimalUint64(fromSeq), ToSeq: attachwirev2.DecimalUint64(toSeq),
		Reason: reason,
	})
	if err != nil {
		c.mu.Unlock()
		return err
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	c.gapPending = true
	c.gapTo = toSeq
	c.gapReason = reason
	done := c.startWriteLocked("write v2 host gap", 0, control.Encode())
	c.mu.Unlock()
	return waitV2Write(ctx, done)
}

// ActivateRemote sends carrier_activate and collects the exact carrier_active
// acknowledgement without releasing local Input/Resize/Kill authority. A
// composing publisher can therefore collect a complete multi-carrier set before
// any one leg becomes locally mutable. At the D13 boundary, a composer releases
// every leg only after collecting the complete exact set; Donmai then verifies
// those receipts and persists each resolved cursor independently.
func (c *V2HostCandidate) ActivateRemote(ctx context.Context) (uint64, error) {
	c.mu.Lock()
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return 0, err
	}
	resumeActive := c.resumeDisposition != nil && c.resumeDisposition.State == V2ResumeActive
	if c.active {
		ack := c.ackSeq
		c.mu.Unlock()
		return ack, nil
	}
	if c.closed || (!resumeActive && !c.candidateSent) {
		c.mu.Unlock()
		return 0, errors.New("attachclient: carrier_activate requires the mandatory candidate Snapshot")
	}
	if !c.activationStarted {
		c.activationStarted = true
		c.activationDone = make(chan struct{})
		if c.remoteActive {
			c.completeRemoteActivationLocked(nil)
		} else if !resumeActive {
			control, err := attachwirev2.BuildControlFrame(attachwirev2.CarrierActivate{
				PTYEpoch:     attachwirev2.DecimalUint64(c.claims.Epoch),
				CarrierEpoch: attachwirev2.DecimalUint64(c.claims.CarrierEpoch),
			})
			if err != nil {
				c.completeRemoteActivationLocked(err)
			} else {
				c.startWriteLocked("carrier_activate", 0, control.Encode())
			}
		}
	}
	done := c.activationDone
	c.mu.Unlock()
	select {
	case <-done:
		c.mu.Lock()
		ack, err := c.activationAck, c.activationErr
		c.mu.Unlock()
		return ack, err
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-c.done():
		return 0, c.terminalError()
	}
}

// ReleaseLocalAuthority is the infallible, idempotent local half of activation.
// It has no I/O and performs no remote validation; before a successful
// ActivateRemote it is a fail-closed no-op.
func (c *V2HostCandidate) ReleaseLocalAuthority() {
	c.mu.Lock()
	if c.activationCompleted && c.activationErr == nil && c.remoteActive && !c.active {
		c.active = true
		c.localActiveOnce.Do(func() { close(c.localActiveCh) })
	}
	c.mu.Unlock()
}

// Activate preserves the original one-call behavior for existing embedders by
// composing remote acknowledgement collection with immediate local release.
func (c *V2HostCandidate) Activate(ctx context.Context) (uint64, error) {
	ack, err := c.ActivateRemote(ctx)
	if err != nil {
		return 0, err
	}
	c.ReleaseLocalAuthority()
	return ack, nil
}

func (c *V2HostCandidate) completeRemoteActivationLocked(err error) {
	if !c.activationStarted || c.activationCompleted {
		return
	}
	if err != nil {
		c.activationErr = err
		c.activationCompleted = true
		close(c.activationDone)
		return
	}
	if !c.remoteActive {
		return
	}
	c.activationAck = c.ackSeq
	c.activationCompleted = true
	close(c.activationDone)
}

// SendRawFrameDurable writes exact source bytes and returns nil only after the
// current exact leg reports a contiguous host_ack covering the sequence. It is
// the generic client method a composing OnSessionEventDurable callback targets.
func (c *V2HostCandidate) SendRawFrameDurable(ctx context.Context, raw []byte) error {
	if err := c.beginDurable(ctx); err != nil {
		return err
	}
	defer c.endDurable()
	frame, err := attachwire.DecodeFrame(raw)
	if err != nil || frame.Seq == 0 || frame.Type == attachwire.TypeInput || frame.Type == attachwire.TypeControl {
		return errors.New("attachclient: v2 durable send requires a sequence-bearing host frame")
	}
	c.mu.Lock()
	if c.closed || !c.active {
		c.mu.Unlock()
		return errors.New("attachclient: v2 carrier is not active")
	}
	if len(c.pendingBatch) != 0 {
		c.mu.Unlock()
		return errors.New("attachclient: pending output batch requires exact suffix replay")
	}
	retryPending := c.pendingSeq != 0
	switch {
	case retryPending:
		if frame.Seq != c.pendingSeq || !bytes.Equal(raw, c.pendingRaw) {
			c.mu.Unlock()
			return errors.New("attachclient: v2 pending host frame replay changed sequence or raw bytes")
		}
	case c.gapPending:
		if frame.Type != attachwire.TypeSnapshot || frame.Seq != c.gapTo+1 {
			c.mu.Unlock()
			return errors.New("attachclient: v2 host gap must be followed by its exact authoritative Snapshot")
		}
	case frame.Seq > c.ackSeq && frame.Seq != c.highestSent+1:
		c.mu.Unlock()
		return errors.New("attachclient: v2 host frame is not contiguous with the sent stream")
	}
	ackVersion := c.ackVersion
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	if !retryPending {
		c.pendingSeq = frame.Seq
		c.pendingRaw = append([]byte(nil), raw...)
		c.gapPending = false
		c.gapReason = ""
	}
	done := c.startWriteLocked("write v2 durable host frame", frame.Seq, c.pendingRaw)
	c.mu.Unlock()
	if err := waitV2Write(ctx, done); err != nil {
		return err
	}
	return c.waitForAck(ctx, frame.Seq, ackVersion)
}

// DurableOutputBatchMaxFrames and DurableOutputBatchMaxBytes bound one output
// window, including its retained exact bytes when acknowledgement is ambiguous.
const (
	DurableOutputBatchMaxFrames = 32
	DurableOutputBatchMaxBytes  = 256 * 1024
)

// SendRawFramesDurable writes adjacent Output frames serially, then waits for a
// contiguous host_ack covering the whole window. The returned high-water is
// confirmed even on error; an unacknowledged suffix must be replayed byte-exactly
// before any new frame or control barrier. Other frame types use the single API.
func (c *V2HostCandidate) SendRawFramesDurable(ctx context.Context, raws [][]byte) (uint64, error) {
	if err := c.beginDurable(ctx); err != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.ackSeq, err
	}
	defer c.endDurable()
	c.mu.Lock()
	floor := c.ackSeq
	if c.closed || !c.active || c.gapPending || c.pendingSeq != 0 {
		c.mu.Unlock()
		return floor, errors.New("attachclient: output batch requires active carrier without a pending barrier")
	}
	if len(raws) == 0 || len(raws) > DurableOutputBatchMaxFrames {
		c.mu.Unlock()
		return floor, errors.New("attachclient: output batch exceeds frame bounds")
	}
	var total int
	last := floor
	for _, raw := range raws {
		total += len(raw)
		frame, err := attachwire.DecodeFrame(raw)
		if total > DurableOutputBatchMaxBytes || err != nil || frame.Type != attachwire.TypeOutput ||
			frame.Seq == 0 || last == ^uint64(0) || frame.Seq != last+1 {
			c.mu.Unlock()
			return floor, errors.New("attachclient: output batch requires bounded contiguous Output frames")
		}
		last = frame.Seq
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return floor, err
	}
	if len(c.pendingBatch) != 0 {
		if len(raws) != len(c.pendingBatch) {
			c.mu.Unlock()
			return floor, errors.New("attachclient: pending output batch replay changed suffix length")
		}
		for i, raw := range raws {
			if !bytes.Equal(raw, c.pendingBatch[i]) {
				c.mu.Unlock()
				return floor, errors.New("attachclient: pending output batch replay changed raw bytes")
			}
		}
	} else {
		c.pendingBatch = make([][]byte, len(raws))
		for i, raw := range raws {
			c.pendingBatch[i] = append([]byte(nil), raw...)
		}
	}
	ackVersion := c.ackVersion
	// Acknowledgements clear pendingBatch entries while the writer drains.
	done := c.startWriteLocked("write v2 durable output batch", floor+1, append([][]byte(nil), c.pendingBatch...)...)
	c.mu.Unlock()
	err := waitV2Write(ctx, done)
	if err == nil {
		err = c.waitForAck(ctx, last, ackVersion)
	}
	c.mu.Lock()
	acked := c.ackSeq
	c.mu.Unlock()
	return acked, err
}

// OnSessionEventDurable is a named alias for SendRawFrameDurable so composing
// adapters can expose its durable boundary without restating the semantics.
func (c *V2HostCandidate) OnSessionEventDurable(ctx context.Context, raw []byte) error {
	return c.SendRawFrameDurable(ctx, raw)
}

func (c *V2HostCandidate) waitForAck(ctx context.Context, sequence, afterVersion uint64) error {
	for {
		c.mu.Lock()
		if c.ackSeq >= sequence && c.ackVersion > afterVersion {
			c.mu.Unlock()
			return nil
		}
		if c.closed {
			err := c.err
			c.mu.Unlock()
			return terminalV2Error(err)
		}
		notify := c.notify
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-notify:
		}
	}
}

func (c *V2HostCandidate) readLoop(ctx context.Context) {
	for {
		kind, raw, err := c.conn.Read(ctx)
		if err != nil {
			// A 1012 close carrying the planned-restart reason is the only half
			// of the announcement an attach-v2 leg is sent today, so reading it
			// here is what gives this lane the same non-terminal answer the
			// control frame gives the other one.
			if restart := relayRestartClose(err); restart != nil {
				c.fail(restart)
				return
			}
			c.fail(err)
			return
		}
		if kind != websocket.MessageBinary {
			c.fail(errors.New("attachclient: v2 carrier received a non-binary message"))
			return
		}
		frame, err := attachwire.DecodeFrame(raw)
		if err != nil {
			c.fail(fmt.Errorf("attachclient: v2 inbound frame: %w", err))
			return
		}
		if err := c.handleV2Inbound(ctx, frame); err != nil {
			c.fail(err)
			return
		}
	}
}

func (c *V2HostCandidate) handleV2Inbound(ctx context.Context, frame attachwire.Frame) error {
	if frame.Type == attachwire.TypeControl {
		payload, err := attachwire.DecodeControlPayload(frame.Payload)
		if err != nil {
			return err
		}
		message, err := attachwirev2.DecodeControl(payload)
		if err != nil {
			return err
		}
		switch typed := message.(type) {
		case attachwire.SnapshotRequest:
			c.mu.Lock()
			active := c.active
			resumeActive := c.resumeDisposition != nil && c.resumeDisposition.State == V2ResumeActive
			waitForPublication := !active && c.remoteActive && (c.activationStarted || resumeActive)
			c.mu.Unlock()
			if waitForPublication {
				if err := c.waitForLocalAuthority(ctx); err != nil {
					return err
				}
				active = true
			}
			c.mu.Lock()
			if !active {
				if c.resumeDisposition != nil {
					c.mu.Unlock()
					return errors.New("attachclient: resumed v2 carrier received a duplicate mandatory Snapshot request")
				}
				if c.snapshotRequestSeen {
					c.mu.Unlock()
					return errors.New("attachclient: v2 candidate received more than one mandatory Snapshot request")
				}
				c.snapshotRequestSeen = true
			}
			c.mu.Unlock()
			if !active {
				select {
				case c.snapshotRequests <- typed:
					return nil
				default:
					return errors.New("attachclient: v2 candidate Snapshot request queue is unavailable")
				}
			}
			if c.cfg.OnSnapshotRequest != nil {
				if err := c.cfg.OnSnapshotRequest(ctx, typed); err != nil {
					return err
				}
			}
			if typed.Continuation != nil && c.continuation != nil {
				c.continuation.start(ctx, *typed.Continuation)
			}
			return nil
		case attachwirev2.CarrierActive:
			return c.acceptCarrierActive(typed)
		case attachwirev2.HostAck:
			return c.acceptHostAck(typed)
		case attachwire.Kill:
			if err := c.waitForLocalAuthority(ctx); err != nil {
				return err
			}
			if c.cfg.OnKill != nil {
				return c.cfg.OnKill(ctx, typed)
			}
			return nil
		case attachwire.ControlError:
			if typed.Code == attachwire.CodeRelayRestarting {
				// The one error control that is NOT a verdict. Mapping every
				// code to a terminal stop is what made a deliberate relay
				// redeploy end this lane's dial loop outright — strictly worse
				// than the bare EOF the announcement replaces. Non-terminal,
				// carrying the relay's own redial floor for the next dial.
				return relayRestartControl(typed)
			}
			return &RelayStopError{Code: typed.Code, Message: typed.Message}
		default:
			return nil
		}
	}
	if err := c.waitForLocalAuthority(ctx); err != nil {
		return err
	}
	switch frame.Type {
	case attachwire.TypeInput:
		input, err := attachwire.DecodeInput(frame.Payload)
		if err != nil {
			return err
		}
		if c.cfg.OnInput != nil {
			return c.cfg.OnInput(ctx, input)
		}
	case attachwire.TypeResize:
		resize, err := attachwire.DecodeResize(frame.Payload)
		if err != nil {
			return err
		}
		if c.cfg.OnResize != nil {
			return c.cfg.OnResize(ctx, resize)
		}
	}
	return nil
}

func (c *V2HostCandidate) acceptCarrierActive(message attachwirev2.CarrierActive) error {
	if uint64(message.PTYEpoch) != c.claims.Epoch || uint64(message.CarrierEpoch) != c.claims.CarrierEpoch {
		return attachwirev2.ErrControlMismatch
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ack := uint64(message.AckSeq)
	expectedAck := c.highestSent
	canActivate := c.candidateSent
	if !c.remoteActive {
		// Admission reserves the snapshot cursor before its write completes.
		expectedAck = c.pendingSeq
		canActivate = canActivate && c.highestSent >= expectedAck
	}
	allowBeforeLocalRequest := false
	if c.resumeDisposition != nil {
		switch c.resumeDisposition.State {
		case V2ResumeActive:
			canActivate = true
			allowBeforeLocalRequest = true
			expectedAck = c.resumeDisposition.AckSeq
		case V2ResumeServerRetained:
			allowBeforeLocalRequest = true
			expectedAck = c.resumeDisposition.CandidateSnapshotSeq
		case V2ResumeReceiptStored:
			expectedAck = c.resumeDisposition.CandidateSnapshotSeq
		}
	}
	if !canActivate || (!allowBeforeLocalRequest && !c.activationStarted) ||
		ack != expectedAck || (c.remoteActive && ack != c.ackSeq) {
		return errors.New("attachclient: carrier_active cursor is outside the exact sent stream")
	}
	c.remoteActive = true
	c.ackSeq = ack
	c.ackVersion++
	if c.pendingSeq != 0 && ack >= c.pendingSeq {
		c.pendingSeq = 0
		c.pendingRaw = nil
	}
	c.completeRemoteActivationLocked(nil)
	c.signalLocked()
	return nil
}

func (c *V2HostCandidate) acceptHostAck(message attachwirev2.HostAck) error {
	if uint64(message.PTYEpoch) != c.claims.Epoch || uint64(message.CarrierEpoch) != c.claims.CarrierEpoch {
		return attachwirev2.ErrControlMismatch
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ack := uint64(message.AckSeq)
	if !c.active || ack < max(c.ackSeq, c.heldAck) || ack > max(c.highestSent, c.writingSeq) {
		return errors.New("attachclient: host_ack is stale, early, or beyond the exact sent stream")
	}
	// The peer may see bytes before Write returns. Only the current flush
	// can justify an advance beyond the confirmed write cursor.
	if ack > c.highestSent {
		c.heldAck = ack
		return nil
	}
	c.applyHostAckLocked(ack)
	return nil
}

func (c *V2HostCandidate) applyHostAckLocked(ack uint64) {
	for floor := c.ackSeq; len(c.pendingBatch) != 0 && floor < ack; floor++ {
		c.pendingBatch[0] = nil
		c.pendingBatch = c.pendingBatch[1:]
	}
	c.ackSeq = ack
	c.ackVersion++
	if c.pendingSeq != 0 && ack >= c.pendingSeq {
		c.pendingSeq = 0
		c.pendingRaw = nil
	}
	c.signalLocked()
}

func (c *V2HostCandidate) waitForLocalAuthority(ctx context.Context) error {
	c.mu.Lock()
	if c.active {
		c.mu.Unlock()
		return nil
	}
	remoteReload := c.resumeDisposition != nil &&
		(c.resumeDisposition.State == V2ResumeActive || c.resumeDisposition.State == V2ResumeServerRetained)
	allowed := c.remoteActive && (c.activationStarted || remoteReload)
	localActive := c.localActiveCh
	closed := c.closedCh
	c.mu.Unlock()
	if !allowed || localActive == nil {
		return errors.New("attachclient: v2 candidate received authority before local publication")
	}
	select {
	case <-localActive:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-closed:
		return c.terminalError()
	}
}

// Serialize durable calls through their ack wait. If a caller leaves early,
// the next call must also wait for its outstanding write before admission.
func (c *V2HostCandidate) beginDurable(ctx context.Context) error {
	for {
		c.mu.Lock()
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return err
		}
		if c.closed {
			c.mu.Unlock()
			return terminalV2Error(c.err)
		}
		wait := c.durableDone
		if wait == nil {
			wait = c.writeDone
		}
		if wait == nil {
			c.durableDone = make(chan struct{})
			c.mu.Unlock()
			return nil
		}
		c.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		case <-c.closedCh:
			return c.terminalError()
		}
	}
}

func (c *V2HostCandidate) endDurable() {
	c.mu.Lock()
	close(c.durableDone)
	c.durableDone = nil
	c.mu.Unlock()
}

// startWriteLocked publishes the write alongside its pending state. Frames
// belong to the leg. Only the single activation can queue behind a snapshot.
func (c *V2HostCandidate) startWriteLocked(op string, firstSeq uint64, frames ...[]byte) <-chan error {
	previous := c.writeDone
	done := make(chan struct{})
	c.writeDone = done
	result := make(chan error, 1)
	go func() {
		if previous != nil {
			<-previous
		}
		var err error
		for i, raw := range frames {
			c.mu.Lock()
			if c.closed {
				err = terminalV2Error(c.err)
				c.mu.Unlock()
				break
			}
			ctx, cancel := context.WithTimeout(c.legCtx, c.cfg.WriteTimeout)
			c.writeCtx = ctx
			if firstSeq != 0 {
				c.writingSeq = firstSeq + uint64(i)
			}
			c.mu.Unlock()

			err = c.conn.Write(ctx, websocket.MessageBinary, raw)
			// A peer can acknowledge and close before we reacquire mu. Leg
			// cancellation cannot undo a flush that beat its own deadline.
			deadline, _ := ctx.Deadline()
			expired := !time.Now().Before(deadline)
			cancel()
			if err == nil && (expired || ctx.Err() == context.DeadlineExceeded) {
				err = context.DeadlineExceeded
			}
			if err != nil {
				c.fail(fmt.Errorf("attachclient: %s: %w", op, err))
			}
			c.mu.Lock()
			c.writeCtx = nil
			if err != nil {
				err = terminalV2Error(c.err)
			} else {
				c.highestSent = max(c.highestSent, c.writingSeq)
				if c.heldAck != 0 {
					c.applyHostAckLocked(c.heldAck)
				}
			}
			c.writingSeq, c.heldAck = 0, 0
			c.mu.Unlock()
			if err != nil {
				break
			}
		}
		c.mu.Lock()
		if c.writeDone == done {
			c.writeDone = nil
		}
		close(done)
		c.mu.Unlock()
		result <- err
	}()
	return result
}

func waitV2Write(ctx context.Context, done <-chan error) error {
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *V2HostCandidate) signalLocked() {
	close(c.notify)
	c.notify = make(chan struct{})
}

func (c *V2HostCandidate) fail(err error) {
	c.mu.Lock()
	if !c.closed {
		// The socket reader can observe the deadline closing the transport first.
		if c.writeCtx != nil && c.writeCtx.Err() == context.DeadlineExceeded {
			err = fmt.Errorf("attachclient: v2 write timeout after %s: %w", c.cfg.WriteTimeout, context.DeadlineExceeded)
		}
		c.closed = true
		c.err = err
		c.completeRemoteActivationLocked(terminalV2Error(err))
		close(c.closedCh)
		c.signalLocked()
	}
	c.mu.Unlock()
	if c.cancel != nil {
		c.cancel()
	}
}

func (c *V2HostCandidate) done() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closedCh
}

// Done closes once this candidate reaches its terminal connection state. That
// includes an idle read-loop failure with no inbound HostFrame and explicit
// Close. It is an observation boundary only; it does not alter activation or
// durable-output semantics.
func (c *V2HostCandidate) Done() <-chan struct{} { return c.done() }

// Err returns the retained first terminal connection cause, or nil while the
// candidate remains open.
func (c *V2HostCandidate) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *V2HostCandidate) terminalError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return terminalV2Error(c.err)
}

func terminalV2Error(err error) error {
	if err == nil {
		return errors.New("attachclient: v2 carrier closed")
	}
	return err
}

// Close releases the candidate connection. It does not imply that a frame was
// durable or that the session ended.
func (c *V2HostCandidate) Close() error {
	if c == nil {
		return nil
	}
	c.fail(errors.New("attachclient: v2 carrier closed"))
	c.mu.Lock()
	done := c.writeDone
	c.mu.Unlock()
	if done != nil {
		<-done
	}
	return c.conn.Close(websocket.StatusNormalClosure, "host carrier closed")
}
