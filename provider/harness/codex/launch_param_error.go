package codex

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// launchParamSummary records the non-secret parameter key names sent on
// thread/start (or thread/resume) and turn/start so a subsequent launch-parameter
// rejection (whether a synchronous RPC error or an asynchronous turn_failed
// notification such as "failed to load workspace requirements: invalid input
// parameter") can name the rejected parameter in the session's terminal reason
// without ever leaking prompts, paths, or credential values.
type launchParamSummary struct {
	threadMethod                string
	threadKeys                  []string
	turnKeys                    []string
	hasConfigPermissions        bool
	hasConfigDefaultPermissions bool
	hasThreadPermissions        bool
	hasTurnPermissions          bool
	hasThreadSandbox            bool
	hasTurnSandboxPolicy        bool
}

func summarizeLaunchParams(threadMethod string, threadParams, turnParams map[string]any) launchParamSummary {
	s := launchParamSummary{
		threadMethod: threadMethod,
		threadKeys:   collectLaunchParamKeys(threadParams),
		turnKeys:     collectLaunchParamKeys(turnParams),
	}
	if threadParams != nil {
		_, s.hasThreadPermissions = threadParams["permissions"]
		_, s.hasThreadSandbox = threadParams["sandbox"]
		if cfg, ok := threadParams["config"].(map[string]any); ok {
			_, s.hasConfigPermissions = cfg["permissions"]
			_, s.hasConfigDefaultPermissions = cfg["default_permissions"]
		}
	}
	if turnParams != nil {
		_, s.hasTurnPermissions = turnParams["permissions"]
		_, s.hasTurnSandboxPolicy = turnParams["sandboxPolicy"]
	}
	return s
}

