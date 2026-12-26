package redact

import (
	"regexp"
	"strings"
)

// A command or tool arguments are kept to show what was run, so only the value
// that looks like a credential goes. A reference such as $TOKEN, $(pass show x)
// or <secret:name> reveals nothing and stays.

const (
	secretWord = `(?:api[_-]?key|access[_-]?key|private[_-]?key|token|secret|password|passwd|passphrase)`
	// A quoted value ends at its quote, any other at a separator.
	secretValue = `("(?:[^"\\]|\\.)*"|'[^']*'|[^\s;&|'"` + "`" + `]+)`
)

var (
	openKeyRE  = regexp.MustCompile(`(?s)-----BEGIN(?: [A-Z0-9]+)* PRIVATE KEY-----.*?(?:-----END(?: [A-Z0-9]+)* PRIVATE KEY-----|$)`)
	knownKeyRE = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,}|glpat-[A-Za-z0-9_-]{16,}|AKIA[0-9A-Z]{16}|xox[abprs]-[A-Za-z0-9-]{10,}|AIza[0-9A-Za-z_-]{30,})`)
	authRE     = regexp.MustCompile(`(?i)\b(Bearer|Basic)(\s+)([A-Za-z0-9._~+/=-]{8,})`)
	urlUserRE  = regexp.MustCompile(`(\b[a-z][a-z0-9+.-]*://[^\s/:@'"]*:)([^\s/@'"]+)(@)`)
	assignedRE = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*` + secretWord + `(?:\\?["'])?\s*[:=]\s*)` + secretValue)
	flagRE     = regexp.MustCompile(`(?i)(--?[a-z0-9-]*` + secretWord + `\s+|\bsshpass\s+-p\s*)` + secretValue)
	secretKey  = regexp.MustCompile(`(?i)(^|[_.-])(` + secretWord + `|authorization|cookie)$`)
)

const hidden = "<redacted>"

// Command returns text without recognizable credentials.
func Command(text string) string {
	text = openKeyRE.ReplaceAllString(text, hidden)
	text = replaceValue(authRE, text, 3)
	text = replaceValue(urlUserRE, text, 2)
	text = replaceValue(assignedRE, text, 2)
	text = replaceValue(flagRE, text, 2)
	text = jwtRE.ReplaceAllString(text, hidden)
	return knownKeyRE.ReplaceAllString(text, hidden)
}

// Arguments is Command for every text in tool arguments. A field that is named
// like a credential loses its whole value.
func Arguments(value any) any { return arguments("", value) }

func arguments(key string, value any) any {
	switch x := value.(type) {
	case string:
		if secretKey.MatchString(key) && x != "" && !reference(x) {
			return hidden
		}
		return Command(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = arguments(key, item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for name, item := range x {
			out[name] = arguments(name, item)
		}
		return out
	}
	return value
}

func replaceValue(pattern *regexp.Regexp, text string, group int) string {
	matches := pattern.FindAllStringSubmatchIndex(text, -1)
	if matches == nil {
		return text
	}
	var out strings.Builder
	at := 0
	for _, m := range matches {
		from, to := m[2*group], m[2*group+1]
		if reference(text[from:to]) || m[0] > 0 && text[m[0]-1] == '<' { // <secret:name>
			continue
		}
		out.WriteString(text[at:from])
		out.WriteString(hidden)
		at = to
	}
	out.WriteString(text[at:])
	return out.String()
}

// reference reports a value that names a secret, a place or nothing at all.
func reference(value string) bool {
	value = strings.Trim(value, `\"'`)
	return value == "" || strings.HasPrefix(value, "$") || strings.HasPrefix(value, "`") ||
		strings.HasPrefix(value, "<secret") || strings.HasPrefix(value, hidden) || strings.HasPrefix(value, "(not recorded)") ||
		strings.HasPrefix(value, "-") || strings.HasPrefix(value, "/") || strings.HasPrefix(value, "~") || strings.HasPrefix(value, "@")
}
