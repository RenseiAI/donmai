package antigravity

import (
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/RenseiAI/donmai/attachwire/sanitize"
	"github.com/RenseiAI/donmai/provider/acp"
)

const (
	consolePromptPrefix = "> "
	maxInlineLabelRunes = 512
	maxToolResultRunes  = 160
	maxSignInWordHold   = 4096
)

// consoleRenderer formats ACP updates, fixed notices and the interactive
// prompt onto the PTY. Every byte of program-originated text passes through
// the escape-sequence sanitizer (and, on host sign-in, through
// redactSignInLinks) before it is written to the PTY.
type consoleRenderer struct {
	mu          sync.Mutex
	out         io.Writer
	rawMode     bool
	guardSignIn bool

	// san is the stateful streaming escape-sequence sanitizer used for
	// streamed assistant text.
	san *sanitize.Sanitizer

	// wordBuf buffers a trailing partial non-whitespace word while streaming
	// assistant text on host sign-in so an authorization link split across
	// chunks is still caught by redactSignInLinks before reaching the PTY.
	wordBuf strings.Builder

	// streaming tracks whether assistant text is mid-line so the next block
	// (tool call, plan, prompt) starts on a fresh line.
	streaming bool
	// promptDrawn tracks whether the idle input prompt is currently visible.
	promptDrawn bool
	// historyMsgID and historyRole track the active replayed history block.
	historyRole string
	historyBuf  strings.Builder
}

func newConsoleRenderer(out io.Writer, rawMode, guardSignIn bool) *consoleRenderer {
	return &consoleRenderer{
		out:         out,
		rawMode:     rawMode,
		guardSignIn: guardSignIn,
		san:         sanitize.NewWithOptions(sanitize.Options{StripHyperlinks: true}),
	}
}

// sanitizeProgramText strips unsafe terminal escape sequences from program
// text using attachwire/sanitize (strip hyperlinks enabled), strips any
// remaining CSI/ESC control sequences so program output cannot alter cursor
// or screen state in the line-oriented console, and when guardSignIn is set,
// replaces authorization links with SignInLinkPlaceholder.
func sanitizeProgramText(s string, guardSignIn bool) string {
	if guardSignIn {
		s, _ = redactSignInLinks(s)
	}
	san := sanitize.NewWithOptions(sanitize.Options{StripHyperlinks: true})
	cleaned := string(san.Write([]byte(s)))
	return stripEscSequences(cleaned)
}

// stripEscSequences removes remaining 7-bit ESC/CSI sequences from sanitized
// program text so program output cannot invoke cursor moves, alt-screen
// switches, or SGR mutations on the console's own prompt.
func stripEscSequences(s string) string {
	if !strings.ContainsRune(s, 0x1b) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != 0x1b {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+1 >= len(s) {
			break
		}
		switch s[i+1] {
		case '[': // CSI: ESC [ params intermediates final (0x40-0x7E)
			j := i + 2
			for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
				j++
			}
			if j < len(s) {
				j++
			}
			i = j
		case ']', 'P', 'X', '^', '_': // String sequences until BEL or ST
			j := i + 2
			for j < len(s) {
				if s[j] == 0x07 {
					j++
					break
				}
				if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
					j += 2
					break
				}
				j++
			}
			i = j
		default: // Two-byte escape
			i += 2
		}
	}
	return b.String()
}

// sanitizeInlineLabel sanitizes program text for a single-line console
// marker (tool call name, result summary, plan entry, sub-agent marker or
// permission prompt): escape sequences and control characters are removed so
// program text cannot break layout or inject terminal commands.
func sanitizeInlineLabel(s string, guardSignIn bool, maxRunes int) string {
	cleaned := sanitizeProgramText(s, guardSignIn)
	// Collapse line breaks to spaces before UIString removes controls so
	// multi-line fields remain readable on one line.
	cleaned = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' {
			return ' '
		}
		return r
	}, cleaned)
	cleaned = sanitize.UIString(cleaned, maxRunes)
	return strings.TrimSpace(cleaned)
}

func (r *consoleRenderer) writeRaw(s string) {
	if r.out == nil || s == "" {
		return
	}
	if r.rawMode {
		// In raw mode ONLCR may be disabled; emit CRLF for bare LF.
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\n", "\r\n")
	}
	_, _ = io.WriteString(r.out, s)
}

func (r *consoleRenderer) clearPromptLocked() {
	if r.promptDrawn {
		r.writeRaw("\r\x1b[2K")
		r.promptDrawn = false
	}
}

