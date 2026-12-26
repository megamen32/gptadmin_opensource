package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// The suffix routes a lookup without a persistent Server index. It grants no access.
// Keep the timed dispatch format understood by 1.2.4.7, with 96 random bits.
func historySuffix(name string) string { return sha256Hex([]byte(name))[:8] }
func clientHistoryID(id string) bool {
	h, scoped, err := decodeOwnerHandle(id)
	if err != nil {
		return false
	}
	if scoped {
		id = h.LocalID
	}
	return strings.HasPrefix(id, "t1_") && len(id) > 32
}

func historyScope(c *taskCaller) string {
	if c == nil {
		return ""
	}
	id := c.ConnectionID
	if id == "" {
		id = c.TokenID
	}
	raw, _ := json.Marshal([]any{c.ClientID, id, c.Subject, c.ProfileID, c.ProfileVersion, c.BrowserSubject, c.BrowserBinding})
	return sha256Hex(raw)
}

func historyRecord(j *shellJob) map[string]any {
	meta := shellJob{ID: j.ID, Server: j.Server, CreatedAt: j.CreatedAt, ToolName: j.ToolName, TraceID: j.TraceID, Caller: j.Caller, FilesystemACL: j.FilesystemACL, ReceiptTarget: j.ReceiptTarget, MachineID: j.MachineID, ParentTaskID: j.ParentTaskID}
	scope := historyScope(j.Caller)
	if scope == "" {
		scope = "operator"
	}
	return map[string]any{"ID": j.ID, "Created": j.CreatedAt, "Scope": scope, "Metadata": meta}
}

type historyRead struct {
	name  string
	offer map[string]any
	reply chan historyReply
	// calls is set instead of reply for a page of the call journal.
	calls chan callsReply
	busy  bool
}
type historyReply struct {
	ID     string
	Failed bool
	Calls  *callsPage
	Rows   []struct {
		Cancelled bool
		ID        string
		Done      float64
		Metadata  shellJob
		Output    struct {
			Sealed []byte `json:"sealed_output"`
			Error  any    `json:"error"`
		}
	}
}

func (s *Server) offerHistoryLocked(w http.ResponseWriter, r *http.Request, name string) bool {
	for _, read := range s.historyReads {
		if read.name == name && read.offer != nil {
			if read.calls != nil && r.URL.Query().Get("call_journal") != "1" {
				read.offer = nil
				read.calls <- callsReply{Problem: callsUnsupported}
				continue
			}
			writeJSON(w, http.StatusOK, read.offer)
			read.offer = nil
			return true
		}
	}
	return false
}

