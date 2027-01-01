package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
	"golang.org/x/term"
)

// Console subcommand identity and inherited descriptor layout. The embedding
// binary self-execs `<self> harness-console antigravity` under a PTY via
// provider/harness/ptycli; descriptors 3-5 carry startup configuration,
// outbound structured events/markers and inbound runner control messages.
const (
	ConsoleCommand               = "harness-console"
	ConsoleSubcommandAntigravity = "antigravity"

	ConsoleConfigFD  = 3
	ConsoleEventsFD  = 4
	ConsoleControlFD = 5
)

// consoleConfig is written once by the parent onto ConsoleConfigFD and closed.
type consoleConfig struct {
	ProgramPath     string             `json:"programPath"`
	ProgramResolved string             `json:"programResolved"`
	ClientInfo      acp.Implementation `json:"clientInfo"`
	StartTimeout    time.Duration      `json:"startTimeout"`
	TurnTimeout     time.Duration      `json:"turnTimeout"`
	StopGrace       time.Duration      `json:"stopGrace"`
	Spec            agent.Spec         `json:"spec"`
	ResumeFrom      string             `json:"resumeFrom,omitempty"`
	ChildEnv        []string           `json:"childEnv"`
	RemovedEnv      []string           `json:"removedEnv,omitempty"`
	LoginType       string             `json:"loginType"`
}

