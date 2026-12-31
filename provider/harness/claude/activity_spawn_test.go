package claude

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

// TestInteractiveHandle_RelayOnlyNoticeChannelIsNil pins B2: a session with
// no Stop-hook channel (relay-only telemetry) reports a real nil channel,
// never a typed-nil interface holding a nil receiver. The runner dead-letters
// only on a real nil; a typed-nil would panic in Offer.
func TestInteractiveHandle_RelayOnlyNoticeChannelIsNil(t *testing.T) {
	t.Parallel()
	h := &interactiveHandle{notices: nil}
	if h.NoticeChannel() != nil {
		t.Fatal("relay-only handle NoticeChannel() is non-nil, want nil (typed-nil panics in Offer)")
	}
	// A handle with a channel still reports it.
	hook := newTestStopHookChannel(t)
	full := &interactiveHandle{notices: hook}
	if full.NoticeChannel() == nil {
		t.Fatal("handle with a channel reports nil, want the channel")
	}
}

// drainActivitySpawnResult reads Events until the terminal ResultEvent,
// collecting harness-lifecycle moments. It fails on timeout.
func drainActivitySpawnResult(t *testing.T, h *interactiveHandle) (moments []string, terminal *agent.ResultEvent) {
	t.Helper()
	deadline := time.After(testlimit.Hang)
	for {
		select {
		case ev, ok := <-h.Events():
			if !ok {
				t.Fatal("events channel closed before a terminal ResultEvent")
			}
			if sys, ok := ev.(agent.SystemEvent); ok && sys.Subtype == agent.SystemSubtypeHarnessLifecycle {
				moments = append(moments, sys.Message)
			}
			if result, ok := ev.(agent.ResultEvent); ok {
				cp := result
				terminal = &cp
				return moments, terminal
			}
		case <-deadline:
			t.Fatal("timed out waiting for the terminal ResultEvent")
		}
	}
}

