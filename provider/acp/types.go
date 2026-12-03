package acp

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ProtocolVersion is the ACP major version this package implements and
// offers in initialize.
const ProtocolVersion = 1

// Method names, from schema/v1/meta.json.
const (
	MethodInitialize             = "initialize"
	MethodAuthenticate           = "authenticate"
	MethodSessionNew             = "session/new"
	MethodSessionLoad            = "session/load"
	MethodSessionResume          = "session/resume"
	MethodSessionList            = "session/list"
	MethodSessionClose           = "session/close"
	MethodSessionSetMode         = "session/set_mode"
	MethodSessionSetConfigOption = "session/set_config_option"
	MethodSessionPrompt          = "session/prompt"
	MethodSessionCancel          = "session/cancel"
	MethodCancelRequest          = "$/cancel_request"

	MethodSessionUpdate            = "session/update"
	MethodSessionRequestPermission = "session/request_permission"
	MethodFSReadTextFile           = "fs/read_text_file"
	MethodFSWriteTextFile          = "fs/write_text_file"
	MethodTerminalCreate           = "terminal/create"
	MethodTerminalOutput           = "terminal/output"
	MethodTerminalRelease          = "terminal/release"
	MethodTerminalWaitForExit      = "terminal/wait_for_exit"
	MethodTerminalKill             = "terminal/kill"
)

// Implementation names a client or an agent (schema Implementation).
type Implementation struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

// FileSystemCapabilities is the client's fs capability block.
type FileSystemCapabilities struct {
	ReadTextFile  bool `json:"readTextFile"`
	WriteTextFile bool `json:"writeTextFile"`
}

// AuthCapabilities is the client's auth capability block.
type AuthCapabilities struct {
	Terminal bool `json:"terminal"`
}

// SubagentCapabilities is the client's subagents capability marker. Sent
// as an empty object, it lets the agent announce the child sessions it
// delegates to (subagent_update) and reference them from tool calls
// ([ToolContentSession]). A client that sends it sends nothing for a
// child session except answers to the agent's requests.
type SubagentCapabilities struct{}

// ClientCapabilities is what the client advertises in initialize. The
// client builds it from [Options]; callers do not set it.
type ClientCapabilities struct {
	FS        FileSystemCapabilities `json:"fs"`
	Terminal  bool                   `json:"terminal"`
	Auth      AuthCapabilities       `json:"auth"`
	Subagents *SubagentCapabilities  `json:"subagents,omitempty"`
}

// InitializeRequest is the initialize params.
type InitializeRequest struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	ClientCapabilities ClientCapabilities `json:"clientCapabilities"`
	ClientInfo         Implementation     `json:"clientInfo"`
	Meta               json.RawMessage    `json:"_meta,omitempty"`
}

// PromptCapabilities lists content types beyond text and resource links
// that the agent accepts in session/prompt.
type PromptCapabilities struct {
	Image           bool `json:"image"`
	Audio           bool `json:"audio"`
	EmbeddedContext bool `json:"embeddedContext"`
}

// MCPCapabilities lists the MCP transports beyond stdio the agent accepts.
type MCPCapabilities struct {
	HTTP bool `json:"http"`
	SSE  bool `json:"sse"`
}

// SystemPromptCapabilities is sessionCapabilities.systemPrompt. Present
// means append mode is supported; OverrideMode reports mode.override.
type SystemPromptCapabilities struct {
	Mode *struct {
		Override json.RawMessage `json:"override,omitempty"`
	} `json:"mode,omitempty"`
}

// OverrideMode reports whether the agent advertised override mode.
func (s *SystemPromptCapabilities) OverrideMode() bool {
	return s != nil && s.Mode != nil && present(s.Mode.Override)
}

// SessionCapabilities is agentCapabilities.sessionCapabilities. Each field is
// an empty object when advertised; a nil or JSON null value means absent.
type SessionCapabilities struct {
	List                  json.RawMessage           `json:"list,omitempty"`
	Delete                json.RawMessage           `json:"delete,omitempty"`
	AdditionalDirectories json.RawMessage           `json:"additionalDirectories,omitempty"`
	SystemPrompt          *SystemPromptCapabilities `json:"systemPrompt,omitempty"`
	Resume                json.RawMessage           `json:"resume,omitempty"`
	Close                 json.RawMessage           `json:"close,omitempty"`
}

