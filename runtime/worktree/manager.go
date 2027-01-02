package worktree

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/internal/gitexec"
	"github.com/RenseiAI/donmai/runtime/conversation"
	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
	"github.com/RenseiAI/donmai/runtime/harnessstate"
	"github.com/RenseiAI/donmai/runtime/workarea"
)

// MaxSpawnRetries is the maximum number of attempts Provision will
// make before failing. Mirrors MAX_SPAWN_RETRIES in the legacy TS
// worker-runner.ts.
const MaxSpawnRetries = 3

// SpawnRetryDelay is the wait between Provision attempts. Mirrors
// SPAWN_RETRY_DELAY_MS in the legacy TS.
const SpawnRetryDelay = 15 * time.Second

// credentialPropagationRetryDelays is the backoff between retries when a
// remote rejects a clone or fetch as if the credential did not exist yet.
// A freshly minted credential can take a few seconds before the remote
// recognizes it, so a "not found" / "unauthorized" rejection immediately
// after minting is usually propagation lag, not a real refusal.
var defaultCredentialPropagationRetryDelays = []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second}

const (
	// ModeExclusive creates and owns one session root.
	ModeExclusive = "exclusive"
	// ModeShared joins a durable parent root without acquiring ownership.
	ModeShared = "shared"
)

// CloneStrategy selects the operation Provision uses to materialize a
// workarea directory. The type name is retained for source compatibility.
type CloneStrategy int

const (
	// StrategyClone runs `git clone` into a fresh directory. Used when
	// no parent worktree exists yet, or when the daemon is configured
	// to keep sessions fully isolated.
	StrategyClone CloneStrategy = iota
	// StrategyWorktreeAdd runs `git worktree add` off an existing
	// parent clone. New session branches use --no-track to avoid concurrent
	// updates to the shared parent's .git/config; callers must configure an
	// upstream explicitly before using a bare `git push`. Cheap and ideal when
	// many sessions share a long-lived parent under the daemon's clone directory.
	StrategyWorktreeAdd
	// StrategyEmpty creates a fresh deterministic session directory without a
	// git repository. It is reserved for genuinely repository-free work.
	StrategyEmpty
)

// String returns a stable name for the strategy — used in log lines
// and error messages.
func (s CloneStrategy) String() string {
	switch s {
	case StrategyClone:
		return "clone"
	case StrategyWorktreeAdd:
		return "worktree-add"
	case StrategyEmpty:
		return "empty"
	default:
		return "unknown"
	}
}

// Sentinel errors callers may type-check via errors.Is.
var (
	// ErrBaseFetch is returned when the configured base ref cannot be refreshed.
	// Callers can use errors.Is to classify a launch that was refused because
	// its workarea would otherwise have been based on stale remote state.
	ErrBaseFetch = errors.New("runtime/worktree: fetch base ref")
	// ErrInvalidBaseRef identifies deterministic input errors that should not
	// consume retry attempts.
	ErrInvalidBaseRef = errors.New("runtime/worktree: invalid base ref")

	// ErrLostOwnership is returned by Provision when the OwnershipProber
	// reports that another worker has claimed this session between
	// retry attempts. The runner halts work without further retries.
	ErrLostOwnership = errors.New("runtime/worktree: ownership lost during retry")

	// ErrUnknownSession is returned by Path when the session id has
	// no recorded worktree.
	ErrUnknownSession = errors.New("runtime/worktree: unknown session id")

	// ErrNoParentDir is returned by Provision when the manager has no
	// ParentDir configured and the strategy needs one.
	ErrNoParentDir = errors.New("runtime/worktree: no parent directory configured")

	// ErrWorkareaRootOccupied refuses an undeclared or retained root rather
	// than deleting filesystem state the current acquisition does not own.
	ErrWorkareaRootOccupied = errors.New("runtime/worktree: workarea root already exists")
)

// OwnershipProber is the runner-supplied callback Provision uses to
// confirm session ownership before each retry. Implementations
// typically call afclient.GetSession and compare OwnerWorkerID to the
// daemon's local id. Returning (false, nil) means "lost"; an error
// is treated as "transient — keep retrying".
type OwnershipProber func(ctx context.Context, sessionID string) (owned bool, err error)

// CommandRunner abstracts process execution for tests. The default
// implementation is exec.CommandContext + cmd.CombinedOutput().
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

// EnvCommandRunner is the env-aware variant of CommandRunner. It is only
// consulted on the GitAuth-engaged path: when a GitAuth callback is set, the
// manager builds a hardened env via gitexec.HardenedEnv and runs the git
// invocation through this runner so the env reaches the subprocess. The default
// (no GitAuth) path never touches it, keeping behaviour byte-identical to a
// manager built without the seam.
//
// extraEnv entries (each "KEY=VALUE") are appended to the inherited process
// environment after runner-only attach controls are removed from both layers.
// The default implementation is exec.CommandContext + cmd.CombinedOutput().
type EnvCommandRunner func(ctx context.Context, extraEnv []string, name string, args ...string) ([]byte, error)

// GitAuth is the daemon-supplied, per-invocation git auth resolver. Given the
// repo URL about to be cloned/operated on, it returns the HTTP authorization
// header to inject (e.g. "Authorization: Bearer <token>" or
// "AUTHORIZATION: basic <base64>") and whether the OS credential helper must be
// suppressed (which avoids the launchd keychain-popup hang).
//
// The seam is INERT by default: when GitAuth is nil the manager runs git
// exactly as before — no env hardening, no URL rewriting. When set, each git
// invocation that touches a remote applies gitexec.HardenedEnv, and a clone of
// a URL carrying embedded userinfo clones the userinfo-stripped URL so the
// token never persists in .git/config (auth flows through the injected
// http.extraHeader instead).
//
// The returned header is scoped to the repoURL it was resolved for —
// `http.<repoURL>.extraHeader` — so it is offered ONLY to that remote. A
// resolver that ignores repoURL and returns one blanket token still gets that
// scoping; it does not get a credential that follows the process into every
// other git remote it or its children touch. Correspondingly, a header
// returned for a repoURL that is empty or not http(s) is dropped (and logged),
// because there is no request it could correctly authenticate.
//
// Returning an error aborts the provisioning attempt with that error wrapped.
// Returning ("", false, nil) is valid and means "no header, do not suppress" —
// equivalent to a no-op for that invocation.
type GitAuth func(ctx context.Context, repoURL string) (authHeader string, suppressHelper bool, err error)

// defaultRunner is the production CommandRunner; tests inject a stub.
func defaultRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	// nolint:gosec // G204: name is a hard-coded "git" binary; args are
	// constructed from validated ProvisionSpec fields at this layer.
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = runtimeenv.FilterRunnerOnly(cmd.Environ())
	return cmd.CombinedOutput()
}

// defaultEnvRunner is the production EnvCommandRunner; tests inject a stub.
func defaultEnvRunner(ctx context.Context, extraEnv []string, name string, args ...string) ([]byte, error) {
	// nolint:gosec // G204: name is a hard-coded "git" binary; args are
	// constructed from validated ProvisionSpec fields at this layer.
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(runtimeenv.FilterRunnerOnly(cmd.Environ()), runtimeenv.FilterRunnerOnly(extraEnv)...)
	return cmd.CombinedOutput()
}

// ProvisionResult is the per-session bookkeeping the manager records.
// Returned alongside the worktree path for callers that need both.
type ProvisionResult struct {
	// Path is the selected repository worktree path and harness CWD.
	Path string
	// WorkareaRoot is the session-owned lifecycle root. It equals Path only for
	// a retained legacy flat workarea.
	WorkareaRoot string
	// WorkareaID is generated for this acquisition and is never reused merely
	// because a later acquisition occupies the same filesystem path.
	WorkareaID string
	// AcquisitionID is the durable nested-generation cleanup authority.
	AcquisitionID string
	// Mode is exclusive for the owner and shared for a participant.
	Mode string
	// OwnerSessionID names the root lifecycle owner.
	OwnerSessionID string
	// CacheSeedID is correlation only; it never becomes session identity.
	CacheSeedID string
	// WriterQuiesced records the caller-side no-writer gate outcome for
	// this session (see RequireWriterQuiescence): true when the embedder
	// stopped the owning terminal/PTY generation and confirmed its reap
	// before lease settlement drove toward an archive-disposition
	// release. Carried into the archive spec at release time; false or
	// unset records an unquiesced capture without refusing it — the
	// provider's capture-stability check still fails closed on any
	// mid-capture mutation with the source retained.
	WriterQuiesced bool
	// Reentered reports that this Provision adopted an existing session
	// generation instead of materializing a fresh checkout: the working
	// tree already holds a prior attempt's commits. The runner uses it
	// to seed the rescue base from the generation's declared resolved
	// ref, so a failed re-entered session's teardown still preserves
	// work committed before the re-entry.
	Reentered bool
	// Repositories maps normalized declared names to their repository paths.
	// Legacy flat workareas contain only the selected repository when known.
	// Repositories that were skipped after a failed clone (see
	// SkippedRepositories) are absent here.
	Repositories map[string]string
	// SkippedRepositories names declared read-only context repositories
	// whose clone failed and were skipped with a warning. The session
	// proceeds without them; they are absent from Repositories and from
	// the durable declaration record. Empty for legacy flat workareas.
	SkippedRepositories []string
	// Strategy is the strategy that succeeded.
	Strategy CloneStrategy
	// ParentRepoPath is the parent clone used by StrategyWorktreeAdd. It is the
	// absolute form of the path the caller supplied; symlinks are not resolved,
	// so an embedder may compare it against its own input.
	ParentRepoPath string
	// Attempts is the number of attempts taken (1 on success first try).
	Attempts int
	// BaseRef is the ref refreshed before creating a session branch. These
	// fields are populated only for a single-repository StrategyWorktreeAdd
	// provision.
	BaseRef string
	// BaseSHA is the resolved tip of BaseRef after the refresh.
	BaseSHA string
	// BaseFetchDuration is how long refreshing BaseRef took. Concurrent
	// provisions of the same (parent, ref) share one fetch, so this describes
	// the coalesced fetch — which a concurrent caller may have performed, under
	// that caller's BaseFetchTimeout — rather than work done by this caller
	// alone.
	BaseFetchDuration time.Duration
	// BaseFetched reports whether the base refresh was performed successfully.
	// It is true for a caller that shared another caller's in-flight fetch.
	BaseFetched bool
	// ResumeWorkspace records how a resumed session's isolated worktree
	// resolved the predecessor's branch (verified remote tip, clean-base, or
	// no-branch). Nil for ordinary non-resumed sessions.
	ResumeWorkspace *conversation.WorkspaceOutcome
}

// Manager owns the lifecycle of per-session worktrees. The zero value
// is unusable; build via NewManager.
//
// Concurrency: the Manager serializes Provision/Teardown for the
// same session id but allows different sessions to run in parallel.
type Manager struct {
	parentDir               string
	logger                  *slog.Logger
	prober                  OwnershipProber
	runner                  CommandRunner
	customRunner            bool
	publicationCustomRunner bool
	publicationGitPath      string
	envRunner               EnvCommandRunner
	customEnvRunner         bool
	gitAuth                 GitAuth
	progressObserver        ProgressObserver
	baseFetchTimeout        time.Duration
	delay                   time.Duration
	credentialRetryDelays   []time.Duration
	leases                  *workarea.LeaseStore
	acquisitions            *workarea.AcquisitionStore
	seeds                   *workarea.SeedStore
	provisionHook           ProvisionHook
	preProvisionDelay       time.Duration
	archiveRoot             ArchiveRootFunc
	restoreSessionID        string
	authorityMu             sync.Mutex
	now                     func() time.Time
	lifecycleHook           func(string)

	mu           sync.Mutex
	sessions     map[string]*ProvisionResult
	sessionLocks map[string]*sync.Mutex
}

type parentWorktreeLock struct {
	mu   sync.RWMutex
	refs int
}

var parentWorktreeLocks = struct {
	sync.Mutex
	locks map[string]*parentWorktreeLock
}{locks: make(map[string]*parentWorktreeLock)}

type baseFetchFlight struct {
	done      chan struct{}
	info      baseFetchInfo
	err       error
	observers []ProgressObserver
}

var baseFetchFlights = struct {
	sync.Mutex
	flights map[string]*baseFetchFlight
}{flights: make(map[string]*baseFetchFlight)}

// ProvisionHook is a test/fault-injection seam at durable crash boundaries.
type ProvisionHook func(stage string, acquisition workarea.AcquisitionRecord) error

// ArchiveRootFunc captures one complete session-owned root before disposal.
// It returns the separately versioned committed-archive recovery reference
// when the provider commits one; a nil reference with a nil error preserves
// the legacy fire-and-forget commit.
type ArchiveRootFunc func(context.Context, ArchiveRootSpec) (*workarea.TerminalArchiveReference, error)

// ArchiveRootSpec is the provider-neutral whole-root archive input.
type ArchiveRootSpec struct {
	AcquisitionID string
	WorkareaID    string
	SessionID     string
	WorkareaRoot  string
	SelectedPath  string
	// TerminalResultID is the stable terminal result identity the committed
	// archive retains. Empty preserves the legacy commit without a reference.
	TerminalResultID string
	// Quiesced records that the caller stopped the owning terminal/PTY
	// generation and confirmed its reap before invoking the archive
	// provider — the ordinary-writer half of the writer-quiescence
	// boundary (terminal stop precedes publication disposition, lease
	// settlement, archive production, and source disposal; see the
	// boundary documented on the archive spec type). The manager sets
	// it on every leased archive-disposition release it drives; the
	// archive provider carries it into the committed manifest as
	// producer evidence. It never overrides the capture-stability
	// check: an escaped or external writer that mutates mid-capture
	// still fails closed with the source retained.
	Quiesced bool
}

