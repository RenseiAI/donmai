package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// PermissionFunc answers a session/request_permission. It runs on its own
// goroutine. ctx ends when the turn is cancelled, the agent cancels the
// request, or the client closes; the client then answers "cancelled" on
// its own and ignores the function's late result.
type PermissionFunc func(ctx context.Context, req RequestPermissionRequest) (PermissionOutcome, error)

// ReadTextFileFunc serves fs/read_text_file. Return an error wrapping
// fs.ErrNotExist for a missing file and an *RPCError to choose the code.
type ReadTextFileFunc func(ctx context.Context, req ReadTextFileRequest) (string, error)

// WriteTextFileFunc serves fs/write_text_file.
type WriteTextFileFunc func(ctx context.Context, req WriteTextFileRequest) error

// TerminalHandler serves the terminal/* methods. Supplying one advertises
// the terminal capability.
type TerminalHandler interface {
	Create(ctx context.Context, req CreateTerminalRequest) (terminalID string, err error)
	Output(ctx context.Context, ref TerminalRef) (TerminalOutput, error)
	WaitForExit(ctx context.Context, ref TerminalRef) (TerminalExitStatus, error)
	Kill(ctx context.Context, ref TerminalRef) error
	Release(ctx context.Context, ref TerminalRef) error
}

// UnknownMessage is an agent request or notification this package does not
// handle. Requests have already been answered with "method not found".
type UnknownMessage struct {
	Method    string
	Params    json.RawMessage
	IsRequest bool
}

// Options configures a Client.
type Options struct {
	// ClientInfo is sent as initialize's clientInfo exactly as given. Name
	// and Version are required; the package has no default identity.
	ClientInfo Implementation

	// RequestPermission answers permission requests. Required.
	RequestPermission PermissionFunc

	// OnUpdate receives session/update notifications in arrival order, on
	// the goroutine that reads the connection: it must return promptly and
	// must not wait on a call to this client. Updates of kinds this package
	// does not type arrive with Known() false and Raw set.
	OnUpdate func(SessionNotification)

	// ReadTextFile, WriteTextFile and Terminal are optional. Each one
	// supplied is advertised in initialize; each one absent is not, and
	// requests for it are answered "method not found".
	ReadTextFile  ReadTextFileFunc
	WriteTextFile WriteTextFileFunc
	Terminal      TerminalHandler

	// OnUnknown receives requests and notifications this package does not
	// handle. Optional; they are counted either way.
	OnUnknown func(UnknownMessage)

	// OnProtocolError receives non-fatal protocol faults: *FrameError,
	// *UpdateDecodeError (with the dropped update's raw JSON),
	// *UnmatchedResponseError, *CallbackPanicError, and permission answers
	// the client had to refuse. Optional; they are counted either way. The
	// errors can carry agent text, which during sign-in may include a URL
	// or a code: do not log them at default levels.
	OnProtocolError func(error)

	// MaxMessageBytes bounds one inbound message. Zero means
	// DefaultMaxMessageBytes. A longer message ends the connection with a
	// *MessageTooLargeError.
	MaxMessageBytes int
}

// Stats counts tolerated protocol events.
type Stats struct {
	UnknownUpdates       int64
	UnknownNotifications int64
	UnknownRequests      int64
	MalformedFrames      int64
	UnmatchedResponses   int64
	LateResponses        int64
	// CallbackPanics counts panics recovered from caller callbacks.
	CallbackPanics int64
}

type stats struct {
	unknownUpdates, unknownNotifications, unknownRequests atomic.Int64
	malformed, unmatched, late, panics                    atomic.Int64
}

// inflight is an agent request being served.
type inflight struct {
	id        json.RawMessage
	method    string
	sessionID string
	cancel    context.CancelFunc
	once      sync.Once
}

// Client is an ACP client connection. Its methods are safe for concurrent
// use.
type Client struct {
	opts     Options
	maxBytes int
	r        io.ReadCloser
	w        io.WriteCloser

	wmu         sync.Mutex
	nextID      atomic.Int64
	inputClosed atomic.Bool

	mu            sync.Mutex
	pending       map[int64]chan inbound
	abandoned     map[int64]struct{}
	abandonOrder  []int64
	inflight      map[string]*inflight
	cancelled     map[string]bool
	activePrompts map[string]int
	// abandonedTurns holds, per session, a prompt whose caller stopped
	// waiting (its context ended) before the agent answered it.
	abandonedTurns map[string]*abandonedTurn
	abandonedByID  map[int64]string
	initialized    *InitializeResponse
	initStarted    bool

	handlers sync.WaitGroup

	closeOnce sync.Once
	closeErr  error
	done      chan struct{}
	readDone  chan struct{}

	stats stats
}

