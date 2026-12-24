package activity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/RenseiAI/donmai/runtime/conversation"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/agent/present"
)

// Default values for [Config]. Exposed so callers can tune individual
// knobs without re-deriving the rest.
const (
	// DefaultQueueSize is the bounded send-queue capacity. Sized so the
	// runner can buffer one tool-heavy minute (~256 events at typical
	// AssistantText + ToolUse cadence) before the queue starts dropping
	// on backpressure.
	DefaultQueueSize = 256

	// DefaultMaxRetries is the per-event HTTP retry budget. After the
	// limit the event is dropped with a warn log; we never re-queue —
	// the platform's activity table is best-effort observability.
	DefaultMaxRetries = 5

	// DefaultInitialBackoff is the first-retry sleep; subsequent
	// retries double up to MaxBackoff. Matches result.Poster's pattern
	// (1s base, exponential), but tighter on the floor because activity
	// events are higher-volume.
	DefaultInitialBackoff = 250 * time.Millisecond

	// DefaultMaxBackoff caps the exponential backoff for a single
	// event's retry loop.
	DefaultMaxBackoff = 5 * time.Second

	// DefaultHTTPTimeout is the per-request timeout used when the
	// caller does not inject an [http.Client]. Activity posts are tiny;
	// 5s is generous.
	DefaultHTTPTimeout = 5 * time.Second

	// DefaultStopDrainTimeout caps how long Stop waits for in-flight
	// jobs to drain before the worker goroutine returns.
	DefaultStopDrainTimeout = 2 * time.Second

	// MaxToolSummaryChars caps the activity content for ToolUseEvent /
	// ToolResultEvent so the platform's activity buffer doesn't grow
	// unbounded on noisy tool outputs.
	MaxToolSummaryChars = 200

	// DefaultMaxToolOutputChars caps ToolResultEvent.Content forwarded
	// as toolOutput when Config.MaxToolOutputChars is unset. Tool output
	// is bounded observability payload, not a transcript: the cap keeps
	// the platform's activity buffer in check on noisy tools while the
	// middle-elision truncation preserves both the head (command echo)
	// and the tail (results — e.g. the `gh pr create` PR URL the
	// platform-side parser scans for).
	DefaultMaxToolOutputChars = 2000

	// initialPromptDeliveredContent is intentionally generic: the activity
	// marker confirms runner delivery without forwarding prompt content.
	initialPromptDeliveredContent = "interactive initial prompt delivered"

	// outputLimitRefusalContent is the fixed text forwarded for
	// agent.SystemSubtypeToolCallRefusedOutputLimit. Fixed for the same
	// reason: the marker states what happened without forwarding the
	// event's free-form Message. The refused call itself is already visible
	// as the adjacent errored tool result.
	outputLimitRefusalContent = "tool call refused before execution: the model's response hit its output-token limit"

	// reasoningEffortContentPrefix and the two fixed sentences below are the
	// only content an agent.SystemSubtypeReasoningEffort marker can produce
	// (ReasoningEffortContent).
	reasoningEffortContentPrefix        = "reasoning effort: "
	reasoningEffortNotConfiguredContent = "reasoning effort: not configured; none was requested, so the harness or model default applies"
	reasoningEffortUnknownContent       = "reasoning effort: the configured value is not a recognized level (low, medium, high, xhigh, max)"

	// appliedReasoningEffortContentPrefix and the two fixed sentences below
	// are the only content an agent.SystemSubtypeAppliedReasoningEffort
	// marker can produce (AppliedReasoningEffortContent). The applied
	// ladder adds minimal, none and ultra to the requested ladder.
	appliedReasoningEffortContentPrefix        = "applied reasoning effort: "
	appliedReasoningEffortNotConfiguredContent = "applied reasoning effort: not configured; no applied effort was reported, so the harness or model default applies"
	appliedReasoningEffortUnknownContent       = "applied reasoning effort: the reported value is not a recognized level (minimal, low, medium, high, xhigh, max, none, ultra)"

	// signalGuardRefusedContentPrefix prefixes the guard's refusal line
	// forwarded for a signal-guard refusal marker. The line itself names
	// the attempted pattern and the spared pids; the prefix states the
	// verdict. (The subtype constant lives in runner to avoid an
	// activity→runner import; the literal is pinned by test.)
	signalGuardRefusedContentPrefix = "pattern kill refused: "

	// harnessLifecycleContentPrefix prefixes the fixed-vocabulary moment a
	// harness-lifecycle marker carries (HarnessLifecycleContent). The
	// content never carries hook output — the moment is the telemetry.
	harnessLifecycleContentPrefix = "harness lifecycle: "
)

// RuntimeCredentials are the bearer-token credentials needed for an
// activity post. Empty fields fall back to the corresponding [Config]
// fields. Mirrored on
// [github.com/RenseiAI/donmai/runtime/heartbeat.RuntimeCredentials]
// for symmetry — the runner builds one provider for both seams.
type RuntimeCredentials struct {
	WorkerID  string
	AuthToken string
}

// CredentialProvider returns the freshest worker runtime credentials
// available to the caller. Implementations should be cheap and
// concurrency-safe; the poster invokes it before every HTTP retry so
// daemon-side runtime-token refreshes propagate without restart.
type CredentialProvider func(context.Context) (RuntimeCredentials, error)

// Config carries the inputs Poster needs. SessionID and BaseURL are
// required; the rest have sensible defaults.
type Config struct {
	// SessionID is the platform session UUID (path param of
	// /api/sessions/<id>/activity). Required.
	SessionID string
	// WorkerID is the daemon worker that owns the session. Sent in the
	// request body so the platform can verify ownership.
	WorkerID string
	// BaseURL is the platform API base, e.g. "https://platform.example.com".
	// Required.
	BaseURL string
	// AuthToken is sent as Bearer in the Authorization header. Empty
	// means no auth header — used by tests against unauthenticated
	// httptest.Server instances.
	AuthToken string
	// CredentialProvider returns the latest worker id + runtime token.
	// When set, every HTTP attempt calls it before posting so child
	// runners pick up daemon-side runtime-token refreshes mid-session.
	CredentialProvider CredentialProvider

	// Traceparent and Tracestate carry the optional dispatch W3C trace context.
	// Empty values omit the corresponding request headers.
	Traceparent string
	Tracestate  string

	// HTTPClient overrides http.DefaultClient.
	HTTPClient *http.Client
	// Logger overrides slog.Default(). The poster logs at debug for
	// successful posts and warn for drops / unrecoverable failures.
	Logger *slog.Logger
	// Now overrides time.Now for deterministic tests.
	Now func() time.Time
	// Sleep overrides time.Sleep for retry backoff in tests.
	Sleep func(time.Duration)

	// ProviderName identifies the AgentRuntime provider that emitted the
	// events ("claude", "codex", "stub", …). The platform-side hook bridge
	// uses it to build a ProviderRef for Layer 6 hook events when
	// translating activities into pre-tool-use / post-tool-use payloads.
	// Empty is permitted; the bridge falls back to "unknown".
	ProviderName string

	// MaxToolOutputChars overrides DefaultMaxToolOutputChars — the cap
	// applied to ToolResultEvent content forwarded as toolOutput. Zero
	// selects the default; negative disables truncation entirely.
	MaxToolOutputChars int

	// QueueSize overrides DefaultQueueSize.
	QueueSize int
	// MaxRetries overrides DefaultMaxRetries.
	MaxRetries int
	// InitialBackoff overrides DefaultInitialBackoff.
	InitialBackoff time.Duration
	// MaxBackoff overrides DefaultMaxBackoff.
	MaxBackoff time.Duration
	// StopDrainTimeout overrides DefaultStopDrainTimeout.
	StopDrainTimeout time.Duration

	// OnDelivery is an optional callback invoked after each activity event
	// is delivered or dropped. Implementations must be cheap and non-blocking.
	OnDelivery func(DeliveryEvent)
}

