package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/ptycli"
)

// interactiveHandle is the runner-side agent.Handle for an interactive
// antigravity session. It wraps the shared ptycli.Handle (which owns the
// PTY running donmai's hidden console subcommand and integrates with
// sessionshim) and bridges structured events, approval markers, typed
// conditions, observed cost and ACP notices across the inherited pipes.
type interactiveHandle struct {
	p         *Provider
	ptyHandle *ptycli.Handle
	spec      agent.Spec

	sessionID atomic.Value // string

	launchMu sync.Mutex
	launch   LaunchRecord

	condMu    sync.Mutex
	condition *ConditionError

	costMu       sync.Mutex
	observedCost *float64

	evR      *os.File
	ctrlMu   sync.Mutex
	ctrlW    *os.File
	ctrlDone bool

	noticeSeq atomic.Uint64
	noticeMu  sync.Mutex
	notices   map[string]chan noticeOutcome

	readyCh      chan struct{}
	readyOnce    sync.Once
	handshakeMu  sync.Mutex
	handshakeErr error

	q             *eventQueue
	events        chan agent.Event
	ptyEventsDone chan struct{}
	done          chan struct{} // closed when readEvents has enqueued the terminal event
	pumpDone      chan struct{} // closed when events is closed (ActivityFlushed)

	stopOnce sync.Once
	stopErr  error
}

type noticeOutcome struct {
	status string
	detail string
}

var (
	_ agent.Handle                        = (*interactiveHandle)(nil)
	_ agent.InteractiveCapable            = (*interactiveHandle)(nil)
	_ agent.InteractiveActivityFlusher    = (*interactiveHandle)(nil)
	_ agent.InteractiveTerminalCostSource = (*interactiveHandle)(nil)
	_ agent.InteractiveACPNotifier        = (*interactiveHandle)(nil)
)

