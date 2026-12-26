package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
)

var errOutputUnavailable = errors.New("secret masking unavailable; output withheld")
var receiptAlias = regexp.MustCompile(`gptmask_[a-f0-9]{64}`)

// receiptMark matches a mark stored by an older hub (<redacted:secret:ALIAS>)
// or by this one (<secret:ALIAS>). Both render as the caller's label.
var receiptMark = regexp.MustCompile(`<(?:redacted:)?secret:(gptmask_[a-f0-9]{64})>`)
var legacyHiddenMark = "<redacted:secret:hidden>"
var serviceHandle = regexp.MustCompile(`^ot1\.[A-Za-z0-9_.-]+$`)

func serviceIdentifierKey(k string) bool { return k == "taskId" || k == "task_id" || k == "job_id" }

type outputPattern struct {
	value, replacement string
	// standalone patterns are short values (a PIN, "1"): they match only as a
	// whole token, never inside identifiers, timestamps or longer numbers.
	standalone bool
}

// shortLiteralMax is the byte length under which a stored value is only masked
// as a whole token. Longer values are masked wherever they appear.
const shortLiteralMax = 6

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
	patterns   map[byte][]outputPattern
	visible    map[string]string
	names      map[string]string // alias -> secret name, for visible secrets
	labels     map[string]string // alias -> label shown to this caller
	internal   bool
	total      int
	count      int
	standalone bool
	literals   []maskLiteral
	kept       map[string]bool // values already here from the start of the command
}

// maskLiteral is one value as it was registered, before its escaped variants.
type maskLiteral struct {
	Value       []byte `json:"v"` // may be binary
	Replacement string `json:"r"`
	Short       bool   `json:"s,omitempty"`
}

// startMask is what a mask knew when a command started. The vault may forget or
// replace a value before the command ends, and this process may be gone.
type startMask struct {
	Literals []maskLiteral     `json:"l,omitempty"`
	Labels   map[string]string `json:"e,omitempty"`
}

// addLiteral registers a value and its escaped variants under the global budget.
func (m *outputMask) addLiteral(value, replacement string) error {
	return m.add(value, replacement, len(value) < shortLiteralMax)
}

// addStrictLiteral is for a value the job itself carries: even a short one is
// masked wherever it appears.
func (m *outputMask) addStrictLiteral(value, replacement string) error {
	return m.add(value, replacement, false)
}

func (m *outputMask) add(value, replacement string, short bool) error {
	if m.kept[value] {
		return nil
	}
	m.literals = append(m.literals, maskLiteral{[]byte(value), replacement, short})
	for _, v := range outputVariants(value) {
		m.total += len(v)
		m.count++
		if m.total > 4<<20 || m.count > 8192 {
			return errOutputUnavailable
		}
		m.patterns[v[0]] = append(m.patterns[v[0]], outputPattern{value: v, replacement: replacement, standalone: short})
		m.standalone = m.standalone || short
	}
	return nil
}

// Match inside the store, without Resolve (which consumes single-use records).
// Receipts carry an opaque digest of a random reference, never a value digest.
// Recheck the existing secret_status policy outside the store lock on every read.
func (s *Server) outputMask(r *http.Request, internal bool) (*outputMask, error) {
	canInspect := r != nil && !internal && authorizeFacadeCall(r, "secret_status", nil) == nil
	m, err := s.buildOutputMask(canInspect, internal, false, nil, nil)
	if err != nil {
		return nil, err
	}
	for alias, ref := range m.visible {
		status := mapValue(s.secretToolForRequest(r, "secret_status", map[string]any{"secret_ref": ref}))
		if status["status"] != "ready" || status["secret_ref"] != ref {
			delete(m.visible, alias)
		}
	}
	m.relabel()
	return m, nil
}

