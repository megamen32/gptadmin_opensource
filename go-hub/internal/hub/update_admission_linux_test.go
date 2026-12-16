package hub

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOverlappingServerUpdatesAdmitOne(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GPTADMIN_HOME", dir)
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	// Hold the first active check until the second HTTP request returns.
	const ctl = `#!/bin/sh
cd "$GPTADMIN_HOME" || exit 2
case "$*" in
  *is-active*)
    if mkdir checking 2>/dev/null; then
      timeout 5 sh -c 'while ! test -e release; do sleep .02; done'
    fi
    exit 3 ;;
  *start*) echo started >> launches ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(ctl), 0700); err != nil {
		t.Fatal(err)
	}
	h := New(Config{CtlToken: "ctl", DefaultTimeout: time.Second}).Handler()
	post := func() int {
		r := httptest.NewRequest(http.MethodPost, "/admin/api/update", nil)
		r.Header.Set("Authorization", "Bearer ctl")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	first := make(chan int, 1)
	go func() { first <- post() }()
	deadline := time.Now().Add(4 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "checking")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first request did not reach service check")
		}
		time.Sleep(10 * time.Millisecond)
	}
	second := post()
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	status := <-first
	launches, err := os.ReadFile(filepath.Join(dir, "launches"))
	if status != http.StatusAccepted || second != http.StatusConflict || err != nil || string(launches) != "started\n" {
		t.Fatalf("HTTP first=%d second=%d launches=%q err=%v", status, second, launches, err)
	}
}
