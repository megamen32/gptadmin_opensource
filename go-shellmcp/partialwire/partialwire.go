// Package partialwire is what a node tells the Hub about a call that is still
// running: the parts a child server has answered so far. They are a preview
// with a fixed size. The final answer repeats everything, so parts may be lost.
package partialwire

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// Part is one notifications/progress of a server.
type Part struct {
	Message  string         `json:"message,omitempty"`
	Progress float64        `json:"progress"`
	Total    float64        `json:"total,omitempty"`
	Meta     map[string]any `json:"_meta,omitempty"`
}

// Batch holds the newest parts within a limit and counts the ones it let go.
type Batch struct {
	Parts   []Part `json:"parts"`
	Dropped int    `json:"dropped,omitempty"`
	sizes   []int
	size    int
}

// Size is the memory the batch holds, near enough to budget it.
func (b *Batch) Size() int { return b.size }

// Add keeps the batch within the limit. A part whose structured data is too
// large keeps its text; a text that is too large keeps its end.
func (b *Batch) Add(part Part, limit int) {
	size := partSize(part)
	if size > limit && part.Meta != nil {
		part.Meta = nil
		size = partSize(part)
	}
	if size > limit {
		part.Message = End(part.Message, limit/2)
		size = partSize(part)
	}
	b.Parts, b.sizes, b.size = append(b.Parts, part), append(b.sizes, size), b.size+size
	first := 0
	for b.size > limit && first < len(b.Parts)-1 {
		b.size -= b.sizes[first]
		b.Parts[first] = Part{}
		first++
	}
	b.Parts, b.sizes, b.Dropped = b.Parts[first:], b.sizes[first:], b.Dropped+first
}

// Text joins the parts for a client that reads them when it polls.
func (b *Batch) Text(limit int) string {
	lines := make([]string, 0, len(b.Parts))
	for _, part := range b.Parts {
		if part.Message != "" {
			lines = append(lines, part.Message)
		}
	}
	text := strings.Join(lines, "\n")
	if b.Dropped > 0 && text != "" && len(text) <= limit {
		return "…\n" + text
	}
	return End(text, limit)
}

func partSize(part Part) int {
	size := len(part.Message) + 64
	if part.Meta != nil {
		data, _ := json.Marshal(part.Meta)
		size += len(data)
	}
	return size
}

// End keeps the last bytes of a text without cutting a character.
func End(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	at := len(text) - limit
	for at < len(text) && !utf8.RuneStart(text[at]) {
		at++
	}
	return "…" + text[at:]
}

// seamBytes is longer than any private key, the longest value worth hiding.
const seamBytes = 4 << 10

// Seam remembers the end of a stream to notice a secret that is cut between
// parts, each of which looks harmless alone.
type Seam struct{ tail string }

// Size is the memory the seam holds.
func (s *Seam) Size() int { return len(s.tail) }

// Cut reports that this text completes a value that clean would have hidden.
// The rest of such a stream must not be shown.
func (s *Seam) Cut(text string, clean func(string) string) bool {
	joined := clean(s.tail + text)
	if joined != clean(s.tail)+clean(text) {
		return true
	}
	// A plain slice would keep the whole message alive.
	s.tail = strings.Clone(joined[max(0, len(joined)-seamBytes):])
	return false
}
