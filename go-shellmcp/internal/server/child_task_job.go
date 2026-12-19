package server

// The queue dispatch supplies this marker after admitting the owner-bound
// Job. It is not accepted from MCP metadata or request arguments.
type childTaskJobKey struct{}
