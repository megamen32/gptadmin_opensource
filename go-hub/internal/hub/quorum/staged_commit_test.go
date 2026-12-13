//go:build stagedcommit

package quorum

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestStagedCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ordered-control.json")
	first, second := []byte(`{"clock":{},"records":{}}`), []byte(`{"clock":{"physical":1},"records":{}}`)
	empty := sha256.Sum256(nil)
	if err := commitImage(path, 1, empty, first); err == nil {
		t.Fatal("missing authority allowed")
	}
	if err := os.WriteFile(path+".epoch", []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := advance(path, 1); err != nil {
		t.Fatal(err)
	}
	if err := commitImage(path, 1, empty, first); !errors.Is(err, errStale) {
		t.Fatalf("old commit: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("stale effect")
	}
	if err := commitImage(path, 2, empty, first); err != nil {
		t.Fatal(err)
	}
	if err := commitImage(path, 2, empty, second); err == nil {
		t.Fatal("obsolete base allowed")
	}
	if err := advance(path, 1); err == nil {
		t.Fatal("stale transfer allowed")
	}
	if err := advance(path, 2); err != nil {
		t.Fatal(err)
	}
	for _, epoch := range []uint64{1, 2} {
		if err := commitImage(path, epoch, sha256.Sum256(first), second); !errors.Is(err, errStale) {
			t.Fatalf("rollback stale %d: %v", epoch, err)
		}
	}
	if err := commitImage(path, 3, sha256.Sum256(first), second); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(second) {
		t.Fatal("wrong final image", err)
	}
}
