package codex

import (
	"fmt"
	"strings"

	"github.com/RenseiAI/donmai/agent"
)

// Codex service tiers for the neutral speed values (agent.SpeedLevel).
//
// The app-server accepts a free-form serviceTier string on thread/start,
// thread/resume and turn/start (codex app-server generate-json-schema,
// codex-cli 0.177.4), and the CLI reads the same value from the
// service_tier config key. The accepted ids are model-catalog driven: each
// model lists its serviceTiers, and in 0.177.4 they are "priority" (shown as
// Fast) and, on some models, "ultrafast". "fast" is accepted as a legacy
// alias of "priority" (thread/start echoes serviceTier=priority for it); an
// unknown id is dropped without an error, which is why this harness refuses
// any neutral value it cannot map rather than passing it through.
const (
	codexServiceTierFast      = "priority"
	codexServiceTierUltrafast = "ultrafast"
)

// speedParamServiceTierKeys are the Spec.SpeedParam keys the codex harness
// reads a service tier from: the provider's wire name and the app-server's
// camelCase field name.
var speedParamServiceTierKeys = []string{"service_tier", "serviceTier"}

// resolveServiceTier returns the Codex service tier for spec, or "" when the
// session asks for no speed change (Speed empty or standard). Spec.SpeedParam,
// when present, overrides the default mapping; a SpeedParam that carries no
// usable service tier is refused rather than ignored, as is an unknown Speed.
func resolveServiceTier(spec agent.Spec) (string, error) {
	if spec.Speed != "" && !spec.Speed.Known() {
		return "", fmt.Errorf("codex: speed %q is not one of standard, fast, ultrafast", spec.Speed)
	}
	if !spec.Speed.Requested() {
		return "", nil
	}
	if len(spec.SpeedParam) > 0 {
		for _, key := range speedParamServiceTierKeys {
			raw, ok := spec.SpeedParam[key]
			if !ok {
				continue
			}
			tier, isString := raw.(string)
			if !isString || strings.TrimSpace(tier) == "" {
				return "", fmt.Errorf("codex: speedParam.%s must be a non-empty string, got %T", key, raw)
			}
			return strings.TrimSpace(tier), nil
		}
		return "", fmt.Errorf("codex: speedParam for speed %q carries no service_tier the codex harness can apply", spec.Speed)
	}
	switch spec.Speed {
	case agent.SpeedFast:
		return codexServiceTierFast, nil
	case agent.SpeedUltrafast:
		return codexServiceTierUltrafast, nil
	}
	return "", fmt.Errorf("codex: speed %q has no codex service tier", spec.Speed)
}

// serviceTierParam stamps the resolved service tier onto an app-server
// request. Spawn and Resume refuse an invalid speed before any request is
// built, so an error here can only follow that refusal; nothing is sent.
func serviceTierParam(params map[string]any, spec agent.Spec) {
	if tier, err := resolveServiceTier(spec); err == nil && tier != "" {
		params["serviceTier"] = tier
	}
}
