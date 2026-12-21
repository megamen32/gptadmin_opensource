package hub

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

const (
	mcpSubscriptionMaxItems   = 64
	mcpSubscriptionTaskBudget = 256
	mcpSubscriptionMaxFrame   = 1 << 20
	mcpSubscriptionLifetime   = 5 * time.Minute
	mcpSubscriptionMeta       = "io.modelcontextprotocol/subscriptionId"
)

var (
	taskSubscriptionSlots = make(chan struct{}, 128)
	subscribedTaskCount   atomic.Int64
)

func subscriptionStrings(filter map[string]any, name string) ([]string, bool) {
	value, supplied := filter[name]
	if !supplied {
		return nil, true
	}
	items, ok := value.([]any)
	if !ok || len(items) > mcpSubscriptionMaxItems {
		return nil, false
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, value := range items {
		item, valid := value.(string)
		if !valid || item == "" || len(item) > 1024 || (name == "taskIds" && len(item) > 256) {
			return nil, false
		}
		if !seen[item] {
			out = append(out, item)
			seen[item] = true
		}
	}
	return out, true
}

// Revalidate credentials without writing an authentication reply into an SSE stream.
func (s *Server) subscriptionAuthorized(r *http.Request, principal string) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) < 7 || !strings.EqualFold(auth[:7], "Bearer ") {
		return false
	}
	token := strings.TrimSpace(auth[7:])
	if token == s.cfg.CtlToken && token != "" {
		return s.legacyCtlTokenAllowed()
	}
	claims, configured := s.existingMCPBearerClaims(token)
	if !configured {
		var err error
		claims, err = s.verifyJWTForRequest(r, token)
		if err != nil {
			return false
		}
	}
	// Drop the old profile even when the credential no longer binds to one.
	base := r.WithContext(context.WithValue(r.Context(), accessProfileContextKey{}, nil))
	fresh := s.applyAccessProfileContext(requestWithAuthClaims(base, claims), claims)
	return requestAccessStateFailure(fresh) == nil && operationPrincipal(fresh) == principal
}

