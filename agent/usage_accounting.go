package agent

import "encoding/json"

// SystemSubtypeUsageAccounting is the SystemEvent subtype an adapter emits
// once per session, just before its terminal ResultEvent, saying which of
// the session's usage figures the harness itself reported. Message is the
// session's UsageAccounting as JSON. A figure marked UsageNotReported is
// absent from the terminal event (nil, never zero) and nothing stands in
// for it: no count or price is estimated. Consumers show "not reported".
const SystemSubtypeUsageAccounting = "usage_accounting"

// Usage accounting states.
const (
	UsageReported    = "reported"
	UsageNotReported = "not reported"
)

// UsageAccounting says, for one session, whether its token counts and its
// cost came from what the harness reported. Each field is UsageReported
// or UsageNotReported.
type UsageAccounting struct {
	Tokens string `json:"tokens"`
	Cost   string `json:"cost"`
}

// NewUsageAccounting builds the record from whether the harness reported
// token counts and a cost for the session.
func NewUsageAccounting(countsReported, costReported bool) UsageAccounting {
	state := func(reported bool) string {
		if reported {
			return UsageReported
		}
		return UsageNotReported
	}
	return UsageAccounting{Tokens: state(countsReported), Cost: state(costReported)}
}

// Event builds the SystemSubtypeUsageAccounting event for the record.
func (u UsageAccounting) Event() SystemEvent {
	b, _ := json.Marshal(u) // two string fields: cannot fail
	return SystemEvent{Subtype: SystemSubtypeUsageAccounting, Message: string(b)}
}
