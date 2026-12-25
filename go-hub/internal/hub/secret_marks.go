package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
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
	return fmt.Errorf("<secret:%s> is not a saved secret you can use. Find yours with secret_status or secret_request with scope.", key)
}

// markHostError refuses a mark whose secret belongs to another site.
func markHostError(key, scopeHost, host string) error {
	return fmt.Errorf("<secret:%s> belongs to %s, but this goes to %s. If that is intended, pass it explicitly with secret_env", key, scopeHost, host)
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

// shellMarkArgs is the rewritten shell_exec argument set.
type shellMarkArgs struct {
	args    map[string]any
	env     map[string]string // environment name -> mark key, for rewritten marks
	display string            // the cmd as the caller wrote it, when a mark was rewritten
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
	return shellMarkArgs{args: out, env: env, display: display, notes: dedupeStrings(notes), changed: true}, nil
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
// mark inside longer text is never replaced, and an explicit placeholder is kept
// as it is. keys lists the marks that were replaced, in walk order.
func placeholderArgs(value any) (any, []string) {
	switch typed := value.(type) {
	case string:
		if placeholder, ok := markPlaceholder(typed); ok {
			return placeholder, []string{placeholder["$secret"].(string)}
		}
		return typed, nil
	case map[string]any:
		if _, explicit := typed["$secret"]; explicit {
			return typed, nil
		}
		out := make(map[string]any, len(typed))
		var keys []string
		for key, item := range typed {
			next, found := placeholderArgs(item)
			out[key] = next
			keys = append(keys, found...)
		}
		return out, keys
	case []any:
		out := make([]any, len(typed))
		var keys []string
		for index, item := range typed {
			next, found := placeholderArgs(item)
			out[index] = next
			keys = append(keys, found...)
		}
		return out, keys
	default:
		return value, nil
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

// placeholderKeys lists the $secret keys of every placeholder in value, in a
// stable order.
func placeholderKeys(value any) []string {
	var keys []string
	var walk func(any)
	walk = func(item any) {
		switch typed := item.(type) {
		case map[string]any:
			if key, ok := typed["$secret"].(string); ok {
				keys = append(keys, key)
				return
			}
			names := make([]string, 0, len(typed))
			for name := range typed {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				walk(typed[name])
			}
		case []any:
			for _, next := range typed {
				walk(next)
			}
		}
	}
	walk(value)
	return keys
}

// outputHasVisibleMark reports whether any string in a masked output holds a
// visible mark.
func outputHasVisibleMark(value any) bool {
	switch typed := value.(type) {
	case string:
		return hasVisibleMark(typed)
	case map[string]any:
		for _, item := range typed {
			if outputHasVisibleMark(item) {
				return true
			}
		}
	case []any:
		for _, item := range typed {
			if outputHasVisibleMark(item) {
				return true
			}
		}
	}
	return false
}

// shellSecretHint adds secret_hint to masked shell_exec output that shows a
// visible mark, so an agent learns how to write the mark. Other output is unchanged.
func shellSecretHint(toolName string, out any) any {
	if toolName != "shell_exec" || !outputHasVisibleMark(out) {
		return out
	}
	m, ok := out.(map[string]any)
	if !ok {
		return out
	}
	hinted := cloneMap(m)
	hinted["secret_hint"] = secretMarkHint
	return hinted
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

// markReferenceKey returns the label of a value that is exactly one visible
// mark (new or old form), used as a secret reference. The hidden placeholder is not a reference.
func markReferenceKey(value string) (string, bool) {
	m := markTokenPattern.FindStringSubmatch(value)
	if m == nil || len(m[0]) != len(value) || m[1] == hiddenMarkKey {
		return "", false
	}
	return m[1], true
}
