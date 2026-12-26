package hub

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

type compactTaskQuery struct {
	ID, Client, Target, Machine, PID, Status, Bucket string
	Limit                                            int
	Cursor                                           *taskListCursor
}
type compactTaskPageCursor struct {
	Key    taskListCursor `json:"key"`
	Filter string         `json:"filter"`
}
type compactTaskMetadata struct {
	ID           string      `json:"id"`
	Kind         string      `json:"kind"`
	Target       string      `json:"target"`
	MachineID    string      `json:"machine_id"`
	Tool         string      `json:"tool"`
	Status       string      `json:"status"`
	CreatedAt    float64     `json:"created_at"`
	StartedAt    float64     `json:"started_at"`
	CompletedAt  float64     `json:"completed_at"`
	Caller       *taskCaller `json:"caller"`
	ParentTaskID string      `json:"parent_task_id"`
	TraceID      string      `json:"trace_id"`
	Revision     int64
	Source       string
}

func (q compactTaskQuery) fingerprint() string {
	raw, _ := json.Marshal([]string{q.ID, q.Client, q.Target, q.Machine, q.PID, q.Status, q.Bucket})
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}
func parseCompactTaskQuery(v url.Values) (compactTaskQuery, error) {
	q := compactTaskQuery{ID: v.Get("task_id"), Client: v.Get("client_id"), Target: v.Get("target"), Machine: v.Get("machine_id"), PID: v.Get("pid"), Status: v.Get("status"), Bucket: v.Get("bucket"), Limit: 50}
	if q.PID != "" {
		n, err := strconv.Atoi(q.PID)
		if err != nil || n <= 0 || strconv.Itoa(n) != q.PID {
			return q, errors.New("invalid pid")
		}
	}
	if q.Target == "" {
		q.Target = v.Get("server_id")
	}
	if q.Bucket == "" {
		q.Bucket = "all"
	}
	for _, x := range []string{q.ID, q.Client, q.Target, q.Machine, q.Status, q.Bucket} {
		if len(x) > 512 || strings.TrimSpace(x) != x {
			return q, errors.New("invalid task filter")
		}
	}
	if v.Get("offset") != "" {
		return q, errors.New("compact task pages use a cursor")
	}
	switch q.Bucket {
	case "all", "active", "queued", "history":
	default:
		return q, errors.New("invalid task bucket")
	}
	switch q.Status {
	case "", "running", "dispatching", "queued", "queued_offline", "input_required", "completed", "failed", "cancelled", "cancel_requested":
	default:
		return q, errors.New("invalid task status")
	}
	if raw := v.Get("limit"); raw != "" {
		n, e := strconv.Atoi(raw)
		if e != nil || n < 1 || n > 200 {
			return q, errors.New("limit must be 1..200")
		}
		q.Limit = n
	}
	if raw := v.Get("cursor"); raw != "" {
		if len(raw) > 2048 {
			return q, errors.New("invalid task cursor")
		}
		data, e := base64.RawURLEncoding.DecodeString(raw)
		if e != nil {
			return q, errors.New("invalid task cursor")
		}
		var c compactTaskPageCursor
		if e = json.Unmarshal(data, &c); e != nil || c.Filter != q.fingerprint() || c.Key.TaskID == "" || len(c.Key.TaskID) > 256 || math.IsNaN(c.Key.CreatedAt) || math.IsInf(c.Key.CreatedAt, 0) {
			return q, errors.New("invalid task cursor or changed filters")
		}
		q.Cursor = &c.Key
	}
	return q, nil
}
func compactTaskBucket(status string) string {
	switch status {
	case "running", "dispatching", "cancel_requested":
		return "active"
	case "queued", "queued_offline", "input_required":
		return "queued"
	case "completed", "failed", "cancelled":
		return "history"
	}
	return "unknown"
}
func (q compactTaskQuery) matches(row compactTaskMetadata, page bool) bool {
	if q.ID != "" && row.ID != q.ID || q.Client != "" && (row.Caller == nil || row.Caller.ClientID != q.Client) || q.Target != "" && row.Target != q.Target || q.Machine != "" && row.MachineID != q.Machine || q.Status != "" && row.Status != q.Status {
		return false
	}
	if q.PID != "" && (row.Caller == nil || row.Caller.Process == nil || strconv.Itoa(row.Caller.Process.PID) != q.PID) {
		return false
	}
	if page && q.Bucket != "all" && compactTaskBucket(row.Status) != q.Bucket {
		return false
	}
	if page && q.Cursor != nil && (row.CreatedAt > q.Cursor.CreatedAt || row.CreatedAt == q.Cursor.CreatedAt && row.ID >= q.Cursor.TaskID) {
		return false
	}
	return true
}

