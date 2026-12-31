package daemon

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/sessionshim"
)

// Wake fixture modes select the terminal mode the shell-free wake harness
// (this test binary in wake-harness mode, runDaemonShimWakeHarness) puts
// its PTY in before answering input lines. The harness owns the terminal
// mode in-process, so no shell binary is exec-ed on the runner to run
// `stty`: on a pool whose confinement refuses the shell exec the spawn
// used to fail with `fork/exec /bin/sh: operation not permitted` before
// any assertion ran. The mode values travel to the child as the strings
// below; the typed constants name the same modes for the in-process
// terminal setup.
type wakeFixtureMode int

const (
	// wakeFixtureCanonical keeps the kernel line discipline in canonical
	// mode: the discipline holds the pending line and honours its own kill
	// character. That is the mode in which the draft assertion is
	// meaningful, because there is a real buffer to clear.
	wakeFixtureCanonical wakeFixtureMode = iota
	// wakeFixtureRaw is NON-CANONICAL: every byte arrives as data and
	// nothing is interpreted on the way in.
	wakeFixtureRaw
)

// The fake harness. It is the specimen shape reduced to a mode and a read
// loop: a process that owns a terminal, reads it line by line, and answers
// each line with a marker.
//
//   - `-echo` so the terminal does not answer for the harness. Without it the
//     line discipline echoes every byte written and a test would pass on the
//     kernel's reply while the harness itself was frozen — exactly the false
//     reading this whole issue is about.
//   - `-isig` so the interrupt byte is DELIVERED AS DATA rather than turned
//     into a signal that kills the fixture. That is also the honest model of
//     the seats that wedge: a terminal UI in raw mode has signal generation
//     off, so rung 2's interrupt reaches it as bytes.
//
// It reports back the EXACT BYTES of each line it read, hex-encoded. Asserting
// on "the harness produced something" would pass for rung 1 and rung 2 alike
// and prove nothing about the difference between them, which is the property
// rung 2 exists for.
//
// This fixture is CANONICAL mode: the kernel line discipline holds the pending
// line and honours its own kill character. That is the mode in which the draft
// assertion is meaningful, because there is a real buffer to clear.
const wakeFixtureHarness = "canonical"

// wakeFixtureRawHarness is NON-CANONICAL: every byte arrives as data and
// nothing is interpreted on the way in.
//
// It is the fixture for the DELIVERY assertions, for two reasons. It is the
// only mode in which the exact bytes a rung sent can be observed at all — in
// canonical mode the kill character is consumed by the kernel, taking the
// interrupt with it, so the two rungs become indistinguishable to the reader.
// And it is the closer model of the seats this class actually occurs on: raw
// full-screen terminal UIs.
//
// LIMIT, stated here rather than only in prose: a harness reading bytes is
// not a TUI. Neither fixture has a line editor, so neither can prove what
// Ctrl-A / Ctrl-K do inside one. What they prove is what this code
// controls — the exact bytes delivered, and that a kernel-held draft is
// killed.
const wakeFixtureRawHarness = "raw"

// wakeFixtureTransitionHarness begins in canonical mode and switches to raw
// only after the first ordinary line (see runDaemonShimWakeHarness). The
// constructor's readiness probe must own that first line; otherwise the
// wake's Ctrl-U is consumed canonically and the exact delivery assertion
// goes red.
const wakeFixtureTransitionHarness = "transition"

const wakeFixtureReadyProbe = "wake-fixture-ready"

// wakeFixtureFrozenHarness never reads its terminal. It is the wedge itself:
// alive, holding the PTY, consuming no input, emitting nothing once its
// one-time setup announcement (wakeFixtureFrozenReady) is out. Writes to it
// succeed at every layer and produce no output — which is the property that
// makes "delivered" and "answered" two different facts.
const wakeFixtureFrozenHarness = "frozen"

// wakeFixtureFrozenReady is the frozen harness's output-side readiness
// marker. A harness that never reads cannot answer the readiness probe, so it
// announces its completed terminal setup instead. It deliberately carries no
// `ack:`: it is not an answer to anything.
const wakeFixtureFrozenReady = "frozen-fixture-ready"

// wakeHarnessEnv selects the wake-harness child role: this test binary
// re-executed as the PTY child, owning the terminal mode in-process and
// answering each input line with a hex-encoded `ack:` report. The mode
// travels in a second variable so the fixture's readiness handshake keeps
// working: the frozen mode never reads, so it announces its completed setup
// on the output side instead of answering the probe.
const (
	wakeHarnessEnv     = "DONMAI_TEST_DAEMON_SESSION_WAKE_HARNESS"
	wakeHarnessModeEnv = "DONMAI_TEST_DAEMON_SESSION_WAKE_HARNESS_MODE"
)

// wakeHarnessSpec returns the shell-free PTY harness spec for the wake
// fixture: this test binary re-executed in wake-harness mode. The mode
// names the terminal shape the child configures in-process
// (`canonical`, `raw`, `transition`, `frozen`); the harness answers every
// input line with `ack:` plus the hex-encoded bytes it read, which is what
// the delivery assertions match on.
func wakeHarnessSpec(mode string) (ptyhost.Spec, error) {
	harnessPath, err := os.Executable()
	if err != nil {
		return ptyhost.Spec{}, err
	}
	//nolint:gosec // G204: harnessPath is this test binary; the harness role is selected by env
	return ptyhost.Spec{
		Command: []string{harnessPath, "-test.run", "TestMain"},
		Env:     []string{wakeHarnessEnv + "=1", wakeHarnessModeEnv + "=" + mode},
	}, nil
}

