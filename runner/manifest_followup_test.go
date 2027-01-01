package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/result"
	"github.com/RenseiAI/donmai/runtime/heartbeat"
	"github.com/RenseiAI/donmai/runtime/state"
	"github.com/RenseiAI/donmai/runtime/workarea"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// verdictScriptTurn is one agent turn played by verdictScriptProvider. The turn first
// writes (or rewrites) the turn-result manifest when manifest is set, then
// emits text as an assistant message, then ends with a clean terminal
// ResultEvent — or, when crash is set, with a provider ErrorEvent and a closed
// stream, or, when silentClose is set, with a closed stream carrying no
// terminal event at all, as a killed harness process leaves it.
type verdictScriptTurn struct {
	manifest string
	terminal string // when set, differs from the assistant message
	text     string
	crash    bool
	// silentClose closes the event stream without any terminal event,
	// as a harness that dies (process exit, kill) without reporting
	// leaves it. Any turn may close silently (a continuation turn
	// included); no later turn plays after a closed stream.
	silentClose bool
	// laterMtime stamps the written manifest one minute ahead, so a rewrite
	// with identical bytes still moves the mtime on filesystems whose
	// timestamp tick is coarser than the gap between two turns.
	laterMtime bool
	// removeManifest deletes the manifest file before the turn's events, as a
	// worktree clean during a follow-up turn would.
	removeManifest bool
	// files are written into the session worktree (path relative to it)
	// before the turn's events, as work the agent left uncommitted.
	files map[string]string
	// providerError ends the turn on a model provider error: after the text,
	// the turn emits the provider-error observation before its clean
	// terminal, as the pi harness does when its own retries give up.
	providerError string
	// toolCalls is how many tool calls (each with its result) the turn makes
	// before its text: a turn with any is productive.
	toolCalls int
	// events are emitted in order after the files and before the tool calls
	// and text: a turn's model calls (agent.LlmCallEvent usage), tool calls
	// and messages in the order a harness streams them.
	events []agent.Event
	// cost rides the turn's terminal ResultEvent.
	cost *agent.CostData
	// push commits the turn's files and pushes the session's HEAD to each
	// of these refs on origin (e.g. a branch and refs/pull/<n>/head), as an
	// agent that pushes to its pull request does.
	push []string
	// hang leaves the turn open after its events: no terminal event, and
	// the stream stays open, as a wedged harness does. The idle window then
	// passes once the runner has read every event.
	hang bool
	// before, when set, runs before the turn plays (inside the Inject that
	// starts it), so a test can hold the turn until a condition holds.
	before func()
	// during runs after the turn's files and push, before its events: the
	// world changing while the agent works (e.g. someone else pushing to
	// the session's branch). It receives the session worktree.
	during func(t *testing.T, cwd string)
}

// verdictScriptProvider wraps the stub harness (for its manifest + capabilities) and
// replaces its event script with a list of turns: turn 0 runs at Spawn, and
// every Inject — steering or a memory inject — runs the next one. It plays the
// agent's side of the turn-result contract with real files in the session
// worktree, so the runner's own resolution code is what the tests observe.
// workareaCaps, when non-nil, replaces the stub manifest's workarea
// attestation so a scripted session can negotiate a read-only selected
// repository.
type verdictScriptProvider struct {
	agent.HarnessProvider
	t     *testing.T
	turns []verdictScriptTurn
	// prompts records every follow-up prompt injected into the session.
	prompts []string
	// workareaCaps, when non-nil, overrides the wrapped harness manifest's
	// multi-repository workarea attestation.
	workareaCaps *agent.HarnessCaps
	// lastHandle is the most recent spawned handle, so tests can assert on
	// what the runner handed the harness (e.g. Spec.Env).
	lastHandle agent.Handle
	// idleClock and idleTimeout let the idle window pass in a turn that hangs.
	idleClock   *idleManualClock
	idleTimeout time.Duration
}

// lastSpecEnv returns the harness Spec.Env of the most recent spawn, or nil
// when nothing has spawned yet.
func (p *verdictScriptProvider) lastSpecEnv() map[string]string {
	if h, ok := p.lastHandle.(*verdictScriptHandle); ok {
		return h.specEnv
	}
	return nil
}

func (p *verdictScriptProvider) Manifest() agent.HarnessManifest {
	m := p.HarnessProvider.Manifest()
	if p.workareaCaps != nil {
		m.Caps.MultiRepositoryWorkareaProtocols = p.workareaCaps.MultiRepositoryWorkareaProtocols
		m.Caps.RepositoryAuthorityEnforcement = p.workareaCaps.RepositoryAuthorityEnforcement
		m.Caps.SupportsReadOnlySelectedCWD = p.workareaCaps.SupportsReadOnlySelectedCWD
	}
	return m
}

func (p *verdictScriptProvider) Spawn(_ context.Context, spec agent.Spec) (agent.Handle, error) {
	// The script plays synchronously before Spawn/Inject returns. Size the
	// buffer for the largest turn so large fixture streams cannot deadlock.
	capacity := 64
	for _, turn := range p.turns {
		capacity = max(capacity, len(turn.events)+2*turn.toolCalls+4)
	}
	h := &verdictScriptHandle{t: p.t, cwd: spec.Cwd, turns: p.turns, events: make(chan agent.Event, capacity), prompts: &p.prompts, specEnv: spec.Env, idleClock: p.idleClock, idleTimeout: p.idleTimeout}
	p.lastHandle = h
	h.events <- agent.InitEvent{SessionID: "scripted-session"}
	h.play()
	return h, nil
}

func (p *verdictScriptProvider) Resume(context.Context, string, agent.Spec) (agent.Handle, error) {
	return nil, agent.ErrUnsupported
}

type verdictScriptHandle struct {
	t      *testing.T
	cwd    string
	turns  []verdictScriptTurn
	next   int
	mu     sync.Mutex
	closed bool
	events chan agent.Event
	// prompts records every follow-up prompt the runner injected.
	prompts *[]string
	// specEnv captures the harness Spec.Env the runner spawned with, so
	// tests can assert on the environment the seat actually carried.
	specEnv     map[string]string
	idleClock   *idleManualClock
	idleTimeout time.Duration
}

func (h *verdictScriptHandle) SessionID() string          { return "scripted-session" }
func (h *verdictScriptHandle) Events() <-chan agent.Event { return h.events }
func (h *verdictScriptHandle) Stop(context.Context) error { h.closeEvents(); return nil }
func (h *verdictScriptHandle) Inject(_ context.Context, text string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.next >= len(h.turns) {
		return errors.New("scripted: no turn left to play")
	}
	*h.prompts = append(*h.prompts, text)
	h.playLocked()
	return nil
}

func (h *verdictScriptHandle) play() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.playLocked()
}

