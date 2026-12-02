package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/harnessstate"
)

// AgentDirName is the conventional sub-directory name inside a worktree
// where state.json (and friends — heartbeat.json, todos.json) live.
//
// It is defined by runtime/harnessstate, which is the single source of
// truth for every checkout-resident state directory — the same list the
// backstop refuses to commit and the provision step excludes from git.
// Declaring the name here as well would be a second copy that could drift.
const AgentDirName = harnessstate.RunnerStateDir

// StateFileName is the conventional file name for the state file.
const StateFileName = "state.json"

// ReasoningEffortNotConfigured is the State.ReasoningEffort value for a
// session that carried no reasoning effort: none was requested from the
// harness, so the harness or model default applied.
const ReasoningEffortNotConfigured = "not-configured"

// State is the persisted per-session state.json document. It mirrors
// the legacy TS WorktreeState shape (state-types.ts) closely enough
// that a worktree initialized by either runner can be inspected by
// either reader. New fields go at the bottom; do not reorder.
//
// Time fields are stored as Unix-millisecond integers to match the
// legacy TS Date.now() encoding.
type State struct {
	// IssueID is the platform-side issue UUID.
	IssueID string `json:"issueId"`

	// IssueIdentifier is the human-readable issue id (e.g. ENG-1234).
	// The cross-issue recovery guard compares this to an expected
	// value before allowing reuse.
	IssueIdentifier string `json:"issueIdentifier"`

	// IssueTitle is the work item's title as dispatched. Display-only (the
	// local host-watch dashboard shows it beside the identifier); empty when
	// the work source supplied none or on state written before the field
	// existed, and readers then render no title rather than a guess.
	IssueTitle string `json:"issueTitle,omitempty"`

	// SessionID is the platform-side session UUID. Populated as soon
	// as the runner has claimed the work.
	SessionID string `json:"sessionId,omitempty"`

	// ProviderName is the agent provider that ran (or is running) this
	// session.
	ProviderName agent.ProviderName `json:"providerName,omitempty"`

	// Harness is the resolved loop-driver identity (e.g. "claude-code").
	// Distinct from ProviderName (the concrete provider impl) and from the
	// model-serving vendor below. Empty on state written before the field
	// existed; readers render that as unknown.
	Harness string `json:"harness,omitempty"`

	// AgentCardID and AgentCardName identify the explicitly dispatched agent
	// composition. Display annotations only; never inferred from work type,
	// model profile, harness, or provider. Empty means not reported.
	AgentCardID   string `json:"agentCardId,omitempty"`
	AgentCardName string `json:"agentCardName,omitempty"`

	// Model is the resolved model id (e.g. "claude-sonnet-4-5"). Empty on
	// state written before the field existed; readers render that as unknown.
	Model string `json:"model,omitempty"`

	// ModelProvider is the configured endpoint company/surface (e.g.
	// "anthropic"), separate from Harness, model author and observed provider.
	// Populated from the resolved profile/endpoint company where known.
	// Empty on state written before the field existed.
	ModelProvider string `json:"modelProvider,omitempty"`

	// ReasoningEffort records the reasoning effort the runner requested
	// from the harness at spawn: an agent.EffortLevel name, or
	// ReasoningEffortNotConfigured when the session carried none. Empty on
	// a state file written before the field existed.
	ReasoningEffort string `json:"reasoningEffort,omitempty"`

	// ProviderSessionID is the provider-native session id captured
	// from agent.InitEvent. Empty until the first init event fires.
	ProviderSessionID string `json:"providerSessionId,omitempty"`

	// WorkType is the work-type slug (development/qa/...).
	WorkType string `json:"workType,omitempty"`

	// CurrentStep is a runner-level descriptor of the current
	// orchestration phase (e.g. "spawning", "streaming", "backstop").
	CurrentStep string `json:"currentStep,omitempty"`

	// AttemptCount tracks how many times the runner has attempted this
	// session — incremented on retry-after-failure flows.
	AttemptCount int `json:"attemptCount"`

	// StartedAt is the unix-ms timestamp of session start.
	StartedAt int64 `json:"startedAt"`

	// LastUpdatedAt is the unix-ms timestamp of the most recent
	// Update/Write — kept fresh by every state mutation.
	LastUpdatedAt int64 `json:"lastUpdatedAt"`

	// LastHeartbeat is the unix-ms timestamp of the most recent
	// session heartbeat the runner observed. The heartbeat package
	// owns the increment; state stores the snapshot for forensics.
	LastHeartbeat int64 `json:"lastHeartbeat,omitempty"`

	// PID is the agent provider subprocess pid, or 0 for multiplexed
	// providers (codex app-server). Populated via Spec.OnProcessSpawned.
	PID int `json:"pid,omitempty"`

	// SessionProcessGroup is the session's recorded process-group id,
	// resolved from the spawned harness pid (every harness spawns its
	// child in its own process group). The session's pkill/killall
	// guards consult it as the second scope leg alongside the worktree.
	// Zero when the group was never observed.
	SessionProcessGroup int `json:"sessionProcessGroup,omitempty"`

	// WorkerID is the daemon worker that owns this session.
	WorkerID string `json:"workerId,omitempty"`

	// ProviderPolicy is the session's reconciled provider policy block,
	// persisted so a relaunch or resume re-applies it and never runs a later
	// turn ungoverned. Absent for a session that never had a block.
	ProviderPolicy json.RawMessage `json:"providerPolicy,omitempty"`

	// PromptReceipt is the digest-only pre-spawn prompt adaptation record.
	// The runner persists it before the provider may start a process or send
	// prompt bytes; a persistence failure denies spawn.
	PromptReceipt *agent.PromptDeliveryReceipt `json:"promptAdaptationReceipt,omitempty"`

	// ToolLifecycleReceipt is the current digest-only tool/lifecycle admission
	// projection. ToolLifecycleReceiptHistory is its append-only audit trail;
	// both ready and denied decisions are persisted before provider side effects.
	ToolLifecycleReceipt *agent.ToolLifecycleReceipt `json:"toolLifecycleAdaptationReceipt,omitempty"`

	ToolLifecycleReceiptHistory []agent.ToolLifecycleReceipt `json:"toolLifecycleAdaptationReceiptHistory,omitempty"`

	// ExecutionSecurity is the pre-spawn execution-security report: per
	// dimension, the stamped level, the level achieved and the layers
	// enforcing it (ADR-2026-09-27-execution-security-levels.md D4).
	ExecutionSecurity *agent.ExecutionSecurityReport `json:"executionSecurityReport,omitempty"`

	// SkillDelivery is the run's skill delivery receipt: how each skill
	// reached the harness and the repository-skill policy the harness
	// actually achieved (agent.SkillDeliveryPlan). Identity and digests
	// only, never skill content. Absent when the work item carried no
	// skills and no repository policy.
	SkillDelivery *agent.SkillDeliveryPlan `json:"skillDeliveryReceipt,omitempty"`

	// EventLogStartOffset is the byte boundary in this run's events.jsonl
	// before its first event. A non-nil zero is valid for a fresh log. The
	// runner stamps it at run start; readers must not replay older bytes when
	// it is absent. This is a recovery fence, not another session identity.
	EventLogStartOffset *int64 `json:"eventLogStartOffset,omitempty"`

	// Admitted display axes. The endpoint surface in ModelProvider is not a
	// model-author or actual-response-provider observation.
	ModelAuthor      string `json:"modelAuthor,omitempty"`
	EndpointOperator string `json:"endpointOperator,omitempty"`
	Protocol         string `json:"protocol,omitempty"`

	// Observed serving report. FinalProvider names the provider the
	// session's model calls last identified from native response evidence
	// (LlmCallEvent.ResponseModelProvider) — the provider the wire response
	// itself named; FinalModel is the served model id paired with it (the
	// native served id when the wire served a different id than requested,
	// else the requested id); ProviderAttempts totals the serving attempts
	// behind the session's model calls (1 per model request, summed over
	// calls that reported). These are OBSERVED per-call facts, last report
	// wins — never the admitted binding above, which stays as dispatched,
	// and never the configured selection (LlmCallEvent.System). Empty/zero
	// when no call has carried response-provider evidence yet.
	FinalProvider    string `json:"finalProvider,omitempty"`
	FinalModel       string `json:"finalModel,omitempty"`
	ProviderAttempts int    `json:"providerAttempts,omitempty"`
}

