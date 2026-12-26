package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/megamen32/gptadmin/go-shellmcp/effectschema"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/fsacl"
	inspecthost "github.com/megamen32/gptadmin/go-shellmcp/internal/inspect"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/mcpclient"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/redact"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/supervisor"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/system"
)

const mcpProtocolVersion = "2026-07-28"

// MCPTransportRequested reports whether the process should run the real MCP
// protocol over stdio instead of the legacy HTTP shellmcp transport.  HTTP mode
// still exposes the same MCP protocol at /mcp; this selector only chooses the
// process transport used by local launchers such as generic stdio MCP relays.
func MCPTransportRequested(args []string, envValue string) bool {
	v := strings.ToLower(strings.TrimSpace(envValue))
	if v == "stdio" || v == "mcp-stdio" || v == "real-mcp-stdio" {
		return true
	}
	for _, arg := range args {
		a := strings.ToLower(strings.TrimSpace(arg))
		if a == "stdio" || a == "mcp-stdio" || a == "--mcp-stdio" || a == "--transport=stdio" || a == "--mcp-transport=stdio" {
			return true
		}
	}
	return false
}

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type toolCallParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

type resourceReadParams struct {
	URI string `json:"uri"`
}

func (s *Server) mcpHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("MCP-Protocol-Version", mcpProtocolVersion)
	switch r.Method {
	case http.MethodPost:
		s.mcpHTTPPost(w, r)
	case http.MethodGet:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "node-initiated SSE stream is not available"})
	case http.MethodOptions:
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version, Mcp-Method, Mcp-Name")
		w.WriteHeader(http.StatusNoContent)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	}
}

func (s *Server) mcpHTTPPost(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "empty MCP JSON-RPC body"})
		return
	}
	if r.Header.Get("MCP-Protocol-Version") == mcpProtocolVersion && r.Header.Get("Mcp-Method") != "" {
		var requests []json.RawMessage
		if trimmed[0] == '[' {
			_ = json.Unmarshal(trimmed, &requests)
		} else {
			requests = []json.RawMessage{trimmed}
		}
		for _, raw := range requests {
			var req mcpRequest
			if json.Unmarshal(raw, &req) == nil && req.Method != "" && req.Method != r.Header.Get("Mcp-Method") {
				writeJSON(w, http.StatusBadRequest, mcpError(req.ID, -32020, "Mcp-Method does not match request method"))
				return
			}
		}
	}
	if trimmed[0] == '[' {
		var raw []json.RawMessage
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			writeJSON(w, http.StatusBadRequest, mcpError(nil, -32700, err.Error()))
			return
		}
		responses := make([]any, 0, len(raw))
		for _, item := range raw {
			resp, reply := s.handleMCPJSON(r.Context(), item)
			if reply {
				responses = append(responses, resp)
			}
		}
		if len(responses) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSON(w, http.StatusOK, responses)
		return
	}
	resp, reply := s.handleMCPJSON(r.Context(), trimmed)
	if !reply {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func parseSmallTimeout(raw string, def, max int) int {
	if strings.TrimSpace(raw) == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

func (s *Server) handleMCPJSON(ctx context.Context, raw json.RawMessage) (any, bool) {
	var req mcpRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return mcpError(nil, -32700, err.Error()), true
	}
	response, reply := s.handleMCPRequest(ctx, req)
	if !reply {
		return nil, false
	}
	safe, err := s.filterOutput(response, "")
	if err != nil {
		return mcpError(nil, -32603, "output withheld"), true
	}
	return safe, true
}

func (s *Server) handleMCPRequest(ctx context.Context, req mcpRequest) (any, bool) {
	id := req.ID
	if strings.TrimSpace(req.Method) == "" {
		return mcpError(id, -32600, "missing JSON-RPC method"), true
	}
	isNotification := req.ID == nil
	switch req.Method {
	case "server/discover":
		return mcpResponse(id, mcpCacheable(map[string]any{
			"supportedVersions": []string{mcpProtocolVersion},
			"capabilities": map[string]any{
				"tools":     map[string]any{"listChanged": false},
				"resources": map[string]any{"subscribe": false, "listChanged": false},
			},
			"serverInfo": map[string]any{"name": "shellmcp-go", "version": fmt.Sprintf("build-%d", parseBuildVersion(BuildVersion))},
		}, 30000, "public")), !isNotification
	case "initialize":
		// Legacy compatibility shim. MCP 2026-07-28 is stateless and no longer
		// requires initialize/initialized, but older clients can still connect.
		return mcpResponse(id, map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities": map[string]any{
				"tools":     map[string]any{"listChanged": false},
				"resources": map[string]any{"subscribe": false, "listChanged": false},
			},
			"serverInfo": map[string]any{"name": "shellmcp-go", "version": fmt.Sprintf("build-%d", parseBuildVersion(BuildVersion))},
		}), !isNotification
	case "notifications/initialized", "notifications/cancelled":
		return nil, false
	case "tools/list":
		tools := s.mcpToolsForContext(ctx)
		var options struct {
			Detail string `json:"detail"`
		}
		if json.Unmarshal(req.Params, &options) == nil && options.Detail == "full" {
			tools = effectschema.WithEffects("shell", tools)
		}
		return mcpResponse(id, mcpCacheable(map[string]any{"tools": tools}, 30000, "private")), !isNotification
	case "tools/call":
		var params toolCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return mcpError(id, -32602, err.Error()), !isNotification
		}
		finished := s.journalDirect(params.Name, params.Arguments)
		result, err := s.callMCPTool(ctx, params.Name, params.Arguments)
		if err != nil {
			finished(nil, err.Error())
			return mcpError(id, -32000, err.Error()), !isNotification
		}
		finished(result, nil)
		return mcpResponse(id, result), !isNotification
	case "resources/list":
		if err := requireNoFilesystemACL(ctx, "resources/list"); err != nil {
			return mcpError(id, -32003, err.Error()), !isNotification
		}
		return mcpResponse(id, mcpCacheable(map[string]any{"resources": s.mcpResources()}, 30000, "private")), !isNotification
	case "resources/read":
		if err := requireNoFilesystemACL(ctx, "resources/read"); err != nil {
			return mcpError(id, -32003, err.Error()), !isNotification
		}
		var params resourceReadParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return mcpError(id, -32602, err.Error()), !isNotification
		}
		contents, err := s.readMCPResource(params.URI)
		if err != nil {
			return mcpError(id, -32004, err.Error()), !isNotification
		}
		return mcpResponse(id, mcpCacheable(map[string]any{"contents": contents}, 5000, "private")), !isNotification
	default:
		return mcpError(id, -32601, "method not found: "+req.Method), !isNotification
	}
}

