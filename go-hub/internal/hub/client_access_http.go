package hub

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
)

// These receipts are part of the authority slot commit, not the best-effort
// audit tail. They do not grant access and are excluded from the permission
// digest so the permission digest stays stable. Snapshot API readers must support
// this receipt extension; mixed older writers do not promise receipt retention.
func clientAccessOwnerActor(owner bindingOwner, bundle authSnapshot, readonly bool, now int64) string {
	if owner.kind == "control" {
		return "control"
	}
	if readonly || owner.expires <= now {
		return ""
	}
	switch owner.kind {
	case "managed":
		v, ok := bundle.Tokens.Tokens[owner.id]
		if ok && v.Role == "owner" && v.RevokedAt == 0 && (v.ExpiresAt == 0 || v.ExpiresAt > now) && v.BindingRevision == owner.revision {
			return "managed:" + owner.id
		}
	case "oauth":
		v, ok := bundle.Clients.Clients[owner.id]
		if ok && v.Role == "owner" && !v.Onboarded && !v.Revoked && v.BindingRevision == owner.revision {
			return "oauth:" + owner.id
		}
	}
	return ""
}
func clientAccessReply(receipt clientAccessReceipt, current clientAccessValue, replay bool) map[string]any {
	return map[string]any{
		"ok": true, "outcome": "applied", "operation_id": receipt.OperationID, "request_key": receipt.RequestKey,
		"client_id": receipt.ClientID, "access": receipt.After, "previous_access": receipt.Before, "profile": receipt.Profile,
		"applied_at": receipt.AppliedAt, "replayed": replay, "current_access": current,
	}
}
func clientAccessIDFromPath(raw, prefix string) (string, *clientAccessError) {
	id, err := url.PathUnescape(strings.TrimPrefix(raw, prefix))
	if err != nil || id == "" || len(id) > accessProfileMaxStringBytes || strings.ContainsAny(id, "/\\\x00\r\n") {
		return "", accessChangeError(400, "invalid_connection_id", "invalid connection id")
	}
	return id, nil
}
func (s *Server) adminClientAccess(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		w.Header().Set("Allow", "GET, PUT")
		writeJSON(w, 405, map[string]any{"detail": "use GET or PUT"})
		return
	}
	id, failure := clientAccessIDFromPath(r.URL.Path, "/admin/api/client-access/")
	if failure != nil {
		writeClientAccessFailure(w, failure, "")
		return
	}
	var input clientAccessRequest
	if r.Method == http.MethodPut {
		if err := readBoundedJSON(r, &input); err != nil {
			writeJSON(w, 400, map[string]any{"detail": err.Error()})
			return
		}
	}
	s.serveClientAccess(w, r, id, input)
}
func writeClientAccessFailure(w http.ResponseWriter, failure *clientAccessError, operation string) {
	value := map[string]any{"ok": false, "error": failure.Code, "detail": failure.Detail}
	if operation != "" {
		value["operation_id"] = operation
	}
	writeJSON(w, failure.Status, value)
}
func (s *Server) serveClientAccess(w http.ResponseWriter, r *http.Request, id string, input clientAccessRequest) {
	if !s.authContinuityEnabled() {
		writeClientAccessFailure(w, accessChangeError(501, "atomic_access_unavailable", "atomic access requires initialized auth continuity; existing binding APIs remain available"), "")
		return
	}
	control := s.ownerMayGrantFullInspection(r)
	s.mu.Lock()
	owner := s.bindingOwnerLocked(r, control)
	s.mu.Unlock()
	// Upgrade only after the authenticated request body has been consumed.
	// All authority checks are repeated against the image held by the exclusive gate.
	releaseAuthAdmission(r)
	if s.routeOrderedAccess(w, r, id, input, owner) {
		return
	}
	s.authMu.Lock()
	accessProfilesProcessMu.Lock()
	s.mu.Lock()
	reply, failure, operation, changed := s.clientAccessLocked(r, id, input, owner, control)
	s.mu.Unlock()
	accessProfilesProcessMu.Unlock()
	s.authMu.Unlock()
	if failure != nil {
		writeClientAccessFailure(w, failure, operation)
		return
	}
	if operation != "" {
		w.Header().Set("X-Operation-ID", operation)
	}
	if changed {
		fields := map[string]any{"operation_id": operation, "actor": s.actorForRequest(r), "action": r.Method, "target": r.URL.Path, "client_id": id, "status": "completed", "http_status": 200}
		reply["audit_status"] = "available"
		if err := s.appendAccessOperation(fields); err != nil {
			reply["audit_status"] = "unavailable"
		}
	}
	writeJSON(w, http.StatusOK, reply)
}
func (s *Server) clientAccessLocked(r *http.Request, id string, input clientAccessRequest, owner bindingOwner, canInspect bool) (map[string]any, *clientAccessError, string, bool) {
	if o := s.ordered; o != nil {
		_, forwarded := r.Context().Value(orderedAccessContext{}).(uint64)
		localRead := !forwarded && r.Method == http.MethodGet && o.RosterState().Limited
		if !localRead {
			writer := o.id
			if o.mesh != nil {
				writer = o.liveWriter(r.Context())
			}
			if writer != o.id || o.mesh != nil && s.authWriteErrorLocked() != nil ||
				r.Context().Err() != nil || !o.rosterWriterAllowed(r.Context(), writer) {
				return nil, accessChangeError(503, "authority_unavailable", "ordered writer unavailable"), "", false
			}
		}
	}
	if !s.authInitialized || s.authState.Pending || s.authState.Generation == 0 {
		return nil, accessChangeError(503, "authority_unavailable", "auth snapshot is not ready"), "", false
	}
	bundle, err := s.readAuthSlot(s.authState)
	if err != nil {
		return nil, accessChangeError(503, "authority_unavailable", "cannot read coherent authority"), "", false
	}
	// Ordered policy records are the existing profile projection. Carry their
	// current values into the same snapshot as this binding and its receipt.
	if path := s.accessProfilesStatePath(); path != "" {
		profiles, err := s.readControlProfiles(path)
		if err != nil {
			return nil, accessChangeError(503, "profiles_unavailable", "cannot read current profiles"), "", false
		}
		bundle.Profiles = &accessProfilesState{Profiles: profiles}
	}
	now := s.now()
	actor := clientAccessOwnerActor(owner, bundle, requestAccessMode(r) == accessModeReadonly, now.Unix())
	if actor == "" || oauthOnboardedRequest(r) {
		return nil, accessChangeError(403, "owner_required", "owner authentication is required"), "", false
	}
	if r.Method == http.MethodGet {
		key := r.URL.Query().Get("request_key")
		operation := r.URL.Query().Get("operation_id")
		if key != "" {
			if !clientAccessKeyValid(key) {
				return nil, accessChangeError(400, "invalid_request_key", "invalid request_key"), "", false
			}
			keyOperation := clientAccessOperationID(actor, key)
			if operation != "" && operation != keyOperation {
				return nil, accessChangeError(400, "operation_key_mismatch", "operation_id and request_key disagree"), "", false
			}
			operation = keyOperation
		}
		if operation != "" {
			current, _ := clientAccessCurrent(bundle, id, now.Unix())
			if bundle.ClientAccess != nil {
				if receipt, exists := bundle.ClientAccess.Operations[operation]; exists && receipt.Actor == actor && receipt.ClientID == id {
					return clientAccessReply(receipt, current, true), nil, operation, false
				}
			}
			return nil, accessChangeError(404, "operation_not_found", "no committed operation with this key is available"), "", false
		}
		for _, op := range operationRegistry {
			if op.ID == "client_access.get" && op.clientRead != nil {
				result := op.clientRead(bundle, id, now.Unix(), s.authWriteErrorLocked() == nil, canInspect)
				if result.Failure != nil {
					return nil, result.Failure, "", false
				}
				return map[string]any{"ok": true, "access": result.Access, "capabilities": result.Capabilities}, nil, "", false
			}
		}
		return nil, accessChangeError(503, "operation_unavailable", "client access read unavailable"), "", false
	}
	if err := s.authWriteErrorLocked(); err != nil {
		return nil, accessChangeError(503, "authority_readonly", err.Error()), "", false
	}
	targets := make([]string, 0, len(s.agents))
	for target := range targetAgentMap(s.publicAgentsLocked(nil)) {
		targets = append(targets, target)
	}
	targets = append(targets, "hub")
	sort.Strings(targets)
	decision, failure := decideClientAccess(bundle, id, actor, input, targets, canInspect, now)
	if failure == nil && !decision.Replay {
		decision = pinClientAccessPreset(decision, bundle, targetAgentMap(s.publicAgentsLocked(nil)))
	}
	operation := clientAccessOperationID(actor, input.RequestKey)
	if failure != nil {
		return nil, failure, operation, false
	}
	if decision.Replay {
		current, _ := clientAccessCurrent(bundle, id, now.Unix())
		return clientAccessReply(decision.Receipt, current, true), nil, operation, false
	}
	if s.ordered != nil {
		// A deleted ordered profile must not be silently resurrected by a preset.
		// Fresh scoped copies have an operation-derived ID and no independent row.
		for _, record := range s.ordered.Records("policy") {
			if bundle.Profiles.Profiles[record.Key].ID == "" && decision.Bundle.Profiles.Profiles[record.Key].ID != "" {
				return nil, accessChangeError(409, "profile_conflict", "a profile with this identity has ordered history; reload and review it"), operation, false
			}
		}
	}
	if err := s.validateAuthSnapshot(decision.Bundle); err != nil {
		return nil, accessChangeError(409, "access_state_not_committed", "no access change was committed: "+err.Error()), operation, false
	}
	if err := s.commitAuthSnapshotLocked(decision.Bundle, false); err != nil {
		return nil, accessChangeError(503, "commit_unconfirmed", fmt.Sprintf("access commit could not be confirmed; recover by request_key: %v", err)), operation, false
	}
	current := decision.Receipt.After
	current.Alias = decision.Bundle.Clients.Clients[id].Alias
	return clientAccessReply(decision.Receipt, current, false), nil, operation, true
}

