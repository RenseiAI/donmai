package pi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/movebudget"
	"github.com/RenseiAI/donmai/runtime/confinement"
)

// Compile-time assertion: Handle satisfies agent.Handle.
var _ agent.Handle = (*Handle)(nil)

// adjudicationOutcome is the recorded verdict for one tool call id. EVERY
// path that ends a guarded call with a refusal records one (allow=false)
// BEFORE the refusal is delivered, so the monitor can tell three cases apart
// on tool_execution_end: an honoured ruling, a refusal, and a call the
// boundary never got to rule on.
//
// THE REGISTRY INVARIANT: an outcome is written ONLY after the round-trip that
// carried it passed the per-session handshake-token check. The registry is
// what silences the missing-adjudication record and what arms the one
// session-fatal path, so a payload that cannot prove it came from the verified
// extension must not be able to write it — otherwise an unauthenticated frame
// could erase the very record that justifies continuing, or overwrite a real
// denial and disarm the fatal. Every caller of recordAdjudication sits behind
// verifyHandshakeToken; an unverified frame goes to recordUntrustedFrame
// instead, which nothing in the fence reads.
type adjudicationOutcome struct {
	allow  bool
	reason string
}

// adjudicationMiss is one guarded call that ended with no recorded outcome.
// It is kept so the miss is inspectable on the handle, not only in the
// emitted event stream.
type adjudicationMiss struct {
	tool   string
	callID string
}

// untrustedFrame is one boundary round-trip that failed the handshake-token
// check. It is an OBSERVATION only — deliberately held apart from the
// adjudication registry, so an unauthenticated payload can say nothing about
// any call's outcome. Kept so the attempt is visible on the handle and in the
// event stream rather than silently dropped.
type untrustedFrame struct {
	kind   string
	tool   string
	callID string
}

// outputLimitRefusal is one guarded call the RUNTIME refused before
// execution, without ever offering it to the tool_call hook, because the
// assistant message that carried it stopped on the output-token limit. Kept
// apart from the adjudication registry (it is not a token-verified ruling)
// and from the misses (it is not an unproven call), so it is inspectable on
// the handle as what it is.
type outputLimitRefusal struct {
	tool   string
	callID string
}

// outputLimitRefusalSubtype is the SystemEvent subtype the monitor emits for
// an outputLimitRefusal: an observation, never an error, because nothing ran.
const outputLimitRefusalSubtype = agent.SystemSubtypeToolCallRefusedOutputLimit

// DefaultMaxConsecutiveOutputLimitTurns bounds repeated truncated RPC turns.
const DefaultMaxConsecutiveOutputLimitTurns = 3

// RepeatedOutputLimitCode identifies the terminal failure for a cutoff streak.
const RepeatedOutputLimitCode = "repeated_output_limit"

// argumentRejection is one guarded call the RUNTIME rejected before execution
// because its arguments failed the tool's schema validation. Validation runs
// before the tool_call hook, so no ruling can exist for such a call. Kept
// apart from the adjudication registry and from the misses, like
// outputLimitRefusal, so it is inspectable on the handle as what it is: a
// call that never ran. The agent already sees the rejection as the call's
// error result, so the monitor emits nothing more for it.
type argumentRejection struct {
	tool   string
	callID string
}

// startedCall is what a guarded tool_execution_start said about one call: the
// tool it named and the arguments the runtime is about to validate.
type startedCall struct {
	tool string
	args any
}

// adjudicationMissingCode is the fatal error code the monitor emits for a
// guarded tool call that ended without a recorded outcome. Distinct from
// policy_extension_failed on purpose: that code means a recorded denial was
// not honoured, this one means no ruling, receipt, or runtime proof accounts
// for the call — so the session must stop with no ToolResult following.
const adjudicationMissingCode = "policy_adjudication_missing"

// Pieces of the runtime's own argument-validation rejection text for a tool
// call: `Validation failed for tool "<name>":` + "\n", the failed checks, then
// the marker and the call's arguments as indented JSON. See
// isArgumentValidationRejection.
const (
	argumentValidationPrefix = `Validation failed for tool "`
	receivedArgumentsMarker  = "\n\nReceived arguments:\n"
)

const (
	// abortGrace is how long Stop waits for a clean agent_settled after sending
	// abort before escalating to signals (design §2).
	abortGrace = 2 * time.Second
	// termGrace is the SIGTERM→SIGKILL grace window (identical to
	// opencode/claude/codex).
	termGrace = 5 * time.Second
)

