package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/resourcewire"
)

var managedResourceStreamSlots = make(chan struct{}, 128)

func managedResourceAccepts(header string) bool {
	jsonOK, streamOK := false, false
	for _, part := range strings.Split(header, ",") {
		media, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		if q := params["q"]; q != "" {
			quality, err := strconv.ParseFloat(q, 64)
			if err != nil || quality <= 0 || quality > 1 {
				continue
			}
		}
		switch media {
		case "application/json":
			jsonOK = true
		case "text/event-stream":
			streamOK = true
		}
	}
	return jsonOK && streamOK
}

func (s *Server) managedResourceSessionValid(target, scope, instance string) bool {
	s.connectionMu.Lock()
	valid := false
	for _, session := range s.connectionSessions {
		if !session.Closing && time.Now().Before(session.Expires) && session.Target == target && session.Scope == scope && session.Instance == instance {
			valid = true
			break
		}
	}
	s.connectionMu.Unlock()
	if !valid {
		return false
	}
	s.mu.Lock()
	child, ok := s.exposedAgentByIDLocked(target)
	s.mu.Unlock()
	return ok && firstString(child.Meta, "connection_instance") == instance
}

func (s *Server) serveManagedResourceSubscription(w http.ResponseWriter, r *http.Request, agent Agent, body map[string]any, scope connectionScope) {
	id := body["id"]
	var authClosed atomic.Bool
	markAuthClosed := func() {
		if authClosed.CompareAndSwap(false, true) {
			resourceRelayMetrics.authClosed.Add(1)
		}
	}
	fail := func(code int, message string) {
		writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
	}
	uris, listChanged, err := managedResourceListenParameters(body)
	if err != nil {
		fail(-32602, err.Error())
		return
	}
	if !managedResourceAccepts(r.Header.Get("Accept")) {
		fail(-32602, "subscription requires application/json and text/event-stream acceptance")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		expected := adminRequestOrigin(r)
		if len(r.Header.Values("Origin")) != 1 || !(publicURLMatchesAny(origin, s.acceptedPublicURLs(s.cfg.PublicOrigin)) || isLoopbackPublicURL(expected) && strings.EqualFold(origin, expected)) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "subscription origin is not allowed"})
			return
		}
	}
	filter := mapValue(mapValue(body["params"])["notifications"])
	var taskIDs []string
	if _, hasTasks := filter["taskIds"]; hasTasks {
		if !mcpTasksOptedIn(mapValue(body["params"])) {
			writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "error": mcpTasksCapabilityError(true)})
			return
		}
		var valid bool
		taskIDs, valid = subscriptionStrings(filter, "taskIds")
		if !valid {
			fail(-32602, "invalid taskIds")
			return
		}
		releaseAuthAdmission(r)
		for _, taskID := range taskIDs {
			if _, rpcErr := s.mcpTaskGetForRequest(r, taskID, agent.AgentID); rpcErr != nil {
				writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "error": rpcErr})
				return
			}
		}
		if len(uris) == 0 && !listChanged {
			s.serveTaskSubscription(w, r, body, agent.AgentID)
			return
		}
	}
	if len(uris) == 0 && !listChanged {
		fail(-32601, "requested resource subscription filter is not supported")
		return
	}
	if !agentOwnerConnectionAllowed(r, agent) || !profileAllowsTarget(r, agent.AgentID) {
		markAuthClosed()
		fail(-32003, "resource subscription is not authorized")
		return
	}
	principal := operationPrincipal(r)
	credentialRef := s.managedResourceCredentialRef(agent.AgentID)
	if credentialRef == "" {
		markAuthClosed()
		fail(-32003, "child credential binding is unavailable")
		return
	}
	authorized := func() bool {
		return s.subscriptionAuthorized(r, principal) && s.managedResourceSessionValid(agent.AgentID, scope.Key, scope.Instance) && s.managedResourceCredentialRef(agent.AgentID) == credentialRef && s.managedConnectionStreamAuthorized(r, agent.AgentID)
	}
	seed := make([]byte, 16)
	if _, err := rand.Read(seed); err != nil {
		fail(-32603, "subscription allocation failed")
		return
	}
	correlation := hex.EncodeToString(seed)
	_, ok := w.(http.Flusher)
	if !ok {
		fail(-32603, "streaming is unavailable")
		return
	}
	select {
	case managedResourceStreamSlots <- struct{}{}:
		defer func() { <-managedResourceStreamSlots }()
		resourceRelayMetrics.downstream.Add(1)
		defer resourceRelayMetrics.downstream.Add(-1)
	default:
		fail(-32603, "subscription capacity reached")
		return
	}
	taskCount := int64(len(taskIDs))
	if taskCount > 0 {
		if subscribedTaskCount.Add(taskCount) > mcpSubscriptionTaskBudget {
			subscribedTaskCount.Add(-taskCount)
			fail(-32603, "task subscription capacity reached")
			return
		}
		defer func() {
			if taskCount > 0 {
				subscribedTaskCount.Add(-taskCount)
			}
		}()
	}
	allowed := make(map[string]bool, len(uris))
	for _, uri := range uris {
		allowed[uri] = true
	}
	params := mapValue(body["params"])
	meta := mapValue(params["_meta"])
	info := mapValue(meta["io.modelcontextprotocol/clientInfo"])
	request := resourcewire.Request{Target: agent.AgentID, Ref: firstString(agent.Meta, "child_ref"), Scope: scope.Key, Instance: scope.Instance, PrincipalRef: credentialRef, Correlation: correlation, ResourceURIs: uris, ResourceListChanged: listChanged, Metadata: map[string]any{"io.modelcontextprotocol/protocolVersion": mcpProtocolVersion, "io.modelcontextprotocol/clientInfo": map[string]any{"name": firstString(info, "name"), "version": firstString(info, "version")}, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}}
	// Admission must not remain held during upstream handshake or delivery.
	releaseAuthAdmission(r)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.stopSubscriptions:
				cancel()
				return
			case <-ticker.C:
				if !authorized() {
					markAuthClosed()
					cancel()
					return
				}
			}
		}
	}()
	started := false
	ackStarted := time.Now()
	var accepted managedResourceFilter
	writeEvent := func(output map[string]any) error {
		if !authorized() {
			markAuthClosed()
			return errors.New("subscription authorization or binding changed")
		}
		data, err := json.Marshal(s.maskOutput(r, output, false))
		if err != nil || len(data) > mcpSubscriptionMaxFrame {
			return errors.New("invalid outgoing subscription frame")
		}
		controller := http.NewResponseController(w)
		_ = controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
		defer controller.SetWriteDeadline(time.Time{})
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return err
		}
		return controller.Flush()
	}
	key := connectionDigest(fmt.Sprintf("%p", s), principal, r.Context().Value(managedConnectionBindingContextKey{}), request.Target, request.Ref, request.Scope, request.Instance, request.PrincipalRef, request.ResourceURIs, request.ResourceListChanged, request.Metadata)
	cooldownKey := connectionDigest(fmt.Sprintf("%p", s), connectionPrincipal(r), request.Target, request.Ref, request.Instance, request.PrincipalRef)
	frames, unsubscribe := resourceFanout.subscribe(key, func(upstream context.Context, emit func(resourcewire.Frame) error) error {
		if err := resourceCooldown.wait(upstream, cooldownKey, authorized); err != nil {
			return err
		}
		acked := false
		streamErr := s.StreamManagedResource(upstream, request, func(frame resourcewire.Frame) error {
			if !authorized() {
				return &resourcewire.Error{Code: resourcewire.Auth}
			}
			if frame.Correlation != correlation {
				return errors.New("invalid subscription stream correlation")
			}
			if !acked {
				if frame.Kind != "ack" {
					return errors.New("upstream acknowledgement missing")
				}
				if !authorized() {
					return &resourcewire.Error{Code: resourcewire.Auth}
				}
				var message map[string]any
				decoder := json.NewDecoder(bytes.NewReader(frame.Data))
				decoder.UseNumber()
				if decoder.Decode(&message) != nil {
					return errors.New("invalid upstream acknowledgement")
				}
				filters, valid := managedResourceAcknowledgement(message, frame.UpstreamID, nil, allowed, listChanged)
				if !valid {
					return errors.New("invalid upstream acknowledgement")
				}
				if len(filters.allowed) > 0 || filters.listChanged {
					resourceCooldown.success(cooldownKey)
				}
				acked = true
			}
			return emit(frame)
		})
		if upstream.Err() == nil && streamErr != nil {
			var typed *resourcewire.Error
			if errors.As(streamErr, &typed) && typed.Code == resourcewire.Auth {
				resourceCooldown.success(cooldownKey)
			} else {
				resourceCooldown.failed(cooldownKey, time.Now(), seed[0])
			}
		}
		return streamErr
	})
	defer unsubscribe()
	handle := func(frame resourcewire.Frame) error {
		if !authorized() {
			markAuthClosed()
			return errors.New("subscription authorization or binding changed")
		}
		var message map[string]any
		decoder := json.NewDecoder(bytes.NewReader(frame.Data))
		decoder.UseNumber()
		if decoder.Decode(&message) != nil {
			return errors.New("invalid subscription frame")
		}
		var output map[string]any
		firstAck := !started
		if !started {
			if frame.Kind != "ack" {
				return errors.New("subscription acknowledgement missing")
			}
			var valid bool
			accepted, valid = managedResourceAcknowledgement(message, frame.UpstreamID, id, allowed, listChanged)
			if !valid {
				return errors.New("invalid subscription acknowledgement")
			}
			ackURIs := make([]string, 0, len(accepted.allowed))
			for _, uri := range uris {
				if accepted.allowed[uri] {
					ackURIs = append(ackURIs, uri)
				}
			}
			if len(ackURIs) == 0 && !accepted.listChanged && len(taskIDs) == 0 {
				return errors.New("upstream accepted no resource subscriptions")
			}
			acknowledged := map[string]any{}
			if len(ackURIs) > 0 {
				acknowledged["resourceSubscriptions"] = ackURIs
			}
			if accepted.listChanged {
				acknowledged["resourcesListChanged"] = true
			}
			if len(taskIDs) > 0 {
				acknowledged["taskIds"] = taskIDs
			}
			output = map[string]any{"jsonrpc": "2.0", "method": "notifications/subscriptions/acknowledged", "params": map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/subscriptionId": id}, "notifications": acknowledged}}
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache, no-transform")
			w.Header().Set("X-Accel-Buffering", "no")
			started = true
		} else {
			if frame.Kind != "event" || !sameSubscriptionID(accepted.upstreamID, frame.UpstreamID) {
				return errors.New("invalid upstream stream identity")
			}
			var deliver bool
			output, deliver = accepted.remap(message)
			if !deliver {
				return nil
			}
		}
		if err := writeEvent(output); err != nil {
			return err
		}
		if firstAck {
			resourceRelayMetrics.acknowledged.Add(1)
			resourceRelayMetrics.ackMillis.Add(uint64(time.Since(ackStarted).Milliseconds()))
		}
		return nil
	}
	var taskTick <-chan time.Time
	var ticker *time.Ticker
	if len(taskIDs) > 0 {
		ticker = time.NewTicker(time.Second)
		defer ticker.Stop()
		taskTick = ticker.C
	}
	lastTasks := make(map[string][32]byte, len(taskIDs))
	ackDeadline := time.NewTimer(15 * time.Second)
	defer ackDeadline.Stop()
	streaming := true
	for streaming {
		select {
		case <-ctx.Done():
			err = ctx.Err()
			streaming = false
		case delivery, open := <-frames:
			if !open {
				err = errors.New("resource stream ended; reconcile before resubscribing")
				streaming = false
				break
			}
			if delivery.consumed != nil {
				delivery.consumed()
			}
			if delivery.err != nil {
				err = delivery.err
				streaming = false
				break
			}
			if err = handle(delivery.frame); err != nil {
				streaming = false
			}
			if started {
				ackDeadline.Stop()
			}
		case <-ackDeadline.C:
			if !started {
				err = errors.New("upstream acknowledgement timed out")
				streaming = false
			}
		case <-taskTick:
			if !started {
				continue
			}
			if !authorized() {
				markAuthClosed()
				streaming = false
				break
			}
			for _, taskID := range taskIDs {
				value, rpcErr := s.mcpTaskGetForRequest(r, taskID, agent.AgentID)
				if rpcErr != nil {
					streaming = false
					break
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
				encoded, marshalErr := json.Marshal(fingerprint)
				if marshalErr != nil {
					streaming = false
					break
				}
				digest := sha256.Sum256(encoded)
				if digest == lastTasks[taskID] {
					continue
				}
				if err = writeEvent(map[string]any{"jsonrpc": "2.0", "method": "notifications/tasks", "params": task}); err != nil {
					streaming = false
					break
				}
				lastTasks[taskID] = digest
			}
		}
	}
	if !started && r.Context().Err() == nil {
		var typed *resourcewire.Error
		if errors.As(err, &typed) {
			if typed.Code == resourcewire.Unsupported && len(taskIDs) > 0 {
				unsubscribe()
				cancel()
				if taskCount > 0 {
					subscribedTaskCount.Add(-taskCount)
					taskCount = 0
				}
				s.serveTaskSubscription(w, r, body, agent.AgentID)
				return
			}
			switch typed.Code {
			case resourcewire.Auth:
				fail(-32003, "resource subscription authorization failed")
			case resourcewire.Offline:
				fail(-32000, "resource child is offline")
			case resourcewire.Unsupported:
				fail(-32601, "resource subscription transport is unsupported")
			default:
				fail(-32000, "resource subscription stream interrupted")
			}
			return
		}
		fail(-32000, "resource subscription acknowledgement unavailable")
	}
}

func managedResourceListenParameters(body map[string]any) ([]string, bool, error) {
	switch body["id"].(type) {
	case string, float64, int, int64, json.Number:
	default:
		return nil, false, errors.New("subscription request id is required")
	}
	params := mapValue(body["params"])
	meta := mapValue(params["_meta"])
	info := mapValue(meta["io.modelcontextprotocol/clientInfo"])
	_, hasCapabilities := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
	if firstString(meta, "io.modelcontextprotocol/protocolVersion") != mcpProtocolVersion || firstString(info, "name") == "" || firstString(info, "version") == "" || !hasCapabilities {
		return nil, false, errors.New("protocolVersion, clientInfo and clientCapabilities are required")
	}
	filter, ok := params["notifications"].(map[string]any)
	if !ok || filter == nil {
		return nil, false, errors.New("notifications must be an object")
	}
	uris, valid := subscriptionStrings(filter, "resourceSubscriptions")
	if !valid {
		return nil, false, errors.New("invalid resourceSubscriptions")
	}
	listChanged, _ := filter["resourcesListChanged"].(bool)
	if value, present := filter["resourcesListChanged"]; present {
		if _, ok := value.(bool); !ok {
			return nil, false, errors.New("resourcesListChanged must be a boolean")
		}
	}
	return uris, listChanged, nil
}

func managedPortableResourceRequest(r *http.Request, body map[string]any) bool {
	if !isMCP20260728Request(r, body) {
		return false
	}
	switch firstString(body, "method") {
	case "server/discover", "resources/list", "resources/templates/list", "resources/read", "subscriptions/listen":
	default:
		return false
	}
	meta := mapValue(mapValue(body["params"])["_meta"])
	info := mapValue(meta["io.modelcontextprotocol/clientInfo"])
	_, hasCapabilities := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
	return firstString(meta, "io.modelcontextprotocol/protocolVersion") == mcpProtocolVersion && firstString(info, "name") != "" && firstString(info, "version") != "" && hasCapabilities
}

func sameSubscriptionID(a, b any) bool {
	if a == nil || b == nil {
		return false
	}
	left, err := json.Marshal(a)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b)
	return err == nil && bytes.Equal(left, right)
}

