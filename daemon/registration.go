package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/workarea"
)

// RegistrationOptions configure a single Register call.
type RegistrationOptions struct {
	direct            *directSessions
	OrchestratorURL   string
	RegistrationToken string

	// MachineID is the STABLE identity of the physical machine, and the only
	// field an orchestrator should key host identity on. Leave it empty and
	// Register fills it from MachineID() — the resolved, memoized machine
	// identity (see machine_id.go). Set it explicitly only to override.
	//
	// Do NOT pass a hostname here. Hostnames are labels: they differ by
	// lookup source, change with the network, and are user-editable, so a
	// hostname-keyed host identity forks one machine into several.
	MachineID string

	// Hostname is the human-readable LABEL for this machine — what an
	// operator reads in a host list. It is not an identity and callers must
	// not treat it as one.
	Hostname string

	Version         string
	MaxAgents       int
	Capabilities    []string
	Region          string
	JWTPath         string
	ForceReregister bool

	// Provides is the substrate capability set the daemon advertises to the
	// platform at registration time. Each entry corresponds to a
	// SubstrateCapabilityDeclaration.runtimeKinds value (e.g. "native",
	// "npm", "python-pip"). When nil the field is omitted from the wire
	// payload and the platform falls back to provider-class defaults.
	// (ADR-2026-05-12-capacity-pools-and-substrate-resolution.md §2, Stream H.)
	Provides []ProvideCapability

	// DaemonProjects is the structured allowlist reported to the platform
	// for read-only mirroring (Phase 1c of daemon-config-sync DESIGN).
	// Populate from cfg.Projects at the call site.
	DaemonProjects []ProjectAllowlistEntry

	// ProjectIDs is the authoritative project-admission set. It is reported
	// independently of repository resources.
	ProjectIDs []string
	// ProjectAdmissionVersion distinguishes an explicit empty v2 set from a
	// legacy registration that omitted project identity.
	ProjectAdmissionVersion int
	// ProjectAdmissionMode is the standing consent mode reported at
	// registration. Empty reads as "enumerated".
	ProjectAdmissionMode string

	// HostInfo is the best-effort machine telemetry gathered once at daemon
	// startup (see hostinfo.go / GatherHostInfo). Threaded onto the wire
	// RegisterRequest.HostInfo so the platform can populate the worker_hosts
	// host-info columns (ip_address, os, arch, cpu_cores, …). Optional — nil
	// omits the block entirely (item 8, 2026-07-01 preview-readiness sweep).
	HostInfo *HostInfo

	// HTTPClient is the client used when the real (non-stub) path is taken.
	// Defaults to http.DefaultClient with a 10s timeout.
	HTTPClient *http.Client
	// Now lets tests deterministically clock the cached-at timestamp.
	Now func() time.Time

	// MinReregisterInterval floors the gap between two FULL re-registrations
	// (each of which mints a new worker identity) driven by
	// RefreshRuntimeToken. Zero uses DefaultMinReregisterInterval; negative
	// disables the floor. See DefaultMinReregisterInterval for why this is a
	// safeguard rather than the fix.
	MinReregisterInterval time.Duration

	// SessionShim is the optional, non-secret process attestation presented on
	// registration and every runtime-token refresh. Its zero value preserves the
	// legacy request/cache contract. When Supported is SessionShimSupported, a
	// matching typed server receipt is required before credentials may be
	// returned or cached.
	//
	// SessionShimStandDownAttestation() is the third state: an explicit "no shim
	// here" for a host that has attested support before and can no longer
	// compose it. It claims nothing and requires no receipt, but it is SAID
	// rather than left to silence, which is what lets such a host register at
	// all.
	SessionShim SessionShimHostAttestation

	// WorkareaExecutors is the exact harness/adapter-scoped capability set.
	// Nil/empty preserves legacy registration and means no positive protocol
	// or repository-authority attestation.
	WorkareaExecutors []workarea.ExecutorCapabilityAttestation

	// ExecutionSecurityEnforcement is the host's embedder-attested
	// execution-security attestation. Nil registers the honest index-0
	// attestation of a host with no containment. Register reconciles the
	// "sandbox" capability tag with it on every registration path.
	ExecutionSecurityEnforcement *agent.ExecutionSecurityEnforcement

	// AuthOnly suppresses registration-time capacity publication during hosted
	// recovery. It is valid only with a supported SessionShim attestation; the
	// first exact post-activation heartbeat publishes the real maxSessions.
	AuthOnly bool

	// ValidateCredentials runs after a cache/network/stub response is decoded
	// but before it is cached or returned. It is comparison/validation only and
	// must never treat decoded token claims as authentication authority.
	ValidateCredentials func(workerID, runtimeToken string) error
}