func (h *verdictScriptHandle) playLocked() {
	turn := h.turns[h.next]
	h.next++
	if turn.before != nil {
		turn.before()
	}
	if turn.manifest != "" {
		dir := filepath.Join(h.cwd, state.AgentDirName)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			h.t.Errorf("mkdir %s: %v", dir, err)
		}
		path := filepath.Join(dir, ManifestFileName)
		if err := os.WriteFile(path, []byte(turn.manifest), 0o600); err != nil {
			h.t.Errorf("write turn-result manifest: %v", err)
		}
		if turn.laterMtime {
			later := time.Now().Add(time.Minute)
			if err := os.Chtimes(path, later, later); err != nil {
				h.t.Errorf("chtimes turn-result manifest: %v", err)
			}
		}
	}
	if turn.removeManifest {
		if err := os.Remove(filepath.Join(h.cwd, state.AgentDirName, ManifestFileName)); err != nil {
			h.t.Errorf("remove turn-result manifest: %v", err)
		}
	}
	for path, content := range turn.files {
		full := filepath.Join(h.cwd, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			h.t.Errorf("mkdir for %s: %v", path, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			h.t.Errorf("write %s: %v", path, err)
		}
	}
	if len(turn.push) > 0 {
		h.commitAndPush(turn)
	}
	if turn.during != nil {
		turn.during(h.t, h.cwd)
	}
	for _, ev := range turn.events {
		h.events <- ev
	}
	for i := range turn.toolCalls {
		id := fmt.Sprintf("call-%d-%d", h.next, i)
		h.events <- agent.ToolUseEvent{ToolName: "bash", ToolUseID: id, Input: map[string]any{"command": "go test ./..."}}
		h.events <- agent.ToolResultEvent{ToolName: "bash", ToolUseID: id, Content: "ok"}
	}
	if turn.text != "" {
		h.events <- agent.AssistantTextEvent{Text: turn.text}
	}
	if turn.providerError != "" {
		h.events <- agent.SystemEvent{Subtype: agent.SystemSubtypeProviderError, Message: turn.providerError}
	}
	if turn.crash {
		h.events <- agent.ErrorEvent{Message: "provider crashed mid turn"}
		h.closed = true
		close(h.events)
		return
	}
	if turn.silentClose {
		// The harness died without a terminal event: the channel closes
		// with nothing terminal on it, as a killed harness process does.
		h.closed = true
		close(h.events)
		return
	}
	if turn.hang {
		if h.idleClock != nil {
			go h.idleClock.silence(h.idleTimeout, func() bool { return len(h.events) == 0 })
		}
		return
	}
	if turn.terminal != "" {
		turn.text = turn.terminal
	}
	h.events <- agent.ResultEvent{Success: true, Message: turn.text, Cost: turn.cost}
}

// commitAndPush commits the turn's files in the session worktree and pushes
// HEAD to each of turn.push on origin.
func (h *verdictScriptHandle) commitAndPush(turn verdictScriptTurn) {
	ctx := context.Background()
	identity := gitIdentity{Name: "test", Email: "test@example.com"}
	paths := make([]string, 0, len(turn.files))
	for path := range turn.files {
		paths = append(paths, path)
	}
	if out, err := runGit(ctx, h.cwd, identity, append([]string{"add", "--"}, paths...)...); err != nil {
		h.t.Errorf("scripted push: add: %v\n%s", err, out)
		return
	}
	if out, err := runGit(ctx, h.cwd, identity, "commit", "-q", "--allow-empty", "-m", "scripted turn"); err != nil {
		h.t.Errorf("scripted push: commit: %v\n%s", err, out)
		return
	}
	for _, ref := range turn.push {
		if out, err := runGit(ctx, h.cwd, identity, "push", "-q", "-f", "origin", "HEAD:"+ref); err != nil {
			h.t.Errorf("scripted push: push %s: %v\n%s", ref, err, out)
		}
	}
}

func (h *verdictScriptHandle) closeEvents() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed {
		h.closed = true
		close(h.events)
	}
}

const (
	followUpPR      = "https://github.com/example/repo/pull/7"
	manifestSummary = "round-two items not implemented; round-one work pushed"
	passedManifest  = `{"schemaVersion":1,"verdict":"passed","summary":"all done"}`
	failedManifest  = `{"schemaVersion":1,"verdict":"failed","summary":"` + manifestSummary + `"}`
)

// runScripted runs one session against the scripted turns and returns the
// terminal envelope. inject, when non-empty, arms a runtime memory inject the
// heartbeat delivers so the runner drains it as a follow-up turn.
//
// The session's repository is a GitHub one (github.com/example/repo, served
// from disk) on which followUpPR exists with the session's commit as its
// head, so a turn that reports followUpPR has really opened the session's
// pull request — the runner accepts no other kind (see
// pull_request_verify.go).
func runScripted(t *testing.T, workType string, skipSteering bool, inject string, turns ...verdictScriptTurn) *Result {
	t.Helper()
	res, _ := runScriptedSession(t, scriptedSession{
		workType:     workType,
		skipSteering: skipSteering,
		inject:       inject,
		repository:   followUpRepository,
		pulls:        map[int]string{7: pullAtSessionCommit},
		turns:        turns,
	})
	return res
}

// continuedCount is the continuation prompts the runner recorded.
func continuedCount(res *Result) int {
	if res.TurnContinuations == nil {
		return 0
	}
	return res.TurnContinuations.Continued
}

// followUpRepository is the GitHub repository followUpPR lives on.
const followUpRepository = "https://github.com/example/repo"

