package codeintel

import (
	"runtime"
	"strings"
	"testing"
)

// bytesAllocated returns how many bytes f asks for. Unlike the time f takes,
// that is the same on every machine.
func bytesAllocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestGoExtractor_LargeCommentBlockIsLinear guards against quadratic-time
// doc-comment accumulation. Rebuilding the accumulated comment with `s += ...`
// on every consecutive // line is O(n^2) and let a small plaintext file hang
// indexing for many seconds (the adversarial review measured ~14.6s for a
// 100k-line comment block; a 2M-line variant did not finish in 2 minutes).
//
// RED (before the strings.Builder fix): every one of the 100k lines copied all
// lines before it, thousands of times the source in total.
func TestGoExtractor_LargeCommentBlockIsLinear(t *testing.T) {
	const n = 100_000
	var b strings.Builder
	b.WriteString("package huge\n")
	for i := 0; i < n; i++ {
		b.WriteString("// comment line filler filler filler filler filler filler\n")
	}
	b.WriteString("func After() {}\n")
	src := b.String()

	var ast FileAST
	if copied := bytesAllocated(func() { ast = (&GoExtractor{}).Extract(src, "huge.go") }); copied > 100*uint64(len(src)) {
		t.Errorf("Go extraction of %d comment lines copied %d bytes for a source of %d — quadratic comment accumulation", n, copied, len(src))
	}
	// Sanity: the trailing symbol is still extracted with its doc attached.
	if len(ast.Symbols) != 1 || ast.Symbols[0].Name != "After" {
		t.Fatalf("expected 1 symbol After; got %+v", ast.Symbols)
	}
}

// TestRustExtractor_LargeDocBlockIsLinear is the Rust analogue over /// doc
// comments (extractor_rust.go had the identical `currentDoc += ...` pattern).
func TestRustExtractor_LargeDocBlockIsLinear(t *testing.T) {
	const n = 100_000
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString("/// doc line filler filler filler filler filler filler\n")
	}
	b.WriteString("pub fn after() {}\n")
	src := b.String()

	var ast FileAST
	if copied := bytesAllocated(func() { ast = (&RustExtractor{}).Extract(src, "huge.rs") }); copied > 100*uint64(len(src)) {
		t.Errorf("Rust extraction of %d doc lines copied %d bytes for a source of %d — quadratic doc accumulation", n, copied, len(src))
	}
	if len(ast.Symbols) != 1 || ast.Symbols[0].Name != "after" {
		t.Fatalf("expected 1 symbol after; got %+v", ast.Symbols)
	}
}
