package runner

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

type credentialProvider struct {
	*resumeFakeProvider
	harness agent.HarnessName
}

func (p credentialProvider) Manifest() agent.HarnessManifest {
	return agent.HarnessManifest{Name: p.harness}
}

func TestLaunchCredentialCapture(t *testing.T) {
	for _, tc := range []struct {
		name     string
		harness  agent.HarnessName
		key      string
		endpoint bool
	}{
		{"access", agent.HarnessCodex, "CODEX_ACCESS_TOKEN", false},
		{"api", agent.HarnessCodex, "CODEX_API_KEY", false},
		{"openai", agent.HarnessCodex, "OPENAI_API_KEY", false},
		{"gateway", agent.HarnessCodex, "AI_GATEWAY_API_KEY", true},
		{"claude", agent.HarnessClaudeCode, "ANTHROPIC_API_KEY", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner, err := stub.New()
			if err != nil {
				t.Fatal(err)
			}
			p := credentialProvider{&resumeFakeProvider{Provider: inner}, tc.harness}
			var captured conversation.Capture
			process := map[string]string{}
			r := Runner{loginLookup: func() (func(string) string, string) { return func(k string) string { return process[k] }, "" }, conversationReporter: func(_ context.Context, _ string, c conversation.Capture) { captured = c }}
			spec := agent.Spec{Interactive: &agent.InteractiveSpec{}, MCPServers: []agent.MCPServerConfig{{Name: "test-platform", Type: "http", URL: "https://example.invalid/api/mcp/test"}}}
			if tc.endpoint {
				spec.Endpoint = &agent.EndpointBinding{BaseURL: "https://example.invalid", Host: agent.HostGateway, Protocol: agent.ProtoOpenAIResponses, Env: map[string]string{tc.key: "first"}}
			} else {
				process[tc.key] = "first"
			}
			qw := QueuedWork{}
			qw.SessionID = "next"
			capture := func() conversation.Credential {
				r.reportConversation(t.Context(), p, spec, qw, resumedHandle{id: "thread"}, 0, nil)
				return captured.Credential
			}
			first := capture()
			if first.Kind != conversation.CredentialKindAPIKey {
				t.Fatal("launch key missing from capture")
			}
			qw.NativeResume = &agent.NativeResume{Harness: string(tc.harness), ConversationID: "thread", Strict: true, ExpectedCredentialKind: first.Kind, ExpectedCredentialFingerprint: first.Fingerprint}
			p.resumeErr = context.Canceled
			if _, err := r.resumeNatively(t.Context(), p, spec, qw); p.resumed == "" {
				t.Fatalf("matching key refused: %v", err)
			}
			p.resumed = ""
			if tc.endpoint {
				spec.Endpoint.Env[tc.key] = "second"
			} else {
				spec.Env = map[string]string{tc.key: "second"}
			}
			if capture() == first {
				t.Fatal("different keys matched")
			}
			if _, err := r.resumeNatively(t.Context(), p, spec, qw); err == nil || p.resumed != "" {
				t.Fatal("changed key reached resume")
			}
		})
	}
}

func TestLaunchCredentialBriefing(t *testing.T) {
	inner, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	p := credentialProvider{&resumeFakeProvider{Provider: inner}, agent.HarnessClaudeCode}
	var qw QueuedWork
	if err := json.Unmarshal([]byte(`{"resume":{"mode":"lossy","requiredCredential":{"kind":"api-key","fingerprint":"different"}}}`), &qw); err != nil {
		t.Fatal(err)
	}
	r := Runner{loginLookup: noHostLogin}
	if _, err := r.spawnWithRetry(t.Context(), p, agent.Spec{Env: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "second"}}, &qw); err == nil || p.spawns.Load() != 0 {
		t.Fatal("changed token reached spawn")
	}
}

