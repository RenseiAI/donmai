package antigravity

// Tool policy answers, the sandbox switch and context delivery, against the
// stub agent. The invariants these touch are in compliance_policy_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/agent/conformance"
	"github.com/RenseiAI/donmai/provider/acp"
)

// agentCapabilities is the stub's initialize capability block under its
// flags.
func (a *stubAgent) agentCapabilities() map[string]any {
	caps := map[string]any{"loadSession": false, "promptCapabilities": map[string]any{}}
	if a.flags["append"] {
		caps["sessionCapabilities"] = map[string]any{"systemPrompt": map[string]any{}}
	}
	if a.flags["mcphttp"] {
		caps["mcpCapabilities"] = map[string]any{"http": true}
	}
	return caps
}

// askPermission sends one permission request built from body and returns
// the chosen option id, or the outcome when none was chosen.
func (a *stubAgent) askPermission(sid, body string) string {
	var req map[string]any
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		return "bad script"
	}
	req["sessionId"] = sid
	if _, ok := req["options"]; !ok {
		req["options"] = []any{
			map[string]any{"optionId": "allow-once", "name": "Allow", "kind": "allow_once"},
			map[string]any{"optionId": "allow-always", "name": "Always", "kind": "allow_always"},
			map[string]any{"optionId": "reject-once", "name": "Reject", "kind": "reject_once"},
		}
	}
	raw := a.ask("session/request_permission", req)
	var ans struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	_ = json.Unmarshal(raw, &ans)
	if ans.Outcome.OptionID != "" {
		return ans.Outcome.OptionID
	}
	return ans.Outcome.Outcome
}

// askPrompt is the stub prompt that sends one permission request.
func askPrompt(t *testing.T, toolCall map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"toolCall": toolCall})
	if err != nil {
		t.Fatal(err)
	}
	return "ask " + string(b)
}

func execCall(cmd string) map[string]any {
	return map[string]any{"toolCallId": "t1", "title": "Run", "kind": "execute", "rawInput": map[string]any{"command": cmd}}
}

// defaultDenySpec is a Headless session as the runner composes it: the
// default disallowed tools plus a stamped deny baseline entry.
func defaultDenySpec(f *fixture, prompt string) agent.Spec {
	s := f.spec("", prompt)
	s.ExecutionSecurity = bypassSecurity()
	s.DisallowedTools = []string{"AskUserQuestion", "mcp__claude_ai_Linear__*", "Bash(git push --force:*)", "Read(.env)"}
	return s
}

func sessionMessage(t *testing.T, f *fixture, spec agent.Spec) string {
	t.Helper()
	evs := drain(t, f.spawn(spec))
	if err := conformance.CheckEventContract(evs); err != nil {
		t.Fatalf("event contract: %v", err)
	}
	return terminalOf(t, evs).Message
}

