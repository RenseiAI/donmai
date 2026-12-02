package acp

import (
	"encoding/json"
	"errors"
	"fmt"
)

// JSON-RPC and ACP error codes (schema ErrorCode).
const (
	CodeParseError       = -32700
	CodeInvalidRequest   = -32600
	CodeMethodNotFound   = -32601
	CodeInvalidParams    = -32602
	CodeInternalError    = -32603
	CodeRequestCancelled = -32800
	CodeAuthRequired     = -32000
	CodeResourceNotFound = -32002
)

var (
	// ErrClosed is returned by calls made on, or pending when, the
	// connection ends. The error wraps the cause: io.EOF when the agent
	// closed its output (for example because it exited), a
	// *MessageTooLargeError, a read error, or [ErrClientClosed].
	ErrClosed = errors.New("acp: connection closed")

	// ErrClientClosed is the cause recorded when the caller closed the client.
	ErrClientClosed = errors.New("acp: closed by client")

	// ErrNotInitialized is returned by session methods called before a
	// successful Initialize.
	ErrNotInitialized = errors.New("acp: initialize has not completed")

	// ErrUnsupportedProtocolVersion is wrapped by *VersionError.
	ErrUnsupportedProtocolVersion = errors.New("acp: unsupported protocol version")

	// ErrCapabilityNotAdvertised is wrapped by *CapabilityError.
	ErrCapabilityNotAdvertised = errors.New("acp: capability not advertised by the agent")

	// ErrUnknownAuthMethod is returned by Authenticate for a method id the
	// agent did not list in initialize.
	ErrUnknownAuthMethod = errors.New("acp: auth method not advertised by the agent")

	// ErrPromptInProgress is wrapped by the error Prompt returns, without
	// sending anything, when the session already has a turn in flight.
	ErrPromptInProgress = errors.New("acp: a prompt turn is already in flight on this session")

	// ErrAbandonedTurnPending is wrapped by the error Prompt returns when
	// its context ends while it waits for the agent to answer a turn an
	// earlier Prompt on the same session abandoned.
	ErrAbandonedTurnPending = errors.New("acp: an abandoned turn on this session has not been answered yet")

	// ErrTerminalAuthMethod is returned by Authenticate for a method the
	// agent advertised with type "terminal", which the specification says
	// is never passed to authenticate. Nothing is sent.
	ErrTerminalAuthMethod = errors.New("acp: terminal auth methods are not passed to authenticate")
)

// RPCError is a JSON-RPC error: an answer from the agent, or one a handler
// returns to choose the code of its answer. Message and Data are the
// agent's own text, which during sign-in can include a URL or a code; do
// not log them at default levels.
type RPCError struct {
	Method  string
	Code    int
	Message string
	Data    json.RawMessage
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("acp: %s failed (code %d): %s", e.Method, e.Code, e.Message)
}

// IsAuthRequired reports whether err is the agent's "authentication
// required" error (code -32000).
func IsAuthRequired(err error) bool {
	var r *RPCError
	return errors.As(err, &r) && r.Code == CodeAuthRequired
}

// VersionError reports an initialize answer with a protocol version this
// package does not implement. The connection is closed when it is returned.
type VersionError struct {
	Offered  int
	Answered int
}

func (e *VersionError) Error() string {
	return fmt.Sprintf("acp: agent answered protocol version %d; this client implements %d", e.Answered, e.Offered)
}

// Unwrap returns ErrUnsupportedProtocolVersion.
func (e *VersionError) Unwrap() error { return ErrUnsupportedProtocolVersion }

// CapabilityError reports a call the spec forbids because the agent did not
// advertise the capability it needs. Nothing is sent.
type CapabilityError struct {
	Method     string
	Capability string
}

func (e *CapabilityError) Error() string {
	return fmt.Sprintf("acp: %s needs agent capability %s, which was not advertised", e.Method, e.Capability)
}

// Unwrap returns ErrCapabilityNotAdvertised.
func (e *CapabilityError) Unwrap() error { return ErrCapabilityNotAdvertised }

// FrameError reports an inbound line that is not a JSON-RPC message. The
// line is skipped and the connection continues. Prefix holds at most the
// first 256 bytes of the line; it is agent output, which during sign-in
// can include a URL or a code, so do not log it at default levels.
type FrameError struct {
	Prefix []byte
	Size   int
	Err    error
}

func (e *FrameError) Error() string {
	return fmt.Sprintf("acp: malformed frame (%d bytes, starts %q): %v", e.Size, e.Prefix, e.Err)
}

func (e *FrameError) Unwrap() error { return e.Err }

// MessageTooLargeError reports an inbound message longer than
// Options.MaxMessageBytes. It ends the connection: a skipped message could
// be the answer a caller is waiting for.
type MessageTooLargeError struct {
	Limit int
}

func (e *MessageTooLargeError) Error() string {
	return fmt.Sprintf("acp: inbound message exceeds %d bytes", e.Limit)
}

// UnmatchedResponseError reports a response whose id matches no request in
// flight (for example a late answer after the caller gave up). It is
// reported, counted and otherwise ignored.
type UnmatchedResponseError struct {
	ID json.RawMessage
}

func (e *UnmatchedResponseError) Error() string {
	return fmt.Sprintf("acp: response with id %s matches no request in flight", e.ID)
}

// UpdateDecodeError reports a session/update of a kind this package types
// whose body does not match the schema (for example one field of the wrong
// type). The update is not delivered to OnUpdate; Raw keeps the whole
// update object so the caller can still inspect it. It is counted as a
// malformed frame.
type UpdateDecodeError struct {
	SessionID string
	Kind      string
	Raw       json.RawMessage
	Err       error
}

func (e *UpdateDecodeError) Error() string {
	return fmt.Sprintf("acp: session/update of kind %q does not match the schema: %v", e.Kind, e.Err)
}

func (e *UpdateDecodeError) Unwrap() error { return e.Err }

// CallbackPanicError reports a panic recovered from a caller callback. An
// agent request whose handler panicked is answered with an internal error;
// the connection stays open.
type CallbackPanicError struct {
	Callback string
	Value    any
}

func (e *CallbackPanicError) Error() string {
	return fmt.Sprintf("acp: %s panicked: %v", e.Callback, e.Value)
}
