package activityrelay

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/tempown"
)

// Relay event names, in the snake_case vocabulary the CLIs themselves use
// on the wire (codex hook_event_name values; claude matches them
// case-insensitively through the same four moments).
const (
	EventSessionStart      = "session_start"
	EventUserPromptSubmit  = "user_prompt_submit"
	EventStop              = "stop"
	EventPermissionRequest = "permission_request"
)

// relayEvents is the allowlist of moments a relay line may carry. Anything
// else is a foreign writer or a newer harness event this version does not
// map, and it is dropped rather than forwarded.
var relayEvents = map[string]struct{}{
	EventSessionStart:      {},
	EventUserPromptSubmit:  {},
	EventStop:              {},
	EventPermissionRequest: {},
}

// eventAliases maps the wire casings the CLIs report (claude's
// SessionStart, codex's sessionStart) to the canonical snake_case moment.
// The bundled script always writes the canonical form; this is for lines
// (or future harnesses) that carry a CLI-supplied variant.
var eventAliases = map[string]string{
	"sessionstart":      EventSessionStart,
	"userpromptsubmit":  EventUserPromptSubmit,
	"stop":              EventStop,
	"permissionrequest": EventPermissionRequest,
}

// ValidEvent reports whether name is one of the four lifecycle moments the
// relay maps to runner events.
func ValidEvent(name string) bool {
	_, ok := relayEvents[CanonicalEvent(name)]
	return ok
}

// CanonicalEvent trims name and folds it to the canonical snake_case
// moment, resolving either wire casing. Unknown names fold to their
// lowercase form and fail ValidEvent downstream.
func CanonicalEvent(name string) string {
	folded := strings.ToLower(strings.TrimSpace(name))
	if canonical, ok := eventAliases[strings.ReplaceAll(folded, "_", "")]; ok {
		return canonical
	}
	return folded
}

const (
	// relayScriptFile is the POSIX script every hook entry invokes.
	relayScriptFile = "activity-relay.sh"
	// relayEventsFile is the JSONL file the script appends to and the
	// harness tails.
	relayEventsFile = "events.jsonl"
	// relayScriptTimeoutSeconds bounds the hook from the CLI's side. The
	// script performs one append and exits; ten seconds is already
	// enormous for it, matching the notice channel's bound. An overrun
	// surfaces as a missing telemetry line, never as a stalled turn —
	// the CLI abandons the hook and continues the session.
	relayScriptTimeoutSeconds = 10
)

// Health describes the outcome of verifying and (if needed) healing a Relay.
type Health string

const (
	// HealthOK means the relay directory and script are present and match
	// expected content with no recreation needed.
	HealthOK Health = "ok"
	// HealthHealed means the relay directory or script was missing or
	// altered and was recreated or rewritten on this tick.
	HealthHealed Health = "healed"
	// HealthMissing means the relay directory or script could not be
	// recreated on this tick due to a transient or filesystem error.
	HealthMissing Health = "missing"
	// HealthUnrecoverable means the relay path is occupied by a symlink, a
	// non-directory, or an entry not owned by the current user, so the relay
	// refuses to follow or overwrite it.
	HealthUnrecoverable Health = "unrecoverable"
)

// HealResult summarizes one Relay.Heal attempt.
type HealResult struct {
	Health Health
	Err    error
}

// Relay owns one session's hook-telemetry drop: the relay script plus the
// JSONL file the hooks append to. The directory is private to the session
// (a temp dir, never the worktree) so the agent can neither read its own
// telemetry nor commit the hook definition by accident.
type Relay struct {
	dir string
	// ownerCheck overrides ownedByCurrentUserOS in unit tests so foreign
	// ownership can be exercised without elevated privileges.
	ownerCheck func(os.FileInfo) bool
}

// New creates the relay directory and writes the relay script into it.
func New() (*Relay, error) {
	dir, err := tempown.MkdirTemp("", tempown.PrefixActivityRelay)
	if err != nil {
		return nil, fmt.Errorf("activity relay: create dir: %w", err)
	}
	r := &Relay{dir: dir}
	script := scriptSource(filepath.Join(dir, relayEventsFile))
	if err := os.WriteFile(r.path(relayScriptFile), []byte(script), 0o700); err != nil { //nolint:gosec // the script is executed by the CLI; it is owner-only
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("activity relay: write script: %w", err)
	}
	return r, nil
}

// Dir returns the relay directory.
func (r *Relay) Dir() string { return r.dir }

// ScriptPath returns the relay script path for hook commands to invoke.
func (r *Relay) ScriptPath() string { return r.path(relayScriptFile) }