// NewClient starts a client reading agent messages from r and writing
// client messages to w. Close releases both.
func NewClient(r io.ReadCloser, w io.WriteCloser, opts Options) (*Client, error) {
	if opts.ClientInfo.Name == "" || opts.ClientInfo.Version == "" {
		return nil, errors.New("acp: Options.ClientInfo needs a name and a version")
	}
	if opts.RequestPermission == nil {
		return nil, errors.New("acp: Options.RequestPermission is required")
	}
	if opts.MaxMessageBytes < 0 {
		return nil, errors.New("acp: Options.MaxMessageBytes must not be negative")
	}
	maxBytes := opts.MaxMessageBytes
	if maxBytes == 0 {
		maxBytes = DefaultMaxMessageBytes
	}
	c := &Client{
		opts:           opts,
		maxBytes:       maxBytes,
		r:              r,
		w:              w,
		pending:        make(map[int64]chan inbound),
		abandoned:      make(map[int64]struct{}),
		inflight:       make(map[string]*inflight),
		cancelled:      make(map[string]bool),
		activePrompts:  make(map[string]int),
		abandonedTurns: make(map[string]*abandonedTurn),
		abandonedByID:  make(map[int64]string),
		done:           make(chan struct{}),
		readDone:       make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// Done is closed when the connection has ended.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err returns nil while the connection is open, then an error wrapping
// ErrClosed and the cause.
func (c *Client) Err() error {
	select {
	case <-c.done:
		return c.closeErr
	default:
		return nil
	}
}

// Stats returns the counts of tolerated protocol events so far.
func (c *Client) Stats() Stats {
	return Stats{
		UnknownUpdates:       c.stats.unknownUpdates.Load(),
		UnknownNotifications: c.stats.unknownNotifications.Load(),
		UnknownRequests:      c.stats.unknownRequests.Load(),
		MalformedFrames:      c.stats.malformed.Load(),
		UnmatchedResponses:   c.stats.unmatched.Load(),
		LateResponses:        c.stats.late.Load(),
		CallbackPanics:       c.stats.panics.Load(),
	}
}

// Close ends the connection, fails calls in flight with ErrClosed, cancels
// the contexts of handlers serving agent requests and waits for them to
// return, and for every goroutine the client started. A handler that
// ignores its context therefore delays Close. It is safe to call more than
// once.
func (c *Client) Close() error {
	c.shutdown(ErrClientClosed)
	_ = c.r.Close()
	<-c.readDone
	c.handlers.Wait()
	return nil
}

// shutdown ends the connection once with the given cause.
func (c *Client) shutdown(cause error) {
	c.closeOnce.Do(func() {
		if errors.Is(cause, io.EOF) {
			cause = fmt.Errorf("agent closed its output: %w", cause)
		}
		c.closeErr = fmt.Errorf("%w: %w", ErrClosed, cause)
		close(c.done)
		c.mu.Lock()
		// Late answers can no longer arrive; forget the abandoned ids and
		// release prompts waiting on abandoned turns.
		c.abandoned = map[int64]struct{}{}
		c.abandonOrder = nil
		for sid := range c.abandonedTurns {
			c.releaseTurnLocked(sid)
		}
		open := make([]*inflight, 0, len(c.inflight))
		for _, f := range c.inflight {
			open = append(open, f)
		}
		c.mu.Unlock()
		for _, f := range open {
			f.cancel()
		}
		_ = c.w.Close()
	})
}

// closeInput closes the agent's input so it can exit on its own, while
// messages it still sends are read. It does not take the write lock: a
// write blocked on an agent that stopped reading must not delay it, and
// closing the pipe is what unblocks that write.
func (c *Client) closeInput() {
	c.inputClosed.Store(true)
	_ = c.w.Close()
}

// Initialize negotiates the protocol version and capabilities. It offers
// ProtocolVersion and accepts only that answer; any other closes the
// connection and returns a *VersionError.
func (c *Client) Initialize(ctx context.Context) (InitializeResponse, error) {
	c.mu.Lock()
	if c.initStarted {
		c.mu.Unlock()
		return InitializeResponse{}, errors.New("acp: initialize may be called once")
	}
	c.initStarted = true
	c.mu.Unlock()

	req := InitializeRequest{
		ProtocolVersion: ProtocolVersion,
		ClientCapabilities: ClientCapabilities{
			FS: FileSystemCapabilities{
				ReadTextFile:  c.opts.ReadTextFile != nil,
				WriteTextFile: c.opts.WriteTextFile != nil,
			},
			Terminal: c.opts.Terminal != nil,
		},
		ClientInfo: c.opts.ClientInfo,
	}
	var raw json.RawMessage
	if err := c.call(ctx, MethodInitialize, req, &raw, nil); err != nil {
		return InitializeResponse{}, err
	}
	var resp InitializeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return InitializeResponse{}, fmt.Errorf("acp: decode initialize result: %w", err)
	}
	var probe struct {
		ProtocolVersion *int `json:"protocolVersion"`
	}
	_ = json.Unmarshal(raw, &probe)
	if probe.ProtocolVersion == nil {
		c.shutdown(errors.New("initialize result has no protocolVersion"))
		return InitializeResponse{}, errors.New("acp: initialize result has no protocolVersion")
	}
	resp.Raw = raw
	if resp.ProtocolVersion != ProtocolVersion {
		verr := &VersionError{Offered: ProtocolVersion, Answered: resp.ProtocolVersion}
		c.shutdown(verr)
		return resp, verr
	}
	c.mu.Lock()
	c.initialized = &resp
	c.mu.Unlock()
	return resp, nil
}

// Agent returns the initialize answer once negotiation has succeeded.
func (c *Client) Agent() (InitializeResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.initialized == nil {
		return InitializeResponse{}, false
	}
	return *c.initialized, true
}

func (c *Client) agent() (*InitializeResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.initialized == nil {
		return nil, ErrNotInitialized
	}
	return c.initialized, nil
}

// Authenticate runs the agent's authenticate method with one of the
// method ids it advertised. The client never handles credentials; what the
// method needs (an environment variable, a sign-in the agent performs) is
// between the agent and the environment the caller gave it.
func (c *Client) Authenticate(ctx context.Context, methodID string) error {
	a, err := c.agent()
	if err != nil {
		return err
	}
	var method *AuthMethod
	for i := range a.AuthMethods {
		if a.AuthMethods[i].ID == methodID {
			method = &a.AuthMethods[i]
			break
		}
	}
	if method == nil {
		return fmt.Errorf("%w: %q", ErrUnknownAuthMethod, methodID)
	}
	if method.Type == AuthMethodTypeTerminal {
		// The schema: the client runs the agent program as a separate
		// interactive process, "without passing this method to authenticate".
		return fmt.Errorf("%w: %q", ErrTerminalAuthMethod, methodID)
	}
	return c.call(ctx, MethodAuthenticate, map[string]string{"methodId": methodID}, nil, nil)
}

// checkLifecycle validates the parts of a session lifecycle request the
// spec ties to capabilities or forms, so nothing invalid is sent.
func checkLifecycle(a *InitializeResponse, method, cwd string, dirs []string, servers []MCPServer, sp *SystemPrompt) error {
	if !filepath.IsAbs(cwd) {
		return fmt.Errorf("acp: %s: cwd %q must be an absolute path", method, cwd)
	}
	if len(dirs) > 0 {
		if !a.AgentCapabilities.CanAddDirectories() {
			return &CapabilityError{Method: method, Capability: "sessionCapabilities.additionalDirectories"}
		}
		for _, d := range dirs {
			if !filepath.IsAbs(d) {
				return fmt.Errorf("acp: %s: additional directory %q must be an absolute path", method, d)
			}
		}
	}
	for _, s := range servers {
		switch s.Type {
		case MCPTransportHTTP:
			if !a.AgentCapabilities.MCPCapabilities.HTTP {
				return &CapabilityError{Method: method, Capability: "mcpCapabilities.http"}
			}
		case MCPTransportSSE:
			if !a.AgentCapabilities.MCPCapabilities.SSE {
				return &CapabilityError{Method: method, Capability: "mcpCapabilities.sse"}
			}
		}
	}
	if sp != nil {
		caps := a.AgentCapabilities.SessionCapabilities.SystemPrompt
		if caps == nil {
			return &CapabilityError{Method: method, Capability: "sessionCapabilities.systemPrompt"}
		}
		if sp.Mode == SystemPromptOverride && !caps.OverrideMode() {
			return &CapabilityError{Method: method, Capability: "sessionCapabilities.systemPrompt.mode.override"}
		}
		if len(sp.Content) == 0 {
			return fmt.Errorf("acp: %s: systemPrompt content must not be empty", method)
		}
	}
	return nil
}

// NewSession creates a session (session/new).
func (c *Client) NewSession(ctx context.Context, req NewSessionRequest) (NewSessionResponse, error) {
	a, err := c.agent()
	if err != nil {
		return NewSessionResponse{}, err
	}
	if err := checkLifecycle(a, MethodSessionNew, req.Cwd, req.AdditionalDirectories, req.MCPServers, req.SystemPrompt); err != nil {
		return NewSessionResponse{}, err
	}
	if req.MCPServers == nil {
		req.MCPServers = []MCPServer{}
	}
	var raw json.RawMessage
	if err := c.call(ctx, MethodSessionNew, req, &raw, nil); err != nil {
		return NewSessionResponse{}, err
	}
	var resp NewSessionResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return NewSessionResponse{}, fmt.Errorf("acp: decode session/new result: %w", err)
	}
	if resp.SessionID == "" {
		return NewSessionResponse{}, errors.New("acp: session/new result has no sessionId")
	}
	resp.Raw = raw
	return resp, nil
}

