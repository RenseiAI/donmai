package antigravity

import (
	"fmt"
	"sort"
	"strings"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// Context delivery and the rendering record.
//
// Context reaches the program only through documented mechanisms:
//
//   - MCP servers through the mcpServers field of session/new, when the
//     provider policy allows hook_context. A session that asks for MCP
//     servers the policy does not allow is refused before the program
//     starts. An HTTP server needs the program's http MCP capability;
//     without it the session is refused (unsupported.go).
//   - Appended instructions through the protocol's systemPrompt field of
//     session/new in append mode, only when the program advertised
//     sessionCapabilities.systemPrompt at initialize; otherwise the session
//     is refused (unsupported.go), never started without them. The append
//     switch of the provider policy is applied before that, by prompt
//     adaptation.
//   - The workspace rule file is not written: its path is not confirmed
//     from the program's documentation and nothing marks a worktree the
//     runner created, so it is reported unsupported. Skills and hooks have
//     no documented workspace or per-session form and live under the
//     program's configuration folder, which is never written: unsupported.

// ChannelStatus is one rendering verdict, in the vocabulary of the harness
// interaction contract.
type ChannelStatus string

// Channel statuses.
const (
	ChannelApplied      ChannelStatus = "applied"
	ChannelApproximated ChannelStatus = "approximated"
	ChannelUnsupported  ChannelStatus = "unsupported"
)

// Channel names of the rendering record.
const (
	ChannelToolPolicy        = "tool_policy"
	ChannelSandbox           = "sandbox"
	ChannelMCPServers        = "mcp_servers"
	ChannelAppend            = "append"
	ChannelWorkspaceRuleFile = "workspace_rule_file"
	ChannelSkills            = "skills"
	ChannelHooks             = "hooks"
)

// ChannelReport says how one channel reached the program. The session's
// reports are LaunchRecord.Rendering.
type ChannelReport struct {
	Channel   string        `json:"channel"`
	Status    ChannelStatus `json:"status"`
	Mechanism string        `json:"mechanism,omitempty"`
	Note      string        `json:"note,omitempty"`
}

// checkContextPolicy refuses, before the program starts, context the
// provider policy does not allow.
func checkContextPolicy(spec agent.Spec) error {
	if len(spec.MCPServers) == 0 {
		return nil
	}
	return spec.ProviderPolicy.Check(agent.SwitchHookContext)
}

// sessionMCPServers converts the session's MCP servers for session/new. A
// server the program cannot take as given is a typed delivery refusal on
// the MCP server channel: an HTTP server without the program's http
// capability, one whose headers come from a helper command the protocol
// has no field for, or a transport this adapter does not pass.
func sessionMCPServers(servers []agent.MCPServerConfig, caps acp.MCPCapabilities) ([]acp.MCPServer, error) {
	out := make([]acp.MCPServer, 0, len(servers))
	for _, s := range servers {
		switch strings.ToLower(strings.TrimSpace(s.Type)) {
		case "", acp.MCPTransportStdio:
			out = append(out, acp.MCPServer{Name: s.Name, Command: s.Command, Args: append([]string{}, s.Args...), Env: envVariables(s.Env)})
		case acp.MCPTransportHTTP:
			if !caps.HTTP {
				return nil, mcpServerUnsupported(s.Name, "is HTTP and the program did not advertise "+capabilityHTTPMCP+" at initialize")
			}
			if _, helper := agent.ProtectedRuntimeMCPHeadersHelper(s); helper {
				return nil, mcpServerUnsupported(s.Name, "takes its headers from a helper command, which session/new cannot carry")
			}
			out = append(out, acp.MCPServer{Type: acp.MCPTransportHTTP, Name: s.Name, URL: s.URL, Headers: httpHeaders(s.Headers)})
		default:
			return nil, mcpServerUnsupported(s.Name, fmt.Sprintf("has transport %q, which this adapter does not pass", s.Type))
		}
	}
	return out, nil
}

func envVariables(env map[string]string) []acp.EnvVariable {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]acp.EnvVariable, 0, len(keys))
	for _, k := range keys {
		out = append(out, acp.EnvVariable{Name: k, Value: env[k]})
	}
	return out
}

