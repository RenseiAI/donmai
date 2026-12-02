package acp

// SetAfterAbandonHook installs a function that call runs between
// abandoning a request and acting on the abandonment, so tests can land an
// answer in that window. Set it before the client is used.
func SetAfterAbandonHook(c *Client, f func()) { c.testAfterAbandon = f }