func (r *consoleRenderer) ensureLineBreakLocked() {
	if r.streaming {
		r.flushStreamLocked()
		r.writeRaw("\n")
		r.streaming = false
	}
}

// couldBeSignInLink reports whether a trailing partial word might become an
// authorization URL when more chunks arrive. Holding only URL-like partial
// words lets ordinary streamed text appear immediately while still catching
// sign-in links split across chunks.
func couldBeSignInLink(word string) bool {
	if word == "" {
		return false
	}
	lower := strings.ToLower(word)
	if strings.ContainsAny(lower, ":/?%") {
		return true
	}
	const schemePrefix = "https"
	return len(lower) <= len(schemePrefix) && schemePrefix[:len(lower)] == lower
}

// writeStreamChunk writes one streamed assistant text chunk through the
// sanitizer (and sign-in word buffer on host sign-in).
func (r *consoleRenderer) writeStreamChunk(text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if text == "" {
		return
	}
	r.clearPromptLocked()
	r.streaming = true
	if !r.guardSignIn {
		r.writeSanitizedStreamLocked(text)
		return
	}
	r.wordBuf.WriteString(text)
	buf := r.wordBuf.String()
	// Flush everything up through the last whitespace byte, holding only a
	// trailing partial word that could become a sign-in link.
	lastSpace := strings.LastIndexAny(buf, " \t\r\n")
	if lastSpace >= 0 {
		ready := buf[:lastSpace+1]
		rest := buf[lastSpace+1:]
		if !couldBeSignInLink(rest) {
			ready = buf
			rest = ""
		}
		r.wordBuf.Reset()
		r.wordBuf.WriteString(rest)
		guarded, _ := redactSignInLinks(ready)
		r.writeSanitizedStreamLocked(guarded)
		return
	}
	if !couldBeSignInLink(buf) || r.wordBuf.Len() >= maxSignInWordHold {
		guarded, _ := redactSignInLinks(buf)
		r.wordBuf.Reset()
		r.writeSanitizedStreamLocked(guarded)
	}
}

func (r *consoleRenderer) writeSanitizedStreamLocked(text string) {
	clean := r.san.Write([]byte(text))
	if len(clean) == 0 {
		return
	}
	r.writeRaw(stripEscSequences(string(clean)))
}

func (r *consoleRenderer) flushStreamLocked() {
	if r.wordBuf.Len() > 0 {
		buf := r.wordBuf.String()
		r.wordBuf.Reset()
		if r.guardSignIn {
			buf, _ = redactSignInLinks(buf)
		}
		r.writeSanitizedStreamLocked(buf)
	}
	r.san.Reset()
}

// flushStream completes any pending streamed assistant output and starts a
// fresh line.
func (r *consoleRenderer) flushStream() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureLineBreakLocked()
}

// writeLine prints one console-authored status or instruction line.
func (r *consoleRenderer) writeLine(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearPromptLocked()
	r.ensureLineBreakLocked()
	r.writeRaw(line + "\n")
}

// drawPrompt renders the editable prompt line with cursor positioning.
func (r *consoleRenderer) drawPrompt(text string, cursor int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureLineBreakLocked()
	r.writeRaw("\r\x1b[2K" + consolePromptPrefix + text)
	runes := []rune(text)
	if tail := len(runes) - cursor; tail > 0 {
		r.writeRaw(fmt.Sprintf("\x1b[%dD", tail))
	}
	r.promptDrawn = true
}

// commitPromptLine finishes the submitted prompt line on screen before the
// turn runs.
func (r *consoleRenderer) commitPromptLine(text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writeRaw("\r\x1b[2K" + consolePromptPrefix + text + "\n")
	r.promptDrawn = false
}

// drawApprovalPrompt writes an attended permission prompt on a fresh line.
func (r *consoleRenderer) drawApprovalPrompt(label string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearPromptLocked()
	r.ensureLineBreakLocked()
	safe := sanitizeInlineLabel(label, r.guardSignIn, maxInlineLabelRunes)
	if safe == "" {
		safe = "tool call"
	}
	r.writeRaw(fmt.Sprintf("[permission] Allow %s? [y/N]: ", safe))
	r.promptDrawn = false
}

