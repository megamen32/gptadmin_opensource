package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

type adminMCPAttachKey struct{}

type adminMCPAttachRequest struct {
	Action    string   `json:"action"`
	Target    string   `json:"target"`
	Ref       string   `json:"ref"`
	Name      string   `json:"name"`
	URL       string   `json:"url"`
	Transport string   `json:"transport"`
	Auth      string   `json:"auth"`
	Bearer    string   `json:"bearer"`
	Command   string   `json:"command"`
	Args      []string `json:"args"`
	Headers   []struct {
		Name      string `json:"name"`
		Value     string `json:"value"`
		Sensitive bool   `json:"sensitive"`
	} `json:"headers"`
}

var adminMCPRef = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
var adminMCPBearer = regexp.MustCompile(`^[a-zA-Z0-9._~+/-]+=*$`)
var adminMCPHeaderName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]{1,64}$")
var adminMCPSensitiveHeader = regexp.MustCompile(`(?i)(authorization|cookie|token|key|secret|password|passwd|credential|signature)`)
var adminMCPTailscaleIP = netip.MustParsePrefix("100.64.0.0/10")

func (s *Server) handleAdminMCPAttach(w http.ResponseWriter, r *http.Request, action, target string, raw map[string]any) {
	fail := func(status int, detail string) { writeJSON(w, status, map[string]any{"detail": detail}) }
	// The new mutation is for the dashboard owner or existing direct CTL auth.
	// Delegated OAuth admin access does not acquire a new mutation surface.
	if !(s.cfg.AdminPassword != "" && s.adminSessionValid(r)) && !(s.cfg.CtlToken != "" && tokenMatches(r, s.cfg.CtlToken) && s.legacyCtlTokenAllowed()) {
		fail(http.StatusForbidden, "MCP attachment requires owner or CTL authentication")
		return
	}
	if action == "attach_targets" {
		s.mu.Lock()
		machines := make([]map[string]any, 0)
		for id, agent := range s.agents {
			state, status := s.adminMCPMachineStateLocked(id)
			if status != http.StatusNotFound && status != http.StatusForbidden {
				machines = append(machines, map[string]any{"target": id, "name": agent.Name, "state": state, "reachable": status == http.StatusOK,
					"local": s.localExecutors[id] != nil || truthyAny(agent.Meta["local_install"])})
			}
		}
		s.mu.Unlock()
		sort.Slice(machines, func(i, j int) bool { return firstString(machines[i], "target") < firstString(machines[j], "target") })
		writeJSON(w, http.StatusOK, map[string]any{"machines": machines})
		return
	}
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType != "application/json" {
		fail(http.StatusUnsupportedMediaType, "MCP attachment requires JSON")
		return
	}
	encoded, _ := json.Marshal(raw)
	var req adminMCPAttachRequest
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if len(encoded) > 48*1024 || decoder.Decode(&req) != nil {
		fail(http.StatusBadRequest, "invalid MCP attachment fields")
		return
	}
	config, secrets, warning, err := req.config()
	if err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	state, status := s.adminMCPMachineStateLocked(target)
	s.mu.Unlock()
	if status != http.StatusOK {
		fail(status, state)
		return
	}
	control := "control:" + strings.TrimPrefix(target, "shell:")
	r = nonAgentWorkflow(r)
	// Older executors accept unknown config fields. Check before sending a
	// definition so they cannot ignore protection or overwrite an unmanaged ref.
	capabilities, capabilityStatus := s.executeMCPTool(r, control, "mcp_manage", map[string]any{"action": "list"}, false, 8*time.Second, "")
	supported, _ := findMCPManagePayload(capabilities, "admin_attach", 0)
	if capabilityStatus != http.StatusOK || supported != true {
		fail(http.StatusConflict, "MCP attachment is unavailable on this machine")
		return
	}
	// Bind a replacement to the same snapshot used for capability admission.
	agents, listErr := extractMCPManageAgents(capabilities)
	conditional, capabilityErr := findMCPManagePayload(capabilities, "conditional_updates", 0)
	if listErr != nil || capabilityErr != nil {
		fail(http.StatusBadGateway, "MCP configuration snapshot is unavailable")
		return
	}
	writeArgs, err := mcpAttachConditionalArgs(config, agents, conditional == true)
	if err != nil {
		fail(http.StatusConflict, err.Error())
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), adminMCPAttachKey{}, secrets))
	result, status := s.executeMCPTool(r, control, "mcp_manage", writeArgs, false, 12*time.Second, "")
	savedRef, resultErr := findMCPManagePayload(result, "ref", 0)
	if status != http.StatusOK || resultErr != nil || savedRef != req.Ref {
		if status < 400 {
			status = http.StatusBadGateway
		}
		fail(status, "MCP attachment was not confirmed; check its status on the machine")
		return
	}
	response := map[string]any{"ref": req.Ref, "protocol_health": "unchecked"}
	if warning != "" {
		response["warning"] = warning
	}
	if req.Auth != "oauth" {
		probe, status := s.executeMCPTool(r, control, "mcp_tools", map[string]any{"ref": req.Ref}, false, 8*time.Second, "")
		tools, err := findMCPManagePayload(probe, "tools", 0)
		if _, ok := tools.([]any); status == http.StatusOK && err == nil && ok {
			response["protocol_health"] = "ready"
		} else {
			response["protocol_health"] = "failed"
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "target": target, "action": action, "response": response})
}

