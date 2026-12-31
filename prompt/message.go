package prompt

import "strings"

// EndsWithMessage reports whether text puts message last, on lines of its
// own. That is where a briefing carries the new message. The same words
// elsewhere, or inside a longer line, are not the message.
func EndsWithMessage(text, message string) bool {
	text, message = strings.TrimSpace(text), strings.TrimSpace(message)
	return message != "" && (text == message || strings.HasSuffix(text, "\n"+message))
}