// TestPolicy_DefaultDisallowedToolsLaunchAndHold: a session carrying the
// default disallowed tools and a deny baseline launches, the program runs
// without its bypass flag, and every request is answered from the entries.
// Cases matched on the request's name are unproven against the real
// program: name is not a field the protocol defines, and how the program
// names shell calls and MCP tools is not known yet.
func TestPolicy_DefaultDisallowedToolsLaunchAndHold(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		call map[string]any
		want string
	}{
		{"ordinary command", execCall("go test ./..."), "allow-once"},
		{"denied command", execCall("git push --force origin main"), "reject-once"},
		{"denied command chained", execCall("go vet && git push --force"), "reject-once"},
		{"denied command wrapped", execCall("env FOO=1 bash -c 'git push --force'"), "reject-once"},
		{"default disallowed tool by name (name: unproven against the real program)", map[string]any{"toolCallId": "t1", "title": "Ask", "kind": "other", "name": "AskUserQuestion"}, "reject-once"},
		{"default disallowed MCP tool (name: unproven against the real program)", map[string]any{"toolCallId": "t1", "title": "Issue", "kind": "other", "name": "mcp__claude_ai_Linear__save_issue"}, "reject-once"},
		{"other MCP tool (name: unproven against the real program)", map[string]any{"toolCallId": "t1", "title": "Search", "kind": "other", "name": "mcp__code__search"}, "allow-once"},
		{"denied path", map[string]any{"toolCallId": "t1", "title": "Read", "kind": "read", "locations": []any{map[string]any{"path": ".env"}}}, "reject-once"},
		{"read without a path under a path deny", map[string]any{"toolCallId": "t1", "title": "Read", "kind": "read"}, "reject-once"},
		{"other path", map[string]any{"toolCallId": "t1", "title": "Read", "kind": "read", "locations": []any{map[string]any{"path": "main.go"}}}, "allow-once"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			if got := sessionMessage(t, f, defaultDenySpec(f, askPrompt(t, tc.call))); got != "permission: "+tc.want {
				t.Fatalf("answer = %q, want %q", got, tc.want)
			}
			if argv := f.readReport().Argv; slices.Contains(argv, flagDangerouslySkipPermits) {
				t.Fatalf("argv %v carries the bypass flag with deny entries", argv)
			}
		})
	}
}

