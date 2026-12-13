package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
)

var errOutputUnavailable = errors.New("secret masking unavailable; output withheld")
var receiptAlias = regexp.MustCompile(`gptmask_[a-f0-9]{64}`)

type outputPattern struct{ value, replacement string }

// Decide at dispatch, including jobs with no attached secret. Do not send
// references, values or a membership oracle to the polling executor.
func (s *Server) protectShellOutput(job *shellJob) bool {
	if job.ToolName != "" && job.ToolName != "shell_exec" {
		return false
	}
	// An initially empty vault can gain a secret while a command is running.
	return len(job.SecretValues) > 0 || s.secretStore != nil || s.secretStoreErr != nil
}

type outputMask struct {
	patterns map[byte][]outputPattern
	visible  map[string]string
	internal bool
}

// Match inside the store, without Resolve (which consumes single-use records).
// Receipts carry an opaque digest of a random reference, never a value digest.
// Recheck the existing secret_status policy outside the store lock on every read.
func (s *Server) outputMask(r *http.Request, internal bool) (*outputMask, error) {
	canInspect := r != nil && !internal && authorizeFacadeCall(r, "secret_status", nil) == nil
	m, err := s.buildOutputMask(canInspect, internal, false, nil)
	if err != nil {
		return nil, err
	}
	for alias, ref := range m.visible {
		status := mapValue(s.secretToolForRequest(r, "secret_status", map[string]any{"secret_ref": ref}))
		if status["status"] != "ready" || status["secret_ref"] != ref {
			delete(m.visible, alias)
		}
	}
	return m, nil
}

func (s *Server) buildOutputMask(canInspect, internal, logOnly bool, attached []string) (*outputMask, error) {
	if s.secretStoreErr != nil {
		return nil, errOutputUnavailable
	}
	m := &outputMask{internal: internal, patterns: map[byte][]outputPattern{}}
	store := s.secretStore
	if store == nil && len(attached) == 0 {
		return m, nil
	}
	if store == nil {
		return nil, errOutputUnavailable
	}
	if logOnly {
		if !store.mu.TryLock() {
			return nil, errOutputUnavailable
		}
	} else {
		store.mu.Lock()
	}
	defer store.mu.Unlock()
	total, count := 0, 0
	add := func(value, replacement string) error {
		for _, v := range outputVariants(value) {
			total += len(v)
			count++
			if total > 4<<20 || count > 8192 {
				return errOutputUnavailable
			}
			m.patterns[v[0]] = append(m.patterns[v[0]], outputPattern{v, replacement})
		}
		return nil
	}
	// Resolve retires single-use records before execution. Retain the job's
	// existing dictionary for capture only; a retired ID is no longer visible.
	for _, value := range attached {
		if value != "" {
			if err := add(value, "<redacted:secret:hidden>"); err != nil {
				return nil, err
			}
		}
	}
	for ref, entry := range store.requests {
		if entry.Status != "ready" {
			continue
		}
		value, err := store.decryptRecord(ref)
		if err != nil || value == "" || len(value) > secretIngressMaxBodyBytes {
			return nil, errOutputUnavailable
		}
		alias := "gptmask_" + sha256Hex([]byte(ref))
		id := "hidden"
		if internal || canInspect {
			id = alias
		}
		if canInspect {
			if m.visible == nil {
				m.visible = map[string]string{}
			}
			m.visible[alias] = ref
		}
		replacement := "<redacted:secret:" + id + ">"
		if err := add(value, replacement); err != nil {
			return nil, err
		}
	}
	for _, group := range m.patterns {
		sort.Slice(group, func(i, j int) bool {
			a, b := group[i], group[j]
			if len(a.value) != len(b.value) {
				return len(a.value) > len(b.value)
			}
			return a.replacement < b.replacement
		})
	}
	return m, nil
}

// Cover JSON printed by commands and the extra quoting in MCP text content.
func outputVariants(value string) []string {
	variants := []string{value}
	for _, html := range []bool{false, true} {
		v := value
		for range 2 {
			var b bytes.Buffer
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(html)
			_ = enc.Encode(v)
			escaped := b.String()[1 : b.Len()-2]
			if escaped == v {
				break
			}
			v = escaped
			if !slices.Contains(variants, v) {
				variants = append(variants, v)
			}
		}
	}
	return variants
}

