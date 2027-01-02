package attachclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/attachclient/attachtest"
	"github.com/RenseiAI/donmai/attachwire"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

// This file pins the §13 ring-miss handling: a relay-state-loss stop (most
// commonly a relay restart wiping its in-memory ring, § 13 "Relay restart ...
// every viewer resume is a ring miss ... This is the designed repair path")
// must run a ring recovery — re-attach at the stream head with the missing
// range declared and a fresh Snapshot (recovery.go) — and must NEVER surface as
// a terminal RunHost return. Before the first fix, a relay-sent
// error.code=ring-miss control (any carrier) and the degraded lane's own rewind
// hitting an evicted local seq both produced a terminal *RelayStopError,
// permanently blinding the session's viewers. Before the second, the reset
// re-sent the whole local ring from fromSeq 0 with no gap declared, which a
// restarted relay could not place, so it looped on ring-miss indefinitely
// (recovery_test.go pins that).

// TestDegradedPostRewindPastLocalRingIsResetNotTerminal pins the literal
// production repro: the degraded lane's 409 rewind asks the host to resend
// from a seq the host's OWN retained local ring no longer holds (e.g. a
// long-lived session whose bounded ring has since rotated past it, or a relay
// that kept a durable ack/generation counter across a restart while its ring
// bytes were lost). Session.Subscribe(ack) then fails with a ring-miss-shaped
// error — before the fix this produced a terminal *RelayStopError
// (code=ring-miss); it must instead be a *RelayRingMissError.
func TestDegradedPostRewindPastLocalRingIsResetNotTerminal(t *testing.T) {
	t.Parallel()
	const relayAck = 2 // the relay's rewind target the host can no longer serve

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/host/sse"):
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case strings.HasSuffix(r.URL.Path, "/host/output"):
			writeJSONStatus(w, http.StatusConflict, attachwire.HostBatchRejected{BatchID: "irrelevant", AckSeq: relayAck})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sess := newFakeSession(1)
	for i := 0; i < 10; i++ {
		sess.PushOutput([]byte("f")) // head = 10
	}
	// The host's own local ring has rotated past seq 2 — it can no longer
	// serve the relay's rewind target (ack=2 → Subscribe(2)).
	sess.SetEvictBelow(3)

	tok := mkHostToken(testSessionID, 1, "host-jti", true)
	cfg := HostConfig{
		AttachURL:            strings.Replace(srv.URL, "http://", "ws://", 1) + "/" + attachwire.VersionPathSegment + "/rooms/room-1",
		TokenSource:          staticToken(tok, nil),
		Session:              sess,
		UpgradeProbeInterval: time.Hour,
	}
	if err := cfg.withDefaults(); err != nil {
		t.Fatalf("withDefaults: %v", err)
	}
	cl, err := parseHostClaims(tok)
	if err != nil {
		t.Fatalf("parseHostClaims: %v", err)
	}
	h := &host{cfg: cfg, log: cfg.Logger}

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	_, rerr := h.runDegraded(ctx, tok, cl, time.Time{})

	if !isRelayRingMiss(rerr) {
		t.Fatalf("runDegraded err = %v, want *RelayRingMissError (§13 RESET-AND-RETRY)", rerr)
	}
	if isRelayStop(rerr) {
		t.Fatalf("runDegraded err = %v classified as *RelayStopError — a ring miss must never be terminal", rerr)
	}
}