// The shell queue, which owns mcp_manage, must already have an approved poller.
// Callers hold s.mu, including the final check at queue admission.
func (s *Server) adminMCPMachineStateLocked(target string) (string, int) {
	agent := s.agents[target]
	name, shell := strings.CutPrefix(target, "shell:")
	if !shell || name == "" || name != canonicalShellQueueName(name) || agent == nil || agent.Kind != "virtual_shell" {
		return "Machine is not registered", http.StatusNotFound
	}
	if !truthyAny(agent.Meta["approved"]) || agent.Status == "awaiting_approval" {
		return "Machine is not approved", http.StatusForbidden
	}
	if agent.Status == "online" && agent.LastSeen > 0 && s.agentLifecycleStatusLocked(agent.LastSeen) == "online" {
		return "online", http.StatusOK
	}
	if agent.Status == "online" || agent.Status == "" {
		return "stale", http.StatusConflict
	}
	return agent.Status, http.StatusConflict
}

func (req adminMCPAttachRequest) config() (map[string]any, []string, string, error) {
	if !adminMCPRef.MatchString(req.Ref) || len(req.Name) > 128 || strings.ContainsFunc(req.Name, unicode.IsControl) {
		return nil, nil, "", errors.New("invalid MCP name or ref")
	}
	config := map[string]any{"ref": req.Ref, "name": strings.TrimSpace(req.Name), "admin_attached": true}
	if req.URL == "" {
		if req.Command == "" || len(req.Command) > 512 || strings.TrimSpace(req.Command) != req.Command || strings.ContainsFunc(req.Command, unicode.IsControl) ||
			(req.Transport != "" && req.Transport != "stdio") || (req.Auth != "" && req.Auth != "none") || req.Bearer != "" || len(req.Headers) != 0 || len(req.Args) > 64 {
			return nil, nil, "", errors.New("stdio requires an executable and literal arguments, without HTTP settings")
		}
		for _, arg := range req.Args {
			if len(arg) > 2048 || strings.ContainsRune(arg, 0) {
				return nil, nil, "", errors.New("invalid stdio argument")
			}
		}
		config["command"], config["args"] = req.Command, req.Args
		return config, nil, "", nil
	}
	if req.Command != "" || len(req.Args) != 0 || len(req.URL) > 2048 || len(req.Headers) > 12 ||
		(req.Transport != "" && req.Transport != "streamable-http" && req.Transport != "sse") {
		return nil, nil, "", errors.New("invalid remote MCP settings")
	}
	endpoint, err := url.Parse(req.URL)
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || strings.Contains(req.URL, "#") ||
		(endpoint.Scheme != "http" && endpoint.Scheme != "https") || strings.ContainsFunc(req.URL, unicode.IsSpace) {
		return nil, nil, "", errors.New("MCP URL must be an absolute HTTP(S) URL without credentials or a fragment")
	}
	for key := range endpoint.Query() {
		if adminMCPSensitiveHeader.MatchString(key) {
			return nil, nil, "", errors.New("use protected headers for credentials instead of the URL")
		}
	}
	config["url"] = req.URL
	if req.Transport != "" {
		config["transport"] = req.Transport
	}
	ordinary, protected, seen := map[string]string{}, map[string]string{}, map[string]bool{}
	switch req.Auth {
	case "", "none", "oauth":
		if req.Bearer != "" {
			return nil, nil, "", errors.New("bearer token requires Bearer authentication")
		}
		if req.Auth == "oauth" {
			config["oauth"] = true
		}
	case "bearer":
		if len(req.Bearer) > 4096 || !adminMCPBearer.MatchString(req.Bearer) {
			return nil, nil, "", errors.New("invalid bearer token")
		}
		protected["Authorization"] = "Bearer " + req.Bearer
	default:
		return nil, nil, "", errors.New("invalid authentication method")
	}
	for _, header := range req.Headers {
		name := strings.ToLower(header.Name)
		if !adminMCPHeaderName.MatchString(header.Name) || seen[name] || adminMCPReservedHeader(name) ||
			(name == "authorization" && req.Auth != "" && req.Auth != "none") {
			return nil, nil, "", errors.New("invalid, duplicate, reserved or conflicting HTTP header name")
		}
		if len(header.Value) > 2048 || strings.ContainsFunc(header.Value, func(r rune) bool { return r < ' ' && r != '\t' || r == 127 }) {
			return nil, nil, "", errors.New("invalid HTTP header value")
		}
		seen[name] = true
		if header.Sensitive || adminMCPSensitiveHeader.MatchString(name) {
			if strings.TrimSpace(header.Value) == "" {
				return nil, nil, "", errors.New("protected HTTP header value is required")
			}
			protected[header.Name] = header.Value
		} else {
			ordinary[header.Name] = header.Value
		}
	}
	warning := ""
	if endpoint.Scheme == "http" {
		private := adminMCPPrivateHost(endpoint.Hostname())
		if !private && (len(protected) != 0 || req.Auth == "oauth") {
			return nil, nil, "", errors.New("public MCP URLs require HTTPS when using credentials")
		}
		warning = "unencrypted_http"
	}
	if len(ordinary) != 0 {
		config["headers"] = ordinary
	}
	secrets := make([]string, 0, len(protected)+1)
	if len(protected) != 0 {
		config["protected_headers"] = protected
		for key, value := range protected {
			secrets = append(secrets, value)
			if key == "Authorization" && req.Bearer != "" {
				secrets = append(secrets, req.Bearer)
			}
		}
	}
	return config, secrets, warning, nil
}

func adminMCPReservedHeader(name string) bool {
	if strings.HasPrefix(name, "mcp-") || strings.HasPrefix(name, "proxy-") || strings.HasPrefix(name, "sec-") || strings.HasPrefix(name, "x-forwarded-") {
		return true
	}
	switch name {
	case "accept", "accept-encoding", "content-type", "content-length", "content-encoding", "connection", "host", "transfer-encoding", "trailer", "te", "upgrade", "keep-alive", "origin", "forwarded", "last-event-id", "user-agent", "expect":
		return true
	}
	return false
}

func adminMCPPrivateHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || adminMCPTailscaleIP.Contains(ip)
}