// TestPolicy_DecideTable: the policy's answers, request by request.
func TestPolicy_DecideTable(t *testing.T) {
	t.Parallel()
	kind := func(k string) *string { return &k }
	opts := []acp.PermissionOption{{OptionID: "a", Kind: acp.PermissionAllowOnce}, {OptionID: "r", Kind: acp.PermissionRejectOnce}}
	req := func(call acp.ToolCallUpdate) acp.RequestPermissionRequest {
		if call.ToolCallID == "" {
			call.ToolCallID = "t1"
		}
		return acp.RequestPermissionRequest{ToolCall: call, Options: opts}
	}
	input := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	cwd := t.TempDir()
	for _, tc := range []struct {
		name string
		spec agent.Spec
		req  acp.RequestPermissionRequest
		want permissionDecision
	}{
		{"malformed: no tool call id", agent.Spec{}, acp.RequestPermissionRequest{Options: opts}, decisionCancel},
		{"malformed: no options", agent.Spec{}, acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{ToolCallID: "t1"}}, decisionCancel},
		{"unknown kind", agent.Spec{}, req(acp.ToolCallUpdate{Kind: kind("teleport")}), decisionReject},
		{"no kind", agent.Spec{}, req(acp.ToolCallUpdate{}), decisionReject},
		{"other without a name", agent.Spec{}, req(acp.ToolCallUpdate{Kind: kind(kindOther)}), decisionReject},
		{"mode switch", agent.Spec{}, req(acp.ToolCallUpdate{Kind: kind(kindSwitchMode)}), decisionReject},
		{"known kind, no entries", agent.Spec{}, req(acp.ToolCallUpdate{Kind: kind(kindEdit)}), decisionAllow},
		{"bare deny", agent.Spec{DisallowedTools: []string{"Bash"}}, req(acp.ToolCallUpdate{Kind: kind(kindExecute), RawInput: input(map[string]string{"command": "ls"})}), decisionReject},
		{"command deny on another command", agent.Spec{DisallowedTools: []string{"Bash(rm:*)"}}, req(acp.ToolCallUpdate{Kind: kind(kindExecute), RawInput: input(map[string]any{"command": []string{"ls", "-l"}})}), decisionAllow},
		{"command deny, no command", agent.Spec{DisallowedTools: []string{"Bash(rm:*)"}}, req(acp.ToolCallUpdate{Kind: kind(kindExecute)}), decisionReject},
		{"command deny in a substitution", agent.Spec{DisallowedTools: []string{"Bash(rm:*)"}}, req(acp.ToolCallUpdate{Kind: kind(kindExecute), RawInput: input(map[string]string{"command": "echo $(rm -rf x)"})}), decisionReject},
		{"edit deny on a path glob", agent.Spec{Cwd: cwd, DisallowedTools: []string{"Edit(docs/**)"}}, req(acp.ToolCallUpdate{Kind: kind(kindEdit), Locations: []acp.ToolCallLocation{{Path: filepath.Join(cwd, "docs", "a", "b.md")}}}), decisionReject},
		{"edit deny elsewhere", agent.Spec{Cwd: cwd, DisallowedTools: []string{"Edit(docs/**)"}}, req(acp.ToolCallUpdate{Kind: kind(kindEdit), Locations: []acp.ToolCallLocation{{Path: filepath.Join(cwd, "src", "b.go")}}}), decisionAllow},
		{"home-relative deny matches anywhere", agent.Spec{DisallowedTools: []string{"Read(~/.ssh/**)"}}, req(acp.ToolCallUpdate{Kind: kind(kindRead), Locations: []acp.ToolCallLocation{{Path: "/somewhere/.ssh/id"}}}), decisionReject},
		{"fetch deny by domain", agent.Spec{DisallowedTools: []string{"WebFetch(domain:example.invalid)"}}, req(acp.ToolCallUpdate{Kind: kind(kindFetch), RawInput: input(map[string]string{"url": "https" + "://api.example.invalid/x"})}), decisionReject},
		{"allow list admits", agent.Spec{AllowedTools: []string{"Bash(go test:*)"}}, req(acp.ToolCallUpdate{Kind: kind(kindExecute), RawInput: input(map[string]string{"command": "go test ./..."})}), decisionAllow},
		{"allow list refuses a chain", agent.Spec{AllowedTools: []string{"Bash(go test:*)"}}, req(acp.ToolCallUpdate{Kind: kind(kindExecute), RawInput: input(map[string]string{"command": "go test ./... && rm -rf x"})}), decisionReject},
		{"allow list refuses the rest", agent.Spec{AllowedTools: []string{"Read"}}, req(acp.ToolCallUpdate{Kind: kind(kindEdit)}), decisionReject},
		{"deny before allow", agent.Spec{AllowedTools: []string{"Bash"}, DisallowedTools: []string{"Bash(sudo:*)"}}, req(acp.ToolCallUpdate{Kind: kind(kindExecute), RawInput: input(map[string]string{"command": "sudo ls"})}), decisionReject},
		{"default deny", agent.Spec{PermissionConfig: &agent.PermissionConfig{DefaultDecision: "deny"}}, req(acp.ToolCallUpdate{Kind: kind(kindRead)}), decisionReject},
		{"default prompt asks", agent.Spec{PermissionConfig: &agent.PermissionConfig{DefaultDecision: "prompt"}}, req(acp.ToolCallUpdate{Kind: kind(kindRead)}), decisionAsk},
		{"permission config deny", agent.Spec{PermissionConfig: &agent.PermissionConfig{DisallowPatterns: []string{"Write"}}}, req(acp.ToolCallUpdate{Kind: kind(kindDelete)}), decisionReject},
		{"bypass with no entries", agent.Spec{ExecutionSecurity: bypassSecurity()}, req(acp.ToolCallUpdate{Kind: kind("teleport")}), decisionAllow},
		{"bypass with entries", agent.Spec{ExecutionSecurity: bypassSecurity(), DisallowedTools: []string{"Bash"}}, req(acp.ToolCallUpdate{Kind: kind(kindExecute)}), decisionReject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, reason := newToolPolicy(tc.spec).decide(tc.req); got != tc.want {
				t.Fatalf("decide = %s (%s), want %s", got, reason, tc.want)
			}
		})
	}
}