// Handle is one live pi session: one `pi --mode rpc` child, one rpcClient, one
// PolicyEngine. It implements agent.Handle.
//
// The event pump (run) is the runtime half of the trust boundary: it
// intercepts extension_ui_request events for handshake verification, tool
// adjudication and extension-side refusals BEFORE they reach the event mapper,
// and runs the integrity monitor on every guarded tool_execution_end (design
// §5.3). tool_execution_end — not _start — is the check point because the real
// pi lifecycle emits tool_execution_start BEFORE the tool_call hook that our
// adjudication rides, then finalizes the call, then emits tool_execution_end;
// by then a legitimate call has recorded its outcome (verified against the
// real binary). What the monitor does with each answer — and why only one of
// them ends the session — is doc.go's "The fail-safe fence".
type Handle struct {
	client *rpcClient
	cmd    *exec.Cmd
	policy *PolicyEngine
	spec   agent.Spec
	state  *mapperState
	// receipt is an immutable, session-scoped binding to the measured runtime
	// and complete ordered same-process extension closure. Nil preserves the
	// historical fatal bypass behavior.
	receipt *receiptAdmission

	// confinement is the plan a confined spawn runs under: its record is
	// the per-session confinement record, and its Release removes the
	// rendered sandbox profile. The release must run only after the
	// confined child has exited (or at least read the profile);
	// releaseConfinement runs it idempotently from Stop and from the pump
	// teardown. Nil for unconfined spawns.
	confinement     *confinement.Plan
	confinementOnce sync.Once

	// token is the per-session handshake secret the harness set in the child
	// env (piHandshakeEnvVar). The policy extension echoes it on every
	// round-trip; the handle rejects any request whose token does not match.
	token string

	// clock holds the wait between TERM and KILL. A move replaces it.
	clock movebudget.Clock

	// onStop runs once from Stop, after the child is reaped: launch sets it
	// to remove the session credential files, so a finished session leaves
	// no secret on disk. Nil for process-less (protocol-scripted) handles.
	onStop     func()
	onStopOnce sync.Once

	// stateRoot is the exact per-session layout root (sessionStateRoot)
	// this handle's transcripts live under. Set once at spawn from the
	// materialized layout; read by TerminalTranscripts after Stop.
	stateRoot string
	// evidenceBaseline holds the transcripts that already existed under the
	// layout root before this session's child started. TerminalTranscripts
	// excludes them so a reused workarea never attributes a previous
	// session's transcript to this one. Set once at spawn from the
	// pre-spawn snapshot; nil means the root held no transcript at spawn.
	evidenceBaseline map[string]struct{}
	// evidenceIncomplete marks a failed pre-spawn transcript scan: evidence
	// collection refuses rather than attributing an unseen transcript.
	evidenceIncomplete bool
	// evidenceClaim is the per-handle lease on the layout root. It detects
	// concurrent sessions sharing the root; a contaminated lease refuses.
	// The lease is live from spawn until Stop releases it: sequential reuse
	// after Stop sees an empty set, while overlap while both writers are
	// live contaminates both sides. Collection never releases; it caches.
	evidenceClaim *piEvidenceClaim
	// evidenceMu guards the single-use collection cache below. The first
	// TerminalTranscripts after Stop scans and caches; later calls return
	// the cached outcome so a session started after the first collection
	// can never pollute this handle's evidence.
	evidenceMu        sync.Mutex
	evidenceDone      bool
	evidenceCached    []agent.TerminalTranscriptDescriptor
	evidenceCachedErr error
	// stopped closes once Stop has reaped the child and removed the
	// session credential files: transcript writers have stopped and the
	// state root is stable for evidence collection. TerminalTranscripts
	// refuses before it.
	stopped atomic.Bool

	// handshakeResult delivers exactly one verdict to Spawn: nil = verified,
	// err = failed/mismatch. Buffered so the pump never blocks on it.
	handshakeResult chan error
	handshakeOnce   sync.Once
	// handshakeSettled reports whether the verdict above has been
	// delivered. handleExtensionRequest reads it to tell a malformed
	// first marker frame (the extension spoke, but not a handshake —
	// fail closed as broken) from a stray post-handshake frame (the
	// boundary already verified — cancel it and carry on).
	handshakeSettled atomic.Bool

	// adjudications records, per pi tool call id, the outcome the trust
	// boundary reached for that call — an allow, or a refusal from either
	// token-verified path (policy deny, extension-side refusal). misses
	// records the calls that ended with no outcome at all, and untrusted
	// records the unverified frames that were refused without being allowed
	// to say anything about a call. The first two are what the integrity
	// monitor reads on tool_execution_end; see doc.go's "The fail-safe fence"
	// for the three-way split they encode.
	//
	// This registry is per-Handle and in memory only: a new Handle (Resume,
	// or any re-adoption of a live pi session) starts empty, so calls ruled on
	// by the previous handle read as unproven. That is bounded by design —
	// unproven is recorded and fatal — and doc.go states why no seeding
	// path exists.
	adjMu         sync.Mutex
	adjudications map[string]adjudicationOutcome
	misses        []adjudicationMiss
	untrusted     []untrustedFrame

	// lengthStopped maps the tool-call ids of every assistant message that
	// ended with stopReason "length" to the tool each call named. pi never
	// runs the tool_call hook for such a call — it finalizes it as an error
	// ("was not executed") because its arguments may be truncated — so no
	// ruling can exist for it. The runtime emits that message_end BEFORE the
	// hook-less start/end pair, and dispatch is single-goroutine, so the entry
	// is always in place when the end arrives. An entry is consumed by the
	// end it explains, and every entry is dropped at the turn's turn_end.
	// Guarded by adjMu; never read as a ruling.
	lengthStopped       map[string]string
	outputLimitRefusals []outputLimitRefusal

	// startedCalls maps the call id of every guarded tool_execution_start in
	// the current turn to the tool and arguments it named. The runtime emits
	// the start BEFORE it validates the arguments, so the entry is in place
	// when a call rejected by validation ends. An entry is taken by the first
	// guarded end for its id, whatever that end's outcome, and every entry is
	// dropped at turn_end. Guarded by adjMu; never read as a ruling.
	startedCalls       map[string]startedCall
	argumentRejections []argumentRejection

	// launchNotices are the session-scoped SystemEvents launch decides
	// before the child's first event (an unverified-version label, a typed
	// Spec-field denial, the per-call timeout bound). They ride directly
	// behind the session's single InitEvent, never ahead of it: the event
	// contract (agent/conformance CheckSingleInit) requires the InitEvent to
	// be first. launch sets the slice before starting the pump and dispatch
	// alone reads and clears it afterwards, so it needs no lock.
	launchNotices []agent.Event

	// Only the event pump reads or writes the cutoff streak. Count completed
	// turns, not message_end events or refused tool calls within a turn.
	consecutiveOutputLimitTurns    int
	maxConsecutiveOutputLimitTurns int

	// turnInFlight is true between the first streaming event of a turn and its
	// turn_end/agent_end — Inject routes to steer while in flight, follow_up
	// while idle.
	turnInFlight atomic.Bool

	// settled mirrors mapperState.settled for cross-goroutine reads: true
	// once agent_settled has been processed (mutated only from dispatch, on
	// h.run's goroutine, right after mapEvent updates h.state.settled on the
	// same goroutine — this field is the atomic copy Inject reads from a
	// different goroutine). Per docs/rpc.md, agent_settled means "Pi will not
	// continue automatically through ... queued follow-up messages" — so once
	// settled, Inject must send a fresh `prompt` (starts a new low-level run
	// within the SAME session) rather than `follow_up` (which would queue
	// into a run that no longer exists and never be delivered).
	settled atomic.Bool

	idMu      sync.RWMutex
	sessionID string // resolved from the get_state response; guarded by idMu

	// Close protocol (same locking discipline as codex/handle.go: eventsMu +
	// eventsClosed gate every send, closeEvents is the single idempotent
	// closer, h.closed broadcasts teardown to unblock a slow send) — but a
	// DIFFERENT trigger: codex closes on every terminal event, pi closes
	// only on a fatal one (see dispatch/run). An ordinary completed turn
	// leaves both channels open so a later Handle.Inject still has a live
	// pump to deliver into; only Stop, a fatal abort, or the underlying
	// stream's own EOF actually close them.
	events       chan agent.Event
	closeOnce    sync.Once
	closedOnce   sync.Once
	closed       chan struct{}
	eventsMu     sync.RWMutex
	eventsClosed atomic.Bool
}

// setConfinement attaches the plan a confined spawn runs under. The
// rendered sandbox profile must stay on disk until the confined child has
// exited, so the release runs when the session stops or the pump drains. A
// nil plan (an unconfined spawn) is a no-op. Set before the pump starts.
func (h *Handle) setConfinement(plan *confinement.Plan) {
	h.confinement = plan
}

func (h *Handle) releaseConfinement() {
	h.confinementOnce.Do(func() {
		if h.confinement != nil {
			_ = h.confinement.Release()
		}
	})
}

// suppressInjectedCost reports whether the session runs on the injected
// provider with no per-token prices bound: the extension registers a zero
// cost table (pi requires the field), but the reported cost is not a real
// price, so the mapper drops it and cost reads as absent, not $0. Native
// lanes (useNative, or no injected provider at all) are unchanged.
func suppressInjectedCost(spec agent.Spec) bool {
	if !injectedProviderSelected(spec) {
		return false
	}
	return endpointUnitPrices(spec) == nil
}

