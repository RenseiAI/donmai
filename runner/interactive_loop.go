package runner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/attachclient"
	"github.com/RenseiAI/donmai/attachwire"
	"github.com/RenseiAI/donmai/runtime/activity"
	"github.com/RenseiAI/donmai/runtime/heartbeat"
	"github.com/RenseiAI/donmai/runtime/state"
)

// interactiveLivenessPulser is the optional slice of *heartbeat.Pulser that
// carries interactive capture-health and input-state liveness on lock-refresh
// heartbeats. Optional so existing test fakes implementing interactivePulser
// stay untouched.
type interactiveLivenessPulser interface {
	SetLivenessProvider(func() heartbeat.LivenessSnapshot)
}

// deliveryObservableSink is the optional slice of *activity.Poster that
// reports per-event delivery outcomes to the capture-health tracker.
type deliveryObservableSink interface {
	SetOnDelivery(func(activity.DeliveryEvent))
	Stats() activity.DeliveryStats
}

// ptyOutputSeqSource is the optional slice of *ptyhost.Session that exposes
// the latest PTY output frame sequence for liveness observation.
type ptyOutputSeqSource interface {
	LastOutputSeq() attachwire.HostSeq
}

func unwrapDeliveryObservable(sink activitySink) deliveryObservableSink {
	for sink != nil {
		if obs, ok := sink.(deliveryObservableSink); ok {
			return obs
		}
		if es, ok := sink.(*executionEventSink); ok {
			sink = es.primary
			continue
		}
		return nil
	}
	return nil
}

func toHeartbeatLiveness(s activity.CaptureSnapshot) heartbeat.LivenessSnapshot {
	out := heartbeat.LivenessSnapshot{
		InputState: s.InputState,
	}
	if !s.LastObservedAt.IsZero() {
		out.LastActivityAt = s.LastObservedAt.UTC().Format(time.RFC3339)
	}
	cs := &heartbeat.CaptureState{
		State:  s.State,
		Reason: s.Reason,
	}
	if !s.Since.IsZero() {
		cs.Since = s.Since.UTC().Format(time.RFC3339)
	}
	out.ActivityCapture = cs
	return out
}

// Relay-attach env var names. Deliberately generic + brand-neutral so any
// relay provisioner (the local daemon, an e2b sandbox metadata endpoint, …)
// injects them identically — the OSS attach client never learns a platform
// hostname. The composing daemon injects BOTH to drive the outbound relay
// attach, or NEITHER for a valid OSS-standalone local-only session; exactly
// one is a deployment misconfiguration the runner fails loud on.
//
// ATTACH_TOKEN_FILE is the optional token-refresh rail: a provisioner that
// maintains a fresh short-exp attach token (re-minted before each expiry) may
// point this at a file it atomically rewrites; the runner then re-reads it
// before each carrier attempt and on degraded-lane refreshes, so a reconnect
// AFTER the initial token's exp still presents a live token. It is meaningful
// only alongside the attach pair — ATTACH_TOKEN remains the initial value and
// the fallback — and a stray ATTACH_TOKEN_FILE with no attach pair is ignored.
const (
	envAttachURL   = "ATTACH_URL"
	envAttachToken = "ATTACH_TOKEN"
	// #nosec G101 -- an env var NAME (the runner reads a path from it), not a credential.
	envAttachTokenFile = "ATTACH_TOKEN_FILE"

	// maxInitialPromptBytes leaves one byte for the appended newline so the
	// complete first PTY input stays within the conservative 1,024-byte
	// canonical-mode boundary shared by the supported host environments.
	// It applies ONLY to harnesses that type the seed into the live PTY
	// after spawn (see interactiveInitialPromptLimit): argv-carried seeds
	// never cross the line discipline and use maxArgvSeedPromptBytes.
	maxInitialPromptBytes = 1023

	// maxArgvSeedPromptBytes bounds an interactive initial prompt carried
	// as a spawned argv element (the positional prompt argument) rather
	// than typed into the live PTY. No kernel line discipline applies to
	// argv, so the ceiling only needs to stop an unbounded caller payload
	// from becoming an unbounded spawn argument — 32 KiB holds real
	// coordinator briefs (~3 KiB observed) with wide headroom.
	maxArgvSeedPromptBytes = 32 << 10

	// maxAttachTokenFileBytes is deliberately generous for a compact host JWT
	// while bounding a provisioner-controlled file read to a small allocation.
	maxAttachTokenFileBytes = 16 << 10
)

// interactiveInitialPromptLimitForProvider selects the pre-spawn byte
// ceiling for an interactive initial prompt from the resolved harness's
// own live manifest (see interactiveInitialPromptLimit). A provider that
// declares no manifest keeps the conservative PTY bound.
func interactiveInitialPromptLimitForProvider(provider agent.Provider) int {
	if hp, ok := provider.(agent.HarnessProvider); ok {
		return interactiveInitialPromptLimit(hp.Manifest())
	}
	return maxInitialPromptBytes
}

func interactiveInitialPromptLimit(manifest agent.HarnessManifest) int {
	// The ceiling follows the harness's own declared human-controlled user
	// delivery — never inferred from the harness's name. Only deliveries
	// PROVEN to ride a spawned argv element (the positional prompt argument
	// each harness's interactive argv builder appends last) take the wider
	// ceiling: argv never crosses the kernel line discipline. Everything
	// else — the shell/stub seeds typed into the live PTY after spawn, an
	// unsupported or empty delivery, and any future kind this selector does
	// not recognise — keeps the conservative PTY bound, because a seed
	// larger than MAX_CANON typed into a canonical-mode terminal arrives
	// truncated.
	if profile, ok := manifest.PromptProfile(agent.PromptModeHumanControlled); ok {
		switch profile.UserDelivery {
		case agent.PromptDeliveryClaudePTYSeed, agent.PromptDeliveryCodexPTYSeed,
			agent.PromptDeliveryPiPTYSeed, agent.PromptDeliveryMusePTYSeed,
			agent.PromptDeliveryACPSessionPrompt:
			return maxArgvSeedPromptBytes
		}
	}
	return maxInitialPromptBytes
}

var (
	errAttachTokenFileOversized = errors.New("attach token file exceeds the JWT size limit")
	errAttachTokenFileEmpty     = errors.New("attach token file is empty")
	errAttachTokenFileMalformed = errors.New("attach token file does not contain a syntactically valid compact JWT")
)

// interactiveSessionClass returns the sessionClass discriminator the runner
// stamps on the heartbeat lock-refresh body: "interactive" for the
// PTY-hosted interactive dispatch, "" for every other mode (the heartbeat
// wire's omitempty tag then keeps the body byte-identical for existing
// headless / interview sessions). Named so the constant is written once and
// the loop.go heartbeat wiring reads it declaratively (W4 amendment 4).
//
// Returns heartbeat.SessionClassInteractive (== interactiveRunMode) rather
// than the local run-mode constant: the pulser keys its NON-FATAL loss
// posture (degrade + keep beating instead of LostOwnership on heartbeat
// loss / refreshed=false) off exact equality with that constant, so the
// stamp and the gate must never drift apart.
func interactiveSessionClass(qw QueuedWork) string {
	if qw.isInteractive() {
		return heartbeat.SessionClassInteractive
	}
	return ""
}

// sessAdapter bridges an agent.InteractiveSession to the structurally-
// identical attachclient.Session. The two surfaces match method-for-method
// EXCEPT Subscribe's return type (attachclient.Subscription vs
// agent.InteractiveSubscription), and Go interface satisfaction is nominal
// for method return types — so the host leg needs this ~5-line shim
// (documented verbatim in attachclient/session.go). The returned
// agent.InteractiveSubscription already satisfies attachclient.Subscription
// structurally, so no per-call wrapping is required.
type sessAdapter struct{ agent.InteractiveSession }

