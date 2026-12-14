package daemon

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/observation"
	providercodex "github.com/RenseiAI/donmai/provider/harness/codex"
)

// quotaSlot is the quota state of one config home a harness reads its
// login from. configHome "" is the harness's default home. timedOut
// marks a scan whose probe for this slot overran: only that slot reports
// readiness unknown with a scan_timeout reason.
type quotaSlot struct {
	configHome     string
	accounts       []agent.UsageAccount
	accessPrograms []observation.AccessProgram
	timedOut       bool
	// antigravity marks the Antigravity login's own slot. It is the
	// default config home too, but a scan times it out on its own, so a
	// hung program never downgrades the other harnesses' items.
	antigravity bool
}

// subscriptionProviders maps a quota harness onto the subscription
// provider that issues its login.
var subscriptionProviders = map[string]string{
	agent.UsageHarnessCodex:  observation.ProviderOpenAIChatGPT,
	agent.UsageHarnessClaude: observation.ProviderAnthropicClaude,
	agent.UsageHarnessMuse:   observation.ProviderMuse,
	// Antigravity: the program's usage read reports no plan, so the item
	// carries the provider without a plan or definition.
	agent.UsageHarnessAntigravity: observation.ProviderGoogleAntigravity,
}

// observationSlots snapshots every quota slot exactly once under the quota
// mutex: the default accounts plus the default Codex evidence stored with
// that default projection (its public config home is empty), each
// declared extra joined by canonical home, and last the Antigravity login's
// own slot when a read found the program. Groups ride alongside quota so a
// scan, a cached read and the heartbeat never observe a torn pairing.
func (d *Daemon) observationSlots() []quotaSlot {
	if d == nil || d.quota == nil {
		return nil
	}
	var extras []string
	if cfg := d.Config(); cfg != nil {
		extras = cfg.QuotaProbeHomes[agent.UsageHarnessCodex]
	}
	plan := buildCodexScanPlan(extras)
	q := d.quota
	q.mu.Lock()
	defer q.mu.Unlock()
	var antigravity []quotaSlot
	if account, ok := q.antigravity.account(); ok {
		antigravity = []quotaSlot{{accounts: []agent.UsageAccount{account}, antigravity: true}}
	}
	var accounts []agent.UsageAccount
	// Codex waits for a probe to establish identity or a probe verdict before
	// emitting a subscription-login item (pre-probe turn updates carry no
	// account ID). Claude requires an established full-identity account ID
	// (both orgId and email from auth status) and never falls back to a
	// host-scoped key, so an unidentified or partial-identity Claude login is
	// skipped rather than emitting a churning or colliding key.
	if q.codex != nil && q.codex.Unavailable == nil && (q.codexID != "" || q.codexAuth != nil) {
		accounts = append(accounts, agent.UsageAccount{
			ID: q.codexID, Provider: agent.UsageHarnessCodex, Plan: q.codexPlan,
			LimitID: providercodex.CodexMainLimitID, Limits: copyUsageLimits(q.codex), AuthCheck: copyAuthCheck(q.codexAuth),
		})
	}
	if q.claude != nil && q.claude.Unavailable == nil && q.claudeID != "" {
		accounts = append(accounts, agent.UsageAccount{
			ID: q.claudeID, Provider: agent.UsageHarnessClaude,
			Limits: copyUsageLimits(q.claude), AuthCheck: copyAuthCheck(q.claudeAuth),
		})
	}
	if q.muse != nil && q.muse.Unavailable == nil {
		accounts = append(accounts, agent.UsageAccount{
			ID: q.museID, Provider: agent.UsageHarnessMuse,
			Limits: copyUsageLimits(q.muse), AuthCheck: copyAuthCheck(q.museAuth),
		})
	}
	// The default programs ride with the default quota projection recorded
	// in the same critical section, never with the current default plan key:
	// repointing the default home onto an already-probed extra must not mix
	// the previous default identity and quota with the extra's groups.
	defPrograms := copyAccessPrograms(q.codexPrograms)
	slots := []quotaSlot{{accounts: accounts, accessPrograms: defPrograms}}
	if len(plan) <= 1 {
		return append(slots, antigravity...)
	}
	for _, slot := range plan[1:] {
		if att, ok := q.codexAttempts[slot.key]; ok {
			slots = append(slots, quotaSlot{
				configHome: slot.key,
				accounts: []agent.UsageAccount{{
					ID: att.accountID, Provider: agent.UsageHarnessCodex, Plan: att.plan,
					LimitID: providercodex.CodexMainLimitID, Limits: copyUsageLimits(&att.limits), AuthCheck: copyAuthCheck(att.auth),
				}},
				accessPrograms: copyAccessPrograms(att.programs),
			})
			continue
		}
		slots = append(slots, quotaSlot{
			configHome: slot.key,
			accounts:   []agent.UsageAccount{{Provider: agent.UsageHarnessCodex}},
		})
	}
	return append(slots, antigravity...)
}

