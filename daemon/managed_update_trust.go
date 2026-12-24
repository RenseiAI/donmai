// Package daemon managed_update_trust.go — coordinator-managed update trust.
//
// An opted-in host lets its already configured coordinator rotate the
// binary-verification trust (signer allowlist + sigstore trust root) over
// the heartbeat channel. The managed pair is a REPLACEMENT for the local
// autoUpdate.signers/trustRootPath, never a union with built-in trust.
//
// Wire: heartbeatResponseBody.managedUpdateTrust carries a
// ManagedUpdateTrustProjection {digest, signers, trustRoot}. trustRoot is
// the public trust-root JSON bytes base64-encoded; no filesystem paths or
// private keys cross the channel. digest is the hex SHA-256 over the
// canonical signer encoding plus the raw root bytes (see
// computeManagedUpdateTrustDigest); repeated delivery of the same digest
// is a no-op.
//
// Validation uses the production parser and the production identity
// policy builder (root.NewTrustedRootFromJSON,
// buildUpdateIdentityPolicies) before any active trust changes. The
// complete policy persists atomically in the daemon's managed config area
// (a single JSON file beside daemon.yaml written via temp + rename with
// directory fsync); the daemon selects the location, callers never choose
// filesystem destinations. The updater sees either the complete old pair
// or the complete new pair — including after restart — because readers
// hold managedTrustMu while swapping/deriving the verifier and the
// restarter reloads the persisted file before verifying.
//
// States (see PR body transition table):
//
//	unmanaged (opt-out) ignores projections, keeps local behavior;
//	opted-in + valid -> active policy;
//	same digest -> unchanged (no-op);
//	invalid/unavailable/write failure -> updates refused (fail-closed)
//	  with the prior persisted policy retained;
//	next valid policy -> active.
package daemon

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
)

// Managed trust bounds. Oversized projections refuse without a swap.
const (
	maxManagedUpdateTrustSigners   = 16
	maxManagedUpdateTrustRootBytes = 512 * 1024
	// Base64 inflates raw bytes by ~4/3; cap the encoded form with margin.
	maxManagedUpdateTrustRootEncoded = 768 * 1024
)

// managedUpdateTrustFileName is the daemon-selected persistence location
// for the managed policy, beside daemon.yaml. Callers never choose it.
const managedUpdateTrustFileName = "managed-update-trust.json"

// ManagedUpdateTrustProjection is the heartbeat wire shape for a managed
// trust rotation. Nil (field absent) means unconfigured: leave local
// policy unchanged. Non-nil with Unavailable means the coordinator has no
// managed opinion right now: opted-in hosts block managed updates until a
// valid projection arrives. Otherwise Digest/Signers/TrustRoot carry the
// complete replacement pair.
type ManagedUpdateTrustProjection struct {
	Digest string `json:"digest"`
	// Signers pins the replacement identities (exact issuer + subject
	// matching via buildUpdateIdentityPolicies, the same builder the
	// local auto-update verifier uses).
	Signers []UpdateSigner `json:"signers"`
	// TrustRoot is the public trust-root JSON bytes, base64-encoded.
	TrustRoot string `json:"trustRoot"`
	// Unavailable marks an explicit no-opinion projection. Distinct from
	// a nil (absent) projection, which leaves local policy unchanged.
	Unavailable bool `json:"unavailable,omitempty"`
}

// managedUpdateTrustPolicy is the persisted + in-memory active pair.
type managedUpdateTrustPolicy struct {
	Digest    string         `json:"digest"`
	Signers   []UpdateSigner `json:"signers"`
	TrustRoot string         `json:"trustRoot"`
	UpdatedAt string         `json:"updatedAt"`
}

// managedUpdateTrustOptedIn reports the explicit local opt-in for the
// already configured coordinator: managedTrust.enabled plus a configured
// coordinator URL. Opted-out hosts ignore remote projections entirely.
func managedUpdateTrustOptedIn(cfg *Config) bool {
	if cfg == nil {
		return false
	}
	if !cfg.AutoUpdate.ManagedTrust.Enabled {
		return false
	}
	return strings.TrimSpace(cfg.Orchestrator.URL) != ""
}

