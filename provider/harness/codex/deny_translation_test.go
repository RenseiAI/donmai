package codex

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/codeintelcontract"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/internal/toolpolicy"
)

func denySpec(level agent.SandboxLevel, denies ...string) agent.Spec {
	return agent.Spec{
		Cwd: "/w", Prompt: "p", SandboxLevel: level, Autonomous: true,
		PermissionConfig: &agent.PermissionConfig{DisallowPatterns: denies},
	}
}

const wrapperPromptRules = `prefix_rule(pattern=["bash"], decision="prompt", justification="denied by the session tool policy")
prefix_rule(pattern=["command"], decision="prompt", justification="denied by the session tool policy")
prefix_rule(pattern=["dash"], decision="prompt", justification="denied by the session tool policy")
prefix_rule(pattern=["env"], decision="prompt", justification="denied by the session tool policy")
prefix_rule(pattern=["eval"], decision="prompt", justification="denied by the session tool policy")
prefix_rule(pattern=["exec"], decision="prompt", justification="denied by the session tool policy")
prefix_rule(pattern=["ksh"], decision="prompt", justification="denied by the session tool policy")
prefix_rule(pattern=["nice"], decision="prompt", justification="denied by the session tool policy")
prefix_rule(pattern=["nohup"], decision="prompt", justification="denied by the session tool policy")
prefix_rule(pattern=["sh"], decision="prompt", justification="denied by the session tool policy")
prefix_rule(pattern=["time"], decision="prompt", justification="denied by the session tool policy")
prefix_rule(pattern=["timeout"], decision="prompt", justification="denied by the session tool policy")
prefix_rule(pattern=["xargs"], decision="prompt", justification="denied by the session tool policy")
prefix_rule(pattern=["zsh"], decision="prompt", justification="denied by the session tool policy")
`

// TestDenyTranslationCodexParams pins the exact Codex request params and rule
// file each deny form produces.
func TestDenyTranslationCodexParams(t *testing.T) {
	t.Parallel()
	noShell := map[string]any{"features": map[string]any{"shell_tool": false}}
	for _, tc := range []struct {
		name       string
		spec       agent.Spec
		config     map[string]any
		rules      string
		statuses   []DenyStatus
		wantNotice bool
	}{
		{name: "bare Bash keeps a read-only shell while reading is admitted", spec: denySpec(agent.SandboxWorkspaceWrite, "Bash"), statuses: []DenyStatus{DenyApproximated}, wantNotice: true},
		{name: "Bash(*) keeps a read-only shell while reading is admitted", spec: denySpec(agent.SandboxWorkspaceWrite, "Bash(*)"), statuses: []DenyStatus{DenyApproximated}, wantNotice: true},
		{name: "bare Bash with a bare Read deny disables the shell tool", spec: denySpec(agent.SandboxWorkspaceWrite, "Bash", "Read"), config: noShell, statuses: []DenyStatus{DenyApplied, DenyUnsupported}, wantNotice: true},
		{name: "Bash() with no read tool allowed disables the shell tool", spec: withAllow(denySpec(agent.SandboxWorkspaceWrite, "Bash()"), "Edit", "WebFetch"), config: noShell, statuses: []DenyStatus{DenyApplied}},
		{name: "bare Bash beside a non-plain pattern disables the shell tool", spec: denySpec(agent.SandboxWorkspaceWrite, "Bash", "Bash(git * --force)"), config: noShell, statuses: []DenyStatus{DenyApplied, DenyApproximated}, wantNotice: true},
		{
			name: "star and colon-star prefixes are forbidden rules", spec: denySpec(agent.SandboxWorkspaceWrite, "Bash(git push*)", "Bash(gh pr merge:*)", "Bash(pnpm *)"),
			rules: `prefix_rule(pattern=["git", "push"], decision="forbidden", justification="denied by the session tool policy")
prefix_rule(pattern=["gh", "pr", "merge"], decision="forbidden", justification="denied by the session tool policy")
prefix_rule(pattern=["pnpm"], decision="forbidden", justification="denied by the session tool policy")
` + wrapperPromptRules,
			statuses: []DenyStatus{DenyApplied, DenyApplied, DenyApplied},
		},
		{
			name: "an exact command is a prompt rule", spec: denySpec(agent.SandboxWorkspaceWrite, "Bash(env)"),
			rules:    `prefix_rule(pattern=["env"], decision="prompt", justification="denied by the session tool policy")` + "\n" + wrapperPromptRules,
			statuses: []DenyStatus{DenyApplied},
		},
		{name: "a mid-pattern wildcard disables the shell tool", spec: denySpec(agent.SandboxWorkspaceWrite, "Bash(git * --force)"), config: noShell, statuses: []DenyStatus{DenyApproximated}, wantNotice: true},
		{name: "path denies are reported until rendered", spec: denySpec(agent.SandboxWorkspaceWrite, "Read(~/.ssh/**)"), statuses: []DenyStatus{DenyUnsupported}, wantNotice: true},
		{name: "tool names Codex lacks are reported", spec: denySpec(agent.SandboxWorkspaceWrite, "AskUserQuestion", "Edit"), statuses: []DenyStatus{DenyUnsupported, DenyApproximated}, wantNotice: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan := NewSpawnPlan(tc.spec)
			if plan.DenyErr != nil {
				t.Fatalf("DenyErr = %v", plan.DenyErr)
			}
			if got, _ := plan.ThreadStart["config"].(map[string]any); !reflect.DeepEqual(got, tc.config) {
				t.Errorf("thread/start config = %#v, want %#v", got, tc.config)
			}
			if got, _ := plan.ThreadResume["config"].(map[string]any); !reflect.DeepEqual(got, tc.config) {
				t.Errorf("thread/resume config = %#v, want %#v", got, tc.config)
			}
			// Only a read-only shell overrides the requested sandbox.
			readOnly := tc.config == nil && slices.ContainsFunc(tc.spec.PermissionConfig.DisallowPatterns, isBareBashDeny)
			wantSandbox, wantPolicy := "workspace-write", "workspaceWrite"
			if readOnly {
				wantSandbox, wantPolicy = "read-only", "readOnly"
			}
			if got := plan.ThreadStart["sandbox"]; got != wantSandbox {
				t.Errorf("thread/start sandbox = %v, want %s", got, wantSandbox)
			}
			if got, ok := plan.ThreadResume["sandbox"]; readOnly != ok || (ok && got != wantSandbox) {
				t.Errorf("thread/resume sandbox = %v (present %v), want present only for a read-only shell", got, ok)
			}
			if policy, _ := plan.TurnStart["sandboxPolicy"].(map[string]any); policy["type"] != wantPolicy || policy["networkAccess"] != !readOnly {
				t.Errorf("turn/start sandboxPolicy = %#v, want type %s, networkAccess %v", policy, wantPolicy, !readOnly)
			}
			if plan.ExecPolicyRules != tc.rules {
				t.Errorf("rules =\n%s\nwant\n%s", plan.ExecPolicyRules, tc.rules)
			}
			var statuses []DenyStatus
			for _, line := range plan.DenyReport {
				statuses = append(statuses, line.Status)
			}
			if !reflect.DeepEqual(statuses, tc.statuses) {
				t.Errorf("report statuses = %v, want %v", statuses, tc.statuses)
			}
			if got := plan.denyNotice != nil; got != tc.wantNotice {
				t.Errorf("warning notice = %v, want %v", got, tc.wantNotice)
			}
		})
	}
}

func withAllow(spec agent.Spec, allows ...string) agent.Spec {
	spec.PermissionConfig.AllowPatterns = allows
	return spec
}

