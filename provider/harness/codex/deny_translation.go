package codex

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/RenseiAI/donmai/agent"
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
//     only when the lists clearly allow unrestricted reading: the deny list
//     holds no Read entry of any form (bare, "Read()", "Read(*)", "Read(**)"
//     or path-scoped, since a scoped read deny cannot be enforced inside a
//     Codex shell), and the allow list is empty, names bare Read, or is "*".
//     Then the shell stays on and the sandbox is forced to read-only with no
//     network on thread/start, thread/resume and every turn/start, whatever
//     Spec.SandboxLevel asks for. In every other case (a Read deny, or an
//     allow list naming only a path-scoped Read(...), Grep or Glob) the shell
//     tool is turned off (features.shell_tool);
//   - a command prefix becomes an exec-policy prefix_rule with decision
//     "forbidden" in the private CODEX_HOME's rules directory. An exact command
//     becomes a "prompt" rule, so the bridge's exact match decides it instead
//     of a prefix rule blocking every longer command;
//   - a path deny (Read(...), Edit(...)) is reported unsupported for now.
//
// Checked against codex-cli 0.170.0: exec_command leaves the tool list
// `codex debug prompt-input` renders under features.shell_tool=false; `codex
// execpolicy check` evaluates the rule file; a rule file that fails to parse
// is skipped whole with only a configWarning, which is why the tokens are
// restricted below; and the app-server validates the thread config.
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
)

// translateDenies is pure and deterministic, so Spawn can refuse before any
// side effect and NewSpawnPlan can rebuild the same params.
func translateDenies(spec agent.Spec) (denyPlan, error) {
	var plan denyPlan
	if spec.PermissionConfig == nil {
		return plan, nil
	}
	bareBash := false
	for _, raw := range spec.PermissionConfig.DisallowPatterns {
		line, err := plan.add(strings.TrimSpace(raw))
		if err != nil {
			return denyPlan{}, fmt.Errorf("%w: %q: %w", ErrDenyUntranslatable, raw, err)
		}
		line.Pattern = raw
		plan.report = append(plan.report, line)
		bareBash = bareBash || isBareBashDeny(raw)
	}
	// A bare Bash deny keeps a read-only shell only when reading is admitted
	// and nothing else in the list already turned the shell off.
	if bareBash {
		line := bareBashShellOff
		if !plan.disableShell && readingAdmitted(spec.PermissionConfig) {
			plan.readOnlyShell, line = true, bareBashReadOnly
		} else {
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

// readingAdmitted reports whether the lists, read in the Claude grammar,
// clearly allow unrestricted reading, the only reading a Codex shell can
// offer: the deny list holds no Read entry of any form, and the allow list is
// empty (no allow gate), names bare Read, or is "*". An allow list naming only
// a path-scoped Read(...), Grep or Glob does not.
//
// The two sides are read differently on purpose, so that a misspelling keeps
// the shell off. A deny counts as a Read entry when, trimmed, it starts with
// "read" in any letter case followed by the end or by a character that is not
// a letter or digit: bare, scoped and malformed spellings ("Read(x", "Read*",
// "Read (x)", "read") all count, while another tool whose name merely starts
// with those letters ("ReadMcpResource") does not. An allow entry opens the
// shell only when it is exactly "Read" or "*" after trimming.
func readingAdmitted(cfg *agent.PermissionConfig) bool {
	for _, deny := range cfg.DisallowPatterns {
		if isReadDeny(deny) {
			return false
		}
	}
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

// isReadDeny reports a deny entry readingAdmitted counts as a Read deny.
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
	if len(config) == 0 {
		return nil
	}
	return config
}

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
