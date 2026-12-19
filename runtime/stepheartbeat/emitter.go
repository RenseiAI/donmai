// Package stepheartbeat emits a decoupled per-session step-liveness signal
// to the platform. It exists to close governor Class-1 stale detection: a
// runner process that is alive and holding its ownership lock (the
// runtime/heartbeat pulser keeps ticking) but is producing no genuine
// tool/token events for minutes (a slow build, a hung subprocess, a network
// stall) is otherwise invisible to the fast (60s) stale-detection class,
// because nothing writes agent_sessions.last_step_heartbeat or the Redis
// session:heartbeat:<id> pointer the governor reads.
//
// The Emitter POSTs every Interval (default 15s) to
//
//	POST {BaseURL}/api/sessions/{SessionID}/step-heartbeat
//	{"workerId": "<worker>", "emittedAt": "<RFC3339>"}
//
// so the platform route can stamp agent_sessions.last_step_heartbeat +
// last_progress_at and refresh the Redis session:heartbeat pointer.
//
// This is deliberately a sibling of runtime/heartbeat (ownership
// lock-refresh) and runtime/activity (genuine-event ingest): it shares their
// Config / New / Start(ctx) / Stop() lifecycle so it drops into the runner
// identically. Unlike the ownership pulser, a step-heartbeat outage MUST NOT
// affect the session — every POST is best-effort (a 404 from a platform
// build without the companion route, a network error, any non-2xx) is logged
// and swallowed, mirroring maybePostRunning in runtime/activity/poster.go.
//
// The 15s cadence is calibrated against the platform's
// SESSION_STALE_THRESHOLD_MS (60s) — see
// donmai-libraries/packages/server/src/session-heartbeat.ts
// (DEFAULT_SESSION_HEARTBEAT_INTERVAL_MS = 15_000) and
// ADR-2026-04-29-long-running-runtime-substrate.md Decision 5. Do NOT
// parametrize the default away from 15s: a faster/slower daemon cadence
// silently desyncs the 60s governor threshold.
package stepheartbeat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	spanruntime "github.com/RenseiAI/donmai/runtime/span"
)

// DefaultInterval is the step-heartbeat cadence. Calibrated against the
// platform's SESSION_STALE_THRESHOLD_MS (60s): four beats fit inside one
// stale window so a single dropped POST never trips the governor.
const DefaultInterval = 15 * time.Second

// DefaultHTTPTimeout bounds one POST when the caller does not inject an
// [http.Client]. Step heartbeats are tiny; 5s is generous.
const DefaultHTTPTimeout = 5 * time.Second

// RuntimeCredentials are the bearer-token credentials needed for a
// step-heartbeat POST. Empty fields fall back to the corresponding [Config]
// fields. Mirrors runtime/heartbeat.RuntimeCredentials and
// runtime/activity.RuntimeCredentials so the runner can share one provider
// implementation across all three seams.
type RuntimeCredentials struct {
	WorkerID  string
	AuthToken string
}

// CredentialProvider returns the freshest worker runtime credentials
// available to the caller. Implementations should be cheap and
// concurrency-safe; the emitter invokes it before every POST so daemon-side
// runtime-token refreshes propagate without a restart.
type CredentialProvider func(context.Context) (RuntimeCredentials, error)

