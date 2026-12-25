package hub

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/megamen32/gptadmin/go-shellmcp/effectschema"
)

const operationTTL = 30 * time.Minute
const operationMaxBytes = 32 << 20
const operationMaxItem = 4 << 20
const operationMaxCount = 128
const compactResultBytes = 1000

// rawExecutionResultBytes is the budget of the direct execute facade. The
// compatibility facade returns the raw hub envelope, so the preview only
// takes over when the envelope genuinely does not fit into the context.
const rawExecutionResultBytes = 64 * 1024

// Native clients may opt in to text-only results. The default keeps the
// structured contract (including cached outputSchema) without duplicate text.
func nativeFacadeTools(r *http.Request, tools []map[string]any) []map[string]any {
	if r == nil || r.Header.Get("X-GPTAdmin-Result-Mode") != "text" {
		return tools
	}
	out := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		copy := cloneMap(tool)
		switch firstString(tool, "name") {
		case "ui", "render_gptadmin_dashboard", "renderGptadminDashboard":
		default:
			delete(copy, "outputSchema")
		}
		out = append(out, copy)
	}
	return out
}

func nativeFacadeResult(r *http.Request, raw any) any {
	if r == nil || r.Header.Get("X-GPTAdmin-Result-Mode") == "dual" {
		return raw
	}
	result, ok := raw.(map[string]any)
	if !ok || result["isError"] == true {
		return raw
	}
	structured, exists := result["structuredContent"]
	blocks := outputRows(result["content"])
	if !exists || len(blocks) != 1 {
		return raw
	}
	block := mapValue(blocks[0])
	if len(block) != 2 || firstString(block, "type") != "text" {
		return raw
	}
	decoder := json.NewDecoder(strings.NewReader(firstString(block, "text")))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil || decoder.Decode(new(any)) != io.EOF {
		return raw
	}
	encoded, err := json.Marshal(value)
	expected, expectedErr := json.Marshal(structured)
	if err != nil || expectedErr != nil || !bytes.Equal(encoded, expected) {
		return raw
	}
	out := cloneMap(result)
	if r.Header.Get("X-GPTAdmin-Result-Mode") == "text" {
		delete(out, "structuredContent")
	} else {
		out["content"] = []any{}
	}
	return out
}

type tokenOperation struct {
	InstructionContext                      string
	Principal, Target, Facade, Tool, Origin string
	Created                                 time.Time
	Data                                    []byte
}

func jobToolDefinition(security []map[string]any, meta map[string]any) map[string]any {
	return map[string]any{
		"name":            "job",
		"title":           "Job",
		"description":     "Read a long call's state/result without replay. Scoped IDs identify storage owners; legacy jobs need the receipt's owner hint.",
		"inputSchema":     map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string"}, "owner_target": map[string]any{"type": "string"}, "owner_endpoint": map[string]any{"type": "string"}, "owner_id": map[string]any{"type": "string"}, "ack": map[string]any{"type": "boolean"}, "verify_outcome": map[string]any{"type": "boolean", "description": "Read only a bounded native effect outcome on the original authorized owner; never acknowledge or replay."}, "detail": toolOutputDetailSchema()}, "required": []string{"id"}, "additionalProperties": false},
		"outputSchema":    map[string]any{"type": "object", "additionalProperties": true},
		"annotations":     map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false},
		"securitySchemes": security,
		"_meta":           meta,
	}
}

func expandToolDefinition(security []map[string]any, meta map[string]any) map[string]any {
	return map[string]any{
		"name": "expand", "title": "Раскрыть операцию",
		"description": "Read saved results or discovered static skills; no rerun. id=operation_id/skill ref; path=JSON Pointer; offset/limit=UTF-8 bytes. Saved results: 30m TTL, eviction or restart.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"id": map[string]any{"type": "string"}, "path": map[string]any{"type": "string"},
			"offset": map[string]any{"type": "integer", "minimum": 0}, "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 16000},
		}, "required": []string{"id"}, "additionalProperties": false},
		"outputSchema":    map[string]any{"type": "object", "additionalProperties": true},
		"annotations":     map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false},
		"securitySchemes": security, "_meta": meta,
	}
}