// LoadSession reopens a session and has the agent replay its history as
// session/update notifications before answering (session/load). It needs
// the loadSession capability.
func (c *Client) LoadSession(ctx context.Context, req LoadSessionRequest) (LoadSessionResponse, error) {
	a, err := c.agent()
	if err != nil {
		return LoadSessionResponse{}, err
	}
	if !a.AgentCapabilities.LoadSession {
		return LoadSessionResponse{}, &CapabilityError{Method: MethodSessionLoad, Capability: "loadSession"}
	}
	return c.reopen(ctx, a, MethodSessionLoad, req)
}

// ResumeSession reopens a session without replaying its history
// (session/resume). It needs sessionCapabilities.resume.
func (c *Client) ResumeSession(ctx context.Context, req LoadSessionRequest) (LoadSessionResponse, error) {
	a, err := c.agent()
	if err != nil {
		return LoadSessionResponse{}, err
	}
	if !a.AgentCapabilities.CanResume() {
		return LoadSessionResponse{}, &CapabilityError{Method: MethodSessionResume, Capability: "sessionCapabilities.resume"}
	}
	return c.reopen(ctx, a, MethodSessionResume, req)
}

func (c *Client) reopen(ctx context.Context, a *InitializeResponse, method string, req LoadSessionRequest) (LoadSessionResponse, error) {
	if req.SessionID == "" {
		return LoadSessionResponse{}, fmt.Errorf("acp: %s needs a session id", method)
	}
	if err := checkLifecycle(a, method, req.Cwd, req.AdditionalDirectories, req.MCPServers, req.SystemPrompt); err != nil {
		return LoadSessionResponse{}, err
	}
	if req.MCPServers == nil {
		req.MCPServers = []MCPServer{}
	}
	var raw json.RawMessage
	if err := c.call(ctx, method, req, &raw, nil); err != nil {
		return LoadSessionResponse{}, err
	}
	var resp LoadSessionResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return LoadSessionResponse{}, fmt.Errorf("acp: decode %s result: %w", method, err)
	}
	resp.Raw = raw
	return resp, nil
}