// startInteractive launches donmai's hidden console subcommand under a PTY
// via ptycli.SpawnWithOptions. The console runs the installed program as
// `agy acp` over pipes using the exact same rules as headless Spawn/Resume.
func (p *Provider) startInteractive(ctx context.Context, spec agent.Spec, resumeFrom string) (agent.Handle, error) {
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

	effectiveResume := strings.TrimSpace(resumeFrom)
	if effectiveResume == "" && spec.Interactive != nil && spec.Interactive.ResumeExisting && strings.TrimSpace(spec.SessionName) != "" {
		effectiveResume = strings.TrimSpace(spec.SessionName)
	}
	if effectiveResume != "" && p.noReopen.known(effectiveResume) {
		err := openSessionFailed(errNoReopenMethod())
		p.logger.Info("antigravity: interactive session start refused without starting the program", "cwd", spec.Cwd, "reason", safeReason(err))
		return nil, err
	}

	binary, argv, customConsole, err := p.consoleExec()
	if err != nil {
		return nil, fmt.Errorf("%w: antigravity: %w", agent.ErrSpawnFailed, err)
	}

	cfgR, cfgW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("%w: antigravity: config pipe: %w", agent.ErrSpawnFailed, err)
	}
	evR, evW, err := os.Pipe()
	if err != nil {
		_ = cfgR.Close()
		_ = cfgW.Close()
		return nil, fmt.Errorf("%w: antigravity: events pipe: %w", agent.ErrSpawnFailed, err)
	}
	ctrlR, ctrlW, err := os.Pipe()
	if err != nil {
		_ = cfgR.Close()
		_ = cfgW.Close()
		_ = evR.Close()
		_ = evW.Close()
		return nil, fmt.Errorf("%w: antigravity: control pipe: %w", agent.ErrSpawnFailed, err)
	}

	ptySpec := spec
	ptySpec.Env = consolePTYEnv(spec.Env)

	ptyHandle, err := ptycli.SpawnWithOptions(ctx, binary, argv, ptySpec, p.Manifest(), ptycli.SpawnOptions{
		ExtraFiles: []*os.File{cfgR, evW, ctrlR},
	})
	// Close child ends in parent regardless of spawn outcome.
	_ = cfgR.Close()
	_ = evW.Close()
	_ = ctrlR.Close()
	if err != nil {
		_ = cfgW.Close()
		_ = evR.Close()
		_ = ctrlW.Close()
		return nil, err
	}

	cfgPayload, err := json.Marshal(consoleConfig{
		ProgramPath:     p.program.path,
		ProgramResolved: p.program.resolved,
		ClientInfo:      p.clientInfo,
		StartTimeout:    p.startTimeout,
		TurnTimeout:     p.turnTimeout,
		StopGrace:       p.stopGrace,
		Spec:            spec,
		ResumeFrom:      effectiveResume,
		ChildEnv:        env,
		RemovedEnv:      removed,
		LoginType:       string(login),
	})
	if err != nil {
		_ = cfgW.Close()
		_ = evR.Close()
		_ = ctrlW.Close()
		sctx, scancel := context.WithTimeout(context.Background(), p.stopGrace)
		_ = ptyHandle.Stop(sctx)
		scancel()
		return nil, fmt.Errorf("%w: antigravity: encode console config: %w", agent.ErrSpawnFailed, err)
	}

	go func() {
		_, _ = cfgW.Write(cfgPayload)
		_ = cfgW.Close()
	}()

	// Drain the underlying ptycli coarse events channel so ptycli.Handle.run
	// finishes awaitShimTerminal and cleanup cleanly before readEvents closes
	// the interactive handle's own event stream.
	ptyEventsDone := make(chan struct{})
	go func() {
		defer close(ptyEventsDone)
		for ev := range ptyHandle.Events() {
			_ = ev
		}
	}()

	h := &interactiveHandle{
		p:             p,
		ptyHandle:     ptyHandle,
		spec:          spec,
		evR:           evR,
		ctrlW:         ctrlW,
		notices:       map[string]chan noticeOutcome{},
		readyCh:       make(chan struct{}),
		q:             newEventQueue(),
		events:        make(chan agent.Event),
		ptyEventsDone: ptyEventsDone,
		done:          make(chan struct{}),
		pumpDone:      make(chan struct{}),
	}
	h.sessionID.Store("")

	go h.pump()
	go h.readEvents(customConsole)

	if customConsole {
		return h, nil
	}

	waitCtx, cancel := context.WithTimeout(ctx, p.startTimeout)
	defer cancel()
	select {
	case <-h.readyCh:
	case <-waitCtx.Done():
		sctx, scancel := context.WithTimeout(context.Background(), p.stopGrace)
		_ = h.Stop(sctx)
		scancel()
		return nil, fmt.Errorf("%w: antigravity: console handshake: %w", agent.ErrSpawnFailed, waitCtx.Err())
	}

	h.handshakeMu.Lock()
	handErr := h.handshakeErr
	h.handshakeMu.Unlock()
	if handErr != nil {
		sctx, scancel := context.WithTimeout(context.Background(), p.stopGrace)
		_ = h.Stop(sctx)
		scancel()
		return nil, handErr
	}
	return h, nil
}

func (p *Provider) consoleExec() (binary string, argv []string, custom bool, err error) {
	if len(p.consoleCommand) > 0 {
		return p.consoleCommand[0], append([]string(nil), p.consoleCommand[1:]...), true, nil
	}
	self, err := os.Executable()
	if err != nil {
		return "", nil, false, fmt.Errorf("resolve embedding binary for %s %s: %w", ConsoleCommand, ConsoleSubcommandAntigravity, err)
	}
	return self, []string{ConsoleCommand, ConsoleSubcommandAntigravity}, false, nil
}

