package acp_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/provider/acp"
)

// TestSessionModels: the older model listing decodes when it has the
// published shape, is nil when absent, and is an error (never a partial
// list) when malformed; a malformed listing does not fail session/new's
// decoding.
func TestSessionModels(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body string
		want       *acp.SessionModelState
		bad        bool
	}{
		{"absent", `{"sessionId":"s1"}`, nil, false},
		{"null", `{"sessionId":"s1","models":null}`, nil, false},
		{
			"listed", `{"sessionId":"s1","models":{"currentModelId":"a","availableModels":[{"modelId":"a","name":"A"},{"modelId":"b","name":"B","description":"d"}]}}`,
			&acp.SessionModelState{CurrentModelID: "a", AvailableModels: []acp.ModelInfo{{ModelID: "a", Name: "A"}, {ModelID: "b", Name: "B", Description: "d"}}}, false,
		},
		{"empty list", `{"sessionId":"s1","models":{"currentModelId":"a","availableModels":[]}}`, &acp.SessionModelState{CurrentModelID: "a", AvailableModels: []acp.ModelInfo{}}, false},
		{"wrong type", `{"sessionId":"s1","models":{"currentModelId":"a","availableModels":"a"}}`, nil, true},
		{"no list", `{"sessionId":"s1","models":{"currentModelId":"a"}}`, nil, true},
		{"no current", `{"sessionId":"s1","models":{"availableModels":[]}}`, nil, true},
		{"entry without id", `{"sessionId":"s1","models":{"currentModelId":"a","availableModels":[{"name":"A"}]}}`, nil, true},
		{"not an object", `{"sessionId":"s1","models":[1]}`, nil, true},
	} {
		var resp acp.NewSessionResponse
		if err := json.Unmarshal([]byte(tc.body), &resp); err != nil {
			t.Fatalf("%s: session/new result did not decode: %v", tc.name, err)
		}
		got, err := resp.Models()
		if (err != nil) != tc.bad {
			t.Fatalf("%s: err = %v, want error %v", tc.name, err, tc.bad)
		}
		if tc.bad && got != nil {
			t.Errorf("%s: a malformed listing returned %+v", tc.name, got)
		}
		gb, _ := json.Marshal(got)
		wb, _ := json.Marshal(tc.want)
		if string(gb) != string(wb) {
			t.Errorf("%s: models = %s, want %s", tc.name, gb, wb)
		}
	}
}

// TestSetModel: session/set_model carries the session and model ids, and
// an agent error reaches the caller.
func TestSetModel(t *testing.T) {
	t.Parallel()
	pa := newPipeAgent(t, nil)
	pa.initialize(`{}`)
	done := make(chan error, 1)
	go func() { done <- pa.client.SetModel(ctxT(t), "s1", "b") }()
	req := pa.recv()
	var params map[string]string
	_ = json.Unmarshal(req["params"], &params)
	if str(req["method"]) != acp.MethodSessionSetModel || params["sessionId"] != "s1" || params["modelId"] != "b" || len(params) != 2 {
		t.Fatalf("request = %v", req)
	}
	pa.send(`{"jsonrpc":"2.0","id":` + string(req["id"]) + `,"result":{}}`)
	if err := <-done; err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	go func() { done <- pa.client.SetModel(ctxT(t), "s1", "c") }()
	req = pa.recv()
	pa.send(`{"jsonrpc":"2.0","id":` + string(req["id"]) + `,"error":{"code":-32602,"message":"unknown model"}}`)
	var rpc *acp.RPCError
	if err := <-done; !errors.As(err, &rpc) || !strings.Contains(err.Error(), acp.MethodSessionSetModel) {
		t.Fatalf("SetModel error = %v", err)
	}
}
