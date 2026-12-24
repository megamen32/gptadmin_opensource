package hub

import (
	"os"
	"path/filepath"
	"testing"
)

// Tests build many Servers with an arbitrary ConfigDir. They must not depend on
// whether the account running them can read the host's /etc/gptadmin proof tree.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "hub-sequence-proof-")
	if err != nil {
		panic(err)
	}
	sequenceRegistrationDir = filepath.Join(root, "etc")
	sequenceLeaseDir = filepath.Join(root, "run")
	code := m.Run()
	_ = os.RemoveAll(root)
	os.Exit(code)
}
