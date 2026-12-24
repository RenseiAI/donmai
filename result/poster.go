package result

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/runtime/conversation"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/workarea"
)

// DefaultMaxAttempts is the legacy 3-attempt pattern from
// `apiRequestWithError` in worker-runner.ts. Exposed for tests that
// want to assert "did we retry" semantics.
const DefaultMaxAttempts = 3

// DefaultBaseDelay is the base delay for exponential backoff between
// attempts. Backoff is `BaseDelay * 2^(n-1)` — same shape as the legacy
// 1s / 2s / 4s sequence.
const DefaultBaseDelay = time.Second

// Poster posts an [agent.Result] back to the configured control-plane API. The zero
// value is not usable — use [NewPoster].
//
// Posters are safe for concurrent use; all fields are read-only after
// construction.
type Poster struct {
	// platformURL is the base URL of the platform (e.g.
	// "https://platform.example.com" or "http://127.0.0.1:3010"). Path joining
	// uses the URL package to avoid double-slash bugs.
	platformURL *url.URL

	// authToken is the worker bearer token (runtime_jwt or registration
	// token). Sent in the Authorization header.
	authToken string

	// workerID is the calling worker's id. The platform's status
	// endpoint requires it in the request body for ownership checks.
	workerID string

	// credentialProvider supplies fresh worker credentials before post calls.
	// This lets long-running child processes pick up daemon-side runtime-token
	// refreshes instead of posting with the expired JWT they started with.
	credentialProvider CredentialProvider

	// httpClient is the HTTP client used for both calls. Defaults to
	// &http.Client{Timeout: 30s}.
	httpClient *http.Client

	// maxAttempts caps the retry count for transient failures.
	maxAttempts int

	// baseDelay is the base delay for exponential backoff.
	baseDelay time.Duration

	// now returns "now"; injectable for deterministic tests of the
	// backoff sleep.
	now func() time.Time

	// receiverKey is the stable opaque identity stored in the Donmai outbox.
	receiverKey string
}

// Options configure a [Poster].
type Options struct {
	// PlatformURL is the base URL of the platform. Required.
	PlatformURL string

	// AuthToken is the worker bearer token. Required for all
	// non-localhost platform deployments.
	AuthToken string

	// WorkerID identifies the calling worker; required because the
	// platform's status endpoint validates it against the session's
	// owner before accepting transitions.
	WorkerID string

	// CredentialProvider returns the latest worker id + auth token. Empty
	// fields fall back to WorkerID/AuthToken.
	CredentialProvider CredentialProvider

	// HTTPClient overrides the default 30s-timeout client. Optional.
	HTTPClient *http.Client

	// MaxAttempts overrides DefaultMaxAttempts. Values < 1 fall back to
	// DefaultMaxAttempts.
	MaxAttempts int

	// BaseDelay overrides DefaultBaseDelay. Values < 0 fall back to
	// DefaultBaseDelay; a zero value disables sleep between retries
	// (handy in tests).
	BaseDelay time.Duration

	// Now overrides time.Now for deterministic tests. Optional.
	Now func() time.Time

	// ReceiverKey is the stable receiver configuration identity. Empty assigns a
	// new opaque key; callers that need restart replay should persist and reuse it.
	ReceiverKey string
}

// RuntimeCredentials are the bearer-token credentials needed for platform
// result-post requests. Empty fields fall back to the Poster defaults.
type RuntimeCredentials struct {
	WorkerID  string
	AuthToken string
}

// CredentialProvider returns the freshest worker runtime credentials available
// to the caller. Implementations should be cheap and concurrency-safe.
type CredentialProvider func(context.Context) (RuntimeCredentials, error)

