package attachtest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RenseiAI/donmai/attachwire"
	"github.com/coder/websocket"
)

// Config configures a StubRelay.
type Config struct {
	// Addr is the loopback listen address. Empty → 127.0.0.1:0 (ephemeral port).
	Addr string
	// RoomID names the default room; it must match the AttachURL path segment.
	RoomID string
	// ExtraRoomIDs adds further independent rooms served by the same relay
	// process, each at its own …/rooms/<id> route. The StubRelay accessors
	// address the default room; Room(id) addresses any of them. A process-wide
	// fault (SimulateRingLoss) hits every room at once, which is how a real
	// relay restart lands on all of its live sessions together.
	ExtraRoomIDs []string
	// RingSize bounds the seq-keyed ring (frames). Default 256.
	RingSize int
	// RefuseWSS makes the WSS upgrade endpoint return 404 (proxy-stripped Upgrade
	// simulation) so the client falls back to the degraded lane (§ 14). Toggle at
	// runtime with SetRefuseWSS to exercise upgrade-back.
	RefuseWSS bool
	// RefuseWSSStatus replaces the 404 that refusal answers with. Zero keeps
	// 404; see SetRefuseWSSStatus for the one distinction it exists for.
	RefuseWSSStatus int
	// DropHostPOSTOnce returns 503 to the FIRST host POST that is newly applied,
	// simulating a lost 200 so the client retries the same batchId (§ 14
	// idempotency). The batch is still applied; the retry is a de-duplicated
	// no-op returning the same ack.
	DropHostPOSTOnce bool
	// Logger is optional (nil → discard).
	Logger *slog.Logger
}

// StubRelay is a deliberately-dumb, mechanism-only relay for
// exercising the attach client end to end. It is TEST INFRASTRUCTURE: it carries
// the wire mechanism (epoch CAS, ring/resume, degraded batch/ack, snapshot
// round-trip) but NONE of the platform's relay policy (arbitration, quotas,
// multi-tenant, backpressure). See doc.go.
type StubRelay struct {
	cfg    Config
	log    *slog.Logger
	room   *room
	rooms  map[string]*room // every served room by id, including the default; immutable after New
	server *http.Server
	ln     net.Listener

	refuseWSS       atomic.Bool
	refuseWSSStatus atomic.Int64
	droppedPOST     atomic.Bool

	// restartMu guards the planned-restart drain: the signal live host legs
	// select on, and the redial floor the refusals and the announcement share.
	restartMu    sync.Mutex
	restart      chan struct{}
	restartAfter time.Duration
	// refusedDials counts the dials the drain window turned away. It is the
	// observable that separates a client honouring the announced floor from one
	// hammering the drain on its own backoff.
	refusedDials atomic.Int64

	mu      sync.Mutex
	started bool

	// dialHeaders records a clone of every WSS handshake request's headers
	// in arrival order, so tests can assert the client carried the same
	// correlation context on the initial attach and every reconnect dial.
	dialMu      sync.Mutex
	dialHeaders []http.Header

	// sseHeaders records a clone of every degraded-lane SSE-down request's
	// headers in arrival order, pinning the same correlation context on
	// the fallback carrier used when the WSS upgrade is unavailable.
	sseMu      sync.Mutex
	sseHeaders []http.Header

	// batchHeaders records a clone of every degraded-lane POST-up request's
	// headers in arrival order, pinning the same correlation context on
	// the host batch carrier.
	batchMu      sync.Mutex
	batchHeaders []http.Header
}

// New builds a StubRelay. Call Start to bind and serve.
func New(cfg Config) *StubRelay {
	if cfg.RoomID == "" {
		cfg.RoomID = "room-1"
	}
	if cfg.RingSize <= 0 {
		cfg.RingSize = 256
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &StubRelay{cfg: cfg, log: log, room: newRoom(cfg.RingSize), restart: make(chan struct{})}
	s.rooms = map[string]*room{cfg.RoomID: s.room}
	for _, id := range cfg.ExtraRoomIDs {
		if _, dup := s.rooms[id]; !dup {
			s.rooms[id] = newRoom(cfg.RingSize)
		}
	}
	s.refuseWSS.Store(cfg.RefuseWSS)
	s.refuseWSSStatus.Store(int64(cfg.RefuseWSSStatus))
	return s
}

// Start binds the loopback listener and serves in the background.
func (s *StubRelay) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return fmt.Errorf("attachtest: relay already started")
	}
	addr := s.cfg.Addr
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("attachtest: listen %q: %w", addr, err)
	}
	s.ln = ln

	mux := http.NewServeMux()
	for id, rm := range s.rooms {
		roomPath := "/" + attachwire.VersionPathSegment + "/rooms/" + id
		mux.HandleFunc(roomPath, func(w http.ResponseWriter, r *http.Request) { s.handleWS(rm, w, r) })
		mux.HandleFunc(roomPath+"/host/sse", func(w http.ResponseWriter, r *http.Request) { s.handleHostSSE(rm, w, r) })
		mux.HandleFunc(roomPath+"/host/output", func(w http.ResponseWriter, r *http.Request) { s.handleHostOutput(rm, w, r) })
	}

	s.server = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	s.started = true
	go func() { _ = s.server.Serve(ln) }()
	return nil
}

