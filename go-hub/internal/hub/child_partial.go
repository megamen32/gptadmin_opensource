package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync"

	"github.com/megamen32/gptadmin/go-shellmcp/partialwire"
)

// Partial answers of a running call. The executor reports what a child server
// has sent so far; the client that waits gets it as notifications/progress if
// it asked for them, and everyone else reads it in the status of the call.
// Nothing here is stored on disk: the final answer holds every part again.

const (
	partialTextShown = 4 << 10 // what one look at a running call repeats
	partialJobsBytes = 8 << 20 // all running calls together
	partialSeam      = 512     // text kept to notice a secret cut in two
)

type jobPartial struct {
	batch    partialwire.Batch
	next     int // number of the part that comes next
	seam     string
	withheld bool
	touched  uint64
}

type partialTable struct {
	mu    sync.Mutex
	jobs  map[string]*jobPartial
	size  int
	clock uint64
}

// add keeps new parts of a job. clean removes secrets from any value.
func (t *partialTable) add(job string, incoming partialwire.Batch, limit int, clean func(any) any) {
	if limit <= 0 {
		limit = 64 << 10
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := t.jobs[job]
	if entry == nil {
		if t.jobs == nil {
			t.jobs = map[string]*jobPartial{}
		}
		entry = &jobPartial{}
		t.jobs[job] = entry
	}
	t.clock++
	entry.touched = t.clock
	before := entry.batch.Size()
	entry.batch.Dropped += incoming.Dropped
	for _, part := range incoming.Parts {
		if entry.withheld = entry.withheld || splitSecret(entry.seam, part.Message, clean); entry.withheld {
			break
		}
		entry.seam = part.Message
		if at := len(entry.seam) - partialSeam; at > 0 {
			entry.seam = entry.seam[at:]
		}
		part.Message, _ = clean(part.Message).(string)
		if part.Meta != nil {
			part.Meta, _ = clean(publicPartMeta(part.Meta)).(map[string]any)
		}
		entry.batch.Add(part, limit)
		entry.next++
	}
	t.size += entry.batch.Size() - before
	for t.size > partialJobsBytes && len(t.jobs) > 1 {
		oldest := ""
		for id, other := range t.jobs {
			if oldest == "" || other.touched < t.jobs[oldest].touched {
				oldest = id
			}
		}
		t.forgetLocked(oldest)
	}
}

// splitSecret reports a secret that neither part holds alone. The rest of such
// a stream is not shown; the final answer is cleaned as a whole.
func splitSecret(seam, text string, clean func(any) any) bool {
	joined := seam + text
	return seam != "" && text != "" && !reflect.DeepEqual(clean(joined), any(joined)) &&
		reflect.DeepEqual(clean(seam), any(seam)) && reflect.DeepEqual(clean(text), any(text))
}

// publicPartMeta drops the fields that only this Hub and the protocol may set.
func publicPartMeta(meta map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range meta {
		if !strings.Contains(key, "gptadmin/") && !strings.HasPrefix(key, "io.modelcontextprotocol/") && key != "progressToken" {
			out[key] = value
		}
	}
	return out
}

// after returns the parts that a reader at this cursor has not seen.
func (t *partialTable) after(job string, cursor int) ([]partialwire.Part, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := t.jobs[job]
	if entry == nil || entry.next <= cursor {
		return nil, cursor
	}
	from := max(0, len(entry.batch.Parts)-(entry.next-cursor))
	return append([]partialwire.Part(nil), entry.batch.Parts[from:]...), entry.next
}

func (t *partialTable) text(job string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if entry := t.jobs[job]; entry != nil {
		return entry.batch.Text(partialTextShown)
	}
	return ""
}

func (t *partialTable) forget(job string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.forgetLocked(job)
}

func (t *partialTable) forgetLocked(job string) {
	if entry := t.jobs[job]; entry != nil {
		t.size -= entry.batch.Size()
		delete(t.jobs, job)
	}
}

type progressStreamKey struct{}

// progressStream answers one tools/call. It stays an ordinary JSON response
// until the first partial answer and turns into an event stream with it.
type progressStream struct {
	http.ResponseWriter
	mu       sync.Mutex
	token    any
	last     float64
	streams  bool
	answered bool
	closed   bool
}

// withProgressStream prepares it for a client that sent a progressToken and
// reads event streams. The caller closes the stream when it has answered.
func withProgressStream(w http.ResponseWriter, r *http.Request, body map[string]any) (http.ResponseWriter, *http.Request, func()) {
	token := mapValue(mapValue(body["params"])["_meta"])["progressToken"]
	switch token.(type) {
	case string, float64, json.Number:
	default:
		return w, r, func() {}
	}
	if firstString(body, "method") != "tools/call" || body["id"] == nil || !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		return w, r, func() {}
	}
	stream := &progressStream{ResponseWriter: w, token: token}
	return stream, r.WithContext(context.WithValue(r.Context(), progressStreamKey{}, stream)), stream.close
}

