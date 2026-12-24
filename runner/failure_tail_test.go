package runner

import (
	"strings"
	"testing"
)

// TestBoundedFailureTail_MasksTokens uses made-up tokens: the error output of a
// failed session names no token, and what identifies the work stays readable.
func TestBoundedFailureTail_MasksTokens(t *testing.T) {
	t.Parallel()
	tokens := []string{
		"github" + "_pat_Fake0Fake1Fake2Fake3_Fake4Fake5Fake6",
		"AK" + "IAFAKEFAKEFAKE2345",
		"eyJ" + "hbGciOiJub25lIn0.eyJ" + "zdWIiOiJtYWRlLXVwIn0.made-up_signature",
	}
	const readable = "push of 13e2c49359a6af4a6824648b2a06df829d5375ac for 0198c7c8-5b1e-7d20-9c55-1f2e3d4c5b6a failed"
	got := boundedFailureTail(readable + "\nremote refused " + strings.Join(tokens, " and "))
	if want := readable + "\nremote refused [REDACTED] and [REDACTED] and [REDACTED]"; got != want {
		t.Fatalf("boundedFailureTail = %q; want %q", got, want)
	}
}