// NewPoster constructs a Poster from opts. Returns an error when the
// required PlatformURL is missing or unparseable. Optional fields fall
// through to their defaults.
func NewPoster(opts Options) (*Poster, error) {
	if strings.TrimSpace(opts.PlatformURL) == "" {
		return nil, errors.New("result: PlatformURL is required")
	}
	u, err := url.Parse(opts.PlatformURL)
	if err != nil {
		return nil, fmt.Errorf("result: parse PlatformURL: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("result: PlatformURL %q must include scheme and host", opts.PlatformURL)
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	maxAttempts := opts.MaxAttempts
	if maxAttempts < 1 {
		maxAttempts = DefaultMaxAttempts
	}
	delay := opts.BaseDelay
	if delay < 0 {
		delay = DefaultBaseDelay
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	receiverKey := opts.ReceiverKey
	if receiverKey == "" {
		receiverKey, err = workarea.NewGeneratedID("rcv_")
		if err != nil {
			return nil, err
		}
	} else if !validReceiverKey(receiverKey) {
		return nil, errors.New("result: ReceiverKey must use rcv_<32 lowercase hex>")
	}
	return &Poster{
		platformURL:        u,
		authToken:          opts.AuthToken,
		workerID:           opts.WorkerID,
		credentialProvider: opts.CredentialProvider,
		httpClient:         hc,
		maxAttempts:        maxAttempts,
		baseDelay:          delay,
		now:                now,
		receiverKey:        receiverKey,
	}, nil
}

func validReceiverKey(value string) bool {
	if len(value) != len("rcv_")+32 || !strings.HasPrefix(value, "rcv_") {
		return false
	}
	for _, char := range value[len("rcv_"):] {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

// completionRequest is the wire body for POST /api/sessions/<id>/completion.
type completionRequest struct {
	WorkerID string `json:"workerId,omitempty"`
	Summary  string `json:"summary"`
	// Result carries the typed terminal outcome alongside the human summary.
	// Consumers use it to distinguish unsuccessful work even when the summary
	// is synthesized or otherwise contains no machine-readable verdict.
	Result string `json:"result"`
}

// statusRequest is the wire body for POST /api/sessions/<id>/status.
//
// The base fields (workerId, status, providerSessionId, worktreePath, error,
// cost) match the platform handler's StatusRequestBody interface
// (route.ts handleStatusPOST). The additive failureMode + summary fields are
// NOT part of that interface — the platform's lifecycle-hook wrappers
// (session-lifecycle-hooks.ts) re-parse the request body INDEPENDENTLY via
// their own SessionStatusBody type clone (cloned.json()), so these two fields
// reach the platform through that separate read path, not the handler's
// StatusRequestBody. Keep both reader sides in mind when changing field names:
// the handler could add strict StatusRequestBody validation without ever
// seeing failureMode/summary.
type statusRequest struct {
	// ResumeOutcome is a successor's resume outcome. It rides every status
	// post of the session, terminal included, so a receiver that dropped an
	// earlier report still learns it.
	ResumeOutcome     *conversation.StatusOutcome `json:"resumeOutcome,omitempty"`
	GenerationIDs     []string                    `json:"generationIds,omitempty"`
	WorkerID          string                      `json:"workerId"`
	Status            string                      `json:"status"`
	ProviderSessionID string                      `json:"providerSessionId,omitempty"`
	WorktreePath      string                      `json:"worktreePath,omitempty"`
	Error             *errorEnvelope              `json:"error,omitempty"`
	TotalCostUsd      float64                     `json:"totalCostUsd,omitempty"`
	InputTokens       int64                       `json:"inputTokens,omitempty"`
	OutputTokens      int64                       `json:"outputTokens,omitempty"`
	Model             string                      `json:"model,omitempty"`
	// CacheReadTokens is the cache-read token count carried from
	// CostData.CachedInputTokens. Additive and backward-compatible:
	// omitted when zero, so an old receiver that ignores the key still
	// parses the body.
	CacheReadTokens int64 `json:"cacheReadTokens,omitempty"`
	// CacheWriteTokens is the cache-write (cache creation) token count
	// carried from CostData.CacheWriteTokens. Same additive contract.
	CacheWriteTokens int64 `json:"cacheWriteTokens,omitempty"`
	// CacheWrite5mTokens and CacheWrite1hTokens split CacheWriteTokens by
	// cache lifetime. Subsets of CacheWriteTokens, omitted when the
	// provider does not report the split.
	CacheWrite5mTokens int64 `json:"cacheWrite5mTokens,omitempty"`
	CacheWrite1hTokens int64 `json:"cacheWrite1hTokens,omitempty"`
	// ReasoningTokens is the reasoning token count inside OutputTokens
	// (see CostData), carried for observability only — never added to
	// totals. Same additive contract.
	ReasoningTokens int64 `json:"reasoningTokens,omitempty"`

	// FailureMode carries the runner's structural failure classification
	// (e.g. "agent-blocked") so the platform routes on the authoritative
	// signal instead of scanning the human-readable error text. Additive
	// and backward-compatible: omitted when empty.
	FailureMode string `json:"failureMode,omitempty"`

	// Summary is the short human-readable session summary. The platform's
	// lifecycle hooks read it on the status path; additive and omitted when
	// empty.
	Summary string `json:"summary,omitempty"`

	// Result carries the runner's parsed WORK_RESULT verdict ("passed" |
	// "failed" | "unknown") so the platform's exit event uses the child's
	// reported result directly instead of re-deriving it from a marker
	// scan over Summary. Without it, a provider whose terminal event has
	// no message text (codex) posts an empty summary and the exit event
	// falls back to result=unknown even though the runner already
	// classified the verdict (2026-06-10 codex qa/acceptance rehearsals).
	// Additive; omitted when empty.
	Result string `json:"result,omitempty"`

	// ResultMarker is the durable HTML-comment marker form of Result
	// ("<!-- WORK_RESULT:passed -->"). The platform's lifecycle hooks
	// treat it as first-priority durable evidence for the exit event's
	// verdict. Only definitive verdicts (passed/failed/blocked) render a
	// marker; "unknown" stays empty so the platform's marker scan never
	// sees a non-verdict. Additive; omitted when empty.
	ResultMarker string `json:"resultMarker,omitempty"`

	// CommitSHA and PullRequestURL are the correlation keys for the
	// orchestration-owned durable CI wait
	// (ADR-2026-06-10-durable-ci-wait.md). The runner captures the
	// worktree's head commit at envelope-build time (after tail recovery
	// and the backstop, both of which may add commits); the platform
	// stamps both onto the session-exit event (headSha / pullRequestUrl)
	// so a CI gate can bind workflow_run.completed events to this
	// session's pushed head. Additive; omitted when empty — old
	// platforms ignore them.
	CommitSHA      string `json:"commitSha,omitempty"`
	PullRequestURL string `json:"pullRequestUrl,omitempty"`

	// BaseSHA is the provision-time commit the session workarea was created
	// from (agent.Result.BaseSHA): the exact tip selected by the explicit
	// BaseRef at launch. Empty when no explicit-base receipt was produced;
	// omitted for mixed-version compatibility — old platforms ignore it.
	// Never paths, URLs, or fetch timing; one scalar beside CommitSHA.
	BaseSHA string `json:"baseSha,omitempty"`

	// Manifest is the structured turn-result manifest the agent wrote to
	// `.agent/turn-result.json` (W3 — deterministic turn outcome), when one was
	// present + valid. The platform's `applyTurnManifest` route consumes the
	// whole object (idempotent by content hash) as the authoritative turn
	// verdict + summary + artifacts, in preference to re-deriving them from the
	// scraped marker / scalar fields above. Additive + back-compat: omitted
	// (nil) when no manifest was written, and an old platform that does not
	// read it simply ignores the extra field. The scalar fields
	// (result/resultMarker/summary/pullRequestUrl/commitSha) are still sent so
	// the lock-step rollout works either direction: a new runner against an old
	// platform degrades to the scalars, an old runner against a new platform
	// posts no manifest and the platform falls back to the scalars/marker scan.
	Manifest *agent.TurnManifest `json:"manifest,omitempty"`

	// ReviewVerdict is the structured review outcome for review work
	// (qa/acceptance): one of APPROVE | APPROVE_WITH_FOLLOWUPS |
	// REQUEST_CHANGES. It rides next to Result so graders, the scorecard
	// and reviewer calibration can read it without scraping prose.
	// Additive; omitted when empty — old platforms ignore it.
	ReviewVerdict string `json:"reviewVerdict,omitempty"`

	// ContinuationOutcome classifies a completed continue-mode run that
	// delivered no new pull request work: "no_op" when a passed turn left
	// the continued pull request unchanged, "fixed_in_place" when a passed
	// turn left the run's own delivered code on a pull request that was
	// already a draft before the run started. Additive; omitted when
	// empty — old platforms ignore it.
	ContinuationOutcome string `json:"continuationOutcome,omitempty"`

	// DeliveryOutcome classifies the delivery step when a session finished
	// without opening a pull request (for example "no_changes" when the
	// session branch had zero commits beyond its base). Additive; omitted
	// when empty — old platforms ignore it.
	DeliveryOutcome agent.DeliveryOutcome `json:"deliveryOutcome,omitempty"`

	// TerminalWorkareaLease is the immutable path-free descriptor proving the
	// successful workarea is durably retained before this status can trigger
	// downstream verification.
	TerminalWorkareaLease *workarea.TerminalLeaseProjection `json:"terminalWorkareaLease,omitempty"`

	// TerminalArchiveReference is the separately versioned committed-archive
	// recovery reference. It carries the exact archive identity and digest
	// beside the closed four-field lease projection above, which is never
	// extended. Additive; omitted when the archive has not committed yet or
	// the receiver predates the contract — old platforms ignore it.
	TerminalArchiveReference *workarea.TerminalArchiveReference `json:"terminalArchiveReference,omitempty"`

	// ContextPack is the sanitized negotiated-document diagnostic for the
	// pack materialized before the first executor turn: included paths,
	// byte counts and digests plus excluded paths with sanitized reasons.
	// Document bytes never appear here. Additive; omitted when no carrier
	// was materialized — old platforms ignore it.
	ContextPack *workarea.ContextPackReport `json:"contextPack,omitempty"`

	// ExecutionSecurityRefusal is the typed pre-spawn refusal of a session
	// refused for its stamped execution-security levels (closed code plus
	// the dimensions it names), paired with failureMode
	// "execution-security". Additive; omitted for every other result.
	ExecutionSecurityRefusal *agent.ExecutionSecurityRefusal `json:"executionSecurityRefusal,omitempty"`

	// TurnContinuations counts the follow-up prompts the runner sent because
	// a turn ended before the work was finished (continuations after an early
	// stop, retries after a provider error), so the session's record shows how
	// many were used. Additive; omitted when none was needed.
	TurnContinuations *agent.TurnContinuations `json:"turnContinuations,omitempty"`

	// MessageTurns counts the turns that messages for the session started in
	// this run. Additive; omitted when there was none — old platforms ignore
	// it.
	MessageTurns int `json:"messageTurns,omitempty"`

	// PreparationSeconds is how long the session spent preparing before
	// the agent started: workarea provisioning, dependency installs and
	// prompt assembly, in whole seconds. Additive; omitted when the
	// result recorded none — old platforms ignore it.
	PreparationSeconds int64 `json:"preparationSeconds,omitempty"`

	// DependencyPreparation is the bounded per-ecosystem dependency-install
	// outcome retained from the runner's preparation phase. It is a closed
	// per-ecosystem object ({"pnpm": <outcome>, "go": <outcome>}, keys
	// only for detected ecosystems) with the closed outcome vocabulary
	// ready, failed, timed_out, skipped_read_only, skipped_security.
	// Additive; omitted when the result recorded none (no detected
	// ecosystem or a result that predates the report) — old platforms
	// ignore it.
	DependencyPreparation *agent.DependencyPreparation `json:"dependencyPreparation,omitempty"`

	// BudgetBreach names the session budget cap the runner stopped the
	// session at: the failure reason on a failed session, and on a completed
	// one the flag that the delivered work ran over its budget. Additive;
	// omitted when the session stayed within its budget.
	BudgetBreach *agent.BudgetBreach `json:"budgetBreach,omitempty"`

	// Resumable reports whether a retry of the failed session loses no work:
	// its work is on ResumeCheckpoint, or it left nothing to preserve.
	// Additive; omitted when false.
	Resumable bool `json:"resumable,omitempty"`

	// ResumeCheckpoint identifies the branch + head commit the platform can
	// resume from after a retryable failure. Additive; omitted when nil.
	ResumeCheckpoint *agent.ResumeCheckpoint `json:"resumeCheckpoint,omitempty"`

	// WIPRef preserves unpublished work. Additive; old platforms ignore it.
	WIPRef *agent.WIPRef `json:"wipRef,omitempty"`

	// PostSessionWarnings reports non-fatal terminal warnings. Additive; old platforms ignore it.
	PostSessionWarnings []string `json:"postSessionWarnings,omitempty"`

	// UpstreamError carries the model endpoint's structured refusal or
	// throttle (HTTP status, provider code, truncated provider message,
	// reset time) on a session that failed because the endpoint refused
	// it, so the control plane can tell "quota exhausted" from "key
	// rejected" from "server error". Additive; omitted on every run
	// without an endpoint error — old platforms ignore it.
	UpstreamError *agent.UpstreamError `json:"upstreamError,omitempty"`

	// FinalProvider names the provider the session's model calls last
	// identified from native response evidence
	// (LlmCallEvent.ResponseModelProvider) — the provider the wire
	// response itself named. FinalModel is the served model id paired
	// with it, and ProviderAttempts totals the serving attempts behind
	// the session's calls (1 per model request, summed over calls that
	// reported; zero means no call reported). Empty when no call carried
	// response-provider evidence — never the configured selection
	// (LlmCallEvent.System), which names the admitted entry even on a
	// gateway-routed session. Additive; omitted when empty/zero — old
	// platforms ignore them.
	FinalProvider    string `json:"finalProvider,omitempty"`
	FinalModel       string `json:"finalModel,omitempty"`
	ProviderAttempts int    `json:"providerAttempts,omitempty"`

	// ToolCalls counts the tool calls the session made across every
	// stream: the initial turn, injected turns, continuations and
	// in-session retries. Always serialized (no omitempty) so a zero
	// reads as "did nothing" rather than unknown.
	ToolCalls int `json:"toolCalls"`

	// ExitCode is the headless process exit when one existed. Nil when no
	// process existed or the harness reported none. Additive; omitted
	// when nil — old platforms ignore it.
	ExitCode *int `json:"exitCode,omitempty"`

	// OutputTail is the redacted, bounded diagnostic tail of a failed
	// headless run. Additive; omitted when empty — old platforms
	// ignore it.
	OutputTail string `json:"outputTail,omitempty"`

	// FailurePhase names where a failure was decided (for example
	// "spawn", "provision" or "stream"). Additive; omitted when
	// empty — old platforms ignore it.
	FailurePhase string `json:"failurePhase,omitempty"`

	// FailureDecidedBy names who decided a failure (for example
	// "runner"). Additive; omitted when empty — old platforms ignore
	// it.
	FailureDecidedBy string `json:"failureDecidedBy,omitempty"`

	// FailureCode is a short stable code for the cause within failureMode
	// (for example "policy-extension-slow-start"). Additive; omitted when
	// empty — old platforms ignore it.
	FailureCode string `json:"failureCode,omitempty"`

	// SeatState is the seat's final three-axis report: session presence,
	// activity with its decided-by rung, resumability, plus the
	// orthogonal needs-input count and reason. Additive; omitted when
	// nil so a runner that does not track seat state stays
	// byte-identical — old platforms ignore it.
	SeatState *SeatStateReport `json:"seatState,omitempty"`

	// SeatSummary folds the session's seat report into heartbeat-sized
	// axis counts. Present exactly when SeatState is; currently always
	// the single-seat fold, kept as a summary so heartbeat and receipt
	// readers share one shape.
	SeatSummary *SeatStateSummary `json:"seatSummary,omitempty"`

	// ChatReadiness is the optional per-session chat-readiness report for
	// running interactive sessions. Terminal posts never set it, so the
	// terminal wire stays byte-identical; old receivers ignore the key.
	ChatReadiness *afclient.SessionChatReadiness `json:"chatReadiness,omitempty"`
}

// runningStatusRequest is the wire body for running status posts carrying
// chat readiness. Additive and best-effort; failures never fail the session.
type runningStatusRequest struct {
	ResumeOutcome *conversation.StatusOutcome    `json:"resumeOutcome,omitempty"`
	WorkerID      string                         `json:"workerId"`
	Status        string                         `json:"status"`
	ChatReadiness *afclient.SessionChatReadiness `json:"chatReadiness,omitempty"`
}

// PostRunningChatReadiness posts one best-effort running status carrying chat
// readiness. Single attempt, no retry: failures return for the caller to
// swallow so a readiness outage never fails the session.
func (p *Poster) PostRunningChatReadiness(ctx context.Context, sessionID string, readiness *afclient.SessionChatReadiness) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("result: sessionID is required")
	}
	creds := p.credentials(ctx)
	payload, err := json.Marshal(runningStatusRequest{
		ResumeOutcome: conversation.StatusOutcomeFor(sessionID),
		WorkerID:      creds.WorkerID, Status: "running", ChatReadiness: readiness,
	})
	if err != nil {
		return fmt.Errorf("marshal running status body: %w", err)
	}
	return p.doOnce(ctx, p.urlFor(fmt.Sprintf("/api/sessions/%s/status", sessionID)), payload, creds.AuthToken)
}

// SeatStateSummary is the single-seat fold of a terminal seat report:
// each axis count is 0 or 1, summing to Total 1.
type SeatStateSummary struct {
	Total               int `json:"total"`
	SessionPresent      int `json:"sessionPresent,omitempty"`
	SessionDetached     int `json:"sessionDetached,omitempty"`
	SessionExited       int `json:"sessionExited,omitempty"`
	SessionAbsent       int `json:"sessionAbsent,omitempty"`
	SessionUnknown      int `json:"sessionUnknown,omitempty"`
	ActivityWorking     int `json:"activityWorking,omitempty"`
	ActivityIdle        int `json:"activityIdleAtPrompt,omitempty"`
	ActivityUnknown     int `json:"activityUnknown,omitempty"`
	Resumable           int `json:"resumable,omitempty"`
	FreshOnly           int `json:"freshOnly,omitempty"`
	ResumabilityUnknown int `json:"resumabilityUnknown,omitempty"`
	NeedsInput          int `json:"needsInput,omitempty"`
}

// errorEnvelope mirrors the shape the platform expects under
// `body.error`: `{ message: string }`. Other fields are ignored by the
// status handler and intentionally omitted.
type errorEnvelope struct {
	Message string `json:"message"`
}

// PostOptions carries additive terminal-status fields that are not part of the
// provider-owned agent.Result.
type PostOptions struct {
	TerminalWorkareaLease *workarea.TerminalLeaseProjection
	// TerminalArchiveReference is the committed-archive recovery reference,
	// emitted only after the archive bytes and manifest commit. Nil omits
	// the key so a run without a committed archive stays byte-identical.
	TerminalArchiveReference *workarea.TerminalArchiveReference
	// ContextPack is the sanitized negotiated-document diagnostic for the
	// pack materialized before the first executor turn. Nil omits the key
	// so a run without a pack stays byte-identical.
	ContextPack *workarea.ContextPackReport
	// SeatState is the seat's final three-axis report (session presence,
	// activity with its decided-by rung, resumability, plus the
	// orthogonal needs-input signal). Nil omits the receipt keys so a
	// runner that does not track seat state stays byte-identical.
	SeatState *SeatStateReport `json:"-"`
}

// SeatStateReport is the result package's wire mirror of one seat's
// three-axis report. It duplicates the vocabulary (not the type) so this
// package stays free of the daemon import: the daemon-side collector maps
// its own report onto this shape when it posts a terminal receipt.
type SeatStateReport struct {
	// Session is the presence axis: present | detached | exited | absent |
	// unknown.
	Session string `json:"session"`
	// Activity is the liveness axis: working | idle_at_prompt | unknown.
	Activity string `json:"activity"`
	// DecidedBy names the evidence rung that decided Activity.
	DecidedBy string `json:"decidedBy,omitempty"`
	// Resumability is the continuation axis: resumable | fresh_only |
	// unknown.
	Resumability string `json:"resumability"`
	// NeedsInputCount is the orthogonal input count; NeedsInputReason
	// names why. Both omitted when zero/empty — never a state.
	NeedsInputCount  int    `json:"needsInputCount,omitempty"`
	NeedsInputReason string `json:"needsInputReason,omitempty"`
}

// PostOutcome preserves which half of the completion/status exchange failed.
// StatusObserved is the durable outbox observation signal; completion comments
// are ancillary and may fail independently.
type PostOutcome struct {
	CompletionErr error
	StatusErr     error
}

// StatusObserved reports whether the receiver durably accepted terminal status.
func (o PostOutcome) StatusObserved() bool { return o.StatusErr == nil }

// Err combines the two exchange errors using the legacy Post error shape.
func (o PostOutcome) Err() error {
	switch {
	case o.CompletionErr == nil && o.StatusErr == nil:
		return nil
	case o.CompletionErr != nil && o.StatusErr != nil:
		return errors.Join(
			fmt.Errorf("completion: %w", o.CompletionErr),
			fmt.Errorf("status: %w", o.StatusErr),
		)
	case o.CompletionErr != nil:
		return fmt.Errorf("completion: %w", o.CompletionErr)
	default:
		return fmt.Errorf("status: %w", o.StatusErr)
	}
}

// ReceiverKey returns the stable opaque outbox receiver identity.
func (p *Poster) ReceiverKey() string { return p.receiverKey }

// TerminalStatusEndpoint returns the current endpoint registered separately
// from the immutable outbox record.
func (p *Poster) TerminalStatusEndpoint(sessionID string) string {
	return p.urlFor(fmt.Sprintf("/api/sessions/%s/status", sessionID))
}

// PrepareTerminalStatusBody captures the complete immutable status body once.
// Header authorization remains fresh per send, but replay never reconstructs or
// changes body fields such as workerId.
func (p *Poster) PrepareTerminalStatusBody(ctx context.Context, sessionID string, r agent.Result, projection *workarea.TerminalLeaseProjection) ([]byte, error) {
	return p.PrepareTerminalStatusBodyWithOptions(ctx, sessionID, r, PostOptions{TerminalWorkareaLease: projection})
}

// PrepareTerminalStatusBodyWithOptions captures the complete immutable status
// body once, including the additive committed-archive recovery reference when
// present. Header authorization remains fresh per send, but replay never
// reconstructs or changes body fields such as workerId.
func (p *Poster) PrepareTerminalStatusBodyWithOptions(ctx context.Context, sessionID string, r agent.Result, opts PostOptions) ([]byte, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, errors.New("result: sessionID is required")
	}
	if r.Status == "" {
		return nil, errors.New("result: agent.Result.Status is required")
	}
	body := buildStatusRequest(p.credentials(ctx), r, opts)
	body.ResumeOutcome = conversation.StatusOutcomeFor(sessionID)
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal terminal status body: %w", err)
	}
	return payload, nil
}

// WorkerExitedWithoutResultFailureMode is the failure mode carried by the
// fallback terminal record written after a worker's process group was proved
// gone without a terminal status of its own. It is a stable wire string: the
// platform routes a seat that died with its worker distinctly from work the
// worker itself reported as failed.
const WorkerExitedWithoutResultFailureMode = "worker_exited_without_result"

// PrepareWorkerExitedWithoutResultBody captures the fallback terminal status
// body for a worker that exited without posting a result. Unlike
// PrepareTerminalStatusBody — which freezes the calling worker's own fresh
// credentials into the body — the worker identity here is explicit: the body
// names the dead worker, and header authorization stays fresh per send. The
// payload is fully deterministic in its inputs so the first-writer-wins
// outbox compare is stable across writers.
func (p *Poster) PrepareWorkerExitedWithoutResultBody(sessionID, workerID string, projection *workarea.TerminalLeaseProjection) ([]byte, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, errors.New("result: sessionID is required")
	}
	if strings.TrimSpace(workerID) == "" {
		return nil, errors.New("result: workerID is required")
	}
	body := buildStatusRequest(RuntimeCredentials{WorkerID: workerID}, agent.Result{
		Status: "failed", FailureMode: WorkerExitedWithoutResultFailureMode,
		Summary: "Worker exited without posting a terminal result.",
	}, PostOptions{TerminalWorkareaLease: projection})
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal fallback terminal status body: %w", err)
	}
	return payload, nil
}