type clientAccessCapabilitiesValue struct {
	AtomicAccess        bool                     `json:"atomic_access"`
	AllowedLevels       []string                 `json:"allowed_levels"`
	AvailableProfiles   []clientAccessProfileRef `json:"available_profiles"`
	EditableConstraints []string                 `json:"editable_constraints"`
	RequiresReconnect   bool                     `json:"requires_reconnect"`
	UnavailableReasons  map[string]string        `json:"unavailable_reasons"`
	CanRenameConnection bool                     `json:"can_rename_connection,omitempty"`
	CanRevokeConnection bool                     `json:"can_revoke_connection"`
	RevocationScope     string                   `json:"revocation_scope"`
	RunningOperations   string                   `json:"running_operations"`
}
type clientAccessProfileRef struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
}

func clientAccessCapabilities(bundle authSnapshot, id string, owner, writer, canInspect bool, now int64) clientAccessCapabilitiesValue {
	cap := clientAccessCapabilitiesValue{AtomicAccess: writer, AllowedLevels: []string{}, AvailableProfiles: []clientAccessProfileRef{}, EditableConstraints: []string{}, UnavailableReasons: map[string]string{}, RunningOperations: "already_admitted_operations_continue"}
	current, err := clientAccessCurrent(bundle, id, now)
	if err != nil {
		cap.UnavailableReasons["change"] = err.Code
		cap.UnavailableReasons["revoke"] = err.Code
		return cap
	}
	if !owner {
		cap.UnavailableReasons["change"] = "owner_required"
		cap.UnavailableReasons["revoke"] = "owner_required"
		return cap
	}
	if !writer {
		cap.UnavailableReasons["change"] = "authority_readonly"
		cap.UnavailableReasons["revoke"] = "authority_readonly"
		return cap
	}
	cap.CanRenameConnection = current.State == "active" && current.Kind == "oauth" && strings.HasPrefix(id, oauthBindingPrefix) && bundle.Clients.Clients[id].RegistrationID != ""
	cap.CanRevokeConnection = current.State == "active" || current.State == "pending"
	cap.RevocationScope = "this_credential"
	if current.Kind == "oauth" {
		cap.RevocationScope = "connection_access_and_refresh_credentials"
	}
	if !cap.CanRevokeConnection {
		cap.UnavailableReasons["revoke"] = "connection_inactive"
	}
	if current.State != "active" {
		cap.UnavailableReasons["change"] = "connection_inactive"
		return cap
	}
	token, managed := bundle.Tokens.Tokens[id]
	if managed && token.ProfileVersion != 0 {
		cap.RequiresReconnect = true
		cap.UnavailableReasons["change"] = "delegated_profile_revision_is_pinned"
		return cap
	}
	cap.AllowedLevels = []string{"owner", "worker", "readonly", "custom"}
	if !managed && bundle.Clients.Clients[id].Onboarded && !canInspect {
		cap.AllowedLevels = []string{"worker", "readonly", "custom"}
		cap.UnavailableReasons["owner"] = "owner_confirmed_reconnect_required"
	}
	if managed && token.AccessMode == accessModeReadonly {
		cap.AllowedLevels = []string{"readonly", "custom"}
		cap.UnavailableReasons["owner"] = "readonly_credential_requires_reconnect"
		cap.UnavailableReasons["worker"] = "readonly_credential_requires_reconnect"
	}
	cap.EditableConstraints = []string{"allowed_targets", "read_roots", "write_roots"}
	if managed && token.AccessMode == accessModeReadonly {
		cap.EditableConstraints = []string{"allowed_targets", "read_roots"}
	}
	if bundle.Profiles != nil {
		for id, p := range bundle.Profiles.Profiles {
			if p.InspectAllFiles && !canInspect {
				continue
			}
			if managed && token.AccessMode == accessModeReadonly && p.AccessMode != accessModeReadonly {
				continue
			}
			cap.AvailableProfiles = append(cap.AvailableProfiles, clientAccessProfileRef{id, p.Version})
		}
		sort.Slice(cap.AvailableProfiles, func(i, j int) bool { return cap.AvailableProfiles[i].ID < cap.AvailableProfiles[j].ID })
	}
	if bundle.Profiles != nil {
		if source, exists := bundle.Profiles.Profiles[current.ProfileID]; exists && source.InspectAllFiles && !canInspect {
			cap.EditableConstraints = []string{}
		}
		for _, level := range []string{"owner", "worker", "readonly"} {
			if !slices.Contains(cap.AllowedLevels, level) {
				continue
			}
			id := "preset-" + level
			if level == "owner" {
				id = "owner-superuser"
			}
			profile, exists := bundle.Profiles.Profiles[id]
			invalid := (level == "owner" && (!exists || profile.AccessMode != accessModeFull)) || (exists && profile.InspectAllFiles && !canInspect) || (level == "worker" && exists && !clientAccessWorkerProfileValid(profile)) || (level == "readonly" && exists && profile.AccessMode != accessModeReadonly)
			if invalid {
				cap.AllowedLevels = slices.DeleteFunc(cap.AllowedLevels, func(item string) bool { return item == level })
				cap.UnavailableReasons[level] = "profile_not_available"
			}
		}
	}
	return cap
}
