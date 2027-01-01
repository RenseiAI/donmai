package ptycli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/attachwire"
	"github.com/RenseiAI/donmai/internal/diagnostic"
	"github.com/RenseiAI/donmai/ptyhost"
	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
	"github.com/RenseiAI/donmai/sessionshim"
)

// stopGrace bounds how long watchCtx waits for a graceful exit after ctx is
// cancelled before falling back to ptyhost.Session.Stop's own SIGTERM→grace→
// SIGKILL escalation. Matches the grace period used across the other
// CLI-backed harnesses (clijsonl).
const stopGrace = 5 * time.Second

// Handle is the agent.Handle + agent.InteractiveCapable implementation
// shared by every harness's interactive PTY spawn mode. See doc.go for the
// event-semantics and suspend/resume contract.
type Handle struct {
	sess         *ptyhost.Session
	events       chan agent.Event
	terminalCost func() *agent.CostData
	// conversationID is SpawnOptions.ConversationID: the id the caller
	// pinned at launch, or "".
	conversationID string

	// shim is non-nil when this process OWNS the session on behalf of a
	// replaceable controller (ADR-2026-08-17 §D1). The handle still drives the
	// same *ptyhost.Session either way — what changes is who may outlive whom.
	shim *sessionshim.Shim

	closeOnce   sync.Once
	cleanupOnce sync.Once
	cleanupFn   func() error
	cleanupErr  error
}

// Spawn starts binary+argv under a PTY via ptyhost.Spawn and returns a
// Handle. spec.Interactive supplies the geometry/ring/record knobs
// (agent.InteractiveSpec); a nil spec.Interactive falls back to ptyhost's own
// defaults (80×24, 8 MiB ring, no recording) — callers should not invoke
// Spawn with a nil spec.Interactive (the capability-gated Spec contract means
// callers only reach this package when Spec.Interactive != nil), but the
// fallback keeps the driver defensive rather than panicking.
//
// spec.Env is passed through to ptyhost.Spec.Env, which layers it onto the
// parent process environment, applies TERM=xterm-256color /
// COLORTERM=truecolor plus LANG=C.UTF-8 (only when no layer names a locale)
// as interactive defaults, and then honors explicit
// per-request overrides
// (ptyhost/spec.go composeEnv) — the harness-layer callers of this package
// never need to set those themselves. spec.Cwd is passed through verbatim.
//
// spec.OnProcessSpawned is NOT invoked: ptyhost.Session does not expose the
// child PID (it is a deliberately narrow, transport-free host surface), so
// there is no PID to report. Callers that need PID-based metrics for an
// interactive session are not served by this driver today — a documented,
// known gap rather than a silent no-op.
// manifest is the harness's own live declaration. Only one field is read
// today — Caps.NoticeDelivery, which decides whether this PTY may accept a
// runner-authored notice — but the whole manifest is taken rather than that one
// value so the driver keeps reading the harness's declaration instead of
// growing a parameter (and a call-site decision) per capability. Passing a zero
// manifest declares nothing, which refuses notices.
func Spawn(ctx context.Context, binary string, argv []string, spec agent.Spec, manifest agent.HarnessManifest) (*Handle, error) {
	return SpawnWithCleanup(ctx, binary, argv, spec, manifest, nil)
}

// SpawnWithCleanup starts an interactive PTY and transfers ownership of an
// optional per-session resource cleanup function to the returned handle. The
// cleanup runs exactly once on spawn failure, child exit, context cancellation,
// or Stop, whichever happens first.
func SpawnWithCleanup(ctx context.Context, binary string, argv []string, spec agent.Spec, manifest agent.HarnessManifest, cleanup func() error) (*Handle, error) {
	return SpawnWithOptions(ctx, binary, argv, spec, manifest, SpawnOptions{Cleanup: cleanup})
}

