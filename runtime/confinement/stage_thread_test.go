package confinement

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The Landlock stage restricts a thread, not a process: no_new_privs and a
// Landlock domain are attributes of the calling thread, and execve keeps
// the attributes of the thread that calls it. A goroutine may resume on
// another thread after any system call, so the stage must hold one thread
// from its first effect to the exec. These tests read stage_linux.go as
// source, so they hold on every operating system, not only where the stage
// runs.

// stageSourceFile is the file that restricts and execs.
const stageSourceFile = "stage_linux.go"

// stagePerThreadCalls are the calls in the stage that must run on the
// locked thread: the setup before the restriction, the restriction, its
// two per-thread system calls, and the exec. takeForeground changes
// process-wide state only (the process group, the terminal's foreground
// group, a signal disposition); it is on the list so that everything from
// the first side effect to the exec runs on one thread, and none of it
// rests on an argument about which call is per-thread.
var stagePerThreadCalls = []string{"takeForeground", "restrictLandlockFull", "landlockNoNewPrivs", "landlockRestrictSelf", "observeRestriction", "unix.Exec"}

func parseStageSource(t *testing.T, name string) *ast.File {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return file
}

// calleeName names a call's function as written: "f" or "pkg.f".
func calleeName(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		if pkg, ok := fn.X.(*ast.Ident); ok {
			return pkg.Name + "." + fn.Sel.Name
		}
	}
	return ""
}

// callsIn reports the names of every call under node. With direct set it
// does not descend into function literals, go statements or defer
// statements: those run later, or on another goroutine.
func callsIn(node ast.Node, direct bool) map[string]bool {
	names := map[string]bool{}
	ast.Inspect(node, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit, *ast.GoStmt, *ast.DeferStmt:
			if direct {
				return false
			}
		case *ast.CallExpr:
			names[calleeName(n)] = true
		}
		return true
	})
	return names
}

// isGettidAssign reports whether stmt is `name := unix.Gettid()` (or `=`).
func isGettidAssign(stmt ast.Stmt) bool {
	assign, ok := stmt.(*ast.AssignStmt)
	if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		return false
	}
	if _, ok := assign.Lhs[0].(*ast.Ident); !ok {
		return false
	}
	call, ok := assign.Rhs[0].(*ast.CallExpr)
	return ok && calleeName(call) == "unix.Gettid"
}

// comparesThread reports whether ifStmt is exactly the thread comparison:
// `if current := unix.Gettid(); current != recorded { return refuse(...) }`
// (or `unix.Gettid() != recorded` without the init, either operand order),
// with no else. Any other condition — a conjunction, a constant, another
// operator — is not the comparison, so a condition made always false is
// caught rather than accepted because it still mentions the two values.
func comparesThread(ifStmt *ast.IfStmt, recorded string) bool {
	if ifStmt.Else != nil {
		return false
	}
	current := ""
	if ifStmt.Init != nil {
		assign, ok := ifStmt.Init.(*ast.AssignStmt)
		if !ok || assign.Tok != token.DEFINE || !isGettidAssign(assign) {
			return false
		}
		current = identName(assign.Lhs[0])
	}
	isCurrent := func(expr ast.Expr) bool {
		if current != "" {
			return identName(expr) == current
		}
		call, ok := expr.(*ast.CallExpr)
		return ok && calleeName(call) == "unix.Gettid" && len(call.Args) == 0
	}
	cond, ok := ifStmt.Cond.(*ast.BinaryExpr)
	if !ok || cond.Op != token.NEQ {
		return false
	}
	if !(isCurrent(cond.X) && identName(cond.Y) == recorded) && !(isCurrent(cond.Y) && identName(cond.X) == recorded) {
		return false
	}
	if len(ifStmt.Body.List) != 1 {
		return false
	}
	ret, ok := ifStmt.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return false
	}
	call, ok := ret.Results[0].(*ast.CallExpr)
	return ok && calleeName(call) == "refuse"
}

// packageSource is one parsed non-test file of the package.
type packageSource struct {
	name string
	file *ast.File
}

// packageSources parses every non-test Go file of the package, whatever its
// build constraints, in name order, with one file set for positions.
func packageSources(t *testing.T) (*token.FileSet, []packageSource) {
	t.Helper()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var sources []packageSource
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution|parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		sources = append(sources, packageSource{name: name, file: file})
	}
	if len(sources) == 0 {
		t.Fatal("no non-test source files in the package")
	}
	return fset, sources
}

// writesTo returns the positions under node where the identifier name is
// written: an assignment or definition, an increment or decrement, a range
// clause, or taking its address (a write through the pointer).
func writesTo(node ast.Node, name string) []token.Pos {
	var at []token.Pos
	ast.Inspect(node, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				if identName(lhs) == name {
					at = append(at, lhs.Pos())
				}
			}
		case *ast.IncDecStmt:
			if identName(n.X) == name {
				at = append(at, n.Pos())
			}
		case *ast.RangeStmt:
			for _, e := range []ast.Expr{n.Key, n.Value} {
				if e != nil && identName(e) == name {
					at = append(at, e.Pos())
				}
			}
		case *ast.UnaryExpr:
			if n.Op == token.AND && identName(n.X) == name {
				at = append(at, n.Pos())
			}
		}
		return true
	})
	return at
}

// stageExecCalls are the calls that replace the process image.
var stageExecCalls = []string{"unix.Exec", "syscall.Exec"}

