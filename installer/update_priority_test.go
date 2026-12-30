package installer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/daemon"
	"github.com/RenseiAI/donmai/installer/servicepriority"
)

type acceptingVerifier struct{}

func (acceptingVerifier) Verify(context.Context, string, string) (bool, string) { return true, "" }

// TestUpdate_KeepsServiceDefinitionAndPriority pins what an update, as opposed
// to an install, does to the service: it swaps the binary at the path the
// service runs and asks the service manager for a restart. It neither rewrites
// the service definition nor touches the saved mode, so the restarted daemon
// keeps its process priority, and so does the next install without a mode.
func TestUpdate_KeepsServiceDefinitionAndPriority(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("installer only supports darwin/linux; this is %s", runtime.GOOS)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	hostBin := filepath.Join(home, "donmai")
	if err := os.WriteFile(hostBin, []byte("old binary"), 0o600); err != nil {
		t.Fatalf("seed host binary: %v", err)
	}
	install := func(priority ProcessPriority) (InstallResult, string) {
		t.Helper()
		res, err := Install(InstallOptions{HostBinPath: hostBin, ProcessPriority: priority, SkipServiceManager: true})
		if err != nil {
			t.Fatalf("Install(priority=%q): %v", priority, err)
		}
		return res, readTestFile(t, res.ServicePath)
	}

	installed, before := install(ProcessPriorityInteractive)
	if runtime.GOOS == "darwin" && !strings.Contains(before, "<string>Interactive</string>") {
		t.Fatalf("installed plist has no ProcessType=Interactive:\n%s", before)
	}

	const newBinary = "new binary"
	digest := sha256.Sum256([]byte(newBinary))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/latest.json"):
			_ = json.NewEncoder(w).Encode(daemon.VersionManifest{Version: "9.9.9", SHA256: hex.EncodeToString(digest[:])})
		case strings.HasSuffix(r.URL.Path, ".sigstore"):
			_, _ = w.Write([]byte("signature"))
		default:
			_, _ = w.Write([]byte(newBinary))
		}
	}))
	t.Cleanup(srv.Close)
	exitCode := -1
	res, err := daemon.NewUpdater(daemon.UpdaterOptions{
		CurrentVersion:    "0.1.0",
		CurrentBinaryPath: hostBin,
		Config:            daemon.AutoUpdateConfig{Channel: daemon.ChannelStable},
		CDNBase:           srv.URL,
		Verifier:          acceptingVerifier{},
		ExitFn:            func(code int) { exitCode = code },
	}).RunUpdate(context.Background())
	if err != nil || !res.Updated {
		t.Fatalf("RunUpdate() = (%+v, %v), want an applied update", res, err)
	}
	if exitCode != daemon.ExitCodeRestart {
		t.Errorf("update exited with %d, want the restart request %d", exitCode, daemon.ExitCodeRestart)
	}
	if got := readTestFile(t, hostBin); got != newBinary {
		t.Fatalf("host binary = %q, want the update to have replaced it", got)
	}

	if after := readTestFile(t, installed.ServicePath); after != before {
		t.Errorf("update rewrote the service definition\n--- before ---\n%s\n--- after ---\n%s", before, after)
	}
	if mode, found, err := servicepriority.Load(); err != nil || !found || mode != servicepriority.Interactive {
		t.Errorf("saved mode after update = (%q, %v, %v), want interactive", mode, found, err)
	}

	again, content := install("")
	if again.ProcessPriority != ProcessPriorityInteractive || again.ProcessPrioritySource != ProcessPrioritySourceSaved {
		t.Errorf("install after update = (%q, %q), want the saved interactive mode", again.ProcessPriority, again.ProcessPrioritySource)
	}
	if content != before {
		t.Errorf("install after update changed the service definition:\n%s", content)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path) //nolint:gosec // path under the test's temp home
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(content)
}
