package agent_test

import (
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
)

func TestNormalizeUpstreamError(t *testing.T) {
	t.Parallel()

	u := agent.NormalizeUpstreamError(429, "usage_limit", "Rate limited", "1777673400")
	if u == nil {
		t.Fatal("NormalizeUpstreamError returned nil for a structured error")
	}
	if u.HTTPStatus != 429 || u.ProviderCode != "usage_limit" || u.ProviderMessage != "Rate limited" || u.ResetAt != "2026-05-01T22:10:00Z" {
		t.Errorf("NormalizeUpstreamError = %+v", u)
	}

	// A bare message with no status, code, or reset time is not an
	// upstream error — the text already rides the event's Message.
	if got := agent.NormalizeUpstreamError(0, "", "just text", ""); got != nil {
		t.Errorf("NormalizeUpstreamError(message only) = %+v, want nil", got)
	}

	// Out-of-range statuses are dropped, not carried.
	if got := agent.NormalizeUpstreamError(99, "", "x", ""); got != nil {
		t.Errorf("NormalizeUpstreamError(status 99) = %+v, want nil", got)
	}

	// Bounds hold: the code and message are truncated.
	long := strings.Repeat("c", agent.MaxUpstreamProviderCodeLen+10)
	msg := strings.Repeat("m", agent.MaxUpstreamProviderMessageLen+10)
	bounded := agent.NormalizeUpstreamError(503, long, msg, "")
	if bounded == nil {
		t.Fatal("NormalizeUpstreamError returned nil for a bounded error")
	}
	if len([]rune(bounded.ProviderCode)) != agent.MaxUpstreamProviderCodeLen {
		t.Errorf("ProviderCode runes = %d, want %d", len([]rune(bounded.ProviderCode)), agent.MaxUpstreamProviderCodeLen)
	}
	if len([]rune(bounded.ProviderMessage)) != agent.MaxUpstreamProviderMessageLen {
		t.Errorf("ProviderMessage runes = %d, want %d", len([]rune(bounded.ProviderMessage)), agent.MaxUpstreamProviderMessageLen)
	}

	// Nil and empty canonicalize to absent so the wire field stays omitted.
	if agent.CanonicalUpstreamError(nil) != nil {
		t.Errorf("CanonicalUpstreamError(nil) != nil")
	}
	if agent.CanonicalUpstreamError(&agent.UpstreamError{}) != nil {
		t.Errorf("CanonicalUpstreamError(empty) != nil")
	}
	if got := agent.CanonicalUpstreamError(&agent.UpstreamError{HTTPStatus: 429}); got == nil || got.HTTPStatus != 429 {
		t.Errorf("CanonicalUpstreamError(429) = %+v, want status 429", got)
	}
}

func TestParseUpstreamError(t *testing.T) {
	t.Parallel()

	got := agent.ParseUpstreamError(map[string]any{
		"errorMessage": "Rate limited",
		"error":        map[string]any{"code": "usage_limit", "status": float64(429), "resetsAt": float64(1777673400)},
	})
	if got == nil {
		t.Fatal("ParseUpstreamError returned nil")
	}
	if got.HTTPStatus != 429 || got.ProviderCode != "usage_limit" || got.ProviderMessage != "Rate limited" || got.ResetAt != "2026-05-01T22:10:00Z" {
		t.Errorf("ParseUpstreamError = %+v", got)
	}

	// Only allowlisted keys are read: request bodies, headers, and
	// credentials never become an upstream error.
	if got := agent.ParseUpstreamError(map[string]any{
		"errorMessage": "Rate limited",
		"headers":      map[string]any{"authorization": "Bearer x"},
		"body":         "secret",
	}); got != nil {
		t.Errorf("ParseUpstreamError(allowlisted miss) = %+v, want nil", got)
	}

	// An envelope type is not a provider code: a result line without a
	// structured error stays nil.
	if got := agent.ParseUpstreamError(map[string]any{"type": "result", "subtype": "error_max_turns"}); got != nil {
		t.Errorf("ParseUpstreamError(type only) = %+v, want nil", got)
	}

	if agent.ParseUpstreamError(nil) != nil {
		t.Errorf("ParseUpstreamError(nil) != nil")
	}
}

