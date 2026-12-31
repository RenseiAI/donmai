package agent

import (
	"errors"
	"reflect"
	"testing"
)

func TestTranscriptCompleteness_Known(t *testing.T) {
	t.Parallel()
	tests := []struct {
		level TranscriptCompleteness
		want  bool
	}{
		{TranscriptCompletenessComplete, true},
		{TranscriptCompletenessPartial, true},
		{TranscriptCompletenessNone, true},
		{"", false},
		{"unknown", false},
	}
	for _, tc := range tests {
		if got := tc.level.Known(); got != tc.want {
			t.Errorf("TranscriptCompleteness(%q).Known() = %v, want %v", tc.level, got, tc.want)
		}
	}
}

func TestComputeTranscriptCompleteness(t *testing.T) {
	t.Parallel()
	sampleEv := []Event{AssistantTextEvent{Text: "hello"}}
	tests := []struct {
		name          string
		supported     bool
		readErr       error
		events        []Event
		gaps          []string
		hadTailEvents bool
		wantLevel     TranscriptCompleteness
		wantHasGaps   bool
	}{
		{
			name:        "supported clean events is complete",
			supported:   true,
			events:      sampleEv,
			wantLevel:   TranscriptCompletenessComplete,
			wantHasGaps: false,
		},
		{
			name:        "supported events with gaps is partial",
			supported:   true,
			events:      sampleEv,
			gaps:        []string{"incomplete trailing record"},
			wantLevel:   TranscriptCompletenessPartial,
			wantHasGaps: true,
		},
		{
			name:        "supported no events no tail is none",
			supported:   true,
			wantLevel:   TranscriptCompletenessNone,
			wantHasGaps: false,
		},
		{
			name:          "supported read error with tail is partial",
			supported:     true,
			readErr:       errors.New("permission denied"),
			hadTailEvents: true,
			wantLevel:     TranscriptCompletenessPartial,
			wantHasGaps:   true,
		},
		{
			name:        "supported read error without tail is none",
			supported:   true,
			readErr:     errors.New("permission denied"),
			wantLevel:   TranscriptCompletenessNone,
			wantHasGaps: true,
		},
		{
			name:          "unsupported with tail is partial",
			supported:     false,
			hadTailEvents: true,
			wantLevel:     TranscriptCompletenessPartial,
			wantHasGaps:   true,
		},
		{
			name:          "unsupported without tail is none",
			supported:     false,
			hadTailEvents: false,
			wantLevel:     TranscriptCompletenessNone,
			wantHasGaps:   false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotLevel, gotGaps := ComputeTranscriptCompleteness(tc.supported, tc.readErr, tc.events, tc.gaps, tc.hadTailEvents)
			if gotLevel != tc.wantLevel {
				t.Errorf("level = %q, want %q (gaps=%v)", gotLevel, tc.wantLevel, gotGaps)
			}
			if !tc.supported && tc.hadTailEvents && (len(gotGaps) != 1 || gotGaps[0] != "adapter does not support post-stop transcript read; record contains live tail only") {
				t.Errorf("wrong unsupported adapter gap: %q", gotGaps)
			}
			if (len(gotGaps) > 0) != tc.wantHasGaps {
				t.Errorf("gaps = %v, wantHasGaps = %v", gotGaps, tc.wantHasGaps)
			}
		})
	}
}

func TestIsSupported_SessionMoveCapabilities(t *testing.T) {
	t.Parallel()
	caps := Capabilities{
		SupportsInterrupt:      true,
		SupportsTranscriptRead: true,
	}
	if !IsSupported(caps, CapInterrupt) {
		t.Error("IsSupported(CapInterrupt) = false, want true")
	}
	if !IsSupported(caps, CapTranscriptRead) {
		t.Error("IsSupported(CapTranscriptRead) = false, want true")
	}
	if IsSupported(Capabilities{}, CapInterrupt) {
		t.Error("zero caps IsSupported(CapInterrupt) = true, want false")
	}
	if IsSupported(Capabilities{}, CapTranscriptRead) {
		t.Error("zero caps IsSupported(CapTranscriptRead) = true, want false")
	}
	item := LostWorkItem{Kind: "tool_call", ToolUseID: "tu-1", ToolName: "bash", Reason: "interrupted_at_stop_bound"}
	if !reflect.DeepEqual(item.Kind, "tool_call") {
		t.Fatalf("unexpected LostWorkItem: %+v", item)
	}
}
