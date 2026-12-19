//go:build darwin && launchd_smoke

package launchd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	envLaunchdSmokeGate = "DONMAI_LAUNCHD_SMOKE"
	smokeSessionID      = "22222222-2222-4222-8222-222222222222"
	smokeProjectID      = "launchd-smoke-proj"
)

type smokeStatus struct {
	PID         int    `json:"pid"`
	Version     string `json:"version"`
	SessionShim struct {
		Adopted []smokeAdopted `json:"adopted"`
	} `json:"sessionShim"`
}

type smokeAdopted struct {
	SessionID            string `json:"sessionId"`
	Source               string `json:"source"`
	ControllerGeneration uint64 `json:"controllerGeneration"`
	HarnessPID           int    `json:"harnessPid"`
	HarnessStartedAt     int64  `json:"harnessStartedAt"`
	ProtocolVersion      uint32 `json:"protocolVersion"`
}

type smokeOrchestrator struct {
	server *httptest.Server

	sessionID string
	projectID string
	repoURL   string
	trigger   string
	started   string

	mu            sync.Mutex
	registrations int
	dispatched    bool
	terminals     map[string]string
	commitCount   int
}

func newSmokeOrchestrator(t *testing.T, repoURL, trigger, started string) *smokeOrchestrator {
	t.Helper()
	o := &smokeOrchestrator{
		sessionID: smokeSessionID,
		projectID: smokeProjectID,
		repoURL:   repoURL,
		trigger:   trigger,
		started:   started,
		terminals: make(map[string]string),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/workers/", o.handleWorkers)
	mux.HandleFunc("/api/sessions/", o.handleSessions)
	o.server = httptest.NewServer(mux)
	t.Cleanup(o.server.Close)
	return o
}

func (o *smokeOrchestrator) handleWorkers(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/workers/register" {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
		o.mu.Lock()
		o.registrations++
		n := o.registrations
		o.mu.Unlock()
		writeSmokeJSON(w, http.StatusOK, map[string]any{
			"workerId":              "worker-launchd-smoke-" + strconv.Itoa(n),
			"runtimeToken":          "token-launchd-smoke-" + strconv.Itoa(n),
			"runtimeTokenExpiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"heartbeatInterval":     5000,
			"pollInterval":          1000,
		})
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/workers/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	switch parts[1] {
	case "heartbeat":
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
		writeSmokeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case "poll":
		o.mu.Lock()
		dispatch := !o.dispatched
		o.dispatched = true
		o.mu.Unlock()
		if !dispatch {
			writeSmokeJSON(w, http.StatusOK, map[string]any{"work": []any{}})
			return
		}
		item := map[string]any{
			"sessionId":  o.sessionID,
			"projectId":  o.projectID,
			"repository": o.repoURL,
			"ref":        "main",
			"workType":   "acceptance",
			"body":       "hold headless seat across launchctl kickstart",
			"resolvedProfile": map[string]any{
				"harness":  "pi",
				"provider": "pi",
			},
			"env": map[string]string{
				"FAKE_HARNESS_TRIGGER":      o.trigger,
				"FAKE_HARNESS_STARTED":      o.started,
				"FAKE_HARNESS_TRIGGER_WAIT": "5m",
				"FAKE_HARNESS_REPLY":        "ok",
			},
		}
		writeSmokeJSON(w, http.StatusOK, map[string]any{
			"work":              []any{item},
			"preClaimed":        true,
			"claimedSessionIds": []string{o.sessionID},
		})
	default:
		http.NotFound(w, r)
	}
}

func (o *smokeOrchestrator) handleSessions(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/sessions/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	sessionID, route := parts[0], parts[1]
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 2<<20))

	o.mu.Lock()
	defer o.mu.Unlock()
	switch route {
	case "lock-refresh":
		if _, done := o.terminals[sessionID]; done {
			writeSmokeJSON(w, http.StatusOK, map[string]any{"refreshed": false, "stop": true})
			return
		}
		writeSmokeJSON(w, http.StatusOK, map[string]any{"refreshed": true})
	case "step-heartbeat":
		writeSmokeJSON(w, http.StatusOK, map[string]any{"stored": true})
	case "status":
		var payload struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil || payload.Status == "" {
			http.Error(w, "status required", http.StatusBadRequest)
			return
		}
		if payload.Status == "running" {
			writeSmokeJSON(w, http.StatusOK, map[string]any{"observed": true})
			return
		}
		sum := sha256.Sum256(raw)
		digest := hex.EncodeToString(sum[:])
		if prev, exists := o.terminals[sessionID]; exists {
			if prev == digest {
				writeSmokeJSON(w, http.StatusOK, map[string]any{"committed": true, "revision": "rev-" + prev[:12], "replay": true})
				return
			}
			http.Error(w, "conflict", http.StatusConflict)
			return
		}
		o.terminals[sessionID] = digest
		o.commitCount++
		writeSmokeJSON(w, http.StatusOK, map[string]any{"committed": true, "revision": "rev-" + digest[:12]})
	default:
		writeSmokeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

func (o *smokeOrchestrator) snapshot() (registrations int, dispatched bool, commits int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.registrations, o.dispatched, o.commitCount
}

func writeSmokeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func reserveFreeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func repoRootForLaunchdSmoke(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}

func initSmokeBareRepo(t *testing.T, dir string) string {
	t.Helper()
	src := filepath.Join(dir, "repo-src")
	bare := filepath.Join(dir, "repo.git")
	for _, args := range [][]string{
		{"init", "-b", "main", src},
		{"-C", src, "-c", "user.name=Smoke", "-c", "user.email=smoke@example.invalid", "commit", "--allow-empty", "-m", "init"},
		{"clone", "--bare", src, bare},
	} {
		//nolint:gosec // G204: fixed git commands in test temp dir
		cmd := exec.Command("git", args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return "file://" + bare
}

func fetchSmokeStatus(client *http.Client, url string) (smokeStatus, error) {
	resp, err := client.Get(url)
	if err != nil {
		return smokeStatus{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return smokeStatus{}, fmt.Errorf("status HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var st smokeStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return smokeStatus{}, err
	}
	return st, nil
}

// TestLaunchdHeadlessSeatSurvivesKickstart is the real macOS launchd smoke
// test: it installs a throwaway LaunchAgent generated by GeneratePlist (with
// AbandonProcessGroup=true), launches one headless seat with
// sessionShim.enableHeadlessOwnership on, restarts the daemon job via
// `launchctl kickstart -k`, and verifies the seat process survives with
// unchanged PID/start identity, controller generation advancing by 1, and
// exactly one terminal commit once released.
//
// Gated behind both `//go:build darwin && launchd_smoke` and
// `DONMAI_LAUNCHD_SMOKE=1` so it never runs against an operator's live
// service; it uses an isolated temporary HOME, ephemeral port, and throwaway
// launchd label.
func TestLaunchdHeadlessSeatSurvivesKickstart(t *testing.T) {
	if os.Getenv(envLaunchdSmokeGate) != "1" {
		t.Skipf("set %s=1 to run the real macOS launchd smoke test", envLaunchdSmokeGate)
	}

	smokeHome, err := os.MkdirTemp("/tmp", "dls")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(smokeHome) })

	root := repoRootForLaunchdSmoke(t)
	binDir := filepath.Join(smokeHome, "bin")
	localBinDir := filepath.Join(smokeHome, ".local", "bin")
	donmaiDir := filepath.Join(smokeHome, ".donmai")
	logDir := filepath.Join(smokeHome, "logs")
	agentsDir := filepath.Join(smokeHome, "Library", "LaunchAgents")
	for _, d := range []string{binDir, localBinDir, donmaiDir, logDir, agentsDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	donmaiBin := filepath.Join(binDir, "donmai")
	piBin := filepath.Join(localBinDir, "pi")
	build := func(out, pkg string) {
		//nolint:gosec // G204: fixed go build commands for smoke artifacts
		cmd := exec.Command("go", "build", "-o", out, pkg)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GOWORK=off")
		if combined, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build %s: %v\n%s", pkg, err, combined)
		}
	}
	build(donmaiBin, "./cmd/donmai")
	build(piBin, "./upgradeacceptance/testdata/fakeharness")

	repoURL := initSmokeBareRepo(t, smokeHome)
	triggerFile := filepath.Join(smokeHome, "trigger")
	startedFile := filepath.Join(smokeHome, "started")
	orch := newSmokeOrchestrator(t, repoURL, triggerFile, startedFile)

	configYAML := fmt.Sprintf(`apiVersion: donmai.dev/v1
kind: LocalDaemon
machine:
  id: launchd-smoke
capacity:
  maxConcurrentSessions: 2
projects:
  - id: %s
    repository: %s
orchestrator:
  url: %s
  authToken: rsp_live_launchd_smoke
sessionShim:
  enableAdoption: true
  enableOwnership: true
  enableHeadlessOwnership: true
`, smokeProjectID, repoURL, orch.server.URL)
	if err := os.WriteFile(filepath.Join(donmaiDir, "daemon.yaml"), []byte(configYAML), 0o600); err != nil {
		t.Fatalf("write daemon.yaml: %v", err)
	}

	// Generate the real plist with HOME set to smokeHome so HOME and PATH
	// (including <smokeHome>/.local/bin for fakeharness) are populated by
	// production GeneratePlist.
	t.Setenv("HOME", smokeHome)
	logPath := filepath.Join(logDir, "daemon.log")
	errLogPath := filepath.Join(logDir, "daemon-error.log")
	plist, err := GeneratePlist(donmaiBin, logPath, errLogPath)
	if err != nil {
		t.Fatalf("GeneratePlist: %v", err)
	}
	if !strings.Contains(plist, "<key>AbandonProcessGroup</key>\n  <true/>") {
		t.Fatalf("generated plist missing AbandonProcessGroup=true:\n%s", plist)
	}

	// Isolate the smoke job label and port so it can never touch an operator's
	// live dev.donmai.daemon service or port 7734.
	smokePort := reserveFreeLoopbackPort(t)
	smokeLabel := fmt.Sprintf("%s.smoke.%d", LaunchdLabel, os.Getpid())
	plist = strings.Replace(plist, "<string>"+LaunchdLabel+"</string>", "<string>"+smokeLabel+"</string>", 1)
	plist = strings.Replace(
		plist,
		"    <string>run</string>\n  </array>",
		fmt.Sprintf("    <string>run</string>\n    <string>--port</string>\n    <string>%d</string>\n    <string>--skip-wizard</string>\n  </array>", smokePort),
		1,
	)

	plistPath := filepath.Join(agentsDir, smokeLabel+".plist")
	if err := os.WriteFile(plistPath, []byte(plist), 0o644); err != nil { //nolint:gosec // launchd agent plist
		t.Fatalf("write plist: %v", err)
	}

	domain := fmt.Sprintf("gui/%d", os.Getuid())
	serviceTarget := domain + "/" + smokeLabel

	// Ensure clean teardown even on failure.
	t.Cleanup(func() {
		//nolint:gosec // G204: fixed launchctl bootout of throwaway smoke label
		_ = exec.Command("launchctl", "bootout", serviceTarget).Run()
		_ = os.Remove(plistPath)
	})

	//nolint:gosec // G204: fixed launchctl bootstrap of throwaway smoke plist
	if out, err := exec.Command("launchctl", "bootstrap", domain, plistPath).CombinedOutput(); err != nil {
		t.Fatalf("launchctl bootstrap %s %s: %v\n%s", domain, plistPath, err, out)
	}

	statusURL := fmt.Sprintf("http://127.0.0.1:%d/api/daemon/status", smokePort)
	client := &http.Client{Timeout: 3 * time.Second}

	dumpLogs := func() string {
		outLog, _ := os.ReadFile(logPath)
		errLog, _ := os.ReadFile(errLogPath)
		regs, disp, commits := orch.snapshot()
		var sb strings.Builder
		_, _ = fmt.Fprintf(&sb, "orchestrator: registrations=%d dispatched=%v commits=%d\n", regs, disp, commits)
		_, _ = fmt.Fprintf(&sb, "daemon.log:\n%s\ndaemon-error.log:\n%s\n", outLog, errLog)
		shimDir := filepath.Join(donmaiDir, "session-shims")
		if entries, readErr := os.ReadDir(shimDir); readErr == nil {
			for _, e := range entries {
				_, _ = fmt.Fprintf(&sb, "shim-registry entry: %s\n", e.Name())
				if strings.HasSuffix(e.Name(), ".log") {
					raw, _ := os.ReadFile(filepath.Join(shimDir, e.Name()))
					_, _ = fmt.Fprintf(&sb, "--- %s ---\n%s\n", e.Name(), raw)
				}
			}
		}
		return sb.String()
	}

	// Wait for daemon N to launch and adopt the headless seat.
	var (
		beforeDaemonPID int
		beforeSeat      smokeAdopted
		foundBefore     bool
	)
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		st, err := fetchSmokeStatus(client, statusURL)
		if err == nil && st.PID > 0 {
			beforeDaemonPID = st.PID
			for _, a := range st.SessionShim.Adopted {
				if a.SessionID == smokeSessionID {
					beforeSeat = a
					foundBefore = true
					break
				}
			}
		}
		if foundBefore {
			if info, statErr := os.Stat(startedFile); statErr == nil && info.Size() > 0 {
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !foundBefore {
		t.Fatalf("daemon never launched/adopted headless seat %s\n%s", smokeSessionID, dumpLogs())
	}
	if info, statErr := os.Stat(startedFile); statErr != nil || info.Size() == 0 {
		t.Fatalf("fake harness never wrote started marker %s\n%s", startedFile, dumpLogs())
	}
	if beforeSeat.HarnessPID <= 0 || beforeSeat.HarnessStartedAt <= 0 {
		t.Fatalf("before kickstart: invalid seat identity %+v", beforeSeat)
	}
	if beforeSeat.ControllerGeneration != 1 || beforeSeat.ProtocolVersion != 6 {
		t.Fatalf("before kickstart: gen=%d proto=%d, want gen=1 proto=6", beforeSeat.ControllerGeneration, beforeSeat.ProtocolVersion)
	}

	// Kickstart -k the daemon launchd job.
	//nolint:gosec // G204: fixed launchctl kickstart -k on throwaway smoke service
	if out, err := exec.Command("launchctl", "kickstart", "-k", serviceTarget).CombinedOutput(); err != nil {
		t.Fatalf("launchctl kickstart -k %s: %v\n%s", serviceTarget, err, out)
	}

	// Wait for the replacement daemon (new PID) to serve and adopt the same seat.
	var (
		afterDaemonPID int
		afterSeat      smokeAdopted
		foundAfter     bool
	)
	deadline = time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		st, err := fetchSmokeStatus(client, statusURL)
		if err == nil && st.PID > 0 && st.PID != beforeDaemonPID {
			afterDaemonPID = st.PID
			for _, a := range st.SessionShim.Adopted {
				if a.SessionID == smokeSessionID {
					afterSeat = a
					foundAfter = true
					break
				}
			}
			if foundAfter {
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !foundAfter {
		t.Fatalf("replacement daemon (prev pid=%d, after pid=%d) did not adopt surviving headless seat %s\n%s",
			beforeDaemonPID, afterDaemonPID, smokeSessionID, dumpLogs())
	}
	if afterSeat.HarnessPID != beforeSeat.HarnessPID {
		t.Fatalf("worker PID changed across kickstart: %d -> %d", beforeSeat.HarnessPID, afterSeat.HarnessPID)
	}
	if afterSeat.HarnessStartedAt != beforeSeat.HarnessStartedAt {
		t.Fatalf("worker start identity changed across kickstart: %d -> %d", beforeSeat.HarnessStartedAt, afterSeat.HarnessStartedAt)
	}
	if afterSeat.ControllerGeneration != beforeSeat.ControllerGeneration+1 {
		t.Fatalf("controller generation across kickstart = %d, want %d", afterSeat.ControllerGeneration, beforeSeat.ControllerGeneration+1)
	}
	if afterSeat.Source != "adopted" {
		t.Fatalf("post-kickstart source = %q, want %q", afterSeat.Source, "adopted")
	}
	if err := syscall.Kill(afterSeat.HarnessPID, 0); err != nil {
		t.Fatalf("surviving worker pid %d is not alive after kickstart: %v", afterSeat.HarnessPID, err)
	}

	// Release the trigger file and assert exact-once terminal commit and cleanup.
	if err := os.WriteFile(triggerFile, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("write trigger: %v", err)
	}
	deadline = time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		_, _, commits := orch.snapshot()
		if commits >= 1 {
			if st, err := fetchSmokeStatus(client, statusURL); err == nil && len(st.SessionShim.Adopted) == 0 {
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	if _, _, got := orch.snapshot(); got != 1 {
		t.Fatalf("terminal commits after trigger = %d, want 1\n%s", got, dumpLogs())
	}
}