// Config carries the inputs Emitter needs. SessionID and BaseURL are
// required; the rest have sensible defaults.
type Config struct {
	// SessionID is the platform session UUID (path param of
	// /api/sessions/<id>/step-heartbeat). Required.
	SessionID string
	// WorkerID is the daemon worker that owns the session. Sent in the
	// request body so the platform can attribute the beat.
	WorkerID string
	// BaseURL is the platform API base, e.g. "https://platform.example.com".
	// Required.
	BaseURL string
	// AuthToken is sent as Bearer in the Authorization header. Empty means
	// no auth header — used by tests against unauthenticated httptest.Server
	// instances.
	AuthToken string
	// Traceparent and Tracestate carry the dispatch W3C trace context.
	// Each field is emitted only when it passes validation
	// (spanruntime.ValidTraceparent / spanruntime.ValidTracestate); a
	// malformed or absent field is omitted while the beat still sends.
	// Runner sanitizing covers the consumer boundary; emitter validation
	// covers direct embedders.
	Traceparent string
	Tracestate  string
	// CredentialProvider returns the latest worker id + runtime token. When
	// set, every tick calls it before posting so child runners pick up
	// daemon-side runtime-token refreshes mid-session.
	CredentialProvider CredentialProvider
	// UsageProvider returns the session's current cumulative usage total.
	// When set, every beat carries it as the `usage` object
	// (inputTokens, outputTokens, cachedInputTokens, totalCostUsd — all
	// optional, omitted when zero). When nil, or while the snapshot is
	// fully zero, the beat keeps today's body shape (workerId + emittedAt
	// only) so older readers see no change. The emitter clamps the
	// reported values so they never decrease within the session: a
	// regressed snapshot is reported as the previous beat's values.
	//
	// The beat also carries cache-write tokens (the total plus the
	// five-minute and one-hour subsets) when the snapshot has them. The
	// emitter keeps no cache counts of its own: they are exactly the
	// provider's snapshot, floored so they never decrease.
	UsageProvider UsageProvider

	// Interval overrides DefaultInterval. Zero falls back to the 15s
	// default; do NOT override it in production (see package doc).
	Interval time.Duration

	// HTTPClient overrides the default client (tests inject
	// httptest.Server.Client()).
	HTTPClient *http.Client
	// Logger overrides slog.Default(). The emitter logs at debug for
	// successful beats and warn for swallowed failures.
	Logger *slog.Logger
	// Now overrides time.Now for deterministic tests.
	Now func() time.Time
}

