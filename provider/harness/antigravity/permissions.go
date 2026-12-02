package antigravity

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// Permission answers.
//
// The program asks before a tool call with session/request_permission. The
// adapter answers from the session's resolved tool policy: the deny list
// (Spec.DisallowedTools and PermissionConfig.DisallowPatterns, which carry
// the always-on deny baseline), the allow list (Spec.AllowedTools and
// PermissionConfig.AllowPatterns) and PermissionConfig.DefaultDecision.
// Entries use the shared tool grammar: a bare tool name ("Bash", "Read",
// "mcp__server__tool", with "*" as a wildcard in MCP names), a command
// pattern ("Bash(git push:*)", "Bash(rm *)", "Bash(env)") or a path pattern
// ("Read(.env)", "Edit(docs/**)").
//
// The order is fixed and the deny list comes first at every level:
//
//  1. A request without a tool call id or options is malformed: cancelled.
//  2. A session started with the program's bypass flag has no entries to
//     enforce (see skipsPermissions): the program should not ask, and an ask
//     is allowed.
//  3. A request the adapter cannot place is refused: no kind it knows and no
//     tool name, or a path or command pattern it cannot check. A mode switch
//     is refused, because a mode can change what the program asks about.
//  4. A deny entry that matches refuses.
//  5. With an allow list, only a matching request is allowed.
//  6. Otherwise the default decision: allow, deny, or ask. A Headless
//     session has nobody to ask, so ask is refused.
//
// Allowed requests are answered allow_once, never allow_always: the program
// must keep asking so every call is checked. Residual risk: a call the
// program runs without asking is not checked, which is why the deny baseline
// is best effort and no level above bypass is declared.

// permissionDecision is the answer the policy gives one request.
type permissionDecision string

const (
	decisionAllow  permissionDecision = "allow"
	decisionReject permissionDecision = "reject"
	decisionAsk    permissionDecision = "ask"
	// decisionCancel answers a malformed request: no option is chosen.
	decisionCancel permissionDecision = "cancel"
)

// ACP tool kinds the adapter places.
const (
	kindRead       = "read"
	kindEdit       = "edit"
	kindDelete     = "delete"
	kindMove       = "move"
	kindSearch     = "search"
	kindExecute    = "execute"
	kindThink      = "think"
	kindFetch      = "fetch"
	kindSwitchMode = "switch_mode"
	kindOther      = "other"
)

// toolNamesForKind are the names of the shared tool grammar a request of
// each kind answers to.
var toolNamesForKind = map[string][]string{
	kindRead:    {"Read"},
	kindEdit:    {"Edit", "Write", "MultiEdit", "NotebookEdit"},
	kindDelete:  {"Edit", "Write", "MultiEdit", "NotebookEdit"},
	kindMove:    {"Edit", "Write", "MultiEdit", "NotebookEdit"},
	kindSearch:  {"Grep", "Glob"},
	kindExecute: {"Bash"},
	kindThink:   {},
	kindFetch:   {"WebFetch", "WebSearch"},
}

// toolPolicy is a session's resolved tool policy, compiled once at spawn.
type toolPolicy struct {
	cwd   string
	deny  []policyEntry
	allow []policyEntry
	// fallback is the decision when no entry decides.
	fallback permissionDecision
	// bypass is set when the program runs with its own bypass flag.
	bypass bool
}

// policyEntry is one parsed entry of the shared tool grammar.
type policyEntry struct {
	raw    string
	name   string
	arg    string
	scoped bool
}

// hasEntries reports whether the spec carries anything a permission answer
// must enforce.
func hasEntries(spec agent.Spec) bool {
	if len(spec.AllowedTools) > 0 || len(spec.DisallowedTools) > 0 {
		return true
	}
	pc := spec.PermissionConfig
	return pc != nil && (len(pc.AllowPatterns) > 0 || len(pc.DisallowPatterns) > 0 || pc.DefaultDecision != "")
}

func newToolPolicy(spec agent.Spec) toolPolicy {
	p := toolPolicy{cwd: filepath.Clean(spec.Cwd), fallback: decisionAllow, bypass: skipsPermissions(spec)}
	deny := append([]string{}, spec.DisallowedTools...)
	allow := append([]string{}, spec.AllowedTools...)
	if pc := spec.PermissionConfig; pc != nil {
		deny = append(deny, pc.DisallowPatterns...)
		allow = append(allow, pc.AllowPatterns...)
		switch strings.ToLower(strings.TrimSpace(pc.DefaultDecision)) {
		case "deny":
			p.fallback = decisionReject
		case "prompt", "ask":
			p.fallback = decisionAsk
		}
	}
	for _, raw := range deny {
		p.deny = append(p.deny, parseEntry(raw))
	}
	for _, raw := range allow {
		p.allow = append(p.allow, parseEntry(raw))
	}
	return p
}

