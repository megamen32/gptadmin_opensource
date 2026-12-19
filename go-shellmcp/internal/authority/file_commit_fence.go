package authority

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
