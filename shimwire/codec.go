package shimwire

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// MaxMessageBytes bounds one wire message (type + body).
//
// The bound sits well above the PTY host's 32 KiB per-Output cap so an ordinary
// frame is never near it, and far below anything that would let a malformed or
// hostile length field drive an unbounded allocation. The length is validated
// BEFORE the body buffer is allocated, which is the whole reason the bound
// exists.
const MaxMessageBytes = 1 << 20 // 1 MiB

// lengthPrefixLen is the u32 big-endian length prefix.
const lengthPrefixLen = 4

// Message is one decoded wire message. Body is the type-specific body; use the
// typed Decode* helpers in payloads.go to interpret it.
type Message struct {
	Type MessageType
	Body []byte
}

// Writer serialises messages onto a stream. It is safe for concurrent use: the
// shim's output pump and its heartbeat both write to the same connection, and a
// torn message would desynchronise the length framing permanently.
type Writer struct {
	mu  chan struct{}
	w   io.Writer
	hdr [lengthPrefixLen + 1]byte
}

// NewWriter wraps w.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w, mu: make(chan struct{}, 1)} }

// Write emits one length-delimited message. A body above MaxMessageBytes is
// refused locally rather than emitted for the peer to reject, so an oversized
// message is a bug at its source.
func (x *Writer) Write(t MessageType, body []byte) error {
	if !t.AllowedIn(V1) {
		return fmt.Errorf("shimwire: write: %w: unknown message type 0x%s", ErrMalformed, hexByte(byte(t)))
	}
	return x.writeAssigned(t, body)
}

func (x *Writer) writeAssigned(t MessageType, body []byte) error {
	total := 1 + len(body)
	if total > MaxMessageBytes {
		return fmt.Errorf("shimwire: write %s: %w: %d bytes", t, ErrMessageTooLarge, total)
	}
	x.mu <- struct{}{}
	defer func() { <-x.mu }()
	_, err := x.writeAssignedLocked(t, body, total)
	return err
}

func (x *Writer) writeAssignedLocked(t MessageType, body []byte, total int) (int, error) {
	//nolint:gosec // G115: total is bounded by MaxMessageBytes (1 MiB) three lines above
	binary.BigEndian.PutUint32(x.hdr[0:lengthPrefixLen], uint32(total))
	x.hdr[lengthPrefixLen] = byte(t)
	n, err := x.w.Write(x.hdr[:])
	if err != nil {
		return n, fmt.Errorf("shimwire: write %s header: %w", t, err)
	}
	if len(body) > 0 {
		m, err := x.w.Write(body)
		n += m
		if err != nil {
			return n, fmt.Errorf("shimwire: write %s body: %w", t, err)
		}
	}
	return n, nil
}

// WriteVersionContext builds a time-sensitive message once the connection
// writer is available. A partial frame poisons the stream. A complete frame
// counts as sent even if cancellation coincides with its final byte.
func (x *Writer) WriteVersionContext(ctx context.Context, version uint32, t MessageType, build func() ([]byte, error)) error {
	conn, ok := x.w.(net.Conn)
	if !ok || !t.AllowedIn(version) {
		return fmt.Errorf("shimwire: invalid connection or type for context write: %w", ErrMalformed)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case x.mu <- struct{}{}:
	}
	defer func() { <-x.mu }()
	body, err := build()
	if err != nil {
		return err
	}
	if len(body) >= MaxMessageBytes {
		return ErrMessageTooLarge
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Interrupt only this write. Join the callback before clearing the
	// deadline so it can never affect the next caller.
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		if err := conn.SetWriteDeadline(time.Now()); err != nil {
			_ = conn.Close()
		}
		close(interrupted)
	})
	n, err := x.writeAssignedLocked(t, body, 1+len(body))
	if !stop() {
		<-interrupted
		if clearErr := conn.SetWriteDeadline(time.Time{}); clearErr != nil {
			_ = conn.Close()
		}
	}
	if n == len(x.hdr)+len(body) {
		return nil
	}
	if n > 0 {
		_ = conn.Close()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		return io.ErrShortWrite
	}
	return err
}

// WriteMessage is the Message-shaped form of Write.
func (x *Writer) WriteMessage(m Message) error { return x.Write(m.Type, m.Body) }

// WriteVersion emits only a type legal in the selected closed vocabulary.
func (x *Writer) WriteVersion(version uint32, t MessageType, body []byte) error {
	if !t.AllowedIn(version) {
		return fmt.Errorf("shimwire: write %s: %w: type is not legal in selected v%d", t, ErrMalformed, version)
	}
	return x.writeAssigned(t, body)
}