// applyManagedUpdateTrustHeartbeatOpts enables the new state-envelope
// transport for an explicitly opted-in host bound to its configured
// coordinator. It wires the observation callback that applies through the
// same atomic persist+apply as the legacy consumer, so the updater gate
// releases only on success. Opted-out hosts keep the exact legacy wire.
// An existing positive budget is preserved; otherwise a bounded default is
// supplied. When the daemon owns the lane (nil client meaning the generic
// OSS default), a deadline-bound client is supplied so the opted-in host
// enrolls through the shipped binary; an explicitly supplied client without
// a deadline still refuses enrollment (see managedUpdateTrustBudget).
func applyManagedUpdateTrustHeartbeatOpts(cfg *Config, opts *HeartbeatOptions, observe func(ManagedUpdateTrustObservation) error) {
	if !managedUpdateTrustOptedIn(cfg) {
		return
	}
	if opts == nil {
		return
	}
	opts.ManagedUpdateTrustEnabled = true
	if opts.ManagedUpdateTrustResponseBudgetBytes <= 0 {
		opts.ManagedUpdateTrustResponseBudgetBytes = 1 << 20
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}
	if observe != nil {
		opts.OnManagedUpdateTrustObservation = observe
	}
}

// managedUpdateTrustPath returns the daemon-selected persistence path for
// the managed policy. Empty when no config path is configured.
func managedUpdateTrustPath(configPath string) string {
	if strings.TrimSpace(configPath) == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(configPath), managedUpdateTrustFileName)
}

// computeManagedUpdateTrustDigest returns the hex SHA-256 over the
// canonical signer encoding plus the raw root bytes. The producer and the
// daemon must compute the same value; a mismatch refuses the projection.
func computeManagedUpdateTrustDigest(signers []UpdateSigner, rootBytes []byte) string {
	signersJSON, _ := json.Marshal(signers)
	h := sha256.New()
	_, _ = h.Write(signersJSON)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(rootBytes)
	return hex.EncodeToString(h.Sum(nil))
}

// validateManagedUpdateTrustProjection checks bounds, decodes the root,
// parses it with the production parser, builds the production identity
// policy (exact issuer/subject matching), and compares the digest. It
// returns the decoded root bytes on success.
func validateManagedUpdateTrustProjection(proj *ManagedUpdateTrustProjection) ([]byte, error) {
	if proj == nil {
		return nil, fmt.Errorf("managed update trust: missing projection")
	}
	if proj.Unavailable {
		return nil, fmt.Errorf("managed update trust: projection unavailable")
	}
	if len(proj.Signers) == 0 {
		return nil, fmt.Errorf("managed update trust: no signers configured")
	}
	if len(proj.Signers) > maxManagedUpdateTrustSigners {
		return nil, fmt.Errorf("managed update trust: too many signers (%d > %d)", len(proj.Signers), maxManagedUpdateTrustSigners)
	}
	if strings.TrimSpace(proj.TrustRoot) == "" {
		return nil, fmt.Errorf("managed update trust: empty trust root")
	}
	if len(proj.TrustRoot) > maxManagedUpdateTrustRootEncoded {
		return nil, fmt.Errorf("managed update trust: trust root payload oversized")
	}
	rawDigest := strings.TrimSpace(proj.Digest)
	decoded, err := hex.DecodeString(rawDigest)
	if err != nil || len(decoded) != sha256.Size {
		return nil, fmt.Errorf("managed update trust: malformed digest %q", proj.Digest)
	}
	rootBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(proj.TrustRoot))
	if err != nil {
		return nil, fmt.Errorf("managed update trust: trust root is not base64: %w", err)
	}
	if len(rootBytes) == 0 {
		return nil, fmt.Errorf("managed update trust: empty trust root")
	}
	if len(rootBytes) > maxManagedUpdateTrustRootBytes {
		return nil, fmt.Errorf("managed update trust: trust root oversized (%d > %d)", len(rootBytes), maxManagedUpdateTrustRootBytes)
	}
	if _, err := buildUpdateIdentityPolicies(proj.Signers); err != nil {
		return nil, fmt.Errorf("managed update trust: invalid signer: %w", err)
	}
	if _, err := root.NewTrustedRootFromJSON(rootBytes); err != nil {
		return nil, fmt.Errorf("managed update trust: invalid trust root: %w", err)
	}
	want := computeManagedUpdateTrustDigest(proj.Signers, rootBytes)
	if !strings.EqualFold(want, rawDigest) {
		return nil, fmt.Errorf("managed update trust: digest mismatch")
	}
	return rootBytes, nil
}

