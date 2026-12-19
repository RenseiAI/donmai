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

	// guardSignIn replaces authorization links in the program's text
	// before it becomes an event.
	guardSignIn bool

	tools map[string]string // tool call id → tool name

	subs *subagents
	cost costMeter

	// root is the session session/new created. Only its own updates feed
	// the turn's text, final message and cost; until it is known, and for
	// a session that is neither it nor an announced descendant, updates
	// are dropped and counted in foreign.
	root    string
	rootSet bool
	foreign int
}

// setRoot names the session's root session id.
func (m *mapper) setRoot(id string) {
	m.mu.Lock()
	m.root, m.rootSet = id, true
	m.mu.Unlock()
}

// dropped reports how many updates came from neither the root session nor
// an announced descendant, and how many cost reports were malformed.
func (m *mapper) dropped() (foreign, malformedCost int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.foreign, m.cost.malformed
}

func newMapper(guardSignIn bool) *mapper {
	return &mapper{tools: map[string]string{}, guardSignIn: guardSignIn, subs: newSubagents()}
}

// update maps one notification. It never blocks.
func (m *mapper) update(n acp.SessionNotification) []agent.Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := n.Update
	root := m.rootSet && n.SessionID == m.root
	child := m.rootSet && m.subs.isChild(n.SessionID)
	if !root && !child {
		m.foreign++
		return nil
	}
	if u.Kind == acp.UpdateSubagent {
		m.subs.announce(m.root, n.SessionID, u.Subagent)
		return nil
	}
	if child {
		// A sub-agent's work is other content of the turn; it never joins
		// the parent's messages.
		m.other = true
		return m.childUpdate(n)
	}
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
		m.other = true
		out := m.flushText()
		if u.Chunk.MessageID != m.thoughtID && m.thought.Len() > 0 {
			out = append(out, m.flushThought()...)
		}
		m.thoughtID = u.Chunk.MessageID
		m.thought.WriteString(chunkText(u.Chunk.Content))
		return out
	case acp.UpdateToolCall:
		m.other = true
		out := m.flushAll()
		tc := u.ToolCall
		name := m.guard(toolName(tc.Name, tc.Title, tc.Kind))
		m.tools[tc.ToolCallID] = name
		status := tc.Status
		started, ended := m.subs.call(n.SessionID, tc.ToolCallID, name, &status, tc.Content, m.raw(u.Raw))
		out = append(out, agent.ToolUseEvent{
			ToolName:  name,
			ToolUseID: tc.ToolCallID,
			Input:     inputMap(tc.RawInput),
			Raw:       m.raw(u.Raw),
		})
		out = append(out, started...)
		if tc.Status == acp.ToolCompleted || tc.Status == acp.ToolFailed {
			out = append(out, m.toolResult(tc.ToolCallID, tc.Status, tc.Content, tc.RawOutput, u.Raw))
		}
		return append(out, ended...)
	case acp.UpdateToolCallUpdate:
		m.other = true
		out := m.flushAll()
		tu := u.ToolCallUpdate
		started, ended := m.subs.call(n.SessionID, tu.ToolCallID, m.tools[tu.ToolCallID], tu.Status, tu.Content, m.raw(u.Raw))
		out = append(out, started...)
		if tu.Status == nil || (*tu.Status != acp.ToolCompleted && *tu.Status != acp.ToolFailed) {
			return out
		}
		out = append(out, m.toolResult(tu.ToolCallID, *tu.Status, tu.Content, tu.RawOutput, u.Raw))
		return append(out, ended...)
	case acp.UpdatePlan:
		m.other = true
		out := m.flushAll()
		steps := make([]agent.PlanStep, 0, len(u.Plan.Entries))
		for _, e := range u.Plan.Entries {
			steps = append(steps, agent.PlanStep{Text: m.guard(e.Content), Status: planStatus(e.Status)})
		}
		return append(out, agent.PlanEvent{ItemID: "plan", Steps: steps, Raw: m.raw(u.Raw)})
	case acp.UpdateUsage:
		m.cost.observe(u.Usage)
		return nil
	default:
		// Other kinds (user message echoes, available commands, mode,
		// config and session info) carry nothing this adapter reports
		// yet; unknown kinds are counted by the protocol client.
		return nil
	}
}

