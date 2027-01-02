package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/executioncell"
	"github.com/RenseiAI/donmai/gateway"
	"github.com/RenseiAI/donmai/gateway/costfeed"
	internaldaemon "github.com/RenseiAI/donmai/internal/daemon"
	"github.com/RenseiAI/donmai/internal/statepath"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/rulesetsnapshot"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/conversation"
	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
	"github.com/RenseiAI/donmai/runtime/repokeeper"
	"github.com/RenseiAI/donmai/runtime/workarea"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// LandingWorkType is the poll WorkType wire value for a landing-run trigger:
// a poll item that asks the worker to land a queued proposal (the concurrent
// landing serializer in landing/) rather than to spawn an agent session.
//
// A landing-run item is routed out-of-band by Options.OnLandingWork when that
// hook is wired; with no hook set, no producer emits this WorkType today, so
// the value is inert.
const LandingWorkType = "landing-run"

// Options configure a Daemon.
type Options struct {
	// LocalRuntime supplies the shipped standalone file-queue implementation.
	LocalRuntime *LocalRuntimeOptions
	// SetupLocalRuntimeResolver supplies actual local setup observations.
	SetupLocalRuntimeResolver LocalRuntimeSetupResolver
	// ConfigPath is where to load / persist daemon.yaml. Defaults to
	// DefaultConfigPath().
	ConfigPath string
	// BinaryName is the invoking binary used in first-run wizard guidance.
	// Empty uses the standalone OSS default, donmai.
	BinaryName string
	// JWTPath is where to cache the runtime JWT. Defaults to
	// DefaultJWTPath().
	JWTPath string
	// OrchestratorHTTPClient is the caller-owned client for every outbound
	// orchestrator lane constructed by Daemon.Start: registration, runtime-token
	// refresh/full re-registration, heartbeat, and poll. The exact pointer is
	// passed through without cloning or mutation; embedders own its transport,
	// TLS, redirect, proxy, and timeout policy.
	//
	// Nil preserves each lane's existing generic OSS default client and timeout.
	OrchestratorHTTPClient *http.Client
	// SkipWizard, when true, prevents the interactive wizard from running
	// even when stdin is a TTY. The default config (or existing config) is
	// used instead.
	SkipWizard bool
	// SkipRegistration, when true, skips the registration call (used when
	// the daemon is being started in setup-only or config-only modes).
	SkipRegistration bool
	// SpawnerOptions overrides the default spawner options. The Projects
	// and MaxConcurrentSessions fields are populated automatically from
	// loaded config.
	SpawnerOptions SpawnerOptions
	// HTTPHost overrides the default control server bind address.
	HTTPHost string
	// HTTPPort overrides the default control server port.
	//
	// Zero means "ephemeral port": the listener binds 127.0.0.1:0 and
	// the kernel picks a free port. The effective bound port is then
	// available via Server.Addr() after Server.Start succeeds.
	// Production callers (afcli/daemon_run.go) substitute the
	// well-known DefaultHTTPPort (7734) themselves before constructing
	// Options so operator behaviour is preserved; the daemon library
	// itself does NOT auto-fill — leaving zero-as-ephemeral makes
	// parallel tests collision-free under -race.
	HTTPPort int
	// ControlToken is the per-install bearer credential the HTTP control
	// API requires on every mutating (non-GET) route. The production
	// entry point mints it into the state dir and loads it here; the
	// operator CLI reads the same file. The token does not travel in a
	// spawned session's environment (the env names are runner-only and
	// stripped from every worker environment, the daemon's inherited one
	// included); a same-user, unsandboxed session can still read the token
	// file itself.
	ControlToken string
	// ControlTokenPath is the resolved control-token file path the daemon
	// minted ControlToken into: the explicit file-env override when
	// absolute, else the host state home. The production entry point
	// resolves it the same way the operator CLI does and states here the
	// file the kernel resolves that path to (symbolic links and ".."
	// walked in order, never a lexical clean, which can name a different
	// file) so accept-time session details can carry it to the spawned worker,
	// whose seat confinement denies it outright. Empty (tests, embedders
	// that never set it) states nothing — the worker falls back to its
	// own environment resolution. The path is host topology, not a
	// credential: it is cleared from redacted detail reads like the
	// other host-path fields, and it never reaches a spawned session's
	// environment.
	ControlTokenPath string
	// RequireControlToken arms the mutating-route gate unconditionally.
	// With it set, an empty ControlToken (the token could not be minted
	// or read) makes every mutating control route refuse with 503 instead
	// of running unauthenticated: the gate fails closed, while read-only
	// GET routes and the rest of the daemon keep working. The production
	// entry point always sets it. Left false with an empty ControlToken,
	// the gate stays open — the legacy mode tests and harnesses rely on.
	RequireControlToken bool
	// PoolStatsProvider returns the current workarea pool snapshot. May be
	// nil — the /api/daemon/pool/stats endpoint will return an empty
	// snapshot in that case (acceptance criterion: pool integration is
	// optional in the runtime port; full WorkareaProvider wiring is future work).
	PoolStatsProvider PoolStatsProvider
	// EvictHandler handles pool eviction requests. May be nil; the endpoint
	// returns 501 in that case.
	EvictHandler EvictHandler
	// ProviderRegistry exposes the daemon's locally-registered AgentRuntime
	// providers (claude/codex/ollama/opencode/gemini/stub) to the
	// /api/daemon/providers* surface. May be nil — the endpoint will then
	// return an empty list with PartialCoverage=true, which is the correct
	// behaviour for a daemon that has not yet wired its runtime registry.
	// Wave 9 / ADR-2026-05-07-daemon-http-control-api.md §D4.
	ProviderRegistry ProviderRegistry
	// ExecutionPreflightStore durably records the initial ready receipt before
	// credential hooks or worker spawn. Receipt-bearing work fails closed when
	// either the compiler or this store is absent.
	ExecutionPreflightStore ExecutionPreflightStore
	// ExecutionPreflightRegistrar registers an execution-runtime-binding/v2
	// receipt with the controller after local fsync and before credentials or
	// spawn. Nil preserves the exact v1 path and truthfully advertises no v2
	// capability.
	ExecutionPreflightRegistrar ExecutionPreflightRegistrar
	// ExecutionRuntimeWorkerOwner, when non-nil, authoritatively decides whether
	// the exact organization and worker pair carried by receipt-bearing work is
	// a current registration owned by this daemon. A refusal never falls back to
	// the daemon's primary worker identity. Nil preserves the primary-only check.
	ExecutionRuntimeWorkerOwner func(organizationID, workerID string) bool
	// ExecutionPreflightConfigDir owns generic pre-registration config files.
	// Empty selects the daemon state root. Existing callers remain source-compatible.
	ExecutionPreflightConfigDir string
	// ProtectedRuntimeMCPHelperCommandBuilder is a trusted process-owned seam
	// that returns the exact helper command for an already-materialized token
	// file. Nil refuses v2 protected materialization. It is never wire input.
	ProtectedRuntimeMCPHelperCommandBuilder ProtectedRuntimeMCPHelperCommandBuilder

	// CodexOrphanSweeper reclaims crash/SIGKILL/restart leftovers under the
	// donmai-codex-home-*/donmai-codex-app-* naming fence, over every root
	// providercodex.DefaultCodexHomeRoots names — once per Start, after shim
	// adoption and before registration, then hourly via
	// startCodexOrphanSweepLoop — see sweepCodexOrphans.
	// Nil (the default every Start call gets unless a caller sets this field)
	// makes the sweep step a no-op: no os.TempDir() read, no delete inside a
	// session directory, no signal to a process. Only the production entry
	// point (afcli/daemon_run.go) sets it, to providercodex.SweepOrphans, so
	// a daemon built for real operator use always sweeps; a daemon built for
	// a test — including every test that predates this field and never
	// mentions it — never does.
	CodexOrphanSweeper CodexOrphanSweepFunc

	// ConversationDir is where the daemon keeps session conversation
	// records and their retained copies (see conversation.go). Empty means
	// conversations/ under the state home.
	ConversationDir string
	// conversationProcessGone replaces the harness liveness probe in tests.
	conversationProcessGone func(pid int) bool
	// conversationHostCredential replaces the host credential lookup in
	// tests, so they never read this host's login files.
	conversationHostCredential func(harness string, env map[string]string) conversation.Credential
	// conversationAdoptRoots replaces the directories an adopted codex
	// home must live under (default: the user's home and temp directories)
	// in tests.
	conversationAdoptRoots []string
	// conversationBranchProbe replaces the remote git branch probe during
	// resume preflight and claim admission in tests.
	conversationBranchProbe func(ctx context.Context, repoURL, branch string) (worktree.RemoteBranchStatus, error)
	// conversationWorktreeRoot replaces the worktrees root used by orphan
	// discovery in tests.
	conversationWorktreeRoot string
	// conversationNow replaces time.Now() in conversation tests.
	conversationNow func() time.Time
	// conversationMaxOrphanHomes and conversationMaxRolloutsPerHome override
	// the Codex orphan discovery scan bounds in tests.
	conversationMaxOrphanHomes     int
	conversationMaxRolloutsPerHome int
	// workerHostID replaces this host's worker host id lookup in tests.
	workerHostID func(orgID string) string

	// TempJanitor reclaims the temp artefacts probes, harness sessions and
	// the runner record under the system temp folder (tempown owner-tagged
	// names) once their owner process is gone — once per Start beside the
	// codex sweep, then hourly. Nil makes it a no-op; only the production
	// entry point (afcli/daemon_run.go) sets it, to tempown.Sweep.
	TempJanitor TempJanitorFunc

	// TrustLedgerSweeper undoes seeded workspace-trust entries whose owning
	// session is no longer live, once per Start, after shim adoption and
	// before registration — see sweepSeededTrustLedger. Nil (the default
	// every Start call gets unless a caller sets this field) makes the
	// sweep step a no-op. Only the production entry point
	// (afcli/daemon_run.go) sets it, to
	// providerclaude.SweepSeededTrustForConfigHome, so a daemon built for
	// real operator use always sweeps; a daemon built for a test never does.
	TrustLedgerSweeper TrustLedgerSweepFunc

	// QuotaProbeBinaries names the harness CLIs the live quota probes
	// shell out to, keyed by harness ("codex", "claude", "muse" —
	// see agent.UsageHarnessCodex / agent.UsageHarnessClaude /
	// agent.UsageHarnessMuse). Empty (the
	// default every Start call gets unless a caller sets this field)
	// disables that harness's probe: the quota cache then moves only
	// on worker-reported stream updates. Only the production entry
	// point (afcli/daemon_run.go) sets this, resolved from PATH, so
	// a daemon built for real operator use probes its host logins
	// while a daemon built for a test — including every test that
	// predates this field and never mentions it — never shells out
	// to a real harness login. An embedding binary may pass
	// afcli.ResolveQuotaProbeBinaries() to resolve the same set from
	// PATH for its own daemon.
	QuotaProbeBinaries map[string]string

	// ObservationPolicyDir holds each registration's last applied
	// observations.policy push, so a restarted daemon keeps enforcing it.
	// Empty (the default for every test and embedder that does not set it)
	// keeps pushed policy in memory only. The production entry point
	// (afcli/daemon_run.go) sets it under the state home.
	ObservationPolicyDir string

	// AntigravityStateDir holds the Antigravity login's persisted refusal
	// (login-refused.json) and last program start (last-start.json), so a
	// restarted daemon still runs no read of a refused account until a
	// local rescan asks to retry it, and keeps the five-minute read gap. Empty (the default for every
	// test and embedder that does not set it) keeps the refusal in memory
	// only. The production entry point (afcli/daemon_run.go) sets it under
	// the state home.
	AntigravityStateDir string

	// EnableSubscriptionWindowExhaustionRefusal arms the subscription-window
	// exhaustion claim admission: the host-wide pre-claim gate consulted by
	// claimSuspended and the per-item typed refusal in handlePollWorkItem.
	// Off by default (the zero value): with the flag off the host behaves
	// exactly as before the refusal existed — the quota snapshot never
	// suspends claiming and an exhausted host-session item is admitted, so
	// every existing deployment is byte-identical until its coordinator can
	// consume the typed subscriptionWindowExhausted NACK member (older
	// coordinators count claim-then-NACK round trips toward terminalization).
	// Enable it only once the coordinator exempts the typed exhaustion NACK
	// from that accounting and requeues at the carried reset instant.
	EnableSubscriptionWindowExhaustionRefusal bool

	// RulesetSnapshot, when non-nil, wires the daemon to a configured
	// ruleset-snapshot source: a signed, versioned bundle the daemon
	// polls, verifies (Ed25519 + content hash), and caches to disk,
	// consulted by the claim path when a live ClaimGateProvider is unset or
	// fails — fail-static within the client's configured TTL, a loud typed
	// refusal past it (see FailStaticClaimGateProvider). Nil (the default)
	// keeps every existing single-machine/self-hosted deployment
	// byte-identical: no snapshot source, no behaviour change. An
	// embedding platform constructs a *rulesetsnapshot.Client with its OWN
	// Endpoint URL / trusted key(s) / JWKS and injects it here — this
	// package never hardcodes or guesses a platform URL. The embedder also
	// owns keeping it warm (rulesetsnapshot.Client.Start or its own
	// periodic Refresh); the daemon only ever reads Current().
	RulesetSnapshot *rulesetsnapshot.Client

	// SessionShim configures per-session shim ownership and daemon adoption
	// (ADR-2026-08-17). The zero value keeps adoption DISABLED, which is §D11
	// step 1 of the ADR's own migration law — a daemon that never sets this
	// behaves exactly as it did before shim ownership existed.
	SessionShim SessionShimConfig

	// SessionShimStandDown makes this daemon DECLARE the absence of a shim
	// composition on registration and refresh, instead of saying nothing:
	// SessionShimStandDownAttestation() rides the normal worker registration.
	//
	// It is for an embedder whose composition is conditional. A host that has
	// attested support before is expected to keep repeating that attestation,
	// so a control plane may read silence from it as a conflict rather than as
	// a stand-down — and a registration that cannot complete takes the whole
	// daemon down with it, not just the feature that failed to compose. An
	// embedder that offers the shim conditionally therefore sets this whenever
	// its composition is not active.
	//
	// Off by default: a daemon that never composes a shim at all keeps sending
	// the pre-session-shim request bytes, with no sessionShimSupported key.
	// Setting it while SessionShim composes a real attestation is a
	// contradiction and fails at New — the two states cannot both be true, and
	// silently preferring one would make the wire disagree with the config.
	SessionShimStandDown bool

	// SessionShimPendingSetup announces that a session setup will be installed
	// after Start (InstallSessionShimComposition). It goes with
	// SessionShimStandDown. From its start the daemon then holds the sessions a
	// predecessor released, instead of leaving them to their orphan deadline
	// while the setup is prepared. Call AbandonSessionShimSetup when none will
	// follow after all.
	//
	// Nil means that no setup is announced and nothing is held.
	SessionShimPendingSetup *SessionShimPendingSetup

	// EnableGateway starts the translating-gateway loopback host (the
	// ModelEndpoint host kind "gateway", ADR-2026-07-24 / 08) alongside the
	// daemon. Off by default: the gateway is experimental at M1 and is only
	// reached once a resolver routes a gateway cell to it, so a pure-OSS daemon
	// that never sets this is byte-identical to today. When off,
	// GET /api/daemon/gateway reports enabled:false.
	EnableGateway bool

	// Version overrides the package-level `Version` for status reporting.
	// Empty falls back to the package var (which itself defaults to "dev"
	// unless the build injected via -ldflags). Downstream embedders that
	// ship their own binary (e.g. the rensei daemon) should set this to
	// their own version string so /api/daemon/status reports the
	// running binary, not whatever string donmai's vendored
	// source had at the time.
	Version string

	// WorkerCapabilitiesFunc returns the worker capability flags the daemon
	// advertises on each claimed session's SessionDetail (e.g.
	// "deterministic-landing"). It is consulted once per claimed poll item in
	// the primary poll loop and the result is threaded via
	// WithWorkerCapabilities so the runner can gate adapter-dependent
	// behaviour.
	//
	// Nil ⇒ no capabilities are advertised: the SessionDetail is built with
	// no capability option, which is byte-identical to today's behaviour
	// (Capabilities stays nil, every flag reads false). This keeps mixed
	// binary versions safe — an older embedder that never sets this is
	// unaffected. Embedders that want to advertise capabilities supply a
	// func that returns a non-empty map.
	WorkerCapabilitiesFunc func() map[string]bool

	// RegistrationCapabilities is the flat capability-tag list advertised at
	// REGISTRATION time (distinct from WorkerCapabilitiesFunc, which is the
	// typed per-session map). The coordinator persists it and gates its
	// capability-keyed claim lanes against it (kg-extraction, the landing
	// lane's "merge-queue").
	//
	// Nil ⇒ the base substrate set ({local,sandbox,workarea}). Embedders that
	// want the worker to receive another capability-gated lane supply the full
	// tag list here (e.g. a downstream embedder appends "merge-queue").
	//
	// Either way the tags for the lanes the poll service itself executes are
	// appended on top (see effectiveRegistrationCapabilities) — an embedder can
	// neither forget them nor advertise them without the executor, because the
	// executor is wired by the poll service, not by the embedder.
	RegistrationCapabilities []string

	// ExecutionSecurityEnforcement is this host's execution-security
	// attestation (004-sandbox-capability-matrix.md
	// executionSecurityEnforcement): per substrate dimension, the strongest
	// level the executor enforces around the harness. It is
	// embedder-attested: a level above index 0 must be backed by the
	// embedder's own negative probe on its exact executor version. Nil means
	// the daemon applies no containment and attests index 0 on every
	// dimension. Only an attested isolation boundary (os-sandbox or
	// stronger) lets a registration advertise the "sandbox" capability.
	ExecutionSecurityEnforcement *agent.ExecutionSecurityEnforcement

	// OnLandingWork handles a landing-run poll item (WorkType ==
	// LandingWorkType) out-of-band from the session-spawn path. The whole
	// PollWorkItem is passed so the handler can route by tenant
	// (OrganizationID, Repository) and read any trigger context it needs
	// without a separate fetch.
	//
	// When set, a landing-run item is dispatched to this hook and never
	// becomes a session or counts toward the concurrency quota; the handler's
	// error (if any) is logged best-effort and the poll item is reported
	// handled.
	//
	// Nil ⇒ landing-run items fall through to the normal session-spawn path
	// unchanged. No producer emits LandingWorkType today, so a nil hook leaves
	// the poll path byte-identical to current behaviour.
	OnLandingWork func(ctx context.Context, item PollWorkItem) error

	// GitAuth is the per-invocation git auth resolver an embedder supplies to
	// drive the credential-hardening seam. Given the repo URL a git invocation
	// is about to touch, it returns the HTTP authorization header to inject
	// (e.g. "Authorization: Bearer <token>" or "AUTHORIZATION: basic <base64>")
	// and whether the OS credential helper must be suppressed.
	//
	// Suppressing the credential helper resets git's credential.helper list to
	// empty so no keychain get/store runs — this is what avoids the blocking
	// GUI popup ("A keychain cannot be found to store …") that hangs a daemon
	// running under launchd with no logged-in keychain session. Injecting the
	// header lets auth travel per invocation instead of being baked into the
	// persisted remote URL, so the token never lands in .git/config.
	//
	// The daemon passes this resolver to the repository keeper and move
	// checkpoint operations. With no resolver, checkpoints use the same
	// URL-scoped inherited authorization as publication.
	//
	// The agent subprocess constructs its own worktree Manager. Embedders
	// must configure runtime/worktree.Options.GitAuth separately there.
	GitAuth GitAuth

	// RepoKeeperScope resolves the credential scope for one remote for the
	// per-host repository keeper (see repo_keeper.go), beside GitAuth: GitAuth
	// mints the per-invocation credential, this seam names the isolation
	// boundary the resulting mirror belongs to. Nil means DefaultRepoKeeperScope
	// (one host-wide scope), so one remote maps to exactly one mirror on this
	// machine. An embedder that isolates mirrors per tenant supplies its own
	// resolver; the keeper still records only the scope digest, never the
	// scope value or the remote URL.
	RepoKeeperScope RepoKeeperScopeFunc
}

// GitAuth is the per-invocation git auth resolver an embedder supplies via
// Options.GitAuth. See that field's documentation for the full contract. It
// mirrors runtime/worktree.GitAuth — the type is restated here so the daemon's
// public surface does not force a runtime/worktree import on consumers that
// only construct Options.
type GitAuth func(ctx context.Context, repoURL string) (authHeader string, suppressHelper bool, err error)

// ProtectedRuntimeMCPHelperCommandBuilder returns the exact UTF-8 helper
// command for one absolute managed token-file path. Runtime wiring supplies the
// real shared builder in a later unit; nil keeps v2 inactive.
type ProtectedRuntimeMCPHelperCommandBuilder func(tokenFilePath string) (string, error)

// PoolStatsProvider returns a workarea pool snapshot.
type PoolStatsProvider interface {
	Stats(ctx context.Context) (*afclient.WorkareaPoolStats, error)
}

// EvictHandler executes a pool eviction request and returns the response.
type EvictHandler interface {
	Evict(ctx context.Context, req afclient.EvictPoolRequest) (*afclient.EvictPoolResponse, error)
}

// ProviderRegistry is the minimal read-only view of the runner's in-process
// AgentRuntime registry the /api/daemon/providers handler consumes. The
// daemon imports a satisfying type from runner.Registry — the interface
// keeps this package free of a runner import cycle. (Wave 9 / A1.)
type ProviderRegistry interface {
	// Names returns the sorted list of registered provider name strings.
	// Each name is the canonical agent.ProviderName string (e.g. "claude",
	// "codex"). Order is stable across calls.
	Names() []string
	// Capabilities returns the typed capability struct serialised to a
	// flat map[string]any for the named provider. ok is false when the
	// provider is not registered. The map shape matches the JSON encoding
	// of agent.Capabilities so the wire shape on /api/daemon/providers
	// matches the contract.
	Capabilities(name string) (caps map[string]any, ok bool)
}

// explicitSelectionOnlyRegistry is the optional ProviderRegistry surface
// naming providers a session reaches only by naming them; nothing picks
// them as a default.
type explicitSelectionOnlyRegistry interface {
	ExplicitSelectionOnly(name string) bool
}

// WorkareaCapabilityProvider is the optional exact-executor registration
// surface. Registries that do not implement it advertise no session-root-v1
// capability and remain valid for singular legacy work.
type WorkareaCapabilityProvider interface {
	WorkareaExecutorCapabilities() []workarea.ExecutorCapabilityAttestation
}

// ExecutionPreflightProvider is optionally implemented by ProviderRegistry.
// The raw SessionDetail JSON lets the runner adapter consume the same immutable
// operational bytes without introducing a daemon -> runner dependency.
type ExecutionPreflightProvider interface {
	PreflightExecution(detailJSON json.RawMessage) (json.RawMessage, error)
}

// ExecutionPreflightConfigRequirementProvider optionally resolves trusted,
// closed common-config requirements after host compilation and before the same
// receipt registration. Nil/empty preserves host-adaptation/v1 exactly.
type ExecutionPreflightConfigRequirementProvider interface {
	ResolveExecutionPreflightConfigRequirements(detailJSON json.RawMessage, compiledReceipt json.RawMessage) ([]executioncell.PreflightConfigRequirementV1, error)
}

// ExecutionPreflightProtectedRuntimeMCPRequirementProvider optionally resolves
// one exact protected HTTP MCP configuration after host compilation.
type ExecutionPreflightProtectedRuntimeMCPRequirementProvider interface {
	ResolveExecutionPreflightProtectedRuntimeMCPRequirements(detailJSON json.RawMessage, compiledReceipt json.RawMessage) ([]executioncell.ProtectedRuntimeMCPConfigRequirementV1, error)
}

// ExecutionPreflightProtectedRuntimeMCPRequirementV2Provider additively
// resolves the closed v2 requirement. A provider returning both revisions is
// ambiguous and denied before materialization.
type ExecutionPreflightProtectedRuntimeMCPRequirementV2Provider interface {
	ResolveExecutionPreflightProtectedRuntimeMCPRequirementsV2(detailJSON json.RawMessage, compiledReceipt json.RawMessage) ([]executioncell.ProtectedRuntimeMCPConfigRequirementV2, error)
}

// ExecutionPreflightReplayValidator re-applies canonical sibling/profile
// reconciliation to retained receipt bytes without compiling or replacing the
// original plan.
type ExecutionPreflightReplayValidator interface {
	ValidateRetainedExecution(detailJSON json.RawMessage, receipt json.RawMessage) error
}

// ClaimGateProvider is optionally implemented by ProviderRegistry. It lets the
// daemon re-run the execution-cell narrow-only claim gate
// (ADR-2026-08-05-versioned-execution-cell-and-session-reference.md D4)
// against THIS host's own local reality before accepting a claim-bound
// admission, instead of trusting an upstream-supplied ClaimReceipt at face
// value. cellJSON is the canonical bytes of the admitted, claim-bound
// ResolvedExecutionCell; the returned bytes must decode into an
// executioncell.ClaimLocalReality. The daemon — not the provider — runs
// executioncell.EvaluateClaim over the result, so the narrow-only invariant is
// enforced in exactly one place regardless of which provider is wired.
type ClaimGateProvider interface {
	ResolveClaimLocalReality(cellJSON json.RawMessage) (json.RawMessage, error)
}

// ExecutionPreflightStore durably persists immutable host adaptation receipts.
type ExecutionPreflightStore interface {
	Persist(sessionID string, receipt json.RawMessage) error
}

type lifecycleKind uint8

const (
	lifecycleStart lifecycleKind = iota + 1
	lifecycleRestartPrepare
	lifecycleUpdate
	lifecycleDrain
	lifecycleStop
	lifecyclePause
	lifecycleResume
)

// lifecycleLease identifies the one operation currently allowed to advance the
// daemon lifecycle. Its done channel lets later callers wait without holding
// lifecycleMu across any blocking work.
type lifecycleLease struct {
	id   uint64
	kind lifecycleKind
	done chan struct{}
}

// manualDrainGeneration is one operator drain's wait. Cancelling ctx ends the
// wait and withdraws any pending terminate-after deadline; the cause explains
// why to the waiting caller.
type manualDrainGeneration struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
}

// Reasons an operator drain stopped waiting without terminating work.
var (
	errDrainSuperseded       = errors.New("drain superseded by a newer lifecycle request; no session was terminated")
	errDrainCanceledByPause  = errors.New("drain canceled by pause; no session was terminated")
	errDrainCanceledByResume = errors.New("drain canceled by resume; no session was terminated")
	errDrainFinished         = errors.New("drain finished")
)

// errDrainTerminateDeadline marks the only cause that may terminate sessions:
// an explicitly requested terminate-after deadline elapsing. It wraps
// context.DeadlineExceeded so callers matching on it keep working.
var errDrainTerminateDeadline = fmt.Errorf("explicit drain terminate deadline elapsed: %w", context.DeadlineExceeded)

// stopGeneration persists from the first Stop attempt until terminal
// completion. Incomplete attempt errors deliberately do not belong here: a
// later bounded Stop call may finish the same generation successfully.
type stopGeneration struct {
	id          uint64
	terminal    bool
	terminalErr error
}

