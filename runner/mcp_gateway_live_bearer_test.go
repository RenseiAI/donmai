package runner

import (
	"testing"

	"github.com/RenseiAI/donmai/agent"
)

type liveBearerProvider struct {
	agent.Provider
	interactiveOnly bool
}

func (p liveBearerProvider) ReadsLiveMCPGatewayBearer(interactive bool) bool {
	return !p.interactiveOnly || interactive
}

type staticBearerProvider struct{ agent.Provider }

func TestHarnessReadsLiveMCPGatewayBearer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		provider    agent.Provider
		interactive bool
		tokenFile   string
		want        bool
	}{
		{"helper harness with token file", liveBearerProvider{}, false, "/tmp/token", true},
		{"interactive-only harness interactive", liveBearerProvider{interactiveOnly: true}, true, "/tmp/token", true},
		{"interactive-only harness headless", liveBearerProvider{interactiveOnly: true}, false, "/tmp/token", false},
		{"no token file", liveBearerProvider{}, true, " ", false},
		{"static harness", staticBearerProvider{}, true, "/tmp/token", false},
		{"nil provider", nil, true, "/tmp/token", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := harnessReadsLiveMCPGatewayBearer(tc.provider, tc.interactive, tc.tokenFile); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