func newHandle(client *rpcClient, cmd *exec.Cmd, spec agent.Spec, token string, admissions ...*receiptAdmission) *Handle {
	var receipt *receiptAdmission
	if len(admissions) > 0 {
		receipt = admissions[0]
	}
	return &Handle{
		client:                         client,
		cmd:                            cmd,
		policy:                         NewPolicyEngine(spec),
		spec:                           spec,
		state:                          &mapperState{suppressCost: suppressInjectedCost(spec), delegationTools: declaredDelegationTools(spec.AdditionalExtensions)},
		token:                          token,
		receipt:                        receipt,
		handshakeResult:                make(chan error, 1),
		adjudications:                  make(map[string]adjudicationOutcome),
		lengthStopped:                  make(map[string]string),
		startedCalls:                   make(map[string]startedCall),
		events:                         make(chan agent.Event, 256),
		closed:                         make(chan struct{}),
		maxConsecutiveOutputLimitTurns: DefaultMaxConsecutiveOutputLimitTurns,
	}
}

// SessionID returns the pi session id once the get_state response has resolved
// it.
func (h *Handle) SessionID() string {
	h.idMu.RLock()
	defer h.idMu.RUnlock()
	return h.sessionID
}

// Events returns the read-only event channel. Closed once the session is
// truly over: a fatal abort (handshake/policy failure, a policy-bypass
// abort, or an unrecoverable stream error) closes it immediately; an
// ordinary completed turn (agent_settled) does NOT — the pump stays up so a
// later Handle.Inject can still land and drive a follow-up turn. Stop
// always closes it, whichever path got there first.
func (h *Handle) Events() <-chan agent.Event { return h.events }

// Inject sends a follow-up user message, routed by session state (design §7,
// corrected against docs/rpc.md's agent_settled semantics — see the settled
// field's comment):
//
//   - Turn in flight (turnInFlight) → "steer": delivered after the current
//     assistant turn finishes its tool calls, before the next LLM call.
//   - Idle but not yet settled (a run is active server-side even though this
//     Handle has not observed a streaming event yet — e.g. immediately after
//     Spawn, before the first event arrives) → "follow_up": queued and
//     delivered once that active run has no more tool calls or steering
//     messages.
//   - Already settled (agent_settled observed) → "prompt": pi's own docs are
//     explicit that a settled run does NOT automatically drain a queued
//     follow_up ("Pi will not continue automatically through ... queued
//     follow-up messages"), so a follow_up sent here would sit in the queue
//     forever. A fresh `prompt` command starts a new low-level agent run
//     within the SAME RPC session (conversation history intact) — unlike
//     new_session, which would discard it — so it is the correct way to
//     resume a session the runner wants to steer or memory-inject into after
//     it has already completed a turn (runner/loop.go's drainMemoryInjects
//     and runner/steering.go's attemptSteering both call Inject at exactly
//     this post-terminal seam).
//
// The queue_update / turn_start / ... events pi emits in response are
// surfaced as SystemEvents by the pump.
//
// Injecting after a FATAL close (handshake/policy failure, a policy-bypass
// abort, or Stop) fails with "session closed": there is no live session left
// to send any of the three commands to.
func (h *Handle) Inject(_ context.Context, text string) error {
	select {
	case <-h.closed:
		return fmt.Errorf("pi: session closed")
	default:
	}
	cmd := "follow_up"
	switch {
	case h.turnInFlight.Load():
		cmd = "steer"
	case h.settled.Load():
		cmd = "prompt"
	}
	return h.client.WriteCommand(map[string]any{"type": cmd, "message": text})
}

// Stop aborts the session: send abort, wait ≤abortGrace for a clean settle,
// then SIGTERM the process group → termGrace → SIGKILL (design §2). In a
// session move the clock of the move replaces termGrace. Idempotent.
func (h *Handle) Stop(ctx context.Context) error {
	h.clock.Join(ctx)
	h.closeOnce.Do(func() {
		_ = h.client.WriteCommand(map[string]any{"type": "abort"})
		// Give pi a moment to settle and exit cleanly.
		select {
		case <-h.closed:
		case <-time.After(abortGrace):
		case <-ctx.Done():
		}
		h.killChild(ctx)
	})
	h.signalClosed()
	h.closeEvents()
	h.releaseConfinement()
	h.onStopOnce.Do(func() {
		if h.onStop != nil {
			h.onStop()
		}
	})
	h.stopped.Store(true)
	// Writers have stopped: freeze this session's evidence before releasing
	// the overlap lease, so a later sequential session's transcript can
	// never pollute this handle's delayed collection (it returns the frozen
	// outcome). The contamination flag and the cross-process marker persist
	// on the claim, so a true overlap still refuses at collection.
	h.captureHeadlessEvidenceAtStop()
	h.evidenceClaim.release()
	return nil
}

// killChild escalates SIGTERM→SIGKILL over the child's process group.
func (h *Handle) killChild(ctx context.Context) {
	if h.cmd == nil || h.cmd.Process == nil {
		return
	}
	if h.clock.Term(h.cmd.Process.Pid) {
		signalProcessGroup(h.cmd, syscall.SIGTERM)
	}
	done := make(chan struct{})
	go func() { _, _ = h.cmd.Process.Wait(); close(done) }()
	grace := termGrace
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < grace {
			grace = rem
		}
	}
	// The grace above already respects ctx.
	if !h.clock.Wait(context.Background(), done, grace) {
		h.clock.RecordKill()
		signalProcessGroup(h.cmd, syscall.SIGKILL)
		<-done
	}
}

// run is the event pump. It consumes rawEvents from the client, routes
// extension requests to the trust boundary, maps the rest to agent.Events,
// and closes on a FATAL abort or EOF. Started by Spawn.
//
// A completed turn (agent_settled → ResultEvent) does NOT stop the pump: pi
// accepts a follow_up/steer command after a turn finishes and drives another
// one, so returning here would strand a later Handle.Inject with nothing
// listening on the RPC stream. dispatch distinguishes this ordinary,
// non-fatal terminal from a genuine abort (handshake/policy failure, a
// policy-bypass abort) — only the latter makes it return true. The loop
// then simply goes back to waiting on h.client.Events() for either the
// follow-up turn's events or h.closed (Stop, or the process exiting once
// idle).
func (h *Handle) run() {
	defer func() {
		// If the pump exits before the handshake resolved, that is itself a
		// failure (child died / stream closed pre-handshake) — unblock Spawn.
		// The extension is gone, not slow: classify it broken so the
		// launch loop does not retry a process that no longer exists.
		h.resolveHandshake(fmt.Errorf("%w: pi: event stream closed before handshake: %w", agent.ErrSpawnFailed, agent.ErrPolicyExtensionBroken))
		h.signalClosed()
		h.closeEvents()
		h.releaseConfinement()
	}()

	for {
		select {
		case <-h.closed:
			return
		case ev, ok := <-h.client.Events():
			if !ok {
				// Stream closed. If agent_settled already ran, its ResultEvent
				// was the session's one terminal — a later stream close (Stop's
				// teardown, or the child exiting once idle) carries no new
				// terminal information and must not produce a second one.
				if h.state.settled {
					return
				}
				// Otherwise: if the session cleanly reached a non-retrying
				// agent_end but the terminal agent_settled never arrived, emit a
				// clean ResultEvent; if nothing terminal was emitted at all,
				// surface a crash ErrorEvent so the runner sees the failure.
				// This whole branch is followed unconditionally by `return`
				// (the stream is already closed — there is no pump left to
				// come back to), so signalClosed() must precede whichever
				// emit() fires: the same happens-before argument as
				// dispatch()'s fatal paths applies here too, since the
				// deferred signalClosed() below would otherwise race a
				// caller reacting to this terminal event.
				h.signalClosed()
				if h.state.sawAgentEnd && h.state.endSuccess {
					h.emit(agent.ResultEvent{Success: true})
				} else if cause := h.client.CloseErr(); cause != nil {
					h.emit(agent.ErrorEvent{Message: "pi child stream error: " + cause.Error(), Code: "pi_crashed"})
				}
				return
			}
			if h.dispatch(ev) {
				return
			}
		}
	}
}

