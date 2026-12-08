package codex

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/toolpolicy"
)

// Tool-permission denies on Codex.
//
// The runner hands Codex the session's deny list as
// Spec.PermissionConfig.DisallowPatterns, in the Claude permission grammar: a
// bare tool name ("Bash"), a command pattern ("Bash(git push*)", "Bash(rm:*)",
// "Bash(env)") or a path pattern ("Read(~/.ssh/**)", "Edit(docs/**)"). The
// approval bridge (approval.go) only sees what Codex asks about, and under
// on-request Codex asks about almost nothing, so each deny is also rendered
// into the Codex mechanism that holds whether or not Codex asks:
//
//   - a bare Bash deny ("Bash", "Bash()", "Bash(*)") means "run no command",
//     but Codex has no file-reading tool other than its shell, while the
//     Claude grammar keeps reading in separate tools (Read, Grep, Glob). A
//     read-only shell reads everything the host user can read, so it opens
//     only when the lists allow reading everything except what Codex itself
//     can keep unreadable: the allow list is empty, names bare Read, or is
//     "*", and every Read deny is a path-scoped Read(<path>) that renders
//     into a Codex filesystem entry (readDenyPaths). Then the shell stays on
//     and the sandbox is forced to read-only with no network on thread/start,
//     thread/resume and every turn/start, whatever Spec.SandboxLevel asks
//     for. Without Read denies that is sandbox=read-only and a readOnly
//     sandboxPolicy without network. With them it is a permission profile
//     (codexReadShellProfileID) that extends ":read-only", turns the network
//     off and maps each denied path to "none", selected by `permissions` on
//     all three requests in place of sandbox and sandboxPolicy (Codex refuses
//     both together, and a per-turn sandboxPolicy would replace the profile).
//     The profile is used only where its enforcement has been checked
//     (ReadDenyProfileEnforced: macOS); elsewhere such lists keep the shell
//     off.
//     In every other case (a deny of every read, a Read deny that does not
//     render, or an allow list naming only a path-scoped Read(...), Grep or
//     Glob) the shell tool is turned off (features.shell_tool);
//   - a command prefix becomes an exec-policy prefix_rule with decision
//     "forbidden" in the private CODEX_HOME's rules directory. An exact command
//     becomes a "prompt" rule, so the bridge's exact match decides it instead
//     of a prefix rule blocking every longer command;
//   - a path deny (Read(...), Edit(...)) is reported unsupported for now,
//     except a Read path deny under the read-only shell above, which the
//     permission profile enforces.
//
// Checked against codex-cli 0.170.0: exec_command leaves the tool list
// `codex debug prompt-input` renders under features.shell_tool=false; `codex
// execpolicy check` evaluates the rule file; a rule file that fails to parse
// is skipped whole with only a configWarning, which is why the tokens are
// restricted below; and the app-server validates the thread config. Checked
// against codex-cli 0.172.0 with `codex sandbox -P` on macOS: a profile that
// extends ":read-only" with "none" entries refuses reading those files
// (globs included, "~/" resolved against HOME), still reads everything else
// (cat, rg, git log, git show), refuses writes, and has no network whether
// or not network.enabled=false is set.
//
// Residual risk, which no Codex setting closes:
//   - a read-only shell (bare Bash deny with unrestricted reading allowed) can
//     still read anything the host user can read, and can still run any
//     program that needs no write and no network. It can print the process
//     environment (any key injected into the session's environment) and
//     anything it reads into the transcript. MCP tools and Codex's own web
//     search are not covered by the sandbox's network setting. The approval
//     bridge declines every command request (bare Bash deny); it declines a
//     file change when the lists deny Write or Edit, as a read-only session's
//     lists do; otherwise the bridge follows the lists;
//   - prefix rules match tokens, so "git push*" does not block "git pushx",
//     and nothing blocks a program reached through its own global options
//     ("git -C dir push");
//   - Codex splits plain compound scripts ("cd x && git push") before matching,
//     but evaluates a script with redirects or substitutions as one unmatched
//     command. Wrapper programs (env, xargs, bash -c, ...) get "prompt" rules so
//     the bridge can unwrap them; a script Codex does not split never asks;
//   - a write deny of a bare Edit/Write name only reaches the bridge, and
//     Codex does not ask about patches inside the writable roots;
//   - tool names Codex has no tool for (AskUserQuestion, WebFetch, MCP tool
//     names) are reported unsupported.

// DenyStatus is one translation-report verdict, in the vocabulary of the
// harness interaction contract.
type DenyStatus string