// consoleHandshakeError carries a structured pre-session refusal back to the
// spawning Provider so Spawn/Resume returns the same typed error as headless.
type consoleHandshakeError struct {
	Kind    string `json:"kind"` // "no_reopen", "session_not_found", "prompt_unsupported", "tool_unsupported", "other"
	Code    string `json:"code,omitempty"`
	Channel string `json:"channel,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// consoleEventLine is one NDJSON line emitted by the console on
// ConsoleEventsFD.
type consoleEventLine struct {
	Type         string                 `json:"type"` // "ready", "handshake_err", "event", "marker", "condition", "no_reopen", "notice_result", "cost", "killed"
	Event        json.RawMessage        `json:"event,omitempty"`
	Marker       string                 `json:"marker,omitempty"`
	Condition    *ConditionError        `json:"condition,omitempty"`
	SessionID    string                 `json:"sessionId,omitempty"`
	Launch       *LaunchRecord          `json:"launch,omitempty"`
	CostUSD      *float64               `json:"costUsd,omitempty"`
	NoticeID     string                 `json:"noticeId,omitempty"`
	NoticeStatus string                 `json:"noticeStatus,omitempty"` // "delivered", "no_turn", "delivery_unknown", "error"
	NoticeError  string                 `json:"noticeError,omitempty"`
	HandshakeErr *consoleHandshakeError `json:"handshakeErr,omitempty"`
}

// consoleControlLine is one NDJSON command sent by the runner handle on
// ConsoleControlFD.
type consoleControlLine struct {
	Type string `json:"type"` // "notice", "stop"
	ID   string `json:"id,omitempty"`
	Text string `json:"text,omitempty"`
}

type approvalRequest struct {
	label  string
	answer chan permissionDecision
}

type turnOutcome struct {
	resp     acp.PromptResponse
	err      error
	timedOut bool
}

type consoleSession struct {
	h        *Handle
	cfg      consoleConfig
	renderer *consoleRenderer
	evMu     sync.Mutex
	evW      io.Writer

	replayingHistory atomic.Bool

	approvalCh chan approvalRequest
	termed     chan struct{} // closed at SIGTERM

	idleNoticeMu    sync.Mutex
	idleNoticeID    string
	idleNoticeAcked bool

	stopFlag atomic.Bool
	finished bool
}

// RunConsole executes the interactive ACP console subcommand. It reads
// startup configuration from cfgR, launches the installed program as
// `agy acp` over pipes (never a terminal), runs the line-oriented chat UI
// on stdin/stdout, writes structured agent events as NDJSON to evW, and
// processes runner control messages from ctrlR. Returns the process exit
// status.
func RunConsole(ctx context.Context, stdin *os.File, stdout io.Writer, cfgR *os.File, evW io.Writer, ctrlR io.Reader) int {
	if cfgR == nil {
		return 2
	}
	rawCfg, err := io.ReadAll(cfgR)
	_ = cfgR.Close()
	if err != nil {
		return 2
	}
	var cfg consoleConfig
	if err := json.Unmarshal(rawCfg, &cfg); err != nil {
		return 2
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = DefaultStartTimeout
	}
	if cfg.TurnTimeout <= 0 {
		cfg.TurnTimeout = DefaultTurnTimeout
	}
	if cfg.StopGrace <= 0 {
		cfg.StopGrace = DefaultStopGrace
	}

	rawMode := false
	if fd, ok := fileFDInt(stdin); ok && term.IsTerminal(fd) {
		if oldState, err := term.MakeRaw(fd); err == nil {
			rawMode = true
			defer func() { _ = term.Restore(fd, oldState) }()
		}
	}

	login := loginType(cfg.LoginType)
	if login == "" {
		login = loginHost
	}

	p := &Provider{
		program:      program{path: cfg.ProgramPath, resolved: cfg.ProgramResolved},
		clientInfo:   cfg.ClientInfo,
		startTimeout: cfg.StartTimeout,
		turnTimeout:  cfg.TurnTimeout,
		stopGrace:    cfg.StopGrace,
		logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		fsys:         osFileSystem{},
	}

	logFile := sessionLogFile(cfg.Spec.Cwd)
	args := launchArgs(logFile, cfg.Spec)
	h := &Handle{
		p:           p,
		logger:      p.logger,
		mapper:      newMapper(login == loginHost),
		cwd:         filepath.Clean(cfg.Spec.Cwd),
		stderr:      &stderrTail{max: 4096},
		turnStarted: make(chan struct{}),
		resumeFrom:  cfg.ResumeFrom,
		launch: LaunchRecord{
			Program:          cfg.ProgramPath,
			ProgramResolved:  cfg.ProgramResolved,
			Args:             args,
			LoginType:        string(login),
			EnvSet:           []string{},
			EnvRemoved:       append([]string{}, cfg.RemovedEnv...),
			SkipsPermissions: skipsPermissions(cfg.Spec),
			ClientName:       cfg.ClientInfo.Name,
			ClientVersion:    cfg.ClientInfo.Version,
			ModelRequested:   requestedModel(cfg.Spec),
			Rendering:        renderingRecord(cfg.Spec),
		},
		model:  modelRequest{model: requestedModel(cfg.Spec), effort: cfg.Spec.Effort},
		policy: newToolPolicy(cfg.Spec),
	}
	h.sessionID.Store("")

	cs := &consoleSession{
		h:          h,
		cfg:        cfg,
		renderer:   newConsoleRenderer(stdout, rawMode, login == loginHost),
		evW:        evW,
		approvalCh: make(chan approvalRequest),
		termed:     make(chan struct{}),
	}

	// Launch exactly the installed program resolved in New, as `agy acp`
	// over pipes. Stdin/Stdout are left nil so acp.Start attaches pipes,
	// Stderr goes to stderrTail, and ExtraFiles is never set: the program
	// never sees a terminal or any console descriptor.
	cmd := exec.Command(cfg.ProgramResolved, args...) //nolint:gosec // G204: installed program resolved in New; fixed flags.
	cmd.Args[0] = cfg.ProgramPath
	cmd.Dir = cfg.Spec.Cwd
	cmd.Env = cfg.ChildEnv
	cmd.Stderr = h.stderr
	cmd.WaitDelay = programOutputWait

	proc, err := acp.Start(cmd, acp.Options{
		ClientInfo:        cfg.ClientInfo,
		RequestPermission: cs.answerPermission,
		OnUpdate:          cs.onUpdate,
		ReadTextFile:      h.readTextFile,
		OnProtocolError:   h.onProtocolError,
		Subagents:         true,
	})
	if err != nil {
		cs.emitLine(consoleEventLine{
			Type:         "handshake_err",
			HandshakeErr: &consoleHandshakeError{Kind: "other", Detail: safeReason(err)},
		})
		return 1
	}
	h.proc = proc

	hctx, hcancel := context.WithTimeout(ctx, cfg.StartTimeout)
	// TERM can also arrive during the handshake, or when the loop has ended
	// and waits for the program to exit.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	go func() {
		select {
		case <-sigCh:
			h.ownerKills.Store(!h.closing.Load())
			close(cs.termed)
			hcancel()
		case <-proc.Exited():
		}
	}()
	cond, handErr := cs.handshake(hctx, login)
	hcancel()
	if handErr != nil {
		h.shutdownProcess()
		cs.emitHandshakeErr(handErr)
		return 1
	}
	if cond != nil {
		// Typed condition during session open (for example sign-in required
		// or account refusal): report ready so the caller observes the fixed
		// instruction on the PTY, the ConditionError, and the one terminal
		// ResultEvent. Never print any URL or sign-in code.
		cs.emitLine(consoleEventLine{Type: "ready", SessionID: "", Launch: &h.launch})
		cs.emitEvent(agent.InitEvent{SessionID: ""})
		if b, err := json.Marshal(h.launch); err == nil {
			cs.emitEvent(agent.SystemEvent{Subtype: SystemSubtypeLaunch, Message: string(b)})
		}
		cs.emitLine(consoleEventLine{Type: "condition", Condition: cond})
		cs.renderer.writeLine(cond.Instruction)
		res := agent.ResultEvent{
			Success:      false,
			ErrorSubtype: string(cond.Kind),
			Errors:       []string{cond.Instruction},
			Upstream:     agent.CanonicalUpstreamError(&agent.UpstreamError{ProviderCode: cond.Code, ResetAt: cond.ResetAt}),
		}
		return cs.finish(res, 1)
	}

	sid := h.SessionID()
	cs.emitLine(consoleEventLine{Type: "ready", SessionID: sid, Launch: &h.launch})
	cs.emitEvent(agent.InitEvent{SessionID: sid})
	if b, err := json.Marshal(h.launch); err == nil {
		cs.emitEvent(agent.SystemEvent{Subtype: SystemSubtypeLaunch, Message: string(b)})
	}
	modelEvents, refused := h.modelEvents()
	for _, ev := range modelEvents {
		cs.emitEvent(ev)
	}
	if refused != nil {
		if len(refused.Errors) > 0 {
			cs.renderer.writeLine(refused.Errors[0])
		}
		return cs.finish(*refused, 1)
	}

	return cs.loop(ctx, stdin, ctrlR)
}

func (c *consoleSession) handshake(ctx context.Context, login loginType) (*ConditionError, error) {
	h := c.h
	ir, err := h.proc.Initialize(ctx)
	if err != nil {
		return nil, fmt.Errorf("initialize: %w", safeError(err))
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
		if !advertises(ir.AuthMethods, ownKeyMethod) {
			return nil, fmt.Errorf("the program does not offer the %q sign-in method this session's login type needs", ownKeyMethod)
		}
		if err := h.proc.Authenticate(ctx, ownKeyMethod); err != nil {
			return nil, fmt.Errorf("authenticate %s: %w", ownKeyMethod, safeError(err))
		}
		h.launch.Authenticated = ownKeyMethod
	}
	req, err := newSessionRequest(h.cwd, c.cfg.Spec, ir.AgentCapabilities)
	if err != nil {
		return nil, err
	}
	method, canReopen := reopenMethod(ir.AgentCapabilities)
	if h.resumeFrom == "" {
		sess, err := h.proc.NewSession(ctx, req)
		if err != nil {
			if cond := classifyRPCError(err, h.methods); cond != nil {
				h.setCondition(cond)
				return cond, nil
			}
			return nil, err
		}
		if !canReopen {
			c.emitLine(consoleEventLine{Type: "no_reopen", SessionID: sess.SessionID})
		}
		h.sessionID.Store(sess.SessionID)
		h.mapper.setRoot(sess.SessionID)
		return nil, h.selectModel(ctx, sess.SessionID, sess.SessionState)
	}

	if !canReopen {
		c.emitLine(consoleEventLine{Type: "no_reopen", SessionID: h.resumeFrom})
		return nil, errNoReopenMethod()
	}
	reopen := acp.LoadSessionRequest{
		SessionID:             h.resumeFrom,
		Cwd:                   req.Cwd,
		AdditionalDirectories: req.AdditionalDirectories,
		MCPServers:            req.MCPServers,
		SystemPrompt:          req.SystemPrompt,
		Meta:                  req.Meta,
	}
	var resp acp.LoadSessionResponse
	if method == reopenResume {
		resp, err = h.proc.ResumeSession(ctx, reopen)
	} else {
		c.replayingHistory.Store(true)
		resp, err = h.proc.LoadSession(ctx, reopen)
		c.replayingHistory.Store(false)
		c.renderer.flushHistory()
	}
	var rpcErr *acp.RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == acp.CodeResourceNotFound {
		return nil, fmt.Errorf("%s failed with code %d: %w", method, rpcErr.Code, agent.ErrSessionNotFound)
	}
	if err != nil {
		if cond := classifyRPCError(err, h.methods); cond != nil {
			h.setCondition(cond)
			return cond, nil
		}
		return nil, err
	}
	h.sessionID.Store(h.resumeFrom)
	h.mapper.setRoot(h.resumeFrom)
	return nil, h.selectModel(ctx, h.resumeFrom, resp.SessionState)
}

func (c *consoleSession) emitHandshakeErr(err error) {
	he := &consoleHandshakeError{Kind: "other", Detail: safeReason(err)}
	var promptErr *agent.PromptAdaptationError
	var toolErr *agent.ToolAdaptationError
	switch {
	case errors.Is(err, agent.ErrUnsupported):
		he.Kind = "no_reopen"
		he.Detail = err.Error()
	case errors.Is(err, agent.ErrSessionNotFound):
		he.Kind = "session_not_found"
		he.Detail = err.Error()
	case errors.As(err, &promptErr):
		he.Kind = "prompt_unsupported"
		he.Code = string(promptErr.Code)
		he.Channel = string(promptErr.Channel)
		he.Detail = promptErr.Detail
	case errors.As(err, &toolErr):
		he.Kind = "tool_unsupported"
		he.Code = string(toolErr.Code)
		he.Channel = string(toolErr.Channel)
		he.Detail = toolErr.Detail
	}
	c.emitLine(consoleEventLine{Type: "handshake_err", HandshakeErr: he})
}

func (c *consoleSession) emitLine(line consoleEventLine) {
	if c.evW == nil {
		return
	}
	b, err := json.Marshal(line)
	if err != nil {
		return
	}
	c.evMu.Lock()
	defer c.evMu.Unlock()
	_, _ = c.evW.Write(append(b, '\n'))
}

func (c *consoleSession) emitEvent(ev agent.Event) {
	raw, err := agent.MarshalEvent(ev)
	if err != nil {
		return
	}
	c.emitLine(consoleEventLine{Type: "event", Event: raw})
}

func (c *consoleSession) onUpdate(n acp.SessionNotification) {
	if c.replayingHistory.Load() {
		if n.SessionID == c.h.resumeFrom {
			c.renderer.renderHistoryUpdate(n)
		}
		return
	}
	if n.SessionID == c.h.SessionID() {
		c.ackIdleNotice("delivered", "")
	}
	if n.Update.Kind == acp.UpdateAgentMessageChunk && n.SessionID == c.h.SessionID() && n.Update.Chunk != nil {
		c.renderer.writeStreamChunk(chunkText(n.Update.Chunk.Content))
	}
	evs := c.h.mapper.update(n)
	for _, ev := range evs {
		c.emitEvent(ev)
		switch e := ev.(type) {
		case agent.ToolUseEvent:
			c.renderer.renderToolCall(e.ToolName, "running", false)
		case agent.ToolResultEvent:
			c.renderer.renderToolResult(e.ToolName, e.IsError, e.Content, false)
		case agent.PlanEvent:
			if n.Update.Plan != nil {
				c.renderer.renderPlan(n.Update.Plan.Entries, false)
			}
		case agent.SubagentEvent:
			c.renderer.renderSubagent(e.ToolName, string(e.Phase))
		}
	}
	if n.Update.Kind == acp.UpdateUsage && n.SessionID == c.h.SessionID() {
		if cost := c.h.mapper.costUSD(); cost != nil {
			c.emitLine(consoleEventLine{Type: "cost", CostUSD: cost})
		}
	}
}

func (c *consoleSession) answerPermission(ctx context.Context, req acp.RequestPermissionRequest) (acp.PermissionOutcome, error) {
	decision, _ := c.h.policy.decide(req)
	if decision != decisionAsk {
		outcome, _ := answer(decision, req.Options)
		return outcome, nil
	}
	if c.stopFlag.Load() {
		outcome, _ := answer(decisionReject, req.Options)
		return outcome, nil
	}
	label := permissionLabel(req)
	ansCh := make(chan permissionDecision, 1)
	select {
	case c.approvalCh <- approvalRequest{label: label, answer: ansCh}:
	case <-ctx.Done():
		outcome, _ := answer(decisionReject, req.Options)
		return outcome, nil
	}
	select {
	case d := <-ansCh:
		outcome, _ := answer(d, req.Options)
		return outcome, nil
	case <-ctx.Done():
		outcome, _ := answer(decisionReject, req.Options)
		return outcome, nil
	}
}

func permissionLabel(req acp.RequestPermissionRequest) string {
	var parts []string
	switch {
	case req.ToolCall.Title != nil && strings.TrimSpace(*req.ToolCall.Title) != "":
		parts = append(parts, strings.TrimSpace(*req.ToolCall.Title))
	case req.ToolCall.Name != nil && strings.TrimSpace(*req.ToolCall.Name) != "":
		parts = append(parts, strings.TrimSpace(*req.ToolCall.Name))
	case req.ToolCall.Kind != nil && strings.TrimSpace(*req.ToolCall.Kind) != "":
		parts = append(parts, strings.TrimSpace(*req.ToolCall.Kind))
	}
	tr := readToolRequest(req.ToolCall)
	if tr.command != "" {
		parts = append(parts, tr.command)
	} else if len(tr.paths) > 0 {
		parts = append(parts, tr.paths[0])
	}
	if len(parts) == 0 {
		return "tool call"
	}
	return strings.Join(parts, ": ")
}

func (c *consoleSession) setIdleNotice(id string) {
	c.idleNoticeMu.Lock()
	c.idleNoticeID = id
	c.idleNoticeAcked = false
	c.idleNoticeMu.Unlock()
}

func (c *consoleSession) ackIdleNotice(status, errMsg string) {
	c.idleNoticeMu.Lock()
	id := c.idleNoticeID
	already := c.idleNoticeAcked
	if id != "" && !already {
		c.idleNoticeAcked = true
		c.idleNoticeID = ""
	}
	c.idleNoticeMu.Unlock()
	if id != "" && !already {
		c.emitLine(consoleEventLine{
			Type:         "notice_result",
			NoticeID:     id,
			NoticeStatus: status,
			NoticeError:  errMsg,
		})
	}
}

func (c *consoleSession) loop(ctx context.Context, stdin io.Reader, ctrlR io.Reader) int {
	keyCh := make(chan keyEvent, 64)
	if stdin != nil {
		go readKeys(stdin, keyCh)
	} else {
		close(keyCh)
	}

	ctrlCh := make(chan consoleControlLine, 16)
	if ctrlR != nil {
		go readControl(ctrlR, ctrlCh)
	} else {
		close(ctrlCh)
	}

	var (
		editor         lineEditor
		turnActive     bool
		turnDone       = make(chan turnOutcome, 1)
		activeApproval *approvalRequest
		queuedNotices  []consoleControlLine
		idleCtrlC      bool
		lastMessage    string
		sid            = c.h.SessionID()
	)

	startTurn := func(promptText string, noticeID string) {
		turnActive = true
		idleCtrlC = false
		c.h.mapper.beginTurn()
		c.h.turnMu.Lock()
		c.h.prompting = true
		c.h.turnMu.Unlock()
		c.setIdleNotice(noticeID)
		go func() {
			tctx, tcancel := context.WithTimeout(context.Background(), c.cfg.TurnTimeout)
			resp, err := c.h.proc.Prompt(tctx, acp.PromptRequest{
				SessionID: sid,
				Prompt:    []acp.ContentBlock{acp.TextBlock(promptText)},
			})
			timedOut := tctx.Err() != nil
			tcancel()
			c.h.turnMu.Lock()
			c.h.prompting = false
			c.h.turnMu.Unlock()
			c.h.cancelUnansweredSteers(sid)
			turnDone <- turnOutcome{resp: resp, err: err, timedOut: timedOut}
		}()
	}

	denyApproval := func() {
		if activeApproval == nil {
			return
		}
		c.emitLine(consoleEventLine{Type: "marker", Marker: agent.MarkerApprovalResolved})
		c.renderer.writeLine("[permission] denied")
		activeApproval.answer <- decisionReject
		activeApproval = nil
		editor.Clear()
	}

	failQueuedNotices := func() {
		for _, n := range queuedNotices {
			c.emitLine(consoleEventLine{
				Type:         "notice_result",
				NoticeID:     n.ID,
				NoticeStatus: "no_turn",
			})
		}
		queuedNotices = nil
	}

	dispatchNextQueuedNotice := func() bool {
		if turnActive || activeApproval != nil || editor.Composing() || len(queuedNotices) == 0 {
			return false
		}
		next := queuedNotices[0]
		queuedNotices = queuedNotices[1:]
		startTurn(next.Text, next.ID)
		return true
	}

	stopSession := func() int {
		c.stopFlag.Store(true)
		c.h.turnMu.Lock()
		c.h.stopRequested = true
		c.h.turnMu.Unlock()
		failQueuedNotices()
		denyApproval()
		if turnActive {
			_ = c.h.proc.Cancel(sid)
			timer := time.NewTimer(c.cfg.StopGrace)
			tick := time.NewTicker(cancelRepeat)
		waitTurn:
			for {
				select {
				case out := <-turnDone:
					turnActive = false
					c.ackIdleNotice("delivery_unknown", "session stopped")
					c.renderer.flushStream()
					for _, ev := range c.h.mapper.finish() {
						c.emitEvent(ev)
					}
					_ = out
					break waitTurn
				case <-tick.C:
					_ = c.h.proc.Cancel(sid)
				case <-timer.C:
					c.ackIdleNotice("delivery_unknown", "session stopped")
					break waitTurn
				}
			}
			tick.Stop()
			timer.Stop()
		}
		return c.finish(agent.ResultEvent{
			Success:      false,
			ErrorSubtype: "stopped",
			Errors:       []string{"the session was stopped"},
		}, 0)
	}

	if strings.TrimSpace(c.cfg.Spec.Prompt) != "" {
		startTurn(c.cfg.Spec.Prompt, "")
	} else {
		c.renderer.drawPrompt(editor.Text(), editor.Cursor())
	}

	for {
		select {
		case <-ctx.Done():
			return stopSession()
		case <-c.termed:
			return stopSession()
		case <-c.h.proc.Exited():
			if turnActive {
				// Let turnDone handle the ErrClosed turn outcome so flushed
				// events and terminal classification run in order.
				out := <-turnDone
				turnActive = false
				if code, done := c.handleTurnEnd(out, &lastMessage); done {
					failQueuedNotices()
					denyApproval()
					return code
				}
			}
			failQueuedNotices()
			denyApproval()
			c.renderer.writeLine("[session ended: program exited unexpectedly]")
			return c.finish(agent.ResultEvent{
				Success:      false,
				ErrorSubtype: "agent_exited",
				Errors:       []string{"the program exited unexpectedly"},
			}, 1)

		case ar := <-c.approvalCh:
			if c.stopFlag.Load() {
				ar.answer <- decisionReject
				continue
			}
			c.emitLine(consoleEventLine{Type: "marker", Marker: agent.MarkerApprovalPending})
			editor.Clear()
			activeApproval = &ar
			c.renderer.drawApprovalPrompt(ar.label)

		case out := <-turnDone:
			turnActive = false
			switch {
			case out.err == nil:
				c.ackIdleNotice("delivered", "")
			case errors.Is(out.err, acp.ErrClosed):
				c.ackIdleNotice("delivery_unknown", safeReason(out.err))
			default:
				c.ackIdleNotice("error", safeReason(out.err))
			}
			if code, done := c.handleTurnEnd(out, &lastMessage); done {
				failQueuedNotices()
				denyApproval()
				return code
			}
			if !dispatchNextQueuedNotice() {
				c.renderer.drawPrompt(editor.Text(), editor.Cursor())
			}

		case ctrl, ok := <-ctrlCh:
			if !ok {
				ctrlCh = nil
				continue
			}
			switch ctrl.Type {
			case "stop":
				c.h.closing.Store(true)
				return stopSession()
			case "notice":
				if strings.TrimSpace(ctrl.Text) == "" {
					c.emitLine(consoleEventLine{
						Type:         "notice_result",
						NoticeID:     ctrl.ID,
						NoticeStatus: "error",
						NoticeError:  "notice text is empty",
					})
					continue
				}
				if editor.Composing() || activeApproval != nil {
					queuedNotices = append(queuedNotices, ctrl)
					continue
				}
				if turnActive {
					go c.steerNotice(ctx, sid, ctrl)
					continue
				}
				startTurn(ctrl.Text, ctrl.ID)
			}

		case ev, ok := <-keyCh:
			if !ok {
				ev = keyEvent{kind: keyEOF}
			}
			switch ev.kind {
			case keyEOF:
				c.h.closing.Store(true)
				failQueuedNotices()
				denyApproval()
				if turnActive {
					_ = c.h.proc.Cancel(sid)
					timer := time.NewTimer(c.cfg.StopGrace)
					select {
					case <-turnDone:
						turnActive = false
						for _, e := range c.h.mapper.finish() {
							c.emitEvent(e)
						}
					case <-timer.C:
					}
					timer.Stop()
				}
				return c.finish(agent.ResultEvent{Success: true, Message: lastMessage}, 0)

			case keyCtrlD:
				if activeApproval != nil {
					denyApproval()
					continue
				}
				if !editor.Composing() && !turnActive {
					c.h.closing.Store(true)
					failQueuedNotices()
					return c.finish(agent.ResultEvent{Success: true, Message: lastMessage}, 0)
				}

			case keyCtrlC:
				if activeApproval != nil {
					denyApproval()
					if turnActive {
						_ = c.h.proc.Cancel(sid)
					}
					continue
				}
				if turnActive {
					editor.Clear()
					idleCtrlC = false
					_ = c.h.proc.Cancel(sid)
					continue
				}
				if idleCtrlC {
					failQueuedNotices()
					return c.finish(agent.ResultEvent{Success: true, Message: lastMessage}, 0)
				}
				editor.Clear()
				idleCtrlC = true
				c.renderer.writeLine("Press Ctrl-C again or Ctrl-D to exit.")
				if !dispatchNextQueuedNotice() {
					c.renderer.drawPrompt(editor.Text(), editor.Cursor())
				}

			case keySubmit:
				idleCtrlC = false
				if activeApproval != nil {
					ans := strings.TrimSpace(strings.ToLower(editor.Take()))
					d := decisionReject
					if ans == "y" || ans == "yes" {
						d = decisionAllow
					}
					c.emitLine(consoleEventLine{Type: "marker", Marker: agent.MarkerApprovalResolved})
					if d == decisionAllow {
						c.renderer.writeLine("[permission] approved")
					} else {
						c.renderer.writeLine("[permission] denied")
					}
					activeApproval.answer <- d
					activeApproval = nil
					continue
				}
				text := editor.Take()
				if strings.TrimSpace(text) == "" {
					if !turnActive && !dispatchNextQueuedNotice() {
						c.renderer.drawPrompt(editor.Text(), editor.Cursor())
					}
					continue
				}
				c.renderer.commitPromptLine(text)
				if turnActive {
					go c.steerUser(ctx, sid, text)
				} else {
					startTurn(text, "")
				}

			default:
				wasComposing := editor.Composing()
				if editor.apply(ev) {
					idleCtrlC = false
					if activeApproval != nil {
						continue
					}
					if !turnActive {
						if wasComposing && !editor.Composing() && dispatchNextQueuedNotice() {
							continue
						}
						c.renderer.drawPrompt(editor.Text(), editor.Cursor())
					}
				}
			}
		}
	}
}

func (c *consoleSession) handleTurnEnd(out turnOutcome, lastMessage *string) (int, bool) {
	c.renderer.flushStream()
	events := c.h.mapper.finish()
	terminal, dropLast := c.h.terminal(out.resp, out.err, out.timedOut)
	if dropLast && len(events) > 0 {
		events = events[:len(events)-1]
	}
	for _, ev := range events {
		c.emitEvent(ev)
	}
	if cond := c.h.Condition(); cond != nil {
		c.emitLine(consoleEventLine{Type: "condition", Condition: cond})
		c.renderer.writeLine(cond.Instruction)
		return c.finish(terminal, 1), true
	}
	if c.h.defect.Load() {
		c.renderer.writeLine("An adapter callback failed; ending session.")
		return c.finish(terminal, 1), true
	}
	if out.err != nil {
		if errors.Is(out.err, acp.ErrClosed) || out.timedOut {
			if len(terminal.Errors) > 0 {
				c.renderer.writeLine("[error] " + terminal.Errors[0])
			}
			return c.finish(terminal, 1), true
		}
		// Non-fatal RPC error during an interactive turn: surface a safe
		// summary and keep the console alive for the next turn.
		c.renderer.writeLine("[error] " + safeReason(out.err))
		return 0, false
	}
	switch out.resp.StopReason {
	case acp.StopEndTurn:
		*lastMessage = terminal.Message
		return 0, false
	case acp.StopCancelled:
		c.renderer.writeLine("[cancelled]")
		return 0, false
	default:
		c.renderer.writeLine("[turn ended: " + sanitizeInlineLabel(out.resp.StopReason, false, 64) + "]")
		return 0, false
	}
}

func (c *consoleSession) steerUser(parent context.Context, sid, text string) {
	ctx, cancel := context.WithTimeout(parent, c.cfg.TurnTimeout)
	defer cancel()
	req := acp.PromptRequest{SessionID: sid, Prompt: []acp.ContentBlock{acp.TextBlock(text)}}
	for {
		if _, over := c.h.turnOver(); over {
			return
		}
		err := c.h.proc.Steer(ctx, req)
		if errors.Is(err, acp.ErrNoTurn) {
			select {
			case <-time.After(steerPoll):
				continue
			case <-ctx.Done():
				return
			}
		}
		return
	}
}

func (c *consoleSession) steerNotice(parent context.Context, sid string, ctrl consoleControlLine) {
	ctx, cancel := context.WithTimeout(parent, c.cfg.TurnTimeout)
	defer cancel()
	req := acp.PromptRequest{SessionID: sid, Prompt: []acp.ContentBlock{acp.TextBlock(ctrl.Text)}}
	for {
		if _, over := c.h.turnOver(); over {
			c.emitLine(consoleEventLine{Type: "notice_result", NoticeID: ctrl.ID, NoticeStatus: "no_turn"})
			return
		}
		err := c.h.proc.Steer(ctx, req)
		switch {
		case err == nil:
			c.emitLine(consoleEventLine{Type: "notice_result", NoticeID: ctrl.ID, NoticeStatus: "delivered"})
			return
		case errors.Is(err, acp.ErrNoTurn):
			select {
			case <-time.After(steerPoll):
				continue
			case <-ctx.Done():
				c.emitLine(consoleEventLine{Type: "notice_result", NoticeID: ctrl.ID, NoticeStatus: "no_turn"})
				return
			}
		case errors.Is(err, acp.ErrTurnAnswered), errors.Is(err, acp.ErrNotSent):
			c.emitLine(consoleEventLine{Type: "notice_result", NoticeID: ctrl.ID, NoticeStatus: "no_turn"})
			return
		case errors.Is(err, acp.ErrUnanswered):
			c.emitLine(consoleEventLine{Type: "notice_result", NoticeID: ctrl.ID, NoticeStatus: "delivery_unknown", NoticeError: safeReason(err)})
			return
		default:
			c.emitLine(consoleEventLine{Type: "notice_result", NoticeID: ctrl.ID, NoticeStatus: "error", NoticeError: safeReason(err)})
			return
		}
	}
}

func (c *consoleSession) finish(terminal agent.ResultEvent, exitCode int) int {
	if c.finished {
		return exitCode
	}
	c.finished = true
	c.renderer.flushStream()
	c.h.shutdownProcess()
	if c.h.killed.Load() {
		c.emitLine(consoleEventLine{Type: "killed"})
	}
	acct := c.h.mapper.accounting(&terminal)
	if terminal.ObservedCostUsd != nil && terminal.Cost == nil {
		terminal.Cost = &agent.CostData{TotalCostUsd: *terminal.ObservedCostUsd}
	}
	c.emitEvent(acct.Event())
	c.emitEvent(terminal)
	return exitCode
}

func readControl(r io.Reader, out chan<- consoleControlLine) {
	defer close(out)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 16<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var msg consoleControlLine
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		out <- msg
	}
}

func fileFDInt(f *os.File) (int, bool) {
	if f == nil {
		return 0, false
	}
	fd := f.Fd()
	if fd > math.MaxInt {
		return 0, false
	}
	return int(fd), true
}