// loadManagedUpdateTrustPolicy reads the persisted policy and validates it
// with the production parser. A missing file is not an error (no managed
// policy yet).
func loadManagedUpdateTrustPolicy(path string) (*managedUpdateTrustPolicy, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("managed update trust: no durable state path")
	}
	data, err := os.ReadFile(path) //nolint:gosec
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("managed update trust: durable state unreadable: %w", err)
	}
	var policy managedUpdateTrustPolicy
	if err := json.Unmarshal(data, &policy); err != nil {
		return nil, fmt.Errorf("managed update trust: durable state corrupt: %w", err)
	}
	if strings.TrimSpace(policy.Digest) == "" || len(policy.Signers) == 0 || strings.TrimSpace(policy.TrustRoot) == "" {
		return nil, fmt.Errorf("managed update trust: durable state corrupt: incomplete policy")
	}
	rootBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(policy.TrustRoot))
	if err != nil {
		return nil, fmt.Errorf("managed update trust: durable state corrupt: trust root is not base64: %w", err)
	}
	if len(rootBytes) == 0 || len(rootBytes) > maxManagedUpdateTrustRootBytes {
		return nil, fmt.Errorf("managed update trust: durable state corrupt: trust root bounds")
	}
	if _, err := buildUpdateIdentityPolicies(policy.Signers); err != nil {
		return nil, fmt.Errorf("managed update trust: durable state corrupt: invalid signer: %w", err)
	}
	if _, err := root.NewTrustedRootFromJSON(rootBytes); err != nil {
		return nil, fmt.Errorf("managed update trust: durable state corrupt: invalid trust root: %w", err)
	}
	want := computeManagedUpdateTrustDigest(policy.Signers, rootBytes)
	if !strings.EqualFold(want, strings.TrimSpace(policy.Digest)) {
		return nil, fmt.Errorf("managed update trust: durable state corrupt: digest mismatch")
	}
	return &policy, nil
}

