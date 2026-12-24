package server

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"os"
	"testing"
)

func TestWorkerFrameImmutableAndBound(t *testing.T) {
	block, err := aes.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	a, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	id := workerRunIdentity{Operation: "op", Job: "job", Unit: "example.service", Boot: "before", Invocation: "inv-1"}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	payload := []byte("bounded terminal output")
	sealed, err := sealWorkerFrame(a, workerResultFrame, id, payload)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, payload) {
		t.Fatal("plaintext worker output persisted")
	}
	if err := commitWorkerFrame(root, "result.sealed", sealed); err != nil {
		t.Fatal(err)
	}
	if err := commitWorkerFrame(root, "result.sealed", []byte("replacement")); !os.IsExist(err) {
		t.Fatalf("expected no-replace error: %v", err)
	}
	got, err := readWorkerFrame(root, "result.sealed")
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := openWorkerFrame(a, workerResultFrame, id, got); err != nil || !bytes.Equal(plain, payload) {
		t.Fatal("result not recovered", err)
	}
	wrong := id
	wrong.Invocation = "inv-2"
	if _, err := openWorkerFrame(a, workerResultFrame, wrong, got); err == nil {
		t.Fatal("accepted wrong invocation")
	}
	if _, err := openWorkerFrame(a, workerLaunchFrame, id, got); err == nil {
		t.Fatal("accepted result as launch")
	}
	got[len(got)-1] ^= 1
	if _, err := openWorkerFrame(a, workerResultFrame, id, got); err == nil {
		t.Fatal("accepted damaged receipt")
	}
	if _, err := sealWorkerFrame(a, workerResultFrame, id, make([]byte, maxWorkerResult)); err == nil {
		t.Fatal("accepted oversized receipt")
	}
}