func (s *Server) mcpToolsForContext(ctx context.Context) []map[string]any {
	if _, active := filesystemACLFromContext(ctx); !active {
		return s.mcpTools()
	}
	allowed := map[string]bool{"system_inspect": true, "file_editor": true, "file_transfer": true, "system_resource_summary": true}
	tools := s.mcpTools()
	filtered := make([]map[string]any, 0, len(allowed))
	for _, tool := range tools {
		name, _ := tool["name"].(string)
		if allowed[name] {
			filtered = append(filtered, tool)
		}
	}
	return filtered
}

func mcpResponse(id any, result any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "result": result}
}

func mcpError(id any, code int, message string) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}}
}

func mcpText(text string, structured any) map[string]any {
	return map[string]any{
		"resultType":        "complete",
		"content":           []map[string]any{{"type": "text", "text": text}},
		"structuredContent": structured,
	}
}

func mcpCacheable(payload map[string]any, ttlMs int, scope string) map[string]any {
	out := make(map[string]any, len(payload)+3)
	for key, value := range payload {
		out[key] = value
	}
	out["resultType"] = "complete"
	out["ttlMs"] = ttlMs
	out["cacheScope"] = scope
	return out
}

func (s *Server) mcpTools() []map[string]any {
	return []map[string]any{
		{
			"name":        "mcp_manage",
			"description": mcpManageDescription,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":            map[string]any{"type": "string", "enum": []string{"list", "upsert", "remove", "enable", "disable", "restart", "status", "config", "oauth_start", "oauth_state", "oauth_complete"}},
					"ref":               map[string]any{"type": []string{"string", "null"}, "description": "Child ref. For upsert it is also used when config.ref is empty."},
					"config":            mcpManageConfigSchema(),
					"expected_revision": map[string]any{"type": "string", "pattern": "^(absent|[0-9a-f]{64})$", "description": "upsert/remove only: absent requires a missing ref; otherwise use config_revision from list/config/status. Omit for an unconditional legacy write."},
					"redirect_uri":      map[string]any{"type": "string", "description": "oauth_start only: public HTTPS callback (Bez Hands Server fills it in)."},
					"state":             map[string]any{"type": "string", "description": "oauth_complete only."},
					"code":              map[string]any{"type": "string", "description": "oauth_complete only."},
					"error":             map[string]any{"type": "string", "description": "oauth_complete only: provider error, cancels the flow."},
				},
				"required":             []string{"action"},
				"additionalProperties": false,
			},
		},
		{
			"name":        "mcp_tools",
			"description": "Run MCP tools/list for one configured child MCP on this host. This checks the child's protocol/tools, not just whether its process exists. Use the ref returned by mcp_manage list or status.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"ref": map[string]any{"type": "string"}, "_connection_scope": map[string]any{"type": "string", "pattern": "^[0-9a-fA-F]{64}$"}, "_connection_instance": map[string]any{"type": "string", "pattern": "^[0-9a-fA-F]{64}$"}, "_connection_expires_at": map[string]any{"type": "integer"}, "_mcp_apps_meta": map[string]any{"type": "object"}},
				"required":   []string{"ref"}, "additionalProperties": false, "dependentRequired": map[string]any{"_connection_scope": []string{"_connection_expires_at", "_connection_instance"}},
			},
		},
		{
			"name":        "mcp_call",
			"description": "Call one named tool on a child MCP running or connected through this ShellMCP host. Use mcp_tools first; arguments are passed to the child. A remote endpoint is reached from this host and no SSH tunnel is implied.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"ref":               map[string]any{"type": "string"},
					"_connection_scope": map[string]any{"type": "string", "pattern": "^[0-9a-fA-F]{64}$"}, "_connection_instance": map[string]any{"type": "string", "pattern": "^[0-9a-fA-F]{64}$"}, "_connection_expires_at": map[string]any{"type": "integer"},
					"name":           map[string]any{"type": "string"},
					"arguments":      map[string]any{"type": []string{"object", "null"}, "additionalProperties": true},
					"_mcp_apps_meta": map[string]any{"type": "object"},
				},
				"required": []string{"ref", "name"}, "additionalProperties": false, "dependentRequired": map[string]any{"_connection_scope": []string{"_connection_expires_at", "_connection_instance"}},
			},
		},
		{"name": "mcp_request", "description": "Read resources, prompts or completions of a child MCP.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"ref": map[string]any{"type": "string"}, "_connection_scope": map[string]any{"type": "string", "pattern": "^[0-9a-fA-F]{64}$"}, "_connection_instance": map[string]any{"type": "string", "pattern": "^[0-9a-fA-F]{64}$"}, "_connection_expires_at": map[string]any{"type": "integer"}, "method": map[string]any{"type": "string", "enum": []string{"resources/list", "resources/read", "resources/templates/list", "prompts/list", "prompts/get", "completion/complete"}}, "params": map[string]any{"type": []string{"object", "null"}, "additionalProperties": true}}, "required": []string{"ref", "method"}, "additionalProperties": false}},
		{"name": "mcp_connection_close", "description": "Close one trusted Hub child connection partition.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"ref": map[string]any{"type": "string"}, "_connection_scope": map[string]any{"type": "string", "pattern": "^[0-9a-fA-F]{64}$"}, "_connection_instance": map[string]any{"type": "string", "pattern": "^[0-9a-fA-F]{64}$"}}, "required": []string{"ref", "_connection_scope", "_connection_instance"}, "additionalProperties": false}},
		{
			"name":        "system_inspect",
			"description": "Read bounded, automatically redacted host diagnostics without executing a command. Supports read_file and list_directory on Linux, macOS, Windows and Android.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":    map[string]any{"type": "string", "enum": []string{"read_file", "list_directory"}},
					"path":      map[string]any{"type": "string"},
					"max_bytes": map[string]any{"type": []string{"integer", "null"}, "minimum": 1, "maximum": 67108864},
					"offset":    map[string]any{"type": []string{"integer", "null"}, "minimum": 0},
				},
				"required": []string{"action", "path"}, "additionalProperties": false,
			},
		},
		fileTransferToolDefinition(),
		{
			"name":        "file_editor",
			"description": "View and edit text files without shell/sed. view returns current N:hhhh line ids; str_replace changes exact text (or a unique whitespace-equivalent match); on no/multiple match it returns current candidate text with fresh line ids so retry needs no reread. batch_edit applies several line-id edits atomically and rejects all changes if any id is stale; successful edits return a compact diff with fresh ids for the next edit. create creates a new file; delete removes one file. Line ids are N:hhhh and come from editor results (and compatible readers).",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":      map[string]any{"type": "string", "enum": []string{"view", "create", "str_replace", "batch_edit", "delete"}},
					"path":        map[string]any{"type": "string"},
					"content":     map[string]any{"type": []string{"string", "null"}, "description": "create content; for batch_edit content lives on each operation"},
					"old_text":    map[string]any{"type": []string{"string", "null"}, "description": "str_replace: raw current file text, without line-id prefixes"},
					"new_text":    map[string]any{"type": []string{"string", "null"}, "description": "str_replace replacement text"},
					"replace_all": map[string]any{"type": "boolean", "default": false},
					"start_line":  map[string]any{"type": []string{"integer", "null"}, "minimum": 1, "description": "view: first line, default 1"},
					"end_line":    map[string]any{"type": []string{"integer", "null"}, "minimum": 1, "description": "view: inclusive last line, default start+199"},
					"max_bytes":   map[string]any{"type": []string{"integer", "null"}, "minimum": 1, "maximum": 67108864, "description": "view response byte cap, default 65536"},
					"raw":         map[string]any{"type": "boolean", "default": false, "description": "view: return exact selected text, original newlines, byte counts and line IDs instead of annotated display"},
					"operations": map[string]any{
						"type": []string{"array", "null"}, "maxItems": 50,
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"action":  map[string]any{"type": "string", "enum": []string{"replace", "insert"}},
								"start":   map[string]any{"description": "replace: N:hhhh line id; insert: N:hhhh anchor, 0=file start, -1=file end"},
								"end":     map[string]any{"description": "optional inclusive N:hhhh end id for replace"},
								"content": map[string]any{"type": "string"},
							},
							"required": []string{"action", "start", "content"}, "additionalProperties": false,
						},
					},
				},
				"required": []string{"action", "path"}, "additionalProperties": false,
			},
		},
		{
			"name":        "shell_exec",
			"description": "Prefer argv for direct executable arguments and stdin for multiline scripts. Source is transferred as data, not quoted into Bash. E.g. argv=[python3,-], stdin=<Python code>, or file_editor.create then argv=[interpreter,path]. Avoid Python -c, nested Bash quoting, heredocs and base64. Legacy cmd and background jobs remain supported.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"cmd":         map[string]any{"type": "string", "description": "Legacy command parsed by the host shell; do not use for literal argv."},
					"argv":        map[string]any{"type": "array", "minItems": 1, "maxItems": shell.MaxArgvCount, "items": map[string]any{"type": "string"}, "description": "Direct executable and argument array. Quotes, dollar signs, backticks and newlines are literal. Not supported by SSH or Shizuku backends."},
					"stdin":       map[string]any{"type": "string", "description": "Optional UTF-8 source/data passed directly to process stdin (max 1048576 bytes). Example: argv=[python3,-] or [docker,exec,-i,container,ruby,-] with stdin=script. Avoid nested shell quoting, python -c, heredocs and base64 for source code."},
					"cwd":         map[string]any{"type": []string{"string", "null"}},
					"timeout":     map[string]any{"type": []string{"integer", "null"}, "description": "Command timeout in seconds; pass 15 for a 15-second timeout. Omit or use null for the executor default."},
					"env":         map[string]any{"type": []string{"object", "null"}, "additionalProperties": true},
					"background":  map[string]any{"type": "boolean", "default": false},
					"run_as_user": map[string]any{"type": []string{"string", "null"}},
				},
				"oneOf":                []any{map[string]any{"required": []string{"cmd"}}, map[string]any{"required": []string{"argv"}}},
				"additionalProperties": false,
			},
		},
		{
			"name":        "file_checkpoint",
			"description": "Explicit durable filesystem checkpoints, separate from normal editing. create snapshots one or more files/directories into a SHA-256 content-addressed gzip store (unchanged content is deduplicated). diff compares a checkpoint to live files. restore is destructive but first automatically saves the current state as a restore-safety checkpoint and returns its id, so the restore itself is reversible. list/delete/cleanup/gc manage history. Do NOT create a checkpoint before every file_editor call; create one at meaningful boundaries such as before a refactor, migration, deploy, or config change.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":        map[string]any{"type": "string", "enum": []string{"create", "list", "diff", "restore", "delete", "cleanup", "gc"}, "default": "create"},
					"path":          map[string]any{"type": []string{"string", "null"}, "description": "Single path shorthand for create"},
					"paths":         map[string]any{"type": []string{"array", "null"}, "items": map[string]any{"type": "string"}, "description": "Files or directory roots to checkpoint"},
					"checkpoint_id": map[string]any{"type": []string{"string", "null"}, "description": "Required for diff/restore/delete"},
					"name":          map[string]any{"type": []string{"string", "null"}, "description": "Human-readable unique name for a manual checkpoint"},
					"ttl_days":      map[string]any{"type": []string{"integer", "null"}, "minimum": 0, "default": 30},
					"limit":         map[string]any{"type": []string{"integer", "null"}, "minimum": 1},
					"max_age_days":  map[string]any{"type": []string{"integer", "null"}, "minimum": 0, "description": "cleanup: additionally remove checkpoints this old or older"},
				},
				"additionalProperties": false,
			},
		},
		{
			"name":        "file_backup",
			"description": "Legacy compatibility backup tool for older clients. Prefer file_editor for normal text changes and file_checkpoint for explicit durable restore points at meaningful boundaries; do not create a backup before every edit.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":       map[string]any{"type": "string", "enum": []string{"backup", "list", "cleanup", "restore"}, "default": "backup"},
					"path":         map[string]any{"type": []string{"string", "null"}},
					"backup_id":    map[string]any{"type": []string{"string", "null"}},
					"ttl_days":     map[string]any{"type": []string{"integer", "null"}, "default": 30},
					"label":        map[string]any{"type": []string{"string", "null"}},
					"use_sudo":     map[string]any{"type": "boolean", "default": false},
					"overwrite":    map[string]any{"type": "boolean", "default": false},
					"limit":        map[string]any{"type": []string{"integer", "null"}},
					"max_age_days": map[string]any{"type": []string{"integer", "null"}},
				},
				"additionalProperties": false,
			},
		},
		{
			"name":        "tasks",
			"description": "List or read background shell_exec jobs kept by this ShellMCP process.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": []string{"string", "null"}},
				},
				"additionalProperties": false,
			},
		},
		{
			"name":        "system_info",
			"description": "Return OS, CPU, memory, hostname and ShellMCP capability/transport metadata for this host.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		},
		{
			"name":        "system_resource_summary",
			"description": "Sample current CPU utilization, memory availability, and root filesystem capacity on this host. Returns a timestamp and per-component availability; accepts no paths or other inputs.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
			"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false},
		},
	}
}

