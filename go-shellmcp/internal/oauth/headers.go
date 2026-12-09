package oauth

import (
	"errors"
	"maps"
)

type headerCredential struct {
	Ref    string            `json:"ref"`
	URL    string            `json:"url"`
	Values map[string]string `json:"values"`
}

// StoreHeaders stages a new credential. The caller publishes its ID in the
// registry only after this write succeeds, then retires the previous ID.
func (m *Manager) StoreHeaders(ref, endpoint string, values map[string]string) (string, error) {
	id, err := randomString(24)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.loadLocked(); err != nil {
		return "", err
	}
	if m.state.Headers == nil {
		m.state.Headers = make(map[string]headerCredential)
	}
	m.state.Headers[id] = headerCredential{Ref: ref, URL: endpoint, Values: maps.Clone(values)}
	if err := m.saveLocked(); err != nil {
		delete(m.state.Headers, id)
		return "", err
	}
	return id, nil
}

func (m *Manager) Headers(id, ref, endpoint string) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.loadLocked(); err != nil {
		return nil, err
	}
	entry, ok := m.state.Headers[id]
	if !ok || entry.Ref != ref || entry.URL != endpoint {
		return nil, errors.New("protected MCP headers are unavailable")
	}
	return maps.Clone(entry.Values), nil
}

func (m *Manager) RemoveHeaders(id string) error {
	if id == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.loadLocked(); err != nil {
		return err
	}
	entry, ok := m.state.Headers[id]
	if !ok {
		return nil
	}
	delete(m.state.Headers, id)
	if err := m.saveLocked(); err != nil {
		m.state.Headers[id] = entry
		return err
	}
	return nil
}