// DenyStatus values.
const (
	DenyApplied      DenyStatus = "applied"
	DenyApproximated DenyStatus = "approximated"
	DenyUnsupported  DenyStatus = "unsupported"
)

// DenyTranslation reports how one deny pattern reached Codex.
type DenyTranslation struct {
	Pattern   string     `json:"pattern"`
	Status    DenyStatus `json:"status"`
	Mechanism string     `json:"mechanism,omitempty"`
	Note      string     `json:"note,omitempty"`
}

// ErrDenyUntranslatable refuses a spawn whose deny list Codex cannot enforce:
// dropping the deny would run the session with less protection than it asked for.
var ErrDenyUntranslatable = errors.New("codex: tool-permission deny cannot be enforced")

// SystemSubtypeToolPermissionTranslation is the SystemEvent subtype that
// carries every deny Codex enforces only approximately or not at all.
const SystemSubtypeToolPermissionTranslation = "tool_permission_translation"

const codexDenyRulesFile = "donmai-deny.rules"

// codexReadShellProfileID names the permission profile a read-only shell
// runs under when the lists also deny reading some paths.
const codexReadShellProfileID = "donmai-read-shell"

// commandWrapperPrograms run their arguments as another command. Each gets a
// "prompt" rule whenever a command deny exists, so the bridge sees the line.
var commandWrapperPrograms = []string{"bash", "command", "dash", "env", "eval", "exec", "ksh", "nice", "nohup", "sh", "time", "timeout", "xargs", "zsh"}

type execRule struct {
	tokens   []string
	decision string
}

type denyPlan struct {
	disableShell bool
	// readOnlyShell keeps the shell under a forced read-only sandbox with no
	// network: the deny list forbids commands but the lists admit reading.
	readOnlyShell bool
	// readDenyPaths are the Codex filesystem keys the read-only shell's
	// permission profile makes unreadable. Non-empty only with readOnlyShell.
	readDenyPaths []string
	rules         []execRule
	report        []DenyTranslation
}

// Report lines for a bare Bash deny, chosen once the whole list is known.
var (
	bareBashShellOff = DenyTranslation{Status: DenyApplied, Mechanism: "features.shell_tool=false"}
	bareBashReadOnly = DenyTranslation{
		Status:    DenyApproximated,
		Mechanism: "read-only sandbox without network (thread/start and thread/resume sandbox=read-only, turn/start sandboxPolicy readOnly, networkAccess=false)",
		Note:      "Codex reads files only through its shell and the lists allow unrestricted reading, so the shell stays on: it can read any file the host user can read and run commands that need no write and no network; the approval bridge declines every command Codex asks about",
	}
	bareBashReadOnlyProfile = DenyTranslation{
		Status:    DenyApproximated,
		Mechanism: "read-only permission profile without network (thread/start, thread/resume and turn/start permissions=" + codexReadShellProfileID + ", extends :read-only, network off, denied read paths none)",
		Note:      "Codex reads files only through its shell and the lists allow reading everything except the denied paths, so the shell stays on: it can read any other file the host user can read and run commands that need no write and no network; the approval bridge declines every command Codex asks about",
	}
	readDenyProfileLine = DenyTranslation{Status: DenyApplied, Mechanism: "permissions." + codexReadShellProfileID + ".filesystem none"}
)

// translateDenies is pure and deterministic, so Spawn can refuse before any
// side effect and NewSpawnPlan can rebuild the same params.
func translateDenies(spec agent.Spec) (denyPlan, error) {
	return translateDeniesOn(spec, runtime.GOOS)
}

// ReadDenyProfileEnforced reports whether the read-only shell may rely on a
// Codex permission profile to keep denied read paths unreadable on the host
// OS goos. Only macOS has been checked (`codex sandbox -P` refuses the
// profile's "none" entries, globs included). Elsewhere a session whose lists
// deny reading some paths keeps the shell off until that is verified there.
func ReadDenyProfileEnforced(goos string) bool { return goos == "darwin" }

