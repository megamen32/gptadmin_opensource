package server

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
)

func TestEmbeddedWorkerOptInDoesNotEnrollExecutable(t *testing.T) {
	for _, optIn := range []string{"0", "1"} {
		t.Run(optIn, func(t *testing.T) {
			t.Setenv("SHELLMCP_DURABLE_LINUX_WORKER", optIn)
			d := t.TempDir()
			s := New(Config{IdentityDir: filepath.Join(d, "identity"), OutboxDir: filepath.Join(d, "outbox")})
			defer s.Close()
			if s.detachedWorkerExecutable != "" {
				t.Fatal("embedded constructor must not enroll a standalone executable")
			}
			if _, handled := s.runDetachedShellCallback(t.Context(), "operation", "job", shell.Request{WithholdOutput: true}); handled {
				t.Fatal("embedded request was removed from the legacy executor")
			}
		})
	}
}

func TestUnsupportedStandaloneWorkerOptInIsIgnored(t *testing.T) {
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		t.Skip("requires a non-Linux process or a Linux process already running as root")
	}
	t.Setenv("SHELLMCP_DURABLE_LINUX_WORKER", "1")
	s := New(Config{})
	defer s.Close()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s.SetDetachedWorkerExecutable(executable)
	if s.detachedWorkerExecutable != "" {
		t.Fatal("unsupported standalone context enrolled a detached executable")
	}
	if _, handled := s.runDetachedShellCallback(t.Context(), "operation", "job", shell.Request{WithholdOutput: true}); handled {
		t.Fatal("unsupported request was removed from the legacy executor")
	}
}

func TestEmbeddedWorkerOptInDoesNotRerunClaimedLegacyOperation(t *testing.T) {
	t.Setenv("SHELLMCP_DURABLE_LINUX_WORKER", "1")
	// Use the ordinary journal and a real fixture child that exits after writing
	// its marker. The retry must report unknown rather than invoke its callback.
	TestOperationCrashCleanup(t)
}