// RegisterRequest is the JSON body sent on POST /api/workers/register.
//
// The orchestrator registration contract is:
//
//	{ machineId?: string, hostname: string, capacity: number, version?: string,
//	  projects?: string[], provides?: []{ kind: string } }
//
// The registration token is sent in the Authorization: Bearer header, NOT in
// the body. Status / region / activeAgentCount are not part of the platform
// contract — they live in the heartbeat payload, or are inferred from the
// project's Linear tracker bindings on the server side.
//
// provides[] carries the substrate capabilities detected by the daemon at
// startup. Each entry has a `kind` field matching the platform v1
// SubstrateCapabilityDeclaration.runtimeKinds enum
// (ADR-2026-05-12-capacity-pools-and-substrate-resolution.md §2). The
// platform stamps pool-level capability on worker_hosts.capabilities when
// this field is present. Omitted on older daemon versions; the platform
// falls back to provider-class defaults in that case.
type RegisterRequest struct {
	DeadSessions []DeadSession `json:"deadSessions,omitempty"`

	MachineID string              `json:"machineId,omitempty"`
	Hostname  string              `json:"hostname"`
	Capacity  int                 `json:"capacity"`
	Version   string              `json:"version,omitempty"`
	Projects  []string            `json:"projects,omitempty"`
	Provides  []ProvideCapability `json:"provides,omitempty"`

	// Region is the deployment region the daemon reports (from
	// cfg.Machine.Region → RegistrationOptions.Region). The platform's
	// register route parses body.region into worker_hosts.region
	// (register/route.ts:493). Register-time only — the heartbeat route
	// deliberately does NOT parse a region key, so this is the sole wire
	// path for region (see heartbeat.go's note on heartbeatRequestBody).
	// Omitempty — a daemon with no region configured omits the field and the
	// column stays null.
	Region string `json:"region,omitempty"`

	// HostInfo is the optional machine-telemetry block parsed by the
	// platform's register route (register/route.ts:65-76 HostInfoBody) into
	// the worker_hosts host-info columns. Wire key names MUST match the
	// platform parser exactly: ip, os, osVersion, arch, cpuCores, cpuModel,
	// memTotalMb, daemonVersion, startedAt (see HostInfo). Omitempty — legacy
	// daemons that omit it leave those columns null (item 8, additive,
	// back-compat).
	HostInfo *HostInfo `json:"hostInfo,omitempty"`

	// Capabilities is the flat capability-tag allowlist the platform persists
	// on workers.capabilities and gates its claim lanes against via
	// workerAdvertisesCapability (the KG-extraction lane keys on a kg-extract
	// tag; the FD-4 landing lane keys on "merge-queue"). Sourced verbatim from
	// RegistrationOptions.Capabilities. Omitempty — a platform that does not
	// read body.capabilities simply ignores it, and a daemon that leaves
	// RegistrationOptions.Capabilities nil omits the field (the platform then
	// stores [] and no capability-gated lane routes to this worker).
	//
	// NB: before this field existed RegistrationOptions.Capabilities was set at
	// the call sites but NEVER serialised, so workers.capabilities was always []
	// and every capability-gated lane silently no-routed. This closes that gap.
	Capabilities []string `json:"capabilities,omitempty"`

	// ProjectAdmissionVersion makes ProjectIDs authoritative when set to 2.
	// Zero preserves the legacy registration contract.
	ProjectAdmissionVersion int `json:"projectAdmissionVersion,omitempty"`

	// DaemonProjects is the structured project allowlist read from the
	// daemon's local config (daemon.yaml's projects[]). Each entry carries
	// the project id and resolved repository URL the daemon enforces at
	// WorkerSpawner.AcceptWork time. Distinct from the legacy `Projects`
	// []string above, which an orchestrator may project from its own tracker
	// bindings when registration-token authentication is used.
	//
	// Phase 1c of 2026-05-18-daemon-config-sync-DESIGN.md — read-only mirror;
	// platform persists into worker_hosts.allowed_projects jsonb so the
	// capacity UI can surface "this host serves projects X, Y, Z" without
	// SSH-ing to the host. Omitted when the daemon yaml has no projects[]
	// entries; the platform falls back to "unknown / unrestricted" semantics.
	DaemonProjects []ProjectAllowlistEntry `json:"daemonProjects,omitempty"`

	// ProjectIDs is the list of platform project UUIDs this daemon is claiming
	// beyond the primary project encoded in the registration token. The platform
	// validates each extra UUID belongs to the same org as the token and unions
	// the tracker keys across all claimed projects. Omitempty — older daemon
	// versions that omit this field are treated as single-project workers.
	ProjectIDs []string `json:"projectIds,omitempty"`

	// ProjectAdmissionMode is the machine owner's standing consent mode:
	// "enumerated" (admit only ProjectIDs) or "all-routed" (admit any project
	// the orchestrator routes to this machine's pools). Omitted by daemons
	// predating the field, which the platform must read as "enumerated" so an
	// old daemon never widens by upgrade.
	ProjectAdmissionMode string `json:"projectAdmissionMode,omitempty"`

	// SessionShimHostAttestation is embedded so its additive keys stay flat on
	// the registration wire. The zero value emits no keys.
	SessionShimHostAttestation

	// WorkareaExecutors keeps protocol/enforcement attestations bound to the
	// exact executor instead of widening them into a host-level bool.
	WorkareaExecutors []workarea.ExecutorCapabilityAttestation `json:"workareaExecutors,omitempty"`

	// ExecutionSecurityEnforcement is the host's per-dimension
	// execution-security attestation, in the executionSecurityEnforcement
	// shape of 004-sandbox-capability-matrix.md. Additive; Register always
	// sends it.
	ExecutionSecurityEnforcement *agent.ExecutionSecurityEnforcement `json:"executionSecurityEnforcement,omitempty"`
}

