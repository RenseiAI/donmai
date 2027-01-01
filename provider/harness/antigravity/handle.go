package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/provider/acp"
)

// SystemSubtypeLaunch is the SystemEvent subtype carrying the session's
// LaunchRecord as JSON. It follows the InitEvent.
const SystemSubtypeLaunch = "harness_launch"

// LaunchRecord is what the session was started with. It carries names and
// identities only, never a value from the environment.
type LaunchRecord struct {
	Program          string   `json:"program"`
	ProgramResolved  string   `json:"programResolved"`
	Args             []string `json:"args"`
	LoginType        string   `json:"loginType"`
	EnvSet           []string `json:"envSet"`
	EnvRemoved       []string `json:"envRemoved"`
	SkipsPermissions bool     `json:"skipsPermissions"`
	ClientName       string   `json:"clientName"`
	ClientVersion    string   `json:"clientVersion"`
	ProtocolVersion  int      `json:"protocolVersion"`
	AgentName        string   `json:"agentName,omitempty"`
	AgentVersion     string   `json:"agentVersion,omitempty"`
	AuthMethods      []string `json:"authMethods"`
	Authenticated    string   `json:"authenticatedMethod,omitempty"`
	// ModelRequested is set when the session asked for a model.
	// ModelApplied reports that the chosen model is the program's current
	// value; SystemSubtypeModelSelection carries the whole selection.
	ModelRequested string `json:"modelRequested,omitempty"`
	ModelApplied   bool   `json:"modelApplied"`
	// Rendering says how the session's tool policy, sandbox and context
	// reached the program, channel by channel (context.go).
	Rendering []ChannelReport `json:"rendering"`
}

// Handle is one session: one program process, one ACP session, one turn.
type Handle struct {
	p       *Provider
	logger  *slog.Logger
	proc    *acp.Process
	mapper  *mapper
	cwd     string
	launch  LaunchRecord
	methods []acp.AuthMethod
	stderr  *stderrTail
	model   modelRequest
	policy  toolPolicy

	sessionID atomic.Value // string

	// turnMu guards the turn's start against Stop.
	turnMu        sync.Mutex
	prompting     bool
	stopRequested bool
	// turnStarted closes when the turn starts (see Inject); resumeFrom is
	// the program session id a resumed session reopens (see Resume).
	turnStarted chan struct{}
	resumeFrom  string

	q        *eventQueue
	events   chan agent.Event
	done     chan struct{} // closed when the session has ended
	pumpDone chan struct{} // closed when the event channel has closed

	// clock holds the wait for the program to exit. A move replaces it.
	clock movebudget.Clock
	// ownerKills is set in the console once the owner of the terminal stops
	// it. The owner then has the clock, and kills and reports this process
	// group. killed is set if the program had to be killed before that.
	// closing is set once the console was asked to stop or the person ended the
	// session with Ctrl-D: its own clock then runs already, and a TERM must not
	// extend it or take its result away. Ctrl-C does not set it, because a move
	// ends the console with Ctrl-C.
	ownerKills, killed, closing atomic.Bool

	stopOnce sync.Once
	stopErr  error

	condMu    sync.Mutex
	condition *ConditionError

	// defect is set when one of the adapter's own callbacks panicked. The
	// session then ends as a failure, whatever the turn's outcome.
	defect atomic.Bool
}

