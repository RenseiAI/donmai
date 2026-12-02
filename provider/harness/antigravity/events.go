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

	// turnText is every agent message of the turn, kept for refusal
	// detection and the result message.
	turnText strings.Builder
	lastText string

	tools map[string]string // tool call id → tool name
}

func newMapper() *mapper { return &mapper{tools: map[string]string{}} }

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
		return out
	case acp.UpdateAgentThoughtChunk:
		out := m.flushText()
		if u.Chunk.MessageID != m.thoughtID && m.thought.Len() > 0 {
			out = append(out, m.flushThought()...)
		}
		m.thoughtID = u.Chunk.MessageID
		m.thought.WriteString(chunkText(u.Chunk.Content))
		return out
	case acp.UpdateToolCall:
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
		out := m.flushAll()
		tu := u.ToolCallUpdate
		if tu.Status == nil || (*tu.Status != acp.ToolCompleted && *tu.Status != acp.ToolFailed) {
			return out
		}
		return append(out, m.toolResult(tu.ToolCallID, *tu.Status, tu.Content, tu.RawOutput, u.Raw))
	case acp.UpdatePlan:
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

// turnMessages returns every agent message of the turn and the last one.
func (m *mapper) turnMessages() (all, last string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.turnText.String() + m.text.String(), m.lastText
}

func (m *mapper) flushAll() []agent.Event {
	return append(m.flushThought(), m.flushText()...)
}

func (m *mapper) flushText() []agent.Event {
	if m.text.Len() == 0 {
		return nil
	}
	s := m.text.String()
	m.text.Reset()
	m.textID = ""
	m.turnText.WriteString(s)
	m.turnText.WriteString("\n")
	m.lastText = s
	return []agent.Event{agent.AssistantTextEvent{Text: s}}
}

func (m *mapper) flushThought() []agent.Event {
	if m.thought.Len() == 0 {
		return nil
	}
	s := m.thought.String()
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
