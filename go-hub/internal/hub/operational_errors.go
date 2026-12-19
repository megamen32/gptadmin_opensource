package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gofrs/flock"
)

const operationalRequestIDHeader = "X-GPTAdmin-Request-ID"
const operationalErrorFile = "errors.jsonl"
const operationalPreviousFile = "errors.previous.jsonl"
const operationalLockFile = ".lock"
const operationalDefaultSegment int64 = 8 << 20

type operationalFailure struct {
	Stage  string
	Reason string
}

type operationalErrorRecord struct {
	Time      time.Time `json:"time"`
	Service   string    `json:"service"`
	Stage     string    `json:"stage"`
	Reason    string    `json:"reason"`
	Status    int       `json:"status"`
	RequestID string    `json:"request_id"`
}

type operationalErrorStore struct {
	dir          string
	segmentBytes int64
	now          func() time.Time
	failedWrites atomic.Uint64
	nextWarning  atomic.Int64
}

func operationalSegmentBytes(raw string) (int64, bool) {
	if raw == "" {
		return operationalDefaultSegment, true
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 64<<10 || n > 64<<20 {
		return operationalDefaultSegment, false
	}
	return n, true
}

func operationalRecord(at time.Time, localID string, status int, failure operationalFailure) (operationalErrorRecord, bool) {
	if !isW3CTraceID(localID) {
		return operationalErrorRecord{}, false
	}
	stage, reason := "http_ingress", "http_server_error"
	if failure.Stage == "writer_bearer_admission" {
		if status != 409 && status != 429 && (status < 500 || status > 599) {
			return operationalErrorRecord{}, false
		}
		stage, reason = "writer_bearer_admission", "unspecified"
		switch nodeBearerUnavailableReason(failure.Reason) {
		case nodeBearerReasonState, nodeBearerReasonCapacity, nodeBearerReasonTimeout,
			nodeBearerReasonTransport, nodeBearerReasonWriterStatus, nodeBearerReasonProof,
			nodeBearerReasonSource, nodeBearerReasonGeneration:
			reason = failure.Reason
		}
	} else if status < 500 || status > 599 {
		return operationalErrorRecord{}, false
	}
	return operationalErrorRecord{at.UTC(), "gptadmin-hub", stage, reason, status, localID}, true
}

func (s *operationalErrorStore) record(id string, status int, failure operationalFailure) {
	if s == nil || id == "" {
		return
	}
	now := s.now()
	record, ok := operationalRecord(now, id, status, failure)
	if !ok {
		return
	}
	if err := s.append(record); err != nil {
		total := s.failedWrites.Add(1)
		bound := s.nextWarning.Load()
		if now.UnixNano() >= bound && s.nextWarning.CompareAndSwap(bound, now.Add(time.Minute).UnixNano()) {
			// Path, errors and storage operands are deliberately not logged.
			reason := "unavailable"
			if errors.Is(err, syscall.ENOSPC) {
				reason = "disk_full"
			}
			log.Printf("operational_error_store write failed request_id=%s reason=%s failed_writes_since_process_start=%d", id, reason, total)
		}
	}
}

// Reject aliases and permissive modes inside the service-private directory.
func privateOperationalFile(root *os.Root, name string) (int64, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return 0, errors.New("operational error file is not private and regular")
	}
	return info.Size(), nil
}

func (s *operationalErrorStore) append(record operationalErrorRecord) error {
	line, err := json.Marshal(record)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if int64(len(line)) > s.segmentBytes {
		return errors.New("operational error line exceeds segment size")
	}
	if err := os.Mkdir(s.dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(s.dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return errors.New("operational error directory is not private")
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if _, err := privateOperationalFile(root, operationalLockFile); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(s.dir, operationalLockFile), flock.SetPermissions(0600))
	defer lock.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	locked, err := lock.TryLockContext(ctx, 10*time.Millisecond)
	if err != nil || !locked {
		return errors.New("operational error store lock unavailable")
	}
	size, err := privateOperationalFile(root, operationalErrorFile)
	if err != nil {
		return err
	}
	if _, err := privateOperationalFile(root, operationalPreviousFile); err != nil {
		return err
	}
	if size > 0 && size+int64(len(line)) > s.segmentBytes {
		if err := root.Rename(operationalErrorFile, operationalPreviousFile); err != nil {
			return err
		}
		size = 0
	}
	out, err := root.OpenFile(operationalErrorFile, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	if n, err := out.Write(line); err != nil || n != len(line) {
		// In particular under ENOSPC, preserve previously complete records.
		rollback := out.Truncate(size)
		if err == nil {
			err = io.ErrShortWrite
		}
		return errors.Join(err, rollback)
	}
	return out.Sync()
}
