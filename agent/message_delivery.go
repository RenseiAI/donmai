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

// MessageDeliveryNotice is the notice that reports an accepted message's
// outcome to its sender.
func MessageDeliveryNotice(outcome MessageDeliveryOutcome, reason, deliveryID string) NoticeEvent {
	text := fmt.Sprintf("a message for this session was not delivered (%s)", reason)
	if outcome == MessageDeliveryUnknown {
		text = fmt.Sprintf("a message for this session reached the agent but was not confirmed (%s); the agent may have run it, and it is not sent again", reason)
	}
	return NoticeEvent{
		Severity: NoticeWarning,
		Code:     MessageDeliveryNoticeCode,
		Text:     text,
		Raw:      map[string]string{"outcome": string(outcome), "reason": reason, "deliveryId": deliveryID},
	}
}
