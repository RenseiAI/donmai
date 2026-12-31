package afclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFollowupWire(t *testing.T) {
	const input = `{"platformGateway":true,"interactive":true,"endpointBound":true,"requireSameAccount":true}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]bool{}
		if r.Method == "POST" {
			var fields map[string]any
			if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
				t.Error(err)
			}
			for k, v := range fields {
				body[k] = v == true
			}
		} else {
			for k, v := range r.URL.Query() {
				body[k] = v[0] == "true"
			}
		}
		if !body["platformGateway"] || !body["interactive"] || !body["endpointBound"] || !body["requireSameAccount"] {
			t.Error("missing launch inputs")
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	c := NewDaemonClientFromURL(srv.URL)
	var req SessionResumeRequest
	var opts ConversationDiagnoseOptions
	if json.Unmarshal([]byte(input), &req) != nil || json.Unmarshal([]byte(input), &opts) != nil {
		t.Fatal("options")
	}
	if _, err := c.ResumeSessionPreflight(t.Context(), "pred", req); err != nil {
		t.Error(err)
	}
	if _, err := c.DiagnoseConversation("pred", opts); err != nil {
		t.Error(err)
	}
}