// scriptedSession configures runScriptedSession.
type scriptedSession struct {
	postSession    bool
	repositoryFree bool
	endpoint       *agent.EndpointBinding
	// harness, when set, is the session profile's explicit harness name.
	harness      string
	workType     string
	workTypeRole string
	skipSteering bool
	inject       string
	// now, when set, replaces the runner's wall clock: Run stamps
	// StartedAt from its first read and records preparation time from
	// its read at provider spawn, so a test that answers different
	// instants across the two reads observes the phase duration on
	// the terminal result.
	now func() time.Time
	// idleClock, when set, times the idle watchdog and the stall detector.
	idleClock interviewClock
	// repository, when set, is a GitHub repository address (any remote
	// form) the session provisions, served from a local bare repository;
	// otherwise the session repository is a plain local path.
	repository string
	// pulls creates refs/pull/<n>/head on that repository, pointing at a
	// sha, pullAtSessionCommit or pullAtOtherCommit.
	pulls map[int]string
	// lookup, when set, replaces the verifier's remote lookup.
	lookup pullRequestRefLookup
	// draft, when set, replaces the pull request draft read; otherwise the
	// session's pull request is never a draft (and no gh is run).
	draft pullRequestDraftLookup
	// draftAtStart, when non-nil, replaces the draft read taken right
	// after the continued-pull-request checkout, before the turn starts.
	// Nil keeps the draft read: a constant draft stub reads the same at
	// the start and at the gate, while a sequencing stub can report one
	// value at the start and another at the gate.
	draftAtStart *bool
	// ref, when set, makes the session a rework run on that existing
	// branch of repository (qw.Ref), created at main.
	ref string
	// delivery, when set, dispatches the run with that delivery policy
	// (qw.Delivery): the dispatch-declared rule for what counts as a
	// delivered pull request.
	delivery *prompt.DeliveryPolicy
	// platformMCPBridge, when set, configures Runner.Options.PlatformMCPBridge.
	platformMCPBridge PlatformMCPBridgeFactory
	// continueNumber, when positive, makes the session a continue run on
	// the pull request numbered here: its head branch is created on the
	// fixture repository at main, the head commit is pinned on the
	// dispatched record, and refs/pull/<n>/head tracks the head branch.
	// continueRef additionally dispatches qw.Ref naming the head branch
	// (the platform keeps sending the ref pin older runners rely on).
	continueNumber int
	continueRef    bool
	// protectContinue arms a pre-receive hook on the fixture repository
	// that rejects every push to the continued head branch with a policy
	// message worded to trip the old diagnostics-text matcher: a policy
	// rejection of an otherwise fast-forward push must not read as
	// divergence.
	protectContinue bool
	// backstop lets the deterministic backstop run (off by default).
	backstop bool
	// stepHeartbeatInterval, when positive, sets the runner's private
	// step-heartbeat cadence for tests that need several beats in a fast
	// scripted session. Zero keeps the 15s production default. Tests only:
	// production leaves this at zero.
	stepHeartbeatInterval time.Duration
	// statusBeaconInterval, when non-zero, sets the runner's status-beacon
	// cadence for tests that need beacons inside a fast scripted session.
	// Zero keeps the 30s production default — longer than any scripted
	// session, so beacon assertions set a millisecond interval to observe
	// the spawning/streaming/terminal sequence. Negative disables beacons.
	// Tests only: production leaves this at zero.
	statusBeaconInterval time.Duration
	// teardown lets Run tear the worktree down on success (the default keeps
	// it for inspection); rescueDir is where unpublished work is archived.
	teardown  bool
	rescueDir string

	commitInspectionTimeout time.Duration
	// continuationLimit is Options.TurnContinuationLimit (0 = default).
	continuationLimit int
	// continuationCeiling is Options.TurnContinuationCeiling (0 = default).
	continuationCeiling int
	// continuationUndeliveredLimit is
	// Options.TurnContinuationUndeliveredLimit (0 = default).
	continuationUndeliveredLimit int
	// narrationLimit is Options.NarrationNudgeLimit. Zero keeps the
	// narration nudge disabled for scripted sessions that predate it, so
	// their generic-continuation expectations stay byte-identical;
	// set it to 1 (or 0 via a dedicated constructor) to enable the
	// narration-only nudge under test.
	narrationLimit int
	// idleTimeout is Options.IdleTimeout (0 = default).
	idleTimeout time.Duration
	// providerStallTimeout is Options.ProviderStallTimeout (0 = default).
	providerStallTimeout time.Duration
	// toolOutputLimit is Options.MaxToolOutputBytes (0 = default). Tests
	// that need an oversized tool result without buffering hundreds of
	// kilobytes set a small bound here.
	toolOutputLimit int
	// providerStallRetries is Options.ProviderStallRetries (0 = default).
	providerStallRetries int
	// heartbeatInterval is Options.HeartbeatInterval (0 = default).
	heartbeatInterval time.Duration
	// declaration, when non-nil, provisions the session through the
	// session-root-v1 workarea protocol with that repository declaration;
	// the session's legacy Repository is cleared so the primary source
	// agrees with the declaration's primary entry.
	declaration *workarea.RepositoryDeclarationV1
	// budget is the session's stage budget (nil = none).
	budget *prompt.StageBudget
	// seatBudget is the session's per-seat resource budget (nil = none).
	seatBudget *SeatBudget
	// kitComposer, when set, wires the runner's kit toolchain composer so
	// the session runs the kit-provision step against the stubbed demand.
	kitComposer KitComposer
	// platform, when set, is the platform double the session posts to, so a
	// test can read the terminal status it received.
	platform *recordingPlatformServer
	// provider, when set, replaces verdictScriptProvider: it is built on the
	// stub harness and plays the session instead of turns.
	provider func(base agent.HarnessProvider) agent.Provider
	turns    []verdictScriptTurn
	// maxDuration, when positive, is the session's own time limit.
	maxDuration time.Duration
	// caller, when set, is the context Run gets, instead of one that ends
	// after 30 seconds.
	caller context.Context //nolint:containedctx // a test's argument, not state.
	// work, when set, adjusts the dispatched work item last, just before
	// Run (a stage retry policy, a session MCP bearer).
	work func(*QueuedWork)
}

