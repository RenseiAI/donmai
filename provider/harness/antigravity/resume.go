package antigravity

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// Resume reopens the program's session sessionID (the id the session's
// InitEvent carried) in a new program process and runs spec.Prompt as its
// next turn. The process is launched exactly as Spawn launches one: the same
// installed program, the same environment rules and the same login type, so
// a resume never changes which sign-in the program uses and nothing here
// chooses between sign-ins.
//
// The session is reopened with session/resume when initialize advertises
// it, else with session/load. History session/load replays before it
// answers is not projected as events of the new turn. A program that
// advertises neither fails Resume with an error wrapping agent.ErrUnsupported
// (and agent.ErrSpawnFailed); a new session is never started in its place.
// A session id the program does not know fails with agent.ErrSessionNotFound.
// A session whose program answered initialize advertising neither method is
// remembered (resume_memory.go), and its later Resume returns the same
// error without starting the program.
func (p *Provider) Resume(ctx context.Context, sessionID string, spec agent.Spec) (agent.Handle, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("%w: antigravity: Resume needs the program's session id: %w", agent.ErrSpawnFailed, agent.ErrSessionNotFound)
	}
	prepared, err := p.prepare(ctx, spec)
	if err != nil {
		return nil, err
	}
	return p.start(ctx, prepared, sessionID)
}

// prepare runs the checks Spawn and Resume share before anything starts.
func (p *Provider) prepare(ctx context.Context, spec agent.Spec) (agent.Spec, error) {
	if err := ctx.Err(); err != nil {
		return agent.Spec{}, fmt.Errorf("%w: %w", agent.ErrSpawnFailed, err)
	}
	if spec.Interactive != nil {
		return agent.Spec{}, fmt.Errorf("%w: antigravity: interactive sessions run over the protocol, not a terminal; not implemented yet: %w",
			agent.ErrSpawnFailed, agent.ErrUnsupported)
	}
	prepared, err := agent.PrepareHarness(spec, p.Manifest())
	if err != nil {
		return agent.Spec{}, fmt.Errorf("%w: %w", agent.ErrSpawnFailed, err)
	}
	if strings.TrimSpace(prepared.Prompt) == "" {
		return agent.Spec{}, fmt.Errorf("%w: antigravity: the session has no prompt", agent.ErrSpawnFailed)
	}
	return prepared, nil
}

// Session reopening methods, as recorded in the log.
const (
	reopenResume = "session/resume"
	reopenLoad   = "session/load"
)

// openSession creates the session's program session from req: session/new,
// or for a resumed session the reopening method initialize advertised. A
// resumed session is sent the same working directory, MCP servers and
// appended instructions as a new one: the program runs in a new process
// that has none of the old process's MCP connections, and the protocol
// carries the system prompt on every session lifecycle request, so a
// resumed session never runs with less than the session's spec asks for.
func (h *Handle) openSession(ctx context.Context, req acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	ir, _ := h.proc.Agent()
	method, ok := reopenMethod(ir.AgentCapabilities)
	if h.resumeFrom == "" {
		resp, err := h.proc.NewSession(ctx, req)
		if err == nil && !ok {
			h.p.noReopen.remember(resp.SessionID)
		}
		return resp, err
	}
	if !ok {
		h.p.noReopen.remember(h.resumeFrom)
		return acp.NewSessionResponse{}, errNoReopenMethod()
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
	var err error
	if method == reopenResume {
		resp, err = h.proc.ResumeSession(ctx, reopen)
	} else {
		resp, err = h.proc.LoadSession(ctx, reopen)
	}
	var r *acp.RPCError
	if errors.As(err, &r) && r.Code == acp.CodeResourceNotFound {
		return acp.NewSessionResponse{}, fmt.Errorf("%s failed with code %d: %w", method, r.Code, agent.ErrSessionNotFound)
	}
	if err != nil {
		return acp.NewSessionResponse{}, err
	}
	h.logger.Info("antigravity: session reopened", "method", method)
	return acp.NewSessionResponse{SessionID: h.resumeFrom, SessionState: resp.SessionState}, nil
}

// errNoReopenMethod is the refusal of a Resume whose program advertises
// neither reopening method, whether its initialize answer was just read or
// remembered from the launch that opened the session (resume_memory.go).
func errNoReopenMethod() error {
	return fmt.Errorf("the program advertises neither %s nor %s, so the session cannot be resumed; no new session was started in its place: %w",
		reopenResume, reopenLoad, agent.ErrUnsupported)
}

// openSessionFailed is how start reports a session that could not be opened
// or reopened for a reason other than a typed condition.
func openSessionFailed(err error) error {
	return fmt.Errorf("%w: antigravity: open session: %w", agent.ErrSpawnFailed, safeError(err))
}

// reopenMethod picks how a stored session is reopened from what the program
// advertised: session/resume first (it replays nothing), then session/load.
func reopenMethod(caps acp.AgentCapabilities) (string, bool) {
	switch {
	case caps.CanResume():
		return reopenResume, true
	case caps.LoadSession:
		return reopenLoad, true
	default:
		return "", false
	}
}