// stageRawPrimitives are the raw kernel interfaces of the per-thread steps,
// each allowed in exactly one function of the package.
var stageRawPrimitives = map[string]string{
	"SYS_LANDLOCK_RESTRICT_SELF": "landlockRestrictSelf",
	"PR_SET_NO_NEW_PRIVS":        "landlockNoNewPrivs",
}

// TestLandlockStage_LocksItsThreadThroughExec pins the stage's thread rule
// in the source of the whole package (every non-test file, whatever its
// build constraints): exactly one exec call exists, in one function of
// stage_linux.go, which locks its goroutine to its thread with an
// unconditional runtime.LockOSThread() before the first call that must share
// the exec's thread and execs in its own body (not in a goroutine, a
// deferred call or a function literal); nothing in the package ever unlocks.
// It records its thread id right after the lock, writes it nowhere else, and
// after the test seam compares it with the current thread id in the exact
// form `current != recorded`, returning a refusal. The per-thread steps are
// reached only through that function, and their raw kernel interfaces appear
// only in the one function each that wraps them, so no other path runs them
// on a thread the exec may not use.
func TestLandlockStage_LocksItsThreadThroughExec(t *testing.T) {
	fset, sources := packageSources(t)
	var execFn *ast.FuncDecl
	execFile := ""
	callers := map[string][]string{}
	for _, src := range sources {
		for _, decl := range src.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			all := callsIn(fn.Body, false)
			for name := range all {
				callers[name] = append(callers[name], fn.Name.Name)
			}
			for _, exec := range stageExecCalls {
				if !all[exec] || fn == execFn {
					continue
				}
				if execFn != nil {
					t.Fatalf("the package execs in both %s (%s) and %s (%s); the stage must exec from one locked function", execFn.Name.Name, execFile, fn.Name.Name, src.name)
				}
				execFn, execFile = fn, src.name
			}
		}
		// Anywhere in the file, package-level function literals included:
		// one exec call in the package, no unlock, and each raw per-thread
		// interface inside the one function that wraps it.
		ast.Inspect(src.file, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && calleeName(call) == "runtime.UnlockOSThread" {
				t.Errorf("%s calls runtime.UnlockOSThread; the stage's thread must stay locked through the exec", fset.Position(call.Pos()))
			}
			return true
		})
		for _, decl := range src.file.Decls {
			owner := ""
			if fn, ok := decl.(*ast.FuncDecl); ok {
				owner = fn.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && (identName(sel.X) == "unix" || identName(sel.X) == "syscall") {
					if want, raw := stageRawPrimitives[sel.Sel.Name]; raw && owner != want {
						t.Errorf("%s names %s.%s outside %s; the per-thread step must have one path", fset.Position(sel.Pos()), identName(sel.X), sel.Sel.Name, want)
					}
					if sel.Sel.Name == "SYS_EXECVE" || sel.Sel.Name == "SYS_EXECVEAT" {
						t.Errorf("%s execs through a raw system call; the stage execs once, through unix.Exec", fset.Position(sel.Pos()))
					}
				}
				return true
			})
		}
	}
	if execFn == nil {
		t.Fatalf("the package has no exec call; the stage execs the harness")
	}
	if execFile != stageSourceFile {
		t.Fatalf("the package execs from %s in %s; the stage execs from %s", execFn.Name.Name, execFile, stageSourceFile)
	}
	execs := 0
	for _, src := range sources {
		ast.Inspect(src.file, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && slices.Contains(stageExecCalls, calleeName(call)) {
				execs++
			}
			return true
		})
	}
	if execs != 1 {
		t.Fatalf("the package has %d exec calls; the stage execs exactly once, from %s", execs, execFn.Name.Name)
	}
	if !callsIn(execFn.Body, true)["unix.Exec"] {
		t.Fatalf("%s execs only inside a goroutine, a deferred call or a function literal; the exec must run in its own body, on the locked thread", execFn.Name.Name)
	}

	lock, first := -1, -1
	for i, stmt := range execFn.Body.List {
		if expr, ok := stmt.(*ast.ExprStmt); ok && lock < 0 {
			if call, ok := expr.X.(*ast.CallExpr); ok && calleeName(call) == "runtime.LockOSThread" {
				lock = i
			}
		}
		if first < 0 {
			calls := callsIn(stmt, false)
			for _, name := range stagePerThreadCalls {
				if calls[name] {
					first = i
					break
				}
			}
		}
	}
	if lock < 0 {
		t.Fatalf("%s restricts and execs without an unconditional runtime.LockOSThread() in its body: the restriction can land on one thread and the exec run on another", execFn.Name.Name)
	}
	if first >= 0 && first < lock {
		t.Fatalf("%s calls a per-thread step (statement %d) before runtime.LockOSThread() (statement %d)", execFn.Name.Name, first+1, lock+1)
	}

	// The fail-closed check: the thread id recorded right after the lock,
	// before any per-thread step, is compared with the current one in the
	// statement right before the exec, after the seam, and a mismatch
	// returns instead of execing.
	recorded, record, seam, check, exec := "", -1, -1, -1, -1
	for i, stmt := range execFn.Body.List {
		calls := callsIn(stmt, true)
		switch {
		case record < 0 && isGettidAssign(stmt):
			record, recorded = i, stmt.(*ast.AssignStmt).Lhs[0].(*ast.Ident).Name
		case calls["stageBeforeExec"]:
			seam = i
		case calls["unix.Exec"]:
			exec = i
		}
		if ifStmt, ok := stmt.(*ast.IfStmt); ok && recorded != "" && comparesThread(ifStmt, recorded) {
			check = i
		}
	}
	if record < 0 || record < lock || (first >= 0 && record > first) {
		t.Fatalf("%s does not record its thread id with unix.Gettid() between runtime.LockOSThread() (statement %d) and the first per-thread step (statement %d) (recorded at %d)", execFn.Name.Name, lock+1, first+1, record+1)
	}
	// Recorded once, by definition, and never written again: a second
	// recording (before the seam, say) would compare the exec's thread with
	// itself.
	if assign := execFn.Body.List[record].(*ast.AssignStmt); assign.Tok != token.DEFINE {
		t.Fatalf("%s records its thread id into %s by assignment; it must define it right after the lock", execFn.Name.Name, recorded)
	}
	if writes := writesTo(execFn.Body, recorded); len(writes) != 1 {
		var at []string
		for _, pos := range writes {
			at = append(at, fset.Position(pos).String())
		}
		t.Fatalf("%s writes the recorded thread id %s %d times (%s); it is recorded once, right after the lock, and never re-recorded", execFn.Name.Name, recorded, len(writes), strings.Join(at, ", "))
	}
	if check < 0 {
		t.Fatalf("%s does not compare unix.Gettid() with %s and return before the exec: a thread that never restricted itself could exec the harness", execFn.Name.Name, recorded)
	}
	// The one statement between the thread check and the exec is the
	// observation of the restriction, pinned by
	// TestLandlockStage_ObservesItsRestrictionBeforeExec.
	if seam < 0 || !(seam < check && check == exec-2) {
		t.Fatalf("%s: want the seam (statement %d), then the thread check (statement %d), then the observation of the restriction, then the exec (statement %d)", execFn.Name.Name, seam+1, check+1, exec+1)
	}

	// The per-thread system calls are reached only from the locked
	// function, through restrictLandlockFull.
	for callee, allowed := range map[string]string{
		"restrictLandlockFull":   execFn.Name.Name,
		"landlockNoNewPrivs":     "restrictLandlockFull",
		"landlockRestrictSelf":   "restrictLandlockFull",
		"openRestrictionWitness": "restrictLandlockFull",
		"observeRestriction":     execFn.Name.Name,
	} {
		got := callers[callee]
		if len(got) != 1 || got[0] != allowed {
			t.Errorf("%s is called from %v; want only %s, so it runs on the locked thread", callee, got, allowed)
		}
	}
}