func (s *Server) callMCPTool(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
	switch name {
	case "mcp_manage":
		if err := requireNoFilesystemACL(ctx, name); err != nil {
			return nil, err
		}
		return s.mcpManageContext(ctx, args)
	case "mcp_tools":
		if err := requireNoFilesystemACL(ctx, name); err != nil {
			return nil, err
		}
		return s.mcpChildTools(ctx, args)
	case "mcp_call":
		return s.mcpChildCall(ctx, args)
	case "mcp_request":
		if err := requireNoFilesystemACL(ctx, name); err != nil {
			return nil, err
		}
		return s.mcpChildRequest(ctx, args)
	case "mcp_connection_close":
		if err := requireNoFilesystemACL(ctx, name); err != nil {
			return nil, err
		}
		ref, _ := args["ref"].(string)
		scope, err := childConnectionScope(args)
		if err != nil {
			return nil, err
		}
		if err := validateChildConnectionInstance(s.mcpConnectionInstance(ref), args, scope); err != nil {
			expected, ok := args["_connection_instance"].(string)
			if !ok || mcpclient.ValidateScope(expected) != nil || !s.childMCP.CanRetryScopeClose(ref, scope) {
				return nil, err
			}
			// Close-only exception: exact retained/confirmed scope, no allocation and
			// no assertion that an unknown old connector's remote session vanished.
		}
		if strings.TrimSpace(ref) == "" || scope == "" {
			return nil, errors.New("mcp_connection_close requires ref and _connection_scope")
		}
		if err := s.childMCP.CloseScope(ref, scope); err != nil {
			return nil, err
		}
		return mcpText("Child MCP connection closed", map[string]any{"ref": ref, "closed": true}), nil
	case "shell_exec":
		if err := requireNoFilesystemACL(ctx, name); err != nil {
			return nil, err
		}
		return s.mcpShellExec(ctx, args)
	case "system_inspect":
		policy, _ := filesystemScopeFromContext(ctx)
		return s.mcpSystemInspectWithACL(args, policy)
	case "file_transfer":
		return s.mcpFileTransfer(ctx, args)
	case "file_editor":
		policy, _ := filesystemScopeFromContext(ctx)
		return s.mcpFileEditorWithACL(args, policy)
	case "file_checkpoint":
		if err := requireNoFilesystemACL(ctx, name); err != nil {
			return nil, err
		}
		return s.mcpFileCheckpoint(args)
	case "file_backup":
		if err := requireNoFilesystemACL(ctx, name); err != nil {
			return nil, err
		}
		return s.mcpFileBackup(args)
	case "tasks":
		return s.mcpTasks(args)
	case "system_info":
		info := system.Get()
		payload := map[string]any{
			"system":              info,
			"capability_registry": s.mcpCapabilityRegistryWithTools(s.mcpTools()),
		}
		return mcpText(fmt.Sprintf("system info for %s", info.Host), payload), nil
	case "system_resource_summary":
		summary := system.ResourceSummaryNow(ctx)
		return mcpText(fmt.Sprintf("resource sample for %s", s.cfg.Name), summary), nil
	default:
		return nil, fmt.Errorf("unknown tool %s", name)
	}
}

