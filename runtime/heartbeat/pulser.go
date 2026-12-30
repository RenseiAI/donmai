package heartbeat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultInterval is the per-session heartbeat cadence. Aligned with
// the worker-level heartbeat in daemon/heartbeat.go for visual
// consistency in operator dashboards.
const DefaultInterval = 30 * time.Second

// DefaultContactTimeout bounds headless execution without a successful refresh.
const DefaultContactTimeout = 10 * time.Minute

// DefaultStrikesUntilLost is the consecutive rejection threshold that
// triggers a LostOwnership event. Mirrors MAX_HEARTBEAT_FAILURES from
// the legacy TS worker-runner.ts. Interactive sessions are exempt from
// the fuse entirely — see SessionClassInteractive.
const DefaultStrikesUntilLost = 3

// SessionClassInteractive is the Config.SessionClass value for a PTY-hosted
// interactive session. For this class heartbeat loss is NON-FATAL: the
// pulser never closes LostOwnership on failed ticks or a refused refresh
// (refreshed=false) — it degrades (logs loudly, reports Degraded) and keeps
// beating so the heartbeat resumes on its own when connectivity returns.
// Only the platform's explicit deterministic cancel ({"stop": true}) ends
// an interactive session through the pulser. Rationale: an interactive
// session hosts a human-attended PTY on a laptop — sleep/wake and network
// partitions are ordinary events, and killing a healthy child on a ~65s
// blip (or on the first post-wake tick's refreshed=false) destroys work
// the control plane could not have preserved. Every other class keeps the
// fail-fast fuse: a headless agent burning tokens without ownership should
// stop promptly.
const SessionClassInteractive = "interactive"

// DefaultMaxAttemptsPerTick is the HTTP retry budget for one tick.
// Mirrors apiRequestWithError in afclient/retry.go (3 attempts with
// 1s/2s/4s exponential backoff).
const DefaultMaxAttemptsPerTick = 3

// LostOwnershipError renders the terminal result text for a lost-ownership
// trip: the generic ErrLostOwnership string, suffixed with the HTTP status
// of the last failed lock-refresh tick when one was recorded (for example
// "session ownership lost (last lock-refresh status 401)"). A nil pulser
// or a zero status keeps the bare generic string. FailureMode values are
// untouched — this only lengthens the free-text Error.
func LostOwnershipError(p interface{ LastFailureStatus() int }) string {
	if p == nil {
		return ErrLostOwnership.Error()
	}
	if status := p.LastFailureStatus(); status != 0 {
		return ErrLostOwnership.Error() + fmt.Sprintf(" (last lock-refresh status %d)", status)
	}
	return ErrLostOwnership.Error()
}

// Sentinel errors. The runner uses errors.Is to detect a
// LostOwnership transition without scraping log lines.
var (
	// ErrLostOwnership is returned through Pulser.LostOwnership when
	// the platform has stopped accepting heartbeats for this session.
	// The runner halts work + relinquishes the worktree.
	ErrLostOwnership = errors.New("runtime/heartbeat: session ownership lost")
)

// Config carries the inputs Pulser needs. SessionID and BaseURL are
// required; the rest have sensible defaults.
type Config struct {
	// SessionID is the platform session UUID (path param of
	// /api/sessions/<id>/lock-refresh). Required.
	SessionID string
	// WorkerID is the daemon worker that owns the session. Sent in
	// the request body so the platform can detect a hand-off.
	WorkerID string
	// IssueID is the platform-side Linear issue UUID. The platform's
	// /api/sessions/<id>/lock-refresh handler keys the per-issue lock
	// on issue:lock:{IssueID} and rejects the request with 400 when
	// this is empty — so callers must populate it. Sourced
	// from prompt.QueuedWork.IssueID (camelCase "issueId" on the wire).
	IssueID string
	// BaseURL is the platform API base, e.g. "https://platform.example.com".
	// Required.
	BaseURL string
	// AuthToken is sent as Bearer in the Authorization header.
	// Optional — when empty no auth header is set (test paths use
	// httptest.Server without auth).
	AuthToken string
	// Traceparent and Tracestate carry the dispatch W3C trace context.
	// Empty values omit the corresponding request headers.
	Traceparent string
	Tracestate  string
	// SessionClass is the runtime session-class discriminator stamped on
	// every lock-refresh request body (wire field "sessionClass"). The
	// runner sets it to "interactive" for a PTY-hosted interactive session
	// so the platform's session-state store learns the class and its
	// activity-stall reaper / idle-watchdog exempts human think-time — an
	// interactive session must not be reaped while a human is thinking
	// (ADR-2026-07-12-interactive-pty-session-host § "sessionClass on the
	// host SessionState"; W4 amendment 4). Empty for every other mode:
	// the omitempty tag keeps the wire byte-identical for existing
	// (headless / interview) sessions, and an absent field reads as the
	// unclassified default the platform already assumes.
	//
	// SessionClassInteractive additionally flips the pulser's OWN loss
	// posture: heartbeat loss and refreshed=false become non-fatal
	// (degrade + keep beating + auto-resume) instead of closing
	// LostOwnership — see the SessionClassInteractive doc.
	SessionClass string
	// CredentialProvider returns the latest worker id + runtime token.
	// When set, every heartbeat tick calls it before posting so child
	// runners can pick up daemon-side runtime-token refreshes mid-session.
	CredentialProvider CredentialProvider

	// OnInject is invoked when the platform piggybacks an agent-memory
	// inject onto a successful lock-refresh response (refreshed=true AND
	// inject != nil). The pulser delivers the payload on the heartbeat
	// goroutine; implementations must be cheap + non-blocking (the runner
	// wires this to a non-blocking send onto its inject channel).
	//
	// The return value reports whether the payload is now the consumer's
	// responsibility AND acknowledgeable. True acks it back to the platform
	// (via the next request's AckedInject echo, or the Stop-time flush).
	// False leaves it unacked so the platform re-delivers it on a later
	// refresh — ack-or-requeue, never ack-and-drop. Returning false is the
	// correct answer for BOTH "my buffer is full" and "I have buffered it
	// but not yet delivered it"; a consumer in the second case confirms
	// later with [Pulser.AckInject].
	//
	// Nil OnInject means the session has NO consumer: the payload is left
	// unacked (so the platform requeues it) and the arrival is logged at
	// error level. It is deliberately NOT acked — a pulser that acks what it
	// cannot deliver destroys the message and reports success, which is the
	// worst possible failure mode for a transport whose whole contract is
	// ack-or-requeue.
	//
	// Wave 3 runtime memory-inject transport — the pulser already runs inside
	// the worker process that owns the live agent.Handle, so it is the only
	// authenticated channel that can reach Handle.Inject (the daemon poll
	// path is in the wrong process).
	OnInject func(InjectPayload) bool

	// MaxInjects, when positive, tells the server that this session can hold
	// that many messages at once and settle each on its own. A server that
	// supports this answers with the list of all unsettled messages, and
	// OnInject is called for each of them, in the list's order, on every
	// refresh. Any other server ignores it and offers one message at a time.
	// See [Pulser.InjectsListed].
	MaxInjects int

	// OnInjectsExpired is called with the deliveries the server has given up and
	// told their senders about. A consumer that still holds one must drop it and
	// report nothing. The server names each of them on several answers. Called
	// before OnInject, on the same goroutine. Optional.
	OnInjectsExpired func(deliveryIDs []string)

	// Interval overrides DefaultInterval. Zero falls back to default.
	Interval time.Duration
	// StrikesUntilLost overrides DefaultStrikesUntilLost. Zero falls
	// back to default.
	StrikesUntilLost int
	// ContactTimeout overrides DefaultContactTimeout for transport failures and 5xx.
	ContactTimeout time.Duration
	// MaxAttemptsPerTick overrides DefaultMaxAttemptsPerTick. Zero
	// falls back to default.
	MaxAttemptsPerTick int

	// HTTPClient overrides http.DefaultClient (tests inject
	// httptest.Server.Client()).
	HTTPClient *http.Client
	// Logger overrides slog.Default(). The pulser logs at debug for
	// successful ticks and warn for strikes.
	Logger *slog.Logger
	// Now overrides time.Now for deterministic tests.
	Now func() time.Time
	// Sleep overrides time.Sleep for inner-retry backoff in tests.
	Sleep func(time.Duration)
}

