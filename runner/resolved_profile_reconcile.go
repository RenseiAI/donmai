package runner

import (
	"encoding/json"
	"fmt"

	"github.com/RenseiAI/donmai/agent"
)

// resolvedProfileWire mirrors the JSON wire shape of the daemon's
// SessionResolvedProfile (daemon/session_detail.go) — the subset of fields
// this reconciliation needs. It is duplicated here rather than imported
// because package daemon already imports package runner (daemon/
// mutation_apply.go); importing daemon back from runner would cycle. The
// shared contract is the JSON field names, not the Go type.
type resolvedProfileWire struct {
	Harness         string                 `json:"harness,omitempty"`
	Provider        string                 `json:"provider,omitempty"`
	Runner          string                 `json:"runner,omitempty"`
	Model           string                 `json:"model,omitempty"`
	Effort          string                 `json:"effort,omitempty"`
	Speed           string                 `json:"speed,omitempty"`
	SpeedParam      map[string]any         `json:"speedParam,omitempty"`
	CredentialID    string                 `json:"credentialId,omitempty"`
	ProviderConfig  map[string]any         `json:"providerConfig,omitempty"`
	ContextWindow   int                    `json:"contextWindow,omitempty"`
	MaxOutputTokens int                    `json:"maxOutputTokens,omitempty"`
	Endpoint        *agent.EndpointBinding `json:"endpoint,omitempty"`
	AuthMode        string                 `json:"authMode,omitempty"`
}

// ReconcileResolvedProfile applies the platform's per-session model/provider
// resolution to qw.ResolvedProfile: a non-empty modelProfileJSON (the richer
// ADR-2026-05-12 worktype+model-profile routing shape) supersedes
// Provider/Model/Effort — except that a model profile with no mode leaves the
// resolved profile's effort in force; otherwise a non-empty
// resolvedProfileJSON is applied verbatim. Both are raw JSON — see resolvedProfileWire's doc comment for why
// this package cannot decode the daemon's own typed
// SessionModelProfile/SessionResolvedProfile.
//
// This is the exact reconciliation afcli.detailToQueuedWork applies for the
// spawned child (donmai agent run); it now also runs inside the daemon's
// preflight compiler (ProviderView.PreflightExecution): before this, preflight
// only ever saw QueuedWork.ResolvedProfile as embedded (or absent) in
// OperationalPayload, while the spawned child
// authoritatively overwrote qw.ResolvedProfile — Model, Effort,
// ProviderConfig, and Endpoint identity, all genuine authority-digest fields
// — from SessionDetail's sibling ResolvedProfile/ModelProfile fields, which
// preflight never received. The host-compiled plan and the child's
// materialized Spec must derive Model/Effort/ProviderConfig/Endpoint from
// the identical inputs via the identical logic, or ApplyPreparedHarness's
// authority digest can never agree even when nothing genuinely changed
// between preflight and spawn. Ordering: call this AFTER QueuedWork has been
// built from OperationalPayload (or its zero value, when absent) and BEFORE
// computing or applying a PreparedHarness plan.
func ReconcileResolvedProfile(qw QueuedWork, modelProfileJSON, resolvedProfileJSON json.RawMessage) (QueuedWork, error) {
	if len(modelProfileJSON) > 0 {
		var mp ResolvedModelProfile
		if err := json.Unmarshal(modelProfileJSON, &mp); err != nil {
			return qw, fmt.Errorf("runner: decode model profile: %w", err)
		}
		qw.ResolvedProfile = mp.ToResolvedProfile()
		if len(resolvedProfileJSON) == 0 {
			return qw, nil
		}
		rp, err := decodeResolvedProfileWire(resolvedProfileJSON)
		if err != nil {
			return qw, err
		}
		if rp.CredentialID != "" {
			qw.ResolvedProfile.CredentialID = rp.CredentialID
		}
		// Effort: the model profile's mode is authoritative when it carries
		// one. When it does not, the resolved profile's effort is the
		// configured value — dropping it here would run the session at a
		// harness default nobody chose.
		if qw.ResolvedProfile.Effort == "" && rp.Effort != "" {
			qw.ResolvedProfile.Effort = agent.EffortLevel(rp.Effort)
		}
		// Speed: the model profile carries no speed, so the resolved
		// profile's value is the configured one.
		qw.ResolvedProfile.Speed = agent.SpeedLevel(rp.Speed)
		qw.ResolvedProfile.SpeedParam = rp.SpeedParam
		if rp.ProviderConfig != nil {
			qw.ResolvedProfile.ProviderConfig = rp.ProviderConfig
		}
		qw.ResolvedProfile.ProviderConfig = rp.foldLimits(qw.ResolvedProfile.ProviderConfig, mp.MaxOutputTokens)
		endpoint, err := reconciledEndpointBinding(rp.Endpoint)
		if err != nil {
			return qw, err
		}
		qw.ResolvedProfile.Endpoint = endpoint
		qw.ResolvedProfile.AuthMode = agent.AuthMode(rp.AuthMode)
		return qw, nil
	}
	if len(resolvedProfileJSON) == 0 {
		return qw, nil
	}
	rp, err := decodeResolvedProfileWire(resolvedProfileJSON)
	if err != nil {
		return qw, err
	}
	endpoint, err := reconciledEndpointBinding(rp.Endpoint)
	if err != nil {
		return qw, err
	}
	qw.ResolvedProfile = ResolvedProfile{
		Harness:        rp.Harness,
		Provider:       agent.ProviderName(rp.Provider),
		Runner:         rp.Runner,
		Model:          rp.Model,
		Effort:         agent.EffortLevel(rp.Effort),
		Speed:          agent.SpeedLevel(rp.Speed),
		SpeedParam:     rp.SpeedParam,
		CredentialID:   rp.CredentialID,
		ProviderConfig: rp.foldLimits(rp.ProviderConfig, 0),
		Endpoint:       endpoint,
		AuthMode:       agent.AuthMode(rp.AuthMode),
	}
	return qw, nil
}

