package antigravity

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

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
//  3. A mode switch is refused, because a mode can change what the program
//     asks about. A kind the protocol does not define is refused, and so is
//     an "other" request (or one without a kind) that names no tool.
//  4. A deny entry that matches refuses. A deny entry that applies but
//     cannot be checked (no command or path, raw input the adapter does not
//     read, a command with "$", a backslash or non-ASCII text) refuses too.
//  5. With an allow list, only a request an entry covers whole is allowed:
//     every path, the whole command.
//  6. Otherwise the default decision: allow, deny, or ask. A Headless
//     session has nobody to ask, so ask is refused.
//
// A request answers to its tool name, to the grammar names of its kind, and
// to the names of whatever its input carries that its kind does not account
// for (a command, a path, an address), so choosing another kind or a tool
// name does not step around a scoped entry. The files the adapter serves
// itself (fs/read_text_file) get the decision of a read request.
//
// Allowed requests are answered allow_once, never allow_always: the program
// must keep asking so every call is checked. Residual risk: a call the
// program runs without asking is not checked, which is why the launch record
// reports the tool policy approximated, the deny baseline is best effort, and
// no level above bypass is declared.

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

// Grammar names by what a request touches.
var (
	readToolNames  = []string{"Read", "Grep", "Glob"}
	writeToolNames = []string{"Edit", "Write", "MultiEdit", "NotebookEdit"}
	shellToolNames = []string{"Bash"}
	webToolNames   = []string{"WebFetch", "WebSearch"}
)

// toolNamesForKind are the names of the shared tool grammar a request of
// each kind answers to. A Read entry covers the read-only file tools, search
// included. think and other are not placed: what such a request answers to
// comes from its tool name and what its input carries.
var toolNamesForKind = map[string][]string{
	kindRead:    {"Read"},
	kindEdit:    writeToolNames,
	kindDelete:  writeToolNames,
	kindMove:    writeToolNames,
	kindSearch:  readToolNames,
	kindExecute: shellToolNames,
	kindFetch:   webToolNames,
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
	kind string
	name string
	// names are the grammar names the request answers to.
	names   []string
	command string
	// commandUnsure is set when the raw input carries a second command or
	// an argument field: the command that runs cannot be read whole.
	commandUnsure bool
	paths         []string
	url           string
	// base is the directory the raw input names for its relative paths
	// (cwd, workdir); relative paths are read against it.
	base string
	// unread is set when the raw input carries a key the adapter does not
	// read, which could name a path, a command or an address.
	unread bool
}

// Raw input keys the adapter reads.
var (
	commandKeys = []string{"command", "cmd"}
	argKeys     = []string{"args", "argv", "arguments"}
	pathKeys    = []string{
		"path", "paths", "file_path", "filePath", "file", "filename", "absolute_path", "abs_path",
		"source", "src", "from", "old_path", "oldPath", "source_path",
		"destination", "dest", "dst", "to", "target", "new_path", "newPath", "destination_path", "target_path",
		"dir", "directory",
	}
	urlKeys = []string{"url"}
	// baseKeys name the directory relative paths are read against.
	baseKeys = []string{"cwd", "workdir", "working_directory", "workingDirectory"}
	// contentKeys carry text, flags or numbers, never a path, a command or
	// an address.
	contentKeys = []string{
		"content", "contents", "text", "old_string", "new_string", "old_text", "new_text", "oldText", "newText",
		"replace_all", "description", "explanation", "instruction", "instructions", "title",
		"limit", "offset", "line", "timeout", "query", "pattern", "prompt",
		"run_in_background", "is_background",
	}
)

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
	readRawInput(&r, call.RawInput)
	r.names = requestNames(r)
	return r
}