// dispatch handles one rawEvent. Returns true only when the session has
// reached a FATAL terminal (a policy bypass or a fatal ErrorEvent from the
// mapper — see mapEvent's extension_error case) and the pump must exit.
// An ordinary completed-turn terminal (agent_settled → ResultEvent) returns
// false: the caller (run) keeps the pump alive so a later Handle.Inject has
// somewhere to land. The fatal/non-fatal split is read off the emitted
// event's Kind() rather than mapEvent's own terminal bool, because that bool
// answers "is this turn/session over" for BOTH cases; only the emitted
// event's kind says whether it is safe to keep going.
func (h *Handle) dispatch(ev rawEvent) bool {
	// Extension requests are intercepted before the mapper.
	if ev.Type == "extension_ui_request" {
		h.handleExtensionRequest(ev)
		return false
	}
	switch ev.Type {
	case "message_end":
		h.noteLengthStoppedToolCalls(ev)
	case "tool_execution_start":
		h.noteStartedToolCall(ev)
	case "turn_end":
		// pi emits the refused start/end pairs before the turn_end that
		// closes their turn, so any note still standing here explains nothing
		// that can legitimately follow — drop it rather than let it excuse a
		// later end that reuses the id.
		h.clearTurnNotes()
	}

	// Integrity monitor: every guarded tool_execution_END is matched against
	// the outcome the boundary recorded for its call id. A non-built-in end
	// that claims the narrow SDK refusal is checked here too, so a forged or
	// unsupported claim cannot fall through the legacy unknown-tool mapping.
	// tool_execution_start is NOT the check point: the real lifecycle emits it
	// BEFORE the tool_call hook our adjudication rides (verified against the
	// pinned binary — see doc.go).
	//
	// The split is three-way, and the first and third end the session:
	//
	//  1. A trusted DENY for this call id, yet the call ended as a SUCCESSFUL
	//     execution — the refusal was not honoured and the tool ran anyway.
	//     That is a demonstrated bypass, and the only one this event stream
	//     can demonstrate. Fatal.
	//  2. Any other recorded outcome (an allow, or a refusal that ended as an
	//     error result, which is exactly what pi emits for a blocked call) —
	//     or a verified pre-execution refusal receipt. Nothing to report.
	//     Likewise a call the runtime refused before execution because its
	//     assistant message stopped on the output-token limit
	//     (refusedForOutputLimit), or because its arguments failed the tool's
	//     schema validation (rejectedForInvalidArguments): recorded as that
	//     refusal, never as a miss.
	//  3. NO recorded outcome. This cannot distinguish a real bypass from a
	//     ruling that was lost in transit, an extension-side refusal that
	//     never reached us, or a call id we could not correlate — so the call
	//     is recorded as unproven and surfaced as a FATAL error that ends the
	//     session with no SessionContinues and no ToolResult following. The
	//     end event cannot be honoured as a result: without a recorded ruling,
	//     an exact revalidated receipt, or runtime proof, the call is unproven
	//     and the session ends here. The close runs before the emit so no
	//     later Inject can race the terminal, and dispatch returns before
	//     mapEvent so no recoverable ToolResult can follow it.
	if ev.Type == "tool_execution_end" {
		tool := stringField(ev.Fields, "toolName", "tool", "name")
		callID := toolCallID(ev.Fields)
		_, claimsRefusal := ev.Fields["preExecutionRefusal"]
		if isBuiltInTool(tool) || claimsRefusal {
			started, hasStart := h.takeStartedCall(callID)
			outcome, ruled := h.adjudication(callID)
			switch {
			case ruled && !outcome.allow && executionSucceeded(ev):
				// signalClosed BEFORE emit: a caller that observes this event
				// on h.Events() and immediately calls Inject must find
				// h.closed already closed. Go's memory model only guarantees
				// the SEND half of a channel op happens-before the
				// corresponding RECEIVE completes — nothing about what the
				// sender does afterward is ordered against what the receiver
				// does next. Closing h.closed here, strictly before the
				// emit() that makes this event observable, puts the close on
				// the happens-before side of that edge instead of racing it
				// (closeEvents() still runs later, in run()'s deferred
				// teardown — only the closed-signal needs to lead the fatal
				// event, not the channel close itself).
				h.signalClosed()
				h.emit(agent.ErrorEvent{
					Message: fmt.Sprintf("policy bypass: tool %q (call %q) executed successfully after the policy boundary denied it (%s)", tool, callID, outcome.reason),
					Code:    "policy_extension_failed",
					Raw:     raw(ev),
				})
				return true // fatal: the denial was not honoured, abort now.
			case ruled:
			case h.acceptsPreExecutionRefusal(ev):
			case h.refusedForOutputLimit(tool, callID, ev):
				h.emit(agent.SystemEvent{
					Subtype: outputLimitRefusalSubtype,
					Message: fmt.Sprintf("tool %q (call %q) was refused before execution: its assistant message stopped on the output-token limit, so the runtime did not run it", tool, callID),
					Raw:     raw(ev),
				})
			case hasStart && h.rejectedForInvalidArguments(tool, callID, started, ev):
				// Never ran. The agent reads the rejection as the call's own
				// error result (mapped below) and continues from it.
			default:
				h.recordMiss(tool, callID)
				// Fatal miss: close before emit so a racing Inject observes the
				// closed session, then emit the terminal without
				// SessionContinues and return before mapEvent so no
				// recoverable ToolResult can follow the error.
				h.signalClosed()
				h.emit(agent.ErrorEvent{
					Message: fmt.Sprintf("policy adjudication missing: tool %q (call %q) ended without a recorded policy ruling — the call is unproven and the session ends here", tool, callID),
					Code:    adjudicationMissingCode,
					Raw:     raw(ev),
				})
				return true // fatal: unproven guarded call, abort now.
			}
		}
	}

	// Track turn-in-flight for Inject routing.
	switch ev.Type {
	case "message_update", "tool_execution_start", "turn_start":
		h.turnInFlight.Store(true)
	case "turn_end", "agent_end", "agent_settled":
		h.turnInFlight.Store(false)
	}

	out, _ := mapEvent(ev, h.state)
	// Keep SessionID() in sync with whatever the mapper resolved (get_state).
	if h.state.sessionID != "" {
		h.idMu.Lock()
		h.sessionID = h.state.sessionID
		h.idMu.Unlock()
	}
	// Mirror mapperState.settled (mutated only here, on this goroutine) onto
	// the atomic h.settled so Inject — called from a different goroutine —
	// can read it without racing h.state.
	if h.state.settled {
		h.settled.Store(true)
	}
	fatal := false
	for _, e := range out {
		// Same ordering rule as the bypass-monitor branch above: a fatal
		// event's h.signalClosed() must precede the h.emit() that makes it
		// observable, not follow it via run()'s deferred teardown — see that
		// branch's comment for the happens-before argument in full.
		if e.Kind() == agent.EventError {
			fatal = true
			h.signalClosed()
		}
		h.emit(e)
		if e.Kind() == agent.EventInit {
			h.emitLaunchNotices()
		}
	}
	if !fatal && ev.Type == "turn_end" {
		msg := mapField(ev.Fields, "message")
		if stringField(msg, "role") == "assistant" && stringField(msg, "stopReason") == "length" {
			h.consecutiveOutputLimitTurns++
		} else {
			h.consecutiveOutputLimitTurns = 0
		}
		if h.consecutiveOutputLimitTurns >= h.maxConsecutiveOutputLimitTurns {
			// Map and emit this turn's usage first. Close before publishing the
			// fatal event so a consumer cannot inject another continuation.
			h.signalClosed()
			h.emit(agent.ErrorEvent{
				Code:    RepeatedOutputLimitCode,
				Message: fmt.Sprintf("pi: %d consecutive turns reached the output-token limit", h.consecutiveOutputLimitTurns),
				Raw:     raw(ev),
			})
			return true
		}
	}
	return fatal
}

