package codesurvival

import (
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

// handlerPackage stands in for net/http and encoding/json. Building the real
// ones takes seconds per scan. Functions that take a Command and a []string are
// entrypoints just like HTTP handlers. Nothing here calls a bare func(), so
// whether a helper is reached depends on the scanned code alone.
const handlerPackage = `package cobra
type Command interface{ Body() Reader }
type Reader interface{ Read([]byte) (int, error) }
type HandlerFunc func(Command, []string)
type Unmarshaler interface{ Unmarshal([]byte) error }
type Decoder struct{ r Reader }
func NewDecoder(r Reader) *Decoder { return &Decoder{r} }
func (d *Decoder) Decode(v any) error {
 if u, ok := v.(Unmarshaler); ok { return u.Unmarshal(nil) }
 _, err := d.r.Read(nil)
 return err
}
`

// writeHandlerModule writes lib next to the handlerPackage it imports. With
// main it adds a main package that makes the calls in use. Main also calls
// hook, which nothing sets. Rapid type analysis knows that, but class hierarchy
// analysis would take it for a call of every func().
func writeHandlerModule(t *testing.T, lib string, main bool, use string) string {
	t.Helper()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module sample\n\ngo 1.23\n")
	mustWrite(t, filepath.Join(dir, "cobra/cobra.go"), handlerPackage)
	mustWrite(t, filepath.Join(dir, "lib/lib.go"), lib)
	if main {
		name := "lib"
		if use == "" {
			name = "_"
		}
		mustWrite(t, filepath.Join(dir, "main.go"), "package main\nimport "+name+" \"sample/lib\"\nvar hook func()\nfunc main(){\n"+use+"\nhook()\n}")
	}
	return dir
}

func TestGenericHandlerChains(t *testing.T) {
	const lib = `package lib
import "sample/cobra"
func leaf() {}
func Dead() {}
// Nothing calls Drop, so it must not keep Dead alive.
type Idle[T any] struct{}
func (Idle[T]) Drop() { Dead() }
`
	const handler = `(c cobra.Command, a []string)`
	const decode = `{ var v T; cobra.NewDecoder(c.Body()).Decode(&v); leaf() }`
	const inner = "func Inner[T any]" + handler + decode + "\n"
	const outer = "func Outer[T any]" + handler
	const dispatch = `type Doer interface{ M() }
type S[T any] struct{}
func (S[T]) M(){ leaf() }
`
	const call = "lib.Outer[int](nil,nil)"
	chain := []string{"Outer", "Inner", "leaf"}
	for _, tc := range []struct {
		name, source, use string
		hot               []string
	}{
		{"dispatch", dispatch + outer + "{ var d Doer = S[T]{}; d.M() }", call, []string{"Outer", "(S).M", "leaf"}},
		{"direct", inner + outer + "{ Inner[T](c,a) }", call, chain},
		{"closure", "func Inner[T any]() cobra.HandlerFunc { return func" + handler + decode + " }\n" +
			"func Outer[T any]() cobra.HandlerFunc { return Inner[T]() }", "lib.Outer[int]()(nil,nil)", []string{"leaf"}},
		{"nested", inner + outer + "{ Inner[map[string][]*T](c,a) }", call, chain},
		{"box", "type Box[T any] struct{ V T }\n" + inner + outer + "{ Inner[Box[T]](c,a) }", call, chain},
		{"local", inner + outer + "{ type req struct{ B T }; Inner[req](c,a) }", call, chain},
		{"middleware", `func Wrap[T any](next cobra.HandlerFunc) cobra.HandlerFunc {
 return func(c cobra.Command, a []string) { next(c,a) }
}
func With[T any]() cobra.HandlerFunc { return Wrap[T](func` + handler + decode + ") }", "lib.With[int]()(nil,nil)", []string{"leaf"}},
		{"method", "type S[T any] struct{}\nfunc (S[T]) ServeHTTP" + handler + decode + "\n" +
			outer + "{ S[T]{}.ServeHTTP(c,a) }", call, []string{"leaf"}},
		{"alias", inner + outer + `{
 type req = interface{ interface{ Read() chan [1]T } }
 Inner[req](c,a)
}`, call, chain},
		{"aliasBox", "type Box[T any] struct{}\n" + inner + outer + "{ type req = Box[T]; Inner[req](c,a) }", call, chain},
		{"recursive", "type Node[T any] struct{ V T; Next *Node[T] }\n" + inner + outer + "{ Inner[Node[T]](c,a) }", call, chain},
	} {
		for _, mode := range []string{"library", "imported", "instantiated"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				use := ""
				if mode == "instantiated" {
					use = tc.use
				}
				dir := writeHandlerModule(t, lib+tc.source, mode != "library", use)
				var logs strings.Builder
				log := slog.New(slog.NewTextHandler(&logs, nil))
				res := analyzeGoReachability(t.Context(), log, dir, map[string][]int{"lib/lib.go": {3}})
				if res.partial || res.diagnostic != "" || logs.Len() != 0 {
					t.Fatalf("partial=%t diagnostic=%q logs=%s", res.partial, res.diagnostic, logs.String())
				}
				got := map[string]SymbolReachability{}
				for _, span := range res.spans {
					got[span.symbol] = span.reachable
				}
				if got["Dead"] != ReachableCold {
					t.Errorf("Dead got %s want cold", got["Dead"])
				}
				for _, name := range tc.hot {
					if got[name] != ReachableHot {
						t.Errorf("%s got %s want hot", name, got[name])
					}
				}
			})
		}
	}
}