// Daemon is the top-level supervisor. It owns the loaded Config, the
// HeartbeatService, the WorkerSpawner, and (optionally) the AutoUpdater.
type Daemon struct {
	opts Options

	mu        sync.RWMutex
	state     atomic.Value // State
	config    *Config
	workerID  string
	jwt       string
	startedAt time.Time
	// shimIdentityRef holds the durable-session tuple this process presents:
	// the composed configuration and the controller id / host attestation
	// derived from it. It is a pointer swapped wholesale, never mutated in
	// place, so every reader sees one coherent generation and a composition
	// installed after New (InstallSessionShimComposition) cannot race the
	// readers that were already consulting the previous one.
	shimIdentityRef atomic.Pointer[sessionShimIdentity]
	// installingComposition admits exactly one deferred composition install at
	// a time.
	installingComposition atomic.Bool
	// sessionShimReadinessWithdrawn is the single dynamic admission fence shared
	// by heartbeat capacity, poll/claim, and Daemon.AcceptWork. It flips before
	// the lifecycle state/spawner are closed and clears only after a newly
	// acknowledged exact recovery heartbeat.
	sessionShimReadinessWithdrawn atomic.Bool
	// sessionShimProofWithdrawn records that a definite proof-v2 not-ready is
	// among the reasons the fence above is raised, even when a publication
	// raised it first. A re-adoption that repairs a failed activation may cross
	// a fence raised only by that failure, never one this flag stands behind.
	sessionShimProofWithdrawn atomic.Bool
	// sessionShimDurabilityRefusal retains WHY this host's durable sessions are
	// off when a boot adoption batch was refused unresolvably. A boolean
	// posture with no reason on any operator surface is what sent an operator
	// to the process log of a host that had already lost the feature — see
	// session_shim_boot_tolerance.go.
	sessionShimDurabilityRefusal atomic.Pointer[SessionShimDurabilityRefusal]
	// sessionShimSetupFailure is the last error of a setup that failed for every
	// session, or nil.
	sessionShimSetupFailure atomic.Pointer[string]
	// sessionShimSetupMu orders the end of a setup attempt against
	// AbandonSessionShimSetup, so that exactly one of them releases the hold.
	sessionShimSetupMu sync.Mutex

	// readinessMu guards readinessCache; readinessResolveMu single-flights the
	// resolution itself. The resolver is embedder code and is called under
	// neither of them held together with the cache lock — see
	// sessionShimReadinessWithin.
	readinessMu        sync.Mutex
	readinessResolveMu sync.Mutex
	readinessCache     sessionShimReadinessCache
	// readinessCalls holds the one outstanding resolver call per authority;
	// guarded by readinessCallMu. See joinSessionShimReadinessCall.
	readinessCallMu sync.Mutex
	readinessCalls  map[string]*sessionShimReadinessCall
	// readinessEstablished records that a readiness resolution has produced a
	// definite answer — ready or not-ready — at least once in this process. It
	// is set under readinessMu and never cleared. The non-withdrawal rule is
	// about not withdrawing a readiness this host already ESTABLISHED, so
	// before that first answer an unknown fails closed instead.
	readinessEstablished bool

	// capabilitySet holds the substrate capabilities detected at startup.
	// It is populated before registration so the provides[] array can be
	// sent to the platform. Exposed via GET /api/daemon/capabilities.
	// (ADR-2026-05-12-capacity-pools-and-substrate-resolution.md §H.)
	capabilitySet *internaldaemon.CapabilitySet

	// lanesMu guards spawner and heartbeat. Start sets them while adopted
	// sessions already run, and one that ends then reads them on its own
	// goroutine. Read them with Spawner and heartbeatService. Nothing is called
	// under this lock, so it may be taken under any other.
	lanesMu   sync.RWMutex
	heartbeat *HeartbeatService
	poller    *PollService
	spawner   *WorkerSpawner

	// repoKeeper is the per-host repository keeper (see repo_keeper.go). It is
	// constructed in Start from the process-level RepoKeeper settings and the
	// Options.RepoKeeperScope seam; nil until then. Callers degrade to a plain
	// clone while it is nil, disabled, or still reconciling.
	repoKeeper *RepoKeeper

	// quota is the subscription quota-snapshot cache behind the
	// heartbeat quota field: one entry per signed-in account. Probes
	// fire at most every 5 minutes per provider; failed probes keep
	// the last good windows.
	quota *quotaState

	// quotaPoller runs the live quota probes that fill the cache
	// above: one codex `account/rateLimits/read` and one claude usage
	// read per probe interval, plus the worker-reported stream
	// updates the usage route folds in. Nil until Start wires it;
	// stopped by Stop.
	quotaPoller *quotaPoller

	moveInProgressMu sync.Mutex
	moveInProgress   map[string]bool
	// keptMoves names, per session, the checkpoints that its moves left on the
	// remote. In memory only: after a restart no reply repeats them.
	keptMoves map[string][]worktree.KeptMoveCheckpoint
	// Checkpoint overrides isolate deadline tests from Git.
	movePublish func(context.Context, string, string, worktree.CreateMoveCheckpointOptions) (*worktree.MoveCheckpointResult, error)
	moveRefresh func(context.Context, string, worktree.MoveCheckpointResult, worktree.CreateMoveCheckpointOptions) (worktree.MoveCheckpointResult, error)

	// observationScan bounds host-observation rescans and remembers the
	// last two completed scans for the new marks.
	observationScan observationScanner

	// observationPolicies holds each registration's pushed observed-item
	// policy (observations.policy), applied at claim time.
	observationPolicies observationPolicies

	// antigravityRuns is the Antigravity login's one read in flight and
	// the daemon lifetime it runs under (antigravity_observation.go).
	antigravityRuns antigravityRunner

	// credentials is the single refresher every lane draws its worker identity
	// from, constructed in Start once registration has produced one. A durable-
	// session composition that lands after startup re-declares this daemon's
	// host attestation through it, so the declaration reaches the control plane
	// on the identity the lanes are already presenting rather than minting a
	// competing one.
	credentials *CredentialRefresher
	// registrationReloadCtx is canceled when draining starts. A queued YAML or
	// mutation re-registration cannot publish credentials after Stop.
	registrationReloadCtx    context.Context
	registrationReloadCancel context.CancelFunc
	// identityUse is read-held by every step that presents the worker identity in
	// more than one request. A report of dead sessions can replace the identity,
	// so it runs only when nobody holds the lock, and only ever tries it. Never
	// wait for it while holding another lock.
	identityUse sync.RWMutex
	// directWatchDone closes when the watcher of the direct session list ends.
	directWatchDone <-chan struct{}

	// shims is the daemon's live view of per-session shim ownership: which
	// shims it adopted at startup, which it quarantined, and the restart fence
	// it holds. Non-nil from New onward so every accessor is lock-safe without a
	// nil dance at each call site.
	shims *sessionShimState

	// shimScope is the host facts the shim launch gate and the seat read-back
	// consult. The zero value is production (see shimScopeProbe); tests set it
	// on their own daemon instead of a package variable, so parallel suites
	// never race on it.
	shimScope shimScopeProbe
	// shimSeatReports caches each adopted or quarantined seat's report, read
	// once per launch incarnation (see shimSeatReport).
	shimSeatReports shimSeatReportCache

	// gateway is the translating-gateway loopback host, started in Start when
	// Options.EnableGateway is set and torn down in Stop. Nil when disabled.
	// gatewayLedger is the cost-ledger path reported by /api/daemon/gateway.
	gateway       *gateway.Gateway
	gatewayLedger string

	// tokenRefresher proactively re-mints the runtime JWT before expiry
	// so the reactive 401 paths in heartbeat/poll stay quiet backstops.
	// Nil for stub registrations and when registration is skipped.
	tokenRefresher *tokenRefresher

	// lastHostStatus stores the most recent hostStatus the platform sent
	// in a heartbeat response. The pool-deleted / pool-disabled signals
	// surface here so af daemon stats can show "your pool was deleted —
	// re-register against pool X" without parsing daemon.log. Phase 2e.
	lastHostStatus *HostStatusDetail

	// yamlWatcherStop is the cancel function for the goroutine
	// that hot-reloads daemon.yaml on direct edits. Phase 3b — nil when
	// either ConfigPath is empty or the watcher failed to start.
	yamlWatcherStop func()

	// yamlReloadMu serializes whole onYamlChanged reloads, including the
	// registration-token prove round trip that runs with d.mu released:
	// without it two file writes landing inside one round trip validate
	// against the same filed generation, and the older commit wins the
	// filed pointer while the refresher holds the newer one (a revert
	// landing mid-flight is lost the same way). The second reload waits,
	// then validates against the committed state. Taken before d.mu and
	// never held across anything that calls back into onYamlChanged.
	yamlReloadMu sync.Mutex

	// sessionDetails stores the per-session payload the spawner
	// hands out to `donmai agent run` workers via the local control
	// HTTP API at /api/daemon/sessions/<id>.
	sessionDetails *sessionDetailStore
	// admitting holds the ids of the sessions being admitted right now.
	admitting sync.Map

	// conversations is the conversation store (conversation.go), created
	// on first use.
	conversationsOnce     sync.Once
	scratchWarning        sync.Once
	seenShimRegistries    sync.Map // configured registry paths observed during this daemon lifetime
	codexSweepWarning     sync.Once
	conversationSweepDone chan struct{}
	conversations         *conversation.Store
	// conversationLocks serializes claim-time orphan adoption and successor
	// admission per predecessor session id.
	conversationLocksMu sync.Mutex
	conversationLocks   map[string]*predecessorLock

	// controlURL is the base URL of the local control API above, published by
	// Server.Start once the listener has bound. Workers this daemon spawns are
	// told this address explicitly — see control_url.go.
	controlURL atomic.Pointer[string]

	// Gated control startup is optional. Metadata is guarded by lifecycleMu;
	// no-server embedders retain immediate polling after initialization.
	controlStartup     *controlStartupBarrier
	pollStartupContext context.Context
	localRuntime       atomic.Pointer[localRuntime]

	// routingTraces is the in-process record of cross-provider
	// scheduler decisions. The /api/daemon/routing/* surface reads
	// this; future wave wires the scheduler's RecordDecision hook
	// into it. (Wave 9 / A4 — ADR-2026-05-07-daemon-http-control-api.md
	// §D4.)
	routingTraces *RoutingTraceStore

	// workareaArchive is the on-disk archive registry powering the
	// /api/daemon/workareas* surface. Lazily constructed on first
	// access; tests inject directly via SetWorkareaArchiveRegistry.
	// Wave 9 / Track A3.
	workareaArchive *WorkareaArchiveRegistry

	// lifecycleMu is a metadata-only ownership registry. It must never be held
	// across registration, draining, polling, callbacks, or update work: callers
	// that encounter an active generation wait on its lease with their own context.
	lifecycleMu     sync.Mutex
	lifecycleOwner  *lifecycleLease
	nextLifecycleID uint64
	stopGen         *stopGeneration
	doneCh          chan struct{}
	doneOnce        sync.Once

	// manualDrain is the operator drain currently waiting for sessions to
	// finish, guarded by lifecycleMu. It does not hold the lifecycle lease
	// while it waits, so Pause, Resume, and a newer drain can cancel it.
	manualDrain *manualDrainGeneration

	// drainMode records the active drain sub-mode ("all" or "direct_owned")
	// while State is StateDraining. Written under lifecycleMu (or cleared by
	// setState when leaving StateDraining); read lock-free via DrainMode.
	drainMode atomic.Value // afclient.DrainMode

	// schedulerDrainActive is true while the auto-update scheduler owns a
	// direct_owned drain waiting for residual direct-owned sessions to exit.
	// Guarded by lifecycleMu. Operator actions (Pause, Resume, manual Drain,
	// Stop) cancel it and always win over the scheduler.
	schedulerDrainActive bool
	schedulerDrainCancel context.CancelFunc

	// stopAttemptBeforeRelease is a package-private test seam. Production leaves
	// it nil; tests use it to prove a completed incomplete attempt cannot race a
	// later Stop attempt's terminal publication.
	stopAttemptBeforeRelease func(error)
	// runPreparedUpdate is a package-private test seam for the HTTP handoff from
	// synchronous restart preparation into asynchronous update work.
	runPreparedUpdate func(context.Context, AutoUpdateConfig, string) (*UpdateResult, error)
	// beforeRestoreAdoptedDetail is a package-private test seam that runs
	// between the credential snapshot and sessionDetails.restoreAdopted.
	// Production leaves it nil.
	beforeRestoreAdoptedDetail func()

	// autoUpdateScheduler is the opt-in scheduled-update loop (see
	// auto_update_scheduler.go). Nil unless Start opted in; Stop tears it
	// down. It adds no lifecycle state — attempts reuse the existing
	// running/draining/updating transitions via Daemon.Update.
	autoUpdateScheduler *autoUpdateScheduler
	// autoUpdateClock and autoUpdateRunBound are test seams for the
	// scheduler: a controllable clock and a shortened post-drain run
	// budget. Zero values select the production system clock and the
	// 5-minute run bound; production code never sets them.
	autoUpdateClock    updateClock
	autoUpdateRunBound time.Duration
	// autoUpdateRestartHook, when non-nil, replaces the production
	// process exit after a successful scheduled swap. Production leaves
	// it nil so the swap hands off to the supervisor via ExitCodeRestart;
	// tests inject a recorder so the restart handoff is observable
	// without exiting the test process.
	autoUpdateRestartHook func()

	stopCallers stopCallers
	// stopWindowOverride replaces the session part of a stop in tests.
	stopWindowOverride *stopWindow
	// autoUpdateVerifier, when non-nil, overrides the default sigstore
	// verifier the production updater builds from the snapshot config.
	// Production leaves it nil; hermetic tests inject a pass-through so
	// the production swap path (including the post-swap fence) is
	// exercisable without a real signed bundle.
	autoUpdateVerifier BinaryVerifier
	// autoUpdateBinaryPath, when non-empty, overrides the updater's
	// current-binary resolution. Production leaves it empty so the
	// running executable is swapped; tests point it at a temp file so a
	// successful production swap never touches the test binary.
	autoUpdateBinaryPath string
	// updateSwapApplied latches when a scheduled Update swaps a newer binary to
	// disk (Updated=true) with a still-valid restart permission. It is set
	// while the update lifecycle lease is still held, before finish releases
	// it, so a concurrent Resume that acquires the lease afterwards observes
	// it and refuses: new work must not be admitted after the snapshot that
	// authorized the impending restart. It is cleared again only when the
	// post-swap handoff finds the retained permission already expired: the
	// swap stays on disk but no restart is owned, so the fence must not
	// strand later ticks or explicit prepare/resume. The process exits (or
	// the test hook records) with the daemon draining; a latched flag never
	// clears except through that expired-handoff recovery.
	updateSwapApplied atomic.Bool

	// Landing callbacks are independent of worker spawning, so they have their
	// own admission, cancellation, and completion ownership. landingDone is the
	// active callback generation's single completion signal; it starts closed and
	// is replaced only on a 0 -> 1 admission transition.
	landingMu       sync.Mutex
	landingCtx      context.Context
	landingCancel   context.CancelFunc
	landingStopping bool
	landingActive   int
	landingDone     chan struct{}

	// wakeLedger records which wedge-remediation rungs a session has already
	// received, so an at-least-once redelivery is not replayed into a live
	// terminal and rung 2 cannot precede rung 1. See mutation_session_wake.go.
	wakeLedger       wakeLedger
	preflightConfigs *preflightConfigRegistry

	// hostUpgradeMu guards the consented host-upgrade request state below.
	// It is never held across lifecycle waits, config writes, preflight or
	// update execution: the heartbeat path only records intent here and hands
	// bounded execution to a background goroutine, so a delayed update
	// cannot block the next beat.
	hostUpgradeMu       sync.Mutex
	hostUpgradeInFlight map[string]struct{}
	hostUpgradeCancels  map[string]context.CancelFunc
	hostUpgradeDone     map[string]hostUpgradeOutcome
	hostUpgradeLoaded   bool
	// hostUpgradeDurableBroken is set when the durable outcome file cannot
	// be read (corrupt/unreadable) or cannot be written. While set, new
	// swaps refuse without running: a lost durable record must never cause
	// a restart plus redelivery to run a second swap.
	hostUpgradeDurableBroken bool
	hostUpgradeDurableError  string

	// systemUpdateMu guards the in-memory platform-provided update-defaults
	// snapshot consumed from the heartbeat reply. It is never persisted to
	// the local config file and never takes part in config writes: the
	// effective resolver reads it alongside the local file on every use.
	systemUpdateMu   sync.Mutex
	systemUpdate     SystemUpdateDefaults
	systemUpdateDiag string

	// managedTrustMu synchronizes managed update-trust replacement with
	// verification so the updater sees either the complete old pair or
	// the complete new pair. Writers (heartbeat projection application)
	// take the write lock; verifier derivation takes the read lock and
	// copies the active pointer before building the verifier outside it.
	managedTrustMu            sync.RWMutex
	managedTrustActive        *managedUpdateTrustPolicy
	managedTrustBlocked       bool
	managedTrustBlockedReason string
	managedTrustLoaded        bool
}

// New constructs a Daemon. Call Start() to bring it online.
func New(opts Options) *Daemon {
	if opts.ConfigPath == "" {
		opts.ConfigPath = DefaultConfigPath()
	}
	if opts.JWTPath == "" {
		opts.JWTPath = DefaultJWTPath()
	}
	if opts.HTTPHost == "" {
		opts.HTTPHost = DefaultHTTPHost
	}
	if opts.ExecutionPreflightStore == nil {
		opts.ExecutionPreflightStore = NewFileExecutionPreflightStore(
			statepath.Resolve("adaptation-receipts", "/tmp/.donmai/adaptation-receipts"),
		)
	}
	if opts.ExecutionPreflightConfigDir == "" {
		opts.ExecutionPreflightConfigDir = statepath.Resolve("preflight-config", "/tmp/.donmai/preflight-config")
	}
	// Note: HTTPPort=0 is intentionally NOT auto-filled to
	// DefaultHTTPPort here — callers that want the well-known 7734
	// port (the cobra `donmai daemon run` entry point) substitute it
	// themselves before constructing Options. Leaving zero-as-
	// ephemeral here lets parallel tests bind 127.0.0.1:0 and have
	// the kernel pick free ports, eliminating the port-7734 bind
	// flake observed under -race when many tests share the default.
	landingCtx, landingCancel := context.WithCancel(context.Background())
	landingDone := make(chan struct{})
	close(landingDone)
	d := &Daemon{
		opts:             opts,
		doneCh:           make(chan struct{}),
		landingCtx:       landingCtx,
		landingCancel:    landingCancel,
		preflightConfigs: newPreflightConfigRegistry(),
		landingDone:      landingDone,
		sessionDetails:   newSessionDetailStore(),
		routingTraces:    NewRoutingTraceStore(DefaultRoutingRingBufferSize),
		shims:            newSessionShimState(),
		quota:            &quotaState{},
	}
	d.shimIdentityRef.Store(newSessionShimIdentity(&d.opts.SessionShim, opts.SessionShimStandDown))
	if opts.RulesetSnapshot != nil {
		snapshotClient := opts.RulesetSnapshot
		d.routingTraces.SetSnapshotStatusFunc(func() (afclient.RulesetSnapshotStatus, bool) {
			return rulesetSnapshotWireStatus(snapshotClient)
		})
	}
	d.loadObservationPolicies()
	d.loadAntigravityState()
	d.state.Store(StateStopped)
	return d
}

// RoutingTraces returns the daemon's in-process routing trace store.
// The eventual cross-provider scheduler records its decisions here via
// store.RecordDecision; the /api/daemon/routing/* HTTP surface reads
// from it. Exposed so test harnesses (and a future scheduler wire-up)
// can drive recordings without reaching through internal fields.
// (Wave 9 / A4.)
func (d *Daemon) RoutingTraces() *RoutingTraceStore {
	return d.routingTraces
}

// State returns the current lifecycle state.
func (d *Daemon) State() State {
	v, _ := d.state.Load().(State)
	return v
}

// EffectiveVersion returns the version string the daemon should report
// in HTTP status / heartbeat / registration payloads. Resolution order:
// `Options.Version` (downstream embedder override) → package `Version`
// (which itself is "dev" unless overridden via `-ldflags
// -X .../daemon.Version=…`). Empty option = fall through.
func (d *Daemon) EffectiveVersion() string {
	if d.opts.Version != "" {
		return d.opts.Version
	}
	return Version
}

func (d *Daemon) setState(s State) {
	if s != StateDraining {
		d.drainMode.Store(afclient.DrainMode(""))
	}
	d.state.Store(s)
}

func (d *Daemon) setDrainMode(mode afclient.DrainMode) {
	d.drainMode.Store(mode)
}

// DrainMode returns the active drain sub-mode when the daemon is in
// StateDraining ("all" or "direct_owned"), or empty otherwise.
func (d *Daemon) DrainMode() afclient.DrainMode {
	if d == nil || d.State() != StateDraining {
		return ""
	}
	mode, _ := d.drainMode.Load().(afclient.DrainMode)
	if mode == "" {
		return afclient.DrainModeAll
	}
	return mode
}

func (d *Daemon) isDirectOwnedDrain() bool {
	return d.DrainMode() == afclient.DrainModeDirectOwned
}

// claimLifecycle waits for the current lifecycle owner to release its lease,
// then installs a lease for kind. Context limits only waiting for an active
// owner: when no owner exists, even a canceled Stop may claim the slot and run
// its harmless zero-wait completion barriers.
//
// A stop is final, so every other kind is refused with errDaemonStopping as
// soon as one has begun, instead of waiting for it to end.
func (d *Daemon) claimLifecycle(ctx context.Context, kind lifecycleKind) (*lifecycleLease, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		d.lifecycleMu.Lock()
		stopping := (d.stopGen != nil && d.State() != StateStopped) ||
			(d.lifecycleOwner != nil && d.lifecycleOwner.kind == lifecycleStop)
		if stopping && kind != lifecycleStop {
			d.lifecycleMu.Unlock()
			return nil, errDaemonStopping
		}
		if d.lifecycleOwner == nil {
			d.nextLifecycleID++
			lease := &lifecycleLease{
				id:   d.nextLifecycleID,
				kind: kind,
				done: make(chan struct{}),
			}
			d.lifecycleOwner = lease
			d.lifecycleMu.Unlock()
			return lease, nil
		}
		done := d.lifecycleOwner.done
		d.lifecycleMu.Unlock()

		select {
		case <-done:
			// The owner released its exact lease. Retry so installation remains
			// serialized with every other contender.
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// tryClaimLifecycle installs a lease only when no lifecycle operation is
// active. Pause and Resume deliberately use this nonblocking form because they
// have no caller context with which to bound a wait.
func (d *Daemon) tryClaimLifecycle(kind lifecycleKind) (*lifecycleLease, bool) {
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	if d.lifecycleOwner != nil {
		return nil, false
	}
	d.nextLifecycleID++
	lease := &lifecycleLease{
		id:   d.nextLifecycleID,
		kind: kind,
		done: make(chan struct{}),
	}
	d.lifecycleOwner = lease
	return lease, true
}

// releaseLifecycle clears and signals only the exact installed lease. It is
// safe for a deferred cleanup to run more than once and never wakes waiters for
// a newer lifecycle generation.
func (d *Daemon) releaseLifecycle(lease *lifecycleLease) {
	if lease == nil {
		return
	}
	d.lifecycleMu.Lock()
	if d.lifecycleOwner == lease {
		d.lifecycleOwner = nil
		close(lease.done)
	}
	d.lifecycleMu.Unlock()
}

func (d *Daemon) ownsLifecycleLocked(lease *lifecycleLease) bool {
	return d.lifecycleOwner == lease
}

// workerCapabilitiesFunc returns the configured capability-flag provider, or
// nil when none was supplied. Accessor so the poll closure (and tests) read
// the hook through one seam.
func (d *Daemon) workerCapabilitiesFunc() func() map[string]bool {
	return d.opts.WorkerCapabilitiesFunc
}

// repoKeeperRoot resolves the keeper's state-directory root: repo-keeper/
// under the state home. It is a function so tests can point a Daemon at a
// temp dir by swapping the config-independent state home.
func repoKeeperRoot() string {
	return repoKeeperStateDir()
}

// repoKeeperFor constructs this daemon's keeper from its process-level
// settings and the Options.RepoKeeperScope seam, or nil when the keeper is
// disabled. Callers degrade to a plain clone on nil. The store is built
// with the same worktree parent Start gives the spawner, and a store that
// refuses to start (including a cross-filesystem state/worktree layout)
// yields a nil keeper, which degrades.
func (d *Daemon) repoKeeperFor(worktreeParentDir string) *RepoKeeper {
	settings := d.Config().EffectiveRepoKeeperSettings()
	if !settings.Enabled {
		return nil
	}
	var scope RepoKeeperScopeFunc
	if d.opts.RepoKeeperScope != nil {
		scope = d.opts.RepoKeeperScope
	}
	var auth RepoKeeperGitAuth
	if d.opts.GitAuth != nil {
		auth = RepoKeeperGitAuth(d.opts.GitAuth)
	}
	// The store appends repo-keeper/ to the state dir it is given, so it is
	// handed the state home itself: mirrors and catalog land at
	// <state-home>/repo-keeper/{mirrors,catalog.json}, the root repoKeeperRoot
	// names, never one level deeper.
	store, err := repokeeper.New(filepath.Dir(repoKeeperRoot()), worktreeParentDir, nil)
	if err != nil {
		slog.Warn("repo keeper: store unavailable; degrading to plain clone", "err", err)
		return nil
	}
	return NewRepoKeeper(store, settings, scope, auth)
}

// reconcileRepoKeeper builds the keeper (when enabled) and reconciles its
// catalog after session and catalog reconciliation and before
// workarea-cache admission. A reconcile failure degrades: callers fall back
// to a plain clone and startup continues. With the keeper disabled this is
// a no-op and nothing is created under repo-keeper/.
func (d *Daemon) reconcileRepoKeeper(ctx context.Context, worktreeParentDir string) {
	keeper := d.repoKeeperFor(worktreeParentDir)
	d.mu.Lock()
	old := d.repoKeeper
	d.repoKeeper = keeper
	d.mu.Unlock()
	// Each rebuilt store holds one root fd: release the replaced one.
	// Outstanding leases from the old store stay valid until Release.
	if old != nil && old != keeper {
		_ = old.Close()
	}
	if keeper == nil {
		return
	}
	if err := keeper.Reconcile(ctx); err != nil {
		slog.Warn("repo keeper: reconcile failed; degrading to plain clone", "err", err)
	}
}

// RepoKeeper returns the daemon's repository keeper, or nil when it is
// disabled or not yet constructed. The returned pointer is safe for
// concurrent use.
func (d *Daemon) RepoKeeper() *RepoKeeper {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.repoKeeper
}

// RepoKeeperMirror degrades a clone through the keeper: it returns a lease
// on the mirror when the keeper can serve this remote, and ok=false when
// the caller must fall back to a plain clone (disabled, reconciling,
// over budget, or scope failure). The lease holds the mirror's shared
// maintenance lock until the caller releases it.
func (d *Daemon) RepoKeeperMirror(ctx context.Context, remote string) (lease *repokeeper.Lease, ok bool) {
	d.mu.RLock()
	keeper := d.repoKeeper
	d.mu.RUnlock()
	if keeper == nil {
		return nil, false
	}
	return keeper.Acquire(ctx, remote)
}

// onLandingWork returns the configured landing-run handler, or nil when none
// was supplied. Accessor so the poll closure (and tests) read the hook through
// one seam.
func (d *Daemon) onLandingWork() func(ctx context.Context, item PollWorkItem) error {
	return d.opts.OnLandingWork
}

// Config returns a copy of the loaded config (or nil if not started).
func (d *Daemon) Config() *Config {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.config == nil {
		return nil
	}
	c := *d.config
	if c.LocalRuntime != nil {
		local := *c.LocalRuntime
		local.Repositories = append([]LocalGitHubRepository(nil), local.Repositories...)
		if local.ExecutionSecurity != nil {
			policy := *local.ExecutionSecurity
			local.ExecutionSecurity = &policy
		}
		c.LocalRuntime = &local
	}
	if s := c.Harness.Antigravity.UsageReadIntervalSeconds; s != nil {
		seconds := *s
		c.Harness.Antigravity.UsageReadIntervalSeconds = &seconds
	}
	return &c
}

// WorkerID returns the assigned worker ID (empty until registered).
func (d *Daemon) WorkerID() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.workerID
}

// RuntimeCredentials returns the daemon's current worker identity and ephemeral
// runtime token as one lock-consistent snapshot. Callers must use the token only
// for immediate authorization and must not persist it.
func (d *Daemon) RuntimeCredentials() (workerID, runtimeToken string) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.workerID, d.jwt
}

// installRegisteredIdentity installs the worker identity and runtime token
// produced by registration and stamps any adopted session details that were
// restored while the daemon did not yet hold an identity. Holding d.mu across
// both steps orders them against concurrent RuntimeCredentials snapshots.
func (d *Daemon) installRegisteredIdentity(workerID, token string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.workerID = workerID
	d.jwt = token
	// Sessions re-adopted before this daemon held a worker identity
	// take the one it just registered under.
	if d.sessionDetails != nil {
		d.sessionDetails.stampAwaitingIdentity(workerID, token)
	}
}

// installRefreshedIdentity installs the worker identity and runtime token
// produced by a credential refresh and updates every session detail scoped to
// the superseded worker id. Holding d.mu across both steps orders them against
// concurrent RuntimeCredentials snapshots.
func (d *Daemon) installRefreshedIdentity(workerID, token string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	prevWorkerID := d.workerID
	d.workerID = workerID
	d.jwt = token
	// Only the sessions claimed under THIS registration's identity.
	// A process serving several worker identities keeps each one's
	// children on their own bearer — see
	// sessionDetailStore.UpdateRuntimeCredentials for what an
	// unscoped sweep does to the identities this one does not own.
	if d.sessionDetails != nil {
		d.sessionDetails.UpdateRuntimeCredentials(prevWorkerID, workerID, token)
	}
}

// HostStatus returns the most recent hostStatus reported by the platform
// in a heartbeat response. nil until at least one beat has been ACK'd
// (or the platform predates Phase 2e). Phase 2e of
// 2026-05-18-daemon-config-sync-DESIGN.md.
//
// af daemon stats can surface this so an operator sees "your pool was
// deleted — re-register against pool X" without parsing daemon.log.
func (d *Daemon) HostStatus() *HostStatusDetail {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.lastHostStatus == nil {
		return nil
	}
	cp := *d.lastHostStatus
	return &cp
}

// The host-wide new-work claim gate stays closed only for genuinely
// host-wide conditions, each named below: an operator drain or pause, a
// lifecycle recovery that paused the shared spawner, or the platform's own
// pool signal stop claims for every scope at once. A first heartbeat that is
// still pending — or a founding the platform refused — for ONE scope is
// deliberately not here: that fence is per organization (see
// claimSuspendedForOrg), so one slow or refused scope never stalls new work
// for the healthy ones. A full host is not here either: capacity is a
// per-item hold in claimSuspendedForOrg, so the poll request still goes out
// and the non-session lanes on the same response (kg extraction, landing
// triggers, inbox) keep flowing while session items are held and released.
const (
	// claimSuspendedReasonDraining suspends every scope while the operator
	// drains this host.
	claimSuspendedReasonDraining = "daemon is draining"
	// claimSuspendedReasonDirectOwnedDrain suspends polling while
	// direct_owned drain is active on a host where polled work could still
	// take the direct-owned path (preventing claim-then-NACK churn).
	claimSuspendedReasonDirectOwnedDrain = "daemon is draining direct-owned sessions"
	// claimSuspendedReasonPaused suspends every scope while the operator
	// pauses this host.
	claimSuspendedReasonPaused = "daemon is paused"
	// claimSuspendedReasonRecovering suspends every scope while the host is
	// between revisions: a dynamic adoption publication, a re-adoption, or
	// a proof-v2 withdrawal pauses the shared spawner and moves the
	// lifecycle out of Running until the exact acknowledged beat reopens
	// admission. The pause is on the host-wide spawner, so the suspension
	// is host-wide too — unlike a first-heartbeat fence on a host that is
	// otherwise serving, which is per organization.
	claimSuspendedReasonRecovering = "daemon is recovering"
	// claimSuspendedReasonStarting suspends every scope while a shim-composed
	// host is still starting: no adoption or carrier rail serves there.
	claimSuspendedReasonStarting = "daemon is starting"
	// claimSuspendedReasonUpdating suspends every scope while the host applies
	// a self-update: the poll response would bind work to a host about to
	// exec into a new binary, so the tick is skipped and the item stays queued.
	claimSuspendedReasonUpdating = "daemon is updating"
	// claimSuspendedReasonStopped suspends every scope while the host is
	// stopped: no spawner, no heartbeat, no admission.
	claimSuspendedReasonStopped = "daemon is stopped"
	// claimSuspendedReasonAtCapacity is the prefix of the suspension reason
	// while this host holds no free session slot; the exact occupancy
	// follows it.
	claimSuspendedReasonAtCapacity = "host is at capacity"
)

