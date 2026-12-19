package activityrelay

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
)

func TestRelayScriptAppendsOneLineAndPrintsNothing(t *testing.T) {
	t.Parallel()
	r, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })

	// Hook stdin carries prompt text and tool input: it must never land in
	// the relay file. The moment is the telemetry, never the payload.
	secret := "prompt-secret-prompt-secret-12345"
	cmd := exec.Command("/bin/sh", r.ScriptPath(), "session_start") //nolint:gosec // test re-executes the relay script the test itself just rendered into its own temp dir
	cmd.Stdin = strings.NewReader(`{"session_id":"sess-1","prompt":"` + secret + `"}`)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("relay script: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("relay script printed %q, want silence (any stdout may steer the session)", out)
	}

	raw, err := os.ReadFile(r.EventsPath())
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("relay file persisted hook stdin %q: %q", secret, raw)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("events file has %d lines, want 1: %q", len(lines), raw)
	}
	var decoded struct {
		V     int    `json:"v"`
		Event string `json:"event"`
		TS    string `json:"ts"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &decoded); err != nil {
		t.Fatalf("relay line is not JSON: %v\n%s", err, lines[0])
	}
	if decoded.V != 1 || decoded.Event != "session_start" || decoded.TS == "" {
		t.Fatalf("relay envelope = %+v, want v=1 event=session_start with a timestamp", decoded)
	}
	if strings.Contains(lines[0], "payload") || strings.Contains(lines[0], "sess-1") {
		t.Fatalf("relay line carries a payload, want moment only: %q", lines[0])
	}
}

func TestRelayScriptExitsZeroWithNoStdin(t *testing.T) {
	t.Parallel()
	r, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })

	cmd := exec.Command("/bin/sh", r.ScriptPath(), "stop") //nolint:gosec // test re-executes the relay script the test itself just rendered into its own temp dir
	cmd.Stdin = strings.NewReader("")
	if out, err := cmd.Output(); err != nil {
		t.Fatalf("relay script with empty stdin: %v (output %q)", err, out)
	}
	parsed, ok, err := ParseLine(mustRead(t, r.EventsPath()))
	if err != nil || !ok {
		t.Fatalf("ParseLine = %+v, %v, %v; want the empty-stdin fire parsed", parsed, ok, err)
	}
	if parsed.Event != "stop" {
		t.Fatalf("event = %q, want stop", parsed.Event)
	}
}

func TestRelayScriptExitsZeroWithNoArgv(t *testing.T) {
	t.Parallel()
	r, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })

	// The harness always bakes the moment into argv, but a future caller or
	// operator probe may invoke the script bare. The documented contract is
	// "Exits 0 on every path", so a missing argv must abstain silently
	// instead of failing the turn under `set -u`.
	cmd := exec.Command("/bin/sh", r.ScriptPath()) //nolint:gosec // test re-executes the relay script the test itself just rendered into its own temp dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("relay script with no argv: %v (output %q)", err, out)
	}

	raw, err := os.ReadFile(r.EventsPath())
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("read events: %v", err)
	}
	if len(raw) != 0 {
		t.Fatalf("relay script with no argv appended %q, want nothing", raw)
	}
}

func TestRelayCommandBakesEventAndPath(t *testing.T) {
	t.Parallel()
	r, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })

	got := r.Command("SessionStart")
	if !strings.HasPrefix(got, "/bin/sh ") {
		t.Fatalf("command = %q, want /bin/sh invocation", got)
	}
	if !strings.HasSuffix(got, " session_start") {
		t.Fatalf("command = %q, want the canonical event on argv", got)
	}
	if !strings.Contains(got, r.ScriptPath()) {
		t.Fatalf("command = %q, want the relay script path baked in", got)
	}
}

func TestParseLineFixtures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		line      string
		wantEvent string
		wantOK    bool
	}{
		{
			name:      "session start with JSON payload",
			line:      `{"v":1,"event":"session_start","ts":"2026-10-12T00:00:00Z","payload":{"session_id":"s"}}`,
			wantEvent: "session_start",
			wantOK:    true,
		},
		{
			name:      "claude casing normalizes",
			line:      `{"v":1,"event":"UserPromptSubmit","ts":"t","payload":{"prompt":"hi"}}`,
			wantEvent: "user_prompt_submit",
			wantOK:    true,
		},
		{
			name:      "permission request",
			line:      `{"v":1,"event":"permission_request","ts":"t","payload":{"tool_name":"Bash"}}`,
			wantEvent: "permission_request",
			wantOK:    true,
		},
		{
			name:      "padded moment trims to canonical",
			line:      `{"v":1,"event":" session_start ","ts":"t"}`,
			wantEvent: "session_start",
			wantOK:    true,
		},
		{
			name:   "foreign event drops",
			line:   `{"v":1,"event":"PreToolUse","ts":"t","payload":{}}`,
			wantOK: false,
		},
		{
			name:   "wrong version drops",
			line:   `{"v":2,"event":"stop","ts":"t","payload":{}}`,
			wantOK: false,
		},
		{
			name:   "blank line drops",
			line:   "   \n",
			wantOK: false,
		},
		{
			name:   "non-JSON drops",
			line:   "hook fired at midnight",
			wantOK: false,
		},
		{
			name:   "empty drops",
			line:   "",
			wantOK: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			parsed, ok, err := ParseLine([]byte(tt.line))
			if err != nil {
				t.Fatalf("ParseLine: %v", err)
			}
			if ok != tt.wantOK {
				t.Fatalf("ParseLine ok = %v, want %v (line %q)", ok, tt.wantOK, tt.line)
			}
			if ok && parsed.Event != tt.wantEvent {
				t.Fatalf("event = %q, want %q", parsed.Event, tt.wantEvent)
			}
		})
	}
}

func TestTailerSweepsAppendedLines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	tailer := NewTailer(path)

	if got := tailer.Sweep(0, 0); len(got) != 0 {
		t.Fatalf("sweep of a missing file = %d events, want none", len(got))
	}

	appendLines(t, path,
		`{"v":1,"event":"session_start","ts":"t","payload":{}}`,
		`{"v":1,"event":"user_prompt_submit","ts":"t","payload":{}}`,
		"not a relay line",
		`{"v":1,"event":"stop","ts":"t","payload":{}}`,
	)
	events := tailer.Sweep(MaxLinesPerSweep, MaxEventsPerSweep)
	if len(events) != 3 {
		t.Fatalf("sweep = %d events, want 3 (foreign line dropped)", len(events))
	}

	// A second sweep with no new writes is quiet: offsets advanced past
	// consumed lines, including the dropped foreign one.
	if got := tailer.Sweep(MaxLinesPerSweep, MaxEventsPerSweep); len(got) != 0 {
		t.Fatalf("resweep = %d events, want none", len(got))
	}

	appendLines(t, path, `{"v":1,"event":"permission_request","ts":"t","payload":{}}`)
	events = tailer.Sweep(MaxLinesPerSweep, MaxEventsPerSweep)
	if len(events) != 1 {
		t.Fatalf("sweep after append = %d events, want 1", len(events))
	}
}

func TestTailerHoldsTornTrailingLine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	tailer := NewTailer(path)

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"v":1,"event":"stop","ts":"t","payload":{}}`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	if got := tailer.Sweep(MaxLinesPerSweep, MaxEventsPerSweep); len(got) != 0 {
		t.Fatalf("sweep of a torn line = %d events, want none held", len(got))
	}
	appendLines(t, path, "")
	events := tailer.Sweep(MaxLinesPerSweep, MaxEventsPerSweep)
	if len(events) != 1 {
		t.Fatalf("sweep after the newline = %d events, want 1", len(events))
	}
}

func appendLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for _, line := range lines {
		if _, err := f.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestSweepRespectsEventCap pins A4: one sweep emits at most MaxEventsPerSweep,
// deferring the rest to later ticks rather than flooding the consumer.
func TestSweepRespectsEventCap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	var lines []string
	for range 30 {
		lines = append(lines, `{"v":1,"event":"stop","ts":"t"}`)
	}
	appendLines(t, path, lines...)
	tailer := NewTailer(path)
	first := tailer.Sweep(100, 16)
	if len(first) != 16 {
		t.Fatalf("first sweep = %d events, want 16 (event cap)", len(first))
	}
	second := tailer.Sweep(100, 16)
	if len(second) != 14 {
		t.Fatalf("second sweep = %d events, want the remaining 14", len(second))
	}
}

// TestSweepRespectsLineCap pins A5: one sweep consumes at most MaxLinesPerSweep
// lines, deferring the rest.
func TestSweepRespectsLineCap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	var lines []string
	for range 20 {
		lines = append(lines, `{"v":1,"event":"stop","ts":"t"}`)
	}
	appendLines(t, path, lines...)
	tailer := NewTailer(path)
	first := tailer.Sweep(10, 100)
	if len(first) != 10 {
		t.Fatalf("first sweep = %d events, want 10 (line cap)", len(first))
	}
	second := tailer.Sweep(10, 100)
	if len(second) != 10 {
		t.Fatalf("second sweep = %d events, want the remaining 10", len(second))
	}
}

