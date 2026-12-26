// Package calljournal keeps what every call asked this machine to do.
//
// The executor that ran a call is the only place that stores it: the Hub asks
// for a page when somebody looks. The journal answers "which agent ran what,
// when, and how did it end". It is not the operation journal that recognises a
// repeated command (shellmcp-operations): losing or deleting a file here never
// makes a command run again.
//
// Files are ordinary gzip, one JSON object per line, readable with gzip -dc.
package calljournal

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// Call is the request line, written when the executor starts a call.
type Call struct {
	ID    string `json:"id"`
	At    int64  `json:"t"` // Unix milliseconds
	Scope string `json:"scope,omitempty"`
	Caller
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args,omitempty"`
	// Cut is how many bytes of long arguments were left out of Args.
	Cut int `json:"cut,omitempty"`
}

// Caller is who asked. Session and Account are what the chat client said about
// itself and are not verified.
type Caller struct {
	Connection     string `json:"conn,omitempty"`
	ConnectionName string `json:"conn_name,omitempty"`
	Client         string `json:"client,omitempty"`
	Session        string `json:"session,omitempty"`
	Account        string `json:"account,omitempty"`
}

// Outcome is the closing line. It never holds the answer, only its size.
type Outcome struct {
	ID    string `json:"end"`
	At    int64  `json:"t"`
	Code  *int   `json:"code,omitempty"`
	Error string `json:"err,omitempty"`
	MS    int64  `json:"ms"`
	Out   int64  `json:"out,omitempty"`
}

type lostLine struct {
	Lost int64 `json:"lost"`
	At   int64 `json:"t"`
}

const endPrefix = `{"end":`
const lostPrefix = `{"lost":`

func encodeLine(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v) // Encode ends the line.
	return b.Bytes(), err
}

// EncodeArgs renders arguments the way people read them: < and & stay as they are.
func EncodeArgs(args any) json.RawMessage {
	raw, err := encodeLine(args)
	if err != nil {
		return nil
	}
	return bytes.TrimSpace(raw)
}

// opaqueRun is the length after which text without a single space is treated as
// encoded data: its beginning tells what it was, the rest only takes space.
const opaqueRun = 1024
const opaqueKeep = 96

// Trim returns args with long strings shortened so that all strings together
// stay within budget bytes, and the number of bytes left out. Every shortened
// string says so in its own text. Keys are visited in order, so the same
// arguments always give the same record.
func Trim(args any, budget int) (any, int) {
	left, cut := budget, 0
	shorten := func(s string) string {
		keep := min(len(s), left)
		if len(s) > opaqueRun && !strings.ContainsAny(s, " \n\t") {
			keep = min(keep, opaqueKeep)
		}
		if keep == len(s) {
			left -= keep
			return s
		}
		for keep > 0 && !utf8.RuneStart(s[keep]) {
			keep--
		}
		left -= keep
		cut += len(s) - keep
		return fmt.Sprintf("%s…[%d bytes not kept]", s[:keep], len(s)-keep)
	}
	var walk func(any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case string:
			return shorten(x)
		case []string:
			out := make([]any, len(x))
			for i, item := range x {
				out[i] = shorten(item)
			}
			return out
		case []any:
			out := make([]any, len(x))
			for i, item := range x {
				out[i] = walk(item)
			}
			return out
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			out := make(map[string]any, len(x))
			for _, k := range keys {
				out[k] = walk(x[k])
			}
			return out
		}
		return v
	}
	return walk(args), cut
}
