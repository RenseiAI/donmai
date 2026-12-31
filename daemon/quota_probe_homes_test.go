package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/observation"
	providercodex "github.com/RenseiAI/donmai/provider/harness/codex"
)

// writeClaudeMarkerCLI writes a stand-in claude binary that answers for
// the login stored in $CLAUDE_CONFIG_DIR/marker. Every usage child logs
// "usage <marker>", so a test sees which directory the kernel actually
// opened rather than which path string was passed. A home it cannot read
// (no marker) reports logged out, as a CLI that finds no credentials would;
// a "slow" marker delays the usage answer.
func writeClaudeMarkerCLI(t *testing.T, usageLog string) string {
	t.Helper()
	t.Setenv("USER", "probe-operator")
	script := "#!/bin/sh\n" +
		"m=$(cat \"$CLAUDE_CONFIG_DIR/marker\" 2>/dev/null)\n" +
		"case \" $* \" in *\" auth status --json \"*)\n" +
		"  if [ -z \"$m\" ]; then printf '{\"loggedIn\":false,\"authMethod\":\"claude.ai\",\"apiProvider\":\"firstParty\"}\\n'; exit 0; fi\n" +
		"  printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"apiProvider\":\"firstParty\",\"orgId\":\"org\",\"email\":\"%s@example.test\"}\\n' \"$m\"; exit 0;;\n" +
		"esac\n" +
		"echo \"usage $m\" >> \"" + usageLog + "\"\n" +
		"case \"$m\" in *slow*) sleep 3;; esac\n" +
		"[ -n \"$m\" ] || exit 1\n" +
		"printf '{\"type\":\"control_response\",\"response\":{\"subtype\":\"success\",\"response\":{\"rate_limits_available\":true,\"rate_limits\":{\"five_hour\":{\"utilization\":10,\"resets_at\":\"2030-01-01T00:00:00Z\"},\"seven_day\":{\"utilization\":20,\"resets_at\":\"2030-01-01T00:00:00Z\"}}}}}\\n'\n"
	path := filepath.Join(t.TempDir(), "fake-claude-marker")
	if err := testexec.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatalf("write marker CLI: %v", err)
	}
	return path
}

func writeClaudeMarkerHome(t *testing.T, dir, marker string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "marker"), []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
}

func skipWithoutShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture CLIs use /bin/sh")
	}
}

// TestQuotaPoller_TrailingSpaceHomeReadsItsOwnLogin pins that a declared
// home whose name ends in a space is read verbatim: its sibling without the
// space holds a different login and must never answer under its key.
func TestQuotaPoller_TrailingSpaceHomeReadsItsOwnLogin(t *testing.T) {
	skipWithoutShell(t)
	root := t.TempDir()
	def := filepath.Join(root, "def")
	declared := filepath.Join(root, "x ")
	sibling := filepath.Join(root, "x")

	writeCodexHome(t, def, "default")
	writeCodexHome(t, declared, "home-a")
	writeCodexHome(t, sibling, "home-b")
	codexLog := filepath.Join(root, "codex.log")
	d := driveCodexScan(t, writeCodexCountingCLI(t, codexLog), def, []string{declared})
	got, ok := d.quota.codexSlotAttempt(normalizeCodexProbeHome(declared))
	if !ok || got.accountID != "fixture-codex-a" {
		t.Fatalf("codex trailing-space home: account %q (recorded %v), want fixture-codex-a; probes %v", got.accountID, ok, codexProbeLines(t, codexLog))
	}

	writeClaudeMarkerHome(t, def, "default")
	writeClaudeMarkerHome(t, declared, "declared")
	writeClaudeMarkerHome(t, sibling, "sibling")
	claudeLog := filepath.Join(root, "claude.log")
	driveClaudeScan(t, writeClaudeMarkerCLI(t, claudeLog), def, []string{declared})
	if lines := slotUsageLines(t, claudeLog); strings.Join(lines, ",") != "usage default,usage declared" {
		t.Fatalf("claude trailing-space home usage reads = %v, want default then declared", lines)
	}
}