// Only consume a prefix whose replacement can no longer change with the next write.
func (m *outputMask) chunk(input string, final bool) (string, int) {
	var b strings.Builder
	start := 0
scan:
	for pos := 0; pos < len(input); {
		for _, p := range m.patterns[input[pos]] {
			if !final && len(input)-pos < len(p.value) && strings.HasPrefix(p.value, input[pos:]) {
				b.WriteString(input[start:pos])
				return b.String(), pos
			}
			if strings.HasPrefix(input[pos:], p.value) {
				b.WriteString(input[start:pos])
				b.WriteString(p.replacement)
				pos += len(p.value)
				start = pos
				if b.Len() > 8<<20 {
					return "[output withheld: masking limit]", len(input)
				}
				continue scan
			}
		}
		pos++
	}
	if start == 0 {
		return input, len(input)
	}
	b.WriteString(input[start:])
	return b.String(), len(input)
}

func (m *outputMask) text(v string) string {
	out, _ := m.chunk(v, true)
	if !m.internal && strings.Contains(out, "gptmask_") {
		out = receiptAlias.ReplaceAllStringFunc(out, func(a string) string {
			if id := m.visible[a]; id != "" {
				return id
			}
			return "hidden"
		})
	}
	return out
}

func (m *outputMask) walk(v any) any {
	switch x := v.(type) {
	case string:
		return m.text(x)
	case []any:
		for i, item := range x {
			x[i] = m.walk(item)
		}
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			if k == "stdout_base64" {
				encoded, ok := item.(string)
				raw, err := base64.StdEncoding.DecodeString(encoded)
				if !ok || err != nil {
					continue
				}
				item = base64.StdEncoding.EncodeToString([]byte(m.text(string(raw))))
			}
			out[m.text(k)] = m.walk(item)
		}
		return out
	}
	return v
}

func (m *outputMask) value(v any) (any, error) {
	if v == nil || len(m.patterns) == 0 && m.internal {
		return v, nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return nil, errOutputUnavailable
	}
	if len(m.patterns) == 0 && !bytes.Contains(data, []byte("gptmask_")) {
		return v, nil
	}
	var normalized any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&normalized) != nil {
		return nil, errOutputUnavailable
	}
	return m.walk(normalized), nil
}

// LocalOutputFilter gives the embedded executor only an in-process filter.
// Neither the dictionary nor an endpoint is exposed to shell commands.
func (s *Server) LocalOutputFilter(jobID string) (func(string, bool) (string, int), func(any) (any, error), error) {
	var attached []string
	if jobID != "" {
		s.mu.Lock()
		if job := s.shellJobs[jobID]; job != nil {
			attached = slices.Clone(job.SecretValues)
		}
		s.mu.Unlock()
	}
	m, err := s.buildOutputMask(false, jobID != "", false, attached)
	if err != nil {
		return nil, nil, err
	}
	if len(m.patterns) == 0 {
		return nil, nil, nil
	}
	return m.chunk, m.value, nil
}

func (s *Server) maskOutput(r *http.Request, v any, internal bool) any {
	if v == nil {
		return nil
	}
	m, err := s.outputMask(r, internal)
	if err == nil {
		if out, e := m.value(v); e == nil {
			return out
		}
	}
	return map[string]any{"error": errOutputUnavailable.Error()}
}

type protectedLog struct {
	server *Server
	dst    io.Writer
}

func (s *Server) ProtectedLog(dst io.Writer) io.Writer { return protectedLog{s, dst} }

func (w protectedLog) Write(p []byte) (int, error) {
	// Logging may run inside store mutation. Never wait for a lock held by the writer.
	safe := "[log withheld: secret masking unavailable]\n"
	if m, err := w.server.buildOutputMask(false, false, true, nil); err == nil {
		safe = m.text(string(p))
	}
	if _, err := io.WriteString(w.dst, safe); err != nil {
		return 0, err
	}
	return len(p), nil
}
