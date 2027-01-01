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
	"maps"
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
// API key or of the login's account identity (PBKDF2-SHA-256), truncated.
// A host-login fingerprint is the account identity, never the login path.
type Credential struct {
	Kind        string `json:"kind,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

// Known reports whether c names a credential at all.
func (c Credential) Known() bool { return c.Kind != "" && c.Fingerprint != "" }

// apiKeyEnv lists, per harness, the environment names whose value is the
// credential the harness authenticates with. Several active names leave the account unknown.
var apiKeyEnv = map[string][]string{
	HarnessCodex:  {"CODEX_API_KEY", "OPENAI_API_KEY"},
	HarnessClaude: {"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"},
}

// HasBlockedCredential reports whether a session supplies a harness credential
// that cannot be inferred from the inherited worker environment.
func HasBlockedCredential(harness string, env map[string]string, blocked func(string) bool) bool {
	for _, name := range apiKeyEnv[harness] {
		if env[name] != "" && blocked(name) {
			return true
		}
	}
	return false
}

// HasOwnCredential reports whether a session supplies any credential for its
// harness, including a Codex access token, which names no account.
func HasOwnCredential(harness string, env map[string]string) bool {
	return HasBlockedCredential(harness, env, func(string) bool { return true }) ||
		harness == HarnessCodex && strings.TrimSpace(env["CODEX_ACCESS_TOKEN"]) != ""
}

// CredentialEnv returns the session environment for credential lookup.
// Claude's applyAuthMode strips Anthropic overrides for host logins but
// preserves CLAUDE_CONFIG_DIR and CLAUDE_CODE_OAUTH_TOKEN. Codex passes
// session keys through even when it links the host login into its home.
// Only explicit host-login modes justify ignoring a declared credential.
// Treat the result as read-only since it may be the original map.
func CredentialEnv(harness, authMode string, env map[string]string) map[string]string {
	if harness != HarnessClaude || (authMode != "host-session" && authMode != "local") {
		return env
	}
	filtered := maps.Clone(env)
	delete(filtered, "ANTHROPIC_API_KEY")
	delete(filtered, "ANTHROPIC_AUTH_TOKEN")
	return filtered
}

// CredentialFor derives the credential identity of a session of harness
// running with the session environment env. getenv reads the process
// environment and home is the user's home directory; both are parameters so
// the derivation is testable.
//
// An API key is identified by its digest. Without one the session uses the
// host's own login, identified by the ACCOUNT that login holds — read from
// the harness's login file (codex: <CODEX_HOME or ~/.codex>/auth.json;
// Claude: <CLAUDE_CONFIG_DIR>/.claude.json, else ~/.claude.json) — never
// by the login folder's path: one folder logged into another account is
// another credential. Unknown when the login file names no account, and
// for a harness this package does not know.
func CredentialFor(harness string, env map[string]string, getenv func(string) string, home string) Credential {
	names, ok := apiKeyEnv[harness]
	if !ok {
		return Credential{}
	}
	var key string
	for _, name := range names {
		if strings.TrimSpace(env[name]) != "" {
			if key != "" {
				return Credential{}
			}
			key = name
		}
	}
	if key != "" {
		return KeyCredential(harness, key, env[key])
	}
	return LoginFileCredential(harness, hostLoginFile(harness, env, getenv, home))
}

// KeyCredential fingerprints the single credential selected by a harness.
func KeyCredential(harness, name, value string) Credential {
	if strings.TrimSpace(value) == "" {
		return Credential{}
	}
	return Credential{Kind: CredentialKindAPIKey, Fingerprint: digest(harness, CredentialKindAPIKey, name, value)}
}

// hostLoginFile is where the host's own login for harness records its
// account.
func hostLoginFile(harness string, env map[string]string, getenv func(string) string, home string) string {
	lookup := func(name string) string {
		if v := strings.TrimSpace(env[name]); v != "" {
			return v
		}
		if getenv != nil {
			return strings.TrimSpace(getenv(name))
		}
		return ""
	}
	switch harness {
	case HarnessCodex:
		// The host login source is the operator's CODEX_HOME, never the
		// session's private home, which the adapter sets on the child only.
		slot := ""
		if getenv != nil {
			slot = strings.TrimSpace(getenv("CODEX_HOME"))
		}
		if slot == "" && home != "" {
			slot = filepath.Join(home, ".codex")
		}
		if slot != "" {
			return filepath.Join(slot, CodexLoginFile)
		}
	case HarnessClaude:
		if dir := lookup("CLAUDE_CONFIG_DIR"); dir != "" {
			return filepath.Join(dir, claudeAccountFile)
		}
		if home != "" {
			return filepath.Join(home, claudeAccountFile)
		}
	}
	return ""
}

// SessionCredential is the credential identity a capture records: an API
// key the session runs with, else the account in the login file inside the
// session's own state location (a private codex home's auth.json), else
// the host's login account.
func SessionCredential(c Capture, env map[string]string, getenv func(string) string, home string) Credential {
	names := apiKeyEnv[c.Harness]
	for _, name := range names {
		if strings.TrimSpace(env[name]) != "" {
			return CredentialFor(c.Harness, env, getenv, home)
		}
	}
	if cred := StateCredential(c); cred.Known() {
		return cred
	}
	return CredentialFor(c.Harness, env, getenv, home)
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

// LaunchCredentialVersion identifies the rule used by the reporting runner.
const LaunchCredentialVersion = 2

// Capture is what a runner reports about its session's harness
// conversation. It carries locations and identifiers only, never
// conversation bytes or credential values.
type Capture struct {
	LaunchCredentialVersion int       `json:"launchCredentialVersion,omitempty"`
	RunPublishedAt          time.Time `json:"runPublishedAt,omitzero"`
	// ResumeNotStarted is a control report, never a conversation record.
	ResumeNotStarted bool `json:"resumeNotStarted,omitempty"`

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
	OrganizationID  string     `json:"organizationId,omitempty"`
	Credential      Credential `json:"credential"`
	// CredentialUnverified prevents an ambiguous launch being reinterpreted as a file login.
	CredentialUnverified bool `json:"credentialUnverified,omitempty"`
	// HarnessPID is the harness process id, the evidence a host uses to
	// prove the harness dead when the session never recorded an end.
	HarnessPID int `json:"harnessPid,omitempty"`
	// HarnessStartedAt, HarnessStartTicks and HarnessBootID are the OS
	// start identity of HarnessPID, read while it ran: a later host proves
	// the harness dead when the pid is gone OR is now another process.
	HarnessStartedAt  int64  `json:"harnessStartedAt,omitempty"`
	HarnessStartTicks int64  `json:"harnessStartTicks,omitempty"`
	HarnessBootID     string `json:"harnessBootId,omitempty"`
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
	// SessionID is the storage key. OriginalSessionID stays with the run
	// when an open record moves to an archive key.
	OriginalSessionID string `json:"originalSessionId,omitempty"`
	ResolvedStatePath string `json:"resolvedStatePath,omitempty"`
	// RunPublicationAssumed marks a run whose worker sends no publication
	// time, so that the daemon recorded the one it knew.
	RunPublicationAssumed bool `json:"runPublicationAssumed,omitempty"`
	// RunRetention is missing while the setting cannot be read.
	RunRetention *time.Duration `json:"runRetention,omitempty"`
	// RunRetentionLost: a later launch replaced the setting before it was read.
	RunRetentionLost bool   `json:"runRetentionLost,omitempty"`
	SessionID        string `json:"sessionId"`
	Capture
	CapturedAt time.Time `json:"capturedAt"`
	// SupersededAt is when the next run was published, if this one was open then.
	SupersededAt time.Time `json:"supersededAt,omitzero"`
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
	// Earlier describes a copy in state/ that an earlier run made. Empty: a copy
	// there is this run's own. Absent: nobody can tell whose copy it is. On an
	// ended record it says that the turns of this run are missing from the copy.
	Earlier *EarlierCopy `json:"earlierCopy,omitempty"`
	// CredentialsDeleted lists the declared credential files removed at
	// the end.
	CredentialsDeleted []string `json:"credentialsDeleted,omitempty"`
}

// EarlierCopy is the deadline of an earlier run's copy and whose it is.
type EarlierCopy struct {
	Until time.Time `json:"until,omitzero"`
	// CopiedAt is the modification time of the copy's folder.
	CopiedAt       time.Time  `json:"copiedAt,omitzero"`
	Credential     Credential `json:"credential,omitzero"`
	OrganizationID string     `json:"organizationId,omitempty"`
}

// StateCapture uses the original target even after a parent link changes.
// Credential files validated at capture are direct children of that target.
func (r Record) StateCapture() Capture {
	c := r.Capture
	if r.ResolvedStatePath != "" && r.ResolvedStatePath != c.StatePath {
		c.StatePath = r.ResolvedStatePath
		c.CredentialFiles = nil
		for _, f := range r.CredentialFiles {
			if filepath.Dir(filepath.Clean(f)) == filepath.Clean(r.StatePath) && codexCredentialFiles[filepath.Base(f)] {
				c.CredentialFiles = append(c.CredentialFiles, filepath.Join(c.StatePath, filepath.Base(f)))
			}
		}
	}
	return c
}

// Evidence tells when a process of a session started, when it was seen ended
// and what it ran. What is not known stays zero and contradicts nothing.
type Evidence struct {
	Started, Observed time.Time
	ConversationID    string
}

// Owns reports whether evidence of the session was recorded for this run. The
// process of a later run started after the capture, or ended after that run
// was published.
func (r Record) Owns(e Evidence) bool {
	// Released versions kept the capture time of an open run for the next one.
	captured := !r.CapturedAt.Before(r.RunPublishedAt)
	return (!captured || !e.Started.After(r.CapturedAt)) &&
		(e.Observed.IsZero() || !e.Observed.Before(r.CapturedAt) && e.Observed.After(r.RunPublishedAt) &&
			(r.SupersededAt.IsZero() || e.Observed.Before(r.SupersededAt))) &&
		(e.ConversationID == "" || e.ConversationID == r.ConversationID)
}

// Ended reports whether the record carries an end.
func (r Record) Ended() bool { return r.EndedAt != nil }

// Expired reports whether the record's retention passed at now.
func (r Record) Expired(now time.Time) bool {
	return r.RetainUntil != nil && !now.Before(*r.RetainUntil)
}
