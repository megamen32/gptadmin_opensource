package hub

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// Named secrets: a remembered secret keeps a human name, the sites or apps it
// belongs to (scope) and the account it logs into. Agents look one up before
// asking the human, and use it only by reference: the hub substitutes the value
// into a tool call and redacts it from every result.

const rememberedSecretExpiry = int64(math.MaxInt64)

const maxSecretScopeEntries = 16

// SecretQuery selects remembered secrets. Empty fields match anything; an all-empty
// query matches every ready secret of the owner.
type SecretQuery struct {
	Name    string
	Scope   string
	Account string
	Text    string
}

// SecretMeta describes a secret for an agent. It never carries the value.
type SecretMeta struct {
	Ref       string    `json:"secret_ref"`
	Name      string    `json:"name,omitempty"`
	Label     string    `json:"label"`
	Scope     []string  `json:"scope,omitempty"`
	Account   string    `json:"account,omitempty"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	// Source is "bitwarden" for a secret synced from Bitwarden.
	Source      string `json:"source,omitempty"`
	SyncProblem string `json:"sync_problem,omitempty"`
}

// SecretRequestMeta carries the optional naming fields of a new request.
type SecretRequestMeta struct {
	Name     string
	Scope    []string
	Account  string
	Remember bool
	// External and ExternalHash are kept when a synced secret is replaced.
	External     string
	ExternalHash string
}

// normalizeSecretScope reduces a URL or host to a lowercase host without "www.";
// any other text (an app name) is lowercased and trimmed.
func normalizeSecretScope(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return ""
	}
	candidate := value
	if !strings.Contains(candidate, "://") && strings.ContainsAny(candidate, "./") && !strings.Contains(candidate, " ") {
		candidate = "https://" + candidate
	}
	if parsed, err := url.Parse(candidate); err == nil && parsed.Hostname() != "" && strings.Contains(candidate, "://") {
		return strings.TrimPrefix(parsed.Hostname(), "www.")
	}
	return value
}

func normalizeSecretScopes(values []string) []string {
	out := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, value := range values {
		if scope := normalizeSecretScope(value); scope != "" && !seen[scope] {
			seen[scope] = true
			out = append(out, scope)
		}
	}
	return out
}

// scopeMatches is true when want and have name the same app, or the same host,
// or one host is a subdomain of the other (accounts.example.com ~ example.com).
func scopeMatches(have, want string) bool {
	if have == want {
		return true
	}
	return strings.HasSuffix(want, "."+have) || strings.HasSuffix(have, "."+want)
}

func secretMatches(request persistedSecretRequest, query SecretQuery) bool {
	if query.Name != "" && !strings.EqualFold(request.Name, strings.TrimSpace(query.Name)) {
		return false
	}
	if query.Account != "" && !strings.EqualFold(request.Account, strings.TrimSpace(query.Account)) {
		return false
	}
	if want := normalizeSecretScope(query.Scope); want != "" {
		found := false
		for _, have := range request.Scope {
			if scopeMatches(have, want) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if text := strings.ToLower(strings.TrimSpace(query.Text)); text != "" {
		haystack := strings.ToLower(strings.Join(append([]string{request.Name, request.Label, request.Account}, request.Scope...), " "))
		if !strings.Contains(haystack, text) {
			return false
		}
	}
	return true
}

// findRememberedSecrets lists the owner's ready remembered secrets matching
// query, newest first.
func findRememberedSecrets(requests map[string]persistedSecretRequest, owner string, query SecretQuery) []persistedSecretRequest {
	out := []persistedSecretRequest{}
	for _, request := range requests {
		if request.OwnerFingerprint == owner && request.Remember && request.Status == "ready" && secretMatches(request, query) {
			out = append(out, request)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].Ref < out[j].Ref
	})
	return out
}

// retireReplacedSecrets returns a copy of requests without the owner's older
// ready secret that the newly submitted one replaces (same name, or same scope
// and account when unnamed).
func retireReplacedSecrets(requests map[string]persistedSecretRequest, next persistedSecretRequest) map[string]persistedSecretRequest {
	out := make(map[string]persistedSecretRequest, len(requests))
	for ref, request := range requests {
		if ref != next.Ref && replaces(next, request) {
			continue
		}
		out[ref] = request
	}
	return out
}

// replacesSynced is true when next would retire a secret synced from Bitwarden.
func replacesSynced(requests map[string]persistedSecretRequest, next persistedSecretRequest) bool {
	for ref, old := range requests {
		if ref != next.Ref && old.External != "" && replaces(next, old) {
			return true
		}
	}
	return false
}

func replaces(next, old persistedSecretRequest) bool {
	if old.OwnerFingerprint != next.OwnerFingerprint || !old.Remember || old.Status != "ready" {
		return false
	}
	if next.Name != "" {
		return strings.EqualFold(old.Name, next.Name)
	}
	return old.Name == "" && strings.EqualFold(old.Account, next.Account) && strings.Join(old.Scope, "\n") == strings.Join(next.Scope, "\n") && len(next.Scope) > 0
}

func secretMetaFromPersisted(request persistedSecretRequest) SecretMeta {
	meta := SecretMeta{Ref: request.Ref, Name: request.Name, Label: request.Label, Scope: append([]string(nil), request.Scope...),
		Account: request.Account, Status: request.Status, CreatedAt: time.Unix(0, request.CreatedAt).UTC(),
		SyncProblem: request.SyncProblem}
	if request.External != "" {
		meta.Source = syncSource
	}
	return meta
}

// removeWrittenLocked deletes records that a failed save wrote and no state refers to.
func (s *SecretStore) removeWrittenLocked(refs []string) {
	for _, ref := range refs {
		_ = os.Remove(s.recordPath(ref))
	}
}

func (s *SecretStore) removeRetiredRecordsLocked(previous map[string]persistedSecretRequest) {
	for ref := range previous {
		if _, kept := s.requests[ref]; !kept {
			_ = os.Remove(s.recordPath(ref))
		}
	}
}

// Find returns metadata of the owner's remembered secrets matching query.
func (s *SecretStore) Find(owner string, query SecretQuery) []SecretMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := findRememberedSecrets(s.requests, owner, query)
	out := make([]SecretMeta, 0, len(found))
	for _, request := range found {
		out = append(out, secretMetaFromPersisted(request))
	}
	return out
}

// lookupRefLocked accepts a secret_ref or the name of a remembered secret.
func (s *SecretStore) lookupRefLocked(refOrName, owner string) (string, bool) {
	if request, ok := s.requests[refOrName]; ok && request.OwnerFingerprint == owner {
		return refOrName, true
	}
	found := findRememberedSecrets(s.requests, owner, SecretQuery{Name: refOrName})
	if len(found) == 0 {
		return "", false
	}
	return found[0].Ref, true
}

// ResolveRefOrName is Resolve that also accepts a remembered secret's name.
func (s *SecretStore) ResolveRefOrName(refOrName, owner string) (string, error) {
	s.mu.Lock()
	ref, ok := s.lookupRefLocked(strings.TrimSpace(refOrName), owner)
	s.mu.Unlock()
	if !ok {
		return "", ErrSecretNotFound
	}
	return s.Resolve(ref, owner)
}

// Forget deletes one owner's secret by ref or name.
func (s *SecretStore) Forget(refOrName, owner string) (SecretMeta, error) {
	return s.forget(refOrName, owner, false)
}

func (s *SecretStore) forget(refOrName, owner string, exactRemembered bool) (SecretMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref, ok := s.lookupRefLocked(strings.TrimSpace(refOrName), owner)
	if !ok {
		return SecretMeta{}, ErrSecretNotFound
	}
	request := s.requests[ref]
	if exactRemembered && (ref != refOrName || !request.Remember || request.Status != "ready") {
		return SecretMeta{}, ErrSecretNotFound
	}
	if request.External != "" {
		return SecretMeta{}, ErrSecretSynced
	}
	delete(s.requests, ref)
	if err := s.saveStateLocked(); err != nil {
		s.requests[ref] = request
		return SecretMeta{}, err
	}
	if err := os.Remove(s.recordPath(ref)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return SecretMeta{}, fmt.Errorf("remove forgotten secret record: %w", err)
	}
	meta := secretMetaFromPersisted(request)
	meta.Status = "forgotten"
	return meta, nil
}

// PeekRequestByToken returns what a pending input link asks for, for the form page.
func (s *SecretStore) PeekRequestByToken(rawToken string) (SecretMeta, bool) {
	if rawToken == "" {
		return SecretMeta{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, request, ok := s.findRequestByTokenHashLocked(hashSecretToken(rawToken))
	if !ok || request.Status != "pending" || s.now().UnixNano() >= request.ExpiresAt {
		return SecretMeta{}, false
	}
	return secretMetaFromPersisted(request), true
}

// substituteSecretPlaceholders replaces every {"$secret": "<ref or name>"} object
// in value with the resolved secret. An optional prefix (for example "Bearer ")
// is validated before resolution. Return the new value and the plaintexts
// used, so the caller can redact them from results. value is not modified.
func substituteSecretPlaceholders(value any, resolve func(string) (string, error)) (any, []string, error) {
	switch typed := value.(type) {
	case map[string]any:
		_, hasPrefix := typed["prefix"]
		if raw, ok := typed["$secret"]; ok && (len(typed) == 1 || hasPrefix) {
			ref, ok := raw.(string)
			if !ok || strings.TrimSpace(ref) == "" {
				return nil, nil, ErrSecretNotFound
			}
			prefix := ""
			if hasPrefix {
				value, valid := typed["prefix"].(string)
				if !valid || len(typed) != 2 || strings.ContainsAny(value, "\r\n") {
					return nil, nil, errors.New("secret placeholder prefix must be a single-line string with no extra fields")
				}
				prefix = value
			}
			secret, err := resolve(ref)
			if err != nil {
				return nil, nil, err
			}
			if hasPrefix && (strings.TrimSpace(secret) == "" || strings.ContainsAny(secret, "\r\n")) {
				return nil, nil, errors.New("prefixed secret must be a non-empty single-line value")
			}
			if prefix != "" {
				return prefix + secret, []string{prefix + secret, secret}, nil
			}
			return secret, []string{secret}, nil
		}
		out := make(map[string]any, len(typed))
		var used []string
		for key, item := range typed {
			next, values, err := substituteSecretPlaceholders(item, resolve)
			if err != nil {
				return nil, nil, err
			}
			out[key] = next
			used = append(used, values...)
		}
		return out, used, nil
	case []any:
		out := make([]any, len(typed))
		var used []string
		for index, item := range typed {
			next, values, err := substituteSecretPlaceholders(item, resolve)
			if err != nil {
				return nil, nil, err
			}
			out[index] = next
			used = append(used, values...)
		}
		return out, used, nil
	default:
		return value, nil, nil
	}
}

func containsSecretPlaceholder(value any) bool {
	switch typed := value.(type) {
	case map[string]any:
		_, hasPrefix := typed["prefix"]
		if _, ok := typed["$secret"]; ok && (len(typed) == 1 || hasPrefix) {
			return true
		}
		for _, item := range typed {
			if containsSecretPlaceholder(item) {
				return true
			}
		}
	case []any:
		for _, item := range typed {
			if containsSecretPlaceholder(item) {
				return true
			}
		}
	}
	return false
}