// emitLaunchNotices emits the launch-time notices directly behind the
// session's InitEvent, once. mapEvent emits exactly one InitEvent per
// session, so this runs at most once with a non-empty slice; clearing it
// keeps that true even if the mapper's once-guard ever changed.
func (h *Handle) emitLaunchNotices() {
	for _, n := range h.launchNotices {
		h.emit(n)
	}
	h.launchNotices = nil
}

// executionSucceeded reports whether a tool_execution_end says the call ran
// and produced a NON-error result. It reads the SDK-owned top-level error flag
// under the same spellings the event mapper accepts (event_mapping.go's
// ToolResultEvent) — one field, one rule, so the fatal path cannot go quietly
// dead on a spelling the mapper still understands — and REQUIRES it to be
// present as a bool: an absent or non-boolean field is unknown, and unknown is
// never "succeeded". The one session-fatal path left must rest on a positive
// statement from the runtime, not on a missing field.
//
// Verified against the pinned binary: a tool whose tool_call hook returned
// {block:true} is finalized without executing and its tool_execution_end
// carries isError:true with the block reason as the result text, so a deny
// followed by isError:false means the block did not take effect. The converse
// does NOT hold — see doc.go's "The fail-safe fence" for the residual this
// leaves.
func executionSucceeded(ev rawEvent) bool {
	for _, key := range []string{"isError", "error"} {
		if isError, ok := ev.Fields[key].(bool); ok {
			return !isError
		}
	}
	return false
}

// executionErrored reports whether a tool_execution_end positively says the
// call ended as an ERROR result: the mirror of executionSucceeded, reading the
// same SDK-owned flag under the same spellings, and equally strict — an absent
// or non-boolean flag is unknown, and unknown is never "errored".
func executionErrored(ev rawEvent) bool {
	for _, key := range []string{"isError", "error"} {
		if isError, ok := ev.Fields[key].(bool); ok {
			return isError
		}
	}
	return false
}

// noteLengthStoppedToolCalls records the tool calls of an assistant
// message_end whose stopReason is "length". pi's agent loop sends every tool
// call in such a message to failToolCallsFromTruncatedMessage instead of
// executing it: the call gets a tool_execution_start/end pair and an error
// result, but the tool_call hook — where adjudication rides — never runs.
// Only SDK-owned message fields are read (role, stopReason, the toolCall
// parts' id and name); message text never establishes anything.
func (h *Handle) noteLengthStoppedToolCalls(ev rawEvent) {
	msg := mapField(ev.Fields, "message")
	if stringField(msg, "role") != "assistant" || stringField(msg, "stopReason") != "length" {
		return
	}
	parts, _ := msg["content"].([]any)
	h.adjMu.Lock()
	defer h.adjMu.Unlock()
	for _, p := range parts {
		part, ok := p.(map[string]any)
		if !ok || stringField(part, "type") != "toolCall" {
			continue
		}
		callID := toolCallID(part)
		tool := stringField(part, "name", "toolName")
		if callID == "" || tool == "" {
			continue
		}
		h.lengthStopped[callID] = tool
	}
}

// clearTurnNotes drops every length-stop and started-call note at a turn
// boundary.
func (h *Handle) clearTurnNotes() {
	h.adjMu.Lock()
	defer h.adjMu.Unlock()
	clear(h.lengthStopped)
	clear(h.startedCalls)
}

// noteStartedToolCall records the tool and arguments of a guarded
// tool_execution_start. Only SDK-owned event fields are read (the call id,
// the tool name, and args — the call's arguments exactly as the model sent
// them, which the runtime then validates).
func (h *Handle) noteStartedToolCall(ev rawEvent) {
	tool := stringField(ev.Fields, "toolName", "tool", "name")
	callID := toolCallID(ev.Fields)
	if callID == "" || !isBuiltInTool(tool) {
		return
	}
	args, ok := ev.Fields["args"]
	if !ok {
		return
	}
	h.adjMu.Lock()
	defer h.adjMu.Unlock()
	h.startedCalls[callID] = startedCall{tool: tool, args: args}
}

// takeStartedCall removes and returns the started-call note for callID.
func (h *Handle) takeStartedCall(callID string) (startedCall, bool) {
	if callID == "" {
		return startedCall{}, false
	}
	h.adjMu.Lock()
	defer h.adjMu.Unlock()
	started, ok := h.startedCalls[callID]
	delete(h.startedCalls, callID)
	return started, ok
}

// rejectedForInvalidArguments reports whether a guarded end with no ruling is
// the runtime's own rejection of the call's arguments, and records it as
// such. The runtime validates a call's arguments against the tool's schema
// BEFORE the tool_call hook our adjudication rides; a call that fails is
// finalized as an error result and never runs. All of these must hold, or the
// call stays unproven (the miss):
//
//   - started is this call id's tool_execution_start from the same turn
//     (noteStartedToolCall), and it named the SAME tool;
//   - the end event positively reports an error result — an end claiming
//     SUCCESS ran something, and is never excused here;
//   - the result is exactly the runtime's rejection for THOSE arguments
//     (isArgumentValidationRejection).
func (h *Handle) rejectedForInvalidArguments(tool, callID string, started startedCall, ev rawEvent) bool {
	if started.tool != tool || !executionErrored(ev) || !isArgumentValidationRejection(tool, started.args, ev) {
		return false
	}
	h.adjMu.Lock()
	defer h.adjMu.Unlock()
	h.argumentRejections = append(h.argumentRejections, argumentRejection{tool: tool, callID: callID})
	return true
}