// AppendToolLifecycleReceipt appends a digest-only admission decision and
// replaces the current projection with an independent copy. Existing history
// loaded from state.json is never rewritten or discarded.
func (s *State) AppendToolLifecycleReceipt(receipt agent.ToolLifecycleReceipt) {
	receipt.Entries = append([]agent.ToolLifecycleEntry(nil), receipt.Entries...)
	s.ToolLifecycleReceiptHistory = append(s.ToolLifecycleReceiptHistory, receipt)
	current := receipt
	current.Entries = append([]agent.ToolLifecycleEntry(nil), receipt.Entries...)
	s.ToolLifecycleReceipt = &current
}

// Sentinel errors. Callers may type-check these via errors.Is.
var (
	// ErrNotFound is returned by Read when the state file does not
	// exist on disk.
	ErrNotFound = errors.New("runtime/state: state.json not found")

	// ErrMalformed is returned by Read when the state file exists but
	// cannot be parsed as a State document. Callers may handle this
	// by logging + treating the worktree as fresh.
	ErrMalformed = errors.New("runtime/state: state.json malformed")

	// ErrIdentifierMismatch is returned by ReadExpect when the on-disk
	// state belongs to a different issue identifier than the caller
	// expects. The runner refuses to reuse cross-issue state.
	ErrIdentifierMismatch = errors.New("runtime/state: state.json identifier mismatch")
)

