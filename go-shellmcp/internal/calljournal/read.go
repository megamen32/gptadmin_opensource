package calljournal

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// startLag is how much older than its file a call may be: records wait in memory
// while the disk does not answer.
const startLag = int64(time.Hour / time.Millisecond)

const segmentTime = "20060102T150405.000Z"

// MaxPage bounds one answer.
const MaxPage = 200

// toEnd stands for "from the last block or line of a file".
const toEnd = 1 << 30

// maxCarried bounds the endings remembered in a cursor. They belong to calls
// that were running at the page boundary, so there are normally only a few.
const maxCarried = 200

type Query struct {
	// Scope is the owner of the calls; "*" reads everybody's.
	Scope string
	// IDs limits the page to exact calls.
	IDs        []string
	Connection string
	Session    string
	Tool       string
	// Text is looked for in the recorded line, ignoring letter case.
	Text   string
	Failed bool
	// Since and Until are Unix milliseconds of the start of a call.
	Since, Until int64
	Limit        int
	Cursor       string
}

type Entry struct {
	Call
	End *Outcome `json:"outcome,omitempty"`
}

type Page struct {
	Calls []Entry
	// Next continues to older calls. Empty means there is nothing older.
	Next string
	// Lost counts records the journal had to skip in the part it read.
	Lost int64
	// Oldest is how far back this read looked, in Unix milliseconds.
	Oldest int64
}

type segment struct {
	name     string
	size     int64
	start    int64
	modified int64
}

func listSegments(dir string) ([]segment, error) {
	entries, err := os.ReadDir(dir) // Sorted by name, which is by time.
	if err != nil {
		return nil, err
	}
	var out []segment
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), segmentPrefix)
		if !ok || !strings.HasSuffix(rest, segmentSuffix) || !e.Type().IsRegular() || len(rest) < len(segmentTime) {
			continue
		}
		start, err := time.Parse(segmentTime, rest[:len(segmentTime)])
		if err != nil {
			continue
		}
		if info, err := e.Info(); err == nil {
			out = append(out, segment{e.Name(), info.Size(), start.UnixMilli(), info.ModTime().UnixMilli()})
		}
	}
	return out, nil
}

// Size is the space all files take now.
func Size(dir string) int64 {
	segments, _ := listSegments(dir)
	var total int64
	for _, s := range segments {
		total += s.size
	}
	return total
}

// cursor names the next line to read, going back in time.
type cursor struct {
	File  string    `json:"f"`
	Block int       `json:"b"`
	Line  int       `json:"l"`
	Ends  []Outcome `json:"e,omitempty"`
}

func (c cursor) encode() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeCursor(s string) (cursor, error) {
	var c cursor
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(raw, &c) != nil || c.File == "" || c.File != filepath.Base(c.File) || c.Block < 0 || c.Line < 0 || len(c.Ends) > maxCarried {
		return c, errors.New("invalid journal cursor")
	}
	return c, nil
}

// Read returns the newest matching calls first. It holds one block in memory,
// whatever the size of the journal, and stops with a cursor when ctx ends.
func Read(ctx context.Context, dir string, q Query) (Page, error) {
	if q.Limit < 1 || q.Limit > MaxPage || q.Scope == "" {
		return Page{}, errors.New("invalid journal query")
	}
	at := cursor{}
	if q.Cursor != "" {
		var err error
		if at, err = decodeCursor(q.Cursor); err != nil {
			return Page{}, err
		}
	}
	segments, err := listSegments(dir)
	if errors.Is(err, os.ErrNotExist) {
		return Page{}, nil
	}
	if err != nil {
		return Page{}, err
	}
	m := newMatcher(q, at.Ends)
	page := Page{}
	for i := len(segments) - 1; i >= 0; i-- {
		s := segments[i]
		if at.File != "" && s.name > at.File || q.Until > 0 && s.start > q.Until+startLag || q.Since > 0 && s.modified < q.Since {
			continue
		}
		block, line := toEnd, toEnd
		if s.name == at.File {
			block, line = at.Block, at.Line
		}
		offsets, err := blockOffsets(ctx, filepath.Join(dir, s.name), block)
		if errors.Is(err, os.ErrNotExist) {
			continue // Removed to stay within the limit.
		}
		if err != nil {
			return m.finish(page, cursor{File: s.name, Block: block, Line: line})
		}
		for b := len(offsets) - 1; b >= 0; b-- {
			lines := readBlock(filepath.Join(dir, s.name), offsets[b])
			n := len(lines) - 1
			if b == block {
				n = min(n, line)
			}
			for ; n >= 0; n-- {
				if len(page.Calls) == q.Limit {
					return m.finish(page, cursor{File: s.name, Block: b, Line: n})
				}
				m.line(&page, lines[n])
			}
			if ctx.Err() != nil {
				if b > 0 {
					return m.finish(page, cursor{File: s.name, Block: b - 1, Line: toEnd})
				}
				if i > 0 {
					return m.finish(page, cursor{File: segments[i-1].name, Block: toEnd, Line: toEnd})
				}
			}
		}
	}
	return page, nil
}