// readOnlySessionPermissions are the tool-permission lists a read-only
// research session reaches Codex with: the runner's default denies, then the
// work type's.
func readOnlySessionPermissions() *agent.PermissionConfig {
	return &agent.PermissionConfig{
		AllowPatterns: append([]string{"Bash(*)", "Edit", "Write", "Read", "Grep", "Glob", "Task"}, codeintelcontract.Names()...),
		DisallowPatterns: []string{
			"AskUserQuestion", "mcp__claude_ai_Linear__*",
			"Bash", "Write", "Edit", "MultiEdit", "NotebookEdit", "Task", "Agent",
		},
	}
}

// TestCodexReadOnlyResearchSession_ShellCanReadButCannotWriteOrReachNetwork:
// a read-only research session on Codex gets a shell in which cat, rg, git log
// and git diff are possible (the shell tool stays on, the sandbox is
// read-only), and it cannot write a file or reach the network (the sandbox has
// no writable roots and networkAccess is false), on thread/start,
// thread/resume and every turn/start, whatever sandbox the session asked for.
// Codex has no other way to read files than its shell.
func TestCodexReadOnlyResearchSession_ShellCanReadButCannotWriteOrReachNetwork(t *testing.T) {
	t.Parallel()
	readOnlyNoNetwork := map[string]any{"type": "readOnly", "networkAccess": false}
	for _, tc := range []struct {
		name  string
		level agent.SandboxLevel
		extra []string
		rules bool
	}{
		{name: "workspace-write", level: agent.SandboxWorkspaceWrite},
		{name: "full access", level: agent.SandboxFullAccess},
		{name: "read-only loses the network", level: agent.SandboxReadOnly},
		{name: "unset", level: ""},
		{name: "command prefixes still become rules", level: agent.SandboxWorkspaceWrite, extra: []string{"Bash(git push*)"}, rules: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := agent.Spec{Cwd: "/w", Prompt: "p", SandboxLevel: tc.level, Autonomous: true, PermissionConfig: readOnlySessionPermissions()}
			spec.PermissionConfig.DisallowPatterns = append(spec.PermissionConfig.DisallowPatterns, tc.extra...)
			plan := NewSpawnPlan(spec)
			if plan.DenyErr != nil {
				t.Fatalf("DenyErr = %v", plan.DenyErr)
			}
			for method, params := range map[string]map[string]any{"thread/start": plan.ThreadStart, "thread/resume": plan.ThreadResume} {
				if config, ok := params["config"]; ok {
					t.Errorf("%s config = %#v; the shell tool must stay on", method, config)
				}
				if got := params["sandbox"]; got != "read-only" {
					t.Errorf("%s sandbox = %v, want read-only", method, got)
				}
			}
			// The exact policy: no writableRoots key, no network.
			if got := plan.TurnStart["sandboxPolicy"]; !reflect.DeepEqual(got, readOnlyNoNetwork) {
				t.Errorf("turn/start sandboxPolicy = %#v, want %#v", got, readOnlyNoNetwork)
			}
			if got := turnStartParams("thread-2", spec, plan.PromptInput)["sandboxPolicy"]; !reflect.DeepEqual(got, readOnlyNoNetwork) {
				t.Errorf("a later turn/start sandboxPolicy = %#v, want %#v", got, readOnlyNoNetwork)
			}
			if got := strings.HasPrefix(plan.ExecPolicyRules, `prefix_rule(pattern=["git", "push"], decision="forbidden"`); got != tc.rules {
				t.Errorf("rules = %q; want the git push rule: %v", plan.ExecPolicyRules, tc.rules)
			}
			var bash DenyTranslation
			for _, line := range plan.DenyReport {
				if line.Pattern == "Bash" {
					bash = line
				}
			}
			if bash.Status != DenyApproximated || !strings.Contains(bash.Mechanism, "read-only sandbox without network") || !strings.Contains(bash.Note, "reads files only through its shell") {
				t.Errorf("Bash report line = %+v", bash)
			}
			if plan.denyNotice == nil {
				t.Fatal("no tool_permission_translation notice")
			}
			weak, _ := plan.denyNotice.Raw.([]DenyTranslation)
			if plan.denyNotice.Subtype != SystemSubtypeToolPermissionTranslation || !slices.Contains(weak, bash) {
				t.Errorf("notice = %+v; want the Bash line listed", plan.denyNotice)
			}
		})
	}
}

// TestCodexReadOnlyResearchSession_BridgeDeclinesEveryEscalationAndPatch:
// under on-request Codex may still ask to leave the read-only sandbox, run a
// command with escalation or apply a patch; the approval bridge declines every
// such request for a read-only research session's lists.
func TestCodexReadOnlyResearchSession_BridgeDeclinesEveryEscalationAndPatch(t *testing.T) {
	t.Parallel()
	spec := agent.Spec{Cwd: "/w", Prompt: "p", SandboxLevel: agent.SandboxWorkspaceWrite, Autonomous: true, PermissionConfig: readOnlySessionPermissions()}
	if got := resolveApprovalPolicy(spec); got != "on-request" {
		t.Fatalf("approval policy = %s, want on-request", got)
	}
	bridge := NewApprovalBridge(spec.PermissionConfig)
	for _, tc := range []struct {
		name, method string
		params       map[string]any
	}{
		{"command", "item/commandExecution/requestApproval", map[string]any{"threadId": "t", "turnId": "u", "itemId": "i", "command": "cat README.md", "cwd": "/w"}},
		{"escalation outside the sandbox", "item/commandExecution/requestApproval", map[string]any{"threadId": "t", "command": "touch notes.md", "reason": "requires escalated permissions", "proposedExecpolicyAmendment": []any{"touch"}}},
		{"network escalation", "item/commandExecution/requestApproval", map[string]any{"threadId": "t", "command": "curl https://example.com"}},
		{"command without a command line", "item/commandExecution/requestApproval", map[string]any{"threadId": "t", "itemId": "i"}},
		{"permissions escalation", "item/permissions/requestApproval", map[string]any{"threadId": "t", "permissions": map[string]any{"network": map[string]any{"enabled": true}}}},
		{"legacy command", "execCommandApproval", map[string]any{"command": "ls"}},
		{"legacy nested command", "execCommandApproval", map[string]any{"call": map[string]any{"command": "git status"}}},
		{"file change", "item/fileChange/requestApproval", map[string]any{"threadId": "t", "itemId": "i", "reason": "edit", "grantRoot": "/w"}},
		{"file change with a path", "item/fileChange/requestApproval", map[string]any{"filePath": "/w/src/main.go"}},
		{"legacy patch", "applyPatchApproval", map[string]any{"fileChanges": map[string]any{"/w/src/main.go": map[string]any{"update": map[string]any{"unified_diff": "@@"}}}}},
		{"legacy patch with a path", "applyPatchApproval", map[string]any{"path": "/w/src/main.go"}},
	} {
		if !(&Handle{}).isApprovalMethod(tc.method) {
			t.Errorf("%s: %s does not reach the approval bridge", tc.name, tc.method)
			continue
		}
		if got := bridge.Evaluate(parseApprovalRequest(tc.params, spec.Cwd)); got.Action != ActionDecline {
			t.Errorf("%s: %s = %s, want decline", tc.name, tc.method, got.Action)
		}
	}
}

