package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"time"

	shell "github.com/megamen32/gptadmin/go-shellmcp/runtime"
)

// DirectChildTools is implemented by the embedded ShellMCP executor. A schema
// read on a real Node never needs a durable task ID.
type directChildToolReader interface {
	DirectChildTools(context.Context, map[string]any) (map[string]any, error)
}

const directChildSchemaTimeout = 8 * time.Second

// directChildSchemaForRequest reads one authorized child schema directly from
// its owning Node (or the embedded local executor). Only an online legacy
// long-poll owner without a Node route can use the existing same-ID schema
// transport. Pending legacy receipts are reused, never replayed on timeout.
func (s *Server) directChildSchemaForRequest(r *http.Request, candidate Agent) map[string]any {
	target := candidate.AgentID
	result := map[string]any{"server_id": target, "status": "failed"}
	// Preserve only fixed-category diagnostics. Never serialize upstream error text,
	// bodies, connection arguments or credentials into client receipts or logs.
	fail := func(message, stage, reasonCode string, upstreamStatus int) map[string]any {
		var nonce [12]byte
		correlation := "unavailable"
		if _, err := rand.Read(nonce[:]); err == nil {
			correlation = hex.EncodeToString(nonce[:])
		}
		diagnostic := map[string]any{
			"stage": stage, "reason_code": reasonCode, "correlation_id": correlation,
		}
		if upstreamStatus >= 100 && upstreamStatus <= 599 {
			diagnostic["upstream_status"] = upstreamStatus
		}
		result["error"] = map[string]any{
			"code": "child_schema_unavailable", "message": message,
			"diagnostic": diagnostic,
		}
		log.Printf("child_schema_failure correlation_id=%s stage=%s reason_code=%s upstream_status=%d",
			correlation, stage, reasonCode, upstreamStatus)
		return result
	}
	if r == nil || r.Context().Err() != nil {
		return fail("schema request unavailable", "request", "unavailable", 0)
	}
	if !profileAllowsTarget(r, target) || !agentOwnerConnectionAllowed(r, candidate) {
		return fail("child schema access denied", "authorization", "access_denied", 0)
	}

	s.mu.Lock()
	child, exists := s.exposedAgentByIDLocked(target)
	parentID := firstString(child.Meta, "parent_server_id")
	ref := firstString(child.Meta, "child_ref")
	parent := s.agents[parentID]
	approved := parent != nil && truthy(parent.Meta["approved"])
	local := s.localExecutors[parentID] != nil
	runtime := s.nodeRuntime
	s.mu.Unlock()
	if !exists || !isChildMCPAgent(child) || !approved || !strings.HasPrefix(parentID, "shell:") || ref == "" {
		return fail("child schema owner unavailable", "owner_lookup", "metadata_unavailable", 0)
	}
	if !profileAllowsTarget(r, child.AgentID) || !agentOwnerConnectionAllowed(r, child) {
		return fail("child schema access denied", "authorization", "access_denied", 0)
	}

	ctx, cancel := context.WithTimeout(r.Context(), directChildSchemaTimeout)
	defer cancel()
	var tools []map[string]any
	var enumeration map[string]any
	if local {
		reader, ok := runtime.(directChildToolReader)
		if !ok {
			return fail("local child schema reader unavailable", "local_reader", "reader_unavailable", 0)
		}
		payload, err := reader.DirectChildTools(ctx, childConnectionArguments(r, child, map[string]any{"ref": ref}))
		if err != nil {
			if _, closed := err.(interface{ CatalogScopeClosed() }); closed {
				s.retirePersonalCatalogScope(r, child)
			}
			return fail("local child schema reader failed", "local_reader", childSchemaLocalReason(err), 0)
		}
		structured := mapValue(payload["structuredContent"])
		if !validChildToolsArray(structured["tools"]) || truthy(payload["isError"]) {
			return fail("local child schema response invalid", "response_validation", "invalid_tools", 0)
		}
		tools = searchChildToolMaps(structured["tools"])
		enumeration = schemaEnumerationMetadata(structured)
	} else {
		// Always address the physical owner. The public logical Browser ID is
		// not an executable target on node-44.
		body, err := json.Marshal(map[string]any{"target": "mcp:" + parentID + ":" + ref, "detail": "full"})
		if err != nil {
			return fail("child schema target invalid", "owner_lookup", "invalid_target", 0)
		}
		request := r.Clone(ctx)
		recorder := httptest.NewRecorder()
		if !s.forwardNodePeerRequest(recorder, request, parentID, body, "/mcp-relay/tools") {
			if response, eligible := s.legacyChildSchemaForRequest(request, child); eligible {
				if isLogicalBrowserAgent(child) && firstString(response, "status") == "completed" {
					body := mapValue(response["response"])
					body["tools"] = hideBrowserRetargetTool(searchChildToolMaps(body["tools"]))
				}
				return response
			}
			reason := "transport_unavailable"
			if ctx.Err() != nil {
				reason = childSchemaLocalReason(ctx.Err())
			}
			return fail("direct child schema transport unavailable", "remote_owner", reason, 0)
		}
		if recorder.Code >= http.StatusBadRequest {
			reason := childSchemaRemoteResponseReason(recorder.Code, recorder.Body.Bytes())
			message := "direct child schema owner unavailable"
			if reason == "upstream_http_failure" {
				message = fmt.Sprintf("Child catalog request returned HTTP %d. To list tools, call mcp_tools on %q with ref %q.", recorder.Code, parentID, ref)
			}
			return fail(message, "remote_owner", reason, recorder.Code)
		}
		reply, parsed := childSchemaParseOwnerReply(recorder.Body.Bytes())
		if !parsed {
			return fail("direct child schema owner unavailable", "remote_owner", "malformed_response", recorder.Code)
		}
		if firstString(reply, "status") != "completed" {
			return fail("direct child schema owner unavailable", "remote_owner", "owner_status_unavailable", recorder.Code)
		}
		response := mapValue(reply["response"])
		if !validChildToolsArray(response["tools"]) {
			return fail("direct child schema response invalid", "response_validation", "invalid_tools", recorder.Code)
		}
		tools = searchChildToolMaps(response["tools"])
		enumeration = schemaEnumerationMetadata(response)
	}

	if isLogicalBrowserAgent(child) {
		tools = hideBrowserRetargetTool(tools)
	}
	result["status"] = "completed"
	enumeration["tools"] = toolsForRequest(r, child.AgentID, tools)
	result["response"] = enumeration
	return result
}

