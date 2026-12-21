// Package authority is a disabled-by-default local executor admission foundation.
// The public identity arguments are trusted adapter inputs, not transport claims.
package authority

import "errors"

type Policy struct {
	Owner, Executor, Subject string
	Version                  uint64
	Rights                   []string
}

type Fence struct {
	Owner, Executor, Coordinator string
	Epoch                        uint64
}

type Attempt struct {
	Owner, Executor, Subject, Coordinator, Right string
	Epoch                                        uint64
	// Set only after verifying the second signature, never decoded from a request.
	rosterAuthenticated bool
}

type Pins struct {
	Owner, Executor    string
	OwnerKeyID         string
	CoordinatorBinding string
	Coordinators       []string
}

var ErrDisabled = errors.New("owner policy and coordinator fence foundation disabled")
var ErrDenied = errors.New("authority admission denied")
var ErrConflict = errors.New("authority version conflict")
var ErrStale = errors.New("stale authority version")
