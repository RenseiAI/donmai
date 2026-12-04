package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/observation"
)

func accessBySlot(t *testing.T, report *observation.Report) map[string][]map[string]any {
	t.Helper()
	items, _ := decodeScanItems(t, report)
	out := map[string][]map[string]any{}
	for _, it := range items {
		attrs, _ := it["attributes"].(map[string]any)
		var groups []map[string]any
		if list, _ := attrs["accessPrograms"].([]any); list != nil {
			for _, g := range list {
				if m, ok := g.(map[string]any); ok {
					groups = append(groups, m)
				}
			}
		}
		out[it["slot"].(string)] = groups
	}
	return out
}

func checkHealthy(t *testing.T, report *observation.Report, slots ...string) {
	t.Helper()
	items, raw := decodeScanItems(t, report)
	bySlot := map[string]map[string]any{}
	for _, it := range items {
		bySlot[it["slot"].(string)] = it
	}
	for _, slot := range slots {
		it, ok := bySlot[slot]
		if !ok {
			t.Fatalf("slot %s missing: %s", slot, raw)
		}
		if it["readiness"].(map[string]any)["state"] != "ready" {
			t.Fatalf("%s readiness = %v, want ready: %s", slot, it["readiness"], raw)
		}
		attrs, _ := it["attributes"].(map[string]any)
		if attrs["billing"].(map[string]any)["mode"] != "allowance" {
			t.Fatalf("%s billing = %v, want allowance: %s", slot, attrs["billing"], raw)
		}
		allows, _ := attrs["allowances"].([]any)
		if len(allows) == 0 {
			t.Fatalf("%s allowances missing: %s", slot, raw)
		}
	}
}

func mustObservationsNow(t *testing.T, d *Daemon) *observation.Report {
	t.Helper()
	r, err := d.ObservationsNow()
	if err != nil {
		t.Fatalf("ObservationsNow: %v", err)
	}
	return r.Report
}

func TestScanObservations_CodexAccessProgramsPerSlot(t *testing.T) {
	skipWithoutShell(t)
	root := t.TempDir()
	def := filepath.Join(root, "def")
	a := filepath.Join(root, "home-a")
	b := filepath.Join(root, "home-b")
	writeCodexHome(t, def, "default")
	writeCodexHome(t, a, "home-a")
	writeCodexHome(t, b, "home-b")
	bin := writeCodexCountingCLI(t, filepath.Join(root, "probes.log"))
	t.Setenv("CODEX_HOME", def)
	d := New(Options{QuotaProbeBinaries: map[string]string{agent.UsageHarnessCodex: bin}})
	d.config = &Config{QuotaProbeHomes: map[string][]string{agent.UsageHarnessCodex: {a, b}}}
	result, err := d.ScanObservations(context.Background(), nil)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	bySlot := accessBySlot(t, result.Report)
	defSlot, aSlot, bSlot := observation.SlotFor("codex", ""), observation.SlotFor("codex", normalizeCodexProbeHome(a)), observation.SlotFor("codex", normalizeCodexProbeHome(b))
	check := func(slot, state, tier string, models []string) {
		t.Helper()
		groups := bySlot[slot]
		if len(groups) != 1 || groups[0]["programId"] != "daybreak" || groups[0]["state"] != state {
			t.Fatalf("%s groups = %v, want one daybreak/%s", slot, groups, state)
		}
		if tier == "" {
			if _, ok := groups[0]["tier"]; ok {
				t.Fatalf("%s tier = %v, want absent", slot, groups[0]["tier"])
			}
		} else if groups[0]["tier"] != tier {
			t.Fatalf("%s tier = %v, want %s", slot, groups[0]["tier"], tier)
		}
		raw, _ := json.Marshal(groups[0]["models"])
		want, _ := json.Marshal(models)
		if string(raw) != string(want) {
			t.Fatalf("%s models = %s, want %s", slot, raw, want)
		}
	}
	check(defSlot, "enabled", "blue", []string{"gpt-6.1-sol"})
	check(aSlot, "notEnabled", "", []string{"gpt-5.6-sol"})
	check(bSlot, "unknown", "", []string{"gpt-6-sol"})
}