// TestQuotaPoller_CaseAliasOfDefaultProbesOnce pins identity dedup: on a
// case-insensitive filesystem a declared spelling that differs from the
// default only in case opens the same directory and must not be read twice.
func TestQuotaPoller_CaseAliasOfDefaultProbesOnce(t *testing.T) {
	skipWithoutShell(t)
	root := t.TempDir()
	def := filepath.Join(root, "def")
	alias := filepath.Join(root, "DEF")
	writeCodexHome(t, def, "default")
	writeClaudeMarkerHome(t, def, "default")
	if _, err := os.Stat(alias); err != nil {
		t.Skip("filesystem is case-sensitive; no case alias to dedup")
	}

	codexLog := filepath.Join(root, "codex.log")
	driveCodexScan(t, writeCodexCountingCLI(t, codexLog), def, []string{alias})
	if got := codexProbeLines(t, codexLog); len(got) != 1 {
		t.Errorf("codex probes with a case alias of the default = %v, want 1", got)
	}
	claudeLog := filepath.Join(root, "claude.log")
	driveClaudeScan(t, writeClaudeMarkerCLI(t, claudeLog), def, []string{alias})
	if got := slotUsageLines(t, claudeLog); len(got) != 1 {
		t.Errorf("claude usage reads with a case alias of the default = %v, want 1", got)
	}
}