// isArgumentValidationRejection reports whether a tool_execution_end's result
// is the runtime's argument-validation rejection of a call to tool with args.
// That result is a single text part, with no details, reading
//
//	Validation failed for tool "<tool>":
//	  - <path>: <failed check>
//
//	Received arguments:
//	<args as indented JSON>
//
// The arguments that close the text must decode to exactly the arguments the
// call's tool_execution_start carried. That ties the text to this one call's
// runtime-reported arguments, and an executed built-in does not write a result
// that both opens with the rejection line and ends in that JSON (doc.go, "The
// fail-safe fence", says why this reading may only ever excuse a miss).
func isArgumentValidationRejection(tool string, args any, ev rawEvent) bool {
	result := mapField(ev.Fields, "result")
	switch details := result["details"].(type) {
	case nil:
	case map[string]any:
		if len(details) != 0 {
			return false
		}
	default:
		return false
	}
	content, _ := result["content"].([]any)
	if len(content) != 1 {
		return false
	}
	part, _ := content[0].(map[string]any)
	text, isText := part["text"].(string)
	if !isText || stringField(part, "type") != "text" {
		return false
	}
	head := argumentValidationPrefix + tool + "\":\n"
	at := strings.LastIndex(text, receivedArgumentsMarker)
	if !strings.HasPrefix(text, head) || at <= len(head) {
		return false
	}
	var received any
	if err := json.Unmarshal([]byte(text[at+len(receivedArgumentsMarker):]), &received); err != nil {
		return false
	}
	return reflect.DeepEqual(received, args)
}

// recordedArgumentRejections returns a copy of the calls recorded as rejected
// by argument validation before execution.
func (h *Handle) recordedArgumentRejections() []argumentRejection {
	h.adjMu.Lock()
	defer h.adjMu.Unlock()
	return append([]argumentRejection(nil), h.argumentRejections...)
}

// refusedForOutputLimit reports whether a guarded end with no ruling is the
// runtime's own pre-execution refusal of a call from a length-stopped
// assistant message, and records it as such. All three must hold, or the call
// stays unproven (the miss):
//
//   - the call id was named by a toolCall part of an assistant message that
//     ended with stopReason "length" (noteLengthStoppedToolCalls);
//   - that part named the SAME tool the end event reports;
//   - the end event positively reports an error result. A length-stopped id
//     whose end claims SUCCESS means something executed it after all — that
//     is exactly the unruled execution the miss exists to surface, so it is
//     never excused here.
//
// A matching entry is consumed, so one length-stopped call can explain one
// end event and nothing else.
func (h *Handle) refusedForOutputLimit(tool, callID string, ev rawEvent) bool {
	if callID == "" || !executionErrored(ev) {
		return false
	}
	h.adjMu.Lock()
	defer h.adjMu.Unlock()
	stoppedTool, ok := h.lengthStopped[callID]
	if !ok || stoppedTool != tool {
		return false
	}
	delete(h.lengthStopped, callID)
	h.outputLimitRefusals = append(h.outputLimitRefusals, outputLimitRefusal{tool: tool, callID: callID})
	return true
}

// recordedOutputLimitRefusals returns a copy of the calls recorded as refused
// before execution on an output-limit stop.
func (h *Handle) recordedOutputLimitRefusals() []outputLimitRefusal {
	h.adjMu.Lock()
	defer h.adjMu.Unlock()
	return append([]outputLimitRefusal(nil), h.outputLimitRefusals...)
}

// acceptsPreExecutionRefusal recognizes the receipted no-adjudication
// exception (the other is refusedForOutputLimit, which needs no receipt
// because it rests on the runtime's own length-stopped message_end). It
// deliberately reads only SDK-owned top-level fields from the exact RPC
// event. Tool result details, error strings, semantic versions, and generic
// isError values never establish origin.
func (h *Handle) acceptsPreExecutionRefusal(ev rawEvent) bool {
	if h.receipt == nil || !h.spec.Autonomous || ev.Type != "tool_execution_end" {
		return false
	}
	outerID, idOK := ev.Fields["toolCallId"].(string)
	outerName, nameOK := ev.Fields["toolName"].(string)
	isError, errorOK := ev.Fields["isError"].(bool)
	refusal, refusalOK := ev.Fields["preExecutionRefusal"].(map[string]any)
	if !idOK || outerID == "" || !nameOK || outerName == "" || !errorOK || !isError || !refusalOK || len(refusal) != 4 {
		return false
	}
	schema, schemaOK := refusal["schemaVersion"].(float64)
	origin, originOK := refusal["origin"].(string)
	innerID, innerIDOK := refusal["toolCallId"].(string)
	innerName, innerNameOK := refusal["toolName"].(string)
	if !schemaOK || schema != 1 || !originOK || (origin != "invalid_arguments" && origin != "unknown_tool") ||
		!innerIDOK || innerID != outerID || !innerNameOK || innerName != outerName {
		return false
	}
	return h.receipt.revalidate() == nil
}