// PostPreparedOutcome sends the ancillary completion request and the exact
// retained terminal-status body.
func (p *Poster) PostPreparedOutcome(ctx context.Context, sessionID string, r agent.Result, body []byte) PostOutcome {
	if len(body) == 0 {
		return PostOutcome{StatusErr: errors.New("result: prepared terminal status body is required")}
	}
	return PostOutcome{
		CompletionErr: p.postCompletion(ctx, sessionID, r),
		StatusErr:     p.doRetriedBytes(ctx, fmt.Sprintf("/api/sessions/%s/status", sessionID), body),
	}
}

// ReplayTerminalStatus sends the exact retained bytes through this receiver's
// current session endpoint while resolving fresh header credentials.
func (p *Poster) ReplayTerminalStatus(ctx context.Context, sessionID, receiverKey string, body []byte) error {
	if receiverKey != p.receiverKey {
		return fmt.Errorf("result: receiver key %q is not configured", receiverKey)
	}
	return p.doRetriedBytes(ctx, fmt.Sprintf("/api/sessions/%s/status", sessionID), body)
}

// TerminalStatusSender binds a session route for the provider-neutral outbox.
func (p *Poster) TerminalStatusSender(sessionID string) workarea.TerminalStatusSender {
	return func(ctx context.Context, receiverKey string, body []byte) error {
		return p.ReplayTerminalStatus(ctx, sessionID, receiverKey, body)
	}
}

