package afcli

import (
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/daemon"
)

func TestCodexHostSessionCtorHint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		detail *daemon.SessionDetail
		want   bool
	}{
		{name: "nil detail"},
		{
			name: "codex host session",
			detail: &daemon.SessionDetail{ResolvedProfile: &daemon.SessionResolvedProfile{
				Provider: string(agent.ProviderCodex), AuthMode: string(agent.AuthHostSession),
			}},
			want: true,
		},
		{
			name: "codex keyed auth",
			detail: &daemon.SessionDetail{ResolvedProfile: &daemon.SessionResolvedProfile{
				Provider: string(agent.ProviderCodex), AuthMode: string(agent.AuthBYOK),
			}},
		},
		{
			name: "other provider host session",
			detail: &daemon.SessionDetail{ResolvedProfile: &daemon.SessionResolvedProfile{
				Provider: string(agent.ProviderClaude), AuthMode: string(agent.AuthHostSession),
			}},
		},
		{
			name: "model profile selects codex",
			detail: &daemon.SessionDetail{
				ModelProfile: &daemon.SessionModelProfile{ProviderID: string(agent.ProviderCodex)},
				ResolvedProfile: &daemon.SessionResolvedProfile{
					Provider: string(agent.ProviderClaude), AuthMode: string(agent.AuthHostSession),
				},
			},
			want: true,
		},
		{
			name: "explicit codex harness overrides legacy provider",
			detail: &daemon.SessionDetail{ResolvedProfile: &daemon.SessionResolvedProfile{
				Harness: string(agent.HarnessCodex), Provider: string(agent.ProviderClaude), AuthMode: string(agent.AuthHostSession),
			}},
			want: true,
		},
		{
			name: "unknown explicit harness does not fall through to codex provider",
			detail: &daemon.SessionDetail{ResolvedProfile: &daemon.SessionResolvedProfile{
				Harness: "future-harness", Provider: string(agent.ProviderCodex), AuthMode: string(agent.AuthHostSession),
			}},
		},
		{
			name: "model profile explicit non-codex harness overrides codex provider id",
			detail: &daemon.SessionDetail{
				ModelProfile: &daemon.SessionModelProfile{
					Harness: string(agent.HarnessClaudeCode), ProviderID: string(agent.ProviderCodex),
				},
				ResolvedProfile: &daemon.SessionResolvedProfile{AuthMode: string(agent.AuthHostSession)},
			},
		},
		{
			name: "model profile explicit codex harness overrides provider id",
			detail: &daemon.SessionDetail{
				ModelProfile: &daemon.SessionModelProfile{
					Harness: string(agent.HarnessCodex), ProviderID: string(agent.ProviderClaude),
				},
				ResolvedProfile: &daemon.SessionResolvedProfile{AuthMode: string(agent.AuthHostSession)},
			},
			want: true,
		},
		{
			name: "legacy runner selects codex",
			detail: &daemon.SessionDetail{ResolvedProfile: &daemon.SessionResolvedProfile{
				Runner: string(agent.ProviderCodex), AuthMode: string(agent.AuthHostSession),
			}},
			want: true,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := codexHostSessionCtorHint(tt.detail); got != tt.want {
				t.Fatalf("codexHostSessionCtorHint() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAgentRunHintsThreadsCodexHostSessionAuth(t *testing.T) {
	t.Parallel()

	detail := &daemon.SessionDetail{ResolvedProfile: &daemon.SessionResolvedProfile{
		Provider: string(agent.ProviderCodex), AuthMode: string(agent.AuthHostSession),
	}}
	hints := agentRunHints(detail)
	if !hints.CodexHostSessionAuth {
		t.Fatal("agentRunHints dropped resolved codex host-session auth")
	}
	if !codexCtorOptions(hints).HostSessionAuth {
		t.Fatal("codexCtorOptions dropped host-session auth hint")
	}
	if codexCtorOptions(agentRunCtorHints{}).HostSessionAuth {
		t.Fatal("zero-value ctor hints unexpectedly enable host-session auth")
	}
}

func TestAgentRunHintsThreadsControlTokenPath(t *testing.T) {
	t.Parallel()

	detail := &daemon.SessionDetail{ControlTokenPath: "  /var/lib/host/control-token\n"}
	hints := agentRunHints(detail)
	if hints.ControlTokenPath != "/var/lib/host/control-token" {
		t.Fatalf("agentRunHints ControlTokenPath = %q, want the trimmed stated path", hints.ControlTokenPath)
	}
	if got := piCtorOptions(hints).ControlTokenPath; got != "/var/lib/host/control-token" {
		t.Fatalf("piCtorOptions ControlTokenPath = %q, want the stated path", got)
	}
	if got := piCtorOptions(agentRunCtorHints{}).ControlTokenPath; got != "" {
		t.Fatalf("zero-value ctor hints state ControlTokenPath = %q, want empty", got)
	}
	if got := agentRunHints(nil).ControlTokenPath; got != "" {
		t.Fatalf("nil detail hints state ControlTokenPath = %q, want empty", got)
	}
	if got := agentRunHints(&daemon.SessionDetail{}).ControlTokenPath; got != "" {
		t.Fatalf("pathless detail hints state ControlTokenPath = %q, want empty", got)
	}
}

func TestCodexLoginSlotGate(t *testing.T) {
	t.Parallel()
	hostSession := &daemon.SessionResolvedProfile{Provider: string(agent.ProviderCodex), Harness: string(agent.HarnessCodex), AuthMode: string(agent.AuthHostSession)}
	payload := func(slot string) []byte { return []byte(`{"loginSlot":"` + slot + `"}`) }
	extra := "0123456789abcdef"
	good := &daemon.SessionDetail{SessionID: "s", ResolvedProfile: hostSession, LoginSlot: extra, CodexHostSessionHome: "/tmp/home-b", OperationalPayload: payload(extra)}
	if err := validateCodexLoginSlotGate(good, agentRunHints(good)); err != nil {
		t.Fatalf("extra gate: %v", err)
	}
	if got := codexCtorOptions(agentRunHints(good)); !got.HostSessionAuth || got.HostSessionHome != "/tmp/home-b" {
		t.Fatalf("ctor did not thread explicit home: %+v", got)
	}
	defDetail := &daemon.SessionDetail{SessionID: "s", ResolvedProfile: hostSession, LoginSlot: "default", OperationalPayload: payload("default")}
	if err := validateCodexLoginSlotGate(defDetail, agentRunHints(defDetail)); err != nil {
		t.Fatalf("default gate: %v", err)
	}
	legacy := &daemon.SessionDetail{SessionID: "s", ResolvedProfile: hostSession}
	if err := validateCodexLoginSlotGate(legacy, agentRunHints(legacy)); err != nil {
		t.Fatalf("legacy gate: %v", err)
	}
	legacyPayload := &daemon.SessionDetail{SessionID: "s", ResolvedProfile: hostSession, OperationalPayload: []byte(`{"sessionId":"s"}`)}
	if err := validateCodexLoginSlotGate(legacyPayload, agentRunHints(legacyPayload)); err != nil {
		t.Fatalf("legacy with payload gate: %v", err)
	}
	if _, err := detailToQueuedWork(legacyPayload); err != nil {
		t.Fatalf("detailToQueuedWork legacy with payload: %v", err)
	}
	smuggled := &daemon.SessionDetail{SessionID: "s", ResolvedProfile: hostSession, OperationalPayload: payload(extra)}
	if err := validateCodexLoginSlotGate(smuggled, agentRunHints(smuggled)); err == nil {
		t.Fatal("legacy with smuggled slot passed gate, want refusal")
	}
	if _, err := detailToQueuedWork(smuggled); err == nil {
		t.Fatal("legacy with smuggled slot passed payload check, want refusal")
	}
	if _, err := detailToQueuedWork(good); err != nil {
		t.Fatalf("detailToQueuedWork extra: %v", err)
	}
	for _, tc := range []struct {
		name   string
		detail *daemon.SessionDetail
	}{
		{"malformed slot", &daemon.SessionDetail{SessionID: "s", ResolvedProfile: hostSession, LoginSlot: "bad-slot", CodexHostSessionHome: "/tmp/x", OperationalPayload: payload("bad-slot")}},
		{"mirror conflict", &daemon.SessionDetail{SessionID: "s", ResolvedProfile: hostSession, LoginSlot: extra, CodexHostSessionHome: "/tmp/home-b", OperationalPayload: payload("ffffffffffffffff")}},
		{"unsupported auth", &daemon.SessionDetail{SessionID: "s", ResolvedProfile: &daemon.SessionResolvedProfile{Provider: string(agent.ProviderCodex), AuthMode: string(agent.AuthBYOK)}, LoginSlot: extra, CodexHostSessionHome: "/tmp/home-b", OperationalPayload: payload(extra)}},
		{"unsupported mode", &daemon.SessionDetail{SessionID: "s", Mode: "interactive", ResolvedProfile: hostSession, LoginSlot: extra, CodexHostSessionHome: "/tmp/home-b", OperationalPayload: payload(extra)}},
		{"missing home", &daemon.SessionDetail{SessionID: "s", ResolvedProfile: hostSession, LoginSlot: extra, OperationalPayload: payload(extra)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := validateCodexLoginSlotGate(tc.detail, agentRunHints(tc.detail)); err == nil {
				t.Fatalf("%s passed gate, want refusal", tc.name)
			}
			if _, err := detailToQueuedWork(tc.detail); tc.name == "mirror conflict" && err == nil {
				t.Fatalf("mirror conflict passed payload check, want refusal")
			}
		})
	}
}
