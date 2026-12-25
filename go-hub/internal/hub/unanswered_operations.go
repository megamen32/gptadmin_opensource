package hub

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The rule for a command that carries no number of its own: the same command
// from the same chat of one connection is a repeat only while the client has not
// received the answer to the first one. The repeat gets the first one's key, so the
// executor returns the first result instead of a second run. Once the first one
// is answered, or while both wait at once, equal commands are separate. A command
// started too long ago is never a repeat: the executor may have forgotten its key.
//
// An answer written to the socket and lost behind it cannot be seen here.
const (
	// unansweredWindow is how long after a lost connection a repeat still counts.
	unansweredWindow = 5 * time.Minute
	// unansweredLimit bounds the notes in memory and on disk, waiting and lost
	// together. Past it a command runs as usual, but its repeat is not recognized.
	unansweredLimit = 4096
	// operationNumberMaxAge stays below the executor's replay window, which counts
	// from the end of a command: an older key could start its command again.
	operationNumberMaxAge = 10 * time.Minute
)

// repeatedCallNote says whose answer this is and how to get a second run. A
// person may repeat a command on purpose before the first answer arrives.
func repeatedCallNote(status string) string {
	switch status {
	case "completed":
		return "This is the result of the earlier identical call, whose answer never reached the client. The command did not run again. Call once more to run it again."
	case "running":
		return "This is the earlier identical call, still running; its answer never reached the client. No second run was started. Call once more to start another."
	}
	return "This is the outcome of the earlier identical call, whose answer never reached the client. The command was not started again. Check its effect, then call once more to run it again."
}

var errOperationNumberTooOld = errors.New("operation_too_old: this operationID was issued more than 10 minutes ago, so its first run can no longer be recognized. Nothing was started now; check the effect, then send a new operationID")

type operationRequestKey struct{}

// operationRequest collects the commands of one client request.
type operationRequest struct {
	number string // the client's own number for the whole request

	mu   sync.Mutex
	seen map[string]int
	open []unansweredOperation
	left bool // the client is gone, though the handler may still run
}

type unansweredOperation struct {
	Match   string `json:"match"`
	Key     string `json:"key"`
	Started int64  `json:"started"`

	lost time.Time
	file string
}

// unansweredOperations remembers commands whose client left before the answer.
// The notes hold hashes and random keys, never a command.
type unansweredOperations struct {
	mu    sync.Mutex
	dir   string
	kept  int // notes of waiting and lost commands
	lost  map[string][]unansweredOperation
	clock func() time.Time
}

func newUnansweredOperations(configDir string) *unansweredOperations {
	u := &unansweredOperations{lost: map[string][]unansweredOperation{}, clock: time.Now}
	if configDir != "" {
		u.dir = filepath.Join(configDir, "unanswered-operations")
		u.load()
	}
	return u
}

// load treats every note as lost: its connection ended with the previous Hub.
func (u *unansweredOperations) load() {
	items, err := os.ReadDir(u.dir)
	if err != nil {
		return
	}
	now := u.clock()
	for _, item := range items {
		path := filepath.Join(u.dir, item.Name())
		raw, err := os.ReadFile(path)
		var op unansweredOperation
		if err != nil || json.Unmarshal(raw, &op) != nil || op.Match == "" || op.Key == "" ||
			now.Sub(time.Unix(op.Started, 0)) > operationNumberMaxAge || u.kept >= unansweredLimit {
			_ = os.Remove(path)
			continue
		}
		op.lost, op.file = now, path
		u.kept++
		u.lost[op.Match] = append(u.lost[op.Match], op)
	}
}

func unansweredExpired(op unansweredOperation, now time.Time) bool {
	return now.Sub(op.lost) > unansweredWindow || now.Sub(time.Unix(op.Started, 0)) > operationNumberMaxAge
}

// begin returns the key for a command without a number, and whether it repeats
// one whose answer was lost.
func (u *unansweredOperations) begin(request *operationRequest, match string) (string, bool) {
	u.mu.Lock()
	now := u.clock()
	u.pruneLocked(now)
	op, repeated := unansweredOperation{Match: match, Key: newID(), Started: now.Unix()}, false
	for waiting := u.lost[match]; len(waiting) > 0; waiting = u.lost[match] {
		first := waiting[0]
		if u.lost[match] = waiting[1:]; len(waiting) == 1 {
			delete(u.lost, match)
		}
		u.kept--
		// Another Hub process may have answered it meanwhile and removed the note.
		if first.file != "" && os.Remove(first.file) != nil {
			continue
		}
		op.Key, op.Started, repeated = first.Key, first.Started, true
		break
	}
	keep := request != nil && u.kept < unansweredLimit
	if keep {
		u.kept++
	}
	u.mu.Unlock()
	if !keep {
		return op.Key, repeated
	}
	op.file = u.write(op)
	request.mu.Lock()
	request.open = append(request.open, op)
	left := request.left
	request.mu.Unlock()
	if left {
		u.settle(request, false)
	}
	return op.Key, repeated
}

// write needs no fsync: the note must outlive this process, not a power loss.
func (u *unansweredOperations) write(op unansweredOperation) string {
	if u.dir == "" {
		return ""
	}
	raw, err := json.Marshal(op)
	if err != nil {
		return ""
	}
	path := filepath.Join(u.dir, newID())
	err = os.WriteFile(path, raw, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		if err = os.MkdirAll(u.dir, 0o700); err == nil {
			err = os.WriteFile(path, raw, 0o600)
		}
	}
	if err != nil {
		log.Printf("cannot note an unanswered operation: %v", err)
		_ = os.Remove(path)
		return ""
	}
	return path
}