// ProjectAllowlistEntry is the wire shape for a single allowlisted project
// reported by the daemon. Mirrors the on-disk daemon.yaml `projects[]`
// shape (daemon/config.go ProjectConfig) but trimmed to the fields the
// platform needs for display + routing-decision visibility.
type ProjectAllowlistEntry struct {
	ID         string `json:"id"`
	Repository string `json:"repository"`
}

// ProvideCapability is a single entry in the RegisterRequest.Provides array.
// It mirrors the SubstrateCapability wire shape used by the internal capability
// detector but is kept in the daemon package (public API surface) to avoid a
// cross-package import cycle between daemon and internal/daemon.
type ProvideCapability struct {
	Kind string `json:"kind"`
}

// RegisterResponse is the JSON response from POST /api/workers/register.
//
// Platform contract:
//
//	{ workerId, heartbeatInterval (ms), pollInterval (ms),
//	  runtimeToken, runtimeTokenExpiresAt }
//
// Field names mirror the wire shape; helper methods provide seconds-based
// accessors used by the heartbeat scheduler.
type RegisterResponse struct {
	DeadSessionsAccepted  []string                      `json:"deadSessionsAccepted,omitempty"`
	WorkerID              string                        `json:"workerId"`
	HeartbeatInterval     int                           `json:"heartbeatInterval"` // ms
	PollInterval          int                           `json:"pollInterval"`      // ms
	RuntimeToken          string                        `json:"runtimeToken"`
	RuntimeTokenExpiresAt string                        `json:"runtimeTokenExpiresAt,omitempty"`
	SessionShim           *SessionShimCredentialReceipt `json:"sessionShim,omitempty"`
}

// HeartbeatIntervalSeconds returns the heartbeat cadence in seconds (rounded
// up). The platform reports the cadence in milliseconds; daemon code that
// schedules tickers historically worked in seconds.
func (r *RegisterResponse) HeartbeatIntervalSeconds() int {
	if r.HeartbeatInterval <= 0 {
		return 0
	}
	// Round up so 30000 ms doesn't truncate to 29s.
	return (r.HeartbeatInterval + 999) / 1000
}

// PollIntervalSeconds returns the poll cadence in seconds (rounded up).
func (r *RegisterResponse) PollIntervalSeconds() int {
	if r.PollInterval <= 0 {
		return 0
	}
	return (r.PollInterval + 999) / 1000
}

// RegisterEndpoint is the relative path on the platform.
const RegisterEndpoint = "/api/workers/register"

