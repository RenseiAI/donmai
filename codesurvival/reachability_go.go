package codesurvival

import (
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"go/version"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
	"golang.org/x/tools/go/callgraph/cha"
	"golang.org/x/tools/go/callgraph/rta"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

const scanBuilderMode = ssa.InstantiateGenerics | ssa.BuildSerially

// goReachableFiles is the subset of survivingByFile keys that are Go source.
func goFiles(survivingByFile map[string][]int) []string {
	var out []string
	for f := range survivingByFile {
		if strings.HasSuffix(f, ".go") {
			out = append(out, f)
		}
	}
	return out
}

// analyzeGoReachability loads the cloned module, builds an SSA call graph, seeds
// it from Go user-facing entrypoints, and resolves the set of reachable
// functions. It then maps every top-level func/method declaration in the
// surviving .go files to a line range and tags it hot (reachable) or cold (not).
//
// RTA vs CHA decision:
//   - If any `package main` with a `func main` is found, seed RTA (Rapid Type
//     Analysis) from mains and concrete entrypoints. Union this with CHA
//     from open generic entrypoints only. RTA is precise: it
//     prunes methods of types never instantiated, so dead exported helpers in a
//     binary are correctly cold.
//   - If NO main package exists (a library-only repo), RTA has no natural root,
//     so fall back to CHA (Class Hierarchy Analysis) over the whole program and
//     treat any function reachable from an exported entrypoint as hot. CHA is
//     conservative (over-approximates reachability) → fewer false colds, which
//     is the safe direction (we never want to falsely down-weight live code).
//
// Entrypoint seeding (user-facing):
//   - `func main` in every `package main`
//   - exported http.Handler / http.HandlerFunc / methods named ServeHTTP
//   - cobra *cobra.Command Run / RunE function values
//
// Graceful degradation: a load error, zero packages, or zero entrypoints yields
// partial=true (the executor maps that to status:partial, hotWeighted=null).
// A file the analysis could not cover leaves its surviving lines unknown→hot.
func analyzeGoReachability(ctx context.Context, log *slog.Logger, repoPath string, survivingByFile map[string][]int) reachabilityResult {
	return analyzeWithRTA(ctx, log, repoPath, survivingByFile, rta.Analyze)
}

type rtaAnalysis func([]*ssa.Function, bool) *rta.Result

func analyzeWithRTA(ctx context.Context, log *slog.Logger, repoPath string, survivingByFile map[string][]int, analyze rtaAnalysis) reachabilityResult {
	return goRelease(runtime.Version()).analyzeWithRTA(ctx, log, repoPath, survivingByFile, analyze)
}

// goRelease is the Go version this program was built with.
type goRelease string

func (g goRelease) analyzeWithRTA(ctx context.Context, log *slog.Logger, repoPath string, survivingByFile map[string][]int, analyze rtaAnalysis) reachabilityResult {
	res := reachabilityResult{language: "go"}
	targets := goFiles(survivingByFile)
	if len(targets) == 0 {
		return res // nothing Go to classify
	}

	if _, err := exec.LookPath("go"); err != nil {
		res.partial = true
		res.reason = SkipPoolIncapableGo
		return res
	}

	env, selected, step := g.selectGo(ctx, log, repoPath)
	if ctx.Err() != nil {
		res.partial = true
		res.reason = SkipReachabilityTimeout
		res.diagnostic = "the scan ended while " + step
		return res
	}
	// A panic in the analysis must not lose the chosen version.
	res = runReachabilityPass(func() reachabilityResult {
		return analyzeGoPackages(ctx, log, repoPath, targets, env, analyze)
	})
	res.goVersion = selected
	return res
}

func analyzeGoPackages(ctx context.Context, log *slog.Logger, repoPath string, targets, env []string, analyze rtaAnalysis) reachabilityResult {
	res := reachabilityResult{language: "go"}
	cfg := &packages.Config{
		Env: env,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedDeps |
			packages.NeedImports | packages.NeedModule,
		Context: ctx,
		Dir:     repoPath,
		Tests:   false,
	}
	pkgs, err := packages.Load(cfg, "./...")
	switch {
	case err != nil:
		res.diagnostic = "package load failed"
	case len(pkgs) == 0:
		res.diagnostic = "no packages loaded"
	default:
		res.diagnostic, res.sourceRejected = failedPackages(pkgs)
	}
	res.loadedGo = res.diagnostic == "" || res.sourceRejected
	if res.diagnostic != "" {
		// Even a sound library may be called only by a broken main.
		res.partial = true
		res.reason = SkipReachabilityError
		return res
	}

	// Keep build panics on the goroutine that can recover them.
	prog, ssaPkgs := ssautil.AllPackages(pkgs, scanBuilderMode)
	prog.Build()

	reachable, diagnostic, reason := goReachableSet(prog, ssaPkgs, analyze)
	res.diagnostic = diagnostic
	res.reason = reason
	if reachable == nil {
		// No entrypoints found at all → cannot prove anything hot. Degrade.
		log.Warn("code-survival: go reachability found no entrypoints; degrading")
		res.partial = true
		res.reason = SkipReachabilityError
		return res
	}
	// Instantiated methods have distinct objects but share a declaration.
	reachableObjs := map[types.Object]bool{}
	for fn := range reachable {
		if obj, ok := fn.Object().(*types.Func); ok {
			reachableObjs[obj.Origin()] = true
		}
	}

	// Map surviving .go files to their declared symbols and classify.
	targetSet := map[string]bool{}
	for _, f := range targets {
		targetSet[f] = true
	}
	for _, p := range pkgs {
		if p.Fset == nil {
			continue
		}
		for _, file := range p.Syntax {
			rel := relPath(repoPath, p.Fset, file)
			if rel == "" || !targetSet[rel] {
				continue
			}
			res.spans = append(res.spans, goFileSymbolSpans(p.Fset, file, rel, p, reachableObjs)...)
		}
	}
	return res
}

// failedPackages reports likely causes before downstream failures.
func failedPackages(pkgs []*packages.Package) (string, bool) {
	var sourceError, commandError bool
	var causes, others []string
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		moduleError := p.Module != nil && p.Module.Error != nil
		commandError = commandError || moduleError
		for _, err := range p.Errors {
			switch err.Kind {
			case packages.ParseError, packages.TypeError:
				sourceError = true
			case packages.ListError:
				commandError = true
			}
		}
		own := len(p.Errors) != 0 || moduleError
		if !own && !p.IllTyped && p.Types != nil {
			return
		}
		for _, dep := range p.Imports {
			if dep.IllTyped {
				own = false
				break
			}
		}
		if own {
			causes = append(causes, p.PkgPath)
		} else {
			others = append(others, p.PkgPath)
		}
	})
	slices.Sort(causes)
	slices.Sort(others)
	names := slices.Concat(causes, others)
	if len(names) == 0 {
		return "", false
	}
	return fmt.Sprintf("failed packages: %s (total %d, %s)", strings.Join(names[:min(20, len(names))], ", "), len(names), runtime.Version()), sourceError && !commandError
}

