package claude

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
)

func TestInteractiveHandle_ReadTranscript(t *testing.T) {
	t.Parallel()

	t.Run("complete transcript normalizes events", func(t *testing.T) {
		t.Parallel()
		hook := &stopHookChannel{createdAt: time.Now().Add(-time.Minute)}
		dir := t.TempDir()
		transcript := filepath.Join(dir, "session.jsonl")
		lines := []string{
			conversationLine(t, map[string]any{
				"uuid":      "u-1",
				"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
				"type":      "assistant",
				"message": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": "Inspecting repository."},
						{"type": "tool_use", "id": "tool-1", "name": "Read", "input": map[string]any{"file_path": "main.go"}},
					},
				},
			}),
			conversationLine(t, map[string]any{
				"uuid":      "u-2",
				"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
				"type":      "user",
				"message": map[string]any{
					"content": []map[string]any{
						{"type": "tool_result", "tool_use_id": "tool-1", "content": "package main"},
					},
				},
			}),
		}
		if err := os.WriteFile(transcript, []byte(lines[0]+"\n"+lines[1]+"\n"), 0o600); err != nil {
			t.Fatalf("write transcript: %v", err)
		}
		hook.noteTranscript(transcript)

		h := &interactiveHandle{notices: hook}
		res, err := h.ReadTranscript(context.Background())
		if err != nil {
			t.Fatalf("ReadTranscript: %v", err)
		}
		if res.Completeness != agent.TranscriptCompletenessComplete {
			t.Fatalf("Completeness = %q, want %q (gaps=%v)", res.Completeness, agent.TranscriptCompletenessComplete, res.Gaps)
		}
		if len(res.Events) != 3 {
			t.Fatalf("len(Events) = %d, want 3 (%#v)", len(res.Events), res.Events)
		}
	})

	t.Run("torn trailing record reports partial completeness", func(t *testing.T) {
		t.Parallel()
		hook := &stopHookChannel{createdAt: time.Now().Add(-time.Minute)}
		dir := t.TempDir()
		transcript := filepath.Join(dir, "session.jsonl")
		valid := conversationLine(t, map[string]any{
			"uuid":      "u-3",
			"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
			"type":      "assistant",
			"message": map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": "Before flush cut."},
				},
			},
		})
		if err := os.WriteFile(transcript, []byte(valid+"\n{\"uuid\":\"cut"), 0o600); err != nil {
			t.Fatalf("write transcript: %v", err)
		}
		hook.noteTranscript(transcript)

		h := &interactiveHandle{notices: hook}
		res, err := h.ReadTranscript(context.Background())
		if err != nil {
			t.Fatalf("ReadTranscript: %v", err)
		}
		if res.Completeness != agent.TranscriptCompletenessPartial {
			t.Fatalf("Completeness = %q, want %q", res.Completeness, agent.TranscriptCompletenessPartial)
		}
		if err := os.WriteFile(transcript, []byte(valid+"\n{\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		damaged, err := h.ReadTranscript(t.Context())
		if err != nil || damaged.Completeness != agent.TranscriptCompletenessPartial {
			t.Errorf("newline damage: %q, %v", damaged.Completeness, err)
		}
		if len(res.Gaps) == 0 {
			t.Fatal("expected non-empty Gaps for truncated trailing record")
		}
	})

	t.Run("no transcript reports none completeness", func(t *testing.T) {
		t.Parallel()
		h := &interactiveHandle{notices: &stopHookChannel{createdAt: time.Now()}}
		res, err := h.ReadTranscript(context.Background())
		if err != nil {
			t.Fatalf("ReadTranscript: %v", err)
		}
		if res.Completeness != agent.TranscriptCompletenessNone {
			t.Fatalf("Completeness = %q, want %q", res.Completeness, agent.TranscriptCompletenessNone)
		}
	})
}

func TestTranscriptLiteralDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "app[dev]")
	sub := filepath.Join(dir, "session", "subagents")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(dir, "session.jsonl")
	for _, path := range []string{main, filepath.Join(sub, "child.jsonl")} {
		line := conversationLine(t, map[string]any{"uuid": filepath.Base(path), "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "type": "assistant", "message": map[string]any{"content": []map[string]any{{"type": "text", "text": "hello"}}}})
		if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hook := &stopHookChannel{createdAt: time.Now().Add(-time.Minute)}
	hook.noteTranscript(main)
	h := &interactiveHandle{notices: hook}
	res, err := h.ReadTranscript(t.Context())
	if err != nil || len(res.Events) != 2 || res.Completeness != agent.TranscriptCompletenessComplete {
		t.Errorf("literal read got %d events, level %s, err %v", len(res.Events), res.Completeness, err)
	}
	if err := os.Rename(sub, sub+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sub, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err = h.ReadTranscript(t.Context())
	if err != nil || len(res.Gaps) == 0 || res.Completeness != agent.TranscriptCompletenessPartial {
		t.Errorf("listing failure got %d gaps, level %s, err %v", len(res.Gaps), res.Completeness, err)
	}
}
