package conversation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// LaunchReceiptVersion is the current schema version of LaunchReceipt.
	LaunchReceiptVersion = 1
	// launchReceiptFileName is the per-session launch provenance file stored
	// beside record.json under <store root>/<session-id>/.
	launchReceiptFileName = "launch-receipt.json"
	// maxLaunchReceiptBytes bounds reads of launch-receipt.json.
	maxLaunchReceiptBytes = 64 << 10
)

var (
	// ErrLaunchReceiptCorrupt reports a launch-receipt.json file that exists on
	// disk but is malformed, oversized, or fails schema validation.
	ErrLaunchReceiptCorrupt = errors.New("conversation: corrupt launch receipt")
	// ErrLaunchReceiptUnreadable reports a launch receipt path that cannot be
	// safely read or written (for example a symlink, non-regular file, or I/O
	// permission failure).
	ErrLaunchReceiptUnreadable = errors.New("conversation: unreadable launch receipt")
)

// NormalizeHarness canonicalizes harness aliases at the conversation store
// boundary (for example "claude" -> "claude-code").
func NormalizeHarness(h string) string {
	switch normalized := strings.ToLower(strings.TrimSpace(h)); normalized {
	case "claude", HarnessClaude:
		return HarnessClaude
	case HarnessCodex:
		return HarnessCodex
	default:
		return normalized
	}
}

// LaunchLocator records non-secret harness state locations known or derivable
// at session launch so later orphan recovery can narrow its search without
// relying on ambient host state.
type LaunchLocator struct {
	// CodexHome is the absolute per-session CODEX_HOME when known at launch.
	CodexHome string `json:"codexHome,omitempty"`
	// ClaudeConfigDir is the absolute Claude config directory when known at launch.
	ClaudeConfigDir string `json:"claudeConfigDir,omitempty"`
	// ClaudeProjectDir is the encoded Claude project directory name derived
	// from the session's original working directory (ClaudeProjectDirName(cwd)).
	ClaudeProjectDir string `json:"claudeProjectDir,omitempty"`
}

// LaunchReceipt is the minimal, credential-free provenance persisted when a
// session launches. If record.json is later absent while the harness
// transcript survives, the receipt identifies the organization, harness,
// credential fingerprint, working directory, branch, and known state locator
// the session launched with. It never carries raw tokens, API keys, or login
// file contents.
type LaunchReceipt struct {
	Version                 int        `json:"version"`
	SessionID               string     `json:"sessionId"`
	PredecessorSessionID    string     `json:"predecessorSessionId,omitempty"`
	OrganizationID          string     `json:"organizationId,omitempty"`
	Harness                 string     `json:"harness"`
	LaunchCredentialVersion int        `json:"launchCredentialVersion,omitempty"`
	Credential              Credential `json:"credential,omitzero"`
	// OwnCredential marks a launch that did not run with a login anyone can
	// name: the session brought its own credential, or the daemon looked and
	// could not identify one. A login found later is then no proof.
	OwnCredential bool          `json:"ownCredential,omitempty"`
	Cwd           string        `json:"cwd,omitempty"`
	Branch        string        `json:"branch,omitempty"`
	Locator       LaunchLocator `json:"locator,omitzero"`
	LaunchedAt    time.Time     `json:"launchedAt"`
	RetentionDays *int          `json:"retentionDays,omitempty"`
}

// Expired reports whether a receipt without a conversation record has passed
// its retention window at now. When RetentionDays is set and non-zero, it
// overrides defaultRetention (a negative value keeps nothing past sweep).
func (r LaunchReceipt) Expired(now time.Time, defaultRetention time.Duration) bool {
	if r.LaunchedAt.IsZero() {
		return false
	}
	retention := defaultRetention
	if r.RetentionDays != nil && *r.RetentionDays != 0 {
		if *r.RetentionDays < 0 {
			retention = 0
		} else {
			retention = time.Duration(*r.RetentionDays) * 24 * time.Hour
		}
	}
	return !now.Before(r.LaunchedAt.Add(retention))
}

// LaunchReceiptPath returns the store path of sessionID's launch receipt.
func (s *Store) LaunchReceiptPath(sessionID string) (string, error) {
	dir, err := s.sessionDir(sessionID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, launchReceiptFileName), nil
}

