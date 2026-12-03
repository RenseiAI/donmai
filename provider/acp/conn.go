package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
)

// DefaultMaxMessageBytes is the inbound message limit used when
// Options.MaxMessageBytes is zero.
const DefaultMaxMessageBytes = 16 << 20

// MaxAbandonedRequests bounds how many abandoned request ids (calls whose
// context ended before the answer) the client remembers so that a late
// answer is counted as late rather than reported as unmatched. When more
// are abandoned the oldest is forgotten first, and its answer, if it ever
// comes, is reported as an *UnmatchedResponseError. The set is emptied when
// the connection ends.
const MaxAbandonedRequests = 1024

const framePrefixBytes = 256

// wireError is the JSON-RPC error object.
type wireError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// inbound is any message read from the agent. The kind is decided by which
// members are present.
type inbound struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *wireError      `json:"error,omitempty"`

	// turnEnded marks a steering request settled because its turn's own
	// answer came first; it is never read off the wire.
	turnEnded bool
}

type outRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type outNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type outResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *wireError      `json:"error,omitempty"`
}

// readFrame returns the next newline-delimited frame without its line
// ending. A final frame without a newline is returned before io.EOF.
func readFrame(br *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		// Allow the limit plus a CR LF ending before refusing.
		if len(buf)+len(chunk) > limit+2 {
			return nil, &MessageTooLargeError{Limit: limit}
		}
		buf = append(buf, chunk...)
		switch {
		case err == nil:
			line := bytes.TrimRight(buf, "\r\n")
			if len(line) > limit {
				return nil, &MessageTooLargeError{Limit: limit}
			}
			return line, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && len(buf) > 0:
			line := bytes.TrimRight(buf, "\r\n")
			if len(line) > limit {
				return nil, &MessageTooLargeError{Limit: limit}
			}
			return line, nil
		default:
			return nil, err
		}
	}
}

// readLoop reads frames until the agent's output ends, then shuts the
// client down with the cause.
func (c *Client) readLoop() {
	defer close(c.readDone)
	br := bufio.NewReaderSize(c.r, 64<<10)
	for {
		line, err := readFrame(br, c.maxBytes)
		if err != nil {
			c.shutdown(err)
			return
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		c.handleFrame(line)
	}
}

func (c *Client) handleFrame(line []byte) {
	var m inbound
	if err := json.Unmarshal(line, &m); err != nil {
		c.reportMalformed(line, err)
		return
	}
	hasID := present(m.ID)
	switch {
	case m.Method != "" && hasID:
		c.handleRequest(m)
	case m.Method != "":
		c.handleNotification(m)
	case m.Result != nil || m.Error != nil:
		c.handleResponse(m)
	default:
		c.reportMalformed(line, errors.New("not a request, notification or response"))
	}
}

func (c *Client) reportMalformed(line []byte, err error) {
	c.stats.malformed.Add(1)
	prefix := line
	if len(prefix) > framePrefixBytes {
		prefix = prefix[:framePrefixBytes]
	}
	c.report(&FrameError{Prefix: append([]byte(nil), prefix...), Size: len(line), Err: err})
}

// report passes a non-fatal fault to OnProtocolError. A panic in the hook
// is recovered and counted; there is nowhere left to report it.
func (c *Client) report(err error) {
	if c.opts.OnProtocolError == nil {
		return
	}
	defer func() {
		if recover() != nil {
			c.stats.panics.Add(1)
		}
	}()
	c.opts.OnProtocolError(err)
}

// guard runs a caller callback that returns nothing, recovering a panic and
// reporting it as a *CallbackPanicError.
func (c *Client) guard(name string, fn func()) {
	defer func() {
		if v := recover(); v != nil {
			c.stats.panics.Add(1)
			c.report(&CallbackPanicError{Callback: name, Value: v})
		}
	}()
	fn()
}

func (c *Client) handleResponse(m inbound) {
	var id int64
	if err := json.Unmarshal(m.ID, &id); err == nil {
		c.mu.Lock()
		p, ok := c.pending[id]
		if ok {
			delete(c.pending, id)
		}
		_, late := c.abandoned[id]
		delete(c.abandoned, id)
		// A turn's own answer settles the steering requests still open on
		// it, in wire order, before anything read after it.
		c.settleTurnAnswerLocked(id)
		// An abandoned prompt's answer ends that turn even if its id was
		// already evicted from the late set.
		if sid, ok := c.abandonedByID[id]; ok {
			c.endTurnLocked(sid, c.turns[sid])
			late = true
		}
		c.mu.Unlock()
		if ok {
			p <- m // buffered; never blocks
			return
		}
		if late {
			c.stats.late.Add(1)
			return
		}
	}
	c.stats.unmatched.Add(1)
	c.report(&UnmatchedResponseError{ID: append(json.RawMessage(nil), m.ID...)})
}

// abandonHooks customise what call does when its context ends before the
// answer. locked runs inside the same critical section that removes the
// request from the pending set, so an answer can never arrive between "no
// longer pending" and whatever locked records. after runs once the lock is
// released; when hooks are nil, call sends $/cancel_request instead. sent,
// when set, runs once the request has been written.
type abandonHooks struct {
	locked func(id int64)
	after  func(id int64)
	sent   func(id int64)
}

// call sends a request and waits for its answer, the context, or the end
// of the connection.
func (c *Client) call(ctx context.Context, method string, params, out any, hooks *abandonHooks) error {
	if err := c.Err(); err != nil {
		return err
	}
	id := c.nextID.Add(1)
	ch := make(chan inbound, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	unregister := func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}

	if err := c.write(outRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}); err != nil {
		unregister()
		return err
	}
	if hooks != nil && hooks.sent != nil {
		hooks.sent(id)
	}

	select {
	case m := <-ch:
		return decodeAnswer(method, m, out)
	case <-ctx.Done():
		c.mu.Lock()
		_, stillPending := c.pending[id]
		delete(c.pending, id)
		if stillPending && c.Err() == nil {
			c.abandoned[id] = struct{}{}
			c.abandonOrder = append(c.abandonOrder, id)
			for len(c.abandonOrder) > MaxAbandonedRequests {
				delete(c.abandoned, c.abandonOrder[0])
				c.abandonOrder = c.abandonOrder[1:]
			}
			if hooks != nil && hooks.locked != nil {
				hooks.locked(id)
			}
		}
		c.mu.Unlock()
		if !stillPending {
			// The answer arrived in the same instant; use it.
			return decodeAnswer(method, <-ch, out)
		}
		if c.testAfterAbandon != nil {
			c.testAfterAbandon()
		}
		if hooks != nil && hooks.after != nil {
			hooks.after(id)
		} else {
			_ = c.notify(MethodCancelRequest, map[string]any{"requestId": id})
		}
		return fmt.Errorf("acp: %s: %w", method, ctx.Err())
	case <-c.done:
		select {
		case m := <-ch:
			return decodeAnswer(method, m, out)
		default:
		}
		unregister()
		return c.closeErr
	}
}

