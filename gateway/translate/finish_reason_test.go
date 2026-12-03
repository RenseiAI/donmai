package translate

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/gateway/ir"
)

// The upstream finish fixtures below cover a known, an unknown and a missing
// finish in each translator's decode direction; the encode test classifies
// every canonical finish (and the empty one) in each encode direction.

const finishUsage = `"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}`

func TestFinishDecode_Chat(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       ir.FinishReason
	}{
		{"known_stop", `{"choices":[{"index":0,"message":{"role":"assistant","content":"a"},"finish_reason":"stop"}],` + finishUsage + `}`, ir.FinishStop},
		{"known_tool_calls", `{"choices":[{"index":0,"message":{"role":"assistant"},"finish_reason":"tool_calls"}]}`, ir.FinishToolCalls},
		{"known_length", `{"choices":[{"index":0,"message":{"role":"assistant"},"finish_reason":"length"}]}`, ir.FinishLength},
		{"known_content_filter", `{"choices":[{"index":0,"message":{"role":"assistant"},"finish_reason":"content_filter"}]}`, ir.FinishContentFilter},
		{"alias_eos", `{"choices":[{"index":0,"message":{"role":"assistant","content":"a"},"finish_reason":"eos"}]}`, ir.FinishStop},
		{"alias_model_length", `{"choices":[{"index":0,"message":{"role":"assistant","content":"a"},"finish_reason":"model_length"}]}`, ir.FinishLength},
		{"alias_tool_use", `{"choices":[{"index":0,"message":{"role":"assistant"},"finish_reason":"tool_use"}]}`, ir.FinishToolCalls},
		{"upper_case", `{"choices":[{"index":0,"message":{"role":"assistant","content":"a"},"finish_reason":" STOP "}]}`, ir.FinishStop},
		{"error", `{"choices":[{"index":0,"message":{"role":"assistant"},"finish_reason":"error"}]}`, ir.FinishError},
		{"unknown", `{"choices":[{"index":0,"message":{"role":"assistant","content":"a"},"finish_reason":"vendor_specific_end"}]}`, ir.FinishUnknown},
		{"missing_null", `{"choices":[{"index":0,"message":{"role":"assistant","content":"a"},"finish_reason":null}]}`, ir.FinishUnknown},
		{"missing_key", `{"choices":[{"index":0,"message":{"role":"assistant","content":"a"}}]}`, ir.FinishUnknown},
		{"missing_empty", `{"choices":[{"index":0,"message":{"role":"assistant","content":"a"},"finish_reason":""}]}`, ir.FinishUnknown},
		{"missing_no_choices", `{"choices":[],` + finishUsage + `}`, ir.FinishUnknown},
		{"error_object", `{"error":{"message":"overloaded"},"choices":[{"index":0,"message":{"role":"assistant"},"finish_reason":"stop"}]}`, ir.FinishError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := DecodeResponse([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if resp.FinishReason != tc.want {
				t.Errorf("DecodeResponse finish = %q, want %q", resp.FinishReason, tc.want)
			}
		})
	}
}