// WriteLaunchReceipt validates, normalizes, and atomically persists receipt
// under <root>/<sessionID>/launch-receipt.json with mode 0600, refusing
// symlinks and invalid session identifiers.
func (s *Store) WriteLaunchReceipt(receipt LaunchReceipt) error {
	dir, err := s.sessionDir(receipt.SessionID)
	if err != nil {
		return err
	}
	prepared, err := prepareLaunchReceipt(receipt)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(prepared, "", "  ")
	if err != nil {
		return fmt.Errorf("conversation: encode launch receipt: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := checkNoSymlinkDir(s.root, false); err != nil {
		return err
	}
	if _, err := checkNoSymlinkDir(dir, false); err != nil {
		return err
	}
	target := filepath.Join(dir, launchReceiptFileName)
	if err := checkTargetRegularOrAbsent(target); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("conversation: create session dir: %w", err)
	}
	if _, err := checkNoSymlinkDir(dir, true); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".launch-receipt-*")
	if err != nil {
		return fmt.Errorf("conversation: create launch receipt temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := func() { _ = os.Remove(tmpPath) }
	if err := tmp.Chmod(fileMode); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return fmt.Errorf("conversation: chmod launch receipt: %w", err)
	}
	_, werr := tmp.Write(raw)
	serr := tmp.Sync()
	cerr := tmp.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		cleanupTmp()
		return fmt.Errorf("conversation: write launch receipt: %w", err)
	}
	if err := checkTargetRegularOrAbsent(target); err != nil {
		cleanupTmp()
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		cleanupTmp()
		return fmt.Errorf("conversation: publish launch receipt: %w", err)
	}
	return nil
}

// GetLaunchReceipt reads sessionID's launch receipt without mutating disk.
// Absent receipts return (LaunchReceipt{}, false, nil); symlink/I/O failures
// wrap ErrLaunchReceiptUnreadable; malformed or invalid receipts wrap
// ErrLaunchReceiptCorrupt.
func (s *Store) GetLaunchReceipt(sessionID string) (LaunchReceipt, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getLaunchReceiptLocked(sessionID)
}

func (s *Store) getLaunchReceiptLocked(sessionID string) (LaunchReceipt, bool, error) {
	dir, err := s.sessionDir(sessionID)
	if err != nil {
		return LaunchReceipt{}, false, err
	}
	rootExists, err := checkNoSymlinkDir(s.root, false)
	if err != nil || !rootExists {
		return LaunchReceipt{}, false, err
	}
	dirExists, err := checkNoSymlinkDir(dir, false)
	if err != nil || !dirExists {
		return LaunchReceipt{}, false, err
	}

	path := filepath.Join(dir, launchReceiptFileName)
	linfo, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return LaunchReceipt{}, false, nil
	}
	if err != nil {
		return LaunchReceipt{}, false, fmt.Errorf("%w: inspect launch receipt: %w", ErrLaunchReceiptUnreadable, err)
	}
	if !linfo.Mode().IsRegular() {
		return LaunchReceipt{}, false, fmt.Errorf("%w: launch receipt is not a regular file", ErrLaunchReceiptUnreadable)
	}

	f, err := os.Open(path) //nolint:gosec // G304: validated store root and session id, verified regular non-symlink above and via SameFile below.
	if err != nil {
		return LaunchReceipt{}, false, fmt.Errorf("%w: open launch receipt: %w", ErrLaunchReceiptUnreadable, err)
	}
	defer func() { _ = f.Close() }()

	finfo, err := f.Stat()
	if err != nil {
		return LaunchReceipt{}, false, fmt.Errorf("%w: stat launch receipt: %w", ErrLaunchReceiptUnreadable, err)
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		return LaunchReceipt{}, false, fmt.Errorf("%w: launch receipt changed during open", ErrLaunchReceiptUnreadable)
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxLaunchReceiptBytes+1))
	if err != nil {
		return LaunchReceipt{}, false, fmt.Errorf("%w: read launch receipt: %w", ErrLaunchReceiptUnreadable, err)
	}
	if len(raw) > maxLaunchReceiptBytes {
		return LaunchReceipt{}, false, fmt.Errorf("%w: launch receipt exceeds %d bytes", ErrLaunchReceiptCorrupt, maxLaunchReceiptBytes)
	}

	var receipt LaunchReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return LaunchReceipt{}, false, fmt.Errorf("%w: decode launch receipt: %w", ErrLaunchReceiptCorrupt, err)
	}
	receipt.Harness = NormalizeHarness(receipt.Harness)
	if err := validateLaunchReceipt(receipt, sessionID); err != nil {
		return LaunchReceipt{}, false, fmt.Errorf("%w: %w", ErrLaunchReceiptCorrupt, err)
	}
	if receipt.LaunchCredentialVersion != LaunchCredentialVersion {
		// Written under a rule that could name the wrong login.
		receipt.Credential = Credential{}
	}
	return receipt, true, nil
}

