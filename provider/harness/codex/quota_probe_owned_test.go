package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/processgroup"
	"github.com/RenseiAI/donmai/internal/testexec"
)

// quotaOwnedFixture is a fake `codex app-server` that derives its account
// from the private auth link, refuses a non-private home or a leaked
// source-only marker, serves a per-login paged model catalog for program
// discovery, logs every quota and catalog request, and optionally stalls at
// one method while ignoring TERM so only KILL (zero grace) can reap it.
const quotaOwnedFixture = `#!/usr/bin/env python3
import json, os, signal, sys, time
home = os.environ.get("CODEX_HOME", "")
stall = os.environ.get("FAKE_QUOTA_STALL_AT", "")
if stall:
    try:
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
    except Exception:
        pass
marker = os.environ.get("FAKE_QUOTA_MARKER", "")
ready = os.environ.get("FAKE_QUOTA_READY", "")
pidfile = os.environ.get("FAKE_QUOTA_PID", "")
logfile = os.environ.get("FAKE_QUOTA_LOG", "")
catalog_path = os.environ.get("FAKE_MODEL_CATALOG_FILE", "")
if pidfile:
    open(pidfile, "w").write(str(os.getpid()))
def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()
def append_log(method, cursor):
    if logfile:
        try:
            open(logfile, "a").write(str(os.getpid()) + " " + method + " " + cursor + "\n")
        except Exception:
            pass
counts = {}
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    try:
        msg = json.loads(line)
    except Exception:
        continue
    mid, method = msg.get("id"), msg.get("method")
    if mid is None:
        continue
    if method == "initialize":
        if stall == "initialize":
            if ready:
                open(ready, "w").write("ready")
            time.sleep(30)
        send({"jsonrpc": "2.0", "id": mid, "result": {"codexHome": home}})
    elif method == "account/rateLimits/read":
        append_log("read", "")
        if stall == "read":
            if ready:
                open(ready, "w").write("ready")
            time.sleep(30)
        base = os.path.basename(home)
        if not base.startswith("donmai-codex-home-"):
            send({"jsonrpc": "2.0", "id": mid, "error": {"code": -32600, "message": "authentication required"}})
            continue
        if marker and os.path.exists(os.path.join(home, marker)):
            send({"jsonrpc": "2.0", "id": mid, "error": {"code": -32600, "message": "authentication required"}})
            continue
        acct = ""
        try:
            acct = json.load(open(os.path.join(home, "auth.json"))).get("accountId", "")
        except Exception:
            acct = ""
        send({"jsonrpc": "2.0", "id": mid, "result": {"accountId": acct, "rateLimits": {"limitId": "codex", "planType": "promax", "primary": {"usedPercent": 1, "windowDurationMins": 10080}}}})
    elif method == "model/list":
        pm = msg.get("params") or {}
        cur = ""
        try:
            cur = pm.get("cursor", "") or ""
        except Exception:
            cur = ""
        append_log("model/list", cur)
        if stall == "model/list":
            if ready:
                open(ready, "w").write("ready")
            time.sleep(30)
        catalog = {}
        if catalog_path:
            try:
                catalog = json.load(open(catalog_path))
            except Exception:
                catalog = {}
        acct = ""
        try:
            acct = json.load(open(os.path.join(home, "auth.json"))).get("accountId", "")
        except Exception:
            acct = ""
        steps = catalog.get(acct)
        if steps is None:
            send({"jsonrpc": "2.0", "id": mid, "result": {"data": []}})
            continue
        idx = counts.get(acct, 0)
        counts[acct] = idx + 1
        if idx >= len(steps):
            send({"jsonrpc": "2.0", "id": mid, "result": {"data": []}})
            continue
        step = steps[idx] or {}
        if not isinstance(step, dict):
            step = {}
        delay = step.get("delay", 0)
        try:
            delay = float(delay)
        except Exception:
            delay = 0
        if delay > 0:
            time.sleep(delay)
        if step.get("rpcErr") is not None:
            send({"jsonrpc": "2.0", "id": mid, "error": step["rpcErr"]})
            continue
        res = step.get("result", {"data": []})
        send({"jsonrpc": "2.0", "id": mid, "result": res})
    else:
        send({"jsonrpc": "2.0", "id": mid, "result": {}})
`