func (s *Server) mcpSystemInspect(args map[string]any) (map[string]any, error) {
	return s.mcpSystemInspectWithACL(args, nil)
}

func (s *Server) mcpSystemInspectWithACL(args map[string]any, acl *fsacl.Policy) (map[string]any, error) {
	var req inspecthost.Request
	b, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &req); err != nil {
		return nil, err
	}
	req.AllowedRoots = append([]string(nil), s.cfg.InspectRoots...)
	req.FilesystemACL = acl
	result, err := inspecthost.Run(req)
	if err != nil {
		return nil, err
	}
	return mcpText("Read-only system inspection completed.", map[string]any{"server": s.cfg.Name, "inspection": result}), nil
}

func (s *Server) mcpManage(args map[string]any) (map[string]any, error) {
	return s.mcpManageContext(context.Background(), args)
}

func (s *Server) mcpManageContext(ctx context.Context, args map[string]any) (map[string]any, error) {
	action, _ := args["action"].(string)
	ref, _ := args["ref"].(string)
	var expectedRevision *string
	if raw, supplied := args["expected_revision"]; supplied {
		if action != "upsert" && action != "remove" {
			return nil, errors.New("mcp_manage expected_revision is supported only for upsert and remove")
		}
		value, ok := raw.(string)
		if !ok {
			return nil, errors.New("mcp_manage expected_revision must be a string")
		}
		expectedRevision = &value
	}
	if action == "list" {
		return mcpText("MCP supervisors", map[string]any{"agents": s.mcpAgentsForCapabilities(), "admin_attach": true, "conditional_updates": true}), nil
	}
	if action == "upsert" {
		config, ok := args["config"].(map[string]any)
		if !ok {
			return nil, errors.New("mcp_manage upsert requires config")
		}
		data, err := json.Marshal(upsertConfigForDecode(config))
		if err != nil {
			return nil, fmt.Errorf("encode MCP config: %w", err)
		}
		var agent supervisor.Agent
		if err := json.Unmarshal(data, &agent); err != nil {
			return nil, fmt.Errorf("decode MCP config: %w", err)
		}
		agent = normalizeUpsertAgent(agent, ref, config)
		s.mcpManageMu.Lock()
		defer s.mcpManageMu.Unlock()
		previous, previousErr := s.supervisor.Agent(agent.Ref)
		if previousErr != nil && !errors.Is(previousErr, supervisor.ErrUnknownRef) {
			return nil, previousErr
		}
		// Preserve the original form guard before recovering an omitted flag
		// for a native client roundtrip of a redacted definition.
		if agent.AdminAttached && previousErr == nil && (!previous.AdminAttached || previous.OwnerProfileID != "" || previous.User != "" || len(previous.ToolAllowlist) != 0) {
			return nil, errors.New("MCP ref is already managed outside the attachment form")
		}
		if _, supplied := config["admin_attached"]; !supplied && previousErr == nil {
			agent.AdminAttached = previous.AdminAttached
		}
		environmentInput, err := parseProtectedMCPEnvironmentInput(config)
		if err != nil {
			return nil, err
		}
		input, err := parseProtectedMCPHeaderInput(config)
		if err != nil {
			return nil, err
		}
		if input.Present && (!agent.AdminAttached || agent.URL == "") {
			return nil, errors.New("protected headers require an attached remote MCP server")
		}
		if environmentInput.Present || environmentInput.Clear || previous.EnvCredential != "" {
			if input.Present || previous.HeaderCredential != "" || agent.AdminAttached {
				return nil, errors.New("protected stdio environment cannot be combined with remote attachment credentials")
			}
			return s.mcpUpsertProtectedEnvironment(agent, previous, environmentInput, expectedRevision)
		}
		var previousIdentity *protectedMCPHeaderIdentity
		if previousErr == nil {
			previousIdentity = &protectedMCPHeaderIdentity{Ref: previous.Ref, URL: previous.URL, CredentialID: previous.HeaderCredential}
		}
		if (input.Present || previous.HeaderCredential != "") && s.oauthManager == nil {
			return nil, errors.New("protected MCP headers are unavailable")
		}
		var revision string
		outcome, updateErr := applyProtectedMCPHeaderUpdate(s.oauthManager, previousIdentity,
			protectedMCPHeaderIdentity{Ref: agent.Ref, URL: agent.URL}, input,
			func(credentialID string) (bool, error) {
				agent.HeaderCredential = credentialID
				var changed bool
				var err error
				revision, changed, err = s.supervisor.UpsertWithRevision(agent, expectedRevision)
				return changed, err
			}, func() error { return s.childMCP.Close(agent.Ref) })
		if updateErr != nil && !outcome.Committed {
			return nil, updateErr
		}
		saved := map[string]any{"action": action, "ref": agent.Ref, "transport": agent.Transport, "enabled": agent.Enabled, "config_revision": revision, "unchanged": !outcome.Changed, "has_protected_headers": outcome.HasProtectedHeaders}
		if updateErr != nil {
			// The conditional write was accepted. Do not describe a cleanup
			// failure as a rejected configuration or expose its header context.
			saved["cleanup_pending"] = true
			saved["warning"] = "MCP definition saved; previous connection credential cleanup is incomplete"
		}
		if agent.OAuth != nil && agent.OAuth.Enabled {
			saved["next_action"] = map[string]any{"action": "oauth_start", "ref": agent.Ref}
		} else {
			saved["next_action"] = map[string]any{"tool": "mcp_tools", "ref": agent.Ref}
		}
		return mcpText("MCP definition saved", saved), nil
	}
	if action == "oauth_complete" {
		// The browser landed on a public callback (Bez Hands Server), which relays
		// the one-time state and code here. The state alone selects the flow.
		if s.oauthManager == nil {
			return nil, errors.New("outbound OAuth is unavailable")
		}
		state, _ := args["state"].(string)
		if providerError, _ := args["error"].(string); strings.TrimSpace(providerError) != "" {
			s.oauthManager.Cancel(state)
			return nil, errors.New("authorization was not completed by the provider")
		}
		code, _ := args["code"].(string)
		completedRef, err := s.oauthManager.CompleteRef(ctx, state, code)
		if err != nil {
			return nil, err
		}
		return mcpText("MCP OAuth authorization completed", map[string]any{"ref": completedRef, "completed": true}), nil
	}
	if ref == "" {
		return nil, errors.New("mcp_manage requires ref for action " + action)
	}
	if action == "oauth_start" || action == "oauth_state" {
		agent, agentErr := s.supervisor.Agent(ref)
		if agentErr != nil {
			return nil, agentErr
		}
		if agent.OAuth == nil || !agent.OAuth.Enabled {
			return nil, fmt.Errorf("MCP child %q has no outbound OAuth configuration", ref)
		}
		if s.oauthManager == nil {
			return nil, errors.New("outbound OAuth is unavailable")
		}
		if action == "oauth_state" {
			status, statusErr := s.oauthManager.Status(ref)
			if statusErr != nil {
				return nil, statusErr
			}
			return mcpText("MCP OAuth status", map[string]any{"ref": ref, "oauth": status}), nil
		}
		oauthConfig := *agent.OAuth
		if redirect, _ := args["redirect_uri"].(string); strings.TrimSpace(redirect) != "" {
			oauthConfig.RedirectURI = strings.TrimSpace(redirect)
		}
		started, startErr := s.oauthManager.Start(ctx, ref, agent.URL, oauthConfig)
		if startErr != nil {
			return nil, startErr
		}
		return mcpText("MCP OAuth authorization started", map[string]any{"ref": ref, "oauth": started}), nil
	}
	var err error
	switch action {
	case "enable":
		err = s.setMCPEnabled(ref, true)
	case "disable":
		err = s.setMCPEnabled(ref, false)
	case "restart":
		agent, agentErr := s.supervisor.Agent(ref)
		if agentErr != nil {
			return nil, agentErr
		}
		if agent.Transport != "stdio" {
			return nil, fmt.Errorf("mcp_manage restart only applies to stdio servers, got %s", agent.Transport)
		}
		restartCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err = s.childMCP.Restart(restartCtx, agent)
	case "remove":
		s.mcpManageMu.Lock()
		defer s.mcpManageMu.Unlock()
		previous, _ := s.supervisor.Agent(ref)
		var changed bool
		changed, err = s.supervisor.RemoveWithRevision(ref, expectedRevision)
		if err == nil && changed {
			err = s.childMCP.Close(ref)
			if err == nil && previous.HeaderCredential != "" && s.oauthManager != nil {
				err = s.oauthManager.RemoveHeaders(previous.HeaderCredential)
			}
			if err == nil && previous.EnvCredential != "" && s.oauthManager != nil {
				err = s.oauthManager.RemoveEnvironment(previous.EnvCredential)
			}
		}
		if err == nil {
			return mcpText("MCP definition removed", map[string]any{"action": action, "ref": ref, "config_revision": supervisor.ConfigRevisionAbsent, "unchanged": !changed}), nil
		}
	case "status":
		agent, agentErr := s.supervisor.Agent(ref)
		if agentErr != nil {
			return nil, agentErr
		}
		status := s.childMCP.Status(ref)
		return mcpText("MCP status", map[string]any{"agent": redactMCPAgent(agent), "status": status, "config_revision": supervisor.ConfigRevision(agent), "has_protected_headers": agent.HeaderCredential != "", "has_protected_env": agent.EnvCredential != ""}), nil
	case "config":
		agent, agentErr := s.supervisor.Agent(ref)
		if agentErr != nil {
			return nil, agentErr
		}
		return mcpText("MCP config", map[string]any{"agent": redactMCPAgent(agent), "config_revision": supervisor.ConfigRevision(agent), "has_protected_headers": agent.HeaderCredential != "", "has_protected_env": agent.EnvCredential != ""}), nil
	default:
		return nil, fmt.Errorf("unknown mcp_manage action %s", action)
	}
	if err != nil {
		return nil, err
	}
	return mcpText("MCP action completed", map[string]any{"action": action, "ref": ref}), nil
}