// funcDecl returns the function declared in file under name, or nil.
func funcDecl(file *ast.File, name string) *ast.FuncDecl {
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil && fn.Recv == nil && fn.Name.Name == name {
			return fn
		}
	}
	return nil
}

// identName returns the name of expr when it is a plain identifier.
func identName(expr ast.Expr) string {
	if ident, ok := expr.(*ast.Ident); ok {
		return ident.Name
	}
	return ""
}

// assignedCall reports, for `name := f(args...)` or `name, err := f(...)`,
// the first assigned name and the call; ok is false for any other statement.
func assignedCall(stmt ast.Stmt) (name string, call *ast.CallExpr, ok bool) {
	assign, isAssign := stmt.(*ast.AssignStmt)
	if !isAssign || len(assign.Rhs) != 1 || len(assign.Lhs) == 0 {
		return "", nil, false
	}
	call, isCall := assign.Rhs[0].(*ast.CallExpr)
	if !isCall {
		return "", nil, false
	}
	return identName(assign.Lhs[0]), call, true
}

// mentionsSelector reports whether node names pkg.sel anywhere.
func mentionsSelector(node ast.Node, pkg, sel string) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if s, ok := n.(*ast.SelectorExpr); ok && s.Sel.Name == sel && identName(s.X) == pkg {
			found = true
		}
		return !found
	})
	return found
}

// isObservation reports whether stmt is exactly
// `if err := observeRestriction(witness); err != nil { return err }`.
func isObservation(stmt ast.Stmt, witness string) bool {
	ifStmt, ok := stmt.(*ast.IfStmt)
	if !ok || ifStmt.Init == nil || ifStmt.Else != nil {
		return false
	}
	errName, call, ok := assignedCall(ifStmt.Init)
	if !ok || errName == "" || calleeName(call) != "observeRestriction" || len(call.Args) != 1 || identName(call.Args[0]) != witness {
		return false
	}
	cond, ok := ifStmt.Cond.(*ast.BinaryExpr)
	if !ok || cond.Op != token.NEQ || identName(cond.X) != errName || identName(cond.Y) != "nil" {
		return false
	}
	if len(ifStmt.Body.List) != 1 {
		return false
	}
	ret, ok := ifStmt.Body.List[0].(*ast.ReturnStmt)
	return ok && len(ret.Results) == 1 && identName(ret.Results[0]) == errName
}

