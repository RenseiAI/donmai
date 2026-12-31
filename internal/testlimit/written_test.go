package testlimit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDeadlineOnceWritten(t *testing.T) {
	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	ctx := DeadlineOnceWritten(out, "first", "second")
	if _, err := out.WriteString("first\n"); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("the deadline passed with half of the output")
	}
	if _, err := out.WriteString("second\n"); err != nil {
		t.Fatal(err)
	}
	Wait(t, "the deadline", func() bool { return ctx.Err() != nil })
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("the context ended with %v", ctx.Err())
	}
}
