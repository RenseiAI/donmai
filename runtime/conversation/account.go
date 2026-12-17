package conversation

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// maxLoginFileBytes bounds a login file read for its account identity.
const maxLoginFileBytes = 4 << 20

// CodexLoginFile is the file a codex home keeps its login in.
const CodexLoginFile = "auth.json"

// claudeAccountFile is the file a Claude login records its account in: the
// config directory's .claude.json when CLAUDE_CONFIG_DIR is set, otherwise
// the home directory's.
const claudeAccountFile = ".claude.json"

// loginFileNames are the only files LoginFileCredential reads.
var loginFileNames = map[string]bool{CodexLoginFile: true, claudeAccountFile: true}

// AccountCredential derives the host-login credential identity from the
// content of a harness login file. Only the account identity is read and
// fingerprinted — never a token or the file's path — so two login folders
// holding the same account compare equal and one folder logged into
// another account does not. A codex login file that holds an API key
// instead of an account login is identified by that key's digest, the same
// as the key given in the environment. Unknown when the file names no
// identity.
func AccountCredential(harness string, data []byte) Credential {
	switch harness {
	case HarnessCodex:
		var f codexAuthFile
		if json.Unmarshal(data, &f) != nil {
			return Credential{}
		}
		if id := f.accountIdentity(); id != "" {
			return Credential{Kind: CredentialKindHostLogin, Fingerprint: digest(harness, CredentialKindHostLogin, "account", id)}
		}
		if key := strings.TrimSpace(f.OpenAIAPIKey); key != "" {
			return Credential{Kind: CredentialKindAPIKey, Fingerprint: digest(harness, CredentialKindAPIKey, "OPENAI_API_KEY", key)}
		}
	case HarnessClaude:
		var f claudeAccountFileShape
		if json.Unmarshal(data, &f) != nil || f.OAuthAccount == nil {
			return Credential{}
		}
		account := strings.TrimSpace(f.OAuthAccount.AccountUUID)
		if account == "" {
			return Credential{}
		}
		id := "account:" + account
		if org := strings.TrimSpace(f.OAuthAccount.OrganizationUUID); org != "" {
			id += "|org:" + org
		}
		return Credential{Kind: CredentialKindHostLogin, Fingerprint: digest(harness, CredentialKindHostLogin, "account", id)}
	}
	return Credential{}
}

// codexAuthFile is the part of a codex auth.json the identity is read from.
type codexAuthFile struct {
	OpenAIAPIKey string `json:"OPENAI_API_KEY"`
	Tokens       *struct {
		AccountID string `json:"account_id"`
		IDToken   string `json:"id_token"`
	} `json:"tokens"`
}

// accountIdentity is the codex login's account and user: the account id
// codex records beside its tokens, and the user named by the id token's
// claims (the token's payload is decoded, never verified or kept).
func (f codexAuthFile) accountIdentity() string {
	if f.Tokens == nil {
		return ""
	}
	account := strings.TrimSpace(f.Tokens.AccountID)
	var user string
	if claims, ok := jwtClaims(f.Tokens.IDToken); ok {
		if account == "" {
			account = claims.Auth.ChatGPTAccountID
		}
		user = claims.Auth.ChatGPTUserID
		if user == "" {
			user = claims.Auth.UserID
		}
		if user == "" {
			user = claims.Subject
		}
	}
	var parts []string
	if account = strings.TrimSpace(account); account != "" {
		parts = append(parts, "account:"+account)
	}
	if user = strings.TrimSpace(user); user != "" {
		parts = append(parts, "user:"+user)
	}
	return strings.Join(parts, "|")
}

type codexIDClaims struct {
	Subject string `json:"sub"`
	Auth    struct {
		ChatGPTAccountID string `json:"chatgpt_account_id"`
		ChatGPTUserID    string `json:"chatgpt_user_id"`
		UserID           string `json:"user_id"`
	} `json:"https://api.openai.com/auth"`
}

// jwtClaims decodes a JWT's payload without verifying it: the identity is
// compared on one host against the same file format, not trusted.
func jwtClaims(token string) (codexIDClaims, bool) {
	var claims codexIDClaims
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return claims, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return claims, false
	}
	return claims, json.Unmarshal(payload, &claims) == nil
}

type claudeAccountFileShape struct {
	OAuthAccount *struct {
		AccountUUID      string `json:"accountUuid"`
		OrganizationUUID string `json:"organizationUuid"`
	} `json:"oauthAccount"`
}

// LoginFileCredential reads the account identity of the login file at
// path. Unknown when the file is absent, unreadable or names no identity,
// and for a path that is not an absolute, cleaned path to a login file.
func LoginFileCredential(harness, path string) Credential {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) || strings.Contains(path, "..") || !loginFileNames[filepath.Base(path)] {
		return Credential{}
	}
	f, err := os.Open(path) //nolint:gosec // G304: a harness login file this host chose; only its identity is read.
	if err != nil {
		return Credential{}
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxLoginFileBytes+1))
	if err != nil || len(data) > maxLoginFileBytes {
		return Credential{}
	}
	return AccountCredential(harness, data)
}

// StateCredential reads the account identity from the login file inside a
// capture's own state location: a private codex home's auth.json, or the
// .claude.json of a Claude config directory. It is how a capture records
// the account the session itself ran with, and how an ended or adopted
// session's account is recorded before its credential files are deleted.
func StateCredential(c Capture) Credential {
	switch c.StateKind {
	case StateKindCodexHome:
		return LoginFileCredential(HarnessCodex, filepath.Join(c.StatePath, CodexLoginFile))
	case StateKindClaudeConfig:
		return LoginFileCredential(HarnessClaude, filepath.Join(c.StatePath, claudeAccountFile))
	}
	return Credential{}
}
