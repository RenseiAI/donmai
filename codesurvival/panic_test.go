package codesurvival

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/tools/go/callgraph/rta"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
)

func TestSerialBuild(t *testing.T) {
	if scanBuilderMode&ssa.BuildSerially == 0 {
		t.Fatal("SSA builds can escape scan recovery")
	}
}

func TestNilSSAPackage(t *testing.T) {
	prog := ssa.NewProgram(token.NewFileSet(), ssa.BuildSerially)
	if set, _, _ := goReachableSet(prog, []*ssa.Package{nil}, rta.Analyze); set != nil {
		t.Fatal("unexpected seed")
	}
}

func TestGenericHandler(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module sample\n\ngo 1.23\n")
	mustWrite(t, filepath.Join(dir, "main.go"), `package main
import ("net/http"; "encoding/json")
func H[T any]() http.HandlerFunc {
 return func(w http.ResponseWriter,r *http.Request) {
 var v T
 json.NewDecoder(r.Body).Decode(&v)
 live()
 }
}
func live(){}
// Give the cold control a signature unique to this package under CHA.
type unused struct{}
func dead(unused){}
// Nothing calls Uncalled. Only its signature makes it an entrypoint.
func Uncalled[T any](w http.ResponseWriter,r *http.Request) { uncalledLive(unused{}) }
func uncalledLive(unused){}
func main(){ http.HandleFunc("/",H[int]()) }
`)
	res := analyzeGoReachability(t.Context(), discardLogger(), dir, map[string][]int{"main.go": {3}})
	if res.partial || len(res.spans) != 6 {
		t.Fatalf("incomplete analysis: %+v", res)
	}
	for _, s := range res.spans {
		want := ReachableHot
		if s.symbol == "dead" {
			want = ReachableCold
		}
		if s.reachable != want {
			t.Errorf("%s got %s want %s", s.symbol, s.reachable, want)
		}
	}
}

func TestFailureOrder(t *testing.T) {
	dep := &packages.Package{PkgPath: "z", IllTyped: true, Module: &packages.Module{Error: &packages.ModuleError{Err: "private"}}}
	root := &packages.Package{PkgPath: "a", Errors: []packages.Error{{}}, Imports: map[string]*packages.Package{"z": dep}}
	pkgs := []*packages.Package{root, {PkgPath: "y", Errors: []packages.Error{{}}}}
	for i := 19; i >= 0; i-- {
		pkgs = append(pkgs, &packages.Package{PkgPath: fmt.Sprintf("b%02d", i)})
	}
	got, _ := failedPackages(pkgs)
	if !strings.Contains(got, "y, z, a, b00") || !strings.HasSuffix(got, "b16 (total 23, "+runtime.Version()+")") {
		t.Fatal(got)
	}
}