// EventsPath returns the JSONL file the hooks append to.
func (r *Relay) EventsPath() string { return r.path(relayEventsFile) }

// TimeoutSeconds is the per-hook timeout harnesses declare for telemetry
// entries.
func TimeoutSeconds() int { return relayScriptTimeoutSeconds }

func (r *Relay) path(name string) string { return filepath.Join(r.dir, name) }

func (r *Relay) isOwnedByCurrentUser(info os.FileInfo) bool {
	if r != nil && r.ownerCheck != nil {
		return r.ownerCheck(info)
	}
	return ownedByCurrentUserOS(info)
}

// Heal verifies that the relay directory and script exist at the exact
// original paths and that the script content matches scriptSource(EventsPath()).
// If either is missing or differs, it performs at most one recreate/rewrite
// attempt. It never follows a symlink planted at the relay or script path and
// refuses if the path exists but is not a directory owned by the current user.
func (r *Relay) Heal() HealResult {
	if r == nil || r.dir == "" {
		return HealResult{Health: HealthUnrecoverable, Err: errors.New("activity relay: relay directory is empty")}
	}
	healed := false
	dirInfo, err := os.Lstat(r.dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if mkErr := os.Mkdir(r.dir, 0o700); mkErr != nil {
			if errors.Is(mkErr, os.ErrExist) {
				if existing, lstatErr := os.Lstat(r.dir); lstatErr == nil {
					if res, ok := r.validateDirInfo(existing); !ok {
						return res
					}
				}
			}
			return HealResult{Health: HealthMissing, Err: fmt.Errorf("activity relay: recreate dir: %w", mkErr)}
		}
		dirInfo, err = os.Lstat(r.dir)
		if err != nil {
			return HealResult{Health: HealthMissing, Err: fmt.Errorf("activity relay: verify recreated dir: %w", err)}
		}
		if res, ok := r.validateDirInfo(dirInfo); !ok {
			return res
		}
		healed = true
	case err != nil:
		return HealResult{Health: HealthUnrecoverable, Err: fmt.Errorf("activity relay: stat dir: %w", err)}
	default:
		if res, ok := r.validateDirInfo(dirInfo); !ok {
			return res
		}
		if dirInfo.Mode().Perm() != 0o700 {
			if chErr := os.Chmod(r.dir, 0o700); chErr != nil { //nolint:gosec // relay directory requires owner-only 0700 permissions for traversal
				return HealResult{Health: HealthMissing, Err: fmt.Errorf("activity relay: chmod dir: %w", chErr)}
			}
			healed = true
		}
	}

	wantScript := scriptSource(r.EventsPath())
	scriptPath := r.ScriptPath()
	needWrite := false
	scriptInfo, err := os.Lstat(scriptPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		needWrite = true
	case err != nil:
		return HealResult{Health: HealthUnrecoverable, Err: fmt.Errorf("activity relay: stat script: %w", err)}
	default:
		if scriptInfo.Mode()&os.ModeSymlink != 0 {
			return HealResult{Health: HealthUnrecoverable, Err: errors.New("activity relay: script path is a symlink")}
		}
		if !scriptInfo.Mode().IsRegular() {
			return HealResult{Health: HealthUnrecoverable, Err: errors.New("activity relay: script path is not a regular file")}
		}
		if !r.isOwnedByCurrentUser(scriptInfo) {
			return HealResult{Health: HealthUnrecoverable, Err: errors.New("activity relay: script is not owned by current user")}
		}
		got, readErr := os.ReadFile(scriptPath) //nolint:gosec // scriptPath is inside the verified session-owned relay dir
		if readErr != nil || string(got) != wantScript || scriptInfo.Mode().Perm() != 0o700 {
			needWrite = true
		}
	}

	if needWrite {
		if writeErr := r.writeScriptAtomically(wantScript); writeErr != nil {
			return HealResult{Health: HealthMissing, Err: fmt.Errorf("activity relay: write script: %w", writeErr)}
		}
		healed = true
	}

	if healed {
		return HealResult{Health: HealthHealed}
	}
	return HealResult{Health: HealthOK}
}

func (r *Relay) validateDirInfo(info os.FileInfo) (HealResult, bool) {
	if info.Mode()&os.ModeSymlink != 0 {
		return HealResult{Health: HealthUnrecoverable, Err: errors.New("activity relay: dir path is a symlink")}, false
	}
	if !info.IsDir() {
		return HealResult{Health: HealthUnrecoverable, Err: errors.New("activity relay: dir path is not a directory")}, false
	}
	if !r.isOwnedByCurrentUser(info) {
		return HealResult{Health: HealthUnrecoverable, Err: errors.New("activity relay: dir is not owned by current user")}, false
	}
	return HealResult{}, true
}

