package hub

import (
	"strconv"
	"strings"
)

// Scanner for shell scripts: finds marks by quoting context and rewrites them
// into environment references. It is pure: the script is the only input.

// shellMarkScan is the result of rewriting one script.
type shellMarkScan struct {
	out  string
	env  map[string]string // environment name -> mark key
	left []string          // notes for marks that stayed text
	next int               // first environment index not used yet
}

// Contexts of the scanner, one per frame of the quoting stack. Code-like
// frames (root, parentheses, backquotes, arithmetic) expand a mark as a word.
const (
	markCtxSingle  byte = '\''
	markCtxDouble  byte = '"'
	markCtxAnsi    byte = 'A'
	markCtxComment byte = '#'
	markCtxCode    byte = 'c'
)

type heredocPending struct {
	delim string
	strip bool
}

type markScanner struct {
	src      string
	reserved string
	rewrite  bool
	stack    []byte
	i        int
	out      strings.Builder
	env      map[string]string
	names    map[string]string
	next     int
	left     []string
	seen     map[string]bool
	pending  []heredocPending
}

// scanShellMarks rewrites every mark in script. reserved is text whose
// environment names must not be reused. With rewrite false, every mark is only
// listed and the script is returned unchanged.
func scanShellMarks(script, reserved string, first int, rewrite bool) shellMarkScan {
	sc := &markScanner{src: script, reserved: reserved, rewrite: rewrite, stack: []byte{'r'},
		env: map[string]string{}, names: map[string]string{}, next: first, seen: map[string]bool{}}
	sc.run()
	return shellMarkScan{out: sc.out.String(), env: sc.env, left: sc.left, next: sc.next}
}

// rewriteShellMarks turns each mark in script into a reference to an
// environment variable GPTADMIN_MARK_n, by quoting context. env maps the
// variable names to the mark keys. Marks that stay text are listed in leftAsText.
func rewriteShellMarks(script string) (out string, env map[string]string, leftAsText []string) {
	scan := scanShellMarks(script, script, 1, true)
	return scan.out, scan.env, scan.left
}

func (sc *markScanner) top() byte      { return sc.stack[len(sc.stack)-1] }
func (sc *markScanner) push(kind byte) { sc.stack = append(sc.stack, kind) }
func (sc *markScanner) pop() {
	if len(sc.stack) > 1 {
		sc.stack = sc.stack[:len(sc.stack)-1]
	}
}
func (sc *markScanner) write(s string) { sc.out.WriteString(s) }

func (sc *markScanner) run() {
	for sc.i < len(sc.src) {
		switch sc.top() {
		case markCtxSingle:
			sc.single()
		case markCtxAnsi:
			sc.ansi()
		case markCtxDouble:
			sc.double()
		case markCtxComment:
			sc.comment()
		default:
			sc.code()
		}
	}
}

func (sc *markScanner) single() {
	c := sc.src[sc.i]
	if c == '\'' {
		sc.pop()
		sc.write("'")
		sc.i++
		return
	}
	if n, ok := sc.mark(markCtxSingle); ok {
		sc.i += n
		return
	}
	sc.out.WriteByte(c)
	sc.i++
}

func (sc *markScanner) ansi() {
	c := sc.src[sc.i]
	if c == '\\' && sc.i+1 < len(sc.src) {
		sc.write(sc.src[sc.i : sc.i+2])
		sc.i += 2
		return
	}
	if c == '\'' {
		sc.pop()
		sc.write("'")
		sc.i++
		return
	}
	if n, ok := sc.mark(markCtxAnsi); ok {
		sc.i += n
		return
	}
	sc.out.WriteByte(c)
	sc.i++
}