// renderToolCall renders a compact one-line tool invocation marker.
func (r *consoleRenderer) renderToolCall(name, status string, isHistory bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearPromptLocked()
	r.ensureLineBreakLocked()
	safeName := sanitizeInlineLabel(name, r.guardSignIn, maxInlineLabelRunes)
	safeStatus := sanitizeInlineLabel(status, false, 64)
	if safeName == "" {
		safeName = "tool"
	}
	prefix := ""
	if isHistory {
		prefix = "[history] "
	}
	if safeStatus != "" {
		r.writeRaw(fmt.Sprintf("%s[tool] %s (%s)\n", prefix, safeName, safeStatus))
		return
	}
	r.writeRaw(fmt.Sprintf("%s[tool] %s\n", prefix, safeName))
}

// renderToolResult renders a compact one-line tool result summary.
func (r *consoleRenderer) renderToolResult(name string, isErr bool, summary string, isHistory bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearPromptLocked()
	r.ensureLineBreakLocked()
	safeName := sanitizeInlineLabel(name, r.guardSignIn, maxInlineLabelRunes)
	if safeName == "" {
		safeName = "tool"
	}
	safeSummary := sanitizeInlineLabel(summary, r.guardSignIn, maxToolResultRunes)
	outcome := "ok"
	if isErr {
		outcome = "error"
	}
	prefix := ""
	if isHistory {
		prefix = "[history] "
	}
	if safeSummary != "" {
		r.writeRaw(fmt.Sprintf("%s[tool] %s: %s — %s\n", prefix, safeName, outcome, safeSummary))
		return
	}
	r.writeRaw(fmt.Sprintf("%s[tool] %s: %s\n", prefix, safeName, outcome))
}

// renderPlan renders compact plan entries.
func (r *consoleRenderer) renderPlan(entries []acp.PlanEntry, isHistory bool) {
	if len(entries) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearPromptLocked()
	r.ensureLineBreakLocked()
	prefix := ""
	if isHistory {
		prefix = "[history] "
	}
	for _, e := range entries {
		safeText := sanitizeInlineLabel(e.Content, r.guardSignIn, maxInlineLabelRunes)
		safeStatus := sanitizeInlineLabel(string(planStatus(e.Status)), false, 32)
		r.writeRaw(fmt.Sprintf("%s[plan] [%s] %s\n", prefix, safeStatus, safeText))
	}
}

// renderSubagent renders a compact sub-agent lifecycle marker.
func (r *consoleRenderer) renderSubagent(name, state string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearPromptLocked()
	r.ensureLineBreakLocked()
	safeName := sanitizeInlineLabel(name, r.guardSignIn, maxInlineLabelRunes)
	safeState := sanitizeInlineLabel(state, false, 32)
	if safeName == "" {
		safeName = "subagent"
	}
	r.writeRaw(fmt.Sprintf("[subagent] %s (%s)\n", safeName, safeState))
}

// renderHistoryUpdate buffers and renders replayed session/load history
// updates, clearly marked with [history]. It never emits agent events.
func (r *consoleRenderer) renderHistoryUpdate(n acp.SessionNotification) {
	u := n.Update
	switch u.Kind {
	case acp.UpdateUserMessageChunk:
		r.appendHistoryChunk("user", chunkText(u.Chunk.Content))
	case acp.UpdateAgentMessageChunk:
		r.appendHistoryChunk("assistant", chunkText(u.Chunk.Content))
	case acp.UpdateToolCall:
		r.flushHistory()
		if u.ToolCall != nil {
			r.renderToolCall(toolName(u.ToolCall.Name, u.ToolCall.Title, u.ToolCall.Kind), u.ToolCall.Status, true)
		}
	case acp.UpdatePlan:
		r.flushHistory()
		if u.Plan != nil {
			r.renderPlan(u.Plan.Entries, true)
		}
	}
}

func (r *consoleRenderer) appendHistoryChunk(role, text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.historyRole != "" && r.historyRole != role {
		r.flushHistoryLocked()
	}
	r.historyRole = role
	r.historyBuf.WriteString(text)
}

func (r *consoleRenderer) flushHistory() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushHistoryLocked()
}

func (r *consoleRenderer) flushHistoryLocked() {
	if r.historyRole == "" || r.historyBuf.Len() == 0 {
		r.historyRole = ""
		r.historyBuf.Reset()
		return
	}
	raw := r.historyBuf.String()
	role := r.historyRole
	r.historyRole = ""
	r.historyBuf.Reset()
	cleaned := sanitizeProgramText(raw, r.guardSignIn)
	cleaned = strings.TrimRight(cleaned, "\r\n")
	for _, line := range strings.Split(cleaned, "\n") {
		line = strings.TrimRight(line, "\r")
		if role == "user" {
			r.writeRaw("[history] > " + line + "\n")
		} else {
			r.writeRaw("[history] " + line + "\n")
		}
	}
}
