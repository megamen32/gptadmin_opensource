package bitwarden_test

import (
	"testing"

	bw "github.com/megamen32/gptadmin/go-hub/internal/bitwarden/bitwardentest"
)

// The fixtures live in package bitwardentest so that the hub tests can use
// the same fake server. These names keep the package's own tests readable.

type (
	account       = bw.Account
	accountConfig = bw.Config
	fakeBitwarden = bw.Fake
)

const (
	fakeOrgID    = bw.FakeOrgID
	fakeDeviceID = bw.FakeDeviceID
	fakeModified = bw.FakeModified
)

func newFakeBitwarden(t *testing.T, accs ...*account) *fakeBitwarden {
	return bw.New(t, accs...)
}

func buildAccount(t *testing.T, cfg accountConfig) *account { return bw.Build(t, cfg) }
func check(t *testing.T, err error)                         { bw.Check(t, err) }
func cborInt(v int64) []byte                                { return bw.CborInt(v) }
func b64(b []byte) string                                   { return bw.B64(b) }
