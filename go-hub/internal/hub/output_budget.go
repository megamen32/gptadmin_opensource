package hub

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// aiOutputBudget is the single value-to-wire decision used by AI-facing
// result paths. The complete value is retained before a preview is built.
func (s *Server) aiOutputBudget(r *http.Request, value any, budget int, query, name string) (any, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if len(encoded) <= budget {
		return value, nil
	}
	principal := operationPrincipal(r)
	if principal == "" {
		return nil, errors.New("authenticated principal is required to store an oversized result")
	}
	store, err := s.contentStoreForExec()
	if err != nil {
		return nil, err
	}
	format := "json"
	text := string(encoded)
	if v, ok := value.(string); ok {
		format, text = "text", v
	}
	source, err := store.SaveFormatted(principal, name, "ai-egress", format, text)
	if err != nil {
		return nil, err
	}
	descriptor := map[string]any{
		"content_id":  source.ID,
		"source":      source.ID,
		"bytes":       source.Bytes,
		"truncated":   true,
		"next_action": "Use mcp.content.search to find a relevant part, mcp.content.readAll to read the full value, or expand the content handle.",
	}
	s.addBudgetPreview(store, principal, source, query, descriptor, budget)
	return descriptor, nil
}

func (s *Server) addBudgetPreview(store *ContentStore, principal string, source ContentSource, query string, descriptor map[string]any, budget int) {
	store.addOverflowPreview(principal, source, query, descriptor, budget, 0)
	if _, ok := descriptor["top_chunks"]; !ok {
		return
	}
	var parts []string
	for _, raw := range descriptor["top_chunks"].([]overflowChunk) {
		parts = append(parts, raw.Text)
	}
	descriptor["preview"] = strings.Join(parts, "\n")
}