// runDaemonShimWakeHarness is the wake fixture's PTY child: it configures
// the terminal mode the fixture mode names, then answers each input line
// with `ack:` plus the hex encoding of the exact bytes it read. The mode
// setup the old shell fixture ran through `stty` now happens in-process
// (see configureWakeHarnessTerminal): `-echo -isig` in every mode so the
// carrier observes only the harness's own answers, `-icanon` cleared in
// raw mode so every byte arrives as data with nothing interpreted on the
// way in. The kernel still owns the line discipline itself — canonical
// kill handling, raw delivery — so the fixture keeps proving what this
// code controls: the exact bytes delivered, and that a kernel-held draft
// is killed rather than submitted.
func runDaemonShimWakeHarness() int {
	mode := os.Getenv(wakeHarnessModeEnv)
	if mode == wakeFixtureFrozenHarness {
		configureWakeHarnessTerminal(wakeFixtureCanonical)
		// Announce the completed mode setup on the output side, then go
		// quiet. Without it a wake can reach the terminal before `-isig`
		// applies, and restart-harness's interrupt byte becomes a real
		// SIGINT that kills the fixture.
		if _, err := fmt.Fprintf(os.Stdout, "%s\n", wakeFixtureFrozenReady); err != nil {
			return 1
		}
		// Stay alive without reading, as the old shell fixture's
		// `while :; do sleep 30; done` did. A bare `select {}` is not that:
		// with no other goroutine and no pending timer, the runtime's
		// deadlock detector aborts the process ("all goroutines are
		// asleep"), so the fixture was a dead seat rather than a frozen one.
		for {
			time.Sleep(time.Hour)
		}
	}
	if mode == wakeFixtureTransitionHarness {
		configureWakeHarnessTerminal(wakeFixtureCanonical)
	} else {
		configureWakeHarnessTerminal(wakeMode(mode))
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		// The line is reported with its terminator: in canonical mode the
		// discipline holds the whole line and the reader only returns once
		// the newline arrives, while in raw mode control bytes arrive
		// without any terminator of their own. Reporting the exact bytes
		// read — terminator included — keeps both modes observable, so a
		// rung that submits nothing still answers with what it received.
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			// The raw-mode switch runs BEFORE the acknowledgement, matching
			// the old shell fixture's `read line; stty raw; printf ack:`
			// order: the fixture handshake treats the ack as proof the
			// mode setup completed, so a test's next write lands on a
			// terminal that is already raw. Switching after the ack
			// opened a race where a wake's Ctrl-U still met the canonical
			// line discipline and was consumed by it ("010b0a" instead of
			// "15010b0a").
			if mode == wakeFixtureTransitionHarness {
				configureWakeHarnessTerminal(wakeFixtureRaw)
				mode = wakeFixtureRawHarness
			}
			if _, werr := fmt.Fprintf(os.Stdout, "ack:%x\r\n", line); werr != nil {
				return 1
			}
		}
		if err != nil {
			return 0
		}
	}
}

// wakeMode maps the fixture's harness name to the terminal mode the child
// configures before its first read.
func wakeMode(mode string) wakeFixtureMode {
	switch mode {
	case wakeFixtureRawHarness:
		return wakeFixtureRaw
	default:
		return wakeFixtureCanonical
	}
}

type wakeFixture struct {
	daemon   *Daemon
	id       sessionshim.Identity
	output   <-chan []byte
	terminal <-chan sessionshim.ControllerEvent
	// shim is the live harness host, so a test can take it away and make the
	// controller's next write fail for real rather than through a stub.
	shim *sessionshim.Shim
	// ctrl is the adopted controller, exposed so a test can plant ORDINARY
	// (non-system) input in the line editor — the draft a stalled seat is
	// likely to be sitting on.
	ctrl *sessionshim.Controller
}

