package acp

// SetAfterAbandonHook installs a function that call runs between
// abandoning a request and acting on the abandonment, so tests can land an
// answer in that window. Set it before the client is used.
func SetAfterAbandonHook(c *Client, f func()) { c.testAfterAbandon = f }

// SetAfterTurnAnswerHook installs a function that Prompt runs after the
// turn's answer has been read and before the turn is released, so tests
// can steer in that window. Set it before the client is used.
func SetAfterTurnAnswerHook(c *Client, f func()) { c.testAfterTurnAnswer = f }

// SetAfterSteerAdmittedHook installs a function that Steer runs after its
// first admission check and before it rechecks under the lock, so tests can
// answer the turn in that window. Set it before the client is used.
func SetAfterSteerAdmittedHook(c *Client, f func()) { c.testAfterSteerAdmitted = f }

// SetBeforeTurnWriteHook installs a function that Prompt runs after the turn
// is registered and before its session/prompt is written, so tests can
// steer while the turn's own request is not on the wire yet. Set it before
// the client is used.
func SetBeforeTurnWriteHook(c *Client, f func()) { c.testBeforeTurnWrite = f }