// Post sends the runner's terminal [agent.Result] to the platform.
//
// Order matters: completion first, then status. The completion endpoint
// posts the human-readable Linear comment; the status endpoint
// transitions the FSM and triggers the cleanup chain (release claim,
// archive inbox, release issue lock, promote next pending work). Both
// are wrapped by the retry helper; a permanent (4xx) failure on
// completion does NOT block the status post — the runner still wants to
// release the session lock so the next worker can pick up.
//
// Errors:
//
//   - returns nil when both calls succeed.
//   - returns a wrapped [PermanentError] when a 4xx response is seen on
//     either call.
//   - returns a wrapped [TransientError] when retries are exhausted on
//     a transient failure (5xx, network, timeout). Caller should log
//     and treat as a soft failure.
//   - returns ctx.Err() when the context is cancelled.
//
// When both calls return errors, [errors.Join] combines them so
// downstream logs see the full picture.
func (p *Poster) Post(ctx context.Context, sessionID string, r agent.Result) error {
	return p.PostWithOptions(ctx, sessionID, r, PostOptions{})
}

// PostWithOptions sends a terminal result plus additive runner-owned status
// fields. Existing callers should continue using Post.
func (p *Poster) PostWithOptions(ctx context.Context, sessionID string, r agent.Result, opts PostOptions) error {
	return p.PostWithOptionsOutcome(ctx, sessionID, r, opts).Err()
}