func TestScanObservations_CodexAccessProgramsRescanClears(t *testing.T) {
	skipWithoutShell(t)
	root := t.TempDir()
	def := filepath.Join(root, "def")
	a := filepath.Join(root, "home-c")
	writeCodexHome(t, def, "default")
	writeCodexHome(t, a, "home-c")
	bin := writeCodexCountingCLI(t, filepath.Join(root, "probes.log"))
	t.Setenv("CODEX_HOME", def)
	d := New(Options{QuotaProbeBinaries: map[string]string{agent.UsageHarnessCodex: bin}})
	d.config = &Config{QuotaProbeHomes: map[string][]string{agent.UsageHarnessCodex: {a}}}
	d.observationScan.minInterval = time.Millisecond
	rescan := func() map[string][]map[string]any {
		t.Helper()
		d.observationScan.lastAt = time.Now().Add(-2 * observationScanMinInterval)
		r, err := d.ScanObservations(context.Background(), nil)
		if err != nil {
			t.Fatalf("rescan: %v", err)
		}
		return accessBySlot(t, r.Report)
	}
	extraSlot := observation.SlotFor("codex", normalizeCodexProbeHome(a))
	defSlot := observation.SlotFor("codex", "")
	if got := rescan(); len(got[extraSlot]) != 1 || got[extraSlot][0]["state"] != "enabled" {
		t.Fatalf("initial extra = %v, want enabled", got[extraSlot])
	}
	if dd := driveCodexScan(t, bin, def, []string{a}); len(accessBySlot(t, mustObservationsNow(t, dd))[observation.SlotFor("codex", normalizeCodexProbeHome(a))]) != 1 {
		t.Fatalf("driveCodexScan extra missing enabled evidence")
	}
	if applied, failures := d.applyPendingMutations(context.Background(), []PendingMutation{{ID: "q1", Op: observationsScanOp}}); len(applied) != 0 || len(failures) != 0 {
		t.Fatalf("queue = %v %v, want deferred", applied, failures)
	}
	if batch := drainOneScanBatch(t, d); len(accessBySlot(t, batch.report)[extraSlot]) != 1 {
		t.Fatalf("queued extra = %v, want enabled", accessBySlot(t, batch.report)[extraSlot])
	}
	d.observationScan.lastAt = time.Now().Add(-2 * observationScanMinInterval)
	writeCodexHome(t, a, "home-c-unknown-phase")
	if got := rescan(); len(got[extraSlot]) != 1 || got[extraSlot][0]["state"] != "unknown" {
		t.Fatalf("indeterminate extra = %v, want unknown", got[extraSlot])
	} else if _, ok := got[extraSlot][0]["tier"]; ok {
		t.Fatalf("unknown tier present: %v", got[extraSlot][0])
	}
	for _, rep := range []*observation.Report{d.ObservationReport(), mustObservationsNow(t, d)} {
		if got := accessBySlot(t, rep); len(got[extraSlot]) != 1 || got[extraSlot][0]["state"] != "unknown" {
			t.Fatalf("cached extra = %v, want unknown", got[extraSlot])
		} else if len(got[defSlot]) != 1 || got[defSlot][0]["state"] != "enabled" {
			t.Fatalf("sibling changed: %v", got[defSlot])
		}
		checkHealthy(t, rep, extraSlot, defSlot)
	}
	writeCodexHome(t, a, "home-c-fail")
	if got := rescan(); len(got[extraSlot]) != 0 {
		t.Fatalf("failed extra = %v, want []", got[extraSlot])
	} else if len(got[defSlot]) != 1 || got[defSlot][0]["state"] != "enabled" {
		t.Fatalf("sibling after failure = %v, want enabled", got[defSlot])
	}
	for _, rep := range []*observation.Report{d.ObservationReport(), mustObservationsNow(t, d)} {
		if got := accessBySlot(t, rep); len(got[extraSlot]) != 0 || len(got[defSlot]) != 1 {
			t.Fatalf("cached after failure = %v, want empty extra and stable sibling", got)
		}
		checkHealthy(t, rep, extraSlot, defSlot)
	}
	d.quota.mu.Lock()
	d.quota.codexAt = time.Now().Add(-6 * time.Minute)
	d.quota.mu.Unlock()
	newQuotaPoller(d.quota, d.quotaProbes()).probeDue(context.Background())
	if got := accessBySlot(t, mustObservationsNow(t, d)); len(got[extraSlot]) != 0 {
		t.Fatalf("background poll extra = %v, want []", got[extraSlot])
	}
}

func TestScanObservations_CodexAccessProgramsSentinelsFiltered(t *testing.T) {
	skipWithoutShell(t)
	root := t.TempDir()
	def := filepath.Join(root, "def")
	a := filepath.Join(root, "home-a")
	b := filepath.Join(root, "home-b")
	writeCodexHome(t, def, "default")
	writeCodexHome(t, a, "home-a-sentinel")
	writeCodexHome(t, b, "home-b-fail-sentinel")
	bin := writeCodexCountingCLI(t, filepath.Join(root, "probes.log"))
	t.Setenv("CODEX_HOME", def)
	d := New(Options{QuotaProbeBinaries: map[string]string{agent.UsageHarnessCodex: bin}})
	d.config = &Config{QuotaProbeHomes: map[string][]string{agent.UsageHarnessCodex: {a, b}}}
	buf, restore := captureSlog(t)
	defer restore()
	result, err := d.ScanObservations(context.Background(), nil)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	raw, _ := json.Marshal(result.Report)
	logs := string(buf.snapshot())
	for _, s := range []string{"private-alias-sentinel-xyz", "sk-ant-sentinel-credential-999", "sentinelExtraField", "SENTINEL_RPC_FAILURE_7731"} {
		if strings.Contains(string(raw), s) || strings.Contains(logs, s) {
			t.Fatalf("sentinel %q leaked", s)
		}
	}
	bySlot := accessBySlot(t, result.Report)
	defSlot := observation.SlotFor("codex", "")
	if len(bySlot[defSlot]) != 1 || bySlot[defSlot][0]["state"] != "enabled" {
		t.Fatalf("sibling = %v, want enabled", bySlot[defSlot])
	}
	extraSlot := observation.SlotFor("codex", normalizeCodexProbeHome(a))
	if len(bySlot[extraSlot]) != 2 {
		t.Fatalf("filtered extra = %v, want blue plus notEnabled", bySlot[extraSlot])
	}
}