// claimSuspended is the PollOptions.ClaimSuspended callback: it translates
// the host-wide claim posture into the poll loop's claim gate. True means
// "do not claim new work this tick"; the reason is used once, on the
// suspend transition, in the poll loop's log line.
//
// It answers for the host, never for one organization: per-scope fences (a
// pending first heartbeat, a refused founding) are claimSuspendedForOrg's
// remit. Absent host status (no beat has carried one yet, or the server
// never sends the field) reads as NOT suspended — see
// HostStatusDetail.SuspendsClaiming.
//
// Locking: HostStatus() takes and releases d.mu (read side) and returns a
// copy, so nothing is held while the poll loop latches its own state, and
// the heartbeat goroutine's setLastHostStatus (write side) can always make
// progress. The two never nest.
func (d *Daemon) claimSuspended() (bool, string) {
	if d.sessionShimEnabled() {
		// A first-heartbeat fence for a scope this daemon holds no authority
		// for is an orphan: the acknowledgement edge that would clear it
		// matches a retained receipt, so nothing left can reopen it, while the
		// per-org gate stays closed for every scope that names it.
		// Reconcile it here — at the admission seam itself — rather than
		// trusting every path that drops a receipt to also drop its fence.
		d.clearOrphanedSessionShimHeartbeatFence()
		// The readiness latch below is host-wide ONLY while no scope fence is
		// outstanding. A pending first heartbeat raises the latch for its own
		// scope; while one is pending the per-org gate (claimSuspendedForOrg)
		// decides per organization, and consulting the latch here would stall
		// every healthy scope behind the stuck one. With no scope fence the
		// latch can only be the proof-v2 withdrawal (or a stale one), which
		// is genuinely host-wide.
		//
		// Known relaxation while a scope fence IS pending: the live
		// sessionShimReadinessGate probe below runs instead of the latch,
		// and a proof-v2 withdrawal that lands in that window cannot raise
		// its own latch (the CompareAndSwap fails while the fence holds
		// it). Healthy scopes therefore resume on one passing live probe
		// rather than waiting for the exact acknowledged beat. The window
		// closes with the fence: the next tick after the last scope fence
		// clears re-consults the latch, and a still-withdrawn proof-v2
		// rail holds the host-wide gate again until its own acknowledgement
		// reopens it. AcceptWork never takes this shortcut — its latch
		// branch consults claimSuspendedForOrg unconditionally — so the
		// relaxation is poll-side only.
		if d.sessionShimReadinessWithdrawn.Load() && !d.sessionShimHeartbeatFencePending() {
			return true, "session-shim recovery is not ready"
		}
		// A transient resolver failure reads as unknown and keeps this gate
		// open: an outage in the readiness dependency must not stop a host that
		// was already serving from claiming work.
		if err := d.sessionShimReadinessGate(sessionShimReadinessCadence); err != nil {
			d.withdrawSessionShimProofV2Readiness()
			return true, "session-shim proof-v2 readiness is unavailable"
		}
		if !d.SessionShimAdoptionComplete() {
			return true, "session-shim adoption is not complete"
		}
		if !d.SessionShimCarrierActivationComplete() {
			return true, "session-shim carrier activation is not complete"
		}
	}
	// Operator pause, drain, non-serving lifecycle phases, and recovery stop
	// claims for every scope at once. They are checked before the platform
	// signal so the reason names the local cause. With the shim enabled the
	// old seam suspended on every state other than Running; that coverage is
	// preserved here under a named reason per state, so a self-update
	// (Updating) or a start/stop edge cannot turn a skipped poll into
	// claim-then-NACK churn. Without the shim only the operator-driven
	// terminal phases (draining, paused) close the poll gate; Starting,
	// Updating and Stopped there are a plain unstarted or transient daemon
	// whose admission seam (AcceptWork) already refuses non-Running, and
	// closing the poll gate there would hide its ticks.
	if d.sessionShimEnabled() {
		switch d.State() {
		case StateStarting:
			return true, claimSuspendedReasonStarting
		case StateUpdating:
			return true, claimSuspendedReasonUpdating
		case StateStopped:
			return true, claimSuspendedReasonStopped
		case StateDraining:
			if d.isDirectOwnedDrain() {
				if !d.pollSafeDuringDirectOwnedDrain() {
					return true, claimSuspendedReasonDirectOwnedDrain
				}
			} else {
				return true, claimSuspendedReasonDraining
			}
		case StatePaused:
			return true, claimSuspendedReasonPaused
		case StateRecovering:
			return true, claimSuspendedReasonRecovering
		case StateRunning:
			// Only the serving state may proceed to the remaining gates.
		default:
			return true, "daemon lifecycle state is unrecognized"
		}
	} else {
		switch d.State() {
		case StateDraining:
			if d.isDirectOwnedDrain() {
				if !d.pollSafeDuringDirectOwnedDrain() {
					return true, claimSuspendedReasonDirectOwnedDrain
				}
			} else {
				return true, claimSuspendedReasonDraining
			}
		case StatePaused:
			return true, claimSuspendedReasonPaused
		case StateRecovering:
			return true, claimSuspendedReasonRecovering
		}
	}
	status := d.HostStatus()
	if status.SuspendsClaiming() {
		reason := "host status " + status.Status
		if status.RecommendedAction != "" {
			reason += ": " + status.RecommendedAction
		}
		return true, reason
	}
	// A fresh, still-blocking subscription-window exhaustion stops the poll
	// request before any claim is taken. Claiming then NACKing would hand
	// the session back through the legacy NACK path older platforms count
	// toward terminalization, losing the claim; declining before the request
	// keeps in-flight sessions running and resumes automatically on reset
	// or probe refresh.
	if suspended, reason := d.quotaSuspendsClaiming(time.Now()); suspended {
		return true, reason
	}
	return false, ""
}

// pollSafeDuringDirectOwnedDrain reports whether the poll loop can safely
// claim queued work while direct_owned drain is active without claim-then-NACK
// churn. Because GET /api/workers/<id>/poll carries no run-mode filter and may
// claim headless work, polling may stay open only when shim ownership is live
// (enabled and composition not pending) and both headless and interactive run
// modes are shim-owned on this host.
func (d *Daemon) pollSafeDuringDirectOwnedDrain() bool {
	identity := d.shimIdentity()
	if identity.pendingComposition || !identity.config.EnableOwnership {
		return false
	}
	if spawner := d.Spawner(); spawner != nil {
		if spawner.opts.ShimOwnershipDecision != nil {
			headlessOK, _ := spawner.opts.ShimOwnershipDecision(SessionSpec{})
			interactiveOK, _ := spawner.opts.ShimOwnershipDecision(SessionSpec{Mode: interactiveRunMode})
			return headlessOK && interactiveOK
		}
		if spawner.opts.ShimOwns != nil {
			return spawner.opts.ShimOwns(SessionSpec{}) && spawner.opts.ShimOwns(SessionSpec{Mode: interactiveRunMode})
		}
	}
	return d.shimOwnsSession(SessionSpec{}) && d.shimOwnsSession(SessionSpec{Mode: interactiveRunMode})
}

// PollClaimGate is the per-tick new-work admission predicate consumed by
// PollOptions. A true result prevents the poll request that would bind work to
// this host; reason is used only for the suspension transition log.
type PollClaimGate func() (suspended bool, reason string)

// PollClaimGate returns the daemon's exact concurrency-safe new-work claim
// predicate for an independently composed PollService. The returned callback
// delegates to the same internal authority as the daemon's primary poller; it
// does not snapshot, cache, or duplicate claim-suspension semantics.
func (d *Daemon) PollClaimGate() PollClaimGate {
	return d.claimSuspended
}

// PollOrgClaimGate is the per-organization new-work admission predicate
// consumed by PollOptions.ClaimSuspendedForOrg. A true result skips only the
// work items of that organization on a tick that still claims every other
// ready organization; reason names the scope fence that held it.
type PollOrgClaimGate func(orgID string) (suspended bool, reason string)

// PollClaimGateForOrg returns the daemon's exact concurrency-safe per-org
// new-work claim predicate for an independently composed PollService. Like
// PollClaimGate it delegates to the same internal authority as the daemon's
// primary poller. An empty organization resolves to this daemon's configured
// scope, so legacy items that carry none are gated by the primary scope's
// fence.
func (d *Daemon) PollClaimGateForOrg() PollOrgClaimGate {
	return d.claimSuspendedForOrg
}

// claimSuspendedForOrg is the per-organization new-work claim gate: an
// organization whose first heartbeat is still pending, whose founding the
// platform refused, or that would overfill a host with no free session slot
// does not claim, while every other ready organization keeps claiming. The
// host-wide gate (claimSuspended) runs first, so a drain, a pause, a
// lifecycle stop, a pool signal, or a proof-v2 outage still stops every
// scope at once.
//
// Capacity is deliberately per item rather than host-wide: AcceptWork
// already refuses a full host (and the per-org gate's own capacity hold
// NACKs the held item), so closing the whole poll request at capacity
// would also starve the non-session lanes riding the same response —
// kg extraction, landing triggers, and inbox — which use no session slot.
// The callback MUST NOT block: it runs on the poll goroutine.
func (d *Daemon) claimSuspendedForOrg(orgID string) (bool, string) {
	if suspended, reason := d.claimSuspended(); suspended {
		return true, reason
	}
	// A full host holds this organization's session item while the poll
	// request still goes out, so the non-session lanes on the same response
	// keep flowing. Session items only: kg extraction, landing triggers and
	// inbox use no session slot and must not be fenced by occupancy.
	if atCapacity, reason := d.hostAtCapacity(); atCapacity {
		return true, reason
	}
	if !d.sessionShimEnabled() || d.shims == nil {
		return false, ""
	}
	// Same orphan reconciliation as the host-wide seam: a fence for a scope
	// with no retained authority is closable by nothing, so it must not gate
	// even its own organization, let alone any other.
	d.clearOrphanedSessionShimHeartbeatFence()
	scope := orgID
	if scope == "" {
		scope = d.sessionShimConfig().orgID()
	}
	d.shims.mu.RLock()
	_, pending := d.shims.pendingHeartbeatAcks[scope]
	d.shims.mu.RUnlock()
	if pending {
		return true, "session-shim first heartbeat for organization " + scope + " is pending"
	}
	if refused := d.SessionShimDurabilityRefusal(); refused != nil && refused.Scope == scope {
		reason := "session-shim founding for organization " + scope + " was refused"
		if refused.Reason != "" {
			reason += ": " + refused.Reason
		}
		return true, reason
	}
	return false, ""
}

// sessionShimHeartbeatFencePending reports whether any scope's first
// heartbeat acknowledgement is still outstanding. The host-wide claim gate
// consults it — never the readiness latch alone — so a pending scope fence
// suspends only its own organization while every other ready one keeps
// claiming.
func (d *Daemon) sessionShimHeartbeatFencePending() bool {
	if d.shims == nil {
		return false
	}
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return len(d.shims.pendingHeartbeatAcks) > 0
}

// hostAtCapacity reports whether this host holds no free session slot. The
// occupancy is spawner children plus adopted and quarantined shims — the
// same populations as the coherent snapshot, read here WITHOUT the
// tombstone-reconciliation sweep: that sweep can round-trip the control
// plane, and this gate runs on the poll goroutine, which must never block.
// A lineage whose tombstone has landed but not yet been reconciled counts
// until the next heartbeat surface sweeps it, which errs fail-closed and
// heals on its own. The ceiling is the spawner's live one while a spawner
// is published (the authority runtime capacity edits and AcceptWork itself
// consult), falling back to the loaded configuration before Start publishes
// it. With neither, nothing has been admitted against a capacity that was
// never set, which reads as not full.
func (d *Daemon) hostAtCapacity() (bool, string) {
	ceiling := -1
	if spawner := d.Spawner(); spawner != nil {
		ceiling = spawner.MaxConcurrentSessions()
	} else if cfg := d.Config(); cfg != nil {
		ceiling = cfg.Capacity.MaxConcurrentSessions
	}
	if ceiling < 0 {
		return false, ""
	}
	active := d.claimGateOccupancy()
	if active < ceiling {
		return false, ""
	}
	return true, fmt.Sprintf("%s (%d/%d sessions)", claimSuspendedReasonAtCapacity, active, ceiling)
}

// claimGateOccupancy counts the sessions occupying this host without running
// the quarantined-tombstone reconciliation sweep. See hostAtCapacity for why
// the sweep stays off the poll goroutine.
func (d *Daemon) claimGateOccupancy() int {
	active := 0
	if d.localRuntime.Load() != nil {
		return len(d.ActiveSessions())
	}
	if spawner := d.Spawner(); spawner != nil {
		active, _ = spawner.ActiveSessionCounts()
	}
	if d.shims != nil {
		d.shims.mu.RLock()
		active += len(d.shims.adopted) + len(d.shims.quarantined)
		// Held sessions a successor has not adopted yet occupy this host too;
		// one adopted or quarantined is already counted above.
		active += len(d.pendingSessionShimHoldsNotAdoptedLocked())
		d.shims.mu.RUnlock()
	}
	return active
}

// setLastHostStatus is the OnHostStatus callback wired into HeartbeatService.
// Called on every beat that carries a hostStatus payload (including
// status='ok', so we always reflect the platform's latest view).
func (d *Daemon) setLastHostStatus(detail HostStatusDetail) {
	d.mu.Lock()
	defer d.mu.Unlock()
	cp := detail
	d.lastHostStatus = &cp
}

// runtimeJWT returns the cached runtime JWT (empty when registration
// was skipped). Internal helper for poll wiring.
func (d *Daemon) runtimeJWT() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.jwt
}

// ActiveSessions returns a snapshot of in-flight session handles.
//
// It is the union of two disjoint populations: sessions this daemon spawned as
// direct children, and per-session shims it launched, adopted, or quarantined
// (ADR-2026-08-17 §D7). Both are real work running on this machine. Listing only
// the direct children would make a freshly restarted daemon report an empty host
// while every pre-restart terminal is still live — the same lie the capacity
// path refuses to tell, told on the surface an operator actually reads.
//
// The union is deduped by session id: the shim projection already contains
// both the adopted and the quarantined row for one lineage, and a stale
// spawner entry can name the same session a shim owns. The first row wins —
// direct children first, then the shim projection in the order it serves
// (adopted before quarantined), then held sessions — so an adopted handle
// always takes precedence over a quarantined row for the same session.
func (d *Daemon) ActiveSessions() []SessionHandle {
	var out []SessionHandle
	// seen tracks session ids already listed so one session reports once.
	// Handles whose id is empty carry no identity to dedupe on: they are
	// listed unconditionally, never merged and never merged into. Dropping
	// them would report an idle host while their harness is running — the
	// exact lie the union above exists to not tell.
	seen := map[string]bool{}
	appendDeduped := func(handles []SessionHandle) {
		for _, handle := range handles {
			if handle.SessionID == "" {
				out = append(out, handle)
				continue
			}
			if seen[handle.SessionID] {
				continue
			}
			seen[handle.SessionID] = true
			out = append(out, handle)
		}
	}
	if spawner := d.Spawner(); spawner != nil {
		appendDeduped(spawner.ActiveSessions())
	}
	appendDeduped(d.sessionShimHandles())
	if local := d.localRuntime.Load(); local != nil {
		appendDeduped(local.heldSessions())
	}
	return out
}

func (d *Daemon) configureSessionCleanup(spawner *WorkerSpawner) {
	spawner.beforeSessionCleanup = d.onSessionEndedConversation
	spawner.pendingScratch = d.conversationStore().PendingScratch
}

// Spawner returns the daemon's WorkerSpawner so callers can subscribe to
// session lifecycle events via WorkerSpawner.On without needing the spawner
// to be re-exposed through a higher-level hook. Returns nil before Start is
// called.
func (d *Daemon) Spawner() *WorkerSpawner {
	d.lanesMu.RLock()
	defer d.lanesMu.RUnlock()
	return d.spawner
}

// heartbeatService returns the heartbeat, or nil before Start has made it.
func (d *Daemon) heartbeatService() *HeartbeatService {
	d.lanesMu.RLock()
	defer d.lanesMu.RUnlock()
	return d.heartbeat
}

// StopSession requests cooperative termination for one session id. A true
// result acknowledges an exact generation still owned by this daemon, including
// terminal or natural cleanup in progress; capacity is released asynchronously
// only after process-group reaping and synchronous Ended delivery. False means
// the spawner is uninitialised, the ID was never present, its generation was
// already released, or a bare id ambiguously names more than one organization-
// scoped shim identity. Ambiguity is a refusal and never falls through to a
// colliding direct child. Wired to the POST /api/daemon/sessions/<id>/stop
// control-API route for the deterministic per-session cancel path (Guard 3 hard
// out-of-band leg).
func (d *Daemon) StopSession(id string) bool {
	// A shim-owned session is reached by a generation-fenced Stop over shimwire,
	// never by signalling a process this daemon does not parent (§D4). Trying the
	// shim path first also means a stale spawner entry for the same id could not
	// win the race and terminate the wrong owner.
	switch d.stopSessionShimByID(id) {
	case sessionShimStopHandled:
		return true
	case sessionShimStopRefused:
		return false
	}
	// A session held by this successor but not adopted yet has no controller
	// to stop through; the local cancel ends its orphan episode instead.
	if pending, err := d.cancelPendingSessionShim(id); pending {
		if err != nil {
			slog.Error("session shim: cancel held session", "error", err)
			return false
		}
		return true
	}
	spawner := d.Spawner()
	if spawner == nil {
		return false
	}
	return spawner.StopSession(id)
}

// maxConcurrentSessions returns the current per-host capacity envelope under
// the read lock. Capacity can be mutated at runtime via the local control
// API (POST /api/daemon/capacity → handleSetCapacity), and the heartbeat
// loop reads it concurrently — without this lock the race detector flags
// the read in heartbeat.go vs the write in server.go.
func (d *Daemon) maxConcurrentSessions() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.config == nil {
		return 0
	}
	return d.config.Capacity.MaxConcurrentSessions
}

func (d *Daemon) heartbeatMaxConcurrentSessions() int {
	if d.sessionShimEnabled() &&
		(d.sessionShimReadinessWithdrawn.Load() || d.State() != StateRunning) {
		return 0
	}
	return d.maxConcurrentSessions()
}