// blockOffsets finds where each gzip member starts, up to and including member
// last. A torn tail ends the list.
func blockOffsets(ctx context.Context, path string, last int) ([]int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	counted := &countingReader{r: f}
	in := bufio.NewReaderSize(counted, 32<<10)
	var offsets []int64
	var gz *gzip.Reader
	for len(offsets) <= last {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		start := counted.n - int64(in.Buffered())
		if _, err := in.Peek(1); err != nil {
			break
		}
		if gz == nil {
			gz, err = gzip.NewReader(in)
		} else {
			err = gz.Reset(in)
		}
		if err != nil {
			break
		}
		gz.Multistream(false)
		offsets = append(offsets, start)
		if _, err := io.Copy(io.Discard, gz); err != nil {
			break
		}
	}
	return offsets, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// readBlock returns the whole lines of one member. The last member may still be
// written or may have been cut by a power failure: its complete lines count.
func readBlock(path string, offset int64) [][]byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil
	}
	gz, err := gzip.NewReader(bufio.NewReaderSize(f, 32<<10))
	if err != nil {
		return nil
	}
	gz.Multistream(false)
	data, _ := io.ReadAll(io.LimitReader(gz, blockBytes+queueBytes))
	end := bytes.LastIndexByte(data, '\n')
	if end < 0 {
		return nil
	}
	return bytes.Split(data[:end], []byte("\n"))
}

type matcher struct {
	q    Query
	ids  [][]byte
	text []byte
	ends map[string]Outcome
	seen map[string]bool
}

func newMatcher(q Query, carried []Outcome) *matcher {
	m := &matcher{q: q, ends: map[string]Outcome{}, seen: map[string]bool{}}
	for _, o := range carried {
		m.ends[o.ID] = o
	}
	for _, id := range q.IDs {
		m.ids = append(m.ids, []byte(id))
	}
	if q.Text != "" {
		if raw, err := encodeLine(q.Text); err == nil {
			raw = bytes.ToLower(bytes.TrimSpace(raw))
			m.text = raw[1 : len(raw)-1]
		}
	}
	return m
}

// line takes records newest first, so the ending of a call always comes before
// its request.
func (m *matcher) line(page *Page, line []byte) {
	if bytes.HasPrefix(line, []byte(endPrefix)) {
		if len(m.ids) > 0 && !containsAny(line, m.ids) {
			return
		}
		var o Outcome
		if json.Unmarshal(line, &o) == nil && o.ID != "" {
			if _, newer := m.ends[o.ID]; !newer {
				m.ends[o.ID] = o
			}
		}
		return
	}
	if bytes.HasPrefix(line, []byte(lostPrefix)) {
		var l lostLine
		if json.Unmarshal(line, &l) == nil {
			page.Lost += l.Lost
		}
		return
	}
	if len(m.ids) > 0 && !containsAny(line, m.ids) {
		return
	}
	var c Call
	if json.Unmarshal(line, &c) != nil || c.ID == "" {
		return
	}
	page.Oldest = c.At
	end, ended := m.ends[c.ID]
	delete(m.ends, c.ID)
	if m.seen[c.ID] || !m.wanted(c, line, end, ended) {
		return
	}
	m.seen[c.ID] = true // A redelivered request is recorded twice.
	e := Entry{Call: c}
	if ended {
		e.End = &end
	}
	page.Calls = append(page.Calls, e)
}

func (m *matcher) wanted(c Call, line []byte, end Outcome, ended bool) bool {
	q := m.q
	switch {
	case q.Scope != "*" && c.Scope != q.Scope,
		len(q.IDs) > 0 && !slices.Contains(q.IDs, c.ID),
		q.Connection != "" && c.Connection != q.Connection,
		q.Session != "" && c.Session != q.Session,
		q.Tool != "" && c.Tool != q.Tool,
		q.Since > 0 && c.At < q.Since,
		q.Until > 0 && c.At > q.Until,
		q.Failed && !(ended && end.Failed()):
		return false
	}
	return len(m.text) == 0 || bytes.Contains(bytes.ToLower(line), m.text)
}

// Failed reports whether the call ended badly.
func (o Outcome) Failed() bool { return o.Error != "" || o.Code != nil && *o.Code != 0 }

func containsAny(line []byte, needles [][]byte) bool {
	return slices.ContainsFunc(needles, func(n []byte) bool { return bytes.Contains(line, n) })
}

func (m *matcher) finish(page Page, next cursor) (Page, error) {
	for _, o := range m.ends {
		if len(next.Ends) == maxCarried {
			break
		}
		next.Ends = append(next.Ends, o)
	}
	page.Next = next.encode()
	return page, nil
}
