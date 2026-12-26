package hub

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Calls live only on the machine that ran them (ADR 0005). The Hub asks every
// machine the caller may use, merges the answers for one page and keeps
// nothing. A machine that does not answer is named, never silently left out.

const (
	callsPageMax     = 100
	callsMachineMax  = 200 // rows one machine may be asked for
	callsReadTimeout = 9 * time.Second
	callsFanOut      = 8
)

type callRow struct {
	ID         string          `json:"id"`
	At         int64           `json:"t"`
	Connection string          `json:"conn"`
	Name       string          `json:"conn_name"`
	Client     string          `json:"client"`
	Session    string          `json:"session"`
	Account    string          `json:"account"`
	Tool       string          `json:"tool"`
	Args       json.RawMessage `json:"args"`
	Cut        int             `json:"cut"`
	State      string          `json:"state"`
	Answer     string          `json:"answer"`
	Outcome    *struct {
		At    int64  `json:"t"`
		Code  *int   `json:"code"`
		Error string `json:"err"`
		MS    int64  `json:"ms"`
		Out   int64  `json:"out"`
	} `json:"outcome"`
	machine string
}

type callsPage struct {
	Rows    []callRow `json:"rows"`
	Next    string    `json:"next"`
	Lost    int64     `json:"lost"`
	Oldest  int64     `json:"oldest"`
	Off     bool      `json:"off"`
	Bytes   int64     `json:"bytes"`
	Limit   int64     `json:"limit"`
	Problem string    `json:"problem"`
}

type callsQuery struct {
	IDs        []string `json:"ids,omitempty"`
	Connection string   `json:"connection,omitempty"`
	Session    string   `json:"session,omitempty"`
	Tool       string   `json:"tool,omitempty"`
	Text       string   `json:"text,omitempty"`
	Failed     bool     `json:"failed,omitempty"`
	Since      int64    `json:"since,omitempty"`
	Until      int64    `json:"until,omitempty"`
	Limit      int      `json:"limit"`
	Cursor     string   `json:"cursor,omitempty"`
	Preview    int      `json:"preview,omitempty"`
}

// callsPlace is where the next page starts on one machine: its own cursor and
// how many rows after it were already shown. Until is the newest row of its first
// page by its own clock: calls started later must not shift the count.
type callsPlace struct {
	Until  int64  `json:"u,omitempty"`
	Cursor string `json:"c,omitempty"`
	Skip   int    `json:"s,omitempty"`
}

type callsCursor struct {
	Machines map[string]callsPlace `json:"m"`
}

func decodeCallsCursor(encoded string) (callsCursor, error) {
	var c callsCursor
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || json.Unmarshal(raw, &c) != nil || len(c.Machines) == 0 {
		return c, errors.New("invalid calls cursor: repeat the first request without cursor")
	}
	for _, place := range c.Machines {
		if place.Skip < 0 || place.Skip >= callsMachineMax {
			return c, errors.New("invalid calls cursor: repeat the first request without cursor")
		}
	}
	return c, nil
}

func (c callsCursor) encode() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// machineCalls is one machine's answer. Problem is empty when it answered.
type machineCalls struct {
	Machine string
	Place   callsPlace
	Page    callsPage
	Problem string
}

// mergeCalls picks the newest rows of all machines and says where each machine
// continues. A row is shown only when no machine can still have a newer one, so
// pages never go back in time.
func mergeCalls(answers []machineCalls, limit int) ([]callRow, callsCursor) {
	horizon := int64(0)
	var rows []callRow
	for _, a := range answers {
		if a.Problem != "" {
			continue
		}
		fresh := a.Page.Rows[min(a.Place.Skip, len(a.Page.Rows)):]
		if a.Page.Next != "" {
			reached := a.Page.Oldest
			if len(fresh) > 0 {
				reached = fresh[len(fresh)-1].At
			}
			if reached == 0 {
				reached = math.MaxInt64 // it has not looked at anything yet
			}
			horizon = max(horizon, reached)
		}
		for _, row := range fresh {
			row.machine = a.Machine
			rows = append(rows, row)
		}
	}
	slices.SortStableFunc(rows, func(a, b callRow) int {
		switch {
		case a.At != b.At:
			return int(max(-1, min(1, b.At-a.At)))
		default:
			return strings.Compare(a.machine, b.machine)
		}
	})
	shown := map[string]int{}
	page := rows[:0:0]
	for _, row := range rows {
		if len(page) == limit || row.At < horizon {
			break
		}
		page = append(page, row)
		shown[row.machine]++
	}
	next := callsCursor{Machines: map[string]callsPlace{}}
	for _, a := range answers {
		if a.Problem != "" {
			continue
		}
		until := a.Place.Until
		if until == 0 && len(a.Page.Rows) > 0 {
			until = a.Page.Rows[0].At
		}
		used := a.Place.Skip + shown[a.Machine]
		switch {
		case used < len(a.Page.Rows):
			next.Machines[a.Machine] = callsPlace{Until: until, Cursor: a.Place.Cursor, Skip: used}
		case a.Page.Next != "":
			next.Machines[a.Machine] = callsPlace{Until: until, Cursor: a.Page.Next}
		}
	}
	return page, next
}