func writeQuotaOwnedFixture(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("quota owned fixture requires POSIX process groups")
	}
	if _, err := os.Stat("/usr/bin/env"); err != nil {
		t.Skip("no env launcher for fixture")
	}
	path := filepath.Join(t.TempDir(), "codex-quota-fixture")
	if err := testexec.WriteFile(path, []byte(quotaOwnedFixture), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

func writeQuotaSourceHome(t *testing.T, accountID string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	body := fmt.Sprintf(`{"accountId":%q,"tokens":{"id_token":"e30","access_token":"a","refresh_token":"r"}}`, accountID)
	if err := os.WriteFile(filepath.Join(dir, codexAuthFileName), []byte(body), 0o600); err != nil {
		t.Fatalf("write source auth: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "source-only-marker"), []byte("source"), 0o600); err != nil {
		t.Fatalf("write source marker: %v", err)
	}
	return dir, body
}

func quotaOwnedOpts(fixture, probeRoot, marker, stall, ready, pid string) Options {
	env := map[string]string{"FAKE_QUOTA_MARKER": marker}
	if stall != "" {
		env["FAKE_QUOTA_STALL_AT"] = stall
	}
	if ready != "" {
		env["FAKE_QUOTA_READY"] = ready
	}
	if pid != "" {
		env["FAKE_QUOTA_PID"] = pid
	}
	return Options{
		CodexBin: fixture, Env: env, configTempDir: probeRoot,
		HostSessionAuth: true, HandshakeTimeout: 10 * time.Second, RPCTimeout: RateLimitsProbeTimeout,
	}
}

func quotaProgramsOpts(fixture, probeRoot, marker, stall, ready, pid, catalogFile, logFile string, rpcTimeout time.Duration) Options {
	env := map[string]string{"FAKE_QUOTA_MARKER": marker, "FAKE_QUOTA_STALL_AT": stall, "FAKE_QUOTA_READY": ready, "FAKE_QUOTA_PID": pid, "FAKE_MODEL_CATALOG_FILE": catalogFile, "FAKE_QUOTA_LOG": logFile}
	if rpcTimeout <= 0 {
		rpcTimeout = RateLimitsProbeTimeout
	}
	return Options{CodexBin: fixture, Env: env, configTempDir: probeRoot, HostSessionAuth: true, HandshakeTimeout: 10 * time.Second, RPCTimeout: rpcTimeout}
}

func quotaCatalogRow(model string, cyber []string, avail string, extra map[string]any) map[string]any {
	row := map[string]any{"id": "x-" + model, "model": model}
	ap := map[string]any{}
	if cyber != nil {
		list := make([]any, len(cyber))
		for i, v := range cyber {
			list[i] = v
		}
		ap["cyber"] = list
	}
	if avail != "" {
		ap["daybreakAvailability"] = avail
	}
	row["availableAccessPrograms"] = ap
	for k, v := range extra {
		row[k] = v
	}
	return row
}

func writeModelCatalog(t *testing.T, catalog map[string][]map[string]any) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "catalog.json")
	buf, err := json.Marshal(catalog)
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		t.Fatalf("write catalog: %v", err)
	}
	return path
}

func readQuotaLog(t *testing.T, logFile string) []string {
	t.Helper()
	buf, err := os.ReadFile(logFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read log: %v", err)
	}
	text := strings.TrimSpace(string(buf))
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func quotaLogCounts(lines []string) (reads int, models int, byPID map[string][]string) {
	byPID = map[string][]string{}
	for _, ln := range lines {
		fields := strings.Fields(ln)
		if len(fields) < 2 {
			continue
		}
		pid, method := fields[0], fields[1]
		byPID[pid] = append(byPID[pid], ln)
		switch method {
		case "read":
			reads++
		case "model/list":
			models++
		}
	}
	return reads, models, byPID
}

func assertQuotaUnknown(t *testing.T, accountID, plan string, probed agent.UsageLimits) {
	t.Helper()
	if accountID != "" || plan != "" {
		t.Fatalf("identity = %q/%q, want empty on unknown", accountID, plan)
	}
	if probed.Unavailable == nil || probed.Unavailable.Reason != agent.UsageUnavailableProbeFailed {
		t.Fatalf("probed = %+v, want probeFailed", probed.Unavailable)
	}
	if probed.Unavailable.Answered {
		t.Fatal("local failure marked answered; only a live login refusal answers")
	}
}

func assertProbeRootClean(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read probe root: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), codexHomePrefix) {
			t.Fatalf("private home survived: %s", e.Name())
		}
	}
}

