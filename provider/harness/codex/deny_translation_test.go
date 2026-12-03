package codex

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/codeintelcontract"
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
		{name: "deny a scoped Read", allow: []string{"Read"}, deny: []string{"Read(~/.ssh/**)"}},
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
			_, shellOff := plan.ThreadStart["config"]
			sandbox := plan.ThreadStart["sandbox"]
			if tc.readShell && (shellOff || sandbox != "read-only") {
				t.Errorf("config %v, sandbox %v; want the shell on under read-only", plan.ThreadStart["config"], sandbox)
			}
			if !tc.readShell && (!shellOff || sandbox != "workspace-write") {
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
	_ = drainEvents(t, h.Events(), 5*time.Second)
	r, err := p.Resume(t.Context(), "thread-S", spec)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	_ = drainEvents(t, r.Events(), 5*time.Second)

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