// Reuse the native mcp_tools receipt/queue for old executors only. All selection
// and dispatch happens under the existing task mutex, so concurrent cold reads
// cannot allocate multiple pending jobs for the same authorized connection.
func (s *Server) legacyChildSchemaForRequest(r *http.Request, child Agent) (map[string]any, bool) {
	s.mu.Lock()
	current, exists := s.exposedAgentByIDLocked(child.AgentID)
	parentID := firstString(current.Meta, "parent_server_id")
	parent := s.agents[parentID]
	_, routed := s.nodePeerRouteLocked(parentID)
	if !exists || !isChildMCPAgent(current) || parent == nil || !truthy(parent.Meta["approved"]) ||
		parent.Transport != "long_poll" || parent.Status != "online" || s.agentLifecycleStatusLocked(parent.LastSeen) != "online" ||
		s.localExecutors[parentID] != nil || routed || s.nodeConns.get(parentID) != nil ||
		r.Context().Err() != nil || !profileAllowsTarget(r, current.AgentID) || !agentOwnerConnectionAllowed(r, current) {
		s.mu.Unlock()
		return nil, false
	}
	caller := taskCallerFromRequest(r)
	args := childConnectionArguments(r, current, map[string]any{"ref": firstString(current.Meta, "child_ref")})
	// A refreshed lease is not a new connection; scope and instance still must
	// match. Use the existing receipt caller binding (nil is internal/control).
	delete(args, "_connection_expires_at")
	id := ""
	for _, receipt := range s.relayJobs {
		job := s.shellJobs[receipt.ID]
		if receipt.AgentID != current.AgentID || receipt.Method != childSchemaMethod || taskTerminal(receipt.Status) ||
			!(sameTaskCaller(caller, receipt.Caller) || caller == nil && receipt.Caller == nil) ||
			job == nil || job.ToolName != "mcp_tools" || "shell:"+job.Server != parentID {
			continue
		}
		previousArgs := cloneMap(job.Arguments)
		delete(previousArgs, "_connection_expires_at")
		if reflect.DeepEqual(args, previousArgs) {
			id = receipt.ID
			break
		}
	}
	if id == "" {
		var createdAt float64
		id, createdAt = s.newOwnerTaskID(s.localReadbackOwnerIDLocked())
		receipt := &relayJob{ID: id, AgentID: current.AgentID, Caller: caller,
			CreatedAt: createdAt, TraceID: requestTraceID(r), TraceParent: requestTraceParent(r)}
		if err := s.dispatchChildSchemaLocked(r, current, receipt); err != nil {
			s.mu.Unlock()
			return taskPersistenceFailure(err), true
		}
	}
	s.mu.Unlock()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		response, found := s.childSchemaJobForRequest(r, id)
		if !found {
			return map[string]any{"server_id": child.AgentID, "status": "failed",
				"error": map[string]any{"code": "child_schema_unavailable", "message": "legacy schema receipt unavailable"}}, true
		}
		if taskTerminal(firstString(response, "status")) {
			return response, true
		}
		select {
		case <-r.Context().Done():
			// Keep the same pending read-only receipt for the next cold search.
			// No caller-owned input is replayed and no background waiter survives.
			response["status"] = "failed"
			response["error"] = map[string]any{"code": "child_schema_unavailable", "message": "legacy schema pending; reuse existing receipt"}
			return response, true
		case <-ticker.C:
		}
	}
}

