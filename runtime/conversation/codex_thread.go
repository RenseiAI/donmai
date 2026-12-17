package conversation

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// codexThreadStartSkew is how far before the recorded session start a
// thread's own start may be stamped and still belong to the session.
const codexThreadStartSkew = time.Minute

// codexSessionMeta is the opening session_meta record of a codex rollout.
type codexSessionMeta struct {
	ID       string
	Cwd      string
	Started  time.Time
	Subagent bool
}

// readCodexSessionMeta reads the first session_meta record of a rollout
// file. Only the first lines are read: codex writes it once, first.
func readCodexSessionMeta(path string) (codexSessionMeta, bool) {
	f, err := os.Open(path) //nolint:gosec // G304: a rollout file under a codex home this host owns.
	if err != nil {
		return codexSessionMeta{}, false
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for lines := 0; lines < 8 && scanner.Scan(); lines++ {
		var line struct {
			Type      string `json:"type"`
			Timestamp string `json:"timestamp"`
			Payload   struct {
				ID        string          `json:"id"`
				Timestamp string          `json:"timestamp"`
				Cwd       string          `json:"cwd"`
				Source    json.RawMessage `json:"source"`
			} `json:"payload"`
		}
		if json.Unmarshal(scanner.Bytes(), &line) != nil || line.Type != "session_meta" {
			continue
		}
		meta := codexSessionMeta{ID: strings.TrimSpace(line.Payload.ID), Cwd: line.Payload.Cwd}
		for _, stamp := range []string{line.Payload.Timestamp, line.Timestamp} {
			if t, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
				meta.Started = t
				break
			}
		}
		// A subagent-spawned thread names its parent under source.subagent;
		// a top-level session carries a plain string source.
		meta.Subagent = bytes.Contains(line.Payload.Source, []byte(`"subagent"`))
		return meta, meta.ID != ""
	}
	return codexSessionMeta{}, false
}

// sameDir reports whether a and b name one directory, literally or after
// resolving symlinks.
func sameDir(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

// ResolveCodexThread returns the id of the newest top-level codex thread
// under codexHome's sessions/ whose session_meta names cwd (when cwd is
// set) and started at or after since (when since is set). It is how a host
// learns the thread an interactive codex session created, and how an
// operator's pre-existing codex home is matched to its conversation.
func ResolveCodexThread(codexHome, cwd string, since time.Time) (string, bool) {
	if codexHome == "" {
		return "", false
	}
	var best codexSessionMeta
	var bestMod time.Time
	_ = filepath.WalkDir(filepath.Join(codexHome, "sessions"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil //nolint:nilerr // an unreadable entry is not a candidate.
		}
		name := d.Name()
		if !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
			return nil
		}
		meta, ok := readCodexSessionMeta(path)
		if !ok || meta.Subagent {
			return nil
		}
		if cwd != "" && !sameDir(meta.Cwd, cwd) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil //nolint:nilerr // a vanished file is not a candidate.
		}
		started := meta.Started
		if started.IsZero() {
			started = info.ModTime()
		}
		if !since.IsZero() && started.Before(since.Add(-codexThreadStartSkew)) {
			return nil
		}
		meta.Started = started
		if best.ID == "" || started.After(best.Started) || (started.Equal(best.Started) && info.ModTime().After(bestMod)) {
			best, bestMod = meta, info.ModTime()
		}
		return nil
	})
	return best.ID, best.ID != ""
}

// CodexThreadRetained reports whether codexHome still holds a readable
// rollout of thread id.
func CodexThreadRetained(codexHome, id string) bool {
	if codexHome == "" || id == "" {
		return false
	}
	found := false
	_ = filepath.WalkDir(filepath.Join(codexHome, "sessions"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || found || !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), "-"+id+".jsonl") {
			return nil //nolint:nilerr // only a readable match counts.
		}
		if f, err := os.Open(path); err == nil { //nolint:gosec // G304: a rollout file under the named codex home.
			_ = f.Close()
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}
