package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Decisions below are pure. The HTTP adapter supplies a coherent authority
// image, an authenticated owner, inventory observations and time.
const clientAccessJournalFilename = "client_access_operations.json"

type clientAccessConstraints struct {
	AllowedTargets json.RawMessage `json:"allowed_targets,omitempty"`
	ReadRoots      json.RawMessage `json:"read_roots,omitempty"`
	WriteRoots     json.RawMessage `json:"write_roots,omitempty"`
}
type clientAccessRequest struct {
	Alias           *string                  `json:"alias,omitempty"`
	ExpectedAlias   *string                  `json:"expected_alias,omitempty"`
	Level           string                   `json:"level,omitempty"`
	ProfileID       string                   `json:"profile_id,omitempty"`
	ProfileVersion  *int64                   `json:"profile_version,omitempty"`
	BindingRevision *uint64                  `json:"binding_revision,omitempty"`
	RequestKey      string                   `json:"request_key"`
	Confirm         bool                     `json:"confirm"`
	Constraints     *clientAccessConstraints `json:"constraints,omitempty"`
	UndoOf          string                   `json:"undo_of,omitempty"`
	Revoke          bool                     `json:"-"`
	PresetTargets   []string                 `json:"preset_targets,omitempty"`
}
type clientAccessValue struct {
	Alias           string `json:"alias,omitempty"`
	ClientID        string `json:"client_id"`
	Kind            string `json:"kind"`
	Role            string `json:"role"`
	ProfileID       string `json:"profile_id"`
	ProfileVersion  int64  `json:"profile_version"`
	BindingRevision uint64 `json:"binding_revision"`
	AccessMode      string `json:"access_mode"`
	State           string `json:"state"`
}
type clientAccessReceipt struct {
	OperationID string            `json:"operation_id"`
	Actor       string            `json:"actor"`
	RequestKey  string            `json:"request_key"`
	RequestHash string            `json:"request_hash"`
	ClientID    string            `json:"client_id"`
	Before      clientAccessValue `json:"before"`
	After       clientAccessValue `json:"after"`
	Profile     *AccessProfile    `json:"profile,omitempty"`
	AppliedAt   int64             `json:"applied_at"`
}
type clientAccessJournal struct {
	Operations map[string]clientAccessReceipt `json:"operations"`
}
type clientAccessError struct {
	Status       int
	Code, Detail string
}