// consolePTYEnv copies only explicit terminal and locale variables from
// Spec.Env for the PTY console process. The installed program's own
// environment travels strictly over the config pipe, never through the PTY
// environment.
func consolePTYEnv(specEnv map[string]string) map[string]string {
	if len(specEnv) == 0 {
		return nil
	}
	var out map[string]string
	for _, key := range []string{"TERM", "COLORTERM", "LANG", "LC_ALL", "LC_CTYPE"} {
		if v, ok := specEnv[key]; ok {
			if out == nil {
				out = map[string]string{}
			}
			out[key] = v
		}
	}
	return out
}

func (h *interactiveHandle) signalReady(err error) {
	h.readyOnce.Do(func() {
		if err != nil {
			h.handshakeMu.Lock()
			h.handshakeErr = err
			h.handshakeMu.Unlock()
		}
		close(h.readyCh)
	})
}

func (h *interactiveHandle) readEvents(customConsole bool) {
	defer close(h.done)
	defer func() { _ = h.evR.Close() }()

	sawInit := false
	sawTerminal := false
	gotHandshake := false

	sc := bufio.NewScanner(h.evR)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var msg consoleEventLine
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "ready":
			gotHandshake = true
			if msg.SessionID != "" {
				h.sessionID.Store(msg.SessionID)
			}
			if msg.Launch != nil {
				h.launchMu.Lock()
				h.launch = *msg.Launch
				h.launchMu.Unlock()
			}
			h.signalReady(nil)

		case "no_reopen":
			h.p.noReopen.remember(msg.SessionID)

		case "killed":
			h.ptyHandle.RecordKill()

		case "handshake_err":
			gotHandshake = true
			h.signalReady(h.decodeHandshakeErr(msg.HandshakeErr))

		case "marker":
			if msg.Marker != "" {
				_ = h.ptyHandle.EmitMarker(msg.Marker)
			}

		case "condition":
			if msg.Condition != nil {
				h.condMu.Lock()
				h.condition = msg.Condition
				h.condMu.Unlock()
			}

		case "cost":
			if msg.CostUSD != nil {
				v := *msg.CostUSD
				h.costMu.Lock()
				h.observedCost = &v
				h.costMu.Unlock()
			}

		case "notice_result":
			h.resolveNotice(msg.NoticeID, noticeOutcome{status: msg.NoticeStatus, detail: msg.NoticeError})

		case "event":
			ev, err := agent.UnmarshalEvent(msg.Event)
			if err != nil {
				continue
			}
			switch e := ev.(type) {
			case agent.InitEvent:
				sawInit = true
				if e.SessionID != "" {
					h.sessionID.Store(e.SessionID)
				}
			case agent.ResultEvent:
				sawTerminal = true
				if e.ObservedCostUsd != nil {
					v := *e.ObservedCostUsd
					h.costMu.Lock()
					h.observedCost = &v
					h.costMu.Unlock()
					if e.Cost == nil {
						e.Cost = &agent.CostData{TotalCostUsd: v}
						ev = e
					}
				}
			}
			h.q.push(ev)
		}
	}

	if !gotHandshake && !customConsole {
		h.signalReady(fmt.Errorf("%w: antigravity: console exited before completing handshake", agent.ErrSpawnFailed))
	} else {
		h.signalReady(nil)
	}

	// Unblock any in-flight ACP notice calls: the console closed its event
	// channel before confirming delivery.
	h.failAllPendingNotices(noticeOutcome{status: "delivery_unknown", detail: "console exited before confirming notice"})

	<-h.ptyHandle.InteractiveSession().Done()

	if !sawTerminal {
		if !sawInit {
			h.q.push(agent.InitEvent{SessionID: h.SessionID()})
		}
		exit, ok := h.ptyHandle.InteractiveSession().Exit()
		if ok && exit.ExitCode == 0 && !exit.BySignal() {
			h.q.push(agent.ResultEvent{Success: true})
		} else {
			h.q.push(agent.ResultEvent{
				Success:      false,
				ErrorSubtype: "agent_exited",
				Errors:       []string{"the interactive console exited before producing a terminal event"},
			})
		}
	}
	h.q.close()
}

