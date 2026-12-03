package antigravity

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/RenseiAI/donmai/agent"
)

// reopenParams returns the session/resume or session/load params the stub
// saw.
func reopenParams(t *testing.T, f *fixture) map[string]json.RawMessage {
	t.Helper()
	var p map[string]json.RawMessage
	if err := json.Unmarshal(f.readReport().Reopen, &p); err != nil {
		t.Fatalf("reopen params: %v", err)
	}
	return p
}

// parityFixture starts and finishes a session from spec, then returns the
// fixture, the stored session id and the session/new params it sent.
func parityFixture(t *testing.T, spec func(*fixture) agent.Spec) (*fixture, string, map[string]json.RawMessage) {
	t.Helper()
	f := newFixture(t, nil)
	h := f.spawn(spec(f))
	drain(t, h)
	if h.SessionID() == "" {
		t.Fatal("no session id")
	}
	return f, h.SessionID(), newSessionParams(t, f)
}

// TestResume_SameTreatmentAsANewSession: a resumed session gets what a new
// one gets. Its permission requests are answered from the same tool
// policy; it sends the same MCP servers and appended instructions on
// session/resume or session/load that session/new carried, because the
// program runs in a new process without the old one's MCP connections.
func TestResume_SameTreatmentAsANewSession(t *testing.T) {
	t.Parallel()
	stdio := agent.MCPServerConfig{Name: "code", Command: "/usr/bin/true", Args: []string{"serve"}, Env: map[string]string{"MODE": "ro"}}
	for _, script := range []string{"resume,append", "load,append"} {
		t.Run(script, func(t *testing.T) {
			t.Parallel()
			specFor := func(f *fixture, prompt string) agent.Spec {
				s := defaultDenySpec(f, prompt)
				s.Env[stubScriptEnv] = script
				s.MCPServers = []agent.MCPServerConfig{stdio}
				s.SystemPromptAppend = "Follow the house rules."
				return s
			}
			f, sid, fresh := parityFixture(t, func(f *fixture) agent.Spec { return specFor(f, "say first") })
			for _, tc := range []struct {
				name string
				call map[string]any
				want string
			}{
				{"ordinary command", execCall("go test ./..."), "permission: allow-once"},
				{"denied command", execCall("git push --force origin main"), "permission: reject-once"},
			} {
				h, err := resume(t, f, sid, specFor(f, askPrompt(t, tc.call)))
				if err != nil {
					t.Fatalf("%s: Resume: %v", tc.name, err)
				}
				if evs := drain(t, h); !hasText(evs, tc.want) {
					t.Fatalf("%s: the resumed session's permission request was not answered %q; kinds %v", tc.name, tc.want, kinds(evs))
				}
				reopened := reopenParams(t, f)
				for _, key := range []string{"cwd", "mcpServers", "systemPrompt"} {
					if string(reopened[key]) != string(fresh[key]) {
						t.Fatalf("%s: %s on reopen = %s, session/new sent %s", tc.name, key, reopened[key], fresh[key])
					}
				}
				if len(fresh["mcpServers"]) < 3 || len(fresh["systemPrompt"]) == 0 {
					t.Fatalf("the fixture sent no MCP server or no instructions: %v", fresh)
				}
			}
		})
	}
}

// TestResume_RefusedBeforeLaunchLikeANewSession: the checks that refuse a
// new session before the program starts refuse a resumed one the same way:
// a context switch that is off, an execution security level no channel
// meets, appended instructions the program cannot take.
func TestResume_RefusedBeforeLaunchLikeANewSession(t *testing.T) {
	t.Parallel()
	stdio := agent.MCPServerConfig{Name: "code", Command: "/usr/bin/true"}
	for _, tc := range []struct {
		name   string
		mutate func(*agent.Spec)
		check  func(error) bool
	}{
		{"hook_context off", func(s *agent.Spec) {
			s.MCPServers, s.ProviderPolicy = []agent.MCPServerConfig{stdio}, hookContextPolicy(agent.PolicyOff)
		}, func(err error) bool {
			var refusal *agent.PolicyRefusal
			return errors.As(err, &refusal) && refusal.Switch == agent.SwitchHookContext
		}},
		{"unrenderable level", func(s *agent.Spec) {
			s.SandboxEnabled = true
			s.ExecutionSecurity.Levels.Isolation = agent.IsolationOSSandbox
		}, func(err error) bool {
			var typed *agent.ExecutionSecurityError
			return errors.As(err, &typed) && typed.Code == agent.ExecutionSecurityUnrenderable
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, sid := resumeFixture(t, "resume", "say first")
			if err := os.Remove(f.report); err != nil {
				t.Fatal(err)
			}
			spec := defaultDenySpec(f, "recall")
			spec.Env[stubScriptEnv] = "resume"
			tc.mutate(&spec)
			_, err := resume(t, f, sid, spec)
			if err == nil {
				t.Fatal("resumed a session a new session would refuse")
			}
			if !tc.check(err) || !errors.Is(err, agent.ErrSpawnFailed) {
				t.Fatalf("err = %v", err)
			}
			if _, statErr := os.Stat(f.report); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatal("the program was started")
			}
		})
	}
	t.Run("instructions not advertised", func(t *testing.T) {
		t.Parallel()
		f, sid := resumeFixture(t, "resume", "say first")
		spec := f.spec("resume", "recall")
		spec.SystemPromptAppend = "Follow the house rules."
		if _, err := resume(t, f, sid, spec); err == nil || !errors.Is(err, agent.ErrSpawnFailed) {
			t.Fatalf("err = %v, want a refusal: the instructions cannot be delivered", err)
		}
		if len(f.readReport().Reopen) != 0 {
			t.Fatal("the stored session was reopened without its instructions")
		}
	})
}
