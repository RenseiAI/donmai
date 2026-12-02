package antigravity

import (
	"encoding/json"
	"strings"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// subagents projects the program's own sub-agents, read-only. The adapter
// advertises the protocol's subagents capability, so the program may
// announce each child session it delegates to (subagent_update, sent on the
// parent session) and reference it from the delegating tool call (a
// "session" content item). Only that marking counts: a tool call is a
// sub-agent call when its content references a session the program
// announced as a child of the session the call belongs to. Titles, kinds
// and text never decide it.
//
// The delegating call becomes a SubagentEvent (started, then completed or
// failed with the call). A child's own tool calls become tool events whose
// ParentToolUseID is the delegating call's id. The protocol scopes a tool
// call's id to its session, so a child may repeat its parent's ids: every
// id of a child's call is emitted namespaced, as the child's escaped
// session id, "/", then the program's id (see eventID), and parent ids name the
// delegating call by that emitted id. The root session's ids are emitted
// as the program sent them; a child the program has not
// yet referenced from a tool call has no known parent, and its updates are
// not projected (no parent is invented). Children's messages, thoughts and
// plans are not projected, and never join the parent's text. The adapter
// sends nothing for a child session and never starts one.
type subagents struct {
	// parent maps an announced child session to the session that announced
	// it. The first announcement wins; later ones only patch labels.
	parent map[string]string
	// delegation maps a child session to the id of the latest tool call
	// that referenced it.
	delegation map[string]string
	// calls are the delegating tool calls, by session and tool call id.
	calls map[callKey]*subagentCall
	// tools names the children's tool calls, by session and tool call id.
	tools map[callKey]string
}

type callKey struct{ session, id string }

type subagentCall struct {
	name  string
	child string
	ended bool
}

func newSubagents() *subagents {
	return &subagents{
		parent:     map[string]string{},
		delegation: map[string]string{},
		calls:      map[callKey]*subagentCall{},
		tools:      map[callKey]string{},
	}
}

// announce records a child session the program announced on session, the
// root session or an already announced descendant (the caller checks). A
// child that names the root or the announcing session is refused.
func (s *subagents) announce(root, session string, u *acp.SubagentUpdate) {
	if u == nil || u.SessionID == "" || u.SessionID == session || u.SessionID == root {
		return
	}
	if _, known := s.parent[u.SessionID]; known {
		return
	}
	s.parent[u.SessionID] = session
}

func (s *subagents) isChild(session string) bool {
	_, ok := s.parent[session]
	return ok
}

// eventID is the id a tool call of session is emitted with: the program's
// id for the root session, and for a child the child's session id with "%"
// and "/" percent-escaped, then "/", then the program's id unchanged. The
// child part holds no "/", so two children's calls never share an id.
func (s *subagents) eventID(session, id string) string {
	if s.isChild(session) {
		return childIDEscaper.Replace(session) + "/" + id
	}
	return id
}

var childIDEscaper = strings.NewReplacer("%", "%25", "/", "%2F")

// call returns the sub-agent lifecycle events of one tool call update in
// session: started when its content first references an announced child of
// session, ended (completed or failed) when the call ends. The caller emits
// started after the tool use and ended after the tool result.
func (s *subagents) call(session, id, name string, status *string, content []acp.ToolCallContent, raw any) (started, ended []agent.Event) {
	key := callKey{session, id}
	c := s.calls[key]
	if c == nil {
		child := s.referencedChild(session, content)
		if child == "" {
			return nil, nil
		}
		c = &subagentCall{name: name, child: child}
		s.calls[key] = c
		s.delegation[child] = s.eventID(session, id)
		started = []agent.Event{agent.SubagentEvent{ToolName: name, ToolUseID: s.eventID(session, id), Phase: agent.SubagentStarted, ChildSessionID: child, Raw: raw}}
	}
	if status != nil && !c.ended && (*status == acp.ToolCompleted || *status == acp.ToolFailed) {
		c.ended = true
		phase := agent.SubagentCompleted
		if *status == acp.ToolFailed {
			phase = agent.SubagentFailed
		}
		ended = []agent.Event{agent.SubagentEvent{ToolName: c.name, ToolUseID: s.eventID(session, id), Phase: phase, ChildSessionID: c.child, Raw: raw}}
	}
	return started, ended
}

func (s *subagents) referencedChild(session string, content []acp.ToolCallContent) string {
	for _, c := range content {
		if c.Type == acp.ToolContentSession && c.SessionID != "" && s.parent[c.SessionID] == session {
			return c.SessionID
		}
	}
	return ""
}

// childUpdate maps one update of a child session: its tool calls, with the
// delegating call as parent, and its own delegations. Nothing is projected
// for a child no tool call has referenced yet, or for other kinds.
func (m *mapper) childUpdate(n acp.SessionNotification) []agent.Event {
	parent := m.subs.delegation[n.SessionID]
	if parent == "" {
		return nil
	}
	u := n.Update
	switch u.Kind {
	case acp.UpdateToolCall:
		tc := u.ToolCall
		name := m.guard(toolName(tc.Name, tc.Title, tc.Kind))
		m.subs.tools[callKey{n.SessionID, tc.ToolCallID}] = name
		status := tc.Status
		started, ended := m.subs.call(n.SessionID, tc.ToolCallID, name, &status, tc.Content, m.raw(u.Raw))
		out := []agent.Event{agent.ToolUseEvent{
			ToolName: name, ToolUseID: m.subs.eventID(n.SessionID, tc.ToolCallID), ParentToolUseID: parent,
			Input: inputMap(tc.RawInput), Raw: m.raw(u.Raw),
		}}
		out = append(out, started...)
		if tc.Status == acp.ToolCompleted || tc.Status == acp.ToolFailed {
			out = append(out, m.childResult(n.SessionID, parent, tc.ToolCallID, tc.Status, tc.Content, tc.RawOutput, u.Raw))
		}
		return append(out, ended...)
	case acp.UpdateToolCallUpdate:
		tu := u.ToolCallUpdate
		name := m.subs.tools[callKey{n.SessionID, tu.ToolCallID}]
		out, ended := m.subs.call(n.SessionID, tu.ToolCallID, name, tu.Status, tu.Content, m.raw(u.Raw))
		if tu.Status != nil && (*tu.Status == acp.ToolCompleted || *tu.Status == acp.ToolFailed) {
			out = append(out, m.childResult(n.SessionID, parent, tu.ToolCallID, *tu.Status, tu.Content, tu.RawOutput, u.Raw))
		}
		return append(out, ended...)
	default:
		return nil
	}
}

func (m *mapper) childResult(session, parent, id, status string, content []acp.ToolCallContent, rawOutput, raw json.RawMessage) agent.Event {
	return agent.ToolResultEvent{
		ToolName:        m.subs.tools[callKey{session, id}],
		ToolUseID:       m.subs.eventID(session, id),
		ParentToolUseID: parent,
		Content:         toolContent(content, rawOutput),
		IsError:         status == acp.ToolFailed,
		Raw:             m.raw(raw),
	}
}
