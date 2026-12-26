package calljournal

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/storagebudget"
)

const (
	// A block is one gzip member. It bounds what a reader holds in memory and
	// what a power cut can damage.
	blockBytes = 256 << 10
	// Records wait here while the disk is busy. A disk that stopped makes the
	// journal skip records and say how many; it never makes a command wait.
	queueBytes = 1 << 20
	// flushEvery is how long a finished line may stay in memory.
	flushEvery = time.Second
	// idleAfter closes the block and frees the compressor of a quiet machine.
	idleAfter  = 5 * time.Minute
	retryAfter = 5 * time.Second
	closeWait  = 2 * time.Second

	maxSegmentBytes = 2 << 20
	minSegmentBytes = 64 << 10
)

// Journal writes from one goroutine. A nil Journal is a valid no-op.
type Journal struct {
	dir     string
	limit   atomic.Int64
	enabled atomic.Bool

	mu     sync.Mutex
	queue  [][]byte
	queued int
	lost   int64
	closed bool

	wake    chan struct{}
	flushes chan chan struct{}
	stop    chan struct{}
	done    chan struct{}
}

// Open starts the writer; limit 0 or less means AutoLimit. It touches no file, so a stopped disk cannot delay
// the start of the executor either.
func Open(dir string, limit int64) *Journal {
	if dir == "" {
		return nil
	}
	j := &Journal{dir: dir, wake: make(chan struct{}, 1), flushes: make(chan chan struct{}, 4),
		stop: make(chan struct{}), done: make(chan struct{})}
	j.limit.Store(limit)
	j.enabled.Store(true)
	go j.write()
	return j
}

func (j *Journal) Dir() string {
	if j == nil {
		return ""
	}
	return j.dir
}

// SetLimit changes the space for all files together; it applies when the next
// file starts and at once when the limit became smaller.
func (j *Journal) SetLimit(limit int64) {
	if j != nil && j.limit.Swap(limit) != limit {
		j.signal()
	}
}

// Limit is the chosen space, 0 when it is automatic.
func (j *Journal) Limit() int64 {
	if j == nil {
		return 0
	}
	return j.limit.Load()
}

// AutoLimit is the space used when nobody chose one: 250 MB, or 2.5% of a small
// disk. Measured on a busy server it is months of calls.
func AutoLimit(dir string) int64 {
	budget, err := storagebudget.FilesystemLimit(dir)
	if err != nil {
		return 8 << 20
	}
	return max(budget/2, 2*minSegmentBytes)
}

// space reads the disk size for an automatic limit, so only the writer calls it.
func (j *Journal) space() int64 {
	if limit := j.limit.Load(); limit > 0 {
		return limit
	}
	return AutoLimit(j.dir)
}

// SetEnabled turns recording off and on. Existing files stay readable.
func (j *Journal) SetEnabled(on bool) {
	if j != nil {
		j.enabled.Store(on)
	}
}

func (j *Journal) Enabled() bool { return j != nil && j.enabled.Load() }

func (j *Journal) Start(c Call)  { j.add(c) }
func (j *Journal) End(o Outcome) { j.add(o) }

func (j *Journal) add(v any) {
	if !j.Enabled() {
		return
	}
	line, err := encodeLine(v)
	if err != nil {
		return
	}
	j.mu.Lock()
	switch {
	case j.closed:
	case j.queued+len(line) > queueBytes:
		j.lost++
	default:
		j.queue = append(j.queue, line)
		j.queued += len(line)
	}
	j.mu.Unlock()
	j.signal()
}

func (j *Journal) signal() {
	select {
	case j.wake <- struct{}{}:
	default:
	}
}

// Flush makes everything recorded so far readable, or gives up with ctx.
func (j *Journal) Flush(ctx context.Context) {
	if j == nil {
		return
	}
	reply := make(chan struct{})
	select {
	case j.flushes <- reply:
	case <-j.done:
		return
	case <-ctx.Done():
		return
	}
	select {
	case <-reply:
	case <-j.done:
	case <-ctx.Done():
	}
}

// Close writes what is queued. A stopped disk does not hold it longer than
// closeWait.
func (j *Journal) Close() {
	if j == nil {
		return
	}
	j.mu.Lock()
	already := j.closed
	j.closed = true
	j.mu.Unlock()
	if !already {
		close(j.stop)
	}
	select {
	case <-j.done:
	case <-time.After(closeWait):
	}
}

func (j *Journal) take() ([][]byte, int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	batch, lost := j.queue, j.lost
	j.queue, j.queued, j.lost = nil, 0, 0
	return batch, lost
}

func (j *Journal) dropped(n int64) {
	j.mu.Lock()
	j.lost += n
	j.mu.Unlock()
}