// Addr is the bound "host:port".
func (s *StubRelay) Addr() string {
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// BaseWSURL is the ws:// attach URL for this room (ends in /v1/rooms/<roomId>).
func (s *StubRelay) BaseWSURL() string { return s.roomURL(s.cfg.RoomID) }

func (s *StubRelay) roomURL(id string) string {
	return "ws://" + s.Addr() + "/" + attachwire.VersionPathSegment + "/rooms/" + id
}

// SetRefuseWSS toggles WSS-upgrade refusal at runtime (upgrade-back testing).
func (s *StubRelay) SetRefuseWSS(v bool) { s.refuseWSS.Store(v) }

// SetRefuseWSSStatus chooses the status the WSS-upgrade refusal answers with,
// replacing the default 404. It exists for the one distinction the
// planned-restart contract turns on: a BARE 503 — no Retry-After, so no
// announcement — is not a planned restart, and a client must keep treating it
// as an ordinary dial failure that eventually earns the §14 degraded fallback.
// Zero restores the default.
func (s *StubRelay) SetRefuseWSSStatus(code int) { s.refuseWSSStatus.Store(int64(code)) }

// Close stops the server.
func (s *StubRelay) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return s.server.Shutdown(ctx)
}

// ---- test accessors ---------------------------------------------------------

// HostBound reports whether a host leg is currently bound.
func (s *StubRelay) HostBound() bool {
	s.room.mu.Lock()
	defer s.room.mu.Unlock()
	return s.room.hostBound
}

// HostJTI returns the logical connection id of the currently bound host leg.
// Tests use it to distinguish a same-epoch recovery from the incumbent leg
// that made the relay return epoch-stale.
func (s *StubRelay) HostJTI() string {
	s.room.mu.Lock()
	defer s.room.mu.Unlock()
	return s.room.hostJti
}

// Head is the highest host seq currently in the ring.
func (s *StubRelay) Head() uint64 {
	s.room.mu.Lock()
	defer s.room.mu.Unlock()
	return s.room.head
}

// Epoch is the current room-generation epoch.
func (s *StubRelay) Epoch() int64 {
	s.room.mu.Lock()
	defer s.room.mu.Unlock()
	return s.room.epoch
}

// RingSeqs returns the host seqs currently buffered, in order — for contiguity /
// no-regression assertions.
func (s *StubRelay) RingSeqs() []uint64 {
	s.room.mu.Lock()
	defer s.room.mu.Unlock()
	out := make([]uint64, len(s.room.ring))
	for i, f := range s.room.ring {
		out[i] = f.Seq
	}
	return out
}

// HostAckSeq is the highest contiguous host seq acked on the degraded lane.
func (s *StubRelay) HostAckSeq() int64 {
	s.room.mu.Lock()
	defer s.room.mu.Unlock()
	return s.room.hostAckSeq
}

// SendToHost injects a relay→host frame directly (bypassing stamping) — used by
// the input-trust test to deliver an UNSTAMPED Input from a hostile relay.
//
// Delivery targets the leg that owns the room binding at that moment, and is a
// no-op while no leg does. Across a reconnect the owner can still be the
// predecessor even though its client has hung up: the relay unbinds a leg only
// once that leg's reader sees the closed socket, and binds the replacement
// only once the replacement's subscribe arrives. A frame injected in that
// window is written to the dead connection and never observed, and HostBound
// reports true throughout it. A test that injects after a reconnect must
// therefore wait for the replacement's bind (HostBinds), not for a bound leg.
func (s *StubRelay) SendToHost(f attachwire.Frame) { s.room.sendToHost(f) }

// HostBinds counts the successful host-leg binds since the relay started, and
// only grows. Record it before a fault that makes the client reconnect, then
// wait for it to increase: the leg bound after that is the replacement, which
// HostBound alone cannot tell apart from a predecessor that still owns the
// binding (see SendToHost).
func (s *StubRelay) HostBinds() uint64 {
	s.room.mu.Lock()
	defer s.room.mu.Unlock()
	return s.room.hostBinds
}

// SimulateRestart wipes all in-memory room state (ring, epoch/host binding,
// degraded-lane ack, pen, presence) and forcibly drops any currently-bound host
// leg, exactly as a real relay process restart would: the listener stays up at
// the SAME address/room route (a client's existing AttachURL keeps working),
// but every byte of history is gone — precisely the §13 "relay restart" ring-
// miss scenario the resume contract is designed around. The dropped leg
// observes a connection failure (its context is cancelled) and reconnects
// through RunHost's normal discipline into the now-blank room.
func (s *StubRelay) SimulateRestart() {
	if cancel := s.room.wipe(); cancel != nil {
		cancel()
	}
}

