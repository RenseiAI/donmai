// Package clijsonl is the shared CLI-JSONL execution driver extracted
// from the Claude Code provider. It owns the subprocess spawn machinery
// (SpawnBinary), the agent.Handle implementation (Handle), the
// stream-json JSONL decoder (mapLine), and the per-session MCP config
// tmpfile serializer (WriteMCPConfig).
//
// Both the claude and amp harnesses build on this driver: their CLIs
// emit Claude Code-compatible JSONL, so they share the Handle + decoder
// and supply only their own argv. Extracting the driver here removes the
// old amp→claude cross-harness import; neither harness now imports the
// other.
package clijsonl

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/agent"
	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
)

// ErrInjectInFlight is returned by Handle.Inject when a previous Inject
// has spawned a `claude --resume` subprocess that has not yet exited.
// The provider serializes inject calls (one --resume subprocess at a
// time) to keep the event stream in causal order — the legacy TS
// provider's in-process SDK injection had the same constraint via the
// underlying message queue. Callers that need to chain multiple
// injects should consume events from Events() until they observe a
// terminal ResultEvent for the previous inject before calling again.
var ErrInjectInFlight = errors.New("provider/claude: Inject already in flight; wait for previous --resume subprocess to exit")

// ErrSessionNotReady is returned by Handle.Inject when called before
// the parent subprocess has emitted its system.init event (which
// carries the session id required for `claude --resume <id>`).
// Callers should consume events from Events() until they observe an
// agent.InitEvent before calling Inject. In typical runner usage this
// race is impossible — the runner reads events synchronously and only
// dispatches inject in response to a downstream signal — but the API
// contract documents the failure mode explicitly.
var ErrSessionNotReady = errors.New("provider/claude: session id not yet captured; wait for InitEvent before calling Inject")

// stopGracePeriod is the deadline between SIGTERM and SIGKILL when
// Stop is called or ctx is cancelled. Mirrors the legacy SDK's
// abortController behavior (5s grace).
const stopGracePeriod = 5 * time.Second

// eventBufferSize is the buffered capacity of the events channel.
// Sized to absorb a burst of fan-out events (one assistant line can
// produce many text + tool_use events) without backpressuring the
// stdout reader. The runner is expected to drain promptly.
const eventBufferSize = 64

// stderrBufferSize caps how many bytes of stderr we retain for
// post-mortem diagnostics on unexpected exits. Matches the legacy
// SDK's 2000-byte stderr-tail bound (claude-provider.ts).
const stderrBufferSize = 8 * 1024

// Handle is the agent.Handle implementation backed by a `claude`
// subprocess (the parent), with optional follow-up `claude --resume`
// subprocesses spawned by Inject() for between-turn user-message
// injection.
//
// Lifecycle:
//
//  1. spawn() creates the parent cmd, sets stdin/stdout/stderr pipes,
//     and launches the stdout-reading goroutine.
//  2. Events() returns a channel that goroutine — and any subsequent
//     Inject() resume goroutine — writes to via sendEvent.
//  3. The parent goroutine drains stdout, mapping each line to events,
//     posts them on the channel, and exits on EOF or scan error. It
//     does NOT close the channel: Inject() may follow up with another
//     subprocess whose events must reach the same consumer.
//  4. Inject(text) spawns `claude --resume <session-id> -p <text>`,
//     forwards its JSONL stream onto the same channel via sendEvent,
//     and blocks until that subprocess exits. Inject calls are
//     serialized (one --resume subprocess at a time); see
//     ErrInjectInFlight.
//  5. Stop() (or ctx cancellation) signals shutdown to all goroutines,
//     SIGTERMs the parent process group, awaits termination, removes
//     the MCP tmpfile, and finally closes the events channel exactly
//     once.
type Handle struct {
	binary        string
	mcpConfigPath string
	// cwd is the working directory the parent claude subprocess was
	// spawned in (spec.Cwd). Inject's --resume subprocess MUST run in
	// the same cwd: claude segments its conversation storage by project
	// (cwd-based), so a `claude --resume <id>` from a different cwd
	// surfaces "No conversation found with session ID: <id>" and exits
	// non-zero. A live e2e run surfaced this — captured
	// via the inject stderr ring buffer added in PR #76.
	cwd string
	// env is the fully composed, runner-control-free environment used by the
	// parent process. Inject reuses the same snapshot for every resume child so
	// it cannot fall back to the host's unsanitized inherited environment.
	env []string
	// resumeExtraArgs are harness-supplied argv fragments prepended to every
	// --resume invocation by Inject. The claude harness uses them to carry
	// its routing pin (--settings {"env": ...}), whose CLI layer sits
	// above a repo-local settings file that could otherwise redirect the
	// session bearer on follow-up turns. Empty for harnesses without one.
	resumeExtraArgs []string
	cmd             *exec.Cmd
	events          chan agent.Event
	logger          *slog.Logger

	stdoutPipe io.ReadCloser
	stderrPipe io.ReadCloser
	stderrBuf  *boundedBuffer

	// sessionID is captured from the first InitEvent and read
	// concurrently by SessionID(). Use atomic.Pointer to keep reads
	// lock-free.
	sessionID atomic.Pointer[string]

	// stopped guards Stop() against double-cancel.
	stopOnce sync.Once
	stopErr  error

	// injectInFlight serializes Inject() calls. CAS-flipped to true for
	// the duration of an inject — the --resume subprocess must finish
	// before another inject is allowed so events stay in causal order
	// on the shared parent channel. See ErrInjectInFlight.
	injectInFlight atomic.Bool

	// shutdown is closed by Stop() (and by ctx cancellation handling)
	// to unblock any goroutine that is currently sending to the events
	// channel. Producers select on shutdown vs the channel send so
	// they bail out cleanly when Stop races with a slow consumer.
	shutdown chan struct{}

	// eventsClosed guards closeEvents against double-close. Set to
	// true under eventsMu before close(events) runs.
	eventsClosed atomic.Bool

	// eventsMu serializes sendEvent / closeEvents access to the events
	// channel. RLock held while sending; Lock held while closing.
	// Producers are short-lived (one channel send each) so contention
	// is negligible. The matching shutdown signal in sendEvent makes a
	// stuck send observable.
	eventsMu sync.RWMutex

	// done is closed after the parent reader goroutine exits and
	// cmd.Wait returns, signalling Stop() that the parent subprocess
	// has terminated.
	done chan struct{}

	// waitErr holds the cmd.Wait error (kept for diagnostics; not
	// returned directly).
	waitErr atomic.Pointer[error]

	// parentTerminal is set to true once the parent subprocess emits a
	// terminal ResultEvent. Used by readStdout to suppress the
	// "spawn_no_result" synthetic when the parent finished cleanly.
	parentTerminal atomic.Bool

	// mapper is the stateful stream-json line mapper that pairs native
	// delegation tool calls with their results to emit the typed
	// sub-agent lifecycle alongside the plain tool events.
	mapper LineMapper

	// cleanups run once at Stop (AddCleanup); cleanupDone records that
	// they have, so a late registration runs at once.
	cleanupMu   sync.Mutex
	cleanups    []func() error
	cleanupDone bool
}

