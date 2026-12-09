// Package resourcewire is the narrow Hub-to-executor resource stream contract.
package resourcewire

import "encoding/json"

type Request struct {
	Target, Ref, Scope, Instance, PrincipalRef, Correlation string
	ResourceURIs                                            []string
	ResourceListChanged                                     bool
	Metadata                                                map[string]any
}

type Frame struct {
	Kind, Correlation string
	UpstreamID        int64
	Data              json.RawMessage
}

type Error struct{ Code string }

func (e *Error) Error() string { return "managed resource stream: " + e.Code }

const (
	Unsupported = "unsupported"
	Offline     = "offline"
	Auth        = "auth"
	Gap         = "gap"
)