func validChildToolsArray(value any) bool {
	switch value.(type) {
	case []any, []map[string]any:
		for _, raw := range outputRows(value) {
			tool, ok := raw.(map[string]any)
			if !ok || len(tool) == 0 {
				return false
			}
			// Validate before profile filtering can hide a malformed definition.
			name, named := tool["name"].(string)
			if !named || strings.TrimSpace(name) == "" {
				return false
			}
		}
		return true
	}
	return false
}

// childSchemaLocalReason translates a trusted Go error into a fixed diagnostic
// category; arbitrary error text must remain unknown and never be logged.
func childSchemaLocalReason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return "timeout"
	}
	if shell.ChildAuthorizationRequired(err) {
		return "child_authorization_required"
	}
	// Only exact connector errors, never substrings from upstream messages.
	if err == nil {
		return "unknown"
	}
	switch err.Error() {
	case "mcp child: too many notifications before response":
		return "notification_limit"
	case "scoped child operation admission expired":
		return "admission_expired"
	case "connector instance changed; initialize a new connection", "mcp child lifecycle changed; initialize a new connection", "mcp connection configuration changed; initialize a new connection", "mcp child configuration changed":
		return "connector_changed"
	case "mcp connection is closing", "mcp connection is closed", "mcp connection scope is closed", "mcp connection was closed while acquiring", "mcp remote session is closing":
		return "connection_closed"
	case "mcp scoped HTTP concurrency exhausted (maximum 8); no request dispatched", "mcp scoped connection capacity exhausted (maximum 128)":
		return "connection_capacity"
	}
	return "unknown"
}

// childSchemaRemoteHTTPReason never reflects the upstream body or error text.
func childSchemaRemoteHTTPReason(status int) string {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "owner_denied"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return "timeout"
	default:
		return "upstream_http_failure"
	}
}

// childSchemaParseOwnerReply validates JSON without surfacing parser errors:
// they may include fragments of the upstream body or other sensitive data.
func childSchemaParseOwnerReply(body []byte) (map[string]any, bool) {
	var reply map[string]any
	if json.Unmarshal(body, &reply) != nil {
		return nil, false
	}
	return reply, true
}

// Propagate only our fixed reason vocabulary. Arbitrary upstream strings,
// credentials and bodies must never enter public diagnostics or search.
func childSchemaRemoteResponseReason(status int, body []byte) string {
	reply, ok := childSchemaParseOwnerReply(body)
	if ok {
		if status == http.StatusBadGateway {
			data := mapValue(mapValue(reply["error"])["data"])
			diag := mapValue(data["diagnostic"])
			if data["code"] == "child_schema_unavailable" && diag["stage"] == "local_reader" {
				switch reason := firstString(diag, "reason_code"); reason {
				case "child_authorization_required", "admission_expired", "connector_changed", "connection_closed", "connection_capacity", "timeout", "cancelled", "notification_limit", "reader_unavailable":
					return reason
				}
			}
		}
		code := firstString(reply, "code")
		switch code {
		case "auth_snapshot_not_ready", "auth_writer_not_ready", "auth_admission_unavailable":
			if status == 503 {
				return code
			}
		case "auth_admission_capacity":
			if status == 429 {
				return code
			}
		case "auth_writer_timeout":
			if status == 504 {
				return code
			}
		case "auth_writer_transport", "auth_proof_invalid":
			if status == 502 {
				return code
			}
		case "auth_control_source_mismatch", "auth_snapshot_generation_mismatch":
			if status == 409 {
				return code
			}
		case "quorum_leader_unavailable", "quorum_authority_not_ready", "quorum_replica_not_ready", "node_draining":
			if status == 503 {
				return code
			}
		case "quorum_leadership_changed":
			if status == 409 {
				return code
			}
		case "quorum_peer_route_missing", "quorum_delivery_unknown":
			if status == 502 {
				return code
			}
		}
	}
	if status == 429 {
		return "owner_capacity"
	}
	if status == 409 {
		return "owner_state_conflict"
	}
	return childSchemaRemoteHTTPReason(status)
}