// TestProbeQuotaForLoginSelectsExplicitLogin pins AC-1 through the production
// operation: A/B homes yield their own accounts in either order, the default
// works when selection is omitted, and missing/symlinked/permissive explicit
// auth yields unknown even though the default works. Both sources survive.
func TestProbeQuotaForLoginSelectsExplicitLogin(t *testing.T) {
	fixture := writeQuotaOwnedFixture(t)
	homeA, bodyA := writeQuotaSourceHome(t, "login-A")
	homeB, bodyB := writeQuotaSourceHome(t, "login-B")
	defHome := t.TempDir()
	defBody := `{"accountId":"default-login","tokens":{"id_token":"e30","access_token":"a","refresh_token":"r"}}`
	if err := os.WriteFile(filepath.Join(defHome, codexAuthFileName), []byte(defBody), 0o600); err != nil {
		t.Fatalf("write default auth: %v", err)
	}
	t.Setenv("CODEX_HOME", defHome)

	probe := func(source string) (string, string, agent.UsageLimits) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return ProbeQuotaForLogin(ctx, quotaOwnedOpts(fixture, t.TempDir(), "source-only-marker", "", "", ""), source)
	}
	for _, source := range []string{homeA, homeB, homeB, homeA} {
		accountID, plan, probed := probe(source)
		want := "login-A"
		if strings.HasSuffix(source, filepath.Base(homeB)) || source == homeB {
			want = "login-B"
		}
		if accountID != want || plan != "promax" || probed.Unavailable != nil || len(probed.Windows) == 0 {
			t.Fatalf("source %s: account=%q plan=%q probed=%+v, want %q/promax with windows", source, accountID, plan, probed.Unavailable, want)
		}
	}
	if accountID, _, probed := probe(""); accountID != "default-login" || probed.Unavailable != nil {
		t.Fatalf("default: account=%q probed=%+v, want default-login", accountID, probed.Unavailable)
	}
	missing := filepath.Join(t.TempDir(), "no-such-home")
	for name, source := range map[string]string{"missing": missing, "relative": "relative-home"} {
		accountID, plan, probed := probe(source)
		assertQuotaUnknown(t, accountID, plan, probed)
		_ = name
	}
	looseDir := t.TempDir()
	looseAuth := filepath.Join(looseDir, codexAuthFileName)
	if err := os.WriteFile(looseAuth, []byte(bodyA), 0o644); err != nil { //nolint:gosec // unsafe mode is the fixture
		t.Fatalf("write loose auth: %v", err)
	}
	if accountID, plan, probed := probe(looseDir); probed.Unavailable == nil {
		t.Fatalf("loose auth answered: %q/%q %+v", accountID, plan, probed.Windows)
	} else {
		assertQuotaUnknown(t, accountID, plan, probed)
	}
	linkDir := t.TempDir()
	if err := os.Symlink(filepath.Join(homeA, codexAuthFileName), filepath.Join(linkDir, codexAuthFileName)); err != nil {
		t.Fatalf("symlink auth: %v", err)
	}
	accountID, plan, probed := probe(linkDir)
	assertQuotaUnknown(t, accountID, plan, probed)
	for dir, body := range map[string]string{homeA: bodyA, homeB: bodyB} {
		got, err := os.ReadFile(filepath.Join(dir, codexAuthFileName))
		if err != nil || string(got) != body {
			t.Fatalf("source %s changed: %q err=%v", dir, got, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "source-only-marker")); err != nil {
			t.Fatalf("source marker lost in %s: %v", dir, err)
		}
	}
}