// PostWithOptionsOutcome sends the exchange while preserving durable status
// observation independently from the ancillary completion comment.
func (p *Poster) PostWithOptionsOutcome(ctx context.Context, sessionID string, r agent.Result, opts PostOptions) PostOutcome {
	if strings.TrimSpace(sessionID) == "" {
		return PostOutcome{StatusErr: errors.New("result: sessionID is required")}
	}
	if r.Status == "" {
		return PostOutcome{StatusErr: errors.New("result: agent.Result.Status is required")}
	}
	return PostOutcome{
		CompletionErr: p.postCompletion(ctx, sessionID, r),
		StatusErr:     p.postStatus(ctx, sessionID, r, opts),
	}
}

func (p *Poster) credentials(ctx context.Context) RuntimeCredentials {
	creds := RuntimeCredentials{
		WorkerID:  p.workerID,
		AuthToken: p.authToken,
	}
	if p.credentialProvider == nil {
		return creds
	}
	fresh, err := p.credentialProvider(ctx)
	if err != nil {
		return creds
	}
	if fresh.WorkerID != "" {
		creds.WorkerID = fresh.WorkerID
	}
	if fresh.AuthToken != "" {
		creds.AuthToken = fresh.AuthToken
	}
	return creds
}

func (p *Poster) postCompletion(ctx context.Context, sessionID string, r agent.Result) error {
	summary := strings.TrimSpace(r.Summary)
	if summary == "" {
		// Synthesise a minimal summary so the platform-side Linear
		// comment is never empty (the handler 400s on missing summary).
		summary = synthSummary(r)
	}
	path := fmt.Sprintf("/api/sessions/%s/completion", sessionID)
	return p.doRetried(ctx, path, func(creds RuntimeCredentials) any {
		return completionRequest{
			WorkerID: creds.WorkerID,
			Summary:  summary,
			Result:   completionOutcome(r.Status),
		}
	})
}