func readRawInput(r *toolRequest, raw json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	var input map[string]json.RawMessage
	if json.Unmarshal(raw, &input) != nil {
		r.unread = true
		return
	}
	commands := 0
	for key, value := range input {
		switch {
		case slices.Contains(commandKeys, key):
			commands++
			if cmd, ok := commandText(value); ok {
				r.command = cmd
			} else {
				r.commandUnsure = true
			}
		case slices.Contains(argKeys, key):
			r.commandUnsure = true
		case slices.Contains(pathKeys, key):
			paths, ok := pathText(value)
			if !ok {
				r.unread = true
			}
			r.paths = append(r.paths, paths...)
		case slices.Contains(baseKeys, key):
			var base string
			if json.Unmarshal(value, &base) != nil || (r.base != "" && r.base != base) {
				r.unread = true
			}
			r.base = base
		case slices.Contains(urlKeys, key):
			if json.Unmarshal(value, &r.url) != nil {
				r.unread = true
			}
		case slices.Contains(contentKeys, key):
		default:
			r.unread = true
		}
	}
	if commands > 1 {
		r.commandUnsure = true
	}
	if r.base = strings.TrimSpace(r.base); r.base != "" {
		for i, path := range r.paths {
			if !filepath.IsAbs(path) && !strings.HasPrefix(path, "~") {
				r.paths[i] = filepath.Join(r.base, path)
			}
		}
	}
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

// pathText reads a path given as a string or a list of strings.
func pathText(raw json.RawMessage) ([]string, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if strings.TrimSpace(s) == "" {
			return nil, true
		}
		return []string{s}, true
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return list, true
	}
	return nil, false
}

// requestNames are the grammar names a request answers to: its tool name,
// the names of its kind, and the names of whatever its input carries that
// its kind does not account for, so a scoped entry cannot be stepped around
// by choosing another kind.
func requestNames(r toolRequest) []string {
	var names []string
	if r.name != "" {
		names = append(names, r.name)
	}
	byKind, placed := toolNamesForKind[r.kind]
	names = append(names, byKind...)
	if (r.command != "" || r.commandUnsure) && r.kind != kindExecute {
		names = append(names, shellToolNames...)
	}
	if r.url != "" && r.kind != kindFetch {
		names = append(names, webToolNames...)
	}
	if len(r.paths) > 0 && !placed {
		names = append(names, readToolNames...)
		names = append(names, writeToolNames...)
	}
	if r.unread && !placed {
		names = append(names, shellToolNames...)
		names = append(names, readToolNames...)
		names = append(names, writeToolNames...)
		names = append(names, webToolNames...)
	}
	return names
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
	_, placed := toolNamesForKind[r.kind]
	switch {
	case r.kind == kindSwitchMode:
		return decisionReject, "a mode switch is never allowed"
	case !placed && r.kind != kindThink && r.kind != kindOther && r.kind != "":
		return decisionReject, "not a tool kind of the protocol"
	case !placed && r.kind != kindThink && r.name == "":
		return decisionReject, "no tool kind or name"
	}
	return p.decideRequest(r)
}

// decideFileRead answers a read the adapter serves itself
// (fs/read_text_file): the same decision as a read request naming every
// form of the path, so a deny on any form refuses and an allow must cover
// them all.
func (p toolPolicy) decideFileRead(paths ...string) (permissionDecision, string) {
	if p.bypass {
		return decisionAllow, "bypass level"
	}
	r := toolRequest{kind: kindRead, paths: paths}
	r.names = requestNames(r)
	return p.decideRequest(r)
}

func (p toolPolicy) decideRequest(r toolRequest) (permissionDecision, string) {
	for _, e := range p.deny {
		match, sure := p.matches(e, r, true)
		if match || !sure {
			return decisionReject, "deny entry " + e.raw
		}
	}
	if len(p.allow) > 0 {
		for _, e := range p.allow {
			if match, sure := p.matches(e, r, false); match && sure {
				return decisionAllow, "allow entry " + e.raw
			}
		}
		return decisionReject, "not in the allow list"
	}
	return p.fallback, "default decision"
}

