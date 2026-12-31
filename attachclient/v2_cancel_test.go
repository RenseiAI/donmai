package attachclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	attachwirev2 "github.com/RenseiAI/donmai/attachwire/v2"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/coder/websocket"
)

// Pause the first flush after Subscribe inside the real WebSocket write.
type flushConn struct {
	net.Conn
	armed                   atomic.Bool
	skip                    atomic.Int32
	after                   atomic.Bool
	entered, closed, exited chan struct{}
	release                 chan error
	once                    sync.Once
}

func (f *flushConn) Write(p []byte) (int, error) {
	if f.armed.Load() && f.skip.Add(-1) < 0 && f.armed.CompareAndSwap(true, false) {
		if f.after.Load() {
			n, err := f.Conn.Write(p)
			close(f.entered)
			defer close(f.exited)
			select {
			case <-f.release:
			case <-f.closed:
			}
			return n, err
		}
		close(f.entered)
		defer close(f.exited)
		select {
		case err := <-f.release:
			if err != nil {
				return 0, err
			}
		case <-f.closed:
			return 0, net.ErrClosed
		}
	}
	return f.Conn.Write(p)
}

func (f *flushConn) Close() error {
	f.once.Do(func() { close(f.closed) })
	return f.Conn.Close()
}

func flushCandidate(t *testing.T, op string) (context.Context, *V2HostCandidate, *flushConn, *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testlimit.Hang)
	t.Cleanup(cancel)
	peer := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{attachwirev2.SubprotocolVersion}})
		if err != nil {
			t.Error(err)
			return
		}
		peer <- ws
	}))
	t.Cleanup(server.Close)
	f := &flushConn{entered: make(chan struct{}), closed: make(chan struct{}), exited: make(chan struct{}), release: make(chan error, 1)}
	tr := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := new(net.Dialer).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		f.Conn = conn
		return f, nil
	}}
	var timeout time.Duration
	if op == "timeout" {
		timeout = 500 * time.Millisecond
	}
	c, err := DialV2HostCandidate(ctx, V2HostConfig{
		WriteTimeout:     timeout,
		AttachURL:        strings.Replace(server.URL, "http://", "ws://", 1) + "/v2/rooms/session-v2",
		HTTPClient:       &http.Client{Transport: tr},
		TokenSource:      func(context.Context) (string, error) { return v2TestToken(t, nil), nil },
		DurableHighWater: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	ws := <-peer
	t.Cleanup(func() { _ = ws.CloseNow(); _ = c.Close() })
	if _, _, err := readV2TestFrame(ctx, ws); err != nil {
		t.Fatal(err)
	}
	// Seed the protocol phase immediately preceding the operation under test.
	c.mu.Lock()
	c.snapshotRequestSeen = true
	c.candidateSent = op != "snapshot"
	c.active = op != "snapshot" && op != "activate"
	if op == "claims" {
		c.active, c.candidateSent, c.claims.ResolvedBoundary = false, false, 6
	}
	if op == "activate" {
		c.pendingSeq = 4
	}
	if op == "window" {
		c.ackSeq, c.highestSent = 5, 5
	}
	c.mu.Unlock()
	f.armed.Store(true)
	return ctx, c, f, ws
}

func flushCall(ctx context.Context, c *V2HostCandidate, op string) error {
	switch op {
	case "snapshot":
		return c.SendCandidateSnapshot(ctx, v2ResumeSnapshot(5).Encode())
	case "gap":
		return c.DeclareHostGap(ctx, 5, 6)
	case "batch":
		_, err := c.SendRawFramesDurable(ctx, [][]byte{batchOutput(5, nil), batchOutput(6, nil)})
		return err
	case "activate":
		_, err := c.ActivateRemote(ctx)
		return err
	default:
		return c.SendRawFrameDurable(ctx, batchOutput(5, nil))
	}
}

func awaitFlush[T any](ctx context.Context, t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		var zero T
		return zero
	}
}

type joinContext struct {
	context.Context
	joined chan struct{}
	once   sync.Once
}

func (j *joinContext) Done() <-chan struct{} {
	j.once.Do(func() { close(j.joined) })
	return j.Context.Done()
}