func decodeAnswer(method string, m inbound, out any) error {
	if m.Error != nil {
		return &RPCError{Method: method, Code: m.Error.Code, Message: m.Error.Message, Data: m.Error.Data}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(m.Result, out); err != nil {
		return fmt.Errorf("acp: decode %s result: %w", method, err)
	}
	return nil
}

func (c *Client) notify(method string, params any) error {
	return c.write(outNotification{JSONRPC: "2.0", Method: method, Params: params})
}

func (c *Client) respond(id json.RawMessage, result any, rerr error) error {
	resp := outResponse{JSONRPC: "2.0", ID: id}
	if rerr != nil {
		resp.Error = toWireError(rerr)
	} else {
		if result == nil {
			result = struct{}{}
		}
		b, err := json.Marshal(result)
		if err != nil {
			resp.Error = &wireError{Code: CodeInternalError, Message: "encode result: " + err.Error()}
		} else {
			resp.Result = b
		}
	}
	return c.write(resp)
}

// toWireError maps a handler error to a JSON-RPC error object.
func toWireError(err error) *wireError {
	var r *RPCError
	var p *CallbackPanicError
	switch {
	case errors.As(err, &p):
		// The panic value stays local; the agent learns only that it failed.
		return &wireError{Code: CodeInternalError, Message: "client handler failed"}
	case errors.As(err, &r):
		return &wireError{Code: r.Code, Message: r.Message, Data: r.Data}
	case errors.Is(err, context.Canceled):
		return &wireError{Code: CodeRequestCancelled, Message: "request cancelled"}
	case errors.Is(err, fs.ErrNotExist):
		return &wireError{Code: CodeResourceNotFound, Message: err.Error()}
	default:
		return &wireError{Code: CodeInternalError, Message: err.Error()}
	}
}

// write encodes v as one line. encoding/json escapes newlines inside
// strings, so a frame never contains an embedded newline.
func (c *Client) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("acp: encode message: %w", err)
	}
	b = append(b, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := c.Err(); err != nil {
		return err
	}
	if c.inputClosed.Load() {
		return fmt.Errorf("%w: %w", ErrClosed, ErrClientClosed)
	}
	if _, err := c.w.Write(b); err != nil {
		if cerr := c.Err(); cerr != nil {
			return cerr
		}
		if c.inputClosed.Load() {
			return fmt.Errorf("%w: %w", ErrClosed, ErrClientClosed)
		}
		return fmt.Errorf("acp: write: %w", err)
	}
	return nil
}
