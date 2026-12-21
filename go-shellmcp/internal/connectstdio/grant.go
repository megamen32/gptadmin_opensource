package connectstdio

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
)

var ErrDenied = errors.New("direct MCP access denied")

// Delivery is constructed by the authenticated receiver, never decoded from MCP.
type Delivery struct {
	Peer, Service, TaskID string
	PeerKey               []byte
	Revoked               <-chan struct{}
}

// Grant is supplied by the receiver, never by the MCP request or pairing ticket.
type Grant struct {
	ApprovalID     string   `json:"approval_id,omitempty"`
	Tools          []string `json:"tools"`
	ReadRoots      []string `json:"read_roots,omitempty"`
	WriteRoots     []string `json:"write_roots,omitempty"`
	ManagedRef     string   `json:"managed_ref,omitempty"`
	ConfigRevision string   `json:"config_revision,omitempty"`
	Generation     uint64   `json:"-"`
}

// A managed tool is never dispatched through the built-in executor.
func (g Grant) Allows(name string) bool {
	if !slices.Contains(g.Tools, name) {
		return false
	}
	if g.ManagedRef != "" {
		return name != "" && name != "*" && strings.TrimSpace(name) == name && !strings.ContainsRune(name, 0)
	}
	switch name {
	case "system_resource_summary":
		return true
	case "system_inspect":
		return len(g.ReadRoots) != 0
	case "file_editor", "file_transfer":
		return len(g.ReadRoots)+len(g.WriteRoots) != 0
	default:
		return false
	}
}

func (g Grant) Validate(ceiling []string) error {
	if len(g.Tools) == 0 {
		return ErrDenied
	}
	if g.ManagedRef == "" && g.ConfigRevision != "" {
		return ErrDenied
	}
	// A generic child cannot enforce the executor's folder ACL.
	if g.ManagedRef != "" && (strings.TrimSpace(g.ManagedRef) != g.ManagedRef || strings.ContainsRune(g.ManagedRef, 0) || len(g.ReadRoots)+len(g.WriteRoots) != 0) {
		return ErrDenied
	}
	for _, name := range g.Tools {
		if !g.Allows(name) {
			return ErrDenied
		}
	}
	for _, roots := range [][]string{g.ReadRoots, g.WriteRoots} {
		for _, root := range roots {
			if !filepath.IsAbs(root) || filepath.Clean(root) != root || strings.ContainsRune(root, 0) || !within(root, ceiling) {
				return ErrDenied
			}
		}
	}
	return nil
}

func (g Grant) Snapshot() Grant {
	g.Tools = slices.Clone(g.Tools)
	g.ReadRoots = slices.Clone(g.ReadRoots)
	g.WriteRoots = slices.Clone(g.WriteRoots)
	return g
}

func within(root string, ceiling []string) bool {
	for _, base := range ceiling {
		if !filepath.IsAbs(base) || filepath.Clean(base) != base {
			continue
		}
		rel, err := filepath.Rel(base, root)
		if err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return true
		}
	}
	return false
}