// TestRingMissOnWSSRecoversAtHeadWithDeclaredGap proves a relay-sent
// error.code=ring-miss control on the WSS lane never terminates RunHost: the
// client re-attaches at the current stream head (never re-sending history the
// relay lost), declares the lost range, and recovers.
func TestRingMissOnWSSRecoversAtHeadWithDeclaredGap(t *testing.T) {
	h := startHost(t, attachtest.Config{}, func(c *HostConfig) {
		c.RingMissRetryCeiling = 20 * time.Millisecond
	})
	h.sess.PushOutput([]byte("boot"))
	waitBound(t, h.relay)
	if !waitFor(func() bool { return h.relay.Head() >= 1 }, testlimit.Hang) {
		t.Fatalf("initial WSS frame never delivered (head=%d)", h.relay.Head())
	}

	h.relay.SendToHost(mustFrame(t, attachwire.ControlError{
		Code: attachwire.CodeRingMiss, Message: "relay restarted, ring lost", Retryable: false,
	}))

	// Must NOT terminate — §13 makes this RESET-AND-RETRY regardless of the
	// wire's retryable bit.
	select {
	case err := <-h.done:
		t.Fatalf("RunHost terminated on a WSS ring-miss control (%v); it must reset and retry", err)
	case <-time.After(250 * time.Millisecond):
	}

	// Recovers: rebinds and streams fresh output again.
	if !waitFor(func() bool {
		h.sess.PushOutput([]byte("after-reset"))
		return h.relay.Head() >= 2
	}, testlimit.Hang) {
		t.Fatalf("client did not recover after WSS ring-miss reset (head=%d)", h.relay.Head())
	}

	// The recovery re-attached at the head it held when the miss arrived
	// (seq 1, "boot") and declared 1..1 as lost.
	seqs := h.sess.SubscribeSeqs()
	if len(seqs) < 2 || seqs[0] != 0 || seqs[1] != 1 {
		t.Errorf("subscribeSeqs = %v, want [0 1 ...] (initial attach, then recovery at head 1)", seqs)
	}
	gaps := h.relay.Room("room-1").DeclaredGaps()
	if len(gaps) == 0 || gaps[0].From != 1 || gaps[0].To != 1 || gaps[0].Lane != "wss" {
		t.Errorf("declared gaps = %+v, want first {From:1 To:1 Lane:wss}", gaps)
	}
}

// TestRingMissOnDegradedSSERecoversAtHead is the degraded-lane counterpart: a
// relay-sent ring-miss control on the host SSE-down leg must run a recovery
// that re-attaches at the stream head with a fresh Snapshot, never
// terminating.
func TestRingMissOnDegradedSSERecoversAtHead(t *testing.T) {
	h := startDegradedHost(t, attachtest.Config{}, func(c *HostConfig) {
		c.RingMissRetryCeiling = 20 * time.Millisecond
	})
	h.sess.PushOutput([]byte("boot"))
	waitBound(t, h.relay)
	if !waitFor(func() bool { return h.relay.Head() >= 1 }, testlimit.Hang) {
		t.Fatalf("initial degraded frame never delivered (head=%d)", h.relay.Head())
	}

	h.relay.SendToHost(mustFrame(t, attachwire.ControlError{
		Code: attachwire.CodeRingMiss, Message: "relay restarted, ring lost", Retryable: false,
	}))

	select {
	case err := <-h.done:
		t.Fatalf("RunHost terminated on a degraded-lane ring-miss control (%v); it must reset and retry", err)
	case <-time.After(250 * time.Millisecond):
	}

	if !waitFor(func() bool {
		h.sess.PushOutput([]byte("after-reset"))
		return h.relay.Head() >= 2
	}, testlimit.Hang) {
		t.Fatalf("degraded client did not recover after ring-miss reset (head=%d)", h.relay.Head())
	}

	seqs := h.sess.SubscribeSeqs()
	if len(seqs) < 2 || seqs[0] != 0 || seqs[1] != 1 {
		t.Errorf("subscribeSeqs = %v, want [0 1 ...] (initial attach, then recovery at head 1)", seqs)
	}
	if h.relay.Room("room-1").LastSnapshotSeq() == 0 {
		t.Error("the recovery never delivered a fresh Snapshot to the relay")
	}
}