var secretMCPConfigKey = regexp.MustCompile(`(?i)(token|secret|password|passwd|api[_-]?key|credential|authorization)`)
var mcpEnvReference = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)

func redactMCPAgent(agent supervisor.Agent) supervisor.Agent {
	agent.EnvCredential = ""
	agent.HeaderCredential = ""
	agent.AdminAttached = false
	agent.Command = redact.Secrets(agent.Command)
	agent.Args = redactMCPArgs(agent.Args)
	agent.URL = redactMCPURL(agent.URL)
	agent.Env = redactMCPMap(agent.Env, false)
	agent.Headers = redactMCPMap(agent.Headers, true)
	return agent
}

func redactMCPArgs(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	result := make([]string, len(args))
	redactNext := false
	for i, arg := range args {
		if redactNext {
			result[i] = redactMCPConfigValue(arg)
			redactNext = false
			continue
		}
		if key, _, found := strings.Cut(arg, "="); found && secretMCPConfigKey.MatchString(strings.TrimLeft(key, "-")) {
			result[i] = key + "=<redacted:argument>"
			continue
		}
		result[i] = redact.Secrets(arg)
		redactNext = strings.HasPrefix(arg, "-") && secretMCPConfigKey.MatchString(strings.TrimLeft(arg, "-"))
	}
	return result
}