// managedResourceFilter is built only from an authenticated upstream ack and
// the corresponding downstream's authorized subset.
type managedResourceFilter struct {
	upstreamID, downstreamID any
	allowed                  map[string]bool
	listChanged              bool
}

func managedResourceAcknowledgement(event map[string]any, upstreamID, downstreamID any, requested map[string]bool, requestedList bool) (managedResourceFilter, bool) {
	filter := managedResourceFilter{upstreamID: upstreamID, downstreamID: downstreamID, allowed: make(map[string]bool)}
	params := mapValue(event["params"])
	if firstString(event, "jsonrpc") != "2.0" || firstString(event, "method") != "notifications/subscriptions/acknowledged" || !sameSubscriptionID(mapValue(params["_meta"])["io.modelcontextprotocol/subscriptionId"], upstreamID) {
		return filter, false
	}
	notifications, ok := params["notifications"].(map[string]any)
	if !ok {
		return filter, false
	}
	if value, exists := notifications["resourceSubscriptions"]; exists {
		uris, valid := value.([]any)
		if !valid {
			return filter, false
		}
		for _, value := range uris {
			uri, valid := value.(string)
			if !valid || uri == "" {
				return filter, false
			}
			if requested[uri] {
				filter.allowed[uri] = true
			}
		}
	}
	listChanged, _ := notifications["resourcesListChanged"].(bool)
	filter.listChanged = requestedList && listChanged
	return filter, true
}

func (f managedResourceFilter) remap(event map[string]any) (map[string]any, bool) {
	params := mapValue(event["params"])
	if firstString(event, "jsonrpc") != "2.0" || !sameSubscriptionID(mapValue(params["_meta"])["io.modelcontextprotocol/subscriptionId"], f.upstreamID) {
		return nil, false
	}
	method := firstString(event, "method")
	out := map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/subscriptionId": f.downstreamID}}
	switch method {
	case "notifications/resources/updated":
		uri := firstString(params, "uri")
		if uri == "" || !f.allowed[uri] {
			return nil, false
		}
		out["uri"] = uri
	case "notifications/resources/list_changed":
		if !f.listChanged {
			return nil, false
		}
	default:
		return nil, false
	}
	return map[string]any{"jsonrpc": "2.0", "method": method, "params": out}, true
}