func httpHeaders(headers map[string]string) []acp.HTTPHeader {
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]acp.HTTPHeader, 0, len(keys))
	for _, k := range keys {
		out = append(out, acp.HTTPHeader{Name: k, Value: headers[k]})
	}
	return out
}

// appendedInstructions returns the systemPrompt of session/new for the
// session's appended instructions, or nil when there are none. Without the
// program's advertisement it is a typed delivery refusal: the prompt
// receipt already recorded the instructions as delivered, so the session
// must not start without them.
func appendedInstructions(spec agent.Spec, caps acp.SessionCapabilities) (*acp.SystemPrompt, error) {
	text := spec.SystemPromptAppend
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	if caps.SystemPrompt == nil {
		return nil, appendUnsupported(spec)
	}
	return &acp.SystemPrompt{Mode: acp.SystemPromptAppend, Content: []acp.ContentBlock{acp.TextBlock(text)}}, nil
}

// toolPolicyNote states what permission answers check and what they do not.
const toolPolicyNote = "Only calls the program asks about, and the files the adapter serves, are checked; calls the program runs without asking are not. " +
	"Under a scoped entry, a request the adapter cannot read whole is refused: input keys it does not list, a shell expansion or escape, " +
	"text outside ASCII in a command or a host, a percent-encoded host. " +
	"Entries matched on a tool name rely on a field the protocol does not define and are unproven against the real program. " +
	"A command entry of several words matches only when those words come first and in that order. " +
	"Not covered: symbolic links in the program's own requests; hard links; a synonym flag (git push -f under a --force entry); " +
	"the same words in another order (git push origin main --force under a git push --force entry); " +
	"shell output written to a file (>, >>, tee) under an Edit entry; a shell fetch such as curl under a WebFetch entry; text fed to an interpreter; " +
	"cat of a denied file."

// renderingRecord is the session's rendering record: one report per channel
// the session asked for, and the channels this adapter never delivers.
func renderingRecord(spec agent.Spec) []ChannelReport {
	var out []ChannelReport
	if skipsPermissions(spec) {
		out = append(out, ChannelReport{
			Channel: ChannelToolPolicy, Status: ChannelApplied, Mechanism: flagDangerouslySkipPermits,
			Note: "bypass level with no allow, deny or permission entry",
		})
	} else {
		out = append(out, ChannelReport{
			Channel: ChannelToolPolicy, Status: ChannelApproximated, Mechanism: "session/request_permission answers",
			Note: toolPolicyNote,
		})
	}
	if sandboxed(spec) {
		out = append(out, ChannelReport{
			Channel: ChannelSandbox, Status: ChannelApproximated, Mechanism: flagSandbox,
			Note: "what the program's sandbox enforces is not proven by a fixture",
		})
	}
	if len(spec.MCPServers) > 0 {
		out = append(out, ChannelReport{Channel: ChannelMCPServers, Status: ChannelApplied, Mechanism: "session/new mcpServers"})
	}
	if strings.TrimSpace(spec.SystemPromptAppend) != "" {
		out = append(out, ChannelReport{Channel: ChannelAppend, Status: ChannelApplied, Mechanism: "session/new systemPrompt (append), advertised by the program"})
	}
	return append(out,
		ChannelReport{Channel: ChannelWorkspaceRuleFile, Status: ChannelUnsupported, Note: "not written: its path is not confirmed and no worktree is marked as created for the session"},
		ChannelReport{Channel: ChannelSkills, Status: ChannelUnsupported, Note: "no documented workspace or per-session form"},
		ChannelReport{Channel: ChannelHooks, Status: ChannelUnsupported, Note: "no documented workspace or per-session form"},
	)
}

// newSessionRequest builds session/new for the session: its working
// directory, its MCP servers and its appended instructions.
func newSessionRequest(cwd string, spec agent.Spec, caps acp.AgentCapabilities) (acp.NewSessionRequest, error) {
	servers, err := sessionMCPServers(spec.MCPServers, caps.MCPCapabilities)
	if err != nil {
		return acp.NewSessionRequest{}, err
	}
	prompt, err := appendedInstructions(spec, caps.SessionCapabilities)
	if err != nil {
		return acp.NewSessionRequest{}, err
	}
	return acp.NewSessionRequest{Cwd: cwd, MCPServers: servers, SystemPrompt: prompt}, nil
}