// WriteVersionBatch validates every message first, then writes the complete
// batch under one stream lock. Selected-v3 uses this to make the live
// HostFrame/SnapshotResult pair adjacent to every other shim write.
func (x *Writer) WriteVersionBatch(version uint32, messages ...Message) error {
	totals := make([]int, len(messages))
	for i, message := range messages {
		if !message.Type.AllowedIn(version) {
			return fmt.Errorf("shimwire: write %s: %w: type is not legal in selected v%d", message.Type, ErrMalformed, version)
		}
		totals[i] = 1 + len(message.Body)
		if totals[i] > MaxMessageBytes {
			return fmt.Errorf("shimwire: write %s: %w: %d bytes", message.Type, ErrMessageTooLarge, totals[i])
		}
	}
	x.mu <- struct{}{}
	defer func() { <-x.mu }()
	for i, message := range messages {
		if _, err := x.writeAssignedLocked(message.Type, message.Body, totals[i]); err != nil {
			return err
		}
	}
	return nil
}

// Reader deserialises messages from a stream. Unlike Writer it is NOT safe for
// concurrent use — a protocol stream has exactly one reader by construction.
type Reader struct {
	r   *bufio.Reader
	hdr [lengthPrefixLen]byte
}

// NewReader wraps r with its own buffering.
func NewReader(r io.Reader) *Reader {
	return &Reader{r: bufio.NewReaderSize(r, 64<<10)}
}

// Read returns the next message. A clean end of stream is reported as io.EOF
// verbatim so a caller can distinguish "the peer closed" (an ordinary
// controller-loss event) from "the peer sent garbage" (a quarantine trigger).
func (x *Reader) Read() (Message, error) {
	return x.readVersion(V1)
}

func (x *Reader) readVersion(version uint32) (Message, error) {
	if _, err := io.ReadFull(x.r, x.hdr[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return Message{}, io.EOF
		}
		return Message{}, fmt.Errorf("shimwire: read length: %w", err)
	}
	total := binary.BigEndian.Uint32(x.hdr[:])
	if total == 0 {
		return Message{}, fmt.Errorf("shimwire: read: %w: zero-length message", ErrMalformed)
	}
	if total > MaxMessageBytes {
		// Refuse BEFORE allocating: this is the anti-amplification bound.
		return Message{}, fmt.Errorf("shimwire: read: %w: declared %d bytes, max %d", ErrMessageTooLarge, total, MaxMessageBytes)
	}
	buf := make([]byte, total)
	if _, err := io.ReadFull(x.r, buf); err != nil {
		return Message{}, fmt.Errorf("shimwire: read body: %w", err)
	}
	t := MessageType(buf[0])
	if !t.AllowedIn(version) {
		return Message{}, fmt.Errorf("shimwire: read: %w: unknown message type 0x%s", ErrMalformed, hexByte(buf[0]))
	}
	return Message{Type: t, Body: buf[1:]}, nil
}

// ReadVersion reads one message and refuses a type outside the selected closed
// vocabulary. Handshake callers use Read until a version has been selected.
func (x *Reader) ReadVersion(version uint32) (Message, error) {
	return x.readVersion(version)
}

// ReadProfileVersion reads one message on a connection carrying the given
// workload profile and refuses per the profile vocabulary: under the headless
// profile every PTY-shaped type is a typed malformed classification, never a
// silent skip and never an acted-on frame. It answers the refusal itself with
// an Error{code:"malformed"} on w and reports ErrMalformed to the caller, so a
// headless connection cannot be driven into terminal behavior by a peer that
// sends it. The interactive profile refuses nothing beyond version admission.
func (x *Reader) ReadProfileVersion(w *Writer, profile Profile, version uint32) (Message, error) {
	msg, err := x.readVersion(version)
	if err != nil {
		return msg, err
	}
	if !msg.Type.RefusedIn(profile, version) {
		return msg, nil
	}
	body, encErr := encodeJSON(ErrorMsg{Code: CodeMalformed, Detail: "message type is refused on the headless profile"})
	if encErr != nil {
		return Message{}, encErr
	}
	// The answer goes on the versioned writer so a v6 headless peer is never
	// answered with a frame its own reader would refuse.
	if wErr := w.WriteVersion(version, TypeError, body); wErr != nil {
		return Message{}, fmt.Errorf("shimwire: refuse %s on the headless profile: %w", msg.Type, wErr)
	}
	return Message{}, fmt.Errorf("shimwire: refuse %s on the headless profile: %w: %w", msg.Type, ErrProfileRefused, ErrMalformed)
}
