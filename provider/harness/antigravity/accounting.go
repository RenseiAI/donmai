package antigravity

import (
	"math"
	"strings"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// costMeter keeps what the program reports about the session's cost, and
// only that. The protocol version this adapter speaks carries no usage
// counts: its only usage report is usage_update, the context window and an
// optional cumulative cost. So usage counts are never reported, and the
// cost is the root session's latest cumulative cost when the program sends
// one in US dollars. A root session's cost already includes its
// sub-agents', so a child session's cost is never added. Nothing is
// estimated: a missing, non-dollar or invalid cost leaves the cost not
// reported. A cost object without an amount (acp.UsageUpdate.CostMalformed)
// is invalid, never a zero; a later invalid report replaces an earlier one.
type costMeter struct {
	usd       *float64
	malformed int
}

// observe takes one usage_update of the root session.
func (c *costMeter) observe(u *acp.UsageUpdate) {
	if u == nil {
		return
	}
	if u.CostMalformed {
		c.malformed++
		c.usd = nil
		return
	}
	if u.Cost == nil {
		return
	}
	amount := u.Cost.Amount
	if !strings.EqualFold(u.Cost.Currency, "USD") || math.IsNaN(amount) || math.IsInf(amount, 0) || amount < 0 {
		// A later report in another currency replaces the earlier one;
		// it is not converted, so the cost is no longer reported.
		c.usd = nil
		return
	}
	c.usd = &amount
}

// apply sets the terminal event's observed cost and returns the session's
// usage accounting record.
func (c *costMeter) apply(terminal *agent.ResultEvent) agent.UsageAccounting {
	if c.usd != nil {
		v := *c.usd
		terminal.ObservedCostUsd = &v
	}
	return agent.NewUsageAccounting(false, c.usd != nil)
}
