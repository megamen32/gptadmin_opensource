//go:build !windows

package hub

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestInstallationLockKeepsStandbyServingWithoutAcceptingEnvWrites(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "gptadmin.env")
	if err := os.WriteFile(file, []byte("SHELLMCP_HEARTBEAT=0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	handler := New(Config{CtlToken: "ctl", EnvFile: file}).Handler()
	post := func() int {
		r := httptest.NewRequest(http.MethodPost, "/admin/api/security/heartbeat", strings.NewReader(`{"enabled":true}`))
		r.Header.Set("Authorization", "Bearer ctl")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}
	lock, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if code := post(); code != http.StatusConflict {
		t.Fatalf("writer during install: HTTP %d", code)
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != "SHELLMCP_HEARTBEAT=0\n" {
		t.Fatal("rejected setting changed the installation")
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/version", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"env-directory-lock-v1"`) {
		t.Fatal("serving standby did not advertise writer coordination")
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if code := post(); code != http.StatusOK {
		t.Fatalf("writer after install: HTTP %d", code)
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != "SHELLMCP_HEARTBEAT=1\n" {
		t.Fatal("retry after the conflict did not persist the setting")
	}
}