// Reuse credential/profile/session identity; an operation handle grants no new authority.
func operationPrincipal(r *http.Request) string {
	if r == nil {
		return "internal"
	}
	profile, _ := AccessProfileFromRequest(r)
	scope, _ := r.Context().Value(connectionContextKey{}).(connectionScope)
	return connectionDigest(connectionPrincipal(r), r.Header.Get("Authorization"), profile, scope)
}
func (s *Server) rememberOperation(r *http.Request, name, target string, raw any, selectedTool ...string) string {
	data, err := json.Marshal(raw)
	if err != nil || len(data) > operationMaxItem {
		return ""
	}
	var nonce [8]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return ""
	}
	id := "op_" + hex.EncodeToString(nonce[:])
	now := time.Now()
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	if s.operations == nil {
		s.operations = make(map[string]tokenOperation)
	}
	total := 0
	for key, item := range s.operations {
		if now.Sub(item.Created) > operationTTL {
			delete(s.operations, key)
		} else {
			total += len(item.Data)
		}
	}
	for total+len(data) > operationMaxBytes || len(s.operations) >= operationMaxCount {
		oldest := ""
		var at time.Time
		for key, item := range s.operations {
			if oldest == "" || item.Created.Before(at) {
				oldest = key
				at = item.Created
			}
		}
		if oldest == "" {
			return ""
		}
		total -= len(s.operations[oldest].Data)
		delete(s.operations, oldest)
	}
	tool := ""
	if len(selectedTool) > 0 {
		tool = selectedTool[0]
	}
	origin := name
	if len(selectedTool) > 1 {
		origin = selectedTool[1]
	}
	s.operations[id] = tokenOperation{Origin: origin, Tool: tool, Principal: operationPrincipal(r), Target: target, Facade: name, Created: now, Data: data}
	return id
}
func pageInteger(args map[string]any, key string, fallback int) (int, error) {
	if value, ok := args[key]; ok {
		var f float64
		switch v := value.(type) {
		case int:
			f = float64(v)
		case int64:
			f = float64(v)
		case float64:
			f = v
		case json.Number:
			n, e := v.Float64()
			if e != nil {
				return 0, e
			}
			f = n
		default:
			return 0, fmt.Errorf("invalid %s", key)
		}
		if f < 0 || f > float64(1<<30) || f != float64(int(f)) {
			return 0, fmt.Errorf("invalid %s", key)
		}
		return int(f), nil
	}
	return fallback, nil
}
func jsonPointer(value any, pointer string) (any, error) {
	if pointer == "" {
		return value, nil
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, fmt.Errorf("path must be a JSON Pointer")
	}
	for _, encoded := range strings.Split(pointer[1:], "/") {
		for i := 0; i < len(encoded); i++ {
			if encoded[i] == '~' {
				if i+1 >= len(encoded) || (encoded[i+1] != '0' && encoded[i+1] != '1') {
					return nil, fmt.Errorf("invalid JSON Pointer escape")
				}
				i++
			}
		}
		key := strings.ReplaceAll(strings.ReplaceAll(encoded, "~1", "/"), "~0", "~")
		switch v := value.(type) {
		case map[string]any:
			var ok bool
			value, ok = v[key]
			if !ok {
				return nil, fmt.Errorf("path not found")
			}
		case []any, []map[string]any:
			rows := outputRows(v)
			n, e := strconv.Atoi(key)
			if e != nil || n < 0 || n >= len(rows) || strconv.Itoa(n) != key {
				return nil, fmt.Errorf("path not found")
			}
			value = rows[n]
		default:
			return nil, fmt.Errorf("path not found")
		}
	}
	return value, nil
}
func (s *Server) expandOperation(r *http.Request, args map[string]any) map[string]any {
	fail := func(message string) map[string]any { return map[string]any{"status": "failed", "error": message} }
	id := firstString(args, "id")
	offset, e := pageInteger(args, "offset", 0)
	if e != nil {
		return fail(e.Error())
	}
	limit, e := pageInteger(args, "limit", 4000)
	if e != nil || limit < 1 || limit > maxExpandPageBytes {
		return fail("limit must be 1..16000 bytes")
	}
	s.operationMu.Lock()
	item, ok := s.operations[id]
	s.operationMu.Unlock()
	if !ok {
		item, ok = s.contextPluginOperationForRequest(r, id)
	}
	if !ok || time.Since(item.Created) > operationTTL || item.Principal != operationPrincipal(r) {
		return fail("operation unavailable: expired, evicted, restarted or different caller; never replay a write for details")
	}
	if !profileAllowsTool(r, item.Origin) || (item.Target != "" && !profileAllowsTarget(r, item.Target)) {
		return fail("access profile denies this operation")
	}
	var value any
	dec := json.NewDecoder(bytes.NewReader(item.Data))
	dec.UseNumber()
	if dec.Decode(&value) != nil {
		return fail("stored result unreadable")
	}
	if item.Facade == "schema" {
		if catalog, ok := value.(map[string]any); ok {
			value = fullSchemaEffects(catalog)
		}
	}
	pointer, _ := args["path"].(string)
	value, e = jsonPointer(value, pointer)
	if e != nil {
		return fail(e.Error())
	}
	data, _ := json.Marshal(value)
	if offset > len(data) {
		return fail("offset exceeds result length")
	}
	if offset < len(data) && !utf8.RuneStart(data[offset]) {
		return fail("offset must be a UTF-8 boundary")
	}
	end := offset + limit
	if end > len(data) {
		end = len(data)
	}
	for end < len(data) && end > offset && !utf8.RuneStart(data[end]) {
		end--
	}
	if end == offset && offset < len(data) {
		return fail("limit too small for next UTF-8 character")
	}
	out := map[string]any{"operation_id": id, "bytes": len(data)}
	if offset == 0 && end == len(data) && item.Facade == "schema" && item.Target != "" {
		definition := mapValue(value)
		if definition["inputSchema"] != nil && firstString(definition, "name") != "" {
			if ref := s.rememberOperation(r, "schema", item.Target, value, firstString(definition, "name"), item.Origin); ref != "" {
				out["call_ref"] = ref
			}
		}
	}
	if offset == 0 && end == len(data) {
		out["data"] = value
	} else {
		out["text"] = string(data[offset:end])
		out["offset"] = offset
		if end < len(data) {
			out["next_offset"] = end
			out["next_call"] = expandCall(id, pointer, end, limit)
		}
	}
	return out
}