// start launches the program and completes the handshake. On failure the
// process is gone before it returns.
func (p *Provider) start(ctx context.Context, spec agent.Spec, resumeFrom string) (*Handle, error) {
	if !filepath.IsAbs(spec.Cwd) {
		return nil, fmt.Errorf("%w: antigravity: the session working directory %q must be absolute", agent.ErrSpawnFailed, spec.Cwd)
	}
	login, err := loginTypeFor(spec.AuthMode)
	if err != nil {
		return nil, fmt.Errorf("%w: antigravity: %w", agent.ErrSpawnFailed, err)
	}
	if err := p.program.checkOutsideWorkspace(spec.Cwd); err != nil {
		return nil, fmt.Errorf("%w: antigravity: %w", agent.ErrSpawnFailed, err)
	}
	if err := checkContextPolicy(spec); err != nil {
		return nil, fmt.Errorf("%w: antigravity: %w", agent.ErrSpawnFailed, err)
	}
	inherited := os.Environ
	if p.inherited != nil {
		inherited = p.inherited
	}
	env, removed, err := childEnv(inherited(), spec, login)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", agent.ErrSpawnFailed, err)
	}
	logFile := sessionLogFile(spec.Cwd)
	if err := p.fsys.MkdirAll(filepath.Dir(logFile), 0o700); err != nil {
		return nil, fmt.Errorf("%w: antigravity: session state directory: %w", agent.ErrSpawnFailed, err)
	}
	args := launchArgs(logFile, spec)
	if resumeFrom != "" && p.noReopen.known(resumeFrom) {
		err := openSessionFailed(errNoReopenMethod())
		p.logger.Info("antigravity: session start refused without starting the program", "cwd", spec.Cwd, "reason", safeReason(err))
		return nil, err
	}

	h := &Handle{
		p:        p,
		logger:   p.logger.With("cwd", spec.Cwd),
		mapper:   newMapper(login == loginHost),
		cwd:      filepath.Clean(spec.Cwd),
		stderr:   &stderrTail{max: 4096},
		q:        newEventQueue(),
		events:   make(chan agent.Event),
		done:     make(chan struct{}),
		pumpDone: make(chan struct{}),

		turnStarted: make(chan struct{}),
		resumeFrom:  resumeFrom,
		launch: LaunchRecord{
			Program:          p.program.path,
			ProgramResolved:  p.program.resolved,
			Args:             args,
			LoginType:        string(login),
			EnvSet:           []string{},
			EnvRemoved:       append([]string{}, removed...),
			SkipsPermissions: skipsPermissions(spec),
			ClientName:       p.clientInfo.Name,
			ClientVersion:    p.clientInfo.Version,
			ModelRequested:   requestedModel(spec),
			Rendering:        renderingRecord(spec),
		},
		model:  modelRequest{model: requestedModel(spec), effort: spec.Effort},
		policy: newToolPolicy(spec),
	}
	h.sessionID.Store("")

	// Launch exactly the file resolved in New, by absolute path, with the
	// name it was found under as argv[0].
	cmd := exec.Command(p.program.resolved, args...) //nolint:gosec // G204: the user's installed program, resolved in New; arguments are fixed flags.
	cmd.Args[0] = p.program.path
	cmd.Dir = spec.Cwd
	cmd.Env = env
	cmd.Stderr = h.stderr
	// A process the program started can inherit its standard error and
	// outlive it. Once the program has exited, its standard error is read
	// for at most programOutputWait more, so reaping the program never
	// waits on such a process.
	cmd.WaitDelay = programOutputWait

	started := time.Now()
	proc, err := acp.Start(cmd, acp.Options{
		ClientInfo:        p.clientInfo,
		RequestPermission: h.answerPermission,
		OnUpdate:          h.onUpdate,
		ReadTextFile:      h.readTextFile,
		OnProtocolError:   h.onProtocolError,
		Subagents:         true,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: antigravity: start program: %w", agent.ErrSpawnFailed, err)
	}
	h.proc = proc
	if spec.OnProcessSpawned != nil {
		spec.OnProcessSpawned(proc.Pid())
	}

	hctx, cancel := context.WithTimeout(ctx, p.startTimeout)
	defer cancel()
	if err := h.handshake(hctx, login, spec); err != nil {
		h.shutdownProcess()
		h.logger.Info("antigravity: session start refused", "elapsed", time.Since(started).String(), "reason", safeReason(err))
		return nil, err
	}
	h.logger.Info("antigravity: session started",
		"elapsed", time.Since(started).String(),
		"protocolVersion", h.launch.ProtocolVersion,
		"agentVersion", h.launch.AgentVersion,
		"client", h.launch.ClientName,
		"skipsPermissions", h.launch.SkipsPermissions)

	go h.pump()
	go h.run(spec.Prompt) //nolint:gosec // G118: the session outlives the spawn context; Stop ends it.
	return h, nil
}