// ListSessions lists one page of the agent's sessions (session/list). It
// needs sessionCapabilities.list. Pass NextCursor back unchanged for the
// next page; an empty NextCursor is the end.
func (c *Client) ListSessions(ctx context.Context, req ListSessionsRequest) (ListSessionsResponse, error) {
	a, err := c.agent()
	if err != nil {
		return ListSessionsResponse{}, err
	}
	if !a.AgentCapabilities.CanList() {
		return ListSessionsResponse{}, &CapabilityError{Method: MethodSessionList, Capability: "sessionCapabilities.list"}
	}
	if req.Cwd != "" && !filepath.IsAbs(req.Cwd) {
		return ListSessionsResponse{}, fmt.Errorf("acp: session/list: cwd %q must be an absolute path", req.Cwd)
	}
	var resp ListSessionsResponse
	if err := c.call(ctx, MethodSessionList, req, &resp, nil); err != nil {
		return ListSessionsResponse{}, err
	}
	if resp.Sessions == nil {
		resp.Sessions = []SessionInfo{}
	}
	return resp, nil
}

// CloseSession ends an active session and frees it on the agent
// (session/close). It needs sessionCapabilities.close. An unknown-session
// answer (-32002) counts as closed, as the spec directs.
func (c *Client) CloseSession(ctx context.Context, sessionID string) error {
	a, err := c.agent()
	if err != nil {
		return err
	}
	if !a.AgentCapabilities.CanClose() {
		return &CapabilityError{Method: MethodSessionClose, Capability: "sessionCapabilities.close"}
	}
	err = c.call(ctx, MethodSessionClose, map[string]string{"sessionId": sessionID}, nil, nil)
	var r *RPCError
	if errors.As(err, &r) && r.Code == CodeResourceNotFound {
		err = nil
	}
	if err == nil {
		c.mu.Lock()
		c.releaseTurnLocked(sessionID)
		c.mu.Unlock()
	}
	return err
}

