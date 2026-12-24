package hub

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// A connection may give up a root tool it does not need. The choice is stored
// in the connection's own record, so it travels with access state, survives
// restarts and never touches a profile that other connections share. Unlike a
// presentation setting it refuses calls as well.
var switchableConnectionTools = []string{exposeToolName}

// withToolSwitch returns the turned-off tools after one change, in a fixed order.
func withToolSwitch(disabled []string, tool string, enabled bool) []string {
	var next []string
	for _, name := range switchableConnectionTools {
		off := slices.Contains(disabled, name)
		if name == tool {
			off = !enabled
		}
		if off {
			next = append(next, name)
		}
	}
	return next
}

// connectionWithoutTool names the record that turns a tool off for the caller:
// a named token, one sign-in, or the app registration behind that sign-in.
func (s *Server) connectionWithoutTool(r *http.Request, tool string) (string, bool) {
	if r == nil {
		return "", false
	}
	claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	if len(claims) == 0 {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if token := firstString(claims, "jti"); token != "" {
		if record, ok := s.managedMCP[token]; ok {
			return token, slices.Contains(record.DisabledTools, tool)
		}
	}
	id := oauthConnectionID(claims)
	client := s.oauthClients[id]
	if slices.Contains(client.DisabledTools, tool) {
		return id, true
	}
	app := client.RegistrationID
	return app, app != "" && slices.Contains(s.oauthClients[app].DisabledTools, tool)
}

// exposeOffered reports whether expose_service exists for this caller at all.
// Permission is a separate question, answered by role, profile and approvals.
func (s *Server) exposeOffered(r *http.Request) bool {
	if !bezhookEnabled(s.cfg.BezHookEnabled) {
		return false
	}
	_, off := s.connectionWithoutTool(r, exposeToolName)
	return !off
}

// exposeRefusal explains a call of a tool that is not offered.
func (s *Server) exposeRefusal(r *http.Request) (map[string]any, int) {
	if !bezhookEnabled(s.cfg.BezHookEnabled) {
		return map[string]any{"status": "failed", "error": "tool unavailable"}, http.StatusNotFound
	}
	id, _ := s.connectionWithoutTool(r, exposeToolName)
	return map[string]any{"status": "failed", "error": "expose_service is turned off for this connection. Do not retry. An owner can turn it on with access_clients({action:'set_tool',id:'" + id + "',tool:'expose_service',enabled:true})"}, http.StatusForbidden
}

// hubToolsForRequest is the hub catalog without the tools the caller gave up.
func (s *Server) hubToolsForRequest(r *http.Request) []map[string]any {
	tools := s.hubTools()
	if s.exposeOffered(r) {
		return tools
	}
	return slices.DeleteFunc(slices.Clone(tools), func(tool map[string]any) bool { return firstString(tool, "name") == exposeToolName })
}

// adminClientTool turns one root tool on or off for one connection.
func (s *Server) adminClientTool(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPut {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "use PUT"})
		return
	}
	id, err := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/admin/api/client-tools/"))
	if err != nil || id == "" || strings.ContainsAny(id, "/\\") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "invalid connection id"})
		return
	}
	var req struct {
		Tool    string `json:"tool"`
		Enabled *bool  `json:"enabled"`
	}
	if err := readBoundedJSON(r, &req); err != nil || req.Enabled == nil || !slices.Contains(switchableConnectionTools, req.Tool) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "send tool (" + strings.Join(switchableConnectionTools, ", ") + ") and enabled (true or false)"})
		return
	}
	if err := s.refreshAccessState(); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "access state unavailable"})
		return
	}
	disabled, status, err := s.storeToolSwitch(id, req.Tool, *req.Enabled)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": err.Error()})
		return
	}
	if status != http.StatusOK {
		writeJSON(w, status, map[string]any{"detail": "no active connection has this id; take id from access_clients list"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "tool": req.Tool, "enabled": *req.Enabled, "disabled_tools": append([]string{}, disabled...),
		"note": "Applies from the next call. Links that are already open keep working until they expire; revoke them from the connection that created them."})
}

func (s *Server) storeToolSwitch(id, tool string, enabled bool) ([]string, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if record, ok := s.managedMCP[id]; ok {
		if record.RevokedAt != 0 || record.TokenKind == "oauth_refresh" || record.TokenKind == "legacy_ctl" {
			return nil, http.StatusNotFound, nil
		}
		record.DisabledTools = withToolSwitch(record.DisabledTools, tool, enabled)
		s.managedMCP[id] = record
		return record.DisabledTools, http.StatusOK, s.saveManagedMCPStateLocked()
	}
	client, ok := s.oauthClients[id]
	if !ok || client.Revoked {
		return nil, http.StatusNotFound, nil
	}
	client.DisabledTools = withToolSwitch(client.DisabledTools, tool, enabled)
	s.oauthClients[id] = client
	return client.DisabledTools, http.StatusOK, s.saveOAuthClientsStateLocked()
}