// TestLandlockStage_ObservesItsRestrictionBeforeExec pins, in the source,
// that the stage observes its own restriction on the thread about to exec
// instead of trusting the restriction call's return value:
//
//   - restrictLandlockFull opens the restriction witness from the very
//     ruleset attributes it creates the ruleset from (so the abstract-socket
//     probe exists exactly where the ruleset scopes abstract sockets), before
//     it sets no_new_privs and restricts itself, and returns it;
//   - landlockApply passes that witness to observeRestriction in the
//     statement right after the thread comparison and right before the exec,
//     and returns its refusal;
//   - observeRestriction reads no_new_privs back with PR_GET_NO_NEW_PRIVS,
//     requires EPERM from the probe connect, and closes the witness;
//   - every socket the stage creates is close-on-exec.
//
// The live proofs are TestLandlockStage_RefusesExecWhenRestrictionDidNotTake
// and TestLandlockStage_RefusesExecWithoutNoNewPrivs.
func TestLandlockStage_ObservesItsRestrictionBeforeExec(t *testing.T) {
	file := parseStageSource(t, stageSourceFile)
	restrict := funcDecl(file, "restrictLandlockFull")
	apply := funcDecl(file, "landlockApply")
	observe := funcDecl(file, "observeRestriction")
	open := funcDecl(file, "openRestrictionWitness")
	if restrict == nil || apply == nil || observe == nil || open == nil {
		t.Fatalf("%s lacks one of restrictLandlockFull, landlockApply, observeRestriction, openRestrictionWitness: the stage does not observe its restriction before the exec", stageSourceFile)
	}

	// restrictLandlockFull: create the ruleset from attr, open the witness
	// from the same attr, then no_new_privs, then restrict_self, then
	// return the witness.
	attrName, witnessName := "", ""
	create, opened, nnp, self := -1, -1, -1, -1
	for i, stmt := range restrict.Body.List {
		calls := callsIn(stmt, true)
		if _, call, ok := assignedCall(stmt); ok && calleeName(call) == "landlockCreateRuleset" && len(call.Args) == 1 && create < 0 {
			create, attrName = i, identName(call.Args[0])
		}
		if name, call, ok := assignedCall(stmt); ok && calleeName(call) == "openRestrictionWitness" {
			if opened >= 0 {
				t.Fatalf("restrictLandlockFull opens the restriction witness twice (statements %d and %d)", opened+1, i+1)
			}
			if len(call.Args) != 1 || identName(call.Args[0]) == "" || identName(call.Args[0]) != attrName {
				t.Fatalf("restrictLandlockFull opens the witness from something other than the ruleset attributes %q it creates the ruleset from: the probe must exist exactly where the ruleset scopes abstract sockets", attrName)
			}
			opened, witnessName = i, name
		}
		if calls["landlockNoNewPrivs"] && nnp < 0 {
			nnp = i
		}
		if calls["landlockRestrictSelf"] && self < 0 {
			self = i
		}
	}
	if create < 0 || opened < 0 || witnessName == "" {
		t.Fatalf("restrictLandlockFull does not open the restriction witness from its ruleset attributes (create at %d, witness at %d)", create+1, opened+1)
	}
	if nnp < 0 || self < 0 || opened > nnp || opened > self {
		t.Fatalf("restrictLandlockFull opens the witness at statement %d, after no_new_privs (%d) or restrict_self (%d): it must exist before the domain does, outside it", opened+1, nnp+1, self+1)
	}
	// The control connect: exactly `if err := witness.control(); err != nil
	// { return nil, err }`, after no_new_privs and right before
	// restrict_self, so the restriction is the only change between it and
	// the observation's connect.
	control := -1
	for i, stmt := range restrict.Body.List {
		if isWitnessControl(stmt, witnessName) {
			if control >= 0 {
				t.Fatalf("restrictLandlockFull makes the witness's control connect twice (statements %d and %d)", control+1, i+1)
			}
			control = i
		}
	}
	if control < 0 {
		t.Fatalf("restrictLandlockFull does not make the witness's control connect and return its refusal: an EPERM after the restriction would not be attributable to it")
	}
	if control < nnp || control != self-1 {
		t.Fatalf("restrictLandlockFull makes the control connect at statement %d; want it after no_new_privs (statement %d) and right before restrict_self (statement %d)", control+1, nnp+1, self+1)
	}
	last, ok := restrict.Body.List[len(restrict.Body.List)-1].(*ast.ReturnStmt)
	if !ok || len(last.Results) != 2 || identName(last.Results[0]) != witnessName || identName(last.Results[1]) != "nil" {
		t.Fatalf("restrictLandlockFull does not end by returning the witness %q with a nil error", witnessName)
	}

	// landlockApply: the witness restrictLandlockFull returned is observed in
	// the statement between the thread comparison and the exec.
	applied, observed, exec := "", -1, -1
	for i, stmt := range apply.Body.List {
		if name, call, ok := assignedCall(stmt); ok && calleeName(call) == "restrictLandlockFull" {
			applied = name
		}
		if applied != "" && isObservation(stmt, applied) {
			observed = i
		}
		if callsIn(stmt, true)["unix.Exec"] {
			exec = i
		}
	}
	if applied == "" || observed < 0 {
		t.Fatalf("landlockApply does not pass the witness restrictLandlockFull returns to observeRestriction and return its refusal")
	}
	if writes := writesTo(apply.Body, applied); len(writes) != 1 {
		t.Fatalf("landlockApply writes the witness %s %d times; the witness it observes must be the one restrictLandlockFull returned", applied, len(writes))
	}
	if exec < 0 || observed != exec-1 {
		t.Fatalf("landlockApply observes its restriction at statement %d; want the statement right before the exec (statement %d)", observed+1, exec+1)
	}
	if ifStmt, ok := apply.Body.List[observed-1].(*ast.IfStmt); !ok || !callsIn(ifStmt.Cond, false)["unix.Gettid"] && (ifStmt.Init == nil || !callsIn(ifStmt.Init, false)["unix.Gettid"]) {
		t.Fatalf("landlockApply does not compare its thread id in the statement right before the observation (statement %d)", observed)
	}

	// observeRestriction: no_new_privs read back, EPERM required, the
	// witness closed.
	readsNNP := false
	ast.Inspect(observe.Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && calleeName(call) == "unix.PrctlRetInt" && len(call.Args) > 0 && mentionsSelector(call.Args[0], "unix", "PR_GET_NO_NEW_PRIVS") {
			readsNNP = true
		}
		return true
	})
	if !readsNNP {
		t.Error("observeRestriction does not read no_new_privs back with prctl(PR_GET_NO_NEW_PRIVS)")
	}
	if !mentionsSelector(observe.Body, "unix", "EPERM") {
		t.Error("observeRestriction does not require EPERM from the abstract-socket probe")
	}
	closes := false
	for name := range callsIn(observe.Body, false) {
		if strings.HasSuffix(name, ".close") {
			closes = true
		}
	}
	if !closes {
		t.Error("observeRestriction does not close the witness: the harness would inherit its descriptors")
	}

	// openRestrictionWitness keys the probe on the ruleset's abstract scope.
	if !mentionsSelector(open.Body, "unix", "LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET") {
		t.Error("openRestrictionWitness does not key the probe on the ruleset's abstract-socket scope")
	}

	// Every socket the stage creates is close-on-exec.
	sockets := 0
	ast.Inspect(file, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && calleeName(call) == "unix.Socket" {
			sockets++
			if len(call.Args) != 3 || !mentionsSelector(call.Args[1], "unix", "SOCK_CLOEXEC") {
				t.Errorf("%s creates a socket without SOCK_CLOEXEC: the harness could inherit it", stageSourceFile)
			}
		}
		return true
	})
	if sockets == 0 {
		t.Errorf("%s creates no socket: the abstract-socket probe is missing", stageSourceFile)
	}
}