func (s *Server) appsSDKCallForRequest(r *http.Request, name string, args map[string]any) any {
	if retired := retiredRootTool(name); retired != nil {
		return retired
	}
	args = cloneMap(args)
	if err := s.normalizePublicTargetArgs(args); err != nil {
		return map[string]any{"status": "failed", "error": err.Error()}
	}
	if name == "code_exec" {
		return map[string]any{"status": "failed", "error": "code_exec was renamed to exec; use search then exec"}
	}
	if name == "ro" {
		response, _ := s.callCodeModeToolMode(r, args, true)
		return response
	}
	if name == "expand" {
		return s.expandOperation(r, args)
	}
	if name == "execute" || name == "call_mcp_tool" || name == "callMcpTool" {
		var err error
		args, err = s.resolveExecutionReference(r, args)
		if err != nil {
			if errors.Is(err, errSchemaReferenceUnavailable) {
				return schemaReferenceUnavailableResult()
			}
			return map[string]any{"status": "failed", "error": err.Error()}
		}
	}
	r = requestWithInstructionContext(r, args)
	if failure := s.requireFacadeInstructionContext(r, name, args); failure != nil {
		return failure
	}
	args = withoutInstructionContext(args)
	execution := name == "execute" || name == "call_mcp_tool" || name == "callMcpTool"
	rawArgs := args
	if execution || nodePeerJobTool(name) {
		if e := validateToolOutputDetail(args["detail"]); e != nil {
			return map[string]any{"status": "failed", "error": e.Error()}
		}
		rawArgs = cloneMap(args)
		rawArgs["detail"] = "full"
	}
	raw := s.appsSDKCallRawForRequest(r, name, rawArgs)
	return ensureSchemaToolGuidance(s.presentTokenOutput(r, name, args, raw), args)
}

func fullSchemaEffects(payload map[string]any) map[string]any {
	response := mapValue(payload["response"])
	if !validChildToolsArray(response["tools"]) {
		return payload
	}
	out := cloneMap(payload)
	view := cloneMap(response)
	view["tools"] = effectschema.ForTarget(firstString(payload, "server_id"), mcpToolsFromResult(response))
	out["response"] = view
	return out
}