func (c Config) queueSize() int {
	if c.QueueSize > 0 {
		return c.QueueSize
	}
	return DefaultQueueSize
}

// maxToolOutputChars resolves the toolOutput cap: positive values are
// honoured, zero falls back to DefaultMaxToolOutputChars, and negative
// values disable truncation (returned as 0 — the no-op sentinel the
// truncation helpers use).
func (c Config) maxToolOutputChars() int {
	switch {
	case c.MaxToolOutputChars > 0:
		return c.MaxToolOutputChars
	case c.MaxToolOutputChars < 0:
		return 0
	}
	return DefaultMaxToolOutputChars
}

func (c Config) maxRetries() int {
	if c.MaxRetries > 0 {
		return c.MaxRetries
	}
	return DefaultMaxRetries
}

func (c Config) initialBackoff() time.Duration {
	if c.InitialBackoff > 0 {
		return c.InitialBackoff
	}
	return DefaultInitialBackoff
}

func (c Config) maxBackoff() time.Duration {
	if c.MaxBackoff > 0 {
		return c.MaxBackoff
	}
	return DefaultMaxBackoff
}

func (c Config) stopDrainTimeout() time.Duration {
	if c.StopDrainTimeout > 0 {
		return c.StopDrainTimeout
	}
	return DefaultStopDrainTimeout
}

func (c Config) client() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: DefaultHTTPTimeout}
}

func (c Config) logger() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return slog.Default()
}

func (c Config) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c Config) sleep(d time.Duration) {
	if c.Sleep != nil {
		c.Sleep(d)
		return
	}
	time.Sleep(d)
}

// credentials resolves the freshest runtime credentials, falling back
// to the static Config values when CredentialProvider is unset or
// errors. Mirrors the heartbeat package's contract so callers can
// share one provider implementation.
func (c Config) credentials(ctx context.Context) RuntimeCredentials {
	creds, _ := c.credentialsWithErr(ctx)
	return creds
}

func (c Config) credentialsWithErr(ctx context.Context) (RuntimeCredentials, error) {
	creds := RuntimeCredentials{
		WorkerID:  c.WorkerID,
		AuthToken: c.AuthToken,
	}
	if c.CredentialProvider == nil {
		return creds, nil
	}
	fresh, err := c.CredentialProvider(ctx)
	if err != nil {
		c.logger().Warn("activity credential refresh failed; using cached credentials", "err", err)
		return creds, err
	}
	if fresh.WorkerID != "" {
		creds.WorkerID = fresh.WorkerID
	}
	if fresh.AuthToken != "" {
		creds.AuthToken = fresh.AuthToken
	}
	return creds, nil
}

// DeliveryStats is a read-only snapshot of Poster delivery health.
type DeliveryStats struct {
	LastDeliveredAt     time.Time
	ConsecutiveFailures int
	DroppedSince        time.Time
	DroppedCount        int
	LastFailureStatus   int
}

// DeliveryEvent describes one completed delivery or drop outcome from Poster.
type DeliveryEvent struct {
	Delivered          bool
	ObservedAt         time.Time
	At                 time.Time
	StatusCode         int
	CredentialsRefused bool
	Stats              DeliveryStats
}

// job is one queued activity emission.
type job struct {
	event      agent.Event
	enqueuedAt time.Time
	// durationMs is the elapsed wall-clock time between a ToolUseEvent and
	// the matching ToolResultEvent (paired by ToolUseID). Zero for events
	// that aren't ToolResultEvent, or for ToolResultEvent without a paired
	// start time on the in-process timing map (e.g. when the result arrives
	// after a poster restart). Stamped in Send so deliver doesn't have to
	// re-look up the start time in the (possibly evicted) timing map.
	durationMs int64
}

// Poster pushes [agent.Event] values to the platform's
// /api/sessions/<id>/activity endpoint asynchronously, with a bounded
// retry queue. Construct via [New], call [Poster.Start] to launch the
// worker, [Poster.Send] to enqueue events, and [Poster.Stop] to drain
// + shut down. All methods are safe for concurrent use.
type Poster struct {
	cfg Config

	queue chan job

	startOnce sync.Once
	stopOnce  sync.Once
	started   atomic.Bool
	stopped   atomic.Bool
	done      chan struct{}

	// runningPosted gates the one-shot status=running nudge fired after
	// the first successful activity POST. atomic.Bool keeps Send paths
	// lock-free.
	runningPosted atomic.Bool

	// toolUseStartTimes tracks the wall-clock at which each ToolUseEvent
	// was enqueued, keyed by ToolUseID. The matching ToolResultEvent
	// computes durationMs by subtracting the recorded start (after which
	// the entry is deleted). sync.Map fits the read-mostly-then-delete
	// access pattern and keeps Send lock-free. Memory is bounded by the
	// in-flight tool-call count; orphan entries (no matching result event)
	// are tolerated — they leak only for the lifetime of the Poster.
	toolUseStartTimes sync.Map

	// statsMu guards delivery counters, gap bounds, and the optional
	// OnDelivery callback.
	statsMu             sync.Mutex
	lastDeliveredAt     time.Time
	consecutiveFailures int
	droppedSince        time.Time
	droppedCount        int
	lastFailureStatus   int
	onDelivery          func(DeliveryEvent)
}

// toolCallStart is one in-flight call: when it started and its tool name.
type toolCallStart struct {
	at   time.Time
	name string
}

// New validates cfg and returns a non-started Poster. Returns an error
// when SessionID or BaseURL is missing.
func New(cfg Config) (*Poster, error) {
	if cfg.SessionID == "" {
		return nil, errors.New("runtime/activity: SessionID required")
	}
	if cfg.BaseURL == "" {
		return nil, errors.New("runtime/activity: BaseURL required")
	}
	p := &Poster{
		cfg:        cfg,
		queue:      make(chan job, cfg.queueSize()),
		done:       make(chan struct{}),
		onDelivery: cfg.OnDelivery,
	}
	return p, nil
}

// Stats returns a read-only snapshot of delivery counters and timestamps.
func (p *Poster) Stats() DeliveryStats {
	if p == nil {
		return DeliveryStats{}
	}
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	return p.statsLocked()
}

func (p *Poster) statsLocked() DeliveryStats {
	return DeliveryStats{
		LastDeliveredAt:     p.lastDeliveredAt,
		ConsecutiveFailures: p.consecutiveFailures,
		DroppedSince:        p.droppedSince,
		DroppedCount:        p.droppedCount,
		LastFailureStatus:   p.lastFailureStatus,
	}
}