// translateDeniesOn is translateDenies for host OS goos.
func translateDeniesOn(spec agent.Spec, goos string) (denyPlan, error) {
	var plan denyPlan
	if spec.PermissionConfig == nil {
		return plan, nil
	}
	bareBash := false
	var readPaths []string
	readBlocked := ""
	for _, raw := range spec.PermissionConfig.DisallowPatterns {
		line, err := plan.add(strings.TrimSpace(raw))
		if err != nil {
			return denyPlan{}, fmt.Errorf("%w: %q: %w", ErrDenyUntranslatable, raw, err)
		}
		line.Pattern = raw
		plan.report = append(plan.report, line)
		bareBash = bareBash || isBareBashDeny(raw)
		if !isReadDeny(raw) {
			continue
		}
		paths, err := readDenyPaths(raw, spec.Cwd)
		if err != nil && readBlocked == "" {
			readBlocked = fmt.Sprintf("the Read deny %q cannot be enforced inside a Codex shell (%v)", raw, err)
		}
		readPaths = append(readPaths, paths...)
	}
	// A bare Bash deny keeps a read-only shell only when reading is admitted,
	// every Read deny renders into the shell's permission profile, and
	// nothing else in the list already turned the shell off.
	if bareBash {
		line := bareBashShellOff
		switch {
		case !plan.disableShell && readBlocked == "" && allowAdmitsReading(spec.PermissionConfig) && (len(readPaths) == 0 || ReadDenyProfileEnforced(goos)):
			plan.readOnlyShell, line = true, bareBashReadOnly
			if len(readPaths) > 0 {
				slices.Sort(readPaths)
				plan.readDenyPaths, line = slices.Compact(readPaths), bareBashReadOnlyProfile
				for i := range plan.report {
					if isReadDeny(plan.report[i].Pattern) {
						plan.report[i] = DenyTranslation{Pattern: plan.report[i].Pattern, Status: readDenyProfileLine.Status, Mechanism: readDenyProfileLine.Mechanism}
					}
				}
			}
		case !plan.disableShell && readBlocked != "":
			plan.disableShell = true
			line.Note = readBlocked + ", so the shell tool is off"
		case !plan.disableShell && len(readPaths) > 0 && !ReadDenyProfileEnforced(goos) && allowAdmitsReading(spec.PermissionConfig):
			plan.disableShell = true
			line.Note = "denied read paths are not yet verified to be enforced by a Codex permission profile on " + goos + ", so the shell tool is off"
		default:
			plan.disableShell = true
		}
		for i := range plan.report {
			if isBareBashDeny(plan.report[i].Pattern) {
				plan.report[i] = DenyTranslation{Pattern: plan.report[i].Pattern, Status: line.Status, Mechanism: line.Mechanism, Note: line.Note}
			}
		}
	}
	if len(plan.rules) > 0 {
		for _, program := range commandWrapperPrograms {
			plan.rules = append(plan.rules, execRule{tokens: []string{program}, decision: "prompt"})
		}
	}
	return plan, nil
}

func (p *denyPlan) add(pattern string) (DenyTranslation, error) {
	name, arg, scoped := splitToolPattern(pattern)
	switch {
	case isBareBashDeny(pattern):
		// translateDenies fills the line once the whole list is known.
		return DenyTranslation{}, nil
	case name == "Bash":
		return p.addCommand(arg), nil
	case scoped && (name == "Read" || isFileChangeTool(name)):
		return DenyTranslation{Status: DenyUnsupported, Note: "path denies are not rendered into Codex yet"}, nil
	case isFileChangeTool(name):
		return DenyTranslation{Status: DenyApproximated, Mechanism: "approval bridge", Note: "Codex does not ask about patches inside the writable roots"}, nil
	}
	return DenyTranslation{Status: DenyUnsupported, Note: "Codex has no tool by this name"}, nil
}

