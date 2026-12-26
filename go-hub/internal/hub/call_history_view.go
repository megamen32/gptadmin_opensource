package hub

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const callsRecentTool = "calls_recent"

func callsRecentToolDefinition() map[string]any {
	return map[string]any{
		"name":        callsRecentTool,
		"description": "List your own recent calls, newest first: time, machine, the command itself, status, exit code, duration, job id. Use it after a lost answer or to continue earlier work; it runs nothing. Pass id for the full request of one call, chat:\"all\" for every chat of your connection.",
		"inputSchema": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
			"limit":   map[string]any{"type": "integer", "minimum": 1, "maximum": 50, "default": 10},
			"id":      map[string]any{"type": "string", "description": "Job id of one call"},
			"target":  map[string]any{"type": "string", "description": "One machine, for example shell:server-1"},
			"text":    map[string]any{"type": "string", "description": "Only calls whose request contains this text"},
			"failed":  map[string]any{"type": "boolean", "description": "Only calls that ended with an error"},
			"minutes": map[string]any{"type": "integer", "minimum": 1, "description": "Only calls started in the last N minutes"},
			"chat":    map[string]any{"type": "string", "enum": []string{"this", "all"}, "description": "this (default) when your client names its chat, otherwise all"},
			"cursor":  map[string]any{"type": "string", "description": "next_cursor of the previous answer"},
		}},
		"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false},
	}
}

func (s *Server) callsRecent(r *http.Request, args map[string]any) (map[string]any, int) {
	fail := func(err error, status int) (map[string]any, int) {
		return map[string]any{"status": "failed", "error": err.Error()}, status
	}
	if r == nil {
		return fail(errors.New("calls_recent needs an authenticated request"), http.StatusForbidden)
	}
	if err := authorizeToolCall(r, "hub", callsRecentTool); err != nil {
		return fail(err, http.StatusForbidden)
	}
	limit := 10
	if raw, set := args["limit"]; set {
		if limit = intFromAny(raw); limit < 1 || limit > 50 {
			return fail(errors.New("limit must be from 1 to 50"), http.StatusBadRequest)
		}
	}
	query := callsQuery{Limit: limit, Text: firstString(args, "text"), Failed: truthyAny(args["failed"]), Preview: 400}
	if minutes := intFromAny(args["minutes"]); minutes > 0 {
		query.Since = time.Now().Add(-time.Duration(minutes) * time.Minute).UnixMilli()
	}
	chat := callerChatFromRequest(r).Session
	scope := "every chat of your connection"
	id := firstString(args, "id", "job_id")
	if id != "" {
		query.IDs, query.Preview, query.Limit = []string{localCallID(id)}, 0, 1
	} else if chat != "" && firstString(args, "chat") != "all" {
		query.Session, scope = chat, "this chat only; chat:\"all\" shows every chat of your connection"
	}
	machine := strings.TrimPrefix(firstString(args, "target", "machine"), "shell:")
	result, err := s.readCalls(r, machine, query, firstString(args, "cursor"))
	if err != nil {
		return fail(err, http.StatusBadRequest)
	}
	calls := make([]map[string]any, 0, len(result.Rows))
	for _, row := range result.Rows {
		item := map[string]any{"id": row.ID, "at": time.UnixMilli(row.At).UTC().Format(time.RFC3339), "target": row.target(), "tool": row.toolName(), "status": row.State}
		if id != "" {
			item["arguments"] = row.Args
		} else {
			item["request"] = row.requestText()
		}
		if row.Cut > 0 {
			item["request_shortened"] = true
		}
		row.outcomeFields(item)
		if row.Answer == "kept" {
			item["read_answer"] = map[string]any{"name": "job", "arguments": map[string]any{"id": row.ID}}
		}
		calls = append(calls, item)
	}
	out := map[string]any{"status": "completed", "calls": calls, "scope": scope}
	if id != "" {
		delete(out, "scope")
	}
	if result.Next != "" && id == "" {
		out["next_cursor"] = result.Next
	}
	if missing := result.unavailable(); len(missing) > 0 {
		out["complete"], out["unavailable_machines"] = false, missing
	}
	return out, http.StatusOK
}

// localCallID is the id a machine knows: an owner handle wraps it.
func localCallID(id string) string {
	if h, scoped, err := decodeOwnerHandle(id); err == nil && scoped {
		return h.LocalID
	}
	return id
}

func (c callsResult) unavailable() map[string]string {
	out := map[string]string{}
	for _, m := range c.Machines {
		if m.Problem != "" {
			out["shell:"+m.Machine] = m.Problem
		} else if m.Page.Off && len(m.Page.Rows) == 0 {
			out["shell:"+m.Machine] = "journal_off"
		}
	}
	return out
}

