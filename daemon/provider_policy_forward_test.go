package daemon

import (
	"encoding/json"
	"strings"
	"testing"
)

// The provider policy block on a poll item must reach the session detail and
// the receipted operational payload: dropping it on either would run a
// governed session ungoverned.
func TestPollItemForwardsProviderPolicy(t *testing.T) {
	const block = `{"contractVersion":"provider-policy/v1","digest":"d","provider":"p","harness":"h","loginType":"l","switches":{"append":"off"}}`
	var item PollWorkItem
	if err := json.Unmarshal([]byte(`{"sessionId":"s1","providerPolicy":`+block+`}`), &item); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(item.OperationalPayload), `"providerPolicy"`) {
		t.Fatalf("operational payload lost the block: %s", item.OperationalPayload)
	}
	detail := PollItemToSessionDetail(item, nil, "http://platform", "token", "worker")
	var got, want any
	if err := json.Unmarshal(detail.ProviderPolicy, &got); err != nil {
		t.Fatalf("session detail lost the block: %q (%v)", detail.ProviderPolicy, err)
	}
	_ = json.Unmarshal([]byte(block), &want)
	if gb, _ := json.Marshal(got); string(gb) != func() string { b, _ := json.Marshal(want); return string(b) }() {
		t.Fatalf("block changed: %s", detail.ProviderPolicy)
	}
}
