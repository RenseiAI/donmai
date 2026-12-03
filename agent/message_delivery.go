package agent

import "fmt"

// MessageDeliveryNoticeCode is the NoticeEvent.Code with which a runner
// reports a message for a running session that it accepted but could not
// confirm as delivered. Raw carries the outcome, its reason and the
// message's delivery id; it never carries the message's text.
const MessageDeliveryNoticeCode = "message_delivery"

// MessageDeliveryOutcome names what became of an accepted message that was
// not confirmed as delivered.
type MessageDeliveryOutcome string

const (
	// MessageNotDelivered means the message never reached the agent (see
	// ErrNoTurnRunning) and the session could not be woken with it.
	MessageNotDelivered MessageDeliveryOutcome = "not_delivered"

	// MessageDeliveryUnknown means the message reached the agent and was not
	// confirmed (see ErrDeliveryUnknown). The agent may have run it; it is
	// not delivered again.
	MessageDeliveryUnknown MessageDeliveryOutcome = "delivery_unknown"
)

// The fixed phrases a message-delivery notice's text begins with, one per
// outcome, followed by ": " and the reason. A client may match a notice's
// text on its prefix to tell the outcomes apart: the phrases are stable,
// plain lowercase ASCII, and neither contains the other. Match on them
// because the activity wire carries a notice's text and severity only:
// its Code (MessageDeliveryNoticeCode) and Raw (outcome, reason and
// delivery id) are not carried there today. A message not delivered may be
// sent again; a message whose delivery is unknown must not be.
const (
	MessageNotDeliveredPhrase    = "message not delivered"
	MessageDeliveryUnknownPhrase = "message delivery unknown"
)

// MessageDeliveryNotice is the notice that reports an accepted message's
// outcome to its sender. Its text begins with the outcome's phrase
// (MessageNotDeliveredPhrase or MessageDeliveryUnknownPhrase) and never
// carries the message's own text.
func MessageDeliveryNotice(outcome MessageDeliveryOutcome, reason, deliveryID string) NoticeEvent {
	text := fmt.Sprintf("%s: %s; the message never reached the agent", MessageNotDeliveredPhrase, reason)
	if outcome == MessageDeliveryUnknown {
		text = fmt.Sprintf("%s: %s; the message reached the agent but was not confirmed, the agent may have run it, and it is not sent again",
			MessageDeliveryUnknownPhrase, reason)
	}
	return NoticeEvent{
		Severity: NoticeWarning,
		Code:     MessageDeliveryNoticeCode,
		Text:     text,
		Raw:      map[string]string{"outcome": string(outcome), "reason": reason, "deliveryId": deliveryID},
	}
}