// SetMode switches the session's mode (session/set_mode).
func (c *Client) SetMode(ctx context.Context, sessionID, modeID string) error {
	if _, err := c.agent(); err != nil {
		return err
	}
	return c.call(ctx, MethodSessionSetMode, map[string]string{"sessionId": sessionID, "modeId": modeID}, nil, nil)
}

// SetConfigOption sets a select option to one of its values
// (session/set_config_option) and returns the full option set the agent
// answers with.
func (c *Client) SetConfigOption(ctx context.Context, sessionID, configID, valueID string) ([]SessionConfigOption, error) {
	return c.setConfig(ctx, map[string]any{"sessionId": sessionID, "configId": configID, "value": valueID})
}

// SetBoolConfigOption sets a boolean option (session/set_config_option).
func (c *Client) SetBoolConfigOption(ctx context.Context, sessionID, configID string, value bool) ([]SessionConfigOption, error) {
	return c.setConfig(ctx, map[string]any{"sessionId": sessionID, "configId": configID, "type": "boolean", "value": value})
}

func (c *Client) setConfig(ctx context.Context, params map[string]any) ([]SessionConfigOption, error) {
	if _, err := c.agent(); err != nil {
		return nil, err
	}
	var resp struct {
		ConfigOptions []SessionConfigOption `json:"configOptions"`
	}
	if err := c.call(ctx, MethodSessionSetConfigOption, params, &resp, nil); err != nil {
		return nil, err
	}
	return resp.ConfigOptions, nil
}

// Prompt sends one user turn (session/prompt) and returns the agent's stop
// reason. Updates for the turn reach Options.OnUpdate before Prompt
// returns. A second Prompt on the same session while one runs is sent as
// is; whether it steers the running turn is the agent's choice.
//
// To stop a turn gracefully call Cancel and keep waiting: the agent answers
// with stop reason "cancelled". If ctx ends first, Prompt sends
// session/cancel itself and returns ctx's error without waiting. The turn
// is then abandoned: until the agent answers it, or CloseSession closes the
// session, every permission request for the session is answered
// "cancelled" without calling Options.RequestPermission.
//
// A Prompt for a session with an abandoned turn waits, before sending
// anything, for the agent's answer to that turn. The specification lets a
// client send the next prompt "once a prompt turn completes", and requires
// the agent, after session/cancel, to send its remaining updates and then
// answer the original session/prompt with the cancelled stop reason; so the
// new turn starts only after that answer. If ctx ends while waiting,
// Prompt returns an error wrapping ErrAbandonedTurnPending and ctx's error.
func (c *Client) Prompt(ctx context.Context, req PromptRequest) (PromptResponse, error) {
	a, err := c.agent()
	if err != nil {
		return PromptResponse{}, err
	}
	if len(req.Prompt) == 0 {
		return PromptResponse{}, errors.New("acp: session/prompt needs at least one content block")
	}
	pc := a.AgentCapabilities.PromptCapabilities
	for _, b := range req.Prompt {
		switch {
		case b.Type == ContentImage && !pc.Image:
			return PromptResponse{}, &CapabilityError{Method: MethodSessionPrompt, Capability: "promptCapabilities.image"}
		case b.Type == ContentAudio && !pc.Audio:
			return PromptResponse{}, &CapabilityError{Method: MethodSessionPrompt, Capability: "promptCapabilities.audio"}
		case b.Type == ContentResource && !pc.EmbeddedContext:
			return PromptResponse{}, &CapabilityError{Method: MethodSessionPrompt, Capability: "promptCapabilities.embeddedContext"}
		}
	}

	if err := c.awaitAbandonedTurn(ctx, req.SessionID); err != nil {
		return PromptResponse{}, err
	}
	c.mu.Lock()
	c.activePrompts[req.SessionID]++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.activePrompts[req.SessionID]--
		if c.activePrompts[req.SessionID] <= 0 {
			delete(c.activePrompts, req.SessionID)
			delete(c.cancelled, req.SessionID)
		}
		c.mu.Unlock()
	}()

	var raw json.RawMessage
	err = c.call(ctx, MethodSessionPrompt, req, &raw, func(id int64) {
		c.mu.Lock()
		if old := c.abandonedTurns[req.SessionID]; old != nil {
			delete(c.abandonedByID, old.id)
		}
		c.abandonedTurns[req.SessionID] = &abandonedTurn{id: id, done: make(chan struct{})}
		c.abandonedByID[id] = req.SessionID
		c.mu.Unlock()
		_ = c.Cancel(req.SessionID)
	})
	if err != nil {
		return PromptResponse{}, err
	}
	var resp PromptResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return PromptResponse{}, fmt.Errorf("acp: decode session/prompt result: %w", err)
	}
	resp.Raw = raw
	return resp, nil
}

