package agent

import (
	"encoding/json"
	"testing"
)

// TestAttendance_DecodesOnlyTheClosedSet: a value this version does not know
// reads as not set and never fails the work item that carries it.
func TestAttendance_DecodesOnlyTheClosedSet(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]Attendance{
		`{}`:                            "",
		`{"attendance":null}`:           "",
		`{"attendance":""}`:             "",
		`{"attendance":"attended"}`:     AttendanceAttended,
		`{"attendance":"unattended"}`:   AttendanceUnattended,
		`{"attendance":"UNATTENDED"}`:   "",
		`{"attendance":"sometimes"}`:    "",
		`{"attendance":true}`:           "",
		`{"attendance":["unattended"]}`: "",
		`{"attendance":"unattended","attendance":"sometimes"}`: "",
	} {
		var got Spec
		if err := json.Unmarshal([]byte(raw), &got); err != nil || got.Attendance != want {
			t.Errorf("decode %s = %q, %v; want %q", raw, got.Attendance, err, want)
		}
	}
}
