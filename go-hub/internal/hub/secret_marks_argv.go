package hub

import (
	"path"
	"strings"
)

// Pure rewrite of a direct argv (shell_exec "argv"). A shell that runs a script
// gets its script rewritten by the shell scanner. Any other argv, and any argv
// where a mark sits outside the script, runs through sh -c with every word
// single-quoted and each mark replaced by the double-quoted environment variable.

// argvMarkScan is the rewrite of one argv: the new argv, the environment names
// that carry marks, the notes for marks that stayed text, and the next free
// GPTADMIN_MARK index.
type argvMarkScan struct {
	argv []string
	env  map[string]string
	left []string
	next int
}

var argvShellNames = map[string]bool{"bash": true, "sh": true, "dash": true, "zsh": true, "ksh": true}

// argvStrings returns the elements of an argv that arrived as []any or []string.
func argvStrings(raw any) ([]string, bool) {
	switch values := raw.(type) {
	case []string:
		return append([]string(nil), values...), true
	case []any:
		out := make([]string, 0, len(values))
		for _, item := range values {
			text, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, text)
		}
		return out, true
	}
	return nil, false
}

// shellScriptIndex returns the index of the script word when argv runs a POSIX
// shell with -c. Options before it are allowed, including -o with its argument.
func shellScriptIndex(argv []string) (int, bool) {
	if len(argv) == 0 || !argvShellNames[path.Base(argv[0])] {
		return 0, false
	}
	for i := 1; i < len(argv); i++ {
		word := argv[i]
		if word == "--" || len(word) < 2 || word[0] != '-' {
			return 0, false
		}
		if strings.HasPrefix(word, "--") {
			continue // a long option such as --norc
		}
		if word == "-o" {
			i++
			continue
		}
		if strings.Contains(word, "c") {
			if i+1 < len(argv) {
				return i + 1, true
			}
			return 0, false
		}
	}
	return 0, false
}

// rewriteArgvMarks rewrites the marks of a direct argv. reserved is text whose
// environment names must not be reused, and first is the first GPTADMIN_MARK index to try.
func rewriteArgvMarks(argv []string, reserved string, first int) argvMarkScan {
	scan := argvMarkScan{argv: argv, env: map[string]string{}, next: first}
	if !argvHasUsableMark(argv) {
		scan.left = hiddenNotes(argv)
		return scan
	}
	script, isShell := shellScriptIndex(argv)
	skip := -1
	work := append([]string(nil), argv...)
	if isShell {
		inner := scanShellMarks(argv[script], reserved, first, true)
		work[script] = inner.out
		scan.env, scan.left, scan.next = inner.env, inner.left, inner.next
		skip = script
		if !argvHasUsableMarkOutside(argv, script) {
			scan.argv = work
			return scan
		}
	}
	names := make(map[string]string, len(scan.env))
	for name, key := range scan.env {
		names[key] = name
	}
	sc := &markScanner{reserved: reserved, rewrite: true, env: scan.env, names: names, next: scan.next, seen: map[string]bool{}}
	parts := make([]string, 0, len(work))
	for i, word := range work {
		if i == skip {
			parts = append(parts, quoteShellWord(word))
			continue
		}
		parts = append(parts, quoteArgvWordMarks(word, sc))
	}
	scan.argv = []string{"sh", "-c", execArgvCommand(work[0], parts)}
	scan.env = sc.env
	scan.next = sc.next
	scan.left = dedupeStrings(append(scan.left, hiddenNotes(work)...))
	return scan
}

// execArgvCommand runs the quoted words as a program. A leading dash would be
// read as an option by exec in bash and dash, so such a program goes through
// command --, which runs it literally.
func execArgvCommand(argv0 string, quoted []string) string {
	lead := "exec "
	if strings.HasPrefix(argv0, "-") {
		lead = "command -- "
	}
	return lead + strings.Join(quoted, " ")
}

// quoteShellWord single-quotes text for the shell, so that it reads back as the same bytes.
func quoteShellWord(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

// quoteArgvWordMarks quotes one word. Each usable mark becomes the double-quoted
// environment variable that holds its value; hidden placeholders stay text.
func quoteArgvWordMarks(word string, sc *markScanner) string {
	var b strings.Builder
	pos := 0
	for _, loc := range markFindPattern.FindAllStringSubmatchIndex(word, -1) {
		key := word[loc[2]:loc[3]]
		if key == hiddenMarkKey {
			continue
		}
		b.WriteString(quoteShellWord(word[pos:loc[0]]))
		b.WriteString(`"${` + sc.envName(key) + `}"`)
		pos = loc[1]
	}
	b.WriteString(quoteShellWord(word[pos:]))
	return b.String()
}

// argvHasUsableMark reports whether any element holds a mark other than the hidden placeholder.
func argvHasUsableMark(argv []string) bool {
	for _, word := range argv {
		if len(usableMarkKeys(word)) > 0 {
			return true
		}
	}
	return false
}

// argvHasUsableMarkOutside reports whether a usable mark sits in an element other than skip.
func argvHasUsableMarkOutside(argv []string, skip int) bool {
	for i, word := range argv {
		if i != skip && len(usableMarkKeys(word)) > 0 {
			return true
		}
	}
	return false
}

// usableMarkKeys lists the keys of the marks in text, except the hidden placeholder.
func usableMarkKeys(text string) []string {
	var keys []string
	for _, key := range markKeys(text) {
		if key != hiddenMarkKey {
			keys = append(keys, key)
		}
	}
	return keys
}

// hiddenNotes returns the note for the hidden placeholder when any element holds one.
func hiddenNotes(words []string) []string {
	for _, word := range words {
		if strings.Contains(word, "<secret:"+hiddenMarkKey+">") {
			return []string{markNoteHidden()}
		}
	}
	return nil
}
