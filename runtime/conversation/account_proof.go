package conversation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
)

// AccountProofStatus classifies historical account verification for a
// private daemon-owned Codex home.
type AccountProofStatus string

// Historical account proof outcomes for private daemon-owned Codex homes.
const (
	AccountProofVerified  AccountProofStatus = "verified"
	AccountProofMissing   AccountProofStatus = "missing"
	AccountProofUntrusted AccountProofStatus = "untrusted"
	AccountProofConflict  AccountProofStatus = "conflict"
)

// AccountProof is the verified historical account evidence read from a
// private daemon-owned Codex home.
type AccountProof struct {
	Credential Credential
	Status     AccountProofStatus
	Source     string
	Err        error
}

// VerifyPrivateCodexHomeCredential validates ownership and permissions on a
// private Codex home (`donmai-codex-home-*`) and reads historical account
// evidence from its owner-validated `donmai-account.json` marker and/or its
// per-session `auth.json` login link.
//
// Symlinks, group/world-accessible directories or files, cross-uid files,
// malformed markers, and conflicting accounts between marker and auth.json
// are all rejected. Ambient operator logins are never consulted directly.
// Note that when `donmai-account.json` is absent, a private home's `auth.json`
// may be a hard link to the host login file (matching pre-existing
// StateCredential behavior).
func VerifyPrivateCodexHomeCredential(home string) AccountProof {
	if !filepath.IsAbs(home) || hasPathTraversal(home) {
		return AccountProof{
			Status: AccountProofUntrusted,
			Err:    errors.New("conversation: private codex home path must be absolute without traversal"),
		}
	}
	cleanHome := filepath.Clean(home)
	if !strings.HasPrefix(filepath.Base(cleanHome), PrivateCodexHomePrefix) {
		return AccountProof{
			Status: AccountProofUntrusted,
			Err:    errors.New("conversation: directory is not a daemon-owned private codex home"),
		}
	}

	var hasMarker bool
	var markerCred Credential
	markerData, err := readOwnedFileInDir(cleanHome, AccountRecordFile, maxLoginFileBytes)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// Marker absent; check auth.json below.
	case err != nil:
		return AccountProof{
			Status: AccountProofUntrusted,
			Err:    fmt.Errorf("conversation: untrusted account marker: %w", err),
		}
	default:
		var parsed Credential
		if jerr := json.Unmarshal(markerData, &parsed); jerr != nil || !parsed.Known() ||
			(parsed.Kind != CredentialKindHostLogin && parsed.Kind != CredentialKindAPIKey) {
			return AccountProof{
				Status: AccountProofUntrusted,
				Err:    errors.New("conversation: malformed account marker"),
			}
		}
		hasMarker = true
		markerCred = parsed
	}

	var hasAuth bool
	var authCred Credential
	authData, err := readOwnedFileInDir(cleanHome, CodexLoginFile, maxLoginFileBytes)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// Login link absent.
	case err != nil:
		return AccountProof{
			Status: AccountProofUntrusted,
			Err:    fmt.Errorf("conversation: untrusted private login link: %w", err),
		}
	default:
		if parsed := AccountCredential(HarnessCodex, authData); parsed.Known() {
			hasAuth = true
			authCred = parsed
		}
	}

	switch {
	case hasMarker && hasAuth:
		if markerCred != authCred {
			return AccountProof{
				Status: AccountProofConflict,
				Err:    errors.New("conversation: donmai-account.json and auth.json name conflicting accounts"),
			}
		}
		return AccountProof{
			Credential: markerCred,
			Status:     AccountProofVerified,
			Source:     "account_marker",
		}
	case hasMarker:
		return AccountProof{
			Credential: markerCred,
			Status:     AccountProofVerified,
			Source:     "account_marker",
		}
	case hasAuth:
		return AccountProof{
			Credential: authCred,
			Status:     AccountProofVerified,
			Source:     "private_login_link",
		}
	default:
		return AccountProof{
			Status: AccountProofMissing,
		}
	}
}