// SimulateRingLoss is the restart shape that loses the ring but not the
// room: every room's buffered frames are gone while the room itself (epoch,
// durable high-water) survives, and every bound host leg is dropped. Until a
// host leg declares the gap (subscribe gapFrom/gapTo on WSS, a gapFrom batch on
// the degraded lane), the relay cannot place the host's stream: each WSS host
// bind that declares no gap is answered with error.code = ring-miss, and each
// degraded batch that declares no gap is rejected with a 409. A declared gap is
// accepted (ring truncated, stream accepted from the gap's end) and
// acknowledged with snapshot_request(reason "resync"). It applies to every room
// this relay serves.
func (s *StubRelay) SimulateRingLoss() {
	for _, rm := range s.rooms {
		if cancel := rm.loseRing(); cancel != nil {
			cancel()
		}
	}
}

// SetIgnoreGaps makes every room refuse gap declarations: a persistently
// failing relay that keeps answering ring-miss (WSS) or 409 (degraded) no
// matter what the host declares. Clearing it lets the next declared gap heal
// the room.
func (s *StubRelay) SetIgnoreGaps(v bool) {
	for _, rm := range s.rooms {
		rm.mu.Lock()
		rm.ignoreGaps = v
		rm.mu.Unlock()
	}
}

// SetWithholdGapAck makes every room accept WSS gap declarations without
// acknowledging them (no snapshot_request follows): a relay that takes the
// recovery but never confirms it, so the host's recovery window must expire.
func (s *StubRelay) SetWithholdGapAck(v bool) {
	for _, rm := range s.rooms {
		rm.mu.Lock()
		rm.withholdGapAck = v
		rm.mu.Unlock()
	}
}

// Room returns an accessor for one room this relay serves (the default room
// or one of Config.ExtraRoomIDs), or nil for an unknown id.
func (s *StubRelay) Room(id string) *Room {
	rm, ok := s.rooms[id]
	if !ok {
		return nil
	}
	return &Room{s: s, id: id, r: rm}
}

// Room is a read/inject accessor for one room of a StubRelay.
type Room struct {
	s  *StubRelay
	id string
	r  *room
}

// URL is the ws:// attach URL for this room.
func (rh *Room) URL() string { return rh.s.roomURL(rh.id) }

// HostBound reports whether a host leg is currently bound to this room.
func (rh *Room) HostBound() bool {
	rh.r.mu.Lock()
	defer rh.r.mu.Unlock()
	return rh.r.hostBound
}

// HostBinds counts successful host-leg binds to this room; only grows.
func (rh *Room) HostBinds() uint64 {
	rh.r.mu.Lock()
	defer rh.r.mu.Unlock()
	return rh.r.hostBinds
}

// Head is the highest host seq this room holds.
func (rh *Room) Head() uint64 {
	rh.r.mu.Lock()
	defer rh.r.mu.Unlock()
	return rh.r.head
}

// RingLost reports whether the room is still waiting for a host leg to
// declare the gap left by SimulateRingLoss.
func (rh *Room) RingLost() bool {
	rh.r.mu.Lock()
	defer rh.r.mu.Unlock()
	return rh.r.lost
}

// LastSnapshotSeq is the seq of the newest seq-bearing Snapshot in the room.
func (rh *Room) LastSnapshotSeq() uint64 {
	rh.r.mu.Lock()
	defer rh.r.mu.Unlock()
	return rh.r.lastSnapshotSeq
}

// DeclaredGaps returns every host gap declaration this room accepted.
func (rh *Room) DeclaredGaps() []DeclaredGap {
	rh.r.mu.Lock()
	defer rh.r.mu.Unlock()
	return append([]DeclaredGap(nil), rh.r.gaps...)
}

// SendToHost injects a relay→host frame on this room's bound host leg (see
// StubRelay.SendToHost for the reconnect caveat).
func (rh *Room) SendToHost(f attachwire.Frame) { rh.r.sendToHost(f) }