// Start brings the daemon online: load config (or wizard), register, start
// heartbeat, and start the spawner. The HTTP server is NOT started here;
// callers do that explicitly via Server.Start so they can pick the bind.
func (d *Daemon) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if d.sessionShimControllerIDError() != nil {
		return d.sessionShimControllerIDError()
	}
	if d.sessionShimAttestationError() != nil {
		return d.sessionShimAttestationError()
	}
	lease, err := d.claimLifecycle(ctx, lifecycleStart)
	if err != nil {
		return err
	}
	defer d.releaseLifecycle(lease)

	d.lifecycleMu.Lock()
	if d.stopGen != nil || d.State() != StateStopped {
		state := d.State()
		d.lifecycleMu.Unlock()
		return fmt.Errorf("cannot start — current state %q", state)
	}
	d.setState(StateStarting)
	d.lifecycleMu.Unlock()

	if !d.opts.SkipRegistration {
		if _, err := PrepareLocalRuntimeConfig(d.opts.ConfigPath); err != nil {
			return fmt.Errorf("prepare local execution-security configuration: %w", err)
		}
	}
	cfg, err := LoadConfig(d.opts.ConfigPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if cfg == nil {
		// First run — wizard or default.
		cfg, err = RunSetupWizard(WizardOptions{
			Context:              ctx,
			LocalRuntimeResolver: d.opts.SetupLocalRuntimeResolver,
			ConfigPath:           d.opts.ConfigPath,
			BinaryName:           d.opts.BinaryName,
			SkipWizard:           d.opts.SkipWizard,
		})
		if err != nil {
			return fmt.Errorf("setup wizard: %w", err)
		}
	}

	d.mu.Lock()
	d.config = cfg
	processScans.resize(cfg.Capacity.MaxConcurrentScans)
	d.startedAt = time.Now().UTC()
	d.mu.Unlock()
	d.applyConfigSessionShim(cfg)
	// A refused startup founding stands the composition down before this gate
	// runs: the daemon no longer presents a composed attestation, so the gate
	// is a no-op and startup continues as a host that does not do durable
	// sessions. A host that never established readiness any other way still
	// fails closed here.
	// Hold every session the predecessor released BEFORE the first control
	// plane call, then wait for readiness inside the orphan budget the holds
	// protect (session_shim_successor_hold.go). The holds end once the
	// adoption pass below has run, or with any earlier return.
	//
	// A hold for a setup that is still to come stays when Start succeeds.
	successorHold := d.beginSessionShimSuccessorHold()
	started := false
	defer func() {
		d.sessionShimSetupMu.Lock()
		defer d.sessionShimSetupMu.Unlock()
		if !started || d.announcedSessionShimSetup() == nil {
			d.releaseSessionShimSetupHold()
		}
	}()
	if err := d.awaitSessionShimStartupReadiness(ctx, successorHold); err != nil {
		return fmt.Errorf("session shim readiness gate: %w", err)
	}

	var local *localRuntime
	localStarted := false
	defer func() {
		if local != nil && !localStarted {
			_ = local.close(context.Background())
			d.localRuntime.CompareAndSwap(local, nil)
		}
	}()
	if localRuntimeRequested(cfg) && !d.opts.SkipRegistration {
		if d.sessionShimEnabled() {
			return errors.New("local file runtime supports direct headless execution only")
		}
		if cfg.LocalRuntime == nil || cfg.LocalRuntime.Harness == "" || cfg.LocalRuntime.Model == "" || len(cfg.LocalRuntime.Repositories) == 0 {
			// A fresh-host seed (file queue URL with an explicit policy
			// but no harness or repository profile yet) reaches Start
			// without the profile the composition could not serve.
			// Refuse with the operator action before any runtime,
			// heartbeat, or poller starts, not an internal wiring
			// complaint. The typed refusal maps to the no-restart
			// setup exit at the entry point.
			return afclient.ErrNeedsSetup
		}
		if d.opts.LocalRuntime == nil || d.opts.LocalRuntime.NewCompiler == nil {
			// The shipped composition is missing — an embedder wiring
			// fault, not an unconfigured host. Its own message keeps
			// the journal grep for the setup action from
			// misdiagnosing a misbuilt composition as "not set up yet".
			return errors.New("local runtime composition missing: reinstall or report a bug")
		}
		local, err = newLocalRuntime(ctx, d, cfg)
		if err != nil {
			return err
		}
		d.localRuntime.Store(local)
		d.mu.Lock()
		d.workerID = local.identity.WorkerID
		d.jwt = ""
		d.mu.Unlock()
		if d.opts.ExecutionPreflightStore == nil {
			d.opts.ExecutionPreflightStore = NewFileExecutionPreflightStore(local.options.QueueRoot + ".preflight")
		}
		if d.opts.ExecutionPreflightRegistrar == nil {
			d.opts.ExecutionPreflightRegistrar = NewFileExecutionPreflightRegistrar(local.options.QueueRoot + ".registrar")
		}
	}

	// Detect substrate capabilities before registration so they can be
	// included in the provides[] array on POST /api/workers/register.
	// The result is cached for the worker lifetime and served via
	// GET /api/daemon/capabilities. (Stream H — pool awareness.)
	cs := internaldaemon.NewCapabilitySet()
	cs.Detect(internaldaemon.DefaultLookup)
	d.capabilitySet = cs
	slog.Info("daemon: detected substrate capabilities",
		"count", len(cs.Capabilities()))

	scanLane := daemonScanLane(d.EffectiveVersion())
	var (
		regResp *RegisterResponse
		regOpts RegistrationOptions
	)
	if !d.opts.SkipRegistration && local == nil {
		token := cfg.Orchestrator.AuthToken
		if token == "" {
			token = os.Getenv("DONMAI_DAEMON_TOKEN")
		}
		if token == "" {
			token = "local-stub-no-token"
		}
		// Convert internal SubstrateCapability to wire ProvideCapability.
		detected := cs.Capabilities()
		provides := make([]ProvideCapability, len(detected))
		for i, c := range detected {
			provides[i] = ProvideCapability{Kind: string(c.Kind)}
		}
		regCaps := effectiveRegistrationCapabilities(d.opts.RegistrationCapabilities, scanLane)
		regCaps = preflightRegistrationCapabilities(regCaps, d.opts.ExecutionPreflightRegistrar, d.opts.ExecutionPreflightStore, d.opts.ProviderRegistry)
		var workareaExecutors []workarea.ExecutorCapabilityAttestation
		if provider, ok := d.opts.ProviderRegistry.(WorkareaCapabilityProvider); ok {
			workareaExecutors = provider.WorkareaExecutorCapabilities()
		}
		regOpts = RegistrationOptions{
			OrchestratorURL:   cfg.Orchestrator.URL,
			RegistrationToken: token,
			HTTPClient:        d.opts.OrchestratorHTTPClient,
			// MachineID is deliberately left empty so Register resolves the
			// STABLE machine identity (MachineID()). cfg.Machine.ID is a
			// hostname-derived label — keying host identity on it forked one
			// machine into one host per hostname form it had ever resolved
			// to. Operators who must pin identity set DONMAI_MACHINE_ID.
			Hostname:                cfg.Machine.ID,
			Version:                 d.EffectiveVersion(),
			MaxAgents:               cfg.Capacity.MaxConcurrentSessions,
			Capabilities:            regCaps,
			Region:                  cfg.Machine.Region,
			JWTPath:                 d.opts.JWTPath,
			Provides:                provides,
			DaemonProjects:          AllowlistEntriesFromConfig(cfg.EffectiveProjectConfigs()),
			ProjectIDs:              cfg.EffectiveEnabledProjectIDs(),
			ProjectAdmissionVersion: ProjectAdmissionVersionV2,
			ProjectAdmissionMode:    cfg.EffectiveProjectAdmissionMode(),
			// Item 8 (fleet host-info): gather best-effort machine telemetry
			// once at startup and thread it onto RegisterRequest.HostInfo so
			// the platform populates the worker_hosts host-info columns. All
			// fields degrade to empty on an unsupported platform; gathering
			// never crashes registration.
			HostInfo:            GatherHostInfo(d.EffectiveVersion(), d.StartedAt()),
			ValidateCredentials: d.validateControllerCredentials,
			SessionShim:         d.SessionShimHostAttestation(),
			WorkareaExecutors:   workareaExecutors,
			AuthOnly:            d.sessionShimEnabled(),

			ExecutionSecurityEnforcement: d.opts.ExecutionSecurityEnforcement,
		}
	}

	register := func() error {
		if d.opts.SkipRegistration || local != nil {
			return nil
		}
		var registerErr error
		// Re-resolve the attestation at call time: a refused startup founding
		// stands the composition down mid-Start, and the stood-down
		// re-registration below must present the stand-down — not the refused
		// founder's attestation the options were built with. AuthOnly moves
		// with it: it suppresses capacity publication only while the
		// attestation it rides on is composed.
		regOpts.SessionShim = d.SessionShimHostAttestation()
		regOpts.AuthOnly = regOpts.SessionShim.enabled()
		regResp, registerErr = Register(ctx, regOpts)
		if registerErr != nil {
			return fmt.Errorf("register: %w", registerErr)
		}
		if d.sessionShimEnabled() {
			if receiptErr := d.acquireSessionShimRecoveryReceipts(ctx, regResp.SessionShim); receiptErr != nil {
				return receiptErr
			}
		}
		d.installRegisteredIdentity(regResp.WorkerID, regResp.RuntimeToken)
		return nil
	}

	// D12's hosted path is deliberately auth-only: acquire every scoped
	// credential/host/revision receipt first, while heartbeat, spawner, poll,
	// claim, and capacity publication do not yet exist. The zero-value legacy
	// path retains the established adopt-before-register order.
	//
	// The readiness gate above runs before the founding registration, so a
	// daemon constructed with a composed configuration always reaches this
	// point with a composed attestation still presented: only a refused
	// founding below stands it down. startupFoundingRefused records that
	// stand-down so the second registration below still runs: a stood-down
	// daemon has no worker identity yet and must register for one.
	startupFoundingRefused := false
	if d.sessionShimEnabled() {
		if d.opts.SkipRegistration {
			return errors.New("session shim: attested recovery cannot skip registration")
		}
		d.setState(StateRecovering)
		if err := register(); err != nil {
			// A refused founder must not take the host down with it. When the
			// platform answers the startup founding registration with a
			// definite client error, that answer is about ONE founder's
			// declaration — never about the composition — so the daemon
			// stands down in process and keeps serving direct-owned
			// sessions instead of failing startup. The refusal is retained
			// on the diagnostics surface so an operator who sees `off` can
			// see why, and a later deferred install with another composed
			// configuration may still found the composition. Anything that
			// is not a definite platform refusal keeps its ordinary error:
			// a transport blip or an expired credential is recovered by the
			// supervised restart that an error triggers.
			if refused := newSessionShimFoundingRefused(d.sessionShimConfig().orgID(), err); refused != nil {
				slog.Error("session shim: DURABLE SESSIONS ARE OFF for this host — the control plane refused this scope's "+
					"startup founding registration; the daemon keeps serving direct-owned "+
					"sessions (shim-boot-dead-lineage-tolerance-2026-09-06)",
					"scope", refused.Scope, "refusal", refused.Err)
				d.retainSessionShimFoundingRefusal(refused)
				d.standDownSessionShimAfterRefusedStartupFounding()
				startupFoundingRefused = true
			} else {
				return err
			}
		}
	}

	// A refused startup founding stands the composition down above and skips
	// the adoption pass below: there is no composed attestation to adopt for,
	// and the pass requires one. The daemon proceeds as a host that does not
	// do durable sessions; a later deferred install with another composed
	// configuration runs its own adoption when it founds the composition.
	if !startupFoundingRefused {
		if err := d.adoptSessionShimsAtStartup(ctx); err != nil {
			return err
		}
	}
	// Reclaim crash/SIGKILL/restart leftovers the lifecycle path can never
	// reach again. Runs after adoption so live sessions' resume-keyed homes
	// are protected, and never fails startup — see sweepCodexOrphans.
	d.sweepCodexOrphans(ctx)
	d.sweepTempArtifacts(ctx)
	// Undo seeded workspace trust whose owning session died before its
	// cleanup ran. Runs after adoption so live sessions' ledger rows are
	// protected, and never fails startup — see sweepSeededTrustLedger.
	d.sweepSeededTrustLedger(ctx)
	// A refused startup founding stands the composition down above, so this
	// second registration runs exactly when the daemon presents no composed
	// attestation: either it never did, or its founder was refused and it
	// serves stood down. Skipping it when the register above already succeeded
	// would leave a stood-down daemon with no worker identity at all.
	if !d.sessionShimEnabled() || startupFoundingRefused {
		if err := register(); err != nil {
			return err
		}
	}

	// Spawner — built before heartbeat/poll so the poll loop has a target for
	// AcceptWork dispatch on its very first tick.
	spawnerOpts := d.opts.SpawnerOptions
	spawnerOpts.Projects = cfg.EffectiveProjectConfigs()
	spawnerOpts.EnabledProjectIDs = cfg.EffectiveEnabledProjectIDs()
	spawnerOpts.ProjectAdmissionMode = cfg.EffectiveProjectAdmissionMode()
	spawnerOpts.MaxConcurrentSessions = cfg.Capacity.MaxConcurrentSessions
	// Per-seat resource budget: resolve the authored block against host
	// capacity once here (not per spawn — NumCPU/meminfo do not change
	// under a running daemon). A zero block means budgeting is off and
	// leaves every seat exactly as before. Only set what the operator
	// authored: an embedder that composed its own SpawnerOptions.SeatBudget
	// keeps it.
	if spawnerOpts.SeatBudget == (SeatBudget{}) && cfg.Capacity.SeatBudget != (SeatBudgetConfig{}) {
		resolved := resolveSeatBudget(cfg.Capacity.SeatBudget, cfg.Capacity.MaxConcurrentSessions, 0, 0)
		spawnerOpts.SeatBudget = SeatBudget{
			CPUs:     resolved.CPUs,
			MemoryMB: resolved.MemoryMB,
			IOWeight: resolved.IOWeight,
			Mode:     string(resolved.Mode),
		}
	}
	// Per-seat scheduling class: opt-in only, default when unauthored.
	// Only set what the operator authored: an embedder that composed
	// its own SpawnerOptions.SeatQoS keeps it.
	if spawnerOpts.SeatQoS == "" && cfg.Capacity.SeatQoS != "" {
		spawnerOpts.SeatQoS = string(resolveSeatQoS(cfg.Capacity.SeatQoS))
	}
	if spawnerOpts.BaseEnv == nil {
		spawnerOpts.BaseEnv = map[string]string{}
	}
	if d.workerID != "" {
		spawnerOpts.BaseEnv["DONMAI_WORKER_ID"] = d.workerID
	}
	spawnerOpts.BaseEnv["DONMAI_ORCHESTRATOR_URL"] = cfg.Orchestrator.URL
	// Carry the operator's failed-worktree recovery policy to every worker.
	// keepFailedWorktrees states DONMAI_KEEP_FAILED_WORKTREE so `agent run`
	// preserves a failed session's worktree instead of tearing it down
	// after the rescue. An embedder-composed BaseEnv keeps priority — the
	// daemon only fills the gap it would otherwise leave — and a work item
	// cannot override it (the name is host-owned).
	if cfg.KeepFailedWorktrees {
		if _, ok := spawnerOpts.BaseEnv[runtimeenv.KeepFailedWorktreeEnv]; !ok {
			spawnerOpts.BaseEnv[runtimeenv.KeepFailedWorktreeEnv] = "1"
		}
	}
	// Carry the operator's tool-output bound the same way: a positive
	// maxToolOutputBytes states DONMAI_MAX_TOOL_OUTPUT_BYTES, which
	// `agent run` reads as its --max-tool-output-bytes default. Unset
	// leaves the runner default; an embedder-composed BaseEnv keeps
	// priority, and a work item cannot override it (host-owned).
	if cfg.MaxToolOutputBytes > 0 {
		if _, ok := spawnerOpts.BaseEnv[runtimeenv.MaxToolOutputBytesEnv]; !ok {
			spawnerOpts.BaseEnv[runtimeenv.MaxToolOutputBytesEnv] = strconv.Itoa(cfg.MaxToolOutputBytes)
		}
	}
	// Carry the configured Antigravity program the same way, so a
	// session's provider runs the program the daemon's usage read runs.
	// Unset, the provider finds the program on PATH.
	if program := cfg.Harness.Antigravity.BinaryPath; program != "" {
		if _, ok := spawnerOpts.BaseEnv[runtimeenv.AntigravityProgramEnv]; !ok {
			spawnerOpts.BaseEnv[runtimeenv.AntigravityProgramEnv] = program
		}
	}
	// Tell every worker this daemon spawns where this daemon actually lives.
	// Resolved per spawn rather than snapshotted here: the control listener may
	// still be binding an ephemeral port at this point, and ControlURL is the
	// accessor that knows the difference between "bound" and "configured".
	if spawnerOpts.DaemonControlURL == nil {
		spawnerOpts.DaemonControlURL = d.ControlURL
	}
	// Hand every spawned worker its own session-detail read credential.
	// The store mints the token at accept time; stating it here lets the
	// worker read its own detail without holding the operator control
	// token. An embedder-supplied func keeps priority — the daemon only
	// fills the gap it would otherwise leave.
	if spawnerOpts.SessionReadToken == nil {
		spawnerOpts.SessionReadToken = d.sessionReadToken
	}
	// Default the executor-side record of created per-session scratch
	// directories to the host state home (see session_tmpdir.go). The
	// startup sweep below reclaims recorded directories of sessions that
	// are no longer running. Operators overriding the spawner can pin a
	// different value; empty disables persistence.
	if spawnerOpts.SessionTmpRecordDir == "" {
		spawnerOpts.SessionTmpRecordDir = statepath.Resolve("session-tmp-record", "/tmp/.donmai/session-tmp-record")
	}
	// Whether a session that declares no scratch directory gets one the
	// daemon derives (/tmp/donmai-<random>) rather than the host's shared
	// per-user temp — which its tools would otherwise fill, and which macOS
	// empties at boot before any user process may start — is the operator's
	// sessionScratch.derive setting, on unless daemon.yaml says false. Off
	// clears any prefix, so an undeclared session keeps the daemon's own
	// TMPDIR exactly as before derivation existed; on keeps an
	// embedder-pinned prefix and otherwise uses the default one. A declared
	// value binds either way. See daemon/README.md.
	if cfg.SessionScratch.DeriveEnabled() {
		if spawnerOpts.SessionTmpDerivedPrefix == "" {
			spawnerOpts.SessionTmpDerivedPrefix = DefaultSessionTmpDerivedPrefix
		}
	} else {
		spawnerOpts.SessionTmpDerivedPrefix = ""
	}
	slog.Info("daemon: per-session scratch directories",
		"setting", SessionScratchDeriveKey,
		"derive", cfg.SessionScratch.DeriveEnabled(),
		"prefix", spawnerOpts.SessionTmpDerivedPrefix,
	)
	// Default WorktreeParentDir to the same statepath-resolved worktrees
	// directory the spawned `donmai agent run` worker uses when no
	// --worktree-dir override is passed (afcli/agent_run.go). Keeping the
	// two in sync lets the daemon publish each session's on-disk worktree
	// path on its SessionHandle (GET /api/daemon/sessions) so a local
	// reader (host-watch) can locate `.agent/events.jsonl` without a
	// per-session detail round-trip. Operators overriding the spawner can
	// pin a different value.
	if spawnerOpts.WorktreeParentDir == "" {
		spawnerOpts.WorktreeParentDir = statepath.Resolve("worktrees", "/tmp/.donmai/worktrees")
	}
	// Reconcile the repository keeper after session and catalog
	// reconciliation and before workarea-cache admission, with the same
	// worktree parent the spawner serves from above: the store refuses a
	// cross-filesystem state/worktree layout, and a refusal degrades to a
	// plain clone. While it reconciles, callers degrade; with the keeper
	// disabled this is a no-op and nothing is created under repo-keeper/.
	d.reconcileRepoKeeper(ctx, spawnerOpts.WorktreeParentDir)
	// Default WorkerCommand: spawn `donmai agent run` from the same
	// binary as the running daemon process so session lifecycle is
	// owned in-tree. Operators can override via SpawnerOptions.
	// (F.2.8 — daemon wire-up.)
	if len(spawnerOpts.WorkerCommand) == 0 {
		if cmd := defaultWorkerCommand(); cmd != nil {
			spawnerOpts.WorkerCommand = cmd
		}
	}
	if local != nil {
		if len(spawnerOpts.WorkerCommand) == 0 {
			return errors.New("local runtime requires an executable worker command")
		}
		spawnerOpts.WorkerCommand = append(append([]string(nil), spawnerOpts.WorkerCommand...), "--local-runtime", "--local-runtime-contract="+string(runner.RuntimeTransportLocalV2))
		if err := local.bindWorkerCommand(spawnerOpts.WorkerCommand); err != nil {
			return err
		}
		previous := spawnerOpts.OnPreSpawn
		spawnerOpts.OnPreSpawn = func(spec SessionSpec, env []string) ([]string, error) {
			if _, err := local.validateSecretRelease(spec); err != nil {
				return nil, err
			}
			if previous != nil {
				next, hookErr := previous(spec, env)
				if hookErr != nil {
					return nil, hookErr
				}
				if next != nil {
					env = next
				}
			}
			return local.preSpawn(spec, env)
		}
		priorIDs := spawnerOpts.ExternalSessionIDs
		spawnerOpts.ExternalSessionIDs = func() []string {
			ids := local.heldIDs()
			if priorIDs != nil {
				ids = append(ids, priorIDs()...)
			}
			return ids
		}
	}
	// Default child stdout/stderr → slog so operators can see what the
	// spawned `donmai agent run` is doing without manually attaching a
	// debugger or rerunning under foreground. v0.5.0 had StdoutPrefixWriter
	// / StderrPrefixWriter nil by default, which the spawner translated to
	// drain-and-discard — leaving operators flying blind between
	// runner.Run() start and a `status=failed` post. Callers that already
	// supply their own writers via SpawnerOptions retain priority.
	if spawnerOpts.StdoutPrefixWriter == nil {
		spawnerOpts.StdoutPrefixWriter = newStdoutSlogWriter()
	}
	if spawnerOpts.StderrPrefixWriter == nil {
		spawnerOpts.StderrPrefixWriter = newStderrSlogWriter()
	}
	// §D1/§D11: select shim ownership before the credential-bearing pre-spawn
	// hook. Without this stable selector, a direct/default-off session first
	// acquires credentials for the shim offer and then acquires them again on the
	// direct fallback. The selector depends only on immutable daemon config and
	// the accepted spec; the launcher remains the fail-closed ownership move.
	// Embedders that supply their own launcher keep its original combined
	// decision semantics unless they also opt into ShimOwns explicitly.
	if spawnerOpts.ShimSpawn == nil {
		if spawnerOpts.ShimOwns == nil {
			spawnerOpts.ShimOwns = d.shimOwnsSession
			if spawnerOpts.ShimOwnershipDecision == nil {
				spawnerOpts.ShimOwnershipDecision = d.shimOwnershipDecision
			}
		}
		spawnerOpts.ShimSpawn = d.launchSessionShim
	}
	d.wireShimAdmission(&spawnerOpts)
	spawner := NewWorkerSpawner(spawnerOpts)
	if regResp != nil {
		spawner.direct = loadDirectSessions(d.opts.JWTPath + ".sessions")
	}
	d.configureSessionCleanup(spawner)
	// Constructor zero retains its default semantics; loaded zero is an exact
	// admission limit and must take effect before the spawner is published.
	if err := spawner.SetMaxConcurrentSessions(d.config.Capacity.MaxConcurrentSessions); err != nil {
		return fmt.Errorf("set configured session limit: %w", err)
	}
	d.lanesMu.Lock()
	d.spawner = spawner
	d.lanesMu.Unlock()
	if d.sessionShimEnabled() {
		// D12: construction is not admission. Keep the spawner closed until the
		// first exact heartbeat response accepts the published recovery state.
		spawner.Pause()
	}
	// Cleanup the per-session detail store when sessions end so
	// stale auth tokens do not linger.
	spawner.On(func(ev SessionEvent) {
		if ev.Kind == SessionEventEnded {
			d.forgetSessionDetail(ev.Spec.SessionID)
		}
	})
	// Record a routing decision for every session-start so the
	// /api/daemon/routing/explain/<sessionID> surface returns real
	// data for live sessions instead of always-404. The OSS daemon
	// ships a single sandbox provider (local), so the decision is
	// degenerate by construction; the recording exists primarily so
	// the operator surface is honest end-to-end. (Wave 11 / S6a;
	// ADR-2026-05-07-daemon-http-control-api.md §D4.)
	// Read the Antigravity login when an Antigravity session starts.
	spawner.On(d.readAntigravityAtSessionStart)
	spawner.On(func(ev SessionEvent) {
		if ev.Kind != SessionEventStarted || d.routingTraces == nil {
			return
		}
		d.recordOSSRoutingDecision(ev.Spec.SessionID)
	})
	// Adoption has settled. Recover conversations before reclaiming their
	// scratch, off the startup path even when registration is disabled.
	d.startConversationSweepLoop(ctx)

	if regResp != nil {
		// Heartbeat, poll and the proactive refresher share ONE refresher, so a
		// refresh triggered anywhere re-mints the runtime credentials once and
		// every lane comes out of it on the same worker identity.
		//
		// Fan-out is the refresher's job, not this call site's: a lane left on a
		// superseded worker id is rejected on its next tick and re-registers,
		// which retires the registration the refresh just settled on. See
		// CredentialRefresher for what that cost when a call site had to
		// remember it by hand.
		credentials := NewCredentialRefresher(CredentialRefresherOptions{
			Registration: regOpts,
			WorkerID:     regResp.WorkerID,
			RuntimeJWT:   regResp.RuntimeToken,
			ValidateRefresh: func(result *RefreshTokenResult) error {
				if err := d.validateControllerCredentials(result.WorkerID, result.RuntimeToken); err != nil {
					return err
				}
				return d.validateAndRetainSessionShimRefreshReceipt(result)
			},
			OnRefreshed: func(result *RefreshTokenResult) {
				d.installRefreshedIdentity(result.WorkerID, result.RuntimeToken)
			},
		})
		refreshCreds := credentials.Refresh
		reregister := credentials.OnReregister
		// Retained so a durable-session composition that lands after startup can
		// re-declare this daemon's attestation on the identity the lanes hold,
		// instead of registering a second one (session_shim_composition.go).
		d.mu.Lock()
		d.credentials = credentials
		d.registrationReloadCtx, d.registrationReloadCancel = context.WithCancel(context.Background()) //nolint:gosec // G118: Stop calls the stored cancel.
		d.mu.Unlock()

		// Heartbeat. OnReregister handles reactive credential rejection (the
		// backstop behind the proactive refresher below): on a 401, or on a
		// 404 saying the orchestrator does not recognise this worker, we
		// re-mint via RefreshRuntimeToken — which re-presents the existing
		// registration wherever it still exists rather than replacing it.
		heartbeatOpts := HeartbeatOptions{
			WorkerID:        regResp.WorkerID,
			Hostname:        cfg.Machine.ID,
			OrchestratorURL: cfg.Orchestrator.URL,
			RuntimeJWT:      regResp.RuntimeToken,
			HTTPClient:      d.opts.OrchestratorHTTPClient,
			IntervalSeconds: regResp.HeartbeatIntervalSeconds(),
			GetActiveCount:  d.spawnerActiveCount,
			// Interactive-occupancy split: sample the unclassed total and the
			// interactive + legacy interview subset under one spawner lock so
			// lifecycle changes cannot serialize values from different instants.
			GetActiveSessionCounts: d.spawnerActiveSessionCounts,
			// §D7: quarantined per-session shims are visible capacity. They ride
			// every beat so a consumer can see occupied-but-unreachable load
			// instead of inferring an idle host from an unchanged session count.
			GetQuarantinedSessions: d.QuarantinedSessions,
			GetMaxCount:            d.heartbeatMaxConcurrentSessions,
			GetStatus:              d.RegistrationStatus,
			Region:                 cfg.Machine.Region,
			// Item 8: per-beat CPU/mem load sample → last_cpu_pct/last_mem_pct.
			// Best-effort stdlib probe; omits the load key when it can't sample.
			GetLoad:        SampleLoad,
			GetLoadAverage: SampleLoadAverage,
			OnReregister:   reregister,
			LogWarn: func(format string, args ...any) {
				slog.Warn(fmt.Sprintf(format, args...))
			},
			LogInfo: func(format string, args ...any) {
				slog.Info(fmt.Sprintf(format, args...))
			},
			GetProjectAdmission: func() ProjectAdmissionReport {
				// Read through the spawner, not the config snapshot: the
				// spawner is what the yaml watcher and the platform
				// mutations update, and it also carries satellite-org
				// identities registered via AddProjects/AddEnabledProjectIDs.
				// Reporting the LIVE set is what lets an admission edit reach
				// the platform on the next beat instead of the next restart.
				// The spawner is set before the heartbeat is constructed.
				return ProjectAdmissionReport{
					Mode:              spawner.ProjectAdmissionMode(),
					EnabledProjectIDs: spawner.AllEnabledProjectIDs(),
					Entries:           AllowlistEntriesFromConfig(spawner.AllProjects()),
				}
			},
			// Quota snapshot: subscription windows for this host's
			// signed-in accounts, read at most every 5 minutes per
			// provider and merged with turn-driven updates. Nil-safe:
			// a host with no quota state omits the key.
			GetQuota: d.QuotaSnapshot,
			// Observations: the same quota state as subscription-login
			// items; nil, and omitted, when there is no quota state.
			DrainDeferredAcks: d.drainDeferredScanAcks,
			GetObservations:   d.ObservationReport,
			// Phase 2c: handle platform-queued mutations.
			OnPendingMutations: d.applyPendingMutations,
			// Managed update trust: heartbeat-carried signer/root rotation.
			OnManagedUpdateTrust: d.applyManagedUpdateTrustProjection,
			// Phase 2e: surface hostStatus signals (pool_deleted etc.)
			// to af daemon stats. The latest observed status is stored
			// in d.hostStatus; callers read via Daemon.HostStatus().
			OnHostStatus: d.setLastHostStatus,
			// Platform-provided update defaults ride the same beat.
			// The production consumer records the system snapshot
			// in-memory; the effective resolver prefers explicit
			// host-local values above it. Never persisted to disk.
			OnUpdateDefaults: d.applySystemUpdateDefaults,
			// Three-axis seat state rides every beat: one report per
			// in-flight seat plus the axis-count fold.
			GetSeatStates: d.seatStates,
		}
		if d.sessionShimEnabled() {
			primaryScope := d.sessionShimConfig().orgID()
			heartbeatOpts.GetSessionShim = func() (SessionShimHeartbeatProjection, error) {
				return d.SessionShimHeartbeatProjection(primaryScope)
			}
			heartbeatOpts.OnSessionShimAcknowledged = func(projection SessionShimHeartbeatProjection) {
				d.AcknowledgeSessionShimRecoveryHeartbeat(primaryScope, projection)
			}
		}
		// Wired unconditionally (not only when the shim is enabled at startup):
		// a composition installed after Start moves this daemon onto revisioned
		// beats, and a beat answered with the closed revision-stale conflict is
		// a reconciliation trigger, never a skip-forever. The scope resolves at
		// trigger time for the same reason; the schedule refuses on a daemon
		// with no composed attestation.
		heartbeatOpts.OnSessionShimRevisionStale = func() {
			d.scheduleSessionShimReconciliation(d.sessionShimConfig().orgID(), sessionShimReconcileCauseHeartbeatRefused)
		}
		heartbeat := NewHeartbeatService(heartbeatOpts)
		d.lanesMu.Lock()
		d.heartbeat = heartbeat
		d.lanesMu.Unlock()
		credentials.Attach(heartbeat)
		if d.sessionShimEnabled() {
			if err := heartbeat.StartSynchronized(ctx); err != nil {
				// The same contract as a refused startup registration: the first
				// beat presenting the composition was heard and answered, so a
				// definite platform refusal stands the composition down in
				// process instead of failing startup. A later deferred install
				// with another composed configuration may still found it.
				// Anything else keeps its ordinary error.
				if refused := newSessionShimFoundingRefused(d.sessionShimConfig().orgID(), err); refused != nil {
					slog.Error("session shim: DURABLE SESSIONS ARE OFF for this host — the control plane refused this scope's "+
						"first startup heartbeat; the daemon keeps serving direct-owned "+
						"sessions (shim-boot-dead-lineage-tolerance-2026-09-06)",
						"scope", refused.Scope, "refusal", refused.Err)
					d.retainSessionShimFoundingRefusal(refused)
					// The heartbeat service itself keeps running: it carries the
					// in-flight sessions' lock refresh and user-turn piggyback,
					// and a later deferred install rings its first projected
					// beat through it. Only the shim projection is cleared —
					// with the attestation stood down there is nothing to
					// project — so the beats below attest a host that does not
					// do durable sessions.
					heartbeat.SetSessionShimProjection(nil, nil)
					d.standDownSessionShimAfterRefusedStartupFounding()
					// Unlike a refused founding registration, this founder's
					// registration was ACCEPTED: the control plane records the
					// host as composed, and the shared credential lane was built
					// presenting that attestation. Withdraw it on the wire, the
					// way a failed deferred install that had already declared
					// does. Otherwise the next refresh re-presents the refused
					// founder, a full re-registration mints an auth-only identity
					// for a composition this host abandoned, and the beats below
					// are silence from a host the control plane believes is
					// composed.
					d.redeclareSessionShimStandDown(ctx, d.SessionShimHostAttestation())
					heartbeat.Start()
				} else {
					return fmt.Errorf("session shim: first recovery heartbeat: %w", err)
				}
			}
			if !d.sessionShimReadinessWithdrawn.Load() {
				spawner.Resume()
			}
			d.lifecycleMu.Lock()
			if d.ownsLifecycleLocked(lease) && d.stopGen == nil && !d.sessionShimReadinessWithdrawn.Load() {
				d.setState(StateRunning)
			}
			d.lifecycleMu.Unlock()
		}

		// Live quota probes — the reads that fill the quota cache
		// behind the heartbeat quota field. The first attempts fire
		// immediately, so a host with signed-in harnesses reports
		// quota within one probe interval of starting; stream updates
		// from live sessions fold in through the usage route while
		// the probes are the authoritative refresh.
		d.quotaPoller = newQuotaPoller(d.quota, d.quotaProbes())
		d.quotaPoller.antigravityInterval = d.antigravityReadInterval
		d.quotaPoller.Start()

		// Hourly orphan-sweep loop — the startup pass in sweepCodexOrphans
		// covers restart leftovers; this covers everything that lands
		// mid-uptime and everything a budget-capped startup pass never
		// reached. Nil sweeper is a no-op (see startCodexOrphanSweepLoop);
		// otherwise the loop is a plain ctx-bound goroutine like the
		// quota poller above — except the poller is explicitly stopped
		// and this loop is not. That asymmetry is deliberate: the poller
		// shells out to live harness CLIs on a 5-minute cadence, so a
		// lingering tick after drain starts spends real process spawns
		// against a daemon that is shutting down. The sweep loop ticks
		// hourly, each pass independently bounded by
		// codexOrphanSweepTimeout, and its next tick after Stop begins
		// is at most one stale pass — the same posture as the
		// log-rotation and quarantine-cleanup tickers the production
		// entry point runs (see afcli/daemon_run.go), which likewise
		// end with their parent context rather than with Stop.
		d.startCodexOrphanSweepLoop(ctx)
		d.startTempJanitorLoop(ctx)

		// Poll loop — the binding constraint that makes the daemon actually
		// receive work. Without this the platform's heartbeat-only sidecar
		// behaviour holds: the worker shows "active" but never picks up
		// queued sessions. (REN-v0.4.1.)
		//
		// Gated on real registration. Stub registrations have no platform poll
		// endpoint to call; starting the loop just floods logs with HTTP errors.
		if !strings.HasPrefix(regResp.RuntimeToken, "stub.") {
			interval := regResp.PollIntervalSeconds()
			if interval <= 0 {
				interval = 5
			}
			poller := NewPollService(PollOptions{
				OnCodeSurvival:  scanLane.Handler,
				WorkerID:        regResp.WorkerID,
				OrchestratorURL: cfg.Orchestrator.URL,
				RuntimeJWT:      regResp.RuntimeToken,
				HTTPClient:      d.opts.OrchestratorHTTPClient,
				IntervalSeconds: interval,
				// Stamps the non-agent lane executors' result/log context with
				// the running binary's version rather than the library default.
				WorkerVersion: d.EffectiveVersion(),
				LogWarn: func(format string, args ...any) {
					slog.Warn(fmt.Sprintf(format, args...))
				},
				LogInfo: func(format string, args ...any) {
					slog.Info(fmt.Sprintf(format, args...))
				},
				OnWork: func(item PollWorkItem) error {
					return d.handlePollWorkItem(item, cfg.Orchestrator.URL)
				},
				OnReregister: reregister,
				OnSessionShimAdoptionNotReady: func() {
					// Reconciliation resolves readiness before it republishes. Keep
					// that potentially blocking resolver call off the poll loop.
					d.scheduleSessionShimReconciliation(d.sessionShimConfig().orgID(), sessionShimReconcileCausePollRefused)
				},
				// Honour the host-status signal the heartbeat already
				// receives: when the bound capacity pool is deleted,
				// draining, or disabled, stop claiming new work while
				// leaving in-flight sessions alone.
				ClaimSuspended: d.claimSuspended,
				// Per-organization admission inside the tick: a scope
				// whose first heartbeat is still pending — or whose
				// founding the platform refused — holds only its own
				// work items while every other ready scope keeps
				// claiming.
				ClaimSuspendedForOrg: d.claimSuspendedForOrg,
			})
			credentials.Attach(poller)
			d.lifecycleMu.Lock()
			d.poller = poller
			d.lifecycleMu.Unlock()

			// Proactive token refresh — re-mint the runtime JWT shortly
			// BEFORE expiry so the steady state is one quiet scheduled
			// refresh per TTL window instead of the reactive hourly
			// 401→refresh log cycle on both the heartbeat and poll paths.
			// Gated like the poll loop: stub registrations have no platform
			// to refresh against.
			d.tokenRefresher = newTokenRefresher(tokenRefresherOptions{
				ExpiresAt: parseTokenExpiry(regResp.RuntimeTokenExpiresAt),
				Refresh: func(rctx context.Context) (time.Time, error) {
					result, err := refreshCreds(rctx, "proactive-expiry")
					if err != nil {
						return time.Time{}, err
					}
					return parseTokenExpiry(result.RuntimeTokenExpiresAt), nil
				},
			})
			d.tokenRefresher.Start()
		}
	}

	// Opt-in anonymous usage count — the weekly scheduler for the
	// operator-consented installation count. The loop reads the live
	// config each tick so `host set` takes effect without a restart;
	// disabled or unconfigured sends nothing at all.
	d.startUsagePingLoop(ctx)

	// Phase 3b: hot-reload daemon.yaml on direct edits. Without this,
	// `vim ~/.donmai/daemon.yaml` then :w leaves the running daemon with
	// stale in-memory state until restart — a real silent-staleness gap
	// the design doc flagged. The watcher makes operator edits
	// take effect within half a second and pushes the new allowlist
	// into the spawner. The platform sees the changed hash on the next
	// heartbeat and emits daemon.allowlist.reported automatically.
	if d.opts.ConfigPath != "" {
		stop, err := startYamlWatcher(ctx, d.opts.ConfigPath, d.onYamlChanged)
		if err != nil {
			slog.Warn("daemon: yaml watcher disabled",
				"path", d.opts.ConfigPath, "err", err.Error())
		} else {
			d.yamlWatcherStop = stop
		}
	}

	// Translating-gateway loopback host (opt-in; ADR-2026-07-24 / 08). Started
	// after registration and the yaml watcher so a gateway failure never blocks
	// the daemon coming online — it is a best-effort side service at M1.
	if d.opts.EnableGateway {
		d.startGateway(ctx)
	}

	if local != nil && d.controlURL.Load() != nil {
		if err = local.publishEndpoint(ctx); err != nil {
			return err
		}
	}
	d.lifecycleMu.Lock()
	if err := ctx.Err(); err != nil {
		d.lifecycleMu.Unlock()
		return err
	}
	if d.ownsLifecycleLocked(lease) && d.stopGen == nil {
		if !d.sessionShimReadinessWithdrawn.Load() {
			d.setState(StateRunning)
		}
		// A heartbeat reports the state, so the first one waits until the
		// daemon has reached it. With durable sessions the loop runs already.
		if heartbeat := d.heartbeatService(); heartbeat != nil {
			heartbeat.Start()
		}
		// Initialization is complete even when shim claim readiness is still
		// recovering. Diagnostics must remain available in that state.
		d.pollStartupContext = ctx
		d.activateStartupPollingLocked()
	}
	d.lifecycleMu.Unlock()
	// Opt-in scheduled auto-update (see auto_update_scheduler.go): one
	// cancellable, non-overlapping loop owned by Start/Stop. It starts
	// only for explicitly opted-in configs (nightly/on-release schedule
	// plus a configured origin plus pinned signers); every other config
	// stays inert with no goroutine and no network calls. Nothing below
	// fails, so a failed Start can never leak the loop.
	d.startAutoUpdateScheduler()
	// Dead sessions of an earlier daemon are reported from here on, apart from
	// every registration above, so a refused report costs this daemon nothing.
	if _, watch := spawner.direct.pending(); watch && d.credentials != nil && !isStubRuntimeToken(regResp.RuntimeToken) {
		done := make(chan struct{})
		d.mu.Lock()
		d.directWatchDone = done
		d.mu.Unlock()
		go func() {
			defer close(done)
			spawner.direct.monitor(d.registrationReloadCtx, d.credentials, &d.identityUse)
		}()
	}
	localStarted = true
	started = true
	// The first heartbeat has been answered, so a session whose carrier could
	// not be activated above may now publish its own recovery.
	d.releaseStartupActivationFailures()
	d.adoptUnansweredSessionShims()
	return nil
}

