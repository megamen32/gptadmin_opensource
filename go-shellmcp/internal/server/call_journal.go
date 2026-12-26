package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/calljournal"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/redact"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
)

const (
	defaultCallRequestBytes = 32 << 10
	callsReadBudget         = 4 * time.Second
	callsFlushBudget        = 1500 * time.Millisecond
	callsReaders            = 2
	directScope             = "direct"
)

// CallJournalConfig is what this machine decides about its call journal. An
// unset value leaves the decision to the Hub settings.
type CallJournalConfig struct {
	Dir          string // empty: no journal
	Enabled      *bool
	MaxBytes     *int64
	RequestBytes int
}

func callJournalFromEnv(get func(string) string) CallJournalConfig {
	cfg := CallJournalConfig{Dir: strings.TrimSpace(get("SHELLMCP_CALL_JOURNAL_DIR")), RequestBytes: defaultCallRequestBytes}
	if value := strings.TrimSpace(get("SHELLMCP_CALL_JOURNAL")); value != "" {
		on := truthy(value)
		cfg.Enabled = &on
	}
	if value := strings.TrimSpace(get("SHELLMCP_CALL_JOURNAL_MAX_MB")); value != "" {
		if n, err := strconv.ParseInt(value, 10, 64); err == nil && n >= 1 && n <= 1<<20 {
			n <<= 20
			cfg.MaxBytes = &n
		} else {
			log.Printf("SHELLMCP_CALL_JOURNAL_MAX_MB ignored: expected a whole number of MB from 1 to %d", 1<<20)
		}
	}
	if value := strings.TrimSpace(get("SHELLMCP_CALL_JOURNAL_REQUEST_KB")); value != "" {
		if n, err := strconv.Atoi(value); err == nil && n >= 1 && n <= 512 {
			cfg.RequestBytes = n << 10
		} else {
			log.Print("SHELLMCP_CALL_JOURNAL_REQUEST_KB ignored: expected a whole number of KB from 1 to 512")
		}
	}
	return cfg
}

// WithDefaultDir keeps the journal beside the executor's identity unless the
// operator chose another folder, for example on a large slow disk.
func (c CallJournalConfig) WithDefaultDir(identityDir string) CallJournalConfig {
	if c.Dir == "" && identityDir != "" {
		c.Dir = filepath.Join(identityDir, "calls")
	}
	return c
}

func (s *Server) openCallJournal() {
	cfg := s.cfg.CallJournal
	if cfg.Dir == "" {
		return
	}
	var limit int64
	if cfg.MaxBytes != nil {
		limit = *cfg.MaxBytes
	}
	s.calls = calljournal.Open(cfg.Dir, limit)
	if cfg.Enabled != nil {
		s.calls.SetEnabled(*cfg.Enabled)
	}
	s.callReaders = make(chan struct{}, callsReaders)
}

// applyCallJournalSettings takes the Hub's values where the machine has none.
func (s *Server) applyCallJournalSettings(v map[string]any) {
	if s.cfg.CallJournal.Enabled == nil {
		if on, ok := v["call_journal_enabled"].(bool); ok {
			s.calls.SetEnabled(on)
		}
	}
	if s.cfg.CallJournal.MaxBytes == nil {
		if raw, ok := v["call_journal_max_mb"]; ok {
			if n := intAny(raw); n >= 0 && n <= 1<<20 {
				s.calls.SetLimit(int64(n) << 20)
			}
		}
	}
}

// journalJob records a job the Hub sent. argv is the command of a signed offer,
// which the envelope itself does not show.
func (s *Server) journalJob(q hub.QueueJob, argv []string) {
	if !s.calls.Enabled() {
		return
	}
	tool := q.ToolName
	if tool == "" || argv != nil {
		tool = "shell_exec"
	}
	call := calljournal.Call{ID: q.ID, At: time.Now().UnixMilli(), Tool: tool, Caller: callerOf(q.ExecutionOrigin)}
	if q.Journal != nil {
		call.Scope = q.Journal.Scope
	} else if q.Record != nil {
		call.Scope = q.Record.Scope
	}
	args, cut := calljournal.Trim(journalArguments(q, tool, argv), s.callRequestBytes())
	args = redact.Arguments(args)
	call.Args, call.Cut = calljournal.EncodeArgs(args), cut
	s.calls.Start(call)
}

