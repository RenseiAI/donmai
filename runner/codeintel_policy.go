package runner

import (
	"fmt"
	"reflect"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/codeintelcontract"
)

func translateSpecForCodeIntelDelivery(qw QueuedWork, caps agent.Capabilities, in SpecInputs, selection codeIntelDeliverySelection, additionalDisallowed []string) (agent.Spec, error) {
	in.CodeIntelDeliveryRoute = selection.Route
	if selection.Route != codeIntelDeliveryNative || !in.Autonomous || qw.isInteractive() {
		spec := translateSpec(qw, caps, in)
		appendPostTranslationDisallows(&spec, caps, additionalDisallowed, qw.isInterview())
		return spec, nil
	}

	// The selected set is validated here, but it is not appended to the
	// allow list: an explicitly configured allow list is authoritative and
	// must name the selected tools itself, and without one there is no allow
	// gate to widen — appending them would conjure an allow list out of
	// nothing and gate every other tool behind it. The exact harness admits
	// the selected surface at toolApproval bypass on its own.
	if err := validateSelectedNativePolicyTools(selection.Tools); err != nil {
		return agent.Spec{}, fmt.Errorf("runner: project native code-intelligence policy: %w", err)
	}
	policy := legacySpecToolPolicy(qw, caps)
	policy.DisallowedTools = append(policy.DisallowedTools, postTranslationDisallows(additionalDisallowed, qw.isInterview())...)
	var err error
	policy.AllowedTools, err = normalizeNativePolicyList(policy.AllowedTools)
	if err != nil {
		return agent.Spec{}, fmt.Errorf("runner: project native code-intelligence allowed tools: %w", err)
	}
	policy.DisallowedTools, err = normalizeNativePolicyList(policy.DisallowedTools)
	if err != nil {
		return agent.Spec{}, fmt.Errorf("runner: project native code-intelligence disallowed tools: %w", err)
	}
	return translateSpecWithToolPolicy(qw, caps, in, policy), nil
}

// validateSelectedNativePolicyTools checks the admitted native code-intel
// selection is canonical: non-empty, unique, in ascending order, and every
// name a known code-intel tool.
func validateSelectedNativePolicyTools(tools []string) error {
	if len(tools) == 0 {
		return fmt.Errorf("selected native tool set is empty")
	}
	selected := make(map[string]bool, len(tools))
	previous := ""
	for _, tool := range tools {
		match, err := codeintelcontract.NormalizePolicyIdentity(tool)
		if err != nil || !match.Related || match.Canonical != tool || selected[tool] || tool <= previous {
			return fmt.Errorf("selected native tool set is invalid")
		}
		selected[tool] = true
		previous = tool
	}
	known := 0
	for _, name := range codeintelcontract.Names() {
		if selected[name] {
			known++
		}
	}
	if known != len(selected) {
		return fmt.Errorf("selected native tool set is invalid")
	}
	return nil
}

func normalizeNativePolicyList(values []string) ([]string, error) {
	if values == nil {
		return nil, nil
	}
	out := make([]string, len(values))
	for i, value := range values {
		if value == "*" {
			out[i] = value
			continue
		}
		match, err := codeintelcontract.NormalizePolicyIdentity(value)
		if err != nil {
			return nil, err
		}
		if match.Related {
			out[i] = match.Canonical
		} else {
			out[i] = value
		}
	}
	return out, nil
}

// interviewDisallowedTools are withheld from every interview session: it asks
// its questions by ending its turn, never through a tool, and it changes no
// file, delegates nothing and runs no command.
var interviewDisallowedTools = []string{"AskUserQuestion", "Write", "Edit", "Task", "Bash"}

// postTranslationDisallows is the deny tail both translation paths add after
// the runner defaults and the work's own denies: the additional denies, then
// the interview denies for an interview session.
func postTranslationDisallows(additional []string, interview bool) []string {
	out := append([]string(nil), additional...)
	if interview {
		out = append(out, interviewDisallowedTools...)
	}
	return out
}

// appendPostTranslationDisallows adds the deny tail (postTranslationDisallows)
// to a Spec translateSpec already built. The tail always reaches the flat
// DisallowedTools list. On a harness that enforces through PermissionConfig
// instead (NeedsPermissionConfig without AcceptsAllowedToolsList), the tail is
// also appended to PermissionConfig.DisallowPatterns, so that list ends in the
// same order the native-policy path produces: runner defaults, the work's own
// denies, the additional denies, then the interview denies. On such a harness
// the flat copy is not delivered, and admission refuses the spawn unless the
// tool surface is optional.
func appendPostTranslationDisallows(spec *agent.Spec, caps agent.Capabilities, additional []string, interview bool) {
	tail := postTranslationDisallows(additional, interview)
	if len(tail) == 0 {
		return
	}
	spec.DisallowedTools = append(spec.DisallowedTools, tail...)
	if caps.NeedsPermissionConfig && !caps.AcceptsAllowedToolsList {
		if spec.PermissionConfig == nil {
			spec.PermissionConfig = &agent.PermissionConfig{}
		}
		spec.PermissionConfig.DisallowPatterns = append(spec.PermissionConfig.DisallowPatterns, tail...)
	}
}

type nativeCodeIntelPolicyAuthority struct {
	AllowedTools     []string
	DisallowedTools  []string
	PermissionConfig *agent.PermissionConfig
}

type nativeCodeIntelPolicyMismatchFields uint8

const (
	nativePolicyAllowedToolsMismatch nativeCodeIntelPolicyMismatchFields = 1 << iota
	nativePolicyDisallowedToolsMismatch
	nativePolicyPermissionConfigMismatch
)

type nativeCodeIntelPolicyAuthorityMismatchError struct {
	fields nativeCodeIntelPolicyMismatchFields
}

func (e *nativeCodeIntelPolicyAuthorityMismatchError) Error() string {
	return "runner: native code-intelligence policy authority mismatch"
}

func snapshotNativeCodeIntelPolicy(spec agent.Spec) nativeCodeIntelPolicyAuthority {
	return nativeCodeIntelPolicyAuthority{
		AllowedTools:     cloneStringSliceShape(spec.AllowedTools),
		DisallowedTools:  cloneStringSliceShape(spec.DisallowedTools),
		PermissionConfig: clonePermissionConfigShape(spec.PermissionConfig),
	}
}

func requirePreparedNativeCodeIntelPolicy(actual, prepared agent.Spec) error {
	a, p := snapshotNativeCodeIntelPolicy(actual), snapshotNativeCodeIntelPolicy(prepared)
	var fields nativeCodeIntelPolicyMismatchFields
	if !reflect.DeepEqual(a.AllowedTools, p.AllowedTools) {
		fields |= nativePolicyAllowedToolsMismatch
	}
	if !reflect.DeepEqual(a.DisallowedTools, p.DisallowedTools) {
		fields |= nativePolicyDisallowedToolsMismatch
	}
	if !reflect.DeepEqual(a.PermissionConfig, p.PermissionConfig) {
		fields |= nativePolicyPermissionConfigMismatch
	}
	if fields != 0 {
		return &nativeCodeIntelPolicyAuthorityMismatchError{fields: fields}
	}
	return nil
}

func cloneStringSliceShape(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func clonePermissionConfigShape(in *agent.PermissionConfig) *agent.PermissionConfig {
	if in == nil {
		return nil
	}
	out := *in
	out.AllowPatterns = cloneStringSliceShape(in.AllowPatterns)
	out.DisallowPatterns = cloneStringSliceShape(in.DisallowPatterns)
	return &out
}