func (s *Server) presentTokenOutput(r *http.Request, name string, args map[string]any, raw any) (presented any) {
	r = requestWithInstructionContext(r, args)
	defer func() {
		presented = s.presentInstructionContext(r, name, args, s.compactTargetDescriptors(name, presented))
	}()
	// Scope a selected schema even in full mode; full means detail, not breadth.
	if name == "discover" && firstString(args, "query") == "slots" {
		if mapValue(raw)["servers"] == nil {
			return raw
		}
		return s.preferredSlots(r)
	}
	if (name == "discover" || name == "list_mcp_servers" || name == "listMcpServers") && (firstString(args, "query") != "" || firstString(args, "status") != "") {
		if value, ok := raw.(map[string]any); ok {
			filtered := []any{}
			q := strings.ToLower(firstString(args, "query"))
			st := firstString(args, "status")
			for _, entry := range outputRows(value["servers"]) {
				row := mapValue(entry)
				if st != "" && firstString(row, "status") != st {
					continue
				}
				if !discoveryRowMatchesQuery(row, q) {
					continue
				}
				if q != "" {
					row = cloneMap(row)
					if discoveryMatchScore(row, q) < machineMatchFull {
						row["match"] = machineMatchNearest
					}
					addChildLookup(row, row, firstString(args, "client"))
					if name == "discover" && args["detail"] == "full" && firstString(args, "query") == firstString(row, "server_id") {
						if descriptor := s.managedConnectionDescriptor(r, firstString(row, "server_id")); descriptor != nil {
							row["managed_connection"] = descriptor
						}
					}
					entry = row
				}
				filtered = append(filtered, entry)
			}
			value = cloneMap(value)
			if q != "" {
				filteredMaps := make([]map[string]any, 0, len(filtered))
				for _, entry := range filtered {
					filteredMaps = append(filteredMaps, mapValue(entry))
				}
				filteredMaps = applyNearestMatch(filteredMaps, q, discoveryMatchScore)
				filtered = make([]any, 0, len(filteredMaps))
				for _, row := range filteredMaps {
					filtered = append(filtered, row)
				}
			}
			sort.SliceStable(filtered, func(i, j int) bool {
				return discoveryMatchScore(mapValue(filtered[i]), q) > discoveryMatchScore(mapValue(filtered[j]), q)
			})
			if len(strings.Fields(q)) > 1 && len(filtered) > 20 {
				value["truncated"] = true
				filtered = filtered[:20]
			}
			value["servers"] = filtered
			switch strings.TrimSpace(q) {
			case "password", "secret", "api key", "token":
				if st == "" && authorizeToolCall(r, "hub", "secret_request") == nil {
					value["suggested_tool"] = map[string]any{"target": "hub", "name": "secret_request", "call": secretRequestExample}
				}
			}
			delete(value, "mesh")
			raw = value
		}
	}
	full := s.fullToolOutput(args["detail"])
	execution := name == "execute" || name == "call_mcp_tool" || name == "callMcpTool"
	payload, ok := raw.(map[string]any)
	if !ok {
		return raw
	}
	schema := name == "schema" || name == "list_mcp_tools" || name == "listMcpTools"
	selected := schema && firstString(args, "tool") != ""
	if selected {
		payload = compactSchema(payload, args)
	}
	schemaJob := nodePeerJobTool(name) && mapValue(payload["response"])["schema_completeness"] != nil
	if selected || (full && (schema || schemaJob)) {
		payload = fullSchemaEffects(payload)
	}
	if full {
		return payload
	}
	out := payload
	readableGrepMesh := false
	originFacade := name
	schemaResult := schema || (nodePeerJobTool(name) && mapValue(payload["response"])["tools"] != nil)
	if schemaResult && name != "schema" {
		name = "schema"
		args = cloneMap(args)
		args["target"] = firstString(payload, "server_id")
	}
	switch name {
	case "discover", "list_mcp_servers", "listMcpServers":
		out = discoveryView(payload, args, r != nil && r.URL.Path == "/mcp-relay/servers")
	case "schema", "list_mcp_tools", "listMcpTools":
		out = compactSchema(payload, args)
	default:
		if execution {
			out = compactToolOutput(payload, firstString(args, "tool", "tool_name", "name"))
			if firstString(args, "target", "server_id", "agent_id") == "hub" {
				out = compactHubOutput(out)
			} else if target := firstString(args, "target", "server_id", "agent_id"); strings.HasPrefix(target, "mcp:") {
				out = compactChildOutput(out, target, firstString(args, "tool", "tool_name", "name"))
				out, readableGrepMesh = compactGrepMeshOutput(out, target, firstString(args, "tool", "tool_name", "name"))
			}
		} else if nodePeerJobTool(name) {
			target, tool := s.tokenJobRoute(firstString(args, "id", "job_id"))
			out = compactToolOutput(payload, tool)
			if strings.HasPrefix(target, "mcp:") {
				out = compactChildOutput(out, target, tool)
				out, readableGrepMesh = grepMeshView(out, target, tool, math.MaxInt)
			}
			if cut, ok := s.presentJobOutput(r, originFacade, args, out); ok {
				return cut
			}
		}
	}
	if execution {
		out = leanExecutionOutput(payload, out, firstString(args, "target", "server_id", "agent_id"), firstString(args, "tool", "tool_name", "name"))
	}
	encoded, _ := json.Marshal(out)
	disclosure := execution && firstString(args, "target", "server_id", "agent_id") == "hub" && (firstString(args, "tool", "tool_name", "name") == "expand" || firstString(args, "tool", "tool_name", "name") == "schema")
	// The direct execute facade returns the raw hub envelope. A preview must
	// not silently replace the business result of a compatibility facade, so
	// the preview only takes over when the raw envelope genuinely does not
	// fit; above that the operation receipt keeps the payload recoverable.
	previewLimit := compactResultBytes
	if execution {
		previewLimit = rawExecutionResultBytes
	}
	// A job has its own budget, applied above.
	preview := !nodePeerJobTool(name) && name != "search" && name != "exec" && !disclosure && !readableGrepMesh && len(encoded) > previewLimit && name != "discover" && name != "list_mcp_servers" && name != "listMcpServers" && name != "schema" && name != "list_mcp_tools" && name != "listMcpTools" && name != "ui" && name != "render_gptadmin_dashboard" && name != "renderGptadminDashboard" && !hasMediaOrFailure(out)
	changed := !reflect.DeepEqual(payload, out)
	if (execution || nodePeerJobTool(name)) && !preview && !readableGrepMesh && firstString(out, "job_id") != "" {
		return out
	}
	if !preview && !changed {
		return out
	}
	id := s.rememberOperation(r, name, firstString(args, "target", "server_id", "agent_id"), payload, firstString(args, "tool"), originFacade)
	if id == "" {
		return payload
	}
	if preview {
		budget := previewLimit
		query := firstString(args, "query", "context")
		budgeted, err := s.aiOutputBudget(r, out, budget, query, name+"-result")
		if err != nil {
			return payload
		}
		kept := mapValue(budgeted)
		// The receipt fields stay visible next to the ranked preview.
		for _, key := range []string{"status", "job_id", "owner_target", "resources", "error", "isError", "approval_id", "approval_required"} {
			if v, exists := payload[key]; exists {
				kept[key] = v
			}
		}
		// Clients call tools, not content handles: name the call that works.
		if r == nil || authorizeToolCall(r, "hub", "expand") == nil {
			kept["next_call"] = expandCall(id, "", 0, maxExpandPageBytes)
			kept["next_action"] = "Output is cut and saved, nothing needs to run again. To read it from the start, make next_call."
		}
		out = kept
	} else {
		out = cloneMap(out)
	}
	out["operation_id"] = id
	if (name == "schema" || name == "list_mcp_tools" || name == "listMcpTools") && firstString(args, "tool") != "" {
		out["call_ref"] = id
	}
	return out
}