func (h *Handle) handshake(ctx context.Context, login loginType, spec agent.Spec) error {
	ir, err := h.proc.Initialize(ctx)
	if err != nil {
		return fmt.Errorf("%w: antigravity: initialize: %w", agent.ErrSpawnFailed, safeError(err))
	}
	h.methods = ir.AuthMethods
	h.launch.ProtocolVersion = ir.ProtocolVersion
	if ir.AgentInfo != nil {
		h.launch.AgentName = ir.AgentInfo.Name
		h.launch.AgentVersion = ir.AgentInfo.Version
	}
	h.launch.AuthMethods = make([]string, 0, len(ir.AuthMethods))
	for _, m := range ir.AuthMethods {
		h.launch.AuthMethods = append(h.launch.AuthMethods, m.ID)
	}
	if login == loginOwnKey {
		// The key reached the program through the session's environment;
		// the adapter only names the method that reads it. A host sign-in
		// never calls authenticate.
		if !advertises(ir.AuthMethods, ownKeyMethod) {
			return fmt.Errorf("%w: antigravity: the program does not offer the %q sign-in method this session's login type needs",
				agent.ErrSpawnFailed, ownKeyMethod)
		}
		if err := h.proc.Authenticate(ctx, ownKeyMethod); err != nil {
			return fmt.Errorf("%w: antigravity: authenticate %s: %w", agent.ErrSpawnFailed, ownKeyMethod, safeError(err))
		}
		h.launch.Authenticated = ownKeyMethod
	}
	req, err := newSessionRequest(h.cwd, spec, ir.AgentCapabilities)
	if err != nil {
		return fmt.Errorf("%w: antigravity: %w", agent.ErrSpawnFailed, recordRefusal(spec, err))
	}
	sess, err := h.openSession(ctx, req)
	if err != nil {
		if cond := classifyRPCError(err, h.methods); cond != nil {
			h.setCondition(cond)
			return fmt.Errorf("%w: %w", agent.ErrSpawnFailed, cond)
		}
		return openSessionFailed(err)
	}
	h.sessionID.Store(sess.SessionID)
	h.mapper.setRoot(sess.SessionID)
	return h.selectModel(ctx, sess.SessionID, sess.SessionState)
}

func advertises(methods []acp.AuthMethod, id string) bool {
	for _, m := range methods {
		if m.ID == id {
			return true
		}
	}
	return false
}

// run drives the one turn and ends the session with exactly one terminal
// event, whatever happens: the turn ends, fails, times out, is stopped
// before it starts, or the program is killed.
func (h *Handle) run(prompt string) {
	defer close(h.done)
	sid := h.SessionID()
	h.q.push(agent.InitEvent{SessionID: sid})
	if b, err := json.Marshal(h.launch); err == nil {
		h.q.push(agent.SystemEvent{Subtype: SystemSubtypeLaunch, Message: string(b)})
	}
	modelEvents, refused := h.modelEvents()
	for _, ev := range modelEvents {
		h.q.push(ev)
	}
	if refused != nil {
		h.shutdownProcess()
		h.end(*refused)
		return
	}

	h.turnMu.Lock()
	if h.stopRequested {
		h.turnMu.Unlock()
		h.shutdownProcess()
		h.end(agent.ResultEvent{Success: false, ErrorSubtype: "cancelled", Errors: []string{"the session was stopped before its turn started"}})
		return
	}
	h.prompting = true
	close(h.turnStarted)
	h.turnMu.Unlock()

	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), h.p.turnTimeout)
	resp, err := h.proc.Prompt(ctx, acp.PromptRequest{SessionID: sid, Prompt: []acp.ContentBlock{acp.TextBlock(prompt)}})
	timedOut := ctx.Err() != nil
	cancel()
	h.turnMu.Lock()
	h.prompting = false
	h.turnMu.Unlock()
	h.cancelUnansweredSteers(sid)

	events := h.mapper.finish()
	terminal, dropLast := h.terminal(resp, err, timedOut)
	if dropLast && len(events) > 0 {
		// The turn's only content was the provider's notice: the condition
		// replaces it, and its text stays out of the events.
		events = events[:len(events)-1]
	}
	for _, ev := range events {
		h.q.push(ev)
	}
	h.logger.Info("antigravity: turn ended", "elapsed", time.Since(started).String(),
		"stopReason", resp.StopReason, "outcome", terminalOutcome(terminal))
	h.shutdownProcess()
	h.end(terminal)
}