func (a sessAdapter) Subscribe(from attachwire.HostSeq) (attachclient.Subscription, error) {
	return a.InteractiveSession.Subscribe(from)
}

// WriteAttributedInput forwards to the embedded session's own
// WriteAttributedInput when its concrete type implements the OPTIONAL
// systemAttributedWriter capability (attachclient/session.go) — e.g.
// *ptyhost.Session, which uses it for last-hop pacing/paste-guard on
// SYSTEM-attributed input (ptyhost/systeminput.go). This method is what lets
// attachclient's writeStampedInput reach that capability THROUGH sessAdapter:
// embedding the agent.InteractiveSession INTERFACE only promotes methods that
// interface declares, never the dynamic underlying type's full method set, so
// without this explicit forwarder the assertion in writeStampedInput would
// always miss even when the real session underneath supports it.
//
// A session that does not implement it falls back to plain WriteInput,
// exactly attachclient's own fallback — this adds no new requirement on any
// agent.InteractiveSession implementation.
func (a sessAdapter) WriteAttributedInput(userID, p []byte) (int, error) {
	if aw, ok := a.InteractiveSession.(interface {
		WriteAttributedInput(userID, p []byte) (int, error)
	}); ok {
		return aw.WriteAttributedInput(userID, p)
	}
	return a.InteractiveSession.WriteInput(p)
}

// SupportsContinuation forwards the optional capability through the interface
// adapter, without advertising support from an older interactive session.
func (a sessAdapter) SupportsContinuation() bool {
	source, ok := a.InteractiveSession.(attachclient.ContinuationSource)
	return ok && source.SupportsContinuation()
}

// InspectContinuation preserves request cancellation across the optional source.
func (a sessAdapter) InspectContinuation(ctx context.Context, selected string) (attachwire.ContinuationCheckpoint, error) {
	source, ok := a.InteractiveSession.(attachclient.ContinuationSource)
	if !ok || !source.SupportsContinuation() {
		return attachwire.ContinuationCheckpoint{}, fmt.Errorf("interactive session has no complete continuation support")
	}
	return source.InspectContinuation(ctx, selected)
}

