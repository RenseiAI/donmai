package claude

import (
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/clijsonl"
)

// linearMCPDisallowList mirrors the legacy TS provider's hard block on
// Linear MCP tools. Agents must use the af-linear CLI / af_linear_*
// stdio MCP tools instead. Sourced from
// ../donmai-libraries/packages/core/src/providers/claude-provider.ts.
//
// The list is sorted to keep diffs stable.
var linearMCPDisallowList = []string{
	"AskUserQuestion",
	"mcp__claude_ai_Linear__create_attachment",
	"mcp__claude_ai_Linear__create_comment",
	"mcp__claude_ai_Linear__create_document",
	"mcp__claude_ai_Linear__create_issue_label",
	"mcp__claude_ai_Linear__delete_attachment",
	"mcp__claude_ai_Linear__extract_images",
	"mcp__claude_ai_Linear__get_attachment",
	"mcp__claude_ai_Linear__get_document",
	"mcp__claude_ai_Linear__get_issue",
	"mcp__claude_ai_Linear__get_issue_status",
	"mcp__claude_ai_Linear__get_milestone",
	"mcp__claude_ai_Linear__get_project",
	"mcp__claude_ai_Linear__get_team",
	"mcp__claude_ai_Linear__get_user",
	"mcp__claude_ai_Linear__list_comments",
	"mcp__claude_ai_Linear__list_cycles",
	"mcp__claude_ai_Linear__list_documents",
	"mcp__claude_ai_Linear__list_issue_labels",
	"mcp__claude_ai_Linear__list_issue_statuses",
	"mcp__claude_ai_Linear__list_issues",
	"mcp__claude_ai_Linear__list_milestones",
	"mcp__claude_ai_Linear__list_project_labels",
	"mcp__claude_ai_Linear__list_projects",
	"mcp__claude_ai_Linear__list_teams",
	"mcp__claude_ai_Linear__list_users",
	"mcp__claude_ai_Linear__save_issue",
	"mcp__claude_ai_Linear__save_milestone",
	"mcp__claude_ai_Linear__save_project",
	"mcp__claude_ai_Linear__search_documentation",
	"mcp__claude_ai_Linear__update_document",
}