// Cancel asks the agent to stop the session's running turn
// (session/cancel) and, as the spec requires, answers every permission
// request still open for the session with "cancelled". Until the turn's
// Prompt returns, further permission requests for the session are answered
// "cancelled" without calling Options.RequestPermission.
func (c *Client) Cancel(sessionID string) error {
	c.mu.Lock()
	// Only a running turn is cancelled. A Cancel that arrives when no Prompt
	// is in flight (a stop pressed just as a turn ended) must not answer the
	// next turn's permission requests.
	if c.activePrompts[sessionID] > 0 {
		c.cancelled[sessionID] = true
	}
	var open []*inflight
	for _, f := range c.inflight {
		if f.method == MethodSessionRequestPermission && f.sessionID == sessionID {
			open = append(open, f)
		}
	}
	c.mu.Unlock()

	err := c.notify(MethodSessionCancel, map[string]string{"sessionId": sessionID})
	for _, f := range open {
		c.answer(f, map[string]any{"outcome": Cancelled()}, nil)
		f.cancel()
	}
	return err
}

// Call sends any request, such as an extension method (name starting with
// "_") or a method this package does not wrap, and decodes the result into
// result when it is not nil.
func (c *Client) Call(ctx context.Context, method string, params, result any) error {
	return c.call(ctx, method, params, result, nil)
}

// Notify sends any notification, such as an extension notification.
func (c *Client) Notify(method string, params any) error {
	return c.notify(method, params)
}

// abandonedTurn is a prompt the caller stopped waiting for; done closes
// when the agent answers it, the session is closed or the connection ends.
type abandonedTurn struct {
	id   int64
	done chan struct{}
}

// awaitAbandonedTurn waits until the session has no abandoned turn.
func (c *Client) awaitAbandonedTurn(ctx context.Context, sessionID string) error {
	for {
		c.mu.Lock()
		t := c.abandonedTurns[sessionID]
		c.mu.Unlock()
		if t == nil {
			return nil
		}
		select {
		case <-t.done:
		case <-ctx.Done():
			return fmt.Errorf("acp: session/prompt: %w: %w", ErrAbandonedTurnPending, ctx.Err())
		case <-c.done:
			return c.closeErr
		}
	}
}

// releaseTurnLocked ends the session's abandoned turn. c.mu must be held.
func (c *Client) releaseTurnLocked(sessionID string) {
	t := c.abandonedTurns[sessionID]
	if t == nil {
		return
	}
	delete(c.abandonedTurns, sessionID)
	delete(c.abandonedByID, t.id)
	close(t.done)
}

// hasAbandonedTurnLocked reports whether the session has an abandoned
// turn. c.mu must be held.
func (c *Client) hasAbandonedTurnLocked(sessionID string) bool {
	return c.abandonedTurns[sessionID] != nil
}
