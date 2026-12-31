package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/RenseiAI/donmai/runtime/conversation"
)

// A session that was launched with a key of its own, or with a login that the
// daemon could not name, must not be adopted as one that ran with the login found
// in its home.
func TestAdoptionOfAKeyedLaunch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		env    map[string]string
		refuse bool
	}{
		{"no key", nil, false},
		{"token of the daemon", nil, true},
		{"no login yet", nil, true},
		{"conflicting keys", map[string]string{"OPENAI_API_KEY": "one", "CODEX_API_KEY": "two"}, true},
		{"OPENAI_API_KEY", map[string]string{"OPENAI_API_KEY": "own"}, true},
		{"CODEX_API_KEY", map[string]string{"CODEX_API_KEY": "own"}, true},
		{"CODEX_ACCESS_TOKEN", map[string]string{"CODEX_ACCESS_TOKEN": "own"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN"} {
				t.Setenv(k, "")
			}
			d := newConversationDaemon(t)
			d.opts.conversationHostCredential = nil // The real lookup.
			host := t.TempDir()
			if err := os.WriteFile(filepath.Join(host, "auth.json"), codexLogin(testHostAccount), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CODEX_HOME", host)
			switch tc.name {
			case "token of the daemon":
				t.Setenv("CODEX_ACCESS_TOKEN", "inherited")
			case "no login yet":
				t.Setenv("CODEX_HOME", t.TempDir())
			}
			home := adoptableCodexHome(t, "thread-legacy", "/w")
			d.recordLaunchReceipt(SessionSpec{SessionID: "legacy", Harness: conversation.HarnessCodex, AuthMode: "byok", Env: tc.env}, nil, &SessionHandle{AcceptedAt: "2026-12-01T00:00:00Z"})
			// The follow-up runs with the login of the host in every case.
			t.Setenv("CODEX_ACCESS_TOKEN", "")
			t.Setenv("CODEX_HOME", host)
			resp, _ := d.ResumeSession("legacy", ResumeRequest{Mode: "native", DryRun: true, Adopt: &AdoptCodexState{CodexHome: home, ConversationID: "thread-legacy"}})
			if resp.Refused != tc.refuse {
				t.Errorf("refused=%v, want %v", resp.Refused, tc.refuse)
			}
		})
	}
}