// TestProbeQuotaForLoginStallCancelsPromptly pins AC-2 through the production
// operation: a fixture stalled at initialize (cancelled) and at a read
// (expired) while ignoring TERM still returns unknown within a second, with
// the leader reaped, no live group writer and no private home left behind.
func TestProbeQuotaForLoginStallCancelsPromptly(t *testing.T) {
	fixture := writeQuotaOwnedFixture(t)
	home, _ := writeQuotaSourceHome(t, "login-stall")
	t.Setenv("CODEX_HOME", t.TempDir())
	for _, tc := range []struct {
		name, stall string
		expire      bool
	}{
		{name: "initialize/cancel", stall: "initialize"},
		{name: "read/expiry", stall: "read", expire: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			ready := filepath.Join(t.TempDir(), "ready")
			pidFile := filepath.Join(t.TempDir(), "pid")
			var ctx context.Context
			var cancel context.CancelFunc
			if tc.expire {
				ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
			} else {
				ctx, cancel = context.WithCancel(context.Background())
			}
			defer cancel()
			type result struct {
				accountID, plan string
				probed          agent.UsageLimits
			}
			done := make(chan result, 1)
			go func() {
				a, p, pr := ProbeQuotaForLogin(ctx, quotaOwnedOpts(fixture, root, "", tc.stall, ready, pidFile), home)
				done <- result{a, p, pr}
			}()
			deadline := time.Now().Add(15 * time.Second)
			for {
				if _, err := os.Stat(ready); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("fixture never entered the stall")
				}
				time.Sleep(20 * time.Millisecond)
			}
			pidBytes, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatalf("read fixture pid: %v", err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
			if err != nil || pid <= 0 {
				t.Fatalf("bad fixture pid %q: %v", pidBytes, err)
			}
			if !tc.expire {
				cancel()
			} else {
				select {
				case <-ctx.Done():
				case <-time.After(15 * time.Second):
					t.Fatal("attempt deadline never expired")
				}
			}
			start := time.Now()
			var r result
			select {
			case r = <-done:
			case <-time.After(15 * time.Second):
				t.Fatal("owned probe did not return after cancellation/expiry")
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("return took %s, want prompt (within 1s of cancel/expiry)", elapsed)
			}
			assertQuotaUnknown(t, r.accountID, r.plan, r.probed)
			if err := syscall.Kill(pid, 0); err == nil {
				t.Fatalf("leader %d still live after owned shutdown", pid)
			}
			if state, err := processgroup.Inspect(pid); err == nil && state.WritersRunning {
				t.Fatalf("group %d still has live writers: %+v", pid, state)
			}
			assertProbeRootClean(t, root)
		})
	}
}

func assertQuotaProgramsResult(t *testing.T, res QuotaAndPrograms, wantAccount string, wantBlue, wantNotEnabled, wantUnknown []string) {
	t.Helper()
	if res.AccountID != wantAccount || res.Plan != "promax" || res.Limits.Unavailable != nil || len(res.Limits.Windows) != 1 {
		t.Fatalf("quota = %q/%q %+v %+v, want %q/promax with one window", res.AccountID, res.Plan, res.Limits.Unavailable, res.Limits.Windows, wantAccount)
	}
	eq := func(g *AccessProgramGroup, want []string) bool {
		if g == nil {
			return len(want) == 0
		}
		return slices.Equal(g.Models, want)
	}
	if !eq(findGroup(res.Programs, AccessProgramEnabled, AccessProgramTierBlue), wantBlue) || !eq(findGroup(res.Programs, AccessProgramNotEnabled, ""), wantNotEnabled) || !eq(findGroup(res.Programs, AccessProgramUnknown, ""), wantUnknown) || len(res.Programs) != 3 {
		t.Fatalf("groups = %+v, want blue %v notEnabled %v unknown %v", res.Programs, wantBlue, wantNotEnabled, wantUnknown)
	}
}