func (m *mapper) toolResult(id, status string, content []acp.ToolCallContent, rawOutput json.RawMessage, raw json.RawMessage) agent.Event {
	return agent.ToolResultEvent{
		ToolName:  m.tools[id],
		ToolUseID: id,
		Content:   toolContent(content, rawOutput),
		IsError:   status == acp.ToolFailed,
		Raw:       m.raw(raw),
	}
}

// finish flushes what is buffered at the end of the turn.
func (m *mapper) finish() []agent.Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.flushAll()
}

// beginTurn resets per-turn notice-classification counters before starting
// a new turn in a multi-turn interactive session. Root session identity,
// sub-agent tracking, tool names and cumulative cost stay intact.
func (m *mapper) beginTurn() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.messages = 0
	m.other = false
	m.lastText = ""
}

// costUSD returns a copy of the latest valid cumulative USD cost reported
// by the root session, or nil when unknown.
func (m *mapper) costUSD() *float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cost.usd == nil {
		return nil
	}
	v := *m.cost.usd
	return &v
}

// turnSummary describes the turn once finish has run.
type turnSummary struct {
	messages int
	other    bool
	last     string
}

// accounting sets the terminal event's observed cost and returns the
// session's usage accounting record.
func (m *mapper) accounting(terminal *agent.ResultEvent) agent.UsageAccounting {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cost.apply(terminal)
}

func (m *mapper) summary() turnSummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	return turnSummary{messages: m.messages, other: m.other, last: m.lastText}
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

// raw returns the protocol payload to attach to an event. Under the
// sign-in guard it is omitted: it holds the program's text before the
// guard replaced links in it.
func (m *mapper) raw(r json.RawMessage) any {
	if m.guardSignIn || len(r) == 0 {
		return nil
	}
	return r
}

func (m *mapper) guard(s string) string {
	if !m.guardSignIn {
		return s
	}
	out, _ := redactSignInLinks(s)
	return out
}

// SignInLinkPlaceholder replaces an authorization link in the program's
// text on host sign-in.
const SignInLinkPlaceholder = "[sign-in link removed]"

// authorizationParams are query parameters of an authorization request. A
// word carrying two or more of them, plain or URL-encoded, is an
// authorization link.
var authorizationParams = []string{"client_id", "redirect_uri", "response_type", "code_challenge", "scope"}

// deviceParams mark a device-style sign-in link: one of them as a query
// parameter is enough.
var deviceParams = []string{"user_code", "code"}

// redactSignInLinks replaces every whitespace-separated word that is an
// authorization link with SignInLinkPlaceholder. A link with a single
// authorization parameter that is not a device code stays.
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
	// Decode the separators a URL-encoded link carries.
	for _, r := range [][2]string{{"%3d", "="}, {"%26", "&"}, {"%3f", "?"}} {
		lower = strings.ReplaceAll(lower, r[0], r[1])
	}
	q := strings.IndexByte(lower, '?')
	if q < 0 {
		return false
	}
	params := map[string]bool{}
	for _, kv := range strings.FieldsFunc(lower[q+1:], func(r rune) bool { return r == '&' || r == '?' }) {
		name, _, ok := strings.Cut(kv, "=")
		if ok {
			params[name] = true
		}
	}
	n := 0
	for _, p := range authorizationParams {
		if params[p] {
			n++
		}
	}
	if n >= 2 {
		return true
	}
	for _, p := range deviceParams {
		if params[p] {
			return true
		}
	}
	return false
}

func isSpace(c byte) bool { return c == ' ' || c == '\n' || c == '\t' || c == '\r' }