func TestLaunchCredentialPolicy(t *testing.T) {
	for _, tc := range []struct {
		harness agent.HarnessName
		key     string
	}{{agent.HarnessCodex, "CODEX_API_KEY"}, {agent.HarnessClaudeCode, "CLAUDE_CODE_OAUTH_TOKEN"}} {
		t.Run(string(tc.harness), func(t *testing.T) {
			inner, err := stub.New()
			if err != nil {
				t.Fatal(err)
			}
			p := credentialProvider{&resumeFakeProvider{Provider: inner}, tc.harness}
			r := Runner{loginLookup: noHostLogin}
			expected := conversation.CredentialFor(string(tc.harness), map[string]string{tc.key: "first"}, nil, "")
			qw := QueuedWork{Resume: &conversation.ResumeOutcome{Mode: conversation.ModeLossy, RequiredCredential: &expected}}
			spec := agent.Spec{Env: map[string]string{tc.key: "first"}}
			handle, err := r.spawnWithRetry(t.Context(), p, spec, &qw)
			if err != nil || handle == nil {
				t.Fatal("matching late credential refused")
			}
			_ = handle.Stop(t.Context())
			for _, value := range []string{"second", ""} {
				spec.Env[tc.key] = value
				qw.NativeResume = &agent.NativeResume{Harness: string(tc.harness), ConversationID: "thread", ExpectedCredentialKind: expected.Kind, ExpectedCredentialFingerprint: expected.Fingerprint}
				if _, err := r.spawnWithRetry(t.Context(), p, spec, &qw); err == nil || p.resumed != "" || p.spawns.Load() != 1 {
					t.Fatal("auto fallback bypassed required credential")
				}
			}
		})
	}
}

func TestLaunchCredentialMasking(t *testing.T) {
	home := t.TempDir()
	writeTestCodexLogin(t, home, "account")
	process := map[string]string{"CODEX_HOME": home, "CODEX_ACCESS_TOKEN": "first"}
	get := func(k string) string { return process[k] }
	c := conversation.Capture{Harness: conversation.HarnessCodex}
	spec := agent.Spec{Interactive: &agent.InteractiveSpec{}, MCPServers: []agent.MCPServerConfig{{Name: "test-platform", Type: "http", URL: "https://example.invalid/api/mcp/test"}}, Env: map[string]string{"CODEX_ACCESS_TOKEN": ""}}
	if LaunchCredential(c, spec, get, "").Kind != conversation.CredentialKindHostLogin {
		t.Fatal("empty session value did not mask process token")
	}
	spec.Env = map[string]string{"OPENAI_API_KEY": "second"}
	if LaunchCredential(c, spec, get, "").Known() {
		t.Fatal("conflicting interactive credentials accepted")
	}
	spec.Interactive = nil
	if LaunchCredential(c, spec, get, "").Known() {
		t.Fatal("headless access token conflict accepted")
	}
	delete(process, "CODEX_ACCESS_TOKEN")
	if LaunchCredential(c, spec, get, "").Kind != conversation.CredentialKindAPIKey {
		t.Fatal("interactive projection applied to headless launch")
	}
}

func TestLaunchCredentialDelayedCapture(t *testing.T) {
	inner, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	p := &resumeFakeProvider{Provider: inner}
	t.Setenv("CODEX_ACCESS_TOKEN", "first")
	get := func(k string) string {
		if k == "CODEX_ACCESS_TOKEN" {
			return os.Getenv(k)
		}
		return ""
	}
	got := make(chan conversation.Credential, 1)
	r := Runner{loginLookup: func() (func(string) string, string) { return get, "" }, conversationReporter: func(_ context.Context, _ string, c conversation.Capture) { got <- c.Credential }}
	h := &lateHandle{}
	qw := QueuedWork{}
	qw.SessionID = "late"
	r.reportConversation(t.Context(), p, agent.Spec{Interactive: &agent.InteractiveSpec{}, MCPServers: []agent.MCPServerConfig{{Name: "test-platform", Type: "http", URL: "https://example.invalid/api/mcp/test"}}}, qw, h, 0, nil)
	t.Setenv("CODEX_ACCESS_TOKEN", "second")
	h.learn("thread")
	r.finishConversationCapture(qw.SessionID)
	select {
	case c := <-got:
		if c != conversation.KeyCredential(conversation.HarnessCodex, "CODEX_ACCESS_TOKEN", "first") {
			t.Fatal("capture used the later token")
		}
	case <-t.Context().Done():
		t.Fatal("capture missing")
	}
}