// RuntimeCredentials are the bearer-token credentials needed for a heartbeat
// request. Empty fields fall back to Config.WorkerID / Config.AuthToken.
type RuntimeCredentials struct {
	WorkerID  string
	AuthToken string
}

// CredentialProvider returns the freshest worker runtime credentials available
// to the caller. Implementations should be cheap and concurrency-safe.
type CredentialProvider func(context.Context) (RuntimeCredentials, error)

// InjectPayload is one agent-memory inject the platform piggybacks onto a
// lock-refresh response. DeliveryID is the platform-side queue row id the
// worker echoes back via [refreshRequest.AckedInject] on the next tick so
// the platform stops re-sending it. Text is the rendered memory block the
// runner injects into the live session as a follow-up user message.
//
// Kind discriminates the inject type:
//   - "" or "memory" — standard agent-memory block (existing behaviour; back-compat)
//   - "user"         — a user-turn message from an interactive interview session
//
// TurnID is present only for kind="user" injects and carries the turn
// correlation id the platform stamped when it enqueued the user turn
// (enqueueUserTurnInject). Absent for kind="memory" injects.
//
// Wire shape (platform → worker, nested under the lock-refresh response's
// optional "inject" object):
//
//	{"deliveryId": "...", "text": "...", "kind": "memory"|"user", "turnId": "..."}
//
// CONTRACT: defined in CONTRACT-FREEZE §3 and
// the shared inject wire contract (user message or runtime memory).
type InjectPayload struct {
	DeliveryID string `json:"deliveryId"`
	Text       string `json:"text"`
	// Kind is "memory" (default, back-compat) or "user" (interview turn).
	// Empty string is treated as "memory" by all consumers.
	Kind string `json:"kind,omitempty"`
	// TurnID is the turn correlation id for kind="user" injects.
	// Empty for kind="memory".
	TurnID string `json:"turnId,omitempty"`
	// Sender says who the message is from. The server sets it from the caller
	// it authenticated. Nil when the server does not say, and for memory.
	Sender *InjectSender `json:"sender,omitempty"`
	// Started is set in a list of messages when a turn with this one has begun
	// before, in this run or an earlier one (see [Pulser.InjectStarted]).
	Started bool `json:"started,omitempty"`
}

// InjectSenderKind is what the server knows about the sender of a message.
type InjectSenderKind string

const (
	// InjectFromOperator is a person the server has proven for this message. It
	// is the only kind that speaks for the operator.
	InjectFromOperator InjectSenderKind = "operator"
	// InjectFromAgent is another session.
	InjectFromAgent InjectSenderKind = "agent"
	// InjectFromPlatform is a notice of the control plane itself.
	InjectFromPlatform InjectSenderKind = "platform"
	// InjectFromUserToken came with a person's token: it is known whose access
	// it was, not who wrote it.
	InjectFromUserToken InjectSenderKind = "user_token"
)

// InjectSender names the sender of a message. A kind that is not listed above
// counts as an unknown sender, never as the operator.
type InjectSender struct {
	Kind InjectSenderKind `json:"kind"`
	ID   string           `json:"id,omitempty"`
	// Name is for display only. It is untrusted text.
	Name string `json:"name,omitempty"`
}

func (c Config) interval() time.Duration {
	if c.Interval > 0 {
		return c.Interval
	}
	return DefaultInterval
}

func (c Config) strikesUntilLost() int {
	if c.StrikesUntilLost > 0 {
		return c.StrikesUntilLost
	}
	return DefaultStrikesUntilLost
}

func (c Config) maxAttempts() int {
	if c.MaxAttemptsPerTick > 0 {
		return c.MaxAttemptsPerTick
	}
	return DefaultMaxAttemptsPerTick
}

// interactiveClass reports whether this pulser heartbeats an interactive
// session — the class for which heartbeat loss must degrade, never kill.
func (c Config) interactiveClass() bool {
	return c.SessionClass == SessionClassInteractive
}

func (c Config) client() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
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
		c.logger().Warn("heartbeat credential refresh failed; using cached credentials", "err", err)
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

// Pulser drives the heartbeat loop for one session. Construct via New
// then call Start; Stop releases resources.
type Pulser struct {
	cfg            Config
	onHeartbeatAck func(int64)

	mu          sync.Mutex
	stopped     bool
	stopCh      chan struct{}
	doneCh      chan struct{}
	lostCh      chan struct{}
	strikes     atomic.Int64
	lastContact atomic.Pointer[time.Time]
	offline     bool         // owned by the tick loop
	lastTick    atomic.Int64 // unix-millis
	// lastFailureStatus is the HTTP status of the most recent failed
	// lock-refresh tick (a 401/403 auth rejection, a 500, ...). Zero when
	// the last failure carried no HTTP response (transport error, decode
	// failure, refused refresh) or when no tick has failed yet. It is
	// stored BEFORE the strike increment in tick() so it is already
	// visible the moment the increment lets tripped() close LostOwnership;
	// read via LastFailureStatus so the runner's terminal result can name
	// the status that tripped the fuse.
	lastFailureStatus atomic.Int64

	// degraded marks the interactive non-fatal heartbeat-loss state: the
	// strike threshold was reached (or a refresh was refused) for a
	// SessionClass=interactive pulser, which degrades instead of closing
	// LostOwnership. Set on the crossing tick, cleared by the next
	// successful tick. Read via Degraded so the runner / operator surface
	// can mark the session "control plane unreachable" while it stays
	// alive.
	degraded atomic.Bool

	// authRejectionReported latches the one ERROR line a run of repeated
	// credential rejections (401/403/404) earns. Cleared by the next
	// successful tick.
	authRejectionReported atomic.Bool

	// stopRequested records that the platform sent the deterministic
	// operator-cancel signal ({"stop": true} on a lock-refresh response).
	// Set immediately before the LostOwnership channel is closed via the
	// fast in-band path so the runner can distinguish an operator cancel
	// (route to FailureOperatorCancelled — do NOT blind-re-dispatch) from
	// the 3-strike fuse (FailureLostOwnership). Read via StopRequested
	// after LostOwnership fires.
	stopRequested atomic.Bool

	// ackMu guards pendingAcks and lastEchoedAck. They used to be
	// heartbeat-goroutine-only, but [Pulser.AckInject] lets a CONSUMER
	// goroutine record an ack at the moment it actually delivers a payload
	// (see its doc), so the pair is now cross-goroutine state.
	ackMu sync.Mutex

	// pendingAcks are the deliveries known to have reached their destination
	// (OnInject accepted them outright, or the consumer confirmed them through
	// [Pulser.AckInject]) and not yet carried on an accepted request, oldest
	// first. A request has room for one ([refreshRequest.AckedInject]), so
	// several deliveries between two ticks leave one request after the other.
	// Guarded by ackMu.
	pendingAcks []string

	// startedInjects are the deliveries whose turn has begun and that no
	// accepted report has settled. Guarded by ackMu.
	startedInjects []string

	// syncCh asks the loop for one refresh now (see Sync).
	syncCh chan chan struct{}

	// injectsListed is whether the latest accepted answer had the list of
	// messages (see Config.MaxInjects).
	injectsListed atomic.Bool

	// lastEchoedAck is the AckedInject value most recently carried on a
	// request the platform answered 2xx — i.e. the ack we KNOW landed. It
	// rides every further request until a newer one takes its place. What is
	// still pending when Stop runs never rode a tick (short sessions exit
	// before the next heartbeat interval elapses), and flushPendingAck sends
	// it. Guarded by ackMu.
	lastEchoedAck string

	// deadLetters are the delivery reports queued by [Pulser.DeadLetterInject]
	// and not yet carried on a request the platform answered 2xx. They ride
	// EVERY request until echoed (the same at-least-once discipline as the ack
	// echo) and are flushed at Stop, because a short session that gives up on
	// a payload must still say so. Guarded by ackMu.
	deadLetters []DeadLetteredInject
}