// SpawnOptions are the optional per-spawn controls SpawnWithOptions accepts.
// The zero value is Spawn's behavior.
type SpawnOptions struct {
	// Cleanup is an optional per-session resource cleanup. Ownership transfers
	// to the returned handle; it runs exactly once on spawn failure, child
	// exit, context cancellation, or Stop, whichever happens first.
	Cleanup func() error

	// ExactEnv makes spec.Env the child's complete environment: the PTY host
	// does not layer it over this process's own environment
	// (ptyhost.Spec.ExactEnv). A harness that builds its child environment
	// from an allowlist sets it, so no parent name rides around that
	// allowlist. The interactive terminal defaults and the runner-only
	// refusal still apply.
	ExactEnv bool

	// TerminalCost is read once the PTY child exits and attached as the
	// terminal ResultEvent's Cost. It lets a harness whose interactive
	// surface emits no structured usage of its own (the byte-accurate PTY
	// stream is the product) report the session's real totals from
	// wherever it persisted them — for example the native session file.
	// Nil keeps the historical bare result. A nil return likewise keeps
	// the previous cost rather than reporting a zero that never ran, so
	// a session whose records are absent is "unknown", never "free".
	TerminalCost func() *agent.CostData

	// ConversationID is the harness-native conversation id the harness was
	// launched with, when the caller pinned one. It rides the InitEvent and
	// SessionID so the runner records it; empty keeps the bare InitEvent.
	ConversationID string

	// ExtraFiles specifies additional open files inherited by the PTY child
	// (os/exec.Cmd.ExtraFiles: entry i becomes descriptor 3+i in the child).
	// Nil keeps the default (only the PTY slave on descriptors 0-2).
	ExtraFiles []*os.File

	// StopBeside stops a process that runs beside the terminal program, on
	// the clock of a session move (sessionshim.PTYMoveHooks).
	StopBeside func(ctx context.Context) error
}

// SpawnWithOptions is Spawn with the optional per-spawn controls in opts.
func SpawnWithOptions(ctx context.Context, binary string, argv []string, spec agent.Spec, manifest agent.HarnessManifest, opts SpawnOptions) (*Handle, error) {
	cleanup := opts.Cleanup
	ispec := spec.Interactive
	if ispec == nil {
		ispec = &agent.InteractiveSpec{}
	}

	command := []string{binary}
	command = append(command, argv...)

	pspec := ptyhost.Spec{
		Command:    command,
		Env:        envSlice(spec.Env),
		ExactEnv:   opts.ExactEnv,
		Cwd:        spec.Cwd,
		Cols:       uint16(ispec.Cols), //nolint:gosec // terminal geometry never exceeds uint16
		Rows:       uint16(ispec.Rows), //nolint:gosec // terminal geometry never exceeds uint16
		RingBytes:  ispec.RingBytes,
		RecordPath: ispec.RecordPath,
		// Read from the LIVE manifest, never from the harness's name: the
		// permission to write a notice into this terminal belongs to whichever
		// harnesses declare it, and that set must stay derivable from the
		// registry rather than restated here as a literal.
		NoticeDelivery: manifest.Caps.NoticeDelivery,
		ExtraFiles:     opts.ExtraFiles,
	}

	workareaRoot := ""
	if spec.RepositoryAuthority != nil {
		workareaRoot = spec.RepositoryAuthority.WorkareaRoot
	}
	sess, shim, err := spawnSessionOwned(ctx, pspec, spec.Cwd, workareaRoot)
	if err != nil {
		spawnErr := fmt.Errorf("%w: interactive pty spawn: %v", agent.ErrSpawnFailed, err)
		if cleanup != nil {
			if cleanupErr := cleanup(); cleanupErr != nil {
				return nil, errors.Join(spawnErr, fmt.Errorf("interactive resource cleanup: %w", cleanupErr))
			}
		}
		return nil, spawnErr
	}

	h := &Handle{
		sess: sess,
		shim: shim,
		// Buffered for exactly the two events this driver ever emits
		// (InitEvent, terminal ResultEvent) so sendEvent never blocks on a
		// slow/absent consumer.
		events:         make(chan agent.Event, 2),
		cleanupFn:      cleanup,
		terminalCost:   opts.TerminalCost,
		conversationID: opts.ConversationID,
	}
	if shim != nil {
		shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{
			CleanExit:  shim.Session().InterruptForMove,
			StopBeside: opts.StopBeside,
		})
	}
	// The session is up the instant ptyhost.Spawn returns (pty.StartWithSize
	// blocks until fork+exec completes) — emit InitEvent synchronously,
	// before run()/watchCtx() start, so it is queued before the Handle is
	// even returned to the caller.
	h.events <- agent.InitEvent{SessionID: opts.ConversationID}

	go h.run()
	//nolint:gosec // G118: spawn ctx is the lifecycle source we want (matches clijsonl's watchCtx)
	go h.watchCtx(ctx)

	return h, nil
}