// SetOnDelivery replaces the delivery outcome callback. Safe for concurrent
// use; nil disables the callback.
func (p *Poster) SetOnDelivery(fn func(DeliveryEvent)) {
	if p == nil {
		return
	}
	p.statsMu.Lock()
	p.onDelivery = fn
	p.statsMu.Unlock()
}

// Start launches the background worker goroutine. Idempotent: subsequent
// calls are no-ops. The supplied ctx scopes the worker's lifetime; the
// worker also exits when [Poster.Stop] closes the queue.
func (p *Poster) Start(ctx context.Context) error {
	p.startOnce.Do(func() {
		p.started.Store(true)
		go p.run(ctx)
	})
	return nil
}

// Stop closes the queue, waits up to [Config.StopDrainTimeout] for
// in-flight jobs to drain, and then returns. Idempotent and safe to
// call from a deferred runner cleanup path.
func (p *Poster) Stop() error {
	p.stopOnce.Do(func() {
		p.stopped.Store(true)
		close(p.queue)
	})
	if !p.started.Load() {
		return nil
	}
	select {
	case <-p.done:
	case <-time.After(p.cfg.stopDrainTimeout()):
		p.cfg.logger().Warn("activity poster stop drain timeout",
			"sessionId", p.cfg.SessionID,
			"timeout", p.cfg.stopDrainTimeout())
	}
	return nil
}

// Send enqueues ev for async delivery. Non-blocking — if the queue is
// full or the poster is stopped/never-started, the event is dropped
// with a warn log. Events that map to nothing (Init / most System /
// ToolProgress) are filtered up-front so they never consume queue
// capacity.
func (p *Poster) Send(_ context.Context, ev agent.Event) {
	if ev == nil {
		return
	}
	if !p.started.Load() {
		return
	}
	if p.stopped.Load() {
		return
	}
	now := p.cfg.now()
	if _, ok := mapEvent(ev, now, p.cfg.ProviderName, 0, p.cfg.maxToolOutputChars()); !ok {
		// Skip events that don't map to a platform activity shape —
		// no point enqueuing only to drop them in the worker.
		return
	}

	// Track tool-use timings for downstream durationMs calculation.
	// On a tool-use: record start time.
	// On a tool-result: look up start, compute delta, delete the entry.
	// Both branches are no-ops when ToolUseID is empty (some providers
	// don't expose it; downstream consumers tolerate zero durationMs).
	var durationMs int64
	switch e := ev.(type) {
	case agent.ToolUseEvent:
		if e.ToolUseID != "" {
			p.toolUseStartTimes.Store(e.ToolUseID, toolCallStart{at: now, name: e.ToolName})
		}
	case agent.ToolResultEvent:
		if e.ToolUseID != "" {
			if startAny, ok := p.toolUseStartTimes.LoadAndDelete(e.ToolUseID); ok {
				if start, ok := startAny.(toolCallStart); ok {
					durationMs = now.Sub(start.at).Milliseconds()
					// Some harnesses (Claude stream-json) report a result by
					// id alone; name it after its call so the platform row is
					// not an anonymous "tool result".
					if e.ToolName == "" {
						e.ToolName = start.name
						ev = e
					}
				}
			}
		}
	}

	j := job{event: ev, enqueuedAt: now, durationMs: durationMs}
	select {
	case p.queue <- j:
	default:
		p.cfg.logger().Warn("activity queue full; dropping event",
			"sessionId", p.cfg.SessionID,
			"kind", ev.Kind())
		p.recordDrop(now, 0, false, isActivityCaptureStaleEvent(ev))
	}
}

// run is the worker goroutine. Reads jobs until the queue closes,
// calling deliver for each. Closes Poster.done on exit so Stop can
// observe completion.
func (p *Poster) run(ctx context.Context) {
	defer close(p.done)
	for j := range p.queue {
		// ctx-cancel doesn't stop the loop — Stop closes the queue,
		// which is the canonical shutdown signal. We pass ctx into
		// deliver so per-attempt request contexts respect it; once
		// it's done, the HTTP layer surfaces ctx.Err() and we move on.
		p.deliver(ctx, j)
	}
}

// deliver runs the retry loop for one event. After the first
// successful POST it best-effort fires the running-status nudge.
// When one or more earlier events were dropped, delivery of the next
// real activity is preceded by a single activityCapture=resumed context
// marker carrying the dropped count and gap bounds.
func (p *Poster) deliver(ctx context.Context, j job) {
	body, ok := mapEvent(j.event, j.enqueuedAt, p.cfg.ProviderName, j.durationMs, p.cfg.maxToolOutputChars())
	if !ok {
		// Defense in depth — Send already filtered these out. Reachable
		// only if the mapping table changes mid-run.
		return
	}
	isMetaStale := isActivityCaptureStaleEvent(j.event)

	if !isMetaStale {
		if dropped, gapStart := p.pendingGap(); dropped > 0 {
			outcome := p.deliverResumedMarker(ctx, dropped, gapStart)
			if outcome.cancelled {
				return
			}
			if !outcome.ok {
				p.recordDrop(j.enqueuedAt, outcome.status, outcome.credRefused, false)
				return
			}
		}
	}

	outcome := p.deliverPayload(ctx, body)
	if outcome.cancelled {
		return
	}
	if outcome.ok {
		p.recordDeliverySuccess(j.enqueuedAt, p.cfg.now(), isMetaStale)
		p.maybePostRunning(ctx)
		return
	}
	p.recordDrop(j.enqueuedAt, outcome.status, outcome.credRefused, isMetaStale)
}

type postAttemptOutcome struct {
	ok          bool
	cancelled   bool
	status      int
	credRefused bool
}

func (p *Poster) deliverPayload(ctx context.Context, body payload) postAttemptOutcome {
	maxAttempts := p.cfg.maxRetries() + 1 // n retries → n+1 attempts
	backoff := p.cfg.initialBackoff()
	maxBackoff := p.cfg.maxBackoff()

	var (
		lastErr     error
		lastStatus  int
		credRefused bool
	)
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return postAttemptOutcome{cancelled: true}
		}
		status, cRefused, err := p.postActivityDetailed(ctx, body)
		if err == nil {
			p.cfg.logger().Debug("activity posted",
				"sessionId", p.cfg.SessionID,
				"type", body.Type,
				"attempt", attempt)
			return postAttemptOutcome{ok: true}
		}
		lastErr = err
		lastStatus = status
		credRefused = cRefused

		var sErr stopErr
		if errors.As(err, &sErr) {
			p.cfg.logger().Warn("activity post non-retryable; dropping",
				"sessionId", p.cfg.SessionID,
				"type", body.Type,
				"status", sErr.status)
			return postAttemptOutcome{status: sErr.status, credRefused: credRefused}
		}

		if attempt < maxAttempts {
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
			p.cfg.sleep(backoff)
			backoff *= 2
		}
	}
	p.cfg.logger().Warn("activity post failed after retries; dropping",
		"sessionId", p.cfg.SessionID,
		"type", body.Type,
		"attempts", maxAttempts,
		"err", lastErr)
	return postAttemptOutcome{status: lastStatus, credRefused: credRefused}
}