func (j *Journal) write() {
	defer close(j.done)
	w := segmentWriter{journal: j}
	defer w.close()
	timer := time.NewTimer(idleAfter)
	defer timer.Stop()
	var retryAt time.Time
	drain := func() {
		if time.Now().Before(retryAt) {
			return
		}
		batch, lost := j.take()
		if lost > 0 {
			if line, err := encodeLine(lostLine{lost, time.Now().UnixMilli()}); err == nil {
				batch = append(batch, line)
			}
		}
		for i, line := range batch {
			if err := w.append(line); err != nil {
				w.abandon()
				j.dropped(int64(len(batch) - i))
				retryAt = time.Now().Add(retryAfter)
				return
			}
		}
		if err := w.flush(); err != nil {
			w.abandon()
			retryAt = time.Now().Add(retryAfter)
		}
	}
	limit := j.limit.Load()
	j.prune(j.space())
	for {
		select {
		case <-j.stop:
			retryAt = time.Time{}
			drain()
			return
		case reply := <-j.flushes:
			drain()
			close(reply)
		case <-j.wake:
			// Let neighbouring lines share one compressed block.
			select {
			case <-time.After(flushEvery):
			case reply := <-j.flushes:
				drain()
				close(reply)
				continue
			case <-j.stop:
				retryAt = time.Time{}
				drain()
				return
			}
			if now := j.limit.Load(); now != limit {
				if limit = now; w.file != nil {
					w.close()
				}
				j.prune(j.space())
			}
			drain()
			timer.Reset(idleAfter)
		case <-timer.C:
			w.idle()
		}
	}
}

// segmentWriter owns the open file. Only the writer goroutine uses it.
type segmentWriter struct {
	journal *Journal
	file    *os.File
	gz      *gzip.Writer
	size    int64 // compressed bytes in file
	full    int64 // compressed bytes after which the next file starts
	block   int   // plain bytes in the open block, 0 when none is open
	serial  int
}

func (w *segmentWriter) Write(p []byte) (int, error) {
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func segmentBytes(limit int64) int64 {
	return min(maxSegmentBytes, max(minSegmentBytes, limit/8))
}

const segmentPrefix, segmentSuffix = "calls-", ".jsonl.gz"

func (w *segmentWriter) open() error {
	limit := w.journal.space()
	w.full = segmentBytes(limit)
	if err := os.MkdirAll(w.journal.dir, 0o700); err != nil {
		return err
	}
	w.journal.prune(limit - w.full)
	w.serial++
	name := fmt.Sprintf("%s%s-%d-%04d%s", segmentPrefix, time.Now().UTC().Format(segmentTime), os.Getpid(), w.serial, segmentSuffix)
	f, err := os.OpenFile(filepath.Join(w.journal.dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	w.file, w.size, w.block = f, 0, 0
	return nil
}

func (w *segmentWriter) append(line []byte) error {
	if w.file == nil {
		if err := w.open(); err != nil {
			return err
		}
	}
	if w.gz == nil {
		w.gz = gzip.NewWriter(w)
	}
	if _, err := w.gz.Write(line); err != nil {
		return err
	}
	if w.block += len(line); w.block >= blockBytes {
		if err := w.endBlock(); err != nil {
			return err
		}
		if w.size >= w.full {
			w.close()
		}
	}
	return nil
}

func (w *segmentWriter) flush() error {
	if w.block == 0 {
		return nil
	}
	if err := w.gz.Flush(); err != nil {
		return err
	}
	if w.size >= w.full {
		w.close()
	}
	return nil
}

// endBlock finishes the gzip member and gives the disk time to store it now
// rather than in the middle of a command.
func (w *segmentWriter) endBlock() error {
	if w.block == 0 {
		return nil
	}
	err := w.gz.Close()
	w.block = 0
	w.gz.Reset(w)
	return errors.Join(err, w.file.Sync())
}

func (w *segmentWriter) idle() {
	if w.file != nil && w.endBlock() != nil {
		w.abandon()
	}
	w.gz = nil
}

func (w *segmentWriter) close() {
	if w.file == nil {
		return
	}
	_ = w.endBlock()
	_ = w.file.Close()
	w.file = nil
}

// abandon leaves a file that failed as it is: its complete part stays readable.
func (w *segmentWriter) abandon() {
	if w.file != nil {
		_ = w.file.Close()
	}
	w.file, w.gz, w.block = nil, nil, 0
}

// prune removes the oldest files until the rest fits.
func (j *Journal) prune(limit int64) {
	segments, err := listSegments(j.dir)
	if err != nil {
		return
	}
	var total int64
	for _, s := range segments {
		total += s.size
	}
	for _, s := range segments {
		if total <= limit {
			return
		}
		if os.Remove(filepath.Join(j.dir, s.name)) == nil {
			total -= s.size
		}
	}
}