// TestTailerResetsOffsetOnTruncate pins A6: when the file shrinks (rotation or
// truncation), the tailer restarts at zero instead of reading nothing forever.
func TestTailerResetsOffsetOnTruncate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	tailer := NewTailer(path)
	appendLines(t, path, `{"v":1,"event":"session_start","ts":"t"}`)
	if got := tailer.Sweep(MaxLinesPerSweep, MaxEventsPerSweep); len(got) != 1 {
		t.Fatalf("first sweep = %d events, want 1", len(got))
	}
	// Truncate to a shorter file carrying a different moment.
	if err := os.WriteFile(path, []byte(`{"v":1,"event":"stop","ts":"t"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := tailer.Sweep(MaxLinesPerSweep, MaxEventsPerSweep)
	if len(got) != 1 {
		t.Fatalf("post-truncate sweep = %d events, want 1 (offset reset)", len(got))
	}
	sys, ok := got[0].(agent.SystemEvent)
	if !ok || sys.Subtype != agent.SystemSubtypeHarnessLifecycle || sys.Message != agent.HarnessLifecycleStop {
		t.Fatalf("post-truncate event = %#v, want harness_lifecycle/stop", got[0])
	}
}

// TestSweepSkipsOversizeLine pins the M1 line cap: a line longer than
// maxRelayLineBytes is skipped (offset advances past it) without emitting,
// so a huge torn write never forces a huge allocation on every sweep.
func TestSweepSkipsOversizeLine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	// Valid-shaped but oversize: without the cap it would parse and emit.
	big := `{"v":1,"event":"stop","ts":"` + strings.Repeat("x", 5000) + `"}`
	appendLines(t, path, big, `{"v":1,"event":"session_start","ts":"t"}`)
	tailer := NewTailer(path)
	got := tailer.Sweep(MaxLinesPerSweep, MaxEventsPerSweep)
	if len(got) != 1 {
		t.Fatalf("sweep = %d events, want 1 (oversize skipped, valid delivered)", len(got))
	}
	// The valid line must be the session_start, proving the oversize was
	// skipped rather than emitted.
	sys, ok := got[0].(agent.SystemEvent)
	if !ok || sys.Subtype != agent.SystemSubtypeHarnessLifecycle || sys.Message != agent.HarnessLifecycleSessionStart {
		t.Fatalf("event = %#v, want harness_lifecycle/session_start", got[0])
	}
	// A second sweep is quiet: the offset advanced past both lines.
	if again := tailer.Sweep(MaxLinesPerSweep, MaxEventsPerSweep); len(again) != 0 {
		t.Fatalf("resweep = %d events, want none", len(again))
	}
}

// TestSweepDefersOversizeLinePastCap pins the cap checks inside the
// oversize-line branch: an oversize line met while a sweep cap is already
// reached is deferred (the offset does not advance past it), not consumed
// early. Dropping those checks consumes it in the first sweep and delivers
// the line after it one sweep too soon.
func TestSweepDefersOversizeLinePastCap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	big := `{"v":1,"event":"stop","ts":"` + strings.Repeat("x", 5000) + `"}`
	appendLines(t, path, `{"v":1,"event":"session_start","ts":"t"}`, big, `{"v":1,"event":"stop","ts":"t"}`)
	tailer := NewTailer(path)
	first := tailer.Sweep(1, 100)
	if len(first) != 1 {
		t.Fatalf("first sweep = %d events, want 1 (session_start)", len(first))
	}
	if sys, ok := first[0].(agent.SystemEvent); !ok || sys.Message != agent.HarnessLifecycleSessionStart {
		t.Fatalf("first event = %#v, want harness_lifecycle/session_start", first[0])
	}
	if second := tailer.Sweep(1, 100); len(second) != 0 {
		t.Fatalf("second sweep = %d events, want none (oversize deferred past the line cap)", len(second))
	}
	third := tailer.Sweep(1, 100)
	if len(third) != 1 {
		t.Fatalf("third sweep = %d events, want 1 (stop)", len(third))
	}
	if sys, ok := third[0].(agent.SystemEvent); !ok || sys.Message != agent.HarnessLifecycleStop {
		t.Fatalf("third event = %#v, want harness_lifecycle/stop", third[0])
	}
}

func TestRelayHealTable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		corrupt        func(t *testing.T, r *Relay, tailer *Tailer) (verifyUntouched func(t *testing.T))
		wantHealth     Health
		wantOffsetZero bool
		wantScriptOK   bool
	}{
		{
			name: "intact relay reports ok",
			corrupt: func(t *testing.T, r *Relay, tailer *Tailer) func(*testing.T) {
				appendLines(t, r.EventsPath(), `{"v":1,"event":"session_start","ts":"t"}`)
				if got := tailer.Sweep(MaxLinesPerSweep, MaxEventsPerSweep); len(got) != 1 {
					t.Fatalf("initial sweep = %d, want 1", len(got))
				}
				return nil
			},
			wantHealth:     HealthOK,
			wantOffsetZero: false,
			wantScriptOK:   true,
		},
		{
			name: "dir removed recreates dir and script and resets offset",
			corrupt: func(t *testing.T, r *Relay, tailer *Tailer) func(*testing.T) {
				appendLines(t, r.EventsPath(), `{"v":1,"event":"session_start","ts":"t"}`)
				_ = tailer.Sweep(MaxLinesPerSweep, MaxEventsPerSweep)
				if tailer.Offset() == 0 {
					t.Fatal("expected non-zero offset before dir removal")
				}
				if err := os.RemoveAll(r.Dir()); err != nil {
					t.Fatalf("remove relay dir: %v", err)
				}
				return nil
			},
			wantHealth:     HealthHealed,
			wantOffsetZero: true,
			wantScriptOK:   true,
		},
		{
			name: "script removed rewrites script",
			corrupt: func(t *testing.T, r *Relay, tailer *Tailer) func(*testing.T) {
				appendLines(t, r.EventsPath(), `{"v":1,"event":"session_start","ts":"t"}`)
				_ = tailer.Sweep(MaxLinesPerSweep, MaxEventsPerSweep)
				if err := os.Remove(r.ScriptPath()); err != nil {
					t.Fatalf("remove script: %v", err)
				}
				return nil
			},
			wantHealth:     HealthHealed,
			wantOffsetZero: false,
			wantScriptOK:   true,
		},
		{
			name: "script altered is detected and rewritten",
			corrupt: func(t *testing.T, r *Relay, tailer *Tailer) func(*testing.T) {
				appendLines(t, r.EventsPath(), `{"v":1,"event":"session_start","ts":"t"}`)
				_ = tailer.Sweep(MaxLinesPerSweep, MaxEventsPerSweep)
				if err := os.WriteFile(r.ScriptPath(), []byte("#!/bin/sh\necho tampered\n"), 0o600); err != nil {
					t.Fatalf("alter script: %v", err)
				}
				return nil
			},
			wantHealth:     HealthHealed,
			wantOffsetZero: false,
			wantScriptOK:   true,
		},
		{
			name: "events file removed resets tailer offset to zero",
			corrupt: func(t *testing.T, r *Relay, tailer *Tailer) func(*testing.T) {
				appendLines(t, r.EventsPath(), `{"v":1,"event":"session_start","ts":"t"}`)
				_ = tailer.Sweep(MaxLinesPerSweep, MaxEventsPerSweep)
				if tailer.Offset() == 0 {
					t.Fatal("expected non-zero offset before events removal")
				}
				if err := os.Remove(r.EventsPath()); err != nil {
					t.Fatalf("remove events: %v", err)
				}
				return nil
			},
			wantHealth:     HealthOK,
			wantOffsetZero: true,
			wantScriptOK:   true,
		},
		{
			name: "path replaced by symlink is refused without following",
			corrupt: func(t *testing.T, r *Relay, _ *Tailer) func(*testing.T) {
				target := t.TempDir()
				if err := os.RemoveAll(r.Dir()); err != nil {
					t.Fatalf("remove dir: %v", err)
				}
				if err := os.Symlink(target, r.Dir()); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				t.Cleanup(func() { _ = os.Remove(r.Dir()) })
				return func(t *testing.T) {
					t.Helper()
					info, err := os.Lstat(r.Dir())
					if err != nil {
						t.Fatalf("lstat symlink: %v", err)
					}
					if info.Mode()&os.ModeSymlink == 0 {
						t.Fatalf("expected symlink to remain untouched, got mode %v", info.Mode())
					}
					if _, err := os.Stat(filepath.Join(target, relayScriptFile)); !os.IsNotExist(err) {
						t.Fatalf("heal followed symlink and wrote script into target dir: err=%v", err)
					}
				}
			},
			wantHealth: HealthUnrecoverable,
		},
		{
			name: "path replaced by regular file is refused without overwriting",
			corrupt: func(t *testing.T, r *Relay, _ *Tailer) func(*testing.T) {
				if err := os.RemoveAll(r.Dir()); err != nil {
					t.Fatalf("remove dir: %v", err)
				}
				if err := os.WriteFile(r.Dir(), []byte("sentinel"), 0o600); err != nil {
					t.Fatalf("write file at dir path: %v", err)
				}
				t.Cleanup(func() { _ = os.Remove(r.Dir()) })
				return func(t *testing.T) {
					t.Helper()
					raw, err := os.ReadFile(r.Dir())
					if err != nil {
						t.Fatalf("read sentinel file: %v", err)
					}
					if string(raw) != "sentinel" {
						t.Fatalf("sentinel file modified: got %q, want %q", raw, "sentinel")
					}
				}
			},
			wantHealth: HealthUnrecoverable,
		},
		{
			name: "foreign-owned dir is refused without modifying",
			corrupt: func(t *testing.T, r *Relay, _ *Tailer) func(*testing.T) {
				if err := os.Remove(r.ScriptPath()); err != nil {
					t.Fatalf("remove script: %v", err)
				}
				r.ownerCheck = func(os.FileInfo) bool { return false }
				t.Cleanup(func() {
					r.ownerCheck = nil
					_ = r.Close()
				})
				return func(t *testing.T) {
					t.Helper()
					if _, err := os.Lstat(r.ScriptPath()); !os.IsNotExist(err) {
						t.Fatalf("heal wrote script into foreign-owned dir: err=%v", err)
					}
				}
			},
			wantHealth: HealthUnrecoverable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, err := New()
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			t.Cleanup(func() { _ = r.Close() })
			tailer := NewTailer(r.EventsPath())

			var verifyUntouched func(*testing.T)
			if tt.corrupt != nil {
				verifyUntouched = tt.corrupt(t, r, tailer)
			}

			_, res := tailer.HealAndSweep(r, MaxLinesPerSweep, MaxEventsPerSweep)
			if res.Health != tt.wantHealth {
				t.Fatalf("HealAndSweep health = %q (err=%v), want %q", res.Health, res.Err, tt.wantHealth)
			}
			if verifyUntouched != nil {
				verifyUntouched(t)
			}
			if tt.wantHealth == HealthUnrecoverable {
				if res.Err == nil {
					t.Fatal("expected non-nil error for unrecoverable relay")
				}
				return
			}

			if tt.wantOffsetZero && tailer.Offset() != 0 {
				t.Fatalf("tailer offset = %d, want 0", tailer.Offset())
			}
			if !tt.wantOffsetZero && tailer.Offset() == 0 {
				t.Fatal("tailer offset unexpectedly reset to 0")
			}

			if tt.wantScriptOK {
				dirInfo, err := os.Lstat(r.Dir())
				if err != nil {
					t.Fatalf("lstat dir: %v", err)
				}
				if !dirInfo.IsDir() || dirInfo.Mode().Perm() != 0o700 {
					t.Fatalf("dir mode = %v, want dir 0700", dirInfo.Mode())
				}
				scriptInfo, err := os.Lstat(r.ScriptPath())
				if err != nil {
					t.Fatalf("lstat script: %v", err)
				}
				if !scriptInfo.Mode().IsRegular() || scriptInfo.Mode().Perm() != 0o700 {
					t.Fatalf("script mode = %v, want regular 0700", scriptInfo.Mode())
				}
				gotScript := string(mustRead(t, r.ScriptPath()))
				if want := scriptSource(r.EventsPath()); gotScript != want {
					t.Fatalf("script content mismatch after heal:\ngot:\n%s\nwant:\n%s", gotScript, want)
				}

				// Run the healed script via /bin/sh and verify exit 0 + one appended line.
				cmd := exec.Command("/bin/sh", r.ScriptPath(), "stop") //nolint:gosec // test executes its own temp relay script
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("healed script failed: %v (out=%q)", err, out)
				}
				events, sweepRes := tailer.HealAndSweep(r, MaxLinesPerSweep, MaxEventsPerSweep)
				if sweepRes.Health != HealthOK {
					t.Fatalf("post-heal sweep health = %q, want ok", sweepRes.Health)
				}
				if len(events) != 1 {
					t.Fatalf("post-heal sweep emitted %d events, want 1", len(events))
				}
				sys, ok := events[0].(agent.SystemEvent)
				if !ok || sys.Subtype != agent.SystemSubtypeHarnessLifecycle || sys.Message != agent.HarnessLifecycleStop {
					t.Fatalf("post-heal event = %#v, want harness_lifecycle/stop", events[0])
				}

				// Healed relay still closes cleanly.
				if err := r.Close(); err != nil {
					t.Fatalf("Close after heal: %v", err)
				}
				if _, err := os.Lstat(r.Dir()); !os.IsNotExist(err) {
					t.Fatalf("relay dir still exists after Close: err=%v", err)
				}
			}
		})
	}
}
