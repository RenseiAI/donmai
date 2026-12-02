package gateway_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/gateway"
	"github.com/RenseiAI/donmai/gateway/costfeed"
)

// finishReading is how a client of one surface reads the end of a turn the
// gateway served.
type finishReading struct {
	outcome finishOutcome
	detail  string
}

type finishOutcome string

const (
	// readSuccess: the reply says the model ended the turn on its own terms
	// (a documented normal or truncating finish).
	readSuccess finishOutcome = "success"
	// readAbnormal: the reply carries an explicit failure the client's wire
	// format documents (an error status, error object or failed terminal).
	readAbnormal finishOutcome = "abnormal"
	// readSilent: the reply ends with neither, leaving the client to guess.
	readSilent finishOutcome = "silent"
)

// finishDriver sends one exchange through a surface whose upstream replies
// at upstreamURL, and reports how that surface's client reads the turn's end.
type finishDriver func(t *testing.T, g *gateway.Gateway, upstreamURL string, stream bool) finishReading

// finishDrivers holds one driver per surface the gateway serves. A surface
// added to gateway.SupportedSurfaces without a driver fails the conformance
// test, so no surface ships without proving it never reports an abnormal
// end as a clean finish.
var finishDrivers = map[string]finishDriver{
	"openai-chat":      chatFinishReading,
	"openai-responses": responsesFinishReading,
}

// chatNormalFinishes are the documented Chat finish reasons a client reads as
// the model ending the turn.
var chatNormalFinishes = map[string]bool{"stop": true, "tool_calls": true, "length": true, "content_filter": true}

func chatFinishReading(t *testing.T, g *gateway.Gateway, upstreamURL string, stream bool) finishReading {
	t.Helper()
	b := bindSession(t, g, "finish-chat", "pi", "key", upstreamURL, "fixture-model")
	resp := chatRequest(t, b, stream)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if resp.StatusCode != http.StatusOK {
		return finishReading{readAbnormal, resp.Status + " " + body}
	}
	type reply struct {
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			FinishReason *string `json:"finish_reason"`
			Delta        struct {
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	payloads := []string{body}
	if stream {
		payloads = nil
		for _, line := range strings.Split(body, "\n") {
			if p, ok := strings.CutPrefix(line, "data: "); ok && p != "[DONE]" {
				payloads = append(payloads, p)
			}
		}
	}
	finished := false
	for _, p := range payloads {
		var r reply
		if err := json.Unmarshal([]byte(p), &r); err != nil {
			t.Fatalf("client reply %s: %v", p, err)
		}
		if len(r.Error) > 0 && string(r.Error) != "null" {
			// A client may drop the content of a chunk that carries an error.
			for _, c := range r.Choices {
				if c.Delta.Content != "" {
					t.Errorf("error chunk carries content %q: %s", c.Delta.Content, p)
				}
			}
			if stream && !strings.Contains(body, "partial answer") {
				t.Errorf("abnormal stream lost the content before it: %s", body)
			}
			return finishReading{readAbnormal, "error object: " + p}
		}
		for _, c := range r.Choices {
			if c.FinishReason == nil || *c.FinishReason == "" {
				continue
			}
			if !chatNormalFinishes[*c.FinishReason] {
				return finishReading{readAbnormal, "finish_reason " + *c.FinishReason}
			}
			finished = true
		}
	}
	if !finished {
		return finishReading{readSilent, body}
	}
	return finishReading{readSuccess, body}
}

func responsesFinishReading(t *testing.T, g *gateway.Gateway, upstreamURL string, stream bool) finishReading {
	t.Helper()
	b := bindResponses(t, g, "finish-responses", "key", upstreamURL, false)
	status, body := responseRequest(t, b, `{"model":"fixture-model",`+userInput+`,"stream":`+boolStr(stream)+`}`)
	if status != http.StatusOK {
		return finishReading{readAbnormal, http.StatusText(status) + " " + body}
	}
	if stream {
		kind, st := terminalEvent(t, body)
		return finishReading{responsesOutcome(strings.TrimPrefix(kind, "response.")), kind + " " + st}
	}
	var r struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("client reply %s: %v", body, err)
	}
	return finishReading{responsesOutcome(r.Status), "status " + r.Status}
}

// responsesOutcome reads a Responses status (or terminal event suffix).
func responsesOutcome(status string) finishOutcome {
	switch status {
	case "completed", "incomplete":
		return readSuccess
	case "failed":
		return readAbnormal
	default:
		return readSilent
	}
}

// Upstream Chat replies ending a turn each way.
func finishReply(finish string) string {
	return `{` + realChatEnv + `,"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"partial answer"},"logprobs":null,"finish_reason":` + finish + `}],` + realChatUsage + `}`
}

func finishStream(finish string) string {
	return realChatStream(
		realChatChunk(`{"role":"assistant","content":"partial answer"}`, "null"),
		realChatChunk(`{}`, finish),
	)
}

// TestGatewayAbnormalFinishConformance drives every surface the gateway
// serves, streaming and not, against an upstream that ends the turn with a
// known, an error, an unknown and a missing finish reason, and a reply that
// is cut off before it ends. Only the known finish may read as success; every
// other ending must carry an explicit failure the client's wire documents,
// never end silently.
func TestGatewayAbnormalFinishConformance(t *testing.T) {
	cases := []struct {
		name          string
		reply, stream string
		want          finishOutcome
	}{
		{"known_stop", finishReply(`"stop"`), finishStream("stop"), readSuccess},
		// Documented provider aliases read as the class they document.
		{"alias_eos", finishReply(`"eos"`), finishStream("eos"), readSuccess},
		{"alias_model_length", finishReply(`"model_length"`), finishStream("model_length"), readSuccess},
		{"alias_upper_case", finishReply(`"STOP"`), finishStream("MAX_TOKENS"), readSuccess},
		{"error", finishReply(`"error"`), finishStream("error"), readAbnormal},
		{"unknown", finishReply(`"vendor_specific_end"`), finishStream("resource_exhausted"), readAbnormal},
		{"unknown_on_content", finishReply(`"vendor_specific_end"`), realChatStream(realChatChunk(`{"role":"assistant","content":"partial answer"}`, "vendor_specific_end")), readAbnormal},
		{"missing", finishReply(`null`), realChatStream(realChatChunk(`{"role":"assistant","content":"partial answer"}`, "null")), readAbnormal},
		{"cut_off", finishReply(`"stop"`)[:60], realChatChunk(`{"role":"assistant","content":"partial answer"}`, "null"), readAbnormal},
	}
	for _, surface := range gateway.SupportedSurfaces() {
		drive, ok := finishDrivers[surface]
		if !ok {
			t.Errorf("surface %q has no finish conformance driver", surface)
			continue
		}
		for _, tc := range cases {
			for _, stream := range []bool{false, true} {
				mode := "json"
				body := tc.reply
				if stream {
					mode, body = "sse", tc.stream
				}
				t.Run(surface+"/"+tc.name+"/"+mode, func(t *testing.T) {
					ts, _ := replyServer(t, body)
					g := startGateway(t, &costfeed.MemorySink{})
					got := drive(t, g, ts.URL, stream)
					if got.outcome != tc.want {
						t.Errorf("client reads %s, want %s: %s", got.outcome, tc.want, got.detail)
					}
				})
			}
		}
	}
}
