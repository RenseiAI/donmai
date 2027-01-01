package shimwire

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/RenseiAI/donmai/attachwire"
)

// Generation is the monotonic controller-fencing number (§D4). The SHIM is
// authoritative for it: a daemon PROPOSES a strictly greater value in Welcome
// and the shim commits it before replying Adopted. A generation is a fencing
// value only — it can never create, release, or re-key a session (§D2).
type Generation uint64

// Hello is the shim's opening frame. It states what the shim is, what it can
// speak, and where its replay window currently sits, so the daemon can decide
// adopt-vs-quarantine WITHOUT mutating anything first.
type Hello struct {
	Protocol string `json:"protocol"`
	Min      uint32 `json:"protocolMin"`
	Max      uint32 `json:"protocolMax"`

	// OrgID + SessionID are the sole lifecycle identity (§D2). Everything else
	// on this struct is correlation or fencing.
	OrgID     string `json:"orgId"`
	SessionID string `json:"sessionId"`

	ShimID       string `json:"shimId"`
	ProcessEpoch uint64 `json:"processEpoch"`
	PID          int    `json:"pid"`
	// ProcessStartedAt is the OS-reported process start identity in Unix
	// nanoseconds. It is paired with PID everywhere because PID reuse is normal
	// and a bare PID match is not evidence (§D2).
	ProcessStartedAt int64 `json:"processStartedAt"`
	// ProcessStartTicks and ProcessBootID carry the Linux drift-free
	// identity beside ProcessStartedAt: raw ticks plus the boot ID. Empty
	// on platforms without them and on peers that predate them.
	ProcessStartTicks int64  `json:"processStartTicks,omitempty"`
	ProcessBootID     string `json:"processBootId,omitempty"`

	// HarnessPID and HarnessStartedAt identify the OWNED harness process, as
	// distinct from the shim that owns it.
	//
	// This pair is the operative evidence that a session survived a daemon
	// restart: adoption succeeding proves the shim is reachable, but only an
	// unchanged harness identity proves the WORKLOAD continued rather than being
	// restarted underneath a reused session id. It is deliberately not in the
	// discovery record — the record is what a dead shim leaves behind, while this
	// is what a live one asserts about the process it is still parenting.
	HarnessPID       int   `json:"harnessPid,omitempty"`
	HarnessStartedAt int64 `json:"harnessStartedAt,omitempty"`
	// HarnessStartTicks and HarnessBootID carry the harness's Linux
	// drift-free identity beside HarnessStartedAt.
	HarnessStartTicks int64  `json:"harnessStartTicks,omitempty"`
	HarnessBootID     string `json:"harnessBootId,omitempty"`

	// WorkareaPath is the workarea the harness was launched against. The daemon
	// compares it to the session's own record so a shim cannot be adopted into a
	// different workarea than the one it is actually running in.
	WorkareaPath string `json:"workareaPath,omitempty"`

	Phase Phase `json:"phase"`

	// Generation is the generation the shim currently holds. A daemon must
	// propose strictly greater.
	Generation Generation `json:"generation"`

	// FirstSeq / LastSeq bound what the ring can still replay. FirstSeq is 0 when
	// nothing is buffered.
	FirstSeq uint64 `json:"firstSeq"`
	LastSeq  uint64 `json:"lastSeq"`

	// OrphanDeadlineUnixNano is when the shim will self-terminate if no
	// controller adopts it (§D8). Zero means no deadline is armed.
	OrphanDeadlineUnixNano int64 `json:"orphanDeadlineAt,omitempty"`

	Extensions Extensions `json:"extensions,omitempty"`
	// Continuation is advertised only by v5 producers; HostEpoch is the PTY
	// stream epoch, not ProcessEpoch or a carrier generation. EncodeHello and
	// DecodeHello carry it through the optional extension map, never a new
	// top-level field that released strict decoders would reject.
	Continuation *CheckpointCapability `json:"-"`
	// Workload is the closed workload-profile advertisement: empty for the
	// interactive profile (the wire default every released shim speaks), or
	// WorkloadHeadless for a headless shim. EncodeHello and DecodeHello carry
	// it through the optional extension map under ExtWorkload, never a new
	// top-level field that released strict decoders would reject.
	Workload Profile `json:"-"`
}

// Welcome is the daemon's adoption proposal.
type Welcome struct {
	Protocol string `json:"protocol"`
	// Selected is the single version chosen from the overlap.
	Selected uint32 `json:"selected"`

	// ControllerID identifies the controller process for diagnostics only.
	ControllerID string `json:"controllerId"`

	// ProposedGeneration MUST be strictly greater than Hello.Generation.
	ProposedGeneration Generation `json:"proposedGeneration"`

	// ResumeFrom is the first sequence the daemon still needs, i.e.
	// last_forwarded_seq + 1. The daemon never allocates sequence; it only
	// states where its durable record stopped (§D5).
	ResumeFrom uint64 `json:"resumeFrom"`

	Extensions Extensions `json:"extensions,omitempty"`
}

// Adopted is the shim's commit. It reports the generation it actually committed
// (never merely the one proposed) and the EXACT replay disposition, so the
// daemon learns "you will get a gap" before any output arrives.
type Adopted struct {
	Generation Generation `json:"generation"`
	// Extensions exactly echo Welcome.Extensions, proving the shim committed the
	// carrier correlation paired with this controller generation.
	Extensions Extensions `json:"extensions,omitempty"`
	// Contiguous is true when the requested ResumeFrom is servable from the ring.
	// False means a Gap + Snapshot precede live output.
	Contiguous bool `json:"contiguous"`
	// ReplayFrom / ReplayTo bound what will actually be replayed. Equal-to-zero
	// means nothing is buffered to replay.
	ReplayFrom uint64 `json:"replayFrom"`
	ReplayTo   uint64 `json:"replayTo"`
	Phase      Phase  `json:"phase"`
}

// GapMsg declares a missing INCLUSIVE range and why it is missing. Emitting this
// rather than renumbering is the honesty requirement in §D5: no daemon or
// carrier may invent missing output while claiming continuity.
type GapMsg struct {
	FromSeq uint64    `json:"fromSeq"`
	ToSeq   uint64    `json:"toSeq"`
	Reason  GapReason `json:"reason"`
}

