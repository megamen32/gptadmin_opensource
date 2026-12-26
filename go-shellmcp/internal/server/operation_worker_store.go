package server

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// These limits bound a single record; the operating journal supplies the
// aggregate slot cap. The encrypted disk record must not contain command
// stdout, environment values or bearer material in the clear.
const (
	maxWorkerFrame = 64 << 10
	// An accepted offer plus the daemon's own environment.
	maxWorkerIntent = maxOfferBytes + 4<<20
	// Two sealed streams at their ceiling, encoded twice, plus the plain copy
	// for the executor's own history.
	maxWorkerResult = 80 << 20
)

type workerFrameKind string

const (
	workerIntentFrame workerFrameKind = "intent"
	workerCancelFrame workerFrameKind = "cancel"
	workerLaunchFrame workerFrameKind = "launch"
	workerResultFrame workerFrameKind = "result"
	workerStartFrame  workerFrameKind = "start"
)

// file names the one immutable record of this kind.
func (kind workerFrameKind) file() string { return string(kind) + ".sealed" }

// limit is the largest record of this kind; zero means the kind is unknown.
func (kind workerFrameKind) limit() int {
	switch kind {
	case workerIntentFrame:
		return maxWorkerIntent
	case workerResultFrame:
		return maxWorkerResult
	case workerCancelFrame, workerLaunchFrame, workerStartFrame:
		return maxWorkerFrame
	}
	return 0
}

// planned reports whether the record exists before the invocation is known.
func (kind workerFrameKind) planned() bool {
	return kind != workerResultFrame
}

func workerFrameOf(name string) workerFrameKind {
	kind, _ := strings.CutSuffix(name, ".sealed")
	return workerFrameKind(kind)
}

func workerFrameAAD(kind workerFrameKind, id workerRunIdentity) ([]byte, error) {
	validRun := id.complete()
	if kind.planned() {
		validRun = id.Operation != "" && id.Job != "" && id.Unit != "" && id.Boot != "" && id.Invocation == ""
	}
	location, _, validOperation := operationAddress(id.Operation)
	validLength := len(id.Operation) <= 64 || validOperation && location.sequenced
	if kind.limit() == 0 ||
		!validRun || !safeReceiptID(id.Job) || !validLength || len(id.Unit) > 255 ||
		len(id.Boot) > 128 || len(id.Invocation) > 128 {
		return nil, errors.New("invalid detached worker identity")
	}
	return json.Marshal([]any{"gptadmin-detached-worker-v1", kind, id})
}

func sealWorkerFrame(aead cipher.AEAD, kind workerFrameKind, id workerRunIdentity, payload []byte) ([]byte, error) {
	aad, err := workerFrameAAD(kind, id)
	if err != nil {
		return nil, err
	}
	if len(payload) == 0 || len(payload) > kind.limit()-aead.NonceSize()-aead.Overhead() {
		return nil, errors.New("detached worker frame exceeds its budget")
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return append(nonce, aead.Seal(nil, nonce, payload, aad)...), nil
}

func openWorkerFrame(aead cipher.AEAD, kind workerFrameKind, id workerRunIdentity, frame []byte) ([]byte, error) {
	aad, err := workerFrameAAD(kind, id)
	if err != nil {
		return nil, err
	}
	n := aead.NonceSize()
	if len(frame) > kind.limit() || len(frame) <= n+aead.Overhead() {
		return nil, errors.New("invalid detached worker frame size")
	}
	return aead.Open(nil, frame[:n], frame[n:], aad)
}

// commitWorkerFrame publishes one immutable frame inside the executor-owned
// operation directory. It does not wait for the disk: a frame serves another
// process of the same boot, and a power cut ends the worker with the daemon.
// reconcileAfterReboot trusts only what it can still read. No reader can observe a partially written frame. A
// preexisting final name MUST be reconciled, never overwritten or retried.
func commitWorkerFrame(root *os.Root, name string, frame []byte) error {
	if limit := workerFrameOf(name).limit(); name != workerFrameOf(name).file() || len(frame) == 0 || len(frame) > limit {
		return errors.New("invalid detached worker record")
	}
	var suffix [16]byte
	if _, err := io.ReadFull(rand.Reader, suffix[:]); err != nil {
		return err
	}
	tmp := fmt.Sprintf(".commit-%x", suffix)
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = f.Write(frame)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return root.Link(tmp, name)
}

func readWorkerFrame(root *os.Root, name string) ([]byte, error) {
	limit := int64(workerFrameOf(name).limit())
	if limit == 0 || name != workerFrameOf(name).file() {
		return nil, errors.New("invalid detached worker record")
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() < 1 || info.Size() > limit {
		return nil, errors.New("invalid detached worker file mode or size")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != info.Size() {
		return nil, errors.New("detached worker record changed")
	}
	return data, nil
}