// completionOutcome maps the runner's typed terminal status onto the
// completion wire vocabulary. Unknown non-completed statuses fail closed so
// they cannot be reported as successful work.
func completionOutcome(status string) string {
	if status == "completed" {
		return "success"
	}
	return "failure"
}

func (p *Poster) postStatus(ctx context.Context, sessionID string, r agent.Result, opts PostOptions) error {
	path := fmt.Sprintf("/api/sessions/%s/status", sessionID)
	return p.doRetried(ctx, path, func(creds RuntimeCredentials) any {
		body := buildStatusRequest(creds, r, opts)
		body.ResumeOutcome = conversation.StatusOutcomeFor(sessionID)
		return body
	})
}

// summarizeSeatState maps the runner-owned terminal record onto the
// receipt's seat-state mirror. The session axis is terminal by
// construction: the receipt exists because the harness published its last
// word, so the seat reports exited. Activity is unknown — the terminal
// record carries no arbiter evidence, and an inconclusive probe reports
// unknown rather than reconstructing one. Resumability follows the
// checkpoint evidence the runner already owns: a preserved checkpoint is
// resumable, an explicitly non-resumable failure with nothing preserved is
// fresh_only, and anything else is unknown.
func summarizeSeatState(r agent.Result) *SeatStateReport {
	if r.Status == "" {
		return nil
	}
	resumability := "unknown"
	switch {
	case r.ResumeCheckpoint != nil || r.Resumable:
		resumability = "resumable"
	case r.Status == "failed" && !r.Resumable && r.ResumeCheckpoint == nil:
		resumability = "fresh_only"
	}
	return &SeatStateReport{
		Session: "exited", Activity: "unknown", DecidedBy: "none",
		Resumability: resumability,
	}
}

