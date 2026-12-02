package afcli

import (
	"encoding/json"
	"testing"

	"github.com/RenseiAI/donmai/daemon"
	"github.com/RenseiAI/donmai/runner"
)

const providerPolicyFixture = `{"contractVersion":"provider-policy/v1","digest":"d","provider":"anthropic","harness":"claude","loginType":"subscription","switches":{"append":"off"}}`

// A launch input that carries a provider policy block must never reach the
// runner without it, on any path from the session detail.
func TestProviderPolicySurvivesSessionDetailToRunner(t *testing.T) {
	reordered := `{"switches":{"append":"off"},"loginType":"subscription","harness":"claude","provider":"anthropic","digest":"d","contractVersion":"provider-policy/v1"}`
	payload := func(block string) []byte {
		doc := map[string]any{"sessionId": "sess-1"}
		if block != "" {
			doc["providerPolicy"] = json.RawMessage(block)
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	tests := []struct {
		name    string
		detail  daemon.SessionDetail
		want    bool
		wantErr bool
	}{
		{"no-payload path carries the mirror", daemon.SessionDetail{SessionID: "sess-1", ProviderPolicy: json.RawMessage(providerPolicyFixture)}, true, false},
		{"payload path carries the receipted block", daemon.SessionDetail{SessionID: "sess-1", OperationalPayload: payload(providerPolicyFixture)}, true, false},
		{"payload and mirror agree in any key order", daemon.SessionDetail{SessionID: "sess-1", OperationalPayload: payload(providerPolicyFixture), ProviderPolicy: json.RawMessage(reordered)}, true, false},
		{"mirror names a block the payload lacks", daemon.SessionDetail{SessionID: "sess-1", OperationalPayload: payload(""), ProviderPolicy: json.RawMessage(providerPolicyFixture)}, false, true},
		{"mirror differs from the payload", daemon.SessionDetail{SessionID: "sess-1", OperationalPayload: payload(providerPolicyFixture), ProviderPolicy: json.RawMessage(`{"digest":"other"}`)}, false, true},
		{"no block anywhere", daemon.SessionDetail{SessionID: "sess-1", OperationalPayload: payload("")}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			queued, err := detailToQueuedWork(&tt.detail)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v; wantErr %v", err, tt.wantErr)
			}
			if err == nil && (len(queued.ProviderPolicy) > 0) != tt.want {
				t.Fatalf("QueuedWork.ProviderPolicy = %q; want present=%v", queued.ProviderPolicy, tt.want)
			}
			if err == nil && tt.want && !runner.ProviderPolicyBlocksEqual(queued.ProviderPolicy, json.RawMessage(providerPolicyFixture)) {
				t.Fatalf("block changed on the way: %s", queued.ProviderPolicy)
			}
		})
	}
}
