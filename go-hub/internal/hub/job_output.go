package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

const (
	defaultJobOutputBytes = 8 << 10
	minJobOutputBytes     = 1000
	maxJobOutputBytes     = 64 << 10
	maxExpandPageBytes    = 16000
	// The fields around the text of an expand page, without its path.
	expandPageEnvelopeBytes = 400
	// A smaller page is not worth a call of its own.
	minExpandPageBytes = 256
)

// jobContinuation is how the reader of a cut result gets the rest: a call that
// can be repeated as it is, and one sentence for the model.
type jobContinuation struct {
	Operation string
	Call      map[string]any
	Hint      string
}

// expandCall is the ready call for the page of a saved value that starts at
// offset.
func expandCall(id, path string, offset, limit int) map[string]any {
	args := map[string]any{"id": id, "offset": offset, "limit": limit}
	if path != "" {
		args["path"] = path
	}
	return map[string]any{"name": "expand", "arguments": args}
}

// execPageBytes is the largest page that exec can return within its budget.
// The page is escaped once more there, at worst to twice its size. Zero means
// that no useful page fits.
func execPageBytes(limit, execBudget, pathBytes int) int {
	page := min(limit, (execBudget-expandPageEnvelopeBytes-2*pathBytes)/2)
	if page < minExpandPageBytes {
		return 0
	}
	return page
}

// expandContinuation reads on from the saved view. Offsets are those of
// expand: bytes of the JSON encoding of the value at path. Clients with a
// short tool list have no expand, so the hint also carries the same page for
// exec, or the whole result from job when exec has no room for a page.
func expandContinuation(id string, limit, execBudget int) func(path string, shown, total int) jobContinuation {
	return func(path string, shown, total int) jobContinuation {
		// JSON strings are valid JavaScript; Go's %q is not for every key.
		quotedID, _ := json.Marshal(id)
		quotedPath, _ := json.Marshal(path)
		without := `repeat this job call with "detail":"full"`
		if page := execPageBytes(limit, execBudget, len(quotedPath)); page > 0 {
			without = fmt.Sprintf("use exec with code: return await mcp.expand(%s,%s,%d,%d)", quotedID, quotedPath, shown, page)
		}
		return jobContinuation{
			Operation: id,
			Call:      expandCall(id, path, shown, limit),
			Hint:      fmt.Sprintf("Output is cut: first %d of %d bytes shown. The command has finished, do not run it again. To read on, make next_call. Without the expand tool, %s", shown, total, without),
		}
	}
}

// fullJobContinuation serves a caller that may not use expand, or a result too
// large to keep for it. The durable receipt still holds everything. name is the
// one the caller used: a profile may allow only that name of job.
func fullJobContinuation(name string, args map[string]any) func(string, int, int) jobContinuation {
	call := cloneMap(args)
	delete(call, "ack")
	call["detail"] = "full"
	return func(_ string, shown, total int) jobContinuation {
		return jobContinuation{
			Call: map[string]any{"name": name, "arguments": call},
			Hint: fmt.Sprintf("Output is cut: first %d of %d bytes shown. The command has finished, do not run it again. next_call returns the whole result.", shown, total),
		}
	}
}

// jsonBytes is the size of a value on the wire.
func jsonBytes(value any) int {
	encoded, err := json.Marshal(value)
	if err != nil {
		return maxJobOutputBytes + 1
	}
	return len(encoded)
}

// longestString finds the longest text of a JSON value and its JSON Pointer.
// Ties go to the first key in order, so the answer does not depend on maps.
func longestString(value any) (string, string) {
	best, path := "", ""
	consider := func(key string, item any) {
		if p, text := longestString(item); len(text) > len(best) {
			best, path = text, "/"+strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")+p
		}
	}
	switch v := value.(type) {
	case string:
		return "", v
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			consider(key, v[key])
		}
	case []any, []map[string]any:
		for i, item := range outputRows(v) {
			consider(strconv.Itoa(i), item)
		}
	}
	return path, best
}

