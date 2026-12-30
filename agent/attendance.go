package agent

import "encoding/json"

// Attendance says whether a person can answer the session's terminal. The
// control plane decides it, because only it knows how the session was
// requested. The zero value means that it said nothing.
//
// A session is attended unless it is marked [AttendanceUnattended], so that a
// control plane that predates the field, or sends a value this version does not
// know, never has a person's session refused.
type Attendance string

const (
	// AttendanceAttended marks a session that a person can answer.
	AttendanceAttended Attendance = "attended"
	// AttendanceUnattended marks a session that nobody watches. A question
	// at its terminal would wait unnoticed.
	AttendanceUnattended Attendance = "unattended"
)

// UnmarshalJSON never fails: any value outside the closed set, of any JSON
// type, reads as not set.
func (a *Attendance) UnmarshalJSON(raw []byte) error {
	*a = ""
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return nil //nolint:nilerr // an unknown value means attended, it does not refuse the work item
	}
	switch v := Attendance(value); v {
	case AttendanceAttended, AttendanceUnattended:
		*a = v
	}
	return nil
}