// matches reports whether entry e covers request r. sure is false when e
// applies to the request's tool but the request does not show what e's
// argument needs (no command, no path, a command or input the adapter cannot
// read whole), so a deny must refuse and an allow must not admit. A deny
// covers the request when any of its paths matches; an allow only when all
// of them do.
func (p toolPolicy) matches(e policyEntry, r toolRequest, deny bool) (match, sure bool) {
	if !nameMatches(e.name, r.names) {
		return false, true
	}
	if !e.scoped || e.arg == "" || e.arg == "*" {
		return true, true
	}
	if r.unread {
		return false, false
	}
	switch {
	case strings.EqualFold(e.name, "Bash"):
		if r.command == "" || r.commandUnsure || !plainCommand(r.command) {
			return false, false
		}
		return commandMatches(e.arg, r.command, deny), true
	case strings.EqualFold(e.name, "WebFetch"):
		domain, ok := strings.CutPrefix(e.arg, "domain:")
		host, plain := urlHost(r.url)
		if !ok || !plain || host == "" {
			return false, false
		}
		domain = strings.TrimRight(strings.ToLower(strings.TrimSpace(domain)), ".")
		return host == domain || strings.HasSuffix(host, "."+domain), true
	case len(r.paths) > 0:
		for _, path := range r.paths {
			hit := p.pathMatches(e.arg, path, deny)
			if deny && hit {
				return true, true
			}
			if !deny && !hit {
				return false, true
			}
		}
		return !deny, true
	default:
		return false, false
	}
}

// plainCommand reports whether a command line can be read without
// expanding anything: no "$" expansion, no backslash escape and no text
// outside printable ASCII. Anything else is refused under a command entry.
func plainCommand(command string) bool {
	for _, c := range command {
		if c == '$' || c == '\\' || c > '~' || (c < ' ' && c != '\t' && c != '\n') {
			return false
		}
	}
	return true
}

