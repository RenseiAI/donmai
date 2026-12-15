package codex

import (
	"io"
	"strings"
	"sync"
	"time"

	"github.com/RenseiAI/donmai/internal/diagnostic"
)

// This file gives every `codex app-server` child this package spawns —
// the shared headless process in codex.go and the per-session interactive
// naming bootstrap in interactive_name.go — a bounded, concurrency-safe
// record of its own stderr, instead of the discard drainStderr used to be.
//
// Context: the interactive naming bootstrap spawns `codex app-server
// --listen unix://<socket>` and keeps it alive for the life of a named
// session; the PTY child then attaches to that SAME process over the
// socket. When the app-server dies (observed in production during MCP
// server startup), the PTY's `codex resume --remote <socket>` client only
// ever sees its socket peer disappear and exits 0 — a clean-looking exit
// that hides a crash. Before this file existed, the app-server's own
// stderr — which is where codex actually prints its fatal error — was
// piped straight to /dev/null (see the old drainStderr's "Discard" comment
// this replaces), so recovering the real cause meant a multi-hour forensic
// reconstruction instead of one log line.

// appServerStderrRetentionBytes bounds how much of a codex app-server
// child's stderr this package retains in memory. 64KiB comfortably covers a
// fatal panic/backtrace plus the MCP-server-startup lines immediately
// preceding it, without letting a long-lived headless app-server (or a
// runaway interactive one) pin unbounded memory on a chatty child.
const appServerStderrRetentionBytes = 64 * 1024

// appServerStderrExcerptBytes bounds how much of the retained stderr this
// package actually surfaces in a structured log line or a returned error.
// The buffer itself retains more (appServerStderrRetentionBytes) so a
// slow-draining crash is not already evicted by the time something asks,
// but a session's failure evidence should not become its own multi-KB blob.
// The TAIL is what is kept: a fatal error or panic is almost always the
// LAST thing a dying process prints, right before the excerpt is read.
const appServerStderrExcerptBytes = 4 * 1024

// captureAppServerStderr starts draining r in the background into a new
// bounded buffer and returns the buffer immediately. r is closed once the
// drain goroutine's io.Copy returns (EOF, a pipe error, or the process
// tearing the pipe down) — the same ownership contract the retired
// drainStderr(r io.ReadCloser) had, so every existing caller still gets its
// pipe closed exactly once, exactly as before.
//
// Draining never stops for as long as the child writes: boundedBuffer.Write
// never blocks or returns an error, so once the buffer is full it just
// starts overwriting its own oldest bytes. The child is never
// backpressured by whether anyone ever reads the captured excerpt — that is
// the whole point of draining stderr into a sink in the first place.
func captureAppServerStderr(r io.ReadCloser) *boundedBuffer {
	buf := newBoundedBuffer(appServerStderrRetentionBytes)
	buf.drained = make(chan struct{})
	go func() {
		defer close(buf.drained)
		defer func() { _ = r.Close() }()
		_, _ = io.Copy(buf, r)
	}()
	return buf
}

// waitDrained waits up to timeout for the capture goroutine to reach the
// end of the stream, so a reader after the child exits sees everything it
// wrote. A buffer with no capture goroutine (or a nil buffer) returns at
// once.
func (b *boundedBuffer) waitDrained(timeout time.Duration) {
	if b == nil || b.drained == nil {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-b.drained:
	case <-timer.C:
	}
}

// boundedBuffer accumulates the last `limit` bytes written, dropping the
// oldest data once that limit is reached. Goroutine-safe. This is the same
// drop-oldest tail-buffer shape provider/harness/clijsonl and
// provider/harness/opencode already use for their own stderr diagnostics
// (each package keeps its own copy rather than sharing one, per this
// repo's existing convention for this exact utility) — codex's copy adds
// Excerpt(), the redaction-aware accessor every caller in this package
// actually uses.
type boundedBuffer struct {
	mu    sync.Mutex
	limit int
	buf   []byte
	// drained closes when the capture goroutine has copied the whole
	// stream. Nil for a buffer nothing drains into.
	drained chan struct{}
}

func newBoundedBuffer(limit int) *boundedBuffer {
	return &boundedBuffer{limit: limit, buf: make([]byte, 0, limit)}
}

// Write implements io.Writer. Always returns len(p), nil — drops oldest
// bytes when the buffer would exceed limit rather than blocking or erroring,
// so a caller draining a live child's stderr never has to apply
// backpressure to keep this sink bounded.
func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= b.limit {
		// The incoming chunk alone exceeds the limit — retain only its tail.
		b.buf = append(b.buf[:0], p[len(p)-b.limit:]...)
		return len(p), nil
	}
	overflow := (len(b.buf) + len(p)) - b.limit
	if overflow > 0 {
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:len(b.buf)-overflow]
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

// String returns a snapshot of the current, unredacted buffer contents.
// Production callers want Excerpt, not this — String exists mainly so tests
// can assert on the raw retained bytes (e.g. the drop-oldest boundary)
// without going through redaction.
func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// Excerpt returns a redacted, bounded (<= appServerStderrExcerptBytes) tail
// of everything captured so far — safe to place directly in a slog line or
// a returned error. A nil buffer (every namedInteractiveAppServer built
// outside startNamedInteractiveAppServer's real spawn path, e.g. the
// close()/closeClient() concurrency test, never sets one) returns "".
func (b *boundedBuffer) Excerpt() string {
	if b == nil {
		return ""
	}
	redacted := redactAppServerStderr(b.String())
	if len(redacted) > appServerStderrExcerptBytes {
		redacted = redacted[len(redacted)-appServerStderrExcerptBytes:]
	}
	return strings.TrimSpace(redacted)
}

// redactAppServerStderr shares the diagnostic redactor with PTY failures.
func redactAppServerStderr(s string) string { return diagnostic.Redact(s) }