// TestProbeQuotaAndProgramsSelectsLogins pins per-login attribution with one paged walk per PID.
func TestProbeQuotaAndProgramsSelectsLogins(t *testing.T) {
	fixture := writeQuotaOwnedFixture(t)
	homeA, _ := writeQuotaSourceHome(t, "login-A")
	homeB, _ := writeQuotaSourceHome(t, "login-B")
	mk := func(m string, c []string, a string) map[string]any {
		return quotaCatalogRow(m, c, a, nil)
	}
	catalog := map[string][]map[string]any{
		"login-A": {
			{"result": map[string]any{"data": []any{mk("gpt-6-luna", []string{"daybreakBlue"}, "available"), mk("gpt-5.6-sol", []string{"standard"}, "enrollmentRequired")}, "nextCursor": "cA1"}},
			{"result": map[string]any{"data": []any{mk("gpt-6-sol", []string{"daybreakBlue"}, "unavailableForModel")}}},
		},
		"login-B": {
			{"result": map[string]any{"data": []any{mk("gpt-6.1-sol", []string{"daybreakBlue"}, "available"), mk("gpt-5.5", []string{"standard"}, "enrollmentRequired")}, "nextCursor": "cB1"}},
			{"result": map[string]any{"data": []any{mk("gpt-5.6-terra", []string{"daybreakGreen"}, "available")}}},
		},
		"login-A2": {
			{"result": map[string]any{"data": []any{mk("gpt-6-astra", []string{"daybreakBlue"}, "available"), mk("gpt-6.2-sol", []string{"standard"}, "enrollmentRequired")}, "nextCursor": "cA2"}},
			{"result": map[string]any{"data": []any{mk("gpt-5.6-luna", []string{"daybreakBlue"}, "unavailableForModel")}}},
		},
	}
	catalogFile := writeModelCatalog(t, catalog)
	logFile := filepath.Join(t.TempDir(), "requests.log")
	probe := func(source string) (QuotaAndPrograms, string, string) {
		root := t.TempDir()
		pidFile := filepath.Join(t.TempDir(), "pid")
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		res := ProbeQuotaAndProgramsForLogin(ctx, quotaProgramsOpts(fixture, root, "source-only-marker", "", "", pidFile, catalogFile, logFile, 0), source)
		pidBytes, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("read pid: %v", err)
		}
		assertProbeRootClean(t, root)
		return res, strings.TrimSpace(string(pidBytes)), root
	}
	resA, pidA, _ := probe(homeA)
	assertQuotaProgramsResult(t, resA, "login-A", []string{"gpt-6-luna"}, []string{"gpt-5.6-sol"}, []string{"gpt-6-sol"})
	resB, pidB, _ := probe(homeB)
	assertQuotaProgramsResult(t, resB, "login-B", []string{"gpt-6.1-sol"}, []string{"gpt-5.5"}, []string{"gpt-5.6-terra"})
	bodyA2 := fmt.Sprintf(`{"accountId":%q,"tokens":{"id_token":"e30","access_token":"a","refresh_token":"r"}}`, "login-A2")
	if err := os.WriteFile(filepath.Join(homeA, codexAuthFileName), []byte(bodyA2), 0o600); err != nil {
		t.Fatalf("rotate A: %v", err)
	}
	resA2, pidA2, _ := probe(homeA)
	assertQuotaProgramsResult(t, resA2, "login-A2", []string{"gpt-6-astra"}, []string{"gpt-6.2-sol"}, []string{"gpt-5.6-luna"})
	if pidA == "" || pidB == "" || pidA2 == "" || pidA == pidB || pidA == pidA2 || pidB == pidA2 {
		t.Fatalf("pids not distinct: %q %q %q", pidA, pidB, pidA2)
	}
	lines := readQuotaLog(t, logFile)
	_, models, byPID := quotaLogCounts(lines)
	if models != 6 {
		t.Fatalf("model/list calls = %d, want 6 (one paged walk per attempt); log=%v", models, lines)
	}
	for _, pid := range []string{pidA, pidB, pidA2} {
		got := byPID[pid]
		if len(got) != 3 {
			t.Fatalf("pid %s calls = %v, want 1 read + 2 model/list", pid, got)
		}
		reads, lists := 0, []string{}
		for _, ln := range got {
			fields := strings.Fields(ln)
			if len(fields) >= 2 && fields[1] == "read" {
				reads++
			} else if len(fields) >= 2 && fields[1] == "model/list" {
				cur := ""
				if len(fields) >= 3 {
					cur = fields[2]
				}
				lists = append(lists, cur)
			}
		}
		if reads != 1 || len(lists) != 2 || lists[0] != "" || lists[1] == "" {
			t.Fatalf("pid %s = %v, want one read and paged cursors", pid, got)
		}
	}
	before := readQuotaLog(t, logFile)
	_, beforeModels, _ := quotaLogCounts(before)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	legacyRoot := t.TempDir()
	legacyPID := filepath.Join(t.TempDir(), "pid")
	accountID, plan, probed := ProbeQuotaForLogin(ctx, quotaProgramsOpts(fixture, legacyRoot, "source-only-marker", "", "", legacyPID, catalogFile, logFile, 0), homeB)
	if accountID != "login-B" || plan != "promax" || probed.Unavailable != nil {
		t.Fatalf("legacy = %q/%q %+v, want login-B/promax with windows", accountID, plan, probed.Unavailable)
	}
	assertProbeRootClean(t, legacyRoot)
	after := readQuotaLog(t, logFile)
	_, afterModels, _ := quotaLogCounts(after)
	if afterModels != beforeModels {
		t.Fatalf("legacy issued %d model/list calls, want zero; log=%v", afterModels-beforeModels, after)
	}
	if len(after) != len(before)+1 {
		t.Fatalf("legacy log = %d lines, want one quota read only: %v", len(after)-len(before), after)
	}
}