// AgentCapabilities is the agent's capability block from initialize.
type AgentCapabilities struct {
	LoadSession         bool                `json:"loadSession"`
	PromptCapabilities  PromptCapabilities  `json:"promptCapabilities"`
	MCPCapabilities     MCPCapabilities     `json:"mcpCapabilities"`
	SessionCapabilities SessionCapabilities `json:"sessionCapabilities"`
}

// CanList reports whether session/list is advertised.
func (a AgentCapabilities) CanList() bool { return present(a.SessionCapabilities.List) }

// CanResume reports whether session/resume is advertised.
func (a AgentCapabilities) CanResume() bool { return present(a.SessionCapabilities.Resume) }

// CanClose reports whether session/close is advertised.
func (a AgentCapabilities) CanClose() bool { return present(a.SessionCapabilities.Close) }

// CanAddDirectories reports whether additionalDirectories is advertised.
func (a AgentCapabilities) CanAddDirectories() bool {
	return present(a.SessionCapabilities.AdditionalDirectories)
}

// Auth method types.
const (
	AuthMethodTypeAgent    = "agent"
	AuthMethodTypeTerminal = "terminal"
)

// AuthMethod is one entry of initialize's authMethods. Type is empty or
// "agent" for methods the agent completes through authenticate, and
// "terminal" for methods the client completes by running the agent program
// interactively; those are never passed to authenticate.
type AuthMethod struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Type        string          `json:"type,omitempty"`
	Raw         json.RawMessage `json:"-"`
}

// UnmarshalJSON keeps the raw object alongside the typed fields.
func (m *AuthMethod) UnmarshalJSON(b []byte) error {
	type plain AuthMethod
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*m = AuthMethod(p)
	m.Raw = append(json.RawMessage(nil), b...)
	return nil
}

// InitializeResponse is the initialize result. Raw keeps the whole result,
// including any _meta extension fields the agent advertised.
type InitializeResponse struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentCapabilities AgentCapabilities `json:"agentCapabilities"`
	AuthMethods       []AuthMethod      `json:"authMethods"`
	AgentInfo         *Implementation   `json:"agentInfo,omitempty"`
	Raw               json.RawMessage   `json:"-"`
}

// EnvVariable is a name and value pair for stdio MCP servers.
type EnvVariable struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// HTTPHeader is a name and value pair for HTTP and SSE MCP servers.
type HTTPHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// MCP server transport types.
const (
	MCPTransportStdio = "stdio"
	MCPTransportHTTP  = "http"
	MCPTransportSSE   = "sse"
)

// MCPServer is one entry of mcpServers. Type selects the transport: empty
// or "stdio" uses Command, Args and Env; "http" and "sse" use URL and
// Headers and need the matching agent capability.
type MCPServer struct {
	Type    string
	Name    string
	Command string
	Args    []string
	Env     []EnvVariable
	URL     string
	Headers []HTTPHeader
}

// MarshalJSON writes the schema shape for the server's transport.
func (s MCPServer) MarshalJSON() ([]byte, error) {
	switch s.Type {
	case "", MCPTransportStdio:
		args, env := s.Args, s.Env
		if args == nil {
			args = []string{}
		}
		if env == nil {
			env = []EnvVariable{}
		}
		return json.Marshal(struct {
			Name    string        `json:"name"`
			Command string        `json:"command"`
			Args    []string      `json:"args"`
			Env     []EnvVariable `json:"env"`
		}{s.Name, s.Command, args, env})
	case MCPTransportHTTP, MCPTransportSSE:
		headers := s.Headers
		if headers == nil {
			headers = []HTTPHeader{}
		}
		return json.Marshal(struct {
			Type    string       `json:"type"`
			Name    string       `json:"name"`
			URL     string       `json:"url"`
			Headers []HTTPHeader `json:"headers"`
		}{s.Type, s.Name, s.URL, headers})
	default:
		return nil, fmt.Errorf("acp: unknown MCP server transport %q", s.Type)
	}
}