// TestPolicy_AnswerOptions: allow is allow_once only; ask and reject pick
// a reject option; a decision whose option is missing is cancelled.
func TestPolicy_AnswerOptions(t *testing.T) {
	t.Parallel()
	always := []acp.PermissionOption{{OptionID: "aa", Kind: acp.PermissionAllowAlways}, {OptionID: "ra", Kind: acp.PermissionRejectAlways}}
	for _, tc := range []struct {
		decision permissionDecision
		options  []acp.PermissionOption
		want     acp.PermissionOutcome
	}{
		{decisionAllow, always, acp.Cancelled()},
		{decisionAsk, always, acp.Selected("ra")},
		{decisionReject, always, acp.Selected("ra")},
		{decisionCancel, always, acp.Cancelled()},
	} {
		if got, _ := answer(tc.decision, tc.options); got != tc.want {
			t.Errorf("answer(%s) = %+v, want %+v", tc.decision, got, tc.want)
		}
	}
}

// TestPolicy_LevelsAboveBypassRefused: with the default disallowed tools,
// a level this adapter cannot render is still refused before the program
// starts, naming the dimension.
func TestPolicy_LevelsAboveBypassRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		mutate    func(*agent.ExecutionSecurityLevels)
		dimension agent.ExecutionSecurityDimension
	}{
		{"deny-list", func(l *agent.ExecutionSecurityLevels) { l.ToolApproval = agent.ToolApprovalDenyList }, agent.ExecutionSecurityToolApproval},
		{"workarea writes", func(l *agent.ExecutionSecurityLevels) { l.FileWrite = agent.FileWriteWorkarea }, agent.ExecutionSecurityFileWrite},
		{"os sandbox", func(l *agent.ExecutionSecurityLevels) { l.Isolation = agent.IsolationOSSandbox }, agent.ExecutionSecurityIsolation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			spec := defaultDenySpec(f, "hello")
			spec.SandboxEnabled = true
			tc.mutate(&spec.ExecutionSecurity.Levels)
			h, err := f.provider.Spawn(context.Background(), spec)
			if err == nil {
				_ = h.Stop(context.Background())
				t.Fatal("spawned at a level no channel meets")
			}
			var typed *agent.ExecutionSecurityError
			if !errors.As(err, &typed) || typed.Code != agent.ExecutionSecurityUnrenderable || typed.Dimension != tc.dimension {
				t.Fatalf("err = %v, want unrenderable on %s", err, tc.dimension)
			}
			if _, statErr := os.Stat(f.report); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatal("the program was started")
			}
		})
	}
}

// renderingOf returns the session's rendering record by channel.
func renderingOf(t *testing.T, evs []agent.Event) map[string]ChannelReport {
	t.Helper()
	for _, ev := range evs {
		if sys, ok := ev.(agent.SystemEvent); ok && sys.Subtype == SystemSubtypeLaunch {
			var launch LaunchRecord
			if err := json.Unmarshal([]byte(sys.Message), &launch); err != nil {
				t.Fatalf("launch record: %v", err)
			}
			out := map[string]ChannelReport{}
			for _, r := range launch.Rendering {
				out[r.Channel] = r
			}
			return out
		}
	}
	t.Fatal("no launch record")
	return nil
}

