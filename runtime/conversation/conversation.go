// Package conversation records, retains and stages a session's harness
// conversation state so a later successor session can continue the same
// harness conversation natively.
//
// The contract is the 2026-12-17 amendment of the session-moves decision
// record (ADR-2026-11-23, D11): every session records its harness
// conversation id and where the harness keeps that conversation; when the
// session ends the host copies that state into a retention directory it
// owns, deletes the credential files the adapter declared, and keeps the copy
// for a configured retention period. A successor that resumes natively gets
// its own copy of the retained state (copy, never move), so the original
// evidence survives the resume.
//
// The package has no daemon or harness dependency: the daemon owns a Store,
// the runner reports a Capture, and adapters stage a copy into the harness's
// own state location.
package conversation

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// Harness names this package can natively resume. They are the agent
// package's HarnessCodex and HarnessClaudeCode values; the package keeps its
// own copy so it stays free of the agent package.
const (
	HarnessCodex  = "codex"
	HarnessClaude = "claude-code"
)

// State kinds: where a harness keeps a conversation.
const (
	// StateKindCodexHome: StatePath is the session's CODEX_HOME. The
	// conversation is the rollout file(s) under sessions/ whose name carries
	// the thread id.
	StateKindCodexHome = "codex-home"
	// StateKindClaudeConfig: StatePath is the Claude config directory
	// (CLAUDE_CONFIG_DIR or ~/.claude). The conversation is
	// projects/<project>/<conversation-id>.jsonl, plus the sibling
	// <conversation-id>/ directory when the harness wrote one.
	StateKindClaudeConfig = "claude-config"
)

// Credential kinds.
const (
	CredentialKindAPIKey    = "api-key"
	CredentialKindHostLogin = "host-login"
)

// DefaultRetention is the retention period when configuration supplies
// none. Configuration is the source of truth; this is its documented
// default, applied by the daemon's config layer.
const DefaultRetention = 30 * 24 * time.Hour