func (p *Poster) deliverResumedMarker(ctx context.Context, dropped int, gapStart time.Time) postAttemptOutcome {
	maxAttempts := p.cfg.maxRetries() + 1
	backoff := p.cfg.initialBackoff()
	maxBackoff := p.cfg.maxBackoff()

	var (
		lastErr     error
		lastStatus  int
		credRefused bool
	)
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return postAttemptOutcome{cancelled: true}
		}
		curDropped, curStart := p.pendingGap()
		if curDropped == 0 {
			return postAttemptOutcome{ok: true}
		}
		if curStart.IsZero() {
			curStart = gapStart
		}
		now := p.cfg.now()
		gapEnd := now
		if gapEnd.Before(curStart) {
			gapEnd = curStart
		}
		body := payload{
			Type:         "context",
			Content:      CaptureResumedContent(curDropped, curStart, gapEnd),
			ProviderName: p.cfg.ProviderName,
			Timestamp:    now.UTC().Format(time.RFC3339Nano),
			ContextKey:   ActivityCaptureContextKey,
			ContextValue: ActivityCaptureResumedValue,
			ContextData: map[string]string{
				"dropped":  strconv.Itoa(curDropped),
				"gapStart": curStart.UTC().Format(time.RFC3339),
				"gapEnd":   gapEnd.UTC().Format(time.RFC3339),
			},
		}
		status, cRefused, err := p.postActivityDetailed(ctx, body)
		if err == nil {
			p.clearPendingGap(curDropped)
			p.cfg.logger().Debug("activity capture resumed marker posted",
				"sessionId", p.cfg.SessionID,
				"dropped", curDropped,
				"attempt", attempt)
			return postAttemptOutcome{ok: true}
		}
		lastErr = err
		lastStatus = status
		credRefused = cRefused

		var sErr stopErr
		if errors.As(err, &sErr) {
			p.cfg.logger().Warn("activity capture resumed marker non-retryable",
				"sessionId", p.cfg.SessionID,
				"status", sErr.status)
			return postAttemptOutcome{status: sErr.status, credRefused: credRefused}
		}
		if attempt < maxAttempts {
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
			p.cfg.sleep(backoff)
			backoff *= 2
		}
	}
	p.cfg.logger().Warn("activity capture resumed marker failed after retries",
		"sessionId", p.cfg.SessionID,
		"dropped", dropped,
		"attempts", maxAttempts,
		"err", lastErr)
	return postAttemptOutcome{status: lastStatus, credRefused: credRefused}
}

func (p *Poster) pendingGap() (int, time.Time) {
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	return p.droppedCount, p.droppedSince
}

func (p *Poster) clearPendingGap(sent int) {
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	if sent >= p.droppedCount {
		p.droppedCount = 0
		p.droppedSince = time.Time{}
	} else {
		p.droppedCount -= sent
	}
}

func (p *Poster) recordDrop(observedAt time.Time, status int, credRefused, isMetaStale bool) {
	now := p.cfg.now()
	p.statsMu.Lock()
	if !isMetaStale {
		if p.droppedCount == 0 {
			if !observedAt.IsZero() {
				p.droppedSince = observedAt
			} else {
				p.droppedSince = now
			}
		}
		p.droppedCount++
		p.consecutiveFailures++
		p.lastFailureStatus = status
	}
	stats := p.statsLocked()
	cb := p.onDelivery
	p.statsMu.Unlock()
	if cb != nil && !isMetaStale {
		cb(DeliveryEvent{
			Delivered:          false,
			ObservedAt:         observedAt,
			At:                 now,
			StatusCode:         status,
			CredentialsRefused: credRefused,
			Stats:              stats,
		})
	}
}

func (p *Poster) recordDeliverySuccess(observedAt, at time.Time, isMetaStale bool) {
	p.statsMu.Lock()
	p.lastDeliveredAt = at
	p.consecutiveFailures = 0
	p.lastFailureStatus = 0
	stats := p.statsLocked()
	cb := p.onDelivery
	p.statsMu.Unlock()
	if cb != nil && !isMetaStale {
		cb(DeliveryEvent{
			Delivered:  true,
			ObservedAt: observedAt,
			At:         at,
			Stats:      stats,
		})
	}
}

func isActivityCaptureStaleEvent(ev agent.Event) bool {
	sys, ok := ev.(agent.SystemEvent)
	return ok && sys.Subtype == ActivityCaptureStaleSubtype
}

// stopErr signals a non-retryable HTTP status (4xx other than 401).
// The retry loop unwraps it to short-circuit further attempts.
type stopErr struct {
	status int
	err    error
}

func (e stopErr) Error() string { return e.err.Error() }
func (e stopErr) Unwrap() error { return e.err }

// activityPayload is the full request body shape for
// POST /api/sessions/<id>/activity.
type activityPayload struct {
	WorkerID string  `json:"workerId"`
	Activity payload `json:"activity"`
}

// payload is the inner activity object — see platform's
// AgentActivity interface in src/app/api/sessions/[id]/activity/route.ts.
//
// The platform reconstructs Layer 6 hook events (pre-tool-use,
// post-tool-use, tool-use-error) from this payload per
// ADR-2026-05-12-cross-process-hook-bus-bridge; the additional fields
// ToolUseID / IsError / DurationMs / ProviderName below are what the
// bridge needs to do that translation faithfully.
type payload struct {
	Type         string         `json:"type"`
	Content      string         `json:"content"`
	ToolName     string         `json:"toolName,omitempty"`
	ToolInput    map[string]any `json:"toolInput,omitempty"`
	ToolCategory string         `json:"toolCategory,omitempty"`
	ToolOutput   string         `json:"toolOutput,omitempty"`
	// ToolUseID pairs ToolUseEvent and ToolResultEvent on the platform
	// bridge side; omitted when the source agent.Event didn't carry one.
	ToolUseID string `json:"toolUseId,omitempty"`
	// IsError is true for tool results that failed. Drives the platform's
	// translation rule between post-tool-use and tool-use-error.
	IsError bool `json:"isError,omitempty"`
	// DurationMs is the elapsed wall-clock time between the matching
	// ToolUseEvent and ToolResultEvent (paired by ToolUseID). Populated
	// only on ToolResultEvent payloads. Zero when no start timestamp
	// was found (orphan result, poster-restart edge case).
	DurationMs int64 `json:"durationMs,omitempty"`
	// ProviderName identifies the AgentRuntime provider that produced
	// the event. The platform-side hook bridge maps this onto the
	// ProviderRef.id for the Layer 6 event.
	ProviderName string `json:"providerName,omitempty"`
	Timestamp    string `json:"timestamp,omitempty"`
	// ContextKey / ContextValue carry a structured session fact on a
	// "context" activity, next to its human-readable Content. Set only for
	// markers that report one (the reasoning-effort record); omitted
	// otherwise.
	ContextKey   string            `json:"contextKey,omitempty"`
	ContextValue string            `json:"contextValue,omitempty"`
	ContextData  map[string]string `json:"contextData,omitempty"`
	// NoticeCode / NoticeData carry a notice's code and its allowed raw
	// data, next to its text in Content. Set only for a notice whose code
	// is on agent.WireNoticeKeys, with only the keys listed for it;
	// omitted otherwise.
	NoticeCode string            `json:"noticeCode,omitempty"`
	NoticeData map[string]string `json:"noticeData,omitempty"`
}