// TestPolicy_RenderingRecord: positive and negative applied-receipt
// fixtures for each channel. applied, approximated and unsupported are each
// shown, and a channel the session did not ask for is not claimed.
func TestPolicy_RenderingRecord(t *testing.T) {
	t.Parallel()
	server := agent.MCPServerConfig{Name: "code", Command: "/usr/bin/true", Args: []string{"serve"}, Env: map[string]string{"MODE": "ro"}}
	for _, tc := range []struct {
		name   string
		script string
		mutate func(*agent.Spec)
		want   map[string]ChannelStatus
		absent []string
	}{
		{
			name:   "bypass with nothing to enforce",
			mutate: func(s *agent.Spec) { s.ExecutionSecurity = bypassSecurity() },
			want: map[string]ChannelStatus{
				ChannelToolPolicy: ChannelApplied, ChannelWorkspaceRuleFile: ChannelUnsupported,
				ChannelSkills: ChannelUnsupported, ChannelHooks: ChannelUnsupported,
			},
			absent: []string{ChannelSandbox, ChannelMCPServers, ChannelAppend},
		},
		{
			name:   "every channel",
			script: "append",
			mutate: func(s *agent.Spec) {
				s.ExecutionSecurity = bypassSecurity()
				s.DisallowedTools = []string{"AskUserQuestion"}
				s.SandboxEnabled, s.SandboxLevel = true, agent.SandboxWorkspaceWrite
				s.MCPServers = []agent.MCPServerConfig{server}
				s.SystemPromptAppend = "Follow the house rules."
			},
			want: map[string]ChannelStatus{
				ChannelToolPolicy: ChannelApproximated, ChannelSandbox: ChannelApproximated, ChannelMCPServers: ChannelApplied,
				ChannelAppend: ChannelApplied, ChannelWorkspaceRuleFile: ChannelUnsupported,
			},
		},
		{
			name: "full access asks for no sandbox",
			mutate: func(s *agent.Spec) {
				s.SandboxEnabled, s.SandboxLevel = true, agent.SandboxFullAccess
			},
			want:   map[string]ChannelStatus{ChannelToolPolicy: ChannelApproximated},
			absent: []string{ChannelSandbox},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			spec := f.spec(tc.script, "hello")
			tc.mutate(&spec)
			evs := drain(t, f.spawn(spec))
			if term := terminalOf(t, evs); !term.Success {
				t.Fatalf("terminal = %+v", term)
			}
			got := renderingOf(t, evs)
			for channel, status := range tc.want {
				if got[channel].Status != status {
					t.Errorf("%s = %+v, want %s", channel, got[channel], status)
				}
			}
			for _, channel := range tc.absent {
				if r, ok := got[channel]; ok {
					t.Errorf("%s claimed: %+v", channel, r)
				}
			}
			argv := f.readReport().Argv
			if slices.Contains(argv, flagSandbox) != (got[ChannelSandbox].Status == ChannelApproximated) {
				t.Errorf("argv %v disagrees with the sandbox report", argv)
			}
			if slices.Contains(argv, flagDangerouslySkipPermits) != (got[ChannelToolPolicy].Mechanism == flagDangerouslySkipPermits) {
				t.Errorf("argv %v disagrees with the tool policy report", argv)
			}
		})
	}
}

// newSessionParams returns the session/new params the stub saw.
func newSessionParams(t *testing.T, f *fixture) map[string]json.RawMessage {
	t.Helper()
	var p map[string]json.RawMessage
	if err := json.Unmarshal(f.readReport().NewSession, &p); err != nil {
		t.Fatalf("session/new params: %v", err)
	}
	return p
}

func hookContextPolicy(value agent.PolicyValue) *agent.ProviderPolicy {
	return &agent.ProviderPolicy{
		ContractVersion: agent.ProviderPolicyVersion, Digest: "sha256:test", Provider: "google",
		Harness: string(agent.HarnessAntigravity), LoginType: "subscription",
		Switches: map[agent.PolicySwitch]agent.PolicyValue{agent.SwitchHookContext: value, agent.SwitchHeadlessSessions: agent.PolicyOn},
	}
}