func (s *Server) tokenJobRoute(id string) (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if job := s.shellJobs[id]; job != nil {
		if job.ToolName == "mcp_call" && firstString(job.Arguments, "ref") != "" && firstString(job.Arguments, "name") != "" {
			return "mcp:shell:" + job.Server + ":" + firstString(job.Arguments, "ref"), firstString(job.Arguments, "name")
		}
		return "shell:" + job.Server, job.ToolName
	}
	return "", ""
}

// GrepMesh text-only JSON is protocol data, not another business text block.
// Decode only this known child, keeping the original receipt for disclosure.
func compactGrepMeshOutput(raw map[string]any, target, tool string) (map[string]any, bool) {
	return grepMeshView(raw, target, tool, compactResultBytes)
}

func grepMeshView(raw map[string]any, target, tool string, limit int) (map[string]any, bool) {
	if !strings.Contains(strings.ToLower(target), "grepmesh") {
		return raw, false
	}
	upstream := mapValue(raw["result"])
	blocks := outputRows(upstream["content"])
	if len(blocks) != 1 || len(mapValue(blocks[0])) != 2 || firstString(mapValue(blocks[0]), "type") != "text" || truthyAny(upstream["isError"]) {
		return raw, false
	}
	for key := range upstream {
		if key != "content" && key != "isError" {
			return raw, false
		}
	}
	decoder := json.NewDecoder(strings.NewReader(firstString(mapValue(blocks[0]), "text")))
	decoder.UseNumber()
	var decoded map[string]any
	if decoder.Decode(&decoded) != nil || decoder.Decode(new(any)) != io.EOF || decoded == nil {
		return raw, false
	}
	out := cloneMap(raw)
	out["result"] = decoded
	if hasMediaOrFailure(decoded) {
		return out, false
	}
	// Unknown semantic fields are retained rather than silently summarized.
	for key := range decoded {
		switch key {
		case "chunks", "results", "paths", "path", "start_line", "end_line", "host_id", "target_host_id", "origin_host", "host_status", "partial", "truncated", "hop_count", "request_id", "artifact_id":
		default:
			return out, false
		}
	}
	var lines []string
	switch tool {
	case "read_text":
		if decoded["chunks"] == nil || firstString(decoded, "path") == "" {
			return out, false
		}
		for _, chunk := range outputRows(decoded["chunks"]) {
			row := mapValue(chunk)
			if len(row) != 3 || row["start_line"] == nil || row["end_line"] == nil || row["lines"] == nil {
				return out, false
			}
			for _, line := range outputRows(row["lines"]) {
				item := mapValue(line)
				text, ok := item["text"].(string)
				if !ok || len(item) != 2 || item["line_number"] == nil {
					return out, false
				}
				lines = append(lines, fmt.Sprint(item["line_number"])+": "+text)
			}
		}
	case "search":
		if decoded["results"] == nil {
			return out, false
		}
		for _, item := range outputRows(decoded["results"]) {
			row := mapValue(item)
			if len(row) != 3 || firstString(row, "path") == "" || firstString(row, "loc") == "" {
				return out, false
			}
			text, ok := row["data"].(string)
			if !ok {
				return out, false
			}
			lines = append(lines, firstString(row, "path")+":"+firstString(row, "loc")+"\n"+text)
		}
	default:
		return out, false
	}
	text := strings.Join(lines, "\n")
	view := map[string]any{"host": firstString(decoded, "target_host_id", "host_id"), "text": text}
	if path := firstString(decoded, "path"); path != "" {
		view["path"] = path
	}
	for _, key := range []string{"partial", "truncated"} {
		if flag, ok := decoded[key]; ok {
			view[key] = flag
		}
	}
	for _, key := range []string{"host_status", "origin_host", "artifact_id"} {
		if value, ok := decoded[key]; ok {
			view[key] = value
		}
	}
	if len(text) > limit {
		prefix := utf8Prefix([]byte(text), limit)
		if index := strings.LastIndex(prefix, "\n"); index > 0 {
			prefix = prefix[:index]
		}
		view["text"] = prefix
		view["truncated"] = true
		view["text_bytes"] = len(text)
	}
	out["result"] = view
	return out, true
}
func utf8Prefix(data []byte, n int) string {
	if len(data) <= n {
		return string(data)
	}
	for n > 0 && !utf8.RuneStart(data[n]) {
		n--
	}
	return string(data[:n])
}
func hasMediaOrFailure(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		if truthyAny(v["isError"]) || v["error"] != nil || v["status"] == "failed" || v["status"] == "approval_required" || v["status"] == "running" || v["status"] == "queued" || v["status"] == "input_required" || v["status"] == "cancelled" || (v["returncode"] != nil && intFromAny(v["returncode"]) != 0) {
			return true
		}
		if kind := firstString(v, "type"); kind == "image" || kind == "audio" || kind == "resource" || kind == "resource_link" {
			return true
		}
		for _, item := range v {
			if hasMediaOrFailure(item) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if hasMediaOrFailure(item) {
				return true
			}
		}
	case []map[string]any:
		for _, item := range v {
			if hasMediaOrFailure(item) {
				return true
			}
		}
	}
	return false
}