// runScriptedSession runs one scripted session and returns the terminal
// envelope and the provider, which recorded every follow-up prompt (nil when
// cfg.provider replaced it). Provider-error retries do not wait.
func runScriptedSession(t *testing.T, cfg scriptedSession) (*Result, *verdictScriptProvider) {
	t.Helper()
	base, err := stub.New()
	if err != nil {
		t.Fatalf("stub.New: %v", err)
	}
	harness, ok := base.(agent.HarnessProvider)
	if !ok {
		t.Fatal("stub provider is not a HarnessProvider")
	}
	platform := cfg.platform
	if platform == nil {
		platform = newRecordingPlatformServer(t)
	}
	if cfg.inject != "" {
		platform.queueInject(heartbeat.InjectPayload{DeliveryID: "dlv-followup-1", Text: cfg.inject})
	}
	var provider *verdictScriptProvider
	var played agent.Provider
	if cfg.provider != nil {
		played = cfg.provider(harness)
	} else {
		provider = &verdictScriptProvider{HarnessProvider: harness, t: t, turns: cfg.turns}
		if cfg.declaration != nil {
			provider.workareaCaps = &agent.HarnessCaps{
				MultiRepositoryWorkareaProtocols: []string{string(workarea.ProtocolSessionRootV1)},
				RepositoryAuthorityEnforcement:   string(workarea.RepositoryAuthorityIsolatedReadOnlyV1),
				SupportsReadOnlySelectedCWD:      true,
			}
		}
		if cfg.idleClock == nil && slices.ContainsFunc(cfg.turns, func(turn verdictScriptTurn) bool { return turn.hang }) {
			provider.idleClock, provider.idleTimeout = newIdleManualClock(), cfg.idleTimeout
			cfg.idleClock = provider.idleClock
		}
		played = provider
	}
	r := newFollowUpRunner(t, platform.URL, platform.Client(), played, func(o *Options) {
		o.SkipPostSession = !cfg.postSession
		o.TurnContinuationLimit = cfg.continuationLimit
		o.TurnContinuationCeiling = cfg.continuationCeiling
		o.TurnContinuationUndeliveredLimit = cfg.continuationUndeliveredLimit
		// Scripted sessions that predate the narration nudge keep it
		// disabled (their generic-continuation expectations stay
		// byte-identical); narration tests opt in with narrationLimit 1.
		if cfg.narrationLimit == 0 {
			o.NarrationNudgeLimit = -1
		} else {
			o.NarrationNudgeLimit = cfg.narrationLimit
		}
		o.CommitInspectionTimeout = cfg.commitInspectionTimeout
		o.IdleTimeout = cfg.idleTimeout
		o.MaxToolOutputBytes = cfg.toolOutputLimit
		o.ProviderStallTimeout = cfg.providerStallTimeout
		o.ProviderStallRetries = cfg.providerStallRetries
		o.HeartbeatInterval = cfg.heartbeatInterval
		o.KitComposer = cfg.kitComposer
	})
	// Scripted sessions reuse delivery IDs across independent tests.
	r.messageLedgerDir = t.TempDir()
	r.stepHeartbeatInterval = cfg.stepHeartbeatInterval
	r.statusBeaconInterval = cfg.statusBeaconInterval
	r.skipSteering = cfg.skipSteering
	if cfg.platformMCPBridge != nil {
		r.platformMCPBridge = cfg.platformMCPBridge
	}
	if cfg.now != nil {
		r.now = cfg.now
	}
	if cfg.idleClock != nil {
		r.idleClock = cfg.idleClock
	}
	if cfg.teardown {
		r.preserveAlways = false
	}
	if cfg.rescueDir != "" {
		r.rescueDir = cfg.rescueDir
	}
	if cfg.lookup != nil {
		r.pullRequestLookup = cfg.lookup
	}
	r.pullRequestDraftLookup = cfg.draft
	if r.pullRequestDraftLookup == nil {
		r.pullRequestDraftLookup = func(context.Context, string, string) (bool, error) { return false, nil }
	}
	if cfg.draftAtStart != nil {
		start := *cfg.draftAtStart
		gate := r.pullRequestDraftLookup
		calls := 0
		r.pullRequestDraftLookup = func(ctx context.Context, path, url string) (bool, error) {
			calls++
			if calls == 1 {
				return start, nil
			}
			return gate(ctx, path, url)
		}
	}
	r.skipBackstop = !cfg.backstop
	r.providerRetryBackoff = func(int) time.Duration { return 0 }
	qw := QueuedWork{
		QueuedWork:      queuedWorkBase("MANIFEST-FOLLOWUP"),
		WorkerID:        "worker-1",
		AuthToken:       "tok",
		PlatformURL:     platform.URL,
		ResolvedProfile: ResolvedProfile{Provider: agent.ProviderStub, Harness: cfg.harness, Endpoint: cfg.endpoint},
	}
	qw.WorkType = cfg.workType
	qw.WorkTypeRole = cfg.workTypeRole
	qw.StageBudget = cfg.budget
	qw.SeatBudget = cfg.seatBudget
	qw.Delivery = cfg.delivery
	switch {
	case cfg.repositoryFree:
		qw.Repository = ""
	case cfg.declaration != nil:
		qw.RepositoryDeclaration = cfg.declaration
		for _, repo := range cfg.declaration.Repositories {
			if repo.Role == workarea.RepositoryRolePrimary {
				qw.Repository = repo.Source.Repository
				qw.Ref = repo.Source.Ref
				break
			}
		}
	case cfg.repository != "":
		bare := githubRepositoryFixture(t, cfg.repository)
		for number, target := range cfg.pulls {
			setPullRef(t, bare, number, target)
		}
		qw.Repository = cfg.repository
		if cfg.ref != "" {
			gitRun(t, bare, "branch", cfg.ref, "main")
			qw.Ref = cfg.ref
		}
		if cfg.continueNumber > 0 {
			qw.Env = continuedMirrorEnv(bare, cfg.repository)
			// The continued head branch starts at main, exactly the
			// shape a real pull request head the clone never saw has
			// after the checkout fetches it.
			continueBranch := fmt.Sprintf("continued/pr-%d", cfg.continueNumber)
			gitRun(t, bare, "branch", continueBranch, "main")
			gitRun(t, bare, "update-ref", fmt.Sprintf("refs/pull/%d/head", cfg.continueNumber), gitRun(t, bare, "rev-parse", continueBranch))
			if cfg.protectContinue {
				installProtectedBranchHook(t, bare, continueBranch)
			}
			qw.ContinuePullRequest = &prompt.ContinuePullRequest{
				Number:  cfg.continueNumber,
				HeadRef: continueBranch,
				HeadSha: gitRun(t, bare, "rev-parse", continueBranch),
			}
			if cfg.continueRef {
				qw.Ref = continueBranch
			}
		}
	default:
		qw.Repository = makeBareRepo(t)
	}
	if cfg.work != nil {
		cfg.work(&qw)
	}

	ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
	defer cancel()
	if cfg.caller != nil {
		ctx = cfg.caller
	}
	if cfg.maxDuration > 0 {
		r.maxDuration = cfg.maxDuration
	}
	res, err := r.Run(ctx, qw)
	if err != nil && res == nil {
		t.Fatalf("Run: %v", err)
	}
	return res, provider
}

type verdictWant struct {
	status       string
	failureMode  string
	workResult   string
	summary      string
	pr           string
	manifest     string // expected res.Manifest.Verdict; "" = no manifest on the envelope
	wantSteering bool
	continued    int    // expected continuation prompts (Result.TurnContinuations.Continued)
	errContains  string // expected substring of res.Error, when set
}

func assertVerdict(t *testing.T, res *Result, want verdictWant) {
	t.Helper()
	if res.SteeringTriggered != want.wantSteering {
		t.Fatalf("SteeringTriggered = %v; want %v", res.SteeringTriggered, want.wantSteering)
	}
	if got := continuedCount(res); got != want.continued {
		t.Fatalf("continuation prompts = %d; want %d", got, want.continued)
	}
	if res.Status != want.status {
		t.Errorf("Status = %q; want %q (FailureMode=%q, Error=%q)", res.Status, want.status, res.FailureMode, res.Error)
	}
	if want.errContains != "" && !strings.Contains(res.Error, want.errContains) {
		t.Errorf("Error = %q; want it to contain %q", res.Error, want.errContains)
	}
	if res.FailureMode != want.failureMode {
		t.Errorf("FailureMode = %q; want %q", res.FailureMode, want.failureMode)
	}
	if res.WorkResult != want.workResult {
		t.Errorf("WorkResult = %q; want %q", res.WorkResult, want.workResult)
	}
	if want.summary != "" && res.Summary != want.summary {
		t.Errorf("Summary = %q; want %q", res.Summary, want.summary)
	}
	if want.pr != "" && res.PullRequestURL != want.pr {
		t.Errorf("PullRequestURL = %q; want %q", res.PullRequestURL, want.pr)
	}
	got := ""
	if res.Manifest != nil {
		got = res.Manifest.Verdict
	}
	if got != want.manifest {
		t.Errorf("Manifest verdict on the envelope = %q; want %q", got, want.manifest)
	}
}