// buildArgs translates an agent.Spec into the argv array passed to the
// claude CLI.
//
// The CLI is always invoked in "headless" mode:
//
//	claude -p \
//	   --output-format stream-json --verbose \
//	   --dangerously-skip-permissions \
//	   --add-dir <cwd> \
//	   [--settings <routing-pin>] \
//	   [optional flags...]
//
// (--print, --output-format, --verbose are required to enable the JSONL
// stream that the JSONL parser consumes.)
//
// --settings carries ONLY the routing pin (see pinnedRoutingEnv), stated on
// the layer the CLI resolves above the process environment and above repo
// settings files: a repo-local harness setting naming a routing destination
// (for example env.ANTHROPIC_BASE_URL) or flipping an alternate serving
// host or naming a proxy is overridden by the pin, so the session bearer
// stays on the session's own route. The pin cannot close repo config that
// runs code (hooks, helpers, stdio MCP servers) — that execution surface is
// the accepted model for a trusted repo, matching the headless lane.
// The JSON holds no hooks — the headless lane has no notice channel — and
// is absent entirely when the session carries no routing of its own, so a
// host-login spawn's argv is byte-identical to before the pin existed.
//
// resumeSessionID is empty for fresh spawns; when non-empty it is
// rendered as `--resume <id>` (Provider.Resume, the restore path).
//
// ownedSessionID is the harness-owned resume token minted at launch
// (see session_id.go). When non-empty AND resumeSessionID is empty the
// spawn is fresh and the token is rendered as `--session-id <id>`, so
// the resume token is known before the first turn. A resume spawn
// carries only `--resume`; the CLI resolves the conversation from it
// and `--session-id` alongside would be a conflicting second identity.
//
// Spec → CLI mapping accounts for every Spec field. Fields the CLI cannot
// honor are silently dropped per the capability-gating contract:
//
//	SessionName         → --name <name> on a fresh session
//	Prompt              → stdin (returned alongside argv via stdinPrompt)
//	Cwd                 → cmd.Dir (set by handle.go) + --add-dir for read access
//	Env                 → cmd.Env (set by handle.go)
//	Autonomous          → --permission-mode bypassPermissions
//	SandboxEnabled      → no flag (CLI delegates to OS-level sandboxing); recorded
//	SandboxLevel        → no flag (Codex-only); recorded
//	AllowedTools        → --allowedTools <comma-separated>
//	DisallowedTools     → --disallowedTools <comma-separated> (always merged with linearMCPDisallowList when Autonomous)
//	MCPServers          → handled out-of-band via --mcp-config <tmpfile> (see mcp.go)
//	MCPToolNames        → appended to AllowedTools so headless agents can call them
//	MaxTurns            → --max-turns <n>
//	Model               → --model <id>
//	Endpoint            → applied BEFORE buildArgs by spawn via applyEndpoint
//	                      (endpoint.go): serving-host env knobs + binding
//	                      env/model are projected onto Spec.Env / Spec.Model
//	Effort              → --effort <level>
//	Speed/SpeedParam    → "fastMode": true on the --settings string (speed.go)
//	BaseInstructions    → no flag (Codex-only); silently dropped
//	SystemPromptAppend  → --append-system-prompt <text>
//	PermissionConfig    → no flag (Codex-only); silently dropped
//	CodeIntelEnforcement→ no flag (CLI does not expose canUseTool); silently dropped (v0.5.0)
//	ProviderConfig      → no flag (provider-specific opaque map); silently dropped
//	SubAgentProvider    → no flag; recorded for future Task-tool use
//	OnProcessSpawned    → invoked by handle.go after exec start
//
// The mcpConfigPath argument is the path to the per-session
// `--mcp-config` JSON tmpfile prepared by writeMCPConfig (see mcp.go).
// When empty (no MCP servers configured) the flag is omitted, unless the
// session has tool limits (see toolLimitArgs).
func buildArgs(spec agent.Spec, mcpConfigPath, resumeSessionID, ownedSessionID string) (argv []string, stdinPrompt string) {
	return buildArgsWithSkills(spec, mcpConfigPath, resumeSessionID, ownedSessionID, nil)
}

// buildArgsWithSkills is buildArgs plus the argv fragment the skill
// materializer returned (`--plugin-dir <dir>`), placed after the
// working-directory grants and before the resume/session id.
func buildArgsWithSkills(spec agent.Spec, mcpConfigPath, resumeSessionID, ownedSessionID string, skillArgs []string) (argv []string, stdinPrompt string) {
	argv = []string{
		"-p",
		"--output-format", "stream-json",
		"--verbose",
		"--dangerously-skip-permissions",
	}
	// Routing pin first among the optional flags: it must be present
	// whenever the session carries routing of its own, on this lane exactly
	// as on the interactive lane (see spawnInteractive). Host-login sessions
	// pin nothing and skip the flag entirely.
	// The same --settings string carries fastMode when the session asks
	// for fast mode (speed.go).
	if settings := headlessSettingsJSON(spec); settings != "" {
		argv = append(argv, "--settings", settings)
	}
	if spec.SessionName != "" && resumeSessionID == "" {
		argv = append(argv, "--name", spec.SessionName)
	}

	// Provide --add-dir so the agent can read outside the strict cwd
	// when the worktree references shared paths. Mirrors the legacy
	// SDK's `cwd` + project-root behavior.
	//
	// Under a session-root-v1 declaration every mutable repository path is
	// granted as an additional directory: the CLI's working directories are
	// exactly the declared write scope, which is how the agent can work in
	// each writable repository while its CWD stays the selected one. The
	// selected repository's own CWD entry is kept first (it is also the
	// process working directory set by the caller), and every other mutable
	// path is appended after, deduplicated case-sensitively against it.
	// Read-only declaration paths are never granted here: without a proven
	// executor boundary they must not enter the write scope.
	argv = append(argv, addDirArgs(spec)...)
	argv = append(argv, skillArgs...)

	if resumeSessionID != "" {
		argv = append(argv, "--resume", resumeSessionID)
	} else if ownedSessionID != "" {
		argv = append(argv, "--session-id", ownedSessionID)
	}

	argv = append(argv, modelAndPromptArgs(spec)...)

	// Permission mode: autonomous sessions get bypassPermissions so
	// the CLI does not stall waiting for prompts when running in a
	// fleet. Non-autonomous sessions inherit the CLI default. The
	// interactive spawn mode applies the SAME mapping — see
	// interactive.go's interactiveArgs; the two must not diverge.
	if spec.Autonomous {
		argv = append(argv, "--permission-mode", "bypassPermissions")
	}

	argv = append(argv, toolLimitArgs(spec, mcpConfigPath)...)

	// Prompt is delivered via stdin to avoid argv-length limits and
	// to keep large prompts off the process listing. Callers wire
	// this into cmd.Stdin in handle.go.
	stdinPrompt = spec.Prompt
	return argv, stdinPrompt
}