func (s *Server) buildOutputMask(canInspect, internal, logOnly bool, attached []string, echoLabels map[string]string, start ...maskLiteral) (*outputMask, error) {
	if s.secretStoreErr != nil {
		return nil, errOutputUnavailable
	}
	m := &outputMask{internal: internal, patterns: map[byte][]outputPattern{}, names: map[string]string{}, labels: map[string]string{}}
	store := s.secretStore
	if store == nil && len(attached) == 0 && len(start) == 0 {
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
	add := m.addLiteral
	for _, l := range start {
		if err := m.add(string(l.Value), l.Replacement, l.Short); err != nil {
			return nil, err
		}
	}
	if len(start) > 0 {
		m.kept = make(map[string]bool, len(start))
		for _, l := range start {
			m.kept[string(l.Value)] = true
		}
	}
	// Resolve retires single-use records before execution. Retain the job's
	// existing dictionary for capture only; a retired ID is no longer visible.
	for _, value := range attached {
		if value != "" {
			if err := m.addStrictLiteral(value, attachedEchoMark(echoLabels, value)); err != nil {
				return nil, err
			}
		}
	}
	for _, value := range s.typedSecrets.values() {
		if slices.Contains(attached, value) {
			continue // already there, with the name the caller used
		}
		if err := add(value, secretMarkText(hiddenMarkKey)); err != nil {
			return nil, err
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
			m.names[alias] = entry.Name
		}
		replacement := "<secret:" + id + ">"
		if err := add(value, replacement); err != nil {
			return nil, err
		}
	}
	m.relabel()
	for _, group := range m.patterns {
		sort.Slice(group, func(i, j int) bool {
			a, b := group[i], group[j]
			if len(a.value) != len(b.value) {
				return len(a.value) > len(b.value)
			}
			return a.replacement < b.replacement
		})
	}
	m.hideCollidingEchoMarks(echoLabels)
	return m, nil
}

// hideCollidingEchoMarks falls back to hidden for a name that contains a
// protected value: output is masked more than once, and the next pass would
// break the mark.
func (m *outputMask) hideCollidingEchoMarks(echoLabels map[string]string) {
	hidden := map[string]bool{}
	for _, key := range echoLabels {
		mark := secretMarkText(key)
		if out, _ := m.chunk(mark, true); out != mark {
			hidden[mark] = true
		}
	}
	for _, group := range m.patterns {
		for i := range group {
			if hidden[group[i].replacement] {
				group[i].replacement = secretMarkText(hiddenMarkKey)
			}
		}
	}
}

// relabel gives every visible secret its label for this caller, given the
// names of all secrets this caller can see. Hidden secrets have no label.
func (m *outputMask) relabel() {
	names := make([]string, 0, len(m.names))
	for alias := range m.visible {
		names = append(names, m.names[alias])
	}
	m.labels = make(map[string]string, len(m.visible))
	for alias, ref := range m.visible {
		m.labels[alias] = secretMarkLabel(ref, m.names[alias], names)
	}
}

// labelFor is the text shown for a receipt alias: the label of a visible
// secret, or "hidden".
func (m *outputMask) labelFor(alias string) string {
	if label := m.labels[alias]; label != "" {
		return label
	}
	return hiddenMarkKey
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

func isAlnumByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// identByte reports bytes that can continue an identifier-like token. It is the
// conservative class used to cut a stream: anything else is a safe boundary.
func identByte(b byte) bool { return isAlnumByte(b) || b == '_' || b == '-' || b == '.' || b == ':' }

// joinsToken reports whether the byte at i is part of a larger token. A dot or
// colon joins only between alphanumerics (43.57, 04:25), so "is 43." still ends.
func joinsToken(input string, i int) bool {
	b := input[i]
	if isAlnumByte(b) || b == '_' || b == '-' {
		return true
	}
	if b == '.' || b == ':' {
		return i > 0 && i+1 < len(input) && isAlnumByte(input[i-1]) && isAlnumByte(input[i+1])
	}
	return false
}

// standaloneAt checks the token boundaries of a short value found at pos. The
// start of a stream and the end of a final input count as boundaries.
func standaloneAt(input string, pos, n int, final bool) bool {
	if pos > 0 && joinsToken(input, pos-1) {
		return false
	}
	end := pos + n
	if end < len(input) {
		return !joinsToken(input, end)
	}
	return final
}

// Only consume a prefix whose replacement can no longer change with the next write.
// With short values present a non-final chunk also stops after the last boundary
// byte, so the next chunk starts at a token start and tokens are never split.
func (m *outputMask) chunk(input string, final bool) (string, int) {
	if !final && m.standalone {
		cut := len(input)
		for cut > 0 && identByte(input[cut-1]) {
			cut--
		}
		input = input[:cut]
	}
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
				if p.standalone && !standaloneAt(input, pos, len(p.value), final) {
					continue
				}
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
	if strings.Contains(out, legacyHiddenMark) {
		out = strings.ReplaceAll(out, legacyHiddenMark, secretMarkText(hiddenMarkKey))
	}
	if !m.internal && strings.Contains(out, "gptmask_") {
		out = receiptMark.ReplaceAllStringFunc(out, func(a string) string {
			return secretMarkText(m.labelFor(receiptMark.FindStringSubmatch(a)[1]))
		})
		out = receiptAlias.ReplaceAllStringFunc(out, m.labelFor)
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
			if text, ok := item.(string); ok && serviceIdentifierKey(k) && serviceHandle.MatchString(text) {
				out[m.text(k)] = item // node-generated handle the client must read back verbatim
				continue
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
// start is what LocalOutputSecrets returned when the command started: its values
// stay masked although the vault or this process has forgotten them since.
func (s *Server) LocalOutputFilter(jobID string, start ...[]byte) (func(string, bool) (string, int), func(any) (any, error), error) {
	m, _, err := s.localOutputMask(jobID, start...)
	if err != nil {
		return nil, nil, err
	}
	if len(m.patterns) == 0 {
		return nil, nil, nil
	}
	return m.chunk, m.value, nil
}

func (s *Server) localOutputMask(jobID string, start ...[]byte) (*outputMask, map[string]string, error) {
	var attached []string
	labels := map[string]string{}
	var literals []maskLiteral
	for _, raw := range start {
		if len(raw) == 0 {
			continue
		}
		var known startMask
		if json.Unmarshal(raw, &known) != nil {
			return nil, nil, errOutputUnavailable
		}
		literals = append(literals, known.Literals...)
		maps.Copy(labels, known.Labels)
	}
	if jobID != "" {
		s.mu.Lock()
		if job := s.shellJobs[jobID]; job != nil {
			attached = slices.Clone(job.SecretValues)
			maps.Copy(labels, job.echoLabels)
		}
		s.mu.Unlock()
	}
	m, err := s.buildOutputMask(false, jobID != "", false, attached, labels, literals...)
	return m, labels, err
}

// LocalOutputSecrets records what the mask of one command knows now, for
// LocalOutputFilter. It holds secret values: the embedded executor keeps it only
// in the encrypted record of the command.
func (s *Server) LocalOutputSecrets(jobID string) ([]byte, error) {
	m, labels, err := s.localOutputMask(jobID)
	if err != nil {
		return nil, err
	}
	return json.Marshal(startMask{m.literals, labels})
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
	if m, err := w.server.buildOutputMask(false, false, true, nil, nil); err == nil {
		safe = m.text(string(p))
	}
	if _, err := io.WriteString(w.dst, safe); err != nil {
		return 0, err
	}
	return len(p), nil
}