// TestRun_TurnVerdictAcrossSteeringFollowUp pins how the turn verdict is
// resolved when tail recovery runs a follow-up turn. The first turn always
// ends cleanly without a PR: one that leaves a manifest or a verdict gets the
// pull request nudge (steering), and one that stopped early ("Work in
// progress.") gets a continuation prompt instead — either way the follow-up
// turn plays the second scripted turn. The newest signal must win:
// a manifest the follow-up wrote, else the follow-up's own WORK_RESULT verdict
// over a stale earlier manifest, else the earlier manifest over the
// follow-up's bare terminal text. A runner-recorded failure is never cleared
// or relabelled by an agent manifest.
func TestRun_TurnVerdictAcrossSteeringFollowUp(t *testing.T) {
	cases := []struct {
		name  string
		turns []verdictScriptTurn
		want  verdictWant
	}{
		{
			name: "manifest written during the follow-up is read",
			turns: []verdictScriptTurn{
				{text: "Work in progress."},
				{manifest: `{"schemaVersion":1,"verdict":"failed","summary":"` + manifestSummary + `","pullRequestUrl":"` + followUpPR + `"}`, text: followUpPR},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: manifestSummary, pr: followUpPR, manifest: "failed", continued: 1},
		},
		{
			name: "earlier manifest outranks the follow-up's bare terminal text",
			turns: []verdictScriptTurn{
				{manifest: failedManifest, text: "Stopping here."},
				{text: followUpPR},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: manifestSummary, pr: followUpPR, manifest: "failed", wantSteering: true},
		},
		{
			name: "stale earlier passed manifest never upgrades the follow-up's failed verdict",
			turns: []verdictScriptTurn{
				{manifest: passedManifest, text: "All done."},
				{text: "Tests fail after rebase; could not open the PR.\nWORK_RESULT:failed"},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: "Tests fail after rebase; could not open the PR.\nWORK_RESULT:failed", wantSteering: true},
		},
		{
			name: "stale earlier failed manifest is never upgraded by a follow-up passed marker",
			turns: []verdictScriptTurn{
				{manifest: failedManifest, text: "Stopping here."},
				{text: "Fixed and opened " + followUpPR + "\nWORK_RESULT:passed"},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: manifestSummary, pr: followUpPR, manifest: "failed", wantSteering: true},
		},
		{
			name: "follow-up unknown marker never drops a stale failed manifest",
			turns: []verdictScriptTurn{
				{manifest: failedManifest, text: "Stopping here."},
				{text: followUpPR + "\nWORK_RESULT:unknown"},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: manifestSummary, pr: followUpPR, manifest: "failed", wantSteering: true},
		},
		{
			name: "passed marker quoted in prose never upgrades a stale failed manifest",
			turns: []verdictScriptTurn{
				{manifest: failedManifest, text: "Stopping here."},
				{text: "I am not claiming WORK_RESULT: passed - round two is still missing. " + followUpPR},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: manifestSummary, pr: followUpPR, manifest: "failed", wantSteering: true},
		},
		{
			name: "mid-line failed marker does not override a stale passed manifest",
			turns: []verdictScriptTurn{
				{manifest: passedManifest, text: "All done."},
				{text: "Pushed the branch but could not open the PR. WORK_RESULT:failed"},
			},
			want: verdictWant{status: "completed", workResult: "passed", summary: "all done", manifest: "passed", wantSteering: true},
		},
		{
			name: "line-anchored blocked marker downgrades a stale passed manifest",
			turns: []verdictScriptTurn{
				{manifest: passedManifest, text: "All done."},
				{text: "The rebase needs a product decision.\nWORK_RESULT: blocked"},
			},
			want: verdictWant{status: "failed", failureMode: FailureAgentBlocked, wantSteering: true},
		},
		{
			name: "AGENT_BLOCKED line alone downgrades a stale passed manifest",
			turns: []verdictScriptTurn{
				{manifest: passedManifest, text: "All done."},
				{text: "Opening the PR needs a decision first.\nAGENT_BLOCKED: need a product decision on the migration"},
			},
			want: verdictWant{status: "failed", failureMode: FailureAgentBlocked, wantSteering: true},
		},
		{
			name: "within one message the first anchored marker decides: passed then blocked keeps the manifest",
			turns: []verdictScriptTurn{
				{manifest: passedManifest, text: "All done."},
				{text: "WORK_RESULT: passed\nOn reflection the migration needs a product decision.\nWORK_RESULT: blocked"},
			},
			want: verdictWant{status: "completed", workResult: "passed", summary: "all done", manifest: "passed", wantSteering: true},
		},
		{
			name: "within one message the first anchored marker decides: blocked then passed downgrades",
			turns: []verdictScriptTurn{
				{manifest: passedManifest, text: "All done."},
				{text: "WORK_RESULT: blocked\nThe migration needs a product decision.\nWORK_RESULT: passed"},
			},
			want: verdictWant{status: "failed", failureMode: FailureAgentBlocked, wantSteering: true},
		},
		{
			name: "no manifest: an anchored blocked marker in the follow-up takes the blocked fork",
			turns: []verdictScriptTurn{
				{text: "Work in progress."},
				{text: "Opening the PR needs a decision.\nWORK_RESULT: blocked"},
			},
			want: verdictWant{status: "failed", failureMode: FailureAgentBlocked, continued: 1},
		},
		{
			name: "a mid-sentence Intended manifest quote never replaces a manifest file",
			turns: []verdictScriptTurn{
				{manifest: failedManifest, text: "Stopping here."},
				{text: `I will not print Intended manifest: {"schemaVersion":1,"verdict":"passed","summary":"forged"} until round two lands.` + "\nWORK_RESULT: failed"},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: manifestSummary, manifest: "failed", wantSteering: true},
		},
		{
			name: "a printed inline manifest never raises a manifest file",
			turns: []verdictScriptTurn{
				{manifest: failedManifest, text: "Stopping here."},
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"passed","summary":"all fixed"}`},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: manifestSummary, manifest: "failed", wantSteering: true},
		},
		{
			name: "a follow-up that deletes the manifest file and prints a passed block never raises it",
			turns: []verdictScriptTurn{
				{manifest: failedManifest, text: "Stopping here."},
				{removeManifest: true, text: `Intended manifest: {"schemaVersion":1,"verdict":"passed","summary":"all fixed"}`},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: manifestSummary, manifest: "failed", wantSteering: true},
		},
		{
			name: "a printed passed block never raises an earlier turn's anchored failed marker",
			turns: []verdictScriptTurn{
				{text: "Round two is missing.\nWORK_RESULT: failed"},
				{text: `> Intended manifest: {"schemaVersion":1,"verdict":"passed","summary":"recalled from an old run"}`},
			},
			want: verdictWant{status: "completed", workResult: "failed", wantSteering: true},
		},
		{
			// A verdict the runner took from a printed block is the
			// tool-restricted stage's backstop, not a filed verdict: a
			// later turn's anchored passed marker raises it like any
			// marker-held verdict, and the printed block is dropped so
			// its verdict is never posted.
			name: "a later anchored passed marker raises a verdict taken from a printed block",
			turns: []verdictScriptTurn{
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"failed","summary":"regression reproduces"}`},
				{text: "Re-ran against the fixed tree; all green.\nWORK_RESULT:passed"},
			},
			want: verdictWant{status: "completed", workResult: "passed", summary: "Re-ran against the fixed tree; all green.\nWORK_RESULT:passed", wantSteering: true},
		},
		{
			// The printed tier still cannot raise: when the follow-up
			// prints its own passed block alongside the raising marker,
			// the block is ignored and the marker governs.
			name: "a follow-up printed block is ignored while its own marker raises a printed verdict",
			turns: []verdictScriptTurn{
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"failed","summary":"regression reproduces"}`},
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"passed","summary":"optimistic"}` + "\nRe-ran against the fixed tree; all green.\nWORK_RESULT:passed"},
			},
			want: verdictWant{status: "completed", workResult: "passed", summary: `Intended manifest: {"schemaVersion":1,"verdict":"passed","summary":"optimistic"}` + "\nRe-ran against the fixed tree; all green.\nWORK_RESULT:passed", wantSteering: true},
		},
		{
			// A printed verdict yields in either direction: a stale
			// printed passed block gives way to the follow-up's anchored
			// failed marker, like a filed passed manifest would.
			name: "a follow-up anchored failed marker lowers a verdict taken from a printed block",
			turns: []verdictScriptTurn{
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"passed","summary":"all green"}`},
				{text: "The rebase broke the build.\nWORK_RESULT: failed"},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: "The rebase broke the build.\nWORK_RESULT: failed", wantSteering: true},
		},
		{
			// Without a follow-up verdict of its own, a printed stale
			// verdict still speaks for the turn: it is folded again and
			// posted, beating the follow-up's bare terminal prose.
			name: "a printed verdict with no follow-up verdict is folded again",
			turns: []verdictScriptTurn{
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"failed","summary":"regression reproduces"}`},
				{text: followUpPR},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: "regression reproduces", pr: followUpPR, manifest: "failed", wantSteering: true},
		},
		{
			// A stale printed verdict is re-folded on a same-verdict
			// follow-up marker, keeping its summary over the terminal prose.
			name: "a same-verdict follow-up marker keeps the stale printed verdict and its summary",
			turns: []verdictScriptTurn{
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"failed","summary":"regression reproduces"}`},
				{text: followUpPR + "\nWORK_RESULT: failed"},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: "regression reproduces", pr: followUpPR, manifest: "failed", wantSteering: true},
		},
		{
			// A printed block may lower a printed stale verdict: the
			// never-raise guard bars only raising, whatever the stale source.
			name: "a printed failed block lowers a stale printed passed verdict",
			turns: []verdictScriptTurn{
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"passed","summary":"all green"}`},
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"failed","summary":"tests red after rebase"}`},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: "tests red after rebase", manifest: "failed", wantSteering: true},
		},
		{
			// A rewritten file still beats a printed stale verdict: the
			// file tier is the agent's latest structured word either way.
			name: "a rewritten manifest file supersedes a stale printed verdict",
			turns: []verdictScriptTurn{
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"failed","summary":"regression reproduces"}`},
				{manifest: passedManifest, text: "Re-checked; all green."},
			},
			want: verdictWant{status: "completed", workResult: "passed", summary: "all done", manifest: "passed", wantSteering: true},
		},
		{
			name: "a printed passed block never raises the same turn's own anchored failed marker",
			turns: []verdictScriptTurn{
				{text: "Work in progress."},
				{text: "Intended manifest: {\"schemaVersion\":1,\"verdict\":\"passed\",\"summary\":\"optimistic\"}\nWORK_RESULT: failed"},
			},
			want: verdictWant{status: "completed", workResult: "failed", wantSteering: true, continued: 1},
		},
		{
			name: "a printed passed block never raises the same turn's own blocked marker",
			turns: []verdictScriptTurn{
				{text: "Work in progress."},
				{text: "Intended manifest: {\"schemaVersion\":1,\"verdict\":\"passed\",\"summary\":\"optimistic\"}\nWORK_RESULT: blocked\nAGENT_BLOCKED: need the staging credentials"},
			},
			want: verdictWant{status: "failed", failureMode: FailureAgentBlocked, errContains: "need the staging credentials", continued: 1},
		},
		{
			name: "a printed block sets the verdict when none exists yet",
			turns: []verdictScriptTurn{
				{text: "Work in progress."},
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"passed","summary":"all green"}`},
			},
			want: verdictWant{status: "completed", workResult: "passed", summary: "all green", manifest: "passed", wantSteering: true, continued: 1},
		},
		{
			name: "a blocked follow-up keeps the AGENT_BLOCKED reason that follows its WORK_RESULT line",
			turns: []verdictScriptTurn{
				{text: "Work in progress."},
				{text: "WORK_RESULT: blocked\nAGENT_BLOCKED: need a product decision on the migration"},
			},
			want: verdictWant{status: "failed", failureMode: FailureAgentBlocked, errContains: "need a product decision on the migration", continued: 1},
		},
		{
			name: "a printed inline manifest may lower a manifest file",
			turns: []verdictScriptTurn{
				{manifest: passedManifest, text: "All done."},
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"failed","summary":"tests red after rebase"}`},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: "tests red after rebase", manifest: "failed", wantSteering: true},
		},
		{
			name: "same-verdict follow-up marker keeps the stale manifest and its summary",
			turns: []verdictScriptTurn{
				{manifest: failedManifest, text: "Stopping here."},
				{text: followUpPR + "\nWORK_RESULT: failed"},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: manifestSummary, pr: followUpPR, manifest: "failed", wantSteering: true},
		},
		{
			name: "no manifest: a failed marker quoted in prose is not a verdict",
			turns: []verdictScriptTurn{
				{text: "Work in progress."},
				{text: "The last run reported WORK_RESULT: failed, so I re-ran it. " + followUpPR},
			},
			want: verdictWant{status: "completed", pr: followUpPR, continued: 1},
		},
		{
			name: "identical-content rewrite during the follow-up counts as the follow-up's manifest",
			turns: []verdictScriptTurn{
				{manifest: passedManifest, text: "All done."},
				{manifest: passedManifest, laterMtime: true, text: "Re-confirmed.\nWORK_RESULT:failed"},
			},
			want: verdictWant{status: "completed", workResult: "passed", summary: "all done", manifest: "passed", wantSteering: true},
		},
		{
			name: "rewritten manifest beats the follow-up's own marker",
			turns: []verdictScriptTurn{
				{manifest: passedManifest, text: "All done."},
				{manifest: failedManifest, text: "WORK_RESULT:passed"},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: manifestSummary, manifest: "failed", wantSteering: true},
		},
		{
			name: "inline manifest in the follow-up's final message is read",
			turns: []verdictScriptTurn{
				{text: "Work in progress."},
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"failed","summary":"inline says failed"}`},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: "inline says failed", manifest: "failed", wantSteering: true, continued: 1},
		},
		{
			name: "blocked manifest written during the follow-up takes the blocked fork",
			turns: []verdictScriptTurn{
				{text: "Work in progress."},
				{manifest: `{"schemaVersion":1,"verdict":"blocked","blockedReason":"need a product decision"}`, text: "Need a decision."},
			},
			want: verdictWant{status: "failed", failureMode: FailureAgentBlocked, manifest: "blocked", continued: 1},
		},
		{
			name: "blocked manifest never relabels a follow-up provider crash",
			turns: []verdictScriptTurn{
				{text: "Work in progress."},
				{manifest: `{"schemaVersion":1,"verdict":"blocked","blockedReason":"need a decision"}`, crash: true},
			},
			want: verdictWant{status: "failed", failureMode: FailureProviderError, manifest: "blocked", continued: 1},
		},
		{
			name: "passed manifest never clears a follow-up provider crash",
			turns: []verdictScriptTurn{
				{text: "Work in progress."},
				{manifest: `{"schemaVersion":1,"verdict":"passed","summary":"all good","pullRequestUrl":"` + followUpPR + `"}`, crash: true},
			},
			want: verdictWant{status: "failed", failureMode: FailureProviderError, workResult: "passed", manifest: "passed", continued: 1},
		},
		{
			name: "no manifest keeps the follow-up's terminal text",
			turns: []verdictScriptTurn{
				{text: "Work in progress."},
				{text: followUpPR},
			},
			want: verdictWant{status: "completed", summary: followUpPR, pr: followUpPR, continued: 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runScripted(t, "development", false, "", tc.turns...)
			assertVerdict(t, res, tc.want)
		})
	}
}

// TestRun_TurnVerdictAcrossMemoryInjectFollowUp pins the same resolution for a
// runtime memory-inject follow-up turn on result-sensitive work, where the
// verdict drives the issue transition. Steering is off so the memory inject is
// the only follow-up turn.
func TestRun_TurnVerdictAcrossMemoryInjectFollowUp(t *testing.T) {
	cases := []struct {
		name  string
		turns []verdictScriptTurn
		want  verdictWant
	}{
		{
			name: "manifest rewritten during the memory-inject follow-up is read",
			turns: []verdictScriptTurn{
				{manifest: passedManifest, text: "All checks pass."},
				{manifest: failedManifest, text: "Re-checked with the recalled context."},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: manifestSummary, manifest: "failed"},
		},
		{
			name: "stale failed manifest is never upgraded by a memory-inject follow-up passed marker",
			turns: []verdictScriptTurn{
				{manifest: failedManifest, text: "The regression reproduces."},
				{text: "Looked again with the recalled context.\nWORK_RESULT:passed"},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: manifestSummary, manifest: "failed"},
		},
		{
			// The issue's scenario: a tool-restricted stage printed its
			// failed verdict, and the passing re-check after the
			// memory-inject follow-up raises it via its anchored marker.
			// A printed verdict is the backstop, not a filed one.
			name: "a memory-inject follow-up passed marker raises a verdict taken from a printed block",
			turns: []verdictScriptTurn{
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"failed","summary":"regression reproduces"}`},
				{text: "Looked again with the recalled context; all green.\nWORK_RESULT:passed"},
			},
			want: verdictWant{status: "completed", workResult: "passed", summary: "Looked again with the recalled context; all green.\nWORK_RESULT:passed"},
		},
		{
			// A printed stale verdict with no follow-up verdict still
			// speaks for the turn through the memory-inject follow-up.
			name: "a printed verdict with no memory-inject verdict is folded again",
			turns: []verdictScriptTurn{
				{text: `Intended manifest: {"schemaVersion":1,"verdict":"failed","summary":"regression reproduces"}`},
				{text: "Checked the recalled context; nothing changes."},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: "regression reproduces", manifest: "failed"},
		},
		{
			name: "no manifest: a passed marker quoted in the memory-inject follow-up never upgrades the anchored failed verdict",
			turns: []verdictScriptTurn{
				{text: "The regression reproduces.\nWORK_RESULT:failed"},
				{text: "The recalled note says WORK_RESULT: passed only after the fix lands; it has not."},
			},
			want: verdictWant{status: "completed", workResult: "failed"},
		},
		{
			name: "no manifest: an AGENT_BLOCKED follow-up overrides the first turn's passed and takes the blocked fork",
			turns: []verdictScriptTurn{
				{text: "All checks pass.\nWORK_RESULT: passed"},
				{text: "The recalled note changes the picture.\nAGENT_BLOCKED: need access to the staging data"},
			},
			want: verdictWant{status: "failed", failureMode: FailureAgentBlocked},
		},
		{
			name: "no manifest: the latest turn's anchored marker overrides an earlier turn's",
			turns: []verdictScriptTurn{
				{text: "The regression reproduces.\nWORK_RESULT: failed"},
				{text: "The recalled fix is already on main; re-ran and it is green.\nWORK_RESULT: passed"},
			},
			want: verdictWant{status: "completed", workResult: "passed"},
		},
		{
			name: "stale passed manifest never upgrades the memory-inject follow-up's failed verdict",
			turns: []verdictScriptTurn{
				{manifest: passedManifest, text: "All checks pass."},
				{text: "The recalled regression reproduces.\nWORK_RESULT:failed"},
			},
			want: verdictWant{status: "completed", workResult: "failed", summary: "The recalled regression reproduces.\nWORK_RESULT:failed"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runScripted(t, "qa", true, "recall: a regression in this area last week", tc.turns...)
			assertVerdict(t, res, tc.want)
		})
	}
}