// postActivity issues one POST to /api/sessions/<id>/activity. Returns:
//   - nil on 2xx
//   - a stopErr on non-retryable 4xx (400, 403, 404, 422 …)
//   - a plain error on retryable conditions (network error, 401 with no
//     fresh creds, 5xx)
//
// 401 is treated as retryable specifically because the credential
// provider may have a fresher token than our cached one — the next
// attempt re-resolves credentials before sending.
func (p *Poster) postActivityDetailed(ctx context.Context, body payload) (status int, credRefused bool, err error) {
	creds, credErr := p.cfg.credentialsWithErr(ctx)
	wireBody := activityPayload{
		WorkerID: creds.WorkerID,
		Activity: body,
	}
	data, err := json.Marshal(wireBody)
	if err != nil {
		return 0, false, fmt.Errorf("marshal: %w", err)
	}
	url := p.cfg.BaseURL + "/api/sessions/" + p.cfg.SessionID + "/activity"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return 0, false, fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if p.cfg.Traceparent != "" {
		req.Header.Set("traceparent", p.cfg.Traceparent)
	}
	if p.cfg.Tracestate != "" {
		req.Header.Set("tracestate", p.cfg.Tracestate)
	}
	if creds.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+creds.AuthToken)
	}
	resp, err := p.cfg.client().Do(req)
	if err != nil {
		return 0, false, fmt.Errorf("post: %w", err)
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, false, nil
	}
	if resp.StatusCode == http.StatusUnauthorized {
		// Retryable — the credential provider may have a fresher token.
		return resp.StatusCode, credErr != nil, fmt.Errorf("activity post: 401 unauthorized")
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return resp.StatusCode, credErr != nil && resp.StatusCode == http.StatusForbidden, stopErr{
			status: resp.StatusCode,
			err:    fmt.Errorf("activity post: status %d", resp.StatusCode),
		}
	}
	return resp.StatusCode, false, fmt.Errorf("activity post: status %d", resp.StatusCode)
}

// maybePostRunning fires a one-shot POST /api/sessions/<id>/status with
// {"status":"running","workerId":"..."} after the first successful
// activity. Best-effort: any error is logged at debug and discarded.
func (p *Poster) maybePostRunning(ctx context.Context) {
	if !p.runningPosted.CompareAndSwap(false, true) {
		return
	}
	creds := p.cfg.credentials(ctx)
	running := map[string]any{
		"status":   "running",
		"workerId": creds.WorkerID,
	}
	// A successor's resume outcome rides every status post (see
	// conversation.StatusOutcome).
	if outcome := conversation.StatusOutcomeFor(p.cfg.SessionID); outcome != nil {
		running["resumeOutcome"] = outcome
	}
	body, err := json.Marshal(running)
	if err != nil {
		p.cfg.logger().Debug("status=running marshal failed",
			"sessionId", p.cfg.SessionID, "err", err)
		return
	}
	url := p.cfg.BaseURL + "/api/sessions/" + p.cfg.SessionID + "/status"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		p.cfg.logger().Debug("status=running new request failed",
			"sessionId", p.cfg.SessionID, "err", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if p.cfg.Traceparent != "" {
		req.Header.Set("traceparent", p.cfg.Traceparent)
	}
	if p.cfg.Tracestate != "" {
		req.Header.Set("tracestate", p.cfg.Tracestate)
	}
	if creds.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+creds.AuthToken)
	}
	resp, err := p.cfg.client().Do(req)
	if err != nil {
		p.cfg.logger().Debug("status=running post failed",
			"sessionId", p.cfg.SessionID, "err", err)
		return
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		p.cfg.logger().Debug("status=running non-2xx",
			"sessionId", p.cfg.SessionID, "status", resp.StatusCode)
		return
	}
	p.cfg.logger().Debug("status=running posted",
		"sessionId", p.cfg.SessionID)
}