// Store owns the .agent/state.json file inside one or more worktrees.
//
// A single Store is safe to use concurrently across worktrees: each
// Update call serializes through the per-worktree mutex held inside
// Store.locks. Different worktrees do not share a mutex, so they
// proceed in parallel.
//
// The zero value is valid.
type Store struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex // worktreePath → mutex
}

// NewStore returns an empty Store.
func NewStore() *Store {
	return &Store{}
}

// lockFor returns the per-worktree mutex used to serialize Update
// calls. Lazily initialized.
func (s *Store) lockFor(worktreePath string) *sync.Mutex {
	abs, _ := filepath.Abs(worktreePath)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locks == nil {
		s.locks = make(map[string]*sync.Mutex)
	}
	m, ok := s.locks[abs]
	if !ok {
		m = &sync.Mutex{}
		s.locks[abs] = m
	}
	return m
}

// Path returns the absolute path of the state.json file for a
// worktree. Useful for callers that need to log or stat the file.
func Path(worktreePath string) string {
	return filepath.Join(worktreePath, AgentDirName, StateFileName)
}

// Read parses the state.json under worktreePath. Returns ErrNotFound
// when the file does not exist and ErrMalformed when the bytes are not
// valid JSON.
func (s *Store) Read(worktreePath string) (*State, error) {
	body, err := os.ReadFile(Path(worktreePath))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("runtime/state: read: %w", err)
	}
	var st State
	if err := json.Unmarshal(body, &st); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	return &st, nil
}

// ReadExpect is like Read but enforces the cross-issue recovery guard:
// when expectedIdentifier is non-empty and the on-disk state belongs
// to a different issue, ReadExpect returns ErrIdentifierMismatch
// (still wrapping the loaded *State so callers can log forensics).
func (s *Store) ReadExpect(worktreePath, expectedIdentifier string) (*State, error) {
	st, err := s.Read(worktreePath)
	if err != nil {
		return nil, err
	}
	if expectedIdentifier != "" && st.IssueIdentifier != "" && st.IssueIdentifier != expectedIdentifier {
		return st, fmt.Errorf("%w: on-disk=%q expected=%q",
			ErrIdentifierMismatch, st.IssueIdentifier, expectedIdentifier)
	}
	return st, nil
}

// Write atomically replaces the state.json under worktreePath with the
// given State. Creates .agent/ when missing. The write is tmpfile +
// rename so a crash mid-write cannot leave a half-written file.
//
// LastUpdatedAt is overwritten with the current monotonic-millisecond
// timestamp so callers do not have to set it themselves.
func (s *Store) Write(worktreePath string, st *State) error {
	if st == nil {
		return errors.New("runtime/state: nil state")
	}
	mu := s.lockFor(worktreePath)
	mu.Lock()
	defer mu.Unlock()
	return s.writeLocked(worktreePath, st)
}

// writeLocked is Write without the per-worktree mutex acquire — used
// internally by Update which already holds the lock.
func (s *Store) writeLocked(worktreePath string, st *State) error {
	st.LastUpdatedAt = time.Now().UnixMilli()
	body, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("runtime/state: marshal: %w", err)
	}
	dir := filepath.Join(worktreePath, AgentDirName)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("runtime/state: mkdir %q: %w", dir, err)
	}

	final := filepath.Join(dir, StateFileName)
	tmp, err := os.CreateTemp(dir, StateFileName+".tmp-*")
	if err != nil {
		return fmt.Errorf("runtime/state: create tmp: %w", err)
	}
	tmpName := tmp.Name()
	closed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		_ = os.Remove(tmpName)
	}()
	if _, err := tmp.Write(body); err != nil {
		return fmt.Errorf("runtime/state: write tmp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("runtime/state: sync tmp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("runtime/state: close tmp: %w", err)
	}
	closed = true
	if err := os.Rename(tmpName, final); err != nil {
		return fmt.Errorf("runtime/state: rename: %w", err)
	}
	return nil
}

// Update reads the current state, applies fn, and writes the result —
// all under the per-worktree mutex so concurrent updates from the same
// process are serialized. fn may not return nil for *State; doing so
// is treated as "no change".
//
// When the state file does not exist, fn is called with a non-nil
// zero-value *State so callers can populate it on first run.
//
// Returns the post-update *State on success.
func (s *Store) Update(worktreePath string, fn func(*State) error) (*State, error) {
	mu := s.lockFor(worktreePath)
	mu.Lock()
	defer mu.Unlock()

	st, err := s.Read(worktreePath)
	switch {
	case errors.Is(err, ErrNotFound):
		st = &State{}
	case err != nil && !errors.Is(err, ErrMalformed):
		return nil, err
	case errors.Is(err, ErrMalformed):
		// Malformed file recovers to a zero-value State; the runner
		// will overwrite it with a fresh document.
		st = &State{}
	}
	if err := fn(st); err != nil {
		return nil, err
	}
	if err := s.writeLocked(worktreePath, st); err != nil {
		return nil, err
	}
	return st, nil
}