// AnnounceRestart puts the relay into the drain a PLANNED restart runs, which
// is the opposite of SimulateRestart's "the box died" shape: the restart is
// announced, not merely suffered.
//
// While draining it does all three things the planned-restart contract
// specifies, so a client can be tested against the whole signal rather than
// against one convenient half:
//
//   - refuses every new attach dial (WSS and the degraded lane) with
//     503 Service Unavailable + Retry-After: <N>, before any upgrade;
//   - sends every bound host leg the §7 relay-restarting error control whose
//     message is the frozen "redial after <N>s" grammar;
//   - closes those legs with 1012 Service Restart, reason
//     "relay-restarting: redial after <N>s".
//
// Room state is deliberately KEPT: a planned restart of a relay that hands its
// rooms over is not a ring miss, and conflating the two hides which signal a
// client actually reacted to. Call EndRestart to finish the drain and let the
// fleet back in.
func (s *StubRelay) AnnounceRestart(redialAfter time.Duration) {
	if redialAfter < time.Second {
		redialAfter = time.Second
	}
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	if s.restartAfter != 0 {
		return
	}
	// The floor is published BEFORE the signal, so a leg that wakes on the
	// signal cannot read a zero floor and announce a number the refusals are
	// not using.
	s.restartAfter = redialAfter
	close(s.restart)
}

// EndRestart ends the drain: new dials are admitted again, exactly as the
// replacement process would admit them.
func (s *StubRelay) EndRestart() {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	if s.restartAfter == 0 {
		return
	}
	s.restartAfter = 0
	s.restart = make(chan struct{})
}

// restartSignal is the channel a live host leg selects on. It exists from
// construction and is CLOSED to announce, so a leg bound long before the
// announcement still observes it — capturing it at leg start is enough.
func (s *StubRelay) restartSignal() <-chan struct{} {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	return s.restart
}

// restartRedial reports the floor the current drain named, zero when no
// restart is announced.
func (s *StubRelay) restartRedial() time.Duration {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	return s.restartAfter
}

// refuseWhileDraining answers one dial during the drain window and reports
// whether it did. The refusal is written BEFORE the upgrade and before any
// token check, because a client that is told to come back later should not have
// to hold a valid credential to be told.
func (s *StubRelay) refuseWhileDraining(w http.ResponseWriter) bool {
	after := s.restartRedial()
	if after == 0 {
		return false
	}
	s.refusedDials.Add(1)
	w.Header().Set("Retry-After", strconv.Itoa(int(after/time.Second)))
	http.Error(w, "relay-restarting", http.StatusServiceUnavailable)
	return true
}

// RefusedDials reports how many dials the drain window has turned away since
// this relay was built.
func (s *StubRelay) RefusedDials() int { return int(s.refusedDials.Load()) }

// DialHeaders returns a copy of every WSS handshake request's headers in
// arrival order. Tests use it to pin correlation context on the initial
// attach and on reconnect dials.
func (s *StubRelay) DialHeaders() []http.Header {
	s.dialMu.Lock()
	defer s.dialMu.Unlock()
	return append([]http.Header(nil), s.dialHeaders...)
}

// SSEHeaders returns a copy of every degraded-lane SSE-down request's headers
// in arrival order. Tests use it to pin correlation context on the fallback
// carrier, the same way DialHeaders pins the WSS handshake.
func (s *StubRelay) SSEHeaders() []http.Header {
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	return append([]http.Header(nil), s.sseHeaders...)
}

// BatchHeaders returns a copy of every degraded-lane POST-up request's headers
// in arrival order. Tests use it to pin correlation context on the host batch
// carrier.
func (s *StubRelay) BatchHeaders() []http.Header {
	s.batchMu.Lock()
	defer s.batchMu.Unlock()
	return append([]http.Header(nil), s.batchHeaders...)
}

// restartAnnouncement renders both halves of the announcement from one floor,
// so the control message and the close reason can never disagree.
func restartAnnouncement(after time.Duration) (message, closeReason string) {
	message = fmt.Sprintf("redial after %ds", int(after/time.Second))
	return message, string(attachwire.CodeRelayRestarting) + ": " + message
}

// ---- WSS lane ---------------------------------------------------------------

func (s *StubRelay) handleWS(rm *room, w http.ResponseWriter, r *http.Request) {
	s.dialMu.Lock()
	s.dialHeaders = append(s.dialHeaders, r.Header.Clone())
	s.dialMu.Unlock()
	if s.refuseWhileDraining(w) {
		return
	}
	if s.refuseWSS.Load() {
		status := int(s.refuseWSSStatus.Load())
		if status == 0 {
			status = http.StatusNotFound
		}
		http.Error(w, "wss upgrade refused", status)
		return
	}
	claims, err := parseClaims(bearer(r))
	if err != nil || claims.Aud != "relay" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:       []string{attachwire.SubprotocolVersion},
		InsecureSkipVerify: true, // loopback tests
	})
	if err != nil {
		return
	}
	if conn.Subprotocol() != attachwire.SubprotocolVersion {
		_ = conn.Close(websocket.StatusPolicyViolation, "version subprotocol required")
		return
	}
	conn.SetReadLimit(64 << 20)

	ctx := r.Context()
	// First frame must be a subscribe control.
	sub, err := readSubscribe(ctx, conn)
	if err != nil {
		_ = conn.Close(websocket.StatusPolicyViolation, "expected subscribe")
		return
	}
	switch sub.AsRole {
	case attachwire.RoleHost:
		if !claims.hasEpoch {
			_ = writeFrame(ctx, conn, errorControlFrame(attachwire.CodeAuth, "host token missing epoch", false))
			_ = conn.Close(websocket.StatusPolicyViolation, "host epoch required")
			return
		}
		s.serveHostWSS(ctx, rm, conn, claims, sub)
	default:
		s.serveViewerWSS(ctx, rm, conn, claims, sub)
	}
}