// summarizeSeatSummary folds the terminal seat report into the shared
// single-seat summary shape. Nil exactly when summarizeSeatState is nil.
func summarizeSeatSummary(r agent.Result) *SeatStateSummary {
	report := summarizeSeatState(r)
	if report == nil {
		return nil
	}
	out := &SeatStateSummary{Total: 1, SessionExited: 1, ActivityUnknown: 1}
	switch report.Resumability {
	case "resumable":
		out.Resumable = 1
	case "fresh_only":
		out.FreshOnly = 1
	default:
		out.ResumabilityUnknown = 1
	}
	return out
}

func buildStatusRequest(creds RuntimeCredentials, r agent.Result, opts PostOptions) statusRequest {
	projection := opts.TerminalWorkareaLease
	archiveReference := opts.TerminalArchiveReference
	worktreePath := r.WorktreePath
	if projection != nil {
		// The terminal lease projection is the only externally visible workarea
		// locator. The exact host-local path remains in durable local lease state.
		worktreePath = ""
	}
	body := statusRequest{
		WorkerID: creds.WorkerID, Status: r.Status, ProviderSessionID: r.ProviderSessionID,
		Model:        r.Model,
		WorktreePath: worktreePath, FailureMode: r.FailureMode, Summary: strings.TrimSpace(r.Summary),
		Result: r.WorkResult, ResultMarker: workResultMarker(r.WorkResult), CommitSHA: r.CommitSHA,
		BaseSHA: r.BaseSHA, PullRequestURL: r.PullRequestURL, Manifest: r.Manifest, ReviewVerdict: r.ReviewVerdict,
		ContinuationOutcome:      r.ContinuationOutcome,
		DeliveryOutcome:          r.DeliveryOutcome,
		TerminalWorkareaLease:    projection,
		TerminalArchiveReference: archiveReference,
		ContextPack:              opts.ContextPack,
		ExecutionSecurityRefusal: r.ExecutionSecurityRefusal, TurnContinuations: r.TurnContinuations, MessageTurns: r.MessageTurns,
		PreparationSeconds: r.PreparationSeconds, DependencyPreparation: r.DependencyPreparation,
		BudgetBreach: r.BudgetBreach, Resumable: r.Resumable, ResumeCheckpoint: r.ResumeCheckpoint, WIPRef: r.WIPRef,
		PostSessionWarnings: r.PostSessionWarnings,
		UpstreamError:       agent.CanonicalUpstreamError(r.Upstream), ToolCalls: r.ToolCalls,
		FinalProvider: r.FinalProvider, FinalModel: r.FinalModel, ProviderAttempts: r.ProviderAttempts,
		SeatState: summarizeSeatState(r), SeatSummary: summarizeSeatSummary(r),
		GenerationIDs: r.GenerationIDs,
		ExitCode:      r.ExitCode, OutputTail: r.OutputTail,
		FailurePhase: r.FailurePhase, FailureDecidedBy: r.FailureDecidedBy, FailureCode: r.FailureCode,
	}
	if r.Cost != nil {
		body.TotalCostUsd = r.Cost.TotalCostUsd
		body.InputTokens = r.Cost.InputTokens
		body.OutputTokens = r.Cost.OutputTokens
		body.CacheReadTokens = r.Cost.CachedInputTokens
		body.CacheWriteTokens = r.Cost.CacheWriteTokens
		body.CacheWrite5mTokens = r.Cost.CacheWrite5mTokens
		body.CacheWrite1hTokens = r.Cost.CacheWrite1hTokens
		body.ReasoningTokens = r.Cost.ReasoningTokens
	}
	if r.Error != "" {
		body.Error = &errorEnvelope{Message: r.Error}
	}
	return body
}