// CachedJWT is the on-disk cache entry. We persist this between daemon runs
// so re-registration is skipped while the runtime token is fresh.
type CachedJWT struct {
	WorkerID              string                        `json:"workerId"`
	RuntimeToken          string                        `json:"runtimeToken"`
	HeartbeatInterval     int                           `json:"heartbeatInterval"` // ms
	PollInterval          int                           `json:"pollInterval"`      // ms
	RuntimeTokenExpiresAt string                        `json:"runtimeTokenExpiresAt,omitempty"`
	CachedAt              string                        `json:"cachedAt"`
	SessionShim           *SessionShimCredentialReceipt `json:"sessionShim,omitempty"`

	// Legacy fields retained so old cache files written by older daemons
	// still load successfully. Newer writes only populate the canonical
	// platform-named fields above.
	LegacyRuntimeJWT               string `json:"runtimeJwt,omitempty"`
	LegacyHeartbeatIntervalSeconds int    `json:"heartbeatIntervalSeconds,omitempty"`
	LegacyPollIntervalSeconds      int    `json:"pollIntervalSeconds,omitempty"`
}

// LoadCachedJWT reads ~/.donmai/daemon.jwt. Returns (nil, nil) when the file
// does not exist or cannot be parsed.
func LoadCachedJWT(jwtPath string) (*CachedJWT, error) {
	data, err := os.ReadFile(jwtPath) //nolint:gosec
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read jwt cache: %w", err)
	}
	var c CachedJWT
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, nil //nolint:nilerr // corrupt cache → re-register
	}
	// Migrate legacy fields written by older daemons.
	if c.RuntimeToken == "" && c.LegacyRuntimeJWT != "" {
		c.RuntimeToken = c.LegacyRuntimeJWT
	}
	if c.HeartbeatInterval == 0 && c.LegacyHeartbeatIntervalSeconds > 0 {
		c.HeartbeatInterval = c.LegacyHeartbeatIntervalSeconds * 1000
	}
	if c.PollInterval == 0 && c.LegacyPollIntervalSeconds > 0 {
		c.PollInterval = c.LegacyPollIntervalSeconds * 1000
	}
	if c.RuntimeToken == "" || c.WorkerID == "" {
		return nil, nil
	}
	return &c, nil
}

// SaveCachedJWT atomically writes the response to jwtPath with 0o600 perms.
func SaveCachedJWT(jwtPath string, resp *RegisterResponse, now time.Time) error {
	dir := filepath.Dir(jwtPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create jwt dir: %w", err)
	}
	entry := CachedJWT{
		WorkerID:              resp.WorkerID,
		RuntimeToken:          resp.RuntimeToken,
		HeartbeatInterval:     resp.HeartbeatInterval,
		PollInterval:          resp.PollInterval,
		RuntimeTokenExpiresAt: resp.RuntimeTokenExpiresAt,
		CachedAt:              now.UTC().Format(time.RFC3339),
		SessionShim:           cloneSessionShimCredentialReceipt(resp.SessionShim),
	}
	data, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal jwt cache: %w", err)
	}
	tmp := jwtPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write jwt cache: %w", err)
	}
	if err := os.Rename(tmp, jwtPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename jwt cache: %w", err)
	}
	return nil
}

// WipeCachedJWT removes the cached JWT file at jwtPath. Returns wiped=true
// when the file existed and was removed, wiped=false when there was no
// cache to remove (idempotent — safe to call from uninstall paths on
// systems that never had the daemon installed).
//
// Why this exists: Register() short-circuits with the cached JWT
// whenever the file is present, even when the workerId in it has been
// invalidated by the orchestrator (worker row deleted, registration
// token rotated, org migrated, manual cleanup, …). Without an explicit
// wipe, the daemon polls the dead workerId every poll interval forever
// — the token-refresh fallback re-mints credentials for the same dead
// id rather than triggering a true re-registration. Install / uninstall
// paths should call this so a fresh registration handshake happens on
// the next daemon boot.
func WipeCachedJWT(jwtPath string) (bool, error) {
	if err := os.Remove(jwtPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("wipe jwt cache: %w", err)
	}
	return true, nil
}

