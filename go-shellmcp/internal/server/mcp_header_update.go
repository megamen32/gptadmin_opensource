package server

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
)

// oauth.Manager already implements this interface in upstream c10793.
type protectedMCPHeaderStore interface {
	StoreHeaders(ref, endpoint string, values map[string]string) (string, error)
	Headers(id, ref, endpoint string) (map[string]string, error)
	RemoveHeaders(id string) error
}

type protectedMCPHeaderIdentity struct {
	Ref          string
	URL          string
	CredentialID string
}

type protectedMCPHeaderInput struct {
	Present bool
	Values  map[string]string
	Clear   bool
}

// CredentialID is internal state, never an API readback field. The other fields
// can be used to distinguish an accepted write from a post-commit cleanup error.
type protectedMCPHeaderOutcome struct {
	CredentialID        string `json:"-"`
	HasProtectedHeaders bool   `json:"has_protected_headers"`
	Committed           bool   `json:"committed"`
	Changed             bool   `json:"changed"`
	CleanupPending      bool   `json:"cleanup_pending,omitempty"`
}

// Native omission preserves an existing endpoint-bound credential. The existing
// attachment form explicitly sends admin_attached=true and is a full form
// replacement: omitting protected_headers there retains upstream's deliberate
// auth-removal behavior. A null/empty/malformed map never means removal.
func parseProtectedMCPHeaderInput(config map[string]any) (protectedMCPHeaderInput, error) {
	var input protectedMCPHeaderInput
	if _, supplied := config["header_credential"]; supplied {
		return input, errors.New("protected MCP credential IDs cannot be supplied")
	}
	raw, supplied := config["protected_headers"]
	input.Present = supplied
	if attached, explicitForm := config["admin_attached"]; explicitForm {
		form, valid := attached.(bool)
		if !valid {
			return input, errors.New("admin_attached must be a boolean")
		}
		input.Clear = form && !supplied
	}
	if !supplied {
		return input, nil
	}
	values := make(map[string]string)
	switch headers := raw.(type) {
	case map[string]string:
		values = maps.Clone(headers)
	case map[string]any:
		for name, rawValue := range headers {
			value, valid := rawValue.(string)
			if !valid {
				return input, errors.New("protected MCP header values must be strings")
			}
			values[name] = value
		}
	default:
		return input, errors.New("protected_headers must be a nonempty string map")
	}
	var err error
	input.Values, err = canonicalProtectedMCPHeaders(values)
	return input, err
}

func canonicalProtectedMCPHeaders(values map[string]string) (map[string]string, error) {
	if len(values) == 0 {
		return nil, errors.New("protected_headers must be a nonempty string map")
	}
	result := make(map[string]string, len(values))
	for name, value := range values {
		if name == "" {
			return nil, errors.New("invalid protected MCP header name")
		}
		for _, c := range name {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", c) {
				continue
			}
			return nil, errors.New("invalid protected MCP header name")
		}
		if strings.TrimSpace(value) == "" {
			return nil, errors.New("protected MCP header value is required")
		}
		for _, c := range []byte(value) {
			if c < ' ' && c != '\t' || c == 127 {
				return nil, errors.New("invalid protected MCP header value")
			}
		}
		canonical := http.CanonicalHeaderKey(name)
		if _, duplicate := result[canonical]; duplicate {
			return nil, errors.New("duplicate protected MCP header name")
		}
		result[canonical] = value // Deliberately literal: no environment expansion.
	}
	return result, nil
}

// applyProtectedMCPHeaderUpdate must run while the caller holds mcpManageMu.
// Authorization, owner fencing and ordinary-header/URL validation happen first.
// commit must perform the existing atomic supervisor.UpsertWithRevision and
// return true only when the configured definition actually changed. Its error
// contract must mean that the registry retained its previous definition.
func applyProtectedMCPHeaderUpdate(
	store protectedMCPHeaderStore,
	previous *protectedMCPHeaderIdentity,
	candidate protectedMCPHeaderIdentity,
	input protectedMCPHeaderInput,
	commit func(credentialID string) (changed bool, err error),
	closeSession func() error,
) (protectedMCPHeaderOutcome, error) {
	var outcome protectedMCPHeaderOutcome
	if previous != nil {
		outcome.CredentialID = previous.CredentialID
		outcome.HasProtectedHeaders = previous.CredentialID != ""
		if previous.Ref != candidate.Ref {
			return outcome, errors.New("protected MCP header update must address the same configured ref")
		}
	}
	if commit == nil || closeSession == nil || store == nil && (input.Present || outcome.CredentialID != "") {
		return outcome, errors.New("protected MCP header update requires commit, close and any needed credential store")
	}
	if candidate.Ref == "" || input.Present && input.Clear {
		return outcome, errors.New("invalid protected MCP header update")
	}
	oldID := outcome.CredentialID
	nextID, stagedID := "", ""
	switch {
	case input.Clear:
		// The caller deliberately removes authentication, including on retarget.
	case input.Present:
		if candidate.URL == "" {
			return outcome, errors.New("protected headers require a remote MCP endpoint")
		}
		values, err := canonicalProtectedMCPHeaders(input.Values)
		if err != nil {
			return outcome, err
		}
		if previous != nil && oldID != "" && previous.URL == candidate.URL {
			stored, readErr := store.Headers(oldID, previous.Ref, previous.URL)
			if readErr == nil {
				canonical, canonicalErr := canonicalProtectedMCPHeaders(stored)
				if canonicalErr == nil && maps.Equal(canonical, values) {
					nextID = oldID
				}
			}
		}
		if nextID == "" {
			// An explicit replacement can repair a missing old credential. Store
			// still must load and durably save the vault before returning success.
			id, err := store.StoreHeaders(candidate.Ref, candidate.URL, maps.Clone(values))
			if err != nil {
				return outcome, fmt.Errorf("could not stage protected MCP headers: %w", err)
			}
			if id == "" {
				return outcome, errors.New("protected MCP header store returned an empty credential ID")
			}
			nextID, stagedID = id, id
		}
	default:
		if previous != nil && oldID != "" {
			if previous.URL != candidate.URL {
				return outcome, errors.New("retargeting protected MCP headers requires explicit replacement or removal")
			}
			nextID = oldID
		}
	}

	changed, err := commit(nextID)
	if err != nil {
		if stagedID != "" && stagedID != oldID {
			if cleanupErr := store.RemoveHeaders(stagedID); cleanupErr != nil {
				outcome.CleanupPending = true
				return outcome, errors.Join(err, fmt.Errorf("could not remove staged MCP credential: %w", cleanupErr))
			}
		}
		return outcome, err
	}
	outcome.CredentialID = nextID
	outcome.HasProtectedHeaders = nextID != ""
	outcome.Committed, outcome.Changed = true, changed
	if !changed {
		if stagedID != "" && stagedID != oldID {
			// Do not delete a credential after an ambiguous publication result.
			outcome.CleanupPending = true
			return outcome, errors.New("MCP credential commit did not report its configuration change")
		}
		return outcome, nil
	}
	if err := closeSession(); err != nil {
		// Preserve the old credential while old sessions may still require it.
		outcome.CleanupPending = true
		return outcome, fmt.Errorf("MCP configuration committed; child session close failed: %w", err)
	}
	if oldID != "" && oldID != nextID {
		if err := store.RemoveHeaders(oldID); err != nil {
			outcome.CleanupPending = true
			return outcome, fmt.Errorf("MCP configuration committed; old credential retirement failed: %w", err)
		}
	}
	return outcome, nil
}