func (r *Relay) writeScriptAtomically(content string) error {
	// Re-check dir immediately before writing so a concurrent swap to a
	// symlink is not followed.
	dirInfo, err := os.Lstat(r.dir)
	if err != nil {
		return fmt.Errorf("stat dir before write: %w", err)
	}
	if res, ok := r.validateDirInfo(dirInfo); !ok {
		return res.Err
	}
	tmp, err := os.CreateTemp(r.dir, ".activity-relay-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp script: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o700); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp script: %w", err)
	}
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp script: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp script: %w", err)
	}
	if err := os.Rename(tmpPath, r.ScriptPath()); err != nil {
		return fmt.Errorf("rename script: %w", err)
	}
	cleanupTmp = false
	return nil
}

// Close removes the relay directory. Idempotent. Refuses to remove a path
// that is no longer a directory owned by the current user (for example, a
// planted symlink or foreign-owned entry).
func (r *Relay) Close() error {
	if r == nil || r.dir == "" {
		return nil
	}
	info, err := os.Lstat(r.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("activity relay: stat dir for close: %w", err)
	}
	if res, ok := r.validateDirInfo(info); !ok {
		return fmt.Errorf("activity relay: refuse close: %w", res.Err)
	}
	if err := os.RemoveAll(r.dir); err != nil {
		return fmt.Errorf("activity relay: remove dir: %w", err)
	}
	return nil
}

// Command renders the hook command line for one lifecycle moment: the
// relay script invoked through /bin/sh with the canonical event name as
// its only argument. The event rides argv — never stdin parsing — so the
// script cannot misattribute a fire.
func (r *Relay) Command(event string) string {
	return "/bin/sh " + shellQuote(r.ScriptPath()) + " " + CanonicalEvent(event)
}

// scriptSource renders the relay script. It takes the events file by value
// and bakes the absolute path in, so the hook needs no environment: hook
// processes inherit whatever the CLI hands them.
//
// The script appends exactly one line — {"v":1,"event":<argv1>,"ts":<utc>}
// — and prints nothing. Hook stdin (prompt text, tool input) is deliberately
// discarded: the moment is the telemetry, never the payload, so no session
// content ever lands in the relay file. Either way the Go reader below
// decides what the line means; the shell never parses.
func scriptSource(eventsPath string) string {
	p := shellQuote(eventsPath)
	return `#!/bin/sh
# donmai activity-telemetry relay. Generated per session; do not edit.
# Observe-only: appends one JSON line per hook fire and prints nothing,
# so the CLI treats every fire as an abstention. Exits 0 on every path —
# a telemetry hook must never fail a turn, even when the disk is full.
# Hook stdin is discarded: the moment is the telemetry, never the payload.
set -u
event="${1:-}"
if [ -z "$event" ]; then exit 0; fi
out=` + p + `
ts="$(date -u +%FT%TZ 2>/dev/null || echo "")"
printf '{"v":1,"event":"%s","ts":"%s"}\n' "$event" "$ts" >>"$out" 2>/dev/null || true
exit 0
`
}

// shellQuote wraps s in single quotes for /bin/sh, escaping any embedded
// single quote.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Line is one parsed relay line.
type Line struct {
	// Event is the canonical lifecycle moment.
	Event string
	// Payload is the hook's stdin verbatim, or nil when the line carried
	// none or it was not JSON.
	Payload json.RawMessage
}