// Shim returns the per-session shim owning this PTY handle, or nil when
// spawned directly without a shim launch contract.
func (h *Handle) Shim() *sessionshim.Shim {
	if h == nil {
		return nil
	}
	return h.shim
}

// run waits for the PTY child to exit, maps its terminal Exit payload onto a
// single ResultEvent, and closes the events channel. It is the sole owner of
// both the terminal event and the channel close.
// spawnSession starts the PTY, under shim ownership when this process was
// launched with the §D1 launch contract in its environment.
//
// Absent the contract this is byte-for-byte the previous behaviour — a bare
// ptyhost.Spawn — which is what makes §D11's staged rollout real rather than
// nominal: a worker binary that ships the shim code but is never launched with
// the contract behaves exactly as it did before.
func spawnSession(pspec ptyhost.Spec, workarea string, roots ...string) (*ptyhost.Session, *sessionshim.Shim, error) {
	return spawnSessionOwned(context.Background(), pspec, workarea, roots...)
}

func spawnSessionOwned(ctx context.Context, pspec ptyhost.Spec, workarea string, roots ...string) (*ptyhost.Session, *sessionshim.Shim, error) {
	workareaRoot := ""
	if len(roots) > 0 {
		workareaRoot = roots[0]
	}
	launch, err := sessionshim.LaunchFromEnv(os.Getenv)
	if errors.Is(err, sessionshim.ErrNoLaunch) {
		sess, spawnErr := ptyhost.Spawn(pspec)
		return sess, nil, spawnErr
	}
	if err != nil {
		// The controller told this process to be a shim and the instruction was
		// unusable. Falling back to direct ownership would leave the controller
		// waiting to adopt a shim that will never exist while a terminal it
		// believes is durable quietly is not, so this fails closed.
		return nil, nil, fmt.Errorf("session shim launch: %w", err)
	}
	shim, err := sessionshim.StartOwnedFromEnvWithRoot(ctx, launch, pspec, workarea, workareaRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("session shim start: %w", err)
	}
	slog.Info("interactive pty: session is shim-owned",
		"session", launch.Identity.String(), "shimId", shim.ShimID(), "socket", shim.SocketPath())
	return shim.Session(), shim, nil
}

// shimFinalizeMargin is the only number this file adds to the shim's own
// finalize bound: scheduling slack on top of a window the shim already
// enforces. The bound itself is DERIVED (Shim.FinalizeBound), never picked
// here.
//
// It used to be picked here — a flat 10s beside a finalize path whose worst
// case is exactly 10s. Zero margin is not a grace window: when the controller
// was slow, this wait expired in the same instant the tombstone was about to
// be written, the process exited, and a provably-reaped harness left no proof
// at all (and no live shim to run the orphan clock either).
const shimFinalizeMargin = 2 * time.Second

// shimTerminalGrace derives this process's wait from the shim's own finalize
// bound. The only number added here is scheduling slack.
func shimTerminalGrace(finalizeBound time.Duration) time.Duration {
	return finalizeBound + shimFinalizeMargin
}

// awaitShimTerminal lets the shim persist its terminal observation before this
// process goes away.
//
// Without it the runner could exit first and take the shim's tombstone-writing
// goroutine with it, leaving a session whose harness is provably gone with no
// durable proof of that — which under §D10 is not "ended" but "unresolved", and
// keeps a claim quarantined for something that already finished.
func (h *Handle) awaitShimTerminal() {
	if h.shim == nil {
		return
	}
	grace := shimTerminalGrace(h.shim.FinalizeBound())
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-h.shim.TerminalDone():
	case <-timer.C:
		slog.Warn("interactive pty: shim did not finalize its terminal observation within the grace window",
			"session", h.shim.Identity().String(), "grace", grace)
	}
}

