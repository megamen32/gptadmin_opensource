package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Secret marks: the text an agent sees in place of a secret, `<secret:LABEL>`,
// and the pure rules that turn a mark the agent writes back into a reference to
// the real value. The value itself never enters a command line: a shell mark
// becomes "${GPTADMIN_MARK_n}", which the existing secret_env path fills in.

const hiddenMarkKey = "hidden"
const markEnvPrefix = "GPTADMIN_MARK_"

var markLabelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
var markTokenPattern = regexp.MustCompile(`^<(?:redacted:)?secret:([A-Za-z0-9][A-Za-z0-9._-]{0,127})>`)
var markFindPattern = regexp.MustCompile(`<(?:redacted:)?secret:([A-Za-z0-9][A-Za-z0-9._-]{0,127})>`)
var visibleMarkPattern = regexp.MustCompile(`<secret:([A-Za-z0-9][A-Za-z0-9._-]{0,127})>`)
var urlFindPattern = regexp.MustCompile("https?://[^\\s\"'<>`]+")
var hostScopePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*\.[a-z0-9.-]*[a-z0-9]$`)

var markPlaceholderPrefixes = []string{"Bearer ", "Basic ", "token "}

// errSecretMarkEnvironment is returned when a mark must be added to secret_env
// but the caller's secret_env is not an object.
var errSecretMarkEnvironment = errors.New("secret_env must be an object of environment names to secret references")

// secretMarkText is the agent-facing form of a mark.
func secretMarkText(label string) string { return "<secret:" + label + ">" }

// secretMarkLabel is what a caller sees for one secret: its name when the name
// is a plain label that only this secret has among the caller's visible
// secrets (case-insensitive), otherwise its ref.
func secretMarkLabel(ref, name string, visibleNames []string) string {
	if name == "" || name == hiddenMarkKey || !markLabelPattern.MatchString(name) {
		return ref
	}
	same := 0
	for _, other := range visibleNames {
		if strings.EqualFold(other, name) {
			same++
		}
	}
	if same != 1 {
		return ref
	}
	return name
}

// markNoteHidden, markNoteHeredoc, markNoteComment and markNoteWindows explain
// why a mark was left as text. They are the secret_notes entries.
func markNoteHidden() string {
	return "<secret:hidden> is a masked placeholder, not a secret you can use, so it was left as text."
}

func markNoteHeredoc(key string) string {
	return fmt.Sprintf("<secret:%s> inside a here-document was left as text. Use: PASS=<secret:%s> command, and read $PASS in the script.", key, key)
}

func markNoteComment(key string) string {
	return fmt.Sprintf("<secret:%s> inside a comment was left as text.", key)
}

func markNoteWindows(key string) string {
	return fmt.Sprintf("<secret:%s> was left as text: this Windows executor does not expand marks. Pass it with secret_env instead.", key)
}

// markUnknownError refuses a mark that is not a secret this caller can use. It
// is the same for a foreign and a missing secret, so it reveals neither.
func markUnknownError(key string) error {
	return fmt.Errorf("<secret:%s> is not a saved secret you can use. List yours with secret_status.", key)
}

// markHostError refuses a mark whose secret belongs to another site.
func markHostError(key, scopeHost, host string) error {
	return fmt.Errorf("<secret:%s> belongs to %s, but this goes to %s. If that is intended, pass it explicitly with secret_env.", key, scopeHost, host)
}

// secretMarkHint is the one-time discoverability line for shell output.
const secretMarkHint = "<secret:…> stands for a saved password. Write it as is in a command or a password field; the real value is filled in for you."

// hasVisibleMark reports whether masked text contains a mark other than the
// hidden placeholder.
func hasVisibleMark(text string) bool {
	for _, m := range visibleMarkPattern.FindAllStringSubmatch(text, -1) {
		if m[1] != hiddenMarkKey {
			return true
		}
	}
	return false
}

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
	sc.write(string(c))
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
	sc.write(string(c))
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
		sc.write(string(c))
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
	sc.write(string(c))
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
	case c == '<' && top != 'a' && has("<<") && !has("<<<"):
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
	sc.write(string(c))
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
	if j < len(src) && (src[j] == '\'' || src[j] == '"') {
		q := src[j]
		end := strings.IndexByte(src[j+1:], q)
		if end <= 0 {
			return 0, heredocPending{}, false
		}
		delim := src[j+1 : j+1+end]
		return j + 1 + end + 1, heredocPending{delim: delim, strip: strip}, true
	}
	k := j
	for k < len(src) && strings.IndexByte(" \t\n;&|()<>", src[k]) < 0 {
		k++
	}
	if k == j {
		return 0, heredocPending{}, false
	}
	return k, heredocPending{delim: src[j:k], strip: strip}, true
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

// shellMarkArgs is the rewritten shell_exec argument set.
type shellMarkArgs struct {
	args    map[string]any
	display string // the cmd as the caller wrote it, when a mark was rewritten
	notes   []string
	changed bool
}

// rewriteShellArgMarks rewrites the marks of shell_exec arguments: cmd always,
// and stdin only for the mcp.sh helper argv. On a Windows executor nothing is
// rewritten and every mark is listed in notes.
func rewriteShellArgMarks(args map[string]any, windows bool) (shellMarkArgs, error) {
	cmdKey := "cmd"
	cmd, hasCmd := args["cmd"].(string)
	if !hasCmd {
		cmdKey = "command"
		cmd, hasCmd = args["command"].(string)
	}
	stdin, hasStdin := args["stdin"].(string)
	stdinMarks := hasStdin && isMCPShHelperArgv(args["argv"])
	if !hasCmd && !stdinMarks {
		return shellMarkArgs{args: args}, nil
	}
	if windows {
		var notes []string
		if hasCmd {
			notes = append(notes, scanShellMarks(cmd, cmd, 1, false).left...)
		}
		if stdinMarks {
			notes = append(notes, scanShellMarks(stdin, stdin, 1, false).left...)
		}
		return shellMarkArgs{args: args, notes: dedupeStrings(notes)}, nil
	}
	reserved := strings.Join(append([]string{cmd, stdin}, mapKeys(mapValue(args["env"]))...), "\x00")
	out := cloneMap(args)
	var env map[string]string
	var notes []string
	first := 1
	if hasCmd {
		scan := scanShellMarks(cmd, reserved, first, true)
		out[cmdKey], env, notes, first = scan.out, scan.env, scan.left, scan.next
	}
	if stdinMarks {
		scan := scanShellMarks(stdin, reserved, first, true)
		out["stdin"] = scan.out
		for name, key := range scan.env {
			if env == nil {
				env = map[string]string{}
			}
			env[name] = key
		}
		notes = append(notes, scan.left...)
	}
	if len(env) == 0 {
		return shellMarkArgs{args: args, notes: dedupeStrings(notes)}, nil
	}
	secretEnv := map[string]any{}
	if raw, present := args["secret_env"]; present {
		existing, ok := raw.(map[string]any)
		if !ok {
			return shellMarkArgs{}, errSecretMarkEnvironment
		}
		secretEnv = cloneMap(existing)
	}
	for name, key := range env {
		secretEnv[name] = key
	}
	out["secret_env"] = secretEnv
	display := ""
	if hasCmd && out[cmdKey] != cmd {
		display = cmd
	}
	return shellMarkArgs{args: out, display: display, notes: dedupeStrings(notes), changed: true}, nil
}

var mcpShHelperArgv = []string{"bash", "-c", "IFS= read -r -d \"\" __gptadmin_source || :; eval -- \"unset __gptadmin_source\n$__gptadmin_source\" </dev/null"}

// isMCPShHelperArgv is true only for the exact argv of the mcp.sh helper.
func isMCPShHelperArgv(argv any) bool {
	var want []any
	if json.Unmarshal([]byte(shellScriptArgsJS), &want) != nil {
		return false
	}
	got, ok := argv.([]any)
	if !ok || len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// placeholderArgs replaces each string argument that is exactly one mark, or
// one mark after Bearer/Basic/token, with the {"$secret": key} placeholder. A
// mark inside longer text is never replaced. changed reports whether any was.
func placeholderArgs(value any) (any, bool) {
	switch typed := value.(type) {
	case string:
		if placeholder, ok := markPlaceholder(typed); ok {
			return placeholder, true
		}
		return typed, false
	case map[string]any:
		out := make(map[string]any, len(typed))
		changed := false
		for key, item := range typed {
			next, did := placeholderArgs(item)
			out[key] = next
			changed = changed || did
		}
		return out, changed
	case []any:
		out := make([]any, len(typed))
		changed := false
		for index, item := range typed {
			next, did := placeholderArgs(item)
			out[index] = next
			changed = changed || did
		}
		return out, changed
	default:
		return value, false
	}
}

// markPlaceholder returns the placeholder for a whole-string mark.
func markPlaceholder(value string) (map[string]any, bool) {
	prefix, rest := "", value
	for _, p := range markPlaceholderPrefixes {
		if len(value) > len(p) && strings.EqualFold(value[:len(p)], p) {
			prefix, rest = value[:len(p)], value[len(p):]
			break
		}
	}
	m := markTokenPattern.FindStringSubmatch(rest)
	if m == nil || len(m[0]) != len(rest) || m[1] == hiddenMarkKey {
		return nil, false
	}
	out := map[string]any{"$secret": m[1]}
	if prefix != "" {
		out["prefix"] = prefix
	}
	return out, true
}

// markKeys lists the keys of the marks in text, in order.
func markKeys(text string) []string {
	var keys []string
	for _, m := range markFindPattern.FindAllStringSubmatch(text, -1) {
		keys = append(keys, m[1])
	}
	return keys
}

// hostScopes returns the scopes that look like host names, normalized.
func hostScopes(scopes []string) []string {
	var hosts []string
	for _, scope := range normalizeSecretScopes(scopes) {
		if hostScopePattern.MatchString(scope) {
			hosts = append(hosts, scope)
		}
	}
	return hosts
}

// markHostConflict returns the host of the first URL in text when the secret
// has host scopes and none of the URLs' hosts is a scope host, a subdomain of
// one, or a loopback address. It returns "" when there is no conflict.
func markHostConflict(scopes []string, text string) string {
	hosts := hostScopes(scopes)
	if len(hosts) == 0 {
		return ""
	}
	var urls []string
	for _, raw := range urlFindPattern.FindAllString(text, -1) {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Hostname() == "" {
			continue
		}
		urls = append(urls, strings.ToLower(parsed.Hostname()))
	}
	if len(urls) == 0 {
		return ""
	}
	for _, host := range urls {
		if isLoopbackHost(host) {
			return ""
		}
		for _, scope := range hosts {
			if host == scope || strings.HasSuffix(host, "."+scope) {
				return ""
			}
		}
	}
	return urls[0]
}

// markScopeHost is the first host scope, for the refusal message.
func markScopeHost(scopes []string) string {
	if hosts := hostScopes(scopes); len(hosts) > 0 {
		return hosts[0]
	}
	return ""
}

func isLoopbackHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func dedupeStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	return out
}