// TestCodexReadOnlyResearchSession_RecordStatesTheApproximation: the session
// record says what the session got. The tool_permission_translation event
// lists the Bash deny as approximated by the read-only sandbox, the
// translation report marks the sandbox as tightened, and the effective
// settings echo reads shell on, sandbox read-only, network off.
func TestCodexReadOnlyResearchSession_RecordStatesTheApproximation(t *testing.T) {
	t.Parallel()
	spec := agent.Spec{Cwd: "/w", Prompt: "p", Model: "gpt-5.6-sol", SandboxLevel: agent.SandboxWorkspaceWrite, Autonomous: true, PermissionConfig: readOnlySessionPermissions()}

	notice := NewSpawnPlan(spec).denyNotice
	if notice == nil || notice.Subtype != SystemSubtypeToolPermissionTranslation {
		t.Fatalf("notice = %+v; want a %s event", notice, SystemSubtypeToolPermissionTranslation)
	}
	weak, _ := notice.Raw.([]DenyTranslation)
	if i := slices.IndexFunc(weak, func(l DenyTranslation) bool { return l.Pattern == "Bash" }); i < 0 ||
		weak[i].Status != DenyApproximated || !strings.HasPrefix(weak[i].Mechanism, "read-only sandbox without network") {
		t.Errorf("notice lines = %+v; want Bash approximated by the read-only sandbox", weak)
	}

	line, ok := translateInstructions(spec).Line(agent.InstructionSandbox)
	if !ok || line.Requested != "workspace-write" || line.Outcome != agent.TranslationApproximated || !strings.Contains(line.Native, "read-only") {
		t.Errorf("sandbox translation = %+v (present %v); want workspace-write approximated by read-only", line, ok)
	}

	resp := realWireThreadStartResponse(realWireThread("t"))
	resp["sandbox"] = map[string]any{"type": "readOnly", "networkAccess": false}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	ev, ok := effectiveSettings(spec, raw)
	if !ok {
		t.Fatal("no effective settings")
	}
	got := map[string]agent.EffectiveSetting{}
	for _, s := range ev.Settings {
		got[s.Setting] = s
	}
	for setting, want := range map[string]string{effectiveSettingShell: "on", agent.InstructionSandbox: "read-only", effectiveSettingNetwork: "off"} {
		if s := got[setting]; s.Applied != want || s.Requested != want || s.Mismatch {
			t.Errorf("effective %s = %+v; want requested and applied %s", setting, s, want)
		}
	}
	// A response that kept the network open is reported as a mismatch.
	resp["sandbox"] = map[string]any{"type": "readOnly", "networkAccess": true}
	raw, _ = json.Marshal(resp)
	if ev, _ := effectiveSettings(spec, raw); !slices.ContainsFunc(ev.Settings, func(s agent.EffectiveSetting) bool {
		return s.Setting == effectiveSettingNetwork && s.Applied == "on" && s.Mismatch
	}) {
		t.Errorf("open network not flagged: %+v", ev.Settings)
	}
	// A full-access response carries no networkAccess field and no network
	// restriction: the row reads on, a mismatch.
	resp["sandbox"] = map[string]any{"type": "dangerFullAccess"}
	raw, _ = json.Marshal(resp)
	if ev, _ := effectiveSettings(spec, raw); !slices.ContainsFunc(ev.Settings, func(s agent.EffectiveSetting) bool {
		return s.Setting == effectiveSettingNetwork && s.Applied == "on" && s.Mismatch
	}) {
		t.Errorf("full-access response not flagged as network on: %+v", ev.Settings)
	}
	// Sessions without a read-only shell keep the four rows they always had.
	plain := spec
	plain.PermissionConfig = nil
	if ev, _ := effectiveSettings(plain, raw); len(ev.Settings) != 4 {
		t.Errorf("plain session settings = %+v; want 4 rows", ev.Settings)
	}
}

// TestCodexReadOnlyShellOpensOnlyForUnrestrictedReading: a read-only shell
// reads everything the host user can read, so a bare Bash deny keeps it only
// when the lists clearly allow unrestricted reading: no Read deny of any form,
// and no allow list, a bare Read allow or "*". Every other case keeps the
// shell off. The allow and deny entries are matched by tool name.
func TestCodexReadOnlyShellOpensOnlyForUnrestrictedReading(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		allow     []string
		deny      []string
		readShell bool
	}{
		{name: "no allow list", readShell: true},
		{name: "allow bare Read", allow: []string{"Edit", "Read"}, readShell: true},
		{name: "allow *", allow: []string{"*"}, readShell: true},
		{name: "allow Grep beside bare Read", allow: []string{"Grep", "Read"}, readShell: true},
		{name: "deny bare Read", allow: []string{"Read"}, deny: []string{"Read"}},
		{name: "deny Read()", allow: []string{"Read"}, deny: []string{"Read()"}},
		{name: "deny Read(*)", allow: []string{"Read"}, deny: []string{"Read(*)"}},
		{name: "deny Read(**)", deny: []string{"Read(**)"}},
		{name: "deny a scoped Read", allow: []string{"Read"}, deny: []string{"Read(~/.ssh/**)"}, readShell: true},
		{name: "deny a scoped Read with a brace set", allow: []string{"Read"}, deny: []string{"Read(~/.{ssh,aws}/**)"}},
		{name: "deny Read with a space before the scope", deny: []string{"Read (x)"}},
		{name: "deny Read with an unclosed scope", deny: []string{"Read(x"}},
		{name: "deny Read*", deny: []string{"Read*"}},
		{name: "deny lowercase read", deny: []string{"read"}},
		{name: "deny uppercase READ", deny: []string{"READ"}},
		{name: "deny padded Read", deny: []string{" Read "}},
		{name: "deny a Read-prefixed tool name", deny: []string{"ReadMcpResource"}, readShell: true},
		{name: "deny Reader", deny: []string{"Reader"}, readShell: true},
		{name: "deny Read followed by a digit", deny: []string{"Read1"}, readShell: true},
		{name: "deny a name shorter than Read", deny: []string{"LS"}, readShell: true},
		{name: "allow only Grep", allow: []string{"Grep"}},
		{name: "allow only Glob", allow: []string{"Glob"}},
		{name: "allow only a scoped Read", allow: []string{"Read(docs/**)"}},
		{name: "allow a Read-prefixed tool name", allow: []string{"ReadMcpResource"}},
		{name: "allow no read tool", allow: []string{"Edit", "WebFetch"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := withAllow(denySpec(agent.SandboxWorkspaceWrite, append([]string{"Bash"}, tc.deny...)...), tc.allow...)
			plan := NewSpawnPlan(spec)
			if plan.DenyErr != nil {
				t.Fatalf("DenyErr = %v", plan.DenyErr)
			}
			config, _ := plan.ThreadStart["config"].(map[string]any)
			_, shellOff := config["features"]
			sandbox := plan.ThreadStart["sandbox"]
			if plan.ThreadStart["permissions"] == codexReadShellProfileID {
				sandbox = "read-only" // the profile extends :read-only
			}
			readShell := wantReadShell(tc.readShell, tc.deny)
			if readShell && (shellOff || sandbox != "read-only") {
				t.Errorf("config %v, sandbox %v; want the shell on under read-only", plan.ThreadStart["config"], sandbox)
			}
			if !readShell && (!shellOff || sandbox != "workspace-write") {
				t.Errorf("config %v, sandbox %v; want the shell off and the requested sandbox", plan.ThreadStart["config"], sandbox)
			}
		})
	}
}