// AckInject records that deliveryID has actually been DELIVERED to its
// destination surface, so the next request acks it and the platform stops
// re-offering it.
//
// It exists because "accepted onto a buffer" and "delivered" are different
// events for consumers whose delivery is gated on something outside the
// runner's control. An interactive PTY session is the extreme case: a notice
// waits for the human to finish typing, which may be minutes, and the session
// can end first. Acking at buffer time would stamp those payloads delivered
// and they would never be re-offered — accepted-and-lost. Such a consumer
// returns false from OnInject (leaving the payload unacked and re-offerable)
// and calls this once the write has landed.
//
// Safe to call from any goroutine, and a no-op on a nil Pulser or an empty
// deliveryID so callers need no nil dance.
func (p *Pulser) AckInject(deliveryID string) {
	if p == nil || deliveryID == "" {
		return
	}
	p.ackMu.Lock()
	defer p.ackMu.Unlock()
	// An acknowledgement the server has already accepted is sent again: it asks
	// for one by offering the message once more.
	if slices.Contains(p.pendingAcks, deliveryID) {
		return
	}
	p.pendingAcks = append(p.pendingAcks, deliveryID)
	p.deadLetters = slices.DeleteFunc(p.deadLetters, func(d DeadLetteredInject) bool { return d.DeliveryID == deliveryID })
}

// InjectStarted tells a server that lists its messages (InjectsListed) that a
// turn with this one has begun, so that it does not let the message expire
// during the turn. Every request repeats it until a report settles the message.
func (p *Pulser) InjectStarted(deliveryID string) {
	if p == nil || deliveryID == "" {
		return
	}
	p.ackMu.Lock()
	defer p.ackMu.Unlock()
	if !slices.Contains(p.startedInjects, deliveryID) {
		p.startedInjects = append(p.startedInjects, deliveryID)
	}
}

func (p *Pulser) startedState() []string {
	p.ackMu.Lock()
	defer p.ackMu.Unlock()
	return slices.Clone(p.startedInjects[:min(len(p.startedInjects), maxPendingDeadLetters)])
}

func (p *Pulser) forgetStartedLocked(deliveryID string) {
	p.startedInjects = slices.DeleteFunc(p.startedInjects, func(id string) bool { return id == deliveryID })
}

// InjectsListed reports whether the server lists every unsettled message of the
// session, as its latest nonempty answer did. One that does not holds the next message
// back until the current one is settled, so a consumer must not hold a message
// for long then. False on a nil Pulser.
func (p *Pulser) InjectsListed() bool { return p != nil && p.injectsListed.Load() }

// syncTimeout bounds how long a consumer waits in Sync for a slow server.
const syncTimeout = 10 * time.Second

// Sync refreshes now instead of at the next tick, and waits for the answer. A
// consumer calls it after a delivery: the server learns of it, and offers the
// next message, before the session goes on. It runs on the heartbeat goroutine,
// like every refresh. A failure is not a strike; the next tick tries again.
func (p *Pulser) Sync(ctx context.Context) {
	if p == nil {
		return
	}
	p.mu.Lock()
	ended := p.doneCh
	p.mu.Unlock()
	if ended == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	done := make(chan struct{})
	select {
	case p.syncCh <- done:
	case <-ended:
		return
	case <-ctx.Done():
		return
	}
	select {
	case <-done:
	case <-ended:
	case <-ctx.Done():
	}
}

// maxPendingDeadLetters bounds the dead-letter report buffer. One entry per
// delivery id per session and a session sees a handful at most, so the cap only
// exists so a pathological producer cannot grow this without limit.
const maxPendingDeadLetters = 128

// DeadLetteredInject reports one delivery this session established it will
// never place, and why. It rides back on the next lock-refresh so a producer
// that was told "queued" can learn the push died instead of watching a message
// stay eternally in flight.
//
// It is NOT an ack: the delivery stays unacked, so a producer that keeps a
// durable record (which is the floor under every harness) can still route it
// somewhere that can take it. The two facts are independent and both are
// reported.
type DeadLetteredInject struct {
	DeliveryID string `json:"deliveryId"`
	// Reason is a short stable token, not prose — it is wire vocabulary the
	// producer may branch on (see the runner's notice-dead-letter reasons).
	Reason string `json:"reason"`
}

// DeadLetterInject records that deliveryID will never be delivered by this
// session, and why.
//
// The failure this exists to prevent is a silent one: an inject rail with a
// single in-flight slot, no attempt cap and no exit other than success starves
// every later payload behind one that can never land, and nobody upstream can
// see it happen. A consumer that gives up must SAY it gave up. Reporting is
// idempotent per delivery id; safe from any goroutine; a no-op on a nil Pulser
// or empty deliveryID so callers need no nil dance.
func (p *Pulser) DeadLetterInject(deliveryID, reason string) {
	if p == nil || deliveryID == "" {
		return
	}
	p.ackMu.Lock()
	defer p.ackMu.Unlock()
	// One request must not say both about a delivery. The acknowledgement wins.
	if deliveryID == p.lastEchoedAck || slices.Contains(p.pendingAcks, deliveryID) {
		return
	}
	for _, d := range p.deadLetters {
		if d.DeliveryID == deliveryID {
			return
		}
	}
	if len(p.deadLetters) >= maxPendingDeadLetters {
		// The log is the fallback channel: the oldest report is dropped from
		// the wire echo, so it must be loud here or it disappears entirely.
		p.cfg.logger().Error("dead-letter report buffer full; dropping the oldest report from the wire echo",
			"sessionId", p.cfg.SessionID, "dropped", p.deadLetters[0].DeliveryID)
		p.deadLetters = p.deadLetters[1:]
	}
	p.deadLetters = append(p.deadLetters, DeadLetteredInject{DeliveryID: deliveryID, Reason: reason})
	p.cfg.logger().Warn("runtime inject dead-lettered by the consumer; reporting upstream, leaving unacked",
		"sessionId", p.cfg.SessionID, "deliveryId", deliveryID, "reason", reason)
}

