package hub

import "path"

// argvMarkScan is the rewrite of one argv: the new argv, the environment names
// that carry marks, the notes for marks that stayed text, and the next free
// GPTADMIN_MARK index.
type argvMarkScan struct {
	argv []string
	env  map[string]string
	left []string
	next int
}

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
// shell with -c. It is a stub until the rewrite is implemented.
func shellScriptIndex(argv []string) (int, bool) {
	return 0, false
}

// rewriteArgvMarks rewrites the marks of a direct argv. It is a stub until the
// rewrite is implemented.
func rewriteArgvMarks(argv []string, reserved string, first int) argvMarkScan {
	return argvMarkScan{argv: argv, env: map[string]string{}, next: first}
}

var _ = path.Base