// doRetried executes a POST against path with a per-attempt body, retrying
// transient failures up to p.maxAttempts. The buildBody callback is
// invoked once per attempt with the freshest [RuntimeCredentials] so a
// runtime-JWT refresh between attempts (e.g. after a 401 from an expired
// token) propagates into both the Authorization header and the request
// body's workerId field. Permanent (4xx) responses short-circuit the loop
// so we don't waste time pretending a misconfigured request will succeed
// on the next try.
func (p *Poster) doRetried(ctx context.Context, path string, buildBody func(RuntimeCredentials) any) error {
	endpoint := p.urlFor(path)

	var lastErr error
	for attempt := 1; attempt <= p.maxAttempts; attempt++ {
		// Re-resolve credentials before every attempt so a daemon-side
		// runtime-token refresh between retries propagates here. This is
		// the stale-JWT fix: long-running sessions whose initial JWT
		// expires mid-run would otherwise loop on a cached, dead token.
		creds := p.credentials(ctx)
		body := buildBody(creds)
		payload, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal body: %w", err)
		}
		err = p.doOnce(ctx, endpoint, payload, creds.AuthToken)
		if err == nil {
			return nil
		}
		lastErr = err

		var perm *PermanentError
		if errors.As(err, &perm) {
			return err
		}
		// Caller-cancelled context aborts immediately. We deliberately
		// do NOT short-circuit on http.Client.Timeout (which surfaces
		// as context.DeadlineExceeded too) — that's a per-attempt
		// timeout we DO want to retry. Distinguish via ctx.Err().
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if attempt < p.maxAttempts {
			if waitErr := p.sleep(ctx, attempt); waitErr != nil {
				return waitErr
			}
		}
	}
	return &TransientError{
		Attempts: p.maxAttempts,
		Last:     lastErr,
	}
}

func (p *Poster) doRetriedBytes(ctx context.Context, path string, payload []byte) error {
	endpoint := p.urlFor(path)
	var lastErr error
	for attempt := 1; attempt <= p.maxAttempts; attempt++ {
		creds := p.credentials(ctx)
		err := p.doOnce(ctx, endpoint, payload, creds.AuthToken)
		if err == nil {
			return nil
		}
		lastErr = err
		var permanent *PermanentError
		if errors.As(err, &permanent) {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if attempt < p.maxAttempts {
			if err := p.sleep(ctx, attempt); err != nil {
				return err
			}
		}
	}
	return &TransientError{Attempts: p.maxAttempts, Last: lastErr}
}

// doOnce performs a single POST against endpoint with payload. Returns
// a [PermanentError] for 4xx responses and a transient error for 5xx /
// network failures.
func (p *Poster) doOnce(ctx context.Context, endpoint string, payload []byte, authToken string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if authToken != "" {
		req.Header.Set("Authorization", "Bearer "+authToken)
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		// Network-level failure (DNS, connection refused, timeout) —
		// treated as transient.
		return fmt.Errorf("http: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// Drain body so the connection can be reused.
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	// Read up to 4 KiB of the response body for the error message.
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	bodyText := strings.TrimSpace(string(bodyBytes))

	if resp.StatusCode == http.StatusUnauthorized {
		// Retryable — the credential provider may have a fresher token
		// than the one we just sent. The next attempt re-resolves
		// credentials before the request, so a daemon-side runtime-JWT
		// refresh mid-session is picked up automatically.
		return fmt.Errorf("http 401 unauthorized: %s", bodyText)
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return &PermanentError{
			StatusCode: resp.StatusCode,
			Body:       bodyText,
		}
	}
	return fmt.Errorf("http %d: %s", resp.StatusCode, bodyText)
}

// sleep waits the backoff duration before attempt n+1 (1-indexed). It
// honours context cancellation so a cancelled run aborts immediately.
func (p *Poster) sleep(ctx context.Context, attempt int) error {
	if p.baseDelay == 0 {
		return nil
	}
	d := p.baseDelay << (attempt - 1) // 1s, 2s, 4s, ...
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// urlFor joins p.platformURL with path. Reuses the parsed URL so we
// never hit the http.NewRequest URL-parser path twice.
func (p *Poster) urlFor(path string) string {
	cp := *p.platformURL
	cp.Path = strings.TrimRight(cp.Path, "/") + path
	return cp.String()
}

// workResultMarker renders the durable HTML-comment marker for a parsed
// WORK_RESULT verdict. Only definitive verdicts get a marker — "unknown"
// (and anything unrecognised) returns "" so downstream marker scans never
// match on a non-verdict.
func workResultMarker(workResult string) string {
	switch workResult {
	case "passed", "failed", "blocked":
		return "<!-- WORK_RESULT:" + workResult + " -->"
	default:
		return ""
	}
}

// synthSummary builds a minimal completion-comment summary from a
// Result when the runner did not provide one. Keeps the platform's
// Linear-comment chain non-empty.
func synthSummary(r agent.Result) string {
	switch r.Status {
	case "completed":
		if r.PullRequestURL != "" {
			return fmt.Sprintf("Session completed. PR: %s", r.PullRequestURL)
		}
		return "Session completed."
	case "failed":
		if r.Error != "" {
			return fmt.Sprintf("Session failed: %s", r.Error)
		}
		return "Session failed."
	case "stopped":
		return "Session stopped."
	default:
		return fmt.Sprintf("Session ended with status %q.", r.Status)
	}
}