// ackState snapshots what the next request carries: the acknowledgements, the
// oldest first, whether they are pending or only repeat the last one, and the
// pending dead-letter reports. Without the list a request has room for one
// acknowledgement.
func (p *Pulser) ackState() (acked []string, pending bool, dead []DeadLetteredInject) {
	p.ackMu.Lock()
	defer p.ackMu.Unlock()
	if len(p.deadLetters) > 0 {
		dead = append([]DeadLetteredInject(nil), p.deadLetters...)
	}
	switch {
	case p.InjectsListed():
		return slices.Clone(p.pendingAcks[:min(len(p.pendingAcks), maxPendingDeadLetters)]), len(p.pendingAcks) > 0, dead
	case len(p.pendingAcks) > 0:
		return []string{p.pendingAcks[0]}, true, dead
	case p.lastEchoedAck != "":
		return []string{p.lastEchoedAck}, false, dead
	default:
		return nil, false, dead
	}
}

// noteAckEchoed records that acks — and the dead-letter reports that rode with
// it — reached a request the platform answered 2xx. Only the reports actually
// sent are cleared, so one queued concurrently with the request survives to
// ride the next one.
func (p *Pulser) noteAckEchoed(acks []string, sent []DeadLetteredInject) {
	p.ackMu.Lock()
	defer p.ackMu.Unlock()
	if len(acks) > 0 {
		p.lastEchoedAck = acks[len(acks)-1]
		p.forgetPendingAcksLocked(acks)
	}
	p.forgetDeadLettersLocked(sent)
}

func (p *Pulser) forgetPendingAcksLocked(acks []string) {
	p.pendingAcks = slices.DeleteFunc(p.pendingAcks, func(id string) bool { return slices.Contains(acks, id) })
	for _, id := range acks {
		p.forgetStartedLocked(id)
	}
}

func (p *Pulser) forgetDeadLettersLocked(sent []DeadLetteredInject) {
	if len(sent) == 0 {
		return
	}
	echoed := make(map[string]struct{}, len(sent))
	for _, d := range sent {
		echoed[d.DeliveryID] = struct{}{}
		p.forgetStartedLocked(d.DeliveryID)
	}
	kept := p.deadLetters[:0]
	for _, d := range p.deadLetters {
		if _, done := echoed[d.DeliveryID]; !done {
			kept = append(kept, d)
		}
	}
	p.deadLetters = kept
}

// New returns a Pulser configured for the given session. Returns an
// error when SessionID or BaseURL is missing.
func New(cfg Config) (*Pulser, error) {
	if cfg.SessionID == "" {
		return nil, errors.New("runtime/heartbeat: SessionID required")
	}
	if cfg.BaseURL == "" {
		return nil, errors.New("runtime/heartbeat: BaseURL required")
	}
	return &Pulser{cfg: cfg, syncCh: make(chan chan struct{})}, nil
}

// NewWithAckObserver constructs a pulser that also reports successful session
// lock-refresh acknowledgements. The callback receives the exact LastTick
// snapshot synchronously; it should finish promptly. Refusals and failed
// attempts do not call it. A nil observer preserves New's behavior.
func NewWithAckObserver(cfg Config, observer func(int64)) (*Pulser, error) {
	p, err := New(cfg)
	if err != nil {
		return nil, err
	}
	p.onHeartbeatAck = observer
	return p, nil
}

// SetAckObserver replaces the successful-tick acknowledgement callback
// (see NewWithAckObserver). It exists so a caller that starts the pulser
// before its observation target exists — the runner starts liveness before
// provisioning yields a workarea — can rebind the observer once the target
// materialises, without rebuilding the pulser or dropping a beat. A nil
// observer disables observation. Safe to call from any goroutine; a tick
// in flight observes either the old or the new callback, never a mix.
func (p *Pulser) SetAckObserver(observer func(int64)) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.onHeartbeatAck = observer
	p.mu.Unlock()
}

// LostOwnership returns a channel that closes when the platform has
// stopped accepting heartbeats (3 consecutive ticks failed). The
// runner selects on this to abort the session early.
func (p *Pulser) LostOwnership() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lostCh == nil {
		p.lostCh = make(chan struct{})
	}
	return p.lostCh
}

// Strikes returns the current consecutive-failure count. Useful for
// observability; the runner usually only watches LostOwnership.
func (p *Pulser) Strikes() int {
	return int(p.strikes.Load())
}

// LastFailureStatus returns the HTTP status of the most recent failed
// lock-refresh tick (for example 401 when the runtime token expired out
// from under the session). Zero when the failure had no HTTP response
// (transport error, decode failure, refused refresh) or when no tick has
// failed yet. Safe to call from any goroutine; a nil receiver reports 0.
func (p *Pulser) LastFailureStatus() int {
	if p == nil {
		return 0
	}
	return int(p.lastFailureStatus.Load())
}

// StopRequested reports whether LostOwnership was closed by the platform's
// deterministic operator-cancel signal ({"stop": true} on a lock-refresh
// response) rather than by the 3-strike heartbeat fuse. The runner reads it
// after LostOwnership fires to fork to FailureOperatorCancelled (which is
// NOT blind-re-dispatched) instead of FailureLostOwnership.
func (p *Pulser) StopRequested() bool {
	return p.stopRequested.Load()
}

// LastTick returns the unix-ms timestamp of the most recent successful
// tick. Zero when no tick has succeeded yet.
func (p *Pulser) LastTick() int64 {
	return p.lastTick.Load()
}

// Degraded reports whether a pulser is in the non-fatal
// heartbeat-loss state (control plane unreachable / refresh refused past
// the strike threshold, session deliberately kept alive). Headless
// sessions degrade during their bounded contact gap. Clears
// automatically on the next successful tick.
func (p *Pulser) Degraded() bool {
	return p.degraded.Load()
}

// Start begins the heartbeat loop. The first tick fires synchronously
// before Start returns so the platform mirror updates without lag.
//
// The loop runs until ctx is cancelled, Stop is called, or the
// 3-strike threshold trips. Calling Start more than once on the same
// Pulser returns an error; build a new Pulser per session.
func (p *Pulser) Start(ctx context.Context) error {
	p.mu.Lock()
	if p.stopCh != nil {
		p.mu.Unlock()
		return errors.New("runtime/heartbeat: Start called twice")
	}
	if p.lostCh == nil {
		p.lostCh = make(chan struct{})
	}
	now := p.cfg.now()
	p.lastContact.Store(&now)
	p.stopCh = make(chan struct{})
	p.doneCh = make(chan struct{})
	p.mu.Unlock()

	// Fire the first tick synchronously so the platform sees an
	// immediate refresh rather than waiting one Interval.
	p.tick(ctx)
	if p.tripped() {
		// First tick already tripped — surface it but still kick the
		// loop so Stop semantics remain consistent.
		p.cfg.logger().Warn("heartbeat: first tick already failed",
			"sessionId", p.cfg.SessionID)
	}

	go p.run(ctx)
	return nil
}

