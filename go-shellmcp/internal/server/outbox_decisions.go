package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

// Decisions about executor receipts. None of them reads a file, a clock or the
// environment: the flush loop and the drain observe, call one of these and
// apply the answer. Time is always an argument.

// A receipt the Hub finally refused cannot deliver on a later attempt: these
// bytes do not match the routed task, or the Hub no longer or never knew the
// job. After outboxRefusalLimit such answers in a row the entry moves to the
// dead-letter directory beside the outbox. It is kept byte for byte as
// evidence, is no longer retried and no longer counts as pending; putting its
// file back into the outbox under its receipt name, "<job id>.json", resumes
// delivery. A refused credential (401, 403) is not final: a rebind or an
// operator can make the same receipt acceptable, so it keeps its retry.
const outboxRefusalLimit = 5

// outboxGiveUpAttempts and outboxGiveUpAge bound how long one receipt that keeps
// failing holds a drain. Attempts are failed deliveries; the age is that of the
// receipt's file, so it is counted from the moment the executor stored it. The
// receipt stays in the outbox and keeps its retry schedule, so a restart loses
// nothing. The age bound is needed because the Hub chooses the backoff base at
// runtime and may choose one longer than any drain deadline.
const (
	outboxGiveUpAttempts = 5
	outboxGiveUpAge      = 150 * time.Second
)

// A receipt kept aside gets up to three names beside the outbox: its own, that
// of a later copy and their records. The longest is the record of a numbered
// copy, "<id>.<seconds>.<number>.undeliverable"; all of them must fit the
// longest name the outbox's filesystem accepts. A receipt whose ID leaves no
// room is not kept aside: it stays in the outbox and keeps its retry.
const (
	outboxNameMax        = 255
	outboxLongestSuffix  = len(".1234567890.000000.undeliverable")
	outboxKeepAsideMaxID = outboxNameMax - outboxLongestSuffix
)

// outboxDeadDir is the dead-letter directory, beside the outbox whatever the
// form of the outbox's own path.
func outboxDeadDir(outboxDir string) string {
	return filepath.Clean(outboxDir) + ".dead"
}

// outboxKeepAsideFits reports whether a receipt can be named beside the outbox.
func outboxKeepAsideFits(id string) bool {
	return len(id) <= outboxKeepAsideMaxID
}