// looksLikeRegistrationToken returns true if the input has one of the
// platform's accepted registration-token prefixes.
//
// The platform's worker-protocol/auth.ts (via the unified validateApiKey hot
// path) accepts both:
//   - rsp_live_*   — legacy worker_registration tokens
//   - rsk_live_*   — the unified API-key prefix that the platform made the new
//     mint format. Tokens minted via /api/projects/<id>/runtime-tokens or
//     /api/org/<id>/keys today come back as rsk_live_*.
//
// Anything else falls through to the stub path so local dev / tests don't
// accidentally reach prod.
func looksLikeRegistrationToken(token string) bool {
	return strings.HasPrefix(token, "rsp_live_") || strings.HasPrefix(token, "rsk_live_")
}

// Register dials the platform (or the stub path) and returns a
// RegisterResponse. The cache at jwtPath is consulted first unless
// opts.ForceReregister is set.
//
// Real-platform registration is the default. The stub path is taken when:
//   - DONMAI_DAEMON_FORCE_STUB env is set (e.g. =1), OR
//   - the orchestrator URL is "file://...", OR
//   - the registration token does not start with rsp_live_ or rsk_live_.
//
// v0.4.1 inverted the env-gate from opt-in to opt-out. The
// previous default required DONMAI_DAEMON_REAL_REGISTRATION=1 in the
// launchd plist; with that env unset, a daemon configured with a real
// rsk_live_* token would silently fall back to stub mode and never
// register against the platform.
func Register(ctx context.Context, opts RegistrationOptions) (*RegisterResponse, error) {
	if opts.JWTPath == "" {
		opts.JWTPath = DefaultJWTPath()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if err := opts.SessionShim.validate(); err != nil {
		return nil, err
	}
	if opts.AuthOnly && !opts.SessionShim.enabled() {
		return nil, errors.New("auth-only registration requires session shim attestation")
	}
	enforcement, err := registrationExecutionSecurityEnforcement(opts.ExecutionSecurityEnforcement)
	if err != nil {
		return nil, fmt.Errorf("registration execution-security attestation: %w", err)
	}

	// Decide real-vs-stub up front so the JWT cache can be validated against
	// the daemon's *current* config before it is trusted. Computing useStub
	// only on a cache miss (the prior behaviour) let a stale stub entry — e.g.
	// one written to the shared DefaultJWTPath by a `go test`/smoke run —
	// survive a restart: Register returned the cached stub verbatim, the
	// daemon never registered with the platform, and the poll loop never
	// started (daemon.go gates the poll loop on a non-"stub." runtime token).
	useStub := stubModeRequested() ||
		strings.HasPrefix(opts.OrchestratorURL, "file://") ||
		!looksLikeRegistrationToken(opts.RegistrationToken)

	// Hosted recovery always performs the authoritative auth-only round trip.
	// A cache cannot prove its adoption revision is still current merely because
	// its bearer has not expired. Refresher lanes may still use the cache as a
	// candidate, but only after callRefreshEndpoint re-presents it to authority.
	dead, _ := opts.direct.pending(false)
	var fallback *RegisterResponse
	if !opts.ForceReregister && !opts.SessionShim.enabled() {
		if cached, _ := LoadCachedJWT(opts.JWTPath); cached != nil &&
			cachedMatchesMode(cached, useStub) && cachedMatchesSessionShim(cached, opts.SessionShim) {
			resp := &RegisterResponse{
				WorkerID:              cached.WorkerID,
				RuntimeToken:          cached.RuntimeToken,
				HeartbeatInterval:     cached.HeartbeatInterval,
				PollInterval:          cached.PollInterval,
				RuntimeTokenExpiresAt: cached.RuntimeTokenExpiresAt,
				SessionShim:           cloneSessionShimCredentialReceipt(cached.SessionShim),
			}
			if err := validateRegistrationCredentials(opts, resp); err != nil {
				return nil, err
			}
			if len(dead) == 0 {
				return resp, nil
			}
			fallback = resp
		}
	}

	// Capacity is derived from MaxAgents except during D12 auth-only recovery,
	// where publishing a claimable slot before adoption would be false.
	capacity := opts.MaxAgents
	if opts.AuthOnly || opts.SessionShim.enabled() {
		capacity = 0
	} else if capacity <= 0 {
		capacity = 1
	}
	req := RegisterRequest{
		DeadSessions:               dead,
		MachineID:                  opts.MachineID,
		Hostname:                   opts.Hostname,
		Capacity:                   capacity,
		Version:                    opts.Version,
		Region:                     opts.Region,
		Provides:                   opts.Provides,
		Capabilities:               attestedRegistrationCapabilities(opts.Capabilities, enforcement),
		DaemonProjects:             opts.DaemonProjects,
		ProjectIDs:                 normalizeProjectIDs(opts.ProjectIDs),
		ProjectAdmissionVersion:    opts.ProjectAdmissionVersion,
		ProjectAdmissionMode:       normalizeProjectAdmissionMode(opts.ProjectAdmissionMode),
		HostInfo:                   opts.HostInfo,
		SessionShimHostAttestation: cloneSessionShimHostAttestation(opts.SessionShim),
		WorkareaExecutors:          append([]workarea.ExecutorCapabilityAttestation(nil), opts.WorkareaExecutors...),
	}
	req.ExecutionSecurityEnforcement = &enforcement
	if req.MachineID == "" {
		// The stable machine identity, NOT the hostname. Falling back to the
		// hostname is what let one machine present itself under every
		// hostname form it had ever resolved to — "<name>.local",
		// "<name>.localdomain", a router-supplied generic name — each of
		// which became a separate host upstream. MachineID() resolves once
		// per process and never varies with the network.
		req.MachineID = MachineID()
	}

	var resp *RegisterResponse
	if useStub {
		resp = buildStubResponse(opts.Hostname)
	} else {
		var err error
		callCtx := ctx
		if len(dead) > 0 {
			var cancel context.CancelFunc
			callCtx, cancel = context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
		}
		resp, err = callRegisterEndpoint(callCtx, opts, &req)
		if err != nil {
			// Preserve cached startup during an outage. The monitor retries
			// through the shared credential refresher once the daemon is running.
			var status *registerHTTPError
			var transport *url.Error
			unavailable := errors.Is(err, context.DeadlineExceeded) || errors.As(err, &transport) ||
				(errors.As(err, &status) && status.status >= 500)
			if fallback != nil && ctx.Err() == nil && unavailable {
				return fallback, nil
			}
			return nil, err
		}
	}
	if err := validateRegistrationCredentials(opts, resp); err != nil {
		return nil, err
	}

	opts.direct.delivered(dead, resp.DeadSessionsAccepted)
	if err := SaveCachedJWT(opts.JWTPath, resp, opts.Now()); err != nil {
		// Cache write failure is non-fatal — the daemon can still run.
		// Return the response so the caller can proceed.
		return resp, nil
	}
	return resp, nil
}

func validateRegistrationCredentials(opts RegistrationOptions, resp *RegisterResponse) error {
	if resp == nil {
		return nil
	}
	if opts.ValidateCredentials != nil {
		if err := opts.ValidateCredentials(resp.WorkerID, resp.RuntimeToken); err != nil {
			return fmt.Errorf("validate registration credentials: %w", err)
		}
	}
	if err := validateSessionShimCredentialReceipt(opts.SessionShim, resp.SessionShim, resp.WorkerID); err != nil {
		return fmt.Errorf("validate registration session shim receipt: %w", err)
	}
	return nil
}

// isStubRuntimeToken reports whether tok was minted by buildStubResponse
// rather than the platform. makeStubJWT always prefixes stub tokens with
// "stub." precisely so they can be recognised (and rejected) here and by the
// platform's worker-auth path.
func isStubRuntimeToken(tok string) bool {
	return strings.HasPrefix(tok, "stub.")
}

// cachedMatchesMode reports whether a cached JWT entry is consistent with the
// real-vs-stub decision the daemon would make from its *current* config.
//
// A mismatch means the cache is stale or poisoned and must not be trusted.
// The load-bearing case: a stub entry (worker-<host>-stub id + "stub."-prefixed
// runtime token) loaded by a daemon now configured for real registration
// (valid rsk_live_/rsp_live_ token, non-file:// orchestrator URL, no
// DONMAI_DAEMON_FORCE_STUB). Without this check Register short-circuited on the
// stub cache, the daemon ran as an unregistered stub, never heartbeat or polled
// the platform, and queued work was never claimed — while `daemon status`
// still reported "ready". Returning false here drops the cache so a fresh
// registration handshake runs instead. The symmetric case (a real token cached
// while the operator has now forced stub mode) is likewise rejected so an
// explicit stub opt-in is honoured.
func cachedMatchesMode(cached *CachedJWT, useStub bool) bool {
	cachedIsStub := isStubRuntimeToken(cached.RuntimeToken) ||
		strings.HasSuffix(cached.WorkerID, "-stub")
	return cachedIsStub == useStub
}

func cachedMatchesSessionShim(cached *CachedJWT, attestation SessionShimHostAttestation) bool {
	if attestation.StandsDown() {
		// The cached credential was minted while this host attested support. A
		// stand-down that reused it would never be delivered — the daemon would
		// keep serving on the old credential, the control plane would keep the
		// host on its recorded shim posture, and the declaration this
		// attestation exists to make would only ever be attempted once the
		// cache ran out. Drop the cache so the stand-down actually goes.
		return cached.SessionShim == nil || !cached.SessionShim.Enabled
	}
	if !attestation.enabled() {
		return true
	}
	return validateSessionShimCredentialReceipt(attestation, cached.SessionShim, cached.WorkerID) == nil
}

// registerHTTPError carries the HTTP status and body of a refused worker
// registration, the startup founding leg. It mirrors refreshHTTPError and
// heartbeatHTTPError so the founding-refusal classifier can treat a refused
// startup founding registration exactly like a refused declaring refresh: the
// platform heard the composed attestation and answered it.
type registerHTTPError struct {
	status int
	body   string
}

func (e *registerHTTPError) Error() string {
	if e.body != "" {
		return fmt.Sprintf("registration failed: HTTP %d: %s", e.status, e.body)
	}
	return fmt.Sprintf("registration failed: HTTP %d", e.status)
}

// callRegisterEndpoint calls the real platform endpoint.
//
// The registration token is sent in the Authorization: Bearer header (per
// platform contract — the token is NOT in the request body).
func callRegisterEndpoint(ctx context.Context, opts RegistrationOptions, body *RegisterRequest) (*RegisterResponse, error) {
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	url := strings.TrimRight(opts.OrchestratorURL, "/") + RegisterEndpoint
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(buf))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+opts.RegistrationToken)
	req.Header.Set("User-Agent", "rensei-daemon/"+Version)

	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("register call: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 400 {
		// Read up to 2 KiB of the error body so failures are diagnosable.
		errBuf, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return nil, &registerHTTPError{status: res.StatusCode, body: strings.TrimSpace(string(errBuf))}
	}
	var resp RegisterResponse
	if err := json.NewDecoder(res.Body).Decode(&resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if resp.WorkerID == "" {
		return nil, fmt.Errorf("registration response missing workerId")
	}
	return &resp, nil
}