// settle ends one client request, or its connection. Answered commands are
// forgotten at once.
func (u *unansweredOperations) settle(request *operationRequest, answered bool) {
	request.mu.Lock()
	open := request.open
	request.open = nil
	request.left = request.left || !answered
	request.mu.Unlock()
	if len(open) == 0 {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.clock()
	for _, op := range open {
		if answered {
			u.kept--
			if op.file != "" {
				_ = os.Remove(op.file)
			}
			continue
		}
		op.lost = now
		u.lost[op.Match] = append(u.lost[op.Match], op)
	}
	u.pruneLocked(now)
}

func (u *unansweredOperations) pruneLocked(now time.Time) {
	for match, waiting := range u.lost {
		kept := waiting[:0]
		for _, op := range waiting {
			if !unansweredExpired(op, now) {
				kept = append(kept, op)
				continue
			}
			u.kept--
			if op.file != "" {
				_ = os.Remove(op.file)
			}
		}
		if u.lost[match] = kept; len(kept) == 0 {
			delete(u.lost, match)
		}
	}
}

// trackAnswers marks a request answered when its handler returns while the
// client is still there. The server cancels the context of a client that left,
// and a repeat may arrive before the first handler returns.
func (s *Server) trackAnswers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, answered := &operationRequest{}, false
		stop := context.AfterFunc(r.Context(), func() { s.unanswered.settle(request, false) })
		defer func() {
			stop()
			s.unanswered.settle(request, answered)
		}()
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), operationRequestKey{}, request)))
		answered = r.Context().Err() == nil
	})
}

func operationMatch(r *http.Request, target, tool string, args map[string]any) (string, error) {
	claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	caller := []string{firstString(claims, "sub"), firstString(claims, "client_id"), firstString(claims, "connection_id", "jti")}
	if strings.Join(caller, "") == "" {
		caller = []string{r.Header.Get("Authorization")}
	}
	raw, err := json.Marshal([]any{"unnumbered-v1", caller, target, tool, args})
	return sha256Hex(raw), err
}

// keyForOperation issues the number of a command that came without one.
func (s *Server) keyForOperation(r *http.Request, target, tool string, args map[string]any) (key string, fromClient, repeated bool) {
	request, _ := r.Context().Value(operationRequestKey{}).(*operationRequest)
	match, err := operationMatch(r, target, tool, args)
	if err != nil {
		return newID(), false, false
	}
	if numbered := request.numberedKey(match); numbered != "" {
		return numbered, true, false
	}
	// Chats of one client share a connection; a client that names none is one chat.
	if chat := callerChatFromRequest(r); chat.Session != "" {
		match += " " + chat.Client + " " + chat.Session
	}
	key, repeated = s.unanswered.begin(request, match)
	return key, false, repeated
}

// numberedKey derives the key of one command inside a numbered request. Equal
// commands of one script are told apart by their order.
func (request *operationRequest) numberedKey(match string) string {
	if request == nil {
		return ""
	}
	request.mu.Lock()
	defer request.mu.Unlock()
	if request.number == "" {
		return ""
	}
	if request.seen == nil {
		request.seen = map[string]int{}
	}
	request.seen[match]++
	raw, _ := json.Marshal([]string{"numbered-v1", request.number, match, strconv.Itoa(request.seen[match])})
	return sha256Hex(raw)
}

// acceptOperationNumber takes the client's number for a whole request, such as
// an exec script. It costs the model nothing: the harness sends it in _meta.
func (s *Server) acceptOperationNumber(r *http.Request, meta map[string]any) error {
	if _, supplied := meta["com.gptadmin/operationID"]; !supplied {
		return nil
	}
	claims, _ := r.Context().Value(authClaimsContextKey{}).(map[string]any)
	number, err := nativeOperationKey(meta, claims)
	if err != nil {
		return err
	}
	if operationNumberTooOld(number, time.Now()) {
		return errOperationNumberTooOld
	}
	if request, _ := r.Context().Value(operationRequestKey{}).(*operationRequest); request != nil {
		request.mu.Lock()
		request.number = number
		request.mu.Unlock()
	}
	return nil
}

// operationNumberTooOld reads the time a UUIDv7 carries. Any other form has no
// age and keeps the plain replay window.
func operationNumberTooOld(number string, now time.Time) bool {
	raw := strings.ReplaceAll(number, "-", "")
	if len(number) != 36 || len(raw) != 32 || raw[12] != '7' {
		return false
	}
	if _, err := hex.DecodeString(raw); err != nil {
		return false
	}
	issued, err := strconv.ParseInt(raw[:12], 16, 64)
	return err == nil && now.Sub(time.UnixMilli(issued)) > operationNumberMaxAge
}

// noteRepeatedCall tells the caller why the command did not run again. The note
// goes beside the command's own output if there is one: every client and script
// reads that place.
func noteRepeatedCall(response map[string]any) {
	status, level := firstString(response, "status"), response
	for _, key := range []string{"response", "structuredContent", "result"} {
		inner, ok := level[key].(map[string]any)
		if !ok {
			continue
		}
		// The stored receipt may share these maps, so change only copies.
		inner = cloneMap(inner)
		level[key] = inner
		level = inner
	}
	level["repeated_call"] = repeatedCallNote(status)
}
