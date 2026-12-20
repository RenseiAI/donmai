package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// UpdateCDNBase is the default base URL for the CDN that hosts release
// manifests and binaries. The OSS donmai binary ships with NO default CDN —
// auto-update is opt-in and only runs when the operator configures a CDN base
// (via UpdaterOptions.CDNBase). When unset, auto-update is disabled rather than
// pointing at any vendor's infrastructure.
//
// It is a var (not a const) so a downstream build can set a default origin at
// link time without forking the source, e.g.:
// go build -ldflags "-X github.com/RenseiAI/donmai/daemon.UpdateCDNBase=<origin>"
// The OSS binary leaves it empty; an explicitly configured autoUpdate.cdnBase
// always takes precedence (see effectiveUpdateCDNBase).
var UpdateCDNBase = ""

// effectiveUpdateCDNBase resolves the update source the production updater
// checks: the operator-configured autoUpdate.cdnBase when set, otherwise the
// compiled default (empty in OSS builds, so auto-update stays disabled until
// the operator opts in). Empty means no source is configured.
func effectiveUpdateCDNBase(cfg AutoUpdateConfig) string {
	if strings.TrimSpace(cfg.CDNBase) != "" {
		return strings.TrimSpace(cfg.CDNBase)
	}
	return strings.TrimSpace(UpdateCDNBase)
}

// VersionManifest is the schema of <channel>/latest.json.
type VersionManifest struct {
	Version    string `json:"version"`
	SHA256     string `json:"sha256"`
	ReleasedAt string `json:"releasedAt"`
}

// UpdateResult describes the outcome of a runUpdate call.
type UpdateResult struct {
	Updated bool   `json:"updated"`
	Version string `json:"version"`
	Reason  string `json:"reason"`
}

// BinaryVerifier is a narrow signature-verification interface.
// contentHash is the lowercase hex SHA-256 of the downloaded binary;
// signatureValue is the raw content of the sibling signature artifact
// (`<binary>.sigstore` — a sigstore bundle JSON for the production
// verifier, see auto_update_verifier.go). The default production verifier
// is sigstore bundle-mode when autoUpdate.signers is configured, and
// fail-closed (refuses every swap) otherwise. Tests can inject their own.
type BinaryVerifier interface {
	Verify(ctx context.Context, contentHash, signatureValue string) (valid bool, reason string)
}

// UpdaterOptions configure an Updater.
type UpdaterOptions struct {
	CurrentVersion    string
	CurrentBinaryPath string
	Config            AutoUpdateConfig

	// HTTPClient is the client used to fetch the manifest, binary, and
	// signature. Defaults to a 60s-timeout client.
	HTTPClient *http.Client
	// Verifier is the binary-signature verifier. Defaults to the sigstore
	// bundle verifier when Config.Signers is set, and to a fail-closed
	// verifier that refuses every swap otherwise (production-safe — no
	// unsigned swaps, ever).
	Verifier BinaryVerifier
	// SkipExit, when true, prevents the swap step from calling os.Exit. Used
	// by tests and by callers that want to handle the restart explicitly.
	SkipExit bool
	// ExitFn allows tests to inject a fake exit. Called only when SkipExit
	// is false. Defaults to os.Exit.
	ExitFn func(int)
	// CDNBase overrides UpdateCDNBase (test injection).
	CDNBase string
	// PlatformSuffix overrides the auto-detected suffix (test injection).
	PlatformSuffix string
	// TargetVersion optionally pins a specific release version to install
	// (including a rollback to a version older than CurrentVersion). When set,
	// CheckForUpdate requires the manifest to advertise this version.
	TargetVersion string
	// AllowRollback permits installing a manifest release older than
	// CurrentVersion (as long as it differs from CurrentVersion and passes the
	// headless session adoption guard).
	AllowRollback bool
	// LiveHeadlessSessions returns the session IDs of live headless sessions
	// currently running on this host. When non-empty, updates or rollbacks to
	// releases older than MinHeadlessSessionAdoptionVersion are refused unless
	// RollbackOverride explicitly authorizes and names every live session.
	LiveHeadlessSessions func() []string
	// RollbackOverride carries the explicit override flag and named session IDs
	// required to permit installing a release older than
	// MinHeadlessSessionAdoptionVersion while live headless sessions exist.
	RollbackOverride HeadlessRollbackOverride
	// Logger receives structured override warnings. Defaults to slog.Default().
	Logger *slog.Logger
}

// Updater runs the full update flow: check → fetch → verify → swap → restart.
type Updater struct {
	opts UpdaterOptions
}