func (h *interactiveHandle) decodeHandshakeErr(he *consoleHandshakeError) error {
	if he == nil {
		return fmt.Errorf("%w: antigravity: console handshake failed", agent.ErrSpawnFailed)
	}
	switch he.Kind {
	case "no_reopen":
		return openSessionFailed(errNoReopenMethod())
	case "session_not_found":
		return openSessionFailed(fmt.Errorf("%s: %w", he.Detail, agent.ErrSessionNotFound))
	case "prompt_unsupported":
		err := &agent.PromptAdaptationError{
			Code:    agent.PromptDenialCode(he.Code),
			Channel: agent.PromptChannel(he.Channel),
			Detail:  he.Detail,
		}
		return fmt.Errorf("%w: antigravity: %w", agent.ErrSpawnFailed, recordRefusal(h.spec, err))
	case "tool_unsupported":
		err := &agent.ToolAdaptationError{
			Code:    agent.ToolAdaptationDenialCode(he.Code),
			Channel: agent.ToolLifecycleChannel(he.Channel),
			Detail:  he.Detail,
		}
		return fmt.Errorf("%w: antigravity: %w", agent.ErrSpawnFailed, recordRefusal(h.spec, err))
	default:
		return fmt.Errorf("%w: antigravity: %s", agent.ErrSpawnFailed, he.Detail)
	}
}