// SnapshotMsg carries an attachwire-encoded screen and the host sequence it
// reflects. After a Gap, AtSeq is always > GapMsg.ToSeq.
type SnapshotMsg struct {
	AtSeq  uint64 `json:"atSeq"`
	Screen []byte `json:"screen"`
}

// SnapshotMode is the closed v2 authoritative-snapshot operation set.
type SnapshotMode uint8

const (
	// SnapshotInspect reads exact screen bytes without allocating sequence.
	SnapshotInspect SnapshotMode = 1
	// SnapshotEmit allocates/delivers one exact interactive-attach frame.
	SnapshotEmit SnapshotMode = 2
)

// Known reports whether m is an assigned selected-v2 snapshot mode.
func (m SnapshotMode) Known() bool { return m == SnapshotInspect || m == SnapshotEmit }

func (m SnapshotMode) String() string {
	if m == SnapshotInspect {
		return "inspect"
	}
	if m == SnapshotEmit {
		return "emit"
	}
	return fmt.Sprintf("unknown(%d)", m)
}

// SnapshotRequest is the selected-v2 request correlation. RequestID is local
// to one controller connection and never creates lifecycle identity.
type SnapshotRequest struct {
	RequestID  uint64
	Generation Generation
	Mode       SnapshotMode
}

// SnapshotResult carries an opaque exact byte result. For inspect, Bytes is the
// attachwire Screen encoding and AtSeq names the state it describes. For emit,
// Bytes is the complete encoded interactive-attach Snapshot frame.
type SnapshotResult struct {
	RequestID  uint64
	Generation Generation
	Mode       SnapshotMode
	Code       ErrorCode
	AtSeq      uint64
	InStream   bool
	Bytes      []byte
}

// HostFrame is the selected-v3 exact observation. RequestID is zero for
// ordinary/replayed frames and non-zero only for the live Snapshot emitted by
// that connection-local SnapshotRequest. FrameBytes are the complete canonical
// interactive-attach frame bytes.
type HostFrame struct {
	RequestID  uint64
	FrameBytes []byte
}

const hostFrameHeaderLen = 8

// MaxHostFrameBytes is the largest exact attach frame that fits below the
// existing shimwire message ceiling after the type byte and v3 request header.
const MaxHostFrameBytes = MaxMessageBytes - 1 - hostFrameHeaderLen

// EncodeHostFrame validates and preserves one exact canonical attach frame.
func EncodeHostFrame(hostFrame HostFrame) ([]byte, error) {
	if err := validateHostFrame(hostFrame); err != nil {
		return nil, err
	}
	body := make([]byte, hostFrameHeaderLen+len(hostFrame.FrameBytes))
	binary.BigEndian.PutUint64(body[:hostFrameHeaderLen], hostFrame.RequestID)
	copy(body[hostFrameHeaderLen:], hostFrame.FrameBytes)
	return body, nil
}

// DecodeHostFrame strictly decodes and independently owns one v3 observation.
func DecodeHostFrame(body []byte) (HostFrame, error) {
	if len(body) <= hostFrameHeaderLen {
		return HostFrame{}, fmt.Errorf("shimwire: %w: HostFrame body %d bytes, need > %d", ErrMalformed, len(body), hostFrameHeaderLen)
	}
	hostFrame := HostFrame{
		RequestID:  binary.BigEndian.Uint64(body[:hostFrameHeaderLen]),
		FrameBytes: append([]byte(nil), body[hostFrameHeaderLen:]...),
	}
	if err := validateHostFrame(hostFrame); err != nil {
		return HostFrame{}, err
	}
	return hostFrame, nil
}

func validateHostFrame(hostFrame HostFrame) error {
	if len(hostFrame.FrameBytes) == 0 {
		return fmt.Errorf("shimwire: %w: HostFrame has no frame bytes", ErrMalformed)
	}
	if len(hostFrame.FrameBytes) > MaxHostFrameBytes {
		return fmt.Errorf("shimwire: %w: HostFrame has %d frame bytes", ErrMessageTooLarge, len(hostFrame.FrameBytes))
	}
	frame, err := attachwire.DecodeFrame(hostFrame.FrameBytes)
	if err != nil || !bytes.Equal(frame.Encode(), hostFrame.FrameBytes) {
		return fmt.Errorf("shimwire: %w: HostFrame is not one canonical attach frame", ErrMalformed)
	}
	if frame.Seq == 0 {
		return fmt.Errorf("shimwire: %w: HostFrame sequence must be positive", ErrMalformed)
	}
	switch frame.Type {
	case attachwire.TypeOutput:
		if hostFrame.RequestID != 0 {
			return fmt.Errorf("shimwire: %w: non-Snapshot HostFrame carries request id", ErrMalformed)
		}
	case attachwire.TypeResize:
		if hostFrame.RequestID != 0 {
			return fmt.Errorf("shimwire: %w: non-Snapshot HostFrame carries request id", ErrMalformed)
		}
		if _, err := attachwire.DecodeResize(frame.Payload); err != nil {
			return fmt.Errorf("shimwire: %w: invalid applied Resize HostFrame", ErrMalformed)
		}
	case attachwire.TypeMarker:
		if hostFrame.RequestID != 0 {
			return fmt.Errorf("shimwire: %w: non-Snapshot HostFrame carries request id", ErrMalformed)
		}
		if _, err := attachwire.DecodeMarker(frame.Payload); err != nil {
			return fmt.Errorf("shimwire: %w: invalid Marker HostFrame", ErrMalformed)
		}
	case attachwire.TypeSnapshot:
		if _, err := attachwire.DecodeSnapshotEnvelope(frame.Payload); err != nil {
			return fmt.Errorf("shimwire: %w: invalid Snapshot HostFrame", ErrMalformed)
		}
	case attachwire.TypeExit:
		if hostFrame.RequestID != 0 {
			return fmt.Errorf("shimwire: %w: non-Snapshot HostFrame carries request id", ErrMalformed)
		}
		if _, err := attachwire.DecodeExit(frame.Payload); err != nil {
			return fmt.Errorf("shimwire: %w: invalid Exit HostFrame", ErrMalformed)
		}
	default:
		return fmt.Errorf("shimwire: %w: attach type %s is not a host-sequence observation", ErrMalformed, frame.Type)
	}
	return nil
}