// TestContext_MCPServers: MCP servers reach the program in session/new when
// no block is sent or the block allows hook_context, and the session is
// refused before the program starts when it does not.
func TestContext_MCPServers(t *testing.T) {
	t.Parallel()
	stdio := agent.MCPServerConfig{Name: "code", Command: "/usr/bin/true", Args: []string{"serve"}, Env: map[string]string{"MODE": "ro"}}
	httpServer := agent.MCPServerConfig{Name: "remote", Type: "http", URL: "https" + "://mcp.example.invalid/x", Headers: map[string]string{"X-Scope": "read"}}
	for _, tc := range []struct {
		name    string
		script  string
		policy  *agent.ProviderPolicy
		servers []agent.MCPServerConfig
		want    string
		refusal bool
	}{
		{"no block", "", nil, []agent.MCPServerConfig{stdio}, `[{"name":"code","command":"/usr/bin/true","args":["serve"],"env":[{"name":"MODE","value":"ro"}]}]`, false},
		{"hook_context on", "mcphttp", hookContextPolicy(agent.PolicyOn), []agent.MCPServerConfig{stdio, httpServer}, `[{"name":"code","command":"/usr/bin/true","args":["serve"],"env":[{"name":"MODE","value":"ro"}]},{"type":"http","name":"remote","url":"https` + `://mcp.example.invalid/x","headers":[{"name":"X-Scope","value":"read"}]}]`, false},
		{"hook_context off", "", hookContextPolicy(agent.PolicyOff), []agent.MCPServerConfig{stdio}, "", true},
		{"http without the capability", "", nil, []agent.MCPServerConfig{httpServer}, "", false},
		{"no servers", "", hookContextPolicy(agent.PolicyOff), nil, `[]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			spec := f.spec(tc.script, "hello")
			spec.MCPServers, spec.ProviderPolicy = tc.servers, tc.policy
			h, err := f.provider.Spawn(context.Background(), spec)
			if tc.want == "" {
				if err == nil {
					_ = h.Stop(context.Background())
					t.Fatal("spawned")
				}
				var refusal *agent.PolicyRefusal
				if errors.As(err, &refusal) != tc.refusal || (tc.refusal && refusal.Switch != agent.SwitchHookContext) {
					t.Fatalf("err = %v, want a hook_context refusal %v", err, tc.refusal)
				}
				if tc.refusal {
					if _, statErr := os.Stat(f.report); !errors.Is(statErr, os.ErrNotExist) {
						t.Fatal("the program was started")
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			drain(t, h)
			if got := string(newSessionParams(t, f)["mcpServers"]); got != tc.want {
				t.Fatalf("mcpServers = %s\nwant          %s", got, tc.want)
			}
		})
	}
}

// TestContext_AppendedInstructions: appended instructions travel in the
// protocol's system prompt append only when the program advertises it; an
// unadvertised program refuses the session; the append switch off refuses
// it before the program starts, naming the switch.
func TestContext_AppendedInstructions(t *testing.T) {
	t.Parallel()
	const text = "Follow the house rules."
	for _, tc := range []struct {
		name   string
		script string
		policy *agent.ProviderPolicy
		ok     bool
	}{
		{"advertised", "append", nil, true},
		{"not advertised", "", nil, false},
		{"append switch off", "append", hookContextPolicy(agent.PolicyOn), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			spec := f.spec(tc.script, "hello")
			spec.SystemPromptAppend, spec.ProviderPolicy = text, tc.policy
			h, err := f.provider.Spawn(context.Background(), spec)
			if !tc.ok {
				if err == nil {
					_ = h.Stop(context.Background())
					t.Fatal("spawned without delivering the appended instructions")
				}
				if tc.policy != nil {
					var denial *agent.PromptAdaptationError
					if !errors.As(err, &denial) || denial.Switch != agent.SwitchAppend {
						t.Fatalf("err = %v, want a denial naming append", err)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			drain(t, h)
			want := fmt.Sprintf(`{"mode":"append","content":[{"type":"text","text":%q}]}`, text)
			if got := string(newSessionParams(t, f)["systemPrompt"]); got != want {
				t.Fatalf("systemPrompt = %s, want %s", got, want)
			}
		})
	}
}

// TestContext_NoSystemPromptWithoutInstructions: a session without
// appended instructions sends no systemPrompt, advertised or not.
func TestContext_NoSystemPromptWithoutInstructions(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	drain(t, f.spawn(f.spec("append", "hello")))
	if _, ok := newSessionParams(t, f)["systemPrompt"]; ok {
		t.Fatal("systemPrompt sent without appended instructions")
	}
	if strings.Contains(string(f.readReport().NewSession), "_meta") {
		t.Fatal("an extension field was sent")
	}
}