func (h *Handle) run() {
	<-h.sess.Done()
	h.awaitShimTerminal()
	exit, _ := h.sess.Exit()
	result := buildResult(exit)
	if res, ok := result.(agent.ResultEvent); ok && !res.Success {
		if tail := h.failureOutputTail(); tail != "" {
			res.Errors[0] += "\nPTY output tail:\n" + tail
			result = res
			slog.Error("interactive pty child failed", "error", res.Errors[0])
		}
	}
	if cost := h.readTerminalCost(); cost != nil {
		if res, ok := result.(agent.ResultEvent); ok {
			res.Cost = cost
			result = res
		}
	}
	if err := h.cleanup(); err != nil {
		result = cleanupFailureResult(err)
	}
	h.events <- result
	h.closeOnce.Do(func() { close(h.events) })
}

// failureOutputTail replays only output after Done has drained the PTY.
// Redact before taking the 4 KiB tail so truncation cannot cut off a secret's
// identifying prefix. If the ring evicted output, discard its first remaining
// line because that line may start in the middle of a credential.
func (h *Handle) failureOutputTail() string {
	sub, err := h.sess.Subscribe(0)
	if err != nil {
		return ""
	}
	defer func() { _ = sub.Close() }()
	var output strings.Builder
	evicted := h.sess.FirstBufferedSeq() > 1
	for frame := range sub.Frames() {
		if frame.Type != attachwire.TypeOutput {
			continue
		}
		output.Write(frame.Payload)
	}
	raw := output.String()
	if evicted {
		if newline := strings.IndexByte(raw, '\n'); newline >= 0 {
			raw = raw[newline+1:]
		} else {
			return ""
		}
	}
	tail := diagnostic.Redact(raw)
	const tailBytes = 4 * 1024
	if len(tail) > tailBytes {
		tail = tail[len(tail)-tailBytes:]
	}
	return strings.TrimSpace(tail)
}

// readTerminalCost invokes the harness-supplied TerminalCost exactly once,
// after the child has exited so its persisted records are fully flushed.
// A nil hook or a nil return keeps the bare result; a panic in the hook
// must never take down the terminal event, so it is recovered to nil.
func (h *Handle) readTerminalCost() (cost *agent.CostData) {
	if h.terminalCost == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			cost = nil
		}
	}()
	return h.terminalCost()
}

func cleanupFailureResult(err error) agent.Event {
	return agent.ResultEvent{
		Success:      false,
		ErrorSubtype: "cleanup_failed",
		Errors:       []string{"interactive session resource cleanup: " + err.Error()},
	}
}

func (h *Handle) cleanup() error {
	h.cleanupOnce.Do(func() {
		if h.cleanupFn != nil {
			h.cleanupErr = h.cleanupFn()
		}
	})
	return h.cleanupErr
}

// watchCtx Stops the session when ctx is cancelled, so a caller that only
// cancels its context (rather than calling Stop explicitly) still tears the
// PTY child down. Mirrors the watchCtx pattern in clijsonl.
func (h *Handle) watchCtx(ctx context.Context) {
	select {
	case <-ctx.Done():
		stopCtx, cancel := context.WithTimeout(context.Background(), stopGrace+2*time.Second)
		defer cancel()
		_ = h.Stop(stopCtx)
	case <-h.sess.Done():
	}
}

// buildResult maps a ptyhost Exit payload onto the terminal ResultEvent per
// doc.go's coarse event-semantics contract: exit code 0 (no signal) is
// success, anything else is a failure carrying the exit/signal detail.
// Uses the shared nonzero-exit ErrorSubtype convention.
func buildResult(exit attachwire.ExitPayload) agent.Event {
	if exit.ExitCode == 0 && !exit.BySignal() {
		return agent.ResultEvent{Success: true}
	}
	msg := fmt.Sprintf("interactive pty child exited with code %d", exit.ExitCode)
	if exit.BySignal() {
		msg = fmt.Sprintf("interactive pty child killed by signal %s (exit code %d)", exit.Signal, exit.ExitCode)
	}
	return agent.ResultEvent{
		Success:      false,
		ErrorSubtype: "nonzero_exit",
		Errors:       []string{msg},
	}
}