// Stop signals the loop to exit and blocks until it has. Idempotent
// and safe to call from a deferred cleanup path. Returns nil; the
// signature matches context-aware shutdown helpers elsewhere in the
// codebase for symmetry.
//
// After the loop has drained, Stop flushes any pending inject ack: a
// short session often receives + applies an inject on one tick and exits
// before the next tick would have echoed the ack, stranding the inject
// delivered-but-unacked on the platform (it can never requeue it to a
// session that no longer exists). The flush is one best-effort ack-only
// request with its own timeout.
func (p *Pulser) Stop() error {
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return nil
	}
	p.stopped = true
	if p.stopCh != nil {
		close(p.stopCh)
	}
	doneCh := p.doneCh
	p.mu.Unlock()

	if doneCh != nil {
		<-doneCh
	}
	p.flushPendingAck()
	return nil
}

// finalAckFlushTimeout bounds the Stop-time ack flush so a dead platform
// cannot stall worker shutdown.
const finalAckFlushTimeout = 5 * time.Second

// flushPendingAck fires one best-effort report-only lock-refresh when
// something the consumer settled has not yet ridden a successful request:
// the most recently delivered inject's ack, or any dead-letter report.
//
// Both legs matter at Stop for the same reason — a short session exits before
// the next heartbeat interval elapses — and the dead-letter leg matters more,
// because a session that gave up on a payload and then said nothing is exactly
// the silent failure this rail exists to remove.
//
// Called from Stop strictly after the heartbeat loop has exited
// (happens-before via doneCh); the state is still read under ackMu because a
// consumer goroutine may call AckInject / DeadLetterInject at any point up to
// then. The response is deliberately ignored: the session is over, so any NEW
// inject the platform might piggyback must stay unacked for the platform
// to requeue elsewhere.
func (p *Pulser) flushPendingAck() {
	ctx, cancel := context.WithTimeout(context.Background(), finalAckFlushTimeout)
	defer cancel()
	for {
		acked, ackPending, dead := p.ackState()
		if !ackPending && len(dead) == 0 {
			return
		}
		if !ackPending {
			// Nothing to ack — carry the reports without claiming a delivery.
			acked = nil
		}
		_, err := p.postRefresh(ctx, acked, dead, 0)
		if isReportConflict(err) {
			err = p.reportOneByOne(ctx, acked, dead)
		} else if err == nil {
			p.noteAckEchoed(acked, dead)
		}
		if err != nil {
			p.cfg.logger().Warn("final inject ack/dead-letter flush failed",
				"sessionId", p.cfg.SessionID,
				"deliveryIds", acked,
				"deadLetters", len(dead),
				"err", err)
			return
		}
		p.cfg.logger().Debug("final inject ack/dead-letter flushed",
			"sessionId", p.cfg.SessionID,
			"deliveryIds", acked,
			"deadLetters", len(dead))
	}
}

// run is the inner loop driving subsequent ticks.
func (p *Pulser) run(ctx context.Context) {
	defer func() {
		p.mu.Lock()
		ch := p.doneCh
		p.mu.Unlock()
		if ch != nil {
			close(ch)
		}
	}()

	ticker := time.NewTicker(p.cfg.interval())
	defer ticker.Stop()

	for !p.ownershipLost() {
		var expiry <-chan time.Time
		if p.offline {
			expiry = time.After(p.remainingContactTime())
		}
		select {
		case <-expiry:
			if p.tripped() {
				return
			}
		case <-ctx.Done():
			return
		case <-p.stopChannel():
			return
		case done := <-p.syncCh:
			if err := p.doRefresh(ctx); err != nil {
				p.cfg.logger().Debug("heartbeat: refresh between ticks failed", "sessionId", p.cfg.SessionID, "err", err)
			}
			close(done)
			if p.ownershipLost() {
				return
			}
		case <-ticker.C:
			p.tick(ctx)
			// Exit on either the 3-strike fuse (tripped) or the fast
			// in-band immediate-lose path (ownershipLost set by
			// loseOwnershipNow inside doRefresh). Without the
			// ownershipLost check the loop would keep posting heartbeats
			// to a session the platform has already told us to stop until
			// strikes happen to reach the threshold.
			//
			// Interactive sessions never exit here on heartbeat loss:
			// tripped() is class-gated to false and refreshed=false does
			// not call loseOwnershipNow for them, so the loop keeps
			// ticking through a partition/sleep and the heartbeat resumes
			// by itself when connectivity returns. Their only exit paths
			// are ctx/Stop and the explicit operator stop ({"stop": true}
			// → loseOwnershipNow → ownershipLost).
			if p.tripped() || p.ownershipLost() {
				return
			}
		}
	}
}

func (p *Pulser) stopChannel() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopCh
}

// ownershipLost reports whether the LostOwnership channel has been closed,
// by either the 3-strike fuse (tripped) or the fast in-band immediate-lose
// path (loseOwnershipNow). Used by the run loop to exit promptly after an
// operator stop / hand-off without waiting for the strike counter.
func (p *Pulser) ownershipLost() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lostCh == nil {
		return false
	}
	select {
	case <-p.lostCh:
		return true
	default:
		return false
	}
}

// tripped checks the contact deadline during outages and the strike
// threshold for rejections. The first transition closes the LostOwnership channel.
// Interactive sessions have no fuse: heartbeat loss degrades (see
// SessionClassInteractive / Degraded) instead of closing LostOwnership,
// so for them tripped always reports false regardless of strikes.
func (p *Pulser) tripped() bool {
	if p.cfg.interactiveClass() {
		return false
	}
	if p.offline {
		if p.remainingContactTime() > 0 {
			return false
		}
	} else if int(p.strikes.Load()) < p.cfg.strikesUntilLost() {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lostCh != nil {
		// Close idempotently — already-closed channels panic on
		// re-close; guard with stopped flag set on close path.
		select {
		case <-p.lostCh:
			// already closed
		default:
			close(p.lostCh)
		}
	}
	return true
}

// ConfirmOwnership asks the platform now, outside the regular cadence, whether
// this session still holds its claim. A caller uses it right before a step it
// cannot take back. It returns ErrLostOwnership when the platform asks the
// session to stop or says that the claim is gone, and closes LostOwnership as
// a regular tick would.
//
// A refusal by status (401, 403, 404, 409, 410) can pass, for instance while
// the worker registers again or its credential rotates. So it asks again until
// the answer changes, the regular ticks give up, or the deadline of ctx is
// over; only then the refusal counts. The deadline should leave the platform
// as much time as the strikes of the regular ticks do.
//
// No answer is no refusal: it returns nil, and the strike counter of the
// regular ticks decides whether an outage has lasted too long.
//
// The request carries no acknowledgement, and an inject in its answer is left
// alone, so that the platform sends it again.
func (p *Pulser) ConfirmOwnership(ctx context.Context) error {
	refusal, misses := 0, 0
	for wait := time.Second; ; wait = min(2*wait, 10*time.Second) {
		if p.ownershipLost() {
			return ErrLostOwnership
		}
		out, err := p.postRefresh(ctx, nil, nil, 0)
		if err == nil {
			switch {
			case out != nil && out.Stop:
				p.stopRequested.Store(true)
			case out == nil || out.Refreshed || p.cfg.interactiveClass():
				return nil
			}
			p.lastFailureStatus.Store(0)
			p.loseOwnershipNow()
			return ErrLostOwnership
		}
		var statusErr *lockRefreshStatusError
		switch {
		case ctx.Err() != nil: // this request had no chance; the answer before it counts
		case !p.cfg.interactiveClass() && errors.As(err, &statusErr) && refusesClaim(statusErr.status):
			refusal, misses = statusErr.status, 0
		default:
			refusal = 0
			misses++
		}
		if misses < p.cfg.maxAttempts() && ctx.Err() == nil {
			if p.cfg.Sleep != nil {
				p.cfg.Sleep(wait)
				continue
			}
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
			continue
		}
		if refusal != 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			p.lastFailureStatus.Store(int64(refusal))
			p.loseOwnershipNow()
			return ErrLostOwnership
		}
		p.cfg.logger().Warn("heartbeat: the platform did not answer whether the session still holds its claim; going on",
			"sessionId", p.cfg.SessionID, "err", err)
		return nil
	}
}

