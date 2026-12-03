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
var stagePerThreadCalls = []string{"takeForeground", "restrictLandlockFull", "landlockNoNewPrivs", "landlockRestrictSelf", "unix.Exec"}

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
	if seam < 0 || !(seam < check && check == exec-1) {
		t.Fatalf("%s: want the seam (statement %d), then the thread check (statement %d), then the exec (statement %d) right after it", execFn.Name.Name, seam+1, check+1, exec+1)
	}

	// The per-thread system calls are reached only from the locked
	// function, through restrictLandlockFull.
	for callee, allowed := range map[string]string{
		"restrictLandlockFull": execFn.Name.Name,
		"landlockNoNewPrivs":   "restrictLandlockFull",
		"landlockRestrictSelf": "restrictLandlockFull",
	} {
		got := callers[callee]
		if len(got) != 1 || got[0] != allowed {
			t.Errorf("%s is called from %v; want only %s, so it runs on the locked thread", callee, got, allowed)
		}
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