// persistManagedUpdateTrustPolicy atomically records the complete policy.
// The write is temp + rename with file and directory fsync so a crash
// leaves the previous durable policy intact.
func persistManagedUpdateTrustPolicy(path string, policy managedUpdateTrustPolicy) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("managed update trust: no durable state path")
	}
	data, err := json.Marshal(policy)
	if err != nil {
		return fmt.Errorf("managed update trust: encode failed: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("managed update trust: durable state not writable: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "managed-update-trust-*.tmp")
	if err != nil {
		return fmt.Errorf("managed update trust: durable state not writable: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("managed update trust: durable state write failed: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("managed update trust: durable state write failed: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("managed update trust: durable state write failed: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("managed update trust: durable state write failed: %w", err)
	}
	dirFile, err := os.Open(dir) //nolint:gosec
	if err != nil {
		return fmt.Errorf("managed update trust: durable state directory not syncable: %w", err)
	}
	syncErr := dirFile.Sync()
	closeErr := dirFile.Close()
	if syncErr != nil {
		return fmt.Errorf("managed update trust: durable state directory sync failed: %w", syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("managed update trust: durable state directory sync failed: %w", closeErr)
	}
	return nil
}

// ensureManagedTrustLoaded lazily loads the persisted policy once per
// process. Corrupt/unreadable state fails closed (blocks updates) rather
// than falling back to local or built-in trust.
func (d *Daemon) ensureManagedTrustLoaded() {
	d.managedTrustMu.Lock()
	defer d.managedTrustMu.Unlock()
	if d.managedTrustLoaded {
		return
	}
	d.managedTrustLoaded = true
	policy, err := loadManagedUpdateTrustPolicy(managedUpdateTrustPath(d.opts.ConfigPath))
	if err != nil {
		d.managedTrustActive = nil
		d.managedTrustBlocked = true
		d.managedTrustBlockedReason = err.Error()
		return
	}
	d.managedTrustActive = policy
	d.managedTrustBlocked = false
	d.managedTrustBlockedReason = ""
}

// applyManagedUpdateTrustProjection is the heartbeat-goroutine entry point
// for the managedUpdateTrust response field. Nil means unconfigured: leave
// local policy unchanged. Opted-out hosts ignore every projection.
//
// A successful legacy application supersedes any canonical record: the most
// recent valid application is authoritative across both formats, live and
// after restart. The canonical file is removed so a restart cannot resurrect
// the superseded signers; a removal failure fails closed.
func (d *Daemon) applyManagedUpdateTrustProjection(proj *ManagedUpdateTrustProjection) {
	if proj == nil {
		return
	}
	cfg := d.Config()
	if !managedUpdateTrustOptedIn(cfg) {
		return
	}
	d.ensureManagedTrustLoaded()
	d.ensureManagedCanonicalLoaded()
	d.managedTrustMu.Lock()
	defer d.managedTrustMu.Unlock()
	// Validate before the digest comparison: only a valid projection
	// whose digest matches the active pair while unblocked is a no-op.
	// Invalid/unavailable always fail closed (file untouched); a valid
	// projection always persists, activates, and clears the block, so a
	// retry after any block recovers even when the digest is unchanged.
	if _, err := validateManagedUpdateTrustProjection(proj); err != nil {
		// Malformed/unavailable: block new managed updates until a valid
		// projection arrives, preserve the prior persisted policy, never
		// enable built-in fallback. The file is untouched; only the
		// in-memory gate flips to fail-closed.
		d.managedTrustBlocked = true
		d.managedTrustBlockedReason = err.Error()
		return
	}
	if d.managedTrustActive != nil && !d.managedTrustBlocked && strings.EqualFold(strings.TrimSpace(d.managedTrustActive.Digest), strings.TrimSpace(proj.Digest)) {
		// Repeated digest is a no-op: duplicate delivery is harmless and
		// must not rewrite or re-block. A superseded canonical record is
		// still cleared so a duplicate legacy delivery converges the
		// crash window where both files were persisted.
		if d.managedCanonicalActive == nil {
			return
		}
		d.managedCanonicalActive = nil
		d.managedTrustBlocked = false
		d.managedTrustBlockedReason = ""
		if path := ManagedUpdatePolicyStatePath(d.opts.ConfigPath); strings.TrimSpace(path) != "" {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				d.managedTrustBlocked = true
				d.managedTrustBlockedReason = fmt.Sprintf("managed update trust: supersede canonical failed: %v", err)
			}
		}
		return
	}
	policy := managedUpdateTrustPolicy{
		Digest:    strings.TrimSpace(proj.Digest),
		Signers:   append([]UpdateSigner(nil), proj.Signers...),
		TrustRoot: strings.TrimSpace(proj.TrustRoot),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := persistManagedUpdateTrustPolicy(managedUpdateTrustPath(d.opts.ConfigPath), policy); err != nil {
		d.managedTrustBlocked = true
		d.managedTrustBlockedReason = err.Error()
		return
	}
	cp := policy
	d.managedTrustActive = &cp
	d.managedCanonicalActive = nil
	d.managedTrustBlocked = false
	d.managedTrustBlockedReason = ""
	if path := ManagedUpdatePolicyStatePath(d.opts.ConfigPath); strings.TrimSpace(path) != "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			d.managedTrustBlocked = true
			d.managedTrustBlockedReason = fmt.Sprintf("managed update trust: supersede canonical failed: %v", err)
		}
	}
}

// managedUpdateTrustTransportNoBlock reports whether a refused reason names
// a transient transport fault (or an absent/unknown envelope) that must
// leave trust unchanged. Policy decisions (unavailable, wrong-origin,
// digest-mismatch, malformed, mixed-shape, oversized) fail closed and set
// the sticky block; transport faults never do, so a 5xx/timeout followed
// by unconfigured cannot strand the host.
func managedUpdateTrustTransportNoBlock(reason string) bool {
	switch strings.TrimSpace(reason) {
	case "stub-credentials", "refresh-failed", "transport-failure",
		"authentication-failed", "unreadable-response",
		"response-exceeds-budget", "unparseable-response",
		"missing-response", "not-acknowledged",
		"missing-projection", "missing-state", "unknown-state":
		return true
	default:
		return false
	}
}

// ensureManagedCanonicalLoaded lazily loads the persisted canonical policy
// (managed-update-policy.json) once per process. A missing file is not an
// error. Corrupt/unreadable state fails closed until a valid application
// recovers it.
func (d *Daemon) ensureManagedCanonicalLoaded() {
	d.managedTrustMu.Lock()
	defer d.managedTrustMu.Unlock()
	if d.managedCanonicalLoaded {
		return
	}
	d.managedCanonicalLoaded = true
	store := NewManagedUpdatePolicyStore(ManagedUpdatePolicyStatePath(d.opts.ConfigPath))
	if err := store.Load(); err != nil {
		d.managedTrustBlocked = true
		d.managedTrustBlockedReason = err.Error()
		d.managedCanonicalActive = nil
		return
	}
	if policy, digest, ok := store.Snapshot(); ok {
		if parsed, err := ParseManagedUpdatePolicy(policy, digest); err == nil {
			cp := parsed
			d.managedCanonicalActive = &cp
		}
	}
}

// applyManagedCanonicalPolicy persists and activates a validated canonical
// policy. Duplicate digests are a no-op without rewrite; write failures
// fail closed with the prior persisted pair retained; a valid retry
// recovers even when the digest is unchanged.
//
// A successful canonical application supersedes any legacy record: the most
// recent valid application is authoritative across both formats, live and
// after restart. The legacy file is removed so a restart cannot resurrect
// the superseded pair; a removal failure fails closed.
func (d *Daemon) applyManagedCanonicalPolicy(parsed ManagedUpdatePolicy) {
	d.ensureManagedTrustLoaded()
	d.ensureManagedCanonicalLoaded()
	d.managedTrustMu.Lock()
	defer d.managedTrustMu.Unlock()
	if d.managedCanonicalActive != nil && !d.managedTrustBlocked && d.managedCanonicalActive.Digest == parsed.Digest {
		// Duplicate digest is a no-op without rewrite. A superseded legacy
		// record is still cleared so a duplicate canonical delivery
		// converges the crash window where both files were persisted.
		if d.managedTrustActive == nil {
			return
		}
		d.managedTrustActive = nil
		d.managedTrustBlocked = false
		d.managedTrustBlockedReason = ""
		if path := managedUpdateTrustPath(d.opts.ConfigPath); strings.TrimSpace(path) != "" {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				d.managedTrustBlocked = true
				d.managedTrustBlockedReason = fmt.Sprintf("managed update trust: supersede legacy failed: %v", err)
			}
		}
		return
	}
	store := NewManagedUpdatePolicyStore(ManagedUpdatePolicyStatePath(d.opts.ConfigPath))
	// Seed the store from disk so Apply compares against durable state
	// rather than an empty snapshot when this process has not yet loaded.
	_ = store.Load()
	if _, err := store.Apply(parsed.PolicyJSON, parsed.Digest); err != nil {
		d.managedTrustBlocked = true
		d.managedTrustBlockedReason = err.Error()
		return
	}
	cp := parsed
	d.managedCanonicalActive = &cp
	d.managedTrustActive = nil
	d.managedTrustBlocked = false
	d.managedTrustBlockedReason = ""
	if path := managedUpdateTrustPath(d.opts.ConfigPath); strings.TrimSpace(path) != "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			d.managedTrustBlocked = true
			d.managedTrustBlockedReason = fmt.Sprintf("managed update trust: supersede legacy failed: %v", err)
		}
	}
}

