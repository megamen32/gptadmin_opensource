package server

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/hub"
)

func portableTestAEAD(t *testing.T, identity byte) cipher.AEAD {
	t.Helper()
	block, err := aes.NewCipher(bytes.Repeat([]byte{identity}, 32))
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	return aead
}

// Second layer under the black-box proof: the stored copy is readable only by
// the executor that sealed it and can be bound to any later delivery.
func TestPortableReceiptRoundTripAndReseal(t *testing.T) {
	aead := portableTestAEAD(t, 1)
	plain := hub.TaskResult{Result: map[string]any{"stdout": "operation-done", "returncode": 0}, Process: &hub.LaunchProcess{PID: 7}}
	sealed, err := sealPortableReceipt(aead, plain)
	if err != nil || len(sealed) == 0 {
		t.Fatalf("seal: %v, %d bytes", err, len(sealed))
	}
	opened, err := openPortableReceipt(aead, sealed)
	if err != nil || opened.Process == nil || opened.Process.PID != 7 {
		t.Fatalf("open: %v %+v", err, opened)
	}
	if raw, _ := json.Marshal(opened.Result); !strings.Contains(string(raw), "operation-done") {
		t.Fatalf("stored output changed: %s", raw)
	}
	if _, err := openPortableReceipt(aead, append(append([]byte{}, sealed...), 0)); err == nil {
		t.Fatal("a tampered portable receipt was opened")
	}
	if _, err := openPortableReceipt(portableTestAEAD(t, 2), sealed); err == nil {
		t.Fatal("another executor identity opened the receipt")
	}
	if data, err := sealPortableReceipt(nil, plain); err != nil || data != nil {
		t.Fatalf("seal without identity: %v %v", data, err)
	}
	if data, err := sealPortableReceipt(aead, hub.TaskResult{Error: "no output"}); err != nil || data != nil {
		t.Fatalf("a result without output keeps no portable copy: %v %v", data, err)
	}
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	bound, err := resealShellReceipt(key.PublicKey().Bytes(), "t1_job", opened)
	if err != nil || bound.ID != "t1_job" || bound.Result != nil || len(bound.SealedOutput) == 0 {
		t.Fatalf("reseal: %v %+v", err, bound)
	}
	if _, err := resealShellReceipt(nil, "t1_job", opened); err == nil {
		t.Fatal("reseal without a receipt key must fail")
	}
}

func TestPortableReceiptNativeScope(t *testing.T) {
	aead := portableTestAEAD(t, 1)
	result := hub.TaskResult{Result: map[string]any{"stdout": "signed output"}}
	sealed, err := sealPortableReceiptFor(aead, result, "original-grant")
	if err != nil || len(sealed) == 0 {
		t.Fatalf("missing scoped receipt: %v", err)
	}
	if _, err := openPortableReceiptFor(aead, sealed, "other-grant"); err == nil {
		t.Fatal("a different native grant recovered signed output")
	}
	if _, err := openPortableReceipt(aead, sealed); err == nil {
		t.Fatal("ordinary replay recovered signed output")
	}
}