// Credential identifies which account or key a session ran with, without
// carrying any secret: Fingerprint is a slow, salted key derivation of the
// key or login slot (PBKDF2-SHA-256), truncated.
type Credential struct {
	Kind        string `json:"kind,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

// Known reports whether c names a credential at all.
func (c Credential) Known() bool { return c.Kind != "" && c.Fingerprint != "" }

// apiKeyEnv lists, per harness, the environment names whose value is the
// credential the harness authenticates with. The first non-empty one wins.
var apiKeyEnv = map[string][]string{
	HarnessCodex:  {"CODEX_API_KEY", "OPENAI_API_KEY"},
	HarnessClaude: {"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"},
}

// CredentialFor derives the credential identity of a session of harness
// running with the session environment env. getenv reads the process
// environment and home is the user's home directory; both are parameters so
// the derivation is testable and pure.
//
// An API key is identified by its digest. Without one the session uses the
// host's own login, identified by its login slot (the harness config home it
// reads the login from): the same slot on the same host is the same login.
// A harness this package does not know returns the zero Credential.
func CredentialFor(harness string, env map[string]string, getenv func(string) string, home string) Credential {
	names, ok := apiKeyEnv[harness]
	if !ok {
		return Credential{}
	}
	for _, name := range names {
		if v := strings.TrimSpace(env[name]); v != "" {
			return Credential{Kind: CredentialKindAPIKey, Fingerprint: digest(harness, CredentialKindAPIKey, name, v)}
		}
	}
	slot := ""
	switch harness {
	case HarnessCodex:
		// The host login source is the operator's CODEX_HOME, never the
		// session's private home, which the adapter sets on the child only.
		if getenv != nil {
			slot = strings.TrimSpace(getenv("CODEX_HOME"))
		}
		if slot == "" && home != "" {
			slot = filepath.Join(home, ".codex")
		}
	case HarnessClaude:
		slot = strings.TrimSpace(env["CLAUDE_CONFIG_DIR"])
		if slot == "" && getenv != nil {
			slot = strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR"))
		}
		if slot == "" && home != "" {
			slot = filepath.Join(home, ".claude")
		}
	}
	if slot == "" {
		return Credential{}
	}
	return Credential{Kind: CredentialKindHostLogin, Fingerprint: digest(harness, CredentialKindHostLogin, filepath.Clean(slot))}
}

// fingerprintSalt and fingerprintIterations make the fingerprint a
// deliberately slow, deterministic key derivation: two sessions on one host
// compare equal, and a recorded fingerprint does not cheaply confirm a
// guessed key.
const (
	fingerprintSalt       = "donmai-conversation-credential-v1"
	fingerprintIterations = 100_000
)

func digest(parts ...string) string {
	key, err := pbkdf2.Key(sha256.New, strings.Join(parts, "\x00"), []byte(fingerprintSalt), fingerprintIterations, 16)
	if err != nil {
		return ""
	}
	return hex.EncodeToString(key)
}

// Capture is what a runner reports about its session's harness
// conversation. It carries locations and identifiers only, never
// conversation bytes or credential values.
type Capture struct {
	Harness string `json:"harness"`
	// AdapterVersion is the session's tool/lifecycle profile id (the
	// capability matrix's adapter version), when the runner selected one.
	AdapterVersion string `json:"adapterVersion,omitempty"`
	ConversationID string `json:"conversationId"`
	StateKind      string `json:"stateKind"`
	// StatePath is the absolute state location named by StateKind.
	StatePath string `json:"statePath"`
	// CredentialFiles are absolute paths inside StatePath the adapter
	// declares as credentials. They are deleted when the session ends and
	// never copied into retention.
	CredentialFiles []string   `json:"credentialFiles,omitempty"`
	Cwd             string     `json:"cwd,omitempty"`
	Repository      string     `json:"repository,omitempty"`
	Branch          string     `json:"branch,omitempty"`
	Credential      Credential `json:"credential"`
	// HarnessPID is the harness process id, the evidence a host uses to
	// prove the harness dead when the session never recorded an end.
	HarnessPID int `json:"harnessPid,omitempty"`
	// ResumedFrom names the predecessor session when this session resumed
	// a retained conversation natively.
	ResumedFrom string `json:"resumedFrom,omitempty"`
	// ResumeReasons explains why a session launched as a native successor
	// is not one: harness_resume_unconfirmed when the harness did not
	// confirm the resume after start. Empty for a confirmed resume and for
	// a session that never asked for one.
	ResumeReasons []Reason `json:"resumeReasons,omitempty"`
}

// Validate refuses a capture that could not drive a later resume or that
// would let a caller point retention at an arbitrary location.
func (c Capture) Validate() error {
	switch {
	case c.Harness == "":
		return errors.New("conversation capture: harness is required")
	case c.ConversationID == "" || strings.ContainsAny(c.ConversationID, `/\`) || strings.Contains(c.ConversationID, ".."):
		return errors.New("conversation capture: conversation id is missing or not a plain identifier")
	case c.StateKind != StateKindCodexHome && c.StateKind != StateKindClaudeConfig:
		return fmt.Errorf("conversation capture: unknown state kind %q", c.StateKind)
	case !filepath.IsAbs(c.StatePath):
		return errors.New("conversation capture: state path must be absolute")
	}
	// The host deletes declared credential files at the end, so the set is
	// closed: only the per-session files a private codex home carries, as
	// direct children of it. A claude config dir is the operator's own
	// login home and declares none.
	for _, f := range c.CredentialFiles {
		if c.StateKind != StateKindCodexHome || !within(c.StatePath, f) ||
			filepath.Dir(filepath.Clean(f)) != filepath.Clean(c.StatePath) || !codexCredentialFiles[filepath.Base(f)] {
			return fmt.Errorf("conversation capture: %q is not a deletable per-session credential file", f)
		}
	}
	return nil
}

// codexCredentialFiles are the per-session credential files a private codex
// home carries: the host login link and the MCP gateway fallback bearer.
var codexCredentialFiles = map[string]bool{"auth.json": true, "mcp-gateway-fallback-bearer": true}

// within reports whether path is strictly inside root.
func within(root, path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// End statuses.
const (
	EndStatusEnded  = "ended"
	EndStatusFailed = "failed"
)

// Record is the durable per-session conversation record a host keeps.
type Record struct {
	SessionID string `json:"sessionId"`
	Capture
	CapturedAt time.Time `json:"capturedAt"`
	// EndedAt is set when the session ended, or when the host closed it as
	// failed on proof that its harness process is dead.
	EndedAt   *time.Time `json:"endedAt,omitempty"`
	EndStatus string     `json:"endStatus,omitempty"`
	EndReason string     `json:"endReason,omitempty"`
	// Retained reports whether a retained copy of the conversation exists
	// under the host's retention directory; RetainedFiles counts its files.
	Retained      bool       `json:"retained"`
	RetainedFiles int        `json:"retainedFiles,omitempty"`
	RetainUntil   *time.Time `json:"retainUntil,omitempty"`
	// CredentialsDeleted lists the declared credential files removed at
	// the end.
	CredentialsDeleted []string `json:"credentialsDeleted,omitempty"`
}

// Ended reports whether the record carries an end.
func (r Record) Ended() bool { return r.EndedAt != nil }

// Expired reports whether the record's retention passed at now.
func (r Record) Expired(now time.Time) bool {
	return r.RetainUntil != nil && !now.Before(*r.RetainUntil)
}
