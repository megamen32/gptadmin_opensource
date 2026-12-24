package hub

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// closeSystemProofDirectory makes the host proof tree unreadable, as
// /etc/gptadmin is for an ordinary account on a machine with a root install.
func closeSystemProofDirectory(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	closed := filepath.Join(t.TempDir(), "gptadmin")
	if err := os.Mkdir(closed, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
	registration, lease := sequenceRegistrationDir, sequenceLeaseDir
	sequenceRegistrationDir, sequenceLeaseDir = filepath.Join(closed, "sequence-v1"), filepath.Join(closed, "run")
	t.Cleanup(func() { sequenceRegistrationDir, sequenceLeaseDir = registration, lease })
}

func TestHubStartsWhenSystemProofDirectoryIsClosed(t *testing.T) {
	closeSystemProofDirectory(t)
	s := New(Config{ConfigDir: t.TempDir()})
	defer s.Close()
	if err := s.CheckSequenceStartup(); err != nil {
		t.Fatalf("a Hub that never used the numbered mode refuses to start: %v", err)
	}
	r := httptest.NewRecorder()
	s.Handler().ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if r.Code != http.StatusOK {
		t.Fatalf("health: %d %s", r.Code, r.Body)
	}
}

// The Hub's own marker still proves the mode, whatever the host tree says.
func TestClosedSystemProofDirectoryKeepsProvisionedHubStopped(t *testing.T) {
	closeSystemProofDirectory(t)
	config := t.TempDir()
	if err := os.WriteFile(filepath.Join(config, sequenceMarker), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{ConfigDir: config})
	defer s.Close()
	if s.CheckSequenceStartup() == nil {
		t.Fatal("a provisioned Hub started without its proof")
	}
}