func decodeResolvedProfileWire(raw json.RawMessage) (resolvedProfileWire, error) {
	var rp resolvedProfileWire
	if err := json.Unmarshal(raw, &rp); err != nil {
		return resolvedProfileWire{}, fmt.Errorf("runner: decode resolved profile: %w", err)
	}
	return rp, nil
}

// reconciledEndpointBinding applies the same fail-closed BaseURL shape check
// afcli.detailEndpointBinding runs at spawn time (agent.
// ValidateEndpointBindingBaseURL: absolute http(s), no userinfo, https for
// any non-loopback host) so a malformed BaseURL is rejected here — at
// preflight — rather than reaching ApplyPreparedHarness as an undiagnosable
// authority-digest mismatch.
func reconciledEndpointBinding(in *agent.EndpointBinding) (*agent.EndpointBinding, error) {
	if in == nil {
		return nil, nil
	}
	if err := agent.ValidateEndpointBindingBaseURL(in.BaseURL); err != nil {
		return nil, fmt.Errorf("resolved profile endpoint: %w", err)
	}
	out := *in
	if in.UnitPrices != nil {
		prices := *in.UnitPrices
		out.UnitPrices = &prices
	}
	if in.RoutingPreference != nil {
		pref := *in.RoutingPreference
		pref.Order = append([]string(nil), in.RoutingPreference.Order...)
		pref.Only = append([]string(nil), in.RoutingPreference.Only...)
		out.RoutingPreference = &pref
	}
	return &out, nil
}

// foldLimits folds the resolvedProfile's top-level model limits into pc under
// the keys ResolvedModelProfile.ToResolvedProfile uses, so a provider reads
// one key regardless of which wire field carried the value.
//
// contextWindow fills the key only when pc does not already carry it.
//
// The output limit has an explicit precedence, because it is run
// configuration a session must not lose to an incidental provider-config
// entry: a positive top-level maxOutputTokens wins; otherwise a positive
// modelProfileMaxOutput (the model profile's maxOutputTokens — the
// resolvedProfile's providerConfig replaces the model profile's whole
// provider config, so the value is passed here rather than read back from
// pc); otherwise pc's own value stands. A non-positive or non-numeric pc
// value therefore never disables a configured limit, and on its own the
// harnesses read it as "no limit".
func (rp resolvedProfileWire) foldLimits(pc map[string]any, modelProfileMaxOutput int) map[string]any {
	pc = providerConfigWithPositiveInt(pc, "contextWindow", rp.ContextWindow)
	limit := rp.MaxOutputTokens
	if limit <= 0 {
		limit = modelProfileMaxOutput
	}
	if limit <= 0 {
		return pc
	}
	out := make(map[string]any, len(pc))
	for k, v := range pc {
		out[k] = v
	}
	out["maxOutputTokens"] = limit
	return out
}

// providerConfigWithPositiveInt folds a positive value into pc under key. A
// no-op when value is not positive. An explicit providerConfig entry (or a
// modelProfile-derived one) wins over the top-level wire field — but only
// when that entry is itself a positive, whole number. A stale or malformed
// entry (non-numeric, fractional, non-positive) is dropped, so a configured
// top-level window is never shadowed into an unexplained spawn refusal — and
// a stale entry on its own never survives as a value no harness would honor.
// pc is never mutated; a copy is returned when the key is added, replaced,
// or dropped.
func providerConfigWithPositiveInt(pc map[string]any, key string, value int) map[string]any {
	if existing, ok := pc[key]; ok && positiveProviderConfigValue(existing) > 0 {
		return pc
	}
	if value <= 0 {
		if _, ok := pc[key]; !ok {
			return pc
		}
		out := make(map[string]any, len(pc))
		for k, v := range pc {
			if k == key {
				continue
			}
			out[k] = v
		}
		return out
	}
	// CodeQL (go/allocation-size-overflow) flags an unbounded +1 capacity hint
	// as a possible allocation-size overflow; len(pc) alone is a safe hint and
	// the map still grows correctly when the key is inserted.
	out := make(map[string]any, len(pc))
	for k, v := range pc {
		if k == key {
			continue
		}
		out[k] = v
	}
	out[key] = value
	return out
}

// positiveProviderConfigValue reads a token count (context window, output
// limit) from a provider-config entry using the same rule the harnesses
// apply when they read it back (the pi harness's positiveProviderConfigInt
// idiom): int/int64/float64 are accepted, JSON decoding yields float64 for
// numbers. Missing, non-numeric, fractional, or non-positive returns 0 — so
// only a value the harness would honor keeps the top-level wire field from
// folding in.
func positiveProviderConfigValue(v any) int {
	var n int
	switch n2 := v.(type) {
	case int:
		n = n2
	case int64:
		n = int(n2)
	case float64:
		if n2 != float64(int(n2)) || float64(int(n2)) != n2 {
			return 0
		}
		n = int(n2)
	default:
		return 0
	}
	if n <= 0 {
		return 0
	}
	return n
}