// System prompt modes.
const (
	SystemPromptAppend   = "append"
	SystemPromptOverride = "override"
)

// SystemPrompt is the optional systemPrompt of session lifecycle requests.
type SystemPrompt struct {
	Mode    string         `json:"mode"`
	Content []ContentBlock `json:"content"`
}

// NewSessionRequest is the session/new params.
type NewSessionRequest struct {
	Cwd                   string          `json:"cwd"`
	AdditionalDirectories []string        `json:"additionalDirectories,omitempty"`
	MCPServers            []MCPServer     `json:"mcpServers"`
	SystemPrompt          *SystemPrompt   `json:"systemPrompt,omitempty"`
	Meta                  json.RawMessage `json:"_meta,omitempty"`
}

// SessionMode is one available mode.
type SessionMode struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// SessionModeState is the current and available modes.
type SessionModeState struct {
	CurrentModeID  string        `json:"currentModeId"`
	AvailableModes []SessionMode `json:"availableModes"`
}

// SessionConfigSelectOption is one value of a select config option.
type SessionConfigSelectOption struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// SessionConfigOption is one session configuration option. Type is
// "select" or "boolean"; CurrentValue is a JSON string or boolean; Options
// holds a flat or grouped list for select options (see [SessionConfigOption.Values]).
type SessionConfigOption struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	Category     string          `json:"category,omitempty"`
	Type         string          `json:"type"`
	CurrentValue json.RawMessage `json:"currentValue"`
	Options      json.RawMessage `json:"options,omitempty"`
}

// CurrentString returns the current value of a select option.
func (o SessionConfigOption) CurrentString() (string, bool) {
	var s string
	if err := json.Unmarshal(o.CurrentValue, &s); err != nil {
		return "", false
	}
	return s, true
}

// Values flattens the select option's values, grouped or not.
func (o SessionConfigOption) Values() ([]SessionConfigSelectOption, error) {
	if !present(o.Options) {
		return nil, nil
	}
	var items []struct {
		SessionConfigSelectOption
		Group   *string                     `json:"group"`
		Options []SessionConfigSelectOption `json:"options"`
	}
	if err := json.Unmarshal(o.Options, &items); err != nil {
		return nil, fmt.Errorf("acp: config option %q values: %w", o.ID, err)
	}
	var out []SessionConfigSelectOption
	for _, it := range items {
		if it.Group != nil {
			out = append(out, it.Options...)
			continue
		}
		out = append(out, it.SessionConfigSelectOption)
	}
	return out, nil
}