func prepareLaunchReceipt(in LaunchReceipt) (LaunchReceipt, error) {
	out := in
	if out.Version == 0 {
		out.Version = LaunchReceiptVersion
	}
	out.PredecessorSessionID = strings.TrimSpace(out.PredecessorSessionID)
	out.OrganizationID = strings.TrimSpace(out.OrganizationID)
	out.Harness = NormalizeHarness(out.Harness)
	out.Branch = strings.TrimSpace(out.Branch)
	out.Cwd = strings.TrimSpace(out.Cwd)
	if out.Cwd != "" {
		out.Cwd = filepath.Clean(out.Cwd)
	}
	out.Locator.CodexHome = strings.TrimSpace(out.Locator.CodexHome)
	if out.Locator.CodexHome != "" {
		out.Locator.CodexHome = filepath.Clean(out.Locator.CodexHome)
	}
	out.Locator.ClaudeConfigDir = strings.TrimSpace(out.Locator.ClaudeConfigDir)
	if out.Locator.ClaudeConfigDir != "" {
		out.Locator.ClaudeConfigDir = filepath.Clean(out.Locator.ClaudeConfigDir)
	}
	out.Locator.ClaudeProjectDir = strings.TrimSpace(out.Locator.ClaudeProjectDir)
	if out.Harness == HarnessClaude && out.Cwd != "" && filepath.IsAbs(out.Cwd) && out.Locator.ClaudeProjectDir == "" {
		out.Locator.ClaudeProjectDir = ClaudeProjectDirName(out.Cwd)
	}
	if out.LaunchedAt.IsZero() {
		out.LaunchedAt = time.Now().UTC()
	} else {
		out.LaunchedAt = out.LaunchedAt.UTC()
	}
	if in.RetentionDays != nil {
		days := *in.RetentionDays
		out.RetentionDays = &days
	}
	if err := validateLaunchReceipt(out, out.SessionID); err != nil {
		return LaunchReceipt{}, err
	}
	return out, nil
}

func validateLaunchReceipt(r LaunchReceipt, expectedSessionID string) error {
	switch {
	case r.Version != LaunchReceiptVersion:
		return fmt.Errorf("unsupported version %d", r.Version)
	case r.SessionID == "" || r.SessionID != expectedSessionID:
		return errors.New("session id is missing or mismatched")
	case r.Harness == "":
		return errors.New("harness is required")
	case r.LaunchedAt.IsZero():
		return errors.New("launchedAt is required")
	}
	if r.PredecessorSessionID != "" && (!sessionIDPattern.MatchString(r.PredecessorSessionID) || strings.Contains(r.PredecessorSessionID, "..")) {
		return errors.New("predecessorSessionId is invalid")
	}
	if r.Credential.Kind != "" || r.Credential.Fingerprint != "" {
		if !r.Credential.Known() {
			return errors.New("credential must include both kind and fingerprint")
		}
		if r.Credential.Kind != CredentialKindAPIKey && r.Credential.Kind != CredentialKindHostLogin {
			return fmt.Errorf("unknown credential kind %q", r.Credential.Kind)
		}
	}
	if r.Cwd != "" && !filepath.IsAbs(r.Cwd) {
		return errors.New("cwd must be absolute")
	}
	if r.Locator.CodexHome != "" && !filepath.IsAbs(r.Locator.CodexHome) {
		return errors.New("codexHome must be absolute")
	}
	if r.Locator.ClaudeConfigDir != "" && !filepath.IsAbs(r.Locator.ClaudeConfigDir) {
		return errors.New("claudeConfigDir must be absolute")
	}
	if r.Locator.ClaudeProjectDir != "" &&
		(strings.ContainsAny(r.Locator.ClaudeProjectDir, `/\`) || strings.Contains(r.Locator.ClaudeProjectDir, "..")) {
		return errors.New("claudeProjectDir must be a single path segment")
	}
	return nil
}

func checkNoSymlinkDir(path string, mustExist bool) (bool, error) {
	cleaned := filepath.Clean(path)
	info, err := os.Lstat(cleaned)
	if errors.Is(err, fs.ErrNotExist) {
		if mustExist {
			return false, fmt.Errorf("%w: directory %s does not exist", ErrLaunchReceiptUnreadable, filepath.Base(cleaned))
		}
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: inspect %s: %w", ErrLaunchReceiptUnreadable, filepath.Base(cleaned), err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: refusing symlink directory %s", ErrLaunchReceiptUnreadable, filepath.Base(cleaned))
	}
	if !info.IsDir() {
		return false, fmt.Errorf("%w: %s is not a directory", ErrLaunchReceiptUnreadable, filepath.Base(cleaned))
	}
	return true, nil
}

func checkTargetRegularOrAbsent(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: inspect launch receipt: %w", ErrLaunchReceiptUnreadable, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: refusing non-regular launch receipt target", ErrLaunchReceiptUnreadable)
	}
	return nil
}