// dispatchInteractive drives a mode:"interactive" session: it attaches the
// spawned PTY surface's live byte stream OUTBOUND to the relay and
// supervises the session until the child exits, ctx cancel / wall-clock
// cap, or operator stop. It is the loop.go-side sibling of dispatchInterview
// and is called after the shared spawn / heartbeat (with the sessionClass
// stamp) / activity setup; it returns the terminal Result directly. The
// headless steering / backstop / post-session tail is SKIPPED — an
// interactive session produces no PR and drives no issue-tracker state
// transition (its lifecycle belongs to the human at the terminal).
//
// Budget: interactive sessions honor a WALL-CLOCK cap only. Human think-time
// between keystrokes must NEVER be read as an idle stall — that is the whole
// point of the sessionClass reaper exemption — so the interview loop's
// idle-grace timer is deliberately NOT reused. The wall bound rides on
// InterviewBudget.MaxWallClockSeconds (the same "time-bound, no token /
// sub-agent caps" budget shape); zero/absent means no runner-side wall cap
// (the enclosing ctx, which already carries Options.MaxSessionDuration,
// remains the backstop).
//
// injectCh is the runtime-inject rail (the same channel the interview loop
// parks on). An interactive session CONSUMES it — the defect this closes is
// that it used to receive payloads it never read, report them accepted, and
// ack them. Passing nil is valid and simply disables the rail (a nil channel
// never becomes ready).
//
// noticeDelivery is the selected harness's DECLARED notice-delivery mechanism
// (agent.HarnessCaps.NoticeDelivery), read from the live manifest — never
// inferred from the harness's name. It decides both WHETHER a payload may be
// delivered and BY WHICH SHAPE:
//
//   - agent.NoticeDeliveryPTYNotice writes into this PTY, because only there is
//     the terminal the agent's actual input surface.
//   - agent.NoticeDeliveryHook is collected from the harness's own channel
//     (agent.NoticeChannel on the handle) and never touches the terminal.
//   - everything else is refused, reported to the producer, and left for a
//     channel that can carry it.
//
// See interactive_inject.go's noticeChannelDrivenByRunner / noticeChannelIsPull.
func (r *Runner) dispatchInteractive(
	ctx context.Context,
	handle agent.Handle,
	worktreePath string,
	qw QueuedWork,
	res *Result,
	sink activitySink,
	pulser interactivePulser,
	injectCh <-chan heartbeat.InjectPayload,
	noticeDelivery agent.NoticeDelivery,
	// initialPromptLimit overrides the conservative PTY-seed ceiling for
	// harnesses whose seed rides a spawned argv element. runLoop passes the
	// resolved harness's own manifest-derived ceiling
	// (interactiveInitialPromptLimitForProvider); direct callers that pass
	// nothing keep the conservative bound.
	initialPromptLimit ...int,
) (*Result, error) {
	if sink == nil {
		sink = noopSink{}
	}

	// End-of-session cast cleanup (best-effort): once this dispatch returns —
	// success, failure, ownership loss, or ctx-cancel; every return path in
	// this function — remove the on-disk asciinema-v2 cast unless the LOCAL
	// operator asked to keep it (QueuedWork.RetainRecording, wired only from
	// the standalone `donmai agent run --keep-recording` flag; this is never a
	// platform decision — see QueuedWork.RecordingEnabled for that one). A
	// platform-dispatched session gets this cleanup regardless of how
	// RecordingEnabled resolved: when recording was allowed, the cast existed
	// sanitized for the live/local session and is removed here so raw
	// artifacts never accumulate on worker hosts (the platform's relay-side
	// recording is the retained, retention-managed artifact); when recording
	// was disabled, termCastPath never had a file to begin with and os.Remove
	// is a harmless no-op. Registered as the FIRST defer so it runs LAST —
	// after every other teardown below — once the session Result is final.
	if !qw.RetainRecording {
		defer func() {
			castPath := termCastPath(worktreePath)
			if err := os.Remove(castPath); err != nil && !os.IsNotExist(err) {
				r.logger.Warn("[interactive] failed to remove session cast",
					"sessionId", qw.SessionID, "path", castPath, "err", err)
			}
		}()
	}

	limit := maxInitialPromptBytes
	if len(initialPromptLimit) > 0 && initialPromptLimit[0] > 0 {
		limit = initialPromptLimit[0]
	}
	if promptBytes := len(qw.InitialPrompt); qw.isInteractive() && promptBytes > limit {
		err := fmt.Errorf(
			"interactive initial prompt is %d UTF-8 bytes; limit is %d bytes",
			promptBytes,
			limit,
		)
		res.Status = "failed"
		res.FailureMode = FailureInteractiveInput
		res.Error = err.Error()
		// The PTY never went live, but the terminal step must still advance
		// past "spawning" so the local dashboard does not render the
		// fallback for a session that already failed. Best-effort, like
		// every other state write; the Result already carries the status.
		r.markInteractiveStep(worktreePath, qw.SessionID, "stopped")
		r.postInteractiveActivity(context.Background(), worktreePath, sink, "interactive-session-ended",
			"interactive session ended: "+res.Error)
		return res, err
	}

	// The spawned handle MUST expose a live PTY surface. A harness without
	// PTY transport ignores Spec.Interactive and returns an ordinary handle;
	// classify that as a config/capability failure (route to a PTY-capable
	// harness), NOT a crash.
	capable, ok := handle.(agent.InteractiveCapable)
	var isess agent.InteractiveSession
	if ok {
		isess = capable.InteractiveSession()
	}
	if isess == nil {
		res.Status = "failed"
		res.FailureMode = FailureInteractiveUnsupported
		res.Error = fmt.Sprintf(
			"interactive mode: provider %q spawned a non-interactive handle — harness does not declare PTY transport, so Spec.Interactive was ignored (no live PTY surface to attach)",
			res.ProviderName,
		)
		r.logger.Error("[interactive] handle is not InteractiveCapable",
			"sessionId", qw.SessionID, "provider", res.ProviderName)
		r.markInteractiveStep(worktreePath, qw.SessionID, "stopped")
		r.postInteractiveActivity(context.Background(), worktreePath, sink, "interactive-session-ended",
			"interactive session ended: "+res.Error)
		return res, errors.New(res.Error)
	}

	// Wall-clock cap (idle-grace deliberately absent — see the doc comment).
	interactiveCtx := ctx
	if wall := wallCapSeconds(qw); wall > 0 {
		var cancel context.CancelFunc
		interactiveCtx, cancel = context.WithTimeout(ctx, time.Duration(wall)*time.Second)
		defer cancel()
	}

	// Env attach contract: both → relay attach; neither → local-only; exactly
	// one → fail loud (a half-configured attach is a misconfiguration).
	attachURL := strings.TrimSpace(os.Getenv(envAttachURL))
	attachToken := strings.TrimSpace(os.Getenv(envAttachToken))
	switch {
	case attachURL != "" && attachToken != "":
		// Relay attach — wired below.
	case attachURL == "" && attachToken == "":
		// Valid OSS-standalone local-only session: no outbound attach. The
		// PTY still runs (a local dashboard could attach via ptyhost's own
		// local API); the runner just supervises the lifecycle.
		r.logger.Info("[interactive] no ATTACH_URL/ATTACH_TOKEN — running local-only interactive session",
			"sessionId", qw.SessionID)
	default:
		res.Status = "failed"
		res.FailureMode = FailureInteractiveConfig
		res.Error = fmt.Sprintf(
			"interactive mode: half-configured relay attach — exactly one of %s/%s is set (both or neither required)",
			envAttachURL, envAttachToken,
		)
		r.logger.Error("[interactive] half-configured attach env",
			"sessionId", qw.SessionID, "hasURL", attachURL != "", "hasToken", attachToken != "")
		r.markInteractiveStep(worktreePath, qw.SessionID, "stopped")
		r.postInteractiveActivity(context.Background(), worktreePath, sink, "interactive-session-ended",
			"interactive session ended: "+res.Error)
		return res, errors.New(res.Error)
	}

	r.logger.Info("[interactive] session start",
		"sessionId", qw.SessionID, "attach", attachURL != "", "wallCapSec", wallCapSeconds(qw))
	// The PTY surface is live at this point: the runner wrote "spawning"
	// at state init and the headless lane advances CurrentStep to
	// "streaming" on its first provider event, but the interactive lane
	// consumes no provider event stream — so without this transition the
	// local dashboard keeps rendering the "spawning" fallback for the
	// whole session. Best-effort: a session whose state cannot be read
	// still runs; the card just keeps its previous step.
	r.markInteractiveStep(worktreePath, qw.SessionID, "running")
	r.postInteractiveActivity(interactiveCtx, worktreePath, sink, "interactive-session-started",
		"interactive PTY session started")

	// Operator-stop signal. Because this session's heartbeat carries
	// sessionClass=interactive, the pulser NEVER closes LostOwnership on
	// heartbeat loss or a refused refresh — it degrades and keeps beating
	// (see heartbeat.SessionClassInteractive). In practice this channel
	// therefore fires only for the platform's explicit deterministic cancel
	// ({"stop": true}); the FailureLostOwnership classification below is
	// retained as defense in depth. Prompt delivery already completed inside
	// Provider.Spawn, so this channel governs only the live attached session.
	var lost <-chan struct{}
	if pulser != nil {
		lost = pulser.LostOwnership()
	}

	// Provider.Spawn has already compiled and delivered any InitialPrompt from
	// the typed prompt plan onto the profile's native first-turn surface. This
	// branch records that successful precondition but intentionally writes no
	// bytes: replaying QueuedWork.InitialPrompt here would bypass the receipt
	// and duplicate Claude/Codex positional seeds and shell's PTY seed.
	if qw.isInteractive() && qw.InitialPrompt != "" {
		r.postInteractiveActivity(interactiveCtx, worktreePath, sink, "interactive-initial-prompt-delivered",
			"interactive initial prompt delivered by native harness surface")
	}

	// Start the outbound relay attach when configured. RunHost dials OUT only
	// (no inbound listener) and blocks until the session ends or a terminal
	// relay condition; run it in a goroutine and treat any terminal return as
	// attach-LOSS, never as session death — the PTY is the product, so attach
	// loss degrades observation but the local session keeps running (unless
	// the relay killed us via the Kill hook, which arrives as Done anyway).
	var attachDone chan error
	if attachURL != "" {
		attachCtx, attachCancel := context.WithCancel(interactiveCtx)
		defer attachCancel()
		attachDone = make(chan error, 1)
		hostCfg := attachclient.HostConfig{
			AttachURL:             attachURL,
			InitialAuthorityToken: attachToken,
			// The dispatch trace context rides the attach handshake as
			// correlation-only headers (WSS upgrade + degraded lane).
			// qw carries the consumer-sanitized values, so the relay
			// sees the same context as every poster; an older relay
			// ignores the unknown headers. Reconnect re-dials the same
			// configured transport, so the context survives re-attach.
			// Trace fields never authorize a tenant/session transition.
			Traceparent: qw.Traceparent,
			Tracestate:  qw.Tracestate,
			// Token re-mint rail: the provisioner may maintain a fresh
			// short-exp token at ATTACH_TOKEN_FILE (atomically rewritten
			// before each expiry); the source re-reads it before carrier
			// attempts and degraded-lane refreshes so a reconnect after the
			// initial token's exp presents a live token.
			// The static ATTACH_TOKEN is the initial value and the fallback —
			// without the file (or on any file failure) its exp bounds
			// reconnectability exactly as before.
			TokenSource: attachTokenSource(attachToken,
				strings.TrimSpace(os.Getenv(envAttachTokenFile)), r.logger),
			Session: sessAdapter{isess},
			// Kill hook = handle.Stop so a relay kill drives the normal
			// drain→Exit flow (SIGTERM→grace→SIGKILL). Idempotent.
			Kill: func(kctx context.Context, _, _ string) error {
				return handle.Stop(kctx)
			},
			Logger: r.logger,
		}
		go func() { attachDone <- attachclient.RunHost(attachCtx, hostCfg) }()
	}

	// Runtime-inject consumer. One held notice at a time (see
	// interactiveNoticeQueue): while a notice is pending the supervisor stops
	// reading injectCh, which preserves order and pushes back on the producer
	// instead of accepting messages it cannot deliver.
	//
	// The retry timer is created armed (the clock contract has no "disabled"
	// constructor that can later be re-armed) and immediately stopped; it is
	// reset only while a notice is held, so an idle session never wakes up.
	//
	// The PULL channel, when the harness exposes one, comes off the HANDLE and
	// not off the PTY surface: a channel like Claude Code's Stop hook belongs
	// to the spawned session as a whole (its drop, its hook script, its
	// transcript), and delivery over it never touches the terminal. A harness
	// that declares a pull mechanism but exposes no channel yields nil here,
	// which the queue reports per message instead of silently downgrading.
	var noticeChannel agent.NoticeChannel
	if nc, ok := handle.(agent.NoticeChannelCapable); ok {
		noticeChannel = nc.NoticeChannel()
	}
	var acpNotifier agent.InteractiveACPNotifier
	if an, ok := handle.(agent.InteractiveACPNotifier); ok {
		acpNotifier = an
	}
	notices := &interactiveNoticeQueue{
		channel:    noticeDelivery,
		sink:       pulser,
		acpExposed: acpNotifier != nil,
	}
	acpDoneCh := make(chan error, 1)
	acpCtx, acpCancel := context.WithCancel(interactiveCtx)
	defer acpCancel()
	startACPNotice := func(text string) {
		go func() {
			acpDoneCh <- acpNotifier.DeliverACPNotice(acpCtx, text)
		}()
	}
	retry := r.noticeRetryClock().NewTimer(interactiveNoticeRetry)
	retry.Stop()
	defer retry.Stop()

	// Running chat-readiness reporter: posts status=running with
	// chatReadiness on change and at least every 60s while live. Never
	// on terminal posts; every failure is swallowed. Nil poster drops.
	chatNow := r.now
	if chatNow == nil {
		chatNow = time.Now
	}

	// Per-session capture-health and input-state tracker: fed by harness
	// observations (relay lifecycle moments, rollout/transcript events, PTY
	// output), harness capture-health events, and poster delivery outcomes.
	// Published on interactive lock-refresh heartbeats independently of the
	// activity poster so delivery outages remain visible.
	deliveryObs := unwrapDeliveryObservable(sink)
	captureTracker := activity.NewCaptureTracker(activity.CaptureTrackerConfig{
		Now:             chatNow,
		RequireDelivery: deliveryObs != nil,
	})
	staleMarkerCh := make(chan string, 4)
	if deliveryObs != nil {
		deliveryObs.SetOnDelivery(func(ev activity.DeliveryEvent) {
			if tr := captureTracker.ObserveDelivery(ev); tr.EnteredStale {
				select {
				case staleMarkerCh <- tr.Reason:
				default:
				}
			}
		})
		defer deliveryObs.SetOnDelivery(nil)
	}
	if lp, ok := pulser.(interactiveLivenessPulser); ok && lp != nil {
		lp.SetLivenessProvider(func() heartbeat.LivenessSnapshot {
			return toHeartbeatLiveness(captureTracker.Snapshot())
		})
		defer lp.SetLivenessProvider(nil)
	}
	ptyOutputSeq, _ := isess.(ptyOutputSeqSource)
	var lastPTYSeq attachwire.HostSeq
	if ptyOutputSeq != nil {
		lastPTYSeq = ptyOutputSeq.LastOutputSeq()
	}
	chatReporter := newChatReadinessReporter(func(ctx context.Context, wire *afclient.SessionChatReadiness) error {
		if r.poster == nil {
			return nil
		}
		postCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return r.poster.PostRunningChatReadiness(postCtx, qw.SessionID, wire)
	}, chatNow, chatReadinessRefreshInterval)
	// chatCtx bounds the background readiness POSTs to the session: the
	// supervisor never waits for them (see the reporter), and the deferred
	// cancel aborts an in-flight POST on return instead of posting running
	// status past the terminal report.
	chatCtx, chatCancel := context.WithCancel(interactiveCtx)
	defer chatCancel()
	chatReporter.maybeReport(chatCtx, notices.readiness(isess, noticeChannel))
	// Sample the observable readiness every second: hook consumption and the
	// alternate-screen modal flip between 60s ticks, and a change-driven post
	// desynchronizes a 60s-grid ticker (the next tick lands <60s after the
	// change and is skipped, stalling the receiver for ~2x the interval).
	// The reporter still gates the wire to change-or-60s, so the fast poll is
	// a cheap local read that only posts on news.
	chatSampleTicker := time.NewTicker(chatReadinessSampleInterval)
	defer chatSampleTicker.Stop()
	defer func() {
		// Held/buffered at session end is NOT dead-lettered: the payload is
		// still unacked, so the producer re-offers it to a session that can
		// take it. Only a shortfall is reported, never a loss.
		if held := notices.undelivered(len(injectCh)); held > 0 {
			r.logger.Warn("[interactive] session ended with buffered notices undelivered — left unacked for requeue",
				"sessionId", qw.SessionID, "count", held)
		}
	}()

	// Interactive byte delivery is the product, but provider-owned system
	// conditions can still be meaningful (for example pi detecting that its
	// own session JSONL vanished), and some harnesses surface their own
	// transcript activity there (forwardInteractiveHandleEvent). Normal
	// Init/Result events remain governed by the PTY session lifecycle below.
	//
	// usage accumulates the session's running token + cost totals from the
	// transcript tail's per-turn usage events. It rides finishInteractive onto
	// the terminal report (so the existing cost-event writer records it) and
	// is visible to the step-heartbeat emitter wired below through
	// usageSnapshot.
	usage := &interactiveUsageTotals{collectIDs: qw.ResolvedProfile.Endpoint != nil}
	r.registerInteractiveUsage(qw.SessionID, usage)
	defer r.releaseInteractiveUsage(qw.SessionID)

	// Harness context/compaction notices: the interactive lane's equivalent
	// of the headless lane's UsageEvent quota hook above. The watcher polls
	// each harness's native context signal (statusline sidecar, rollout
	// token_count) and delivers crossings as typed ContextUsageEvents on
	// the same sink + JSONL legs as every other interactive event. It is
	// best-effort and never blocks the PTY: drops on a slow consumer,
	// silence when the harness reports no signal. The pi leg reports
	// compaction markers through its RPC stream instead of a file poll.
	// The launch context file lands beside the sidecar first, so a later
	// compaction can re-inject it — best-effort like the watcher itself.
	writeLaunchContextFileFor(interactiveCtx, qw, handle, r.logger)
	stopContextWatch := r.startContextUsageWatch(interactiveCtx, worktreePath, handle, sink)
	defer stopContextWatch()
	handleEvents := handle.Events()
	for {
		// A nil source parks the inject case while a notice is held.
		var noticeSrc <-chan heartbeat.InjectPayload
		if notices.idle() {
			noticeSrc = injectCh
		}

		select {
		case p, ok := <-noticeSrc:
			if !ok {
				// The heartbeat tore the channel down — stop listening, keep
				// supervising the PTY (the human owns this session's life).
				injectCh = nil
				continue
			}
			// Blank payloads are dropped BEFORE the slot is taken, and the
			// emptiness test is on the producer's raw text rather than on any
			// one transport's rendering: what is worth delivering cannot
			// depend on which harness happens to be running.
			if strings.TrimSpace(p.Text) == "" {
				r.logger.Debug("[interactive] dropping empty inject payload",
					"sessionId", qw.SessionID, "deliveryId", p.DeliveryID)
				continue
			}
			notices.hold(p.Text, p.DeliveryID)
			if notices.attemptWithACP(r, qw, res, isess, noticeChannel, acpNotifier, startACPNotice) == noticeHeld && !notices.acpInFlight {
				retry.Reset(interactiveNoticeRetry)
			}
			chatReporter.maybeReport(chatCtx, notices.readiness(isess, noticeChannel))
			continue

		case err := <-acpDoneCh:
			if notices.settleACP(r, qw, res, err) == noticeHeld {
				retry.Reset(interactiveNoticeRetry)
			}
			chatReporter.maybeReport(chatCtx, notices.readiness(isess, noticeChannel))
			continue

		case <-retry.Chan():
			if notices.idle() || notices.acpInFlight {
				continue
			}
			if notices.attemptWithACP(r, qw, res, isess, noticeChannel, acpNotifier, startACPNotice) == noticeHeld && !notices.acpInFlight {
				retry.Reset(interactiveNoticeRetry)
			}
			chatReporter.maybeReport(chatCtx, notices.readiness(isess, noticeChannel))
			continue

		case <-chatSampleTicker.C:
			if ptyOutputSeq != nil {
				if seq := ptyOutputSeq.LastOutputSeq(); seq > lastPTYSeq {
					lastPTYSeq = seq
					captureTracker.ObservePTYOutput(chatNow())
				}
			}
			chatReporter.maybeReport(chatCtx, notices.readiness(isess, noticeChannel))
			continue

		case staleReason := <-staleMarkerCh:
			r.postInteractiveEvent(interactiveCtx, worktreePath, sink, activity.CaptureStaleEvent(staleReason))
			continue

		case <-isess.Done():
			// Child exited and the PTY drained to EOF (Exit emitted). Deliver
			// the handle's trailing activity before the session-ended marker.
			// The drain carries a harness-accounted terminal cost onto the
			// result when it sees one; only when the terminal has not
			// arrived yet — and the channel is still open, so it still can
			// — is the bounded wait below needed. The transcript-tail
			// totals fill res.Cost in finishInteractive only when no
			// harness-accounted cost landed (applyTo never overwrites).
			if sawTerminal, alive := r.drainInteractiveActivity(interactiveCtx, handle, handleEvents, worktreePath, qw, sink, res, usage); !sawTerminal && alive {
				r.applyInteractiveTerminalCost(handleEvents, res, interactiveTerminalCostWait(handle))
			}
			return r.finishInteractive(worktreePath, qw, res, sink, isess, usage), nil

		case <-interactiveCtx.Done():
			// Runner stop / cancel / wall-clock cap. The deferred handle.Stop
			// in runLoop tears down the PTY; a cancelled interactive session
			// is "stopped", not a failure (mirrors the interview ctx-cancel
			// exit). Terminal activity posts on a background ctx so a
			// cancelled interactiveCtx does not drop the session-ended signal.
			res.Status = "stopped"
			if res.Error == "" {
				res.Error = interactiveStopReason(interactiveCtx, ctx)
			}
			r.postInteractiveActivity(context.Background(), worktreePath, sink, "interactive-session-ended",
				"interactive session stopped: "+res.Error)
			r.logger.Info("[interactive] ctx done — stopping session",
				"sessionId", qw.SessionID, "reason", res.Error)
			// The turns metered before the stop still spent tokens; the
			// stopped report carries them exactly as the headless lane's
			// stop paths carry the budget meter's total.
			r.markInteractiveStep(worktreePath, qw.SessionID, "stopped")
			usage.applyTo(res)
			return res, interactiveCtx.Err()

		case <-lost:
			return r.finishInteractiveOwnershipLoss(worktreePath, qw, res, sink, pulser, usage)

		case event, ok := <-handleEvents:
			if !ok {
				handleEvents = nil
				continue
			}
			// Any handle event is a sign of session life (a turn ending,
			// transcript tail activity, a tool start/result, a quota update):
			// while a notice sits on the pull channel it resets the queue's
			// idle clock, so a working session never trips the needs-operator
			// bound no matter how long its turn runs. Tool starts arm the
			// outstanding-tool hold so a quiet build keeps the clock at zero
			// past its start event. An idle session emits nothing, and the
			// clock trips instead of holding the slot to the long cap.
			notices.noteActivity(event)
			// Sparse quota updates merge onto the daemon's probe
			// snapshot like the headless lane's; they carry no
			// transcript content, so only the quota hook observes
			// them here.
			r.reportQuotaEvent(interactiveCtx, qw.SessionID, event)
			// A harness-accounted terminal cost lands on the session
			// result wherever the terminal is observed — the supervisor
			// may consume it before the exit drain runs.
			if result, terminal := event.(agent.ResultEvent); terminal && result.Cost != nil {
				res.Cost = result.Cost
			}
			if sys, isSys := event.(agent.SystemEvent); isSys && sys.Subtype == agent.SystemSubtypeCaptureHealth {
				if tr := captureTracker.ObserveCaptureHealth(sys.Message, chatNow()); tr.EnteredStale {
					r.postInteractiveEvent(interactiveCtx, worktreePath, sink, activity.CaptureStaleEvent(tr.Reason))
				}
				continue
			}
			if activity.IsCaptureObservation(event) {
				captureTracker.ObserveEvent(event, chatNow())
			}
			r.forwardInteractiveHandleEvent(interactiveCtx, worktreePath, sink, event, usage)

		case err := <-attachDone:
			// The attach leg terminated (epoch-stale, a non-retryable relay
			// stop, or a clean end). This must NOT kill the local session —
			// the PTY is the product. Record a session-level warning and
			// CONTINUE supervising; nil the channel so we don't spin on it.
			attachDone = nil
			r.recordAttachLoss(qw, res, err)
		}
	}
}