// isWitnessControl reports whether stmt is exactly
// `if err := witness.control(); err != nil { return nil, err }`.
func isWitnessControl(stmt ast.Stmt, witness string) bool {
	ifStmt, ok := stmt.(*ast.IfStmt)
	if !ok || ifStmt.Init == nil || ifStmt.Else != nil || len(ifStmt.Body.List) != 1 {
		return false
	}
	errName, call, ok := assignedCall(ifStmt.Init)
	if !ok || errName == "" || calleeName(call) != witness+".control" || len(call.Args) != 0 {
		return false
	}
	cond, ok := ifStmt.Cond.(*ast.BinaryExpr)
	if !ok || cond.Op != token.NEQ || identName(cond.X) != errName || identName(cond.Y) != "nil" {
		return false
	}
	ret, ok := ifStmt.Body.List[0].(*ast.ReturnStmt)
	return ok && len(ret.Results) == 2 && identName(ret.Results[0]) == "nil" && identName(ret.Results[1]) == errName
}

// methodDecl returns the method declared in file under name, or nil.
func methodDecl(file *ast.File, name string) *ast.FuncDecl {
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil && fn.Recv != nil && fn.Name.Name == name {
			return fn
		}
	}
	return nil
}

// recvName returns a method's receiver name.
func recvName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) != 1 || len(fn.Recv.List[0].Names) != 1 {
		return ""
	}
	return fn.Recv.List[0].Names[0].Name
}

// returnsRefusal reports whether stmt is `return refuse(...)` (or
// `return nil, refuse(...)`).
func returnsRefusal(stmt ast.Stmt) bool {
	ret, ok := stmt.(*ast.ReturnStmt)
	if !ok || len(ret.Results) == 0 {
		return false
	}
	call, ok := ret.Results[len(ret.Results)-1].(*ast.CallExpr)
	return ok && calleeName(call) == "refuse"
}

// isNilGuard reports whether stmt is `if <cond> { return nil }` and returns
// the condition.
func isNilGuard(stmt ast.Stmt) (ast.Expr, bool) {
	ifStmt, ok := stmt.(*ast.IfStmt)
	if !ok || ifStmt.Init != nil || ifStmt.Else != nil || len(ifStmt.Body.List) != 1 {
		return nil, false
	}
	ret, ok := ifStmt.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 || identName(ret.Results[0]) != "nil" {
		return nil, false
	}
	return ifStmt.Cond, true
}

// isNoListener reports whether expr is exactly `<witness>.listener < 0`.
func isNoListener(expr ast.Expr, witness string) bool {
	cond, ok := expr.(*ast.BinaryExpr)
	if !ok || cond.Op != token.LSS {
		return false
	}
	sel, ok := cond.X.(*ast.SelectorExpr)
	lit, isLit := cond.Y.(*ast.BasicLit)
	return ok && isLit && identName(sel.X) == witness && sel.Sel.Name == "listener" && lit.Value == "0"
}

