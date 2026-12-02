package acp

import (
	"errors"
	"strings"
	"testing"
)

// TestHandlerErrorsNameTheirMethod: an *RPCError a handler returns without
// a method name is answered with the request's method filled in.
func TestHandlerErrorsNameTheirMethod(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"unnamed", &RPCError{Code: CodeResourceNotFound, Message: "gone"}, "acp: fs/read_text_file failed (code -32002): gone"},
		{"already named", &RPCError{Method: "x", Code: 1, Message: "m"}, "acp: x failed (code 1): m"},
		{"wrapped plain error", errors.New("plain"), "plain"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := withMethod(tc.err, MethodFSReadTextFile).Error(); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
	orig := &RPCError{Code: 1, Message: "m"}
	_ = withMethod(orig, "y")
	if strings.Contains(orig.Error(), "y") {
		t.Fatal("withMethod changed the caller's error value")
	}
}