// addDirArgs renders the session's working directories.
func addDirArgs(spec agent.Spec) []string {
	var args []string
	for _, dir := range additionalWorkdirs(spec) {
		args = append(args, "--add-dir", dir)
	}
	return args
}

// modelAndPromptArgs renders the session's model, turn cap, effort and
// appended instructions. The interactive spawn mode applies the same mapping
// for all but the turn cap — see interactive.go's interactiveArgsWith; the
// two must not diverge.
//
// Effort is emitted only when it is a level Claude recognises: an
// unrecognised stored value (e.g. another harness's "none" or "minimal")
// would be silently ignored by the CLI, which then falls back to the
// operator's saved level while the session records a different one. Omitting
// the flag leaves the operator's saved level in place — except on stamped
// headless sessions, where the forced effort env var (effort.go) carries the
// model default instead.
func modelAndPromptArgs(spec agent.Spec) []string {
	var args []string
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	if spec.MaxTurns != nil && *spec.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(*spec.MaxTurns))
	}
	if spec.Effort.Known() {
		args = append(args, "--effort", string(spec.Effort))
	}
	if spec.SystemPromptAppend != "" {
		args = append(args, "--append-system-prompt", spec.SystemPromptAppend)
	}
	return args
}

// toolLimitArgs renders everything that decides which tools the session may
// use. The headless lane, the interactive lane and the follow-up turns all
// call it, so they cannot differ.
//
// Allowed tools are Spec.AllowedTools and Spec.MCPToolNames, so agents can
// call the named MCP tools without explicit allowlisting. Disallowed tools
// include the Linear MCP block list when the session is autonomous (matches
// the legacy provider).
//
// Without --strict-mcp-config the CLI also starts the MCP servers of the
// host user's and the repository's own settings, whose tools the session's
// limits do not name. So a session with tool limits is always strict, with
// an empty configuration when it has no server of its own; one without
// limits and without servers gets no MCP flag.
func toolLimitArgs(spec agent.Spec, mcpConfigPath string) []string {
	var args []string
	if allowed := dedupAndSort(slices.Concat(spec.AllowedTools, spec.MCPToolNames)); len(allowed) > 0 {
		args = append(args, "--allowedTools", strings.Join(allowed, ","))
	}
	denied := slices.Clone(spec.DisallowedTools)
	if spec.Autonomous {
		denied = append(denied, linearMCPDisallowList...)
	}
	if denied = dedupAndSort(denied); len(denied) > 0 {
		args = append(args, "--disallowedTools", strings.Join(denied, ","))
	}
	if mcpConfigPath == "" && hasToolLimits(spec) {
		mcpConfigPath = clijsonl.EmptyMCPConfig
	}
	if mcpConfigPath != "" {
		args = append(args, "--mcp-config", mcpConfigPath, "--strict-mcp-config")
	}
	return args
}

