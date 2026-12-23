package server

import (
	"html/template"
	"net/http"
	"strings"
)

var oauthCallbackPage = template.Must(template.New("mcp-oauth-callback").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><title>Bez Hands child MCP</title></head>
<body><p>{{.Message}}</p><script>window.close();</script></body></html>`))

func (s *Server) oauthCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; base-uri 'none")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	if s.oauthManager == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "outbound OAuth is unavailable"})
		return
	}
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if providerError := strings.TrimSpace(r.URL.Query().Get("error")); providerError != "" {
		s.oauthManager.Cancel(state)
		s.renderOAuthCallback(w, http.StatusBadRequest, "Authorization was not completed.")
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if err := s.oauthManager.Complete(r.Context(), state, code); err != nil {
		s.renderOAuthCallback(w, http.StatusBadRequest, "Authorization could not be completed.")
		return
	}
	s.renderOAuthCallback(w, http.StatusOK, "Authorization completed. You may close this window.")
}

func (s *Server) renderOAuthCallback(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = oauthCallbackPage.Execute(w, map[string]string{"Message": message})
}
