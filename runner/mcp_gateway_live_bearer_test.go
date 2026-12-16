package runner

import (
	"testing"

	"github.com/RenseiAI/donmai/agent"
)

type liveBearerProvider struct {
	agent.Provider
	kept string
}

func (p liveBearerProvider) KeptLiveMCPGatewayBearer(tokenFile string) bool {
	return tokenFile == p.kept
}

type staticBearerProvider struct{ agent.Provider }

func TestHarnessKeptLiveMCPGatewayBearer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		provider  agent.Provider
		tokenFile string
		want      bool
	}{
		{"harness kept the helper", liveBearerProvider{kept: "/tmp/token"}, "/tmp/token", true},
		{"harness fell back to a static header", liveBearerProvider{kept: "/tmp/other"}, "/tmp/token", false},
		{"no token file", liveBearerProvider{kept: " "}, " ", false},
		{"static harness", staticBearerProvider{}, "/tmp/token", false},
		{"nil provider", nil, "/tmp/token", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := harnessKeptLiveMCPGatewayBearer(tc.provider, tc.tokenFile); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