// TestProbeQuotaAndProgramsCatalogFailureKeepsQuota pins zero groups with preserved quota on catalog failure.
func TestProbeQuotaAndProgramsCatalogFailureKeepsQuota(t *testing.T) {
	fixture := writeQuotaOwnedFixture(t)
	alias := "private-alias-sentinel-xyz"
	cred := "sk-ant-sentinel-credential-999"
	rpcMsg := "SENTINEL_RPC_FAILURE_7731"
	extraKey := "sentinelExtraField"
	homeErr, _ := writeQuotaSourceHome(t, "login-err")
	homeSlow, _ := writeQuotaSourceHome(t, "login-slow")
	validBlue := quotaCatalogRow("gpt-6-luna", []string{"daybreakBlue"}, "available", nil)
	aliasRow := quotaCatalogRow(alias, []string{"daybreakBlue"}, "available", nil)
	extraRow := quotaCatalogRow("gpt-5.6-sol", []string{"standard"}, "enrollmentRequired", map[string]any{extraKey: cred, "apiKey": cred})
	catalog := map[string][]map[string]any{
		"login-err": {
			{"result": map[string]any{"data": []any{validBlue, aliasRow, extraRow}, "nextCursor": "c1"}},
			{"rpcErr": map[string]any{"code": -32603, "message": rpcMsg}},
		},
		"login-slow": {
			{"result": map[string]any{"data": []any{validBlue, aliasRow, extraRow}, "nextCursor": "c1"}, "delay": 1.6},
			{"result": map[string]any{"data": []any{quotaCatalogRow("gpt-6.1-sol", []string{"daybreakBlue"}, "available", nil)}, "nextCursor": "c2"}, "delay": 1.6},
			{"result": map[string]any{"data": []any{quotaCatalogRow("gpt-6-astra", []string{"daybreakBlue"}, "available", nil)}}, "delay": 1.6},
		},
	}
	catalogFile := writeModelCatalog(t, catalog)
	for _, tc := range []struct {
		name, source string
	}{
		{"rpcError", homeErr},
		{"slowWalk", homeSlow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logFile := filepath.Join(t.TempDir(), "requests.log")
			pidFile := filepath.Join(t.TempDir(), "pid")
			root := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			start := time.Now()
			res := ProbeQuotaAndProgramsForLogin(ctx, quotaProgramsOpts(fixture, root, "source-only-marker", "", "", pidFile, catalogFile, logFile, 5*time.Second), tc.source)
			elapsed := time.Since(start)
			if elapsed > 12*time.Second {
				t.Fatalf("return took %s, want completion inside the parent budget", elapsed)
			}
			if tc.name == "rpcError" && elapsed > 8*time.Second {
				t.Fatalf("rpcError return took %s, want fast failure", elapsed)
			}
			wantAccount := "login-err"
			if tc.name == "slowWalk" {
				wantAccount = "login-slow"
				if elapsed < 2*time.Second {
					t.Fatalf("slowWalk return took %s, want the 3s walk budget to expire", elapsed)
				}
			}
			if res.AccountID != wantAccount || res.Plan != "promax" || res.Limits.Unavailable != nil || len(res.Limits.Windows) != 1 || len(res.Programs) != 0 {
				t.Fatalf("result = %+v, want %q/promax with one window and zero groups", res, wantAccount)
			}
			raw, _ := json.Marshal(res)
			combined := string(raw)
			for _, sentinel := range []string{alias, cred, rpcMsg, extraKey} {
				if strings.Contains(combined, sentinel) {
					t.Fatalf("sentinel %q leaked into result or diagnostics: %s", sentinel, combined)
				}
			}
			assertProbeRootClean(t, root)
		})
	}
}