func redactMCPMap(values map[string]string, headers bool) map[string]string {
	if len(values) == 0 {
		return nil
	}
	result := make(map[string]string, len(values))
	for key, value := range values {
		if mcpEnvReference.MatchString(value) {
			result[key] = value
		} else if headers || secretMCPConfigKey.MatchString(key) {
			result[key] = "<redacted:configuration>"
		} else {
			result[key] = redact.Secrets(value)
		}
	}
	return result
}

func redactMCPConfigValue(value string) string {
	if mcpEnvReference.MatchString(value) {
		return value
	}
	return "<redacted:argument>"
}

func redactMCPURL(value string) string {
	parsed, err := url.Parse(value)
	if err != nil {
		return redact.Secrets(value)
	}
	if parsed.User != nil {
		parsed.User = url.User("<redacted>")
	}
	query := parsed.Query()
	for key := range query {
		if secretMCPConfigKey.MatchString(key) {
			query[key] = []string{"<redacted:query>"}
		} else {
			for index, item := range query[key] {
				query[key][index] = redact.Secrets(item)
			}
		}
	}
	parsed.RawQuery = query.Encode()
	return redact.Secrets(parsed.String())
}

func (s *Server) setMCPEnabled(ref string, enabled bool) error {
	agent, err := s.supervisor.Agent(ref)
	if err != nil {
		return err
	}
	if err := s.supervisor.SetEnabled(ref, enabled); err != nil {
		return err
	}
	if !enabled && agent.Transport == "stdio" {
		return s.childMCP.Close(ref)
	}
	return nil
}

func (s *Server) mcpShellExec(ctx context.Context, args map[string]any) (map[string]any, error) {
	// Validate raw strings before JSON marshaling replaces invalid UTF-8.
	if raw, exists := args["stdin"]; exists {
		source, ok := raw.(string)
		if !ok || len(source) > shell.MaxStdinBytes || strings.ContainsRune(source, '\x00') || !utf8.ValidString(source) {
			return nil, fmt.Errorf("shell_exec stdin must be valid UTF-8 without NUL, up to %d bytes", shell.MaxStdinBytes)
		}
	}
	var req shell.Request
	b, _ := json.Marshal(args)
	if err := json.Unmarshal(b, &req); err != nil {
		return nil, err
	}
	if _, present := args["cmd"]; present {
		if _, alsoArgv := args["argv"]; alsoArgv {
			return nil, errors.New("shell_exec accepts cmd or argv, not both")
		}
	}
	if err := shell.ValidateCommandSpec(req); err != nil {
		return nil, err
	}
	s.applyDefaults(&req)
	if err := s.sshBackendError(req); err != nil {
		return nil, err
	}
	if req.Background {
		var err error
		req, err = s.prepareExecutionAudit(ctx, req)
		if err != nil {
			return nil, err
		}
		j := s.jobs.Start(req)
		payload := map[string]any{"status": "running", "job_id": j.ID, "server": s.cfg.Name, "started_at": j.StartedAt}
		return mcpText("Shell command continues in background.", payload), nil
	}
	res := s.runShell(ctx, req)
	payload := map[string]any{"server": s.cfg.Name, "result": res}
	return mcpText("shell_exec completed", payload), nil
}

func (s *Server) mcpTasks(args map[string]any) (map[string]any, error) {
	tid, _ := args["task_id"].(string)
	if tid != "" {
		j, ok := s.jobs.Get(tid)
		if !ok {
			return mcpText("Task not found: "+tid, map[string]any{"task_id": tid, "status": "not_found"}), nil
		}
		return mcpText(fmt.Sprintf("Task %s: %s", tid, j.State), j), nil
	}
	jobs := s.jobs.List()
	return mcpText(fmt.Sprintf("%d task(s)", len(jobs)), map[string]any{"count": len(jobs), "tasks": jobs}), nil
}

func (s *Server) mcpCapabilityRegistryWithTools(tools []map[string]any) map[string]any {
	mode := s.cfg.Mode
	if mode == "" {
		mode = "webhook"
	}
	return map[string]any{
		"ok":              true,
		"schema_version":  2,
		"host":            s.cfg.Name,
		"capability_role": "real_mcp_server",
		"protocol":        map[string]any{"name": "mcp", "version": mcpProtocolVersion},
		"transport_layer": map[string]any{
			"name":                       "shellmcp",
			"mode":                       mode,
			"http_path":                  "/mcp",
			"stdio":                      true,
			"poll_mode":                  strings.Contains(strings.ToLower(mode), "poll") || s.cfg.QueueEnabled,
			"streamable_http_compatible": true,
		},
		"tools": tools,
	}
}

func (s *Server) mcpResources() []map[string]any {
	return []map[string]any{
		{"uri": "shellmcp://system/info", "name": "System info", "mimeType": "application/json"},
		{"uri": "shellmcp://system/health", "name": "ShellMCP health", "mimeType": "application/json"},
		{"uri": "shellmcp://jobs", "name": "ShellMCP jobs", "mimeType": "application/json"},
		{"uri": "shellmcp://capabilities", "name": "ShellMCP MCP capability registry", "mimeType": "application/json"},
	}
}

func (s *Server) readMCPResource(uri string) ([]map[string]any, error) {
	var payload any
	switch uri {
	case "shellmcp://system/info":
		payload = system.Get()
	case "shellmcp://system/health":
		payload = map[string]any{"ok": true, "time": time.Now().Unix(), "jobs": len(s.jobs.List()), "name": s.cfg.Name, "heartbeat": s.cfg.HeartbeatEnabled, "queue": s.cfg.QueueEnabled, "mode": s.cfg.Mode, "default_user": s.cfg.DefaultUser, "default_home": s.cfg.DefaultHome, "default_cwd": s.cfg.DefaultCwd}
	case "shellmcp://jobs":
		payload = map[string]any{"count": len(s.jobs.List()), "jobs": s.jobs.List()}
	case "shellmcp://capabilities":
		payload = s.mcpCapabilityRegistryWithTools(effectschema.WithEffects("shell", s.mcpTools()))
	default:
		return nil, fmt.Errorf("unknown resource URI %s", uri)
	}
	b, _ := json.MarshalIndent(payload, "", "  ")
	return []map[string]any{{"uri": uri, "mimeType": "application/json", "text": string(b)}}, nil
}

// ServeMCPStdio runs the real MCP protocol over newline-delimited JSON stdio.
// The generic Bez Hands relay can select stdio_format=ndjson for this transport;
// HTTP users get the same protocol through POST /mcp plus GET /mcp polling.
func (s *Server) ServeMCPStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	if s.cfg.LocalAuthorityConfig != "" {
		return errStandaloneAuthority
	}
	defer s.keepStorage(ctx)()
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	enc := json.NewEncoder(out)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		resp, reply := s.handleMCPJSON(ctx, append([]byte(nil), line...))
		if !reply {
			continue
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func childToolAllowed(agent supervisor.Agent, name string) bool {
	if len(agent.ToolAllowlist) == 0 {
		return true
	}
	for _, allowed := range agent.ToolAllowlist {
		if allowed == name {
			return true
		}
	}
	return false
}

func filterChildTools(agent supervisor.Agent, tools []map[string]any) []map[string]any {
	if len(agent.ToolAllowlist) == 0 {
		return tools
	}
	out := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		name, _ := tool["name"].(string)
		if childToolAllowed(agent, name) {
			out = append(out, tool)
		}
	}
	return out
}