// mapEvent translates an agent.Event into the platform activity shape.
// Returns ok=false for events that should not be forwarded
// (Init / most System / ToolProgress) — those are runner-internal lifecycle
// signals the platform doesn't render. Selected SystemEvent subtypes are
// forwarded: "reasoning" becomes a thought, and
// "interactive-initial-prompt-delivered",
// agent.SystemSubtypeToolCallRefusedOutputLimit, and
// agent.SystemSubtypeReasoningEffort become context markers with fixed
// content (never the event's free-form Message; the effort marker names a
// level only when it is a known agent.EffortLevel).
// agent.SystemSubtypeAppliedReasoningEffort becomes a context marker with
// the same fixed-content posture on its own key, naming a level only when
// it is in the applied ladder (minimal, none and ultra plus every known agent.EffortLevel).
// Codex rerouting,
// moderation and safety buffering become warnings; native diagnostics retain
// their error/warning level without terminating the turn; file/plan deltas become
// progress activities.
//
// timestamp is the wall-clock time at which the event was observed; the
// platform server defaults to "now" when omitted, but emitting it here
// preserves causal ordering when the runner buffers under backpressure.
//
// providerName is stamped on every payload that doesn't already carry one
// so the platform-side hook-bus bridge can build a ProviderRef for the
// reconstructed pre/post-tool-use events. Empty is permitted.
//
// durationMs is meaningful only for ToolResultEvent payloads (the elapsed
// wall-clock time between the paired ToolUseEvent and this result, computed
// by the caller). Ignored for all other event kinds.
//
// toolOutputCap bounds ToolResultEvent content forwarded as toolOutput
// (Config.maxToolOutputChars resolved by the caller); 0 disables the cap.
func mapEvent(ev agent.Event, ts time.Time, providerName string, durationMs int64, toolOutputCap int) (payload, bool) {
	out := payload{
		Timestamp:    ts.UTC().Format(time.RFC3339Nano),
		ProviderName: providerName,
	}
	switch e := ev.(type) {
	case agent.AssistantTextEvent:
		text := strings.TrimSpace(e.Text)
		if text == "" {
			return payload{}, false
		}
		out.Type = "thought"
		out.Content = text
		return out, true

	case agent.ToolUseEvent:
		out.Type = "action"
		out.Content = summarizeToolUse(e)
		out.ToolName = e.ToolName
		out.ToolUseID = e.ToolUseID
		if e.ToolCategory != "" {
			out.ToolCategory = e.ToolCategory
		}
		if len(e.Input) > 0 {
			// Copy to a fresh map so downstream JSON marshal is
			// race-safe — the source map is owned by the provider
			// goroutine.
			input := make(map[string]any, len(e.Input))
			for k, v := range e.Input {
				input[k] = v
			}
			out.ToolInput = input
		}
		return out, true

	case agent.ToolResultEvent:
		out.Type = "action"
		name := e.ToolName
		if name == "" {
			name = "tool"
		}
		out.Content = name + " result"
		if e.IsError {
			out.Content = name + " result (error)"
		}
		out.ToolName = e.ToolName
		out.ToolUseID = e.ToolUseID
		out.IsError = e.IsError
		out.DurationMs = durationMs
		out.ToolOutput = truncateMiddle(e.Content, toolOutputCap)
		return out, true

	case agent.ResultEvent:
		out.Type = "response"
		switch {
		case e.Message != "":
			out.Content = e.Message
		case e.Success:
			out.Content = "Session completed"
		case len(e.Errors) > 0:
			out.Content = strings.Join(e.Errors, "; ")
		default:
			out.Content = "Session ended"
		}
		return out, true

	case agent.ErrorEvent:
		out.Type = "error"
		switch {
		case e.Message != "":
			out.Content = e.Message
		case e.Code != "":
			out.Content = e.Code
		default:
			out.Content = "agent error"
		}
		return out, true

	case agent.SystemEvent:
		switch e.Subtype {
		case "codex_error":
			out.Type = "error"
			out.Content = e.Message
			return out, true
		case "codex_warning", "codex_model_rerouted", "codex_moderation", "codex_safety_buffering", "codex_safety_buffering_started", "codex_safety_buffering_ended":
			out.Type = "warning"
			out.Content = e.Message
			return out, true
		case "codex_progress":
			out.Type = "progress"
			out.Content = e.Message
			return out, true
		case "reasoning":
			if msg := strings.TrimSpace(e.Message); msg != "" {
				out.Type = "thought"
				out.Content = msg
				return out, true
			}
		case "interactive-initial-prompt-delivered":
			// This is an acknowledgement marker, not transcript content. Never
			// forward e.Message because a caller may have populated it with the
			// prompt itself.
			out.Type = "context"
			out.Content = initialPromptDeliveredContent
			return out, true
		case agent.SystemSubtypeToolCallRefusedOutputLimit:
			out.Type = "context"
			out.Content = outputLimitRefusalContent
			return out, true
		case agent.SystemSubtypeReasoningEffort:
			effort := agent.EffortLevel(e.Message)
			out.Type = "context"
			out.Content = ReasoningEffortContent(effort)
			out.ContextKey = ReasoningEffortContextKey
			out.ContextValue = ReasoningEffortContextValue(effort)
			return out, true
		case agent.SystemSubtypeAppliedReasoningEffort:
			effort := agent.EffortLevel(e.Message)
			out.Type = "context"
			out.Content = AppliedReasoningEffortContent(effort)
			out.ContextKey = AppliedReasoningEffortContextKey
			out.ContextValue = AppliedReasoningEffortContextValue(effort)
			return out, true
		case agent.SystemSubtypeToolCallBounds:
			out.Type = "context"
			out.Content = ToolCallBoundsContent(e.Message)
			out.ContextKey = ToolCallBoundsContextKey
			out.ContextValue = ToolCallBoundsContextValue(e.Message)
			return out, true
		case agent.SystemSubtypeHarnessLifecycle:
			out.Type = "context"
			out.Content = HarnessLifecycleContent(e.Message)
			out.ContextKey = HarnessLifecycleContextKey
			out.ContextValue = HarnessLifecycleContextValue(e.Message)
			return out, true
		case signalGuardRefusedSubtype:
			// A pattern kill the session's pkill/killall guards refused:
			// the agent asked to signal processes outside its session
			// scope and the guard declined. The Message is the guard's
			// own refusal line (pattern + spared pids), so it is safe
			// to forward verbatim behind the fixed verdict prefix.
			if msg := strings.TrimSpace(e.Message); msg != "" {
				out.Type = "context"
				out.Content = signalGuardRefusedContentPrefix + msg
				out.ContextKey = SignalGuardRefusedContextKey
				out.ContextValue = SignalGuardRefusedContextValue
				return out, true
			}
		case signalGuardDegradedSubtype:
			// The session's guard install failed: the run proceeded with
			// an unguarded PATH, so pattern kills were unscoped. Fixed
			// content (never the free-form Message) keeps the marker
			// safe to forward.
			out.Type = "context"
			out.Content = signalGuardDegradedContent
			out.ContextKey = SignalGuardDegradedContextKey
			out.ContextValue = SignalGuardDegradedContextValue
			return out, true
		case NarrationNudgeSubtype:
			// A narration-only continuation nudge the runner sent after a
			// development turn that ended on a progress note with no new
			// commit or pull request. Fixed content keeps the marker safe.
			out.Type = "context"
			out.Content = NarrationNudgeContent
			out.ContextKey = NarrationNudgeContextKey
			out.ContextValue = NarrationNudgeContextValue
			return out, true
		case ActivityCaptureStaleSubtype:
			reason := CanonicalCaptureReason(e.Message)
			out.Type = "context"
			out.Content = CaptureStaleContent(reason)
			out.ContextKey = ActivityCaptureContextKey
			out.ContextValue = ActivityCaptureStaleValue
			out.ContextData = map[string]string{"reason": reason}
			return out, true
		}
		// Every other subtype (including interactive start/end, turn_started,
		// command_progress, diff_updated, compaction, stream progress, and
		// unknown values) stays runner-internal and is dropped. Stream
		// progress in particular must never reach the activity stream:
		// one event per streamed token would spam it exactly the way
		// per-token assistant text once did.
		return payload{}, false

	case agent.InitEvent, agent.ToolProgressEvent:
		return payload{}, false

	// Event model v2 kinds (ADR-2026-11-20). Until the control plane accepts
	// the normalized stream, each maps onto the existing activity shape.
	case agent.ReasoningEvent:
		text := strings.TrimSpace(e.Summary)
		if text == "" {
			text = strings.TrimSpace(e.Text)
		}
		if text == "" {
			return payload{}, false
		}
		out.Type = "thought"
		out.Content = text
		return out, true
	case agent.PlanEvent:
		if len(e.Steps) == 0 {
			return payload{}, false
		}
		out.Type = "context"
		out.Content = e.Summary()
		out.ContextKey = PlanContextKey
		out.ContextValue = e.Summary()
		return out, true
	case agent.NoticeEvent:
		text := strings.TrimSpace(e.Text)
		if text == "" {
			return payload{}, false
		}
		out.Type = "warning"
		if e.Severity == agent.NoticeInfo {
			out.Type = "context"
		}
		out.Content = text
		out.NoticeCode, out.NoticeData = agent.WireNotice(e)
		return out, true
	case agent.InteractiveRequestEvent:
		out.Type = "context"
		out.Content = "Waiting for " + string(e.RequestKind) + ": " + strings.TrimSpace(e.Prompt)
		out.ContextKey = InteractiveRequestContextKey
		out.ContextValue = e.RequestID
		return out, true
	case agent.FileChangeEvent, agent.TurnEvent:
		// A file change pairs with the tool result that already carries its
		// summary, and turn boundaries are runner-internal; neither is a row.
		return payload{}, false

	case agent.ContextUsageEvent:
		// The typed harness notice for a compaction or a context-window
		// threshold crossing. It maps to a context marker whose structured
		// value carries only the measurements the harness reported: unknown
		// stays ABSENT, never zero, so the usage series stores a real data
		// point rather than a fabricated one.
		out.Type = "context"
		out.Content = ContextUsageContent(e)
		out.ContextKey = ContextUsageContextKey
		out.ContextValue = ContextUsageContextValue(e)
		return out, true
	}
	return payload{}, false
}

// PlanContextKey and InteractiveRequestContextKey are the contextKeys a plan
// update and a pending interactive request carry.
const (
	PlanContextKey               = "plan"
	InteractiveRequestContextKey = "interactiveRequest"
)

