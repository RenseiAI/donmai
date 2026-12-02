package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
)

// Provider policy block.
//
// A control plane (or any launcher) may attach a versioned policy block to a
// session's launch input. The block says, per switch, whether this session —
// for its provider, harness and login type — may do a given optional thing.
// The runner never reads a policy registry and never decides policy: it
// applies only what the block allows, refuses locally as a second line, and
// reports each refusal in the session's events with the switch name.
//
// Rules the type enforces:
//
//   - No block (a nil *ProviderPolicy) is today's behaviour, exactly. Every
//     query on a nil policy answers "allowed".
//   - A block that names a switch as off, or that does not name a known
//     switch at all, denies it. The block is a closed allow list: the runner
//     never widens it.
//   - A switch name this runner does not know is ignored and logged once.
//   - A malformed block (wrong version, empty digest, a value other than
//     "on" or "off", invalid JSON) fails the launch with a *ProviderPolicyError.
//     There is no silent default.

// ProviderPolicyVersion is the only block version this runner understands.
const ProviderPolicyVersion = "provider-policy/v1"

// PolicySwitch names one thing a provider policy can allow or forbid.
type PolicySwitch string

// The switch names. Each is a stable wire string.
const (
	// SwitchHeadlessSessions permits headless sessions on this login type.
	SwitchHeadlessSessions PolicySwitch = "headless_sessions"
	// SwitchCompletionLane permits a non-agentic single completion through
	// a harness login.
	SwitchCompletionLane PolicySwitch = "completion_lane"
	// SwitchBackgroundUse permits background work that no user session
	// started.
	SwitchBackgroundUse PolicySwitch = "background_use"
	// SwitchCacheKeepalive permits requests whose only purpose is to keep a
	// prompt cache warm while a session idles.
	SwitchCacheKeepalive PolicySwitch = "cache_keepalive"
	// SwitchCrossAccountMove permits moving a session to another login.
	SwitchCrossAccountMove PolicySwitch = "cross_account_move"
	// SwitchTranscriptSynthesis permits writing a synthesized history into
	// this harness.
	SwitchTranscriptSynthesis PolicySwitch = "transcript_synthesis"
	// SwitchWakeInject permits starting a turn in an idle session through
	// the harness's own channel.
	SwitchWakeInject PolicySwitch = "wake_inject"
	// SwitchHookContext permits session-start, sub-agent-start and MCP
	// instructions, and skills.
	SwitchHookContext PolicySwitch = "hook_context"
	// SwitchAppend permits the harness's documented append option.
	SwitchAppend PolicySwitch = "append"
	// SwitchLeanTrim permits the harness's documented options that remove
	// tools or prompt sections.
	SwitchLeanTrim PolicySwitch = "lean_trim"
	// SwitchLeanProfile permits the harness's documented replace option.
	SwitchLeanProfile PolicySwitch = "lean_profile"
	// SwitchCapture permits read-only capture of the provider's live prompt.
	SwitchCapture PolicySwitch = "capture"
	// SwitchIdleExploration permits steering exploration attempts onto a
	// login whose quota would otherwise expire.
	SwitchIdleExploration PolicySwitch = "idle_exploration"
	// SwitchReplayOnLogin permits sessions with no user work.
	SwitchReplayOnLogin PolicySwitch = "replay_on_login"
	// SwitchProgramRouting permits scheduling access-program work onto an
	// account that holds the program.
	SwitchProgramRouting PolicySwitch = "program_routing"
	// SwitchHostedLogin permits running on hosted capacity with the user's
	// own sign-in.
	SwitchHostedLogin PolicySwitch = "hosted_login"
	// SwitchManagedSubscription permits a platform storing or managing a
	// subscription login.
	SwitchManagedSubscription PolicySwitch = "managed_subscription"
	// SwitchGatewayPassthrough permits passing a subscription credential
	// through the daemon's gateway.
	SwitchGatewayPassthrough PolicySwitch = "gateway_passthrough"
)

var knownPolicySwitches = map[PolicySwitch]struct{}{
	SwitchHeadlessSessions: {}, SwitchCompletionLane: {}, SwitchBackgroundUse: {},
	SwitchCacheKeepalive: {}, SwitchCrossAccountMove: {}, SwitchTranscriptSynthesis: {},
	SwitchWakeInject: {}, SwitchHookContext: {}, SwitchAppend: {}, SwitchLeanTrim: {},
	SwitchLeanProfile: {}, SwitchCapture: {}, SwitchIdleExploration: {},
	SwitchReplayOnLogin: {}, SwitchProgramRouting: {}, SwitchHostedLogin: {},
	SwitchManagedSubscription: {}, SwitchGatewayPassthrough: {},
}

// PolicyValue is the effective value of one switch for one session.
type PolicyValue string

// The two effective values.
const (
	PolicyOn  PolicyValue = "on"
	PolicyOff PolicyValue = "off"
)

// ProviderPolicy is the parsed policy block. A nil pointer means no block was
// sent. Switches holds only switches this runner knows.
type ProviderPolicy struct {
	// ContractVersion must equal ProviderPolicyVersion.
	ContractVersion string `json:"contractVersion"`
	// Digest identifies the policy version the sender evaluated; it is
	// echoed into refusal events so a refusal can be traced to a version.
	Digest string `json:"digest"`
	// Provider, Harness and LoginType say which cell the values are for.
	// They are informational: the runner never widens by reading them.
	Provider  string `json:"provider,omitempty"`
	Harness   string `json:"harness,omitempty"`
	LoginType string `json:"loginType,omitempty"`
	// Switches is the effective value per switch.
	Switches map[PolicySwitch]PolicyValue `json:"switches"`
}