func (p *denyPlan) addCommand(arg string) DenyTranslation {
	body, exact := strings.TrimSpace(arg), true
	if trimmed, ok := strings.CutSuffix(body, ":*"); ok {
		body, exact = trimmed, false
	} else if trimmed, ok := strings.CutSuffix(body, "*"); ok {
		body, exact = trimmed, false
	}
	tokens := strings.Fields(body)
	if len(tokens) == 0 || strings.ContainsAny(body, "*?[]{}$`'\"\\|&;<>()~!#") || strings.ContainsFunc(body, isControl) {
		p.disableShell = true
		return DenyTranslation{Status: DenyApproximated, Mechanism: "features.shell_tool=false", Note: "not a plain command prefix; the shell tool is disabled instead"}
	}
	if exact {
		p.rules = append(p.rules, execRule{tokens: tokens, decision: "prompt"})
		return DenyTranslation{Status: DenyApplied, Mechanism: "execpolicy prompt rule + approval bridge exact match"}
	}
	p.rules = append(p.rules, execRule{tokens: tokens, decision: "forbidden"})
	return DenyTranslation{Status: DenyApplied, Mechanism: "execpolicy forbidden prefix rule"}
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// isBareBashDeny reports a deny of every command: "Bash", "Bash()" or "Bash(*)".
func isBareBashDeny(pattern string) bool {
	name, arg, scoped := splitToolPattern(strings.TrimSpace(pattern))
	return name == "Bash" && (!scoped || arg == "" || arg == "*")
}

// allowAdmitsReading reports whether the allow list, read in the Claude
// grammar, admits unrestricted reading, the only reading a Codex shell can
// offer: it is empty (no allow gate), names bare Read, or is "*". An allow
// list naming only a path-scoped Read(...), Grep or Glob does not. An allow
// entry opens the shell only when it is exactly "Read" or "*" after trimming.
//
// The deny side is read by isReadDeny and readDenyPaths. A deny counts as a
// Read entry when, trimmed, it starts with "read" in any letter case followed
// by the end or by a character that is not a letter or digit: bare, scoped and
// malformed spellings ("Read(x", "Read*", "Read (x)", "read") all count, while
// another tool whose name merely starts with those letters
// ("ReadMcpResource") does not. Only a well-formed Read(<path>) renders; every
// other Read entry keeps the shell off, so a misspelling fails closed.
func allowAdmitsReading(cfg *agent.PermissionConfig) bool {
	if len(cfg.AllowPatterns) == 0 {
		return true
	}
	for _, allow := range cfg.AllowPatterns {
		if allow = strings.TrimSpace(allow); allow == "Read" || allow == "*" {
			return true
		}
	}
	return false
}

// readDenyPaths renders a Read deny as the Codex filesystem keys the
// read-only shell's permission profile maps to "none", with the meaning the
// repository's path rules give it (internal/toolpolicy CompilePaths, deny
// side), which the profile must reproduce exactly:
//
//   - "~/..." is kept for Codex to expand, "//..." and "/..." are absolute,
//     a relative path containing "/" is joined to cwd, and a relative path
//     without "/" matches at any depth under cwd ("<cwd>/**/<glob>"; Codex's
//     "**/" also matches no directory);
//   - a deny covers everything beneath a matching path. A literal key does so
//     in Codex; a glob key does not, so each glob key gets "<key>/**" beside
//     it.
//
// Only Read(<path>) renders. A deny of every read, of the whole home or of
// the whole working directory ("Read", "Read()", "Read(*)", "Read(**)",
// "Read(.)", "Read(..)", "Read(**/)", "Read(/*)", "Read(~/*)": any path made
// only of wildcard, "." and ".." segments), a malformed spelling, every glob
// form not checked against Codex (brace sets, character classes such as
// "Read(][)", escapes, parentheses, a "**" that is not a whole path segment,
// "~user", ":special"), and a pattern the repository's rules cannot compile
// (which there denies every path, such as one with invalid UTF-8) do not
// render, and the shell stays off.
func readDenyPaths(deny, cwd string) ([]string, error) {
	name, glob, scoped := splitToolPattern(strings.TrimSpace(deny))
	switch {
	case name != "Read" || !scoped:
		return nil, errors.New("not a path-scoped Read(<path>)")
	case glob == "" || glob == "*" || glob == "**":
		return nil, errors.New("it denies every read")
	case strings.ContainsAny(glob, `{}()[]\`) || strings.ContainsFunc(glob, isControl):
		return nil, errors.New("brace sets, character classes, escapes, parentheses and control characters are not rendered for Codex")
	case strings.HasPrefix(glob, "~") && !strings.HasPrefix(glob, "~/"), strings.HasPrefix(glob, ":"):
		return nil, errors.New("only ~/ home paths are supported")
	case !wholeSegmentDoubleStars(glob):
		return nil, errors.New(`"**" is rendered only as a whole path segment`)
	case deniesEverything(strings.TrimPrefix(glob, "~/")):
		return nil, errors.New("it denies every read, the whole home or the whole working directory")
	}
	// The repository's rules are the reference: a pattern they cannot
	// compile denies every path there.
	root := cwd
	if !filepath.IsAbs(root) {
		root = ""
	}
	if _, errs := toolpolicy.CompilePaths([]string{deny}, isReadTool, toolpolicy.Deny, root, "/home"); len(errs) > 0 {
		return nil, fmt.Errorf("the repository's path rules reject it: %w", errs[0])
	}
	var key string
	switch {
	case strings.HasPrefix(glob, "~/"):
		rest := filepath.Clean(glob[2:])
		if rest == "." || rest == ".." || strings.HasPrefix(rest, "../") {
			return nil, errors.New("it denies every read under home or leaves home")
		}
		key = "~/" + strings.TrimPrefix(rest, "/")
	case strings.HasPrefix(glob, "//"):
		key = filepath.Clean(glob[1:])
	case strings.HasPrefix(glob, "/"):
		key = filepath.Clean(glob)
	case root == "":
		return nil, errors.New("relative path without an absolute working directory")
	case !strings.Contains(glob, "/"):
		key = filepath.Join(root, "**", glob)
	default:
		key = filepath.Join(root, glob)
	}
	if key == "/" {
		return nil, errors.New("it denies every read")
	}
	// "<path>/**" also denies <path> itself in the repository's rules.
	if base, ok := strings.CutSuffix(key, "/**"); ok {
		if base == "" || base == "~" {
			return nil, errors.New("it denies every read")
		}
		return readDenyKeys(base), nil
	}
	return readDenyKeys(key), nil
}

// readDenyKeys is key plus, for a glob key, "<key>/**": a literal key covers
// its subtree in Codex, a glob key only the paths it names.
func readDenyKeys(key string) []string {
	if !strings.ContainsAny(key, "*?") {
		return []string{key}
	}
	return []string{key, key + "/**"}
}

// deniesEverything reports whether every segment of a path pattern is a
// wildcard, "." or "..": such a deny covers every path, the whole home or the
// whole working directory (or leaves it), and the shell could not read or
// run.
func deniesEverything(glob string) bool {
	for _, segment := range strings.Split(glob, "/") {
		if segment != "" && segment != "." && segment != ".." && strings.Trim(segment, "*?") != "" {
			return false
		}
	}
	return true
}

// wholeSegmentDoubleStars reports whether every "**" in glob is a whole path
// segment, the only form whose Codex meaning has been checked.
func wholeSegmentDoubleStars(glob string) bool {
	for _, segment := range strings.Split(glob, "/") {
		if strings.Contains(segment, "**") && segment != "**" {
			return false
		}
	}
	return true
}

func isReadTool(name string) bool { return name == "Read" }

// isReadDeny reports a deny entry that counts as a Read deny (see
// allowAdmitsReading).
func isReadDeny(deny string) bool {
	deny = strings.TrimSpace(deny)
	if len(deny) < len("read") || !strings.EqualFold(deny[:len("read")], "read") {
		return false
	}
	rest := deny[len("read"):]
	if rest == "" {
		return true
	}
	next, _ := utf8.DecodeRuneInString(rest)
	return !unicode.IsLetter(next) && !unicode.IsDigit(next)
}

// threadConfig is the thread/start and thread/resume `config` override.
func (p denyPlan) threadConfig() map[string]any {
	config := map[string]any{}
	if p.disableShell {
		config["features"] = map[string]any{"shell_tool": false}
	}
	if p.usesProfile() {
		filesystem := make(map[string]any, len(p.readDenyPaths))
		for _, path := range p.readDenyPaths {
			filesystem[path] = "none"
		}
		// Codex requires default_permissions whenever a config layer defines
		// [permissions] profiles. thread/start's request-level `permissions`
		// param satisfies initial thread creation, but ChatGPT OAuth turns
		// reload workspace requirements from the thread config layer alone
		// and fail with "failed to load workspace requirements: invalid input
		// parameter" if default_permissions is omitted.
		config["default_permissions"] = codexReadShellProfileID
		config["permissions"] = map[string]any{codexReadShellProfileID: map[string]any{
			"extends":    ":read-only",
			"network":    map[string]any{"enabled": false},
			"filesystem": filesystem,
		}}
	}
	if len(config) == 0 {
		return nil
	}
	return config
}

// usesProfile reports whether the read-only shell runs under the permission
// profile, selected by `permissions` in place of sandbox and sandboxPolicy.
func (p denyPlan) usesProfile() bool { return p.readOnlyShell && len(p.readDenyPaths) > 0 }

// execPolicyRules renders the rule file staged into CODEX_HOME/rules.
func (p denyPlan) execPolicyRules() string {
	var b strings.Builder
	for _, rule := range p.rules {
		quoted := make([]string, len(rule.tokens))
		for i, token := range rule.tokens {
			quoted[i] = strconv.Quote(token)
		}
		fmt.Fprintf(&b, "prefix_rule(pattern=[%s], decision=%q, justification=%q)\n",
			strings.Join(quoted, ", "), rule.decision, "denied by the session tool policy")
	}
	return b.String()
}

// notice reports every deny Codex does not enforce as asked, or nil.
func (p denyPlan) notice() *agent.SystemEvent {
	var weak []DenyTranslation
	for _, line := range p.report {
		if line.Status != DenyApplied {
			weak = append(weak, line)
		}
	}
	if len(weak) == 0 {
		return nil
	}
	return &agent.SystemEvent{
		Subtype: SystemSubtypeToolPermissionTranslation,
		Message: fmt.Sprintf("%d of %d tool-permission denies are approximated or unsupported on Codex", len(weak), len(p.report)),
		Raw:     weak,
	}
}