// goReachableSet builds the reachable-function set from the seeded entrypoints.
// A nil set means no seeds. A successful fallback can carry a diagnostic.
func goReachableSet(prog *ssa.Program, ssaPkgs []*ssa.Package, analyze rtaAnalysis) (map[*ssa.Function]bool, string, ScanSkipReason) {
	// AllPackages leaves nil entries for packages that failed type checking.
	valid := slices.DeleteFunc(slices.Clone(ssaPkgs), func(p *ssa.Package) bool { return p == nil })
	mains := ssautil.MainPackages(valid)
	var roots []*ssa.Function
	for _, m := range mains {
		if fn := m.Func("main"); fn != nil {
			roots = append(roots, fn)
		}
		if fn := m.Func("init"); fn != nil {
			roots = append(roots, fn)
		}
	}
	// Seed user-facing handler/command entrypoints from all packages.
	roots = append(roots, extraEntrypoints(prog)...)

	if len(roots) == 0 {
		return nil, "", SkipReachabilityError
	}
	var result *rta.Result
	var diagnostic string
	if len(mains) > 0 {
		// RTA requires concrete types, including for nested handler closures.
		var concrete, open []*ssa.Function
		for _, fn := range roots {
			if openRoot(fn) {
				open = append(open, fn)
			} else {
				concrete = append(concrete, fn)
			}
		}
		result, diagnostic = tryRTA(analyze, concrete)
		if result != nil {
			roots = open
		}
	}

	// Traverse CHA independently: a node also reached by RTA may have
	// additional dynamic callees when reached from an open handler.
	reachable := map[*ssa.Function]bool{}
	var reason ScanSkipReason
	if len(roots) > 0 {
		reason = SkipGoBroadAnalysis
		if len(mains) > 0 && result == nil {
			reason = SkipGoPreciseAnalysisFailed
		}
		markCHA(prog, roots, reachable)
	}
	if result != nil {
		for fn := range result.Reachable {
			reachable[fn] = true
		}
	}
	return reachable, diagnostic, reason
}