const (
	snapshotRequestLen      = 17
	snapshotResultHeaderLen = 27
)

// EncodeSnapshotRequest uses a fixed binary header; arbitrary result bytes are
// never routed through JSON/base64.
func EncodeSnapshotRequest(r SnapshotRequest) ([]byte, error) {
	if r.RequestID == 0 || r.Generation == 0 || !r.Mode.Known() {
		return nil, fmt.Errorf("shimwire: %w: invalid snapshot request id=%d generation=%d mode=%s", ErrMalformed, r.RequestID, r.Generation, r.Mode)
	}
	b := make([]byte, snapshotRequestLen)
	binary.BigEndian.PutUint64(b[0:8], r.RequestID)
	binary.BigEndian.PutUint64(b[8:16], uint64(r.Generation))
	b[16] = byte(r.Mode)
	return b, nil
}

// DecodeSnapshotRequest strictly decodes the fixed v2 request body.
func DecodeSnapshotRequest(body []byte) (SnapshotRequest, error) {
	if len(body) != snapshotRequestLen {
		return SnapshotRequest{}, fmt.Errorf("shimwire: %w: snapshot request body %d bytes, want %d", ErrMalformed, len(body), snapshotRequestLen)
	}
	r := SnapshotRequest{RequestID: binary.BigEndian.Uint64(body[0:8]), Generation: Generation(binary.BigEndian.Uint64(body[8:16])), Mode: SnapshotMode(body[16])}
	if r.RequestID == 0 || r.Generation == 0 {
		return SnapshotRequest{}, fmt.Errorf("shimwire: %w: invalid snapshot request id=%d generation=%d mode=%s", ErrMalformed, r.RequestID, r.Generation, r.Mode)
	}
	return r, nil
}

var snapshotResultCodes = map[ErrorCode]byte{
	"": 0, CodeMalformed: 1, CodeStaleGeneration: 2, CodeDuplicateChanged: 3,
	CodeRequestLedgerFull: 4, CodeExited: 5, CodeInternal: 6, CodeRequestMismatch: 7, CodeTimeout: 8,
}

var snapshotResultCodesByByte = func() map[byte]ErrorCode {
	m := make(map[byte]ErrorCode, len(snapshotResultCodes))
	for code, value := range snapshotResultCodes {
		m[value] = code
	}
	return m
}()

// SnapshotResultMessageBytes is the exact framed size — type byte plus body —
// that EncodeSnapshotResult will produce for a payload of payloadLen bytes. It
// is the number Writer compares against MaxMessageBytes.
func SnapshotResultMessageBytes(payloadLen int) int {
	return 1 + snapshotResultHeaderLen + payloadLen
}

// EncodeSnapshotResult preserves Bytes verbatim after a fixed binary header.
func EncodeSnapshotResult(r SnapshotResult) ([]byte, error) {
	status, ok := snapshotResultCodes[r.Code]
	if !ok || r.RequestID == 0 || r.Generation == 0 || (r.Code == "" && !r.Mode.Known()) {
		return nil, fmt.Errorf("shimwire: %w: invalid snapshot result correlation/status", ErrMalformed)
	}
	if r.Code != "" && (r.AtSeq != 0 || r.InStream || len(r.Bytes) != 0) {
		return nil, fmt.Errorf("shimwire: %w: refused snapshot result carries success fields", ErrMalformed)
	}
	b := make([]byte, snapshotResultHeaderLen+len(r.Bytes))
	binary.BigEndian.PutUint64(b[0:8], r.RequestID)
	binary.BigEndian.PutUint64(b[8:16], uint64(r.Generation))
	b[16], b[17] = byte(r.Mode), status
	binary.BigEndian.PutUint64(b[18:26], r.AtSeq)
	if r.InStream {
		b[26] = 1
	}
	copy(b[snapshotResultHeaderLen:], r.Bytes)
	return b, nil
}

// DecodeSnapshotResult strictly decodes the fixed header and opaque tail.
func DecodeSnapshotResult(body []byte) (SnapshotResult, error) {
	if len(body) < snapshotResultHeaderLen {
		return SnapshotResult{}, fmt.Errorf("shimwire: %w: snapshot result body %d bytes, need >= %d", ErrMalformed, len(body), snapshotResultHeaderLen)
	}
	code, ok := snapshotResultCodesByByte[body[17]]
	r := SnapshotResult{RequestID: binary.BigEndian.Uint64(body[0:8]), Generation: Generation(binary.BigEndian.Uint64(body[8:16])), Mode: SnapshotMode(body[16]), Code: code, AtSeq: binary.BigEndian.Uint64(body[18:26]), InStream: body[26] == 1, Bytes: append([]byte(nil), body[snapshotResultHeaderLen:]...)}
	if !ok || body[26] > 1 || r.RequestID == 0 || r.Generation == 0 || (r.Code == "" && !r.Mode.Known()) {
		return SnapshotResult{}, fmt.Errorf("shimwire: %w: invalid snapshot result correlation/status", ErrMalformed)
	}
	if r.Code != "" && (r.AtSeq != 0 || r.InStream || len(r.Bytes) != 0) {
		return SnapshotResult{}, fmt.Errorf("shimwire: %w: refused snapshot result carries success fields", ErrMalformed)
	}
	return r, nil
}

// ResizeMsg is authoritative geometry from the controller.
type ResizeMsg struct {
	Generation Generation `json:"generation"`
	Cols       uint32     `json:"cols"`
	Rows       uint32     `json:"rows"`
	PxWidth    uint32     `json:"pxWidth"`
	PxHeight   uint32     `json:"pxHeight"`
}

// StopMsg is a generation-fenced stop with a typed reason.
type StopMsg struct {
	Generation Generation `json:"generation"`
	Reason     StopReason `json:"reason"`
}