// TestCodexReadOnlyResearchSession_WireStartAndResumeStayReadOnly drives
// Spawn and Resume against the fake app-server and reads the requests as they
// arrived: thread/start and thread/resume carry sandbox read-only and no shell
// switch, and every turn/start carries the read-only policy without network.
func TestCodexReadOnlyResearchSession_WireStartAndResumeStayReadOnly(t *testing.T) {
	t.Parallel()
	p, fs := newSkillProvider(t, nil)
	spec := agent.Spec{Prompt: "go", Cwd: t.TempDir(), Model: "gpt-5.6-sol", SandboxLevel: agent.SandboxFullAccess, Autonomous: true, PermissionConfig: readOnlySessionPermissions()}
	h, err := p.Spawn(t.Context(), spec)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	_ = drainEvents(t, h.Events(), testlimit.Hang)
	r, err := p.Resume(t.Context(), "thread-S", spec)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	_ = drainEvents(t, r.Events(), testlimit.Hang)

	for _, method := range []string{"thread/start", "thread/resume"} {
		sent := recordedParams(fs, method)
		if len(sent) != 1 {
			t.Fatalf("%s sent %d times, want 1", method, len(sent))
		}
		if got := sent[0]["sandbox"]; got != "read-only" {
			t.Errorf("%s sandbox = %v, want read-only: %v", method, got, sent[0])
		}
		if config, ok := sent[0]["config"]; ok {
			t.Errorf("%s config = %v; the shell tool must stay on", method, config)
		}
	}
	turns := recordedParams(fs, "turn/start")
	if len(turns) != 2 {
		t.Fatalf("turn/start count = %d, want 2 (spawn + resume)", len(turns))
	}
	for i, params := range turns {
		if got := params["sandboxPolicy"]; !reflect.DeepEqual(got, map[string]any{"type": "readOnly", "networkAccess": false}) {
			t.Errorf("turn/start #%d sandboxPolicy = %v, want readOnly without network", i+1, got)
		}
	}
}

// TestCodexSessionDenyingReadsAndCommands_GetsNoShell: when the lists deny
// reading as well as commands, the shell tool stays off as before and the
// requested sandbox is untouched.
func TestCodexSessionDenyingReadsAndCommands_GetsNoShell(t *testing.T) {
	t.Parallel()
	noShell := map[string]any{"features": map[string]any{"shell_tool": false}}
	readDenied := readOnlySessionPermissions()
	readDenied.DisallowPatterns = append(readDenied.DisallowPatterns, "Read")
	noReadAllowed := readOnlySessionPermissions()
	noReadAllowed.AllowPatterns = []string{"Bash(*)", "Edit", "Write", "Task"}
	for name, cfg := range map[string]*agent.PermissionConfig{"bare Read denied": readDenied, "no read tool allowed": noReadAllowed} {
		spec := agent.Spec{Cwd: "/w", Prompt: "p", SandboxLevel: agent.SandboxWorkspaceWrite, Autonomous: true, PermissionConfig: cfg}
		plan := NewSpawnPlan(spec)
		for method, params := range map[string]map[string]any{"thread/start": plan.ThreadStart, "thread/resume": plan.ThreadResume} {
			if got := params["config"]; !reflect.DeepEqual(got, noShell) {
				t.Errorf("%s: %s config = %#v, want the shell tool off", name, method, got)
			}
		}
		if got := plan.ThreadStart["sandbox"]; got != "workspace-write" {
			t.Errorf("%s: thread/start sandbox = %v, want the requested workspace-write", name, got)
		}
		if _, ok := plan.ThreadResume["sandbox"]; ok {
			t.Errorf("%s: thread/resume carries a sandbox", name)
		}
		if i := slices.IndexFunc(plan.DenyReport, func(l DenyTranslation) bool { return l.Pattern == "Bash" }); i < 0 || plan.DenyReport[i].Status != DenyApplied || plan.DenyReport[i].Mechanism != "features.shell_tool=false" {
			t.Errorf("%s: report = %+v; want Bash applied by features.shell_tool=false", name, plan.DenyReport)
		}
	}
}

// TestSpawnStagesAndPinsExecPolicyRules: the rule file exists before start and
// a later session asking for different rules is refused.
func TestSpawnStagesAndPinsExecPolicyRules(t *testing.T) {
	p, _ := codexEnvProbe(t)
	spec := denySpec(agent.SandboxWorkspaceWrite, "Bash(git push*)")
	spec.Cwd = t.TempDir()
	h, err := p.Spawn(t.Context(), spec)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(t.Context()) })
	body, err := os.ReadFile(filepath.Join(p.config.home, "rules", codexDenyRulesFile)) //nolint:gosec // G304: test-owned home
	if err != nil || !strings.HasPrefix(string(body), `prefix_rule(pattern=["git", "push"], decision="forbidden"`) {
		t.Fatalf("staged rules = %q, %v", body, err)
	}
	other := denySpec(agent.SandboxWorkspaceWrite, "Bash(gh api*)")
	other.Cwd = spec.Cwd
	if _, err := p.Spawn(t.Context(), other); !errors.Is(err, ErrDenyUntranslatable) {
		t.Fatalf("divergent rules: err = %v, want ErrDenyUntranslatable", err)
	}
}

// credentialReadDenies is a realistic credential-surface baseline of
// path-scoped Read denies, stamped on every session beside the card's own
// lists, and the command and fetch denies that ride with it.
var credentialReadDenies = []string{
	"Read(/srv/**/.env*)", "Read(/home/**/.env*)", "Read(~/.aws/**)", "Read(~/.ssh/**)",
	"Read(~/.config/gh/**)", "Read(~/.netrc)", "Read(~/.npmrc)", "Read(~/.docker/config.json)",
	"Read(~/.kube/**)", "Read(~/.gnupg/**)", "Read(.env*)",
}

// profileEnforced reports whether this host's OS relies on the permission
// profile for denied read paths (ReadDenyProfileEnforced); elsewhere such a
// session keeps the shell off.
var profileEnforced = ReadDenyProfileEnforced(runtime.GOOS)

// wantReadShell is the expected read-only shell for a case that opens it on a
// host that enforces the profile: a case whose denies include a Read path
// deny opens it only there.
func wantReadShell(readShell bool, denies []string) bool {
	return readShell && (profileEnforced || !slices.ContainsFunc(denies, func(d string) bool { return strings.HasPrefix(strings.TrimSpace(d), "Read(") }))
}

// shellOffConfig is the thread config that turns the shell tool off.
var shellOffConfig = map[string]any{"features": map[string]any{"shell_tool": false}}

var credentialCommandDenies = []string{"Bash(env)", "Bash(printenv*)", "Bash(gh secret*)", "WebFetch(domain:example.com)"}

// researchCardLists are the tool lists a read-only research card reaches
// Codex with: an allow list naming Bash(*), the file tools and the fully
// qualified code-intelligence MCP tools, and a deny list whose command, write
// and sub-agent set appears twice (unioned from a role baseline), followed by
// the credential baseline. Bare Bash is denied while Bash(*) is allowed; Read
// is allowed and denied only for credential paths.
func researchCardLists() *agent.PermissionConfig {
	allow := []string{"Bash(*)", "Edit", "Write", "Read", "Grep", "Glob", "Task"}
	for _, name := range codeintelcontract.Names() {
		allow = append(allow, "mcp__"+codeintelcontract.ServerName+"__"+name)
	}
	denySet := []string{"Bash", "Write", "Edit", "MultiEdit", "NotebookEdit", "Task", "Agent"}
	deny := append(slices.Clone(denySet), denySet...)
	deny = append(append(deny, credentialReadDenies...), credentialCommandDenies...)
	return &agent.PermissionConfig{AllowPatterns: allow, DisallowPatterns: deny}
}

// wantCredentialProfile is the permission profile the research card's lists
// produce for a session whose working directory is cwd.
func wantCredentialProfile(cwd string) map[string]any {
	filesystem := map[string]any{}
	for _, path := range []string{
		"/srv/**/.env*", "/srv/**/.env*/**", "/home/**/.env*", "/home/**/.env*/**",
		cwd + "/**/.env*", cwd + "/**/.env*/**",
		"~/.aws", "~/.ssh", "~/.config/gh", "~/.netrc", "~/.npmrc", "~/.docker/config.json", "~/.kube", "~/.gnupg",
	} {
		filesystem[path] = "none"
	}
	return map[string]any{codexReadShellProfileID: map[string]any{
		"extends": ":read-only", "network": map[string]any{"enabled": false}, "filesystem": filesystem,
	}}
}