// discoveryRowMatchesQuery reports whether a discovery row matches the
// caller's query. A paired surface (control:, file:) is a surface of another
// server, not a server of its own: a query selects servers, so a paired row
// matches only when the query names the surface itself and never on the host
// name alone. Without this rule a host query returns the host and every
// surface of that host, and the caller cannot tell them apart.
func exactDiscoveryMatch(row map[string]any, query string) bool {
	return query != "" && (fleetShortShellNameFromRow(row) == query || strings.EqualFold(firstString(row, "server_id"), query) || strings.EqualFold(firstString(row, "name"), query) || strings.EqualFold(firstString(row, "ref"), query) || strings.EqualFold(firstString(mapValue(row["meta"]), "child_ref"), query))
}

func discoveryRowMatchesQuery(row map[string]any, query string) bool {
	if query == "" {
		return true
	}
	id := firstString(row, "server_id")
	name := firstString(row, "name")
	if discoveryMatchScore(row, query) == 0 {
		return false
	}
	paired, _ := row["paired"].(bool)
	if !paired {
		return true
	}
	if strings.EqualFold(id, query) || strings.EqualFold(name, query) {
		return true
	}
	prefix := id
	if index := strings.Index(id, ":"); index > 0 {
		prefix = id[:index]
	}
	return prefix != "" && strings.Contains(query, strings.ToLower(prefix))
}

// Match only visible target identity fields, never generic transport words.
func discoveryMatchScore(row map[string]any, query string) int {
	if query == "" {
		return 1
	}
	if exactDiscoveryMatch(row, query) {
		return machineMatchExact
	}
	text := strings.ToLower(firstString(row, "server_id") + " " + firstString(row, "name") + " " + firstString(mapValue(row["meta"]), "child_ref") + " " + machineRowSearchText(row))
	if strings.Contains(text, query) {
		return machineMatchFull
	}
	terms := strings.Fields(query)
	if len(terms) < 2 {
		return 0
	}
	score := 0
	seen := map[string]bool{}
	for _, term := range terms {
		term = strings.Trim(term, ":,.;!?()[]{}\"'")
		if len(term) < 3 || term == "mcp" || seen[term] {
			continue
		}
		seen[term] = true
		if strings.Contains(text, term) {
			score++
		}
	}
	return score
}

// compactDiscovery lists every target with its state. Offline, stale and
// failed machines stay visible by default: "the machine is gone" must not
// really mean "offline and hidden". Rows collapse to machine cards (name,
// label, address, state, last seen); the status filter narrows. Devices
// waiting for approval are always named: that is the one actionable state,
// and approve_pending_server needs their exact server_id.
func compactDiscovery(raw, args map[string]any) map[string]any {
	return discoveryView(raw, args, false)
}

func discoveryView(raw, args map[string]any, relayREST bool) map[string]any {
	servers := make([]map[string]any, 0)
	query := strings.ToLower(firstString(args, "query"))
	status := firstString(args, "status")
	awaiting := make([]string, 0)
	for _, row := range outputRows(raw["servers"]) {
		server := mapValue(row)
		rowStatus := firstString(server, "status")
		if rowStatus == "awaiting_approval" {
			awaiting = append(awaiting, firstString(server, "server_id"))
		}
		if status != "" && rowStatus != status {
			continue
		}
		if !discoveryRowMatchesQuery(server, query) {
			continue
		}
		entry := machineCardFromRow(server, firstString(server, "match"))
		if entry == nil {
			continue
		}
		if relayREST {
			switch id := firstString(server, "server_id"); {
			case id == "hub":
				// The hub is a control surface, not a machine card. Preserve the
				// compact REST contract used by existing clients.
				entry = compactServer(server)
			case strings.HasPrefix(id, "shell:") &&
				fullTargetIdentityFromAgents(id, map[string]Agent{
					id: {Meta: mapValue(server["meta"])},
				}) != "":
				// The stable route comes from identity. Keep the current display
				// name for installed REST clients after an executor is renamed.
				entry["name"] = firstString(server, "name")
			}
		}
		if query != "" {
			addChildLookup(entry, server, firstString(args, "client"))
		}
		servers = append(servers, entry)
	}
	out := map[string]any{"servers": servers}
	if raw["truncated"] != nil {
		out["truncated"] = raw["truncated"]
	}
	if files := raw["files"]; files != nil {
		out["files"] = files
	}
	if suggestion := raw["suggested_tool"]; suggestion != nil {
		out["suggested_tool"] = suggestion
	}
	if status == "" && query == "" && len(servers) > 20 {
		out["hint"] = "Use status=<online|stale|offline|failed|awaiting_approval> or query= to narrow."
	}
	if len(awaiting) > 0 {
		out["pending_approvals"] = awaiting
		out["approve_with"] = "approve_pending_server {server_id}; list details with pending"
	}
	return out
}
func compactSchema(raw, args map[string]any) map[string]any {
	response := mapValue(raw["response"])
	if response["tools"] == nil {
		return raw
	}
	tool := firstString(args, "tool")
	out := cloneMap(raw)
	view := cloneMap(response)
	tools := make([]map[string]any, 0)
	for _, row := range outputRows(response["tools"]) {
		definition := mapValue(row)
		if tool != "" {
			if firstString(definition, "name") == tool {
				tools = append(tools, definition)
			}
			continue
		}
		summary := map[string]any{"name": definition["name"]}
		if description := firstString(definition, "description"); description != "" {
			if i := strings.Index(description, ". "); i >= 0 {
				description = description[:i+1]
			}
			summary["description"] = description
		}
		schema := mapValue(definition["inputSchema"])
		if required, ok := schema["required"]; ok {
			summary["required"] = required
		}
		if a, ok := definition["annotations"]; ok {
			summary["annotations"] = a
		}
		tools = append(tools, summary)
	}
	if tool != "" && len(tools) == 0 {
		return unknownSchemaToolGuidance(tool, firstString(args, "target", "server_id", "agent_id"))
	}
	view["tools"] = tools

	out["response"] = view
	if tool == "" {
		out["hint"] = "schema(target,tool) returns exact input schema; expand(operation_id) reads saved full result"
	}
	return out
}