// NewUpdater returns an Updater with sane defaults.
func NewUpdater(opts UpdaterOptions) *Updater {
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 60 * time.Second}
	}
	if opts.Verifier == nil {
		opts.Verifier = newAutoUpdateVerifier(opts.Config)
	}
	if opts.ExitFn == nil {
		opts.ExitFn = os.Exit
	}
	if opts.CDNBase == "" {
		opts.CDNBase = UpdateCDNBase // empty by default → auto-update disabled (see CheckForUpdate)
	}
	if opts.PlatformSuffix == "" {
		opts.PlatformSuffix = ResolvePlatformSuffix()
	}
	if opts.CurrentBinaryPath == "" {
		if exe, err := os.Executable(); err == nil {
			if resolved, err := filepath.EvalSymlinks(exe); err == nil {
				exe = resolved
			}
			opts.CurrentBinaryPath = exe
		}
	}
	return &Updater{opts: opts}
}

// ResolvePlatformSuffix returns "<arch>-<os>" suitable for the CDN binary
// filename, e.g. "arm64-darwin", "amd64-linux".
func ResolvePlatformSuffix() string {
	return fmt.Sprintf("%s-%s", goArchToNode(runtime.GOARCH), runtime.GOOS)
}

// goArchToNode converts Go's GOARCH naming to the Node-style suffix used by
// the CDN. For now we map amd64 → amd64 (matches CDN naming) but keep the
// hook for future divergences.
func goArchToNode(goarch string) string {
	return goarch
}

// BuildManifestURL returns the manifest URL for a channel.
func (u *Updater) BuildManifestURL(channel UpdateChannel) string {
	return fmt.Sprintf("%s/%s/latest.json", strings.TrimRight(u.opts.CDNBase, "/"), channel)
}

// BuildBinaryURL returns the binary URL for a channel/version.
func (u *Updater) BuildBinaryURL(channel UpdateChannel, version string) string {
	return fmt.Sprintf("%s/%s/%s/donmai-daemon-%s",
		strings.TrimRight(u.opts.CDNBase, "/"), channel, version, u.opts.PlatformSuffix)
}

// BuildSignatureURL returns the signature-artifact URL for a binary URL.
// The artifact is a sigstore bundle JSON published as a sibling of the
// binary — same `<path>.sigstore` convention as kit manifests
// (kit_trust.go).
func (u *Updater) BuildSignatureURL(binURL string) string {
	return binURL + ".sigstore"
}