// HeartbeatMsg is bidirectional liveness. From the daemon it also ACKNOWLEDGES
// output: AckedSeq is the highest sequence the daemon has durably forwarded, and
// it is what a later adoption resumes from.
type HeartbeatMsg struct {
	Generation Generation `json:"generation,omitempty"`
	AckedSeq   uint64     `json:"ackedSeq,omitempty"`
	Phase      Phase      `json:"phase,omitempty"`
	// OrphanDeadlineAt is set only on the shim's answer to a daemon keepalive
	// sent while the shim is orphaned: the Unix-nanosecond instant the shim
	// re-armed its own §D8 deadline to. It is an OBSERVATION of the shim's own
	// clock, never an instruction — the shim owns that deadline, and a daemon
	// that reads a value it did not expect learns the truth rather than
	// imposing one. Absent on every ordinary heartbeat.
	OrphanDeadlineAt int64 `json:"orphanDeadlineAt,omitempty"`
	// Hold is set only on an orphan keepalive a SUCCESSOR daemon sends before
	// it has authority to adopt, and on the shim's answer to it. See
	// OrphanHold. A shim that predates holds decodes this strictly, answers
	// malformed, and the successor falls back to a plain keepalive.
	Hold *OrphanHold `json:"hold,omitempty"`
	// MoveControl is set only on a generation-fenced cooperative session-move
	// stop request (controller -> shim) and its correlated response (shim ->
	// controller). Absent on every ordinary heartbeat. A shim that predates
	// cooperative move control decodes this strictly and answers malformed,
	// which the controller surfaces as unsupported without touching the session.
	MoveControl *MoveControl `json:"moveControl,omitempty"`
}

// MoveControlAction names one phase of the 2-phase cooperative session-move
// stop handshake carried on generation-fenced Heartbeat frames.
type MoveControlAction string

// Closed set of MoveControlAction values.
const (
	MoveControlPrepare MoveControlAction = "prepare"
	MoveControlCommit  MoveControlAction = "commit"
	MoveControlAbort   MoveControlAction = "abort"
)

// MoveControlLostWork describes one interrupted unit of work recorded during a
// cooperative session-move stop.
type MoveControlLostWork struct {
	Kind      string `json:"kind"`
	ToolUseID string `json:"toolUseId,omitempty"`
	ToolName  string `json:"toolName,omitempty"`
	Reason    string `json:"reason"`
}

// MoveControl carries one generation-fenced cooperative session-move stop
// request (controller -> shim) or correlated response (shim -> controller).
type MoveControl struct {
	// PrepareID echoes the prepare request ID on commit and abort.
	PrepareID             uint64            `json:"prepareId,omitempty"`
	RequestID             uint64            `json:"requestId"`
	Action                MoveControlAction `json:"action"`
	StopBoundNanos        int64             `json:"stopBound,omitempty"`
	GroupExited           bool              `json:"groupExited,omitempty"`
	ExitGraceMs           *int64            `json:"exitGraceMs,omitempty"`
	FinalCaptureReserveMs int64             `json:"finalCaptureReserveMs,omitempty"`
	// TimeoutNanos is the remaining move budget at send time.
	TimeoutNanos           int64                 `json:"timeout,omitempty"`
	QuietIntervalNanos     int64                 `json:"quietInterval,omitempty"`
	Status                 string                `json:"status,omitempty"`
	RefusalCode            string                `json:"refusalCode,omitempty"`
	RefusalMessage         string                `json:"refusalMessage,omitempty"`
	SafePointSource        string                `json:"safePointSource,omitempty"`
	CleanExitUsed          bool                  `json:"cleanExitUsed,omitempty"`
	EscalatedToSignal      bool                  `json:"escalatedToSignal,omitempty"`
	Interrupted            bool                  `json:"interrupted,omitempty"`
	LostWork               []MoveControlLostWork `json:"lostWork,omitempty"`
	TranscriptCompleteness string                `json:"transcriptCompleteness,omitempty"`
	TranscriptGaps         []string              `json:"transcriptGaps,omitempty"`
}

// OrphanHold asks an orphaned shim to keep its harness alive while a local
// successor daemon waits for authority to adopt it.
//
// A hold is NOT a claim. It carries no controller generation, credential or
// authority, and it never lets anything write to the harness. It only changes
// what the orphan deadline does: while a hold is renewed, an expiring deadline
// re-arms instead of reaping. A hold that stops being renewed lapses one
// orphan deadline after its last renewal and the ordinary reap runs.
//
// HolderGeneration orders competing successors without a wall clock. A new
// holder sends zero; the shim assigns the next value of its own monotonic
// counter, and the newest holder wins. A renewal or cancel presenting a lower
// generation than the one honoured is refused with stale_generation, which is
// how an older successor learns it has been superseded. Cancel ends the orphan
// episode and reaps at once, the local cancellation path for a session nobody
// can adopt yet; Reason is logged by the shim.
//
// CeilingNanos bounds a hold in time: the shim refuses to place or renew it
// (with the timeout code) once that long has passed since it lost its controller. It is
// measured on the shim's own clock, so no successor can extend a harness past
// it, however many successors come and go. Zero places no ceiling.
//
// On the shim's answer, HolderID/HolderGeneration name the holder now
// honoured, HeldSinceUnixNano is when that holder's hold began, and
// OrphanedSinceUnixNano is when the shim lost its controller — the instant a
// holder measures its hold ceiling from, whichever successor holds.
type OrphanHold struct {
	HolderID              string `json:"holderId"`
	HolderGeneration      uint64 `json:"holderGeneration,omitempty"`
	Cancel                bool   `json:"cancel,omitempty"`
	Reason                string `json:"reason,omitempty"`
	CeilingNanos          int64  `json:"ceiling,omitempty"`
	HeldSinceUnixNano     int64  `json:"heldSince,omitempty"`
	OrphanedSinceUnixNano int64  `json:"orphanedSince,omitempty"`
}

// ExitMsg is the immutable terminal observation. Once emitted it never changes,
// and it is the only thing that closes the lifecycle loop (§D10).
type ExitMsg struct {
	Seq      uint64 `json:"seq"`
	ExitCode uint64 `json:"exitCode"`
	Signal   string `json:"signal,omitempty"`
}

// ErrorMsg is a closed code plus display-only detail.
type ErrorMsg struct {
	Code   ErrorCode `json:"code"`
	Detail string    `json:"detail,omitempty"`
}

// ---- typed encode/decode ---------------------------------------------------

