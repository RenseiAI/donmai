package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

func idKey(id json.RawMessage) string {
	var b bytes.Buffer
	if err := json.Compact(&b, id); err != nil {
		return string(id)
	}
	return b.String()
}

func (c *Client) handleNotification(m inbound) {
	switch m.Method {
	case MethodSessionUpdate:
		var p struct {
			SessionID string          `json:"sessionId"`
			Update    json.RawMessage `json:"update"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil || !present(p.Update) {
			if err == nil {
				err = fmt.Errorf("session/update has no update")
			}
			c.reportMalformed(m.Params, err)
			return
		}
		u, err := decodeSessionUpdate(p.Update)
		if err != nil {
			var head struct {
				Kind string `json:"sessionUpdate"`
			}
			_ = json.Unmarshal(p.Update, &head)
			c.stats.malformed.Add(1)
			c.report(&UpdateDecodeError{SessionID: p.SessionID, Kind: head.Kind, Raw: p.Update, Err: err})
			return
		}
		if !u.Known() {
			c.stats.unknownUpdates.Add(1)
		}
		if u.Usage != nil && u.Usage.CostMalformed {
			c.stats.malformed.Add(1)
		}
		if c.opts.OnUpdate != nil {
			n := SessionNotification{SessionID: p.SessionID, Update: u}
			c.guard("OnUpdate", func() { c.opts.OnUpdate(n) })
		}
	case MethodCancelRequest:
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			c.reportMalformed(m.Params, err)
			return
		}
		c.mu.Lock()
		f := c.inflight[idKey(p.RequestID)]
		c.mu.Unlock()
		if f != nil {
			f.cancel()
		}
	default:
		c.stats.unknownNotifications.Add(1)
		if c.opts.OnUnknown != nil {
			c.guard("OnUnknown", func() { c.opts.OnUnknown(UnknownMessage{Method: m.Method, Params: m.Params}) })
		}
	}
}

// serveFunc runs an agent request and returns its result or error.
type serveFunc func(ctx context.Context) (any, error)

func (c *Client) handleRequest(m inbound) {
	var sessionRef struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(m.Params, &sessionRef)

	run := c.route(m)
	if run == nil {
		c.stats.unknownRequests.Add(1)
		if c.opts.OnUnknown != nil {
			c.guard("OnUnknown", func() { c.opts.OnUnknown(UnknownMessage{Method: m.Method, Params: m.Params, IsRequest: true}) })
		}
		_ = c.respond(m.ID, nil, &RPCError{Method: m.Method, Code: CodeMethodNotFound, Message: "method not found: " + m.Method})
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	f := &inflight{id: m.ID, method: m.Method, sessionID: sessionRef.SessionID, cancel: cancel}
	key := idKey(m.ID)

	c.mu.Lock()
	preCancelled := m.Method == MethodSessionRequestPermission &&
		(c.cancelled[f.sessionID] || c.hasAbandonedTurnLocked(f.sessionID))
	if !preCancelled {
		c.inflight[key] = f
	}
	// A request read while the client shuts down starts cancelled; shutdown
	// cancels the ones registered before it.
	if c.Err() != nil {
		cancel()
	}
	c.mu.Unlock()
	if preCancelled {
		cancel()
		c.answer(f, map[string]any{"outcome": Cancelled()}, nil)
		return
	}

	c.handlers.Add(1)
	go func() {
		defer c.handlers.Done()
		defer func() {
			cancel()
			c.mu.Lock()
			if c.inflight[key] == f {
				delete(c.inflight, key)
			}
			c.mu.Unlock()
		}()
		res, err := c.serve(ctx, f.method, run)
		c.answer(f, res, err)
	}()
}

// serve runs a request handler, turning a panic in the caller's code into
// a *CallbackPanicError so the request gets an internal error and the
// connection stays open.
func (c *Client) serve(ctx context.Context, method string, run serveFunc) (res any, err error) {
	defer func() {
		if v := recover(); v != nil {
			c.stats.panics.Add(1)
			perr := &CallbackPanicError{Callback: "handler for " + method, Value: v}
			c.report(perr)
			res, err = nil, perr
		}
	}()
	return run(ctx)
}

// answer sends the one response an agent request gets. An *RPCError
// without a method name gets the request's.
func (c *Client) answer(f *inflight, result any, err error) {
	err = withMethod(err, f.method)
	f.once.Do(func() { _ = c.respond(f.id, result, err) })
}

// withMethod returns err with the method name filled in when err is an
// *RPCError that has none, so its text names the request it answers.
func withMethod(err error, method string) error {
	var r *RPCError
	if errors.As(err, &r) && r.Method == "" {
		named := *r
		named.Method = method
		return &named
	}
	return err
}

func decodeParams(raw json.RawMessage, v any) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return &RPCError{Code: CodeInvalidParams, Message: err.Error()}
	}
	return nil
}

// route returns the server function for a request, or nil when the method
// is not handled (including optional methods the caller did not supply).
func (c *Client) route(m inbound) serveFunc {
	params := m.Params
	switch m.Method {
	case MethodSessionRequestPermission:
		return func(ctx context.Context) (any, error) {
			var req RequestPermissionRequest
			if err := decodeParams(params, &req); err != nil {
				return nil, err
			}
			req.Raw = params
			out, err := c.opts.RequestPermission(ctx, req)
			if ctx.Err() != nil {
				// The turn or the request was cancelled meanwhile.
				return map[string]any{"outcome": Cancelled()}, nil
			}
			if err != nil {
				return nil, err
			}
			if err := validOutcome(req, out); err != nil {
				c.report(err)
				return nil, &RPCError{Method: MethodSessionRequestPermission, Code: CodeInternalError, Message: err.Error()}
			}
			return map[string]any{"outcome": out}, nil
		}
	case MethodFSReadTextFile:
		if c.opts.ReadTextFile == nil {
			return nil
		}
		return func(ctx context.Context) (any, error) {
			var req ReadTextFileRequest
			if err := decodeParams(params, &req); err != nil {
				return nil, err
			}
			s, err := c.opts.ReadTextFile(ctx, req)
			if err != nil {
				return nil, err
			}
			return map[string]string{"content": s}, nil
		}
	case MethodFSWriteTextFile:
		if c.opts.WriteTextFile == nil {
			return nil
		}
		return func(ctx context.Context) (any, error) {
			var req WriteTextFileRequest
			if err := decodeParams(params, &req); err != nil {
				return nil, err
			}
			return nil, c.opts.WriteTextFile(ctx, req)
		}
	case MethodTerminalCreate, MethodTerminalOutput, MethodTerminalWaitForExit,
		MethodTerminalKill, MethodTerminalRelease:
		if c.opts.Terminal == nil {
			return nil
		}
		return c.routeTerminal(m.Method, params)
	}
	return nil
}

func (c *Client) routeTerminal(method string, params json.RawMessage) serveFunc {
	t := c.opts.Terminal
	return func(ctx context.Context) (any, error) {
		if method == MethodTerminalCreate {
			var req CreateTerminalRequest
			if err := decodeParams(params, &req); err != nil {
				return nil, err
			}
			id, err := t.Create(ctx, req)
			if err != nil {
				return nil, err
			}
			return map[string]string{"terminalId": id}, nil
		}
		var ref TerminalRef
		if err := decodeParams(params, &ref); err != nil {
			return nil, err
		}
		switch method {
		case MethodTerminalOutput:
			return t.Output(ctx, ref)
		case MethodTerminalWaitForExit:
			return t.WaitForExit(ctx, ref)
		case MethodTerminalKill:
			return nil, t.Kill(ctx, ref)
		default:
			return nil, t.Release(ctx, ref)
		}
	}
}

// validOutcome checks a permission answer names one of the offered
// options.
func validOutcome(req RequestPermissionRequest, out PermissionOutcome) error {
	switch out.Outcome {
	case OutcomeCancelled:
		return nil
	case OutcomeSelected:
		for _, o := range req.Options {
			if o.OptionID == out.OptionID {
				return nil
			}
		}
		return fmt.Errorf("acp: permission answer selects option %q, which the request did not offer", out.OptionID)
	default:
		return fmt.Errorf("acp: permission answer has unknown outcome %q", out.Outcome)
	}
}