// withString returns a copy of value with the string at pointer replaced.
// Only the containers on the way are copied.
func withString(value any, pointer, text string) any {
	if pointer == "" {
		return text
	}
	key, rest, nested := strings.Cut(pointer[1:], "/")
	if nested {
		rest = "/" + rest
	}
	switch v := value.(type) {
	case map[string]any:
		key = strings.ReplaceAll(strings.ReplaceAll(key, "~1", "/"), "~0", "~")
		out := cloneMap(v)
		out[key] = withString(v[key], rest, text)
		return out
	case []any, []map[string]any:
		rows := append([]any(nil), outputRows(v)...)
		if i, err := strconv.Atoi(key); err == nil && i < len(rows) {
			rows[i] = withString(rows[i], rest, text)
		}
		return rows
	}
	return value
}

// longestFitting returns the longest beginning of text that fits, cut at a
// line end when that costs at most half of it.
func longestFitting(text string, budget int, fits func(string) bool) string {
	end := sort.Search(min(len(text), budget), func(n int) bool { return !fits(utf8Prefix([]byte(text), n+1)) })
	head := utf8Prefix([]byte(text), end)
	if line := strings.LastIndexByte(head, '\n') + 1; line > len(head)/2 {
		return head[:line]
	}
	return head
}

// cutJobOutput fits a finished job into the budget. The answer keeps its
// ordinary shape and shows one unbroken beginning of its dominant text, or of
// the JSON itself when no single text dominates, and names the call that
// continues exactly where the beginning ends.
func cutJobOutput(view map[string]any, budget int, next func(path string, shown, total int) jobContinuation) map[string]any {
	finish := func(out map[string]any, path string, shown, total int) map[string]any {
		rest := next(path, shown, total)
		out["truncated"], out["next_call"], out["next_action"] = true, rest.Call, rest.Hint
		if rest.Operation != "" {
			out["operation_id"] = rest.Operation
		}
		return out
	}
	path, text := longestString(view)
	total := jsonBytes(text)
	inPlace := func(head string) map[string]any {
		// The closing quote is not part of what was shown.
		return finish(mapValue(withString(view, path, head)), path, jsonBytes(head)-1, total)
	}
	if path != "" && jsonBytes(inPlace("")) <= budget/2 {
		return inPlace(longestFitting(text, budget, func(head string) bool { return jsonBytes(inPlace(head)) <= budget }))
	}
	encoded, _ := json.Marshal(view)
	asJSON := func(head string) map[string]any {
		out := map[string]any{"text": head}
		for _, key := range []string{"job_id", "status", "owner_target", "owner_endpoint"} {
			if value, ok := view[key]; ok {
				out[key] = value
			}
		}
		return finish(out, "", len(head), len(encoded))
	}
	return asJSON(longestFitting(string(encoded), budget, func(head string) bool { return jsonBytes(asJSON(head)) <= budget }))
}

// presentJobOutput bounds a completed job for the model. Failures and media
// are returned whole, as for every other tool. So is an acknowledged receipt
// that cannot be saved: it is the only copy left.
func (s *Server) presentJobOutput(r *http.Request, name string, args, view map[string]any) (map[string]any, bool) {
	s.mu.Lock()
	budget, execBudget := s.hubSettingIntLocked("job_output_default_bytes"), s.hubSettingIntLocked("exec_output_default_bytes")
	s.mu.Unlock()
	if jsonBytes(view) <= budget || hasMediaOrFailure(view) {
		return view, false
	}
	// Mask before the cut, or a secret on the border would show in two halves.
	view = mapValue(s.maskOutput(r, view, false))
	if jsonBytes(view) <= budget {
		return view, false
	}
	// Pages live on this node; a forwarding node could not read them.
	forwarded := r != nil && r.Header.Get(nodePeerHopHeader) != ""
	next, id := fullJobContinuation(name, args), ""
	if !forwarded && (r == nil || authorizeToolCall(r, "hub", "expand") == nil) {
		id = s.rememberOperation(r, name, "", view)
	}
	if id != "" {
		next = expandContinuation(id, min(budget, maxExpandPageBytes), execBudget)
	} else if truthy(args["ack"]) {
		return view, false
	}
	return cutJobOutput(view, budget, next), true
}