func (h *interactiveHandle) pump() {
	defer close(h.pumpDone)
	defer close(h.events)
	for {
		items, closed := h.q.take()
		for i, ev := range items {
			if !h.deliver(ev) {
				h.p.logger.Warn("antigravity: interactive consumer stopped reading; undelivered events dropped", "dropped", len(items)-i)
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

func (h *interactiveHandle) deliver(ev agent.Event) bool {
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

func (h *interactiveHandle) resolveNotice(id string, out noticeOutcome) {
	if id == "" {
		return
	}
	h.noticeMu.Lock()
	ch := h.notices[id]
	delete(h.notices, id)
	h.noticeMu.Unlock()
	if ch != nil {
		ch <- out
	}
}

func (h *interactiveHandle) failAllPendingNotices(out noticeOutcome) {
	h.noticeMu.Lock()
	pending := h.notices
	h.notices = map[string]chan noticeOutcome{}
	h.noticeMu.Unlock()
	for _, ch := range pending {
		ch <- out
	}
}

func (h *interactiveHandle) writeControl(msg consoleControlLine) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	h.ctrlMu.Lock()
	defer h.ctrlMu.Unlock()
	if h.ctrlDone || h.ctrlW == nil {
		return errors.New("control channel closed")
	}
	_, err = h.ctrlW.Write(append(b, '\n'))
	return err
}

func (h *interactiveHandle) closeControl() {
	h.ctrlMu.Lock()
	defer h.ctrlMu.Unlock()
	if !h.ctrlDone && h.ctrlW != nil {
		h.ctrlDone = true
		_ = h.ctrlW.Close()
	}
}

// SessionID returns the program's session id.
func (h *interactiveHandle) SessionID() string {
	s, _ := h.sessionID.Load().(string)
	return s
}

// Events returns the structured agent event stream from the console.
func (h *interactiveHandle) Events() <-chan agent.Event { return h.events }

// InteractiveSession returns the live PTY surface owned by ptycli.
func (h *interactiveHandle) InteractiveSession() agent.InteractiveSession {
	return h.ptyHandle.InteractiveSession()
}

// ActivityFlushed closes once all structured events (including the terminal
// ResultEvent) have been delivered on Events().
func (h *interactiveHandle) ActivityFlushed() <-chan struct{} { return h.pumpDone }

// HasTerminalCost reports whether the program reported a valid USD cost for
// this session. Unknown stays unknown, never zero.
func (h *interactiveHandle) HasTerminalCost() bool {
	h.costMu.Lock()
	defer h.costMu.Unlock()
	return h.observedCost != nil
}

// Condition returns the typed condition the session ended with, or nil.
func (h *interactiveHandle) Condition() *ConditionError {
	h.condMu.Lock()
	defer h.condMu.Unlock()
	return h.condition
}

// Launch returns the session's launch record.
func (h *interactiveHandle) Launch() LaunchRecord {
	h.launchMu.Lock()
	defer h.launchMu.Unlock()
	return h.launch
}

// HarnessPID returns the PTY child's PID (the console process).
func (h *interactiveHandle) HarnessPID() int { return h.ptyHandle.HarnessPID() }

// AlternateScreenActive reports whether the PTY child is driving the
// alternate screen.
func (h *interactiveHandle) AlternateScreenActive() bool {
	return h.ptyHandle.AlternateScreenActive()
}

// DeliverACPNotice implements agent.InteractiveACPNotifier.
func (h *interactiveHandle) DeliverACPNotice(ctx context.Context, text string) error {
	return h.Inject(ctx, text)
}

// Inject sends text to the console over the control descriptor so the
// console delivers it as session/prompt (starting a turn when idle,
// steering when a turn is running, or holding while the person is composing
// a line). Outcomes preserve the three-way ACP contract: nil (confirmed),
// ErrNoTurnRunning (not sent), or ErrDeliveryUnknown (sent, unconfirmed).
func (h *interactiveHandle) Inject(ctx context.Context, text string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("antigravity: Inject: the message is empty")
	}
	select {
	case <-h.done:
		return noTurnRunning("the session has ended")
	case <-ctx.Done():
		return fmt.Errorf("antigravity: Inject: %w", ctx.Err())
	default:
	}

	id := "n-" + strconv.FormatUint(h.noticeSeq.Add(1), 10)
	ch := make(chan noticeOutcome, 1)
	h.noticeMu.Lock()
	h.notices[id] = ch
	h.noticeMu.Unlock()

	if err := h.writeControl(consoleControlLine{Type: "notice", ID: id, Text: text}); err != nil {
		h.noticeMu.Lock()
		delete(h.notices, id)
		h.noticeMu.Unlock()
		return noTurnRunning("the control channel is closed")
	}

	select {
	case out := <-ch:
		switch out.status {
		case "delivered":
			return nil
		case "no_turn":
			return noTurnRunning("no turn accepted the notice")
		case "delivery_unknown":
			return fmt.Errorf("antigravity: Inject: the message was sent and not confirmed in the turn: %w: %s", agent.ErrDeliveryUnknown, out.detail)
		default:
			return fmt.Errorf("antigravity: Inject: the program did not take the message: %s", out.detail)
		}
	case <-ctx.Done():
		h.noticeMu.Lock()
		delete(h.notices, id)
		h.noticeMu.Unlock()
		// The message was already written to the control descriptor; once
		// written, cancelling the caller's wait makes delivery unknown.
		return fmt.Errorf("antigravity: Inject: %w: %w", agent.ErrDeliveryUnknown, ctx.Err())
	}
}

// Stop requests a graceful session/cancel through the console's control
// descriptor, waits up to stopGrace for the console to exit cleanly, then
// delegates to ptycli.Handle.Stop for SIGTERM->grace->SIGKILL escalation.
// Idempotent.
func (h *interactiveHandle) Stop(ctx context.Context) error {
	h.stopOnce.Do(func() {
		_ = h.writeControl(consoleControlLine{Type: "stop"})
		h.closeControl()

		grace := h.p.stopGrace
		if grace <= 0 {
			grace = DefaultStopGrace
		}
		timer := time.NewTimer(grace)
		select {
		case <-h.ptyHandle.InteractiveSession().Done():
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()

		h.stopErr = h.ptyHandle.Stop(ctx)

		waitDone := time.NewTimer(grace)
		select {
		case <-h.done:
		case <-waitDone.C:
		}
		waitDone.Stop()
		select {
		case <-h.ptyEventsDone:
		case <-time.After(time.Second):
		}
	})
	return h.stopErr
}
