package codesurvival

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/internal/testexec"
	"golang.org/x/tools/go/callgraph/rta"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
)

func checkReason(t *testing.T, got CodeSurvivalScanResult, want ScanSkipReason) {
	t.Helper()
	if want == "" && got.SkipReason == nil {
		return
	}
	if got.SkipReason == nil {
		t.Fatalf("missing reason, want %q", want)
	}
	if *got.SkipReason != want || want == "" {
		t.Fatalf("reason %q, want %q", *got.SkipReason, want)
	}
}

func TestGoReasons(t *testing.T) {
	const valid = "package main\nfunc main(){}"
	const broken = valid + "\nvar _ = undefined"
	for _, tc := range []struct {
		name, src, host, scanner string
		want                     ScanSkipReason
	}{
		{"type", broken, "go1.27.1 X:experiment", "go1.26rc1", "go_newer_than_scanner"},
		{"parse", valid + "\nfunc (", "go1.27rc1", "go1.26.3", "go_newer_than_scanner"},
		{"same", broken, "go1.27.1", "go1.27rc1", "reachability_error"},
		{"badHost", broken, "unknown", "go1.26", "reachability_error"},
		{"badScanner", broken, "go1.27", "unknown", "reachability_error"},
		{"missingHost", broken, "", "go1.26", "reachability_error"},
		{"missingScanner", broken, "go1.27", "", "reachability_error"},
		{"library", "package lib\nfunc F(){}", "go1.27", "go1.26", "reachability_error"},
		{"mod", valid, "go1.27", "go1.26", "reachability_error"},
		{"dependency", "package main\nimport _ \"example.invalid/missing\"\nfunc main(){}", "go1.27", "go1.26", "reachability_error"},
		{"empty", "", "go1.27", "go1.26", "reachability_error"},
		{"working", valid, "go1.27", "go1.26", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("GOPROXY", "off")
			mod := "module sample\n\ngo 1.23\n"
			if tc.name == "mod" {
				mod = "invalid module"
			}
			mustWrite(t, filepath.Join(dir, "go.mod"), mod)
			if tc.src != "" {
				mustWrite(t, filepath.Join(dir, "main.go"), tc.src)
			}
			e := NewExecutor(Options{})
			rejected := tc.name == "mod" || tc.name == "dependency" || tc.name == "empty"
			e.goVersions = func(_ context.Context, _ string, loaded bool, _ string) (string, string) {
				if loaded == rejected {
					t.Errorf("loaded = %t", loaded)
				}
				return tc.host, tc.scanner
			}
			base := CodeSurvivalScanResult{Status: StatusOK}
			var logs strings.Builder
			log := slog.New(slog.NewTextHandler(&logs, nil))
			diag := e.applyReachability(t.Context(), log, &base, dir, map[string][]int{"main.go": {2}})
			checkReason(t, base, tc.want)
			if tc.want == "" {
				if base.Status != StatusOK || base.HotWeighted == nil || diag != "" || logs.Len() > 0 {
					t.Fatalf("unexpected degradation: %s %s %s", base.Status, diag, logs.String())
				}
			} else if base.Status != StatusPartial || base.HotWeighted != nil {
				t.Fatalf("expected partial: %+v", base)
			}
		})
	}
}

func TestCommandErrorsOverrideSource(t *testing.T) {
	for _, dep := range []*packages.Package{
		{Errors: []packages.Error{{Kind: packages.ListError}}},
		{Module: &packages.Module{Error: &packages.ModuleError{Err: "broken"}}},
	} {
		_, source := failedPackages([]*packages.Package{{Errors: []packages.Error{{Kind: packages.TypeError}}, Imports: map[string]*packages.Package{"dep": dep}}})
		if source {
			t.Fatal("command error attributed to source")
		}
	}
}