// buildStubResponse returns a deterministic local-only response. The runtime
// token is intentionally not a real JWT — the `stub.` prefix lets servers
// reject it if accidentally used.
func buildStubResponse(hostname string) *RegisterResponse {
	workerID := fmt.Sprintf("worker-%s-stub", hostname)
	return &RegisterResponse{
		WorkerID:          workerID,
		RuntimeToken:      makeStubJWT(workerID, hostname),
		HeartbeatInterval: 30000, // ms — same wire shape as platform
		PollInterval:      10000,
	}
}

// stubModeRequested returns true when the operator has explicitly opted into
// stub registration via DONMAI_DAEMON_FORCE_STUB. The legacy
// DONMAI_DAEMON_REAL_REGISTRATION env is also honoured: setting
// it to "0" / "false" / "off" / "no" forces stub mode for back-compat with
// existing test harnesses; any other non-empty value is treated as a no-op
// (real path, the new default).
//
// v0.4.1: real registration is now the default. Previously the
// daemon required DONMAI_DAEMON_REAL_REGISTRATION=1 in the launchd plist;
// without it, a fully-configured daemon silently fell back to stub mode.
func stubModeRequested() bool {
	if v := os.Getenv("DONMAI_DAEMON_FORCE_STUB"); v != "" {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "0", "false", "off", "no", "":
			// Explicit opt-out of stub mode; fall through.
		default:
			return true
		}
	}
	if v := os.Getenv("DONMAI_DAEMON_REAL_REGISTRATION"); v != "" {
		// Honour explicit "0" / "false" so the legacy plist export of
		// =0 still forces stub mode.
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "0", "false", "off", "no":
			return true
		}
	}
	return false
}

func makeStubJWT(workerID, hostname string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"stub","typ":"JWT"}`))
	payload := map[string]any{
		"sub":      workerID,
		"iss":      "rensei-daemon-stub",
		"iat":      time.Now().Unix(),
		"hostname": hostname,
		"stub":     true,
	}
	pbytes, _ := json.Marshal(payload)
	return "stub." + header + "." + base64.RawURLEncoding.EncodeToString(pbytes) + ".stub-signature"
}