// CHA enumerates package functions but skips methods on uninstantiated
// generic types. Expose their bodies as additional members of this scan's
// private SSA packages while CHA builds its index. They are candidates,
// not roots. A qualified method name cannot collide with a Go identifier.
func includeGenericMethods(prog *ssa.Program) func() {
	var added []*ssa.Function
	for _, pkg := range prog.AllPackages() {
		for _, member := range pkg.Members {
			t, ok := member.(*ssa.Type)
			if !ok {
				continue
			}
			named, ok := t.Type().(*types.Named)
			if !ok || named.TypeParams().Len() == 0 {
				continue
			}
			for method := range named.Methods() {
				if fn := prog.FuncValue(method); fn != nil {
					added = append(added, fn)
				}
			}
		}
	}
	for _, fn := range added {
		fn.Pkg.Members[fn.String()] = fn
	}
	return func() {
		for _, fn := range added {
			delete(fn.Pkg.Members, fn.String())
		}
	}
}

func markCHA(prog *ssa.Program, queue []*ssa.Function, reachable map[*ssa.Function]bool) {
	defer includeGenericMethods(prog)()
	cg := cha.CallGraph(prog)
	for len(queue) > 0 {
		fn := queue[0]
		queue = queue[1:]
		if reachable[fn] {
			continue
		}
		reachable[fn] = true
		node := cg.Nodes[fn]
		if node == nil {
			continue
		}
		for _, e := range node.Out {
			if e.Callee != nil && e.Callee.Func != nil && !reachable[e.Callee.Func] {
				queue = append(queue, e.Callee.Func)
			}
		}
	}
}

func tryRTA(analyze rtaAnalysis, roots []*ssa.Function) (result *rta.Result, diagnostic string) {
	defer func() {
		if p := recover(); p != nil {
			diagnostic = fmt.Sprintf("RTA panicked, falling back to CHA: %v", p)
		}
	}()
	return analyze(roots, false), ""
}

// A full argument list can still carry a caller's type parameters. Closures
// can also depend on an enclosing type without mentioning it in their signature.
func openRoot(fn *ssa.Function) bool {
	seen := make(map[types.Type]bool)
	var open func(types.Type) bool
	open = func(typ types.Type) bool {
		if seen[typ] {
			return false
		}
		seen[typ] = true
		switch t := typ.(type) {
		case *types.TypeParam:
			return true
		case interface{ TypeArgs() *types.TypeList }: // named types and aliases
			for arg := range t.TypeArgs().Types() {
				if open(arg) {
					return true
				}
			}
			// Preserve arguments of intermediate aliases and named types.
			if alias, ok := typ.(*types.Alias); ok {
				return open(alias.Rhs())
			}
			return open(typ.Underlying())
		case *types.Map:
			return open(t.Key()) || open(t.Elem())
		case interface{ Elem() types.Type }: // pointers, slices, arrays and channels
			return open(t.Elem())
		case *types.Signature:
			return (t.Recv() != nil && open(t.Recv().Type())) || open(t.Params()) || open(t.Results())
		case *types.Struct:
			for field := range t.Fields() {
				if open(field.Type()) {
					return true
				}
			}
		case *types.Tuple:
			for v := range t.Variables() {
				if open(v.Type()) {
					return true
				}
			}
		case *types.Interface:
			for embedded := range t.EmbeddedTypes() {
				if open(embedded) {
					return true
				}
			}
			for m := range t.ExplicitMethods() {
				if open(m.Type()) {
					return true
				}
			}
		case *types.Union:
			for term := range t.Terms() {
				if open(term.Type()) {
					return true
				}
			}
		}
		return false
	}
	for ; fn != nil; fn = fn.Parent() {
		if fn.TypeParams().Len() > len(fn.TypeArgs()) || open(fn.Signature) {
			return true
		}
		for _, arg := range fn.TypeArgs() {
			if open(arg) {
				return true
			}
		}
		for _, v := range fn.FreeVars {
			if open(v.Type()) {
				return true
			}
		}
	}
	return false
}

