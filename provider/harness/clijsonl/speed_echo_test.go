package clijsonl

import (
	"testing"

	"github.com/RenseiAI/donmai/agent"
)

// TestLineMapper_SpeedEcho pins the effective-settings echo of the served
// speed: emitted only after a speed was recorded, only for a result line
// that reports usage.speed, and always ahead of the result it describes.
func TestLineMapper_SpeedEcho(t *testing.T) {
	t.Parallel()
	served := []byte(`{"type":"result","subtype":"success","is_error":false,"usage":{"speed":"fast"},"fast_mode_state":"on"}`)
	fellBack := []byte(`{"type":"result","subtype":"success","is_error":false,"usage":{"speed":"standard"},"fast_mode_state":"on"}`)
	noSpeed := []byte(`{"type":"result","subtype":"success","is_error":false,"usage":{}}`)
	failed := []byte(`{"type":"result","subtype":"error_during_execution","is_error":true,"usage":{"speed":"standard"}}`)
	cases := []struct {
		name      string
		requested string
		line      []byte
		want      *agent.EffectiveSetting
	}{
		{name: "nothing recorded", line: served},
		{name: "served fast", requested: "fast", line: served, want: &agent.EffectiveSetting{Setting: agent.InstructionSpeed, Requested: "fast", Applied: "fast", Evidence: agent.EvidenceNativeEcho}},
		{name: "fell back", requested: "fast", line: fellBack, want: &agent.EffectiveSetting{Setting: agent.InstructionSpeed, Requested: "fast", Applied: "standard", Evidence: agent.EvidenceNativeEcho, Mismatch: true}},
		{name: "failed turn still echoes", requested: "fast", line: failed, want: &agent.EffectiveSetting{Setting: agent.InstructionSpeed, Requested: "fast", Applied: "standard", Evidence: agent.EvidenceNativeEcho, Mismatch: true}},
		{name: "no usage speed", requested: "fast", line: noSpeed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var m LineMapper
			m.RecordRequestedSpeed(tc.requested)
			events := m.MapLine(tc.line)
			if tc.want == nil {
				if len(events) != 1 {
					t.Fatalf("events = %#v, want only the result", events)
				}
				return
			}
			if len(events) != 2 {
				t.Fatalf("events = %#v, want the echo then the result", events)
			}
			echo, ok := events[0].(agent.EffectiveSettingsEvent)
			if !ok {
				t.Fatalf("first event = %T, want the echo ahead of the result", events[0])
			}
			if _, ok := events[1].(agent.ResultEvent); !ok {
				t.Fatalf("second event = %T, want the result", events[1])
			}
			if len(echo.Settings) != 1 || echo.Settings[0] != *tc.want {
				t.Fatalf("echo = %+v, want %+v", echo.Settings, *tc.want)
			}
		})
	}
	// A cleared record stops the echo.
	var m LineMapper
	m.RecordRequestedSpeed("fast")
	m.RecordRequestedSpeed("")
	if events := m.MapLine(served); len(events) != 1 {
		t.Fatalf("cleared record still echoed: %#v", events)
	}
	// Non-result lines never echo.
	m.RecordRequestedSpeed("fast")
	if events := m.MapLine([]byte(`{"type":"system","subtype":"init","session_id":"s"}`)); len(events) != 1 {
		t.Fatalf("init line echoed: %#v", events)
	}
}
