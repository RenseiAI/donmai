package afcli

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/daemon"
)

// TestDetailToQueuedWork_Speed pins the speed leg of the dispatch bridge at
// the wire: resolvedProfile.speed and resolvedProfile.speedParam must decode
// onto daemon.SessionResolvedProfile and survive detailToQueuedWork into the
// runner profile, on both the resolvedProfile and the modelProfile paths.
// Without the daemon mirror fields the lenient decode drops both keys and the
// session silently runs at the standard tier.
func TestDetailToQueuedWork_Speed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		detailJSON string
		wantSpeed  agent.SpeedLevel
		wantParam  map[string]any
	}{
		{
			name:       "resolved profile speed and param",
			detailJSON: `{"sessionId":"s1","resolvedProfile":{"provider":"codex","speed":"fast","speedParam":{"service_tier":"priority"}}}`,
			wantSpeed:  agent.SpeedFast,
			wantParam:  map[string]any{"service_tier": "priority"},
		},
		{
			name:       "model profile dispatch keeps resolved speed",
			detailJSON: `{"sessionId":"s2","modelProfile":{"id":"mp_1","providerId":"codex","model":"m"},"resolvedProfile":{"provider":"codex","speed":"ultrafast"}}`,
			wantSpeed:  agent.SpeedUltrafast,
		},
		{
			name:       "absent speed stays absent",
			detailJSON: `{"sessionId":"s3","resolvedProfile":{"provider":"codex"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var d daemon.SessionDetail
			if err := json.Unmarshal([]byte(tc.detailJSON), &d); err != nil {
				t.Fatalf("decode detail: %v", err)
			}
			qw, err := detailToQueuedWork(&d)
			if err != nil {
				t.Fatalf("detailToQueuedWork: %v", err)
			}
			if qw.ResolvedProfile.Speed != tc.wantSpeed {
				t.Errorf("Speed = %q, want %q", qw.ResolvedProfile.Speed, tc.wantSpeed)
			}
			if !reflect.DeepEqual(qw.ResolvedProfile.SpeedParam, tc.wantParam) {
				t.Errorf("SpeedParam = %#v, want %#v", qw.ResolvedProfile.SpeedParam, tc.wantParam)
			}
		})
	}
}