func (s *StubRelay) serveHostWSS(ctx context.Context, rm *room, conn *websocket.Conn, claims claims, sub attachwire.Subscribe) {
	legCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	out := make(chan attachwire.Frame, 256)
	if rm.bindHost(claims.Epoch, claims.Jti, out, cancel) == bindStale {
		_ = writeFrame(ctx, conn, errorControlFrame(attachwire.CodeEpochStale, "a newer or equal host leg is bound", false))
		_ = conn.Close(websocket.StatusPolicyViolation, "epoch-stale")
		return
	}
	defer rm.unbindHost(out)

	// A host subscribe that declares a gap (gapFrom/gapTo) is the recovery
	// handshake after lost ring state: accept it as a § 4.1 mid-epoch gap and
	// acknowledge with snapshot_request(resync). A room still waiting for that
	// declaration answers any other host subscribe with ring-miss.
	switch {
	case sub.GapFrom != nil && sub.GapTo != nil && rm.acceptGap(uint64(*sub.GapFrom), uint64(*sub.GapTo), "wss"): //nolint:gosec // G115: host seq lives in the protocol varint domain
		if !rm.gapAckWithheld() {
			rm.sendToHost(snapshotRequestFrame(attachwire.ReasonResync))
		}
	case rm.ringLost():
		rm.sendToHost(errorControlFrame(attachwire.CodeRingMiss, "relay lost ring state; declare the gap to re-attach", false))
	}

	// Writer: relay→host frames → the connection, plus the planned-restart
	// announcement, which is the one thing this side originates.
	restart := s.restartSignal()
	go func() {
		for {
			select {
			case <-legCtx.Done():
				return
			case <-restart:
				// Announce, put it on the wire, THEN close — a close that races
				// its own announcement is the bare EOF the contract exists to
				// replace. The floor is read HERE, not when the leg started: a
				// leg bound before the announcement must carry the same number
				// as the refusals the announcement is issuing.
				message, closeReason := restartAnnouncement(s.restartRedial())
				_ = writeFrame(legCtx, conn, errorControlFrame(attachwire.CodeRelayRestarting, message, true))
				_ = conn.Close(websocket.StatusServiceRestart, closeReason)
				cancel()
				return
			case f := <-out:
				if err := writeFrame(legCtx, conn, f); err != nil {
					cancel()
					return
				}
			}
		}
	}()

	// Reader: host frames → the ring.
	for {
		typ, data, err := conn.Read(legCtx)
		if err != nil {
			return
		}
		if typ != websocket.MessageBinary {
			continue
		}
		frame, derr := attachwire.DecodeFrame(data)
		if derr != nil {
			_ = writeFrame(legCtx, conn, errorControlFrame(attachwire.CodeFraming, derr.Error(), false))
			_ = conn.Close(websocket.StatusProtocolError, "framing")
			return
		}
		s.ingestHostFrame(rm, frame)
	}
}

// ingestHostFrame routes one host-produced frame: Control (subscribe/error) is
// handled locally; everything else feeds the ring.
func (s *StubRelay) ingestHostFrame(rm *room, f attachwire.Frame) {
	if f.Type == attachwire.TypeControl {
		if j, err := attachwire.DecodeControlPayload(f.Payload); err == nil {
			if msg, err := attachwire.DecodeControl(j); err == nil {
				switch msg.(type) {
				case attachwire.Subscribe, attachwire.ControlError:
					return // host subscribe echo / error — nothing to store
				}
			}
		}
		return
	}
	rm.appendHostFrame(f)
}

