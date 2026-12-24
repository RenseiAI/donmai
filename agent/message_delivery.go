package agent

import "fmt"

// MessageDeliveryNoticeCode is the NoticeEvent.Code with which a runner
// reports a message for a running session that it accepted but could not
// confirm as delivered. Raw carries the outcome, its reason and the
// message's delivery id (and, for a session refused a wake by a typed
// capability denial, the denial code and channel); it never carries the
// message's text.
const MessageDeliveryNoticeCode = "message_delivery"

// MessageDeliveryOutcome names what became of an accepted message.
type MessageDeliveryOutcome string

const (
	// MessageNotDelivered means the message never reached the agent (see
	// ErrNoTurnRunning) and the session could not be woken with it.
	MessageNotDelivered MessageDeliveryOutcome = "not_delivered"

	// MessageDeliveryUnknown means the message reached the agent and was not
	// confirmed (see ErrDeliveryUnknown). The agent may have run it; it is
	// not delivered again.
	MessageDeliveryUnknown MessageDeliveryOutcome = "delivery_unknown"

	// MessageDelivered means a turn with the message runs. Only the record of
	// that turn carries it (UserTurnNoticeCode); a delivered message gets no
	// message-delivery notice.
	MessageDelivered MessageDeliveryOutcome = "delivered"
)

// The fixed phrases a message-delivery notice's text begins with, one per
// outcome, followed by ": " and the reason. A client may match a notice's
// text on its prefix to tell the outcomes apart: the phrases are stable,
// plain lowercase ASCII, and neither contains the other. The activity
// wire also carries the notice's code as noticeCode and its raw data, the
// keys WireNoticeKeys lists for MessageDeliveryNoticeCode, as noticeData,
// so a client that reads those can tell which message (deliveryId) had
// which outcome without matching the text. A message not delivered may be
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

// MessageDeliveryDeniedNotice is the not-delivered notice for an idle
// session that could not be woken because the program lacks a capability
// the wake needs: MessageDeliveryNotice's, whose raw data also carries
// denial (the typed denial code) and channel (the denied channel).
func MessageDeliveryDeniedNotice(reason, deliveryID, denial, channel string) NoticeEvent {
	n := MessageDeliveryNotice(MessageNotDelivered, reason, deliveryID)
	if raw, ok := n.Raw.(map[string]string); ok {
		raw["denial"], raw["channel"] = denial, channel
	}
	return n
}
