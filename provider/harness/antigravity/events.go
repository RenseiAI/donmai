package antigravity

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// mapper turns session/update notifications into agent events. Streamed
// message and thought chunks are joined into whole messages: a message ends
// when an update of another kind arrives, when the message id changes, or
// when the turn ends.
type mapper struct {
	mu sync.Mutex

	text      strings.Builder
	textID    string
	thought   strings.Builder
	thoughtID string

	// messages counts the turn's agent messages; other records any other
	// content (thoughts, tool calls, plans). Together they decide whether
	// the turn's only content is a provider notice.
	messages int
	other    bool
	lastText string

	// guardSignIn removes sign-in links from text before it becomes an
	// event; signIn records that one was removed.
	guardSignIn bool
	signIn      bool

	tools map[string]string // tool call id → tool name
}

func newMapper(guardSignIn bool) *mapper {
	return &mapper{tools: map[string]string{}, guardSignIn: guardSignIn}
}

// update maps one notification. It never blocks.
func (m *mapper) update(n acp.SessionNotification) []agent.Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := n.Update
	switch u.Kind {
	case acp.UpdateAgentMessageChunk:
		out := m.flushThought()
		if u.Chunk.MessageID != m.textID && m.text.Len() > 0 {
			out = append(out, m.flushText()...)
		}
		m.textID = u.Chunk.MessageID
		m.text.WriteString(chunkText(u.Chunk.Content))
		m.watchSignIn(&m.text)
		return out
	case acp.UpdateAgentThoughtChunk:
		m.other = true
		out := m.flushText()
		if u.Chunk.MessageID != m.thoughtID && m.thought.Len() > 0 {
			out = append(out, m.flushThought()...)
		}
		m.thoughtID = u.Chunk.MessageID
		m.thought.WriteString(chunkText(u.Chunk.Content))
		m.watchSignIn(&m.thought)
		return out
	case acp.UpdateToolCall:
		m.other = true
		out := m.flushAll()
		tc := u.ToolCall
		name := toolName(tc.Name, tc.Title, tc.Kind)
		m.tools[tc.ToolCallID] = name
		out = append(out, agent.ToolUseEvent{
			ToolName:  name,
			ToolUseID: tc.ToolCallID,
			Input:     inputMap(tc.RawInput),
			Raw:       u.Raw,
		})
		if tc.Status == acp.ToolCompleted || tc.Status == acp.ToolFailed {
			out = append(out, m.toolResult(tc.ToolCallID, tc.Status, tc.Content, tc.RawOutput, u.Raw))
		}
		return out
	case acp.UpdateToolCallUpdate:
		m.other = true
		out := m.flushAll()
		tu := u.ToolCallUpdate
		if tu.Status == nil || (*tu.Status != acp.ToolCompleted && *tu.Status != acp.ToolFailed) {
			return out
		}
		return append(out, m.toolResult(tu.ToolCallID, *tu.Status, tu.Content, tu.RawOutput, u.Raw))
	case acp.UpdatePlan:
		m.other = true
		out := m.flushAll()
		steps := make([]agent.PlanStep, 0, len(u.Plan.Entries))
		for _, e := range u.Plan.Entries {
			steps = append(steps, agent.PlanStep{Text: e.Content, Status: planStatus(e.Status)})
		}
		return append(out, agent.PlanEvent{ItemID: "plan", Steps: steps, Raw: u.Raw})
	default:
		// Other kinds (user message echoes, available commands, mode,
		// config and session info, usage) carry nothing this adapter
		// reports yet; unknown kinds are counted by the protocol client.
		return nil
	}
}

func (m *mapper) toolResult(id, status string, content []acp.ToolCallContent, rawOutput json.RawMessage, raw json.RawMessage) agent.Event {
	return agent.ToolResultEvent{
		ToolName:  m.tools[id],
		ToolUseID: id,
		Content:   toolContent(content, rawOutput),
		IsError:   status == acp.ToolFailed,
		Raw:       raw,
	}
}

// finish flushes what is buffered at the end of the turn.
func (m *mapper) finish() []agent.Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.flushAll()
}

// turnSummary describes the turn once finish has run.
type turnSummary struct {
	messages int
	other    bool
	last     string
	signIn   bool
}

func (m *mapper) summary() turnSummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	return turnSummary{messages: m.messages, other: m.other, last: m.lastText, signIn: m.signIn}
}