func (s *Server) receiveHistory(w http.ResponseWriter, r *http.Request, name string) {
	var reply historyReply
	if readJSON(r, &reply) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	read := s.historyReads[reply.ID]
	if read == nil || read.offer != nil || read.name != name || !s.executorOwnsQueueCredentialLocked(r, name) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	delete(s.historyReads, reply.ID)
	if read.calls != nil {
		answer := callsReply{Problem: callsNoAnswer}
		if reply.Calls != nil {
			answer = callsReply{Page: *reply.Calls}
		}
		read.calls <- answer
	} else {
		read.reply <- reply
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func historyMachine(a *Agent) string {
	if a == nil || !truthyAny(a.Meta["approved"]) {
		return ""
	}
	return fullTargetIdentityFromAgents(a.AgentID, map[string]Agent{a.AgentID: *a})
}

func (s *Server) historySources(r *http.Request, id string) []string {
	if r == nil || offlineShellMCP(r) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	// An executor can be renamed without changing its enrolled physical pin.
	current := map[string]*Agent{}
	for target, a := range s.agents {
		if !strings.HasPrefix(target, "shell:") {
			continue
		}
		if pin := historyMachine(a); pin != "" && (current[pin] == nil || a.LastSeen > current[pin].LastSeen) {
			current[pin] = a
		}
	}
	seen := map[string]bool{}
	handle, scoped, _ := decodeOwnerHandle(id)
	for target, a := range s.agents {
		name, ok := strings.CutPrefix(target, "shell:")
		if !ok || a == nil || id != "" && !strings.HasSuffix(id, historySuffix(name)) || !profileAllowsTarget(r, target) || !agentOwnerConnectionAllowed(r, *a) {
			continue
		}
		// Members poll both queues. Only member-issued handles belong on
		// the peer route; writer-issued child tasks still use this queue.
		if route, routed := s.nodePeerRouteLocked(target); scoped && routed && route.NodeID == handle.OwnerID && s.localExecutors[target] == nil {
			continue
		}
		if live := current[historyMachine(a)]; live != nil && live != a {
			if !profileAllowsTarget(r, live.AgentID) || !agentOwnerConnectionAllowed(r, *live) {
				continue
			}
			name = strings.TrimPrefix(live.AgentID, "shell:")
		}
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	sort.Strings(names)
	return names
}

func (s *Server) requestHistory(r *http.Request, name, id string, cursor *taskListCursor, limit int) ([]shellJob, bool) {
	scope := s.historyReadScope(r)
	if scope == "" {
		return nil, false
	}
	query := map[string]any{"ID": id, "Scope": scope, "Limit": limit}
	if cursor != nil {
		query["Before"], query["BeforeID"] = cursor.CreatedAt, cursor.TaskID
	}
	var outputKey []byte
	if id != "" {
		key, err := s.receiptOutputKey(id)
		if err != nil {
			return nil, false
		}
		outputKey = key.PublicKey().Bytes()
		if exact := s.exactLocalHistoryReader(name, id); exact != nil {
			raw, err := exact.ReadExactLocalHistory(id, scope, outputKey)
			var reply historyReply
			if err == nil && len(raw) <= nodeConnBodyLimit && json.Unmarshal(raw, &reply.Rows) == nil {
				return s.projectHistoryReply(r, name, id, scope, limit, reply)
			}
			// A prepared successor may become ready before its first poll.
			// Exact completed receipts should not depend on that poll. Preserve
			// legacy running-job lookup only while ordinary polling is allowed.
			if s.nodeDrainBlocked() {
				return nil, false
			}
		}
	}
	requestID := newID()
	offer := map[string]any{"id": requestID, "tool_name": "__gptadmin_task_history", "history_query": query}
	if len(outputKey) > 0 {
		offer["output_key"] = outputKey
	}
	read := &historyRead{name: name, offer: offer, reply: make(chan historyReply, 1)}
	// The callback needs admission too; a pending authority update must be able to run.
	releaseAuthAdmission(r)
	s.mu.Lock()
	if s.historyReads == nil {
		s.historyReads = make(map[string]*historyRead)
	}
	s.historyReads[requestID] = read
	s.cond.Broadcast()
	timeout := s.shellQueuePollMaxLocked()
	// An offline executor must not hold an interactive read for a full long poll.
	if s.cfg.DefaultTimeout > 0 {
		timeout = min(timeout, s.cfg.DefaultTimeout)
	}
	s.mu.Unlock()
	// A poll bounds offline discovery, not a busy executor or an in-flight reply.
	deadline := time.Now().Add(s.cfg.DefaultTimeout)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case reply := <-read.reply:
			return s.projectHistoryReply(r, name, id, scope, limit, reply)
		case <-r.Context().Done():
		case <-timer.C:
		}
		s.mu.Lock()
		if remaining := time.Until(deadline); (read.offer == nil || read.busy) && id != "" && remaining > 0 && r.Context().Err() == nil {
			s.mu.Unlock()
			timer.Reset(remaining)
			continue
		}
		delete(s.historyReads, requestID)
		s.mu.Unlock()
		return nil, false
	}
}

type exactLocalHistoryReader interface {
	ReadExactLocalHistory(id, scope string, key []byte) ([]byte, error)
}

func (s *Server) exactLocalHistoryReader(name, id string) exactLocalHistoryReader {
	h, scoped, err := decodeOwnerHandle(id)
	if err != nil || !scoped || h.Kind != "task" || !strings.HasSuffix(id, historySuffix(name)) {
		return nil
	}
	// Match drain lock ordering (drainMu before mu). A concurrent undrain
	// cannot expand authority: the exact read still goes through the same
	// owner, live local executor pin, persisted spool and caller ACL checks.
	draining := s.nodeDrainBlocked()
	s.mu.Lock()
	defer s.mu.Unlock()
	pin := s.localShellIdentityLocked("shell:" + name)
	if pin == nil || h.OwnerID != s.localReadbackOwnerIDLocked() {
		return nil
	}
	mode := s.effectiveAuthMode()
	orderedReader := s.ordered != nil && mode == "reader"
	standaloneDrainedWriter := draining && s.ordered == nil && s.quorumNode == nil &&
		mode == "writer" && s.authInitialized && s.authRuntimeLock != nil &&
		!s.authState.Pending && !s.authState.ReadOnly && s.authLocalID == h.OwnerID &&
		pin.ID == s.authLocalID
	if !orderedReader && !standaloneDrainedWriter {
		return nil
	}
	reader, _ := s.nodeRuntime.(exactLocalHistoryReader)
	return reader
}

func (s *Server) projectHistoryReply(r *http.Request, name, id, scope string, limit int, reply historyReply) ([]shellJob, bool) {
	if reply.Failed || len(reply.Rows) > limit {
		return nil, false
	}
	var jobs []shellJob
	for _, row := range reply.Rows {
		j := row.Metadata
		if j.ID != row.ID || !strings.HasSuffix(j.ID, historySuffix(j.Server)) || (id != "" && id != j.ID) || scope != "*" && historyScope(j.Caller) != scope || j.CreatedAt <= 0 || row.Done < 0 {
			return nil, false
		}
		if j.Server != name {
			s.mu.Lock()
			original := s.agents["shell:"+j.Server]
			allowed := j.MachineID != "" && historyMachine(original) == j.MachineID && historyMachine(s.agents["shell:"+name]) == j.MachineID && profileAllowsTarget(r, original.AgentID) && agentOwnerConnectionAllowed(r, *original)
			s.mu.Unlock()
			if !allowed {
				continue
			}
		}
		if j.ReceiptTarget != "" && !profileAllowsTarget(r, j.ReceiptTarget) || s.authorizeTaskReceipt(r, j.Caller, j.FilesystemACL) != nil {
			continue
		}
		j.Result = nil
		j.Error = row.Output.Error
		j.DoneAt = row.Done
		if row.Done == 0 {
			if j.Error != nil || len(row.Output.Sealed) != 0 {
				return nil, false
			}
			j.Status = "running"
			jobs = append(jobs, j)
			continue
		}
		j.Status = "completed"
		if j.Error != nil {
			j.Status = "failed"
		}
		if row.Cancelled {
			j.Status = "cancelled"
		}
		if id != "" && len(row.Output.Sealed) > 0 {
			j.historyStreams = make(map[string][]byte)
			v, err := s.openReceiptOutput(id, row.Output.Sealed, nil, j.historyStreams)
			if err != nil {
				return nil, false
			}
			j.Result = v
		}
		jobs = append(jobs, j)
	}
	return jobs, true
}

func (s *Server) completedRelayJob(r *http.Request, target string, job *shellJob) *shellJob {
	s.mu.Lock()
	executor, ok := s.nodeRuntime.(interface{ CompletedShellOperation(string, []byte) string })
	local := s.localShellIdentityLocked(target) != nil
	s.mu.Unlock()
	if !ok || !local || len(job.SecretValues) != 0 {
		return nil
	}
	payload, err := json.Marshal(shellQueuePayload(job, nil))
	if err != nil {
		return nil
	}
	id := executor.CompletedShellOperation(sha256Hex([]byte(job.RequestKey)), payload)
	if id == "" {
		return nil
	}
	original, ok := s.clientHistoryTask(r, id, target)
	if !ok || original == nil || !taskTerminal(original.Status) {
		return nil
	}
	return original
}

func needsClientReceipt(r *http.Request, j *shellJob) bool {
	return r != nil && j != nil && j.ClientHistory && taskTerminal(j.Status) && j.Status != "cancelled" && !offlineShellMCP(r)
}

func (s *Server) clientHistoryTask(r *http.Request, id, owner string) (*shellJob, bool) {
	if !clientHistoryID(id) {
		return nil, true
	}
	complete := true
	for _, name := range s.historySources(r, id) {
		jobs, ok := s.requestHistory(r, name, id, nil, 1)
		complete = complete && ok
		if ok && len(jobs) == 1 && shellTaskOwnedBy(&jobs[0], owner) {
			return &jobs[0], true
		}
	}
	return nil, complete
}

func (s *Server) mergeClientHistory(r *http.Request, items []map[string]any, cursor *taskListCursor, limit int, exhausted bool) (map[string]any, error) {
	var missing []string
	for _, name := range s.historySources(r, "") {
		jobs, ok := s.requestHistory(r, name, "", cursor, limit+1)
		if !ok {
			missing = append(missing, "shell:"+name)
		}
		seen := make(map[string]bool, len(jobs))
		for _, j := range jobs {
			seen[j.ID] = true
		}
		// An undispatched job has no executor record yet. Merge only live routes.
		s.mu.Lock()
		var active []shellJob
		for id, j := range s.shellJobs {
			if j == nil || j.Server != name || seen[id] || taskTerminal(j.Status) || !strings.HasSuffix(id, historySuffix(name)) {
				continue
			}
			if cursor != nil && (j.CreatedAt > cursor.CreatedAt || j.CreatedAt == cursor.CreatedAt && id >= cursor.TaskID) {
				continue
			}
			active = append(active, *j)
		}
		s.mu.Unlock()
		for _, j := range active {
			if (j.ReceiptTarget == "" || profileAllowsTarget(r, j.ReceiptTarget)) && s.authorizeTaskReceipt(r, j.Caller, j.FilesystemACL) == nil {
				jobs = append(jobs, j)
			}
		}
		for _, j := range jobs {
			row := map[string]any{"task_id": j.ID, "status": mcpTaskStatus(j.Status), "target": "shell:" + name, "tool": j.ToolName, "created_at": j.CreatedAt, "get": fmt.Sprintf("mcp.tasks.get(%q)", j.ID), "receipt_path": "/admin/api/tasks/" + j.ID}
			if j.TraceID != "" {
				row["trace_id"] = j.TraceID
			}
			if j.ParentTaskID != "" {
				row["parent_task_id"] = j.ParentTaskID
			}
			items = append(items, row)
		}
		sort.Slice(items, func(i, j int) bool {
			a, b := items[i], items[j]
			x, y := a["created_at"].(float64), b["created_at"].(float64)
			return x > y || x == y && firstString(a, "task_id") > firstString(b, "task_id")
		})
		if len(items) > limit {
			exhausted = false
			items = items[:limit]
		}
	}
	out := map[string]any{"tasks": items, "complete": exhausted && len(missing) == 0, "replay": false}
	if len(missing) > 0 {
		out["unavailable_sources"] = missing
	}
	if !exhausted && len(items) > 0 {
		last, err := taskListCursorFromRow(items[len(items)-1])
		if err != nil {
			return nil, err
		}
		encoded, err := encodeTaskListCursor(last)
		if err != nil {
			return nil, err
		}
		out["next_cursor"] = encoded
	}
	return out, nil
}