func unknownSchemaToolGuidance(tool, target string) map[string]any {
	hint := "Call schema with this target and omit tool to list accessible tools."
	if target != "" {
		hint = fmt.Sprintf("Call schema with target %q and omit tool to list accessible tools.", target)
	}
	guidance := map[string]any{
		"status": "failed",
		"error":  "unknown tool: " + tool,
		"hint":   hint,
	}
	if target != "" {
		guidance["next_call"] = map[string]any{"name": "schema", "arguments": map[string]any{"target": target}}
	}
	return guidance
}

func ensureSchemaToolGuidance(raw any, args map[string]any) any {
	payload, ok := raw.(map[string]any)
	if !ok || firstString(payload, "status") != "failed" || payload["hint"] != nil {
		return raw
	}
	errorText := firstString(payload, "error")
	const prefix = "unknown tool: "
	if !strings.HasPrefix(errorText, prefix) {
		return raw
	}
	return unknownSchemaToolGuidance(strings.TrimPrefix(errorText, prefix), firstString(args, "target", "server_id", "agent_id"))
}

func ensureMCPToolResultSchemaGuidance(raw any, args map[string]any) any {
	envelope, ok := raw.(map[string]any)
	if !ok {
		return raw
	}
	structured, ok := envelope["structuredContent"]
	if !ok {
		return raw
	}
	guided := ensureSchemaToolGuidance(structured, args)
	if reflect.DeepEqual(guided, structured) {
		return raw
	}
	out := cloneMap(envelope)
	out["structuredContent"] = guided
	if blocks := outputRows(out["content"]); len(blocks) == 1 {
		block := cloneMap(mapValue(blocks[0]))
		if firstString(block, "type") == "text" {
			if encoded, err := json.Marshal(guided); err == nil {
				block["text"] = string(encoded)
				out["content"] = []any{block}
			}
		}
	}
	return out
}

func outputRows(value any) []any {
	switch rows := value.(type) {
	case []any:
		return rows
	case []string:
		out := make([]any, len(rows))
		for i, row := range rows {
			out[i] = row
		}
		return out
	case []map[string]any:
		out := make([]any, len(rows))
		for i, row := range rows {
			out[i] = row
		}
		return out
	}
	return nil
}

// Daily native sessions load only the routing primitives. Administrative and
// specialized tools remain callable, with exact schemas under schema(target=hub).
func compactFacadeTools(r *http.Request, full bool) []map[string]any {
	return nativeShortCatalogTools(r, appsSDKToolsForRequest(r))
}

// withProfileFilteredNativeFacades adds the native short-catalog facades that
// remain callable for this request. For bound profiles these definitions are
// filtered by exact profile membership; they are separate from appsSDKTools,
// so filtering only that catalog can hide an allowed search/exec tool.
func withProfileFilteredNativeFacades(r *http.Request, tools []map[string]any) []map[string]any {
	if _, bound := AccessProfileFromRequest(r); bound {
		if profileAllowsTool(r, "search") {
			tools = withSearchFacadeTool(r, tools)
		}
		if requestAccessMode(r) != accessModeReadonly && profileAllowsTool(r, "exec") {
			hasExec := false
			for _, tool := range tools {
				if firstString(tool, "name") == "exec" {
					hasExec = true
					break
				}
			}
			if !hasExec {
				tools = append(tools, codeModeCatalogTool("exec"))
			}
		}
	} else if requestAccessMode(r) == accessModeReadonly {
		// An unbound read-only identity keeps the existing read-only catalog.
		tools = withSearchFacadeTool(r, tools)
	}
	return withReadOnlyExecTool(r, tools)
}

func (s *Server) writeTokenSchema(w http.ResponseWriter, r *http.Request, args map[string]any, raw any) {
	if payload, ok := raw.(map[string]any); ok && firstString(args, "tool") != "" {
		if compacted := compactSchema(payload, args); firstString(compacted, "status") == "failed" {
			writeJSON(w, http.StatusOK, ensureSchemaToolGuidance(compacted, args))
			return
		}
	}
	raw = ensureSchemaToolGuidance(raw, args)
	if guided := ensureSchemaToolGuidance(raw, args); !reflect.DeepEqual(guided, raw) {
		writeJSON(w, http.StatusOK, guided)
		return
	}
	presented := ensureSchemaToolGuidance(s.presentTokenOutput(r, "schema", args, raw), args)
	if payload, ok := presented.(map[string]any); ok && firstString(payload, "status") == "failed" {
		if errorText := firstString(payload, "error"); strings.HasPrefix(errorText, "unknown tool: ") {
			presented = unknownSchemaToolGuidance(strings.TrimPrefix(errorText, "unknown tool: "), firstString(args, "target", "server_id", "agent_id"))
		}
	}
	writeJSON(w, http.StatusOK, presented)
}

