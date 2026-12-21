package authority

import "crypto/ed25519"

// OrderedFileReplaceRight is the local grant for an explicitly ordered,
// transactional expected-value replacement. It is not inferred from a tool
// declaration or from ordinary addressed file permissions.
const OrderedFileReplaceRight = "file.replace.ordered"

// CommitOrderedFile rechecks the exact already-admitted replacement under the
// durable policy and coordinator fence, serializing the check with the bounded
// local commit. The authority owner, authenticated coordinator, and selection
// of the ordered route must come from the trusted adapter, not tool arguments.
// The adapter's existingAuthorize must check this exact authorized operation;
// commit must only perform its local CAS, never wait on a remote peer or
// reenter the authority store. A failed or unknown commit is not replayed here.
func (a *Admission) CommitOrderedFile(authenticatedCoordinator string, request Attempt, existingAuthorize, commit func(Attempt) error) error {
	if !a.ready() || request.Right != OrderedFileReplaceRight || existingAuthorize == nil || commit == nil {
		return ErrDenied
	}
	return a.local.admit(authenticatedCoordinator, request, func() error {
		if err := existingAuthorize(request); err != nil {
			return err
		}
		return commit(request)
	})
}

// CheckOrderedFile reads evidence only under an already installed grant. A
// newer signed bundle must not install policy or advance the fence on a read.
func (a *Admission) CheckOrderedFile(coordinator string, request Attempt, policy SignedPolicy, fence SignedFence, read func() error) error {
	if !a.ready() || request.Right != OrderedFileReplaceRight || read == nil {
		return ErrDenied
	}
	p, f := policy.Record, fence.Record
	policyBytes, pe := PolicySigningBytes(p)
	fenceBytes, fe := FenceSigningBytes(f)
	if pe != nil || fe != nil || p.Owner != request.Owner || f.Owner != request.Owner ||
		p.Executor != request.Executor || f.Executor != request.Executor || p.Subject != request.Subject ||
		!ed25519.Verify(a.key, policyBytes, policy.Signature) || !ed25519.Verify(a.key, fenceBytes, fence.Signature) {
		return ErrDenied
	}
	return a.local.withState(func(s state) error {
		_, policyChanged, policyErr := policyDecision(s.Policies[p.Subject], p)
		_, fenceChanged, fenceErr := fenceDecision(s.Fence, f, s.Pins)
		if policyErr != nil || fenceErr != nil || policyChanged || fenceChanged || !allowAdmission(s, coordinator, request) {
			return ErrDenied
		}
		return read()
	})
}