// SessionState is the optional session state returned by session/new,
// session/load and session/resume.
type SessionState struct {
	Modes         *SessionModeState     `json:"modes,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
	// ModelsRaw is the older model listing, kept undecoded so that a
	// malformed listing does not fail the session; see [SessionState.Models].
	ModelsRaw json.RawMessage `json:"models,omitempty"`
}

// NewSessionResponse is the session/new result.
type NewSessionResponse struct {
	SessionID string `json:"sessionId"`
	SessionState
	Raw json.RawMessage `json:"-"`
}

// LoadSessionRequest is the session/load params. LoadSession and
// ResumeSession share it; session/resume treats MCPServers as optional.
type LoadSessionRequest struct {
	SessionID             string          `json:"sessionId"`
	Cwd                   string          `json:"cwd"`
	AdditionalDirectories []string        `json:"additionalDirectories,omitempty"`
	MCPServers            []MCPServer     `json:"mcpServers"`
	SystemPrompt          *SystemPrompt   `json:"systemPrompt,omitempty"`
	Meta                  json.RawMessage `json:"_meta,omitempty"`
}

// LoadSessionResponse is the session/load or session/resume result.
type LoadSessionResponse struct {
	SessionState
	Raw json.RawMessage `json:"-"`
}

// ListSessionsRequest is the session/list params.
type ListSessionsRequest struct {
	Cwd    string `json:"cwd,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

// SessionInfo is one session in a list.
type SessionInfo struct {
	SessionID             string   `json:"sessionId"`
	Cwd                   string   `json:"cwd"`
	AdditionalDirectories []string `json:"additionalDirectories,omitempty"`
	Title                 string   `json:"title,omitempty"`
	UpdatedAt             string   `json:"updatedAt,omitempty"`
}

// ListSessionsResponse is the session/list result.
type ListSessionsResponse struct {
	Sessions   []SessionInfo `json:"sessions"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

// Content block types.
const (
	ContentText         = "text"
	ContentImage        = "image"
	ContentAudio        = "audio"
	ContentResourceLink = "resource_link"
	ContentResource     = "resource"
)

// ContentBlock is the schema ContentBlock union. Fields not used by Type
// stay empty; Resource and Annotations stay raw. On decode Raw keeps the
// whole block.
type ContentBlock struct {
	Type        string          `json:"type"`
	Text        string          `json:"text,omitempty"`
	Data        string          `json:"data,omitempty"`
	MimeType    string          `json:"mimeType,omitempty"`
	URI         string          `json:"uri,omitempty"`
	Name        string          `json:"name,omitempty"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	Size        *int64          `json:"size,omitempty"`
	Resource    json.RawMessage `json:"resource,omitempty"`
	Annotations json.RawMessage `json:"annotations,omitempty"`
	Raw         json.RawMessage `json:"-"`
}

// TextBlock returns a text content block.
func TextBlock(text string) ContentBlock { return ContentBlock{Type: ContentText, Text: text} }

// MarshalJSON writes the block; a text block always carries its text field,
// which the schema requires even when empty.
func (c ContentBlock) MarshalJSON() ([]byte, error) {
	type plain ContentBlock
	if c.Type != ContentText || c.Text != "" {
		return json.Marshal(plain(c))
	}
	return json.Marshal(struct {
		Type        string          `json:"type"`
		Text        string          `json:"text"`
		Annotations json.RawMessage `json:"annotations,omitempty"`
	}{c.Type, c.Text, c.Annotations})
}

// UnmarshalJSON keeps the raw block alongside the typed fields.
func (c *ContentBlock) UnmarshalJSON(b []byte) error {
	type plain ContentBlock
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*c = ContentBlock(p)
	c.Raw = append(json.RawMessage(nil), b...)
	return nil
}

// PromptRequest is the session/prompt params.
type PromptRequest struct {
	SessionID string          `json:"sessionId"`
	Prompt    []ContentBlock  `json:"prompt"`
	Meta      json.RawMessage `json:"_meta,omitempty"`
}

// Stop reasons.
const (
	StopEndTurn         = "end_turn"
	StopMaxTokens       = "max_tokens"
	StopMaxTurnRequests = "max_turn_requests"
	StopRefusal         = "refusal"
	StopCancelled       = "cancelled"
)

// PromptResponse is the session/prompt result.
type PromptResponse struct {
	StopReason string          `json:"stopReason"`
	Raw        json.RawMessage `json:"-"`
}

// Tool call statuses.
const (
	ToolPending    = "pending"
	ToolInProgress = "in_progress"
	ToolCompleted  = "completed"
	ToolFailed     = "failed"
)

// ToolCallLocation is a file location a tool call touches.
type ToolCallLocation struct {
	Path string `json:"path"`
	Line *int   `json:"line,omitempty"`
}

// Tool call content types.
const (
	ToolContentContent  = "content"
	ToolContentDiff     = "diff"
	ToolContentTerminal = "terminal"
	// ToolContentSession references another session the tool call
	// operates on, such as a subagent it created or delegated to. Agents
	// send it only to a client that advertised the subagents capability.
	ToolContentSession = "session"
)

// ToolCallContent is the ToolCallContent union: "content" (Content),
// "diff" (Path, OldText, NewText), "terminal" (TerminalID) or "session"
// (SessionID). Raw keeps the whole item, including variants this package
// does not type.
type ToolCallContent struct {
	Type       string          `json:"type"`
	Content    *ContentBlock   `json:"content,omitempty"`
	Path       string          `json:"path,omitempty"`
	OldText    *string         `json:"oldText,omitempty"`
	NewText    string          `json:"newText,omitempty"`
	TerminalID string          `json:"terminalId,omitempty"`
	SessionID  string          `json:"sessionId,omitempty"`
	Raw        json.RawMessage `json:"-"`
}

// UnmarshalJSON keeps the raw item alongside the typed fields.
func (t *ToolCallContent) UnmarshalJSON(b []byte) error {
	type plain ToolCallContent
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*t = ToolCallContent(p)
	t.Raw = append(json.RawMessage(nil), b...)
	return nil
}

// ToolCall is the tool_call update: a new tool call.
type ToolCall struct {
	ToolCallID string             `json:"toolCallId"`
	Title      string             `json:"title"`
	Name       string             `json:"name,omitempty"`
	Kind       string             `json:"kind,omitempty"`
	Status     string             `json:"status,omitempty"`
	Content    []ToolCallContent  `json:"content,omitempty"`
	Locations  []ToolCallLocation `json:"locations,omitempty"`
	RawInput   json.RawMessage    `json:"rawInput,omitempty"`
	RawOutput  json.RawMessage    `json:"rawOutput,omitempty"`
}

// ToolCallUpdate is the tool_call_update update and the toolCall of a
// permission request. Nil pointer and nil slice fields were not sent and
// leave the earlier value unchanged.
type ToolCallUpdate struct {
	ToolCallID string             `json:"toolCallId"`
	Title      *string            `json:"title,omitempty"`
	Name       *string            `json:"name,omitempty"`
	Kind       *string            `json:"kind,omitempty"`
	Status     *string            `json:"status,omitempty"`
	Content    []ToolCallContent  `json:"content,omitempty"`
	Locations  []ToolCallLocation `json:"locations,omitempty"`
	RawInput   json.RawMessage    `json:"rawInput,omitempty"`
	RawOutput  json.RawMessage    `json:"rawOutput,omitempty"`
}

// PlanEntry is one entry of an agent plan.
type PlanEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority"`
	Status   string `json:"status"`
}