// handleManagedUpdateTrustObservation is the production consumer for the
// new state-envelope transport (managedUpdateTrust:{state,policyJson,digest}).
// PolicyJSON carries the JSON encoding of the canonical policy document
// ({version,signers:[{issuer,subject}],publicRootsPem}); the transport
// already proved outer digest agreement, origin binding and envelope shape
// before delivery. This method validates the inner document with the
// production canonical parser and persists it atomically, so the updater
// gate (managedUpdateVerifier) releases only on success. A legacy-shaped
// inner document falls back to the legacy typed consumer for backward
// compatibility with the released projection.
//
// Opted-out hosts ignore every observation. Unconfigured preserves existing
// policy and readiness. Transport-fault refusals (5xx, timeout, refresh
// failure, overflow, unparseable body, absent/unknown envelope) leave trust
// unchanged and never set the sticky block. Policy refusals (unavailable,
// wrong-origin, digest-mismatch, malformed, mixed-shape, oversized) block
// managed updates while preserving the persisted pair and heartbeat
// liveness. A malformed inner document also blocks without rewriting
// storage. Duplicate digests are a no-op via the shared apply path, and a
// later valid projection recovers. Never acknowledges application before
// validation and durable persistence succeed: the heartbeat ACK is
// independent and this callback returns nil to keep the beat live in
// every case.
func (d *Daemon) handleManagedUpdateTrustObservation(obs ManagedUpdateTrustObservation) error {
	cfg := d.Config()
	if !managedUpdateTrustOptedIn(cfg) {
		return nil
	}
	switch obs.Kind {
	case ManagedUpdateTrustUnconfigured:
		return nil
	case ManagedUpdateTrustRefused:
		reason := strings.TrimSpace(obs.Reason)
		if reason == "" {
			reason = "managed update trust unavailable"
		}
		if managedUpdateTrustTransportNoBlock(reason) {
			return nil
		}
		d.ensureManagedTrustLoaded()
		d.ensureManagedCanonicalLoaded()
		d.managedTrustMu.Lock()
		defer d.managedTrustMu.Unlock()
		d.managedTrustBlocked = true
		d.managedTrustBlockedReason = reason
		return nil
	case ManagedUpdateTrustConfigured:
		if parsed, err := ParseManagedUpdatePolicy(obs.PolicyJSON, obs.Digest); err == nil {
			d.applyManagedCanonicalPolicy(parsed)
			return nil
		}
		var proj ManagedUpdateTrustProjection
		if err := json.Unmarshal(obs.PolicyJSON, &proj); err != nil {
			d.ensureManagedTrustLoaded()
			d.ensureManagedCanonicalLoaded()
			d.managedTrustMu.Lock()
			defer d.managedTrustMu.Unlock()
			d.managedTrustBlocked = true
			d.managedTrustBlockedReason = fmt.Sprintf("managed update trust: malformed policy: %v", err)
			return nil
		}
		d.applyManagedUpdateTrustProjection(&proj)
		return nil
	default:
		return nil
	}
}