// encodeJSON marshals a control body. Marshalling these fixed structs cannot
// fail in practice, but the error is still surfaced rather than dropped.
func encodeJSON(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("shimwire: encode: %w", err)
	}
	return b, nil
}

// decodeJSON decodes a control body STRICTLY: an unknown field is a protocol
// error. Strictness is the point — a field a peer does not understand is a
// capability it does not have, and accepting it silently is the "protocol
// mismatch becomes a silent downgrade" failure the ADR forbids.
func decodeJSON(body []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("shimwire: %w: %v", ErrMalformed, err)
	}
	// Prove EOF. Decoder.More reports array/object membership and does not reject
	// a second top-level document.
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("shimwire: %w: trailing document after message body", ErrMalformed)
		}
		return fmt.Errorf("shimwire: %w: trailing bytes after message body: %v", ErrMalformed, err)
	}
	return nil
}

// EncodeHello encodes a Hello body.
func EncodeHello(h Hello) ([]byte, error) {
	if h.Workload != "" && h.Workload != ProfileInteractive && h.Workload != ProfileHeadless {
		return nil, fmt.Errorf("shimwire: %w: unknown workload %q", ErrMalformed, h.Workload)
	}
	if old, ok := h.Extensions.Values[ExtWorkload]; ok && (h.Workload != ProfileHeadless || old != WorkloadHeadless) {
		// A caller map carrying the workload key beside a disagreeing field is
		// ambiguous about which profile this shim claims: a headless
		// advertisement riding on an interactive field (or the reverse) would
		// let the two sources tell different peers different stories. Fail
		// closed in both directions, not only when the field is headless. The
		// key is only ever "headless": an interactive shim omits it, so an
		// explicit interactive value is refused too, as DecodeHello would.
		return nil, fmt.Errorf("shimwire: %w: conflicting workload advertisement", ErrMalformed)
	}
	if err := checkWorkloadRange(h.Workload, h.Min); err != nil {
		return nil, err
	}
	if h.Workload == ProfileHeadless {
		values := make(map[string]string, len(h.Extensions.Values)+1)
		for k, v := range h.Extensions.Values {
			values[k] = v
		}
		values[ExtWorkload] = WorkloadHeadless
		h.Extensions.Values = values
	}
	if h.Continuation != nil {
		value, err := encodeJSON(h.Continuation)
		if err != nil {
			return nil, err
		}
		if len(value) > MaxCheckpointCapabilityBytes {
			return nil, fmt.Errorf("shimwire: %w: oversized checkpoint capability", ErrMalformed)
		}
		values := make(map[string]string, len(h.Extensions.Values)+1)
		for k, v := range h.Extensions.Values {
			values[k] = v
		}
		if old, ok := values[ExtContinuationCheckpoint]; ok && old != string(value) {
			return nil, fmt.Errorf("shimwire: %w: conflicting checkpoint capability", ErrMalformed)
		}
		values[ExtContinuationCheckpoint] = string(value)
		h.Extensions.Values = values
	}
	if _, err := h.Extensions.CheckpointCapability(); err != nil {
		return nil, err
	}
	return encodeJSON(h)
}

// DecodeHello strictly decodes a Hello body.
func DecodeHello(body []byte) (Hello, error) {
	var h Hello
	if err := decodeJSON(body, &h); err != nil {
		return h, err
	}
	workload, err := h.Extensions.Workload()
	if err != nil {
		return h, err
	}
	if err := checkWorkloadRange(workload, h.Min); err != nil {
		return h, err
	}
	h.Workload = workload
	h.Continuation, err = h.Extensions.CheckpointCapability()
	return h, err
}

// EncodeWelcome encodes a Welcome body.
func EncodeWelcome(w Welcome) ([]byte, error) { return encodeJSON(w) }

// DecodeWelcome strictly decodes a Welcome body.
func DecodeWelcome(body []byte) (Welcome, error) {
	var w Welcome
	err := decodeJSON(body, &w)
	return w, err
}

// EncodeAdopted encodes an Adopted body.
func EncodeAdopted(a Adopted) ([]byte, error) { return encodeJSON(a) }

// DecodeAdopted strictly decodes an Adopted body.
func DecodeAdopted(body []byte) (Adopted, error) {
	var a Adopted
	err := decodeJSON(body, &a)
	return a, err
}

// EncodeGap encodes a Gap body.
func EncodeGap(g GapMsg) ([]byte, error) { return encodeJSON(g) }

// DecodeGap strictly decodes a Gap body and rejects an unknown reason or an
// inverted range.
func DecodeGap(body []byte) (GapMsg, error) {
	var g GapMsg
	if err := decodeJSON(body, &g); err != nil {
		return g, err
	}
	if !g.Reason.Known() {
		return g, fmt.Errorf("shimwire: %w: unknown gap reason %q", ErrMalformed, g.Reason)
	}
	if g.FromSeq > g.ToSeq {
		return g, fmt.Errorf("shimwire: %w: inverted gap range [%d,%d]", ErrMalformed, g.FromSeq, g.ToSeq)
	}
	return g, nil
}

// EncodeSnapshot encodes a Snapshot body.
func EncodeSnapshot(s SnapshotMsg) ([]byte, error) { return encodeJSON(s) }

// DecodeSnapshot strictly decodes a Snapshot body.
func DecodeSnapshot(body []byte) (SnapshotMsg, error) {
	var s SnapshotMsg
	err := decodeJSON(body, &s)
	return s, err
}

// EncodeResize encodes a Resize body.
func EncodeResize(r ResizeMsg) ([]byte, error) { return encodeJSON(r) }

// DecodeResize strictly decodes a Resize body.
func DecodeResize(body []byte) (ResizeMsg, error) {
	var r ResizeMsg
	err := decodeJSON(body, &r)
	return r, err
}

// EncodeStop encodes a Stop body.
func EncodeStop(s StopMsg) ([]byte, error) { return encodeJSON(s) }

// DecodeStop strictly decodes a Stop body and rejects an unknown reason.
func DecodeStop(body []byte) (StopMsg, error) {
	var s StopMsg
	if err := decodeJSON(body, &s); err != nil {
		return s, err
	}
	if !s.Reason.Known() {
		return s, fmt.Errorf("shimwire: %w: unknown stop reason %q", ErrMalformed, s.Reason)
	}
	return s, nil
}

