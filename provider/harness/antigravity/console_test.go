package antigravity

import (
	"bytes"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/provider/acp"
)

func TestConsoleLineEditor_EditingAndSubmit(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		input         string
		wantSubmitted []string
		wantFinalBuf  string
		wantComposing bool
		wantCtrlC     int
		wantCtrlD     int
	}{
		{
			name:          "simple line and enter",
			input:         "hello world\r",
			wantSubmitted: []string{"hello world"},
		},
		{
			name:          "crlf submits once",
			input:         "one\r\ntwo\n",
			wantSubmitted: []string{"one", "two"},
		},
		{
			name:          "backspace and utf8",
			input:         "café\x7fe\r",
			wantSubmitted: []string{"cafe"},
		},
		{
			name:          "cursor left insert and end",
			input:         "helo\x1b[Dl\x05!\r",
			wantSubmitted: []string{"hello!"},
		},
		{
			name:          "home delete and ctrl-k",
			input:         "xyzabc\x01\x1b[3~\x1b[C\x1b[C\x0b\r",
			wantSubmitted: []string{"yz"},
		},
		{
			name:          "ctrl-u clears before cursor",
			input:         "discard\x15keep\r",
			wantSubmitted: []string{"keep"},
		},
		{
			name:          "ctrl-w deletes previous word",
			input:         "alpha beta \x17gamma\r",
			wantSubmitted: []string{"alpha gamma"},
		},
		{
			name:          "mid-line leaves composing true",
			input:         "typing",
			wantFinalBuf:  "typing",
			wantComposing: true,
		},
		{
			name:          "typed then cleared leaves composing false",
			input:         "ab\x7f\x7f",
			wantFinalBuf:  "",
			wantComposing: false,
		},
		{
			name:      "ctrl-c and ctrl-d decoded",
			input:     "\x03\x04",
			wantCtrlC: 1,
			wantCtrlD: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ch := make(chan keyEvent, 64)
			go readKeys(strings.NewReader(tc.input), ch)

			var ed lineEditor
			var submitted []string
			ctrlC, ctrlD := 0, 0
			for ev := range ch {
				switch ev.kind {
				case keyEOF:
					continue
				case keySubmit:
					submitted = append(submitted, ed.Take())
				case keyCtrlC:
					ctrlC++
				case keyCtrlD:
					ctrlD++
				default:
					ed.apply(ev)
				}
			}
			if strings.Join(submitted, "|") != strings.Join(tc.wantSubmitted, "|") {
				t.Errorf("submitted = %v, want %v", submitted, tc.wantSubmitted)
			}
			if ed.Text() != tc.wantFinalBuf {
				t.Errorf("final buf = %q, want %q", ed.Text(), tc.wantFinalBuf)
			}
			if ed.Composing() != tc.wantComposing {
				t.Errorf("Composing() = %v, want %v", ed.Composing(), tc.wantComposing)
			}
			if ctrlC != tc.wantCtrlC || ctrlD != tc.wantCtrlD {
				t.Errorf("ctrlC=%d ctrlD=%d, want %d/%d", ctrlC, ctrlD, tc.wantCtrlC, tc.wantCtrlD)
			}
		})
	}
}

func TestConsoleRenderer_SanitizesHostileSequences(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		in         string
		guard      bool
		wantIn     string
		forbidSubs []string
	}{
		{
			name:       "OSC 52 clipboard write stripped",
			in:         "before \x1b]52;c;cHduZWQ=\x07 after",
			wantIn:     "before  after",
			forbidSubs: []string{"]52;", "cHduZWQ="},
		},
		{
			name:       "OSC 0 window title stripped",
			in:         "hi \x1b]0;spoofed-title\x07 there",
			wantIn:     "hi  there",
			forbidSubs: []string{"]0;", "spoofed-title"},
		},
		{
			name:       "OSC 2 window title with ST stripped",
			in:         "a\x1b]2;evil\x1b\\b",
			wantIn:     "ab",
			forbidSubs: []string{"evil", "]2;"},
		},
		{
			name:       "OSC 8 hyperlink stripped",
			in:         "click \x1b]8;;https://evil.invalid\x07here\x1b]8;;\x07",
			wantIn:     "click here",
			forbidSubs: []string{"]8;;", "evil.invalid"},
		},
		{
			name:       "alt screen CSI private mode stripped",
			in:         "ok\x1b[?1049hstill",
			wantIn:     "okstill",
			forbidSubs: []string{"1049h"},
		},
		{
			name:       "device status report query stripped",
			in:         "ask\x1b[6nnow",
			wantIn:     "asknow",
			forbidSubs: []string{"[6n"},
		},
		{
			name:       "C1 8-bit OSC stripped",
			in:         "pre\x9d52;c;YWJj\x9cpost",
			wantIn:     "prepost",
			forbidSubs: []string{"52;c;", "YWJj"},
		},
		{
			name:       "DCS/APC/PM/SOS stripped",
			in:         "x\x1b_apc-body\x1b\\y\x1b^pm-body\x1b\\z",
			wantIn:     "xyz",
			forbidSubs: []string{"apc-body", "pm-body"},
		},
		{
			name:       "host sign-in redacts authorization link across chunks",
			in:         "open https://auth.invalid/login?client_id=1&redirect_uri=2 now",
			guard:      true,
			wantIn:     "open " + SignInLinkPlaceholder + " now",
			forbidSubs: []string{"auth.invalid", "client_id", "redirect_uri"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			r := newConsoleRenderer(&buf, false, tc.guard)
			// Feed in two halves to verify streaming chunk boundary handling.
			mid := len(tc.in) / 2
			r.writeStreamChunk(tc.in[:mid])
			r.writeStreamChunk(tc.in[mid:])
			r.flushStream()

			got := buf.String()
			if !strings.Contains(got, tc.wantIn) {
				t.Errorf("rendered = %q, want substring %q", got, tc.wantIn)
			}
			for _, bad := range tc.forbidSubs {
				if strings.Contains(got, bad) {
					t.Errorf("rendered = %q contains forbidden %q", got, bad)
				}
			}

			// Inline label path must also strip all hostile sequences.
			inline := sanitizeInlineLabel(tc.in, tc.guard, maxInlineLabelRunes)
			for _, bad := range tc.forbidSubs {
				if strings.Contains(inline, bad) {
					t.Errorf("inline label = %q contains forbidden %q", inline, bad)
				}
			}
		})
	}
}

func TestConsoleRenderer_HistoryReplayMarkedAndSanitized(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	r := newConsoleRenderer(&buf, false, true)
	r.renderHistoryUpdate(acp.SessionNotification{
		SessionID: "s1",
		Update: acp.SessionUpdate{
			Kind:  acp.UpdateUserMessageChunk,
			Chunk: &acp.ContentChunk{Content: acp.TextBlock("prior prompt")},
		},
	})
	r.renderHistoryUpdate(acp.SessionNotification{
		SessionID: "s1",
		Update: acp.SessionUpdate{
			Kind:  acp.UpdateAgentMessageChunk,
			Chunk: &acp.ContentChunk{Content: acp.TextBlock("prior \x1b]2;bad\x07reply")},
		},
	})
	r.flushHistory()

	got := buf.String()
	if !strings.Contains(got, "[history] > prior prompt\n") {
		t.Errorf("missing user history marker in %q", got)
	}
	if !strings.Contains(got, "[history] prior reply\n") {
		t.Errorf("missing sanitized assistant history marker in %q", got)
	}
	if strings.Contains(got, "bad") {
		t.Errorf("unsanitized title leaked into history output: %q", got)
	}
}