func TestScanDiagnostics(t *testing.T) {
	for _, tc := range []struct{ stage, want string }{
		{"main", "sample"},
		{"library", "sample/bad"},
		{"dependency", "example.invalid/lost"},
		{"empty", "no packages loaded"},
		{"load", "package load failed"},
		{"reach", "panic: string"},
		{"clone", "panic: string"},
		{"post", "panic: string"},
		{"runtime", "runtime error:"},
		{"rta", "forced RTA failure"},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			dir := t.TempDir()
			const secret = "fictional-private-text"
			mod := "module sample\n\ngo 1.23\n"
			src := "package main\nfunc main(){}\nfunc dead(){}"
			opts := Options{CallerLogsFailures: true}
			switch tc.stage {
			case "main":
				src += "\nvar _ = undefined"
			case "library":
				mustWrite(t, filepath.Join(dir, "bad", "lib.go"), "package bad\nvar _ = undefined")
			case "dependency":
				t.Setenv("GOPROXY", "off")
				t.Setenv("GOMODCACHE", t.TempDir())
				mod += "require example.invalid/lost v1.0.0\n"
				hash := " h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n"
				mustWrite(t, filepath.Join(dir, "go.sum"), "example.invalid/lost v1.0.0"+hash+"example.invalid/lost v1.0.0/go.mod"+hash)
				src = "package main\nimport _ \"example.invalid/lost\"\nfunc main(){}"
			case "load":
				t.Setenv("GOWORK", "relative")
			case "rta":
				opts.GoReachability = func(ctx context.Context, log *slog.Logger, path string, files map[string][]int) reachabilityResult {
					return analyzeWithRTA(ctx, log, path, files, func([]*ssa.Function, bool) *rta.Result { panic(tc.want) })
				}
			case "reach", "runtime":
				opts.GoReachability = func(context.Context, *slog.Logger, string, map[string][]int) reachabilityResult {
					if tc.stage == "runtime" {
						var n *int
						*n = 1
					}
					panic(secret)
				}
			}
			mustWrite(t, filepath.Join(dir, "go.mod"), mod)
			if tc.stage != "empty" {
				mustWrite(t, filepath.Join(dir, "main.go"), src)
			}
			if opts.GoReachability == nil && tc.stage != "clone" && tc.stage != "post" {
				// A sound sibling would produce spans if analysis continued past errors.
				if tc.stage == "main" || tc.stage == "dependency" {
					mustWrite(t, filepath.Join(dir, "other", "main.go"), "package main\nfunc main(){}\nfunc unused(){}")
				}
				res := analyzeGoReachability(t.Context(), discardLogger(), dir, map[string][]int{"main.go": {1}, "other/main.go": {1}})
				if !res.partial || len(res.spans) != 0 {
					t.Fatalf("want partial without symbols: %+v", res)
				}
			}
			var logs strings.Builder
			opts.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			item := fixtureItem("https://example.invalid")
			git := interruptGit{newStubGit(), tc.stage, func() { panic(secret) }}
			git.responses["diff-tree --no-commit-id --name-only -r --diff-filter=AM "+item.MergeSha] = stubResp{out: "main.go"}
			for _, ref := range []string{item.MergeSha, "HEAD"} {
				git.responses["blame -l --line-porcelain "+ref+" -- main.go"] = stubResp{out: blameAtLine(item.MergeSha, 1)}
			}
			opts.GitRunner = git
			opts.WorkareaProvider = func() (Workarea, error) {
				return Workarea{Path: dir, Release: func() {
					if err := os.RemoveAll(dir); err != nil {
						t.Error(err)
					}
				}}, nil
			}
			var got CodeSurvivalScanResult
			posts := 0
			opts.HTTPClient = &http.Client{Transport: scanTransport(func(req *http.Request) (*http.Response, error) {
				posts++
				if tc.stage == "post" {
					panic(secret)
				}
				body, err := io.ReadAll(req.Body)
				if err != nil || strings.Contains(string(body), secret) || strings.Contains(string(body), "goroutine") || strings.Contains(string(body), tc.want) {
					t.Error("invalid or sensitive body")
				}
				if err := json.Unmarshal(body, &got); err != nil {
					t.Error(err)
				}
				return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
			})}
			err := NewExecutor(opts).Handle(t.Context(), item)
			if err != nil {
				opts.Logger.Warn("failed", "err", err)
			}
			if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
				t.Error("clone remains")
			}
			failed := tc.stage == "post" || tc.stage == "clone"
			wantPosts := 1
			if tc.stage == "clone" {
				wantPosts = 0
			}
			if failed != (err != nil) || posts != wantPosts {
				t.Fatalf("posts=%d err=%v", posts, err)
			}
			if tc.stage == "rta" {
				if got.Status != StatusOK || got.HotWeighted == nil {
					t.Fatal("fallback degraded successful scan")
				}
			} else if !failed && (got.Status != StatusPartial || got.Survival.LinesSurviving != 1 || got.Survival.LinesTotalAtMerge != 1 || got.HotWeighted != nil || len(got.PerSymbol) != 0) {
				t.Fatalf("bad partial: %+v", got.Survival)
			}
			line := logs.String()
			if strings.Count(line, "\n") != 1 || strings.Contains(line, secret) || !strings.Contains(line, tc.want) {
				t.Errorf("wrong diagnostic: %s", line)
			}
			if (failed || tc.stage == "reach" || tc.stage == "runtime") && strings.Count(line, "runtime/debug.Stack") != 1 {
				t.Error("missing or duplicate stack")
			}
		})
	}
}

func TestGenericHandlerRoots(t *testing.T) {
	const lib = `package lib
import "sample/cobra"
func Gen[T any](c cobra.Command, a []string) { genHelper() }
func genHelper() {}
`
	const more = `
func Plain(c cobra.Command, a []string) {}
func Make[T any]() cobra.HandlerFunc {
	return func(c cobra.Command, a []string) { closHelper() }
}
func closHelper() {}
func dead() {}
type Idle[T any] struct{}
func (Idle[T]) Drop() { dead() }
`
	for _, tc := range []struct{ name, extra, main string }{
		{"onlyGeneric", "", ""},
		{"library", more, ""},
		{"imported", more, "lib.Plain(nil,nil)"},
		{"instantiated", more, "lib.Gen[int](nil,nil); lib.Make[int]()(nil,nil)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeHandlerModule(t, lib+tc.extra, tc.main != "", tc.main)
			res := analyzeGoReachability(t.Context(), discardLogger(), dir, map[string][]int{"lib/lib.go": {3}})
			if res.partial {
				t.Fatalf("partial analysis: %+v", res)
			}
			got := map[string]SymbolReachability{}
			for _, span := range res.spans {
				got[span.symbol] = span.reachable
			}
			hot := []string{"Gen", "genHelper"}
			if tc.extra != "" {
				hot = append(hot, "Plain", "closHelper")
			}
			for _, name := range hot {
				if got[name] != ReachableHot {
					t.Errorf("%s got %s want hot", name, got[name])
				}
			}
			if tc.extra != "" && got["dead"] != ReachableCold {
				t.Errorf("dead got %s want cold", got["dead"])
			}
		})
	}
}

