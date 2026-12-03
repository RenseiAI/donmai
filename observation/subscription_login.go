package observation

import (
	"errors"
	"fmt"
	"math"
)

// KindSubscriptionLogin is kind 1: a subscription login a harness signs in with.
const KindSubscriptionLogin = "subscription-login"

// Closed vocabularies of the subscription-login kind. Harness ids and
// window kinds are the agent package's UsageHarness* and UsageWindow*.
var (
	harnesses   = []string{"codex", "claude", "muse", "antigravity"}
	windowKinds = []string{"session", "weekly", "monthly", "other"}
)

// Subscription providers, allowance units and billing modes.
const (
	ProviderOpenAIChatGPT   = "openai-chatgpt"
	ProviderAnthropicClaude = "anthropic-claude"
	ProviderMuse            = "muse"
	// ProviderGoogleAntigravity issues the subscription the Antigravity
	// program signs in with. Its plans are GoogleAntigravityPlans.
	ProviderGoogleAntigravity = "google-antigravity"

	UnitPercent = "percent"
	UnitTokens  = "tokens"

	BillingAllowance  = "allowance"
	BillingCredits    = "credits"
	BillingOverage    = "overage"
	BillingAPIMetered = "api-metered"
	BillingUnknown    = "unknown"
)

// Public access-program vocabulary for subscription-login evidence. The
// program family, tiers, states and model allowlist are shared with the
// harness detector; observation owns the list so encoding stays independent
// of provider code.
const (
	AccessProgramDaybreak = "daybreak"
	AccessProgramTierBlue = "blue"
	AccessProgramTierRed  = "red"

	AccessProgramEnabled    = "enabled"
	AccessProgramNotEnabled = "notEnabled"
	AccessProgramUnknown    = "unknown"
)

// GoogleAntigravityPlans are the plan slugs of ProviderGoogleAntigravity,
// one per plan named on the provider's public plans page as read on
// 2026-12-02: Google AI Ultra, Google AI Pro, the Google AI Pro trial,
// Google AI Plus, Free, and Gemini Enterprise. A plan outside this list is
// not reported for that provider.
var GoogleAntigravityPlans = []string{"ultra", "pro", "pro-trial", "plus", "free", "enterprise"}

var accessProgramModels = map[string]bool{
	"gpt-6.2-sol": true, "gpt-6.2-astra": true, "gpt-6-astra": true, "gpt-6.1-sol": true,
	"gpt-6.1-terra": true, "gpt-6-sol": true, "gpt-6-luna": true, "gpt-5.6-sol": true,
	"gpt-5.6-terra": true, "gpt-5.6-luna": true, "gpt-daybreak-blue-latest": true,
	"gpt-daybreak-red-latest": true, "gpt-5.5": true, "codex-auto-review": true,
}

// IsAccessProgramModel reports whether m is public access-program evidence.
// Only exact allowlist members may reach the wire; private aliases, even
// when syntactically valid slugs, are dropped.
func IsAccessProgramModel(m string) bool { return accessProgramModels[m] }

// AccessProgram is one program-evidence group on the wire. Tier is set
// only on an enabled group; Models is never nil on the wire.
type AccessProgram struct {
	ProgramID string   `json:"programId"`
	State     string   `json:"state"`
	Tier      string   `json:"tier,omitempty"`
	Models    []string `json:"models"`
}

// SubscriptionLogin is the closed attribute schema of a subscription login.
// The account id is not an attribute: it reaches the wire only hashed, as
// the item's itemKey.
type SubscriptionLogin struct {
	Harness        string          `json:"harness" disclosure:"enum"`
	Provider       string          `json:"provider" disclosure:"enum"`
	Plan           string          `json:"plan,omitempty" disclosure:"public"`
	Allowances     []Allowance     `json:"allowances" disclosure:"public"`
	Billing        Billing         `json:"billing" disclosure:"enum"`
	AccessPrograms []AccessProgram `json:"accessPrograms" disclosure:"public"`
}

// Allowance is one allowance the account holds, with its windows.
type Allowance struct {
	ID      string   `json:"id"`
	Unit    string   `json:"unit"`
	Windows []Window `json:"windows"`
}