// startGateway constructs and starts the translating-gateway loopback host with
// a local JSONL cost ledger under the brand state dir. Best-effort: a ledger or
// listener failure logs a warning and leaves the gateway disabled rather than
// failing daemon startup.
func (d *Daemon) startGateway(ctx context.Context) {
	ledgerPath := statepath.Resolve("gateway/cost-events.jsonl", "")
	var sink costfeed.Sink
	if ledgerPath != "" {
		if l, err := costfeed.NewJSONLLedger(ledgerPath); err != nil {
			slog.Warn("daemon: gateway cost ledger unavailable; using in-memory sink", "err", err.Error())
			sink = &costfeed.MemorySink{}
		} else {
			sink = l
		}
	} else {
		sink = &costfeed.MemorySink{}
	}

	g := gateway.New(gateway.Options{Sink: sink})
	if err := g.Start(ctx); err != nil {
		slog.Warn("daemon: translating gateway failed to start", "err", err.Error())
		return
	}
	d.mu.Lock()
	d.gateway = g
	d.gatewayLedger = ledgerPath
	d.mu.Unlock()
	slog.Info("daemon: translating gateway started", "addr", g.Addr())
}

// GatewayStatus returns the current gateway status for the
// /api/daemon/gateway surface. When the gateway is disabled it reports
// enabled:false with the OSS-supported surface list.
func (d *Daemon) GatewayStatus() gateway.Status {
	d.mu.RLock()
	g := d.gateway
	ledger := d.gatewayLedger
	d.mu.RUnlock()
	if g == nil {
		return gateway.Status{Enabled: false, Surfaces: gateway.SupportedSurfaces()}
	}
	return g.Status(ledger)
}

// onYamlChanged is the config watcher's callback wired in Start(). It publishes
// project, local-source and exact session-ceiling changes while preserving
// restart-bound capacity fields and the orchestrator URL.
func (d *Daemon) onYamlChanged(cfg *Config) {
	// Serialize whole reloads: the prove round trip below runs with d.mu
	// released, so without this a second write landing mid-flight would
	// validate against the pre-flight filed generation (see yamlReloadMu).
	d.yamlReloadMu.Lock()
	defer d.yamlReloadMu.Unlock()
	// A local dispatch holds this read lease through its authority transition.
	// Publish the new policy under the writer lease, then release it before
	// calling source factories or other external code.
	releasePolicy := func() {}
	if local := d.localRuntime.Load(); local != nil {
		local.policyMu.Lock()
		releasePolicy = local.policyMu.Unlock
	}
	d.mu.Lock()
	if d.config == nil {
		d.mu.Unlock()
		releasePolicy()
		return
	}
	before := AllowlistEntriesFromConfig(d.config.EffectiveProjectConfigs())
	after := AllowlistEntriesFromConfig(cfg.EffectiveProjectConfigs())
	beforeIDs := strings.Join(d.config.EffectiveEnabledProjectIDs(), "\x00")
	afterIDs := strings.Join(cfg.EffectiveEnabledProjectIDs(), "\x00")
	projectsChanged := allowlistHash(before) != allowlistHash(after) || beforeIDs != afterIDs || d.config.EffectiveProjectAdmissionMode() != cfg.EffectiveProjectAdmissionMode()
	localChanged := !reflect.DeepEqual(d.config.LocalRuntime, cfg.LocalRuntime)
	var beforeRepositories, afterRepositories []LocalGitHubRepository
	if d.config.LocalRuntime != nil {
		beforeRepositories = d.config.LocalRuntime.Repositories
	}
	if cfg.LocalRuntime != nil {
		afterRepositories = cfg.LocalRuntime.Repositories
	}
	repositoriesChanged := !reflect.DeepEqual(beforeRepositories, afterRepositories)
	if limit := cfg.Capacity.MaxConcurrentScans; limit > 0 && limit != d.config.Capacity.MaxConcurrentScans {
		d.config.Capacity.MaxConcurrentScans = limit
		processScans.resize(limit)
	}
	capacityChanged := d.config.Capacity.MaxConcurrentSessions != cfg.Capacity.MaxConcurrentSessions
	usagePingChanged := d.config.UsagePing != cfg.UsagePing
	seatBudgetChanged := d.config.Capacity.SeatBudget != cfg.Capacity.SeatBudget
	seatQoSChanged := d.config.Capacity.SeatQoS != cfg.Capacity.SeatQoS
	// A rotated registration token rides alongside project changes: the new
	// key must be adopted before the re-registration below, or the reload
	// presents the revoked generation. Adoption is validated inside (a token
	// for a different orchestrator or with a foreign shape is refused and
	// the previous generation stays), so checking for the change here only
	// decides whether the reload path runs at all.
	registrationTokenChanged := d.credentials != nil && cfg.Orchestrator.AuthToken != "" && cfg.Orchestrator.AuthToken != d.config.Orchestrator.AuthToken
	// The authored bit is part of the block: an operator adding or removing
	// an explicit "channel: stable" leaves AutoUpdate DeepEqual-unchanged
	// (the default fill is also stable), yet flips whether the local value
	// masks the system snapshot and whether WriteConfig keeps the line.
	autoUpdateChanged := !reflect.DeepEqual(d.config.AutoUpdate, cfg.AutoUpdate) ||
		d.config.autoUpdateChannelAuthored != cfg.autoUpdateChannelAuthored
	if !projectsChanged && !localChanged && !capacityChanged && !seatBudgetChanged && !seatQoSChanged && !registrationTokenChanged && !usagePingChanged && !autoUpdateChanged {
		d.mu.Unlock()
		releasePolicy()
		return
	}
	if cfg.Capacity.MaxConcurrentSessions < 0 {
		d.mu.Unlock()
		releasePolicy()
		slog.Warn("[yaml-watcher] rejected negative session limit")
		return
	}
	if capacityChanged {
		if spawner := d.Spawner(); spawner != nil {
			if err := spawner.SetMaxConcurrentSessions(cfg.Capacity.MaxConcurrentSessions); err != nil {
				d.mu.Unlock()
				releasePolicy()
				slog.Warn("[yaml-watcher] rejected session limit", "error", err)
				return
			}
		}
		d.config.Capacity.MaxConcurrentSessions = cfg.Capacity.MaxConcurrentSessions
	}
	if seatBudgetChanged {
		if err := validateSeatBudget(cfg.Capacity.SeatBudget); err != nil {
			d.mu.Unlock()
			releasePolicy()
			slog.Warn("[yaml-watcher] rejected seat budget", "error", err)
			return
		}
		// Re-resolve against the (possibly new) seat count so derived
		// shares track the live capacity. Seats already running keep the
		// budget they started with; only new spawns see the new share.
		resolved := resolveSeatBudget(cfg.Capacity.SeatBudget, cfg.Capacity.MaxConcurrentSessions, 0, 0)
		if spawner := d.Spawner(); spawner != nil {
			spawner.SetSeatBudget(SeatBudget{
				CPUs:     resolved.CPUs,
				MemoryMB: resolved.MemoryMB,
				IOWeight: resolved.IOWeight,
				Mode:     string(resolved.Mode),
			})
		}
		d.config.Capacity.SeatBudget = cfg.Capacity.SeatBudget
	}
	if seatQoSChanged {
		if err := validateSeatQoS(cfg.Capacity.SeatQoS); err != nil {
			d.mu.Unlock()
			releasePolicy()
			slog.Warn("[yaml-watcher] rejected seat scheduling class", "error", err)
			return
		}
		// Seats already running keep the class they started with;
		// only new spawns see the new class.
		if spawner := d.Spawner(); spawner != nil {
			if err := spawner.SetSeatQoS(cfg.Capacity.SeatQoS); err != nil {
				d.mu.Unlock()
				releasePolicy()
				slog.Warn("[yaml-watcher] rejected seat scheduling class", "error", err)
				return
			}
		}
		d.config.Capacity.SeatQoS = cfg.Capacity.SeatQoS
	}
	if usagePingChanged {
		d.config.UsagePing = cfg.UsagePing
		if !cfg.UsagePingEnabled() {
			// Disabling cancels queued work: no stale schedule
			// survives the opt-out, and no future transmission
			// is attempted until the operator opts back in.
			cancelUsagePing(DefaultUsagePingStatePath())
		}
	}
	if autoUpdateChanged {
		// The scheduled loop re-checks this block on every tick, so a
		// revoked opt-in (scheduled off, cleared cdnBase, manual
		// schedule, removed signers) goes inert without a restart. The
		// watcher file was already validated on load, so adoption is
		// unconditional.
		d.config.AutoUpdate = cfg.AutoUpdate
		d.config.autoUpdateChannelAuthored = cfg.autoUpdateChannelAuthored
		if cfg.AutoUpdate.Signers != nil {
			signers := make([]UpdateSigner, len(cfg.AutoUpdate.Signers))
			copy(signers, cfg.AutoUpdate.Signers)
			d.config.AutoUpdate.Signers = signers
		}
	}
	var pendingRotation, rotationFiledPrevious string
	var wantRotation bool
	if projectsChanged || localChanged {
		if cfg.LocalRuntime == nil {
			d.config.LocalRuntime = nil
		} else {
			local := *cfg.LocalRuntime
			local.Repositories = append([]LocalGitHubRepository(nil), local.Repositories...)
			if local.ExecutionSecurity != nil {
				policy := *local.ExecutionSecurity
				local.ExecutionSecurity = &policy
			}
			d.config.LocalRuntime = &local
		}
		d.config.ProjectAdmissionVersion = cfg.ProjectAdmissionVersion
		d.config.EnabledProjectIDs = cfg.EffectiveEnabledProjectIDs()
		d.config.ProjectAdmissionMode = cfg.ProjectAdmissionMode
		d.config.Repositories = cfg.Repositories
		d.config.Projects = cfg.Projects
		if spawner := d.Spawner(); spawner != nil {
			spawner.SetProjectConfiguration(cfg.EffectiveProjectConfigs(), cfg.EffectiveEnabledProjectIDs())
			spawner.SetProjectAdmissionMode(cfg.EffectiveProjectAdmissionMode())
		}
		if registrationTokenChanged {
			if next, _, ok := d.registrationRotationCandidateLocked(cfg); ok {
				pendingRotation, rotationFiledPrevious, wantRotation = next, d.config.Orchestrator.AuthToken, true
			}
			// A refused candidate already logged above: the previous
			// generation stays and the declaration below still publishes
			// under it.
		}
		if !wantRotation {
			d.refreshRegistrationProjectsLocked()
		}
	} else if registrationTokenChanged {
		// A pure rotation: the project declaration is unchanged, so there is
		// nothing to publish — but the proven generation still needs
		// presenting to the control plane, so the rotation below is followed
		// by a re-registration under it. A refused token leaves the
		// registration exactly as it was, so there is nothing to re-present:
		// re-registering anyway would mint a fresh worker identity on every
		// later write of the same refused file. Validation happens under the
		// lock; the proof runs outside it below.
		if next, _, ok := d.registrationRotationCandidateLocked(cfg); ok {
			pendingRotation, rotationFiledPrevious, wantRotation = next, d.config.Orchestrator.AuthToken, true
		}
	}
	// Prove outside d.mu: rotation performs network I/O and takes the
	// refresher's operation slot, so holding the daemon lock across it would
	// stall every other daemon reader for the round trip.
	creds := d.credentials
	reloadCtx := d.registrationReloadCtx
	wantProjectPublish := wantRotation && (projectsChanged || localChanged)
	d.mu.Unlock()
	releasePolicy()

	if autoUpdateChanged {
		// Reconcile the loop outside d.mu: start takes the lifecycle
		// metadata lock and reads the config, so holding the daemon
		// lock across it would nest the two. A revoked opt-in stops the
		// loop promptly; a fresh opt-in starts it without a restart; a
		// change between two opted-in schedules restarts the loop so the
		// outstanding timer is rearmed (keeping the old loop would
		// retain its already-computed wait, e.g. nightly keeping a
		// 23-hour wait after a reload to hourly). Stop-then-start is
		// idempotent (stop is a no-op when none runs) and re-reads the
		// live config for the new cadence. A queued watcher callback
		// that waited behind yamlReloadMu while Stop completed must not
		// recreate the loop after terminal publication: start itself
		// refuses once a stop generation exists, and this reconcile is
		// skipped outright once stopping began.
		d.lifecycleMu.Lock()
		stopping := d.stopGen != nil
		d.lifecycleMu.Unlock()
		if !stopping {
			if autoUpdateSchedulerWanted(cfg) {
				d.stopAutoUpdateScheduler()
				d.startAutoUpdateScheduler()
			} else {
				d.stopAutoUpdateScheduler()
			}
		}
	}

	if wantRotation && creds != nil {
		ctx := reloadCtx
		if ctx == nil {
			ctx = context.Background()
		}
		proveCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, rotateErr := creds.RotateRegistrationToken(proveCtx, pendingRotation, "registration-token-rotated")
		cancel()
		d.mu.Lock()
		if rotateErr != nil {
			slog.Warn("[yaml-watcher] refused rotated registration token", "error", rotateErr)
		} else {
			if d.config != nil {
				d.adoptProvenRegistrationRotationLocked(pendingRotation, rotationFiledPrevious)
			}
			if !wantProjectPublish && d.credentials != nil && d.registrationReloadCtx != nil {
				// A pure rotation presents the proven generation to the
				// control plane, matching the project-reload path below.
				d.credentials.RequestReregister(d.registrationReloadCtx)
			}
		}
		if wantProjectPublish && d.config != nil && d.credentials != nil {
			// Publish the staged declaration now that the proven
			// generation is held, so the re-registration presents it. On a
			// refused rotation this publishes under the previous
			// generation instead.
			d.refreshRegistrationProjectsLocked()
		}
		d.mu.Unlock()
	}

	if repositoriesChanged {
		if local := d.localRuntime.Load(); local != nil {
			if err := local.reconfigure(afterRepositories); err != nil {
				slog.Warn("local source policy reload held", "error", err)
			}
		}
	}
	slog.Info("[yaml-watcher] reloaded configuration", "beforeCount", len(before), "afterCount", len(after), "maxConcurrentSessions", cfg.Capacity.MaxConcurrentSessions)
}

// refreshRegistrationProjectsLocked follows a committed config/spawner
// projection. Both the YAML watcher and platform mutation path call it with
// d.mu held, so overlapping edits cannot publish an older projection last.
func (d *Daemon) refreshRegistrationProjectsLocked() {
	if d.credentials == nil || d.config == nil {
		return
	}
	d.credentials.UpdateRegistrationProjects(
		AllowlistEntriesFromConfig(d.config.EffectiveProjectConfigs()),
		d.config.EffectiveEnabledProjectIDs(),
		d.config.EffectiveProjectAdmissionMode(),
	)
	if d.registrationReloadCtx != nil {
		d.credentials.RequestReregister(d.registrationReloadCtx)
	}
}

// registrationRotationCandidateLocked validates a reloaded registration token
// against the running registration without mutating anything, so the caller
// can prove the candidate via RotateRegistrationToken outside d.mu (which
// performs network I/O and takes the refresher's operation slot) and commit
// it only on success. The reloaded value wins over the previous generation
// only when it still names the running registration: the orchestrator URL
// must be unchanged (a re-home is a restart-level change the watcher never
// applies) and the token must pass the shared platform-shape door (see
// isAdoptableRegistrationToken — a blank or foreign credential is never
// adopted mid-flight). The running registration must itself be a platform
// registration: a daemon that booted on the stub path never started its poll
// loop, so switching it to a real registration live would leave a worker that
// heartbeats but never claims work — promoting it is a restart. A refused
// token leaves the previous generation in place. Returns the candidate and
// the generation it would replace. Caller holds d.mu.
func (d *Daemon) registrationRotationCandidateLocked(cfg *Config) (nextToken, previousToken string, ok bool) {
	if d.credentials == nil || d.config == nil || cfg == nil {
		return "", "", false
	}
	previousToken, runningURL := d.credentials.Registration()
	nextToken = cfg.Orchestrator.AuthToken
	if nextToken == "" || nextToken == previousToken {
		return "", "", false
	}
	if normalizeOrchestratorURL(cfg.Orchestrator.URL) != normalizeOrchestratorURL(runningURL) {
		slog.Warn("[yaml-watcher] refused rotated registration token for a different orchestrator")
		return "", "", false
	}
	if !isAdoptableRegistrationToken(nextToken) {
		slog.Warn("[yaml-watcher] refused rotated registration token with an unrecognized shape")
		return "", "", false
	}
	if !looksLikeRegistrationToken(previousToken) {
		slog.Warn("[yaml-watcher] refused registration token: the running daemon is not platform-registered; restart to register")
		return "", "", false
	}
	return nextToken, previousToken, true
}

// adoptProvenRegistrationRotationLocked commits a token generation the
// refresher has already proven against the control plane via
// RotateRegistrationToken. Only the filed generation pointer moves here; the
// refresher already holds the proven token. filedPrevious is the filed
// generation observed when the candidate was validated: when a concurrent
// watcher update moved the filed generation while the prove round trip was in
// flight, the newer filing wins and this commit is skipped. Caller holds d.mu.
func (d *Daemon) adoptProvenRegistrationRotationLocked(nextToken, filedPrevious string) {
	if d.config == nil || nextToken == "" {
		return
	}
	if d.config.Orchestrator.AuthToken == nextToken {
		return
	}
	// Commit only when the filed generation still names the generation the
	// rotation proved against: a concurrent watcher update that landed while
	// the prove round trip was in flight is newer and must win.
	if d.config.Orchestrator.AuthToken != filedPrevious {
		slog.Warn("[yaml-watcher] rotation superseded by a newer filed generation; proven generation kept in memory only")
		return
	}
	d.config.Orchestrator.AuthToken = nextToken
	slog.Info("[yaml-watcher] adopted rotated registration token")
}

// normalizeOrchestratorURL canonicalizes an orchestrator URL for identity
// comparison: a trailing slash is a serialization detail, not a re-home.
func normalizeOrchestratorURL(url string) string {
	if url == "" {
		return ""
	}
	trimmed := url
	for len(trimmed) > 0 && trimmed[len(trimmed)-1] == '/' {
		trimmed = trimmed[:len(trimmed)-1]
	}
	return trimmed
}

// Stop begins a one-way terminal transition. An incomplete drain leaves the
// daemon in StateDraining with Done open so a later bounded Stop call can finish
// the same transition. Only a fully drained daemon stops its loops, reports
// StateStopped, and closes Done. No shutdown wait outlives ctx: an uncooperative
// poll callback or landing hook may delay completion, but cannot hold a caller
// past its own deadline.
func (d *Daemon) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// The window starts here: time spent waiting for another lifecycle owner
	// must not push the end of the stop past the service manager's limit.
	window := d.sessionStopWindow()
	sessionDeadline := window.waitUntil(ctx, time.Now())
	defer d.stopCallers.join(ctx)()

	// A completed generation has an immutable result, including for callers whose
	// own context has already expired.
	d.lifecycleMu.Lock()
	if gen := d.stopGen; gen != nil && gen.terminal {
		err := gen.terminalErr
		d.lifecycleMu.Unlock()
		return err
	}
	d.lifecycleMu.Unlock()

	// Bound a hosted upgrade attempt: cancel its execution context before
	// waiting on the lifecycle lease so Shutdown never waits past the
	// attempt's own bound. The attempt records a failure outcome and
	// releases the lease; Stop then proceeds.
	d.cancelHostUpgrades()

	// Cancel the scheduled-update loop before waiting for the lifecycle
	// lease: an in-flight scheduled Update holds the update lease while
	// its attempt context (a child of the scheduler context) bounds
	// updater construction and downloads. Canceling first lets an
	// attempt blocked on a trust-root FIFO observe cancellation,
	// release the lease, and let the claim below succeed within the
	// caller's deadline. The join itself is bounded by ctx. A second
	// idempotent stop after the stop generation is published catches a
	// loop a concurrent watcher reload started in the window between
	// this cancel and that publication.
	d.stopAutoUpdateSchedulerContext(ctx)

	lease, err := d.claimLifecycle(ctx, lifecycleStop)
	if err != nil {
		// Prefer a terminal result that raced the caller's wait over its now-stale
		// context error. This makes repeated Stop idempotent after completion.
		d.lifecycleMu.Lock()
		if gen := d.stopGen; gen != nil && gen.terminal {
			err = gen.terminalErr
		}
		d.lifecycleMu.Unlock()
		return err
	}
	defer d.releaseLifecycle(lease)

	d.lifecycleMu.Lock()
	if gen := d.stopGen; gen != nil && gen.terminal {
		err := gen.terminalErr
		d.lifecycleMu.Unlock()
		return err
	}
	if d.stopGen == nil {
		d.stopGen = &stopGeneration{id: lease.id}
	}
	gen := d.stopGen
	// Reassert draining on retries. Nothing may reopen admission once this
	// generation exists, even if a previous attempt was incomplete. Stop owns
	// termination from here; an operator drain wait ends without terminating.
	d.cancelManualDrainLocked(errDrainSuperseded)
	d.cancelSchedulerDrainLocked(false)
	d.setDrainMode(afclient.DrainModeAll)
	d.setState(StateDraining)
	// Recovery attempts are daemon-owned work. Stop cancels them at drain start
	// rather than leaving an admitted network prepare to outlive the daemon.
	d.shims.stopRecovery()
	poller := d.poller
	spawner := d.Spawner()
	heartbeat := d.heartbeatService()
	refresher := d.tokenRefresher
	d.lifecycleMu.Unlock()
	// The observations.scan queue observes Stop only once Stop owns the
	// lifecycle: a Stop that never acquires the lease (contended owner,
	// expired caller context) must leave scans enabled. The worker and the
	// slot wait observe the scanner's context, pending requests fail closed,
	// and the worker exits.
	d.cancelObservationScans()
	// An Antigravity read ends with the daemon: its program's process
	// group is killed and its usage directory removed.
	d.stopAntigravityReads()
	d.mu.RLock()
	reloadCancel := d.registrationReloadCancel
	directWatchDone := d.directWatchDone
	credentials := d.credentials
	d.mu.RUnlock()
	if reloadCancel != nil {
		reloadCancel()
	}

	// Stop the scheduled-update loop first so no new Update can begin
	// racing the drain below; an in-flight attempt ends with its bounded
	// attempt context. The join itself is bounded by the caller's Stop
	// deadline, so a never-settling pre-check cannot hold shutdown past it.
	d.stopAutoUpdateSchedulerContext(ctx)

	// Start every shutdown barrier before waiting for any of them. In particular,
	// an unjoinable poll or landing callback must not suppress worker admission
	// closure or process-group termination.
	if spawner != nil {
		spawner.Pause()
	}
	var pollDone <-chan struct{}
	if poller != nil {
		pollDone = poller.beginStop()
	}
	landingDone := d.beginLandingStop()
	var localDone <-chan struct{}
	if local := d.localRuntime.Load(); local != nil {
		localDone = local.beginStop()
	}

	var drainErr error
	if spawner != nil {
		drainErr = spawner.drainThenStop(ctx, sessionDeadline, window, &d.stopCallers)
	}

	pollErr := errors.Join(waitCompletionContext(ctx, pollDone), waitCompletionContext(ctx, localDone))
	landingErr := waitCompletionContext(ctx, landingDone)
	if landingErr == nil {
		landingErr = waitCompletionContext(ctx, d.conversationSweepDone)
	}
	var reloadErr error
	if credentials != nil {
		reloadErr = credentials.WaitReregister(ctx)
	}
	if reloadErr == nil {
		reloadErr = waitCompletionContext(ctx, directWatchDone)
	}
	if reloadErr == nil && spawner != nil {
		// A session that just ended may still be writing the list. Wait for it as
		// long as the caller allows, but an unfinished write never fails a stop.
		saved := make(chan struct{})
		go func() {
			defer close(saved)
			spawner.direct.save()
		}()
		_ = waitCompletionContext(ctx, saved)
	}
	attemptErr := drainErr
	if attemptErr == nil {
		attemptErr = pollErr
	}
	if attemptErr == nil {
		attemptErr = landingErr
	}
	if attemptErr == nil {
		attemptErr = reloadErr
	}
	if attemptErr != nil {
		if hook := d.stopAttemptBeforeRelease; hook != nil {
			hook(attemptErr)
		}
		return attemptErr
	}

	if local := d.localRuntime.Load(); local != nil {
		if err := local.close(ctx); err != nil {
			return err
		}
	}

	// Only a fully joined attempt owns terminal publication. The loop stoppers
	// precede the terminal state and Done publication, but never run under the
	// lifecycle metadata lock.
	if heartbeat != nil {
		heartbeat.Stop()
	}
	if refresher != nil {
		refresher.Stop()
	}
	d.lifecycleMu.Lock()
	quotaPoller := d.quotaPoller
	d.quotaPoller = nil
	d.lifecycleMu.Unlock()
	if quotaPoller != nil {
		quotaPoller.Stop()
	}

	d.lifecycleMu.Lock()
	if !d.ownsLifecycleLocked(lease) || d.stopGen != gen || d.stopGen.id != gen.id || gen.terminal {
		err := gen.terminalErr
		d.lifecycleMu.Unlock()
		return err
	}
	watcherStop := d.yamlWatcherStop
	d.yamlWatcherStop = nil
	d.lifecycleMu.Unlock()
	if watcherStop != nil {
		watcherStop()
	}

	// Release adopted per-session shims WITHOUT stopping them (§D1/§D10). This
	// is the whole point of shim ownership: shutting the daemon down drops a
	// socket, and each shim keeps its harness and starts its bounded orphan clock
	// until the next daemon adopts. Stopping them here would make an ordinary
	// restart destructive again, which is the defect the ADR exists to remove.
	d.releaseAdoptedSessionShims(ctx)

	// Tear the translating gateway down (releases its loopback listener and
	// every session route). Best-effort, bounded by ctx.
	d.mu.Lock()
	gw := d.gateway
	d.gateway = nil
	keeper := d.repoKeeper
	d.repoKeeper = nil
	d.mu.Unlock()
	if gw != nil {
		_ = gw.Stop(ctx)
	}
	// Release the keeper's store root handle. Outstanding leases stay
	// valid until their own Release; no new Acquire can arrive after
	// the state below publishes Stopped.
	if keeper != nil {
		_ = keeper.Close()
	}

	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	if !d.ownsLifecycleLocked(lease) || d.stopGen != gen || d.stopGen.id != gen.id {
		return nil
	}
	if gen.terminal {
		return gen.terminalErr
	}
	gen.terminal = true
	gen.terminalErr = nil
	// State is the published completion fact; close Done only after readers can
	// observe it, so a Done waiter never sees the stale StateDraining value.
	d.setState(StateStopped)
	d.doneOnce.Do(func() { close(d.doneCh) })
	return gen.terminalErr
}

func (d *Daemon) drainTimeout() time.Duration {
	timeout := 30 * time.Second
	if cfg := d.Config(); cfg != nil && cfg.AutoUpdate.DrainTimeoutSeconds > 0 {
		timeout = time.Duration(cfg.AutoUpdate.DrainTimeoutSeconds) * time.Second
	}
	return timeout
}

// requestAutoUpdateRestart hands a successful scheduled swap to the
// supervisor: the new binary is on disk and this process exits with the
// restart code so the supervisor execs it. The hook seam lets tests
// observe the handoff without exiting the test process.
func (d *Daemon) requestAutoUpdateRestart() {
	if d.autoUpdateRestartHook != nil {
		d.autoUpdateRestartHook()
		return
	}
	os.Exit(ExitCodeRestart)
}

// beginLandingStop fences future callback admission, cancels entered callbacks,
// and returns the one completion channel for the active landing generation. Once
// stopping is true no callback can replace this channel.
func (d *Daemon) beginLandingStop() <-chan struct{} {
	d.landingMu.Lock()
	d.landingStopping = true
	if d.landingCancel != nil {
		d.landingCancel()
	}
	done := d.landingDone
	d.landingMu.Unlock()
	return done
}