func (s *Server) callRequestBytes() int {
	if n := s.cfg.CallJournal.RequestBytes; n > 0 {
		return n
	}
	return defaultCallRequestBytes
}

func callerOf(origin map[string]any) calljournal.Caller {
	fields := executionOriginFields(origin)
	text := func(keys ...string) string {
		for _, key := range keys {
			if value, _ := fields[key].(string); value != "" && value != "unknown" {
				return value
			}
		}
		return ""
	}
	return calljournal.Caller{Connection: text("connection_id", "client_id", "subject"), ConnectionName: text("connection_name"),
		Client: text("caller_client", "native_harness_hint"), Session: text("caller_session", "native_session_hint"), Account: text("caller_account")}
}

// journalArguments is the request as its caller wrote it. Secrets reach the
// executor as environment values, so those names get the caller's own text
// back. A Hub that sends no journal block gives no such list; then only what
// cannot hold a filled-in secret is recorded.
func journalArguments(q hub.QueueJob, tool string, argv []string) map[string]any {
	if q.Journal != nil && q.Journal.Arguments != nil {
		return withoutRouting(q.Journal.Arguments)
	}
	if argv != nil {
		return map[string]any{"argv": argv}
	}
	args := withoutRouting(q.Arguments)
	if tool != "shell_exec" {
		if q.Journal == nil {
			names := make([]string, 0, len(args))
			for name := range args {
				names = append(names, name)
			}
			slices.Sort(names)
			return map[string]any{"argument_names": names}
		}
		return args
	}
	delete(args, "command")
	delete(args, "cmd")
	if q.Cmd != "" {
		args["cmd"] = q.Cmd
	}
	if q.Cwd != "" {
		args["cwd"] = q.Cwd
	}
	delete(args, "env")
	env := make(map[string]string, len(q.Env))
	for name, value := range q.Env {
		if q.Journal == nil {
			value = "(not recorded)"
		} else if mark, secret := q.Journal.Secrets[name]; secret {
			value = mark
			if cmd, _ := args["cmd"].(string); strings.HasPrefix(name, "GPTADMIN_MARK_") {
				args["cmd"] = strings.ReplaceAll(cmd, "${"+name+"}", mark)
				continue
			}
		}
		env[name] = value
	}
	if len(env) > 0 {
		named := make(map[string]any, len(env))
		for name, value := range env {
			named[name] = value
		}
		args["env"] = named
	}
	return args
}

// withoutRouting copies args without the connection fields the Hub adds.
func withoutRouting(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for key, value := range args {
		if !strings.HasPrefix(key, "_connection_") && value != nil {
			out[key] = value
		}
	}
	return out
}

// journalEnd records how a call finished. The answer itself stays where the
// executor already keeps it (history), so it is never stored twice.
func (s *Server) journalEnd(out hub.TaskResult, cancelled bool) {
	if !s.calls.Enabled() || out.ID == "" {
		return
	}
	value := out.Portable
	if value == nil {
		value = out.Result
	}
	end := callOutcome(value, out.Error)
	end.ID, end.At = out.ID, time.Now().UnixMilli()
	if cancelled && end.Error == "" {
		end.Error = "cancelled"
	}
	if strings.Contains(end.Error, " ") { // a text, not a code
		if text, err := s.filterOutput(end.Error, out.ID); err != nil {
			end.Error = "failed"
		} else if safe, ok := text.(string); ok {
			end.Error = redact.Command(safe)
		}
	}
	s.calls.End(end)
}