func appsRequestMetadata(raw any) map[string]any {
	meta, _ := raw.(map[string]any)
	if meta == nil {
		return nil
	}
	info, _ := meta["io.modelcontextprotocol/clientInfo"].(map[string]any)
	name, _ := info["name"].(string)
	version, _ := info["version"].(string)
	caps, _ := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
	ext, _ := caps["extensions"].(map[string]any)
	ui, present := ext["io.modelcontextprotocol/ui"].(map[string]any)
	extensions := map[string]any{}
	if present {
		app := map[string]any{}
		if values, ok := ui["mimeTypes"].([]any); ok {
			mime := []any{}
			for _, v := range values {
				if text, ok := v.(string); ok {
					mime = append(mime, text)
				}
			}
			app["mimeTypes"] = mime
		}
		extensions["io.modelcontextprotocol/ui"] = app
	}
	return map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientInfo": map[string]any{"name": name, "version": version}, "io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": extensions}}
}

func (s *Server) mcpChildTools(ctx context.Context, args map[string]any) (map[string]any, error) {
	ref, _ := args["ref"].(string)
	if strings.TrimSpace(ref) == "" {
		return nil, errors.New("mcp_tools requires ref")
	}
	agent, err := s.supervisor.Agent(ref)
	if err != nil {
		return nil, err
	}
	scope, err := childConnectionScope(args)
	if err != nil {
		return nil, err
	}
	generation := s.childMCP.Generation(ref)
	if err := validateChildConnectionInstance(s.mcpConnectionInstanceAt(ref, generation), args, scope); err != nil {
		return nil, err
	}
	if scope != "" {
		ctx = mcpclient.WithExpectedGeneration(ctx, generation)
	}
	callCtx, cancel, err := childScopedContext(ctx, args, scope)
	if err != nil {
		return nil, err
	}
	defer cancel()
	var tools []map[string]any
	meta := appsRequestMetadata(args["_mcp_apps_meta"])
	if meta == nil || scope == "" {
		tools, err = s.childMCP.ListToolsScoped(callCtx, agent, scope)
	} else {
		ctx, cancel := context.WithTimeout(callCtx, 30*time.Second)
		defer cancel()
		seen := map[string]bool{}
		params := map[string]any{"_meta": meta}
		total := 0
		complete := false
		for page := 0; page < 64; page++ {
			var result map[string]any
			result, err = s.childMCP.RequestScoped(ctx, agent, scope, "tools/list", params)
			if err != nil {
				break
			}
			var encoded []byte
			encoded, err = json.Marshal(result)
			if err != nil {
				break
			}
			total += len(encoded)
			items, ok := result["tools"].([]any)
			if !ok || total > 64<<20 || len(tools)+len(items) > 4096 {
				err = errors.New("mcp child: invalid or oversized tools/list")
				break
			}
			for _, item := range items {
				tool, ok := item.(map[string]any)
				name, named := tool["name"].(string)
				if !ok || !named || strings.TrimSpace(name) == "" {
					err = errors.New("mcp child: invalid tools/list tool")
					break
				}
				tools = append(tools, effectschema.StripNativeHint(tool))
			}
			if err != nil {
				break
			}
			next, more := result["nextCursor"]
			if !more {
				complete = true
				break
			}
			cursor, ok := next.(string)
			if !ok || seen[cursor] {
				err = errors.New("mcp child: invalid or repeated cursor")
				break
			}
			seen[cursor] = true
			params = map[string]any{"_meta": meta, "cursor": cursor}
		}
		if err == nil && !complete {
			err = errors.New("mcp child: tools/list page limit exceeded")
		}
	}
	if err != nil {
		return nil, err
	}
	tools = filterChildTools(agent, tools)
	return mcpText("Child MCP tools", map[string]any{
		"ref": ref, "tools": tools,
		"schema_complete": true, "schema_completeness": "complete",
	}), nil
}

// childBudget gives a request to a child the configured finite time. Queue
// callbacks have cancellation but no deadline, so without it HTTP falls back to
// its handshake timeout and a silent stdio child holds its pipe for good.
func (s *Server) childBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := time.Duration(s.cfg.ExecTimeout) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return context.WithTimeout(ctx, timeout)
}

func (s *Server) mcpChildCall(ctx context.Context, args map[string]any) (map[string]any, error) {
	ctx, cancelExecution := s.childBudget(ctx)
	defer cancelExecution()
	ref, _ := args["ref"].(string)
	name, _ := args["name"].(string)
	if strings.TrimSpace(ref) == "" || strings.TrimSpace(name) == "" {
		return nil, errors.New("mcp_call requires ref and name")
	}
	arguments, _ := args["arguments"].(map[string]any)
	next, err := takeChildContinue(arguments)
	if err != nil {
		return nil, err
	}
	agent, err := s.supervisor.Agent(ref)
	if err != nil {
		return nil, err
	}
	if !childToolAllowed(agent, name) {
		return nil, fmt.Errorf("mcp child %q tool %q is not allowed by tool_allowlist", ref, name)
	}
	meta, err := filesystemACLMetaForChildCall(ctx, ref, name)
	if err != nil {
		return nil, err
	}
	scope, err := childConnectionScope(args)
	if err != nil {
		return nil, err
	}
	generation := s.childMCP.Generation(ref)
	if err := validateChildConnectionInstance(s.mcpConnectionInstanceAt(ref, generation), args, scope); err != nil {
		return nil, err
	}
	if scope != "" {
		ctx = mcpclient.WithExpectedGeneration(ctx, generation)
	}
	callCtx, cancel, err := childScopedContext(ctx, args, scope)
	if err != nil {
		return nil, err
	}
	defer cancel()
	if err := validatePTYServiceControl(agent, name, arguments, shell.CheckSelfServiceControl); err != nil {
		return nil, err
	}
	if err := s.auditChildInvocation(callCtx, ref, name, arguments, scope); err != nil {
		return nil, err
	}
	if scope != "" {
		for k, v := range appsRequestMetadata(args["_mcp_apps_meta"]) {
			if meta == nil {
				meta = map[string]any{}
			}
			meta[k] = v
		}
	}
	if agent.CallerContext == nil || *agent.CallerContext {
		meta = withCallerMeta(ctx, meta)
	}
	var result map[string]any
	jobID, _ := ctx.Value(childTaskJobKey{}).(string)
	callCtx, stopParts := s.reportPartial(callCtx, jobID)
	defer stopParts()
	if next == nil && jobID != "" && args["_child_task_poll_only"] == true && scope != "" && agent.OwnerProfileID != "" && agent.TaskBridge &&
		agent.Transport == "streamable-http" && agent.ProtocolVersion == mcpProtocolVersion {
		result, err = s.childMCP.CallToolBoundWithTasks(callCtx, agent, name, arguments, meta, scope,
			func(continuation mcpclient.ChildTaskContinuation) error {
				return s.saveChildTaskCheckpoint(ctx, jobID, agent.Ref, name, scope, agent.OwnerProfileID, continuation)
			})
	} else if s.childInteractionsReady() {
		call := childCall{s: s, agent: agent, tool: name, scope: scope, caller: interactionCaller(ctx), arguments: arguments, meta: meta}
		result, err = s.callChildInteractively(callCtx, call, next)
	} else if next != nil {
		err = errors.New("this node keeps no unfinished calls")
	} else {
		result, err = s.childMCP.CallToolScopedWithMeta(callCtx, agent, name, arguments, meta, scope)
		result = withoutForgedContinue(result)
	}
	if err != nil {
		return s.childAuthorizationAction(callCtx, agent, err)
	}
	if result["resultType"] == "task" {
		return nil, errors.New("mcp child: unnegotiated Tasks result; upstream execution outcome is unknown; do not retry")
	}
	return mcpText("Child MCP tool completed", map[string]any{"ref": ref, "name": name, "result": result}), nil
}