// TestRepeatedRingMissNeverTerminatesAndRecoversEachTime drives several
// ring-miss bounces in a row (the incident this targets saw four relay
// restarts in 30 minutes) and proves RunHost survives every one of them —
// recovering at the stream head with a declared gap each time, never
// returning — and still reaches a clean nil return on a normal session end
// afterward.
func TestRepeatedRingMissNeverTerminatesAndRecoversEachTime(t *testing.T) {
	h := startHost(t, attachtest.Config{}, func(c *HostConfig) {
		c.RingMissRetryCeiling = 20 * time.Millisecond
	})
	h.sess.PushOutput([]byte("boot"))
	waitBound(t, h.relay)

	const bounces = 3
	prevSubs := len(h.sess.SubscribeSeqs())
	for i := 0; i < bounces; i++ {
		// Each bounce must reach a live leg. The client re-subscribes before
		// the relay binds the replacement leg, and the predecessor keeps the
		// binding until its reader sees the closed socket, so HostBound can
		// be true while the only bound leg is the dead predecessor. A bounce
		// fired then is lost, and the wait for its re-subscribe times out.
		// The bounce therefore records the bind count, and the loop below
		// waits for a later bind (the replacement) before the next bounce.
		binds := h.relay.HostBinds()
		h.relay.SendToHost(mustFrame(t, attachwire.ControlError{
			Code: attachwire.CodeRingMiss, Message: "relay restarted, ring lost", Retryable: false,
		}))
		if !waitFor(func() bool { return len(h.sess.SubscribeSeqs()) > prevSubs }, testlimit.Hang) {
			t.Fatalf("bounce %d: host never re-subscribed after ring-miss reset (subscribeSeqs=%v)", i, h.sess.SubscribeSeqs())
		}
		prevSubs = len(h.sess.SubscribeSeqs())
		if !waitFor(func() bool { return h.relay.HostBound() && h.relay.HostBinds() > binds }, testlimit.Hang) {
			t.Fatalf("bounce %d: the replacement host leg never bound (binds=%d, before the bounce=%d)", i, h.relay.HostBinds(), binds)
		}

		select {
		case err := <-h.done:
			t.Fatalf("bounce %d: RunHost terminated on ring-miss (%v); it must never be terminal", i, err)
		default:
		}
	}

	// Every recovery re-attach subscribed at the head (never fromSeq 0, which
	// would re-send history the relay lost) and declared a gap ending exactly
	// there, so the declared range and the streamed range always meet.
	seqs := h.sess.SubscribeSeqs()
	gaps := h.relay.Room("room-1").DeclaredGaps()
	if len(gaps) != bounces {
		t.Fatalf("declared gaps = %+v, want %d (one per bounce)", gaps, bounces)
	}
	for i := 1; i < len(seqs); i++ {
		if seqs[i] == 0 {
			t.Errorf("subscribeSeqs[%d] = 0, want the stream head (recovery never re-sends lost history)", i)
		}
		if i-1 < len(gaps) && gaps[i-1].To != uint64(seqs[i]) {
			t.Errorf("gap %d ends at %d, recovery subscribed at %d — they must meet", i-1, gaps[i-1].To, seqs[i])
		}
	}

	h.sess.PushExit(0)
	select {
	case err := <-h.done:
		if err != nil {
			t.Fatalf("RunHost returned %v after repeated ring-miss + Exit, want nil", err)
		}
	case <-time.After(testlimit.Hang):
		t.Fatal("RunHost did not return after Exit")
	}
}

// TestRelayRestartDuringSessionSurvivesAndReattaches is a broader end-to-end
// regression: an actual simulated relay-process restart (StubRelay.
// SimulateRestart — ring/epoch/ack all wiped, current host leg forcibly
// dropped) must never take a live session down. The host observes the drop as
// an ordinary connection failure, reconnects, and rebinds into the now-blank
// room, and the session keeps streaming afterward.
func TestRelayRestartDuringSessionSurvivesAndReattaches(t *testing.T) {
	h := startHost(t, attachtest.Config{}, func(c *HostConfig) {
		c.RingMissRetryCeiling = 20 * time.Millisecond
	})
	h.sess.PushOutput([]byte("before-restart"))
	waitBound(t, h.relay)
	if !waitFor(func() bool { return h.relay.Head() >= 1 }, testlimit.Hang) {
		t.Fatalf("initial frame never delivered (head=%d)", h.relay.Head())
	}

	h.relay.SimulateRestart()

	select {
	case err := <-h.done:
		t.Fatalf("RunHost terminated across a relay restart (%v); it must reconnect", err)
	case <-time.After(250 * time.Millisecond):
	}

	if !waitFor(func() bool { return h.relay.HostBound() }, testlimit.Hang) {
		t.Fatal("host leg never rebound after the simulated relay restart")
	}
	if !waitFor(func() bool {
		h.sess.PushOutput([]byte("after-restart"))
		return h.relay.Head() >= 1
	}, testlimit.Hang) {
		t.Fatalf("session did not resume streaming after the relay restart (head=%d)", h.relay.Head())
	}

	h.sess.PushExit(0)
	select {
	case err := <-h.done:
		if err != nil {
			t.Fatalf("RunHost returned %v after a relay restart + Exit, want nil", err)
		}
	case <-time.After(testlimit.Hang):
		t.Fatal("RunHost did not return after Exit")
	}
}