// Options configures NewManager. ParentDir is required.
type Options struct {
	// ParentDir is the daemon-controlled directory under which
	// per-session worktrees are created. Required.
	ParentDir string
	// Logger overrides slog.Default().
	Logger *slog.Logger
	// OwnershipProber is invoked between retries; nil disables the
	// ownership check (useful for unit tests with no platform).
	OwnershipProber OwnershipProber
	// CommandRunner overrides the default exec.CommandContext runner. Used on
	// the inert path (no GitAuth) and for env-free git invocations.
	CommandRunner CommandRunner
	// EnvCommandRunner overrides the default env-aware runner. It is only
	// consulted when GitAuth is set; nil defaults to defaultEnvRunner. Tests
	// inject a recording stub to assert the hardened env reaches the
	// subprocess.
	EnvCommandRunner EnvCommandRunner
	// GitAuth, when non-nil, engages the credential-hardening seam: each git
	// invocation that touches a remote runs with gitexec.HardenedEnv applied,
	// and clones strip embedded userinfo from the URL. Nil leaves the manager
	// byte-identical to today (no env hardening, no URL rewriting).
	GitAuth GitAuth
	// RetryDelay overrides SpawnRetryDelay. Useful for tests.
	RetryDelay time.Duration
	// CredentialPropagationRetryDelays overrides the backoff between retries
	// when a remote rejects a clone or fetch as if the credential did not
	// exist yet. Nil keeps the production 2s/5s/10s schedule. The schedule
	// length is the retry count (one wait per retry after the initial
	// attempt). Useful for tests — pass e.g. three zero delays for fast
	// retries without changing the attempt count.
	CredentialPropagationRetryDelays []time.Duration
	// Now supplies the clock used by the durable terminal lease store.
	Now func() time.Time
	// LeaseStore overrides the crash-recoverable terminal lease store. Nil
	// creates one beside ParentDir.
	LeaseStore *workarea.LeaseStore
	// AcquisitionStore overrides the durable nested-generation authority.
	AcquisitionStore *workarea.AcquisitionStore
	// SeedStore overrides the reusable cache-seed authority.
	SeedStore *workarea.SeedStore
	// ProvisionHook injects deterministic crash boundaries in tests.
	ProvisionHook ProvisionHook
	// PreProvisionDelay, when positive, pauses Provision after session
	// validation and before any materialization, holding the passed context
	// so cancellation still aborts the wait. It is a test seam for liveness
	// timing: a test slows provisioning past a shortened stale window and
	// asserts the session keeps posting lock-refreshes while the clone is
	// still in flight. Production code leaves it zero (no pause).
	PreProvisionDelay time.Duration
	// ArchiveRoot must succeed before an archive disposition may release a root.
	ArchiveRoot ArchiveRootFunc
	// RestoreSessionID limits restart bookkeeping to one owner or participant.
	// Empty is the daemon-wide recovery view.
	RestoreSessionID string
	// LifecycleHook is a deterministic V16 seam inside the cross-process root transaction.
	LifecycleHook func(stage string)
	// BaseFetchTimeout bounds refreshing a base ref. Zero uses one minute.
	BaseFetchTimeout time.Duration
	// ProgressObserver receives real observed progress updates during git clone,
	// git fetch, and git worktree add. Nil keeps all git invocations identical.
	ProgressObserver ProgressObserver
}

