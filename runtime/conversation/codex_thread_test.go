package conversation

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeRollout(t *testing.T, home, id, meta string) string {
	t.Helper()
	path := filepath.Join(home, "sessions", "2026", "12", "17", "rollout-2026-12-17T00-00-00-"+id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(meta+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func sessionMeta(id, ts, cwd, source string) string {
	return `{"type":"session_meta","payload":{"id":"` + id + `","timestamp":"` + ts + `","cwd":"` + cwd + `","source":` + source + `}}`
}

// TestResolveCodexThread pins how a host finds the thread an interactive
// codex session created: the newest top-level thread of the session's cwd
// that started after the session did. Subagent threads, other worktrees
// and threads older than the session never match.
func TestResolveCodexThread(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	writeRollout(t, home, "old", sessionMeta("old", "2026-12-17T09:00:00Z", "/w/a", `"cli"`))
	writeRollout(t, home, "mine", sessionMeta("mine", "2026-12-17T10:00:05Z", "/w/a", `"cli"`))
	writeRollout(t, home, "newer-elsewhere", sessionMeta("newer-elsewhere", "2026-12-17T10:30:00Z", "/w/b", `"cli"`))
	writeRollout(t, home, "child", sessionMeta("child", "2026-12-17T10:40:00Z", "/w/a", `{"subagent":{"thread_spawn":{"parent_thread_id":"mine"}}}`))
	tests := []struct {
		name  string
		cwd   string
		since time.Time
		want  string
	}{
		{name: "the session's own thread", cwd: "/w/a", since: start, want: "mine"},
		{name: "another worktree", cwd: "/w/b", since: start, want: "newer-elsewhere"},
		{name: "no start bound picks the newest of the cwd", cwd: "/w/a", want: "mine"},
		{name: "nothing started after the session", cwd: "/w/a", since: start.Add(time.Hour)},
		{name: "unknown worktree", cwd: "/w/c", since: start},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := ResolveCodexThread(home, tc.cwd, tc.since)
			if got != tc.want || ok != (tc.want != "") {
				t.Errorf("ResolveCodexThread = %q, %v; want %q", got, ok, tc.want)
			}
		})
	}
}

// TestCodexThreadRetained pins the readability check for an adopted home.
func TestCodexThreadRetained(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writeRollout(t, home, "kept", sessionMeta("kept", "2026-12-17T10:00:00Z", "/w", `"cli"`))
	if !CodexThreadRetained(home, "kept") {
		t.Error("a present rollout reads as not retained")
	}
	if CodexThreadRetained(home, "gone") || CodexThreadRetained(filepath.Join(home, "missing"), "kept") || CodexThreadRetained("", "kept") {
		t.Error("a missing thread or home reads as retained")
	}
}