// TestLandlockStage_ObservationAcceptsOnlyEPERM pins the observation's
// statements in order, so it passes only on the two results it must:
//
//  1. defer the witness's close;
//  2. read no_new_privs with prctl(PR_GET_NO_NEW_PRIVS);
//  3. refuse if the read failed;
//  4. refuse unless the value is 1;
//  5. pass with no listener (`witness.listener < 0`): after the read, so
//     an unscoped ruleset still requires no_new_privs;
//  6. connect into the variable the read used;
//  7. pass exactly when `errors.Is(err, unix.EPERM)`;
//  8. refuse.
//
// No other statement returns nil: an earlier pass, an accepted EACCES, or any
// error accepted fails here.
func TestLandlockStage_ObservationAcceptsOnlyEPERM(t *testing.T) {
	file := parseStageSource(t, stageSourceFile)
	observe := funcDecl(file, "observeRestriction")
	if observe == nil || len(observe.Type.Params.List) != 1 || len(observe.Type.Params.List[0].Names) != 1 {
		t.Fatalf("%s has no observeRestriction(witness)", stageSourceFile)
	}
	witness := observe.Type.Params.List[0].Names[0].Name
	body := observe.Body.List
	fail := func(i int, want string) {
		t.Helper()
		t.Fatalf("observeRestriction statement %d is not %s: the observation must pass only on no_new_privs 1 and, with a listener, exactly EPERM", i+1, want)
	}
	if len(body) < 8 {
		fail(len(body), "followed by the rest of the observation (it has too few statements)")
	}
	if d, ok := body[0].(*ast.DeferStmt); !ok || calleeName(d.Call) != witness+".close" {
		fail(0, "`defer "+witness+".close()`")
	}
	nnpName, call, ok := assignedCall(body[1])
	errName := ""
	if assign, isAssign := body[1].(*ast.AssignStmt); isAssign && len(assign.Lhs) == 2 {
		errName = identName(assign.Lhs[1])
	}
	if !ok || calleeName(call) != "unix.PrctlRetInt" || len(call.Args) == 0 || !mentionsSelector(call.Args[0], "unix", "PR_GET_NO_NEW_PRIVS") || errName == "" {
		fail(1, "the no_new_privs read")
	}
	if ifStmt, ok := body[2].(*ast.IfStmt); !ok || ifStmt.Init != nil || len(ifStmt.Body.List) != 1 || !returnsRefusal(ifStmt.Body.List[0]) {
		fail(2, "a refusal when the read fails")
	} else if cond, ok := ifStmt.Cond.(*ast.BinaryExpr); !ok || cond.Op != token.NEQ || identName(cond.X) != errName || identName(cond.Y) != "nil" {
		fail(2, "a refusal when the read fails")
	}
	if ifStmt, ok := body[3].(*ast.IfStmt); !ok || ifStmt.Init != nil || len(ifStmt.Body.List) != 1 || !returnsRefusal(ifStmt.Body.List[0]) {
		fail(3, "a refusal unless no_new_privs is 1")
	} else if cond, ok := ifStmt.Cond.(*ast.BinaryExpr); !ok || cond.Op != token.NEQ || identName(cond.X) != nnpName {
		fail(3, "a refusal unless no_new_privs is 1")
	} else if lit, ok := cond.Y.(*ast.BasicLit); !ok || lit.Value != "1" {
		fail(3, "a refusal unless no_new_privs is 1")
	}
	if cond, ok := isNilGuard(body[4]); !ok || !isNoListener(cond, witness) {
		fail(4, "`if "+witness+".listener < 0 { return nil }`")
	}
	assign, ok := body[5].(*ast.AssignStmt)
	if !ok || len(assign.Lhs) != 1 || identName(assign.Lhs[0]) != errName || len(assign.Rhs) != 1 {
		fail(5, "the connect into "+errName)
	} else if call, ok := assign.Rhs[0].(*ast.CallExpr); !ok || calleeName(call) != witness+".connect" {
		fail(5, "the connect into "+errName)
	}
	cond, ok := isNilGuard(body[6])
	accept, isCall := cond.(*ast.CallExpr)
	if !ok || !isCall || calleeName(accept) != "errors.Is" || len(accept.Args) != 2 || identName(accept.Args[0]) != errName || !mentionsSelector(accept.Args[1], "unix", "EPERM") {
		fail(6, "`if errors.Is("+errName+", unix.EPERM) { return nil }`")
	}
	if sel, ok := accept.Args[1].(*ast.SelectorExpr); !ok || identName(sel.X) != "unix" || sel.Sel.Name != "EPERM" {
		fail(6, "`if errors.Is("+errName+", unix.EPERM) { return nil }`")
	}
	if !returnsRefusal(body[len(body)-1]) {
		fail(len(body)-1, "the closing refusal")
	}
	nils := 0
	ast.Inspect(observe.Body, func(n ast.Node) bool {
		if ret, ok := n.(*ast.ReturnStmt); ok && len(ret.Results) == 1 && identName(ret.Results[0]) == "nil" {
			nils++
		}
		return true
	})
	if nils != 2 {
		t.Fatalf("observeRestriction has %d `return nil` statements; want exactly the two pinned above", nils)
	}
}

// TestLandlockStage_WitnessControlRefusesOnFailure pins the witness's
// control connect: with a listener it connects, and a failure closes the
// witness and returns a refusal; the only other way out is the guard for no
// listener and the final pass. Removing the connect, ignoring its error, or
// passing on it fails here. TestLandlockStage_ObservesItsRestrictionBeforeExec
// pins where restrictLandlockFull calls it.
func TestLandlockStage_WitnessControlRefusesOnFailure(t *testing.T) {
	file := parseStageSource(t, stageSourceFile)
	control := methodDecl(file, "control")
	if control == nil || recvName(control) == "" {
		t.Fatalf("%s has no restrictionWitness.control method", stageSourceFile)
	}
	w := recvName(control)
	body := control.Body.List
	if len(body) != 3 {
		t.Fatalf("restrictionWitness.control has %d statements; want the listener guard, the connect with its refusal, and the pass", len(body))
	}
	if cond, ok := isNilGuard(body[0]); !ok || !isNoListener(cond, w) {
		t.Fatalf("restrictionWitness.control does not begin with `if %s.listener < 0 { return nil }`", w)
	}
	ifStmt, ok := body[1].(*ast.IfStmt)
	if !ok || ifStmt.Init == nil || ifStmt.Else != nil {
		t.Fatalf("restrictionWitness.control does not connect in `if err := %s.connect(); err != nil {...}`", w)
	}
	errName, call, ok := assignedCall(ifStmt.Init)
	if !ok || calleeName(call) != w+".connect" {
		t.Fatalf("restrictionWitness.control does not connect in `if err := %s.connect(); err != nil {...}`", w)
	}
	if cond, ok := ifStmt.Cond.(*ast.BinaryExpr); !ok || cond.Op != token.NEQ || identName(cond.X) != errName || identName(cond.Y) != "nil" {
		t.Fatalf("restrictionWitness.control does not refuse on every connect error")
	}
	closes := callsIn(ifStmt.Body, false)[w+".close"]
	if !closes || len(ifStmt.Body.List) == 0 || !returnsRefusal(ifStmt.Body.List[len(ifStmt.Body.List)-1]) {
		t.Fatalf("restrictionWitness.control does not close the witness and return a refusal when the connect fails")
	}
	if ret, ok := body[2].(*ast.ReturnStmt); !ok || len(ret.Results) != 1 || identName(ret.Results[0]) != "nil" {
		t.Fatalf("restrictionWitness.control does not end with `return nil`")
	}
}