func TestFinishDecode_ChatStream(t *testing.T) {
	for _, tc := range []struct {
		name, chunk string
		want        ir.FinishReason
	}{
		{"known_stop", `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, ir.FinishStop},
		{"known_length", `{"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`, ir.FinishLength},
		{"alias_eos", `{"choices":[{"index":0,"delta":{},"finish_reason":"eos"}]}`, ir.FinishStop},
		{"alias_model_length", `{"choices":[{"index":0,"delta":{},"finish_reason":"model_length"}]}`, ir.FinishLength},
		{"upper_case", `{"choices":[{"index":0,"delta":{},"finish_reason":"MAX_TOKENS"}]}`, ir.FinishLength},
		{"error", `{"choices":[{"index":0,"delta":{},"finish_reason":"error"}]}`, ir.FinishError},
		{"unknown", `{"choices":[{"index":0,"delta":{},"finish_reason":"resource_exhausted"}]}`, ir.FinishUnknown},
		// A chunk without a finish is a mid-stream chunk, not a terminal: the
		// surface decides a stream that ends without one (see surface tests).
		{"missing_mid_stream", `{"choices":[{"index":0,"delta":{"content":"a"},"finish_reason":null}]}`, ""},
		{"error_object", `{"error":{"message":"overloaded","code":"server_error"}}`, ir.FinishError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delta, done, err := DecodeStreamChunk([]byte(tc.chunk))
			if err != nil || done {
				t.Fatalf("decode: done=%v err=%v", done, err)
			}
			if delta.Finish != tc.want {
				t.Errorf("DecodeStreamChunk finish = %q, want %q", delta.Finish, tc.want)
			}
		})
	}
}

const responsesFinishUsage = `"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}`

func TestFinishDecode_Responses(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       ir.FinishReason // "" = refused
	}{
		{"known_completed", `{"id":"r","status":"completed",` + responsesFinishUsage + `}`, ir.FinishStop},
		{"known_incomplete_length", `{"id":"r","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},` + responsesFinishUsage + `}`, ir.FinishLength},
		{"known_incomplete_filter", `{"id":"r","status":"incomplete","incomplete_details":{"reason":"content_filter"},` + responsesFinishUsage + `}`, ir.FinishContentFilter},
		{"unknown_incomplete_reason", `{"id":"r","status":"incomplete","incomplete_details":{"reason":"interrupted"},` + responsesFinishUsage + `}`, ""},
		{"unknown_status", `{"id":"r","status":"cancelled",` + responsesFinishUsage + `}`, ""},
		{"failed", `{"id":"r","status":"failed",` + responsesFinishUsage + `}`, ""},
		{"missing_status", `{"id":"r",` + responsesFinishUsage + `}`, ""},
		{"missing_incomplete_reason", `{"id":"r","status":"incomplete",` + responsesFinishUsage + `}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := DecodeResponsesResponse([]byte(tc.body))
			if tc.want == "" {
				if err == nil {
					t.Fatalf("decoded abnormal reply as finish %q; want a refusal", resp.FinishReason)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if resp.FinishReason != tc.want {
				t.Errorf("finish = %q, want %q", resp.FinishReason, tc.want)
			}
		})
	}
}

func TestFinishDecode_ResponsesStream(t *testing.T) {
	for _, tc := range []struct {
		name, event string
		want        ir.FinishReason // "" = refused
	}{
		{"known_completed", `{"type":"response.completed","response":{"id":"r","status":"completed",` + responsesFinishUsage + `}}`, ir.FinishStop},
		{"known_completed_tool_call", `{"type":"response.completed","response":{"id":"r","status":"completed","output":[{"type":"function_call","id":"fc","call_id":"c","name":"f","arguments":"{}","status":"completed"}],` + responsesFinishUsage + `}}`, ir.FinishToolCalls},
		{"known_incomplete_length", `{"type":"response.incomplete","response":{"id":"r","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},` + responsesFinishUsage + `}}`, ir.FinishLength},
		{"unknown_incomplete_reason", `{"type":"response.incomplete","response":{"id":"r","status":"incomplete","incomplete_details":{"reason":"interrupted"},` + responsesFinishUsage + `}}`, ""},
		{"failed", `{"type":"response.failed","response":{"id":"r","status":"failed"}}`, ""},
		{"missing_incomplete_reason", `{"type":"response.incomplete","response":{"id":"r","status":"incomplete",` + responsesFinishUsage + `}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev, err := DecodeResponsesStreamEvent([]byte(tc.event))
			if tc.want == "" {
				if err == nil {
					t.Fatalf("decoded abnormal terminal %+v; want a refusal", ev)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if ev.Response == nil || ev.Response.FinishReason != tc.want {
				t.Fatalf("terminal finish = %+v, want %q", ev.Response, tc.want)
			}
			// The decoded terminal re-encodes as the same terminal.
			if _, err := EncodeResponsesStreamEvent(ev); err != nil {
				t.Errorf("re-encode %s: %v", ev.Kind, err)
			}
		})
	}
}

// TestFinishEncode_AllTranslators classifies every canonical finish, and the
// empty one, in every encode direction: a normal finish keeps its documented
// wire value, and an abnormal one (error, unknown, missing) never encodes as
// a clean stop on any surface, streaming or not.
func TestFinishEncode_AllTranslators(t *testing.T) {
	cases := []struct {
		finish         ir.FinishReason
		chatFinish     string // non-streaming chat finish_reason; "" = refused with ErrAbnormalFinish
		chunkFinish    string // streaming chat terminal chunk finish_reason
		chunkError     bool   // the terminal chunk carries the error object
		respStatus     string // non-streaming responses status
		respTerminal   string // streaming responses terminal the finish encodes as
		respIncomplete string // incomplete_details.reason
	}{
		{ir.FinishStop, "stop", "stop", false, "completed", "response.completed", ""},
		{ir.FinishToolCalls, "tool_calls", "tool_calls", false, "completed", "response.completed", ""},
		{ir.FinishLength, "length", "length", false, "incomplete", "response.incomplete", "max_output_tokens"},
		{ir.FinishContentFilter, "content_filter", "content_filter", false, "incomplete", "response.incomplete", "content_filter"},
		{ir.FinishError, "", "error", true, "failed", "", ""},
		{ir.FinishUnknown, "", "error", true, "failed", "", ""},
		{"", "", "", false, "failed", "", ""}, // missing
	}
	if len(cases) != len(ir.FinishReasons())+1 {
		t.Fatalf("%d cases, want one per canonical finish (%d) plus the missing one", len(cases), len(ir.FinishReasons()))
	}
	covered := map[ir.FinishReason]bool{}
	for _, tc := range cases {
		covered[tc.finish] = true
	}
	for _, f := range ir.FinishReasons() {
		if !covered[f] {
			t.Fatalf("canonical finish %q has no case", f)
		}
	}
	for _, tc := range cases {
		name := string(tc.finish)
		if name == "" {
			name = "missing"
		}
		t.Run(name, func(t *testing.T) {
			if tc.finish.Normal() != (tc.chatFinish != "") {
				t.Fatalf("Normal() = %v disagrees with the case table", tc.finish.Normal())
			}
			resp := ir.Response{Model: "m", Content: []ir.Part{{Kind: ir.PartText, Text: "partial"}}, FinishReason: tc.finish, Usage: ir.Usage{TokensIn: 1, TokensOut: 1}, UsageReported: true}

			// Chat, non-streaming.
			body, err := EncodeResponse(resp, "id", 1)
			if tc.chatFinish == "" {
				if !errors.Is(err, ErrAbnormalFinish) {
					t.Errorf("chat EncodeResponse = %s, %v; want ErrAbnormalFinish", body, err)
				}
			} else {
				var cr ChatResponse
				if err != nil || json.Unmarshal(body, &cr) != nil || cr.Choices[0].FinishReason == nil || *cr.Choices[0].FinishReason != tc.chatFinish {
					t.Errorf("chat EncodeResponse = %s, %v; want finish_reason %q", body, err, tc.chatFinish)
				}
			}

			// Chat, streaming terminal chunk (only a terminal delta has a finish).
			if tc.finish != "" {
				chunk, err := EncodeStreamChunk(ir.StreamDelta{Finish: tc.finish}, "id", "m", 1)
				var cr ChatResponse
				if err != nil || json.Unmarshal(chunk, &cr) != nil || cr.Choices[0].FinishReason == nil {
					t.Fatalf("chat EncodeStreamChunk = %s, %v", chunk, err)
				}
				if got := *cr.Choices[0].FinishReason; got != tc.chunkFinish || (cr.Error != nil) != tc.chunkError {
					t.Errorf("chat terminal chunk = %s; want finish_reason %q, error object %v", chunk, tc.chunkFinish, tc.chunkError)
				}
				// The chat decoder reads the chunk back as the same class.
				back, _, err := DecodeStreamChunk(chunk)
				if err != nil || back.Finish.Normal() != tc.finish.Normal() {
					t.Errorf("chat chunk round trip finish = %q, %v; want normal=%v", back.Finish, err, tc.finish.Normal())
				}
			}

			// Responses, non-streaming.
			body, err = EncodeResponsesResponse(resp, "r")
			var wire struct {
				Error *struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
				Status            string `json:"status"`
				IncompleteDetails *struct {
					Reason string `json:"reason"`
				} `json:"incomplete_details"`
			}
			if err != nil || json.Unmarshal(body, &wire) != nil || wire.Status != tc.respStatus {
				t.Errorf("responses EncodeResponsesResponse = %s, %v; want status %q", body, err, tc.respStatus)
			}
			if (tc.respStatus == "failed") != (wire.Error != nil) {
				t.Errorf("responses %s reply error object = %+v", tc.respStatus, wire.Error)
			}
			if tc.respIncomplete != "" && (wire.IncompleteDetails == nil || wire.IncompleteDetails.Reason != tc.respIncomplete) {
				t.Errorf("responses incomplete_details = %+v, want %q", wire.IncompleteDetails, tc.respIncomplete)
			}

			// Responses, streaming terminal: a finish encodes only as the
			// terminal its status names; an abnormal one is never completed.
			for _, kind := range []string{"response.completed", "response.incomplete"} {
				ev := ir.ResponsesStreamEvent{Kind: kind, ResponseID: "r", Usage: &ir.Usage{TokensIn: 1, TokensOut: 1}, Response: &ir.Response{Model: "m", FinishReason: tc.finish}}
				_, err := EncodeResponsesStreamEvent(ev)
				if (err == nil) != (kind == tc.respTerminal) {
					t.Errorf("responses %s terminal with finish %q: err=%v, want encodable only as %q", kind, tc.finish, err, tc.respTerminal)
				}
			}
		})
	}
}

// transientPattern samples the phrases coding-agent clients match to retry a
// transient stream failure (a dropped or cut-off stream).
var transientPattern = regexp.MustCompile(`(?i)ended without|terminated|timed? out|timeout|connection|retry|disconnected|cut short|provider finish_reason: error|ended the response before`)

// TestStreamFailureMessages pins which terminal a client may retry: a stream
// cut off before any finish reads as a transient drop, while a finish the
// model or upstream reported as abnormal does not.
func TestStreamFailureMessages(t *testing.T) {
	var cut, abnormal ChatResponse
	raw, err := EncodeStreamCutOff("id", "m", 1)
	if err != nil || json.Unmarshal(raw, &cut) != nil || cut.Error == nil {
		t.Fatalf("cut-off terminal = %s, %v", raw, err)
	}
	if !transientPattern.MatchString(cut.Error.Message) || *cut.Choices[0].FinishReason != "error" {
		t.Errorf("cut-off terminal %s must read as a transient drop", raw)
	}
	for _, f := range []ir.FinishReason{ir.FinishError, ir.FinishUnknown} {
		raw, err := EncodeStreamChunk(ir.StreamDelta{Finish: f}, "id", "m", 1)
		if err != nil || json.Unmarshal(raw, &abnormal) != nil || abnormal.Error == nil {
			t.Fatalf("abnormal terminal = %s, %v", raw, err)
		}
		if transientPattern.MatchString(abnormal.Error.Message) {
			t.Errorf("abnormal %q terminal %s reads as a transient drop", f, raw)
		}
	}
}

// captureLog routes the default logger to a buffer for one test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func logRecords(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

// TestUnknownFinishLogIsBounded pins that the raw upstream value is logged
// once, cut to the bound, and never with the reply around it.
func TestUnknownFinishLogIsBounded(t *testing.T) {
	buf := captureLog(t)
	long := strings.Repeat("x", 5000)
	if _, err := DecodeResponse([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"secret reply text"},"finish_reason":"` + long + `"}]}`)); err != nil {
		t.Fatal(err)
	}
	recs := logRecords(t, buf)
	if len(recs) != 1 {
		t.Fatalf("%d log records, want 1: %s", len(recs), buf)
	}
	if got, _ := recs[0]["finish_reason"].(string); got != long[:maxLoggedFinish] {
		t.Errorf("logged finish_reason has %d bytes, want the %d-byte bound", len(got), maxLoggedFinish)
	}
	if strings.Contains(buf.String(), "secret reply text") {
		t.Errorf("log carries the reply: %s", buf)
	}
}

// TestUnknownFinishLoggedOncePerStream pins that a stream repeating an
// unknown finish logs it once, so the upstream cannot set the log volume.
func TestUnknownFinishLoggedOncePerStream(t *testing.T) {
	buf := captureLog(t)
	var d ChatStreamDecoder
	for i := 0; i < 3; i++ {
		delta, _, err := d.Decode([]byte(`{"choices":[{"index":0,"delta":{},"finish_reason":"vendor_specific_end"}]}`))
		if err != nil || delta.Finish != ir.FinishUnknown {
			t.Fatalf("decode: %+v, %v", delta, err)
		}
	}
	if recs := logRecords(t, buf); len(recs) != 1 || recs[0]["finish_reason"] != "vendor_specific_end" {
		t.Errorf("stream logged %d records, want 1 naming the value: %s", len(recs), buf)
	}
}
