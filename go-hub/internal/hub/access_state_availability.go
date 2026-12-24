package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
)

// Storage failure is neither a revoked credential nor a policy decision.
// Keep the cause inside the process; public replies and audit fields are bounded.
type accessStateUnavailableError struct {
	store string
	cause error
}

func (e *accessStateUnavailableError) Error() string {
	return "authorization state is temporarily unavailable"
}
func (e *accessStateUnavailableError) Unwrap() error { return e.cause }

func accessStateError(store string, cause error) error {
	if cause == nil {
		return nil
	}
	var existing *accessStateUnavailableError
	if errors.As(cause, &existing) {
		return cause
	}
	return &accessStateUnavailableError{store: store, cause: cause}
}

type accessStateFault struct{ Store, Reason string }

// Pure classification deliberately never includes a file path, profile value,
// credential or parser message in the public/audit decision.
func classifyAccessStateFailure(err error) (accessStateFault, bool) {
	var failure *accessStateUnavailableError
	if !errors.As(err, &failure) {
		return accessStateFault{}, false
	}
	store := failure.store
	switch store {
	case "tokens", "clients", "profiles", "snapshot":
	default:
		store = "authorization"
	}
	reason := "invalid_state"
	var syntax *json.SyntaxError
	var shape *json.UnmarshalTypeError
	var path *fs.PathError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		reason = "missing"
	case errors.Is(err, fs.ErrPermission):
		reason = "permission"
	case errors.As(err, &syntax), errors.As(err, &shape):
		reason = "invalid_json"
	case errors.As(err, &path):
		reason = "io_error"
	}
	return accessStateFault{Store: store, Reason: reason}, true
}

type accessStateFailureKey struct{}

func requestAccessStateFailure(r *http.Request) error {
	if r == nil {
		return nil
	}
	failure, _ := r.Context().Value(accessStateFailureKey{}).(error)
	return failure
}
func requestWithAccessStateFailure(r *http.Request, err error) *http.Request {
	if err != nil {
		// Retain a deny-all floor for non-HTTP readers. The authentication boundary
		// returns the typed availability failure before any facade can dispatch.
		r = requestWithAccessProfile(r, AccessProfile{ID: "unavailable", AccessMode: accessModeReadonly, ApprovalMode: approvalModeReadOnly})
	}
	return r.WithContext(context.WithValue(r.Context(), accessStateFailureKey{}, err))
}

// Only used before dispatch. It never requests reauthorization or replays work.
func (s *Server) replyAccessStateUnavailable(w http.ResponseWriter, r *http.Request, err error) bool {
	fault, ok := classifyAccessStateFailure(err)
	if !ok {
		return false
	}
	s.authAudit("access_state_unavailable", r, map[string]any{"store": fault.Store, "reason": fault.Reason})
	w.Header().Set("Retry-After", "1")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"error": "temporarily_unavailable", "reason_code": "access_state_unavailable",
		"detail": "authorization state is temporarily unavailable", "executed": false, "retryable": true,
	})
	return true
}
func (s *Server) bindAuthenticatedAccessProfile(w http.ResponseWriter, r *http.Request, claims map[string]any) bool {
	*r = *s.applyAccessProfileContext(r, claims)
	*r = *s.withLaunchConnection(r, claims)
	s.ensureConnectionRights(r, claims)
	return !s.replyAccessStateUnavailable(w, r, requestAccessStateFailure(r))
}