// end pushes the session's usage accounting record and its one terminal
// event, then closes the queue.
func (h *Handle) end(terminal agent.ResultEvent) {
	if foreign, malformed := h.mapper.dropped(); foreign > 0 || malformed > 0 {
		h.logger.Info("antigravity: updates not projected", "otherSessions", foreign, "malformedCost", malformed)
	}
	h.q.push(h.mapper.accounting(&terminal).Event())
	h.q.push(terminal)
	h.q.close()
}

// terminal builds the session's terminal event. dropLast reports that the
// last flushed event is a provider notice the condition replaces.
func (h *Handle) terminal(resp acp.PromptResponse, err error, timedOut bool) (agent.ResultEvent, bool) {
	turn := h.mapper.summary()
	if h.defect.Load() {
		return agent.ResultEvent{Success: false, ErrorSubtype: "adapter_defect", Errors: []string{"an adapter callback failed; the turn's outcome is not trusted"}}, false
	}
	// Structured signals first: the error answer, including the program's
	// authentication-required error. Message text never decides sign-in;
	// for quota and suspension it counts only when the turn's whole content
	// is one short message that is the provider's notice.
	var cond *ConditionError
	dropLast := false
	switch {
	case err != nil:
		cond = classifyRPCError(err, h.methods)
	case turn.messages == 1 && !turn.other:
		if cond = classifyNotice(turn.last); cond != nil {
			dropLast = true
		}
	}
	if cond != nil {
		h.setCondition(cond)
		res := agent.ResultEvent{Success: false, ErrorSubtype: string(cond.Kind), Errors: []string{cond.Instruction}}
		res.Upstream = agent.CanonicalUpstreamError(&agent.UpstreamError{ProviderCode: cond.Code, ResetAt: cond.ResetAt})
		return res, dropLast
	}
	h.turnMu.Lock()
	stopped := h.stopRequested
	h.turnMu.Unlock()
	if err != nil {
		switch {
		case stopped:
			return agent.ResultEvent{Success: false, ErrorSubtype: "stopped", Errors: []string{"the session was stopped"}}, false
		case timedOut:
			return agent.ResultEvent{Success: false, ErrorSubtype: "turn_timeout", Errors: []string{"the turn did not end within the turn timeout"}}, false
		case errors.Is(err, acp.ErrClosed):
			return agent.ResultEvent{Success: false, ErrorSubtype: "agent_exited", Errors: []string{"the program ended before the turn finished"}}, false
		default:
			return agent.ResultEvent{Success: false, ErrorSubtype: "session_error", Errors: []string{safeReason(err)}}, false
		}
	}
	switch resp.StopReason {
	case acp.StopEndTurn:
		return agent.ResultEvent{Success: true, Message: turn.last}, false
	case acp.StopCancelled:
		return agent.ResultEvent{Success: false, ErrorSubtype: "cancelled", Errors: []string{"the turn was cancelled"}}, false
	default:
		return agent.ResultEvent{Success: false, ErrorSubtype: "stop_" + resp.StopReason, Errors: []string{"the turn ended with stop reason " + resp.StopReason}}, false
	}
}

func terminalOutcome(r agent.ResultEvent) string {
	if r.Success {
		return "success"
	}
	return r.ErrorSubtype
}

func (h *Handle) setCondition(c *ConditionError) {
	h.condMu.Lock()
	defer h.condMu.Unlock()
	h.condition = c
}

// Condition returns the typed condition the session ended with, or nil.
func (h *Handle) Condition() *ConditionError {
	h.condMu.Lock()
	defer h.condMu.Unlock()
	return h.condition
}

// Launch returns the session's launch record.
func (h *Handle) Launch() LaunchRecord { return h.launch }