// TestQuotaPoller_SymlinkParentDotDotReadsKernelPath pins that a declared
// path of the form logical/selected/../home-a, where selected links to
// physical/current, reads physical/home-a (what the kernel opens) and never
// the undeclared logical/home-a a lexical clean would select.
func TestQuotaPoller_SymlinkParentDotDotReadsKernelPath(t *testing.T) {
	skipWithoutShell(t)
	root := t.TempDir()
	def := filepath.Join(root, "def")
	physical := filepath.Join(root, "physical")
	logical := filepath.Join(root, "logical")
	if err := os.MkdirAll(filepath.Join(physical, "current"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(logical, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(physical, "current"), filepath.Join(logical, "selected")); err != nil {
		t.Fatal(err)
	}
	declared := filepath.Join(logical, "selected") + "/../home-a"
	writeCodexHome(t, def, "default")
	writeCodexHome(t, filepath.Join(physical, "home-a"), "home-a")
	writeCodexHome(t, filepath.Join(logical, "home-a"), "home-b")

	codexLog := filepath.Join(root, "codex.log")
	d := driveCodexScan(t, writeCodexCountingCLI(t, codexLog), def, []string{declared})
	for _, l := range codexProbeLines(t, codexLog) {
		if strings.Contains(l, "home-b") {
			t.Fatalf("codex probed undeclared logical/home-a: %v", codexProbeLines(t, codexLog))
		}
	}
	if got, ok := d.quota.codexSlotAttempt(normalizeCodexProbeHome(declared)); !ok || got.accountID != "fixture-codex-a" {
		t.Fatalf("codex declared home account %q (recorded %v), want fixture-codex-a", got.accountID, ok)
	}

	writeClaudeMarkerHome(t, def, "default")
	writeClaudeMarkerHome(t, filepath.Join(physical, "home-a"), "physical")
	writeClaudeMarkerHome(t, filepath.Join(logical, "home-a"), "logical")
	claudeLog := filepath.Join(root, "claude.log")
	driveClaudeScan(t, writeClaudeMarkerCLI(t, claudeLog), def, []string{declared})
	if lines := slotUsageLines(t, claudeLog); strings.Join(lines, ",") != "usage default,usage physical" {
		t.Fatalf("claude usage reads = %v, want default then physical", lines)
	}
}

// TestQuotaPoller_UnopenableDotDotPathProbesNothing pins the fallback for
// a declared path whose parent cannot be resolved: with selected linking
// to physical/current, selected/missing/../home-a is unopenable (missing
// does not exist), so no login may be read for it. A lexical clean would
// collapse it to selected/home-a and read physical/current/home-a.
func TestQuotaPoller_UnopenableDotDotPathProbesNothing(t *testing.T) {
	skipWithoutShell(t)
	root := t.TempDir()
	def := filepath.Join(root, "def")
	physical := filepath.Join(root, "physical")
	logical := filepath.Join(root, "logical")
	if err := os.MkdirAll(filepath.Join(physical, "current"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(logical, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(physical, "current"), filepath.Join(logical, "selected")); err != nil {
		t.Fatal(err)
	}
	declared := filepath.Join(logical, "selected") + "/missing/../home-a"
	writeCodexHome(t, def, "default")
	writeCodexHome(t, filepath.Join(physical, "current", "home-a"), "home-a")
	writeClaudeMarkerHome(t, def, "default")
	writeClaudeMarkerHome(t, filepath.Join(physical, "current", "home-a"), "physical")
	if _, err := os.Stat(declared); err == nil {
		t.Fatal("fixture wrong: the kernel opens the declared path")
	}

	codexLog := filepath.Join(root, "codex.log")
	d := driveCodexScan(t, writeCodexCountingCLI(t, codexLog), def, []string{declared})
	if lines := codexProbeLines(t, codexLog); len(lines) != 1 {
		t.Errorf("codex probes for an unopenable declared path = %v, want only the default", lines)
	}
	if got, ok := d.quota.codexSlotAttempt(normalizeCodexProbeHome(declared)); !ok || got.accountID != "" || got.limits.Unavailable == nil || got.limits.Unavailable.Answered {
		t.Errorf("codex unopenable home attempt = %+v (recorded %v), want unanswered with no account", got, ok)
	}

	claudeLog := filepath.Join(root, "claude.log")
	driveClaudeScan(t, writeClaudeMarkerCLI(t, claudeLog), def, []string{declared})
	if lines := slotUsageLines(t, claudeLog); strings.Join(lines, ",") != "usage default" {
		t.Errorf("claude usage reads for an unopenable declared path = %v, want only the default", lines)
	}
}

// TestScanPlans_SameMissingHomeDeclaredTwicePlansOnce pins the path-key
// dedup that covers homes identity dedup cannot see: a missing home has no
// inode, so declaring it twice must still plan one slot per harness.
func TestScanPlans_SameMissingHomeDeclaredTwicePlansOnce(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(root, "def"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "def"))
	missing := filepath.Join(root, "missing-home")
	if got := buildCodexScanPlan([]string{missing, missing}); len(got) != 2 {
		t.Errorf("codex plan for a missing home declared twice = %+v, want default plus one", got)
	}
	if got := buildClaudeScanPlan([]string{missing, missing}); len(got) != 2 {
		t.Errorf("claude plan for a missing home declared twice = %+v, want default plus one", got)
	}
}

// TestQuotaPoller_ClaudeUnreadableHomeIsUnanswered pins that a declared
// home whose permissions were revoked stays an unanswered local attempt:
// the CLI cannot read it and reports logged out, which is not a refusal of
// that login, and no child is launched for it.
func TestQuotaPoller_ClaudeUnreadableHomeIsUnanswered(t *testing.T) {
	skipWithoutShell(t)
	root := t.TempDir()
	def := filepath.Join(root, "def")
	revoked := filepath.Join(root, "revoked")
	writeClaudeMarkerHome(t, def, "default")
	writeClaudeMarkerHome(t, revoked, "revoked")
	if err := os.Chmod(revoked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(revoked, 0o700) }) //nolint:gosec // restores search permission on a test directory so TempDir cleanup can remove it

	claudeLog := filepath.Join(root, "claude.log")
	d := driveClaudeScan(t, writeClaudeMarkerCLI(t, claudeLog), def, []string{revoked})
	got, ok := d.quota.claudeSlotAttempt(normalizeClaudeProbeHome(revoked))
	if !ok {
		t.Fatal("revoked home recorded no attempt")
	}
	if got.limits.Unavailable == nil || got.limits.Unavailable.Answered || got.auth != nil {
		t.Fatalf("permission-denied home: unavailable=%+v auth=%+v, want unanswered and no verdict", got.limits.Unavailable, got.auth)
	}
	if lines := slotUsageLines(t, claudeLog); strings.Join(lines, ",") != "usage default" {
		t.Fatalf("usage reads = %v, want only the default", lines)
	}
}

// TestScanObservations_DefaultOnlyIgnoresSlowExtras pins that the on-demand
// observation scan reads only the default home: extras are never published,
// so a slow extra must not push the scan past its deadline and downgrade a
// verified default to scan_timeout.
func TestScanObservations_DefaultOnlyIgnoresSlowExtras(t *testing.T) {
	skipWithoutShell(t)
	root := t.TempDir()
	def := filepath.Join(root, "def")
	writeClaudeMarkerHome(t, def, "default")
	var extras []string
	for _, name := range []string{"slow-1", "slow-2"} {
		dir := filepath.Join(root, name)
		writeClaudeMarkerHome(t, dir, name)
		extras = append(extras, dir)
	}
	claudeLog := filepath.Join(root, "claude.log")
	bin := writeClaudeMarkerCLI(t, claudeLog)
	t.Setenv("CLAUDE_CONFIG_DIR", def)
	d := New(Options{QuotaProbeBinaries: map[string]string{agent.UsageHarnessClaude: bin}})
	d.config = &Config{QuotaProbeHomes: map[string][]string{agent.UsageHarnessClaude: extras}}
	d.observationScan.timeout = testlimit.Hang

	result, err := d.ScanObservations(context.Background(), nil)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	raw, err := json.Marshal(result.Report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "scan_timeout") {
		t.Errorf("slow extras downgraded the default report: %s", raw)
	}
	if lines := slotUsageLines(t, claudeLog); strings.Join(lines, ",") != "usage default" {
		t.Errorf("on-demand scan usage reads = %v, want only the default", lines)
	}
}

// TestLoadConfig_QuotaProbeHomesRejectsAuthoredEmptyElements pins that a
// bare list dash or explicit null inside a harness's home list is refused
// at load: the typed decoder would otherwise drop the slot silently. The
// error names the slot, never a path.
func TestLoadConfig_QuotaProbeHomesRejectsAuthoredEmptyElements(t *testing.T) {
	base := "machine:\n  id: m\norchestrator:\n  url: https://example.test\n"
	for name, body := range map[string]string{
		"claude bare dash":  "quotaProbeHomes:\n  claude:\n    - /fixture-home-kept-12345\n    -\n",
		"claude null":       "quotaProbeHomes:\n  claude: [/fixture-home-kept-12345, null]\n",
		"codex bare dash":   "quotaProbeHomes:\n  codex:\n    -\n",
		"codex tilde null":  "quotaProbeHomes:\n  codex: [~]\n",
		"claude blank text": "quotaProbeHomes:\n  claude: ['   ']\n",
		"claude merge key":  "base: &b\n  claude: [/fixture-home-kept-12345, ~]\nquotaProbeHomes:\n  <<: *b\n",
		"codex merge list":  "a: &a\n  codex: [null]\nb: &b\n  claude: [/fixture-home-kept-12345]\nquotaProbeHomes:\n  <<: [*b, *a]\n",
	} {
		p := filepath.Join(t.TempDir(), "daemon.yaml")
		if err := os.WriteFile(p, []byte(base+body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadConfig(p)
		if err == nil {
			t.Errorf("%s: authored empty element accepted", name)
			continue
		}
		if strings.Contains(err.Error(), "fixture-home-kept-12345") {
			t.Errorf("%s: rejection echoed a path: %v", name, err)
		}
	}
	ok := filepath.Join(t.TempDir(), "daemon.yaml")
	if err := os.WriteFile(ok, []byte(base+"quotaProbeHomes:\n  claude:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(ok); err != nil {
		t.Errorf("omitted (null) list rejected: %v", err)
	}
}

// decodeScanItems decodes a scan report's items for slot assertions.
func decodeScanItems(t *testing.T, report interface{}) ([]map[string]any, string) {
	t.Helper()
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded.Items, string(raw)
}

func itemUsedSet(item map[string]any) map[float64]bool {
	out := map[float64]bool{}
	attrs, _ := item["attributes"].(map[string]any)
	allowances, _ := attrs["allowances"].([]any)
	for _, a := range allowances {
		am, _ := a.(map[string]any)
		windows, _ := am["windows"].([]any)
		for _, w := range windows {
			wm, _ := w.(map[string]any)
			if f, ok := wm["used"].(float64); ok {
				out[f] = true
			}
		}
	}
	return out
}

// TestScanObservations_CodexDeclaredExtrasReportPerSlot drives the production
// scan with default and declared extra homes: each home is read once and the
// report carries one item per slot with its hashed key and primary window.
func TestScanObservations_CodexDeclaredExtrasReportPerSlot(t *testing.T) {
	skipWithoutShell(t)
	root := t.TempDir()
	def := filepath.Join(root, "def")
	a := filepath.Join(root, "home-a")
	writeCodexHome(t, def, "default")
	writeCodexHome(t, a, "home-a")
	probeLog := filepath.Join(root, "probes.log")
	bin := writeCodexCountingCLI(t, probeLog)
	t.Setenv("CODEX_HOME", def)
	d := New(Options{QuotaProbeBinaries: map[string]string{agent.UsageHarnessCodex: bin}})
	d.config = &Config{QuotaProbeHomes: map[string][]string{agent.UsageHarnessCodex: {a, a}}}
	result, err := d.ScanObservations(context.Background(), nil)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if lines := codexProbeLines(t, probeLog); len(lines) != 2 {
		t.Fatalf("codex probes = %v, want one read per declared home", lines)
	}
	items, raw := decodeScanItems(t, result.Report)
	if len(items) != 2 {
		t.Fatalf("items = %d, want default plus extra: %s", len(items), raw)
	}
	bySlot := map[string]map[string]any{}
	for _, it := range items {
		bySlot[it["slot"].(string)] = it
	}
	defSlot, extraSlot := observation.SlotFor("codex", ""), observation.SlotFor("codex", normalizeCodexProbeHome(a))
	defItem, ok1 := bySlot[defSlot]
	extraItem, ok2 := bySlot[extraSlot]
	if !ok1 || !ok2 {
		t.Fatalf("slots = %v, want %q and %q", bySlot, defSlot, extraSlot)
	}
	if defItem["itemKey"] != observation.SubscriptionLoginItemKey(observation.ProviderOpenAIChatGPT, "fixture-codex-default", "") {
		t.Errorf("default key = %v", defItem["itemKey"])
	}
	if extraItem["itemKey"] != observation.SubscriptionLoginItemKey(observation.ProviderOpenAIChatGPT, "fixture-codex-a", "") {
		t.Errorf("extra key = %v", extraItem["itemKey"])
	}
	if !itemUsedSet(defItem)[10] || !itemUsedSet(extraItem)[11] {
		t.Errorf("primary usage missing 10/11: %s", raw)
	}
	for _, secret := range []string{"fixture-codex-a", "fixture-codex-default", def, a} {
		if strings.Contains(raw, secret) {
			t.Errorf("report carries %q", secret)
		}
	}
}

// writeCodexHangingExtraCLI answers the default login at once but never
// answers a home-a login, so a shortened scan deadline leaves it pending.
func writeCodexHangingExtraCLI(t *testing.T, probeLog string) string {
	t.Helper()
	script := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *rateLimits/read*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
      [ -n "$id" ] || continue
      marker=$(cat "$CODEX_HOME/auth.json" 2>/dev/null)
      case "$marker" in *home-a*) sleep 30;; esac
      printf '%s\n' "$marker" >> "` + probeLog + `"
      case "$marker" in *home-a*) acct="fixture-codex-a"; p1=11;; *) acct="fixture-codex-default"; p1=10;; esac
      printf '{"jsonrpc":"2.0","id":%s,"result":{"accountId":"%s","rateLimits":{"limitId":"codex","planType":"team","primary":{"usedPercent":%s,"resetsAt":1893456000,"windowDurationMins":300}}}}\n' "$id" "$acct" "$p1"
      ;;
    *model/list*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
      [ -n "$id" ] || continue
      printf '{"jsonrpc":"2.0","id":%s,"result":{"data":[]}}\n' "$id"
      ;;
    *initialize*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
      [ -n "$id" ] || continue
      printf '{"jsonrpc":"2.0","id":%s,"result":{"codexHome":"%s"}}\n' "$id" "$CODEX_HOME"
      ;;
  esac
done
`
	path := filepath.Join(t.TempDir(), "fake-codex-hang")
	if err := testexec.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatalf("write hanging CLI: %v", err)
	}
	return path
}

// TestScanObservations_CodexSlowExtraKeepsDefaultReadyAndOrdersWrites pins
// per-slot deadlines and ordered writes: a blocked extra stays unknown while
// the verified default stays ready, and an older same-home completion never
// replaces a newer result.
func TestScanObservations_CodexSlowExtraKeepsDefaultReadyAndOrdersWrites(t *testing.T) {
	skipWithoutShell(t)
	root := t.TempDir()
	def := filepath.Join(root, "def")
	a := filepath.Join(root, "home-a")
	writeCodexHome(t, def, "default")
	writeCodexHome(t, a, "home-a")
	probeLog := filepath.Join(root, "probes.log")
	bin := writeCodexHangingExtraCLI(t, probeLog)
	t.Setenv("CODEX_HOME", def)
	d := New(Options{QuotaProbeBinaries: map[string]string{agent.UsageHarnessCodex: bin}})
	d.config = &Config{QuotaProbeHomes: map[string][]string{agent.UsageHarnessCodex: {a}}}
	// The scan always spends this whole limit, on the extra that hangs for
	// thirty seconds. The default login's real child process has to fit inside
	// it on a busy machine too.
	d.observationScan.timeout = 8 * time.Second
	result, err := d.ScanObservations(context.Background(), nil)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, raw := decodeScanItems(t, result.Report)
	bySlot := map[string]map[string]any{}
	for _, it := range items {
		bySlot[it["slot"].(string)] = it
	}
	defItem := bySlot[observation.SlotFor("codex", "")]
	extraItem := bySlot[observation.SlotFor("codex", normalizeCodexProbeHome(a))]
	if len(items) != 2 || defItem == nil || extraItem == nil {
		t.Fatalf("items = %s, want default ready plus unknown extra", raw)
	}
	if defItem["readiness"].(map[string]any)["state"] != "ready" {
		t.Errorf("default readiness = %v, want ready: %s", defItem["readiness"], raw)
	}
	if extraItem["readiness"].(map[string]any)["state"] != "unknown" {
		t.Errorf("extra readiness = %v, want unknown: %s", extraItem["readiness"], raw)
	}
	homeKey := buildCodexScanPlan(nil)[0].key
	newerAt := time.Now()
	olderAt := newerAt.Add(-time.Minute)
	mkLimits := func(used float64) agent.UsageLimits {
		return agent.MakeUsageLimits(agent.ISOTime(newerAt), []agent.UsageWindow{{ID: "primary", Kind: agent.UsageWindowSession, UsedPercent: used}})
	}
	newerPrograms := []providercodex.AccessProgramGroup{{Program: providercodex.AccessProgramDaybreak, State: providercodex.AccessProgramEnabled, Tier: providercodex.AccessProgramTierBlue, Models: []string{"gpt-6.1-sol"}}}
	olderPrograms := []providercodex.AccessProgramGroup{{Program: providercodex.AccessProgramDaybreak, State: providercodex.AccessProgramEnabled, Tier: providercodex.AccessProgramTierBlue, Models: []string{"gpt-6-sol"}}}
	d.quota.recordCodexSlotAttempt(homeKey, "newer-acct", "team", mkLimits(42), newerPrograms, newerAt, true)
	d.quota.recordCodexSlotAttempt(homeKey, "older-acct", "team", mkLimits(99), olderPrograms, olderAt, true)
	now, err := d.ObservationsNow()
	if err != nil {
		t.Fatalf("local read: %v", err)
	}
	got, raw := decodeScanItems(t, now.Report)
	found := false
	for _, it := range got {
		if it["itemKey"] == observation.SubscriptionLoginItemKey(observation.ProviderOpenAIChatGPT, "newer-acct", "") && itemUsedSet(it)[42] {
			found = true
			attrs, _ := it["attributes"].(map[string]any)
			programs, _ := attrs["accessPrograms"].([]any)
			if len(programs) != 1 {
				t.Fatalf("newer programs = %v, want one group: %s", programs, raw)
			}
			group, _ := programs[0].(map[string]any)
			models, _ := group["models"].([]any)
			if len(models) != 1 || models[0] != "gpt-6.1-sol" {
				t.Fatalf("newer models = %v, want [gpt-6.1-sol]: %s", models, raw)
			}
			if group["programId"] != "daybreak" || group["state"] != "enabled" || group["tier"] != "blue" {
				t.Fatalf("newer group = %v, want daybreak/enabled/blue: %s", group, raw)
			}
		}
		if it["itemKey"] == observation.SubscriptionLoginItemKey(observation.ProviderOpenAIChatGPT, "older-acct", "") {
			t.Fatalf("stale older attempt replaced the newer result: %s", raw)
		}
		if strings.Contains(raw, "gpt-6-sol") && !strings.Contains(raw, "gpt-6.1-sol") {
			t.Fatalf("stale older programs replaced the newer result: %s", raw)
		}
	}
	if !found {
		t.Fatalf("newer account/window missing after stale completion: %s", raw)
	}
}

// TestScanObservations_CodexExtrasSharedAcrossConsumersAndRemoval pins that
// local, heartbeat and queued replies agree on declared slots, and that a
// removed extra disappears everywhere even while its attempt stays cached.
func TestScanObservations_CodexExtrasSharedAcrossConsumersAndRemoval(t *testing.T) {
	skipWithoutShell(t)
	root := t.TempDir()
	def := filepath.Join(root, "def")
	a := filepath.Join(root, "home-a")
	writeCodexHome(t, def, "default")
	writeCodexHome(t, a, "home-a")
	bin := writeCodexCountingCLI(t, filepath.Join(root, "probes.log"))
	t.Setenv("CODEX_HOME", def)
	d := New(Options{QuotaProbeBinaries: map[string]string{agent.UsageHarnessCodex: bin}})
	d.config = &Config{QuotaProbeHomes: map[string][]string{agent.UsageHarnessCodex: {a}}}
	d.observationScan.minInterval = time.Millisecond
	if _, err := d.ScanObservations(context.Background(), nil); err != nil {
		t.Fatalf("scan: %v", err)
	}
	want := map[string]bool{observation.SlotFor("codex", ""): false, observation.SlotFor("codex", normalizeCodexProbeHome(a)): false}
	check := func(name string, report *observation.Report) {
		t.Helper()
		items, raw := decodeScanItems(t, report)
		if len(items) != 2 {
			t.Fatalf("%s items = %s, want both slots", name, raw)
		}
		for _, it := range items {
			if _, ok := want[it["slot"].(string)]; !ok {
				t.Fatalf("%s slot %v unexpected: %s", name, it["slot"], raw)
			}
		}
	}
	now, err := d.ObservationsNow()
	if err != nil {
		t.Fatalf("local read: %v", err)
	}
	check("local", now.Report)
	check("heartbeat", d.ObservationReport())
	if applied, failures := d.applyPendingMutations(context.Background(), []PendingMutation{{ID: "q1", Op: observationsScanOp}}); len(applied) != 0 || len(failures) != 0 {
		t.Fatalf("queue = %v %v, want deferred", applied, failures)
	}
	batch := drainOneScanBatch(t, d)
	check("queued", batch.report)
	d.config.QuotaProbeHomes[agent.UsageHarnessCodex] = nil
	d.observationScan.lastAt = time.Now().Add(-2 * observationScanMinInterval)
	rescanned, err := d.ScanObservations(context.Background(), nil)
	if err != nil {
		t.Fatalf("rescan: %v", err)
	}
	for _, rep := range []*observation.Report{rescanned.Report, d.ObservationReport()} {
		items, raw := decodeScanItems(t, rep)
		if len(items) != 1 || items[0]["slot"] != observation.SlotFor("codex", "") {
			t.Fatalf("after removal report = %s, want only the default", raw)
		}
	}
	now2, err := d.ObservationsNow()
	if err != nil {
		t.Fatalf("local reread: %v", err)
	}
	if items, raw := decodeScanItems(t, now2.Report); len(items) != 1 {
		t.Fatalf("local after removal = %s, want only the default", raw)
	}
	if _, ok := d.quota.codexSlotAttempt(normalizeCodexProbeHome(a)); !ok {
		t.Fatal("cached extra attempt missing; removal must be by declaration, not cache loss")
	}
}

// TestQuotaSnapshot_IgnoresCodexExtras pins the legacy projection: the
// heartbeat quota bytes are identical with and without an extra, and the
// no-extra observation still uses the default slot.
func TestQuotaSnapshot_IgnoresCodexExtras(t *testing.T) {
	at := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	plan, limits := quotaPollerFixtureCodex(t, at)
	mk := func(extra bool) *Daemon {
		q := &quotaState{}
		q.noteCodexProbe("fixture-codex-default", plan, limits, at)
		if extra {
			q.recordCodexSlotAttempt("/declared/home-a", "fixture-codex-a", "team", limits, nil, at, false)
		}
		return &Daemon{quota: q}
	}
	rawDef, err := json.Marshal(mk(false).QuotaSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	rawExtra, err := json.Marshal(mk(true).QuotaSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	if string(rawDef) != string(rawExtra) {
		t.Fatalf("quota with extra = %s, want identical to %s", rawExtra, rawDef)
	}
	report := mk(false).ObservationReport()
	items, raw := decodeScanItems(t, report)
	if len(items) != 1 || items[0]["slot"] != observation.DefaultSlot {
		t.Fatalf("no-extra observation = %s, want one default slot", raw)
	}
}
