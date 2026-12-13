package hub

import (
	"maps"
	"strings"
)

func (s *SecretStore) setNames() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.sets)
}

func (s *SecretStore) changeSet(in vaultAction) (string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.sets
	next := maps.Clone(before)
	if next == nil {
		next = map[string]string{}
	}
	id := in.SecretSet
	if in.Action == "delete_set" {
		if next[id] == "" {
			return "", 409
		}
		delete(next, id)
	} else {
		name := strings.TrimSpace(in.Name)
		if name == "" || len(name) > 100 || len(next) >= 128 {
			return "", 400
		}
		for _, existing := range next {
			if strings.EqualFold(name, existing) {
				return "", 409
			}
		}
		id = "set-" + newID()
		next[id] = name
	}
	s.sets = next
	if err := s.saveStateLocked(); err != nil {
		s.sets = before
		return "", 503
	}
	return id, 200
}

func (s *Server) vaultConnection(in vaultAction) (map[string]any, int) {
	if err := s.refreshAccessState(); err != nil {
		return nil, 503
	}
	sets := s.secretStore.setNames()
	id := in.ConnectionID
	if in.Action == "bind" {
		if !in.Confirm || in.Revision == nil || in.InstructionSet == "" || !s.instructionSetExists(in.InstructionSet) {
			return nil, 400
		}
		switch in.SecretSet {
		case "", "none", "owner", "shared":
		default:
			if sets[in.SecretSet] == "" {
				return nil, 400
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	token, managed := s.managedMCP[id]
	client, oauth := s.oauthClients[id]
	if id == "" || managed == oauth {
		return nil, 404
	}
	if managed && (token.RevokedAt != 0 || token.Status == "revoked" || token.Status == "expired" || token.TokenKind == "oauth_refresh" || token.TokenKind == "legacy_ctl" || token.ProfileVersion != 0 || token.ExpiresAt != 0 && token.ExpiresAt <= s.now().Unix()) || oauth && client.Revoked {
		return nil, 409
	}
	set, instruction, revision, profile := token.SecretSet, token.InstructionOverride, token.BindingRevision, token.ProfileID
	if oauth {
		set, instruction, revision, profile = client.SecretSet, client.InstructionOverride, client.BindingRevision, client.ProfileID
	}
	if in.Action == "bind" {
		if revision != *in.Revision || profile == "" || s.accessProfiles[profile].ID != profile || in.SecretSet == "" && set != "" {
			return nil, 409
		}
		set, instruction = in.SecretSet, in.InstructionSet
		if managed {
			token.SecretSet, token.InstructionOverride = set, instruction
			s.managedMCP[id] = token
			if err := s.saveManagedMCPStateCheckedLocked(func(latest map[string]managedMCPToken) error {
				v, ok := latest[id]
				if !ok || v.BindingRevision != revision {
					return errAccessStateConflict
				}
				return nil
			}); err != nil {
				return nil, 409
			}
			revision = s.managedMCP[id].BindingRevision
		} else {
			client.SecretSet, client.InstructionOverride = set, instruction
			s.oauthClients[id] = client
			if err := s.saveOAuthClientsStateCheckedLocked(func(latest map[string]oauthClientMetadata) error {
				v, ok := latest[id]
				if !ok || v.BindingRevision != revision {
					return errAccessStateConflict
				}
				return nil
			}); err != nil {
				return nil, 409
			}
			revision = s.oauthClients[id].BindingRevision
		}
		s.addAuditLocked("vault_connection_bound", map[string]any{"connection_id": id, "secret_set": set, "instruction_set": instruction})
	}
	if instruction == "" {
		instruction = s.accessProfiles[profile].InstructionSetID
		if instruction == "" {
			instruction = defaultInstructionSetID
		}
	}
	return map[string]any{"secret_set": set, "instruction_set": instruction, "binding_revision": revision, "sets": sets}, 200
}