// finishInteractiveOwnershipLoss classifies both ownership-loss observation
// points: the steady-state supervisor and a blocked initial-prompt write.
// The running usage total rides the terminal report, exactly as on the
// clean-exit path — the turns that ran still spent tokens.
func (r *Runner) finishInteractiveOwnershipLoss(
	worktreePath string,
	qw QueuedWork,
	res *Result,
	sink activitySink,
	pulser interactivePulser,
	usage *interactiveUsageTotals,
) (*Result, error) {
	// Operator cancel ({"stop":true}) is terminal and non-retryable; a
	// heartbeat fuse or hand-off retains the generic lost-ownership mode.
	res.Status = "failed"
	if pulser != nil && pulser.StopRequested() {
		res.FailureMode = FailureOperatorCancelled
		res.Error = "operator cancelled interactive session (lock-refresh stop=true)"
	} else {
		res.FailureMode = FailureLostOwnership
		res.Error = heartbeat.LostOwnershipError(pulser)
	}
	r.postInteractiveActivity(context.Background(), worktreePath, sink, "interactive-session-ended",
		"interactive session ownership lost: "+res.FailureMode)
	r.logger.Info("[interactive] ownership lost — stopping session",
		"sessionId", qw.SessionID, "failureMode", res.FailureMode)
	r.markInteractiveStep(worktreePath, qw.SessionID, "stopped")
	usage.applyTo(res)
	return res, heartbeat.ErrLostOwnership
}