// TestFoldTurnManifest_NeverClearsRunnerFailure pins that folding an agent
// manifest leaves every runner-observed failure field untouched, whatever the
// manifest's verdict.
func TestFoldTurnManifest_NeverClearsRunnerFailure(t *testing.T) {
	for _, verdict := range []string{"passed", "failed", "blocked"} {
		t.Run(verdict, func(t *testing.T) {
			res := &Result{}
			res.Status, res.FailureMode, res.Error = "failed", FailureProviderError, "provider crashed"
			obs := &streamObservation{}
			foldTurnManifest(&TurnManifest{SchemaVersion: 1, Verdict: verdict, Summary: "agent says " + verdict}, res, obs)
			if res.Status != "failed" || res.FailureMode != FailureProviderError || res.Error != "provider crashed" {
				t.Fatalf("fold changed the runner-recorded failure: Status=%q FailureMode=%q Error=%q", res.Status, res.FailureMode, res.Error)
			}
		})
	}
}

// newFollowUpRunner builds a Runner with tail steering enabled around the
// supplied provider. Backstop and post-session stay off so the tests observe
// exactly the manifest / follow-up interaction.
// newFollowUpRunner builds the runner through New, so the Options each test
// sets through configure are threaded exactly as a caller's would be.
func newFollowUpRunner(t *testing.T, platformURL string, client *http.Client, p agent.Provider, configure func(*Options)) *Runner {
	t.Helper()
	wtm, err := worktree.NewManager(worktree.Options{ParentDir: t.TempDir()})
	if err != nil {
		t.Fatalf("worktree.NewManager: %v", err)
	}
	poster, err := result.NewPoster(result.Options{
		PlatformURL: platformURL,
		WorkerID:    "worker-1",
		AuthToken:   "tok",
		HTTPClient:  client,
		BaseDelay:   1,
	})
	if err != nil {
		t.Fatalf("result.NewPoster: %v", err)
	}
	reg := NewRegistry()
	if err := reg.Register(p); err != nil {
		t.Fatalf("Register: %v", err)
	}
	opts := Options{
		Registry:               reg,
		WorktreeManager:        wtm,
		Poster:                 poster,
		HTTPClient:             client,
		SkipBackstop:           true,
		SkipPostSession:        true,
		PreserveWorktreeAlways: true,
	}
	if configure != nil {
		configure(&opts)
	}
	r, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return r
}