func (s *StubRelay) serveViewerWSS(ctx context.Context, rm *room, conn *websocket.Conn, claims claims, sub attachwire.Subscribe) {
	legCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	connID := claims.Jti
	rm.join(member{userID: claims.UserID, connID: connID, role: string(sub.AsRole)})
	defer rm.leave(connID)
	rm.assignPenIfDriver(connID, claims.UserID, string(sub.AsRole))

	// Join controls (§ 7): room_state, pen_state, presence.
	rm.mu.Lock()
	sinceSeq := int64(rm.head) //nolint:gosec // G115: host seq lives in the protocol varint domain
	ended := rm.ended
	rm.mu.Unlock()
	state := attachwire.RoomLive
	if ended {
		state = attachwire.RoomEnded
	}
	_ = writeFrame(legCtx, conn, roomStateFrame(state, &sinceSeq))
	hu, hc, hg := rm.penSnapshot()
	_ = writeFrame(legCtx, conn, penStateFrame(hu, hc, hg))
	_ = writeFrame(legCtx, conn, presenceFrame(attachwire.PresenceJoin, s.membersList(rm)))

	// Inbound: viewer Input / controls.
	go s.viewerInbound(legCtx, rm, conn, connID, claims)

	// Outbound: resume (§ 13) then live tail.
	resumeFrom := int64(0)
	if sub.ResumeFrom != nil {
		resumeFrom = *sub.ResumeFrom
	}
	if err := s.deliverToViewer(legCtx, rm, conn, uint64(resumeFrom)); err != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "bye")
		return
	}
	_ = conn.Close(websocket.StatusNormalClosure, "bye")
}

// deliverToViewer implements § 13: ring hit → replay from seq+1; ring miss →
// snapshot + tail with the atSeq+1 contiguity rule.
func (s *StubRelay) deliverToViewer(ctx context.Context, rm *room, conn *websocket.Conn, resumeFrom uint64) error {
	cursor := resumeFrom + 1

	// § 13: resumeFrom null ≡ 0 ≡ "no applied history" → ALWAYS snapshot + tail
	// (seq 0 never addresses a buffered frame). A positive resumeFrom hits the
	// ring only when still buffered.
	rm.mu.Lock()
	hit := resumeFrom > 0 && rm.ringHasLocked(cursor)
	rm.mu.Unlock()

	if !hit {
		reason := attachwire.ReasonJoin
		if resumeFrom > 0 {
			reason = attachwire.ReasonRingMiss
		}
		snap, atSeq, err := s.requestSnapshot(ctx, rm, reason)
		if err != nil {
			return err
		}
		if err := writeFrame(ctx, conn, snap); err != nil {
			return err
		}
		cursor = atSeq + 1 // tail starts exactly at atSeq+1 (§ 13)
	}

	for {
		rm.mu.Lock()
		pending := rm.framesFromLocked(cursor)
		wait := rm.waitLocked()
		ended := rm.ended
		exitSeq := rm.exitSeq
		rm.mu.Unlock()

		for _, f := range pending {
			if err := writeFrame(ctx, conn, f); err != nil {
				return err
			}
			cursor = f.Seq + 1
		}
		if ended && cursor > exitSeq {
			return nil // delivered through Exit
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait:
		}
	}
}

// requestSnapshot sends snapshot_request to the host and returns the resulting
// Snapshot frame + its atSeq (pre-Exit seq-bearing, or the post-Exit final). It
// re-requests periodically so a host that binds late (e.g. mid-reconnect) still
// answers a waiting late joiner.
func (s *StubRelay) requestSnapshot(ctx context.Context, rm *room, reason attachwire.SnapshotReason) (attachwire.Frame, uint64, error) {
	rm.mu.Lock()
	reqHead := rm.head
	rm.mu.Unlock()

	rm.sendToHost(snapshotRequestFrame(reason))
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()

	for {
		rm.mu.Lock()
		if rm.finalSnapshot != nil {
			f := *rm.finalSnapshot
			rm.mu.Unlock()
			env, err := attachwire.DecodeSnapshotEnvelope(f.Payload)
			if err != nil {
				return attachwire.Frame{}, 0, fmt.Errorf("attachtest: decoding final snapshot: %w", err)
			}
			return f, env.AtSeq, nil
		}
		if rm.lastSnapshotSeq > reqHead {
			f, ok := rm.ringFrameLocked(rm.lastSnapshotSeq)
			rm.mu.Unlock()
			if ok {
				if env, err := attachwire.DecodeSnapshotEnvelope(f.Payload); err == nil {
					return f, env.AtSeq, nil
				}
			}
			continue
		}
		wait := rm.waitLocked()
		rm.mu.Unlock()
		select {
		case <-ctx.Done():
			return attachwire.Frame{}, 0, ctx.Err()
		case <-wait:
		case <-ticker.C:
			rm.sendToHost(snapshotRequestFrame(reason))
		}
	}
}