// collectLaunchParamKeys returns the sorted, non-secret parameter key names of
// a thread/start, thread/resume, or turn/start payload. Nested `config` entries
// are flattened to dotted names (`config.default_permissions`,
// `config.permissions`, `config.features.shell_tool`) without copying values.
func collectLaunchParamKeys(params map[string]any) []string {
	if len(params) == 0 {
		return nil
	}
	var keys []string
	for k, v := range params {
		if k == "input" || k == "threadId" {
			continue
		}
		if k == "config" {
			cfg, ok := v.(map[string]any)
			if !ok || len(cfg) == 0 {
				keys = append(keys, "config")
				continue
			}
			for ck, cv := range cfg {
				if ck == "features" {
					if feats, ok := cv.(map[string]any); ok && len(feats) > 0 {
						for fk := range feats {
							keys = append(keys, "config.features."+fk)
						}
						continue
					}
				}
				keys = append(keys, "config."+ck)
			}
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var (
	launchMethodParamRE = regexp.MustCompile(`(?i)\b(?:thread/start|thread/resume|turn/start)\.([a-zA-Z_][a-zA-Z0-9_.]*)`)
	launchFieldTickRE   = regexp.MustCompile("(?i)(?:unknown|missing|duplicate)\\s+field\\s+`([^`]+)`")
	launchBacktickRE    = regexp.MustCompile("`([a-zA-Z_][a-zA-Z0-9_.]*)`")
)

var knownCodexLaunchParamNames = []string{
	"approvalPolicy", "approval_policy", "baseInstructions", "config",
	"config.default_permissions", "config.features.shell_tool", "config.permissions",
	"cwd", "cyberAccessProgram", "default_permissions", "developerInstructions",
	"effort", "model", "outputSchema", "permission_profile", "permissions",
	"personality", "sandbox", "sandboxPolicy", "sandbox_mode", "serviceName",
}

// isLaunchParamRejection reports whether a Codex error message indicates that
// launch, config, or workspace-requirement parameters were rejected (rather
// than a runtime network, auth, rate-limit, or moderation failure).
func isLaunchParamRejection(msg string) bool {
	lower := strings.ToLower(strings.TrimSpace(msg))
	if lower == "" {
		return false
	}
	for _, marker := range []string{
		"invalid input parameter",
		"failed to load workspace requirements",
		"failed to reload workspace requirements",
		"failed to load configuration",
		"unknown field",
		"missing field",
		"duplicate field",
		"unknown variant",
		"invalid params",
		"invalid parameter",
		"invalid permission profile",
		"unsupported active permission profile",
		"cannot be combined",
		"cannot both be set",
		"requires experimentalapi",
		"requires a `[permissions]` table",
		"does not set `default_permissions`",
		"refers to undefined profile",
		"refers to unknown built-in profile",
		"permission profile is disallowed",
		"could not load saved permission profile",
		"unknown permission profile",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// extractNamedLaunchParams extracts any launch parameter names Codex already
// cited in its error message, normalized in deterministic order.
func extractNamedLaunchParams(msg string) []string {
	var found []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || slices.Contains(found, name) {
			return
		}
		found = append(found, name)
	}
	for _, m := range launchMethodParamRE.FindAllStringSubmatch(msg, -1) {
		add(m[1])
	}
	for _, m := range launchFieldTickRE.FindAllStringSubmatch(msg, -1) {
		add(m[1])
	}
	for _, m := range launchBacktickRE.FindAllStringSubmatch(msg, -1) {
		if slices.Contains(knownCodexLaunchParamNames, m[1]) {
			add(m[1])
		}
	}
	lower := strings.ToLower(msg)
	for _, known := range []string{"default_permissions", "sandbox_mode", "permission_profile", "sandboxPolicy", "cyberAccessProgram", "outputSchema"} {
		if strings.Contains(lower, strings.ToLower(known)) {
			add(known)
		}
	}
	return found
}

// diagnoseRejectedLaunchParams returns the named rejected parameter(s) and
// optional contextual key list for a launch-parameter rejection.
func diagnoseRejectedLaunchParams(method, msg string, summary launchParamSummary) (rejected []string, sentContext string) {
	lower := strings.ToLower(msg)
	add := func(name string) {
		if name != "" && !slices.Contains(rejected, name) {
			rejected = append(rejected, name)
		}
	}

	// Structural conflicts and known Codex config invariants first.
	if summary.hasConfigPermissions && !summary.hasConfigDefaultPermissions &&
		(strings.Contains(lower, "workspace requirements") ||
			strings.Contains(lower, "invalid input parameter") ||
			strings.Contains(lower, "default_permissions") ||
			strings.Contains(lower, "permission")) {
		add("config.default_permissions")
		add("config.permissions")
	}
	if summary.hasThreadPermissions && summary.hasThreadSandbox &&
		(strings.Contains(lower, "cannot be combined") || strings.Contains(lower, "cannot both be set") || strings.Contains(lower, "sandbox") || strings.Contains(lower, "permission")) {
		add("permissions")
		add("sandbox")
	}
	if summary.hasTurnPermissions && summary.hasTurnSandboxPolicy &&
		(strings.Contains(lower, "cannot be combined") || strings.Contains(lower, "cannot both be set") || strings.Contains(lower, "sandbox") || strings.Contains(lower, "permission")) {
		add("permissions")
		add("sandboxPolicy")
	}

	for _, name := range extractNamedLaunchParams(msg) {
		add(name)
	}

	// If Codex reported a workspace-requirements or permission failure with an
	// opaque error (e.g. "invalid input parameter"), name the permission/config
	// parameters that were actually sent.
	if len(rejected) == 0 && (strings.Contains(lower, "workspace requirements") || strings.Contains(lower, "permission")) {
		if summary.hasConfigPermissions {
			add("config.permissions")
		}
		if summary.hasConfigDefaultPermissions {
			add("config.default_permissions")
		}
		if summary.hasThreadPermissions || summary.hasTurnPermissions {
			add("permissions")
		}
		if summary.hasThreadSandbox {
			add("sandbox")
		}
		if summary.hasTurnSandboxPolicy {
			add("sandboxPolicy")
		}
	}

	// Build concise sent-parameter context (key names only) for opaque errors or
	// when no single field was isolated.
	var parts []string
	if len(summary.threadKeys) > 0 && (method == "" || method == summary.threadMethod || method == "turn/start") {
		label := summary.threadMethod
		if label == "" {
			label = "thread/start"
		}
		parts = append(parts, fmt.Sprintf("%s=[%s]", label, strings.Join(summary.threadKeys, ", ")))
	}
	if len(summary.turnKeys) > 0 && (method == "" || method == "turn/start") {
		parts = append(parts, fmt.Sprintf("turn/start=[%s]", strings.Join(summary.turnKeys, ", ")))
	}
	if len(rejected) == 0 {
		// Fall back to naming the parameter keys sent on the failing method.
		switch method {
		case "turn/start":
			for _, k := range summary.turnKeys {
				add(k)
			}
		default:
			for _, k := range summary.threadKeys {
				add(k)
			}
		}
	}
	if len(parts) > 0 {
		sentContext = strings.Join(parts, "; ")
	}
	return rejected, sentContext
}

// formatLaunchParamSuffix builds the terminal-reason suffix naming rejected
// launch parameters, or "" when msg is not a launch-parameter rejection.
func formatLaunchParamSuffix(method, msg string, summary launchParamSummary) string {
	if !isLaunchParamRejection(msg) {
		return ""
	}
	rejected, sentContext := diagnoseRejectedLaunchParams(method, msg, summary)
	if len(rejected) == 0 && sentContext == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString(" (rejected launch parameter")
	if len(rejected) > 1 {
		b.WriteByte('s')
	}
	b.WriteString(": ")
	if len(rejected) > 0 {
		b.WriteString(strings.Join(rejected, ", "))
	} else {
		b.WriteString("unknown")
	}
	if sentContext != "" {
		b.WriteString("; sent ")
		b.WriteString(sentContext)
	}
	b.WriteByte(')')
	return b.String()
}

// annotateLaunchRPCError wraps a synchronous thread/start, thread/resume, or
// turn/start RPC error with the rejected launch parameter name(s) while
// preserving err in the unwrap chain.
func annotateLaunchRPCError(method string, threadParams, turnParams map[string]any, err error) error {
	if err == nil {
		return nil
	}
	threadMethod := method
	if method == "turn/start" {
		threadMethod = "thread/start"
	}
	summary := summarizeLaunchParams(threadMethod, threadParams, turnParams)
	suffix := formatLaunchParamSuffix(method, err.Error(), summary)
	return fmt.Errorf("%s: %w%s", method, err, suffix)
}

// annotateLaunchTurnFailure enriches an asynchronous turn/completed failure
// message with the rejected launch parameter name(s) when Codex rejected
// launch/workspace-requirement parameters. Unrelated turn failures are returned
// unchanged.
func annotateLaunchTurnFailure(msg string, summary launchParamSummary) string {
	suffix := formatLaunchParamSuffix("turn/start", msg, summary)
	if suffix == "" {
		return msg
	}
	return msg + suffix
}
