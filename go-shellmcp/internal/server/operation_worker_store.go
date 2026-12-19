package server

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// These limits bound a single terminal receipt; the operating journal supplies
// the aggregate slot cap. The encrypted disk record must not contain command
// stdout, environment values or bearer material in the clear.
const maxWorkerFrame = 64 << 10

type workerFrameKind string

const (
	workerIntentFrame workerFrameKind = "intent"
	workerCancelFrame workerFrameKind = "cancel"
	workerLaunchFrame workerFrameKind = "launch"
	workerResultFrame workerFrameKind = "result"
)

func workerFrameAAD(kind workerFrameKind, id workerRunIdentity) ([]byte, error) {
	validRun := id.complete()
	if kind == workerIntentFrame || kind == workerCancelFrame || kind == workerLaunchFrame {
		validRun = id.Operation != "" && id.Job != "" && id.Unit != "" && id.Boot != "" && id.Invocation == ""
	}
	location, _, validOperation := operationAddress(id.Operation)
	validLength := len(id.Operation) <= 64 || validOperation && location.sequenced
	if (kind != workerIntentFrame && kind != workerCancelFrame && kind != workerLaunchFrame && kind != workerResultFrame) ||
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
	if len(payload) == 0 || len(payload) > maxWorkerFrame-aead.NonceSize()-aead.Overhead() {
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
	if len(frame) > maxWorkerFrame || len(frame) <= n+aead.Overhead() {
		return nil, errors.New("invalid detached worker frame size")
	}
	return aead.Open(nil, frame[:n], frame[n:], aad)
}

// commitWorkerFrame publishes one immutable frame inside the executor-owned
// operation directory. No reader can observe a partially written frame. A
// preexisting final name MUST be reconciled, never overwritten or retried.
func commitWorkerFrame(root *os.Root, name string, frame []byte) error {
	if (name != "intent.sealed" && name != "cancel.sealed" && name != "launch.sealed" && name != "result.sealed") || len(frame) == 0 || len(frame) > maxWorkerFrame {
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
	if _, err = f.Write(frame); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = root.Link(tmp, name); err != nil {
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func readWorkerFrame(root *os.Root, name string) ([]byte, error) {
	if name != "intent.sealed" && name != "cancel.sealed" && name != "launch.sealed" && name != "result.sealed" {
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
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() < 1 || info.Size() > maxWorkerFrame {
		return nil, errors.New("invalid detached worker file mode or size")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxWorkerFrame+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != info.Size() {
		return nil, errors.New("detached worker record changed")
	}
	return data, nil
}
