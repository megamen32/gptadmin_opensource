package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
	"github.com/megamen32/gptadmin/go-shellmcp/logrotate"
)

const (
	auditInterval = 10 * time.Minute
	// auditReadRate leaves most of a slow disk to the commands.
	auditReadRate = 1 << 20
	// outputSettle gives recovery after a start time to store the receipts of
	// commands that finished without this process.
	outputSettle = 10 * time.Minute
)

var processStarted = time.Now()

// auditRoom is the share of the storage limit for the compressed execution
// audit; auditSegment is how large the open file grows before it is compressed.
func auditRoom(limit int64) int64    { return limit / 5 }
func auditSegment(limit int64) int64 { return min(max(limit/16, 64<<10), 32<<20) }

// auditLoop is apart from the walks: the first compression of a large old audit
// takes long at auditReadRate, and the quota must not wait for it.
func (s *Server) auditLoop(ctx context.Context) {
	ticker := time.NewTicker(auditInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.pruneAudit(ctx, time.Now()); err != nil && ctx.Err() == nil {
				log.Printf("executor audit rotation: %v", err)
			}
		}
	}
}

func (s *Server) pruneAudit(ctx context.Context, now time.Time) error {
	if s.cfg.AuditLog == "" || !s.limitsKnown() {
		return nil
	}
	limit, err := s.storageAllowance()
	if err != nil {
		return err
	}
	_, err = s.auditLog.Rotate(now, auditSegment(limit))
	return errors.Join(err, logrotate.Compact(ctx, s.cfg.AuditLog, now, auditRoom(limit), auditReadRate))
}

// pruneOutput deletes output files of finished commands after the term of an
// answer of their size. A file that a running command or an undelivered receipt
// needs stays, however old it is.
func (s *Server) pruneOutput(ctx context.Context, now time.Time) error {
	s.callbackMu.Lock()
	full := s.cfg.SpoolRetention
	s.callbackMu.Unlock()
	if s.cfg.SpillDir == "" || full <= 0 || !s.limitsKnown() || now.Sub(processStarted) < outputSettle {
		return nil
	}
	expired := map[string]bool{}
	walkFlat(ctx, s.cfg.SpillDir, func(entry os.DirEntry) {
		if !isOutputFile(entry.Name()) || !entry.Type().IsRegular() {
			return
		}
		if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) >= answerTerm(full, info.Size()) && !outputInUse(entry.Name()) {
			expired[entry.Name()] = true
		}
	})
	if len(expired) == 0 || ctx.Err() != nil {
		return ctx.Err()
	}
	for _, dir := range []string{s.cfg.OutboxDir, outboxDeadDir(s.cfg.OutboxDir)} {
		if err := keepReferenced(ctx, dir, expired); err != nil {
			return err // unread receipts may need any of the files
		}
	}
	var err error
	for name := range expired {
		if e := os.Remove(filepath.Join(s.cfg.SpillDir, name)); e != nil && !errors.Is(e, os.ErrNotExist) {
			err = errors.Join(err, e)
		}
	}
	return err
}

// Output files are named <nanoseconds>-<pid>.stdout by shell.Run.
func isOutputFile(name string) bool {
	stem, ok := strings.CutSuffix(name, ".stdout")
	if !ok {
		stem, ok = strings.CutSuffix(name, ".stderr")
	}
	at, pid, both := strings.Cut(stem, "-")
	return ok && both && digits(at) && digits(pid)
}

func processAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	defer p.Release()
	if runtime.GOOS == "windows" {
		return true // FindProcess has opened it
	}
	err = p.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, os.ErrPermission)
}

func digits(text string) bool {
	return text != "" && strings.Trim(text, "0123456789") == ""
}

// outputInUse is true while the process that writes the file may be running: a
// quiet command does not touch its file for days.
func outputInUse(name string) bool {
	at, rest, _ := strings.Cut(name, "-")
	pid, _, _ := strings.Cut(rest, ".")
	nanoseconds, _ := strconv.ParseInt(at, 10, 64)
	id, _ := strconv.Atoi(pid)
	if id == os.Getpid() {
		return nanoseconds >= processStarted.UnixNano() && shell.OutputOpen(name)
	}
	return processAlive(id)
}

// keepReferenced removes from names every file that a receipt in dir mentions.
func keepReferenced(ctx context.Context, dir string, names map[string]bool) error {
	if dir == "" {
		return nil
	}
	var failed error
	err := walkFlat(ctx, dir, func(entry os.DirEntry) {
		if !strings.HasSuffix(entry.Name(), ".json") || !entry.Type().IsRegular() || failed != nil {
			return
		}
		f, err := os.Open(filepath.Join(dir, entry.Name()))
		if errors.Is(err, os.ErrNotExist) {
			return // delivered meanwhile
		}
		if err != nil {
			failed = err
			return
		}
		defer f.Close()
		failed = eachOutputName(f, func(name string) { delete(names, name) })
	})
	return errors.Join(err, failed)
}

// eachOutputName finds the names of output files in a stream of any length.
func eachOutputName(r io.Reader, found func(string)) error {
	buf := make([]byte, 0, 64<<10)
	for {
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		for _, suffix := range []string{".stdout", ".stderr"} {
			for rest := buf; ; {
				i := bytes.Index(rest, []byte(suffix))
				if i < 0 {
					break
				}
				start := i
				for start > 0 && (rest[start-1] == '-' || rest[start-1] >= '0' && rest[start-1] <= '9') {
					start--
				}
				found(string(rest[start : i+len(suffix)]))
				rest = rest[i+len(suffix):]
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		const longest = 64 // a name cut by the end of the buffer
		if len(buf) > longest {
			buf = buf[:copy(buf[:longest], buf[len(buf)-longest:])]
		}
	}
}

func walkFlat(ctx context.Context, dir string, visit func(os.DirEntry)) error {
	f, err := os.Open(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		entries, err := f.ReadDir(128)
		for _, entry := range entries {
			visit(entry)
		}
		if err == io.EOF {
			return nil
		}
		if err = errors.Join(err, ctx.Err()); err != nil {
			return err
		}
	}
}