func callOutcome(value, failure any) calljournal.Outcome {
	var end calljournal.Outcome
	if streamed, ok := value.(streamedResult); ok {
		value = streamed.Result
	}
	if result, ok := value.(shell.Result); ok {
		code := result.ReturnCode
		end.Code, end.MS, end.Error = &code, result.DurationMS, errorCode(result.Error)
		end.Out = max(result.StdoutBytes, int64(len(result.Stdout))) + max(result.StderrBytes, int64(len(result.Stderr)))
	} else if value != nil {
		var counted byteCounter
		_ = json.NewEncoder(&counted).Encode(value)
		end.Out = int64(counted)
		if fields, ok := value.(map[string]any); ok {
			if raw, ok := fields["returncode"]; ok {
				code := intAny(raw)
				end.Code, end.MS = &code, int64(intAny(fields["duration_ms"]))
				end.Out = 0
				for _, stream := range []string{"stdout", "stderr"} {
					text, _ := fields[stream].(string)
					end.Out += max(int64(intAny(fields[stream+"_bytes"])), int64(len(text)))
				}
			}
			if fields["error"] != nil {
				end.Error = errorCode(fields["error"])
			} else if fields["isError"] == true {
				end.Error = "tool_error"
			}
		}
	}
	if failure != nil {
		end.Error = errorCode(failure)
	}
	return end
}

type byteCounter int64

func (c *byteCounter) Write(p []byte) (int, error) { *c += byteCounter(len(p)); return len(p), nil }

// errorCode is a short reason: a code when there is one, else the first line.
func errorCode(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case map[string]any:
		if code, _ := x["code"].(string); code != "" {
			return code
		}
		v = x["message"]
	case map[string]string:
		if x["code"] != "" {
			return x["code"]
		}
		v = x["message"]
	}
	text, ok := v.(string)
	if !ok {
		return "failed"
	}
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	short, _ := calljournal.Trim(line, 200)
	return short.(string)
}

// journalDirect records a call that came to this executor without a Hub.
func (s *Server) journalDirect(tool string, args map[string]any) func(value, failure any) {
	if !s.calls.Enabled() {
		return func(any, any) {}
	}
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	id := "direct_" + hex.EncodeToString(raw[:])
	// A Hub masks the saved secrets of its own calls; here it is up to us.
	masked, err := s.filterOutput(withoutRouting(args), "")
	if err != nil {
		masked = map[string]any{"argument_names": slices.Sorted(maps.Keys(args))}
	}
	kept, cut := calljournal.Trim(masked, s.callRequestBytes())
	kept = redact.Arguments(kept)
	s.calls.Start(calljournal.Call{ID: id, At: time.Now().UnixMilli(), Scope: directScope, Tool: tool, Args: calljournal.EncodeArgs(kept), Cut: cut})
	return func(value, failure any) {
		end := callOutcome(value, failure)
		end.ID, end.At = id, time.Now().UnixMilli()
		s.calls.End(end)
	}
}

func directShellArguments(req shell.Request) map[string]any {
	raw, _ := json.Marshal(req)
	args := map[string]any{}
	_ = json.Unmarshal(raw, &args)
	maps.DeleteFunc(args, func(key string, _ any) bool {
		return key == "spill_dir" || key == "trace_id" || key == "traceparent"
	})
	return args
}

// answerCalls never runs on the queue loop: reading a slow disk must not keep
// this machine from taking the next command.
func (s *Server) answerCalls(ctx context.Context, q hub.QueueJob) {
	select {
	case s.callReaders <- struct{}{}:
		defer func() { <-s.callReaders }()
	case <-ctx.Done():
		return
	}
	page, err := s.readCalls(ctx, *q.History)
	if err != nil {
		page = hub.CallsPage{Problem: err.Error()}
	}
	if err := s.hub.PostCalls(ctx, s.cfg.Name, q.ID, page); err != nil {
		log.Printf("calls response: %v", err)
	}
}

