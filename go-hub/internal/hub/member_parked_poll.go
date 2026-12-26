package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"time"
)

// parkedPoll is one poll that a member holds at the coordinator for its own
// executor. Cancelling it could drop a command that the coordinator has just
// leased, so when local work arrives first the poll stays open and the
// executor's next request takes its answer.
type parkedPoll struct {
	cancel context.CancelFunc
	answer *httptest.ResponseRecorder // set under Server.mu once it is complete
}

// memberFairWait is how long local work yields to a writer that may have work.
const memberFairWait = 250 * time.Millisecond

// deliverParkedAnswer keeps every answer with work. An idle one is worth the
// executor's request only while it has nothing else to wait for.
func deliverParkedAnswer(carriesWork, localWork, waitsThere bool) bool {
	return carriesWork || waitsThere && !localWork
}

// pollCarriesWork is true for everything but a refusal and the plain idle answer.
func pollCarriesWork(code int, body []byte) bool {
	if code >= http.StatusInternalServerError {
		return false
	}
	var fields map[string]json.RawMessage
	if len(bytes.TrimSpace(body)) == 0 {
		return false
	}
	if json.Unmarshal(body, &fields) != nil {
		return true
	}
	delete(fields, "runtime_settings")
	return len(fields) > 0
}

// takeParkedPollLocked serves an answer that is already here. A command leased
// before this node was elected is still served; waitsThere is false then.
func (s *Server) takeParkedPollLocked(w http.ResponseWriter, name string, waitsThere bool) bool {
	parked := s.memberParkedPolls[name]
	if parked == nil || parked.answer == nil {
		return false
	}
	delete(s.memberParkedPolls, name)
	answer := parked.answer
	if !deliverParkedAnswer(pollCarriesWork(answer.Code, answer.Body.Bytes()), len(s.shellQueues[name]) > 0, waitsThere) {
		// The coordinator had its turn.
		delete(s.memberPollRemoteNext, name)
		return false
	}
	for key, values := range answer.Header() {
		w.Header()[key] = values
	}
	w.WriteHeader(answer.Code)
	_, _ = w.Write(answer.Body.Bytes())
	return true
}

// parkPollLocked opens the poll unless one is already open.
func (s *Server) parkPollLocked(r *http.Request, name, origin string, seconds int) {
	if s.memberParkedPolls[name] != nil || s.taskRuntimeClosed {
		return
	}
	// The poll outlives this request. The margin covers a coordinator that
	// needs its disk to lease the command it is about to return.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Duration(seconds)*time.Second+s.cfg.DefaultTimeout+10*time.Second)
	remote := r.Clone(ctx)
	query := remote.URL.Query()
	query.Set("timeout", strconv.Itoa(seconds))
	remote.URL.RawQuery = query.Encode()
	parked := &parkedPoll{cancel: cancel}
	if s.memberParkedPolls == nil {
		s.memberParkedPolls = map[string]*parkedPoll{}
	}
	s.memberParkedPolls[name] = parked
	go func() {
		defer cancel()
		answer := httptest.NewRecorder()
		defer func() {
			if failure := recover(); failure != nil {
				if failure != http.ErrAbortHandler {
					log.Printf("member poll at the coordinator failed: %v", failure)
				}
				answer = httptest.NewRecorder()
				writeJSON(answer, http.StatusBadGateway, map[string]any{"detail": "quorum delivery was not confirmed", "outcome": "unknown"})
			}
			s.mu.Lock()
			parked.answer = answer
			s.cond.Broadcast()
			s.mu.Unlock()
		}()
		s.proxyMemberRequest(answer, remote, origin, true)
	}()
}

func (s *Server) cancelParkedPollsLocked() {
	for _, parked := range s.memberParkedPolls {
		parked.cancel()
	}
}