func TestGoAnalysisBreadth(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		main, generic, crash bool
		want                 ScanSkipReason
	}{
		{"plain", true, false, false, ""},
		{"library", false, false, false, "go_broad_analysis"},
		{"open", true, true, false, "go_broad_analysis"},
		{"crash", true, false, true, "go_precise_analysis_failed"},
		{"both", true, true, true, "go_precise_analysis_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := ""
			if tc.generic {
				params = "[T any]"
			}
			dir := writeHandlerModule(t, "package lib\nimport \"sample/cobra\"\nfunc Run"+params+"(cobra.Command, []string) {}\nfunc Dead(){}", tc.main, "")
			e := NewExecutor(Options{})
			if tc.crash {
				e.goReachability = func(ctx context.Context, log *slog.Logger, path string, files map[string][]int) reachabilityResult {
					return analyzeWithRTA(ctx, log, path, files, func([]*ssa.Function, bool) *rta.Result { panic("forced") })
				}
			}
			base := CodeSurvivalScanResult{Status: StatusOK}
			e.applyReachability(t.Context(), discardLogger(), &base, dir, map[string][]int{"lib/lib.go": {3, 4}})
			checkReason(t, base, tc.want)
			hot := 1
			if tc.crash {
				// CHA follows main's indirect hook call to every func(), including Dead.
				hot = 2
			}
			if base.Status != StatusOK || base.HotWeighted == nil || base.HotWeighted.HotLinesSurviving != hot || base.HotWeighted.ColdLinesSurviving != 2-hot || len(base.PerSymbol) != 2 {
				t.Fatalf("wrong result: %+v %+v", base, base.HotWeighted)
			}
		})
	}
}

func TestGoVersionProbe(t *testing.T) {
	dir := t.TempDir()
	bin := t.TempDir()
	wrapper := filepath.Join(bin, "go")
	t.Setenv("PATH", bin)
	e := NewExecutor(Options{})
	files := map[string][]int{"main.go": {1}}
	base := CodeSurvivalScanResult{Status: StatusOK}
	e.applyReachability(t.Context(), discardLogger(), &base, dir, files)
	checkReason(t, base, "pool_incapable_go")
	scanner := strings.TrimPrefix(runtime.Version(), "go")
	if base.Status != StatusPartial || base.Executor.Toolchains.Go != "" || base.Executor.Toolchains.GoScanner != scanner {
		t.Fatal(base)
	}
	t.Setenv("GOTOOLCHAIN", "auto")
	script := "#!/bin/sh\n[ \"$*\" = 'env GOVERSION' ] && [ -f ready ] || exit 1\necho \"$GOTOOLCHAIN\" > asked\necho go1.27.2\n"
	if err := testexec.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	e.goReachability = func(_ context.Context, _ *slog.Logger, _ string, files map[string][]int) reachabilityResult {
		mustWrite(t, filepath.Join(dir, "ready"), "")
		if files["loaded.go"] != nil {
			return reachabilityResult{loadedGo: true}
		}
		panic("forced")
	}
	e.tsRunner = &stubTSRunner{avail: true, out: []byte(goldenTSReport)}
	for _, tc := range []struct {
		files map[string][]int
		want  ScanSkipReason
		asked string
	}{
		{files, "reachability_error", "local"},
		{map[string][]int{"loaded.go": {1}}, "", "auto"},
		{map[string][]int{"a.ts": {1}}, "", "local"},
		{map[string][]int{"a.py": {1}}, "language_not_supported", "local"},
		{nil, "", "local"},
	} {
		base = CodeSurvivalScanResult{Status: StatusOK}
		e.applyReachability(t.Context(), discardLogger(), &base, dir, tc.files)
		checkReason(t, base, tc.want)
		got := base.Executor.Toolchains
		if got.Go != "1.27.2" || got.GoScanner != scanner {
			t.Fatalf("toolchains %+v", got)
		}
		if asked, err := os.ReadFile(filepath.Join(dir, "asked")); err != nil || strings.TrimSpace(string(asked)) != tc.asked {
			t.Fatalf("%v: asked with GOTOOLCHAIN=%q (%v), want %q", tc.files, asked, err, tc.asked)
		}
	}
	if err := testexec.WriteFile(wrapper, []byte("#!/bin/sh\n/bin/sleep 5\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if got := goToolchainVersion(t.Context(), dir, false, 100*time.Millisecond); got != "" || time.Since(start) > 3*time.Second {
		t.Fatalf("version %q after %s", got, time.Since(start))
	}
}
