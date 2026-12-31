package testlimit

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestClientAnswersInSimulatedTime(t *testing.T) {
	t.Parallel()
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		time.Sleep(time.Hour)
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, r.Method+" "+r.URL.Path+" "+r.Header.Get("X-Test")+" "+string(body)) //nolint:gosec // G705: the test is the only reader.
	})
	for name, tc := range map[string]struct {
		timeout time.Duration
		passed  time.Duration
		cut     bool
	}{
		"an answer":           {passed: time.Hour},
		"a client that stops": {timeout: time.Minute, passed: time.Minute, cut: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				client := Client(slow)
				client.Timeout = tc.timeout
				start := time.Now()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://test/path", strings.NewReader("body"))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("X-Test", "header")
				resp, err := client.Do(req)
				if passed := time.Since(start); passed != tc.passed {
					t.Errorf("took %v, want %v", passed, tc.passed)
				}
				if tc.cut {
					var timeout interface{ Timeout() bool }
					if !errors.As(err, &timeout) || !timeout.Timeout() {
						t.Fatalf("err = %v, want a timeout", err)
					}
					time.Sleep(time.Hour) // The handler ends inside the bubble.
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = resp.Body.Close() }()
				got, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				if want := "POST /path header body"; resp.StatusCode != http.StatusTeapot || string(got) != want {
					t.Errorf("got %d %q, want %d %q", resp.StatusCode, got, http.StatusTeapot, want)
				}
			})
		})
	}
}