// TestProbeQuotaAndProgramsCancelClearsIdentity pins cancellation clearing identity and groups.
func TestProbeQuotaAndProgramsCancelClearsIdentity(t *testing.T) {
	fixture := writeQuotaOwnedFixture(t)
	home, _ := writeQuotaSourceHome(t, "login-cancel")
	catalog := map[string][]map[string]any{
		"login-cancel": {
			{"result": map[string]any{"data": []any{quotaCatalogRow("gpt-6-luna", []string{"daybreakBlue"}, "available", nil)}, "nextCursor": "c1"}},
			{"result": map[string]any{"data": []any{quotaCatalogRow("gpt-6.1-sol", []string{"daybreakBlue"}, "available", nil)}}},
		},
	}
	catalogFile := writeModelCatalog(t, catalog)
	logFile := filepath.Join(t.TempDir(), "requests.log")
	root := t.TempDir()
	ready := filepath.Join(t.TempDir(), "ready")
	pidFile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan QuotaAndPrograms, 1)
	go func() {
		done <- ProbeQuotaAndProgramsForLogin(ctx, quotaProgramsOpts(fixture, root, "", "model/list", ready, pidFile, catalogFile, logFile, 0), home)
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fixture never entered the catalog stall")
		}
		time.Sleep(20 * time.Millisecond)
	}
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read fixture pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || pid <= 0 {
		t.Fatalf("bad fixture pid %q: %v", pidBytes, err)
	}
	cancel()
	start := time.Now()
	var r QuotaAndPrograms
	select {
	case r = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("combined probe did not return after cancellation")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("return took %s, want prompt after cancel", elapsed)
	}
	if r.AccountID != "" || r.Plan != "" || len(r.Programs) != 0 {
		t.Fatalf("result = %+v, want empty identity and zero groups on cancellation", r)
	}
	if r.Limits.Unavailable == nil || r.Limits.Unavailable.Reason != agent.UsageUnavailableProbeFailed || r.Limits.Unavailable.Answered {
		t.Fatalf("limits = %+v, want unanswered probeFailed", r.Limits)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("leader %d still live after owned shutdown", pid)
	}
	if state, err := processgroup.Inspect(pid); err == nil && state.WritersRunning {
		t.Fatalf("group %d still has live writers: %+v", pid, state)
	}
	assertProbeRootClean(t, root)
	lines := readQuotaLog(t, logFile)
	foundRead, foundList := false, false
	for _, ln := range lines {
		if strings.HasPrefix(ln, strconv.Itoa(pid)+" ") {
			if strings.Contains(ln, " read") {
				foundRead = true
			} else if strings.Contains(ln, "model/list") {
				foundList = true
			}
		}
	}
	if !foundRead || !foundList {
		t.Fatalf("log = %v, want the cancelled PID to show the quota read before the catalog stall", lines)
	}
}

// TestProbeQuotaForLogin_NoLoginFile: a login without a login file reads as
// not logged in; a selected home that does not exist is no verdict. Neither
// creates a probe home, so no app-server was started.
func TestProbeQuotaForLogin_NoLoginFile(t *testing.T) {
	empty := t.TempDir()
	for _, tc := range []struct {
		name, codexHome, source string
		wantAnswered            bool
	}{
		{"default home without a login file", empty, "", true},
		{"default home that does not exist", filepath.Join(empty, "gone"), "", true},
		{"selected home without a login file", t.TempDir(), empty, true},
		{"selected home that does not exist", t.TempDir(), filepath.Join(empty, "gone"), false},
	} {
		t.Setenv("CODEX_HOME", tc.codexHome)
		probeRoot := t.TempDir()
		res := ProbeQuotaAndProgramsForLogin(t.Context(), quotaOwnedOpts(filepath.Join(empty, "codex"), probeRoot, "", "", "", ""), tc.source)
		u := res.Limits.Unavailable
		if u == nil || !res.LoginMissing || u.Answered != tc.wantAnswered || (u.Message == NotLoggedInMessage) != tc.wantAnswered {
			t.Errorf("%s: missing=%v unavailable=%+v, want a missing login, answered=%v", tc.name, res.LoginMissing, u, tc.wantAnswered)
		}
		if entries, err := os.ReadDir(probeRoot); err != nil || len(entries) != 0 {
			t.Errorf("%s: probe root = %v, %v, want it untouched", tc.name, entries, err)
		}
	}
}
