package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/observation"
	providerclaude "github.com/RenseiAI/donmai/provider/harness/claude"
)

var observationNow = time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)

func quotaAccount(harness, id string, ok *bool, used ...float64) agent.UsageAccount {
	var windows []agent.UsageWindow
	for i, u := range used {
		windows = append(windows, agent.UsageWindow{ID: []string{"primary", "secondary"}[i], Kind: agent.UsageWindowWeekly, UsedPercent: u})
	}
	account := agent.UsageAccount{ID: id, Provider: harness, Limits: agent.MakeUsageLimits("2026-11-19T11:59:00Z", windows)}
	if ok != nil {
		account.AuthCheck = &agent.UsageAuthCheck{Harness: harness, OK: *ok, CheckedAt: "2026-11-19T11:58:00Z"}
	}
	return account
}

// observedItems decodes a report's items into generic maps.
func observedItems(t *testing.T, slots []quotaSlot) ([]map[string]any, string) {
	t.Helper()
	report, err := subscriptionLoginReport(slots, observationNow)
	if err != nil {
		t.Fatalf("subscriptionLoginReport: %v", err)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded struct {
		Full  bool             `json:"full"`
		Kinds []string         `json:"kinds"`
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !decoded.Full || len(decoded.Kinds) != 1 || decoded.Kinds[0] != observation.KindSubscriptionLogin {
		t.Fatalf("report header = full %v kinds %v, want a full subscription-login scan", decoded.Full, decoded.Kinds)
	}
	return decoded.Items, string(raw)
}

func TestSubscriptionLoginItems(t *testing.T) {
	yes, no := true, false
	tests := []struct {
		name                        string
		account                     agent.UsageAccount
		wantIdentity, wantKey       string
		wantReadiness, wantBilling  string
		wantReasons, wantAllowances int
	}{
		{
			name: "codex with an account id", account: quotaAccount("codex", "acct-raw-1", &yes, 40, 100),
			wantIdentity: "account", wantKey: observation.SubscriptionLoginItemKey("openai-chatgpt", "acct-raw-1", ""),
			wantReadiness: "ready", wantBilling: "allowance", wantAllowances: 1,
		},
		{
			name: "claude with an account id", account: quotaAccount("claude", "claude-acct-1", &yes, 40, 100),
			wantIdentity: "account", wantKey: observation.StableSubscriptionLoginItemKey("anthropic-claude", "claude-acct-1", ""),
			wantReadiness: "ready", wantBilling: "allowance", wantAllowances: 1,
		},
		{
			name: "codex without an account id after refusal", account: quotaAccount("codex", "", &no, 100),
			wantIdentity: "host-scoped", wantKey: observation.HostScopedItemKey("subscription-login", "codex", "default"),
			wantReadiness: "unavailable", wantReasons: 1, wantBilling: "unknown", wantAllowances: 1,
		},
		{
			name: "muse host session", account: quotaAccount("muse", museHostSessionAccountID, nil),
			wantIdentity: "host-scoped", wantKey: observation.HostScopedItemKey("subscription-login", "muse", "default"),
			wantReadiness: "unknown", wantBilling: "unknown",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			items, _ := observedItems(t, []quotaSlot{{accounts: []agent.UsageAccount{tt.account}}})
			if len(items) != 1 {
				t.Fatalf("items = %v, want one", items)
			}
			item := items[0]
			attrs, _ := item["attributes"].(map[string]any)
			readiness, _ := item["readiness"].(map[string]any)
			billing, _ := attrs["billing"].(map[string]any)
			allowances, _ := attrs["allowances"].([]any)
			reasons, _ := readiness["reasons"].([]any)
			if item["identity"] != tt.wantIdentity || item["itemKey"] != tt.wantKey || item["slot"] != "default" {
				t.Errorf("identity/itemKey/slot = %v/%v/%v, want %s/%s/default", item["identity"], item["itemKey"], item["slot"], tt.wantIdentity, tt.wantKey)
			}
			wantStable := tt.wantIdentity == "account" && tt.account.Provider == agent.UsageHarnessClaude
			gotKey, _ := item["itemKey"].(string)
			if observation.IsStableItemKey(gotKey) != wantStable {
				t.Errorf("IsStableItemKey(%q) = %v, want %v", gotKey, observation.IsStableItemKey(gotKey), wantStable)
			}
			if wantStable {
				wantDigest := observation.SubscriptionLoginItemKey(subscriptionProviders[tt.account.Provider], tt.account.ID, "")
				if strings.TrimPrefix(gotKey, observation.StableItemKeyPrefix) != wantDigest {
					t.Errorf("stable key %q suffix != SubscriptionLoginItemKey digest %q", gotKey, wantDigest)
				}
			}
			if readiness["state"] != tt.wantReadiness || len(reasons) != tt.wantReasons {
				t.Errorf("readiness = %v, want %s with %d reasons", readiness, tt.wantReadiness, tt.wantReasons)
			}
			if billing["mode"] != tt.wantBilling || len(allowances) != tt.wantAllowances {
				t.Errorf("billing = %v allowances = %v, want %s and %d", billing, allowances, tt.wantBilling, tt.wantAllowances)
			}
		})
	}
}

func TestSubscriptionLoginItemsPerSlotAndSecretFree(t *testing.T) {
	yes := true
	codex := quotaAccount("codex", "4f9c2b1e-raw-account", &yes, 10)
	codex.Plan = "Pro"
	codex.LimitID = "codex"
	extraHome := "/home/someone/.codex-work"
	items, raw := observedItems(t, []quotaSlot{
		{accounts: []agent.UsageAccount{codex}},
		{configHome: extraHome, accounts: []agent.UsageAccount{codex}},
	})
	if len(items) != 2 || items[0]["slot"] != "default" || items[1]["slot"] != observation.SlotFor("codex", extraHome) {
		t.Fatalf("items = %v, want the default slot and the extra home's slot", items)
	}
	if items[0]["definition"] != "openai-chatgpt:pro" {
		t.Errorf("definition = %v, want openai-chatgpt:pro", items[0]["definition"])
	}
	for _, secret := range []string{codex.ID, extraHome} {
		if strings.Contains(raw, secret) {
			t.Errorf("observations carry %q: %s", secret, raw)
		}
	}
}

// TestSubscriptionLoginItemsFromRealClaudeWindows runs the claude
// mapper's own fixture through the producer, so the real window ids
// (five_hour, seven_day, seven_day_<model>) must encode; an encode
// error would otherwise omit observations from every claude host.
func TestSubscriptionLoginItemsFromRealClaudeWindows(t *testing.T) {
	raw, err := os.ReadFile("../provider/harness/claude/testdata/t3code/usage_read.json")
	if err != nil {
		t.Fatalf("read claude fixture: %v", err)
	}
	limits, _ := providerclaude.UsageResponseToLimits(raw, "2026-11-19T11:59:00Z")
	account := agent.UsageAccount{ID: "claude-account-hash", Provider: "claude", Limits: limits}
	items, out := observedItems(t, []quotaSlot{{accounts: []agent.UsageAccount{account}}})
	if len(items) != 1 {
		t.Fatalf("items = %v, want one claude item", items)
	}
	for _, id := range []string{`"five_hour"`, `"seven_day"`, `"seven_day_fable"`} {
		if !strings.Contains(out, id) {
			t.Errorf("claude observations lack window %s: %s", id, out)
		}
	}
}

func TestSubscriptionLoginReportOmittedWithoutQuota(t *testing.T) {
	if report, err := subscriptionLoginReport([]quotaSlot{{}}, observationNow); report != nil || err != nil {
		t.Fatalf("report = %v, err = %v, want nil, nil", report, err)
	}
	if got := (&Daemon{}).ObservationReport(); got != nil {
		t.Fatalf("ObservationReport without quota state = %v, want nil", got)
	}
}

func TestHeartbeatRequestBody_CarriesObservationsBesideQuota(t *testing.T) {
	t.Parallel()
	q := &quotaState{}
	q.noteCodexProbe("acct-raw-beat", "pro", agent.MakeUsageLimits("2026-11-19T11:59:00Z", []agent.UsageWindow{
		{ID: "primary", Kind: agent.UsageWindowSession, UsedPercent: 5},
	}), observationNow)
	d := &Daemon{quota: q}
	tests := []struct {
		name            string
		getObservations func() *observation.Report
		wantPresent     bool
	}{
		{name: "observations ride beside quota", getObservations: d.ObservationReport, wantPresent: true},
		{name: "nil callback omits the key", wantPresent: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			bodies := make(chan []byte, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				buf, _ := io.ReadAll(r.Body)
				bodies <- buf
				_ = json.NewEncoder(w).Encode(map[string]any{"acknowledged": true})
			}))
			t.Cleanup(srv.Close)
			hs := NewHeartbeatService(HeartbeatOptions{
				WorkerID: "wkr_obs", Hostname: "h", OrchestratorURL: srv.URL, RuntimeJWT: "runtime.jwt.value", IntervalSeconds: 1,
				GetActiveCount: func() int { return 0 }, GetMaxCount: func() int { return 1 },
				GetStatus: func() RegistrationStatus { return RegistrationIdle },
				GetQuota:  d.QuotaSnapshot, GetObservations: tt.getObservations,
			})
			hs.sendOne(context.Background())
			body := <-bodies
			var decoded struct {
				Quota        []map[string]any `json:"quota"`
				Observations *struct {
					Items []map[string]any `json:"items"`
				} `json:"observations"`
			}
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Fatalf("unmarshal: %v (%s)", err, body)
			}
			if len(decoded.Quota) != 1 || decoded.Quota[0]["id"] != "acct-raw-beat" {
				t.Fatalf("quota = %v, want the unchanged codex entry", decoded.Quota)
			}
			if (decoded.Observations != nil) != tt.wantPresent {
				t.Fatalf("observations present = %v, want %v (body: %s)", decoded.Observations != nil, tt.wantPresent, body)
			}
			if !tt.wantPresent {
				return
			}
			raw, _ := json.Marshal(decoded.Observations)
			if len(decoded.Observations.Items) != 1 || strings.Contains(string(raw), "acct-raw-beat") {
				t.Errorf("observations = %s, want one item without the raw account id", raw)
			}
		})
	}
}