// historyReadScope is whose records this request may read: "*" for the owner,
// one connection for everybody else, "" for nobody.
func (s *Server) historyReadScope(r *http.Request) string {
	scope := historyScope(taskCallerFromRequest(r))
	adminPage := scope == "" && strings.HasPrefix(r.URL.Path, "/admin/api/") && cookieAdminSessionPresent(r, s)
	if _, bound := AccessProfileFromRequest(r); !bound && (adminPage || s.requestHasAdminRole(r) || s.cfg.CtlToken != "" && tokenMatches(r, s.cfg.CtlToken)) {
		return "*"
	}
	return scope
}

const (
	callsOffline     = "offline"
	callsUnsupported = "needs_update"
	callsNoAnswer    = "no_answer"
)

func (s *Server) requestCalls(r *http.Request, name, scope string, query callsQuery) (callsPage, string) {
	offer := map[string]any{"id": newID(), "tool_name": "__gptadmin_task_history", "history_query": map[string]any{"Scope": scope, "Limit": 1, "Calls": query}}
	read := &historyRead{name: name, offer: offer, calls: make(chan callsReply, 1)}
	id := offer["id"].(string)
	s.mu.Lock()
	if s.historyReads == nil {
		s.historyReads = make(map[string]*historyRead)
	}
	s.historyReads[id] = read
	s.cond.Broadcast()
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.historyReads, id)
		s.mu.Unlock()
	}()
	timer := time.NewTimer(callsReadTimeout)
	defer timer.Stop()
	select {
	case reply := <-read.calls:
		if reply.Problem == "" {
			reply.Problem = reply.Page.Problem
		}
		return reply.Page, reply.Problem
	case <-r.Context().Done():
	case <-timer.C:
	}
	return callsPage{}, callsNoAnswer
}

type callsReply struct {
	Page    callsPage
	Problem string
}

// machineOffline tells whether a machine stopped polling, so that a page does
// not wait for one that is switched off.
func (s *Server) machineOffline(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.agents["shell:"+name]
	return a == nil || nowFloat()-a.LastSeen > float64(s.hubSettingIntLocked("mcp_offline_after_seconds"))
}

type callsResult struct {
	Rows     []callRow
	Next     string
	Machines []machineCalls
}

func (s *Server) readCalls(r *http.Request, machine string, query callsQuery, encodedCursor string) (callsResult, error) {
	scope := s.historyReadScope(r)
	if scope == "" {
		return callsResult{}, errors.New("no call owner is bound to this principal")
	}
	limit := query.Limit
	var place callsCursor
	if encodedCursor != "" {
		var err error
		if place, err = decodeCallsCursor(encodedCursor); err != nil {
			return callsResult{}, err
		}
	}
	names := s.historySources(r, "")
	if machine != "" {
		names = slices.DeleteFunc(names, func(name string) bool { return name != machine })
		if len(names) == 0 {
			return callsResult{}, errors.New("unknown machine; use discover to list them")
		}
	}
	if encodedCursor != "" {
		names = slices.DeleteFunc(names, func(name string) bool { _, more := place.Machines[name]; return !more })
	}
	// The executors' own requests need this admission to answer.
	releaseAuthAdmission(r)
	answers := make([]machineCalls, len(names))
	var wg sync.WaitGroup
	slots := make(chan struct{}, callsFanOut)
	for i, name := range names {
		answers[i] = machineCalls{Machine: name, Place: place.Machines[name]}
		if s.machineOffline(name) {
			answers[i].Problem = callsOffline
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			q := query
			q.Cursor = answers[i].Place.Cursor
			if answers[i].Place.Until > 0 {
				q.Until = answers[i].Place.Until
			}
			q.Limit = min(callsMachineMax, limit+answers[i].Place.Skip)
			answers[i].Page, answers[i].Problem = s.requestCalls(r, name, scope, q)
		}()
	}
	wg.Wait()
	rows, next := mergeCalls(answers, limit)
	result := callsResult{Rows: rows, Machines: answers}
	if len(next.Machines) > 0 {
		result.Next = next.encode()
	}
	return result, nil
}