// SessionID returns the conversation id the caller pinned at launch
// (SpawnOptions.ConversationID), or "" — no harness's interactive TUI exposes
// a provider-native session id on its own stdout (see doc.go). Distinct from
// the interactive-attach-v1 session identity, which the composing layer owns.
func (h *Handle) SessionID() string { return h.conversationID }

// HarnessPID is the PTY child's process id (agent.HarnessProcess), or 0.
// Interactive sessions report no OnProcessSpawned, so this is how their
// conversation capture records the harness process a host later proves
// dead after, say, a daemon restart killed the session.
func (h *Handle) HarnessPID() int {
	if h == nil || h.sess == nil {
		return 0
	}
	return h.sess.PID()
}

// Events returns the read-only event channel; see doc.go for the exact
// two-event sequence (InitEvent, terminal ResultEvent).
func (h *Handle) Events() <-chan agent.Event { return h.events }

// Inject always returns agent.ErrUnsupported: in interactive mode the
// terminal IS the input surface (write via
// InteractiveSession().WriteInput), not Handle.Inject.
func (h *Handle) Inject(context.Context, string) error {
	return fmt.Errorf(
		"provider/harness/ptycli: Inject: %w (interactive mode — the terminal is the input surface; use InteractiveSession().WriteInput)",
		agent.ErrUnsupported,
	)
}

// RecordKill routes to the underlying ptyhost.Session's RecordKill.
func (h *Handle) RecordKill() { h.sess.RecordKill() }

// Stop routes to the underlying ptyhost.Session's Stop (SIGTERM→grace→
// SIGKILL escalation it already implements). Idempotent; safe after the
// events channel has closed.
func (h *Handle) Stop(ctx context.Context) error {
	return errors.Join(h.sess.Stop(ctx), h.cleanup())
}

// InteractiveSession returns the live PTY surface. Never nil for a Handle
// returned by Spawn — satisfies agent.InteractiveCapable.
func (h *Handle) InteractiveSession() agent.InteractiveSession { return h.sess }

// HasTerminalCost reports whether this handle will attach a
// harness-accounted cost to its terminal ResultEvent: true exactly when a
// TerminalCost hook was supplied at spawn. The runner's post-exit terminal
// wait keys off it (see agent.InteractiveTerminalCostSource): only a
// declared cost extends the wait past the short default, so handles with a
// bare terminal never stall session end for the long grace.
func (h *Handle) HasTerminalCost() bool { return h != nil && h.terminalCost != nil }

// AlternateScreenActive reports whether the child is driving the alternate
// screen. It forwards the PTY host's own observable modal state so the
// runner's readiness read can report modal for push delivery without
// screen-scraping. Pull delivery never consults it.
func (h *Handle) AlternateScreenActive() bool {
	if h == nil || h.sess == nil {
		return false
	}
	return h.sess.AlternateScreenActive()
}

// EmitMarker is a passthrough convenience to the underlying
// ptyhost.Session.EmitMarker so the P5-WS6 suspend/resume seam does not need
// a type assertion to agent.InteractiveCapable before calling it. Suspend
// transitions call h.EmitMarker(agent.MarkerApprovalPending); resume calls
// h.EmitMarker(agent.MarkerApprovalResolved) (agent/interactive.go documents
// the markers). This package never calls it itself — it only wires the hook.
func (h *Handle) EmitMarker(label string) error { return h.sess.EmitMarker(label) }

// Compile-time assertions: Handle satisfies both agent.Handle and the
// additive agent.InteractiveCapable seam, plus the optional terminal-cost
// declaration the runner's post-exit wait keys off.
var (
	_ agent.Handle                        = (*Handle)(nil)
	_ agent.InteractiveCapable            = (*Handle)(nil)
	_ agent.InteractiveTerminalCostSource = (*Handle)(nil)
)

// envSlice converts a Spec.Env map into the "KEY=VALUE" slice
// ptyhost.Spec.Env expects. Keys are sorted for deterministic child argv/env
// across runs (matches the composeEnv convention in clijsonl).
func envSlice(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		if runtimeenv.IsRunnerOnly(k) {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(env))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}