// ParseLine parses one relay file line. ok is false for blank lines,
// torn writes, foreign content, and events outside the allowlist — all
// ordinary states of a concurrently appended file, never errors. err is
// non-nil only when the line is structurally a relay line with an
// unreadable envelope.
func ParseLine(line []byte) (parsed Line, ok bool, err error) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return Line{}, false, nil
	}
	var envelope struct {
		V       int             `json:"v"`
		Event   string          `json:"event"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return Line{}, false, nil
	}
	if envelope.V != 1 {
		return Line{}, false, nil
	}
	event := CanonicalEvent(envelope.Event)
	if !ValidEvent(event) {
		return Line{}, false, nil
	}
	out := Line{Event: event}
	if len(bytes.TrimSpace(envelope.Payload)) > 0 {
		out.Payload = append(json.RawMessage(nil), envelope.Payload...)
	}
	return out, true, nil
}

// Tailer tracks the relay file read offset across sweeps. It is not safe
// for concurrent use; a single tailer goroutine owns it.
type Tailer struct {
	path   string
	offset int64
}

// NewTailer returns a tailer for path, typically Relay.EventsPath().
func NewTailer(path string) *Tailer { return &Tailer{path: path} }

// Offset returns the tailer's current byte offset in the events file.
func (t *Tailer) Offset() int64 { return t.offset }

// ResetOffset resets the tailer's read offset to 0.
func (t *Tailer) ResetOffset() { t.offset = 0 }

// HealAndSweep verifies and heals relay (at most one recreate/rewrite attempt)
// before sweeping events. A missing events.jsonl resets the tailer offset to 0.
// When the relay is missing or unrecoverable, no sweep is attempted against the
// compromised path.
func (t *Tailer) HealAndSweep(relay *Relay, maxLines, maxEvents int) ([]agent.Event, HealResult) {
	if relay == nil {
		return t.Sweep(maxLines, maxEvents), HealResult{Health: HealthOK}
	}
	res := relay.Heal()
	if res.Health == HealthUnrecoverable || res.Health == HealthMissing {
		return nil, res
	}
	if _, err := os.Lstat(t.path); errors.Is(err, os.ErrNotExist) {
		t.offset = 0
	}
	return t.Sweep(maxLines, maxEvents), res
}

// Sweep reads newly appended complete lines and maps each to the runner
// event for its moment. A torn trailing line stays unread until the
// writer completes it; the offset never advances past it. Caps bound one
// sweep so a burst defers to later ticks rather than flooding the
// consumer.
func (t *Tailer) Sweep(maxLines, maxEvents int) []agent.Event {
	linfo, lerr := os.Lstat(t.path)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			t.offset = 0
		}
		return nil
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return nil
	}
	f, err := os.Open(t.path) //nolint:gosec // path is the harness's own relay dir
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			t.offset = 0
			return nil
		}
		return nil
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil
	}
	if info.Size() < t.offset {
		t.offset = 0
	}
	if info.Size() == t.offset {
		return nil
	}
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return nil
	}
	var events []agent.Event
	// Bounded reader: a foreign or torn writer must never force an
	// unbounded allocation. Lines longer than maxRelayLineBytes are
	// skipped (offset advances past them) without emitting.
	reader := bufio.NewReaderSize(f, maxRelayLineBytes+2)
	lines := 0
	for {
		raw, err := reader.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			// Oversize line: the buffer filled without a newline.
			// Respect the sweep caps before consuming it, so a burst
			// still defers to later ticks rather than flooding.
			if maxLines > 0 && lines >= maxLines {
				return events
			}
			if maxEvents > 0 && len(events) >= maxEvents {
				return events
			}
			skipped := len(raw)
			complete := false
			for {
				chunk, e := reader.ReadSlice('\n')
				skipped += len(chunk)
				if e == nil {
					complete = true
					break
				}
				if e == bufio.ErrBufferFull {
					continue
				}
				// EOF or another error: the oversize line is torn
				// (writer never finished it). Advance past the partial
				// so the next sweep does not re-read it at full cost.
				break
			}
			// Skip without emitting, whether complete or torn: an
			// oversize line is never telemetry this version maps.
			_ = complete
			t.offset += int64(skipped)
			lines++
			continue
		}
		if len(raw) == 0 {
			return events
		}
		if len(raw) > 0 && raw[len(raw)-1] != '\n' {
			// A torn trailing line stays unread until the writer completes
			// it; the offset does not advance past it.
			return events
		}
		if maxLines > 0 && lines >= maxLines {
			return events
		}
		if maxEvents > 0 && len(events) >= maxEvents {
			return events
		}
		lines++
		if parsed, ok, _ := ParseLine(raw); ok {
			events = append(events, agent.HarnessLifecycleEvent(parsed.Event))
		}
		t.offset += int64(len(raw))
		if err != nil {
			return events
		}
	}
}

// maxRelayLineBytes caps one relay line. The bundled script writes under
// 200 bytes; anything longer is a foreign writer. Oversize lines are skipped
// (offset advances past them) without emitting, so a huge torn write never
// forces a huge allocation on every sweep.
const maxRelayLineBytes = 4096

// RelayPollInterval is the cadence at which harness tailers re-read the
// relay file. One second keeps lifecycle markers near-live without
// measurable IO pressure.
const RelayPollInterval = time.Second

// MaxLinesPerSweep bounds how many new relay lines one sweep consumes,
// and MaxEventsPerSweep bounds how many runner events it emits.
const (
	MaxLinesPerSweep  = 100
	MaxEventsPerSweep = 16
)
