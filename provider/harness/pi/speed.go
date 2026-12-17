package pi

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/RenseiAI/donmai/agent"
)

// Service speed for the neutral speed values (agent.SpeedLevel).
//
// pi fronts many providers and has no speed setting of its own, so the
// harness forwards the provider's own request field through the policy
// extension: the extension merges the pinned {key: value} into every
// request payload pi builds for the injected provider (its
// before_provider_request hook, whose return value replaces the payload).
// The field is forwarded only where the provider documents it:
//
//   - Anthropic Messages, direct: the top-level speed field; "fast" selects
//     the faster output mode on the models that offer it.
//   - OpenAI Responses and Chat Completions, direct: the service_tier
//     field; "priority" selects the faster tier. pi's own OpenAI request
//     builders forward a service tier under the same key and price it.
//
// Every other cell — a gateway, an aggregator, a local server, another
// protocol, or a model pi serves through one of its built-in providers
// rather than the injected one — has no field this harness can vouch for,
// so a requested speed is refused before the child starts rather than run
// at the standard speed. Neither provider documents a tier above fast, so
// ultrafast is refused too.
const (
	piSpeedParamEnvVar = "DONMAI_PI_SPEED_PARAM"

	anthropicSpeedKey  = "speed"
	anthropicSpeedFast = "fast"
	openAIServiceTier  = "service_tier"
	openAITierPriority = "priority"
)

// speedWireKey returns the request field the session's provider takes a
// speed on, and the default value for agent.SpeedFast, or ok=false when the
// cell has none this harness can vouch for.
func speedWireKey(spec agent.Spec) (key, fastValue string, ok bool) {
	ep := spec.Endpoint
	if ep == nil || ep.Host != agent.HostDirect || !injectedProviderSelected(spec) {
		return "", "", false
	}
	switch {
	case ep.Company == agent.CompanyAnthropic && ep.Protocol == agent.ProtoAnthropicMessages:
		return anthropicSpeedKey, anthropicSpeedFast, true
	case ep.Company == agent.CompanyOpenAI && (ep.Protocol == agent.ProtoOpenAIResponses || ep.Protocol == agent.ProtoOpenAIChat):
		return openAIServiceTier, openAITierPriority, true
	}
	return "", "", false
}

// resolveSpeedPin returns the {key: value} pi forwards for spec's speed, or
// nil when the session asks for no speed change (Speed empty or standard).
// Spec.SpeedParam, when present, overrides the default value; it must carry
// the provider's own key (service_tier also accepts serviceTier) with a
// non-empty string. A SpeedParam without that key, an unknown Speed,
// ultrafast, and a requested speed on a cell with no speed field are all
// refused.
func resolveSpeedPin(spec agent.Spec) (map[string]string, error) {
	if spec.Speed != "" && !spec.Speed.Known() {
		return nil, fmt.Errorf("pi: speed %q is not one of standard, fast, ultrafast", spec.Speed)
	}
	if !spec.Speed.Requested() {
		return nil, nil
	}
	key, fastValue, ok := speedWireKey(spec)
	if !ok {
		return nil, fmt.Errorf("pi: speed %q needs a direct Anthropic Messages or OpenAI endpoint served by the injected provider; this cell has no speed field", spec.Speed)
	}
	if len(spec.SpeedParam) > 0 {
		keys := []string{key}
		if key == openAIServiceTier {
			keys = append(keys, "serviceTier")
		}
		for _, k := range keys {
			raw, present := spec.SpeedParam[k]
			if !present {
				continue
			}
			value, isString := raw.(string)
			if !isString || strings.TrimSpace(value) == "" {
				return nil, fmt.Errorf("pi: speedParam.%s must be a non-empty string, got %T", k, raw)
			}
			return map[string]string{key: strings.TrimSpace(value)}, nil
		}
		return nil, fmt.Errorf("pi: speedParam for speed %q carries no %s, the field this endpoint takes", spec.Speed, key)
	}
	if spec.Speed == agent.SpeedFast {
		return map[string]string{key: fastValue}, nil
	}
	return nil, fmt.Errorf("pi: speed %q has no %s value on this endpoint (fast is the fastest)", spec.Speed, key)
}

// speedPinEnv is the DONMAI_PI_SPEED_PARAM entry: the JSON {key: value} the
// extension merges into each request, or empty when none is requested.
// Always exported, so a value inherited from the spawning environment can
// never stand in for the session's speed. Spawn and Resume refuse an
// unresolvable speed before the child env is built.
func speedPinEnv(spec agent.Spec) string {
	value := ""
	if pin, err := resolveSpeedPin(spec); err == nil && len(pin) > 0 {
		if b, err := json.Marshal(pin); err == nil {
			value = string(b)
		}
	}
	return piSpeedParamEnvVar + "=" + value
}
