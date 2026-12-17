package claude

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/RenseiAI/donmai/agent"
)

// Claude fast mode for the neutral speed values (agent.SpeedLevel).
//
// The Messages API selects fast output with the top-level request field
// speed: "fast" (premium-priced; the response reports the speed it used in
// usage.speed). The claude CLI does not expose that field as a flag: it
// sends it when the session runs with the fastMode setting on. In print
// mode the CLI requires that opt-in on the session's own --settings layer
// (`claude -p --settings '{"fastMode": true}'`); without it, the stream-json
// result reports fast_mode_state "off" with fast_mode_disabled_reason
// "sdk_opt_in_required". Verified against Claude Code 2.1.347: with the
// setting, the init and result lines report fast_mode_state "on", and every
// result line's usage.speed reports the speed the API actually served.
//
// The CLI falls back to the standard speed on its own, without failing the
// turn, when the model has no fast mode, the account cannot pay for it, the
// organization disabled it, or the fast rate limit is hit. That is why the
// headless lane echoes usage.speed as an effective setting (see
// clijsonl.SpawnBinaryWithRequestedSpeed): a fallback shows as a mismatch
// instead of passing for a fast session.
//
// There is no faster tier than fast, so ultrafast is refused.
const (
	claudeFastModeSettingKey = "fastMode"
	anthropicSpeedFast       = "fast"
)

// resolveFastMode reports whether spec asks the claude CLI for fast mode.
// It returns false with no error when the session asks for no speed change
// (Speed empty or standard). Spec.SpeedParam, when present, must name the
// fast mode explicitly: the Messages API wire key speed with the value
// "fast", or the CLI setting fastMode set to true. Any other SpeedParam, an
// unknown Speed, and ultrafast are refused rather than run at the standard
// speed.
func resolveFastMode(spec agent.Spec) (bool, error) {
	if spec.Speed != "" && !spec.Speed.Known() {
		return false, fmt.Errorf("claude: speed %q is not one of standard, fast, ultrafast", spec.Speed)
	}
	if !spec.Speed.Requested() {
		return false, nil
	}
	if len(spec.SpeedParam) > 0 {
		if raw, ok := spec.SpeedParam["speed"]; ok {
			value, isString := raw.(string)
			if !isString || strings.TrimSpace(value) != anthropicSpeedFast {
				return false, fmt.Errorf("claude: speedParam.speed must be %q, the only speed the claude CLI can select, got %v", anthropicSpeedFast, raw)
			}
			return true, nil
		}
		if raw, ok := spec.SpeedParam[claudeFastModeSettingKey]; ok {
			if on, isBool := raw.(bool); !isBool || !on {
				return false, fmt.Errorf("claude: speedParam.%s must be true, got %v", claudeFastModeSettingKey, raw)
			}
			return true, nil
		}
		return false, fmt.Errorf("claude: speedParam for speed %q carries neither speed nor %s", spec.Speed, claudeFastModeSettingKey)
	}
	if spec.Speed == agent.SpeedFast {
		return true, nil
	}
	return false, fmt.Errorf("claude: speed %q has no Claude equivalent (fast is the fastest mode)", spec.Speed)
}

// requestedClaudeSpeed is the speed value the API reports in usage.speed for
// a session that resolves to fast mode, or "" when none is requested.
func requestedClaudeSpeed(spec agent.Spec) string {
	if fast, err := resolveFastMode(spec); err == nil && fast {
		return anthropicSpeedFast
	}
	return ""
}

// withFastModeSetting adds "fastMode": true to a --settings JSON object
// string when spec resolves to fast mode, and returns settingsJSON unchanged
// otherwise. An empty settingsJSON is an empty object. Spawn and Resume
// refuse an unresolvable speed before any argv is built, so an error from
// resolveFastMode here can only follow that refusal.
func withFastModeSetting(settingsJSON string, spec agent.Spec) (string, error) {
	if fast, err := resolveFastMode(spec); err != nil || !fast {
		return settingsJSON, nil
	}
	settings := map[string]any{}
	if strings.TrimSpace(settingsJSON) != "" {
		if err := json.Unmarshal([]byte(settingsJSON), &settings); err != nil {
			return "", fmt.Errorf("claude: add fast mode to settings: %w", err)
		}
	}
	settings[claudeFastModeSettingKey] = true
	out, err := json.Marshal(settings)
	if err != nil {
		return "", fmt.Errorf("claude: add fast mode to settings: %w", err)
	}
	return string(out), nil
}

// headlessSettingsJSON is the --settings string the headless lane passes on
// the spawn and on every between-turn --resume: the routing pin (when the
// session carries routing of its own) plus fastMode (when the session asks
// for fast mode). It is "" when there is neither, so a host-login spawn at
// the standard speed keeps its argv byte-identical.
func headlessSettingsJSON(spec agent.Spec) string {
	settings := ""
	if pin := pinnedRoutingEnv(spec); len(pin) > 0 {
		if pinJSON, err := marshalRoutingPin(pin); err == nil {
			settings = pinJSON
		}
		// A pin that cannot be marshalled (string maps never fail in
		// practice) still spawns: the process environment the pin mirrors
		// remains, and failing the spawn would lie about what happened.
	}
	if withFast, err := withFastModeSetting(settings, spec); err == nil {
		settings = withFast
	}
	return settings
}
