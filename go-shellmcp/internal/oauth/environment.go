package oauth

import (
	"errors"
	"maps"
	"strings"
	"unicode/utf8"
)

type environmentCredential struct {
	Ref     string            `json:"ref"`
	Binding string            `json:"binding"`
	Values  map[string]string `json:"values"`
}

// ValidateEnvironment validates literal values for a protected child environment.
// An empty map is not an implicit credential removal; empty values are valid.
func ValidateEnvironment(values map[string]string) error {
	if len(values) == 0 {
		return errors.New("protected MCP environment must be a nonempty string map")
	}
	for name, value := range values {
		if name == "" || name[0] >= '0' && name[0] <= '9' {
			return errors.New("invalid protected MCP environment name")
		}
		for _, c := range []byte(name) {
			if c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
				continue
			}
			return errors.New("invalid protected MCP environment name")
		}
		// JSON must preserve the exact value rather than replace invalid UTF-8.
		if strings.IndexByte(value, 0) >= 0 || !utf8.ValidString(value) {
			return errors.New("invalid protected MCP environment value")
		}
	}
	return nil
}

func validateEnvironmentStore(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("protected MCP environment requires persistent storage")
	}
	return nil
}

func validateEnvironmentIdentity(ref, binding string) error {
	if strings.TrimSpace(ref) == "" || strings.TrimSpace(binding) == "" {
		return errors.New("invalid protected MCP environment identity")
	}
	return nil
}

func resolveEnvironmentCredential(entries map[string]environmentCredential, id, ref, binding string) (map[string]string, error) {
	entry, exists := entries[id]
	if id == "" || validateEnvironmentIdentity(ref, binding) != nil || !exists ||
		entry.Ref != ref || entry.Binding != binding || ValidateEnvironment(entry.Values) != nil {
		return nil, errors.New("protected MCP environment is unavailable")
	}
	return maps.Clone(entry.Values), nil
}

func stageEnvironmentCredential(entries map[string]environmentCredential, id string, entry environmentCredential) map[string]environmentCredential {
	next := make(map[string]environmentCredential, len(entries)+1)
	maps.Copy(next, entries)
	entry.Values = maps.Clone(entry.Values)
	next[id] = entry
	return next
}

func retireEnvironmentCredential(entries map[string]environmentCredential, id string) (map[string]environmentCredential, bool) {
	if _, exists := entries[id]; id == "" || !exists {
		return entries, false
	}
	next := maps.Clone(entries)
	delete(next, id)
	return next, true
}

// StoreEnvironment durably stages credentials bound to one configured child.
// Publish the returned ID only after success, then retire the previous ID after
// its sessions have closed. Binding is the caller's opaque execution identity.
func (m *Manager) StoreEnvironment(ref, binding string, values map[string]string) (string, error) {
	if err := validateEnvironmentStore(m.path); err != nil {
		return "", err
	}
	if err := validateEnvironmentIdentity(ref, binding); err != nil {
		return "", err
	}
	if err := ValidateEnvironment(values); err != nil {
		return "", err
	}
	id, err := randomString(24)
	if err != nil {
		return "", errors.New("could not create protected MCP environment credential")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.loadLocked(); err != nil {
		return "", errors.New("protected MCP environment store is unavailable")
	}
	previous := m.state.Environments
	m.state.Environments = stageEnvironmentCredential(previous, id, environmentCredential{Ref: ref, Binding: binding, Values: values})
	if err := m.saveLocked(); err != nil {
		m.state.Environments = previous
		return "", errors.New("could not save protected MCP environment")
	}
	return id, nil
}

// Environment resolves a credential only for its original child and binding.
// Values are copied and remain literal: no environment expansion is performed.
func (m *Manager) Environment(id, ref, binding string) (map[string]string, error) {
	if err := validateEnvironmentStore(m.path); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.loadLocked(); err != nil {
		return nil, errors.New("protected MCP environment store is unavailable")
	}
	return resolveEnvironmentCredential(m.state.Environments, id, ref, binding)
}

// RemoveEnvironment retires an unused credential. Missing IDs are idempotent.
func (m *Manager) RemoveEnvironment(id string) error {
	if err := validateEnvironmentStore(m.path); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.loadLocked(); err != nil {
		return errors.New("protected MCP environment store is unavailable")
	}
	previous := m.state.Environments
	next, changed := retireEnvironmentCredential(previous, id)
	if !changed {
		return nil
	}
	m.state.Environments = next
	if err := m.saveLocked(); err != nil {
		m.state.Environments = previous
		return errors.New("could not save protected MCP environment")
	}
	return nil
}