// stageEnvReads are the calls that read the process environment.
var stageEnvReads = []string{"os.Getenv", "os.LookupEnv", "os.Environ", "os.ExpandEnv", "syscall.Getenv", "syscall.Environ", "unix.Getenv"}

// TestLandlockStage_ObservationReadsNoEnvironment pins that nothing on the
// path from the restriction to the exec takes input from the environment,
// so no variable can steer the restriction or its observation: the functions
// landlockApply calls, and everything they call in the package (the witness
// methods included), read no environment at all, and landlockApply reads it
// in exactly two places: the stage policy, in its first statement, before
// the restriction (`parseLandlockStage(os.Getenv(landlockStageEnv), ...)`),
// and the harness environment, built with os.Environ() from the stage's own
// after the restriction and before the test seam. That second read only
// builds the environment handed to the harness.
func TestLandlockStage_ObservationReadsNoEnvironment(t *testing.T) {
	fset, sources := packageSources(t)
	funcs := map[string]*ast.FuncDecl{}
	for _, src := range sources {
		for _, decl := range src.file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				funcs[fn.Name.Name] = fn // methods by name: the package has no clashes on this path
			}
		}
	}
	apply := funcs["landlockApply"]
	if apply == nil {
		t.Fatal("no landlockApply in the package")
	}
	// The callees reachable from landlockApply, by function or method name.
	reached := map[string]bool{}
	var walk func(fn *ast.FuncDecl)
	walk = func(fn *ast.FuncDecl) {
		for name := range callsIn(fn.Body, false) {
			callee := name
			if _, method, ok := strings.Cut(name, "."); ok {
				callee = method
			}
			next, ok := funcs[callee]
			if !ok || reached[callee] || callee == "landlockApply" {
				continue
			}
			reached[callee] = true
			walk(next)
		}
	}
	walk(apply)
	for _, must := range []string{"restrictLandlockFull", "openRestrictionWitness", "observeRestriction", "control", "connect", "close"} {
		if !reached[must] {
			t.Errorf("%s is not reached from landlockApply; update this test with the stage's path", must)
		}
	}
	for name := range reached {
		for call := range callsIn(funcs[name].Body, false) {
			if slices.Contains(stageEnvReads, call) {
				t.Errorf("%s reads the environment (%s) on the path from the restriction to the exec", name, call)
			}
		}
	}
	// landlockApply itself: the policy read and the harness environment.
	getenv, environ := 0, 0
	seam := -1
	for i, stmt := range apply.Body.List {
		if callsIn(stmt, true)["stageBeforeExec"] {
			seam = i
		}
	}
	for i, stmt := range apply.Body.List {
		ast.Inspect(stmt, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !slices.Contains(stageEnvReads, calleeName(call)) {
				return true
			}
			switch {
			case calleeName(call) == "os.Getenv" && len(call.Args) == 1 && identName(call.Args[0]) == "landlockStageEnv" && i == 0:
				getenv++
			case calleeName(call) == "os.Environ" && (seam < 0 || i < seam):
				environ++
			default:
				t.Errorf("%s: landlockApply reads the environment (%s) outside the policy read and the harness environment", fset.Position(call.Pos()), calleeName(call))
			}
			return true
		})
	}
	if getenv != 1 || environ != 2 {
		t.Errorf("landlockApply reads the policy %d times and the environment %d times; want the policy once in its first statement and the environment twice where the harness environment is built", getenv, environ)
	}
}

// TestLandlockStage_NoPackageLevelEnvironmentReads pins that no
// package-level state can carry the environment into the stage: no
// package-level variable is initialised from it and no init function reads
// it, whether directly, through a function value such as
// `var getenv = os.Getenv`, or through a package function the initialiser
// refers to. Such state is settled before the stage runs, so it would bypass
// the single policy read TestLandlockStage_ObservationReadsNoEnvironment
// pins. Functions are followed by name, methods included, which can only
// over-report.
func TestLandlockStage_NoPackageLevelEnvironmentReads(t *testing.T) {
	fset, sources := packageSources(t)
	type root struct {
		what string
		node ast.Node
	}
	funcs := map[string][]*ast.FuncDecl{}
	var roots []root
	for _, src := range sources {
		for _, decl := range src.file.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				switch {
				case decl.Body == nil:
				case decl.Recv == nil && decl.Name.Name == "init":
					roots = append(roots, root{"an init function", decl.Body})
				default:
					funcs[decl.Name.Name] = append(funcs[decl.Name.Name], decl)
				}
			case *ast.GenDecl:
				if decl.Tok != token.VAR {
					continue
				}
				for _, spec := range decl.Specs {
					value := spec.(*ast.ValueSpec)
					names := make([]string, 0, len(value.Names))
					for _, name := range value.Names {
						names = append(names, name.Name)
					}
					for _, v := range value.Values {
						roots = append(roots, root{"the initialiser of package-level variable " + strings.Join(names, ", "), v})
					}
				}
			}
		}
	}
	if len(roots) == 0 {
		t.Fatal("no package-level variable initialisers in the package; the parse is wrong")
	}
	for _, r := range roots {
		seen := map[string]bool{}
		var check func(node ast.Node, via string)
		check = func(node ast.Node, via string) {
			ast.Inspect(node, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					if read := identName(n.X) + "." + n.Sel.Name; slices.Contains(stageEnvReads, read) {
						t.Errorf("%s: %s reads the environment (%s%s)", fset.Position(n.Pos()), r.what, read, via)
					}
				case *ast.Ident:
					if decls := funcs[n.Name]; len(decls) > 0 && !seen[n.Name] {
						seen[n.Name] = true
						for _, fn := range decls {
							check(fn.Body, " in "+n.Name)
						}
					}
				}
				return true
			})
		}
		check(r.node, "")
	}
}