// sawSignIn reports whether a sign-in link has been removed so far.
func (m *mapper) sawSignIn() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.signIn
}

func (m *mapper) flushAll() []agent.Event {
	return append(m.flushThought(), m.flushText()...)
}

func (m *mapper) flushText() []agent.Event {
	if m.text.Len() == 0 {
		return nil
	}
	s := m.guard(m.text.String())
	m.text.Reset()
	m.textID = ""
	m.messages++
	m.lastText = s
	return []agent.Event{agent.AssistantTextEvent{Text: s}}
}

func (m *mapper) flushThought() []agent.Event {
	if m.thought.Len() == 0 {
		return nil
	}
	s := m.guard(m.thought.String())
	m.thought.Reset()
	m.thoughtID = ""
	return []agent.Event{agent.ReasoningEvent{Text: s}}
}

func chunkText(c acp.ContentBlock) string {
	if c.Type == acp.ContentText {
		return c.Text
	}
	return ""
}

func toolName(name, title, kind string) string {
	for _, s := range []string{name, title, kind} {
		if s != "" {
			return s
		}
	}
	return "tool"
}

func inputMap(raw json.RawMessage) map[string]any {
	in := map[string]any{}
	if len(raw) == 0 {
		return in
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil && obj != nil {
		return obj
	}
	var v any
	if err := json.Unmarshal(raw, &v); err == nil {
		in["input"] = v
	}
	return in
}

func toolContent(content []acp.ToolCallContent, rawOutput json.RawMessage) string {
	var b strings.Builder
	for _, c := range content {
		switch c.Type {
		case "content":
			if c.Content != nil && c.Content.Type == acp.ContentText {
				b.WriteString(c.Content.Text)
			}
		case "diff":
			b.WriteString("diff: " + c.Path)
		}
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteString("\n")
		}
	}
	if b.Len() == 0 && len(rawOutput) > 0 {
		return string(rawOutput)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func planStatus(s string) agent.PlanStepStatus {
	switch s {
	case "in_progress":
		return agent.PlanStepInProgress
	case "completed":
		return agent.PlanStepCompleted
	default:
		return agent.PlanStepPending
	}
}

// watchSignIn notices a sign-in link while its message is still streaming,
// so the turn can be ended before the message completes. Only the tail is
// scanned; flush redacts the whole message.
func (m *mapper) watchSignIn(b *strings.Builder) {
	if !m.guardSignIn || m.signIn {
		return
	}
	s := b.String()
	if len(s) > 4096 {
		s = s[len(s)-4096:]
	}
	if _, found := redactSignInLinks(s); found {
		m.signIn = true
	}
}

func (m *mapper) guard(s string) string {
	if !m.guardSignIn {
		return s
	}
	out, found := redactSignInLinks(s)
	if found {
		m.signIn = true
	}
	return out
}

// SignInLinkPlaceholder replaces a sign-in link removed from the program's
// text.
const SignInLinkPlaceholder = "[sign-in link removed]"

// signInLinkMarkers are query parameters of an authorization request. A
// link carrying two or more of them is treated as sign-in material.
var signInLinkMarkers = []string{"client_id=", "redirect_uri=", "response_type=", "code_challenge=", "scope="}

// redactSignInLinks replaces every whitespace-separated word carrying two
// or more authorization parameters with SignInLinkPlaceholder.
func redactSignInLinks(s string) (string, bool) {
	found := false
	var b strings.Builder
	i := 0
	for i < len(s) {
		j := i
		for j < len(s) && !isSpace(s[j]) {
			j++
		}
		word := s[i:j]
		if word != "" && isSignInLink(word) {
			b.WriteString(SignInLinkPlaceholder)
			found = true
		} else {
			b.WriteString(word)
		}
		k := j
		for k < len(s) && isSpace(s[k]) {
			k++
		}
		b.WriteString(s[j:k])
		i = k
	}
	return b.String(), found
}

func isSignInLink(word string) bool {
	lower := strings.ToLower(word)
	n := 0
	for _, marker := range signInLinkMarkers {
		if strings.Contains(lower, marker) {
			n++
		}
	}
	return n >= 2
}

func isSpace(c byte) bool { return c == ' ' || c == '\n' || c == '\t' || c == '\r' }