func (sc *markScanner) double() {
	c := sc.src[sc.i]
	next := byte(0)
	if sc.i+1 < len(sc.src) {
		next = sc.src[sc.i+1]
	}
	switch {
	case c == '"':
		sc.pop()
		sc.write("\"")
		sc.i++
	case c == '\\' && next != 0 && strings.IndexByte("$`\"\\\n", next) >= 0:
		sc.write(sc.src[sc.i : sc.i+2])
		sc.i += 2
	case c == '$' && next == '(':
		sc.push('(')
		sc.write("$(")
		sc.i += 2
	case c == '`':
		sc.push('`')
		sc.write("`")
		sc.i++
	default:
		if n, ok := sc.mark(markCtxDouble); ok {
			sc.i += n
			return
		}
		sc.out.WriteByte(c)
		sc.i++
	}
}

func (sc *markScanner) comment() {
	c := sc.src[sc.i]
	if c == '\n' {
		sc.pop()
		return
	}
	if n, ok := sc.mark(markCtxComment); ok {
		sc.i += n
		return
	}
	sc.out.WriteByte(c)
	sc.i++
}

func (sc *markScanner) code() {
	src, i := sc.src, sc.i
	c := src[i]
	top := sc.top()
	has := func(prefix string) bool { return strings.HasPrefix(src[i:], prefix) }
	switch {
	case c == '\n' && len(sc.pending) > 0:
		sc.i = sc.heredocBodies(i + 1)
		return
	case c == '\\' && i+1 < len(src):
		sc.write(src[i : i+2])
		sc.i += 2
		return
	case c == '\'':
		sc.push(markCtxSingle)
	case c == '"':
		sc.push(markCtxDouble)
	case has("$'"):
		sc.push(markCtxAnsi)
		sc.write("$'")
		sc.i += 2
		return
	case has("$(("), has("(("):
		width := 2
		if has("$(") {
			width = 3
		}
		sc.push('a')
		sc.write(src[i : i+width])
		sc.i += width
		return
	case has("$("):
		sc.push('(')
		sc.write("$(")
		sc.i += 2
		return
	case c == '(':
		sc.push('(')
	case c == ')' && top == 'a' && i+1 < len(src) && src[i+1] == ')':
		sc.pop()
		sc.write("))")
		sc.i += 2
		return
	case c == ')' && top == '(':
		sc.pop()
	case c == '`':
		if top == '`' {
			sc.pop()
		} else {
			sc.push('`')
		}
	case c == '#' && wordStart(src, i):
		sc.push(markCtxComment)
	case c == '<' && top != 'a' && has("<<<"):
		// A here-string: its word is ordinary code, not a heredoc delimiter.
		sc.write("<<<")
		sc.i += 3
		return
	case c == '<' && top != 'a' && has("<<"):
		if end, h, ok := heredocStart(src, i); ok {
			sc.write(src[i:end])
			sc.pending = append(sc.pending, h)
			sc.i = end
			return
		}
	}
	if n, ok := sc.mark(markCtxCode); ok {
		sc.i += n
		return
	}
	sc.out.WriteByte(c)
	sc.i++
}

// mark handles a mark starting at the current position in the given context.
// It writes the replacement, or the original text when the mark stays text.
func (sc *markScanner) mark(ctx byte) (int, bool) {
	src, i := sc.src, sc.i
	if src[i] != '<' || ctx != markCtxSingle && oddBackslashes(src, i) {
		return 0, false
	}
	m := markTokenPattern.FindStringSubmatch(src[i:])
	if m == nil {
		return 0, false
	}
	key, n := m[1], len(m[0])
	switch {
	case key == hiddenMarkKey:
		sc.note(markNoteHidden())
		sc.write(m[0])
	case ctx == markCtxComment:
		sc.note(markNoteComment(key))
		sc.write(m[0])
	case !sc.rewrite:
		sc.note(markNoteWindows(key))
		sc.write(m[0])
	default:
		ref := "${" + sc.envName(key) + "}"
		switch ctx {
		case markCtxSingle:
			sc.write("'\"" + ref + "\"'")
		case markCtxAnsi:
			sc.write("'\"" + ref + "\"$'")
		case markCtxDouble:
			sc.write(ref)
		default:
			sc.write("\"" + ref + "\"")
		}
	}
	return n, true
}