func parseEntry(raw string) policyEntry {
	s := strings.TrimSpace(raw)
	open := strings.IndexByte(s, '(')
	if open <= 0 || !strings.HasSuffix(s, ")") {
		return policyEntry{raw: raw, name: s}
	}
	return policyEntry{raw: raw, name: s[:open], arg: strings.TrimSpace(s[open+1 : len(s)-1]), scoped: true}
}

// toolRequest is what the adapter reads from one permission request.
type toolRequest struct {
	kind    string
	name    string
	command string
	paths   []string
	url     string
}

func readToolRequest(call acp.ToolCallUpdate) toolRequest {
	var r toolRequest
	if call.Kind != nil {
		r.kind = strings.TrimSpace(*call.Kind)
	}
	if call.Name != nil {
		r.name = strings.TrimSpace(*call.Name)
	}
	for _, loc := range call.Locations {
		if strings.TrimSpace(loc.Path) != "" {
			r.paths = append(r.paths, loc.Path)
		}
	}
	var input map[string]json.RawMessage
	if json.Unmarshal(call.RawInput, &input) != nil {
		return r
	}
	for _, key := range []string{"command", "cmd"} {
		if cmd, ok := commandText(input[key]); ok {
			r.command = cmd
			break
		}
	}
	for _, key := range []string{"path", "file_path", "filePath", "absolute_path", "source", "destination", "target"} {
		var p string
		if json.Unmarshal(input[key], &p) == nil && strings.TrimSpace(p) != "" {
			r.paths = append(r.paths, p)
		}
	}
	_ = json.Unmarshal(input["url"], &r.url)
	return r
}

// commandText reads a command given as a string or as an argument list.
func commandText(raw json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
		return s, true
	}
	var argv []string
	if json.Unmarshal(raw, &argv) == nil && len(argv) > 0 {
		return strings.Join(argv, " "), true
	}
	return "", false
}

// decide answers one request.
func (p toolPolicy) decide(req acp.RequestPermissionRequest) (permissionDecision, string) {
	if strings.TrimSpace(req.ToolCall.ToolCallID) == "" || len(req.Options) == 0 {
		return decisionCancel, "malformed request"
	}
	if p.bypass {
		return decisionAllow, "bypass level"
	}
	r := readToolRequest(req.ToolCall)
	names, known := toolNamesForKind[r.kind]
	switch {
	case r.kind == kindSwitchMode:
		return decisionReject, "a mode switch is never allowed"
	case !known && r.name == "":
		return decisionReject, "unknown tool kind"
	}
	if r.name != "" {
		names = append([]string{r.name}, names...)
	}
	for _, e := range p.deny {
		match, sure := p.matches(e, r, names, true)
		if match || !sure {
			return decisionReject, "deny entry " + e.raw
		}
	}
	if len(p.allow) > 0 {
		for _, e := range p.allow {
			if match, sure := p.matches(e, r, names, false); match && sure {
				return decisionAllow, "allow entry " + e.raw
			}
		}
		return decisionReject, "not in the allow list"
	}
	return p.fallback, "default decision"
}

// matches reports whether entry e covers request r answering to names. sure
// is false when e applies to the tool but the request lacks what e's
// argument needs (no command, no path), so a deny must refuse.
func (p toolPolicy) matches(e policyEntry, r toolRequest, names []string, deny bool) (match, sure bool) {
	if !nameMatches(e.name, names) {
		return false, true
	}
	if !e.scoped || e.arg == "" || e.arg == "*" {
		return true, true
	}
	switch {
	case strings.EqualFold(e.name, "Bash"):
		if r.command == "" {
			return false, false
		}
		return commandMatches(e.arg, r.command, deny), true
	case strings.EqualFold(e.name, "WebFetch"):
		domain, ok := strings.CutPrefix(e.arg, "domain:")
		host := urlHost(r.url)
		if !ok || host == "" {
			return false, false
		}
		domain = strings.ToLower(strings.TrimSpace(domain))
		return host == domain || strings.HasSuffix(host, "."+domain), true
	case len(r.paths) > 0:
		for _, path := range r.paths {
			if p.pathMatches(e.arg, path, deny) {
				return true, true
			}
		}
		return false, true
	default:
		return false, false
	}
}

// urlHost returns the lower-cased host of an address, or "" when it has
// none. It parses text only; the adapter makes no network call.
func urlHost(address string) string {
	_, rest, ok := strings.Cut(address, "//")
	if !ok {
		return ""
	}
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	if i := strings.LastIndexByte(rest, '@'); i >= 0 {
		rest = rest[i+1:]
	}
	if i := strings.LastIndexByte(rest, ':'); i >= 0 && !strings.Contains(rest[i:], "]") {
		rest = rest[:i]
	}
	return strings.ToLower(strings.Trim(rest, "[]"))
}

// nameMatches compares a grammar name with the request's names, ignoring
// case; "*" in an entry matches any run of characters.
func nameMatches(pattern string, names []string) bool {
	re := wildcardRegexp(strings.ToLower(pattern), ".*")
	for _, n := range names {
		if re.MatchString(strings.ToLower(n)) {
			return true
		}
	}
	return false
}