func TestGoHandlerTypes(t *testing.T) {
	const methods = `type Doer interface{ M() }
type S[T any] struct{}
func (S[T]) M(){ live() }
`
	const both = methods + `type Other struct{}
func (Other) M(){}
`
	const args = "(c Command, a []string)"
	const handler = "func Handler[T any]" + args + " { helper["
	const helper = "func helper[T any]" + args + " { sink = new(T); live() }\n"
	for _, tc := range []struct {
		name, source, hot, cold string
	}{
		{"forward", helper + handler + "T](c,a) }", "Handler helper", ""},
		{"slice", helper + handler + "[]T](c,a) }", "Handler helper", ""},
		{"map", "type Box[T any] struct{ v T }\n" + helper + handler + "map[string]Box[T]](c,a) }", "Handler helper", ""},
		{"method", `type Box[T any] struct{ v T }
func (b *Box[T]) ServeHTTP(){ sink = b; live() }
func Handler[T any](Command, []string){ new(Box[T]).ServeHTTP() }`, "Handler (*Box).ServeHTTP", ""},
		{"closure", `func Factory[T any]() func() func(Command, []string) {
 var v T
 return func() func(Command, []string) {
  return func(Command, []string){ sink = v; live() }
 }
}`, "", "Factory"},
		{"recursive", "type Node[T any] struct{ next *Node[T] }\n" + helper + handler + "Node[T]](c,a) }", "Handler helper", ""},
		{"concreteCycle", "type Node[T any] struct{ next *Node[T] }\n" + helper + "func Handler" + args + " { helper[Node[int]](c,a) }", "Handler helper", ""},
		{"signature", helper + handler + "struct{ F func() chan [2]*T }](c,a) }", "Handler helper", ""},
		{"interface", helper + handler + "interface{ Set(T) }](c,a) }", "Handler helper", ""},
		{"mixed", "func helper[K,V any]" + args + " { sink = new(V); live() }\n" + handler + "int,T](c,a) }", "Handler helper", ""},
		{"two", both + "func Handler[T any]" + args + "{ var d Doer = S[T]{}; d.M() }", "Handler (S).M (Other).M", ""},
		{"value", methods + "func Handler[T any]" + args + "{ s := S[T]{}; h := s.M; h() }", "Handler (S).M", ""},
		{"promoted", methods + "type Wrapper[T any] struct{ S[T] }\nfunc Handler[T any]" + args + "{ Wrapper[T]{}.M() }", "Handler (S).M", ""},
		{"concrete", both + "func Handler" + args + "{ var d Doer = S[int]{}; d.M() }", "Handler (S).M", "(Other).M"},
		{"plain", "func Handler" + args + " { live() }", "Handler", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "go.mod"), "module sample\n\ngo 1.23\n")
			mustWrite(t, filepath.Join(dir, "main.go"), "package main\nimport _ \"sample/cobra\"\nfunc main(){}")
			mustWrite(t, filepath.Join(dir, "cobra/run.go"), "package cobra\ntype Command struct{}\nvar sink any\nfunc live(){}\nfunc dead(){}\n"+tc.source)
			var logs strings.Builder
			res := analyzeGoReachability(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)), dir, map[string][]int{"cobra/run.go": {1}})
			if res.partial || res.diagnostic != "" || logs.Len() != 0 {
				t.Fatalf("unexpected degradation: %+v %s", res, logs.String())
			}
			want := map[string]SymbolReachability{"live": ReachableHot, "dead": ReachableCold}
			for _, name := range strings.Fields(tc.hot) {
				want[name] = ReachableHot
			}
			for _, name := range strings.Fields(tc.cold) {
				want[name] = ReachableCold
			}
			got := map[string]SymbolReachability{}
			for _, span := range res.spans {
				got[span.symbol] = span.reachable
			}
			if !maps.Equal(got, want) {
				t.Errorf("got %v want %v", got, want)
			}
		})
	}
}

func TestRTAPanicUsesCHA(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module sample\n\ngo 1.23\n")
	mustWrite(t, filepath.Join(dir, "main.go"), "package main\nfunc main(){ live() }\nfunc live(){}\nfunc dead(){}")
	var logs strings.Builder
	res := analyzeWithRTA(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)), dir, map[string][]int{"main.go": {1}},
		func([]*ssa.Function, bool) *rta.Result { panic("forced RTA failure") })
	if res.partial || len(res.spans) != 3 || res.spans[0].reachable != ReachableHot || res.spans[1].reachable != ReachableHot || res.spans[2].reachable != ReachableCold {
		t.Fatalf("unexpected fallback: %+v", res)
	}
	if logs.Len() != 0 || !strings.Contains(res.diagnostic, "forced RTA failure") {
		t.Fatalf("diagnostic=%q logs=%s", res.diagnostic, logs.String())
	}
}