func TestV2CancelFlush(t *testing.T) {
	for _, op := range []string{"frame", "batch", "snapshot", "gap", "activate", "close"} {
		t.Run(op, func(t *testing.T) {
			ctx, c, f, ws := flushCandidate(t, op)
			short, cancel := context.WithCancel(ctx)
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- flushCall(short, c, op) }()
			awaitFlush(ctx, t, f.entered)
			second := make(chan error, 1)
			if op == "activate" {
				join := &joinContext{Context: ctx, joined: make(chan struct{})}
				go func() {
					ack, err := c.ActivateRemote(join)
					if err == nil && ack != 4 {
						err = errors.New("wrong activation cursor")
					}
					second <- err
				}()
				awaitFlush(ctx, t, join.joined)
			}
			cancel()
			if err := awaitFlush(ctx, t, result); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel = %v", err)
			}
			if err := c.Err(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-f.closed:
				t.Fatal("caller closed transport")
			default:
			}
			if op == "close" {
				_ = c.Close()
				select {
				case <-f.exited:
				default:
					t.Fatal("Close returned during flush")
				}
				c.mu.Lock()
				defer c.mu.Unlock()
				if c.writeDone != nil {
					t.Fatal("Close returned before writer finished")
				}
				return
			}
			c.mu.Lock()
			switch op {
			case "frame":
				if c.pendingSeq != 5 || c.highestSent != 4 || !bytes.Equal(c.pendingRaw, batchOutput(5, nil)) {
					t.Error("missing frame barrier")
				}
			case "batch":
				if len(c.pendingBatch) != 2 || c.highestSent != 4 {
					t.Error("missing batch barrier")
				}
			case "snapshot":
				if !c.candidateSent || c.pendingSeq != 5 {
					t.Error("missing snapshot barrier")
				}
			case "gap":
				if !c.gapPending || c.gapTo != 6 {
					t.Error("missing gap barrier")
				}
			}
			c.mu.Unlock()
			f.release <- nil
			frame, raw, err := readV2TestFrame(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			switch op {
			case "activate":
				msg, err := v2ControlFromFrame(frame)
				if err != nil || msg.ControlType() != attachwirev2.CtrlCarrierActivate {
					t.Fatalf("activation = %v, %v", msg, err)
				}
				active, _ := attachwirev2.BuildControlFrame(attachwirev2.CarrierActive{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 4})
				if err := ws.Write(ctx, websocket.MessageBinary, active.Encode()); err != nil {
					t.Fatal(err)
				}
			case "frame":
				go func() { second <- flushCall(ctx, c, op) }()
				_, retry, err := readV2TestFrame(ctx, ws)
				if err != nil || !bytes.Equal(raw, retry) {
					t.Fatalf("exact replay failed: %v", err)
				}
				ack, _ := attachwirev2.BuildControlFrame(attachwirev2.HostAck{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 5})
				if err := ws.Write(ctx, websocket.MessageBinary, ack.Encode()); err != nil {
					t.Fatal(err)
				}
			case "batch":
				if next, _, err := readV2TestFrame(ctx, ws); err != nil || next.Seq != 6 {
					t.Fatalf("batch suffix: %v", err)
				}
				return
			default:
				return
			}
			if err := awaitFlush(ctx, t, second); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestV2FlushFailure(t *testing.T) {
	for _, op := range []string{"frame", "batch", "snapshot", "gap", "activate"} {
		t.Run(op, func(t *testing.T) {
			ctx, c, f, _ := flushCandidate(t, op)
			f.release <- io.ErrClosedPipe
			if err := flushCall(ctx, c, op); err == nil {
				t.Fatal("write succeeded")
			}
			if c.Err() == nil {
				t.Fatal("write failure returned before terminal state")
			}
		})
	}
}

func TestV2CancelledBeforeFlush(t *testing.T) {
	for _, op := range []string{"frame", "batch", "snapshot", "gap", "activate"} {
		t.Run(op, func(t *testing.T) {
			ctx, c, f, _ := flushCandidate(t, op)
			c.mu.Lock()
			pending := c.pendingSeq
			c.mu.Unlock()
			short, cancel := context.WithCancel(ctx)
			cancel()
			if err := c.SendRawFrameDurable(short, nil); !errors.Is(err, context.Canceled) {
				t.Fatalf("malformed frame beat cancellation: %v", err)
			}
			if err := flushCall(short, c, op); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel = %v", err)
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if !f.armed.Load() || c.closed || c.activationStarted || c.pendingSeq != pending || len(c.pendingBatch) != 0 || c.gapPending || c.highestSent != 4 || c.candidateSent != (op != "snapshot") {
				t.Fatal("cancelled call changed leg")
			}
		})
	}
}

func TestV2CancelQueuedReplay(t *testing.T) {
	ctx, c, f, _ := flushCandidate(t, "frame")
	first, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	result := make(chan error, 1)
	go func() { result <- flushCall(first, c, "frame") }()
	awaitFlush(ctx, t, f.entered)
	// Exercise both waits: the original caller still owns the durable operation,
	// then just its connection-owned write remains.
	for range 2 {
		queued, cancel := context.WithCancel(ctx)
		join := &joinContext{Context: queued, joined: make(chan struct{})}
		replay := make(chan error, 1)
		go func() { replay <- flushCall(join, c, "frame") }()
		awaitFlush(ctx, t, join.joined)
		cancel()
		if err := awaitFlush(ctx, t, replay); !errors.Is(err, context.Canceled) {
			t.Fatalf("queued replay = %v", err)
		}
		if first.Err() == nil {
			cancelFirst()
			if err := awaitFlush(ctx, t, result); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		}
	}
	if c.Err() != nil {
		t.Fatal(c.Err())
	}
}

func TestV2ActivationBehindCancelledSnapshot(t *testing.T) {
	ctx, c, f, ws := flushCandidate(t, "snapshot")
	short, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- flushCall(short, c, "snapshot") }()
	awaitFlush(ctx, t, f.entered)
	cancel()
	if err := awaitFlush(ctx, t, result); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	join := &joinContext{Context: ctx, joined: make(chan struct{})}
	go func() { result <- flushCall(join, c, "activate") }()
	awaitFlush(ctx, t, join.joined)
	f.release <- nil
	if _, raw, err := readV2TestFrame(ctx, ws); err != nil || !bytes.Equal(raw, v2ResumeSnapshot(5).Encode()) {
		t.Fatalf("snapshot: %v", err)
	}
	frame, _, err := readV2TestFrame(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := v2ControlFromFrame(frame)
	if err != nil || msg.ControlType() != attachwirev2.CtrlCarrierActivate {
		t.Fatalf("activation = %v, %v", msg, err)
	}
	active, _ := attachwirev2.BuildControlFrame(attachwirev2.CarrierActive{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 5})
	if err := ws.Write(ctx, websocket.MessageBinary, active.Encode()); err != nil {
		t.Fatal(err)
	}
	if err := awaitFlush(ctx, t, result); err != nil {
		t.Fatal(err)
	}
}

func TestV2BatchFlushCursor(t *testing.T) {
	for _, mode := range []string{"blocked", "visible", "beyond", "cut"} {
		t.Run(mode, func(t *testing.T) {
			ctx, c, f, ws := flushCandidate(t, "window")
			f.skip.Store(1)
			f.after.Store(mode == "visible")
			short, cancel := context.WithCancel(ctx)
			defer cancel()
			raws := [][]byte{batchOutput(6, nil), batchOutput(7, nil), batchOutput(8, nil)}
			result := make(chan uint64, 1)
			go func() {
				ack, err := c.SendRawFramesDurable(short, raws)
				if err == nil {
					t.Error("unexpected batch success")
				}
				result <- ack
			}()
			awaitFlush(ctx, t, f.entered)
			visible := 1
			if mode == "visible" {
				visible++
			}
			for i := range visible {
				if _, raw, err := readV2TestFrame(ctx, ws); err != nil || !bytes.Equal(raw, raws[i]) {
					t.Fatalf("frame %d: %v", i, err)
				}
			}
			send := func(seq uint64) {
				ack, _ := attachwirev2.BuildControlFrame(attachwirev2.HostAck{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: attachwirev2.DecimalUint64(seq)})
				if err := ws.Write(ctx, websocket.MessageBinary, ack.Encode()); err != nil {
					t.Fatal(err)
				}
			}
			send(6)
			if mode == "beyond" {
				send(8)
				awaitFlush(ctx, t, c.Done())
				if !strings.Contains(c.Err().Error(), "host_ack") {
					t.Fatal(c.Err())
				}
			} else {
				send(7)
				testlimit.Wait(t, "ack received", func() bool {
					c.mu.Lock()
					defer c.mu.Unlock()
					return c.heldAck == 7 || c.ackSeq >= 7
				})
				cancel()
			}
			if ack := awaitFlush(ctx, t, result); ack != 6 {
				t.Fatalf("confirmed %d before frame 7 flushed", ack)
			}
			if mode == "beyond" {
				return
			}
			if mode == "cut" {
				c.mu.Lock()
				done := c.writeDone
				c.mu.Unlock()
				f.release <- io.ErrClosedPipe
				awaitFlush(ctx, t, done)
			} else {
				f.release <- nil
				testlimit.Wait(t, "ack applied", func() bool {
					c.mu.Lock()
					defer c.mu.Unlock()
					return c.ackSeq == 7 && c.writeDone == nil
				})
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			want := raws[2:]
			if mode == "cut" {
				want = raws[1:]
			}
			if len(c.pendingBatch) != len(want) || !bytes.Equal(c.pendingBatch[0], want[0]) {
				t.Error("incorrect replay suffix")
			}
		})
	}
}

func TestV2WriteTimeout(t *testing.T) {
	ctx, c, f, _ := flushCandidate(t, "timeout")
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := f.Conn.(*net.TCPConn).SetWriteBuffer(4096); err != nil {
		t.Fatal(err)
	}
	// Allow the write through to TCP. The peer never reads past Subscribe.
	f.release <- nil
	result := make(chan error, 2)
	go func() { result <- c.SendRawFrameDurable(ctx, batchOutput(5, make([]byte, 8<<20))) }()
	awaitFlush(ctx, t, f.entered)
	go func() { result <- flushCall(ctx, c, "frame") }()
	for range 2 {
		if err := awaitFlush(ctx, t, result); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "write timeout") {
			t.Fatalf("stalled write: %v", err)
		}
	}
	if !errors.Is(c.Err(), context.DeadlineExceeded) {
		t.Fatal(c.Err())
	}
	_, fresh, _, _ := flushCandidate(t, "frame")
	if fresh.cfg.WriteTimeout != 30*time.Second || fresh.Err() != nil {
		t.Fatal("invalid fresh leg")
	}
	cfg := fresh.cfg
	cfg.WriteTimeout = -1
	if _, err := DialV2HostCandidate(ctx, cfg); err == nil {
		t.Fatal("accepted negative timeout")
	}
}

func TestV2QueuedClaimsSnapshot(t *testing.T) {
	ctx, c, f, ws := flushCandidate(t, "claims")
	send := func(ctx context.Context) error {
		return c.SendClaimsBoundCandidateSnapshot(ctx, v2ResumeSnapshot(7).Encode())
	}
	first := make(chan error, 1)
	go func() { first <- send(ctx) }()
	awaitFlush(ctx, t, f.entered)
	short, cancel := context.WithCancel(ctx)
	defer cancel()
	join := &joinContext{Context: short, joined: make(chan struct{})}
	second := make(chan error, 1)
	go func() { second <- send(join) }()
	awaitFlush(ctx, t, join.joined)
	cancel()
	if err := awaitFlush(ctx, t, second); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	f.release <- nil
	if err := awaitFlush(ctx, t, first); err != nil {
		t.Fatal(err)
	}
	if frame, _, err := readV2TestFrame(ctx, ws); err != nil || frame.Seq != 0 {
		t.Fatalf("proof gap: %v", err)
	}
	if _, raw, err := readV2TestFrame(ctx, ws); err != nil || !bytes.Equal(raw, v2ResumeSnapshot(7).Encode()) {
		t.Fatalf("snapshot: %v", err)
	}
	// Activation must be the very next message after the proof and snapshot.
	go func() { first <- flushCall(ctx, c, "activate") }()
	frame, _, err := readV2TestFrame(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := v2ControlFromFrame(frame)
	if err != nil || msg.ControlType() != attachwirev2.CtrlCarrierActivate {
		t.Fatalf("unexpected write after snapshot: %v", err)
	}
	active, _ := attachwirev2.BuildControlFrame(attachwirev2.CarrierActive{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 7})
	if err := ws.Write(ctx, websocket.MessageBinary, active.Encode()); err != nil {
		t.Fatal(err)
	}
	if err := awaitFlush(ctx, t, first); err != nil {
		t.Fatal(err)
	}
}

func TestV2FlushBeforePeerClose(t *testing.T) {
	for _, mode := range []string{"ack", "no-ack"} {
		t.Run(mode, func(t *testing.T) {
			ctx, c, f, ws := flushCandidate(t, "frame")
			f.after.Store(true) // Keep Write in flight until the peer closes.
			result := make(chan error, 1)
			go func() { result <- flushCall(ctx, c, "frame") }()
			awaitFlush(ctx, t, f.entered)
			if _, raw, err := readV2TestFrame(ctx, ws); err != nil || !bytes.Equal(raw, batchOutput(5, nil)) {
				t.Fatalf("frame 5: %v", err)
			}
			if mode == "ack" {
				ack, _ := attachwirev2.BuildControlFrame(attachwirev2.HostAck{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 5})
				if err := ws.Write(ctx, websocket.MessageBinary, ack.Encode()); err != nil {
					t.Fatal(err)
				}
			}
			_ = ws.CloseNow()
			err := awaitFlush(ctx, t, result)
			awaitFlush(ctx, t, c.Done())
			if mode == "no-ack" && !errors.Is(err, c.Err()) {
				t.Fatalf("expected connection error, got %v", err)
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.highestSent != 5 || (mode == "ack" && (err != nil || c.ackSeq != 5 || c.pendingSeq != 0)) ||
				(mode == "no-ack" && (c.ackSeq != 4 || c.pendingSeq != 5)) {
				t.Fatalf("sent=%d ack=%d pending=%d err=%v", c.highestSent, c.ackSeq, c.pendingSeq, err)
			}
		})
	}
}

func TestV2RejectEarlyActivation(t *testing.T) {
	ctx, c, f, ws := flushCandidate(t, "snapshot")
	snapshot := make(chan error, 1)
	go func() { snapshot <- flushCall(ctx, c, "snapshot") }()
	awaitFlush(ctx, t, f.entered)
	join := &joinContext{Context: ctx, joined: make(chan struct{})}
	result := make(chan error, 1)
	go func() { result <- flushCall(join, c, "activate") }()
	awaitFlush(ctx, t, join.joined)
	active, _ := attachwirev2.BuildControlFrame(attachwirev2.CarrierActive{PTYEpoch: 3, CarrierEpoch: 9, AckSeq: 4})
	if err := ws.Write(ctx, websocket.MessageBinary, active.Encode()); err != nil {
		t.Fatal(err)
	}
	if err := awaitFlush(ctx, t, result); err == nil || !strings.Contains(err.Error(), "carrier_active") {
		t.Fatalf("activation before snapshot flush: %v", err)
	}
	if err := awaitFlush(ctx, t, snapshot); err == nil {
		t.Fatal("blocked snapshot succeeded after rejection")
	}
}

// Public callers currently enqueue controls singly. Exercise the writer's
// zero-sequence convention across two controls on the real transport.
func TestV2ControlWritesStayUnsequenced(t *testing.T) {
	ctx, c, f, _ := flushCandidate(t, "activate")
	f.skip.Store(1)
	control, _ := attachwirev2.BuildControlFrame(attachwirev2.CarrierActivate{PTYEpoch: 3, CarrierEpoch: 9})
	c.mu.Lock()
	done := c.startWriteLocked("controls", 0, control.Encode(), control.Encode())
	c.mu.Unlock()
	awaitFlush(ctx, t, f.entered)
	c.mu.Lock()
	seq := c.writingSeq
	c.mu.Unlock()
	f.release <- nil
	if err := awaitFlush(ctx, t, done); err != nil || seq != 0 {
		t.Fatalf("second control sequence=%d err=%v", seq, err)
	}
}
