package mcpclient

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"strconv"
	"sync/atomic"

	"github.com/megamen32/gptadmin/go-shellmcp/partialwire"
)

type progressKey struct{}

type progressListener struct {
	token    string
	send     func(partialwire.Part)
	seam     partialwire.Seam
	withheld bool
}

var progressTokens atomic.Int64

// WithProgress asks the child for the partial answers of the tools/call made
// with this context. send runs on the reading goroutine and must not block.
func WithProgress(ctx context.Context, send func(partialwire.Part)) context.Context {
	return context.WithValue(ctx, progressKey{}, &progressListener{token: "bezhands-" + strconv.FormatInt(progressTokens.Add(1), 10), send: send})
}

// ReportProgress passes on a partial answer that came another way, as the
// status of a Task.
func ReportProgress(ctx context.Context, message string) {
	if listener, ok := ctx.Value(progressKey{}).(*progressListener); ok {
		listener.send(partialwire.Part{Message: message})
	}
}

func progressFor(ctx context.Context, method string) *progressListener {
	if method != "tools/call" {
		return nil
	}
	listener, _ := ctx.Value(progressKey{}).(*progressListener)
	return listener
}

// request adds the token of this node to a copy of the parameters. The token
// of the client never gets here: the Hub answers it itself.
func (l *progressListener) request(params any) any {
	input, ok := params.(map[string]any)
	if l == nil || !ok {
		return params
	}
	meta, _ := input["_meta"].(map[string]any)
	input, meta = maps.Clone(input), maps.Clone(meta)
	if meta == nil {
		meta = map[string]any{}
	}
	meta["progressToken"] = l.token
	input["_meta"] = meta
	return input
}

// notified reports whether a notification was a partial answer to this call.
func (l *progressListener) notified(method string, params json.RawMessage, hide func(map[string]any) map[string]any) bool {
	if l == nil || method != "notifications/progress" {
		return false
	}
	var note struct {
		Token json.RawMessage `json:"progressToken"`
		partialwire.Part
	}
	if json.Unmarshal(params, &note) != nil || !responseIDMatches(note.Token, l.token) {
		return false
	}
	if hide != nil {
		text := func(value string) string {
			hidden, _ := hide(map[string]any{"message": value})["message"].(string)
			return hidden
		}
		if l.withheld = l.withheld || l.seam.Cut(note.Message, text); l.withheld {
			return true
		}
		hidden := hide(map[string]any{"message": note.Message, "_meta": note.Meta})
		note.Message, _ = hidden["message"].(string)
		note.Meta, _ = hidden["_meta"].(map[string]any)
	}
	l.send(note.Part)
	return true
}

// frameBudget bounds every event of a stream and not their sum: a server may
// send many parts before its answer, and each of them is dropped once read.
type frameBudget struct {
	io.LimitedReader
	limit int64
}

func (b *frameBudget) renew() { b.N = b.limit + 1 }

func newFrameBudget(reader io.Reader, limit int64) *frameBudget {
	return &frameBudget{io.LimitedReader{R: reader, N: limit + 1}, limit}
}
