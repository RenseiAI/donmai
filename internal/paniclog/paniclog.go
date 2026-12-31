// Package paniclog formats recovered panics for host diagnostics only.
package paniclog

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// Error avoids rendering arbitrary panic values, which may contain credentials.
func Error(v any) error {
	reason := fmt.Sprintf("%T", v)
	if err, ok := v.(runtime.Error); ok {
		reason = err.Error()
	}
	return fmt.Errorf("panic: %s\n%s", reason, debug.Stack())
}