// Window is one rolling window of an allowance. Used is a percentage for
// a percent allowance; Limit is set only for a tokens allowance.
type Window struct {
	ID                 string   `json:"id"`
	Kind               string   `json:"kind"`
	Used               float64  `json:"used"`
	Limit              *float64 `json:"limit,omitempty"`
	ResetsAt           string   `json:"resetsAt,omitempty"`
	WindowDurationMins *int     `json:"windowDurationMins,omitempty"`
}

// Billing is what happens past the included allowance.
type Billing struct {
	Mode           string   `json:"mode"`
	CreditsBalance *float64 `json:"creditsBalance,omitempty"`
}

func (SubscriptionLogin) kindID() string { return KindSubscriptionLogin }

func finiteNonNegative(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 }

func (s SubscriptionLogin) normalize() (Attributes, error) {
	switch {
	case !oneOf(s.Harness, harnesses...):
		return nil, fmt.Errorf("harness %q is not allowed", s.Harness)
	case !oneOf(s.Provider, ProviderOpenAIChatGPT, ProviderAnthropicClaude, ProviderMuse, ProviderGoogleAntigravity):
		return nil, fmt.Errorf("provider %q is not allowed", s.Provider)
	case s.Plan != "" && !slugPattern.MatchString(s.Plan):
		return nil, errors.New("plan is not a lowercase slug")
	case !oneOf(s.Billing.Mode, BillingAllowance, BillingCredits, BillingOverage, BillingAPIMetered, BillingUnknown):
		return nil, fmt.Errorf("billing mode %q is not allowed", s.Billing.Mode)
	case s.Billing.CreditsBalance != nil && !finiteNonNegative(*s.Billing.CreditsBalance):
		return nil, errors.New("credits balance is not a finite non-negative number")
	}
	out := s
	if s.Provider == ProviderGoogleAntigravity && !oneOf(s.Plan, GoogleAntigravityPlans...) {
		out.Plan = ""
	}
	out.Allowances = make([]Allowance, 0, len(s.Allowances))
	for _, a := range s.Allowances {
		if !slugPattern.MatchString(a.ID) || !oneOf(a.Unit, UnitPercent, UnitTokens) {
			return nil, fmt.Errorf("allowance %q has a bad id or unit", a.ID)
		}
		windows := make([]Window, 0, len(a.Windows))
		for _, w := range a.Windows {
			if err := w.validate(a.Unit); err != nil {
				return nil, fmt.Errorf("allowance %q: %w", a.ID, err)
			}
			windows = append(windows, w)
		}
		a.Windows = windows
		out.Allowances = append(out.Allowances, a)
	}
	programs := make([]AccessProgram, 0, len(s.AccessPrograms))
	for _, g := range s.AccessPrograms {
		if g.ProgramID != AccessProgramDaybreak {
			continue
		}
		models := make([]string, 0, len(g.Models))
		for _, m := range g.Models {
			if IsAccessProgramModel(m) {
				models = append(models, m)
			}
		}
		state, tier := g.State, g.Tier
		switch state {
		case AccessProgramEnabled:
			if !oneOf(tier, AccessProgramTierBlue, AccessProgramTierRed) || len(models) == 0 {
				state, tier = AccessProgramUnknown, ""
			}
		case AccessProgramNotEnabled, AccessProgramUnknown:
			tier = ""
		default:
			state, tier = AccessProgramUnknown, ""
		}
		programs = append(programs, AccessProgram{ProgramID: AccessProgramDaybreak, State: state, Tier: tier, Models: models})
	}
	out.AccessPrograms = programs
	return out, nil
}

// ErrWindowID refuses a window whose id is not a lowercase slug.
var ErrWindowID = errors.New("window id is not a lowercase slug")

func (w Window) validate(unit string) error {
	switch {
	case !slugPattern.MatchString(w.ID):
		return ErrWindowID
	case !oneOf(w.Kind, windowKinds...):
		return fmt.Errorf("window kind %q is not allowed", w.Kind)
	case !finiteNonNegative(w.Used) || (unit == UnitPercent && w.Used > 100):
		return errors.New("window used is out of range")
	case w.Limit != nil && (unit == UnitPercent || !finiteNonNegative(*w.Limit)):
		return errors.New("window limit is set on a percent window or out of range")
	case w.ResetsAt != "" && !validTime(w.ResetsAt):
		return errors.New("window resetsAt is not RFC3339")
	case w.WindowDurationMins != nil && *w.WindowDurationMins <= 0:
		return errors.New("window duration is not positive")
	}
	return nil
}
