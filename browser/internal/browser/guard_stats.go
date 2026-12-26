package browser

// NavigationsBlocked counts the document navigations the guard refused before
// loading since the client was created (evidence for the bench, read-only).
func (c *Client) NavigationsBlocked() int64 { return c.guard.blocked.Load() }