// markInteractiveStep advances the session's on-disk CurrentStep on the
// interactive lane, mirroring the headless lane's spawning → streaming →
// completed transitions. The interactive lane consumes no provider event
// stream (observeEvent never runs), so without explicit transitions the
// local dashboard's step fallback stays "spawning" for the whole session.
// The terminal step is deliberately "stopped" rather than "completed":
// a completed interactive session's workarea is retained for inspection,
// and "stopped" reads as the lifecycle end of a human-driven session
// rather than delivered batch work. Best-effort like every other state
// write: failures are logged and the session continues.
func (r *Runner) markInteractiveStep(worktreePath, sessionID, step string) {
	if r == nil || worktreePath == "" {
		return
	}
	if _, err := r.store.Update(worktreePath, func(s *state.State) error {
		s.CurrentStep = step
		return nil
	}); err != nil {
		r.logger.Debug("[interactive] step update failed", "sessionId", sessionID, "step", step, "err", err)
	}
}

// finishInteractive builds the terminal Result from the PTY child's Exit
// payload (spec § 12.2): a clean exit 0 → completed; a nonzero exit or
// signal death → failed, carrying the exit detail. Follows the interview
// loop's finish convention (status + a short structured reason). The
// session's running usage total rides res.Cost, so the terminal status
// report (and the cost-event writer downstream of it) records the real
// tokens the transcript tail observed instead of a zero-token cost event.
func (r *Runner) finishInteractive(
	worktreePath string,
	qw QueuedWork,
	res *Result,
	sink activitySink,
	isess agent.InteractiveSession,
	usage *interactiveUsageTotals,
) *Result {
	exit, ok := isess.Exit()
	var detail string
	switch {
	case !ok:
		// Done closed but Exit not reported — should not happen (ptyhost
		// closes Done strictly after Exit is set). Treat defensively.
		detail = "no exit payload"
	case exit.BySignal():
		detail = fmt.Sprintf("signal %s (exit %d)", exit.Signal, exit.ExitCode)
	default:
		detail = fmt.Sprintf("exit %d", exit.ExitCode)
	}

	if ok && !exit.BySignal() && exit.ExitCode == 0 {
		res.Status = "completed"
	} else {
		res.Status = "failed"
		if res.Error == "" {
			res.Error = "interactive session ended: " + detail
		}
	}
	// The PTY child has exited: advance the on-disk step past "running"
	// so the local dashboard reflects the terminal state. Best-effort;
	// the Result already carries the status.
	r.markInteractiveStep(worktreePath, qw.SessionID, "stopped")
	// Summary is deliberately NOT synthesized here. It carries the AGENT's
	// account of the work done, and consumers treat it as such — a synthesized
	// "the process exited" line is a lifecycle fact masquerading as content,
	// which downstream readers then have to recognise and filter out. The exit
	// detail already travels on the channels built for it: res.Error on the
	// failure path, the session-ended activity event below, and the log line.
	// An interactive session with nothing substantive to say leaves Summary
	// empty rather than filling it with noise.
	r.postInteractiveActivity(context.Background(), worktreePath, sink, "interactive-session-ended",
		"interactive session ended: "+detail)
	r.logger.Info("[interactive] session end",
		"sessionId", qw.SessionID, "status", res.Status, "exit", detail)
	usage.applyTo(res)
	return res
}