// EncodeHeartbeat encodes a Heartbeat body.
func EncodeHeartbeat(h HeartbeatMsg) ([]byte, error) { return encodeJSON(h) }

// DecodeHeartbeat strictly decodes a Heartbeat body.
func DecodeHeartbeat(body []byte) (HeartbeatMsg, error) {
	var h HeartbeatMsg
	err := decodeJSON(body, &h)
	return h, err
}

// EncodeExit encodes an Exit body.
func EncodeExit(e ExitMsg) ([]byte, error) { return encodeJSON(e) }

// DecodeExit strictly decodes an Exit body.
func DecodeExit(body []byte) (ExitMsg, error) {
	var e ExitMsg
	err := decodeJSON(body, &e)
	return e, err
}

// EncodeError encodes an Error body.
func EncodeError(e ErrorMsg) ([]byte, error) { return encodeJSON(e) }

// DecodeError strictly decodes an Error body.
func DecodeError(body []byte) (ErrorMsg, error) {
	var e ErrorMsg
	err := decodeJSON(body, &e)
	return e, err
}

// ---- headless workload profile (selected v6) -------------------------------

// CredentialUpdate is the controller-to-shim bearer rotation: the new worker
// id, bearer and expiry a refreshed controller pushes over the fenced shim
// connection. It is a mutating frame — the shim rejects it unless its
// generation matches the adopted controller's, so an old controller that
// resurfaces can never overwrite a newer credential. RequestID is nonzero and
// strictly increasing per controller connection: it is the key the exact-retry
// / changed-duplicate correlation a later slice provides reads. ExpiresAt is a
// signed Unix-nanosecond instant, nonzero. The bearer is a control secret: it
// is never written to disk, logs, the discovery record or the tombstone.
type CredentialUpdate struct {
	RequestID  uint64     `json:"requestId"`
	Generation Generation `json:"generation"`
	WorkerID   string     `json:"workerId"`
	Bearer     string     `json:"bearer"`
	ExpiresAt  int64      `json:"expiresAt"`
}

// String formats a CredentialUpdate without its bearer: the bearer is a
// control secret that is never written to disk, logs, the discovery record
// or the tombstone, so the default struct formatting — which would print
// every field — must never be the way one reaches a log line. The field
// width mirrors %+v so greps for the familiar shape still land.
func (u CredentialUpdate) String() string {
	return fmt.Sprintf(
		"{RequestID:%d Generation:%d WorkerID:%s Bearer:[redacted] ExpiresAt:%d}",
		u.RequestID, u.Generation, u.WorkerID, u.ExpiresAt,
	)
}

// GoString formats a CredentialUpdate for %#v without its bearer, for the
// same reason as String: a bearer must never reach a log line through a
// formatting verb.
func (u CredentialUpdate) GoString() string {
	return fmt.Sprintf(
		"shimwire.CredentialUpdate{RequestID:%d, Generation:%d, WorkerID:%q, Bearer:\"[redacted]\", ExpiresAt:%d}",
		u.RequestID, u.Generation, u.WorkerID, u.ExpiresAt,
	)
}

// CredentialResult is the shim's correlated answer to one CredentialUpdate,
// keyed by the request's own id so an exact retry returns its first result
// and a reused id with changed content is duplicate_changed. Status uses the
// closed result set by name: success, malformed, stale_generation,
// duplicate_changed, request_ledger_full, internal, request_mismatch, timeout.
// Exited is never used here — a shim that has written its terminal
// observation answers internal. A refusal carries no credential material
// back.
type CredentialResult struct {
	RequestID  uint64           `json:"requestId"`
	Generation Generation       `json:"generation"`
	Status     CredentialStatus `json:"status"`
}

// CredentialStatus is the closed set of correlated credential outcomes.
type CredentialStatus string

// The closed credential-status registry: the result-code set the contract
// names, minus exited (see CredentialResult).
const (
	CredentialSuccess           CredentialStatus = "success"
	CredentialMalformed         CredentialStatus = "malformed"
	CredentialStaleGeneration   CredentialStatus = "stale_generation"
	CredentialDuplicateChanged  CredentialStatus = "duplicate_changed"
	CredentialRequestLedgerFull CredentialStatus = "request_ledger_full"
	CredentialInternal          CredentialStatus = "internal"
	CredentialRequestMismatch   CredentialStatus = "request_mismatch"
	CredentialTimeout           CredentialStatus = "timeout"
)

// Known reports whether s is an assigned credential status.
func (s CredentialStatus) Known() bool {
	switch s {
	case CredentialSuccess, CredentialMalformed, CredentialStaleGeneration,
		CredentialDuplicateChanged, CredentialRequestLedgerFull, CredentialInternal,
		CredentialRequestMismatch, CredentialTimeout:
		return true
	default:
		return false
	}
}

// HeadlessExitCause is the closed set of causes a headless terminal
// observation may report.
type HeadlessExitCause string

// The closed v6 headless-exit-cause registry.
const (
	// HeadlessExitCompleted: the runner reached its own end, successful or
	// not.
	HeadlessExitCompleted HeadlessExitCause = "completed"
	// HeadlessExitOrphaned: the orphan deadline ended the run.
	HeadlessExitOrphaned HeadlessExitCause = "orphaned"
	// HeadlessExitStoppedForResume: the run stopped with its resume record
	// written; it is not a session end.
	HeadlessExitStoppedForResume HeadlessExitCause = "stopped_for_resume"
	// HeadlessExitShimFailure: the runner is gone and the observation is
	// written by the adopting controller's janitor, never sent on the wire.
	HeadlessExitShimFailure HeadlessExitCause = "shim_failure"
)

// Known reports whether c is an assigned v6 headless-exit cause.
func (c HeadlessExitCause) Known() bool {
	switch c {
	case HeadlessExitCompleted, HeadlessExitOrphaned,
		HeadlessExitStoppedForResume, HeadlessExitShimFailure:
		return true
	default:
		return false
	}
}

// HeadlessExitState is the closed set of terminal-status outbox states a
// headless terminal observation may report.
type HeadlessExitState string

