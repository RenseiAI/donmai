package runner

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/runtime/conversation"
)

// The login a conversation is recorded with is the one it was launched with.
// One that was unknown then stays unknown.
func TestLateConversationLogin(t *testing.T) {
	for _, tc := range []struct {
		name, atLaunch, private, want string
	}{
		{"known at launch, switched later", "acct-launch", "", "acct-launch"},
		{"unknown at launch, login later", "", "", ""},
		{"unknown with private login", "", "acct-private", ""},
		{"key with private login", "key", "acct-private", "key"},
		{"own login of the session", "acct-launch", "acct-private", "acct-private"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner, err := stub.New()
			if err != nil {
				t.Fatal(err)
			}
			home, own := t.TempDir(), t.TempDir()
			host := filepath.Join(home, ".codex")
			if err := os.Mkdir(host, 0o700); err != nil {
				t.Fatal(err)
			}
			id := func(account string) conversation.Credential {
				if account == "key" {
					return conversation.KeyCredential(conversation.HarnessCodex, "CODEX_API_KEY", "fixture")
				}
				if account == "" {
					return conversation.Credential{}
				}
				dir := t.TempDir()
				writeTestCodexLogin(t, dir, account)
				return conversation.LoginFileCredential(conversation.HarnessCodex, filepath.Join(dir, "auth.json"))
			}
			spec := agent.Spec{Interactive: &agent.InteractiveSpec{}}
			if tc.atLaunch == "key" {
				spec.Env = map[string]string{"CODEX_API_KEY": "fixture"}
			} else if tc.atLaunch != "" {
				writeTestCodexLogin(t, host, tc.atLaunch)
			}
			if tc.private != "" {
				writeTestCodexLogin(t, own, tc.private)
			}
			captured := make(chan conversation.Capture, 1)
			r := &Runner{
				logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
				loginLookup:          func() (func(string) string, string) { return func(string) string { return "" }, home },
				conversationReporter: func(_ context.Context, _ string, c conversation.Capture) { captured <- c },
			}
			h := &laterHandle{homeHandle: &homeHandle{home: own}}
			qw := QueuedWork{}
			qw.SessionID = "late-login"
			r.reportConversation(t.Context(), &resumeFakeProvider{Provider: inner}, spec, qw, h, 0, nil)
			writeTestCodexLogin(t, host, "acct-switched")
			h.ready.Store(true)
			r.finishConversationCapture(qw.SessionID)
			select {
			case c := <-captured:
				if c.StatePath != own || len(c.CredentialFiles) != 1 || c.CredentialFiles[0] != "auth.json" {
					t.Error("late capture lost its state location")
				}
				if want := id(tc.want); c.Credential != want {
					names := map[conversation.Credential]string{{}: "unknown", id("key"): "key", id("acct-launch"): "launch", id("acct-switched"): "SWITCHED", id("acct-private"): "private"}
					t.Errorf("recorded %s, want %s", names[c.Credential], names[want])
				}
			case <-time.After(testlimit.Hang):
				t.Fatal("no capture")
			}
		})
	}
}

// laterHandle learns its conversation only once ready is set.
type laterHandle struct {
	*homeHandle
	ready  atomic.Bool
	shared bool // The folder is the operator's own and declares no credential files.
}

func (h *laterHandle) ResolveConversation() (string, agent.ConversationState, bool) {
	if !h.ready.Load() {
		return "", agent.ConversationState{}, false
	}
	id, where, ok := h.homeHandle.ResolveConversation()
	if !h.shared {
		where.CredentialFiles = []string{"auth.json"}
	}
	return id, where, ok
}

// A session on the operator's own folder has no login of its own there. An
// account the operator switches to later is not the one it was launched with.
func TestLateConversationSharedLogin(t *testing.T) {
	inner, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	shared := filepath.Join(home, ".codex")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestCodexLogin(t, shared, "acct-launch")
	want := conversation.LoginFileCredential(conversation.HarnessCodex, filepath.Join(shared, "auth.json"))
	var got []conversation.Capture
	r := &Runner{
		logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
		loginLookup:          func() (func(string) string, string) { return func(string) string { return "" }, home },
		conversationReporter: func(_ context.Context, _ string, c conversation.Capture) { got = append(got, c) },
	}
	h := &laterHandle{homeHandle: &homeHandle{home: shared}, shared: true}
	qw := QueuedWork{}
	qw.SessionID = "shared-login"
	r.reportConversation(t.Context(), &resumeFakeProvider{Provider: inner}, agent.Spec{Interactive: &agent.InteractiveSpec{}}, qw, h, 0, nil)
	writeTestCodexLogin(t, shared, "acct-switched")
	h.ready.Store(true)
	r.finishConversationCapture(qw.SessionID)
	if len(got) != 1 || !want.Known() || got[0].Credential != want || got[0].StatePath != shared {
		t.Errorf("captures: %+v, want one with the login of the launch", got)
	}
}
