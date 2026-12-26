package server

import (
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/shell"
)

// watchOpens reports whether anything opened dir since the last call.
func watchOpens(t *testing.T, dir string) func() bool {
	t.Helper()
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })
	if _, err := syscall.InotifyAddWatch(fd, dir, syscall.IN_OPEN|syscall.IN_ONLYDIR); err != nil {
		t.Fatal(err)
	}
	return func() bool {
		n, _ := syscall.Read(fd, make([]byte, 4096))
		return n > 0
	}
}

// On a server with 25,000 history files each command walked them 19 times.
func TestCommandDoesNotOpenKeptHistory(t *testing.T) {
	s := keeperServer(t, nil)
	fillHistory(t, s, 25000, time.Minute)
	t.Cleanup(s.keepStorage(t.Context()))
	settings := map[string]any{"storage_max_mb": float64(1024)}
	s.applyHubRuntimeSettings(settings)
	eventually(t, "the first walk never came", func() bool { return s.storage.bytes.Load() >= 25000 })
	time.Sleep(200 * time.Millisecond) // the same walk looks for expired history
	opened := watchOpens(t, s.historyDir())
	for range 3 {
		s.newBeat()
		s.applyHubRuntimeSettings(settings)
		if res := s.runShell(t.Context(), shell.Request{Cmd: "echo done"}); res.ReturnCode != 0 || strings.TrimSpace(res.Stdout) != "done" {
			t.Fatalf("%+v", res)
		}
		s.OutboxPending()
	}
	if opened() {
		t.Fatal("a command, its poll or its audit opened the history directory")
	}
}