// extraEntrypoints scans every SSA function for user-facing seeds beyond main:
// exported ServeHTTP methods (http.Handler), funcs assignable to http.HandlerFunc
// (signature func(http.ResponseWriter, *http.Request)), and cobra Run/RunE
// function values (func(*cobra.Command, []string) [error]). These are roots even
// when not called from main, because the framework invokes them.
func extraEntrypoints(prog *ssa.Program) []*ssa.Function {
	var out []*ssa.Function
	for fn := range ssautil.AllFunctions(prog) {
		if fn == nil || fn.Signature == nil {
			continue
		}
		if isHandlerSignature(fn) || fn.Name() == "ServeHTTP" || isCobraRunSignature(fn) {
			out = append(out, fn)
		}
	}
	return out
}

// isHandlerSignature reports whether fn has the http.HandlerFunc shape
// func(http.ResponseWriter, *http.Request).
func isHandlerSignature(fn *ssa.Function) bool {
	sig := fn.Signature
	if sig.Params().Len() != 2 || sig.Results().Len() != 0 {
		return false
	}
	p0 := sig.Params().At(0).Type().String()
	p1 := sig.Params().At(1).Type().String()
	return p0 == "net/http.ResponseWriter" && p1 == "*net/http.Request"
}

// isCobraRunSignature reports whether fn matches cobra's Run/RunE field shape
// func(*cobra.Command, []string) or func(*cobra.Command, []string) error.
func isCobraRunSignature(fn *ssa.Function) bool {
	sig := fn.Signature
	if sig.Params().Len() != 2 {
		return false
	}
	if !strings.HasSuffix(sig.Params().At(0).Type().String(), "cobra.Command") {
		return false
	}
	if sig.Params().At(1).Type().String() != "[]string" {
		return false
	}
	return sig.Results().Len() == 0 ||
		(sig.Results().Len() == 1 && sig.Results().At(0).Type().String() == "error")
}

// goFileSymbolSpans walks a file's top-level func declarations, computes each
// one's line range, and classifies it via the reachable set. A func whose SSA
// function is in `reachable` is hot; otherwise cold. Method receivers are
// included in the symbol name (e.g. "(*T).M").
func goFileSymbolSpans(fset *token.FileSet, file *ast.File, rel string, pkg *packages.Package, reachableObjs map[types.Object]bool) []symbolSpan {
	var spans []symbolSpan
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Name == nil {
			continue
		}
		start := fset.Position(fd.Pos()).Line
		end := fset.Position(fd.End()).Line
		name := symbolName(fd)

		reach := ReachableCold
		if pkg.TypesInfo != nil && reachableObjs[pkg.TypesInfo.Defs[fd.Name]] {
			reach = ReachableHot
		}
		spans = append(spans, symbolSpan{
			file:      rel,
			symbol:    name,
			startLine: start,
			endLine:   end,
			reachable: reach,
		})
	}
	return spans
}

// symbolName renders a func decl's display name, prefixing the receiver type for
// methods: "Foo" or "(*T).Bar".
func symbolName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	recv := recvTypeName(fd.Recv.List[0].Type)
	if recv == "" {
		return fd.Name.Name
	}
	return "(" + recv + ")." + fd.Name.Name
}

func recvTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return "*" + recvTypeName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr: // generic receiver T[P]
		return recvTypeName(t.X)
	case *ast.IndexListExpr:
		return recvTypeName(t.X)
	default:
		return ""
	}
}