func (p *progressStream) Unwrap() http.ResponseWriter { return p.ResponseWriter }

func (p *progressStream) WriteHeader(status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.streams {
		p.answered = true
		p.ResponseWriter.WriteHeader(status)
	}
}

func (p *progressStream) Write(data []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.streams {
		p.answered = true
		return p.ResponseWriter.Write(data)
	}
	if !p.answered {
		p.answered = true
		if _, err := p.ResponseWriter.Write([]byte("event: message\ndata: ")); err != nil {
			return 0, err
		}
	}
	// A line break inside JSON is only layout, but it would end the event.
	if _, err := p.ResponseWriter.Write(bytes.ReplaceAll(data, []byte("\n"), nil)); err != nil {
		return 0, err
	}
	return len(data), nil
}

func (p *progressStream) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.streams && p.answered && !p.closed {
		_, _ = p.ResponseWriter.Write([]byte("\n\n"))
	}
	p.closed = true
}

// send passes parts on under the client's own token. Its numbers must grow,
// also when one script runs several calls.
func (p *progressStream) send(parts []partialwire.Part) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.answered {
		return
	}
	if !p.streams {
		p.streams = true
		header := p.Header()
		header.Set("Content-Type", "text/event-stream")
		header.Set("Cache-Control", "no-store")
		header.Set("X-Accel-Buffering", "no")
		header.Del("Content-Length")
		p.ResponseWriter.WriteHeader(http.StatusOK)
	}
	for _, part := range parts {
		params := map[string]any{"progressToken": p.token, "progress": part.Progress}
		if part.Progress <= p.last {
			params["progress"] = p.last + 1
		} else if part.Total >= part.Progress {
			params["total"] = part.Total
		}
		p.last, _ = params["progress"].(float64)
		if part.Message != "" {
			params["message"] = part.Message
		}
		if len(part.Meta) > 0 {
			params["_meta"] = part.Meta
		}
		data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/progress", "params": params})
		if err != nil {
			continue
		}
		_, _ = p.ResponseWriter.Write(append(append([]byte("event: message\ndata: "), data...), "\n\n"...))
	}
	_ = http.NewResponseController(p.ResponseWriter).Flush()
}

// forwardPartial shows the waiting client what came since the cursor.
func (s *Server) forwardPartial(r *http.Request, job string, cursor int) int {
	if r == nil {
		return cursor
	}
	stream, _ := r.Context().Value(progressStreamKey{}).(*progressStream)
	if stream == nil {
		return cursor
	}
	parts, next := s.partials.after(job, cursor)
	for i := range parts {
		shown := mapValue(s.maskOutput(r, map[string]any{"message": parts[i].Message, "_meta": parts[i].Meta}, false))
		parts[i].Message, parts[i].Meta = firstString(shown, "message"), mapValue(shown["_meta"])
	}
	if len(parts) > 0 {
		stream.send(parts)
	}
	return next
}

// withPartialText adds what a running call has answered so far to its receipt.
func (s *Server) withPartialText(receipt map[string]any, job string) map[string]any {
	if text := s.partials.text(job); text != "" {
		receipt["partial"] = text
	}
	return receipt
}

func (s *Server) shellJobView(job *shellJob) map[string]any {
	view := shellJobResponse(job)
	if job.Status == "running" {
		return s.withPartialText(view, job.ID)
	}
	return view
}

// keepPartialLocked takes a report of the executor that runs this job.
func (s *Server) keepPartialLocked(w http.ResponseWriter, job *shellJob, batch partialwire.Batch, ack map[string]any) {
	if job.Status != "running" {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "the call is not running"})
		return
	}
	secrets, err := s.originalReceiptSecrets(job)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "original redaction key unavailable"})
		return
	}
	s.partials.add(job.ID, batch, s.cfg.PartialBytes, func(value any) any {
		return redactSecretValues(s.maskOutput(nil, value, true), secrets)
	})
	s.cond.Broadcast()
	writeJSON(w, http.StatusOK, ack)
}
