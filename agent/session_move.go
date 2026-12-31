package agent

import (
	"context"
	"fmt"
	"strings"
)

// TranscriptCompleteness reports how complete the normalized conversation
// record is after a cooperative session-move stop.
type TranscriptCompleteness string

// Closed set of transcript completeness levels.
const (
	// TranscriptCompletenessComplete indicates every turn through the stop is
	// captured in the normalized record.
	TranscriptCompletenessComplete TranscriptCompleteness = "complete"
	// TranscriptCompletenessPartial indicates the record has known gaps,
	// listed alongside the result.
	TranscriptCompletenessPartial TranscriptCompleteness = "partial"
	// TranscriptCompletenessNone indicates no structured conversation record
	// exists (only the terminal recording, if any).
	TranscriptCompletenessNone TranscriptCompleteness = "none"
)

// Known reports whether c is one of the defined completeness levels.
func (c TranscriptCompleteness) Known() bool {
	switch c {
	case TranscriptCompletenessComplete, TranscriptCompletenessPartial, TranscriptCompletenessNone:
		return true
	default:
		return false
	}
}

// TranscriptReadResult is the normalized conversation output and completeness
// assessment produced by a PTY adapter's TranscriptReader at stop.
type TranscriptReadResult struct {
	Events       []Event                `json:"events,omitempty"`
	Completeness TranscriptCompleteness `json:"completeness"`
	Gaps         []string               `json:"gaps,omitempty"`
}

// TranscriptReader is the optional capability a PTY Handle implements when
// its adapter declares SupportsTranscriptRead and can read and normalize the
// harness's own transcript file(s) at stop.
type TranscriptReader interface {
	ReadTranscript(ctx context.Context) (TranscriptReadResult, error)
}

// Interruptible is the optional capability a Handle implements when its
// harness declares SupportsInterrupt and can cooperatively interrupt an
// active turn at a safe point without terminating the session immediately.
type Interruptible interface {
	Handle
	Interrupt(ctx context.Context) error
}

// CleanExiter is the optional capability a PTY Handle implements when the
// harness provides a clean exit path to flush its transcript before falling
// back to process signals on stop-bound expiry.
type CleanExiter interface {
	CleanExit(ctx context.Context) error
}

// TurnSignalSource is the optional capability a PTY Handle implements when
// its adapter observes turn-completed boundaries from the harness directly
// (preferred over terminal-quiet heuristics when present).
type TurnSignalSource interface {
	// TurnCompleted reports whether the harness is currently waiting at a
	// completed turn boundary and returns a channel notified when a turn
	// completes. A nil channel means no asynchronous signal is available.
	TurnCompleted() (waiting bool, ch <-chan struct{})
}

// LostWorkItem describes work interrupted when a cooperative session-move stop
// hits its stop bound (for example, an in-flight tool call that did not finish
// in time).
type LostWorkItem struct {
	Kind      string `json:"kind"`
	ToolUseID string `json:"toolUseId,omitempty"`
	ToolName  string `json:"toolName,omitempty"`
	Reason    string `json:"reason"`
}

// ComputeTranscriptCompleteness determines the closed completeness level
// (complete | partial | none) and explicit gap descriptions for a PTY stop.
func ComputeTranscriptCompleteness(
	supported bool,
	readErr error,
	events []Event,
	gaps []string,
	hadTailEvents bool,
) (TranscriptCompleteness, []string) {
	outGaps := make([]string, 0, len(gaps)+1)
	for _, g := range gaps {
		if trimmed := strings.TrimSpace(g); trimmed != "" {
			outGaps = append(outGaps, trimmed)
		}
	}
	if !supported {
		if hadTailEvents {
			outGaps = append(outGaps, "adapter does not support post-stop transcript read; record contains live tail only")
			return TranscriptCompletenessPartial, outGaps
		}
		return TranscriptCompletenessNone, outGaps
	}
	if readErr != nil {
		outGaps = append(outGaps, fmt.Sprintf("transcript read failed: %v", readErr))
		if hadTailEvents || len(events) > 0 {
			return TranscriptCompletenessPartial, outGaps
		}
		return TranscriptCompletenessNone, outGaps
	}
	if len(outGaps) > 0 {
		if len(events) == 0 && !hadTailEvents {
			return TranscriptCompletenessNone, outGaps
		}
		return TranscriptCompletenessPartial, outGaps
	}
	if len(events) > 0 {
		return TranscriptCompletenessComplete, nil
	}
	if hadTailEvents {
		outGaps = append(outGaps, "post-stop transcript read returned no events; falling back to live tail")
		return TranscriptCompletenessPartial, outGaps
	}
	return TranscriptCompletenessNone, nil
}