// CheckForUpdate fetches the version manifest and returns it when an
// actionable target release is available. By default only a strictly newer
// version is returned; when AllowRollback or TargetVersion is set, an older
// release differing from CurrentVersion is also returned so rollback flows can
// proceed through signature verification and the headless-adoption guard.
// Returns (nil, nil) when up-to-date.
func (u *Updater) CheckForUpdate(ctx context.Context) (*VersionManifest, error) {
	if strings.TrimSpace(u.opts.CDNBase) == "" {
		// No CDN configured — auto-update is opt-in and disabled. The OSS
		// binary must not dial any vendor default; return up-to-date.
		return nil, nil
	}
	url := u.BuildManifestURL(u.opts.Config.Channel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", "rensei-daemon/"+u.opts.CurrentVersion)
	res, err := u.opts.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 400 {
		return nil, fmt.Errorf("manifest HTTP %d", res.StatusCode)
	}
	var m VersionManifest
	if err := json.NewDecoder(res.Body).Decode(&m); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	if m.Version == "" {
		return nil, errors.New("malformed manifest: missing version")
	}
	if target := strings.TrimSpace(u.opts.TargetVersion); target != "" {
		if !sameVersion(m.Version, target) {
			return nil, fmt.Errorf("manifest version %q does not match requested target version %q", m.Version, target)
		}
		if sameVersion(m.Version, u.opts.CurrentVersion) {
			return nil, nil
		}
		return &m, nil
	}
	if u.opts.AllowRollback {
		if sameVersion(m.Version, u.opts.CurrentVersion) {
			return nil, nil
		}
		return &m, nil
	}
	if !IsNewerVersion(m.Version, u.opts.CurrentVersion) {
		return nil, nil
	}
	return &m, nil
}

func (u *Updater) liveHeadlessSessions() []string {
	if u.opts.LiveHeadlessSessions == nil {
		return nil
	}
	return u.opts.LiveHeadlessSessions()
}

// RunUpdate executes the complete update flow. When successful and SkipExit
// is false, it calls ExitFn(ExitCodeRestart) and does not return.
//
//nolint:gocyclo // The flow is intentionally linear and each step is a guard.
func (u *Updater) RunUpdate(ctx context.Context) (*UpdateResult, error) {
	if target := strings.TrimSpace(u.opts.TargetVersion); target != "" {
		if err := checkHeadlessRollbackGuard(target, u.liveHeadlessSessions(), u.opts.RollbackOverride, u.opts.Logger, false); err != nil {
			return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "rollback-guard-refused: " + err.Error()}, err
		}
	}
	manifest, err := u.CheckForUpdate(ctx)
	if err != nil {
		return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "version-check-failed: " + err.Error()}, err
	}
	if manifest == nil {
		return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "already-up-to-date"}, nil
	}
	if err := checkHeadlessRollbackGuard(manifest.Version, u.liveHeadlessSessions(), u.opts.RollbackOverride, u.opts.Logger, true); err != nil {
		return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "rollback-guard-refused: " + err.Error()}, err
	}

	binURL := u.BuildBinaryURL(u.opts.Config.Channel, manifest.Version)
	sigURL := u.BuildSignatureURL(binURL)

	tmpBin, err := u.downloadToTemp(ctx, binURL, manifest.Version)
	if err != nil {
		return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "download-failed: " + err.Error()}, err
	}
	defer func() { _ = os.Remove(tmpBin) }() // best-effort cleanup; rename below replaces it.

	signature, err := u.downloadString(ctx, sigURL)
	if err != nil {
		return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "sig-download-failed: " + err.Error()}, err
	}

	hash, err := sha256OfFile(tmpBin)
	if err != nil {
		return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "hash-failed: " + err.Error()}, err
	}

	// Integrity check: verify the downloaded binary matches the SHA256
	// declared in the manifest before proceeding to any swap. This is
	// defense-in-depth independent of the signature stage below and guards
	// against a corrupted or truncated download. An empty manifest SHA256
	// is also rejected so that a manifest that omits the field cannot
	// bypass this check.
	if manifest.SHA256 == "" {
		return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "checksum-missing: manifest SHA256 is empty; refusing swap"}, errors.New("manifest SHA256 is empty")
	}
	if hash != manifest.SHA256 {
		return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "checksum-mismatch: downloaded binary SHA256 does not match manifest"}, fmt.Errorf("SHA256 mismatch: got %s, manifest declared %s", hash, manifest.SHA256)
	}

	valid, reason := u.opts.Verifier.Verify(ctx, hash, signature)
	if !valid {
		return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "sig-rejected: " + reason}, nil
	}

	// Consent bounds the swap itself, not just admission: the host-upgrade
	// execution context expires at the request deadline, and verification
	// can cross it. Check cancellation after verification and before any
	// irreversible filesystem change so an expired request never replaces
	// the binary and then reports a refusal.
	if err := ctx.Err(); err != nil {
		return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "update-cancelled: " + err.Error()}, err
	}
	// Re-check the headless adoption guard right before the irreversible binary
	// swap so a live headless session that started while the binary downloaded
	// cannot be stranded. Override logging already ran at pre-download admission.
	if err := checkHeadlessRollbackGuard(manifest.Version, u.liveHeadlessSessions(), u.opts.RollbackOverride, u.opts.Logger, false); err != nil {
		return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "rollback-guard-refused: " + err.Error()}, err
	}

	if u.opts.CurrentBinaryPath == "" {
		return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "no current-binary-path"}, errors.New("currentBinaryPath unresolved")
	}

	if err := os.Chmod(tmpBin, 0o755); err != nil { //nolint:gosec
		return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "chmod-failed: " + err.Error()}, err
	}
	if err := os.Rename(tmpBin, u.opts.CurrentBinaryPath); err != nil {
		return &UpdateResult{Updated: false, Version: u.opts.CurrentVersion, Reason: "swap-failed: " + err.Error()}, err
	}

	result := &UpdateResult{Updated: true, Version: manifest.Version, Reason: "update-applied"}
	if !u.opts.SkipExit {
		u.opts.ExitFn(ExitCodeRestart)
	}
	return result, nil
}

func (u *Updater) downloadToTemp(ctx context.Context, url, version string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", "rensei-daemon/"+u.opts.CurrentVersion)
	res, err := u.opts.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch binary: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 400 {
		return "", fmt.Errorf("binary HTTP %d", res.StatusCode)
	}
	tmp := filepath.Join(os.TempDir(), fmt.Sprintf("rensei-daemon-%s-%s-%d.tmp", u.opts.PlatformSuffix, version, time.Now().UnixNano()))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec
	if err != nil {
		return "", fmt.Errorf("open temp: %w", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := io.Copy(f, res.Body); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("write temp: %w", err)
	}
	return tmp, nil
}

func (u *Updater) downloadString(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", "rensei-daemon/"+u.opts.CurrentVersion)
	res, err := u.opts.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(body)), nil
}

func sha256OfFile(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// IsNewerVersion returns true if candidate is strictly newer than current
// according to semver-prefix comparison. Falls back to lexicographic compare
// if either string is not a parseable semver prefix.
func IsNewerVersion(candidate, current string) bool {
	if candidate == current {
		return false
	}
	cv, ok1 := parseSemver(candidate)
	cr, ok2 := parseSemver(current)
	if !ok1 || !ok2 {
		return candidate > current
	}
	for i := 0; i < 3; i++ {
		if cv[i] > cr[i] {
			return true
		}
		if cv[i] < cr[i] {
			return false
		}
	}
	return false
}

var semverRE = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)`)

func parseSemver(v string) ([3]int, bool) {
	m := semverRE.FindStringSubmatch(v)
	if m == nil {
		return [3]int{}, false
	}
	out := [3]int{}
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}