// relPath returns the repo-relative path of a parsed file, matching the path
// shape git blame emits (forward slashes, relative to repoPath). Empty when the
// file is outside repoPath (a dependency).
func relPath(repoPath string, fset *token.FileSet, file *ast.File) string {
	abs := fset.Position(file.Pos()).Filename
	if abs == "" {
		return ""
	}
	rel, err := filepath.Rel(repoPath, abs)
	if err != nil || strings.HasPrefix(rel, "..") {
		return ""
	}
	return filepath.ToSlash(rel)
}

var plainGoRelease = regexp.MustCompile(`^go[0-9]+\.[0-9]+\.[0-9]+$`)

// selectGo decides once which Go a scan uses. It returns the environment for
// the go command, the version that answered in it (empty if none did) and the
// last step, for a scan whose time runs out here. Go resolves workspace
// requirements and user settings in the scanned directory. A fetch has no limit
// of its own: it counts against the time of the scan.
func (g goRelease) selectGo(ctx context.Context, log *slog.Logger, dir string) (env []string, selected, step string) {
	env = runtimeenv.FilterRunnerOnly(os.Environ())
	build := string(g)
	step = "asking Go which version the repository needs"
	if !plainGoRelease.MatchString(build) || !version.IsValid(build) {
		return env, "", step
	}
	host := goEnvOutput(ctx, exec.CommandContext(ctx, "go", "env", "GOVERSION"), dir, env)
	if strings.ContainsAny(host, "\r\n") || goLanguage(host) == "" {
		return env, "", step
	}
	if !newerGo(host, build) {
		return env, host, step
	}
	step = "reading the Go settings"
	settings := goEnvOutput(ctx, exec.CommandContext(ctx, "go", "env", "GOTOOLCHAIN", "GOPROXY"), dir, env)
	mode, proxy, ok := strings.Cut(settings, "\n")
	if !ok || (mode != "auto" && mode != "local+auto") || proxy == "" || proxy == "off" || strings.Contains(proxy, "\n") {
		return env, host, step
	}
	step = "fetching the Go release " + build
	candidate := slices.Concat(env, []string{"GOTOOLCHAIN=" + build + "+auto"})
	selected = goEnvOutput(ctx, exec.CommandContext(ctx, "go", "env", "GOVERSION"), dir, candidate)
	if ctx.Err() != nil {
		return env, host, step
	}
	// Log only version components, never arbitrary command output.
	hostRelease, _, _ := strings.Cut(host, " ")
	hostRelease, _, _ = strings.Cut(hostRelease, "-")
	if strings.ContainsAny(selected, "\r\n") || goLanguage(selected) != version.Lang(build) {
		log.Warn("code-survival: using host Go after scanner toolchain probe failed", "host", hostRelease, "scanner", build)
		return env, host, step
	}
	log.Info("code-survival: using scanner Go toolchain", "host", hostRelease, "scanner", build)
	return candidate, selected, step
}

// goToolchainVersion reports the Go of a scan that chose none. It never
// downloads a toolchain: loading the packages has already fetched the Go that
// go.mod selects; otherwise it asks the installed one.
func goToolchainVersion(ctx context.Context, dir string, loaded bool, limit time.Duration) string {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	env := runtimeenv.FilterRunnerOnly(os.Environ())
	if !loaded {
		env = append(env, "GOTOOLCHAIN=local")
	}
	return goEnvOutput(ctx, exec.CommandContext(ctx, "go", "env", "GOVERSION"), dir, env)
}

func goEnvOutput(ctx context.Context, cmd *exec.Cmd, dir string, env []string) string {
	cmd.Dir = dir
	cmd.Env = env
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil || ctx.Err() != nil {
		return ""
	}
	return strings.TrimSuffix(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n")
}

func goLanguage(v string) string {
	v, _, _ = strings.Cut(v, " ")
	return version.Lang(v)
}

func newerGo(host, scanner string) bool {
	h, s := goLanguage(host), goLanguage(scanner)
	return h != "" && s != "" && version.Compare(h, s) > 0
}
