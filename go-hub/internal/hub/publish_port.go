package hub

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const publishPortTool = "publish_port"

var publishPortSegment = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)

func publishPortDefinition() map[string]any {
	return map[string]any{"name": publishPortTool, "description": "Resolve an already registered HTTP service to its browser URL.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"host": map[string]any{"type": "string"}, "port": map[string]any{"type": "integer"}}, "required": []string{"host", "port"}, "additionalProperties": false}, "annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false}}
}

func validPublishSegment(s string) bool {
	return s != "." && s != ".." && publishPortSegment.MatchString(s)
}

func (s *Server) publishPort(r *http.Request, args map[string]any) (map[string]any, int) {
	fail := func(status int, msg string) (map[string]any, int) {
		return map[string]any{"status": "failed", "error": msg}, status
	}
	if authorizeToolCall(r, "hub", publishPortTool) != nil {
		return fail(http.StatusForbidden, "access profile denies this tool")
	}
	host, ok := args["host"].(string)
	raw, err := json.Marshal(args["port"])
	port, numberErr := strconv.Atoi(string(raw))
	if len(args) != 2 || !ok || host == "" || err != nil || numberErr != nil || port < 1 || port > 65535 {
		return fail(http.StatusBadRequest, "host and integer port 1..65535 are required")
	}
	local, err := os.Hostname()
	if (err != nil || !strings.EqualFold(host, local)) && (s.cfg.HTTPServiceHost == "" || !strings.EqualFold(host, s.cfg.HTTPServiceHost)) {
		return fail(http.StatusNotFound, "no matching public HTTP service on this host")
	}
	origin, err := url.Parse(s.cfg.PublicOrigin)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil || (origin.Path != "" && origin.Path != "/") || origin.RawQuery != "" || origin.Fragment != "" {
		return fail(http.StatusServiceUnavailable, "configure an HTTPS public origin")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	profile, bound := AccessProfileFromRequest(r)
	return resolveRegisteredPort(s.agents, profile, bound, requestAccessMode(r) == accessModeReadonly, host, port, origin)
}

func resolveRegisteredPort(agents map[string]*Agent, profile AccessProfile, bound, readOnly bool, host string, port int, origin *url.URL) (map[string]any, int) {
	fail := func(status int, msg string) (map[string]any, int) {
		return map[string]any{"status": "failed", "error": msg}, status
	}
	var slug, name, launch string
	for _, agent := range agents {
		if bound && !containsString(profile.AllowedTargets, agent.AgentID) && !containsString(profile.AllowedTargets, "*") {
			continue
		}
		for _, raw := range sliceValue(agent.Meta["http_endpoints"]) {
			ep := mapValue(raw)
			if !isPublicCapability(ep) {
				continue
			}
			target, err := url.Parse(firstString(ep, "local_url"))
			if err != nil || target.Scheme != "http" || !isLoopbackServiceHost(target.Hostname()) || target.Port() != strconv.Itoa(port) || target.User != nil || target.RawQuery != "" || target.Fragment != "" || (target.Path != "" && target.Path != "/") {
				continue
			}
			candidate, endpoint := agentSlug(agent.AgentID), firstString(ep, "name")
			if !validPublishSegment(candidate) || !validPublishSegment(endpoint) {
				continue
			}
			path, pathOK := ep["launch_path"].(string)
			if ep["launch_path"] != nil && !pathOK || len(path) > 1024 {
				continue
			}
			valid := true
			if path != "" {
				for _, part := range strings.Split(strings.TrimSuffix(path, "/"), "/") {
					if !validPublishSegment(part) {
						valid = false
						break
					}
				}
			}
			if !valid {
				continue
			}
			if slug != "" {
				return fail(http.StatusConflict, "multiple matching public endpoints")
			}
			slug, name, launch = candidate, endpoint, path
		}
	}
	if slug == "" {
		return fail(http.StatusNotFound, "no matching public HTTP service on this host")
	}
	owners := 0
	for _, agent := range agents {
		if agentSlug(agent.AgentID) != slug && agentSlug(agent.Name) != slug {
			continue
		}
		owners++
		matches := 0
		for _, raw := range sliceValue(agent.Meta["http_endpoints"]) {
			if firstString(mapValue(raw), "name") == name {
				matches++
			}
		}
		if owners > 1 || matches != 1 {
			return fail(http.StatusConflict, "ambiguous service route")
		}
	}
	if readOnly {
		launch = ""
	}
	origin.Path = "/_services/" + slug + "/" + name + "/" + launch
	return map[string]any{"status": "ok", "host": host, "port": port, "url": origin.String()}, http.StatusOK
}