// NewManager returns a Manager configured by opts.
func NewManager(opts Options) (*Manager, error) {
	if strings.TrimSpace(opts.ParentDir) == "" {
		return nil, ErrNoParentDir
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	runner := opts.CommandRunner
	if runner == nil {
		runner = defaultRunner
	}
	publicationGitPath, _ := exec.LookPath("git")
	if publicationGitPath != "" {
		if resolved, resolveErr := filepath.EvalSymlinks(publicationGitPath); resolveErr == nil {
			publicationGitPath = resolved
		}
	}
	envRunner := opts.EnvCommandRunner
	if envRunner == nil {
		envRunner = defaultEnvRunner
	}
	delay := opts.RetryDelay
	if delay == 0 {
		delay = SpawnRetryDelay
	}
	baseFetchTimeout := opts.BaseFetchTimeout
	if baseFetchTimeout == 0 {
		baseFetchTimeout = time.Minute
	}
	abs, err := filepath.Abs(opts.ParentDir)
	if err != nil {
		return nil, fmt.Errorf("runtime/worktree: resolve ParentDir: %w", err)
	}
	if err := os.MkdirAll(abs, 0o750); err != nil {
		return nil, fmt.Errorf("runtime/worktree: mkdir ParentDir: %w", err)
	}
	acquisitions := opts.AcquisitionStore
	if acquisitions == nil {
		acquisitions, _, err = workarea.OpenExistingAcquisitionStore(abs, opts.Now)
		if err != nil {
			return nil, fmt.Errorf("runtime/worktree: acquisition store: %w", err)
		}
	}
	// D7.7 recovery order is acquisition/quarantine journal, then leases,
	// then declarations (restoreReadyAcquisitions below). A lease must never
	// classify a root whose acquisition identity has not reconciled yet.
	leases := opts.LeaseStore
	if leases == nil {
		leases, err = workarea.NewLeaseStore(workarea.StoreOptions{
			Dir: filepath.Join(abs, ".terminal-leases"),
			Now: opts.Now,
		})
		if err != nil {
			return nil, fmt.Errorf("runtime/worktree: terminal lease store: %w", err)
		}
	}
	seeds := opts.SeedStore
	if seeds == nil {
		seeds, _, err = workarea.OpenExistingSeedStore(abs, opts.Now)
		if err != nil {
			return nil, fmt.Errorf("runtime/worktree: cache seed store: %w", err)
		}
	}
	manager := &Manager{
		parentDir:               abs,
		logger:                  logger,
		prober:                  opts.OwnershipProber,
		runner:                  runner,
		customRunner:            opts.CommandRunner != nil,
		publicationCustomRunner: opts.CommandRunner != nil,
		publicationGitPath:      publicationGitPath,
		envRunner:               envRunner,
		customEnvRunner:         opts.EnvCommandRunner != nil,
		gitAuth:                 opts.GitAuth,
		progressObserver:        opts.ProgressObserver,
		baseFetchTimeout:        baseFetchTimeout,
		delay:                   delay,
		credentialRetryDelays:   opts.CredentialPropagationRetryDelays,
		leases:                  leases,
		acquisitions:            acquisitions,
		seeds:                   seeds,
		provisionHook:           opts.ProvisionHook,
		preProvisionDelay:       opts.PreProvisionDelay,
		archiveRoot:             opts.ArchiveRoot,
		restoreSessionID:        opts.RestoreSessionID,
		now:                     opts.Now,
		lifecycleHook:           opts.LifecycleHook,
		sessions:                make(map[string]*ProvisionResult),
		sessionLocks:            make(map[string]*sync.Mutex),
	}
	if acquisitions != nil {
		if err := manager.restoreReadyAcquisitions(); err != nil {
			return nil, err
		}
	}
	return manager, nil
}

func (m *Manager) restoreReadyAcquisitions() error {
	records, err := m.acquisitions.ReadyRecords()
	if err != nil {
		return fmt.Errorf("runtime/worktree: restore acquisitions: %w", err)
	}
	for _, record := range records {
		declaration, err := m.authorizedDeclaration(record)
		if err != nil {
			return err
		}
		if !record.OwnerReleased && (m.restoreSessionID == "" || m.restoreSessionID == record.SessionID) {
			owner, err := provisionResultForSession(record, declaration, record.SessionID)
			if err != nil {
				return err
			}
			m.sessions[record.SessionID] = &owner
		}
		for _, participant := range record.Participants {
			if m.restoreSessionID != "" && m.restoreSessionID != participant.SessionID {
				continue
			}
			result, err := provisionResultForSession(record, declaration, participant.SessionID)
			if err != nil {
				return err
			}
			m.sessions[participant.SessionID] = &result
		}
	}
	return nil
}

func (m *Manager) authorizedDeclaration(record workarea.AcquisitionRecord) (workarea.DeclarationRecord, error) {
	authorized, err := m.acquisitions.AuthorizeRoot(record.AcquisitionID, workarea.RootPath(record.FinalRoot))
	if err != nil {
		return workarea.DeclarationRecord{}, err
	}
	root, err := workarea.OpenRootExact(workarea.RootPath(authorized.FinalRoot), authorized.RootIdentity)
	if err != nil {
		return workarea.DeclarationRecord{}, err
	}
	defer func() { _ = root.Close() }()
	declaration, err := workarea.ReadDeclarationRoot(root)
	if err != nil {
		return workarea.DeclarationRecord{}, err
	}
	if err := workarea.ValidateDeclaredRootHandle(root, declaration); err != nil {
		return workarea.DeclarationRecord{}, err
	}
	return declaration, nil
}

func provisionResultForSession(record workarea.AcquisitionRecord, declaration workarea.DeclarationRecord, sessionID string) (ProvisionResult, error) {
	paths := declarationRepositoryPaths(record.FinalRoot, declaration)
	selectedRepository := declaration.SelectedRepository
	mode := ModeExclusive
	if sessionID != record.SessionID {
		mode = ModeShared
		selectedRepository = ""
		for _, participant := range record.Participants {
			if participant.SessionID == sessionID {
				selectedRepository = participant.SelectedRepository
				break
			}
		}
		if selectedRepository == "" {
			return ProvisionResult{}, fmt.Errorf("runtime/worktree: session %q is not a durable participant", sessionID)
		}
	}
	selectedPath := paths[selectedRepository]
	if selectedPath == "" {
		return ProvisionResult{}, fmt.Errorf("runtime/worktree: restore session %q selected an undeclared repository", sessionID)
	}
	return ProvisionResult{
		Path: selectedPath, WorkareaRoot: record.FinalRoot, WorkareaID: record.WorkareaID,
		AcquisitionID: record.AcquisitionID, Mode: mode, OwnerSessionID: record.SessionID,
		CacheSeedID: record.CacheSeedID, Repositories: paths, SkippedRepositories: declaration.SkippedRepositoryNames(),
		Strategy: StrategyClone,
	}, nil
}

func (m *Manager) restoredSessionResult(sessionID string) (*ProvisionResult, bool, error) {
	m.authorityMu.Lock()
	acquisitions := m.acquisitions
	m.authorityMu.Unlock()
	if acquisitions == nil {
		return nil, false, nil
	}
	record, err := acquisitions.RecordForSessionID(sessionID)
	if errors.Is(err, workarea.ErrAcquisitionNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	// Only an archive-bound generation can appear after this already-running
	// manager removed its in-memory session. Ordinary ready generations remain
	// governed by normal admission ownership and are never silently adopted.
	if record.State != workarea.AcquisitionReady || record.ArchiveID == "" || record.ArchiveDigest == "" {
		return nil, false, nil
	}
	declaration, err := m.authorizedDeclaration(record)
	if err != nil {
		return nil, false, err
	}
	result, err := provisionResultForSession(record, declaration, sessionID)
	if err != nil {
		return nil, false, err
	}
	return &result, true, nil
}

// ParentDir returns the absolute path of the manager's parent
// directory.
func (m *Manager) ParentDir() string {
	return m.parentDir
}

// CacheSeedRecord returns the separate seed identity and physical charge.
func (m *Manager) CacheSeedRecord(seedID string) (workarea.SeedRecord, error) {
	seeds, err := m.seedStore()
	if err != nil {
		return workarea.SeedRecord{}, err
	}
	return seeds.Record(seedID)
}

// AcquisitionRecord returns the durable generation identities for one workarea.
func (m *Manager) AcquisitionRecord(workareaID string) (workarea.AcquisitionRecord, error) {
	acquisitions, err := m.acquisitionStore()
	if err != nil {
		return workarea.AcquisitionRecord{}, err
	}
	return acquisitions.RecordForWorkareaID(workareaID)
}

func (m *Manager) acquisitionStore() (*workarea.AcquisitionStore, error) {
	m.authorityMu.Lock()
	defer m.authorityMu.Unlock()
	if m.acquisitions != nil {
		return m.acquisitions, nil
	}
	store, err := workarea.NewAcquisitionStore(m.parentDir, m.now)
	if err != nil {
		return nil, err
	}
	m.acquisitions = store
	return store, nil
}

func (m *Manager) seedStore() (*workarea.SeedStore, error) {
	m.authorityMu.Lock()
	defer m.authorityMu.Unlock()
	if m.seeds != nil {
		return m.seeds, nil
	}
	store, err := workarea.NewSeedStore(m.parentDir, m.now)
	if err != nil {
		return nil, err
	}
	m.seeds = store
	return store, nil
}

// ProvisionSpec is one Provision call's input.
type ProvisionSpec struct {
	// SessionID is the platform session UUID — also the
	// worktree-directory leaf name.
	SessionID string
	// RepoURL is the git URL (or local path) to clone from. Required
	// for StrategyClone, forbidden for StrategyEmpty, and may be empty for
	// StrategyWorktreeAdd when ParentRepoPath is set.
	RepoURL string
	// Branch is the branch to check out. Empty falls back to the
	// remote default branch.
	Branch string
	// Strategy selects clone, worktree-add, or repository-free materialization.
	Strategy CloneStrategy
	// ParentRepoPath is the existing parent clone for
	// StrategyWorktreeAdd. Empty defaults to ParentDir/<repo-leaf>.
	ParentRepoPath string
	// LeafName overrides the directory name under ParentDir. Empty
	// defaults to SessionID.
	LeafName string
	// SourceRef is the requested legacy singular source ref. It is compared
	// byte-for-byte with the declaration's primary source when a versioned
	// declaration is present.
	SourceRef string
	// RepositoryDeclaration activates session-root-v1 only when the exact
	// bound executor capabilities below positively attest it. Nil preserves
	// the shipped flat layout byte-for-byte.
	RepositoryDeclaration *workarea.RepositoryDeclarationV1
	// ExecutorCapabilities is the exact claim-time attestation for this
	// provision. Absence is []/none and cannot activate session-root-v1.
	ExecutorCapabilities workarea.ExecutorWorkareaCapabilities
	// SparsePaths are relative repository paths materialized by git sparse
	// checkout. Empty keeps the existing full clone.
	SparsePaths []string
	// Mode is exclusive (default) or shared. Shared requires ParentWorkareaID.
	Mode string
	// ParentWorkareaID durably joins the exact owner root in shared mode.
	ParentWorkareaID string
	// RepositoryFilter lets a shared participant select another declared leaf.
	RepositoryFilter *workarea.RepositoryFilter
	// CacheSeedID records reusable seed provenance without reusing session identity.
	CacheSeedID string
	// BaseRef is the remote ref to refresh before creating a branch. Empty uses
	// Branch. For StrategyWorktreeAdd, ParentRepoPath must have an origin remote
	// whose fetch refspec publishes the requested branch.
	BaseRef string
	// RequireBranchBase opts into a verified refs/heads source for new-branch
	// work. It is an in-process contract, not a persisted/wire selector.
	// False preserves legacy generic ref/tag behavior.
	RequireBranchBase bool `json:"-"`
	// SkipBaseFetch explicitly preserves offline/test behaviour.
	SkipBaseFetch bool
	// PullRequest is the optional dispatched-pull-request record. When set,
	// StrategyClone fetches that pull request's head into the clone and proves
	// the fetched tip is the exact commit the dispatch recorded, before the
	// agent starts. Nil keeps every clone byte-identical to a manager that
	// never knew about pull requests. A multi-repository declaration takes
	// it only with CheckoutPullRequest; without that its per-repository
	// specs deliberately name no pull request.
	PullRequest *workarea.PullRequestV1
	// CheckoutPullRequest also checks out the fetched head, detached, so the
	// workarea starts at the dispatched commit instead of on its branch. With
	// a declaration, the head goes into the declared repository the record
	// names, and none of the others moves. A re-entered generation, a shared
	// joiner and a resumed branch keep the checkout they have. Not a wire
	// field: the caller decides it from the kind of work.
	CheckoutPullRequest bool `json:"-"`
	// ResumeWorkspace configures isolated worktree provisioning for a resumed
	// session: verifying the predecessor's pushed branch on the remote,
	// checking it out at its verified tip, or requiring an explicit clean-base
	// choice when the branch is absent. Nil preserves ordinary provisioning.
	ResumeWorkspace *ResumeWorkspaceSpec
	// OnProgress optionally overrides Options.ProgressObserver for this
	// Provision call. Not serialized.
	OnProgress ProgressObserver `json:"-"`
}

// Provision creates a worktree for the session, retrying up to
// MaxSpawnRetries times with SpawnRetryDelay between attempts. Before
// each retry, OwnershipProber (if set) is consulted; ownership lost
// short-circuits with ErrLostOwnership.
//
// Returns the worktree path on success.
func (m *Manager) Provision(ctx context.Context, spec ProvisionSpec) (string, error) {
	if err := validateRequiredBranchBase(spec); err != nil {
		return "", err
	}
	if err := validateResumeWorkspace(spec); err != nil {
		return "", err
	}
	if spec.SessionID == "" {
		return "", errors.New("runtime/worktree: SessionID required")
	}
	// Test seam: hold the provision open (cancellable) so a liveness
	// timing test can keep the session inside provisioning past a
	// shortened stale window. Runs before any materialization, so a
	// cancelled wait provisions nothing and leaves no residue.
	if m.preProvisionDelay > 0 {
		timer := time.NewTimer(m.preProvisionDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	unlock := m.lockSession(spec.SessionID)
	defer unlock()
	mode := spec.Mode
	if mode == "" {
		mode = ModeExclusive
	}
	m.mu.Lock()
	existing := m.sessions[spec.SessionID]
	m.mu.Unlock()
	if existing != nil {
		retained, err := m.retainedPath(existing.workareaRootOrPath())
		if err != nil {
			return "", fmt.Errorf("runtime/worktree: check terminal lease before re-entry: %w", err)
		}
		if retained {
			return "", fmt.Errorf("%w: %s", workarea.ErrWorkareaLeased, existing.workareaRootOrPath())
		}
		path, err := m.reenterProvision(spec, mode, *existing)
		if err != nil {
			return "", err
		}
		// Mark the adopted generation so the runner can seed its
		// rescue base from the declared resolved ref: HEAD already
		// holds the earlier attempt's commits.
		m.mu.Lock()
		if current := m.sessions[spec.SessionID]; current != nil {
			current.Reentered = true
		}
		m.mu.Unlock()
		return path, nil
	}
	if spec.RepositoryDeclaration != nil {
		restored, found, err := m.restoredSessionResult(spec.SessionID)
		if err != nil {
			return "", fmt.Errorf("runtime/worktree: resolve restored session generation: %w", err)
		}
		if found {
			retained, err := m.retainedPath(restored.workareaRootOrPath())
			if err != nil {
				return "", fmt.Errorf("runtime/worktree: check terminal lease before restored re-entry: %w", err)
			}
			if retained {
				return "", fmt.Errorf("%w: %s", workarea.ErrWorkareaLeased, restored.workareaRootOrPath())
			}
			path, err := m.reenterProvision(spec, mode, *restored)
			if err != nil {
				return "", err
			}
			// Mark the adopted generation so the runner can seed its
			// rescue base from the declared resolved ref: HEAD already
			// holds the earlier attempt's commits.
			restored.Reentered = true
			m.mu.Lock()
			m.sessions[spec.SessionID] = restored
			m.mu.Unlock()
			return path, nil
		}
	}
	if mode == ModeShared {
		return m.provisionShared(ctx, spec)
	}
	if mode != ModeExclusive {
		return "", fmt.Errorf("runtime/worktree: unsupported provision mode %q", mode)
	}
	if spec.ParentWorkareaID != "" || spec.RepositoryFilter != nil {
		return "", errors.New("runtime/worktree: parent workarea selection is valid only in shared mode")
	}
	parentRepoPath := spec.ParentRepoPath
	if parentRepoPath != "" {
		var err error
		parentRepoPath, err = filepath.Abs(parentRepoPath)
		if err != nil {
			return "", fmt.Errorf("runtime/worktree: resolve ParentRepoPath: %w", err)
		}
		// Deliberately NOT canonicalized here. Canonicalization is a lock-key
		// concern and belongs at the point every key is derived
		// (acquireParentWorktreeLock and the base-fetch flight key), so that two
		// spellings of one parent collapse onto one lock wherever they enter.
		// Resolving it here as well would leave that canonicalization
		// unfalsifiable and would silently change the spelling the caller sees
		// back in ProvisionResult.ParentRepoPath.
		spec.ParentRepoPath = parentRepoPath
	}
	leaf := spec.LeafName
	if leaf == "" {
		leaf = spec.SessionID
	}
	layout, declaration, err := m.provisionLayout(leaf, spec)
	if err != nil {
		return "", err
	}
	root := layout.Root.String()
	dst := layout.Repository.String()
	if filepath.Clean(root) == filepath.Clean(m.leases.Dir()) {
		return "", errors.New("runtime/worktree: destination conflicts with terminal lease state directory")
	}
	retained, err := m.retainedPath(root)
	if err != nil {
		return "", fmt.Errorf("runtime/worktree: check terminal lease before provision: %w", err)
	}
	if retained {
		return "", fmt.Errorf("%w: %s", workarea.ErrWorkareaLeased, root)
	}
	workareaID, err := workarea.NewWorkareaID()
	if err != nil {
		return "", err
	}

	resumePrep, resumeErr := m.prepareResumeWorkspace(ctx, parentRepoPath, spec)
	if resumeErr != nil {
		return "", resumeErr
	}
	if resumePrep != nil {
		if resumePrep.checkoutBranch != "" && spec.Strategy == StrategyClone {
			// Clone default/base first; finalizeResumeWorkspace fetches the
			// exact refs/heads/<branch> ref (immune to tag/branch collisions)
			// and checks out the verified commit SHA.
			spec.Branch = ""
		} else if resumePrep.cleanBase && spec.ResumeWorkspace != nil && spec.Branch == spec.ResumeWorkspace.PredecessorBranch {
			if spec.Strategy == StrategyWorktreeAdd {
				spec.Branch = "agent/" + spec.SessionID
			} else {
				spec.Branch = spec.BaseRef
			}
		}
	}

	var baseInfo baseFetchInfo
	if resumePrep != nil && resumePrep.checkoutBranch != "" && spec.Strategy == StrategyWorktreeAdd {
		if err := m.fetchParentResumeBranch(ctx, parentRepoPath, spec, resumePrep); err != nil {
			return "", err
		}
	} else {
		var fetchErr error
		baseInfo, fetchErr = m.refreshBase(ctx, parentRepoPath, spec)
		if fetchErr != nil {
			return "", fetchErr
		}
	}
	var branchBaseSHA string
	if spec.RequireBranchBase && spec.Strategy == StrategyWorktreeAdd {
		branchBaseSHA = baseInfo.SHA
	}
	var attempts int
	for attempt := 1; attempt <= MaxSpawnRetries; attempt++ {
		attempts = attempt
		// Probe ownership before any retry (skip on the very first
		// attempt — the platform claim already happened).
		if attempt > 1 && m.prober != nil {
			owned, probeErr := m.prober(ctx, spec.SessionID)
			if probeErr == nil && !owned {
				return "", fmt.Errorf("%w: session %s", ErrLostOwnership, spec.SessionID)
			}
			// probeErr is non-fatal — keep retrying.
			if probeErr != nil {
				m.logger.Warn("worktree ownership probe error",
					"sessionId", spec.SessionID, "err", probeErr)
			}
		}
		repositories, skipped, acquisition, err := m.provisionLayoutOnce(ctx, layout, declaration, workareaID, spec, branchBaseSHA, resumePrep)
		if err == nil {
			res := &ProvisionResult{
				Path: dst, WorkareaRoot: root, WorkareaID: workareaID,
				Mode: ModeExclusive, OwnerSessionID: spec.SessionID, CacheSeedID: spec.CacheSeedID,
				Repositories: repositories, SkippedRepositories: skipped, Strategy: spec.Strategy,
				ParentRepoPath: parentRepoPath, Attempts: attempts,
				BaseRef: baseInfo.Ref, BaseFetchDuration: baseInfo.Duration,
				BaseFetched: baseInfo.Fetched,
			}
			if resumePrep != nil {
				res.ResumeWorkspace = cloneWorkspaceOutcome(&resumePrep.outcome)
			}
			if acquisition.AcquisitionID != "" {
				res.AcquisitionID = acquisition.AcquisitionID
				res.WorkareaRoot = acquisition.FinalRoot
				res.WorkareaID = acquisition.WorkareaID
				res.CacheSeedID = acquisition.CacheSeedID
				res.Path = filepath.Join(acquisition.FinalRoot, acquisition.SelectedLeaf)
			}
			if baseInfo.Fetched {
				out, headErr := m.runGit(ctx, "", "-C", res.Path, "rev-parse", "HEAD")
				if headErr != nil {
					resolveErr := fmt.Errorf("%w %q: resolve created worktree tip: %w (%s)", ErrBaseFetch, baseInfo.Ref, headErr, strings.TrimSpace(string(out)))
					if cleanupErr := m.teardownResult(ctx, *res); cleanupErr != nil {
						return "", fmt.Errorf("%w; cleanup worktree: %w", resolveErr, cleanupErr)
					}
					return "", resolveErr
				}
				res.BaseSHA = strings.TrimSpace(string(out))
			} else if declaration == nil && spec.Strategy == StrategyClone && spec.BaseRef != "" {
				// Single-repository clone with an explicit base: the clone
				// already checked out the base branch (verified when
				// RequireBranchBase), so its initial HEAD is the
				// provision-time branch point. Record it without a fetch;
				// worktree-add (Fetched) and empty/repository-free (no
				// BaseRef) semantics are unchanged.
				res.BaseRef = spec.BaseRef
				out, headErr := m.runGit(ctx, "", "-C", res.Path, "rev-parse", "HEAD")
				if headErr != nil {
					resolveErr := fmt.Errorf("%w %q: resolve created worktree tip: %w (%s)", ErrBaseFetch, spec.BaseRef, headErr, strings.TrimSpace(string(out)))
					if cleanupErr := m.teardownResult(ctx, *res); cleanupErr != nil {
						return "", fmt.Errorf("%w; cleanup worktree: %w", resolveErr, cleanupErr)
					}
					return "", resolveErr
				}
				res.BaseSHA = strings.TrimSpace(string(out))
			}
			// After BaseSHA is read: that is the tip of the base branch, not
			// of the pull request.
			if declaration == nil && spec.Strategy == StrategyClone && spec.CheckoutPullRequest && spec.PullRequest != nil &&
				(resumePrep == nil || resumePrep.checkoutBranch == "") {
				if checkoutErr := m.checkoutPullRequestHead(ctx, res.Path, spec.PullRequest); checkoutErr != nil {
					if cleanupErr := m.teardownResult(ctx, *res); cleanupErr != nil {
						return "", fmt.Errorf("%w; cleanup worktree: %w", checkoutErr, cleanupErr)
					}
					return "", checkoutErr
				}
			}
			m.mu.Lock()
			m.sessions[spec.SessionID] = res
			m.mu.Unlock()
			m.excludeHarnessState(res.Path, spec.Strategy)
			m.logger.Debug("worktree provisioned",
				"sessionId", spec.SessionID, "path", res.Path, "workareaRoot", res.WorkareaRoot,
				"nested", layout.IsNested(),
				"strategy", spec.Strategy.String(), "attempts", attempt)
			return res.Path, nil
		}
		if errors.Is(err, ErrWorkareaRootOccupied) || isDeterministicResumeWorkspaceErr(err) {
			return "", err
		}
		// A fresh credential the remote has not recognized yet surfaces as a
		// deterministic-looking "not found" / "unauthorized" rejection, so it
		// must not ride the legacy retriable-error loop (which handles local
		// contention): the clone/fetch step already retried it with short
		// backoff. Unwrap it here so its original reason reaches the session.
		if errors.Is(err, ErrCredentialPropagation) {
			return "", err
		}
		if !isRetriable(err) {
			return "", err
		}
		// Cleanup may proceed only when no durable terminal lease retains the
		// exact destination. Lease-state read failures fail closed.
		if !layout.IsNested() {
			if cleanupErr := m.cleanupConflict(ctx, layout, spec); cleanupErr != nil {
				return "", cleanupErr
			}
		}
		if attempt == MaxSpawnRetries {
			return "", fmt.Errorf("runtime/worktree: provisioning failed after %d attempts: %w", attempt, err)
		}

		m.logger.Warn("worktree provision failed; retrying",
			"sessionId", spec.SessionID, "attempt", attempt,
			"max", MaxSpawnRetries, "err", err)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(m.delay):
		}
	}
	return "", fmt.Errorf("runtime/worktree: provisioning failed after %d attempts", attempts)
}

func (m *Manager) reenterProvision(spec ProvisionSpec, mode string, existing ProvisionResult) (string, error) {
	// A generation records only the seed it was actually provisioned from:
	// one that requested a seed it could not build records none, and is
	// still this request's generation.
	seedMatches := spec.CacheSeedID == existing.CacheSeedID || existing.CacheSeedID == ""
	if existing.AcquisitionID == "" || existing.Mode != mode || spec.RepositoryDeclaration == nil || !seedMatches {
		return "", fmt.Errorf("runtime/worktree: existing session generation does not match provision request")
	}
	normalized, err := spec.RepositoryDeclaration.Normalize()
	if err != nil {
		return "", err
	}
	if err := normalized.ValidatePrimarySource(workarea.RepositorySource{Repository: spec.RepoURL, Ref: spec.SourceRef}); err != nil {
		return "", err
	}
	if err := spec.ExecutorCapabilities.ValidateFor(normalized); err != nil {
		return "", err
	}
	if mode == ModeShared && !repositoryFiltersEqual(spec.RepositoryDeclaration.Select, spec.RepositoryFilter) {
		return "", fmt.Errorf("runtime/worktree: shared declaration and repository filter disagree")
	}
	if mode == ModeExclusive && (spec.RepositoryFilter != nil || spec.ParentWorkareaID != "") {
		return "", fmt.Errorf("runtime/worktree: exclusive re-entry cannot carry shared selection")
	}
	acquisitions, err := m.acquisitionStore()
	if err != nil {
		return "", err
	}
	record, err := acquisitions.RecordForWorkareaID(existing.WorkareaID)
	if err != nil {
		return "", err
	}
	if record.State != workarea.AcquisitionReady || record.AcquisitionID != existing.AcquisitionID || record.FinalRoot != existing.WorkareaRoot {
		return "", fmt.Errorf("runtime/worktree: existing session generation is not ready")
	}
	declaration, err := m.authorizedDeclaration(record)
	if err != nil {
		return "", err
	}
	if err := declarationMatchesNormalized(declaration, normalized); err != nil {
		return "", err
	}
	selected, err := declaration.ResolveOne(spec.RepositoryFilter)
	selectedLeaf := selected.Leaf
	if mode == ModeExclusive {
		selectedLeaf = normalized.Selected.Leaf
		err = nil
	} else if spec.ParentWorkareaID != record.WorkareaID {
		return "", fmt.Errorf("runtime/worktree: shared re-entry parent mismatch")
	}
	if err != nil {
		return "", err
	}
	if filepath.Clean(filepath.Join(record.FinalRoot, selectedLeaf)) != filepath.Clean(existing.Path) {
		return "", fmt.Errorf("runtime/worktree: existing selected repository mismatch")
	}
	return existing.Path, nil
}

func (m *Manager) provisionShared(ctx context.Context, spec ProvisionSpec) (string, error) {
	if spec.ParentWorkareaID == "" {
		return "", errors.New("runtime/worktree: shared mode requires ParentWorkareaID")
	}
	if spec.RepositoryDeclaration == nil {
		return "", errors.New("runtime/worktree: shared mode requires the versioned parent declaration")
	}
	normalized, err := spec.RepositoryDeclaration.Normalize()
	if err != nil {
		return "", err
	}
	if err := normalized.ValidatePrimarySource(workarea.RepositorySource{Repository: spec.RepoURL, Ref: spec.SourceRef}); err != nil {
		return "", err
	}
	if err := spec.ExecutorCapabilities.ValidateFor(normalized); err != nil {
		return "", err
	}
	if !repositoryFiltersEqual(spec.RepositoryDeclaration.Select, spec.RepositoryFilter) {
		return "", fmt.Errorf("runtime/worktree: shared declaration and repository filter disagree")
	}
	acquisitions, err := m.acquisitionStore()
	if err != nil {
		return "", err
	}
	var record workarea.AcquisitionRecord
	var paths map[string]string
	var skipped []string
	selectedPath := ""
	if err := acquisitions.WithRootTransaction(ctx, spec.ParentWorkareaID, func() error {
		var err error
		record, err = acquisitions.RecordForWorkareaID(spec.ParentWorkareaID)
		if err != nil {
			return err
		}
		if record.State != workarea.AcquisitionReady || record.OwnerReleased {
			return errors.New("runtime/worktree: shared parent is not available")
		}
		retained, err := m.retainedPath(record.FinalRoot)
		if err != nil {
			return fmt.Errorf("runtime/worktree: check shared parent lease: %w", err)
		}
		if retained {
			return fmt.Errorf("%w: %s", workarea.ErrWorkareaLeased, record.FinalRoot)
		}
		if m.lifecycleHook != nil {
			m.lifecycleHook("join-before-commit")
		}
		declaration, err := m.authorizedDeclaration(record)
		if err != nil {
			return err
		}
		if err := declarationMatchesNormalized(declaration, normalized); err != nil {
			return err
		}
		selected, err := declaration.ResolveOne(spec.RepositoryFilter)
		if err != nil {
			return err
		}
		if normalized.Selected.Name != selected.Name {
			return fmt.Errorf("runtime/worktree: shared declaration selection differs from durable filter resolution")
		}
		record, err = acquisitions.JoinShared(spec.ParentWorkareaID, spec.SessionID, selected.Name)
		if err != nil {
			return err
		}
		paths = declarationRepositoryPaths(record.FinalRoot, declaration)
		skipped = declaration.SkippedRepositoryNames()
		selectedPath = paths[selected.Name]
		if selectedPath == "" {
			return errors.New("runtime/worktree: shared selection did not resolve inside parent root")
		}
		return nil
	}); err != nil {
		return "", err
	}
	m.mu.Lock()
	m.sessions[spec.SessionID] = &ProvisionResult{
		Path: selectedPath, WorkareaRoot: record.FinalRoot, WorkareaID: record.WorkareaID,
		AcquisitionID: record.AcquisitionID, Mode: ModeShared, OwnerSessionID: record.SessionID,
		CacheSeedID: record.CacheSeedID, Repositories: paths, SkippedRepositories: skipped, Strategy: StrategyClone, Attempts: 1,
	}
	m.mu.Unlock()
	m.excludeHarnessState(selectedPath, StrategyClone)
	m.logger.Debug("shared workarea participant joined", "sessionId", spec.SessionID, "ownerSessionId", record.SessionID, "workareaRoot", record.FinalRoot)
	return selectedPath, nil
}

// declarationMatchesNormalized proves a durable record describes exactly the
// bound declaration: every declared repository is either carried by the
// record with the same projection, or recorded in its skipped set with the
// same projection (a read-only context repository whose clone failed at
// provisioning). Nothing else may be missing, and nothing may be extra: a root
// that never had a repository, or one whose skipped entry describes some
// other repository, does not match.
func declarationMatchesNormalized(record workarea.DeclarationRecord, normalized workarea.NormalizedDeclaration) error {
	mismatch := errors.New("runtime/worktree: shared parent declaration does not match the bound carrier")
	if record.Protocol != normalized.Protocol || len(record.Repositories)+len(record.SkippedRepositories) != len(normalized.Repositories) {
		return mismatch
	}
	byName := make(map[string]workarea.NormalizedRepository, len(normalized.Repositories))
	for _, repository := range normalized.Repositories {
		byName[repository.Name] = repository
	}
	accounted := make(map[string]struct{}, len(normalized.Repositories))
	account := func(recorded workarea.DeclarationRepositoryRecord) bool {
		bound, ok := byName[recorded.Name]
		if !ok || !declarationRepositoryMatches(bound, recorded) {
			return false
		}
		if _, twice := accounted[recorded.Name]; twice {
			return false
		}
		accounted[recorded.Name] = struct{}{}
		return true
	}
	for _, repository := range record.Repositories {
		if !account(repository) {
			return mismatch
		}
	}
	for _, repository := range record.SkippedRepositories {
		if repository.Role != workarea.RepositoryRoleContext || repository.Authority != workarea.RepositoryReadOnly || !account(repository) {
			return mismatch
		}
	}
	return nil
}

// declarationRepositoryMatches reports whether a recorded repository is the
// secret-free projection of the bound one.
func declarationRepositoryMatches(bound workarea.NormalizedRepository, recorded workarea.DeclarationRepositoryRecord) bool {
	sourceDigest, err := workarea.RepositorySourceDigest(bound.Source.Repository)
	return err == nil && bound.Leaf == recorded.Leaf && bound.Role == recorded.Role && bound.Authority == recorded.Authority &&
		bound.Source.Ref == recorded.RequestedRef && sourceDigest == recorded.SourceDigest && slices.Equal(bound.Source.Paths, recorded.SparsePaths)
}

func repositoryFiltersEqual(left, right *workarea.RepositoryFilter) bool {
	effective := func(filter *workarea.RepositoryFilter) workarea.RepositoryFilter {
		if filter == nil {
			return workarea.RepositoryFilter{Kind: workarea.RepositoryFilterPrimary}
		}
		return *filter
	}
	return effective(left) == effective(right)
}

func declarationRepositoryPaths(root string, declaration workarea.DeclarationRecord) map[string]string {
	paths := make(map[string]string, len(declaration.Repositories))
	for _, repository := range declaration.Repositories {
		paths[repository.Name] = filepath.Join(root, repository.Leaf)
	}
	return paths
}

// Teardown removes the session-owned root and every declared leaf. An active or
// release-pending terminal lease retains that exact root. Unknown sessions are
// idempotent no-ops.
func (m *Manager) Teardown(ctx context.Context, sessionID string) error {
	unlock := m.lockSession(sessionID)
	defer unlock()

	m.mu.Lock()
	res, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok {
		return nil
	}
	if res.AcquisitionID != "" {
		acquisitions, err := m.acquisitionStore()
		if err != nil {
			return err
		}
		return acquisitions.WithRootTransaction(ctx, res.WorkareaID, func() error {
			retained, err := m.requestReleasePath(ctx, res.workareaRootOrPath())
			if err != nil {
				return fmt.Errorf("runtime/worktree: check terminal lease before teardown: %w", err)
			}
			if retained {
				return nil
			}
			if m.lifecycleHook != nil {
				m.lifecycleHook("teardown-before-disposition")
			}
			return m.releaseNestedSessionLocked(acquisitions, *res, sessionID)
		})
	}
	retained, err := m.requestReleasePath(ctx, res.workareaRootOrPath())
	if err != nil {
		return fmt.Errorf("runtime/worktree: check terminal lease before teardown: %w", err)
	}
	if retained {
		// The lease store durably recorded ReleaseRequested. The exact leaf stays
		// owned by this session until acknowledgement or expiry drives the same
		// teardown through the release callback.
		return nil
	}
	if err := m.teardownResult(ctx, *res); err != nil {
		return err
	}
	m.mu.Lock()
	if m.sessions[sessionID] == res {
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()
	return nil
}

func (m *Manager) releaseNestedSessionLocked(acquisitions *workarea.AcquisitionStore, res ProvisionResult, sessionID string) error {
	releaseRoot := false
	var err error
	if res.Mode == ModeShared {
		releaseRoot, err = acquisitions.LeaveShared(res.WorkareaID, sessionID)
	} else {
		releaseRoot, err = acquisitions.RequestOwnerRelease(res.WorkareaID)
	}
	if err != nil {
		return err
	}
	if releaseRoot {
		if err := acquisitions.RemovePublishedRoot(res.AcquisitionID); err != nil {
			return err
		}
		m.forgetSessionsAtRoot(res.WorkareaRoot)
		return nil
	}
	m.mu.Lock()
	if current := m.sessions[sessionID]; current != nil && current.AcquisitionID == res.AcquisitionID {
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()
	return nil
}

// AcquireTerminalLease persists a provider-neutral lease for a workarea already
// owned by the session. WorkareaID is an opaque acquisition-scoped identity; the
// exact local path remains only in durable local state.
func (m *Manager) AcquireTerminalLease(ctx context.Context, spec workarea.AcquireSpec) (*workarea.TerminalLease, error) {
	unlock := m.lockSession(spec.SessionID)
	defer unlock()
	return m.acquireTerminalLeaseLocked(ctx, spec)
}

func (m *Manager) acquireTerminalLeaseLocked(ctx context.Context, spec workarea.AcquireSpec) (*workarea.TerminalLease, error) {
	m.mu.Lock()
	res := m.sessions[spec.SessionID]
	m.mu.Unlock()
	if res == nil {
		return nil, fmt.Errorf("%w: %s", ErrUnknownSession, spec.SessionID)
	}
	if spec.WorkareaPath == "" {
		spec.WorkareaPath = res.workareaRootOrPath()
	}
	if spec.WorkareaID == "" {
		spec.WorkareaID = res.WorkareaID
	}
	if spec.WorkareaPath != res.workareaRootOrPath() || spec.WorkareaID != res.WorkareaID {
		return nil, fmt.Errorf("%w: terminal lease must retain the manager-owned workarea", workarea.ErrLeaseConflict)
	}
	metadata := make(map[string]string, len(spec.ReleaseMetadata)+3)
	for key, value := range spec.ReleaseMetadata {
		metadata[key] = value
	}
	metadata["strategy"] = strconv.Itoa(int(res.Strategy))
	// Snapshot the caller-side no-writer gate outcome into the durable
	// lease: the release may run later, in another process or after a
	// restart, on a manager that never supervised the terminal
	// generation. The in-memory session flag alone would not survive
	// that handoff, leaving every daemon-reaper release unquiesced
	// even when the embedder proved the ordinary writers gone before
	// settlement. The lease record is the durable bridge: release
	// carries quiescence when it was recorded here OR when the lease
	// says it was (see leaseWriterQuiesced). Absence reads as
	// unquiesced evidence, never as a refusal.
	if m.writerQuiesced(spec.SessionID) {
		metadata["writerQuiesced"] = "true"
	}
	if res.AcquisitionID != "" {
		metadata["acquisitionID"] = res.AcquisitionID
		metadata["ownerSessionID"] = res.OwnerSessionID
		metadata["cacheSeedID"] = res.CacheSeedID
	}
	if res.Path != res.workareaRootOrPath() {
		metadata["repositoryWorktreePath"] = res.Path
	}
	if spec.ReleaseDisposition == "" {
		spec.ReleaseDisposition = "destroy"
	}
	if res.ParentRepoPath != "" {
		metadata["parentRepoPath"] = res.ParentRepoPath
	}
	spec.ReleaseMetadata = metadata
	if res.AcquisitionID != "" {
		acquisitions, err := m.acquisitionStore()
		if err != nil {
			return nil, err
		}
		var lease *workarea.TerminalLease
		if err := acquisitions.WithRootTransaction(ctx, res.WorkareaID, func() error {
			record, err := acquisitions.RecordForWorkareaID(res.WorkareaID)
			if err != nil {
				return err
			}
			if record.State != workarea.AcquisitionReady || res.Mode != ModeExclusive || record.OwnerReleased || len(record.Participants) != 0 {
				return fmt.Errorf("%w: a shared root cannot enter a terminal lease", workarea.ErrLeaseConflict)
			}
			if _, err := acquisitions.AuthorizeRoot(record.AcquisitionID, workarea.RootPath(record.FinalRoot)); err != nil {
				return err
			}
			if m.lifecycleHook != nil {
				m.lifecycleHook("lease-before-commit")
			}
			lease, err = m.leases.Acquire(ctx, spec)
			return err
		}); err != nil {
			return nil, err
		}
		return lease, nil
	}
	return m.leases.Acquire(ctx, spec)
}

// RenewTerminalLease extends a lease under the same bounded identity.
func (m *Manager) RenewTerminalLease(ctx context.Context, renewal workarea.RenewSpec) (*workarea.TerminalLease, error) {
	return m.leases.Renew(ctx, renewal)
}

// TerminalLease returns one durable local lease by its opaque id.
func (m *Manager) TerminalLease(leaseID string) (*workarea.TerminalLease, error) {
	return m.leases.Get(leaseID)
}

// CommittedArchiveReference resolves the separately versioned recovery
// reference for a lease whose archive disposition already committed. It
// returns (nil, nil) when the archive provider has not committed an archive
// for the lease's workarea yet, so callers emit no reference rather than a
// predicted one. A committed archive whose manifest disagrees on identity or
// digest is refused with an error.
func (m *Manager) CommittedArchiveReference(ctx context.Context, lease workarea.TerminalLease) (*workarea.TerminalArchiveReference, error) {
	if m.archiveRoot == nil || lease.ReleaseDisposition != "archive" {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// The commit path is idempotent on the committed bytes: re-committing
	// the already-committed archive re-reads its manifest and tree and
	// returns the same reference, or refuses on conflict. It never
	// synthesizes a digest for bytes that were not read back.
	repositoryPath := lease.ReleaseMetadata["repositoryWorktreePath"]
	if repositoryPath == "" {
		repositoryPath = lease.WorkareaPath
	}
	return m.archiveRoot(ctx, ArchiveRootSpec{
		AcquisitionID: lease.ReleaseMetadata["acquisitionID"], WorkareaID: lease.WorkareaID,
		SessionID: lease.SessionID, WorkareaRoot: lease.WorkareaPath,
		SelectedPath: repositoryPath, TerminalResultID: lease.TerminalResultID, Quiesced: m.leaseWriterQuiesced(lease),
	})
}

// ClaimTerminalLeaseExecution durably binds one invocation/claim pair as the
// exclusive workarea-backed verifier for a lease and returns the committed
// transaction clock sample as claimNowMs operation metadata.
func (m *Manager) ClaimTerminalLeaseExecution(ctx context.Context, claim workarea.ExecutionClaimSpec) (*workarea.ExecutionClaimResult, error) {
	return m.leases.ClaimExecution(ctx, claim)
}

// SaveTerminalStatus persists the immutable complete terminal-status body using
// a compare-and-set against the authoritative lease expiry.
func (m *Manager) SaveTerminalStatus(ctx context.Context, spec workarea.TerminalStatusSaveSpec) (*workarea.TerminalLease, error) {
	return m.leases.SaveTerminalStatus(ctx, spec)
}

// RecordArchiveReference durably binds the committed-archive recovery reference
// to its lease. Exact duplicate delivery is idempotent; conflicting
// identity/digest is refused.
func (m *Manager) RecordArchiveReference(ctx context.Context, leaseID string, reference workarea.TerminalArchiveReference) (*workarea.TerminalLease, error) {
	return m.leases.RecordArchiveReference(ctx, leaseID, reference)
}

// RegisterTerminalReceiver implements the documented terminal-workarea contract.
func (m *Manager) RegisterTerminalReceiver(receiverKey, endpoint string) error {
	return m.leases.RegisterReceiver(receiverKey, endpoint)
}

// TerminalStatusHTTPSender implements the documented terminal-workarea contract.
func (m *Manager) TerminalStatusHTTPSender(client *http.Client, auth workarea.ReceiverAuthorizationResolver) workarea.TerminalStatusSender {
	return m.leases.TerminalStatusHTTPSender(client, auth)
}

// MarkTerminalStatusDelivered records transport acceptance without granting
// acknowledgement-path release authority.
func (m *Manager) MarkTerminalStatusDelivered(ctx context.Context, leaseID, sessionID, terminalResultID, workareaID string) (*workarea.TerminalLease, error) {
	return m.leases.MarkTerminalStatusDelivered(ctx, leaseID, sessionID, terminalResultID, workareaID)
}

// ReplayTerminalResults performs one bounded durable outbox recovery pass.
func (m *Manager) ReplayTerminalResults(ctx context.Context, batch int, attemptTimeout time.Duration, sender workarea.TerminalStatusSender) (int, error) {
	return m.leases.ReplayTerminalResults(ctx, batch, attemptTimeout, sender)
}

// RunTerminalResultReplayer runs durable terminal status recovery until ctx is
// cancelled. The sender must resolve the stored receiver key on every attempt.
func (m *Manager) RunTerminalResultReplayer(ctx context.Context, opts workarea.TerminalResultReplayOptions, sender workarea.TerminalStatusSender) {
	m.leases.RunTerminalResultReplayer(ctx, opts, sender)
}

// SaveStandaloneTerminalOutbox persists one lease-independent terminal-status
// record keyed by (session, attempt) before the first send. The first writer
// wins: the runner's terminal record and the worker_exited_without_result
// fallback never both exist.
func (m *Manager) SaveStandaloneTerminalOutbox(ctx context.Context, spec workarea.StandaloneOutboxSaveSpec) (string, error) {
	return m.leases.SaveStandaloneOutbox(ctx, spec)
}

// MarkStandaloneTerminalOutboxDelivered records receiver transport acceptance
// for one (session, attempt) without granting acknowledgement-path release
// authority.
func (m *Manager) MarkStandaloneTerminalOutboxDelivered(ctx context.Context, sessionID string, attempt uint64) error {
	_, err := m.leases.MarkStandaloneOutboxDelivered(ctx, sessionID, attempt)
	return err
}

// LoadStandaloneTerminalOutbox returns the lease-independent record for one
// (session, attempt), or the workarea terminal-status-not-found error when no
// writer has persisted it yet.
func (m *Manager) LoadStandaloneTerminalOutbox(ctx context.Context, sessionID string, attempt uint64) (*workarea.StandaloneOutboxRecord, error) {
	return m.leases.LoadStandaloneOutbox(ctx, sessionID, attempt)
}

// ReplayStandaloneTerminalOutbox performs one bounded recovery pass over the
// records that have no terminal workarea lease.
func (m *Manager) ReplayStandaloneTerminalOutbox(ctx context.Context, batch int, attemptTimeout time.Duration, sender workarea.TerminalStatusSender) (int, error) {
	return m.leases.ReplayStandaloneOutbox(ctx, batch, attemptTimeout, sender)
}

// RunStandaloneOutboxReplayer runs lease-independent terminal status recovery
// until ctx is cancelled. Pair it with RunTerminalResultReplayer: that loop
// drains lease-bound records, this one drains the records that have no lease.
func (m *Manager) RunStandaloneOutboxReplayer(ctx context.Context, opts workarea.TerminalResultReplayOptions, sender workarea.TerminalStatusSender) {
	m.leases.RunStandaloneOutboxReplayer(ctx, opts, sender)
}

// AcknowledgeTerminalResult atomically stores the exact acknowledgement outcome
// and active -> release-pending transition. Provider disposition remains a
// separate at-least-once reaper operation.
func (m *Manager) AcknowledgeTerminalResult(ctx context.Context, ack workarea.TerminalResultAcknowledgement) (*workarea.TerminalAcknowledgementOutcome, error) {
	unlock := m.lockSession(ack.SessionID)
	defer unlock()
	return m.leases.Acknowledge(ctx, ack)
}

// ReapExpiredTerminalLeases performs one bounded reaper pass. Failures stay
// release-pending and unavailable for a later pass.
func (m *Manager) ReapExpiredTerminalLeases(ctx context.Context, batch int, attemptTimeout time.Duration) (int, error) {
	return m.leases.ReapExpired(ctx, batch, attemptTimeout, m.releaseLeasedWorkarea)
}

// RunTerminalLeaseReaper runs the bounded durable reaper until ctx is
// cancelled. Embedders should start one for the daemon lifetime.
func (m *Manager) RunTerminalLeaseReaper(ctx context.Context, opts workarea.ReaperOptions) {
	m.leases.RunReaper(ctx, opts, m.releaseLeasedWorkarea)
}

// CleanupTerminalQuarantines destroys quarantined leaves only; it never applies
// an ordinary return-to-pool or archive disposition.
func (m *Manager) CleanupTerminalQuarantines(ctx context.Context, opts workarea.SchedulerOptions) (int, error) {
	return m.leases.CleanupQuarantines(ctx, opts, func(cleanupCtx context.Context, item workarea.TerminalWorkareaQuarantine) error {
		declaration, declarationErr := workarea.ReadDeclaration(workarea.RootPath(item.WorkareaPath))
		if declarationErr == nil {
			if declaration.AcquisitionID == "" {
				return errors.New("runtime/worktree: declared quarantine root has no acquisition cleanup authority")
			}
			acquisitions, err := m.acquisitionStore()
			if err != nil {
				return err
			}
			return acquisitions.WithRootTransaction(cleanupCtx, declaration.WorkareaID, func() error {
				if _, err := acquisitions.AuthorizeRoot(declaration.AcquisitionID, workarea.RootPath(item.WorkareaPath)); err != nil {
					return err
				}
				return acquisitions.RemovePublishedRoot(declaration.AcquisitionID)
			})
		}
		return fmt.Errorf("runtime/worktree: quarantine root ownership is unproved; deletion refused: %w", declarationErr)
	})
}

func (m *Manager) releaseLeasedWorkarea(ctx context.Context, lease workarea.TerminalLease) error {
	// The lease store persists release-pending before invoking this callback and
	// does not hold its per-result/workarea locks during provider disposition.
	// Avoid the manager's session lock so independent teardown can proceed while
	// durable lease state keeps this exact path unavailable.
	if lease.ReleaseMetadata["acquisitionID"] == "" {
		return m.releaseLeasedWorkareaUnlocked(ctx, lease)
	}
	acquisitions, err := m.acquisitionStore()
	if err != nil {
		return err
	}
	return acquisitions.WithRootTransaction(ctx, lease.WorkareaID, func() error {
		return m.releaseLeasedWorkareaUnlocked(ctx, lease)
	})
}

func (m *Manager) releaseLeasedWorkareaUnlocked(ctx context.Context, lease workarea.TerminalLease) error {
	// A session move needs the source even after lease acknowledgement.
	// End the lease without disposing of the workarea.
	if lease.ReleaseDisposition == "pause" {
		return nil
	}
	repositoryPath := lease.ReleaseMetadata["repositoryWorktreePath"]
	if repositoryPath == "" {
		repositoryPath = lease.WorkareaPath
	}
	res := ProvisionResult{
		Path: repositoryPath, WorkareaRoot: lease.WorkareaPath, WorkareaID: lease.WorkareaID,
		AcquisitionID: lease.ReleaseMetadata["acquisitionID"], OwnerSessionID: lease.ReleaseMetadata["ownerSessionID"],
		CacheSeedID: lease.ReleaseMetadata["cacheSeedID"], Mode: ModeExclusive,
	}
	if lease.ReleaseDisposition == "archive" {
		if m.archiveRoot == nil {
			return errors.New("runtime/worktree: archive disposition has no whole-root archive provider")
		}
		// Writer-quiescence boundary, archive-production step: the
		// leased release runs only after the owning terminal/PTY
		// generation was stopped and its reap confirmed upstream of
		// lease settlement, so the ordinary owned writers are gone
		// before this capture runs. The release callback carries
		// that evidence into the archive manifest (Quiesced) while
		// the provider's own capture-stability check still fails
		// closed on any escaped or external writer that mutates
		// mid-capture — retaining the source through the existing
		// release-pending retry instead of publishing a
		// mixed-generation archive or deleting the only complete
		// copy. Disposal below runs only after the archive commits.
		// Quiesced carries the caller-side no-writer gate outcome
		// recorded via RequireWriterQuiescence (false when the caller
		// could not prove the ordinary writers gone, e.g. a restart
		// path reaping an unsupervised generation); the stability
		// check fails closed either way.
		reference, err := m.archiveRoot(ctx, ArchiveRootSpec{
			AcquisitionID: res.AcquisitionID, WorkareaID: lease.WorkareaID, SessionID: lease.SessionID,
			WorkareaRoot: lease.WorkareaPath, SelectedPath: repositoryPath,
			TerminalResultID: lease.TerminalResultID, Quiesced: m.leaseWriterQuiesced(lease),
		})
		if err != nil {
			return fmt.Errorf("runtime/worktree: archive whole workarea root: %w", err)
		}
		// The archive provider returns the reference only after the archive
		// bytes and manifest commit and are independently re-read. Recording
		// it on the lease before teardown makes the lease record the durable
		// lifecycle-state binding recovery clients replay. A provider that
		// commits without a reference (legacy fire-and-forget) records
		// nothing; teardown still proceeds.
		if reference != nil {
			if _, err := m.leases.RecordArchiveReference(ctx, lease.LeaseID, *reference); err != nil {
				return fmt.Errorf("runtime/worktree: record committed archive reference: %w", err)
			}
		}
	}
	if lease.ReleaseDisposition != "destroy" && lease.ReleaseDisposition != "archive" && lease.ReleaseDisposition != "return-to-pool" {
		return fmt.Errorf("runtime/worktree: unsupported leased release disposition %q", lease.ReleaseDisposition)
	}
	strategyValue, err := strconv.Atoi(lease.ReleaseMetadata["strategy"])
	if err != nil {
		return fmt.Errorf("runtime/worktree: decode leased release strategy: %w", err)
	}
	res.Strategy = CloneStrategy(strategyValue)
	res.ParentRepoPath = lease.ReleaseMetadata["parentRepoPath"]
	if err := m.teardownResult(ctx, res); err != nil {
		return err
	}
	m.forgetSessionAtRoot(lease.SessionID, lease.WorkareaPath)
	return nil
}

func (m *Manager) forgetSessionAtRoot(sessionID, root string) {
	m.mu.Lock()
	if current := m.sessions[sessionID]; current != nil && current.workareaRootOrPath() == root {
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()
}

func (m *Manager) forgetSessionsAtRoot(root string) {
	m.mu.Lock()
	for sessionID, current := range m.sessions {
		if current != nil && current.workareaRootOrPath() == root {
			delete(m.sessions, sessionID)
		}
	}
	m.mu.Unlock()
}

func (m *Manager) teardownResult(ctx context.Context, res ProvisionResult) error {
	if res.AcquisitionID != "" {
		acquisitions, err := m.acquisitionStore()
		if err != nil {
			return err
		}
		return acquisitions.RemovePublishedRoot(res.AcquisitionID)
	}
	if filepath.Clean(res.workareaRootOrPath()) != filepath.Clean(res.Path) {
		return errors.New("runtime/worktree: nested root has no acquisition cleanup authority")
	}
	if res.Strategy == StrategyWorktreeAdd && res.ParentRepoPath != "" {
		worktreeUnlock := acquireParentWorktreeLock(res.ParentRepoPath)
		defer worktreeUnlock()
		out, err := m.runGit(ctx, "", "-C", res.ParentRepoPath, "worktree", "remove", "--force", res.Path)
		if err != nil {
			removed, verifyErr := m.worktreeAlreadyRemoved(ctx, res.ParentRepoPath, res.Path)
			if verifyErr != nil {
				return fmt.Errorf("runtime/worktree: git worktree remove %q: %w (%s); verify prior removal: %v", res.Path, err, strings.TrimSpace(string(out)), verifyErr)
			}
			if !removed {
				return fmt.Errorf("runtime/worktree: git worktree remove %q: %w (%s)", res.Path, err, strings.TrimSpace(string(out)))
			}
		}
	}
	root := res.workareaRootOrPath()
	if err := os.RemoveAll(root); err != nil {
		return fmt.Errorf("runtime/worktree: remove %q: %w", root, err)
	}
	return nil
}

// worktreeAlreadyRemoved closes the release-pending crash window: a repeated
// worktree removal is successful only when the exact leaf is absent from both
// the filesystem and the parent repository's authoritative worktree registry.
func (m *Manager) worktreeAlreadyRemoved(ctx context.Context, parentRepoPath, path string) (bool, error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("stat worktree path: %w", err)
	}
	out, err := m.runGit(ctx, "", "-C", parentRepoPath, "worktree", "list", "--porcelain")
	if err != nil {
		return false, fmt.Errorf("git worktree list: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	wanted, err := filepath.Abs(path)
	if err != nil {
		return false, fmt.Errorf("resolve worktree path: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		const prefix = "worktree "
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		listed, resolveErr := filepath.Abs(strings.TrimSpace(strings.TrimPrefix(line, prefix)))
		if resolveErr != nil {
			return false, fmt.Errorf("resolve registered worktree path: %w", resolveErr)
		}
		if filepath.Clean(listed) == filepath.Clean(wanted) {
			return false, nil
		}
	}
	return true, nil
}

// excludeHarnessState keeps every checkout-resident harness state directory
// (runtime/harnessstate) out of `git status` for a workarea this manager just
// materialized. A session that sees its own live state reported as untracked
// junk is one `rm -rf` away from stranding itself — that is not hypothetical,
// it happened on 2026-08-29.
//
// Best-effort by design, and logged rather than returned: a workarea whose
// exclude file could not be written is noisier, not broken, and failing a
// provision over git hygiene would turn a cosmetic problem into a lost
// session. A non-git workarea is a silent no-op inside the helper.
func (m *Manager) excludeHarnessState(path string, strategy CloneStrategy) {
	if path == "" {
		return
	}
	// A repository-free workarea has no version control by construction, and
	// the runner's repository-free contract is that such a session invokes NO
	// git at all — a marker-based test enforces exactly that. There is nothing
	// to exclude and nothing to ask.
	if strategy == StrategyEmpty {
		return
	}
	if err := harnessstate.EnsureExcluded(path); err != nil {
		m.logger.Warn("could not exclude harness state from git status",
			"path", path, "err", err)
	}
}

// Path returns the worktree path for a previously-provisioned session.
// Returns ErrUnknownSession when the session id is not tracked.
func (m *Manager) Path(sessionID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	res, ok := m.sessions[sessionID]
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrUnknownSession, sessionID)
	}
	return res.Path, nil
}

// Layout returns the distinct lifecycle root and selected repository CWD.
func (m *Manager) Layout(sessionID string) (workarea.Layout, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	res, ok := m.sessions[sessionID]
	if !ok {
		return workarea.Layout{}, fmt.Errorf("%w: %s", ErrUnknownSession, sessionID)
	}
	return workarea.Layout{Root: workarea.RootPath(res.workareaRootOrPath()), Repository: workarea.RepositoryPath(res.Path)}, nil
}

// RepositoryPaths returns a copy of the declaration name -> path map.
func (m *Manager) RepositoryPaths(sessionID string) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	res, ok := m.sessions[sessionID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownSession, sessionID)
	}
	paths := make(map[string]string, len(res.Repositories))
	for name, repositoryPath := range res.Repositories {
		paths[name] = repositoryPath
	}
	return paths, nil
}

// Result returns a copy of the provisioning receipt for sessionID.
func (m *Manager) Result(sessionID string) (ProvisionResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	res, ok := m.sessions[sessionID]
	if !ok {
		return ProvisionResult{}, fmt.Errorf("%w: %s", ErrUnknownSession, sessionID)
	}
	out := *res
	out.Repositories = make(map[string]string, len(res.Repositories))
	for name, path := range res.Repositories {
		out.Repositories[name] = path
	}
	out.SkippedRepositories = append([]string(nil), res.SkippedRepositories...)
	out.ResumeWorkspace = cloneWorkspaceOutcome(res.ResumeWorkspace)
	return out, nil
}

// SkippedRepositories names declared read-only context repositories whose
// clone failed and were skipped with a warning. Empty when the provision
// materialized every declared repository (or used the legacy flat layout).
func (m *Manager) SkippedRepositories(sessionID string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	res, ok := m.sessions[sessionID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownSession, sessionID)
	}
	return append([]string(nil), res.SkippedRepositories...), nil
}

func (r ProvisionResult) workareaRootOrPath() string {
	if r.WorkareaRoot != "" {
		return r.WorkareaRoot
	}
	return r.Path
}

func (m *Manager) provisionLayout(sessionLeaf string, spec ProvisionSpec) (workarea.Layout, *workarea.NormalizedDeclaration, error) {
	if spec.RepositoryDeclaration == nil {
		if filepath.Clean(filepath.Join(m.parentDir, sessionLeaf)) == filepath.Clean(m.leases.Dir()) {
			return workarea.Layout{}, nil, errors.New("runtime/worktree: destination conflicts with terminal lease state directory")
		}
		layout, err := workarea.FlatLayout(m.parentDir, sessionLeaf)
		if err != nil {
			return workarea.Layout{}, nil, fmt.Errorf("runtime/worktree: resolve legacy layout: %w", err)
		}
		return layout, nil, nil
	}
	if spec.Strategy != StrategyClone {
		return workarea.Layout{}, nil, errors.New("runtime/worktree: session-root-v1 currently requires clone strategy")
	}
	normalized, err := spec.RepositoryDeclaration.Normalize()
	if err != nil {
		return workarea.Layout{}, nil, err
	}
	if err := normalized.ValidatePrimarySource(workarea.RepositorySource{Repository: spec.RepoURL, Ref: spec.SourceRef}); err != nil {
		return workarea.Layout{}, nil, err
	}
	if err := spec.ExecutorCapabilities.ValidateFor(normalized); err != nil {
		return workarea.Layout{}, nil, err
	}
	layout, err := workarea.NewLayout(m.parentDir, sessionLeaf, normalized.Selected.Leaf)
	if err != nil {
		return workarea.Layout{}, nil, err
	}
	return layout, &normalized, nil
}

func (m *Manager) provisionLayoutOnce(
	ctx context.Context,
	layout workarea.Layout,
	declaration *workarea.NormalizedDeclaration,
	workareaID string,
	spec ProvisionSpec,
	branchBaseSHA string,
	resumePrep *preparedResumeWorkspace,
) (paths map[string]string, skipped []string, acquisition workarea.AcquisitionRecord, resultErr error) {
	if declaration == nil {
		if err := m.provisionOnceWithReference(ctx, layout.Repository.String(), spec, "", branchBaseSHA, resumePrep); err != nil {
			return nil, nil, workarea.AcquisitionRecord{}, err
		}
		paths = make(map[string]string, 1)
		if leaf, err := workarea.RepositoryLeaf(spec.RepoURL); err == nil {
			paths[leaf] = layout.Repository.String()
		}
		return paths, nil, workarea.AcquisitionRecord{}, nil
	}
	seedPaths := map[string]string(nil)
	// usedSeedID is the seed the generation was actually provisioned from:
	// the requested one, or "" when it could not be built and provisioning
	// fell back to unseeded clones. Only a seed actually used is recorded.
	usedSeedID := spec.CacheSeedID
	if spec.CacheSeedID != "" {
		seeds, seedErr := m.seedStore()
		if seedErr != nil {
			return nil, nil, workarea.AcquisitionRecord{}, seedErr
		}
		_, resolvedSeedPaths, seedErr := seeds.Ensure(ctx, spec.CacheSeedID, *declaration, func(ctx context.Context, repository workarea.NormalizedRepository, destination string) error {
			return m.provisionOnce(ctx, destination, ProvisionSpec{
				SessionID: spec.SessionID, RepoURL: repository.Source.Repository,
				Branch: repository.Source.Ref, Strategy: StrategyClone,
				SparsePaths: append([]string(nil), repository.Source.Paths...),
				OnProgress:  spec.OnProgress,
			})
		})
		if seedErr != nil {
			// A seed is a best-effort fast path, never session fate:
			// when the cached seed cannot be built (for example a
			// read-only context repository fails to clone into the
			// seed), fall back to unseeded provisioning so the
			// per-repository skip rule below still applies instead of
			// failing the session here.
			m.logger.Warn("cache seed unavailable; provisioning without seed",
				"sessionId", spec.SessionID, "seed", spec.CacheSeedID, "err", seedErr)
			usedSeedID = ""
		} else {
			seedPaths = resolvedSeedPaths
		}
	}
	acquisitions, err := m.acquisitionStore()
	if err != nil {
		return nil, nil, workarea.AcquisitionRecord{}, err
	}
	claim, err := acquisitions.Begin(
		spec.SessionID, workareaID, layout.Root, declaration.Selected.Leaf, usedSeedID,
	)
	if err != nil {
		if errors.Is(err, workarea.ErrAcquisitionRootOccupied) {
			return nil, nil, workarea.AcquisitionRecord{}, fmt.Errorf("%w: %s", ErrWorkareaRootOccupied, layout.Root.String())
		}
		return nil, nil, workarea.AcquisitionRecord{}, err
	}
	committed := false
	preserveForRecovery := false
	defer func() {
		if committed || preserveForRecovery {
			return
		}
		if abortErr := acquisitions.Abort(claim.Record.AcquisitionID); abortErr != nil && resultErr == nil {
			resultErr = abortErr
		}
	}()
	crashBoundary := func(stage string) error {
		if m.provisionHook == nil {
			return nil
		}
		if err := m.provisionHook(stage, claim.Record); err != nil {
			preserveForRecovery = true
			if abandonErr := acquisitions.Abandon(claim.Record.AcquisitionID); abandonErr != nil {
				return errors.Join(err, abandonErr)
			}
			return err
		}
		return nil
	}
	if err := crashBoundary("root-created"); err != nil {
		return nil, nil, workarea.AcquisitionRecord{}, err
	}
	stagingLayout := workarea.Layout{Root: claim.StagingRoot}
	selectedPath, err := stagingLayout.RepositoryPathFor(declaration.Selected.Leaf)
	if err != nil {
		return nil, nil, workarea.AcquisitionRecord{}, err
	}
	stagingLayout.Repository = selectedPath

	paths = make(map[string]string, len(declaration.Repositories))
	resolvedRefs := make(map[string]string, len(declaration.Repositories))
	for index, repository := range declaration.Repositories {
		repositoryPath, err := stagingLayout.RepositoryPathFor(repository.Leaf)
		if err != nil {
			return nil, nil, workarea.AcquisitionRecord{}, err
		}
		repositorySpec := ProvisionSpec{
			SessionID:   spec.SessionID,
			RepoURL:     repository.Source.Repository,
			Branch:      repository.Source.Ref,
			Strategy:    StrategyClone,
			SparsePaths: append([]string(nil), repository.Source.Paths...),
			OnProgress:  spec.OnProgress,
		}
		if spec.CheckoutPullRequest && spec.PullRequest != nil && spec.PullRequest.BindsToRepository(repository.Source.Repository) == nil {
			repositorySpec.PullRequest = spec.PullRequest
		}
		var repoResumePrep *preparedResumeWorkspace
		if resumePrep != nil && repository.Name == declaration.Selected.Name {
			repoResumePrep = resumePrep
			repositorySpec.ResumeWorkspace = spec.ResumeWorkspace
			if resumePrep.checkoutBranch != "" {
				repositorySpec.Branch = ""
			} else if resumePrep.cleanBase && spec.ResumeWorkspace != nil && repositorySpec.Branch == spec.ResumeWorkspace.PredecessorBranch {
				repositorySpec.Branch = ""
			}
		}
		if err := m.provisionOnceWithReference(ctx, repositoryPath.String(), repositorySpec, seedPaths[repository.Name], "", repoResumePrep); err != nil {
			if repositorySpec.PullRequest != nil || !skippableDeclaredRepository(repository, declaration) {
				return nil, nil, workarea.AcquisitionRecord{}, fmt.Errorf("runtime/worktree: provision declared repository %q: %w", repository.Name, err)
			}
			// A read-only context repository is reference material, not
			// session state: one missing sibling must not fail every seat
			// in the project. Warn, drop the partial checkout, and let
			// the session run without it.
			m.logger.Warn("declared read-only context repository clone failed; skipping",
				"sessionId", spec.SessionID, "repository", repository.Name, "err", err)
			_ = os.RemoveAll(repositoryPath.String())
			skipped = append(skipped, repository.Name)
			continue
		}
		// Before the ref is resolved, so the declaration records the commit
		// the checkout really starts at.
		if repositorySpec.PullRequest != nil && (repoResumePrep == nil || repoResumePrep.checkoutBranch == "") {
			if err := m.checkoutPullRequestHead(ctx, repositoryPath.String(), repositorySpec.PullRequest); err != nil {
				return nil, nil, workarea.AcquisitionRecord{}, fmt.Errorf("runtime/worktree: provision declared repository %q: %w", repository.Name, err)
			}
		}
		paths[repository.Name] = filepath.Join(layout.Root.String(), repository.Leaf)
		out, err := m.runGit(ctx, "", "-C", repositoryPath.String(), "rev-parse", "HEAD")
		if err != nil {
			if !skippableDeclaredRepository(repository, declaration) {
				return nil, nil, workarea.AcquisitionRecord{}, fmt.Errorf("runtime/worktree: resolve declared repository %q ref: %w (%s)", repository.Name, err, strings.TrimSpace(string(out)))
			}
			m.logger.Warn("declared read-only context repository ref unresolvable; skipping",
				"sessionId", spec.SessionID, "repository", repository.Name, "err", err)
			_ = os.RemoveAll(repositoryPath.String())
			delete(paths, repository.Name)
			skipped = append(skipped, repository.Name)
			continue
		}
		resolvedRefs[repository.Name] = strings.TrimSpace(string(out))
		if index == 0 {
			if err := crashBoundary("mid-clone"); err != nil {
				return nil, nil, workarea.AcquisitionRecord{}, err
			}
		}
	}
	if err := crashBoundary("pre-record"); err != nil {
		return nil, nil, workarea.AcquisitionRecord{}, err
	}
	// The durable record covers exactly the repositories the session can
	// see: skipped context repositories are absent, so restart adoption
	// and root-handle validation never demand a directory that was never
	// materialized.
	recordDeclaration := *declaration
	if len(skipped) > 0 {
		kept := make([]workarea.NormalizedRepository, 0, len(declaration.Repositories)-len(skipped))
		skipSet := make(map[string]struct{}, len(skipped))
		for _, name := range skipped {
			skipSet[name] = struct{}{}
		}
		for _, repository := range declaration.Repositories {
			if _, skip := skipSet[repository.Name]; !skip {
				kept = append(kept, repository)
			}
		}
		recordDeclaration.Repositories = kept
	}
	record := workarea.NewDeclarationRecord(spec.SessionID, workareaID, recordDeclaration, resolvedRefs, claim.Record.AcquisitionID)
	record.SkippedRepositories = workarea.SkippedRepositoryRecords(*declaration, skipped)
	if err := workarea.WriteDeclaration(ctx, claim.StagingRoot, record); err != nil {
		return nil, nil, workarea.AcquisitionRecord{}, err
	}
	acquisition, err = acquisitions.Commit(claim.Record.AcquisitionID)
	if err != nil {
		if errors.Is(err, workarea.ErrAcquisitionRootOccupied) {
			return nil, nil, workarea.AcquisitionRecord{}, fmt.Errorf("%w: %s", ErrWorkareaRootOccupied, layout.Root.String())
		}
		return nil, nil, workarea.AcquisitionRecord{}, err
	}
	committed = true
	return paths, skipped, acquisition, nil
}

// skippableDeclaredRepository reports whether a declared repository may be
// skipped when its clone fails without failing the session. Only a
// non-selected read-only context repository qualifies: it is reference
// material, never the session's working state. The selected repository
// always fails the session (the harness CWD must exist), as does any
// writable or non-context repository.
func skippableDeclaredRepository(repository workarea.NormalizedRepository, declaration *workarea.NormalizedDeclaration) bool {
	if declaration == nil {
		return false
	}
	if repository.Name == declaration.Selected.Name {
		return false
	}
	return repository.Role == workarea.RepositoryRoleContext && repository.Authority == workarea.RepositoryReadOnly
}

// provisionOnce performs one materialization attempt for spec.Strategy.
func (m *Manager) provisionOnce(ctx context.Context, dst string, spec ProvisionSpec) error {
	return m.provisionOnceWithReference(ctx, dst, spec, "", "", nil)
}

type baseFetchInfo struct {
	SHA      string
	Ref      string
	Duration time.Duration
	Fetched  bool
}

// refreshBase makes the parent repository's remote tip authoritative before a
// worktree branch is created. It is intentionally limited to StrategyWorktreeAdd;
// clone strategy already obtains its base during clone and retains its historical
// command shape.
//
// # Concurrency contract
//
// Two invariants govern concurrent base refreshes against one parent clone.
// Both are stated here because the second is load-bearing and not obvious, and
// both are pinned by tests that go RED when the mechanism is removed:
//
//  1. Concurrent provisions of the SAME (canonical parent, ref) share exactly
//     one `git fetch`. This is a correctness mechanism, not an optimization:
//     two `git fetch origin -- <ref>` racing on one clone contend for the same
//     remote-tracking ref and Git fails the loser with
//     "cannot lock ref 'refs/remotes/origin/<ref>': is at X but expected Y".
//     Measured against real Git: 8 concurrent same-ref fetches on one clone
//     with the tip moving failed 70 of 80 attempts. Pinned by
//     TestBaseFetchCoalescesConcurrentSameRefProvisions and
//     TestIntegrationConcurrentProvisionsAgainstStaleParent.
//
//  2. Concurrent fetches of DIFFERENT refs on one parent are deliberately NOT
//     serialized. Git takes a per-ref lock, so distinct remote-tracking refs do
//     not contend; measured against real Git, 10 rounds of 6 concurrent
//     distinct-ref fetches on one clone with every tip moving produced 0
//     failures in 60. Fetches share a reader gate: they may overlap each
//     other, but not a worktree registration mutation. Git temporarily
//     registers a null HEAD during worktree add, and fetch connectivity
//     traverses other worktree HEADs even when fetching a different ref.
//     Serializing all fetches would make provisioning latency linear in
//     fan-out. Pinned by
//     TestBaseFetchDoesNotSerializeDistinctRefs (max concurrency > 1) and
//     TestIntegrationConcurrentDistinctRefProvisions (real Git, all succeed).
//
// The shared fetch runs on a context detached from every individual caller and
// bounded by BaseFetchTimeout, so one session cancelling its launch cannot fail
// the other sessions waiting on that fetch. Each caller still observes its own
// context while waiting, so a cancelled caller returns promptly.
func (m *Manager) refreshBase(ctx context.Context, parent string, spec ProvisionSpec) (baseFetchInfo, error) {
	if spec.Strategy != StrategyWorktreeAdd {
		return baseFetchInfo{}, nil
	}
	if parent == "" {
		return baseFetchInfo{}, nil
	}
	if spec.SkipBaseFetch {
		// No fetch, and deliberately no ref validation here: the argv site in
		// provisionOnceWithReference is the single validation point, and it
		// rejects unsafe spellings before any git invocation on both paths.
		// Validating here as well would make that check unfalsifiable.
		return baseFetchInfo{}, nil
	}
	ref := baseRefForSpec(spec)
	if ref == "" {
		return baseFetchInfo{}, nil
	}
	var err error
	if spec.RequireBranchBase {
		err = ValidateBranchBaseRef(ref)
	} else {
		ref, err = normalizeBaseRef(ref)
	}
	if err != nil {
		return baseFetchInfo{}, err
	}
	key := canonicalParentPath(parent) + "\x00" + ref
	if spec.RequireBranchBase {
		key += "\x00refs-heads-only"
	}
	observer := m.progressObserverFor(spec)
	baseFetchFlights.Lock()
	flight := baseFetchFlights.flights[key]
	if flight == nil {
		flight = &baseFetchFlight{done: make(chan struct{})}
		if observer != nil {
			flight.observers = append(flight.observers, observer)
		}
		baseFetchFlights.flights[key] = flight
		go m.runBaseFetch(context.WithoutCancel(ctx), key, parent, ref, spec.RepoURL, spec.RequireBranchBase, flight)
	} else if observer != nil {
		flight.observers = append(flight.observers, observer)
	}
	baseFetchFlights.Unlock()
	select {
	case <-flight.done:
		return flight.info, flight.err
	case <-ctx.Done():
		return baseFetchInfo{}, fmt.Errorf("%w %q: %w", ErrBaseFetch, ref, ctx.Err())
	}
}

// runBaseFetch performs the one shared fetch for a (parent, ref) flight and
// publishes its outcome to every waiter. ctx is already detached from the
// caller that elected this flight; the only deadline applied is the manager's
// BaseFetchTimeout policy. Closing flight.done is the happens-before edge that
// publishes info and err to the waiters.
func (m *Manager) runBaseFetch(ctx context.Context, key, parent, ref, repoURL string, branchOnly bool, flight *baseFetchFlight) {
	fetchCtx, cancel := context.WithTimeout(ctx, m.baseFetchTimeout)
	defer cancel()
	started := time.Now()
	args := []string{"-C", parent, "fetch", "origin", "--", ref}
	if branchOnly {
		args = []string{"-C", parent, "fetch", "--no-tags", "origin", "--", "+refs/heads/" + ref + ":refs/remotes/origin/" + ref}
	}
	var out []byte
	fetchUnlock, err := acquireParentWorktreeFetchLock(fetchCtx, parent)
	if err == nil {
		baseFetchFlights.Lock()
		hasObservers := len(flight.observers) > 0
		baseFetchFlights.Unlock()
		var fanout ProgressObserver
		if hasObservers {
			fanout = func(ev ProgressEvent) {
				baseFetchFlights.Lock()
				obs := append([]ProgressObserver(nil), flight.observers...)
				baseFetchFlights.Unlock()
				for _, fn := range obs {
					fn(ev)
				}
			}
		}
		out, err = m.runGitWithProgress(fetchCtx, repoURL, ProgressPhaseFetch, true, fanout, args...)
	}
	info := baseFetchInfo{Ref: ref, Duration: time.Since(started), Fetched: true}
	if err == nil && branchOnly {
		info.SHA, err = m.exactBranchTrackingTip(fetchCtx, parent, ref)
	}
	if fetchUnlock != nil {
		fetchUnlock()
	}
	if err != nil {
		info = baseFetchInfo{}
		if isAbsentBaseRef(out) {
			err = fmt.Errorf("%w: %w %q: %s", ErrBaseFetch, ErrInvalidBaseRef, ref, strings.TrimSpace(string(out)))
		} else {
			err = fmt.Errorf("%w %q: %w (%s)", ErrBaseFetch, ref, err, strings.TrimSpace(string(out)))
		}
	}
	baseFetchFlights.Lock()
	flight.info = info
	flight.err = err
	delete(baseFetchFlights.flights, key)
	close(flight.done)
	baseFetchFlights.Unlock()
}

func isAbsentBaseRef(output []byte) bool {
	msg := strings.ToLower(string(output))
	for _, fragment := range []string{
		"couldn't find remote ref",
		"could not find remote ref",
		"no such ref",
	} {
		if strings.Contains(msg, fragment) {
			return true
		}
	}
	return false
}

func baseRefForSpec(spec ProvisionSpec) string {
	if spec.BaseRef != "" {
		return spec.BaseRef
	}
	return spec.Branch
}

func normalizeBaseRef(ref string) (string, error) {
	if strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("%w: %w %q: ref must not start with a dash", ErrBaseFetch, ErrInvalidBaseRef, ref)
	}
	ref = strings.TrimPrefix(ref, "origin/")
	ref = strings.TrimPrefix(ref, "refs/remotes/origin/")
	ref = strings.TrimPrefix(ref, "refs/heads/")
	if strings.HasPrefix(ref, "refs/tags/") {
		return "", fmt.Errorf("%w: %w %q: tag refs are not supported for worktree base refresh", ErrBaseFetch, ErrInvalidBaseRef, ref)
	}
	if ref == "" || strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("%w: %w", ErrBaseFetch, ErrInvalidBaseRef)
	}
	return ref, nil
}

func (m *Manager) provisionOnceWithReference(ctx context.Context, dst string, spec ProvisionSpec, referencePath, branchBaseSHA string, resumePrep *preparedResumeWorkspace) error {
	if _, err := os.Stat(dst); err == nil {
		// Every strategy requires exclusive ownership of the destination.
		return fmt.Errorf("destination already exists: %s", dst)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return fmt.Errorf("mkdir parent: %w", err)
	}

	switch spec.Strategy {
	case StrategyEmpty:
		if spec.RepoURL != "" {
			return errors.New("RepoURL must be empty for StrategyEmpty")
		}
		if spec.ParentRepoPath != "" || referencePath != "" || len(spec.SparsePaths) > 0 {
			return errors.New("git parent, reference, and sparse paths are invalid for StrategyEmpty")
		}
		if spec.CacheSeedID != "" || spec.SourceRef != "" || spec.Branch != "" {
			return errors.New("repository provenance is invalid for StrategyEmpty")
		}
		if err := os.Mkdir(dst, 0o750); err != nil {
			return fmt.Errorf("create empty workarea: %w", err)
		}
		return nil
	case StrategyClone:
		if spec.RepoURL == "" {
			return errors.New("RepoURL required for StrategyClone")
		}
		// When the credential-hardening seam is engaged, clone the
		// userinfo-stripped URL and rely on the injected http.extraHeader for
		// auth, so the token never lands in the persisted .git/config remote.
		// When inert, RepoURL is left untouched (current behaviour).
		cloneURL := spec.RepoURL
		if m.gitAuth != nil {
			if clean, stripped := gitexec.CleanURL(spec.RepoURL); stripped {
				cloneURL = clean
			}
		}
		args := []string{"clone"}
		if referencePath != "" {
			args = append(args, "--reference", referencePath, "--dissociate")
		}
		if len(spec.SparsePaths) > 0 {
			args = append(args, "--filter=blob:none", "--sparse")
		}
		if spec.Branch != "" {
			args = append(args, "--branch", spec.Branch)
		}
		args = append(args, cloneURL, dst)
		cloneArgs := append([]string(nil), args...)
		observer := m.progressObserverFor(spec)
		out, err := m.runRemoteWithCredentialRetry(ctx, spec.SessionID, "clone", m.credentialPropagationDelays(), func() ([]byte, error) {
			// A failed clone can leave a partial destination behind; remove
			// it before the next attempt so the retry starts from a clean
			// directory instead of failing on "already exists".
			_ = os.RemoveAll(dst)
			out, err := m.runGitWithProgress(ctx, spec.RepoURL, ProgressPhaseClone, true, observer, cloneArgs...)
			if err != nil && isCredentialPropagationError(out) {
				err = fmt.Errorf("%w: %w (%s)", ErrCredentialPropagation, err, strings.TrimSpace(string(out)))
			}
			return out, err
		})
		if err != nil {
			return fmt.Errorf("git clone: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		if len(spec.SparsePaths) > 0 {
			sparseArgs := []string{"-C", dst, "sparse-checkout", "set", "--"}
			sparseArgs = append(sparseArgs, spec.SparsePaths...)
			out, err := m.runGit(ctx, "", sparseArgs...)
			if err != nil {
				return fmt.Errorf("git sparse-checkout: %w (%s)", err, strings.TrimSpace(string(out)))
			}
		}
		if spec.RequireBranchBase {
			if err := m.verifyClonedBranchBase(ctx, dst, spec.BaseRef); err != nil {
				return err
			}
		}
		// The dispatched pull request's head is materialized here, inside the
		// clone step and before Provision returns, so the agent never observes
		// a workarea that is missing the commit it was dispatched against.
		if err := m.fetchPullRequestHead(ctx, dst, spec); err != nil {
			return err
		}
		return m.finalizeResumeWorkspace(ctx, dst, spec, resumePrep)
	case StrategyWorktreeAdd:
		parent := spec.ParentRepoPath
		if parent == "" {
			return errors.New("ParentRepoPath required for StrategyWorktreeAdd")
		}
		args := []string{"-C", parent, "worktree", "add"}
		switch {
		case resumePrep != nil && resumePrep.checkoutBranch != "":
			args = append(args, "--no-track", "-B", resumePrep.checkoutBranch, dst, resumePrep.verifiedTip)
		default:
			if spec.Branch != "" {
				args = append(args, "--no-track", "-B", spec.Branch)
			}
			args = append(args, dst)
			if spec.RequireBranchBase {
				if !branchTipSHA(branchBaseSHA) {
					return fmt.Errorf("%w: no current branch fetch proof", ErrInvalidBaseRef)
				}
				args = append(args, branchBaseSHA)
			} else if spec.Branch != "" || spec.BaseRef != "" {
				baseRef := baseRefForSpec(spec)
				baseRef, refErr := normalizeBaseRef(baseRef)
				if refErr != nil {
					return refErr
				}
				// `git worktree add -B name dst origin/name` checks out
				// the remote branch when one exists; locally created
				// branches are also fine because -B resets the branch.
				args = append(args, "origin/"+baseRef)
			}
		}
		worktreeUnlock := acquireParentWorktreeLock(parent)
		out, err := m.runGitWithProgress(ctx, spec.RepoURL, ProgressPhaseWorktreeAdd, false, m.progressObserverFor(spec), args...)
		worktreeUnlock()
		if err != nil {
			return fmt.Errorf("git worktree add: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return m.finalizeResumeWorkspace(ctx, dst, spec, resumePrep)
	default:
		return fmt.Errorf("unknown strategy: %d", spec.Strategy)
	}
}

func (m *Manager) lockSession(sessionID string) func() {
	m.mu.Lock()
	lock := m.sessionLocks[sessionID]
	if lock == nil {
		lock = &sync.Mutex{}
		m.sessionLocks[sessionID] = lock
	}
	m.mu.Unlock()
	lock.Lock()
	return lock.Unlock
}

func acquireParentWorktreeLock(parent string) func() {
	key, lock := retainParentWorktreeLock(parent)
	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		releaseParentWorktreeLock(key, lock)
	}
}

// acquireParentWorktreeFetchLock shares the parent gate with other fetches but
// excludes worktree registration writers. Waiting for a writer consumes the
// existing fetch timeout rather than extending it. A canceled pending handoff
// releases its reader and registry reference as soon as the writer completes.
func acquireParentWorktreeFetchLock(ctx context.Context, parent string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, lock := retainParentWorktreeLock(parent)
	unlock := func() {
		lock.mu.RUnlock()
		releaseParentWorktreeLock(key, lock)
	}
	if lock.mu.TryRLock() {
		return unlock, nil
	}
	acquired := make(chan struct{})
	go func() {
		lock.mu.RLock()
		select {
		case acquired <- struct{}{}:
		case <-ctx.Done():
			unlock()
		}
	}()
	select {
	case <-acquired:
		return unlock, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func retainParentWorktreeLock(parent string) (string, *parentWorktreeLock) {
	key := canonicalParentPath(parent)
	parentWorktreeLocks.Lock()
	lock := parentWorktreeLocks.locks[key]
	if lock == nil {
		lock = &parentWorktreeLock{}
		parentWorktreeLocks.locks[key] = lock
	}
	lock.refs++
	parentWorktreeLocks.Unlock()
	return key, lock
}

func releaseParentWorktreeLock(key string, lock *parentWorktreeLock) {
	parentWorktreeLocks.Lock()
	lock.refs--
	if lock.refs == 0 {
		delete(parentWorktreeLocks.locks, key)
	}
	parentWorktreeLocks.Unlock()
}

func canonicalParentPath(parent string) string {
	abs, err := filepath.Abs(parent)
	if err != nil {
		return filepath.Clean(parent)
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return abs
}

// runGit runs a git invocation, applying the credential-hardening seam when a
// GitAuth callback is configured. repoURL is the remote the operation targets;
// it is passed to the GitAuth resolver and is "" for purely-local operations
// (`worktree list`, `worktree remove`), in which case GitAuth still runs and
// may suppress the credential helper.
//
// repoURL is also what any resolved auth header is SCOPED to: gitexec emits
// `http.<repoURL>.extraHeader`, never the bare key, so the credential is not
// offered to unrelated remotes by the git process or anything it spawns. A
// purely-local operation therefore gets no header — correct, since it issues no
// HTTP request — and a repoURL that is not an http(s) remote gets none either,
// which is logged rather than silently swallowed.
//
// When m.gitAuth is nil this routes straight through the env-free CommandRunner
// — byte-identical to the pre-seam path.
func (m *Manager) runGit(ctx context.Context, repoURL string, args ...string) ([]byte, error) {
	out, _, err := m.runGitWithHeader(ctx, repoURL, args...)
	return out, err
}

// runGitWithHeader also returns the header resolved for this exact attempt
// so callers can scrub echoed credentials without minting a new one.
func (m *Manager) runGitWithHeader(ctx context.Context, repoURL string, args ...string) ([]byte, string, error) {
	if m.gitAuth == nil {
		out, err := m.runner(ctx, "git", args...)
		return out, "", err
	}
	header, suppress, err := m.gitAuth(ctx, repoURL)
	if err != nil {
		return nil, "", fmt.Errorf("runtime/worktree: resolve git auth: %w", err)
	}
	if header != "" && repoURL != "" {
		if _, scoped := gitexec.ExtraHeaderConfigKey(repoURL); !scoped {
			// The resolver produced a credential for a remote that cannot
			// carry an HTTP header (SSH/scp-style, or a local path), so it is
			// dropped. Say so here: the alternative is an unauthenticated
			// operation that fails later at the remote with a message that
			// does not name the cause. repoURL is not logged — it may embed
			// the credential itself (CleanURL exists because of that).
			m.logger.Warn("runtime/worktree: git auth header dropped, remote is not an http(s) URL so the header cannot be scoped to it")
		}
	}
	env := gitexec.HardenedEnv(nil, suppress, gitexec.Auth{Header: header, RemoteURL: repoURL})
	out, err := m.envRunner(ctx, env, "git", args...)
	return out, header, err
}

func (m *Manager) retainedPath(path string) (bool, error) {
	return m.leases.RetainedPath(path)
}

// RequireWriterQuiescence is the caller-side no-writer gate of the
// writer-quiescence boundary (terminal stop precedes publication
// disposition, lease settlement, archive production, and source
// disposal). The manager itself owns no process handle: the embedder
// that owns the terminal/PTY generation stops it and confirms its reap
// through whatever handle it holds (process-group wait, shim reap
// proof, harness join), then records the outcome here before driving
// lease settlement toward an archive-disposition release.
//
// A nil stopper means the caller could not prove the ordinary writers
// gone — for example a restart path that reaps a generation it never
// supervised. That is not a refusal: the release still proceeds, but
// the capture is recorded unquiesced (Quiesced=false on the archive
// spec and manifest) so operators can distinguish it, and any writer
// that actually mutates mid-capture still fails closed in the
// provider's capture-stability check with the source retained.
//
// Same-user external writers are a cooperation trust policy, not a
// fenced set: they are expected to stay quiet once the owning
// generation is gone, and nothing here — or in the archive provider —
// inventories live processes to prove it. The guarantee this gate plus
// the stability check jointly provide is narrower and exact: the
// archive either captures one stable source generation or fails closed
// while retaining the source; it never publishes a mixed-generation
// archive and never deletes the only complete copy.
func (m *Manager) RequireWriterQuiescence(sessionID string, quiesced bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if res, ok := m.sessions[sessionID]; ok {
		out := *res
		out.WriterQuiesced = quiesced
		m.sessions[sessionID] = &out
	}
}

// leaseWriterQuiesced reports the caller-side no-writer gate outcome
// for the lease that owns the root being released. It reads the live
// session flag recorded via RequireWriterQuiescence, or the durable
// snapshot taken into the lease's release metadata at acquisition
// time — so a release driven after a restart, or by a daemon reaper
// that never supervised the terminal generation, still carries the
// evidence the embedder proved before settlement. Unknown sessions
// with no snapshot read as unquiesced evidence, never as a refusal.
func (m *Manager) leaseWriterQuiesced(lease workarea.TerminalLease) bool {
	if m.writerQuiesced(lease.SessionID) {
		return true
	}
	return lease.ReleaseMetadata["writerQuiesced"] == "true"
}

// via RequireWriterQuiescence for the session that owns the leased root.
// The release path (not the in-memory session table) is authoritative
// for disposal — a restart that never saw the session still releases
// through the same archive-then-dispose order — so an unknown session
// reads as unquiesced evidence, never as a refusal.
func (m *Manager) writerQuiesced(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[sessionID] != nil && m.sessions[sessionID].WriterQuiesced
}

func (m *Manager) requestReleasePath(ctx context.Context, path string) (bool, error) {
	return m.leases.RequestReleasePath(ctx, path)
}

// cleanupConflict removes only the root the current failed acquisition created.
// Callers never invoke it for ErrWorkareaRootOccupied, so pre-existing state is
// refused rather than reclaimed by inference.
func (m *Manager) cleanupConflict(ctx context.Context, layout workarea.Layout, spec ProvisionSpec) error {
	root := layout.Root.String()
	retained, err := m.retainedPath(root)
	if err != nil {
		return fmt.Errorf("runtime/worktree: check terminal lease before conflict cleanup: %w", err)
	}
	if retained {
		return fmt.Errorf("%w: %s", workarea.ErrWorkareaLeased, root)
	}
	if spec.Strategy == StrategyWorktreeAdd && spec.ParentRepoPath != "" {
		worktreeUnlock := acquireParentWorktreeLock(spec.ParentRepoPath)
		defer worktreeUnlock()
		_, _ = m.runGit(ctx, "", "-C", spec.ParentRepoPath, "worktree", "remove", "--force", layout.Repository.String())
	}
	if _, err := os.Stat(root); err == nil {
		_ = os.RemoveAll(root)
	}
	return nil
}

// ErrCredentialPropagation wraps a clone/fetch rejection that looks like the
// remote has not recognized a freshly minted credential yet, around the
// underlying git failure, so the outer retry loop can tell it apart from
// deterministic refusals; the message carries git's output but never the
// credential itself.
var ErrCredentialPropagation = errors.New("runtime/worktree: remote rejected a fresh credential")

// isCredentialPropagationError reports whether a failed remote operation
// looks like the remote has not recognized a freshly minted credential yet:
// a "not found" / "unauthorized" style rejection rather than a transport
// or input failure. The match is deliberately narrow — only rejections that
// a propagation delay can plausibly produce — so a credential that truly
// lacks access still fails instead of burning retries that cannot help.
// Status codes only match in git and HTTP error forms (for example
// "returned error: 403" or "HTTP 404"); bare digits elsewhere in the
// output (a SHA, a port, a byte count) are not a rejection.
func isCredentialPropagationError(output []byte) bool {
	msg := strings.ToLower(string(output))
	for _, frag := range []string{
		"repository not found",
		"could not read from remote repository",
		"authentication failed",
		"access denied",
	} {
		if strings.Contains(msg, frag) {
			return true
		}
	}
	for _, pattern := range credentialPropagationStatusPatterns {
		if pattern.MatchString(msg) {
			return true
		}
	}
	return false
}

// credentialPropagationStatusPatterns matches 401/403/404 only in git and
// HTTP error forms. Bare digits elsewhere in the output (a SHA, a port, a
// byte count) must not read as a credential rejection.
var credentialPropagationStatusPatterns = []*regexp.Regexp{
	regexp.MustCompile(`error\s*:?\s*40[134]\b`),
	regexp.MustCompile(`status(\s+code)?\s*:?\s*40[134]\b`),
	regexp.MustCompile(`\bhttp\s+40[134]\b`),
	regexp.MustCompile(`\b40[134]\s+(unauthorized|forbidden|not found)\b`),
}

// credentialPropagationDelays returns the backoff schedule between retries
// when a remote rejects a clone or fetch as if the credential did not exist
// yet. Nil on the manager keeps the production schedule; an explicitly empty
// override disables retries entirely, so only the initial attempt runs.
func (m *Manager) credentialPropagationDelays() []time.Duration {
	if m.credentialRetryDelays == nil {
		return defaultCredentialPropagationRetryDelays
	}
	return m.credentialRetryDelays
}

// runRemoteWithCredentialRetry runs op, retrying failures that look like a
// freshly minted credential the remote has not recognized yet. At most
// len(delays) retries run after the initial attempt, so the default 2s/5s/10s
// schedule means up to four attempts total; an explicitly empty schedule
// performs no retries — only the initial attempt runs. Callers that need
// fast tests pass a schedule of zero delays whose length matches the
// retries under test.
// The first error is preserved and returned when the retries are exhausted,
// so a credential that truly lacks access still fails with its original
// reason. The credential itself is never logged: only the operation, attempt,
// and backoff are recorded.
func (m *Manager) runRemoteWithCredentialRetry(ctx context.Context, sessionID, operation string, delays []time.Duration, op func() ([]byte, error)) ([]byte, error) {
	out, err := op()
	if err == nil {
		return out, nil
	}
	firstErr, firstOut := err, out
	if !isCredentialPropagationError(out) {
		return out, err
	}
	for i, wait := range delays {
		attempt := i + 2 // attempt 1 already ran above.
		m.logger.Warn("worktree remote rejected a fresh credential; retrying",
			"sessionId", sessionID, "operation", operation, "attempt", attempt, "wait", wait)
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return firstOut, firstErr
			case <-timer.C:
			}
		}
		out, err = op()
		if err == nil {
			return out, nil
		}
		if !isCredentialPropagationError(out) {
			return out, err
		}
	}
	return firstOut, firstErr
}

// isRetriable returns true for errors that the legacy TS retry loop
// considers "branch in use" / "agent already running". The pattern
// list mirrors worker-runner.ts:929-933 verbatim.
func isRetriable(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, frag := range []string{
		"already checked out",
		"is already checked out at",
		"already exists",
		"Agent already running",
		"Agent is still running",
		"could not lock config file",
		"failed to read .git/worktrees/",
	} {
		if strings.Contains(msg, frag) {
			return true
		}
	}
	return false
}