// Plan is the plan update: the full current plan.
type Plan struct {
	Entries []PlanEntry `json:"entries"`
}

// AvailableCommand is one slash command the agent offers.
type AvailableCommand struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Input       json.RawMessage `json:"input,omitempty"`
}

// Cost is a cumulative session cost. The schema requires both fields; a
// cost object without a number amount or a string currency does not
// decode, so a missing amount is never read as zero.
type Cost struct {
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
}

// UnmarshalJSON requires a number amount and a string currency.
func (c *Cost) UnmarshalJSON(b []byte) error {
	var p struct {
		Amount   *float64 `json:"amount"`
		Currency *string  `json:"currency"`
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	if p.Amount == nil || p.Currency == nil {
		return errors.New("cost needs an amount and a currency")
	}
	*c = Cost{Amount: *p.Amount, Currency: *p.Currency}
	return nil
}

// UsageUpdate is the usage_update update: context use and optional cost.
// As the schema directs, a cost that does not decode is dropped and the
// update is kept: Cost is then nil and CostMalformed is set, and the
// client counts the update in Stats.MalformedFrames.
type UsageUpdate struct {
	Used          int64 `json:"used"`
	Size          int64 `json:"size"`
	Cost          *Cost `json:"cost,omitempty"`
	CostMalformed bool  `json:"-"`
}

// UnmarshalJSON decodes the update, dropping a malformed cost.
func (u *UsageUpdate) UnmarshalJSON(b []byte) error {
	var p struct {
		Used int64           `json:"used"`
		Size int64           `json:"size"`
		Cost json.RawMessage `json:"cost"`
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*u = UsageUpdate{Used: p.Used, Size: p.Size}
	if present(p.Cost) {
		var c Cost
		if err := json.Unmarshal(p.Cost, &c); err != nil {
			u.CostMalformed = true
		} else {
			u.Cost = &c
		}
	}
	return nil
}

// SubagentUpdate is the subagent_update update. Sent on a parent session,
// it announces (first time) or patches the child session SessionID that
// the parent created and owns. Title and Description are the parent's
// display labels; nil means not sent.
type SubagentUpdate struct {
	SessionID   string  `json:"sessionId"`
	Title       *string `json:"title,omitempty"`
	Description *string `json:"description,omitempty"`
}

// SessionInfoUpdate is the session_info_update update.
type SessionInfoUpdate struct {
	Title     *string `json:"title,omitempty"`
	UpdatedAt *string `json:"updatedAt,omitempty"`
}

// Session update kinds this package types.
const (
	UpdateUserMessageChunk  = "user_message_chunk"
	UpdateAgentMessageChunk = "agent_message_chunk"
	UpdateAgentThoughtChunk = "agent_thought_chunk"
	UpdateToolCall          = "tool_call"
	UpdateToolCallUpdate    = "tool_call_update"
	UpdatePlan              = "plan"
	UpdateAvailableCommands = "available_commands_update"
	UpdateCurrentMode       = "current_mode_update"
	UpdateConfigOption      = "config_option_update"
	UpdateSessionInfo       = "session_info_update"
	UpdateUsage             = "usage_update"
	UpdateSubagent          = "subagent_update"
)

// SessionUpdate is one session/update payload. Kind is the sessionUpdate
// discriminator; exactly one typed field is set for a known kind, none for
// an unknown one. Raw always keeps the whole update object.
type SessionUpdate struct {
	Kind string

	// Chunk is set for user_message_chunk, agent_message_chunk and
	// agent_thought_chunk.
	Chunk *ContentChunk
	// ToolCall is set for tool_call.
	ToolCall *ToolCall
	// ToolCallUpdate is set for tool_call_update.
	ToolCallUpdate *ToolCallUpdate
	// Plan is set for plan.
	Plan *Plan
	// AvailableCommands is set for available_commands_update.
	AvailableCommands []AvailableCommand
	// CurrentModeID is set for current_mode_update.
	CurrentModeID string
	// ConfigOptions is set for config_option_update.
	ConfigOptions []SessionConfigOption
	// SessionInfo is set for session_info_update.
	SessionInfo *SessionInfoUpdate
	// Usage is set for usage_update.
	Usage *UsageUpdate
	// Subagent is set for subagent_update.
	Subagent *SubagentUpdate

	Raw json.RawMessage
}

// Known reports whether Kind is one this package types.
func (u SessionUpdate) Known() bool {
	switch u.Kind {
	case UpdateUserMessageChunk, UpdateAgentMessageChunk, UpdateAgentThoughtChunk,
		UpdateToolCall, UpdateToolCallUpdate, UpdatePlan, UpdateAvailableCommands,
		UpdateCurrentMode, UpdateConfigOption, UpdateSessionInfo, UpdateUsage, UpdateSubagent:
		return true
	}
	return false
}

// ContentChunk is a streamed message or thought chunk.
type ContentChunk struct {
	Content   ContentBlock `json:"content"`
	MessageID string       `json:"messageId,omitempty"`
}

// SessionNotification is one session/update notification.
type SessionNotification struct {
	SessionID string
	Update    SessionUpdate
}

// decodeSessionUpdate decodes the update object. A known kind whose body
// does not match its schema is returned as an error; an unknown kind is
// returned untyped with Raw set.
func decodeSessionUpdate(raw json.RawMessage) (SessionUpdate, error) {
	var head struct {
		Kind string `json:"sessionUpdate"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return SessionUpdate{}, err
	}
	u := SessionUpdate{Kind: head.Kind, Raw: raw}
	var err error
	switch head.Kind {
	case UpdateUserMessageChunk, UpdateAgentMessageChunk, UpdateAgentThoughtChunk:
		u.Chunk = &ContentChunk{}
		err = json.Unmarshal(raw, u.Chunk)
	case UpdateToolCall:
		u.ToolCall = &ToolCall{}
		err = json.Unmarshal(raw, u.ToolCall)
	case UpdateToolCallUpdate:
		u.ToolCallUpdate = &ToolCallUpdate{}
		err = json.Unmarshal(raw, u.ToolCallUpdate)
	case UpdatePlan:
		u.Plan = &Plan{}
		err = json.Unmarshal(raw, u.Plan)
	case UpdateAvailableCommands:
		var b struct {
			AvailableCommands []AvailableCommand `json:"availableCommands"`
		}
		err = json.Unmarshal(raw, &b)
		u.AvailableCommands = b.AvailableCommands
	case UpdateCurrentMode:
		var b struct {
			CurrentModeID string `json:"currentModeId"`
		}
		err = json.Unmarshal(raw, &b)
		u.CurrentModeID = b.CurrentModeID
	case UpdateConfigOption:
		var b struct {
			ConfigOptions []SessionConfigOption `json:"configOptions"`
		}
		err = json.Unmarshal(raw, &b)
		u.ConfigOptions = b.ConfigOptions
	case UpdateSessionInfo:
		u.SessionInfo = &SessionInfoUpdate{}
		err = json.Unmarshal(raw, u.SessionInfo)
	case UpdateUsage:
		u.Usage = &UsageUpdate{}
		err = json.Unmarshal(raw, u.Usage)
	case UpdateSubagent:
		u.Subagent = &SubagentUpdate{}
		err = json.Unmarshal(raw, u.Subagent)
		if err == nil && u.Subagent.SessionID == "" {
			err = errors.New("no child sessionId")
		}
	}
	if err != nil {
		return SessionUpdate{}, fmt.Errorf("acp: decode %s update: %w", head.Kind, err)
	}
	return u, nil
}

// Permission option kinds.
const (
	PermissionAllowOnce    = "allow_once"
	PermissionAllowAlways  = "allow_always"
	PermissionRejectOnce   = "reject_once"
	PermissionRejectAlways = "reject_always"
)

// PermissionOption is one choice offered in a permission request.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// RequestPermissionRequest is the session/request_permission params.
type RequestPermissionRequest struct {
	SessionID string             `json:"sessionId"`
	ToolCall  ToolCallUpdate     `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
	Raw       json.RawMessage    `json:"-"`
}

// Permission outcomes.
const (
	OutcomeSelected  = "selected"
	OutcomeCancelled = "cancelled"
)

// PermissionOutcome is the answer to a permission request. Build it with
// [Selected] or [Cancelled].
type PermissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}

// Selected answers a permission request with one of its options.
func Selected(optionID string) PermissionOutcome {
	return PermissionOutcome{Outcome: OutcomeSelected, OptionID: optionID}
}

// Cancelled answers a permission request as cancelled.
func Cancelled() PermissionOutcome { return PermissionOutcome{Outcome: OutcomeCancelled} }

// ReadTextFileRequest is the fs/read_text_file params. Line is 1-based.
type ReadTextFileRequest struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Line      *int   `json:"line,omitempty"`
	Limit     *int   `json:"limit,omitempty"`
}

// WriteTextFileRequest is the fs/write_text_file params.
type WriteTextFileRequest struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Content   string `json:"content"`
}