func (row callRow) arguments() map[string]any {
	var args map[string]any
	_ = json.Unmarshal(row.Args, &args)
	return args
}

// target and toolName show a child MCP call as the caller addressed it.
func (row callRow) target() string {
	if row.Tool == "mcp_call" {
		if ref := firstString(row.arguments(), "ref"); ref != "" {
			return "mcp:shell:" + row.machine + ":" + ref
		}
	}
	return "shell:" + row.machine
}

func (row callRow) toolName() string {
	if row.Tool == "mcp_call" {
		if name := firstString(row.arguments(), "name"); name != "" {
			return name
		}
	}
	return row.Tool
}

// requestText is one readable line: the command for a shell call, otherwise the
// arguments.
func (row callRow) requestText() string {
	args := row.arguments()
	if row.Tool == "shell_exec" {
		text := firstString(args, "cmd")
		if argv, ok := args["argv"].([]any); ok && text == "" {
			parts := make([]string, 0, len(argv))
			for _, part := range argv {
				if word, ok := part.(string); ok {
					parts = append(parts, shellWord(word))
				}
			}
			text = strings.Join(parts, " ")
		}
		if stdin := firstString(args, "stdin"); stdin != "" {
			text += " <<< " + stdin
		}
		return shortText(text, 400)
	}
	if row.Tool == "mcp_call" {
		args = mapValue(args["arguments"])
	}
	raw, _ := json.Marshal(args)
	return shortText(string(raw), 400)
}

func shellWord(word string) string {
	if word != "" && !strings.ContainsAny(word, " \t\n\"'$`\\|&;<>()*?[]#~!{}") {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

func shortText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit] + "…"
}

func (row callRow) outcomeFields(item map[string]any) {
	end := row.Outcome
	if end == nil {
		if row.State == "unknown" {
			item["note"] = "the machine stopped before the end was written"
		}
		return
	}
	if end.Code != nil {
		item["exit_code"] = *end.Code
	}
	if end.Error != "" {
		item["error"] = end.Error
	}
	item["duration_ms"] = row.duration()
	item["answer_bytes"] = end.Out
	if row.Answer != "" {
		item["answer"] = row.Answer
	}
}

func (row callRow) duration() int64 {
	if row.Outcome.MS > 0 {
		return row.Outcome.MS
	}
	return max(0, row.Outcome.At-row.At)
}

// adminCalls is the owner's view: every machine, every caller.
func (s *Server) adminCalls(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "method not allowed"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	q := r.URL.Query()
	limit := 50
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > callsPageMax {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "limit must be from 1 to 100"})
			return
		}
		limit = n
	}
	stamp := func(key string) int64 { n, _ := strconv.ParseInt(q.Get(key), 10, 64); return max(0, n) }
	query := callsQuery{Limit: limit, Text: q.Get("q"), Failed: q.Get("failed") == "1", Connection: q.Get("connection"), Session: q.Get("session"), Tool: q.Get("tool"),
		Since: stamp("since"), Until: stamp("until"), Preview: 600}
	if id := q.Get("id"); id != "" {
		query.IDs, query.Preview, query.Limit = []string{localCallID(id)}, 0, 1
	}
	result, err := s.readCalls(r, strings.TrimPrefix(q.Get("machine"), "shell:"), query, q.Get("cursor"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	rows := make([]map[string]any, 0, len(result.Rows))
	for _, row := range result.Rows {
		item := map[string]any{"id": row.ID, "at": row.At, "machine": row.machine, "target": row.target(), "tool": row.toolName(), "state": row.State,
			"request": row.requestText(), "arguments": row.Args, "shortened_bytes": row.Cut,
			"connection": row.Connection, "connection_name": row.Name, "client": row.Client, "session": row.Session, "account": row.Account}
		row.outcomeFields(item)
		rows = append(rows, item)
	}
	machines := make([]map[string]any, 0, len(result.Machines))
	for _, m := range result.Machines {
		item := map[string]any{"machine": m.Machine, "problem": m.Problem}
		if m.Problem == "" {
			item["off"], item["bytes"], item["limit_bytes"], item["lost"] = m.Page.Off, m.Page.Bytes, m.Page.Limit, m.Page.Lost
		}
		machines = append(machines, item)
	}
	slices.SortFunc(machines, func(a, b map[string]any) int {
		return strings.Compare(a["machine"].(string), b["machine"].(string))
	})
	writeJSON(w, http.StatusOK, map[string]any{"calls": rows, "next_cursor": result.Next, "machines": machines})
}
