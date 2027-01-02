package runner

import (
	"testing"

	"github.com/RenseiAI/donmai/attachclient"
)

func TestAttachStatusStep(t *testing.T) {
	t.Parallel()
	cases := []struct {
		state attachclient.AttachState
		want  string
	}{
		{attachclient.AttachLive, "running"},
		{attachclient.AttachRecovering, "attach-recovering"},
		{attachclient.AttachDegraded, "attach-degraded"},
	}
	for _, tc := range cases {
		if got := attachStatusStep(attachclient.AttachStatus{State: tc.state}); got != tc.want {
			t.Errorf("attachStatusStep(%q) = %q, want %q", tc.state, got, tc.want)
		}
	}
}