// handleExtensionRequest verifies the handshake or adjudicates a tool call,
// replying over the RPC stream. This is the synchronous heart of the trust
// boundary. The real extension_ui_request shape (docs/rpc.md) is
// {type, id, method, title, placeholder, ...}; the policy extension stamps the
// donmaiUIMarker placeholder and puts a JSON payload in `title`.
func (h *Handle) handleExtensionRequest(ev rawEvent) {
	reqID := stringField(ev.Fields, "id")
	placeholder := stringField(ev.Fields, "placeholder")
	if placeholder != donmaiUIMarker {
		// Not one of our round-trips — cancel so the extension does not hang,
		// and surface it for observability. (For fire-and-forget methods with
		// no id this is a harmless no-op reply.)
		if reqID != "" {
			_ = h.replyExtensionCancelled(reqID)
		}
		h.emit(agent.SystemEvent{Subtype: "unhandled_extension_request", Message: stringField(ev.Fields, "method"), Raw: raw(ev)})
		return
	}

	var payload map[string]any
	if title := stringField(ev.Fields, "title"); title != "" {
		_ = json.Unmarshal([]byte(title), &payload)
	}
	switch stringField(payload, "donmai") {
	case handshakeKind:
		claimedToken := stringField(payload, "token")
		claimedSHA := stringField(payload, "sha")
		if !verifyHandshakeToken(claimedToken, h.token) || !verifyHandshakeSHA(claimedSHA) {
			// Token/SHA mismatch (or empty): the materialized extension is not
			// the one we shipped, or not the child we spawned. Fail closed — no
			// prompt, kill the session.
			_ = h.replyExtensionValue(reqID, "reject")
			h.emit(agent.ErrorEvent{
				Message: "pi policy extension handshake failed (token/SHA mismatch) — refusing to run unguarded",
				Code:    "policy_extension_failed",
				Raw:     raw(ev),
			})
			h.resolveHandshake(fmt.Errorf("%w: pi policy extension handshake token/SHA mismatch: %w", agent.ErrSpawnFailed, agent.ErrPolicyExtensionBroken))
			h.signalClosed()
			return
		}
		_ = h.replyExtensionValue(reqID, "ok")
		h.resolveHandshake(nil)

	case adjudicateKind:
		// The token must match the handshake's — a request without the session
		// token is not from our verified extension. It is refused on the wire
		// and noted as an untrusted frame, and it writes NOTHING the fence
		// reads. An unverified payload naming a call id must not be able to
		// vouch for that call (which would suppress the missing-adjudication
		// record) or to overwrite a real ruling (which would disarm the one
		// session-fatal path) — see adjudicationOutcome's registry invariant.
		if !verifyHandshakeToken(stringField(payload, "token"), h.token) {
			h.refuseUnverifiedFrame(reqID, adjudicateKind, payload, ev,
				mustDecisionJSON(Decision{Allow: false, Reason: "token mismatch"}))
			return
		}
		call := parseAdjudicateCall(payload, h.spec.Cwd)
		decision := h.policy.Evaluate(call)
		// Record BEFORE the reply: the verdict must never lose a race with
		// the tool_execution_end it governs.
		h.recordAdjudication(toolCallID(payload), decision)
		_ = h.replyExtensionValue(reqID, mustDecisionJSON(decision))
		h.emit(agent.SystemEvent{
			Subtype: "permission_decision",
			Message: permissionMessage(call, decision),
			Raw:     raw(ev),
		})

	case refusalKind:
		// A refusal the EXTENSION reached on its own, before any verdict could
		// be asked for — an unverified boundary, a missing UI channel, or a
		// failed adjudication round-trip (extensions/donmai-policy.ts). The
		// tool is blocked either way; this round-trip exists so the refusal is
		// recorded as the call's outcome instead of arriving at the monitor as
		// a hole. Token-gated like adjudication: an unauthenticated refusal
		// claim records nothing the fence reads.
		if !verifyHandshakeToken(stringField(payload, "token"), h.token) {
			h.refuseUnverifiedFrame(reqID, refusalKind, payload, ev, "reject")
			return
		}
		reason := stringField(payload, "reason")
		if reason == "" {
			reason = "refused by the policy boundary before execution"
		}
		decision := Decision{Allow: false, Reason: reason}
		h.recordAdjudication(toolCallID(payload), decision)
		_ = h.replyExtensionValue(reqID, "ok")
		h.emit(agent.SystemEvent{
			Subtype: "permission_decision",
			Message: permissionMessage(parseAdjudicateCall(payload, h.spec.Cwd), decision),
			Raw:     raw(ev),
		})

	default:
		if !h.handshakeSettled.Load() {
			// The extension spoke on the trust-boundary channel before
			// any handshake verified, and it was not a handshake at
			// all: malformed protocol data. Fail closed as a broken
			// extension — never retry, never run unguarded. A stray
			// frame after a verified handshake takes the cancel path
			// below instead.
			_ = h.replyExtensionValue(reqID, "reject")
			h.emit(agent.ErrorEvent{
				Message: "pi policy extension handshake malformed — refusing to run unguarded",
				Code:    "policy_extension_failed",
				Raw:     raw(ev),
			})
			h.resolveHandshake(fmt.Errorf("%w: pi policy extension handshake malformed: %w", agent.ErrSpawnFailed, agent.ErrPolicyExtensionBroken))
			h.signalClosed()
			return
		}
		_ = h.replyExtensionCancelled(reqID)
		h.emit(agent.SystemEvent{Subtype: "unhandled_extension_request", Message: stringField(payload, "donmai"), Raw: raw(ev)})
	}
}

// refuseUnverifiedFrame answers a boundary round-trip whose token did not
// match, and notes the attempt WITHOUT letting it touch the adjudication
// registry. The extension still gets a prompt answer so it never hangs, and
// the operator still sees that an unverified frame was raised — but the
// payload's claims about any call id are discarded, which is what keeps an
// unauthenticated caller from suppressing a missing-adjudication record or
// disarming the session-fatal path for a call it names.
func (h *Handle) refuseUnverifiedFrame(reqID, kind string, payload map[string]any, ev rawEvent, reply string) {
	tool := stringField(payload, "toolName")
	callID := toolCallID(payload)
	h.recordUntrustedFrame(kind, tool, callID)
	_ = h.replyExtensionValue(reqID, reply)
	h.emit(agent.SystemEvent{
		Subtype: "unverified_extension_request",
		Message: fmt.Sprintf("refused an unverified %s request naming tool %q (call %q) — it was not recorded as any call's outcome", kind, tool, callID),
		Raw:     raw(ev),
	})
}

// replyExtensionValue writes an extension_ui_response carrying a top-level
// `value` (the real dialog-response shape for method:"input", docs/rpc.md).
func (h *Handle) replyExtensionValue(reqID, value string) error {
	return h.client.WriteCommand(map[string]any{
		"type":  "extension_ui_response",
		"id":    reqID,
		"value": value,
	})
}

// replyExtensionCancelled dismisses a dialog we do not handle.
func (h *Handle) replyExtensionCancelled(reqID string) error {
	return h.client.WriteCommand(map[string]any{
		"type":      "extension_ui_response",
		"id":        reqID,
		"cancelled": true,
	})
}

// mustDecisionJSON serializes a Decision as the compact JSON the extension
// parses from the adjudication `value` reply ({allow, reason}).
func mustDecisionJSON(d Decision) string {
	b, err := json.Marshal(map[string]any{"allow": d.Allow, "reason": d.Reason})
	if err != nil {
		return `{"allow":false,"reason":"decision encode error"}`
	}
	return string(b)
}

// resolveHandshake delivers the handshake verdict to Spawn exactly once.
func (h *Handle) resolveHandshake(err error) {
	h.handshakeOnce.Do(func() {
		h.handshakeSettled.Store(true)
		h.handshakeResult <- err
	})
}

// recordAdjudication registers the outcome for one call id. Two rules bind
// every caller:
//
//  1. Call it ONLY after verifyHandshakeToken has passed for that round-trip.
//     The registry is the fence's memory — see adjudicationOutcome's registry
//     invariant for why an unverified payload must never reach it.
//  2. Call it BEFORE delivering the verdict (allow or refusal) to the
//     extension, so the record can never lose a race with the
//     tool_execution_end that follows.
//
// An empty call id records nothing: there is no key to correlate the later end
// event against, and inventing one ("" for every such call) would let one
// uncorrelatable call vouch for the next. Such a call is recorded as a miss by
// the monitor instead of being read as a bypass.
func (h *Handle) recordAdjudication(callID string, d Decision) {
	if callID == "" {
		return
	}
	h.adjMu.Lock()
	h.adjudications[callID] = adjudicationOutcome{allow: d.Allow, reason: d.Reason}
	h.adjMu.Unlock()
}

// recordUntrustedFrame notes a boundary round-trip that failed the token
// check. It deliberately writes NOWHERE the fence reads: an unverified frame
// can neither vouch for a call nor incriminate one.
func (h *Handle) recordUntrustedFrame(kind, tool, callID string) {
	h.adjMu.Lock()
	h.untrusted = append(h.untrusted, untrustedFrame{kind: kind, tool: tool, callID: callID})
	h.adjMu.Unlock()
}