// TestCodexResearchCardExactLists_WireKeepsAReadOnlyShell drives Spawn and
// Resume with the research card's lists plus the credential baseline, at
// every sandbox level the work may ask for, and reads the requests the
// app-server received: no request turns the shell tool off; thread/start and
// thread/resume define the read-only profile (extends :read-only, network
// off, every credential path unreadable) and select it, and so does every
// turn/start; no request carries sandbox or sandboxPolicy, which would
// replace the profile.
func TestCodexResearchCardExactLists_WireKeepsAReadOnlyShell(t *testing.T) {
	t.Parallel()
	for _, level := range []agent.SandboxLevel{agent.SandboxWorkspaceWrite, agent.SandboxFullAccess, agent.SandboxReadOnly, ""} {
		t.Run(string(level), func(t *testing.T) {
			t.Parallel()
			p, fs := newSkillProvider(t, nil)
			cwd := t.TempDir()
			spec := agent.Spec{Prompt: "go", Cwd: cwd, Model: "gpt-5-codex", SandboxLevel: level, Autonomous: true, PermissionConfig: researchCardLists()}
			h, err := p.Spawn(t.Context(), spec)
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			_ = drainEvents(t, h.Events(), testlimit.Hang)
			r, err := p.Resume(t.Context(), "thread-S", spec)
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			_ = drainEvents(t, r.Events(), testlimit.Hang)

			if !profileEnforced {
				// Fail closed: the shell stays off and nothing selects a profile.
				for _, method := range []string{"thread/start", "thread/resume", "turn/start"} {
					for i, params := range recordedParams(fs, method) {
						if got, ok := params["permissions"]; ok {
							t.Errorf("%s #%d permissions = %v; want none on %s", method, i+1, got, runtime.GOOS)
						}
						if method != "turn/start" && !reflect.DeepEqual(params["config"], shellOffConfig) {
							t.Errorf("%s #%d config = %#v; want the shell tool off on %s", method, i+1, params["config"], runtime.GOOS)
						}
					}
				}
				return
			}
			want := map[string]any{
				"default_permissions": codexReadShellProfileID,
				"permissions":         wantCredentialProfile(cwd),
			}
			for _, method := range []string{"thread/start", "thread/resume"} {
				sent := recordedParams(fs, method)
				if len(sent) != 1 {
					t.Fatalf("%s sent %d times, want 1", method, len(sent))
				}
				if got := sent[0]["config"]; !reflect.DeepEqual(got, want) {
					t.Errorf("%s config = %#v\nwant %#v (the shell tool stays on under the profile)", method, got, want)
				}
				if got := sent[0]["permissions"]; got != codexReadShellProfileID {
					t.Errorf("%s permissions = %v, want %s", method, got, codexReadShellProfileID)
				}
				if got, ok := sent[0]["sandbox"]; ok {
					t.Errorf("%s sandbox = %v; Codex refuses it beside permissions", method, got)
				}
			}
			turns := recordedParams(fs, "turn/start")
			if len(turns) != 2 {
				t.Fatalf("turn/start count = %d, want 2", len(turns))
			}
			for i, params := range turns {
				if got := params["permissions"]; got != codexReadShellProfileID {
					t.Errorf("turn/start #%d permissions = %v, want %s", i+1, got, codexReadShellProfileID)
				}
				if got, ok := params["sandboxPolicy"]; ok {
					t.Errorf("turn/start #%d sandboxPolicy = %v; it would replace the profile", i+1, got)
				}
			}
		})
	}
}

// TestCodexResearchCard_ReportStatesTheProfile: the Bash line names the
// profile and every credential Read deny is reported applied by it.
func TestCodexResearchCard_ReportStatesTheProfile(t *testing.T) {
	t.Parallel()
	plan := NewSpawnPlan(agent.Spec{Cwd: "/w", Prompt: "p", SandboxLevel: agent.SandboxWorkspaceWrite, Autonomous: true, PermissionConfig: researchCardLists()})
	if plan.DenyErr != nil {
		t.Fatal(plan.DenyErr)
	}
	if !profileEnforced {
		i := slices.IndexFunc(plan.DenyReport, func(l DenyTranslation) bool { return l.Pattern == "Bash" })
		if i < 0 || plan.DenyReport[i].Mechanism != "features.shell_tool=false" || !strings.Contains(plan.DenyReport[i].Note, "not yet verified") {
			t.Errorf("deny report = %+v; want the shell off with the reason", plan.DenyReport)
		}
		return
	}
	for _, line := range plan.DenyReport {
		switch {
		case line.Pattern == "Bash":
			if line.Status != DenyApproximated || !strings.Contains(line.Mechanism, "permissions="+codexReadShellProfileID) || !strings.Contains(line.Mechanism, "network off") {
				t.Errorf("Bash line = %+v", line)
			}
		case slices.Contains(credentialReadDenies, line.Pattern):
			if line.Status != DenyApplied || line.Mechanism != "permissions."+codexReadShellProfileID+".filesystem none" {
				t.Errorf("%s line = %+v", line.Pattern, line)
			}
		}
	}
	report := translateInstructions(agent.Spec{Cwd: "/w", Prompt: "p", SandboxLevel: agent.SandboxWorkspaceWrite, PermissionConfig: researchCardLists()})
	i := slices.IndexFunc(report.Lines, func(l agent.TranslationLine) bool { return l.Instruction == agent.InstructionSandbox })
	if i < 0 || report.Lines[i].Outcome != agent.TranslationApproximated || !strings.Contains(report.Lines[i].Native, "network off") {
		t.Errorf("sandbox translation line = %+v", report.Lines)
	}
}

// TestCodexSessionsOutsideTheReadShellKeepTheirParams: the permission profile
// is only for the forced read-only shell. Every other session sends exactly
// what it sent before: path denies stay reported unsupported, no request
// carries permissions, and sandbox and sandboxPolicy are unchanged.
func TestCodexSessionsOutsideTheReadShellKeepTheirParams(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		allow, deny   []string
		wantConfig    map[string]any
		sandbox       any
		sandboxPolicy any
	}{
		{
			name: "path denies without a Bash deny", deny: credentialReadDenies,
			sandbox: "workspace-write", sandboxPolicy: map[string]any{"type": "workspaceWrite", "writableRoots": []string{"/w"}, "networkAccess": true},
		},
		{
			name: "path denies beside a write deny", deny: append([]string{"Edit", "Write"}, credentialReadDenies...),
			sandbox: "workspace-write", sandboxPolicy: map[string]any{"type": "workspaceWrite", "writableRoots": []string{"/w"}, "networkAccess": true},
		},
		{
			name: "bare Bash deny with no read allowed", allow: []string{"Grep"}, deny: append([]string{"Bash"}, credentialReadDenies...),
			wantConfig: map[string]any{"features": map[string]any{"shell_tool": false}},
			sandbox:    "workspace-write", sandboxPolicy: map[string]any{"type": "workspaceWrite", "writableRoots": []string{"/w"}, "networkAccess": true},
		},
		{
			name: "bare Bash deny, no path deny", allow: []string{"Read"}, deny: []string{"Bash"},
			sandbox: "read-only", sandboxPolicy: map[string]any{"type": "readOnly", "networkAccess": false},
		},
		{
			name: "no denies", allow: []string{"Read"},
			sandbox: "workspace-write", sandboxPolicy: map[string]any{"type": "workspaceWrite", "writableRoots": []string{"/w"}, "networkAccess": true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := withAllow(denySpec(agent.SandboxWorkspaceWrite, tc.deny...), tc.allow...)
			plan := NewSpawnPlan(spec)
			if plan.DenyErr != nil {
				t.Fatal(plan.DenyErr)
			}
			for method, params := range map[string]map[string]any{"thread/start": plan.ThreadStart, "thread/resume": plan.ThreadResume, "turn/start": plan.TurnStart} {
				if got, ok := params["permissions"]; ok {
					t.Errorf("%s permissions = %v; want none", method, got)
				}
			}
			for method, params := range map[string]map[string]any{"thread/start": plan.ThreadStart, "thread/resume": plan.ThreadResume} {
				got, _ := params["config"].(map[string]any)
				if len(got) != 0 || len(tc.wantConfig) != 0 {
					if !reflect.DeepEqual(got, tc.wantConfig) {
						t.Errorf("%s config = %#v, want %#v", method, got, tc.wantConfig)
					}
				}
			}
			if got := plan.ThreadStart["sandbox"]; got != tc.sandbox {
				t.Errorf("thread/start sandbox = %v, want %v", got, tc.sandbox)
			}
			if got := plan.TurnStart["sandboxPolicy"]; !reflect.DeepEqual(got, tc.sandboxPolicy) {
				t.Errorf("turn/start sandboxPolicy = %#v, want %#v", got, tc.sandboxPolicy)
			}
			for _, line := range plan.DenyReport {
				if slices.Contains(credentialReadDenies, line.Pattern) && line.Status != DenyUnsupported {
					t.Errorf("%s line = %+v; want unsupported outside the read-only shell", line.Pattern, line)
				}
			}
		})
	}
}