// TestUpstreamResetTime: endpoints name the reset in several forms. The result
// is always RFC 3339 in UTC, or nothing.
func TestUpstreamResetTime(t *testing.T) {
	for reported, want := range map[string]string{
		"1777673400":                "2026-05-01T22:10:00Z",
		"1777673400.75":             "2026-05-01T22:10:00Z",
		"1777673400000":             "2026-05-01T22:10:00Z",
		" 2026-05-01T22:10:00Z ":    "2026-05-01T22:10:00Z",
		"2026-05-01T18:10:00-04:00": "2026-05-01T22:10:00Z",
		"2026-05-01T22:10:00.123Z":  "2026-05-01T22:10:00Z",
		"":                          "",
		"30":                        "", // A delay in seconds.
		"-1777673400":               "",
		"1e300":                     "",
		"NaN":                       "",
		"tomorrow":                  "",
		"retry after 30 seconds":    "",
		"10:10 PM":                  "",
	} {
		got := agent.NormalizeUpstreamError(429, "usage_limit", "", reported)
		if got.ResetAt != want {
			t.Errorf("%q: ResetAt = %q, want %q", reported, got.ResetAt, want)
		}
		if again := agent.CanonicalUpstreamError(got); again.ResetAt != want {
			t.Errorf("%q: normalized twice = %q, want %q", reported, again.ResetAt, want)
		}
	}
}

// TestParseUpstreamError_ResetTime: the first field that can be read counts. A
// wait counts from now when the field's name says that it is in seconds.
func TestParseUpstreamError_ResetTime(t *testing.T) {
	const at = "2026-05-01T22:10:00Z"
	for name, tc := range map[string]struct {
		fields map[string]any
		want   string
		wait   time.Duration
	}{
		"seconds":                   {fields: map[string]any{"resetsAt": float64(1777673400)}, want: at},
		"milliseconds":              {fields: map[string]any{"reset": int64(1777673400000)}, want: at},
		"text before a time":        {fields: map[string]any{"resetsAt": "soon", "reset_at": at}, want: at},
		"in the error":              {fields: map[string]any{"reset": "soon", "error": map[string]any{"resetAt": at}}, want: at},
		"a wait in seconds":         {fields: map[string]any{"retryAfterSeconds": float64(90)}, wait: 90 * time.Second},
		"a time before a wait":      {fields: map[string]any{"retry_after_seconds": 90, "resetsAt": at}, want: at},
		"a wait in an unknown unit": {fields: map[string]any{"retryAfter": float64(30)}},
		"no wait":                   {fields: map[string]any{"retryAfterSeconds": 0}},
		"a wait of years":           {fields: map[string]any{"retryAfterSeconds": 1777673400}},
		"text":                      {fields: map[string]any{"retryAfter": "retry after 30 seconds"}},
	} {
		tc.fields["status"] = 429
		before := time.Now().Truncate(time.Second)
		got := agent.ParseUpstreamError(tc.fields)
		if got == nil || got.HTTPStatus != 429 {
			t.Fatalf("%s: %+v, want the 429", name, got)
		}
		if tc.wait == 0 {
			if got.ResetAt != tc.want {
				t.Errorf("%s: ResetAt = %q, want %q", name, got.ResetAt, tc.want)
			}
			continue
		}
		reset, err := time.Parse(time.RFC3339, got.ResetAt)
		if err != nil || reset.Location() != time.UTC || reset.Before(before.Add(tc.wait)) || reset.After(time.Now().Add(tc.wait)) {
			t.Errorf("%s: ResetAt = %q (%v), want %v from now", name, got.ResetAt, err, tc.wait)
		}
	}
}
