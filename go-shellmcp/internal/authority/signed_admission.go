package authority

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"
)

const ownerPolicyDomain = "gptadmin:owner-policy:v1"
const ownerFenceDomain = "gptadmin:coordinator-fence:v1"

type ExplicitTrust struct {
	Owner, Executor    string
	OwnerPublicKey     ed25519.PublicKey
	CoordinatorBinding string
	Coordinators       []string
}
type SignedPolicy struct {
	Record    Policy
	Signature []byte
}
type SignedFence struct {
	Record    Fence
	Signature []byte
}
type Admission struct {
	local *localStore
	key   ed25519.PublicKey
	// Access only under the local authority lock. Never persist wall-clock deadlines.
	contact coordinatorContact
}

// OpenSigned is an opt-in private local adapter. Its trust and IDs must come
// from approved process configuration, not from caller headers or records.
// The explicit anchor forms part of the durable identity. Replacing it using
// this API is rejected even when opening the same owner name.
func OpenSigned(dir string, trust ExplicitTrust, enabled bool) (*Admission, error) {
	if !enabled {
		return nil, ErrDisabled
	}
	if len(trust.OwnerPublicKey) != ed25519.PublicKeySize {
		return nil, ErrDenied
	}
	key := slices.Clone(trust.OwnerPublicKey)
	pins := Pins{Owner: trust.Owner, Executor: trust.Executor, OwnerKeyID: hex.EncodeToString(key), CoordinatorBinding: trust.CoordinatorBinding, Coordinators: trust.Coordinators}
	local, err := openLocal(dir, pins, enabled)
	if err != nil {
		return nil, err
	}
	a := &Admission{local: local, key: key}
	err = local.withState(func(s state) error {
		a.contact = coordinatorContact{s.Fence.Epoch, time.Now()}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}

type policyEnvelope struct {
	Domain string
	Record Policy
}
type fenceEnvelope struct {
	Domain string
	Record Fence
}

func canonicalSignedPolicy(p Policy) (Policy, error) {
	rights, valid := canonicalIDs(p.Rights, maxRights)
	if !valid || !validID(p.Owner) || !validID(p.Executor) || !validID(p.Subject) || p.Version == 0 {
		return Policy{}, ErrDenied
	}
	// A full empty grant is canonical regardless of nil vs allocated slice.
	if len(rights) == 0 {
		rights = []string{}
	}
	p.Rights = rights
	return p, nil
}

// PolicySigningBytes is a deterministic structured encoding for Ed25519.
// No key material or trust source is supplied by the signed record.
func PolicySigningBytes(p Policy) ([]byte, error) {
	p, err := canonicalSignedPolicy(p)
	if err != nil {
		return nil, err
	}
	return json.Marshal(policyEnvelope{Domain: ownerPolicyDomain, Record: p})
}

func FenceSigningBytes(f Fence) ([]byte, error) {
	if !validID(f.Owner) || !validID(f.Executor) || !validID(f.Coordinator) || f.Epoch == 0 {
		return nil, ErrDenied
	}
	return json.Marshal(fenceEnvelope{Domain: ownerFenceDomain, Record: f})
}

func (a *Admission) ApplyPolicy(p SignedPolicy) error {
	record, err := canonicalSignedPolicy(p.Record)
	if err != nil {
		return ErrDenied
	}
	wire, err := json.Marshal(policyEnvelope{Domain: ownerPolicyDomain, Record: record})
	if err != nil || !a.ready() || !ed25519.Verify(a.key, wire, p.Signature) {
		return ErrDenied
	}
	return a.local.applyPolicy(a.local.pins.Owner, record)
}

func (a *Admission) ApplyFence(f SignedFence) error {
	wire, err := FenceSigningBytes(f.Record)
	if err != nil || !a.ready() || !ed25519.Verify(a.key, wire, f.Signature) {
		return ErrDenied
	}
	return a.local.applyFence(a.local.pins.Owner, f.Record)
}

// Admit intersects the existing authorizer with the signed local owner
// policy and coordinator fence. authenticatedCoordinator is taken only from
// the authenticated transport. Callbacks run under the local authority lock:
// existingAuthorize must check this exact request without broadening it, and
// reserve must journal it, not start a child or wait for network operations.
// No rights are supplied to either callback. This is not a peer entry point.
func (a *Admission) Admit(authenticatedCoordinator string, request Attempt, existingAuthorize, reserve func(Attempt) error) error {
	if !a.ready() || existingAuthorize == nil || reserve == nil {
		return ErrDenied
	}
	return a.local.admit(authenticatedCoordinator, request, func() error {
		if err := existingAuthorize(request); err != nil {
			return err
		}
		return reserve(request)
	})
}

func (a *Admission) ready() bool {
	return a != nil && a.local != nil && len(a.key) == ed25519.PublicKeySize
}
