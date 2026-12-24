package server

import (
	"os"
	"path/filepath"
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

func TestDetachedWorkerNeedsLocalAbsoluteProgram(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		cfg     Config
		program string
	}{
		"relative program": {Config{}, "shellmcp-go"},
		"remote host":      {Config{SSHHost: "host", SSHUser: "user"}, executable},
	} {
		t.Run(name, func(t *testing.T) {
			s := New(c.cfg)
			defer s.Close()
			s.SetDetachedWorkerExecutable(c.program)
			if s.detachedWorkerExecutable != "" {
				t.Fatal("enrolled a program that cannot run a separate worker")
			}
			if _, handled := s.runDetachedShellCallback(t.Context(), "operation", "job", shell.Request{WithholdOutput: true}); handled {
				t.Fatal("request was removed from the ordinary executor")
			}
		})
	}
}

func TestEmbeddedWorkerOptInDoesNotRerunClaimedLegacyOperation(t *testing.T) {
	t.Setenv("SHELLMCP_DURABLE_LINUX_WORKER", "1")
	// Use the ordinary journal and a real fixture child that exits after writing
	// its marker. The retry must report unknown rather than invoke its callback.
	TestOperationCrashCleanup(t)
}