// recordAttachLoss surfaces a terminal attach-leg return as a session-level
// warning WITHOUT terminating the local session (attach loss must not kill
// the work). A clean end or our own ctx teardown is not a loss.
func (r *Runner) recordAttachLoss(qw QueuedWork, res *Result, err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		r.logger.Debug("[interactive] attach leg ended cleanly", "sessionId", qw.SessionID)
		return
	}
	var warn string
	switch {
	case errors.Is(err, attachclient.ErrEpochStale):
		warn = "interactive attach: epoch-stale — a newer host process owns the room; local session continues"
	default:
		// Includes *attachclient.RelayStopError and any other terminal cause.
		warn = fmt.Sprintf("interactive attach lost (local session continues): %v", err)
	}
	res.PostSessionWarnings = append(res.PostSessionWarnings, warn)
	r.logger.Warn("[interactive] attach lost", "sessionId", qw.SessionID, "err", err)
}

// interactiveActivityFlushGrace bounds how long a session whose child has
// already exited waits for its handle's trailing activity. The flush is a
// bounded local file read, so the grace only matters when a handle never
// signals; the session still finishes, just without that activity.
const interactiveActivityFlushGrace = 5 * time.Second

// forwardInteractiveHandleEvent posts the handle events an interactive session
// surfaces as activity: the typed harness-state-loss condition and, for
// harnesses that tail their own transcript (interactive pi), assistant turns,
// tool calls, tool results, and per-turn usage, which flow through the same
// activity sink as the headless lane's events. Coarse Init/Result events are
// governed by the PTY lifecycle instead and are ignored here. Per-turn usage
// (a non-aggregate LlmCallEvent) is also metered into usage, the session's
// running usage total — the interactive lane's equivalent of the headless
// lane's BudgetEnforcer — so the terminal report and the step heartbeat can
// carry it. A nil usage leaves the total untouched, so callers that only
// forward (and never report) may pass nil.
func (r *Runner) forwardInteractiveHandleEvent(ctx context.Context, worktreePath string, sink activitySink, event agent.Event, usage *interactiveUsageTotals) {
	if usage != nil && usage.collectIDs {
		usage.mu.Lock()
		usage.generationIDs = collectGenerationID(usage.generationIDs, event)
		usage.mu.Unlock()
	}
	if system, ok := event.(agent.SystemEvent); ok {
		switch system.Subtype {
		case "harness_state_lost", agent.SystemSubtypeHarnessLifecycle:
			r.postInteractiveActivity(ctx, worktreePath, sink, system.Subtype, system.Message)
			return
		case "user_message", "turn_completed":
			// Live conversation markers the harness tails from its own
			// transcript: provider user turns (attribution-preserving —
			// never the viewer's own input) and turn completion.
			// They flow through the same activity sink as the headless
			// lane's events.
			r.postInteractiveEvent(ctx, worktreePath, sink, event)
			return
		}
		return
	}
	switch e := event.(type) {
	case agent.AssistantTextEvent, agent.ToolUseEvent, agent.ToolResultEvent:
		r.postInteractiveEvent(ctx, worktreePath, sink, event)
	case agent.LlmCallEvent:
		r.postInteractiveEvent(ctx, worktreePath, sink, event)
		if usage != nil {
			usage.add(e)
		}
	}
}

// startContextUsageWatch starts the harness context/compaction watcher
// for one interactive session. It resolves the harness-native signal paths
// from the provider identity and the session environment, starts the
// watcher goroutine, and returns the stop func the caller defers. A harness
// with no pollable signal (or unresolvable paths) gets a no-op stop — the
// session runs without context notices, exactly as a headless session
// without a quota harness runs without quota reports. Emission rides
// postInteractiveEvent so notices reach both the activity sink and the
// events.jsonl audit leg.
func (r *Runner) startContextUsageWatch(ctx context.Context, worktreePath string, handle agent.Handle, sink activitySink) func() {
	source := resolveContextUsageSource(handle)
	if source.harness == "" {
		return func() {}
	}
	return r.runContextUsageWatch(ctx, newContextUsageWatcher(source), worktreePath, sink)
}

// runContextUsageWatch runs w on its own goroutine and returns a stop func
// that cancels the watcher AND waits for the goroutine to exit. The join is
// load-bearing: the dispatch's caller stops the activity poster and closes
// the execution-event journal right after the dispatch returns, so a notice
// still in flight would race the poster's queue close (a send on a closed
// channel panics the process) or append after the terminal journal record.
// Waiting is bounded because every sink leg is non-blocking or local.
func (r *Runner) runContextUsageWatch(ctx context.Context, w *contextUsageWatcher, worktreePath string, sink activitySink) func() {
	watchCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.run(watchCtx, func(ev agent.Event) {
			if watchCtx.Err() != nil {
				return
			}
			r.postInteractiveEvent(watchCtx, worktreePath, sink, ev)
		})
	}()
	return func() {
		cancel()
		<-done
	}
}

// resolveContextUsageSource maps the spawned handle onto the
// harness-native context signal the watcher polls. Paths come from the
// handle's own session-scoped seam (agent.ContextUsageSourcer): the
// statusline sidecar the claude session's own statusLine command
// maintains, or the session-state subtree of the codex session's own
// home. An empty harness means no pollable signal — pi reports through
// its RPC stream (see the pi handle's compaction mapping), and every
// other harness reports none. There is deliberately no environment
// fallback: a process-wide variable fans one session's readings out to
// every session sharing the process.
func resolveContextUsageSource(handle agent.Handle) contextUsageSource {
	sourcer, ok := handle.(agent.ContextUsageSourcer)
	if !ok || sourcer == nil {
		return contextUsageSource{}
	}
	if path := strings.TrimSpace(sourcer.ContextUsageSidecarPath()); path != "" {
		return contextUsageSource{harness: string(agent.HarnessClaudeCode), sidecarPath: path}
	}
	if home, thread := sourcer.ContextUsageRollout(); strings.TrimSpace(home) != "" {
		return contextUsageSource{
			harness:       string(agent.HarnessCodex),
			rolloutHome:   strings.TrimSpace(home),
			rolloutThread: strings.TrimSpace(thread),
		}
	}
	return contextUsageSource{}
}