const compactTaskCanonicalSQL = `kind IN ('shell','relay') AND (kind='shell' OR NOT EXISTS (SELECT 1 FROM task_records AS twin WHERE twin.kind='shell' AND twin.key=task_records.key))`
const compactTaskTargetSQL = `CASE WHEN kind='shell' THEN coalesce(nullif(json_extract(payload,'$.receipt_target'),''),(SELECT nullif(json_extract(twin.payload,'$.agent_id'),'') FROM task_records AS twin WHERE twin.kind='relay' AND twin.key=task_records.key),'shell:'||json_extract(payload,'$.server')) ELSE coalesce(json_extract(payload,'$.agent_id'),'') END`
const compactTaskStatusSQL = `CASE WHEN EXISTS (SELECT 1 FROM task_controls WHERE task_id=task_records.key) THEN 'cancel_requested' ELSE coalesce(json_extract(payload,'$.status'),'unknown') END`

func compactTaskSQLFilter(q compactTaskQuery) (string, []any) {
	where := compactTaskCanonicalSQL
	args := []any{}
	for _, f := range []struct{ expr, value string }{
		{"key", q.ID},
		{"coalesce(json_extract(payload,'$.caller.client_id'),'')", q.Client},
		{compactTaskTargetSQL, q.Target},
		{"coalesce(json_extract(payload,'$.machine_id'),'')", q.Machine},
		{"CAST(json_extract(payload,'$.caller.process.pid') AS TEXT)", q.PID},
		{compactTaskStatusSQL, q.Status},
	} {
		if f.value != "" {
			where += " AND (" + f.expr + ")=?"
			args = append(args, f.value)
		}
	}
	return where, args
}

// This projection is performed by SQLite. Executable input and result payloads
// never cross the storage boundary merely to render a task list.
func compactTaskMetadataSQL() string {
	return "json_object('id',key,'kind',kind,'target',(" + compactTaskTargetSQL + "),'machine_id',coalesce(json_extract(payload,'$.machine_id'),''),'tool',CASE WHEN kind='shell' THEN json_extract(payload,'$.tool_name') ELSE coalesce(json_extract(payload,'$.params.name'),json_extract(payload,'$.method')) END,'status',(" + compactTaskStatusSQL + "),'created_at',json_extract(payload,'$.created_at'),'started_at',coalesce(json_extract(payload,'$.started_at'),0),'completed_at',done,'caller',json_extract(payload,'$.caller'),'parent_task_id',coalesce(json_extract(payload,'$.parent_task_id'),''),'trace_id',coalesce(json_extract(payload,'$.trace_id'),''))"
}
func (s *Server) compactRoutes(requestedID string) map[string]compactTaskMetadata {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := map[string]compactTaskMetadata{}
	for id, j := range s.relayJobs {
		if j != nil && (s.cfg.ConfigDir == "" || j.Method == "tools/call" && !taskTerminal(j.Status)) {
			rows[id] = compactTaskMetadata{ID: id, Kind: "relay", Target: j.AgentID, Tool: firstString(j.Params, "name"), Status: j.Status, CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, CompletedAt: j.DoneAt, Caller: j.Caller, MachineID: j.MachineID, ParentTaskID: j.ParentTaskID, TraceID: j.TraceID, Revision: j.Revision}
		}
	}
	for id, j := range s.shellJobs {
		if j == nil {
			continue
		}
		// A queued route cancelled before dispatch has no executor history to query.
		cancelledHere := id == requestedID && j.Status == "cancelled" && j.StartedAt == 0 && !j.ClientHistory
		if s.cfg.ConfigDir == "" || strings.HasSuffix(id, historySuffix(j.Server)) && (!taskTerminal(j.Status) || j.CancelPending || cancelledHere) {
			target := j.ReceiptTarget
			if target == "" {
				target = rows[id].Target
			}
			if target == "" {
				target = "shell:" + j.Server
			}
			status := j.Status
			if j.CancelPending {
				status = "cancel_requested"
			}
			for _, c := range s.shellControls[j.Server] {
				if c.TaskID == id {
					status = "cancel_requested"
				}
			}
			rows[id] = compactTaskMetadata{ID: id, Kind: "shell", Target: target, Tool: j.ToolName, Status: status, CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, CompletedAt: j.DoneAt, Caller: j.Caller, MachineID: j.MachineID, ParentTaskID: j.ParentTaskID, TraceID: j.TraceID, Revision: shellCancelRevision(j), Source: "active_route"}
		}
	}
	return rows
}