// refusesClaim reports whether a lock-refresh status is an answer about this
// session's claim rather than a failure of the platform.
func refusesClaim(status int) bool {
	return isCredentialRejection(status) || status == http.StatusConflict || status == http.StatusGone
}

// loseOwnershipNow closes the LostOwnership channel immediately, bypassing
// the 3-strike fuse. It is the fast in-band leg of the deterministic cancel
// wire (Guard 3): called from doRefresh the instant the platform answers a
// lock-refresh with {"stop": true}, so the session dies within one heartbeat
// interval instead of waiting out three failed ticks. Idempotent — the same
// guarded-close pattern as tripped() — so a later strike-trip is a no-op.
// The lostCh is allocated lazily in Start/LostOwnership; on the off chance
// neither has run yet, allocate it here so the close target exists.
func (p *Pulser) loseOwnershipNow() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lostCh == nil {
		p.lostCh = make(chan struct{})
	}
	select {
	case <-p.lostCh:
		// already closed
	default:
		close(p.lostCh)
	}
}

// AckObserver returns the current successful-tick acknowledgement
// callback (see NewWithAckObserver and SetAckObserver). A nil return
// means observation is disabled. Safe to call from any goroutine.
func (p *Pulser) AckObserver() func(int64) {
	if p == nil {
		return nil
	}
	return p.ackObserver()
}

// ackObserver returns the current successful-tick acknowledgement
// callback under the pulser mutex. The observer is set at construction
// and may be rebound later via SetAckObserver; a tick in flight
// observes either the old or the new callback, never a mix.
func (p *Pulser) ackObserver() func(int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.onHeartbeatAck
}

func (p *Pulser) remainingContactTime() time.Duration {
	limit := p.cfg.ContactTimeout
	if limit <= 0 {
		limit = DefaultContactTimeout
	}
	return limit - p.cfg.now().Sub(*p.lastContact.Load())
}

// tick performs one heartbeat attempt — including up to maxAttempts
// inner HTTP retries — and updates the strike counter. Returns no
// error: state is observed via Strikes / LostOwnership.
func (p *Pulser) tick(ctx context.Context) {
	if !p.cfg.interactiveClass() {
		remaining := p.remainingContactTime()
		if p.offline && remaining <= 0 {
			return
		}
		if remaining > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, remaining)
			defer cancel()
		}
	}
	attempts := p.cfg.maxAttempts()
	var lastErr error
attemptLoop:
	for n := 1; n <= attempts; n++ {
		if deadline, ok := ctx.Deadline(); n > 1 && (ctx.Err() != nil || ok && !time.Now().Before(deadline)) {
			break
		}
		err := p.doRefresh(ctx)
		if err == nil {
			p.offline = false
			prev := p.strikes.Swap(0)
			// A recovered tick clears the retained failure status so a
			// later, unrelated ownership loss (hand-off, stop) does not
			// stamp a stale status from an already-recovered failure.
			p.lastFailureStatus.Store(0)
			p.authRejectionReported.Store(false)
			tick := p.cfg.now().UnixMilli()
			p.lastTick.Store(tick)
			if observer := p.ackObserver(); observer != nil {
				observer(tick)
			}
			if p.degraded.CompareAndSwap(true, false) {
				// Interactive degraded → healthy transition: connectivity
				// (or lock acceptance) returned and the heartbeat resumed
				// on its own — the whole point of the non-fatal posture.
				p.cfg.logger().Warn("heartbeat recovered: control plane reachable again — resuming normal heartbeat cadence",
					"sessionId", p.cfg.SessionID,
					"strikesCleared", prev)
			} else if prev > 0 {
				p.cfg.logger().Info("heartbeat recovered",
					"sessionId", p.cfg.SessionID,
					"strikesCleared", prev)
			}
			p.cfg.logger().Debug("heartbeat tick ok",
				"sessionId", p.cfg.SessionID, "attempt", n)
			return
		}
		lastErr = err
		if p.ownershipLost() {
			return
		}
		if n < attempts {
			backoff := time.Duration(1<<(n-1)) * time.Second
			if p.cfg.Sleep != nil {
				p.cfg.Sleep(backoff)
			} else {
				select {
				case <-ctx.Done():
					break attemptLoop
				case <-time.After(backoff):
				}
			}
		}
	}
	// Record the last attempt's HTTP status BEFORE the strike increment
	// lets the threshold close LostOwnership: the runner reads it the
	// moment the fuse trips, so recording after would race the reader and
	// surface 0 on the tripping tick. A non-status failure (transport
	// error, decode failure, refused refresh) records 0.
	var statusErr *lockRefreshStatusError
	if errors.As(lastErr, &statusErr) {
		p.lastFailureStatus.Store(int64(statusErr.status))
	} else {
		p.lastFailureStatus.Store(0)
	}
	strike := p.strikes.Add(1)
	var transport *url.Error
	unanswered := errors.As(lastErr, &transport) || errors.Is(lastErr, context.DeadlineExceeded)
	serverFailure := statusErr != nil && statusErr.status >= 500 && statusErr.status < 600
	if !p.cfg.interactiveClass() && (unanswered || serverFailure) {
		p.offline = true
		if p.degraded.CompareAndSwap(false, true) {
			p.cfg.logger().Warn("heartbeat: continuing without contact", "sessionId", p.cfg.SessionID, "err", lastErr)
		}
		return
	}
	p.offline = false
	p.cfg.logger().Warn("heartbeat tick failed",
		"sessionId", p.cfg.SessionID,
		"strike", strike,
		"strikesUntilLost", p.cfg.strikesUntilLost(),
		"err", lastErr)
	// A rejected CREDENTIAL that repeats is not a blip the strike counter
	// should absorb: it means every tick from here on presents credentials
	// the control plane no longer accepts. Say so once, at ERROR, on the
	// first repeat — an interactive session would otherwise keep counting
	// strikes for as long as it lives.
	if strike >= 2 && isCredentialRejection(int(p.lastFailureStatus.Load())) &&
		p.authRejectionReported.CompareAndSwap(false, true) {
		p.cfg.logger().Error("heartbeat rejected: the control plane keeps refusing this session's credentials; "+
			"the session is presenting stale credentials and will be treated as orphaned unless they are refreshed",
			"sessionId", p.cfg.SessionID,
			"status", p.lastFailureStatus.Load(),
			"strike", strike,
			"err", lastErr)
	}
	if p.cfg.interactiveClass() && int(strike) >= p.cfg.strikesUntilLost() &&
		p.degraded.CompareAndSwap(false, true) {
		// The crossing that would trip the fatal fuse for any other class.
		// Interactive sessions degrade instead: mark it, log it loudly
		// once, and keep beating — the session (a human-attended PTY)
		// stays alive and the heartbeat resumes when connectivity returns.
		p.cfg.logger().Warn("heartbeat degraded: control plane unreachable — interactive session stays alive, heartbeating continues until connectivity returns",
			"sessionId", p.cfg.SessionID,
			"strike", strike,
			"err", lastErr)
	}
}