// TestReadDenyPaths pins how a Read deny renders into the profile, and which
// do not render (the shell then stays off).
func TestReadDenyPaths(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		deny, cwd string
		want      []string
	}{
		{deny: "Read(~/.ssh/**)", cwd: "/w", want: []string{"~/.ssh"}},
		{deny: " Read( ~/.aws/../.aws/** ) ", cwd: "/w", want: []string{"~/.aws"}},
		{deny: "Read(~/.netrc)", cwd: "/w", want: []string{"~/.netrc"}},
		{deny: "Read(//etc/shadow)", cwd: "/w", want: []string{"/etc/shadow"}},
		{deny: "Read(/srv/**/.env*)", cwd: "/w", want: []string{"/srv/**/.env*", "/srv/**/.env*/**"}},
		{deny: "Read(/srv/./x/../key?)", cwd: "", want: []string{"/srv/key?", "/srv/key?/**"}},
		// A relative deny without "/" applies at any depth under cwd (B1),
		// and a glob deny covers what is beneath a matching directory (B2).
		{deny: "Read(.env)", cwd: "/w", want: []string{"/w/**/.env", "/w/**/.env/**"}},
		{deny: "Read(.env*)", cwd: "/w", want: []string{"/w/**/.env*", "/w/**/.env*/**"}},
		{deny: "Read(*.pem)", cwd: "/w", want: []string{"/w/**/*.pem", "/w/**/*.pem/**"}},
		{deny: "Read(secrets/*.pem)", cwd: "/w", want: []string{"/w/secrets/*.pem", "/w/secrets/*.pem/**"}},
		{deny: "Read(docs/private)", cwd: "/w", want: []string{"/w/docs/private"}},
		{deny: "Read(secrets/*.pem)", cwd: ""},
		{deny: "Read(secrets/*.pem)", cwd: "rel"},
		{deny: "Read", cwd: "/w"},
		{deny: "Read()", cwd: "/w"},
		{deny: "Read(*)", cwd: "/w"},
		{deny: "Read(**)", cwd: "/w"},
		{deny: "Read(/)", cwd: "/w"},
		{deny: "Read(/**)", cwd: "/w"},
		{deny: "Read(~/)", cwd: "/w"},
		{deny: "Read(~/**)", cwd: "/w"},
		{deny: "Read(~/../etc)", cwd: "/w"},
		{deny: "Read (x)", cwd: "/w"},
		{deny: "Read(x", cwd: "/w"},
		{deny: "Read*", cwd: "/w"},
		{deny: "read(~/.ssh/**)", cwd: "/w"},
		{deny: "Read(~/.{ssh,aws}/**)", cwd: "/w"},
		{deny: "Read(/s/[ab].key)", cwd: "/w"},
		{deny: "Read(][)", cwd: "/w"},
		{deny: "Read(.)", cwd: "/w"},
		{deny: "Read(..)", cwd: "/w"},
		{deny: "Read(**/)", cwd: "/w"},
		{deny: "Read(/*)", cwd: "/w"},
		{deny: "Read(/*/**)", cwd: "/w"},
		{deny: "Read(~/*)", cwd: "/w"},
		{deny: "Read(./*)", cwd: "/w"},
		// Invalid UTF-8 would become U+FFFD when encoded and deny another
		// path; only the repository's rules refuse it.
		{deny: "Read(/s/a\xffb)", cwd: "/w"},
		{deny: "Read(a\xffb)", cwd: "/w"},
		{deny: "Read(/s/\\*)", cwd: "/w"},
		{deny: "Read(/s/(x))", cwd: "/w"},
		{deny: "Read(/s/a**b)", cwd: "/w"},
		{deny: "Read(~other/.ssh)", cwd: "/w"},
		{deny: "Read(:root)", cwd: "/w"},
	} {
		got, err := readDenyPaths(tc.deny, tc.cwd)
		if tc.want == nil {
			if err == nil {
				t.Errorf("readDenyPaths(%q, %q) = %v; want an error", tc.deny, tc.cwd, got)
			}
			continue
		}
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("readDenyPaths(%q, %q) = %v, %v; want %v", tc.deny, tc.cwd, got, err, tc.want)
		}
	}
}

// TestCodexReadDenyWithInvalidUTF8_KeepsTheShellOff: the shell stays off and
// the Bash line names the deny and the repository's rules.
func TestCodexReadDenyWithInvalidUTF8_KeepsTheShellOff(t *testing.T) {
	t.Parallel()
	deny := "Read(/s/a\xffb)"
	plan, err := translateDeniesOn(agent.Spec{Cwd: "/w", PermissionConfig: &agent.PermissionConfig{AllowPatterns: []string{"Read"}, DisallowPatterns: []string{"Bash", deny}}}, "darwin")
	if err != nil {
		t.Fatal(err)
	}
	if plan.readOnlyShell || !plan.disableShell || plan.usesProfile() {
		t.Fatalf("readOnlyShell %v, disableShell %v, profile %v; want the shell off", plan.readOnlyShell, plan.disableShell, plan.usesProfile())
	}
	i := slices.IndexFunc(plan.report, func(l DenyTranslation) bool { return l.Pattern == "Bash" })
	if i < 0 || !strings.Contains(plan.report[i].Note, "repository's path rules") || !strings.Contains(plan.report[i].Note, strconv.Quote(deny)) {
		t.Errorf("Bash line = %+v; want the deny and the reason named", plan.report)
	}
}

// codexKeyMatches models how Codex applies one filesystem key, as checked
// with `codex sandbox -P` (codex-cli 0.172.0, macOS): "~/" expands to home; a
// "**/" segment spans zero or more directories; "*" and "?" stay within one
// segment; a key ending "/**" covers everything beneath it; a literal key
// covers the path and its subtree; any other glob key covers only the paths
// it names.
func codexKeyMatches(key, path, home string) bool {
	if rest, ok := strings.CutPrefix(key, "~/"); ok {
		key = home + "/" + rest
	}
	if !strings.ContainsAny(key, "*?") {
		return path == key || strings.HasPrefix(path, key+"/")
	}
	var b strings.Builder
	b.WriteString(`^`)
	for i := 0; i < len(key); {
		switch rest := key[i:]; {
		case strings.HasPrefix(rest, "/**/"):
			b.WriteString(`/(?:.*/)?`)
			i += 4
		case rest == "/**":
			b.WriteString(`/.*`)
			i += 3
		case rest[0] == '*':
			b.WriteString(`[^/]*`)
			i++
		case rest[0] == '?':
			b.WriteString(`[^/]`)
			i++
		default:
			b.WriteString(regexp.QuoteMeta(rest[:1]))
			i++
		}
	}
	b.WriteString(`$`)
	return regexp.MustCompile(b.String()).MatchString(path)
}