// TestScanObservations_DefaultHomeRotationDoesNotMixAccounts pins the symlink
// rotation hazard: repointing the default home onto an already-probed extra
// must not mix the previous default identity and quota with the extra's
// program groups. The default slot keeps the stored default evidence until
// the next probe replaces it atomically.
func TestScanObservations_DefaultHomeRotationDoesNotMixAccounts(t *testing.T) {
	skipWithoutShell(t)
	root := t.TempDir()
	realA := filepath.Join(root, "real-a")
	realB := filepath.Join(root, "real-b")
	writeCodexHome(t, realA, "home-a")
	writeCodexHome(t, realB, "home-b")
	link := filepath.Join(root, "link-home")
	if err := os.Symlink(realA, link); err != nil {
		t.Fatalf("symlink default to A: %v", err)
	}
	bin := writeCodexCountingCLI(t, filepath.Join(root, "probes.log"))
	t.Setenv("CODEX_HOME", link)
	d := New(Options{QuotaProbeBinaries: map[string]string{agent.UsageHarnessCodex: bin}})
	d.config = &Config{QuotaProbeHomes: map[string][]string{agent.UsageHarnessCodex: {realB}}}
	result, err := d.ScanObservations(context.Background(), nil)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	defSlot := observation.SlotFor("codex", "")
	bySlot := accessBySlot(t, result.Report)
	if len(bySlot[defSlot]) != 1 || bySlot[defSlot][0]["state"] != "notEnabled" {
		t.Fatalf("initial default = %v, want one notEnabled group from A", bySlot[defSlot])
	}
	extraSlot := observation.SlotFor("codex", normalizeCodexProbeHome(realB))
	if len(bySlot[extraSlot]) != 1 || bySlot[extraSlot][0]["state"] != "unknown" {
		t.Fatalf("initial extra = %v, want one unknown group from B", bySlot[extraSlot])
	}
	// Atomically repoint the default symlink onto the already-probed extra.
	if err := os.Remove(link); err != nil {
		t.Fatalf("remove link: %v", err)
	}
	if err := os.Symlink(realB, link); err != nil {
		t.Fatalf("repoint link to B: %v", err)
	}
	// No new probe runs here: both cached reads must still pair A's identity
	// and quota with A's groups, never A's identity with B's groups.
	for _, rep := range []*observation.Report{mustObservationsNow(t, d), d.ObservationReport()} {
		items, raw := decodeScanItems(t, rep)
		var defItem map[string]any
		for _, it := range items {
			if it["slot"] == defSlot {
				defItem = it
			}
		}
		if defItem == nil {
			t.Fatalf("default slot missing after rotation: %s", raw)
		}
		wantKey := observation.StableSubscriptionLoginItemKey(observation.ProviderOpenAIChatGPT, "fixture-codex-a", "")
		if defItem["itemKey"] != wantKey {
			t.Fatalf("default itemKey = %v, want A's login %v after rotation: %s", defItem["itemKey"], wantKey, raw)
		}
		attrs, _ := defItem["attributes"].(map[string]any)
		rawGroups, _ := json.Marshal(attrs["accessPrograms"])
		var groups []map[string]any
		if err := json.Unmarshal(rawGroups, &groups); err != nil {
			t.Fatalf("decode groups: %v", err)
		}
		if len(groups) != 1 || groups[0]["state"] != "notEnabled" {
			t.Fatalf("default groups after rotation = %s, want A's notEnabled, not B's unknown", rawGroups)
		}
		models, _ := json.Marshal(groups[0]["models"])
		if string(models) != `["gpt-5.6-sol"]` {
			t.Fatalf("default models after rotation = %s, want A's [gpt-5.6-sol]", models)
		}
		if strings.Contains(string(rawGroups), "gpt-6-sol") {
			t.Fatalf("mixed B's program into default after rotation: %s", raw)
		}
	}
}