// ErrProviderPolicyMalformed matches every *ProviderPolicyError.
var ErrProviderPolicyMalformed = errors.New("agent: malformed provider policy block")

// ErrProviderPolicyRefused matches every *PolicyRefusal.
var ErrProviderPolicyRefused = errors.New("agent: refused by provider policy")

// ProviderPolicyError is the typed launch failure for a malformed block.
type ProviderPolicyError struct {
	Reason string
}

func (e *ProviderPolicyError) Error() string {
	return "agent: malformed provider policy block: " + e.Reason
}

// Is reports a match with ErrProviderPolicyMalformed.
func (e *ProviderPolicyError) Is(target error) bool { return target == ErrProviderPolicyMalformed }

// PolicyRefusal is the typed answer when a switch is not allowed. It carries
// the switch name and the digest of the policy that refused.
type PolicyRefusal struct {
	Switch PolicySwitch
	Digest string
}

func (e *PolicyRefusal) Error() string {
	return fmt.Sprintf("agent: provider policy switch %q is not allowed (policy %s)", e.Switch, e.Digest)
}

// Is reports a match with ErrProviderPolicyRefused.
func (e *PolicyRefusal) Is(target error) bool { return target == ErrProviderPolicyRefused }

// ParseProviderPolicy decodes a policy block from the launch input. An empty
// input or JSON null is "no block" and returns (nil, nil). Unknown top-level
// fields are ignored; unknown switch names are dropped and logged once each
// on logger (nil is safe). Anything else wrong returns *ProviderPolicyError.
func ParseProviderPolicy(raw json.RawMessage, logger *slog.Logger) (*ProviderPolicy, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var wire struct {
		ContractVersion string            `json:"contractVersion"`
		Digest          string            `json:"digest"`
		Provider        string            `json:"provider"`
		Harness         string            `json:"harness"`
		LoginType       string            `json:"loginType"`
		Switches        map[string]string `json:"switches"`
	}
	if err := json.Unmarshal(trimmed, &wire); err != nil {
		return nil, &ProviderPolicyError{Reason: "invalid JSON: " + err.Error()}
	}
	if wire.ContractVersion != ProviderPolicyVersion {
		return nil, &ProviderPolicyError{Reason: fmt.Sprintf("unsupported contractVersion %q", wire.ContractVersion)}
	}
	if strings.TrimSpace(wire.Digest) == "" {
		return nil, &ProviderPolicyError{Reason: "digest is required"}
	}
	if wire.Switches == nil {
		return nil, &ProviderPolicyError{Reason: "switches is required"}
	}
	policy := &ProviderPolicy{
		ContractVersion: wire.ContractVersion,
		Digest:          wire.Digest,
		Provider:        wire.Provider,
		Harness:         wire.Harness,
		LoginType:       wire.LoginType,
		Switches:        make(map[PolicySwitch]PolicyValue, len(wire.Switches)),
	}
	names := make([]string, 0, len(wire.Switches))
	for name := range wire.Switches {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		value := PolicyValue(wire.Switches[name])
		if value != PolicyOn && value != PolicyOff {
			return nil, &ProviderPolicyError{Reason: fmt.Sprintf("switch %q has value %q; want \"on\" or \"off\"", name, wire.Switches[name])}
		}
		sw := PolicySwitch(name)
		if _, known := knownPolicySwitches[sw]; !known {
			if logger != nil {
				logger.Warn("provider policy: ignoring unknown switch", "switch", name, "policyDigest", wire.Digest)
			}
			continue
		}
		policy.Switches[sw] = value
	}
	return policy, nil
}

// Allows reports whether the policy allows sw. A nil policy (no block) allows
// everything, which is today's behaviour. With a block, only a switch the
// block sets to "on" is allowed.
func (p *ProviderPolicy) Allows(sw PolicySwitch) bool {
	if p == nil {
		return true
	}
	return p.Switches[sw] == PolicyOn
}

// Check returns nil when sw is allowed and a *PolicyRefusal naming the switch
// when it is not.
func (p *ProviderPolicy) Check(sw PolicySwitch) error {
	if p.Allows(sw) {
		return nil
	}
	return &PolicyRefusal{Switch: sw, Digest: p.Digest}
}

// Clone returns a deep copy; a nil policy clones to nil.
func (p *ProviderPolicy) Clone() *ProviderPolicy {
	if p == nil {
		return nil
	}
	out := *p
	out.Switches = make(map[PolicySwitch]PolicyValue, len(p.Switches))
	for k, v := range p.Switches {
		out.Switches[k] = v
	}
	return &out
}

// Notice renders a refusal as the session event the runner reports. The
// switch name is in Text, Code and Raw.
func (e *PolicyRefusal) Notice() NoticeEvent {
	return NoticeEvent{
		Severity: NoticeBlocked,
		Code:     PolicyRefusedNoticeCode,
		Text:     fmt.Sprintf("provider policy does not allow %s for this session", e.Switch),
		Raw:      map[string]string{"switch": string(e.Switch), "policyDigest": e.Digest},
	}
}

// PolicyRefusedNoticeCode is the NoticeEvent.Code of a local refusal.
const PolicyRefusedNoticeCode = "provider_policy_refused"
