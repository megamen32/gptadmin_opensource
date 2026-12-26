package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

type historyKey struct{}

// historyStart closes when the record of the running command is written. Both
// the effect and the final record come after it.
type historyStart chan struct{}
type historyStartKey struct{}

func waitHistoryStart(ctx context.Context) {
	if recorded, ok := ctx.Value(historyStartKey{}).(historyStart); ok {
		<-recorded
	}
}

func (s *Server) startHistory(id string, row hub.HistoryRow) error {
	if s.cfg.OutboxDir == "" || !safeReceiptID(id) || id != row.ID || row.Scope == "" || row.Created <= 0 {
		return errors.New("invalid history binding")
	}
	if err := os.MkdirAll(s.historyDir(), 0700); err != nil {
		return err
	}
	// An accepted offer can be redelivered after a crash. Never overwrite its receipt.
	if _, err := os.Stat(filepath.Join(s.historyDir(), id+".meta")); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	row.Output = hub.TaskResult{}
	row.Done = 0
	return s.writeHistoryFile(id+".meta", row)
}

func (s *Server) historyDir() string { return filepath.Join(s.cfg.OutboxDir, "history") }

// historyQuotaFloor protects fresh receipts from quota eviction. Mandatory data
// (spills, pending receipts, audit) can keep the node over budget permanently;
// without a floor every completed job's receipt was deleted on the next 15 s
// cleanup, and the caller's follow-up read failed with owner_unavailable.
const historyQuotaFloor = time.Hour

// quotaMayEvictHistory reports whether the storage quota alone may remove an
// unexpired receipt: only when over budget and the receipt is older than the floor.
func quotaMayEvictHistory(now, modified time.Time, over int64) bool {
	return over > 0 && modified.Before(now.Add(-historyQuotaFloor))
}

