package clijsonl

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/agent/present"
)

// rawJSONLEnvelope is the discriminator-only decode used to dispatch
// to a typed mapper. The Claude CLI stream-json events all carry a
// top-level `type` field; specific subtypes refine the variant
// (system.subtype = "init" → InitEvent, system.subtype = "*" →
// SystemEvent, etc.).
type rawJSONLEnvelope struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype,omitempty"`
}

// rawAssistantEnvelope captures the fields needed to translate an
// `assistant` stream-json line into one or more agent.Event values.
//
// The CLI shape (verified empirically against claude 2.1.126):
//
//	{
//	  "type": "assistant",
//	  "session_id": "...",
//	  "message": {
//	    "content": [
//	       { "type": "text", "text": "..." },
//	       { "type": "tool_use", "id": "tu-1", "name": "Bash", "input": {...} }
//	    ],
//	    ...
//	  }
//	}
type rawAssistantEnvelope struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id,omitempty"`
	// ParentToolUseID carries the stream-json `parent_tool_use_id` the
	// CLI emits on messages produced inside a sub-agent: the id of the
	// delegation tool call that started it. Absent on top-level lines.
	ParentToolUseID string `json:"parent_tool_use_id,omitempty"`
	Message         struct {
		ID         string            `json:"id,omitempty"`
		Model      string            `json:"model,omitempty"`
		StopReason string            `json:"stop_reason,omitempty"`
		Content    []rawContentBlock `json:"content"`
		Usage      struct {
			InputTokens              int64            `json:"input_tokens"`
			OutputTokens             int64            `json:"output_tokens"`
			CacheReadInputTokens     int64            `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int64            `json:"cache_creation_input_tokens"`
			CacheCreation            rawCacheCreation `json:"cache_creation"`
		} `json:"usage,omitempty"`
	} `json:"message"`
}

// rawCacheCreation is the usage.cache_creation object: cache writes split
// by lifetime. Their sum equals cache_creation_input_tokens. Absent on
// emitters that predate the split, which leaves both zero.
type rawCacheCreation struct {
	Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
	Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
}

// rawContentBlock is one block inside an assistant or user message.
// We only care about text + tool_use + thinking for assistant messages
// and tool_result for user messages.
type rawContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

// rawUserEnvelope captures user-message lines, which the CLI emits to
// echo back tool results so JSONL consumers can pair tool_use with
// tool_result. Mirrors the legacy TS mapUserMessage handling.
type rawUserEnvelope struct {
	Type string `json:"type"`
	// ParentToolUseID mirrors rawAssistantEnvelope: the delegation tool
	// call id on user-message lines emitted inside a sub-agent.
	ParentToolUseID string `json:"parent_tool_use_id,omitempty"`
	Message         struct {
		Content []rawContentBlock `json:"content"`
	} `json:"message"`
}

// rawSystemEnvelope decodes system messages, including the init
// subtype that carries the session id.
type rawSystemEnvelope struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id,omitempty"`
	Message   string `json:"message,omitempty"`
	Status    string `json:"status,omitempty"`
}

// rawToolProgressEnvelope is the optional progress tick the CLI emits
// for long-running tools. Mirrors the legacy SDK's tool_progress
// shape — port verbatim per F.1.1 §3.1.
type rawToolProgressEnvelope struct {
	Type               string  `json:"type"`
	ToolName           string  `json:"tool_name"`
	ElapsedTimeSeconds float64 `json:"elapsed_time_seconds"`
}

// rawAuthStatusEnvelope mirrors the legacy SDK's auth_status events
// (claude-provider.ts mapSDKMessage auth_status branch). The CLI may
// emit equivalents during plugin-sync / interactive auth flows.
type rawAuthStatusEnvelope struct {
	Type             string `json:"type"`
	IsAuthenticating bool   `json:"isAuthenticating,omitempty"`
	Error            string `json:"error,omitempty"`
}

// rawResultEnvelope captures the terminal result line. The CLI's
// `result` shape is rich; we map the fields we care about into
// agent.ResultEvent:
//
//	{
//	  "type": "result",
//	  "subtype": "success" | "error_during_execution" | "error_max_turns" | ...,
//	  "is_error": false,
//	  "result": "Hi!",
//	  "session_id": "...",
//	  "total_cost_usd": 0.117,
//	  "num_turns": 1,
//	  "usage": {
//	    "input_tokens": 5,
//	    "output_tokens": 8,
//	    "cache_read_input_tokens": 16526,
//	    "cache_creation_input_tokens": 1200,
//	    ...
//	  }
//	}
type rawResultEnvelope struct {
	Type         string   `json:"type"`
	Subtype      string   `json:"subtype"`
	IsError      bool     `json:"is_error"`
	Result       string   `json:"result,omitempty"`
	SessionID    string   `json:"session_id,omitempty"`
	TotalCostUSD *float64 `json:"total_cost_usd"`
	NumTurns     *int     `json:"num_turns"`
	Errors       []struct {
		Message string `json:"message,omitempty"`
	} `json:"errors,omitempty"`
	// Usage follows the Anthropic accounting: input_tokens excludes both
	// cache classes, which ride cache_read_input_tokens (CostData
	// CachedInputTokens) and cache_creation_input_tokens (CostData
	// CacheWriteTokens).
	Usage struct {
		InputTokens              int64            `json:"input_tokens"`
		OutputTokens             int64            `json:"output_tokens"`
		CacheReadInputTokens     int64            `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int64            `json:"cache_creation_input_tokens"`
		CacheCreation            rawCacheCreation `json:"cache_creation"`
	} `json:"usage"`
	// APIError carries the endpoint's structured refusal on failure
	// lines (for example HTTP 429 with a usage-limit code and a reset
	// time). Unknown fields stay ignored; only this shape is read.
	APIError *rawAPIError `json:"error,omitempty"`
}

// rawAPIError is the endpoint's structured refusal on a stream-json
// result line. Only small fixed-shape fields are read — never request
// bodies, headers, or credentials.
type rawAPIError struct {
	Type     string `json:"type,omitempty"`
	Subtype  string `json:"subtype,omitempty"`
	Code     string `json:"code,omitempty"`
	Message  string `json:"message,omitempty"`
	Status   *int   `json:"status,omitempty"`
	ResetsAt any    `json:"resetsAt,omitempty"`
	ResetAt  any    `json:"resetAt,omitempty"`
}

// mapLine decodes one JSONL line and returns the resulting
// agent.Event values. The Claude CLI may produce 0, 1, or N events
// per line:
//
//   - 0 events: stream_event partial-message lines, hook_started /
//     hook_response housekeeping that the runner never consumes,
//     unknown / unhandled types.
//   - 1 event: most types (system.init, system.*, result, error).
//   - N events: assistant / user lines whose `message.content` array
//     fans out into multiple text / tool_use / tool_result events.
//
// Any decode failure becomes a single ErrorEvent so the runner
// observes the parse failure rather than silently dropping it. The
// caller's loop is responsible for whether a parse error is fatal.
//
// This is the verbatim Go port of the legacy TS mapSDKMessage from
// ../donmai-libraries/packages/core/src/providers/claude-provider.ts.
//
// Design note: provider-native projection events carry the original raw line
// in `Raw` so the runner can persist it to <worktree>/.agent/events.jsonl per
// F.1.1 §4 step 9. LlmCallEvent is the deliberate exception: it stays
// metadata/digest-only and never duplicates prompt/completion content.

// delegationToolName reports whether name is one of this adapter's native
// sub-agent delegation tools. The adapter names its own delegation tools
// (matched the same way the runner historically matched them: "Task" and
// "Agent", case-insensitive with MCP-style namespace suffixes); the
// runner keeps no list of tool names and counts the typed SubagentEvent
// the mapper emits instead.
func delegationToolName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "task" || n == "agent" {
		return true
	}
	return strings.HasSuffix(n, "__task") || strings.HasSuffix(n, "__agent")
}

// LineMapper is the stateful stream-json line mapper. It pairs delegation
// tool calls with their results by ToolUseID so a delegation emits the
// typed sub-agent lifecycle (started on the tool_use line, completed or
// failed on the matching tool_result line) alongside the plain tool events.
// It also carries the quota-window names the usage read established so a
// streamed rate-limit event lands on the probe's window id: an
// overage-included event names the model-scoped bucket the probe drew,
// and a streamed event for any other type the probe never rendered stays
// a plain rate-limit marker instead of opening an orphan scoped row.
// The zero value is ready to use; concurrent callers are safe.
type LineMapper struct {
	mu      sync.Mutex
	pending map[string]string // ToolUseID -> delegation tool name
	// scopedNames is the display name of the model-scoped weekly bucket
	// the last usage read drew a row for. RecordUsageLimits sets it
	// from the probe result; mapRateLimitEvent reads it for the
	// overage-included event type.
	scopedNames scopedUsageNames
	// requestedSpeed is the wire speed the harness asked the CLI for
	// (RecordRequestedSpeed); "" when the session asked for none. When set,
	// every result line is preceded by an effective-settings echo of
	// the speed the API reports it served.
	requestedSpeed string
}

// scopedUsageNames records the model-scoped bucket name the usage read
// saw. It mirrors the probe package's names type without importing it:
// the stream driver must stay importable from the probe package's
// consumers.
type scopedUsageNames struct {
	// OverageIncluded is the display name of the model-scoped weekly
	// bucket the last usage read drew a row for.
	OverageIncluded string
}

// MapLine maps one JSONL line, tracking delegation pairs across lines.
// A streamed rate-limit event maps through the quota names Recorded on
// the mapper, so it lands on the probe's window id.
func (m *LineMapper) MapLine(line []byte) []agent.Event {
	events := mapLineWithNames(line, m.scopedNamesFor())
	if m == nil {
		return events
	}
	out := make([]agent.Event, 0, len(events)+1)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending == nil {
		m.pending = make(map[string]string)
	}
	for _, ev := range events {
		// The speed echo goes BEFORE its result: consumers treat the
		// result as the turn's terminal event.
		if e, ok := ev.(agent.ResultEvent); ok {
			raw, _ := e.Raw.(json.RawMessage)
			if echo, ok := speedEcho(m.requestedSpeed, raw); ok {
				out = append(out, echo)
			}
		}
		out = append(out, ev)
		switch e := ev.(type) {
		case agent.ToolUseEvent:
			if e.ToolUseID == "" || !delegationToolName(e.ToolName) {
				continue
			}
			m.pending[e.ToolUseID] = e.ToolName
			out = append(out, agent.SubagentEvent{
				ToolName:  e.ToolName,
				ToolUseID: e.ToolUseID,
				Phase:     agent.SubagentStarted,
				Raw:       e.Raw,
			})
		case agent.ToolResultEvent:
			name, ok := m.pending[e.ToolUseID]
			if e.ToolUseID == "" || !ok {
				continue
			}
			delete(m.pending, e.ToolUseID)
			phase := agent.SubagentCompleted
			if e.IsError {
				phase = agent.SubagentFailed
			}
			if e.ToolName != "" {
				name = e.ToolName
			}
			out = append(out, agent.SubagentEvent{
				ToolName:  name,
				ToolUseID: e.ToolUseID,
				Phase:     phase,
				Raw:       e.Raw,
			})
		}
	}
	return out
}

// RecordRequestedSpeed records the wire speed the harness asked the CLI to
// serve (for example "fast"), so each later result line also yields an
// effective-settings echo of the speed the API reports in usage.speed. An
// empty value clears the record: no echo is emitted.
func (m *LineMapper) RecordRequestedSpeed(speed string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requestedSpeed = speed
}

// speedEcho builds the effective-settings echo for a result line: the speed
// requested against the usage.speed the result reports. The CLI falls back
// to the standard speed without failing the turn, so a mismatch here is
// the only sign a fast session ran at the standard speed. No echo is built
// when no speed was requested or the line carries no usage.speed.
func speedEcho(requested string, raw json.RawMessage) (agent.EffectiveSettingsEvent, bool) {
	if requested == "" || len(raw) == 0 {
		return agent.EffectiveSettingsEvent{}, false
	}
	var r struct {
		Usage struct {
			Speed string `json:"speed"`
		} `json:"usage"`
		FastModeState string `json:"fast_mode_state"`
	}
	if json.Unmarshal(raw, &r) != nil || r.Usage.Speed == "" {
		return agent.EffectiveSettingsEvent{}, false
	}
	return agent.EffectiveSettingsEvent{
		Settings: []agent.EffectiveSetting{agent.NewEffectiveSetting(agent.InstructionSpeed, requested, r.Usage.Speed, agent.EvidenceNativeEcho)},
		Raw:      map[string]any{"usage.speed": r.Usage.Speed, "fast_mode_state": r.FastModeState},
	}, true
}

// scopedNamesFor returns the quota names a rate-limit line maps with.
// The nil mapper keeps the zero names, so an overage-included event
// without a probe stays dropped.
func (m *LineMapper) scopedNamesFor() scopedUsageNames {
	if m == nil {
		return scopedUsageNames{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scopedNames
}

// RecordUsageLimits records the model-scoped bucket name a usage read
// drew a row for, so a later streamed rate-limit event lands on that
// row. An empty name clears the record: the next overage-included
// event stays dropped until a probe names the bucket again.
func (m *LineMapper) RecordUsageLimits(overageIncludedDisplayName string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scopedNames.OverageIncluded = overageIncludedDisplayName
}

// mapLineWithNames is the production entry: it decodes one line with
// the mapper's recorded quota names. Tests pinning lines that never
// carry quota state call it with zero names through mapLine.
func mapLineWithNames(line []byte, names scopedUsageNames) []agent.Event {
	var head rawJSONLEnvelope
	if err := json.Unmarshal(line, &head); err != nil {
		return []agent.Event{agent.ErrorEvent{
			Message: fmt.Sprintf("provider/claude: decode JSONL envelope: %v", err),
			Code:    "decode_envelope",
			Raw:     json.RawMessage(line),
		}}
	}

	switch head.Type {
	case "system":
		return mapSystem(line)
	case "assistant":
		return mapAssistant(line)
	case "user":
		return mapUser(line)
	case "result":
		return mapResult(line)
	case "tool_progress":
		return mapToolProgress(line)
	case "auth_status":
		return mapAuthStatus(line)
	case "stream_event":
		// Partial-message frames: high-frequency, low value as content.
		// Unless the frame carries the endpoint's API error (surfaced as
		// the provider-error observation so the runner can record the
		// structured cause), each delta maps to the content-free
		// stream-progress liveness signal, not to AssistantTextEvent —
		// per-token text events spammed the activity stream. The full
		// message still arrives on the `assistant` line, so the signal
		// loses no content. The runner's stall detector disarms on it:
		// deltas arriving means the model request is alive.
		return mapStreamEvent(line)
	case "rate_limit_event":
		// Map onto the shared quota-window type so the daemon can
		// publish the window. The parsed update rides the event's
		// Usage field; the raw line stays attached for diagnostics.
		// The mapper's recorded probe names decide the overage bucket's
		// window id, so the event lands on the probe's row.
		return mapRateLimitEvent(line, names)
	case "":
		return []agent.Event{agent.ErrorEvent{
			Message: "provider/claude: JSONL line missing top-level type",
			Code:    "missing_type",
			Raw:     json.RawMessage(line),
		}}
	default:
		// Fall-through: surface as a system event with subtype "unknown".
		// Mirrors the legacy mapSDKMessage default branch.
		return []agent.Event{agent.SystemEvent{
			Subtype: "unknown",
			Message: fmt.Sprintf("Unhandled message type: %s", head.Type),
			Raw:     json.RawMessage(line),
		}}
	}
}

// mapLine decodes one line with no recorded probe names: an
// overage-included event stays dropped until a probe names the bucket.
func mapLine(line []byte) []agent.Event {
	return mapLineWithNames(line, scopedUsageNames{})
}

// systemTreatment is how a stream-json system subtype maps.
type systemTreatment int

const (
	systemUnclassified systemTreatment = iota
	// systemLiveness frames carry no reader-facing content (request status,
	// running thinking-token estimates); each maps to the content-free
	// stream-progress signal, never to a row.
	systemLiveness
	// systemNotice frames pass through as a SystemEvent with their subtype.
	systemNotice
)

// systemSubtypes classifies every system subtype the recorded conformance
// corpus (testdata/recorded) contains, plus the documented init frame. The
// corpus test fails on an unclassified subtype, so a Claude Code release that
// adds one is reviewed here rather than rendered raw.
var systemSubtypes = map[string]systemTreatment{
	"init":              systemNotice, // mapped to InitEvent before classification
	"status":            systemLiveness,
	"thinking_tokens":   systemLiveness,
	"task_started":      systemNotice,
	"task_notification": systemNotice,
	"compact_boundary":  systemNotice,
	"hook_started":      systemNotice,
	"hook_response":     systemNotice,
	"informational":     systemNotice,
}

func mapSystem(line []byte) []agent.Event {
	var s rawSystemEnvelope
	if err := json.Unmarshal(line, &s); err != nil {
		return []agent.Event{agent.ErrorEvent{
			Message: fmt.Sprintf("provider/claude: decode system event: %v", err),
			Code:    "decode_system",
			Raw:     json.RawMessage(line),
		}}
	}
	if s.Subtype == "init" {
		return []agent.Event{agent.InitEvent{
			SessionID: s.SessionID,
			Raw:       json.RawMessage(line),
		}}
	}
	if systemSubtypes[s.Subtype] == systemLiveness {
		return []agent.Event{agent.StreamProgressEvent()}
	}
	subtype := s.Subtype
	if subtype == "" {
		subtype = "unknown"
	}
	msg := s.Status
	if msg == "" {
		msg = s.Message
	}
	return []agent.Event{agent.SystemEvent{
		Subtype: subtype,
		Message: msg,
		Raw:     json.RawMessage(line),
	}}
}

func mapAssistant(line []byte) []agent.Event {
	var a rawAssistantEnvelope
	if err := json.Unmarshal(line, &a); err != nil {
		return []agent.Event{agent.ErrorEvent{
			Message: fmt.Sprintf("provider/claude: decode assistant event: %v", err),
			Code:    "decode_assistant",
			Raw:     json.RawMessage(line),
		}}
	}
	out := make([]agent.Event, 0, len(a.Message.Content)+1)
	// Recent Claude-compatible stream-json emitters expose usage on each
	// complete assistant message. Emit the LLM event before its tool-use
	// blocks so the runtime correlator can parent those tools under this call.
	// Older emitters omit message.usage; their terminal ResultEvent is handled
	// conservatively by the aggregate fallback in runtime/span.
	if a.Message.Usage.InputTokens != 0 || a.Message.Usage.OutputTokens != 0 ||
		a.Message.Usage.CacheReadInputTokens != 0 || a.Message.Usage.CacheCreationInputTokens != 0 ||
		a.Message.StopReason != "" {
		write5m, write1h := agent.CacheWriteSplit(a.Message.Usage.CacheCreationInputTokens, a.Message.Usage.CacheCreation.Ephemeral5m, a.Message.Usage.CacheCreation.Ephemeral1h)
		out = append(out, agent.LlmCallEvent{
			GenerationID:       a.Message.ID,
			Model:              a.Message.Model,
			ResponseModel:      a.Message.Model,
			InputTokens:        a.Message.Usage.InputTokens,
			OutputTokens:       a.Message.Usage.OutputTokens,
			CachedInputTokens:  a.Message.Usage.CacheReadInputTokens,
			CacheWriteTokens:   a.Message.Usage.CacheCreationInputTokens,
			CacheWrite5mTokens: write5m,
			CacheWrite1hTokens: write1h,
			FinishReason:       a.Message.StopReason,
			UsageSource:        agent.LlmUsageProvider,
			TurnCompleted:      true,
		})
	} else if a.Message.Model != "" {
		// A response model is not usage. Keep older emitters' terminal
		// aggregate fallback intact by observing it as status metadata.
		out = append(out, agent.SystemEvent{
			GenerationID:  a.Message.ID,
			Subtype:       agent.SystemSubtypeModelIdentity,
			ObservedModel: &agent.ObservedModelIdentity{Model: a.Message.Model},
		})
	}
	if len(out) == 0 && a.Message.ID != "" {
		out = append(out, agent.SystemEvent{Subtype: agent.SystemSubtypeGenerationID, GenerationID: a.Message.ID})
	}
	for _, block := range a.Message.Content {
		switch block.Type {
		case "text":
			if block.Text == "" {
				continue
			}
			out = append(out, agent.AssistantTextEvent{
				Text:            block.Text,
				ParentToolUseID: a.ParentToolUseID,
				Raw:             json.RawMessage(line),
			})
		case "tool_use":
			input := decodeInput(block.Input)
			out = append(out, agent.ToolUseEvent{
				ToolName:        block.Name,
				ToolUseID:       block.ID,
				ParentToolUseID: a.ParentToolUseID,
				Input:           input,
				Raw:             json.RawMessage(line),
			})
		case "thinking":
			// Model reasoning rides as SystemEvent{Subtype: "reasoning"}
			// — the activity poster whitelists exactly that subtype and
			// forwards it as a "thought" activity (parity with codex
			// completed reasoning items). It must NOT become an
			// AssistantTextEvent: the runner scans assistant text for
			// verdict markers.
			if block.Thinking == "" {
				continue
			}
			out = append(out, agent.SystemEvent{
				Subtype: "reasoning",
				Message: block.Thinking,
				Raw:     json.RawMessage(line),
			})
		case "redacted_thinking":
			// Encrypted reasoning — nothing renderable; deliberately
			// passed over.
		}
	}
	return out
}

func mapUser(line []byte) []agent.Event {
	var u rawUserEnvelope
	if err := json.Unmarshal(line, &u); err != nil {
		return []agent.Event{agent.ErrorEvent{
			Message: fmt.Sprintf("provider/claude: decode user event: %v", err),
			Code:    "decode_user",
			Raw:     json.RawMessage(line),
		}}
	}
	out := make([]agent.Event, 0, len(u.Message.Content))
	for _, block := range u.Message.Content {
		if block.Type != "tool_result" {
			continue
		}
		content := decodeToolResultContent(block.Content)
		out = append(out, agent.ToolResultEvent{
			ToolUseID:       block.ToolUseID,
			ParentToolUseID: u.ParentToolUseID,
			Content:         content,
			IsError:         block.IsError,
			Raw:             json.RawMessage(line),
		})
	}
	if len(out) == 0 {
		// Legacy-port behavior: emit a generic system event so the
		// runner sees the user message rather than silently dropping.
		out = append(out, agent.SystemEvent{
			Subtype: "user_message",
			Raw:     json.RawMessage(line),
		})
	}
	return out
}

func mapResult(line []byte) []agent.Event {
	var r rawResultEnvelope
	if err := json.Unmarshal(line, &r); err != nil {
		return []agent.Event{agent.ErrorEvent{
			Message: fmt.Sprintf("provider/claude: decode result event: %v", err),
			Code:    "decode_result",
			Raw:     json.RawMessage(line),
		}}
	}

	var observedCost *float64
	if r.TotalCostUSD != nil && !math.IsNaN(*r.TotalCostUSD) && !math.IsInf(*r.TotalCostUSD, 0) && *r.TotalCostUSD >= 0 {
		observedCost = r.TotalCostUSD
	}
	var observedTurns *int
	if r.NumTurns != nil && *r.NumTurns >= 0 {
		observedTurns = r.NumTurns
	}
	write5m, write1h := agent.CacheWriteSplit(r.Usage.CacheCreationInputTokens, r.Usage.CacheCreation.Ephemeral5m, r.Usage.CacheCreation.Ephemeral1h)
	cost := &agent.CostData{
		InputTokens:        r.Usage.InputTokens,
		OutputTokens:       r.Usage.OutputTokens,
		CachedInputTokens:  r.Usage.CacheReadInputTokens,
		CacheWriteTokens:   r.Usage.CacheCreationInputTokens,
		CacheWrite5mTokens: write5m,
		CacheWrite1hTokens: write1h,
	}
	if observedCost != nil {
		cost.TotalCostUsd = *observedCost
	}
	if observedTurns != nil {
		cost.NumTurns = *observedTurns
	}

	if r.Subtype == "success" && !r.IsError {
		return []agent.Event{agent.ResultEvent{
			Success:         true,
			Message:         r.Result,
			Cost:            cost,
			ObservedCostUsd: observedCost,
			ObservedTurns:   observedTurns,
			Upstream:        resultUpstream(line, r),
			Raw:             json.RawMessage(line),
		}}
	}

	errMsgs := make([]string, 0, len(r.Errors))
	for _, e := range r.Errors {
		if e.Message != "" {
			errMsgs = append(errMsgs, e.Message)
		}
	}
	if len(errMsgs) == 0 && r.Result != "" {
		errMsgs = append(errMsgs, r.Result)
	}
	subtype := r.Subtype
	if subtype == "" {
		subtype = "error"
	}
	return []agent.Event{agent.ResultEvent{
		Success:         false,
		Errors:          errMsgs,
		ErrorSubtype:    subtype,
		Cost:            cost,
		ObservedCostUsd: observedCost,
		ObservedTurns:   observedTurns,
		Upstream:        resultUpstream(line, r),
		Raw:             json.RawMessage(line),
	}}
}

func mapToolProgress(line []byte) []agent.Event {
	var p rawToolProgressEnvelope
	if err := json.Unmarshal(line, &p); err != nil {
		return []agent.Event{agent.ErrorEvent{
			Message: fmt.Sprintf("provider/claude: decode tool_progress event: %v", err),
			Code:    "decode_tool_progress",
			Raw:     json.RawMessage(line),
		}}
	}
	return []agent.Event{agent.ToolProgressEvent{
		ToolName:       p.ToolName,
		ElapsedSeconds: p.ElapsedTimeSeconds,
		Raw:            json.RawMessage(line),
	}}
}

func mapAuthStatus(line []byte) []agent.Event {
	var a rawAuthStatusEnvelope
	if err := json.Unmarshal(line, &a); err != nil {
		return []agent.Event{agent.ErrorEvent{
			Message: fmt.Sprintf("provider/claude: decode auth_status event: %v", err),
			Code:    "decode_auth_status",
			Raw:     json.RawMessage(line),
		}}
	}
	if a.Error != "" {
		return []agent.Event{agent.ErrorEvent{
			Message: a.Error,
			Code:    "auth_status",
			Raw:     json.RawMessage(line),
		}}
	}
	msg := "Authenticated"
	if a.IsAuthenticating {
		msg = "Authenticating..."
	}
	return []agent.Event{agent.SystemEvent{
		Subtype: "auth_status",
		Message: msg,
		Raw:     json.RawMessage(line),
	}}
}

// mapStreamEvent surfaces the endpoint's API error carried inside a
// stream_event frame as the provider-error observation. Any other frame
// is a streaming delta from a live model request and maps to the
// content-free stream-progress liveness signal — never to
// AssistantTextEvent, so per-token text never spams the activity stream.
// The structured cause rides Upstream on the error path only; only small
// fixed-shape fields travel — never request bodies, headers, or
// credentials.
func mapStreamEvent(line []byte) []agent.Event {
	var head struct {
		Event struct {
			Message struct {
				ID string `json:"id"`
			} `json:"message"`
			Type  string `json:"type"`
			Error *struct {
				Type    string `json:"type,omitempty"`
				Code    string `json:"code,omitempty"`
				Message string `json:"message,omitempty"`
				Status  *int   `json:"status,omitempty"`
			} `json:"error,omitempty"`
		} `json:"event"`
	}
	if err := json.Unmarshal(line, &head); err != nil {
		return []agent.Event{agent.ErrorEvent{
			Message: fmt.Sprintf("provider/claude: decode stream event: %v", err),
			Code:    "decode_stream_event",
			Raw:     json.RawMessage(line),
		}}
	}
	if head.Event.Type == "message_start" && head.Event.Message.ID != "" {
		return []agent.Event{agent.SystemEvent{Subtype: agent.SystemSubtypeGenerationID, GenerationID: head.Event.Message.ID}, agent.StreamProgressEvent()}
	}
	apiErr := head.Event.Error
	if head.Event.Type == "message_stop" && apiErr != nil {
		message := apiErr.Message
		if message == "" {
			message = "model provider error"
		}
		status := 0
		if apiErr.Status != nil {
			status = *apiErr.Status
		}
		code := apiErr.Code
		if code == "" {
			code = apiErr.Type
		}
		return []agent.Event{agent.SystemEvent{
			Subtype:  agent.SystemSubtypeProviderError,
			Message:  message,
			Upstream: agent.NormalizeUpstreamError(status, code, message, ""),
			Raw:      json.RawMessage(line),
		}}
	}
	return []agent.Event{agent.StreamProgressEvent()}
}

// rawRateLimitEnvelope decodes the streamed rate-limit line. The streamed
// event names one window at a time with a 0–1 utilization fraction and an
// epoch-seconds reset.
type rawRateLimitEnvelope struct {
	Type          string `json:"type"`
	RateLimitInfo *struct {
		Status        string   `json:"status"`
		RateLimitType string   `json:"rateLimitType"`
		Utilization   *float64 `json:"utilization"`
		ResetsAt      *float64 `json:"resetsAt"`
	} `json:"rate_limit_info"`
}

// mapRateLimitEvent maps one streamed `rate_limit_event` line onto the
// shared quota-window type through the shared quota mapper: account-wide
// windows map by rate-limit type, and the overage-included event maps
// onto the model-scoped row the usage read drew (dropping when no probe
// has named the bucket). Unknown types are dropped to the same plain
// rate-limit marker the probe mapper yields for an unrendered window,
// so stream and probe rows never diverge on window id.
func mapRateLimitEvent(line []byte, names scopedUsageNames) []agent.Event {
	var envelope rawRateLimitEnvelope
	if err := json.Unmarshal(line, &envelope); err != nil {
		return []agent.Event{agent.ErrorEvent{
			Message: fmt.Sprintf("provider/claude: decode rate_limit event: %v", err),
			Code:    "decode_rate_limit",
			Raw:     json.RawMessage(line),
		}}
	}
	info := envelope.RateLimitInfo
	if info == nil || info.RateLimitType == "" || info.Utilization == nil {
		return []agent.Event{agent.SystemEvent{
			Subtype: "rate_limit",
			Raw:     json.RawMessage(line),
		}}
	}
	window, ok := mapRateLimitWindow(info.RateLimitType, *info.Utilization, info.ResetsAt, names.OverageIncluded)
	if !ok {
		return []agent.Event{agent.SystemEvent{
			Subtype: "rate_limit",
			Raw:     json.RawMessage(line),
		}}
	}
	return []agent.Event{agent.UsageEvent{
		Message: info.Status,
		Usage:   &agent.UsageLimitsUpdate{Windows: []agent.UsageWindow{window}},
		Raw:     json.RawMessage(line),
	}}
}

// claudeWindowMeta is the fixed metadata for one account-wide window.
// It mirrors the probe mapper's window table so stream and probe rows
// share ids, kinds, labels and durations.
type claudeWindowMeta struct {
	kind         agent.UsageWindowKind
	label        string
	durationMins int
}

// claudeAccountWindows is the account-wide window table, shared with
// the usage-read mapper.
var claudeAccountWindows = map[string]claudeWindowMeta{
	"five_hour": {kind: agent.UsageWindowSession, label: "Session", durationMins: 5 * 60},
	"seven_day": {kind: agent.UsageWindowWeekly, label: "Weekly", durationMins: 7 * 24 * 60},
}

// claudeOverageIncludedEventType is how the streamed event names the
// model-scoped weekly bucket the usage read draws per display name.
const claudeOverageIncludedEventType = "seven_day_overage_included"

// mapRateLimitWindow maps one streamed window onto the probe-stable
// window shape. ok=false drops the line to the plain marker: the type
// is unknown, or the overage bucket arrived before any probe named it.
func mapRateLimitWindow(rateLimitType string, utilization float64, resetsAt *float64, overageIncludedDisplayName string) (agent.UsageWindow, bool) {
	used := agent.ClampPercent(utilization * 100)
	var reset string
	if resetsAt != nil {
		reset = agent.ISOFromEpochSeconds(*resetsAt)
	}
	if meta, ok := claudeAccountWindows[rateLimitType]; ok {
		duration := meta.durationMins
		w := agent.UsageWindow{
			ID:                 rateLimitType,
			Kind:               meta.kind,
			Label:              meta.label,
			UsedPercent:        used,
			WindowDurationMins: &duration,
		}
		if reset != "" {
			w.ResetsAt = reset
		}
		return w, true
	}
	if rateLimitType == claudeOverageIncludedEventType && overageIncludedDisplayName != "" {
		return scopedRateLimitWindow(overageIncludedDisplayName, used, reset), true
	}
	return agent.UsageWindow{}, false
}

// scopedRateLimitWindow builds one model-scoped weekly window with the
// probe-stable id the usage read draws for the display name.
func scopedRateLimitWindow(displayName string, usedPercent float64, resetsAt string) agent.UsageWindow {
	duration := 7 * 24 * 60
	w := agent.UsageWindow{
		ID:                 scopedRateLimitWindowID(displayName),
		Kind:               agent.UsageWindowWeekly,
		Label:              "Weekly · " + displayName,
		UsedPercent:        agent.ClampPercent(usedPercent),
		WindowDurationMins: &duration,
	}
	if resetsAt != "" {
		w.ResetsAt = resetsAt
	}
	return w
}

// scopedRateLimitWindowID derives the window ID for one model-scoped
// bucket. It mirrors the probe mapper's id rule so a streamed event
// lands on the row the usage read drew.
func scopedRateLimitWindowID(displayName string) string {
	var b strings.Builder
	b.WriteString("seven_day_")
	prevUnderscore := true
	for _, r := range strings.ToLower(displayName) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevUnderscore = false
		default:
			if !prevUnderscore {
				b.WriteRune('_')
				prevUnderscore = true
			}
		}
	}
	id := strings.TrimRight(b.String(), "_")
	if id == "seven_day_" || id == "seven_day" {
		return "seven_day_scoped"
	}
	return id
}

// resultUpstream reads the endpoint's structured refusal off a failure
// result line: the typed "error" object when present, else a tolerant
// read of the whole line. Nil when the line carries no status, code, or
// reset time.
func resultUpstream(line []byte, r rawResultEnvelope) *agent.UpstreamError {
	if r.APIError != nil {
		status := 0
		if r.APIError.Status != nil {
			status = *r.APIError.Status
		}
		code := r.APIError.Code
		if code == "" {
			code = r.APIError.Subtype
		}
		if code == "" {
			code = r.APIError.Type
		}
		reset := upstreamResetAny(r.APIError.ResetsAt)
		if reset == "" {
			reset = upstreamResetAny(r.APIError.ResetAt)
		}
		if u := agent.NormalizeUpstreamError(status, code, r.APIError.Message, reset); u != nil {
			return u
		}
	}
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		return nil
	}
	return agent.ParseUpstreamError(m)
}

// upstreamResetAny renders the opaque reset-time representation of one
// JSON value: a string verbatim, a number as decimal digits.
func upstreamResetAny(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(t), 'f', -1, 32)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	default:
		return ""
	}
}

// decodeInput unmarshals a tool_use input as map[string]any. Any
// decode failure returns nil so the runner still sees the tool call.
func decodeInput(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

// decodeToolResultContent normalizes the flexible tool_result content shape
// (string | content-block array | object) to a string. A string is the
// tool's own output and passes through verbatim, even when it happens to be
// JSON; only a structured content-block array (MCP and image results) is
// decoded to its text. Anything else is stringified, mirroring the legacy
// `typeof block.content === 'string' ? block.content : JSON.stringify`.
func decodeToolResultContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	body := string(raw)
	if strings.HasPrefix(strings.TrimSpace(body), "[") {
		return present.OutputText(body)
	}
	return body
}
