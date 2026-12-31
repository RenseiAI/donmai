package testlimit

import (
	"context"
	"os"
	"strings"
	"time"
)

// DeadlineOnceWritten returns a context whose deadline passes soon after all of
// want stands in out, or after Hang. It is for a child process that runs until
// its deadline and whose standard output is a file its parent reads afterwards.
func DeadlineOnceWritten(out *os.File, want ...string) context.Context {
	ctx, pass := Deadline(context.Background())
	go func() {
		defer pass()
		raw := make([]byte, 1<<20)
		for end := time.Now().Add(Hang); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			n, _ := out.ReadAt(raw, 0)
			missing := false
			for _, w := range want {
				missing = missing || !strings.Contains(string(raw[:n]), w)
			}
			if !missing {
				// What must not be printed gets some time to appear too.
				time.Sleep(200 * time.Millisecond)
				return
			}
		}
	}()
	return ctx
}