// decodeObservationReportItems decodes a daemon ObservationReport into generic
// item maps for itemKey / identity assertions.
func decodeObservationReportItems(t *testing.T, report *observation.Report) []map[string]any {
	t.Helper()
	if report == nil {
		return nil
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	var decoded struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	return decoded.Items
}

// TestSubscriptionLoginItemKey_StableAcrossLifecycleTransitions proves that
// itemKey stays identical for a single subscription login across plan changes,
// window resets, quota utilization changes, and re-logins, while producing a
// distinct itemKey for a different account.
func TestSubscriptionLoginItemKey_StableAcrossLifecycleTransitions(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	windows := func(at time.Time, used float64, resetsAt string) agent.UsageLimits {
		return agent.MakeUsageLimits(agent.ISOTime(at), []agent.UsageWindow{
			{ID: "five_hour", Kind: agent.UsageWindowSession, UsedPercent: used, ResetsAt: resetsAt},
		})
	}

	t.Run("codex plan change window reset and re-login keep itemKey; different account differs", func(t *testing.T) {
		t.Parallel()
		q := &quotaState{}
		d := &Daemon{quota: q}

		q.recordCodexSlotAttempt("/default", "codex-acct-1", "pro", windows(t0, 40, "2026-12-04T15:00:00Z"), nil, t0, true)
		baseItems := decodeObservationReportItems(t, d.ObservationReport())
		if len(baseItems) != 1 || baseItems[0]["identity"] != "account" {
			t.Fatalf("baseline = %+v, want one account-keyed item", baseItems)
		}
		baseKey := baseItems[0]["itemKey"].(string)
		if observation.IsStableItemKey(baseKey) {
			t.Fatalf("codex account key = %q, want unprefixed legacy format (no %s prefix)", baseKey, observation.StableItemKeyPrefix)
		}
		if wantCodex := observation.SubscriptionLoginItemKey(observation.ProviderOpenAIChatGPT, "codex-acct-1", ""); baseKey != wantCodex {
			t.Fatalf("codex account key = %q, want %q", baseKey, wantCodex)
		}

		// Plan upgrade (pro -> max) + window reset (40 -> 0, new resetsAt)
		t1 := t0.Add(5 * time.Minute)
		q.recordCodexSlotAttempt("/default", "codex-acct-1", "max", windows(t1, 0, "2026-12-04T20:00:00Z"), nil, t1, true)
		items1 := decodeObservationReportItems(t, d.ObservationReport())
		if len(items1) != 1 || items1[0]["identity"] != "account" || items1[0]["itemKey"] != baseKey {
			t.Fatalf("after plan+window change = %+v, want same account key %s", items1, baseKey)
		}
		if items1[0]["definition"] != "openai-chatgpt:max" {
			t.Errorf("definition = %v, want openai-chatgpt:max", items1[0]["definition"])
		}

		// Re-login on the same account with updated utilization
		t2 := t1.Add(5 * time.Minute)
		q.recordCodexSlotAttempt("/default", "codex-acct-1", "max", windows(t2, 85, "2026-12-04T20:00:00Z"), nil, t2, true)
		items2 := decodeObservationReportItems(t, d.ObservationReport())
		if len(items2) != 1 || items2[0]["itemKey"] != baseKey {
			t.Fatalf("after re-login same account = %+v, want same key %s", items2, baseKey)
		}

		// Different account must produce a distinct itemKey
		t3 := t2.Add(5 * time.Minute)
		q.recordCodexSlotAttempt("/default", "codex-acct-2", "max", windows(t3, 10, "2026-12-04T20:00:00Z"), nil, t3, true)
		items3 := decodeObservationReportItems(t, d.ObservationReport())
		if len(items3) != 1 || items3[0]["identity"] != "account" || items3[0]["itemKey"] == baseKey {
			t.Fatalf("different account = %+v, want distinct account key from %s", items3, baseKey)
		}
	})

	t.Run("claude window reset and re-login keep itemKey; different account differs", func(t *testing.T) {
		t.Parallel()
		q := &quotaState{}
		d := &Daemon{quota: q}

		q.recordClaudeSlotAttempt("/default", "claude-acct-1", windows(t0, 54, "2026-12-04T15:00:00Z"), t0, true)
		baseItems := decodeObservationReportItems(t, d.ObservationReport())
		if len(baseItems) != 1 || baseItems[0]["identity"] != "account" {
			t.Fatalf("baseline = %+v, want one account-keyed item", baseItems)
		}
		baseKey := baseItems[0]["itemKey"].(string)
		if !observation.IsStableItemKey(baseKey) {
			t.Fatalf("claude account key = %q, want %s prefix", baseKey, observation.StableItemKeyPrefix)
		}
		if wantDigest := observation.SubscriptionLoginItemKey(observation.ProviderAnthropicClaude, "claude-acct-1", ""); strings.TrimPrefix(baseKey, observation.StableItemKeyPrefix) != wantDigest {
			t.Fatalf("claude key suffix = %q, want exact SubscriptionLoginItemKey digest %q", strings.TrimPrefix(baseKey, observation.StableItemKeyPrefix), wantDigest)
		}

		// Window reset + quota change
		t1 := t0.Add(5 * time.Minute)
		q.recordClaudeSlotAttempt("/default", "claude-acct-1", windows(t1, 0, "2026-12-04T20:00:00Z"), t1, true)
		items1 := decodeObservationReportItems(t, d.ObservationReport())
		if len(items1) != 1 || items1[0]["identity"] != "account" || items1[0]["itemKey"] != baseKey {
			t.Fatalf("after window reset = %+v, want same key %s", items1, baseKey)
		}

		// Different account
		t2 := t1.Add(5 * time.Minute)
		q.recordClaudeSlotAttempt("/default", "claude-acct-2", windows(t2, 12, "2026-12-04T20:00:00Z"), t2, true)
		items2 := decodeObservationReportItems(t, d.ObservationReport())
		if len(items2) != 1 || items2[0]["identity"] != "account" || items2[0]["itemKey"] == baseKey {
			t.Fatalf("different account = %+v, want distinct key from %s", items2, baseKey)
		}
	})
}

// TestSubscriptionLoginItemKey_TransientIdentityFailurePreservesAccount proves
// that a transient loginAccountID timeout/failure or unreachable probe never
// overwrites an established account ID with "" or flips the item from account
// to host-scoped.
func TestSubscriptionLoginItemKey_TransientIdentityFailurePreservesAccount(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	live := func(at time.Time, used float64) agent.UsageLimits {
		return agent.MakeUsageLimits(agent.ISOTime(at), []agent.UsageWindow{
			{ID: "five_hour", Kind: agent.UsageWindowSession, UsedPercent: used},
		})
	}
	unreached := func(at time.Time) agent.UsageLimits {
		return agent.MakeUnavailableUsageLimits(agent.ISOTime(at), agent.UsageUnavailableProbeFailed, "timed out")
	}
	refused := func(at time.Time) agent.UsageLimits {
		u := agent.MakeUnavailableUsageLimits(agent.ISOTime(at), agent.UsageUnavailableProbeFailed, "not logged in")
		u.Unavailable.Answered = true
		return u
	}
	unsupported := func(at time.Time) agent.UsageLimits {
		return agent.MakeUnavailableUsageLimits(agent.ISOTime(at), agent.UsageUnavailableUnsupported, "")
	}

	t.Run("claude recordClaudeSlotAttempt preserves account ID across transient empty ID and probe failures", func(t *testing.T) {
		t.Parallel()
		q := &quotaState{}
		d := &Daemon{quota: q}

		q.recordClaudeSlotAttempt("/default", "claude-stable-hash", live(t0, 20), t0, true)
		wantKey := observation.StableSubscriptionLoginItemKey(observation.ProviderAnthropicClaude, "claude-stable-hash", "")

		// Transient loginAccountID timeout: usage succeeded, accountID == "".
		t1 := t0.Add(5 * time.Minute)
		q.recordClaudeSlotAttempt("/default", "", live(t1, 35), t1, true)
		items1 := decodeObservationReportItems(t, d.ObservationReport())
		if len(items1) != 1 || items1[0]["identity"] != "account" || items1[0]["itemKey"] != wantKey {
			t.Fatalf("after transient empty accountID = %+v, want preserved account key %s", items1, wantKey)
		}

		// Unreachable probe failure: keeps last windows and must keep account ID.
		t2 := t1.Add(5 * time.Minute)
		q.recordClaudeSlotAttempt("/default", "", unreached(t2), t2, true)
		items2 := decodeObservationReportItems(t, d.ObservationReport())
		if len(items2) != 1 || items2[0]["identity"] != "account" || items2[0]["itemKey"] != wantKey {
			t.Fatalf("after unreachable probe = %+v, want preserved account key %s", items2, wantKey)
		}

		// Answered refusal: keeps last windows with unavailable readiness, still same account key.
		t3 := t2.Add(5 * time.Minute)
		q.recordClaudeSlotAttempt("/default", "", refused(t3), t3, true)
		items3 := decodeObservationReportItems(t, d.ObservationReport())
		if len(items3) != 1 || items3[0]["identity"] != "account" || items3[0]["itemKey"] != wantKey {
			t.Fatalf("after refused probe = %+v, want preserved account key %s", items3, wantKey)
		}
		if readiness := items3[0]["readiness"].(map[string]any); readiness["state"] != "unavailable" {
			t.Errorf("readiness after refusal = %+v, want unavailable", readiness)
		}

		// Explicit unsupported clears the account cleanly.
		t4 := t3.Add(5 * time.Minute)
		q.recordClaudeSlotAttempt("/default", "", unsupported(t4), t4, true)
		if report := d.ObservationReport(); report != nil {
			t.Fatalf("after unsupported = %+v, want nil report", report)
		}
	})

	t.Run("claude noteClaudeProbe preserves account ID across transient empty ID", func(t *testing.T) {
		t.Parallel()
		q := &quotaState{}
		d := &Daemon{quota: q}

		q.noteClaudeProbe("claude-stable-hash", live(t0, 10), t0)
		wantKey := observation.StableSubscriptionLoginItemKey(observation.ProviderAnthropicClaude, "claude-stable-hash", "")
		t1 := t0.Add(5 * time.Minute)
		q.noteClaudeProbe("", live(t1, 15), t1)
		items := decodeObservationReportItems(t, d.ObservationReport())
		if len(items) != 1 || items[0]["identity"] != "account" || items[0]["itemKey"] != wantKey {
			t.Fatalf("noteClaudeProbe transient empty ID = %+v, want preserved account key %s", items, wantKey)
		}
	})

	t.Run("codex recordCodexSlotAttempt and noteCodexProbe preserve account ID across transient empty ID and failures", func(t *testing.T) {
		t.Parallel()
		q := &quotaState{}
		d := &Daemon{quota: q}

		q.recordCodexSlotAttempt("/default", "codex-stable-1", "pro", live(t0, 20), nil, t0, true)
		wantKey := observation.SubscriptionLoginItemKey(observation.ProviderOpenAIChatGPT, "codex-stable-1", "")

		// Transient empty ID on live read
		t1 := t0.Add(5 * time.Minute)
		q.recordCodexSlotAttempt("/default", "", "pro", live(t1, 30), nil, t1, true)
		items1 := decodeObservationReportItems(t, d.ObservationReport())
		if len(items1) != 1 || items1[0]["identity"] != "account" || items1[0]["itemKey"] != wantKey {
			t.Fatalf("codex transient empty ID = %+v, want preserved account key %s", items1, wantKey)
		}

		// Transient unreachable probe failure (accountID="", plan="")
		t2 := t1.Add(5 * time.Minute)
		q.recordCodexSlotAttempt("/default", "", "", unreached(t2), nil, t2, true)
		items2 := decodeObservationReportItems(t, d.ObservationReport())
		if len(items2) != 1 || items2[0]["identity"] != "account" || items2[0]["itemKey"] != wantKey {
			t.Fatalf("codex unreachable probe = %+v, want preserved account key %s", items2, wantKey)
		}
		if items2[0]["definition"] != "openai-chatgpt:pro" {
			t.Errorf("codex definition after transient failure = %v, want preserved openai-chatgpt:pro", items2[0]["definition"])
		}

		// Extra Codex slot also preserves its account ID across transient failures.
		q.recordCodexSlotAttempt("/extra-a", "codex-extra-1", "team", live(t0, 10), nil, t0, false)
		q.recordCodexSlotAttempt("/extra-a", "", "", unreached(t1), nil, t1, false)
		att, ok := q.codexSlotAttempt("/extra-a")
		if !ok || att.accountID != "codex-extra-1" || att.plan != "team" {
			t.Fatalf("extra codex slot after transient failure = %+v, want preserved codex-extra-1/team", att)
		}

		// noteCodexProbe preserves account ID on transient failure too.
		t3 := t2.Add(5 * time.Minute)
		q.noteCodexProbe("", "", unreached(t3), t3)
		items3 := decodeObservationReportItems(t, d.ObservationReport())
		if len(items3) != 1 || items3[0]["identity"] != "account" || items3[0]["itemKey"] != wantKey {
			t.Fatalf("noteCodexProbe transient failure = %+v, want preserved account key %s", items3, wantKey)
		}
	})
}

// TestSubscriptionLoginItemKey_PreProbeTurnUpdateDoesNotMintHostScoped proves
// that turn-driven quota updates arriving before the first probe populates an
// account ID do not emit a temporary host-scoped item that later flips to
// account-scoped (leaving a spurious gone row).
func TestSubscriptionLoginItemKey_PreProbeTurnUpdateDoesNotMintHostScoped(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	update := func(at time.Time, used float64) agent.UsageLimitsUpdate {
		return agent.UsageLimitsUpdate{
			CheckedAt: agent.ISOTime(at),
			Windows:   []agent.UsageWindow{{ID: "five_hour", Kind: agent.UsageWindowSession, UsedPercent: used}},
		}
	}
	live := func(at time.Time, used float64) agent.UsageLimits {
		return agent.MakeUsageLimits(agent.ISOTime(at), []agent.UsageWindow{
			{ID: "five_hour", Kind: agent.UsageWindowSession, UsedPercent: used},
		})
	}
	unreached := func(at time.Time) agent.UsageLimits {
		return agent.MakeUnavailableUsageLimits(agent.ISOTime(at), agent.UsageUnavailableProbeFailed, "timed out")
	}

	for _, tc := range []struct {
		name     string
		harness  string
		provider string
		account  string
		update   func(q *quotaState, at time.Time)
		fail     func(q *quotaState, at time.Time)
		probe    func(q *quotaState, at time.Time)
	}{
		{
			name:     "claude turn update before first probe",
			harness:  agent.UsageHarnessClaude,
			provider: observation.ProviderAnthropicClaude,
			account:  "claude-first-probe",
			update:   func(q *quotaState, at time.Time) { q.noteClaudeUpdate(update(at, 15), at) },
			fail:     func(q *quotaState, at time.Time) { q.recordClaudeSlotAttempt("/default", "", unreached(at), at, true) },
			probe: func(q *quotaState, at time.Time) {
				q.recordClaudeSlotAttempt("/default", "claude-first-probe", live(at, 20), at, true)
			},
		},
		{
			name:     "codex turn update before first probe",
			harness:  agent.UsageHarnessCodex,
			provider: observation.ProviderOpenAIChatGPT,
			account:  "codex-first-probe",
			update:   func(q *quotaState, at time.Time) { q.noteCodexUpdate(update(at, 15), at) },
			fail: func(q *quotaState, at time.Time) {
				q.recordCodexSlotAttempt("/default", "", "", unreached(at), nil, at, true)
			},
			probe: func(q *quotaState, at time.Time) {
				q.recordCodexSlotAttempt("/default", "codex-first-probe", "pro", live(at, 20), nil, at, true)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			q := &quotaState{}
			d := &Daemon{quota: q}

			// Turn-driven update arrives before any probe has run.
			tc.update(q, t0)
			// QuotaSnapshot still carries the turn-driven windows for legacy consumers.
			if snap := d.QuotaSnapshot(); len(snap) != 1 || snap[0].Provider != tc.harness {
				t.Fatalf("QuotaSnapshot pre-probe = %+v, want legacy windows preserved", snap)
			}
			// ObservationReport must NOT emit a temporary host-scoped item.
			if report := d.ObservationReport(); report != nil {
				t.Fatalf("ObservationReport pre-probe = %+v, want nil (no temporary host-scoped item)", decodeObservationReportItems(t, report))
			}

			// Even if the first probe fails unreachable, still no temporary host-scoped item.
			t1 := t0.Add(time.Minute)
			tc.fail(q, t1)
			if report := d.ObservationReport(); report != nil {
				t.Fatalf("ObservationReport after unreachable first probe = %+v, want nil", decodeObservationReportItems(t, report))
			}

			// Once the probe succeeds with the account ID, emit directly as account-keyed.
			t2 := t1.Add(time.Minute)
			tc.probe(q, t2)
			items := decodeObservationReportItems(t, d.ObservationReport())
			wantKey := observation.SubscriptionLoginItemKey(tc.provider, tc.account, "")
			wantStable := false
			if tc.harness == agent.UsageHarnessClaude {
				wantKey = observation.StableSubscriptionLoginItemKey(tc.provider, tc.account, "")
				wantStable = true
			}
			if len(items) != 1 || items[0]["identity"] != "account" || items[0]["itemKey"] != wantKey || observation.IsStableItemKey(wantKey) != wantStable {
				t.Fatalf("ObservationReport after probe = %+v, want single account item %s (stable=%v)", items, wantKey, wantStable)
			}
		})
	}

	// Cold default Claude slot whose usage succeeds on the very first probe
	// while loginAccountID times out (accountID == "") must also wait for
	// identity instead of emitting a temporary host-scoped item.
	t.Run("cold default claude slot with empty identity waits before publishing", func(t *testing.T) {
		t.Parallel()
		q := &quotaState{}
		d := &Daemon{quota: q}

		q.recordClaudeSlotAttempt("/default", "", live(t0, 25), t0, true)
		if report := d.ObservationReport(); report != nil {
			t.Fatalf("cold default claude with timed-out identity = %+v, want nil (no temporary host-scoped item)", decodeObservationReportItems(t, report))
		}
		t1 := t0.Add(5 * time.Minute)
		q.recordClaudeSlotAttempt("/default", "claude-recovered", live(t1, 30), t1, true)
		items := decodeObservationReportItems(t, d.ObservationReport())
		wantKey := observation.StableSubscriptionLoginItemKey(observation.ProviderAnthropicClaude, "claude-recovered", "")
		if len(items) != 1 || items[0]["identity"] != "account" || items[0]["itemKey"] != wantKey {
			t.Fatalf("after identity recovers = %+v, want single account item %s", items, wantKey)
		}
	})
}

// TestSubscriptionLoginItemKey_OlderProbeDoesNotOverwriteNewer proves the
// default-projection recency guards in recordClaudeSlotAttempt and
// recordCodexSlotAttempt: delivering an older probe completion (both on a
// rotated config home and on the same home) after a newer probe result never
// regresses the newer account ID, itemKey, windows, or auth verdict.
func TestSubscriptionLoginItemKey_OlderProbeDoesNotOverwriteNewer(t *testing.T) {
	t.Parallel()

	newerAt := time.Date(2026, 12, 4, 12, 10, 0, 0, time.UTC)
	olderAt := newerAt.Add(-2 * time.Minute)
	live := func(at time.Time, used float64) agent.UsageLimits {
		return agent.MakeUsageLimits(agent.ISOTime(at), []agent.UsageWindow{
			{ID: "five_hour", Kind: agent.UsageWindowSession, UsedPercent: used},
		})
	}
	refused := func(at time.Time) agent.UsageLimits {
		u := agent.MakeUnavailableUsageLimits(agent.ISOTime(at), agent.UsageUnavailableProbeFailed, "not logged in")
		u.Unavailable.Answered = true
		return u
	}

	t.Run("claude default projection ignores older attempt across rotated home and same home", func(t *testing.T) {
		t.Parallel()
		q := &quotaState{}
		d := &Daemon{quota: q}

		// Newer probe lands on the rotated default home.
		q.recordClaudeSlotAttempt("/claude-home-new", "claude-newer-acct", live(newerAt, 42), newerAt, true)

		// Late completion from an older default probe on the previous home
		// carries a different account ID, stale utilization, and a refusal.
		q.recordClaudeSlotAttempt("/claude-home-old", "claude-older-acct", live(olderAt, 99), olderAt, true)
		// Late completion on the same home with an older timestamp also ignored.
		q.recordClaudeSlotAttempt("/claude-home-new", "claude-older-same", refused(olderAt), olderAt, true)

		wantKey := observation.StableSubscriptionLoginItemKey(observation.ProviderAnthropicClaude, "claude-newer-acct", "")
		items := decodeObservationReportItems(t, d.ObservationReport())
		if len(items) != 1 || items[0]["identity"] != "account" || items[0]["itemKey"] != wantKey {
			t.Fatalf("observation after older claude probe = %+v, want newer key %s", items, wantKey)
		}
		snap := d.QuotaSnapshot()
		if len(snap) != 1 || snap[0].ID != "claude-newer-acct" || len(snap[0].Limits.Windows) != 1 || snap[0].Limits.Windows[0].UsedPercent != 42 {
			t.Fatalf("quota snapshot after older claude probe = %+v, want claude-newer-acct at 42%%", snap)
		}
		if snap[0].AuthCheck == nil || !snap[0].AuthCheck.OK || snap[0].AuthCheck.CheckedAt != agent.ISOTime(newerAt) {
			t.Fatalf("authCheck after older claude probe = %+v, want ok:true at %s", snap[0].AuthCheck, agent.ISOTime(newerAt))
		}
	})

	t.Run("codex default projection ignores older attempt across rotated home", func(t *testing.T) {
		t.Parallel()
		q := &quotaState{}
		d := &Daemon{quota: q}

		q.recordCodexSlotAttempt("/codex-home-new", "codex-newer-acct", "max", live(newerAt, 33), nil, newerAt, true)
		q.recordCodexSlotAttempt("/codex-home-old", "codex-older-acct", "pro", live(olderAt, 88), nil, olderAt, true)

		wantKey := observation.SubscriptionLoginItemKey(observation.ProviderOpenAIChatGPT, "codex-newer-acct", "")
		items := decodeObservationReportItems(t, d.ObservationReport())
		if len(items) != 1 || items[0]["identity"] != "account" || items[0]["itemKey"] != wantKey {
			t.Fatalf("observation after older codex probe = %+v, want newer key %s", items, wantKey)
		}
		snap := d.QuotaSnapshot()
		if len(snap) != 1 || snap[0].ID != "codex-newer-acct" || snap[0].Plan != "max" || len(snap[0].Limits.Windows) != 1 || snap[0].Limits.Windows[0].UsedPercent != 33 {
			t.Fatalf("quota snapshot after older codex probe = %+v, want codex-newer-acct/max at 33%%", snap)
		}
		if snap[0].AuthCheck == nil || !snap[0].AuthCheck.OK || snap[0].AuthCheck.CheckedAt != agent.ISOTime(newerAt) {
			t.Fatalf("authCheck after older codex probe = %+v, want ok:true at %s", snap[0].AuthCheck, agent.ISOTime(newerAt))
		}
	})
}

// TestSubscriptionLoginItemKey_ClaudePartialIdentitySkippedNeverHostScoped
// proves that when Claude completes a probe without a full-identity account ID
// (e.g., partial auth status missing orgId or email), the daemon skips
// emitting the subscription-login observation rather than minting a partial or
// host-scoped key, then emits the stable account key once full identity lands
// and preserves that established key across later transient partial responses.
func TestSubscriptionLoginItemKey_ClaudePartialIdentitySkippedNeverHostScoped(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	live := func(at time.Time, used float64) agent.UsageLimits {
		return agent.MakeUsageLimits(agent.ISOTime(at), []agent.UsageWindow{
			{ID: "five_hour", Kind: agent.UsageWindowSession, UsedPercent: used},
		})
	}

	t.Run("completed claude probe with empty accountID skips observation via both probe paths", func(t *testing.T) {
		t.Parallel()
		// Direct noteClaudeProbe path (sets q.claudeAuth != nil with q.claudeID == "").
		qNote := &quotaState{}
		dNote := &Daemon{quota: qNote}
		qNote.noteClaudeProbe("", live(t0, 20), t0)
		if report := dNote.ObservationReport(); report != nil {
			t.Fatalf("noteClaudeProbe with empty accountID emitted %+v, want nil (skip observation)", decodeObservationReportItems(t, report))
		}

		// Slot attempt path (cold default slot with empty accountID).
		qSlot := &quotaState{}
		dSlot := &Daemon{quota: qSlot}
		qSlot.recordClaudeSlotAttempt("/default", "", live(t0, 20), t0, true)
		if report := dSlot.ObservationReport(); report != nil {
			t.Fatalf("recordClaudeSlotAttempt with empty accountID emitted %+v, want nil (skip observation)", decodeObservationReportItems(t, report))
		}

		// Direct subscriptionLoginReport path with AuthCheck ok=true or ok=false.
		yes, no := true, false
		for name, okPtr := range map[string]*bool{"ready": &yes, "refused": &no, "unknown": nil} {
			report, err := subscriptionLoginReport([]quotaSlot{{accounts: []agent.UsageAccount{quotaAccount("claude", "", okPtr, 20)}}}, t0)
			if err != nil {
				t.Fatalf("%s: subscriptionLoginReport err = %v", name, err)
			}
			if report != nil {
				t.Fatalf("%s: claude without accountID emitted %+v, want nil (no host-scoped fallback)", name, decodeObservationReportItems(t, report))
			}
		}

		// Once full identity (orgId + email) arrives, emit the stable account key.
		t1 := t0.Add(5 * time.Minute)
		qNote.noteClaudeProbe("claude-full-identity", live(t1, 30), t1)
		wantKey := observation.StableSubscriptionLoginItemKey(observation.ProviderAnthropicClaude, "claude-full-identity", "")
		if !observation.IsStableItemKey(wantKey) {
			t.Fatalf("wantKey = %q, want %s prefix", wantKey, observation.StableItemKeyPrefix)
		}
		items1 := decodeObservationReportItems(t, dNote.ObservationReport())
		if len(items1) != 1 || items1[0]["identity"] != "account" || items1[0]["itemKey"] != wantKey {
			t.Fatalf("after full identity probe = %+v, want single account item %s", items1, wantKey)
		}

		// A subsequent transient partial response (accountID == "") preserves
		// the established full-identity key with zero churn.
		t2 := t1.Add(5 * time.Minute)
		qNote.noteClaudeProbe("", live(t2, 40), t2)
		items2 := decodeObservationReportItems(t, dNote.ObservationReport())
		if len(items2) != 1 || items2[0]["identity"] != "account" || items2[0]["itemKey"] != wantKey {
			t.Fatalf("after transient partial status = %+v, want preserved account item %s", items2, wantKey)
		}
	})
}