// CreateTerminalRequest is the terminal/create params.
type CreateTerminalRequest struct {
	SessionID       string        `json:"sessionId"`
	Command         string        `json:"command"`
	Args            []string      `json:"args,omitempty"`
	Env             []EnvVariable `json:"env,omitempty"`
	Cwd             string        `json:"cwd,omitempty"`
	OutputByteLimit *int64        `json:"outputByteLimit,omitempty"`
}

// TerminalRef names a terminal of a session; it is the params of
// terminal/output, terminal/wait_for_exit, terminal/kill and
// terminal/release.
type TerminalRef struct {
	SessionID  string `json:"sessionId"`
	TerminalID string `json:"terminalId"`
}

// TerminalExitStatus is a terminal's exit code or signal.
type TerminalExitStatus struct {
	ExitCode *int   `json:"exitCode,omitempty"`
	Signal   string `json:"signal,omitempty"`
}

// TerminalOutput is the terminal/output result.
type TerminalOutput struct {
	Output     string              `json:"output"`
	Truncated  bool                `json:"truncated"`
	ExitStatus *TerminalExitStatus `json:"exitStatus,omitempty"`
}

// present reports whether an optional object field was sent and not null.
func present(r json.RawMessage) bool {
	return len(r) > 0 && string(r) != "null"
}