// The closed v6 headless-exit-state registry.
const (
	// HeadlessExitDelivered: the terminal-status bytes reached the receiver.
	HeadlessExitDelivered HeadlessExitState = "delivered"
	// HeadlessExitPending: the terminal-status bytes are retained in the
	// outbox for the replacement controller to replay.
	HeadlessExitPending HeadlessExitState = "pending"
	// HeadlessExitNone: no terminal status was written, valid only with the
	// stopped_for_resume cause.
	HeadlessExitNone HeadlessExitState = "none"
)

// Known reports whether s is an assigned v6 headless-exit outbox state. The
// none state is closed but cause-bound; DecodeHeadlessExit pins that binding.
func (s HeadlessExitState) Known() bool {
	switch s {
	case HeadlessExitDelivered, HeadlessExitPending, HeadlessExitNone:
		return true
	default:
		return false
	}
}

// HeadlessExit is the immutable terminal observation of a headless seat, the
// sole terminal authority of its lineage — no legacy Exit accompanies it. Seq
// is always 1: the headless profile has no host output stream, so the terminal
// observation is its only sequence-bearing message. Cause and OutboxState use
// the closed registries above; ProcessEpoch and ObservedAt name the shim
// incarnation and the observation instant. OutboxKey/OutboxState name the
// session's terminal-status outbox record and its state; pending names what
// the replacement controller must replay, delivered names what it must not
// send again, and none — valid only with stopped_for_resume — marks a resume
// that wrote no terminal. GroupReaped is true only after the harness process
// group was proved gone.
type HeadlessExit struct {
	Seq          uint64            `json:"seq"`
	ProcessEpoch uint64            `json:"processEpoch"`
	ExitCode     uint64            `json:"exitCode"`
	Signal       string            `json:"signal,omitempty"`
	GroupReaped  bool              `json:"groupReaped"`
	Cause        HeadlessExitCause `json:"cause"`
	OutboxKey    string            `json:"outboxKey"`
	OutboxState  HeadlessExitState `json:"outboxState"`
	ObservedAt   int64             `json:"observedAt"`
}

// credentialWorkerIDMax is the contract bound on the registration the bearer
// belongs to: 1–256 bytes. It may differ from the registration the session
// was claimed under.
const credentialWorkerIDMax = 256

// credentialBearerMax is the contract bound on the opaque credential: 1–16384
// bytes.
const credentialBearerMax = 16384

// EncodeCredentialUpdate encodes a CredentialUpdate body.
func EncodeCredentialUpdate(u CredentialUpdate) ([]byte, error) {
	if u.RequestID == 0 || u.Generation == 0 || len(u.WorkerID) == 0 ||
		len(u.WorkerID) > credentialWorkerIDMax || len(u.Bearer) == 0 ||
		len(u.Bearer) > credentialBearerMax || u.ExpiresAt <= 0 {
		return nil, fmt.Errorf("shimwire: %w: incomplete credential update", ErrMalformed)
	}
	return encodeJSON(u)
}

// DecodeCredentialUpdate strictly decodes a CredentialUpdate body and rejects
// a missing request id or fence, a worker id or bearer outside its contract
// bound, or a non-positive Unix-nanosecond expiry. An empty bearer is refused
// at the codec so a rotation can never blank the runner's credential by
// accident.
func DecodeCredentialUpdate(body []byte) (CredentialUpdate, error) {
	var u CredentialUpdate
	if err := decodeJSON(body, &u); err != nil {
		return u, err
	}
	if u.RequestID == 0 || u.Generation == 0 || len(u.WorkerID) == 0 ||
		len(u.WorkerID) > credentialWorkerIDMax || len(u.Bearer) == 0 ||
		len(u.Bearer) > credentialBearerMax || u.ExpiresAt <= 0 {
		return u, fmt.Errorf("shimwire: %w: incomplete credential update", ErrMalformed)
	}
	return u, nil
}

// EncodeCredentialResult encodes a CredentialResult body.
func EncodeCredentialResult(r CredentialResult) ([]byte, error) {
	if r.RequestID == 0 || r.Generation == 0 || !r.Status.Known() {
		return nil, fmt.Errorf("shimwire: %w: incomplete credential result", ErrMalformed)
	}
	return encodeJSON(r)
}

// DecodeCredentialResult strictly decodes a CredentialResult body. The result
// is correlated by request id and carries the committed generation with
// exactly one assigned status (see CredentialResult); an unknown status —
// exited included — is a protocol defect, surfaced rather than guessed.
func DecodeCredentialResult(body []byte) (CredentialResult, error) {
	var r CredentialResult
	if err := decodeJSON(body, &r); err != nil {
		return r, err
	}
	if r.RequestID == 0 || r.Generation == 0 || !r.Status.Known() {
		return r, fmt.Errorf("shimwire: %w: incomplete credential result", ErrMalformed)
	}
	return r, nil
}

// EncodeHeadlessExit encodes a HeadlessExit body.
func EncodeHeadlessExit(e HeadlessExit) ([]byte, error) {
	if err := validateHeadlessExit(e); err != nil {
		return nil, err
	}
	return encodeJSON(e)
}

// DecodeHeadlessExit strictly decodes a HeadlessExit body and rejects a
// non-1 sequence, an unknown cause, an unknown outbox state, a missing
// observation instant, the none state outside stopped_for_resume, or an
// outbox key that is missing where the state requires one. None marks a
// resume that wrote no terminal, so it names no record; delivered and pending
// name what the replacement controller must not resend / must replay.
func DecodeHeadlessExit(body []byte) (HeadlessExit, error) {
	var e HeadlessExit
	if err := decodeJSON(body, &e); err != nil {
		return e, err
	}
	if err := validateHeadlessExit(e); err != nil {
		return e, err
	}
	return e, nil
}

