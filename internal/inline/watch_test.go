package inline

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

// captureStdout swaps os.Stdout with a pipe, returning the reader and a
// restore function registered via t.Cleanup. Tests may drain the reader
// in a goroutine and close the writer to signal EOF.
func captureStdout(t *testing.T) (reader *os.File, writer *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	orig := os.Stdout
	os.Stdout = w
	t.Cleanup(func() {
		os.Stdout = orig
		_ = r.Close()
	})
	return r, w
}

// drainPipe reads from r into a buffer until r returns EOF. The second channel
// closes with the first bytes: RunWatch then handles signals already.
func drainPipe(r io.Reader) (<-chan *bytes.Buffer, <-chan struct{}) {
	bufCh := make(chan *bytes.Buffer, 1)
	wrote := make(chan struct{})
	go func() {
		var buf bytes.Buffer
		if _, err := io.CopyN(&buf, r, 1); err == nil {
			close(wrote)
		}
		_, _ = io.Copy(&buf, r)
		bufCh <- &buf
	}()
	return bufCh, wrote
}

func TestRunWatch(t *testing.T) {
	// signal.Notify registers global handlers; subtests must run sequentially.
	t.Run("default_mode_pipes_output", func(t *testing.T) {
		r, w := captureStdout(t)
		bufCh, wrote := drainPipe(r)

		ds := afclient.NewMockClient()
		done := make(chan error, 1)
		go func() {
			done <- RunWatch(ds, WatchConfig{Interval: 15 * time.Millisecond, JSON: false})
		}()

		testlimit.Receive(t, "the first status line", wrote)
		if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
			t.Fatalf("send SIGINT: %v", err)
		}

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("RunWatch returned error: %v", err)
			}
		case <-time.After(testlimit.Hang):
			t.Fatal("RunWatch did not return after SIGINT")
		}

		// Close writer so drainPipe sees EOF.
		_ = w.Close()

		var buf *bytes.Buffer
		select {
		case buf = <-bufCh:
		case <-time.After(testlimit.Hang):
			t.Fatal("drain did not complete")
		}

		out := buf.String()
		if !strings.Contains(out, "workers |") {
			t.Errorf("output missing 'workers |' substring; got:\n%s", out)
		}
	})

	t.Run("json_mode_emits_ndjson", func(t *testing.T) {
		r, w := captureStdout(t)
		bufCh, wrote := drainPipe(r)

		ds := afclient.NewMockClient()
		done := make(chan error, 1)
		go func() {
			done <- RunWatch(ds, WatchConfig{Interval: 15 * time.Millisecond, JSON: true})
		}()

		testlimit.Receive(t, "the first status line", wrote)
		if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
			t.Fatalf("send SIGINT: %v", err)
		}

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("RunWatch returned error: %v", err)
			}
		case <-time.After(testlimit.Hang):
			t.Fatal("RunWatch did not return after SIGINT")
		}

		_ = w.Close()

		var buf *bytes.Buffer
		select {
		case buf = <-bufCh:
		case <-time.After(testlimit.Hang):
			t.Fatal("drain did not complete")
		}

		out := buf.String()
		lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
		if len(lines) == 0 || lines[0] == "" {
			t.Fatalf("expected at least one NDJSON line; got:\n%s", out)
		}

		var stats afclient.StatsResponse
		if err := json.Unmarshal([]byte(lines[0]), &stats); err != nil {
			t.Fatalf("first line is not valid JSON: %v\nline: %q", err, lines[0])
		}
		if stats.WorkersOnline <= 0 {
			t.Errorf("stats.WorkersOnline = %d, want > 0", stats.WorkersOnline)
		}
	})
}