// shutdownProcess closes the program's input, waits for it to exit and then
// kills it, unless the owner of the terminal does.
func (h *Handle) shutdownProcess() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		if !h.clock.Wait(ctx, h.proc.Exited(), h.p.stopGrace) && ctx.Err() == nil && !h.ownerKills.Load() {
			h.clock.RecordKill()
			h.killed.Store(true)
			cancel()
		}
	}()
	_ = h.proc.Shutdown(ctx)
}

// onProtocolError runs on the protocol client's read goroutine. Protocol
// faults can carry the program's text, so they are counted, never logged
// with their message. A panic in one of the adapter's own callbacks is a
// defect: it is logged by callback name and fails the session.
func (h *Handle) onProtocolError(err error) {
	var panicked *acp.CallbackPanicError
	if errors.As(err, &panicked) {
		h.defect.Store(true)
		h.logger.Error("antigravity: adapter callback panicked", "callback", panicked.Callback)
		return
	}
	h.logger.Debug("antigravity: protocol fault tolerated", "type", fmt.Sprintf("%T", err))
}

// onUpdate runs on the protocol client's read goroutine; it maps and
// queues without blocking.
func (h *Handle) onUpdate(n acp.SessionNotification) {
	for _, ev := range h.mapper.update(n) {
		h.q.push(ev)
	}
}

// answerPermission answers a permission request from the session's tool
// policy (permissions.go). Nobody attends a Headless session, so a request
// the policy would ask a person about is refused.
func (h *Handle) answerPermission(_ context.Context, req acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
	if h.p.beforePermission != nil {
		h.p.beforePermission()
	}
	decision, reason := h.policy.decide(req)
	if decision == decisionAsk {
		reason = "nobody attends this session to ask"
	}
	outcome, chosen := answer(decision, req.Options)
	h.logger.Info("antigravity: permission answered", "toolCallId", req.ToolCall.ToolCallID, "decision", chosen, "policy", string(decision), "reason", reason)
	return outcome, nil
}

// readTextFile serves fs/read_text_file inside the session's working
// directory only, and only a file the session's tool policy lets it read.
// The path is checked lexically first, so a path outside the working
// directory is refused before the file system is touched; then its symbolic
// links are resolved, and the resolved file must also be inside the working
// directory and allowed. The bytes served come from the file that was
// checked (openChecked).
func (h *Handle) readTextFile(_ context.Context, req acp.ReadTextFileRequest) (string, error) {
	if !filepath.IsAbs(req.Path) {
		return "", &acp.RPCError{Code: acp.CodeInvalidParams, Message: "path must be absolute"}
	}
	rel, err := filepath.Rel(h.cwd, filepath.Clean(req.Path))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", &acp.RPCError{Code: acp.CodeInvalidParams, Message: errOutsideWorkspace.Error()}
	}
	root, resolvedRel, err := h.resolveInWorkspace(rel)
	if err != nil {
		return "", err
	}
	// The policy sees the path as asked and the file it leads to, both as
	// asked inside the session's working directory and as resolved.
	resolved := filepath.Join(h.cwd, resolvedRel)
	if decision, reason := h.policy.decideFileRead(filepath.Clean(req.Path), resolved); decision != decisionAllow {
		h.logger.Info("antigravity: file read refused", "decision", string(decision), "reason", reason)
		return "", &acp.RPCError{Code: acp.CodeInvalidParams, Message: errReadDenied.Error()}
	}
	b, err := h.openChecked(root, resolvedRel)
	if err != nil {
		return "", err
	}
	if len(b) > maxReadBytes {
		return "", &acp.RPCError{Code: acp.CodeInvalidParams, Message: "file is too large to return"}
	}
	return sliceLines(string(b), req.Line, req.Limit), nil
}

// Refusals of a file read the adapter serves.
var (
	errReadDenied     = errors.New("the session's tool policy does not allow reading this file")
	errReadUnresolved = errors.New("the path cannot be resolved")
	errReadChanged    = errors.New("the file changed while it was read")
)