// TestStampManifest_DetectsEveryRewrite pins the follow-up rewrite detector:
// an untouched file keeps its stamp, while new content, a same-size edit, an
// identical-content rewrite (mtime only) and a deletion each change it.
func TestStampManifest_DetectsEveryRewrite(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, state.AgentDirName)
	if err := os.MkdirAll(agentDir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(agentDir, ManifestFileName)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	write := func(body string, mtime time.Time) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
	}

	if got := stampManifest(dir); got.exists {
		t.Fatalf("absent manifest stamped as existing: %+v", got)
	}
	write(passedManifest, base)
	before := stampManifest(dir)
	if !before.exists {
		t.Fatal("written manifest stamped as absent")
	}
	if again := stampManifest(dir); again != before {
		t.Fatal("untouched manifest changed its stamp")
	}

	cases := []struct {
		name   string
		mutate func()
	}{
		{"identical content rewritten later", func() { write(passedManifest, base.Add(time.Second)) }},
		{"same size, different bytes, same mtime", func() {
			write(`{"schemaVersion":1,"verdict":"passed","summary":"all dune"}`, base)
		}},
		{"different content", func() { write(failedManifest, base) }},
		{"deleted", func() {
			if err := os.Remove(path); err != nil {
				t.Fatalf("remove: %v", err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			write(passedManifest, base)
			if got := stampManifest(dir); got != before {
				t.Fatal("reset did not restore the original stamp")
			}
			tc.mutate()
			if got := stampManifest(dir); got == before {
				t.Fatalf("stamp unchanged after %s", tc.name)
			}
		})
	}
}

// TestScanVerdict pins the single marker rule: line-anchored, FIRST marker
// wins within one message, blocked is a first-class verdict (either spelling),
// ASCII-only case folding, and a word boundary after the keyword and verdict.
func TestScanVerdict(t *testing.T) {
	cases := []struct {
		text, verdict, reason string
	}{
		{"WORK_RESULT:failed", "failed", ""},
		{"done\n  WORK_RESULT: passed", "passed", ""},
		{"done\n<!-- WORK_RESULT:blocked -->", "blocked", ""},
		{"WORK_RESULT passed", "passed", ""},
		{"WORK_RESULT: unknown", "unknown", ""},
		{"AGENT_BLOCKED: need a decision", "blocked", "need a decision"},
		{"first\nWORK_RESULT:passed\nthen\nWORK_RESULT:failed", "passed", ""},
		{"AGENT_BLOCKED: stuck\nWORK_RESULT: passed", "blocked", "stuck"},
		{"WORK_RESULT: PASSED", "passed", ""},
		{"agent_blocked: lower-case keyword", "blocked", "lower-case keyword"},
		{"I am not claiming WORK_RESULT: passed yet", "", ""},
		{"could not open the PR. WORK_RESULT:failed", "", ""},
		{"WORK_RESULT:\nfailed", "", ""},
		{"WORK_RESULT: paſſed", "", ""},
		{"WORK_RESULT: failedx", "", ""},
		{"AGENT_BLOCKED_REASON: no", "", ""},
		// Blocked in the prompts' own order keeps the AGENT_BLOCKED reason.
		{"WORK_RESULT:blocked\nAGENT_BLOCKED: spec is ambiguous", "blocked", "spec is ambiguous"},
		{"<!-- WORK_RESULT: blocked -->\n<!-- AGENT_BLOCKED: no repo access -->", "blocked", "no repo access"},
		// AGENT_BLOCKED requires the colon, as the downstream reader does.
		{"AGENT_BLOCKED", "", ""},
		{"AGENT_BLOCKED.", "", ""},
		{"AGENT_BLOCKED is the decline marker; I am not blocked.", "", ""},
		// The first anchored marker wins whatever its value.
		{"WORK_RESULT: unknown\nWORK_RESULT: passed", "unknown", ""},
		// `passedly` is no marker (word boundary), so `failed` is the first
		// one. The downstream reader reads `passed` here until it adopts the
		// same word boundary (paired downstream change).
		{"WORK_RESULT: passedly\nWORK_RESULT: failed", "failed", ""},
	}
	for _, tc := range cases {
		verdict, reason := scanVerdict(tc.text)
		if verdict != tc.verdict || reason != tc.reason {
			t.Errorf("scanVerdict(%q) = (%q, %q); want (%q, %q)", tc.text, verdict, reason, tc.verdict, tc.reason)
		}
	}
}

// TestScanReviewVerdict pins the structured review-outcome marker rule:
// line-anchored, FIRST marker wins, ASCII-only case folding with canonical
// upper-case output, and a word boundary after the value.
func TestScanReviewVerdict(t *testing.T) {
	cases := []struct {
		text, want string
	}{
		{"REVIEW_VERDICT: APPROVE", "APPROVE"},
		{"done\n  REVIEW_VERDICT: approve_with_followups", "APPROVE_WITH_FOLLOWUPS"},
		{"done\n<!-- REVIEW_VERDICT: request_changes -->", "REQUEST_CHANGES"},
		{"REVIEW_VERDICT approve", "APPROVE"},
		{"first\nREVIEW_VERDICT:APPROVE\nthen\nREVIEW_VERDICT:REQUEST_CHANGES", "APPROVE"},
		{"I am not claiming REVIEW_VERDICT: APPROVE yet", ""},
		{"could not finish. REVIEW_VERDICT:APPROVE", ""},
		{"REVIEW_VERDICT:\nAPPROVE", ""},
		{"REVIEW_VERDICT: APPROVED", ""},
		{"REVIEW_VERDICT: approve_with_followupss", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := scanReviewVerdict(tc.text); got != tc.want {
			t.Errorf("scanReviewVerdict(%q) = %q; want %q", tc.text, got, tc.want)
		}
	}
}

// TestRun_PrintedManifestNeverRaisesTheSameTurnsMarker pins the never-raise
// rule on the FIRST turn (step 10·M): a printed `Intended manifest` block
// cannot raise the turn's own anchored marker verdict, but sets the verdict
// when the turn carries no marker.
func TestRun_PrintedManifestNeverRaisesTheSameTurnsMarker(t *testing.T) {
	cases := []struct {
		name string
		text string
		want verdictWant
	}{
		{
			name: "printed passed block with an anchored failed marker stays failed",
			text: "Intended manifest: {\"schemaVersion\":1,\"verdict\":\"passed\",\"summary\":\"optimistic\"}\nWORK_RESULT: failed",
			want: verdictWant{status: "completed", workResult: "failed"},
		},
		{
			name: "printed failed block with an anchored passed marker lowers to failed",
			text: "Intended manifest: {\"schemaVersion\":1,\"verdict\":\"failed\",\"summary\":\"regression reproduces\"}\nWORK_RESULT: passed",
			want: verdictWant{status: "completed", workResult: "failed", summary: "regression reproduces", manifest: "failed"},
		},
		{
			name: "printed block without a marker sets the verdict",
			text: `Intended manifest: {"schemaVersion":1,"verdict":"passed","summary":"all green"}`,
			want: verdictWant{status: "completed", workResult: "passed", summary: "all green", manifest: "passed"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runScripted(t, "qa", true, "", verdictScriptTurn{text: tc.text})
			assertVerdict(t, res, tc.want)
		})
	}
}

// The continued fetch and isolated head probe read the session's numbered
// config. Give them the same local mirror that githubRepositoryFixture sets for clone.
func continuedMirrorEnv(bare, repository string) map[string]string {
	return map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "url." + bare + ".insteadOf", "GIT_CONFIG_VALUE_0": repository}
}
