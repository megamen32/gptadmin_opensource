package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

// An answer is kept for a shorter time than the request, and the larger it is
// the shorter. Only its text goes: the receipt stays and says that the call
// finished, with its exit code and the size of the deleted answer, so nobody
// has to run a command again to learn whether it ran.
const (
	fullTermAnswerBytes = 64 << 10
	leastAnswerTerm     = time.Hour
	// Smaller answers take no more space than the receipt that replaces them.
	keptWholeBytes = 4 << 10
	answerDeleted  = "output_deleted"
)

// answerTerm is the full term up to 64 KB, then falls with the square root of
// the size: with 72 hours, 1 MB is kept 18 hours and 50 MB about 2.5 hours.
func answerTerm(full time.Duration, size int64) time.Duration {
	if size <= fullTermAnswerBytes {
		return full
	}
	term := time.Duration(float64(full) * math.Sqrt(fullTermAnswerBytes/float64(size)))
	return min(full, max(term, leastAnswerTerm))
}

// limitsKnown is false until the Hub has sent its limits: what the owner chose to
// keep longer must not go by the defaults.
func (s *Server) limitsKnown() bool { return s.cfg.HubURL == "" || s.storage.settled.Load() }

// pruneAnswer deletes the text of an answer older than its term and returns the
// bytes freed. A failure only leaves the answer for the next round.
func (s *Server) pruneAnswer(id string, entry fs.DirEntry, now time.Time, full time.Duration) int64 {
	if !s.limitsKnown() {
		return 0
	}
	info, err := entry.Info()
	if err != nil || !info.Mode().IsRegular() {
		return 0
	}
	age := now.Sub(info.ModTime())
	if age < min(leastAnswerTerm, full) {
		return 0
	}
	size := info.Size()
	if size <= keptWholeBytes || age < answerTerm(full, size) {
		return 0
	}
	freed, err := s.deleteAnswer(id)
	if err != nil {
		log.Printf("answer cleanup: %v", err)
	}
	return freed
}

// deleteAnswer replaces a stored answer by its receipt and returns the bytes
// freed. An answer the Hub has not taken yet is left.
func (s *Server) deleteAnswer(id string) (int64, error) {
	if _, err := os.Stat(filepath.Join(s.cfg.OutboxDir, id+".json")); !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	name := id + ".result"
	path := filepath.Join(s.historyDir(), name)
	before, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	var out hub.TaskResult
	if err := s.readHistoryFile(name, &out); err != nil {
		return 0, err
	}
	out.Result = receiptWithoutAnswer(out.Result, before.Size())
	if err := s.writeHistoryFile(name, out); err != nil {
		return 0, err
	}
	// The receipt keeps the age of the call: its own term runs from there.
	_ = os.Chtimes(path, before.ModTime(), before.ModTime())
	after, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return before.Size() - after.Size(), nil
}

// receiptWithoutAnswer keeps the short facts of a result and drops its text.
func receiptWithoutAnswer(result any, size int64) any {
	fields, ok := result.(map[string]any)
	if !ok {
		if result == nil {
			return nil
		}
		fields = map[string]any{}
	}
	if fields[answerDeleted] == true {
		return fields
	}
	kept := map[string]any{answerDeleted: true}
	for key, value := range fields {
		switch x := value.(type) {
		case bool, float64, json.Number:
			kept[key] = x
		case string:
			if len(x) <= 256 {
				kept[key] = x
			}
		}
	}
	for _, key := range []string{"stdout_path", "stderr_path", "stdout_base64"} {
		delete(kept, key)
	}
	if stdout, _ := kept["stdout_bytes"].(float64); stdout > 0 {
		size = int64(stdout)
		if stderr, _ := kept["stderr_bytes"].(float64); stderr > 0 {
			size += int64(stderr)
		}
	}
	note := fmt.Sprintf("[The output (%d bytes) was deleted after its storage time. The call finished, do not run it again to check.]", size)
	if _, shellResult := fields["returncode"]; shellResult {
		kept["stdout"], kept["stderr"] = note, ""
	} else {
		kept["content"] = []any{map[string]any{"type": "text", "text": note}}
	}
	return kept
}

// answerState tells whether the text of a finished call can still be read.
func (s *Server) answerState(id string) string {
	if s.cfg.OutboxDir == "" || !safeReceiptID(id) {
		return ""
	}
	info, err := os.Stat(filepath.Join(s.historyDir(), id+".result"))
	if errors.Is(err, os.ErrNotExist) {
		return "deleted"
	}
	if err != nil {
		return ""
	}
	if info.Size() <= keptWholeBytes {
		var out hub.TaskResult
		if s.readHistoryFile(id+".result", &out) == nil {
			if fields, ok := out.Result.(map[string]any); ok && fields[answerDeleted] == true {
				return "deleted"
			}
		}
	}
	return "kept"
}
