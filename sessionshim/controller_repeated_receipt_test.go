package sessionshim

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/shimwire"
)

// receiptPeer is the shim's end of a selected-v3 heartbeat exchange. Each test
// decides when it answers, and how often.
type receiptPeer struct {
	t      *testing.T
	c      *Controller
	reader *shimwire.Reader
	writer *shimwire.Writer
}

func newReceiptPeer(t *testing.T) (*Controller, *receiptPeer) {
	t.Helper()
	clientConn, shimConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = shimConn.Close() })
	// A controller that has dropped the stream no longer reads.
	_ = shimConn.SetDeadline(time.Now().Add(20 * time.Second))
	controller := &Controller{
		w: shimwire.NewWriter(clientConn), r: shimwire.NewReader(clientConn),
		gen: 11, selected: shimwire.V3, adopted: shimwire.Adopted{ReplayFrom: 1},
		events: make(chan ControllerEvent, 1), backlog: newEventBacklog(0, 0, nil, nil, 0, 0),
		done: make(chan struct{}), closing: make(chan struct{}), snapshotCalls: make(map[uint64]*snapshotCall),
	}
	go controller.readLoop()
	return controller, &receiptPeer{t: t, c: controller, reader: shimwire.NewReader(shimConn), writer: shimwire.NewWriter(shimConn)}
}

func (p *receiptPeer) wantHeartbeat(seq uint64) {
	p.t.Helper()
	message, err := p.reader.ReadVersion(shimwire.V3)
	if err != nil || message.Type != shimwire.TypeHeartbeat {
		p.t.Fatalf("heartbeat request = %s, %v (stream ended by: %v)", message.Type, err, p.c.StreamEndCause())
	}
	if got, err := shimwire.DecodeHeartbeat(message.Body); err != nil || got.AckedSeq != seq {
		p.t.Fatalf("heartbeat request = %+v, %v, want sequence %d", got, err, seq)
	}
}

func (p *receiptPeer) answer(generation shimwire.Generation, seq uint64) {
	p.t.Helper()
	body, err := shimwire.EncodeHeartbeat(shimwire.HeartbeatMsg{Generation: generation, AckedSeq: seq, Phase: shimwire.PhaseRunning})
	if err == nil {
		err = p.writer.WriteVersion(shimwire.V3, shimwire.TypeHeartbeat, body)
	}
	if err != nil {
		p.t.Fatalf("write the receipt for sequence %d: %v (stream ended by: %v)", seq, err, p.c.StreamEndCause())
	}
}

func heartbeatAsync(c *Controller, seq uint64) <-chan error {
	done := make(chan error, 1)
	go func() { done <- c.Heartbeat(seq) }()
	return done
}

// TestSlowReceiverAnsweringARetriedHeartbeatTwiceKeepsTheConnection replays the
// drop of a live session: the receiver answers a heartbeat after more than the
// wait bound, the heartbeat was sent again meanwhile, and so it is answered
// twice.
func TestSlowReceiverAnsweringARetriedHeartbeatTwiceKeepsTheConnection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		secondLate bool // the second answer arrives while the next heartbeat waits
	}{{name: "nothing waits"}, {name: "the next heartbeat waits", secondLate: true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, peer := newReceiptPeer(t)
			first := heartbeatAsync(c, 7)
			peer.wantHeartbeat(7)
			if err := <-first; !errors.Is(err, ErrHeartbeatReceiptPending) {
				t.Fatalf("unanswered heartbeat = %v, want ErrHeartbeatReceiptPending", err)
			}
			retry := heartbeatAsync(c, 7)
			peer.wantHeartbeat(7)
			time.Sleep(time.Second) // six seconds after the first request
			peer.answer(11, 7)
			if err := <-retry; err != nil {
				t.Fatalf("retried heartbeat: %v", err)
			}
			if !tc.secondLate {
				peer.answer(11, 7)
			}
			next := heartbeatAsync(c, 9)
			peer.wantHeartbeat(9)
			if tc.secondLate {
				peer.answer(11, 7)
			}
			peer.answer(11, 9)
			if err := <-next; err != nil {
				t.Fatalf("heartbeat after the repeated receipt: %v (stream ended by %v)", err, c.StreamEndCause())
			}
			if c.Closed() {
				t.Fatalf("a repeated receipt dropped the connection: %v", c.StreamEndCause())
			}
		})
	}
}

// TestReceiptForAHeartbeatThatWasNeverSentIsRefused pins the other side: only an
// answer to a heartbeat of this controller is accepted more than once.
func TestReceiptForAHeartbeatThatWasNeverSentIsRefused(t *testing.T) {
	t.Parallel()
	sent := shimwire.HeartbeatMsg{Generation: 11, AckedSeq: 7, Phase: shimwire.PhaseRunning}
	for _, waiting := range []bool{false, true} {
		for name, change := range map[string]func(*shimwire.HeartbeatMsg){
			"nothing":           func(*shimwire.HeartbeatMsg) {},
			"a later sequence":  func(m *shimwire.HeartbeatMsg) { m.AckedSeq = 8 },
			"an older sequence": func(m *shimwire.HeartbeatMsg) { m.AckedSeq = 6 },
			"the generation":    func(m *shimwire.HeartbeatMsg) { m.Generation = 10 },
			"an unknown phase":  func(m *shimwire.HeartbeatMsg) { m.Phase = "elsewhere" },
		} {
			c := &Controller{}
			c.noteSentHeartbeatLocked(sent)
			if waiting {
				c.heartbeatCall = &heartbeatCall{
					expected: shimwire.HeartbeatMsg{Generation: 11, AckedSeq: 9}, done: make(chan heartbeatResult, 1),
				}
			}
			receipt := sent
			change(&receipt)
			if err := c.acceptHeartbeatReceipt(receipt); (err == nil) != (name == "nothing") {
				t.Errorf("receipt that changes %s, with a heartbeat waiting = %v: error %v", name, waiting, err)
			}
			if name == "nothing" && waiting && c.heartbeatCall == nil {
				t.Error("a repeated receipt ended the wait of another heartbeat")
			}
		}
	}
}

// TestSentHeartbeatLedgerIsBounded pins that the memory of sent heartbeats keeps
// the newest ones and does not grow.
func TestSentHeartbeatLedgerIsBounded(t *testing.T) {
	t.Parallel()
	c := &Controller{}
	const last = 3 * controllerSentHeartbeatLimit
	for seq := uint64(1); seq <= last; seq++ {
		for range 2 {
			c.noteSentHeartbeatLocked(shimwire.HeartbeatMsg{Generation: 11, AckedSeq: seq})
		}
	}
	if len(c.sentHeartbeats) != controllerSentHeartbeatLimit {
		t.Fatalf("the ledger holds %d heartbeats, want %d", len(c.sentHeartbeats), controllerSentHeartbeatLimit)
	}
	if first := c.sentHeartbeats[0].ackedSeq; first != last-controllerSentHeartbeatLimit+1 {
		t.Errorf("the oldest kept sequence is %d, want the newest %d", first, controllerSentHeartbeatLimit)
	}
}
