package antigravity

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The refusal table. Every row ends the session or the usage reading with
// a typed condition and is never retried, on this sign-in or another:
//
//	signal                                         condition
//	TOS_VIOLATION, or the suspension sentence      ConditionAccessSuspended
//	VALIDATION_REQUIRED                            ConditionVerificationRequired
//	SUBSCRIPTION_REQUIRED                          ConditionSubscriptionRequired
//	RESOURCE_EXHAUSTED, QUOTA_EXHAUSTED, a         ConditionQuotaExhausted, with
//	numeric 429 in a structured error              ResetAt when the report has one
//	the authentication-required error (-32000)     ConditionSignInRequired
//	none of these, and the turn did not end        a failure, never success
//	normally
//
// Where each signal counts is in conditions.go: structured fields first,
// error-answer text by whole word, and session text only when the whole
// short message is the notice.

// maxReset bounds a reset the program reports. A longer one is not a quota
// window this adapter knows and is not reported.
const maxReset = 31 * 24 * time.Hour

// withReset sets ResetAt on a quota condition from the report it was
// recognized in. Other kinds and a nil condition pass through unchanged.
func (c *ConditionError) withReset(text string, data json.RawMessage) *ConditionError {
	if c == nil || c.Kind != ConditionQuotaExhausted || c.ResetAt != "" {
		return c
	}
	c.ResetAt = quotaResetAt(text, data, time.Now())
	return c
}

// quotaResetAt returns the reset instant a quota report carries, as an
// RFC 3339 instant in UTC, or "" when it carries none this adapter reads.
// Structured fields come first: quotaResetTimeStamp (an instant), then
// quotaResetDelay or retryDelay (a duration such as "3.5s" or "1h2m").
// Then the text: "resets at <RFC 3339 instant>" or "resets in" followed by
// day, hour, minute and second amounts ("Resets in 3h 10m",
// "reset in 2 hours and 5 minutes"). at is when the report was seen; a
// relative reset counts from it.
func quotaResetAt(text string, data json.RawMessage, at time.Time) string {
	if r := structuredReset(data, at); r != "" {
		return r
	}
	return textReset(text, at)
}

func structuredReset(data json.RawMessage, at time.Time) string {
	if len(data) == 0 {
		return ""
	}
	var v any
	if json.Unmarshal(data, &v) != nil {
		return ""
	}
	fields := map[string]string{}
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if s, ok := val.(string); ok {
					switch k {
					case "quotaResetTimeStamp", "quotaResetDelay", "retryDelay":
						if _, seen := fields[k]; !seen {
							fields[k] = s
						}
					}
				}
				walk(val)
			}
		case []any:
			for _, val := range x {
				walk(val)
			}
		}
	}
	walk(v)
	if s, ok := fields["quotaResetTimeStamp"]; ok {
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(s)); err == nil {
			return instant(t)
		}
	}
	for _, k := range []string{"quotaResetDelay", "retryDelay"} {
		if d, err := time.ParseDuration(strings.TrimSpace(fields[k])); err == nil {
			if r := after(at, d); r != "" {
				return r
			}
		}
	}
	return ""
}

var (
	resetAtPattern = regexp.MustCompile(`(?i)\bresets?\s+at\s+(\d{4}-\d{2}-\d{2}T[0-9:.]+(?:Z|[+-]\d{2}:\d{2}))`)
	resetInPattern = regexp.MustCompile(`(?i)\bresets?\s+in\s+((?:\d+\s*(?:days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)\b[\s,]*(?:and\s+)?)+)`)
	amountPattern  = regexp.MustCompile(`(?i)(\d+)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)\b`)
)

func textReset(text string, at time.Time) string {
	if m := resetAtPattern.FindStringSubmatch(text); m != nil {
		if t, err := time.Parse(time.RFC3339, m[1]); err == nil {
			return instant(t)
		}
	}
	m := resetInPattern.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	var total time.Duration
	for _, a := range amountPattern.FindAllStringSubmatch(m[1], -1) {
		n, err := strconv.Atoi(a[1])
		if err != nil || n > math.MaxInt32 {
			return ""
		}
		var unit time.Duration
		switch strings.ToLower(a[2])[0] {
		case 'd':
			unit = 24 * time.Hour
		case 'h':
			unit = time.Hour
		case 'm':
			unit = time.Minute
		default:
			unit = time.Second
		}
		total += time.Duration(n) * unit
		if total > maxReset {
			return ""
		}
	}
	return after(at, total)
}

func after(at time.Time, d time.Duration) string {
	if d <= 0 || d > maxReset {
		return ""
	}
	return instant(at.Add(d))
}

func instant(t time.Time) string { return t.UTC().Format(time.RFC3339) }