// readSettingsJSON polls for the fake child's argv dump and returns the
// --settings JSON value. The fake writes argv while this polls, so a read
// may see the --settings flag before its value line is complete; it keeps
// polling until the value line is newline-terminated and decodes.
func readSettingsJSON(t *testing.T, workdir string) map[string]any {
	t.Helper()
	path := filepath.Join(workdir, "argv.txt")
	deadline := time.Now().Add(testlimit.Hang)
	for {
		raw, err := os.ReadFile(path) //nolint:gosec // test-owned fixture
		if err == nil {
			if decoded, ok := settingsFromArgv(raw); ok {
				return decoded
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake child never wrote a complete argv.txt with --settings JSON: %v %q", err, raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// settingsFromArgv decodes the --settings value from an argv dump (one
// element per line), reporting false until that value line is complete.
func settingsFromArgv(raw []byte) (map[string]any, bool) {
	lines := strings.Split(string(raw), "\n")
	// The last element follows the final newline: it is torn or empty.
	for i := 0; i+2 < len(lines); i++ {
		if lines[i] != "--settings" {
			continue
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(lines[i+1]), &decoded); err != nil {
			return nil, false
		}
		return decoded, true
	}
	return nil, false
}

// hookCommand extracts the first hook command for event from a decoded
// --settings map.
func hookCommand(t *testing.T, settings map[string]any, event string) string {
	t.Helper()
	hooks, ok := settings["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("settings carry no hooks map: %v", settings)
	}
	raw, ok := hooks[event]
	if !ok {
		t.Fatalf("no %s entry in hooks %v", event, hooks)
	}
	groups, ok := raw.([]any)
	if !ok || len(groups) == 0 {
		t.Fatalf("%s entry is not a non-empty group array: %v", event, raw)
	}
	group, ok := groups[0].(map[string]any)
	if !ok {
		t.Fatalf("%s group is not an object: %v", event, groups[0])
	}
	entries, ok := group["hooks"].([]any)
	if !ok || len(entries) == 0 {
		t.Fatalf("%s group carries no hooks array: %v", event, group)
	}
	entry, ok := entries[0].(map[string]any)
	if !ok {
		t.Fatalf("%s hook entry is not an object: %v", event, entries[0])
	}
	cmd, ok := entry["command"].(string)
	if !ok || cmd == "" {
		t.Fatalf("%s hook entry carries no command: %v", event, entry)
	}
	return cmd
}

// TestSpawnInteractive_ActivityTelemetryReachesEvents pins B3: the production
// SpawnInteractive path carries the four telemetry hooks in --settings beside
// the notice Stop entry, and a SessionStart fire arrives as a
// harness_lifecycle event before the terminal ResultEvent, with
// ActivityFlushed closing first.
func TestSpawnInteractive_ActivityTelemetryReachesEvents(t *testing.T) {
	workdir := t.TempDir()
	// The fake records its argv and then runs until endFakeSession, so the test
	// can fire a hook while the session is still running (before Done and the
	// final flush).
	p := newFakeInteractiveProvider(t, `printf '%s\n' "$@" > "$PWD/argv.txt"; read -r _`)
	h, err := p.Spawn(context.Background(), agent.Spec{
		Prompt:      "hello",
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	wrapper, ok := h.(*interactiveHandle)
	if !ok {
		t.Fatalf("Spawn returned %T, want *interactiveHandle", h)
	}
	settings := readSettingsJSON(t, workdir)
	hooks, ok := settings["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("settings carry no hooks map: %v", settings)
	}
	// Four moments beside the notice Stop entry; SessionStart adds the
	// compact-source marker group to the telemetry group.
	for _, event := range []string{"UserPromptSubmit", "PermissionRequest"} {
		raw, present := hooks[event]
		if !present {
			t.Fatalf("%s missing from --settings hooks %v", event, hooks)
		}
		if groups, ok := raw.([]any); !ok || len(groups) != 1 {
			t.Fatalf("%s is not one matcher group: %v", event, raw)
		}
	}
	if raw, present := hooks["SessionStart"]; !present {
		t.Fatalf("SessionStart missing from --settings hooks %v", hooks)
	} else if groups, ok := raw.([]any); !ok || len(groups) != 2 {
		t.Fatalf("SessionStart is not two matcher groups (telemetry + compact): %v", raw)
	}
	stopRaw, present := hooks["Stop"]
	if !present {
		t.Fatalf("Stop missing from --settings hooks %v", hooks)
	}
	stopGroups, ok := stopRaw.([]any)
	if !ok || len(stopGroups) != 2 {
		t.Fatalf("Stop has %d groups, want notice + telemetry (2 groups): %v", len(stopGroups), stopRaw)
	}
	var stopCommands []string
	for _, g := range stopGroups {
		group, _ := g.(map[string]any)
		entries, _ := group["hooks"].([]any)
		for _, e := range entries {
			entry, _ := e.(map[string]any)
			if cmd, _ := entry["command"].(string); cmd != "" {
				stopCommands = append(stopCommands, cmd)
			}
		}
	}
	if len(stopCommands) != 2 {
		t.Fatalf("Stop has %d hook commands, want notice + telemetry: %q", len(stopCommands), stopCommands)
	}
	if !strings.Contains(stopCommands[0], stopHookScriptFile) {
		t.Fatalf("first Stop command = %q, want the notice claim script first", stopCommands[0])
	}
	// Fire SessionStart through the installed command (simulating the CLI).
	cmd := hookCommand(t, settings, "SessionStart")
	if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", cmd).CombinedOutput(); err != nil { //nolint:gosec // test executes the harness's own relay command
		t.Fatalf("fire installed SessionStart hook: %s: %v", out, err)
	}
	endFakeSession(t, wrapper)
	moments, terminal := drainActivitySpawnResult(t, wrapper)
	found := false
	for _, m := range moments {
		if m == agent.HarnessLifecycleSessionStart {
			found = true
		}
	}
	if !found {
		t.Fatalf("harness_lifecycle moments = %v, want session_start before the terminal", moments)
	}
	if terminal == nil {
		t.Fatal("no terminal ResultEvent")
	}
	select {
	case <-wrapper.ActivityFlushed():
	default:
		t.Fatal("terminal ResultEvent arrived before ActivityFlushed closed")
	}
	if wrapper.NoticeChannel() == nil {
		t.Fatal("full session reports no notice channel, want the Stop-hook channel")
	}
}

// TestSpawnInteractive_RelayOnlyWithoutHookChannel pins the relay-only
// production path (it also covers B2): when the Stop-hook channel cannot be
// created, the session still spawns wrapped with telemetry, reports a nil
// notice channel, and delivers hook fires.
func TestSpawnInteractive_RelayOnlyWithoutHookChannel(t *testing.T) {
	old := newStopHookChannelFn
	newStopHookChannelFn = func() (*stopHookChannel, error) {
		return nil, context.DeadlineExceeded
	}
	t.Cleanup(func() { newStopHookChannelFn = old })
	workdir := t.TempDir()
	p := newFakeInteractiveProvider(t, `printf '%s\n' "$@" > "$PWD/argv.txt"; read -r _`)
	h, err := p.Spawn(context.Background(), agent.Spec{
		Prompt:      "hello",
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("relay-only Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	wrapper, ok := h.(*interactiveHandle)
	if !ok {
		t.Fatalf("relay-only Spawn returned %T, want *interactiveHandle (relay-only still wrapped)", h)
	}
	if wrapper.NoticeChannel() != nil {
		t.Fatal("relay-only handle NoticeChannel() is non-nil, want nil (typed-nil panics in Offer)")
	}
	settings := readSettingsJSON(t, workdir)
	// Without the notice channel there is only the telemetry Stop entry.
	stopRaw, present := settings["hooks"].(map[string]any)["Stop"]
	if !present {
		t.Fatalf("Stop missing from relay-only settings %v", settings)
	}
	stopGroups, ok := stopRaw.([]any)
	if !ok || len(stopGroups) != 1 {
		t.Fatalf("relay-only Stop is not one group: %v", stopRaw)
	}
	stopGroup, _ := stopGroups[0].(map[string]any)
	stopEntries, ok := stopGroup["hooks"].([]any)
	if !ok || len(stopEntries) != 1 {
		t.Fatalf("relay-only Stop has %d entries, want only telemetry", len(stopEntries))
	}
	cmd := hookCommand(t, settings, "SessionStart")
	if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", cmd).CombinedOutput(); err != nil { //nolint:gosec // test executes the harness's own relay command
		t.Fatalf("fire installed SessionStart hook (relay-only): %s: %v", out, err)
	}
	endFakeSession(t, wrapper)
	moments, terminal := drainActivitySpawnResult(t, wrapper)
	found := false
	for _, m := range moments {
		if m == agent.HarnessLifecycleSessionStart {
			found = true
		}
	}
	if !found {
		t.Fatalf("relay-only moments = %v, want session_start", moments)
	}
	if terminal == nil {
		t.Fatal("no terminal ResultEvent on the relay-only path")
	}
}

// gateFakeScript is a fake CLI that records its argv and idles until the
// test creates the gate file, so hook fires can be observed while the
// session is still running (before Done and the final flush).
const gateFakeScript = `printf '%s\n' "$@" > "$PWD/argv.txt"
while [ ! -e "$PWD/gate" ]; do sleep 0.05; done
`

// openActivityGate releases a gateFakeScript child so the session can exit.
func openActivityGate(t *testing.T, workdir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(workdir, "gate"), []byte{}, 0o600); err != nil { //nolint:gosec // test-owned fixture
		t.Fatal(err)
	}
}

// stopTelemetryCommand returns the Stop telemetry hook command from decoded
// settings: the Stop entry carries the notice claim script first and the
// telemetry command second.
func stopTelemetryCommand(t *testing.T, settings map[string]any) string {
	t.Helper()
	hooks, ok := settings["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("settings carry no hooks map: %v", settings)
	}
	raw, ok := hooks["Stop"]
	if !ok {
		t.Fatalf("Stop missing from --settings hooks %v", hooks)
	}
	groups, ok := raw.([]any)
	if !ok || len(groups) != 2 {
		t.Fatalf("Stop has %d groups, want notice + telemetry (2 groups): %v", len(groups), raw)
	}
	for _, g := range groups {
		group, _ := g.(map[string]any)
		entries, _ := group["hooks"].([]any)
		for _, e := range entries {
			entry, _ := e.(map[string]any)
			cmd, _ := entry["command"].(string)
			if cmd != "" && !strings.Contains(cmd, stopHookScriptFile) {
				return cmd
			}
		}
	}
	t.Fatalf("no telemetry command beside the notice entry in Stop groups: %v", raw)
	return ""
}

// TestSpawnInteractive_ActivityTelemetryDeliveredBeforeDone pins K6: the
// per-tick relay sweep delivers lifecycle moments while the session is
// still running. The fake idles on its gate file, the test fires
// SessionStart, and the moment must arrive on Events without ever opening
// the gate — the final flush (which runs only after Done) cannot mask a
// disconnected per-tick sweep here.
func TestSpawnInteractive_ActivityTelemetryDeliveredBeforeDone(t *testing.T) {
	workdir := t.TempDir()
	p := newFakeInteractiveProvider(t, gateFakeScript)
	h, err := p.Spawn(context.Background(), agent.Spec{
		Prompt:      "hello",
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	wrapper, ok := h.(*interactiveHandle)
	if !ok {
		t.Fatalf("Spawn returned %T, want *interactiveHandle", h)
	}
	settings := readSettingsJSON(t, workdir)
	cmd := hookCommand(t, settings, "SessionStart")
	if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", cmd).CombinedOutput(); err != nil { //nolint:gosec // test executes the harness's own relay command
		t.Fatalf("fire installed SessionStart hook: %s: %v", out, err)
	}
	deadline := time.Now().Add(testlimit.Hang)
	sawStart := false
	for time.Now().Before(deadline) && !sawStart {
		select {
		case ev := <-wrapper.Events():
			if result, isResult := ev.(agent.ResultEvent); isResult {
				openActivityGate(t, workdir)
				t.Fatalf("terminal ResultEvent arrived before the gate opened (fake exited early): %+v", result)
			}
			if sys, isSys := ev.(agent.SystemEvent); isSys &&
				sys.Subtype == agent.SystemSubtypeHarnessLifecycle &&
				sys.Message == agent.HarnessLifecycleSessionStart {
				sawStart = true
			}
		case <-time.After(200 * time.Millisecond):
		}
	}
	if !sawStart {
		openActivityGate(t, workdir)
		t.Fatal("no session_start while the child still ran: the per-tick relay sweep is disconnected (K6)")
	}
	openActivityGate(t, workdir)
	moments, terminal := drainActivitySpawnResult(t, wrapper)
	if terminal == nil {
		t.Fatal("no terminal ResultEvent after the gate opened")
	}
	_ = moments
	select {
	case <-wrapper.ActivityFlushed():
	default:
		t.Fatal("terminal ResultEvent arrived before ActivityFlushed closed")
	}
}

// stopOnExitFakeScript is gateFakeScript, except that on release the fake
// runs the hook command the test left in stop-cmd and then exits at once,
// the way the CLI fires Stop on its way out. The relay line is written
// before the child exits, but after the last per-tick sweep the tailer
// could have run.
const stopOnExitFakeScript = `printf '%s\n' "$@" > "$PWD/argv.txt"
while [ ! -e "$PWD/gate" ]; do sleep 0.05; done
/bin/sh -c "$(cat "$PWD/stop-cmd")"
`

// TestSpawnInteractive_ActivityStopFlushReachesTerminal pins K7: the final
// relay flush delivers moments written after the last per-tick sweep. The
// fake fires the installed Stop telemetry command as it exits, and the
// stop moment must still arrive before the terminal ResultEvent. ptycli
// runs the session cleanup concurrently with that final flush; the seam
// below holds the flush back so the cleanup always finishes first, and the
// relay file must survive it.
func TestSpawnInteractive_ActivityStopFlushReachesTerminal(t *testing.T) {
	finalActivitySweepDelay.Store(int64(300 * time.Millisecond))
	t.Cleanup(func() { finalActivitySweepDelay.Store(0) })
	workdir := t.TempDir()
	p := newFakeInteractiveProvider(t, stopOnExitFakeScript)
	h, err := p.Spawn(context.Background(), agent.Spec{
		Prompt:      "hello",
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	wrapper, ok := h.(*interactiveHandle)
	if !ok {
		t.Fatalf("Spawn returned %T, want *interactiveHandle", h)
	}
	settings := readSettingsJSON(t, workdir)
	cmd := stopTelemetryCommand(t, settings)
	if err := os.WriteFile(filepath.Join(workdir, "stop-cmd"), []byte(cmd), 0o600); err != nil {
		t.Fatal(err)
	}
	openActivityGate(t, workdir)
	moments, terminal := drainActivitySpawnResult(t, wrapper)
	if terminal == nil {
		t.Fatal("no terminal ResultEvent")
	}
	for _, m := range moments {
		if m == agent.HarnessLifecycleStop {
			return
		}
	}
	t.Fatalf("stop moment missing before the terminal: moments = %v (final relay flush dropped it, K7)", moments)
}

// endFakeSession ends a fake CLI whose script reads one line at its end.
func endFakeSession(t *testing.T, h agent.InteractiveCapable) {
	t.Helper()
	if _, err := h.InteractiveSession().WriteInput([]byte("\r")); err != nil {
		t.Fatalf("end the fake session: %v", err)
	}
}