// TestStageBeforeExec_OnlyTestsAssignIt keeps the stage's test seam out of
// production: stageBeforeExec is declared without a value, and no file of
// the package other than a _test.go file assigns it or takes its address.
// Only tests can then set it, and no environment variable or argument read
// by production code reaches it.
func TestStageBeforeExec_OnlyTestsAssignIt(t *testing.T) {
	const seam = "stageBeforeExec"
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	declared := false
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file := parseStageSource(t, name)
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec:
				for _, ident := range n.Names {
					if ident.Name != seam {
						continue
					}
					declared = true
					if len(n.Values) > 0 {
						t.Errorf("%s declares %s with a value; it must be nil outside tests", name, seam)
					}
				}
			case *ast.AssignStmt:
				for _, lhs := range n.Lhs {
					if ident, ok := lhs.(*ast.Ident); ok && ident.Name == seam {
						t.Errorf("%s assigns %s; only _test.go files may", name, seam)
					}
				}
			case *ast.UnaryExpr:
				if ident, ok := n.X.(*ast.Ident); ok && ident.Name == seam && n.Op == token.AND {
					t.Errorf("%s takes the address of %s; only _test.go files may set it", name, seam)
				}
			case *ast.RangeStmt:
				for _, e := range []ast.Expr{n.Key, n.Value} {
					if e != nil && identName(e) == seam {
						t.Errorf("%s assigns %s in a range clause; only _test.go files may", name, seam)
					}
				}
			}
			return true
		})
	}
	if !declared {
		t.Fatalf("no non-test file declares %s; update this test with the seam", seam)
	}
}

// TestStageBeforeExec_UsedOnlyByTheStage pins every use of the seam in the
// package's non-test files, whatever their build constraints, to a list: its
// declaration, and in landlockApply exactly one
// `if stageBeforeExec != nil { stageBeforeExec() }`. Any other mention — an
// assignment in any form, a range clause, its address, passing it on, a
// second call, a linkname directive naming it — fails, so a form of writing
// it that TestStageBeforeExec_OnlyTestsAssignIt does not know still cannot
// reach production.
func TestStageBeforeExec_UsedOnlyByTheStage(t *testing.T) {
	const seam = "stageBeforeExec"
	fset, sources := packageSources(t)
	allowed := map[*ast.Ident]bool{}
	guarded := 0
	for _, src := range sources {
		for _, decl := range src.file.Decls {
			switch decl := decl.(type) {
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					if value, ok := spec.(*ast.ValueSpec); ok {
						for _, ident := range value.Names {
							if ident.Name == seam && len(value.Values) == 0 && src.name == stageSourceFile {
								allowed[ident] = true
							}
						}
					}
				}
			case *ast.FuncDecl:
				if decl.Body == nil || decl.Recv != nil || decl.Name.Name != "landlockApply" || src.name != stageSourceFile {
					continue
				}
				for _, stmt := range decl.Body.List {
					ifStmt, ok := stmt.(*ast.IfStmt)
					if !ok || ifStmt.Init != nil || ifStmt.Else != nil || len(ifStmt.Body.List) != 1 {
						continue
					}
					cond, ok := ifStmt.Cond.(*ast.BinaryExpr)
					if !ok || cond.Op != token.NEQ || identName(cond.X) != seam || identName(cond.Y) != "nil" {
						continue
					}
					expr, ok := ifStmt.Body.List[0].(*ast.ExprStmt)
					if !ok {
						continue
					}
					call, ok := expr.X.(*ast.CallExpr)
					if !ok || identName(call.Fun) != seam || len(call.Args) != 0 {
						continue
					}
					guarded++
					allowed[cond.X.(*ast.Ident)] = true
					allowed[call.Fun.(*ast.Ident)] = true
				}
			}
		}
	}
	if guarded != 1 {
		t.Fatalf("landlockApply calls the seam through %d `if %s != nil { %s() }` statements; want exactly one", guarded, seam, seam)
	}
	for _, src := range sources {
		ast.Inspect(src.file, func(n ast.Node) bool {
			if ident, ok := n.(*ast.Ident); ok && ident.Name == seam && !allowed[ident] {
				t.Errorf("%s mentions %s outside its declaration and its one guarded call", fset.Position(ident.Pos()), seam)
			}
			return true
		})
		for _, group := range src.file.Comments {
			for _, comment := range group.List {
				if strings.Contains(comment.Text, "go:linkname") && strings.Contains(comment.Text, seam) {
					t.Errorf("%s names %s in a linkname directive", fset.Position(comment.Pos()), seam)
				}
			}
		}
	}
}