// isCredentialRejection reports whether a lock-refresh status says the
// presented credentials (or the session they name) are not accepted.
func isCredentialRejection(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound
}

// refreshRequest is the body shape sent to /api/sessions/<id>/lock-refresh.
// Matches the legacy TS body plus the Wave 3 AckedInject echo and the W4
// SessionClass stamp.
type refreshRequest struct {
	WorkerID string `json:"workerId,omitempty"`
	IssueID  string `json:"issueId,omitempty"`
	// AckedInject echoes the DeliveryID of the inject the worker last
	// applied so the platform can mark it delivered and stop re-sending it.
	// Empty until the first inject is received. Wave 3 runtime memory-inject.
	AckedInject string `json:"ackedInject,omitempty"`
	// AckedInjects replaces AckedInject once the server has answered with
	// Injects: every delivery to acknowledge, not only one.
	AckedInjects []string `json:"ackedInjects,omitempty"`
	// StartedInjects names listed deliveries whose turn has begun. Repeat them
	// until settled, even when the latest offer used a single acknowledgement.
	StartedInjects []string `json:"startedInjects,omitempty"`
	// MaxInjects asks for the answer to list all unsettled messages
	// (Config.MaxInjects), up to this many.
	MaxInjects int `json:"maxInjects,omitempty"`
	// DeadLetteredInjects reports deliveries this session established it will
	// never place, with a reason each. Distinct from AckedInject in kind: an
	// ack says "delivered", a dead letter says "not delivered, and not by me
	// ever" — the delivery stays UNACKED so the producer can route it
	// elsewhere, but it stops being invisibly in-flight. Additive and
	// omitempty, so the wire is byte-identical for every session that never
	// gives up on one.
	DeadLetteredInjects []DeadLetteredInject `json:"deadLetteredInjects,omitempty"`
	// SessionClass carries the runtime session-class discriminator (e.g.
	// "interactive") so the platform's reaper / idle-watchdog exemption has
	// something to read (W4 amendment 4; the named cross-repo dependency W3
	// keys the interactive-session reaper exemption off). Empty for headless
	// / interview sessions; omitempty keeps the wire byte-identical for them.
	SessionClass string `json:"sessionClass,omitempty"`
}

// refreshResponse is the body shape returned by lock-refresh. The
// {"refreshed": false} case is treated as a strike-eligible failure
// because it means the platform did not extend the lock — the session
// has likely already been handed off. For non-interactive classes it
// additionally closes LostOwnership immediately; interactive sessions
// degrade instead (see SessionClassInteractive).
type refreshResponse struct {
	Refreshed bool `json:"refreshed"`
	// Stop is the deterministic operator-cancel signal: when the platform
	// has flipped the session to a terminal/stopping status it sets
	// {"stop": true} on the lock-refresh response. The pulser closes
	// LostOwnership IMMEDIATELY on this (one heartbeat interval, ~30s)
	// rather than waiting out the 3-strike fuse (~90s+) — the in-band fast
	// leg of the deterministic cancel wire (Guard 3). The wire field name
	// is EXACTLY "stop"; the platform half writes the same key.
	Stop bool `json:"stop"`
	// Inject is an optional agent-memory inject the platform piggybacks
	// onto a successful refresh. Only honoured when Refreshed is true (an
	// inject on a refused refresh is ignored — ownership was lost). Wave 3
	// runtime memory-inject.
	Inject *InjectPayload `json:"inject,omitempty"`
	// Injects answers MaxInjects: every message of the session that is not
	// settled, in the order to deliver them. Present even when empty; nil means
	// that the server does not support it. Inject is ignored when it is there.
	Injects *[]InjectPayload `json:"injects,omitempty"`
	// ExpiredInjects are deliveries the server has given up. A message that is
	// only missing from Injects is not one of them.
	ExpiredInjects []string `json:"expiredInjects,omitempty"`
}

// lockRefreshStatusError carries the HTTP status of a failed lock-refresh
// POST so tick() can retain it in LastFailureStatus without parsing the
// error string. Both Error() texts are byte-identical to the plain errors
// postRefresh used to return, so existing log assertions stay green.
type lockRefreshStatusError struct {
	status int
	msg    string
}

func (e *lockRefreshStatusError) Error() string { return e.msg }

// postRefresh issues one POST to /api/sessions/<id>/lock-refresh carrying
// the given acknowledgements and returns the decoded response. maxInjects is 0
// when no message can be taken any more. A nil
// response with a nil error means the platform answered 2xx with an empty
// body (some operator-mode deployments respond 204) — the request landed
// but there is nothing to decode.
func (p *Pulser) postRefresh(ctx context.Context, acks []string, dead []DeadLetteredInject, maxInjects int) (*refreshResponse, error) {
	if !p.cfg.interactiveClass() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultInterval)
		defer cancel()
	}
	creds := p.cfg.credentials(ctx)
	request := refreshRequest{
		WorkerID:            creds.WorkerID,
		IssueID:             p.cfg.IssueID,
		MaxInjects:          maxInjects,
		DeadLetteredInjects: dead,
		StartedInjects:      p.startedState(),
		SessionClass:        p.cfg.SessionClass,
	}
	if p.InjectsListed() {
		request.AckedInjects = acks
	} else if len(acks) > 0 {
		request.AckedInject = acks[0]
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	url := p.cfg.BaseURL + "/api/sessions/" + p.cfg.SessionID + "/lock-refresh"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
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
		return nil, fmt.Errorf("post: %w", err)
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode < 500 {
			p.recordContact(false)
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			// Auth-shaped failure: the credentials this tick presented were
			// rejected — almost always a worker runtime token that expired
			// or rotated out from under a still-running session holding a
			// stale snapshot. The strike/LostOwnership handling above this
			// call is unchanged; this only makes the error text an operator
			// greps for distinct from a generic outage (network blip,
			// platform 500) in tick()'s "heartbeat tick failed" log line.
			return nil, &lockRefreshStatusError{
				status: resp.StatusCode,
				msg:    fmt.Sprintf("lock-refresh: auth rejected (status %d) — runtime token likely expired or rotated out from under this session", resp.StatusCode),
			}
		}
		return nil, &lockRefreshStatusError{
			status: resp.StatusCode,
			msg:    fmt.Sprintf("lock-refresh: status %d", resp.StatusCode),
		}
	}
	var out refreshResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		if errors.Is(err, io.EOF) {
			p.recordContact(true)
			return nil, nil
		}
		return nil, fmt.Errorf("decode: %w", err)
	}
	p.recordContact(out.Refreshed && !out.Stop)
	return &out, nil
}

func (p *Pulser) recordContact(accepted bool) {
	now := p.cfg.now()
	prev := p.lastContact.Load()
	if accepted {
		p.lastContact.Store(&now)
	}
	if prev != nil && !p.cfg.interactiveClass() && p.degraded.CompareAndSwap(true, false) {
		p.cfg.logger().Warn("heartbeat: contact restored", "sessionId", p.cfg.SessionID, "gap", now.Sub(*prev))
	}
}