func wildcardRegexp(pattern, star string) *regexp.Regexp {
	parts := strings.Split(pattern, "*")
	for i, part := range parts {
		parts[i] = regexp.QuoteMeta(part)
	}
	return regexp.MustCompile("^" + strings.Join(parts, star) + "$")
}

// commandMatches applies a command pattern. A deny matches when the whole
// command or any command it chains or wraps matches; an allow needs every
// chained command to match, so chaining can only make a deny wider.
func commandMatches(pattern, command string, deny bool) bool {
	prefix, open := strings.CutSuffix(pattern, ":*")
	if !open {
		prefix, open = strings.CutSuffix(pattern, "*")
	}
	prefix = strings.Join(strings.Fields(prefix), " ")
	one := func(cmd string) bool {
		cmd = strings.Join(strings.Fields(cmd), " ")
		if !open {
			return cmd == prefix
		}
		if strings.HasSuffix(pattern, " *") || strings.HasSuffix(pattern, ":*") {
			return cmd == prefix || strings.HasPrefix(cmd, prefix+" ")
		}
		return strings.HasPrefix(cmd, prefix)
	}
	segments := chainedCommands(command)
	if deny {
		if one(command) {
			return true
		}
		for _, s := range segments {
			if one(s) {
				return true
			}
		}
		return false
	}
	if len(segments) != 1 {
		return false
	}
	return one(segments[0]) && one(command)
}

// shellSeparators split a command line into the commands it runs. Quotes
// are not honoured: splitting inside a quoted argument only adds segments,
// which can only widen a deny or narrow an allow.
var shellSeparators = regexp.MustCompile("(?:&&|\\|\\||\\$\\(|[;&|\\n()`])")

// commandWrappers are leading words that run the rest of the line as a
// command.
var commandWrappers = regexp.MustCompile(`^(?:(?:[A-Za-z_][A-Za-z0-9_]*=\S*|(?:\S*/)?(?:env|command|exec|nohup|time|nice|xargs|eval|sudo)(?:\s+-\S+)*|(?:\S*/)?timeout(?:\s+-\S+)*\s+\S+|(?:\S*/)?(?:ba|z|da|k)?sh(?:\s+-\S+)*\s+-[A-Za-z]*c)\s+)+`)

func chainedCommands(command string) []string {
	var out []string
	for _, part := range shellSeparators.Split(command, -1) {
		part = strings.NewReplacer("'", "", "\"", "").Replace(strings.TrimSpace(part))
		for {
			next := strings.TrimSpace(commandWrappers.ReplaceAllString(part, ""))
			if next == part {
				break
			}
			part = next
		}
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// pathMatches applies a path pattern: "**" any run, "*" any run within a
// segment. A relative pattern is relative to the session working directory.
// A pattern starting with "~/" is matched as a suffix anywhere in the path
// for a deny (the adapter never looks up a home directory) and never for an
// allow.
func (p toolPolicy) pathMatches(pattern, path string, deny bool) bool {
	path = filepath.ToSlash(filepath.Clean(path))
	if !filepath.IsAbs(path) {
		path = filepath.ToSlash(filepath.Join(p.cwd, path))
	}
	pattern = filepath.ToSlash(pattern)
	switch {
	case strings.HasPrefix(pattern, "~/"):
		if !deny {
			return false
		}
		return globRegexp("**/" + strings.TrimPrefix(pattern, "~/")).MatchString(path)
	case strings.HasPrefix(pattern, "//"):
		pattern = strings.TrimPrefix(pattern, "/")
	case !strings.HasPrefix(pattern, "/"):
		pattern = filepath.ToSlash(p.cwd) + "/" + pattern
	}
	return globRegexp(pattern).MatchString(path)
}

func globRegexp(pattern string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case c == '*' && i+1 < len(pattern) && pattern[i+1] == '*':
			b.WriteString(".*")
			i++
			if i+1 < len(pattern) && pattern[i+1] == '/' {
				b.WriteString("/?")
				i++
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("(?:/.*)?$")
	return regexp.MustCompile(b.String())
}

// answer turns a decision into the protocol outcome: allow_once only, and
// reject_once before reject_always. A decision whose option is not offered
// is cancelled, never widened.
func answer(decision permissionDecision, options []acp.PermissionOption) (acp.PermissionOutcome, string) {
	var want []string
	switch decision {
	case decisionAllow:
		want = []string{acp.PermissionAllowOnce}
	case decisionReject, decisionAsk:
		want = []string{acp.PermissionRejectOnce, acp.PermissionRejectAlways}
	}
	for _, kind := range want {
		for _, o := range options {
			if o.Kind == kind {
				return acp.Selected(o.OptionID), kind
			}
		}
	}
	return acp.Cancelled(), "cancelled"
}