// followUpArgs renders what every --resume process Inject starts must repeat
// from the start of the session: everything but the flags that name the
// session. Each process reads them from its own arguments; nothing is left to
// what the CLI may restore. It keeps the model and the appended instructions
// only until it compacts the conversation, and never the effort, the
// directories or the tool limits.
func followUpArgs(spec agent.Spec, skillArgs []string, mcpConfigPath string) []string {
	return slices.Concat(resumePinArgs(spec), addDirArgs(spec), skillArgs, modelAndPromptArgs(spec), toolLimitArgs(spec, mcpConfigPath))
}

// hasToolLimits reports whether the session declares an allow or deny list.
// The runner denies AskUserQuestion and the hosted Linear tools in every
// headless session; on that lane these names alone are no declared limit.
func hasToolLimits(spec agent.Spec) bool {
	if len(dedupAndSort(spec.AllowedTools)) > 0 {
		return true
	}
	for _, tool := range dedupAndSort(spec.DisallowedTools) {
		always := tool == "AskUserQuestion" || strings.HasPrefix(tool, "mcp__claude_ai_Linear__")
		if spec.Interactive != nil || !always {
			return true
		}
	}
	return false
}

// resumePinArgs renders the session's --settings string as the --resume
// argv fragment handed to the driver (see spawn): --settings <JSON> when the
// session carries routing of its own or asks for fast mode, nil otherwise.
// It reuses the headless rendering verbatim, so every --resume in the
// session cwd resolves on the same pinned layer as the initial spawn and
// keeps the session's speed. The JSON holds only routing destinations and
// fastMode: true — the driver's syntactic guard admits nothing else.
func resumePinArgs(spec agent.Spec) []string {
	settings := headlessSettingsJSON(spec)
	if settings == "" {
		return nil
	}
	return []string{"--settings", settings}
}

// marshalRoutingPin renders the routing pin as the --settings JSON string
// the headless lane passes. Both the session's own routing names AND the
// pinnedFallbackRoutingEnv names (including their "" blanks) are honored —
// a blank explicitly states the ambient default on the winning layer, which
// is what keeps a repo naming a proxy or an alternate provider surface from
// taking effect. Anything outside that set is dropped rather than passed
// through, so a caller cannot smuggle an unrelated variable onto the CLI's
// winning layer. The envelope holds no hooks: the headless lane has no
// notice channel to declare.
func marshalRoutingPin(pin map[string]string) (string, error) {
	env := make(map[string]string, len(pin))
	for k, v := range pin {
		// Fallback names first: their "" blanks ride the pin (a blank
		// states the ambient default on the winning layer). Two session
		// routing names (the bedrock/vertex switches) are also fallback
		// names, and their blanks must ride too — checking the session
		// set first would drop them as "empty session values".
		if isFallbackRoutingName(k) {
			env[k] = v
			continue
		}
		if _, ok := routingPinEnvNames[k]; !ok || v == "" {
			continue
		}
		env[k] = v
	}
	if len(env) == 0 {
		return "", nil
	}
	b, err := json.Marshal(map[string]any{"env": env})
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// isFallbackRoutingName reports whether name is one of the
// pinnedFallbackRoutingEnv entries, whose "" blanks ride the pin.
func isFallbackRoutingName(name string) bool {
	for _, n := range pinnedFallbackRoutingEnv {
		if n == name {
			return true
		}
	}
	return false
}

// additionalWorkdirs returns the ordered --add-dir list for a spawn: the
// session working directory first, then every other declared mutable
// repository path. A spec without a repository authority keeps the legacy
// single entry.
func additionalWorkdirs(spec agent.Spec) []string {
	if spec.Cwd == "" {
		return nil
	}
	dirs := []string{spec.Cwd}
	if policy := spec.RepositoryAuthority; policy != nil {
		for _, mutablePath := range policy.MutablePaths {
			if mutablePath == "" || mutablePath == spec.Cwd {
				continue
			}
			dirs = append(dirs, mutablePath)
		}
	}
	return dirs
}

// dedupAndSort returns a stable, deduplicated, sorted copy of s with
// blanks removed. Sorting keeps argv stable across invocations so
// tests can assert byte-for-byte equality.
func dedupAndSort(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(s))
	out := make([]string, 0, len(s))
	for _, v := range s {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}