func validateHeadlessExit(e HeadlessExit) error {
	if e.Seq != 1 {
		return fmt.Errorf("shimwire: %w: headless exit seq %d, want 1", ErrMalformed, e.Seq)
	}
	if !e.Cause.Known() {
		return fmt.Errorf("shimwire: %w: unknown headless exit cause %q", ErrMalformed, e.Cause)
	}
	if !e.OutboxState.Known() {
		return fmt.Errorf("shimwire: %w: unknown headless outbox state %q", ErrMalformed, e.OutboxState)
	}
	if e.ProcessEpoch == 0 || e.ObservedAt <= 0 {
		return fmt.Errorf("shimwire: %w: headless exit without incarnation or observation instant", ErrMalformed)
	}
	if e.OutboxState == HeadlessExitNone {
		if e.Cause != HeadlessExitStoppedForResume {
			return fmt.Errorf("shimwire: %w: headless outbox none outside stopped_for_resume", ErrMalformed)
		}
		// None marks a resume that wrote no terminal, so it names no record:
		// a key beside none claims a terminal exists that the state denies.
		if e.OutboxKey != "" {
			return fmt.Errorf("shimwire: %w: headless outbox none names a record", ErrMalformed)
		}
		return nil
	}
	if e.OutboxKey == "" {
		return fmt.Errorf("shimwire: %w: headless exit without an outbox key", ErrMalformed)
	}
	return nil
}

// ---- byte-carrying messages ------------------------------------------------

// outputHeaderLen is seq(u64) + relTime(u64).
const outputHeaderLen = 16

// EncodeOutput frames one shim-produced output chunk: a fixed binary header
// carrying the SHIM-ALLOCATED host sequence, then the raw terminal bytes
// verbatim. Terminal bytes never pass through a text encoding here — they are
// arbitrary binary and re-encoding them is both wasteful and a corruption risk.
func EncodeOutput(seq, relTime uint64, data []byte) []byte {
	buf := make([]byte, outputHeaderLen+len(data))
	binary.BigEndian.PutUint64(buf[0:8], seq)
	binary.BigEndian.PutUint64(buf[8:16], relTime)
	copy(buf[outputHeaderLen:], data)
	return buf
}

// DecodeOutput splits an Output body. The returned slice ALIASES body; callers
// that retain it past the read loop must copy (the reader hands out a fresh
// buffer per message, so the common path needs no copy).
func DecodeOutput(body []byte) (seq, relTime uint64, data []byte, err error) {
	if len(body) < outputHeaderLen {
		return 0, 0, nil, fmt.Errorf("shimwire: %w: output body %d bytes, need >= %d", ErrMalformed, len(body), outputHeaderLen)
	}
	seq = binary.BigEndian.Uint64(body[0:8])
	relTime = binary.BigEndian.Uint64(body[8:16])
	return seq, relTime, body[outputHeaderLen:], nil
}

// inputHeaderLen is generation(u64).
const inputHeaderLen = 8

// EncodeInput frames controller input: the fencing generation, then the input
// bytes verbatim. The generation rides in the header rather than a side channel
// precisely so the shim cannot accept the bytes without also seeing the fence.
func EncodeInput(gen Generation, data []byte) []byte {
	buf := make([]byte, inputHeaderLen+len(data))
	binary.BigEndian.PutUint64(buf[0:8], uint64(gen))
	copy(buf[inputHeaderLen:], data)
	return buf
}

// DecodeInput splits an Input body. The returned slice aliases body.
func DecodeInput(body []byte) (Generation, []byte, error) {
	if len(body) < inputHeaderLen {
		return 0, nil, fmt.Errorf("shimwire: %w: input body %d bytes, need >= %d", ErrMalformed, len(body), inputHeaderLen)
	}
	return Generation(binary.BigEndian.Uint64(body[0:8])), body[inputHeaderLen:], nil
}

// attributedInputHeaderLen is generation(u64) + userIdLen(u16).
const attributedInputHeaderLen = 8 + 2

// maxAttributedInputUserID bounds the relay-stamped userId this frame can
// carry — comfortably above any real platform-issued id or the shared SYSTEM
// sentinel (attachwire.SystemNudgeUserID) — while keeping the length prefix a
// fixed 2 bytes.
const maxAttributedInputUserID = 1<<16 - 1

// EncodeAttributedInput frames v4 AttributedInput (TypeAttributedInput, legal
// only at selected v4+): the fencing generation, then the relay-stamped
// userId length-prefixed so a decoder never has to guess where it ends and
// the input bytes begin, then the input bytes verbatim.
//
// This is a NEW message type carrying a NEW payload shape — it does not
// change EncodeInput/DecodeInput or TypeInput's byte-identical selected
// v1/v2/v3 wire in any way (see the V4 doc in version.go for why: the corpus
// treats "change what an existing selected version's bytes mean" as the one
// unacceptable move, and "add a new type at a new selected version" as the
// compatible one).
func EncodeAttributedInput(gen Generation, userID, data []byte) ([]byte, error) {
	if len(userID) > maxAttributedInputUserID {
		return nil, fmt.Errorf("shimwire: %w: attributed input userId %d bytes, max %d", ErrMalformed, len(userID), maxAttributedInputUserID)
	}
	buf := make([]byte, attributedInputHeaderLen+len(userID)+len(data))
	binary.BigEndian.PutUint64(buf[0:8], uint64(gen))
	binary.BigEndian.PutUint16(buf[8:10], uint16(len(userID))) //nolint:gosec // G115: bounded by maxAttributedInputUserID above
	copy(buf[attributedInputHeaderLen:attributedInputHeaderLen+len(userID)], userID)
	copy(buf[attributedInputHeaderLen+len(userID):], data)
	return buf, nil
}

// DecodeAttributedInput splits an AttributedInput body. The returned
// userID/data slices alias body.
func DecodeAttributedInput(body []byte) (gen Generation, userID, data []byte, err error) {
	if len(body) < attributedInputHeaderLen {
		return 0, nil, nil, fmt.Errorf("shimwire: %w: attributed input body %d bytes, need >= %d", ErrMalformed, len(body), attributedInputHeaderLen)
	}
	gen = Generation(binary.BigEndian.Uint64(body[0:8]))
	userIDLen := int(binary.BigEndian.Uint16(body[8:10]))
	if len(body) < attributedInputHeaderLen+userIDLen {
		return 0, nil, nil, fmt.Errorf("shimwire: %w: attributed input declared userId length %d exceeds body", ErrMalformed, userIDLen)
	}
	userID = body[attributedInputHeaderLen : attributedInputHeaderLen+userIDLen]
	data = body[attributedInputHeaderLen+userIDLen:]
	return gen, userID, data, nil
}
