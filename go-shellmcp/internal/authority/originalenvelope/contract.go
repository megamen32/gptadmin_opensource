// Package originalenvelope specifies a closed local verifier for an internal
// versioned BezAuthority v0.6 draft. It is not a wire or execution API.
package originalenvelope

import (
	"errors"
	"time"
)

var ErrDenied = errors.New("original envelope did not meet local authority")

type PublicKey [32]byte

type Permission struct {
	Tool, Action string
}
type Rights struct {
	Domain, Executor string
	Subject          PublicKey
	Version          uint64
	Allow            []Permission
	EffectClasses    []string
	NotAfter         *time.Time
}
type SignedRights struct {
	Record    Rights
	Signature []byte
}
type Operation struct {
	Domain, Executor string
	Subject          PublicKey
	ID               [16]byte
	ClientSequence   uint64
	Tool, Action     string
	Arguments        []byte
	CommandHash      [32]byte
}
type SignedOperation struct {
	Record    Operation
	Signature []byte
}
type Envelope struct {
	Rights    SignedRights
	Operation SignedOperation
}
type InstalledRights struct {
	SignedRights
	CurrentVersion uint64
	Conflict       bool
}
type Anchor struct {
	Domain, Executor string
	Owner            PublicKey
}
type Expected struct {
	Subject        PublicKey
	ID             [16]byte
	ClientSequence uint64
	// Trusted installed registration, not a client-declared effect class.
	Tool, Action, EffectClass string
	Ordered                   bool
	// Exact canonical argument bytes supplied by the known calling codec.
	Arguments []byte
}
type Verified struct {
	ID             [16]byte
	ClientSequence uint64
	CommandHash    [32]byte
	RightsVersion  uint64
}
