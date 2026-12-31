package runner

import (
	"context"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/provider/harness/stub"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

func TestFollowupCodexLogin(t *testing.T) {
	home := t.TempDir()
	writeTestCodexLogin(t, home, "account")
	c := conversation.Capture{Harness: conversation.HarnessCodex}
	for _, ambient := range []bool{false, true} {
		env := map[string]string{}
		if !ambient {
			env["CODEX_ACCESS_TOKEN"] = "example"
		}
		get := func(k string) string {
			if k == "CODEX_HOME" {
				return home
			}
			if ambient && k == "CODEX_ACCESS_TOKEN" {
				return "example"
			}
			return ""
		}
		if LaunchCredential(c, agent.Spec{Env: env}, get, "").Known() {
			t.Error("headless access token counted as login")
		}
		if LaunchCredential(c, agent.Spec{Interactive: &agent.InteractiveSpec{}}, get, "").Kind != conversation.CredentialKindHostLogin {
			t.Error("ambient token selected without platform entry")
		}
	}
}

func TestFollowupAmbiguousStart(t *testing.T) {
	inner, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	p := &resumeFakeProvider{Provider: inner, resumeErr: context.Canceled}
	r := Runner{conversationReporter: func(context.Context, string, conversation.Capture) { t.Fatal("provider error released claim") }}
	qw := QueuedWork{RunPublishedAt: time.Now(), NativeResume: &agent.NativeResume{ConversationID: "thread", Strict: true}}
	qw.SessionID = "next"
	if _, err := r.resumeNatively(t.Context(), p, agent.Spec{}, qw); err == nil || p.resumed == "" {
		t.Fatal("missing provider attempt")
	}
}

func TestFollowupComposedToken(t *testing.T) {
	home := t.TempDir()
	writeTestCodexLogin(t, home, "account")
	spec := agent.Spec{Interactive: &agent.InteractiveSpec{}, Env: map[string]string{"CODEX_ACCESS_TOKEN": "example", "CODEX_HOME": home}}
	if LaunchCredential(conversation.Capture{Harness: conversation.HarnessCodex}, spec, func(k string) string { return spec.Env[k] }, home).Known() {
		t.Fatal("composed token counted as login")
	}
}

func TestFollowupEarlyFailure(t *testing.T) {
	r := minimalRunner(t)
	qw := QueuedWork{
		QueuedWork:     queuedWorkBase("early"),
		ProviderPolicy: []byte(`{"contractVersion":"nope"}`),
		PlatformURL:    "http://127.0.0.1:1", WorkerID: "w",
		RunPublishedAt: time.Now(),
		NativeResume:   &agent.NativeResume{ConversationID: "thread", Strict: true},
	}
	reports := 0
	r.conversationReporter = func(_ context.Context, id string, c conversation.Capture) {
		if !c.ResumeNotStarted || id != qw.SessionID || !c.RunPublishedAt.Equal(qw.RunPublishedAt) {
			t.Fatal("wrong refusal")
		}
		reports++
	}
	res, err := r.Run(t.Context(), qw)
	if err == nil || res == nil || res.FailureMode != FailureProviderPolicy {
		t.Fatal("expected policy failure")
	}
	if reports != 1 {
		t.Fatal("missing pre-launch refusal")
	}

	qw.WorkerID = ""
	if res, err := r.Run(t.Context(), qw); err == nil || res == nil || res.FailureMode != FailurePromptRender || reports != 2 {
		t.Fatal("missing validation refusal")
	}
	qw.OperationalPayload = []byte("{")
	if res, err := r.Run(t.Context(), qw); err == nil || res != nil || reports != 3 {
		t.Fatal("missing binding refusal")
	}
}