// ReasoningEffortContextKey is the contextKey a reasoning-effort marker
// carries, so a control plane can read the effort a session ran at without
// parsing Content.
const ReasoningEffortContextKey = "reasoningEffort"

// Reasoning-effort contextValue sentinels for a session with no configured
// effort, and for a configured value that is not a known level.
const (
	ReasoningEffortNotConfigured = "not-configured"
	ReasoningEffortUnrecognized  = "unrecognized"
)

// ReasoningEffortContextValue is the contextValue of a reasoning-effort
// marker: the level name when it is a known agent.EffortLevel, else one of
// the two sentinels. Like the Content, it never carries free-form text.
func ReasoningEffortContextValue(effort agent.EffortLevel) string {
	switch {
	case effort == "":
		return ReasoningEffortNotConfigured
	case effort.Known():
		return string(effort)
	default:
		return ReasoningEffortUnrecognized
	}
}

// ReasoningEffortContent is the fixed-vocabulary activity content for a
// agent.SystemSubtypeReasoningEffort marker. The level is named only when it
// is a known agent.EffortLevel, so the content never carries free-form text.
func ReasoningEffortContent(effort agent.EffortLevel) string {
	switch {
	case effort == "":
		return reasoningEffortNotConfiguredContent
	case effort.Known():
		return reasoningEffortContentPrefix + string(effort) + " (as configured)"
	default:
		return reasoningEffortUnknownContent
	}
}

// AppliedReasoningEffortContextKey is the contextKey an applied-effort
// marker carries, so a control plane can read the effort an adapter actually
// sent without parsing Content. It is distinct from ReasoningEffortContextKey
// (requested-only): the two markers never share a key.
const AppliedReasoningEffortContextKey = "appliedReasoningEffort"

// Applied-effort contextValue sentinels for a session with no reported
// applied effort, and for a reported value outside the applied ladder. They
// carry the same wire values as the requested-effort sentinels but are
// separate constants so the two marker families cannot drift together.
const (
	AppliedReasoningEffortNotConfigured = "not-configured"
	AppliedReasoningEffortUnrecognized  = "unrecognized"
)

// AppliedReasoningEffortMinimal is the extra applied-ladder tier below low:
// adapters report it, but it is outside the requested EffortLevels ladder.
const AppliedReasoningEffortMinimal = "minimal"

// AppliedReasoningEffortNone asks for no reasoning and
// AppliedReasoningEffortUltra asks for the top tier: both are
// closed-vocabulary wire values the harness forwards verbatim, so the
// applied marker names them instead of treating explicit caller intent as
// unrecognized.
const (
	AppliedReasoningEffortNone  = "none"
	AppliedReasoningEffortUltra = "ultra"
)

// isAppliedReasoningEffortLevel reports whether level is in the applied
// ladder: minimal, none and ultra plus every known agent.EffortLevel. The
// empty value (not reported) is not a level.
func isAppliedReasoningEffortLevel(level agent.EffortLevel) bool {
	if level == AppliedReasoningEffortMinimal || level == AppliedReasoningEffortNone || level == AppliedReasoningEffortUltra {
		return true
	}
	return level.Known()
}

// AppliedReasoningEffortContextValue is the contextValue of an applied-effort
// marker: the level name when it is in the applied ladder (minimal, none and
// ultra plus every known agent.EffortLevel), else one of the two sentinels.
// Like the Content, it never carries free-form text.
func AppliedReasoningEffortContextValue(effort agent.EffortLevel) string {
	switch {
	case effort == "":
		return AppliedReasoningEffortNotConfigured
	case isAppliedReasoningEffortLevel(effort):
		return string(effort)
	default:
		return AppliedReasoningEffortUnrecognized
	}
}

// AppliedReasoningEffortContent is the fixed-vocabulary activity content for
// an agent.SystemSubtypeAppliedReasoningEffort marker. The level is named
// only when it is in the applied ladder, so the content never carries
// free-form text.
func AppliedReasoningEffortContent(effort agent.EffortLevel) string {
	switch {
	case effort == "":
		return appliedReasoningEffortNotConfiguredContent
	case isAppliedReasoningEffortLevel(effort):
		return appliedReasoningEffortContentPrefix + string(effort) + " (as applied)"
	default:
		return appliedReasoningEffortUnknownContent
	}
}

// ToolCallBoundsContextKey is the contextKey a tool-call-bounds marker
// carries, so a control plane can read the per-call bound a session ran at
// without parsing Content.
const ToolCallBoundsContextKey = "toolCallTimeoutSeconds"

// signalGuardRefusedSubtype mirrors runner.SystemSubtypeSignalGuardRefused
// as a literal: runtime/activity cannot import runner (runner imports this
// package for the Poster), so the subtype string is pinned here and in
// runner/signal_guard_events.go. The mapping-table test case above uses the
// literal; if the runner constant ever changes, update both together.
const signalGuardRefusedSubtype = "signal_guard_refused"

// SignalGuardRefusedContextKey is the contextKey a signal-guard refusal
// marker carries; the value is a fixed sentinel since the distinguishing
// detail (pattern + spared pids) already rides Content.
const SignalGuardRefusedContextKey = "signalGuardRefused"

// SignalGuardRefusedContextValue is the fixed contextValue of a
// signal-guard refusal marker.
const SignalGuardRefusedContextValue = "refused"

// signalGuardDegradedSubtype mirrors runner.SystemSubtypeSignalGuardDegraded
// as a literal, for the same import-cycle reason as above.
const signalGuardDegradedSubtype = "signal_guard_degraded"

// signalGuardDegradedContent is the fixed activity content for a
// signal-guard degraded marker: the install failed, so the run proceeded
// unguarded.
const signalGuardDegradedContent = "signal guard unavailable; pattern kills are unscoped for this run"

// SignalGuardDegradedContextKey is the contextKey a signal-guard degraded
// marker carries.
const SignalGuardDegradedContextKey = "signalGuardDegraded"

// SignalGuardDegradedContextValue is the fixed contextValue of a
// signal-guard degraded marker.
const SignalGuardDegradedContextValue = "degraded"

// NarrationNudgeSubtype is the session activity marker the runner sends
// when it nudges a narration-only stop. Exported so the runner aliases it
// instead of duplicating the literal: a change here breaks the runner build,
// never drifts silently. It mirrors the runner constant (same import-cycle
// reason as the signal-guard literals above, in reverse).
const NarrationNudgeSubtype = "narration_nudge"

// NarrationNudgeContent is the fixed activity content for a narration-only
// continuation nudge.
const NarrationNudgeContent = "runner sent a narration-only continuation nudge"

// NarrationNudgeContextKey is the contextKey a narration-nudge marker
// carries.
const NarrationNudgeContextKey = "narrationNudge"

// NarrationNudgeContextValue is the fixed contextValue of a narration-nudge
// marker.
const NarrationNudgeContextValue = "sent"

// toolCallBoundsNotConfiguredContent is the fixed text forwarded when the
// session carries no per-call bound; toolCallBoundsContentPrefix prefixes
// the bound itself. Fixed for the same reason as the reasoning-effort
// sentences above: the marker states the bound without forwarding the
// event's free-form Message.
const (
	toolCallBoundsContentPrefix        = "tool call timeout: "
	toolCallBoundsNotConfiguredContent = "tool call timeout: not configured; a long-running tool call may end the session"
	toolCallBoundsInvalidContent       = "tool call timeout: the configured value is not a positive number of seconds"
)

