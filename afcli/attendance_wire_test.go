package afcli

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/daemon"
	"github.com/RenseiAI/donmai/runner"
)

// TestAttendanceReachesTheRunner carries the field through every hop: the poll
// decode, the session detail as a worker reads it, and the runner's work item,
// both from the receipted payload and from the detail's own fields. A work item
// without the field, or with an unknown value, arrives without one.
func TestAttendanceReachesTheRunner(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		member string
		want   agent.Attendance
	}{
		"attended":     {`,"attendance":"attended"`, agent.AttendanceAttended},
		"unattended":   {`,"attendance":"unattended"`, agent.AttendanceUnattended},
		"missing":      {"", ""},
		"null":         {`,"attendance":null`, ""},
		"empty":        {`,"attendance":""`, ""},
		"unknown":      {`,"attendance":"sometimes"`, ""},
		"wrong case":   {`,"attendance":"Unattended"`, ""},
		"a boolean":    {`,"attendance":false`, ""},
		"not a scalar": {`,"attendance":{"by":"nobody"}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			raw := []byte(`{"sessionId":"s","mode":"interactive","resolvedProfile":{}` + tc.member + `}`)
			var item daemon.PollWorkItem
			if err := json.Unmarshal(raw, &item); err != nil || item.Attendance != tc.want {
				t.Fatalf("poll item = %q, %v; want %q", item.Attendance, err, tc.want)
			}
			served, err := json.Marshal(daemon.PollItemToSessionDetail(item, nil, "", "", "")) //nolint:gosec // G117: test fixture without a token
			if err != nil {
				t.Fatal(err)
			}
			var detail daemon.SessionDetail
			if err := json.Unmarshal(served, &detail); err != nil || detail.Attendance != tc.want {
				t.Fatalf("session detail = %q, %v; want %q", detail.Attendance, err, tc.want)
			}
			receipted, err := detailToQueuedWork(&detail)
			if err != nil || receipted.Attendance != tc.want {
				t.Fatalf("work item from the receipted payload = %q, %v; want %q", receipted.Attendance, err, tc.want)
			}
			detail.OperationalPayload = nil
			work, err := detailToQueuedWork(&detail)
			if err != nil || work.Attendance != tc.want {
				t.Fatalf("work item from the detail = %q, %v; want %q", work.Attendance, err, tc.want)
			}
			// The admission digest covers the field, and is unchanged without it.
			canonical, err := runner.CanonicalOperationalPayload(work)
			if err != nil {
				t.Fatal(err)
			}
			if got := bytes.Contains(canonical, []byte("attendance")); got != (tc.want != "") {
				t.Errorf("projection carries the field = %v for %q: %s", got, tc.want, canonical)
			}
			if tc.member == "" && !bytes.Equal(canonical, item.OperationalPayload) {
				t.Errorf("projection without the field changed:\n%s\n%s", canonical, item.OperationalPayload)
			}
		})
	}
}