func (c Config) interval() time.Duration {
	if c.Interval > 0 {
		return c.Interval
	}
	return DefaultInterval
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

// credentials resolves the freshest runtime credentials, falling back to the
// static Config values when CredentialProvider is unset or errors. Mirrors
// the heartbeat/activity packages so callers can share one provider.
func (c Config) credentials(ctx context.Context) RuntimeCredentials {
	creds := RuntimeCredentials{
		WorkerID:  c.WorkerID,
		AuthToken: c.AuthToken,
	}
	if c.CredentialProvider == nil {
		return creds
	}
	fresh, err := c.CredentialProvider(ctx)
	if err != nil {
		c.logger().Warn("step-heartbeat credential refresh failed; using cached credentials", "err", err)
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

// UsageSnapshot is the session's cumulative usage total as the runner's
// accumulator counted it. Every field is optional: zero values are omitted
// from the wire body so a beat with nothing metered yet keeps today's
// shape. Values never decrease within a session — the emitter clamps a
// regressed snapshot up to the previous beat's values.
//
// Like the other counters, the cache fields are cumulative for the session
// (not per beat). CachedInputTokens is the cache-read count.
// CacheWriteTokens is the cache-write total; CacheWrite5mTokens and
// CacheWrite1hTokens are subsets of it by cache lifetime. Invariant, the
// same as the cost record's: when either subset is set the two sum to the
// total; when both are zero and the total is not, the split was not
// reported and is not inferred. The provider's meter decides this (see
// agent.CacheWriteSplit and agent.CacheWriteSplitMissing); the emitter
// passes it through. The split can therefore be absent on a later beat
// (a call with writes and no valid split arrives) and present again on a
// still later one (a final result carrying a valid split is authoritative).
// A receiver must treat an absent split as "not reported" and must not
// carry an earlier split forward. The names match the final result body's
// cache fields.
type UsageSnapshot struct {
	InputTokens        int64   `json:"inputTokens,omitempty"`
	OutputTokens       int64   `json:"outputTokens,omitempty"`
	CachedInputTokens  int64   `json:"cachedInputTokens,omitempty"`
	CacheWriteTokens   int64   `json:"cacheWriteTokens,omitempty"`
	CacheWrite5mTokens int64   `json:"cacheWrite5mTokens,omitempty"`
	CacheWrite1hTokens int64   `json:"cacheWrite1hTokens,omitempty"`
	TotalCostUsd       float64 `json:"totalCostUsd,omitempty"`
}

// UsageProvider returns the session's current cumulative usage total.
// Implementations should be cheap and concurrency-safe; the emitter
// invokes it before every POST. A zero snapshot means "nothing metered
// yet" and is left off the wire body.
type UsageProvider func(context.Context) UsageSnapshot

func (u UsageSnapshot) isZero() bool { return u == UsageSnapshot{} }

// clampFloor returns u with every field raised to at least the matching
// field of prev, so reported usage never decreases within a session. The
// cache-write total and its split move together so the split invariant
// holds: a snapshot whose total is below prev's is replaced by prev's
// write fields as a unit. Otherwise the provider's write fields pass
// through untouched: the meters behind it already decide when a split is
// unset or restored, and the emitter keeps no second notion of a gap.
func (u UsageSnapshot) clampFloor(prev UsageSnapshot) UsageSnapshot {
	out := UsageSnapshot{
		InputTokens:        max(u.InputTokens, prev.InputTokens),
		OutputTokens:       max(u.OutputTokens, prev.OutputTokens),
		CachedInputTokens:  max(u.CachedInputTokens, prev.CachedInputTokens),
		CacheWriteTokens:   u.CacheWriteTokens,
		CacheWrite5mTokens: u.CacheWrite5mTokens,
		CacheWrite1hTokens: u.CacheWrite1hTokens,
		TotalCostUsd:       max(u.TotalCostUsd, prev.TotalCostUsd),
	}
	if u.CacheWriteTokens < prev.CacheWriteTokens {
		out.CacheWriteTokens = prev.CacheWriteTokens
		out.CacheWrite5mTokens = prev.CacheWrite5mTokens
		out.CacheWrite1hTokens = prev.CacheWrite1hTokens
	}
	return out
}

// stepHeartbeatBody is the request body sent to
// POST /api/sessions/<id>/step-heartbeat. WorkerID attributes the beat;
// EmittedAt is a monotonic RFC3339 timestamp the platform stamps onto
// agent_sessions.last_step_heartbeat + last_progress_at. Usage carries the
// session's cumulative usage total (tokens, cache reads and writes, cost)
// when the runner has metered any; it is
// omitted while nothing is metered and on builds without a UsageProvider,
// so older readers see no change.
type stepHeartbeatBody struct {
	WorkerID  string         `json:"workerId,omitempty"`
	EmittedAt string         `json:"emittedAt"`
	Usage     *UsageSnapshot `json:"usage,omitempty"`
}

// Emitter drives the step-heartbeat loop for one session. Construct via New,
// call Start to launch the loop, and Stop to shut it down. All methods are
// safe for concurrent use.
type Emitter struct {
	cfg Config

	mu      sync.Mutex
	started bool
	stopped bool
	stopCh  chan struct{}
	doneCh  chan struct{}
	// lastUsage is the usage the previous beat reported, guarded by mu.
	// A regressed snapshot is clamped up to it so values never
	// decrease within a session.
	lastUsage UsageSnapshot
	// authRejections counts consecutive step-heartbeat POSTs the platform
	// rejected with 401/403. It increments on each auth rejection, resets
	// to 0 on the next 2xx, and is left unchanged by every other outcome
	// (a 404 from a build without the companion route, a network error,
	// any other non-2xx) so the count names credential rejections only.
	// Read via AuthRejections.
	authRejections atomic.Int64
}

// New validates cfg and returns a non-started Emitter. Returns an error when
// SessionID or BaseURL is missing.
func New(cfg Config) (*Emitter, error) {
	if cfg.SessionID == "" {
		return nil, errors.New("runtime/stepheartbeat: SessionID required")
	}
	if cfg.BaseURL == "" {
		return nil, errors.New("runtime/stepheartbeat: BaseURL required")
	}
	return &Emitter{cfg: cfg}, nil
}

// Start begins the step-heartbeat loop. The first beat fires synchronously
// before Start returns so the platform sees an immediate signal rather than
// waiting one Interval (mirrors the ownership pulser's synchronous first
// tick). The loop then runs until ctx is cancelled or Stop is called.
// Calling Start more than once returns an error; build a new Emitter per
// session.
func (e *Emitter) Start(ctx context.Context) error {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return errors.New("runtime/stepheartbeat: Start called twice")
	}
	e.started = true
	e.stopCh = make(chan struct{})
	e.doneCh = make(chan struct{})
	e.mu.Unlock()

	// Fire the first beat synchronously so the platform stamps
	// last_step_heartbeat immediately on session start.
	e.beat(ctx)

	go e.run(ctx)
	return nil
}

// AuthRejections returns the count of consecutive step-heartbeat POSTs
// the platform rejected with 401/403. It resets to 0 on the next 2xx;
// every other outcome leaves it unchanged. Safe to call from any
// goroutine; a nil receiver reports 0.
func (e *Emitter) AuthRejections() int {
	if e == nil {
		return 0
	}
	return int(e.authRejections.Load())
}

// Stop signals the loop to exit and blocks until it has. Idempotent and safe
// to call from a deferred cleanup path. Returns nil; the signature matches
// the sibling Stop helpers for symmetry.
func (e *Emitter) Stop() error {
	e.mu.Lock()
	if e.stopped {
		e.mu.Unlock()
		return nil
	}
	e.stopped = true
	if e.stopCh != nil {
		close(e.stopCh)
	}
	doneCh := e.doneCh
	e.mu.Unlock()

	if doneCh != nil {
		<-doneCh
	}
	return nil
}

// run is the inner loop driving subsequent beats every Interval.
func (e *Emitter) run(ctx context.Context) {
	defer func() {
		e.mu.Lock()
		ch := e.doneCh
		e.mu.Unlock()
		if ch != nil {
			close(ch)
		}
	}()

	ticker := time.NewTicker(e.cfg.interval())
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-e.stopChannel():
			return
		case <-ticker.C:
			e.beat(ctx)
		}
	}
}