func waitCompletionContext(ctx context.Context, done <-chan struct{}) error {
	if done == nil {
		return nil
	}
	// Prefer an already-complete barrier over an already-canceled caller. This
	// preserves idempotent Stop completion after the final worker/callback exits.
	select {
	case <-done:
		return nil
	default:
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// NormalizeDrainMode validates and normalizes a drain mode string: empty or
// "all" returns DrainModeAll, "direct_owned" returns DrainModeDirectOwned, and
// any other value returns an error.
func NormalizeDrainMode(mode afclient.DrainMode) (afclient.DrainMode, error) {
	switch mode {
	case "", afclient.DrainModeAll:
		return afclient.DrainModeAll, nil
	case afclient.DrainModeDirectOwned:
		return afclient.DrainModeDirectOwned, nil
	default:
		return "", fmt.Errorf("invalid drain mode %q (want %q or %q)", mode, afclient.DrainModeAll, afclient.DrainModeDirectOwned)
	}
}

// DrainWithMode initiates a drain with the selected mode and optional
// terminate-after deadline.
//
// In DrainModeAll (or empty), behavior is identical to DrainTerminateAfter.
// In DrainModeDirectOwned, terminateAfter > 0 is rejected, shim-selected
// launches remain admitted, direct-path launches are refused with a typed
// retryable admission error, no session is ever terminated, and the call
// returns once direct-owned sessions and direct-path spawn reservations are
// empty.
func (d *Daemon) DrainWithMode(ctx context.Context, mode afclient.DrainMode, terminateAfter time.Duration) error {
	normalized, err := NormalizeDrainMode(mode)
	if err != nil {
		return err
	}
	if normalized == afclient.DrainModeDirectOwned {
		if terminateAfter > 0 {
			return errors.New("direct_owned drain mode never terminates sessions and rejects timeoutSeconds > 0")
		}
		return d.drainDirectOwned(ctx)
	}
	return d.DrainTerminateAfter(ctx, terminateAfter)
}

func (d *Daemon) drainDirectOwned(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	gen, spawner, err := d.beginManualDrainWithMode(ctx, afclient.DrainModeDirectOwned)
	if err != nil {
		return err
	}
	defer d.endManualDrain(gen)
	if spawner == nil {
		return nil
	}

	waitCtx, cancelWait := context.WithCancelCause(gen.ctx)
	defer cancelWait(errDrainFinished)
	stopCallerWatch := context.AfterFunc(ctx, func() { cancelWait(context.Cause(ctx)) })
	defer stopCallerWatch()

	// direct_owned drain never sets a terminate timer and never calls stopAllSessions.
	return spawner.awaitDirectOwnedDrained(waitCtx)
}

// Drain manually closes admission while retaining a resumable daemon and waits
// for in-flight sessions to finish on their own. It never terminates a session:
// ctx bounds only how long the caller waits, and ending it leaves the daemon
// draining with every session still running. Unlike Stop it does not cancel
// poll/landing infrastructure or make the lifecycle terminal.
func (d *Daemon) Drain(ctx context.Context) error {
	return d.DrainTerminateAfter(ctx, 0)
}

// DrainTerminateAfter is Drain with an optional, explicitly requested
// terminate-after deadline. Only when terminateAfter > 0 and it elapses while
// this drain is still the active one are the remaining directly-owned sessions
// asked to stop (SIGTERM, then SIGKILL after the cooperative window). A zero or
// negative value never terminates anything.
//
// The drain holds the lifecycle lease only while it closes admission, not while
// it waits. Lifecycle transitions while it waits:
//
//	running|paused|draining --Drain-->  draining  (a newer drain supersedes an older wait)
//	draining --Pause-->  paused   (cancels the wait and any pending termination)
//	draining --Resume--> running  (cancels the wait and any pending termination)
//	draining --Stop-->   stopped  (Stop owns termination; the drain wait ends, its deadline never fires)
//	draining --restart prepare/update--> draining (that operation owns draining; the drain wait ends)
//
// ctx ending (for example a disconnected client) ends only this caller's wait;
// it never terminates a session.
func (d *Daemon) DrainTerminateAfter(ctx context.Context, terminateAfter time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	gen, spawner, err := d.beginManualDrain(ctx)
	if err != nil {
		return err
	}
	defer d.endManualDrain(gen)
	if spawner == nil {
		return nil
	}

	waitCtx, cancelWait := context.WithCancelCause(gen.ctx)
	defer cancelWait(errDrainFinished)
	stopCallerWatch := context.AfterFunc(ctx, func() { cancelWait(context.Cause(ctx)) })
	defer stopCallerWatch()
	if terminateAfter > 0 {
		timer := time.AfterFunc(terminateAfter, func() { cancelWait(errDrainTerminateDeadline) })
		defer timer.Stop()
	}

	err = spawner.awaitDrained(waitCtx)
	var incomplete *DrainIncompleteError
	if !errors.As(err, &incomplete) || !errors.Is(incomplete.Cause, errDrainTerminateDeadline) {
		return err
	}
	if !d.commitDrainTermination(gen) {
		// Pause, Resume, a newer drain, or another lifecycle operation won the
		// race with the deadline: the termination is withdrawn.
		if cause := context.Cause(gen.ctx); cause != nil {
			incomplete.Cause = cause
		} else {
			incomplete.Cause = errors.New("drain terminate deadline elapsed during another lifecycle operation; no session was terminated")
		}
		return incomplete
	}
	spawner.stopAllSessions(sessionTerminationGrace)
	return incomplete
}

// beginManualDrain validates the transition, publishes StateDraining, installs
// a fresh drain generation (superseding any earlier wait), and closes admission,
// all under the lifecycle lease. The lease is released before the caller waits.
func (d *Daemon) beginManualDrain(ctx context.Context) (*manualDrainGeneration, *WorkerSpawner, error) {
	return d.beginManualDrainWithMode(ctx, afclient.DrainModeAll)
}

func (d *Daemon) beginManualDrainWithMode(ctx context.Context, mode afclient.DrainMode) (*manualDrainGeneration, *WorkerSpawner, error) {
	lease, err := d.claimLifecycle(ctx, lifecycleDrain)
	if err != nil {
		return nil, nil, err
	}
	defer d.releaseLifecycle(lease)

	d.lifecycleMu.Lock()
	if d.stopGen != nil {
		state := d.State()
		d.lifecycleMu.Unlock()
		return nil, nil, fmt.Errorf("cannot drain — terminal stop has begun (state %q)", state)
	}
	if d.State() != StateRunning && d.State() != StatePaused && d.State() != StateDraining {
		state := d.State()
		d.lifecycleMu.Unlock()
		return nil, nil, fmt.Errorf("cannot drain — current state %q", state)
	}
	d.cancelManualDrainLocked(errDrainSuperseded)
	d.cancelSchedulerDrainLocked(false)
	genCtx, cancel := context.WithCancelCause(context.Background())
	gen := &manualDrainGeneration{ctx: genCtx, cancel: cancel}
	d.manualDrain = gen
	spawner := d.Spawner()
	d.setDrainMode(mode)
	d.setState(StateDraining)
	d.lifecycleMu.Unlock()
	if spawner != nil {
		if mode == afclient.DrainModeDirectOwned {
			spawner.DrainDirectOwned()
		} else {
			spawner.Pause()
		}
	}
	return gen, spawner, nil
}

// endManualDrain retires gen once its waiter returns.
func (d *Daemon) endManualDrain(gen *manualDrainGeneration) {
	d.lifecycleMu.Lock()
	if d.manualDrain == gen {
		d.manualDrain = nil
	}
	d.lifecycleMu.Unlock()
	gen.cancel(errDrainFinished)
}

// cancelManualDrainLocked ends the active drain wait, withdrawing any pending
// termination. Callers hold lifecycleMu.
func (d *Daemon) cancelManualDrainLocked(cause error) {
	if d.manualDrain == nil {
		return
	}
	d.manualDrain.cancel(cause)
	d.manualDrain = nil
}

// cancelSchedulerDrainLocked stops any active scheduler-owned direct_owned
// drain watcher. When byOperator is true, it also notifies the scheduler that
// an operator action cancelled the wait and clears the deferral for that
// release. Callers hold lifecycleMu.
func (d *Daemon) cancelSchedulerDrainLocked(byOperator bool) {
	hadDrain := d.schedulerDrainActive
	d.schedulerDrainActive = false
	if d.schedulerDrainCancel != nil {
		d.schedulerDrainCancel()
		d.schedulerDrainCancel = nil
	}
	if byOperator && d.autoUpdateScheduler != nil {
		d.autoUpdateScheduler.onOperatorCancel(hadDrain)
	}
}

// enterSchedulerDirectOwnedDrain transitions a running daemon into
// scheduler-owned direct_owned drain mode and returns a context cancelled when
// the scheduler drain ends (by completion, withdrawal, or operator action).
// If the daemon is already in the scheduler's direct_owned drain, it returns
// (nil, true). If the daemon is paused or in an operator drain, it leaves
// operator state untouched and returns (nil, false).
func (d *Daemon) enterSchedulerDirectOwnedDrain(parentCtx context.Context) (context.Context, bool) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	lease, err := d.claimLifecycle(parentCtx, lifecycleDrain)
	if err != nil {
		return nil, false
	}
	defer d.releaseLifecycle(lease)

	d.lifecycleMu.Lock()
	if d.stopGen != nil || d.sessionShimReadinessWithdrawn.Load() || d.updateSwapApplied.Load() {
		d.lifecycleMu.Unlock()
		return nil, false
	}
	if d.State() == StateDraining && d.schedulerDrainActive && d.DrainMode() == afclient.DrainModeDirectOwned {
		d.lifecycleMu.Unlock()
		return nil, true
	}
	if d.State() != StateRunning {
		d.lifecycleMu.Unlock()
		return nil, false
	}
	spawner := d.Spawner()
	if spawner != nil && !spawner.IsAccepting() {
		d.lifecycleMu.Unlock()
		return nil, false
	}
	drainCtx, cancel := context.WithCancel(parentCtx)
	d.schedulerDrainActive = true
	d.schedulerDrainCancel = cancel
	d.setDrainMode(afclient.DrainModeDirectOwned)
	d.setState(StateDraining)
	d.lifecycleMu.Unlock()
	if spawner != nil {
		spawner.DrainDirectOwned()
	}
	return drainCtx, true
}

// leaveSchedulerDirectOwnedDrain reopens full admission when the scheduler's
// own direct_owned drain is still active (for example when a deferred release
// is withdrawn). It never overrides an operator-initiated pause or drain.
func (d *Daemon) leaveSchedulerDirectOwnedDrain() {
	lease, ok := d.tryClaimLifecycle(lifecycleResume)
	if !ok {
		return
	}
	defer d.releaseLifecycle(lease)

	if !d.shims.publicationMu.TryLock() {
		return
	}
	defer d.shims.publicationMu.Unlock()

	d.lifecycleMu.Lock()
	if !d.ownsLifecycleLocked(lease) || !d.schedulerDrainActive ||
		d.stopGen != nil || d.State() != StateDraining ||
		d.DrainMode() != afclient.DrainModeDirectOwned ||
		d.sessionShimReadinessWithdrawn.Load() || d.updateSwapApplied.Load() {
		d.lifecycleMu.Unlock()
		return
	}
	d.cancelSchedulerDrainLocked(false)
	spawner := d.Spawner()
	d.lifecycleMu.Unlock()
	if spawner != nil {
		spawner.Resume()
	}
	d.lifecycleMu.Lock()
	if d.ownsLifecycleLocked(lease) && d.stopGen == nil && d.State() == StateDraining {
		d.setState(StateRunning)
	}
	d.lifecycleMu.Unlock()
}

// commitDrainTermination is the single linearization point between an elapsed
// terminate-after deadline and Pause/Resume/Drain/Stop. Termination commits
// only while gen is still the active, uncancelled drain, the daemon is still
// draining, and no other lifecycle operation is in progress.
func (d *Daemon) commitDrainTermination(gen *manualDrainGeneration) bool {
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	if d.manualDrain != gen || gen.ctx.Err() != nil || d.stopGen != nil ||
		d.lifecycleOwner != nil || d.State() != StateDraining {
		return false
	}
	d.manualDrain = nil
	return true
}

// handlePollWorkItem is the body of the primary poll loop's OnWork callback,
// extracted as a method so the landing-run routing and worker-capability
// threading are directly unit-testable without standing up a full PollService.
//
// orchestratorURL is the registration-time orchestrator URL captured by the
// poll loop; it is used for the best-effort NACK on a stale claim.
//
// Behaviour is byte-identical to the inlined closure for the existing
// (session-spawn) path. Two additive, nil-safe hooks layer on top:
//
//   - When item.WorkType == LandingWorkType AND OnLandingWork is wired, the
//     item is routed to that handler out-of-band and never becomes a session.
//     With no hook wired the branch is skipped entirely, so the item flows to
//     the unchanged session path exactly as before (no producer emits
//     LandingWorkType today).
//   - When WorkerCapabilitiesFunc is wired, its flags are advertised on the
//     built SessionDetail via WithWorkerCapabilities. With no func wired the
//     SessionDetail is built with no capability option, preserving the current
//     wire shape exactly.
func (d *Daemon) handlePollWorkItem(item PollWorkItem, orchestratorURL string) error {
	// Landing-run routing — INERT unless OnLandingWork is wired. A landing-run
	// trigger is not a session: route it out-of-band so it never spawns an
	// agent or counts toward the concurrency quota.
	if item.WorkType == LandingWorkType {
		if onLanding := d.onLandingWork(); onLanding != nil {
			if lerr := d.runLandingWork(onLanding, item); lerr != nil {
				slog.Warn("daemon poll: landing-run handler failed",
					"repository", item.Repository, "err", lerr)
			}
			return nil
		}
		// No handler wired: fall through to the unchanged session path.
	}

	// The detail, its receipts and the launch all name one identity. A claim made
	// under an identity replaced since is refused below and goes back to the queue.
	d.identityUse.RLock()
	defer d.identityUse.RUnlock()

	// Use d.spawner.AllProjects() so that satellite-org projects registered
	// via AddProjects after daemon start are visible to the slug→URL
	// resolution performed by PollItemToSessionSpec / PollItemToSessionDetail.
	// cfg.Projects is the startup snapshot and would miss any extraProjects
	// appended later.
	projects := d.Spawner().AllProjects()
	spec := PollItemToSessionSpec(item, projects)

	// Subscription-window exhaustion race fallback: the poll claim gate is
	// the primary decline (it stops the request before any claim is taken).
	// A snapshot that turned exhausted after the request left still refuses
	// here, before reserve or spawn, through the existing rejection/NACK
	// branch, the sole release call.
	if hostErr := d.targetHostAdmission(item); hostErr != nil {
		return d.nackRejectedClaim(item, hostErr, orchestratorURL)
	}
	if quotaErr := d.quotaClaimAdmission(spec); quotaErr != nil {
		return d.nackRejectedClaim(item, quotaErr, orchestratorURL)
	}
	// Observation viability under the registration's pushed policy; a
	// registration with no pushed policy passes through.
	if obsErr := d.ObservationClaimAdmission(primaryObservationRegistration, spec, time.Now()); obsErr != nil {
		return d.nackRejectedClaim(item, obsErr, orchestratorURL)
	}

	// Advertise worker capabilities only when a provider is wired, so the nil
	// case builds a byte-identical SessionDetail (no capability option).
	opts := []SessionDetailOption{}
	if capsFn := d.workerCapabilitiesFunc(); capsFn != nil {
		opts = append(opts, WithWorkerCapabilities(capsFn()))
	}
	// Per-item, per-org merge-queue landing flag from the coordinator wins over
	// the org-agnostic worker capability above. nil (older coordinator) is a
	// no-op, so the legacy WorkerCapabilitiesFunc value stands. Appended AFTER
	// WithWorkerCapabilities so the per-org flag is authoritative when present.
	opts = append(opts, WithMergeQueueLanding(item.MergeQueueLanding))
	// Per-seat budget: stamp the daemon's resolved share so the worker
	// applies the cooperative caps and reports the seat posture on the
	// session result. A disabled budget stamps nothing.
	if budget := d.daemonSeatBudget(); !budget.Disabled() {
		rep := seatBudgetReport(budget)
		opts = append(opts, WithSeatBudget(&SessionSeatBudget{
			Mode:     rep.Mode,
			CPUs:     rep.CPUs,
			MemoryMB: rep.MemoryMB,
			Detail:   rep.Detail,
		}))
	}
	detail := PollItemToSessionDetail(
		item,
		projects,
		orchestratorURL,
		d.runtimeJWT(),
		d.WorkerID(),
		opts...,
	)
	if _, err := d.AcceptWorkWithDetail(spec, detail); err != nil {
		// A session refused for its execution-security stamp (malformed, or
		// a level no channel here can render) is refused permanently: any
		// host would refuse the same stamp for the same exact harness, so a
		// requeue would only bounce it across the fleet. Report it as a
		// terminal failure with the typed refusal instead of a NACK. Only
		// when that report cannot be delivered does the legacy NACK below
		// run, so the claim is never left stranded.
		if refusal := agent.ExecutionSecurityRefusalFromError(err); refusal != nil {
			postErr := d.reportExecutionSecurityRefusal(orchestratorURL, item.SessionID, err, refusal)
			if postErr == nil {
				slog.Warn("daemon poll: refused session for its execution-security stamp; reported terminal",
					"sessionId", item.SessionID, "code", refusal.Code, "dimensions", refusal.Dimensions)
				return fmt.Errorf("accept work %s: %w", item.SessionID, err)
			}
			slog.Warn("daemon poll: terminal execution-security refusal not delivered; falling back to nack",
				"sessionId", item.SessionID, "code", refusal.Code, "postErr", postErr.Error())
		}
		// A refused native resume is permanent for this claim: the
		// retained conversation lives on this host only, so a requeue
		// would only bounce it. Report it terminal with its reason codes;
		// only an undelivered report falls back to the NACK below.
		var resumeRefusal *ResumeRefusal
		if errors.As(err, &resumeRefusal) {
			postErr := d.reportResumeRefusal(orchestratorURL, item.SessionID, resumeRefusal)
			if postErr == nil {
				slog.Warn("daemon poll: refused session for its native resume directive; reported terminal",
					"sessionId", item.SessionID, "predecessorSessionId", resumeRefusal.PredecessorSessionID)
				return fmt.Errorf("accept work %s: %w", item.SessionID, err)
			}
			slog.Warn("daemon poll: terminal resume refusal not delivered; falling back to nack",
				"sessionId", item.SessionID, "postErr", postErr.Error())
		}
		// Local accept-work failure means the orchestrator's claim of this
		// session is stale on first contact — the session is in `claimed`
		// state with this worker, but no `donmai agent run` subprocess will
		// ever execute for it. NACK so the orchestrator releases the claim and
		// re-queues immediately, instead of waiting for the stale-claim sweep
		// (15min default) to reclaim. NACK is best-effort: failure to deliver
		// it only adds latency; the original AcceptWork error is what the
		// caller logs.
		return d.nackRejectedClaim(item, err, orchestratorURL)
	}
	return nil
}

// nackRejectedClaim releases a locally refused claim through the existing best-effort NACK.
func (d *Daemon) nackRejectedClaim(item PollWorkItem, acceptErr error, orchestratorURL string) error {
	nackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	nackErr := NackRejectedWork(
		nackCtx,
		nil, // default 10s-timeout client
		orchestratorURL,
		d.WorkerID(),
		d.runtimeJWT(),
		&item,
		acceptErr,
	)
	if nackErr != nil {
		slog.Warn(
			"daemon poll: nack failed; orchestrator will reclaim via stale-claim sweep",
			"sessionId", item.SessionID,
			"acceptErr", acceptErr.Error(),
			"nackErr", nackErr.Error(),
		)
	} else {
		slog.Info(
			"daemon poll: nacked rejected session",
			"sessionId", item.SessionID,
			"reason", acceptErr.Error(),
		)
	}
	return fmt.Errorf("accept work %s: %w", item.SessionID, acceptErr)
}

// executionSecurityRefusalReportTimeout bounds the terminal refusal report so
// a slow platform cannot stall the poll loop; an undelivered report falls
// back to the legacy NACK.
const executionSecurityRefusalReportTimeout = 10 * time.Second

// reportExecutionSecurityRefusal posts the terminal status of a session this
// daemon refused before spawn for its execution-security stamp: failed, with
// failureMode "execution-security" and the typed refusal. It uses the same
// status endpoint and worker credentials a runner's terminal report uses.
func (d *Daemon) reportExecutionSecurityRefusal(orchestratorURL, sessionID string, cause error, refusal *agent.ExecutionSecurityRefusal) error {
	workerID, runtimeJWT := d.WorkerID(), d.runtimeJWT()
	if strings.TrimSpace(orchestratorURL) == "" || workerID == "" {
		return errors.New("execution-security refusal report requires the orchestrator URL and worker identity")
	}
	poster, err := result.NewPoster(result.Options{
		PlatformURL: orchestratorURL, WorkerID: workerID, AuthToken: runtimeJWT, MaxAttempts: 3,
	})
	if err != nil {
		return fmt.Errorf("execution-security refusal poster: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), executionSecurityRefusalReportTimeout)
	defer cancel()
	outcome := poster.PostWithOptionsOutcome(ctx, sessionID, agent.Result{
		Status: "failed", FailureMode: runner.FailureExecutionSecurity, Error: cause.Error(),
		ExecutionSecurityRefusal: refusal,
	}, result.PostOptions{})
	return outcome.StatusErr
}

// FailureNativeResumeRefused is the failure mode of a session refused at
// claim for a native resume whose preconditions failed.
const FailureNativeResumeRefused = "native-resume-refused"

// reportResumeRefusal posts the terminal status of a session refused at
// claim for its native resume directive: failed, with the reason codes in
// the error text. Same endpoint and credentials as a runner's report.
func (d *Daemon) reportResumeRefusal(orchestratorURL, sessionID string, refusal *ResumeRefusal) error {
	workerID, runtimeJWT := d.WorkerID(), d.runtimeJWT()
	if strings.TrimSpace(orchestratorURL) == "" || workerID == "" {
		return errors.New("resume refusal report requires the orchestrator URL and worker identity")
	}
	poster, err := result.NewPoster(result.Options{
		PlatformURL: orchestratorURL, WorkerID: workerID, AuthToken: runtimeJWT, MaxAttempts: 3,
	})
	if err != nil {
		return fmt.Errorf("resume refusal poster: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), executionSecurityRefusalReportTimeout)
	defer cancel()
	outcome := poster.PostWithOptionsOutcome(ctx, sessionID, agent.Result{
		Status: "failed", FailureMode: FailureNativeResumeRefused, Error: "Follow-up not delivered: " + refusal.Error(),
	}, result.PostOptions{})
	return outcome.StatusErr
}

// runLandingWork owns one landing callback from admission through completion.
// Stop fences additions under landingMu before canceling and waiting, so no
// callback can begin after the stop barrier and Done cannot outrun its return.
func (d *Daemon) runLandingWork(fn func(context.Context, PollWorkItem) error, item PollWorkItem) error {
	d.landingMu.Lock()
	if d.landingStopping {
		d.landingMu.Unlock()
		return errors.New("daemon is stopping; landing work rejected")
	}
	if d.landingActive == 0 {
		// The prior generation is closed. A fresh callback generation gets one
		// shared open completion channel, reclaimed when its final callback exits.
		d.landingDone = make(chan struct{})
	}
	ctx := d.landingCtx
	d.landingActive++
	d.landingMu.Unlock()
	defer func() {
		d.landingMu.Lock()
		d.landingActive--
		if d.landingActive == 0 {
			close(d.landingDone)
		}
		d.landingMu.Unlock()
	}()
	return fn(ctx, item)
}

// Done returns a channel that is closed when the daemon has fully stopped.
func (d *Daemon) Done() <-chan struct{} {
	return d.doneCh
}

// Pause stops accepting new work without draining. It reports whether it
// performed a transition, allowing control endpoints to avoid claiming a stale
// pause request succeeded.
//
// Pause is allowed from running, and from draining while an operator drain is
// waiting: that drain stops waiting and any pending terminate-after deadline
// is withdrawn, so no session is terminated.
func (d *Daemon) Pause() bool {
	lease, ok := d.tryClaimLifecycle(lifecyclePause)
	if !ok {
		return false
	}
	defer d.releaseLifecycle(lease)

	d.lifecycleMu.Lock()
	if d.stopGen != nil || !d.pausableLocked() {
		d.lifecycleMu.Unlock()
		return false
	}
	// Withdraw a pending termination first: if the transition below fails the
	// daemon stays draining with every session still running.
	fromDrain := d.State() == StateDraining
	d.cancelManualDrainLocked(errDrainCanceledByPause)
	d.cancelSchedulerDrainLocked(true)
	spawner := d.Spawner()
	d.lifecycleMu.Unlock()
	if spawner != nil {
		spawner.Pause()
	}
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	want := StateRunning
	if fromDrain {
		want = StateDraining
	}
	if !d.ownsLifecycleLocked(lease) || d.stopGen != nil || d.State() != want {
		return false
	}
	d.setState(StatePaused)
	return true
}

// pausableLocked reports whether Pause may transition from the current state:
// running, or draining while an operator drain is waiting or the auto-update
// scheduler holds direct_owned drain. Draining entered by restart preparation,
// an update, or Stop is not pausable. Callers hold lifecycleMu.
func (d *Daemon) pausableLocked() bool {
	switch d.State() {
	case StateRunning:
		return true
	case StateDraining:
		return d.manualDrain != nil || d.schedulerDrainActive
	default:
		return false
	}
}

// Resume re-enables accepting work after a manual pause or drain, including
// while an operator drain is still waiting (which cancels that wait and any
// pending terminate-after deadline). It
// is retained for source compatibility; callers that need the durable
// restart-preparation abandonment error use ResumeContext.
func (d *Daemon) Resume() bool {
	return d.ResumeContext(context.Background()) == nil
}

// ResumeContext re-enables admission only after durably abandoning this
// controller's local planned-stop authorization. External fence holds are not
// consumed or deleted; a later restart takes a new snapshot and identity.
func (d *Daemon) ResumeContext(ctx context.Context) error {
	lease, ok := d.tryClaimLifecycle(lifecycleResume)
	if !ok {
		return errors.New("cannot resume while another lifecycle operation is active")
	}
	defer d.releaseLifecycle(lease)

	d.lifecycleMu.Lock()
	if d.sessionShimReadinessWithdrawn.Load() {
		d.lifecycleMu.Unlock()
		return errors.New("cannot resume while session-shim proof-v2 readiness is withdrawn")
	}
	if d.stopGen != nil || (d.State() != StatePaused && d.State() != StateDraining) {
		state := d.State()
		d.lifecycleMu.Unlock()
		return fmt.Errorf("cannot resume while daemon is %s", state)
	}
	if d.updateSwapApplied.Load() {
		d.lifecycleMu.Unlock()
		return errors.New("cannot resume after an applied update swap — restart required")
	}
	// Withdraw a pending drain termination before anything that can fail: a
	// failed Resume leaves the daemon draining with every session running.
	d.cancelManualDrainLocked(errDrainCanceledByResume)
	d.cancelSchedulerDrainLocked(true)
	spawner := d.Spawner()
	d.lifecycleMu.Unlock()
	if err := d.abandonRestartPreparation(ctx); err != nil {
		return fmt.Errorf("abandon restart preparation: %w", err)
	}
	if spawner != nil {
		spawner.Resume()
	}
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	if !d.ownsLifecycleLocked(lease) || d.stopGen != nil || (d.State() != StatePaused && d.State() != StateDraining) {
		return errors.New("cannot resume because lifecycle ownership changed")
	}
	d.setState(StateRunning)
	d.activateStartupPollingLocked()
	return nil
}

// AcceptWork dispatches a session spec to the spawner.
func (d *Daemon) AcceptWork(spec SessionSpec) (*SessionHandle, error) {
	return d.AcceptWorkWithDetail(spec, nil)
}

// AcceptWorkWithDetail dispatches a session spec to the spawner and
// records the per-session detail used by the spawned `donmai agent run`
// process. Pass nil detail when the caller does not have one (legacy
// tests); the spawner falls through to env-only inputs.
//
// Detail is stored before spawning so the child can fetch it immediately.
// The store rejects an already-owned session id before calling the spawner, and
// failed admission rolls back only the exact generation installed by this
// attempt. The detail is otherwise removed when the spawner emits the
// corresponding SessionEventEnded event, so stale credentials never linger in
// memory.
func (d *Daemon) AcceptWorkWithDetail(spec SessionSpec, detail *SessionDetail) (*SessionHandle, error) {
	return d.acceptWorkWithDetail(spec, detail, nil)
}

func (d *Daemon) acceptWorkWithDetail(spec SessionSpec, detail *SessionDetail, permit *localLaunchPermit) (*SessionHandle, error) {
	// A caller without a permit must not take the id, not even for a moment.
	if local := d.localRuntime.Load(); local != nil {
		if err := local.allowAccept(spec, detail, permit); err != nil {
			return nil, err
		}
	}
	// A session has one admission at a time, with or without a detail, and it
	// lasts until the launch receipt is written. A duplicate stops here, before
	// it can touch the settings of the launch that is still starting.
	if _, pending := d.admitting.LoadOrStore(spec.SessionID, struct{}{}); pending {
		return nil, fmt.Errorf("session %q is already being started", spec.SessionID)
	}
	defer d.admitting.Delete(spec.SessionID)
	handle, err := d.acceptWorkAdmitted(spec, detail)
	if err == nil {
		d.recordLaunchReceipt(spec, detail, handle)
	}
	return handle, err
}

// acceptWorkAdmitted reserves the successor before staging its resume.
func (d *Daemon) acceptWorkAdmitted(spec SessionSpec, detail *SessionDetail) (_ *SessionHandle, admitErr error) {
	var localPreflight localExecutionPreflightAuthority
	var preflightReplay ExecutionPreflightReplayStore
	var localPreflightRequest *executioncell.PreflightRegistrationRequest
	var localPreflightResponse *executioncell.PreflightRegistrationResponse
	var configGeneration uint64
	configReserved := false
	configLeaseTransferred := false
	// receiptCommitted reports whether this accept published (or replayed) a
	// durable preflight receipt for the session. Only receipt-bearing accepts
	// arm the spawn marker below; legacy detail-free work leaves no receipt
	// to protect.
	receiptCommitted := false
	var detailLease sessionDetailLease
	detailReserved := false
	detailTransferred := false
	defer func() {
		if detailReserved && !detailTransferred && d.sessionDetails != nil {
			d.sessionDetails.DeleteIfOwner(detailLease)
		}
		if configReserved && !configLeaseTransferred && d.preflightConfigs != nil {
			d.preflightConfigs.cleanupIfOwner(spec.SessionID, configGeneration)
		}
	}()
	if d.sessionShimReadinessWithdrawn.Load() {
		// The host-wide readiness latch stays fail-closed: a proof-v2
		// withdrawal (or a stale latch) stops every scope at once. A pending
		// first heartbeat raises the same latch for its own scope only, and
		// that fence is per organization — see claimSuspendedForOrg — so the
		// per-org admission check below decides for its scope. The detail's
		// organization wins over the spec's when both name one; the merge
		// below enforces the same precedence, so the check answers for the
		// scope this admission would actually join.
		orgID := spec.OrganizationID
		if detail != nil && detail.OrganizationID != "" {
			orgID = detail.OrganizationID
		}
		if suspended, reason := d.claimSuspendedForOrg(orgID); suspended {
			return nil, fmt.Errorf("new-work claim suspended: %s", reason)
		}
	} else if err := d.sessionShimReadinessGate(sessionShimReadinessCadence); err != nil {
		d.withdrawSessionShimProofV2Readiness()
		return nil, fmt.Errorf("session-shim proof-v2 readiness: %w", err)
	}
	// A retained founding refusal fences its scope on the direct admission
	// path too — not only behind the readiness latch above. A refusal that
	// arrives at startup (or rolls back a deferred install) clears the latch
	// and strands no pending heartbeat, so the latch branch is skipped while
	// the scope it names must still not admit: the local daemon API and an
	// embedder OnWork that calls AcceptWork directly are the other claim
	// path, and the issue's "a refused scope does not claim" holds there.
	if d.sessionShimEnabled() {
		refusalScope := spec.OrganizationID
		if detail != nil && detail.OrganizationID != "" {
			refusalScope = detail.OrganizationID
		}
		if refusalScope == "" {
			refusalScope = d.sessionShimConfig().orgID()
		}
		if refused := d.SessionShimDurabilityRefusal(); refused != nil && refused.Scope == refusalScope {
			reason := "session-shim founding for organization " + refusalScope + " was refused"
			if refused.Reason != "" {
				reason += ": " + refused.Reason
			}
			return nil, fmt.Errorf("new-work claim suspended: %s", reason)
		}
	}
	if state := d.State(); state != StateRunning && !(state == StateDraining && d.isDirectOwnedDrain()) {
		return nil, fmt.Errorf("daemon is not running (state %q)", state)
	}
	spawner := d.Spawner()
	if spawner == nil {
		return nil, errors.New("spawner not initialised")
	}
	if detail != nil {
		if detail.SessionID == "" {
			if spec.SessionID == "" {
				return nil, errors.New("session id is required when detail is provided")
			}
			detail.SessionID = spec.SessionID
		}
		if detail.SessionID != spec.SessionID {
			return nil, fmt.Errorf(
				"session detail id %q does not match spec session id %q",
				detail.SessionID,
				spec.SessionID,
			)
		}
		if spec.OrganizationID != "" && detail.OrganizationID != "" && spec.OrganizationID != detail.OrganizationID {
			return nil, fmt.Errorf(
				"session detail organization %q does not match spec organization %q",
				detail.OrganizationID,
				spec.OrganizationID,
			)
		}
		if spec.OrganizationID == "" {
			spec.OrganizationID = detail.OrganizationID
		}
		// Every lane — receipt-bearing or not — reads the stamped
		// execution-security levels with the same closed decoder before a
		// child exists. A malformed section is refused here
		// (execution_security_unresolvable) instead of spawning a runner
		// that would refuse it anyway.
		if _, err := agent.ExecutionSecurityFromOperationalPayload(detail.OperationalPayload); err != nil {
			return nil, fmt.Errorf("execution security: %w", err)
		}
		// Stamp the daemon-resolved token path so the spawned worker's
		// seat confinement denies the live token file explicitly. The
		// spawner strips the path-override variable from the worker's
		// environment, so the worker cannot resolve the override itself;
		// without this stamp the seat would deny the default path while
		// the live token sits at the override. The daemon's own answer
		// always wins here: a work item must not be able to aim its own
		// seat's deny at an arbitrary host file.
		if path := strings.TrimSpace(d.opts.ControlTokenPath); path != "" {
			detail.ControlTokenPath = path
		}
		// Reserve the session before compiling or publishing its receipt and
		// hold the lease through spawn and marker completion. The
		// reservation is invisible: no detail is published yet, so the
		// accept builds its private detail copy without sharing it with
		// concurrent readers or the runtime-token refresher. Publish
		// installs the fully built copy just before spawn. A contender
		// that loses this reservation returns before touching the durable
		// receipt, so concurrent deliveries cannot leave the winner's worker
		// holding the loser's bytes.
		if d.sessionDetails != nil {
			var stored bool
			detailLease, stored = d.sessionDetails.Reserve(spec.SessionID, detail.WorkerID, detail.AuthToken)
			if !stored {
				return nil, fmt.Errorf("session %q already has an active detail", spec.SessionID)
			}
			detailReserved = true
		}
	}
	// Release an id whose quarantined session has ended. This can call the
	// control plane, so it comes before the checks below, which must agree. A
	// duplicate of a session that already runs, with or without a detail, then
	// stops before anything is written for it.
	d.reconcileQuarantinedTombstones()
	if err := spawner.refuseOwned(spec.SessionID); err != nil {
		return nil, err
	}
	// Snapshot before resume admission writes the successor outcome. Keep
	// the lease stable through both cleanup and restoration on a failed start.
	if !d.sessionRunningHere(spec.SessionID) {
		var restore func() error
		if store := d.conversationStore(); store != nil {
			var err error
			restore, err = store.SnapshotEndedOverrides(spec.SessionID)
			if err != nil {
				if spec.Resume != nil {
					return nil, fmt.Errorf("snapshot conversation settings: %w", err)
				}
				// A launch that continues nothing does not depend on them.
				slog.Warn("daemon accept: earlier conversation settings not saved", "session_id", spec.SessionID, "err", err)
			}
		}
		var rollback func(bool)
		if spec.Resume != nil {
			var err error
			rollback, err = d.admitResume(spec, detail)
			if err != nil {
				return nil, err
			}
		}
		defer func() {
			if admitErr == nil || (rollback == nil && restore == nil) {
				return
			}
			// A replacement owns the folder, but the refused admission
			// still owns its claim on the predecessor.
			var ownsFolder bool
			if detailReserved {
				d.sessionDetails.mu.RLock()
				defer d.sessionDetails.mu.RUnlock()
				pending := d.sessionDetails.reserved[spec.SessionID]
				ownsFolder = d.sessionDetails.generations[spec.SessionID] == detailLease.generation || (pending != nil && pending.generation == detailLease.generation)
			} else {
				ownsFolder = !d.sessionStartingOrRunning(spec.SessionID)
			}
			if rollback != nil {
				rollback(ownsFolder)
			}
			if !ownsFolder {
				return
			}
			if restore != nil {
				if err := restore(); err != nil {
					admitErr = errors.Join(admitErr, fmt.Errorf("restore conversation settings: %w", err))
				}
			}
		}()
	}
	if detail != nil {
		if len(detail.AdmissionReceipt) > 0 {
			// The narrow-only claim gate runs first: for a claim-bound
			// admission it either validates an already-supplied ClaimReceipt
			// or computes one from this host's local reality, populating
			// detail.ClaimReceipt/EffectiveCell before the binding
			// cross-check below reads them. For every other admission it is
			// a no-op.
			if err := d.evaluateNarrowOnlyClaim(detail); err != nil {
				return nil, err
			}
			if err := d.validateExecutionRuntimeBinding(detail); err != nil {
				return nil, err
			}
			if d.opts.ExecutionPreflightStore == nil {
				return nil, errors.New("receipt-bearing work requires a durable execution preflight receipt store")
			}
			binding, _ := executioncell.DecodeRuntimeBinding(detail.ExecutionRuntimeBinding)
			var operationalDigest string
			if binding.ContractVersion == executioncell.RuntimeBindingV2ContractVersion {
				if d.opts.ExecutionPreflightRegistrar == nil {
					return nil, errors.New("runtime binding v2 requires a configured execution preflight registrar")
				}
				var digestErr error
				operationalDigest, digestErr = executioncell.DigestOperationalPayload(detail.OperationalPayload)
				if digestErr != nil {
					return nil, fmt.Errorf("digest execution preflight operational payload: %w", digestErr)
				}
				if authority, ok := d.opts.ExecutionPreflightRegistrar.(localExecutionPreflightAuthority); ok {
					admitted, admissionErr := executioncell.DecodeAdmissionReceipt(detail.AdmissionReceipt)
					if admissionErr != nil {
						return nil, fmt.Errorf("validate local execution preflight admission: %w", admissionErr)
					}
					admittedValue := admitted.Value()
					if admittedValue.Decision != executioncell.AdmissionAdmitted || admittedValue.Cell == nil || admittedValue.RequestID != binding.RequestID || admittedValue.OperationalPayloadDigest != operationalDigest {
						return nil, errors.New("local execution preflight authority requires the exact admitted operational request")
					}
					effective, effectiveErr := executioncell.DecodeResolvedExecutionCell(detail.EffectiveCell)
					if effectiveErr != nil {
						return nil, fmt.Errorf("validate local execution preflight effective cell: %w", effectiveErr)
					}
					if len(detail.ClaimReceipt) == 0 {
						if !reflect.DeepEqual(*admittedValue.Cell, effective) {
							return nil, errors.New("local execution preflight effective cell changed the exact admission")
						}
					} else {
						claim, claimErr := executioncell.DecodeClaimReceipt(detail.ClaimReceipt)
						if claimErr != nil {
							return nil, fmt.Errorf("validate local execution preflight claim: %w", claimErr)
						}
						if claimErr = executioncell.AssertNarrowClaim(admitted, claim); claimErr != nil {
							return nil, fmt.Errorf("validate local execution preflight claim authority: %w", claimErr)
						}
						claimValue := claim.Value()
						if claimValue.Decision != executioncell.ClaimClaimed || claimValue.EffectiveCell == nil || !reflect.DeepEqual(*claimValue.EffectiveCell, effective) {
							return nil, errors.New("local execution preflight effective cell does not match the active claim")
						}
					}
					admission := localExecutionPreflightAdmission{
						ContractVersion: localExecutionPreflightAuthorityVersion, RuntimeBinding: binding,
						OperationalPayloadDigest: operationalDigest, AdmissionReceiptSHA256: digestPreflightBytes(detail.AdmissionReceipt),
						EffectiveCellSHA256: digestPreflightBytes(detail.EffectiveCell), AuthorizationRevision: 1,
					}
					if len(detail.ClaimReceipt) > 0 {
						admission.ClaimReceiptSHA256 = digestPreflightBytes(detail.ClaimReceipt)
					}
					registrationContext := d.landingCtx
					if registrationContext == nil {
						registrationContext = context.Background()
					}
					if err := authority.admitExecutionPreflight(registrationContext, admission); err != nil {
						return nil, fmt.Errorf("establish local execution preflight authority: %w", err)
					}
					localPreflight = authority
				}
			}

			modelProfileJSON, err := marshalOptional(detail.ModelProfile)
			if err != nil {
				return nil, fmt.Errorf("marshal model profile: %w", err)
			}
			resolvedProfileJSON, err := marshalOptional(detail.ResolvedProfile)
			if err != nil {
				return nil, fmt.Errorf("marshal resolved profile: %w", err)
			}
			stageBudgetJSON, err := marshalOptional(detail.StageBudget)
			if err != nil {
				return nil, fmt.Errorf("marshal stage budget: %w", err)
			}
			preflightInput := struct {
				SessionID               string          `json:"sessionId"`
				WorkerID                string          `json:"workerId"`
				PlatformURL             string          `json:"platformUrl"`
				MCPAuthToken            string          `json:"mcpAuthToken"`
				AdmissionReceipt        json.RawMessage `json:"admissionReceipt"`
				ClaimReceipt            json.RawMessage `json:"claimReceipt,omitempty"`
				EffectiveCell           json.RawMessage `json:"effectiveCell"`
				ExecutionRuntimeBinding json.RawMessage `json:"executionRuntimeBinding"`
				OperationalPayload      json.RawMessage `json:"operationalPayload"`
				ModelProfile            json.RawMessage `json:"modelProfile,omitempty"`
				ResolvedProfile         json.RawMessage `json:"resolvedProfile,omitempty"`
				StageBudget             json.RawMessage `json:"stageBudget,omitempty"`
				// What the session continues decides its first message, so the
				// plan has to be compiled with it.
				NativeResume    *agent.NativeResume `json:"nativeResume,omitempty"`
				ResumeHasPrompt bool                `json:"resumeHasPrompt,omitempty"`
				ResumeBriefing  string              `json:"resumeBriefing,omitempty"`
			}{
				SessionID: detail.SessionID, WorkerID: detail.WorkerID,
				PlatformURL: detail.PlatformURL, MCPAuthToken: detail.McpAuthToken,
				AdmissionReceipt: detail.AdmissionReceipt, ClaimReceipt: detail.ClaimReceipt,
				EffectiveCell: detail.EffectiveCell, ExecutionRuntimeBinding: detail.ExecutionRuntimeBinding,
				OperationalPayload: detail.OperationalPayload,
				ModelProfile:       modelProfileJSON, ResolvedProfile: resolvedProfileJSON,
				StageBudget:  stageBudgetJSON,
				NativeResume: detail.NativeResume, ResumeBriefing: detail.ResumeBriefing,
				ResumeHasPrompt: detail.ResumeHasPrompt,
			}
			detailJSON, err := json.Marshal(preflightInput)
			if err != nil {
				return nil, fmt.Errorf("marshal execution preflight detail: %w", err)
			}

			var receipt json.RawMessage
			var persistedReceipt json.RawMessage
			var preflightErr error
			replayedReceipt := false
			if binding.ContractVersion == executioncell.RuntimeBindingV2ContractVersion {
				replayable, ok := d.opts.ExecutionPreflightStore.(ExecutionPreflightReplayStore)
				if !ok {
					return nil, errors.New("runtime binding v2 requires an exact-replay execution preflight store")
				}
				preflightReplay = replayable
				existing, loadErr := replayable.Load(spec.SessionID)
				if loadErr == nil {
					receipt = existing
					persistedReceipt = existing
					replayedReceipt = true
				} else if !errors.Is(loadErr, os.ErrNotExist) {
					return nil, fmt.Errorf("recover execution adaptation receipt: %w", loadErr)
				}
			}
			if !replayedReceipt {
				compiler, ok := d.opts.ProviderRegistry.(ExecutionPreflightProvider)
				if !ok {
					return nil, errors.New("receipt-bearing work requires daemon execution preflight")
				}
				receipt, preflightErr = compiler.PreflightExecution(detailJSON)
			}
			if len(receipt) == 0 {
				if preflightErr != nil {
					return nil, fmt.Errorf("execution adaptation preflight returned no receipt: %w", preflightErr)
				}
				return nil, errors.New("execution adaptation preflight returned no receipt")
			}
			hostReceipt, decodeErr := executioncell.DecodeHostAdaptationReceipt(receipt)
			if decodeErr != nil {
				return nil, fmt.Errorf("execution adaptation receipt: %w", decodeErr)
			}
			if hostReceipt.RequestID != binding.RequestID || hostReceipt.WorkerID != binding.WorkerID ||
				hostReceipt.PlacementID != binding.PlacementID || hostReceipt.ClaimID != binding.ClaimID {
				return nil, errors.New("execution adaptation receipt does not match daemon runtime binding")
			}
			switch {
			case replayedReceipt && hostReceipt.Decision == "denied":
				preflightErr = retainedPermanentDenial(detail, binding, receipt, operationalDigest)
			case replayedReceipt:
				validator, ok := d.opts.ProviderRegistry.(ExecutionPreflightReplayValidator)
				if !ok {
					return nil, errors.New("runtime binding v2 retained receipt requires canonical replay validation")
				}
				if validationErr := validator.ValidateRetainedExecution(detailJSON, receipt); validationErr != nil {
					return nil, fmt.Errorf("validate retained execution adaptation: %w", validationErr)
				}
			case preflightErr != nil:
				if candidate := freshPermanentDenialCandidate(detail, binding, receipt, operationalDigest, preflightErr); candidate != nil {
					preflightErr = candidate
				}
			}
			if (preflightErr == nil && hostReceipt.Decision != "ready") || (preflightErr != nil && hostReceipt.Decision != "denied") {
				return nil, errors.New("execution adaptation result and receipt decision disagree")
			}
			if preflightErr == nil {
				var requirements []executioncell.PreflightConfigRequirementV1
				if provider, ok := d.opts.ProviderRegistry.(ExecutionPreflightConfigRequirementProvider); ok {
					requirements, err = provider.ResolveExecutionPreflightConfigRequirements(detailJSON, receipt)
					if err != nil {
						return nil, fmt.Errorf("resolve execution preflight config requirements: %w", err)
					}
				}
				var protectedRequirements []executioncell.ProtectedRuntimeMCPConfigRequirementV1
				if provider, ok := d.opts.ProviderRegistry.(ExecutionPreflightProtectedRuntimeMCPRequirementProvider); ok {
					protectedRequirements, err = provider.ResolveExecutionPreflightProtectedRuntimeMCPRequirements(detailJSON, receipt)
					if err != nil {
						return nil, fmt.Errorf("resolve execution preflight protected runtime MCP requirements: %w", err)
					}
				}
				var protectedRequirementsV2 []executioncell.ProtectedRuntimeMCPConfigRequirementV2
				if provider, ok := d.opts.ProviderRegistry.(ExecutionPreflightProtectedRuntimeMCPRequirementV2Provider); ok {
					protectedRequirementsV2, err = provider.ResolveExecutionPreflightProtectedRuntimeMCPRequirementsV2(detailJSON, receipt)
					if err != nil {
						return nil, fmt.Errorf("resolve execution preflight protected runtime MCP v2 requirements: %w", err)
					}
				}
				if len(protectedRequirements) > 0 && len(protectedRequirementsV2) > 0 {
					return nil, errors.New("execution preflight protected runtime MCP requirement version is ambiguous")
				}
				if (len(requirements) > 0 || len(protectedRequirements) > 0 || len(protectedRequirementsV2) > 0) && binding.ContractVersion != executioncell.RuntimeBindingV2ContractVersion {
					return nil, errors.New("execution preflight materialization requires registered runtime binding v2")
				}
				var configMaterializations []executioncell.PreflightConfigMaterializationV1
				if len(requirements) > 0 {
					if d.preflightConfigs == nil {
						return nil, errors.New("execution preflight config ownership is unavailable")
					}
					var reserved bool
					configGeneration, reserved = d.preflightConfigs.reserve(spec.SessionID)
					if !reserved {
						return nil, errors.New("execution preflight config generation is already owned")
					}
					configReserved = true
					var lease preflightConfigLease
					var materializeErr error
					configMaterializations, lease, materializeErr = materializeExecutionPreflightConfig(&spec, detail, requirements, d.opts.ExecutionPreflightConfigDir)
					if materializeErr != nil {
						return nil, fmt.Errorf("materialize execution preflight config: %w", materializeErr)
					}
					if !d.preflightConfigs.complete(spec.SessionID, configGeneration, lease) {
						lease.cleanup()
						return nil, errors.New("complete execution preflight config ownership")
					}
					if replayedReceipt {
						if (hostReceipt.ContractVersion != executioncell.HostAdaptationV2ContractVersion && hostReceipt.ContractVersion != executioncell.HostAdaptationV3ContractVersion) || !reflect.DeepEqual(hostReceipt.ConfigMaterializations, configMaterializations) {
							return nil, errors.New("retained execution preflight config materialization changed")
						}
					} else {
						receipt, err = hostReceiptWithConfigMaterializations(receipt, configMaterializations)
						if err != nil {
							return nil, fmt.Errorf("attach execution preflight config materializations: %w", err)
						}
						hostReceipt, _ = executioncell.DecodeHostAdaptationReceipt(receipt)
					}
				} else if len(hostReceipt.ConfigMaterializations) > 0 {
					return nil, errors.New("host adaptation config materializations require resolved config requirements")
				}
				protectedMaterializations, materializeErr := materializeProtectedRuntimeMCPConfigs(detail, protectedRequirements)
				if materializeErr != nil {
					return nil, fmt.Errorf("materialize execution preflight protected runtime MCP config: %w", materializeErr)
				}
				protectedMaterializationsV2, materializeErr := materializeProtectedRuntimeMCPConfigsV2(
					detail, &spec, protectedRequirementsV2, configMaterializations,
					d.opts.ProtectedRuntimeMCPHelperCommandBuilder,
				)
				if materializeErr != nil {
					return nil, fmt.Errorf("materialize execution preflight protected runtime MCP v2 config: %w", materializeErr)
				}
				switch {
				case len(protectedRequirements) > 0:
					if replayedReceipt {
						if hostReceipt.ContractVersion != executioncell.HostAdaptationV3ContractVersion || !reflect.DeepEqual(hostReceipt.ProtectedRuntimeMCPConfigs, protectedMaterializations) {
							return nil, errors.New("retained protected runtime MCP materialization changed")
						}
					} else {
						receipt, err = hostReceiptWithProtectedRuntimeMCPConfigs(receipt, protectedMaterializations)
						if err != nil {
							return nil, fmt.Errorf("attach execution preflight protected runtime MCP materializations: %w", err)
						}
						hostReceipt, _ = executioncell.DecodeHostAdaptationReceipt(receipt)
					}
				case len(protectedRequirementsV2) > 0:
					if replayedReceipt {
						if hostReceipt.ContractVersion != executioncell.HostAdaptationV3ContractVersion || !reflect.DeepEqual(hostReceipt.ProtectedRuntimeMCPConfigsV2, protectedMaterializationsV2) {
							return nil, errors.New("retained protected runtime MCP v2 materialization changed")
						}
					} else {
						receipt, err = hostReceiptWithProtectedRuntimeMCPConfigsV2(receipt, protectedMaterializationsV2)
						if err != nil {
							return nil, fmt.Errorf("attach execution preflight protected runtime MCP v2 materializations: %w", err)
						}
						hostReceipt, _ = executioncell.DecodeHostAdaptationReceipt(receipt)
					}
				case hostReceipt.ContractVersion == executioncell.HostAdaptationV3ContractVersion:
					return nil, errors.New("host adaptation v3 requires resolved protected runtime MCP requirements")
				case hostReceipt.ContractVersion == executioncell.HostAdaptationV2ContractVersion && len(requirements) == 0:
					return nil, errors.New("host adaptation v2 requires resolved config requirements")
				}
			}
			if binding.ContractVersion == executioncell.RuntimeBindingV2ContractVersion && preflightErr == nil {
				if validationErr := validateExecutionPreflightReceiptAuthority(detail, binding, receipt, operationalDigest); validationErr != nil {
					return nil, fmt.Errorf("validate registered host adaptation receipt: %w", validationErr)
				}
			}
			if !replayedReceipt {
				persistedReceipt = receipt
				var persistErr error
				if binding.ContractVersion == executioncell.RuntimeBindingV2ContractVersion {
					persistedReceipt, persistErr = persistExecutionPreflightV2(d.opts.ExecutionPreflightStore, spec.SessionID, receipt)
				} else {
					persistErr = d.opts.ExecutionPreflightStore.Persist(spec.SessionID, receipt)
				}
				if persistErr != nil {
					persistFailure := fmt.Errorf("persist execution adaptation receipt: %w", persistErr)
					if preflightErr != nil {
						// Keep the typed cause observable without granting terminal-report
						// authority: only an exact persisted or reaffirmed receipt can make
						// the permanent-denial projection durable.
						preflightFailure := fmt.Errorf("execution adaptation preflight: %w", preflightErr)
						if permanentDenialWrapper(preflightErr) != nil {
							return nil, protectPermanentDenialBoundaryFailure(
								"receipt persistence", persistFailure, preflightFailure,
							)
						}
						return nil, errors.Join(persistFailure, preflightFailure)
					}
					return nil, persistFailure
				}
				if denial := permanentDenialWrapper(preflightErr); denial != nil {
					denial.markDurable()
				}
			}
			if binding.ContractVersion == executioncell.RuntimeBindingV2ContractVersion {
				registrationRequest, requestErr := executioncell.NewPreflightRegistrationRequest(binding, persistedReceipt, operationalDigest)
				if requestErr != nil {
					registrationFailure := fmt.Errorf("build execution preflight registration: %w", requestErr)
					return nil, protectPermanentDenialBoundaryFailure(
						"registration request", registrationFailure, preflightErr,
					)
				}
				registrationContext := d.landingCtx
				if registrationContext == nil {
					registrationContext = context.Background()
				}
				registrationResponse, registrationErr := d.opts.ExecutionPreflightRegistrar.RegisterExecutionPreflight(registrationContext, registrationRequest)
				if registrationErr != nil {
					registrationFailure := fmt.Errorf("register execution preflight: %w", registrationErr)
					return nil, protectPermanentDenialBoundaryFailure(
						"registration transport", registrationFailure, preflightErr,
					)
				}
				if registrationErr = executioncell.ValidateAuthorizedPreflightRegistration(registrationRequest, registrationResponse); registrationErr != nil {
					registrationFailure := fmt.Errorf("execution preflight acknowledgement: %w", registrationErr)
					return nil, protectPermanentDenialBoundaryFailure(
						"registration acknowledgement", registrationFailure, preflightErr,
					)
				}
				localPreflightRequest = &registrationRequest
				localPreflightResponse = &registrationResponse
			}
			if preflightErr != nil {
				return nil, fmt.Errorf("execution adaptation preflight: %w", preflightErr)
			}
			detail.HostAdaptationReceipt = append(json.RawMessage(nil), persistedReceipt...)
			receiptCommitted = len(persistedReceipt) > 0
		}
	}
	if localPreflightRequest != nil && localPreflightResponse != nil && preflightReplay != nil {
		if err := preflightReplay.BeginExecutionPreflightStart(context.Background(), *localPreflightRequest, *localPreflightResponse); err != nil {
			return nil, fmt.Errorf("consume host execution preflight start authority: %w", err)
		}
		if localPreflight != nil {
			if err := localPreflight.beginExecutionPreflightStart(context.Background(), *localPreflightRequest, *localPreflightResponse); err != nil {
				retireErr := preflightReplay.RetireExecutionPreflight(context.Background(), spec.SessionID)
				if retireErr != nil {
					return nil, errors.Join(fmt.Errorf("consume local execution preflight start authority: %w", err), fmt.Errorf("retire host execution preflight start: %w", retireErr))
				}
				return nil, fmt.Errorf("consume local execution preflight start authority: %w", err)
			}
		}
	}
	// Publish the fully built detail before spawn. The private copy above is
	// no longer mutated after this point, so readers observe either nothing
	// or the complete struct — never a half-built one. Any credential refresh
	// that landed on the reservation mid-accept is folded in by Publish.
	if detailReserved {
		if d.sessionDetails == nil || !d.sessionDetails.Publish(detailLease, detail) {
			return nil, fmt.Errorf("session %q already has an active detail", spec.SessionID)
		}
	}
	if detailReserved || !d.sessionRunningHere(spec.SessionID) {
		if err := d.recordHarnessStateRetention(spec); err != nil {
			if spec.Resume != nil {
				return nil, fmt.Errorf("prepare conversation retention: %w", err)
			}
			slog.Warn("daemon accept: conversation retention not recorded", "session_id", spec.SessionID, "err", err)
		}
	}
	handle, err := spawner.AcceptWork(spec)
	if err != nil {
		if localPreflight != nil {
			if retireErr := localPreflight.retireExecutionPreflight(context.Background(), spec.SessionID); retireErr != nil {
				return nil, errors.Join(err, fmt.Errorf("retire failed local execution preflight start: %w", retireErr))
			}
		}
		if preflightReplay != nil {
			if retireErr := preflightReplay.RetireExecutionPreflight(context.Background(), spec.SessionID); retireErr != nil {
				return nil, errors.Join(err, fmt.Errorf("retire failed host execution preflight start: %w", retireErr))
			}
		}
		return nil, err
	}
	// The spawn committed: record it so the session's receipt turns immutable
	// from here on. A redelivery can still replace the receipt of an attempt
	// that never got this far, but never the receipt of a live worker. The
	// marker is bookkeeping, not authority: the worker is already running, so
	// a marker failure is logged and the accept still succeeds rather than
	// orphaning a live child behind a false rejection.
	if receiptCommitted {
		if tracker, ok := d.opts.ExecutionPreflightStore.(ExecutionPreflightSpawnTracker); ok {
			if markErr := tracker.MarkExecutionPreflightSpawned(spec.SessionID); markErr != nil {
				slog.Warn("daemon accept: spawn marker not recorded; receipt stays replaceable",
					"session_id", spec.SessionID, "error", markErr.Error())
			}
		}
	}
	if detailReserved {
		detailTransferred = true
	}
	if configReserved {
		configLeaseTransferred = true
	}
	return handle, nil
}

// marshalOptional returns nil (never the 4-byte JSON literal "null") for a
// nil pointer, so a decoder gating on len(raw) > 0 — see
// runner.ReconcileResolvedProfile, which the preflight compiler feeds this
// output — correctly treats an absent profile as absent rather than as a
// present-but-null one.
func marshalOptional[T any](v *T) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	return json.Marshal(v)
}

func (d *Daemon) validateExecutionRuntimeBinding(detail *SessionDetail) error {
	binding, err := executioncell.DecodeRuntimeBinding(detail.ExecutionRuntimeBinding)
	if err != nil {
		return fmt.Errorf("execution runtime binding: %w", err)
	}
	if binding.RequestID != detail.SessionID || binding.WorkerID != detail.WorkerID {
		return errors.New("execution runtime binding is not owned by this request and worker")
	}
	if owner := d.opts.ExecutionRuntimeWorkerOwner; owner != nil {
		if strings.TrimSpace(detail.OrganizationID) == "" || strings.TrimSpace(binding.WorkerID) == "" || !owner(detail.OrganizationID, binding.WorkerID) {
			return errors.New("execution runtime binding is not owned by the daemon's current worker registration")
		}
	} else if currentWorkerID := strings.TrimSpace(d.WorkerID()); currentWorkerID != "" && binding.WorkerID != currentWorkerID {
		return errors.New("execution runtime binding is not owned by the daemon's current worker registration")
	}
	effective, err := executioncell.DecodeResolvedExecutionCell(detail.EffectiveCell)
	if err != nil {
		return fmt.Errorf("execution effective cell: %w", err)
	}
	if binding.PlacementID != effective.Placement.ID {
		return errors.New("execution runtime placement does not match effective cell")
	}
	if len(detail.ClaimReceipt) == 0 {
		if binding.ClaimID != "" {
			return errors.New("exact execution runtime binding must not carry claim id")
		}
		return nil
	}
	claim, err := executioncell.DecodeClaimReceipt(detail.ClaimReceipt)
	if err != nil {
		return fmt.Errorf("execution claim receipt: %w", err)
	}
	if binding.ClaimID != claim.Value().ClaimID {
		return errors.New("execution claim receipt is not the active claim for this request and worker")
	}
	return nil
}

// evaluateNarrowOnlyClaim is the daemon claim path's narrow-only gate
// (ADR-2026-08-05-versioned-execution-cell-and-session-reference.md D4/D5).
// It is deliberately additive and best-effort at the shallow layer: the
// admission receipt's full semantic validity is the ExecutionPreflightProvider
// compiler's job (already wired below), so a receipt this function cannot even
// decode is left untouched here and denied downstream exactly as before this
// change. Two things it DOES enforce, both new:
//
//  1. A pre-supplied ClaimReceipt for a claim-bound admission must narrow the
//     admission (executioncell.AssertNarrowClaim) — previously this invariant
//     was only checked inside the runner process the compiler seam spawns, so
//     a daemon wired without a real compiler never checked it at all.
//  2. When no ClaimReceipt has been supplied yet and a ClaimGateProvider is
//     wired, the daemon computes one itself from this host's own local
//     reality (executioncell.EvaluateClaim) and attaches the result — never
//     widening the admitted cell, and never assembling a fallback when local
//     reality falls short (D3): a failed predicate is a typed refusal that
//     propagates as an error, which the existing poll-loop caller turns into a
//     NACK exactly like any other local accept-work failure.
//
// A nil-safe no-op when no ClaimGateProvider is wired and no ClaimReceipt was
// supplied keeps every existing deployment byte-identical.
func (d *Daemon) evaluateNarrowOnlyClaim(detail *SessionDetail) error {
	admission, err := executioncell.DecodeAdmissionReceipt(detail.AdmissionReceipt)
	if err != nil {
		// Not this function's concern: the compiler below is the authoritative
		// validator of admission-receipt content and already fails closed on a
		// malformed receipt.
		return nil
	}
	value := admission.Value()
	if value.Decision != executioncell.AdmissionAdmitted || value.Cell == nil {
		return nil
	}
	cell := *value.Cell
	if cell.Placement.Kind != executioncell.PlacementPool || cell.Placement.Resolution != executioncell.PlacementClaimBound {
		return nil
	}

	if len(detail.ClaimReceipt) != 0 {
		claim, err := executioncell.DecodeClaimReceipt(detail.ClaimReceipt)
		if err != nil {
			return fmt.Errorf("execution claim receipt: %w", err)
		}
		if err := executioncell.AssertNarrowClaim(admission, claim); err != nil {
			return fmt.Errorf("execution claim receipt does not narrow admission: %w", err)
		}
		return nil
	}

	provider, ok := d.claimGateProvider()
	if !ok {
		return nil
	}
	binding, err := executioncell.DecodeRuntimeBinding(detail.ExecutionRuntimeBinding)
	if err != nil {
		return fmt.Errorf("execution runtime binding: %w", err)
	}
	if strings.TrimSpace(binding.ClaimID) == "" {
		// No claim attempt has been assigned to this host yet — nothing to
		// gate. The existing downstream compiler already denies a claim-bound
		// admission with no claim receipt.
		return nil
	}
	cellJSON, err := executioncell.CanonicalJSON(cell)
	if err != nil {
		return fmt.Errorf("canonicalize admitted cell: %w", err)
	}
	realityJSON, err := provider.ResolveClaimLocalReality(cellJSON)
	// Record the cached ruleset-snapshot status this claim
	// decision was evaluated against, regardless of whether it succeeds or
	// is denied/refused below — a refusal is exactly the case
	// `routing explain` most needs to show rev/age/degraded for. A nil-safe
	// no-op when no snapshot source is configured (d.opts.RulesetSnapshot
	// == nil), preserving today's behaviour for every deployment that never
	// wires one.
	d.recordClaimGateSnapshotDecision(detail.SessionID)
	if err != nil {
		return fmt.Errorf("resolve claim local reality: %w", err)
	}
	var local executioncell.ClaimLocalReality
	if err := json.Unmarshal(realityJSON, &local); err != nil {
		return fmt.Errorf("decode claim local reality: %w", err)
	}
	claim, err := executioncell.EvaluateClaim(admission, binding.ClaimID, local, time.Now())
	if err != nil {
		return fmt.Errorf("evaluate narrow-only claim: %w", err)
	}
	claimValue := claim.Value()
	if claimValue.Decision == executioncell.ClaimDenied {
		return fmt.Errorf("execution claim denied: %s: %s", claimValue.DenialCode, claimValue.DenialDetail)
	}
	effectiveJSON, err := executioncell.CanonicalJSON(*claimValue.EffectiveCell)
	if err != nil {
		return fmt.Errorf("canonicalize claimed effective cell: %w", err)
	}
	detail.ClaimReceipt = claim.Bytes()
	detail.EffectiveCell = effectiveJSON
	return nil
}

// SessionDetail returns the stored per-session detail for the given
// session id, or (nil, false) if no detail is recorded. Used by the
// HTTP server's /api/daemon/sessions/<id> handler.
func (d *Daemon) SessionDetail(sessionID string) (*SessionDetail, bool) {
	if d.sessionDetails == nil {
		return nil, false
	}
	return d.sessionDetails.Get(sessionID)
}

// forgetSessionDetail drops what this daemon holds of an ended session besides
// its conversation: the detail with its credentials, and the preflights and
// local attempt behind it.
func (d *Daemon) forgetSessionDetail(sessionID string) {
	if d.sessionDetails == nil {
		return
	}
	if local := d.localRuntime.Load(); local != nil {
		local.ended(sessionID)
	}
	if store, ok := d.opts.ExecutionPreflightStore.(ExecutionPreflightReplayStore); ok {
		if detail, found := d.sessionDetails.Get(sessionID); found {
			if binding, decodeErr := executioncell.DecodeRuntimeBinding(detail.ExecutionRuntimeBinding); decodeErr == nil && binding.ContractVersion == executioncell.RuntimeBindingV2ContractVersion {
				if retireErr := store.RetireExecutionPreflight(context.Background(), sessionID); retireErr != nil {
					slog.Warn("retire host execution preflight start", "session_id", sessionID, "error", retireErr)
				}
			}
		}
	}
	if authority, ok := d.opts.ExecutionPreflightRegistrar.(localExecutionPreflightAuthority); ok {
		if detail, found := d.sessionDetails.Get(sessionID); found {
			if binding, decodeErr := executioncell.DecodeRuntimeBinding(detail.ExecutionRuntimeBinding); decodeErr == nil && binding.ContractVersion == executioncell.RuntimeBindingV2ContractVersion {
				if retireErr := authority.retireExecutionPreflight(context.Background(), sessionID); retireErr != nil {
					slog.Warn("retire local execution preflight authority", "session_id", sessionID, "error", retireErr)
				}
			}
		}
	}
	d.sessionDetails.Delete(sessionID)
	if d.preflightConfigs != nil {
		d.preflightConfigs.cleanupCurrent(sessionID)
	}
}

// sessionReadToken returns the live per-session read credential for
// sessionID. It is the spawner's lookup for the credential stated in
// each spawned worker's environment: minting happens in the detail
// store at accept time, so this is a read, never a mint.
func (d *Daemon) sessionReadToken(sessionID string) (string, bool) {
	if d.sessionDetails == nil {
		return "", false
	}
	return d.sessionDetails.readTokenFor(sessionID)
}

// SessionReadTokenForTest returns the live per-session read credential
// for sessionID. Exported for the worker-bootstrap tests, which prove
// the end-to-end read through the production HTTP route: accept a
// session in-process, read back the credential the daemon would state
// in the spawned worker's environment, and fetch the detail with it.
// Production code never calls this; the spawner reads the same value
// through the SessionReadToken hook wired at Start.
func SessionReadTokenForTest(d *Daemon, sessionID string) (string, bool) {
	if d == nil {
		return "", false
	}
	return d.sessionReadToken(sessionID)
}

// UpdateSessionRuntimeCredentials re-stamps the runtime credentials of the
// stored session details attributed to prevWorkerID, and reports how many it
// updated.
//
// This is the seam for an embedding binary that runs MORE than one worker
// identity on a single daemon process. A host admitted to several
// organisations holds a registration per organisation; each refreshes its own
// runtime token on its own schedule, while all of their sessions share this
// daemon's one session-detail store (they arrive through AcceptWorkWithDetail
// carrying their own WorkerID and AuthToken). Wire this into the per-identity
// re-registration path so a refresh reaches exactly that identity's children:
// pass the worker id its sessions were claimed under as prevWorkerID and the
// identity the refresh settled on as workerID. They are equal whenever the
// refresh preserved the identity; they differ when it fell back to a full
// re-registration, and passing both is what moves those sessions onto the new
// identity instead of orphaning them on a retired one.
//
// The daemon's own registration is already wired this way internally — this
// method exists for the identities the daemon does not own. Calling it for the
// daemon's own identity is unnecessary and would double-stamp a refresh the
// daemon has already applied.
func (d *Daemon) UpdateSessionRuntimeCredentials(prevWorkerID, workerID, authToken string) int {
	if d.sessionDetails == nil {
		return 0
	}
	return d.sessionDetails.UpdateRuntimeCredentials(prevWorkerID, workerID, authToken)
}

// UpdateOptions configures an explicit manual daemon update or rollback.
type UpdateOptions struct {
	// TargetVersion optionally pins the target release version to install.
	TargetVersion string
	// AllowRollback permits installing a release older than the running daemon
	// version (subject to the headless session adoption guard).
	AllowRollback bool
	// RollbackOverride carries the explicit override flag and named session IDs
	// required to permit installing a release older than
	// MinHeadlessSessionAdoptionVersion while live headless sessions exist.
	RollbackOverride HeadlessRollbackOverride
	// Logger receives structured override warnings. Defaults to slog.Default().
	Logger *slog.Logger
}

// Update triggers a manual auto-update check.
//
// Behavior: restart preflight (which refuses uncovered direct-owned work) →
// fetch manifest → verify → swap. Whether the update succeeds, fails, or finds
// no new version, the daemon remains draining until explicit ResumeContext
// durably abandons the controller-local stop authorization.
func (d *Daemon) Update(ctx context.Context) (*UpdateResult, error) {
	return d.UpdateWithOptions(ctx, UpdateOptions{})
}

// UpdateWithOptions triggers a manual daemon update or rollback with explicit
// options (target version, rollback flag, and headless-adoption rollback guard
// override).
func (d *Daemon) UpdateWithOptions(ctx context.Context, opts UpdateOptions) (*UpdateResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := d.Config()
	if cfg == nil {
		return nil, errors.New("no config loaded")
	}
	// Direct/manual updates never fence Resume: only the scheduled loop
	// owns a restart handoff (exit code 3) that gives a fenced swap a
	// completion owner. A fenced manual swap would leave the old process
	// draining with no restart and an explicit resume refused.
	return d.updateWithConfigAndOptions(ctx, d.effectiveAutoUpdateConfig(cfg), false, opts)
}

// updateWithConfig runs one update attempt against a resolved effective
// auto-update snapshot (host-local over the heartbeat system layer, see
// effectiveAutoUpdateConfig). The scheduled tick passes the snapshot it
// pre-checked so neither a live reload nor a heartbeat landing mid-tick
// can change the trust root, channel or origin between the pre-check and
// the Update; the manual door resolves the live config once. scheduled
// is true only for the scheduled loop: a fenced swap latches
// updateSwapApplied so Resume refuses and the restart handoff owns
// completion. Manual updates leave the latch clear so the retained
// manual-update contract (swap on disk, daemon draining, explicit resume
// reopens admission) still holds.
func (d *Daemon) updateWithConfig(ctx context.Context, autoCfg AutoUpdateConfig, scheduled bool) (*UpdateResult, error) {
	return d.updateWithConfigAndOptions(ctx, autoCfg, scheduled, UpdateOptions{})
}

func (d *Daemon) updateWithConfigAndOptions(ctx context.Context, autoCfg AutoUpdateConfig, scheduled bool, opts UpdateOptions) (*UpdateResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	attempt, err := d.beginUpdateWithOptions(ctx, scheduled, opts)
	if err != nil {
		return nil, err
	}
	return attempt.runWithConfigAndOptions(ctx, autoCfg, scheduled, opts)
}

// updateAttempt transfers the one lifecycle lease from synchronous restart
// preparation into update execution. The HTTP handler may start run in a
// goroutine without opening a gap in which Resume could abandon the permission
// after the route already returned success.
type updateAttempt struct {
	daemon *Daemon
	lease  *lifecycleLease
}

func (d *Daemon) beginUpdateWithOptions(ctx context.Context, scheduled bool, opts UpdateOptions) (*updateAttempt, error) {
	// Refuse rollbacks or updates below MinHeadlessSessionAdoptionVersion
	// synchronously before draining the daemon or fencing shims whenever the
	// target version is known (explicit TargetVersion or manifest pre-check
	// when live headless sessions exist). Scheduled ticks already pre-checked
	// the manifest and rollback guard in checkAutoUpdateRelease, so skip the
	// duplicate manifest fetch there; RunUpdate enforces the same guard again
	// before download and before swap on every path.
	if !scheduled {
		if err := d.preflightHeadlessRollbackGuard(ctx, opts); err != nil {
			return nil, err
		}
	}
	lease, err := d.claimLifecycle(ctx, lifecycleUpdate)
	if err != nil {
		return nil, restartPreflightClaimError(err)
	}
	if _, err := d.prepareRestartWithLease(ctx, lease); err != nil {
		d.releaseLifecycle(lease)
		return nil, fmt.Errorf("prepare restart before update: %w", err)
	}
	d.lifecycleMu.Lock()
	if !d.ownsLifecycleLocked(lease) || d.stopGen != nil || d.State() != StateDraining {
		state := d.State()
		d.lifecycleMu.Unlock()
		d.releaseLifecycle(lease)
		return nil, fmt.Errorf("cannot update — current state %q", state)
	}
	d.setState(StateUpdating)
	d.lifecycleMu.Unlock()
	return &updateAttempt{daemon: d, lease: lease}, nil
}

func (d *Daemon) preflightHeadlessRollbackGuard(ctx context.Context, opts UpdateOptions) error {
	live := d.LiveHeadlessSessions()
	if len(live) == 0 {
		return nil
	}
	if target := strings.TrimSpace(opts.TargetVersion); target != "" {
		return checkHeadlessRollbackGuard(target, live, opts.RollbackOverride, opts.Logger, false)
	}
	if d.runPreparedUpdate != nil {
		return nil
	}
	cfg := d.Config()
	if cfg == nil {
		return nil
	}
	autoCfg := d.effectiveAutoUpdateConfig(cfg)
	if strings.TrimSpace(effectiveUpdateCDNBase(autoCfg)) == "" {
		return nil
	}
	updater, err := d.newUpdaterWithOptions(ctx, autoCfg, opts)
	if err != nil {
		return nil
	}
	manifest, err := updater.CheckForUpdate(ctx)
	if err != nil || manifest == nil {
		return nil
	}
	return checkHeadlessRollbackGuard(manifest.Version, live, opts.RollbackOverride, opts.Logger, false)
}

func (a *updateAttempt) finish() {
	if a == nil || a.daemon == nil {
		return
	}
	d := a.daemon
	d.lifecycleMu.Lock()
	if d.ownsLifecycleLocked(a.lease) && d.stopGen == nil && d.State() == StateUpdating {
		d.setDrainMode(afclient.DrainModeAll)
		d.setState(StateDraining)
	}
	d.lifecycleMu.Unlock()
	d.releaseLifecycle(a.lease)
}

func (a *updateAttempt) runWithOptions(ctx context.Context, opts UpdateOptions) (*UpdateResult, error) {
	if a == nil || a.daemon == nil {
		return nil, errors.New("update attempt is not initialized")
	}
	d := a.daemon
	cfg := d.Config()
	if cfg == nil {
		return nil, errors.New("no config loaded")
	}
	// The manual HTTP door never fences: see updateWithConfig.
	return a.runWithConfigAndOptions(ctx, d.effectiveAutoUpdateConfig(cfg), false, opts)
}

// runWithConfig executes the leased update against an effective auto-update
// snapshot with a
// single post-swap fence shared by both the test-injected prepared-update
// path and the production updater path, so the fence cannot disappear
// from one path without the other's tests detecting it. fenceSwap is true
// only for scheduled attempts: the latch is set while the update lease is
// still held (deferred finish releases it), so a Resume that acquires the
// lease afterwards observes the fence with no window. Manual attempts pass
// false and leave Resume available. Production updater construction is
// non-blocking (loadUpdateTrustRoot refuses non-regular files without
// opening them), so no waiter goroutine or attempt-deadline select is
// needed here.
func (a *updateAttempt) runWithConfigAndOptions(ctx context.Context, autoCfg AutoUpdateConfig, fenceSwap bool, opts UpdateOptions) (*UpdateResult, error) {
	if a == nil || a.daemon == nil {
		return nil, errors.New("update attempt is not initialized")
	}
	d := a.daemon
	defer a.finish()
	if ctx == nil {
		ctx = context.Background()
	}
	// A failed, unavailable, or completed self-update does not silently abandon
	// the prepared stop authorization. finish leaves the daemon draining;
	// external holds remain in force until explicit resume.
	var res *UpdateResult
	var err error
	if d.runPreparedUpdate != nil {
		res, err = d.runPreparedUpdate(ctx, autoCfg, d.EffectiveVersion())
	} else {
		var updater *Updater
		updater, err = d.newUpdaterWithOptions(ctx, autoCfg, opts)
		if err != nil {
			return nil, err
		}
		res, err = updater.RunUpdate(ctx)
	}
	if fenceSwap && err == nil && res != nil && res.Updated {
		// Handoff revalidation under the update lease: the bundle download
		// outlives the preflight hold window, so a preparation that was
		// valid at tick start can be expired by swap time. Latch the fence
		// only while the retained permission is still valid; on expiry
		// abandon the stale preparation and leave the fence clear so a
		// later tick can retry with a fresh permission and explicit
		// prepare/resume stay available. Latched while the lease is still
		// held (deferred finish releases it), so a Resume that acquires
		// the lease afterwards observes the fence with no window.
		if handoffErr := d.validateAutoUpdateRestartHandoff(); handoffErr != nil {
			if abandonErr := d.abandonRestartPreparation(ctx); abandonErr != nil {
				slog.Warn("daemon: scheduled auto-update handoff expired; abandon failed", "error", abandonErr)
			}
			d.updateSwapApplied.Store(false)
			return res, fmt.Errorf("scheduled auto-update handoff refused: %w", handoffErr)
		}
		d.updateSwapApplied.Store(true)
	}
	return res, err
}

// newUpdaterWithContext builds the production updater. Construction is
// non-blocking (see loadUpdateTrustRoot), so this returns directly with
// no waiter goroutine to leak and no attempt-deadline select: the
// returned updater's network calls observe ctx themselves.
//
// autoCfg is the caller's resolved effective snapshot (heartbeat-supplied
// defaults below host-local config); it is never re-read here, so the
// updater, its verifier and its origin all come from the one snapshot.
func (d *Daemon) newUpdaterWithOptions(_ context.Context, autoCfg AutoUpdateConfig, updateOpts UpdateOptions) (*Updater, error) {
	currentVersion := d.EffectiveVersion()
	// Managed trust (when opted in) or local config selects the verifier;
	// a test-injected verifier overrides both.
	verifier := d.managedUpdateVerifier(autoCfg)
	if d.autoUpdateVerifier != nil {
		verifier = d.autoUpdateVerifier
	}
	binaryPath := d.autoUpdateBinaryPath
	opts := UpdaterOptions{
		CurrentVersion: currentVersion,
		Config:         autoCfg,
		// The single configured update origin reaches the production
		// updater here (operator cdnBase, else the link-time default);
		// empty keeps the updater inert (up-to-date without a request)
		// on both the manual and scheduled paths.
		CDNBase:              effectiveUpdateCDNBase(autoCfg),
		SkipExit:             true, // HTTP-driven update: caller decides to exit.
		TargetVersion:        updateOpts.TargetVersion,
		AllowRollback:        updateOpts.AllowRollback,
		LiveHeadlessSessions: d.LiveHeadlessSessions,
		RollbackOverride:     updateOpts.RollbackOverride,
		Logger:               updateOpts.Logger,
	}
	if verifier != nil {
		opts.Verifier = verifier
	}
	if binaryPath != "" {
		opts.CurrentBinaryPath = binaryPath
	}
	return NewUpdater(opts), nil
}

// recordOSSRoutingDecision feeds the routing trace store with the
// degenerate decision that fits the OSS daemon's single-sandbox shape.
// Called from the spawner SessionEventStarted listener; the call site
// is a no-op when routingTraces is nil.
//
// The decision shape is locked by afclient.RoutingDecision (no free-form
// "reason" field exists on the wire); the human-readable rationale is
// surfaced via the trace step's Note instead. ChosenLLM resolves to the
// first registered AgentRuntime provider name when a registry is wired,
// or "stub" as a fallback for test/no-orchestrator paths where the
// registry is nil.
//
// Wave 11 / S6a — once a real cross-provider scheduler ships, this
// function gets retired in favour of scheduler.RecordDecision wired
// directly into the dispatch path.
func (d *Daemon) recordOSSRoutingDecision(sessionID string) {
	if d.routingTraces == nil {
		return
	}
	chosenLLM := "stub"
	if d.opts.ProviderRegistry != nil {
		explicitOnly, _ := d.opts.ProviderRegistry.(explicitSelectionOnlyRegistry)
		for _, name := range d.opts.ProviderRegistry.Names() {
			// A provider reached only by name is never recorded as the
			// default choice.
			if explicitOnly != nil && explicitOnly.ExplicitSelectionOnly(name) {
				continue
			}
			chosenLLM = name
			break
		}
	}
	decision := afclient.RoutingDecision{
		SessionID:     sessionID,
		ChosenSandbox: "local",
		ChosenLLM:     chosenLLM,
		DecidedAt:     time.Now().UTC(),
	}
	trace := []afclient.RoutingTraceStep{{
		Step:      1,
		Phase:     "capability-filter",
		Dimension: "sandbox",
		Remaining: []string{"local"},
		Note:      "OSS daemon — only candidate is local",
	}}
	d.routingTraces.RecordDecision(decision, trace)
}

// ── internal helpers ──────────────────────────────────────────────────────

// spawnerActiveCount is the unclassed occupancy total.
//
// It routes through the paired snapshot rather than reading the spawner alone so
// it can never disagree with spawnerActiveSessionCounts about how full this host
// is — two occupancy answers that drift apart is how a host advertises capacity
// it does not have.
func (d *Daemon) spawnerActiveCount() int {
	active, _ := d.spawnerActiveSessionCounts()
	return active
}

func (d *Daemon) spawnerActiveInteractiveCount() int {
	_, interactive := d.spawnerActiveSessionCounts()
	return interactive
}

// spawnerActiveSessionCounts is the daemon's coherent occupancy snapshot.
//
// It is the sum of two DISJOINT populations: sessions this daemon spawned
// directly, and per-session shims it adopted or quarantined at startup. Both
// occupy real slots on this machine, and a shim's harness is running whether or
// not this daemon has authority over it (§D7), so both must be reported.
// Counting only the spawner's own children would advertise a restarted daemon as
// idle while every pre-restart terminal is still live.
//
// Adopted shims are interactive by construction — the first delivery of shim
// ownership is interactive-only (§D11) — so they count toward BOTH totals.
// Quarantined shims count toward the unclassed total only: this daemon could not
// negotiate with them, so classifying their run mode would be a guess.
func (d *Daemon) spawnerActiveSessionCounts() (active, activeInteractive int) {
	if d.localRuntime.Load() != nil {
		return len(d.ActiveSessions()), 0
	}
	if spawner := d.Spawner(); spawner != nil {
		active, activeInteractive = spawner.ActiveSessionCounts()
	}
	adopted, quarantined := d.sessionShimCounts()
	return active + adopted + quarantined, activeInteractive + adopted
}

// sessionShimCounts returns the adopted and quarantined shim populations
// separately so the caller can decide how each contributes.
func (d *Daemon) sessionShimCounts() (adopted, quarantined int) {
	if d.shims == nil {
		return 0, 0
	}
	d.reconcileQuarantinedTombstones()
	d.shims.mu.RLock()
	defer d.shims.mu.RUnlock()
	return len(d.shims.adopted), len(d.shims.quarantined)
}

// ActiveSessionCount returns the number of agent sessions currently running
// under the daemon's shared WorkerSpawner. Exported for compatibility with
// embedders that wire a satellite heartbeat's GetActiveCount callback.
func (d *Daemon) ActiveSessionCount() int {
	return d.spawnerActiveCount()
}

// ActiveInteractiveSessionCount returns the interactive-occupancy subset under
// the daemon's shared WorkerSpawner: PTY "interactive" plus legacy "interview"
// run-mode sessions. Headless and unknown modes are excluded. Callers that need
// a value paired with total occupancy should use ActiveSessionCounts instead.
func (d *Daemon) ActiveInteractiveSessionCount() int {
	return d.spawnerActiveInteractiveCount()
}

// ActiveSessionCounts returns a coherent machine-wide occupancy snapshot for a
// shared-spawner multi-identity configuration. active includes every run mode;
// activeInteractive is the union of PTY "interactive" and legacy "interview"
// sessions. Embedders should wire this method to a satellite heartbeat's
// GetActiveSessionCounts callback so both fields are sampled under one spawner
// lock.
func (d *Daemon) ActiveSessionCounts() (active, activeInteractive int) {
	return d.spawnerActiveSessionCounts()
}

// MaxConcurrentSessions returns the per-host capacity ceiling configured for
// this daemon. Exported so embedders can wire this into a satellite heartbeat's
// GetMaxCount callback for a shared-spawner multi-identity configuration.
func (d *Daemon) MaxConcurrentSessions() int {
	return d.maxConcurrentSessions()
}

// RegistrationStatus returns the current registration state of the daemon
// (idle, busy, or draining). Exported so embedders can wire this into a
// satellite heartbeat's GetStatus callback for a shared-spawner multi-identity
// configuration.
func (d *Daemon) RegistrationStatus() RegistrationStatus {
	if d.sessionShimReadinessWithdrawn.Load() {
		return RegistrationDraining
	}
	switch d.State() {
	case StateStarting, StateRecovering, StateDraining, StateUpdating:
		return RegistrationDraining
	case StateRunning:
		cfg := d.Config()
		if cfg == nil {
			return RegistrationIdle
		}
		// §D4: readiness is withheld until the adoption pass has finished. Until
		// then this daemon does not yet know what is occupied, and "idle" would be
		// a claim it cannot support.
		if !d.SessionShimAdoptionComplete() || !d.SessionShimCarrierActivationComplete() {
			return RegistrationDraining
		}
		active := d.spawnerActiveCount()
		if active >= cfg.Capacity.MaxConcurrentSessions {
			return RegistrationBusy
		}
		return RegistrationIdle
	default:
		return RegistrationIdle
	}
}

// StartedAt returns the daemon's UTC start time (zero before Start()).
func (d *Daemon) StartedAt() time.Time {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.startedAt
}

// SubstrateCapabilities returns the substrate capabilities detected at daemon
// startup. The slice is nil before Start() is called and non-nil afterwards
// (even when no optional toolchains were found — the always-present set is
// returned). The returned slice is a copy; callers may mutate it freely.
// (ADR-2026-05-12-capacity-pools-and-substrate-resolution.md §H.)
func (d *Daemon) SubstrateCapabilities() []internaldaemon.SubstrateCapability {
	if d.capabilitySet == nil {
		return nil
	}
	return d.capabilitySet.Capabilities()
}

// controlStartupBarrier belongs to one explicitly gated Server. A late
// notification from a failed/closed server cannot open another server's gate.
type controlStartupBarrier struct {
	requested bool
	closed    bool
	httpReady *atomic.Bool
}

func (d *Daemon) registerControlStartup(ready *atomic.Bool) (*controlStartupBarrier, error) {
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	if d.stopGen != nil || (d.State() != StateStopped && d.State() != StateStarting) ||
		(d.controlStartup != nil && !d.controlStartup.closed) ||
		(d.poller != nil && d.poller.IsRunning()) {
		return nil, errors.New("control startup cannot replace an active or stopped daemon gate")
	}
	gate := &controlStartupBarrier{httpReady: ready}
	d.controlStartup = gate
	return gate, nil
}

func (d *Daemon) publishControlStartup(gate *controlStartupBarrier) {
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	if gate != d.controlStartup || gate.closed {
		return
	}
	gate.requested = true
	d.activateStartupPollingLocked()
}

// activateStartupPollingLocked publishes initialized HTTP handlers before
// starting the short poll-goroutine activation; network polling is asynchronous.
func (d *Daemon) activateStartupPollingLocked() {
	if d.stopGen != nil || d.pollStartupContext == nil || d.pollStartupContext.Err() != nil {
		return
	}
	if gate := d.controlStartup; gate != nil {
		if gate.closed || !gate.requested {
			return
		}
		gate.httpReady.Store(true)
	}
	// A recovering shim's existing claim predicate blocks requests while the
	// loop remains alive to observe recovery. A paused startup waits for Resume.
	state := d.State()
	if state != StateRunning && !(state == StateRecovering && d.sessionShimEnabled()) {
		return
	}
	if d.poller != nil {
		d.poller.Start()
	}
	if local := d.localRuntime.Load(); local != nil {
		local.start(d.pollStartupContext)
	}
}

// fenceControlStartup prevents late activation before its caller joins the
// poller outside lifecycleMu. Shutdown must never wait while holding the lock.
func (d *Daemon) fenceControlStartup(gate *controlStartupBarrier) *PollService {
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	if gate == nil || gate != d.controlStartup {
		return nil
	}
	gate.closed = true
	gate.httpReady.Store(false)
	return d.poller
}