func (s *StubRelay) viewerInbound(ctx context.Context, rm *room, conn *websocket.Conn, connID string, claims claims) {
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageBinary {
			continue
		}
		frame, derr := attachwire.DecodeFrame(data)
		if derr != nil {
			return
		}
		switch frame.Type {
		case attachwire.TypeInput:
			in, err := attachwire.DecodeInput(frame.Payload)
			if err != nil {
				continue
			}
			if !rm.isPenHolder(connID) {
				continue // dropped: not the pen holder (§ 5 admission)
			}
			in.UserID = []byte(claims.UserID) // relay stamps the verified userId
			rm.sendToHost(attachwire.Frame{Type: attachwire.TypeInput, Payload: in.Encode()})
		case attachwire.TypeControl:
			// A viewer-driven snapshot_request is forwarded to the host; the
			// resulting seq-bearing Snapshot rides the ring back to viewers via
			// deliverToViewer. Other viewer controls (resume_from, grab/release)
			// are out of the stub's minimal scope; tests drive resume via
			// subscribe.resumeFrom.
			if j, err := attachwire.DecodeControlPayload(frame.Payload); err == nil {
				if msg, err := attachwire.DecodeControl(j); err == nil {
					if req, ok := msg.(attachwire.SnapshotRequest); ok {
						reason := req.Reason
						if reason == "" {
							reason = attachwire.ReasonResync
						}
						rm.sendToHost(snapshotRequestFrame(reason))
					}
				}
			}
		}
	}
}

func (s *StubRelay) membersList(rm *room) []attachwire.PresenceMember {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	out := make([]attachwire.PresenceMember, 0, len(rm.members))
	for _, m := range rm.members {
		out = append(out, attachwire.PresenceMember{UserID: m.userID, ConnID: m.connID, Role: m.role, Driving: m.driving})
	}
	return out
}

// ---- degraded host lane -----------------------------------------------------