func (s *Server) mcpRelayExpand(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "use POST"})
		return
	}
	var args map[string]any
	if err := readJSON(r, &args); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := authorizeFacadeCall(r, "expand", args); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s.expandOperation(r, args))
}

// Only unwrap the Hub-owned mcpToolResult envelope when its sole text block
// is exactly the same JSON as structuredContent. Meaningful content stays intact.
func compactHubOutput(raw map[string]any) map[string]any {
	response := mapValue(raw["response"])
	structured, exists := response["structuredContent"]
	if !exists || firstString(response, "resultType") != "complete" {
		return raw
	}
	blocks := outputRows(response["content"])
	if len(blocks) != 1 || firstString(mapValue(blocks[0]), "type") != "text" {
		return raw
	}
	text, _ := mapValue(blocks[0])["text"].(string)
	var value any
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil || decoder.Decode(new(any)) != io.EOF || len(mapValue(blocks[0])) != 2 {
		return raw
	}
	encoded, _ := json.Marshal(value)
	expected, _ := json.Marshal(structured)
	if !bytes.Equal(encoded, expected) {
		return raw
	}
	// Unknown response fields can carry semantic content; never discard them.
	for key := range response {
		if key != "resultType" && key != "content" && key != "structuredContent" {
			return raw
		}
	}
	out := cloneMap(raw)
	delete(out, "response")
	out["result"] = structured
	return out
}

// A schema reference replaces repeated target/tool strings in generated calls.
// Resolve before policy/approval/idempotency; all those gates see canonical args.
var errSchemaReferenceUnavailable = errors.New("schema reference unavailable; fetch the exact schema again, never replay an unknown write")

func schemaReferenceUnavailableResult() map[string]any {
	return map[string]any{
		"status": "failed", "executed": false,
		"error": map[string]any{
			"code": "schema_reference_unavailable", "message": errSchemaReferenceUnavailable.Error(),
		},
		"recovery": "Read schema(target,tool) again, then use its fresh call_ref for a new call. This attempt did not execute; an earlier accepted or unknown operation must not be replayed.",
	}
}

func (s *Server) resolveExecutionReference(r *http.Request, args map[string]any) (map[string]any, error) {
	ref := firstString(args, "ref")
	if ref == "" {
		return args, nil
	}
	s.operationMu.Lock()
	item, ok := s.operations[ref]
	s.operationMu.Unlock()
	if !ok || time.Since(item.Created) > operationTTL || item.Principal != operationPrincipal(r) || item.Facade != "schema" || item.Tool == "" {
		return nil, errSchemaReferenceUnavailable
	}
	for key, expected := range map[string]string{"target": item.Target, "tool": item.Tool} {
		if actual := firstString(args, key); actual != "" && actual != expected {
			return nil, fmt.Errorf("ref conflicts with %s", key)
		}
	}
	out := cloneMap(args)
	delete(out, "ref")
	out["target"] = item.Target
	out["tool"] = item.Tool
	if firstString(out, "context") == "" && item.InstructionContext != "" {
		out["context"] = item.InstructionContext
	}
	return out, nil
}

// Go ShellMCP wraps mcp_call in this exact boilerplate envelope. Its ref/name
// repeat already-resolved routing args. Preserve the upstream result untouched,
// except an exact duplicate text+structured JSON representation.
func compactChildOutput(raw map[string]any, target, tool string) map[string]any {
	value := mapValue(raw["result"])
	blocks := outputRows(value["content"])
	if firstString(value, "resultType") != "complete" || len(blocks) != 1 || len(mapValue(blocks[0])) != 2 || firstString(mapValue(blocks[0]), "type") != "text" || firstString(mapValue(blocks[0]), "text") != "Child MCP tool completed" || len(value) != 3 {
		return raw
	}
	structured := mapValue(value["structuredContent"])
	ref := target[strings.LastIndex(target, ":")+1:]
	result, exists := structured["result"]
	if !exists || len(structured) != 3 || firstString(structured, "ref") != ref || firstString(structured, "name") != tool {
		return raw
	}
	if upstream := mapValue(result); len(upstream) == 2 && upstream["structuredContent"] != nil {
		content := outputRows(upstream["content"])
		if len(content) == 1 && len(mapValue(content[0])) == 2 && firstString(mapValue(content[0]), "type") == "text" {
			text, _ := mapValue(content[0])["text"].(string)
			var decoded any
			decoder := json.NewDecoder(strings.NewReader(text))
			decoder.UseNumber()
			if decoder.Decode(&decoded) == nil && decoder.Decode(new(any)) == io.EOF {
				a, _ := json.Marshal(decoded)
				b, _ := json.Marshal(upstream["structuredContent"])
				if bytes.Equal(a, b) {
					result = upstream["structuredContent"]
				}
			}
		}
	}
	out := cloneMap(raw)
	out["result"] = result
	return out
}