var errCallsQuery = errors.New("invalid_query")
var errCallsCursor = errors.New("invalid_cursor")

func (s *Server) readCalls(ctx context.Context, h hub.HistoryQuery) (hub.CallsPage, error) {
	q := h.Calls
	if s.calls == nil {
		return hub.CallsPage{Off: true}, nil
	}
	if h.Scope == "" || q == nil {
		return hub.CallsPage{}, errCallsQuery
	}
	cursor, err := s.openCallsCursor(q.Cursor, h.Scope)
	if err != nil {
		return hub.CallsPage{}, err
	}
	flushCtx, cancel := context.WithTimeout(ctx, callsFlushBudget)
	s.calls.Flush(flushCtx)
	cancel()
	readCtx, cancel := context.WithTimeout(ctx, callsReadBudget)
	defer cancel()
	found, err := calljournal.Read(readCtx, s.calls.Dir(), calljournal.Query{Scope: h.Scope, IDs: q.IDs, Connection: q.Connection, Session: q.Session,
		Tool: q.Tool, Text: q.Text, Failed: q.Failed, Since: q.Since, Until: q.Until, Limit: q.Limit, Cursor: cursor})
	if err != nil {
		if os.IsPermission(err) {
			return hub.CallsPage{}, errors.New("journal_folder_not_readable")
		}
		return hub.CallsPage{}, errCallsQuery
	}
	page := hub.CallsPage{Next: s.sealCallsCursor(found.Next, h.Scope), Lost: found.Lost, Oldest: found.Oldest, Off: !s.calls.Enabled()}
	if h.Scope == "*" {
		page.Bytes, page.Limit = calljournal.Size(s.calls.Dir()), s.calls.Limit()
		if page.Limit <= 0 {
			page.Limit = calljournal.AutoLimit(s.calls.Dir())
		}
	}
	for _, entry := range found.Calls {
		row := hub.CallRow{Entry: entry, State: s.callState(entry)}
		if entry.End != nil && entry.End.Out > 0 {
			row.Answer = s.answerState(entry.ID)
		}
		row.Scope = ""
		if q.Preview > 0 && len(row.Args) > q.Preview {
			row.Args, row.Cut = previewArguments(row.Args, row.Cut, q.Preview)
		}
		page.Rows = append(page.Rows, row)
	}
	return page, nil
}

func previewArguments(raw json.RawMessage, cut, budget int) (json.RawMessage, int) {
	var args any
	if json.Unmarshal(raw, &args) != nil {
		return nil, cut + len(raw)
	}
	short, more := calljournal.Trim(args, budget)
	return calljournal.EncodeArgs(short), cut + more
}

// callState tells a running call from one whose end was never written, for
// example because the machine lost power.
func (s *Server) callState(entry calljournal.Entry) string {
	if entry.End != nil {
		if entry.End.Failed() {
			return "failed"
		}
		return "completed"
	}
	s.callbackMu.Lock()
	active := s.callbackCancels[entry.ID] != nil
	s.callbackMu.Unlock()
	if _, detached := s.detachedPending.Load(entry.ID); active || detached {
		return "running"
	}
	return "unknown"
}

// The cursor names files and can carry other callers' outcomes, so it leaves
// this machine only sealed, and only the same scope can use it again.
func (s *Server) sealCallsCursor(cursor, scope string) string {
	if cursor == "" {
		return ""
	}
	aead, err := s.handoffCipher()
	if err != nil {
		return ""
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(cursor), []byte("calls/"+scope)))
}

func (s *Server) openCallsCursor(sealed, scope string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	aead, err := s.handoffCipher()
	if err != nil {
		return "", errCallsCursor
	}
	raw, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil || len(raw) < aead.NonceSize() {
		return "", errCallsCursor
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte("calls/"+scope))
	if err != nil {
		return "", errCallsCursor
	}
	return string(plain), nil
}