func TestFollowupInteractiveAccount(t *testing.T) {
	host, child := t.TempDir(), t.TempDir()
	writeTestCodexLogin(t, host, "one")
	writeTestCodexLogin(t, child, "two")
	get := func(k string) string {
		if k == "CODEX_HOME" {
			return host
		}
		return ""
	}
	r := Runner{loginLookup: func() (func(string) string, string) { return get, "" }}
	p := credentialProvider{nil, agent.HarnessCodex}
	spec := agent.Spec{Interactive: &agent.InteractiveSpec{}, Env: map[string]string{"CODEX_HOME": child}}
	want := conversation.CredentialFor(conversation.HarnessCodex, nil, get, "")
	if r.checkCredential(p, spec, want) == nil {
		t.Error("accepted ambient account")
	}
	childLogin := conversation.LoginFileCredential(conversation.HarnessCodex, child+"/auth.json")
	if r.checkCredential(p, spec, childLogin) != nil {
		t.Error("child login refused")
	}
	got := make(chan conversation.Credential, 1)
	r.conversationReporter = func(_ context.Context, _ string, c conversation.Capture) { got <- c.Credential }
	h := &lateHandle{}
	qw := QueuedWork{}
	qw.SessionID = "standalone"
	r.reportConversation(t.Context(), p, spec, qw, h, 0, nil)
	writeTestCodexLogin(t, child, "three")
	h.learn("thread")
	r.finishConversationCapture(qw.SessionID)
	select {
	case cred := <-got:
		if cred != childLogin {
			t.Error("delayed capture lost launch account")
		}
	default:
		t.Error("missing delayed capture")
	}
	spec.MCPServers = []agent.MCPServerConfig{{Name: "test-platform", Type: "http", URL: "https://example.invalid/api/mcp/test"}}
	if err := os.WriteFile(host+"/config.toml", []byte(`cli_auth_credentials_store = "keyring"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if r.checkCredential(p, spec, want) == nil {
		t.Error("trusted keyring projection")
	}
	if LaunchCredential(conversation.Capture{Harness: conversation.HarnessCodex}, spec, nil, "").Known() {
		t.Error("missing environment trusted")
	}
}

func TestFollowupClaudeRouting(t *testing.T) {
	for _, suffix := range []string{"FOUNDRY", "ANTHROPIC_AWS", "ANTHROPIC_GOOGLE_CLOUD", "MANTLE", "GATEWAY"} {
		spec := agent.Spec{Env: map[string]string{"CLAUDE_CODE_USE_" + suffix: "1", "CLAUDE_CODE_OAUTH_TOKEN": "fixture"}}
		if LaunchCredential(conversation.Capture{Harness: conversation.HarnessClaude}, spec, nil, "").Known() {
			t.Errorf("trusted %s", suffix)
		}
	}
}

func TestFollowupInteractiveAccountEmptyHome(t *testing.T) {
	c := conversation.Capture{Harness: conversation.HarnessCodex}
	spec := agent.Spec{Env: map[string]string{"CODEX_HOME": "", "OPENAI_API_KEY": "declared"}}
	get := func(string) string { return "" }
	want := LaunchCredential(c, spec, get, "")
	spec.Interactive = &agent.InteractiveSpec{}
	if !want.Known() || LaunchCredential(c, spec, get, "") != want {
		t.Error("empty home masked key")
	}
}