func (s *StubRelay) handleHostSSE(rm *room, w http.ResponseWriter, r *http.Request) {
	s.sseMu.Lock()
	s.sseHeaders = append(s.sseHeaders, r.Header.Clone())
	s.sseMu.Unlock()
	if s.refuseWhileDraining(w) {
		return
	}
	claims, err := parseClaims(bearer(r))
	if err != nil || claims.Aud != "relay" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !claims.hasEpoch {
		http.Error(w, "host epoch required", http.StatusUnauthorized)
		return
	}
	epoch := claims.Epoch
	if q := r.URL.Query().Get("epoch"); q != "" {
		if e, perr := strconv.ParseInt(q, 10, 64); perr == nil {
			epoch = e
		}
	}

	legCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	out := make(chan attachwire.Frame, 256)
	if rm.bindHost(epoch, claims.Jti, out, cancel) == bindStale {
		http.Error(w, "epoch-stale", http.StatusConflict)
		return
	}
	defer rm.unbindHost(out)

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-legCtx.Done():
			return
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case f := <-out:
			if _, err := fmt.Fprintf(w, "event: frame\ndata: %s\n\n", attachwire.EncodeFrameBase64(f)); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *StubRelay) handleHostOutput(rm *room, w http.ResponseWriter, r *http.Request) {
	s.batchMu.Lock()
	s.batchHeaders = append(s.batchHeaders, r.Header.Clone())
	s.batchMu.Unlock()
	claims, err := parseClaims(bearer(r))
	if err != nil || claims.Aud != "relay" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	var batch attachwire.HostFrameBatch
	if err := json.Unmarshal(body, &batch); err != nil {
		http.Error(w, "bad batch", http.StatusBadRequest)
		return
	}

	rm.mu.Lock()
	if ack, seen := rm.batchSeen[batch.BatchID]; seen {
		rm.mu.Unlock()
		writeJSON(w, http.StatusOK, attachwire.HostBatchAccepted{BatchID: batch.BatchID, AckSeq: ack})
		return
	}
	// § 14 gapFrom: the host cannot rewind to our ack — accept the batch as a
	// § 4.1 mid-epoch gap, truncating the ring before it. A room that lost its
	// ring accepts nothing else until such a declaration arrives.
	gapAccepted := false
	if batch.GapFrom != nil && *batch.GapFrom == batch.FirstSeq && len(batch.Frames) > 0 &&
		(batch.FirstSeq != rm.hostAckSeq+1 || rm.lost) && rm.acceptGapLocked(
		uint64(rm.hostAckSeq+1), uint64(batch.FirstSeq-1), "degraded") { //nolint:gosec // G115: host seq lives in the protocol varint domain
		gapAccepted = true
	}
	// Contiguity (§ 14): a non-empty frame batch must start at hostAckSeq+1.
	if len(batch.Frames) > 0 && (batch.FirstSeq != rm.hostAckSeq+1 || rm.lost) {
		ack := rm.hostAckSeq
		rm.mu.Unlock()
		writeJSON(w, http.StatusConflict, attachwire.HostBatchRejected{BatchID: batch.BatchID, AckSeq: ack})
		return
	}
	for _, b64 := range batch.Frames {
		if f, derr := attachwire.DecodeFrameBase64(b64); derr == nil {
			rm.appendHostFrameLocked(f)
		}
	}
	for _, b64 := range batch.OutOfSeq {
		if f, derr := attachwire.DecodeFrameBase64(b64); derr == nil {
			s.applyOutOfSeqLocked(rm, f)
		}
	}
	if len(batch.Frames) > 0 {
		rm.hostAckSeq = batch.LastSeq
	}
	ack := rm.hostAckSeq
	rm.batchSeen[batch.BatchID] = ack
	rm.mu.Unlock()
	if gapAccepted {
		rm.sendToHost(snapshotRequestFrame(attachwire.ReasonResync))
	}

	if s.cfg.DropHostPOSTOnce && s.droppedPOST.CompareAndSwap(false, true) {
		// Simulate a lost 200: applied, but the client sees a failure and retries
		// the same batchId → the dedup branch above returns the same ack.
		http.Error(w, "simulated dropped response", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, attachwire.HostBatchAccepted{BatchID: batch.BatchID, AckSeq: ack})
}

// applyOutOfSeqLocked handles an out-of-namespace host frame from a POST batch:
// a post-Exit Snapshot feeds finalSnapshot; subscribe/error are informational.
func (s *StubRelay) applyOutOfSeqLocked(rm *room, f attachwire.Frame) {
	if f.Type == attachwire.TypeSnapshot {
		rm.appendHostFrameLocked(f) // seq==0 → stored as finalSnapshot
		return
	}
	// Control (subscribe echo / error) — nothing to store in the stub.
}

// ---- helpers ----------------------------------------------------------------

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	if t := r.URL.Query().Get("access_token"); t != "" {
		return t
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeFrame(ctx context.Context, conn *websocket.Conn, f attachwire.Frame) error {
	return conn.Write(ctx, websocket.MessageBinary, f.Encode())
}

func readSubscribe(ctx context.Context, conn *websocket.Conn) (attachwire.Subscribe, error) {
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	typ, data, err := conn.Read(rctx)
	if err != nil {
		return attachwire.Subscribe{}, err
	}
	if typ != websocket.MessageBinary {
		return attachwire.Subscribe{}, fmt.Errorf("attachtest: subscribe must be binary")
	}
	frame, err := attachwire.DecodeFrame(data)
	if err != nil {
		return attachwire.Subscribe{}, err
	}
	if frame.Type != attachwire.TypeControl {
		return attachwire.Subscribe{}, fmt.Errorf("attachtest: first frame is not Control")
	}
	j, err := attachwire.DecodeControlPayload(frame.Payload)
	if err != nil {
		return attachwire.Subscribe{}, err
	}
	msg, err := attachwire.DecodeControl(j)
	if err != nil {
		return attachwire.Subscribe{}, err
	}
	sub, ok := msg.(attachwire.Subscribe)
	if !ok {
		return attachwire.Subscribe{}, fmt.Errorf("attachtest: first control is not subscribe")
	}
	return sub, nil
}

// ---- control-frame builders -------------------------------------------------

func mustControlFrame(m attachwire.ControlMessage) attachwire.Frame {
	f, err := attachwire.BuildControlFrame(m)
	if err != nil {
		return attachwire.NewControlFrame(nil)
	}
	return f
}

func roomStateFrame(state attachwire.RoomStateValue, sinceSeq *int64) attachwire.Frame {
	return mustControlFrame(attachwire.RoomState{State: state, SinceSeq: sinceSeq})
}

func penStateFrame(user, conn string, gen int64) attachwire.Frame {
	var up, cp *string
	if user != "" {
		up = &user
	}
	if conn != "" {
		cp = &conn
	}
	return mustControlFrame(attachwire.PenState{HolderUserID: up, HolderConnID: cp, PenGeneration: gen})
}

func presenceFrame(op attachwire.PresenceOp, members []attachwire.PresenceMember) attachwire.Frame {
	return mustControlFrame(attachwire.Presence{Op: op, Members: members})
}

func snapshotRequestFrame(reason attachwire.SnapshotReason) attachwire.Frame {
	return mustControlFrame(attachwire.SnapshotRequest{Reason: reason})
}

func errorControlFrame(code attachwire.ErrorCode, msg string, retryable bool) attachwire.Frame {
	return mustControlFrame(attachwire.ControlError{Code: code, Message: msg, Retryable: retryable})
}

// ---- unverified claims ------------------------------------------------------

type claims struct {
	SessionID string `json:"sessionId"`
	RoomID    string `json:"roomId"`
	UserID    string `json:"userId"`
	Role      string `json:"role"`
	Epoch     int64  `json:"epoch"`
	OrgID     string `json:"orgId"`
	Aud       string `json:"aud"`
	Jti       string `json:"jti"`
	hasEpoch  bool
}

// parseClaims decodes the JWT payload WITHOUT verifying the signature — the stub
// only checks aud and epoch presence (cheap conformance, not security).
func parseClaims(token string) (claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return claims{}, fmt.Errorf("attachtest: malformed JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return claims{}, err
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return claims{}, err
	}
	var c claims
	if err := json.Unmarshal(raw, &c); err != nil {
		return claims{}, err
	}
	_, c.hasEpoch = probe["epoch"]
	return c, nil
}
