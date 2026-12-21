package server

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
	"github.com/megamen32/gptadmin/go-shellmcp/receiptredaction"
)

const portableReceiptAD = "gptadmin-portable-receipt-v1"

var errPortableUnavailable = errors.New("portable receipt unavailable")

// operationRebind seals a stored result for the delivery that is asking now.
type operationRebind func(hub.TaskResult) (hub.TaskResult, error)

// sealPortableReceipt keeps the executed result with its operation, readable
// only by this executor. A receipt already sealed for one job cannot be opened
// under another job id, so an independent leader's repeat needs this copy.
func sealPortableReceipt(aead cipher.AEAD, plain hub.TaskResult) ([]byte, error) {
	return sealPortableReceiptFor(aead, plain, portableReceiptAD)
}

func sealPortableReceiptFor(aead cipher.AEAD, plain hub.TaskResult, scope string) ([]byte, error) {
	if aead == nil || plain.Result == nil {
		return nil, nil
	}
	data, err := json.Marshal(hub.TaskResult{Result: plain.Result, Error: plain.Error, Process: plain.Process, RedactionVersion: plain.RedactionVersion})
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	sealed := aead.Seal(nonce, nonce, data, []byte(scope))
	if len(sealed) > replayBytes {
		return nil, nil
	}
	return sealed, nil
}

// openPortableReceipt is the inverse of sealPortableReceipt.
func openPortableReceipt(aead cipher.AEAD, sealed []byte) (hub.TaskResult, error) {
	return openPortableReceiptFor(aead, sealed, portableReceiptAD)
}

func openPortableReceiptFor(aead cipher.AEAD, sealed []byte, scope string) (hub.TaskResult, error) {
	var plain hub.TaskResult
	if aead == nil || len(sealed) < aead.NonceSize() {
		return plain, errPortableUnavailable
	}
	data, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], []byte(scope))
	if err != nil {
		return plain, err
	}
	err = json.Unmarshal(data, &plain)
	return plain, err
}

// resealShellReceipt binds a stored result to the asking job's receipt key.
func resealShellReceipt(outputKey []byte, jobID string, plain hub.TaskResult) (hub.TaskResult, error) {
	if len(outputKey) == 0 || jobID == "" {
		return plain, errPortableUnavailable
	}
	sealed, err := receiptredaction.SealOutput(outputKey, jobID, plain.Result)
	if err != nil {
		return plain, err
	}
	return hub.TaskResult{ID: jobID, SealedOutput: sealed, Error: plain.Error, Process: plain.Process, RedactionVersion: plain.RedactionVersion}, nil
}