// The stream samples the same caller-scoped catalogs and durable receipts as
// list/read/get. It has no replay log and never creates execution jobs.
func (s *Server) serveTaskSubscription(w http.ResponseWriter, r *http.Request, body map[string]any, owner string) {
	id := body["id"]
	params := mapValue(body["params"])
	filter, filterValid := params["notifications"].(map[string]any)
	fail := func(code int, message string) {
		writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
	}
	// The browser-specific bridge has already verified its separate origin.
	if origin := r.Header.Get("Origin"); origin != "" && r.Context().Value(browserGrepMeshConsentContextKey{}) == nil {
		expected := adminRequestOrigin(r)
		trusted := s.acceptedPublicURLs(s.cfg.PublicOrigin)
		if !(len(r.Header.Values("Origin")) == 1 && (publicURLMatchesAny(origin, trusted) || isLoopbackPublicURL(expected) && strings.EqualFold(origin, expected))) {
			writeJSON(w, http.StatusForbidden, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32003, "message": "subscription origin is not allowed"}})
			return
		}
	}
	switch id.(type) {
	case string, float64, int, json.Number:
	default:
		fail(-32602, "subscription request id is required")
		return
	}
	if !filterValid || filter == nil {
		fail(-32602, "notifications must be an object")
		return
	}
	if _, hasTasks := filter["taskIds"]; hasTasks && !mcpTasksOptedIn(params) {
		writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "error": mcpTasksCapabilityError(true)})
		return
	}
	ids, validIDs := subscriptionStrings(filter, "taskIds")
	uris, validURIs := subscriptionStrings(filter, "resourceSubscriptions")
	if !validIDs || !validURIs {
		fail(-32602, "invalid taskIds or resourceSubscriptions (maximum 64 items per filter)")
		return
	}
	for _, name := range []string{"toolsListChanged", "resourcesListChanged", "promptsListChanged"} {
		if value, present := filter[name]; present {
			if _, ok := value.(bool); ok {
				continue
			}
			fail(-32602, name+" must be a boolean")
			return
		}
	}
	select {
	case taskSubscriptionSlots <- struct{}{}:
		defer func() { <-taskSubscriptionSlots }()
	default:
		fail(-32603, "subscription capacity reached")
		return
	}
	if len(ids) != 0 {
		count := int64(len(ids))
		defer subscribedTaskCount.Add(-count)
		if subscribedTaskCount.Add(count) > mcpSubscriptionTaskBudget {
			fail(-32603, "task subscription capacity reached")
			return
		}
	}
	for _, taskID := range ids {
		if r.Context().Err() != nil {
			return
		}
		if _, rpcErr := s.mcpTaskGetForRequest(r, taskID, owner); rpcErr != nil {
			if intFromAny(mapValue(rpcErr)["code"]) == -32602 {
				fail(-32602, "unknown taskId")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "error": rpcErr})
			return
		}
	}
	// No snapshot or network I/O may pin the authentication generation gate.
	releaseAuthAdmission(r)
	if _, ok := w.(http.Flusher); !ok {
		fail(-32603, "streaming is unavailable")
		return
	}
	accepted := map[string]any{}
	if len(ids) != 0 {
		accepted["taskIds"] = ids
	}
	watchTools, watchResources := owner == "" && filter["toolsListChanged"] == true, owner == "" && filter["resourcesListChanged"] == true
	if watchTools {
		accepted["toolsListChanged"] = true
	}
	if watchResources {
		accepted["resourcesListChanged"] = true
	}
	resourceURIs := make([]string, 0, len(uris))
	if owner == "" {
		for _, uri := range uris {
			switch uri {
			case "gptadmin://servers", "gptadmin://agents", mcpSchemaIndexURI:
				resourceURIs = append(resourceURIs, uri)
			}
		}
	}
	if len(resourceURIs) != 0 {
		accepted["resourceSubscriptions"] = resourceURIs
	}
	catalog := func(refresh bool) map[string][32]byte {
		return s.subscriptionCatalog(r, watchTools, watchResources, resourceURIs, refresh)
	}
	lastCatalog := catalog(false)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	writeFrame := func(frame string, data []byte) bool {
		if r.Context().Err() != nil {
			return false
		}
		_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
		defer controller.SetWriteDeadline(time.Time{})
		_, err := fmt.Fprintf(w, frame, data)
		return err == nil && controller.Flush() == nil
	}
	writeEvent := func(value any) bool {
		data, err := json.Marshal(s.maskOutput(r, value, false))
		return err == nil && len(data) <= mcpSubscriptionMaxFrame && writeFrame("data: %s\n\n", data)
	}
	meta := map[string]any{mcpSubscriptionMeta: id}
	notify := func(method string, params map[string]any) bool {
		params["_meta"] = meta
		return writeEvent(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	}
	finish := func() {
		writeEvent(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"resultType": "complete", "_meta": meta}})
	}
	if !notify("notifications/subscriptions/acknowledged", map[string]any{"notifications": accepted}) {
		return
	}
	principal := operationPrincipal(r)
	last := make(map[string][32]byte, len(ids))
	deadline := time.NewTimer(mcpSubscriptionLifetime)
	defer deadline.Stop()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var nextCatalogRefresh time.Time
	for {
		if r.Context().Err() != nil || !s.subscriptionAuthorized(r, principal) {
			return
		}
		refresh := (watchTools || watchResources) && time.Now().After(nextCatalogRefresh)
		if refresh {
			nextCatalogRefresh = time.Now().Add(3 * time.Second)
		}
		currentCatalog := catalog(refresh)
		if refresh && !s.subscriptionAuthorized(r, principal) {
			return
		}
		for key, value := range currentCatalog {
			if lastCatalog[key] == value {
				continue
			}
			method, payload := key, map[string]any{}
			if !strings.HasPrefix(key, "notifications/") {
				method, payload["uri"] = "notifications/resources/updated", key
			}
			if !notify(method, payload) {
				return
			}
		}
		lastCatalog = currentCatalog
		for _, taskID := range ids {
			if r.Context().Err() != nil {
				return
			}
			value, rpcErr := s.mcpTaskGetForRequest(r, taskID, owner)
			// A revoked profile or lost receipt closes the stream without leaking
			// either the previous result or the existence of the task.
			if rpcErr != nil {
				return
			}
			task := cloneMap(mapValue(value))
			delete(task, "resultType")
			taskMeta := cloneMap(mapValue(task["_meta"]))
			taskMeta[mcpSubscriptionMeta] = id
			task["_meta"] = taskMeta
			fingerprint := cloneMap(task)
			fingerprintMeta := cloneMap(taskMeta)
			progress := cloneMap(mapValue(fingerprintMeta["io.gptadmin/taskProgress"]))
			delete(progress, "elapsedMs")
			if len(progress) > 0 {
				fingerprintMeta["io.gptadmin/taskProgress"] = progress
			}
			fingerprint["_meta"] = fingerprintMeta
			encoded, err := json.Marshal(fingerprint)
			if err != nil {
				return
			}
			digest := sha256.Sum256(encoded)
			if digest == last[taskID] {
				continue
			}
			if !writeEvent(map[string]any{"jsonrpc": "2.0", "method": "notifications/tasks", "params": task}) {
				finish()
				return
			}
			last[taskID] = digest
		}
		select {
		case <-r.Context().Done():
			return
		case <-s.stopSubscriptions:
			finish()
			return
		case <-deadline.C:
			finish()
			return
		case <-heartbeat.C:
			if !writeFrame(":%s\n\n", nil) {
				return
			}
		case <-ticker.C:
		}
	}
}

func (s *Server) subscriptionCatalog(r *http.Request, tools, resources bool, uris []string, refresh bool) map[string][32]byte {
	out := make(map[string][32]byte, len(uris)+2)
	fingerprint := func(key string, value any) {
		data, _ := json.Marshal(value)
		out[key] = sha256.Sum256(data)
	}
	if tools || resources {
		mounts, _ := s.appMountsForRequest(r, refresh)
		if tools {
			fingerprint("notifications/tools/list_changed", s.rootMCPTools(r, mounts, false))
		}
		if resources {
			rows := searchChildToolMaps(s.rootMCPResources(r, mounts)["resources"])
			for i, row := range rows {
				// Cached content freshness is a resource update, not a list change.
				rows[i] = cloneMap(row)
				delete(rows[i], "_meta")
			}
			fingerprint("notifications/resources/list_changed", rows)
		}
	}
	for _, uri := range uris {
		fingerprint(uri, s.appsSDKResourceRead(r, uri))
	}
	return out
}