// writeLaunchContextFileFor is the one place the runner stages launch context
// for the compact hook. The context is hook context, so hook_context gates
// it; when it is off nothing is staged and a file left by an earlier launch of
// the session is removed, which leaves the compact hook with nothing to read.
func writeLaunchContextFileFor(ctx context.Context, qw QueuedWork, handle agent.Handle, logger *slog.Logger) {
	if qw.allow(ctx, agent.SwitchHookContext) {
		writeLaunchContextFile(handle, qw.MemoryBlock, qw.InitialPrompt, logger)
		return
	}
	if sourcer, ok := handle.(agent.ContextUsageSourcer); ok && sourcer != nil {
		if sidecar := strings.TrimSpace(sourcer.ContextUsageSidecarPath()); sidecar != "" {
			_ = os.Remove(filepath.Join(filepath.Dir(sidecar), agent.ClaudeLaunchContextFileName))
		}
	}
}

// writeLaunchContextFile stages the runner's launch context beside the
// session's statusline sidecar for the compact hook: the dispatch-time
// memory block plus the launch seed, each under its own heading. Only the
// claude leg carries a sidecar; any other handle, or an empty context, is
// a silent no-op. Best-effort: never a failed session.
func writeLaunchContextFile(handle agent.Handle, memoryBlock, initialPrompt string, logger *slog.Logger) {
	memory, prompt := strings.TrimSpace(memoryBlock), strings.TrimSpace(initialPrompt)
	if memory == "" && prompt == "" {
		return
	}
	sourcer, ok := handle.(agent.ContextUsageSourcer)
	if !ok || sourcer == nil {
		return
	}
	sidecar := strings.TrimSpace(sourcer.ContextUsageSidecarPath())
	if sidecar == "" {
		return
	}
	var text strings.Builder
	text.WriteString("# Launch context\n\n")
	if memory != "" {
		text.WriteString("## Agent memory\n\n" + memory + "\n\n")
	}
	if prompt != "" {
		text.WriteString("## Initial task\n\n" + prompt + "\n")
	}
	path := filepath.Join(filepath.Dir(sidecar), agent.ClaudeLaunchContextFileName)
	if err := os.WriteFile(path, []byte(text.String()), 0o600); err != nil && logger != nil {
		logger.Warn("[interactive] failed to stage launch context", "path", path, "err", err)
	}
}

// drainInteractiveActivity runs once the PTY session is Done. A handle that
// implements agent.InteractiveActivityFlusher enqueues its final activity
// after Done, so keep forwarding events until it signals the flush (bounded
// by interactiveActivityFlushGrace); then forward whatever is already
// buffered without waiting. events may be nil (already closed). Per-turn
// usage is metered into usage alongside the forwarding, exactly as in the
// live supervisor loop; a nil usage only forwards.
// It reports whether the drain observed the handle's terminal ResultEvent,
// and whether the events channel is still open. The terminal is a lifecycle
// event, not activity, so it is never forwarded — but the drain is the one
// place that sees every event, which makes it the one place that can carry
// a harness-accounted terminal cost onto the session result (see
// applyInteractiveTerminalCost). A closed channel means nothing more can
// arrive, so the caller skips the terminal wait entirely.
func (r *Runner) drainInteractiveActivity(
	ctx context.Context,
	handle agent.Handle,
	events <-chan agent.Event,
	worktreePath string,
	qw QueuedWork,
	sink activitySink,
	res *Result,
	usage *interactiveUsageTotals,
) (sawTerminal, alive bool) {
	observe := func(event agent.Event) {
		r.reportQuotaEvent(ctx, qw.SessionID, event)
		if result, terminal := event.(agent.ResultEvent); terminal {
			sawTerminal = true
			if result.Cost != nil {
				res.Cost = result.Cost
			}
			return
		}
		r.forwardInteractiveHandleEvent(ctx, worktreePath, sink, event, usage)
	}
	if flusher, ok := handle.(agent.InteractiveActivityFlusher); ok {
		grace := time.NewTimer(interactiveActivityFlushGrace)
		defer grace.Stop()
	wait:
		for {
			select {
			case event, ok := <-events:
				if !ok {
					return sawTerminal, false
				}
				observe(event)
				if sawTerminal {
					return true, true
				}
			case <-flusher.ActivityFlushed():
				break wait
			case <-grace.C:
				r.logger.Warn("[interactive] handle did not flush its trailing activity within the grace — finishing without it",
					"sessionId", qw.SessionID, "grace", interactiveActivityFlushGrace)
				break wait
			}
		}
	}
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return sawTerminal, false
			}
			observe(event)
			if sawTerminal {
				return true, true
			}
		default:
			return sawTerminal, true
		}
	}
}

// interactiveTerminalCostGrace bounds the wait for the handle's terminal
// ResultEvent after the PTY session is Done. The wait only runs when the
// terminal was not observed on the supervisor loop or in the exit drain and
// the events channel is still open — i.e. the terminal is in flight behind
// Done (every handle emits it once the child has exited and drained). One
// second is ample for that handoff; a handle that never sends one finishes
// without a harness-accounted cost rather than stalling session end.
const interactiveTerminalCostGrace = time.Second

// interactiveTerminalEventGrace replaces interactiveTerminalCostGrace for a
// handle that declares a harness-accounted cost is coming (see
// agent.InteractiveTerminalCostSource): such a handle reads its cost from
// native session state after the child exits, so its terminal is sent only
// after run()'s post-exit work — the shim finalize wait (at most 2x5s
// courtesy windows, sessionshim.maxFinalizeWaitBound), the exit read, the
// session-file cost read, and cleanup. The grace adds scheduling slack on
// top so a slow host still observes the promised event. It is a bound, not
// a delay: the wait returns the instant the terminal (or channel close)
// arrives, and handles that declare nothing keep the short grace.
const interactiveTerminalEventGrace = 12 * time.Second

// interactiveTerminalCostWait picks the post-Done terminal wait bound for
// handle: the long grace only when it declares a harness-accounted cost is
// coming, the short one otherwise, so a handle that never sends a terminal
// cannot stall session end for the long bound.
func interactiveTerminalCostWait(handle agent.Handle) time.Duration {
	if src, ok := handle.(agent.InteractiveTerminalCostSource); ok && src.HasTerminalCost() {
		return interactiveTerminalEventGrace
	}
	return interactiveTerminalCostGrace
}

// applyInteractiveTerminalCost carries a cost-bearing terminal ResultEvent
// from the handle onto the session result. Interactive PTY sessions
// historically ended with no cost — the terminal event described only the
// exit — so harnesses that account their own transcript (reading it at exit,
// after the child is gone) report the session totals on that event. A handle
// that emits no terminal event, or one without a cost, leaves the result
// untouched: no usage is reported, never a failure.
func (r *Runner) applyInteractiveTerminalCost(events <-chan agent.Event, res *Result, wait time.Duration) {
	if events == nil {
		// The supervisor already consumed the handle's events to their
		// close: any terminal cost was captured where it was observed.
		return
	}
	grace := time.NewTimer(wait)
	defer grace.Stop()
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return
			}
			if result, terminal := event.(agent.ResultEvent); terminal {
				if result.Cost != nil {
					res.Cost = result.Cost
				}
				return
			}
		case <-grace.C:
			r.logger.Warn("[interactive] handle sent no terminal event within the grace — finishing without a harness-accounted cost",
				"sessionId", res.SessionID, "grace", wait)
			return
		}
	}
}