// sendEvent multiplexes one event onto the public events channel.
// Safe for concurrent use across the parent reader goroutine and any
// Inject-spawned resume reader goroutine. Drops the event silently
// when the channel has already been closed by Stop() — the consumer
// has signalled disinterest, so the right thing is to drop rather
// than panic on send-to-closed-channel.
func (h *Handle) sendEvent(ev agent.Event) {
	h.eventsMu.RLock()
	defer h.eventsMu.RUnlock()
	if h.eventsClosed.Load() {
		return
	}
	select {
	case h.events <- ev:
	case <-h.shutdown:
		// Stop is in progress; drop rather than block on a slow
		// consumer that will never drain.
	}
}

// closeEvents closes the events channel exactly once, setting the
// guard flag first so concurrent sendEvent callers see it. Idempotent.
func (h *Handle) closeEvents() {
	h.eventsMu.Lock()
	defer h.eventsMu.Unlock()
	if h.eventsClosed.Load() {
		return
	}
	h.eventsClosed.Store(true)
	close(h.events)
}

// SpawnBinary is the exported entry point for harnesses that share the
// Claude Code JSONL execution machinery but supply a different binary
// and their own pre-built argv.
//
// The claude provider uses it for its native CLI; amp uses it because
// amp's --stream-json mode emits Claude Code-compatible JSONL, so the
// same Handle + JSONL mapper work with the `amp` binary — only the argv
// differs (amp uses -x --stream-json instead of
// -p --output-format stream-json --verbose).
//
// Parameters:
//   - ctx: cancellation context for the subprocess lifetime.
//   - binary: absolute path to the CLI executable (pre-validated by the
//     caller via exec.LookPath).
//   - argv: the pre-built argument slice (NOT including the binary
//     itself). The caller is responsible for all flag translation.
//   - stdinPrompt: text written to the subprocess's stdin before close.
//   - mcpConfigPath: absolute path to an MCP config tmpfile written by
//     the caller, or "" if no MCP servers are configured. The Handle's
//     Stop() method removes this file.
//   - resumeExtraArgs: harness-supplied argv fragments prepended to every
//     Inject --resume invocation (for example a routing pin the CLI
//     resolves above repo-local settings). Nil when the harness has none.
//   - cwd: working directory for the subprocess; sets cmd.Dir when
//     non-empty.
//   - env: spec.Env passed to composeEnv (merged onto os.Environ()).
//   - onProcessSpawned: optional PID callback fired after cmd.Start().
//
// On any pre-spawn failure (pipe creation, exec start) the function
// returns an error wrapping agent.ErrSpawnFailed.
func SpawnBinary(
	ctx context.Context,
	binary string,
	argv []string,
	stdinPrompt string,
	mcpConfigPath string,
	resumeExtraArgs []string,
	cwd string,
	env map[string]string,
	onProcessSpawned func(pid int),
) (*Handle, error) {
	return spawnRaw(ctx, binary, argv, stdinPrompt, mcpConfigPath, resumeExtraArgs, cwd, env, onProcessSpawned, "", "")
}