// ObservationReport composes the heartbeat observations field: a full
// subscription-login report over every quota slot. Nil when the daemon
// has no quota state, mirroring the quota key; nil also when an item
// fails to encode, since a partial full report would mark items gone.
func (d *Daemon) ObservationReport() *observation.Report {
	if d == nil {
		return nil
	}
	slots := d.observationSlots()
	report, err := subscriptionLoginReport(slots, time.Now())
	if err != nil {
		slog.Warn("daemon: subscription-login observations omitted", "err", err)
		return nil
	}
	return report
}

// subscriptionLoginReport builds one item per (harness, slot). It returns
// nil, nil when no slot holds quota state. Each slot carries its own
// timeout: only unfinished slots report readiness unknown with a
// scan_timeout reason, so a blocked extra never downgrades siblings.
func subscriptionLoginReport(slots []quotaSlot, now time.Time) (*observation.Report, error) {
	var items []observation.Item
	for _, slot := range slots {
		for _, account := range slot.accounts {
			if omitAccountScoped(slot, account) {
				continue
			}
			var programs []observation.AccessProgram
			if account.Provider == agent.UsageHarnessCodex && !slot.timedOut {
				programs = slot.accessPrograms
			}
			item, err := subscriptionLoginItem(slot.configHome, account, programs, now, slot.timedOut)
			if errors.Is(err, observation.ErrWindowID) && account.Provider == agent.UsageHarnessAntigravity {
				// The program names its own usage buckets. A bucket name
				// the encoder refuses as a window id drops the windows,
				// never the item or the rest of the report; any other
				// encoding error stays an error.
				account.Limits.Windows = nil
				account.Limits.Evidence = nil
				item, err = subscriptionLoginItem(slot.configHome, account, programs, now, slot.timedOut)
			}
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
	}
	if len(items) == 0 {
		return nil, nil
	}
	report, err := observation.NewReport(now, true, []string{observation.KindSubscriptionLogin}, items)
	if err != nil {
		return nil, fmt.Errorf("subscription-login report: %w", err)
	}
	return report, nil
}

// omitAccountScoped reports whether an account-scoped harness entry lacks
// the identity required to emit a stable subscription-login item:
//   - Claude always requires a non-empty full-identity account ID (derived
//     from both orgId and email); an unidentified or partial-identity Claude
//     login is skipped rather than falling back to host-scoped.
//   - Codex omits unprobed default-slot entries (no account ID and no probe
//     verdict), while preserving declared extra-slot timeouts and post-probe
//     host-scoped fallback for older app-server builds without accountId.
func omitAccountScoped(slot quotaSlot, account agent.UsageAccount) bool {
	switch account.Provider {
	case agent.UsageHarnessClaude:
		return account.ID == ""
	case agent.UsageHarnessCodex:
		if slot.configHome != "" || slot.timedOut {
			return false
		}
		return account.ID == "" && account.AuthCheck == nil
	default:
		return false
	}
}

// subscriptionLoginItem maps one quota account onto a subscription-login
// item. A probed account id keys the item by account; otherwise, and for
// muse, whose fixed id names a host session rather than an account, the
// item is host-scoped. The raw id never leaves this function unhashed.
func subscriptionLoginItem(configHome string, account agent.UsageAccount, programs []observation.AccessProgram, now time.Time, timedOut bool) (observation.Item, error) {
	harness := account.Provider
	provider := subscriptionProviders[harness]
	slot := observation.SlotFor(harness, configHome)
	header := observation.Header{
		Slot:      slot,
		Identity:  observation.IdentityHostScoped,
		ItemKey:   observation.HostScopedItemKey(observation.KindSubscriptionLogin, harness, slot),
		Readiness: observation.Readiness{State: observation.ReadinessUnknown, CheckedAt: now.UTC().Format(time.RFC3339)},
	}
	if account.ID != "" && harness != agent.UsageHarnessMuse {
		header.Identity = observation.IdentityAccount
		if harness == agent.UsageHarnessClaude {
			header.ItemKey = observation.StableSubscriptionLoginItemKey(provider, account.ID, "")
		} else {
			header.ItemKey = observation.SubscriptionLoginItemKey(provider, account.ID, "")
		}
	}
	if check := account.AuthCheck; check != nil {
		header.Readiness = observation.Readiness{State: observation.ReadinessReady, CheckedAt: check.CheckedAt}
		if !check.OK {
			header.Readiness.State = observation.ReadinessUnavailable
			header.Readiness.Reasons = []string{"login_refused"}
		}
	}
	if timedOut {
		header.Readiness = observation.Readiness{
			State: observation.ReadinessUnknown, Reasons: []string{"scan_timeout"}, CheckedAt: now.UTC().Format(time.RFC3339),
		}
	}
	plan := strings.ToLower(account.Plan)
	if plan != "" {
		header.Definition = provider + ":" + plan
	}
	attrs := observation.SubscriptionLogin{
		Harness: harness, Provider: provider, Plan: plan,
		Billing: observation.Billing{Mode: observation.BillingUnknown},
	}
	if harness == agent.UsageHarnessCodex && len(programs) > 0 {
		attrs.AccessPrograms = copyAccessPrograms(programs)
	}
	if len(account.Limits.Windows) > 0 {
		attrs.Allowances, attrs.Billing.Mode = subscriptionLoginAllowances(harness, account.LimitID, account.Limits, attrs.Billing.Mode)
	}
	item, err := observation.Encode(header, attrs)
	if err != nil {
		return observation.Item{}, fmt.Errorf("subscription-login %s item: %w", harness, err)
	}
	return item, nil
}

// subscriptionLoginAllowances groups quota windows into observation allowances.
// Antigravity reports distinct quota pools (for example Gemini Models and
// third-party models) in Limits.Evidence; each pool becomes its own allowance
// rather than collapsing separate pools together. Other harnesses keep one
// allowance keyed by LimitID or harness.
func subscriptionLoginAllowances(harness, limitID string, limits agent.UsageLimits, billingMode string) ([]observation.Allowance, string) {
	defaultID := limitID
	if defaultID == "" {
		defaultID = harness
	}
	toWindow := func(w agent.UsageWindow) observation.Window {
		out := observation.Window{ID: w.ID, Kind: string(w.Kind), Used: w.UsedPercent, ResetsAt: w.ResetsAt}
		if w.WindowDurationMins != nil && *w.WindowDurationMins > 0 {
			d := *w.WindowDurationMins
			out.WindowDurationMins = &d
		}
		if w.UsedPercent < 100 {
			billingMode = observation.BillingAllowance
		}
		return out
	}
	if harness == agent.UsageHarnessAntigravity && len(limits.Evidence) > 0 {
		poolByWindow := make(map[string]string, len(limits.Evidence))
		var order []string
		seen := make(map[string]bool)
		for _, ev := range limits.Evidence {
			if ev.Window == "" || ev.Allowance == "" {
				continue
			}
			poolByWindow[ev.Window] = ev.Allowance
			if !seen[ev.Allowance] {
				seen[ev.Allowance] = true
				order = append(order, ev.Allowance)
			}
		}
		if len(poolByWindow) > 0 {
			grouped := make(map[string][]observation.Window, len(order))
			for _, w := range limits.Windows {
				pool := poolByWindow[w.ID]
				if pool == "" {
					pool = defaultID
					if !seen[pool] {
						seen[pool] = true
						order = append(order, pool)
					}
				}
				grouped[pool] = append(grouped[pool], toWindow(w))
			}
			allowances := make([]observation.Allowance, 0, len(order))
			for _, pool := range order {
				if ws := grouped[pool]; len(ws) > 0 {
					allowances = append(allowances, observation.Allowance{ID: pool, Unit: observation.UnitPercent, Windows: ws})
				}
			}
			return allowances, billingMode
		}
	}
	allowance := observation.Allowance{ID: defaultID, Unit: observation.UnitPercent, Windows: make([]observation.Window, 0, len(limits.Windows))}
	for _, w := range limits.Windows {
		allowance.Windows = append(allowance.Windows, toWindow(w))
	}
	return []observation.Allowance{allowance}, billingMode
}