// urlHost returns the host of an address, lower-cased and without
// trailing dots. plain is false when the address cannot be placed with
// certainty: a backslash or white space anywhere, or in its authority a
// percent sign (clients decode it), text outside ASCII (an
// internationalised name maps to another host) or nothing at all. A domain
// entry refuses such an address. It parses text only; the adapter makes no
// network call.
func urlHost(address string) (host string, plain bool) {
	if strings.ContainsAny(address, "\\ \t\r\n") {
		return "", false
	}
	_, rest, ok := strings.Cut(address, "//")
	if !ok {
		return "", false
	}
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	if strings.Contains(rest, "%") || !isASCII(rest) {
		return "", false
	}
	if i := strings.LastIndexByte(rest, '@'); i >= 0 {
		rest = rest[i+1:]
	}
	if i := strings.LastIndexByte(rest, ':'); i >= 0 && !strings.Contains(rest[i:], "]") {
		rest = rest[:i]
	}
	host = strings.TrimRight(strings.ToLower(strings.Trim(rest, "[]")), ".")
	return host, host != ""
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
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
// chained command to match, so chaining can only make a deny wider. The
// program is compared by its base name, ignoring case.
func commandMatches(pattern, command string, deny bool) bool {
	prefix, open := strings.CutSuffix(pattern, ":*")
	if !open {
		prefix, open = strings.CutSuffix(pattern, "*")
	}
	prefix = normalCommand(prefix)
	one := func(cmd string) bool {
		cmd = normalCommand(cmd)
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
		for _, stages := range segments {
			for _, stage := range stages {
				if one(stage) || wrappedMatches(stage, one) {
					return true
				}
			}
		}
		return false
	}
	if len(segments) != 1 || !one(command) {
		return false
	}
	for _, stage := range segments[0] {
		if !one(stage) {
			return false
		}
	}
	return true
}

// commandRunners are programs that run another command given among their
// arguments. Their options are not parsed: in a deny, a stage that starts
// with one is tested at every later word, so an option that takes an
// argument (env -u NAME, nice -n 5, exec -a NAME) cannot hide the program.
var commandRunners = map[string]bool{
	"builtin": true, "command": true, "env": true, "exec": true, "eval": true, "nohup": true, "time": true,
	"nice": true, "ionice": true, "timeout": true, "stdbuf": true, "setsid": true, "chrt": true, "taskset": true,
	"xargs": true, "parallel": true, "find": true, "watch": true, "flock": true, "chroot": true,
	"sudo": true, "doas": true, "su": true, "runuser": true,
	"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "fish": true,
}

// wrappedMatches tests a deny at every word after a leading command runner.
func wrappedMatches(stage string, one func(string) bool) bool {
	words := strings.Fields(stage)
	if len(words) < 2 || !commandRunners[normalCommand(words[0])] {
		return false
	}
	for i := 1; i < len(words); i++ {
		if one(strings.Join(words[i:], " ")) {
			return true
		}
	}
	return false
}

// normalCommand collapses white space and reduces the program, the first
// word, to its lower-cased base name.
func normalCommand(cmd string) string {
	words := strings.Fields(cmd)
	if len(words) == 0 {
		return ""
	}
	first := words[0]
	if i := strings.LastIndexByte(first, '/'); i >= 0 && i < len(first)-1 {
		first = first[i+1:]
	}
	words[0] = strings.ToLower(first)
	return strings.Join(words, " ")
}

// shellSeparators split a command line into the commands it runs. Quotes
// are not honoured: splitting inside a quoted argument only adds segments,
// which can only widen a deny or narrow an allow.
var shellSeparators = regexp.MustCompile("(?:&&|\\|\\||\\$\\(|[;&|\\n()`])")

// commandWrappers matches one leading word that runs the rest of the line
// as a command, or a shell reserved word that starts a command.
var commandWrappers = regexp.MustCompile(`^(?i:(?:[A-Za-z_][A-Za-z0-9_]*=\S*|[{}!]|(?:if|then|elif|else|do|while|until|fi|done)|(?:\S*/)?(?:env|command|builtin|exec|nohup|time|nice|xargs|eval|sudo)(?:\s+-\S+)*|(?:\S*/)?timeout(?:\s+-\S+)*\s+\S+|(?:\S*/)?(?:ba|z|da|k)?sh(?:\s+-\S+)*\s+-[A-Za-z]*c)(?:\s+|$))`)

// chainedCommands returns, for each command the line runs, every form of it
// as its leading words are peeled one at a time: "do sudo ls" gives
// "do sudo ls", "sudo ls" and "ls", so a deny on the wrapper and a deny on
// the wrapped program both see it.
func chainedCommands(command string) [][]string {
	var out [][]string
	for _, part := range shellSeparators.Split(command, -1) {
		part = strings.NewReplacer("'", "", "\"", "").Replace(strings.TrimSpace(part))
		var stages []string
		for part != "" {
			stages = append(stages, part)
			loc := commandWrappers.FindStringIndex(part)
			if loc == nil || loc[1] == 0 {
				break
			}
			part = strings.TrimSpace(part[loc[1]:])
		}
		if len(stages) > 0 {
			out = append(out, stages)
		}
	}
	return out
}

// pathMatches applies a path pattern: "**" any run, "*" any run within a
// segment. A relative pattern is relative to the session working directory.
// A pattern starting with "~/" is matched as a suffix anywhere in the path
// for a deny (the adapter never looks up a home directory) and never for an
// allow. Both sides are compared in one Unicode normal form, since the
// default file systems of macOS and Windows treat the forms as one name. A
// deny also folds case, because those file systems do, and a deny on
// "dir/**" also covers "dir" itself, since deleting or moving the directory
// reaches everything under it.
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
		pattern = "**/" + strings.TrimPrefix(pattern, "~/")
	case strings.HasPrefix(pattern, "//"):
		pattern = strings.TrimPrefix(pattern, "/")
	case !strings.HasPrefix(pattern, "/"):
		pattern = filepath.ToSlash(p.cwd) + "/" + pattern
	}
	if deny {
		if trimmed, ok := strings.CutSuffix(pattern, "/**"); ok && trimmed != "" {
			pattern = trimmed
		}
	}
	fold := comparableName(deny)
	return globRegexp(fold(pattern)).MatchString(fold(path))
}

// comparableName returns the form a path and a pattern are compared in:
// decomposed Unicode, and for a deny also case-folded.
func comparableName(foldCase bool) func(string) string {
	if !foldCase {
		return norm.NFD.String
	}
	return func(s string) string { return norm.NFD.String(cases.Fold().String(norm.NFD.String(s))) }
}

// globRegexp compiles a path glob rune by rune.
func globRegexp(pattern string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	runes := []rune(pattern)
	for i := 0; i < len(runes); i++ {
		switch c := runes[i]; {
		case c == '*' && i+1 < len(runes) && runes[i+1] == '*':
			i++
			if i+1 < len(runes) && runes[i+1] == '/' {
				b.WriteString("(?:.*/)?")
				i++
			} else {
				b.WriteString(".*")
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			// One character, with any combining marks of its decomposed form.
			b.WriteString(`[^/]\p{M}*`)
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