// SpawnBinaryWithOwnedSessionID is SpawnBinary for a harness that owns its
// resume token at launch (a minted `--session-id` on a fresh spawn, the
// resumed id on a restore). The owned id is seeded into the Handle BEFORE
// the reader goroutines start, so SessionID() is the resume token from the
// moment spawn returns — not from the first InitEvent. The CLI echoes the
// same id on its init line, which the reader captures as confirmation (a
// no-op store of the identical value).
//
// An empty ownedSessionID keeps the historical behavior exactly: the
// session id stays empty until the first InitEvent arrives.
//
// unsetEnv names variables the child must not see from ANY layer: they are
// removed after the parent and spec layers merge, so neither an inherited
// copy (including one a supervisor declared injected) nor a spec copy
// survives. The composed env is reused verbatim for every Inject --resume,
// so the removal holds across turns. Names only; no values.
func SpawnBinaryWithOwnedSessionID(
	ctx context.Context,
	binary string,
	argv []string,
	stdinPrompt string,
	mcpConfigPath string,
	resumeExtraArgs []string,
	cwd string,
	env map[string]string,
	onProcessSpawned func(pid int),
	ownedSessionID string,
	unsetEnv ...string,
) (*Handle, error) {
	return spawnRaw(ctx, binary, argv, stdinPrompt, mcpConfigPath, resumeExtraArgs, cwd, env, onProcessSpawned, ownedSessionID, "", unsetEnv...)
}

// SpawnBinaryWithRequestedSpeed is SpawnBinaryWithOwnedSessionID for a
// session that asked the CLI for a service speed: requestedSpeed (for
// example "fast") is seeded into the line mapper BEFORE the reader
// goroutines start, so every result line — the first turn's included, however
// fast it arrives — is preceded by an effective-settings echo of the speed
// the API served (LineMapper.RecordRequestedSpeed). An empty requestedSpeed
// is exactly SpawnBinaryWithOwnedSessionID.
func SpawnBinaryWithRequestedSpeed(
	ctx context.Context,
	binary string,
	argv []string,
	stdinPrompt string,
	mcpConfigPath string,
	resumeExtraArgs []string,
	cwd string,
	env map[string]string,
	onProcessSpawned func(pid int),
	ownedSessionID string,
	requestedSpeed string,
	unsetEnv ...string,
) (*Handle, error) {
	return spawnRaw(ctx, binary, argv, stdinPrompt, mcpConfigPath, resumeExtraArgs, cwd, env, onProcessSpawned, ownedSessionID, requestedSpeed, unsetEnv...)
}