// openChecked opens rel inside root once and reads that handle, after
// proving the handle is the file that was checked: no component of the
// resolved path is a link now, the path names a regular file, and that file
// is the one opened. A link or file swapped in between the check and the
// open is refused. A hard link to another file is not detected; it is the
// same as the program copying the file.
func (h *Handle) openChecked(root, rel string) ([]byte, error) {
	changed := &acp.RPCError{Code: acp.CodeInvalidParams, Message: errReadChanged.Error()}
	f, err := h.p.fsys.Open(root, rel)
	if err != nil {
		return nil, changed
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return nil, changed
	}
	path := root
	var named fs.FileInfo
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		path = filepath.Join(path, part)
		if named, err = h.p.fsys.Lstat(path); err != nil || named.Mode()&fs.ModeSymlink != 0 {
			return nil, changed
		}
	}
	if named == nil || !named.Mode().IsRegular() || !os.SameFile(opened, named) {
		return nil, changed
	}
	return io.ReadAll(io.LimitReader(f, maxReadBytes+1))
}

// resolveInWorkspace resolves every symbolic link of rel inside the session's
// working directory and returns the result relative to the resolved working
// directory, with the resolved working directory. A path that cannot be
// resolved (a dangling link, a missing file) or that resolves outside the
// working directory, or to the directory itself, is refused.
func (h *Handle) resolveInWorkspace(rel string) (root, out string, err error) {
	unresolved := &acp.RPCError{Code: acp.CodeInvalidParams, Message: errReadUnresolved.Error()}
	if root, err = h.p.fsys.EvalSymlinks(h.cwd); err != nil {
		return "", "", unresolved
	}
	target, err := h.p.fsys.EvalSymlinks(filepath.Join(h.cwd, rel))
	if err != nil {
		return "", "", unresolved
	}
	out, err = filepath.Rel(root, target)
	if err != nil || out == "." || out == ".." || strings.HasPrefix(out, ".."+string(filepath.Separator)) || filepath.IsAbs(out) {
		return "", "", &acp.RPCError{Code: acp.CodeInvalidParams, Message: errOutsideWorkspace.Error()}
	}
	return root, out, nil
}

func sliceLines(s string, line, limit *int) string {
	if line == nil && limit == nil {
		return s
	}
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	start := 0
	if line != nil && *line > 1 {
		start = *line - 1
	}
	if start >= len(lines) {
		return ""
	}
	lines = lines[start:]
	if limit != nil && *limit >= 0 && *limit < len(lines) {
		lines = lines[:*limit]
	}
	return strings.Join(lines, "")
}

// SessionID returns the program's session id.
func (h *Handle) SessionID() string {
	s, _ := h.sessionID.Load().(string)
	return s
}

// Events returns the event channel. It closes after the terminal event.
func (h *Handle) Events() <-chan agent.Event { return h.events }

// Stop cancels the running turn with session/cancel and waits for it to
// end, then for the program to exit. If ctx ends first, the program is
// killed. In a session move the grace of the move replaces ctx and starts at
// the first session/cancel, because the program gets no TERM. Idempotent.
func (h *Handle) Stop(ctx context.Context) error {
	h.clock.Join(ctx)
	h.stopOnce.Do(func() { h.stopErr = h.stop(ctx) })
	return h.stopErr
}