// TestReadDenyPathsMatchTheRepositoryPathRules runs the same pattern and path
// pairs through the repository's path rules (internal/toolpolicy, deny side)
// and through the rendered Codex keys under the checked Codex key semantics
// (codexKeyMatches). Every pattern that renders must deny exactly the paths
// the repository's rules deny; a pattern that does not render keeps the shell
// off, which is checked elsewhere.
func TestReadDenyPathsMatchTheRepositoryPathRules(t *testing.T) {
	t.Parallel()
	const cwd, home = "/w", "/home/u"
	paths := []string{
		"/w/.env", "/w/sub/.env", "/w/sub/deep/.env", "/w/.env.local", "/w/a/.env.prod", "/w/.env.d/inner", "/w/.envy",
		"/w/x.env", "/w/key.pem", "/w/a/b/key.pem", "/w/key.pem.d/x", "/w/key.pemx",
		"/w/secrets/a.pem", "/w/secrets/sub/a.pem", "/w/other/secrets/a.pem", "/w/secrets/a.pem/inner",
		"/w/docs/private", "/w/docs/private/x", "/w/docs/privatex",
		"/home/u/.ssh", "/home/u/.ssh/id", "/home/u/.ssh/sub/id", "/home/u/.sshx", "/home/u/.netrc", "/home/u/.netrc/x",
		"/home/u/.aws/credentials", "/home/u/.config/gh/hosts.yml", "/home/u/.config/ghx",
		"/srv/.env", "/srv/app/.env.prod", "/srv/app/.env.d/inner", "/srv/app/readme", "/srv/key1", "/srv/key12", "/srv/key1/x",
		"/etc/shadow", "/etc/shadowx", "/etc/shadow/x", "/w/readme", "/w/sub/readme",
	}
	for _, deny := range []string{
		"Read(.env)", "Read(.env*)", "Read(*.pem)", "Read(secrets/*.pem)", "Read(docs/private)",
		"Read(~/.ssh/**)", "Read(~/.ssh)", "Read(~/.netrc)", "Read(~/.aws/**)", "Read(~/.config/gh/**)",
		"Read(/srv/**/.env*)", "Read(/srv/key?)", "Read(//etc/shadow)", "Read(/etc/shadow)",
	} {
		keys, err := readDenyPaths(deny, cwd)
		if err != nil {
			t.Fatalf("readDenyPaths(%q) = %v", deny, err)
		}
		rules, errs := toolpolicy.CompilePaths([]string{deny}, isReadTool, toolpolicy.Deny, cwd, home)
		if len(errs) > 0 {
			t.Fatalf("toolpolicy %q: %v", deny, errs)
		}
		for _, path := range paths {
			want := rules.Match(path, cwd)
			got := slices.ContainsFunc(keys, func(key string) bool { return codexKeyMatches(key, path, home) })
			if got != want {
				t.Errorf("%s on %s: rendered keys %v deny = %v, repository rules deny = %v", deny, path, keys, got, want)
			}
		}
	}
}

// TestReadDenyProfileGate: on a host OS where the profile's enforcement is
// unverified, a session whose lists deny reading some paths keeps the shell
// off and says why; on macOS it gets the profile. Lists without Read path
// denies get the read-only shell on either.
func TestReadDenyProfileGate(t *testing.T) {
	t.Parallel()
	if ReadDenyProfileEnforced("linux") || ReadDenyProfileEnforced("windows") || !ReadDenyProfileEnforced("darwin") {
		t.Fatal("only darwin is verified")
	}
	withPaths := agent.Spec{Cwd: "/w", PermissionConfig: &agent.PermissionConfig{AllowPatterns: []string{"Read"}, DisallowPatterns: []string{"Bash", "Read(~/.ssh/**)"}}}
	withoutPaths := agent.Spec{Cwd: "/w", PermissionConfig: &agent.PermissionConfig{AllowPatterns: []string{"Read"}, DisallowPatterns: []string{"Bash"}}}
	for _, tc := range []struct {
		goos                  string
		spec                  agent.Spec
		readShell, profile    bool
		noteContains, mechans string
	}{
		{goos: "linux", spec: withPaths, noteContains: "not yet verified", mechans: "features.shell_tool=false"},
		{goos: "windows", spec: withPaths, noteContains: "not yet verified", mechans: "features.shell_tool=false"},
		{goos: "darwin", spec: withPaths, readShell: true, profile: true, mechans: "read-only permission profile"},
		{goos: "linux", spec: withoutPaths, readShell: true, mechans: "read-only sandbox"},
	} {
		plan, err := translateDeniesOn(tc.spec, tc.goos)
		if err != nil {
			t.Fatal(err)
		}
		if plan.readOnlyShell != tc.readShell || plan.disableShell == tc.readShell || plan.usesProfile() != tc.profile {
			t.Errorf("%s: readOnlyShell %v, disableShell %v, profile %v", tc.goos, plan.readOnlyShell, plan.disableShell, plan.usesProfile())
		}
		i := slices.IndexFunc(plan.report, func(l DenyTranslation) bool { return l.Pattern == "Bash" })
		if i < 0 || !strings.HasPrefix(plan.report[i].Mechanism, tc.mechans) || !strings.Contains(plan.report[i].Note, tc.noteContains) {
			t.Errorf("%s: Bash line = %+v", tc.goos, plan.report)
		}
	}
}

// TestCodexUnrenderableReadDeny_KeepsTheShellOffAndSaysWhy: a Read deny the
// profile cannot express fails closed and the Bash line names it.
func TestCodexUnrenderableReadDeny_KeepsTheShellOffAndSaysWhy(t *testing.T) {
	t.Parallel()
	cfg := researchCardLists()
	cfg.DisallowPatterns = append(cfg.DisallowPatterns, "Read(~/.{ssh,aws}/**)")
	plan := NewSpawnPlan(agent.Spec{Cwd: "/w", Prompt: "p", SandboxLevel: agent.SandboxWorkspaceWrite, Autonomous: true, PermissionConfig: cfg})
	if plan.DenyErr != nil {
		t.Fatal(plan.DenyErr)
	}
	if got := plan.ThreadStart["config"]; !reflect.DeepEqual(got, map[string]any{"features": map[string]any{"shell_tool": false}}) {
		t.Errorf("config = %#v; want only the shell tool off", got)
	}
	if _, ok := plan.TurnStart["permissions"]; ok {
		t.Error("turn/start selects a profile for a shell that is off")
	}
	i := slices.IndexFunc(plan.DenyReport, func(l DenyTranslation) bool { return l.Pattern == "Bash" })
	if i < 0 || plan.DenyReport[i].Mechanism != "features.shell_tool=false" || !strings.Contains(plan.DenyReport[i].Note, "~/.{ssh,aws}/**") {
		t.Errorf("Bash line = %+v; want the shell off with the unrenderable deny named", plan.DenyReport)
	}
}

