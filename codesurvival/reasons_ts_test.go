package codesurvival

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

type stalledRunner struct{ stubTSRunner }

func (*stalledRunner) run(ctx context.Context, _, _ string, _ []string) ([]byte, error) {
	<-ctx.Done()
	return nil, errors.New("signal: killed")
}

func TestTSReasons(t *testing.T) {
	files := map[string][]int{"main.ts": {1}}
	for _, tc := range []struct {
		name, out string
		err       error
		want      ScanSkipReason
	}{
		{"timeout", `{"status":"partial","reason":"timeout"}`, nil, "reachability_timeout"},
		{"error", `{"status":"partial","reason":"error"}`, nil, "reachability_error"},
		{"missing", `{"status":"partial","reason":"missing"}`, nil, "pool_incapable_node"},
		{"old", `{"status":"partial"}`, nil, "reachability_error"},
		{"unknown", `{"status":"partial","reason":"some/file"}`, nil, "reachability_error"},
		{"invalid", "{", nil, "reachability_error"},
		{"crash", "", errors.New("signal: killed"), "reachability_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := analyzeTSReachability(t.Context(), discardLogger(), &stubTSRunner{avail: true, out: []byte(tc.out), err: tc.err}, "", files)
			if !r.partial || r.reason != tc.want {
				t.Fatalf("got %+v, want %s", r, tc.want)
			}
		})
	}
	t.Run("deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := analyzeTSReachability(t.Context(), discardLogger(), &stalledRunner{stubTSRunner{avail: true}}, "", files)
			if !r.partial || r.reason != "reachability_timeout" {
				t.Fatalf("got %+v", r)
			}
		})
	})
	t.Run("no node", func(t *testing.T) {
		t.Setenv(envTSReachabilityScript, "reachability/ts-morph/reachability.js")
		t.Setenv(envNodeBin, "node")
		t.Setenv("PATH", t.TempDir())
		r := analyzeTSReachability(t.Context(), discardLogger(), execTSRunner{}, "", files)
		if !r.partial || r.reason != "pool_incapable_node" {
			t.Fatalf("got %+v", r)
		}
	})
}

func TestScriptReasons(t *testing.T) {
	script, err := os.ReadFile("reachability/ts-morph/reachability.js")
	if err != nil {
		t.Fatal(err)
	}
	const stub = `
exports.Project = class {
  addSourceFileAtPathIfExists(file) {
    if (file.endsWith("bad.ts")) throw Error("parse fault")
    return {
      getExportedDeclarations: () => new Map([["main", [{}]]]),
      getFunctions: () => [], getClasses: () => [], getVariableDeclarations: () => []
    }
  }
}`
	for _, tc := range []struct{ name, files, timeout, cap, want string }{
		{"time", "main.ts", "-1", "2", "timeout"},
		{"cap", "main.ts,b.ts", "60000", "1", "error"},
		{"parse", "bad.ts", "60000", "2", "error"},
		{"both", "bad.ts,main.ts", "-1", "2", "timeout"},
		{"absent", "main.ts", "60000", "2", "missing"},
		{"complete", "main.ts", "60000", "2", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := root.Close(); err != nil {
					t.Error(err)
				}
			}()
			if err := root.WriteFile("reachability.js", script, 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.name != "absent" {
				mustWrite(t, filepath.Join(dir, "node_modules/ts-morph/index.js"), stub)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "node", "--no-global-search-paths", "reachability.js")
			cmd.Args = append(cmd.Args, "--files", tc.files, "--timeout-ms", tc.timeout, "--max-files", tc.cap)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			report, err := parseTSReport(out)
			status := "partial"
			if tc.want == "" {
				status = "ok"
			}
			if err != nil || report.Status != status || report.Reason != tc.want {
				t.Fatalf("want %s %q, got %s (%v)", status, tc.want, out, err)
			}
		})
	}
}