func (h *Handle) stop(ctx context.Context) error {
	select {
	case <-h.done:
		return nil
	default:
	}
	h.turnMu.Lock()
	h.stopRequested = true
	h.turnMu.Unlock()
	late := make(chan struct{})
	go func() {
		if !h.clock.Wait(ctx, h.done, math.MaxInt64) {
			close(late)
		}
	}()
	// Send session/cancel while the turn runs, and again until it ends: a
	// cancel that reaches the program before the turn's own request is
	// ignored by it.
	tick := time.NewTicker(cancelRepeat)
	defer tick.Stop()
	for {
		h.turnMu.Lock()
		prompting := h.prompting
		h.turnMu.Unlock()
		if prompting {
			_ = h.proc.Cancel(h.SessionID())
		}
		select {
		case <-h.done:
			return nil
		case <-late:
			// The program did not end the turn in time: kill it. The
			// turn then fails as closed and run still emits the one
			// terminal event.
			select {
			case <-h.proc.Exited():
			default:
				h.clock.RecordKill()
			}
			killed, cancel := context.WithCancel(context.Background())
			cancel()
			_ = h.proc.Shutdown(killed)
			select {
			case <-h.done:
			case <-time.After(h.p.stopGrace):
			}
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// cancelRepeat is how often Stop repeats session/cancel until the turn
// ends.
const cancelRepeat = 250 * time.Millisecond

// eventQueue is an unbounded FIFO between producers that must not block
// and the single pump goroutine.
type eventQueue struct {
	mu     sync.Mutex
	items  []agent.Event
	closed bool
	signal chan struct{}
}

func newEventQueue() *eventQueue { return &eventQueue{signal: make(chan struct{}, 1)} }

func (q *eventQueue) push(ev agent.Event) {
	q.mu.Lock()
	if !q.closed {
		q.items = append(q.items, ev)
	}
	q.mu.Unlock()
	q.poke()
}

func (q *eventQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.poke()
}

func (q *eventQueue) poke() {
	select {
	case q.signal <- struct{}{}:
	default:
	}
}

func (q *eventQueue) take() ([]agent.Event, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	items := q.items
	q.items = nil
	return items, q.closed
}

// pump delivers queued events in order and closes the channel after the
// queue closes. While the session runs it waits for the consumer as long as
// it takes (the queue is unbounded, so the session itself never waits on
// the consumer and still reaches its terminal event and stops its program).
// Once the session has ended, each delivery waits at most StopGrace: a
// consumer that stopped reading does not keep this goroutine alive, and the
// undelivered events are dropped and counted.
func (h *Handle) pump() {
	defer close(h.pumpDone)
	defer close(h.events)
	for {
		items, closed := h.q.take()
		for i, ev := range items {
			if !h.deliver(ev) {
				h.logger.Warn("antigravity: the consumer stopped reading; undelivered events dropped", "dropped", len(items)-i)
				return
			}
		}
		if closed && len(items) == 0 {
			if rest, _ := h.q.take(); len(rest) == 0 {
				return
			}
			continue
		}
		if len(items) == 0 {
			<-h.q.signal
		}
	}
}

// deliver sends one event, waiting without limit while the session runs and
// at most StopGrace after it has ended.
func (h *Handle) deliver(ev agent.Event) bool {
	select {
	case h.events <- ev:
		return true
	case <-h.done:
	}
	timer := time.NewTimer(h.p.stopGrace)
	defer timer.Stop()
	select {
	case h.events <- ev:
		return true
	case <-timer.C:
		return false
	}
}

// programOutputWait is how long the program's standard error is still read
// after the program has exited (exec.Cmd.WaitDelay).
const programOutputWait = 200 * time.Millisecond

// stderrTail keeps a bounded tail of the program's standard error for
// diagnostics, dropping every line that could carry a sign-in address. It
// is never placed in an event.
type stderrTail struct {
	mu   sync.Mutex
	max  int
	buf  []byte
	part []byte
}

func (s *stderrTail) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.part = append(s.part, p...)
	for {
		i := strings.IndexByte(string(s.part), '\n')
		if i < 0 {
			break
		}
		line := s.part[:i+1]
		if !strings.Contains(strings.ToLower(string(line)), "http") {
			s.buf = append(s.buf, line...)
		}
		s.part = s.part[i+1:]
	}
	if len(s.part) > s.max {
		s.part = s.part[len(s.part)-s.max:]
	}
	if len(s.buf) > s.max {
		s.buf = s.buf[len(s.buf)-s.max:]
	}
	return len(p), nil
}

// Tail returns the kept tail.
func (s *stderrTail) Tail() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.buf)
}

var _ io.Writer = (*stderrTail)(nil)

// safeError drops text the program supplied from an error before it is
// wrapped into anything the session reports: an error answer keeps only
// its method and code.
func safeError(err error) error {
	var r *acp.RPCError
	if errors.As(err, &r) {
		return fmt.Errorf("%s failed with code %d", r.Method, r.Code)
	}
	var f *acp.FrameError
	if errors.As(err, &f) {
		return errors.New("malformed protocol frame")
	}
	return err
}

func safeReason(err error) string { return safeError(err).Error() }