// spawnRaw is the low-level subprocess spawn shared by the claude
// Provider (via SpawnBinary) and the amp provider. It
// creates the exec.Command, wires up stdin/stdout/stderr pipes, starts
// the subprocess, and returns a fully-wired Handle whose stdout reader
// goroutine decodes Claude Code-compatible JSONL.
//
// On any failure prior to the subprocess being started, spawnRaw cleans
// up mcpConfigPath and returns an error wrapping agent.ErrSpawnFailed.
func spawnRaw(
	ctx context.Context,
	binary string,
	argv []string,
	stdinPrompt string,
	mcpConfigPath string,
	resumeExtraArgs []string,
	cwd string,
	env map[string]string,
	onProcessSpawned func(pid int),
	ownedSessionID string,
	requestedSpeed string,
	unsetEnv ...string,
) (*Handle, error) {
	// nolint:gosec // binary is resolved at provider construction
	// from exec.LookPath; argv values come from a typed agent.Spec
	// and a closed set of CLI flags. The shell-out target is the
	// trusted binary (claude or amp).
	cmd := exec.CommandContext(ctx, binary, argv...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	childEnv := composeEnv(os.Environ(), env, unsetEnv...)
	cmd.Env = childEnv
	// Place the child in its own process group so we can signal the
	// whole group atomically (the binary may fork shell helpers;
	// sending SIGTERM to the leader alone leaves stdout-inheriting
	// orphans that keep the pipe open).
	configureProcessGroup(cmd)
	// Override exec.CommandContext's default leader-only kill with
	// a process-group SIGKILL on ctx cancellation. Without this,
	// the leader dies but stdout-inheriting forks keep the events
	// reader blocked.
	cmd.Cancel = func() error {
		signalProcessGroup(cmd, syscall.SIGKILL)
		return nil
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = removeMCPConfig(mcpConfigPath)
		return nil, fmt.Errorf("%w: stdin pipe: %v", agent.ErrSpawnFailed, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = removeMCPConfig(mcpConfigPath)
		_ = stdin.Close()
		return nil, fmt.Errorf("%w: stdout pipe: %v", agent.ErrSpawnFailed, err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = removeMCPConfig(mcpConfigPath)
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("%w: stderr pipe: %v", agent.ErrSpawnFailed, err)
	}

	if err := cmd.Start(); err != nil {
		_ = removeMCPConfig(mcpConfigPath)
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, fmt.Errorf("%w: cmd start: %v", agent.ErrSpawnFailed, err)
	}

	if onProcessSpawned != nil && cmd.Process != nil {
		onProcessSpawned(cmd.Process.Pid)
	}

	stderrBuf := newBoundedBuffer(stderrBufferSize)

	// Seed the harness-owned resume token before any goroutine starts:
	// SessionID() is valid from spawn return, and the CLI's own init
	// line re-stores the identical value as confirmation.
	var owned *string
	if ownedSessionID != "" {
		owned = &ownedSessionID
	}

	h := &Handle{
		binary:          binary,
		mcpConfigPath:   mcpConfigPath,
		cwd:             cwd,
		env:             append([]string(nil), childEnv...),
		resumeExtraArgs: append([]string(nil), resumeExtraArgs...),
		cmd:             cmd,
		events:          make(chan agent.Event, eventBufferSize),
		logger:          slog.With("provider", "claude", "pid", cmd.Process.Pid),
		stdoutPipe:      stdout,
		stderrPipe:      stderr,
		stderrBuf:       stderrBuf,
		shutdown:        make(chan struct{}),
		done:            make(chan struct{}),
	}
	if owned != nil {
		h.sessionID.Store(owned)
	}
	// Seed the requested speed before the stdout reader starts: a result
	// line mapped first would otherwise lose its served-speed echo.
	h.mapper.RecordRequestedSpeed(requestedSpeed)

	// Launch the prompt-writer in a goroutine. The CLI consumes the
	// prompt then waits for stdin EOF before producing the result
	// line, so we close stdin once the prompt is written.
	go writePromptStdin(stdin, stdinPrompt, h.logger)

	// Launch the stderr drainer.
	go drainStderr(stderr, stderrBuf, h.logger)

	// Launch the stdout reader.
	go h.readStdout()

	// Watch the spawn ctx: when it's cancelled, the subprocess is
	// already being killed by exec.CommandContext. We additionally
	// trigger a soft shutdown so the events channel closes — between-
	// turn injection (Inject) is no longer meaningful when the parent
	// session has been cancelled. The goroutine owns the Handle
	// lifetime; the spawn ctx is the right cancellation source here.
	//nolint:gosec // G118: spawn ctx is the lifecycle source we want
	go h.watchCtx(ctx)

	return h, nil
}

// watchCtx waits for the spawn ctx to fire and then runs Stop with a
// background ctx so the events channel closes and the MCP tmpfile is
// cleaned up. The parent-terminated signal (h.done) is intentionally
// NOT a watchCtx exit case: parent EOF without ctx cancellation means
// the runner may still call Inject() to spawn a --resume subprocess
// for another turn, so we must keep watching the ctx until shutdown
// is initiated by Stop or by ctx cancellation.
func (h *Handle) watchCtx(ctx context.Context) {
	select {
	case <-ctx.Done():
		// Stop is idempotent (sync.Once-guarded) so racing with a
		// caller-initiated Stop is safe. Use a background ctx with a
		// generous deadline so the MCP cleanup always runs.
		stopCtx, cancel := context.WithTimeout(context.Background(), stopGracePeriod+2*time.Second)
		defer cancel()
		_ = h.Stop(stopCtx)
	case <-h.shutdown:
		// Stop already initiated; nothing more to do.
	}
}

// SessionID returns the provider-native session id captured from the
// first InitEvent. Empty until InitEvent fires; safe for concurrent
// reads.
func (h *Handle) SessionID() string {
	if v := h.sessionID.Load(); v != nil {
		return *v
	}
	return ""
}

// Events returns the read-only event channel.
//
// Closed by Stop() after the parent subprocess and any in-flight
// Inject() resume subprocess have terminated. The channel is also
// closed when the spawn ctx is cancelled (a watcher goroutine
// triggers Stop in that case).
//
// Note: pre-F.2.3-cap-flip the parent reader goroutine closed the
// channel on EOF. That changed when SupportsMessageInjection was
// flipped to true — Inject's --resume subprocess streams onto the
// same channel, so close ownership shifted to Stop.
func (h *Handle) Events() <-chan agent.Event { return h.events }

// Inject sends a follow-up user message into the session by spawning
// a fresh `claude --resume <session-id> -p <text>` subprocess and
// streaming its JSONL output onto the parent Handle's events channel.
//
// This is between-turn injection — the parent subprocess (started by
// Spawn) processes its single headless turn and exits; subsequent
// Inject calls each spawn one --resume subprocess that contributes
// another turn's events. Same semantic level as the legacy TS Agent
// SDK and the future Go-native option C upgrade.
//
// Concurrency policy: sequential. While one Inject's --resume
// subprocess is still running, a concurrent Inject returns
// ErrInjectInFlight. Callers are expected to consume events from
// Events() until they observe a terminal ResultEvent for the prior
// inject before calling again. (Legacy TS provider's in-process SDK
// imposed the same constraint via the underlying message queue;
// streaming events out-of-order would break the consumer's
// turn-by-turn accounting.)
//
// Pre-conditions:
//
//   - The parent subprocess must have emitted its system.init event
//     (so the session id is captured). Otherwise: ErrSessionNotReady.
//     In typical runner usage this race is impossible — the runner
//     reads events synchronously and only injects in response to
//     observed downstream signals.
//
// Cancellation:
//
//   - ctx.Done() during the inject sends SIGTERM to the --resume
//     subprocess group, then SIGKILL after stopGracePeriod, then
//     returns ctx.Err.
//
// Returns:
//
//   - nil when the --resume subprocess exits cleanly.
//   - ErrInjectInFlight if a prior inject is still running.
//   - ErrSessionNotReady if no InitEvent has been observed.
//   - A wrapped error from cmd.Start / cmd.Wait on subprocess failure.
//   - ctx.Err on cancellation.
//
// The resume process runs in the parent's Cwd and Env and repeats what the
// session started with (working directories, model, effort, appended
// instructions, tool lists, turn cap, MCP configuration) from
// resumeExtraArgs. The MCP config tmpfile of the parent spawn stays in place
// until Stop, so MCP tools remain available.
func (h *Handle) Inject(ctx context.Context, text string) error {
	sid := h.SessionID()
	if sid == "" {
		return fmt.Errorf("provider/claude: Inject: %w", ErrSessionNotReady)
	}
	if !h.injectInFlight.CompareAndSwap(false, true) {
		return fmt.Errorf("provider/claude: Inject: %w", ErrInjectInFlight)
	}
	defer h.injectInFlight.Store(false)

	// Build the resume argv: the required headless flags, what the harness
	// repeats from the session's start (resumeExtraArgs, its limits among
	// them), and --resume <id>. The CLI restores the conversation; the
	// session's limits are never left to it. So a turn whose repeated
	// arguments the filter vetoes does not start at all: it would run
	// without them.
	if len(h.resumeExtraArgs) > 0 && len(admitResumeArgs(h.resumeExtraArgs)) == 0 {
		return errors.New("provider/claude: Inject: refused: the arguments to repeat from the session's start are malformed")
	}
	argv, stdinPrompt := resumeArgv(sid, text, h.resumeExtraArgs)
	// The pin rides a --settings string THIS process passes, so it cannot
	// be widened by callee-controlled input: the extras come from the
	// harness's own post-projection pin (never text or repo state), and
	// resumeArgv vetoes anything but the exact pin pair rather than
	// passing a second settings layer through.

	// nolint:gosec // h.binary was resolved via exec.LookPath at
	// provider construction; argv values come from a closed set of CLI
	// flags. Same trust model as parent spawn.
	cmd := exec.CommandContext(ctx, h.binary, argv...)
	// Run the resume subprocess in the same working directory as the
	// parent spawn. Claude segments its on-disk conversation storage by
	// project (cwd-based); resuming from a different cwd looks under a
	// different project's session pool and reports "No conversation
	// found with session ID: ...". Surfaced by a live e2e run
	// once PR #76's inject stderr capture made the failure
	// visible.
	if h.cwd != "" {
		cmd.Dir = h.cwd
	}
	cmd.Env = append([]string(nil), h.env...)
	configureProcessGroup(cmd)
	cmd.Cancel = func() error {
		signalProcessGroup(cmd, syscall.SIGKILL)
		return nil
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("provider/claude: Inject: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("provider/claude: Inject: stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return fmt.Errorf("provider/claude: Inject: stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return fmt.Errorf("provider/claude: Inject: cmd start: %w", err)
	}

	// Drain stdin (the prompt) and stderr asynchronously, mirroring
	// the parent spawn pattern.
	go writePromptStdin(stdin, stdinPrompt, h.logger)
	// Capture resume stderr into a bounded buffer so non-zero exits
	// surface the tail in the wrapped error (parent spawn does the
	// same via h.stderrBuf — that one belongs to the parent's
	// lifetime, so resume gets its own per-call buffer here).
	resumeStderrBuf := newBoundedBuffer(stderrBufferSize)
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		drainStderr(stderr, resumeStderrBuf, h.logger)
	}()

	// Stream the resume subprocess's JSONL onto the parent events
	// channel. Reuse the same scanner config (4MiB max line) as the
	// parent reader.
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			raw := scanner.Bytes()
			if len(raw) == 0 {
				continue
			}
			line := append([]byte(nil), raw...)
			for _, ev := range h.mapper.MapLine(line) {
				if ev == nil {
					continue
				}
				// Resume reuses the same session id; the new
				// system.init line will carry the same id, so we
				// don't update h.sessionID here. Drop our own ctx
				// cancellation through sendEvent's shutdown signal
				// so we don't block on a slow consumer after Stop.
				h.sendEvent(ev)
			}
		}
		if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
			h.sendEvent(agent.ErrorEvent{
				Message: fmt.Sprintf("provider/claude: Inject: stdout scan: %v", err),
				Code:    "inject_stdout_scan",
			})
		}
	}()

	// Wait for the resume subprocess to exit, honoring ctx.Done().
	// Block on stderrDone too so the bounded buffer is fully populated
	// before we read its tail for the error wrap.
	waitErrCh := make(chan error, 1)
	go func() {
		<-scanDone
		<-stderrDone
		waitErrCh <- cmd.Wait()
	}()

	select {
	case err := <-waitErrCh:
		if err != nil {
			tail := resumeStderrBuf.String()
			exitCode := -1
			if cmd.ProcessState != nil {
				exitCode = cmd.ProcessState.ExitCode()
			}
			h.logger.Warn("provider/claude: Inject resume subprocess exited non-zero",
				"sessionID", sid,
				"exitCode", exitCode,
				"stderrTail", tail,
			)
			return fmt.Errorf("provider/claude: Inject: cmd wait: %w (stderr tail: %s)", err, tail)
		}
		return nil
	case <-ctx.Done():
		// Send SIGTERM, give grace period, then SIGKILL.
		if cmd.Process != nil {
			signalProcessGroup(cmd, syscall.SIGTERM)
		}
		grace := time.NewTimer(stopGracePeriod)
		defer grace.Stop()
		select {
		case <-waitErrCh:
		case <-grace.C:
			if cmd.Process != nil {
				signalProcessGroup(cmd, syscall.SIGKILL)
			}
			<-waitErrCh
		}
		return ctx.Err()
	}
}

// Stop aborts the session.
//
// Idempotent: subsequent calls return the same recorded error and do
// not re-signal the subprocess. Safe to call after the events channel
// has closed (returns nil in that case).
//
// Stop sends SIGTERM, waits up to stopGracePeriod for graceful exit,
// then sends SIGKILL. ctx cancellation overrides the grace period.
// The MCP tmpfile is removed before returning.
func (h *Handle) Stop(ctx context.Context) error {
	h.stopOnce.Do(func() {
		h.stopErr = h.doStop(ctx)
	})
	return h.stopErr
}

func (h *Handle) doStop(ctx context.Context) error {
	// Close the shutdown signal early so any goroutine blocked on a
	// sendEvent can bail out cleanly. Channel close is the
	// terminal-state broadcast; it is idempotent because Stop is
	// guarded by stopOnce.
	close(h.shutdown)

	// Always close the events channel and remove the MCP tmpfile
	// before returning, even if subprocess teardown errored.
	defer h.closeEvents()
	defer func() { _ = removeMCPConfig(h.mcpConfigPath) }()
	defer h.runCleanups()

	// If the parent subprocess has already exited, the events
	// channel has nothing more to receive — skip signaling.
	select {
	case <-h.done:
		return nil
	default:
	}

	if h.cmd != nil && h.cmd.Process != nil {
		// SIGTERM the whole process group first so any forked
		// helpers terminate too.
		signalProcessGroup(h.cmd, syscall.SIGTERM)
	}

	// Wait for graceful exit, but no longer than grace period or
	// caller's ctx, whichever fires first.
	timer := time.NewTimer(stopGracePeriod)
	defer timer.Stop()

	select {
	case <-h.done:
		// Graceful exit observed.
	case <-timer.C:
		if h.cmd != nil && h.cmd.Process != nil {
			signalProcessGroup(h.cmd, syscall.SIGKILL)
		}
		<-h.done
	case <-ctx.Done():
		if h.cmd != nil && h.cmd.Process != nil {
			signalProcessGroup(h.cmd, syscall.SIGKILL)
		}
		<-h.done
	}
	return nil
}

// readStdout is the per-handle goroutine that drains the parent
// subprocess stdout, decodes each line via mapLine, and forwards
// events to the channel via sendEvent.
//
// It does NOT close h.events: between-turn injection (Inject()) may
// follow up with --resume subprocesses whose events flow through the
// same channel. Stop() owns the close after all subprocesses have
// terminated.
//
// On EOF without a terminal ResultEvent it emits a synthetic
// ErrorEvent (code "spawn_no_result") so the runner observes the
// failure rather than waiting silently.
func (h *Handle) readStdout() {
	defer close(h.done)
	defer func() {
		// cmd.Wait must be called to release process resources.
		err := h.cmd.Wait()
		if err != nil {
			h.waitErr.Store(&err)
		}
	}()

	// Force-close the stdout pipe when shutdown is signaled, so the
	// scanner unblocks even if SIGKILL of the subprocess group does
	// not immediately propagate a pipe close to us. Without this, a
	// process group SIGKILL can race with the bufio scanner's blocked
	// read() — observed empirically on macOS under -race load: the
	// kernel queues the signal but does not always close the inherited
	// stdout fd before our scanner is descheduled. Force-closing the
	// pipe makes the next read return immediately, breaking the loop
	// regardless of OS-level signal delivery timing.
	readerExit := make(chan struct{})
	pipeCloseDone := make(chan struct{})
	go func() {
		defer close(pipeCloseDone)
		select {
		case <-readerExit:
			// Scanner finished normally; leave the pipe for cmd.Wait.
		case <-h.shutdown:
			// Shutdown initiated; force-close stdout to unblock scanner.
			_ = h.stdoutPipe.Close()
		}
	}()
	defer func() {
		close(readerExit)
		<-pipeCloseDone
	}()

	scanner := bufio.NewScanner(h.stdoutPipe)
	// Each JSONL line can be large (an assistant message with
	// multiple content blocks plus the system.init line which
	// embeds the available-tools list). Bump the limit accordingly.
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	terminal := false
	for scanner.Scan() {
		raw := scanner.Bytes()
		if len(raw) == 0 {
			continue
		}
		// Copy: scanner reuses its buffer.
		line := append([]byte(nil), raw...)
		for _, ev := range h.mapper.MapLine(line) {
			if ev == nil {
				continue
			}
			if init, ok := ev.(agent.InitEvent); ok && init.SessionID != "" {
				id := init.SessionID
				h.sessionID.Store(&id)
			}
			if _, ok := ev.(agent.ResultEvent); ok {
				terminal = true
			}
			h.sendEvent(ev)
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		h.sendEvent(agent.ErrorEvent{
			Message: fmt.Sprintf("provider/claude: stdout scan: %v", err),
			Code:    "stdout_scan",
		})
		return
	}
	if terminal {
		h.parentTerminal.Store(true)
		return
	}
	stderrTail := h.stderrBuf.String()
	msg := "claude exited without terminal result"
	if stderrTail != "" {
		msg = fmt.Sprintf("%s: stderr=%s", msg, stderrTail)
	}
	h.sendEvent(agent.ErrorEvent{
		Message: msg,
		Code:    "spawn_no_result",
	})
}

// writePromptStdin writes the prompt to the child's stdin and closes
// it (the CLI reads to EOF before producing the result line). Errors
// are logged but not surfaced — if the child died early the stdout
// reader will emit the spawn_no_result ErrorEvent.
func writePromptStdin(stdin io.WriteCloser, prompt string, logger *slog.Logger) {
	defer func() { _ = stdin.Close() }()
	if prompt == "" {
		return
	}
	if _, err := io.WriteString(stdin, prompt); err != nil {
		logger.Debug("write prompt to stdin", "err", err)
	}
}

// drainStderr copies subprocess stderr into the bounded buffer for
// post-mortem diagnostics. Reads to EOF; never blocks the caller.
func drainStderr(r io.ReadCloser, buf *boundedBuffer, logger *slog.Logger) {
	defer func() { _ = r.Close() }()
	if _, err := io.Copy(buf, r); err != nil && !errors.Is(err, io.EOF) {
		logger.Debug("drain stderr", "err", err)
	}
}

// boundedBuffer accumulates the last N bytes written, dropping the
// oldest data once the limit is reached. Goroutine-safe; used to keep
// a stderr tail for spawn_no_result diagnostics without unbounded
// memory growth.
type boundedBuffer struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func newBoundedBuffer(limit int) *boundedBuffer {
	return &boundedBuffer{limit: limit, buf: make([]byte, 0, limit)}
}

// Write implements io.Writer. Always returns len(p), nil — drops
// oldest bytes when the buffer would exceed limit.
func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= b.limit {
		// If the incoming chunk is larger than the buffer, retain
		// only its tail.
		b.buf = append(b.buf[:0], p[len(p)-b.limit:]...)
		return len(p), nil
	}
	overflow := (len(b.buf) + len(p)) - b.limit
	if overflow > 0 {
		// Drop the oldest `overflow` bytes.
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:len(b.buf)-overflow]
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

// String returns a snapshot of the current buffer contents.
func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// resumeArgv builds the argv + stdin for a between-turn `--resume`
// subprocess. The shape is the verbatim form the claude provider's
// buildArgs emits for an inject-spec (a Spec carrying only Prompt, with
// empty mcpConfigPath): the required headless stream-json flags +
// --resume <sessionID>. The prompt is delivered via stdin (returned as
// stdinPrompt) to avoid argv-length limits and keep it off the process
// listing — identical to the parent spawn.
//
// Keeping this builder in the driver (rather than calling back into a
// harness) lets the Handle drive the resume turn without importing any
// harness package. The byte sequence matches the pre-extraction
// `buildArgs(agent.Spec{Prompt: text}, "", sid)` output exactly when
// resumeExtraArgs is empty.
//
// resumeExtraArgs is what the harness repeats from the session's start:
// the --settings pin, the skill plugin directory, the model, the appended
// instructions and the session's limits.
// The headless stream-json flags come first, then the extras, then
// --resume <id>, so the pin sits on the same layer the parent spawn's
// --settings occupies and a repo-local settings file cannot redirect
// the follow-up turn's bearer (B1: an unpinned --resume in the session
// cwd re-reads repo config over the parent env). Because the extras
// cross a trust boundary into this process, they must be exactly what
// admitResumeArgs lists; anything else — a foreign flag anywhere, a
// repeated flag, a non-pin envelope — vetoes the whole thing, so callee
// input can never smuggle a second model or settings layer onto the
// resume turn. Inject refuses a turn whose extras were vetoed.
func resumeArgv(sessionID, prompt string, resumeExtraArgs []string) (argv []string, stdinPrompt string) {
	argv = []string{
		"-p",
		"--output-format", "stream-json",
		"--verbose",
		"--dangerously-skip-permissions",
	}
	argv = append(argv, admitResumeArgs(resumeExtraArgs)...)
	argv = append(argv, "--resume", sessionID)
	return argv, prompt
}

// admitResumeArgs admits only the flags a harness repeats on a resume turn,
// with a value of their own shape, and each but --add-dir at most once:
//
//   - --settings: a JSON envelope whose env names are exactly the session's
//     own routing destinations (isRoutingPinJSON);
//   - --add-dir: a directory;
//   - --plugin-dir: the session's own skill plugin directory
//     (isSkillPluginDir);
//   - --model: a model name;
//   - --max-turns: a positive number;
//   - --effort: a known level;
//   - --append-system-prompt: any text, which may start with a dash;
//   - --allowedTools and --disallowedTools: a tool list;
//   - --mcp-config: the empty configuration or the session's own tmpfile
//     (isSessionMCPConfig), always directly followed by --strict-mcp-config.
//
// Except for the appended text, no value may itself look like a flag.
// Anything else vetoes the whole thing rather than being skipped, so nothing
// can ride alongside. The whitelist is syntactic; the harness renders the
// values from its own post-projection spec, never from callee input. The
// flags are emitted in the order above.
func admitResumeArgs(extra []string) []string {
	order := []string{
		"--settings", "--add-dir", "--plugin-dir", "--model", "--max-turns", "--effort",
		"--append-system-prompt", "--allowedTools", "--disallowedTools", "--mcp-config",
	}
	admitted := make(map[string][]string, len(order))
	for len(extra) > 0 {
		if len(extra) < 2 {
			return nil
		}
		flag, value, size := extra[0], extra[1], 2
		ok := false
		switch flag {
		case "--settings":
			ok = isRoutingPinJSON(value)
		case "--plugin-dir":
			ok = isSkillPluginDir(value)
		case "--max-turns":
			n, err := strconv.Atoi(value)
			ok = err == nil && n > 0
		case "--effort":
			ok = agent.EffortLevel(value).Known()
		case "--append-system-prompt":
			ok = value != ""
		case "--add-dir", "--model", "--allowedTools", "--disallowedTools":
			ok = value != "" && !strings.HasPrefix(value, "-")
		case "--mcp-config":
			size = 3
			ok = isSessionMCPConfig(value) && len(extra) >= size && extra[2] == "--strict-mcp-config"
		}
		if !ok || (admitted[flag] != nil && flag != "--add-dir") {
			return nil
		}
		admitted[flag], extra = slices.Concat(admitted[flag], extra[:size]), extra[size:]
	}
	var out []string
	for _, flag := range order {
		out = append(out, admitted[flag]...)
	}
	return out
}

// skillPluginDirPrefix mirrors the claude harness's per-session skill plugin
// directory name prefix (provider/harness/claude skills.go). The driver
// cannot import a harness package, so the literal is repeated here, exactly
// as resumePinEnvNames mirrors the routing pin's names.
const skillPluginDirPrefix = "donmai-skills-"

// isSkillPluginDir reports whether dir is a skill plugin directory the
// harness created for this session: an absolute, clean path whose last
// element carries the reserved prefix.
func isSkillPluginDir(dir string) bool {
	return filepath.IsAbs(dir) && filepath.Clean(dir) == dir &&
		strings.HasPrefix(filepath.Base(dir), skillPluginDirPrefix)
}

// AddCleanup registers fn to run when the handle stops, after the
// subprocess is torn down: the harness hands the handle what it
// materialized for the session (a skill plugin directory) so the resume
// turns Inject starts can keep using it until the session ends. When the
// handle has already stopped, fn runs at once.
func (h *Handle) AddCleanup(fn func() error) {
	if fn == nil {
		return
	}
	h.cleanupMu.Lock()
	if !h.cleanupDone {
		h.cleanups = append(h.cleanups, fn)
		h.cleanupMu.Unlock()
		return
	}
	h.cleanupMu.Unlock()
	if err := fn(); err != nil && h.logger != nil {
		h.logger.Warn("handle cleanup failed", "err", err)
	}
}

// runCleanups runs every registered cleanup exactly once.
func (h *Handle) runCleanups() {
	h.cleanupMu.Lock()
	fns := h.cleanups
	h.cleanups, h.cleanupDone = nil, true
	h.cleanupMu.Unlock()
	for _, fn := range fns {
		if err := fn(); err != nil && h.logger != nil {
			h.logger.Warn("handle cleanup failed", "err", err)
		}
	}
}

// composeEnv builds the child process environment by merging parentEnv
// (typically os.Environ()) with specEnv. The runner applies its general agent
// blocklist before spawning; this driver independently removes runner-only
// attach controls from both layers so direct provider use cannot leak them.
// Every name in unset is then removed from the merged result, whichever
// layer supplied it.
func composeEnv(parentEnv []string, specEnv map[string]string, unset ...string) []string {
	merged := runtimeenv.ComposeChildEnv(parentEnv, specEnv)
	if len(unset) == 0 {
		return merged
	}
	drop := make(map[string]struct{}, len(unset))
	for _, name := range unset {
		drop[name] = struct{}{}
	}
	out := merged[:0]
	for _, entry := range merged {
		key := entry
		if i := strings.IndexByte(entry, '='); i >= 0 {
			key = entry[:i]
		}
		if _, ok := drop[key]; ok {
			continue
		}
		out = append(out, entry)
	}
	return out
}
