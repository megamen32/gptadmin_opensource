package hub

import (
	"encoding/json"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// A child MCP's OAuth provider redirects the user's browser here, on the
// Hub's public origin, instead of to the executor's loopback listener that
// only works on that machine. The Hub relays the one-time state and code to
// the executor that started the flow; the executor exchanges them itself, so
// no token passes through the Hub.
const childOAuthCallbackPrefix = "/oauth/child-callback/"

var childOAuthHostPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// withChildOAuthRedirect fills redirect_uri for control:<host> mcp_manage
// oauth_start when the caller gave none. Pure: returns a copy when it changes.
func withChildOAuthRedirect(target, tool string, args map[string]any, origin string) map[string]any {
	host, ok := childOAuthHost(target)
	if !ok || tool != "mcp_manage" || firstString(args, "action") != "oauth_start" || firstString(args, "redirect_uri") != "" {
		return args
	}
	if !childOAuthHostPattern.MatchString(host) || !strings.HasPrefix(origin, "https://") {
		return args
	}
	out := cloneMap(args)
	out["redirect_uri"] = strings.TrimRight(origin, "/") + childOAuthCallbackPrefix + url.PathEscape(host)
	return out
}

// childOAuthHost accepts both surfaces that reach a host's mcp_manage:
// control:<host> and the backing shell:<host>.
func childOAuthHost(target string) (string, bool) {
	for _, prefix := range []string{"control:", "shell:"} {
		if host, ok := strings.CutPrefix(target, prefix); ok && host != "hub" {
			return host, true
		}
	}
	return "", false
}

func (s *Server) childOAuthCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	host, _ := url.PathUnescape(strings.TrimPrefix(r.URL.Path, childOAuthCallbackPrefix))
	q := r.URL.Query()
	state := strings.TrimSpace(q.Get("state"))
	if !childOAuthHostPattern.MatchString(host) || state == "" || len(state) > 256 {
		renderChildOAuthPage(w, http.StatusBadRequest, "Invalid authorization callback.")
		return
	}
	args := map[string]any{"action": "oauth_complete", "state": state}
	if providerError := strings.TrimSpace(q.Get("error")); providerError != "" {
		args["error"] = providerError
	} else {
		args["code"] = q.Get("code")
	}
	target := "control:" + host
	// The browser carries no Hub credential. Authority comes from the
	// one-time state the executor issued; this profile can only reach this
	// exact target and tool.
	request := nonAgentWorkflow(requestWithAccessProfile(requestWithAuthClaims(r, map[string]any{"sub": "oauth-callback", "client_id": "oauth-callback", "scope": "gptadmin.read gptadmin.exec", "access_mode": accessModeFull}), AccessProfile{ID: "automation:oauth-callback", AccessMode: accessModeFull, ApprovalMode: approvalModeUnrestricted, AllowedTargets: []string{target}, AllowedTools: []string{"mcp_manage"}, Version: 1}))
	result, status := s.executeMCPTool(request, target, "mcp_manage", args, false, 30*time.Second, "")
	terminal, _ := codeModeCallTerminal(result, codeModeInnerResult(result), status)
	if terminal != "completed" || codeModeUsableIsError(result) || !childOAuthCompleted(result) {
		s.authAudit("child_oauth_callback_failed", r, map[string]any{"target": target, "status": status})
		renderChildOAuthPage(w, http.StatusBadGateway, "Authorization could not be completed. Start it again from your assistant.")
		return
	}
	s.authAudit("child_oauth_callback_ok", r, map[string]any{"target": target})
	renderChildOAuthPage(w, http.StatusOK, "Authorization completed. You may close this window.")
}

// childOAuthCompleted requires the executor's explicit completion receipt.
func childOAuthCompleted(result map[string]any) bool {
	value := mapValue(codeModeUsableValueForTool(result, "", "mcp_call"))
	if value["completed"] == true {
		return true
	}
	encoded, _ := json.Marshal(result)
	return strings.Contains(string(encoded), `"completed":true`)
}

// codeModeUsableIsError reports a child-level failure inside a completed relay.
func codeModeUsableIsError(result map[string]any) bool {
	value := mapValue(codeModeUsableValueForTool(result, "", "mcp_manage"))
	return truthyAny(value["isError"]) || truthyAny(mapValue(result["response"])["isError"])
}

func renderChildOAuthPage(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>GPTAdmin</title><style>body{font-family:system-ui,sans-serif;background:#070a12;color:#e5eefc;display:grid;place-items:center;min-height:100vh;margin:0}</style></head><body><p>` + html.EscapeString(message) + `</p></body></html>`))
}
