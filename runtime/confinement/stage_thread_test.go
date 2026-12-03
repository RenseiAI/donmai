package confinement

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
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

// comparesThread reports whether ifStmt reads unix.Gettid() and the
// recorded id in its condition and returns from its body without execing.
func comparesThread(ifStmt *ast.IfStmt, recorded string) bool {
	cond := &ast.BlockStmt{List: []ast.Stmt{&ast.ExprStmt{X: ifStmt.Cond}}}
	if ifStmt.Init != nil {
		cond.List = append(cond.List, ifStmt.Init)
	}
	reads := false
	ast.Inspect(cond, func(n ast.Node) bool {
		if ident, ok := n.(*ast.Ident); ok && ident.Name == recorded {
			reads = true
		}
		return true
	})
	if !reads || !callsIn(cond, false)["unix.Gettid"] || callsIn(ifStmt.Body, false)["unix.Exec"] {
		return false
	}
	returns := false
	for _, stmt := range ifStmt.Body.List {
		if _, ok := stmt.(*ast.ReturnStmt); ok {
			returns = true
		}
	}
	return returns
}

// TestLandlockStage_LocksItsThreadThroughExec pins the stage's thread rule
// in the source: the one function that execs the harness locks its
// goroutine to its thread with an unconditional runtime.LockOSThread()
// before the first call that must share the exec's thread, execs in its own
// body (not in a goroutine, a deferred call or a function literal), and
// nothing in the file ever unlocks. It records its thread id right after
// the lock and, in the statement right before the exec and after the test
// seam, refuses if the current thread differs. The per-thread system calls
// are reached only through that function, so no other path runs them on a
// thread the exec may not use.
func TestLandlockStage_LocksItsThreadThroughExec(t *testing.T) {
	file := parseStageSource(t, stageSourceFile)
	var execFn *ast.FuncDecl
	callers := map[string][]string{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		all := callsIn(fn.Body, false)
		for name := range all {
			callers[name] = append(callers[name], fn.Name.Name)
		}
		if all["unix.Exec"] {
			if execFn != nil {
				t.Fatalf("%s execs in both %s and %s; the stage must exec from one locked function", stageSourceFile, execFn.Name.Name, fn.Name.Name)
			}
			execFn = fn
		}
	}
	if execFn == nil {
		t.Fatalf("%s has no unix.Exec call; the stage execs the harness", stageSourceFile)
	}
	if !callsIn(execFn.Body, true)["unix.Exec"] {
		t.Fatalf("%s execs only inside a goroutine, a deferred call or a function literal; the exec must run in its own body, on the locked thread", execFn.Name.Name)
	}
	if callers["runtime.UnlockOSThread"] != nil {
		t.Fatalf("%s calls runtime.UnlockOSThread in %v; the stage's thread must stay locked through the exec", stageSourceFile, callers["runtime.UnlockOSThread"])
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
			}
			return true
		})
	}
	if !declared {
		t.Fatalf("no non-test file declares %s; update this test with the seam", seam)
	}
}