// insideStorageRoots reports whether a directory lies inside one of the roots
// the storage accounting walks.
func insideStorageRoots(dir string, roots []string) bool {
	inside := filepath.Clean(dir) + string(filepath.Separator)
	for _, root := range roots {
		if strings.HasPrefix(inside, filepath.Clean(root)+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// outboxScheduleOf reads the retry schedule out of the bytes kept beside a
// receipt. Bytes that could not be read or do not start with a schedule count
// as none.
func outboxScheduleOf(data []byte, readErr error) (schedule outboxRetry) {
	var retry outboxRetry
	if readErr == nil && json.NewDecoder(bytes.NewReader(data)).Decode(&retry) == nil {
		return retry
	}
	return outboxRetry{}
}

// outboxEntryID reports the receipt ID of a directory entry the flush loop will
// try to deliver. Anything else under the outbox, a file of another name or in
// a subdirectory, is not a receipt of this executor.
func outboxEntryID(name string, entryType fs.FileMode) (string, bool) {
	id, ok := strings.CutSuffix(name, ".json")
	if !ok || !entryType.IsRegular() || !safeReceiptID(id) {
		return "", false
	}
	return id, true
}

// decodeOutboxEntry reads the receipt stored under id. ok is false for a file
// that is not a receipt of this executor.
func decodeOutboxEntry(data []byte, id string) (entry outboxReceipt, ok bool) {
	var identity struct {
		ID string `json:"id"`
	}
	ok = json.Unmarshal(data, &entry) == nil && entry.JobID == id &&
		json.Unmarshal(entry.Payload, &identity) == nil && identity.ID == id
	return entry, ok
}

// outboxDue reports whether a scheduled delivery still has to wait.
func outboxDue(nextAttemptAt int64, now time.Time) bool {
	return nextAttemptAt > now.Unix()
}

// outboxFinallyRefused reports whether the Hub's answer is final for these bytes.
func outboxFinallyRefused(err error) bool {
	var httpErr *hub.HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	switch httpErr.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict:
		return true
	}
	return false
}

// outboxJobForgotten reports that the Hub has no record of the job at all.
func outboxJobForgotten(err error) bool {
	var httpErr *hub.HTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound
}

// outboxRetryAfter is the schedule after one failed delivery. Every failure is
// an attempt; only a final refusal is a refusal, and any other failure starts
// that count over.
func outboxRetryAfter(previous outboxRetry, failure error, backoff time.Duration, now time.Time) outboxRetry {
	refusals := 0
	if outboxFinallyRefused(failure) {
		refusals = previous.Refusals + 1
	}
	return outboxRetry{Attempts: previous.Attempts + 1, NextAttemptAt: now.Add(backoff).Unix(), Refusals: refusals}
}

// outboxKeptAside reports whether a schedule has run out of final answers.
func outboxKeptAside(schedule outboxRetry) bool {
	return schedule.Refusals >= outboxRefusalLimit
}

// outboxHoldsDrain reports whether an outbox entry still keeps a drain waiting:
// only a receipt of this executor counts, and only until it has failed
// outboxGiveUpAttempts times or its file is outboxGiveUpAge old.
func outboxHoldsDrain(attempts int, age time.Duration, own bool) bool {
	return own && attempts < outboxGiveUpAttempts && age < outboxGiveUpAge
}

// outboxKeptAsideNames names the receipt kept aside and its record in the
// dead-letter directory: under the receipt's own name, or beside the earlier
// copy once that name is taken. existing holds the names already there. Only a
// payload takes a name: a record left behind by an earlier copy gives way to
// the new one, so a receipt that was moved back and is refused again is kept
// under its own name again, where a second start of the job still finds it.
func outboxKeptAsideNames(id string, now time.Time, existing map[string]bool) (kept, record string) {
	free := func(name string) bool { return !existing[name+".json"] }
	if free(id) {
		return id + ".json", id + ".undeliverable"
	}
	// An operator may have left the original here and returned a copy. Keep
	// both; copies kept aside within one second are numbered.
	base := id + "." + strconv.FormatInt(now.Unix(), 10)
	for copy := 1; ; copy++ {
		name := base
		if copy > 1 {
			name = base + "." + strconv.Itoa(copy)
		}
		if free(name) {
			return name + ".json", name + ".undeliverable"
		}
	}
}

// outboxChecked is one look at an outbox entry, remembered by the size and
// modification time the file had.
type outboxChecked struct {
	size    int64
	modTime int64
	own     bool
}

// outboxRemembered reports whether a remembered look still describes the file.
func outboxRemembered(remembered outboxChecked, size, modTime int64) bool {
	return remembered.size == size && remembered.modTime == modTime
}

// outboxInspect reads one look at an outbox entry. own says whether the flush
// loop may deliver it and a drain waits for it; looked says whether the answer
// may be remembered. A file that could not be read was not looked at: it is
// answered as this executor's receipt, so that a drain keeps waiting for what
// it could not see, and the answer is not remembered, so the next pass looks
// again.
func outboxInspect(data []byte, readErr error, id string) (own, looked bool) {
	if readErr != nil {
		return true, false
	}
	_, own = decodeOutboxEntry(data, id)
	return own, true
}

// outboxKeptAsideRecord describes a receipt that was kept aside.
func outboxKeptAsideRecord(failure error, schedule outboxRetry, now time.Time) outboxKeptAsideReceipt {
	record := outboxKeptAsideReceipt{Attempts: schedule.Attempts, Refusals: schedule.Refusals, KeptAsideAt: now.Unix()}
	var httpErr *hub.HTTPError
	if errors.As(failure, &httpErr) {
		record.Status = httpErr.StatusCode
	}
	return record
}

type outboxKeptAsideReceipt struct {
	Status      int   `json:"status"`
	Attempts    int   `json:"attempts"`
	Refusals    int   `json:"refusals"`
	KeptAsideAt int64 `json:"kept_aside_at"`
}