// untrustedFrames returns a copy of the refused unverified frames.
func (h *Handle) untrustedFrames() []untrustedFrame {
	h.adjMu.Lock()
	defer h.adjMu.Unlock()
	return append([]untrustedFrame(nil), h.untrusted...)
}

// adjudication returns the recorded outcome for callID, if any.
func (h *Handle) adjudication(callID string) (adjudicationOutcome, bool) {
	if callID == "" {
		return adjudicationOutcome{}, false
	}
	h.adjMu.Lock()
	defer h.adjMu.Unlock()
	out, ok := h.adjudications[callID]
	return out, ok
}

// wasAdjudicated reports whether the boundary reached ANY outcome for callID
// (allow or refusal). It is the coarse question the real-binary fixtures ask;
// the monitor itself needs the outcome, not just its existence.
func (h *Handle) wasAdjudicated(callID string) bool {
	_, ok := h.adjudication(callID)
	return ok
}

// recordMiss registers a guarded call that ended with no recorded outcome.
// Misses are never deduplicated: an empty call id is not an identity, so two
// uncorrelatable calls must count as two.
func (h *Handle) recordMiss(tool, callID string) {
	h.adjMu.Lock()
	h.misses = append(h.misses, adjudicationMiss{tool: tool, callID: callID})
	h.adjMu.Unlock()
}

// adjudicationMisses returns a copy of the recorded misses.
func (h *Handle) adjudicationMisses() []adjudicationMiss {
	h.adjMu.Lock()
	defer h.adjMu.Unlock()
	return append([]adjudicationMiss(nil), h.misses...)
}

// signalClosed closes h.closed exactly once (teardown broadcast).
func (h *Handle) signalClosed() {
	h.closedOnce.Do(func() { close(h.closed) })
}

// closeEvents closes h.events exactly once, flag-first under the write lock.
func (h *Handle) closeEvents() {
	h.eventsMu.Lock()
	defer h.eventsMu.Unlock()
	if h.eventsClosed.Load() {
		return
	}
	h.eventsClosed.Store(true)
	close(h.events)
}

// emit publishes without blocking; drops when the channel is full or closed.
func (h *Handle) emit(ev agent.Event) {
	h.eventsMu.RLock()
	defer h.eventsMu.RUnlock()
	if h.eventsClosed.Load() {
		return
	}
	// Deliberately does NOT select on <-h.closed. h.events is buffered
	// (256), so the send below is already non-blocking regardless — default
	// covers the one case that matters, a genuinely full buffer. Racing
	// h.closed here as a second ready case would make Go's select pick
	// between "deliver ev" and "notice closed and drop it" pseudo-randomly
	// whenever both are simultaneously ready, which is exactly the case for
	// a fatal event: dispatch()/run() now close h.closed BEFORE emitting a
	// fatal terminal (so a racing Inject reliably observes "closed"), and
	// that same close would otherwise be racing THIS send for the terminal
	// event itself — silently dropping the one event callers most need to
	// see, on no predictable schedule.
	select {
	case h.events <- ev:
	default:
	}
}

// parseAdjudicateCall extracts a ToolCall from an adjudicate payload. The
// extension serializes {toolName, toolCallId, input, cwd} (the real tool_call
// event fields). File paths are resolved against cwd for containment.
func parseAdjudicateCall(payload map[string]any, specCwd string) ToolCall {
	tool := stringField(payload, "toolName")
	kind := builtInToolNames[strings.ToLower(strings.TrimSpace(tool))]
	cwd := stringField(payload, "cwd")
	if cwd == "" {
		cwd = specCwd
	}
	input := mapField(payload, "input")
	command := stringField(input, "command")
	path, pathErr := resolveInputPath(cwd, input)
	return ToolCall{
		Kind:      kind,
		Command:   command,
		Path:      path,
		Cwd:       cwd,
		PathError: pathErr,
	}
}

// resolveInputPath resolves a tool input's file path (path/file/filename)
// the way pi's tools do, against cwd, so containment checks and path denies
// judge the file pi opens. It returns a reason instead when it cannot tell
// which file that is.
func resolveInputPath(cwd string, input map[string]any) (string, string) {
	p := stringField(input, "path", "file", "filename")
	if p == "" {
		return "", ""
	}
	p, reason := normalizePiPath(p)
	if reason != "" {
		return "", reason
	}
	if !filepath.IsAbs(p) && cwd != "" {
		p = filepath.Join(cwd, p)
	}
	return filepath.Clean(p), ""
}

// piUnicodeSpaces are the space characters pi's tools read as a plain space.
var piUnicodeSpaces = regexp.MustCompile("[\u00a0\u2000-\u200a\u202f\u205f\u3000]")

// normalizePiPath mirrors the normalization pi's file tools apply to a path
// before resolving it: Unicode spaces become plain spaces, one leading "@" is
// dropped, "~" and "~/" are the home directory and a file:// URL is its path.
// Judged as written, each of these would be a name under cwd. pi does not
// trim the path, so neither does this.
func normalizePiPath(p string) (string, string) {
	p = piUnicodeSpaces.ReplaceAllString(p, " ")
	p = strings.TrimPrefix(p, "@")
	if home, err := os.UserHomeDir(); err == nil && (p == "~" || strings.HasPrefix(p, "~/")) {
		return home + p[1:], ""
	}
	if strings.HasPrefix(p, "file://") {
		return fileURLPath(p)
	}
	return p, ""
}

// fileURLPath is the path of a file:// URL as pi reads it (WHATWG URL parsing,
// then fileURLToPath), or a reason when this cannot reproduce that reading
// exactly. The WHATWG parser rewrites a "\" to "/", trims and drops white
// space and control characters, and cuts a query or fragment; fileURLToPath
// rejects an encoded "/", a bad escape and any host but this machine. Rather
// than mirror each rule, such a URL is refused.
func fileURLPath(p string) (string, string) {
	rest := strings.TrimPrefix(p, "file://")
	if strings.ContainsAny(rest, `\#?`) || strings.ContainsFunc(rest, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "", "file URL holds a character pi's URL parser rewrites"
	}
	host, path := rest, "/"
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		host, path = rest[:i], rest[i:]
	}
	if h, err := url.PathUnescape(host); err != nil || (h != "" && !strings.EqualFold(h, "localhost")) {
		return "", "file URL names a host other than this machine"
	}
	if strings.Contains(strings.ToLower(path), "%2f") {
		return "", "file URL path encodes a /"
	}
	decoded, err := url.PathUnescape(path)
	if err != nil {
		return "", "file URL path holds a bad escape"
	}
	return decoded, ""
}

func permissionMessage(call ToolCall, d Decision) string {
	verb := "allowed"
	if !d.Allow {
		verb = "denied: " + d.Reason
	}
	subj := call.Command
	if subj == "" {
		subj = call.Path
	}
	return fmt.Sprintf("%s %s(%s)", verb, call.Kind, subj)
}