func newWakeFixture(t *testing.T, harness string) *wakeFixture {
	t.Helper()
	// A unix socket path has a short platform limit, and the registry dir is
	// part of it — t.TempDir()'s long test-named path overflows it.
	dir, err := os.MkdirTemp("/tmp", "dwk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	registryDir := filepath.Join(dir, "r")
	registry, err := sessionshim.NewRegistry(registryDir)
	if err != nil {
		t.Fatal(err)
	}

	id := sessionshim.Identity{OrgID: "org-wake", SessionID: "session-wake"}
	// The shell-free wake harness (this test binary in wake-harness mode):
	// it owns the terminal mode in-process and answers each input line
	// with a hex-encoded `ack:` report. No shell is exec-ed on the runner.
	harnessSpec, err := wakeHarnessSpec(harness)
	if err != nil {
		t.Fatal(err)
	}
	shim, err := sessionshim.Start(sessionshim.Options{
		Identity: id, Registry: registry, ProcessEpoch: 1,
		Spec:         harnessSpec,
		WorkareaPath: filepath.Join(dir, "w"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testlimit.Hang)
		defer cancel()
		_ = shim.Terminate(ctx)
	})

	adoption, err := sessionshim.Adopt(context.Background(), sessionshim.AdoptOptions{
		Registry: registry, ControllerID: "wake-controller", DialTimeout: readoptionGuard,
	})
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if len(adoption.Adopted) != 1 {
		t.Fatalf("adopted %d shims, want 1; quarantined %+v", len(adoption.Adopted), adoption.Quarantined)
	}
	ctrl := adoption.Adopted[0]
	t.Cleanup(adoption.Close)

	// The controller stalls if nobody drains it, so the drain IS the fixture's
	// observation point: terminal bytes the harness produced, and nothing else.
	output := make(chan []byte, 64)
	terminal := make(chan sessionshim.ControllerEvent, 1)
	go func() {
		defer close(output)
		for ev := range ctrl.Events() {
			if ev.Kind == sessionshim.EventExit {
				terminal <- ev
			}

			if ev.Kind != sessionshim.EventOutput || len(ev.Data) == 0 {
				continue
			}
			select {
			case output <- append([]byte(nil), ev.Data...):
			default:
			}
		}
	}()
	// The fixture harness changes terminal mode asynchronously after exec.
	// Before control-byte assertions, prove it has completed that setup by
	// sending an ordinary probe and reading the harness's exact
	// acknowledgement. The frozen fixture never reads, so it announces its
	// completed setup on the output side instead.
	if harness == wakeFixtureFrozenHarness {
		if !awaitWakeMarker(output, wakeFixtureFrozenReady, readoptionGuard) {
			t.Fatal("frozen fixture never announced its completed terminal setup")
		}
	} else {
		if err := ctrl.WriteInput([]byte(wakeFixtureReadyProbe + "\r")); err != nil {
			t.Fatalf("send fixture readiness probe: %v", err)
		}
		// The harness reports the exact bytes it read, terminator
		// included: in canonical mode the line arrives with its newline
		// (`...0a`), in raw mode as the lone carriage return the test
		// wrote (`...0d`). Either proves the mode setup completed and
		// the read loop is answering.
		if got, ok := awaitWakeLine(output, readoptionGuard); !ok || (got != hex.EncodeToString([]byte(wakeFixtureReadyProbe+"\n")) && got != hex.EncodeToString([]byte(wakeFixtureReadyProbe+"\r"))) {
			t.Fatalf("fixture raw-mode readiness acknowledgement=%q (ok=%v), want %q or %q", got, ok, hex.EncodeToString([]byte(wakeFixtureReadyProbe+"\n")), hex.EncodeToString([]byte(wakeFixtureReadyProbe+"\r")))
		}
	}

	d := New(Options{SkipRegistration: true, SessionShim: SessionShimConfig{RegistryDir: registryDir}})
	d.shims.mu.Lock()
	d.shims.adopted[id] = adoptedShim{shimID: "shim-wake", controller: ctrl}
	d.shims.mu.Unlock()

	return &wakeFixture{daemon: d, id: id, output: output, terminal: terminal, ctrl: ctrl, shim: shim}
}

// awaitAck reports whether the fake harness answered at all. A wedged harness
// never does, so the timeout is the assertion, not a flake guard.
func (f *wakeFixture) awaitAck(t *testing.T, within time.Duration) bool {
	t.Helper()
	_, ok := f.awaitLine(t, within)
	return ok
}

// awaitLine returns the hex-encoded bytes of the next line the harness read,
// terminator included: in canonical mode the line arrives with its newline,
// in raw mode control bytes arrive bare except for the submit's CR, which
// the terminal translates to a newline on the way in.
//
// Note what these fixtures CAN and cannot show. Neither has a line editor, so
// the clear bytes are never interpreted: on the canonical fixture Ctrl-U is
// eaten by the line discipline and Ctrl-A/Ctrl-K arrive as data, so the line
// read back is "010b0a", not empty. An empty line is what a seat whose editor
// interprets the pair submits, and no fixture here can produce one. What these
// assertions do prove is the part this code controls — the exact bytes
// delivered, and that a kernel-held draft is killed rather than submitted.
func (f *wakeFixture) awaitLine(t *testing.T, within time.Duration) (string, bool) {
	t.Helper()
	return awaitWakeLine(f.output, within)
}

// awaitWakeMarker reports whether marker appears in the harness output within
// the deadline.
func awaitWakeMarker(output <-chan []byte, marker string, within time.Duration) bool {
	deadline := time.After(within)
	var seen strings.Builder
	for {
		select {
		case data, ok := <-output:
			if !ok {
				return false
			}
			seen.Write(data)
			if strings.Contains(seen.String(), marker) {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

func awaitWakeLine(output <-chan []byte, within time.Duration) (string, bool) {
	deadline := time.After(within)
	var seen strings.Builder
	for {
		select {
		case data, ok := <-output:
			if !ok {
				return seen.String(), false
			}
			seen.Write(data)
			text := seen.String()
			idx := strings.Index(text, "ack:")
			if idx < 0 {
				continue
			}
			rest := text[idx+len("ack:"):]
			// The harness terminates each report with a newline; the tty turns
			// that into CRLF on the way out.
			if end := strings.IndexAny(rest, "\r\n"); end >= 0 {
				return strings.TrimSpace(rest[:end]), true
			}
		case <-deadline:
			return seen.String(), false
		}
	}
}

// primeWakeLedger gives a fixture the rung-1 history the ladder guarantees, so
// a rung-2 test exercises rung 2 rather than the ordering refusal.
func (f *wakeFixture) primeWakeLedger(t *testing.T) {
	t.Helper()
	f.daemon.commitWakeMutation(f.id, "", "session.wake")
}

// closeShimHost tears the harness AND its serving host down so the adopted
// controller's next write fails against a genuinely closed transport. Terminate
// alone preserves the post-Exit final-screen service and is not this fault.
func (f *wakeFixture) closeShimHost(t *testing.T) {
	t.Helper()
	// Every step below waits for its own signal; the limit only ends a hang.
	ctx, cancel := context.WithTimeout(context.Background(), readoptionGuard)
	defer cancel()
	if err := f.shim.Terminate(ctx); err != nil {
		t.Fatalf("terminate shim: %v", err)
	}
	select {
	case <-f.shim.TerminalDone():
	case <-ctx.Done():
		t.Fatal("shim did not persist terminal proof before host shutdown")
	}
	if err := f.shim.Close(); err != nil {
		t.Fatalf("close shim host: %v", err)
	}
	select {
	case <-f.shim.Done():
	case <-ctx.Done():
		t.Fatal("shim host did not finish shutdown")
	}
	select {
	case <-f.ctrl.Done():
	case <-ctx.Done():
		t.Fatal("controller did not observe closed host transport")
	}
	if err := f.ctrl.WriteAttributedInput([]byte("probe"), []byte{0x00}); err == nil {
		t.Fatal("controller still accepts writes after the shim host closed")
	}
}

func wakeMutation(t *testing.T, op, id string, params any) PendingMutation {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return PendingMutation{ID: id, Op: op, Params: raw}
}

// ---------------------------------------------------------------------------
// Vocabulary + dispatch
// ---------------------------------------------------------------------------

func TestIsSessionMutationOp(t *testing.T) {
	tests := []struct {
		name string
		op   string
		want bool
	}{
		{"kill is a session op", "session.kill", true},
		{"wake is a session op", "session.wake", true},
		{"restart-harness is a session op", "session.restart-harness", true},
		{"config op is not", "project.enable", false},
		{"pool op is not", "pool.deleted", false},
		{"unknown op is not", "session.teleport", false},
		{"empty op is not", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isSessionMutationOp(tc.op); got != tc.want {
				t.Fatalf("isSessionMutationOp(%q) = %v, want %v", tc.op, got, tc.want)
			}
		})
	}
}

// The two dispatch sites must agree on the vocabulary. They are separate call
// sites — the full daemon pipeline and the session-only embedder pipeline —
// and a verb reaching one but not the other is a silent hole: an embedder's
// wedged seat would sit unremediated with the mutation ACKed as skipped.
func TestSessionMutationVocabularyIsSingleSourced(t *testing.T) {
	d := New(Options{SkipRegistration: true, SessionShim: SessionShimConfig{RegistryDir: t.TempDir()}})
	for _, op := range []string{"session.wake", "session.restart-harness"} {
		t.Run(op, func(t *testing.T) {
			m := wakeMutation(t, op, "m-1", sessionWakeParams{SessionID: "absent", OrgID: "org-x"})

			// Both pipelines must REACH the handler. Reaching it fails here
			// (no such shim), and that failure is the proof of arrival: an
			// unrouted verb would come back "unsupported" or be skipped whole.
			err := d.applyOneMutation(m)
			if err == nil || strings.Contains(err.Error(), "unsupported") {
				t.Fatalf("applyOneMutation(%s) = %v, want a handler-level error", op, err)
			}

			applied, failures := d.ApplySessionMutations(context.Background(), []PendingMutation{m})
			if len(applied) != 0 {
				t.Fatalf("ApplySessionMutations applied = %v, want none", applied)
			}
			if len(failures) != 1 {
				t.Fatalf("ApplySessionMutations failures = %d, want 1 (verb must be routed, not skipped)", len(failures))
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Params
// ---------------------------------------------------------------------------

func TestDecodeSessionWakeParams(t *testing.T) {
	tests := []struct {
		name          string
		raw           string
		wantSessionID string
		wantOrgID     string
		wantErrSubstr string
	}{
		{
			name: "full params", raw: `{"sessionId":"s-1","orgId":"o-1","reason":"wedged"}`,
			wantSessionID: "s-1", wantOrgID: "o-1",
		},
		{
			name: "org id is optional", raw: `{"sessionId":"s-1"}`,
			wantSessionID: "s-1", wantOrgID: "",
		},
		{
			name: "surrounding whitespace is trimmed", raw: `{"sessionId":"  s-1  ","orgId":" o-1 "}`,
			wantSessionID: "s-1", wantOrgID: "o-1",
		},
		{
			name: "missing session id", raw: `{"orgId":"o-1"}`,
			wantErrSubstr: "requires sessionId",
		},
		{
			name: "whitespace-only session id", raw: `{"sessionId":"   "}`,
			wantErrSubstr: "requires sessionId",
		},
		{
			name: "malformed json", raw: `{`,
			wantErrSubstr: "decode params",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeSessionWakeParams("session.wake", json.RawMessage(tc.raw))
			if tc.wantErrSubstr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got.SessionID != tc.wantSessionID || got.OrgID != tc.wantOrgID {
				t.Fatalf("params = %+v, want sessionId=%q orgId=%q", got, tc.wantSessionID, tc.wantOrgID)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Controller resolution
// ---------------------------------------------------------------------------

func TestResolveWakeControllerRefusesAmbiguousSessionID(t *testing.T) {
	d := New(Options{SkipRegistration: true, SessionShim: SessionShimConfig{RegistryDir: t.TempDir()}})
	d.shims.mu.Lock()
	d.shims.adopted[sessionshim.Identity{OrgID: "org-a", SessionID: "shared"}] = adoptedShim{shimID: "a"}
	d.shims.adopted[sessionshim.Identity{OrgID: "org-b", SessionID: "shared"}] = adoptedShim{shimID: "b"}
	d.shims.mu.Unlock()

	// Writing keystrokes into the wrong tenant's terminal is worse than not
	// remediating, so a bare id that names two tenants must refuse, not pick.
	if _, err := d.resolveWakeController(sessionWakeParams{SessionID: "shared"}); err == nil {
		t.Fatal("resolveWakeController on an ambiguous session id = nil error, want refusal")
	} else if !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("err = %v, want an ambiguity refusal", err)
	}

	// The same id WITH its org is not ambiguous at all — it is exact.
	if _, err := d.resolveWakeController(sessionWakeParams{SessionID: "shared", OrgID: "org-a"}); err == nil ||
		strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("org-scoped lookup err = %v, want a non-ambiguity error (no live controller)", err)
	}
}

func TestResolveWakeControllerUnknownSession(t *testing.T) {
	d := New(Options{SkipRegistration: true, SessionShim: SessionShimConfig{RegistryDir: t.TempDir()}})
	for _, params := range []sessionWakeParams{
		{SessionID: "nope"},
		{SessionID: "nope", OrgID: "org-a"},
	} {
		if _, err := d.resolveWakeController(params); err == nil {
			t.Fatalf("resolveWakeController(%+v) = nil error, want not-adopted", params)
		}
	}
}

// ---------------------------------------------------------------------------
// Delivery against a live fake harness
// ---------------------------------------------------------------------------

// Each rung must deliver ITS OWN byte sequence, and the fixture reports the
// exact bytes so the two rungs cannot pass each other's assertion.
//
// The fixture runs with `-isig`, so the interrupt arrives as DATA and is
// therefore observable — which is the only reason rung 2's distinguishing
// mechanism can be pinned at all.
func TestSessionWakeVerbsDeliverTheirOwnByteSequence(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		op      string
		wantHex string
	}{
		{
			// Ctrl-U, Ctrl-A, Ctrl-K, then the submit. No interrupt.
			name: "wake clears the line and submits", op: "session.wake", wantHex: "15010b0a",
		},
		{
			// The interrupt FIRST, then the same clear-and-submit.
			name: "restart-harness interrupts, then clears and submits",
			op:   "session.restart-harness", wantHex: "0315010b0a",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newWakeFixture(t, wakeFixtureRawHarness)
			// Rung 2 refuses to precede a wake, so give it the rung-1 history
			// the ladder guarantees. Rung 1 gets no such preamble.
			if tc.op == "session.restart-harness" {
				f.primeWakeLedger(t)
			}
			m := wakeMutation(t, tc.op, "m-1", sessionWakeParams{
				SessionID: f.id.SessionID, OrgID: f.id.OrgID, Reason: "wedge",
			})
			if err := f.daemon.applyOneMutation(m); err != nil {
				t.Fatalf("applyOneMutation(%s) = %v, want applied", tc.op, err)
			}
			got, ok := f.awaitLine(t, testlimit.Hang)
			if !ok {
				t.Fatalf("%s: harness produced no line; the keystrokes never reached the terminal", tc.op)
			}
			if got != tc.wantHex {
				t.Fatalf("%s delivered %q, want %q", tc.op, got, tc.wantHex)
			}
		})
	}
}

// Neither rung may submit a draft the seat never finished.
//
// A bare Enter carries no content of its own but SUBMITS whatever the terminal
// already holds, and a stalled seat is the seat most likely to be holding a
// half-typed line. Both rungs therefore clear the line editor first; this
// plants a real draft as ordinary input and proves it is never read back.
func TestSessionWakeVerbsNeverSubmitAnUnsentDraft(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"session.wake", "session.restart-harness"} {
		t.Run(op, func(t *testing.T) {
			f := newWakeFixture(t, wakeFixtureHarness)
			if op == "session.restart-harness" {
				f.primeWakeLedger(t)
			}

			// A half-composed line: ordinary (human) input, deliberately with
			// no terminating CR, exactly as an abandoned draft would sit.
			const draft = "half typed draft"
			if err := f.ctrl.WriteInput([]byte(draft)); err != nil {
				t.Fatalf("plant draft: %v", err)
			}

			m := wakeMutation(t, op, "m-1", sessionWakeParams{
				SessionID: f.id.SessionID, OrgID: f.id.OrgID,
			})
			if err := f.daemon.applyOneMutation(m); err != nil {
				t.Fatalf("applyOneMutation(%s) = %v", op, err)
			}
			got, ok := f.awaitLine(t, testlimit.Hang)
			if !ok {
				t.Fatalf("%s: harness produced no line", op)
			}
			if strings.Contains(got, hex.EncodeToString([]byte(draft))) {
				t.Fatalf("%s submitted the unsent draft: harness read %q", op, got)
			}
		})
	}
}

// The specimen, mechanized. A harness that never reads its terminal takes both
// rungs without answering: every write SUCCEEDS and no output follows.
//
// This is the fact the whole issue turns on. "Delivered" is not "answered", so
// a rail that reports delivery — or a cursor that keeps advancing — scores this
// seat healthy. Only the absence of terminal output tells the truth, which is
// why the control-plane predicate keys on output progress and why this handler
// returning nil is a receipt for delivery and nothing more.
func TestSessionWakeVerbsDeliverToAFrozenHarnessWithoutRecovery(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"session.wake", "session.restart-harness"} {
		t.Run(op, func(t *testing.T) {
			f := newWakeFixture(t, wakeFixtureFrozenHarness)
			if op == "session.restart-harness" {
				f.primeWakeLedger(t)
			}
			m := wakeMutation(t, op, "m-1", sessionWakeParams{
				SessionID: f.id.SessionID, OrgID: f.id.OrgID, Reason: "wedge",
			})
			if err := f.daemon.applyOneMutation(m); err != nil {
				t.Fatalf("applyOneMutation(%s) = %v; delivery to a frozen harness must still succeed", op, err)
			}
			if f.awaitAck(t, 2*time.Second) {
				t.Fatalf("%s: a harness that never reads its terminal answered; fixture is not frozen", op)
			}
			// Frozen means alive: a harness that has exited also never
			// answers, and would pass the check above vacuously.
			select {
			case ev := <-f.terminal:
				t.Fatalf("%s: the frozen harness exited (%+v); a dead seat is not a wedged one", op, ev)
			default:
			}
		})
	}
}

// Rung 2 may not be the first thing a seat ever receives.
//
// The control plane decides which rung to send, but the mutation channel can
// lose an ack or reorder a delivery, and an interrupt arriving as a seat's
// first contact is the escalation the ladder exists to prevent. The ordering
// is therefore enforced where the write happens, not only where it is decided.
func TestSessionRestartHarnessRefusesBeforeAWake(t *testing.T) {
	t.Parallel()
	f := newWakeFixture(t, wakeFixtureRawHarness)
	m := wakeMutation(t, "session.restart-harness", "m-1", sessionWakeParams{
		SessionID: f.id.SessionID, OrgID: f.id.OrgID,
	})
	err := f.daemon.applyOneMutation(m)
	if err == nil {
		t.Fatal("restart-harness on an unwoken seat = nil error, want refusal")
	}
	if !errors.Is(err, errRestartBeforeWake) {
		t.Fatalf("err = %v, want errRestartBeforeWake", err)
	}
	// A refusal must not have written anything into the terminal.
	if got, ok := f.awaitLine(t, 2*time.Second); ok {
		t.Fatalf("refused rung 2 still delivered %q", got)
	}

	// After a wake, the same rung is accepted.
	if err := f.daemon.applyOneMutation(wakeMutation(t, "session.wake", "m-2", sessionWakeParams{
		SessionID: f.id.SessionID, OrgID: f.id.OrgID,
	})); err != nil {
		t.Fatalf("wake = %v", err)
	}
	if _, ok := f.awaitLine(t, testlimit.Hang); !ok {
		t.Fatal("wake produced no line")
	}
	if err := f.daemon.applyOneMutation(wakeMutation(t, "session.restart-harness", "m-3", sessionWakeParams{
		SessionID: f.id.SessionID, OrgID: f.id.OrgID,
	})); err != nil {
		t.Fatalf("restart-harness after a wake = %v, want applied", err)
	}
	if got, ok := f.awaitLine(t, testlimit.Hang); !ok || got != "0315010b0a" {
		t.Fatalf("restart-harness after a wake delivered %q (ok=%v), want 0315010b0a", got, ok)
	}
}

// The mutation channel is at-least-once, so the SAME mutation can arrive twice.
//
// Re-applying a kill is harmless. Re-applying an interrupt is not: the second
// one lands on a seat that may by then have recovered and started a real turn.
// A redelivery must therefore be a successful no-op, not a second write.
func TestSessionWakeVerbsAreIdempotentUnderRedelivery(t *testing.T) {
	t.Parallel()
	f := newWakeFixture(t, wakeFixtureRawHarness)

	wake := wakeMutation(t, "session.wake", "m-wake", sessionWakeParams{
		SessionID: f.id.SessionID, OrgID: f.id.OrgID,
	})
	if err := f.daemon.applyOneMutation(wake); err != nil {
		t.Fatalf("wake = %v", err)
	}
	if got, ok := f.awaitLine(t, testlimit.Hang); !ok || got != "15010b0a" {
		t.Fatalf("wake delivered %q (ok=%v), want 15010b0a", got, ok)
	}

	restart := wakeMutation(t, "session.restart-harness", "m-restart", sessionWakeParams{
		SessionID: f.id.SessionID, OrgID: f.id.OrgID,
	})
	if err := f.daemon.applyOneMutation(restart); err != nil {
		t.Fatalf("restart = %v", err)
	}
	if got, ok := f.awaitLine(t, testlimit.Hang); !ok || got != "0315010b0a" {
		t.Fatalf("restart delivered %q (ok=%v), want 0315010b0a", got, ok)
	}

	// Both re-presented, byte-identical, as a lost ack would re-present them.
	// Each must ACK applied — the mutation did take effect, on an earlier beat.
	for _, m := range []PendingMutation{wake, restart} {
		if err := f.daemon.applyOneMutation(m); err != nil {
			t.Fatalf("redelivery of %s = %v, want a successful no-op", m.Op, err)
		}
	}
	if got, ok := f.awaitLine(t, 2*time.Second); ok {
		t.Fatalf("redelivery wrote to the terminal again: %q", got)
	}
}

// A rung 1 whose write FAILED must not satisfy the ordering guard.
//
// This is the case the guard exists for, and the one the happy path hides. The
// seats this rail targets are the ones whose transport is least healthy, so a
// failed write is ordinary — and if the ledger recorded the rung on the way in,
// the next interrupt would genuinely be the first byte the seat ever received.
func TestFailedWakeDoesNotAdmitRestartHarness(t *testing.T) {
	f := newWakeFixture(t, wakeFixtureRawHarness)

	// Take the shim away so the controller's write cannot land.
	f.closeShimHost(t)

	err := f.daemon.applyOneMutation(wakeMutation(t, "session.wake", "m-1", sessionWakeParams{
		SessionID: f.id.SessionID, OrgID: f.id.OrgID,
	}))
	if err == nil {
		t.Fatal("wake against a dead shim = nil error, want a write failure")
	}

	// The ladder must still be closed: nothing was delivered, so nothing was
	// woken.
	restartErr := f.daemon.applyOneMutation(wakeMutation(t, "session.restart-harness", "m-2", sessionWakeParams{
		SessionID: f.id.SessionID, OrgID: f.id.OrgID,
	}))
	if !errors.Is(restartErr, errRestartBeforeWake) {
		t.Fatalf("restart-harness after a FAILED wake = %v, want errRestartBeforeWake", restartErr)
	}
}

// A mutation whose write failed must not be deduped into a false receipt.
//
// The id is only recorded once the keystrokes actually landed, so a redelivery
// after a failure re-applies rather than ACKing "already applied" for a
// delivery that never happened.
func TestRedeliveryAfterAFailedWriteReapplies(t *testing.T) {
	f := newWakeFixture(t, wakeFixtureRawHarness)
	m := wakeMutation(t, "session.wake", "m-1", sessionWakeParams{
		SessionID: f.id.SessionID, OrgID: f.id.OrgID,
	})

	// Fail the write by making the controller unusable, then restore a live
	// fixture and re-present the SAME mutation id.
	f.closeShimHost(t)
	if err := f.daemon.applyOneMutation(m); err == nil {
		t.Fatal("wake against a dead shim = nil error, want a write failure")
	}

	// The SAME daemon's ledger must not remember it. Asked directly, because
	// that is the fact: a redelivery is only deduped when the write landed.
	already, err := f.daemon.checkWakeMutation(f.id, "m-1", "session.wake")
	if err != nil {
		t.Fatalf("checkWakeMutation = %v", err)
	}
	if already {
		t.Fatal("a mutation whose write FAILED was recorded as applied; a redelivery would ACK a delivery that never happened")
	}
}

// The committed path is still deduped — the split must not lose the property
// it was added for.
func TestRedeliveryAfterASuccessfulWriteIsDeduped(t *testing.T) {
	f := newWakeFixture(t, wakeFixtureRawHarness)
	m := wakeMutation(t, "session.wake", "m-1", sessionWakeParams{
		SessionID: f.id.SessionID, OrgID: f.id.OrgID,
	})
	if err := f.daemon.applyOneMutation(m); err != nil {
		t.Fatalf("wake = %v", err)
	}
	if got, ok := f.awaitLine(t, testlimit.Hang); !ok || got != "15010b0a" {
		t.Fatalf("wake delivered %q (ok=%v), want 15010b0a", got, ok)
	}
	already, err := f.daemon.checkWakeMutation(f.id, "m-1", "session.wake")
	if err != nil {
		t.Fatalf("checkWakeMutation = %v", err)
	}
	if !already {
		t.Fatal("a delivered mutation was not recorded; a redelivery would write into the terminal twice")
	}
}

// The forced canonical control proves the historical CI byte shape is possible
// when the wake arrives before raw mode: Ctrl-U is consumed by the canonical
// line discipline, leaving Ctrl-A/Ctrl-K for the harness to read. The fixture
// readiness handshake makes this mode choice explicit rather than timing it.
func TestWakeFixtureCanonicalModeConsumesCtrlU(t *testing.T) {
	f := newWakeFixture(t, wakeFixtureHarness)
	m := wakeMutation(t, "session.wake", "m-canonical", sessionWakeParams{
		SessionID: f.id.SessionID, OrgID: f.id.OrgID,
	})
	if err := f.daemon.applyOneMutation(m); err != nil {
		t.Fatalf("canonical wake = %v", err)
	}
	if got, ok := f.awaitLine(t, testlimit.Hang); !ok || got != "010b0a" {
		t.Fatalf("canonical wake delivered %q (ok=%v), want 010b0a", got, ok)
	}
}

func TestWakeFixtureReadinessHandshakePrecedesControlBytes(t *testing.T) {
	t.Parallel()
	f := newWakeFixture(t, wakeFixtureTransitionHarness)
	m := wakeMutation(t, "session.wake", "m-transition", sessionWakeParams{
		SessionID: f.id.SessionID, OrgID: f.id.OrgID,
	})
	if err := f.daemon.applyOneMutation(m); err != nil {
		t.Fatalf("transition wake = %v", err)
	}
	if got, ok := f.awaitLine(t, testlimit.Hang); !ok || got != "15010b0a" {
		t.Fatalf("transition wake delivered %q (ok=%v), want 15010b0a", got, ok)
	}
	already, err := f.daemon.checkWakeMutation(f.id, m.ID, m.Op)
	if err != nil || !already {
		t.Fatalf("transition delivered mutation ledger=%v err=%v, want recorded", already, err)
	}
	if err := f.daemon.applyOneMutation(m); err != nil {
		t.Fatalf("transition wake redelivery = %v", err)
	}
	if got, ok := f.awaitLine(t, 2*time.Second); ok {
		t.Fatalf("transition redelivery wrote %q", got)
	}
}

// J1: a half-applied rung 2 must NOT be recorded.
//
// The file claims that when the interrupt lands and the submit does not, the
// mutation is left uncommitted so a redelivery re-writes the interrupt — the
// one case where retrying beats recording a delivery that did not finish.
// Nothing pinned that claim, so committing rung 2 before its first write would
// have gone unnoticed.
func TestHalfAppliedRestartHarnessIsNotRecorded(t *testing.T) {
	f := newWakeFixture(t, wakeFixtureRawHarness)
	f.primeWakeLedger(t)

	// Take the harness away so rung 2's writes cannot land at all.
	f.closeShimHost(t)

	m := wakeMutation(t, "session.restart-harness", "m-1", sessionWakeParams{
		SessionID: f.id.SessionID, OrgID: f.id.OrgID,
	})
	if err := f.daemon.applyOneMutation(m); err == nil {
		t.Fatal("restart-harness against a dead shim = nil error, want a write failure")
	}

	already, err := f.daemon.checkWakeMutation(f.id, "m-1", "session.restart-harness")
	if err != nil {
		t.Fatalf("checkWakeMutation = %v", err)
	}
	if already {
		t.Fatal("a rung 2 whose write did not complete was recorded; a redelivery would skip the interrupt entirely")
	}
}

// J2: the ordering guard must still refuse a seat whose only ledger entry came
// from a rung 2 — an entry exists, but nothing ever woke it.
//
// Today no ordinary path reaches that state, because a rung 2 cannot commit
// without a prior wake. The guard is defence against that invariant changing,
// and this reaches it directly so the branch is exercised rather than assumed
// unreachable.
func TestOrderingGuardRefusesAnEntryThatWasNeverWoken(t *testing.T) {
	d := New(Options{SkipRegistration: true, SessionShim: SessionShimConfig{RegistryDir: t.TempDir()}})
	id := sessionshim.Identity{OrgID: "org-a", SessionID: "sess-a"}

	// An entry that exists but carries no wake.
	d.commitWakeMutation(id, "m-restart", "session.restart-harness")

	if _, err := d.checkWakeMutation(id, "m-other", "session.restart-harness"); !errors.Is(err, errRestartBeforeWake) {
		t.Fatalf("check on a never-woken entry = %v, want errRestartBeforeWake", err)
	}
	// And a wake on the same entry opens the ladder as usual.
	d.commitWakeMutation(id, "m-wake", "session.wake")
	if _, err := d.checkWakeMutation(id, "m-other", "session.restart-harness"); err != nil {
		t.Fatalf("check after a wake = %v, want admitted", err)
	}
}

// Neither verb may end the session. A wedged seat still holds a worktree and an
// identity worth keeping, and the whole point of putting these rungs BELOW the
// stop rail is that they are recoverable attempts, not terminations.
func TestSessionWakeVerbsRetainTheShim(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"session.wake", "session.restart-harness"} {
		t.Run(op, func(t *testing.T) {
			f := newWakeFixture(t, wakeFixtureHarness)
			if op == "session.restart-harness" {
				f.primeWakeLedger(t)
			}
			m := wakeMutation(t, op, "m-1", sessionWakeParams{
				SessionID: f.id.SessionID, OrgID: f.id.OrgID,
			})
			if err := f.daemon.applyOneMutation(m); err != nil {
				t.Fatalf("applyOneMutation(%s) = %v", op, err)
			}
			f.daemon.shims.mu.RLock()
			entry, ok := f.daemon.shims.adopted[f.id]
			f.daemon.shims.mu.RUnlock()
			if !ok || entry.controller == nil {
				t.Fatalf("%s: session is no longer adopted; remediation must retain the shim", op)
			}
		})
	}
}