func (s *Server) compactTaskPage(r *http.Request, q compactTaskQuery) ([]compactTaskMetadata, map[string]int, int, bool, error) {
	result := []compactTaskMetadata{}
	counts := map[string]int{}
	unknownMachine := 0
	complete := true
	if s.cfg.ConfigDir != "" {
		var err error
		result, counts, unknownMachine, err = s.compactLegacyPage(r.Context(), q)
		if err != nil {
			return nil, nil, 0, false, err
		}
	}
	rows := s.compactRoutes(q.ID)
	if s.cfg.ConfigDir != "" && (q.ID == "" || clientHistoryID(q.ID) && rows[q.ID].ID == "" && len(result) == 0) {
		for _, name := range s.historySources(r, q.ID) {
			jobs, ok := s.requestHistory(r, name, q.ID, q.Cursor, 200)
			if !ok || len(jobs) == 200 || q.Cursor != nil {
				complete = false
			}
			for _, j := range jobs {
				if _, active := rows[j.ID]; active && !taskTerminal(j.Status) {
					continue
				}
				target := j.ReceiptTarget
				if target == "" {
					target = "shell:" + name
				}
				rows[j.ID] = compactTaskMetadata{ID: j.ID, Kind: "shell", Target: target, Tool: j.ToolName, Status: j.Status, CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, CompletedAt: j.DoneAt, Caller: j.Caller, MachineID: j.MachineID, ParentTaskID: j.ParentTaskID, TraceID: j.TraceID, Revision: shellCancelRevision(&j), Source: "executor_history"}
			}
		}
	}
	for _, row := range rows {
		if q.matches(row, false) {
			counts[row.Status]++
			if row.MachineID == "" {
				unknownMachine++
			}
		}
		if q.matches(row, true) {
			result = append(result, row)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].CreatedAt == result[j].CreatedAt {
			return result[i].ID > result[j].ID
		}
		return result[i].CreatedAt > result[j].CreatedAt
	})
	if len(result) > q.Limit+1 {
		result = result[:q.Limit+1]
	}
	return result, counts, unknownMachine, complete, nil
}

