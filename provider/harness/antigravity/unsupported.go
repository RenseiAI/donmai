package antigravity

import (
	"errors"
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

// recordRefusal re-records the session's adaptation receipts for a
// refusal err from newSessionRequest, so neither says more than happened.
// Before the program started, prompt and tool adaptation recorded the
// instructions as delivered through the system prompt append and the MCP
// servers as admitted through session/new, both ready; the refusal means
// no session started, so neither plan was carried out. Each receipt is
// recorded again in the shape adaptation itself writes for a plan it did
// not carry out: decision "denied", with the other entries as planned.
// On the refused channel's receipt every entry on the refused delivery is
// also denied with delivery_unsupported; the other receipt keeps its
// entries, since nothing on it was refused. Both go through the same
// callbacks (Spec.OnPromptAdapted, Spec.OnToolLifecycleAdapted), which
// only the session's own adaptation sets; a session without them records
// nothing. err is returned unchanged, with a failure to record appended.
func recordRefusal(spec agent.Spec, err error) error {
	var prompt *agent.PromptAdaptationError
	var tool *agent.ToolAdaptationError
	promptRefused, toolRefused := errors.As(err, &prompt), errors.As(err, &tool)
	if !promptRefused && !toolRefused {
		return err
	}
	if spec.PromptReceipt != nil && spec.OnPromptAdapted != nil {
		if recErr := spec.OnPromptAdapted(refusedPromptReceipt(*spec.PromptReceipt, promptRefused)); recErr != nil {
			return fmt.Errorf("%w (recording the refusal in the prompt receipt failed: %v)", err, recErr)
		}
	}
	if spec.ToolLifecycleReceipt != nil && spec.OnToolLifecycleAdapted != nil {
		if recErr := spec.OnToolLifecycleAdapted(refusedToolReceipt(*spec.ToolLifecycleReceipt, toolRefused)); recErr != nil {
			return fmt.Errorf("%w (recording the refusal in the tool receipt failed: %v)", err, recErr)
		}
	}
	return err
}

// refusedPromptReceipt is ready as denied; when the append was the
// refused delivery, its entries are denied too.
func refusedPromptReceipt(ready agent.PromptDeliveryReceipt, refused bool) agent.PromptDeliveryReceipt {
	out := ready
	out.Decision = "denied"
	out.Entries = append([]agent.PromptDeliveryEntry(nil), ready.Entries...)
	for i := range out.Entries {
		if e := &out.Entries[i]; refused && e.Delivery == agent.PromptDeliveryACPSystemPromptAppend {
			e.Outcome, e.Delivery, e.DenialCode = agent.PromptOutcomeDenied, "", agent.PromptDenialDeliveryUnsupported
		}
	}
	return out
}

// refusedToolReceipt is ready as denied; when an MCP server was refused,
// the MCP server entries are denied too.
func refusedToolReceipt(ready agent.ToolLifecycleReceipt, refused bool) agent.ToolLifecycleReceipt {
	out := ready
	out.Decision = "denied"
	out.Entries = append([]agent.ToolLifecycleEntry(nil), ready.Entries...)
	for i := range out.Entries {
		if e := &out.Entries[i]; refused && e.Channel == agent.ToolChannelMCPServer {
			e.Outcome, e.Delivery, e.DenialCode = agent.ToolOutcomeDenied, "", agent.ToolDenialDeliveryUnsupported
		}
	}
	return out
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
