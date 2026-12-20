package hub

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"
)

const managedBoundPrefix = "bound."

type managedConnectionBindingContextKey struct{}

func (s *Server) managedConnectionStreamAuthorized(r *http.Request, target string) bool {
	bound, ok := r.Context().Value(managedConnectionBindingContextKey{}).([]byte)
	if !ok {
		return true
	}
	current, valid := s.managedConnectionBinding(r, target)
	return valid && hmac.Equal(bound, current)
}

func parseManagedBoundSlug(slug string) (string, bool) {
	parts := strings.Split(slug, ".")
	if len(parts) != 2 || parts[0] != "bound" || len(parts[1]) == 0 || len(parts[1]) > 2048 {
		return "", false
	}
	target, err := base64.RawURLEncoding.Strict().DecodeString(parts[1])
	if err != nil || !utf8.Valid(target) || base64.RawURLEncoding.EncodeToString(target) != parts[1] {
		return "", false
	}
	return string(target), true
}

func (s *Server) managedConnectionBinding(r *http.Request, target string) ([]byte, bool) {
	key := s.instructionSigningKey()
	principal := connectionPrincipal(r)
	profile, verified := AccessProfileFromRequest(r)
	if len(key) == 0 || principal == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	child, ok := s.exposedAgentByIDLocked(target)
	if !verified {
		profile, verified = personalProfile(r)
		if !verified || profile.ID != firstString(child.Meta, "owner_profile_id") {
			return nil, false
		}
	}
	parentID := firstString(child.Meta, "parent_server_id")
	parent := s.agents[parentID]
	instance := firstString(child.Meta, "connection_instance")
	credential := managedResourceCredentialRefLocked(parent, firstString(child.Meta, "child_ref"))
	if !ok || !isChildMCPAgent(child) || !agentOwnerProfileAllowed(r, child) || !profileAllowsTarget(r, target) || parent == nil || !truthyAny(parent.Meta["approved"]) || parent.Status == "disabled" || instance == "" || credential == "" || s.localExecutors[parentID] == nil || s.localExecutorTokens[parentID] == "" {
		return nil, false
	}
	data, err := json.Marshal([]any{"managed-connection-v1", principal, profile, target, instance, credential, s.localExecutors[parentID], s.localExecutorTokens[parentID]})
	if err != nil {
		return nil, false
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(data)
	return mac.Sum(nil), true
}

func (s *Server) managedConnectionDescriptor(r *http.Request, target string) map[string]any {
	mac, ok := s.managedConnectionBinding(r, target)
	if !ok {
		return nil
	}
	generation := hex.EncodeToString(mac)
	return map[string]any{"target": target, "endpoint": "/connection/" + managedBoundPrefix + base64.RawURLEncoding.EncodeToString([]byte(target)) + "/mcp", "binding_generation": generation}
}