func (s *Server) compactLegacyPage(ctx context.Context, q compactTaskQuery) ([]compactTaskMetadata, map[string]int, int, error) {
	result := []compactTaskMetadata{}
	counts := map[string]int{}
	unknownMachine := 0
	where, args := compactTaskSQLFilter(q)
	err := s.withTaskReadDatabaseContext(ctx, func(tx *sql.Tx) error {
		rows, e := tx.QueryContext(ctx, "SELECT ("+compactTaskStatusSQL+"),count(*),sum(CASE WHEN coalesce(json_extract(payload,'$.machine_id'),'')='' THEN 1 ELSE 0 END) FROM task_records WHERE "+where+" GROUP BY 1", args...)
		if e != nil {
			return e
		}
		for rows.Next() {
			var status string
			var n, u int
			if e = rows.Scan(&status, &n, &u); e != nil {
				rows.Close()
				return e
			}
			counts[status] = n
			unknownMachine += u
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		pageWhere := where
		pageArgs := append([]any(nil), args...)
		if q.Bucket != "all" {
			states := map[string]string{"active": "'running','dispatching','cancel_requested'", "queued": "'queued','queued_offline','input_required'", "history": "'completed','failed','cancelled'"}[q.Bucket]
			pageWhere += " AND (" + compactTaskStatusSQL + ") IN (" + states + ")"
		}
		if q.Cursor != nil {
			pageWhere += " AND (json_extract(payload,'$.created_at') < ? OR (json_extract(payload,'$.created_at') = ? AND key < ?))"
			pageArgs = append(pageArgs, q.Cursor.CreatedAt, q.Cursor.CreatedAt, q.Cursor.TaskID)
		}
		pageArgs = append(pageArgs, q.Limit+1)
		rows, e = tx.QueryContext(ctx, "SELECT "+compactTaskMetadataSQL()+",revision FROM task_records INDEXED BY task_records_inventory WHERE "+pageWhere+" ORDER BY json_extract(payload,'$.created_at') DESC,key DESC LIMIT ?", pageArgs...)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			var row compactTaskMetadata
			var rev int64
			if e = rows.Scan(&raw, &rev); e != nil {
				return e
			}
			if e = json.Unmarshal(raw, &row); e != nil {
				return e
			}
			row.Revision = rev
			result = append(result, row)
		}
		return rows.Err()
	})
	return result, counts, unknownMachine, err
}
func launcherSummary(owner *taskCaller) map[string]any {
	origin := executionOriginForCaller(owner)
	caller := map[string]any{"source": origin.Source, "connection_id": origin.ConnectionID, "connection_name": origin.ConnectionName, "profile_name": origin.ProfileName, "native_session_status": origin.NativeSessionStatus}
	if owner != nil {
		if p := owner.Process; p != nil {
			caller["pid"] = p.PID
			caller["process_started_at_ms"] = p.StartedAt
		}
		caller["client_id"] = owner.ClientID
		caller["profile_id"] = owner.ProfileID
		caller["profile_version"] = owner.ProfileVersion
	}
	return caller
}
func compactTaskSummary(row compactTaskMetadata, now float64) map[string]any {
	caller := launcherSummary(row.Caller)
	if row.Caller != nil {
		caller["subject"] = row.Caller.Subject
	}
	state := "not_requested"
	canCancel := row.Revision > 0 && !taskTerminal(row.Status) && row.Status != "cancel_requested" && (row.Kind == "shell" || row.Tool != "task/group" && (row.Status == "queued" || row.Status == "queued_offline"))
	reason := ""
	if !canCancel {
		reason = "task_is_terminal_or_transport_cannot_confirm_cancel"
	}
	if row.Status == "cancel_requested" {
		state = "requested"
		reason = "waiting_for_executor_acknowledgement"
	}
	if row.Status == "cancelled" {
		state = "acknowledged"
		if row.StartedAt <= 0 {
			state = "cancelled_before_start"
		}
	}
	out := map[string]any{"job_id": row.ID, "task_id": row.ID, "target": row.Target, "server_id": row.Target, "tool_name": row.Tool, "status": row.Status, "created_at": row.CreatedAt, "queued_at": row.CreatedAt, "caller": caller, "revision": row.Revision, "state_source": firstNonEmpty(row.Source, "durable_task_ledger"), "observed_at": now, "machine_identity_source": "not_recorded", "cancel": map[string]any{"supported": canCancel, "state": state, "reason": reason}, "receipt_path": "/admin/api/tasks/" + url.PathEscape(row.ID)}
	if row.MachineID != "" {
		out["machine_id"] = row.MachineID
		out["machine_identity_source"] = "recorded_at_admission"
	}
	if row.StartedAt > 0 {
		out["started_at"] = row.StartedAt
		if row.CompletedAt >= row.StartedAt && row.Status != "cancel_requested" {
			out["duration_ms"] = int64((row.CompletedAt - row.StartedAt) * 1000)
		}
	}
	if row.CompletedAt > 0 && row.Status != "cancel_requested" {
		out["completed_at"] = row.CompletedAt
	}
	if row.TraceID != "" {
		out["trace_id"] = row.TraceID
	}
	if row.ParentTaskID != "" {
		out["parent_task_id"] = row.ParentTaskID
	}
	return out
}
func (s *Server) adminCompactJobs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSON(w, 405, map[string]any{"detail": "method not allowed"})
		return
	}
	// The existing admin cookie/control gate admits the owner. Scoped MCP users
	// retain their separate, receipt-authorized list and cannot inspect the fleet.
	claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	_, bound := AccessProfileFromRequest(r)
	if len(claims) > 0 && (bound || !s.requestHasAdminRole(r)) {
		writeJSON(w, 403, map[string]any{"detail": "owner task inventory requires unscoped administrator access"})
		return
	}
	q, e := parseCompactTaskQuery(r.URL.Query())
	if e != nil {
		writeJSON(w, 400, map[string]any{"detail": e.Error()})
		return
	}
	rows, counts, unknown, complete, e := s.compactTaskPage(r, q)
	if e != nil {
		writeJSON(w, 503, map[string]any{"detail": "task metadata is temporarily unavailable", "coverage": map[string]any{"complete": false}})
		return
	}
	now := nowFloat()
	more := len(rows) > q.Limit
	if more {
		rows = rows[:q.Limit]
	}
	items := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		items = append(items, compactTaskSummary(row, now))
	}
	buckets := map[string]int{"active": 0, "queued": 0, "history": 0, "unknown": 0}
	total := 0
	for status, n := range counts {
		bucket := compactTaskBucket(status)
		buckets[bucket] += n
		if q.Bucket == "all" || q.Bucket == bucket {
			total += n
		}
	}
	coverage := map[string]any{"scope": "node_task_ledger", "complete": complete, "unknown_machine_total": unknown, "observed_at": now}
	for bucket, n := range buckets {
		coverage[bucket] = map[string]any{"total": n, "complete": complete}
	}
	out := map[string]any{"schema": "gptadmin.jobs/v2", "tasks": items, "total": total, "limit": q.Limit, "complete": complete && !more, "coverage": coverage, "status_counts": counts, "observed_at": now}
	if more {
		last := rows[len(rows)-1]
		raw, _ := json.Marshal(compactTaskPageCursor{Key: taskListCursor{CreatedAt: last.CreatedAt, TaskID: last.ID}, Filter: q.fingerprint()})
		out["next_cursor"] = base64.RawURLEncoding.EncodeToString(raw)
	}
	writeJSON(w, 200, out)
}