// Only the configured provider can issue a link for this child.
func (s *Server) childAuthorizationAction(ctx context.Context, agent supervisor.Agent, cause error) (map[string]any, error) {
	if !mcpclient.IsAuthorizationRequired(cause) || agent.OAuth == nil || !agent.OAuth.Enabled || s.oauthManager == nil {
		return nil, cause
	}
	started, err := s.oauthManager.Start(ctx, agent.Ref, agent.URL, *agent.OAuth)
	if err != nil {
		return nil, fmt.Errorf("%w; unable to start authorization; check this child's OAuth configuration", cause)
	}
	const instruction = "Open the link to authorize this child MCP, then retry."
	result := mcpText(instruction+" "+started.AuthorizationURL, map[string]any{
		"code": "auth_required", "ref": agent.Ref, "reauthorization_url": started.AuthorizationURL, "instruction": instruction,
	})
	result["isError"] = true
	return result, nil
}

func childConnectionScope(args map[string]any) (string, error) {
	raw, exists := args["_connection_scope"]
	if !exists {
		return "", nil
	}
	scope, ok := raw.(string)
	if !ok {
		return "", errors.New("_connection_scope must be an opaque string")
	}
	if err := mcpclient.ValidateScope(scope); err != nil {
		return "", err
	}
	return strings.ToLower(scope), nil
}

func (s *Server) mcpChildRequest(ctx context.Context, args map[string]any) (map[string]any, error) {
	ctx, cancelExecution := s.childBudget(ctx)
	defer cancelExecution()
	ref, _ := args["ref"].(string)
	method, _ := args["method"].(string)
	if strings.TrimSpace(ref) == "" {
		return nil, errors.New("mcp_request requires ref")
	}
	switch method {
	case "resources/list", "resources/read", "resources/templates/list", "prompts/list", "prompts/get", "completion/complete":
	default:
		return nil, errors.New("mcp_request method is not allowed; use mcp_tools/mcp_call for tools")
	}
	scope, err := childConnectionScope(args)
	if err != nil {
		return nil, err
	}
	generation := s.childMCP.Generation(ref)
	if err := validateChildConnectionInstance(s.mcpConnectionInstanceAt(ref, generation), args, scope); err != nil {
		return nil, err
	}
	if scope != "" {
		ctx = mcpclient.WithExpectedGeneration(ctx, generation)
	}
	// An unscoped request uses the shared ref-only session, like mcp_tools and
	// mcp_call do. Public child endpoints read MCP Apps ui:// views this way.
	agent, err := s.supervisor.Agent(ref)
	if err != nil {
		return nil, err
	}
	params, _ := args["params"].(map[string]any)
	if params == nil {
		params = map[string]any{}
	}
	params = mcpclient.WithoutCallerContext(params)
	callCtx, cancel, err := childScopedContext(ctx, args, scope)
	if err != nil {
		return nil, err
	}
	defer cancel()
	result, err := s.childMCP.RequestScoped(callCtx, agent, scope, method, params)
	if mcpclient.NotOffered(method, err) {
		return mcpText("This MCP server does not offer "+method, map[string]any{"ref": ref, "method": method, "unsupported": true}), nil
	}
	if err != nil {
		return nil, err
	}
	return mcpText("Child MCP request completed", map[string]any{"ref": ref, "method": method, "result": result}), nil
}

// A short trusted Hub admission deadline bounds delayed queued execution. The
// close operation deliberately does not require a still-live deadline.
func childScopedContext(ctx context.Context, args map[string]any, scope string) (context.Context, context.CancelFunc, error) {
	if scope == "" {
		return ctx, func() {}, nil
	}
	raw, ok := args["_connection_expires_at"]
	if !ok {
		return nil, nil, errors.New("scoped child operation requires _connection_expires_at")
	}
	var expires int64
	switch value := raw.(type) {
	case int:
		expires = int64(value)
	case int64:
		expires = value
	case float64:
		if value < 0 || value > float64(1<<53) || value != float64(int64(value)) {
			return nil, nil, errors.New("_connection_expires_at must be an integer Unix millisecond deadline")
		}
		expires = int64(value)
	case json.Number:
		var err error
		expires, err = value.Int64()
		if err != nil {
			return nil, nil, errors.New("_connection_expires_at must be an integer Unix millisecond deadline")
		}
	default:
		return nil, nil, errors.New("_connection_expires_at must be an integer Unix millisecond deadline")
	}
	deadline := time.UnixMilli(expires)
	now := time.Now()
	if !deadline.After(now) {
		return nil, nil, errors.New("scoped child operation admission expired")
	}
	if deadline.After(now.Add(time.Minute)) {
		return nil, nil, errors.New("scoped child admission deadline exceeds one minute")
	}
	callCtx, cancel := context.WithDeadline(ctx, deadline)
	return callCtx, cancel, nil
}

// Instance validation happens in the executing connector, not just Hub lookup:
// a delayed queue callback from an older connector cannot recreate its scope.
func validateChildConnectionInstance(current string, args map[string]any, scope string) error {
	if scope == "" {
		return nil
	}
	if current == "" {
		return errors.New("scoped child operations disabled: connector instance unavailable")
	}
	if err := mcpclient.ValidateScope(current); err != nil {
		return errors.New("scoped child operations disabled: invalid connector instance")
	}
	expected, ok := args["_connection_instance"].(string)
	if !ok || expected == "" {
		return errors.New("scoped child operation requires _connection_instance")
	}
	if err := mcpclient.ValidateScope(expected); err != nil {
		return errors.New("_connection_instance must be 64 hexadecimal characters")
	}
	if expected != current {
		return errors.New("connector instance changed; initialize a new connection")
	}
	return nil
}
