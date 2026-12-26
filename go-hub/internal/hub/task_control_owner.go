package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
)

// taskControlAtOwner cancels a task where its record is held. A task for a
// member executor is recorded on that member: reads already follow the owner
// handle, so the control follows the same route with the caller's own bearer.
// The owner re-authorizes the caller; this hub grants nothing by forwarding.
func (s *Server) taskControlAtOwner(r *http.Request, taskID string, hint ownerHint) (any, any) {
	if _, rpcErr := s.mcpTaskGetForRequest(r, taskID, ""); rpcErr == nil {
		return s.mcpTaskCancelForRequest(r, taskID, "", nil)
	}
	q := ownerRead{Action: "task", ID: taskID, Hint: hint}
	if q.validate() != nil {
		return nil, readInvalid.rpc()
	}
	peer, routed := lookupPeer{}, false
	if !q.Hint.matches(s.localLookupPeer()) {
		peer, routed = s.lookupPeer(q.Hint)
	}
	// The owner decides whether this caller may see and control the task.
	reply := s.lookupOwner(r, q)
	if reply.Failure != nil {
		return nil, reply.Failure.rpc()
	}
	if !routed || peer.target == "" {
		return nil, readOffline.rpc()
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tasks/cancel", "params": map[string]any{
		"taskId": taskID,
		"_meta":  map[string]any{"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}}},
	}})
	if err != nil {
		return nil, readOffline.rpc()
	}
	w := httptest.NewRecorder()
	if !s.forwardNodePeerRequest(w, r, peer.target, body, "/mcp") || w.Code != http.StatusOK {
		return nil, readOffline.rpc()
	}
	var forwarded struct {
		Result json.RawMessage `json:"result"`
		Error  map[string]any  `json:"error"`
	}
	d := json.NewDecoder(bytes.NewReader(w.Body.Bytes()))
	d.UseNumber()
	if d.Decode(&forwarded) != nil {
		return nil, readOffline.rpc()
	}
	if forwarded.Error != nil {
		return nil, forwarded.Error
	}
	var result any
	if json.Unmarshal(forwarded.Result, &result) != nil {
		return nil, readOffline.rpc()
	}
	return result, nil
}