// isReportConflict reports whether the server refused a refresh because of a
// delivery report it carried.
func isReportConflict(err error) bool {
	var status *lockRefreshStatusError
	return errors.As(err, &status) && status.status == http.StatusConflict
}

// reportOneByOne sends each delivery report of a refused refresh on its own and
// drops the ones the server refuses again. What the answers offer is left for
// the refresh that follows.
func (p *Pulser) reportOneByOne(ctx context.Context, acks []string, dead []DeadLetteredInject) error {
	report := func(id string, acks []string, dead []DeadLetteredInject) error {
		_, err := p.postRefresh(ctx, acks, dead, 0)
		switch {
		case err == nil:
			p.noteAckEchoed(acks, dead)
			return nil
		case isReportConflict(err):
			p.cfg.logger().Warn("the server has already settled this delivery another way; dropping the report",
				"sessionId", p.cfg.SessionID, "deliveryId", id, "acknowledged", len(acks) > 0)
			p.ackMu.Lock()
			p.forgetPendingAcksLocked(acks)
			if slices.Contains(acks, p.lastEchoedAck) {
				p.lastEchoedAck = ""
			}
			p.forgetDeadLettersLocked(dead)
			p.ackMu.Unlock()
			return nil
		default:
			return err
		}
	}
	for _, ack := range acks {
		if err := report(ack, []string{ack}, nil); err != nil {
			return err
		}
	}
	for _, letter := range dead {
		if err := report(letter.DeliveryID, nil, []DeadLetteredInject{letter}); err != nil {
			return err
		}
	}
	return nil
}

// doRefresh issues one POST to /api/sessions/<id>/lock-refresh and
// returns nil only when the platform reports the lock was extended.
func (p *Pulser) doRefresh(ctx context.Context) error {
	acks, _, dead := p.ackState()
	out, err := p.postRefresh(ctx, acks, dead, p.cfg.MaxInjects)
	if (len(acks) > 0 || len(dead) > 0) && isReportConflict(err) {
		// The server has settled one of these deliveries another way, for
		// example because it expired. The same report would be refused on every
		// tick and end a healthy session as lost.
		if err := p.reportOneByOne(ctx, acks, dead); err != nil {
			return err
		}
		acks, dead = nil, nil
		out, err = p.postRefresh(ctx, nil, nil, p.cfg.MaxInjects)
	}
	if err != nil {
		return err
	}
	// The request landed (2xx) — the ack echo and the dead-letter reports it
	// carried are now known to the platform, regardless of the refresh verdict
	// below.
	p.noteAckEchoed(acks, dead)
	if out == nil {
		// A 204 confirms receipt but says nothing about list support.
		// Keep reporting starts for outstanding listed deliveries.
		return nil
	}
	if out.Stop {
		// Deterministic operator-cancel (Guard 3 fast in-band leg): the
		// platform flipped the session to a terminal/stopping status.
		// Close LostOwnership IMMEDIATELY (one heartbeat interval, ~30s)
		// instead of waiting out the 3-strike fuse, and record that this
		// was an operator cancel so the runner forks to
		// FailureOperatorCancelled rather than FailureLostOwnership. Do
		// NOT apply any piggybacked inject — the session is being torn
		// down.
		p.stopRequested.Store(true)
		// Clear any retained failure status before closing: the stop
		// verdict carries no HTTP failure, so a stale status from an
		// earlier recovered tick must not linger on the accessor.
		p.lastFailureStatus.Store(0)
		p.loseOwnershipNow()
		return errors.New("lock-refresh: platform requested stop (stop=true)")
	}
	if !out.Refreshed {
		// Ownership refused — do NOT apply any piggybacked inject. The
		// platform only routes injects to the current lock holder; a
		// refused refresh means we are no longer it.
		//
		// Interactive sessions do NOT die on a refused refresh. The most
		// likely cause is the first post-sleep/post-partition tick hitting
		// a control plane that timed the session's liveness out while the
		// host was asleep — killing the healthy human-attended PTY on that
		// single response is exactly the fail mode this class exists to
		// avoid. Degrade instead: return a strike-eligible error, keep
		// beating, and let a later accepted refresh (or the explicit
		// {"stop": true} cancel, which is still honored above) resolve it.
		if p.cfg.interactiveClass() {
			return errors.New("lock-refresh: platform refused (refreshed=false); interactive session degrades instead of stopping")
		}
		// Close LostOwnership IMMEDIATELY (the session has already been
		// handed off; there is nothing to gain from three more failed
		// ticks) — but leave stopRequested unset so the runner classifies
		// this as FailureLostOwnership, the correct mode for a hand-off,
		// not an operator cancel. Clear the retained status first: the
		// refusal itself carried a 2xx with no failure status, and the
		// tick's trailing store runs after this close, so without this a
		// reader racing the close would stamp a stale status from an
		// earlier tick onto the hand-off result.
		p.lastFailureStatus.Store(0)
		p.loseOwnershipNow()
		return errors.New("lock-refresh: platform refused (refreshed=false)")
	}
	// Wave 3 runtime memory-inject: the platform piggybacks one pending inject,
	// or the list of them, on a successful refresh. Deliver it to OnInject (the
	// runner's non-blocking channel send) and record its DeliveryID so the
	// next request acks it and the platform stops re-sending. A rejected
	// delivery (consumer buffer full) stays unacked so the platform
	// re-delivers on a later refresh — ack-or-requeue, never ack-and-drop.
	offers := []InjectPayload{}
	listed := p.cfg.MaxInjects > 0 && out.Injects != nil
	p.injectsListed.Store(listed)
	switch {
	case listed:
		offers = *out.Injects
	case out.Inject != nil:
		offers = append(offers, *out.Inject)
	}
	if len(out.ExpiredInjects) > 0 && p.cfg.OnInjectsExpired != nil {
		p.cfg.OnInjectsExpired(out.ExpiredInjects)
	}
	for _, offer := range offers {
		if !slices.Contains(out.ExpiredInjects, offer.DeliveryID) {
			p.offer(offer)
		}
	}
	return nil
}

// offer hands one message to the consumer.
func (p *Pulser) offer(offer InjectPayload) {
	switch {
	case p.cfg.OnInject == nil:
		// NO CONSUMER. This used to ack unconditionally, which destroyed
		// the payload silently and told the platform it had been
		// delivered. A pulser with no consumer cannot deliver anything,
		// so it must not claim to: leave it unacked (the platform
		// requeues it) and say so loudly, because a session reaching
		// this branch is misconfigured — the runner wires OnInject for
		// every run mode that has a reader.
		p.cfg.logger().Error("runtime inject arrived with no consumer wired; leaving unacked for requeue",
			"sessionId", p.cfg.SessionID,
			"deliveryId", offer.DeliveryID)
	case p.cfg.OnInject(offer):
		p.AckInject(offer.DeliveryID)
	default:
		// Either the consumer's buffer is full, or the consumer acks on
		// DELIVERY rather than on buffer and will call AckInject itself
		// once the payload lands. Both mean: do not ack here.
		p.cfg.logger().Debug("memory inject not acked by consumer; leaving unacked for re-delivery",
			"sessionId", p.cfg.SessionID,
			"deliveryId", offer.DeliveryID)
	}
}