// Reclaim only history pairs. Pending delivery and replay journals have their
// own lifetimes. Keep at most one directory batch of quota candidates in RAM.
func (s *Server) pruneHistory(ctx context.Context, now time.Time) error {
	s.historyCleanupMu.Lock()
	defer s.historyCleanupMu.Unlock()
	s.callbackMu.Lock()
	ttl := s.cfg.SpoolRetention
	s.callbackMu.Unlock()
	if s.cfg.OutboxDir == "" || ttl <= 0 {
		return nil
	}
	dir, err := os.Open(s.historyDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	over := s.storage.historyOver.Load()
	initial := over
	type candidate struct {
		id       string
		modified time.Time
		size     int64
	}
	remove := func(c candidate) error {
		s.callbackMu.Lock()
		active := s.callbackCancels[c.id] != nil
		s.callbackMu.Unlock()
		if _, detached := s.detachedPending.Load(c.id); active || detached {
			return nil
		}
		base := filepath.Join(s.historyDir(), c.id)
		for _, suffix := range []string{".result", ".meta"} {
			if err := os.Remove(base + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		over -= c.size
		return nil
	}
	const batch = 128
	var oldest []candidate
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		entries, readErr := dir.ReadDir(batch)
		for _, entry := range entries {
			id, ok := strings.CutSuffix(entry.Name(), ".meta")
			if !ok {
				id, ok = strings.CutSuffix(entry.Name(), ".result")
				if !ok || !safeReceiptID(id) {
					continue
				}
				if _, err := os.Stat(filepath.Join(s.historyDir(), id+".meta")); err == nil {
					over -= s.pruneAnswer(id, entry, now, ttl)
					continue
				} else if !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
			if !safeReceiptID(id) || !entry.Type().IsRegular() {
				continue
			}
			info, err := entry.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			expired := info.ModTime().Before(now.Add(-ttl))
			if !expired && !quotaMayEvictHistory(now, info.ModTime(), over) {
				continue
			}
			c := candidate{id, info.ModTime(), info.Size()}
			if strings.HasSuffix(entry.Name(), ".meta") {
				if result, err := os.Stat(filepath.Join(s.historyDir(), id+".result")); err == nil {
					c.size += result.Size()
				} else if !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
			if expired {
				if err := remove(c); err != nil {
					return err
				}
				continue
			}
			i := sort.Search(len(oldest), func(i int) bool { return oldest[i].modified.After(c.modified) })
			if i < batch {
				oldest = append(oldest, c)
				copy(oldest[i+1:], oldest[i:])
				oldest[i] = c
				oldest = oldest[:min(batch, len(oldest))]
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	// Over the quota the text of old answers goes first, receipts only after it.
	for i, c := range oldest {
		if over <= 0 {
			break
		}
		if c.size <= keptWholeBytes {
			continue
		}
		if freed, err := s.deleteAnswer(c.id); err == nil && freed > 0 {
			over -= freed
			oldest[i].size -= freed
		}
	}
	for _, c := range oldest {
		if over <= 0 {
			break
		}
		if err := remove(c); err != nil {
			return err
		}
	}
	if initial > 0 && over < initial {
		return s.enforceStorage(ctx)
	}
	return nil
}

func (s *Server) writeHistoryFile(name string, value any) error {
	file, err := s.sealHistoryFile(name, value)
	if err != nil {
		return err
	}
	return writeDurableFiles(s.historyDir(), file)
}

func (s *Server) sealHistoryFile(name string, value any) (durableFile, error) {
	a, err := s.handoffCipher()
	if err != nil {
		return durableFile{}, err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return durableFile{}, err
	}
	nonce := make([]byte, a.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return durableFile{}, err
	}
	return durableFile{name, a.Seal(nonce, nonce, raw, []byte("history/"+name))}, nil
}

func (s *Server) readHistoryFile(name string, value any) error {
	a, err := s.handoffCipher()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(s.historyDir(), name))
	if err != nil {
		return err
	}
	n := a.NonceSize()
	if len(data) < n {
		return io.ErrUnexpectedEOF
	}
	raw, err := a.Open(nil, data[:n], data[n:], []byte("history/"+name))
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, value)
}

// Publish metadata last. ACK cleanup of the delivery outbox cannot remove it.
func (s *Server) saveHistory(row hub.HistoryRow, out hub.TaskResult) error {
	if s.cfg.OutboxDir == "" || !safeReceiptID(row.ID) || row.Scope == "" {
		return errors.New("invalid history binding")
	}
	if err := os.MkdirAll(s.historyDir(), 0700); err != nil {
		return err
	}
	if out.Portable != nil {
		out.Result = out.Portable
		out.SealedOutput = nil
	}
	if len(out.SealedOutput) > 0 {
		return errPortableUnavailable
	}
	out = s.protectReceipt(out)
	row.Done = float64(time.Now().UnixNano()) / 1e9
	result, err := s.sealHistoryFile(row.ID+".result", out)
	if err != nil {
		return err
	}
	row.Output = hub.TaskResult{}
	if out.Error != nil {
		row.Output.Error = true
	}
	meta, err := s.sealHistoryFile(row.ID+".meta", row)
	if err != nil {
		return err
	}
	return writeDurableFiles(s.historyDir(), result, meta)
}

func historyBefore(a, b hub.HistoryRow) bool {
	return a.Created > b.Created || a.Created == b.Created && a.ID > b.ID
}

func (s *Server) historyRows(q hub.HistoryQuery, key []byte, cutoff float64) ([]hub.HistoryRow, error) {
	if q.Limit < 1 || q.Limit > 200 || q.Scope == "" {
		return nil, errors.New("invalid history query")
	}
	var rows []hub.HistoryRow
	visit := func(id string) error {
		if !safeReceiptID(id) {
			return errors.New("invalid task ID")
		}
		var row hub.HistoryRow
		if err := s.readHistoryFile(id+".meta", &row); err != nil {
			return err
		}
		if row.ID != id {
			return errors.New("history binding mismatch")
		}
		if q.Scope != "*" && row.Scope != q.Scope {
			return nil
		}
		if row.Done > 0 && row.Done < cutoff {
			if q.ID != "" {
				return errors.New("history expired")
			}
			return nil
		}
		if q.BeforeID != "" && !historyBefore(hub.HistoryRow{Created: q.Before, ID: q.BeforeID}, row) {
			return nil
		}
		if row.Done == 0 {
			s.callbackMu.Lock()
			active := s.callbackCancels[id] != nil
			s.callbackMu.Unlock()
			if _, detached := s.detachedPending.Load(id); !active && !detached {
				return errors.New("executor outcome unavailable")
			}
		} else if q.ID != "" {
			var out hub.TaskResult
			if err := s.readHistoryFile(id+".result", &out); err != nil {
				return err
			}
			if out.ID != id {
				return errors.New("history binding mismatch")
			}
			if out.Result != nil {
				sealed, err := resealShellReceipt(key, id, out)
				if err != nil {
					return err
				}
				out = sealed
			}
			row.Output = out
		}
		i := sort.Search(len(rows), func(i int) bool { return historyBefore(row, rows[i]) })
		if i < q.Limit {
			rows = append(rows, hub.HistoryRow{})
			copy(rows[i+1:], rows[i:])
			rows[i] = row
			rows = rows[:min(len(rows), q.Limit)]
		}
		return nil
	}
	if q.ID != "" {
		err := visit(q.ID)
		return rows, err
	}
	dir, err := os.Open(s.historyDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	for {
		names, err := dir.Readdirnames(q.Limit)
		for _, name := range names {
			if id, ok := strings.CutSuffix(name, ".meta"); ok {
				if e := visit(id); e != nil {
					return nil, e
				}
			}
		}
		if err == io.EOF {
			return rows, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// ReadExactLocalHistory is a trusted in-process adapter for the owning Hub.
// It exposes neither a new endpoint nor queue admission. Retention and
// deletion are evaluated on the original spool, not from a snapshot.
func (s *Server) ReadExactLocalHistory(id, scope string, key []byte) ([]byte, error) {
	if id == "" || scope == "" {
		return nil, errors.New("exact history identity and scope are required")
	}
	s.callbackMu.Lock()
	ttl := s.cfg.SpoolRetention
	s.callbackMu.Unlock()
	rows, err := s.historyRows(hub.HistoryQuery{ID: id, Scope: scope, Limit: 1}, key,
		float64(time.Now().Add(-ttl).Unix()))
	if err != nil {
		return nil, err
	}
	if len(rows) == 1 && rows[0].Done <= 0 {
		return nil, errors.New("exact completed receipt is unavailable")
	}
	return json.Marshal(rows)
}

func (s *Server) answerHistory(ctx context.Context, q hub.QueueJob) {
	s.callbackMu.Lock()
	ttl := s.cfg.SpoolRetention
	s.callbackMu.Unlock()
	rows, err := s.historyRows(*q.History, q.OutputKey, float64(time.Now().Add(-ttl).Unix()))
	if e := s.hub.PostHistory(ctx, s.cfg.Name, q.ID, rows, err != nil); e != nil {
		log.Printf("history response: %v", e)
	}
}