// HarnessLifecycleContextKey is the contextKey a harness-lifecycle marker
// carries, so a control plane can read which lifecycle moment fired
// without parsing Content.
const HarnessLifecycleContextKey = "harnessLifecycle"

// HarnessLifecycleUnrecognized is the contextValue a harness-lifecycle
// marker carries for a moment outside the four known ones. It has the
// same value as ReasoningEffortUnrecognized but is a separate constant
// so the two marker families cannot drift together.
const HarnessLifecycleUnrecognized = "unrecognized"

// HarnessLifecycleContextValue is the contextValue of a
// harness-lifecycle marker: the moment name for the four known moments,
// else the unrecognized sentinel. Like the Content, it never carries
// free-form text.
func HarnessLifecycleContextValue(moment string) string {
	switch moment {
	case agent.HarnessLifecycleSessionStart,
		agent.HarnessLifecycleUserPromptSubmit,
		agent.HarnessLifecycleStop,
		agent.HarnessLifecyclePermissionRequest:
		return moment
	default:
		return HarnessLifecycleUnrecognized
	}
}

// HarnessLifecycleContent is the fixed-vocabulary activity content for an
// agent.SystemSubtypeHarnessLifecycle marker.
func HarnessLifecycleContent(moment string) string {
	if HarnessLifecycleContextValue(moment) == HarnessLifecycleUnrecognized {
		return harnessLifecycleContentPrefix + "unrecognized moment"
	}
	return harnessLifecycleContentPrefix + moment
}

// ToolCallBoundsContextValue is the contextValue of a tool-call-bounds
// marker: the bound in seconds when Message parses as a positive integer,
// else one of the two fixed sentinels. Like the Content, it never carries
// free-form text.
func ToolCallBoundsContextValue(message string) string {
	if strings.TrimSpace(message) == "" {
		return ReasoningEffortNotConfigured
	}
	if n, err := strconv.Atoi(strings.TrimSpace(message)); err == nil && n > 0 {
		return strconv.Itoa(n)
	}
	return ReasoningEffortUnrecognized
}

// ToolCallBoundsContent is the fixed-vocabulary activity content for a
// agent.SystemSubtypeToolCallBounds marker.
func ToolCallBoundsContent(message string) string {
	if strings.TrimSpace(message) == "" {
		return toolCallBoundsNotConfiguredContent
	}
	if n, err := strconv.Atoi(strings.TrimSpace(message)); err == nil && n > 0 {
		return toolCallBoundsContentPrefix + strconv.Itoa(n) + "s (a call that runs past it fails back to the agent; the session continues)"
	}
	return toolCallBoundsInvalidContent
}

// ContextUsageContextKey is the contextKey a harness context notice
// carries, so the usage series can append the session event without
// parsing Content.
const ContextUsageContextKey = "contextUsage"

// ContextUsageContent is the fixed-vocabulary activity content for an
// agent.ContextUsageEvent. It names the harness, the source and the kind,
// then the measurements the harness reported — and only those. Unknown
// measurements are omitted from the sentence, never rendered as zero.
func ContextUsageContent(e agent.ContextUsageEvent) string {
	kind := string(e.NoticeKind)
	if kind == "" {
		kind = "threshold"
	}
	harness := e.Harness
	if harness == "" {
		harness = "harness"
	}
	var parts []string
	if e.UsedPercent != nil {
		parts = append(parts, fmt.Sprintf("%.1f%% of context used", *e.UsedPercent))
	}
	if e.InputTokens != nil {
		parts = append(parts, fmt.Sprintf("%d input tokens", *e.InputTokens))
	}
	if e.OutputTokens != nil {
		parts = append(parts, fmt.Sprintf("%d output tokens", *e.OutputTokens))
	}
	if e.ContextWindowSize != nil {
		parts = append(parts, fmt.Sprintf("%d-token window", *e.ContextWindowSize))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("%s %s (%s)", harness, kind, sourceOrUnknown(e.Source))
	}
	return fmt.Sprintf("%s %s (%s): %s", harness, kind, sourceOrUnknown(e.Source), strings.Join(parts, ", "))
}

func sourceOrUnknown(source string) string {
	if strings.TrimSpace(source) == "" {
		return "unknown source"
	}
	return source
}

// ContextUsageContextValue is the structured value of a harness context
// notice: kind plus only the reported measurements, formatted without
// units so the series can parse it. Unknown measurements are absent from
// the value, never zero.
func ContextUsageContextValue(e agent.ContextUsageEvent) string {
	kind := string(e.NoticeKind)
	if kind == "" {
		kind = "threshold"
	}
	parts := []string{"kind=" + kind}
	if e.Harness != "" {
		parts = append(parts, "harness="+e.Harness)
	}
	if e.UsedPercent != nil {
		parts = append(parts, "usedPercent="+strconv.FormatFloat(*e.UsedPercent, 'f', -1, 64))
	}
	if e.InputTokens != nil {
		parts = append(parts, "inputTokens="+strconv.FormatInt(*e.InputTokens, 10))
	}
	if e.OutputTokens != nil {
		parts = append(parts, "outputTokens="+strconv.FormatInt(*e.OutputTokens, 10))
	}
	if e.ContextWindowSize != nil {
		parts = append(parts, "contextWindowSize="+strconv.FormatInt(*e.ContextWindowSize, 10))
	}
	return strings.Join(parts, ";")
}

// summarizeToolUse produces a short one-line summary of a tool call,
// capped at MaxToolSummaryChars. The shared presentation rules pick the
// salient argument per tool family across harnesses (command with its
// shell wrapper removed, path, pattern, URL, description); a call with no
// such argument falls back to the bare tool name.
func summarizeToolUse(e agent.ToolUseEvent) string {
	return truncate(present.DescribeTool(e.ToolName, e.Input).Summary(), MaxToolSummaryChars)
}

// truncate clips s to at most n bytes, appending an ellipsis when
// the input was shortened. n <= 0 returns s untouched.
func truncate(s string, n int) string {
	if n <= 0 {
		return s
	}
	if len(s) <= n {
		return s
	}
	const ellipsis = "..."
	if n <= len(ellipsis) {
		return s[:n]
	}
	return s[:n-len(ellipsis)] + ellipsis
}

// truncateMiddle clips s to at most n bytes by keeping the head and the
// tail and eliding the middle. Tool output carries its load-bearing
// content at the edges — the command echo up front, the result (e.g. the
// `gh pr create` PR URL) at the end — so middle elision preserves both,
// where head-only truncation dropped trailing URLs whenever a tool was
// chatty. Cuts snap back to rune boundaries so the output stays valid
// UTF-8. n <= 0 returns s untouched.
func truncateMiddle(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	const sep = " […] "
	if n <= len(sep) {
		return truncate(s, n)
	}
	keep := n - len(sep)
	head := keep / 2
	tail := keep - head
	// Snap to rune boundaries: shrink the head, then grow the tail's
	// start forward, so neither slice splits a multi-byte rune.
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	tailStart := len(s) - tail
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	return s[:head] + sep + s[tailStart:]
}