func (e *clientAccessError) Error() string { return e.Detail }
func accessChangeError(status int, code, detail string) *clientAccessError {
	return &clientAccessError{status, code, detail}
}
func clientAccessOperationID(actor, key string) string {
	raw, _ := json.Marshal([]string{actor, key})
	sum := sha256.Sum256(raw)
	return "access_" + hex.EncodeToString(sum[:])
}
func clientAccessJournalDigest(journal *clientAccessJournal) string {
	if journal == nil {
		return ""
	}
	raw, _ := json.Marshal(journal)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func validateClientAccessJournal(journal *clientAccessJournal) error {
	if journal == nil {
		return nil
	}
	for id, r := range journal.Operations {
		if id != r.OperationID || id != clientAccessOperationID(r.Actor, r.RequestKey) || r.ClientID == "" || len(r.RequestHash) != 64 || r.After.ClientID != r.ClientID || r.Before.ClientID != r.ClientID || r.AppliedAt <= 0 {
			return fmt.Errorf("invalid client access operation")
		}
	}
	return nil
}
func clientAccessCurrent(bundle authSnapshot, id string, now int64) (clientAccessValue, *clientAccessError) {
	token, managed := bundle.Tokens.Tokens[id]
	client, oauth := bundle.Clients.Clients[id]
	if managed && oauth {
		return clientAccessValue{}, accessChangeError(409, "ambiguous_connection", "ambiguous connection identity")
	}
	if !managed && !oauth {
		return clientAccessValue{}, accessChangeError(404, "connection_not_found", "connection not found")
	}
	value := clientAccessValue{ClientID: id, State: "active", AccessMode: accessModeFull}
	if managed {
		if token.TokenKind == "oauth_refresh" || token.TokenKind == "legacy_ctl" {
			return value, accessChangeError(409, "not_logical_connection", "credential history and control keys are not editable connections")
		}
		value.Kind = token.TokenKind
		value.Role = token.Role
		value.ProfileID = token.ProfileID
		value.BindingRevision = token.BindingRevision
		if token.AccessMode == accessModeReadonly {
			value.AccessMode = accessModeReadonly
		}
		if token.RevokedAt != 0 || token.Status == "revoked" {
			value.State = "revoked"
		}
		if value.State != "revoked" && (token.Status == "expired" || (token.ExpiresAt > 0 && token.ExpiresAt <= now)) {
			value.State = "expired"
		}
	} else {
		value.Kind = "oauth"
		value.Alias = client.Alias
		value.Role = client.Role
		value.ProfileID = client.ProfileID
		value.BindingRevision = client.BindingRevision
		if client.Revoked {
			value.State = "revoked"
		} else if client.FirstGrant {
			value.State = "pending"
		}
	}
	if value.Role == "" {
		value.Role = "client"
	}
	if bundle.Profiles != nil {
		if p, exists := bundle.Profiles.Profiles[value.ProfileID]; exists {
			value.ProfileVersion = p.Version
			if p.AccessMode == accessModeReadonly {
				value.AccessMode = accessModeReadonly
			}
		}
	}
	return value, nil
}
func clientAccessRequestHash(id string, req clientAccessRequest) (string, error) {
	raw, err := json.Marshal(struct {
		ID      string
		Revoke  bool
		Request clientAccessRequest
	}{id, req.Revoke, req})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
func clientAccessKeyValid(key string) bool {
	return key != "" && len(key) <= 128 && utf8.ValidString(key) && strings.TrimSpace(key) == key && strings.IndexFunc(key, unicode.IsControl) < 0
}
func clientAccessRootSubset(next, base *[]string) bool {
	if base == nil {
		return true
	}
	if next == nil {
		return false
	}
	for _, candidate := range *next {
		clean := filepath.Clean(candidate)
		if !filepath.IsAbs(clean) {
			return false
		}
		found := false
		for _, root := range *base {
			parent := filepath.Clean(root)
			if clean == parent || strings.HasPrefix(clean, strings.TrimRight(parent, string(filepath.Separator))+string(filepath.Separator)) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
func clientAccessCopyProfile(base AccessProfile, patch clientAccessConstraints, id string, now time.Time) (AccessProfile, *clientAccessError) {
	copy := cloneAccessProfile(base)
	copy.ID = id
	copy.Name = base.Name + " (connection)"
	copy.Version = 1
	copy.UpdatedAt = now.UTC()
	if len(patch.AllowedTargets) != 0 {
		var targets []string
		if err := json.Unmarshal(patch.AllowedTargets, &targets); err != nil || targets == nil {
			return AccessProfile{}, accessChangeError(400, "invalid_targets", "allowed_targets must be an explicit array")
		}
		for _, target := range targets {
			if !slices.Contains(base.AllowedTargets, target) && !(slices.Contains(base.AllowedTargets, "*") && !strings.ContainsAny(target, "*?[")) {
				return AccessProfile{}, accessChangeError(422, "scope_expansion", "target constraints must narrow the source profile")
			}
		}
		copy.AllowedTargets = slices.Clone(targets)
		copy.ApprovedFleet = false
		copy.TargetGroup = nil
	}
	for _, entry := range []struct {
		raw  json.RawMessage
		dst  **[]string
		base *[]string
	}{
		{patch.ReadRoots, &copy.ReadRoots, base.ReadRoots},
		{patch.WriteRoots, &copy.WriteRoots, base.WriteRoots},
	} {
		if len(entry.raw) == 0 {
			continue
		}
		var roots *[]string
		if err := json.Unmarshal(entry.raw, &roots); err != nil {
			return AccessProfile{}, accessChangeError(400, "invalid_roots", "folder constraints must be an array or null")
		}
		if !clientAccessRootSubset(roots, entry.base) {
			return AccessProfile{}, accessChangeError(422, "scope_expansion", "folder constraints must narrow the source profile")
		}
		*entry.dst = roots
	}
	if err := validateAccessProfile(copy); err != nil {
		return AccessProfile{}, accessChangeError(422, "invalid_profile", err.Error())
	}
	return copy, nil
}
func clientAccessWorkerProfileValid(p AccessProfile) bool {
	if p.AccessMode != accessModeFull || p.ApprovedFleet || p.TargetGroup != nil {
		return false
	}
	for _, target := range p.AllowedTargets {
		if strings.ContainsAny(target, "?[") || target == "control" || strings.HasPrefix(target, "control:") {
			return false
		}
		if pos := strings.IndexByte(target, '*'); pos >= 0 {
			prefix := target[:pos]
			if strings.HasPrefix("control:", prefix) || strings.HasPrefix(prefix, "control:") {
				return false
			}
		}
	}
	return true
}
func clientAccessDesiredProfile(bundle authSnapshot, req clientAccessRequest, operation string, knownTargets []string, now time.Time) (AccessProfile, bool, *clientAccessError) {
	if req.ProfileVersion == nil {
		return AccessProfile{}, false, accessChangeError(428, "profile_version_required", "profile_version is required")
	}
	var profile AccessProfile
	found := false
	if bundle.Profiles != nil {
		profile, found = bundle.Profiles.Profiles[req.ProfileID]
	}
	if !found {
		expected := "preset-" + req.Level
		if (req.Level != "worker" && req.Level != "readonly") || req.ProfileID != expected || *req.ProfileVersion != 0 {
			return profile, false, accessChangeError(404, "profile_not_found", "access profile not found")
		}
		if req.Level == "worker" && (knownTargets == nil || req.PresetTargets == nil) {
			return profile, false, accessChangeError(503, "inventory_unavailable", "a complete target inventory is required")
		}
		targets := []string{"*"}
		mode := accessModeReadonly
		approval := "read_only"
		if req.Level == "worker" {
			targets = []string{}
			mode = accessModeFull
			approval = "bounded_autonomous"
			for _, target := range req.PresetTargets {
				if !slices.Contains(knownTargets, target) {
					return profile, false, accessChangeError(412, "inventory_changed", "a reviewed target is no longer available")
				}
				if target == "control" || strings.HasPrefix(target, "control:") || strings.ContainsAny(target, "*?[") {
					return profile, false, accessChangeError(422, "invalid_worker_target", "worker targets must be concrete and exclude control authority")
				}
				targets = append(targets, target)
			}
			slices.Sort(targets)
			targets = slices.Compact(targets)
		}
		profile = AccessProfile{ID: expected, Name: req.Level, InstructionSetID: "default", AccessMode: mode, ApprovalMode: approval, AllowedTargets: targets, AllowedTools: []string{"*"}, Version: 1, UpdatedAt: now.UTC()}
	} else if profile.Version != *req.ProfileVersion {
		return profile, false, accessChangeError(412, "profile_changed", "profile changed; reload and review it again")
	}
	switch req.Level {
	case "owner":
		if req.ProfileID != "owner-superuser" || profile.AccessMode != accessModeFull {
			return profile, false, accessChangeError(422, "invalid_owner_profile", "owner requires the current full owner-superuser profile")
		}
	case "worker":
		if req.ProfileID != "preset-worker" || !clientAccessWorkerProfileValid(profile) {
			return profile, false, accessChangeError(422, "invalid_worker_profile", "worker profile must exclude control authority")
		}
	case "readonly":
		if req.ProfileID != "preset-readonly" || profile.AccessMode != accessModeReadonly {
			return profile, false, accessChangeError(422, "invalid_readonly_profile", "readonly requires the current readonly preset")
		}
	case "custom":
	default:
		return profile, false, accessChangeError(400, "invalid_level", "level must be owner, worker, readonly or custom")
	}
	if req.Constraints != nil {
		if req.Level != "custom" {
			return profile, false, accessChangeError(400, "invalid_constraints", "a scoped copy uses the custom level")
		}
		copied, err := clientAccessCopyProfile(profile, *req.Constraints, "connection-"+strings.TrimPrefix(operation, "access_"), now)
		return copied, true, err
	}
	return cloneAccessProfile(profile), !found, nil
}

type clientAccessDecision struct {
	Bundle  authSnapshot
	Receipt clientAccessReceipt
	Replay  bool
}

func decideClientAccess(before authSnapshot, id, actor string, req clientAccessRequest, knownTargets []string, canInspect bool, now time.Time) (clientAccessDecision, *clientAccessError) {
	if actor == "" {
		return clientAccessDecision{}, accessChangeError(403, "owner_required", "owner authentication is required")
	}
	if !clientAccessKeyValid(req.RequestKey) {
		return clientAccessDecision{}, accessChangeError(400, "invalid_request_key", "request_key must be 1..128 bytes without control characters")
	}
	if !req.Confirm || req.BindingRevision == nil {
		return clientAccessDecision{}, accessChangeError(428, "confirmation_required", "binding_revision and confirm=true are required")
	}
	operation := clientAccessOperationID(actor, req.RequestKey)
	fingerprint, err := clientAccessRequestHash(id, req)
	if err != nil {
		return clientAccessDecision{}, accessChangeError(400, "invalid_request", "invalid request")
	}
	if before.ClientAccess != nil {
		if receipt, exists := before.ClientAccess.Operations[operation]; exists {
			if receipt.RequestHash != fingerprint || receipt.ClientID != id {
				return clientAccessDecision{}, accessChangeError(409, "request_key_conflict", "request_key was already used for a different operation")
			}
			return clientAccessDecision{before, receipt, true}, nil
		}
	}
	current, failure := clientAccessCurrent(before, id, now.Unix())
	if failure != nil {
		return clientAccessDecision{}, failure
	}
	if current.BindingRevision != *req.BindingRevision {
		return clientAccessDecision{}, accessChangeError(412, "connection_changed", "connection changed; reload and review it again")
	}
	if (req.Alias == nil && current.BindingRevision == math.MaxUint64) || before.Generation == math.MaxUint64 {
		return clientAccessDecision{}, accessChangeError(409, "revision_exhausted", "authority revision exhausted")
	}
	if current.State != "active" && !(req.Revoke && (current.State == "pending" || current.State == "revoked")) {
		return clientAccessDecision{}, accessChangeError(409, "connection_inactive", "connection is not active")
	}
	after := before
	after.Tokens = &managedMCPTokenState{Tokens: cloneAccessRecords(before.Tokens.Tokens)}
	after.Clients = &oauthClientsState{Clients: cloneAccessRecords(before.Clients.Clients)}
	profiles := map[string]AccessProfile{}
	if before.Profiles != nil {
		profiles = cloneAccessProfiles(before.Profiles.Profiles)
	}
	after.Profiles = &accessProfilesState{Profiles: profiles}
	next := current
	var profile *AccessProfile
	token, managed := after.Tokens.Tokens[id]
	client := after.Clients.Clients[id]
	if req.Alias != nil {
		if req.ExpectedAlias == nil || req.Revoke || req.UndoOf != "" || req.Level != "" || req.ProfileID != "" || req.ProfileVersion != nil || req.Constraints != nil || req.PresetTargets != nil {
			return clientAccessDecision{}, accessChangeError(400, "invalid_alias_request", "alias and expected_alias cannot be combined with a change of access")
		}
		if managed || !strings.HasPrefix(id, oauthBindingPrefix) || client.RegistrationID == "" {
			return clientAccessDecision{}, accessChangeError(409, "not_oauth_binding", "only an OAuth connection can be renamed")
		}
		if *req.ExpectedAlias != client.Alias {
			return clientAccessDecision{}, accessChangeError(412, "alias_changed", "connection name changed; reload and review it again")
		}
		alias, err := normalizeOAuthConnectionAlias(*req.Alias, id)
		if err != nil {
			return clientAccessDecision{}, accessChangeError(400, "invalid_alias", err.Error())
		}
		client.Alias = alias
	} else if req.ExpectedAlias != nil {
		return clientAccessDecision{}, accessChangeError(400, "invalid_alias_request", "expected_alias requires alias")
	} else if req.Revoke {
		if req.UndoOf != "" || req.Level != "" || req.Constraints != nil {
			return clientAccessDecision{}, accessChangeError(400, "invalid_revoke", "revocation cannot be combined with a level or undo")
		}
		next.State = "revoked"
		if managed {
			token.RevokedAt = now.Unix()
			token.Status = "revoked"
		} else {
			client.Revoked = true
		}
	} else {
		if managed && token.ProfileVersion != 0 {
			return clientAccessDecision{}, accessChangeError(409, "reconnect_required", "a delegated credential is pinned to its approved profile; issue or reconnect it with owner approval")
		}
		if req.UndoOf != "" {
			if req.Level != "" || req.ProfileID != "" || req.Constraints != nil {
				return clientAccessDecision{}, accessChangeError(400, "invalid_undo", "undo cannot be combined with a desired level")
			}
			prior, exists := clientAccessReceipt{}, false
			if before.ClientAccess != nil {
				prior, exists = before.ClientAccess.Operations[req.UndoOf]
			}
			if !exists || prior.Actor != actor || prior.ClientID != id || prior.Before.BindingRevision == prior.After.BindingRevision {
				return clientAccessDecision{}, accessChangeError(404, "operation_not_found", "operation not found")
			}
			if prior.After.BindingRevision != current.BindingRevision || prior.After.State != "active" {
				return clientAccessDecision{}, accessChangeError(412, "undo_conflict", "connection changed after this operation; undo is unavailable")
			}
			next.Role = prior.Before.Role
			next.ProfileID = prior.Before.ProfileID
			next.ProfileVersion = prior.Before.ProfileVersion
			if next.ProfileID != "" {
				p, exists := profiles[next.ProfileID]
				if !exists || p.Version != next.ProfileVersion {
					return clientAccessDecision{}, accessChangeError(412, "undo_profile_changed", "the previous profile changed; review a new access transition")
				}
				copy := cloneAccessProfile(p)
				profile = &copy
			}
		} else {
			desired, created, failure := clientAccessDesiredProfile(before, req, operation, knownTargets, now)
			if failure != nil {
				return clientAccessDecision{}, failure
			}
			if created {
				if _, exists := profiles[desired.ID]; exists {
					return clientAccessDecision{}, accessChangeError(409, "profile_exists", "the new profile already exists")
				}
				profiles[desired.ID] = desired
			}
			next.Role = "client"
			if req.Level == "owner" {
				next.Role = "owner"
			}
			next.ProfileID = desired.ID
			next.ProfileVersion = desired.Version
			profile = &desired
		}
		if !managed && client.Onboarded && next.Role != "client" && (!canInspect || req.Level != "owner") {
			return clientAccessDecision{}, accessChangeError(409, "reconnect_required", "an onboarded OAuth connection cannot receive a legacy owner role; use the owner-confirmed reconnect flow")
		}
		if managed && token.AccessMode == accessModeReadonly && (profile == nil || profile.AccessMode != accessModeReadonly || next.Role != "client") {
			return clientAccessDecision{}, accessChangeError(409, "reconnect_required", "the credential has an immutable readonly ceiling; reconnect or issue a new credential")
		}
		if profile != nil && profile.InspectAllFiles && !canInspect {
			return clientAccessDecision{}, accessChangeError(403, "inspection_owner_required", "owner control authentication is required for full file inspection")
		}
		if managed {
			token.Role = next.Role
			token.ProfileID = next.ProfileID
		} else {
			wasFullOwner := oauthHasFullOwnerShape(client)
			client.Role = next.Role
			client.ProfileID = next.ProfileID
			if wasFullOwner && next.Role == "client" && client.RegistrationID != "" && client.ProfileID != "" {
				client.Onboarded = true
			}
			if next.Role == "owner" && req.Level == "owner" && canInspect {
				client.ProfileID, client.Delegate, client.ConsentProfileID, client.ConsentRevision = "", nil, "", ""
				client.Onboarded = false
				if client.RegistrationID == "" {
					for childID, child := range after.Clients.Clients {
						if child.RegistrationID == id && !child.Revoked {
							if child.BindingRevision == math.MaxUint64 {
								return clientAccessDecision{}, accessChangeError(409, "revision_exhausted", "authority revision exhausted")
							}
							child.Role, child.ProfileID, child.Delegate = "owner", "", nil
							child.Onboarded, child.ConsentProfileID, child.ConsentRevision = false, "", ""
							child.BindingRevision++
							after.Clients.Clients[childID] = child
						}
					}
				}
			}
		}
	}
	if req.Alias == nil {
		next.BindingRevision = current.BindingRevision + 1
	}
	if managed {
		token.BindingRevision = next.BindingRevision
		after.Tokens.Tokens[id] = token
	} else {
		client.BindingRevision = next.BindingRevision
		after.Clients.Clients[id] = client
	}
	next, _ = clientAccessCurrent(after, id, now.Unix())
	// Names already live in the OAuth record schema. Do not copy them into the
	// persisted journal: an older reader must still recognize its digest.
	current.Alias, next.Alias = "", ""
	receipt := clientAccessReceipt{OperationID: operation, Actor: actor, RequestKey: req.RequestKey, RequestHash: fingerprint, ClientID: id, Before: current, After: next, Profile: profile, AppliedAt: now.Unix()}
	operations := map[string]clientAccessReceipt{}
	if before.ClientAccess != nil {
		operations = cloneAccessRecords(before.ClientAccess.Operations)
	}
	operations[operation] = receipt
	after.ClientAccess = &clientAccessJournal{Operations: operations}
	after.Generation = before.Generation + 1
	return clientAccessDecision{after, receipt, false}, nil
}

// New preset entries keep the same device identity fence as profile creation.
// A scoped copy keeps every existing pin and opaque restriction of its source.
func pinClientAccessPreset(decision clientAccessDecision, before authSnapshot, agents map[string]Agent) clientAccessDecision {
	profile := decision.Receipt.Profile
	if profile == nil || (profile.ID != "preset-worker" && profile.ID != "preset-readonly") {
		return decision
	}
	if before.Profiles != nil && before.Profiles.Profiles[profile.ID].ID != "" {
		return decision
	}
	copy := pinAccessProfileTargetsFromAgents(*profile, AccessProfile{}, agents)
	decision.Bundle.Profiles.Profiles[copy.ID] = copy
	decision.Receipt.Profile = &copy
	decision.Bundle.ClientAccess.Operations[decision.Receipt.OperationID] = decision.Receipt
	return decision
}
