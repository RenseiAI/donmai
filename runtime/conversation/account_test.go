package conversation

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeIDToken builds an unsigned JWT whose claims name account and user.
func fakeIDToken(t *testing.T, account, user string) string {
	t.Helper()
	claims := map[string]any{
		"sub": "sub-" + user,
		"https://api.openai.com/auth": map[string]string{
			"chatgpt_account_id": account,
			"chatgpt_user_id":    user,
		},
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"none"}`)) + "." + enc.EncodeToString(payload) + ".sig"
}

// writeCodexAuth writes a codex login for account and user into home.
func writeCodexAuth(t *testing.T, home, account, user string) {
	t.Helper()
	auth := map[string]any{"tokens": map[string]string{
		"id_token":      fakeIDToken(t, account, user),
		"access_token":  "secret-access-" + account,
		"refresh_token": "secret-refresh-" + account,
		"account_id":    account,
	}}
	data, err := json.Marshal(auth)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, CodexLoginFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeClaudeAccount writes a Claude account record into dir.
func writeClaudeAccount(t *testing.T, dir, account string) {
	t.Helper()
	data := `{"numStartups":3,"oauthAccount":{"accountUuid":"` + account + `","emailAddress":"x@example.com","organizationUuid":"org-1"}}`
	if err := os.WriteFile(filepath.Join(dir, claudeAccountFile), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestHostLoginIsTheAccountNotTheFolder pins the D11 "same account" rule:
// the host-login fingerprint is the account in the login file. Another
// account logged into the SAME folder is another credential; the same
// account in two folders is the same credential.
func TestHostLoginIsTheAccountNotTheFolder(t *testing.T) {
	t.Parallel()
	env := func(home string) func(string) string {
		return func(k string) string {
			if k == "CODEX_HOME" {
				return home
			}
			return ""
		}
	}
	slot := t.TempDir()
	writeCodexAuth(t, slot, "acct-a", "user-a")
	before := CredentialFor(HarnessCodex, nil, env(slot), "")
	if !before.Known() || before.Kind != CredentialKindHostLogin {
		t.Fatalf("login credential = %+v, want a known host login", before)
	}
	writeCodexAuth(t, slot, "acct-b", "user-b")
	after := CredentialFor(HarnessCodex, nil, env(slot), "")
	if after == before {
		t.Fatal("another account logged into the same folder kept the same fingerprint")
	}
	other := t.TempDir()
	writeCodexAuth(t, other, "acct-a", "user-a")
	if got := CredentialFor(HarnessCodex, nil, env(other), ""); got != before {
		t.Fatalf("the same account in another folder = %+v, want %+v", got, before)
	}
	// Another user in the same workspace account is another credential.
	writeCodexAuth(t, other, "acct-a", "user-c")
	if got := CredentialFor(HarnessCodex, nil, env(other), ""); got == before {
		t.Fatal("another user of the same workspace account kept the same fingerprint")
	}
}

func TestAccountCredential(t *testing.T) {
	t.Parallel()
	slot := t.TempDir()
	writeCodexAuth(t, slot, "acct-a", "user-a")
	full, err := os.ReadFile(filepath.Join(slot, CodexLoginFile))
	if err != nil {
		t.Fatal(err)
	}
	want := AccountCredential(HarnessCodex, full)
	idOnly := `{"tokens":{"id_token":"` + fakeIDToken(t, "acct-a", "user-a") + `"}}`
	tests := []struct {
		name     string
		harness  string
		data     string
		wantKind string
		same     bool
	}{
		{name: "codex id token claims alone", harness: HarnessCodex, data: idOnly, wantKind: CredentialKindHostLogin, same: true},
		{name: "codex api key file", harness: HarnessCodex, data: `{"OPENAI_API_KEY":"sk-file"}`, wantKind: CredentialKindAPIKey},
		{name: "codex empty login", harness: HarnessCodex, data: `{}`},
		{name: "codex unparsable", harness: HarnessCodex, data: `not json`},
		{name: "claude account", harness: HarnessClaude, data: `{"oauthAccount":{"accountUuid":"u-1"}}`, wantKind: CredentialKindHostLogin},
		{name: "claude without account", harness: HarnessClaude, data: `{"numStartups":1}`},
		{name: "unknown harness", harness: "pi", data: string(full)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := AccountCredential(tc.harness, []byte(tc.data))
			if got.Kind != tc.wantKind {
				t.Fatalf("kind = %q, want %q", got.Kind, tc.wantKind)
			}
			if tc.same && got != want {
				t.Fatalf("credential = %+v, want %+v", got, want)
			}
		})
	}
	// The fingerprint never carries the tokens.
	if strings.Contains(want.Fingerprint, "secret") || strings.Contains(want.Fingerprint, "acct-a") {
		t.Fatalf("fingerprint %q carries login content", want.Fingerprint)
	}
	// The API key in the file and the same key in the environment agree.
	if a, b := AccountCredential(HarnessCodex, []byte(`{"OPENAI_API_KEY":"sk-1"}`)), CredentialFor(HarnessCodex, map[string]string{"OPENAI_API_KEY": "sk-1"}, nil, ""); a != b {
		t.Fatalf("file key %+v != env key %+v", a, b)
	}
}

func TestClaudeHostLoginFile(t *testing.T) {
	t.Parallel()
	home, config := t.TempDir(), t.TempDir()
	writeClaudeAccount(t, home, "acct-home")
	writeClaudeAccount(t, config, "acct-config")
	atHome := CredentialFor(HarnessClaude, nil, nil, home)
	inConfig := CredentialFor(HarnessClaude, map[string]string{"CLAUDE_CONFIG_DIR": config}, nil, home)
	if !atHome.Known() || !inConfig.Known() || atHome == inConfig {
		t.Fatalf("home %+v and config dir %+v must be two known accounts", atHome, inConfig)
	}
}

// TestSessionCredentialPrefersTheSessionsOwnLogin pins capture: the
// session's own state login file names its account, even when the host
// slot now holds another.
func TestSessionCredentialPrefersTheSessionsOwnLogin(t *testing.T) {
	t.Parallel()
	state, slot := t.TempDir(), t.TempDir()
	writeCodexAuth(t, state, "acct-session", "user-s")
	writeCodexAuth(t, slot, "acct-host", "user-h")
	getenv := func(k string) string {
		if k == "CODEX_HOME" {
			return slot
		}
		return ""
	}
	c := Capture{Harness: HarnessCodex, StateKind: StateKindCodexHome, StatePath: state}
	got := SessionCredential(c, nil, getenv, "")
	if got != StateCredential(c) || got == CredentialFor(HarnessCodex, nil, getenv, "") {
		t.Fatalf("session credential = %+v, want the session home's account", got)
	}
	c.StatePath = t.TempDir() // no login of its own: the host's
	if got := SessionCredential(c, nil, getenv, ""); got != CredentialFor(HarnessCodex, nil, getenv, "") {
		t.Fatalf("session credential = %+v, want the host login", got)
	}
	keyed := map[string]string{"CODEX_API_KEY": "k"}
	if got := SessionCredential(c, keyed, getenv, ""); got.Kind != CredentialKindAPIKey {
		t.Fatalf("session credential = %+v, want the API key", got)
	}
}

// TestFinalizeRecordsTheAccountBeforeDeletingTheLogin pins cleanup
// ordering: a record with no account yet (an adopted or pre-ship home)
// takes the account from its own login file, durably, before Finalize
// deletes that file. A record that already names its account keeps it.
func TestFinalizeRecordsTheAccountBeforeDeletingTheLogin(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	for _, known := range []bool{false, true} {
		t.Run(fmt.Sprintf("recorded=%v", known), func(t *testing.T) {
			t.Parallel()
			c := codexFixture(t)
			writeCodexAuth(t, c.StatePath, "acct-pre-ship", "user-p")
			want := StateCredential(c)
			if !want.Known() {
				t.Fatal("fixture login names no account")
			}
			if known {
				want = Credential{Kind: CredentialKindAPIKey, Fingerprint: "recorded"}
				c.Credential = want
			} else {
				c.Credential = Credential{}
			}
			store := NewStore(t.TempDir())
			if _, err := store.Capture("pre", c, now); err != nil {
				t.Fatal(err)
			}
			rec, _, err := store.Finalize("pre", EndStatusEnded, "", now, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if exists(filepath.Join(c.StatePath, CodexLoginFile)) {
				t.Fatal("the login file survived the end of the session")
			}
			got, _, err := store.Get("pre")
			if err != nil {
				t.Fatal(err)
			}
			if rec.Credential != want || got.Credential != want {
				t.Fatalf("recorded credential = %+v (stored %+v), want %+v", rec.Credential, got.Credential, want)
			}
		})
	}
}
