//go:build darwin || linux

package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/RenseiAI/donmai/sessionshim"
)

// A replacement that holds the same Git objects as the original (a copy that
// was reset, or a shared clone) can push the recovery commit, so nothing but
// the identity of the folder shows that the session's work is gone.
func TestMoveFolderSharedObjects(t *testing.T) {
	reset := `; git -C "$new" reset -q --hard "origin/$7"; git -C "$new" clean -fdq`
	for _, tc := range []struct{ name, script string }{
		{"nested copy reset", `new="$2/copy"; cp -R "$5" "$new"` + reset + `; mv "$5" "$3"; mv "$new" "$5"`},
		{"nested shared clone", `new="$2/copy"; git clone -q --shared -b "$7" "$5" "$new"; git -C "$new" remote set-url origin "$8"; git -C "$new" fetch -q; git -C "$new" reset -q --hard "origin/$7"; mv "$5" "$3"; mv "$new" "$5"`},
		{"root copy reset", `cp -R "$1" "$1.copy"; new="$1.copy/app"` + reset + `; mv "$1" "$3"; mv "$1.copy" "$1"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFolderSwapFixture(t)
			script := `set -e; ` + tc.script + `; : > "$6"`
			d, _, shim, _ := startAndAdoptPTYShim(t, "org", "live", fx.workareaRoot, fx.repoDir, []string{
				"sh", "-c", "cat; " + script, "sh",
				fx.workareaRoot, fx.spare, fx.away, fx.link, fx.repoDir, fx.done, fx.branch, fx.bareRemote,
			})
			shim.SetPTYMoveHooks(sessionshim.PTYMoveHooks{CleanExitBytes: []byte{4}})
			w := postMove(d, folderSwapBody)
			if _, err := os.Stat(fx.done); err != nil {
				t.Fatalf("exit script did not finish: %v (%d %s)", err, w.Code, w.Body)
			}
			if _, err := os.Stat(filepath.Join(fx.repoDir, "new_feature.go")); err == nil {
				t.Fatal("the replacement still holds the original work, the case proves nothing")
			}
			requireFolderIncomplete(t, fx, w, true)
		})
	}
}