// TestCodexBareBashDeny_ShellDependsOnHowTheListsAdmitReading pins what a
// bare Bash deny yields beside each shape of read and command allow. A Codex
// shell can only read without limit, so it opens (read-only, no network) only
// when reading is unrestricted; it never becomes writable.
func TestCodexBareBashDeny_ShellDependsOnHowTheListsAdmitReading(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		allow     []string
		deny      []string
		readShell bool
	}{
		// A bare Bash deny wins over any Bash allow, scoped or not, so a
		// scoped command allow adds nothing; unrestricted Read decides.
		{name: "scoped Bash allow beside Read", allow: []string{"Bash(git:*)", "Read"}, readShell: true},
		{name: "scoped Bash allow without Read", allow: []string{"Bash(git:*)", "Grep"}},
		{name: "Bash(*) allow beside Read", allow: []string{"Bash(*)", "Read"}, readShell: true},
		// A scoped read allow cannot be enforced inside a shell.
		{name: "scoped Read allow", allow: []string{"Read(docs/**)", "Grep", "Glob"}},
		{name: "scoped Read allow beside a scoped Bash allow", allow: []string{"Read(docs/**)", "Bash(git:*)"}},
		// A deny of every read keeps the shell off, even beside a bare Read
		// allow; a path-scoped Read deny the profile can enforce does not.
		{name: "Read deny", allow: []string{"Read", "Bash(*)"}, deny: []string{"Read"}},
		{name: "Read(**) deny", allow: []string{"Read", "Bash(*)"}, deny: []string{"Read(**)"}},
		{name: "scoped Read deny", allow: []string{"Read"}, deny: []string{"Read(~/.ssh/**)"}, readShell: true},
		{name: "scoped Read deny Codex cannot express", allow: []string{"Read"}, deny: []string{"Read(~/.{ssh,aws}/**)"}},
		{name: "scoped Read deny beside a scoped Read allow", allow: []string{"Read(docs/**)"}, deny: []string{"Read(~/.ssh/**)"}},
		// No Bash allow at all: unrestricted reading still decides.
		{name: "no Bash allow, Read allowed", allow: []string{"Read", "Grep", "Glob"}, readShell: true},
		{name: "no Bash allow, no Read allowed", allow: []string{"Grep", "Glob"}},
		{name: "no allow list", readShell: true},
		// A command pattern that is not a plain prefix turns the shell off.
		{name: "non-prefix command deny", allow: []string{"Read"}, deny: []string{"Bash(curl * | sh)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := withAllow(denySpec(agent.SandboxFullAccess, append([]string{"Bash"}, tc.deny...)...), tc.allow...)
			plan := NewSpawnPlan(spec)
			if plan.DenyErr != nil {
				t.Fatalf("DenyErr = %v", plan.DenyErr)
			}
			config, _ := plan.ThreadStart["config"].(map[string]any)
			_, shellOff := config["features"]
			policy := plan.TurnStart["sandboxPolicy"]
			if wantReadShell(tc.readShell, tc.deny) {
				legacy := plan.ThreadStart["sandbox"] == "read-only" && reflect.DeepEqual(policy, map[string]any{"type": "readOnly", "networkAccess": false})
				profiles, _ := config["permissions"].(map[string]any)
				profile, _ := profiles[codexReadShellProfileID].(map[string]any)
				viaProfile := plan.ThreadStart["permissions"] == codexReadShellProfileID && plan.TurnStart["permissions"] == codexReadShellProfileID &&
					config["default_permissions"] == codexReadShellProfileID &&
					profile["extends"] == ":read-only" && reflect.DeepEqual(profile["network"], map[string]any{"enabled": false})
				if shellOff || (!legacy && !viaProfile) {
					t.Errorf("thread/start %v, turn/start %v; want the shell on under read-only without network", plan.ThreadStart, plan.TurnStart)
				}
				return
			}
			if !shellOff {
				t.Errorf("config %v; want the shell tool off", plan.ThreadStart["config"])
			}
		})
	}
}

// TestCodexResearchCard_ConfigPermissionsSetsDefaultPermissions pins the
// Codex config invariant across every host OS (via newSpawnPlanOn("darwin")):
// whenever thread/start or thread/resume defines config.permissions, it MUST
// also set config.default_permissions to the same profile id, and turn/start
// must select that profile with permissions and no conflicting sandboxPolicy.
// Without default_permissions, ChatGPT OAuth turns fail workspace-requirements
// reload with "failed to load workspace requirements: invalid input parameter".
func TestCodexResearchCard_ConfigPermissionsSetsDefaultPermissions(t *testing.T) {
	t.Parallel()
	// Representative research-card deny surface (credential read baseline +
	// code-authoring denies).
	researchDeny := []string{
		"Read(/srv/**/.env*)", "Read(/home/**/.env*)", "Read(/root/**/.env*)",
		"Read(/srv/**/.aws/**)", "Read(/home/**/.aws/**)", "Read(/root/**/.aws/**)",
		"Read(/srv/**/.azure/**)", "Read(/home/**/.azure/**)",
		"Read(/srv/**/.gcp/**)", "Read(/home/**/.gcp/**)",
		"Read(/srv/**/.config/gcloud/**)", "Read(/home/**/.config/gcloud/**)",
		"Read(/srv/**/.config/gh/**)", "Read(/home/**/.config/gh/**)",
		"Read(/srv/**/.ssh/**)", "Read(/home/**/.ssh/**)", "Read(/root/**/.ssh/**)",
		"Read(/srv/**/.netrc)", "Read(/home/**/.netrc)",
		"Read(/etc/passwd)", "Read(/etc/shadow)",
		"Bash(gh secret*)", "Bash(gh auth token*)", "Bash(gh auth status*)",
		"Bash(env)", "Bash(printenv*)", "Bash(set)",
		"WebFetch(domain:169.254.169.254)", "WebFetch(domain:metadata.google.internal)", "WebFetch(domain:100.100.100.200)",
		"Bash", "Write", "Edit", "MultiEdit", "NotebookEdit", "Task", "Agent",
	}
	spec := agent.Spec{
		Cwd:          "/tmp/wt",
		Model:        "gpt-6.2-sol",
		Effort:       agent.EffortHigh,
		Prompt:       "research the question",
		SandboxLevel: agent.SandboxWorkspaceWrite,
		Autonomous:   true,
		PermissionConfig: &agent.PermissionConfig{
			DisallowPatterns: researchDeny,
		},
	}
	plan := newSpawnPlanOn(spec, "darwin")
	if plan.DenyErr != nil {
		t.Fatalf("DenyErr = %v", plan.DenyErr)
	}
	for method, params := range map[string]map[string]any{
		"thread/start":  plan.ThreadStart,
		"thread/resume": plan.ThreadResume,
	} {
		cfg, ok := params["config"].(map[string]any)
		if !ok {
			t.Fatalf("%s config missing: %#v", method, params)
		}
		if got := cfg["default_permissions"]; got != codexReadShellProfileID {
			t.Errorf("%s config.default_permissions = %v, want %q (Codex rejects [permissions] without default_permissions on OAuth turn reload)", method, got, codexReadShellProfileID)
		}
		profiles, ok := cfg["permissions"].(map[string]any)
		if !ok || profiles[codexReadShellProfileID] == nil {
			t.Errorf("%s config.permissions missing %q: %#v", method, codexReadShellProfileID, cfg["permissions"])
		}
		if got := params["permissions"]; got != codexReadShellProfileID {
			t.Errorf("%s permissions = %v, want %q", method, got, codexReadShellProfileID)
		}
		if _, hasSandbox := params["sandbox"]; hasSandbox {
			t.Errorf("%s sent sandbox alongside permissions: %#v", method, params)
		}
	}
	if got := plan.TurnStart["permissions"]; got != codexReadShellProfileID {
		t.Errorf("turn/start permissions = %v, want %q", got, codexReadShellProfileID)
	}
	if _, hasPolicy := plan.TurnStart["sandboxPolicy"]; hasPolicy {
		t.Errorf("turn/start sent sandboxPolicy alongside permissions: %#v", plan.TurnStart)
	}
	if got := plan.TurnStart["effort"]; got != string(agent.EffortHigh) {
		t.Errorf("turn/start effort = %v, want %q", got, agent.EffortHigh)
	}
}
