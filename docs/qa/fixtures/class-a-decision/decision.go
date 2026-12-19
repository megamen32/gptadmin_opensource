// Package classaroute is a QA-only model of the pre-leader routing decision.
// It performs no authentication, authorization, registry reads or dispatch.
package classaroute

type Scope uint8

const (
	ScopeUnknown Scope = iota
	ScopeA
	ScopeB
	ScopeC
)

type ExistingAuth uint8

const (
	AuthUnknown ExistingAuth = iota
	ExistingAllow
	ExistingDeny
)

type Decision uint8

const (
	NormalAuthority Decision = iota
	Deny
	Local
)

// Exact is the resolved resource, target, tool, action and canonical argument
// bytes from the existing trusted request parser. It is not raw wire metadata.
type Exact struct {
	Resource, Target, Tool, Action, Schema, CanonicalArgs string
}

// LocalRegistration is a value read from a trusted local resource registry.
// No such pre-leader registry reader is provided by this package.
type LocalRegistration struct {
	Exact            Exact
	Scope            Scope
	Fresh, Enabled   bool
	ExecutorCount    int
	PhysicalExecutor string
}

// Select narrows already-granted authority: it never turns unavailable auth
// into an allow, or interprets a bearer as any independently required grant.
func Select(auth ExistingAuth, request Exact, registration LocalRegistration, localPhysicalExecutor string) Decision {
	if auth != ExistingAllow {
		return Deny
	}
	if !registration.Fresh || !registration.Enabled || registration.Scope != ScopeA ||
		registration.ExecutorCount != 1 || registration.PhysicalExecutor == "" ||
		registration.PhysicalExecutor != localPhysicalExecutor || request != registration.Exact ||
		request.Resource == "" || request.Target == "" || request.Tool == "" ||
		request.Action == "" || request.Schema == "" || request.CanonicalArgs == "" {
		return NormalAuthority
	}
	return Local
}