func (sc *markScanner) note(text string) {
	if !sc.seen[text] {
		sc.seen[text] = true
		sc.left = append(sc.left, text)
	}
}

// envName returns the environment name for key, choosing the next index that
// does not already occur in the reserved text.
func (sc *markScanner) envName(key string) string {
	if name, ok := sc.names[key]; ok {
		return name
	}
	for {
		name := markEnvPrefix + strconv.Itoa(sc.next)
		sc.next++
		if !strings.Contains(sc.reserved, name) {
			sc.names[key] = name
			sc.env[name] = key
			return name
		}
	}
}

// heredocBodies copies the bodies of pending here-documents starting at start
// and notes marks in them. Marks in a body are never rewritten.
func (sc *markScanner) heredocBodies(start int) int {
	sc.write("\n")
	pos := start
	for _, h := range sc.pending {
		end := heredocEnd(sc.src, pos, h)
		body := sc.src[pos:end]
		for _, m := range markFindPattern.FindAllStringSubmatch(body, -1) {
			if m[1] == hiddenMarkKey {
				sc.note(markNoteHidden())
			} else {
				sc.note(markNoteHeredoc(m[1]))
			}
		}
		sc.write(body)
		pos = end
	}
	sc.pending = nil
	return pos
}

// heredocStart parses the operator and delimiter of a here-document at i.
// It returns the index after the delimiter and the pending body to close.
func heredocStart(src string, i int) (int, heredocPending, bool) {
	j := i + 2
	strip := false
	if j < len(src) && src[j] == '-' {
		strip = true
		j++
	}
	for j < len(src) && (src[j] == ' ' || src[j] == '\t') {
		j++
	}
	delim, end, ok := heredocWord(src, j)
	if !ok {
		return 0, heredocPending{}, false
	}
	return end, heredocPending{delim: delim, strip: strip}, true
}

// heredocWord reads the delimiter word at j the way bash does: backslashes
// escape one byte, single quotes and double quotes are removed, and the word
// ends at an unquoted blank or operator. It returns the word and the index after it.
func heredocWord(src string, j int) (string, int, bool) {
	var word strings.Builder
	k := j
	for k < len(src) && strings.IndexByte(" \t\n;&|()<>", src[k]) < 0 {
		switch src[k] {
		case '\\':
			if k+1 >= len(src) {
				return "", 0, false
			}
			word.WriteByte(src[k+1])
			k += 2
		case '\'':
			end := strings.IndexByte(src[k+1:], '\'')
			if end < 0 {
				return "", 0, false
			}
			word.WriteString(src[k+1 : k+1+end])
			k += end + 2
		case '"':
			k++
			for k < len(src) && src[k] != '"' {
				if src[k] == '\\' && k+1 < len(src) && strings.IndexByte("$`\"\\\n", src[k+1]) >= 0 {
					k++
				}
				word.WriteByte(src[k])
				k++
			}
			if k >= len(src) {
				return "", 0, false
			}
			k++
		default:
			word.WriteByte(src[k])
			k++
		}
	}
	if k == j {
		return "", 0, false
	}
	return word.String(), k, true
}

// heredocEnd returns the index after the line that closes h, or len(src).
func heredocEnd(src string, start int, h heredocPending) int {
	pos := start
	for pos < len(src) {
		next := len(src)
		line := src[pos:]
		if nl := strings.IndexByte(src[pos:], '\n'); nl >= 0 {
			line = src[pos : pos+nl]
			next = pos + nl + 1
		}
		if h.strip {
			line = strings.TrimLeft(line, "\t")
		}
		if line == h.delim {
			return next
		}
		pos = next
	}
	return len(src)
}

func mapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}

func wordStart(src string, i int) bool {
	return i == 0 || strings.IndexByte(" \t\n;&|()<>", src[i-1]) >= 0
}

// oddBackslashes reports whether the byte at i is escaped by an odd run of backslashes.
func oddBackslashes(src string, i int) bool {
	n := 0
	for j := i - 1; j >= 0 && src[j] == '\\'; j-- {
		n++
	}
	return n%2 == 1
}