// managedUpdateVerifier returns the BinaryVerifier for the effective trust:
// the managed pair when opted-in and active, fail-closed when blocked,
// local config otherwise. All daemon update entry points must use this so
// they share one active pair. The managed pair is a replacement, never a
// union with local or built-in trust.
func (d *Daemon) managedUpdateVerifier(cfg AutoUpdateConfig) BinaryVerifier {
	var local Config
	local.Orchestrator.URL = d.orchestratorURLForManagedOptIn()
	local.AutoUpdate = cfg
	// Prefer the live daemon config for the opt-in check so a test that
	// mutates d.config without rebuilding cfg still gates correctly; fall
	// back to the passed cfg's ManagedTrust flag when the daemon has no
	// config yet (e.g. early startup helpers).
	effectiveCfg := d.Config()
	if effectiveCfg == nil {
		effectiveCfg = &local
	}
	if !managedUpdateTrustOptedIn(effectiveCfg) {
		return newAutoUpdateVerifier(cfg)
	}
	d.ensureManagedTrustLoaded()
	d.ensureManagedCanonicalLoaded()
	d.managedTrustMu.RLock()
	active := d.managedTrustActive
	blocked := d.managedTrustBlocked
	reason := d.managedTrustBlockedReason
	canonical := d.managedCanonicalActive
	d.managedTrustMu.RUnlock()
	if blocked {
		if strings.TrimSpace(reason) == "" {
			reason = "managed update trust is unavailable; refusing swap"
		}
		return failClosedVerifier{reason: reason + "; refusing swap"}
	}
	if canonical != nil {
		// Canonical policy ({version,signers,publicRootsPem}) validated
		// with the production parser. Signers map to the local identity
		// builder (subject as SAN); an empty root set means no additional
		// roots, so verification uses the embedded production root.
		// Extra PEM roots are validated for well-formedness on apply
		// and fail closed there; verification currently trusts the
		// embedded root plus the pinned signers, which is fail-closed
		// for unknown roots (bundles chaining to untrusted roots fail).
		converted := make([]UpdateSigner, 0, len(canonical.Signers))
		for _, s := range canonical.Signers {
			converted = append(converted, UpdateSigner{SAN: s.Subject, Issuer: s.Issuer})
		}
		identities, err := buildUpdateIdentityPolicies(converted)
		if err != nil {
			return failClosedVerifier{reason: fmt.Sprintf("managed update trust: persisted canonical signer invalid: %v; refusing swap", err)}
		}
		material, _, err := loadUpdateTrustRoot("")
		if err != nil {
			return failClosedVerifier{reason: fmt.Sprintf("managed update trust: embedded root unavailable: %v; refusing swap", err)}
		}
		return &sigstoreBinaryVerifier{material: material, identities: identities, rootSource: "managed"}
	}
	if active == nil {
		// Unconfigured: leave local policy unchanged.
		return newAutoUpdateVerifier(cfg)
	}
	rootBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(active.TrustRoot))
	if err != nil {
		return failClosedVerifier{reason: "managed update trust: persisted root undecodable; refusing swap"}
	}
	material, err := root.NewTrustedRootFromJSON(rootBytes)
	if err != nil {
		return failClosedVerifier{reason: fmt.Sprintf("managed update trust: persisted root invalid: %v; refusing swap", err)}
	}
	identities, err := buildUpdateIdentityPolicies(active.Signers)
	if err != nil {
		return failClosedVerifier{reason: fmt.Sprintf("managed update trust: persisted signer invalid: %v; refusing swap", err)}
	}
	return &sigstoreBinaryVerifier{material: material, identities: identities, rootSource: "managed"}
}

// orchestratorURLForManagedOptIn reads the current orchestrator URL without
// holding managedTrustMu. Used only as a startup fallback in
// managedUpdateVerifier when the daemon config is not yet loaded.
func (d *Daemon) orchestratorURLForManagedOptIn() string {
	cfg := d.Config()
	if cfg == nil {
		return ""
	}
	return cfg.Orchestrator.URL
}