// postInteractiveActivity emits ONE coarse, low-cadence lifecycle signal:
// session-started / session-ended and marker-worthy transitions. It is
// deliberately NOT per-byte or per-frame — the live terminal bytes ride the
// attach stream to the relay, never the activity buffer. The event is pushed
// to the platform activity buffer (best-effort, non-blocking) AND mirrored
// to the session's events.jsonl for audit parity with the headless /
// interview paths. Both legs are best-effort.
func (r *Runner) postInteractiveActivity(ctx context.Context, worktreePath string, sink activitySink, subtype, message string) {
	r.postInteractiveEvent(ctx, worktreePath, sink, agent.SystemEvent{Subtype: subtype, Message: message})
}

// postInteractiveEvent forwards one interactive session event through the
// existing activity sink and mirrors it to events.jsonl for audit parity with
// the headless/interview paths. Both legs are best-effort. Content rides
// verbatim, exactly as on the headless lane: the activity poster applies its
// own rune-safe head+tail cap to tool output, so cutting here first would
// split UTF-8 runes and drop the tail (often the load-bearing line) before
// the poster ever saw it.
func (r *Runner) postInteractiveEvent(ctx context.Context, worktreePath string, sink activitySink, ev agent.Event) {
	if sink != nil {
		sink.Send(ctx, ev)
	}
	if body, err := agent.MarshalEvent(ev); err == nil {
		r.appendJSONLLine(filepath.Join(worktreePath, state.AgentDirName, "events.jsonl"), body)
	}
}

// interactiveUsageForSession returns the live transcript-tail usage totals
// for an interactive session, or a throwaway empty total when none is
// registered. The step-heartbeat emitter reads through this so beats carry
// the running totals; a missing entry (headless sessions, or a dispatch
// that never registered) yields the zero snapshot the emitter leaves off
// the wire.
func (r *Runner) interactiveUsageForSession(sessionID string) *interactiveUsageTotals {
	r.interactiveUsageMu.Lock()
	defer r.interactiveUsageMu.Unlock()
	if u, ok := r.interactiveUsage[sessionID]; ok && u != nil {
		return u
	}
	return &interactiveUsageTotals{}
}

// registerInteractiveUsage installs the transcript-tail usage totals for an
// interactive session; releaseInteractiveUsage removes them. The dispatch
// registers before supervising the PTY and releases when it returns, so
// the step-heartbeat emitter wired in runLoop shares the exact totals the
// terminal report carries.
func (r *Runner) registerInteractiveUsage(sessionID string, u *interactiveUsageTotals) {
	if r == nil || sessionID == "" || u == nil {
		return
	}
	r.interactiveUsageMu.Lock()
	defer r.interactiveUsageMu.Unlock()
	if r.interactiveUsage == nil {
		r.interactiveUsage = map[string]*interactiveUsageTotals{}
	}
	r.interactiveUsage[sessionID] = u
}

func (r *Runner) releaseInteractiveUsage(sessionID string) {
	if r == nil || sessionID == "" {
		return
	}
	r.interactiveUsageMu.Lock()
	defer r.interactiveUsageMu.Unlock()
	delete(r.interactiveUsage, sessionID)
}

// attachTokenSource builds the host leg's attachclient.TokenSource. RunHost
// resolves it before each top-level carrier attempt; degraded-lane 401 recovery
// and the WSS upgrade probe may additionally call it concurrently. That is the
// seam the token-refresh rail rides:
//
//   - tokenFilePath == "": today's behavior, unchanged — the static token is
//     re-presented on every attempt and its exp bounds the session's
//     reconnectability.
//   - tokenFilePath != "": the file is re-read on every resolution (the
//     provisioner rewrites it atomically with a fresh short-exp token), so a
//     reconnect after the static token's exp still presents a live token.
//     Missing/unreadable files retain the static-token fallback for startup and
//     refresh races. A present file must be bounded, non-empty, and a syntactic
//     compact JWT; invalid content fails the attempt rather than silently
//     presenting a stale bearer.
func attachTokenSource(staticToken, tokenFilePath string, logger *slog.Logger) attachclient.TokenSource {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if tokenFilePath == "" {
		return func(context.Context) (string, error) { return staticToken, nil }
	}
	// TokenSource is a concurrent-use contract: the degraded carrier may re-mint
	// from POST-up, SSE, and upgrade-probe paths at the same time. Protect the
	// warning-state transition while leaving the bounded file reads concurrent.
	var warnMu sync.Mutex
	lastWarn := ""
	warningChanged := func(warn string) bool {
		warnMu.Lock()
		defer warnMu.Unlock()
		if warn == lastWarn {
			return false
		}
		lastWarn = warn
		return true
	}
	return func(context.Context) (string, error) {
		// #nosec G304 G703 -- tokenFilePath is the provisioner-injected ATTACH_TOKEN_FILE
		// contract: the same trusted process that already injects ATTACH_TOKEN itself.
		f, err := os.Open(tokenFilePath)
		if err != nil {
			if warningChanged("read: " + err.Error()) {
				logger.Warn("[interactive] attach token file unreadable — falling back to static token",
					"path", tokenFilePath, "err", err)
			}
			return staticToken, nil
		}
		raw, readErr := io.ReadAll(io.LimitReader(f, maxAttachTokenFileBytes+1))
		closeErr := f.Close()
		if readErr != nil {
			if warningChanged("read: " + readErr.Error()) {
				logger.Warn("[interactive] attach token file unreadable — falling back to static token",
					"path", tokenFilePath, "err", readErr)
			}
			return staticToken, nil
		}
		if closeErr != nil {
			if warningChanged("close: " + closeErr.Error()) {
				logger.Warn("[interactive] attach token file unreadable — falling back to static token",
					"path", tokenFilePath, "err", closeErr)
			}
			return staticToken, nil
		}
		if len(raw) > maxAttachTokenFileBytes {
			warningChanged("oversized")
			return "", fmt.Errorf("%w (maximum %d bytes)", errAttachTokenFileOversized, maxAttachTokenFileBytes)
		}
		tok := strings.TrimSpace(string(raw))
		if tok == "" {
			warningChanged("empty")
			return "", errAttachTokenFileEmpty
		}
		if !isCompactJWT(tok) {
			warningChanged("malformed")
			return "", errAttachTokenFileMalformed
		}
		warningChanged("")
		return tok, nil
	}
}

// isCompactJWT performs syntax validation only. The relay remains the
// signature/claim authority; the runner verifies that a token-file value has
// three non-empty base64url segments, JSON-object header/payload segments, and
// a non-empty signature so malformed files fail before a carrier dial.
func isCompactJWT(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	decoded := make([][]byte, len(parts))
	for i, part := range parts {
		if part == "" {
			return false
		}
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(part, "="))
		if err != nil || len(raw) == 0 {
			return false
		}
		decoded[i] = raw
	}
	for _, raw := range decoded[:2] {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil || object == nil {
			return false
		}
	}
	return true
}

// wallCapSeconds returns the interactive wall-clock cap (seconds) from the
// shared time-bound budget, or 0 for "no runner-side wall cap".
func wallCapSeconds(qw QueuedWork) int {
	if b := qw.InterviewBudget; b != nil {
		return b.MaxWallClockSeconds
	}
	return 0
}

// interactiveStopReason distinguishes a wall-clock cap (interactiveCtx timed
// out while the parent is still live) from a plain runner/daemon cancel, for
// the operator log.
func interactiveStopReason(interactiveCtx, parentCtx context.Context) string {
	if errors.Is(interactiveCtx.Err(), context.DeadlineExceeded) && parentCtx.Err() == nil {
		return "interactive session wall-clock cap reached"
	}
	return "interactive session cancelled"
}
