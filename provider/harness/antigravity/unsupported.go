package antigravity

import (
	"fmt"
	"strings"

	"github.com/RenseiAI/donmai/agent"
)

// Capability refusals.
//
// What the program supports is known only after it has started and
// answered initialize. A session that needs something the program did not
// advertise, or that session/new cannot carry, ends with the shared typed
// delivery refusal, code delivery_unsupported, naming the channel and the
// capability:
//
//	need                                        refusal
//	appended instructions, without              *agent.PromptAdaptationError on
//	sessionCapabilities.systemPrompt            the instructions' prompt channel
//	an HTTP MCP server, without                 *agent.ToolAdaptationError on
//	mcpCapabilities.http                        agent.ToolChannelMCPServer
//	an MCP server whose headers come from a     the same, on the same channel
//	helper command, or a transport this
//	adapter does not pass
//
// The refusal is wrapped with agent.ErrSpawnFailed like every start
// failure, so errors.As finds it and errors.Is still matches
// ErrSpawnFailed. It is returned only after the program has been stopped
// (Provider.start), for a new session and a resumed one alike. Nothing is
// dropped and the session never starts without what it asked for.

// The capabilities the refusals name, as initialize spells them.
const (
	capabilitySystemPrompt = "sessionCapabilities.systemPrompt"
	capabilityHTTPMCP      = "mcpCapabilities.http"
)

// appendUnsupported is the refusal for appended instructions the program
// cannot take: it did not advertise the protocol's system prompt.
func appendUnsupported(spec agent.Spec) *agent.PromptAdaptationError {
	return &agent.PromptAdaptationError{
		Code:    agent.PromptDenialDeliveryUnsupported,
		Channel: appendChannel(agent.EnsurePromptPlan(spec)),
		Detail: "the program did not advertise " + capabilitySystemPrompt +
			" at initialize, so the session's appended instructions have no system prompt append to travel in; the session was not started without them",
	}
}

// appendChannel names the first prompt channel whose content travels in
// the appended instructions: the harness protocol, appended base
// instructions, then the role intent. A plan with none of them (appended
// text set directly) is the harness protocol, as the legacy projection of
// agent.EnsurePromptPlan has it.
func appendChannel(plan agent.PromptPlan) agent.PromptChannel {
	switch {
	case carriesText(plan.HarnessProtocol):
		return agent.PromptChannelHarnessProtocol
	case plan.BaseInstructions.Strategy == agent.BaseInstructionsAppend && carriesText(plan.BaseInstructions.Content):
		return agent.PromptChannelBaseInstructions
	case carriesText(plan.RoleIntent):
		return agent.PromptChannelRoleIntent
	default:
		return agent.PromptChannelHarnessProtocol
	}
}

func carriesText(c *agent.PromptContent) bool {
	return c != nil && strings.TrimSpace(c.Text) != ""
}

// mcpServerUnsupported is the refusal for an MCP server session/new cannot
// carry to the program; why says what it lacks.
func mcpServerUnsupported(server, why string) *agent.ToolAdaptationError {
	return &agent.ToolAdaptationError{
		Code:    agent.ToolDenialDeliveryUnsupported,
		Channel: agent.ToolChannelMCPServer,
		Detail:  fmt.Sprintf("MCP server %q %s", server, why),
	}
}
