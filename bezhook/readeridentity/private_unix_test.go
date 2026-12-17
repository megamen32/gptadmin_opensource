//go:build !windows

package readeridentity_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/megamen32/gptadmin/bezhook/readeridentity"
)

func TestUnprotectedIdentityFailsClosed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "identity")
	if _, err := readeridentity.Prepare(dir, true); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "reader.key")
	if err := os.Chmod(key, 0644); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = readeridentity.Prepare(dir, true); err == nil {
		t.Fatal("unprotected key accepted")
	}
	after, err := os.ReadFile(key)
	if err != nil || string(after) != string(before) {
		t.Fatal("unprotected identity changed", err)
	}
}