// currentUsage snapshots the UsageProvider, clamps the snapshot so it
// never decreases below the previous beat, and records it. It returns nil
// when no provider is configured or nothing is metered yet, keeping the
// beat's body at today's shape.
func (e *Emitter) currentUsage(ctx context.Context) *UsageSnapshot {
	if e.cfg.UsageProvider == nil {
		return nil
	}
	snap := e.cfg.UsageProvider(ctx)
	e.mu.Lock()
	defer e.mu.Unlock()
	snap = snap.clampFloor(e.lastUsage)
	e.lastUsage = snap
	if snap.isZero() {
		return nil
	}
	out := snap
	return &out
}

func (e *Emitter) stopChannel() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.stopCh
}

// beat performs one best-effort step-heartbeat POST. A failure (network
// error, 404 from a platform build without the companion route, any non-2xx)
// is logged and swallowed — a step-heartbeat outage must NEVER fail the
// session. Mirrors maybePostRunning's failure posture in
// runtime/activity/poster.go.
func (e *Emitter) beat(ctx context.Context) {
	client := e.cfg.client()
	if client.Timeout <= 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultHTTPTimeout)
		defer cancel()
	}
	creds := e.cfg.credentials(ctx)
	body, err := json.Marshal(stepHeartbeatBody{
		WorkerID:  creds.WorkerID,
		EmittedAt: e.cfg.now().UTC().Format(time.RFC3339),
		Usage:     e.currentUsage(ctx),
	})
	if err != nil {
		e.cfg.logger().Debug("step-heartbeat marshal failed",
			"sessionId", e.cfg.SessionID, "err", err)
		return
	}
	url := e.cfg.BaseURL + "/api/sessions/" + e.cfg.SessionID + "/step-heartbeat"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		e.cfg.logger().Debug("step-heartbeat new request failed",
			"sessionId", e.cfg.SessionID, "err", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if spanruntime.ValidTraceparent(e.cfg.Traceparent) {
		req.Header.Set("traceparent", e.cfg.Traceparent)
	}
	if spanruntime.ValidTracestate(e.cfg.Tracestate) {
		req.Header.Set("tracestate", e.cfg.Tracestate)
	}
	if creds.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+creds.AuthToken)
	}
	resp, err := client.Do(req)
	if err != nil {
		e.cfg.logger().Debug("step-heartbeat post failed",
			"sessionId", e.cfg.SessionID, "err", err)
		return
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			// Auth-shaped failure: the credentials this beat presented were
			// rejected — almost always a worker runtime token that expired
			// or rotated out from under a still-running child holding a
			// stale snapshot. Still swallowed (a step-heartbeat outage must
			// never fail the session), but surfaced at WARN with a distinct
			// message instead of folding into the routine Debug line below,
			// so credential expiry is actually visible in daemon logs
			// rather than vanishing into "beats fail sometimes, that's
			// fine" silence.
			e.cfg.logger().Warn("step-heartbeat auth rejected — runtime credentials likely expired or rotated out from under this session",
				"sessionId", e.cfg.SessionID,
				"status", resp.StatusCode,
				"consecutiveAuthRejections", e.authRejections.Add(1))
			return
		}
		// Best-effort: a 404 (platform build without the companion route
		// yet) or any other non-2xx is logged and swallowed. The daemon
		// emitter sits inert against an unmodified platform without ever
		// disturbing the run.
		e.cfg.logger().Debug("step-heartbeat non-2xx",
			"sessionId", e.cfg.SessionID,
			"status", resp.StatusCode)
		return
	}
	e.cfg.logger().Debug("step-heartbeat posted",
		"sessionId", e.cfg.SessionID)
	e.authRejections.Store(0)
}
